# Accelerator Health Check & Recovery (`accelhealth.google.com`)

Kubernetes Custom Resource Definitions (CRDs) and operator (`health-diag-operator`) for orchestrating NVIDIA GPU health checks, fault attribution, and node recovery. It runs `gpu-health-recovery` continuously on the GPU nodes you select, records each node's result in the cluster, puts a quarantine label or taint on nodes that fail, shows the `kubectl` command for the recommended recovery step, and checks the node again after that step.

## How It Works

The `accelhealth.google.com/v1alpha1` API group defines three cluster-scoped resources. This preview implements `Passive` jobs, which check continuously, and the `Recommend` remediation mode, in which you trigger the recovery step:

| Kind | Short Name | Description |
| :--- | :--- | :--- |
| **`Diagnostic`** | `diag` | Immutable health-check definition with `acceleratorFamily` and pod `template`. The built-in `Diagnostic` runs `gpu-health-recovery` continuously. |
| **`DiagnosticJob`** | `djob` | Runs `Passive` Diagnostics on nodes matching `target.nodeSelector`, with a remediation policy. |
| **`DiagnosticReport`** | `drep` | Per-node report keyed by `nodeName` and created by the node agent, with the latest results and recovery status conditions. |

1. For each `DiagnosticJob`, the operator creates a DaemonSet in the `accelhealth-system` namespace that runs the check on the selected nodes, with a node agent container in each pod.
2. The node agent writes each result to the node's `DiagnosticReport`.
3. When a check fails, the operator quarantines the node: it sets the label `accelhealth.google.com/unhealthy=true`, adds a taint if the `DiagnosticJob` is configured for one, and puts the recommended recovery command on the node. It never evicts running pods.
4. After the recovery step, the check runs again. When it passes, the operator lifts the quarantine; otherwise, it escalates to the next recommended recovery action on the ladder.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="../docs/images/kubernetes-recovery-loop-dark.svg">
    <img alt="DiagnosticJob runs gpu-health-recovery Diagnostic on nodes. On a pass (Passed), the node stays unquarantined or its quarantine is lifted. On a failure (Failed), the operator quarantines the node and recommends a recovery step such as RebootOS, ReportAndRepair, TriggerMaintenance, or Hold; after GKE-managed recovery triggers and a reboot, the operator re-checks automatically, or else you annotate recovery-performed." src="../docs/images/kubernetes-recovery-loop-light.svg" width="920">
  </picture>
</p>

---

## Prerequisites

