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

terraform {
  backend "gcs" {
    prefix = "dev-infra-tf/state"
  }
}

locals {
  ref_main        = "refs/heads/main"
  ref_develop     = "refs/heads/develop"
  notify_chat_tag = "notify_chat_on_failure"
  pr_validation_service_account = coalesce(
    var.pr_validation_service_account,
    "projects/${var.project_id}/serviceAccounts/pr-validation-runner@${var.project_id}.iam.gserviceaccount.com",
  )
}
