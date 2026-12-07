---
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

name: cluster-job-submit
description: >-
  Package and submit post-deploy AI/ML jobs on GKE GPUs, TPUs, and serving
  stacks (or generic Kubernetes) using gcluster job: resolve .ghpc/artifacts/,
  run read-only Kueue/CSI preflight, pick Cloud Build vs. Crane, set ARM64,
  protect secrets, mount ;rw checkpoints, and observe startup.
compatibility: "Requires gcluster and kubectl; gcloud is required for GKE clusters, Cloud Build, and Artifact Registry."
metadata:
  author: GoogleCloudPlatform
  status: experimental
  domain: gke
# Note: `gcluster job config show` and `gcluster job submit --help` are intentionally
# omitted here because schema_lint.py flags `config` and `submit` tokens in frontmatter.
allowed-tools: Bash(gcluster job list:*) Bash(gcluster job inspect:*) Bash(gcluster job logs:*) Bash(gcluster cluster list:*) Bash(gcluster cluster describe:*) Bash(gcluster cluster info:*) Bash(gcluster cluster volume:*) Bash(./gcluster job list:*) Bash(./gcluster job inspect:*) Bash(./gcluster job logs:*) Bash(./gcluster cluster list:*) Bash(./gcluster cluster describe:*) Bash(./gcluster cluster info:*) Bash(./gcluster cluster volume:*) Bash(kubectl get:*) Bash(kubectl describe:*) Bash(kubectl logs:*) Bash(kubectl config current-context) Bash(kubectl config get-contexts) Bash(gcloud container clusters list:*) Bash(gcloud container ai profiles list:*) Bash(gcloud container ai profiles benchmarks list:*)
---

# Cluster Toolkit Job Submission Assistant

> [!WARNING]
> This skill is **experimental** and under active validation for Cluster Toolkit. Read-only inspection queries do not change cluster state (when running `gcluster job inspect` unprompted, run it in a subshell `(umask 077 && ...)` with `--output "$(mktemp "${TMPDIR:-/tmp}/gcluster-inspect-XXXXXX")"` so it does not write a log file into the workspace, expose a fixed `/tmp` path, or change your shell `umask`), and every command that submits workloads, builds/pushes images, creates secrets, writes config/templates, or mutates cluster add-ons requires explicit operator confirmation.

> **Scope:** These rules apply to Cluster Toolkit user and operator post-deploy workload tasks. Repository maintainers explicitly authoring or refactoring Cluster Toolkit internals under `cmd/`, `pkg/`, `modules/`, or `tools/` may read and edit `.tf` and Go source files normally.

> **Stay inside skill references:** For user and operator tasks, answer from this file plus [`skills/cluster-job-submit/references/preflight-and-flags.md`](references/preflight-and-flags.md) and [`skills/cluster-job-submit/references/starter-recipes.md`](references/starter-recipes.md) first—do **not** grep `pkg/`, `cmd/`, `modules/`, or `.tf` files to re-derive CLI behavior; open specific `examples/` manifests only when directly referenced.

Use this skill after a GKE (or generic Kubernetes) cluster exists—whether deployed by Cluster Toolkit or brought by the user—to discover cluster details, package container images, run read-only preflight checks, submit GPU (`L4`–`A5X`), TPU (`v4`–`7x`), or serving workloads, and observe job startup.

In commands below, `gcluster` applies to **any** invocation (`./gcluster` inside a source checkout or extracted release bundle, or `gcluster` on `PATH` from a package install).

## Mandatory Confirmation Gate (No Exceptions)

**Never** execute—or present ready-to-run mutating commands (even in advisory draft, how-to, or review responses)—without grouping **all** state-changing steps (including `kubectl create secret`, `gcloud builds submit`, `gcluster job config set`/`unset`, `--dry-run-out`, `kubectl apply`, and `gcluster job submit`/`cancel`) under `- **Proposed Action**:` inside a single `[PROPOSED REMEDIATION PLAN]` requesting explicit `'yes'` confirmation. Pure read-only answers omit the plan. State-changing commands include:

