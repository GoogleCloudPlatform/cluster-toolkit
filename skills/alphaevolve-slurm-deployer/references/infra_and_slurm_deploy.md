# Infrastructure Inspection and Slurm Experiment Deployment Commands

## Phase 2: Base Infrastructure Inspection & Deployment Commands

### Step 2.2: Inspect GCP Resources If the User Is Unsure (or to Validate Existing Infra)

If the user is unsure whether the base infrastructure is already deployed, or
after deploying `alpha-evolve-infra.yaml`, run the following non-destructive
inspection commands on a single line each to check all 7 resource groups created
by `alpha-evolve-infra.yaml` (plus the mandatory Uniform Bucket-Level Access
check required by `alpha-evolve-slurm.yaml`):

1.  **Required GCP APIs**: Verify all 11 platform APIs are enabled:

```bash
gcloud services list --enabled --project="${PROJECT_ID}" --filter="config.name:(cloudresourcemanager.googleapis.com OR serviceusage.googleapis.com OR iam.googleapis.com OR compute.googleapis.com OR batch.googleapis.com OR pubsub.googleapis.com OR storage.googleapis.com OR artifactregistry.googleapis.com OR cloudbuild.googleapis.com OR discoveryengine.googleapis.com OR aiplatform.googleapis.com)" --format="value(config.name)"
```

2.  **GCS Bucket, Mandatory UBLA Check & Staged Infrastructure Configuration
    Files**: Verify the bucket has **Uniform Bucket-Level Access (UBLA)**
    enabled (required by `alpha-evolve-slurm.yaml` for prefix-scoped conditional
    IAM bindings) and contains the baseline environment keystore
    (`config/variables-infra.env`), templates, and runner notebook staged by
    `alpha-evolve-infra.yaml`:

```bash
gcloud storage buckets describe "gs://${BUCKET_NAME}" --project="${PROJECT_ID}" --format="table(name,location,uniform_bucket_level_access)"
gcloud storage ls "gs://${BUCKET_NAME}/config/variables-infra.env" "gs://${BUCKET_NAME}/config/requirements.txt" "gs://${BUCKET_NAME}/config/controller-batch.yaml" "gs://${BUCKET_NAME}/config/validation-batch.yaml" "gs://${BUCKET_NAME}/notebook/run_notebook.ipynb"
```

3.  **Shared Artifact Registry Repository**: Check that the Docker repository
    `${INFRA_DEPLOYMENT_NAME}-repo` (default `alpha-evolve-infra-repo`) exists
    in `${REGION}`:

```bash
gcloud artifacts repositories describe "${INFRA_DEPLOYMENT_NAME:-alpha-evolve-infra}-repo" --location="${REGION}" --project="${PROJECT_ID}"
```

4.  **Service Accounts (Controller & Cloud Build)**: Verify the specialized
    service accounts (`ctrl-sa` and `build-sa`) exist:

```bash
gcloud iam service-accounts list --project="${PROJECT_ID}" --filter="email:(ctrl-sa OR build-sa)" --format="table(displayName,email)"
```

5.  **Pub/Sub Batch Notification Topic**: Verify the shared notification topic
    `${INFRA_DEPLOYMENT_NAME}-batch-notifications` exists:

```bash
gcloud pubsub topics describe "${INFRA_DEPLOYMENT_NAME:-alpha-evolve-infra}-batch-notifications" --project="${PROJECT_ID}"
```

6.  **AlphaEvolve Discovery Engine & Assistant**: Verify the Discovery Engine
    (`${INFRA_DEPLOYMENT_NAME}-experiment-engine`) and `default_assistant` exist
    under `locations/global/collections/default_collection`:

```bash
TOKEN=$(gcloud auth application-default print-access-token)
ENGINE_ID="${INFRA_DEPLOYMENT_NAME:-alpha-evolve-infra}-experiment-engine"
curl -s -H "Authorization: Bearer ${TOKEN}" -H "X-Goog-User-Project: ${PROJECT_ID}" "https://discoveryengine.googleapis.com/v1alpha/projects/${PROJECT_ID}/locations/global/collections/default_collection/engines/${ENGINE_ID}/assistants/default_assistant"
```

7.  **Vertex AI Colab Enterprise Runtime & Template**: Check for the provisioned
    Colab runtime template and runtime in `${REGION}`:

