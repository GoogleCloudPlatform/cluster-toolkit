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
  description = "Project ID where the artifact registry and secret are created."
  type        = string
}

variable "region" {
  description = "Region for the artifact registry."
  type        = string
}

variable "deployment_name" {
  description = "The name of the current deployment."
  type        = string
}

variable "repository_name" {
  description = "The repository name (ID) for the Artifact Registry repository. If null, a default value will be created using the deployment_name and a random suffix."
  type        = string
  default     = null

  validation {
    condition     = var.repository_name == null ? true : can(regex("^[a-z][-a-z0-9]{0,61}[a-z0-9]$", var.repository_name))
    error_message = "The repository_name must be between 2 and 63 characters, start with a lowercase letter, end with a lowercase letter or number, and contain only lowercase letters, numbers, and hyphens."
  }
}

variable "labels" {
  description = "Labels to add to the artifact registry. Key-value pairs."
  type        = map(string)
  default     = {}
}

variable "repo_password" {
  description = "Optional password/API key when use_upstream_credentials is true and repo_password_secret_version is null. Must be null when repo_password_secret_version is set. If null and create_repo_password_secret is true, a random password is generated."
  type        = string
  default     = null
}

variable "repo_password_secret_version" {
  description = <<-DOC
    Optional existing Secret Manager secret version resource name
    (projects/<project>/secrets/<secret>/versions/<version>) for upstream
    repository credentials. When set, Terraform references it directly instead
    of creating a new secret from repo_password. The Artifact Registry service
    agent must hold roles/secretmanager.secretAccessor on the secret, or
    grant_secret_accessor must be set to true.
  DOC
  type        = string
  default     = null

  validation {
    condition     = var.repo_password_secret_version == null ? true : can(regex("^projects/[A-Za-z0-9._:-]+/secrets/[A-Za-z0-9_-]+/versions/([0-9]+|latest)$", var.repo_password_secret_version))
    error_message = "repo_password_secret_version must have the format projects/<project>/secrets/<secret>/versions/<version>."
  }
}

variable "create_repo_password_secret" {
  description = <<-DOC
    Whether this module creates a Secret Manager secret and version for upstream
    credentials. Defaults to true when repo_password_secret_version is unset and
    false when it is set. Set explicitly to false when wiring
    repo_password_secret_version from a computed output in the same deployment.
  DOC
  type        = bool
  default     = null
}

variable "grant_secret_accessor" {
  description = <<-DOC
    Whether to grant roles/secretmanager.secretAccessor to the Artifact Registry
    service agent on the upstream credentials secret. Defaults to true when this
    module creates the secret and false when repo_password_secret_version is
    provided externally.
  DOC
  type        = bool
  default     = null
}

variable "repository_kms_key_name" {
  description = <<-DOC
    The full resource name of a Cloud KMS CryptoKey used to encrypt the
    Artifact Registry repository contents (CMEK). The Artifact Registry
    service agent must hold roles/cloudkms.cryptoKeyEncrypterDecrypter on
    the key before repository creation, and the key location must match
    the repository location. Encryption mode is fixed at creation.
    This is distinct from user_managed_replication[].kms_key_name, which
    encrypts only the Secret Manager secret created for remote-repository
    credentials.
  DOC
  type        = string
  default     = null
}

variable "user_managed_replication" {
  description = <<-DOC
    (Optional) A list of objects to enable user-managed replication.
    Each object can have:
      location        = string
      kms_key_name    = optional(string)
    If empty, auto replication is used.
  DOC
  type = list(object({
    location     = string
    kms_key_name = optional(string)
  }))
  default = []
}

variable "format" {
  description = "Artifact Registry format (e.g., DOCKER)."
  type        = string
  default     = "DOCKER"
}

variable "repo_mode" {
  description = "Artifact Registry mode (STANDARD_REPOSITORY, REMOTE_REPOSITORY, etc.)."
  type        = string
  default     = "STANDARD_REPOSITORY"

  validation {
    condition     = can(regex("^(STANDARD_REPOSITORY|REMOTE_REPOSITORY|VIRTUAL_REPOSITORY)$", var.repo_mode))
    error_message = "repo_mode must be one of STANDARD_REPOSITORY, REMOTE_REPOSITORY, or VIRTUAL_REPOSITORY."
  }
}

variable "repo_public_repository" {
  description = <<-DOC
    For REMOTE_REPOSITORY, name of a known public repo as per the Terraform module
    (e.g., DOCKER_HUB) or null for custom repo.
  DOC
  type        = string
  default     = null

  # To Do: implement validation
  # validation {
  #   condition     = ((var.repo_mode != "REMOTE_REPOSITORY" && var.repo_public_repository == null) || (var.repo_mode == "REMOTE_REPOSITORY" && (var.repo_public_repository != null || var.repo_mirror_url != null)))
  #   error_message = "If repo_mode is REMOTE_REPOSITORY, you must set either repo_public_repository or repo_mirror_url. Otherwise, leave them null."
  # }
}

variable "repo_mirror_url" {
  description = "For REMOTE_REPOSITORY, URL for a custom or common mirror."
  type        = string
  default     = null
}

variable "use_upstream_credentials" {
  description = <<-DOC
    Configure Service Account to use upstream credentials for REMOTE_REPOSITORY:
    If true, a username/password is used for the REMOTE_REPOSITORY mirror.  
    If false (or if repo_password == null), no password is created at all.
    Note: Blueprint credentials will be stored in Secrets Manager.
  DOC
  type        = bool
  default     = false
}

variable "repo_username" {
  description = "Username for external repository."
  type        = string
  default     = null
}

variable "repository_base" {
  description = "For APT/YUM public repos, repository_base (e.g., 'DEBIAN', 'UBUNTU')."
  type        = string
  default     = null
}

variable "repository_path" {
  description = "For APT/YUM public repos, repository_path (e.g., 'debian/dists/buster')."
  type        = string
  default     = null
}