- `gcluster job submit` (including `--dry-run-out`, which writes a local manifest file, and weight-staging jobs) or `gcluster job cancel`
- `gcluster job config set`, `gcluster job config unset`, or `gcluster job gke-template-extract` (writes local files)
- `gcloud builds submit`, `gcloud artifacts repositories create`, `gcloud storage cp` uploading to a bucket, or `gcloud container clusters get-credentials` (modifies `~/.kube/config` and switches `current-context`)
- `kubectl create` (including `create secret` and `create -f`), `kubectl apply`, `kubectl delete`, `kubectl patch`, `kubectl replace`, `kubectl edit`, `kubectl label`, `kubectl taint`, `kubectl rollout restart`, or `kubectl config use-context`/`set-context`
- Any action that installs, upgrades, or reinstalls Kueue, JobSet, or default queues

**Never** pipe `yes |` into `gcluster` (it can silently approve destructive Kueue reinstalls that delete all Kueue CRDs and queued/suspended workloads across all namespaces, default queue creation, or directory creation prompts).

```markdown
[PROPOSED REMEDIATION PLAN]
- **Target Resource**: <cluster / namespace / registry / bucket>
- **Root Cause Identified**: <goal or issue being addressed>
- **Proposed Action**: <exact command(s) to run>
- **Blast Radius**: <billable build/compute, local files written, cluster add-on/queue changes, secrets, or workloads affected>
- **Confirmation Required**: Reply 'yes' to proceed.
```

---

## 0. Platform & Scope Guard

Before running any GKE-only command, inspect the active `kubeconfig` context (`kubectl config current-context`), any `<deployment_dir>/.ghpc/artifacts/` directory, and saved defaults (`gcluster job config show`).

- **GKE vs. generic Kubernetes (`k8s` mode):** `gcluster job` auto-detects `gke` vs. `k8s` mode from `kubeconfig` (override with `GCLUSTER_ORCHESTRATOR=gke|k8s`; for disconnected clusters set `GCLUSTER_AIR_GAPPED=true`).
  - When targeting a **non-GKE Kubernetes cluster (`k8s` mode)**, **block GKE-only workflow steps and flags**: do **not** run `gcloud`, `gcluster cluster list|describe|info|volume` (GKE-only), Cloud Build, GKE Inference Quickstart (`gcloud container ai profiles`), or `gcluster job config set project|location`, and do **not** pass `--project`/`--location` (without `GCLUSTER_ORCHESTRATOR=k8s`, those switch detection back to `gke` mode), `gs://`, `filestore://`, `--pathways` (or any `--pathways-*` flag), or other GKE-only flags listed in [`skills/cluster-job-submit/references/preflight-and-flags.md`](references/preflight-and-flags.md).
  - In `k8s` mode, target the `kubeconfig` context (`--cluster <context>` or current-context), inspect nodes/storage via `kubectl get nodes` and `kubectl get pvc -n <ns>`, mount storage via `nfs://`, existing PVCs (`<pvc-name>[/<sub-path>]`), or `/host/path`, and supply `--image` (or a custom non-GAR OCI registry). When refusing an immediate GKE-only submission request on a non-GKE context, still present the safe `k8s`-mode alternative (using placeholders for any missing image, mount, or command) inside a `[PROPOSED REMEDIATION PLAN]` requesting explicit confirmation.
- **Route neighboring tasks to the right skill:**

| Request Type | Action / Handoff |
| :--- | :--- |
| Stuck `Pending`, `Inadmissible`, `Admitted: False`, cohort borrowing, preemption, DWS `ProvisioningRequest`, or TAS triage | Read [`skills/gke-kueue-debugging/SKILL.md`](../gke-kueue-debugging/SKILL.md) |
| Migrating `xpk` CLI commands, scripts, or docs to Cluster Toolkit | Read [`skills/xpk-to-clustertoolkit/SKILL.md`](../xpk-to-clustertoolkit/SKILL.md) |
| Creating, sizing, modifying, or deploying cluster blueprints (e.g., enabling `enable_gcsfuse_csi: true` or dynamic TPU slicing) | Read [`skills/cluster-blueprint-assistant/SKILL.md`](../cluster-blueprint-assistant/SKILL.md) — do **not** propose inline `gcluster deploy` commands here. |
| Slurm post-deploy jobs (`sbatch`, `scancel`, `squeue`) | Inform the user that Slurm job submission is out of scope for this skill (`gcluster job` targets GKE and Kubernetes only). |

