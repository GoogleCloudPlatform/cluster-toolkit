# Distributed reinforcement learning on GKE with TPU 7x

[This blueprint](gke-rl-tpu.yaml) prepares one GKE cluster for a trainer that
updates model weights and rollout workers that generate samples in parallel.
It installs JobSet, Kueue and cert-manager. It does **not** start the RL
application, create JobSets or install Agent Sandbox.

A math task can score answers directly. For a coding task, each generated
solution may need a fresh isolated environment to run commands and tests.
A sandbox controller assigns an environment on a worker, keeps it available
through the episode and releases it afterward. That controller and its worker
pool are a separate setup, not part of the rollout TPU pools.

## Example capacity

| Role | Node pool | Default capacity |
| --- | --- | --- |
| Trainer | `trainer-pool` | 1 slice, 1 VM, 4 TPU chips |
| Rollouts | `rollout-pool` (one pool per slice) | 2 slices, 2 VMs, 8 TPU chips total |
| Orchestrator and Pathways heads | Shared `cpu-np` | 0–100 `n4-standard-64` nodes, autoscaled |
| GKE system components | Separate system pool | 2–150 `n2d-standard-8` nodes, autoscaled |

Each `2x2x1` slice uses one `tpu7x-standard-4t` VM. The three static slices
use **12 chips** and incur charges even when idle. One possible layout is a
CPU orchestrator, one Pathways trainer JobSet (one CPU head and one TPU worker
at this scale) and two ordinary vLLM rollout JobSets (one TPU worker each,
without Pathways heads). Two rollouts provide concurrent capacity, not a retry
count. CPU pod counts do not imply a fixed number of CPU VMs.

## Configure and validate

From the repository root, copy [the sample settings](gke-rl-tpu-deployment.yaml)
to a local `deployment.yaml`. Replace the example project, region, zone and
control-plane CIDR with your project, a zone with TPU 7x capacity in that region,
and your deployment host's public IP followed by `/32`. Set a unique deployment
name. See the [TPU 7x prerequisites](README.md).

```sh
./gcluster explain examples/gke-tpu-7x/gke-rl-tpu.yaml
./gcluster expand examples/gke-tpu-7x/gke-rl-tpu.yaml -d deployment.yaml -o expanded.yaml
```

Expansion validates the configuration without provisioning resources. This
example defaults to on-demand capacity (`NO_RESERVATION`) for both TPU roles.
To target a specific reservation, uncomment `trainer_reservation_affinity`,
`rollout_reservation_affinity` or both in your local settings and replace the
example names. If both roles use the same reservation, confirm it can place
all three default slices independently in the selected zone. Free chip count
alone does not guarantee compatible placement. For a shared reservation, set
`project` alongside `name` to identify the [owner project](../../modules/compute/gke-node-pool/README.md#using-gce-reservations).
This example does not use Spot, Flex Start or dynamic slicing.

Set `trainer_num_slices` and `rollout_num_slices` independently to positive
integers. Each role has its own placement policy and `*_tpu_topology`. Keep
both machine types on TPU 7x. The [Kueue template](kueue-configuration-rl.yaml.tftpl)
accounts for each role separately: total static nodes across its slices × chips
per node.

The CPU pool inherits the [GKE cluster module's autoscaling bounds](../../modules/scheduler/gke-cluster/README.md).
It starts empty and adds a node when a CPU pod needs one.

**Plan for at least two CPU nodes.** A Pathways head submitted with
`gcluster job submit` doesn't share a node with pods from other JobSets, so the
orchestrator and the head each need their own. Two default `n4-standard-64`
nodes use 128 vCPUs of N4 quota. Check that quota in your region before you
deploy: without it, CPU pods stay `Pending` with a `GCE quota exceeded` event
while the TPU pools look healthy. For small tests, set
`pathways_cpu_node_pool_machine_type` to a smaller type such as
`n4-standard-16`. Each node must fit the head's baseline request of 12 vCPUs
and 48 GiB.

The separate Kueue budgets of **256 CPUs and 1 TiB** are illustrative, not
measured requirements or reserved capacity. To set `pathways_cpu_quota` and
`pathways_memory_quota`, add up the CPU and memory requests of all queued
CPU-only pods that should run concurrently, including sidecars. For example,
one head requesting 16 CPUs and 64 GiB plus one orchestrator requesting 4 CPUs
and 16 GiB needs at least `"20"` and `"80Gi"`. Check that each pod fits on a
node after GKE and system overhead.

## Place workloads explicitly

Set `kueue.x-k8s.io/queue-name: user-queue` on each queued Job or JobSet in
`user_namespace` (default `default`). Set **pod** `spec.nodeSelector` separately
for each role. A JobSet name or a pod metadata label does not select a pool.

- CPU orchestrator and Pathways heads: `cloud.google.com/gke-nodepool: cpu-np`.
  Request CPU and memory, not TPU chips.
- TPU workers: use the selector below for training; change `rl-role` to
  `rollout` for generation. Match the configured topology. Both flavors use
  the same hardware by default, so omitting the role can consume the wrong quota.

```yaml
nodeSelector:
  rl-role: trainer
  cloud.google.com/gke-tpu-accelerator: tpu7x
  cloud.google.com/gke-tpu-topology: 2x2x1
```

For the default shape, request and limit `google.com/tpu: "4"` per worker.
Use the `default-netdev` network claim as in the [worker example](kueue-job-sample.yaml),
adding the role selector above. For multi-host slices, also ensure each slice's
workers land on the same node pool; the role label alone does not identify an
individual slice. Check that your launcher can express these constraints.

For shared checkpoints, point the application at an existing Cloud Storage
prefix such as `gs://YOUR_BUCKET/checkpoints/RUN_ID/`. Grant bucket-scoped
access to the workload identities that need it (write for the trainer, read for
rollouts). The blueprint does not create a checkpoint bucket or synchronize weights.
