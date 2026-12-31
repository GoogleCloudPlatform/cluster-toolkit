/**
 * Copyright (C) SchedMD LLC.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     https://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

###########
# GENERAL #
###########

variable "project_id" {
  type        = string
  description = "Project ID to create resources in."
}

variable "deployment_name" {
  description = "Name of the deployment."
  type        = string
}

variable "slurm_cluster_name" {
  type        = string
  description = <<-EOD
    Cluster name, used for resource naming and slurm accounting.
    If not provided it will default to the first 8 characters of the deployment name (removing any invalid characters).
  EOD
  default     = null

  validation {
    condition     = var.slurm_cluster_name == null || can(regex("^[a-z]([-a-z0-9]{0,19})$", var.slurm_cluster_name))
    error_message = "Variable 'slurm_cluster_name' must be a match of regex '^[a-z]([-a-z0-9]{0,19})$'."
  }
}

variable "region" {
  type        = string
  description = "The default region to place resources in."
}

variable "zone" {
  type        = string
  description = <<EOD
Zone where the instances should be created. If not specified, instances will be
spread across available zones in the region.
EOD
  default     = null
}

##########
# BUCKET #
##########

variable "create_bucket" {
  description = <<-EOD
    Create GCS bucket instead of using an existing one.
  EOD
  type        = bool
  default     = true
}

variable "bucket_name" {
  description = <<-EOD
    Name of GCS bucket.
    Ignored when 'create_bucket' is true.
  EOD
  type        = string
  default     = null
}

variable "bucket_dir" {
  description = "Bucket directory for cluster files to be put into. If not specified, then one will be chosen based on slurm_cluster_name."
  type        = string
  default     = null
}

#####################
# CONTROLLER: CLOUD # See variables_controller_instance.tf for the controller instance variables.
#####################

variable "enable_backup_controller" {
  description = "Enables a secondary backup controller for High Availability."
  type        = bool
  default     = false
  validation {
    condition     = var.enable_backup_controller == false || (anytrue([for s in var.network_storage : s.local_mount == "/var/spool/slurm"]) && var.controller_state_disk == null && length(var.static_ips) >= 2 && var.cloudsql != null)
    error_message = "When enable_backup_controller is true, controller_state_disk must be set to null, network_storage must contain a shared mount for '/var/spool/slurm' to sync state, at least 2 static_ips must be provided, and an external database (cloudsql) must be configured."
  }
}

variable "controller_ha_type" {
  type        = string
  default     = "zonal"
  description = "Type of Managed Instance Group for controllers: 'zonal' or 'regional'."
  validation {
    condition     = contains(["zonal", "regional"], var.controller_ha_type)
    error_message = "The controller_ha_type must be either 'zonal' or 'regional'."
  }
}

variable "backup_zone" {
  description = "Zone for the backup controller. If null, it will be placed in the same region, potentially different zone."
  type        = string
  default     = null
}

variable "enable_controller_load_balancer" {
  description = "Enables an Internal Load Balancer (ILB) in front of the controllers for stable Virtual IP and network-level failover."
  type        = bool
  default     = false
  validation {
    condition     = var.enable_controller_load_balancer == false || var.enable_backup_controller == true
    error_message = "The Internal Load Balancer ('enable_controller_load_balancer') can only be enabled if High Availability ('enable_backup_controller') is enabled."
  }
}

variable "controller_load_balancer_ip" {
  description = "Optional static IP address to assign to the controller Internal Load Balancer (VIP). If null, one will be dynamically assigned from the subnetwork."
  type        = string
  default     = null
}

#########
# LOGIN #
#########

variable "login_nodes" {
  description = "List of slurm login instance definitions."
  type = list(object({
    group_name = string
    access_config = optional(list(object({
      nat_ip       = string
      network_tier = string
    })))
    additional_disks = optional(list(object({
      disk_name                           = optional(string)
      device_name                         = optional(string)
      disk_size_gb                        = optional(number)
      disk_type                           = optional(string)
      disk_storage_pool                   = optional(string)
      disk_provisioned_iops               = optional(number)
      disk_provisioned_throughput         = optional(number)
      disk_labels                         = optional(map(string), {})
      auto_delete                         = optional(bool, true)
      boot                                = optional(bool, false)
      disk_resource_manager_tags          = optional(map(string), {})
      disk_encryption_key                 = optional(string)
      disk_encryption_key_service_account = optional(string)
    })), [])
    additional_networks = optional(list(object({
      access_config = optional(list(object({
        nat_ip       = string
        network_tier = string
      })), [])
      alias_ip_range = optional(list(object({
        ip_cidr_range         = string
        subnetwork_range_name = string
      })), [])
      ipv6_access_config = optional(list(object({
        network_tier = string
      })), [])
      network            = optional(string)
      network_attachment = optional(string)
      network_ip         = optional(string, "")
      nic_type           = optional(string)
      queue_count        = optional(number)
      stack_type         = optional(string)
      subnetwork         = optional(string)
      subnetwork_project = optional(string)
    })), [])
    bandwidth_tier              = optional(string, "platform_default")
    can_ip_forward              = optional(bool, false)
    disk_auto_delete            = optional(bool, true)
    disk_labels                 = optional(map(string), {})
    disk_resource_manager_tags  = optional(map(string), {})
    disk_size_gb                = optional(number)
    disk_type                   = optional(string, "n1-standard-1")
    disk_storage_pool           = optional(string)
    disk_provisioned_iops       = optional(number)
    disk_provisioned_throughput = optional(number)
    enable_confidential_vm      = optional(bool, false)
    enable_oslogin              = optional(bool, true)
    enable_shielded_vm          = optional(bool, false)
    gpu = optional(object({
      count = number
      type  = string
    }))
    labels       = optional(map(string), {})
    machine_type = optional(string)
    advanced_machine_features = object({
      enable_nested_virtualization = optional(bool)
      threads_per_core             = optional(number)
      turbo_mode                   = optional(string)
      visible_core_count           = optional(number)
      performance_monitoring_unit  = optional(string)
      enable_uefi_networking       = optional(bool)
    })
    metadata              = optional(map(string), {})
    instance_metadata     = optional(map(string))
    min_cpu_platform      = optional(string)
    num_instances         = optional(number, 1)
    on_host_maintenance   = optional(string)
    preemptible           = optional(bool, false)
    region                = optional(string)
    resource_manager_tags = optional(map(string), {})
    service_account = optional(object({
      email  = optional(string)
      scopes = optional(list(string), ["https://www.googleapis.com/auth/cloud-platform"])
    }))
    shielded_instance_config = optional(object({
      enable_integrity_monitoring = optional(bool, true)
      enable_secure_boot          = optional(bool, true)
      enable_vtpm                 = optional(bool, true)
    }))
    source_image_family                 = optional(string)
    source_image_project                = optional(string)
    source_image                        = optional(string)
    static_ips                          = optional(list(string), [])
    subnetwork                          = string
    spot                                = optional(bool, false)
    tags                                = optional(list(string), [])
    zone                                = optional(string)
    termination_action                  = optional(string)
    disk_encryption_key                 = optional(string)
    disk_encryption_key_service_account = optional(string)
    startup_script = optional(list(object({
      filename = string
      content  = string
    })), [])
  }))
  default = []
  validation {
    condition     = length(distinct([for x in var.login_nodes : x.group_name])) == length(var.login_nodes)
    error_message = "All login_nodes must have a unique group name."
  }

  validation {
    condition = alltrue(flatten([
      for ln in var.login_nodes : [
        for nic in(ln.additional_networks != null ? ln.additional_networks : []) : (
          # Cannot specify network or subnetwork alongside network_attachment
          !(((nic.network != null && nic.network != "") || (nic.subnetwork != null && nic.subnetwork != "")) && (nic.network_attachment != null && nic.network_attachment != "")) &&
          # Cannot specify subnetwork_project, access_config, ipv6_access_config, or alias_ip_range alongside network_attachment
          (nic.network_attachment == null || nic.network_attachment == "" || (
            (nic.subnetwork_project == null || nic.subnetwork_project == "") &&
            length(try(nic.access_config, [])) == 0 &&
            length(try(nic.ipv6_access_config, [])) == 0 &&
            length(try(nic.alias_ip_range, [])) == 0
          )) &&
          # Must specify at least one of network, subnetwork, or network_attachment
          ((nic.network != null && nic.network != "") || (nic.subnetwork != null && nic.subnetwork != "") || (nic.network_attachment != null && nic.network_attachment != ""))
        )
      ]
    ]))
    error_message = "In var.login_nodes[*].additional_networks, you must specify at least one of 'network', 'subnetwork', or 'network_attachment'. When 'network_attachment' is set, you cannot specify 'network', 'subnetwork', 'subnetwork_project', 'access_config', 'ipv6_access_config', or 'alias_ip_range'."
  }

  validation {
    condition = alltrue(flatten([
      for ln in var.login_nodes : [
        for nic in(ln.additional_networks != null ? ln.additional_networks : []) : (
          nic.network_attachment == null || nic.network_attachment == "" || can(regex("^(?:https://www.googleapis.com/compute/[^/]+/)?projects/[^/]+/regions/[^/]+/networkAttachments/[^/]+$", nic.network_attachment))
        )
      ]
    ]))
    error_message = "In var.login_nodes[*].additional_networks, 'network_attachment' must be the full resource URI: projects/{project}/regions/{region}/networkAttachments/{name}."
  }

  validation {
    condition = alltrue([
      for ln in var.login_nodes : (
        ln.instance_metadata == null ? true : length(setintersection(keys(ln.instance_metadata), [
          "startup-script",
          "slurm_bucket_path",
          "slurm_cluster_name",
          "slurm_instance_role",
          "slurm_login_group",
          "universe_domain",
          "enable-oslogin",
        ])) == 0
      )
    ])
    error_message = "In var.login_nodes[*].instance_metadata, Slurm-reserved keys (startup-script, slurm_bucket_path, slurm_cluster_name, slurm_instance_role, slurm_login_group, universe_domain, enable-oslogin) cannot be set."
  }
}

############
# NODESETS #
############
variable "nodeset" {
  description = "Define nodesets, as a list."
  # TODO: remove optional & defaults from fields, since they SHOULD be properly set by nodeset module and not here.
  type = list(object({
    node_count_static      = optional(number, 0)
    node_count_dynamic_max = optional(number, 1)
    node_conf              = optional(map(string), {})
    nodeset_name           = string
    additional_disks = optional(list(object({
      disk_name                   = optional(string)
      device_name                 = optional(string)
      disk_size_gb                = optional(number)
      disk_type                   = optional(string)
      disk_storage_pool           = optional(string)
      disk_provisioned_iops       = optional(number)
      disk_provisioned_throughput = optional(number)
      disk_labels                 = optional(map(string), {})
      auto_delete                 = optional(bool, true)
      boot                        = optional(bool, false)
      disk_resource_manager_tags  = optional(map(string), {})
    })), [])
    bandwidth_tier                      = optional(string, "platform_default")
    can_ip_forward                      = optional(bool, false)
    disk_auto_delete                    = optional(bool, true)
    disk_labels                         = optional(map(string), {})
    disk_resource_manager_tags          = optional(map(string), {})
    disk_size_gb                        = optional(number)
    disk_type                           = optional(string)
    disk_storage_pool                   = optional(string)
    disk_provisioned_iops               = optional(number)
    disk_provisioned_throughput         = optional(number)
    disk_encryption_key                 = optional(string)
    disk_encryption_key_service_account = optional(string)
    enable_confidential_vm              = optional(bool, false)
    confidential_instance_type          = optional(string)
    enable_placement                    = optional(bool, false)
    placement_max_distance              = optional(number, null)
    enable_oslogin                      = optional(bool, true)
    enable_shielded_vm                  = optional(bool, false)
    enable_maintenance_reservation      = optional(bool, false)
    enable_opportunistic_maintenance    = optional(bool, false)
    gpu = optional(object({
      count = number
      type  = string
    }))
    # Resolved GPU count per VM, used to derive accelerator topology slice sizes.
    # Declared explicitly so it is not dropped during object type conversion.
    gpu_count            = optional(number)
    accelerator_topology = optional(string, null)
    dws_flex = object({
      enabled          = bool
      max_run_duration = number
      use_job_duration = bool
      use_bulk_insert  = bool
    })
    provisioning_engine = optional(string, "AUTO")
    labels              = optional(map(string), {})
    machine_type        = optional(string)
    advanced_machine_features = object({
      enable_nested_virtualization = optional(bool)
      threads_per_core             = optional(number)
      turbo_mode                   = optional(string)
      visible_core_count           = optional(number)
      performance_monitoring_unit  = optional(string)
      enable_uefi_networking       = optional(bool)
    })
    maintenance_interval     = optional(string)
    instance_properties_json = string
    metadata                 = optional(map(string), {})
    min_cpu_platform         = optional(string)
    network_tier             = optional(string, "STANDARD")
    network_storage = optional(list(object({
      server_ip               = string
      remote_mount            = string
      local_mount             = string
      local_mount_owner       = optional(string)
      local_mount_permissions = optional(string)
      fs_type                 = string
      mount_options           = string
      client_install_runner   = optional(map(string))
      mount_runner            = optional(map(string))
    })), [])
    on_host_maintenance   = optional(string)
    preemptible           = optional(bool, false)
    region                = optional(string)
    resource_manager_tags = optional(map(string), {})
    service_account = optional(object({
      email  = optional(string)
      scopes = optional(list(string), ["https://www.googleapis.com/auth/cloud-platform"])
    }))
    shielded_instance_config = optional(object({
      enable_integrity_monitoring = optional(bool, true)
      enable_secure_boot          = optional(bool, true)
      enable_vtpm                 = optional(bool, true)
    }))
    source_image_family  = optional(string)
    source_image_project = optional(string)
    source_image         = optional(string)
    subnetwork_self_link = string
    additional_networks = optional(list(object({
      network            = optional(string)
      subnetwork         = optional(string)
      subnetwork_project = optional(string)
      network_attachment = optional(string)
      network_ip         = optional(string, "")
      nic_type           = optional(string)
      stack_type         = optional(string)
      queue_count        = optional(number)
      access_config = optional(list(object({
        nat_ip       = string
        network_tier = string
      })), [])
      ipv6_access_config = optional(list(object({
        network_tier = string
      })), [])
      alias_ip_range = optional(list(object({
        ip_cidr_range         = string
        subnetwork_range_name = string
      })), [])
    })), [])
    access_config = optional(list(object({
      nat_ip       = string
      network_tier = string
    })))
    spot               = optional(bool, false)
    tags               = optional(list(string), [])
    termination_action = optional(string)
    reservation_name   = optional(string)
    future_reservation = string
    startup_script = optional(list(object({
      filename = string
    content = string })), [])

    zone_target_shape = string
    zone_policy_allow = set(string)
    zone_policy_deny  = set(string)

    instance_flexibility_policy = optional(object({
      instance_selections = list(object({
        name          = optional(string)
        rank          = optional(number, 1)
        machine_types = set(string)
      }))
    }))
  }))
  default = []

  validation {
    condition = alltrue(flatten([
      for ns in var.nodeset : [
        for nic in(ns.additional_networks != null ? ns.additional_networks : []) : (
          # Cannot specify network or subnetwork alongside network_attachment
          !(((nic.network != null && nic.network != "") || (nic.subnetwork != null && nic.subnetwork != "")) && (nic.network_attachment != null && nic.network_attachment != "")) &&
          # Cannot specify subnetwork_project, access_config, ipv6_access_config, or alias_ip_range alongside network_attachment
          (nic.network_attachment == null || nic.network_attachment == "" || (
            (nic.subnetwork_project == null || nic.subnetwork_project == "") &&
            length(try(nic.access_config, [])) == 0 &&
            length(try(nic.ipv6_access_config, [])) == 0 &&
            length(try(nic.alias_ip_range, [])) == 0
          )) &&
          # Must specify at least one of network, subnetwork, or network_attachment
          ((nic.network != null && nic.network != "") || (nic.subnetwork != null && nic.subnetwork != "") || (nic.network_attachment != null && nic.network_attachment != ""))
        )
      ]
    ]))
    error_message = "In var.nodeset[*].additional_networks, you must specify at least one of 'network', 'subnetwork', or 'network_attachment'. When 'network_attachment' is set, you cannot specify 'network', 'subnetwork', 'subnetwork_project', 'access_config', 'ipv6_access_config', or 'alias_ip_range'."
  }

  validation {
    condition = alltrue(flatten([
      for ns in var.nodeset : [
        for nic in(ns.additional_networks != null ? ns.additional_networks : []) : (
          nic.network_attachment == null || nic.network_attachment == "" || can(regex("^(?:https://www.googleapis.com/compute/[^/]+/)?projects/[^/]+/regions/[^/]+/networkAttachments/[^/]+$", nic.network_attachment))
        )
      ]
    ]))
    error_message = "In var.nodeset[*].additional_networks, 'network_attachment' must be the full resource URI: projects/{project}/regions/{region}/networkAttachments/{name}."
  }
}


variable "nodeset_dyn" {
  description = "Defines dynamic nodesets, as a list."
  type = list(object({
    nodeset_name         = string
    nodeset_feature      = string
    subnetwork_self_link = optional(string)
  }))
  default = []
}

#############
# PARTITION #
#############
variable "partitions" {
  description = <<EOD
Cluster partitions as a list. See module slurm_partition.
EOD
  type = list(object({
    partition_name        = string
    partition_conf        = optional(map(string), {})
    partition_nodeset     = optional(list(string), [])
    partition_nodeset_dyn = optional(list(string), [])
    enable_job_exclusive  = optional(bool, false)
  }))

  default = []

  validation {
    condition     = length(distinct([for x in var.partitions : x.partition_name])) == length(var.partitions)
    error_message = "All partitions must have a unique partition_name."
  }
}

#########
# SLURM #
#########

variable "controller_state_disk" {
  description = <<EOD
  A disk that will be attached to the controller instance template to save state of slurm. The disk is created and used by default.
  To disable this feature, set this variable to null.

  NOTE: This will not save the contents at /opt/apps and /home. To preserve those, they must be saved externally.
  EOD
  type = object({
    type                        = string
    size                        = number
    storage_pool                = optional(string)
    disk_provisioned_iops       = optional(number)
    disk_provisioned_throughput = optional(number)
    provisioned_iops            = optional(number)
    provisioned_throughput      = optional(number)
  })

  default = {
    type = "pd-ssd"
    size = 50
  }

  validation {
    condition     = var.controller_state_disk == null || var.controller_state_disk.storage_pool == null || var.controller_state_disk.storage_pool == "" || contains(["hyperdisk-balanced", "hyperdisk-throughput"], lower(var.controller_state_disk.type))
    error_message = "Storage pools are only supported with Hyperdisk types (balanced or throughput)."
  }

  validation {
    condition     = var.controller_state_disk == null || (var.controller_state_disk.disk_provisioned_iops == null && var.controller_state_disk.provisioned_iops == null) || contains(["hyperdisk-balanced", "hyperdisk-extreme", "pd-extreme"], lower(var.controller_state_disk.type))
    error_message = "disk_provisioned_iops is only supported with hyperdisk-balanced, hyperdisk-extreme, or pd-extreme disk types."
  }

  validation {
    condition     = var.controller_state_disk == null || (var.controller_state_disk.disk_provisioned_throughput == null && var.controller_state_disk.provisioned_throughput == null) || contains(["hyperdisk-balanced", "hyperdisk-throughput", "hyperdisk-ml"], lower(var.controller_state_disk.type))
    error_message = "disk_provisioned_throughput is only supported with hyperdisk-balanced, hyperdisk-throughput, or hyperdisk-ml disk types."
  }
}

variable "slurm_control_host_port" {
  type        = string
  description = "The port number that the Slurm controller, slurmctld, listens to for work."
  default     = "6818"

  validation {
    condition     = can(tonumber(var.slurm_control_host_port)) ? (tonumber(var.slurm_control_host_port) >= 1 && tonumber(var.slurm_control_host_port) <= 65535) : false
    error_message = "The slurm_control_host_port must be a valid port number between 1 and 65535."
  }
}


variable "enable_debug_logging" {
  type        = bool
  description = "Enables debug logging mode."
  default     = false
}

variable "enable_openmetrics" {
  description = "Enable native Prometheus OpenMetrics telemetry via Slurm and Google Cloud Ops Agent"
  type        = bool
  default     = false
}

variable "extra_logging_flags" {
  type        = map(bool)
  description = "The only available flag is `trace_api`"
  default     = {}
}

variable "enable_cleanup_compute" {
  description = <<EOD
Enables automatic cleanup of compute nodes and resource policies (e.g.
placement groups) managed by this module, when cluster is destroyed.

*WARNING*: Toggling this off will impact the running workload.
Deployed compute nodes will be destroyed.
EOD
  type        = bool
  default     = true
}

variable "enable_bigquery_load" {
  description = <<EOD
Enables loading of cluster job usage into big query.

NOTE: Requires Google Bigquery API.
EOD
  type        = bool
  default     = false
}

variable "enable_slurm_auth" {
  description = <<EOD
Enables slurm authentication instead of munge.

EOD
  type        = bool
  default     = true
}

variable "cloud_parameters" {
  description = "cloud.conf options. Defaults inherited from [Slurm GCP repo](https://github.com/GoogleCloudPlatform/slurm-gcp/blob/master/terraform/slurm_cluster/modules/slurm_files/README_TF.md#input_cloud_parameters)"
  type = object({
    no_comma_params          = optional(bool, false)
    private_data             = optional(list(string))
    scheduler_parameters     = optional(list(string))
    resume_rate              = optional(number)
    resume_timeout           = optional(number)
    suspend_rate             = optional(number)
    suspend_timeout          = optional(number)
    slurmd_timeout           = optional(number)
    unkillable_step_timeout  = optional(number)
    topology_plugin          = optional(string)
    topology_param           = optional(string)
    tree_width               = optional(number)
    prolog_flags             = optional(string)
    switch_type              = optional(string)
    skip_nodeset_lines       = optional(bool, false)
    topology_region_switches = optional(bool, false)
    max_array_size           = optional(number)
    max_job_count            = optional(number)
    min_job_age              = optional(number)
  })
  default  = {}
  nullable = false

  validation {
    condition     = var.cloud_parameters.max_array_size == null || (floor(var.cloud_parameters.max_array_size) == var.cloud_parameters.max_array_size && var.cloud_parameters.max_array_size >= 0 && var.cloud_parameters.max_array_size <= 4000001)
    error_message = "In cloud_parameters, max_array_size must be an integer between 0 and 4000001 (Slurm's maximum MaxArraySize)."
  }

  validation {
    condition     = var.cloud_parameters.max_job_count == null || (floor(var.cloud_parameters.max_job_count) == var.cloud_parameters.max_job_count && var.cloud_parameters.max_job_count >= 1)
    error_message = "In cloud_parameters, max_job_count must be a positive integer."
  }

  validation {
    condition     = var.cloud_parameters.min_job_age == null || (floor(var.cloud_parameters.min_job_age) == var.cloud_parameters.min_job_age && var.cloud_parameters.min_job_age >= 2)
    error_message = "In cloud_parameters, min_job_age must be an integer >= 2 seconds (Slurm's minimum MinJobAge)."
  }
}

variable "experimental" {
  description = "Experimental Slurm settings. These features are subject to change and may be modified in future releases."
  type = object({
    enable_async_reply = optional(bool, false)
  })
  default  = {}
  nullable = false
}

variable "enable_expedited_requeue" {
  description = "Enables Expedited Requeue, which automatically requeues eligible jobs and grants them the highest priority upon node failure. (Usage: sbatch --requeue=expedite)"
  type        = bool
  default     = true
}

variable "enable_health_check_start_only" {
  description = "Adjusts the Slurm HealthCheckNodeState behavior to run health checks solely upon node initialization. This prevents continuous health check polling."
  type        = bool
  default     = false
}

variable "enable_default_mounts" {
  description = <<-EOD
    Enable default global network storage from the controller
    - /home
    - /opt/apps
    EOD
  type        = bool
  default     = null
}

variable "extra_nfs_client_cidrs" {
  description = <<-EOD
    Additional IPv4 CIDR ranges allowed to mount NFS exports from the controller
    (/home, /opt/apps, the Slurm key directory and other controller-hosted
    network storage) and, when `create_nfs_firewall_rules` is `true`, allowed
    through a CIDR-wide priority-998 VPC firewall allow rule on the controller's
    primary VPC (`nic0`). By default exports are limited to the primary
    subnetwork ranges of the controller, login nodes, nodesets and dynamic
    nodesets (`nodeset_dyn`). Add ranges here for clients that need both NFS
    export access and a CIDR-wide priority-998 firewall allow rule, such as
    untagged externally managed dynamic nodes or hosts in peered VPCs (including
    peered GKE clusters, since `source_tags` do not cross VPC peering). For
    clients already covered by a same-VPC tag-scoped firewall rule (such as
    same-VPC GKE nodesets in a separate subnetwork or tagged dynamic nodes), or
    for Private Service Connect consumer networks reaching the controller via
    `controller_network_attachment` (which arrives on `nic1` and is governed by
    consumer-VPC firewall rules), use `extra_nfs_export_cidrs` instead so no
    CIDR-wide firewall rule is opened on the controller's primary VPC. Listing a
    range in both variables still opens the firewall allow rule when
    `create_nfs_firewall_rules` is `true`. Entries must be canonical IPv4 CIDR
    ranges of /8 or narrower (no host bits or leading zeros). After changing
    this on a running cluster, redeploy and then run
    `sudo /slurm/scripts/setup_network_storage.py --refresh-exports` on the
    controller to update its exports.
    EOD
  type        = list(string)
  default     = []
  nullable    = false

  validation {
    condition     = alltrue([for c in var.extra_nfs_client_cidrs : try(cidrsubnet(c, 0, 0) == c, false)])
    error_message = "Each entry in extra_nfs_client_cidrs must be a canonical CIDR range with no leading zeros or host bits set, e.g. 10.0.0.0/16."
  }

  validation {
    condition     = alltrue([for c in var.extra_nfs_client_cidrs : !can(regex(":", c))])
    error_message = "extra_nfs_client_cidrs supports IPv4 ranges only."
  }

  validation {
    condition = alltrue([
      for c in var.extra_nfs_client_cidrs :
      !try(cidrsubnet(c, 0, 0) == c, false) || can(regex(":", c)) || try(tonumber(split("/", c)[1]), 0) >= 8
    ])
    error_message = "extra_nfs_client_cidrs must not contain ranges broader than /8; such ranges would export controller storage to (nearly) every host."
  }
}

variable "extra_nfs_export_cidrs" {
  description = <<-EOD
    Additional IPv4 CIDR ranges added to the controller's NFS exports
    (`/etc/exports.d/slurm.exports`) without creating a CIDR-wide VPC firewall
    allow rule. Use this when clients live outside the cluster's exported
    subnetworks and either already have same-VPC tag-scoped or operator-managed
    (priority 998 or less) firewall access to the controller — such as a
    same-VPC `gke-nodeset` in a separate subnetwork (add its primary IPv4 node
    range, not secondary Pod/Service ranges, when `create_nfs_firewall_rule` is
    `true` or covered by your own allow rule) or externally managed dynamic
    nodes in the controller's VPC tagged with the Slurm cluster name — or reach
    the controller over a Private Service Connect `controller_network_attachment`
    (which arrives on `nic1` and is governed by consumer-VPC firewall rules).
    Clients in peered VPCs cannot use `source_tags` and still require
    `extra_nfs_client_cidrs`. Listing a range in both `extra_nfs_export_cidrs`
    and `extra_nfs_client_cidrs` still opens the firewall allow rule when
    `create_nfs_firewall_rules` is `true`. Entries must be canonical IPv4 CIDR
    ranges of /8 or narrower (no host bits or leading zeros). After changing
    this on a running cluster, redeploy and then run
    `sudo /slurm/scripts/setup_network_storage.py --refresh-exports` on the
    controller to update its exports.
    EOD
  type        = list(string)
  default     = []
  nullable    = false

  validation {
    condition     = alltrue([for c in var.extra_nfs_export_cidrs : try(cidrsubnet(c, 0, 0) == c, false)])
    error_message = "Each entry in extra_nfs_export_cidrs must be a canonical CIDR range with no leading zeros or host bits set, e.g. 10.0.0.0/16."
  }

  validation {
    condition     = alltrue([for c in var.extra_nfs_export_cidrs : !can(regex(":", c))])
    error_message = "extra_nfs_export_cidrs supports IPv4 ranges only."
  }

  validation {
    condition = alltrue([
      for c in var.extra_nfs_export_cidrs :
      !try(cidrsubnet(c, 0, 0) == c, false) || can(regex(":", c)) || try(tonumber(split("/", c)[1]), 0) >= 8
    ])
    error_message = "extra_nfs_export_cidrs must not contain ranges broader than /8; such ranges would export controller storage to (nearly) every host."
  }
}

variable "nfs_export_root_squash" {
  description = <<-EOD
    If true, export cluster-internal controller mounts (/home, /opt/apps and
    other controller-hosted network storage) with root_squash instead of
    no_root_squash. Root on login and compute nodes then cannot write to these
    mounts as root, which breaks tasks such as creating home directories on first
    login or installing software into /opt/apps as root. The Slurm key directory
    and GCS bucket mount always remain exported `ro,no_root_squash`. After
    changing this on a running cluster, redeploy and then run
    `sudo /slurm/scripts/setup_network_storage.py --refresh-exports` on the
    controller to update its exports.
    EOD
  type        = bool
  default     = false
  nullable    = false
}

variable "create_nfs_firewall_rules" {
  description = <<-EOD
    If true, create VPC firewall rules that allow NFS traffic (TCP/UDP ports
    111, 2049 and 20048) to the controller only from instances tagged with the
    Slurm cluster name and from `extra_nfs_client_cidrs`, and deny it from all
    other sources (ranges in `extra_nfs_export_cidrs` are added to NFS exports
    only, without a CIDR-wide firewall allow rule). Set to false if you manage
    firewall rules yourself, for example in a Shared VPC where the deployer
    cannot create firewall rules in the host project.
    EOD
  type        = bool
  default     = true
  nullable    = false
}

variable "network_storage" {
  description = "An array of network attached storage mounts to be configured on all instances."
  type = list(object({
    server_ip               = string,
    remote_mount            = string,
    local_mount             = string,
    local_mount_owner       = optional(string)
    local_mount_permissions = optional(string)
    fs_type                 = string,
    mount_options           = string,
    client_install_runner   = optional(map(string))
    mount_runner            = optional(map(string))
  }))
  default = []
}

variable "login_network_storage" {
  description = "An array of network attached storage mounts to be configured on all login nodes."
  type = list(object({
    server_ip               = string,
    remote_mount            = string,
    local_mount             = string,
    local_mount_owner       = optional(string)
    local_mount_permissions = optional(string)
    fs_type                 = string,
    mount_options           = string,
  }))
  default = []
}

variable "slurmdbd_conf_tpl" {
  description = "Slurm slurmdbd.conf template file path."
  type        = string
  default     = null
}

variable "slurm_conf_tpl" {
  type        = string
  description = "Slurm slurm.conf template file path. This path is used only if raw content is not provided in 'slurm_conf_template'."
  default     = null
}

variable "slurm_conf_template" {
  description = "Slurm slurm.conf template. Content of the file in 'slurm_conf_tpl' is used if this is not set."
  type        = string
  default     = null
}

variable "cgroup_conf_tpl" {
  description = "Slurm cgroup.conf template file path."
  type        = string
  default     = null
}

variable "controller_startup_script" {
  description = "Startup script used by the controller VM."
  type        = string
  default     = "# no-op"
}

variable "controller_startup_scripts_timeout" {
  description = <<EOD
The timeout (seconds) applied to each script in controller_startup_scripts. If
any script exceeds this timeout, then the instance setup process is considered
failed and handled accordingly.

NOTE: When set to 0, the timeout is considered infinite and thus disabled.
EOD
  type        = number
  default     = 300
}

variable "login_startup_script" {
  description = "Startup script used by the login VMs."
  type        = string
  default     = "# no-op"
}

variable "login_startup_scripts_timeout" {
  description = <<EOD
The timeout (seconds) applied to each script in login_startup_scripts. If
any script exceeds this timeout, then the instance setup process is considered
failed and handled accordingly.

NOTE: When set to 0, the timeout is considered infinite and thus disabled.
EOD
  type        = number
  default     = 300
}

variable "compute_startup_scripts_timeout" {
  description = <<EOD
The timeout (seconds) applied to each startup script in compute nodes. If
any script exceeds this timeout, then the instance setup process is considered
failed and handled accordingly.

NOTE: When set to 0, the timeout is considered infinite and thus disabled.
EOD
  type        = number
  default     = 300
}

variable "enable_chs_gpu_health_check_prolog" {
  description = <<EOD
Enable a Cluster Health Sacnner(CHS) GPU health check that slurmd executes as a prolog script whenever it is asked to run a job step from a new job allocation. Compute nodes that fail GPU health check during prolog will be marked as drained. Find more details at:
https://github.com/GoogleCloudPlatform/cluster-toolkit/tree/main/docs/CHS-Slurm.md
EOD
  type        = bool
  default     = false
  nullable    = false
}

variable "enable_chs_gpu_health_check_epilog" {
  description = <<EOD
Enable a Cluster Health Sacnner(CHS) GPU health check that slurmd executes as an epilog script after completing a job step from a new job allocation.
Compute nodes that fail GPU health check during epilog will be marked as drained. Find more details at:
https://github.com/GoogleCloudPlatform/cluster-toolkit/tree/main/docs/CHS-Slurm.md
EOD
  type        = bool
  default     = false
  nullable    = false
}

variable "prolog_scripts" {
  description = <<EOD
List of scripts to be used for Prolog. Programs for the slurmd to execute
whenever it is asked to run a job step from a new job allocation.
See https://slurm.schedmd.com/slurm.conf.html#OPT_Prolog.
EOD
  type = list(object({
    filename = string
    content  = optional(string)
    source   = optional(string)
  }))
  default = []

  validation {
    condition = alltrue([
      for script in var.prolog_scripts :
      (script.content != null && script.source == null) ||
      (script.content == null && script.source != null)
    ])
    error_message = "Either 'content' or 'source' must be defined, but not both."
  }
}

variable "epilog_scripts" {
  description = <<EOD
List of scripts to be used for Epilog. Programs for the slurmd to execute
on every node when a user's job completes.
See https://slurm.schedmd.com/slurm.conf.html#OPT_Epilog.
EOD
  type = list(object({
    filename = string
    content  = optional(string)
    source   = optional(string)
  }))
  default = []

  validation {
    condition = alltrue([
      for script in var.epilog_scripts :
      (script.content != null && script.source == null) ||
      (script.content == null && script.source != null)
    ])
    error_message = "Either 'content' or 'source' must be defined, but not both."
  }
}

variable "task_prolog_scripts" {
  description = <<EOD
List of scripts to be used for TaskProlog. Programs for the slurmd to execute
as the slurm job's owner prior to initiation of each task.
See https://slurm.schedmd.com/slurm.conf.html#OPT_TaskProlog.
EOD
  type = list(object({
    filename = string
    content  = optional(string)
    source   = optional(string)
  }))
  default = []

  validation {
    condition = alltrue([
      for script in var.task_prolog_scripts :
      (script.content != null && script.source == null) ||
      (script.content == null && script.source != null)
    ])
    error_message = "Either 'content' or 'source' must be defined, but not both."
  }
}

variable "task_epilog_scripts" {
  description = <<EOD
List of scripts to be used for TaskEpilog. Programs for the slurmd to execute
as the slurm job's owner after termination of each task.
See https://slurm.schedmd.com/slurm.conf.html#OPT_TaskEpilog.
EOD
  type = list(object({
    filename = string
    content  = optional(string)
    source   = optional(string)
  }))
  default = []

  validation {
    condition = alltrue([
      for script in var.task_epilog_scripts :
      (script.content != null && script.source == null) ||
      (script.content == null && script.source != null)
    ])
    error_message = "Either 'content' or 'source' must be defined, but not both."
  }
}

variable "enable_external_prolog_epilog" {
  description = <<EOD
Automatically enable a script that will execute prolog and epilog scripts
shared by NFS from the controller to compute nodes. Find more details at:
https://github.com/GoogleCloudPlatform/slurm-gcp/blob/master/tools/prologs-epilogs/README.md
EOD
  type        = bool
  default     = null
}

variable "cloudsql" {
  description = <<EOD
Use this database instead of the one on the controller.
  server_ip : Address of the database server.
  user      : The user to access the database as.
  password  : The password, given the user, to access the given database. (sensitive)
  db_name   : The database to access.
  user_managed_replication : The list of location and (optional) kms_key_name for secret
EOD
  type = object({
    server_ip = string
    user      = string
    password  = string # sensitive
    db_name   = string
    user_managed_replication = optional(list(object({
      location     = string
      kms_key_name = optional(string)
    })), [])
  })
  default   = null
  sensitive = true
}

variable "universe_domain" {
  description = "Domain address for alternate API universe"
  type        = string
  default     = "googleapis.com"
  nullable    = false
}

variable "endpoint_versions" {
  description = "Version of the API to use (The compute service is the only API currently supported)"
  type = object({
    compute = string
  })
  default = {
    compute = "beta"
  }
  nullable = false
}

variable "gcloud_path_override" {
  description = "Directory of the gcloud executable to be used during cleanup"
  type        = string
  default     = ""
  nullable    = false
}

variable "enable_hybrid" {
  description = <<EOD
Enables use of hybrid controller mode. When true, controller_hybrid_config will
be used instead of controller_instance_config and will disable login instances.
EOD
  type        = bool
  default     = false
}

variable "hybrid_conf" {
  description = "The hybrid configuration"
  type = object({
    slurm_bin_dir           = optional(string)
    slurm_log_dir           = optional(string)
    slurm_control_host      = string
    slurm_control_host_port = optional(string)
    slurm_control_addr      = optional(string)
    slurm_uid               = optional(number)
    slurm_gid               = optional(number)
    service_account_email   = optional(string)
    google_app_cred_path    = optional(string)
    slurm_version           = optional(string)
  })
  default = null
}

variable "output_dir" {
  type        = string
  description = <<EOD
Directory where this module will write its files to. These files include:
cloud.conf; cloud_gres.conf; config.yaml; resume.py; suspend.py; and util.py.
EOD
  default     = null
}

variable "install_dir" {
  type        = string
  description = <<EOD
Directory where the hybrid configuration directory will be installed on the
on-premise controller (e.g. /etc/slurm/hybrid). This updates the prefix path
for the resume and suspend scripts in the generated `cloud.conf` file.

This variable should be used when the TerraformHost and the SlurmctldHost
are different.

This will default to var.output_dir if null.
EOD
  default     = null
}

# DEPRECATED VARIABLES

variable "enable_devel" { # tflint-ignore: terraform_unused_declarations
  description = "DEPRECATED: `enable_devel` is always on."
  type        = bool
  default     = null
  validation {
    condition     = var.enable_devel == null
    error_message = "DEPRECATED: It is always on, remove `enable_devel` variable."
  }
}

variable "disable_default_mounts" { # tflint-ignore: terraform_unused_declarations
  description = "DEPRECATED: Use `enable_default_mounts` instead."
  type        = bool
  default     = null
  validation {
    condition     = var.disable_default_mounts == null
    error_message = "DEPRECATED: Use `enable_default_mounts` instead."
  }
}

variable "enable_slurm_gcp_plugins" { # tflint-ignore: terraform_unused_declarations
  description = <<EOD
DEPRECATED: Slurm GCP plugins have been deprecated.
Instead of 'max_hops' plugin please use the 'placement_max_distance' nodeset property.
Instead of 'enable_vpmu' plugin please use 'advanced_machine_features.performance_monitoring_unit' nodeset property.
EOD
  type        = any
  default     = null

  validation {
    condition     = var.enable_slurm_gcp_plugins == null
    error_message = <<EOD
DEPRECATED: Slurm GCP plugins have been deprecated.
Instead of 'max_hops' plugin please use the 'placement_max_distance' nodeset property.
Instead of 'enable_vpmu' plugin please use 'advanced_machine_features.performance_monitoring_unit' nodeset property.
EOD
  }
}


variable "compute_startup_script" { # tflint-ignore: terraform_unused_declarations
  description = <<EOD
DEPRECATED: `compute_startup_script` has been deprecated.
Use `startup_script` of nodeset module instead.
EOD
  type        = any
  default     = null

  validation {
    condition     = var.compute_startup_script == null
    error_message = <<EOD
DEPRECATED: `compute_startup_script` has been deprecated.
Use `startup_script` of nodeset module instead.
EOD
  }
}

variable "slurm_bucket_kms_key" {
  description = "Customer-managed encryption key self-link to use for the Slurm configuration bucket."
  type        = string
  default     = null
}