```bash
gcloud colab runtime-templates list --region="${REGION}" --project="${PROJECT_ID}"
gcloud colab runtimes list --region="${REGION}" --project="${PROJECT_ID}"
```

Report a clear status table to the user showing which of the 7 components are
present and healthy versus missing (plus UBLA status on `gs://${BUCKET_NAME}`):

-   **If all 7 components are present and healthy AND UBLA is `True`**:
    Explicitly confirm that the base infrastructure is already deployed, skip
    `gcluster deploy alpha-evolve-infra.yaml`, and immediately transition to
    **Phase 3** by asking the user for (or confirming) their Slurm experiment
    deployment parameters (`user_experiment_name`, `slurm_cluster_name`,
    `example_dir`, `eval_machine_type`, `eval_disk_type`, `slurm_nodes`,
    `slurm_ntasks_per_node`, `slurm_cpus_per_task`, `slurm_mem`,
    `max_programs_evaluated`, `max_programs_generated`, and `concurrency`).
-   **If UBLA is disabled (`False` or empty)** on an existing bucket: **Stop**
    before running `gcluster deploy alpha-evolve-slurm.yaml`. Explain that
    `evaluator-bucket-iam` requires UBLA for prefix-scoped conditional IAM
    bindings, disclose the shared-bucket object-name listing trade-off (Cloud
    Storage IAM allow policies do not support `objectListPrefix`, so object
    names across the shared bucket are listable while reads/writes stay
    prefix-scoped; suggest a dedicated UBLA bucket if cross-experiment listing
    isolation is required), warn that enabling UBLA disables object ACLs and
    becomes **irreversible after 90 days**, and wait for explicit user
    confirmation before running:

```bash
gcloud storage buckets update "gs://${BUCKET_NAME}" --project="${PROJECT_ID}" --uniform-bucket-level-access
```

-   **If any components are missing**: Proceed to **Step 2.3** to deploy the
    base infrastructure.

### Step 2.3: Deploy Base Infrastructure (If Missing or Incomplete)

If the base infrastructure is not yet deployed:

1.  Ask the user for `USER_EMAIL` (`runtime_user_email`, e.g.,
    `user@example.com` for the Colab Enterprise runtime), verify Cluster Toolkit
    `v1.108.0` or later is installed (`gcluster --version`), and confirm the
    path to their local `community/examples/alphaevolve` directory in `cluster-toolkit`
    (since `gcluster deploy` runs from `community/examples/alphaevolve/`, separate
    from `hpc-solutions/solutions/alphaevolve/`).
2.  Verify Application Default Credentials (ADC) are active
    (`gcloud auth application-default print-access-token`) and ensure the GCS
    bucket exists (creating it with `--uniform-bucket-level-access` when new, as
    required by `alpha-evolve-slurm.yaml`):

```bash
gcloud storage buckets describe "gs://${BUCKET_NAME}" --project="${PROJECT_ID}" --format="table(name,location,uniform_bucket_level_access)" || \
  gcloud storage buckets create "gs://${BUCKET_NAME}" --project="${PROJECT_ID}" --location="${REGION}" --public-access-prevention --uniform-bucket-level-access
```

3.  **Summarize & Confirm Before Deploying**: Present the exact base
    infrastructure deployment command (run from
    `<cluster-toolkit-root>/community/examples/alphaevolve/`) to the user,
    summarize what `alpha-evolve-infra.yaml` provisions (the 7 resource groups
    above), and **ask for explicit user confirmation before executing
    `gcluster deploy alpha-evolve-infra.yaml`**:

```bash
cd <cluster-toolkit-root>/community/examples/alphaevolve
gcluster deploy alpha-evolve-infra.yaml \
  -d alpha-evolve-deployment.yaml \
  -o ../deployment \
  --vars project_id="${PROJECT_ID}" \
  --vars region="${REGION}" \
  --vars existing_bucket_name="${BUCKET_NAME}" \
  --vars runtime_user_email="${USER_EMAIL}" \
  -w
```

Wait for the user's explicit confirmation before running the deployment command.

4.  **Post-Deployment Validation (After User Confirms & Deployment Completes)**:
    Immediately re-run the 7-point inspection checklist (including UBLA) in Step
    2.2 to confirm that `config/variables-infra.env`, the Artifact Registry
    repository, the Pub/Sub topic, the Discovery Engine assistant, and the Colab
    runtime were all created cleanly.

## Phase 3: Slurm Hardware Matrix & Experiment Deployment Commands

