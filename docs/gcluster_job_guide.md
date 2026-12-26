# Gcluster Job Submission Guide

This guide provides a step-by-step process to deploy a GKE cluster, submit a sample Python script as a job using `gcluster job submit` with on-the-fly image building, and then destroy the cluster.

## 1. Prerequisites

Before you begin, ensure you have installed `gcluster` and set up your environment by following the instructions in the [cluster-toolkit README.md](../README.md#install-cluster-toolkit). If you installed `gcluster` from PyPI (onto your `PATH`), invoke `gcluster` instead of `./gcluster` in the commands below.

### Conditional Prerequisites (For On-the-Fly Builds)

If you use `--build-context` to build images on-the-fly:

* `GCLUSTER_IMAGE_REPO`: For Artifact Registry, set the repository name or subpath (e.g., `gcluster-repo` or `gcluster-repo/team-a` when `--project` and `--location` are set) and `gcluster` constructs `<region>-docker.pkg.dev/<project>/<GCLUSTER_IMAGE_REPO>/<user>-runner:<tag>`, or pass an explicit `<region>-docker.pkg.dev/<project>/<repository>` prefix for cross-project/cross-region repositories. For Harbor or other OCI registries, set `<registry-host>[/<repository>]` (e.g., `harbor.example.com/ml-team` or `ghcr.io/my-org/ml-team`; the registry must allow nested repository paths because `gcluster` appends `/<namespace>/<workload>`), or omit `GCLUSTER_IMAGE_REPO` when `--base-image` specifies an explicit registry host other than Artifact Registry or known public/cloud registries to auto-derive `<host>/library/gcluster/<namespace>/<workload>:<hash>`.
* `USER` or `USERNAME`: Used for unique `<user>-runner` image tagging on Artifact Registry builds (usually set automatically by your OS; not required for non-Artifact Registry OCI builds).
* `GCLUSTER_INSECURE_REGISTRY`: Optional (`true` / `1`) to allow plain-HTTP or self-signed TLS connections when pushing or pulling `--build-context` images against custom or local OCI registries (loopback and RFC 1918 / IPv6 ULA private IP registries automatically support plain-HTTP fallback). Ignored for Artifact Registry and known public/cloud registries so `gcloud` tokens and public base-image pulls remain TLS-verified.

### Optional Environment Variables

* `GCLUSTER_REFRESH_CREDENTIALS`: Set to `1` to make every `gcluster job` command re-run `gcloud container clusters get-credentials` instead of reusing an existing, verified `kubeconfig` context for the cluster. See [Cluster connectivity and kubeconfig reuse](#101-cluster-connectivity-and-kubeconfig-reuse) for when this is useful.
* `GCLUSTER_TELEMETRY_IMAGE`: Container image URI for the ML Diagnostics collector native sidecar on Kubernetes 1.29+ TPU workloads when `--enable-ml-diagnostics` is passed without `--ml-diagnostics-image` (switches GKE jobs from the managed webhook to native sidecar injection). Pass `--ml-diagnostics-image=""` to ignore it for one submission.
* `GCLUSTER_ORCHESTRATOR`: Override automatic orchestrator detection (`gke` or `k8s`). When unset, `gcluster` inspects your `KUBECONFIG` context (`gke-gcloud-auth-plugin`, `*.gke.goog`, legacy `gcp` auth-provider, canonical `gke_` context naming, or `-gke.` API server version) and routes generic Kubernetes clusters to `k8s` mode for `submit`, `list` (`JobSet`s and standalone `batch/v1` `Job`s labeled `gcluster.google.com/workload`), `logs`, `cancel`, and `inspect` without requiring `--project`, `--location`, or `gcloud`. When `gcluster job config` defaults are saved, setting `GCLUSTER_ORCHESTRATOR=k8s` bypasses all saved `cluster`, `project`, and `location` defaults, while passing `--cluster <k8s-context>` (when different from any saved `cluster`) overrides `cluster` and ignores saved `project` and `location` defaults with a warning.
* `GCLUSTER_AIR_GAPPED`: Controls disconnected/air-gapped behavior for the current command:
  * **`true` / `1` / `yes` / `on`**: Skips the live API server version probe during orchestrator detection, skips outbound GitHub probes and automatic JobSet/Kueue installation or re-installation (continuing with installed Kubernetes APIs instead), skips Cloud Storage pre-flight checks, and disables CLI telemetry collection and uploads for the current process without changing your saved telemetry preference.
  * **Unset**: When JobSet or Kueue is missing (or Kueue is outdated and eligible for upgrade), `gcluster` runs a short connectivity check to `https://github.com` (`1.5s` total budget, retrying transient `5xx` responses once). If GitHub is unreachable, `gcluster` skips add-on downloads/installs for that submission and continues with installed APIs; CLI telemetry remains governed by `GCLUSTER_AIR_GAPPED` or `gcluster telemetry off`. In strict zero-packet or VPN-monitored networks, set `GCLUSTER_AIR_GAPPED=true` explicitly.
  * **`false` / `0` / `no` / `off`**: Disables air-gapped mode for the current command without overriding `gcluster telemetry off`.
* `GCLUSTER_LABEL_SCHEME`: Override automatic Kubernetes node label scheme detection (`tpu-slice`, `gke`, or `generic`) in `k8s` mode. Set `tpu-slice` to force `slice.tpu.google.com` behavior when node labels or API probes are unavailable, or `generic` / `gke` to disable `tpu-slice` detection and `Slice` API probing.
* `GCLUSTER_DISABLE_KUEUE`: Set to `1` (or `true` / `yes` / `on`) to skip Kueue installation/queueing and omit `kueue.x-k8s.io/queue-name` even when Kueue is installed. Note: on clusters running Kueue v0.12+ with the default `LocalQueueDefaulting` feature gate enabled and a `default` LocalQueue in the target namespace, Kueue's mutating webhook still defaults unlabeled workloads into that `default` LocalQueue.
* `GCLUSTER_DISABLE_JOBSET`: Set to `1` (or `true` / `yes` / `on`) to bypass `JobSet` across `job` commands and submit single-slice, non-Pathways workloads as a standalone `batch/v1` Indexed `Job` plus headless `Service` (for TPU workloads on `tpu-slice` clusters, supported only when targeting a single existing `READY` slice).

> [!NOTE]
> ### Automated Prerequisite Checks Overview
>
> When you run `gcluster job` commands, prerequisite checks match the detected orchestrator:
>
> * **Kubernetes (`k8s`) mode** (`submit`, `list`, `logs`, `cancel`, `inspect`): Checks only that `kubectl` is installed (zero `gcloud` or Google Cloud credential checks).
> * **GKE (`gke`) mode**:
>   * **Google Cloud SDK**: Verifies `gcloud` is installed.
>   * **Gcloud Authentication**: Checks if authenticated and if Application Default Credentials (ADC) are valid.
>   * **`kubectl` Installation**: Checks if `kubectl` is installed.
>   * **GKE Auth Plugin**: Checks if `gke-gcloud-auth-plugin` is installed.
> * **Destination Registry & Credentials** (Crane `--build-context` builds only):
>   * **Artifact Registry**: Checks if `artifactregistry.googleapis.com` is enabled in the target Artifact Registry project (defaulting to the cluster's project, or the explicit project in `GCLUSTER_IMAGE_REPO`) and verifies Docker `gcloud`/`gcr` credentials for the target `<region>-docker.pkg.dev` host.
>   * **Non-Artifact Registry OCI Registries**: Runs a bounded `2s` `GET /v2/` reachability probe and, when the registry returns `401 Unauthorized`, verifies credentials in your Docker keychain (`~/.docker/config.json`) without invoking Google Cloud APIs.
>
> The destination registry checks only run when `gcluster` builds and pushes the image itself (`--base-image` with `--build-context`). A pre-built `--image` is pulled by the cluster nodes and needs neither.
>
> If any required dependencies are missing or unconfigured, `gcluster` will identify them and print the necessary installation or remediation commands directly to your console for review and execution.
>
> Successful checks are remembered in `~/.gcluster/job_prereq_state.json` to optimize subsequent runs. Cluster project and Artifact Registry project checks are cached independently for 24 hours; local Docker credential config and non-Artifact Registry `/v2/` checks run on each Crane build.
>
> **Bypassing Checks:** If you are running `gcluster` in a complex environment (such as an automated CI/CD pipeline without a human `gcloud` session, a system with custom Docker credential helpers, or an environment with strict least-privilege IAM limits), you can completely bypass these validations by appending the `--skip-prereqs` flag.

### Optional Add-On Adaptation (`JobSet` & `Kueue`)

Before live submission (not bypassed by `--skip-prereqs`), `gcluster` classifies `JobSet` and `Kueue` once as `Installed`, `Partial` (fails fast without modifying the cluster), `Missing`, or `Disabled` (via `GCLUSTER_DISABLE_JOBSET` / `GCLUSTER_DISABLE_KUEUE`). When an add-on is `Missing`:

* **On `tpu-slice` clusters:** For TPU/slice workloads, missing `Kueue` continues silently without Kueue (native slice scheduling handles queueing); CPU and GPU workloads follow the standard missing-add-on flow.
* **Connected and interactive (TTY):** Displays a single 3-way prompt (`[1]` Install from GitHub, `[2]` Continue with installed APIs, `[3]` Cancel).
* **Connected and non-interactive:** GKE auto-installs missing add-ons after RBAC (`kubectl auth can-i`) and pre-flight checks, while Kubernetes (`k8s`) mode continues with installed APIs without mutating the cluster.
* **Air-gapped (`GCLUSTER_AIR_GAPPED=true`) or GitHub unreachable:** Never installs add-ons and adapts to installed APIs—omitting `kueue.x-k8s.io/queue-name` without Kueue, and rendering a standalone `batch/v1` Indexed `Job` plus headless `Service` without JobSet.
* **Standalone `batch/v1` `Job` limits (without JobSet):** Supports single-slice, non-Pathways workloads only (`--num-slices=1`, no `--pathways` / `--pathways-run-sps-workload`). Multi-host TPU jobs on GKE require pinning a single node pool with `--node-constraint cloud.google.com/gke-nodepool=<node-pool>`, TPU workloads on `tpu-slice` clusters require targeting a single existing `READY` slice via `--node-constraint tpu.google.com/slice-name=<slice>`, and `backoffLimit: 0` is used so `--restarts` does not trigger pod restarts (passing `--restarts > 1` logs a warning).
* **Kubernetes (`k8s`) mode limits:** GKE-only flags (`--pathways*`, `--placement-policy`, `--gke-mtc-*`, `--gke-nap-*`, `--gke-disable-parallel-containers`, and `--gke-scheduler gke.io/*`) and cloud storage URIs (`gs://`, `filestore://`) are rejected locally (use `nfs://`, Kubernetes PVCs, or host paths instead). On `tpu-slice` clusters (`slice.tpu.google.com`):
  * **Dynamic provisioning (`JobSet`):** TPU workloads require `--topology` (or a chip-count `--compute-type` shorthand) to provision fresh slices dynamically. Generated manifests emit `tpu.google.com/slice-prefix` on `JobSet.metadata.labels` (with `--name` capped at 28 characters, within the controller's 35-character `slice-prefix` limit), Job and pod template labels (`tpu.google.com/type`, `tpu.google.com/topology`), `schedulerName: slice-scheduler` (unless `--gke-scheduler` is passed), multi-slice gang annotations (`tpu.google.com/num-slices`, `tpu.google.com/slice-group-name` when `--num-slices > 1`), and `containerPort: 8471` (`tpu-comm`), while omitting `nodeSelector[tpu.google.com/slice-name]`.
  * **Static slice reuse:** Pass `--node-constraint tpu.google.com/slice-name=<slice>` (or `slice-a|slice-b` for multi-slice) to target existing `READY` slices instead of provisioning fresh ones.
  * **Diagnostics & teardown:** `gcluster job inspect` and `gcluster job logs` report `Slice` readiness (including capacity/gang waits when `spec.partitionIds` is empty) and `Slice` events, and `gcluster job cancel` waits up to `120s` for dynamically provisioned slices to finish tearing down.
* **`--dry-run-out`:** In `k8s` mode, always adapts to currently installed APIs without modifying the cluster. In `gke` mode, renders standard `JobSet` manifests without probing cluster add-ons unless `GCLUSTER_DISABLE_JOBSET`, `GCLUSTER_DISABLE_KUEUE`, or `GCLUSTER_AIR_GAPPED=true` is set, in which case `gcluster` inspects installed add-ons read-only and adapts the rendered manifest without modifying the cluster.

### Confirmation Prompts

Some `gcluster job` commands ask for confirmation before modifying local files or cluster state, for example before creating default GKE Kueue queues, re-installing an outdated Kueue deployment, choosing how to handle missing JobSet/Kueue add-ons, or creating missing local output directories. Each prompt reads one line from standard input:

* **Default-Yes prompts (`[Y/n]`):** Used for non-destructive confirmations (such as creating default GKE Kueue queues or creating missing local directories for `--dry-run-out` and `gke-template-extract`). Enter (an empty line), `y`, or `yes` means yes; `n` or `no` means no (case-insensitive). Any other answer is rejected and re-prompted. If standard input is closed or ends before an answer (for example, `</dev/null`, or `<NUL` on Windows), the answer is `no` and the command stops with an error.
* **Default-No prompts (`[y/N]`):** Used for destructive Kueue re-installation. Only `y` or `yes` proceeds; Enter (an empty line), `n`, `no`, or EOF declines and causes an immediate exit. Confirming deletes all Kueue CRDs and custom resources across all namespaces (`ClusterQueues`, `LocalQueues`, `ResourceFlavors`, `Topologies`, and all queued or suspended workloads) as well as the `kueue-controller-manager` deployment.
* **Interactive TTY requirement:** Destructive Kueue re-installation prompts (`[y/N]`) always require an interactive terminal (TTY) on both stdin and stdout and fail fast without reading stdin when piped or redirected. For missing GKE `LocalQueue`s without a TTY:
  * When `--queue` is omitted and the cluster has **no `ClusterQueue`s yet** (or **only `gcluster`'s own `default` `ClusterQueue`**), `gcluster` automatically creates the `default` `LocalQueue` in the target namespace without prompting—also creating default `ResourceFlavor`s and the `default` `ClusterQueue` only when `default` does not already exist (default `ClusterQueue` creation is blocked on Dynamic-Slicing clusters in both interactive and non-interactive modes)—matching how connected non-interactive GKE runs auto-install missing Kueue/JobSet add-ons.
  * When **admin-managed (non-`default`) `ClusterQueue`s already exist**, when an explicit `--queue <name>` is missing, when a Dynamic-Slicing cluster has no `ClusterQueue`s, or when `ClusterQueue` listing is restricted (`403 Forbidden`), `gcluster` fails fast without reading stdin and prints remediation guidance (`--gke-namespace <ns>` / `--queue <name>`, manual creation, or `GCLUSTER_DISABLE_KUEUE=1`).
  * Local directory-creation `[Y/n]` prompts in `--dry-run-out` and `gke-template-extract` still read stdin when piped or redirected.
* **Missing add-on prompts (`[1/2/3]`):** When JobSet and/or Kueue are missing on a connected (non-air-gapped) cluster and both stdin and stdout are interactive TTYs, `gcluster job submit` shows a numbered menu (`[1]` Install from GitHub, `[2]` Continue with installed APIs, `[3]` Cancel). Empty Enter or unrecognized input re-prompts; EOF cancels submission.
  * When air-gapped or GitHub is unreachable, the menu is skipped and `gcluster` continues with installed APIs.
  * When running non-interactively (for example, `</dev/null` or piped stdout) on a connected GKE cluster, the menu is skipped and missing (not-yet-installed) add-ons are auto-installed. Note that `--skip-prereqs` skips only local prerequisite checks, not these cluster add-on or queue checks.

> [!WARNING]
> Do not pipe `yes |`, heredocs, or files into `gcluster`. While destructive Kueue re-installation prompts (and missing GKE `LocalQueue` prompts when admin-managed `ClusterQueue`s exist or an explicit `--queue` is missing) fail fast without reading stdin when not attached to an interactive TTY, local `[Y/n]` directory-creation prompts (`--dry-run-out`, `gke-template-extract`) still accept piped `y` or empty lines, and non-interactive connected GKE runs auto-install missing add-ons and auto-create default queues when no admin-managed `ClusterQueue`s exist. For unattended runs:
>
> * Redirect stdin from `/dev/null` (or `<NUL` on Windows) so local `[Y/n]` prompts fail cleanly rather than hanging.
> * Pass `--queue` with an existing `LocalQueue` on clusters with admin-managed `ClusterQueue`s (or omit `--queue` on fresh blueprints without `ClusterQueue`s to let `gcluster` create the default queues automatically).
> * Upgrade outdated Kueue deployments manually ahead of time, or set `GCLUSTER_DISABLE_KUEUE=1` to submit unqueued.
> * Set `GCLUSTER_DISABLE_JOBSET=1` / `GCLUSTER_DISABLE_KUEUE=1` (or `GCLUSTER_AIR_GAPPED=true`) if you do not want non-interactive GKE runs to auto-install missing add-ons.

### 1.1 Multi-Tier Checkpointing (MTC) Prerequisites

If you plan to use Multi-Tier Checkpointing (`--gke-mtc-enabled` flag), ensure that the Multi-Tier Checkpointing feature is enabled on your GKE cluster.

To use this feature, the cluster administrator must also deploy the `CheckpointConfiguration` Custom Resource that names the checkpoint Cloud Storage bucket, and grant the MTC driver access to that bucket (see [MTC blueprint configuration](gke-advanced-features.md#41-blueprint-configuration)). Once the cluster is configured, job submitters pass `--gke-mtc-enabled` with `--gke-mtc-ramdisk-dir <dir>` (for example `/tmp/mtc_checkpoints`) to set the local checkpoint directory. For more details on cluster configuration, see the [GKE Multi-Tier Checkpointing documentation](https://cloud.google.com/kubernetes-engine/docs/how-to/machine-learning/training/multi-tier-checkpointing).

### 1.2 Google Cloud ML Diagnostics Prerequisites

Pass `--enable-ml-diagnostics` to `gcluster job submit` to collect metrics and profiles for GKE jobs.

* **Cluster setup:** Keep `enable_ml_diagnostics: true` in `gke-cluster` (enabled by default in standard `examples/gke-tpu-*` blueprints). For on-demand profiling and TPU continuous snapshots, ensure `enable_ml_diagnostics_daemon` is enabled (enabled by default in supported regions in standard `gke-tpu-7x`, `gke-tpu-v6e`, `gke-tpu-v5p`, and `gke-tpu-v5e` blueprints; see [ML Diagnostics daemon setup](../examples/gke-tpu-7x/README.md#google-cloud-ml-diagnostics-daemon) for supported regions, required APIs, Observability Analytics, GKE versions, and node pool IAM).
* **Jobs using the Python SDK:** On GKE TPU and Pathways jobs, pass `--service-account` (for example, `workload-identity-k8s-sa`) so `gcluster` disables `hostNetwork` for Workload Identity; GPU jobs keep `hostNetwork: true` and use the node pool service account. Keep `JobSet` installed on the cluster, since GKE does not auto-configure basic `Job` workloads for the SDK. On-demand profiling and TPU continuous snapshots both work with `--service-account`.
* **Jobs without the Python SDK:** Plain jobs that start a profiler server on port `9999` (for example, `jax.profiler.start_server(9999)`) work without `--service-account` on GKE `1.36.4-gke.1247000` or later. GKE detects the job automatically and saves profiles to your project's default regional ML Diagnostics bucket.
* **Custom collector image (`--ml-diagnostics-image` or `GCLUSTER_TELEMETRY_IMAGE`):** When set, `gcluster` omits `managed-mldiagnostics-gke: "true"` from the `JobSet`. Metrics collection does not need that label, but if your job uses the Python SDK on GKE, the target namespace still needs `managed-mldiagnostics-gke: "true"` for the SDK to auto-detect your cluster. Cluster Toolkit sets this label on the cluster's configured namespace when `enable_ml_diagnostics: true`; label any other `--gke-namespace` target manually.

## 2. Prepare Sample Application Code

Create a directory named `job_details` and place your application files inside it. This will serve as your build context for the job. The tool packages the files in this directory (excluding `.dockerignore` patterns and default build/VCS artifacts) into the active working directory (`WORKDIR`) of the base container image (defaulting to `/workspace` when the base image sets no `WORKDIR` or `/`).

### `cluster-toolkit/job_details/app.py`

```python
# app.py
print("Hello from the gcluster job submit application!")
print("This is a sample application running on GKE.")
```

> [!NOTE]
> This on-the-fly image build does not execute a Dockerfile. It packages the files from your build context directory directly into the `WORKDIR` of `--base-image` (or sets `WORKDIR /workspace` and extracts there when the base image `WORKDIR` is unset or `/`), normalizing ownership to `root:root` (`0:0`) and file modes to `0755` for directories and executables or `0644` for regular files for reproducible image tags, honoring `.dockerignore`, and skipping 12 hardcoded VCS/build patterns (`.git`, `.terraform`, `.ghpc`, `.ansible`, `vendor`, `bin`, `pkg`, `node_modules`, `*.log`, `tmp/`, `.DS_Store`, and `__pycache__`). Reference packaged files relative to `WORKDIR` (for example, `--command "python app.py"` rather than `python /app.py`). If you need to install dependencies, make sure they are already present in your `--base-image`.

## 3. Deploy a GKE Cluster

For this example, we'll deploy a basic GKE cluster using the `hpc-gke.yaml` blueprint.

> [!TIP]
> **Configuring gcloud Defaults**
>
> While not strictly required for this tutorial (as we pass variables explicitly), you can configure your default project and region in `gcloud` for convenience:
>
> ```bash
> gcloud config set project <PROJECT_ID>
> gcloud config set compute/region <REGION/ZONE> # Or your preferred region
> ```

### 3.1 Create the Deployment Directory

Create the deployment directory using the `hpc-gke.yaml` blueprint:

```bash
./gcluster create examples/hpc-gke.yaml --vars="project_id=<PROJECT_ID>,deployment_name=<CLUSTER_NAME>,region=<REGION/ZONE>,gcp_public_cidrs_access_enabled=false,authorized_cidr=$(curl -s ifconfig.me)/32"
```

*Note: Please ensure that you replace all placeholders enclosed in angle brackets (such as `<PROJECT_ID>`, `<CLUSTER_NAME>`, and `<REGION/ZONE>`) with your actual environment values before executing the command.*

### 3.2 Deploy the GKE Cluster

Deploy the GKE cluster:

```bash
./gcluster deploy <CLUSTER_NAME>
```

*This command will show a Terraform plan. You will be prompted to confirm the changes (type `a` and press Enter).*

*This deployment process can take a significant amount of time (e.g., 10-20 minutes or more) as it provisions cloud resources.* Wait for the command to complete successfully.

### 3.3 Hand Off Cluster Outputs and Run Pre-Submit Checks

After `gcluster deploy` completes, Cluster Toolkit writes the expanded blueprint and Terraform outputs for each deployment group (stage) under `<deployment_dir>/.ghpc/artifacts/` (`gcluster`'s generated metadata directory). For GKE blueprints, inspect two files:

* `expanded_blueprint.yaml`: Contains `project_id`, `region`/`zone`, and `deployment_name` (`cluster_name`) for configuring `gcloud` and `gcluster job`.
* `<group>_outputs.tfvars` (for standard GKE blueprints, `primary_outputs.tfvars`): Contains `instructions_<cluster_module_id>` (for example, `instructions_gke_cluster`), which prints the ready-to-run `gcloud container clusters get-credentials` command and the Workload Identity Kubernetes Service Account name (default `workload-identity-k8s-sa`, passed to `--service-account` when your workload accesses Cloud Storage or other Google Cloud APIs).

Use those values to pass `--project`, `--cluster`, and `--location` explicitly on `gcluster job submit`, or save them once as defaults with `gcluster job config set` (see [Section 4.1](#41-unified-job-submission)):

```bash
# Inspect exported group outputs
cat YOUR_CLUSTER_NAME/.ghpc/artifacts/primary_outputs.tfvars

# Optional: save defaults for subsequent gcluster job commands
./gcluster job config set project YOUR_PROJECT_ID
./gcluster job config set cluster YOUR_CLUSTER_NAME
./gcluster job config set location YOUR_REGION_OR_ZONE
```

Before submitting workloads—especially in non-interactive scripts or AI coding agent sessions—fetch cluster credentials and run two quick read-only checks:

```bash
gcloud container clusters get-credentials YOUR_CLUSTER_NAME \
  --location YOUR_REGION_OR_ZONE \
  --project YOUR_PROJECT_ID
```

1. **Kueue queues (`LocalQueue`, for clusters with Kueue installed):** Kueue is a Kubernetes job-queueing controller installed on most AI/ML GKE blueprints (not included by default in `examples/hpc-gke.yaml` above). On clusters with Kueue installed, list available queues:

    ```bash
    kubectl get localqueues -A
    ```

   * Pass `--queue YOUR_LOCAL_QUEUE` to `gcluster job submit` so it skips interactive queue-creation prompts.
   * In non-interactive scripts or agent sessions, append `</dev/null` so local `[Y/n]` prompts (such as `--dry-run-out`) fail fast instead of hanging; destructive Kueue re-installation prompts (and missing `LocalQueue` prompts when admin-managed `ClusterQueue`s exist or an explicit `--queue` is missing) fail fast automatically without a TTY (never pipe `yes |`; see [Confirmation Prompts](#confirmation-prompts)).
   * If Kueue or JobSet is not installed or you want to submit without auto-installing missing add-ons on non-interactive GKE runs, set `GCLUSTER_DISABLE_KUEUE=1` / `GCLUSTER_DISABLE_JOBSET=1` (or `GCLUSTER_AIR_GAPPED=true`; see [Confirmation Prompts](#confirmation-prompts)).

2. **Cloud Storage FUSE CSI (Container Storage Interface) driver (only if using `--mount "gs://..."`):** Confirm `gcsfuse.csi.storage.gke.io` is installed before mounting Cloud Storage buckets:

    ```bash
    kubectl get csidriver gcsfuse.csi.storage.gke.io
    ```

    Some GKE blueprints (such as `examples/hpc-gke.yaml`, `examples/ml-gke.yaml`, `examples/gke-a3-highgpu/gke-a3-highgpu.yaml`, `examples/gke-g4/gke-g4.yaml`, and standard `examples/gke-tpu-*` blueprints) omit the Cloud Storage FUSE CSI driver by default. If it is not found, use a blueprint that enables it (such as `examples/gke-tpu-v6e/gke-tpu-v6e-advanced.yaml` or `examples/gke-tpu-7x/gke-tpu-7x-advanced.yaml`), or copy the blueprint (into the same directory, or alongside any sibling files referenced via `ghpc_stage`), set `enable_gcsfuse_csi: true` on `gke-cluster`, and re-deploy with your existing `--vars` or `-d deployment.yaml` (`./gcluster create YOUR_CUSTOM_BLUEPRINT -w ... && ./gcluster deploy YOUR_CLUSTER_NAME`) before using `gs://` mounts.

## 4. Submit the Sample Job

Now that the cluster is deployed and your application code is prepared, you can submit your sample Python script as a JobSet job. `gcluster job submit` will automatically build your container image and push it to Artifact Registry in your project.

> [!IMPORTANT]
> On Artifact Registry, the image will be pushed to a regional endpoint: `<region>-docker.pkg.dev/<project>/<GCLUSTER_IMAGE_REPO>/<user>-runner:<tag>`. On non-Artifact Registry OCI registries, images are pushed to `<registry-host>/<repo-or-library/gcluster>/<namespace>/<workload>:<content-hash>`.

* When pushing to Artifact Registry (or using a public/cloud `--base-image` such as `python:3.9-slim`, `nvcr.io/...`, or `cgr.dev/...`), you **must** set the `GCLUSTER_IMAGE_REPO` environment variable to specify the repository (e.g., `export GCLUSTER_IMAGE_REPO=gcluster-repo` for Artifact Registry, or `export GCLUSTER_IMAGE_REPO=harbor.example.com/ml-team` for an OCI registry). When `--base-image` specifies an explicit registry host other than Artifact Registry or known public/cloud registries, `GCLUSTER_IMAGE_REPO` is optional and defaults to `<host>/library/gcluster`.
* Non-Artifact Registry OCI targets must allow nested repository paths (`<repository-prefix>/<namespace>/<workload>`, excluding two-level-only registries such as Docker Hub), and on project-scoped registries such as Harbor, the target project (`library` by default, or `<project>` when setting `GCLUSTER_IMAGE_REPO=<host>/<project>[/<subpath>]`) **must exist** and grant push permission to your Docker credentials before submitting the job. For Artifact Registry, the repository **must exist** before submitting the job. If it does not exist, you can create it with:

    ```bash
    gcloud artifacts repositories create <REPOSITORY_NAME> \
        --repository-format=docker \
        --location=<REGION>
    ```

* For Artifact Registry builds, you **must** have either `USER` or `USERNAME` environment variable set when using `--build-context` (usually set automatically by your OS). `gcluster` uses this to ensure unique image tagging (e.g., `my-user-runner:tag`).

### 4.1 Unified Job Submission

By specifying the `--compute-type` flag, you can use the exact same command to target a standard CPU cluster (using a full GCE machine type like `n2-standard-32`), an accelerated GPU cluster (using a GPU shorthand like `h100-80gb-8` or `l4-1`, a mapped GPU machine type like `a3-highgpu-8g`, or a GKE accelerator label like `nvidia-l4`), or a TPU cluster (using a shorthand string representing total chips/cores like `v6e-8`). GPU/TPU shorthands, machine types in `gcluster`'s built-in shorthand map, and predefined non-legacy GCE CPU machine types on NAP-enabled clusters (e.g., `n2-standard-32`; excluding `custom-*`, `*-custom-*`, `f1-micro`, and `g1-small`) resolve without a pre-existing node pool, whereas GCE CPU machine types on static clusters and raw GKE accelerator labels (e.g., `nvidia-l4`) resolve against the cluster's existing node pools. The tool will automatically resolve the machine type, calculate `num-nodes`, and deduce the correct TPU topology if needed.

A TPU shorthand names a slice size, not a host shape. GKE can run the same slice on different machine types of a TPU family (an 8-chip `2x4` v5e slice is one `ct5lp-hightpu-8t` host or two `ct5lp-hightpu-4t` hosts), so `gcluster` uses the machine type of that family found in the cluster's node pools. `v5e-N` and `v5litepod-N` are equivalent. To pin a specific host shape, pass the full machine type (for example `--compute-type ct5lp-hightpu-4t`).

> [!TIP]
> **Simplify Commands with Configuration**: You can set these values once using `gcluster job config` and omit them from subsequent commands:
>
> ```bash
> # Open system editor to edit defaults interactively
> ./gcluster job config set
>
> # Or set values individually
> ./gcluster job config set project <PROJECT_ID>
> ./gcluster job config set cluster <CLUSTER_NAME>
> ./gcluster job config set location <REGION/ZONE>
> ```
>
> To view or clear your saved configuration, run:
>
> ```bash
> ./gcluster job config show
> ./gcluster job config unset all
> ```

### 4.2 Submit the Job

```bash
./gcluster job submit \
  --project <PROJECT_ID> \
  --cluster <CLUSTER_NAME> \
  --location <REGION/ZONE> \
  --base-image python:3.9-slim \
  --build-context job_details \
  --command "python app.py" \
  --name my-python-app-job \
  --compute-type n2-standard-32
```

*Note: Please ensure that you replace all placeholders enclosed in angle brackets (such as `<PROJECT_ID>`, `<CLUSTER_NAME>`, and `<REGION/ZONE>`) with your actual environment values before executing the command.*

This command will:
1. Verify that JobSet is installed and its webhook is ready (waiting up to 5 minutes if the webhook is still starting, plus up to 10 minutes for the rollout on a fresh installation). JobSet is installed only when neither the JobSet CRD nor its webhook Service exists (requires cluster-admin permissions); `gcluster` never modifies an existing or partial JobSet installation.
2. Auto-discover the Kueue LocalQueue name from the cluster.
3. Use the compute type installed on the cluster nodes and map the necessary resource requests.
4. Build a container image from the job_details directory using python:3.9-slim as the base, and push it to Artifact Registry.
5. Generate and apply an intelligently configured Kubernetes JobSet manifest to your cluster.

*Note: The following examples assume you have configured your default project, cluster, and location using `./gcluster job config set`.*

#### Fractional CPU and memory requests for CPU jobs

By default, CPU-only jobs reserve a full node (`limits.cpu` sized to node allocatable minus DaemonSet headroom) and set `alpha.jobset.sigs.k8s.io/exclusive-topology` so each job gets its own node. To share CPU nodes across smaller workloads (such as orchestrators, evaluators, or data servers), pass `--cpu` and/or `--memory` using Kubernetes quantity syntax:

```bash
./gcluster job submit \
  --image docker.io/library/python:3.11-slim \
  --command "python -c 'print(\"Hello from shared CPU node\")'" \
  --name my-cpu-role \
  --compute-type n2-standard-32 \
  --cpu 4 \
  --memory 16Gi
```

When either `--cpu` or `--memory` is set on a CPU-only job:

* `gcluster` renders only `resources.requests` (no `limits`, no full-node CPU sizing). Pass both `--cpu` and `--memory` on shared nodes; `gcluster` warns if either is omitted.
* `gcluster` omits `alpha.jobset.sigs.k8s.io/exclusive-topology` so pods can bin-pack onto shared CPU nodes (including multiple pods of the same job when `--num-nodes > 1`).
* `gcluster` validates `--cpu` and `--memory` against GKE's node-allocatable estimates for `--compute-type` (warning if a request exceeds the pre-GKE 1.37.2 tiered estimate and failing fast above GKE 1.37.2+ bounds), verifies that the Kueue `ClusterQueue` covers the requested `cpu` and/or `memory` resources when Kueue is enabled, and warns when a GCS FUSE mount leaves less than `250m` CPU or `256Mi` memory sidecar headroom (add the `gke-gcsfuse/cpu-request` / `gke-gcsfuse/memory-request` pod annotations in a custom `base.tmpl` with `--gke-custom-templates-path`).
* `gcluster` pins `node.kubernetes.io/instance-type` (plus `cloud.google.com/machine-family` on NAP clusters for predefined machine types) unless you set `--node-constraint` for `node.kubernetes.io/instance-type`, `cloud.google.com/gke-nodepool`, `cloud.google.com/machine-family`, or `cloud.google.com/compute-class`.
* `--cpu` and `--memory` are rejected for GPU, TPU, and `--pathways` jobs.

> [!NOTE]
>
> * **Pathways head pools and `ClusterQueue` flavors:** For all non-Pathways CPU jobs, `gcluster` adds `DoesNotExist` affinity on GPU/TPU accelerator labels so pods avoid accelerator flavors and nodes. When Kueue is enabled on fractional (`--cpu`/`--memory`) or NAP-pinned CPU jobs (unless `--node-constraint` sets `cloud.google.com/gke-nodepool` or `cloud.google.com/compute-class`), if the cluster has `cpu-np`, `pathways-np`, or custom Pathways head pools pinned by `pathways-flavor*` `ResourceFlavor`s with 0 capacity, a different machine type, a blocking taint, a deleted pool, or mismatched `--gke-nap-provisioning` capacity, `gcluster` also excludes those pools via `cloud.google.com/gke-nodepool NotIn` so Kueue skips `pathways-flavor*` and schedules on an unconstrained CPU flavor such as `flavor-default` (static non-head pools or NAP). Pathways blueprint `ClusterQueue`s that only define `pathways-flavor` and a TPU flavor require adding a generic CPU `ResourceFlavor` (empty `nodeLabels`) or targeting a separate CPU queue with `--queue`. On `--dry-run-out` or RBAC-restricted clusters that cannot list `ResourceFlavor`s, pin the job to your target CPU pool with `--node-constraint "cloud.google.com/gke-nodepool=<target-pool>"` when using custom-named Pathways head pools.
> * **Co-location with `pathways-head`:** Pathways head pods (`pathways-head`) keep `alpha.jobset.sigs.k8s.io/exclusive-topology: kubernetes.io/hostname` and will not co-locate with fractional CPU `JobSet` pods (standalone `batch/v1` `Job` pods carry no `JobSet` labels, so taint or exclude the head pool if `GCLUSTER_DISABLE_JOBSET=1` workloads share the same machine type).
> * **Namespace `LimitRange` and `ResourceQuota` preflight:** Before applying the manifest, `gcluster` runs a best-effort warning preflight against namespace `LimitRange` and `ResourceQuota` objects (skipped on `--dry-run-out` or any policy read/parse error, such as RBAC `403`): it warns if a `LimitRange` `default` is below a container's request, if a `LimitRange` `default` will cap container bursting, or if a `ResourceQuota` requires `limits.cpu`/`limits.memory`/`requests.cpu`/`requests.memory` without a matching `LimitRange` default. Pass both `--cpu` and `--memory` (for `requests.*` quotas), configure a namespace `LimitRange` with defaults, or supply explicit resources in a custom `base.tmpl` (`--gke-custom-templates-path`) when required.

### 4.3 Example for Multi-Slice GPU Job

If you want to run a job across multiple groups of GPU nodes (e.g., 2 groups of 4 nodes each), you can use `--num-slices` and `--num-nodes`:

```bash
./gcluster job submit \
  --image us-docker.pkg.dev/my-project/my-repo/my-image:latest \
  --command "python train.py" \
  --name my-gpu-job \
  --compute-type l4-1 \
  --num-slices 2 \
  --num-nodes 4
```

*This creates a JobSet with 2 replicas, each having 4 pods, totaling 8 nodes.*

### 4.4 Example: Submit Job with Persistent Storage

You can mount Cloud Storage buckets, Filestore instances, NFS servers, existing PVCs (e.g., for Lustre), or host paths using the `--mount` flag.

Mounts must use the format: `--mount "<src>;<dest>[;<mode>][;profile=<profile>][;options=<options>][;attributes=<k=v,...>]"`

* `mode` is optional, defaults to `ro` (read-only), and may be specified once (`ro` or `rw`; mounting with `profile=checkpointing` without `;rw` logs a warning).
* `options` is optional and allows passing custom mount options (currently only supported for GCS fuse volumes; options are deduplicated and sorted so option ordering does not create duplicate storage gateways, and access modes `ro`/`rw` must be passed via the `--mount` mode segment instead of `options=`).
* `profile` is optional, GCS-only, and selects a [GKE Cloud Storage FUSE storage profile](https://cloud.google.com/kubernetes-engine/docs/how-to/persistent-volumes/gcsfuse-profiles) (see below).
* `attributes` is optional, GCS-only and sets non-empty key-value pairs for CSI volume settings (`key=val,...`).
  * **Without `profile=`**: Applies standard [GCSFuse CSI volume attributes](https://docs.cloud.google.com/kubernetes-engine/docs/reference/cloud-storage-fuse-csi-driver/volume-attr) directly to the inline mount.
  * **With `profile=`**: Overrides default [storage profile StorageClass parameters](https://docs.cloud.google.com/kubernetes-engine/docs/how-to/persistent-volumes/gcsfuse-profiles#storageclass_configuration_reference) on the generated PVs.

**Supported volume sources (`<src>`):**
* **Cloud Storage**: `gs://<bucket-name>[/<sub-path>]` (mounts via the Cloud Storage FUSE CSI driver)
  * **Subpaths**: Inline mounts scope `<sub-path>` via GCSFuse `only-dir=<sub-path>` (cannot contain `,`), while `profile=` mounts share a bucket-level gateway PV via Pod `subPath`. Do not combine `<sub-path>` in the URI with `options=only-dir=...`.
  * **Flat-namespace buckets**: For inline mounts on standard (non-HNS) buckets whose subdirectories were uploaded without explicit directory markers (e.g., via `gcloud storage cp` or SDKs), pass `options=implicit-dirs` (or use `profile=`).
  * **Mount option syntax**: Use hyphenated CSI flags without leading dashes (e.g., `options=implicit-dirs,only-dir=sub`, not `/etc/fstab` options like `defaults`, `_netdev`, or `implicit_dirs`).
* **Filestore**: `filestore://<instance-name-or-ip>/<share-name>` (auto-provisions a static NFS PV and PVC after checking `kubectl auth can-i create persistentvolumes --all-namespaces`; `gcluster job cancel` automatically reclaims unshared `gcluster-filestore-*` gateways, and subsequent `gcluster job submit` runs recreate toolkit-managed (`gcluster.google.com/managed-by=cluster-toolkit`) `Released` or `Failed` PVs. On restricted clusters without PV `create` permission or when distinct share names collide after PVC sanitization, pre-provision a PVC—or ask an administrator to create one—and mount it with `--mount "<pvc-name>;<dest>"`)
* **NFS Server**: `nfs://<server-host-or-ip>/<export-path>` (auto-provisions a shared static NFS PV and PVC after checking `kubectl auth can-i create persistentvolumes --all-namespaces`, and `gcluster job cancel` auto-reclaims unused NFS gateways once no other workload references them; uses default NFS port 2049—custom ports and NFSv4 root exports `nfs://<server>/` require a pre-provisioned PV/PVC—and supports bracketed IPv6 hosts such as `nfs://[fd12::1]/export`)
* **Existing PVC**: `<pvc-name>[/<sub-path>]` (the PersistentVolumeClaim must already exist in the target Kubernetes namespace; `ReadOnlyMany` PVCs are rejected with `;rw`, multi-node jobs require `ReadWriteMany` or `ReadOnlyMany` to avoid Multi-Attach errors, and Pathways jobs apply the per-mode attachment rules in the table below; if the PVC is backed by the GKE Cloud Storage FUSE CSI driver, `gcluster` auto-detects it via the Kubernetes API—reading the PVC and, for statically provisioned PVs or custom StorageClasses without a PVC provisioner annotation, its PersistentVolume or StorageClass—to inject the required `gke-gcsfuse/volumes: "true"` pod annotation on the pods that mount it)
* **Host Path**: `/host/path/on/node` (mounts a directory directly from the host node)

**Pathways `--mount` scoping (mode × colocated Python sidecar):**

| Pathways mode | Colocated Python sidecar | Pods attaching `--mount` | `ReadWriteOnce` / `ReadWriteOncePod` PVC |
| :--- | :--- | :--- | :--- |
| Standard (`--pathways`) | Off | `pathways-head` only (1 node) | Allowed |
| Standard (`--pathways`) | On | `pathways-head` + workers (`numSlices * nodesPerSlice + 1`) | Rejected (requires `ReadWriteMany` / `ReadOnlyMany`) |
| `--pathways-headless` / `--pathways-deploy-sps` | Off | None (`--mount` rejected unless a custom `pathways_jobset.tmpl` attaches it) | N/A |
| `--pathways-headless` / `--pathways-deploy-sps` | On | Workers only (`numSlices * nodesPerSlice`) | Allowed on a single single-host slice (`--num-slices 1`, 1 node per slice); rejected across multiple nodes |
| In-cluster `--pathways-run-sps-workload` | N/A | `pathways-head` only (1 node) | Allowed |

> [!NOTE]
> ### Shared VPC / Cross-Project / Cross-Region Filestore
>
> * **Cross-Project**: For Shared VPC or cross-project setups where the Filestore instance resides in a different project than your GKE cluster, you **must use the IP address** instead of the instance name. `gcluster` will automatically fall back to using the IP directly with a default capacity of `1Ti` (1024 GiB) if the API lookup fails (e.g. if the user lacks the **Filestore Viewer** (`roles/file.viewer`) or primitive **Viewer** (`roles/viewer`) IAM role in the Filestore's project) or returns no matches. A warning log will be printed when this fallback is triggered. Note that this default capacity is only a metadata placeholder to satisfy Kubernetes requirements and does not restrict the actual storage capacity available on your Filestore share.
> * **Cross-Region**: Mounting cross-region Filestores is supported as long as your VPC network has global routing enabled to allow cross-region NFS traffic. If instances with the same name exist in multiple regions, use the IP address to ensure the correct one is mounted.

**Examples:**

Mounting a GCS bucket (read-write):

```bash
./gcluster job submit \
  --name my-storage-job \
  --command "python app.py" \
  --compute-type n2-standard-32 \
  --base-image python:3.9-slim \
  --build-context job_details \
  --service-account "workload-identity-k8s-sa" \
  --mount "gs://<YOUR_BUCKET_NAME>;/data;rw;options=logging:severity:info,enable-atomic-rename-object:true"
```

*(Note: Replace `<YOUR_BUCKET_NAME>` with the name of your own bucket. Use `--service-account <KSA_NAME>` to specify the Kubernetes Service Account configured with Workload Identity access to read/write the bucket. If your bucket uses a standard flat namespace rather than Hierarchical Namespace, include `implicit-dirs` in `options=` to list subdirectories uploaded without explicit directory markers).*

Mounting GCS buckets with storage profiles:

```bash
./gcluster job submit \
  --name my-training-job \
  --command "python app.py" \
  --compute-type n2-standard-32 \
  --base-image python:3.9-slim \
  --build-context job_details \
  --service-account "workload-identity-k8s-sa" \
  --mount "gs://<YOUR_DATASET_BUCKET>/imagenet;/data;ro;profile=training" \
  --mount "gs://<YOUR_CHECKPOINT_BUCKET>/run-42;/checkpoints;rw;profile=checkpointing"
```

*(Note: Replace `<YOUR_DATASET_BUCKET>` and `<YOUR_CHECKPOINT_BUCKET>` with the names of your own buckets).*

Mounting an existing PVC named `lustre-pvc` (read-only) and a PVC sub-directory (read-write):

```bash
./gcluster job submit \
  --name my-lustre-job \
  --command "python app.py" \
  --compute-type n2-standard-32 \
  --base-image python:3.9-slim \
  --build-context job_details \
  --mount "lustre-pvc;/data" \
  --mount "lustre-pvc/checkpoints/run-1;/checkpoints;rw"
```

Mounting an NFS export (read-write):

```bash
./gcluster job submit \
  --name my-nfs-job \
  --command "python /app.py" \
  --compute-type n2-standard-32 \
  --base-image python:3.9-slim \
  --build-context job_details \
  --mount "nfs://10.0.0.10/exports/datasets;/data;rw"
```

#### GCS FUSE storage profiles (`profile=`)

Adding `profile=` (`training`, `checkpointing`, or `serving`) to a `gs://` mount makes `gcluster` generate a [GKE Cloud Storage FUSE storage profile](https://cloud.google.com/kubernetes-engine/docs/how-to/persistent-volumes/gcsfuse-profiles) PersistentVolume and PersistentVolumeClaim alongside your JobSet. `gcluster job cancel` deletes them once no other workload uses them. For prerequisites, IAM and region requirements, the attributes reference, and how gateways are shared and cleaned up, see [Cloud Storage FUSE storage profiles](gke-advanced-features.md#5-cloud-storage-fuse-storage-profiles).

### 4.5 Example: Submit Job with Custom Environment Variables

For standard (non-Pathways) workloads, `gcluster job submit` automatically injects `WORKERS_0_HOSTNAME` and `MASTER_ADDR` into the workload container environment, set to `<workload-name>-main-job-0-0.<workload-name>` for `JobSet` workloads or `<workload-name>-0.<workload-name>` for standalone `batch/v1` `Job` workloads (the DNS hostname of the rank-0 pod on the headless service) for distributed frameworks such as PyTorch `torchrun`.

You can pass additional custom environment variables—or override `WORKERS_0_HOSTNAME` / `MASTER_ADDR`—using the `--env` flag:

```bash
./gcluster job submit \
  --name my-env-job \
  --command "python app.py" \
  --compute-type n2-standard-32 \
  --base-image python:3.9-slim \
  --build-context job_details \
  --env "TRAINING_EPOCHS=10" \
  --env "DEBUG=true"
```

## 5. Verify the Job

Verify that the Kubernetes JobSet ran successfully on your GKE cluster.

* **Check Job Status:**
    You can check the status of your submitted job directly with `gcluster job list`:

    ```bash
    ./gcluster job list
    ```

    Look for `my-python-app-job` with a `Succeeded` status.

* **Get Job Logs:**
    You can view the logs of your submitted job directly with `gcluster job logs`:

    ```bash
    ./gcluster job logs my-python-app-job
    ```

    You should see the output:

    ```text
    Hello from the gcluster job submit application!
    This is a sample application running on GKE.
    ```

* **Cancel Jobs:**
    You can clean up a specific job without destroying the entire cluster:

    ```bash
    ./gcluster job cancel my-python-app-job
    ```

    Verify it's gone by running `gcluster job list` again.

* **Inspect Cluster and Workload Health:**
    If you encounter scheduling delays, errors, or suspect resource exhaustion, you can run `gcluster job inspect` to capture a comprehensive diagnostic sweep of your cluster state and active workloads.

    ```bash
    ./gcluster job inspect
    ```

    To debug a specific workload, provide its name to fetch details like Kueue Workload status and JobSet configurations:

    ```bash
    ./gcluster job inspect --name my-python-app-job
    ```

    To view logs output in the console in addition to saving them to the diagnostic file, add the `--show` (or `-s`) flag:

    ```bash
    ./gcluster job inspect --name my-python-app-job --show
    ```

    The tool will create a timestamped log file `gcluster-inspect-<cluster>-<timestamp>.log` in your current working directory (falling back to `~/.gcluster/logs/` or the system temporary directory if the current directory is not writable) containing:

  * **Local Setup**: Gcloud version and active configuration.
  * **GKE Infra**: GKE cluster descriptions, node-pool listings, and metadata/resources ConfigMaps.
  * **Node Status**: Wide listing of nodes, along with Go-calculated counts of total and healthy nodes per node pool.
  * **Kueue / JobSet**: Configurations and logs for Kueue and JobSet controller managers.
  * **Slice Controller**: Slice controller deployment details and manager logs (if GKE Kueue dynamic slicing is active).
  * **TPU Slices**: Wide listing of cluster `slices.slice.tpu.google.com` resources, plus workload-associated `Slice` descriptions, readiness summaries, and recent `Slice` events when `--name` is targeted (on `tpu-slice` clusters).
  * **Workloads**: Overview of all workloads in the cluster, and specific JobSet/Workload descriptors if a name is targeted.
  * **Console Links**: Direct links to GKE clusters, GKE workloads, IAM permissions, and Quota administration consoles.

    The report lists `JobSet`s (when `jobset.x-k8s.io` is available and `GCLUSTER_DISABLE_JOBSET` is not set) and standalone `batch/v1` `Job`s (`kubectl get jobs -l gcluster.google.com/workload,!jobset.sigs.k8s.io/jobset-name`). If the cluster does not serve `kueue.x-k8s.io` (or `GCLUSTER_DISABLE_KUEUE=1` is set), the report skips the Kueue, Slice Controller, and Kueue workload sections. When `jobset.x-k8s.io` is absent or `GCLUSTER_DISABLE_JOBSET=1` is set, JobSet controller and SPS sections are also skipped.

    When `--name` is a Shared Pathways Service (SPS) instance, the report starts with a short summary of the instance. To collect only that summary into `gcluster-inspect-<cluster>-<timestamp>-sps.log` (or a custom `--output` file), pass `--filter=pathways-sps` (add `--show` / `-s` to also print it to the terminal):

    ```bash
    ./gcluster job inspect --name sps-v6e --filter=pathways-sps --show
    ```

    The summary shows the instance status, the endpoint clients connect to, the slice count and type with how many slices are ready, the server and sidecar images, and the sidecar's Python and JAX versions (read from a running worker sidecar container, falling back to the image tag).

> [!TIP]
> **Targeting a Specific Namespace**
> By default, `gcluster job` commands operate on the namespace detected from your active `kubeconfig` context (falling back to `default` if the context is found but its namespace is empty). If the context cannot be resolved, the command will abort with an error. To submit or manage jobs in a custom namespace, use the `--gke-namespace` flag:
>
> ```bash
> ./gcluster job submit ... --gke-namespace custom-namespace
> ./gcluster job list --gke-namespace custom-namespace
> ./gcluster job logs my-python-app-job --gke-namespace custom-namespace
> ./gcluster job cancel my-python-app-job --gke-namespace custom-namespace
> ./gcluster job inspect --gke-namespace custom-namespace
> ./gcluster job inspect --name my-python-app-job --gke-namespace custom-namespace
> ```

## 6. Advanced Workloads

*Note: The following examples assume you have configured your default project, cluster, and location using `./gcluster job config set`.*

### 6.1 Run with Advanced Scheduling Flags

Try running a job with advanced scheduling options.

**Example 1: Target a Specific Node Pool (Node Constraint)**
Use `--node-constraint` to target a specific node pool. This maps to node labels in GKE and aligns with SLURM's `--constraint` flag for future compatibility.

```bash
./gcluster job submit \
  --name my-nodepool-job \
  --command "python app.py" \
  --compute-type c2-standard-60 \
  --base-image python:3.9-slim \
  --build-context job_details \
  --node-constraint "cloud.google.com/gke-nodepool=my-custom-nodepool"
```

**Example 2: Target Multiple Node Pools (Fallback Scheduling)**
Use a pipe separator (`|`) in `--node-constraint` to specify multiple allowed values for standard constraints. This generates a `nodeAffinity` block instead of a strict `nodeSelector`, allowing the workload to schedule on any of the specified pools.

```bash
./gcluster job submit \
  --name my-fallback-job \
  --image <CONTAINER_IMAGE> \
  --command "python app.py" \
  --compute-type c2-standard-60 \
  --node-constraint "cloud.google.com/gke-nodepool=nodepool-a|nodepool-b"
```

> [!CAUTION]
> **TPU Topology Constraints (GKE Warden Limitation):**
>
> GKE clusters run a validating webhook (GKE Warden) that rejects any pod template where the affinity list for `cloud.google.com/gke-tpu-topology` contains **more than one unique value**.
>
> Consequently, passing multiple values separated by a pipe for TPU topology (e.g., `"2x2|4x4"`) is **strictly blocked** by `gcluster` client-side validation to avoid GKE admission rejection.
>
> **Best Practice (Queue-Based Fallback):**
> If you leave `--node-constraint` empty for TPU topology, GKE Kueue's `tryNextFlavor` cascading mechanism takes over automatically. Kueue will dynamically attempt to admit and schedule the job across all compatible resource pools (flavors) configured in the queue, mutating the pod template to target the single correct physical topology at admission time.

**Example 3: TPU Sub-Slicing**
If you want to schedule a job with a smaller TPU topology on a node pool with larger TPU slices (e.g., running a logical `2x2` workload on a physical `4x4` node pool):
* Specify the logical slice size in the `--topology` flag: `--topology 2x2` (or let it auto-discover from shorthand labels like `--compute-type v6e-4`)
* Specify the single physical topology size of the target node pool in `--node-constraint`: `--node-constraint "cloud.google.com/gke-tpu-topology=4x4"`

```bash
./gcluster job submit \
  --name my-subslicing-job \
  --image <CONTAINER_IMAGE> \
  --command "python app.py" \
  --compute-type v6e-4 \
  --node-constraint "cloud.google.com/gke-tpu-topology=4x4"
```

**Example 4: Use Placement Policy**
Use `--placement-policy` to name an existing GCE compact placement policy or workload policy. The job is pinned to nodes carrying that policy through the `cloud.google.com/placement-policy-name` node selector.

```bash
./gcluster job submit \
  ... \
  --name my-compact-job \
  --placement-policy "compact-placement"
```

*(Note: the policy must exist in the cluster's region and be attached to the target node pool. With `--gke-nap-provisioning`, GKE attaches it to the auto-created node pool instead; on machines that support compact placement the same name is also used as the `cloud.google.com/gke-placement-group` identifier.)*

A4X (`gb200-4`) and multi-host TPU 7x nodes require a `HIGH_THROUGHPUT` workload policy. When `--placement-policy` is omitted for these machine types, gcluster uses the policy attached to the matching node pool; under NAP it looks up, and if needed creates, the canonical policy (`gb200-4-1x72-placement-policy`, `tpu7x-<cores>-<topology>-placement-policy`) in the cluster's region.

**Example 5: Pod Failure Policy**
Use `--restart-on-exit-codes` to specify the allowlist of retriable container exit codes (`PodFailurePolicy` with `action: FailJob` on `NotIn`). Any non-zero exit code *not* in the list from the workload container fails the JobSet immediately, whereas exit codes in the list allow the job to restart up to the `--restarts` budget. The rules are always scoped to the workload container(s) (`workload-container`, or `workload-container-<n>` with parallel containers), so the exit code of a sidecar (ML Diagnostics, Cloud Storage FUSE, MTC, Pathways `pathways-rm`/`pathways-proxy`, a sidecar added in a custom `base.tmpl`, or one injected by a cluster webhook) never decides the outcome. A custom template must therefore keep the `workload-container` name prefix when this flag is used; otherwise `gcluster` fails fast before applying the manifest.

```bash
./gcluster job submit \
  ... \
  --name my-robust-job \
  --restart-on-exit-codes 1,137,143
```

*(Note: Exit code `143` corresponds to `SIGTERM` ($128 + 15$). Workload pods interrupted by Spot or Kueue preemption receive SIGTERM and exit with code 143; adding 143 ensures preempted pods are restarted rather than failing the job immediately).*

**Example 6: Private Registry & Service Account**
Use `--image-pull-secret` and `--service-account` for secure jobs. `--image-pull-secret` decides which pull secrets the pods get:

* Omitted: for each workload, Pathways, or ML Diagnostics telemetry sidecar image, `gcluster` attaches the `kubernetes.io/dockerconfigjson` secret in the target namespace that matches the image's registry, using the kubelet's matching rules. An image matched by more than one secret gets none (with a warning), and nothing is attached if the pods' service account (`--service-account`, else `default`) already lists `imagePullSecrets`.
* A comma-separated list: exactly those secrets are attached, so list every secret the workload needs.
* `--image-pull-secret=""`: no pull secrets are attached.

Discovery needs permission to list Secrets and read the ServiceAccount in the target namespace; without it, `gcluster` skips discovery and logs why. If a matching secret holds expired credentials, image pulls from that registry fail (even for public images); pass `--image-pull-secret=""` to attach none.

```bash
./gcluster job submit \
  ... \
  --name my-secure-job \
  --image-pull-secret "my-private-registry-secret" \
  --service-account "my-workload-sa"
```

**Example 7: Explicit Kueue Queue Selection**
Use `--queue` to submit the job to a specific Kueue LocalQueue.

```bash
./gcluster job submit \
  --name my-kueue-job \
  --command "python app.py" \
  --compute-type n2-standard-32 \
  --base-image python:3.9-slim \
  --build-context job_details \
  --queue "my-local-queue"
```

(Note: You would need to ensure a Kueue `LocalQueue` named `my-local-queue` is configured on your cluster.)

### Example 8: Targeting Provisioning Models (Spot/Reservation) on GKE NAP Clusters

> [!NOTE]
> The `--gke-nap-provisioning` and `--gke-nap-reservation` flags are supported **only** on GKE clusters with Node Auto-Provisioning (NAP) enabled. They cannot be used on static GKE clusters where NAP is disabled, and doing so will result in an immediate pre-flight validation error.

Use the `--gke-nap-provisioning spot` option to run your workload on Spot VMs:

```bash
./gcluster job submit \
  --name my-spot-job \
  --image <CONTAINER_IMAGE> \
  --command "python app.py" \
  --compute-type v6e-4 \
  --gke-nap-provisioning spot
```

Use the `--gke-nap-provisioning reservation` option and target a GCE reservation via the `--gke-nap-reservation` flag:

```bash
./gcluster job submit \
  --name my-reservation-job \
  --image <CONTAINER_IMAGE> \
  --command "python app.py" \
  --compute-type v6e-4 \
  --gke-nap-provisioning reservation \
  --gke-nap-reservation my-tpu-reservation
```

### 6.3 Job Retention (TTL)

By default, finished jobs are kept for 1 hour. You can change this using `--gke-ttl-after-finished` and pass flexible durations.

```bash
./gcluster job submit ... --gke-ttl-after-finished 10m # Keep for only 10 minutes
./gcluster job submit ... --gke-ttl-after-finished 2h  # Keep for 2 hours
```

### 6.4 Graceful Termination & Signal Handling

You can give your workloads a buffer period to save checkpoints or perform cleanups before they are forcefully killed using `--grace-period`.

```bash
./gcluster job submit ... --grace-period 2m # Allow 2 minutes for cleanup
```

#### Signal Forwarding & Cleanup
When a workload pod is evicted, cancelled, or preempted (e.g. on Spot VMs or Kueue preemption), GKE sends `SIGTERM` to the container:
* `gcluster` runs workload commands in their own process group and forwards `SIGTERM` to child processes so active operations terminate promptly.
* Post-command cleanup commands in the user script (such as checkpoint flushes or artifact uploads to Cloud Storage) continue to run before the pod grace period expires.
* If a workload is interrupted by `SIGTERM`, `gcluster` ensures it exits with code `143` even if cleanup commands exit `0`, preventing evicted pods from falsely reporting success.

#### Pathways Jobs

* The workload runs in the `pathways-head` pod, which keeps the Kubernetes default grace period of 30s whatever `--grace-period` is set to: cleanup after `SIGTERM`, including a final checkpoint, must finish within 30s. `--grace-period` sets how long the worker pods may take to stop. It has no effect on `--pathways-run-sps-workload` runs, which have no worker pods.
* With `--pathways-colocated-python-sidecar-image`, each worker pod takes the full `--grace-period` to stop, because the sidecar exits only when it is killed. A long grace period therefore delays JobSet restarts, and keeps the TPU nodes in use for that long after the JobSet finishes.

### 6.5 Topology & Scheduler

**Example 1: Topology Awareness**
Request a specific TPU slice topology using `--topology`.

```bash
./gcluster job submit \
  --project <PROJECT_ID> \
  --cluster <CLUSTER_NAME> \
  --location <REGION/ZONE> \
  --name my-topology-job \
  --base-image python:3.9-slim \
  --build-context job_details \
  --command "python app.py" \
  --compute-type v6e-16 \
  --topology 4x4
```

**Example 2: Scheduler Selection**
Use a specific GKE scheduler (e.g., `gke.io/topology-aware-auto`) using `--gke-scheduler`.

```bash
./gcluster job submit \
  --project <PROJECT_ID> \
  --cluster <CLUSTER_NAME> \
  --location <REGION/ZONE> \
  --name my-scheduler-job \
  --command "python app.py" \
  --compute-type n2-standard-32 \
  --base-image python:3.9-slim \
  --build-context job_details \
  --gke-scheduler gke.io/topology-aware-auto
```

## 7. Sophisticated Workloads: MaxText

### 7.1 Llama3.1-8B on TPU v6e

This section describes how to deploy a more complex workload, specifically training a Llama3.1-8B model using MaxText on a TPU v6e cluster.

#### 7.1.1 Prepare MaxText Workload Directory

Create a directory named `maxtext_workload_v6e` and place the following files inside it.

#### `cluster-toolkit/maxtext_workload_v6e/requirements.txt`

```text
psutil
jaxtyping
tiktoken
sentencepiece
ray
fastapi
uvicorn
portpicker
pydantic
ninja
Pillow
gcsfs
omegaconf
jsonlines
PyYAML
safetensors
tabulate
tensorstore
transformers
datasets
evaluate
nltk
pandas
ml_collections
ml_dtypes
pathwaysutils
orbax
grain
tensorflow_text
tensorflow_datasets
tqdm
```

#### `cluster-toolkit/maxtext_workload_v6e/Dockerfile`

```dockerfile
# Use the recommended base image
FROM us-docker.pkg.dev/cloud-tpu-images/jax-ai-image/tpu:jax0.6.1-rev1

# Set the working directory
WORKDIR /deps

# Install system dependencies
RUN apt-get update && apt-get install -y dnsutils

# Install MaxText monitoring and Python requirements at image build time
RUN pip install --no-cache-dir google-cloud-monitoring
COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt

# Clone MaxText
RUN git clone https://github.com/AI-Hypercomputer/maxtext.git /app \
    && cd /app \
    && git checkout tpu-recipes-v0.1.4

# Set working directory to MaxText root for the runner
WORKDIR /app

# Copy the wrapper script
COPY run_maxtext.sh /app/run_maxtext.sh
RUN chmod +x /app/run_maxtext.sh

# Entrypoint is left to default or overridden by gcluster
```

#### `cluster-toolkit/maxtext_workload_v6e/run_maxtext.sh`

```bash
#!/bin/bash

# Exit on error
set -e

echo "Starting MaxText Workload..."

# 1. Set environment variables
# Combine all the required XLA flags into LIBTPU_INIT_ARGS
export LIBTPU_INIT_ARGS=" --xla_tpu_scoped_vmem_limit_kib=98304 --xla_tpu_use_minor_sharding_for_major_trivial_input=true --xla_tpu_relayout_group_size_threshold_for_reduce_scatter=1 --xla_tpu_assign_all_reduce_scatter_layout=true --xla_tpu_enable_data_parallel_all_reduce_opt=true --xla_tpu_enable_async_collective_fusion_fuse_all_reduce=false --xla_tpu_enable_sparse_core_collective_offload_all_reduce=true --xla_tpu_enable_all_reduce_offload_tracing=true --xla_tpu_use_tc_device_shape_on_sc=true --xla_sc_enable_instruction_fusion=false --xsc_disjoint_spmem=false --xla_sc_disable_megacore_partitioning=true --2a886c8_chip_config_name=megachip_tccontrol --xla_tpu_enable_all_experimental_scheduler_features=true --xla_tpu_enable_scheduler_memory_pressure_tracking=true --xla_tpu_host_transfer_overlap_limit=24 --xla_tpu_aggressive_opt_barrier_removal=ENABLED --xla_lhs_prioritize_async_depth_over_stall=ENABLED --xla_tpu_enable_ag_backward_pipelining=true --xla_should_allow_loop_variant_parameter_in_chain=ENABLED --xla_should_add_loop_invariant_op_in_chain=ENABLED --xla_max_concurrent_host_send_recv=100 --xla_tpu_scheduler_percent_shared_memory_limit=100 --xla_latency_hiding_scheduler_rerun=2 --xla_jf_spmd_threshold_for_windowed_einsum_mib=1000000"

export JAX_PLATFORMS="tpu,cpu"
export ENABLE_PJRT_COMPATIBILITY=true

# 2. Extract arguments
OUTPUT_DIR=${1}
if [ -z "$OUTPUT_DIR" ]; then
  echo "Error: Output directory argument missing."
  echo "Usage: $0 <output_gcs_bucket>"
  exit 1
fi

MODEL_NAME=${2:-"llama3.1-8b"}

echo "LIBTPU_INIT_ARGS=$LIBTPU_INIT_ARGS"
echo "OUTPUT_DIR=$OUTPUT_DIR"
echo "MODEL_NAME=$MODEL_NAME"

# 3. Run training
python3 -m MaxText.train MaxText/configs/base.yml \
    per_device_batch_size=3 \
    ici_fsdp_parallelism=-1 \
    remat_policy=custom \
    decoder_layer_input=offload \
    out_proj=offload \
    query_proj=offload \
    key_proj=offload \
    value_proj=offload \
    max_target_length=8192 \
    attention=flash \
    use_iota_embed=True \
    dataset_path=gs://max-datasets-rogue \
    dataset_type=synthetic \
    enable_checkpointing=False \
    sa_block_q=2048 \
    sa_block_kv=2048 \
    sa_block_kv_compute=2048 \
    sa_block_q_dkv=2048 \
    sa_block_kv_dkv=2048 \
    sa_block_kv_dkv_compute=2048 \
    sa_block_q_dq=2048 \
    sa_block_kv_dq=2048 \
    sa_use_fused_bwd_kernel=True \
    profiler=xplane \
    skip_first_n_steps_for_profiler=10 \
    profiler_steps=5 \
    steps=20 \
    monitor_goodput=True \
    enable_goodput_recording=True \
    model_name=$MODEL_NAME \
    base_output_directory=$OUTPUT_DIR \
    use_vertex_tensorboard=false
```

#### `cluster-toolkit/maxtext_workload_v6e/build.sh`

```bash
#!/bin/bash
set -euo pipefail

# Configuration - UPDATE THESE (create the Artifact Registry repo once if it does not exist)
REGION="us-central1"
REPO="gcluster-repo"

# Get current project
PROJECT=$(gcloud config get-value project)

if [ -z "$PROJECT" ]; then
  echo "Error: Could not determine GCP project. Please run 'gcloud config set project YOUR_PROJECT_ID'"
  exit 1
fi

IMAGE_NAME="${REGION}-docker.pkg.dev/${PROJECT}/${REPO}/maxtext-runner:latest"

echo "Building image $IMAGE_NAME using Cloud Build..."
gcloud builds submit --tag "$IMAGE_NAME" .

echo "Image built successfully!"
echo "Next step: update configuration variables in submit.sh and run ./submit.sh"
```

#### `cluster-toolkit/maxtext_workload_v6e/submit.sh`

```bash
#!/bin/bash
set -euo pipefail

# Look up project
PROJECT=$(gcloud config get-value project)

if [ -z "$PROJECT" ]; then
  echo "Error: Could not determine GCP project. Please run 'gcloud config set project YOUR_PROJECT_ID'"
  exit 1
fi

# Configuration - UPDATE THESE
CLUSTER_NAME="v6e-cluster"
LOCATION="YOUR_REGION_OR_ZONE"  # GKE cluster region or zone (for example, us-east5-c)
REGION="us-central1"            # Artifact Registry region
REPO="gcluster-repo"
OUTPUT_DIR="gs://${PROJECT}/maxtext_output"
IMAGE_NAME="${REGION}-docker.pkg.dev/${PROJECT}/${REPO}/maxtext-runner:latest"

WL_SA_NAME="${CLUSTER_NAME}-gke-wl-sa"
NP_SA_NAME="${CLUSTER_NAME}-gke-np-sa"
echo "Ensuring permissions for ${WL_SA_NAME}..."
# Note: Ensure the SA matches the one created by the v6e blueprint (${CLUSTER_NAME}-gke-wl-sa)
gcloud projects add-iam-policy-binding "$PROJECT" --member="serviceAccount:${WL_SA_NAME}@${PROJECT}.iam.gserviceaccount.com" --role="roles/logging.logWriter" --condition=None --quiet > /dev/null
gcloud projects add-iam-policy-binding "$PROJECT" --member="serviceAccount:${WL_SA_NAME}@${PROJECT}.iam.gserviceaccount.com" --role="roles/storage.admin" --condition=None --quiet > /dev/null
gcloud projects add-iam-policy-binding "$PROJECT" --member="serviceAccount:${WL_SA_NAME}@${PROJECT}.iam.gserviceaccount.com" --role="roles/monitoring.metricWriter" --condition=None --quiet > /dev/null
gcloud projects add-iam-policy-binding "$PROJECT" --member="serviceAccount:${WL_SA_NAME}@${PROJECT}.iam.gserviceaccount.com" --role="roles/logging.viewer" --condition=None --quiet > /dev/null
gcloud projects add-iam-policy-binding "$PROJECT" --member="serviceAccount:${WL_SA_NAME}@${PROJECT}.iam.gserviceaccount.com" --role="roles/storage.objectViewer" --condition=None --quiet > /dev/null

echo "Ensuring permissions for node pool service account (${NP_SA_NAME})..."
gcloud projects add-iam-policy-binding "$PROJECT" --member="serviceAccount:${NP_SA_NAME}@${PROJECT}.iam.gserviceaccount.com" --role="roles/artifactregistry.reader" --condition=None --quiet > /dev/null
gcloud projects add-iam-policy-binding "$PROJECT" --member="serviceAccount:${NP_SA_NAME}@${PROJECT}.iam.gserviceaccount.com" --role="roles/storage.objectViewer" --condition=None --quiet > /dev/null

echo "Submitting MaxText job to cluster $CLUSTER_NAME..."

# Resolve gcluster from parent checkout/bundle, PATH, or current directory
if [ -x "../gcluster" ]; then
  GCLUSTER="../gcluster"
elif command -v gcluster >/dev/null 2>&1; then
  GCLUSTER="gcluster"
else
  GCLUSTER="./gcluster"
fi

"$GCLUSTER" job submit \
    --project "$PROJECT" \
    --name maxtext-llama3-1-v6e8 \
    --cluster "$CLUSTER_NAME" \
    --location "$LOCATION" \
    --image "$IMAGE_NAME" \
    --command "cd /app && sed -i 's/use_vertex_tensorboard=false/use_vertex_tensorboard=false run_name=llama3-1-v6e8-test1/g' run_maxtext.sh && bash run_maxtext.sh $OUTPUT_DIR" \
    --compute-type v6e-8 \
    --num-slices 1 \
    --topology 2x4 \
    --priority medium \
    --service-account workload-identity-k8s-sa
```

> [!TIP]
> Baking Python packages into the `Dockerfile` and building once with `gcloud builds submit` avoids running inline `pip install` on every TPU pod startup, keeping multi-host and multi-slice runs fast, consistent across pods, and resilient to transient PyPI errors. Pin package versions in `requirements.txt` for fully reproducible builds.

#### 7.1.2 Build and Submit

Ensure the Artifact Registry Docker repository (`REPO` in `REGION`, e.g. `gcluster-repo`) exists (see the `gcloud artifacts repositories create` command in [Section 4](#4-submit-the-sample-job)), update the configuration variables (`REGION`, `REPO`, `CLUSTER_NAME`, `LOCATION`, `OUTPUT_DIR`) in `build.sh` and `submit.sh`, then build and submit:

```bash
cd maxtext_workload_v6e
chmod +x build.sh submit.sh
./build.sh
./submit.sh
```

#### 7.1.3 Verify Job and Logs

You can verify the job status and check logs using `gcluster` or `kubectl`.

**Using `gcluster`**:

```bash
# List jobs (use ../gcluster if running from a source checkout or bundle)
gcluster job list --project YOUR_PROJECT_ID --cluster YOUR_CLUSTER_NAME --location YOUR_REGION_OR_ZONE

# View logs
gcluster job logs maxtext-llama3-1-v6e8 --project YOUR_PROJECT_ID --cluster YOUR_CLUSTER_NAME --location YOUR_REGION_OR_ZONE
```

**Using `kubectl`**:

```bash
# Get pods
kubectl get pods --namespace default -l jobset.sigs.k8s.io/jobset-name=maxtext-llama3-1-v6e8

# View logs for a specific pod
kubectl logs YOUR_POD_NAME --namespace default
```

### 7.2 Llama3.1-8B on TPU v7x

This section describes how to deploy the MaxText workload specifically optimized for TPU v7x (Ironwood) hardware.

#### 7.2.1 Prepare MaxText v7x Workload Directory

Create a directory named `maxtext_workload_v7x` and place the following files inside it.

#### `cluster-toolkit/maxtext_workload_v7x/requirements.txt`

```text
psutil
jaxtyping
tiktoken
sentencepiece
ray
fastapi
uvicorn
portpicker
pydantic
ninja
Pillow
gcsfs
omegaconf
jsonlines
PyYAML
safetensors
tabulate
tensorstore
transformers
datasets
evaluate
nltk
pandas
ml_collections
ml_dtypes
pathwaysutils
orbax
grain
tensorflow_text
tensorflow_datasets
tqdm
```

#### `cluster-toolkit/maxtext_workload_v7x/Dockerfile`

```dockerfile
# Use the recommended base image for TPU7x
FROM us-docker.pkg.dev/cloud-tpu-images/jax-ai-image/tpu:jax0.8.2-rev1

# Set the working directory
WORKDIR /deps

# Install system dependencies
RUN apt-get update && apt-get install -y dnsutils

# Install MaxText dependencies
RUN pip install google-cloud-monitoring

# Install Python requirements
COPY requirements.txt .
RUN pip install -r requirements.txt

# Clone MaxText
RUN git clone https://github.com/AI-Hypercomputer/maxtext.git /app \
    && cd /app \
    && git checkout maxtext-tutorial-v1.0.0

# Set working directory to MaxText root for the runner
WORKDIR /app

# Copy the wrapper script
COPY run_maxtext.sh /app/run_maxtext.sh
RUN chmod +x /app/run_maxtext.sh

# Entrypoint is left to default or overridden by gcluster
```

#### `cluster-toolkit/maxtext_workload_v7x/run_maxtext.sh`

```bash
#!/bin/bash

# Exit on error
set -e

echo "Starting MaxText Workload..."

# 1. Set environment variables
export ENABLE_PATHWAYS_PERSISTENCE='1'
# Combine all the required XLA flags into LIBTPU_INIT_ARGS
export LIBTPU_INIT_ARGS=" --xla_tpu_scoped_vmem_limit_kib=61440 --xla_tpu_bf16_emission_mode=NATIVE_EMISSION --xla_tpu_enable_sparse_core_collective_offload_all_reduce=true --xla_tpu_use_single_sparse_core_for_all_gather_offload=true "

export JAX_PLATFORMS="tpu,cpu"
export ENABLE_PJRT_COMPATIBILITY=true
export PYTHONPATH=$PYTHONPATH:$(pwd)/src
export JAX_TRACEBACK_FILTERING=off

# 2. Extract arguments
OUTPUT_DIR=${1}
if [ -z "$OUTPUT_DIR" ]; then
  echo "Error: Output directory argument missing."
  echo "Usage: $0 <output_gcs_bucket>"
  exit 1
fi

MODEL_NAME=${2:-"llama3.1-8b"}

echo "LIBTPU_INIT_ARGS=$LIBTPU_INIT_ARGS"
echo "OUTPUT_DIR=$OUTPUT_DIR"
echo "MODEL_NAME=$MODEL_NAME"

# 3. Run training
python3 src/MaxText/train.py src/MaxText/configs/base.yml \
    model_name=$MODEL_NAME \
    skip_jax_distributed_system=False \
    dtype=bfloat16 \
    per_device_batch_size=1 \
    ici_fsdp_parallelism=64 \
    max_target_length=4096 \
    profiler=xplane \
    profile_periodically_period=10000 \
    async_checkpointing=False \
    enable_checkpointing=False \
    use_iota_embed=True \
    remat_policy=custom \
    decoder_layer_input=offload \
    query_proj=offload \
    key_proj=offload \
    value_proj=offload \
    out_proj=offload \
    dataset_type=synthetic \
    opt_type=adamw \
    mu_dtype=bfloat16 \
    tokenizer_type=tiktoken \
    tokenizer_path=assets/tokenizer_llama3.tiktoken \
    sa_use_fused_bwd_kernel=True \
    attention=flash \
    steps=30 \
    base_output_directory=$OUTPUT_DIR \
    use_vertex_tensorboard=false
```

#### `cluster-toolkit/maxtext_workload_v7x/build.sh`

```bash
#!/bin/bash
set -euo pipefail

# Configuration - UPDATE THESE (create the Artifact Registry repo once if it does not exist)
REGION="us-central1"
REPO="gcluster-repo"

# Get current project
PROJECT=$(gcloud config get-value project)

if [ -z "$PROJECT" ]; then
  echo "Error: Could not determine GCP project. Please run 'gcloud config set project YOUR_PROJECT_ID'"
  exit 1
fi

IMAGE_NAME="${REGION}-docker.pkg.dev/${PROJECT}/${REPO}/maxtext-runner-7x:latest"

echo "Building image $IMAGE_NAME using Cloud Build..."
gcloud builds submit --tag "$IMAGE_NAME" .

echo "Image built successfully!"
echo "Next step: update configuration variables in submit.sh and run ./submit.sh"
```

#### `cluster-toolkit/maxtext_workload_v7x/submit.sh`

```bash
#!/bin/bash
set -euo pipefail

# Look up project
PROJECT=$(gcloud config get-value project)

if [ -z "$PROJECT" ]; then
  echo "Error: Could not determine GCP project. Please run 'gcloud config set project YOUR_PROJECT_ID'"
  exit 1
fi

# Configuration - UPDATE THESE
CLUSTER_NAME="tpu7x-cluster"
LOCATION="YOUR_REGION_OR_ZONE"  # GKE cluster region or zone
REGION="us-central1"            # Artifact Registry region
REPO="gcluster-repo"
OUTPUT_DIR="gs://${PROJECT}/maxtext_output_7x"
IMAGE_NAME="${REGION}-docker.pkg.dev/${PROJECT}/${REPO}/maxtext-runner-7x:latest"

WL_SA_NAME="${CLUSTER_NAME}-gke-wl-sa"
NP_SA_NAME="${CLUSTER_NAME}-gke-np-sa"
echo "Ensuring permissions for ${WL_SA_NAME}..."
# Note: Ensure the SA matches the one created by the 7x blueprint (${CLUSTER_NAME}-gke-wl-sa)
gcloud projects add-iam-policy-binding "$PROJECT" --member="serviceAccount:${WL_SA_NAME}@${PROJECT}.iam.gserviceaccount.com" --role="roles/logging.logWriter" --condition=None --quiet > /dev/null
gcloud projects add-iam-policy-binding "$PROJECT" --member="serviceAccount:${WL_SA_NAME}@${PROJECT}.iam.gserviceaccount.com" --role="roles/storage.admin" --condition=None --quiet > /dev/null
gcloud projects add-iam-policy-binding "$PROJECT" --member="serviceAccount:${WL_SA_NAME}@${PROJECT}.iam.gserviceaccount.com" --role="roles/monitoring.metricWriter" --condition=None --quiet > /dev/null
gcloud projects add-iam-policy-binding "$PROJECT" --member="serviceAccount:${WL_SA_NAME}@${PROJECT}.iam.gserviceaccount.com" --role="roles/logging.viewer" --condition=None --quiet > /dev/null
gcloud projects add-iam-policy-binding "$PROJECT" --member="serviceAccount:${WL_SA_NAME}@${PROJECT}.iam.gserviceaccount.com" --role="roles/storage.objectViewer" --condition=None --quiet > /dev/null

echo "Ensuring permissions for node pool service account (${NP_SA_NAME})..."
gcloud projects add-iam-policy-binding "$PROJECT" --member="serviceAccount:${NP_SA_NAME}@${PROJECT}.iam.gserviceaccount.com" --role="roles/artifactregistry.reader" --condition=None --quiet > /dev/null
gcloud projects add-iam-policy-binding "$PROJECT" --member="serviceAccount:${NP_SA_NAME}@${PROJECT}.iam.gserviceaccount.com" --role="roles/storage.objectViewer" --condition=None --quiet > /dev/null

echo "Submitting MaxText job to cluster $CLUSTER_NAME..."

# Resolve gcluster from parent checkout/bundle, PATH, or current directory
if [ -x "../gcluster" ]; then
  GCLUSTER="../gcluster"
elif command -v gcluster >/dev/null 2>&1; then
  GCLUSTER="gcluster"
else
  GCLUSTER="./gcluster"
fi

"$GCLUSTER" job submit \
    --project "$PROJECT" \
    --name maxtext-llama3-1-tpu7x \
    --cluster "$CLUSTER_NAME" \
    --location "$LOCATION" \
    --image "$IMAGE_NAME" \
    --command "cd /app && sed -i 's/use_vertex_tensorboard=false/use_vertex_tensorboard=false run_name=llama3-1-7x-test1/g' run_maxtext.sh && bash run_maxtext.sh $OUTPUT_DIR" \
    --compute-type tpu7x \
    --num-slices 1 \
    --topology 2x4x4 \
    --priority medium \
    --service-account workload-identity-k8s-sa
```

To disable parallel containers and use a single container per VM, add the `--gke-disable-parallel-containers` flag to the `"$GCLUSTER" job submit` command in `submit.sh`:

```bash
"$GCLUSTER" job submit \
    --project "$PROJECT" \
    --name maxtext-llama3-1-tpu7x \
    --cluster "$CLUSTER_NAME" \
    --location "$LOCATION" \
    --image "$IMAGE_NAME" \
    --command "cd /app && sed -i 's/use_vertex_tensorboard=false/use_vertex_tensorboard=false run_name=llama3-1-7x-test1/g' run_maxtext.sh && bash run_maxtext.sh $OUTPUT_DIR" \
    --compute-type tpu7x \
    --num-slices 1 \
    --topology 2x4x4 \
    --priority medium \
    --service-account workload-identity-k8s-sa \
    --gke-disable-parallel-containers
```

#### 7.2.2 Build and Submit

Ensure the Artifact Registry Docker repository (`REPO` in `REGION`, e.g. `gcluster-repo`) exists (see the `gcloud artifacts repositories create` command in [Section 4](#4-submit-the-sample-job)), update the configuration variables (`REGION`, `REPO`, `CLUSTER_NAME`, `LOCATION`, `OUTPUT_DIR`) in `build.sh` and `submit.sh`, then build and submit:

```bash
cd maxtext_workload_v7x
chmod +x build.sh submit.sh
./build.sh
./submit.sh
```

#### 7.2.3 Verify Job and Logs

TPU v7x utilizes Megacore, which initializes 2 logical devices per chip. For a 32-chip slice (2x4x4 topology), you should see 64 logical devices in the logs.

**Using `gcluster`**:

```bash
# List jobs (use ../gcluster if running from a source checkout or bundle)
gcluster job list --project YOUR_PROJECT_ID --cluster YOUR_CLUSTER_NAME --location YOUR_REGION_OR_ZONE

# View logs
gcluster job logs maxtext-llama3-1-tpu7x --project YOUR_PROJECT_ID --cluster YOUR_CLUSTER_NAME --location YOUR_REGION_OR_ZONE
```

**Verification Highlights**:
In the logs, look for successful JAX initialization and step processing:

```text
System Information: Jax Version: 0.8.2
System Information: Jax Backend: PJRT C API
TFRT TPU7x
Num_devices: 64, shape (1, 1, 64, 1, 1, 1, 1, 1, 1, 1, 1, 1)
...
completed step: 4, seconds: 1.182, TFLOP/s/device: 167.154, Tokens/s/device: 3464.384, loss: 10.187
completed step: 5, seconds: 1.186, TFLOP/s/device: 166.597, Tokens/s/device: 3452.840, loss: 9.184
```

## 8. Advanced GKE infrastructure features

This section details how the `gcluster job submit` command orchestrates advanced Google Kubernetes Engine (GKE) hardware and scheduling capabilities, such as dynamic slice reconfiguration, the Pathways distributed AI framework, and GKE Node Auto-Provisioning (NAP).

> [!NOTE]
> For complete infrastructure formation guidelines, cluster blueprint Terraform variable configurations, and module requirements for deploying clusters that support these features, see the [guide to advanced GKE infrastructure features](gke-advanced-features.md).

---

### 8.1 Dynamic slicing (TPU v7x and future generations)

GKE Dynamic Slicing provides flexible TPU capacity scheduling by letting you logically group or slice physical nodes dynamically. In Cluster Toolkit and GKE, dynamic slicing is supported starting with TPU v7x (Ironwood) and future TPU generations (earlier generations like TPU v4, TPU v5e, TPU v5p, and TPU v6e require static slice topologies). Dynamic slicing supports both superslicing (aggregating multiple physical cubes into larger topologies) and subslicing (partitioning a single cube into smaller fractional topologies) dynamically at job submission time.

#### Capabilities and scheduling benefits

Dynamic slicing provides the following scheduling capabilities:

* **Dynamic superslicing:** Aggregate multiple physical TPU v7x cubes together into a larger logical slice (such as combining multiple `4x4x4` cubes into `4x4x8` or `4x4x16` topologies) dynamically for large-scale distributed training. TPU v7x dynamic slicing also supports twisted torus super-slice topologies via the `*_twisted` suffix (`4x4x8_twisted`, `4x8x8_twisted`, `8x8x16_twisted`, `8x16x16_twisted`, `12x12x24_twisted`, `12x24x24_twisted`, and `16x16x32_twisted`) at job submission time (`--topology 4x4x8_twisted`); deploy untwisted `4x4x4` cubes on the cluster and select `*_twisted` per job.
* **Dynamic subslicing:** Partition a single physical TPU cube into smaller fractional topologies (such as slicing a `4x4x4` cube into `2x2x4` or `2x4x4` sub-slices) dynamically, enabling efficient bin-packing and co-tenancy for smaller workloads.
* **Latency optimization:** Kueue Topology-Aware Scheduling (TAS) places TPU pods with minimal network hop latency across the physical TPU interconnect mesh, maximizing distributed training throughput.
* **Multi-slice synchronization:** For multi-slice jobs (`--num-slices > 1`), Cluster Toolkit coordinates slice-level reservations to ensure that all slices are acquired concurrently, preventing mismatched scaling.
* **Internal scheduling annotations:** Cluster Toolkit emits `cloud.google.com/gke-tpu-slice-topology` on dynamic-slicing workloads; for sub-slices and single cubes it also sets Kueue partition annotations (`cloud.google.com/gke-tpu-partition-TOPOLOGY-id`), while for TPU v7x super-slices and `*_twisted` topologies the Kueue slice controller webhook populates the cube-level TAS annotations automatically.

#### Example CLI command

To submit a dynamic slicing workload on TPU v7x nodes, run `gcluster job submit` with `--compute-type tpu7x` and your requested `--topology`. Dynamic-slicing detection is scoped to the target queue's Kueue `ClusterQueue` `AdmissionCheck` (falling back to node-pool workload policies when the queue cannot be read), so pass `--queue` explicitly on clusters that mix static and dynamic-slicing pools:

```shell
./gcluster job submit \
  --name my-dynamic-slice-job \
  --image <CONTAINER_IMAGE> \
  --command "python train.py" \
  --compute-type tpu7x \
  --topology 4x4x4
```

#### GKE documentation reference

* [TPU Dynamic Slicing on GKE Concepts](https://cloud.google.com/kubernetes-engine/docs/concepts/dynamic-slicing)
* [Scheduling Dynamic Slices with Kueue and TAS on GKE](https://cloud.google.com/kubernetes-engine/docs/how-to/use-gke-dynamic-slicing)

---

### 8.2 Pathways distributed AI framework

Pathways is a distributed execution framework for large-scale multi-slice machine learning workloads. The `gcluster job submit` command provides end-to-end integration for deploying Pathways-enabled jobs on GKE.

#### Capabilities and workload orchestration roles

Pathways integration provides the following orchestration capabilities:

* **Multi-role JobSet orchestration:** When you specify the `--pathways` flag, Cluster Toolkit generates and coordinates a multi-role JobSet comprising the Resource Manager (`pathways-rm`), Proxy server (`pathways-proxy`), and JAX worker pods.
* **Kueue resource management:** Cluster Toolkit automatically maps multi-slice resource limits and unifies Kueue ClusterQueue resource groups so that coordinator and worker pods schedule without resource deadlocks.
* **Headless execution mode:** With the `--pathways-headless` flag, Cluster Toolkit provisions the Pathways server infrastructure without requiring a client workload container, letting external clients (such as local notebooks) connect to the cluster.
* **Shared Pathways Service (SPS) mode:** With the `--pathways-deploy-sps` flag, Cluster Toolkit deploys a long-running Shared Pathways Service instance: `pathways-head` runs only `pathways-rm` (no proxy or workload container, because each SPS client brings its own proxy), the TPU worker pods keep running with optional colocated Python sidecar support, and `--restarts` and `--pathways-max-slice-restarts` default to `30` and `1000000`. The command prints the in-cluster service endpoint (`<name>-pathways-head-0-0.<name>:29001`). With `--pathways-run-sps-workload <instance-or-endpoint>`, Cluster Toolkit runs a workload against an existing SPS instance (auto-discovering its `instance_type`, `gcs_scratch_location`, proxy image (derived from the instance's server image; pass `--pathways-proxy-server-image` when that image is pinned by digest), Kueue queue, and colocated Python sidecar): locally in your terminal via a port-forwarded `pathways-proxy` pod when no container image is passed, or inside the cluster when `--image` (or `--base-image` + `--build-context`) is passed.
* **Completion and restart semantics:** In non-headless mode, the JobSet's `successPolicy` tracks `pathways-head`: when `workload-container` exits `0`, the entire JobSet is marked `Completed` and the worker pods are torn down; when it exits non-zero (including `143` on `SIGTERM`), the JobSet `failurePolicy` restarts the job up to `--restarts` times. Ensure your training command exits non-zero on fatal errors (for example, if a framework catches checkpoint or data-loader exceptions and exits `0` early, the JobSet will complete as `Succeeded` instead of restarting). Each Pathways worker restarts in place when the client disconnects, so the end of a successful run does not fail the worker Job. With `--pathways-max-slice-restarts 0` (the default without elastic slices), a worker pod that fails or is preempted fails the worker Job, so the JobSet `failurePolicy` recreates every slice (up to `--restarts`; with `--restarts 0` the JobSet fails).
* **Environment variables:** gcluster sets defaults in each Pathways container, for example `JAX_PLATFORMS=proxy` and `JAX_BACKEND_TARGET` in `workload-container`, `ABSL_FLAGS=--pathways_pipe_unreachable_timeout=60s` in `pathways-rm`, `pathways-proxy`, `workload-container` and `pathways-worker`, and `TCMALLOC_RELEASE_RATE=10`, `GRPC_SERVER_ADDRESS=0.0.0.0:50051`, `CLOUD_PATHWAYS_SIDECAR_SHM_DIRECTORY=/tmp/sidecar` and `PYTHONUNBUFFERED=1` in `colocated-python-sidecar`. A variable you pass with `--env` (workload container), `--pathways-proxy-env`, `--pathways-server-env`, `--pathways-worker-env` or `--pathways-sidecar-env` replaces the default of the same name in that container, so include `--pathways_pipe_unreachable_timeout=60s` in your own `ABSL_FLAGS` value to keep that timeout.
* **User storage mounts (`--mount`):** User `--mount` volumes and `gke-gcsfuse/volumes` annotations are injected on `pathways-head` only when a workload container runs (omitted for `--pathways-headless` and `--pathways-deploy-sps`) and on TPU `worker` pods only when `--pathways-colocated-python-sidecar-image` is set, avoiding unused GCS FUSE sidecars and unnecessary PVC attachments on pods that run only Pathways binaries. Passing `--mount` with `--pathways-headless` or `--pathways-deploy-sps` requires `--pathways-colocated-python-sidecar-image` (unless a custom `pathways_jobset.tmpl` attaches user volumes). If `--pathways-worker-args` or `--pathways-worker-env` references a `--mount` path while TPU workers do not mount user volumes, `gcluster` logs a warning; if you need worker-side mounts without a colocated Python sidecar, extract `pathways_jobset.tmpl` (`gcluster job gke-template-extract` with `--gke-custom-templates-path`) and ungate `.VolumesYAML`, `pathways-worker`'s `.VolumeMountsYAML`, and (for GCS FUSE mounts) `gke-gcsfuse/volumes: "true"` on the `worker` pod.

#### Example CLI commands

To submit a standard multi-slice Pathways training workload, enter the following command:

```shell
./gcluster job submit \
  --name my-pathways-job \
  --image <CONTAINER_IMAGE> \
  --command "python train_pathways.py" \
  --compute-type v6e-16 \
  --pathways \
  --pathways-gcs-location gs://BUCKET_NAME/pathways-artifacts
```

To submit a headless Pathways server cluster, enter the following command:

```shell
./gcluster job submit \
  --name my-pathways-headless \
  --compute-type v6e-16 \
  --pathways \
  --pathways-gcs-location gs://BUCKET_NAME/pathways-artifacts \
  --pathways-headless
```

To deploy a Shared Pathways Service (SPS) instance, enter the following command:

```shell
./gcluster job submit \
  --name my-pathways-sps \
  --compute-type v6e-16 \
  --pathways \
  --pathways-gcs-location gs://BUCKET_NAME/pathways-artifacts \
  --pathways-deploy-sps
```

To run a workload against an existing SPS instance in your local terminal (deploying an ephemeral `pathways-proxy` pod in the cluster, port-forwarding to it, and cleaning it up on exit), enter the following command:

```shell
./gcluster job submit \
  --name my-sps-client-local \
  --pathways \
  --pathways-run-sps-workload my-pathways-sps \
  --command "python train_pathways.py"
```

To run a containerized workload inside the cluster against an existing SPS instance, pass `--image` (or `--base-image` and `--build-context`):

```shell
./gcluster job submit \
  --name my-sps-client-job \
  --image <CONTAINER_IMAGE> \
  --pathways \
  --pathways-run-sps-workload my-pathways-sps \
  --num-slices 1 \
  --command "python train_pathways.py"
```

#### Colocated Python sidecar images

The colocated Python sidecar (`--pathways-colocated-python-sidecar-image`), the Pathways server (`pathways-rm` and `pathways-worker`) and the proxy (`pathways-proxy`) should come from the same Pathways release. `gcluster` cannot verify before submission that a set of images works together.

The public images are published for each release in three repositories:

| Image | Repository |
| --- | --- |
| Colocated Python sidecar | `us-docker.pkg.dev/cloud-tpu-v2-images/cloud-pathways/colocated_python_sidecar` |
| Server | `us-docker.pkg.dev/cloud-tpu-v2-images/cloud-pathways/server` |
| Proxy | `us-docker.pkg.dev/cloud-tpu-v2-images/cloud-pathways/proxy_server` |

Every release tag exists in all three repositories:

* `jax-<version>` (for example `jax-0.11.2`): the newest build for that JAX version. It moves when a new build is published.
* `<yyyymmdd>-jax_<version>` (for example `20261124-jax_0.11.2`): the build of one day. Use it to pin a release.
* `latest`: the newest build for the newest JAX version.

To choose a version, take the sidecar tag for the JAX version of your workload. The workload must run the same Python, JAX, jaxlib and cloudpickle versions as the sidecar, which lists them in `/opt/venv/server_constraints.txt`:

```shell
docker run --rm --platform linux/amd64 --entrypoint cat \
  us-docker.pkg.dev/cloud-tpu-v2-images/cloud-pathways/colocated_python_sidecar:jax-0.11.2 \
  /opt/venv/server_constraints.txt
```

How `gcluster` picks the server and proxy images:

* **Public sidecar** (`us-docker.pkg.dev/cloud-tpu-v2-images/cloud-pathways/colocated_python_sidecar`, with or without a tag or digest): every server or proxy image that you don't pass is set to the `cloud-pathways` image with the sidecar's tag, and `gcluster` logs the images it chose. If the sidecar reference is pinned by digest without a release tag (for example `@sha256:...`), `gcluster` returns an error unless you pass `--pathways-server-image` and `--pathways-proxy-server-image` (or `--pathways-server-image` with `--pathways-deploy-sps`). If it uses an unrecognized tag without a digest, `gcluster` uses `latest` and warns. If it includes both a release tag and a digest (for example `:jax-0.11.2@sha256:...`), `gcluster` uses that tag for the server and proxy images and warns that container runtimes pull the sidecar by digest instead. Images that you pass are always used as given, and `gcluster` does not derive `--pathways-proxy-server-image` from `--pathways-server-image` (or vice versa): if you pass `--pathways-server-image`, `--pathways-proxy-server-image`, or `--pathways-worker-image` while leaving other server/proxy images unset, the unset ones still use the `cloud-pathways` image of the sidecar's release, and `gcluster` warns.
* **Any other sidecar**, including one that you built from the public sidecar image: `gcluster` can't tell which release it belongs to. Every server or proxy image that you don't pass stays at the `gcluster` default (`us-docker.pkg.dev/cloud-tpu-v2-images/pathways/server:latest` and `us-docker.pkg.dev/cloud-tpu-v2-images/pathways/proxy_server:latest`), and `gcluster` warns. These defaults don't work with the public sidecar or with images built from it, so pass `--pathways-server-image` and `--pathways-proxy-server-image` from `cloud-pathways` with the tag of your sidecar's base image.
* **No sidecar:** the `gcluster` defaults apply.

With `--pathways-deploy-sps`, the `pathways-head` pod runs no proxy, so only the server image counts in these rules.

For example, to run a workload with the public sidecar for JAX 0.11.2, pinned to the build of one day, pass only the sidecar image; `gcluster` runs `pathways-rm`, `pathways-worker` and `pathways-proxy` from `cloud-pathways/server:20261124-jax_0.11.2` and `cloud-pathways/proxy_server:20261124-jax_0.11.2`:

```shell
./gcluster job submit \
  --name my-sidecar-job \
  --image <CONTAINER_IMAGE> \
  --command "python train_pathways.py" \
  --compute-type v6e-16 \
  --pathways \
  --pathways-gcs-location gs://BUCKET_NAME/pathways-artifacts \
  --pathways-colocated-python-sidecar-image us-docker.pkg.dev/cloud-tpu-v2-images/cloud-pathways/colocated_python_sidecar:20261124-jax_0.11.2
```

For a sidecar that you built from that public image and pushed to your own registry, also pass the server and proxy images of the same release:

```shell
./gcluster job submit \
  --name custom-sidecar-job \
  --image <CONTAINER_IMAGE> \
  --command "python train_pathways.py" \
  --compute-type v6e-16 \
  --pathways \
  --pathways-gcs-location gs://BUCKET_NAME/pathways-artifacts \
  --pathways-colocated-python-sidecar-image <SIDECAR_IMAGE> \
  --pathways-server-image us-docker.pkg.dev/cloud-tpu-v2-images/cloud-pathways/server:20261124-jax_0.11.2 \
  --pathways-proxy-server-image us-docker.pkg.dev/cloud-tpu-v2-images/cloud-pathways/proxy_server:20261124-jax_0.11.2
```

#### Head node resources and sizing

Each `pathways-head` pod isolates itself from other JobSet pods on the same CPU node (`alpha.jobset.sigs.k8s.io/exclusive-topology: kubernetes.io/hostname`) with `Burstable` QoS (dedicate or taint the head pool if non-JobSet workloads could otherwise co-locate on it). Its containers set baseline `requests` and omit `limits` so they can burst into the node's remaining allocatable CPU and memory:

| Container | CPU request | Memory request | Modes |
| :--- | :--- | :--- | :--- |
| `pathways-rm` | `2` | `8Gi` | Standard, headless, `--pathways-deploy-sps` |
| `pathways-proxy` | `8` | `32Gi` | Standard, headless, `--pathways-run-sps-workload` |
| `workload-container` | `2` | `8Gi` | Standard, in-cluster `--pathways-run-sps-workload` |

Combined baseline requests per `pathways-head` pod are `12` vCPU / `48Gi` in standard mode, `10` vCPU / `40Gi` in headless or in-cluster `--pathways-run-sps-workload` mode, `8` vCPU / `32Gi` in terminal `--pathways-run-sps-workload` mode, and `2` vCPU / `8Gi` with `--pathways-deploy-sps`.

For large models with heavy host-side weight staging or IFRT proxy transfers, size the CPU head node pool (`--pathways-head-np`, auto-detected from `cpu-np` / `pathways-np` or inherited from the target SPS instance) above the combined peak memory of your workload container, `pathways-proxy`, and `pathways-rm`, with enough nodes for concurrent head pods. When the default `n4-standard-64` `cpu-np` is too small, override `pathways_cpu_node_pool_machine_type` on `gke-cluster` (for example, 640–768 GiB machines such as `n4-highmem-80`, or `n2d-highmem-96` / `c3-highmem-88` when confidential nodes are enabled), or add a custom CPU `gke-node-pool` and target it with `--pathways-head-np`. On GKE clusters with Kueue enabled, live Pathways submissions may create or update a `pathways-flavor-<pool>` `ResourceFlavor` and update the `ClusterQueue` so the head pod matches before accelerator flavors (requires Kueue write access); a subsequent `kueue-config` Helm/Terraform update can drop the runtime-added flavor until the next submit re-adds it, so set `kueue.config_template_vars.pathways_node_pool` declaratively on Terraform-managed clusters when replacing `cpu-np`. Also note that the default `pathways_cpu_quota` (`480`) and `pathways_memory_quota` (`2000G`) cap total head requests (roughly 38 concurrent heads at the `12` vCPU / `48Gi` baseline), so raise them in `kueue.config_template_vars` alongside larger head requests or higher concurrency.

> [!NOTE]
>
> * Before applying the manifest, `gcluster` runs a best-effort warning preflight against namespace `LimitRange` and `ResourceQuota` objects (skipped on `--dry-run-out` or any policy read/parse error, such as RBAC `403`).
> * If the target namespace defines a Kubernetes `LimitRange` with `default` limits, `gcluster` warns when a container's `requests` exceed the default (which may cause Pod rejection unless overridden) and when the default will cap container bursting.
> * If the target namespace enforces a Kubernetes `ResourceQuota` on `limits.cpu`, `limits.memory`, `requests.cpu`, or `requests.memory` without a matching `LimitRange` default, `gcluster` warns that Pod creation may be rejected; supply explicit resources via a custom `pathways_jobset.tmpl` (`--gke-custom-templates-path`) or a namespace `LimitRange` with default limits when required.
> * If you maintain a custom `pathways_jobset.tmpl` extracted from an earlier `gcluster` release (`--gke-custom-templates-path`), re-extract and merge with `gcluster job gke-template-extract --output-dir=<new-dir>` so you pick up head/worker `--mount` and `gke-gcsfuse/volumes` gating and remove any leftover `limits` blocks on `pathways-rm` and `pathways-proxy` (unless you intentionally set limits, for example for a namespace `ResourceQuota`).

---

### 8.3 Node auto-provisioning (NAP) and compute consumption

GKE Node Auto-Provisioning (NAP) automatically provisions and manages node pools based on unschedulable pod requirements.

> [!NOTE]
> When running on a NAP-enabled cluster, standard job submissions without `--gke-nap-*` flags automatically trigger on-demand node pool creation if existing nodes lack sufficient capacity. The `--gke-nap-provisioning` and `--gke-nap-reservation` flags are only required when you want to target **Spot VMs** or specific **Compute Engine reservations**.
>
> Cluster Toolkit currently supports **On-Demand**, **Spot**, and **Reservation** models with Node Auto-Provisioning. Dynamic Workload Scheduler (DWS) Flex-Start and Queued Provisioning are supported via static cluster blueprints.

#### Capabilities, scheduling, and pre-flight verification

NAP integration provides the following capabilities:

* **Consumption targeting:** The `--gke-nap-provisioning` flag lets you target `spot`, `on-demand`, or `reservation` compute models.
* **Reservation integration:** The `--gke-nap-reservation RESERVATION_NAME` flag injects reservation affinity selectors, letting NAP spawn node pools directly in specific Compute Engine reservations.
* **Pre-flight limit verification:** When `--gke-nap-provisioning` is passed, Cluster Toolkit validates before submission that the requested accelerator resource type (or the `cpu` limit for CPU machine types) has a non-zero maximum in the cluster's NAP resource limits.

#### Example CLI commands

To target Spot VMs, enter the following command:

```shell
./gcluster job submit \
  --name my-nap-spot-job \
  --image <CONTAINER_IMAGE> \
  --command "python app.py" \
  --compute-type v6e-4 \
  --gke-nap-provisioning spot
```

To target a Compute Engine reservation, enter the following command:

```shell
./gcluster job submit \
  --name my-nap-reservation-job \
  --image <CONTAINER_IMAGE> \
  --command "python app.py" \
  --compute-type v6e-4 \
  --gke-nap-provisioning reservation \
  --gke-nap-reservation RESERVATION_NAME
```

---

### 8.4 Custom Kubernetes manifest templates

GCluster uses embedded Go templates to generate the Kubernetes manifests (JobSets, Kueue configurations, etc.) deployed to your GKE cluster. If you need to deeply customize the generated manifests beyond what the CLI flags provide (e.g., adding custom sidecars, specific annotations, or modifying the core structure), you can override these embedded templates with your own local copies.

#### 1. Extract the default templates

First, use the `gke-template-extract` command to extract the embedded default templates into a local directory so you have a starting point:

```bash
./gcluster job gke-template-extract --output-dir=/path/to/my-templates
```

*(Use `--overwrite` if the directory already contains files you want to replace).*

Extracted templates match the `gcluster` version that generated them. After upgrading `gcluster`, re-extract the defaults and re-apply your changes so you pick up template-level feature updates and bug fixes; `gcluster` warns or returns an error when it detects stale patterns.

#### 2. Modify the templates

Open the extracted `.tmpl` files in your preferred editor. Workload manifests are composed from the following templates (`yamltemplate`):

* `jobset.tmpl`: Standard (non-Pathways) `JobSet` wrapper used by `gcluster job submit`. Delegates shared labels, network settings, and `pod_template` to `base.tmpl`.
* `pathways_jobset.tmpl`: Pathways (`--pathways`) `JobSet` manifest. Defines `pathways-head` and `worker` pod specs inline while reusing `workload_labels`, `jobset_network`, `pod_auth_and_priority`, `pod_placement`, and `telemetry_sidecar` from `base.tmpl`.
* `base.tmpl`: Shared named `{{- define "<block>" -}}` blocks rendered at a target YAML column width via `{{(StructuralData (.RenderBlock "<block>" <indent>))}}`. To add custom sidecars, pod annotations, or volumes to standard workloads, edit `pod_template` in `base.tmpl`. If you add a default environment variable to a container, wrap it in `{{- if not ($.Env.Has "NAME") }}` ... `{{- end }}` (use the container's own list, such as `$.PathwaysWorkerEnv`, in `pathways_jobset.tmpl`) so a value the user passes for the same name replaces it instead of duplicating it.
* `job.tmpl`: Standalone `batch/v1` Indexed `Job` and headless `Service` template used by `gcluster job submit` for single-slice, non-Pathways workloads when JobSet is disabled (`GCLUSTER_DISABLE_JOBSET=1`) or unavailable (air-gapped/offline, or when continuing without installing JobSet).
* `filestore.tmpl` & `gcs_fuse_pv_pvc.tmpl`: Storage templates used when provisioning Filestore, generic NFS (`nfs://`), and Cloud Storage FUSE storage-profile `PersistentVolume` / `PersistentVolumeClaim` resources.
* `local_queue.tmpl` & `priority_classes.tmpl`: Kueue templates used when bootstrapping default `LocalQueue` and `PriorityClass` resources.

> [!NOTE]
> `gcluster job logs --main-only` lets `kubectl` choose which container to read: the one named by the pod-template annotation `kubectl.kubernetes.io/default-container`, otherwise the first entry in `containers` (kubectl 1.24 or later; older versions require the annotation when there are several containers). Set this annotation if your template lists a regular (non-native) sidecar before your workload container.

#### 3. Use your custom templates

When submitting your job, you can tell `gcluster` to use your custom templates instead of the embedded ones.

Pass the `--gke-custom-templates-path` flag to the `submit` command:

```bash
./gcluster job submit ... --gke-custom-templates-path=/path/to/my-templates
```

> [!TIP]
> If a template file (e.g., `jobset.tmpl` or `base.tmpl`) or a specific block in `base.tmpl` is omitted from your custom directory, `gcluster` automatically falls back to its embedded default—so you can place only `base.tmpl` (or only the single `define` block you want to override) in `--gke-custom-templates-path`. Two caveats: features and overrides in `base.tmpl` only take effect when the workload template being rendered calls `.RenderBlock` (a `jobset.tmpl` or `pathways_jobset.tmpl` extracted from an older release does not, and `gcluster` warns whenever a custom workload template omits `.RenderBlock`), and an override whose body is empty (only whitespace or comments) does not replace the embedded block. To suppress an optional `with`-guarded block (`pod_auth_and_priority` or `pod_placement`) in `base.tmpl`, define it with an empty string action (`{{- define "pod_auth_and_priority" -}}{{""}}{{- end -}}`); to drop any other block entirely, override `jobset.tmpl` or `pathways_jobset.tmpl` and remove its `.RenderBlock` call.

## 9. `gcluster job` Command Reference

### 9.1 Common Flags
*These flags are common to almost all `gcluster job` subcommands (except `config`). `project`, `cluster`, and `location` can be set as defaults via `config set` (to discover clusters and storage volumes in your project, see `gcluster cluster list|describe|info|volume` in [`cmd/README.md`](../cmd/README.md#gcluster-cluster)).*

| Flag | Type | Description |
| :--- | :--- | :--- |
| `-c, --cluster` | `string` | Name of the target GKE cluster or Kubernetes `kubeconfig` context. *(Required for GKE; optional in Kubernetes mode when `current-context` is set)* |
| `-l, --location` | `string` | Google Cloud location (Zone or Region) of the GKE cluster. *(Required for GKE; not used in Kubernetes mode)* |
| `-p, --project` | `string` | Google Cloud Project ID. *(Required for GKE; not used in Kubernetes mode)* |
| `--gke-namespace` | `string` | Target Kubernetes namespace for the operation. Supported across all job commands. If omitted, automatic detection is used. |
| `--skip-prereqs` | `flag` | Bypasses local workstation pre-flight environment checks (`kubectl`, `gcloud`, registry auth, etc.). |

### 9.2 Configuration Commands
*Use `gcluster job config` to manage persistent defaults for your job submissions, avoiding the need to pass common flags repeatedly.*

#### `gcluster job config set [key] [value]`
Modifies configuration defaults. If run without any arguments (`./gcluster job config set`), it automatically opens your default system text editor (`$EDITOR` or `nano`) to edit the configuration file interactively.

* **Supported Keys:**
  * `project`: Google Cloud Project ID
  * `cluster`: GKE Cluster Name or Kubernetes `kubeconfig` context
  * `location`: GKE Cluster Location (region or zone)

**Examples:**

```bash
# Interactive editor mode:
./gcluster job config set

# Set specific key/value pairs:
./gcluster job config set project my-awesome-project
./gcluster job config set cluster my-cluster
./gcluster job config set location us-central1-a
```

#### `gcluster job config unset <key>`
Clears a saved configuration default (`project`, `cluster`, `location`), or clears all saved defaults when `<key>` is `all` (useful before targeting a generic Kubernetes `KUBECONFIG` context without passing `GCLUSTER_ORCHESTRATOR=k8s`).

**Examples:**

```bash
./gcluster job config unset project
./gcluster job config unset all
```

#### `gcluster job config show`
Prints the current saved configuration defaults and configuration file path.

**Example:**

```bash
./gcluster job config show
```

### 9.3 `submit` Flags
The `gcluster job submit` command deploys a container image as a job (Kubernetes `JobSet`, or a standalone `batch/v1` Indexed `Job` + headless `Service` when `JobSet` is absent or disabled) on a GKE or Kubernetes cluster, with optional Kueue integration. It can use pre-built images or build images on-the-fly without a local Docker daemon (powered internally by the [Crane](https://github.com/google/go-containerregistry/blob/main/cmd/crane/README.md) container utility).

#### 9.3.1 General Flags
*These flags control core workload execution, identity, and basic build context options regardless of the underlying hardware paradigm.*

| Flag | Type | Description |
| :--- | :--- | :--- |
| `-n, --name` | `string` | Name of the job (`JobSet` or standalone `batch/v1` `Job`) to create. Used for Kubernetes resources. Maximum of 28 characters for standard workloads, or 22 characters when `--pathways` is enabled. *(Required)* |
| `-e, --command` | `string` | Command to execute inside the container (e.g., `'python app.py'`). *(Required except when `--pathways-headless` or `--pathways-deploy-sps` is set)* |
| `--compute-type` | `string` | The hardware target for the job. GPU/TPU shorthands (e.g., `h100-80gb-8`, `l4-1`, `v6e-8`), built-in shorthand machine types (e.g., `a3-highgpu-8g`), and predefined non-legacy GCE CPU machine types on NAP-enabled clusters (e.g., `n2-standard-32`; excluding `custom-*`, `*-custom-*`, `f1-micro`, and `g1-small`) resolve without an existing matching node pool. Other GCE machine types on static clusters or GKE accelerator labels (e.g., `nvidia-l4`) resolve against the cluster's existing node pools. *(Required in GKE mode except when `--pathways-run-sps-workload` is set; optional in Kubernetes (`k8s`) mode only when cluster inventory resolves unambiguously—a named TPU slice, a single worker hardware class/pool, or a single matching GPU pool—otherwise required)* The tool will automatically resolve the machine type, calculate `num-nodes`, and deduce the correct TPU topology if needed. |
| `-i, --image` | `string` | Full registry path of a pre-built container image to run. Either `--image`, **or** both `--base-image` and `--build-context`, is required and the two forms are mutually exclusive (except when `--pathways-headless` or `--pathways-deploy-sps` is set, where no image is needed, or when `--pathways-run-sps-workload` is used in terminal mode). |
| `-B, --base-image` | `string` | Name of the base container image to build upon (e.g., `python:3.9-slim`). Requires `--build-context`; mutually exclusive with `--image`. |
| `-b, --build-context` | `string` | Path to the local build context directory for on-the-fly image builds. Requires `--base-image`; mutually exclusive with `--image`. |
| `-f, --platform` | `string` | Target platform architecture for the image build (Default: `linux/amd64`). |
| `-o, --dry-run-out` | `string` | Local file path to save the generated Kubernetes manifest instead of applying it (must specify a file path, not a directory). |
| `--num-slices` | `int` | Number of independent groups/slices to use (Default: `1`). |
| `--num-nodes` | `int` | Number of nodes to use per group/slice (Default: `1`). Auto-calculated for TPUs based on topology. |
| `--cpu` | `string` | CPU request per pod for CPU-only jobs in Kubernetes quantity format (e.g., `8`, `4500m`). Renders `resources.requests` only (no full-node sizing) and omits `exclusive-topology` for node sharing. Validated against estimated node allocatable CPU. See [Fractional CPU and memory requests for CPU jobs](#fractional-cpu-and-memory-requests-for-cpu-jobs). |
| `--memory` | `string` | Memory request per pod for CPU-only jobs in Kubernetes quantity format (e.g., `64Gi`, `200G`). Renders `resources.requests` only (no full-node sizing) and omits `exclusive-topology` for node sharing. Validated against estimated node allocatable memory. See [Fractional CPU and memory requests for CPU jobs](#fractional-cpu-and-memory-requests-for-cpu-jobs). |
| `--node-constraint` | `string` | Maps to Kubernetes node labels to target specific hardware instance types. Supports pipe separator (`\|`) for multiple values. |
| `--restarts` | `int` | Maximum number of restarts allowed for the JobSet before marked as failed (`0` to `2147483647`; Default: `1`, `30` when `--pathways-deploy-sps` is set, or `0` when `--pathways-run-sps-workload` is set). Ignored with a warning when running as a standalone `batch/v1` `Job` without JobSet (uses `backoffLimit: 0`). |
| `--mount` | `stringArray` | Mount storage volumes, buckets, filestore/NFS shares, or PVCs using the `<src>;<dest>[;<mode>][;profile=<profile>][;options=<options>][;attributes=<k=v,...>]` format. Examples of `<src>`: `gs://my-bucket[/<sub-path>]`, `filestore://my-instance/share`, `nfs://10.0.0.1/export`, `my-pvc` or `my-pvc/sub-dir` (for Lustre/NFS PVCs), or `/host/path`. `profile=` (`training`, `checkpointing`, `serving`) is GCS-only and provisions a shared GCS FUSE storage-profile PV/PVC gateway instead of an inline CSI volume. |
| `--env` | `stringArray` | Custom environment variables to pass exclusively to the user's workload container in KEY=VALUE format (e.g. `--env KEY=VALUE`). Applies to both standard and Pathways workloads and can be specified multiple times. For standard workloads, `WORKERS_0_HOSTNAME` and `MASTER_ADDR` are preset to `<name>-main-job-0-0.<name>` (`JobSet`) or `<name>-0.<name>` (standalone `batch/v1` `Job`) unless overridden via `--env`. A variable that gcluster also sets in the workload container (for example `JAX_PLATFORMS` on Pathways, or a `--verbose` logging variable) is replaced by your value. |
| `--await-job-completion` | `bool` | If true, the CLI waits for the job to complete before exiting. |
| `--timeout` | `string` | Time to wait for job completion (e.g., `1h`, `10m`). Used with `--await-job-completion`. |
| `--verbose` | `bool` | Enable verbose logging for the workload. Sets `TPU_STDERR_LOG_LEVEL=0`, `TPU_MIN_LOG_LEVEL=0`, `TF_CPP_MIN_LOG_LEVEL=0` and `TPU_VMODULE=real_program_continuator=1` on standard TPU workloads, `NCCL_DEBUG=INFO` on GPU workloads, and `TPU_MIN_LOG_LEVEL=0` and `TF_CPP_MIN_LOG_LEVEL=0` on the Pathways `pathways-worker` container. Values set for the same variables with `--env` (standard jobs) or `--pathways-worker-env` (Pathways jobs) take precedence. |

*(Note: `--cluster`, `--location`, and `--project` are also supported as common flags, see 9.1)*

#### 9.3.2 TPU Related Flags
*Use these flags to orchestrate specialized TPU multi-slice topologies or leverage the Pathways distributed execution framework.*

| Flag | Type | Description |
| :--- | :--- | :--- |
| `--topology` | `string` | TPU slice topology (e.g., `2x2x1`, `2x4`, `2x4x4`, or `*_twisted` such as `4x4x8_twisted` for GKE TPU 7x dynamic slicing). Applies to TPU workloads only (rejected for GPU/CPU jobs). **Required for TPU 7x on GKE**, and **required on `tpu-slice` Kubernetes clusters** when dynamically provisioning a new slice (unless resolved from a chip-count shorthand such as `v6e-16` -> `4x4`). When targeting existing slices via `--node-constraint tpu.google.com/slice-name=<slice>`, the topology is auto-discovered from the targeted slice(s). For other TPU types on GKE and non-`tpu-slice` clusters, when omitted, `gcluster` resolves it from a slice shorthand or auto-discovers it from matching TPU node pools on the cluster. |
| `--pathways` | `flag` | If present, generates a manifest tailored for a Pathways distributed job paradigm. |
| `--pathways-gcs-location` | `string` | GCS bucket location to store Pathways artifacts. *(Required when `--pathways` is set, except with `--pathways-run-sps-workload` which inherits it from the SPS instance)* |
| `--pathways-proxy-server-image` | `string` | Container image for `pathways-proxy` (Default: `us-docker.pkg.dev/cloud-tpu-v2-images/pathways/proxy_server:latest`, or, with the public colocated Python sidecar, the `cloud-pathways/proxy_server` image of the sidecar's release; see [Colocated Python sidecar images](#colocated-python-sidecar-images)). With `--pathways-run-sps-workload` it defaults to the `proxy_server` image that matches the SPS instance's server image, and is required when that image is pinned by digest. |
| `--pathways-server-image` | `string` | Container image for `pathways-rm` and, unless `--pathways-worker-image` is set, `pathways-worker` (Default: `us-docker.pkg.dev/cloud-tpu-v2-images/pathways/server:latest`, or, with the public colocated Python sidecar, the `cloud-pathways/server` image of the sidecar's release; see [Colocated Python sidecar images](#colocated-python-sidecar-images)). |
| `--pathways-worker-image` | `string` | Container image for `pathways-worker` (Default: the server image). |
| `--pathways-headless` | `flag` | If present, the user workload container will not be deployed in the `pathways-head` job. |
| `--pathways-deploy-sps` | `flag` | If present, deploys a Shared Pathways Service (SPS) instance (`pathways-rm` on `pathways-head` without a proxy or workload container, plus the TPU worker pods). Mutually exclusive with `--pathways-headless`. |
| `--pathways-run-sps-workload` | `string` | Name or endpoint (`<name>-pathways-head-0-0.<name>:29001`) of an existing SPS instance to run `--command` against. Runs locally in the terminal via a port-forwarded `pathways-proxy` pod when no image is specified, or inside the cluster when `--image` (or `--base-image` + `--build-context`) is passed. In terminal mode the local process gets `JAX_PLATFORMS=proxy` unless `--env` sets it, and always gets a `JAX_BACKEND_TARGET` pointing at the port-forward, even if `--env` sets one. |
| `--pathways-elastic-slices` | `int` | Configures the number of elastic slices for resilient training scaling. |
| `--pathways-max-slice-restarts` | `int` | Maximum number of times (`N`) each worker pod in a slice can be replaced after it fails or its node is lost (Default: `0`, `4000` when `--pathways-elastic-slices > 0` or `--pathways-headless` is set, or `1000000` when `--pathways-deploy-sps` is set). Sets `backoffLimitPerIndex: N` and `backoffLimit: max(N, 4) * nodesPerSlice` (at least `4` per node, capped at `2147483647`) on the Pathways worker Job, whose pods use `restartPolicy: OnFailure`: Pathways restarts each worker after its client disconnects, and worker containers restart in place until their restarts, summed across the slice (sidecars included), reach `backoffLimit`. With `N = 0` a worker pod that fails or is preempted fails the worker Job (`MaxFailedIndexesExceeded`). |
| `--pathways-proxy-args` | `string` | Arbitrary additional command-line arguments passed to `pathways-proxy`. |
| `--pathways-server-args` | `string` | Arbitrary additional command-line arguments passed to `pathways-rm`. |
| `--pathways-worker-args` | `string` | Arbitrary additional command-line arguments passed to `pathways-worker`. |
| `--pathways-proxy-env` | `stringArray` | Custom environment variables injected specifically into the Pathways proxy container (KEY=VALUE). A variable that gcluster also sets in the container is replaced by your value. |
| `--pathways-server-env` | `stringArray` | Custom environment variables injected specifically into the Pathways server container (KEY=VALUE). A variable that gcluster also sets in the container is replaced by your value. |
| `--pathways-worker-env` | `stringArray` | Custom environment variables injected specifically into the Pathways worker containers (KEY=VALUE). A variable that gcluster also sets in the container is replaced by your value. |
| `--pathways-colocated-python-sidecar-image` | `string` | Image for an optional Python-based sidecar container running alongside workers. Also passes `--sidecar_name=external` to `pathways-proxy` so Pathways routes colocated Python work to the sidecar, unless `--pathways-proxy-args` already sets `--sidecar_name`. The sidecar, server and proxy images should come from the same Pathways release; see [Colocated Python sidecar images](#colocated-python-sidecar-images) for how `gcluster` picks the server and proxy images and how to choose a version. |
| `--pathways-sidecar-env` | `stringArray` | Custom environment variables injected into the `colocated-python-sidecar` container (KEY=VALUE; repeatable). Requires `--pathways-colocated-python-sidecar-image` and cannot be used with `--pathways-run-sps-workload`. A variable that gcluster also sets (`TCMALLOC_RELEASE_RATE=10`, `GRPC_SERVER_ADDRESS=0.0.0.0:50051`, `CLOUD_PATHWAYS_SIDECAR_SHM_DIRECTORY=/tmp/sidecar`, `PYTHONUNBUFFERED=1`) is replaced by your value while the other defaults stay. Warning: the default `pathways_jobset.tmpl` hardcodes the `/tmp/sidecar` shared-memory volume mount on both containers and `containerPort: 50051`, so changing `GRPC_SERVER_ADDRESS` or `CLOUD_PATHWAYS_SIDECAR_SHM_DIRECTORY` requires matching `--pathways-worker-args` and customizing `pathways_jobset.tmpl` via `--gke-custom-templates-path`. |
| `--pathways-head-np` | `string` | CPU node pool name for the `pathways-head` job (auto-detected from `cpu-np` or `pathways-np`, or inherited from the SPS instance when omitted). See [Head node resources and sizing](#head-node-resources-and-sizing). |

#### 9.3.3 GPU Related Flags
*Use these flags to tune specialized multi-GPU topologies and related node parameters.*

> [!NOTE]
> Currently, GPU workloads leverage the standard **General Flags** (such as passing GPU shorthands like `--compute-type h100-80gb-8` or `--compute-type l4-1`, mapped machine types like `--compute-type a3-highgpu-8g`, or an accelerator label matching an existing node pool like `--compute-type nvidia-l4`) and **GKE Only Flags** (such as placement policies). Specialized GPU flags (e.g., multi-node NVLink topologies or custom GPU drivers) will be documented here as they are added.

#### 9.3.4 GKE & Advanced Orchestration Flags
*These flags unlock advanced GKE capabilities, including Kueue queue priorities, workload identities, network placements, and robust lifecycle failure policies.*

| Flag | Type | Description |
| :--- | :--- | :--- |
| `-q, --queue` | `string` | Name of the Kueue `LocalQueue` to submit the job to (Auto-discovered by default). Ignored with a warning when Kueue is absent or disabled. |
| `--priority` | `string` | Priority class name assigned to the job queue (supports default classes like `low`, `medium`, `high`, or any custom PriorityClass defined in the cluster). If empty, the cluster's default priority class will be used. |
| `--grace-period` | `string` | Buffer period given to pods to save checkpoints before forced termination (Default: `30s`). On Pathways jobs it applies to the worker pods; `pathways-head`, where the workload runs, keeps the Kubernetes default of `30s` (see [section 6.4](#64-graceful-termination--signal-handling)). |
| `--gke-mtc-enabled` | `flag` | If present, enables Multi-Tier Checkpointing (MTC) for the workload. |
| `--gke-mtc-ramdisk-dir` | `string` | The ramdisk directory path for local checkpoints in MTC (required when `--gke-mtc-enabled` is set). |
| `--enable-ml-diagnostics` | `bool` | Enables ML Diagnostics for the workload. On GKE, uses the managed webhook (`managed-mldiagnostics-gke: "true"`, requiring `gke-cluster` setting `enable_ml_diagnostics: true`) by default, or injects the native `ai-telemetry-collector` sidecar on Kubernetes 1.29+ TPU pods when `--ml-diagnostics-image` or `GCLUSTER_TELEMETRY_IMAGE` is set. Also works with `enable_ml_diagnostics_daemon: true` for on-demand profiling and TPU continuous snapshots, with or without `--service-account` (see [section 1.2](#12-google-cloud-ml-diagnostics-prerequisites)). In Kubernetes (`k8s`) mode, injects the native `ai-telemetry-collector` sidecar on Kubernetes 1.29+ TPU pods directly, auto-discovering the cached collector image from TPU nodes when `--ml-diagnostics-image` and `GCLUSTER_TELEMETRY_IMAGE` are unset (adding pod label `tpu-workload-name: <name>`, port `tpu-metrics`, and `TPU_RUNTIME_METRICS_PORTS="8431,8432,8433,8434,8435,8436,8437,8438"` unless overridden via `--env` / `--pathways-worker-env`; for GKE `--pathways` jobs, injected only on TPU `worker` pods). |
| `--ml-diagnostics-image` | `string` | Container image for the ML Diagnostics collector native sidecar on Kubernetes 1.29+ TPU workloads (requires `--enable-ml-diagnostics`; overrides `GCLUSTER_TELEMETRY_IMAGE` and TPU node auto-discovery in `k8s` mode). `--ml-diagnostics-image=""` ignores `GCLUSTER_TELEMETRY_IMAGE`, so GKE jobs use the managed webhook. |
| `--ml-diagnostics-telemetry-port` | `int` | Prometheus metrics port exposed by the ML Diagnostics collector sidecar (Default: `8889`; requires `--enable-ml-diagnostics`, plus `--ml-diagnostics-image` or `GCLUSTER_TELEMETRY_IMAGE` on GKE, and is rejected in GKE managed webhook mode). TPU pods use the host network, so the port must not be one of the libtpu runtime metric (`8431`-`8438`) or SliceBuilder / `TPU_PROCESS_PORT` (`8471`, `8476`-`8479`) ports, the collector's health port (`13133`), or a port declared by another container in the pod; `gcluster` rejects those. |
| `--gke-ttl-after-finished` | `string` | Time duration to retain the `JobSet` or standalone `Job` resources after completion (Default: `1h`). |
| `--placement-policy` | `string` | Name of an existing GCE compact placement or workload policy; the job is pinned to nodes carrying it via `cloud.google.com/placement-policy-name`. Auto-resolved for A4X and multi-host TPU 7x when omitted. |
| `--restart-on-exit-codes` | `string` | Comma-separated allowlist of retriable container exit codes (`1..255`). Exit codes in this list allow the job to restart up to `--restarts`, while any other non-zero exit code from the workload container fails the job immediately (`action: FailJob` on `NotIn`, always scoped to the `workload-container` container(s); sidecar exit codes are never evaluated). |
| `--gke-scheduler` | `string` | Custom Kubernetes pod `schedulerName` (e.g., `gke.io/topology-aware-auto` on GKE). In Kubernetes (`k8s`) mode, `gke.io/*` schedulers are rejected locally; on dynamically provisioned `tpu-slice` `JobSet`s, `schedulerName` defaults to `slice-scheduler` unless overridden with this flag. |
| `--image-pull-secret` | `string` | Comma-separated secret names for pulling images from private registries. When omitted, matching `kubernetes.io/dockerconfigjson` secrets in the target namespace are attached; `--image-pull-secret=""` attaches none. See [Example 6](#61-run-with-advanced-scheduling-flags). |
| `--service-account` | `string` | Kubernetes service account name used to provide fine-grained IAM roles to the job pods via GKE Workload Identity (or standard Kubernetes pod identity). On GKE TPU and Pathways jobs, setting `--service-account` disables `hostNetwork` (which otherwise bypasses `gke-metadata-server` and falls back to the node pool's IAM service account, though GKE recommends `hostNetwork: true` for multislice DCN performance when Workload Identity is not needed); generic Kubernetes (`k8s`) mode preserves `hostNetwork: true` on TPU jobs. |
| `--cpu-affinity` | `string` | CPU affinity rules (e.g., `'numa'`). |
| `--gke-disable-parallel-containers` | `bool` | Disable parallel containers for TPU v7/v7x on GKE. (Default: `false`) |
| `--gke-nap-provisioning` | `string` | Compute provisioning model for GKE NAP. Allowed values: `on-demand`, `spot`, `reservation`. |
| `--gke-nap-reservation` | `string` | Name of the Google Cloud Reservation for GKE NAP (required if `--gke-nap-provisioning=reservation`). |
| `--gke-custom-templates-path` | `string` | Path to a local directory containing custom GKE manifest template overrides. |

### 9.4 `list` Flags
*Use these flags to filter the list of jobs.*

| Flag | Type | Description |
| :--- | :--- | :--- |
| `--status` | `string` | Filter jobs by status (`Pending`, `Running`, `Succeeded`, `Failed`, `Suspended`). For `JobSet` workloads, `job list` derives status from the `JobSet` object (`Suspended` while queued in Kueue, `Running` once admitted, `Succeeded`, or `Failed`); standalone `batch/v1` Indexed `Job` workloads can also report `Pending` before pods become active. For admission and pod details, use `gcluster job inspect --name <job-name> --show`, `kubectl get pods -l jobset.sigs.k8s.io/jobset-name=<job-name>`, or `kubectl get pods -l gcluster.google.com/workload=<job-name>`. |
| `--name-contains` | `string` | Filter jobs by name containing the specified string. |

### 9.5 `logs` Flags
*Use these flags when fetching logs.*

| Flag | Type | Description |
| :--- | :--- | :--- |
| `-f, --follow` | `flag` | Stream logs continuously (like `tail -f`). |
| `--main-only` | `bool` | Fetch logs only from the rank-0 pod (`main-job` or `pathways-head` for `JobSet`, or completion index `0` for a standalone `batch/v1` `Job`), using that pod's default container. |

> [!NOTE]
> **Smart Logging Defaults**: If a job has more than 5 pods, `gcluster` dynamically defaults to `--main-only=true` to prevent terminal spam from duplicate worker rank logs. For jobs with up to 10 pods, you can override this to stream logs from all pods by explicitly passing `--main-only=false`; for jobs with more than 10 pods, `gcluster` prints a Google Cloud Console link on GKE or a pinned `kubectl --context <context> logs ...` command in Kubernetes (`k8s`) mode.

### 9.6 `inspect` Flags
*Use these flags when inspecting cluster health or a specific workload. In Kubernetes (`k8s`) mode, `gcluster job inspect` runs `kubectl` diagnostics directly against the pinned `KUBECONFIG` context and skips GKE-only `gcloud`, blueprint metadata ConfigMap, and Cloud Console sections.*

| Flag | Type | Description |
| :--- | :--- | :--- |
| `-n, --name` | `string` | Specific workload name to inspect. |
| `-o, --output` | `string` | Custom path/filename to write logs to. |
| `-s, --show` | `flag` | Print output to terminal in addition to file. |
| `--filter` | `string` | Filter inspect output to a specific component (allowed values: `pathways-sps`; requires `--name`). Writes to `gcluster-inspect-<cluster>-<timestamp>-sps.log` by default. |

## 10. Troubleshooting

### 10.1 Cluster connectivity and kubeconfig reuse

Every `gcluster job` command first makes `kubectl` target your cluster. A GKE control plane can be reached through two kinds of endpoints, and which one works depends on *where you run `gcluster` from*:

| Endpoint | Typical failure when it is the wrong one for your network |
| :--- | :--- |
| **IP endpoint** (`https://<public-or-private-ip>`) — subject to [Master Authorized Networks](https://cloud.google.com/kubernetes-engine/docs/how-to/authorized-networks) | `dial tcp <ip>:443: i/o timeout` (your client IP is not allow-listed, or has no route to the control plane), or `502 Bad Gateway` / `504 Gateway Timeout` when a corporate forward proxy answers on the control plane's behalf |
| **DNS endpoint** (`https://gke-<id>.<region>.gke.goog`) — IAM-gated, bypasses authorized networks | `431 Request Header Fields Too Large` (some corporate proxies inflate request headers) |

`gcluster` handles this as follows:

1. **Reuse first.** If your `kubeconfig` already contains a context for the cluster (`gke_<project>_<location>_<cluster>`) that *verifiably* belongs to it — its server is one of the cluster's endpoints, its pinned CA matches the cluster CA (IP endpoint only), it keeps TLS verification on and doesn't point at a CA file (no `insecure-skip-tls-verify` or `certificate-authority`), and it authenticates through `gke-gcloud-auth-plugin` — `gcluster` runs a short (5s) connectivity probe against that context and, on success, **uses it as-is** without calling `gcloud container clusters get-credentials`. Your namespace and endpoint choice are preserved. You will see:

   ```text
   Reusing existing kubeconfig context 'gke_my-project_us-central1_my-cluster' (DNS endpoint).
   ```

2. **Otherwise fetch credentials and verify.** If there is no reusable context (or the probe shows the existing endpoint is unreachable from your machine), `gcluster` runs `get-credentials`, probes again, and if the probe fails with a *connectivity* error it automatically retries with the other endpoint when the cluster offers one:

   ```text
   WARNING: Cluster 'my-cluster' is unreachable via its IP endpoint (dial tcp 35.1.2.3:443: i/o timeout). Retrying with the DNS endpoint...
   WARNING: Connected to cluster 'my-cluster' via its DNS endpoint after the IP endpoint was unreachable. kubeconfig context 'gke_my-project_us-central1_my-cluster' now points at the DNS endpoint.
   ```

   Authentication errors (`Unauthorized`, `gke-gcloud-auth-plugin` failures) are **not** retried against another endpoint because a different endpoint cannot fix credentials; `gcluster` fails immediately and tells you to run `gcloud auth application-default login`.

After this step, every `kubectl` call and Kubernetes API request that `gcluster` makes passes the chosen context explicitly (`kubectl --context <context> ...`). Switching `current-context` in another terminal, or another tool running `get-credentials` while `gcluster` is running, does not redirect the job to a different cluster. When an existing context is reused (or when running in Kubernetes `k8s` mode, which resolves your `kubeconfig` context directly without calling `gcloud`), `gcluster` does not change `current-context` or rewrite your `kubeconfig` entries (aside from standard `client-go` OIDC token refresh when an `oidc` `auth-provider` refreshes an expired token); `current-context` only changes on GKE when credentials have to be fetched via `gcloud container clusters get-credentials`.

> [!TIP]
> **Forcing a credential refresh.** Set `GCLUSTER_REFRESH_CREDENTIALS=1` to skip step 1 and always re-run `get-credentials` (step 2 still applies). Use this if you suspect the reused context is wrong in a way the checks above cannot detect — for example, after deliberately editing the entry by hand, or when sharing a `kubeconfig` between tools that expect a specific endpoint:
>
> ```bash
> GCLUSTER_REFRESH_CREDENTIALS=1 ./gcluster job submit ...
> ```

If **both** endpoints are unreachable, the error lists what was attempted for each. Typical fixes are adding your egress IP to the cluster's authorized networks, enabling external traffic on the DNS endpoint (`gcloud container clusters update <CLUSTER> --location=<LOCATION> --enable-dns-access`), or running `gcluster` from a network that can reach the control plane.

### 10.2 ImagePullBackOff

If `gcluster job list` keeps reporting your job as `Running` but its pods (`kubectl get pods -l jobset.sigs.k8s.io/jobset-name=<job-name>`) show `ImagePullBackOff` or `ErrImagePull`, the GKE node pool service account may lack permission to read from the Artifact Registry repository.

A project administrator can grant the necessary access manually by running:

```bash
gcloud artifacts repositories add-iam-policy-binding <REPOSITORY_NAME> \
    --location <REGION/ZONE> \
    --project <PROJECT_ID> \
    --member "serviceAccount:<GKE_NODE_SERVICE_ACCOUNT>" \
    --role "roles/artifactregistry.reader"
```

> [!TIP]
> You can find the service account used by your node pool in the GKE console or by running `kubectl get nodes -o jsonpath='{.items[*].spec.providerID}'`.

## 11. Cleanup

To avoid incurring unnecessary costs, destroy the deployed GKE cluster and its resources:

```bash
./gcluster destroy <CLUSTER_NAME>
```

*You will be prompted to confirm the destruction (type `a` and press Enter).*
