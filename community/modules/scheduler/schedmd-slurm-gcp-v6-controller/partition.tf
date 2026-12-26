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

locals {
  nodeset_map_ell = { for x in var.nodeset : x.nodeset_name => x... }
  nodeset_map     = { for k, vs in local.nodeset_map_ell : k => vs[0] }

  nodeset_dyn_map_ell = { for x in var.nodeset_dyn : x.nodeset_name => x... }
  nodeset_dyn_map     = { for k, vs in local.nodeset_dyn_map_ell : k => vs[0] }


  no_reservation_affinity = {
    type                 = "NO_RESERVATION"
    specific_reservation = null
  }
}

# NODESET
module "slurm_nodeset_template" {
  source   = "../../internal/slurm-gcp/instance_template"
  for_each = local.nodeset_map

  project_id                     = var.project_id
  service_account_email_provided = true
  slurm_cluster_name             = local.slurm_cluster_name
  slurm_instance_role            = "compute"
  slurm_bucket_path              = module.slurm_files.slurm_bucket_path

  additional_disks                    = each.value.additional_disks
  bandwidth_tier                      = each.value.bandwidth_tier
  can_ip_forward                      = each.value.can_ip_forward
  disk_encryption_key                 = each.value.disk_encryption_key
  disk_encryption_key_service_account = each.value.disk_encryption_key_service_account
  advanced_machine_features           = each.value.advanced_machine_features
  disk_auto_delete                    = each.value.disk_auto_delete
  disk_labels                         = each.value.disk_labels
  disk_resource_manager_tags          = each.value.disk_resource_manager_tags
  disk_size_gb                        = each.value.disk_size_gb
  disk_type                           = each.value.disk_type
  disk_storage_pool                   = each.value.disk_storage_pool
  disk_provisioned_iops               = each.value.disk_provisioned_iops
  disk_provisioned_throughput         = each.value.disk_provisioned_throughput
  enable_confidential_vm              = each.value.enable_confidential_vm
  confidential_instance_type          = each.value.confidential_instance_type
  enable_oslogin                      = each.value.enable_oslogin
  enable_shielded_vm                  = each.value.enable_shielded_vm
  gpu                                 = each.value.gpu
  labels                              = merge(each.value.labels, { slurm_nodeset = each.value.nodeset_name })
  machine_type                        = each.value.machine_type
  metadata                            = merge(each.value.metadata, local.universe_domain)
  min_cpu_platform                    = each.value.min_cpu_platform
  name_prefix                         = each.value.nodeset_name
  on_host_maintenance                 = each.value.on_host_maintenance
  preemptible                         = each.value.preemptible
  region                              = each.value.region
  resource_manager_tags               = each.value.resource_manager_tags
  spot                                = each.value.spot
  termination_action                  = each.value.termination_action
  service_account = {
    email  = coalesce(try(each.value.service_account.email, null), local.default_compute_sa_email)
    scopes = try(each.value.service_account.scopes, null) != null ? toset(each.value.service_account.scopes) : toset(["https://www.googleapis.com/auth/cloud-platform"])
  }
  shielded_instance_config = each.value.shielded_instance_config
  source_image_family      = each.value.source_image_family
  source_image_project     = each.value.source_image_project
  source_image             = each.value.source_image
  subnetwork               = each.value.subnetwork_self_link
  additional_networks      = each.value.additional_networks
  access_config            = each.value.access_config
  tags                     = concat([local.slurm_cluster_name], each.value.tags)

  max_run_duration     = (each.value.dws_flex.enabled && !each.value.dws_flex.use_bulk_insert) ? each.value.dws_flex.max_run_duration : null
  provisioning_model   = (each.value.dws_flex.enabled && !each.value.dws_flex.use_bulk_insert) ? "FLEX_START" : null
  maintenance_interval = (local.nodeset_resolved_engine[each.value.nodeset_name] == "MIG" && !each.value.dws_flex.enabled && each.value.maintenance_interval != null && trimspace(each.value.maintenance_interval) != "") ? trimspace(each.value.maintenance_interval) : null
  reservation_affinity = (
    each.value.dws_flex.enabled && !each.value.dws_flex.use_bulk_insert ? local.no_reservation_affinity : (
      local.nodeset_resolved_engine[each.value.nodeset_name] == "MIG" && each.value.reservation_name != "" && each.value.reservation_name != null ? {
        type = "SPECIFIC_RESERVATION"
        specific_reservation = {
          key    = "compute.${coalesce(var.universe_domain, "googleapis.com")}/reservation-name"
          values = [each.value.reservation_name]
        }
      } : null
    )
  )
}

