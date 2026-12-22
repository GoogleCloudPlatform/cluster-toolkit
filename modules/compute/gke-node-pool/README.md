## Description

This module creates a Google Kubernetes Engine
([GKE](https://cloud.google.com/kubernetes-engine)) node pool.

> **_NOTE:_** This is an experimental module and the functionality and
> documentation will likely be updated in the near future. This module has only
> been tested in limited capacity.

### Example

The following example creates a GKE node group.

```yaml
  - id: compute_pool
    source: modules/compute/gke-node-pool
    use: [gke_cluster]
```

Also see a full [GKE example blueprint](../../../examples/hpc-gke.yaml).

### Taints and Tolerations

Custom node taints can be configured on node pools created with this module
using the `taints` setting (which defaults to `[]`). See
[docs](https://cloud.google.com/kubernetes-engine/docs/how-to/node-taints) for
more info.

### Local SSD Storage
GKE offers two options for managing locally attached SSDs.

The first, and recommended, option is for GKE to manage the ephemeral storage
space on the node, which will then be automatically attached to pods which
request an `emptyDir` volume. This can be accomplished using the
[`local_ssd_count_ephemeral_storage`] variable.

The second, more complex, option is for GCP to attach these nodes as raw block
storage. In this case, the cluster administrator is responsible for software
RAID settings, partitioning, formatting and mounting these disks on the host
OS.  Still, this may be desired behavior in use cases which aren't supported
by an `emptyDir` volume (for example, a `ReadOnlyMany` or `ReadWriteMany` PV).
This can be accomplished using the [`local_ssd_count_nvme_block`] variable.

The [`local_ssd_count_ephemeral_storage`] and [`local_ssd_count_nvme_block`]
variables are mutually exclusive and cannot be mixed together.

Also, the number of SSDs which can be attached to a node depends on the
[machine type](https://cloud.google.com/compute/docs/disks#local_ssd_machine_type_restrictions).

See [docs](https://cloud.google.com/kubernetes-engine/docs/how-to/persistent-volumes/local-ssd)
for more info.

[`local_ssd_count_ephemeral_storage`]: #input\_local\_ssd\_count\_ephemeral\_storage
[`local_ssd_count_nvme_block`]: #input\_local\_ssd\_count\_nvme\_block

### Considerations with GPUs

When a GPU is attached to a node an additional taint is automatically added:
`nvidia.com/gpu=present:NoSchedule`. For jobs to get placed on these nodes, the
equivalent toleration is required. The `gke-job-template` module will
automatically apply this toleration when using a node pool with GPUs.

Nvidia GPU drivers must be installed.  The recommended approach for GKE to install
GPU drivers is by applying a DaemonSet to the cluster. See
[these instructions](https://cloud.google.com/kubernetes-engine/docs/how-to/gpus#cos).

However, in some cases it may be desired to compile a different driver (such as
a desire to install a newer version, compatibility with the
[Nvidia GPU-operator](https://github.com/NVIDIA/gpu-operator) or other
use-cases). In this case, ensure that you turn off the
[enable_secure_boot](#input\_enable\_secure\_boot) option to allow unsigned
kernel modules to be loaded.

#### Maximize GPU network bandwidth with GPUDirect and multi-networking
For A3 Series machines to achieve optimal performance , GKE provide two networking stacks for remote direct memory access (RDMA):

- A3 High machine types (a3-highgpu-8g): utilize GPUDirect-TCPX to reduce the overhead required to transfer packet payloads to and from GPUs, which significantly improves throughput at scale compared to GPUs that don't use GPUDirect.
- A3 Mega machine types (a3-megagpu-8g): utilize GPUDirect-TCPXO to improve GPU to GPU communication, and further improves GPU to VM communication.

To achieve this, when creating nodepools with A3 Series machine type, pass in a multivpc module to the gke-node-pool module, and the gke-node-pool module would detect the eligible machine type and enable GPUDirect for it. More specifically, the below components will be installed in the nodepool for enabling GPUDirect.

- Install NCCL plugin for GPUDirect [TCPX](https://github.com/GoogleCloudPlatform/container-engine-accelerators/tree/master/gpudirect-tcpx) or [TCPXO](https://github.com/GoogleCloudPlatform/container-engine-accelerators/tree/master/gpudirect-tcpxo)
- Install [NRI](https://github.com/GoogleCloudPlatform/container-engine-accelerators/tree/master/nri_device_injector) device injector plugin
- Provide support for injecting GPUDirect required components(annotations, volumes, rxdm sidecar etc.) into the user workload in the form of Kubernetes Job.
  - Provide sample workload to showcase how it will be updated with the required components injected, and how it can be deployed.
  - Allow user to use the provided script to update their own workload and deploy.

The GPUDirect support included in the Cluster Toolkit aims to automate the [GPUDirect User Guide](https://cloud.google.com/kubernetes-engine/docs/how-to/gpu-bandwidth-gpudirect-tcpx#install-gpudirect-tcpx-nccl) and provide better usability.

> **_NOTE:_** You must [enable multi networking](https://cloud.google.com/kubernetes-engine/docs/how-to/setup-multinetwork-support-for-pods#create-a-gke-cluster) feature when creating the GKE cluster. When gke-cluster depends on multivpc (with the use keyword), multi networking will be automatically enabled on the cluster creation.
> When gke-cluster or pre-existing-gke-cluster  depends on multivpc (with the use keyword), the [network objects](https://cloud.google.com/kubernetes-engine/docs/how-to/gpu-bandwidth-gpudirect-tcpx#create-gke-environment) required for multi networking will be created on the cluster.

### GPUs Examples

There are several ways to add GPUs to a GKE node pool. See
[docs](https://cloud.google.com/compute/docs/gpus) for more info on GPUs.

The following is a node pool that uses `a2`, `a3` or `g2` machine types which has a
fixed number of attached GPUs, let's call these machine types as "pre-defined gpu machine families":

```yaml
  - id: simple-a2-pool
    source: modules/compute/gke-node-pool
    use: [gke_cluster]
    settings:
      machine_type: a2-highgpu-1g
```

> **Note**: It is not necessary to define the [`guest_accelerator`] setting when
> using pre-defined gpu machine families as information about GPUs, such as type, count and
> `gpu_driver_installation_config`, is automatically inferred from the machine type.
> `guest_accelerator` block is specified, optional fields such as `gpu_partition_size` need to be specified only if they have
> non-default values.

The following scenarios require the [`guest_accelerator`] block is specified:

- To partition an A100 GPU into multiple GPUs on an A2 family machine.
- To specify a time sharing configuration on a GPUs.
- To attach a GPU to an N1 family machine.

The following is an example of
[partitioning](https://cloud.google.com/kubernetes-engine/docs/how-to/gpus-multi)
an A100 GPU:

> **Note**: In the following example, `type`, `count` and `gpu_driver_installation_config` are picked up automatically.

```yaml
  - id: multi-instance-gpu-pool
    source: modules/compute/gke-node-pool
    use: [gke_cluster]
    settings:
      machine_type: a2-highgpu-1g
      guest_accelerator:
      - gpu_partition_size: 1g.5gb
```

[`guest_accelerator`]: https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/container_cluster#nested_guest_accelerator

The following is an example of
[GPU time sharing](https://cloud.google.com/kubernetes-engine/docs/concepts/timesharing-gpus)
(with partitioned GPUs):

```yaml
  - id: time-sharing-gpu-pool
    source: modules/compute/gke-node-pool
    use: [gke_cluster]
    settings:
      machine_type: a2-highgpu-1g
      guest_accelerator:
      - gpu_partition_size: 1g.5gb
        gpu_sharing_config:
          gpu_sharing_strategy: TIME_SHARING
          max_shared_clients_per_gpu: 3
```

Following is an example of using a GPU attached to an `n1` machine:

```yaml
  - id: t4-pool
    source: modules/compute/gke-node-pool
    use: [gke_cluster]
    settings:
      machine_type: n1-standard-16
      guest_accelerator:
      - type: nvidia-tesla-t4
        count: 2
```

The following is an example of using a GPU (with sharing config) attached to an `n1` machine:

```yaml
  - id: n1-t4-pool
    source: modules/compute/gke-node-pool
    use: [gke_cluster]
    settings:
      name: n1-t4-pool
      machine_type: n1-standard-1
      guest_accelerator:
      - type: nvidia-tesla-t4
        count: 2
        gpu_driver_installation_config:
          gpu_driver_version: "LATEST"
        gpu_sharing_config:
          max_shared_clients_per_gpu: 2
          gpu_sharing_strategy: "TIME_SHARING"
```

Finally, the following is adding multivpc to a node pool:

```yaml
  - id: network
    source: modules/network/vpc
    settings:
      subnetwork_name: gke-subnet
      secondary_ranges:
        gke-subnet:
        - range_name: pods
          ip_cidr_range: 10.4.0.0/14
        - range_name: services
          ip_cidr_range: 10.0.32.0/20

  - id: multinetwork
    source: modules/network/multivpc
    settings:
      network_name_prefix: multivpc-net
      network_count: 8
      global_ip_address_range: 172.16.0.0/12
      subnetwork_cidr_suffix: 16

  - id: gke-cluster
    source: modules/scheduler/gke-cluster
    use: [network, multinetwork]

  - id: a3-megagpu_pool
    source: modules/compute/gke-node-pool
    use: [gke-cluster, multinetwork]
    settings:
      machine_type: a3-megagpu-8g
```

## Using GCE Reservations
You can reserve Google Compute Engine instances in a specific zone to ensure resources are available for their workloads when needed. For more details on how to manage reservations, see [Reserving Compute Engine zonal resources](https://cloud.google.com/compute/docs/instances/reserving-zonal-resources).

After creating a reservation, you can consume the reserved GCE VM instances in GKE. GKE clusters deployed using Cluster Toolkit support the same consumption modes as Compute Engine: NO_RESERVATION(default), ANY_RESERVATION, SPECIFIC_RESERVATION.

This can be accomplished using [`reservation_affinity`](https://github.com/GoogleCloudPlatform/cluster-toolkit/blob/main/modules/compute/gke-node-pool/README.md#input_reservation_affinity).

```yaml
# Target any reservation
reservation_affinity:
  consume_reservation_type: ANY_RESERVATION

# Target a specific reservation
reservation_affinity:
  consume_reservation_type: SPECIFIC_RESERVATION
  specific_reservations:
  - name: specific-reservation-1
```

The following requirements need to be satisfied for the node pool nodes to be able to use a specific reservation:
1. A reservation with the name must exist in the specified project(`var.project_id`) and one of the specified zones(`var.zones`).
2. Its consumption type must be `specific`.
3. Its GCE VM Properties must match with those of the Node Pool; Machine type, Accelerators (GPU Type and count), Local SSD disk type and count.

If you want to utilise a shared reservation, the owner project of the shared reservation needs to be explicitly specified like the following. Note that a shared reservation can be used by the project that hosts the reservation (owner project) and by the projects the reservation is shared with (consumer projects). See how to [create and use a shared reservation](https://cloud.google.com/compute/docs/instances/reservations-shared). Note that the shared reservation must be a specific reservation.

```yaml
reservation_affinity:
  consume_reservation_type: SPECIFIC_RESERVATION
  specific_reservations:
  - name: specific-reservation-shared
    project: shared_reservation_owner_project_id
```

### Target a future reservation OR reservations that are not fulfilled yet
To create a GKE nodepool with a future reservation or reservations that are not fulfilled yet, set the `is_reservation_active` input variable to `false`. Note that to use this variable, these input variables should not be set or be set to 0 or null: `static_node_count`, `autoscaling_min_node_count`, `autoscaling_max_node_count` and `initial_node_count`.

```yaml
is_reservation_active: false
reservation_affinity:
  consume_reservation_type: SPECIFIC_RESERVATION
  specific_reservations:
  - name: future_or_placeholder_reservation_name
```

Once the future reservation is active or the reservation is fulfilled, set the `is_reservation_active` input variable to `true`. Also set the node count information with either the `static_node_count` to define the required number of static nodes, or the `autoscaling_min_node_count` and `autoscaling_max_node_count` to use node scaling. Remember to use the `-w` flag in the `gcluster deploy` command and DO NOT change the `deployment_name` variable.

### One node pool per reservation sub-block

Some dense reservations (for example A4X) are divided into blocks and sub-blocks. Sub-block pinning needs such a reservation. One module block can create `num_node_pools` node pools, each pinned to its own sub-block. The sub-block of each pool comes from a map, `reservation_subblocks`, on the reservation in `reservation_affinity.specific_reservations[0]`. Each node pool is named `{name}-{key}`. All node pools share the other settings, including `static_node_count` and `placement_policy`.

**Standard setup.** The blueprint refers to a deployment variable, and the deployment file holds the map:

```yaml
# blueprint.yaml
vars:
  reservation_subblocks: {}            # the map itself lives in deployment.yaml

deployment_groups:
- group: primary
  modules:
  - id: gpu-sb
    source: modules/compute/gke-node-pool
    use: [gke_cluster]
    settings:
      name: gpu-sb                     # 8 characters or less keeps names short (see below)
      machine_type: a4x-highgpu-4g
      zones: [us-central1-a]           # exactly one zone
      num_node_pools: 3                # one node pool per sub-block
      static_node_count: 18
      reservation_affinity:
        consume_reservation_type: SPECIFIC_RESERVATION
        specific_reservations:
        - name: my-res                 # bare reservation name
          pin_to_subblocks: true       # gcluster proposes and saves the map
          reservation_subblocks: $(vars.reservation_subblocks)
```

With `pin_to_subblocks: true`, `gcluster create` and `gcluster deploy` compare the map with `num_node_pools`:

| Map | What gcluster does |
|---|---|
| Has `num_node_pools` entries | Uses it as is, without a prompt. It also checks (read-only) that the saved sub-blocks still exist: a missing one gives a warning and a "continue?" prompt, an unhealthy or `DEGRADED` one a warning. |
| Empty | Lists the reservation's sub-blocks and proposes the `num_node_pools` free ones (no hosts in use): `HEALTHY` ones with the lowest keys first, then `DEGRADED` ones, each with a warning |
| Fewer entries than `num_node_pools` | Keeps all entries and proposes free sub-blocks for the rest, in the same order |
| More entries than `num_node_pools` | Proposes dropping the entries with the highest keys (their node pools are deleted) |

A `DEGRADED` sub-block has some unhealthy hosts, so its node pool may get fewer nodes than `static_node_count`. Sub-blocks that are not `READY`, or whose health is neither `HEALTHY` nor `DEGRADED`, are never proposed.

gcluster prints the proposed sub-block map as YAML (new entries marked `# new`) and asks before saving it to the deployment file (or to the blueprint's `vars:` if there is no deployment file). It keeps a timestamped backup and prints the diff. Answering no stops without changes. `gcluster deploy --auto-approve` approves; without a terminal, `gcluster create` stops with the proposed YAML. `gcluster expand` never prompts or edits files.

Keys use the format `BB-SSSS` (block number, sub-block number), so `my-res-block-0002-subblock-0001` gets key `02-0001` and node pool `gpu-sb-02-0001`. Sub-blocks already in another pinned module's map are never proposed again, and the same sub-block in two maps is an error.

If the blueprint has `pin_to_subblocks: true` but no `reservation_subblocks` setting, gcluster stops and prints the two lines to add. gcluster only updates a map that comes from a variable; a map written directly in the blueprint must be edited by hand. `num_node_pools` must equal the number of map entries.

**Explicit mode.** With `pin_to_subblocks` unset or `false`, gcluster doesn't touch the map, and the user maintains it, with any keys (for example `"0001"` to keep existing node pool names). The node pools are the same as with pinning on, so pinning can be turned on later without changes. The map can be inline or in a deployment variable:

```yaml
      num_node_pools: 2
      reservation_affinity:
        consume_reservation_type: SPECIFIC_RESERVATION
        specific_reservations:
        - name: my-res
          reservation_subblocks:
            "01-0001": my-res/reservationBlocks/my-res-block-0001/reservationSubBlocks/my-res-block-0001-subblock-0001
            "01-0002": my-res/reservationBlocks/my-res-block-0001/reservationSubBlocks/my-res-block-0001-subblock-0002
```

These commands print the reservation's sub-block map in the accepted format (requires the permissions below):

```shell
RES=my-res ZONE=us-central1-b PROJECT=owner-proj
echo "# Sub-block map for $RES: paste under vars: in the deployment file"
echo "reservation_subblocks:"
for B in $(gcloud compute reservations blocks list "$RES" --zone="$ZONE" --project="$PROJECT" --format="value(name)"); do
  gcloud compute reservations sub-blocks list "$RES" --block-name="$B" --zone="$ZONE" --project="$PROJECT" --format="value(name)" |
  while read -r SB; do
    printf '  "%02d-%04d": %s/reservationBlocks/%s/reservationSubBlocks/%s\n' "$((10#${B##*-}))" "$((10#${SB##*-}))" "$RES" "$B" "$SB"
  done
done
```

Example output:

```yaml
# Sub-block map for my-res: paste under vars: in the deployment file
reservation_subblocks:
  "01-0001": my-res/reservationBlocks/my-res-block-0001/reservationSubBlocks/my-res-block-0001-subblock-0001
  "01-0002": my-res/reservationBlocks/my-res-block-0001/reservationSubBlocks/my-res-block-0001-subblock-0002
```

Keep only as many entries as `num_node_pools`.

Shared reservations and permissions: gcluster looks up the reservation in `specific_reservations[0].project` if it is set (a reservation shared from another project), otherwise in `project_id`. Listing sub-blocks requires `compute.reservationBlocks.list` and `compute.reservationSubBlocks.list` on that project, for example through `roles/compute.viewer`. For a shared reservation, being able to consume it from your project is not enough. The permissions are only needed when gcluster has to propose sub-blocks; a complete map works without them. If they are missing at that point, gcluster stops and asks you to add the entries to the map yourself, for example with the output of the commands above from someone who can list the reservation.

Requirements: `SPECIFIC_RESERVATION`, a single entry in `specific_reservations` whose `name` is the bare reservation name that every sub-block path starts with, `num_node_pools` equal to the number of map entries, exactly one zone in `zones`, `num_slices` left at 1, and a non-TPU machine type.

If `num_node_pools` is set through a deployment variable of that name, gcluster also passes it to other modules with that input, such as other gke-node-pool modules that don't set it themselves.

Node pool names (`{name}-{key}`) longer than 16 characters give a warning on every plan. With a long cluster name, GKE shortens node pool names in VM, node and instance template names, so pools can look alike there and the `instance_templates` output can be wrong. Node pools are still created and pinned correctly.

Each node pool is identified by its key, so changes to the map only affect the entries that change:
- Adding an entry, in any position, creates only that node pool.
- Removing an entry deletes only that node pool.
- Changing an entry's sub-block path recreates only that node pool.

The `node_pool_count`, `total_static_node_count` and `total_static_gpu_count` outputs report totals across all node pools created by the module, for example to size Kueue quotas. `static_gpu_count` and `node_count_static` report values for a single node pool.

## Day-2 Lifecycle Ignore Guardrails & Overrides

This module defines defensive `lifecycle.ignore_changes` to prevent destructive node pool recreations on Day-2:
- `node_config[0].labels`: Ignored by default to prevent Terraform from reverting Day-2 labels applied outside Terraform.
- `node_config[0].resource_labels`: Ignored to prevent node pool replacement when blueprint/metadata labels change.
- `initial_node_count`: Ignored so autoscaling changes do not conflict with initial sizing.
- `node_config[0].ephemeral_storage_local_ssd_config`, `node_config[0].local_nvme_ssd_block_config`, `placement_policy[0].type`: Guarded against destructive drift.
- `best_effort_provisioning`, `network_config[0].accelerator_network_profile`: Creation-only ForceNew fields guarded so default or config changes never recreate existing node pools.

### Customization Recipes (`reconfigure_ignores`)

To customize what is ignored on Day-2, use `reconfigure_ignores` in your blueprint:

```yaml
  - id: compute_pool
    source: modules/compute/gke-node-pool
    use: [gke_cluster]
    reconfigure_ignores:
      google_container_node_pool:
      # 1. Prevent node pool downgrade after GKE minor auto-upgrade:
      - version
      # 2. Allow Day-2 node label updates to take effect in-place:
      - "-node_config[0].labels"
```

- **Add to ignores (`attr`):** Prevents unwanted node pool downgrades (e.g. `version`) or destructive drift after GKE auto-upgrades.
- **Subtract from ignores (`-attr`):** Un-ignores a field (like `"-node_config[0].labels"`) so changes in `vars:` or `deployment.yaml` take effect in-place.

> **Note:** When `enable_dranet: true`, the module declares both the DRANET enablement label (`cloud.google.com/gke-networking-dra-driver: "true"`) and the server-added accelerator network profile label (`gke.networks.io/accelerator-network-profile`, matching the effective `accelerator_network_profile` value such as `"auto"` or `"auto-share"`). Un-ignoring `node_config[0].labels` then will not cause Terraform to remove either label on Day-2. If you un-ignore `node_config[0].labels` on a pre-existing pool that was created with `"auto"` on a machine type that now defaults to `"auto-share"`, explicitly set `accelerator_network_profile: "auto"` to match the existing pool's label; omitting it will update the label from `"auto"` to `"auto-share"` (leaving the label mismatched with the pool's actual networking, rather than recreating the pool).

### Preserving External Node Count Resizes (`ignore_node_count_changes`)

On dense reservations with zero spare capacity (for example, A4X or A5X clusters), external automation or operators may shrink a node pool out-of-band using `gcloud container clusters resize` to match healthy host counts or drain a rack to `0` nodes. By default (`ignore_node_count_changes: false`), subsequent `gcluster deploy` runs detect drift against `static_node_count` and attempt to scale the node pool back up, which fails with `ZONE_RESOURCE_POOL_EXHAUSTED`.

Set `ignore_node_count_changes: true` on the `gke-node-pool` module to instruct the Google Terraform provider to skip reconciling Compute Engine managed instance group (MIG) size drift during state refresh while continuing to apply declarative configuration updates:

```yaml
  - id: compute_pool
    source: modules/compute/gke-node-pool
    use: [gke_cluster]
    settings:
      machine_type: a4x-highgpu-4g
      static_node_count: 18
      ignore_node_count_changes: true
```

> **Note:** Enable `ignore_node_count_changes: true` **before** performing out-of-band resizes. Because the Google Terraform provider checks prior state during refresh (`Read`), toggling `ignore_node_count_changes` from `false` to `true` *after* an out-of-band resize still attempts to reconcile MIG size drift on that first apply unless `static_node_count` already matches the live node count or you apply the flag change first with `terraform apply -refresh=false`. When enabled, `managed_instance_group_urls` becomes empty in Terraform state.

## Best-effort provisioning

By default, GKE node pool creation fails if some nodes can't be created, for example because of a stockout. With best-effort provisioning, creation succeeds once a minimum number of nodes is running, and GKE keeps creating the remaining nodes as capacity becomes available. This is the same as `gcloud container node-pools create --enable-best-effort-provision --min-provision-nodes`.

Use [`best_effort_provisioning`](#input_best_effort_provisioning) to enable it:

```yaml
  - id: gpu_pool
    source: modules/compute/gke-node-pool
    use: [gke_cluster]
    settings:
      machine_type: g2-standard-24
      static_node_count: 8
      best_effort_provisioning:
        min_provision_nodes: 4
```

- `min_provision_nodes` is the minimum number of running nodes **per zone** for creation to succeed. If unset, creation can succeed even with 0 running nodes, so set it explicitly. It can't be larger than the per-zone node count at creation: `static_node_count`, or `initial_node_count` for autoscaling pools (`autoscaling_total_min_nodes` and `autoscaling_min_node_count` aren't used at creation).
- The setting only applies when the node pool is created. Changing or removing it later has no effect and never recreates an existing node pool (if you later reduce `static_node_count` below `min_provision_nodes`, lower `min_provision_nodes` or remove `best_effort_provisioning` too so validation passes).
- GKE only tolerates stockouts. If nodes can't be created because a specific reservation doesn't have enough capacity, creation still fails.
- Best-effort provisioning isn't supported for TPU node pools or for node pools that use [`placement_policy`](#input_placement_policy), including workload policies such as the ones used by A4X node pools. See [Node pool creation fails due to insufficient resources](https://cloud.google.com/kubernetes-engine/docs/troubleshooting/node-pools#insufficient-resources).
- Requires version 8.7.0 or later of the `google-beta` provider.

## License

<!-- BEGINNING OF PRE-COMMIT-TERRAFORM DOCS HOOK -->
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

     http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.

## Requirements

| Name | Version |
| ---- | ------- |
| <a name="requirement_terraform"></a> [terraform](#requirement\_terraform) | >= 1.12.2 |
| <a name="requirement_google"></a> [google](#requirement\_google) | >= 7.44.0 |
| <a name="requirement_google-beta"></a> [google-beta](#requirement\_google-beta) | >= 8.7.0 |
| <a name="requirement_null"></a> [null](#requirement\_null) | ~> 3.0 |

## Providers

| Name | Version |
| ---- | ------- |
| <a name="provider_google"></a> [google](#provider\_google) | >= 7.44.0 |
| <a name="provider_google-beta"></a> [google-beta](#provider\_google-beta) | >= 8.7.0 |
| <a name="provider_null"></a> [null](#provider\_null) | ~> 3.0 |
| <a name="provider_terraform"></a> [terraform](#provider\_terraform) | n/a |

## Modules

| Name | Source | Version |
| ---- | ------ | ------- |
| <a name="module_dranet_template_apply"></a> [dranet\_template\_apply](#module\_dranet\_template\_apply) | ../../management/kubectl-apply | n/a |
| <a name="module_dranet_version_compare"></a> [dranet\_version\_compare](#module\_dranet\_version\_compare) | ../../internal/semver_compare | n/a |
| <a name="module_gpu"></a> [gpu](#module\_gpu) | ../../internal/gpu-definition | n/a |
| <a name="module_gpu_direct_version_compare"></a> [gpu\_direct\_version\_compare](#module\_gpu\_direct\_version\_compare) | ../../internal/semver_compare | n/a |
| <a name="module_kubectl_apply"></a> [kubectl\_apply](#module\_kubectl\_apply) | ../../management/kubectl-apply | n/a |
| <a name="module_tpu"></a> [tpu](#module\_tpu) | ../../internal/tpu-definition | n/a |

## Resources

| Name | Type |
| ---- | ---- |
| [google-beta_google_container_node_pool.node_pool](https://registry.terraform.io/providers/hashicorp/google-beta/latest/docs/resources/google_container_node_pool) | resource |
| [google-beta_google_container_node_pool.subblock_node_pool](https://registry.terraform.io/providers/hashicorp/google-beta/latest/docs/resources/google_container_node_pool) | resource |
| [null_resource.enable_tcpx_in_workload](https://registry.terraform.io/providers/hashicorp/null/latest/docs/resources/resource) | resource |
| [null_resource.enable_tcpxo_in_workload](https://registry.terraform.io/providers/hashicorp/null/latest/docs/resources/resource) | resource |
| [null_resource.install_dependencies](https://registry.terraform.io/providers/hashicorp/null/latest/docs/resources/resource) | resource |
| [terraform_data.validate_dranet_allocation](https://registry.terraform.io/providers/hashicorp/terraform/latest/docs/resources/data) | resource |
| [google_compute_machine_types.machine_info](https://registry.terraform.io/providers/hashicorp/google/latest/docs/data-sources/compute_machine_types) | data source |
| [google_compute_region_instance_template.instance_template](https://registry.terraform.io/providers/hashicorp/google/latest/docs/data-sources/compute_region_instance_template) | data source |
| [google_compute_reservation.specific_reservations](https://registry.terraform.io/providers/hashicorp/google/latest/docs/data-sources/compute_reservation) | data source |
| [google_container_cluster.gke_cluster](https://registry.terraform.io/providers/hashicorp/google/latest/docs/data-sources/container_cluster) | data source |

## Inputs

| Name | Description | Type | Default | Required |
| ---- | ----------- | ---- | ------- | :------: |
| <a name="input_accelerator_network_profile"></a> [accelerator\_network\_profile](#input\_accelerator\_network\_profile) | Accelerator Network Profile (ANP) to configure when `enable_dranet` is true.<br/>Supported values are `"auto"` and `"auto-share"`. If null and `enable_dranet` is true, defaults to `"auto-share"`<br/>on supported existing RDMA GPU and TPU platforms (`a3-ultragpu-8g`, `a3-ultragpu-8g-nolssd`, `a4-highgpu-8g`,<br/>`a4-highgpu-8g-lowmem`, `a4x-highgpu-4g`, `a4x-highgpu-4g-nolssd`, `ct6e-standard-1t`, `ct6e-standard-4t`,<br/>`ct6e-standard-8t`, and `tpu7x-standard-4t`), and `"auto"` on all other DRANET-supported<br/>platforms (including newer shapes such as `a4x-maxgpu-4g-metal` and `a5x-highgpu-4g-metal` that already share the<br/>default VPC under `"auto"`, and `a3-highgpu-8g` / `a3-megagpu-8g` which must remain on `"auto"`).<br/>`"auto-share"` attaches secondary host/DCN gVNICs to GKE-managed subnetworks in the cluster's default VPC<br/>(enabling Multi-NIC storage access such as Managed Lustre and avoiding extra VPC quota consumption).<br/>Set explicitly to `"auto"` on a new pool if you need isolated secondary VPCs (for example, to preserve firewall isolation, avoid subnet/IP-range exhaustion in the cluster's default VPC, or comply with policies restricting automatic subnet creation in the default VPC).<br/>Only applies at creation; later changes are ignored via `lifecycle.ignore_changes` to prevent Day-2 node pool recreation. | `string` | `null` | no |
| <a name="input_accelerator_topology_mode"></a> [accelerator\_topology\_mode](#input\_accelerator\_topology\_mode) | The accelerator topology mode for the resource policy. It accepts values like `PROVISION_ONLY` or `AUTO_CONNECT`. Note that `enable_queued_provisioning` (DWS) is not supported when `accelerator_topology_mode` is set to `PROVISION_ONLY`. | `string` | `null` | no |
| <a name="input_additional_networks"></a> [additional\_networks](#input\_additional\_networks) | Additional network interface details for GKE, if any. Providing additional networks adds additional node networks to the node pool | <pre>list(object({<br/>    network            = string<br/>    subnetwork         = string<br/>    subnetwork_project = string<br/>    network_ip         = string<br/>    nic_type           = string<br/>    stack_type         = string<br/>    queue_count        = number<br/>    access_config = list(object({<br/>      nat_ip       = string<br/>      network_tier = string<br/>    }))<br/>    ipv6_access_config = list(object({<br/>      network_tier = string<br/>    }))<br/>    alias_ip_range = list(object({<br/>      ip_cidr_range         = string<br/>      subnetwork_range_name = string<br/>    }))<br/>  }))</pre> | `[]` | no |
| <a name="input_auto_repair"></a> [auto\_repair](#input\_auto\_repair) | Whether the nodes will be automatically repaired. | `bool` | `true` | no |
| <a name="input_auto_upgrade"></a> [auto\_upgrade](#input\_auto\_upgrade) | Whether the nodes will be automatically upgraded. | `bool` | `false` | no |
| <a name="input_autoscaling_max_node_count"></a> [autoscaling\_max\_node\_count](#input\_autoscaling\_max\_node\_count) | Maximum number of nodes per zone in the NodePool. Cannot be used with autoscaling\_total\_max\_nodes. | `number` | `null` | no |
| <a name="input_autoscaling_min_node_count"></a> [autoscaling\_min\_node\_count](#input\_autoscaling\_min\_node\_count) | Minimum number of nodes per zone in the NodePool. Cannot be used with autoscaling\_total\_min\_nodes. | `number` | `null` | no |
| <a name="input_autoscaling_total_max_nodes"></a> [autoscaling\_total\_max\_nodes](#input\_autoscaling\_total\_max\_nodes) | Total maximum number of nodes in the NodePool. | `number` | `1000` | no |
| <a name="input_autoscaling_total_min_nodes"></a> [autoscaling\_total\_min\_nodes](#input\_autoscaling\_total\_min\_nodes) | Total minimum number of nodes in the NodePool. | `number` | `0` | no |
| <a name="input_best_effort_provisioning"></a> [best\_effort\_provisioning](#input\_best\_effort\_provisioning) | Enables GKE best-effort provisioning when the node pool is created, similar to<br/>`gcloud container node-pools create --enable-best-effort-provision --min-provision-nodes`.<br/>Creation succeeds once `min_provision_nodes` nodes per zone are running (no minimum is sent if unset),<br/>and GKE keeps creating the remaining nodes as capacity becomes available. `enabled` defaults to true.<br/>Only applies at creation; later changes are ignored. Not supported for TPU node pools or with<br/>`placement_policy`. See the module README for details. | <pre>object({<br/>    enabled             = optional(bool, true)<br/>    min_provision_nodes = optional(number)<br/>  })</pre> | `null` | no |
| <a name="input_boot_disk_kms_key"></a> [boot\_disk\_kms\_key](#input\_boot\_disk\_kms\_key) | The Customer Managed Encryption Key (CMEK) used to encrypt the boot disks of the GKE nodes. Required if enable\_confidential\_storage is true. | `string` | `null` | no |
| <a name="input_cluster_id"></a> [cluster\_id](#input\_cluster\_id) | projects/{{project}}/locations/{{location}}/clusters/{{cluster}} | `string` | n/a | yes |
| <a name="input_compact_placement"></a> [compact\_placement](#input\_compact\_placement) | DEPRECATED: Use `placement_policy` | `bool` | `null` | no |
| <a name="input_confidential_instance_type"></a> [confidential\_instance\_type](#input\_confidential\_instance\_type) | The type of technology used by the confidential nodes (e.g., SEV, SEV\_SNP, TDX). Leave null for default. | `string` | `null` | no |
| <a name="input_disk_size_gb"></a> [disk\_size\_gb](#input\_disk\_size\_gb) | Size of disk for each node. | `number` | `100` | no |
| <a name="input_disk_storage_pool"></a> [disk\_storage\_pool](#input\_disk\_storage\_pool) | Storage pool to use for the node's boot disk. Note that storage pools are only supported with Hyperdisk types. For boot disks, only hyperdisk-balanced is supported. You must provide an existing storage pool, as this module does not create new ones. | `string` | `null` | no |
| <a name="input_disk_type"></a> [disk\_type](#input\_disk\_type) | Disk type for each node. | `string` | `null` | no |
| <a name="input_dranet_allocation_mode"></a> [dranet\_allocation\_mode](#input\_dranet\_allocation\_mode) | Allocation mode for the auto-applied DRANET ResourceClaimTemplate (e.g., 'All' or 'ExactCount'). | `string` | `"All"` | no |
| <a name="input_dranet_device_class_name"></a> [dranet\_device\_class\_name](#input\_dranet\_device\_class\_name) | DRA device class name. If null, automatically detected based on machine type. Default is mrdma.google.com (RDMA) for RDMA-supported machines, netdev.google.com for others. | `string` | `null` | no |
| <a name="input_dranet_device_count"></a> [dranet\_device\_count](#input\_dranet\_device\_count) | Device count for the auto-applied DRANET ResourceClaimTemplate. Required if dranet\_allocation\_mode is 'ExactCount'. | `number` | `null` | no |
| <a name="input_enable_confidential_nodes"></a> [enable\_confidential\_nodes](#input\_enable\_confidential\_nodes) | Enable Confidential Nodes for this node pool. | `bool` | `false` | no |
| <a name="input_enable_confidential_storage"></a> [enable\_confidential\_storage](#input\_enable\_confidential\_storage) | Enable Confidential Storage on the node pool. Node boot disks will be encrypted using keys protected by the Confidential VM. | `bool` | `false` | no |
| <a name="input_enable_dranet"></a> [enable\_dranet](#input\_enable\_dranet) | Enable GKE managed Dynamic Resource Allocation (DRA) driver for networking (DRANET) and Accelerator Network Profile (ANP). When set to true, this enables the driver for supported GPU/TPU nodes on GKE 1.34.1-gke.1829001 or later when Dataplane V2 is enabled on the cluster. | `bool` | `false` | no |
| <a name="input_enable_flex_start"></a> [enable\_flex\_start](#input\_enable\_flex\_start) | If true, start the node pool with Flex Start provisioning model.<br/>To learn more about flex-start mode, please refer to<br/>https://cloud.google.com/kubernetes-engine/docs/how-to/dws-flex-start-training and<br/>https://cloud.google.com/kubernetes-engine/docs/how-to/provisioningrequest | `bool` | `false` | no |
| <a name="input_enable_gcfs"></a> [enable\_gcfs](#input\_enable\_gcfs) | Enable the Google Container Filesystem (GCFS). See [restrictions](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/container_cluster#gcfs_config). | `bool` | `false` | no |
| <a name="input_enable_numa_aware_scheduling"></a> [enable\_numa\_aware\_scheduling](#input\_enable\_numa\_aware\_scheduling) | Enable [NUMA-aware](https://cloud.google.com/kubernetes-engine/distributed-cloud/bare-metal/docs/vm-runtime/numa) scheduling. | `bool` | `false` | no |
| <a name="input_enable_private_nodes"></a> [enable\_private\_nodes](#input\_enable\_private\_nodes) | Whether nodes have internal IP addresses only. | `bool` | `true` | no |
| <a name="input_enable_queued_provisioning"></a> [enable\_queued\_provisioning](#input\_enable\_queued\_provisioning) | If true, enables Dynamic Workload Scheduler and adds the cloud.google.com/gke-queued taint to the node pool. This cannot be true if `accelerator_topology_mode` is set to `PROVISION_ONLY`. | `bool` | `false` | no |
| <a name="input_enable_secure_boot"></a> [enable\_secure\_boot](#input\_enable\_secure\_boot) | Enable secure boot for the nodes.  Keep enabled unless custom kernel modules need to be loaded. See [here](https://cloud.google.com/compute/shielded-vm/docs/shielded-vm#secure-boot) for more info. | `bool` | `true` | no |
| <a name="input_gke_version"></a> [gke\_version](#input\_gke\_version) | GKE version | `string` | n/a | yes |
| <a name="input_guest_accelerator"></a> [guest\_accelerator](#input\_guest\_accelerator) | List of the type and count of accelerator cards attached to the instance. | <pre>list(object({<br/>    type  = optional(string)<br/>    count = optional(number, 0)<br/>    gpu_driver_installation_config = optional(object({<br/>      gpu_driver_version = string<br/>    }), { gpu_driver_version = "DEFAULT" })<br/>    gpu_partition_size = optional(string)<br/>    gpu_sharing_config = optional(object({<br/>      gpu_sharing_strategy       = string<br/>      max_shared_clients_per_gpu = number<br/>    }))<br/>  }))</pre> | `[]` | no |
| <a name="input_host_maintenance_interval"></a> [host\_maintenance\_interval](#input\_host\_maintenance\_interval) | Specifies the frequency of planned maintenance events. | `string` | `""` | no |
| <a name="input_ignore_node_count_changes"></a> [ignore\_node\_count\_changes](#input\_ignore\_node\_count\_changes) | Whether to ignore external changes (drift) to the node count (e.g. from out-of-band resizes using gcloud). Setting this to true allows node pool size changes made outside Terraform to be preserved instead of reverted on subsequent applies. | `bool` | `false` | no |
| <a name="input_image_type"></a> [image\_type](#input\_image\_type) | The OS image type for the nodes in this node pool. Use either COS\_CONTAINERD or UBUNTU\_CONTAINERD. Use CUSTOM\_CONTAINERD together with var.node\_image\_config to run a custom node image. | `string` | `"COS_CONTAINERD"` | no |
| <a name="input_initial_node_count"></a> [initial\_node\_count](#input\_initial\_node\_count) | The initial number of nodes for the pool. In regional clusters, this is the number of nodes per zone. Changing this setting after node pool creation will not make any effect. It cannot be set with static\_node\_count and must be set to a value between autoscaling\_total\_min\_nodes and autoscaling\_total\_max\_nodes. | `number` | `null` | no |
| <a name="input_install_dranet_template"></a> [install\_dranet\_template](#input\_install\_dranet\_template) | If true, automatically deploys the DRANET ResourceClaimTemplate. The compiler automatically overrides this to false for subsequent node pools in the same cluster if they use the same device class. | `bool` | `true` | no |
| <a name="input_install_gpu_direct_manifests"></a> [install\_gpu\_direct\_manifests](#input\_install\_gpu\_direct\_manifests) | If true, automatically downloads and applies GPUDirect (NCCL and NRI) manifests from GitHub for A3 High/Mega GPUs. Set to false if you are applying these manifests manually. | `bool` | `true` | no |
| <a name="input_internal_ghpc_module_id"></a> [internal\_ghpc\_module\_id](#input\_internal\_ghpc\_module\_id) | DO NOT SET THIS MANUALLY. Automatically populates with module id (unique blueprint-wide). | `string` | n/a | yes |
| <a name="input_is_reservation_active"></a> [is\_reservation\_active](#input\_is\_reservation\_active) | Whether the specified reservation is already created. When is\_reservation\_active is set to false, static\_node\_count, autoscaling\_min\_node\_count, autoscaling\_max\_node\_count, and initial\_node\_count must all be either null or 0. | `bool` | `true` | no |
| <a name="input_kubernetes_labels"></a> [kubernetes\_labels](#input\_kubernetes\_labels) | Kubernetes labels to be applied to each node in the node group. Key-value pairs. <br/>(The `kubernetes.io/` and `k8s.io/` prefixes are reserved by Kubernetes Core components and cannot be specified) | `map(string)` | `null` | no |
| <a name="input_labels"></a> [labels](#input\_labels) | GCE resource labels to be applied to resources. Key-value pairs. | `map(string)` | n/a | yes |
| <a name="input_linux_node_config"></a> [linux\_node\_config](#input\_linux\_node\_config) | Linux node configuration (e.g., sysctls, hugepages). | <pre>object({<br/>    sysctls = optional(map(string), {<br/>      "net.ipv4.tcp_rmem" = "4096 87380 16777216"<br/>      "net.ipv4.tcp_wmem" = "4096 16384 16777216"<br/>    })<br/>    hugepages_config = optional(object({<br/>      hugepage_size_2m = optional(number)<br/>      hugepage_size_1g = optional(number)<br/>    }))<br/>  })</pre> | `{}` | no |
| <a name="input_local_ssd_count_ephemeral_storage"></a> [local\_ssd\_count\_ephemeral\_storage](#input\_local\_ssd\_count\_ephemeral\_storage) | The number of local SSDs to attach to each node to back ephemeral storage.<br/>Uses NVMe interfaces.  Must be supported by `machine_type`.<br/>When set to null,  default value either is [set based on machine\_type](https://cloud.google.com/compute/docs/disks/local-ssd#choose_number_local_ssds) or GKE decides about default value.<br/>[See above](#local-ssd-storage) for more info. | `number` | `null` | no |
| <a name="input_local_ssd_count_nvme_block"></a> [local\_ssd\_count\_nvme\_block](#input\_local\_ssd\_count\_nvme\_block) | The number of local SSDs to attach to each node to back block storage.<br/>Uses NVMe interfaces.  Must be supported by `machine_type`.<br/>When set to null,  default value either is [set based on machine\_type](https://cloud.google.com/compute/docs/disks/local-ssd#choose_number_local_ssds) or GKE decides about default value.<br/>[See above](#local-ssd-storage) for more info. | `number` | `null` | no |
| <a name="input_machine_configs"></a> [machine\_configs](#input\_machine\_configs) | Definition of GCE machine types and counts | `any` | `{}` | no |
| <a name="input_machine_type"></a> [machine\_type](#input\_machine\_type) | The name of a Google Compute Engine machine type. | `string` | `"c2-standard-60"` | no |
| <a name="input_maintenance_exclusion_until_end_of_support"></a> [maintenance\_exclusion\_until\_end\_of\_support](#input\_maintenance\_exclusion\_until\_end\_of\_support) | Whether to add a node pool maintenance exclusion until the end of support of the GKE minor version, so GKE doesn't auto-upgrade the nodes. GKE 1.37 and later require it for custom image (CUSTOM\_CONTAINERD) node pools on clusters enrolled in a release channel. | `bool` | `false` | no |
| <a name="input_max_pods_per_node"></a> [max\_pods\_per\_node](#input\_max\_pods\_per\_node) | The maximum number of pods per node in this node pool. This will force replacement. | `number` | `null` | no |
| <a name="input_max_run_duration"></a> [max\_run\_duration](#input\_max\_run\_duration) | The duration (in whole seconds) of the instance. Instance will run and be terminated after then. | `number` | `null` | no |
| <a name="input_name"></a> [name](#input\_name) | The name of the node pool. If not set, automatically populated by machine type and module id (unique blueprint-wide) as suffix.<br/>If setting manually, ensure a unique value across all gke-node-pools. | `string` | `null` | no |
| <a name="input_node_image_config"></a> [node\_image\_config](#input\_node\_image\_config) | Custom OS image for the nodes. Requires var.image\_type = "CUSTOM\_CONTAINERD".<br/>The GKE service agent of the project needs roles/compute.imageUser on image\_project. | <pre>object({<br/>    image         = optional(string)<br/>    image_project = optional(string)<br/>  })</pre> | `null` | no |
| <a name="input_num_node_pools"></a> [num\_node\_pools](#input\_num\_node\_pools) | Number of node pools to create. This is same as num\_slices. | `number` | `1` | no |
| <a name="input_num_slices"></a> [num\_slices](#input\_num\_slices) | Number of TPUs slices to create. This is same as num\_node\_pools. | `number` | `1` | no |
| <a name="input_placement_policy"></a> [placement\_policy](#input\_placement\_policy) | Group placement policy to use for the node pool's nodes. `COMPACT` is the only supported value for `type` currently. `name` is the name of the placement policy. `tpu_topology` is the TPU placement topology for pod slice node pool.<br/>It is assumed that the specified policy exists. To create a placement policy refer to https://cloud.google.com/sdk/gcloud/reference/compute/resource-policies/create/group-placement.<br/>Note: Placement policies have the [following](https://cloud.google.com/compute/docs/instances/placement-policies-overview#restrictions-compact-policies) restrictions. | <pre>object({<br/>    type         = string<br/>    name         = optional(string)<br/>    tpu_topology = optional(string)<br/>  })</pre> | <pre>{<br/>  "name": null,<br/>  "tpu_topology": null,<br/>  "type": null<br/>}</pre> | no |
| <a name="input_project_id"></a> [project\_id](#input\_project\_id) | The project ID to host the cluster in. | `string` | n/a | yes |
| <a name="input_reservation_affinity"></a> [reservation\_affinity](#input\_reservation\_affinity) | Reservation resource to consume. When targeting SPECIFIC\_RESERVATION, specific\_reservations needs be specified.<br/>Even though specific\_reservations is a list, only one reservation is allowed by the NodePool API.<br/>It is assumed that the specified reservation exists and has available capacity.<br/>For a shared reservation, specify the project\_id as well in which it was created.<br/>To create a reservation refer to https://cloud.google.com/compute/docs/instances/reservations-single-project and https://cloud.google.com/compute/docs/instances/reservations-shared<br/>To pin each of the num\_node\_pools node pools to its own reservation sub-block, set reservation\_subblocks (map of key,<br/>e.g. "02-0001", to RESERVATION/reservationBlocks/BLOCK/reservationSubBlocks/SUBBLOCK). With pin\_to\_subblocks = true,<br/>gcluster create/deploy proposes free sub-blocks and saves the map to the deployment file; see README. | <pre>object({<br/>    consume_reservation_type = string<br/>    specific_reservations = optional(list(object({<br/>      name                  = string<br/>      project               = optional(string)<br/>      reservation_subblocks = optional(map(string))<br/>      pin_to_subblocks      = optional(bool)<br/>    })))<br/>  })</pre> | <pre>{<br/>  "consume_reservation_type": "NO_RESERVATION",<br/>  "specific_reservations": []<br/>}</pre> | no |
| <a name="input_run_workload_script"></a> [run\_workload\_script](#input\_run\_workload\_script) | If true, runs a local Python helper script (installing pyyaml via pip3) to generate a sample workload manifest with the rxdm sidecar injected. Only runs when machine\_type is a3-highgpu-8g or a3-megagpu-8g. | `bool` | `true` | no |
| <a name="input_service_account"></a> [service\_account](#input\_service\_account) | DEPRECATED: use service\_account\_email and scopes. | <pre>object({<br/>    email  = string,<br/>    scopes = set(string)<br/>  })</pre> | `null` | no |
| <a name="input_service_account_email"></a> [service\_account\_email](#input\_service\_account\_email) | Service account e-mail address to use with the node pool | `string` | `null` | no |
| <a name="input_service_account_scopes"></a> [service\_account\_scopes](#input\_service\_account\_scopes) | Scopes to use with the node pool. | `set(string)` | <pre>[<br/>  "https://www.googleapis.com/auth/cloud-platform"<br/>]</pre> | no |
| <a name="input_spot"></a> [spot](#input\_spot) | Provision VMs using discounted Spot pricing, allowing for preemption | `bool` | `false` | no |
| <a name="input_static_node_count"></a> [static\_node\_count](#input\_static\_node\_count) | The static number of nodes in the node pool. If set, autoscaling will be disabled. | `number` | `null` | no |
| <a name="input_taints"></a> [taints](#input\_taints) | Kubernetes taints to be applied to the nodes in this node pool. GPU and TPU node pools always also receive their accelerator taint (nvidia.com/gpu=present or google.com/tpu=present, effect NO\_SCHEDULE) in addition to these. | <pre>list(object({<br/>    key    = string<br/>    value  = any<br/>    effect = string<br/>  }))</pre> | `[]` | no |
| <a name="input_threads_per_core"></a> [threads\_per\_core](#input\_threads\_per\_core) | Sets the number of threads per physical core. By setting threads\_per\_core<br/>to 2, Simultaneous Multithreading (SMT) is enabled extending the total number<br/>of virtual cores. For example, a machine of type c2-standard-60 will have 60<br/>virtual cores with threads\_per\_core equal to 2. With threads\_per\_core equal<br/>to 1 (SMT turned off), only the 30 physical cores will be available on the VM.<br/><br/>The default value of \"0\" will turn off SMT for supported machine types, and<br/>will fall back to GCE defaults for unsupported machine types (t2d, shared-core<br/>instances, or instances with less than 2 vCPU).<br/><br/>Disabling SMT can be more performant in many HPC workloads, therefore it is<br/>disabled by default where compatible.<br/><br/>null = SMT configuration will use the GCE defaults for the machine type<br/>0 = SMT will be disabled where compatible (default)<br/>1 = SMT will always be disabled (will fail on incompatible machine types)<br/>2 = SMT will always be enabled (will fail on incompatible machine types) | `number` | `0` | no |
| <a name="input_timeout_create"></a> [timeout\_create](#input\_timeout\_create) | Timeout for creating a node pool (e.g., '30m', '60m', '2h', '1h30m'). Must be a positive duration string with 's', 'm', or 'h' units. If null, defaults to the Terraform provider timeout (2h). | `string` | `null` | no |
| <a name="input_timeout_delete"></a> [timeout\_delete](#input\_timeout\_delete) | Timeout for deleting a node pool (e.g., '30m', '60m', '2h', '1h30m'). Must be a positive duration string with 's', 'm', or 'h' units. If null, defaults to the Terraform provider timeout (2h). | `string` | `null` | no |
| <a name="input_timeout_update"></a> [timeout\_update](#input\_timeout\_update) | Timeout for updating a node pool (e.g., '30m', '60m', '2h', '1h30m'). Must be a positive duration string with 's', 'm', or 'h' units. If null, defaults to the Terraform provider timeout (2h). | `string` | `null` | no |
| <a name="input_total_max_nodes"></a> [total\_max\_nodes](#input\_total\_max\_nodes) | DEPRECATED: Use autoscaling\_total\_max\_nodes. | `number` | `null` | no |
| <a name="input_total_min_nodes"></a> [total\_min\_nodes](#input\_total\_min\_nodes) | DEPRECATED: Use autoscaling\_total\_min\_nodes. | `number` | `null` | no |
| <a name="input_upgrade_settings"></a> [upgrade\_settings](#input\_upgrade\_settings) | Defines node pool upgrade settings. It is highly recommended that you define all max\_surge and max\_unavailable.<br/>If max\_surge is not specified, it would be set to a default value of 0.<br/>If max\_unavailable is not specified, it would be set to a default value of 1. | <pre>object({<br/>    strategy        = string<br/>    max_surge       = optional(number)<br/>    max_unavailable = optional(number)<br/>  })</pre> | <pre>{<br/>  "max_surge": 0,<br/>  "max_unavailable": 1,<br/>  "strategy": "SURGE"<br/>}</pre> | no |
| <a name="input_zones"></a> [zones](#input\_zones) | A list of zones to be used. Zones must be in region of cluster. If null, cluster zones will be inherited. Note `zones` not `zone`; does not work with `zone` deployment variable. | `list(string)` | `null` | no |

## Outputs

| Name | Description |
| ---- | ----------- |
| <a name="output_accelerator_network_profile"></a> [accelerator\_network\_profile](#output\_accelerator\_network\_profile) | The Accelerator Network Profile configured on this node pool (e.g., 'auto' or 'auto-share'), or null if DRANET is disabled. |
| <a name="output_accelerator_topology_mode"></a> [accelerator\_topology\_mode](#output\_accelerator\_topology\_mode) | The accelerator topology mode for the resource policy. |
| <a name="output_allocatable_cpu_per_node"></a> [allocatable\_cpu\_per\_node](#output\_allocatable\_cpu\_per\_node) | Number of CPUs available for scheduling pods on each node. |
| <a name="output_allocatable_gpu_per_node"></a> [allocatable\_gpu\_per\_node](#output\_allocatable\_gpu\_per\_node) | Number of GPUs available for scheduling pods on each node. |
| <a name="output_cluster_id"></a> [cluster\_id](#output\_cluster\_id) | An identifier for the gke cluster with format projects/{{project\_id}}/locations/{{region}}/clusters/{{name}}. |
| <a name="output_dranet_template_name"></a> [dranet\_template\_name](#output\_dranet\_template\_name) | The name of the DRANET ResourceClaimTemplate deployed for this node pool. |
| <a name="output_enable_dranet"></a> [enable\_dranet](#output\_enable\_dranet) | Boolean indicating whether managed DRANET is enabled on this node pool. |
| <a name="output_guest_accelerator"></a> [guest\_accelerator](#output\_guest\_accelerator) | The accelerator type of the nodes. |
| <a name="output_has_gpu"></a> [has\_gpu](#output\_has\_gpu) | Boolean value indicating whether nodes in the pool are configured with GPUs. |
| <a name="output_instance_templates"></a> [instance\_templates](#output\_instance\_templates) | The URLs of Instance Templates |
| <a name="output_instructions"></a> [instructions](#output\_instructions) | Instructions for submitting the sample GPUDirect enabled job. |
| <a name="output_machine_type"></a> [machine\_type](#output\_machine\_type) | Machine Type |
| <a name="output_node_count_static"></a> [node\_count\_static](#output\_node\_count\_static) | The number of static nodes in one node pool. See total\_static\_node\_count for all node pools created by this module. |
| <a name="output_node_network_tags"></a> [node\_network\_tags](#output\_node\_network\_tags) | Network tags on the GKE node VMs. |
| <a name="output_node_pool_count"></a> [node\_pool\_count](#output\_node\_pool\_count) | Number of node pools created by this module. |
| <a name="output_node_pool_names"></a> [node\_pool\_names](#output\_node\_pool\_names) | Names of the node pools. |
| <a name="output_reservation_subblock_node_pools"></a> [reservation\_subblock\_node\_pools](#output\_reservation\_subblock\_node\_pools) | Map of reservation\_subblocks key to the node pool name and reservation sub-block it is pinned to. Empty when reservation\_subblocks is not set. |
| <a name="output_static_gpu_count"></a> [static\_gpu\_count](#output\_static\_gpu\_count) | Total number of GPUs in one node pool. Available only for static node pools. See total\_static\_gpu\_count for all node pools created by this module. |
| <a name="output_tolerations"></a> [tolerations](#output\_tolerations) | Tolerations needed for a pod to be scheduled on this node pool. |
| <a name="output_total_static_gpu_count"></a> [total\_static\_gpu\_count](#output\_total\_static\_gpu\_count) | Number of GPUs summed across all static node pools created by this module. Use for cluster-wide quotas. |
| <a name="output_total_static_node_count"></a> [total\_static\_node\_count](#output\_total\_static\_node\_count) | Number of static nodes summed across all node pools created by this module. |
| <a name="output_tpu_accelerator_type"></a> [tpu\_accelerator\_type](#output\_tpu\_accelerator\_type) | The label value for the TPU accelerator type (e.g., 'tpu-v6e-slice'). |
| <a name="output_tpu_chips_per_node"></a> [tpu\_chips\_per\_node](#output\_tpu\_chips\_per\_node) | The number of TPU chips on each node in the pool. |
| <a name="output_tpu_topology"></a> [tpu\_topology](#output\_tpu\_topology) | The topology of the TPU slice (e.g., '4x4'). |
<!-- END OF PRE-COMMIT-TERRAFORM DOCS HOOK -->
