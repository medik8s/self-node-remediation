# Self Node Remediation (SNR) — Failure Modes

Behaviour references **`internal/controller/selfnoderemediation_controller.go`**, **`internal/apicheck/check.go`**, **`internal/reboot/`**, unless noted.

---

## Governing constants (selected)

| Constant | Value | Where |
|----------|-------|-------|
| **`OutOfServiceTimeoutDuration`** | **1 minute** — window after **`timeAssumedRebooted`** for out-of-service strategy housekeeping | `internal/controller/selfnoderemediation_controller.go` |
| **`TimeToAssumeRebootHasStarted`** | **30s** — watchdog reboot considered stuck if no progress | `internal/reboot/rebooter.go` |
| **`SNRFinalizer`** | `self-node-remediation.medik8s.io/snr-finalizer` | `internal/controller/selfnoderemediation_controller.go` |

**`MaxTimeForNoPeersResponse`** is **no longer a fixed constant**: it's now configurable via **`SelfNodeRemediationConfig.spec.maxTimeForNoPeersResponse`** (defaults to **30s** when unset) — floor for peer timing in reboot-duration calculation; also used in api-check staleness (`internal/reboot/calculator.go`, `internal/apicheck/check.go`).

Config defaults (override via **`SelfNodeRemediationConfig`**): **`apiCheckInterval`** default **15s**, **`apiServerTimeout`** **5s**, **`maxApiErrorThreshold`** **3**, **`peerUpdateInterval`** default **15m**, **`hostPort`** default **30001**, **`minPeersForRemediation`** default **1**, **`maxTimeForNoPeersResponse`** default **30s**, **`peerTopologyKey`** default empty.

---

## 1. Configuration and enablement

### 1.1 No `SelfNodeRemediationConfig`

- **Detection:** Config CR **`self-node-remediation-config`** absent or deleting in operator namespace.
- **Behaviour:** **`Disabled`** condition on **`SelfNodeRemediation`**; remediation does not proceed (**`isConfigurationExist`**).
- **Ops:** Create/restore config; verify operator reconciliation.

---

## 2. Target node resolution

### 2.0 CR created outside the operator namespace

- **Detection:** CR `.metadata.namespace` differs from the operator's deployment namespace (**`DEPLOYMENT_NAMESPACE`**).
- **Behaviour:** create/update is rejected by the validating webhook; if the CR exists anyway (webhook unavailable at creation time, or created before this restriction existed), the controller ignores it and emits warning event **`RemediationIgnoredWrongNamespace`** — no finalizer, no taints, no reboot. A terminating leftover CR has its SNR finalizer removed so deletion is not blocked.
- **Ops:** delete the CR and recreate it in the operator's namespace. The controller never mutates a node for a foreign-namespace CR (not even during this cleanup — see `docs/security.md` §3), so if the CR had already progressed through remediation under an older SNR version before upgrading to this restriction, any taints it applied are left on the node and must be removed manually: the **NoSchedule** taint `remediation.medik8s.io/self-node-remediation` (applied early, for any remediation strategy) and, for the `OutOfServiceTaint` strategy, the **out-of-service** taint `node.kubernetes.io/out-of-service`.
- **Background:** this is a deliberate authorization boundary, not a bug — see **`docs/security.md`** for the full rationale, enforcement-layer breakdown, and verification steps.

### 2.1 Node not found

- **Detection:** **`getNodeFromSnr`** returns **NotFound**.
- **Behaviour:** **`remediationSkippedNodeNotFound`** — **Processing=False**, **Succeeded=False**; event **`GetTargetNodeFailed`**.
- **Ops:** CR name / **Machine** ownerRef / **`remediation.medik8s.io/node-name`** annotation alignment.

### 2.2 Machine owner but **`nodeRef` nil**

- **Detection:** **`getNodeNameFromMachine`** errors when **`Machine.status.nodeRef`** missing.
- **Behaviour:** Reconcile error; remediation cannot proceed until Machine registers node.

### 2.3 Node excluded from remediation

- **Detection:** Node label **`remediation.medik8s.io/exclude-from-remediation=true`**.
- **Behaviour:** Remediation skipped (no phase progression); event **`RemediationSkipped`**.

---

## 3. Fencing prerequisites (manager)

### 3.1 Node not “reboot capable”

- **Detection:** **`isNodeRebootCapable`** — missing SNR **agent pod** on node via **`GetSelfNodeRemediationAgentPod`**, or node annotation **`is-reboot-capable.self-node-remediation.medik8s.io`** ≠ **`true`**.
- **Behaviour:** **`prepareReboot`** returns error **“Node is not capable to reboot itself”** → exponential backoff; avoids deleting workloads while node might still run workloads unsafely.

### 3.2 Peer / API false positives (agent)

