<!--
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
-->

# Preflight, Flags & Environment Reference (`cluster-job-submit`)

On-demand reference tables backing [`skills/cluster-job-submit/SKILL.md`](../SKILL.md).

**Canonical sources:** In a source checkout, see `docs/gcluster_job_guide.md` and `docs/gke-advanced-features.md` (omitted from standalone installs). Bundled flag-mapping reference: [`skills/xpk-to-clustertoolkit/references/flag_mappings.md`](../../xpk-to-clustertoolkit/references/flag_mappings.md).

---

## 1. Available `gcluster job` & `gcluster cluster` Subcommands

| Subcommand | Mutates State? | Notes |
| :--- | :--- | :--- |
| `gcluster cluster list\|describe\|info\|volume` | No (**GKE-only**) | Inspect GKE clusters, node pools/machine types, and Toolkit-managed PVCs (`ghpc_role=file-system`). `describe\|info\|volume` require `-c`/`--cluster` and `-l`/`--location` and do not read `gcluster job config` defaults (only `--project` falls back to `gcloud config get-value project`); not supported in `k8s` mode. |
| `gcluster job list` | No | List workloads (`Suspended` while queued; `Running` once admitted even if pods are `Pending`/`ImagePullBackOff`; `--status` is case-sensitive). |
| `gcluster job inspect [--name <n>] [--show] [--output <f>]` | Local log file only | Takes **no positional args** (`cobra.NoArgs`). Always writes `gcluster-inspect-<cluster>-<timestamp>.log` in `cwd` (fallback `~/.gcluster/logs/` or temp dir) unless `--output` is passed; add `-s`/`--show` for stdout. `--filter=pathways-sps` requires `--name`. |
| `gcluster job logs <name>` | No | Fetch logs (`-f`/`--follow`; `--main-only` auto-enables for `>5` pods; `>10` pods prints a Console or pinned `kubectl` hint). |
| `gcluster job config show` | No | Show saved default `project`, `cluster`, and `location`. |
| `gcluster job config set <key> <val>` | Yes (local config) | Keys: `project`, `cluster`, `location`. Running with 0 args opens `$EDITOR` (fallback `nano`) and errors in non-interactive terminals. |
| `gcluster job config unset <key\|all>` | Yes (local config) | Remove a saved key or clear all saved defaults (`all`). |
| `gcluster job gke-template-extract` | Yes (local files) | Extracts default templates to `--output-dir` (default `./gke-templates`). Prompts `Yes/No` only if the **parent dir** is missing; fails on existing files unless `--overwrite` is passed. |
| `gcluster job submit` | Yes (local file with `--dry-run-out`; cluster otherwise) | Submits a `JobSet` or standalone `batch/v1` Indexed `Job`. `--dry-run-out` skips local prereq checks and Crane pushes (generates a predicted URI), **not** live cluster metadata reads (GKE cluster describe / `kubectl` config, or `k8s` inventory discovery), so it is not purely offline. |
| `gcluster job cancel <name>` | Yes (cluster) | Cancel/delete a submitted workload. Also sweeps unused toolkit-managed gateway PVCs/PVs (`gcluster.google.com/managed-by=cluster-toolkit`) across the namespace for `profile=` GCS, `filestore://`, and `nfs://` (the canceled job's own unreferenced gateways are reclaimed immediately; other workloads' gateways referenced or claimed within the 2-minute `gcluster.google.com/last-claimed-at` grace period are preserved; underlying bucket/share data stays intact). On `tpu-slice` clusters, waits up to `120s` for slice teardown. |

---

## 2. Target Context, Prereq Cache & Core Flag Limits

