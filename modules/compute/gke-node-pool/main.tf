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

locals {
  # This label allows for billing report tracking based on module.
  labels = merge(var.labels, { ghpc_module = "gke-node-pool", ghpc_role = "compute" })
}

locals {
  upgrade_settings = {
    strategy        = var.upgrade_settings.strategy
    max_surge       = coalesce(var.upgrade_settings.max_surge, 0)
    max_unavailable = coalesce(var.upgrade_settings.max_unavailable, 1)
  }
}

module "gpu" {
  source = "../../internal/gpu-definition"

  machine_type      = var.machine_type
  guest_accelerator = var.guest_accelerator
  machine_configs   = var.machine_configs
}

locals {
  guest_accelerator = module.gpu.guest_accelerator

  has_gpu                       = length(local.guest_accelerator) > 0
  allocatable_gpu_per_node      = local.has_gpu ? max(local.guest_accelerator[*].count...) : -1
  is_static_node_pool_with_gpus = var.static_node_count != null && local.allocatable_gpu_per_node != -1
  static_gpu_count              = local.is_static_node_pool_with_gpus ? var.static_node_count * local.allocatable_gpu_per_node : 0
  gpu_taint = local.has_gpu ? [{
    key    = "nvidia.com/gpu"
    value  = "present"
    effect = "NO_SCHEDULE"
  }] : []

  is_accelerator = local.has_gpu || module.tpu.is_tpu
  is_dranet_supported_machine = (
    startswith(var.machine_type, "a3-") ||
    startswith(var.machine_type, "a4-") ||
    startswith(var.machine_type, "a4x-") ||
    startswith(var.machine_type, "a5x-") ||
    startswith(var.machine_type, "ct6e-") ||
    startswith(var.machine_type, "tpu7x-")
  )
  is_dataplane_v2_enabled = data.google_container_cluster.gke_cluster.datapath_provider == "ADVANCED_DATAPATH"
  enable_dranet_actual    = var.enable_dranet != null ? var.enable_dranet : (local.is_accelerator && local.is_dranet_supported_machine && local.is_dranet_compatible && length(var.additional_networks) == 0 && local.is_dataplane_v2_enabled)
  # Keep in sync with metadata.yaml and accelerator_network_profile description in variables.tf.
  is_auto_share_supported_machine = contains([
    "a3-ultragpu-8g",
    "a3-ultragpu-8g-nolssd",
    "a4-highgpu-8g",
    "a4-highgpu-8g-lowmem",
    "a4x-highgpu-4g",
    "a4x-highgpu-4g-nolssd",
    "ct6e-standard-1t",
    "ct6e-standard-4t",
    "ct6e-standard-8t",
    "tpu7x-standard-4t",
  ], var.machine_type)
  accelerator_network_profile_default = local.is_auto_share_supported_machine ? "auto-share" : "auto"
  accelerator_network_profile_actual  = local.enable_dranet_actual ? coalesce(var.accelerator_network_profile, local.accelerator_network_profile_default) : null

  # Keep in sync with isMellanoxRdmaMachine in pkg/config/expand.go.
  is_mellanox_rdma_machine = (
    startswith(var.machine_type, "a3-ultragpu-") ||
    startswith(var.machine_type, "a4-") ||
    startswith(var.machine_type, "a4x-") ||
    startswith(var.machine_type, "a5x-")
  )

  # Custom node image (image_type = CUSTOM_CONTAINERD).
  use_node_image_config = var.node_image_config != null

  dranet_device_class_name_default = local.is_mellanox_rdma_machine ? "mrdma.google.com" : "netdev.google.com"
  dranet_device_class_name_actual  = coalesce(var.dranet_device_class_name, local.dranet_device_class_name_default)

  dranet_template_names = {
    "mrdma.google.com"  = "default-rdma"
    "netdev.google.com" = "default-netdev"
  }
  dranet_template_name_actual = lookup(local.dranet_template_names, local.dranet_device_class_name_actual, "default-dranet-${replace(local.dranet_device_class_name_actual, ".", "-")}")
  dranet_device_count_actual  = var.dranet_device_count != null ? var.dranet_device_count : 1


  autoscale_set    = var.autoscaling_total_min_nodes != 0 || var.autoscaling_total_max_nodes != 1000
  static_node_set  = var.static_node_count != null
  initial_node_set = try(var.initial_node_count > 0, false)

  best_effort_enabled = try(var.best_effort_provisioning.enabled, false)
  # The provider doesn't send min_provision_nodes when it's unset, so no minimum applies.
  best_effort_min_nodes = coalesce(try(var.best_effort_provisioning.min_provision_nodes, null), 0)

  module_unique_id = replace(lower(var.internal_ghpc_module_id), "/[^a-z0-9\\-]/", "")
  pool_name_prefix = coalesce(var.name, join("-", [var.machine_type, local.module_unique_id]))

  # When reservation_affinity.specific_reservations[0].reservation_subblocks is set, node pools are
  # created by subblock_node_pool (one per key) and node_pool creates none. When it is empty,
  # node_pool behaves exactly as before.
  reservation_subblocks     = coalesce(try(var.reservation_affinity.specific_reservations[0].reservation_subblocks, null), {})
  use_reservation_subblocks = length(local.reservation_subblocks) > 0

  # Merge all Kubernetes labels
  # Note: cloud.google.com/gke-queued is added manually because while GKE
  # automatically applies the taint, the label is required for workloads
  # using nodeSelectors to correctly target these provisioned nodes.
  kubernetes_labels = merge(
    var.kubernetes_labels,
    module.tpu.kubernetes_label,
    var.enable_queued_provisioning ? { "cloud.google.com/gke-queued" = "true" } : {},
    local.enable_dranet_actual ? {
      "cloud.google.com/gke-networking-dra-driver" = "true"
      # GKE adds this label to the node pool when accelerator_network_profile is
      # set (e.g., "auto" or "auto-share"). Declare it so Terraform doesn't try to
      # remove it when labels are not ignored (reconfigure_ignores "-node_config[0].labels").
      "gke.networks.io/accelerator-network-profile" = local.accelerator_network_profile_actual
    } : {}
  )
}


locals {
  cluster_id_parts = split("/", var.cluster_id)
  cluster_name     = local.cluster_id_parts[5]
  cluster_location = local.cluster_id_parts[3]
}

module "tpu" {
  source = "../../internal/tpu-definition"

  machine_type     = var.machine_type
  placement_policy = var.placement_policy
  machine_configs  = var.machine_configs
}


data "google_container_cluster" "gke_cluster" {
  name     = local.cluster_name
  location = local.cluster_location
}

