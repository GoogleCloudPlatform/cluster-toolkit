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
  labels = merge(var.labels, { ghpc_module = "gke-cluster", ghpc_role = "scheduler" })
}

resource "time_static" "exclusion_start" {
  count = length(var.maintenance_exclusions) > 0 ? 1 : 0
}

locals {
  # Inference Gateway retains its existing prerequisites.
  enable_gateway_api = var.enable_gateway_api || var.enable_inference_gateway

  upgrade_settings = {
    strategy        = var.upgrade_settings.strategy
    max_surge       = coalesce(var.upgrade_settings.max_surge, 0)
    max_unavailable = coalesce(var.upgrade_settings.max_unavailable, 1)
  }
}

locals {
  dash             = var.prefix_with_deployment_name && var.name_suffix != "" ? "-" : ""
  prefix           = var.prefix_with_deployment_name ? var.deployment_name : ""
  name_maybe_empty = "${local.prefix}${local.dash}${var.name_suffix}"
  name             = local.name_maybe_empty != "" ? local.name_maybe_empty : "NO-NAME-GIVEN"

  cluster_authenticator_security_group = var.authenticator_security_group == null ? [] : [{
    security_group = var.authenticator_security_group
  }]

  default_sa_email = "${data.google_project.project.number}-compute@developer.gserviceaccount.com"
  sa_email         = coalesce(var.service_account_email, local.default_sa_email)

  # additional VPCs enable multi networking
  derived_enable_multi_networking = coalesce(var.enable_multi_networking, length(var.additional_networks) > 0)

  # multi networking needs enabled Dataplane v2
  derived_enable_dataplane_v2 = coalesce(var.enable_dataplane_v2, local.derived_enable_multi_networking)

  default_logging_component = [
    "SYSTEM_COMPONENTS",
    "WORKLOADS"
  ]

  # Check if n4-standard-4 is present across all target system node pool zones
  n4_available_in_catalog = length(local.target_system_node_pool_zones) > 0 && alltrue([
    for z in local.target_system_node_pool_zones : length(data.google_compute_machine_types.available_system_machines[z].machine_types) > 0
  ])

  # Choose the default based on confidential mode and N4 catalog availability:
  # 1. If confidential nodes are enabled, default to n2d-standard-4 (Confidential VM support).
  # 2. Otherwise, if n4-standard-4 is in the catalog, default to n4-standard-4 (Gen 4 primary).
  # 3. If n4-standard-4 is not in the catalog, fall back to n2d-standard-4 (E2-less fallback).
  default_system_node_pool_machine_type = var.enable_confidential_nodes ? "n2d-standard-4" : (
    local.n4_available_in_catalog ? "n4-standard-4" : "n2d-standard-4"
  )
  # Fallback to the default if the user left it null
  system_node_pool_machine_type = coalesce(var.system_node_pool_machine_type, local.default_system_node_pool_machine_type)
  # Choose default disk type based on confidential storage mode.
  # If enable_confidential_storage is false, we default to null to let GKE use its standard default boot disk.
  # This avoids generating a Terraform diff (e.g. pd-standard -> pd-balanced) and triggering recreation of the system node pool on existing clusters.
  system_node_pool_disk_type = var.system_node_pool_disk_type != null ? var.system_node_pool_disk_type : (var.enable_confidential_storage ? "hyperdisk-balanced" : null)
}

# GKE Node Auto-Provisioning (NAP) locals
locals {
  autoscaling_enabled = var.cluster_autoscaling != null
  autoscaling_config = local.autoscaling_enabled ? var.cluster_autoscaling : {
    limits                        = []
    service_account_email         = ""
    oauth_scopes                  = []
    autoprovisioning_disk_size_gb = null
    autoprovisioning_disk_type    = null
    autoprovisioning_auto_upgrade = null
    autoprovisioning_auto_repair  = null
    autoprovisioning_cpu_max      = null
    autoprovisioning_memory_max   = null
  }

  has_autoscaling_limits = local.autoscaling_enabled && length(local.autoscaling_config.limits) > 0
  nap_service_account    = local.autoscaling_enabled ? (local.autoscaling_config.service_account_email != "" ? local.autoscaling_config.service_account_email : local.sa_email) : null

  # These maximum values represent massive upper bounds for the GKE Node Auto-Provisioning 
  # and Cluster Autoscaler to allow essentially unlimited CPU and memory scaling for the cluster.
  nap_cpu_max    = local.autoscaling_enabled ? local.autoscaling_config.autoprovisioning_cpu_max : null
  nap_memory_max = local.autoscaling_enabled ? local.autoscaling_config.autoprovisioning_memory_max : null

  user_provided_resource_types = local.has_autoscaling_limits ? [for limit in local.autoscaling_config.limits : limit.autoprovisioning_resource_type] : []

  add_default_cpu    = local.autoscaling_enabled && !contains(local.user_provided_resource_types, "cpu")
  add_default_memory = local.autoscaling_enabled && !contains(local.user_provided_resource_types, "memory")

  machine_mappings = jsondecode(var.machine_mappings_json)
}

