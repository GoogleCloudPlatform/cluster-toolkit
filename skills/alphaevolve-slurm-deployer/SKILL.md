---
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

name: alphaevolve-slurm-deployer
description: >
  Deploy, validate, smoke-test, monitor, and tear down AlphaEvolve experiments
  on private Slurm v6 clusters with gcluster, alpha-evolve-slurm.yaml,
  Apptainer, and slurmrestd. Use for UBLA checks, Slurm hardware sizing, IAP
  SSH controller runs, artifact resets, or ae-slm-* teardown.
compatibility: "Requires gcluster (>=v1.108.0), gcloud, curl, and Python 3 with Cluster Toolkit and GoogleCloudPlatform/hpc-solutions."
metadata:
  author: GoogleCloudPlatform
  status: experimental
  domain: alphaevolve
allowed-tools: Bash(gcluster --version) Bash(gcluster explain:*) Bash(gcluster expand:*) Bash(gcloud services list:*) Bash(gcloud storage ls:*) Bash(gcloud storage buckets describe:*) Bash(gcloud artifacts repositories describe:*) Bash(gcloud iam service-accounts list:*) Bash(gcloud pubsub topics describe:*) Bash(gcloud colab:*) Bash(gcloud compute project-info describe:*) Bash(gcloud compute instances list:*)
allowed_read_only_commands:
  - "gcluster --version"
  - "gcluster explain"
  - "gcluster expand"
  - "gcloud services list"
  - "gcloud storage ls"
  - "gcloud storage buckets describe"
  - "gcloud artifacts repositories describe"
  - "gcloud iam service-accounts list"
  - "gcloud pubsub topics describe"
  - "gcloud colab runtime-templates list"
  - "gcloud colab runtimes list"
  - "gcloud compute project-info describe"
  - "gcloud compute instances list"
---

# AlphaEvolve Slurm Deployer

> [!WARNING]
> This skill is experimental. Read-only inspection commands (`gcloud` describe/list, `gcluster explain`/`expand`, `sinfo`/`squeue`/`sacct`) may run directly; always halt with a `[PROPOSED REMEDIATION PLAN]` and wait for explicit user confirmation before running `gcluster deploy`, `gcluster destroy`, `gcloud storage buckets create/update`, `gcloud storage rm`, `sbatch`, or `scancel`.

Guide users through deploying, validating, running, monitoring, cleaning up, and tearing down AlphaEvolve experiments on dedicated private Cluster Toolkit Slurm v6 clusters (`community/examples/alphaevolve/alpha-evolve-slurm.yaml`, requiring `gcluster` `v1.108.0` or later) alongside shared base infrastructure (`alpha-evolve-infra.yaml`).

This skill mirrors the six-phase workflow of `alphaevolve-experiment-deployer` (`skills/alphaevolve-experiment-deployer/SKILL.md`) with Slurm-specific steps (`alpha-evolve-slurm.yaml`, Apptainer, `slurmrestd`, and IAP SSH submission). General Slurm cluster troubleshooting (failed resource provisioning, unresponsive nodes, or scheduler tuning) is outside the scope of this skill.

## Safety & Confirmation Protocol

* **Safe Read-Only Commands**: Inspecting GCP base infrastructure, UBLA bucket settings, Project Metadata, GCS `.env` files (parsed via allowlist without shell `source`), `sinfo`/`squeue`/`sacct` over IAP SSH, and listing `../deployment/` execute freely.
* **Mutating & Billable Actions (Confirmation Strictly Required)**: Before executing `gcluster deploy`, `gcluster destroy`, `gcloud storage buckets create`, `gcloud storage buckets update --uniform-bucket-level-access`, `gcloud storage rm`, `sbatch`, or `scancel`, always present a structured plan and wait for explicit user confirmation:

