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

variable "name_suffix" {
  description = "Custom cluster name postpended to the `deployment_name`. See `prefix_with_deployment_name`."
  type        = string
  default     = ""
}

variable "deployment_name" {
  description = "Name of the HPC deployment. Used in the GKE cluster name by default and can be configured with `prefix_with_deployment_name`."
  type        = string
}

variable "prefix_with_deployment_name" {
  description = "If true, cluster name will be prefixed by `deployment_name` (ex: <deployment_name>-<name_suffix>)."
  type        = bool
  default     = true
}

variable "region" {
  description = "The region to host the cluster in."
  type        = string
}

variable "zone" {
  description = "Zone for a zonal cluster."
  default     = null
  type        = string
}

variable "network_id" {
  description = "The ID of the GCE VPC network to host the cluster given in the format: `projects/<project_id>/global/networks/<network_name>`."
  type        = string
  validation {
    condition     = length(split("/", var.network_id)) == 5
    error_message = "The network id must be provided in the following format: projects/<project_id>/global/networks/<network_name>."
  }
}

variable "subnetwork_self_link" {
  description = "The self link of the subnetwork to host the cluster in."
  type        = string
}

variable "pods_ip_range_name" {
  description = "The name of the secondary subnet ip range to use for pods."
  type        = string
  default     = "pods"
}

variable "services_ip_range_name" {
  description = "The name of the secondary subnet range to use for services."
  type        = string
  default     = "services"
}

variable "enable_private_ipv6_google_access" {
  description = "The private IPv6 google access type for the VMs in this subnet."
  type        = bool
  default     = true
}

variable "release_channel" {
  description = "The release channel of this cluster. Accepted values are `RAPID`, `REGULAR`, `STABLE` and `EXTENDED`. `UNSPECIFIED` (no release channel) is still accepted but is deprecated by GKE and is rejected when creating clusters for customers that do not already use it. To hold a cluster on its version while it is enrolled in a channel, use `maintenance_exclusions`. Refer this documentation for more details: https://docs.cloud.google.com/kubernetes-engine/docs/concepts/release-channels#channels"
  type        = string
  default     = "REGULAR"

  validation {
    condition     = contains(["RAPID", "REGULAR", "STABLE", "EXTENDED", "UNSPECIFIED"], var.release_channel)
    error_message = "`release_channel` must be one of {RAPID, REGULAR, STABLE, EXTENDED, UNSPECIFIED}. UNSPECIFIED is deprecated by GKE."
  }
}

variable "min_master_version" {
  description = "The minimum version of the master. If unset, the cluster's version will be set by GKE to the version of the most recent official release."
  type        = string
  default     = null
}

variable "version_prefix" {
  description = "If provided, Terraform will only return versions that match the string prefix. For example, `1.35.` will match all `1.35` series releases. Since this is just a string match, it's recommended that you append a `.` after minor versions to ensure that prefixes such as `1.3` don't match versions like `1.30.1-gke.10` accidentally."
  type        = string
  default     = "1.35."
}

variable "maintenance_start_time" {
  description = "Start time for daily maintenance operations in GMT (HH:MM format). If set to null, a daily maintenance window restriction is not configured, meaning GKE can schedule maintenance at any time."
  type        = string
  default     = "09:00"
  nullable    = true
}

variable "maintenance_exclusions" {
  description = "List of maintenance exclusions. A cluster can have up to three. For each exclusion, exactly one of `end_time` or `exclusion_end_time_behavior` must be specified. If `exclusion_end_time_behavior` is used, its value must be `UNTIL_END_OF_SUPPORT`."
  type = list(object({
    name                        = string
    start_time                  = optional(string)
    end_time                    = optional(string)
    exclusion_scope             = string
    exclusion_end_time_behavior = optional(string)
  }))
  default = []
  validation {
    condition = alltrue([
      for x in var.maintenance_exclusions : (
        x.end_time == null || (x.start_time != null && try(length(trimspace(x.start_time)) > 0, false))
      )
    ])
    error_message = "For fixed-window exclusions (where 'end_time' is specified), 'start_time' must also be provided and cannot be empty."
  }
  validation {
    condition = alltrue([
      for x in var.maintenance_exclusions : (
        ((x.end_time != null) != (x.exclusion_end_time_behavior != null)) &&
        try(length(trimspace(x.end_time)) > 0, true)
      )
    ])
    error_message = "For each maintenance exclusion, exactly one of 'end_time' or 'exclusion_end_time_behavior' must be specified. If 'end_time' is provided, it cannot be an empty string."
  }
  validation {
    condition = alltrue([
      for x in var.maintenance_exclusions :
      x.exclusion_end_time_behavior == null || x.exclusion_end_time_behavior == "UNTIL_END_OF_SUPPORT"
    ])
    error_message = "If specified, 'exclusion_end_time_behavior' must be 'UNTIL_END_OF_SUPPORT'."
  }
  validation {
    condition = alltrue([
      for x in var.maintenance_exclusions :
      contains(["NO_UPGRADES", "NO_MINOR_UPGRADES", "NO_MINOR_OR_NODE_UPGRADES"], x.exclusion_scope)
    ])
    error_message = "`exclusion_scope` must be set to `NO_UPGRADES` OR `NO_MINOR_UPGRADES` OR `NO_MINOR_OR_NODE_UPGRADES`."
  }
}