data "google_project" "project" {
  project_id = var.project_id
}

data "google_compute_zones" "available" {
  project = var.project_id
  region  = var.region
  status  = "UP"
}

locals {
  candidate_zones = toset(
    var.system_node_pool_zones != null ? var.system_node_pool_zones : (
      var.cluster_availability_type == "ZONAL" ? (var.zone != null ? [var.zone] : []) : [
        for z in data.google_compute_zones.available.names : z if can(regex("-[a-z]$", z))
      ]
    )
  )
  target_system_node_pool_zones = var.system_node_pool_machine_type != null ? toset([]) : local.candidate_zones
  default_cpu_np_machine_type   = var.enable_confidential_nodes ? "n2d-standard-64" : "n4-standard-64"
  cpu_np_machine_type           = var.pathways_cpu_node_pool_machine_type != null ? trimspace(var.pathways_cpu_node_pool_machine_type) : local.default_cpu_np_machine_type
  cpu_np_is_custom_machine_type = can(regex("^(?:[a-z][a-z0-9]*-)?custom-[0-9]+-[0-9]+(?:-ext)?$", local.cpu_np_machine_type))
  # Machine families that support Confidential GKE Nodes.
  confidential_machine_type_regex = "^(n2d-|c2d-|c3d?-|t2d-|g4-)"
  cpu_np_candidate_zones          = var.enable_pathways_for_tpus ? local.candidate_zones : toset([])
  cpu_np_available_zones = local.cpu_np_is_custom_machine_type ? sort(local.cpu_np_candidate_zones) : sort([
    for z, m in data.google_compute_machine_types.available_cpu_np_machines :
    z if length(m.machine_types) > 0
  ])
}

data "google_compute_machine_types" "available_system_machines" {
  for_each = local.target_system_node_pool_zones
  project  = var.project_id
  zone     = each.value
  filter   = "name = \"n4-standard-4\""
}

data "google_compute_machine_types" "available_cpu_np_machines" {
  for_each = local.cpu_np_is_custom_machine_type ? toset([]) : local.cpu_np_candidate_zones
  project  = var.project_id
  zone     = each.value
  filter   = "name = \"${local.cpu_np_machine_type}\""
}

data "google_container_engine_versions" "version_prefix_filter" {
  provider       = google-beta
  location       = var.cluster_availability_type == "ZONAL" ? var.zone : var.region
  version_prefix = var.version_prefix
}

locals {
  latest_master_version  = data.google_container_engine_versions.version_prefix_filter.latest_master_version
  latest_channel_version = lookup(data.google_container_engine_versions.version_prefix_filter.release_channel_latest_version, var.release_channel, local.latest_master_version)
  master_version = var.min_master_version != null ? var.min_master_version : (
    var.release_channel != "UNSPECIFIED" ? local.latest_channel_version : local.latest_master_version
  )

  mldiagnostics_minimum_version            = "1.35.0-gke.3065000"
  mldiagnostics_daemon_wlm_minimum_version = "1.36.4-gke.1247000"
  mldiagnostics_daemon_supported_regions = [
    "asia-south1",
    "europe-west1",
    "us-central1",
    "us-east1",
    "us-east4",
    "us-east5",
    "us-west1",
  ]
  mldiagnostics_daemon_region = var.cluster_availability_type == "ZONAL" ? try(
    regex("^([a-z]+-[a-z0-9]+[0-9]+)-[a-z][a-z0-9]*$", trimspace(var.zone))[0],
    trimspace(var.region),
    "",
  ) : try(trimspace(var.region), "")
  high_scale_checkpointing_minimum_version = "1.32.4-gke.1415000"

  # Expand comma-separated CIDRs inside master_authorized_networks[*].cidr_block.
  # Single-CIDR entries keep their exact display_name to avoid Day-2 diffs;
  # multi-CIDR entries get -0, -1, ... suffixes. Duplicate CIDRs keep the
  # first entry's display_name.
  expanded_master_authorized_networks = flatten([
    for net in coalesce(var.master_authorized_networks, []) : [
      for idx, cidr in distinct([
        for c in split(",", net.cidr_block) : trimspace(c)
        if trimspace(c) != ""
        ]) : {
        cidr_block = cidr
        display_name = length(distinct([
          for c in split(",", net.cidr_block) : trimspace(c)
          if trimspace(c) != ""
        ])) == 1 ? net.display_name : "${net.display_name}-${idx}"
      }
    ]
  ])

  master_authorized_network_first_index = {
    for cidr in distinct([for n in local.expanded_master_authorized_networks : n.cidr_block]) :
    cidr => index([for n in local.expanded_master_authorized_networks : n.cidr_block], cidr)
  }

  master_authorized_networks = [
    for idx, n in local.expanded_master_authorized_networks : n
    if local.master_authorized_network_first_index[n.cidr_block] == idx
  ]
}


