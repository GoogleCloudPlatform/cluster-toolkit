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
  # This list defines the Kueue Helm chart versions that are officially tested and supported by this toolkit, based on the official changelog.
  # The list should be updated as new versions are tested and approved.
  # Refer https://github.com/kubernetes-sigs/kueue/tree/main/CHANGELOG

  # Note: The apiVersion associated with the kueue resources should be kueue.x-k8s.io/v1beta2 when using v0.15.0 or higher.
  # Refer: https://github.com/kubernetes-sigs/kueue/blob/main/CHANGELOG/CHANGELOG-0.15.md#v0150
  kueue_supported_versions = ["0.19.6", "0.18.2", "0.17.1", "0.16.0", "0.15.3", "0.15.2", "0.15.1", "0.15.0"]

  # Officially supported latest helm chart versions of Jobset.
  # For details refer the official change log https://github.com/kubernetes-sigs/jobset/releases
  jobset_supported_versions    = ["0.12.0", "0.10.1", "0.10.0", "0.9.1", "0.9.0"]
  gib_supported_versions_x86   = ["v1.1.4", "v1.1.3", "v1.1.2", "v1.1.0", "v1.0.6", "v1.0.5", "v1.0.3", "v1.0.2"]
  gib_supported_versions_arm64 = ["v1.1.4", "v1.1.3", "v1.1.2", "v1.1.0", "v1.0.7"]
  gib_supported_versions = var.target_architecture == "arm64" ? (
    local.gib_supported_versions_arm64
    ) : (
    local.gib_supported_versions_x86
  )
}

variable "target_architecture" {
  description = "The target architecture for the GKE nodes and gIB plugin (e.g., 'x86_64' or 'arm64')."
  type        = string
  default     = "x86_64"
  validation {
    condition     = contains(["x86_64", "arm64"], var.target_architecture)
    error_message = "The target_architecture must be either 'x86_64' or 'arm64'."
  }
}

resource "terraform_data" "jobset_validations" {
  lifecycle {
    precondition {
      condition     = !var.jobset.install || contains(local.jobset_supported_versions, var.jobset.version)
      error_message = "Supported version of Jobset are ${join(", ", local.jobset_supported_versions)}"
    }
  }
}

resource "terraform_data" "gib_validations" {
  lifecycle {
    precondition {
      condition     = !var.gib.install || contains(local.gib_supported_versions, var.gib.template_vars.version)
      error_message = "Supported version of the NCCL gIB plugin for architecture ${var.target_architecture} are ${join(", ", local.gib_supported_versions)}"
    }
  }
}

resource "terraform_data" "initial_gib_version" {
  input = var.gib.install ? var.gib.template_vars.version : null

  lifecycle {
    ignore_changes = [input]
  }
}

check "gib_version_changes" {
  assert {
    # Skip version checking if gIB was not initially or is not currently installed
    condition     = terraform_data.initial_gib_version.output == null || !var.gib.install || terraform_data.initial_gib_version.output == var.gib.template_vars.version
    error_message = "When changing the gIB NCCL plugin version, confirm full rollout and environment consistency. Replace any NCCL env hard coding/caches with set_nccl_env.sh sourcing."
  }
}

variable "project_id" {
  description = "The project ID that hosts the gke cluster."
  type        = string
}

variable "cluster_id" {
  description = "An identifier for the gke cluster resource with format projects/<project_id>/locations/<region>/clusters/<name>."
  type        = string
  nullable    = false
}

variable "apply_manifests" {
  description = "A list of manifests to apply to the GKE cluster using helm_install. For more details on the underlying deployment mechanism, see the [helm_install module](helm_install/README.md). The `enable` input acts as a FF to apply a manifest or not. By default it is always set to `true`. "
  type = list(object({
    name             = optional(string, null)
    enable           = optional(bool, true)
    content          = optional(string, null)
    source           = optional(string, null)
    template_vars    = optional(map(any), null)
    wait_for_rollout = optional(bool, true)
    namespace        = optional(string, null)
  }))
  default = []

  validation {
    condition     = alltrue([for m in var.apply_manifests : m.name == null || length(m.name) <= 44])
    error_message = "The 'name' attribute in apply_manifests must not exceed 44 characters to ensure the final Helm release name fits within the 53-character limit."
  }
}

