# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

module "instance_validation" {
  source = "../../../../../modules/internal/instance_validations"

  machine_type = var.machine_type
  disk_type    = var.disk_type
}

#########
# Locals
#########

locals {
  source_image         = var.source_image != "" ? var.source_image : "centos-7-v20201112"
  source_image_family  = var.source_image_family != "" ? var.source_image_family : "centos-7"
  source_image_project = var.source_image_project != "" ? var.source_image_project : "centos-cloud"

  boot_disk = [
    {
      source_image                        = var.source_image != "" ? format("${local.source_image_project}/${local.source_image}") : format("${local.source_image_project}/${local.source_image_family}")
      disk_size_gb                        = var.disk_size_gb
      disk_type                           = var.disk_type
      disk_storage_pool                   = var.disk_storage_pool
      disk_provisioned_iops               = var.disk_provisioned_iops
      disk_provisioned_throughput         = var.disk_provisioned_throughput
      disk_labels                         = var.disk_labels
      auto_delete                         = var.auto_delete
      disk_resource_manager_tags          = var.disk_resource_manager_tags
      boot                                = "true"
      disk_encryption_key                 = var.disk_encryption_key
      disk_encryption_key_service_account = var.disk_encryption_key_service_account
    },
  ]

  all_disks = concat(local.boot_disk, var.additional_disks)

  # NOTE: Even if all the shielded_instance_config or confidential_instance_config
  # values are false, if the config block exists and an unsupported image is chosen,
  # the apply will fail so we use a single-value array with the default value to
  # initialize the block only if it is enabled.
  shielded_vm_configs = var.enable_shielded_vm ? [true] : []

  gpu_enabled                = var.gpu != null
  alias_ip_range_enabled     = var.alias_ip_range != null
  preemptible                = var.preemptible || var.spot
  confidential_instance_type = var.enable_confidential_vm ? coalesce(var.confidential_instance_type, "SEV") : null
  effective_on_host_maintenance = (
    local.preemptible || var.enable_confidential_vm || local.gpu_enabled
    ? "TERMINATE"
    : var.on_host_maintenance
  )
  automatic_restart = (
    # must be false when preemptible is true
    local.preemptible ? false : var.automatic_restart
  )

  nic_type = var.total_egress_bandwidth_tier == "TIER_1" ? "GVNIC" : var.nic_type


  provisioning_model = coalesce(var.provisioning_model, local.preemptible ? "SPOT" : "STANDARD")
}

data "google_project" "this" {
  count      = var.service_account_email_provided ? 0 : 1
  project_id = var.project_id
}

