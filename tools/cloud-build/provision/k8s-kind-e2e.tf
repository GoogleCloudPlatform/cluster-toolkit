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

# Runs the hermetic kind Kubernetes integration test on an ephemeral,
# credential-free Ubuntu 24.04 GCE VM. The orchestrator script is embedded at
# terraform apply time via file() so PR branches cannot alter what runs on the
# Cloud Build worker, while PR code only executes on the --no-service-account VM.
resource "google_cloudbuild_trigger" "pr_k8s_kind_e2e" {
  name        = "PR-k8s-kind-e2e"
  description = "Runs the hermetic kind Kubernetes integration test for gcluster job on an ephemeral GCE VM"

  build {
    timeout = "1800s"
    step {
      id     = "kind-on-gce-vm"
      name   = "gcr.io/cloud-builders/gcloud"
      script = file("${path.module}/../../k8s-kind-test/gce-run.sh")
      env = [
        "PROJECT_ID=$PROJECT_ID",
        "BUILD_ID=$BUILD_ID",
      ]
    }
  }

  github {
    owner = "GoogleCloudPlatform"
    name  = "cluster-toolkit"
    pull_request {
      branch          = ".*"
      comment_control = "COMMENTS_ENABLED_FOR_EXTERNAL_CONTRIBUTORS_ONLY"
    }
  }

  # Cover every input that `make` compiles into ./gcluster, plus the harness and CI config.
  included_files = [
    "cmd/**",
    "pkg/**",
    "gcluster.go",
    "go.mod",
    "go.sum",
    "Makefile",
    "tools/k8s-kind-test/**",
    "tools/cloud-build/k8s-kind-e2e.yaml",
    "tools/cloud-build/provision/k8s-kind-e2e.tf",
  ]

  ignored_files = [
    "tools/k8s-kind-test/README.md",
  ]

  include_build_logs = "INCLUDE_BUILD_LOGS_WITH_STATUS"
}

resource "google_cloudbuild_trigger" "daily_k8s_kind_e2e" {
  name        = "DAILY-k8s-kind-e2e"
  project     = var.daily_tests_project_id
  description = "Runs the hermetic kind Kubernetes integration test for gcluster job against develop daily"
  tags        = [local.notify_chat_tag]
  # For projects with BYOSA enforced, export TF_VAR_daily_tests_service_account
  # using a service account with compute.instanceAdmin.v1, compute.osAdminLogin, and iap.tunnelResourceAccessor.
  service_account = var.daily_tests_service_account

  git_file_source {
    path      = "tools/cloud-build/k8s-kind-e2e.yaml"
    revision  = local.ref_develop
    uri       = var.repo_uri
    repo_type = "GITHUB"
  }

  source_to_build {
    uri       = var.repo_uri
    ref       = local.ref_develop
    repo_type = "GITHUB"
  }
}

module "daily_k8s_kind_e2e_schedule" {
  source   = "./trigger-schedule"
  trigger  = google_cloudbuild_trigger.daily_k8s_kind_e2e
  schedule = "0 1 * * *" # every day at 01:00 (Asia/Kolkata, trigger-schedule default)
}