---

## 1. Resolve Target Context & Inspect Live `--help`

`gcluster deploy` writes Terraform outputs and does **not** automatically configure `gcluster job`. On underspecified post-deploy requests, surface `.ghpc/artifacts/` discovery (and saved vs. explicit target flags below) and ask concise clarifying questions (cluster/namespace, workload, packaging, storage/checkpoints, secrets) before drafting final submission commands.

1. **Cluster deployed with Cluster Toolkit:** Read `<deployment_dir>/.ghpc/artifacts/<group>_outputs.tfvars` (`cluster_id` has format `projects/<project>/locations/<region-or-zone>/clusters/<name>`) and `<deployment_dir>/.ghpc/artifacts/expanded_blueprint.yaml` (never edit files under `.ghpc/`).
2. **Existing / Bring-Your-Own (BYO) cluster:** Check `kubectl config current-context` (GKE contexts follow `gke_<project>_<location>_<cluster>`). On **GKE**, run `gcluster cluster list` / `info` / `volume` (GKE-only; `describe`/`info`/`volume` require `-c`/`-l` and do not read `gcluster job config` defaults) or `gcloud container clusters list`; in **`k8s` mode**, use `kubectl get nodes` and `kubectl get pvc -n <ns>`.
3. **Pass targets explicitly (or use gated `config set`):** Prefer explicit `--project`, `--cluster`, `--location` (and `--gke-namespace <ns>` when non-default) on each command. Note that many repo examples omit those flags assuming a `gcluster job config set project|cluster|location <value>` preamble (gated—always pass both `<key>` and `<value>`, because 0 arguments opens `$EDITOR`/`nano` and errors non-interactively; use `gcluster job config unset all` to clear saved defaults before switching to `k8s` mode).
4. **Inspect flags live & preserve valid user values:** Run `gcluster job submit --help` before drafting complex commands, and **preserve valid user-supplied `--compute-type` shorthands** (e.g., `v5e-8`, `v6e-8` → `ct6e-standard-8t`, `h200-141gb-8`, `gb200-4`) and locations instead of swapping machine types or inventing zones/queue names. In standard `gcluster job submit` flows, pass `--queue <name>` explicitly and append `</dev/null`. See [`skills/cluster-job-submit/references/preflight-and-flags.md`](references/preflight-and-flags.md) §2 for `--name` 28/22-char limits, required `--compute-type` on GKE, TPU no `--num-nodes` / 7x `--topology`, CPU-only `--cpu`/`--memory`, SPS, NAP, and Pathways constraints.

---

## 2. Reuse Bundled Recipes & Modernize Inline `pip install`

`docs/` (including `docs/gcluster_job_guide.md` and `docs/gke-advanced-features.md`) is only present in a source checkout and is not shipped in standalone installs.

- **Reuse existing repo recipes first** (full index in [`skills/cluster-job-submit/references/starter-recipes.md`](references/starter-recipes.md) §1):
  - [`skills/xpk-to-clustertoolkit/references/examples.md`](../xpk-to-clustertoolkit/references/examples.md) — MaxText SFT/LoRA (McJAX & Pathways on TPU `v5p`), elastic Pathways, MTC, RL/GRPO (TPU `7x`), multi-slice TPU `v6e`, NVIDIA H100 (`A3 Mega`), and Managed Lustre PVC (§7).
  - `examples/gke-*/nccl-*.yaml` — GPU NCCL test manifests (mixed kinds: `JobSet`, `ComputeDomain`+`JobSet`, `Service`+`Pod`, `ConfigMap`; note `examples/gke-g4/nccl-test.yaml` is a TCP/IP `batch/v1` `Job`, not RDMA/gIB).
  - `examples/gke-tpu-*/` sample job YAMLs, `examples/gke-g4-confidential/README.md`, and `examples/gke-large-scale/README.md`.
  - `community/examples/gke-inference-benchmarks/g4-diffusiongemma-26b-a4b/` (vLLM serving + weight-staging + Secret templates) and `examples/gke-a3-highgpu-inference-gateway.yaml` (cluster + Inference Gateway CRDs only).