```markdown
[PROPOSED REMEDIATION PLAN]
- Target Resource: <project_id>/<deployment_cluster_or_bucket>
- Root Cause Identified: <deployment_ubla_submission_cleanup_or_teardown_intent>
- Proposed Action / Command: <exact_command_to_execute>
- Blast Radius: <provisioned_or_destroyed_resources_and_billing_impact>
- Confirmation Required: Reply 'yes' to proceed.
```

## Repository & Directory Layout (`cluster-toolkit` + `hpc-solutions`)

Run every `gcluster deploy` and `gcluster destroy` command from `<cluster-toolkit-root>/community/examples/alphaevolve/`:

1. **Cluster Toolkit (`GoogleCloudPlatform/cluster-toolkit`)**:
   * **`community/examples/alphaevolve/`**:
     * `alpha-evolve-deployment.yaml` (shared global environment variables)
     * `alpha-evolve-infra.yaml` (Stage 1 shared base infrastructure reused by both Cloud Batch and Slurm)
     * `alpha-evolve-slurm.yaml` (Stage 2 standalone Slurm v6 cluster + experiment blueprint managed by this skill)
     * `alpha-evolve-experiment.yaml` (alternative Stage 2 Cloud Batch blueprint managed by `alphaevolve-experiment-deployer`)
     * `build/cloud-build.yaml.tfpl` (Cloud Build container build template; packages `eval-slurm.sh` into `/app/` inside the controller image)
     * `community/examples/alphaevolve/scripts/controller-slurm.sh` (host batch wrapper staged to `/opt/alphaevolve/controller-slurm.sh` on the login node; runs the containerized controller under Apptainer on `aectrl`, caches digest-keyed SIFs under `~/.ae_images/`, and mints/refreshes a host Slurm JWT via `scontrol token` with default `7200s` lifespan / `3600s` refresh, bind-mounted read-only at `/run/alphaevolve:ro`)
     * `community/examples/alphaevolve/scripts/epilog_pubsub.sh` (Slurm compute-node epilog reading authoritative routing keys from root-owned `/etc/alphaevolve/slurm_epilog.env`)
   * **Companion skills (`skills/`)**: `alphaevolve-experiment-creator` (`skills/alphaevolve-experiment-creator/SKILL.md`, authoring and offline Docker dry-runs) and `alphaevolve-experiment-deployer` (`skills/alphaevolve-experiment-deployer/SKILL.md`, Cloud Batch experiments).
2. **HPC Solutions (`GoogleCloudPlatform/hpc-solutions`, `solutions/alphaevolve/`)**:
   * `CREATE_EXPERIMENT.md` and `user_examples/<experiment_name>/` (authoring guide and pre-packaged experiments)
   * `infrastructure/slurm_configs/eval-slurm.sh` (evaluator wrapper loaded exclusively from `/app/eval-slurm.sh` inside the controller image; runs Apptainer with `--cleanenv --contain --no-home --pwd /tmp`, adds `--ipc --pid` for single-task runs, `--nv` when `_SLURM_GPUS > 0`, and `srun --mpi=pmix` for multi-task SPMD runs)
   * `tools/monitoring/ae_monitor.py` (shared CLI monitoring and post-processing tool)

## Architecture & Runtime Contract

* **Controller (`aectrl` partition)**: `n2-standard-4` (`amd64`) pinned to `slurm_instance_image` (`aci-cpu-rocky-linux-9-slurm-2605-amd64`), mounting the full bucket (`shared_bucket_fs`). Talks to Cluster Toolkit's `slurmrestd` over TCP `6842` using a refreshed Slurm JWT (no host Slurm CLI or Munge socket inside the container). `slurmrestd_fw` overrides the VPC's default priority-1000 allow-internal rule with priority `900` allow TCP `6842` solely from `controller_service_account` to `slurm_mgmt_sa` and priority `950` deny `0.0.0.0/0` to `slurm_mgmt_sa`.
* **Evaluators (`slurm_partition`, default `evalcpu`)**: Dedicated `evaluator-sa` with UBLA-dependent prefix-scoped conditional IAM bindings and five split `only_dir` `gcsfuse` mounts: `source/`, `data/`, and `.ae_slurm_meta/` mounted **read-only**, and `<programs_dir>/` (`program_candidates/`) and `logs/` mounted **read-write**. `alpha-evolve-slurm.yaml` pins `_SLURM_CONTAINER_RUNTIME="apptainer"`.
* **Watchdog fallback**: Missed Pub/Sub completion events are recovered by the controller's `60s` REST polling watchdog (`GET /slurm/{ver}/jobs`) after a `90s` missing-job grace window via GCS `exit_status.txt`, then `GET /slurmdb/{ver}/job/{id}` falling back to `GET /slurm/{ver}/job/{id}`.

