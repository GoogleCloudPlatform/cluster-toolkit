# GKE reinforcement learning blueprint for Cloud TPU

This blueprint creates a Google Kubernetes Engine (GKE) cluster for distributed reinforcement learning (RL) on [Cloud TPU 7x](https://cloud.google.com/tpu/docs) using [Cluster Toolkit](https://docs.cloud.google.com/cluster-toolkit/docs/overview). The trainer and rollout workers run on separate TPU node pools, each with its own quota, so they can run at the same time without competing for TPU chips.

The blueprint creates:

* A VPC network, and service accounts for the nodes and workloads.
* A GKE cluster with a system node pool and an autoscaled CPU node pool. For more information, see the [`gke-cluster`](../../modules/scheduler/gke-cluster/README.md) module.
* TPU node pools for the trainer and rollout workers, with one node pool per TPU slice. For more information, see the [`gke-node-pool`](../../modules/compute/gke-node-pool/README.md) module.
* [Kueue](https://kueue.sigs.k8s.io/) and [JobSet](https://jobset.sigs.k8s.io/), with a separate Kueue quota for each role. For more information, see the [`kubectl-apply`](../../modules/management/kubectl-apply/README.md) module.

## Node pools

| Role | Node pool | Node label | Default capacity |
| --- | --- | --- | --- |
| Trainer | `trainer-pool` | `rl-role: trainer` | 1 slice, 4 TPU chips |
| Rollout workers | `rollout-pool-0`, `rollout-pool-1` | `rl-role: rollout` | 2 slices, 8 TPU chips |
| Orchestrator and Pathways head | `cpu-np` | `cloud.google.com/gke-nodepool: cpu-np` | `n4-standard-64` nodes, autoscaled from 0 |

## Before you begin

1. Enable the required Google Cloud APIs:

    ```bash
    gcloud services enable compute.googleapis.com container.googleapis.com \
      iam.googleapis.com storage.googleapis.com --project=PROJECT_ID
    ```

2. Make sure that you have the following roles: `roles/editor`, `roles/container.clusterAdmin`, `roles/iam.serviceAccountAdmin` and `roles/resourcemanager.projectIamAdmin`.
3. Make sure that you have enough TPU 7x and N4 CPU quota in the region. The orchestrator and a Pathways head each need their own `cpu-np` node. To use a different machine type, set `pathways_cpu_node_pool_machine_type`.
4. [Set up Cluster Toolkit](https://docs.cloud.google.com/cluster-toolkit/docs/setup/configure-environment). Run the following commands from the Cluster Toolkit directory.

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

2. In [`gke-rl-tpu-deployment.yaml`](gke-rl-tpu-deployment.yaml), set the following values:
   * `bucket`: the name of the Cloud Storage bucket that you created.
   * `project_id`: your Google Cloud project ID.
   * `deployment_name`: a unique name for the deployment. This is also the cluster name.
   * `region` and `zone`: the location of the cluster and its TPU nodes.
   * `authorized_cidr`: the IP address range that can connect to the cluster. It must include the machine that runs `gcluster`.
   * `trainer_num_slices` and `rollout_num_slices`: the number of TPU slices for each role.
   * `trainer_tpu_topology` and `rollout_tpu_topology`: the topology of each slice.

3. Generate [Application Default Credentials](https://cloud.google.com/docs/authentication/provide-credentials-adc#google-idp):

    ```bash
    gcloud auth application-default login
    ```

4. Deploy the cluster:

    ```bash
    ./gcluster deploy -d \
      examples/gke-rl-tpu/gke-rl-tpu-deployment.yaml \
      examples/gke-rl-tpu/gke-rl-tpu.yaml
    ```

## Run workloads

Submit jobs to the `user-queue` queue, and use the node label of each role to select its node pool. For more information, see the [`gcluster job` guide](../../docs/gcluster_job_guide.md).

## Clean up

To avoid recurring charges, delete the resources that Cluster Toolkit created:

```bash
./gcluster destroy DEPLOYMENT_NAME
```

This command doesn't delete the Cloud Storage bucket that you created for the Terraform state. If you no longer need the bucket, delete it manually.
