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

locals {
  # This label allows for billing report tracking based on module.
  labels = merge(var.labels, { ghpc_module = "artifact-registry", ghpc_role = "container" })
}

locals {
  # Auto (i.e., empty) vs user-managed replication
  auto = length(var.user_managed_replication) == 0 ? true : false

  # Determine name of the artifact registry repository
  # 1. Lowercase first, then collapse sequences of non-alphanumeric chars into a single hyphen
  raw_dep_slug = replace(lower(var.deployment_name), "/[^a-z0-9]+/", "-")

  # 2. Strip edge hyphens, slice to 55 chars, and strip any trailing hyphen introduced by slicing
  clean_dep_name = trimsuffix(substr(trim(local.raw_dep_slug, "-"), 0, 55), "-")

  # 3. Assemble: always starts with 'ar-', ends with '[0-9a-f]', length <= 63, preserves uniqueness
  default_repo_name = (
    local.clean_dep_name != ""
    ? "ar-${local.clean_dep_name}-${random_id.resource_name_suffix.hex}"
    : "ar-${random_id.resource_name_suffix.hex}"
  )

  repository_name = var.repository_name != null ? var.repository_name : local.default_repo_name

  repo_url = (
    contains(["APT", "YUM"], upper(var.format)) ?
    "${var.region}-${lower(var.format)}.pkg.dev/projects/${var.project_id}/${google_artifact_registry_repository.artifact_registry.repository_id}" :
    "${var.region}-${lower(var.format)}.pkg.dev/${var.project_id}/${google_artifact_registry_repository.artifact_registry.repository_id}"
  )

  # The secret name is derived from the repository name
  # with a suffix like "-secret".
  derived_secret_name = format("%s-secret", local.repository_name)

  create_repo_password_secret = var.use_upstream_credentials && (
    var.create_repo_password_secret != null
    ? var.create_repo_password_secret
    : var.repo_password_secret_version == null
  )

  grant_secret_accessor = var.use_upstream_credentials && (
    var.grant_secret_accessor != null ? var.grant_secret_accessor : local.create_repo_password_secret
  )

  repo_password_secret_id = (
    var.repo_password_secret_version != null
    ? replace(var.repo_password_secret_version, "/\\/versions\\/[^\\/]+$/", "")
    : one(google_secret_manager_secret.repo_password_secret[*].id)
  )
}

##############################
# PASSWORD / SECRET 
##############################

# Only create a random password if user didn't supply one
resource "random_password" "repo_password" {
  count            = local.create_repo_password_secret && var.repo_password == null ? 1 : 0
  length           = 24
  special          = true
  override_special = "_-#=."
}

resource "google_secret_manager_secret" "repo_password_secret" {
  count   = local.create_repo_password_secret ? 1 : 0
  project = var.project_id

  # Derive the secret ID from the repository name
  secret_id = local.derived_secret_name

  labels = local.labels

  replication {
    dynamic "auto" {
      for_each = local.auto ? [1] : []
      content {}
    }
    dynamic "user_managed" {
      for_each = local.auto ? [] : [1]
      content {
        dynamic "replicas" {
          for_each = var.user_managed_replication
          content {
            location = replicas.value.location
            dynamic "customer_managed_encryption" {
              for_each = replicas.value.kms_key_name != null ? [replicas.value.kms_key_name] : []
              content {
                kms_key_name = customer_managed_encryption.value
              }
            }
          }
        }
      }
    }
  }
}

resource "google_secret_manager_secret_version" "repo_password_secret_version" {
  count  = local.create_repo_password_secret ? 1 : 0
  secret = google_secret_manager_secret.repo_password_secret[0].id

  # If user provided a password, use it. Otherwise use the random password.
  secret_data = var.repo_password != null ? var.repo_password : random_password.repo_password[0].result
}

##############################
# IAM BINDINGS
##############################

resource "google_project_service_identity" "artifact_registry" {
  count = local.grant_secret_accessor ? 1 : 0

  provider = google-beta
  project  = var.project_id
  service  = "artifactregistry.googleapis.com"
}

resource "google_secret_manager_secret_iam_member" "artifact_registry_secret_accessor" {
  count = local.grant_secret_accessor ? 1 : 0

  secret_id = local.repo_password_secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_project_service_identity.artifact_registry[0].email}"
}

