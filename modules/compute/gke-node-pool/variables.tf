/**
 * Copyright 2026 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *      http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
*/

variable "project_id" {
  description = "The project ID to host the cluster in."
  type        = string
}

variable "cluster_id" {
  description = "projects/{{project}}/locations/{{location}}/clusters/{{cluster}}"
  type        = string
}

variable "zones" {
  description = "A list of zones to be used. Zones must be in region of cluster. If null, cluster zones will be inherited. Note `zones` not `zone`; does not work with `zone` deployment variable."
  type        = list(string)
  default     = null
}

variable "name" {
  description = <<-EOD
    The name of the node pool. If not set, automatically populated by machine type and module id (unique blueprint-wide) as suffix.
    If setting manually, ensure a unique value across all gke-node-pools.
    EOD
  type        = string
  default     = null

  validation {
    # Check if the variable is null OR if it matches the GCP resource naming regex.
    condition     = var.name == null || can(regex("^[a-z]([-a-z0-9]{0,34}[a-z0-9])?$", var.name))
    error_message = <<-EOD
    If provided, the node pool name must be between 1 and 36 characters, start with a lowercase letter, end with an alphanumeric, and contain only lowercase letters, numbers, and hyphens.
    Underscores are not allowed. A shorter length is enforced to accommodate a suffix when creating multiple node pools.
    EOD
  }
}

variable "internal_ghpc_module_id" {
  description = "DO NOT SET THIS MANUALLY. Automatically populates with module id (unique blueprint-wide)."
  type        = string
}

variable "machine_type" {
  description = "The name of a Google Compute Engine machine type."
  type        = string
  default     = "c2-standard-60"
}

variable "disk_size_gb" {
  description = "Size of disk for each node."
  type        = number
  default     = 100
}

variable "disk_type" {
  description = "Disk type for each node."
  type        = string
  default     = null
}

variable "disk_storage_pool" {
  description = "Storage pool to use for the node's boot disk. Note that storage pools are only supported with Hyperdisk types. For boot disks, only hyperdisk-balanced is supported. You must provide an existing storage pool, as this module does not create new ones."
  type        = string
  default     = null
}

variable "enable_gcfs" {
  description = "Enable the Google Container Filesystem (GCFS). See [restrictions](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/container_cluster#gcfs_config)."
  type        = bool
  default     = false
}

variable "enable_secure_boot" {
  description = "Enable secure boot for the nodes.  Keep enabled unless custom kernel modules need to be loaded. See [here](https://cloud.google.com/compute/shielded-vm/docs/shielded-vm#secure-boot) for more info."
  type        = bool
  default     = true
}

variable "guest_accelerator" {
  description = "List of the type and count of accelerator cards attached to the instance."
  type = list(object({
    type  = optional(string)
    count = optional(number, 0)
    gpu_driver_installation_config = optional(object({
      gpu_driver_version = string
    }), { gpu_driver_version = "DEFAULT" })
    gpu_partition_size = optional(string)
    gpu_sharing_config = optional(object({
      gpu_sharing_strategy       = string
      max_shared_clients_per_gpu = number
    }))
  }))
  default  = []
  nullable = false

  validation {
    condition     = alltrue([for ga in var.guest_accelerator : ga.count != null])
    error_message = "var.guest_accelerator[*].count cannot be null"
  }

  validation {
    condition     = alltrue([for ga in var.guest_accelerator : ga.count >= 0])
    error_message = "var.guest_accelerator[*].count must never be negative"
  }

  validation {
    condition     = alltrue([for ga in var.guest_accelerator : ga.gpu_driver_installation_config != null])
    error_message = "var.guest_accelerator[*].gpu_driver_installation_config must not be null; leave unset to enable GKE to select default GPU driver installation"
  }
}

variable "image_type" {
  description = "The OS image type for the nodes in this node pool. Use either COS_CONTAINERD or UBUNTU_CONTAINERD. Use CUSTOM_CONTAINERD together with var.node_image_config to run a custom node image."
  type        = string
  default     = "COS_CONTAINERD"
}

variable "node_image_config" {
  description = <<-EOT
  Custom OS image for the nodes. Requires var.image_type = "CUSTOM_CONTAINERD".
  The GKE service agent of the project needs roles/compute.imageUser on image_project.
  EOT
  type = object({
    image         = optional(string)
    image_project = optional(string)
  })
  default  = null
  nullable = true
  validation {
    condition     = var.node_image_config == null || try(length(var.node_image_config.image) > 0, false)
    error_message = "The 'image' attribute must be specified when 'node_image_config' is provided."
  }
}

