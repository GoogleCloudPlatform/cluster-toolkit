# Use Cluster Toolkit with AI Coding Agents

Use any AI coding agent that supports the open [Agent Skills](https://agentskills.io) format to choose hardware, configure and deploy Google Cloud AI/ML and HPC clusters, and submit workloads from **your own project directory** without cloning this repository.

Cluster Toolkit ships packaged agent skills and built-in safety guardrails so your agent uses official blueprints, validates configurations before provisioning, and always waits for your explicit `yes` before creating, changing, or deleting cloud resources.

## 1. Install `gcluster` and initialize skills

**Prerequisites:**

- Authenticate with the Google Cloud CLI (`gcloud auth login` and `gcloud auth application-default login`).
- **Terraform** and **Packer** are pre-installed in Google Cloud Shell; on local workstations, install them upfront ([Install dependencies](https://cloud.google.com/cluster-toolkit/docs/setup/install-dependencies)) or let `gcluster deploy` download them when prompted (or pass `--download-dependencies`).
- For Google Kubernetes Engine (GKE) job submission, also install `kubectl` and `gke-gcloud-auth-plugin`.

### Option A: Install from PyPI (recommended for working in your own repo)

Install `gcluster` persistently onto your `PATH` (use `uv tool install` or `pipx install` rather than ephemeral `uvx` / `pipx run` so packaged blueprints and skills remain on disk across sessions):

```bash
# Linux and macOS
uv tool install google-cloud-cluster-toolkit
# or:
pipx install google-cloud-cluster-toolkit

# Inside your ML or HPC project directory
gcluster --version
gcluster init --append-instructions
```

What `gcluster init` does:

- Installs packaged agent skills into `.agents/skills/` and `.claude/skills/` in your project (pass `--skills=user` to install them globally in `~/.agents/skills/` and `~/.claude/skills/` instead).
- With `--append-instructions` (project installs only), appends or updates a short guardrail block in all existing `GEMINI.md`, `CLAUDE.md`, and `AGENTS.md` files (creating `AGENTS.md` if none exist) without overwriting your own instructions. Under `--skills=user`, each loaded skill still enforces its safety rules even without a project instruction file.
- When installed from PyPI (or an extracted release bundle), `gcluster` automatically resolves shipped blueprint paths such as `examples/hpc-slurm.yaml` from its packaged blueprints—you do not need a local `examples/` directory.

#### Windows and upgrades

- **Windows:** PyPI wheels are currently built for Linux and macOS (`amd64` / `arm64`). On Windows, install via WSL2 (using the Linux PyPI or release bundle flow) or build natively from source (`go build -o gcluster.exe .`; see [Building from source](../README.md#building-from-source)).
- **Upgrades:** After upgrading (`uv tool upgrade google-cloud-cluster-toolkit` or `pipx upgrade google-cloud-cluster-toolkit`), re-run `gcluster init` with the same flags you used originally (for example, `--append-instructions` or `--skills=user`) to refresh unmodified skill files.

### Option B: Use a cloned repository or release bundle

- **Cloned repository:** Clone this repo and run `make` once at the repository root. Coding agents opened inside the repo automatically load [`AGENTS.md`](../AGENTS.md) and [`skills/`](../skills/README.md).
- **Pre-built release bundle:** Download and extract `gcluster_bundle_<os>_<arch>.tgz` from [Releases](https://github.com/GoogleCloudPlatform/cluster-toolkit/releases) (see [Install Cluster Toolkit](../README.md#install-cluster-toolkit)), extract it outside your project directory (for example, in `~/cluster-toolkit`), add the extracted folder to `PATH` (or invoke `gcluster` by its full path from your project directory), and run `gcluster init --append-instructions` inside your project directory. Release bundles from v1.111.0 onward include the agent skills, so `gcluster init` works from an extracted bundle.

## 2. Included agent skills

All four bundled skills are currently experimental and evolve alongside `gcluster`.

| Skill | What it helps you do |
| :--- | :--- |
| [`cluster-blueprint-assistant`](../skills/cluster-blueprint-assistant/SKILL.md) | Match plain-English workload prompts to official blueprints (`gcluster explain`), estimate GPU/TPU High Bandwidth Memory (HBM) requirements, customize settings in a separate `deployment.yaml`, validate, and deploy GKE, Slurm, or Cloud Batch clusters. |
| [`cluster-job-submit`](../skills/cluster-job-submit/SKILL.md) | Package container images safely (full builds via Cloud Build vs. lightweight image layering with `crane`), check cluster queues and storage drivers, protect API tokens with Kubernetes Secrets, mount writable checkpoint storage, and submit or monitor workloads on an existing GKE or Kubernetes cluster. |
| [`gke-kueue-debugging`](../skills/gke-kueue-debugging/SKILL.md) | Diagnose why GKE training or batch jobs are stuck in `Pending` or `Suspended` under Kueue (Kubernetes job queueing—quotas, queue configs, topology-aware placement, or Dynamic Workload Scheduler capacity). |
| [`xpk-to-clustertoolkit`](../skills/xpk-to-clustertoolkit/SKILL.md) | Migrate existing `xpk` (Accelerated Processing Kit CLI) cluster and workload workflows to Cluster Toolkit blueprints and `gcluster job submit`. |

## 3. End-to-end workflow

Open your AI coding agent in your project folder and describe what you want to build or troubleshoot. For example:

- "Fine-tune Llama-3.1-70B on GKE and save checkpoints to Cloud Storage."
- "Serve DeepSeek-R1-671B with vLLM on GKE."
- "Deploy a 64-node A3 Ultra Slurm cluster with Managed Lustre using my reservation."
- "Customize `examples/hpc-slurm.yaml` to run 10 Spot compute nodes."
- "Why is my GKE Kueue training job stuck in Pending?"

From there, your agent walks through four stages:

1. **Discover and size (`gcluster explain`):** Runs `gcluster explain` (for example, `gcluster explain "fine-tune llama 70B"`) to find matching blueprints, inspect required Google Cloud APIs and variables, and get GPU/TPU HBM sizing rules of thumb that the agent uses to estimate capacity. Before writing files, the agent confirms hardware, region/zone, and capacity model (On-Demand, Spot, Reservation, or Dynamic Workload Scheduler Flex Start).
2. **Customize and validate (`gcluster create` / `expand`):** Writes your overrides to a separate `deployment.yaml` (left untracked if working inside a cloned `cluster-toolkit` checkout) tagged with `ai_assisted: true` (marks agent-authored configs for telemetry/billing labels and follow-up edits), then validates syntax, APIs, and quotas with `gcluster`—leaving shipped blueprints untouched.
3. **Review and deploy (`gcluster deploy`):** Shows a summary of the resources to be created or changed (labeled `[PROPOSED REMEDIATION PLAN]`) and waits for your explicit `yes` before provisioning cloud resources. Deployment metadata (`expanded_blueprint.yaml`) and group Terraform outputs (such as `primary_outputs.tfvars`, which includes GKE `gcloud container clusters get-credentials` instructions and Workload Identity service account details) are saved under `<deployment_dir>/.ghpc/artifacts/` (`gcluster`'s generated deployment metadata folder).
4. **Run workloads (by platform):**
   - **GKE (GPU/TPU training, fine-tuning, and serving):**
     - Discovers your cluster from `<deployment_dir>/.ghpc/artifacts/` (or your active `kubectl` context) and verifies Kueue job queues and the Cloud Storage FUSE driver upfront.
     - Packages code with Cloud Build when a `Dockerfile` or `requirements.txt` is present, or uses lightweight `crane` image layering otherwise.
     - Stores API tokens in Kubernetes Secrets, mounts Cloud Storage checkpoint buckets read-write, and submits batch or training workloads via `gcluster job submit` (or sets up online model serving with GKE Inference Quickstart / `LeaderWorkerSet`, a multi-host serving controller).
   - **Slurm (GPU, TPU, and HPC):** `gcluster job submit` targets GKE and Kubernetes clusters only. For Slurm clusters, connect to the login node over SSH and submit jobs with `sbatch`.
   - **Cloud Batch and standalone VMs:** Submit jobs with `gcloud batch` or connect over SSH.

## 4. Built-in safety guardrails

All Cluster Toolkit skills enforce shared safety rules (see [`AGENTS.md`](../AGENTS.md) for the full specification):

- **No direct `terraform` calls:** Uses `gcluster` to validate, create, deploy, and destroy infrastructure—never runs `terraform` directly or edits generated `.tf` files, so `gcluster`'s validators and deployment state stay consistent and manual edits aren't overwritten.
- **Read-only shipped templates:** Keeps overrides in a separate `deployment.yaml` (`ai_assisted: true`) and never modifies shipped files under `examples/` or your install directory.
- **No silent bypasses or conflicting capacity models:** Never skips `gcluster` validators and never mixes mutually exclusive capacity models (Spot VMs, Reservations, and Dynamic Workload Scheduler Flex Start) on the same node pool.
- **Explicit confirmation before state changes:** Always shows a summary of planned changes (`[PROPOSED REMEDIATION PLAN]`) and waits for your explicit `yes` before deploying or destroying clusters, submitting or canceling jobs, creating secrets, or deleting files.
- **Safer GKE job defaults:** Uses Kubernetes Secrets instead of plain-text token environment variables, verifies queues and storage drivers before submission, and avoids piping `yes |` into interactive prompts.

## Next steps

- [Cluster Toolkit README](../README.md) — installation options, CLI overview, and architecture comparison.
- [`gcluster` Job Submission Guide](gcluster_job_guide.md) — detailed flags, storage mounts, and MaxText (JAX LLM) TPU examples.
- [Agent Instructions (`AGENTS.md`)](../AGENTS.md) and [Skills Authoring & Evals (`skills/README.md`)](../skills/README.md).
- [`llms.txt`](../llms.txt) and [`llms-full.txt`](../llms-full.txt) — concise and complete machine-readable blueprint and module indexes.
