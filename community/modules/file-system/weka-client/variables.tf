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
    error_message = "installer_protocol must be \"https\" or \"http\"."
  }
}

variable "installer_sha256" {
  description = "SHA-256 digest that the WEKA client installation script must match before it is run. Empty skips the check."
  type        = string
  default     = ""
  nullable    = false

  validation {
    condition     = can(regex("^([0-9a-fA-F]{64})?$", var.installer_sha256))
    error_message = "installer_sha256 must be empty or 64 hexadecimal characters."
  }
}