module "slice_controller_version_check" {
  source          = "../../internal/semver_compare"
  current_version = local.master_version
  minimum_version = "1.35.0-gke.274500"
}

module "mldiagnostics_version_check" {
  source          = "../../internal/semver_compare"
  current_version = local.master_version
  minimum_version = local.mldiagnostics_minimum_version
}

module "mldiagnostics_daemon_version_check" {
  source          = "../../internal/semver_compare"
  current_version = local.master_version
  minimum_version = local.mldiagnostics_daemon_wlm_minimum_version
}

check "ml_diagnostics_daemon_gke_version" {
  assert {
    condition     = !var.enable_ml_diagnostics_daemon || module.mldiagnostics_daemon_version_check.is_greater_than_or_equal
    error_message = "Google Cloud ML Diagnostics Workload Monitoring and Auto-Capture require GKE ${local.mldiagnostics_daemon_wlm_minimum_version} or higher (configured version resolves to ${local.master_version}). Continuous profiling (TPUs) and on-demand profiling still operate on GKE ${local.mldiagnostics_minimum_version} or higher."
  }
}

check "ml_diagnostics_daemon_region" {
  assert {
    condition     = !var.enable_ml_diagnostics_daemon || contains(local.mldiagnostics_daemon_supported_regions, local.mldiagnostics_daemon_region)
    error_message = "Region \"${local.mldiagnostics_daemon_region}\" is not in the currently supported Google Cloud ML Diagnostics daemon regions (${join(", ", local.mldiagnostics_daemon_supported_regions)}); the daemon may fail to register or report incomplete Workload Monitoring and telemetry. See https://docs.cloud.google.com/tpu/docs/ml-diagnostics/overview."
  }
}

module "high_scale_checkpointing_version_check" {
  source          = "../../internal/semver_compare"
  current_version = local.master_version
  minimum_version = local.high_scale_checkpointing_minimum_version
}

resource "terraform_data" "validate_high_scale_checkpointing_version" {
  lifecycle {
    precondition {
      condition     = !var.enable_multi_tier_checkpointing || module.high_scale_checkpointing_version_check.is_greater_than_or_equal
      error_message = "GKE-managed High Scale Checkpointing (MTC) requires a GKE version of ${local.high_scale_checkpointing_minimum_version} or higher. Please update 'version_prefix' or 'min_master_version'."
    }
    precondition {
      condition     = !var.enable_multi_tier_checkpointing || var.enable_gcsfuse_csi
      error_message = "The variable 'enable_gcsfuse_csi' must be set to true when 'enable_multi_tier_checkpointing' is enabled."
    }
  }
}

