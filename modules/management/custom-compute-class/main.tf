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
  cluster_id_parts = split("/", var.cluster_id)
  project_id       = var.project_id != null && trimspace(var.project_id) != "" ? trimspace(var.project_id) : local.cluster_id_parts[1]

  inline_node_pool_configs = [
    for cc in var.compute_classes : cc.node_pool_config == null ? null : {
      for nk, nv in {
        imageType      = cc.node_pool_config.image_type != null && trimspace(cc.node_pool_config.image_type) != "" ? lower(trimspace(cc.node_pool_config.image_type)) : null
        serviceAccount = cc.node_pool_config.service_account != null && trimspace(cc.node_pool_config.service_account) != "" ? trimspace(cc.node_pool_config.service_account) : null
        gvnic          = cc.node_pool_config.gvnic_enabled != null ? { enabled = cc.node_pool_config.gvnic_enabled } : null
        imageStreaming = cc.node_pool_config.image_streaming != null ? { enabled = cc.node_pool_config.image_streaming } : null
        nodeLabels     = cc.node_pool_config.node_labels != null && length(cc.node_pool_config.node_labels) > 0 ? cc.node_pool_config.node_labels : null
        taints = cc.node_pool_config.taints != null && length(cc.node_pool_config.taints) > 0 ? [
          for t in cc.node_pool_config.taints : {
            for tk, tv in {
              key    = trimspace(t.key)
              value  = t.value != null && trimspace(t.value) != "" ? t.value : null
              effect = trimspace(t.effect)
            } : tk => tv if tv != null
          }
        ] : null
      } : nk => nv if nv != null
    }
  ]

  inline_autoscaling_policies = [
    for cc in var.compute_classes : cc.autoscaling_policy == null ? null : {
      for ak, av in {
        consolidationDelayMinutes = cc.autoscaling_policy.consolidation_delay_minutes
        consolidationThreshold    = cc.autoscaling_policy.consolidation_threshold
      } : ak => av if av != null
    }
  ]

  # Build inline ComputeClass resources directly as HCL maps instead of
  # round-tripping through a YAML template (templatefile -> yamldecode -> yamlencode).
  inline_manifests = [
    for idx, cc in var.compute_classes : {
      apiVersion = "cloud.google.com/v1"
      kind       = "ComputeClass"
      metadata = {
        name = trimspace(cc.name)
      }
      spec = {
        for k, v in {
          nodePoolAutoCreation = cc.node_pool_auto_creation != null ? { enabled = cc.node_pool_auto_creation } : null
          autopilot            = cc.autopilot == true ? { enabled = true } : null
          description          = cc.description != null && trimspace(cc.description) != "" ? trimspace(cc.description) : null
          whenUnsatisfiable    = cc.when_unsatisfiable
          activeMigration      = cc.active_migration != null ? { optimizeRulePriority = cc.active_migration } : null
          priorities = [
            for p in cc.priorities : {
              for pk, pv in {
                machineFamily = p.machine_family != null ? trimspace(p.machine_family) : null
                machineType   = p.machine_type != null ? trimspace(p.machine_type) : null
                gpu = p.gpu != null ? {
                  for gk, gv in {
                    type          = trimspace(p.gpu.type)
                    count         = p.gpu.count
                    driverVersion = p.gpu.driver_version != null && trimspace(p.gpu.driver_version) != "" ? trimspace(p.gpu.driver_version) : null
                  } : gk => gv if gv != null
                } : null
                tpu = p.tpu != null ? {
                  type     = trimspace(p.tpu.type)
                  count    = p.tpu.count
                  topology = trimspace(p.tpu.topology)
                } : null
                reservations = p.reservations != null ? {
                  for rk, rv in {
                    affinity = p.reservations.affinity
                    specific = p.reservations.specific != null && length(p.reservations.specific) > 0 ? [
                      for r in p.reservations.specific : {
                        for sk, sv in {
                          name    = trimspace(r.name)
                          project = r.project != null && trimspace(r.project) != "" ? trimspace(r.project) : null
                          zones   = r.zones != null && length(r.zones) > 0 ? [for z in r.zones : trimspace(z)] : null
                        } : sk => sv if sv != null
                      }
                    ] : null
                  } : rk => rv if rv != null
                } : null
                nodepools = p.nodepools != null && length(p.nodepools) > 0 ? [for np in p.nodepools : trimspace(np)] : null
                # flex_start is boolean (omit when false); spot is nullable tri-state
                # (emit both true and explicit false when set, omit only when null).
                flexStart             = p.flex_start == true ? { enabled = true } : null
                maxRunDurationSeconds = p.max_run_duration_seconds
                spot                  = p.spot
                minCores              = p.min_cores
                minMemoryGb           = p.min_memory_gb
                minCpuPlatform        = p.min_cpu_platform
                placement             = p.placement_policy_name != null && trimspace(p.placement_policy_name) != "" ? { policyName = trimspace(p.placement_policy_name) } : null
                location              = p.zones != null && length(p.zones) > 0 ? { zones = [for z in p.zones : trimspace(z)] } : null
              } : pk => pv if pv != null
            }
          ]
          nodePoolConfig    = local.inline_node_pool_configs[idx] != null && length(local.inline_node_pool_configs[idx]) > 0 ? local.inline_node_pool_configs[idx] : null
          autoscalingPolicy = local.inline_autoscaling_policies[idx] != null && length(local.inline_autoscaling_policies[idx]) > 0 ? local.inline_autoscaling_policies[idx] : null
        } : k => v if v != null
      }
    }
  ]

  # Matches .tftpl files as well as gcluster ghpc_stage()-rewritten filenames
  # (which append a 10-hex content hash suffix, e.g. file.yaml.tftpl_0123456789).
  tftpl_path_regex     = "\\.tftpl(_[[:xdigit:]]{10})?$"
  custom_manifest_path = var.custom_manifest_path != null ? trimspace(var.custom_manifest_path) : ""

  custom_manifest = local.custom_manifest_path != "" ? (
    can(regex(local.tftpl_path_regex, local.custom_manifest_path)) || length(var.custom_template_vars) > 0 ?
    templatefile(local.custom_manifest_path, var.custom_template_vars) :
    file(local.custom_manifest_path)
  ) : ""

  # Split multi-document YAML on explicit `---` / `...` separator lines via an
  # ASCII record separator sentinel (\u001E) so column-0 `----` / `---word` lines
  # inside block scalars are preserved, and strip comment-only docs before yamldecode().
  custom_manifest_docs = trimspace(local.custom_manifest) != "" ? [
    for doc in split("\u001E", replace(replace(local.custom_manifest, "\r\n", "\n"), "/(?m)^(?:---|\\.\\.\\.)[ \t]*(?:#.*)?$/", "\u001E")) :
    trimspace(doc)
    if trimspace(replace(doc, "/(?m)^[ \t]*#.*$/", "")) != ""
  ] : []
  custom_decoded_manifests = [for doc in local.custom_manifest_docs : yamldecode(doc)]
  custom_parsed_manifests = [
    for doc in local.custom_decoded_manifests : doc if doc != null
  ]

  parsed_manifests = concat(local.inline_manifests, local.custom_parsed_manifests)

  manifest_identities = [
    for idx, doc in local.parsed_manifests : {
      doc = doc
      slug = trim(replace(lower(
        coalesce(try(tostring(doc.metadata.name), null), "${var.module_id}-${idx}")
      ), "/[^a-z0-9-]+/", "-"), "-")
      identity = join("|", [
        var.module_id,
        coalesce(try(tostring(doc.apiVersion), null), "_"),
        coalesce(try(tostring(doc.kind), null), "_"),
        coalesce(try(tostring(doc.metadata.namespace), null), "_"),
        coalesce(try(tostring(doc.metadata.name), null), tostring(idx)),
      ])
    }
  ]

  # Derive deterministic resource-identity names instead of letting kubectl-apply
  # auto-name from a content hash, which would force Helm uninstall/recreate on
  # ComputeClass spec edits instead of in-place upgrades.
  manifest_entries = [
    for item in local.manifest_identities : {
      doc      = item.doc
      identity = item.identity
      # Cap slug to 35 chars so "<slug>-<8-char-hash>" stays <= 44 chars,
      # keeping kubectl-apply's "manifest-<name>" within Helm's 53-char limit.
      release_name = "${trim(substr(item.slug != "" ? item.slug : "cc", 0, 35), "-")}-${substr(sha1(item.identity), 0, 8)}"
    }
  ]
}

