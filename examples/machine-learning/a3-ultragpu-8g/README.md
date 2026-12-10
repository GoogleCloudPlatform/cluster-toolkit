# A3 Ultra (`a3-ultragpu-8g`) Blueprints

## A3 Ultra Slurm Cluster Deployment (`a3ultra-slurm-blueprint.yaml`)

This blueprint provisions an A3 Ultra (`a3-ultragpu-8g`, 8x NVIDIA H200) Slurm cluster with multi-NIC RoCE GPUDirect RDMA networking (`gpu-rdma-vpc`), a **36 TiB Google Cloud Managed Lustre** filesystem (`modules/file-system/managed-lustre`) mounted at `/home`, and **4 Cloud Storage FUSE** mounts (`/gcs`, `/gcs-checkpoints`, `/gcs-training-data`, `/gcs-model-serving`).

For full documentation, see [Create an A3 Ultra Slurm cluster](https://cloud.google.com/cluster-toolkit/docs/deploy/slurm/create-a3-ultra-cluster). Selective deployment and teardown (`cluster-env` and `cluster` groups) are documented in [examples/machine-learning/README.md](../README.md).

### 1. Enable Required GCP APIs

```bash
gcloud services enable \
  compute.googleapis.com \
  iam.googleapis.com \
  logging.googleapis.com \
  monitoring.googleapis.com \
  servicenetworking.googleapis.com \
  lustre.googleapis.com \
  storage.googleapis.com \
  --project=<PROJECT_ID> # logging & monitoring used by Ops Agent (enable_ops_agent: true)
```

### 2. Build the `gcluster` Binary

From the root of the [`cluster-toolkit`](https://github.com/GoogleCloudPlatform/cluster-toolkit) repository, build `./gcluster` (if not already built):

```bash
test -x ./gcluster || make
```

### 3. Configure `examples/machine-learning/a3-ultragpu-8g/a3ultra-slurm-deployment.yaml`

```yaml
---
terraform_backend_defaults:
  type: gcs
  configuration:
    bucket: <TF_STATE_BUCKET_NAME>

vars:
  deployment_name: a3ultra-slurm
  project_id: <PROJECT_ID>
  region: <REGION>
  zone: <ZONE>
  a3u_reservation_name: <RESERVATION_NAME>
  a3u_cluster_size: <RESERVATION_SIZE>
```

#### Additional ways to provision
Cluster Toolkit also supports DWS Flex-Start and Spot VMs in addition to reservations ([DWS Flex-Start in Slurm](https://github.com/GoogleCloudPlatform/cluster-toolkit/blob/main/docs/slurm-dws-flex.md), [Spot VMs documentation](https://cloud.google.com/compute/docs/instances/spot)). To use one of these alternative models, replace `a3u_reservation_name` in `a3ultra-slurm-deployment.yaml` with:

* `a3u_enable_spot_vm: true` (for Spot VMs)
* `a3u_dws_flex_enabled: true` (for DWS Flex-Start)

### 4. Deploy (and Destroy) the Slurm Cluster

```bash
./gcluster deploy \
  -d examples/machine-learning/a3-ultragpu-8g/a3ultra-slurm-deployment.yaml \
  examples/machine-learning/a3-ultragpu-8g/a3ultra-slurm-blueprint.yaml
```

To tear down the cluster when finished:

```bash
./gcluster destroy <DEPLOYMENT_NAME>
```

### Managed Lustre & Cloud Storage FUSE (Slurm Blueprint)

The Slurm blueprint (`a3ultra-slurm-blueprint.yaml`) provisions:

* **36 TiB Managed Lustre (`lustre_size_gib: 36000`)** mounted at `/home` across all Slurm nodes.
* **Four Cloud Storage FUSE mounts:**
  1. `/gcs` is a general purpose mount that can be used for shared tools and data.
  2. `/gcs-checkpoints` is an optimized mount for writing and reading checkpoints. It uses the local SSD for caching and enables parallel downloads to improve performance.
  3. `/gcs-training-data` is an optimized mount for reading training data. It can be further tuned if the training data fits fully within the local SSD storage.
  4. `/gcs-model-serving` is an optimized mount for serving models, which downloads model weights in parallel to local SSD.

## A3-ultra VMs (`a3ultra-vm.yaml`)

### Build the Cluster Toolkit gcluster binary

Follow instructions
[here](https://cloud.google.com/cluster-toolkit/docs/setup/configure-environment),
on how to set up your cluster toolkit environment, including enabling necessary
APIs and IAM permissions, and build `./gcluster` from the root of the repository:

```bash
test -x ./gcluster || make
```

### Enable Required GCP APIs

Enable the APIs required to deploy the standalone VM blueprint (including `cloudresourcemanager.googleapis.com`):

```bash
gcloud services enable \
  cloudresourcemanager.googleapis.com \
  compute.googleapis.com \
  file.googleapis.com \
  iam.googleapis.com \
  storage.googleapis.com \
  --project=<PROJECT_ID>
```

### (Optional, but recommended) Create a GCS Bucket for storing terraform state

```bash
#!/bin/bash
TF_STATE_BUCKET_NAME=<your-bucket>
PROJECT_ID=<your-gcp-project>
REGION=<your-preferred-region>

gcloud storage buckets create gs://${TF_STATE_BUCKET_NAME} \
    --project=${PROJECT_ID} \
    --default-storage-class=STANDARD --location=${REGION} \
    --uniform-bucket-level-access \
    --public-access-prevention
gcloud storage buckets update gs://${TF_STATE_BUCKET_NAME} --versioning
```

### Obtain Filestore Zonal Capacity (Standalone VM Blueprint Only)

The standalone VM blueprint (`a3ultra-vm.yaml`) uses a Filestore Zonal instance (`2.5 TiB` / `2560 GiB` default, requiring `gcloud services enable file.googleapis.com --project=<PROJECT_ID>`), which may require a quota increase request. See [Requesting Filestore quota increases](https://cloud.google.com/filestore/docs/requesting-quota-increases) for more information. *(Note: The Slurm blueprint above uses 36 TiB Managed Lustre instead of Filestore).*

### Create/modify the deployment file with your preferred configuration

 configure all required parameters such as the project ID, deployment name, region, zone, reservation name, provisioning model, number of VMs, and the name of the bucket that you just created in the
`a3ultra-vm-deployment.yaml` file.

```yaml
---
terraform_backend_defaults:
  type: gcs
  configuration:
    bucket: <TF_STATE_BUCKET_NAME>

vars:
  project_id: <PROJECT_ID>
  deployment_name: a3ultra-vm
  region: <REGION>
  zone: <ZONE>
  a3u_reservation_name: <RESERVATION_NAME>
  a3u_provisioning_model: RESERVATION_BOUND # if you have a reservation, keep RESERVATION_BOUND. IF you do NOT have a reservation,set this to SPOT
  number_of_vms: <RESERVATION_SIZE>
```

**Note:** VMs always use a dedicated `<deployment_name>-vm` service account
instead of the default Compute Engine service account, even when
`enable_ml_diagnostics_daemon` is `false`:

* Keep `deployment_name` between 3 and 27 characters (lowercase letters,
  digits, and hyphens, starting with a lowercase letter) so
  `<deployment_name>-vm` stays within Google Cloud's 6-to-30-character service
  account ID limit.
* Because VMs no longer inherit extra default Compute Engine service account
  permissions (for example, Cloud Storage or Artifact Registry access), add any
  roles your workloads rely on to `vm_sa`.
* For deployments created before this change, re-applying moves running VMs to
  `<deployment_name>-vm`, which requires stopping each VM and fails in place
  (`vm-instance` does not set `allow_stopping_for_update`). Because `homefs`
  (Filestore `/home`) and the VMs share the `primary` deployment group, **do
  not run `./gcluster destroy`** (that deletes `/home`). Instead, during a
  maintenance window, either:
  * Stop the existing VMs first (`gcloud compute instances stop ...`),
    re-apply (`./gcluster deploy -d examples/machine-learning/a3-ultragpu-8g/a3ultra-vm-deployment.yaml examples/machine-learning/a3-ultragpu-8g/a3ultra-vm.yaml -w`),
    and start them again; or
  * Refresh the deployment directory (`./gcluster create -d examples/machine-learning/a3-ultragpu-8g/a3ultra-vm-deployment.yaml examples/machine-learning/a3-ultragpu-8g/a3ultra-vm.yaml -w`,
    which preserves Terraform state), initialize the new `vm_sa` module
    (`terraform -chdir=<DEPLOYMENT_NAME>/primary init`), and replace only the
    VM instances:
    `terraform -chdir=<DEPLOYMENT_NAME>/primary apply -replace='module.a3ultra-vms.google_compute_instance.compute_vm[0]'`
    (repeat `-replace=...[i]` for each VM index).
  * Note that stopping or replacing VMs can discard ephemeral Local SSD data.

### Deploy the VMs

```bash
#!/bin/bash
./gcluster deploy -d examples/machine-learning/a3-ultragpu-8g/a3ultra-vm-deployment.yaml examples/machine-learning/a3-ultragpu-8g/a3ultra-vm.yaml
```

### Google Cloud ML Diagnostics (Optional)

Set `enable_ml_diagnostics_daemon: true` in `a3ultra-vm-deployment.yaml` to
install and start `diagon-daemon.service` on VMs at boot and grant the IAM
permissions used by Google Cloud ML Diagnostics:

* `roles/hypercomputecluster.editor` on the project.
* `roles/storage.objectUser` and `roles/storage.bucketViewer` scoped to the
  default regional bucket prefix `diagon-<project_number>-<region>-`.

#### Prerequisites

Enable the Google Cloud ML Diagnostics, Logging, and Monitoring APIs in
addition to the required blueprint APIs listed above (including
`cloudresourcemanager.googleapis.com`):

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

VMs also require outbound HTTPS access to `us-central1-apt.pkg.dev`,
`packages.cloud.google.com`, and `<region>-agentcommunication.googleapis.com`
to install and run the daemon.

For full setup details (including verification commands, custom `gcs_path`
buckets, and IAM options), see the
[Cluster Toolkit ML Diagnostics guide](../../../docs/ml-diagnostics.md).

#### Notes

* **Dedicated service account:** VMs always run as `<deployment_name>-vm` even
  when `enable_ml_diagnostics_daemon` is `false` (see the note above for naming
  rules, custom workload roles on `vm_sa`, and upgrading existing deployments).
* **Toggling on running VMs:** Changing `enable_ml_diagnostics_daemon` in place
  updates VM startup-script metadata without rebooting VMs. To apply
  `false` -> `true` on already-running VMs, reboot them or run
  `sudo google_metadata_script_runner startup`. Setting
  `enable_ml_diagnostics_daemon: false` removes the ML Diagnostics IAM roles
  from `vm_sa` and removes the installer from future boots, but does not stop
  or uninstall `diagon-daemon.service` on existing VMs.
* **Live on-demand profiling:** Standalone VM jobs use the Google Cloud ML
  Diagnostics Python SDK (`on_demand_xprof=True` / port `9999`) for live
  on-demand profiling.
* **Non-root GPU profiling:** Standard on-demand XProf traces work for non-root
  users under the default NVIDIA driver settings; workloads that read hardware
  performance counters or PC samples require root (`CAP_SYS_ADMIN`) or setting
  `NVreg_RestrictProfilingToAdminUsers=0` (requires a reboot).

### Destroy the VMs

```bash
#!/bin/bash
./gcluster destroy <DEPLOYMENT_FOLDER> --auto-approve
```

**Note:** GCS buckets created for Terraform state are not deleted by the `./gcluster destroy` command and must be deleted manually.