resource "google_container_cluster" "gke_cluster" {
  provider = google-beta

  project         = var.project_id
  name            = local.name
  location        = var.cluster_availability_type == "ZONAL" ? var.zone : var.region
  resource_labels = local.labels
  networking_mode = var.networking_mode
  # decouple node pool lifecycle from cluster life cycle
  remove_default_node_pool = true
  initial_node_count       = 1 # must be set when remove_default_node_pool is set
  node_locations           = var.system_node_pool_zones

  deletion_protection = var.deletion_protection

  dynamic "enable_k8s_beta_apis" {
    for_each = var.enable_k8s_beta_apis != null ? [1] : []
    content {
      enabled_apis = var.enable_k8s_beta_apis
    }
  }

  network    = var.network_id
  subnetwork = var.subnetwork_self_link

  # Note: the existence of the "master_authorized_networks_config" block enables
  # the master authorized networks even if it's empty.
  master_authorized_networks_config {
    dynamic "cidr_blocks" {
      for_each = local.master_authorized_networks
      content {
        cidr_block   = cidr_blocks.value.cidr_block
        display_name = cidr_blocks.value.display_name
      }
    }
    gcp_public_cidrs_access_enabled = var.gcp_public_cidrs_access_enabled
  }

  private_ipv6_google_access = var.enable_private_ipv6_google_access ? "PRIVATE_IPV6_GOOGLE_ACCESS_TO_GOOGLE" : "PRIVATE_IPV6_GOOGLE_ACCESS_DISABLED"
  default_max_pods_per_node  = var.default_max_pods_per_node
  master_auth {
    client_certificate_config {
      issue_client_certificate = false
    }
  }

  enable_shielded_nodes = var.enable_shielded_nodes

  dynamic "cluster_autoscaling" {
    for_each = local.autoscaling_enabled ? [1] : []
    content {
      enabled = true

      # Controls autoscaling algorithm of node-pools
      autoscaling_profile = var.autoscaling_profile

      dynamic "resource_limits" {
        for_each = concat(
          local.add_default_cpu ? [{ type = "cpu", min = 1, max = local.nap_cpu_max }] : [],
          local.add_default_memory ? [{ type = "memory", min = 1, max = local.nap_memory_max }] : [],
          local.has_autoscaling_limits ? [
            for limit in local.autoscaling_config.limits : {
              type = lookup(
                local.machine_mappings.machine_family_to_label_map,
                length(split("-", limit.autoprovisioning_resource_type)) > 1 ? join("-", slice(split("-", limit.autoprovisioning_resource_type), 0, length(split("-", limit.autoprovisioning_resource_type)) - 1)) : limit.autoprovisioning_resource_type,
                limit.autoprovisioning_resource_type
              )
              min = 0
              max = limit.autoprovisioning_max_count
            }
          ] : []
        )
        content {
          resource_type = resource_limits.value.type
          minimum       = resource_limits.value.min
          maximum       = resource_limits.value.max
        }
      }

      auto_provisioning_defaults {
        service_account = local.nap_service_account
        oauth_scopes    = local.autoscaling_config.oauth_scopes

        management {
          auto_upgrade = local.autoscaling_config.autoprovisioning_auto_upgrade
          auto_repair  = local.autoscaling_config.autoprovisioning_auto_repair
        }

        disk_size = local.autoscaling_config.autoprovisioning_disk_size_gb
        disk_type = local.autoscaling_config.autoprovisioning_disk_type
      }
    }
  }

  datapath_provider = local.derived_enable_dataplane_v2 ? "ADVANCED_DATAPATH" : "LEGACY_DATAPATH"

  enable_multi_networking = local.derived_enable_multi_networking

  enable_fqdn_network_policy = var.enable_fqdn_network_policy

  network_policy {
    # Enabling NetworkPolicy for clusters with DatapathProvider=ADVANCED_DATAPATH
    # is not allowed. Dataplane V2 will take care of network policy enforcement
    # instead.
    enabled = try(var.network_policy.enabled, false)
    # GKE Dataplane V2 support. This must be set to PROVIDER_UNSPECIFIED in
    # order to let the datapath_provider take effect.
    # https://github.com/terraform-google-modules/terraform-google-kubernetes-engine/issues/656#issuecomment-720398658
    provider = try(var.network_policy.provider, "PROVIDER_UNSPECIFIED")
  }

  private_cluster_config {
    enable_private_nodes    = var.enable_private_nodes
    enable_private_endpoint = var.enable_private_endpoint
    master_ipv4_cidr_block  = var.master_ipv4_cidr_block
    master_global_access_config {
      enabled = var.enable_master_global_access
    }
  }

  ip_allocation_policy {
    cluster_secondary_range_name  = var.pods_ip_range_name
    services_secondary_range_name = var.services_ip_range_name
  }

  workload_identity_config {
    workload_pool = "${var.project_id}.svc.id.goog"
  }

  vertical_pod_autoscaling {
    enabled = var.enable_vertical_pod_autoscaling
  }

  dynamic "gateway_api_config" {
    for_each = local.enable_gateway_api ? [1] : []
    content {
      channel = "CHANNEL_STANDARD"
    }
  }

  dynamic "authenticator_groups_config" {
    for_each = local.cluster_authenticator_security_group
    content {
      security_group = authenticator_groups_config.value.security_group
    }
  }

  release_channel {
    channel = var.release_channel
  }
  min_master_version = local.master_version

  maintenance_policy {
    dynamic "daily_maintenance_window" {
      for_each = var.maintenance_start_time != null ? [1] : []
      content {
        start_time = var.maintenance_start_time
      }
    }

    dynamic "maintenance_exclusion" {
      for_each = var.maintenance_exclusions
      content {
        exclusion_name = maintenance_exclusion.value.name
        start_time     = coalesce(maintenance_exclusion.value.start_time, time_static.exclusion_start[0].rfc3339)
        end_time       = maintenance_exclusion.value.end_time
        exclusion_options {
          scope             = maintenance_exclusion.value.exclusion_scope
          end_time_behavior = maintenance_exclusion.value.exclusion_end_time_behavior
        }
      }
    }
  }

  dynamic "dns_config" {
    for_each = var.cloud_dns_config != null ? [1] : []
    content {
      additive_vpc_scope_dns_domain = var.cloud_dns_config.additive_vpc_scope_dns_domain
      cluster_dns                   = var.cloud_dns_config.cluster_dns
      cluster_dns_scope             = var.cloud_dns_config.cluster_dns_scope
      cluster_dns_domain            = var.cloud_dns_config.cluster_dns_domain
    }
  }

  addons_config {
    gcp_filestore_csi_driver_config {
      enabled = var.enable_filestore_csi
    }
    gcs_fuse_csi_driver_config {
      enabled = var.enable_gcsfuse_csi
    }
    dynamic "high_scale_checkpointing_config" {
      for_each = var.enable_multi_tier_checkpointing ? [1] : []
      content {
        enabled = true
      }
    }
    gce_persistent_disk_csi_driver_config {
      enabled = var.enable_persistent_disk_csi
    }
    dns_cache_config {
      enabled = var.enable_node_local_dns_cache
    }
    parallelstore_csi_driver_config {
      enabled = var.enable_parallelstore_csi
    }
    ray_operator_config {
      enabled = var.enable_ray_operator
    }
    lustre_csi_driver_config {
      enabled = var.enable_managed_lustre_csi
    }
    dynamic "http_load_balancing" {
      for_each = local.enable_gateway_api ? [1] : []
      content {
        disabled = false
      }
    }
    slice_controller_config {
      enabled = var.enable_slice_controller
    }
    network_policy_config {
      disabled = !try(var.network_policy.enabled, false)
    }
  }

  # Emit the block only when enabled. The provider marks confidential_nodes
  # ForceNew, so sending `enabled = false` to a cluster created without the
  # block plans a full cluster replacement on every pre-existing cluster.
  dynamic "confidential_nodes" {
    for_each = var.enable_confidential_nodes ? [1] : []
    content {
      enabled                    = true
      confidential_instance_type = var.confidential_instance_type
    }
  }


  timeouts {
    create = var.timeout_create
    update = var.timeout_update
    delete = var.timeout_delete
  }


  dynamic "node_pool_defaults" {
    for_each = var.enable_gcfs ? [1] : []
    content {
      node_config_defaults {
        gcfs_config {
          enabled = true
        }
      }
    }
  }

  node_config {
    machine_type = local.system_node_pool_machine_type
    shielded_instance_config {
      enable_secure_boot          = var.system_node_pool_enable_secure_boot
      enable_integrity_monitoring = true
    }
  }

  control_plane_endpoints_config {
    dns_endpoint_config {
      allow_external_traffic = var.enable_external_dns_endpoint
    }
  }

  lifecycle {
    # Ignore all changes to the default node pool. It's being removed after creation.
    ignore_changes = [
      node_config,
      min_master_version,
      # Ignore unmanaged Fleet membership added out-of-band (e.g. Connect Gateway)
      fleet,
      # Ignore cluster-level node_locations on regional clusters to prevent fighting GKE regional zone defaults
      node_locations,
    ]
    precondition {
      condition     = var.default_max_pods_per_node == null || var.networking_mode == "VPC_NATIVE"
      error_message = "default_max_pods_per_node does not work on `routes-based` clusters, that don't have IP Aliasing enabled."
    }
    precondition {
      condition     = coalesce(var.enable_dataplane_v2, true) || !local.derived_enable_multi_networking
      error_message = "'enable_dataplane_v2' cannot be false when enabling multi networking."
    }
    precondition {
      condition     = coalesce(var.enable_multi_networking, true) || length(var.additional_networks) == 0
      error_message = "'enable_multi_networking' cannot be false when using multivpc module, which passes additional_networks."
    }
    precondition {
      condition = (
        !var.enable_slice_controller ||
        module.slice_controller_version_check.is_greater_than_or_equal
      )
      error_message = "The GKE Slice Controller requires a GKE version of 1.35.0-gke.274500 or higher. Please update 'version_prefix' or 'min_master_version'."
    }
    precondition {
      condition     = !(local.derived_enable_dataplane_v2 && try(var.network_policy.enabled, false))
      error_message = "Enabling network policy (Calico) is not supported when GKE Dataplane V2 is enabled. Dataplane V2 automatically manages network policy enforcement."
    }
    precondition {
      condition     = !var.enable_fqdn_network_policy || local.derived_enable_dataplane_v2
      error_message = "FQDN Network Policy requires GKE Dataplane V2 to be enabled."
    }
    precondition {
      condition     = !var.enable_confidential_nodes || can(regex(local.confidential_machine_type_regex, local.system_node_pool_machine_type))
      error_message = "The system_node_pool_machine_type must be a confidential-compatible machine type (e.g., n2d, c2d, c3d, c3, t2d, g4) when enable_confidential_nodes is true."
    }

    precondition {
      condition     = !var.enable_pathways_for_tpus || !var.enable_confidential_nodes || can(regex(local.confidential_machine_type_regex, local.cpu_np_machine_type))
      error_message = "pathways_cpu_node_pool_machine_type '${local.cpu_np_machine_type}' must be a Confidential VM compatible machine type (n2d, c2d, c3, c3d, t2d, or g4) when enable_confidential_nodes and enable_pathways_for_tpus are true."
    }

    precondition {
      condition     = !var.enable_pathways_for_tpus || length(local.cpu_np_available_zones) > 0
      error_message = "Machine type '${local.cpu_np_machine_type}' required for Pathways (cpu-np) is not available in target zone(s): ${length(local.cpu_np_candidate_zones) > 0 ? join(", ", sort(local.cpu_np_candidate_zones)) : "none specified"}. Choose a region or zone with '${local.cpu_np_machine_type}' support, set 'pathways_cpu_node_pool_machine_type' to an available machine type, update or unset 'system_node_pool_zones', or set 'enable_pathways_for_tpus' to false."
    }
  }

  monitoring_config {
    enable_components = var.enable_dcgm_monitoring ? distinct(concat(var.monitoring_components, ["DCGM"])) : var.monitoring_components
    managed_prometheus {
      enabled = true
      auto_monitoring_config {
        scope = var.auto_monitoring_scope
      }
    }
  }

  logging_config {
    enable_components = local.default_logging_component
  }

  dynamic "managed_machine_learning_diagnostics_config" {
    for_each = var.enable_ml_diagnostics ? [1] : []
    content {
      enabled = true
    }
  }
}