| Source | Where to Look | Extracted Values |
| :--- | :--- | :--- |
| Deployment outputs | `<deployment_dir>/.ghpc/artifacts/<group>_outputs.tfvars` | `cluster_id` = `projects/<project>/locations/<location>/clusters/<cluster>` |
| Expanded blueprint | `<deployment_dir>/.ghpc/artifacts/expanded_blueprint.yaml` | `project_id`, `region`/`zone`, cluster name, `enable_gcsfuse_csi`, node pool names |
| Active `kubeconfig` | `kubectl config current-context` | GKE pattern: `gke_<project>_<location>_<cluster>`; non-GKE context triggers `k8s` mode |
| Live cluster discovery | **GKE:** `gcluster cluster list\|info\|volume`, `gcloud container clusters list`; **`k8s`:** `kubectl get nodes`, `kubectl get pvc -n <ns>` | Cluster names, locations, node pools, machine types, managed PVCs |
| Saved `gcluster job` defaults | `gcluster job config show` | `project`, `cluster`, `location` (`GCLUSTER_ORCHESTRATOR=k8s` bypasses all saved defaults; `--cluster <other-context>` ignores saved `project`/`location`) |

- **Context pinning:** `gcluster job` pins `--context` without mutating global `current-context` (unless `gcloud container clusters get-credentials` must run on GKE). Prefer `kubectl --context <ctx>` over `kubectl config use-context`.
- **Persistent flags:** `-p`/`--project` (GKE only), `-l`/`--location` (GKE only), `-c`/`--cluster` (GKE cluster name or `kubeconfig` context), `--gke-namespace`, `--skip-prereqs` (**skips local workstation checks only**—never cluster add-on probes or interactive prompts).
- **Prereq cache:** `~/.gcluster/job_prereq_state.json` caches cluster project and Artifact Registry project checks independently for 24 hours; local Docker credential config (configure GAR with `gcloud auth configure-docker <region>-docker.pkg.dev --quiet`) and non-GAR `/v2/` checks run on every Crane build.
- **Core submission limits:**
  - `--name`: max `28` chars standard, `22` chars with `--pathways`.
  - `--compute-type`: required on GKE (except `--pathways-run-sps-workload`); optional in `k8s` mode when cluster inventory resolves unambiguously (single pool, single matching GPU pool, or named TPU slice).
  - TPU jobs reject `--num-nodes`; TPU `7x` requires explicit `--topology` (and pipe-separated `cloud.google.com/gke-tpu-topology` like `2x2|4x4` in `--node-constraint` is rejected).
  - `--cpu` and `--memory` are **CPU-only** (rejected for GPU, TPU, and `--pathways` jobs).
  - `A4X` (`gb200-4`) and multi-host TPU `7x` require a `HIGH_THROUGHPUT` workload policy (auto-resolved from the node pool when `--placement-policy` is omitted).
  - **NAP flags:** `--gke-nap-provisioning` (`on-demand|spot|reservation`) and `--gke-nap-reservation` fail fast on static clusters without NAP; `--gke-nap-reservation` requires `--gke-nap-provisioning=reservation`.
  - **Pathways:** `--pathways-gcs-location` is required on all `--pathways` jobs except `--pathways-run-sps-workload`; `--grace-period` applies to worker pods only (`pathways-head` stays at `30s`); `--pathways-max-slice-restarts` defaults to `0` (`4000` with `--pathways-elastic-slices > 0` or `--pathways-headless`, `1000000` with `--pathways-deploy-sps`); all `--pathways` jobs forbid `/tmp` (and `/tmp/sidecar` or subpaths when `--pathways-colocated-python-sidecar-image` is set) on `--mount` and `--gke-mtc-ramdisk-dir`; MTC mounts only on workers (not `pathways-head`); `pathways-head` counts as an extra node, so even single-host TPU slices reject `ReadWriteOnce` PVCs (except single-node `--pathways-run-sps-workload`).
  - **Shared Pathways Service (SPS):** Both `--pathways-deploy-sps` and `--pathways-run-sps-workload` **require `--pathways`** (any `--pathways-*` flag without `--pathways` fails). `--pathways-deploy-sps` deploys an RM-only head + persistent workers (rejects `--image`, `--base-image`, `--build-context`, `--command`, and `--pathways-headless`; defaults `--restarts=30` and prints `<name>-pathways-head-0-0.<name>:29001`). `--pathways-run-sps-workload <name-or-endpoint>` attaches to an existing SPS (defaults `--restarts=0`; terminal proxy without `--image`/`--base-image`/`--build-context` rejects `--mount`; in-cluster with `--image`/`--base-image`; rejects `--pathways-deploy-sps`, `--pathways-headless`, `--compute-type`, `--num-nodes`, `--topology`, `--cpu`, `--memory`, `--gke-mtc-enabled`, `--pathways-server-*`, `--pathways-worker-*`, `--pathways-colocated-python-sidecar-image`, `--pathways-elastic-slices`, `--pathways-max-slice-restarts`, `--ml-diagnostics-image`, `--ml-diagnostics-telemetry-port`).
  - **Colocated Python sidecar:** `--pathways-colocated-python-sidecar-image` auto-matches public `cloud-pathways/colocated_python_sidecar:<tag>` release tags to unset server/proxy images. A **digest-only** public sidecar without a release tag **hard-errors** unless explicit `--pathways-server-image` and `--pathways-proxy-server-image` are passed (`--pathways-deploy-sps` only requires `--pathways-server-image`). **Custom** (non-public) sidecars **warn** and fall back to default `:latest` server/proxy images if unset—pass explicit server/proxy images to avoid version mismatch.
  - **`--restart-on-exit-codes`:** Renders `PodFailurePolicy` (`action: FailJob` on `NotIn`, `restartPolicy: Never`), scoped to container `workload-container` (or 1-indexed `workload-container-1..N` for parallel containers). On Pathways jobs, it attaches to the `pathways-head` replicatedJob—scoped to container `workload-container` on standard Pathways jobs, and **pod-wide** (no `containerName`) on `--pathways-headless` / `--pathways-deploy-sps` (there is no container named `pathways-head`). Include `143` to retry on Spot/Kueue `SIGTERM` preemption.
  - `--image-pull-secret`: auto-attaches matching `dockerconfigjson` secrets in the namespace if omitted; pass `--image-pull-secret=""` to attach none.
  - Standard non-Pathways jobs auto-inject `WORKERS_0_HOSTNAME` and `MASTER_ADDR`.

