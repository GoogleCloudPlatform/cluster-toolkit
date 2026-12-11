# Slurm Submission, Smoke Validation & Artifact Reset Commands

## Step 4.1: Discover Experiment & Load Merged Environment Variables

> **MANDATORY VERIFICATION GATE (When Running Step 4.1)**: When executing
> initial post-deployment validation in Step 4.1 (if the user states
> post-deployment validation already passed, skip Steps 4.1–4.2 and proceed
> directly to **Step 4.3**), you **must** actually execute:
> 1. `gcloud compute project-info describe --project="${PROJECT_ID}"` and
>    observe the `_USER_EXPERIMENT_NAME` metadata entry in the command output,
> 2. **both** `gcloud storage cp` commands to download fresh
>    `gs://${BUCKET_NAME}/config/variables-infra.env` and
>    `gs://${BUCKET_NAME}/${USER_EXPERIMENT_NAME}/variables.env` from GCS (**even
>    if `ae_slurm_validation/` already contains files on disk**, so stale local
>    files never shadow freshly deployed settings), and
> 3. `gcloud storage ls` on
>    `"gs://${_CLOUD_BUCKET_NAME}/${_USER_EXPERIMENT_NAME}/source/"`.
>
> If an initial shell command fails before reaching any of these commands (for
> example, due to an unset variable or `set -e`), **re-run the skipped command
> explicitly**. Never skip downloading either GCS `.env` file or claim Project
> Metadata is verified without seeing its actual output.

Run the following steps in bash using a local `ae_slurm_validation/` directory:

```bash
# 1. Verify experiment registration in GCP Project Metadata (MUST succeed and return the _USER_EXPERIMENT_NAME entry)
gcloud compute project-info describe --project="${PROJECT_ID}" --format="json(commonInstanceMetadata.items)" | grep "${USER_EXPERIMENT_NAME}_USER_EXPERIMENT_NAME"

# 2. Download both environment keystores from GCS into ./ae_slurm_validation
mkdir -p ae_slurm_validation
gcloud storage cp "gs://${BUCKET_NAME}/config/variables-infra.env" ae_slurm_validation/variables-infra.env
gcloud storage cp "gs://${BUCKET_NAME}/${USER_EXPERIMENT_NAME}/variables.env" ae_slurm_validation/variables-exp.env

# 3. Parse downloaded .env files as inert KEY=VALUE pairs against an allowlist
#    (do NOT `source` bucket objects as shell code; mirrors controller-slurm.sh)
load_ae_env_file() {
  local key val parser_pid i
  local -a keys=() vals=()
  exec 3< <(python3 - "$1" <<'PYEOF'
import os, stat, sys
ALLOWED = frozenset({
    "_PROJECT_ID", "_REGION", "_ZONE", "_CLOUD_BUCKET_NAME", "_MOUNT_PATH",
    "_PROGRAMS_DIR", "_DEPLOYMENT_NAME", "_USER_EXPERIMENT_NAME",
    "_PUBSUB_TOPIC", "_PUBSUB_SUBSCRIPTION", "_EVALUATION_MODE",
    "_SLURM_CONTAINER_RUNTIME", "_SLURM_REST_URL", "_SLURM_ALLOW_INSECURE_HTTP",
    "_SLURM_PARTITION", "_SLURM_NODES", "_SLURM_NTASKS_PER_NODE",
    "_SLURM_CPUS_PER_TASK", "_SLURM_MEM", "_SLURM_GPUS", "_CONCURRENCY",
    "_MAX_PROGRAMS_EVALUATED", "_MAX_PROGRAMS_GENERATED",
})
fd = os.open(sys.argv[1], os.O_RDONLY | os.O_NOFOLLOW)
try:
  if not stat.S_ISREG(os.fstat(fd).st_mode):
    raise OSError("Not a regular file")
  with os.fdopen(fd, "rb") as f:
    fd = -1
    raw = f.read(1048577)
finally:
  if fd >= 0:
    os.close(fd)
if len(raw) > 1048576:
  raise OSError("Env file exceeds 1 MiB")
for line in raw.decode("utf-8").splitlines():
  s = line.strip()
  if not s or s.startswith("#") or "=" not in s:
    continue
  if s.startswith("export "):
    s = s[7:].strip()
  k, v = (p.strip() for p in s.split("=", 1))
  if k not in ALLOWED:
    continue
  if len(v) >= 2 and v[0] == v[-1] and v[0] in ('"', "'"):
    v = v[1:-1]
  if any(c in v for c in ("\x00", "\r", "\n")):
    raise ValueError(f"Control character in {k}")
  sys.stdout.buffer.write(k.encode("ascii") + b"\x00" + v.encode("utf-8") + b"\x00")
PYEOF
  )
  parser_pid=$!
  while IFS= read -r -d '' key <&3 && IFS= read -r -d '' val <&3; do
    keys+=("${key}")
    vals+=("${val}")
  done
  exec 3<&-
  wait "${parser_pid}" || return $?
  for ((i = 0; i < ${#keys[@]}; i++)); do
    declare -gx "${keys[i]}=${vals[i]}"
  done
}
load_ae_env_file ae_slurm_validation/variables-infra.env || { return 1 2>/dev/null || exit 1; }
load_ae_env_file ae_slurm_validation/variables-exp.env || { return 1 2>/dev/null || exit 1; }

# 4. Verify evaluation mode, critical variables, and staged source files
echo "Mode: ${_EVALUATION_MODE:-unset} | Runtime: ${_SLURM_CONTAINER_RUNTIME:-unset} | REST: ${_SLURM_REST_URL:-unset}"
if [[ "${_EVALUATION_MODE:-}" != "slurm" ]]; then
  echo "Non-Slurm experiment detected; stop here and use alphaevolve-experiment-deployer."
  return 0 2>/dev/null || exit 0
fi
echo "Max evaluated: ${_MAX_PROGRAMS_EVALUATED} | Max generated: ${_MAX_PROGRAMS_GENERATED} | Concurrency: ${_CONCURRENCY}"
gcloud storage ls "gs://${_CLOUD_BUCKET_NAME}/${_USER_EXPERIMENT_NAME}/source/"
```