# We define explicit node pools, so that it can be modified without
# having to destroy the entire cluster.
resource "google_container_node_pool" "system_node_pools" {
  provider = google-beta
  count    = var.system_node_pool_enabled ? 1 : 0

  project        = var.project_id
  name           = var.system_node_pool_name
  cluster        = var.cluster_reference_type == "NAME" ? google_container_cluster.gke_cluster.name : google_container_cluster.gke_cluster.self_link
  location       = var.cluster_availability_type == "ZONAL" ? var.zone : var.region
  node_locations = var.system_node_pool_zones
  version        = local.master_version

  autoscaling {
    total_min_node_count = var.system_node_pool_node_count.total_min_nodes
    total_max_node_count = var.system_node_pool_node_count.total_max_nodes
  }

  upgrade_settings {
    strategy        = local.upgrade_settings.strategy
    max_surge       = local.upgrade_settings.max_surge
    max_unavailable = local.upgrade_settings.max_unavailable
  }

  management {
    auto_repair  = true
    auto_upgrade = true
  }

  node_config {
    labels                      = var.system_node_pool_kubernetes_labels
    resource_labels             = local.labels
    service_account             = var.service_account_email
    oauth_scopes                = var.service_account_scopes
    machine_type                = local.system_node_pool_machine_type
    disk_size_gb                = var.system_node_pool_disk_size_gb
    disk_type                   = local.system_node_pool_disk_type
    enable_confidential_storage = var.enable_confidential_storage
    boot_disk_kms_key           = var.boot_disk_kms_key

    dynamic "confidential_nodes" {
      for_each = var.enable_confidential_nodes ? [1] : []
      content {
        enabled                    = true
        confidential_instance_type = var.confidential_instance_type
      }
    }

    dynamic "taint" {
      for_each = var.system_node_pool_taints
      content {
        key    = taint.value.key
        value  = taint.value.value
        effect = taint.value.effect
      }
    }

    # Forcing the use of the Container-optimized image, as it is the only
    # image with the proper logging daemon installed.
    #
    # cos images use Shielded VMs since v1.13.6-gke.0.
    # https://cloud.google.com/kubernetes-engine/docs/how-to/node-images
    #
    # We use COS_CONTAINERD to be compatible with (optional) gVisor.
    # https://cloud.google.com/kubernetes-engine/docs/how-to/sandbox-pods
    image_type = var.system_node_pool_image_type

    shielded_instance_config {
      enable_secure_boot          = var.system_node_pool_enable_secure_boot
      enable_integrity_monitoring = true
    }

    gvnic {
      enabled = var.system_node_pool_image_type == "COS_CONTAINERD"
    }

    # Implied by Workload Identity
    workload_metadata_config {
      mode = "GKE_METADATA"
    }
    # Implied by workload identity.
    metadata = {
      "disable-legacy-endpoints" = "true"
    }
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
      node_config[0].taint,
      version,
    ]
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
      condition     = !var.enable_confidential_storage || (var.boot_disk_kms_key != null && var.boot_disk_kms_key != "")
      error_message = "A valid boot_disk_kms_key must be provided when enable_confidential_storage is true to satisfy GKE Confidential Storage requirements."
    }
    precondition {
      condition     = !var.enable_confidential_storage || (local.system_node_pool_disk_type != null && can(regex("^hyperdisk", local.system_node_pool_disk_type)))
      error_message = "Confidential Storage (enable_confidential_storage = true) is only supported on Hyperdisks. Please set system_node_pool_disk_type to 'hyperdisk-balanced' or another hyperdisk type."
    }
    precondition {
      # If confidential storage is disabled, and the disk type is hyperdisk, the machine family must support standard hyperdisk boot disks.
      condition = (
        var.enable_confidential_storage ||
        !can(regex("^hyperdisk", coalesce(local.system_node_pool_disk_type, ""))) ||
        !can(regex("^(n2d-|n2-|e2-|c2-|c2d-|t2d-|t2a-)", local.system_node_pool_machine_type))
      )
      error_message = "Standard Hyperdisk boot disks are not supported on machine type ${local.system_node_pool_machine_type} when enable_confidential_storage is false. Please set enable_confidential_storage to true, or use a standard persistent disk type (e.g., 'pd-balanced') for system_node_pool_disk_type."
    }
  }
}

