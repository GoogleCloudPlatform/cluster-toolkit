# Google Cloud ML Diagnostics

Cluster Toolkit integrates with [Google Cloud ML Diagnostics](https://docs.cloud.google.com/tpu/docs/ml-diagnostics/overview) to collect workload metrics, logs, on-demand XProf profiles, and (on TPUs) continuous profiling snapshots across Google Kubernetes Engine (GKE), Slurm, and standalone VM deployments.

For official product documentation, see:

- [Google Cloud ML Diagnostics overview](https://docs.cloud.google.com/tpu/docs/ml-diagnostics/overview)
- [ML Diagnostics with Cluster Toolkit](https://docs.cloud.google.com/tpu/docs/ml-diagnostics/cluster-toolkit)
- [ML Diagnostics Python SDK](https://docs.cloud.google.com/tpu/docs/ml-diagnostics/sdk)
- [ML Diagnostics Workload Monitoring](https://docs.cloud.google.com/tpu/docs/ml-diagnostics/workload-monitoring)

For related Cluster Toolkit references, see:

- [Gcluster Job Submission Guide: ML Diagnostics prerequisites](gcluster_job_guide.md#12-google-cloud-ml-diagnostics-prerequisites)
- [`startup-script` module: ML Diagnostics daemon installation](../modules/scripts/startup-script/README.md#ml-diagnostics-daemon-installation)
- [`gke-cluster` module: Google Cloud ML Diagnostics](../modules/scheduler/gke-cluster/README.md#google-cloud-ml-diagnostics)

## Prerequisites

### Preview access and regional availability

Google Cloud ML Diagnostics is generally available (GA) for JAX workloads on GKE (TorchTPU, vLLM, and Tunix on GKE are in Preview, with no allowlist request needed for SDK metrics, programmatic profiling, or on-demand profiling). Slurm, standalone Compute Engine VMs, and daemon-based continuous profiling and automatic capture are in Preview; contact your Google Cloud account team for Preview access.

Enable `enable_ml_diagnostics_daemon` only in supported regions: `asia-south1`, `europe-west1`, `us-central1`, `us-east1`, `us-east4`, `us-east5`, and `us-west1`. Check the [Google Cloud ML Diagnostics overview](https://docs.cloud.google.com/tpu/docs/ml-diagnostics/overview) for updates.

> **Note:** [Automatic profile capture](https://docs.cloud.google.com/tpu/docs/ml-diagnostics/workload-monitoring) is in Preview and requires your project to be allowlisted. In `us-central1`, workload monitoring also currently requires project allowlisting, while daemon registration, on-demand profiling, and continuous profiling work without it. Contact your Google Cloud account team to request access.

### Required Google Cloud APIs

Enable the ML Diagnostics, Logging, Monitoring, and Resource Manager APIs in your project alongside your blueprint's standard compute, storage, IAM, and GKE APIs (for example `compute.googleapis.com`, `storage.googleapis.com`, `iam.googleapis.com`, and `container.googleapis.com` for GKE):

```bash
gcloud services enable \
  hypercomputecluster.googleapis.com \
  logging.googleapis.com \
  monitoring.googleapis.com \
  cloudresourcemanager.googleapis.com \
  --project=<PROJECT_ID>
```

Cluster Toolkit automatically runs the non-blocking `test_ml_diagnostics_apis` validator when ML Diagnostics or the daemon is enabled and warns if any required API is disabled. See [Blueprint Validation](blueprint-validation.md) for validator details.

### Enable Observability Analytics (one-time project setup)

Before running diagnostics workloads, enable Observability Analytics on the project's `_Default` Cloud Logging bucket. This is a one-time, project-wide change and requires the `logging.buckets.update` permission (included in roles such as `roles/logging.configWriter`):

```bash
gcloud logging buckets update _Default \
  --location=global \
  --enable-analytics \
  --project=<PROJECT_ID>
```

### Outbound HTTPS egress (private clusters and VPC Service Controls)

In private networks or VPC Service Controls perimeters, compute nodes and VMs need outbound HTTPS access to the following endpoints:

| Endpoint | Environments | Purpose |
| :--- | :--- | :--- |
| `<region>-agentcommunication.googleapis.com` | GKE, Slurm, standalone VMs | Runtime daemon registration and control-plane communication |
| `us-central1-docker.pkg.dev` | GKE | Pulling the `mldiagnostics-daemon` container image (or mirror the image to your own Artifact Registry and set `ml_diagnostics_daemon_image`) |
| `us-central1-apt.pkg.dev`, `packages.cloud.google.com` | Slurm, standalone VMs | Installing the daemon APT package during VM startup |

## Enabling the ML Diagnostics daemon

The default value of `enable_ml_diagnostics_daemon` under `vars:` depends on the blueprint and region. Run `./gcluster explain <blueprint.yaml>` (or inspect `vars:` in the blueprint) to view all customizable variables before deploying:

- **GKE TPU blueprints with region-gated defaults (`true` in supported regions, `false` elsewhere):** `examples/gke-tpu-7x/` (`gke-tpu-7x.yaml`, `gke-tpu-7x-advanced.yaml`), `examples/gke-tpu-v6e/` (`gke-tpu-v6e.yaml`, `gke-tpu-v6e-advanced.yaml`), `examples/gke-tpu-v5p/gke-tpu-v5p.yaml`, and `examples/gke-tpu-v5e/gke-tpu-v5e.yaml`. When `vars.region` is one of the 7 supported regions (`asia-south1`, `europe-west1`, `us-central1`, `us-east1`, `us-east4`, `us-east5`, `us-west1`), `enable_ml_diagnostics_daemon` defaults to `true`; in other regions it defaults to `false` and the offline `test_ml_diagnostics_region` validator prints a non-blocking informational notice. If you are re-deploying an existing cluster in a supported region (`gcluster create -w` and `gcluster deploy`) that previously omitted this setting, explicitly set `enable_ml_diagnostics_daemon: false` in `vars:` first unless you are ready to enable the daemon, its required APIs, conditional project IAM bindings, and the `diagon` namespace.
- **Opt-in blueprints (default `false`):** `examples/gke-tpu-v4/gke-tpu-v4.yaml` (TPU v4 runs in `us-central2`, which is not yet supported; leave disabled for now), `examples/machine-learning/tpu7x-standard-4t/tpu7x-slurm-blueprint.yaml`, `examples/machine-learning/a3-ultragpu-8g/a3ultra-vm.yaml`, and `examples/machine-learning/a4-highgpu-8g/a4high-vm.yaml`.

To override the blueprint default (to opt in on an opt-in blueprint or unsupported region, or to opt out in a supported region), set `enable_ml_diagnostics_daemon` under `vars:` in your deployment YAML file (`-d <deployment.yaml>`):

```yaml
vars:
  enable_ml_diagnostics_daemon: true # or false to opt out
```

Explicitly enabling `enable_ml_diagnostics_daemon: true` in an unsupported region emits a non-blocking warning via `test_ml_diagnostics_region`.

### GKE (`modules/scheduler/gke-cluster`)

On GKE clusters, the `gke-cluster` module pairs GKE-managed ML Diagnostics with the `diagon-daemon` DaemonSet:

- **Required cluster settings and GKE versions:** `enable_ml_diagnostics_daemon: true` requires `enable_ml_diagnostics: true` (which in turn requires `configure_workload_identity_sa: true`). ML Diagnostics requires GKE `1.35.0-gke.3065000` or higher (supporting continuous TPU profiling and on-demand profiling). Workload Monitoring and Auto-Capture require GKE `1.36.4-gke.1247000` or higher; on clusters targeting `1.35.`, enabling the daemon emits a non-blocking version warning while continuous and on-demand profiling remain functional. New clusters using the 6 region-gated GKE TPU blueprints default `version_prefix` to `"1.36."` (while `gke-tpu-v4.yaml` stays on `"1.35."`); existing GKE `1.35` clusters stay on their current minor version until upgraded.
- **Dedicated `diagon` namespace:** Enabling the daemon deploys the `diagon-daemon` DaemonSet into its own `diagon` namespace and schedules pods on x86 (`amd64`) Linux TPU and GPU nodes. Because Terraform creates and deletes the `diagon` namespace alongside the daemon, never set the cluster `namespace` (`user_namespace`) to `diagon` and do not deploy other workloads into it. If a manually created `diagon` namespace already exists on the cluster, confirm it is empty and delete it before deploying (`kubectl delete namespace diagon`).
- **Rollout behavior:** Terraform applies the DaemonSet manifest without waiting for daemon pods to become ready (`wait_for_rollout = false`).
- **Image pinning and private mirroring:** `ml_diagnostics_daemon_image` defaults to `us-central1-docker.pkg.dev/hypercomputediagon-release/daemon-docker/mldiagnostics-daemon:latest`. To pin a specific version or pull from a private Artifact Registry mirror, set `ml_diagnostics_daemon_image` on the `gke-cluster` module to a full image reference with a `:tag` or `@sha256:` digest. Avoid pinning `1.0.1`, which exceeds the container's `256Mi` memory limit during continuous profiling:

  ```yaml
  ml_diagnostics_daemon_image: "us-central1-docker.pkg.dev/<PROJECT_ID>/<REPO>/mldiagnostics-daemon@sha256:<64-hex-digest>"
  ```

- **Verification:** Confirm one `Running` pod per x86 TPU or GPU node and verify that every daemon pod logged `Received successful DaemonRegistrationResponse from backend` (the `kubectl logs` command below prints one registration line per pod):

  ```bash
  kubectl get pods -n diagon -l name=diagon-daemon -o wide
  kubectl logs -n diagon -l name=diagon-daemon -c diagon-daemon --prefix --tail=-1 \
    | grep "Received successful DaemonRegistrationResponse from backend"
  ```

For blueprint-specific examples, see the [GKE TPU 7x README](../examples/gke-tpu-7x/README.md#google-cloud-ml-diagnostics-daemon), [GKE TPU v6e README](../examples/gke-tpu-v6e/README.md#google-cloud-ml-diagnostics-daemon), [GKE TPU v5p README](../examples/gke-tpu-v5p/README.md#google-cloud-ml-diagnostics-daemon), [GKE TPU v5e README](../examples/gke-tpu-v5e/README.md#google-cloud-ml-diagnostics-daemon), and [GKE TPU v4 README](../examples/gke-tpu-v4/README.md#optional-google-cloud-ml-diagnostics-daemon).

### Slurm and standalone VMs (`modules/scripts/startup-script`)

On Slurm compute nodes and standalone GPU VMs, `modules/scripts/startup-script` installs and starts `diagon-daemon.service` at boot when `enable_ml_diagnostics_daemon: true`:

- **OS and fail-open boot behavior:** Supported on Ubuntu `x86_64` VMs (tested on Ubuntu 22.04 and 24.04). Unsupported OS images log a warning and skip installation safely. The installer runs after custom `runners` and fails open: if installation encounters an error, it cleans up partial APT files, logs a warning, and lets the VM finish booting normally. Do not enable this setting if OS Config is already managing ML Diagnostics on the same VMs.
- **Version pinning:** Leave `ml_diagnostics_daemon_version` blank to install the latest available release on fresh VMs and keep the installed version across reboots. Set `ml_diagnostics_daemon_version` on the `startup-script` module to install and lock (`apt-mark hold`) an exact Debian package version. See [ML Diagnostics Daemon Installation](../modules/scripts/startup-script/README.md#ml-diagnostics-daemon-installation).
- **Dedicated node and VM service accounts:**
  - In `examples/machine-learning/tpu7x-standard-4t/tpu7x-slurm-blueprint.yaml`, TPU compute nodes always run as `<deployment_name>-tpu` (`tpu_sa`), even when `enable_ml_diagnostics_daemon` is `false`. Keep `deployment_name` between 2 and 26 characters matching `[a-z][-a-z0-9]*` so the service account ID stays within Google Cloud's 6-to-30-character limit.
  - In `examples/machine-learning/a3-ultragpu-8g/a3ultra-vm.yaml` and `examples/machine-learning/a4-highgpu-8g/a4high-vm.yaml`, VMs always run as `<deployment_name>-vm` (`vm_sa`). Keep `deployment_name` between 3 and 27 characters matching `[a-z][-a-z0-9]*`.
  - Add any extra IAM roles your workloads require directly to `tpu_sa` or `vm_sa`, since nodes do not use the default Compute Engine service account.
- **Slurm workload scope:** Host-based Slurm jobs (such as Python virtual environments) are supported. Containerized workload profiling is not yet configured by the Slurm TPU blueprint.
- **Toggling on existing deployments:**
  - **Slurm:** Re-deploy the `cluster` group (`--only cluster`) after changing `enable_ml_diagnostics_daemon`. Idle dynamic nodes (`tpu-dyn`) pick up the updated startup script automatically on their next scale-up. Existing static nodes (`tpu`) and already-running `tpu-dyn` nodes do not re-run setup on a simple VM reboot; replace idle nodes (all nodes of a multi-node slice together) from the login or controller node with `sudo $(which scontrol) update nodename=<nodelist> state=power_down_asap reason="ml-diagnostics"`. See [TPU 7x Slurm README](../examples/machine-learning/tpu7x-standard-4t/README.md#google-cloud-ml-diagnostics-optional).
  - **Standalone VMs:** Updating `enable_ml_diagnostics_daemon` in place modifies startup-script metadata without rebooting VMs. To apply `false` to `true` on running VMs, reboot them or run `sudo google_metadata_script_runner startup`. Switching back to `false` removes the ML Diagnostics IAM bindings from `vm_sa` and skips installation on future boots, but does not stop or uninstall `diagon-daemon.service` on already-running VMs. See [A3 Ultra README](../examples/machine-learning/a3-ultragpu-8g/README.md#google-cloud-ml-diagnostics-optional) and [A4 High README](../examples/machine-learning/a4-highgpu-8g/README.md#google-cloud-ml-diagnostics-optional).
- **Non-root GPU profiling:** Standard on-demand XProf traces work for non-root users under default NVIDIA driver settings. Workloads that collect hardware performance counters or PC samples require root (`CAP_SYS_ADMIN`) or configuring `NVreg_RestrictProfilingToAdminUsers=0` (which requires a VM reboot).
- **Verification:** On a compute node or VM, confirm `diagon-daemon.service` is `active` and check the journal logs for `Received successful DaemonRegistrationResponse from backend`:

  ```bash
  sudo systemctl is-active diagon-daemon.service
  sudo journalctl -b -u diagon-daemon.service
  sudo journalctl -t install_ml_diagnostics_agent
  ```

## IAM and profile storage

### Default regional buckets

When `enable_ml_diagnostics_daemon: true`, the blueprint grants the node or VM service account (`node_pool_service_account` on GKE, `tpu_sa` on Slurm, `vm_sa` on standalone VMs):

- `roles/storage.objectUser`
- `roles/storage.bucketViewer`

Both bindings use a project-level IAM condition scoped to the default regional ML Diagnostics bucket prefix:

```text
resource.name.startsWith("projects/_/buckets/diagon-<project_number>-<region>-")
```

ML Diagnostics creates this regional bucket automatically on the first run.

### ML Diagnostics API permissions and custom roles

- **Slurm and standalone VMs:** `tpu_sa` and `vm_sa` receive `roles/hypercomputecluster.editor` (alongside `roles/logging.logWriter` and `roles/monitoring.metricWriter`) when `enable_ml_diagnostics_daemon: true`.
- **GKE:** On ML Diagnostics-enabled GKE blueprints, SDK workloads run under Workload Identity (`workload-identity-k8s-sa`, mapped to `workload_service_account`, which holds `roles/hypercomputecluster.editor`). If a GKE workload using the Python SDK requires `hostNetwork: true` (for example, for multi-slice TPU performance), grant `roles/hypercomputecluster.editor` to `node_pool_service_account`.
- **Least-privilege custom role alternative:** If you prefer not to grant `roles/hypercomputecluster.editor`, create a custom IAM role using the permissions listed in [ML Diagnostics overview: IAM permissions](https://docs.cloud.google.com/tpu/docs/ml-diagnostics/overview#iam-permissions), and pair it with Cloud Logging and Cloud Monitoring write permissions (`roles/logging.logWriter`, `roles/monitoring.metricWriter`) plus the regional or custom bucket storage bindings above.

### Custom profile bucket (`gcs_path`)

To store profiles in your own Cloud Storage bucket instead of the default regional bucket, pass `gcs_path="gs://<BUCKET>/<PREFIX>"` in the Python SDK (or configure it through the ML Diagnostics CLI). Because the blueprint's conditional IAM bindings only match `diagon-<project_number>-<region>-*`, grant `roles/storage.objectUser` and `roles/storage.bucketViewer` on your custom bucket separately to the node or VM service account (and to `workload_service_account` on GKE).

## Job-side setup

### GKE workloads

1. Pass `--enable-ml-diagnostics` to `gcluster job submit`.
   - For TPU or Pathways jobs using the Python SDK, also pass `--service-account workload-identity-k8s-sa` so `gcluster` disables `hostNetwork` and binds Workload Identity. GPU jobs keep `hostNetwork: true` and authenticate using the node pool service account. Keep `JobSet` installed, because GKE does not auto-configure standalone `batch/v1` `Job` workloads for the SDK.
   - Plain jobs without the Python SDK work without `--service-account` on GKE `1.36.4-gke.1247000` or later.
2. Start an XProf profiler server on port `9999` inside your training workload using one of:
   - `jax.profiler.start_server(9999)`
   - `managed_mldiagnostics=True` in MaxText
   - `machinelearning_run(..., on_demand_xprof=True)` in the ML Diagnostics Python SDK

Both Workload Identity pods and `hostNetwork: true` pods support on-demand profile capture and TPU continuous snapshots over port `9999`. See [Gcluster Job Submission Guide: ML Diagnostics prerequisites](gcluster_job_guide.md#12-google-cloud-ml-diagnostics-prerequisites) for full CLI flags, including custom collector images (`--ml-diagnostics-image` / `GCLUSTER_TELEMETRY_IMAGE`).

### Slurm and standalone VM workloads

1. Install the `google-cloud-mldiagnostics` Python package in your training environment.
2. Call `machinelearning_run(..., on_demand_xprof=True)` (optionally with `gcs_path="gs://<BUCKET>/<PREFIX>"`) in your training script so ML Diagnostics tracks the run and exposes port `9999` for profiling, or start the profiler server directly via `jax.profiler.start_server(9999)` or MaxText `managed_mldiagnostics=True`.

For full SDK examples, see the [ML Diagnostics Python SDK guide](https://docs.cloud.google.com/tpu/docs/ml-diagnostics/sdk).

### Feature support by environment

| Feature | GKE | Slurm | Standalone VMs |
| :--- | :--- | :--- | :--- |
| Run tracking and SDK metrics | GA for JAX; Preview for TorchTPU, vLLM, Tunix; daemon not required | Preview; daemon not required | Preview; daemon not required |
| On-demand profiling (port `9999`) | GA for JAX (Preview for TorchTPU, vLLM, Tunix) via GKE operator without daemon; daemon-assisted in Preview | Preview; requires daemon | Preview; requires daemon |
| Continuous profiling (TPUs) | Preview; requires daemon | Preview; requires daemon | Preview (TPU VMs); requires daemon |
| Workload Monitoring and Auto-Capture | Workload Monitoring (GA) and Auto-Capture (Preview; requires the daemon and allowlisting); GKE `1.36.4-gke.1247000+` (in `us-central1`, Workload Monitoring also requires allowlisting) | Not supported (GKE-only) | Not supported (GKE-only) |

## Daemon resource overhead

- **GKE `diagon-daemon` container sizing:** `10m` CPU request (no CPU limit), `32 MiB` memory request (`32Mi`), and `256 MiB` memory limit (`256Mi`).
- **Continuous profiling CPU usage:** Bursts to roughly `0.3` CPU cores while continuous profiling is active.
- **TPU host memory:** TPU continuous profiling allocates a `2 GB` in-memory `libtpu` trace ring buffer on each TPU host.
- **Version `1.0.1` warning:** Do not pin daemon version `1.0.1`; it exceeds the `256 MiB` memory limit and OOMs during continuous profiling.