resource "terraform_data" "validate_manifests" {
  input = var.gke_cluster_exists

  triggers_replace = [
    sha256(jsonencode(local.parsed_manifests)),
  ]

  lifecycle {
    precondition {
      condition     = alltrue([for doc in local.parsed_manifests : try(startswith(jsonencode(doc.apiVersion), "\"") && trimspace(doc.apiVersion) != "", false)])
      error_message = "Every manifest document must be a Kubernetes resource object containing a non-empty string 'apiVersion' field."
    }

    precondition {
      condition     = length(distinct([for entry in local.manifest_entries : entry.identity])) == length(local.manifest_entries)
      error_message = "Duplicate Kubernetes resource identities detected across compute_classes and custom_manifest_path."
    }

    precondition {
      condition     = length(distinct([for entry in local.manifest_entries : entry.release_name])) == length(local.manifest_entries)
      error_message = "Duplicate Helm release names detected across compute_classes and custom_manifest_path."
    }
  }
}

module "kubectl_apply" {
  source = "../kubectl-apply"

  module_id              = var.module_id
  cluster_id             = var.cluster_id
  project_id             = local.project_id
  cluster_endpoint       = var.cluster_endpoint
  access_token           = var.access_token
  cluster_ca_certificate = var.cluster_ca_certificate
  gke_cluster_exists     = terraform_data.validate_manifests.output

  apply_manifests = [
    for entry in local.manifest_entries : {
      name    = entry.release_name
      content = yamlencode(entry.doc)
    }
  ]
}
