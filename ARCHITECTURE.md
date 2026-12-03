# Self Node Remediation (SNR) — Architecture

## High level

SNR ships as **one Go module** with **two runtime modes**:

| Mode | Flag | Runs where | Primary responsibility |
|------|------|------------|-------------------------|
| **Manager** | `--is-manager` | Operator deployment | Webhooks, **`SelfNodeRemediationConfig`** reconciliation (DaemonSet install), default config/template helpers, **`SelfNodeRemediation` reconciler** without reboot |
| **Agent** | *(default)* | DaemonSet on each node | Watchdog + **API connectivity check** + **peers** + **gRPC peer-health server** + **`SelfNodeRemediation` reconciler** that **reboots** when phase allows |

---

## Entry point (`cmd/main.go`)

- **controller-runtime** `Manager`: metrics, health probes, optional **webhooks** on port **9443** (TLS; OLM may inject certs under `/apiserver.local.config/certificates`).
- **`InitOutOfServiceTaintFlagsWithRetry`**: probes Kubernetes version to set **`IsOutOfServiceTaintSupported`** / **`IsOutOfServiceTaintGA`** (`internal/utils/taints.go`) — affects **`Automatic`** remediation strategy selection.
- **Manager path** registers webhooks for **`SelfNodeRemediationConfig`**, **`SelfNodeRemediationTemplate`**, **`SelfNodeRemediation`**; adds **`SelfNodeRemediationConfigReconciler`**; **`snrconfighelper`** default config initializer; **`template.Creator`**; **`SelfNodeRemediationReconciler`** with **`IsAgent: false`**.
- **Agent path** requires **`MY_NODE_NAME`** from the DaemonSet environment (sourced from `spec.nodeName`; the process exits with status 1 if empty)—it does not set this value itself; initializes **watchdog** (`internal/watchdog`); updates **node annotations** (`is-reboot-capable.self-node-remediation.medik8s.io`, watchdog timeout); starts **`peers.Peers`**; **`apicheck.ApiConnectivityCheck`**; **`controlplane.Manager`** (for control-plane nodes); **`SelfNodeRemediationReconciler`** with **`IsAgent: true`** and **`Rebooter`**; **`peerhealth.Server`** (gRPC on **`HOST_PORT`** env, default port aligned with **`SelfNodeRemediationConfig.spec.hostPort`**, typically **30001**).

---

## Remediation reconciler (`internal/controller/selfnoderemediation_controller.go`)

### Manager (`ReconcileManager`)

- Loads **`SelfNodeRemediation`** CR; if **`SelfNodeRemediationConfig`** is missing → sets **`Disabled`** condition and stops.
- Respects **NHC timeout** annotation **`remediation.medik8s.io/nhc-timed-out`**: stops remediation and updates conditions / cleanup.
- Resolves **target node** via **`internal/controller/owner_and_name.go`**:
  - Owner **NodeHealthCheck** → node name from **`remediation.medik8s.io/node-name`** or **CR `.metadata.name`**.
  - Owner **Machine** → **`Machine.status.nodeRef.name`** (OpenShift Machine API).
  - Else → annotation or CR name.
- Honors **`remediation.medik8s.io/exclude-from-remediation`** label on Node **`true`** → skip.
- **Strategy selection** — see below.
- **Phase machine** (`.status.phase`):
  - **Fencing-Started**: ensure node **can reboot** (agent pod + **`is-reboot-capable`** annotation); add **finalizer**; apply **NoSchedule** taint **`remediation.medik8s.io/self-node-remediation`**; compute **`status.timeAssumedRebooted`** via **`RebootDurationCalculator`**; record the node's identity, **`metadata.uid`** as **`status.nodeUID`** and **`status.nodeInfo.bootID`** as **`status.beforeBootID`**; advance to **Pre-Reboot-Completed**.
  - **Pre-Reboot-Completed**: wait until **`timeAssumedRebooted`** has passed (assumes agent rebooted the node). With **`requireBootIDChange`** in the config, the release waits for proof of the reboot instead, which releases the node as soon as it is there, also before **`timeAssumedRebooted`**, while the safe time alone never does: the node reports a boot ID different from **`status.beforeBootID`**, or its agent sets **`status.nodeRebootConfirmedAt`** (the agent skips its reboot when the node's uptime is shorter than the remediation's age, and records that, so a node that rebooted before its boot ID was recorded is not waited for forever); re-checked every **30s** (**`BootIDRecheckInterval`**); a node that never comes back keeps its resources. Both proofs are taken only from the node the reboot was prepared for: a Node object with the same name but a UID different from **`status.nodeUID`** is another node that replaced it, so its boot ID is not compared and its agent does not confirm the reboot, and the remediation stays in **Pre-Reboot-Completed** (the replaced node may still run) until NHC times it out. Without a recorded boot ID only **`status.nodeRebootConfirmedAt`** proves the reboot: the safe time alone is no proof under the gate, since the watchdog may be armed only for the reboot on the node whatever the configuration said at preparation, and a node whose agent kept the device closed was not reset when the agent died. The gate is on when **`requireBootIDChange`** is on now, or when the reboot was prepared with **`armWatchdogOnlyForReboot`** on, which is recorded on the remediation at preparation (**`status.rebootProofRequired`**) and read from there, not from the current configuration, so a remediation prepared under the option keeps waiting for proof after the option is turned off, while the agent DaemonSet may still be rolling; a remediation without the field (older manager) follows the current configuration.
  - **Reboot-Completed**: run strategy-specific resource cleanup (**delete pods, then wait for VolumeAttachments to clear** or **out-of-service taint** workflow).
  - **Fencing-Completed**: remove **NoSchedule** taint; remove **finalizer** on delete; set **Succeeded** conditions.