# node_pool and subblock_node_pool must stay identical except for: count / for_each, name,
# reservation_affinity.values and the sub-block checks. Update both resources together.
resource "google_container_node_pool" "node_pool" {
  provider = google-beta

  count = local.use_reservation_subblocks ? 0 : max(var.num_node_pools, var.num_slices)

  name           = (max(var.num_node_pools, var.num_slices) == 1) ? local.pool_name_prefix : join("-", [local.pool_name_prefix, count.index])
  cluster        = var.cluster_id
  node_locations = var.zones
  version        = var.gke_version

  node_count                = var.static_node_count
  ignore_node_count_changes = var.ignore_node_count_changes
  # Per-zone limits (min_node_count/max_node_count) are required to workaround a
  # Terraform provider bug when using TPU Flex Start.
  dynamic "autoscaling" {
    for_each = local.static_node_set ? [] : [1]
    content {
      min_node_count       = var.autoscaling_min_node_count
      max_node_count       = var.autoscaling_max_node_count
      total_min_node_count = (var.autoscaling_min_node_count != null || var.autoscaling_max_node_count != null) ? null : var.autoscaling_total_min_nodes
      total_max_node_count = (var.autoscaling_min_node_count != null || var.autoscaling_max_node_count != null) ? null : var.autoscaling_total_max_nodes
      location_policy      = "ANY"
    }
  }

  initial_node_count = var.initial_node_count

  max_pods_per_node = var.max_pods_per_node

  management {
    auto_repair  = var.auto_repair
    auto_upgrade = var.auto_upgrade
  }

  upgrade_settings {
    strategy        = local.upgrade_settings.strategy
    max_surge       = local.upgrade_settings.max_surge
    max_unavailable = local.upgrade_settings.max_unavailable
  }

  # GKE 1.37+ requires custom image (CUSTOM_CONTAINERD) node pools to have a
  # node pool maintenance exclusion until end of support.
  dynamic "maintenance_policy" {
    for_each = var.maintenance_exclusion_until_end_of_support ? [1] : []
    content {
      exclusion_until_end_of_support {
        enabled = true
      }
    }
  }

  dynamic "placement_policy" {
    for_each = var.placement_policy.type != null ? [1] : []
    content {
      type         = var.placement_policy.type
      policy_name  = var.placement_policy.name
      tpu_topology = module.tpu.is_tpu ? var.placement_policy.tpu_topology : null
    }
  }

  dynamic "queued_provisioning" {
    for_each = var.enable_queued_provisioning ? [1] : []
    content {
      enabled = true
    }
  }

  # Only rendered when enabled: every field in this block forces replacement,
  # so an always-present block would recreate existing node pools.
  dynamic "best_effort_provisioning" {
    for_each = local.best_effort_enabled ? [1] : []
    content {
      enabled             = true
      min_provision_nodes = try(var.best_effort_provisioning.min_provision_nodes, null)
    }
  }

  node_config {
    disk_size_gb                = var.disk_size_gb
    disk_type                   = var.disk_type
    storage_pools               = (var.disk_storage_pool != null && var.disk_storage_pool != "") ? [var.disk_storage_pool] : null
    resource_labels             = local.labels
    labels                      = local.kubernetes_labels
    service_account             = var.service_account_email
    oauth_scopes                = var.service_account_scopes
    machine_type                = var.machine_type
    spot                        = var.spot
    image_type                  = var.image_type
    flex_start                  = var.enable_flex_start
    max_run_duration            = var.max_run_duration != null ? "${var.max_run_duration}s" : null
    enable_confidential_storage = var.enable_confidential_storage
    boot_disk_kms_key           = var.boot_disk_kms_key

    dynamic "node_image_config" {
      for_each = local.use_node_image_config ? [var.node_image_config] : []
      content {
        image         = node_image_config.value.image
        image_project = node_image_config.value.image_project
      }
    }

    dynamic "guest_accelerator" {
      for_each = local.guest_accelerator
      iterator = ga
      content {
        type  = coalesce(ga.value.type, try(local.generated_guest_accelerator[0].type, ""))
        count = coalesce(try(ga.value.count, 0) > 0 ? ga.value.count : try(local.generated_guest_accelerator[0].count, "0"))

        gpu_partition_size = try(ga.value.gpu_partition_size, null)

        dynamic "gpu_driver_installation_config" {
          # in case user did not specify guest_accelerator settings, we need a try to default to []
          for_each = try([ga.value.gpu_driver_installation_config], [{ gpu_driver_version = "DEFAULT" }])
          iterator = gdic
          content {
            gpu_driver_version = gdic.value.gpu_driver_version
          }
        }

        dynamic "gpu_sharing_config" {
          for_each = try(ga.value.gpu_sharing_config == null, true) ? [] : [ga.value.gpu_sharing_config]
          iterator = gsc
          content {
            gpu_sharing_strategy       = gsc.value.gpu_sharing_strategy
            max_shared_clients_per_gpu = gsc.value.max_shared_clients_per_gpu
          }
        }
      }
    }

    dynamic "taint" {
      for_each = concat(var.taints, local.gpu_taint, module.tpu.tpu_taint)
      content {
        key    = taint.value.key
        value  = taint.value.value
        effect = taint.value.effect
      }
    }

    dynamic "ephemeral_storage_local_ssd_config" {
      for_each = local.local_ssd_config.local_ssd_count_ephemeral_storage != null ? [1] : []
      content {
        local_ssd_count = local.local_ssd_config.local_ssd_count_ephemeral_storage
      }
    }

    dynamic "local_nvme_ssd_block_config" {
      for_each = local.local_ssd_config.local_ssd_count_nvme_block != null ? [1] : []
      content {
        local_ssd_count = local.local_ssd_config.local_ssd_count_nvme_block
      }
    }

    shielded_instance_config {
      enable_secure_boot          = var.enable_secure_boot
      enable_integrity_monitoring = true
    }

    dynamic "confidential_nodes" {
      for_each = var.enable_confidential_nodes ? [1] : []
      content {
        enabled                    = true
        confidential_instance_type = var.confidential_instance_type
      }
    }


    dynamic "gcfs_config" {
      for_each = var.enable_gcfs ? [1] : []
      content {
        enabled = true
      }
    }

    gvnic {
      enabled = var.image_type == "COS_CONTAINERD"
    }

    dynamic "advanced_machine_features" {
      for_each = local.set_threads_per_core ? [1] : []
      content {
        threads_per_core = local.threads_per_core # relies on threads_per_core_calc.tf
      }
    }

    # Implied by Workload Identity
    workload_metadata_config {
      mode = "GKE_METADATA"
    }
    # Implied by workload identity.
    metadata = {
      "disable-legacy-endpoints" = "true"
    }

    linux_node_config {
      sysctls = var.linux_node_config.sysctls
      hugepages_config {
        hugepage_size_2m = try(var.linux_node_config.hugepages_config.hugepage_size_2m, null)
        hugepage_size_1g = try(var.linux_node_config.hugepages_config.hugepage_size_1g, null)
      }
    }

    reservation_affinity {
      consume_reservation_type = var.reservation_affinity.consume_reservation_type
      key                      = local.is_valid_reservation ? local.reservation_resource_api_label : null
      values                   = local.is_valid_reservation ? (var.is_reservation_active ? local.active_reservation_values : local.default_reservation_values) : null
    }

    dynamic "host_maintenance_policy" {
      for_each = var.host_maintenance_interval != "" ? [1] : []
      content {
        maintenance_interval = var.host_maintenance_interval
      }
    }

    kubelet_config {
      cpu_manager_policy = var.enable_numa_aware_scheduling ? "static" : null
      dynamic "topology_manager" {
        for_each = var.enable_numa_aware_scheduling ? [1] : []
        content {
          policy = "restricted"
        }
      }
      dynamic "memory_manager" {
        for_each = var.enable_numa_aware_scheduling ? [1] : []
        content {
          policy = "Static"
        }
      }
    }
  }

  network_config {
    accelerator_network_profile = local.accelerator_network_profile_actual
    dynamic "additional_node_network_configs" {
      for_each = var.additional_networks

      content {
        network    = additional_node_network_configs.value.network
        subnetwork = additional_node_network_configs.value.subnetwork
      }
    }

    enable_private_nodes = var.enable_private_nodes
  }

  timeouts {
    create = var.timeout_create
    update = var.timeout_update
    delete = var.timeout_delete
  }

  lifecycle {
    ignore_changes = [
      node_config[0].labels,
      # Ignore resource_labels to prevent node pool replacement on blueprint/metadata renames
      node_config[0].resource_labels,
      initial_node_count,
      # Ignore local/ephemeral ssd configs as they are tied to machine types.
      node_config[0].ephemeral_storage_local_ssd_config,
      node_config[0].local_nvme_ssd_block_config,
      # Suppress GKE API read drift where type="COMPACT" is omitted on GET
      placement_policy[0].type,
      # Best-effort provisioning only applies at creation and forces replacement,
      # so changing it must never recreate an existing node pool.
      best_effort_provisioning,
      # Accelerator network profile only applies at creation and forces replacement,
      # so changing the default or overriding it must never recreate an existing node pool.
      network_config[0].accelerator_network_profile,
    ]
    precondition {
      condition     = !(length(compact(local.input_reservation_suffixes)) > 0 && length((var.zones != null ? var.zones : [])) == 0)
      error_message = "var.zones must be explicitly provided when using an extended reservation block."
    }
    precondition {
      condition     = local.use_node_image_config == (upper(var.image_type) == "CUSTOM_CONTAINERD")
      error_message = "node_image_config must be set only if image_type is CUSTOM_CONTAINERD."
    }
    precondition {
      condition     = var.disk_storage_pool == null || var.disk_storage_pool == "" || can(regex("^hyperdisk-", lower(var.disk_type)))
      error_message = "Storage pools are only supported with Hyperdisks. You must specify a valid hyperdisk disk_type."
    }
    precondition {
      condition     = var.disk_type == null || !startswith(lower(var.disk_type), "hyperdisk-") || lower(var.disk_type) == "hyperdisk-balanced"
      error_message = "When using Hyperdisks for boot disks, only hyperdisk-balanced is supported."
    }
    precondition {
      condition     = var.disk_type == null || lower(var.disk_type) != "hyperdisk-balanced" || var.disk_size_gb == null || var.disk_size_gb >= 4
      error_message = "The minimum capacity for hyperdisk-balanced is 4 GB."
    }
    precondition {
      condition     = (var.max_pods_per_node == null) || (data.google_container_cluster.gke_cluster.networking_mode == "VPC_NATIVE")
      error_message = "max_pods_per_node does not work on `routes-based` clusters, that don't have IP Aliasing enabled."
    }
    precondition {
      condition     = !local.static_node_set || !local.autoscale_set
      error_message = "static_node_count cannot be set with either autoscaling_total_min_nodes or autoscaling_total_max_nodes."
    }
    precondition {
      condition     = !local.static_node_set || !local.initial_node_set
      error_message = "initial_node_count cannot be set with static_node_count."
    }
    precondition {
      condition     = !local.initial_node_set || (coalesce(var.initial_node_count, 0) >= var.autoscaling_total_min_nodes && coalesce(var.initial_node_count, 0) <= var.autoscaling_total_max_nodes)
      error_message = "initial_node_count must be between autoscaling_total_min_nodes and autoscaling_total_max_nodes included."
    }
    precondition {
      condition     = !(coalesce(local.local_ssd_config.local_ssd_count_ephemeral_storage, 0) > 0 && coalesce(local.local_ssd_config.local_ssd_count_nvme_block, 0) > 0)
      error_message = "Only one of local_ssd_count_ephemeral_storage or local_ssd_count_nvme_block can be set to a non-zero value."
    }
    precondition {
      condition = (
        (var.reservation_affinity.consume_reservation_type != "SPECIFIC_RESERVATION" && local.input_specific_reservations_count == 0) ||
        (var.reservation_affinity.consume_reservation_type == "SPECIFIC_RESERVATION" && local.input_specific_reservations_count == 1)
      )
      error_message = <<-EOT
      When using NO_RESERVATION or ANY_RESERVATION as the `consume_reservation_type`, `specific_reservations` cannot be set.
      On the other hand, with SPECIFIC_RESERVATION you must set `specific_reservations`.
      EOT
    }
    precondition {
      condition = (
        (local.input_specific_reservations_count == 0) ||
        (((length(local.verified_specific_reservations) > 0 && length(local.verified_specific_reservations) == length(toset(var.zones != null ? var.zones : []))) || !var.is_reservation_active) &&
        length(local.specific_reservation_requirement_violations) == 0)
      )
      error_message = <<-EOT
      Check if your reservation is configured correctly:
      - A reservation with the name must exist in the specified project and all of the specified zones (var.zones must be explicitly provided when var.is_reservation_active is true)

      - Its consumption type must be "specific"
      %{for property in local.specific_reservation_requirement_violations}
      - ${local.specific_reservation_requirement_violation_messages[property]}
      %{endfor}
      EOT
    }
    precondition {
      condition     = contains(["SURGE"], local.upgrade_settings.strategy)
      error_message = "Only SURGE strategy is supported"
    }
    precondition {
      condition     = local.upgrade_settings.max_unavailable >= 0
      error_message = "max_unavailable should be set to 0 or greater"
    }
    precondition {
      condition     = local.upgrade_settings.max_surge >= 0
      error_message = "max_surge should be set to 0 or greater"
    }
    precondition {
      condition     = local.upgrade_settings.max_unavailable > 0 || local.upgrade_settings.max_surge > 0
      error_message = "At least one of max_unavailable or max_surge must greater than 0"
    }
    precondition {
      condition     = var.placement_policy.type != "COMPACT" || (var.zones != null ? (length(var.zones) == 1) : false)
      error_message = "Compact placement is only available for node pools operating in a single zone."
    }
    precondition {
      condition     = var.placement_policy.type != "COMPACT" || local.upgrade_settings.strategy != "BLUE_GREEN"
      error_message = "Compact placement is not supported with blue-green upgrades."
    }
    precondition {
      condition     = !(var.enable_queued_provisioning == true && var.placement_policy.type == "COMPACT" && !module.tpu.is_tpu)
      error_message = "placement_policy cannot be COMPACT when enable_queued_provisioning is true, unless using TPUs."
    }
    precondition {
      condition     = !(var.enable_queued_provisioning == true && var.reservation_affinity.consume_reservation_type != "NO_RESERVATION")
      error_message = "reservation_affinity should be NO_RESERVATION when enable_queued_provisioning is true."
    }
    precondition {
      condition     = !(var.enable_queued_provisioning == true && var.autoscaling_total_min_nodes != 0)
      error_message = "autoscaling_total_min_nodes should be 0 when enable_queued_provisioning is true."
    }
    precondition {
      condition     = !(var.num_node_pools > 1 && var.num_slices > 1)
      error_message = "num_node_pools is for CPUs and GPUS, and num_slices is for TPUs. Both cannot be set at the same time to create a group of identical nodepools / slices."
    }
    precondition {
      condition     = !(var.num_node_pools == 0 && var.num_slices == 0)
      error_message = "Either num_node_pools (for CPUs and GPUS) or num_slices (for TPUs) should be set to a positive integer value."
    }
    precondition {
      condition     = !(var.num_node_pools < 0 || var.num_slices < 0)
      error_message = "Negative integer value of num_node_pools or num_slices is not valid. Please use a positive integer value to set num_node_pools for CPUs and GPUS, and num_slices for TPUs."
    }
    precondition {
      condition     = var.enable_flex_start == true ? (var.auto_repair == false) : true
      error_message = "enable_flex_start needs node auto_repair set to false."
    }
    precondition {
      condition     = var.enable_flex_start == true ? (var.static_node_count == null) : true
      error_message = "enable_flex_start does not work with static_node_count. static_node_count should be set to null."
    }
    precondition {
      condition     = var.enable_flex_start == true ? (var.reservation_affinity.consume_reservation_type == "NO_RESERVATION") : true
      error_message = "enable_flex_start requires reservation_affinity.consume_reservation_type to be 'NO_RESERVATION'."
    }
    precondition {
      condition     = !(var.enable_flex_start && var.spot)
      error_message = "Both enable_flex_start and spot consumption option cannot be set to true at the same time."
    }
    precondition {
      condition     = !(var.enable_queued_provisioning && var.spot)
      error_message = "Both enable_queued_provisioning and spot consumption option cannot be set to true at the same time."
    }
    precondition {
      condition     = var.spot == true ? (var.reservation_affinity.consume_reservation_type == "NO_RESERVATION") : true
      error_message = "Spot consumption option only works with reservation_affinity consume_reservation_type NO_RESERVATION."
    }
    precondition {
      condition     = !(var.accelerator_topology_mode == "PROVISION_ONLY" && try(var.reservation_affinity.consume_reservation_type, "") != "SPECIFIC_RESERVATION")
      error_message = "PROVISION_ONLY accelerator topology mode is only supported on GKE node pools configured with SPECIFIC_RESERVATION reservation affinity."
    }
    precondition {
      condition = var.is_reservation_active || (
        (var.static_node_count == null || var.static_node_count == 0) &&
        (var.autoscaling_min_node_count == null || var.autoscaling_min_node_count == 0) &&
        (var.autoscaling_max_node_count == null || var.autoscaling_max_node_count == 0) &&
        (var.initial_node_count == null || var.initial_node_count == 0)
      )
      error_message = "When is_reservation_active is set to false, static_node_count, autoscaling_min_node_count, autoscaling_max_node_count, and initial_node_count must all be either null or 0."
    }
    precondition {
      condition     = !(var.enable_flex_start && try(var.placement_policy.type == "COMPACT", false) && !module.tpu.is_tpu && !can(regex("^(a3-ultragpu-|a4-|h4d-)", var.machine_type)))
      error_message = "Compact placement with DWS Flex start is only supported for A3 Ultra, A4, and H4D machine types."
    }
    precondition {
      condition     = !var.enable_confidential_storage || (var.boot_disk_kms_key != null && var.boot_disk_kms_key != "")
      error_message = "A valid boot_disk_kms_key must be provided when enable_confidential_storage is true to satisfy GKE Confidential Storage requirements."
    }
    precondition {
      condition     = !var.enable_confidential_storage || (var.disk_type != null && can(regex("^hyperdisk", var.disk_type)))
      error_message = "Confidential Storage (enable_confidential_storage = true) is only supported on Hyperdisks. Please set disk_type to 'hyperdisk-balanced' or another hyperdisk type."
    }
    precondition {
      condition     = !(local.best_effort_enabled && module.tpu.is_tpu)
      error_message = "best_effort_provisioning is not supported for TPU node pools."
    }
    precondition {
      condition     = !(local.best_effort_enabled && try(var.placement_policy.type, null) != null)
      error_message = "best_effort_provisioning cannot be used with placement_policy. GKE does not support best-effort provisioning on node pools that use a placement policy, including workload policies."
    }
    precondition {
      condition     = !local.best_effort_enabled || local.best_effort_min_nodes <= coalesce(var.static_node_count, var.initial_node_count, 0)
      error_message = "best_effort_provisioning.min_provision_nodes cannot be larger than the per-zone node count the node pool is created with: static_node_count, or initial_node_count for autoscaling node pools (0 if neither is set)."
    }
    # Guards direct Terraform callers passing explicit enable_dranet = null when auto-detection resolves to false.
    precondition {
      condition     = var.accelerator_network_profile == null || local.enable_dranet_actual
      error_message = "accelerator_network_profile can only be set when DRANET is enabled (enable_dranet = true)."
    }
  }
}

