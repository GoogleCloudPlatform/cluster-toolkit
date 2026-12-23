# GKE reinforcement learning blueprint for Cloud TPU

This blueprint creates a Google Kubernetes Engine (GKE) cluster for distributed reinforcement learning (RL) on Cloud TPU 7x using [Cluster Toolkit](https://docs.cloud.google.com/cluster-toolkit/docs/overview). Each RL role runs on its own node pool with its own Kueue quota, so training and rollout jobs run at the same time without competing for TPU chips.

The blueprint creates:

* A VPC with Cloud NAT and Private Google Access.
* Service accounts for the nodes and for workloads (Workload Identity).
* A GKE cluster with a system node pool and `cpu-np`, an autoscaled CPU node pool.
* One TPU 7x node pool per trainer slice and per rollout slice, each with a workload policy for its topology.
* JobSet, cert-manager and Kueue, with a queue that has a separate quota for each role.

The blueprint provisions infrastructure only. It doesn't deploy an RL framework, synchronize model weights, or create checkpoint storage.

## Architecture

| Role | Purpose | Node pool | Default capacity |
| --- | --- | --- | --- |
| Trainer | Updates the model weights | `trainer-pool` | 1 slice (`2x2x1`), 4 chips |
| Rollout workers | Generate samples with the current model | `rollout-pool-0`, `rollout-pool-1` | 2 slices (`2x2x1`), 8 chips in total |
| Orchestrator and Pathways head | Coordinate the RL loop and the trainer's TPU workers | `cpu-np` | `n4-standard-64` nodes, autoscaled from 0 |

Kueue assigns each job to one of three resource flavors, based on its node selector:

| Resource flavor | Node selector | Default quota |
| --- | --- | --- |
| `trainer-flavor` | `rl-role: trainer` | 4 TPU chips |
| `rollout-flavor` | `rl-role: rollout` | 8 TPU chips |
| `pathways-flavor` | `cloud.google.com/gke-nodepool: cpu-np` | 256 vCPUs and 1 TiB of memory |

TPU quotas are calculated from the number and topology of the slices. A job that exceeds its role's quota stays queued, even if another role has idle chips.

## Before you begin

1. Create or select a Google Cloud project with billing enabled, and enable these APIs:

    ```bash
    gcloud services enable compute.googleapis.com container.googleapis.com \
      iam.googleapis.com storage.googleapis.com --project=PROJECT_ID
    ```

2. Make sure that you have permission to create networks, GKE clusters, service accounts and IAM bindings. For example: `roles/editor`, `roles/container.clusterAdmin`, `roles/iam.serviceAccountAdmin` and `roles/resourcemanager.projectIamAdmin`.
3. Check your quota in the target region:
   * **TPU 7x:** 12 chips for the default configuration, on demand or in a reservation.
   * **CPU:** two `cpu-np` nodes to run the orchestrator and a Pathways head together. This is 128 N4 vCPUs with the default machine type. See [CPU node pool](#cpu-node-pool) to use a smaller one.
4. Install the [Cluster Toolkit dependencies](https://docs.cloud.google.com/cluster-toolkit/docs/setup/install-dependencies) and [set up Cluster Toolkit](https://docs.cloud.google.com/cluster-toolkit/docs/setup/configure-environment). Run the commands in this guide from the root of the Cluster Toolkit directory.

## Create the cluster

1. Update the `vars` section of [`gke-rl-tpu-deployment.yaml`](gke-rl-tpu-deployment.yaml):

    ```yaml
    vars:
      project_id: PROJECT_ID
      deployment_name: DEPLOYMENT_NAME   # also the cluster name
      region: COMPUTE_REGION
      zone: ZONE                         # a zone with TPU 7x capacity
      authorized_cidr: IP_ADDRESS/32     # must include the machine running gcluster
      trainer_num_slices: 1
      trainer_tpu_topology: 2x2x1
      rollout_num_slices: 2
      rollout_tpu_topology: 2x2x1
    ```

    TPU node pools use on-demand capacity by default. To use a reservation, see [Reservations](#reservations).

2. Generate [Application Default Credentials](https://cloud.google.com/docs/authentication/provide-credentials-adc#google-idp) and deploy the cluster:

    ```bash
    gcloud auth application-default login
    ./gcluster deploy -d \
      examples/gke-rl-tpu/gke-rl-tpu-deployment.yaml \
      examples/gke-rl-tpu/gke-rl-tpu.yaml
    ```

    When prompted, review the proposed changes and select **(A)pply**.

The TPU nodes are static and incur charges until you delete the cluster, even when no jobs are running.

## Verify the cluster

1. Get credentials for the cluster:

    ```bash
    gcloud container clusters get-credentials DEPLOYMENT_NAME \
      --location=COMPUTE_REGION --project=PROJECT_ID
    ```

2. Check that the TPU nodes are `Ready` and have the expected role:

    ```bash
    kubectl get nodes -L cloud.google.com/gke-nodepool,rl-role,cloud.google.com/gke-tpu-topology
    ```

    The default configuration shows one `trainer` node and two `rollout` nodes. `cpu-np` has no nodes until a job needs one.

3. Check that the queue is active:

    ```bash
    kubectl get localqueue user-queue
    kubectl describe clusterqueue cluster-queue
    ```

## Run workloads

Submit each role as a separate job with [`gcluster job submit`](../../docs/gcluster_job_guide.md). The `--node-constraint` flag selects the role's node pool and quota.

First, set the options that all jobs share:

```bash
COMMON=(--project PROJECT_ID --cluster DEPLOYMENT_NAME --location COMPUTE_REGION
  --gke-namespace default --queue user-queue)
TPU=(--compute-type tpu7x --topology 2x2x1 --num-slices 1)
```

### Rollout workers

Submit one job per rollout worker. The following example prints the number of TPU devices:

```bash
./gcluster job submit "${COMMON[@]}" "${TPU[@]}" \
  --name rollout-0 \
  --node-constraint rl-role=rollout \
  --gke-disable-parallel-containers \
  --image us-docker.pkg.dev/cloud-tpu-images/jax-ai-image/tpu:jax0.8.2-rev1 \
  --command 'python3 -c "import jax; print(jax.device_count())"'
```

The output is `8`, because JAX reports two devices for each of the four chips.

By default, `gcluster` splits a TPU 7x node between two containers with two chips each. `--gke-disable-parallel-containers` gives one container all four chips.

### Orchestrator

```bash
./gcluster job submit "${COMMON[@]}" \
  --name orchestrator \
  --compute-type n4-standard-64 --cpu 2 --memory 4Gi \
  --node-constraint cloud.google.com/gke-nodepool=cpu-np \
  --image ORCHESTRATOR_IMAGE \
  --command 'ORCHESTRATOR_COMMAND'
```

Set `--compute-type` to the machine type of `cpu-np`.

### Trainer with Pathways

Pathways runs a head pod on `cpu-np` and worker pods on `trainer-pool`. It needs a Cloud Storage location for temporary files:

```bash
./gcluster job submit "${COMMON[@]}" "${TPU[@]}" \
  --name trainer \
  --node-constraint rl-role=trainer \
  --pathways \
  --pathways-head-np cpu-np \
  --pathways-gcs-location gs://BUCKET_NAME/pathways \
  --image TRAINER_IMAGE \
  --command 'TRAINER_COMMAND'
```

Before you submit the job, create the bucket and grant `roles/storage.objectAdmin` on it to both service accounts:

* `DEPLOYMENT_NAME-gke-wl-sa@PROJECT_ID.iam.gserviceaccount.com`, used by the `cpu-np` nodes
* `DEPLOYMENT_NAME-gke-np-sa@PROJECT_ID.iam.gserviceaccount.com`, used by the TPU nodes

### Kubernetes manifests

To submit a Job or JobSet directly, add the label `kueue.x-k8s.io/queue-name: user-queue` to it and set the node selector on its pods:

```yaml
nodeSelector:
  rl-role: trainer   # or rollout
  cloud.google.com/gke-tpu-accelerator: tpu7x
  cloud.google.com/gke-tpu-topology: 2x2x1
```

Always set `rl-role`. Both TPU flavors use the same hardware, so a job without it can use the wrong role's quota. For a complete TPU 7x manifest, see the [sample Kueue job](../gke-tpu-7x/kueue-job-sample.yaml).

## Configuration

### TPU slices

`trainer_num_slices` and `rollout_num_slices` set the number of independent slices for each role, with one node pool per slice. `trainer_tpu_topology` and `rollout_tpu_topology` set the size of each slice. The node count and Kueue quota are calculated from these values. For more information, see [Node Count Calculation](../gke-tpu-7x/README.md#node-count-calculation).

### Reservations

To use a specific reservation, set the affinity for one or both roles in the deployment file:

```yaml
trainer_reservation_affinity:
  consume_reservation_type: SPECIFIC_RESERVATION
  specific_reservations:
  - name: RESERVATION_NAME
    project: RESERVATION_PROJECT_ID   # only for a shared reservation
```

Use `rollout_reservation_affinity` for the rollout pools. For more options, see [Using GCE Reservations](../../modules/compute/gke-node-pool/README.md#using-gce-reservations).

### CPU node pool

`cpu-np` scales up when a CPU pod needs a node. A Pathways head doesn't share a node with pods from other JobSets, so the orchestrator and each Pathways head need their own node.

To reduce the CPU quota that you need, set a smaller machine type:

```yaml
pathways_cpu_node_pool_machine_type: n4-standard-16
```

A Pathways head requests 12 vCPUs and 48 GiB of memory by default. Large models can need more memory on the head.

`pathways_cpu_quota` and `pathways_memory_quota` limit the total CPU and memory that Kueue admits on this node pool. Set them to at least the sum of the requests that you want to run at the same time.

## Troubleshooting

| Symptom | Cause and solution |
| --- | --- |
| A CPU pod stays `Pending`, and its events show `GCE quota exceeded` | The region doesn't have enough quota for the `cpu-np` machine type. Request more quota or change `pathways_cpu_node_pool_machine_type`. |
| A TPU job stays suspended | The role's quota is in use. Check it with `kubectl describe clusterqueue cluster-queue`. |
| Pathways fails to write to Cloud Storage | One of the service accounts doesn't have write access to the bucket. See [Trainer with Pathways](#trainer-with-pathways). |

## Known limitations

* All TPU node pools use TPU 7x.
* Slices are static. The blueprint doesn't configure Spot VMs, DWS Flex Start or dynamic slicing.
* The blueprint doesn't install a sandbox controller to run code that a model generates.

## Clean up

To avoid recurring charges, delete the resources that Cluster Toolkit created:

```bash
./gcluster destroy DEPLOYMENT_NAME
```

Cloud Storage buckets that you created separately aren't deleted.