variable "cloud_dns_config" {
  description = <<EOT
  Configuration for Using Cloud DNS for GKE.

  additive_vpc_scope_dns_domain: This will enable Cloud DNS additive VPC scope. Must provide a domain name that is unique within the VPC. For this to work cluster_dns = "CLOUD_DNS" and cluster_dns_scope = "CLUSTER_SCOPE" must both be set as well.
  cluster_dns: Which in-cluster DNS provider should be used. KUBE_DNS (default) or PROVIDER_UNSPECIFIED or PLATFORM_DEFAULT or CLOUD_DNS.
  cluster_dns_scope: The scope of access to cluster DNS records. DNS_SCOPE_UNSPECIFIED (default) or CLUSTER_SCOPE or VPC_SCOPE.
  cluster_dns_domain: The suffix used for all cluster service records.
  EOT
  type = object({
    additive_vpc_scope_dns_domain = optional(string)
    cluster_dns                   = optional(string, "KUBE_DNS")
    cluster_dns_scope             = optional(string, "DNS_SCOPE_UNSPECIFIED")
    cluster_dns_domain            = optional(string)
  })
  default = {
    additive_vpc_scope_dns_domain = null
    cluster_dns                   = "KUBE_DNS"
    cluster_dns_scope             = "DNS_SCOPE_UNSPECIFIED"
    cluster_dns_domain            = null
  }
  validation {
    condition     = (var.cloud_dns_config.additive_vpc_scope_dns_domain != null) ? (var.cloud_dns_config.cluster_dns == "CLOUD_DNS" && var.cloud_dns_config.cluster_dns_scope == "CLUSTER_SCOPE") : true
    error_message = "For 'additive_vpc_scope_dns_domain' to work cluster_dns = 'CLOUD_DNS' and cluster_dns_scope = 'CLUSTER_SCOPE' must be set."
  }
  validation {
    condition     = contains(["PROVIDER_UNSPECIFIED", "PLATFORM_DEFAULT", "CLOUD_DNS", "KUBE_DNS"], var.cloud_dns_config.cluster_dns)
    error_message = "cluster_dns can only be PROVIDER_UNSPECIFIED, PLATFORM_DEFAULT, CLOUD_DNS, or KUBE_DNS"
  }
  validation {
    condition     = (var.cloud_dns_config.cluster_dns_scope == "DNS_SCOPE_UNSPECIFIED") || (var.cloud_dns_config.cluster_dns_scope == "CLUSTER_SCOPE") || (var.cloud_dns_config.cluster_dns_scope == "VPC_SCOPE")
    error_message = "cluster_dns_scope can only be DNS_SCOPE_UNSPECIFIED (default) or CLUSTER_SCOPE or VPC_SCOPE"
  }
}

variable "enable_filestore_csi" {
  description = "The status of the Filestore Container Storage Interface (CSI) driver addon, which allows the usage of filestore instance as volumes."
  type        = bool
  default     = false
}

variable "enable_gcfs" {
  description = "Enable the Google Container Filesystem (GCFS) for Image Streaming at the cluster level."
  type        = bool
  default     = false
}

variable "enable_gcsfuse_csi" {
  description = "The status of the GCSFuse Container Storage Interface (CSI) driver addon, which allows the usage of a GCS bucket as volumes."
  type        = bool
  default     = false
}

variable "enable_persistent_disk_csi" {
  description = "The status of the Google Compute Engine Persistent Disk Container Storage Interface (CSI) driver addon, which allows the usage of a PD as volumes."
  type        = bool
  default     = true
}