Confirm:

-   `_EVALUATION_MODE` is `"slurm"` (if `"batch"` or unset, stop and switch to
    `alphaevolve-experiment-deployer`).
-   `_SLURM_CONTAINER_RUNTIME` is `"apptainer"` (do **not** override it to
    `"docker"` or `"local"` on deployed clusters — those modes are accepted by
    `config.py` for local development only and must never be used for untrusted
    candidate evaluations).
-   `_SLURM_REST_URL` is set (default `http://<cluster>-controller:6842` with
    `_SLURM_ALLOW_INSECURE_HTTP="true"`, or `https://` with `"false"` behind a
    TLS proxy).
-   `experiment.yaml`, all `seed_files`, and `evaluator.py` appear under
    `source/`.

## Step 4.2: Pre-Submit Cluster Readiness Check (IAP SSH)

Check the login node and partition definitions before submitting:

```bash
LOGIN_NODE="${SLURM_CLUSTER_NAME}-login-001"
gcloud compute ssh "${LOGIN_NODE}" --zone="${ZONE}" --project="${PROJECT_ID}" \
  --tunnel-through-iap \
  --command='sinfo -o "%P %a %l %D %c %m %G %T %N" && scontrol show partition aectrl && ls -l /opt/alphaevolve/controller-slurm.sh'
```

-   States ending in `~` (`idle~`, `allocated~`) mean nodes are scaled down by
    Cluster Toolkit's autoscaler and will resume automatically on job submit.
-   Verify `CPUS` on the evaluator partition meets
    `slurm_ntasks_per_node * slurm_cpus_per_task`.
-   If `sinfo` fails, nodes show `down*`/`drain`, or SSH times out, resolve the
    underlying Slurm cluster issue before submitting (general Slurm cluster
    troubleshooting is outside the scope of this skill).

## Step 4.3: Run a Short Controller Smoke Test (`controller-slurm.sh`)

Before launching a multi-hour evolutionary run, execute a quick end-to-end smoke
test of the controller and worker pipeline.

### Important: `variables.env` Precedence for Smoke-Test Limits

`controller-slurm.sh` loads `variables.env` via `declare -gx` **after** Slurm
applies `sbatch --export=ALL,...`. Any variable present in `variables.env`
(including `_MAX_PROGRAMS_EVALUATED` and `_MAX_PROGRAMS_GENERATED`) overwrites
the `sbatch --export` value. To cap a smoke test (e.g., `2` evaluated / `10`
generated):

-   **Preferred**: Deploy with `--vars max_programs_evaluated=2 --vars
    max_programs_generated=10`, then redeploy with production limits after the
    smoke test succeeds.
-   **Alternative (temporary GCS edit)**: Back up
    `gs://${BUCKET_NAME}/${USER_EXPERIMENT_NAME}/variables.env` first, upload an
    edited copy with lower limits, and restore the backup afterward (remember a
    future `gcluster deploy` rewrites `variables.env` from Terraform).