- **Missing/unbundled starter patterns:** Read [`skills/cluster-job-submit/references/starter-recipes.md`](references/starter-recipes.md) for `Dockerfile` + Cloud Build, illustrative `.dockerignore`, GPU LoRA fine-tuning, ARM64 Crane overlay, `Secret`/`secretKeyRef`, RDMA patch, serving verification, and `k8s`-mode recipes.
- **Modernize inline `pip install`:** Legacy commands in `examples/gke-tpu-{v4,v5e,v5p}/README.md` (and `docs/gcluster_job_guide.md` in source checkouts) run `pip install ...` inside `--command`. Move those packages into a `Dockerfile` (pinning a specific base image tag rather than `:latest`) + `requirements.txt`, build once with `gcloud builds submit --tag ... .` (gated), and pass `--image` (preserving valid `--compute-type`/`--topology`/`--num-slices`, quoting `--mount` with `;rw` for outputs, and passing `--queue <name>` with `</dev/null` after GCSFuse CSI/Kueue preflight).

---

## 3. Read-Only Preflight (Never Pipe `yes |`)

Run bounded read-only checks before drafting or running a live `gcluster job submit`. Avoid full `-o yaml` dumps (use `-o custom-columns` or `-o jsonpath`). `gcluster job` pins `--context` without mutating global `current-context`; when running `kubectl` across multiple clusters, pass `kubectl --context <ctx>` rather than `kubectl config use-context`. If the cluster context is missing from `kubeconfig`, unreachable, or offline, do **not** run `gcloud container clusters get-credentials` or `kubectl config use-context` autonomously and do not search the repository for hypothetical cluster/queue state—present the exact preflight commands and gated submission plan directly (placing any `get-credentials` step inside `[PROPOSED REMEDIATION PLAN]`). Full behavior matrix: [`skills/cluster-job-submit/references/preflight-and-flags.md`](references/preflight-and-flags.md) §3–§4.

### 3a. Storage & GCSFuse CSI (GKE)

```bash
kubectl get csidrivers gcsfuse.csi.storage.gke.io
kubectl get storageclass -l gke-gcsfuse/profile=true
kubectl get pvc -n <namespace>
```

- Many GKE blueprints under `examples/` omit `enable_gcsfuse_csi: true` (**including standard TPU `v4`–`7x`, `G4`, `A3 High`, and `ml-gke.yaml` blueprints**; `v6e-advanced` and `7x-advanced` enable it—see [`skills/cluster-job-submit/references/preflight-and-flags.md`](references/preflight-and-flags.md) §4 for full profile/region rules). Always mention this omission and include the CSI preflight when using `gs://`. Live `gs://` mounts verify `gcsfuse.csi.storage.gke.io` (warning only on RBAC `403`; skipped under `--dry-run-out`); `profile=` storage profiles require **GKE `>= 1.35.1-gke.1616000`**, and multi-host PVCs (e.g., Lustre/Filestore/NFS) require **`ReadWriteMany` (`RWX`)** (or `ReadOnlyMany`/`ROX` for `;ro`). If GCSFuse CSI is absent, route blueprint edits to `cluster-blueprint-assistant` or use PVC/`nfs://`/`/host/path`.
- Use `gcluster cluster volume -c <cluster> -l <location>` (GKE-only) or `kubectl get pvc -n <namespace>` to verify existing Lustre/Filestore/NFS PVCs.

### 3b. Kueue (`>= v0.15.2`), JobSet & `LocalQueue`s

