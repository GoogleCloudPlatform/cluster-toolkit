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

variable "project_id" {
  description = "The project ID to host the cluster in."
  type        = string
}

variable "cluster_id" {
  description = "projects/{{project}}/locations/{{location}}/clusters/{{cluster}}"
  type        = string
}

variable "slurm_cluster_name" {
  type        = string
  description = "Cluster name, used in slurm controller"

  validation {
    condition     = var.slurm_cluster_name != null && can(regex("^[a-z]([-a-z0-9]{0,19})$", var.slurm_cluster_name))
    error_message = "Variable 'slurm_cluster_name' must be a match of regex '^[a-z]([-a-z0-9]{0,19})$'."
  }
}

variable "slurm_controller_instance" {
  type        = any
  description = "Slurm cluster controller instance"
}

variable "image" {
  description = "The image for slurm daemon"
  type        = string
  nullable    = false
}

variable "node_pool_names" {
  description = "If set to true. The node group VMs will have a random public IP assigned to it. Ignored if access_config is set."
  type        = list(string)
  nullable    = false
}

variable "node_count_static" {
  description = "The number of static nodes in node-pool"
  type        = number
}

variable "subnetwork" {
  description = "Primary subnetwork object"
  type        = any
}

variable "slurm_namespace" {
  description = "slurm namespace for charts"
  type        = string
  default     = "slurm"
}

variable "nodeset_name" {
  description = "The nodeset name"
  type        = string
  default     = "gkenodeset"
}

variable "slurm_bucket_dir" {
  description = "Path directory within `bucket_name` for Slurm cluster file storage."
  type        = string
  nullable    = false
}

variable "slurm_bucket" {
  description = "GCS Bucket of Slurm cluster file storage."
  type        = any
  nullable    = true
}

variable "instance_templates" {
  description = "The URLs of Instance Templates"
  type        = list(string)
  nullable    = false
}

variable "node_network_tags" {
  description = <<-EOD
    Network tags on the GKE node VMs, used as source_tags for the controller NFS
    allow firewall rule. When any tag matches `^gke-.*-node$`, only those tags
    are used so shared custom tags (such as `allow-ssh`) do not widen access.
    Otherwise all provided tags are used; because firewall `source_tags` use OR
    logic, avoid passing tags shared with unrelated VMs.
    EOD
  type        = list(string)
  default     = []
  nullable    = false
}

variable "network_storage" {
  description = "An array of network attached storage mounts to be configured on nodes."
  type = list(object({
    server_ip             = string,
    remote_mount          = string,
    local_mount           = string,
    fs_type               = string,
    mount_options         = string,
    client_install_runner = map(string)
    mount_runner          = map(string)
  }))

  validation {
    condition     = length(var.network_storage) == 1 && var.network_storage[0].local_mount == "/home"
    error_message = "The 'network_storage' variable must contain exactly one element, and that element's 'local_mount' attribute must be \"/home\"."
  }
}

variable "filestore_id" {
  description = "An array of identifier for a filestore with the format `projects/{{project}}/locations/{{location}}/instances/{{name}}`."
  type        = list(string)

  validation {
    condition     = length(var.filestore_id) == 1
    error_message = "The 'filestore_id' variable must contain exactly one element."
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

variable "create_nfs_firewall_rule" {
  description = <<-EOD
    If true, create a VPC firewall rule that allows NFS traffic (TCP/UDP ports
    111, 2049 and 20048) from this nodeset's GKE node VMs (matched via
    node_network_tags) to the Slurm controller, so GKE nodes can mount the Slurm
    key directory without opening controller NFS ports to untagged VMs in a
    shared subnetwork. Note that GKE's default `gke-<cluster>-<hash>-node` tag
    is shared across all node pools in the GKE cluster. Set to false if you
    manage firewall rules yourself. If the GKE subnetwork is not one of the
    cluster's exported subnetworks, also add its primary IPv4 node range (not
    secondary Pod/Service ranges) to the controller's `extra_nfs_export_cidrs`
    when GKE nodes are in the controller's VPC (including Shared VPC) and
    allowed by this rule (or by your own priority-998-or-less rule when
    `create_nfs_firewall_rule` is `false`), or to `extra_nfs_client_cidrs` when
    the GKE cluster connects from a peered VPC (since `source_tags` do not cross
    VPC peering).
    EOD
  type        = bool
  default     = true
  nullable    = false
}