variable "enable_multi_tier_checkpointing" {
  description = "The status of the High Scale Checkpointing addon (Multi-Tier Checkpointing). This feature allows GKE to manage local SSD checkpoints and background uploads to Cloud Storage for highly resilient machine learning workloads."
  type        = bool
  default     = false
}


variable "enable_parallelstore_csi" {
  description = "The status of the Google Compute Engine Parallelstore Container Storage Interface (CSI) driver addon, which allows the usage of a parallelstore as volumes."
  type        = bool
  default     = false
}

variable "enable_managed_lustre_csi" {
  description = "The status of the Google Compute Engine Managed Lustre Container Storage Interface (CSI) driver addon, which allows the usage of a lustre as volumes."
  type        = bool
  default     = false
}

variable "enable_ray_operator" {
  description = "The status of the Ray operator addon, This feature enables Kubernetes APIs for managing and scaling Ray clusters and jobs. You control and are responsible for managing ray.io custom resources in your cluster. This feature is not compatible with GKE clusters that already have another Ray operator installed. Supports clusters on Kubernetes version 1.29.8-gke.1054000 or later."
  type        = bool
  default     = false
}

variable "enable_dcgm_monitoring" {
  description = "Enable GKE to collect DCGM metrics"
  type        = bool
  default     = true
}

variable "monitoring_components" {
  description = "List of GKE monitoring components to enable. If empty, GKE monitoring is disabled."
  type        = list(string)
  nullable    = false
  default = [
    "SYSTEM_COMPONENTS",
    "POD",
    "DAEMONSET",
    "DEPLOYMENT",
    "STATEFULSET",
    "STORAGE",
    "HPA",
    "CADVISOR",
    "KUBELET",
    "JOBSET"
  ]
}

variable "enable_node_local_dns_cache" {
  description = "Enable GKE NodeLocal DNSCache addon to improve DNS lookup latency"
  type        = bool
  default     = false
}

variable "enable_shielded_nodes" {
  description = "Enable Shielded Nodes features on all nodes in this cluster."
  type        = bool
  default     = true
}

variable "system_node_pool_enabled" {
  description = "Create a system node pool."
  type        = bool
  default     = true
}

variable "system_node_pool_name" {
  description = "Name of the system node pool."
  type        = string
  default     = "system"
}

variable "system_node_pool_node_count" {
  description = "The total min and max nodes to be maintained in the system node pool."
  type = object({
    total_min_nodes = number
    total_max_nodes = number
  })
  default = {
    total_min_nodes = 2
    total_max_nodes = 150
  }
}

variable "system_node_pool_machine_type" {
  description = "Machine type for the system node pool. Defaults to 'n2d-standard-4' if confidential nodes are enabled. Otherwise, it defaults to 'n4-standard-4' if available in the target region/zones, falling back to 'n2d-standard-4'."
  type        = string
  default     = null
}

variable "system_node_pool_disk_size_gb" {
  description = "Size of disk for each node of the system node pool."
  type        = number
  default     = 100
}

variable "system_node_pool_disk_type" {
  description = "Disk type for each node of the system node pool."
  type        = string
  default     = null
}

variable "system_node_pool_taints" {
  description = "Taints to be applied to the system node pool."
  type = list(object({
    key    = string
    value  = any
    effect = string
  }))
  default = [{
    key    = "components.gke.io/gke-managed-components"
    value  = true
    effect = "NO_SCHEDULE"
  }]
}

variable "system_node_pool_kubernetes_labels" {
  description = <<-EOT
  Kubernetes labels to be applied to each node in the node group. Key-value pairs.
  (The `kubernetes.io/` and `k8s.io/` prefixes are reserved by Kubernetes Core components and cannot be specified)
  EOT
  type        = map(string)
  default     = null
}
variable "system_node_pool_image_type" {
  description = "The OS image type used for the system node pool nodes. Use either COS_CONTAINERD or UBUNTU_CONTAINERD."
  type        = string
  default     = "COS_CONTAINERD"
}
variable "system_node_pool_enable_secure_boot" {
  description = "Enable secure boot for the nodes.  Keep enabled unless custom kernel modules need to be loaded. See [here](https://cloud.google.com/compute/shielded-vm/docs/shielded-vm#secure-boot) for more info."
  type        = bool
  default     = true
}

variable "system_node_pool_zones" {
  description = "The zones to use for the system node pool (and candidate zones for cpu-np when enable_pathways_for_tpus is true, filtered by pathways_cpu_node_pool_machine_type availability). If not specified, the cluster default node zone(s) will be used."
  type        = list(string)
  default     = null
}