# One node pool per reservation_subblocks entry, keyed by the map key, so adding or removing an
# entry only creates or deletes that node pool. Must stay identical to node_pool apart from the
# differences listed above node_pool.
resource "google_container_node_pool" "subblock_node_pool" {
  provider = google-beta

  for_each = local.reservation_subblocks

  name           = "${local.pool_name_prefix}-${each.key}"
  cluster        = var.cluster_id
  node_locations = var.zones
  version        = var.gke_version

  node_count                = var.static_node_count
  ignore_node_count_changes = var.ignore_node_count_changes
  # Per-zone limits (min_node_count/max_node_count) are required to workaround a
  # Terraform provider bug when using TPU Flex Start.
  dynamic "autoscaling" {
    for_each = local.static_node_set ? [] : [1]
    content {
      min_node_count       = var.autoscaling_min_node_count
      max_node_count       = var.autoscaling_max_node_count
      total_min_node_count = (var.autoscaling_min_node_count != null || var.autoscaling_max_node_count != null) ? null : var.autoscaling_total_min_nodes
      total_max_node_count = (var.autoscaling_min_node_count != null || var.autoscaling_max_node_count != null) ? null : var.autoscaling_total_max_nodes
      location_policy      = "ANY"
    }
  }

  initial_node_count = var.initial_node_count

  max_pods_per_node = var.max_pods_per_node

  management {
    auto_repair  = var.auto_repair
    auto_upgrade = var.auto_upgrade
  }

  upgrade_settings {
    strategy        = local.upgrade_settings.strategy
    max_surge       = local.upgrade_settings.max_surge
    max_unavailable = local.upgrade_settings.max_unavailable
  }

  # GKE 1.37+ requires custom image (CUSTOM_CONTAINERD) node pools to have a
  # node pool maintenance exclusion until end of support.
  dynamic "maintenance_policy" {
    for_each = var.maintenance_exclusion_until_end_of_support ? [1] : []
    content {
      exclusion_until_end_of_support {
        enabled = true
      }
    }
  }

  dynamic "placement_policy" {
    for_each = var.placement_policy.type != null ? [1] : []
    content {
      type         = var.placement_policy.type
      policy_name  = var.placement_policy.name
      tpu_topology = module.tpu.is_tpu ? var.placement_policy.tpu_topology : null
    }
  }

  dynamic "queued_provisioning" {
    for_each = var.enable_queued_provisioning ? [1] : []
    content {
      enabled = true
    }
  }

  # Only rendered when enabled: every field in this block forces replacement,
  # so an always-present block would recreate existing node pools.
  dynamic "best_effort_provisioning" {
    for_each = local.best_effort_enabled ? [1] : []
    content {
      enabled             = true
      min_provision_nodes = try(var.best_effort_provisioning.min_provision_nodes, null)
    }
  }

  node_config {
    disk_size_gb                = var.disk_size_gb
    disk_type                   = var.disk_type
    storage_pools               = (var.disk_storage_pool != null && var.disk_storage_pool != "") ? [var.disk_storage_pool] : null
    resource_labels             = local.labels
    labels                      = local.kubernetes_labels
    service_account             = var.service_account_email
    oauth_scopes                = var.service_account_scopes
    machine_type                = var.machine_type
    spot                        = var.spot
    image_type                  = var.image_type
    flex_start                  = var.enable_flex_start
    max_run_duration            = var.max_run_duration != null ? "${var.max_run_duration}s" : null
    enable_confidential_storage = var.enable_confidential_storage
    boot_disk_kms_key           = var.boot_disk_kms_key

    dynamic "node_image_config" {
      for_each = local.use_node_image_config ? [var.node_image_config] : []
      content {
        image         = node_image_config.value.image
        image_project = node_image_config.value.image_project
      }
    }

    dynamic "guest_accelerator" {
      for_each = local.guest_accelerator
      iterator = ga
      content {
        type  = coalesce(ga.value.type, try(local.generated_guest_accelerator[0].type, ""))
        count = coalesce(try(ga.value.count, 0) > 0 ? ga.value.count : try(local.generated_guest_accelerator[0].count, "0"))

        gpu_partition_size = try(ga.value.gpu_partition_size, null)

        dynamic "gpu_driver_installation_config" {
          # in case user did not specify guest_accelerator settings, we need a try to default to []
          for_each = try([ga.value.gpu_driver_installation_config], [{ gpu_driver_version = "DEFAULT" }])
          iterator = gdic
          content {
            gpu_driver_version = gdic.value.gpu_driver_version
          }
        }

        dynamic "gpu_sharing_config" {
          for_each = try(ga.value.gpu_sharing_config == null, true) ? [] : [ga.value.gpu_sharing_config]
          iterator = gsc
          content {
            gpu_sharing_strategy       = gsc.value.gpu_sharing_strategy
            max_shared_clients_per_gpu = gsc.value.max_shared_clients_per_gpu
          }
        }
      }
    }

    dynamic "taint" {
      for_each = concat(var.taints, local.gpu_taint, module.tpu.tpu_taint)
      content {
        key    = taint.value.key
        value  = taint.value.value
        effect = taint.value.effect
      }
    }

    dynamic "ephemeral_storage_local_ssd_config" {
      for_each = local.local_ssd_config.local_ssd_count_ephemeral_storage != null ? [1] : []
      content {
        local_ssd_count = local.local_ssd_config.local_ssd_count_ephemeral_storage
      }
    }

    dynamic "local_nvme_ssd_block_config" {
      for_each = local.local_ssd_config.local_ssd_count_nvme_block != null ? [1] : []
      content {
        local_ssd_count = local.local_ssd_config.local_ssd_count_nvme_block
      }
    }

    shielded_instance_config {
      enable_secure_boot          = var.enable_secure_boot
      enable_integrity_monitoring = true
    }

    dynamic "confidential_nodes" {
      for_each = var.enable_confidential_nodes ? [1] : []
      content {
        enabled                    = true
        confidential_instance_type = var.confidential_instance_type
      }
    }


    dynamic "gcfs_config" {
      for_each = var.enable_gcfs ? [1] : []
      content {
        enabled = true
      }
    }

    gvnic {
      enabled = var.image_type == "COS_CONTAINERD"
    }

    dynamic "advanced_machine_features" {
      for_each = local.set_threads_per_core ? [1] : []
      content {
        threads_per_core = local.threads_per_core # relies on threads_per_core_calc.tf
      }
    }

    # Implied by Workload Identity
    workload_metadata_config {
      mode = "GKE_METADATA"
    }
    # Implied by workload identity.
    metadata = {
      "disable-legacy-endpoints" = "true"
    }

    linux_node_config {
      sysctls = var.linux_node_config.sysctls
      hugepages_config {
        hugepage_size_2m = try(var.linux_node_config.hugepages_config.hugepage_size_2m, null)
        hugepage_size_1g = try(var.linux_node_config.hugepages_config.hugepage_size_1g, null)
      }
    }

    reservation_affinity {
      consume_reservation_type = var.reservation_affinity.consume_reservation_type
      key                      = local.is_valid_reservation ? local.reservation_resource_api_label : null
      values                   = local.is_valid_reservation ? ["projects/${try(local.input_reservation_projects[0], var.project_id)}/reservations/${each.value}"] : null
    }

    dynamic "host_maintenance_policy" {
      for_each = var.host_maintenance_interval != "" ? [1] : []
      content {
        maintenance_interval = var.host_maintenance_interval
      }
    }

    kubelet_config {
      cpu_manager_policy = var.enable_numa_aware_scheduling ? "static" : null
      dynamic "topology_manager" {
        for_each = var.enable_numa_aware_scheduling ? [1] : []
        content {
          policy = "restricted"
        }
      }
      dynamic "memory_manager" {
        for_each = var.enable_numa_aware_scheduling ? [1] : []
        content {
          policy = "Static"
        }
      }
    }
  }

  network_config {
    accelerator_network_profile = local.accelerator_network_profile_actual
    dynamic "additional_node_network_configs" {
      for_each = var.additional_networks

      content {
        network    = additional_node_network_configs.value.network
        subnetwork = additional_node_network_configs.value.subnetwork
      }
    }

    enable_private_nodes = var.enable_private_nodes
  }

  timeouts {
    create = var.timeout_create
    update = var.timeout_update
    delete = var.timeout_delete
  }

  lifecycle {
    ignore_changes = [
      node_config[0].labels,
      # Ignore resource_labels to prevent node pool replacement on blueprint/metadata renames
      node_config[0].resource_labels,
      initial_node_count,
      # Ignore local/ephemeral ssd configs as they are tied to machine types.
      node_config[0].ephemeral_storage_local_ssd_config,
      node_config[0].local_nvme_ssd_block_config,
      # Suppress GKE API read drift where type="COMPACT" is omitted on GET
      placement_policy[0].type,
      # Best-effort provisioning only applies at creation and forces replacement,
      # so changing it must never recreate an existing node pool.
      best_effort_provisioning,
      # Accelerator network profile only applies at creation and forces replacement,
      # so changing the default or overriding it must never recreate an existing node pool.
      network_config[0].accelerator_network_profile,
    ]
    precondition {
      condition     = !(length(compact(local.input_reservation_suffixes)) > 0 && length((var.zones != null ? var.zones : [])) == 0)
      error_message = "var.zones must be explicitly provided when using an extended reservation block."
    }
    precondition {
      condition     = local.use_node_image_config == (upper(var.image_type) == "CUSTOM_CONTAINERD")
      error_message = "node_image_config must be set only if image_type is CUSTOM_CONTAINERD."
    }
    precondition {
      condition     = var.disk_storage_pool == null || var.disk_storage_pool == "" || can(regex("^hyperdisk-", lower(var.disk_type)))
      error_message = "Storage pools are only supported with Hyperdisks. You must specify a valid hyperdisk disk_type."
    }
    precondition {
      condition     = var.disk_type == null || !startswith(lower(var.disk_type), "hyperdisk-") || lower(var.disk_type) == "hyperdisk-balanced"
      error_message = "When using Hyperdisks for boot disks, only hyperdisk-balanced is supported."
    }
    precondition {
      condition     = var.disk_type == null || lower(var.disk_type) != "hyperdisk-balanced" || var.disk_size_gb == null || var.disk_size_gb >= 4
      error_message = "The minimum capacity for hyperdisk-balanced is 4 GB."
    }
    precondition {
      condition     = (var.max_pods_per_node == null) || (data.google_container_cluster.gke_cluster.networking_mode == "VPC_NATIVE")
      error_message = "max_pods_per_node does not work on `routes-based` clusters, that don't have IP Aliasing enabled."
    }
    precondition {
      condition     = !local.static_node_set || !local.autoscale_set
      error_message = "static_node_count cannot be set with either autoscaling_total_min_nodes or autoscaling_total_max_nodes."
    }
    precondition {
      condition     = !local.static_node_set || !local.initial_node_set
      error_message = "initial_node_count cannot be set with static_node_count."
    }
    precondition {
      condition     = !local.initial_node_set || (coalesce(var.initial_node_count, 0) >= var.autoscaling_total_min_nodes && coalesce(var.initial_node_count, 0) <= var.autoscaling_total_max_nodes)
      error_message = "initial_node_count must be between autoscaling_total_min_nodes and autoscaling_total_max_nodes included."
    }
    precondition {
      condition     = !(coalesce(local.local_ssd_config.local_ssd_count_ephemeral_storage, 0) > 0 && coalesce(local.local_ssd_config.local_ssd_count_nvme_block, 0) > 0)
      error_message = "Only one of local_ssd_count_ephemeral_storage or local_ssd_count_nvme_block can be set to a non-zero value."
    }
    precondition {
      condition = (
        (var.reservation_affinity.consume_reservation_type != "SPECIFIC_RESERVATION" && local.input_specific_reservations_count == 0) ||
        (var.reservation_affinity.consume_reservation_type == "SPECIFIC_RESERVATION" && local.input_specific_reservations_count == 1)
      )
      error_message = <<-EOT
      When using NO_RESERVATION or ANY_RESERVATION as the `consume_reservation_type`, `specific_reservations` cannot be set.
      On the other hand, with SPECIFIC_RESERVATION you must set `specific_reservations`.
      EOT
    }
    precondition {
      condition = (
        (local.input_specific_reservations_count == 0) ||
        (((length(local.verified_specific_reservations) > 0 && length(local.verified_specific_reservations) == length(toset(var.zones != null ? var.zones : []))) || !var.is_reservation_active) &&
        length(local.specific_reservation_requirement_violations) == 0)
      )
      error_message = <<-EOT
      Check if your reservation is configured correctly:
      - A reservation with the name must exist in the specified project and all of the specified zones (var.zones must be explicitly provided when var.is_reservation_active is true)

      - Its consumption type must be "specific"
      %{for property in local.specific_reservation_requirement_violations}
      - ${local.specific_reservation_requirement_violation_messages[property]}
      %{endfor}
      EOT
    }
    precondition {
      condition     = contains(["SURGE"], local.upgrade_settings.strategy)
      error_message = "Only SURGE strategy is supported"
    }
    precondition {
      condition     = local.upgrade_settings.max_unavailable >= 0
      error_message = "max_unavailable should be set to 0 or greater"
    }
    precondition {
      condition     = local.upgrade_settings.max_surge >= 0
      error_message = "max_surge should be set to 0 or greater"
    }
    precondition {
      condition     = local.upgrade_settings.max_unavailable > 0 || local.upgrade_settings.max_surge > 0
      error_message = "At least one of max_unavailable or max_surge must greater than 0"
    }
    precondition {
      condition     = var.placement_policy.type != "COMPACT" || (var.zones != null ? (length(var.zones) == 1) : false)
      error_message = "Compact placement is only available for node pools operating in a single zone."
    }
    precondition {
      condition     = var.placement_policy.type != "COMPACT" || local.upgrade_settings.strategy != "BLUE_GREEN"
      error_message = "Compact placement is not supported with blue-green upgrades."
    }
    precondition {
      condition     = !(var.enable_queued_provisioning == true && var.placement_policy.type == "COMPACT" && !module.tpu.is_tpu)
      error_message = "placement_policy cannot be COMPACT when enable_queued_provisioning is true, unless using TPUs."
    }
    precondition {
      condition     = !(var.enable_queued_provisioning == true && var.reservation_affinity.consume_reservation_type != "NO_RESERVATION")
      error_message = "reservation_affinity should be NO_RESERVATION when enable_queued_provisioning is true."
    }
    precondition {
      condition     = !(var.enable_queued_provisioning == true && var.autoscaling_total_min_nodes != 0)
      error_message = "autoscaling_total_min_nodes should be 0 when enable_queued_provisioning is true."
    }
    precondition {
      condition     = !(var.num_node_pools > 1 && var.num_slices > 1)
      error_message = "num_node_pools is for CPUs and GPUS, and num_slices is for TPUs. Both cannot be set at the same time to create a group of identical nodepools / slices."
    }
    precondition {
      condition     = !(var.num_node_pools == 0 && var.num_slices == 0)
      error_message = "Either num_node_pools (for CPUs and GPUS) or num_slices (for TPUs) should be set to a positive integer value."
    }
    precondition {
      condition     = !(var.num_node_pools < 0 || var.num_slices < 0)
      error_message = "Negative integer value of num_node_pools or num_slices is not valid. Please use a positive integer value to set num_node_pools for CPUs and GPUS, and num_slices for TPUs."
    }
    precondition {
      condition     = var.enable_flex_start == true ? (var.auto_repair == false) : true
      error_message = "enable_flex_start needs node auto_repair set to false."
    }
    precondition {
      condition     = var.enable_flex_start == true ? (var.static_node_count == null) : true
      error_message = "enable_flex_start does not work with static_node_count. static_node_count should be set to null."
    }
    precondition {
      condition     = var.enable_flex_start == true ? (var.reservation_affinity.consume_reservation_type == "NO_RESERVATION") : true
      error_message = "enable_flex_start requires reservation_affinity.consume_reservation_type to be 'NO_RESERVATION'."
    }
    precondition {
      condition     = !(var.enable_flex_start && var.spot)
      error_message = "Both enable_flex_start and spot consumption option cannot be set to true at the same time."
    }
    precondition {
      condition     = !(var.enable_queued_provisioning && var.spot)
      error_message = "Both enable_queued_provisioning and spot consumption option cannot be set to true at the same time."
    }
    precondition {
      condition     = var.spot == true ? (var.reservation_affinity.consume_reservation_type == "NO_RESERVATION") : true
      error_message = "Spot consumption option only works with reservation_affinity consume_reservation_type NO_RESERVATION."
    }
    precondition {
      condition     = !(var.accelerator_topology_mode == "PROVISION_ONLY" && try(var.reservation_affinity.consume_reservation_type, "") != "SPECIFIC_RESERVATION")
      error_message = "PROVISION_ONLY accelerator topology mode is only supported on GKE node pools configured with SPECIFIC_RESERVATION reservation affinity."
    }
    precondition {
      condition = var.is_reservation_active || (
        (var.static_node_count == null || var.static_node_count == 0) &&
        (var.autoscaling_min_node_count == null || var.autoscaling_min_node_count == 0) &&
        (var.autoscaling_max_node_count == null || var.autoscaling_max_node_count == 0) &&
        (var.initial_node_count == null || var.initial_node_count == 0)
      )
      error_message = "When is_reservation_active is set to false, static_node_count, autoscaling_min_node_count, autoscaling_max_node_count, and initial_node_count must all be either null or 0."
    }
    precondition {
      condition     = !(var.enable_flex_start && try(var.placement_policy.type == "COMPACT", false) && !module.tpu.is_tpu && !can(regex("^(a3-ultragpu-|a4-|h4d-)", var.machine_type)))
      error_message = "Compact placement with DWS Flex start is only supported for A3 Ultra, A4, and H4D machine types."
    }
    precondition {
      condition     = !var.enable_confidential_storage || (var.boot_disk_kms_key != null && var.boot_disk_kms_key != "")
      error_message = "A valid boot_disk_kms_key must be provided when enable_confidential_storage is true to satisfy GKE Confidential Storage requirements."
    }
    precondition {
      condition     = !var.enable_confidential_storage || (var.disk_type != null && can(regex("^hyperdisk", var.disk_type)))
      error_message = "Confidential Storage (enable_confidential_storage = true) is only supported on Hyperdisks. Please set disk_type to 'hyperdisk-balanced' or another hyperdisk type."
    }
    precondition {
      condition     = !(local.best_effort_enabled && module.tpu.is_tpu)
      error_message = "best_effort_provisioning is not supported for TPU node pools."
    }
    precondition {
      condition     = !(local.best_effort_enabled && try(var.placement_policy.type, null) != null)
      error_message = "best_effort_provisioning cannot be used with placement_policy. GKE does not support best-effort provisioning on node pools that use a placement policy, including workload policies."
    }
    precondition {
      condition     = !local.best_effort_enabled || local.best_effort_min_nodes <= coalesce(var.static_node_count, var.initial_node_count, 0)
      error_message = "best_effort_provisioning.min_provision_nodes cannot be larger than the per-zone node count the node pool is created with: static_node_count, or initial_node_count for autoscaling node pools (0 if neither is set)."
    }
    # Guards direct Terraform callers passing explicit enable_dranet = null when auto-detection resolves to false.
    precondition {
      condition     = var.accelerator_network_profile == null || local.enable_dranet_actual
      error_message = "accelerator_network_profile can only be set when DRANET is enabled (enable_dranet = true)."
    }
    # BEGIN sub-block checks (only in subblock_node_pool)
    # The reservation checks (SPECIFIC_RESERVATION, bare name, paths in that reservation) are
    # validations on var.reservation_affinity.
    precondition {
      condition = (
        var.num_node_pools == length(local.reservation_subblocks) &&
        var.num_slices == 1 &&
        # Only the machine type identifies TPUs. local.is_tpu is also true for GPU pools with a
        # workload policy topology (e.g. A4X 1x72), so it must not be used here.
        !module.tpu.is_tpu &&
        length(coalesce(var.zones, [])) == 1
      )
      error_message = "reservation_subblocks requires num_node_pools equal to the number of reservation_subblocks entries, exactly one zone in var.zones, num_slices = 1 and a non-TPU machine type."
    }
    # END sub-block checks
  }
}