### Supported Machine Types, Disks, Images, and Spot VMs

`slurm_instance_image` defaults to
`{family: aci-cpu-rocky-linux-9-slurm-2605-amd64, project: advanced-compute-images}`
and is pinned across controller, login, `aectrl`, and (by default)
`eval_nodeset`. Put map/list overrides (`eval_advanced_machine_features` when
passing `null`, `slurm_instance_image`, `eval_instance_image`,
`eval_guest_accelerator`) in a `-d` deployment YAML file.

| Machine Class | Supported | Required Settings & Constraints |
| :--- | :---: | :--- |
| **x86\_64 CPU with SMT** (`n2-*`, `n2d-*`, `c2-*`, `c3-*`, `c4-*`) | Yes | Set `eval_machine_type`. For `c3-*` and `c4-*` (reject `pd-standard`), set `eval_disk_type=hyperdisk-balanced` (`pd-balanced` and `pd-ssd` also work on `c3-*`). Default `eval_advanced_machine_features: {threads_per_core: 1}` exposes **physical cores** (half of vCPUs, e.g., `n2-standard-4` exposes `2` Slurm CPUs). Keep `slurm_ntasks_per_node * slurm_cpus_per_task <= physical cores`. |
| **x86\_64 non-SMT / shared-core CPU** (`h3-*`, `t2d-*`, shared-core `e2-*`) | With config | Compute Engine rejects `threads_per_core: 1` on these shapes, and `schedmd-slurm-gcp-v6-nodeset` enables it by default if omitted. Set `eval_advanced_machine_features: {threads_per_core: null}` in a `-d` file (or pass `--vars eval_advanced_machine_features={}`). Never use a top-level `null` variable (`gcluster` rejects it as unset). For `h3-*` (rejects `pd-standard` and `pd-ssd`), set `eval_disk_type=hyperdisk-balanced` or `pd-balanced`. |
| **GPU VMs** (`g2-*`, `a2-*`, `a3-*`, `a4-*`, or `n1-*` + GPU) | Custom image | Set `eval_machine_type`, `slurm_gpus > 0`, and a valid `eval_disk_type`: `pd-balanced` or `pd-ssd` for `g2-*` (rejects both `pd-standard` and `hyperdisk-balanced`); `hyperdisk-balanced` for `a3-*` and `a4-*` (`pd-balanced` / `pd-ssd` also work on `a3-highgpu-*` and `a3-megagpu-*`; `a2-*` and `n1-*` accept default `pd-standard`). Build a custom image derived from `family: aci-gpu-u2404-slurm-2605-cuda-132-nvidia-595-amd64` (`project: advanced-compute-images`) with `apptainer` preinstalled (`install_apptainer.sh` fails fast without `dnf` on Ubuntu), point `eval_instance_image` to it, and set `eval_instance_image_custom: true` (plus a CUDA-compatible Debian/Ubuntu `base_evaluator_image` if needed). Set `eval_guest_accelerator` (e.g., `[{type: nvidia-tesla-t4, count: 1}]`) **only** for `n1-*`; leave `[]` for fixed-GPU shapes. Multi-NIC / reservation-bound shapes (`a3-megagpu-*`, `a3-ultragpu-*`, `a4-*`) also require customizing `eval_nodeset` networking (`additional_networks`) and reservations in `alpha-evolve-slurm.yaml`. |
| **ARM64 CPU** (`c4a-*`, `t2a-*`) | Custom image | Requires a custom `arm64` image matching `slurm_instance_image`'s Slurm 2605 version with `apptainer` preinstalled, `eval_instance_image_custom: true`, `eval_advanced_machine_features: {threads_per_core: null}` in a `-d` file (or `--vars eval_advanced_machine_features={}`), `eval_disk_type=hyperdisk-balanced` for `c4a-*` (`t2a-*` accepts `pd-standard`/`pd-balanced`/`pd-ssd` and rejects `hyperdisk-balanced`), and an `arm64` **evaluator** image (customizing `cloud-build.yaml.tfpl` while keeping the controller image `amd64` for `n2-standard-4` `aectrl`). Pre-stage the `arm64` `.sif` under shared `/home` via `apptainer pull --arch arm64` using Artifact Registry credentials from an `aectrl` or evaluator Slurm allocation (`slurm_login` lacks `apptainer` and `artifactregistry.reader`) — or copy it there — and pass that expanded absolute path at submit time via `sbatch --export=ALL,_EVALUATOR_SIF_PATH=/home/{user}/.ae_images/{exp}-evaluator-arm64.sif` (or customize `community/examples/alphaevolve/scripts/controller-slurm.sh` to pass `--arch arm64` for the evaluator pull). |
| **TPU** (`v5e`, `v6e`) | No | Not supported on Slurm blueprints. Use `alphaevolve-experiment-deployer` (`alpha-evolve-experiment.yaml`, Cloud Batch). |
| **Spot VMs** | Yes | Set `--vars eval_enable_spot_vm=true`. Jobs submit with `requeue: false` (`PreemptMode: CANCEL`); preemptions (`NODE_FAIL` / `PREEMPTED`) record `PREEMPTION_ERROR` with `score: None` cleanly without injecting `compile_success: 0.0`. |