Variables **omitted** from `variables.env` (such as `_EVALUATOR_SIF_PATH`) are
preserved when exported via `sbatch --export=ALL,...`.

### Submit Command

```bash
gcloud compute ssh "${LOGIN_NODE}" --zone="${ZONE}" --project="${PROJECT_ID}" \
  --tunnel-through-iap \
  --command="sbatch /opt/alphaevolve/controller-slurm.sh ${USER_EXPERIMENT_NAME}"
```

For **ARM64** evaluator partitions, pass the expanded absolute path (not a
literal `~`) to the pre-staged `arm64` SIF on shared `/home` so
`controller-slurm.sh` skips cross-architecture staging and `eval-slurm.sh` finds
the file directly without pulling per job. Escape `\${HOME}` inside double
quotes so the **remote login node** expands its OS Login home directory (e.g.,
`/home/user_domain_com`, not local `$USER`) before invoking `sbatch`:

```bash
gcloud compute ssh "${LOGIN_NODE}" --zone="${ZONE}" --project="${PROJECT_ID}" \
  --tunnel-through-iap \
  --command="sbatch --export=ALL,_EVALUATOR_SIF_PATH=\"\${HOME}/.ae_images/${USER_EXPERIMENT_NAME}-evaluator-arm64.sif\" /opt/alphaevolve/controller-slurm.sh ${USER_EXPERIMENT_NAME}"
# Or, if targeting a specific OS Login user directory (format: user_domain_com):
#   SLURM_USER="user_domain_com"
#   gcloud compute ssh "${LOGIN_NODE}" --zone="${ZONE}" --project="${PROJECT_ID}" \
#     --tunnel-through-iap \
#     --command="sbatch --export=ALL,_EVALUATOR_SIF_PATH=/home/${SLURM_USER:?Set SLURM_USER}/.ae_images/${USER_EXPERIMENT_NAME}-evaluator-arm64.sif /opt/alphaevolve/controller-slurm.sh ${USER_EXPERIMENT_NAME}"
```

The first run caches the controller and evaluator OCI images under
`~/.ae_images/*.sif` (keyed by manifest digest; evaluator staging is skipped
when `_EVALUATOR_SIF_PATH` is set). Wait for the dynamic `aectrl` node and first
evaluator node to boot (typically a few minutes on cold resume).

### Monitor Queue, Accounting, and Controller Logs

```bash
gcloud compute ssh "${LOGIN_NODE}" --zone="${ZONE}" --project="${PROJECT_ID}" \
  --tunnel-through-iap \
  --command='squeue --me && sacct --format=JobID,JobName%30,AllocNodes,AllocCPUS,NTasks,State,ExitCode,Elapsed | tail -n 20'

# Inspect the latest controller stdout/stderr (replace <JOB_ID> with the submitted ID)
gcloud compute ssh "${LOGIN_NODE}" --zone="${ZONE}" --project="${PROJECT_ID}" \
  --tunnel-through-iap \
  --command="tail -n 80 ~/ae-controller-${JOB_ID}.out ~/ae-controller-${JOB_ID}.err"
```

## Step 4.4: Validate All Generated Experiment Artifacts

Once the short controller job completes, verify every artifact generated under
`gs://${_CLOUD_BUCKET_NAME}/${_USER_EXPERIMENT_NAME}/`:

1.  **Results CSV (`results.csv`)**: Download and confirm it is non-empty with
    header columns and valid numeric primary metric scores (Spot preemptions
    legitimately record `PREEMPTION_ERROR` with `score: None`).
2.  **Archived Candidate Code & JSON Evaluation Results (`archive/` and
    `program_candidates/`)**: Verify evaluated candidates were archived with
    mutated seed files and `program_candidate_result.json`.
3.  **Evaluator Execution Logs (`logs/`)**: Check
    `logs/slurm_<job_id>_<slurm_id>.out` / `.err` (MPI lines tagged `rank=<id>`)
    and `logs/evaluator_<candidate_id>.log` (rank `0` only) for container
    startup or permission errors.
4.  **Experiment-Specific Output Artifacts & Plots (`results/`)**: If
    `evaluator.py` defines `postprocess(top_programs)`, verify expected files
    under `gs://${_CLOUD_BUCKET_NAME}/${_USER_EXPERIMENT_NAME}/results/`.
5.  **Session State File (`current_experiment.json`)**: Verify whether
    `current_experiment.json` was written.

