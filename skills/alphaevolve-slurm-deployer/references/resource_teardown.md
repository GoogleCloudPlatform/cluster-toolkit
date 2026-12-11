# Resource Teardown & Destruction Commands (`gcluster destroy`)

## Step 6.1: Inspect Active AlphaEvolve Jobs, Stop Them FIRST, and List Workspaces

> **STRICT PRE-DESTROY ORDERING & SCOPING GATE**:
>
> 1.  **Stop Active Jobs Before `gcluster destroy`**: You **must** check for
>     active Slurm jobs (`PENDING`, `CONFIGURING`, or `RUNNING`) on
>     `${SLURM_CLUSTER_NAME}-login-001`, cancel active AlphaEvolve controller or
>     worker jobs via `scancel`, and delete or warn about
>     `gs://${BUCKET_NAME}/${USER_EXPERIMENT_NAME}/current_experiment.json`
>     **BEFORE** executing any `gcluster destroy` command. Never run
>     `gcluster destroy` first and cancel active jobs afterward.
> 2.  **Cancel ONLY AlphaEvolve Jobs (Scoped by Experiment/Cluster)**:
>     -   In **Scope 1 (Experiment-Only Teardown)**: Only cancel Slurm jobs
>         belonging to the target `${USER_EXPERIMENT_NAME}` cluster (`scancel
>         <controller_job_id> <worker_job_id...>`, or `scancel --me` when no
>         other jobs share that user account). If the target workspace directory
>         in `../deployment/` is a Cloud Batch deployment (`ae-exp-*`), switch
>         to `alphaevolve-experiment-deployer`.
>     -   In **Scope 2 (Full Teardown)**: Destroy **all** `ae-slm-*` Slurm
>         deployments **and** all `ae-exp-*` Cloud Batch deployments (never
>         indiscriminately delete unrelated Cloud Batch jobs in the project)
>         **before** destroying `alpha-evolve-infra`.

Immediately run the read-only inspection commands (steps 1 and 2 below) to list
deployed workspaces in `../deployment/` and check for active Slurm jobs
**before** asking the user to confirm their teardown scope (or before running
any `gcluster destroy` command):

```bash
# 1. List deployed Cluster Toolkit workspaces to identify the exact deployment name(s)
cd <cluster-toolkit-root>/community/examples/alphaevolve
ls -d ../deployment/*

# 2. List active Slurm jobs on the target cluster's login node over IAP SSH
gcloud compute ssh "${SLURM_CLUSTER_NAME}-login-001" \
  --zone="${ZONE}" \
  --project="${PROJECT_ID}" \
  --tunnel-through-iap \
  --command='squeue --me -o "%.10i %.28j %.10P %.8T %.10M %N"'

# 3. Cancel active AlphaEvolve Slurm jobs FIRST and remove current_experiment.json BEFORE running gcluster destroy!
gcloud compute ssh "${SLURM_CLUSTER_NAME}-login-001" \
  --zone="${ZONE}" \
  --project="${PROJECT_ID}" \
  --tunnel-through-iap \
  --command='scancel --me'
# Or cancel specific job IDs when sharing the user account across runs:
#   scancel <controller_job_id> <worker_job_id...>
gcloud storage rm "gs://${BUCKET_NAME}/${USER_EXPERIMENT_NAME}/current_experiment.json" || true
```

## Step 6.2: Execute Teardown Based on User's Confirmed Scope

Explain what resources will be destroyed under the selected scope and wait for
explicit user confirmation before executing `gcluster destroy` (unless the user
has already explicitly confirmed the scope and authorized immediate execution).

### Scope 1: Destroy Only the Slurm Experiment Cluster (`alpha-evolve-slurm`)

1.  **Explain What This Destroys**:
    -   Private Slurm v6 VPC, Cloud NAT, `slurmrestd_fw` firewall rules,
        controller VM, login VM, and dynamic `aectrl` / evaluator nodesets.
    -   Per-experiment Artifact Registry repository
        (`ae-slm-${user_experiment_name}-repo`) and its container images.
    -   Evaluator (`eval-sa`), Slurm management (`mgmt`), and login (`login`)
        service accounts and their IAM bindings (including conditional bucket
        IAM on `gs://${BUCKET_NAME}`).
    -   Per-experiment Pub/Sub pull subscription
        (`ae-slm-${user_experiment_name}-subscription`).
    -   Staged `variables.env` object and the
        `${user_experiment_name}_USER_EXPERIMENT_NAME` entry in Compute Engine
        Project Metadata.
    -   *Preserved*: All shared base infrastructure (`alpha-evolve-infra`), any
        other running AlphaEvolve experiments, and the experiment's output
        artifacts in `gs://${BUCKET_NAME}/${USER_EXPERIMENT_NAME}/`
        (`results.csv`, `archive/`, `logs/`, `results/`).