resource "google_container_node_pool" "cpu_np" {
  provider = google-beta
  count    = var.enable_pathways_for_tpus ? 1 : 0

  project  = var.project_id
  name     = "cpu-np"
  cluster  = var.cluster_reference_type == "NAME" ? google_container_cluster.gke_cluster.name : google_container_cluster.gke_cluster.self_link
  location = var.cluster_availability_type == "ZONAL" ? var.zone : var.region
  # Preserve var.system_node_pool_zones (null by default) when all candidate zones support the resolved machine type
  # so GKE keeps its 3-zone regional default instead of expanding to all zones (e.g., 4 in us-central1).
  node_locations = length(local.cpu_np_available_zones) == length(local.cpu_np_candidate_zones) ? var.system_node_pool_zones : local.cpu_np_available_zones
  version        = local.master_version

  autoscaling {
    total_min_node_count = var.pathways_cpu_node_pool_total_min_nodes
    total_max_node_count = var.pathways_cpu_node_pool_total_max_nodes
  }

  management {
    auto_repair  = true
    auto_upgrade = true
  }

  node_config {
    resource_labels             = local.labels
    service_account             = var.service_account_email
    oauth_scopes                = ["https://www.googleapis.com/auth/cloud-platform"]
    machine_type                = local.cpu_np_machine_type
    disk_type                   = var.enable_confidential_storage ? "hyperdisk-balanced" : null
    enable_confidential_storage = var.enable_confidential_storage ? true : null
    boot_disk_kms_key           = var.enable_confidential_storage ? var.boot_disk_kms_key : null
    image_type                  = var.system_node_pool_image_type

    dynamic "confidential_nodes" {
      for_each = var.enable_confidential_nodes ? [1] : []
      content {
        enabled                    = true
        confidential_instance_type = var.confidential_instance_type
      }
    }

    shielded_instance_config {
      enable_secure_boot          = var.system_node_pool_enable_secure_boot
      enable_integrity_monitoring = true
    }

    gvnic {
      enabled = var.system_node_pool_image_type == "COS_CONTAINERD"
    }

    workload_metadata_config {
      mode = "GKE_METADATA"
    }

    metadata = {
      "disable-legacy-endpoints" = "true"
    }
  }

  timeouts {
    create = var.timeout_create
    update = var.timeout_update
    delete = var.timeout_delete
  }

  lifecycle {
    ignore_changes = [
      # Ignore resource_labels to prevent node pool replacement on blueprint/metadata renames
      node_config[0].resource_labels,
      version,
    ]

    precondition {
      condition     = var.pathways_cpu_node_pool_total_max_nodes >= var.pathways_cpu_node_pool_total_min_nodes
      error_message = "pathways_cpu_node_pool_total_max_nodes must be greater than or equal to pathways_cpu_node_pool_total_min_nodes."
    }

    precondition {
      condition     = !var.enable_confidential_storage || (var.boot_disk_kms_key != null && var.boot_disk_kms_key != "")
      error_message = "A valid boot_disk_kms_key must be provided when enable_confidential_storage is true to satisfy GKE Confidential Storage requirements."
    }
  }
}