```bash
EXP_GCS_URI="gs://${_CLOUD_BUCKET_NAME:-${BUCKET_NAME:?Set BUCKET_NAME}}/${_USER_EXPERIMENT_NAME:-${USER_EXPERIMENT_NAME:?Set USER_EXPERIMENT_NAME}}"
mkdir -p ae_slurm_validation

gcloud storage cp "${EXP_GCS_URI}/results.csv" ae_slurm_validation/results.csv
head -n 20 ae_slurm_validation/results.csv

gcloud storage ls -r "${EXP_GCS_URI}/archive/" | head -n 30
gcloud storage ls "${EXP_GCS_URI}/logs/" | tail -n 30
gcloud storage ls "${EXP_GCS_URI}/results/" 2>&1 || true
gcloud storage ls "${EXP_GCS_URI}/current_experiment.json" 2>&1 || true
```

For ongoing monitoring, run
`python3 tools/monitoring/ae_monitor.py --action status` (or
`--action postprocess`) from `hpc-solutions/solutions/alphaevolve/`. Colab
Enterprise can also be used to inspect shared GCS artifacts under `/data` (do
not run Cloud Batch job submission cells for Slurm experiments).

If an AlphaEvolve run fails, check `~/ae-controller-<job_id>.out`/`.err` on the
login node, `logs/slurm_<job_id>_<slurm_id>.out`/`.err` and
`logs/evaluator_<candidate_id>.log` in GCS, `slurmrestd_fw` rules (priorities
`900`/`950`), and `/etc/alphaevolve/slurm_epilog.env` on evaluator nodes.

## Step 4.5: Confirm With the User: Keep Smoke-Test Results or Clean Artifacts for a Fresh Experiment

After reporting the smoke-test verification results, **explicitly ask the user**
whether they want to:

-   **Option A - Keep the smoke-test results and resume from this checkpoint**:
    Retain `current_experiment.json`, `results.csv`, `archive/`, `logs/`, and
    `results/` so the next controller job continues evolving from the candidates
    already evaluated during the smoke test.
-   **Option B - Start a completely fresh experiment (Clean all smoke-test run
    artifacts)**: Purge all artifacts generated by the smoke test so the
    production run starts with a clean slate and a brand-new AlphaEvolve session
    ID.

### If the User Chooses Option B (Start a Fresh Experiment)

Clean all run artifacts under
`gs://${_CLOUD_BUCKET_NAME}/${_USER_EXPERIMENT_NAME}/` while **strictly
preserving** the deployed experiment configuration (`source/` and
`variables.env`) — only when no controller/evaluator Slurm job is active:

1.  **List the artifacts to be removed** and confirm with the user:
    -   `current_experiment.json` (active AlphaEvolve session checkpoint)
    -   `results.csv` (smoke-test score table)
    -   `archive/` and `${_PROGRAMS_DIR:-program_candidates}/` (generated
        candidate programs and `program_candidate_result.json` files)
    -   `.ae_slurm_meta/` (Slurm epilog job-completion marker directory)
    -   `logs/` (smoke-test controller and evaluator execution logs)
    -   `results/` and any custom output plots/files generated by `evaluator.py`
2.  **Execute the cleanup commands** (self-contained so Step 4.5 works in a new
    shell or if Steps 4.1–4.2 were skipped, parsing downloaded `.env` files
    as inert allowlisted `KEY=VALUE` pairs rather than calling `source`):

