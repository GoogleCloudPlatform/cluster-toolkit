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
  description = "The GCP project ID. If omitted, inferred from cluster_id."
  type        = string
  default     = null
}

variable "cluster_id" {
  description = "The GKE cluster ID (e.g. projects/PROJECT_ID/locations/LOCATION/clusters/CLUSTER_NAME)."
  type        = string
  nullable    = false

  validation {
    condition     = can(regex("^projects/[^/]+/locations/[^/]+/clusters/[^/]+$", var.cluster_id))
    error_message = "The cluster_id must be in the format projects/PROJECT_ID/locations/LOCATION/clusters/CLUSTER_NAME."
  }
}

variable "cluster_endpoint" {
  description = "Cluster control plane endpoint host."
  type        = string
  default     = null
}

variable "access_token" {
  description = "GCP OAuth2 access token for authenticating to Kubernetes API."
  type        = string
  default     = null
  sensitive   = true
}

variable "cluster_ca_certificate" {
  description = "Base64 encoded cluster CA certificate."
  type        = string
  default     = null
}

variable "gke_cluster_exists" {
  description = "A static flag that signals to downstream modules that a cluster has been created."
  type        = bool
  default     = false
  nullable    = false
}

# Structured cloud.google.com/v1 ComputeClass definitions.
# Key CRD semantics & minimum GKE versions:
# - priorities[*].spot is nullable tri-state: true = Spot, false = explicit
#   on-demand (e.g. on reservation priorities), null = omit so GKE applies its
#   default without emitting spot on Flex-Start priorities.
# - when_unsatisfiable: GKE < 1.33 defaults to ScaleUpAnyway; >= 1.33 defaults
#   to DoNotScaleUp. Leave null to inherit cluster default, or set explicitly.
# - active_migration: requires GKE >= 1.30.3-gke.1451000. Set true to migrate
#   workloads back to higher-priority rules when capacity becomes available.
# - priorities[*].machine_type: mutually exclusive with machine_family and
#   with min_cores / min_memory_gb.
# - priorities[*].gpu: driver_version ("default" | "latest") is optional.
# - priorities[*].nodepools: preexisting NodePool names; cannot be combined with
#   any other priority rule fields.
# - priorities[*].tpu: requires GKE >= 1.31.2.
# - priorities[*].max_run_duration_seconds: requires GKE >= 1.32.1.
# - priorities[*].flex_start: requires GKE >= 1.32.2.
# - priorities[*].reservations.specific[*].zones: requires GKE >= 1.34.1.
# - node_pool_config.gvnic_enabled / image_streaming: require GKE >= 1.34.1
#   (and image_streaming also requires containerfilesystem.googleapis.com).
variable "compute_classes" {
  description = "List of Custom Compute Classes to template and apply."
  type = list(object({
    name                    = string
    description             = optional(string, "")
    node_pool_auto_creation = optional(bool)
    autopilot               = optional(bool, false)
    when_unsatisfiable      = optional(string)
    active_migration        = optional(bool)

    priorities = list(object({
      machine_family           = optional(string)
      machine_type             = optional(string)
      spot                     = optional(bool)
      flex_start               = optional(bool, false)
      max_run_duration_seconds = optional(number)
      gpu = optional(object({
        type           = string
        count          = number
        driver_version = optional(string)
      }))
      tpu = optional(object({
        type     = string
        count    = number
        topology = string
      }))
      reservations = optional(object({
        affinity = string
        specific = optional(list(object({
          name    = string
          project = optional(string)
          zones   = optional(list(string), [])
        })), [])
      }))
      nodepools             = optional(list(string), [])
      min_cores             = optional(number)
      min_memory_gb         = optional(number)
      min_cpu_platform      = optional(string)
      placement_policy_name = optional(string)
      zones                 = optional(list(string), [])
    }))

    node_pool_config = optional(object({
      image_type      = optional(string)
      service_account = optional(string)
      node_labels     = optional(map(string), {})
      taints = optional(list(object({
        key    = string
        value  = optional(string)
        effect = string
      })), [])
      gvnic_enabled   = optional(bool)
      image_streaming = optional(bool)
    }))

    autoscaling_policy = optional(object({
      consolidation_delay_minutes = optional(number)
      consolidation_threshold     = optional(number)
    }))
  }))
  default  = []
  nullable = false

  validation {
    condition = alltrue([
      for cc in var.compute_classes :
      cc != null && cc.name != null && trimspace(cc.name) != ""
    ])
    error_message = "Each compute_classes item must define a non-empty string name."
  }

  validation {
    condition = (
      length(distinct([for cc in var.compute_classes : trimspace(cc.name) if cc != null && cc.name != null && trimspace(cc.name) != ""])) ==
      length([for cc in var.compute_classes : cc if cc != null && cc.name != null && trimspace(cc.name) != ""])
    )
    error_message = "Each compute_classes item must have a unique name."
  }

  # Mirrors ComputeClassSpec.WhenUnsatisfiable enum (ScaleUpAnyway | DoNotScaleUp).
  validation {
    condition = alltrue([
      for cc in var.compute_classes :
      cc == null || cc.when_unsatisfiable == null || contains(["ScaleUpAnyway", "DoNotScaleUp"], cc.when_unsatisfiable)
    ])
    error_message = "Each compute_classes item's when_unsatisfiable must be null, \"ScaleUpAnyway\", or \"DoNotScaleUp\"."
  }

  # Require at least one priority rule per inline ComputeClass definition.
  validation {
    condition = alltrue([
      for cc in var.compute_classes :
      cc != null && cc.priorities != null && length(cc.priorities) > 0
    ])
    error_message = "Each compute_classes item must define at least one priority."
  }

  # Mirrors Priority MinProperties>=1 for supported inline hardware/reservation/nodepool selectors.
  validation {
    condition = alltrue(flatten([
      for cc in var.compute_classes : [
        for p in(cc != null && cc.priorities != null ? cc.priorities : []) :
        p != null && (
          p.machine_family != null ||
          p.machine_type != null ||
          p.gpu != null ||
          p.tpu != null ||
          p.reservations != null ||
          (p.nodepools != null && length(p.nodepools) > 0)
        )
      ]
    ]))
    error_message = "Each priority in compute_classes must specify at least one of machine_family, machine_type, gpu, tpu, reservations, or nodepools."
  }

  validation {
    condition = alltrue(flatten([
      for cc in var.compute_classes : [
        for p in(cc != null && cc.priorities != null ? cc.priorities : []) :
        p == null || p.machine_family == null || (trimspace(p.machine_family) != "" && trimspace(p.machine_family) != "ek")
      ]
    ]))
    error_message = "When set, priorities[*].machine_family must be a non-empty string and cannot equal \"ek\"."
  }

  validation {
    condition = alltrue(flatten([
      for cc in var.compute_classes : [
        for p in(cc != null && cc.priorities != null ? cc.priorities : []) :
        p == null || p.machine_type == null || (trimspace(p.machine_type) != "" && !startswith(trimspace(p.machine_type), "ek"))
      ]
    ]))
    error_message = "When set, priorities[*].machine_type must be a non-empty string and cannot start with \"ek\"."
  }

  # Mirrors Priority CEL rules forbidding combining machine_type with machine_family or min_cores/min_memory_gb.
  validation {
    condition = alltrue(flatten([
      for cc in var.compute_classes : [
        for p in(cc != null && cc.priorities != null ? cc.priorities : []) :
        p == null || (
          !(p.machine_family != null && p.machine_type != null) &&
          !(p.machine_type != null && (p.min_cores != null || p.min_memory_gb != null))
        )
      ]
    ]))
    error_message = "priorities[*].machine_type cannot be combined with machine_family, min_cores, or min_memory_gb."
  }

  # Mirrors Priority.Gpu schema (type non-empty, count positive integer, driver_version in default|latest).
  validation {
    condition = alltrue(flatten([
      for cc in var.compute_classes : [
        for p in(cc != null && cc.priorities != null ? cc.priorities : []) :
        p == null || p.gpu == null ? true : (
          p.gpu.type != null &&
          trimspace(p.gpu.type) != "" &&
          p.gpu.count != null &&
          p.gpu.count > 0 &&
          floor(p.gpu.count) == p.gpu.count &&
          (p.gpu.driver_version == null || contains(["default", "latest"], trimspace(p.gpu.driver_version)))
        )
      ]
    ]))
    error_message = "When set, priorities[*].gpu must specify a non-empty type, positive integer count, and optional driver_version of \"default\" or \"latest\"."
  }

  # Mirrors Priority CEL rule forbidding combining nodepools with any other priority fields.
  validation {
    condition = alltrue(flatten([
      for cc in var.compute_classes : [
        for p in(cc != null && cc.priorities != null ? cc.priorities : []) :
        p == null || p.nodepools == null || length(p.nodepools) == 0 ? true : (
          alltrue([for np in p.nodepools : np != null && trimspace(np) != ""]) &&
          length(distinct([for np in p.nodepools : trimspace(np)])) == length(p.nodepools) &&
          p.machine_family == null &&
          p.machine_type == null &&
          p.spot == null &&
          p.flex_start != true &&
          p.max_run_duration_seconds == null &&
          p.gpu == null &&
          p.tpu == null &&
          p.reservations == null &&
          p.min_cores == null &&
          p.min_memory_gb == null &&
          p.min_cpu_platform == null &&
          p.placement_policy_name == null &&
          (p.zones == null || length(p.zones) == 0)
        )
      ]
    ]))
    error_message = "When set, priorities[*].nodepools must contain unique non-empty names and cannot be combined with any other priority fields."
  }

  # Mirrors Priority CEL rule requiring machine_family or machine_type on non-TPU reservations.
  validation {
    condition = alltrue(flatten([
      for cc in var.compute_classes : [
        for p in(cc != null && cc.priorities != null ? cc.priorities : []) :
        p == null || !(p.reservations != null && p.tpu == null && p.machine_family == null && p.machine_type == null)
      ]
    ]))
    error_message = "Non-TPU priorities with reservations must specify either machine_family or machine_type."
  }

  validation {
    condition = alltrue(flatten([
      for cc in var.compute_classes : [
        for p in(cc != null && cc.priorities != null ? cc.priorities : []) :
        p == null || p.placement_policy_name == null || trimspace(p.placement_policy_name) != ""
      ]
    ]))
    error_message = "When set, priorities[*].placement_policy_name must be a non-empty string."
  }

  # Mirrors Priority.Tpu schema (GKE >= 1.31.2).
  validation {
    condition = alltrue(flatten([
      for cc in var.compute_classes : [
        for p in(cc != null && cc.priorities != null ? cc.priorities : []) :
        p == null || p.tpu == null ? true : (
          p.tpu.type != null &&
          trimspace(p.tpu.type) != "" &&
          p.tpu.count != null &&
          p.tpu.count > 0 &&
          floor(p.tpu.count) == p.tpu.count &&
          p.tpu.topology != null &&
          trimspace(p.tpu.topology) != ""
        )
      ]
    ]))
    error_message = "When set, priorities[*].tpu must specify a non-empty type, positive integer count, and non-empty topology."
  }

  # Mirrors Reservations CRD CEL validations (affinity enum and Specific <-> specific list).
  validation {
    condition = alltrue(flatten([
      for cc in var.compute_classes : [
        for p in(cc != null && cc.priorities != null ? cc.priorities : []) :
        p == null || p.reservations == null ? true : (
          p.reservations.affinity != null &&
          contains(["Specific", "AnyBestEffort", "None", "AnyThenFail"], p.reservations.affinity) &&
          (
            p.reservations.affinity == "Specific"
            ? p.reservations.specific != null && length(p.reservations.specific) > 0 && alltrue([
              for r in p.reservations.specific :
              r != null && r.name != null && trimspace(r.name) != "" &&
              (
                r.zones == null || (
                  alltrue([for z in r.zones : z != null && trimspace(z) != ""]) &&
                  length(distinct([for z in r.zones : trimspace(z)])) == length(r.zones)
                )
              )
            ])
            : p.reservations.specific == null || length(p.reservations.specific) == 0
          )
        )
      ]
    ]))
    error_message = "When set, priorities[*].reservations.affinity must be Specific, AnyBestEffort, None, or AnyThenFail; specific reservations with non-empty names (and unique non-empty zone entries if set) are required if and only if affinity is \"Specific\"."
  }

  # GKE TPU reservations only support Specific affinity (or None); AnyBestEffort
  # and AnyThenFail are rejected by GKE for TPU priorities.
  validation {
    condition = alltrue(flatten([
      for cc in var.compute_classes : [
        for p in(cc != null && cc.priorities != null ? cc.priorities : []) :
        p == null || !(p.tpu != null && p.reservations != null && contains(["AnyBestEffort", "AnyThenFail"], p.reservations.affinity))
      ]
    ]))
    error_message = "TPU priorities do not support reservations.affinity = \"AnyBestEffort\" or \"AnyThenFail\"; use \"Specific\" (or \"None\")."
  }

  # GKE admission webhook rejects combining priority-level location.zones with
  # reservations.affinity = "Specific", as well as duplicate zones within a
  # single location config. Use reservations.specific[*].zones on GKE >= 1.34.1.
  validation {
    condition = alltrue(flatten([
      for cc in var.compute_classes : [
        for p in(cc != null && cc.priorities != null ? cc.priorities : []) :
        p == null || (
          !(p.reservations != null && p.reservations.affinity == "Specific" && p.zones != null && length(p.zones) > 0) &&
          (
            p.zones == null || (
              alltrue([for z in p.zones : z != null && trimspace(z) != ""]) &&
              length(distinct([for z in p.zones : trimspace(z)])) == length(p.zones)
            )
          )
        )
      ]
    ]))
    error_message = "Priority-level zones must contain unique non-empty strings and cannot be combined with reservations.affinity = \"Specific\" (rejected by GKE admission); use reservations.specific[*].zones on GKE >= 1.34.1 instead."
  }

  # Mirrors Priority CEL rule forbidding Flex-Start with Spot, and prevents
  # combining reservation consumption with Spot or Flex-Start provisioning models.
  validation {
    condition = alltrue(flatten([
      for cc in var.compute_classes : [
        for p in(cc != null && cc.priorities != null ? cc.priorities : []) :
        p == null || (
          !(p.flex_start == true && p.spot == true) &&
          !(p.reservations != null && p.reservations.affinity != "None" && (p.spot == true || p.flex_start == true))
        )
      ]
    ]))
    error_message = "Incompatible provisioning models in priorities: flex_start cannot be combined with spot = true, and reservations (with affinity != \"None\") cannot be combined with spot = true or flex_start = true."
  }

  # Mirrors Priority.MaxRunDurationSeconds positive integer constraint (GKE >= 1.32.1)
  # and GKE's Flex-Start duration bounds (600s = 10 minutes to 604800s = 7 days).
  validation {
    condition = alltrue(flatten([
      for cc in var.compute_classes : [
        for p in(cc != null && cc.priorities != null ? cc.priorities : []) :
        p == null || p.max_run_duration_seconds == null ? true : (
          p.max_run_duration_seconds > 0 &&
          floor(p.max_run_duration_seconds) == p.max_run_duration_seconds &&
          (p.flex_start != true || (p.max_run_duration_seconds >= 600 && p.max_run_duration_seconds <= 604800))
        )
      ]
    ]))
    error_message = "When set, priorities[*].max_run_duration_seconds must be a positive integer (and between 600 and 604800 seconds when flex_start is true)."
  }

  # Mirrors ComputeClassSpec CEL rule forbidding disabled NodePoolAutoCreation on Autopilot.
  validation {
    condition = alltrue([
      for cc in var.compute_classes :
      cc == null || !(cc.autopilot == true && cc.node_pool_auto_creation == false)
    ])
    error_message = "node_pool_auto_creation cannot be disabled (false) when autopilot is enabled."
  }

  validation {
    condition = alltrue([
      for cc in var.compute_classes :
      cc == null || cc.node_pool_config == null ? true : (
        (cc.node_pool_config.image_type == null || trimspace(cc.node_pool_config.image_type) != "") &&
        (cc.node_pool_config.service_account == null || trimspace(cc.node_pool_config.service_account) != "") &&
        (cc.node_pool_config.taints == null || alltrue([
          for t in cc.node_pool_config.taints :
          t != null &&
          t.key != null && trimspace(t.key) != "" &&
          t.effect != null && trimspace(t.effect) != ""
        ]))
      )
    ])
    error_message = "When set, node_pool_config.image_type, service_account, and each taint's key and effect must be non-empty strings."
  }

  validation {
    condition = alltrue([
      for cc in var.compute_classes :
      cc == null || cc.node_pool_config == null || cc.node_pool_config.taints == null ? true : alltrue([
        for t in cc.node_pool_config.taints :
        t == null || t.effect == null ? true : contains(["NoSchedule", "PreferNoSchedule", "NoExecute"], trimspace(t.effect))
      ])
    ])
    error_message = "Each taint effect must be one of: NoSchedule, PreferNoSchedule, NoExecute."
  }

  validation {
    condition = alltrue([
      for cc in var.compute_classes :
      cc == null || cc.autoscaling_policy == null ? true : (
        (cc.autoscaling_policy.consolidation_delay_minutes == null || cc.autoscaling_policy.consolidation_delay_minutes >= 0) &&
        (cc.autoscaling_policy.consolidation_threshold == null || cc.autoscaling_policy.consolidation_threshold >= 0)
      )
    ])
    error_message = "When set, autoscaling_policy.consolidation_delay_minutes and consolidation_threshold must be non-negative numbers."
  }
}

variable "custom_manifest_path" {
  description = "Optional path to a custom ComputeClass YAML file or template."
  type        = string
  default     = null
}

variable "custom_template_vars" {
  description = "Optional template variables for custom_manifest_path if it is a templatefile."
  type        = any
  default     = {}
  nullable    = false

  validation {
    condition     = can(keys(var.custom_template_vars))
    error_message = "custom_template_vars must be a mapping (key-value object)."
  }
}

variable "module_id" {
  description = "The ID of the module as defined in the blueprint. Injected by ghpc."
  type        = string
  default     = "custom-compute-class"
  nullable    = false

  validation {
    condition     = trimspace(var.module_id) != ""
    error_message = "module_id must be a non-empty string."
  }
}