2.  **Run Slurm Experiment Teardown (after active Slurm jobs for this experiment
    are canceled)**:

```bash
# Run from <cluster-toolkit-root>/community/examples/alphaevolve
cd <cluster-toolkit-root>/community/examples/alphaevolve
gcluster destroy "../deployment/ae-slm-${USER_EXPERIMENT_NAME}"
```

3.  **Optional GCS Experiment Folder Cleanup**: Ask the user if they want to
    keep their archived results in
    `gs://${BUCKET_NAME}/${USER_EXPERIMENT_NAME}/` or delete the GCS folder as
    well (`gcloud storage rm -r "gs://${BUCKET_NAME}/${USER_EXPERIMENT_NAME}"`).

### Scope 2: Destroy Both the Experiment(s) and Base Infrastructure (`alpha-evolve-infra`)

1.  **Enforce Strict 3-Step Destruction Order (Active AlphaEvolve Jobs First ->
    Experiments Second -> Base Infra Third)**:
    -   **Step A**: For every `ae-slm-*` workspace listed in `../deployment/`,
        cancel active Slurm jobs (`scancel`) on its login node and clean
        `gs://${BUCKET_NAME}/${USER_EXPERIMENT_NAME}/current_experiment.json`
        **first**, before any `gcluster destroy` call. If any `ae-exp-*` Cloud
        Batch workspace also exists, stop its active AlphaEvolve Cloud Batch
        jobs (`gcloud batch jobs delete` scoped to that experiment prefix —
        never delete unrelated Cloud Batch jobs in the project).
    -   **Step B**: Destroy **all** `alpha-evolve-slurm` (`ae-slm-*`) and
        `alpha-evolve-experiment` (`ae-exp-*`) deployment workspaces **second**
        (or delegate `ae-exp-*` workspaces to `alphaevolve-experiment-deployer`).
        Because both experiment modes reference the shared Pub/Sub topic, shared
        Artifact Registry base image, controller service account (`ctrl-sa`),
        and shared GCS bucket resources, tearing down all experiments before
        base infrastructure prevents dependency or IAM cleanup conflicts.
    -   **Step C**: Destroy `alpha-evolve-infra` **third**.
2.  **Explain What This Destroys**:
    -   Everything in Scope 1 for every deployed experiment.
    -   Shared Artifact Registry (`${infra_deployment_name}-repo`), including
        `alpha-evolve-base:latest`.
    -   Controller and Cloud Build Service Accounts (`ctrl-sa`, `build-sa`) and
        their IAM bindings.
    -   Shared Pub/Sub topic (`${infra_deployment_name}-batch-notifications`).
    -   AlphaEvolve Discovery Engine
        (`${infra_deployment_name}-experiment-engine`) and `default_assistant`.
    -   Vertex AI Colab Enterprise runtime, runtime template, and staged
        `config/` and `notebook/` files in GCS.
    -   *Preserved by Default*: The GCS bucket itself (`gs://${BUCKET_NAME}`) is
        passed as `existing_bucket_name` and is not deleted by
        `gcluster destroy` so historical experiment results remain safe.
3.  **Run Full Teardown in Strict Sequence**:

```bash
# Step A: Cancel active Slurm jobs and remove current_experiment.json FIRST (before gcluster destroy)
gcloud compute ssh "${SLURM_CLUSTER_NAME}-login-001" \
  --zone="${ZONE}" \
  --project="${PROJECT_ID}" \
  --tunnel-through-iap \
  --command='scancel --me'
gcloud storage rm "gs://${BUCKET_NAME}/${USER_EXPERIMENT_NAME}/current_experiment.json" || true

cd <cluster-toolkit-root>/community/examples/alphaevolve

# Step B: Destroy all Slurm (ae-slm-*) and Cloud Batch (ae-exp-*) experiment workspaces SECOND
gcluster destroy "../deployment/ae-slm-${USER_EXPERIMENT_NAME}"
# Also destroy any remaining ae-slm-* and ae-exp-* workspaces before Step C

# Step C: Destroy the shared base infrastructure workspace THIRD
gcluster destroy "../deployment/${INFRA_DEPLOYMENT_NAME:-alpha-evolve-infra}"
```

4.  **Post-Destroy Verification & Optional Bucket Deletion**:
    -   Verify that Slurm VMs (`gcloud compute instances list --filter="name~^${SLURM_CLUSTER_NAME}"`),
        Artifact Registry repositories, Pub/Sub topic/subscriptions, service
        accounts, and Colab runtime have been removed.
    -   Ask the user whether they want to retain `gs://${BUCKET_NAME}` for its
        saved experiment archives or permanently delete the bucket
        (`gcloud storage rm -r "gs://${BUCKET_NAME}"`).