module "nodeset_cleanup" {
  source   = "./modules/cleanup_compute"
  for_each = local.nodeset_map

  nodeset                = each.value
  project_id             = var.project_id
  slurm_cluster_name     = local.slurm_cluster_name
  enable_cleanup_compute = var.enable_cleanup_compute
  universe_domain        = var.universe_domain
  endpoint_versions      = var.endpoint_versions
  gcloud_path_override   = var.gcloud_path_override
  nodeset_template       = module.slurm_nodeset_template[each.value.nodeset_name].self_link
}

locals {
  # GPU count resolution: uses ns.gpu_count, falls back to ns.gpu.count, then 4
  nodeset_gpu_count = {
    for name, ns in local.nodeset_map : name => coalesce(try(ns.gpu_count, null), try(ns.gpu.count, null), 4)
  }

  # Slicing size for MIG NodeSets: for accelerator topologies (e.g. A4X with 1x72),
  # slice size is (dim1 * dim2) / gpus_per_vm. Kept null when no 2D GPU topology is configured.
  nodeset_slice_size = {
    for name, ns in local.nodeset_map : name => (
      ns.accelerator_topology != null && trimspace(ns.accelerator_topology) != "" &&
      !try(startswith(ns.machine_type, "ct") || startswith(ns.machine_type, "tpu"), false) &&
      can(regex("^[1-9][0-9]*[xX][1-9][0-9]*$", trimspace(ns.accelerator_topology))) ? (
        max(1, floor(
          (tonumber(split("x", lower(trimspace(ns.accelerator_topology)))[0]) * tonumber(split("x", lower(trimspace(ns.accelerator_topology)))[1])) /
          max(1, local.nodeset_gpu_count[name])
        ))
      ) : null
    )
  }

  # Defense-in-depth AUTO resolution (matches schedmd-slurm-gcp-v6-nodeset/main.tf) for callers
  # passing raw provisioning_engine = "AUTO" directly to the controller module.
  nodeset_auto_mig_eligible = {
    for name, ns in local.nodeset_map : name => (
      !ns.dws_flex.enabled &&
      !try(startswith(ns.machine_type, "ct") || startswith(ns.machine_type, "tpu"), false) &&
      ns.node_count_static > 0 &&
      ns.node_count_dynamic_max == 0 &&
      (ns.reservation_name == null || ns.reservation_name == "") &&
      (ns.future_reservation == null || ns.future_reservation == "") &&
      !try(
        jsondecode(ns.instance_properties_json) != null && try(length(jsondecode(ns.instance_properties_json)) > 0, true),
        ns.instance_properties_json != null &&
        trimspace(ns.instance_properties_json) != "" &&
        trimspace(ns.instance_properties_json) != "null" &&
        trimspace(ns.instance_properties_json) != "{}"
      ) &&
      (
        (!ns.enable_placement && (ns.accelerator_topology == null || trimspace(ns.accelerator_topology) == "")) || (
          ns.accelerator_topology != null &&
          trimspace(ns.accelerator_topology) != "" &&
          try(can(regex("^a4x-", ns.machine_type)), false) &&
          local.nodeset_slice_size[name] != null &&
          (ns.zone_target_shape == null || ns.zone_target_shape == "" || ns.zone_target_shape == "ANY_SINGLE_ZONE") &&
          try(
            tonumber(split("x", lower(trimspace(ns.accelerator_topology)))[1]) % max(1, local.nodeset_gpu_count[name]) == 0 &&
            ns.node_count_static % local.nodeset_slice_size[name] == 0,
            false
          )
        )
      )
    )
  }

  # NodeSet-level engine resolution:
  # - DWS Flex (unless use_bulk_insert = true) resolves to MIG.
  # - Explicit MIG and BULK_INSERT are honored directly.
  # - AUTO routes eligible pure-static NodeSets to MIG and falls back to BULK_INSERT otherwise.
  nodeset_resolved_engine = {
    for name, ns in local.nodeset_map : name => (
      ns.dws_flex.enabled && !ns.dws_flex.use_bulk_insert ? "MIG" : (
        try(ns.provisioning_engine, "AUTO") == "MIG" ? "MIG" : (
          try(ns.provisioning_engine, "AUTO") == "BULK_INSERT" ? "BULK_INSERT" : (
            local.nodeset_auto_mig_eligible[name] ? "MIG" : "BULK_INSERT"
          )
        )
      )
    )
  }

  nodeset_explicit_zones = {
    for name, ns in local.nodeset_map : name => [for z in(ns.zone_policy_allow != null ? ns.zone_policy_allow : []) : z if z != null && z != ""]
  }

  # A null zone_policy_allow means every available zone of the nodeset's region.
  nodeset_zone_allow = {
    for name, ns in local.nodeset_map : name => (
      ns.zone_policy_allow != null ? toset(local.nodeset_explicit_zones[name]) :
      toset(data.google_compute_zones.available[coalesce(ns.region, var.region)].names)
    )
  }

  # Multiple instance groups when node count exceeds slice size (1000 for standard MIGs, or hosts_per_slice for GPU topologies)
  nodeset_migs = merge([
    for name, ns in local.nodeset_map : {
      for idx in range(ceil(max(ns.node_count_static + ns.node_count_dynamic_max, 1) / (coalesce(local.nodeset_slice_size[name], 1000) * 1.0))) : (
        "${name}-mig-${idx}"
        ) => {
        nodeset_name       = name
        index              = idx
        mig_name           = "${local.slurm_cluster_name}-${name}-mig-${idx}"
        base_instance_name = "${local.slurm_cluster_name}-${name}"
        region             = coalesce(ns.region, var.region)
        target_size        = 0
        zone_policy_allow  = local.nodeset_zone_allow[name]
        template_link      = module.slurm_nodeset_template[name].self_link
        nodeset            = ns
      }
    }
    if local.nodeset_resolved_engine[name] == "MIG" && !ns.dws_flex.enabled
  ]...)

  # Filter out null or empty strings from zone policy allow sets
  nodeset_mig_zones = {
    for k, mig in local.nodeset_migs : k => [
      for z in(mig.zone_policy_allow != null ? mig.zone_policy_allow : []) : z if z != null && z != ""
    ]
  }

  # Shards that get a workload policy, keyed by shard, value = normalized topology.
  # Normalized again here because var.nodeset can be supplied by a hand-written object.
  nodeset_mig_topo = {
    for k, mig in local.nodeset_migs : k => lower(trimspace(mig.nodeset.accelerator_topology))
    if mig.nodeset.accelerator_topology != null && trimspace(mig.nodeset.accelerator_topology) != ""
  }

  nodeset_mig_target_shape = {
    for k, mig in local.nodeset_migs : k => coalesce(mig.nodeset.zone_target_shape, "ANY_SINGLE_ZONE")
  }
}