```bash
mkdir -p ae_slurm_validation
gcloud storage cp "gs://${BUCKET_NAME:?Set BUCKET_NAME}/config/variables-infra.env" ae_slurm_validation/variables-infra.env || { return 1 2>/dev/null || exit 1; }
gcloud storage cp "gs://${BUCKET_NAME:?Set BUCKET_NAME}/${USER_EXPERIMENT_NAME:?Set USER_EXPERIMENT_NAME}/variables.env" ae_slurm_validation/variables-exp.env || { return 1 2>/dev/null || exit 1; }

if ! declare -F load_ae_env_file >/dev/null; then
  load_ae_env_file() {
    local key val parser_pid i
    local -a keys=() vals=()
    exec 3< <(python3 - "$1" <<'PYEOF'
import os, stat, sys
ALLOWED = frozenset({"_CLOUD_BUCKET_NAME", "_USER_EXPERIMENT_NAME", "_PROGRAMS_DIR"})
fd = os.open(sys.argv[1], os.O_RDONLY | os.O_NOFOLLOW)
try:
  if not stat.S_ISREG(os.fstat(fd).st_mode):
    raise OSError("Not a regular file")
  with os.fdopen(fd, "rb") as f:
    fd = -1
    raw = f.read(1048577)
finally:
  if fd >= 0:
    os.close(fd)
if len(raw) > 1048576:
  raise OSError("Env file exceeds 1 MiB")
for line in raw.decode("utf-8").splitlines():
  s = line.strip()
  if not s or s.startswith("#") or "=" not in s:
    continue
  if s.startswith("export "):
    s = s[7:].strip()
  k, v = (p.strip() for p in s.split("=", 1))
  if k not in ALLOWED:
    continue
  if len(v) >= 2 and v[0] == v[-1] and v[0] in ('"', "'"):
    v = v[1:-1]
  if any(c in v for c in ("\x00", "\r", "\n")):
    raise ValueError(f"Control character in {k}")
  sys.stdout.buffer.write(k.encode("ascii") + b"\x00" + v.encode("utf-8") + b"\x00")
PYEOF
    )
    parser_pid=$!
    while IFS= read -r -d '' key <&3 && IFS= read -r -d '' val <&3; do
      keys+=("${key}")
      vals+=("${val}")
    done
    exec 3<&-
    wait "${parser_pid}" || return $?
    for ((i = 0; i < ${#keys[@]}; i++)); do
      declare -gx "${keys[i]}=${vals[i]}"
    done
  }
fi

unset _CLOUD_BUCKET_NAME _USER_EXPERIMENT_NAME _PROGRAMS_DIR
load_ae_env_file ae_slurm_validation/variables-infra.env || { return 1 2>/dev/null || exit 1; }
load_ae_env_file ae_slurm_validation/variables-exp.env || { return 1 2>/dev/null || exit 1; }

if [[ ! "${_CLOUD_BUCKET_NAME:-}" =~ ^[a-z0-9][a-z0-9._-]{1,220}[a-z0-9]$ || "${_CLOUD_BUCKET_NAME}" == *".."* || "${_CLOUD_BUCKET_NAME}" != "${BUCKET_NAME:?Set BUCKET_NAME}" ]]; then
  echo "ERROR: _CLOUD_BUCKET_NAME (${_CLOUD_BUCKET_NAME:-unset}) is invalid or does not match confirmed BUCKET_NAME (${BUCKET_NAME})." >&2
  return 1 2>/dev/null || exit 1
fi
if [[ ! "${_USER_EXPERIMENT_NAME:-}" =~ ^[a-z0-9][a-z0-9-]{0,14}$ || "${_USER_EXPERIMENT_NAME}" != "${USER_EXPERIMENT_NAME:?Set USER_EXPERIMENT_NAME}" ]]; then
  echo "ERROR: _USER_EXPERIMENT_NAME (${_USER_EXPERIMENT_NAME:-unset}) is invalid or does not match confirmed USER_EXPERIMENT_NAME (${USER_EXPERIMENT_NAME})." >&2
  return 1 2>/dev/null || exit 1
fi
PROGRAMS_DIR="${_PROGRAMS_DIR:-program_candidates}"
if [[ ! "${PROGRAMS_DIR}" =~ ^[a-zA-Z0-9._-]+$ || "${PROGRAMS_DIR}" == "." || "${PROGRAMS_DIR}" == ".." || "${PROGRAMS_DIR}" == "source" || "${PROGRAMS_DIR}" == "variables.env" ]]; then
  echo "ERROR: Unsafe _PROGRAMS_DIR value: ${PROGRAMS_DIR}" >&2
  return 1 2>/dev/null || exit 1
fi
EXP_GCS_URI="gs://${_CLOUD_BUCKET_NAME}/${_USER_EXPERIMENT_NAME}"

# Remove session state, results.csv, candidate archives, Slurm markers, logs, and output plots/files
for target in \
  "${EXP_GCS_URI}/current_experiment.json" \
  "${EXP_GCS_URI}/results.csv" \
  "${EXP_GCS_URI}/archive" \
  "${EXP_GCS_URI}/${PROGRAMS_DIR}" \
  "${EXP_GCS_URI}/.ae_slurm_meta" \
  "${EXP_GCS_URI}/logs" \
  "${EXP_GCS_URI}/results"; do
  if gcloud storage ls "${target}" >/dev/null 2>&1; then
    gcloud storage rm -r "${target}"
    echo "Cleaned: ${target}"
  fi
done

# Clean local temporary validation artifacts as well
rm -rf ae_slurm_validation/results.csv
```

3.  **Verify clean state**: Run `gcloud storage ls "${EXP_GCS_URI}/"` to confirm
    that only `source/` and `variables.env` remain in the experiment's GCS
    directory before launching the full production run.