variable "local_ssd_count_ephemeral_storage" {
  description = <<-EOT
  The number of local SSDs to attach to each node to back ephemeral storage.  
  Uses NVMe interfaces.  Must be supported by `machine_type`.
  When set to null,  default value either is [set based on machine_type](https://cloud.google.com/compute/docs/disks/local-ssd#choose_number_local_ssds) or GKE decides about default value.
  [See above](#local-ssd-storage) for more info.
  EOT 
  type        = number
  default     = null
}

variable "local_ssd_count_nvme_block" {
  description = <<-EOT
  The number of local SSDs to attach to each node to back block storage.  
  Uses NVMe interfaces.  Must be supported by `machine_type`.
  When set to null,  default value either is [set based on machine_type](https://cloud.google.com/compute/docs/disks/local-ssd#choose_number_local_ssds) or GKE decides about default value.
  [See above](#local-ssd-storage) for more info.
  
  EOT 
  type        = number
  default     = null
}

variable "autoscaling_total_min_nodes" {
  description = "Total minimum number of nodes in the NodePool."
  type        = number
  default     = 0

  validation {
    condition     = var.autoscaling_min_node_count == null || var.autoscaling_total_min_nodes == 0
    error_message = "autoscaling_total_min_nodes (global) is mutually exclusive with autoscaling_min_node_count (zonal). Please unset one of them."
  }
}

variable "autoscaling_total_max_nodes" {
  description = "Total maximum number of nodes in the NodePool."
  type        = number
  default     = 1000

  validation {
    condition     = var.autoscaling_max_node_count == null || var.autoscaling_total_max_nodes == 1000
    error_message = "autoscaling_total_max_nodes (global) is mutually exclusive with autoscaling_max_node_count (zonal). Please unset one of them."
  }
}

variable "static_node_count" {
  description = "The static number of nodes in the node pool. If set, autoscaling will be disabled."
  type        = number
  default     = null
}

variable "ignore_node_count_changes" {
  description = "Whether to ignore external changes (drift) to the node count (e.g. from out-of-band resizes using gcloud). Setting this to true allows node pool size changes made outside Terraform to be preserved instead of reverted on subsequent applies."
  type        = bool
  default     = false
}

variable "is_reservation_active" {
  description = "Whether the specified reservation is already created. When is_reservation_active is set to false, static_node_count, autoscaling_min_node_count, autoscaling_max_node_count, and initial_node_count must all be either null or 0."
  type        = bool
  default     = true
}

variable "auto_repair" {
  description = "Whether the nodes will be automatically repaired."
  type        = bool
  default     = true
}

variable "auto_upgrade" {
  description = "Whether the nodes will be automatically upgraded."
  type        = bool
  default     = false
}

variable "maintenance_exclusion_until_end_of_support" {
  description = "Whether to add a node pool maintenance exclusion until the end of support of the GKE minor version, so GKE doesn't auto-upgrade the nodes. GKE 1.37 and later require it for custom image (CUSTOM_CONTAINERD) node pools on clusters enrolled in a release channel."
  type        = bool
  default     = false
  nullable    = false
}

variable "threads_per_core" {
  description = <<-EOT
  Sets the number of threads per physical core. By setting threads_per_core
  to 2, Simultaneous Multithreading (SMT) is enabled extending the total number
  of virtual cores. For example, a machine of type c2-standard-60 will have 60
  virtual cores with threads_per_core equal to 2. With threads_per_core equal
  to 1 (SMT turned off), only the 30 physical cores will be available on the VM.

  The default value of \"0\" will turn off SMT for supported machine types, and
  will fall back to GCE defaults for unsupported machine types (t2d, shared-core
  instances, or instances with less than 2 vCPU).

  Disabling SMT can be more performant in many HPC workloads, therefore it is
  disabled by default where compatible.

  null = SMT configuration will use the GCE defaults for the machine type
  0 = SMT will be disabled where compatible (default)
  1 = SMT will always be disabled (will fail on incompatible machine types)
  2 = SMT will always be enabled (will fail on incompatible machine types)
  EOT
  type        = number
  default     = 0

  validation {
    condition     = var.threads_per_core == null || try(var.threads_per_core >= 0, false) && try(var.threads_per_core <= 2, false)
    error_message = "Allowed values for threads_per_core are \"null\", \"0\", \"1\", \"2\"."
  }
}

variable "spot" {
  description = "Provision VMs using discounted Spot pricing, allowing for preemption"
  type        = bool
  default     = false
}

# tflint-ignore: terraform_unused_declarations
variable "compact_placement" {
  description = "DEPRECATED: Use `placement_policy`"
  type        = bool
  default     = null
  validation {
    condition     = var.compact_placement == null
    error_message = "`compact_placement` is deprecated. Use `placement_policy` instead"
  }
}

variable "placement_policy" {
  description = <<-EOT
  Group placement policy to use for the node pool's nodes. `COMPACT` is the only supported value for `type` currently. `name` is the name of the placement policy. `tpu_topology` is the TPU placement topology for pod slice node pool.
  It is assumed that the specified policy exists. To create a placement policy refer to https://cloud.google.com/sdk/gcloud/reference/compute/resource-policies/create/group-placement.
  Note: Placement policies have the [following](https://cloud.google.com/compute/docs/instances/placement-policies-overview#restrictions-compact-policies) restrictions.
  EOT

  type = object({
    type         = string
    name         = optional(string)
    tpu_topology = optional(string)
  })
  default = {
    type         = null
    name         = null
    tpu_topology = null
  }
  validation {
    condition     = var.placement_policy.type == null || try(contains(["COMPACT"], var.placement_policy.type), false)
    error_message = "`COMPACT` is the only supported value for `placement_policy.type`."
  }
}

variable "service_account_email" {
  description = "Service account e-mail address to use with the node pool"
  type        = string
  default     = null
}

variable "service_account_scopes" {
  description = "Scopes to use with the node pool."
  type        = set(string)
  default     = ["https://www.googleapis.com/auth/cloud-platform"]
}

variable "taints" {
  description = "Kubernetes taints to be applied to the nodes in this node pool. GPU and TPU node pools always also receive their accelerator taint (nvidia.com/gpu=present or google.com/tpu=present, effect NO_SCHEDULE) in addition to these."
  type = list(object({
    key    = string
    value  = any
    effect = string
  }))
  default = []
}

variable "labels" {
  description = "GCE resource labels to be applied to resources. Key-value pairs."
  type        = map(string)
}

variable "kubernetes_labels" {
  description = <<-EOT
  Kubernetes labels to be applied to each node in the node group. Key-value pairs. 
  (The `kubernetes.io/` and `k8s.io/` prefixes are reserved by Kubernetes Core components and cannot be specified)
  EOT
  type        = map(string)
  default     = null
}

variable "timeout_create" {
  description = "Timeout for creating a node pool (e.g., '30m', '60m', '2h', '1h30m'). Must be a positive duration string with 's', 'm', or 'h' units. If null, defaults to the Terraform provider timeout (2h)."
  type        = string
  default     = null
  validation {
    condition     = var.timeout_create == null || (can(regex("^([0-9]+(s|m|h))+$", var.timeout_create)) && !can(regex("^(0+(s|m|h))+$", var.timeout_create)))
    error_message = "timeout_create must be a positive duration string using 's', 'm', or 'h' units (e.g., '30m', '60m', '1h30m', '2h'), or null."
  }
}

variable "timeout_update" {
  description = "Timeout for updating a node pool (e.g., '30m', '60m', '2h', '1h30m'). Must be a positive duration string with 's', 'm', or 'h' units. If null, defaults to the Terraform provider timeout (2h)."
  type        = string
  default     = null
  validation {
    condition     = var.timeout_update == null || (can(regex("^([0-9]+(s|m|h))+$", var.timeout_update)) && !can(regex("^(0+(s|m|h))+$", var.timeout_update)))
    error_message = "timeout_update must be a positive duration string using 's', 'm', or 'h' units (e.g., '30m', '60m', '1h30m', '2h'), or null."
  }
}

variable "timeout_delete" {
  description = "Timeout for deleting a node pool (e.g., '30m', '60m', '2h', '1h30m'). Must be a positive duration string with 's', 'm', or 'h' units. If null, defaults to the Terraform provider timeout (2h)."
  type        = string
  default     = null
  validation {
    condition     = var.timeout_delete == null || (can(regex("^([0-9]+(s|m|h))+$", var.timeout_delete)) && !can(regex("^(0+(s|m|h))+$", var.timeout_delete)))
    error_message = "timeout_delete must be a positive duration string using 's', 'm', or 'h' units (e.g., '30m', '60m', '1h30m', '2h'), or null."
  }
}

# Deprecated

# tflint-ignore: terraform_unused_declarations
variable "total_min_nodes" {
  description = "DEPRECATED: Use autoscaling_total_min_nodes."
  type        = number
  default     = null
  validation {
    condition     = var.total_min_nodes == null
    error_message = "total_min_nodes was renamed to autoscaling_total_min_nodes and is deprecated; use autoscaling_total_min_nodes"
  }
}

# tflint-ignore: terraform_unused_declarations
variable "total_max_nodes" {
  description = "DEPRECATED: Use autoscaling_total_max_nodes."
  type        = number
  default     = null
  validation {
    condition     = var.total_max_nodes == null
    error_message = "total_max_nodes was renamed to autoscaling_total_max_nodes and is deprecated; use autoscaling_total_max_nodes"
  }
}

# tflint-ignore: terraform_unused_declarations
variable "service_account" {
  description = "DEPRECATED: use service_account_email and scopes."
  type = object({
    email  = string,
    scopes = set(string)
  })
  default = null
  validation {
    condition     = var.service_account == null
    error_message = "service_account is deprecated and replaced with service_account_email and scopes."
  }
}

variable "additional_networks" {
  description = "Additional network interface details for GKE, if any. Providing additional networks adds additional node networks to the node pool"
  default     = []
  type = list(object({
    network            = string
    subnetwork         = string
    subnetwork_project = string
    network_ip         = string
    nic_type           = string
    stack_type         = string
    queue_count        = number
    access_config = list(object({
      nat_ip       = string
      network_tier = string
    }))
    ipv6_access_config = list(object({
      network_tier = string
    }))
    alias_ip_range = list(object({
      ip_cidr_range         = string
      subnetwork_range_name = string
    }))
  }))
  nullable = false
}

variable "reservation_affinity" {
  description = <<-EOT
  Reservation resource to consume. When targeting SPECIFIC_RESERVATION, specific_reservations needs be specified.
  Even though specific_reservations is a list, only one reservation is allowed by the NodePool API.
  It is assumed that the specified reservation exists and has available capacity.
  For a shared reservation, specify the project_id as well in which it was created.
  To create a reservation refer to https://cloud.google.com/compute/docs/instances/reservations-single-project and https://cloud.google.com/compute/docs/instances/reservations-shared
  To pin each of the num_node_pools node pools to its own reservation sub-block, set reservation_subblocks (map of key,
  e.g. "02-0001", to RESERVATION/reservationBlocks/BLOCK/reservationSubBlocks/SUBBLOCK). With pin_to_subblocks = true,
  gcluster create/deploy proposes free sub-blocks and saves the map to the deployment file; see README.
  EOT
  type = object({
    consume_reservation_type = string
    specific_reservations = optional(list(object({
      name                  = string
      project               = optional(string)
      reservation_subblocks = optional(map(string))
      pin_to_subblocks      = optional(bool)
    })))
  })
  default = {
    consume_reservation_type = "NO_RESERVATION"
    specific_reservations    = []
  }
  validation {
    condition     = contains(["NO_RESERVATION", "ANY_RESERVATION", "SPECIFIC_RESERVATION"], var.reservation_affinity.consume_reservation_type)
    error_message = "Accepted values are: {NO_RESERVATION, ANY_RESERVATION, SPECIFIC_RESERVATION}"
  }
  validation {
    condition = alltrue([
      for k in keys(coalesce(try(var.reservation_affinity.specific_reservations[0].reservation_subblocks, null), {})) :
      can(regex("^[a-z0-9]([-a-z0-9]*[a-z0-9])?$", k))
    ])
    error_message = "reservation_subblocks keys must contain only lowercase letters, digits and hyphens, and must start and end with a letter or digit."
  }
  validation {
    condition = alltrue([
      for p in values(coalesce(try(var.reservation_affinity.specific_reservations[0].reservation_subblocks, null), {})) :
      can(regex("^[a-z0-9-]+/reservationBlocks/[a-z0-9-]+/reservationSubBlocks/[a-z0-9-]+$", p))
    ])
    error_message = "Each reservation_subblocks value must have the format RESERVATION/reservationBlocks/BLOCK/reservationSubBlocks/SUBBLOCK."
  }
  validation {
    condition = (
      length(distinct(values(coalesce(try(var.reservation_affinity.specific_reservations[0].reservation_subblocks, null), {})))) ==
      length(coalesce(try(var.reservation_affinity.specific_reservations[0].reservation_subblocks, null), {}))
    )
    error_message = "reservation_subblocks must not map two keys to the same sub-block."
  }
  validation {
    condition = alltrue([
      for r in coalesce(var.reservation_affinity.specific_reservations, []) :
      (length(coalesce(r.reservation_subblocks, {})) == 0 && !coalesce(r.pin_to_subblocks, false)) || (
        var.reservation_affinity.consume_reservation_type == "SPECIFIC_RESERVATION" &&
        length(var.reservation_affinity.specific_reservations) == 1 &&
        !strcontains(r.name, "/") &&
        alltrue([for p in values(coalesce(r.reservation_subblocks, {})) : startswith(p, "${r.name}/reservationBlocks/")])
      )
    ])
    error_message = "reservation_subblocks and pin_to_subblocks require consume_reservation_type = SPECIFIC_RESERVATION, exactly one specific reservation whose name is the bare reservation name (no '/'), and every reservation_subblocks value must start with '<that name>/reservationBlocks/'."
  }
  validation {
    condition = alltrue([
      for r in coalesce(var.reservation_affinity.specific_reservations, []) :
      !coalesce(r.pin_to_subblocks, false) || length(coalesce(r.reservation_subblocks, {})) > 0
    ])
    error_message = "pin_to_subblocks requires a non-empty reservation_subblocks. gcluster create/deploy proposes and saves it; when using Terraform without gcluster, set reservation_subblocks yourself."
  }
}

variable "host_maintenance_interval" {
  description = "Specifies the frequency of planned maintenance events."
  type        = string
  default     = ""
  nullable    = false
  validation {
    condition     = contains(["", "PERIODIC", "AS_NEEDED"], var.host_maintenance_interval)
    error_message = "Invalid host_maintenance_interval value. Must be PERIODIC, AS_NEEDED or the empty string"
  }
}

variable "initial_node_count" {
  description = "The initial number of nodes for the pool. In regional clusters, this is the number of nodes per zone. Changing this setting after node pool creation will not make any effect. It cannot be set with static_node_count and must be set to a value between autoscaling_total_min_nodes and autoscaling_total_max_nodes."
  type        = number
  default     = null
}

variable "gke_version" {
  description = "GKE version"
  type        = string
}

variable "max_pods_per_node" {
  description = "The maximum number of pods per node in this node pool. This will force replacement."
  type        = number
  default     = null
}

variable "upgrade_settings" {
  description = <<-EOT
  Defines node pool upgrade settings. It is highly recommended that you define all max_surge and max_unavailable.
  If max_surge is not specified, it would be set to a default value of 0.
  If max_unavailable is not specified, it would be set to a default value of 1.  
  EOT
  type = object({
    strategy        = string
    max_surge       = optional(number)
    max_unavailable = optional(number)
  })
  default = {
    strategy        = "SURGE"
    max_surge       = 0
    max_unavailable = 1
  }
}

variable "run_workload_script" {
  description = "If true, runs a local Python helper script (installing pyyaml via pip3) to generate a sample workload manifest with the rxdm sidecar injected. Only runs when machine_type is a3-highgpu-8g or a3-megagpu-8g."
  type        = bool
  default     = true
}

variable "install_gpu_direct_manifests" {
  description = "If true, automatically downloads and applies GPUDirect (NCCL and NRI) manifests from GitHub for A3 High/Mega GPUs. Set to false if you are applying these manifests manually."
  type        = bool
  default     = true
}

variable "enable_queued_provisioning" {
  description = "If true, enables Dynamic Workload Scheduler and adds the cloud.google.com/gke-queued taint to the node pool. This cannot be true if `accelerator_topology_mode` is set to `PROVISION_ONLY`."
  type        = bool
  default     = false
}

variable "enable_flex_start" {
  description = <<-EOT
  If true, start the node pool with Flex Start provisioning model.
  To learn more about flex-start mode, please refer to
  https://cloud.google.com/kubernetes-engine/docs/how-to/dws-flex-start-training and
  https://cloud.google.com/kubernetes-engine/docs/how-to/provisioningrequest
  EOT
  type        = bool
  default     = false
}

variable "best_effort_provisioning" {
  description = <<-EOT
  Enables GKE best-effort provisioning when the node pool is created, similar to
  `gcloud container node-pools create --enable-best-effort-provision --min-provision-nodes`.
  Creation succeeds once `min_provision_nodes` nodes per zone are running (no minimum is sent if unset),
  and GKE keeps creating the remaining nodes as capacity becomes available. `enabled` defaults to true.
  Only applies at creation; later changes are ignored. Not supported for TPU node pools or with
  `placement_policy`. See the module README for details.
  EOT
  type = object({
    enabled             = optional(bool, true)
    min_provision_nodes = optional(number)
  })
  default = null

  validation {
    condition = (
      try(var.best_effort_provisioning.min_provision_nodes, null) == null ||
      try(var.best_effort_provisioning.min_provision_nodes >= 0 && floor(var.best_effort_provisioning.min_provision_nodes) == var.best_effort_provisioning.min_provision_nodes, false)
    )
    error_message = "best_effort_provisioning.min_provision_nodes must be a whole number greater than or equal to 0."
  }
}

variable "max_run_duration" {
  description = "The duration (in whole seconds) of the instance. Instance will run and be terminated after then."
  type        = number
  default     = null
}

variable "enable_private_nodes" {
  description = "Whether nodes have internal IP addresses only."
  type        = bool
  default     = true
}

variable "num_node_pools" {
  description = "Number of node pools to create. This is same as num_slices."
  type        = number
  default     = 1
}

variable "num_slices" {
  description = "Number of TPUs slices to create. This is same as num_node_pools."
  type        = number
  default     = 1
}

variable "enable_numa_aware_scheduling" {
  description = "Enable [NUMA-aware](https://cloud.google.com/kubernetes-engine/distributed-cloud/bare-metal/docs/vm-runtime/numa) scheduling."
  type        = bool
  default     = false
}

variable "enable_dranet" {
  type        = bool
  default     = false
  description = "Enable GKE managed Dynamic Resource Allocation (DRA) driver for networking (DRANET) and Accelerator Network Profile (ANP). When set to true, this enables the driver for supported GPU/TPU nodes on GKE 1.34.1-gke.1829001 or later when Dataplane V2 is enabled on the cluster."
}

variable "accelerator_network_profile" {
  type        = string
  default     = null
  description = <<-EOT
    Accelerator Network Profile (ANP) to configure when `enable_dranet` is true.
    Supported values are `"auto"` and `"auto-share"`. If null and `enable_dranet` is true, defaults to `"auto-share"`
    on supported existing RDMA GPU and TPU platforms (`a3-ultragpu-8g`, `a3-ultragpu-8g-nolssd`, `a4-highgpu-8g`,
    `a4-highgpu-8g-lowmem`, `a4x-highgpu-4g`, `a4x-highgpu-4g-nolssd`, `ct6e-standard-1t`, `ct6e-standard-4t`,
    `ct6e-standard-8t`, `tpu7-standard-4t`, and `tpu7x-standard-4t`), and `"auto"` on all other DRANET-supported
    platforms (including newer shapes such as `a4x-maxgpu-4g-metal` and `a5x-highgpu-4g-metal` that already share the
    default VPC under `"auto"`, and `a3-highgpu-8g` / `a3-megagpu-8g` which must remain on `"auto"`).
    `"auto-share"` attaches secondary host/DCN gVNICs to GKE-managed subnetworks in the cluster's default VPC
    (enabling Multi-NIC storage access such as Managed Lustre and avoiding extra VPC quota consumption).
    Set explicitly to `"auto"` on a new pool if you need isolated secondary VPCs (for example, under restrictive Shared VPC subnet policies).
    Only applies at creation; later changes are ignored via `lifecycle.ignore_changes` to prevent Day-2 node pool recreation.
  EOT

  validation {
    condition     = var.accelerator_network_profile == null || contains(["auto", "auto-share"], var.accelerator_network_profile)
    error_message = "accelerator_network_profile must be 'auto', 'auto-share', or null."
  }

  validation {
    condition     = var.accelerator_network_profile == null || var.enable_dranet != false
    error_message = "accelerator_network_profile can only be set when enable_dranet is true."
  }

  validation {
    condition = var.accelerator_network_profile != "auto-share" || contains([
      "a3-ultragpu-8g",
      "a3-ultragpu-8g-nolssd",
      "a4-highgpu-8g",
      "a4-highgpu-8g-lowmem",
      "a4x-highgpu-4g",
      "a4x-highgpu-4g-nolssd",
      "ct6e-standard-1t",
      "ct6e-standard-4t",
      "ct6e-standard-8t",
      "tpu7-standard-4t",
      "tpu7x-standard-4t",
    ], var.machine_type)
    error_message = "accelerator_network_profile 'auto-share' is only supported on a3-ultragpu-8g, a3-ultragpu-8g-nolssd, a4-highgpu-8g, a4-highgpu-8g-lowmem, a4x-highgpu-4g, a4x-highgpu-4g-nolssd, ct6e-standard-1t/4t/8t, tpu7-standard-4t, and tpu7x-standard-4t. Use 'auto' for newer platforms that share the default VPC by default (e.g., a4x-maxgpu-4g-metal, a5x-highgpu-4g-metal) and for a3-highgpu-8g / a3-megagpu-8g."
  }
}

variable "autoscaling_min_node_count" {
  # NOTE: This variable is currently only required for deploying TPU DWS Flex clusters
  description = "Minimum number of nodes per zone in the NodePool. Cannot be used with autoscaling_total_min_nodes."
  type        = number
  default     = null
}

variable "autoscaling_max_node_count" {
  # NOTE: This variable is currently only required for deploying TPU DWS Flex clusters
  description = "Maximum number of nodes per zone in the NodePool. Cannot be used with autoscaling_total_max_nodes."
  type        = number
  default     = null
}

variable "linux_node_config" {
  description = "Linux node configuration (e.g., sysctls, hugepages)."
  type = object({
    sysctls = optional(map(string), {
      "net.ipv4.tcp_rmem" = "4096 87380 16777216"
      "net.ipv4.tcp_wmem" = "4096 16384 16777216"
    })
    hugepages_config = optional(object({
      hugepage_size_2m = optional(number)
      hugepage_size_1g = optional(number)
    }))
  })
  default  = {}
  nullable = false
}

variable "accelerator_topology_mode" {
  description = "The accelerator topology mode for the resource policy. It accepts values like `PROVISION_ONLY` or `AUTO_CONNECT`. Note that `enable_queued_provisioning` (DWS) is not supported when `accelerator_topology_mode` is set to `PROVISION_ONLY`."
  type        = string
  default     = null
}

variable "machine_configs" {
  description = "Definition of GCE machine types and counts"
  type        = any
  default     = {}
}

variable "dranet_device_class_name" {
  type        = string
  default     = null
  description = "DRA device class name. If null, automatically detected based on machine type. Default is mrdma.google.com (RDMA) for RDMA-supported machines, netdev.google.com for others."
}

variable "install_dranet_template" {
  type        = bool
  default     = true
  description = "If true, automatically deploys the DRANET ResourceClaimTemplate. The compiler automatically overrides this to false for subsequent node pools in the same cluster if they use the same device class."
}


variable "dranet_allocation_mode" {
  type        = string
  default     = "All"
  description = "Allocation mode for the auto-applied DRANET ResourceClaimTemplate (e.g., 'All' or 'ExactCount')."
}

variable "dranet_device_count" {
  type        = number
  default     = null
  description = "Device count for the auto-applied DRANET ResourceClaimTemplate. Required if dranet_allocation_mode is 'ExactCount'."
}

variable "enable_confidential_nodes" {
  description = "Enable Confidential Nodes for this node pool."
  type        = bool
  default     = false
}

variable "confidential_instance_type" {
  description = "The type of technology used by the confidential nodes (e.g., SEV, SEV_SNP, TDX). Leave null for default."
  type        = string
  default     = null
}

variable "enable_confidential_storage" {
  description = "Enable Confidential Storage on the node pool. Node boot disks will be encrypted using keys protected by the Confidential VM."
  type        = bool
  default     = false
}

variable "boot_disk_kms_key" {
  description = "The Customer Managed Encryption Key (CMEK) used to encrypt the boot disks of the GKE nodes. Required if enable_confidential_storage is true."
  type        = string
  default     = null
}