variable "checkpoint_configuration" {
  description = "Install and configure GKE Multi-Tier Checkpointing (MTC) CheckpointConfiguration Custom Resource."
  type = object({
    name                      = optional(string, "default")
    cloud_storage_bucket_name = string
    in_memory_volume_size     = optional(string, null)
    node_selector             = optional(map(string), null)
    tolerations = optional(list(object({
      key      = optional(string, null)
      operator = optional(string, null)
      value    = optional(string, null)
      effect   = optional(string, null)
    })), null)
    gcs_fuse_mount_options = optional(list(string), null)
  })
  default = null

  validation {
    condition     = var.checkpoint_configuration == null || (var.checkpoint_configuration.cloud_storage_bucket_name != null && trimspace(var.checkpoint_configuration.cloud_storage_bucket_name) != "")
    error_message = "checkpoint_configuration.cloud_storage_bucket_name must be a non-empty string."
  }

  validation {
    condition     = var.checkpoint_configuration == null || var.checkpoint_configuration.cloud_storage_bucket_name == null || !startswith(var.checkpoint_configuration.cloud_storage_bucket_name, "gs://")
    error_message = "checkpoint_configuration.cloud_storage_bucket_name must be a bucket name without the gs:// prefix."
  }

  validation {
    condition = var.checkpoint_configuration == null || var.checkpoint_configuration.name == null || (
      length(var.checkpoint_configuration.name) <= 253 &&
      can(regex("^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$", var.checkpoint_configuration.name))
    )
    error_message = "checkpoint_configuration.name must be a non-empty RFC 1123 subdomain (lowercase alphanumeric characters, '-' or '.', max 253 characters)."
  }
}

variable "enable_multi_tier_checkpointing" {
  description = "Enable High Scale Checkpointing (Multi-Tier Checkpointing). This is automatically wired from gke-cluster module if used."
  type        = bool
  default     = true
  nullable    = false
}


variable "kueue" {
  description = "Install and configure [Kueue](https://kueue.sigs.k8s.io/docs/overview/) workload scheduler. Custom Helm chart values (such as managerConfig.controllerManagerConfigYaml and controllerManager.featureGates) can be provided with helm_values_path (and helm_values_template_vars for template files). A post-install configuration yaml/template file (for example ClusterQueue, LocalQueue, and ResourceFlavor manifests) can be provided with config_path (and config_template_vars)."
  type = object({
    # ATTENTION: If you update the KUEUE's default version below, please also review the
    # DefaultKueueVersion constant in pkg/orchestrator/k8s/kueue.go (note the 'v' prefix there)
    # and keep kueue/kueue-manager-config.yaml in sync with the chart's default managerConfig.controllerManagerConfigYaml.
    version                         = optional(string, "0.19.6")
    install                         = optional(bool, false)
    config_path                     = optional(string, null)
    config_template_vars            = optional(map(any), null)
    helm_values_path                = optional(string, null)
    helm_values_template_vars       = optional(any, null)
    enable_pathways_for_tpus        = optional(bool, false)
    enable_dynamic_slicing_for_tpus = optional(bool, false)
    accelerator_topology_mode       = optional(string, null)
    machine_type                    = optional(string, null)
    controller_cpu                  = optional(string, null)
    controller_memory               = optional(string, null)
    controller_replicas             = optional(number, null)
    slice_controller_cpu_request    = optional(string, "8000m")
    slice_controller_memory_request = optional(string, "16Gi")
    slice_controller_cpu_limit      = optional(string, "12000m")
    slice_controller_memory_limit   = optional(string, "32Gi")
    # Optional Kueue waitForPodsReady settings. On Kueue >= 0.19.0 with Pathways
    # enabled, defaults to timeout = "30m" and recovery_timeout = "0s".
    wait_for_pods_ready = optional(object({
      timeout          = optional(string)
      recovery_timeout = optional(string)
      block_admission  = optional(bool)
    }), null)
  })
  default = {}

  validation {
    condition     = var.kueue.helm_values_template_vars == null || can(keys(var.kueue.helm_values_template_vars))
    error_message = "kueue.helm_values_template_vars must be a mapping (key-value object) when set."
  }

  validation {
    condition = alltrue([
      for d in [try(var.kueue.wait_for_pods_ready.timeout, null), try(var.kueue.wait_for_pods_ready.recovery_timeout, null)] :
      d == null || can(regex("^([0-9]+(\\.[0-9]+)?(ns|us|ms|s|m|h))+$", d))
    ])
    error_message = "kueue.wait_for_pods_ready.timeout and recovery_timeout must be Go duration strings (e.g. '30m', '1.5h', or '0s' for recovery_timeout)."
  }

  validation {
    condition     = try(var.kueue.wait_for_pods_ready.timeout, null) == null || can(regex("[1-9]", var.kueue.wait_for_pods_ready.timeout))
    error_message = "kueue.wait_for_pods_ready.timeout must be greater than 0s ('0s' is only valid for recovery_timeout)."
  }

  validation {
    condition = var.kueue.wait_for_pods_ready == null || anytrue([
      var.kueue.wait_for_pods_ready.timeout != null,
      var.kueue.wait_for_pods_ready.recovery_timeout != null,
      var.kueue.wait_for_pods_ready.block_admission != null,
    ])
    error_message = "kueue.wait_for_pods_ready must set at least one of timeout, recovery_timeout or block_admission."
  }
}