# GKE names instance templates and VMs gke-<cluster>-<pool>-<hash> and shortens <cluster>-<pool>
# to 32 characters. With a long cluster name, sub-block pools whose names differ only after the
# 16th character get the same shortened name. That is only a naming issue, so it's a warning.
check "subblock_pool_name_length" {
  assert {
    condition     = alltrue([for k in keys(local.reservation_subblocks) : length("${local.pool_name_prefix}-${k}") <= 16])
    error_message = "Some sub-block node pool names ('<name>-<key>') are longer than 16 characters. With a long cluster name, GKE shortens them in VM, node and instance template names, so pools can look alike there and the instance_templates output can be wrong. Node pools are still created and pinned correctly. A 'name' of 8 characters or less (e.g. 'gpu-sb' gives 'gpu-sb-01-0001') avoids this."
  }
}

locals {
  # All node pools created by this module, from whichever resource is in use.
  all_node_pools = concat(
    google_container_node_pool.node_pool,
    [for k in sort(keys(google_container_node_pool.subblock_node_pool)) : google_container_node_pool.subblock_node_pool[k]],
  )
}

locals {
  supported_machine_types_for_install_dependencies = ["a3-highgpu-8g", "a3-megagpu-8g"]
}

# Replicates GKE's naming logic for its instance templates. The full
# pattern is "gke-{cluster_name}-{nodepool_name}-{hash}".
#
# This code builds the "{cluster_name}-{nodepool_name}" prefix, which is
# capped at 32 characters plus a dash '-' in between, by truncating names if needed:
# - If both names > 16 chars, both are cut to 16.
# - If one name > 16, it's shortened so the combined name length is 32.
data "google_compute_region_instance_template" "instance_template" {
  for_each = merge(
    { for idx, np in google_container_node_pool.node_pool : idx => np },
    { for k, np in google_container_node_pool.subblock_node_pool : k => np },
  )
  project = var.project_id
  filter = "name: gke-${
    (length(local.cluster_name) <= 16 && length(each.value.name) <= 16) ? "${local.cluster_name}-${each.value.name}" :
    (length(local.cluster_name) > 16 && length(each.value.name) > 16) ? "${substr(local.cluster_name, 0, 16)}-${substr(each.value.name, 0, 16)}" :
    (length(local.cluster_name) > 16) ? "${substr(local.cluster_name, 0, 32 - length(each.value.name))}-${each.value.name}" :
    "${local.cluster_name}-${substr(each.value.name, 0, 32 - length(local.cluster_name))}"
  }*"
  most_recent = true
}