variable "enable_private_nodes" {
  description = "(Beta) Whether nodes have internal IP addresses only."
  type        = bool
  default     = true
}

variable "enable_private_endpoint" {
  description = "(Beta) Whether the master's internal IP address is used as the cluster endpoint."
  type        = bool
  default     = true
}

variable "master_ipv4_cidr_block" {
  description = "(Beta) The IP range in CIDR notation (size must be /28) to use for the hosted master network. If null (default), GKE uses Private Service Connect (PSC) and reserves the control plane endpoint IP from the cluster's primary subnetwork (`subnetwork_self_link`)."
  type        = string
  default     = null
  validation {
    condition = var.master_ipv4_cidr_block == null || try(
      cidrnetmask(var.master_ipv4_cidr_block) == "255.255.255.240" &&
      cidrsubnet(var.master_ipv4_cidr_block, 0, 0) == var.master_ipv4_cidr_block,
      false
    )
    error_message = "master_ipv4_cidr_block must be null or a valid IPv4 /28 CIDR block (e.g. 1.2.3.0/28)."
  }
}

variable "enable_master_global_access" {
  description = "Whether the cluster master is accessible globally (from any region) or only within the same region as the private endpoint."
  type        = bool
  default     = false
}

variable "gcp_public_cidrs_access_enabled" {
  description = "Whether the cluster master is accessible via all the Google Compute Engine Public IPs. To view this list of IP addresses look here https://cloud.google.com/compute/docs/faq#find_ip_range"
  type        = bool
  default     = false
}

variable "master_authorized_networks" {
  description = "External network that can access Kubernetes master through HTTPS. Must be specified in CIDR notation."
  type = list(object({
    cidr_block   = string
    display_name = string
  }))
  default = []

  validation {
    condition     = var.master_authorized_networks == null ? true : can([for net in var.master_authorized_networks : cidrhost(net.cidr_block, 0)])
    error_message = "Validation failed due to invalid CIDR IP address in 'master_authorized_networks.cidr_block'. All values must be in CIDR format (e.g. 1.2.3.4/32)."
  }


}

variable "authorized_cidrs" {
  description = "CIDR block(s) allowed to access the Kubernetes master through HTTPS. Accepts a single CIDR string, a comma-separated string of CIDRs, or a list of CIDR strings (including `[]`). Combined with `master_authorized_networks`."
  type        = any
  default     = []

  validation {
    condition = (
      var.authorized_cidrs != null &&
      (
        try(
          var.authorized_cidrs == tostring(var.authorized_cidrs) &&
          length([
            for s in split(",", tostring(var.authorized_cidrs)) : trimspace(s)
            if trimspace(s) != ""
          ]) > 0 &&
          alltrue([
            for s in split(",", tostring(var.authorized_cidrs)) : cidrsubnet(trimspace(s), 0, 0) == trimspace(s)
            if trimspace(s) != ""
          ]),
          false
        ) ||
        try(
          alltrue([
            for item in tolist(var.authorized_cidrs) : (
              item != null &&
              try(
                item == tostring(item) &&
                length([
                  for s in split(",", tostring(item)) : trimspace(s)
                  if trimspace(s) != ""
                ]) > 0 &&
                alltrue([
                  for s in split(",", tostring(item)) : cidrsubnet(trimspace(s), 0, 0) == trimspace(s)
                  if trimspace(s) != ""
                ]),
                false
              )
            )
          ]),
          false
        )
      )
    )
    error_message = "Validation failed due to invalid CIDR IP address in 'authorized_cidrs'. All values must be a non-empty string (single or comma-separated CIDRs) or a list of non-empty valid CIDR strings (e.g. 1.2.3.4/32); [] is also allowed."
  }
}

variable "service_account_email" {
  description = "Service account e-mail address to use with the system node pool"
  type        = string
  default     = null
}

variable "service_account_scopes" {
  description = "Scopes to use with the system node pool."
  type        = set(string)
  default     = ["https://www.googleapis.com/auth/cloud-platform"]
}

variable "configure_workload_identity_sa" {
  description = "When true, a kubernetes service account will be created and bound using workload identity to the service account used to create the cluster."
  type        = bool
  default     = false
}

variable "k8s_service_account_name" {
  description = "Kubernetes service account name to use with the gke cluster"
  type        = string
  default     = "workload-identity-k8s-sa"
}