> **Do Not Edit `eval_machine_type` In Place on an Active Partition**: Changing
> `eval_machine_type` in place on an already-deployed Slurm partition can fail
> during live Slurm reconfiguration. When switching evaluator hardware shapes
> on a running cluster, add a new `slurm_partition` name (or destroy and
> redeploy the `ae-slm-*` cluster) instead of mutating the active partition
> shape in place.

### Step 3.2: Validate Command With the User & Explain What It Sets Up

Before executing `gcluster deploy`, display the exact command (run from
`<cluster-toolkit-root>/community/examples/alphaevolve/`) to the user and explain what
`alpha-evolve-slurm.yaml` provisions under the hood:

1.  **Per-Experiment Artifact Registry & Service Accounts**: Dedicated Docker
    repo `ae-slm-${USER_EXPERIMENT_NAME}-repo`, `eval-sa`
    (`artifactregistry.reader`, `logging.logWriter`), `mgmt`
    (`compute.instanceAdmin.v1`, `logging.logWriter`,
    `monitoring.metricWriter`), and `login` (`logging.logWriter`), plus
    `nodeset-sa-user-iam` granting `mgmt` `roles/iam.serviceAccountUser` on
    `ctrl-sa` and `eval-sa`.
2.  **UBLA Conditional Bucket IAM (`evaluator-bucket-iam`)**: Read-only
    `roles/storage.objectViewer` on `source/`, `data/`, `.ae_slurm_meta/` (plus
    bucket-level listing for `gcsfuse` `only_dir`) and read-write
    `roles/storage.objectUser` on `<programs_dir>/` and `logs/`, including
    matching `folders/` prefixes required by `gcsfuse` 4.x `GetStorageLayout`
    even on flat-namespace buckets.
3.  **Smart Container Builds via Cloud Build (`build/cloud-build.yaml.tfpl`)**:
    -   Checks if the shared vanilla base image (`alpha-evolve-base:latest`,
        containing Python 3.12, `uv`, build tools, and
        `google_framework/alpha_evolve`) already exists in the base Artifact
        Registry with a matching SHA-256 content hash; builds and caches it only
        on first run or when framework files change.
    -   Builds and pushes the controller image
        (`${user_experiment_name}-controller:latest`, bundling
        `/app/eval-slurm.sh`) and the experiment-specific evaluator image
        (`${user_experiment_name}-evaluator:latest` using
        `evaluator.Dockerfile`).
4.  **Source Staging, Filtered Pub/Sub, `variables.env` & Project Metadata**:
    Syncs experiment sources to
    `gs://${BUCKET_NAME}/${USER_EXPERIMENT_NAME}/source/`, creates
    `ae-slm-${USER_EXPERIMENT_NAME}-subscription` on
    `${INFRA_DEPLOYMENT_NAME}-batch-notifications` filtered by
    `hasPrefix(attributes.JobName, "slurm/ae-slm-${USER_EXPERIMENT_NAME}-workers-")`,
    writes `variables.env` (`_EVALUATION_MODE="slurm"`,
    `_SLURM_CONTAINER_RUNTIME="apptainer"`,
    `_SLURM_REST_URL="http://${SLURM_CLUSTER_NAME}-controller:6842"`,
    `_SLURM_ALLOW_INSECURE_HTTP="true"`), and registers
    `${USER_EXPERIMENT_NAME}_USER_EXPERIMENT_NAME` in Compute Engine Project
    Metadata.