resource "null_resource" "install_dependencies" {
  count = var.run_workload_script && contains(local.supported_machine_types_for_install_dependencies, var.machine_type) ? 1 : 0
  provisioner "local-exec" {
    command = "pip3 install pyyaml"
  }
}

locals {
  gpu_direct_setting = lookup(local.gpu_direct_settings, var.machine_type, { gpu_direct_manifests = [], updated_workload_path = "", rxdm_version = "" })
}

# execute script to inject rxdm sidecar into workload to enable tcpx for a3-highgpu-8g VM workload
resource "null_resource" "enable_tcpx_in_workload" {
  count = var.run_workload_script && var.machine_type == "a3-highgpu-8g" ? 1 : 0
  triggers = {
    always_run = timestamp()
  }
  provisioner "local-exec" {
    command = "python3 ${path.module}/gpu-direct-workload/scripts/enable-tcpx-in-workload.py --file ${local.workload_path_tcpx} --rxdm ${local.gpu_direct_setting.rxdm_version}"
  }

  depends_on = [null_resource.install_dependencies]
}

# execute script to inject rxdm sidecar into workload to enable tcpxo for a3-megagpu-8g VM workload
resource "null_resource" "enable_tcpxo_in_workload" {
  count = var.run_workload_script && var.machine_type == "a3-megagpu-8g" ? 1 : 0
  triggers = {
    always_run = timestamp()
  }
  provisioner "local-exec" {
    command = "python3 ${path.module}/gpu-direct-workload/scripts/enable-tcpxo-in-workload.py --file ${local.workload_path_tcpxo} --rxdm ${local.gpu_direct_setting.rxdm_version}"
  }

  depends_on = [null_resource.install_dependencies]
}