## Workflow Overview

Follow these six sequential phases. Do not skip verification gates or run mutating deployment, job-cancellation, cleanup, or teardown commands without explicit user confirmation:

1. **Phase 1: Experiment Codebase Readiness Check** — Verify required files exist (or delegate authoring to `alphaevolve-experiment-creator`) and check Slurm/Apptainer portability before building images.
2. **Phase 2: Base Infrastructure Discovery & Mandatory UBLA Check (`community/examples/alphaevolve/`)** — Inspect the 7 resource groups from `alpha-evolve-infra.yaml` and confirm **Uniform Bucket-Level Access (UBLA)** is enabled on `existing_bucket_name`.
3. **Phase 3: Slurm Cluster & Experiment Configuration & Deployment (`community/examples/alphaevolve/`)** — Validate naming limits, source staging mode, machine shape, SMT settings, boot disk type, custom GPU/ARM64 images, Spot preferences, and search parameters; confirm the exact `gcluster deploy alpha-evolve-slurm.yaml` command behind `[PROPOSED REMEDIATION PLAN]` before executing.
4. **Phase 4: Submission, Smoke Validation & Artifact Reset Check** — Verify Project Metadata and fresh GCS `.env` files, check partition readiness over IAP SSH, run a bounded `controller-slurm.sh` smoke test, verify all GCS artifacts, and ask whether to keep or reset smoke-test outputs.
5. **Phase 5: Full Production Run & Monitoring** — Launch the full run at production limits over IAP SSH and monitor via Slurm CLI, GCS logs, or `solutions/alphaevolve/tools/monitoring/ae_monitor.py`.
6. **Phase 6: Resource Teardown & Destruction (`community/examples/alphaevolve/`)** — Cancel active Slurm jobs and remove `current_experiment.json` **before** running `gcluster destroy`, enforcing strict all-experiments-before-infra ordering on full teardown.

## Phase 1: Experiment Codebase Readiness Check

Ask whether the experiment codebase already exists (under `solutions/alphaevolve/user_examples/` or any custom local path).

### Branch A: Experiment Codebase Is Not Created Yet

Pause cloud deployment (do **not** run `gcluster deploy`) and delegate authoring to the companion `alphaevolve-experiment-creator` skill (`skills/alphaevolve-experiment-creator/SKILL.md` and `solutions/alphaevolve/CREATE_EXPERIMENT.md`).

### Branch B: Experiment Codebase Already Exists

Verify before proceeding to Phase 2:

1. **Required files**: `experiment.yaml`, all files under `seed_files` (at least one containing non-comment code inside column-0 `EVOLVE-BLOCK-START` / `EVOLVE-BLOCK-END`; extra read-only context files without markers are valid), `evaluator.py`, and `evaluator.Dockerfile`.
2. **Slurm/Apptainer portability red flags** (warn and fix before deploying):
   * Hardcoded `/app/experiment/...` paths in `evaluator.py` or `Makefile` (immutable `.sif` files are copied by `alpha_evolve.runner` into `/tmp/ae_eval_ws_*`, so use relative paths or `Path(__file__).resolve().parent`).
   * Candidate-time writes to `source/`, `data/`, `$HOME`, or `<mount>/<exp>/results/` (not mounted on Slurm evaluator nodes; reserve `<exp>/results/` for controller-side `postprocess(top_programs)`).
   * A per-experiment `<exp_dir>/eval-slurm.sh` file (intentionally ignored by `SlurmClient._resolve_template()`).
   * Static custom runtime env vars placed only in `eval-batch.yaml` instead of `evaluator.Dockerfile` `ENV` (Apptainer runs with `--cleanenv`).
   * Nested `mpirun` calls in `evaluator.py` when planning multi-task Slurm runs (`slurm_nodes * slurm_ntasks_per_node > 1`); `eval-slurm.sh` uses SPMD `srun --mpi=pmix` across all ranks, so `evaluator.py` should invoke the MPI binary directly (note: `user_examples/fsi_var_monte_carlo` runs its binary directly when `SHARED_MPI_OUTPUT` is absent, though it still carries Cloud Batch `openssh-server` defaults, `/var/tmp/var_mc_sim`, and unguarded per-rank JSON writes — new Slurm-first experiments should omit `openssh-server`, use relative/`Path(__file__).resolve().parent` paths, and guard custom writes with `is_primary_mpi_rank()`).

## Phase 2: Base Infrastructure Discovery, Deployment & Validation

AlphaEvolve uses a two-stage Cluster Toolkit blueprint architecture located under `community/examples/alphaevolve/` (requiring `gcluster` `v1.108.0` or later):

* **Stage 1 (`alpha-evolve-infra.yaml`)**: Deployed once per GCP project to provision shared foundational resources (reused by both Cloud Batch and Slurm deployments).
* **Stage 2 (`alpha-evolve-slurm.yaml`)**: Deployed per Slurm experiment (standalone Slurm v6 cluster sharing `alpha-evolve-infra.yaml`). If the user asks to deploy on **Cloud Batch** (`alpha-evolve-experiment.yaml`), switch to `alphaevolve-experiment-deployer` (`skills/alphaevolve-experiment-deployer/SKILL.md`).

### Step 2.1: Ask the User About Base Infrastructure Status

Ask the user:

1. Whether the shared base infrastructure (`alpha-evolve-infra.yaml`) is already deployed in their target GCP project.
2. What their target `PROJECT_ID`, `REGION` (default `us-central1`), `ZONE` (default `${REGION}-a`), and `BUCKET_NAME` (GCS bucket name) are, along with `INFRA_DEPLOYMENT_NAME` (default `alpha-evolve-infra`).

For **Step 2.2** (inspecting all 7 GCP resource groups **and** confirming Uniform Bucket-Level Access on `gs://${BUCKET_NAME}`) and **Step 2.3** (if any components are missing: asking for `USER_EMAIL`, checking ADC, creating the bucket with `--public-access-prevention --uniform-bucket-level-access` when new, summarizing what `alpha-evolve-infra.yaml` provisions, presenting `gcluster deploy alpha-evolve-infra.yaml` behind `[PROPOSED REMEDIATION PLAN]`, waiting for confirmation, and re-running the 7-point inspection afterward), read and follow the [infrastructure inspection and Slurm deployment commands](references/infra_and_slurm_deploy.md).

* **Slurm-only prerequisite — if UBLA is disabled (`False` or empty)**: Stop before running `gcluster deploy alpha-evolve-slurm.yaml`. Explain that `evaluator-bucket-iam` applies prefix-scoped IAM `conditional_bindings`, which Cloud Storage rejects without UBLA enabled. Disclose the shared-bucket listing trade-off (Cloud Storage IAM allow policies lack `objectListPrefix`, so `evaluator-sa` can list object *names* across `existing_bucket_name` while object reads/writes remain strictly prefix-scoped; use a dedicated bucket if cross-experiment listing isolation is required). Provide the `gcloud storage buckets update` command (or offer a dedicated UBLA bucket) behind `[PROPOSED REMEDIATION PLAN]` and wait for explicit confirmation before enabling UBLA, because enabling UBLA becomes irreversible after 90 days.