##############################
# ARTIFACT REGISTRY
##############################

resource "random_id" "resource_name_suffix" {
  byte_length = 2
}

resource "google_artifact_registry_repository" "artifact_registry" {
  project       = var.project_id
  location      = var.region
  format        = var.format
  mode          = var.repo_mode
  description   = var.deployment_name
  labels        = local.labels
  repository_id = local.repository_name
  kms_key_name  = var.repository_kms_key_name

  # Only create remote_repository_config if REMOTE_REPOSITORY
  dynamic "remote_repository_config" {
    for_each = var.repo_mode == "REMOTE_REPOSITORY" ? [1] : []
    content {
      description = "Pull-through cache"

      dynamic "docker_repository" {
        for_each = var.format == "DOCKER" && var.repo_public_repository != null ? [1] : []
        content {
          public_repository = var.repo_public_repository
        }
      }

      dynamic "docker_repository" {
        for_each = var.format == "DOCKER" && var.repo_public_repository == null && var.repo_mirror_url != null ? [1] : []
        content {
          custom_repository {
            uri = var.repo_mirror_url
          }
        }
      }

      dynamic "maven_repository" {
        for_each = var.format == "MAVEN" && var.repo_public_repository != null ? [1] : []
        content {
          public_repository = var.repo_public_repository
        }
      }

      dynamic "maven_repository" {
        for_each = var.format == "MAVEN" && var.repo_public_repository == null && var.repo_mirror_url != null ? [1] : []
        content {
          custom_repository {
            uri = var.repo_mirror_url
          }
        }
      }

      dynamic "npm_repository" {
        for_each = var.format == "NPM" && var.repo_public_repository != null ? [1] : []
        content {
          public_repository = var.repo_public_repository
        }
      }

      dynamic "npm_repository" {
        for_each = var.format == "NPM" && var.repo_public_repository == null && var.repo_mirror_url != null ? [1] : []
        content {
          custom_repository {
            uri = var.repo_mirror_url
          }
        }
      }

      dynamic "python_repository" {
        for_each = var.format == "PYTHON" && var.repo_public_repository != null ? [1] : []
        content {
          public_repository = var.repo_public_repository
        }
      }

      dynamic "python_repository" {
        for_each = var.format == "PYTHON" && var.repo_public_repository == null && var.repo_mirror_url != null ? [1] : []
        content {
          custom_repository {
            uri = var.repo_mirror_url
          }
        }
      }

      dynamic "apt_repository" {
        for_each = var.format == "APT" && var.repo_public_repository != null ? [1] : []
        content {
          public_repository {
            repository_base = var.repository_base
            repository_path = var.repository_path
          }
        }
      }

      dynamic "apt_repository" {
        for_each = var.format == "APT" && var.repo_public_repository == null && var.repo_mirror_url != null ? [1] : []
        content {
          custom_repository {
            uri = var.repo_mirror_url
          }
        }
      }

      dynamic "yum_repository" {
        for_each = var.format == "YUM" && var.repo_public_repository != null ? [1] : []
        content {
          public_repository {
            repository_base = var.repository_base
            repository_path = var.repository_path
          }
        }
      }

      dynamic "yum_repository" {
        for_each = var.format == "YUM" && var.repo_public_repository == null && var.repo_mirror_url != null ? [1] : []
        content {
          custom_repository {
            uri = var.repo_mirror_url
          }
        }
      }

      dynamic "common_repository" {
        for_each = var.format == "COMMON" ? [1] : []
        content {
          uri = var.repo_mirror_url
        }
      }

      # Only enable upstream credentials if user wants it
      dynamic "upstream_credentials" {
        for_each = var.use_upstream_credentials ? [1] : []
        content {
          username_password_credentials {
            username = var.repo_username
            password_secret_version = (
              var.repo_password_secret_version != null
              ? var.repo_password_secret_version
              : one(google_secret_manager_secret_version.repo_password_secret_version[*].name)
            )
          }
        }
      }
    }
  }

  depends_on = [
    google_secret_manager_secret.repo_password_secret,
    google_secret_manager_secret_version.repo_password_secret_version,
    google_secret_manager_secret_iam_member.artifact_registry_secret_accessor,
  ]
}