resource "kubernetes_namespace" "user_namespace" {
  count = var.namespace != "default" ? 1 : 0

  metadata {
    name = var.namespace
  }

  depends_on = [
    google_container_cluster.gke_cluster
  ]
}

resource "kubernetes_labels" "workload_namespace_labels" {
  count       = var.enable_ml_diagnostics ? 1 : 0
  api_version = "v1"
  kind        = "Namespace"

  metadata {
    name = var.namespace
  }

  labels = {
    "managed-mldiagnostics-gke" = "true"
  }

  depends_on = [
    google_container_cluster.gke_cluster,
    kubernetes_namespace.user_namespace
  ]
}

module "workload_identity" {
  count   = var.configure_workload_identity_sa ? 1 : 0
  source  = "terraform-google-modules/kubernetes-engine/google//modules/workload-identity"
  version = ">= 46.0"

  use_existing_gcp_sa = true
  name                = var.k8s_service_account_name
  namespace           = var.namespace
  gcp_sa_name         = local.sa_email
  project_id          = var.project_id

  providers = {
    kubernetes = kubernetes
  }

  # https://github.com/terraform-google-modules/terraform-google-kubernetes-engine/issues/1059
  depends_on = [
    data.google_project.project,
    google_container_cluster.gke_cluster,
    kubernetes_namespace.user_namespace
  ]
}

