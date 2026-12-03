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

Config defaults (override via **`SelfNodeRemediationConfig`**): **`apiCheckInterval`** default **15s**, **`apiServerTimeout`** **5s**, **`maxApiErrorThreshold`** **3**, **`peerUpdateInterval`** default **15m**, **`hostPort`** default **30001**, **`minPeersForRemediation`** default **1**, **`maxTimeForNoPeersResponse`** default **30s**, **`peerTopologyKey`** default empty, **`armWatchdogOnlyForReboot`** default **false**, **`requireBootIDChange`** default **false**.

---

## 1. Configuration and enablement

### 1.1 No `SelfNodeRemediationConfig`

- **Detection:** Config CR **`self-node-remediation-config`** absent or deleting in operator namespace.
- **Behaviour:** **`Disabled`** condition on **`SelfNodeRemediation`**; remediation does not proceed (**`isConfigurationExist`**).
- **Ops:** Create/restore config; verify operator reconciliation.

---

## 2. Target node resolution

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
- **Agent killed or crashed:** by default the watchdog is armed and fed from agent start, so the node **resets after the watchdog timeout** (60s with softdog) whenever the agent process dies, including an operator killing the pod. With **`armWatchdogOnlyForReboot`** the device stays closed (**`Standby`**) and nothing happens. Note that this accidental reset is also the only fence for a node whose agent died after the manager prepared its reboot: with the option, such a node may still be running when the safe time passes, which is why the option requires **`requireBootIDChange`** (the webhook refuses **`armWatchdogOnlyForReboot`** on its own): the release then waits for proof of the reboot, see the **`requireBootIDChange`** entry in 4.5. A failure to open the device at reboot time shows as **`Malfunction`** and falls back to software reboot.

### 4.4 Agent reboot skipped as duplicate

- **`didIRebootMyself`** compares **Linux uptime** vs SNR **creation time** — if host already rebooted once in this lifecycle, avoids second reboot.

### 4.5 Safe timing vs calculated minimum

- **Symptom:** Workloads or **VolumeAttachments** still attached when cleanup runs, or fencing/cleanup feels **too early** or **too late** relative to an expected reboot.
- **Behaviour:** **`status.timeAssumedRebooted`** comes from **`RebootDurationCalculator`**: effective wait is the **max** of **`safeTimeToAssumeNodeRebootedSeconds`** (only if **not below** the computed minimum) and a **minimum** derived from **`(apiCheckInterval + apiServerTimeout) × maxApiErrorThreshold`**, peer intervals, **`MaxTimeForNoPeersResponse`**, and the node **watchdog-timeout** annotation — see **`../ARCHITECTURE.md`** (Safe timing).
- **Ops:** Tune config intervals and **`safeTimeToAssumeNodeRebootedSeconds`**; confirm the node **`self-node-remediation.medik8s.io/watchdog-timeout`** annotation matches hardware expectations.
- **`requireBootIDChange`:** when set, proof that the node rebooted is the release trigger and the safe time alone is not: the node is released as soon as the proof is there, also before **`timeAssumedRebooted`** (a node that is already back is not left to start pods that a later release would remove), and never without it. The proof is a **`status.nodeInfo.bootID`** different from **`status.beforeBootID`**, or **`status.nodeRebootConfirmedAt`** set by the node's agent when it finds the node's uptime shorter than the remediation's age (the case of a node that rebooted before its boot ID was recorded, whose boot ID will never change); re-checked every **30s**, from the moment the reboot is prepared. **`status.nodeRebootConfirmedAt`** is the weaker of the two proofs: it is the agent reporting its own uptime, while a boot ID change is reported by the Node itself. Both proofs count only from the node the reboot was prepared for: its **`metadata.uid`** is recorded as **`status.nodeUID`**, and a Node object with the same name but another UID (a node that registered under the name of the deleted one, while the remediated node may still run) neither releases the workloads with its boot ID nor confirms the reboot through its agent. A remediation that stays in **Pre-Reboot-Completed** long after **`timeAssumedRebooted`** means the node did not reboot or did not come back (reboot failed, agent died after preparation, node powered off), or that the Node object was replaced under the same name (**`status.nodeUID`** differs from the node's **`metadata.uid`**): act on the node, or delete the remediation. Waiting is intentional in that case: a deleted or replaced Node object does not prove that the machine is off, and with the watchdog armed only for the reboot nothing else would have reset it. If the Node object is deleted and no node takes its name, the manager finds no node to act on: it sets **`RemediationSkippedNodeNotFound`** on the remediation, records the error in **`status.lastError`**, and releases nothing itself (Kubernetes removes the pods of a Node object that is gone), until NHC times the remediation out or it is deleted. Without a recorded **`status.beforeBootID`** (node reporting none, or a remediation created before the CRD carried the field) the gate waits for **`status.nodeRebootConfirmedAt`**, which the agent sets once the node is back (its uptime is shorter than the remediation's age); the safe time alone is no proof, since the watchdog may be armed only for the reboot on the node whatever the configuration said when the reboot was prepared, and a node whose agent kept the device closed was not reset when the agent died; a node that never comes back keeps its workloads. The gate is on when **`requireBootIDChange`** is on now, or when the reboot was prepared with **`armWatchdogOnlyForReboot`** on: that is recorded on the remediation at preparation (**`status.rebootProofRequired`**) and read from there, so turning the option off does not release a node whose agent still holds the watchdog closed, and turning the options on gates the remediations in progress at once (the agent DaemonSet rolls on the update, the stopping agent disarms the device, and the replacement agent keeps it closed until it reboots the node). Turning the option off still goes in two steps, enforced by the webhook: **`armWatchdogOnlyForReboot: false`** first, then, once the agent DaemonSet has rolled out and every agent arms the watchdog again, **`requireBootIDChange: false`**. Between the steps **`requireBootIDChange`** keeps gating the remediations prepared after the first step, whose nodes may still run an agent with the old template; the rollout wait makes sure that no such agent is left when the gate goes. A remediation without **`status.rebootProofRequired`** (prepared by an older manager) follows the current configuration. Deleting a remediation by hand does not end the wait (the finalizer keeps it, and the workloads are released once the proof arrives); the NHC timeout annotation (**`remediation.medik8s.io/nhc-timed-out`**) plus deletion ends it without releasing anything.

---

## 5. Observable signals

| Signal | Meaning |
|--------|---------|
| **`SelfNodeRemediation.status.conditions`** | **Processing**, **Succeeded**, **Disabled** — orchestrator contract for NHC |
| **`SelfNodeRemediation.status.phase`** | **Fencing-Started**, **Pre-Reboot-Completed**, **Reboot-Completed**, **Fencing-Completed** |
| **`status.lastError`** | Last reconcile error string |
| **Events** on SNR / Node | e.g. **RemediationStarted**, **AddNoSchedule**, **NodeReboot**, **DeleteResources**, **RemoveFinalizer** |
| **Node taints** | **`remediation.medik8s.io/self-node-remediation`** (NoSchedule); **`node.kubernetes.io/out-of-service`** (when strategy uses OOS) |
| **Node annotations** | **`is-reboot-capable.self-node-remediation.medik8s.io`**, **`self-node-remediation.medik8s.io/watchdog-timeout`**, **`watchdog-mode.self-node-remediation.medik8s.io`** (**`armed`**, **`standby`** or **`malfunction`**: how the node's agent runs its watchdog, as the agent reported it once the watchdog had started; absent without a watchdog device) |