---

## 3. Kueue (`>= v0.15.2`) & JobSet Preflight Matrix

Environment variables:

- `GCLUSTER_DISABLE_KUEUE=1` — Omit Kueue queueing (caveat: on Kueue `v0.12+` with `LocalQueueDefaulting` enabled and a `default` `LocalQueue`, the webhook still assigns unlabeled workloads to `default`).
- `GCLUSTER_DISABLE_JOBSET=1` — Submit without JobSet (falls back to standalone `batch/v1` Indexed `Job`).
- `GCLUSTER_ORCHESTRATOR=gke|k8s` — Override automatic `kubeconfig` mode detection.
- `GCLUSTER_AIR_GAPPED=true|false` — Override offline connectivity check for missing add-on downloads.
- `GCLUSTER_REFRESH_CREDENTIALS=1` — Force refresh of cached kubeconfig credentials.
- `GCLUSTER_LABEL_SCHEME=tpu-slice|gke|generic` — Override node label-scheme auto-detection in `k8s` mode.
- `GCLUSTER_TELEMETRY_IMAGE` — Override optional ML diagnostics telemetry native sidecar image (**TPU-only**, K8s 1.29+; pair with `--enable-ml-diagnostics`; pass `--ml-diagnostics-image=""` to clear the env override back to the GKE managed webhook; `--ml-diagnostics-telemetry-port` defaults to `8889` and is rejected in managed webhook mode). In `k8s` mode, `--enable-ml-diagnostics` works for TPU (auto-discovering the collector image) and fails for CPU/GPU.

