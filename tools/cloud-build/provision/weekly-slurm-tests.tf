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

# Weekly Slurm tests running in daily_tests_project_id (hpc-toolkit-dev-2).
# These builds are in TO_SKIP of list_tests.py, so they get no daily or PR trigger.
locals {
  # build name => cron schedule
  weekly_slurm_tests = {
    "slurm-gcp-v6-resiliency" = "0 1 * * SAT"
    "slurm-gcp-v6-scale"      = "0 3 * * SAT"
  }
}

resource "google_cloudbuild_trigger" "weekly_slurm_test" {
  for_each        = local.weekly_slurm_tests
  name            = "WEEKLY-test-${each.key}"
  project         = var.daily_tests_project_id
  tags            = [local.notify_chat_tag]
  service_account = var.daily_tests_service_account

  git_file_source {
    path      = "tools/cloud-build/daily-tests/builds/${each.key}.yaml"
    revision  = local.ref_develop
    uri       = var.repo_uri
    repo_type = "GITHUB"
  }

  source_to_build {
    uri       = var.repo_uri
    ref       = local.ref_develop
    repo_type = "GITHUB"
  }
  # Following fields will be auto-set by CloudBuild after creation
  # Specify it explicitly to reduce discreppancy.
  ignored_files  = []
  included_files = []
  substitutions = {
    _TEST_PREFIX = "daily-"
  }
}

module "weekly_slurm_test_schedule" {
  source   = "./trigger-schedule"
  for_each = local.weekly_slurm_tests
  trigger  = google_cloudbuild_trigger.weekly_slurm_test[each.key]
  schedule = each.value
}
