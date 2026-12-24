# GKE reinforcement learning blueprint for Cloud TPU

This blueprint creates a Google Kubernetes Engine (GKE) cluster for distributed reinforcement learning (RL) on [Cloud TPU](https://cloud.google.com/tpu/docs) using [Cluster Toolkit](https://docs.cloud.google.com/cluster-toolkit/docs/overview). Trainer and rollout workers run on separate TPU node pools, each backed by its own [Kueue](https://kueue.sigs.k8s.io/) quota, so both roles can run concurrently without competing for chips.

The blueprint configures:

* A VPC network, subnet with pod and service secondary ranges, and an internal firewall rule.
* Dedicated IAM service accounts for nodes (`DEPLOYMENT_NAME-gke-np-sa`) and [Workload Identity](https://cloud.google.com/kubernetes-engine/docs/how-to/workload-identity) workloads (`DEPLOYMENT_NAME-gke-wl-sa`).
* A GKE cluster (`REGULAR` channel, `version_prefix: "1.36."`, Dataplane V2, Pathways enabled) with a system node pool and an autoscaled CPU node pool (`cpu-np`).
* Separate static TPU node pools for trainer and rollout workers (one node pool per slice) with `HIGH_THROUGHPUT` workload placement policies.
* [Kueue](https://kueue.sigs.k8s.io/), [JobSet](https://jobset.sigs.k8s.io/), and cert-manager, configured from [`kueue-configuration.yaml.tftpl`](kueue-configuration.yaml.tftpl) with `cluster-queue`, `user-queue`, per-role `ResourceFlavor`s, and priority classes.

## Node pools

Distributed RL separates the loop into three roles so training, inference rollouts, and coordination run concurrently on isolated node pools:

* **Trainer (`trainer-pool`):** updates model weights from completed rollouts and stays dedicated to training steps.
* **Rollout workers (`rollout-pool-0`, `rollout-pool-1`):** generate trajectories via inference in parallel. Each slice is its own node pool so rollout capacity scales independently of the trainer.
* **Orchestrator and Pathways head (`cpu-np`):** coordinates the RL loop and hosts the Pathways head pod when using Pathways, autoscaled from 0 when idle.

The blueprint is framework-agnostic; for example, it can back JAX-native RL post-training libraries such as [Tunix](https://github.com/google/tunix) ([docs](https://tunix.readthedocs.io/)), which uses separate trainer and rollout engines for algorithms like PPO, GRPO, and async or multi-turn agentic RL.

The table below shows the starting values in [`gke-rl-tpu.yaml`](gke-rl-tpu.yaml) and [`gke-rl-tpu-deployment.yaml`](gke-rl-tpu-deployment.yaml). Update them in the deployment file to match your workload and quota.

| Role | Node pool | Node label | Kueue flavor | Starting configuration |
| --- | --- | --- | --- | --- |
| Trainer | `trainer-pool` | `rl-role: trainer` | `trainer-flavor` | 1 × `2x2x1` slice (4 TPU chips) |
| Rollout workers | `rollout-pool-0`, `rollout-pool-1` | `rl-role: rollout` | `rollout-flavor` | 2 × `2x2x1` slices (8 TPU chips) |
| Orchestrator and Pathways head | `cpu-np` | `cloud.google.com/gke-nodepool: cpu-np` | `pathways-flavor` | `n4-standard-64`, autoscaled from 0 |

> **Note:** Each Pathways head sets `alpha.jobset.sigs.k8s.io/exclusive-topology: kubernetes.io/hostname`, so an RL orchestrator and a Pathways head cannot share the same `cpu-np` node. Size your CPU quota for concurrent nodes accordingly.

## Before you begin

1. Enable the required Google Cloud APIs:

    ```bash
    gcloud services enable \
      compute.googleapis.com \
      container.googleapis.com \
      iam.googleapis.com \
      storage.googleapis.com \
      --project=PROJECT_ID
    ```

2. Ensure that you have the following IAM roles:
   * `roles/editor`
   * `roles/container.clusterAdmin`
   * `roles/iam.serviceAccountAdmin`
   * `roles/resourcemanager.projectIamAdmin`
3. Ensure that your region has quota for the TPU and CPU machine types you configure (the starting values use Cloud TPU 7x, N4, and N2D machine types).
4. Set up [Cluster Toolkit](https://docs.cloud.google.com/cluster-toolkit/docs/setup/configure-environment). If you are not using [Cloud Shell](https://cloud.google.com/shell/docs/launching-cloud-shell), see [install dependencies](https://docs.cloud.google.com/cluster-toolkit/docs/setup/install-dependencies).
5. From the root of the `cluster-toolkit` repository, build `./gcluster` if not already built:

    ```bash
    test -x ./gcluster || make
    ```

## Create a cluster using Cluster Toolkit

> **Note:** If you create more than one cluster in a project, set a unique `deployment_name` for each one.

1. Create a Cloud Storage bucket to store the Terraform deployment state:

    ```bash
    gcloud storage buckets create gs://BUCKET_NAME \
      --default-storage-class=STANDARD \
      --project=PROJECT_ID \
      --location=COMPUTE_REGION \
      --uniform-bucket-level-access \
      --public-access-prevention
    gcloud storage buckets update gs://BUCKET_NAME --versioning
    ```

   Replace `BUCKET_NAME` with the new bucket name and `COMPUTE_REGION` with the cluster region.

2. In [`examples/gke-rl-tpu/gke-rl-tpu-deployment.yaml`](gke-rl-tpu-deployment.yaml), update the following variables in `terraform_backend_defaults` and `vars`:

   * `bucket`: the name of the Cloud Storage bucket you created for Terraform state.
   * `project_id`: the Google Cloud project ID where resources are created.
   * `deployment_name`: the unique deployment name, also used as the GKE cluster name (starting value: `gke-rl-tpu`).
   * `region`: the compute region for the VPC, cluster, and placement policies.
   * `zone`: the compute zone for the TPU node pools.
   * `trainer_num_slices`: the number of independent TPU slices (node pools) for trainer workloads (starting value: `1`).
   * `trainer_machine_type`: the machine type for trainer TPU nodes (starting value: `tpu7x-standard-4t`).
   * `trainer_tpu_topology`: the physical chip arrangement (`XxYxZ`) for each trainer slice (starting value: `2x2x1`).
   * `rollout_num_slices`: the number of independent TPU slices (node pools) for rollout workloads (starting value: `2`).
   * `rollout_machine_type`: the machine type for rollout TPU nodes (starting value: `tpu7x-standard-4t`).
   * `rollout_tpu_topology`: the physical chip arrangement (`XxYxZ`) for each rollout slice (starting value: `2x2x1`).
   * `authorized_cidr`: the IP range allowed to reach the GKE control plane (for example, `<YOUR-IP-ADDRESS>/32` or `0.0.0.0/0`).
   * `user_namespace`: the Kubernetes namespace configured for Workload Identity and `user-queue` (starting value: `default`).

   Optional overrides (uncomment in `gke-rl-tpu-deployment.yaml` to change):

   * `pathways_cpu_node_pool_machine_type`: the machine type for the autoscaled `cpu-np` pool (starting value: `n4-standard-64`).
   * `pathways_cpu_quota`: the Kueue CPU admission budget on `pathways-flavor` (starting value: `"256"`).
   * `pathways_memory_quota`: the Kueue memory admission budget on `pathways-flavor` (starting value: `"1Ti"`).
   * `system_node_pool_machine_type`: the machine type for the GKE system node pool (starting value: `n2d-standard-8`).

    > **Note:** Kueue TPU quotas for `trainer-flavor` and `rollout-flavor` are calculated automatically from `total_static_node_count × tpu_chips_per_node`. When `rollout_tpu_topology` matches `trainer_tpu_topology`, both pools share `trainer_policy` so multi-host `gcluster job submit` resolves the expected placement policy label.

3. Generate [Application Default Credentials (ADC)](https://cloud.google.com/docs/authentication/provide-credentials-adc#google-idp):

    ```bash
    gcloud auth application-default login
    ```

4. Deploy the blueprint:

    ```bash
    ./gcluster deploy -d \
      examples/gke-rl-tpu/gke-rl-tpu-deployment.yaml \
      examples/gke-rl-tpu/gke-rl-tpu.yaml
    ```

   To customize module-level settings (such as `version_prefix`), edit `examples/gke-rl-tpu/gke-rl-tpu.yaml`. Cluster Toolkit cannot update the GKE cluster version after creation; manage upgrades directly in GKE.

## Run workloads

### Grant workload bucket access

For Pathways or checkpointing jobs, grant `roles/storage.objectUser` on a dedicated workload bucket (do not use the Terraform state bucket):

* Jobs passing `--service-account workload-identity-k8s-sa` authenticate as `DEPLOYMENT_NAME-gke-wl-sa`.
* TPU or Pathways jobs omitting `--service-account` run with `hostNetwork: true` and authenticate as `DEPLOYMENT_NAME-gke-np-sa`.

```bash
gcloud storage buckets add-iam-policy-binding gs://WORKLOAD_BUCKET \
  --member="serviceAccount:DEPLOYMENT_NAME-gke-wl-sa@PROJECT_ID.iam.gserviceaccount.com" \
  --role="roles/storage.objectUser" \
  --condition=None

# Required only if TPU or Pathways pods omit --service-account (hostNetwork: true):
gcloud storage buckets add-iam-policy-binding gs://WORKLOAD_BUCKET \
  --member="serviceAccount:DEPLOYMENT_NAME-gke-np-sa@PROJECT_ID.iam.gserviceaccount.com" \
  --role="roles/storage.objectUser" \
  --condition=None
```

### Queue and placement labels

Target each role using `user-queue` and its node selector so Kueue admits workloads to the intended `ResourceFlavor` (an unconstrained TPU job matches `trainer-flavor` first):

* **Kubernetes manifests:** set the label `kueue.x-k8s.io/queue-name: user-queue` and the matching `nodeSelector`.
* **`gcluster job submit`:** pass `--queue user-queue` and `--node-constraint KEY=VALUE` (see the [`gcluster job` guide](../../docs/gcluster_job_guide.md) for all flags and Pathways options).

Role-to-label mapping:

* **Trainer:** `rl-role=trainer` → `trainer-pool` (`trainer-flavor`). With `gcluster job submit --pathways`, `pathways-head` targets `cpu-np` automatically while `--node-constraint rl-role=trainer` pins TPU workers to `trainer-pool`.
* **Rollout workers:** `rl-role=rollout` → `rollout-pool-*` (`rollout-flavor`).
* **Orchestrator and Pathways head:** `cloud.google.com/gke-nodepool=cpu-np` → `cpu-np` (`pathways-flavor`).

## Clean up

To avoid recurring charges, delete the resources provisioned by Cluster Toolkit:

```bash
./gcluster destroy DEPLOYMENT_NAME
```

This command does not delete the Cloud Storage bucket created for Terraform state or any separate workload bucket; delete those manually when no longer needed.
