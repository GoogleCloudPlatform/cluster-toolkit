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

variable "server_ip" {
  description = "The device name as supplied to fs-tab, excluding remote fs-name (for nfs, the server IP or DNS FQDN; for lustre <MGS NID>[:<MGS NID>]). This can be omitted for gcsfuse. For large-capacity NetApp volumes and FlexCache, use a DNS FQDN whose A record contains every NFS endpoint IP."
  type        = string
  default     = ""
}

variable "remote_mount" {
  description = "Remote FS name or export. This is the exported directory for nfs, fs name for lustre, and bucket name (without gs://) for gcsfuse."
  type        = string
}

variable "local_mount" {
  description = "The mount point where the contents of the device may be accessed after mounting."
  type        = string
  default     = "/mnt"
}

variable "local_mount_owner" {
  description = "Local mount owner, string in format <user>:<group>. Defaults to root:root."
  type        = string
  default     = ""
  nullable    = false
  validation {
    condition     = var.local_mount_owner == "" || length(split(":", var.local_mount_owner)) == 2
    error_message = "Provide owner as <user>:<group>."
  }
  validation {
    condition = var.local_mount_owner == "" || alltrue([
      for x in split(":", var.local_mount_owner) : (length(x) > 0)
    ])
    error_message = "Both user and group part must be non-empty"
  }
}

variable "local_mount_permissions" {
  description = "Local mount permissions, specified as mode according to chmod(2). Defaults to 0755."
  type        = string
  default     = ""
  nullable    = false
}

variable "fs_type" {
  description = "Type of file system to be mounted (e.g., nfs, lustre)"
  type        = string
  default     = "nfs"
}

variable "mount_options" {
  description = "Options describing various aspects of the file system. Consider adding setting to 'defaults,_netdev,implicit_dirs' when using gcsfuse."
  type        = string
  default     = "defaults,_netdev"
  nullable    = false
}

variable "parallelstore_options" {
  description = "Parallelstore specific options"
  type = object({
    daos_agent_config = optional(string, "")
    dfuse_environment = optional(map(string), {})
  })
  default = {}
}

variable "managed_lustre_options" {
  description = <<-EOT
    Managed Lustre specific options:
      gke_support_enabled (bool, default = false)
    Note: gke_support_enabled does not work with Slurm, the Slurm image must be built with
    the correct compatibility.
    EOT
  type = object({
    gke_support_enabled = optional(bool, false)
  })
  default = {}
}

variable "lustre_options" {
  description = <<-EOT
    DDN EXAScaler Lustre client installer options (used when fs_type = "lustre"):
      installer_protocol (string, default = "https") - Protocol ("https" or "http") used to fetch client-setup-tool and client-packages.
      client_setup_tool_sha256 (string, default = "") - Optional 64-character hexadecimal SHA-256 digest used to verify client-setup-tool before execution.
      ca_cert_path (string, default = "") - Optional path on the client VM to a PEM CA certificate bundle passed to curl (--cacert) when downloading client-setup-tool over HTTPS (subsequent esc-client downloads use the host CA trust store).
    EOT
  type = object({
    installer_protocol       = optional(string, "https")
    client_setup_tool_sha256 = optional(string, "")
    ca_cert_path             = optional(string, "")
  })
  default  = {}
  nullable = false

  validation {
    condition     = contains(["https", "http"], var.lustre_options.installer_protocol)
    error_message = "lustre_options.installer_protocol must be either \"https\" or \"http\"."
  }

  validation {
    condition     = can(regex("^([0-9a-fA-F]{64})?$", var.lustre_options.client_setup_tool_sha256))
    error_message = "lustre_options.client_setup_tool_sha256 must be empty or a 64-character hexadecimal SHA-256 digest."
  }

  validation {
    condition     = !can(regex("[\r\n]", var.lustre_options.ca_cert_path))
    error_message = "lustre_options.ca_cert_path must not contain newline characters."
  }

  validation {
    condition     = var.lustre_options.ca_cert_path == "" || startswith(var.lustre_options.ca_cert_path, "/")
    error_message = "lustre_options.ca_cert_path must be empty or an absolute path on the client VM starting with \"/\"."
  }
}
