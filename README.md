# Google Cluster Toolkit (formerly HPC Toolkit)

## Description

[Cluster Toolkit](https://cloud.google.com/cluster-toolkit) is an open-source software provided by Google Cloud that makes it easy to deploy AI/ML and high performance computing (HPC) environments following Google Cloud best practices.

Cluster Toolkit is highly customizable and extensible, addressing the deployment needs of a broad range of workloads—provisioning compute, networking, and storage in a repeatable manner:

- **LLM training, fine-tuning, and serving on Google Kubernetes Engine (GKE):** Provision multi-node GPU (`A3` H100/H200, `A4` B200, `A4X` GB200, `G4` RTX PRO 6000) and Cloud TPU (`v5e`, `v5p`, `v6e`, `TPU 7x`) clusters with GPUDirect Remote Direct Memory Access (RDMA), Kueue/JobSet job queuing, Managed Lustre parallel storage, and Cloud Storage FUSE bucket mounts. Submit distributed GPU/TPU training and fine-tuning jobs (such as Llama/Qwen and JAX/MaxText) with `gcluster job submit`, or deploy online model serving stacks (such as DeepSeek/vLLM) via Kubernetes manifests / `LeaderWorkerSet`.
- **Slurm AI/ML and HPC clusters:** Deploy turnkey Slurm clusters on GPUs (`A3`, `A4`, `A4X`, `G4`), TPUs (`v5e`–`7x`), and HPC CPUs (`H4D` Cloud RDMA, `H3`, `C3`) for distributed training, scientific and engineering/EDA simulations (AlphaFold, GROMACS), and bursting on-prem HPC to the cloud.
- **Cloud Batch and standalone VMs:** Repeatable blueprints for Message Passing Interface (MPI) jobs on Cloud Batch and standalone accelerator VMs.

## Detailed documentation and main components

Cluster Toolkit comes with a suite of [tutorials](docs/tutorials/README.md), [examples](examples/README.md), and full documentation for [modules](modules/README.md) designed for AI/ML and HPC use cases.

The main components of Cluster Toolkit include:

- **Cluster blueprints**: YAML files that define the cluster's infrastructure and configuration.
- **Modules**: Reusable building blocks (Terraform or Packer) used to compose a blueprint.
- **gcluster engine**: The command-line tool that processes blueprints to create a deployment folder.
- **Deployment folder**: A self-contained folder containing the Terraform or Packer code needed to provision the environment.

For more information, see [Google Cluster Toolkit overview](https://cloud.google.com/cluster-toolkit/docs/overview).

### Why use Cluster Toolkit (`gcluster`) instead of raw `gcloud`, raw Terraform, or Vertex AI?

| Approach | Best for | Key capabilities / trade-offs |
| :--- | :--- | :--- |
| **Cluster Toolkit (`gcluster`)** | Self-managed GKE, Slurm, and Batch clusters for multi-node LLM training/fine-tuning, serving, and HPC on Google Cloud GPUs/TPUs. | Turnkey blueprints wire multi-NIC RDMA VPCs, storage (Managed Lustre, Filestore, Cloud Storage FUSE), and schedulers (Kueue/JobSet, Slurm) with pre-deploy validation and unified GKE job submission (`gcluster job submit`). |
| **Raw `gcloud` / manual YAML** | Single-node clusters or quick one-off experiments. | Does not automate multi-NIC GPU RDMA networking (RoCE/MRDMA VPCs, `GKENetworkParamSet` objects, and NCCL GPUDirect RDMA plugins) or topology-aware job scheduling (Kueue Topology-Aware Scheduling / Slurm topology plugins). |
| **Raw Terraform** | Custom non-HPC/AI cloud infrastructure built from scratch. | Requires hundreds of lines of manual variable/output plumbing instead of declarative cross-module wiring (`use:`), lacks multi-stage deployment ordering (`deployment_groups`: environment → VM image → cluster), and skips `gcluster` pre-deploy API/quota/reservation validation. |
| **Vertex AI (Managed)** | Fully managed endpoints or managed training jobs when you don't need cluster-level control. | Less control over custom GKE/Slurm topologies, self-managed Spot or DWS Flex Start node pools, Managed Lustre, custom schedulers/Kueue queues, or self-hosted serving stacks. |

## AI Hypercomputer

Cluster Toolkit is an integral part of [Google Cloud AI Hypercomputer](https://cloud.google.com/ai-hypercomputer/docs). For more information about GKE and Slurm deployments in AI Hypercomputer, see [Create an AI-optimized GKE cluster with default configuration](https://cloud.google.com/ai-hypercomputer/docs/create/gke-ai-hypercompute) and [Create a self-managed Slurm cluster for AI workloads](https://docs.cloud.google.com/ai-hypercomputer/docs/create/create-self-managed-slurm-cluster).

## Quickstart

To get started with Cluster Toolkit deployments, you can follow one of the following quickstart guides:

- [Use Cluster Toolkit with AI coding agents](docs/ai-agent-quickstart.md) — end-to-end setup for GKE, Slurm, and Cloud Batch from your own project folder.
- [Create an AI-optimized GKE cluster](https://cloud.google.com/ai-hypercomputer/docs/create/gke-ai-hypercompute).
- [Deploy an HPC cluster with Slurm](https://docs.cloud.google.com/cluster-toolkit/docs/quickstarts/slurm-cluster).
- [Create a self-managed Slurm cluster with an A4 (B200 GPU) VM](https://docs.cloud.google.com/cluster-toolkit/docs/quickstarts/create-a-slurm-cluster-with-a4).
- [Create a Cloud RDMA-enabled HPC Slurm cluster with H4D instances](https://docs.cloud.google.com/cluster-toolkit/docs/quickstarts/create-a-slurm-cluster-h4d).

## Install Cluster Toolkit

Cluster Toolkit runs in Google Cloud Shell or on a local Linux, macOS, or Windows workstation.

- **Dependencies:** Google Cloud CLI (`gcloud`), Terraform, and Packer. Cloud Shell pre-installs all of them; on a local workstation, follow [Install dependencies](https://cloud.google.com/cluster-toolkit/docs/setup/install-dependencies) or let `gcluster deploy` download missing Terraform/Packer binaries when prompted (or pass `--download-dependencies`).

Choose one of three installation methods:

- [Using `uv`, `pipx`, or `pip` (PyPI)](#using-uv-pipx-or-pip-pypi) — best for Linux and macOS (or WSL2 on Windows) when working from your own project repo or using AI coding agents.
- [Using the pre-built bundle (recommended)](#using-the-pre-built-bundle-recommended) — quick Linux/macOS CLI setup without Python tooling.
- [Building from source](#building-from-source) — for contributors modifying `gcluster`.

### Using `uv`, `pipx`, or `pip` (PyPI)

Install the pre-built `gcluster` binary, example blueprints, runtime agent skills, and agent documentation (`AGENTS.md`, `llms.txt`, `llms-full.txt`) onto your `PATH` from PyPI:

```bash
# Linux and macOS (use a persistent install, not ephemeral uvx / pipx run)
uv tool install google-cloud-cluster-toolkit
# or:
pipx install google-cloud-cluster-toolkit
# or inside an active Python virtual environment:
pip install google-cloud-cluster-toolkit

gcluster --version

# Optional: inside your project directory, install AI coding agent skills and guardrails
gcluster init --append-instructions
```

When installed from PyPI, `gcluster` automatically resolves shipped blueprint paths such as `examples/hpc-slurm.yaml` from its packaged blueprints—you do not need a local `examples/` folder. PyPI wheels are currently built for Linux and macOS (`amd64` / `arm64`); on Windows, use WSL2 or [Build from source](#building-from-source) (`go build -o gcluster.exe .`). To upgrade later, run `uv tool upgrade google-cloud-cluster-toolkit` (or `pipx upgrade google-cloud-cluster-toolkit`, or `pip install -U google-cloud-cluster-toolkit` in your virtual environment) and re-run `gcluster init` with the same flags you used originally (for example, `--append-instructions` or `--skills=user`) to refresh unmodified skills.

### Using the pre-built bundle (recommended)

For a quick Linux or macOS setup without Python tooling, download the appropriate bundle for your operating system and architecture from the [Releases](https://github.com/GoogleCloudPlatform/cluster-toolkit/releases) page. These bundles include the pre-compiled `gcluster` binary, the `examples` folder, the `community/examples` folder, the agent `skills` folder, and `AGENTS.md`, `CLAUDE.md`, `GEMINI.md`, `llms.txt`, and `llms-full.txt`.

#### Bundle compatibility matrix

The pre-built bundles are compiled for Linux and macOS and support running `gcluster` on the following workstation operating systems.

| Platform | Support Status | Notes |
| :--- | :---: | :--- |
| **Linux (amd64 / arm64)** | ✅ | Pre-compiled on Debian Bullseye. |
| **Google Cloud Shell** | ✅ | Native support via the Linux amd64 binary. |
| **macOS (amd64 / arm64)** | ✅ | Native support via the Mac binary. |
| **Windows** | ⚠️ | Pre-built bundle and native Windows PyPI wheels are not yet provided; install via WSL2 ([PyPI](#using-uv-pipx-or-pip-pypi) or Linux bundle) or [Build from source](#building-from-source) (`go build -o gcluster.exe .`). WSL2 is recommended for blueprints that run local shell commands during deployment (Terraform `local-exec`). |

1. Download and extract the latest bundle from [Releases](https://github.com/GoogleCloudPlatform/cluster-toolkit/releases). Run this from the folder where you keep tools (for example, your home directory), not from inside your project:

    ```shell
    # Set your OS (linux or mac) and architecture (amd64 or arm64)
    OS="linux"
    ARCH="amd64"
    # Latest release (to pin a specific version, replace "latest/download" with "download/vX.Y.Z")
    mkdir -p cluster-toolkit && curl -L https://github.com/GoogleCloudPlatform/cluster-toolkit/releases/latest/download/gcluster_bundle_${OS}_${ARCH}.tgz | tar -xz -C cluster-toolkit && cd cluster-toolkit
    ```

2. Verify the installation:

    ```shell
    ./gcluster --version
    ./gcluster --help
    ```

3. Set up agent skills for your AI coding agent: add the bundle folder to your `PATH` so you and your agent can run `gcluster` from any directory (add the `export` line to your shell profile, such as `~/.bashrc` or `~/.zshrc`, to keep it, and adjust the path if you extracted the bundle somewhere else). Then go back to your project directory and run `gcluster init`:

    ```shell
    export PATH="$HOME/cluster-toolkit:$PATH"
    # Then, from your project directory:
    gcluster init --append-instructions
    ```

    Skip this step if you are not using an AI coding agent, or if you will run your coding agent inside the bundle folder itself.

### Building from source

If you prefer to build the `gcluster` binary from source (requires Go 1.26+, Terraform 1.12.2+, and Packer 1.15.3+), run:

```bash
git clone https://github.com/GoogleCloudPlatform/cluster-toolkit.git
cd cluster-toolkit
make
./gcluster --version
./gcluster --help
```

> [!NOTE]
> You must [install dependencies](https://cloud.google.com/cluster-toolkit/docs/setup/install-dependencies) (such as Go and Terraform) before building, otherwise the `make` command fails. On Windows (PowerShell / Command Prompt), build directly using `go build -o gcluster.exe .`.

To set up agent skills for AI coding agents in another project, run `<path to cluster-toolkit>/gcluster init --append-instructions` from that project directory. Inside the `cluster-toolkit` checkout itself, agents already load `AGENTS.md` and `skills/`, so you do not need to run `gcluster init` there.

## Use with AI coding agents

Cluster Toolkit includes built-in agent skills, offline blueprint/module inspection (`gcluster explain`), and safety guardrails for AI coding agents supporting the open [Agent Skills](https://agentskills.io) format. For the full step-by-step walkthrough, see the [AI Coding Agent Quickstart](docs/ai-agent-quickstart.md):

- **Inside any project repo:** After installing `gcluster` (from PyPI, a release bundle with packaged skills, or a source checkout—for bundles or checkouts, add the folder to `PATH` or invoke `gcluster` by its full path), run `gcluster init --append-instructions` to install packaged skills into `.agents/skills/` and `.claude/skills/` and safely add the guardrail block to your existing project instruction files (`GEMINI.md`, `CLAUDE.md`, `AGENTS.md`, creating `AGENTS.md` if none exist). Pass `--skills=user` (without `--append-instructions`) to install skills globally in your home directory instead.
- **Inside a cloned `cluster-toolkit` repo:** Coding agents automatically load [`AGENTS.md`](AGENTS.md) and [`skills/`](skills/README.md), including `cluster-blueprint-assistant`, `cluster-job-submit`, `gke-kueue-debugging`, and `xpk-to-clustertoolkit`.
- **Built-in guardrails:** Agents discover templates via `gcluster explain`, keep overrides in separate `deployment.yaml` files (left untracked in a cloned `cluster-toolkit` repo, tagged with `ai_assisted: true` for telemetry/billing attribution) without modifying shipped blueprints or running `terraform` directly, and ask for explicit confirmation before creating, mutating, or destroying cloud resources. See [`AGENTS.md`](AGENTS.md) and [`llms.txt`](llms.txt).

## Prerequisites

Before deploying your first cluster, ensure the following are configured in your Google Cloud project.

### Enable APIs

Several APIs must be enabled to deploy your cluster. While missing APIs are detected during deployment, enabling them upfront saves time. Required APIs typically include:
- Compute Engine API (`compute.googleapis.com`)
- Kubernetes Engine API (`container.googleapis.com`) for GKE clusters
- Managed Lustre API (`lustre.googleapis.com`) and Service Networking API (`servicenetworking.googleapis.com`) for AI Hypercomputer GPU/TPU blueprints
- Filestore API (`file.googleapis.com`)
- Cloud Storage API (`storage.googleapis.com`)
- Service Usage API (`serviceusage.googleapis.com`)

For more information, see [Set up Cluster Toolkit](https://docs.cloud.google.com/cluster-toolkit/docs/setup/configure-environment).

### Quotas

HPC and AI workloads often require significant resources. You might need to request additional quota to deploy your cluster. For more information, see [Request additional quotas](https://cloud.google.com/cluster-toolkit/docs/setup/hpc-blueprint#request-quota).

### GCP credentials

Terraform can provide credentials for authenticating to Google Cloud in several ways. We recommend using `gcloud` on your workstation or using service accounts attached to cloud environments.

> [!WARNING]
> We do not recommend downloading or using service account JSON keys. These keys are long-lived credentials that pose a significant security risk if leaked. Instead, use short-lived credentials via Application Default Credentials (ADC).

On your local terminal, Cloud Workstations, or Cloud Shell, generate Application Default Credentials (ADC) associated with your Google Cloud account:

```bash
gcloud auth application-default login
```

Follow the prompts in your browser to authenticate. You are provided a token to copy and paste back into your terminal to complete the process. Once finished, Terraform automatically uses these "Application Default Credentials."

If you receive a quota project error, then set the quota project to your current project ID:

```bash
gcloud auth application-default set-quota-project ${PROJECT_ID}
```

### Telemetry and privacy notice

To help improve Cluster Toolkit, feature usage statistics are collected and sent to Google. You can opt-out at any time by executing the following command:

```bash
./gcluster telemetry off
```

Cluster Toolkit telemetry overall is handled in accordance with the [Google Privacy Policy](https://policies.google.com/privacy). When you use Cluster Toolkit to interact with or utilize GCP Services, your information is handled in accordance with the [Google Cloud Privacy Notice](https://cloud.google.com/terms/cloud-privacy-notice).

### Update notice

Release builds of `gcluster` check PyPI for a newer version at most once a day, in the background, and print a one-line notice with the upgrade command. The request only identifies the `gcluster` version (in its User-Agent). It never delays a command or changes its exit code. It is off in CI (`CI=true`) and in air-gapped mode (`GCLUSTER_AIR_GAPPED=true`). Set `GCLUSTER_NO_UPDATE_CHECK=1` to turn it off.

## Cluster creation and management

After installing `gcluster`, you can deploy, manage, and destroy infrastructure using cluster blueprints:

1. **Deploy cluster in a single step** (expands the blueprint and provisions infrastructure with Terraform, optionally passing user overrides via `-d deployment.yaml`):

   ```bash
   ./gcluster deploy examples/hpc-slurm.yaml --vars project_id=<PROJECT_ID>
   ```

2. **Or validate and create the deployment folder first** without provisioning cloud resources:

   ```bash
   ./gcluster expand examples/hpc-slurm.yaml --vars project_id=<PROJECT_ID> -o /dev/null
   ./gcluster create examples/hpc-slurm.yaml --vars project_id=<PROJECT_ID>
   ./gcluster deploy hpc-slurm
   ```

3. **Destroy cluster**: Clean up provisioned resources:

   ```bash
   ./gcluster destroy hpc-slurm
   ```

### CLI Commands Overview

| Command | Description |
| :--- | :--- |
| `./gcluster explain [MODULE \| BLUEPRINT \| SPECS...] [-f text\|yaml\|json]` | List available blueprints/modules, inspect required APIs, variables, and `use:` wiring, or match hardware/workload prompts (e.g. `"fine-tune llama 70B"`, `slurm a3-ultra lustre`) to the closest blueprint with GPU/TPU High Bandwidth Memory (HBM) sizing guidance. |
| `gcluster init [--skills=project [--append-instructions] \| --skills=user] [--force]` | Install or refresh packaged agent skills into project or user skill directories (`.agents/skills/`, `.claude/skills/`). |
| `./gcluster deploy (<DEPLOYMENT_DIR> \| <BLUEPRINT_FILE>) [-d <DEPLOYMENT_FILE>]` | Create (if given a blueprint) and deploy all resources in a deployment directory. |
| `./gcluster create <BLUEPRINT_FILE> [-d <DEPLOYMENT_FILE>]` | Generate a self-contained Terraform/Packer deployment directory from a blueprint. |
| `./gcluster expand <BLUEPRINT_FILE> [-d <DEPLOYMENT_FILE>]` | Expand and validate a blueprint without writing the deployment directory. |
| `./gcluster destroy <DEPLOYMENT_DIR>` | Destroy all cloud resources in a deployment directory. |
| `./gcluster export-outputs <DEPLOYMENT_GROUP_DIR>` | Export Terraform outputs from a deployment group for cross-group consumption. |
| `./gcluster import-inputs <DEPLOYMENT_GROUP_DIR>` | Import output values from prior deployment groups as input `.tfvars`. |
| `./gcluster cluster <list\|describe\|info\|volume>` | Discover, list, and inspect deployed target clusters and storage volumes. |
| `./gcluster job <submit\|list\|logs\|cancel\|config\|inspect\|gke-template-extract>` | Submit, monitor, inspect, and manage workloads on GKE and Kubernetes clusters. |
| `./gcluster telemetry <on\|off>` | Enable or disable anonymous usage telemetry. |
| `./gcluster completion <bash\|zsh\|fish\|powershell>` | Generate shell autocompletion scripts. |

For complete flag documentation, see [`cmd/README.md`](cmd/README.md).

### Automatic Dependency Management

When running commands like `deploy` or `destroy` in non-interactive environments (such as CI/CD pipelines), the toolkit can automatically download missing HashiCorp dependencies (**Terraform** and **Packer**) by passing the `--download-dependencies` flag.

- `--download-dependencies`: Automatically download missing dependencies without prompting.
- `--download-dependencies=false`: Fail immediately if any required dependencies are missing.

In interactive terminals, this flag is optional; the toolkit will ask for confirmation before downloading missing dependencies.

For detailed guides, blueprint syntax, and configuration options, see the [Google Cloud documentation site](https://cloud.google.com/cluster-toolkit/docs/overview).

## Job submission (gcluster job submit)

The `gcluster job submit` command provides a unified interface to submit batch and distributed containerized workloads (JobSets, or standalone `batch/v1` Indexed Jobs when JobSet is absent) to your GKE or Kubernetes clusters.

### Prerequisites for job submission

Ensure your environment is set up before submitting jobs:
- A GKE cluster (with `kubectl`, `gke-gcloud-auth-plugin`, and `gcloud auth login`) or a generic Kubernetes cluster configured in `KUBECONFIG` (requires only `kubectl`; JobSet and Kueue are optional).
- For on-the-fly builds (`--build-context`), set `export GCLUSTER_IMAGE_REPO=<repository-name>` (Artifact Registry repository name, or `<registry-host>[/<repository>]` for custom OCI registries).

### Configure default settings

To reduce boilerplate in `job submit` commands, you can set default configuration values for `project`, `location`, and `cluster`.

You can open your default system text editor interactively:

```bash
./gcluster job config set
```

Or you can set values individually:

```bash
./gcluster job config set project my-project
./gcluster job config set cluster my-cluster
./gcluster job config set location us-central1-a
```

Check the active configuration using:

```bash
./gcluster job config show
```

### Submit a JobSet

There are two ways to submit a JobSet with the `gcluster job submit` command:

- [Submit with a pre-built image](#submit-with-a-pre-built-image): Submit a job using an existing container image from an image registry.
- [Submit with on-the-fly image building](#submit-with-on-the-fly-image-building): Package local application code into a container image and push it automatically.

#### Submit with a pre-built image

To submit with a pre-built image, run `./gcluster job submit` with the following properties in your shell:

```bash
./gcluster job submit \
  --project <PROJECT_ID> \
  --cluster <CLUSTER_NAME> \
  --location <REGION_OR_ZONE> \
  --name my-job \
  --image us-docker.pkg.dev/samples/gke/hello-app:1.0 \
  --command "echo Hello from Cluster Toolkit" \
  --compute-type n2-standard-32
```

#### Submit with on-the-fly image building

To submit with on-the-fly image building, run `./gcluster job submit` with the following properties in your shell:

```bash
./gcluster job submit \
  --project <PROJECT_ID> \
  --cluster <CLUSTER_NAME> \
  --location <REGION_OR_ZONE> \
  --name my-python-job \
  --base-image python:3.11-slim \
  --build-context ./app_dir \
  --command "python main.py" \
  --compute-type n2-standard-32
```

### Manage jobs

You can manage submitted jobs directly using the `gcluster job` commands:

- [List jobs](#list-jobs): Check workload status across the cluster.
- [View job logs](#view-job-logs): View container stdout and stderr logs.
- [Cancel a job](#cancel-a-job): Clean up a running workload.

#### List jobs

Check workload status across the cluster:

```bash
./gcluster job list
```

#### View job logs

View container stdout and stderr logs:

```bash
./gcluster job logs my-job
```

#### Cancel a job

Clean up a running workload:

```bash
./gcluster job cancel my-job
```

For complete step-by-step tutorials, advanced multi-slice topologies, storage mounts, and Kueue queue management, refer to the full [Gcluster Job Submission Guide](docs/gcluster_job_guide.md).

## Advanced GKE infrastructure orchestration

The `gcluster job submit` command integrates natively with advanced Google Kubernetes Engine (GKE) hardware and scheduling capabilities:

- **Dynamic TPU slicing:** Reconfigure and pack TPU v7x (and future TPU generation) nodes into logical slices dynamically (supporting both superslicing and subslicing) by using the `--topology` flag and Kueue Topology-Aware Scheduling.
- **Pathways distributed AI orchestration:** Compile and deploy multi-slice Pathways training jobs (Resource Manager, Proxy, Workers, and optional headless mode) by using the `--pathways` and `--pathways-gcs-location` flags.
- **GKE node auto-provisioning (NAP):** Automatically scale and provision compute nodes dynamically by using the `--gke-nap-provisioning` (`spot`, `reservation`, `on-demand`) and `--gke-nap-reservation` flags.

For cluster blueprint Terraform deployment instructions and comprehensive workload orchestration guidelines, see the [guide to advanced GKE infrastructure features](docs/gke-advanced-features.md) and the [gcluster job submission guide](docs/gcluster_job_guide.md#8-advanced-gke-infrastructure-features).

## VM image support

Cluster Toolkit provides specialized modules for Slurm images, and support for standard OS images.

### Slurm images

Cluster Toolkit provides specialized modules for Slurm.

> [!NOTE]
> Slurm Terraform modules must be used with images specifically built for the versioned release of the module. To learn more about pre-built and custom Slurm images, see [Slurm VM Images](docs/vm-images.md#slurm-on-gcp).

### Standard images

The toolkit also supports standard OS images for general-purpose modules:
- Rocky Linux 9
- Ubuntu 24.04 LTS

For more details, see [VM image support](docs/vm-images.md).

## Blueprint validation

A cluster blueprint is the core configuration file (YAML) for your deployment. Cluster Toolkit includes validator functions that perform basic tests on the blueprint to ensure variables are valid and resources can be provisioned. See [Blueprint validation](docs/blueprint-validation.md) for more details.

## Documentation guides (`docs/`)

- **GPU & AI Hypercomputer:** [GPU Support](docs/gpu-support.md), [ML Diagnostics](docs/ml-diagnostics.md)
- **GKE Orchestration & Workloads:** [Gcluster Job Submission Guide](docs/gcluster_job_guide.md), [Advanced GKE Infrastructure Features](docs/gke-advanced-features.md), [GKE Cluster Management](docs/gke-cluster-management.md), [Migrating from XPK to Cluster Toolkit](docs/migration/xpk_to_clustertoolkit.md)
- **Slurm on GCP:** [Slurm GCP Support](docs/slurm-gcp-support.md), [Slurm Advanced Features](docs/slurm-advanced-features.md), [Slurm Image Upgrade](docs/slurm-image-upgrade.md), [Slurm Topology](docs/slurm-topology.md), [Slurm DWS Flex-Start](docs/slurm-dws-flex.md), [Slurm DWS Calendar Mode](docs/slurm-dws-calendar.md), [Slurm Native Auth Migration](docs/slurm-native-auth-migration-guide.md), [CHS Slurm](docs/CHS-Slurm.md), [Hybrid Slurm Cluster](docs/hybrid-slurm-cluster/README.md), [Slurm Troubleshooting](docs/slurm-troubleshooting.md)
- **Storage, Images & Batch:** [Network Storage](docs/network_storage.md), [VM Images](docs/vm-images.md), [Custom Image Building](docs/image-building.md), [Cloud Batch](docs/batch.md)
- **Validation & Module Authoring:** [Blueprint Validation](docs/blueprint-validation.md), [Module Guidelines](docs/module-guidelines.md)
- **Cluster Director:** [Export deployments to Cluster Director](docs/cluster-director.md)
- **AI Coding Agents & LLM Indexes:** [AI Coding Agent Quickstart](docs/ai-agent-quickstart.md), [`llms.txt`](llms.txt) (concise index), and [`llms-full.txt`](llms-full.txt) (complete blueprint and module reference)

## Billing reports

To track the costs of your deployment, use the [Cloud Billing Reports](https://cloud.google.com/billing/docs/how-to/reports) page. You need a role with the `billing.accounts.getSpendingInformation` permission.

1. In the Google Cloud Console, go to **Billing**.
2. Select **Reports**.
3. In the **Filters** pane on the right, filter by label using the key `ghpc_deployment` or `ghpc_blueprint` and specify your deployment name.

## Troubleshooting

### Authentication
Ensure you have properly [set up Google Cloud credentials](#gcp-credentials).

### Slurm clusters
See [Slurm Troubleshooting](docs/slurm-troubleshooting.md).

### Terraform deployment
Common deployment failures:
- **Project Access**: Ensure your account has the necessary roles in the IAM section of the console.
- **Filestore resource limit**: If you see "System limit for internal resources has been reached," see the [Filestore troubleshooting guide](https://cloud.google.com/filestore/docs/troubleshooting#system_limit_for_internal_resources_has_been_reached_error_when_creating_an_instance) for the solution.

## Development

> [!NOTE]
> While macOS is supported for building and running the toolkit, it is not recommended for core development due to GNU-specific shell scripts. If developing on macOS, install GNU tools (e.g., `coreutils`, `findutils`) via Homebrew or Conda to avoid script failures.

### Setup

Install the following tools to ensure your changes pass validation:
- [pre-commit](https://pre-commit.com/)
- [TFLint](https://github.com/terraform-linters/tflint#installation) (requires version compatible with `.tflint.hcl`)

Additional development dependencies can be installed with a single command:

```bash
make install-dev-deps
pre-commit install
```

### Contributing

Please refer to [CONTRIBUTING.md](CONTRIBUTING.md).
