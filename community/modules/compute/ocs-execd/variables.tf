# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

variable "project_id" {
  description = "Project in which the execution hosts are created."
  type        = string
}

variable "deployment_name" {
  description = "Name of the deployment, used to name the execution hosts."
  type        = string

  validation {
    # The bucket of the startup scripts is named <deployment_name>-startup-scripts-<8 characters>,
    # and a bucket name has at most 63 characters.
    condition     = can(regex("^[a-z]([a-z0-9-]{0,36}[a-z0-9])?$", var.deployment_name))
    error_message = "deployment_name must start with a lower case letter, contain only lower case letters, digits and '-', and have at most 38 characters."
  }
}

variable "region" {
  description = "Region of the execution hosts."
  type        = string
}

variable "zone" {
  description = "Zone of the execution hosts. Use the zone of the qmaster host, the hosts find each other by their zonal DNS names."
  type        = string
}

variable "labels" {
  description = "Labels to add to the resources. Key-value pairs."
  type        = map(string)
}

variable "subnetwork_self_link" {
  description = "Self link of the subnetwork of the execution hosts. Their addresses must lie in the network the qmaster accepts (exec_host_cidr of the ocs-qmaster module)."
  type        = string
}

variable "subnetwork_address" {
  description = "IP address range of the subnetwork (provided by the vpc module), the range that hosts trust in their local firewall."
  type        = string

  validation {
    condition     = can(regex("^((25[0-5]|2[0-4][0-9]|1?[0-9]?[0-9])\\.){3}(25[0-5]|2[0-4][0-9]|1?[0-9]?[0-9])/(3[0-2]|[12][0-9]|[89])$", var.subnetwork_address))
    error_message = "subnetwork_address must be an IPv4 network in CIDR notation with a prefix length of 8 to 32, for example 10.0.0.0/20."
  }
}

variable "network_storage" {
  description = "Network file systems to mount. Use the same file systems as the ocs-qmaster module: one of them contains sge_root."
  type = list(object({
    server_ip             = string
    remote_mount          = string
    local_mount           = string
    fs_type               = string
    mount_options         = string
    client_install_runner = map(string)
    mount_runner          = map(string)
  }))
  default = []
}

variable "sge_root" {
  description = "Installation directory of the scheduler (SGE_ROOT), provided by the ocs-qmaster module."
  type        = string

  validation {
    condition     = can(regex("^(/[A-Za-z0-9._-]+)+$", var.sge_root)) && !can(regex("/\\.\\.?(/|$)", var.sge_root))
    error_message = "sge_root must be an absolute path of letters, digits, '.', '_' and '-', without a trailing slash and without '.' or '..' as a directory."
  }
}

variable "enable_tls" {
  description = "Whether the cluster uses TLS, provided by the ocs-qmaster module. With TLS the full names of the hosts, <name_prefix>-<4 characters>.<zone>.c.<project_id>.internal, must not exceed 64 characters."
  type        = bool
  default     = true
}

variable "name_prefix" {
  description = "Name prefix of the execution hosts and their resources. If null, <deployment_name>-ex. It must differ between the instances of this module in one deployment."
  type        = string
  default     = null

  validation {
    condition     = var.name_prefix == null || can(regex("^[a-z]([a-z0-9-]{0,40}[a-z0-9])?$", var.name_prefix))
    error_message = "name_prefix must start with a lower case letter and contain only lower case letters, digits and '-' (at most 42 characters)."
  }
}

variable "target_size" {
  description = "Number of execution hosts. To shrink a cluster without losing jobs, follow the procedure in the README."
  type        = number
  default     = 1

  validation {
    condition     = var.target_size >= 0 && floor(var.target_size) == var.target_size
    error_message = "target_size must be a whole number of 0 or more."
  }
}

variable "execd_runner" {
  description = "Startup-script runners to run on every execution host after its base setup, for example to install add-on tools. They run on every boot. The execd starts on its own once the qmaster is installed; a runner that needs the installation calls /usr/local/sbin/ocs-wait-ready first."
  type        = list(map(string))
  default     = []
}

variable "machine_type" {
  description = "Machine type of the execution hosts. The qmaster sets the slots of a host to the number of processors it reports."
  type        = string
  default     = "n2-standard-4"
}

variable "disk_size_gb" {
  description = "Size of the boot disk of an execution host in GB."
  type        = number
  default     = 50
}

variable "instance_image" {
  description = "Image of the execution hosts. The boot scripts support Rocky Linux and RHEL 9, and release 8 with access to EPEL for OpenSSL 3. The architecture must be the one of the qmaster host."
  type = object({
    family  = string
    project = string
  })
  default = {
    family  = "rocky-linux-9-optimized-gcp"
    project = "rocky-linux-cloud"
  }

  validation {
    condition     = can(regex("^(([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\\.)*[a-z]([a-z0-9-]{0,61}[a-z0-9])?:)?([0-9]{1,19}|[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)$", var.instance_image.project))
    error_message = "instance_image.project must be a GCP project ID or number, without a \"projects/\" prefix."
  }

  validation {
    condition     = can(regex("^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$", var.instance_image.family))
    error_message = "instance_image.family must be a GCE image family name (1-63 lowercase letters, digits, or '-', starting with a letter and ending with a letter or digit), without a \"family/\" prefix."
  }
}

variable "service_account_email" {
  description = "Service account of the execution hosts. If null, the default Compute Engine service account; a dedicated account with less rights is recommended. The module lets it read the bucket of the startup scripts."
  type        = string
  default     = null
}

variable "service_account_scopes" {
  description = "Scopes of the service account of the execution hosts. Jobs can use the credentials of the host, so the default allows only reading Cloud Storage and writing logs and metrics."
  type        = set(string)
  default = [
    "https://www.googleapis.com/auth/devstorage.read_only",
    "https://www.googleapis.com/auth/logging.write",
    "https://www.googleapis.com/auth/monitoring.write",
  ]
}

variable "enable_oslogin" {
  description = "Enable or disable OS Login with \"ENABLE\" or \"DISABLE\". Set to \"INHERIT\" to inherit the project OS Login setting. Use the setting of the qmaster host, jobs run under the identity of the user who submitted them."
  type        = string
  default     = "ENABLE"

  validation {
    condition     = var.enable_oslogin == null ? false : contains(["ENABLE", "DISABLE", "INHERIT"], var.enable_oslogin)
    error_message = "enable_oslogin must be set to \"ENABLE\", \"DISABLE\", or \"INHERIT\"."
  }
}