variable "enable_pathways_for_tpus" {
  description = "Enable Pathways for TPUs. This is automatically wired from gke-cluster module if used."
  type        = bool
  default     = false
}

variable "gke_cluster_exists" {
  description = "A static flag that signals to downstream modules that a cluster has been created."
  type        = bool
  default     = false
}

variable "jobset" {
  description = "Install [Jobset](https://github.com/kubernetes-sigs/jobset) which manages a group of K8s [jobs](https://kubernetes.io/docs/concepts/workloads/controllers/job/) as a unit."
  type = object({
    install           = optional(bool, false)
    version           = optional(string, "0.12.0")
    controller_cpu    = optional(string, null)
    controller_memory = optional(string, null)
  })
  default = {}
}

variable "cert_manager" {
  description = "Install [cert-manager](https://cert-manager.io/docs/) which manages TLS certificates for Kubernetes."
  type = object({
    install = optional(bool, false)
    version = optional(string, "v1.17.2")
  })
  default = {}
}

variable "k8s_aibom" {
  description = "Install [k8s-aibom](https://github.com/GoogleCloudPlatform/k8s-aibom), which records an AI bill of materials (CycloneDX) for inference and training workloads in namespaces labeled `aibom.k8saibom.dev/enabled=true`. Unprivileged; reads the Kubernetes API only."
  type = object({
    install           = optional(bool, false)
    version           = optional(string, "1.6.2")
    controller_cpu    = optional(string, null)
    controller_memory = optional(string, null)
  })
  default = {}
}