## Phase 3: Slurm Cluster & Experiment Configuration & Deployment

Gather and validate parameters before showing the deployment command (see full tables and `gcluster deploy` examples in [infrastructure inspection and Slurm deployment commands](references/infra_and_slurm_deploy.md)):

1. **Naming limits (enforce strictly before deploying)**:
   * `user_experiment_name`: lowercase letters, digits, hyphens, **`<= 15` characters** (`ae-slm-<exp>-eval-sa` must fit within GCP IAM's 30-character service account ID ceiling; `-mgmt` is `<= 27`, `-login` is `<= 28`).
   * `slurm_cluster_name`: lowercase alphanumeric only (no hyphens), starting with a lowercase letter, **`<= 10` characters** (`^[a-z][a-z0-9]{0,9}$`), unique per concurrent Slurm cluster sharing the project/infra.
   * `slurm_partition`: lowercase alphanumeric only, starting with a lowercase letter, **`<= 14` characters** (`^[a-z][a-z0-9]{0,13}$`), and **cannot be `aectrl`** (reserved for the controller partition; default `evalcpu`).
2. **Source staging mode**:
   * *Remote Git (`is_example_dir_local=false`)*: relative `example_dir` under `solutions/alphaevolve/` (e.g., `user_examples/fsi_var_monte_carlo`).
   * *Custom local (`is_example_dir_local=true`)*: pass the full local directory path in `example_dir`, **and** verify `stage-experiment-source` (in an untracked copy of `alpha-evolve-slurm.yaml` with `ai_assisted: true`) uses `community/modules/file-system/gcs-objects` (not `gcs-sync`), otherwise Terraform looks up the path in the remote Git repository.
   * *Local framework + local experiment*: also pass `--vars repo_url="''"` and `--vars cloud_build_dir="<path/to/hpc-solutions/solutions/alphaevolve>"`.
3. **Hardware, SMT, disk, image, and Spot checks** (full per-family matrix in [infrastructure inspection and Slurm deployment commands](references/infra_and_slurm_deploy.md)):
   * **SMT / physical cores**: `eval_advanced_machine_features` defaults to `{threads_per_core: 1}`, so Slurm allocates **physical cores** (half of vCPUs on SMT shapes like `n2-standard-4` -> `2` Slurm CPUs). Verify `slurm_ntasks_per_node * slurm_cpus_per_task <= physical cores`. For non-SMT or shared-core shapes (`c4a-*`, `t2a-*`, `t2d-*`, `h3-*`, shared-core `e2-*`), override to `{threads_per_core: null}` in a `-d` YAML file or pass `--vars eval_advanced_machine_features={}` — do **not** declare or pass a top-level `null` variable (rejected by `gcluster` as unset).
   * **Boot disk (`eval_disk_type`)**: Defaults to `pd-standard`; override for families that reject it (`g2-*` requires `pd-balanced`/`pd-ssd` and rejects `hyperdisk-balanced`; `c3-*`, `c4-*`, `c4a-*`, `h3-*`, `a3-*`, `a4-*` use `hyperdisk-balanced`, with the documented `pd-balanced` / `pd-ssd` alternatives in the reference table).
   * **GPU VMs**: `slurm-2605` GPU base images are Ubuntu (`aci-gpu-u2404-slurm-2605-cuda-132-nvidia-595-amd64` in `advanced-compute-images`), and `install_apptainer.sh` only auto-installs `apptainer` via `dnf` on Rocky/RHEL (exiting fail-fast otherwise). Require a custom image derived from that family with `apptainer` preinstalled plus `eval_instance_image_custom: true`, set `slurm_gpus > 0`, and set `eval_guest_accelerator` **only** on `n1-*` VMs (keep `[]` for `g2`/`a2`/`a3`/`a4`). Flag multi-NIC / reservation edits needed on `a3-megagpu-*`, `a3-ultragpu-*`, and `a4-*`.
   * **ARM64 VMs (`c4a-*`, `t2a-*`)**: Require a custom `arm64` Slurm 2605 image with `apptainer` preinstalled, `eval_instance_image_custom: true`, `eval_advanced_machine_features: {threads_per_core: null}` (or `{}`), `eval_disk_type=hyperdisk-balanced` for `c4a-*`, and an `arm64` **evaluator** image (keep the controller image `amd64` for `n2-standard-4` `aectrl`). Because `controller-slurm.sh` pulls without `--arch` on `aectrl`, instruct pre-staging the `arm64` `.sif` under shared `/home` via `apptainer pull --arch arm64` with Artifact Registry credentials from an `aectrl` or evaluator Slurm allocation (`slurm_login` lacks `apptainer` and `artifactregistry.reader`), and passing the expanded absolute path via `sbatch --export=ALL,_EVALUATOR_SIF_PATH=...` (or customizing `community/examples/alphaevolve/scripts/controller-slurm.sh` to pass `--arch arm64` for the evaluator pull).
   * **TPUs (`v5e`, `v6e`)**: Not supported by `alpha-evolve-slurm.yaml`; route to `alphaevolve-experiment-deployer` (Cloud Batch).
   * **Spot VMs**: `eval_enable_spot_vm=true` submits evaluator jobs with `requeue: false` (`PreemptMode: CANCEL`); preemptions report `PREEMPTION_ERROR` with `score: None` cleanly rather than corrupting scores with `0.0`, though interrupted long evaluations lose work.
   * **Version pinning**: `slurm_instance_image` is pinned across controller, login, `aectrl`, and (by default) evaluator nodesets; upgrade all nodes together when changing Slurm releases.
4. **Evolutionary search & runtime parameters**:
   * `model` (default `gemini-3.8-flash`), `max_programs_evaluated` (default `20`), `max_programs_generated` (default `100`), `concurrency` (default `4`), `max_duration` (hours, default `6`, valid `1`–`24`), `idle_timeout` (hours, default `5`, strictly less than `max_duration`), and `max_duration_seconds` (per-candidate timeout, default `3600`).
5. **Present summary & gate execution**: Summarize provisioned resources, naming/hardware adjustments, and idle billing (`slurm_controller` and `slurm_login` `n2-standard-4` VMs plus the 150 GB boot disk bill while deployed; dynamic `aectrl` and evaluator nodes suspend after `300s`; `eval_partition_exclusive` defaults to `false` for warm node reuse across evaluations — set `eval_partition_exclusive=true` if strict per-candidate VM resets are required, at the cost of cold-start latency), present a `[PROPOSED REMEDIATION PLAN]`, and wait for explicit user confirmation before running `gcluster deploy`.

## Phase 4: Submission, Smoke Validation & Artifact Reset Check

Read and follow [Slurm submission, smoke validation, and artifact reset commands](references/slurm_smoke_validation.md) for **Step 4.1** through **Step 4.5**:

1. **Check metadata and fresh GCS `.env` files**: Verify `<exp>_USER_EXPERIMENT_NAME` in Project Metadata, download fresh `config/variables-infra.env` and `<exp>/variables.env`, parse them via allowlist (never shell `source`), and confirm `_EVALUATION_MODE="slurm"`, `_SLURM_CONTAINER_RUNTIME="apptainer"`, and staged files under `gs://${BUCKET_NAME}/${USER_EXPERIMENT_NAME}/source/`. (If `_EVALUATION_MODE` is not `"slurm"`, stop and route to `alphaevolve-experiment-deployer`.)
2. **`variables.env` precedence rule for short smoke tests**: `controller-slurm.sh` loads `variables.env` with `declare -gx` **after** Slurm imports `sbatch --export=ALL,...`. Passing `sbatch --export=ALL,_MAX_PROGRAMS_EVALUATED=2` is silently overwritten by `_MAX_PROGRAMS_EVALUATED="20"` in `variables.env`. To run a bounded smoke test (e.g., `2` evaluated, `10` generated), either deploy initially with `--vars max_programs_evaluated=2 --vars max_programs_generated=10` (and redeploy with production limits afterward) or back up and temporarily edit `variables.env` in GCS (noting the next `gcluster deploy` overwrites manual GCS edits). By contrast, `_EVALUATOR_SIF_PATH` is unset in `variables.env`, so `sbatch --export=ALL,_EVALUATOR_SIF_PATH=/home/...` passes straight through.
3. **Check readiness and submit via IAP SSH**: Run `sinfo` on `${SLURM_CLUSTER_NAME}-login-001` (`idle~` and `allocated~` indicate healthy powered-down autoscaling nodes, not failures), confirm via `[PROPOSED REMEDIATION PLAN]`, submit `sbatch /opt/alphaevolve/controller-slurm.sh ${USER_EXPERIMENT_NAME}`, and monitor with `squeue --me`, `sacct`, and `~/ae-controller-<job_id>.out`/`.err`.
4. **Validate outputs and confirm keep vs. reset**: Verify `results.csv`, `archive/program_candidates/`, `logs/slurm_<job_id>_<slurm_id>.out`/`.err` (MPI stdout tags lines with `rank=<id>`), `logs/evaluator_<candidate_id>.log` (rank `0` only), optional `results/` artifacts from `postprocess()`, and `current_experiment.json`. Ask explicitly whether to resume or reset smoke-test artifacts; on reset, delete `.ae_slurm_meta/` alongside `current_experiment.json`, `results.csv`, `archive/`, `program_candidates/`, `logs/`, and `results/`, while strictly preserving `source/` and `variables.env`.

## Phase 5: Launching Full Production Runs & Monitoring

Once the user decides whether to resume from the smoke test or start fresh:

1. **Launch full run at production limits**: If smoke-test caps were set in Phase 3/4, redeploy with production `max_programs_evaluated` / `max_programs_generated` (or restore the backed-up `variables.env` in GCS) after confirming via `[PROPOSED REMEDIATION PLAN]`, then submit `sbatch /opt/alphaevolve/controller-slurm.sh ${USER_EXPERIMENT_NAME}` on `${SLURM_CLUSTER_NAME}-login-001` over IAP SSH (including `--export=ALL,_EVALUATOR_SIF_PATH=...` for ARM64 clusters).
2. **Monitor progress**:
   * **Slurm queue & controller logs** (over IAP SSH on the login node): `squeue --me`, `sacct --format=JobID,JobName%30,AllocNodes,AllocCPUS,NTasks,State,ExitCode,Elapsed`, and `~/ae-controller-<job_id>.out` / `.err`.
   * **GCS artifacts & CLI monitoring**: `gcloud storage cat gs://${_CLOUD_BUCKET_NAME}/${_USER_EXPERIMENT_NAME}/results.csv`, `logs/slurm_<job_id>_<slurm_id>.out`/`.err`, `logs/evaluator_<candidate_id>.log`, or `python3 tools/monitoring/ae_monitor.py --action status` (and `--action postprocess`) from `hpc-solutions/solutions/alphaevolve/`.
   * **Colab Enterprise**: Can be used to inspect shared GCS artifacts under `/data` (do not run Cloud Batch job submission cells for Slurm experiments).
3. **Pause or stop an active run**:
   * **Pause (resumable)**: Cancel active jobs on `${SLURM_CLUSTER_NAME}-login-001` (`scancel <job_id...>` or `scancel --me` if no other jobs share the user account) and **keep** `gs://${_CLOUD_BUCKET_NAME}/${_USER_EXPERIMENT_NAME}/current_experiment.json` so the next `controller-slurm.sh` submission resumes from the existing experiment session.
   * **Stop & discard session**: Run `scancel` as above, then delete `gs://${_CLOUD_BUCKET_NAME}/${_USER_EXPERIMENT_NAME}/current_experiment.json` only if you want the next submission to start a brand-new experiment session (the running controller loop does not poll `current_experiment.json` to exit; only `scancel` stops it).

## Phase 6: Resource Teardown & Destruction (`gcluster destroy`)

When the user asks to clean up, tear down, or destroy cloud resources, first execute the read-only inspection commands in **Step 6.1** (listing the deployed Cluster Toolkit workspaces in `../deployment/` and checking for active Slurm jobs on `${SLURM_CLUSTER_NAME}-login-001` via IAP SSH `squeue --me`), and **always validate with the user first** via `[PROPOSED REMEDIATION PLAN]` whether they want to:

* **Scope 1: Destroy ONLY the Slurm Experiment Cluster (`alpha-evolve-slurm`)** while keeping the shared Base Infrastructure (`alpha-evolve-infra`) intact for other or future experiments. Cancel active Slurm jobs (`scancel`) and delete `gs://${BUCKET_NAME}/${USER_EXPERIMENT_NAME}/current_experiment.json` **before** running `gcluster destroy ../deployment/ae-slm-${USER_EXPERIMENT_NAME}`.
* **Scope 2: Destroy BOTH the Experiment Deployment(s) AND the Shared Base Infrastructure (`alpha-evolve-infra`)** for a full project teardown. Destroy **all** `ae-slm-*` Slurm deployments **and** all `ae-exp-*` Cloud Batch deployments (after canceling each mode's active jobs) **before** destroying `alpha-evolve-infra`. Because both modes share `${INFRA_DEPLOYMENT_NAME}-batch-notifications`, `ctrl-sa`, and the base Artifact Registry repo, never destroy `alpha-evolve-infra` while any `ae-slm-*` or `ae-exp-*` workspace remains. Remind the user that `gs://${BUCKET_NAME}` is preserved by default.

Read and follow the [resource teardown and destruction commands](references/resource_teardown.md) for **Step 6.1** and **Step 6.2**.

## Gotchas & Best Practices

* **Two-Repo Separation (`cluster-toolkit` vs. `hpc-solutions`)**: Always `cd` into `<cluster-toolkit-root>/community/examples/alphaevolve/` before running `gcluster deploy` or `gcluster destroy`.
* **Never re-add `nofail` to `gcsfuse` mounts**: `gcsfuse/4.0.0` forwards `nofail` verbatim to kernel FUSE and fails mounts with `EINVAL`. It is intentionally omitted from `shared_bucket_fs` and all five `eval_*_fs` mounts.
* **Keep `folders/` prefixes in conditional IAM**: `gcsfuse` 4.x `GetStorageLayout` checks `storage.objects.list` against `projects/_/buckets/<bucket>/folders/<prefix>/` even on flat-namespace buckets; removing those clauses breaks evaluator mounts.
* **Preserve `source/` and `variables.env` on reset**: When cleaning smoke-test outputs (Step 4.5), remove run artifacts including `.ae_slurm_meta/`, and never delete `source/` or `variables.env`.
* **AlphaEvolve-specific failure logs vs. general Slurm debugging**: For AlphaEvolve-specific errors, inspect `~/ae-controller-<job_id>.out`/`.err` on the login node, `logs/slurm_<job_id>_<slurm_id>.out`/`.err` and `logs/evaluator_<candidate_id>.log` in GCS, the `slurmrestd_fw` firewall rules (priorities `900`/`950`), and `/etc/alphaevolve/slurm_epilog.env` on evaluator nodes (`epilog_pubsub.sh` exits `0` on publish errors and lets the `60s`/`90s` REST watchdog recover). General Slurm cluster issues (provisioning failures, unresponsive nodes, or scheduler problems) are outside the scope of this skill.
* **TLS proxy opt-in for `slurmrestd`**: Plaintext HTTP on TCP `6842` relies on private-VPC isolation plus `slurmrestd_fw` (priorities `900`/`950`). If TLS termination is placed in front of `slurmrestd`, switch `_SLURM_REST_URL` to `https://` and `_SLURM_ALLOW_INSECURE_HTTP` to `"false"`.