# apply manifest to enable tcpx
module "kubectl_apply" {
  source = "../../management/kubectl-apply"

  cluster_id = var.cluster_id
  project_id = var.project_id

  apply_manifests = var.install_gpu_direct_manifests ? flatten([
    for idx, manifest in local.gpu_direct_setting.gpu_direct_manifests : [
      {
        name   = length("gpudir-${local.pool_name_prefix}-nic${idx}") <= 44 ? "gpudir-${local.pool_name_prefix}-nic${idx}" : "gpudir-${substr(local.pool_name_prefix, 0, 25)}-${substr(sha1(local.pool_name_prefix), 0, 5)}-nic${idx}"
        source = manifest
      }
    ]
  ]) : []
}

module "dranet_template_apply" {
  source     = "../../management/kubectl-apply"
  cluster_id = var.cluster_id
  project_id = var.project_id

  apply_manifests = (local.enable_dranet_actual && var.install_dranet_template) ? [
    {
      name   = length(local.pool_name_prefix) <= 37 ? "dranet-${local.pool_name_prefix}" : "dranet-${substr(local.pool_name_prefix, 0, 31)}-${substr(sha1(local.pool_name_prefix), 0, 5)}"
      source = "${path.module}/resource-claim-template.yaml.tftpl"
      template_vars = {
        template_name     = local.dranet_template_name_actual
        device_class_name = local.dranet_device_class_name_actual
        allocation_mode   = var.dranet_allocation_mode
        device_count      = local.dranet_device_count_actual
      }
    }
  ] : []
}

check "dranet_requirements" {
  assert {
    condition     = var.enable_dranet == true ? (local.is_dranet_compatible && local.is_dranet_supported_machine && local.is_dataplane_v2_enabled) : true
    error_message = "DRANET is only supported on GKE version >= 1.34.1-gke.1829001, specific machine types (e.g. A3/A4/A4X/A5X/CT6E/TPU7X), and requires Dataplane V2 to be enabled on the cluster. Please disable enable_dranet or use a supported version, machine type, and Dataplane V2."
  }
}

check "dranet_additional_networks_conflict" {
  assert {
    condition     = var.enable_dranet == true ? length(var.additional_networks) == 0 : true
    error_message = "DRANET automatically configures networks. additional_networks must not be provided when enable_dranet is set to true."
  }
}

resource "terraform_data" "validate_dranet_allocation" {
  lifecycle {
    precondition {
      condition     = var.dranet_allocation_mode == "ExactCount" ? var.dranet_device_count != null : true
      error_message = "dranet_device_count must be set if dranet_allocation_mode is 'ExactCount'."
    }
  }
}
