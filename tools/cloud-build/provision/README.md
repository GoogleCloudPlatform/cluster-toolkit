# Provisioning Cloud Build Triggers

`provision` module creates CloudBuilds triggers and schedules.

Usage:

```sh
cd tools/cloud-build/provision
terraform init
terraform plan
terraform apply
```

When prompted for gcs bucket, use `<team name>-dev-automation`.\
When prompted for project, use integration test project.

## PR Checks Logs Bucket

Dedicated-SA PR check triggers that run without Secret Manager access or GCP
infrastructure provisioning write build logs to a dedicated GCS bucket
`gs://<PROJECT_ID>-pr-checks-logs` instead of the shared project Cloud Build
logs bucket:

- **Use `gs://<PROJECT_ID>-pr-checks-logs`:** `PR-validation`,
  `PR-Go-1-26-build-test`, `PR-ofe-venv` (which also post build logs inline to
  GitHub via `INCLUDE_BUILD_LOGS_WITH_STATUS`), `PR-skills-smoke-eval`, and
  `PR-test-skills-full-eval` (which keep build logs in Cloud Build / GCS
  without inlining them into GitHub status checks).
- **Keep on the default/privileged Cloud Build logs buckets:** `DAILY-*`,
  `WEEKLY-*`, `PR-test-*`, `PR-OFE-test`, and `PR-k8s-kind-e2e` (builds that
  access Secret Manager or provision/clean up GCP infrastructure, so
  unprivileged PR check service accounts cannot read or modify their logs).

Create the dedicated bucket before enabling `logsBucket` on PR check builds
(Cloud Build requires the bucket to exist without a retention policy):

```sh
PROJECT_ID="hpc-toolkit-dev"

gcloud storage buckets create "gs://${PROJECT_ID}-pr-checks-logs" \
  --project="${PROJECT_ID}" \
  --location="us-central1" \
  --uniform-bucket-level-access \
  --public-access-prevention
```

## PR Validation Service Account

`PR-validation`, `PR-Go-1-26-build-test`, and `PR-ofe-venv` (excluding
`PR-OFE-test` and `PR-test-*`) default to the dedicated least-privilege
service account `pr-validation-runner@<PROJECT_ID>.iam.gserviceaccount.com`
(override with `TF_VAR_pr_validation_service_account`). Before running
`terraform apply` on a project where this service account does not yet exist,
bootstrap it with:

```sh
PROJECT_ID="hpc-toolkit-dev"
SA_EMAIL="pr-validation-runner@${PROJECT_ID}.iam.gserviceaccount.com"

gcloud iam service-accounts create pr-validation-runner \
  --project="${PROJECT_ID}" \
  --display-name="PR Validation Least-Privilege Cloud Build Runner"

gcloud projects add-iam-policy-binding "${PROJECT_ID}" \
  --member="serviceAccount:${SA_EMAIL}" \
  --role="roles/logging.logWriter" \
  --condition=None

# Needed by PR-validation to pull the test-runner image.
gcloud artifacts repositories add-iam-policy-binding hpc-toolkit-repo \
  --project="${PROJECT_ID}" \
  --location="us-central1" \
  --member="serviceAccount:${SA_EMAIL}" \
  --role="roles/artifactregistry.reader"

for role in \
  roles/storage.objectUser \
  roles/storage.legacyBucketReader; do
  gcloud storage buckets add-iam-policy-binding "gs://${PROJECT_ID}-pr-checks-logs" \
    --member="serviceAccount:${SA_EMAIL}" \
    --role="${role}" \
    --condition=None
done
```

Operators running `terraform apply` to attach this service account to triggers
need `roles/iam.serviceAccountUser` on `${SA_EMAIL}`. For manual
`gcloud builds submit --service-account=...` tests, also grant
`roles/storage.objectViewer` and `roles/storage.legacyBucketReader` on
`gs://${PROJECT_ID}_cloudbuild`.

**Rollout order:** `PR-validation` and `PR-ofe-venv` read their `filename`
YAML from each PR branch (`branch = ".*"`). Ensure `gs://${PROJECT_ID}-pr-checks-logs`
exists and merge the YAML `logsBucket` updates first (and have open PRs and
release branches rebase/pick up the YAML update) before running
`terraform apply` to switch these triggers to the custom service account;
otherwise builds on branches without `logsBucket` will fail immediately.

## Skills Evaluation Service Account

