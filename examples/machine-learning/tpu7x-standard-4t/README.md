# TPU 7x Blueprints

## TPU 7x (`tpu7x-standard-4t`) Slurm Cluster Deployment

This directory provides a Cluster Toolkit blueprint ([`tpu7x-slurm-blueprint.yaml`](tpu7x-slurm-blueprint.yaml)) and deployment configuration ([`tpu7x-slurm-deployment.yaml`](tpu7x-slurm-deployment.yaml)) for provisioning a Slurm cluster with TPU 7x (`tpu7x-standard-4t`) compute nodes. It sets up a **static** TPU partition (`tpu`), an on-demand **dynamic** TPU partition (`tpu-dyn`), and a Google Cloud Managed Lustre instance mounted at `/home`.

Selective deployment and teardown for multi-group blueprints (`cluster-env` and `cluster` groups) are documented centrally. See [examples/machine-learning/README.md](../README.md) for full details.

### Build the Cluster Toolkit `gcluster` binary

Follow the instructions [here](https://cloud.google.com/cluster-toolkit/docs/setup/configure-environment) to set up your Cluster Toolkit environment, enable the required GCP APIs, and build `./gcluster` from the root of the [`cluster-toolkit`](https://github.com/GoogleCloudPlatform/cluster-toolkit) repository:

```bash
gcloud services enable \
  cloudresourcemanager.googleapis.com \
  compute.googleapis.com \
  iam.googleapis.com \
  lustre.googleapis.com \
  servicenetworking.googleapis.com \
  storage.googleapis.com \
  --project=<PROJECT_ID>

test -x ./gcluster || make
```

### Managed Lustre Capacity

This blueprint provisions a Google Cloud Managed Lustre instance mounted at `/home` across the cluster. By default, it is configured with `36000` GiB (`36` TiB) capacity and `500` MBps/TiB throughput.

- Managed Lustre is supported in specific regions and zones. See [Managed Lustre supported locations](https://cloud.google.com/managed-lustre/docs/locations).
- Storage capacity (`lustre_size_gib`) and throughput (`per_unit_storage_throughput`) are correlated. See [Managed Lustre performance tiers](https://cloud.google.com/managed-lustre/docs/create-instance#performance-tiers) if you want to adjust the size in [`tpu7x-slurm-blueprint.yaml`](tpu7x-slurm-blueprint.yaml).

### Configure the deployment file

Edit [`tpu7x-slurm-deployment.yaml`](tpu7x-slurm-deployment.yaml) with your Terraform state bucket name, project, region, zone, reservation, and TPU topology settings:

```yaml
---
terraform_backend_defaults:
  type: gcs
  configuration:
    bucket: <TF_STATE_BUCKET_NAME>

vars:
  deployment_name: tpu7x-slurm
  project_id: <PROJECT_ID>
  region: <REGION>
  zone: <ZONE>
  tpu_static_nodes: 8
  tpu_dynamic_max_nodes: 4
  tpu_accelerator_topology: 2x4x4
  tpu_reservation_name: <RESERVATION_NAME>
```

> **Note:**
>
> - If the GCS bucket specified in `terraform_backend_defaults.configuration.bucket` does not exist yet, `./gcluster deploy` (or `./gcluster create`) will create it automatically in your `project_id` and `region` (prompting for confirmation unless `--auto-approve` is passed).
> - Each `tpu7x-standard-4t` VM has 4 TPU chips (8 cores). For the static partition (`tpu`), `tpu_accelerator_topology` sets the 3D chip topology per slice (for example, `2x2x1` = 1 VM, `2x2x2` = 2 VMs, `2x2x4` = 4 VMs, `2x4x4` = 8 VMs, `4x4x4` = 16 VMs), and `tpu_static_nodes` must be a multiple of the number of VMs per slice (for example, `tpu_static_nodes: 8` with `2x2x4` provisions **two** 4-VM `2x2x4` slices, whereas with `2x4x4` it provisions **one** 8-VM `2x4x4` slice).

#### Dedicated TPU service account

TPU compute nodes always use a dedicated service account (`<deployment_name>-tpu`, created by the `tpu_sa` module) instead of the default Compute Engine service account, even when `enable_ml_diagnostics_daemon` is `false`. The Slurm controller remains on the default Compute Engine service account.

- **Naming requirement:** Keep `deployment_name` between 2 and 26 characters matching `[a-z][-a-z0-9]*` so `<deployment_name>-tpu` stays within Google Cloud's 6-to-30-character service account ID limit.
- **Permissions:** Read access to the Slurm bucket and startup-script staging bucket is configured automatically for `tpu_sa`. If your workloads rely on extra default Compute Engine service account permissions, add those roles to `tpu_sa` in [`tpu7x-slurm-blueprint.yaml`](tpu7x-slurm-blueprint.yaml).
- **Existing deployments:** For clusters deployed before `tpu_sa` was introduced, `./gcluster deploy` updates the TPU instance templates; replaced static nodes and newly scaled-up dynamic nodes adopt `<deployment_name>-tpu`.
- **Locked-down projects without default Editor:** In projects where the default Compute Engine service account (`<project_number>-compute@developer.gserviceaccount.com`) does not have `roles/editor`, ensure it still has Compute VM/MIG management permissions (such as `roles/compute.instanceAdmin.v1`). **After** `./gcluster deploy` creates `tpu_sa`, grant it Service Account User (`roles/iam.serviceAccountUser`) on `tpu_sa` so the Slurm controller can launch and scale TPU compute nodes:

  ```bash
  gcloud iam service-accounts add-iam-policy-binding \
    "<DEPLOYMENT_NAME>-tpu@<PROJECT_ID>.iam.gserviceaccount.com" \
    --member="serviceAccount:<PROJECT_NUMBER>-compute@developer.gserviceaccount.com" \
    --role="roles/iam.serviceAccountUser" \
    --project="<PROJECT_ID>"
  ```

  Then check node states from the Slurm login or controller node with `sinfo -N -p tpu`. If any static nodes stalled in `down` or `down~` before the binding was in place, recover them with:

  ```bash
  sudo $(which scontrol) update nodename=<nodelist> state=RESUME
  ```

### Additional ways to provision

Cluster Toolkit also supports DWS Flex-Start and Spot VMs in addition to reservations:

- [For more information on DWS Flex-Start in Slurm](https://github.com/GoogleCloudPlatform/cluster-toolkit/blob/main/docs/slurm-dws-flex.md)
- [For more information on Spot VMs](https://cloud.google.com/compute/docs/instances/spot)

To use one of these alternative models, modify the `vars` section in `tpu7x-slurm-deployment.yaml` and replace `tpu_reservation_name` with one of the following:

- `tpu_enable_spot_vm: true` (for Spot VMs)
- `tpu_dws_flex_enabled: true` (for DWS Flex-Start)

### Deploy the Slurm Cluster

```bash
./gcluster deploy \
  -d examples/machine-learning/tpu7x-standard-4t/tpu7x-slurm-deployment.yaml \
  examples/machine-learning/tpu7x-standard-4t/tpu7x-slurm-blueprint.yaml \
  --auto-approve
```

To re-deploy only the `cluster` group while keeping `cluster-env` (networking and Managed Lustre) intact:

```bash
./gcluster deploy \
  -d examples/machine-learning/tpu7x-standard-4t/tpu7x-slurm-deployment.yaml \
  examples/machine-learning/tpu7x-standard-4t/tpu7x-slurm-blueprint.yaml \
  --only cluster \
  --auto-approve -w
```

### Running TPU Workloads

Once logged into the Slurm login node (`<deployment_name>-slurm-login-001`), you can run jobs on either the **static** partition (`-p tpu`) or the **dynamic** partition (`-p tpu-dyn`) using `--layout=tpu7x=<topology>`:

- **Static partition (`-p tpu`):** When `--layout` is specified, it must match the configured `tpu_accelerator_topology` (and `-N` must match the slice VM count). If `--layout` is omitted, Slurm schedules the job as a standard non-accelerator job.
- **Dynamic partition (`-p tpu-dyn`):** `--layout` is required so Slurm can provision a TPU slice with the requested topology on demand. Jobs missing `--layout` or specifying an invalid topology or mismatched node count are rejected.

```bash
# 1. Create a shared JAX TPU virtualenv on /home:
sudo mkdir -p "$HOME" && sudo chown "$(id -u):$(id -g)" "$HOME"
python3 -m venv ~/jax-env
~/jax-env/bin/pip install -U pip "jax[tpu]" -f https://storage.googleapis.com/jax-releases/libtpu_releases.html

# 2. Run a JAX job on the static TPU partition (must match tpu_accelerator_topology, e.g., 8 nodes = 2x4x4):
srun -N 8 -p tpu --layout=tpu7x=2x4x4 ~/jax-env/bin/python -c \
  "import jax; jax.distributed.initialize(); print(f'Host {jax.process_index()}: total={jax.device_count()}, local={jax.local_device_count()}')"

# 3. Run an on-demand job on the dynamic TPU partition (e.g., 2 nodes = 2x2x2):
srun -N 2 -p tpu-dyn --layout=tpu7x=2x2x2 ~/jax-env/bin/python -c \
  "import jax; jax.distributed.initialize(); print(f'Host {jax.process_index()}: total={jax.device_count()}, local={jax.local_device_count()}')"
```

### Google Cloud ML Diagnostics (Optional)

Set `enable_ml_diagnostics_daemon: true` in `tpu7x-slurm-deployment.yaml` to
install and start `diagon-daemon.service` on TPU compute nodes at boot and
grant the IAM permissions used by Google Cloud ML Diagnostics:

- `roles/hypercomputecluster.editor` on the project (grants project-wide edit
  and delete access to ML Runs and Hypercompute Cluster resources).
- `roles/storage.objectUser` and `roles/storage.bucketViewer` scoped to the
  default regional bucket prefix `diagon-<project_number>-<region>-`. If your
  workload writes profiles to a custom or cross-region `gcs_path`, grant the
  compute service account access to that bucket separately.

#### Prerequisites

Enable the Google Cloud ML Diagnostics, Logging, and Monitoring APIs in
addition to the APIs listed above:

```bash
gcloud services enable \
  hypercomputecluster.googleapis.com \
  logging.googleapis.com \
  monitoring.googleapis.com \
  --project=<PROJECT_ID>
```

Perform the one-time setup to enable Log Analytics on the project's `_Default`
Cloud Logging bucket before running diagnostics jobs:

```bash
gcloud logging buckets update _Default \
  --location=global \
  --enable-analytics \
  --project=<PROJECT_ID>
```

TPU compute nodes also require outbound HTTPS access to
`us-central1-apt.pkg.dev` and `packages.cloud.google.com` to install the daemon
package during startup, and to `<region>-agentcommunication.googleapis.com` at
runtime.

For more information, see the
[Cluster Toolkit ML Diagnostics guide](../../../docs/ml-diagnostics.md),
the [Google Cloud ML Diagnostics documentation](https://docs.cloud.google.com/tpu/docs/ml-diagnostics/overview),
and
[ML Diagnostics Daemon Installation](../../../modules/scripts/startup-script/README.md#ml-diagnostics-daemon-installation).

#### Notes

- **Dedicated TPU service account:** TPU compute nodes always run as
  `<deployment_name>-tpu` (`tpu_sa`). See
  [Dedicated TPU service account](#dedicated-tpu-service-account) for naming
  requirements, extra workload roles, template updates, and post-deploy
  `roles/iam.serviceAccountUser` setup in locked-down projects.
- **Enabling or disabling on an existing cluster:** Update
  `enable_ml_diagnostics_daemon` in `tpu7x-slurm-deployment.yaml` and
  re-deploy the `cluster` group first:

  ```bash
  ./gcluster deploy \
    -d examples/machine-learning/tpu7x-standard-4t/tpu7x-slurm-deployment.yaml \
    examples/machine-learning/tpu7x-standard-4t/tpu7x-slurm-blueprint.yaml \
    --only cluster \
    --auto-approve -w
  ```

  Idle dynamic nodes (`tpu-dyn`) pick up the updated startup script
  automatically on their next scale-up, while already-running `tpu-dyn` nodes
  must power down or be replaced once idle to toggle the daemon. Existing
  static TPU nodes (`tpu`) do not execute the updated startup script on a
  simple VM reboot (`gcloud compute instances reset`) because
  `schedmd-slurm-gcp-v6` skips setup on previously configured VMs. From the
  Slurm login or controller node, list node names with `sinfo -N -p tpu` (or
  `sinfo -N -p tpu-dyn` for already-running dynamic nodes) and replace idle
  nodes with:

  ```bash
  sudo $(which scontrol) update nodename=<nodelist> state=power_down_asap reason="ml-diagnostics"
  ```

  Run this only when nodes are idle and include every node of a multi-node
  slice (replacing a node deletes and recreates the full slice MIG). Node
  replacement resets VM boot disks (any node-local files outside `/home` are
  lost), while `/home` on Managed Lustre persists. Use the same re-deploy and
  replacement steps when switching `enable_ml_diagnostics_daemon` from `true`
  back to `false` if you want fresh nodes without the daemon installed.
- **Fail-open boot and version pinning:** If daemon installation fails at boot,
  the installer cleans up partial APT files, logs a warning, and lets the node
  finish joining Slurm normally. To lock a specific package version instead of
  installing the latest release, set `ml_diagnostics_daemon_version` on the
  `tpu_startup` module.
- **Workload scope:** Host-based Slurm jobs (for example, Python virtual
  environments) are supported. Containerized workload profiling is not yet
  configured by this blueprint.

#### Checking status

On a TPU compute node, verify the daemon and startup logs with:

```bash
sudo systemctl status diagon-daemon.service
sudo journalctl -u diagon-daemon.service
sudo journalctl -t install_ml_diagnostics_agent
sudo journalctl -u google-startup-scripts.service
```

## Clean Up

To destroy all resources created by the blueprint, run:

```bash
./gcluster destroy <DEPLOYMENT_NAME>
```

Replace `<DEPLOYMENT_NAME>` with the `deployment_name` specified in your deployment file.

**Note:** GCS buckets created for Terraform state are not deleted by the `./gcluster destroy` command and must be deleted manually.