variable "namespace" {
  description = "Kubernetes service account namespace to use with the gke cluster"
  type        = string
  default     = "default"
}

variable "autoscaling_profile" {
  description = "(Beta) Optimize for utilization or availability when deciding to remove nodes. Can be BALANCED or OPTIMIZE_UTILIZATION."
  type        = string
  default     = "OPTIMIZE_UTILIZATION"
}

variable "authenticator_security_group" {
  description = "The name of the RBAC security group for use with Google security groups in Kubernetes RBAC. Group name must be in format gke-security-groups@yourdomain.com"
  type        = string
  default     = null
}

variable "enable_dataplane_v2" {
  description = "Enables [Dataplane v2](https://cloud.google.com/kubernetes-engine/docs/concepts/dataplane-v2). This setting is immutable on clusters. If null, will default to false unless using multi-networking, in which case it will default to true"
  type        = bool
  default     = null
}

variable "labels" {
  description = "GCE resource labels to be applied to resources. Key-value pairs."
  type        = map(string)
}

variable "timeout_create" {
  description = "Timeout for creating a cluster and its node pools (e.g., '30m', '60m', '2h', '1h30m'). Must be a positive duration string with 's', 'm', or 'h' units. If null, defaults to the Terraform provider timeout (90m for cluster, 2h for node pools)."
  type        = string
  default     = null
  validation {
    condition     = var.timeout_create == null || (can(regex("^([0-9]+(s|m|h))+$", var.timeout_create)) && !can(regex("^(0+(s|m|h))+$", var.timeout_create)))
    error_message = "timeout_create must be a positive duration string using 's', 'm', or 'h' units (e.g., '30m', '60m', '1h30m', '2h'), or null."
  }
}

variable "timeout_update" {
  description = "Timeout for updating a cluster and its node pools (e.g., '30m', '60m', '2h', '1h30m'). Must be a positive duration string with 's', 'm', or 'h' units. If null, defaults to the Terraform provider timeout (90m for cluster, 2h for node pools)."
  type        = string
  default     = null
  validation {
    condition     = var.timeout_update == null || (can(regex("^([0-9]+(s|m|h))+$", var.timeout_update)) && !can(regex("^(0+(s|m|h))+$", var.timeout_update)))
    error_message = "timeout_update must be a positive duration string using 's', 'm', or 'h' units (e.g., '30m', '60m', '1h30m', '2h'), or null."
  }
}

variable "timeout_delete" {
  description = "Timeout for deleting a cluster and its node pools (e.g., '30m', '60m', '2h', '1h30m'). Must be a positive duration string with 's', 'm', or 'h' units. If null, defaults to the Terraform provider timeout (90m for cluster, 2h for node pools)."
  type        = string
  default     = null
  validation {
    condition     = var.timeout_delete == null || (can(regex("^([0-9]+(s|m|h))+$", var.timeout_delete)) && !can(regex("^(0+(s|m|h))+$", var.timeout_delete)))
    error_message = "timeout_delete must be a positive duration string using 's', 'm', or 'h' units (e.g., '30m', '60m', '1h30m', '2h'), or null."
  }
}

# Deprecated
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

variable "enable_multi_networking" {
  description = "Enables [multi networking](https://cloud.google.com/kubernetes-engine/docs/how-to/setup-multinetwork-support-for-pods#create-a-gke-cluster) (Requires GKE Enterprise). This setting is immutable on clusters and enables [Dataplane V2](https://cloud.google.com/kubernetes-engine/docs/concepts/dataplane-v2?hl=en). If null, will determine state based on if additional_networks are passed in."
  type        = bool
  default     = null
}

variable "additional_networks" {
  description = "Additional network interface details for GKE, if any. Providing additional networks enables multi networking and creates relevant network objects on the cluster."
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
}

variable "cluster_reference_type" {
  description = "How system node pools refer to the cluster. Possible values are: {SELF_LINK, NAME}. Defaults to SELF_LINK to prevent destructive replacement of existing node pools (since cluster is immutable). For new clusters deployed with Google Provider >= 8.0, set this to 'NAME' to avoid provider URL path concatenation errors (HTTP 404)."
  default     = "SELF_LINK"
  type        = string
  nullable    = false
  validation {
    condition     = contains(["SELF_LINK", "NAME"], var.cluster_reference_type)
    error_message = "`cluster_reference_type` must be one of {SELF_LINK, NAME}"
  }
}

