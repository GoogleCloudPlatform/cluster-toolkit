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

# OFE test is specially configured to only run as a PR trigger and does not
# run on as a nightly build

variable "ofe_test_service_account" {
  description = "Optional custom IAM service account resource name (`projects/<project>/serviceAccounts/<email>`) for `PR-OFE-test`. When `null`, uses the project default Cloud Build service account (matching `PR-test-*`). Setting a custom service account requires configuring a `logsBucket` or `defaultLogsBucketBehavior` in `tools/cloud-build/daily-tests/builds/ofe-deployment.yaml`; see `provision/README.md`."
  type        = string
  default     = null

  validation {
    condition = var.ofe_test_service_account == null || (
      can(regex("^projects/([a-z][a-z0-9-]{4,28}[a-z0-9]|[0-9]+)/serviceAccounts/[a-z][a-z0-9-]{4,28}[a-z0-9]@[a-z][a-z0-9-]{4,28}[a-z0-9]\\.iam\\.gserviceaccount\\.com$", var.ofe_test_service_account)) &&
      !can(regex("(/serviceAccounts/service-[0-9]+@|@gcp-sa-)", var.ofe_test_service_account))
    )
    error_message = "ofe_test_service_account must be null or a custom IAM service account resource name (projects/<project>/serviceAccounts/<name>@<project>.iam.gserviceaccount.com); default and Google-managed service accounts are rejected."
  }
}

resource "google_cloudbuild_trigger" "pr_ofe_test" {
  name            = "PR-OFE-test"
  description     = "OFE test while submitting PR"
  service_account = var.ofe_test_service_account

  filename = "tools/cloud-build/daily-tests/builds/ofe-deployment.yaml"
  approval_config {
    approval_required = true
  }

  github {
    owner = "GoogleCloudPlatform"
    name  = "cluster-toolkit"
    pull_request {
      branch          = ".*"
      comment_control = "COMMENTS_ENABLED_FOR_EXTERNAL_CONTRIBUTORS_ONLY"
    }
  }

  # ONLY trigger when changes happen in this path
  included_files = [
    "community/front-end/ofe/**"
  ]
}