`PR-skills-smoke-eval` and `PR-test-skills-full-eval` default to the dedicated
least-privilege service account
`skills-eval-runner@<PROJECT_ID>.iam.gserviceaccount.com` (override with
`TF_VAR_skills_eval_service_account`). Before running `terraform apply` on a
project where this service account does not yet exist, bootstrap it with:

```sh
PROJECT_ID="hpc-toolkit-dev"
SA_EMAIL="skills-eval-runner@${PROJECT_ID}.iam.gserviceaccount.com"

gcloud iam service-accounts create skills-eval-runner \
  --project="${PROJECT_ID}" \
  --display-name="Cluster Toolkit Skills Live Eval Runner"

for role in \
  roles/aiplatform.user \
  roles/compute.viewer \
  roles/serviceusage.serviceUsageViewer \
  roles/serviceusage.serviceUsageConsumer \
  roles/logging.logWriter; do
  gcloud projects add-iam-policy-binding "${PROJECT_ID}" \
    --member="serviceAccount:${SA_EMAIL}" \
    --role="${role}" \
    --condition=None
done

gcloud artifacts repositories add-iam-policy-binding hpc-toolkit-repo \
  --project="${PROJECT_ID}" \
  --location="us-central1" \
  --member="serviceAccount:${SA_EMAIL}" \
  --role="roles/artifactregistry.reader"

for bucket in \
  "gs://${PROJECT_ID}-pr-checks-logs" \
  "gs://${PROJECT_ID}-build-logs"; do
  for role in \
    roles/storage.objectUser \
    roles/storage.legacyBucketReader; do
    gcloud storage buckets add-iam-policy-binding "${bucket}" \
      --member="serviceAccount:${SA_EMAIL}" \
      --role="${role}" \
      --condition=None
  done
done
```

Operators running `terraform apply` need `roles/iam.serviceAccountUser` on
`${SA_EMAIL}`. For manual `gcloud builds submit --service-account=...` runs,
also grant `roles/storage.objectViewer` and `roles/storage.legacyBucketReader`
on `gs://${PROJECT_ID}_cloudbuild`. After migrating existing projects from the
shared `gs://${PROJECT_NUMBER}-global-cloudbuild-logs` bucket, revoke
`skills-eval-runner`'s IAM bindings on that shared bucket once open PRs rebase
onto the updated `pr-skills-live-eval.yaml`.

## Daily k8s kind E2E Service Account

`DAILY-k8s-kind-e2e` defaults to the dedicated least-privilege service account
`k8s-kind-e2e-runner@<DAILY_TESTS_PROJECT_ID>.iam.gserviceaccount.com` (override
with `TF_VAR_daily_k8s_kind_service_account`) so it stays decoupled from
`var.daily_tests_service_account` used by `DAILY-test-*`. Before running
`terraform apply` on a project where this service account does not yet exist,
bootstrap it with:

```sh
PROJECT_ID="<DAILY_TESTS_PROJECT_ID>"
PROJECT_NUMBER="$(gcloud projects describe "${PROJECT_ID}" --format='value(projectNumber)')"
SA_EMAIL="k8s-kind-e2e-runner@${PROJECT_ID}.iam.gserviceaccount.com"

gcloud iam service-accounts create k8s-kind-e2e-runner \
  --project="${PROJECT_ID}" \
  --display-name="Daily k8s kind E2E Cloud Build Runner"

for role in \
  roles/compute.instanceAdmin.v1 \
  roles/compute.osAdminLogin \
  roles/iap.tunnelResourceAccessor \
  roles/logging.logWriter; do
  gcloud projects add-iam-policy-binding "${PROJECT_ID}" \
    --member="serviceAccount:${SA_EMAIL}" \
    --role="${role}" \
    --condition=None
done

# REGIONAL_USER_OWNED_BUCKET log writes (for global triggers this is
# gs://${PROJECT_NUMBER}-global-cloudbuild-logs; if the bucket does not yet
# exist, grant roles/cloudbuild.builds.builder instead or create it first).
for role in \
  roles/storage.objectUser \
  roles/storage.legacyBucketReader; do
  gcloud storage buckets add-iam-policy-binding "gs://${PROJECT_NUMBER}-global-cloudbuild-logs" \
    --member="serviceAccount:${SA_EMAIL}" \
    --role="${role}" \
    --condition=None
done
```

