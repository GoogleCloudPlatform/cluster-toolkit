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
  description = "Project in which the qmaster host is created."
  type        = string
}

variable "deployment_name" {
  description = "Name of the deployment, used to name the qmaster host and to tell its installation from others on a shared file system."
  type        = string

  validation {
    # The bucket of the startup scripts is named <deployment_name>-startup-scripts-<8 characters>,
    # and a bucket name has at most 63 characters.
    condition     = can(regex("^[a-z]([a-z0-9-]{0,36}[a-z0-9])?$", var.deployment_name))
    error_message = "deployment_name must start with a lower case letter, contain only lower case letters, digits and '-', and have at most 38 characters."
  }
}

variable "region" {
  description = "Region of the qmaster host."
  type        = string
}

variable "zone" {
  description = "Zone of the qmaster host."
  type        = string
}

variable "labels" {
  description = "Labels to add to the resources. Key-value pairs."
  type        = map(string)
}

variable "subnetwork_self_link" {
  description = "Self link of the subnetwork of the qmaster host."
  type        = string
}

variable "subnetwork_address" {
  description = "IP address range of the subnetwork (provided by the vpc module). It is the range that hosts trust in their local firewall and, unless exec_host_cidr is set, the range from which execution hosts may join."
  type        = string

  validation {
    condition     = can(regex("^((25[0-5]|2[0-4][0-9]|1?[0-9]?[0-9])\\.){3}(25[0-5]|2[0-4][0-9]|1?[0-9]?[0-9])/(3[0-2]|[12][0-9]|[89])$", var.subnetwork_address))
    error_message = "subnetwork_address must be an IPv4 network in CIDR notation with a prefix length of 8 to 32, for example 10.0.0.0/20."
  }
}

variable "network_storage" {
  description = "Network file systems to mount. sge_root must be a subdirectory of one of them, usually by listing a file system module under 'use'. The file system must not squash root."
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
  description = "Installation directory of the scheduler (SGE_ROOT). It must be a subdirectory of a file system from network_storage and must be empty before the first boot; the execution hosts see it at the same path."
  type        = string
  default     = "/opt/ocs"

  validation {
    condition     = can(regex("^(/[A-Za-z0-9._-]+)+$", var.sge_root)) && !can(regex("/\\.\\.?(/|$)", var.sge_root))
    error_message = "sge_root must be an absolute path of letters, digits, '.', '_' and '-', without a trailing slash and without '.' or '..' as a directory."
  }
}

variable "scheduler_version" {
  description = "Release of Open Cluster Scheduler (or Gridware Cluster Scheduler) to install. Execution hosts join through AUTO_ADD_HOSTS, which needs 9.1.7 or newer. Changing it does not upgrade an installed cluster."
  type        = string
  default     = "9.1.8"

  validation {
    condition     = can(regex("^[0-9]+\\.[0-9]+\\.[0-9]+$", var.scheduler_version))
    error_message = "scheduler_version must be a release number such as 9.1.8."
  }

  validation {
    condition     = !can(regex("^[0-9]+\\.[0-9]+\\.[0-9]+$", var.scheduler_version)) || can(regex("^(9\\.1\\.([7-9]|[1-9][0-9]+)|9\\.([2-9]|[1-9][0-9]+)\\.[0-9]+|[1-9][0-9]+\\.[0-9]+\\.[0-9]+)$", var.scheduler_version))
    error_message = "scheduler_version must be 9.1.7 or newer, earlier releases have no AUTO_ADD_HOSTS."
  }
}

variable "packages_uri" {
  description = "Cloud Storage location (gs://bucket/path) of the packages <product>-<version>-{common,bin-<arch>,doc}.tar.gz and <product>-<version>-md5sum.txt. The product is taken from the file names, so ocs and gcs packages both work. If null, Open Cluster Scheduler is downloaded from open.clusterscheduler.io."
  type        = string
  default     = null

  validation {
    condition     = var.packages_uri == null || can(regex("^gs://[a-z0-9][a-z0-9._-]*(/[A-Za-z0-9._-]+)*$", var.packages_uri))
    error_message = "packages_uri must look like gs://bucket/path, without a trailing slash."
  }
}

variable "extra_packages" {
  description = "Names of further packages of the same release to unpack into sge_root, for example [\"slurm-shim\"] for <product>-<version>-slurm-shim.tar.gz. They are checked against the md5sum file like the base packages."
  type        = list(string)
  default     = []

  validation {
    condition     = alltrue([for name in var.extra_packages : can(regex("^[a-z0-9][a-z0-9-]*$", name))])
    error_message = "extra_packages must be package names of lower case letters, digits and '-'."
  }
}