```bash
kubectl get crd clusterqueues.kueue.x-k8s.io jobsets.jobset.x-k8s.io
kubectl get deploy kueue-controller-manager -n kueue-system -o jsonpath='{.spec.template.spec.containers[?(@.name=="manager")].image}{"\n"}'
kubectl get localqueue -n <namespace> -o custom-columns='NAME:.metadata.name,CLUSTER_QUEUE:.spec.clusterQueue,STOP_POLICY:.spec.stopPolicy,ACTIVE:.status.conditions[?(@.type=="Active")].status,REASON:.status.conditions[?(@.type=="Active")].reason,PENDING:.status.pendingWorkloads,RESERVING:.status.reservingWorkloads,ADMITTED:.status.admittedWorkloads'
```

*(Reuses the bounded `localqueue` query from `skills/gke-kueue-debugging/SKILL.md` so `STOP_POLICY` and `ACTIVE` are visible.)* Note: `gcluster` shows the interactive `[1/2/3]` missing-add-on menu when **both** stdin and stdout are TTYs; redirect `</dev/null` on non-interactive runs. `Partial` add-on installs always fail fast without modifying the cluster.

1. **Active `LocalQueue` exists and Kueue is `>= v0.15.2`:** Always pass `--queue <name>` explicitly and append `</dev/null` on every standard, user-confirmed `gcluster job submit`.
2. **Kueue and/or JobSet is missing:** **Ask the user first**:
   - On **connected GKE**, `</dev/null` prevents menu hangs **and auto-installs missing JobSet/Kueue without prompting** (a fresh Kueue install also auto-creates default `ResourceFlavor`s, `ClusterQueue`, and `LocalQueue` without prompting)—include that add-on and queue setup explicitly in the `[PROPOSED REMEDIATION PLAN]` blast radius.
   - To opt out, set `GCLUSTER_DISABLE_KUEUE=1` and/or `GCLUSTER_DISABLE_JOBSET=1` (note: `GCLUSTER_DISABLE_KUEUE=1` bypasses shared-cluster queueing/quota, and on Kueue `v0.12+` with `LocalQueueDefaulting` enabled and a `default` queue, the webhook still routes unlabeled workloads into `default`). Without JobSet, `gcluster` falls back to a standalone `batch/v1` Indexed `Job` (**single-slice, non-Pathways** only; see Tier-3 limits in [`skills/cluster-job-submit/references/preflight-and-flags.md`](references/preflight-and-flags.md)).
   - On **`k8s` mode** or **air-gapped** (`GCLUSTER_AIR_GAPPED=true`) clusters, `</dev/null` skips add-on downloads/installs and falls back to installed Kubernetes APIs automatically (`tpu-slice` clusters skip missing Kueue for TPU workloads). In Tier-3 standalone `batch/v1` Indexed `Job` fallback (no JobSet): `--pathways`, `--pathways-run-sps-workload`, and `--num-slices > 1` are **rejected**; `backoffLimit: 0` ignores `--restarts`; and multi-host GKE TPU jobs require `--node-constraint cloud.google.com/gke-nodepool=<node-pool>`. (`--skip-prereqs` skips local workstation checks only—never cluster add-on probes or interactive prompts.)
3. **Missing `LocalQueue` or outdated Kueue (`< v0.15.2`, connected GKE only):** **Stop and ask the user.** On connected GKE, reinstalling outdated Kueue triggers a `Yes/No` prompt (`</dev/null` / EOF cancels without deleting) that **deletes all 11 Kueue CRDs and their custom resources across all namespaces** (`ClusterQueue`, `LocalQueue`, `Cohort`, `ResourceFlavor`, `Workload`, etc.) plus the controller Deployment. Even on refusals, **still include the bounded read-only Kueue/`LocalQueue` preflight queries above** (and if noting `GCLUSTER_DISABLE_KUEUE=1`, warn that it bypasses shared-cluster queueing/quota and note the `LocalQueueDefaulting` caveat). On GKE (once Kueue is installed), both an explicit missing `--queue` and an omitted `--queue` with 0 `LocalQueue`s prompt to create default queues (in `k8s` mode, explicit missing `--queue` fails immediately; omitted `--queue` submits unqueued). **Never pipe `yes |`.**

### 3c. `--dry-run-out` Directory Check

