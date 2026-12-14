# AGENTS.md — Self Node Remediation Operator

> **IMPORTANT — read this first.** Before making any changes in this repository, you MUST
> read the medik8s **common agent guide**, the **OFFICIAL guidance** for all medik8s
> operators: **https://github.com/medik8s/.github/blob/main/AGENTS.md** . It is
> authoritative project guidance and must not be ignored.

## Medik8s context

SNR is a remediation **provider** in the [medik8s](https://medik8s.io) family. The orchestrator is **Node Healthcheck Operator (NHC)**: it detects unhealthy nodes and creates a `SelfNodeRemediation` CR; SNR then remediates.

SNR is the primary remediator for clusters without BMC/IPMI power fencing. It uses peer-consensus over gRPC to decide whether a node has truly lost API connectivity, then self-fences by triggering a reboot through a hardware watchdog, software watchdog, or software reboot.

## How SNR works

Each SNR agent pod (DaemonSet) periodically checks API server connectivity. After the local API check fails past the error-count threshold, the agent asks its peers (other SNR agents) over gRPC whether a `SelfNodeRemediation` CR exists for this node. Each peer answers one of:

- **Healthy** — the peer reached the API and found no SNR CR for this node.
- **Unhealthy** — the peer reached the API and found an SNR CR for this node (NHC created it).
- **ApiError** — the peer itself cannot reach the API.
- *(no response)* — the peer is unreachable.

The node then decides whether to self-fence. Peers are queried in batches, and checking stops once a batch provides a clear answer. It reboots whenever it is considered unhealthy:

1. **API reachable** — healthy; no action (the peer check only runs after API failure).
2. **Any peer reports Healthy** — considered healthy; no reboot.
3. **Any peer reports Unhealthy** (and no peer in that batch reported Healthy) — an SNR CR exists for this node; **self-fence**.
4. **> 50% of all peers in the initial peer list report ApiError** — assumed control-plane / API-wide outage; **do not reboot** (rebooting would not help). Only peers that reply with ApiError count toward this threshold; the total is compared with the full initial peer count (or with the peers outside of the node's failure domain, see below).
5. **Fewer peers available than `MinPeersForRemediation`** (default `1`) — cannot get a reliable second opinion; considered **healthy**, **do not reboot**, returned immediately without waiting. An empty peer list returns healthy with the default minimum; setting the minimum to `0` instead causes immediate self-fencing.
6. **Peers were queried but none responded** (node is isolated) — **self-fence** once `MaxTimeForNoPeersResponse` elapses, so the node's at-most-one workloads can safely reschedule. Short blips are ridden out by the error-count and no-response grace windows. This timeout applies only after peers were actually contacted — not to the empty-peer-list cases above.

**Failure domains** (optional `peerTopologyKey`, a node label such as `topology.kubernetes.io/zone`): an ApiError from a peer in the node's own domain is not counted, neither as a response (rule 6) nor toward rule 4, whose majority is then computed over the peers outside of the domain. A domain cut from the rest of the cluster therefore self-fences instead of its nodes keeping each other alive. This applies only when a strict majority of the control-plane nodes and at least `MinPeersForRemediation` peers are outside of the node's domain; otherwise rules 1–6 apply unchanged.

Control-plane nodes additionally re-verify peer reachability even when the local `readyz` passes, because a network-isolated API server can still return 200 (it does not check etcd connectivity).

The local watchdog (softdog or hardware BMC watchdog) is armed at startup; SNR feeds it periodically. If the process stops feeding (due to reboot decision or crash), the kernel triggers a reboot after the watchdog timeout (~60 s for softdog on EC2).

## Build & test

```bash
# Unit tests (also runs generate, fmt, vet, imports, go-verify)
make test

# Build operator binary
make build

# Build container image
make docker-build

# Regenerate CRDs + RBAC + protobuf/gRPC after API changes
make manifests generate   # generate also runs protoc

# Format + vet
make fmt vet
make fix-imports

# e2e tests (KUBECONFIG must point at a cluster with SNR already deployed)
make e2e-test
```

> `make test` also runs `go-verify` (tidy + vendor) — do not skip it before a PR.  
> `make generate` also regenerates protobuf/gRPC stubs — run it after changing `.proto` files.

## Local development & testing

Follow the shared workflow in the
[common agent guide](https://github.com/medik8s/.github/blob/main/AGENTS.md) — it documents
the standardized `dev-*` make targets (`dev-setup`, `dev-deploy`, `dev-redeploy`,
`dev-undeploy`, `dev-describe`, `dev-help`, …) provided by `medik8s/tools` (`dev/dev.mk`).

**To develop and test against a real OpenShift / Kubernetes cluster**: 
`export SKIP_KIND=true` before the `dev-*` targets; images are pushed to `ttl.sh`. 

Github CI workflow runs on a Kind cluster. A special reboot watcher script handles reboots of the nodes on Kind.

**SNR manifests use `${IMG}` placeholders expanded by `envsubst`, so
always deploy via `make dev-deploy` / `make dev-redeploy` rather than applying
`kustomize build` output directly.**

## Key design constraints

- **Watchdog must be armed at startup** and fed continuously. If SNR crashes without triggering a graceful shutdown, the watchdog fires after its timeout — this is intentional (fail-safe reboot).
- **Softdog fires on EC2**: when the agent stops feeding, the kernel triggers reboot in ~60 s. Use `journalctl --list-boots` to confirm reboot happened.
- **gRPC peer communication uses mTLS** (mutual TLS). Cert rotation is managed by the `certificates` package — do not bypass it.
- The `SelfNodeRemediationConfig` CR carries cluster-wide defaults (watchdog path, safe-time-to-assume-node-rebooted, peer timeout, etc.). Most fields have sane defaults; do not change them without understanding the consensus timing implications.
- **`safeTimeToAssumeNodeRebooted`** must be longer than the watchdog timeout + reboot time; if it is too short, NHC may allow workloads to reschedule before the node has actually rebooted, risking dual-writer data corruption.

## Security

- Agent DaemonSet runs privileged (needs `/dev/watchdog*` access and ability to trigger reboot).
- Peer gRPC is mTLS-authenticated — SNR manages its own CA and leaf certs.
- **SelfNodeRemediation CRs are only honored in the operator's namespace.** Remediating a
  node (reboot, out-of-service taint, resource deletion) is a cluster-wide privileged action
  performed with the operator's identity, so CRs created in any other namespace are rejected
  by the validating webhook and ignored by the controller (which also covers objects created
  while the webhook was unavailable, and pre-existing objects after an upgrade). The peer
  health gRPC answers are based on the operator namespace alone. The webhook intentionally
  keeps `failurePolicy=ignore` so a webhook outage can never block remediation; the
  controller-side guard in `SelfNodeRemediationReconciler.Reconcile` is the authoritative
  enforcement. `SelfNodeRemediationConfig` already enforced the same namespace rule.
  See `docs/security.md` for the full threat model, enforcement-layer breakdown, and
  verification steps.
