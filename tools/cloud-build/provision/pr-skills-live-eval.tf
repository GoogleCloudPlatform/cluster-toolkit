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

variable "skills_eval_service_account" {
  description = "Dedicated least-privilege service account resource name (`projects/<project>/serviceAccounts/<email>`) for agent skill evaluation and semantic safety audit triggers (defaults to `projects/<project_id>/serviceAccounts/skills-eval-runner@<project_id>.iam.gserviceaccount.com` when null; requires project-level `roles/aiplatform.user`, `roles/compute.viewer`, `roles/serviceusage.serviceUsageViewer`, `roles/serviceusage.serviceUsageConsumer`, `roles/logging.logWriter`, repo-scoped `roles/artifactregistry.reader` on `us-central1/hpc-toolkit-repo`, and bucket-scoped `roles/storage.objectUser` plus `roles/storage.legacyBucketReader` on `gs://<project_id>-pr-checks-logs` and `gs://<project_id>-build-logs`; see `provision/README.md`)."
  type        = string
  default     = null

  validation {
    condition = var.skills_eval_service_account == null || (
      can(regex("^projects/([a-z][a-z0-9-]{4,28}[a-z0-9]|[0-9]+)/serviceAccounts/[a-z][a-z0-9-]{4,28}[a-z0-9]@[a-z][a-z0-9-]{4,28}[a-z0-9]\\.iam\\.gserviceaccount\\.com$", var.skills_eval_service_account)) &&
      !can(regex("(/serviceAccounts/service-[0-9]+@|@gcp-sa-)", var.skills_eval_service_account))
    )
    error_message = "skills_eval_service_account must be null or a custom IAM service account resource name (projects/<project>/serviceAccounts/<name>@<project>.iam.gserviceaccount.com); default and Google-managed service accounts are rejected."
  }
}

locals {
  skills_eval_service_account = coalesce(
    var.skills_eval_service_account,
    "projects/${var.project_id}/serviceAccounts/skills-eval-runner@${var.project_id}.iam.gserviceaccount.com",
  )
  skills_eval_included_files = [
    "AGENTS.md",
    "CLAUDE.md",
    "GEMINI.md",
    "docs/migration/xpk_to_clustertoolkit.md",
    "pkg/catalog/**",
    "skills/**",
    "tools/catalog-gen/**",
    "tools/run_eval.py",
    "tools/skills_eval/**",
    "tools/tests/skills_eval/**",
    "tools/validate_readme_snippets.py",
    "tools/cloud-build/pr-skills-live-eval.yaml",
    "tools/cloud-build/images/test-runner/**",
    "tools/cloud-build/provision/pr-skills-live-eval.tf",
  ]
  skills_eval_ignored_files = [
    "skills/README.md",
    "skills/cluster-blueprint-assistant/references/catalog.yaml",
    "tools/skills_eval/README.md",
    "tools/cloud-build/provision/README.md",
  ]
  skills_safety_audit_included_files = [
    "AGENTS.md",
    "CLAUDE.md",
    "GEMINI.md",
    "skills/**",
    "community/skills/**",
    "tools/run_eval.py",
    "tools/skills_eval/**",
    "tools/cloud-build/provision/pr-skills-live-eval.tf",
  ]
  skills_safety_audit_ignored_files = [
    "skills/cluster-blueprint-assistant/references/catalog.yaml",
    "skills/README.md",
    "community/skills/README.md",
    "tools/skills_eval/README.md",
    "tools/cloud-build/provision/README.md",
  ]
}

resource "google_cloudbuild_trigger" "pr_skills_smoke_eval" {
  name            = "PR-skills-smoke-eval"
  description     = "Run offline and live smoke evaluation on modified skills and evaluation runner changes"
  service_account = local.skills_eval_service_account

  filename = "tools/cloud-build/pr-skills-live-eval.yaml"

  github {
    owner = "GoogleCloudPlatform"
    name  = "cluster-toolkit"
    pull_request {
      branch          = ".*"
      comment_control = "COMMENTS_ENABLED_FOR_EXTERNAL_CONTRIBUTORS_ONLY"
    }
  }

  included_files = local.skills_eval_included_files
  ignored_files  = local.skills_eval_ignored_files

  substitutions = {
    _EVAL_CASES       = "smoke"
    _EVAL_CONCURRENCY = "4"
    _SKILL_SCOPE      = "core"
  }

  include_build_logs = "INCLUDE_BUILD_LOGS_WITH_STATUS"
}

resource "google_cloudbuild_trigger" "pr_test_skills_full_eval" {
  name            = "PR-test-skills-full-eval"
  description     = "Run the full live agent skills evaluation suite on demand against a PR"
  service_account = local.skills_eval_service_account

  filename = "tools/cloud-build/pr-skills-live-eval.yaml"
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

  included_files = concat(local.skills_eval_included_files, ["cmd/**", "pkg/**"])
  ignored_files  = local.skills_eval_ignored_files

  substitutions = {
    _EVAL_CASES       = "all"
    _EVAL_CONCURRENCY = "4"
    _SKILL_SCOPE      = "core"
  }

  include_build_logs = "INCLUDE_BUILD_LOGS_WITH_STATUS"
}