data "google_compute_zones" "available" {
  for_each = toset([for ns in local.nodeset_map : coalesce(ns.region, var.region)])
  project  = var.project_id
  region   = each.value

  lifecycle {
    postcondition {
      condition = alltrue([
        for name, ns in local.nodeset_map :
        length(setsubtract(local.nodeset_explicit_zones[name], self.names)) == 0
        if coalesce(ns.region, var.region) == each.value
      ])
      error_message = "Invalid nodeset zones for region ${each.value}: ${jsonencode({
        for name, ns in local.nodeset_map : name => setsubtract(local.nodeset_explicit_zones[name], self.names)
        if coalesce(ns.region, var.region) == each.value && length(setsubtract(local.nodeset_explicit_zones[name], self.names)) > 0
      })}. Available zones: ${jsonencode(self.names)}"
    }
  }
}

resource "google_compute_resource_policy" "nodeset_workload_policy" {
  for_each = local.nodeset_mig_topo

  # Topology is in the name so a topology change yields a new policy; create_before_destroy
  # then avoids a 409 on the replacement. This does NOT spare the MIG: the provider's
  # ForceNewIfChange on resource_policies.0.workload_policy reads the unknown new self_link as
  # a removal, so the RIGM is replaced too. Changing accelerator_topology destroys running VMs.
  # Name is capped at 63 chars (RFC 1035); the md5 digest keeps truncated names unique.
  name = (
    length("${local.nodeset_migs[each.key].mig_name}-${each.value}-wp") <= 63 ?
    "${local.nodeset_migs[each.key].mig_name}-${each.value}-wp" :
    format("%s-%s-mig-%d-%s-wp",
      replace(substr(
        "${local.slurm_cluster_name}-${local.nodeset_migs[each.key].nodeset_name}",
        0,
        min(
          length("${local.slurm_cluster_name}-${local.nodeset_migs[each.key].nodeset_name}"),
          max(1, 63 - 9 - length("-mig-${local.nodeset_migs[each.key].index}-${each.value}-wp"))
        )
      ), "/-+$/", ""),
      substr(md5(each.key), 0, 8),
      local.nodeset_migs[each.key].index,
      each.value
    )
  )
  region  = local.nodeset_migs[each.key].region
  project = var.project_id

  workload_policy {
    type                 = "HIGH_THROUGHPUT"
    accelerator_topology = each.value
  }

  lifecycle {
    create_before_destroy = true
  }
}

