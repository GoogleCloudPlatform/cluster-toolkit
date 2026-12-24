# GKE reinforcement learning blueprint for Cloud TPU

This blueprint deploys a Google Kubernetes Engine (GKE) cluster for distributed reinforcement learning (RL) on [Cloud TPU](https://cloud.google.com/tpu/docs) using [Cluster Toolkit](https://docs.cloud.google.com/cluster-toolkit/docs/overview). Trainer and rollout workers run on separate TPU node pools, each backed by its own [Kueue](https://kueue.sigs.k8s.io/) quota, so both roles can run concurrently without competing for chips.

## What the blueprint creates

* **Networking:** A VPC network, subnet with secondary ranges for pods and services, and an internal firewall rule ([`vpc`](../../modules/network/vpc/README.md)).
* **IAM:** Dedicated service accounts for nodes (`DEPLOYMENT_NAME-gke-np-sa`) and [Workload Identity](https://cloud.google.com/kubernetes-engine/docs/how-to/workload-identity) workloads (`DEPLOYMENT_NAME-gke-wl-sa`) ([`service-account`](../../modules/project/service-account/README.md)).
* **GKE cluster:** A Dataplane V2 cluster (`REGULAR` channel, `version_prefix: "1.36."`) with a system node pool, Pathways enabled, and an autoscaled CPU node pool (`cpu-np`) ([`gke-cluster`](../../modules/scheduler/gke-cluster/README.md)).
* **TPU node pools:** Separate static TPU node pools for the trainer and rollout roles, one node pool per slice, with `HIGH_THROUGHPUT` workload placement policies ([`resource-policy`](../../modules/compute/resource-policy/README.md), [`gke-node-pool`](../../modules/compute/gke-node-pool/README.md)).
* **Job management:** [Kueue](https://kueue.sigs.k8s.io/), [JobSet](https://jobset.sigs.k8s.io/), and [cert-manager](https://cert-manager.io/docs/), configured from [`kueue-configuration.yaml.tftpl`](kueue-configuration.yaml.tftpl) with `cluster-queue`, `user-queue`, per-role `ResourceFlavor`s, and priority classes ([`kubectl-apply`](../../modules/management/kubectl-apply/README.md)).

## Architecture and role mapping

Each node pool maps to a dedicated Kueue `ResourceFlavor` inside `cluster-queue`. The capacities shown below reflect the example values currently set in [`gke-rl-tpu.yaml`](gke-rl-tpu.yaml) and [`gke-rl-tpu-deployment.yaml`](gke-rl-tpu-deployment.yaml); adjust them to match your workload and quota.

| Role | Node pool | Node label | Kueue flavor | Example value |
| --- | --- | --- | --- | --- |
| Trainer | `trainer-pool` | `rl-role: trainer` | `trainer-flavor` | 1 × `2x2x1` slice (4 TPU chips) |
| Rollout workers | `rollout-pool-0`, `rollout-pool-1` | `rl-role: rollout` | `rollout-flavor` | 2 × `2x2x1` slices (8 TPU chips) |
| Orchestrator and Pathways head | `cpu-np` | `cloud.google.com/gke-nodepool: cpu-np` | `pathways-flavor` | `n4-standard-64`, autoscaled from 0 |
| System | `system` | — | — | `n2d-standard-8` |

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

2. Verify that you have IAM permissions to create networks, GKE clusters, service accounts, IAM bindings, and Cloud Storage buckets (for example: `roles/editor`, `roles/container.clusterAdmin`, `roles/iam.serviceAccountAdmin`, and `roles/resourcemanager.projectIamAdmin`).
3. Verify that your region has quota for the TPU and CPU machine types you configure (the example values use Cloud TPU 7x, N4, and N2D machine types).
4. Set up [Cluster Toolkit](https://docs.cloud.google.com/cluster-toolkit/docs/setup/configure-environment) (see [install dependencies](https://docs.cloud.google.com/cluster-toolkit/docs/setup/install-dependencies) if you are not using [Cloud Shell](https://cloud.google.com/shell/docs/launching-cloud-shell)).
5. From the root of the `cluster-toolkit` repository, build `./gcluster` if it is not already present:

    ```bash
    test -x ./gcluster || make
    ```

## Create the cluster

1. Create a Cloud Storage bucket for the Terraform state:

    ```bash
    gcloud storage buckets create gs://BUCKET_NAME \
      --project=PROJECT_ID \
      --location=COMPUTE_REGION \
      --uniform-bucket-level-access \
      --public-access-prevention
    gcloud storage buckets update gs://BUCKET_NAME --versioning
    ```

2. Configure [`gke-rl-tpu-deployment.yaml`](gke-rl-tpu-deployment.yaml). Replace the empty required fields, and override any example values to match your workload:

    | Variable | Required | Example value | Description |
    | --- | --- | --- | --- |
    | `bucket` | Yes | — | Cloud Storage bucket name for Terraform state (under `terraform_backend_defaults.configuration`). |
    | `project_id` | Yes | — | Google Cloud project ID where resources are created. |
    | `deployment_name` | Yes | `gke-rl-tpu` | Unique Cluster Toolkit deployment name; also used as the GKE cluster name. |
    | `region` | Yes | — | Compute region for the VPC, cluster, and placement policies. |
    | `zone` | Yes | — | Compute zone for the TPU node pools. |
    | `authorized_cidr` | Yes | — | CIDR block allowed to reach the GKE control plane (for example, `<YOUR_IP>/32` or `0.0.0.0/0`). |
    | `trainer_num_slices` | No | `1` | Number of independent TPU slices (node pools) created for trainer workloads. |
    | `trainer_tpu_topology` | No | `2x2x1` | Physical chip arrangement (`XxYxZ`) for each trainer slice. |
    | `trainer_machine_type` | No | `tpu7x-standard-4t` | Machine type for nodes in the trainer TPU pool. |
    | `rollout_num_slices` | No | `2` | Number of independent TPU slices (node pools) created for rollout workloads. |
    | `rollout_tpu_topology` | No | `2x2x1` | Physical chip arrangement (`XxYxZ`) for each rollout slice. |
    | `rollout_machine_type` | No | `tpu7x-standard-4t` | Machine type for nodes in the rollout TPU pools. |
    | `user_namespace` | No | `default` | Kubernetes namespace configured for Workload Identity and `user-queue`. |
    | `pathways_cpu_node_pool_machine_type` | No | `n4-standard-64` | Machine type for the autoscaled `cpu-np` pool shared by Pathways heads and the orchestrator. |
    | `pathways_cpu_quota` | No | `"256"` | Kueue CPU admission budget on `pathways-flavor` across concurrent CPU-only and head pods. |
    | `pathways_memory_quota` | No | `"1Ti"` | Kueue memory admission budget on `pathways-flavor` across concurrent CPU-only and head pods. |
    | `system_node_pool_machine_type` | No | `n2d-standard-8` | Machine type for the GKE system node pool. |

    > **Notes:**
    >
    > * Kueue's TPU quotas for `trainer-flavor` and `rollout-flavor` are calculated automatically from `total_static_node_count × tpu_chips_per_node`.
    > * When `rollout_tpu_topology` equals `trainer_tpu_topology`, both pools share `trainer_policy` so multi-host `gcluster job submit` resolves the expected placement policy label.
    > * Cluster Toolkit cannot update a GKE cluster version after creation. Manage cluster version upgrades directly in GKE.

3. Generate [Application Default Credentials](https://cloud.google.com/docs/authentication/provide-credentials-adc#google-idp):

    ```bash
    gcloud auth application-default login
    ```

4. Deploy the blueprint:

    ```bash
    ./gcluster deploy -d \
      examples/gke-rl-tpu/gke-rl-tpu-deployment.yaml \
      examples/gke-rl-tpu/gke-rl-tpu.yaml
    ```

## Run workloads

### Grant access to your workload bucket

For checkpointing or Pathways jobs, grant `roles/storage.objectUser` on a dedicated workload bucket (do not use the Terraform state bucket):

* **Workload Identity pods** (passing `--service-account workload-identity-k8s-sa`): grant access to `DEPLOYMENT_NAME-gke-wl-sa`.
* **`hostNetwork: true` pods** (omitting `--service-account` on TPU or Pathways jobs): grant access to `DEPLOYMENT_NAME-gke-np-sa`.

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

### Submit jobs with `gcluster job submit`

Always pass `--queue user-queue` and a role-specific `--node-constraint` so Kueue admits the workload to the intended `ResourceFlavor` (an unconstrained TPU job matches `trainer-flavor` first).

To avoid repeating cluster flags on every submission, save them once:

```bash
./gcluster job config set project PROJECT_ID
./gcluster job config set cluster DEPLOYMENT_NAME
./gcluster job config set location REGION
```

Use the matching flags for each RL role (replace `<...>` placeholders with your workload values; for `--pathways-gcs-location`, pass a bucket/prefix where the pod's service account has `roles/storage.objectUser`):

| Role | Target pool | Required queue & placement flags |
| --- | --- | --- |
| Trainer (single-slice or Pathways) | `trainer-pool` | `--queue user-queue --node-constraint rl-role=trainer` |
| Rollout worker | `rollout-pool-*` | `--queue user-queue --node-constraint rl-role=rollout` |
| CPU orchestrator | `cpu-np` | `--queue user-queue --compute-type <CPU_MACHINE_TYPE> --node-constraint cloud.google.com/gke-nodepool=cpu-np` |

**Trainer (Pathways):**

```bash
./gcluster job submit \
  --name <TRAINER_JOB_NAME> \
  --queue user-queue \
  --compute-type <TRAINER_COMPUTE_TYPE> \
  --node-constraint rl-role=trainer \
  --service-account workload-identity-k8s-sa \
  --pathways \
  --pathways-gcs-location gs://<WORKLOAD_BUCKET>/<PREFIX> \
  --image <TRAINER_IMAGE> \
  --command '<TRAINER_COMMAND>'
```

**Rollout worker:**

```bash
./gcluster job submit \
  --name <ROLLOUT_JOB_NAME> \
  --queue user-queue \
  --compute-type <ROLLOUT_COMPUTE_TYPE> \
  --node-constraint rl-role=rollout \
  --image <ROLLOUT_IMAGE> \
  --command '<ROLLOUT_COMMAND>'
```

**CPU orchestrator:**

```bash
./gcluster job submit \
  --name <ORCHESTRATOR_JOB_NAME> \
  --queue user-queue \
  --compute-type <CPU_MACHINE_TYPE> \
  --cpu <CPU_CORES> \
  --memory <MEMORY> \
  --node-constraint cloud.google.com/gke-nodepool=cpu-np \
  --image <ORCHESTRATOR_IMAGE> \
  --command '<ORCHESTRATOR_COMMAND>'
```

For Pathways runs, `pathways-head` targets `cpu-np` automatically while `--node-constraint rl-role=trainer` pins TPU workers to `trainer-pool`. Check job status and logs with `./gcluster job list` and `./gcluster job logs <JOB_NAME>`. For all flags and Pathways options (including headless and Shared Pathways Service modes), see the [`gcluster job` guide](../../docs/gcluster_job_guide.md).

## Clean up

To avoid recurring charges, delete the resources provisioned by Cluster Toolkit:

```bash
./gcluster destroy DEPLOYMENT_NAME
```

This command does not delete the Cloud Storage bucket created for Terraform state or any separate workload bucket; delete those manually when no longer needed.
