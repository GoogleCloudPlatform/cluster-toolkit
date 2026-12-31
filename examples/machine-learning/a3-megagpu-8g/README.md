# A3 Mega (`a3-megagpu-8g`) Slurm Blueprint for Google Cloud

This directory provides a Cluster Toolkit blueprint ([`a3mega-slurm-blueprint.yaml`](a3mega-slurm-blueprint.yaml)) and deployment configuration ([`a3mega-slurm-deployment.yaml`](a3mega-slurm-deployment.yaml)) for provisioning a Slurm cluster with `a3-megagpu-8g` (8x NVIDIA H100) compute nodes, GPUDirect-TCPXO multi-NIC networking (8 GPU VPCs), and a **36 TiB Google Cloud Managed Lustre** filesystem (`lustre_size_gib: 36000`) mounted at `/home`.

For additional details, see [Deploy an A3 Mega Slurm cluster](https://cloud.google.com/cluster-toolkit/docs/deploy/deploy-a3-mega-cluster). Selective deployment and teardown across the 2 deployment groups (`primary` and `cluster`) are documented centrally in [examples/machine-learning/README.md](../README.md).

## Quickstart (`a3mega-slurm-blueprint.yaml`)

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
  --project=<PROJECT_ID> # logging & monitoring used by Ops Agent
```

### 2. Build the `gcluster` Binary

From the root of the [`cluster-toolkit`](https://github.com/GoogleCloudPlatform/cluster-toolkit) repository, build `./gcluster` (if not already built):

```bash
test -x ./gcluster || make
```

### 3. Configure `examples/machine-learning/a3-megagpu-8g/a3mega-slurm-deployment.yaml`

Fill in your Terraform state bucket, project, region, zone, VPC/subnetwork names, Slurm cluster name, cluster size, and consumption model in [`a3mega-slurm-deployment.yaml`](a3mega-slurm-deployment.yaml):

```yaml
---
terraform_backend_defaults:
  type: gcs
  configuration:
    bucket: <TF_STATE_BUCKET_NAME>

vars:
  deployment_name: a3mega-slurm
  project_id: <PROJECT_ID>
  region: <REGION>
  zone: <ZONE>
  network_name_system: a3mega-sys-net
  subnetwork_name_system: a3mega-sys-subnet
  slurm_cluster_name: a3megaslurm
  a3mega_cluster_size: <CLUSTER_SIZE>
  a3mega_reservation_name: <RESERVATION_NAME>
  # Additional provisioning models (pick only one), can be used to substitute `a3mega_reservation_name`:
  a3mega_dws_flex_enabled: false
  a3mega_enable_spot_vm: false
```

### 4. Deploy (and Destroy) the Slurm Cluster

Deploy both deployment groups (`primary`, `cluster`):

```bash
./gcluster deploy \
  -d examples/machine-learning/a3-megagpu-8g/a3mega-slurm-deployment.yaml \
  examples/machine-learning/a3-megagpu-8g/a3mega-slurm-blueprint.yaml
```

Example (deploy only the `primary` group for this blueprint):

```bash
./gcluster deploy \
  -d examples/machine-learning/a3-megagpu-8g/a3mega-slurm-deployment.yaml \
  examples/machine-learning/a3-megagpu-8g/a3mega-slurm-blueprint.yaml \
  --only primary
```

To tear down the cluster when finished:

```bash
./gcluster destroy <DEPLOYMENT_NAME>
```

**Upgrading from an earlier 4-group deployment:** Earlier versions of this blueprint included the `build_script` and `slurm-build` deployment groups. Because those groups were removed, redeploying in place with `-w` fails, and passing `--force` directly orphans their resources. Before redeploying with `-w --force`, destroy the removed groups, note the previously built Packer VM image listed in the printed `packer-manifest.json` (`gcluster destroy` does not delete Packer-built images), and remove the obsolete variables (`final_image_family`, `image_build_machine_type`, `base_image`, `build_slurm_from_git_ref`, `enable_ops_agent`, `enable_nvidia_dcgm`, and `enable_nvidia_persistenced`) from your deployment file:

```bash
./gcluster destroy <DEPLOYMENT_NAME> --only slurm-build,build_script
```

Switching `vars.instance_image` replaces the controller and login VMs (along with controller-hosted `/opt/apps`) without automatically recreating running compute nodes (including static nodes from `a3mega_cluster_size`), leaving `/opt/apps` NFS mounts stale on active nodes. Back up anything needed from `/opt/apps` and drain running jobs first, run `./gcluster deploy -d examples/machine-learning/a3-megagpu-8g/a3mega-slurm-deployment.yaml examples/machine-learning/a3-megagpu-8g/a3mega-slurm-blueprint.yaml -w --force`, and then recreate existing compute nodes from the new controller (`sudo $(which scontrol) update nodename=ALL state=power_down_force reason="controller-update"`) and remove any maintenance reservation (see [Move to a different image family](../../../docs/slurm-image-upgrade.md#6-move-to-a-different-image-family)). Manually delete that old Packer VM image only **after** the redeploy succeeds and existing compute nodes have been recreated (static nodes back in `idle` on the new image); deleting it beforehand breaks dynamic or Spot scale-up and rollback if the upgrade fails partway.

## Managed Lustre & GCSFuse with Local SSD Cache

- **Managed Lustre (`a3mega-slurm-blueprint.yaml`):** Provisions a **36 TiB Google Cloud Managed Lustre (`lustre_size_gib: 36000`, `per_unit_storage_throughput: 500`)** instance mounted at `/home` across all Slurm nodes.
- **GCSFuse with Local SSD Cache (`a3mega-slurm-blueprint.yaml`):** Configured with [GCSFuse profile-based configurations](https://cloud.google.com/storage/docs/cloud-storage-fuse/profile-based-configurations) and Local SSD caching on A3 Mega nodes:
  - `/gcs`: General-purpose mount of the created GCS bucket (`data-bucket`), on all nodes. It caches object metadata for the life of the mount (`metadata_cache_ttl_secs=-1`), so objects changed by other nodes or clients can look stale.
  - `/gcs-checkpoints`: Uses `profile=aiml-checkpointing` with `cache_dir=/mnt/localssd/gcsfuse-cache/checkpoints` for high-throughput checkpoint reads/writes.
  - `/gcs-training-data`: Uses `profile=aiml-training` optimized for reading training datasets.
  - `/gcs-model-serving`: Uses `profile=aiml-serving` with `cache_dir=/mnt/localssd/gcsfuse-cache/serving` optimized for model serving.