resource "google_compute_region_instance_group_manager" "nodeset_mig" {
  for_each           = local.nodeset_migs
  name               = each.value.mig_name
  base_instance_name = each.value.base_instance_name
  region             = each.value.region
  project            = var.project_id
  target_size        = each.value.target_size

  version {
    instance_template = each.value.template_link
  }

  dynamic "resource_policies" {
    # Index the map that created the policies rather than re-deriving the condition.
    for_each = (
      contains(keys(local.nodeset_mig_topo), each.key)
      ? [google_compute_resource_policy.nodeset_workload_policy[each.key].self_link]
      : []
    )
    content {
      workload_policy = resource_policies.value
    }
  }

  distribution_policy_zones = length(local.nodeset_mig_zones[each.key]) > 0 ? local.nodeset_mig_zones[each.key] : (
    var.zone != null && contains(data.google_compute_zones.available[each.value.region].names, var.zone) ? [var.zone] : null
  )
  # Scoped per MIG: slices of one nodeset can land in different zones unless zone_policy_allow
  # pins one. NVLink is intact within a slice; cross-slice jobs may pay cross-zone latency.
  distribution_policy_target_shape = local.nodeset_mig_target_shape[each.key]

  # Proactive Lockout Guardrail: Compute NodeSet MIGs must never use PROACTIVE
  # update policies to prevent uncoordinated restarts of active batch jobs.
  # GCE Regional MIG Constraint: When maxSurge is 0, GCE API requires maxUnavailable
  # to be greater than or equal to the number of target zones in the distribution policy.
  update_policy {
    type                         = "OPPORTUNISTIC"
    minimal_action               = "REPLACE"
    replacement_method           = "RECREATE"
    instance_redistribution_type = "NONE"
    max_surge_fixed              = 0
    max_unavailable_fixed = length(local.nodeset_mig_zones[each.key]) > 0 ? length(local.nodeset_mig_zones[each.key]) : (
      var.zone != null && contains(data.google_compute_zones.available[each.value.region].names, var.zone) ? 1 : length(data.google_compute_zones.available[each.value.region].names)
    )
  }

  dynamic "instance_flexibility_policy" {
    for_each = length(try(each.value.nodeset.instance_flexibility_policy.instance_selections, [])) > 0 ? [each.value.nodeset.instance_flexibility_policy] : []
    content {
      dynamic "instance_selections" {
        for_each = instance_flexibility_policy.value.instance_selections
        content {
          name = (
            instance_selections.value.name != null && trimspace(instance_selections.value.name) != ""
          ) ? trimspace(instance_selections.value.name) : "selection-${instance_selections.key + 1}"
          rank          = instance_selections.value.rank
          machine_types = instance_selections.value.machine_types
        }
      }
    }
  }

  instance_lifecycle_policy {
    default_action_on_failure = "REPAIR"
    force_update_on_repair = (
      length(try(each.value.nodeset.instance_flexibility_policy.instance_selections, [])) > 0 ||
      local.nodeset_mig_target_shape[each.key] != "ANY_SINGLE_ZONE"
    ) ? "YES" : null

    dynamic "on_repair" {
      for_each = local.nodeset_mig_target_shape[each.key] != "ANY_SINGLE_ZONE" ? [1] : []
      content {
        allow_changing_zone = "YES"
      }
    }
  }

  lifecycle {
    ignore_changes = [
      target_size,
    ]

    postcondition {
      condition     = try(self.update_policy[0].type, null) == "OPPORTUNISTIC"
      error_message = "Proactive Lockout Guardrail: Compute NodeSet MIGs must use OPPORTUNISTIC update policies to prevent uncoordinated restarts of active batch jobs."
    }
  }
}