Operators running `terraform apply` need `roles/iam.serviceAccountUser` on
`${SA_EMAIL}`. For manual `gcloud builds submit --service-account=...` runs,
also grant `roles/storage.objectViewer` and `roles/storage.legacyBucketReader`
on `gs://${PROJECT_ID}_cloudbuild`.

## OFE Integration Test Service Account

`PR-OFE-test` runs `tools/cloud-build/daily-tests/builds/ofe-deployment.yaml`
with manual approval enabled (`approval_required = true`, matching `PR-test-*`)
and omits `INCLUDE_BUILD_LOGS_WITH_STATUS`. `var.ofe_test_service_account`
keeps `default = null` (using the project default Cloud Build service account)
until a dedicated custom service account is provisioned and
`tools/cloud-build/daily-tests/builds/ofe-deployment.yaml` configures
`logsBucket` or `defaultLogsBucketBehavior`; once those prerequisites are in
place, a follow-up can default via `coalesce(...)` so plain `terraform apply`
does not revert to the default service account.

To run `PR-OFE-test` under a dedicated custom IAM service account, set
`TF_VAR_ofe_test_service_account="projects/<PROJECT_ID>/serviceAccounts/<SA_EMAIL>"`
after creating the service account and granting the roles required by OFE
deployment, `roles/secretmanager.secretAccessor` on the secrets in
`availableSecrets` in `ofe-deployment.yaml` (`gcluster-develop-release-bucket`
and `triage-*`), and either `roles/cloudbuild.builds.builder` or the minimal
set (`roles/logging.logWriter`, `roles/cloudbuild.builds.viewer` for
`check_running_build.sh`, repo-scoped `roles/artifactregistry.reader` on
`us-central1/hpc-toolkit-repo`, and logs-bucket write access). Operators
running `terraform apply` also need `roles/iam.serviceAccountUser` on the
custom service account.

**Rollout order:** `PR-OFE-test` matches `branch = ".*"` and loads
`tools/cloud-build/daily-tests/builds/ofe-deployment.yaml` from each PR head
commit. Merge the `logsBucket`/`defaultLogsBucketBehavior` update to `develop`
(and rebase open PRs) before applying a custom service account; otherwise
builds on branches without it will fail immediately.

## Hotfix Triggers

**Rollout order:** `HOTFIX-test-*` triggers in `hotfix-tests.tf` match
`pull_request { branch = "^main$" }` and load
`tools/cloud-build/daily-tests/builds/${each.key}.yaml` from each PR's head
commit. Merging the same-repo gating updates only to `develop` will not protect
PRs branched from an older `main` (or an active `release-candidate-*` branch)
that still carries the ungated `_TEST_PREFIX == "hotfix-"` check. Wait until
the gated build YAMLs are merged onto `main` (and picked up by any active
`release-candidate-*` branches) before running `terraform apply` on
`hotfix-tests.tf`.

<!-- BEGINNING OF PRE-COMMIT-TERRAFORM DOCS HOOK -->
## Requirements