locals {
  k8s_service_account_name = one(module.workload_identity[*].k8s_service_account_name)
}

locals {
  # Separate gvnic and rdma networks and assign indexes
  gvnic_networks = [for idx, net in [for n in var.additional_networks : n if strcontains(upper(n.nic_type), "GVNIC")] :
    merge(net, { name = "${var.k8s_network_names.gvnic_prefix}${idx + var.k8s_network_names.gvnic_start_index}${var.k8s_network_names.gvnic_postfix}" })
  ]

  rdma_networks = [for idx, net in [for n in var.additional_networks : n if strcontains(upper(n.nic_type), "RDMA")] :
    merge(net, { name = "${var.k8s_network_names.rdma_prefix}${idx + var.k8s_network_names.rdma_start_index}${var.k8s_network_names.rdma_postfix}" })
  ]

  all_networks = concat(local.gvnic_networks, local.rdma_networks)
}

module "kubectl_apply" {
  source = "../../management/kubectl-apply"

  cluster_id = google_container_cluster.gke_cluster.id
  project_id = var.project_id

  apply_manifests = concat(flatten([
    for idx, network_info in local.all_networks : [
      {
        name   = length(network_info.name) <= 35 ? "netparam-${network_info.name}" : "netparam-${substr(network_info.name, 0, 29)}-${substr(sha1(network_info.name), 0, 5)}"
        source = "${path.module}/templates/gke-network-paramset.yaml.tftpl",
        template_vars = {
          name            = network_info.name,
          network_name    = network_info.network
          subnetwork_name = network_info.subnetwork,
          device_mode     = strcontains(upper(network_info.nic_type), "RDMA") ? "RDMA" : "NetDevice"
        }
      },
      {
        name          = length(network_info.name) <= 37 ? "netobj-${network_info.name}" : "netobj-${substr(network_info.name, 0, 31)}-${substr(sha1(network_info.name), 0, 5)}"
        source        = "${path.module}/templates/network-object.yaml.tftpl",
        template_vars = { name = network_info.name }
      }
    ]
    ]),
    var.enable_inference_gateway ? [
      {
        name          = "inference-gateway"
        source        = "https://github.com/kubernetes-sigs/gateway-api-inference-extension/releases/download/v1.0.0/manifests.yaml",
        template_vars = {}
      }
    ] : [],
    var.enable_ml_diagnostics_daemon ? [
      {
        name             = "diagon-daemon"
        source           = "${path.module}/templates/diagon-daemon.yaml.tftpl"
        wait_for_rollout = false
        template_vars = {
          image = var.ml_diagnostics_daemon_image
        }
      }
    ] : []
  )
}

resource "terraform_data" "validate_ml_diagnostics_version" {
  lifecycle {
    precondition {
      condition     = !var.enable_ml_diagnostics || module.mldiagnostics_version_check.is_greater_than_or_equal
      error_message = "GKE-managed ML Diagnostics requires a GKE version of ${local.mldiagnostics_minimum_version} or higher. Please update 'version_prefix' or 'min_master_version'."
    }
  }
}
