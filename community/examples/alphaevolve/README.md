# AlphaEvolve Blueprints

This directory contains declarative [Cluster Toolkit (`gcluster`)](https://docs.cloud.google.com/cluster-toolkit/docs/setup/configure-environment) blueprints for deploying and managing the cloud infrastructure required for running scalable AlphaEvolve evolutionary code optimization experiments on Google Cloud.

The core Python framework, user examples, and evaluator modules are located in [`solutions/alphaevolve`](https://github.com/GoogleCloudPlatform/hpc-solutions/tree/main/solutions/alphaevolve) in the [Google Cloud HPC Solutions](https://github.com/GoogleCloudPlatform/hpc-solutions) repository.

The solution uses the AlphaEvolve API of **Gemini Enterprise** (see [Supported Models](https://docs.cloud.google.com/gemini/enterprise/docs/alphaevolve/reference-guide/api-reference#supported-models)).

---

## What the solution provides

The solution provides an end-to-end flow for the configuration, deployment, and execution of the infrastructure required for AlphaEvolve optimization problems:

* **Configure**: Define the overall configuration of the cloud environment (e.g., region, VM type, consumption model, etc.). These settings are configured in the [`alpha-evolve-deployment.yaml`](alpha-evolve-deployment.yaml) file.
* **Deploy the Base Infrastructure**: Use Cluster Toolkit to deploy the base infrastructure required for running optimizations. In this step, necessary APIs are activated, service accounts set up, a shared Artifact Registry repository created for the base container image, a Pub/Sub topic created, and a Vertex AI Colab Enterprise runtime provisioned. This base infrastructure can be reused for multiple optimization problems. The infrastructure-as-code for this is defined in [`alpha-evolve-infra.yaml`](alpha-evolve-infra.yaml).
* **Configure the Software Environment**: Configure and deploy the software environment for your specific optimization problem using either [`alpha-evolve-experiment.yaml`](alpha-evolve-experiment.yaml) (Cloud Batch) or [`alpha-evolve-slurm.yaml`](alpha-evolve-slurm.yaml) (dedicated private Slurm v6 cluster). Both use Cluster Toolkit (which invokes Cloud Build and Artifact Registry) to build container images inheriting from the pre-built shared vanilla base image (`alpha-evolve-base:latest`), making experiment container builds fast (2–3 seconds) and cleanly isolating dependencies.

The solution expects a pre-configured GCS bucket where it will store the experiment artifacts. This allows you to tear down the infrastructure when not in use.

## Blueprints Overview

The solution splits infrastructure into reusable base components and per-experiment software environments:

* **[`alpha-evolve-deployment.yaml`](alpha-evolve-deployment.yaml)**: Global configuration settings for your cloud environment (project, region, bucket, and Git repository attributes).
* **[`alpha-evolve-infra.yaml`](alpha-evolve-infra.yaml)**: Deploys the reusable base infrastructure required for running optimizations:
  * Activates required GCP APIs (Gemini Enterprise / Discovery Engine, Cloud Batch, Pub/Sub, Artifact Registry, Cloud Build, Vertex AI / Colab Enterprise).
  * Configures dedicated Service Accounts and IAM permissions.
  * Creates a shared Artifact Registry repository for storing the base container image (`alpha-evolve-base:latest`).
  * Creates Pub/Sub notification topics for job tracking.
  * Provisions a Vertex AI Colab Enterprise custom runtime.
* **[`alpha-evolve-experiment.yaml`](alpha-evolve-experiment.yaml)**: Builds and stages the software environment for a specific optimization problem running on **Cloud Batch**:
  * Invokes Cloud Build to build and cache the shared base container image (`alpha-evolve-base:latest`) on first run, and constructs problem-specific controller and evaluator container images inheriting from it.
  * Generates and stages Batch job execution templates and environment configurations to Cloud Storage (GCS).
  * Creates Pub/Sub subscriptions for tracking experiment worker events.
* **[`alpha-evolve-slurm.yaml`](alpha-evolve-slurm.yaml)**: Alternative per-experiment blueprint that runs the same AlphaEvolve framework on a private **Slurm** cluster (using `slurmrestd` with JWT auth, Apptainer containers, `srun --mpi=pmix`, and a compute-node Pub/Sub epilog). Reuses the base infrastructure from `alpha-evolve-infra.yaml`. See [Slurm Execution Mode](#slurm-execution-mode-alternative-to-cloud-batch).

---

## Getting Started

### Prerequisites

Ensure you have:

* **Google Cloud SDK** installed:
  * If not installed, follow the [Google Cloud SDK Installation Guide](https://cloud.google.com/sdk/docs/install).
  * For standard Linux distributions (like Debian/Ubuntu), you can use: `sudo apt-get install google-cloud-cli`.
* **Cluster Toolkit (`gcluster`) v1.109.0 or later** installed:
  * For detailed instructions, see the [Cluster Toolkit Documentation](https://docs.cloud.google.com/cluster-toolkit/docs/setup/configure-environment).
  * Verify your installed version with:

    ```bash
    gcluster --version
    ```

  * **Note**: To run `gcluster` from any directory, add the directory containing the `gcluster` binary to your `PATH`. For example:

    ```bash
    export PATH=$PATH:/path/to/cluster-toolkit
    ```

    You can add this line to your `~/.bashrc` (or equivalent) to make it permanent.
* **Your Project ID** added to the AlphaEvolve allow-list.
* **User IAM Permissions**: The Colab notebook runs with user privileges. Users executing the notebook need **GCS Read/Write Access** on the bucket (`roles/storage.objectUser`) as well as **Batch Job Editor** (`roles/batch.jobsEditor`) permissions.

### Billing Info

> **WARNING**: The following resources will be deployed as part of this solution. Billing accrual may occur as resources are created and used.

* Gemini Enterprise (Discovery Engine)
* Cloud Build
* Cloud Batch
* Artifact Registry
* Cloud Storage
* Compute Engine
* Pub/Sub
* Vertex AI (Colab Enterprise)

To get more information on pricing, see the [pricing page](https://cloud.google.com/products/pricing).

---

## Deploying the Solution with a Preconfigured Example

Follow these steps to deploy the solution for one of the preconfigured examples.

### Authenticate

Make sure that you are logged in to [ADC](https://cloud.google.com/docs/authentication/provide-credentials-adc):

```bash
gcloud auth application-default login
```

### Set up your environment variables & create your GCS Bucket

Set the following environment variables to your desired values:

```bash
export PROJECT_ID=<YOUR_PROJECT_ID>
export REGION=<YOUR_REGION>             # e.g. us-central1
export BUCKET_NAME=<YOUR_BUCKET_NAME>   # must be globally unique
export USER_EMAIL=<YOUR_USER_EMAIL>     # Google Cloud user email (e.g. user@example.com) for Colab Enterprise runtime
```

And then create your GCS bucket (or if your bucket already exists and you plan to deploy Slurm mode, ensure Uniform Bucket-Level Access is enabled with `gcloud storage buckets update gs://${BUCKET_NAME} --uniform-bucket-level-access`):

```bash
gcloud storage buckets create gs://${BUCKET_NAME} --project=${PROJECT_ID} --location=${REGION} \
  --public-access-prevention --uniform-bucket-level-access
```

**IMPORTANT**: The bucket name has to be globally unique. If your first attempt fails, try another name.

### Deploy the Base Infrastructure

We use Cluster Toolkit to set up the base infrastructure (APIs, GCS bucket IAM, Pub/Sub, Artifact Registry, Discovery Engine, and the Colab Enterprise runtime).

```bash
gcluster deploy alpha-evolve-infra.yaml -d alpha-evolve-deployment.yaml -o ../deployment \
  --vars project_id=${PROJECT_ID} \
  --vars region=${REGION} \
  --vars existing_bucket_name=${BUCKET_NAME} \
  --vars runtime_user_email=${USER_EMAIL} \
  -w --auto-approve
```

**IMPORTANT**: The `gcluster deploy` command must be run from `community/examples/alphaevolve/` (the directory containing this README file) as shown in the example above.

> [!NOTE]
> **Upgrading an existing `alpha-evolve-infra` deployment (breaking change):** `alpha-evolve-infra.yaml` now sets three default `colab_labels` (`goog-packaged-solution`, `goog-ec-src`, `ae_component`) on the Colab Enterprise runtime template. Because Colab runtime template labels are immutable in Terraform (`ForceNew`), and **no prior Cluster Toolkit release set these labels**, redeploying on any existing Cluster Toolkit workspace replaces the Colab Enterprise runtime VM, wiping local files outside `/data` (GCS data under `/data` is preserved). Before redeploying an existing Cluster Toolkit workspace, either back up local Colab files outside `/data` or set `colab_labels: {}` in a deployment YAML file (`-d`) to keep the current runtime unchanged. Only workspaces that already carry all three labels (for example, deployments created from this release onward, or from `GoogleCloudPlatform/hpc-solutions` after those labels were added) are unaffected — do **not** set `colab_labels: {}` on them, as removing existing labels also forces replacement.

When completed the output will look something like:

```text
2026-05-01T17:45:04Z Apply complete! Resources: 1 added, 0 changed, 0 destroyed.
2026-05-01T17:45:04Z: Collecting terraform outputs from /home/<user>/deployment/alpha-evolve-infra/colab
2026-05-01T17:45:04Z: Deployment group colab contains no artifacts to export
2026-05-01T17:45:04Z:
###############################
2026-05-01T17:45:04Z: Find instructions for cleanly destroying infrastructure and advanced manual
2026-05-01T17:45:04Z: deployment instructions at:
2026-05-01T17:45:04Z:
2026-05-01T17:45:04Z: /home/<user>/deployment/alpha-evolve-infra/instructions.txt
```

### Create the Software Environment for an experiment

We use Cluster Toolkit to create the software environment for an experiment, i.e., the container image that is used to run (and compile, if appropriate) your code. Under the hood, Cluster Toolkit will use Cloud Build to build the container image and store it in Artifact Registry.

#### Option A: Deploying with a Pre-shipped Example

Choose your example from the [pre-configured problems](https://github.com/GoogleCloudPlatform/hpc-solutions/tree/main/solutions/alphaevolve/user_examples) (e.g. `user_examples/circle_packing_cloud_batch` or `user_examples/adaptive_sort_cpp`):

```bash
export EXAMPLE_DIR=user_examples/circle_packing_cloud_batch    # or any other example directory of the examples above
```

And then run the following command (this will take several minutes to run as it needs to build the container image):

```bash
gcluster deploy alpha-evolve-experiment.yaml -d alpha-evolve-deployment.yaml -o ../deployment \
  --vars project_id=${PROJECT_ID} \
  --vars region=${REGION} \
  --vars existing_bucket_name=${BUCKET_NAME} \
  --vars example_dir=${EXAMPLE_DIR} \
  -w --auto-approve
```

#### Option B: Deploying with a Custom Local Experiment

When deploying your own custom experiment developed locally on your build machine (not in the remote Git repository):

1. In [`alpha-evolve-experiment.yaml`](alpha-evolve-experiment.yaml), switch `stage-experiment-source` under `group: experiment-setup` from `file-system/gcs-sync` to `file-system/gcs-objects`:

   ```yaml
   - group: experiment-setup
     modules:
     - id: stage-experiment-source
       source: community/modules/file-system/gcs-objects
       settings:
         bucket_name: $(vars.existing_bucket_name)
         directories:
         - source_path: $(vars.example_dir)
           destination_path: $(vars.user_experiment_name)/source
   ```

2. Pass the full directory path to `example_dir` and set `is_example_dir_local=true` on the CLI:

   ```bash
   gcluster deploy alpha-evolve-experiment.yaml -d alpha-evolve-deployment.yaml -o ../deployment \
     --vars project_id=${PROJECT_ID} \
     --vars region=${REGION} \
     --vars existing_bucket_name=${BUCKET_NAME} \
     --vars example_dir="/absolute/path/to/my_custom_exp/" \
     --vars is_example_dir_local=true \
     --vars user_experiment_name="my-custom-exp" \
     -w --auto-approve
   ```

   Cloud Build automatically packages and uploads your local directory as a build overlay to build container images in the cloud, while `gcs-objects` uploads your local source files directly to Cloud Storage.

> **IMPORTANT**
> The `gcluster deploy` command must be run from `community/examples/alphaevolve/` (the directory containing this README file) as shown in the example above.

When complete, the output will look something like:

```text

====================================================================
==== How to run your experiment in the Notebook ====
All configurations have been natively saved to GCS under: gs://<bucket_name>/<user_experiment_name>/

Please open the Jupyter Notebook and follow these steps under the 'Show how change experiment run' section:

1. Go to the section: 'Adjust environment variables on the Notebook'.
2. Run the interactive cell: 'Run this cell to specify the experiment...'.
3. Select the option corresponding to: '<user_experiment_name>'.
   This will dynamically load all of your GCS environment variables!
====================================================================
2026-05-01T18:13:29Z module.show-instructions.null_resource.gcloud_commands (local-exec): + printf %b $';33m====================================================================\n==== How to run your experiment in the Notebook ====\nAll configurations have been natively saved to GCS under: gs://<bucket_name>/<user_experiment_name>/\n\nPlease open the Jupyter Notebook and follow these steps under the \'Show how change experiment run\' section:\n\n1. Go to the section: \'Adjust environment variables on the Notebook\'.\n2. Run the interactive cell: \'Run this cell to specify the experiment...\'.\n3. Select the option corresponding to: \'<user_experiment_name>\'.\n   This will dynamically load all of your GCS environment variables!\n====================================================================\033[0m\n'
2026-05-01T18:13:29Z module.show-instructions.null_resource.gcloud_commands (local-exec): + echo 'All gcloud CREATE commands executed successfully for show-instructions.'
2026-05-01T18:13:29Z module.show-instructions.null_resource.gcloud_commands (local-exec): All gcloud CREATE commands executed successfully for show-instructions.
2026-05-01T18:13:29Z module.show-instructions.null_resource.gcloud_commands: Creation complete after 0s [id=1881624798606908193]

2026-05-01T18:13:29Z Apply complete! Resources: 1 added, 0 changed, 0 destroyed.
2026-05-01T18:13:29Z: Collecting terraform outputs from /home/<user>/deployment/ae-exp-experiment-1/instructions
2026-05-01T18:13:29Z: Deployment group instructions contains no artifacts to export
```

## Run the experiment

Now you can connect to Vertex AI Colab Enterprise and run the experiment.

1. **Open Vertex AI Colab Enterprise**:
   * Navigate to the Google Cloud Console and go to [**Vertex AI** -> **Colab Enterprise**](https://console.cloud.google.com/vertex-ai/colab/notebooks) (or direct link [here](https://console.cloud.google.com/vertex-ai/colab/notebooks)).
   * Make sure you have selected the correct **Project** and **Region** matching your deployment configuration.
2. **Import the notebook from Cloud Storage**:
   * Click the **Import** button (represented by an upload icon) at the top of the page.
   * In the **Import notebooks** dialog, select **Cloud Storage** as the import source.
   * Browse your GCS bucket (configured as `BUCKET_NAME` in your deployment) and select `notebook/run_notebook.ipynb` — or paste `<YOUR_BUCKET_NAME>/notebook/run_notebook.ipynb` directly (omit the `gs://` prefix in the text box).
   * Click **Import**. The notebook will now appear under your **My notebooks** list. Click on it to open it.
3. **Connect to your custom runtime**:
   * Open the notebook **before** running any cells (running a cell first will spin up an unconfigured `Default` runtime).
   * Click the **Connect** dropdown in the top-right corner of the Colab Enterprise interface and select **Connect to a runtime** -> **Connect to an existing runtime**.
   * Select the custom runtime provisioned by your deployment (e.g., `colab-alpha-evolve-infra-compute-colab-...-rt`).
   * Click **Connect**.
4. **Run the controller**:
   * Step through the cells sequentially from the top (do **not** click **Run all**, since a second tutorial section later in the notebook also contains a controller submission cell). The notebook verifies the `/data` GCS mount, discovers your deployed experiment, validates Cloud Batch and AlphaEvolve API connectivity, and submits the controller job.
5. **Validate Successful Run**:
   * You can monitor candidate scores and progress directly in the notebook cell execution output, specifically by executing cells under the 'Process Results Plot Optimization' section.
6. **Find Generated Code and Results**:
   * All candidate code files and corresponding JSON evaluation results are stored in the GCS bucket under the 'archive' folder, organized by individual program candidate. You can also view these from the Colab notebook by checking the `data/` directory.

---

## Slurm Execution Mode (Alternative to Cloud Batch)

Instead of `alpha-evolve-experiment.yaml` (Cloud Batch), you can deploy [`alpha-evolve-slurm.yaml`](alpha-evolve-slurm.yaml) on top of the same `alpha-evolve-infra.yaml` base deployment to evaluate candidates on a dedicated private Slurm cluster with Apptainer and native `srun --mpi=pmix`.

### Additional Prerequisites & Naming Limits

* **Base infrastructure deployed:** Run `alpha-evolve-infra.yaml` first (provides the Discovery Engine, Artifact Registry base image, Pub/Sub topic, and controller/build service accounts).
* **Login SSH IAM permissions and `ctrl-sa` trust boundary:** Users connecting to `<slurm_cluster_name>-login-001` over IAP SSH need `roles/iap.tunnelResourceAccessor` and `roles/compute.osLogin` (or `roles/compute.osAdminLogin`) on `<slurm_cluster_name>-login-001`, plus `roles/iam.serviceAccountUser` on the `<deployment_name>-login` service account. Because the `aectrl` partition is unrestricted and runs as the shared `<infra_deployment_name>-ctrl-sa` (which holds `roles/storage.objectUser` on the shared bucket plus project-level Batch and Discovery Engine roles), any user with SSH access to the login node can run `srun -p aectrl` and effectively holds `ctrl-sa` (including access to modify other experiments' `variables.env` and `config/variables-infra.env` files). Grant these roles only to trusted experiment owners, scoped to the login VM and `<deployment_name>-login` service account rather than project-wide; if you need multi-tenant isolation, restrict `aectrl` (for example, via `AllowGroups` in `controller_partition`'s `partition_conf`) or deploy a separate `alpha-evolve-infra` workspace.
* **Uniform Bucket-Level Access (UBLA):** Required on `existing_bucket_name` because `alpha-evolve-slurm.yaml` applies prefix-scoped conditional IAM bindings for the evaluator service account. (Because IAM allow policies do not support `objectListPrefix`, object *names* across the shared bucket are listable while reads/writes stay prefix-scoped; use a dedicated bucket if cross-experiment listing isolation is required.)
* **`user_experiment_name`:** Lowercase alphanumeric and hyphens, **<= 15 characters** (keeps `<deployment_name>-eval-sa` within GCP's 30-character service account ID limit). Must be unique across both Slurm and Cloud Batch deployments sharing `existing_bucket_name` (defaults to `slurm-exp-1` vs. Cloud Batch's `experiment-1`).
* **`slurm_cluster_name`:** Lowercase alphanumeric, **<= 10 characters**, unique per concurrent Slurm cluster.
* **`slurm_partition`:** Lowercase alphanumeric, **<= 14 characters** (default: `evalcpu`).

### Supported Machine Types, GPUs, and Spot VMs

| Machine Class | Supported | Notes / Required Variables |
| :--- | :---: | :--- |
| **x86\_64 CPU with SMT** (`n2-*`, `n2d-*`, `c2-*`, `c3-*`, `c4-*`) | Yes | Set `--vars eval_machine_type=<type>`. For `c3-*` and `c4-*` (which reject the default `pd-standard` boot disk), set `--vars eval_disk_type=hyperdisk-balanced` (`pd-balanced` and `pd-ssd` also work on `c3-*`). Because `eval_nodeset` defaults `eval_advanced_machine_features.threads_per_core` to `1`, Slurm allocates **physical cores** (half the vCPU count on SMT shapes — e.g., `n2-standard-4` exposes `2` Slurm CPUs, not `4`). Ensure `slurm_ntasks_per_node * slurm_cpus_per_task <= physical cores`. |
| **x86\_64 non-SMT / shared-core CPU** (`h3-*`, `t2d-*`, shared-core `e2-*`) | With config | Compute Engine rejects `threads_per_core: 1` on non-SMT (`h3-*`, `t2d-*`) and shared-core (`e2-micro`, `e2-small`, `e2-medium`) shapes, and removing `advanced_machine_features` does not disable it because `schedmd-slurm-gcp-v6-nodeset` defaults `threads_per_core` to `1`. Set `eval_advanced_machine_features: {threads_per_core: null}` in a `-d` deployment YAML file (or pass `--vars eval_advanced_machine_features={}`), and set `--vars eval_disk_type=hyperdisk-balanced` (or `pd-balanced`) for `h3-*`, which rejects `pd-standard` and `pd-ssd`. |
| **GPU VMs** (`g2-*`, `a2-*`, `a3-*`, `a4-*`, or `n1-*` + attached GPU) | With config | Set `eval_machine_type`, `slurm_gpus` (`> 0`), a compatible `eval_disk_type` (`pd-balanced` or `pd-ssd` for `g2-*`, which rejects both `pd-standard` and `hyperdisk-balanced`; `hyperdisk-balanced` for `a3-*` and `a4-*`; `pd-balanced` and `pd-ssd` also work on `a3-highgpu-*` and `a3-megagpu-*`; `a2-*` and `n1-*` accept the default `pd-standard`), and a GPU `eval_instance_image` matching `slurm_instance_image`'s Slurm version (e.g., `family: aci-gpu-u2404-slurm-2605-cuda-132-nvidia-595-amd64`, `project: advanced-compute-images`, leaving `eval_instance_image_custom: false` — `eval_startup` auto-installs and caches `apptainer` via `apt-get` on Ubuntu or `dnf` on Rocky/RHEL; set `eval_instance_image_custom: true` only when using a custom image with `apptainer` preinstalled, such as non-Rocky/non-Ubuntu distros). Because `aci-gpu-u2404-slurm-2605-cuda-132-nvidia-595-amd64` itself uses a 50 GB base image, consider setting `--vars eval_disk_size_gb=100` (or larger) when evaluators need extra local scratch space beyond the default `50` GB boot disk. Use a CUDA-compatible `base_evaluator_image` if required. For `n1-*` VMs, also set `eval_guest_accelerator` (e.g., `[{type: nvidia-tesla-t4, count: 1}]`); leave `[]` for fixed-GPU shapes (`g2`/`a2`/`a3`/`a4`). Multi-NIC / reservation-bound shapes (`a3-megagpu-*`, `a3-ultragpu-*`, `a4-*`) additionally require customizing `eval_nodeset` networking (`additional_networks`) and reservations in `alpha-evolve-slurm.yaml`. |
| **ARM64 CPU** (`c4a-*`, `t2a-*`) | Custom image | Requires a custom `arm64` `eval_instance_image` matching `slurm_instance_image`'s Slurm version with `apptainer` preinstalled, `eval_instance_image_custom: true`, `eval_advanced_machine_features: {threads_per_core: null}` in a `-d` file (or `--vars eval_advanced_machine_features={}`, since non-SMT ARM64 families reject `threads_per_core: 1`), `--vars eval_disk_type=hyperdisk-balanced` for `c4a-*` (`t2a-*` accepts `pd-standard`/`pd-balanced`/`pd-ssd` and rejects `hyperdisk-balanced`), and an `arm64` evaluator image (customizing `cloud-build.yaml.tfpl` while keeping the controller image `amd64` for the `n2-standard-4` `aectrl` partition). Because `controller-slurm.sh` runs on `aectrl` (`amd64`) and calls `apptainer pull` without `--arch` when `_EVALUATOR_SIF_PATH` is unset, also pre-stage the `arm64` `.sif` under shared `/home` (e.g., `/home/<user>/.ae_images/<user_experiment_name>-evaluator-arm64.sif`, pulled via `apptainer pull --arch arm64` with Artifact Registry credentials from an `aectrl` or evaluator Slurm allocation — `slurm_login` lacks `apptainer` and `artifactregistry.reader` — or copied there) and pass that expanded absolute path via `sbatch --export=ALL,_EVALUATOR_SIF_PATH=/home/<user>/.ae_images/<user_experiment_name>-evaluator-arm64.sif /opt/alphaevolve/controller-slurm.sh <user_experiment_name>` so `controller-slurm.sh` skips cross-architecture staging (ensure the file exists at that exact path on evaluator nodes so `eval-slurm.sh` does not fall back to pulling `_EVALUATOR_IMAGE_URI` per job), or customize `scripts/controller-slurm.sh` to pass `--arch arm64` for the evaluator pull. |
| **TPU** (`v5e`, `v6e`) | No | Uses `schedmd-slurm-gcp-v6-nodeset` (Compute Engine VMs). Use Cloud Batch (`alpha-evolve-experiment.yaml`) for TPU examples such as `tpu_gemm_cloud_batch`. |
| **Spot VMs** | Yes | Set `--vars eval_enable_spot_vm=true`. Evaluator jobs submit with `requeue: false`; preempted jobs (`NODE_FAIL` / `PREEMPTED`) are reported as `PREEMPTION_ERROR` with `score: None` (without adding `compile_success: 0.0`) and archived cleanly, matching Cloud Batch. |

### Deploy a Slurm Experiment

Run from `community/examples/alphaevolve/`:

```bash
# Example: 2-node x 2-task/node (4 MPI ranks) run on n2-standard-4 (2 physical cores/node)
gcluster deploy alpha-evolve-slurm.yaml -d alpha-evolve-deployment.yaml -o ../deployment \
  --vars project_id=${PROJECT_ID} \
  --vars region=${REGION} \
  --vars zone=${REGION}-a \
  --vars existing_bucket_name=${BUCKET_NAME} \
  --vars user_experiment_name=fsi-slm \
  --vars slurm_cluster_name=aefsi1 \
  --vars example_dir=user_examples/fsi_var_monte_carlo \
  --vars eval_machine_type=n2-standard-4 \
  --vars eval_max_nodes=4 \
  --vars slurm_nodes=2 \
  --vars slurm_ntasks_per_node=2 \
  --vars slurm_cpus_per_task=1 \
  --vars slurm_mem=8G \
  --vars concurrency=1 \
  -w --auto-approve
```

*(For single-node non-MPI examples such as `user_examples/signal_processing`, keep the defaults `slurm_nodes=1`, `slurm_ntasks_per_node=1`, `slurm_cpus_per_task=2`. You can also adjust `--vars eval_disk_size_gb=<GB>` (default `50`) for larger ML/GPU overlays, or `--vars eval_enable_placement=true` if you want compact GCE placement policies for multi-node MPI on supported shapes. For custom local experiments with `is_example_dir_local=true`, replace `stage-experiment-source` with `community/modules/file-system/gcs-objects` in a local copy of `alpha-evolve-slurm.yaml`, matching **Option B** above. For map/list overrides like `eval_advanced_machine_features` (e.g., `{threads_per_core: null}` or `{}`), `slurm_instance_image`, `eval_instance_image`, and `eval_guest_accelerator`, copy `alpha-evolve-deployment.yaml` into a custom deployment YAML file passed via `-d` — `gcluster` accepts a single `-d` file — along with `eval_instance_image_custom: true` when using a custom evaluator image.)*

### Submit & Monitor on the Slurm Login Node

1. Connect to the private login node over IAP SSH and submit the containerized controller job:

   ```bash
   gcloud compute ssh aefsi1-login-001 --zone=${REGION}-a --project=${PROJECT_ID} --tunnel-through-iap \
     --command='sbatch /opt/alphaevolve/controller-slurm.sh fsi-slm'
   ```

   The first run stages the controller and evaluator OCI images into `~/.ae_images/*.sif` (keyed by image digest), creates or resumes `gs://${BUCKET_NAME}/${USER_EXPERIMENT_NAME}/current_experiment.json`, and submits evaluator jobs via `slurmrestd`.

2. Monitor queue, accounting, and logs:
   * Slurm queue & history: `squeue --me` and `sacct --format=JobID,JobName%30,AllocNodes,AllocCPUS,NTasks,State,ExitCode,Elapsed`
   * Controller logs: `ae-controller-<job_id>.out` / `.err` in the `sbatch` submission directory on the login node (`~` when submitted from the default login home directory)
   * Evaluator logs & outputs in GCS:
     * `gs://${BUCKET_NAME}/${USER_EXPERIMENT_NAME}/logs/slurm_<job_id>_<slurm_id>.out` (combined stdout; MPI runs tag lines with `rank=<id>`) and `.err`
     * `gs://${BUCKET_NAME}/${USER_EXPERIMENT_NAME}/logs/evaluator_<candidate_id>.log` (written by rank `0` only)
     * `gs://${BUCKET_NAME}/${USER_EXPERIMENT_NAME}/results.csv` and `archive/program_candidates/`
   * For multi-node MPI authoring guidance (SPMD `srun --mpi=pmix` vs. Cloud Batch `eval-batch.yaml`), see [CREATE_EXPERIMENT.md](https://github.com/GoogleCloudPlatform/hpc-solutions/blob/main/solutions/alphaevolve/CREATE_EXPERIMENT.md#slurm--multi-node-mpi-evaluators).

### Security & Networking Notes

* **Split read-only/read-write `gcsfuse` mounts:** Evaluator nodes mount `source/`, `data/`, and `.ae_slurm_meta/` read-only, and only `program_candidates/` and `logs/` read-write.
* **Shared `/home` trust boundary:** Because `/home` is NFS-mounted read-write across cluster nodes under the same `SLURM_JOB_USER` (and `eval-slurm.sh` loads the evaluator `.sif` from `$HOME/.ae_images/` before container start), Apptainer's `--contain --no-home` isolation is the barrier preventing untrusted candidate code from accessing or modifying `~/.ae_images/*-controller-*.sif` or `~/.bashrc`.
* **VPC network quota:** Each `alpha-evolve-slurm.yaml` deployment creates its own private VPC (`modules/network/vpc`), so GCP's default quota of 5 VPC networks per project limits concurrent Slurm experiments to 4 (alongside the `default` VPC) unless you raise the VPC quota or reuse a pre-existing VPC.
* **`slurmrestd` isolation:** Cluster Toolkit's built-in `slurmrestd` serves HTTP on TCP `6842` inside the private VPC (`_SLURM_ALLOW_INSECURE_HTTP="true"` in `variables.env`). The `slurmrestd_fw` VPC firewall rules (priorities `900` / `950`) allow TCP `6842` ingress to `slurm_controller` only from `aectrl` controller VMs and deny all other VPC sources, including evaluator nodes running untrusted candidate code. If you place a TLS proxy in front of `slurmrestd`, switch `_SLURM_REST_URL` to `https://` and `_SLURM_ALLOW_INSECURE_HTTP` to `"false"`.
* **Day-2 controller/login VM replacement:** Updating an existing Slurm deployment when `slurm_controller` or `slurm_login` instance settings (such as `machine_type` or `allow_automatic_updates`) change can recreate those VMs. Slurm state survives on the controller state disk, but `/home` is hosted on the controller's boot disk, so recreating `slurm_controller` clears `/home` caches (`~/.ae_images/`, `/home/.ae_rpms/`, `/home/.ae_debs/`) and local `ae-controller-*.out` logs (they are repopulated automatically on the next run; GCS experiment artifacts are unaffected).

### Teardown

Dynamic `aectrl` nodes auto-suspend after `300` seconds and evaluator nodes (`slurm_partition`, default `evalcpu`) auto-suspend after `eval_partition_suspend_time` seconds (default `300`), while the Slurm controller and login VMs remain running until destroyed:

```bash
gcluster destroy ../deployment/ae-slm-<user_experiment_name> --auto-approve
```

---

## Where to go from here?

**If you want to end your experimentation...**
... tear down your infrastructure. See section [Cleanup and Data Access](#cleanup-and-data-access) for instructions on how to do this. To stop a running experiment, delete the `current_experiment.json` file located under your `user_experiment_name` directory within the GCS Bucket (for Slurm runs, also cancel active Slurm jobs with `scancel` on the login node). There is no need to submit any API call to AlphaEvolve to terminate the experiment.

**If you want to pause your experimentation for a while...**
... note that while Cloud Batch evaluation worker VMs (and dynamic Slurm `aectrl` / evaluator nodes after suspend) only run on demand, the **Colab Enterprise runtime (`n2-standard-4`)** incurs compute charges until its **180-minute (3-hour) idle shutdown** (disconnect or stop the Colab runtime session to halt billing immediately), and in **Slurm mode** the controller (`n2-standard-4`), login (`n2-standard-4`), and Cloud NAT resources remain running continuously until you `gcluster destroy` the Slurm workspace. Also note that pausing a Slurm run by cancelling only the controller job (`scancel <controller_job_id>`) intentionally leaves already-submitted evaluator jobs running so their completion results are collected via Pub/Sub on resume — those evaluator nodes stay up until in-flight jobs finish or hit `max_duration_seconds` (`3600` s default) plus `eval_partition_suspend_time` (`300` s default) unless you also cancel the worker jobs explicitly. Experiment state is saved in `current_experiment.json` on GCS, allowing paused experiments to resume seamlessly from where they left off (by reconnecting in Jupyter / Colab for Cloud Batch, or redeploying if destroyed and re-submitting `sbatch /opt/alphaevolve/controller-slurm.sh <user_experiment_name>` on the login node for Slurm). Note that if an experiment encounters an unrecoverable failure and enters a `FAILED` state, the platform automatically deletes `current_experiment.json` so that re-running the controller initiates a fresh, clean restart.

## Cleanup and Data Access

Once you are done with your experimentations, you can destroy the resources.

To review all the provisioned workspaces staged for deployment:

```bash
ls ../deployment/
```

For each workspace (e.g., `alpha-evolve-infra`, `ae-exp-experiment-1`, `ae-slm-slurm-exp-1`), run the destroy command from `community/examples/alphaevolve/`:

```bash
gcluster destroy ../deployment/<workspace_name> --auto-approve
```

> [!CAUTION]
> Your generated program candidate codes and evaluation results will remain accessible in your GCS bucket even after other infrastructure is destroyed. **This means the GCS bucket will remain active and continue to incur charges.** To avoid this, you should manually delete the bucket to stop incurring fees. If you wish to retain the files, you MUST download the content to your private system before deleting the bucket.