variable "agent_sandbox" {
  description = "Install [Kubernetes Agent Sandbox](https://github.com/kubernetes-sigs/agent-sandbox) from upstream release manifests. `manifest_url` overrides `version` and `extensions`. The controller tolerates the GKE system node pool taint unless `node_selector` or `tolerations` is set. Don't create `Sandbox*` resources in `apply_manifests` here, because the resource types might not exist yet. Create them in a later deployment group, or in a second `kubectl-apply` module that sets `gke_cluster_exists` to the `k8s_prerequisites_ready` output of this one."
  type = object({
    install             = optional(bool, false)
    version             = optional(string, "v1.0.15")
    extensions          = optional(bool, true)
    controller_replicas = optional(number, null)
    controller_cpu      = optional(string, null)
    controller_memory   = optional(string, null)
    node_selector       = optional(map(string), {})
    tolerations = optional(list(object({
      key      = optional(string, null)
      operator = optional(string, null)
      value    = optional(string, null)
      effect   = optional(string, null)
    })), [])
    extra_args   = optional(list(string), [])
    manifest_url = optional(string, null)
    dependencies = optional(list(string), [])
  })
  default = {}

  validation {
    condition     = try(var.agent_sandbox.version, null) == null || can(regex("^v([1-9][0-9]*)\\.[0-9]+\\.[0-9]+([-.][0-9A-Za-z.]+)?$", var.agent_sandbox.version))
    error_message = "agent_sandbox.version must be a release tag of v1.0.0 or later, starting with 'v' (e.g., 'v1.0.15')."
  }

  validation {
    condition = try(var.agent_sandbox.controller_replicas, null) == null || (
      var.agent_sandbox.controller_replicas >= 1 &&
      floor(var.agent_sandbox.controller_replicas) == var.agent_sandbox.controller_replicas
    )
    error_message = "agent_sandbox.controller_replicas must be a positive integer (>= 1) or null."
  }

  validation {
    condition     = try(var.agent_sandbox.manifest_url, null) == null || trimspace(var.agent_sandbox.manifest_url) == "" || startswith(trimspace(var.agent_sandbox.manifest_url), "https://")
    error_message = "agent_sandbox.manifest_url must be null, empty, or start with 'https://'."
  }

  validation {
    condition = alltrue([
      for t in(try(var.agent_sandbox.tolerations, null) != null ? var.agent_sandbox.tolerations : []) :
      t != null && (t.operator == null || contains(["Equal", "Exists"], t.operator))
    ])
    error_message = "Each agent_sandbox.tolerations entry must be non-null and have operator 'Equal', 'Exists', or null."
  }

  validation {
    condition = alltrue([
      for t in(try(var.agent_sandbox.tolerations, null) != null ? var.agent_sandbox.tolerations : []) :
      t == null || t.effect == null || t.effect == "" || contains(["NoSchedule", "PreferNoSchedule", "NoExecute"], t.effect)
    ])
    error_message = "Each agent_sandbox.tolerations entry must have a Kubernetes effect ('NoSchedule', 'PreferNoSchedule', 'NoExecute'), empty string, or null (not GKE taint spellings such as 'NO_SCHEDULE')."
  }

  validation {
    condition = alltrue([
      for t in(try(var.agent_sandbox.tolerations, null) != null ? var.agent_sandbox.tolerations : []) :
      t == null || !(t.operator == "Exists" && t.value != null && t.value != "")
    ])
    error_message = "agent_sandbox.tolerations entries with operator 'Exists' must not set a non-empty value."
  }

  validation {
    condition = alltrue([
      for t in(try(var.agent_sandbox.tolerations, null) != null ? var.agent_sandbox.tolerations : []) :
      t == null || !((t.key == null || t.key == "") && t.operator != "Exists")
    ])
    error_message = "agent_sandbox.tolerations entries with an empty or omitted key must set operator to 'Exists'."
  }
}

variable "gpu_operator" {
  description = "Install [GPU Operator](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/getting-started.html) which uses the [Kubernetes operator](https://kubernetes.io/docs/concepts/extend-kubernetes/operator/) to automate the management of all NVIDIA software components needed to provision GPU."
  type = object({
    install = optional(bool, false)
    version = optional(string, "v25.3.0")
  })
  default = {}
}

