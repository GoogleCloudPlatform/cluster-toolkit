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

variable "local_mount" {
  description = "The mount point where the contents of the device may be accessed after mounting."
  type        = string
  default     = "/mnt"
}

variable "mount_options" {
  description = "Mount options for filesystem shared by all clients."
  type        = string
  default     = ""
  nullable    = false
}

variable "remote_mount" {
  description = "Weka filesystem name."
  type        = string
}

variable "server_ip" {
  description = "Weka backend IP address used for bootstrapping."
  type        = string
  default     = ""
}

variable "installer_protocol" {
  description = "Protocol (\"https\" or \"http\") used to download the WEKA client installation script from the backend."
  type        = string
  default     = "https"
  nullable    = false

  validation {
    condition     = contains(["https", "http"], var.installer_protocol)
    error_message = "installer_protocol must be either \"https\" or \"http\"."
  }
}

variable "installer_sha256" {
  description = "Optional 64-character hexadecimal SHA-256 digest used to verify the downloaded WEKA client installation script before execution."
  type        = string
  default     = ""
  nullable    = false

  validation {
    condition     = can(regex("^([0-9a-fA-F]{64})?$", var.installer_sha256))
    error_message = "installer_sha256 must be empty or a 64-character hexadecimal SHA-256 digest."
  }
}

variable "ca_cert_path" {
  description = "Optional path on the client VM to a PEM CA certificate bundle (passed via SSL_CERT_FILE) when downloading the WEKA client installer over HTTPS (subsequent weka CLI downloads use the host CA trust store)."
  type        = string
  default     = ""
  nullable    = false

  validation {
    condition     = !can(regex("[\r\n]", var.ca_cert_path))
    error_message = "ca_cert_path must not contain newline characters."
  }

  validation {
    condition     = var.ca_cert_path == "" || startswith(var.ca_cert_path, "/")
    error_message = "ca_cert_path must be empty or an absolute path on the client VM starting with \"/\"."
  }
}