locals {
  nodesets = [for name, ns in local.nodeset_map : {
    nodeset_name      = ns.nodeset_name
    node_conf         = ns.node_conf
    dws_flex          = ns.dws_flex
    instance_template = module.slurm_nodeset_template[ns.nodeset_name].self_link
    # mig_name defines the primary (index 0) MIG shard for this NodeSet.
    # Python scripts dynamically derive subsequent shard names (-mig-1, etc.) for >1,000 nodes.
    mig_name                         = (local.nodeset_resolved_engine[ns.nodeset_name] == "MIG" && !ns.dws_flex.enabled) ? "${local.slurm_cluster_name}-${ns.nodeset_name}-mig-0" : null
    provisioning_engine              = local.nodeset_resolved_engine[ns.nodeset_name]
    node_count_dynamic_max           = ns.node_count_dynamic_max
    node_count_static                = ns.node_count_static
    subnetwork                       = ns.subnetwork_self_link
    reservation_name                 = ns.reservation_name
    future_reservation               = ns.future_reservation
    maintenance_interval             = ns.maintenance_interval
    instance_properties_json         = ns.instance_properties_json
    enable_placement                 = ns.enable_placement
    placement_max_distance           = ns.placement_max_distance
    network_storage                  = ns.network_storage
    zone_target_shape                = coalesce(ns.zone_target_shape, "ANY_SINGLE_ZONE")
    zone_policy_allow                = local.nodeset_zone_allow[name]
    zone_policy_deny                 = setsubtract(data.google_compute_zones.available[coalesce(ns.region, var.region)].names, local.nodeset_zone_allow[name])
    enable_maintenance_reservation   = ns.enable_maintenance_reservation
    enable_opportunistic_maintenance = ns.enable_opportunistic_maintenance
    accelerator_topology             = ns.accelerator_topology
    instance_flexibility_policy      = try(ns.instance_flexibility_policy, null)
    # Static MIG nodesets only: resume.py prefers slice_size over the live machine type, so
    # emitting it elsewhere would move the source of truth. The !dws_flex term must match the
    # gates on nodeset_migs and mig_name above -- Flex resolves to "MIG" but gets no slice MIG.
    slice_size = (local.nodeset_resolved_engine[ns.nodeset_name] == "MIG" && !ns.dws_flex.enabled) ? local.nodeset_slice_size[ns.nodeset_name] : null
    gpu_count  = (local.nodeset_resolved_engine[ns.nodeset_name] == "MIG" && !ns.dws_flex.enabled) ? local.nodeset_gpu_count[ns.nodeset_name] : null
  }]
}


resource "google_storage_bucket_object" "partition_config" {
  for_each = { for p in var.partitions : p.partition_name => p }

  bucket         = module.slurm_files.bucket_name
  name           = "${module.slurm_files.bucket_dir}/partition_configs/${each.key}.yaml"
  content        = yamlencode(each.value)
  source_md5hash = md5(yamlencode(each.value))
}

moved {
  from = module.slurm_files.google_storage_bucket_object.parition_config
  to   = google_storage_bucket_object.parition_config
}

moved {
  from = google_storage_bucket_object.parition_config
  to   = google_storage_bucket_object.partition_config
}