*(Interactive TTY check requires **both** stdin and stdout to be TTYs. `Partial` add-on installs always fail fast without modifying the cluster. On GKE clusters using Dynamic TPU Slicing (`PROVISION_ONLY` / `enable_dynamic_slicing_for_tpus: true` — a `ForceNew` blueprint var), automatic Kueue install/reinstall is **blocked** and must be installed manually; dynamic-slicing detection is scoped to the target queue's Kueue `ClusterQueue` `AdmissionCheck` (falling back to node-pool workload policies when unreadable), so pass `--queue` explicitly on clusters mixing static and dynamic-slicing pools. On `tpu-slice` clusters, missing Kueue is skipped silently for TPU workloads.)*

| Cluster State | Interactive TTY (stdin + stdout) | Non-Interactive (`</dev/null`) | Under `--dry-run-out` | Recommended Agent Action |
| :--- | :--- | :--- | :--- | :--- |
| Kueue `>= v0.15.2`, JobSet installed, active `LocalQueue` exists | Submits cleanly | Submits cleanly | Renders manifest; no cluster mutation | Pass `--queue <name>` + `</dev/null` (after confirmation gate). |
| Kueue and/or JobSet missing (connected GKE) | Shows `[1/2/3]` menu (if Kueue is also outdated, menu runs before reinstall prompt) | **Auto-installs** missing JobSet/Kueue without prompting (fresh Kueue install also auto-creates default `ResourceFlavor`s, `ClusterQueue`, and `LocalQueue`) | Skips add-on probe and renders standard `JobSet` + Kueue YAML unless `GCLUSTER_DISABLE_*` or `GCLUSTER_AIR_GAPPED=true` is set | Ask user first: consent to auto-install with `</dev/null`, or opt out via `GCLUSTER_DISABLE_KUEUE=1` / `GCLUSTER_DISABLE_JOBSET=1`. |
| Kueue and/or JobSet missing (`k8s` mode or air-gapped) | Shows `[1/2/3]` menu if connected `k8s`, else falls back | Skips install; falls back to installed APIs | `k8s` mode probes & adapts to installed APIs (no install) | Confirm Tier-3 limits if JobSet is absent, then run with `</dev/null` (after gate). |
| Kueue `< v0.15.2` (**connected GKE only**; `k8s` skips version check) | Prompts `Yes/No` to reinstall (**deletes all 11 Kueue CRDs & custom resources across all namespaces** + controller Deployment) | Prompts `Yes/No` (EOF cancels; **`yes \|` approves destructive wipe**) | Skips upgrade | **Stop and warn the user.** Never pipe `yes \|`. |
| Missing `LocalQueue` (**GKE, with Kueue installed:** explicit `--queue` or omitted with 0 queues) | Prompts `Yes/No` to create default `ClusterQueue` + `LocalQueue` | Prompts `Yes/No` (EOF cancels) | Skips queue creation | **Stop and ask the user** whether to pick an existing queue, create defaults, or disable Kueue. |
| Missing `LocalQueue` (**`k8s` mode**) | Never prompts: explicit `--queue` fails; omitted with 0 queues submits unqueued | Same as TTY | Explicit `--queue` skips existence check and writes `kueue.x-k8s.io/queue-name` as given; omitted with 0 queues or unreadable API omits the label | Pass an existing `--queue` or confirm unqueued submission. |
| `--dry-run-out <dir>/file.yaml` with missing `<dir>` | Prompts `Yes/No` to create `<dir>` | Prompts `Yes/No` (not TTY-gated: EOF cancels with directory-not-found error; `yes \|` creates `<dir>`) | Same unconditional `Yes/No` prompt (EOF cancels; `yes \|` creates `<dir>`) | Run `mkdir -p <dir>` first. |

### Tier-3 Standalone `batch/v1` Indexed Job Limits (When JobSet Is Absent/Disabled)

- `--pathways` and `--pathways-run-sps-workload` are **rejected** (require JobSet).
- `--num-slices > 1` is **rejected** (requires JobSet).
- Uses `backoffLimit: 0`, so `--restarts` has no effect (silent for default `1`; warning logged for `> 1`).
- Multi-host GKE TPU workloads (`nodes_per_slice > 1`) require pinning a single node pool via `--node-constraint cloud.google.com/gke-nodepool=<node-pool>`.
- On `k8s` `tpu-slice` clusters without JobSet, target an existing `READY` slice via `--node-constraint tpu.google.com/slice-name=<slice>` (also used for static slice reuse with JobSet, e.g., `slice-a|slice-b` for multi-slice).

---

## 4. Storage `--mount` Reference

Format (always quote because `;` separates shell commands):

```text
--mount "<src>;<dest>[;<mode>][;profile=<profile>][;options=<options>][;attributes=<k=v,...>]"
```

| Source (`<src>`) | GKE Mode | `k8s` Mode | Notes |
| :--- | :--- | :--- | :--- |
| `gs://<bucket>[/<path>]` | Yes | **Rejected** | Inline GCSFuse CSI by default. Live runs verify `gcsfuse.csi.storage.gke.io` (warning only on RBAC `403`; skipped under `--dry-run-out`). On flat-namespace (non-HNS) buckets, add `options=implicit-dirs` (logged as a warning on both live runs and `--dry-run-out` unless `GCLUSTER_AIR_GAPPED=true`; hyphenated CSI flags without leading dashes; cannot combine URI `<sub-path>` with `options=only-dir=...`). |
| `gs://<bucket>[/<path>]` with `profile=` | Yes (`>= 1.35.1-gke.1616000`) | **Rejected** | Accepts `training`, `checkpointing`, `serving` (or `gcsfusecsi-*`). Provisions a shared PV/PVC gateway. Under `--dry-run-out`, preflight checks still run as **warnings** (StorageClass, IAM, colocation); Cloud Storage API preflights (IAM, colocation, and inline `implicit-dirs`) are skipped when `GCLUSTER_AIR_GAPPED=true`. `profile=serving` and Rapid Cache (`anywhereCacheZones`) require bucket and cluster in the **same region** + GKE Service Agent bucket IAM. `profile=`, `options=`, and `attributes=` apply to `gs://` only. |
| `filestore://<instance-or-ip>/<share>` | Yes | **Rejected** | Provisions a shared PV/PVC gateway. Calls the Cloud Filestore API during mount processing even under `--dry-run-out` when a GCP project is set. |
| `nfs://<server>/<export>` | Yes | Yes | Provisions a static NFS PV/PVC gateway. Requires cluster-scoped `create persistentvolumes` RBAC; rejects root export `/` and non-`2049` ports. |
| `<pvc-name>[/<sub-path>]` | Yes | Yes | Mounts an existing PVC (optional sub-path). Multi-host jobs (and Pathways jobs other than single-node `--pathways-run-sps-workload`) require `ReadWriteMany` (or `ReadOnlyMany` for `;ro`). |
| `/host/path` | Yes | Yes | Node-local `hostPath` mount. |

- **Access mode default:** `ro` (read-only) across **all** sources and storage profiles. Always pass `;rw` explicitly for checkpoints/outputs (`profile=checkpointing` with default `ro` logs a warning and fails on writes).
- **Blueprint CSI coverage:** Many GKE blueprints under `examples/` omit `enable_gcsfuse_csi: true`—including `examples/ml-gke.yaml`, `examples/gke-g4/gke-g4.yaml`, `examples/gke-a3-highgpu/gke-a3-highgpu.yaml`, and standard `examples/gke-tpu-{v4,v5e,v5p,v6e,7x}/` blueprints (`v6e-advanced` and `7x-advanced` enable it). Always verify `gcsfuse.csi.storage.gke.io` before assuming `gs://` mounts work.

---

## 5. Container Packaging: Cloud Build vs. Crane

| Case | Tool / Flags | Notes |
| :--- | :--- | :--- |
| `Dockerfile`, `requirements.txt`, `pyproject.toml`, `uv.lock`, or C++/CUDA extensions | `gcloud builds submit --tag <uri> .` + `gcluster job submit --image <uri>` | Builds layers and installs dependencies. Never combine `--image` with `--build-context`. |
| Pure-Python script overlay (deps already in base image) | `gcluster job submit --base-image <base> --build-context <dir>` | Crane copies files into `WORKDIR` (`/workspace` if unset or `/`); does **not** run `Dockerfile` or `pip`. |

- **`GCLUSTER_IMAGE_REPO` (no `--image-repo` CLI flag):**
  - **Artifact Registry (`GAR`):** Pass a bare repo name/subpath (requires `--project` + `--location`) or full `<region>-docker.pkg.dev/<project>/<repo>` for cross-project/cross-region repos. **`USER` or `USERNAME` must be set** (tags `<user>-runner:<tag>`).
  - **Custom non-GAR OCI registries (e.g., `harbor.example.com/ml-team`):** Pass `<host>[/<repo>]` (bare `<host>` or omitted `GCLUSTER_IMAGE_REPO` with a custom `--base-image` host defaults to `<host>/library/gcluster`). Target registry **must allow nested paths** (`<repo-prefix>/<namespace>/<workload>`), which **excludes Docker Hub** (`docker.io` / `*.docker.io`). Target project/repo must already exist with push permissions.
- **`GCLUSTER_INSECURE_REGISTRY`:** Set `true` / `1` / `yes` to allow plain-HTTP or self-signed TLS on custom/local OCI registries (ignored for GAR and known public/cloud registries; loopback and RFC 1918 / IPv6 ULA auto-fallback to plain HTTP).
- **Target architecture (`-f` / `--platform`):** Defaults to `linux/amd64`. Explicitly pass `--platform linux/arm64` for ARM64 GPU machines (`a4x`, `a4x-max-bm`, `a5x-bm`). Because `gcluster` emits no GPU tolerations on GKE by default (under `--gke-nap-provisioning=reservation`, it copies matching pool taints; `k8s` mode emits `<gpuResourceName>:NoSchedule` plus `nvidia.com/gpu:NoSchedule` for `nvidia.com/*` MIG/time-sliced resources; neither mode injects `kubernetes.io/arch=arm64:NoSchedule`), patch `kubernetes.io/arch=arm64:NoSchedule` onto manifests targeting tainted ARM64 GPU pools.
- **12 hardcoded Crane ignore patterns (prepended before `.dockerignore`):** `.git`, `.terraform`, `.ghpc`, `.ansible`, `vendor`, `bin`, `pkg`, `node_modules`, `*.log`, `tmp/`, `.DS_Store`, `__pycache__`. No built-in file-size cap—always exclude large weights via `.dockerignore`. Use `!pkg` and `!pkg/**` to re-include a top-level `pkg/` Python package.

---

## 6. GKE-Only Options to Avoid in Generic Kubernetes (`k8s`) Mode

- **Rejected by `gcluster` in `k8s` mode:** `gs://...` (including `profile=`), `filestore://...`, `--pathways` (and all `--pathways-*`), `--gke-scheduler gke.io/*`, `--placement-policy`, `--gke-mtc-enabled`, `--gke-mtc-ramdisk-dir`, `--gke-nap-provisioning`, `--gke-nap-reservation`, `--gke-disable-parallel-containers`.
- **Mode-switching flags:** Passing `--project` or `--location` *without* `GCLUSTER_ORCHESTRATOR=k8s` switches auto-detection back to `gke` mode.
- **GKE-only CLI subcommands & external tooling:** `gcluster cluster list|describe|info|volume` (always requires a GCP project and instantiates the GKE orchestrator), `gcloud`, Google Cloud Build (`gcloud builds submit`), Artifact Registry auto-creation, GKE Inference Quickstart (`gcloud container ai profiles`), and `gcluster job config set project|location` (not rejected by CLI config itself, but GKE-only).