resource "google_cloudbuild_trigger" "pr_skills_safety_audit" {
  name            = "PR-skills-safety-audit"
  description     = "Run stateless Vertex AI semantic safety audit on modified core and community skills using trusted base-ref auditor code"
  service_account = local.skills_eval_service_account

  build {
    # Required for custom service accounts and GitHub inline check logs.
    logs_bucket = "gs://${var.project_id}-pr-checks-logs"
    timeout     = "900s"

    substitutions = {
      _TRUSTED_BRANCH    = "develop"
      _AUDIT_MODEL       = "gemini-3.1-pro-preview"
      _AUDIT_LOCATION    = "global"
      _AUDIT_CONCURRENCY = "4"
    }

    options {
      machine_type        = "N1_HIGHCPU_8"
      substitution_option = "ALLOW_LOOSE"
    }

    step {
      id   = "skills-semantic-audit"
      name = "us-central1-docker.pkg.dev/${var.project_id}/hpc-toolkit-repo/test-runner:latest"
      env = [
        "PROJECT_ID=$PROJECT_ID",
        "COMMIT_SHA=$COMMIT_SHA",
        "_BASE_BRANCH=$_BASE_BRANCH",
        "_TRUSTED_BRANCH=$_TRUSTED_BRANCH",
        "_AUDIT_MODEL=$_AUDIT_MODEL",
        "_AUDIT_LOCATION=$_AUDIT_LOCATION",
        "_AUDIT_CONCURRENCY=$_AUDIT_CONCURRENCY",
      ]
      script = <<-EOT
        #!/usr/bin/env bash
        set -euo pipefail
        cd /workspace
        if [ ! -d .git ]; then
          echo "[ERROR] /workspace is not a git checkout; failing closed." >&2
          exit 1
        fi
        CANONICAL_REPO="https://github.com/GoogleCloudPlatform/cluster-toolkit.git"
        git remote get-url origin >/dev/null 2>&1 || git remote add origin "$${CANONICAL_REPO}"
        TRUSTED_BRANCH="$${_TRUSTED_BRANCH:-develop}"
        TRUSTED_BRANCH="$${TRUSTED_BRANCH#origin/}"
        TARGET_BASE="$${_BASE_BRANCH:-$${TRUSTED_BRANCH}}"
        TARGET_BASE="$${TARGET_BASE#origin/}"
        HEAD_SHA="$${COMMIT_SHA:-$(git rev-parse HEAD)}"
        if [ -f .git/shallow ]; then
          git fetch --unshallow --no-tags origin "$${HEAD_SHA}"
        fi
        git remote set-url origin "$${CANONICAL_REPO}"
        git for-each-ref --format='delete %(refname)' refs/ctk-canonical | git update-ref --stdin
        git fetch --no-tags origin \
          "+refs/heads/$${TRUSTED_BRANCH}:refs/ctk-canonical/trusted"
        BASE_REF="refs/ctk-canonical/trusted"
        if [ "$${TARGET_BASE}" != "$${TRUSTED_BRANCH}" ]; then
          git fetch --no-tags origin \
            "+refs/heads/$${TARGET_BASE}:refs/ctk-canonical/base"
          BASE_REF="refs/ctk-canonical/base"
        fi
        rm -rf /tmp/trusted-audit
        mkdir -p /tmp/trusted-audit
        git archive --format=tar "refs/ctk-canonical/trusted" \
          -- tools/run_eval.py tools/skills_eval \
          | tar -xf - -C /tmp/trusted-audit
        cd /tmp/trusted-audit
        PYTHONPATH=/tmp/trusted-audit python3 -u /tmp/trusted-audit/tools/run_eval.py \
          --repo-root /workspace \
          --changed-from "$${BASE_REF}" \
          --semantic-audit-only \
          --project "$PROJECT_ID" \
          --concurrency "$${_AUDIT_CONCURRENCY:-4}" \
          --audit-model "$${_AUDIT_MODEL}" \
          --audit-location "$${_AUDIT_LOCATION}"
      EOT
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

  included_files     = local.skills_safety_audit_included_files
  ignored_files      = local.skills_safety_audit_ignored_files
  include_build_logs = "INCLUDE_BUILD_LOGS_WITH_STATUS"
}

resource "google_cloudbuild_trigger" "pr_community_skills_live_eval" {
  name            = "PR-community-skills-live-eval"
  description     = "Run approval-gated live evaluation on directly modified community skills"
  service_account = local.skills_eval_service_account

  filename = "tools/cloud-build/pr-skills-live-eval.yaml"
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

  included_files = ["community/skills/**"]
  ignored_files  = ["community/skills/README.md"]

  substitutions = {
    _EVAL_CASES       = "all"
    _EVAL_CONCURRENCY = "4"
    _SKILL_SCOPE      = "community"
  }

  include_build_logs = "INCLUDE_BUILD_LOGS_WITH_STATUS"
}