variable "exec_host_cidr" {
  description = "IPv4 network from which execution hosts may add themselves to the cluster (qmaster_params AUTO_ADD_HOSTS). If null, the range of the subnetwork. Use a network under the same administrative control as the cluster."
  type        = string
  default     = null

  validation {
    condition     = var.exec_host_cidr == null || can(regex("^((25[0-5]|2[0-4][0-9]|1?[0-9]?[0-9])\\.){3}(25[0-5]|2[0-4][0-9]|1?[0-9]?[0-9])/(3[0-2]|[12][0-9]|[89])$", var.exec_host_cidr))
    error_message = "exec_host_cidr must be an IPv4 network in CIDR notation with a prefix length of 8 to 32, for example 10.0.0.0/20."
  }
}

variable "auto_remove_hosts_after" {
  description = "How long an execution host that added itself may stay silent before the qmaster removes it again (qmaster_params AUTO_REMOVE_HOSTS_AFTER), in seconds or as hours:minutes:seconds. 0 switches the removal off."
  type        = string
  default     = "00:05:00"

  validation {
    condition     = can(regex("^([0-9]+|[0-9]+:[0-5][0-9]:[0-5][0-9])$", var.auto_remove_hosts_after))
    error_message = "auto_remove_hosts_after must be seconds or hours:minutes:seconds."
  }
}

variable "max_unheard" {
  description = "How long an execution host may stay silent before the qmaster counts it as lost (max_unheard), as hours:minutes:seconds, at least one minute. Hosts report every 40 seconds. The default of the scheduler is 5 minutes; a VM that was deleted does not come back, so the module uses less."
  type        = string
  default     = "00:02:00"

  validation {
    condition     = can(regex("^[0-9]{1,3}:[0-5][0-9]:[0-5][0-9]$", var.max_unheard)) && !can(regex("^0+:00:", var.max_unheard))
    error_message = "max_unheard must be hours:minutes:seconds and at least 00:01:00."
  }
}

variable "reschedule_unknown_after" {
  description = "How long the qmaster waits before it gives up the jobs of an execution host it counts as lost (reschedule_unknown), as hours:minutes:seconds. The time starts when the host has been silent for max_unheard. Jobs that may run again are put back into the queue, which is the default in the queue all.q (rerun TRUE, changed per job with qsub -r n); jobs that may not are ended. Interactive jobs are left alone. 00:00:00 switches this off: the jobs then stay in state r until they are deleted with qdel -f."
  type        = string
  default     = "00:01:00"

  validation {
    condition     = can(regex("^[0-9]{1,3}:[0-5][0-9]:[0-5][0-9]$", var.reschedule_unknown_after))
    error_message = "reschedule_unknown_after must be hours:minutes:seconds, for example 00:01:00."
  }
}

variable "enable_tls" {
  description = "Encrypt the communication of the scheduler with TLS (security_mode munge,tls). Applies when the cluster is installed and cannot be changed afterwards. Up to and including version 9.1.8 the scheduler cannot create a certificate for a host name of more than 64 characters, so with TLS the full names of all hosts, <name>.<zone>.c.<project_id>.internal, must be that short: use a shorter deployment_name, or set this to false, which leaves munge authentication without encryption."
  type        = bool
  default     = true
}

variable "qmaster_runner" {
  description = "Startup-script runners to run on the qmaster host after the scheduler is installed and configured, for example to install add-on tools. They run on every boot."
  type        = list(map(string))
  default     = []
}

variable "machine_type" {
  description = "Machine type of the qmaster host."
  type        = string
  default     = "n2-standard-4"
}

variable "disk_size_gb" {
  description = "Size of the boot disk of the qmaster host in GB. It holds the spool directory of the qmaster."
  type        = number
  default     = 50
}

variable "instance_image" {
  description = "Image of the qmaster host. The boot scripts support Rocky Linux and RHEL 9, and release 8 with access to EPEL for OpenSSL 3. Changing it replaces the host and loses the cluster, see the README."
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
  description = "Service account of the qmaster host. If null, the default Compute Engine service account; a dedicated account with less rights is recommended. The module lets it read the bucket of the startup scripts; it needs read access to the bucket of packages_uri, if set."
  type        = string
  default     = null
}

variable "service_account_scopes" {
  description = "Scopes of the service account of the qmaster host. Jobs can use the credentials of the host, so the default allows only reading Cloud Storage and writing logs and metrics."
  type        = set(string)
  default = [
    "https://www.googleapis.com/auth/devstorage.read_only",
    "https://www.googleapis.com/auth/logging.write",
    "https://www.googleapis.com/auth/monitoring.write",
  ]
}

variable "enable_oslogin" {
  description = "Enable or disable OS Login with \"ENABLE\" or \"DISABLE\". Set to \"INHERIT\" to inherit the project OS Login setting. Jobs run under the identity of the user on the execution hosts, so use the same setting there."
  type        = string
  default     = "ENABLE"

  validation {
    condition     = var.enable_oslogin == null ? false : contains(["ENABLE", "DISABLE", "INHERIT"], var.enable_oslogin)
    error_message = "enable_oslogin must be set to \"ENABLE\", \"DISABLE\", or \"INHERIT\"."
  }
}