- A Kubernetes cluster with an A4X or A4X Max node pool that has the NVIDIA driver installed. (The bundled manifests and `gpu-health-recovery` integration target GKE Container-Optimized OS nodes and Compute Engine node identity; non-GKE clusters require adapting the `Diagnostic` mounts and node selectors and using custom checks.)
- `kubectl` access to the cluster with permission to create CRDs, cluster roles, and admission policies (for example, `cluster-admin`).
- Docker with Buildx, and a container registry that the cluster can pull from, such as Artifact Registry. No pre-built public images are published yet, so build and push both images from this repository.
- On GKE 1.37 and later, the recommended recovery labels trigger GKE-managed recovery directly: [`cloud.google.com/perform-reboot`](https://docs.cloud.google.com/kubernetes-engine/docs/troubleshooting/gpus#reboot-guest-os) (`RebootOS`), [`cloud.google.com/perform-maintenance`](https://docs.cloud.google.com/kubernetes-engine/docs/concepts/handle-disruption-gpu-tpu) (`TriggerMaintenance`), and [`cloud.google.com/fault-behavior`](https://docs.cloud.google.com/ai-hypercomputer/docs/manage/manage-gke-clusters#report-faulty-hosts-how-to) (`ReportAndRepair`); on earlier GKE versions or for recovery outside GKE, perform the recovery and mark the node with `accelhealth.google.com/recovery-performed` as in [step 4 of Quick Start](#quick-start).

---

## Install

Run the following from the top of your `cluster-toolkit` checkout. The later commands, including those under Quick Start and Uninstall, run in the same shell and directory.

1. **Build and push the images.** One image (`health-diag-operator`, built from [`health-diag-operator/Dockerfile`](health-diag-operator/Dockerfile)) bundles the operator and node-agent sidecar; the other (`gpu-health-recovery`, see [`images/gpu-health-recovery/README.md`](images/gpu-health-recovery/README.md)) runs the passive health check. Replace `<registry>/<repository>` with your registry path, for example `us-docker.pkg.dev/my-project/my-repo`. A4X and A4X Max nodes are `linux/arm64`.

   ```bash
   cd community/goog-gpu-health-recovery/kubernetes
   REPO="<registry>/<repository>"
   TAG="$(git rev-parse --short HEAD)"

   docker buildx build --platform linux/arm64,linux/amd64 \
     -f health-diag-operator/Dockerfile \
     -t "$REPO/health-diag-operator:$TAG" --push .
   docker buildx build --platform linux/arm64,linux/amd64 \
     --build-context ghr=../gpu-health-recovery --build-arg GHR_VERSION="$TAG" \
     -t "$REPO/gpu-health-recovery:$TAG" --push images/gpu-health-recovery
   ```

2. **Install the CRDs and the operator.** Apply the CRDs (or use Kustomize with `kubectl apply -k apis/config/crd/`), confirm they are established, and deploy the operator into `accelhealth-system`. The `sed` command replaces the `<YOUR_REGISTRY>/<YOUR_REPO>/...:<TAG>` placeholders in [`deploy/health-diag-operator/operator.yaml`](deploy/health-diag-operator/operator.yaml) with your images.

   ```bash
   kubectl apply -f apis/config/crd/bases/
   kubectl get crd \
     diagnostics.accelhealth.google.com \
     diagnosticjobs.accelhealth.google.com \
     diagnosticreports.accelhealth.google.com
   sed "s|<YOUR_REGISTRY>/<YOUR_REPO>|$REPO|; s|<TAG>|$TAG|" \
     deploy/health-diag-operator/operator.yaml | kubectl apply -f -
   kubectl rollout status -n accelhealth-system deployment/health-diag-operator
   ```

### Non-GKE Kubernetes Clusters

The sample manifest targets GKE Container-Optimized OS nodes by default. On a self-managed Kubernetes cluster running on Compute Engine (such as Ubuntu), update [`deploy/gpu-health-recovery/a4x-diagnostic-passive.yaml`](deploy/gpu-health-recovery/a4x-diagnostic-passive.yaml) before applying:

- **NVIDIA driver path:** Point the `nvidia-install-dir` volume `hostPath` at a driver-only directory on your host instead of `/home/kubernetes/bin/nvidia`, or append the host driver paths to the end of `PATH` and `LD_LIBRARY_PATH` (for example `/host/usr/bin` and `/host/usr/lib/aarch64-linux-gnu`) so they do not shadow the container's `/usr/local/bin/journalctl` wrapper or container libraries.
- **Node selector:** Update `DiagnosticJob.spec.target.nodeSelector` from `cloud.google.com/gke-accelerator` to the label identifying your GPU nodes.
- **Recovery:** Run the non-GKE command shown in `DiagnosticReport` (`RecoveryRecommended.message`), then annotate the node with `accelhealth.google.com/recovery-performed=<Action>` so checks resume.

---

## Quick Start

1. **Start the health check.** Replace the image placeholders in [`deploy/gpu-health-recovery/a4x-diagnostic-passive.yaml`](deploy/gpu-health-recovery/a4x-diagnostic-passive.yaml), apply it, and inspect the job, DaemonSet, pods, and per-node reports:

   ```bash
   sed "s|<YOUR_REGISTRY>/<YOUR_REPO>|$REPO|; s|<TAG>|$TAG|" \
     deploy/gpu-health-recovery/a4x-diagnostic-passive.yaml | kubectl apply -f -
   kubectl get diag,djob,drep
   kubectl get ds,pods -n accelhealth-system -l accelhealth.google.com/diagnostic-job -o wide
   ```

   This creates:
   - `Diagnostic` `gpu-health-tests-3m`: runs `gpu-health-recovery` in a loop with a 3-minute interval (`INTERVAL_SECONDS=180`) by default.
   - `DiagnosticJob` `gpu-health-test-run`: a `Passive` job targeting `nvidia-gb200` and `nvidia-gb300` nodes in `Recommend` mode with `Label` quarantine.

2. **Read the results.** Each node gets a `DiagnosticReport` named after the node with per-`Diagnostic` outcomes and a `RecoveryRecommended` condition. The first result appears within a few minutes:

   ```bash
   kubectl get drep -o custom-columns='NODE:.metadata.name,RESULT:.status.results[*].outcome,ACTION:.status.conditions[?(@.type=="RecoveryRecommended")].reason'
   ```

   ```text
   NODE                              RESULT   ACTION
   gke-demo-a4x-pool-0a1b2c3d-x4y5   Passed   NoRecoveryNeeded
   gke-demo-a4x-pool-0a1b2c3d-z6w7   Failed   RebootOS
   ```

   - **`Passed`:** No check failed and at least one passed (`RecoveryRecommended` is `False` with reason `NoRecoveryNeeded`). If some checks could not run, the result's message lists them.
   - **`Failed`:** `errorCode` lists the failed check IDs, `message` lists the failure details, and `RecoveryRecommended` is `True` with the recommended recovery action (`ACTION`) as `reason` and recovery commands for both GKE and non-GKE clusters in `RecoveryRecommended.message`. The sample job labels the node as unhealthy (it does not taint or block new pods by default; see [Node Quarantine](#node-quarantine) to configure tainting), and `kubectl describe drep <node>` shows the failed checks and the instructions.
   - **`Unknown`:** The health check did not produce a report because of a usage error, plugin failure, or timeout (`errorCode: HealthCheckError`). `RecoveryRecommended` and any existing quarantine stay unchanged, and the result's message says why.

3. **Recover a quarantined node.** List the quarantined nodes with their recommended action and its command:

   ```bash
   kubectl get nodes -l accelhealth.google.com/unhealthy=true -o custom-columns='NODE:.metadata.name,ACTION:.metadata.labels.accelhealth\.google\.com/recommended-action,COMMAND:.metadata.annotations.accelhealth\.google\.com/recommended-command'
   ```

   Stop or move the GPU workloads on the node, then follow `ACTION` and `COMMAND` (also shown in `RecoveryRecommended.message`):

   - **`RebootOS`:** on GKE, run the printed `kubectl label node <node> cloud.google.com/perform-reboot=true` command to reboot the node; on non-GKE clusters, run the reboot command from `RecoveryRecommended.message`.
   - **`ReportAndRepair`:** on GKE, run the printed `kubectl patch node <node> --type=merge -p '...'` command (sets `cloud.google.com/fault-behavior` and `cloud.google.com/fault-description`) to report the node as faulty for repair or replacement; if `COMMAND` is empty or exceeds the annotation cap, get it from `kubectl describe drep <node>`. On non-GKE clusters, run the `gcloud compute instances report-host-as-faulty` command from `RecoveryRecommended.message`.
   - **`TriggerMaintenance`:** on GKE, run the printed `kubectl label node <node> cloud.google.com/perform-maintenance=true` command to approve pending host maintenance; on non-GKE clusters, run the `gcloud compute instances perform-maintenance` command from `RecoveryRecommended.message`.
   - **`Hold`:** keep the node out of service while the fault is handled out of band; there is no command to run.

4. **Unquarantine the node.** If you use a GKE-managed recovery action above (the operator observes `cloud.google.com/perform-reboot`, `cloud.google.com/perform-maintenance`, or `cloud.google.com/fault-behavior` followed by a node reboot), the operator automatically re-checks the node and lifts the quarantine once it passes.

   Otherwise — after a `Hold`, or after a recovery step performed on an earlier GKE version or outside GKE (for example, a manual reboot) — run `kubectl annotate node <node> accelhealth.google.com/recovery-performed=<ACTION>` with the value from the `ACTION` column so that checks resume and the node is unquarantined on a pass.

---

## Node Quarantine

When a `DiagnosticJob` sets `spec.remediation.quarantineActions` and one of its `Diagnostic` resources fails, the operator quarantines the affected node (see [step 3 of Quick Start](#quick-start) to list quarantined nodes):

- **Node markings:** Sets label `accelhealth.google.com/unhealthy=true`, sets `accelhealth.google.com/recommended-action` to the recommended action, copies the GKE command from `RecoveryRecommended.message` into annotation `accelhealth.google.com/recommended-command` (omitted if longer than 32768 bytes; use `kubectl describe drep <node>` in that case), and adds taint `accelhealth.google.com/unhealthy=true` for `TaintPreferNoSchedule` or `TaintNoSchedule`. It never uses `NoExecute`, so running workloads are not evicted.
- **Precedence and release:** If multiple jobs target a node, the strongest action wins: `TaintNoSchedule` > `TaintPreferNoSchedule` > `Label`. Quarantine clears automatically once every `Diagnostic` in the selecting jobs passes, or when no job with `quarantineActions` targets the node. Manual label or taint removals are re-applied while the node stays unhealthy.
- **Status and events:** Quarantine transitions appear in the `Quarantined` condition on `DiagnosticReport` and as Node events: `NodeQuarantined`, `QuarantineUpdated`, and `NodeReleased`.
- **Taint circuit breaker:** At most `--max-tainted-node-percent` (default 10%, at least one node; 100 disables) of a job's target nodes carry the quarantine taint at once. Additional unhealthy nodes receive only the label with reason `TaintHeldBack`, and the job reports `QuarantinePaused=True` until taint capacity frees up.
- **Selector caveat:** Do not exclude `accelhealth.google.com/unhealthy` or `accelhealth.google.com/recommended-action` in `target.nodeSelector`, or the DaemonSet pod will stop running on quarantined nodes and they will never clear.

---

## Uninstall

Delete the sample first, and wait until the second command lists no nodes, so that the operator can lift its quarantines. Then remove the operator and the CRDs.

```bash
kubectl delete -f deploy/gpu-health-recovery/a4x-diagnostic-passive.yaml
kubectl get nodes -l accelhealth.google.com/unhealthy=true
kubectl delete -f deploy/health-diag-operator/operator.yaml
kubectl delete -f apis/config/crd/bases/
```

---

## Contributing

### Regenerating CRD Manifests & DeepCopy Code

All CRD YAML manifests and `DeepCopy` implementations under [`apis/`](apis/) are generated using `controller-gen`:

```bash
make -C apis generate manifests
```