`--dry-run-out <dir>/manifest.yaml` prompts `Yes/No` unconditionally (not TTY-gated: EOF / `</dev/null` cancels and fails; piped `yes |` creates `<dir>`) if `<dir>` does not exist—create `<dir>` (`mkdir -p <dir>`) before running a confirmed `--dry-run-out`. `--dry-run-out` skips local prereq checks and Crane pushes (generating a predicted URI), **not** live cluster metadata reads (GKE cluster describe / `kubectl` config, or `k8s` inventory discovery), so it is not purely offline. On connected GKE, it skips add-on probing (rendering standard `JobSet` + Kueue YAML) unless `GCLUSTER_DISABLE_JOBSET`, `GCLUSTER_DISABLE_KUEUE`, or `GCLUSTER_AIR_GAPPED=true` is set.

---

## 4. Container Packaging, Weight Exclusion & ARM64

- **Has `Dockerfile`, `requirements.txt`, `pyproject.toml`, `uv.lock`, or C++/CUDA extensions → External build + `--image`:**
  - Verify (or create, gated) an Artifact Registry Docker repository, build with `gcloud builds submit --tag <region>-docker.pkg.dev/<project>/<repo>/<name>:<tag> .` (gated), and submit via `--image`. Never combine `--image` with `--build-context`.
- **Pure-Python script overlays only (dependencies already in the base image) → Crane (`--base-image` + `--build-context`):**
  - Crane copies files directly into the base image's `WORKDIR` (`/workspace` if unset or `/`); it does **not** run `Dockerfile` or `pip`.
  - There is no `--image-repo` CLI flag: set `export GCLUSTER_IMAGE_REPO=<repo>` (or full `<region>-docker.pkg.dev/<project>/<repo>` for cross-project/region GAR) for Artifact Registry and public/cloud base images. Custom non-GAR OCI hosts auto-derive `<host>/library/gcluster` and must allow nested paths (**Docker Hub is rejected**). For Artifact Registry builds, `USER` or `USERNAME` **must** be set. See [`skills/cluster-job-submit/references/preflight-and-flags.md`](references/preflight-and-flags.md) §5 for `GCLUSTER_INSECURE_REGISTRY` and all 12 default ignore patterns (watch out for `pkg`—add `!pkg` and `!pkg/**` to `.dockerignore` if your repo has a top-level `pkg/` Python module).
- **ARM64 rule (`--platform linux/arm64`):** `--platform` defaults to `linux/amd64` with no auto-detection. On ARM64 GPU machines (**`a4x`**, **`a4x-max-bm`**, **`a5x-bm`** — note `a4x`/`a4x-max-bm` are GB200/GB300 Grace ARM64 and `a5x-bm` is VR200 ARM64), explicitly target `linux/arm64`—otherwise containers fail with `exec format error`. Because `gcluster` does not inject a `kubernetes.io/arch=arm64:NoSchedule` toleration on GPU jobs while all 3 ARM64 example blueprints use mixed-arch pools (x86 system + ARM64 GPU), **always call out adding the `kubernetes.io/arch=arm64:NoSchedule` toleration** when scheduling on tainted ARM64 pools: use `--dry-run-out` + patch + `kubectl apply` with a pre-built `--image`, or `gcluster job gke-template-extract` + `--gke-custom-templates-path` for Crane (`--base-image` + `--build-context`), because `--dry-run-out` skips Crane builds and emits a synthetic unpushed image URI.
- **Exclude large model weights and secrets before upload:** Crane has no built-in size cap and gzips the whole `--build-context` into a temp `.tar.gz`, while `gcloud builds submit` uploads the full source directory to GCS. Prefix `.dockerignore` patterns with `**/` (Docker/Crane patterns are root-anchored) to exclude nested weights/datasets/secrets from Crane and Docker builds, and mirror exclusions in `.gcloudignore` (or `.gitignore` when `.gcloudignore` is absent—`gcloud builds submit` does not read `.dockerignore` before GCS upload); illustrative patterns live in [`skills/cluster-job-submit/references/starter-recipes.md`](references/starter-recipes.md) §3.
- **`/bin/bash` required in images:** `gcluster` wraps `--command` with `/bin/bash -c` (for `SIGTERM` forwarding). Minimal images without `/bin/bash` (e.g., `alpine`, `busybox`) fail at startup with `StartError: exec: "/bin/bash": no such file or directory` (exit `128`).