### Agent (`ReconcileAgent`)

- Confirms this **`SelfNodeRemediation`** targets **`MY_NODE_NAME`** (or owning Machine) via **`IsSNRMatching`**.
- Only when phase is **Pre-Reboot-Completed**, calls **`rebootIfNeeded`** — uses **`Rebooter`** (watchdog / software reboot). Manager pod **never** calls **`Rebooter`**.

---

## Remediation strategies

Implemented on **`SelfNodeRemediation.spec.remediationStrategy`**:

| Strategy | Behavior |
|----------|-----------|
| **`ResourceDeletion`** | After reboot window, **`resources.DeletePods`** force-deletes only **Pods** on the node; it does **not** delete **VolumeAttachments** directly—**`isResourceDeletionCompleted`** instead polls and waits for both pods and VolumeAttachments to clear before advancing. |
| **`OutOfServiceTaint`** | Applies **`node.kubernetes.io/out-of-service`** (`NoExecute`); relies on Kubernetes **GA** semantics for forced volume detach where enabled; uses **timer** **`OutOfServiceTimeoutDuration`** ( **1 minute** in controller) for edge cases when deletion does not complete. |
| **`Automatic`** | At reconcile time: if **`IsOutOfServiceTaintGA`** is **true** (Kubernetes **1.28+** GA path in code), use **`OutOfServiceTaint`**; else **`ResourceDeletion`**. |

> **Note:** CRD field comments may mention 1.26 for out-of-service; the **Automatic** branch in code keys off **`IsOutOfServiceTaintGA`**, not merely “supported”.

---

## API connectivity and peers (`internal/apicheck`, `internal/peers`, `internal/peerhealth`)

- Agent polls **`/readyz?exclude=shutdown`** on the API server on **`ApiCheckInterval`** with **`ApiServerTimeout`**.
- Consecutive failures increment a counter; below **`MaxApiErrorThreshold`**, the node is still treated as healthy.
- Above threshold, **worker peers** are consulted via **gRPC** (`peerhealth` client/server) to see if a **`SelfNodeRemediation`** exists for this node — peers answer using Kubernetes API + **`IsSNRMatching`** logic.
- **`MinPeersForRemediation`**: if not enough peer addresses are discovered, the implementation **avoids** declaring unhealthy (reduces false-positive reboots). **Isolated** node scenarios may still mark unhealthy when peers cannot be contacted (**`UnHealthyBecauseNodeIsIsolated`**).
- **Peer lists** (`internal/peers`, refreshed every **`peerUpdateInterval`**): worker peers are the nodes labeled **`node-role.kubernetes.io/worker`**; control-plane peers are the nodes labeled **`node-role.kubernetes.io/control-plane`** or **`node-role.kubernetes.io/master`**.
- **`PeerTopologyKey`** (optional, **`PEER_TOPOLOGY_KEY`** env): `peers` also records the failure domain (value of that node label) of every peer and control-plane node. When a strict majority of the control-plane nodes and at least **`MinPeersForRemediation`** peers are outside of the node's domain, **ApiError** answers from same-domain peers are ignored and the > 50% control-plane-failure majority is computed over the peers outside of the domain; otherwise the evaluation is unchanged.
- **`controlplane.Manager`** (`internal/controlplane`): on control-plane nodes, “healthy?” combines worker peer responses with **diagnostics** (configurable **endpoint URL**, kubelet reachability, ping to other control-plane machines).

