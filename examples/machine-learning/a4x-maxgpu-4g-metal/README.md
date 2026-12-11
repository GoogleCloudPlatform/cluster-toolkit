# A4X Max Blueprints

This document outlines the deployment steps for provisioning A4X Max `a4x-maxgpu-4g-metal` VMs using Slurm as an orchestrator.

## Blueprint Overview

This blueprint is designed to deploy a Slurm cluster on Google Cloud Platform, specifically utilizing the A4X Max machine type (`a4x-maxgpu-4g-metal`). It configures the necessary networking, storage, and software components to run jobs managed by Slurm. The setup includes bare metal nodes, advanced networking features like MRDMA, and pre-configured software stacks to leverage the underlying hardware capabilities.

Key features include:

* Deployment of `a4x-maxgpu-4g-metal` bare metal instances.
* Multi-NIC configuration including support for MRDMA over RoCE.
* Pre-built Advanced Compute Images (unified ARM64 Slurm image) with NVIDIA drivers, CUDA toolkit, DCGM, DOCA-OFED, NCCL gIB, and ASAPd Lite pre-installed.
* Integration with Cloud Storage FUSE for scalable data access.
* Slurm cluster setup with controller, login, and compute nodes.

## Base Image

This blueprint boots directly from the `aci-gpu-u2404-slurm-2605-cuda-132-nvidia-595-arm64` image family in project `advanced-compute-images`, which includes Ubuntu 24.04 (64k kernel), Slurm 26.05, NVIDIA driver 595 / CUDA 13.2 / DCGM, DOCA-OFED, `nccl-gib-plugins`, `asapd-lite`, Managed Lustre client, GCSFuse, Enroot/Pyxis, and dynamic boot-time platform switching (`google-accelerator-env-switcher`).

## A4X-Max Slurm Cluster Deployment

### Build the Cluster Toolkit gcluster binary

Follow instructions
[here](https://cloud.google.com/cluster-toolkit/docs/setup/configure-environment),
on how to set up your cluster toolkit environment, enable the required GCP APIs, and build `./gcluster` from the root of the [`cluster-toolkit`](https://github.com/GoogleCloudPlatform/cluster-toolkit) repository:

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

test -x ./gcluster || make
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

### Managed Lustre Capacity

This blueprint provisions an **18,000 GiB (~17.6 TiB) Google Cloud Managed Lustre** instance (`lustre_size_gib: 18000`, `per_unit_storage_throughput: 500`) mounted at `/home` across the cluster. See [Managed Lustre supported locations](https://cloud.google.com/managed-lustre/docs/locations) and [performance tiers](https://cloud.google.com/managed-lustre/docs/create-instance#performance-tiers) for details.

### Create/modify the deployment file with your preferred configuration

Set your cluster size, reservation, project, region, zone, and Terraform state bucket in `a4xmax-bm-slurm-deployment.yaml`:

```yaml
---
terraform_backend_defaults:
  type: gcs
  configuration:
    bucket: <TF_STATE_BUCKET_NAME> # Replace with your bucket name

vars:
  deployment_name: a4x-max-slurm
  project_id: <PROJECT_ID> # Replace with your GCP project ID
  region: <REGION> # Replace with your desired region
  zone: <ZONE> # Replace with your desired zone
  a4x_max_reservation_name: <RESERVATION_NAME> # Optional: Replace with your reservation name
  a4x_max_cluster_size: <RESERVATION_SIZE> # Replace with your desired cluster size
```

### Deploy the cluster

```bash
#!/bin/bash
./gcluster deploy -d examples/machine-learning/a4x-maxgpu-4g-metal/a4xmax-bm-slurm-deployment.yaml examples/machine-learning/a4x-maxgpu-4g-metal/a4xmax-bm-slurm-blueprint.yaml
```

### Re-deploy the cluster

```bash
#!/bin/bash
./gcluster deploy -d examples/machine-learning/a4x-maxgpu-4g-metal/a4xmax-bm-slurm-deployment.yaml examples/machine-learning/a4x-maxgpu-4g-metal/a4xmax-bm-slurm-blueprint.yaml --only cluster-env,cluster --auto-approve -w
```

### Destroy the cluster

```bash
#!/bin/bash
./gcluster destroy <DEPLOYMENT_FOLDER> --auto-approve
```

**Note:** GCS buckets created for Terraform state are not deleted by the `./gcluster destroy` command and must be deleted manually.

Selective deployment and teardown for this blueprint (`cluster-env` and `cluster` groups) are documented centrally. See [examples/machine-learning/README.md](../README.md) for full details.

Example (deploy only the `cluster-env` group for this blueprint):

```bash
./gcluster deploy -d examples/machine-learning/a4x-maxgpu-4g-metal/a4xmax-bm-slurm-deployment.yaml examples/machine-learning/a4x-maxgpu-4g-metal/a4xmax-bm-slurm-blueprint.yaml --only cluster-env
```

### Cloud Storage FUSE

This blueprint includes four Cloud Storage FUSE mounts to provide a simple and scalable way
to manage data.

1. `/gcs` is a general purpose mount that can be used for shared tools and data.
1. `/gcs-checkpoints` is an optimized mount for writing and reading checkpoints. It
    uses the local SSD for caching and enables parallel downloads to improve
    performance.
1. `/gcs-training-data` is an optimized mount for reading training data. It can
   be further tuned if the training data fits fully within the local ssd
   storage.
1. `/gcs-model-serving` is an optimized mount for serving models, which
   downloads model weights in parallel to local ssd.