variable "cluster_availability_type" {
  description = "Type of cluster availability. Possible values are: {REGIONAL, ZONAL}"
  default     = "REGIONAL"
  type        = string
  nullable    = false
  validation {
    condition     = contains(["REGIONAL", "ZONAL"], var.cluster_availability_type)
    error_message = "`cluster_availability_type` must be one of {REGIONAL, ZONAL}"
  }
}

variable "default_max_pods_per_node" {
  description = "The default maximum number of pods per node in this cluster."
  type        = number
  default     = null
}

variable "networking_mode" {
  description = "Determines whether alias IPs or routes will be used for pod IPs in the cluster. Options are VPC_NATIVE or ROUTES. VPC_NATIVE enables IP aliasing. The default is VPC_NATIVE."
  type        = string
  default     = "VPC_NATIVE"
}

variable "deletion_protection" {
  description = <<-EOT
  "Determines if the cluster can be deleted by gcluster commands or not".
  To delete a cluster provisioned with deletion_protection set to true, you must first set it to false and apply the changes.
  Then proceed with deletion as usual.
  EOT
  type        = bool
  default     = false
}

variable "upgrade_settings" {
  description = <<-EOT
  Defines gke cluster upgrade settings. It is highly recommended that you define all max_surge and max_unavailable.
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

variable "k8s_network_names" {
  description = "Kubernetes network names details for GKE. If starting index is not specified for gvnic or rdma, it would be set to the default values."
  type = object({
    gvnic_prefix      = optional(string, "")
    gvnic_start_index = optional(number, 1)
    gvnic_postfix     = optional(string, "")
    rdma_prefix       = optional(string, "")
    rdma_start_index  = optional(number, 0)
    rdma_postfix      = optional(string, "")
  })
  default = {
    gvnic_prefix      = "gvnic-"
    gvnic_start_index = 1
    gvnic_postfix     = ""
    rdma_prefix       = "rdma-"
    rdma_start_index  = 0
    rdma_postfix      = ""
  }
}

variable "enable_k8s_beta_apis" {
  description = "List of Enabled Kubernetes Beta APIs."
  type        = list(string)
  default     = null
}

variable "enable_external_dns_endpoint" {
  description = <<-EOT
  Allow [DNS-based approach](https://cloud.google.com/kubernetes-engine/docs/concepts/network-isolation#dns-based_endpoint) for accessing the GKE control plane.
  Refer this [dedicated blog](https://cloud.google.com/blog/products/containers-kubernetes/new-dns-based-endpoint-for-the-gke-control-plane) for more details.
  EOT
  type        = bool
  default     = false
}

variable "enable_gateway_api" {
  description = "Enable the GKE Standard Gateway API channel and HttpLoadBalancing addon without installing Inference Extension CRDs. Inference Gateway also enables these prerequisites independently of this setting."
  type        = bool
  default     = false
}

variable "enable_inference_gateway" {
  description = "If true, enables GKE features required for Inference Gateway, including the HttpLoadBalancing addon, and installs required CRDs."
  type        = bool
  default     = false
}

variable "auto_monitoring_scope" {
  description = <<-EOT
  Scope of auto monitoring for Managed Prometheus. Valid values are 'ALL' or 'NONE'. Defaults to 'NONE'.
  For more information see https://docs.cloud.google.com/kubernetes-engine/docs/how-to/configure-automatic-application-monitoring
  EOT
  type        = string
  default     = "NONE"
  validation {
    condition     = contains(["ALL", "NONE"], var.auto_monitoring_scope)
    error_message = "auto_monitoring_scope can only be ALL or NONE."
  }
}

variable "enable_pathways_for_tpus" {
  description = "If true, deploys a dedicated CPU node pool (cpu-np) using pathways_cpu_node_pool_machine_type (defaulting to n2d-standard-64 when enable_confidential_nodes is true, or n4-standard-64 otherwise) across target zones where the machine type is available."
  type        = bool
  default     = false
}

variable "pathways_cpu_node_pool_machine_type" {
  description = "Machine type for the dedicated Pathways CPU node pool (cpu-np). Defaults to 'n2d-standard-64' if confidential nodes are enabled, or 'n4-standard-64' otherwise. Changing this on an existing cluster recreates the cpu-np nodes (evicting running pathways-head pods, so apply between runs), whereas changing min/max node counts updates autoscaling in place without recreating nodes."
  type        = string
  default     = null

  validation {
    condition     = var.pathways_cpu_node_pool_machine_type == null || can(regex("^[a-z][a-z0-9-]*$", trimspace(var.pathways_cpu_node_pool_machine_type)))
    error_message = "pathways_cpu_node_pool_machine_type must be a valid lowercase GCE machine type (e.g. 'n4-standard-64' or 'n2d-standard-64')."
  }
}

variable "pathways_cpu_node_pool_total_min_nodes" {
  description = "Minimum total number of nodes in the dedicated Pathways CPU node pool (cpu-np) across all zones. Set to 1 or more to keep a coordinator node warm and avoid scale-from-zero delays."
  type        = number
  default     = 0
  nullable    = false

  validation {
    condition     = var.pathways_cpu_node_pool_total_min_nodes >= 0 && floor(var.pathways_cpu_node_pool_total_min_nodes) == var.pathways_cpu_node_pool_total_min_nodes
    error_message = "pathways_cpu_node_pool_total_min_nodes must be an integer greater than or equal to 0."
  }
}

variable "pathways_cpu_node_pool_total_max_nodes" {
  description = "Maximum total number of nodes in the dedicated Pathways CPU node pool (cpu-np) across all zones."
  type        = number
  default     = 100
  nullable    = false

  validation {
    condition     = var.pathways_cpu_node_pool_total_max_nodes >= 1 && floor(var.pathways_cpu_node_pool_total_max_nodes) == var.pathways_cpu_node_pool_total_max_nodes
    error_message = "pathways_cpu_node_pool_total_max_nodes must be an integer greater than or equal to 1."
  }
}

variable "enable_vertical_pod_autoscaling" {
  description = "Enable vertical pod autoscaling for the cluster."
  type        = bool
  default     = false
}

variable "enable_slice_controller" {
  description = "Enables the GKE Slice Controller for Super-slicing topologies."
  type        = bool
  default     = false
}

variable "cluster_autoscaling" {
  description = <<EOT
  GKE Node Auto-Provisioning (NAP) and Cluster Autoscaling configuration. Passing a non-null object enables NAP; leave null (default) to disable.

  service_account_email: The service account tied to node-provisioning. Defaults to the deployment service account.
  oauth_scopes:          Scopes assigned to nodes provisioned by NAP.
  autoprovisioning_disk_size_gb: The disk size of auto-provisioned nodes (GB). Default 100.
  autoprovisioning_disk_type:    The disk type of auto-provisioned nodes. Default pd-balanced.
  autoprovisioning_cpu_max:      The maximum number of CPU cores limit. Default 1,000,000.
  autoprovisioning_memory_max:   The maximum Memory limit in GB. Default 10,000,000.
  limits:                Explicit upper bounds to apply during scaling.
    autoprovisioning_machine_type: GCE machine type tier (used as input).
    autoprovisioning_resource_type: The underlying specific GKE accelerator resource name (inferred by expansion).
    autoprovisioning_max_count:    The ceiling for specific accelerator types. Default 1000.

  Note: `autoprovisioning_machine_type` is consumed dynamically by the toolkit pipeline to resolve 
  the precise `autoprovisioning_resource_type` (e.g. `nvidia-h100-80gb`) expected by Terraform.

  WARNING: Enabling autoscaling defaults to effectively unlimited scaling (1,000,000 CPU cores and 10,000,000 GB of memory) unless specific limits are passed in. This may result in large unexpected billing charges if a workload misconfiguration occurs.
  EOT
  type = object({
    limits = list(object({
      autoprovisioning_machine_type  = optional(string)
      autoprovisioning_resource_type = optional(string)
      autoprovisioning_max_count     = optional(number, 1000)
    }))
    service_account_email         = optional(string, "")
    oauth_scopes                  = optional(list(string), ["https://www.googleapis.com/auth/cloud-platform"])
    autoprovisioning_disk_size_gb = optional(number, 100)
    autoprovisioning_disk_type    = optional(string, "pd-balanced")
    autoprovisioning_auto_upgrade = optional(bool, true)
    autoprovisioning_auto_repair  = optional(bool, true)
    autoprovisioning_cpu_max      = optional(number, 1000000)
    autoprovisioning_memory_max   = optional(number, 10000000)
  })
  default = null
  validation {
    condition     = var.cluster_autoscaling == null ? true : contains(["pd-standard", "pd-balanced", "pd-ssd", "hyperdisk-balanced"], coalesce(var.cluster_autoscaling.autoprovisioning_disk_type, "pd-balanced"))
    error_message = "autoprovisioning_disk_type must be one of pd-standard, pd-balanced, pd-ssd, hyperdisk-balanced."
  }
  validation {
    condition     = var.cluster_autoscaling == null ? true : coalesce(var.cluster_autoscaling.autoprovisioning_disk_size_gb, 100) >= 10
    error_message = "autoprovisioning_disk_size_gb must be at least 10 GB."
  }
}

variable "machine_mappings_json" {
  description = "Injected JSON string containing machine mappings"
  type        = string
  default     = "{}"
}

variable "enable_ml_diagnostics" {
  description = "Enables ML Diagnostics on the GKE cluster."
  type        = bool
  default     = false
}

variable "enable_ml_diagnostics_daemon" {
  description = "Enables the self-managed Google Cloud ML Diagnostics daemon (`mldiagnostics-daemon`) on x86 GPU and TPU nodes. Requires `enable_ml_diagnostics = true` on GKE and the `hypercomputecluster.googleapis.com`, `logging.googleapis.com`, `monitoring.googleapis.com`, `storage.googleapis.com`, `cloudresourcemanager.googleapis.com`, and `container.googleapis.com` APIs; Workload Monitoring and Auto-Capture require GKE `1.36.4-gke.1247000`+. The node pool service account also needs `roles/storage.objectUser` and `roles/storage.bucketViewer` on the project's ML Diagnostics buckets (`diagon-<project_number>-<region>-*`). The daemon is deployed into its own `diagon` namespace, so `namespace` must not be set to `diagon`."
  type        = bool
  default     = false
  nullable    = false

  validation {
    condition     = !var.enable_ml_diagnostics_daemon || var.enable_ml_diagnostics == true
    error_message = "Enabling 'enable_ml_diagnostics_daemon' requires 'enable_ml_diagnostics' to be true."
  }

  validation {
    condition     = !var.enable_ml_diagnostics_daemon || var.namespace != "diagon"
    error_message = "'namespace' must not be \"diagon\" when 'enable_ml_diagnostics_daemon' is enabled; the daemon manages its own \"diagon\" namespace."
  }
}

variable "ml_diagnostics_daemon_image" {
  description = "Full container image reference (registry path plus `:tag` or `@sha256:` digest) for the Google Cloud ML Diagnostics daemon (`mldiagnostics-daemon`). Defaults to `:latest`. Avoid pinning `1.0.1`, which exceeds the daemon's `256Mi` memory limit during continuous profiling."
  type        = string
  default     = "us-central1-docker.pkg.dev/hypercomputediagon-release/daemon-docker/mldiagnostics-daemon:latest"
  nullable    = false

  validation {
    condition     = can(regex("^[a-z0-9]+([.-][a-z0-9]+)*(:[0-9]+)?(/[a-z0-9]+([._-][a-z0-9]+)*)+(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}(@sha256:[a-f0-9]{64})?|@sha256:[a-f0-9]{64})$", var.ml_diagnostics_daemon_image))
    error_message = "ml_diagnostics_daemon_image must be a full container image reference with a registry path and a tag or digest, for example us-central1-docker.pkg.dev/PROJECT/REPO/mldiagnostics-daemon:latest."
  }
}

variable "network_policy" {
  description = "Configuration for the network policy addon. Enabling network policy for clusters with GKE Dataplane V2 (ADVANCED_DATAPATH) is not supported; GKE Dataplane V2 automatically manages network policy enforcement."
  type = object({
    enabled  = bool
    provider = optional(string, "PROVIDER_UNSPECIFIED")
  })
  default = {
    enabled  = false
    provider = "PROVIDER_UNSPECIFIED"
  }
}

variable "enable_fqdn_network_policy" {
  description = "Enable FQDN Network Policy on the cluster. This feature requires GKE Dataplane V2 to be enabled."
  type        = bool
  default     = false
}

variable "enable_confidential_nodes" {
  description = "Enable Confidential Nodes at the cluster level. All nodes in the cluster will run on Confidential VMs."
  type        = bool
  default     = false
}

variable "confidential_instance_type" {
  description = "The type of technology used by the confidential nodes (e.g., SEV, SEV_SNP, TDX). Leave null for default."
  type        = string
  default     = null
}

variable "enable_confidential_storage" {
  description = "Enable Confidential Storage on the cluster nodes. Node boot disks will be encrypted using keys protected by the Confidential VM."
  type        = bool
  default     = false
}

variable "boot_disk_kms_key" {
  description = "The Customer Managed Encryption Key (CMEK) used to encrypt the boot disks of the GKE nodes. Required if enable_confidential_storage is true."
  type        = string
  default     = null
}