| Name | Version |
| ---- | ------- |
| <a name="requirement_terraform"></a> [terraform](#requirement\_terraform) | >= 1.12.2 |
| <a name="requirement_external"></a> [external](#requirement\_external) | ~> 2.3.0 |
| <a name="requirement_google"></a> [google](#requirement\_google) | ~> 5.0 |

## Providers

| Name | Version |
| ---- | ------- |
| <a name="provider_external"></a> [external](#provider\_external) | ~> 2.3.0 |
| <a name="provider_google"></a> [google](#provider\_google) | ~> 5.0 |
| <a name="provider_terraform"></a> [terraform](#provider\_terraform) | n/a |

## Modules

| Name | Source | Version |
| ---- | ------ | ------- |
| <a name="module_daily_image_test_runner_schedule"></a> [daily\_image\_test\_runner\_schedule](#module\_daily\_image\_test\_runner\_schedule) | ./trigger-schedule | n/a |
| <a name="module_daily_k8s_kind_e2e_schedule"></a> [daily\_k8s\_kind\_e2e\_schedule](#module\_daily\_k8s\_kind\_e2e\_schedule) | ./trigger-schedule | n/a |
| <a name="module_daily_project_cleanup_filestore_schedule"></a> [daily\_project\_cleanup\_filestore\_schedule](#module\_daily\_project\_cleanup\_filestore\_schedule) | ./trigger-schedule | n/a |
| <a name="module_daily_project_cleanup_schedule"></a> [daily\_project\_cleanup\_schedule](#module\_daily\_project\_cleanup\_schedule) | ./trigger-schedule | n/a |
| <a name="module_daily_project_cleanup_slurm_schedule"></a> [daily\_project\_cleanup\_slurm\_schedule](#module\_daily\_project\_cleanup\_slurm\_schedule) | ./trigger-schedule | n/a |
| <a name="module_daily_test_schedule"></a> [daily\_test\_schedule](#module\_daily\_test\_schedule) | ./trigger-schedule | n/a |
| <a name="module_daily_test_schedule_exceptions"></a> [daily\_test\_schedule\_exceptions](#module\_daily\_test\_schedule\_exceptions) | ./trigger-schedule | n/a |
| <a name="module_weekly_build_dependency_check_schedule"></a> [weekly\_build\_dependency\_check\_schedule](#module\_weekly\_build\_dependency\_check\_schedule) | ./trigger-schedule | n/a |

## Resources

| Name | Type |
| ---- | ---- |
| [google_cloudbuild_trigger.daily_k8s_kind_e2e](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloudbuild_trigger) | resource |
| [google_cloudbuild_trigger.daily_project_cleanup](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloudbuild_trigger) | resource |
| [google_cloudbuild_trigger.daily_project_cleanup_filestore](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloudbuild_trigger) | resource |
| [google_cloudbuild_trigger.daily_project_cleanup_slurm](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloudbuild_trigger) | resource |
| [google_cloudbuild_trigger.daily_test](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloudbuild_trigger) | resource |
| [google_cloudbuild_trigger.daily_test_exceptions](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloudbuild_trigger) | resource |
| [google_cloudbuild_trigger.hotfix_test](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloudbuild_trigger) | resource |
| [google_cloudbuild_trigger.image_build_test_runner](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloudbuild_trigger) | resource |
| [google_cloudbuild_trigger.pr_go_build_test](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloudbuild_trigger) | resource |
| [google_cloudbuild_trigger.pr_k8s_kind_e2e](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloudbuild_trigger) | resource |
| [google_cloudbuild_trigger.pr_ofe_test](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloudbuild_trigger) | resource |
| [google_cloudbuild_trigger.pr_ofe_venv](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloudbuild_trigger) | resource |
| [google_cloudbuild_trigger.pr_skills_smoke_eval](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloudbuild_trigger) | resource |
| [google_cloudbuild_trigger.pr_test](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloudbuild_trigger) | resource |
| [google_cloudbuild_trigger.pr_test_skills_full_eval](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloudbuild_trigger) | resource |
| [google_cloudbuild_trigger.pr_validation](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloudbuild_trigger) | resource |
| [google_cloudbuild_trigger.weekly_build_dependency_check](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloudbuild_trigger) | resource |
| [google_cloudbuild_trigger.zebug_fast_build_failure](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloudbuild_trigger) | resource |
| [google_cloudbuild_trigger.zebug_fast_build_success](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/cloudbuild_trigger) | resource |
| [google_compute_reservation.c2standard60_us_west4_c](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/compute_reservation) | resource |
| [google_compute_reservation.n1standard8_with_tesla_t4_europe_west1_d](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/compute_reservation) | resource |
| [terraform_data.apply_kueue_locks](https://registry.terraform.io/providers/hashicorp/terraform/latest/docs/resources/data) | resource |
| [external_external.list_tests_midnight](https://registry.terraform.io/providers/hashicorp/external/latest/docs/data-sources/external) | data source |

## Inputs

| Name | Description | Type | Default | Required |
| ---- | ----------- | ---- | ------- | :------: |
| <a name="input_daily_k8s_kind_service_account"></a> [daily\_k8s\_kind\_service\_account](#input\_daily\_k8s\_kind\_service\_account) | Dedicated least-privilege service account resource name (`projects/<project>/serviceAccounts/<email>`) for `DAILY-k8s-kind-e2e` in `var.daily_tests_project_id` (defaults to `projects/<daily_tests_project_id>/serviceAccounts/k8s-kind-e2e-runner@<daily_tests_project_id>.iam.gserviceaccount.com` when null; requires project-level `roles/compute.instanceAdmin.v1`, `roles/compute.osAdminLogin`, `roles/iap.tunnelResourceAccessor`, and `roles/logging.logWriter`, plus write access to the regional logs bucket or `roles/cloudbuild.builds.builder`; see `provision/README.md`). | `string` | `null` | no |
| <a name="input_daily_tests_dev_exceptions"></a> [daily\_tests\_dev\_exceptions](#input\_daily\_tests\_dev\_exceptions) | List of daily tests that must run in hpc-toolkit-dev in addition to hpc-toolkit-dev-2 (e.g. due to hardware reservations or quota constraints) | `set(string)` | <pre>[<br/>  "gke-g4-confidential",<br/>  "gke-tpu-7x"<br/>]</pre> | no |
| <a name="input_daily_tests_project_id"></a> [daily\_tests\_project\_id](#input\_daily\_tests\_project\_id) | The GCP project for daily tests | `string` | `"hpc-toolkit-dev-2"` | no |
| <a name="input_daily_tests_service_account"></a> [daily\_tests\_service\_account](#input\_daily\_tests\_service\_account) | The service account to run daily tests under. If null, the default Cloud Build service account is used. For projects enforcing BYOSA (like hpc-toolkit-dev-2), you must set this via environment variable, e.g. export TF\_VAR\_daily\_tests\_service\_account="projects/..." | `string` | `null` | no |
| <a name="input_ofe_test_service_account"></a> [ofe\_test\_service\_account](#input\_ofe\_test\_service\_account) | Optional custom IAM service account resource name (`projects/<project>/serviceAccounts/<email>`) for `PR-OFE-test`. When `null`, uses the project default Cloud Build service account (matching `PR-test-*`). Setting a custom service account requires configuring a `logsBucket` or `defaultLogsBucketBehavior` in `tools/cloud-build/daily-tests/builds/ofe-deployment.yaml`; see `provision/README.md`. | `string` | `null` | no |
| <a name="input_pr_validation_service_account"></a> [pr\_validation\_service\_account](#input\_pr\_validation\_service\_account) | Dedicated least-privilege service account resource name (`projects/<project>/serviceAccounts/<email>`) for the PR validation triggers (`PR-validation`, `PR-Go-1-26-build-test`, and `PR-ofe-venv`; excludes `PR-OFE-test` and `PR-test-*`). Defaults to `projects/<project_id>/serviceAccounts/pr-validation-runner@<project_id>.iam.gserviceaccount.com` when null. Requires project-level `roles/logging.logWriter`, repo-scoped `roles/artifactregistry.reader` on `us-central1/hpc-toolkit-repo` (needed by `PR-validation`), and bucket-scoped `roles/storage.objectUser` plus `roles/storage.legacyBucketReader` on `gs://<project_id>-pr-checks-logs`; see `provision/README.md`. | `string` | `null` | no |
| <a name="input_project_id"></a> [project\_id](#input\_project\_id) | GCP project ID | `string` | `"hpc-toolkit-dev"` | no |
| <a name="input_region"></a> [region](#input\_region) | GCP region | `string` | `"us-central1"` | no |
| <a name="input_repo_uri"></a> [repo\_uri](#input\_repo\_uri) | URI of GitHub repo | `string` | `"https://github.com/GoogleCloudPlatform/cluster-toolkit"` | no |
| <a name="input_skills_eval_service_account"></a> [skills\_eval\_service\_account](#input\_skills\_eval\_service\_account) | Dedicated least-privilege service account resource name (`projects/<project>/serviceAccounts/<email>`) for live agent skill evaluation triggers (defaults to `projects/<project_id>/serviceAccounts/skills-eval-runner@<project_id>.iam.gserviceaccount.com` when null; requires project-level `roles/aiplatform.user`, `roles/compute.viewer`, `roles/serviceusage.serviceUsageViewer`, `roles/serviceusage.serviceUsageConsumer`, `roles/logging.logWriter`, repo-scoped `roles/artifactregistry.reader` on `us-central1/hpc-toolkit-repo`, and bucket-scoped `roles/storage.objectUser` plus `roles/storage.legacyBucketReader` on `gs://<project_id>-pr-checks-logs` and `gs://<project_id>-build-logs`; see `provision/README.md`). | `string` | `null` | no |
| <a name="input_zone"></a> [zone](#input\_zone) | GCP zone | `string` | `"us-central1-c"` | no |

## Outputs

No outputs.
<!-- END OF PRE-COMMIT-TERRAFORM DOCS HOOK -->