####################
# Instance Template
####################
resource "google_compute_instance_template" "tpl" {
  provider                = google-beta
  name_prefix             = "${var.name_prefix}-"
  project                 = var.project_id
  machine_type            = var.machine_type
  labels                  = var.labels
  metadata                = var.metadata
  tags                    = var.tags
  can_ip_forward          = var.can_ip_forward
  metadata_startup_script = var.startup_script
  region                  = var.region
  min_cpu_platform        = var.min_cpu_platform
  resource_manager_tags   = var.resource_manager_tags

  service_account {
    email  = var.service_account_email_provided ? var.service_account.email : coalesce(var.service_account.email, "${data.google_project.this[0].number}-compute@developer.gserviceaccount.com")
    scopes = lookup(var.service_account, "scopes", null)
  }

  dynamic "disk" {
    for_each = local.all_disks
    content {
      auto_delete            = lookup(disk.value, "auto_delete", null)
      boot                   = lookup(disk.value, "boot", null)
      device_name            = lookup(disk.value, "device_name", null)
      disk_name              = lookup(disk.value, "disk_name", null)
      disk_size_gb           = lookup(disk.value, "disk_size_gb", lookup(disk.value, "disk_type", null) == "local-ssd" ? "375" : null)
      disk_type              = lookup(disk.value, "disk_type", null)
      storage_pool           = try(disk.value.disk_storage_pool, null) == "" ? null : try(disk.value.disk_storage_pool, null)
      provisioned_iops       = lookup(disk.value, "disk_provisioned_iops", null)
      provisioned_throughput = lookup(disk.value, "disk_provisioned_throughput", null)
      interface              = lookup(disk.value, "interface", lookup(disk.value, "disk_type", null) == "local-ssd" ? "NVME" : null)
      mode                   = lookup(disk.value, "mode", null)
      source                 = lookup(disk.value, "source", null)
      source_image           = lookup(disk.value, "source_image", null)
      type                   = lookup(disk.value, "disk_type", null) == "local-ssd" ? "SCRATCH" : "PERSISTENT"
      labels                 = (lookup(disk.value, "source", null) != null || lookup(disk.value, "disk_type", null) == "local-ssd") ? null : lookup(disk.value, "disk_labels", null)
      resource_manager_tags  = lookup(disk.value, "disk_resource_manager_tags", {})

      dynamic "disk_encryption_key" {
        for_each = lookup(disk.value, "disk_encryption_key", null) != null ? [lookup(disk.value, "disk_encryption_key", null)] : (var.disk_encryption_key != null ? [var.disk_encryption_key] : [])
        content {
          kms_key_self_link       = disk_encryption_key.value
          kms_key_service_account = lookup(disk.value, "disk_encryption_key_service_account", null) != null ? lookup(disk.value, "disk_encryption_key_service_account", null) : var.disk_encryption_key_service_account
        }
      }
    }
  }

  network_interface {
    network            = var.network
    subnetwork         = var.subnetwork
    subnetwork_project = var.subnetwork_project
    network_ip         = try(coalesce(var.network_ip), null)
    nic_type           = local.nic_type
    stack_type         = var.stack_type
    dynamic "access_config" {
      for_each = var.access_config
      content {
        nat_ip       = access_config.value.nat_ip
        network_tier = access_config.value.network_tier
      }
    }
    dynamic "ipv6_access_config" {
      for_each = var.ipv6_access_config
      content {
        network_tier = ipv6_access_config.value.network_tier
      }
    }
    dynamic "alias_ip_range" {
      for_each = local.alias_ip_range_enabled ? [var.alias_ip_range] : []
      content {
        ip_cidr_range         = alias_ip_range.value.ip_cidr_range
        subnetwork_range_name = alias_ip_range.value.subnetwork_range_name
      }
    }
  }

  dynamic "network_interface" {
    for_each = var.additional_networks
    content {
      network            = try(coalesce(network_interface.value.network), null)
      subnetwork         = try(coalesce(network_interface.value.subnetwork), null)
      subnetwork_project = try(coalesce(network_interface.value.subnetwork_project), null)
      network_ip         = try(coalesce(network_interface.value.network_ip), null)
      nic_type           = try(coalesce(network_interface.value.nic_type), null)
      stack_type         = try(coalesce(network_interface.value.stack_type), null)
      network_attachment = try(coalesce(network_interface.value.network_attachment), null)
      queue_count        = network_interface.value.queue_count
      dynamic "access_config" {
        for_each = network_interface.value.access_config
        content {
          nat_ip       = access_config.value.nat_ip
          network_tier = access_config.value.network_tier
        }
      }
      dynamic "ipv6_access_config" {
        for_each = network_interface.value.ipv6_access_config
        content {
          network_tier = ipv6_access_config.value.network_tier
        }
      }
    }
  }

  network_performance_config {
    total_egress_bandwidth_tier = coalesce(var.total_egress_bandwidth_tier, "DEFAULT")
  }

  lifecycle {
    create_before_destroy = "true"

    precondition {
      condition     = !(local.confidential_instance_type == "SEV" && local.effective_on_host_maintenance == "MIGRATE") || var.min_cpu_platform == "AMD Milan"
      error_message = "To use on_host_maintenance = 'MIGRATE' with confidential_instance_type = 'SEV', min_cpu_platform must be 'AMD Milan'."
    }

    precondition {
      condition     = !(local.confidential_instance_type == "SEV" && var.min_cpu_platform != "AMD Milan") || local.effective_on_host_maintenance == "TERMINATE"
      error_message = "If confidential_instance_type is 'SEV' and min_cpu_platform is not 'AMD Milan', on_host_maintenance must be 'TERMINATE'."
    }

    precondition {
      condition     = local.confidential_instance_type != "SEV_SNP" || var.min_cpu_platform == "AMD Milan"
      error_message = "If confidential_instance_type is 'SEV_SNP', min_cpu_platform must be 'AMD Milan'."
    }

    precondition {
      condition     = var.enable_confidential_vm ? contains(["SEV", "SEV_SNP", "TDX"], local.confidential_instance_type) : true
      error_message = "If enable_confidential_vm is true, confidential_instance_type must be one of 'SEV', 'SEV_SNP', or 'TDX'."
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
      condition     = var.disk_type == null || lower(var.disk_type) != "hyperdisk-balanced" || var.disk_size_gb == null || tonumber(var.disk_size_gb) >= 4
      error_message = "The minimum capacity for hyperdisk-balanced is 4 GB."
    }

    precondition {
      condition     = length(var.additional_disks) == 0 || alltrue([for disk in var.additional_disks : disk.disk_storage_pool == null || disk.disk_storage_pool == "" || contains(["hyperdisk-balanced", "hyperdisk-throughput"], lower(try(disk.disk_type, "")))])
      error_message = "Storage pools are only supported with Hyperdisk types (balanced or throughput)."
    }

    precondition {
      condition     = var.disk_provisioned_iops == null || (var.disk_type != null && contains(["hyperdisk-balanced", "pd-extreme"], lower(var.disk_type)))
      error_message = "disk_provisioned_iops is only supported with hyperdisk-balanced or pd-extreme boot disks."
    }

    precondition {
      condition     = var.disk_provisioned_throughput == null || (var.disk_type != null && lower(var.disk_type) == "hyperdisk-balanced")
      error_message = "disk_provisioned_throughput is only supported with hyperdisk-balanced boot disks."
    }

    precondition {
      condition     = length(var.additional_disks) == 0 || alltrue([for disk in var.additional_disks : try(disk.disk_provisioned_iops, null) == null || contains(["hyperdisk-balanced", "hyperdisk-extreme", "pd-extreme"], lower(try(disk.disk_type, "")))])
      error_message = "disk_provisioned_iops in additional_disks is only supported with hyperdisk-balanced, hyperdisk-extreme, or pd-extreme disk types."
    }

    precondition {
      condition     = length(var.additional_disks) == 0 || alltrue([for disk in var.additional_disks : try(disk.disk_provisioned_throughput, null) == null || contains(["hyperdisk-balanced", "hyperdisk-throughput", "hyperdisk-ml"], lower(try(disk.disk_type, "")))])
      error_message = "disk_provisioned_throughput in additional_disks is only supported with hyperdisk-balanced, hyperdisk-throughput, or hyperdisk-ml disk types."
    }
  }

  scheduling {
    preemptible                 = local.preemptible
    provisioning_model          = local.provisioning_model
    automatic_restart           = local.automatic_restart
    on_host_maintenance         = local.effective_on_host_maintenance
    instance_termination_action = var.instance_termination_action
    maintenance_interval        = var.maintenance_interval != null && trimspace(var.maintenance_interval) != "" ? trimspace(var.maintenance_interval) : null

    dynamic "max_run_duration" {
      for_each = var.max_run_duration != null ? [var.max_run_duration] : []
      content {
        seconds = max_run_duration.value
      }
    }
  }

  dynamic "reservation_affinity" {
    for_each = var.reservation_affinity != null ? [var.reservation_affinity] : []
    content {
      type = reservation_affinity.value.type
      dynamic "specific_reservation" {
        for_each = try(reservation_affinity.value.specific_reservation, null) != null ? [reservation_affinity.value.specific_reservation] : []
        content {
          key    = specific_reservation.value.key
          values = specific_reservation.value.values
        }
      }
    }
  }

  advanced_machine_features {
    enable_nested_virtualization = var.advanced_machine_features.enable_nested_virtualization
    threads_per_core             = var.advanced_machine_features.threads_per_core
    turbo_mode                   = var.advanced_machine_features.turbo_mode
    visible_core_count           = var.advanced_machine_features.visible_core_count
    performance_monitoring_unit  = var.advanced_machine_features.performance_monitoring_unit
    enable_uefi_networking       = var.advanced_machine_features.enable_uefi_networking
  }

  dynamic "shielded_instance_config" {
    for_each = local.shielded_vm_configs
    content {
      enable_secure_boot          = lookup(var.shielded_instance_config, "enable_secure_boot", shielded_instance_config.value)
      enable_vtpm                 = lookup(var.shielded_instance_config, "enable_vtpm", shielded_instance_config.value)
      enable_integrity_monitoring = lookup(var.shielded_instance_config, "enable_integrity_monitoring", shielded_instance_config.value)
    }
  }

  confidential_instance_config {
    enable_confidential_compute = var.enable_confidential_vm
    confidential_instance_type  = local.confidential_instance_type
  }

  dynamic "guest_accelerator" {
    for_each = local.gpu_enabled ? [var.gpu] : []
    content {
      type  = guest_accelerator.value.type
      count = guest_accelerator.value.count
    }
  }
}