- **Detection:** **`ApiConnectivityCheck`** fails **`/readyz`** repeatedly.
- **Behaviour:** Until **`MaxApiErrorThreshold`**, errors ignored. Above threshold, **peer quorum** determines if node is unhealthy. If the number of discovered peers is **below** **`MinPeersForRemediation`** (this is also what happens with **zero** peers whenever **`MinPeersForRemediation` > 0**, which is the default), the node is treated as **healthy** to avoid a wrong reboot (**`HealthyBecauseNoPeersWereFound`**). Only once that gate is passed can the **zero-peers** path be reached at all—so **isolated** node with **zero** peers is **unhealthy** (**`UnHealthyBecauseNodeIsIsolated`**) **only when `MinPeersForRemediation` == 0**; with the default (**`1`**), zero peers is always **healthy**.
- **Failure domains:** with **`peerTopologyKey`**, **ApiError** answers from peers in the node's own domain are ignored (the > 50% rule then counts the peers outside of the domain) when a strict majority of the control plane and at least **`MinPeersForRemediation`** peers are outside of the domain: a domain cut from the rest of the cluster reboots (**`UnHealthyBecauseNodeIsIsolated`**) once **`MaxTimeForNoPeersResponse`** elapses. A domain holding at least half of the control plane keeps the unchanged evaluation.
- **Outcome:** Possible **self-reboot** via **`Rebooter`** only when **`isConsideredHealthy()`** is false — see **`internal/apicheck/check.go`**.

### 3.3 Control-plane diagnostics (agent)

- **Context:** On **control-plane** nodes, **`controlplane.Manager`** combines worker **peer** answers with **HTTP** diagnostics (**`endpointHealthCheckUrl`** when set), **kubelet** reachability, and **ping** to other control-plane machines.
- **Behaviour:** A bad **URL**, network partition, or misconfigured endpoint can make **healthy vs unhealthy** decisions **flaky** or **misleading** compared to worker-only paths.
- **Ops:** Verify **`SelfNodeRemediationConfig.spec.endpointHealthCheckUrl`**, connectivity, and agent logs on the control-plane node.

---

## 4. Remediation execution

### 4.1 NHC timeout annotation

- **Detection:** **`remediation.medik8s.io/nhc-timed-out`** on **`SelfNodeRemediation`**.
- **Behaviour:** **`remediationTimeoutByNHC`**; cleanup paths — remove **out-of-service** taint if applicable; **`recoverNode`** removes **NoSchedule** taint and **finalizer** when deleting.

### 4.2 Strategy-specific stuck states

- **`OutOfServiceTaint`:** If pods / attachments not drained before **`timeAssumedRebooted + OutOfServiceTimeoutDuration`**, timer logic may remove **OOS** taint when CR is deleting and node considered healthy again — see **`isResourceDeletionExpired`** / **`removeOutOfServiceTaint`** paths.

### 4.3 Watchdog / reboot failures

- **Detection:** **`WatchdogRebooter.Reboot`** errors on unexpected watchdog **Status**; software reboot **`Run`** errors logged.
- **Behaviour:** When every software reboot method fails, **`softwareReboot`** returns an error naming each failed method; the API check logs it and the remediation controller returns it, so the agent reconcile is retried. The retry does not hold back the manager: once **`timeAssumedRebooted`** passes it moves the remediation to the reboot-completed phase, the agent stops attempting the reboot, and node resources are removed although the node may not have rebooted.

### 4.4 Agent reboot skipped as duplicate

- **`didIRebootMyself`** compares **Linux uptime** vs SNR **creation time** — if host already rebooted once in this lifecycle, avoids second reboot.

### 4.5 Safe timing vs calculated minimum

- **Symptom:** Workloads or **VolumeAttachments** still attached when cleanup runs, or fencing/cleanup feels **too early** or **too late** relative to an expected reboot.
- **Behaviour:** **`status.timeAssumedRebooted`** comes from **`RebootDurationCalculator`**: effective wait is the **max** of **`safeTimeToAssumeNodeRebootedSeconds`** (only if **not below** the computed minimum) and a **minimum** derived from **`(apiCheckInterval + apiServerTimeout) × maxApiErrorThreshold`**, peer intervals, **`MaxTimeForNoPeersResponse`**, and the node **watchdog-timeout** annotation — see **`../ARCHITECTURE.md`** (Safe timing).
- **Ops:** Tune config intervals and **`safeTimeToAssumeNodeRebootedSeconds`**; confirm the node **`self-node-remediation.medik8s.io/watchdog-timeout`** annotation matches hardware expectations.

---

## 5. Observable signals

| Signal | Meaning |
|--------|---------|
| **`SelfNodeRemediation.status.conditions`** | **Processing**, **Succeeded**, **Disabled** — orchestrator contract for NHC |
| **`SelfNodeRemediation.status.phase`** | **Fencing-Started**, **Pre-Reboot-Completed**, **Reboot-Completed**, **Fencing-Completed** |
| **`status.lastError`** | Last reconcile error string |
| **Events** on SNR / Node | e.g. **RemediationStarted**, **AddNoSchedule**, **NodeReboot**, **DeleteResources**, **RemoveFinalizer** |
| **Node taints** | **`remediation.medik8s.io/self-node-remediation`** (NoSchedule); **`node.kubernetes.io/out-of-service`** (when strategy uses OOS) |
| **Node annotations** | **`is-reboot-capable.self-node-remediation.medik8s.io`**, **`self-node-remediation.medik8s.io/watchdog-timeout`** |