5.  **Private VPC & Slurm v6 Cluster**: VPC with Cloud NAT and IAP SSH ingress,
    `slurmrestd_fw` ingress rules on TCP `6842` (priority `900` allow `ctrl-sa`
    -> `mgmt`; priority `950` deny `0.0.0.0/0` -> `mgmt`), `shared_bucket_fs`
    on `aectrl`, five split RO/RW `eval_*_fs` `gcsfuse` mounts on evaluator
    nodes (without `nofail` due to `gcsfuse/4.0.0` `EINVAL`), dynamic `aectrl`
    (`n2-standard-4`, suspend `300s`) and evaluator partitions, root-owned
    `/etc/alphaevolve/slurm_epilog.env`, `epilog_pubsub.sh`, and
    `/opt/alphaevolve/controller-slurm.sh` on `${SLURM_CLUSTER_NAME}-login-001`.

If any user-supplied parameter triggers a naming guardrail, machine-shape
override, or provisioning trade-off (for example, `eval_enable_spot_vm=true`),
explicitly surface it alongside the deployment command before waiting for
confirmation.

#### Custom Local Experiment Prerequisite (Mode 2)

When `is_example_dir_local=true`, switch `stage-experiment-source` under
`group: experiment-setup` in `community/examples/alphaevolve/alpha-evolve-slurm.yaml`
from `community/modules/file-system/gcs-sync` to
`community/modules/file-system/gcs-objects`:

```yaml
  - id: stage-experiment-source
    source: community/modules/file-system/gcs-objects
    settings:
      bucket_name: $(vars.existing_bucket_name)
      directories:
        - source_path: "$(vars.example_dir)"
          destination_path: $(vars.user_experiment_name)/source
```

#### Example Command (Mode 1 - Remote Git Example)

```bash
cd <cluster-toolkit-root>/community/examples/alphaevolve
gcluster deploy alpha-evolve-slurm.yaml \
  -d alpha-evolve-deployment.yaml \
  -o ../deployment \
  --vars project_id="${PROJECT_ID}" \
  --vars region="${REGION}" \
  --vars zone="${ZONE}" \
  --vars existing_bucket_name="${BUCKET_NAME}" \
  --vars user_experiment_name="${USER_EXPERIMENT_NAME}" \
  --vars slurm_cluster_name="${SLURM_CLUSTER_NAME}" \
  --vars example_dir="${EXAMPLE_DIR}" \
  --vars eval_machine_type="${EVAL_MACHINE_TYPE:-n2-standard-4}" \
  --vars eval_disk_type="${EVAL_DISK_TYPE:-pd-standard}" \
  --vars eval_max_nodes="${EVAL_MAX_NODES:-16}" \
  --vars slurm_nodes="${SLURM_NODES:-1}" \
  --vars slurm_ntasks_per_node="${SLURM_NTASKS_PER_NODE:-1}" \
  --vars slurm_cpus_per_task="${SLURM_CPUS_PER_TASK:-2}" \
  --vars slurm_mem="${SLURM_MEM:-8G}" \
  --vars concurrency="${CONCURRENCY:-4}" \
  --vars max_programs_evaluated="${MAX_EVALUATED:-20}" \
  --vars max_programs_generated="${MAX_GENERATED:-100}" \
  -w
```

*(For a fast initial smoke test, pass `--vars max_programs_evaluated=2 --vars
max_programs_generated=10` here rather than overriding via `sbatch --export`,
because `controller-slurm.sh` loads `variables.env` on top of exported env
vars.)*

#### Example Command (Mode 2 - Custom Local Experiment)

After updating `stage-experiment-source` to `gcs-objects` above, pass:

```bash
  --vars is_example_dir_local=true \
  --vars example_dir="/absolute/path/to/custom_experiment"
```

If both the framework and experiment live only locally, also pass
`--vars repo_url="''"` and
`--vars cloud_build_dir="/absolute/path/to/hpc-solutions/solutions/alphaevolve"`.

#### Sample `-d slurm-overrides.yaml` for Non-SMT or Custom GPU Image

```yaml
vars:
  eval_advanced_machine_features:
    threads_per_core: null
  # For GPU VMs (omit threads_per_core: null on SMT GPU shapes like g2-*):
  # eval_instance_image:
  #   family: my-gpu-slurm-2605-apptainer
  #   project: my-gcp-project
  # eval_instance_image_custom: true
  # eval_disk_type: pd-balanced
  # slurm_gpus: 1
```