---

## Reboot path (`internal/reboot`, `internal/watchdog`)

- **`WatchdogRebooter`**: prefers **stopping watchdog feed** to trigger hardware reset; if no watchdog, watchdog malfunction, or stuck **Triggered** state beyond **`TimeToAssumeRebootHasStarted` (30s)**, falls back to **software reboot**, trying multiple commands **in order** until one succeeds: **`systemctl reboot --force --force`** (direct, then via **`nsenter`**), **`reboot -f`** (direct, then via **`nsenter`**), and finally **`nsenter`** + **`echo b > /proc/sysrq-trigger`** as the **last resort** (the `reboot(2)`-based methods respect PID-namespace isolation; sysrq bypasses it).
- **`IsSoftwareRebootEnabled`** in **`SelfNodeRemediationConfig`** gates whether software reboot is allowed when watchdog cannot be used.
- **`ArmWatchdogOnlyForReboot`** (opt-in): the agent finds the device at start but keeps it **closed** (**`Standby`** state), publishing the timeout read from sysfs (**`/sys/class/watchdog/<dev>/timeout`**, after resolving the configured path), **`is-reboot-capable=true`** and **`watchdog-mode.self-node-remediation.medik8s.io`****`=standby`** (**`armed`** for an agent that arms and feeds the device at start, **`malfunction`** for a device that cannot be used; the value is the mode the agent started in and is not updated when a device on standby is armed for a reboot, since the agent may have no API access by then); a timeout that cannot be read is handled like a device that fails to start: **`Malfunction`**, so the node is reboot-capable only through **software reboot** when that is enabled (timeout published as `0`, as for any malfunctioning watchdog today), and a start error when software reboot is disabled; **`Stop()`** then **opens the device without feeding it**, so it fires after its timeout. A killed or crashed agent never resets its node. Without the option the watchdog is **armed and fed at start**, and losing the agent reboots the node after the timeout; that reset is also the only fence for a node whose agent died after the manager prepared its reboot, so the option requires **`RequireBootIDChange`** (the validating webhook refuses **`armWatchdogOnlyForReboot`** without it). The two settings form one option: the watchdog is armed only for the reboot, and the workloads are released only on proof of the reboot.

---

## Safe timing (`internal/reboot/calculator.go`)

- **`GetRebootDuration`**: max of user **`safeTimeToAssumeNodeRebootedSeconds`** (if set and **not below** minimum) and a **calculated minimum** from **`(ApiCheckInterval + ApiServerTimeout) × MaxApiErrorThreshold`**, peer timeouts, **`MaxTimeForNoPeersResponse`** (**30s** default, now overridable via **`SelfNodeRemediationConfig.spec.maxTimeForNoPeersResponse`**) floor for peer interaction, and node **watchdog timeout** annotation **`self-node-remediation.medik8s.io/watchdog-timeout`**.

---

## Custom resources (`api/v1alpha1/`)

| CRD | Purpose |
|-----|---------|
| **`SelfNodeRemediation`** (`snr`) | Per-node remediation instance; **Processing/Succeeded/Disabled** conditions; **phase**, **timeAssumedRebooted**, **lastError**. |
| **`SelfNodeRemediationConfig`** (`snrconfig`) | Operator namespace singleton **`self-node-remediation-config`**: watchdog path, intervals, thresholds, **hostPort**, tolerations, **minPeersForRemediation**, **peerTopologyKey**, etc. |
| **`SelfNodeRemediationTemplate`** (`snrt`) | Template for NHC — default **`self-node-remediation-automatic-strategy-template`** with **`Automatic`** strategy. |

---

## Coexistence (related operators)

**Storage-Based Remediation (SBR)** and SNR both use the **watchdog** and node-level fencing semantics. Running **two** fully active watchdog-owning remediation flows on the **same** node is **unsafe** without explicit product guidance; common patterns use **SBR detect-only** plus SNR remediation, or a **single** remediator. See **`docs/overview.md`** and **`docs/runbook.md`** §7.

---

## Networking and TLS

- Agents expose **gRPC** on **host port** ( **`HOST_PORT`** env / **`spec.hostPort`** ) for peer health checks — cluster firewall must allow **node ↔ node** traffic on that port.
- **TLS** for gRPC uses certificates provided via **`internal/certificates`** (Kubernetes Secret storage, reader from operator namespace).
