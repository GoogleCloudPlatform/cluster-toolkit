# GKE reinforcement learning blueprint for Cloud TPU

This blueprint creates a Google Kubernetes Engine (GKE) cluster for distributed reinforcement learning (RL) on [Cloud TPU](https://cloud.google.com/tpu/docs) using [Cluster Toolkit](https://docs.cloud.google.com/cluster-toolkit/docs/overview).

This blueprint provisions:

* Dedicated networking for the cluster, including a VPC network, subnet, and internal firewall rules.
* Dedicated IAM service accounts for nodes and workloads (via [Workload Identity](https://cloud.google.com/kubernetes-engine/docs/how-to/workload-identity)).
* A GKE cluster with [Pathways](https://docs.cloud.google.com/cluster-toolkit/docs/deploy/gke/pathways-overview) (Google's multi-host TPU runtime) enabled, a system node pool, and an autoscaled CPU node pool for orchestration and Pathways head pods.
* Separate TPU node pools for trainer and rollout workers (one node pool per slice) so each role scales independently.
* [Kueue](https://kueue.sigs.k8s.io/) and [JobSet](https://jobset.sigs.k8s.io/) pre-configured with queues, per-role admission quotas, and priority classes.
* Optional [Agent Sandbox](https://github.com/kubernetes-sigs/agent-sandbox) support for running isolated tool calls or untrusted code during agentic RL rollouts.

## Distributed RL architecture

Reinforcement learning (RL) improves a model iteratively by generating outputs (rollouts), scoring them, and updating model weights from that feedback. Distributed RL splits training, inference rollouts, and coordination into separate loops that run at different paces and resource ratios. Separating them onto dedicated node pools prevents roles from contending for chips and lets you scale each role independently.

* **Trainer (`trainer-pool`):** updates model weights from completed rollouts and stays dedicated to training steps.
* **Rollout workers (`rollout-pool-*`):** generate trajectories via inference in parallel.
* **Orchestrator and Pathways head (`cpu-np`):** coordinates the RL loop and hosts Pathways head pods when using Pathways. This pool autoscales from zero when idle.

For both TPU roles, each slice is provisioned as its own node pool (numbered when more than one slice is requested, for example `rollout-pool-0` and `rollout-pool-1`), so capacity scales independently.

> **Note:** Changing a role between one slice and several renames its node pool, which recreates it. Changing a topology so that the two roles start or stop matching also recreates the rollout pools. Make these changes when no jobs are running.

This blueprint uses [TPU 7x](https://docs.cloud.google.com/tpu/docs/tpu7x) (`tpu7x-standard-4t`) as an example. To use another TPU type, change the machine type and topology variables, and update `disk_type`, `enable_dranet`, and the placement policies in [`gke-rl-tpu.yaml`](gke-rl-tpu.yaml) to match the Cluster Toolkit example for that TPU, such as [`gke-tpu-v6e`](../gke-tpu-v6e/README.md) or [`gke-tpu-v5p`](../gke-tpu-v5p/README.md).

This blueprint is framework-agnostic; for example, it can back JAX-native RL post-training libraries such as [Tunix](https://github.com/google/tunix) ([documentation](https://tunix.readthedocs.io/)), which uses separate trainer and rollout engines for algorithms like PPO, GRPO, and async or multi-turn agentic RL.

## Before you begin

Before you start, make sure you have performed the following tasks:

1. Enable the required Google Cloud APIs:

    ```bash
    gcloud services enable \
      compute.googleapis.com \
      container.googleapis.com \
      iam.googleapis.com \
      storage.googleapis.com \
      --project=PROJECT_ID
    ```

2. [Install](https://cloud.google.com/sdk/docs/install) and [initialize](https://cloud.google.com/sdk/docs/initializing) the gcloud CLI.
3. Ensure that you have enough quota in your target region and zone for the TPU and CPU machine types you configure (for example, Cloud TPU 7x, N4, and N2D machine types).
4. Ensure that you have the following IAM roles:
   * `roles/editor`
   * `roles/container.clusterAdmin`
   * `roles/iam.serviceAccountAdmin`
   * `roles/resourcemanager.projectIamAdmin`

## Create a cluster using Cluster Toolkit

> **Note:** If you create more than one cluster in a project, set a unique `deployment_name` for each one.

1. [Launch Cloud Shell](https://cloud.google.com/shell/docs/launching-cloud-shell). You can use a different environment; however, we recommend Cloud Shell because the dependencies are pre-installed for Cluster Toolkit. Otherwise, follow the instructions to [install dependencies](https://cloud.google.com/cluster-toolkit/docs/setup/install-dependencies).
2. From the root of the [`cluster-toolkit`](https://github.com/GoogleCloudPlatform/cluster-toolkit) repository, build `./gcluster` (if not already built):

    ```bash
    test -x ./gcluster || make
    ```

3. Create a Cloud Storage bucket to store the Terraform deployment state:

    ```bash
    gcloud storage buckets create gs://BUCKET_NAME \
      --default-storage-class=STANDARD \
      --project=PROJECT_ID \
      --location=COMPUTE_REGION \
      --uniform-bucket-level-access \
      --public-access-prevention
    gcloud storage buckets update gs://BUCKET_NAME --versioning
    ```

   Replace `BUCKET_NAME` with the new bucket name, `PROJECT_ID` with your Google Cloud project ID, and `COMPUTE_REGION` with the cluster region.

4. In [`examples/gke-rl-tpu/gke-rl-tpu-deployment.yaml`](gke-rl-tpu-deployment.yaml), update the following variables in `terraform_backend_defaults` and `vars`:

   * `bucket`: the name of the Cloud Storage bucket you created in the previous step.
   * `project_id`: your Google Cloud project ID.
   * `deployment_name`: the unique deployment name, also used as the GKE cluster name.
   * `region`: the compute region for the cluster and networking resources (for example, `us-central1`).
   * `zone`: a compute zone in `region` for the TPU node pools (for example, `us-central1-c`).
   * `trainer_num_slices`: the number of independent TPU slices (node pools) for trainer workloads.
   * `rollout_num_slices`: the number of independent TPU slices (node pools) for rollout workloads.
   * `trainer_machine_type`: the machine type for trainer TPU nodes.
   * `rollout_machine_type`: the machine type for rollout TPU nodes.
   * `trainer_tpu_topology`: the physical chip arrangement (`XxYxZ`) for each trainer slice.
   * `rollout_tpu_topology`: the physical chip arrangement (`XxYxZ`) for each rollout slice.
   * `authorized_cidr`: the IP address range allowed to reach the GKE control plane (for example, `YOUR_IP_ADDRESS/32` or `0.0.0.0/0`). This range must include the IP address of the machine running `gcluster deploy` and `kubectl` (including Cloud Shell).
   * `user_namespace`: the Kubernetes namespace configured for Workload Identity and `user-queue`.

    > **Note:** For each TPU role, `static_node_count` per slice is automatically calculated from its machine type and TPU topology using `total_chips_in_topology / chips_per_machine`.

   Optional overrides (uncomment in `gke-rl-tpu-deployment.yaml` to change):

   * `trainer_reservation_affinity`, `rollout_reservation_affinity`: the TPU reservation for each role.
   * `trainer_spot`, `rollout_spot`: whether each role uses Spot capacity. A role can't use both Spot and a reservation. GKE can reclaim Spot nodes at any time.
   * `pathways_cpu_node_pool_machine_type`: the machine type for the autoscaled `cpu-np` pool. Pathways heads for large models can need more than 512 GB of memory.
   * `pathways_cpu_quota`: the Kueue CPU admission quota (in vCPUs) for `pathways-flavor`, not node sizing.
   * `pathways_memory_quota`: the Kueue memory admission quota for `pathways-flavor`, not node sizing.
   * `system_node_pool_machine_type`: the machine type for the GKE system node pool.

    > **Note:** Each Pathways head requires its own `cpu-np` node, so an RL orchestrator and a Pathways head cannot share a node. When setting `pathways_cpu_quota` and `pathways_memory_quota`, sum the combined CPU and memory pod requests of all heads and orchestrators you expect to run concurrently (not node sizing), and set the quotas above that total. If they are full, Kueue can assign a CPU pod from your own Kubernetes manifest to a TPU flavor, where it can stay pending or run on a TPU node. Kueue TPU quotas for `trainer-flavor` and `rollout-flavor` are calculated automatically from your slice count, machine type, and topology.

5. Generate [Application Default Credentials (ADC)](https://cloud.google.com/docs/authentication/provide-credentials-adc#google-idp):

    ```bash
    gcloud auth application-default login
    ```

6. Deploy the blueprint:

    ```bash
    ./gcluster deploy -d \
      examples/gke-rl-tpu/gke-rl-tpu-deployment.yaml \
      examples/gke-rl-tpu/gke-rl-tpu.yaml
    ```

   For advanced or module-level settings not exposed in `gke-rl-tpu-deployment.yaml`, edit [`examples/gke-rl-tpu/gke-rl-tpu.yaml`](gke-rl-tpu.yaml).

## Run workloads

Follow the instructions printed by `gcluster deploy` to configure `kubectl`, or target the deployment directly with `gcluster job submit`.

### Grant workload bucket access

For Pathways or checkpointing jobs, grant `roles/storage.objectUser` on a dedicated workload bucket (do not use the Terraform state bucket):

* Jobs running as the blueprint-created `workload-identity-k8s-sa` in `user_namespace` (for example, `gcluster job submit --service-account workload-identity-k8s-sa`) authenticate as `DEPLOYMENT_NAME-gke-wl-sa`.
* TPU jobs without `--service-account` run with `hostNetwork: true` and authenticate as `DEPLOYMENT_NAME-gke-np-sa`.
* Pathways jobs without `--service-account` need both: the Pathways head runs on `cpu-np` and authenticates as `DEPLOYMENT_NAME-gke-wl-sa`, and the TPU workers authenticate as `DEPLOYMENT_NAME-gke-np-sa`.
* CPU-only jobs, such as the orchestrator, need `--service-account workload-identity-k8s-sa` to access the bucket.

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

Target each role using `user-queue` (created in `user_namespace`) and its node selector so Kueue admits workloads to the intended `ResourceFlavor` (an unconstrained TPU job matches `trainer-flavor` first):

* **Kubernetes manifests:** set the label `kueue.x-k8s.io/queue-name: user-queue` and the matching `nodeSelector`. For a sample with one trainer job and one rollout job, see [`kueue-job-sample.yaml`](kueue-job-sample.yaml). If you changed `user_namespace`, set the same namespace on both jobs and also create the `default-netdev` `ResourceClaimTemplate` (`deviceClassName: netdev.google.com`, `allocationMode: All`) in that namespace, since `gke-node-pool` installs it only in `default`.
* **`gcluster job submit`:** pass `--queue user-queue` and `--node-constraint KEY=VALUE`. TPU 7x jobs also need `--topology`, for example `--topology 2x2x1`.

Role-to-label mapping:

* **Trainer:** `rl-role=trainer` → `trainer-pool` (`trainer-flavor`).
* **Rollout workers:** `rl-role=rollout` → `rollout-pool-*` (`rollout-flavor`).
* **Orchestrator and Pathways head:** `cloud.google.com/gke-nodepool=cpu-np` → `cpu-np` (`pathways-flavor`).

With `gcluster job submit --pathways`, `pathways-head` targets `cpu-np` automatically while `--node-constraint` pins TPU workers to either `trainer-pool` or `rollout-pool-*`. When `rollout_tpu_topology` matches `trainer_tpu_topology`, both pools automatically share a placement policy so multi-host `gcluster job submit` works without `--placement-policy`.

For all submission flags, Pathways options, and examples, see the [`gcluster job` guide](../../docs/gcluster_job_guide.md).

## Optional: Agent Sandbox

For agentic RL workloads that execute tool calls or untrusted code during rollouts, Agent Sandbox provides isolated execution alongside your rollout workers. It is disabled by default; set `enable_agent_sandbox: true` in `examples/gke-rl-tpu/gke-rl-tpu-deployment.yaml` to enable it:

* **Controller pool (`sandbox-controller`):** runs the Agent Sandbox controller and extensions on a single tainted CPU node (`workload=sandbox-controller:NoSchedule`).
* **Worker pool (`sandbox-np`):** runs sandbox pods on an autoscaled, tainted CPU node pool (`workload=sandbox:NoSchedule`) outside Kueue, in the same `zone` as your TPU node pools. Both pools use minimal GKE OAuth scopes (read-only storage plus logging, monitoring, and trace).
* **RBAC and network isolation:** applies [`sandbox-rbac.yaml.tftpl`](sandbox-rbac.yaml.tftpl) in `user_namespace`, binding workload RBAC permissions, creating a zero-privilege `sandbox-runner` service account (token automounting disabled), and restricting pods labeled `app: agent-sandbox-rl` to TCP port `8000` ingress and external/DNS egress (blocking private RFC 1918, metadata, and IPv6 local ranges).

Ensure your regional CPU quota covers the sandbox machine types you select.

Optional overrides (uncomment in `gke-rl-tpu-deployment.yaml` to change):

* `enable_agent_sandbox`: enables the Agent Sandbox node pools, controller, extensions, RBAC, and network policies.
* `agent_sandbox_version`: the Agent Sandbox release tag to install; must support `v1beta1` CRDs.
* `sandbox_controller_machine_type`: the machine type for `sandbox-controller`.
* `sandbox_controller_disk_type`: the boot disk type for `sandbox-controller`.
* `sandbox_worker_machine_type`: the machine type for the autoscaled `sandbox-np` pool.
* `sandbox_worker_disk_type`: the boot disk type for `sandbox-np`.
* `sandbox_worker_disk_size_gb`: the boot disk size in GB for each `sandbox-np` node.
* `sandbox_worker_min_nodes`: the minimum node count for the `sandbox-np` autoscaler.
* `sandbox_worker_max_nodes`: the maximum node count for the `sandbox-np` autoscaler.
* `sandbox_worker_max_pods_per_node`: the maximum pods scheduled on each `sandbox-np` node.

> **Note:** Match disk types to the machine family (`hyperdisk-balanced` for N4 and C4; `pd-balanced` or `pd-ssd` for N2, N2D, and E2).

## Clean up

To avoid recurring charges, delete the resources provisioned by Cluster Toolkit:

```bash
./gcluster destroy DEPLOYMENT_NAME
```

This command does not delete the Cloud Storage bucket created for Terraform state or any separate workload bucket; delete those manually when no longer needed.