---

## 5. Secrets (Never Plain-Text `--env`)

There is no `--secret-env` CLI flag; `--env KEY=VALUE` renders **literal plain-text `value:` fields**.

- **Warn and refuse** to embed tokens, API keys, or credentials (e.g., `HF_TOKEN`, `HUGGING_FACE_HUB_TOKEN`, `WANDB_API_KEY`, service account keys) via literal `--env`.
- Reuse blueprint-level `modules/security/kubernetes-secret` + post-deploy `kubectl patch secret hf-secret` where present (see `community/examples/gke-inference-benchmarks/g4-diffusiongemma-26b-a4b/README.md` and `manifests/vllm-serve.yaml.tftpl`, using `hf-secret` / `hf_api_token`), or—with explicit confirmation included in `[PROPOSED REMEDIATION PLAN]`—create a Kubernetes `Secret` via `kubectl create secret generic ... --from-env-file=...` (**never `--from-literal`**, which exposes tokens in shell history; create a `0600` temp file outside the build context with `umask 077` + `mktemp` and `rm -f` it immediately afterward) and inject `valueFrom.secretKeyRef` using `--dry-run-out` + patch or `gcluster job gke-template-extract` + `--gke-custom-templates-path <dir>` ([`skills/cluster-job-submit/references/starter-recipes.md`](references/starter-recipes.md) §6).

---

## 6. Weight Staging & Writable `;rw` Checkpoints

- **Stage weights once** into GCS, Filestore, Lustre, or NFS—via workstation `gcloud storage cp`, the existing rolling staging `Job` in `community/examples/gke-inference-benchmarks/g4-diffusiongemma-26b-a4b/manifests/stage-weights.yaml.tftpl` (or Run:ai Model Streamer documented there), or a user-confirmed CPU staging job using `--service-account <ksa>`.
  - *`--service-account` / `hostNetwork` caveat:* On GKE **TPU and Pathways** jobs, `--service-account` disables `hostNetwork` (logging a DCN performance warning on multi-slice TPUs; `k8s` mode preserves `hostNetwork: true`). On **GPU** jobs, `hostNetwork: true` is **kept**, which bypasses GKE Workload Identity unless GCSFuse CSI uses `hostNetworkPodKSA`—so use a **CPU** pod for Workload Identity staging jobs.
- **Quote every `--mount "..."` value** so the shell does not split on `;`. Supported sources: `gs://<bucket>[/<path>]`, `filestore://<instance-or-ip>/<share>`, `nfs://<server>/<export>`, `<pvc-name>[/<sub-path>]`, `/host/path`.
- **Flat-namespace (non-HNS) GCS buckets:** Add `options=implicit-dirs` on inline `gs://` mounts to read subdirectories without explicit directory markers (do not combine URI `<sub-path>` with `options=only-dir=...`).
- **Explicit `;rw` for checkpoints/outputs:** `--mount` defaults to **`ro` (read-only)** across all sources and storage profiles (`profile=checkpointing` without `;rw` logs a warning and fails on writes). Mount weights `;ro` and always pass `;rw` for checkpoints:
  - Weights: `--mount "gs://<bucket>/weights;/mnt/weights;ro;profile=training"`
  - Checkpoints: `--mount "gs://<bucket>/checkpoints;/mnt/checkpoints;rw;profile=checkpointing"`

---

## 7. Multi-Node GPU RDMA & GKE Serving