variable "nvidia_dra_driver" {
  description = "Installs [Nvidia DRA driver](https://github.com/NVIDIA/k8s-dra-driver-gpu) which supports Dynamic Resource Allocation for NVIDIA GPUs in Kubernetes. Any `tolerations` specified are appended to the default GPU and arm64 tolerations on the `kubeletPlugin` DaemonSet."
  type = object({
    install          = optional(bool, false)
    version          = optional(string, "v25.3.0")
    accelerator_type = optional(string, "nvidia-gb200")
    tolerations = optional(list(object({
      key      = optional(string, null)
      operator = optional(string, null)
      value    = optional(string, null)
      effect   = optional(string, null)
    })), [])
  })
  default = {}

  validation {
    condition = alltrue([
      for t in(try(var.nvidia_dra_driver.tolerations, null) != null ? var.nvidia_dra_driver.tolerations : []) :
      t.operator == null || contains(["Equal", "Exists"], t.operator)
    ])
    error_message = "Each nvidia_dra_driver.tolerations entry must have operator 'Equal', 'Exists', or null."
  }

  validation {
    condition = alltrue([
      for t in(try(var.nvidia_dra_driver.tolerations, null) != null ? var.nvidia_dra_driver.tolerations : []) :
      t.effect == null || t.effect == "" || contains(["NoSchedule", "PreferNoSchedule", "NoExecute"], t.effect)
    ])
    error_message = "Each nvidia_dra_driver.tolerations entry must have a Kubernetes effect ('NoSchedule', 'PreferNoSchedule', 'NoExecute'), empty string, or null (not GKE taint spellings such as 'NO_SCHEDULE')."
  }

  validation {
    condition = alltrue([
      for t in(try(var.nvidia_dra_driver.tolerations, null) != null ? var.nvidia_dra_driver.tolerations : []) :
      !(t.operator == "Exists" && t.value != null && t.value != "")
    ])
    error_message = "nvidia_dra_driver.tolerations entries with operator 'Exists' must not set a non-empty value."
  }

  validation {
    condition = alltrue([
      for t in(try(var.nvidia_dra_driver.tolerations, null) != null ? var.nvidia_dra_driver.tolerations : []) :
      !((t.key == null || t.key == "") && t.operator != "Exists")
    ])
    error_message = "nvidia_dra_driver.tolerations entries with an empty or omitted key must set operator to 'Exists'."
  }
}

variable "gib" {
  description = "Install the NCCL gIB plugin"
  type = object({
    install = bool
    path    = string
    template_vars = object({
      image   = optional(string, "us-docker.pkg.dev/gce-ai-infra/gpudirect-gib/nccl-plugin-gib")
      version = string
      node_affinity = optional(any, {
        requiredDuringSchedulingIgnoredDuringExecution = {
          nodeSelectorTerms = [{
            matchExpressions = [{
              key      = "cloud.google.com/gke-gpu",
              operator = "In",
              values   = ["true"]
            }]
          }]
        }
      })
      accelerator_count = number
      max_unavailable   = optional(string, "50%")
    })
  })
  default = {
    install = false
    path    = ""
    template_vars = {
      version           = ""
      accelerator_count = 0
    }
  }
}

variable "system_node_pool_id" {
  description = "The ID of the system node pool. Used to ensure the node pool remains active during Kueue uninstallation."
  type        = string
  default     = null
}

variable "asapd_lite" {
  description = "Install the asapd-lite daemonset for A4X-Max Bare Metal."
  type = object({
    install              = optional(bool, false)
    config_path          = optional(string, null)
    config_template_vars = optional(map(any), {})
  })
  default = {}
}

variable "module_id" {
  description = "The ID of the module as defined in the blueprint. Injected by ghpc."
  type        = string
  default     = "kubectl-apply" # Fallback if run manually
}

variable "cluster_endpoint" {
  description = "The endpoint of the GKE cluster."
  type        = string
  default     = null
}

variable "cluster_ca_certificate" {
  description = "The base64 encoded CA certificate of the GKE cluster. Must be base64 encoded; the module internally decodes this value using base64decode(...) before passing it to the providers."
  type        = string
  default     = null
}

variable "access_token" {
  description = "The access token for Kubernetes/Helm providers."
  type        = string
  sensitive   = true
  default     = null
}

variable "service_account_annotations" {
  description = "Optional map of service accounts and workload identity emails to patch natively via HCL."
  type = map(object({
    namespace                 = string
    gcp_service_account_email = string
  }))
  default = {}
}