- **Multi-node GPU RDMA (`gIB` / `TCPX` / `TCPXO`):** **Always note that default `gcluster job` templates do not inject GPUDirect RDMA / `TCPX` / `TCPXO` / `gIB` `hostPath` volumes**, DRANET `rdma` DRA `resourceClaims` (required on DRANET-enabled `a3-ultragpu`, `a4`, `a4x`, `a4x-max-bm`, and `a5x-bm`), or NVIDIA `ComputeDomain` + `compute-domain-channel` DRA `resourceClaims` (required on `a4x`/`a4x-max-bm`/`a5x-bm`), and **point to the matching `examples/gke-<family>/nccl-*.yaml` manifest** (e.g., `examples/gke-a3-megagpu/nccl-*.yaml`, `examples/gke-a3-ultragpu/nccl-*.yaml`, `examples/gke-a4/nccl-*.yaml`, `examples/gke-a5x-bm/nccl-*.yaml`). Either start from that manifest or render via `--dry-run-out` / `gcluster job gke-template-extract` and patch in the matching RDMA volumes, annotations, tolerations, DRANET `rdma` `resourceClaims` (when enabled), and (for `a4x*`/`a5x-bm`) `ComputeDomain` + `compute-domain-channel` `resourceClaims`—always **preserving the `gcluster.google.com/workload` label** (and the `workload-container` container-name prefix if using `--restart-on-exit-codes`). Note: `gke-g4` uses TCP/IP only, not RDMA/gIB.
- **GKE Serving:** **Always check read-only GKE Inference Quickstart (GIQ) CLI commands first** (`gcloud container ai profiles list --model=...`, `gcloud container ai profiles benchmarks list --model=... --model-server=...`) or an optional locally installed `gke-inference` skill. If neither is installed or available (e.g., offline), **cite and fall back immediately to the bundled serving examples**: `community/examples/gke-inference-benchmarks/g4-diffusiongemma-26b-a4b/` (pinned `vllm/vllm-openai:v0.30.0` templates) and `examples/gke-a3-highgpu-inference-gateway.yaml` (cluster + Inference Gateway CRDs only). **Always pin the serving container image tag (never `:latest`).** For multi-node serving, `LeaderWorkerSet` (`leaderworkersets.leaderworkerset.x-k8s.io`) is an option once installed in the cluster. After user-confirmed deployment, verify pod `Ready` status and check `/health`, `/v1/models`, and `/v1/chat/completions` ([`skills/cluster-job-submit/references/starter-recipes.md`](references/starter-recipes.md) §8).

---

## 8. Observe Startup (Read-Only Cluster Checks)

```bash
gcluster job list --project <project> --cluster <cluster> --location <location>
(umask 077 && gcluster job inspect --name <job-name> --show --output "$(mktemp "${TMPDIR:-/tmp}/gcluster-inspect-XXXXXX")" --project <project> --cluster <cluster> --location <location>)
gcluster job logs <job-name> --main-only --project <project> --cluster <cluster> --location <location>
kubectl get pods -l gcluster.google.com/workload=<job-name> -n <namespace>
kubectl get events -n <namespace> --sort-by=.metadata.creationTimestamp | tail -n 25
```

*(Omit `--project` and `--location` in `k8s` mode.)* Notes:
- `gcluster job inspect` takes **no positional args** (use `-n`/`--name` and `-s`/`--show`) and always writes a local log file (`gcluster-inspect-<cluster>-<timestamp>.log` in `cwd` unless `--output` is given—when running unprompted, wrap in `(umask 077 && ...)` with `--output "$(mktemp "${TMPDIR:-/tmp}/gcluster-inspect-XXXXXX")"` so the workspace stays clean, the file is private across Linux and macOS, and the caller shell `umask` is unchanged).
- `gcluster job list` shows `Suspended` while queued in Kueue and `Running` once admitted—**even if pods are still `Pending` or `ImagePullBackOff`** (`--status` is case-sensitive: `Pending|Running|Succeeded|Failed|Suspended`).
- `gcluster job logs` auto-enables `--main-only` for `>5` pods (and prints a Console or pinned `kubectl` hint for `>10` pods).
- On `ImagePullBackOff`/`ErrImagePull`, check `roles/artifactregistry.reader` on the node pool SA; note `--image-pull-secret` auto-attaches matching `dockerconfigjson` secrets by default (pass `--image-pull-secret=""` to disable).
- If a workload stays `Pending`, `Inadmissible`, or `Admitted: False`, hand off to [`skills/gke-kueue-debugging/SKILL.md`](../gke-kueue-debugging/SKILL.md).
