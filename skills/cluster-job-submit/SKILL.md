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
  Package and submit post-deploy AI/ML workloads onto an existing GKE or
  Kubernetes cluster with gcluster job: resolve cluster context, run pinned
  preflight checks, build images safely, protect secrets, mount writable
  checkpoints, and observe startup.
compatibility: "Requires gcluster and kubectl; GKE also requires gcloud and gke-gcloud-auth-plugin."
metadata:
  author: GoogleCloudPlatform
  status: experimental
  domain: gke
# Strictly read-only commands only. `submit --help` and `config show` are omitted
# for schema_lint.py; `job list|logs|inspect` and `cluster volume` are omitted
# because they run `get-credentials` on GKE when context is missing/unreachable
# (`job inspect` also writes a local log file and runs `kubectl exec` on SPS).
allowed-tools: >-
  Bash(gcluster cluster list:*)
  Bash(gcluster cluster describe:*)
  Bash(gcluster cluster info:*)
  Bash(./gcluster cluster list:*)
  Bash(./gcluster cluster describe:*)
  Bash(./gcluster cluster info:*)
  Bash(kubectl get:*)
  Bash(kubectl describe:*)
  Bash(kubectl logs:*)
  Bash(kubectl config current-context)
  Bash(kubectl config get-contexts:*)
  Bash(gcloud container clusters list:*)
  Bash(gcloud container ai profiles list:*)
  Bash(gcloud container ai profiles benchmarks list:*)
---

# Cluster Toolkit Job Submission Assistant

> [!WARNING]
> This skill is **experimental**. Every command that submits workloads, builds/pushes images, creates secrets, writes local files or `~/.kube/config`, or changes cluster add-ons requires explicit user confirmation.

> **Scope:** Applies to user/operator post-deploy tasks. Maintainers working on `cmd/`, `pkg/`, `modules/`, or `tools/` may read/edit Go and Terraform files normally.

> **Source of truth:** Answer from this file, [`skills/cluster-job-submit/references/starter-recipes.md`](references/starter-recipes.md), and live `gcluster job submit --help`. When drafting a `cloudbuild.yaml`, `.dockerignore`, standalone TPU command, Crane overlay, `Secret`/`secretKeyRef` snippet, RDMA patch, serving verification, or `k8s` command, **read [`skills/cluster-job-submit/references/starter-recipes.md`](references/starter-recipes.md) first** rather than guessing from memory or searching `examples/`. Do not grep `pkg/`, `cmd/`, `modules/`, or `.tf` files. If `gcluster --help` or a CLI error disagrees with this file, follow the CLI and tell the user.

Use **only** after a GKE or Kubernetes cluster already exists (`gcluster` = `./gcluster` or `gcluster` on `PATH`). If no existing cluster or `gcluster job` command is named (for example, greenfield model fine-tuning, training, or serving), load `skills/cluster-blueprint-assistant/SKILL.md` first for hardware/HBM sizing and cluster provisioning.

## Mandatory Confirmation Gate

**Never** write files or helper scripts (such as `.sh` files) in the workspace, execute mutating commands, or emit ungated, ready-to-run mutating commands outside `[PROPOSED REMEDIATION PLAN]`. Place all read-only preflight commands and YAML patch snippets (`secretKeyRef`, RDMA, ARM64 toleration) **before** `[PROPOSED REMEDIATION PLAN]`, and put a single `[PROPOSED REMEDIATION PLAN]` **last** with **all** state-changing shell commands written inline inside its single `- **Proposed Action**:` code block requesting explicit `'yes'` confirmation; never add a post-plan section with shell commands. Exception: for `--dry-run-out` + patch + `kubectl apply`, put `mkdir -p <dir>` (explaining `--dry-run-out` prompts `[Y/n]` if `<dir>` is missing and overwrites with `0600`) and `gcluster job submit ... --dry-run-out ... </dev/null` directly in the block, end the block after `--dry-run-out`, and propose `kubectl apply` in a follow-up plan once the patch and the `kueue.x-k8s.io/queue-name` check are done (unless the patch itself is an inline command in the block), so one `'yes'` never applies an unpatched manifest. Pure read-only or conceptual answers omit the plan (show flag snippets only, not runnable mutating commands).

State-changing commands include:
- `gcluster job submit` (including `--dry-run-out`, staging jobs), `gcluster job cancel`, `gcluster job inspect` (always writes/truncates a local log file and runs `kubectl exec` on SPS worker sidecars), `gcluster job config set|unset`, `gcluster job gke-template-extract`
- `gcloud builds submit`, `gcloud artifacts repositories create`, `gcloud storage cp` uploads, `gcloud container clusters get-credentials`
- First-contact GKE `gcluster job list|logs` and `gcluster cluster volume` when `gke_<project>_<location>_<cluster>` is missing/unreachable (they run `get-credentials`, rewriting `~/.kube/config` and `current-context`; once context exists, `gcluster job list|logs` and `kubectl --context <ctx> get pods/events` are read-only, as are `gcluster cluster list|describe|info`)
- Mutating `kubectl` (`create`, `apply`, `delete`, `patch`, `replace`, `edit`, `label`, `taint`, `rollout restart`, `config use-context|set-context`)
- Installing, upgrading, or reinstalling Kueue, JobSet, default queues, `PriorityClass`es, or GCE workload policies

**Hard safety rules:**
- **Never feed stdin to `gcluster`:** Ban `yes |`, `echo |`, `printf ... |`, and heredocs (`<<`). Local `[Y/n]` prompts (`--dry-run-out`, `gke-template-extract`) approve on an empty line; outdated Kueue (`< v0.15.2`) re-install uses a `[y/N]` prompt (Enter declines) and always fails fast without an interactive TTY on both stdin and stdout—confirming it interactively still deletes all Kueue CRDs, every Kueue custom resource across all namespaces (queues, flavors, cohorts, active/queued workloads), and the controller Deployment. Missing GKE `LocalQueue` prompts also fail fast without a TTY whenever admin-managed (non-`default`) `ClusterQueue`s exist, an explicit `--queue` is missing, or `ClusterQueue` listing is forbidden (when `--queue` is omitted and zero `ClusterQueue`s or only `default` exist, non-interactive GKE auto-creates default queues without reading stdin). Always call out both the stdin-piping / local `[Y/n]` empty-line risk and the outdated Kueue (`< v0.15.2`) reinstall CRD/workload wipe whenever stdin piping or outdated Kueue is mentioned (even if kubeconfig context is absent), and **always append `</dev/null`** to every `gcluster job submit` command (including reviewed/improved examples).
- **Protect Secrets (never `--env`, `--from-literal`, or value dumps):** Create Secrets via gated `--from-env-file` from a `0600` temp file (read `starter-recipes.md` §7) and inject via `secretKeyRef`; never pass secrets in `--env`, never use `--from-literal`, and never run `kubectl get secret -o yaml` or `-o jsonpath`.
- **Reviewable plans vs. missing inputs:** When drafting a requested step-by-step workflow, post-deploy cluster handoff (from `<deployment_dir>/.ghpc/artifacts/`), or safe replacement for a known cluster (for example, replacing `yes |` or plain-text `--env`), put **all** concrete mutating steps (including first-contact `get-credentials` and `gcluster job submit ... </dev/null`) inside `[PROPOSED REMEDIATION PLAN]` and call out remaining values (`IMAGE_REPO`, `LOCAL_QUEUE`, or `--command`) to confirm before execution. Only omit `[PROPOSED REMEDIATION PLAN]` when refusing an incompatible request (such as GKE-only steps on `k8s`) or when the target cluster or workload (image and mounts/command) is largely unspecified: explain safe alternatives conceptually and ask concise clarifying questions **without** printing ready-to-run mutating commands or asking `'yes'` on placeholder values.
- **Missing, unreachable, or offline context:** Never run `get-credentials` or `kubectl config use-context` autonomously and never search the repo for hypothetical cluster/queue state; present pinned preflight commands and gate `get-credentials` in the plan.

````markdown
[PROPOSED REMEDIATION PLAN]
- **Target Resource**: <cluster / namespace / registry / bucket>
- **Root Cause Identified**: <goal or issue>
- **Proposed Action**:
  ```bash
  # <exact commands to run>
  ```
- **Blast Radius**: <billable build/compute, local/kubeconfig writes, add-ons, queues, PriorityClasses, workload policies, secrets, or workloads>
- **Confirmation Required**: Reply 'yes' to proceed.
````

## 0. Platform & Scope Guard

Inspect `kubectl config current-context`, `<deployment_dir>/.ghpc/artifacts/`, and `gcluster job config show` before any GKE command.

- **Non-GKE Kubernetes (`k8s` mode):** Block all GKE-only tools/flags (`gcloud`, `gcluster cluster ...`, Cloud Build, GIQ, `gcluster job config set project|location`, `--project`, `--location` [switches back to `gke` unless `GCLUSTER_ORCHESTRATOR=k8s`], `gs://`, `filestore://`, `--pathways*`, `--placement-policy`, `--gke-mtc-*`, `--gke-nap-*`, `--gke-disable-parallel-containers`, `--gke-scheduler gke.io/*`).
- **Safe `k8s` defaults:** Target `--cluster <ctx>` (non-GKE contexts drop saved `project`/`location`) or current-context; set `GCLUSTER_ORCHESTRATOR=k8s` or run gated `gcluster job config unset all` if saved GKE defaults persist, and set `GCLUSTER_AIR_GAPPED=true` on air-gapped / no-outbound-internet clusters. Use `nfs://`, an existing PVC (`<pvc-name>[/<sub-path>]`), or `/host/path`, plus `--image` or a non-GAR OCI registry.
- **Handoffs:**

| Request Type | Action |
| :--- | :--- |
| Queued/unadmitted workload (`Suspended`, `Inadmissible`, `Admitted: False`, borrowing, preemption, DWS, TAS) | Use the `gke-kueue-debugging` skill (`skills/gke-kueue-debugging/SKILL.md`) |
| Migrating `xpk` commands, scripts, or docs | Use the `xpk-to-clustertoolkit` skill (`skills/xpk-to-clustertoolkit/SKILL.md`) |
| Blueprint edits (`enable_gcsfuse_csi: true`, dynamic TPU slicing) | Use the `cluster-blueprint-assistant` skill (`skills/cluster-blueprint-assistant/SKILL.md`) (no `gcluster deploy` here) |
| Slurm jobs (`sbatch`, `scancel`, `squeue`) | Out of scope (`gcluster job` targets GKE/Kubernetes only) |

## 1. Target Context & Live `--help`

`gcluster deploy` does not configure `gcluster job` automatically.

1. **Toolkit cluster:** Read `<deployment_dir>/.ghpc/artifacts/expanded_blueprint.yaml` first (`project_id`, `region`/`zone`, `deployment_name`, machine/accelerator type) and cite the extracted values in your response. Only inspect `instructions_<cluster_module_id>` in `<group>_outputs.tfvars` if needed (`read_file` may skip gitignored `*.tfvars`; blueprints do not export `cluster_id`). Never edit `.ghpc/`.
2. **Existing/BYO cluster:** Run `kubectl config get-contexts -o name` (GKE: `gke_<project>_<location>_<cluster>`). On GKE, `gcluster cluster list|describe|info` (`describe`/`info` require `-c`/`-l` and ignore `gcluster job config` defaults) and `gcloud container clusters list` are read-only; in `k8s`, run `kubectl get nodes` and `kubectl get pvc -n <ns>`.
3. **Gate first-contact GKE credentials:** If `gke_<project>_<location>_<cluster>` is missing or unreachable, **NEVER execute `gcloud container clusters get-credentials` yourself** (and do not run GKE `gcluster job` or `gcluster cluster volume`); explicitly explain that first-contact GKE `gcluster job` commands implicitly invoke `get-credentials` (rewriting `~/.kube/config` and `current-context`), stop probing, and put `get-credentials` inside `[PROPOSED REMEDIATION PLAN]`.
4. **Explicit flags & `--help`:** Pass `--project`, `--cluster`, `--location`, and `--gke-namespace <ns>` on GKE (never run `gcluster job config set` with 0 args). Inspect `gcluster job submit --help` live and preserve valid `--compute-type` shorthands (`v5e-8`, `v6e-8`, `h200-141gb-8`, `gb200-4`), topologies, and queue names.

**Key limits not shown in `--help`:**
- `--name` max **28 chars** (standard) / **22 chars** (`--pathways`); `--pathways` also requires `--pathways-gcs-location="gs://..."`.
- `--compute-type` required on GKE (except `--pathways-run-sps-workload`), optional in `k8s`; TPU rejects `--num-nodes`; TPU `7x` requires `tpu7x` or `tpu7x-standard-4t` + explicit 3D `--topology` (no `tpu7x-32`).
- `v6e-8` maps to `ct6e-standard-8t` (or `ct6e-standard-4t` on 4t-only pools).

## 2. Pinned Read-Only Preflight

Always pin `kubectl` with `--context <ctx>` (e.g. `gke_<project>_<location>_<cluster>`). Keep preflight bounded (avoid `-o yaml` dumps and unnecessary `get secrets`/`sa` calls). When a user-named cluster context is absent from `kubeconfig`, **never execute `gcloud container clusters get-credentials`**, `grep_search`/`list_directory`, or probe nonexistent clusters—present these pinned preflight commands and the gated plan directly:

```bash
kubectl --context <ctx> get csidrivers gcsfuse.csi.storage.gke.io
kubectl --context <ctx> get storageclass gcsfusecsi-training gcsfusecsi-checkpointing gcsfusecsi-serving --ignore-not-found
kubectl --context <ctx> get pvc -n <ns>
kubectl --context <ctx> get crd clusterqueues.kueue.x-k8s.io jobsets.jobset.x-k8s.io
kubectl --context <ctx> get deploy kueue-controller-manager -n kueue-system -o jsonpath='{.spec.template.spec.containers[?(@.name=="manager")].image}{"\n"}'
kubectl --context <ctx> get localqueue -n <ns> -o custom-columns='NAME:.metadata.name,CLUSTER_QUEUE:.spec.clusterQueue,STOP_POLICY:.spec.stopPolicy,ACTIVE:.status.conditions[?(@.type=="Active")].status,PENDING:.status.pendingWorkloads,ADMITTED:.status.admittedWorkloads'
```

Decision rules:
1. **GCSFuse CSI (`gs://`):** Flagship GPU and `*-advanced` TPU blueprints enable `enable_gcsfuse_csi: true`, whereas standard TPU blueprints (`gke-tpu-{v4,v5e,v5p,v6e,7x}`), `gke-a3-highgpu`, `gke-g4`, and `ml-gke.yaml` omit it—always note this omission on TPU `gs://` requests and verify CSI. If absent, avoid imperative `gcloud container clusters update --update-addons=...` on Toolkit-managed clusters (causes Terraform drift); route blueprint edits to `cluster-blueprint-assistant`, or use PVC (`ReadWriteMany`, or `ReadOnlyMany` for `;ro`, on multi-host), `nfs://`, or `/host/path`.
2. **Active `LocalQueue` + Kueue `>= v0.15.2`:** Pass `--queue <name>` and `</dev/null`.
3. **Kueue or JobSet missing (connected GKE):** Without **both** stdin and stdout TTYs, `gcluster` runs non-interactively and auto-installs missing JobSet/Kueue from GitHub **with or without `</dev/null`**. Fresh Kueue install creates default `ResourceFlavor`s, a `default` `ClusterQueue` (`namespaceSelector: {}`), **only** a `default` `LocalQueue` in the target namespace, and (if no user `PriorityClass` exists) five `PriorityClass`es (`medium` as `globalDefault: true`). Ask first:
   - Prefer blueprint install via `cluster-blueprint-assistant`; if approving auto-install, list all resources above in **Blast Radius** and pass `--queue default` or omit `--queue` (other names fail).
   - Dynamic TPU Slicing (`PROVISION_ONLY` or `addonsConfig.sliceControllerConfig.enabled`) blocks auto-Kueue install/reinstall **cluster-wide** (install manually).
   - Opt out via `GCLUSTER_DISABLE_KUEUE=1` (bypasses quota unless `LocalQueueDefaulting` routes to `default`) or `GCLUSTER_DISABLE_JOBSET=1` (Indexed `Job` rejects `--pathways`, `--num-slices > 1`).
4. **Kueue or JobSet missing (non-interactive `k8s` e.g. `</dev/null`, or `GCLUSTER_AIR_GAPPED=true`):** Skips add-on installs automatically (`=false` behaves like unset; interactive TTY connected `k8s` still prompts `[1/2/3]` and can install JobSet/Kueue without default queues). Without Kueue, `--queue` is dropped. In `k8s` with Kueue installed, explicit missing `--queue` fails; omitting `--queue` **auto-discovers** an existing `LocalQueue` in the namespace (erroring on multiple non-standard queues) and submits unqueued **only** when zero `LocalQueue`s exist (set `GCLUSTER_DISABLE_KUEUE=1` to force unqueued, subject to `LocalQueueDefaulting`).
5. **Outdated Kueue (`< v0.15.2`) or missing `LocalQueue` (connected GKE):** Stop and ask. Without a TTY on both stdin and stdout: outdated Kueue re-install always fails fast without reading stdin (upgrade Kueue manually or set `GCLUSTER_DISABLE_KUEUE=1`); missing `LocalQueue` fails fast if an explicit `--queue` is missing, admin-managed (non-`default`) `ClusterQueue`s exist, a Dynamic-Slicing cluster has zero `ClusterQueue`s, or `ClusterQueue` listing is forbidden, and auto-creates default `ResourceFlavor`s + `default` `ClusterQueue` (only if absent) + `default` `LocalQueue` when `--queue` is omitted and zero `ClusterQueue`s or only `default` exist. Interactively, outdated reinstall prompts `[y/N]` (Enter declines) and confirming **deletes all Kueue CRDs, every Kueue CR across all namespaces** (queues, flavors, cohorts, active/queued Workloads), and the controller Deployment. Never feed stdin.
6. **Additional Blast Radius items:**
   - Every live submit (not `--dry-run-out`) writes `~/.gcluster/generated/<name>.yaml` (`0600`).
   - Non-dynamic-slicing multi-host TPU `7x` and NAP `A4X` (`--gke-nap-provisioning`) without `--placement-policy` may create a regional/project-level GCE `HIGH_THROUGHPUT` workload policy unprompted.
   - `--priority` on GKE creates the same five `PriorityClass`es if none exist.
   - Empty `ClusterQueue` or `--pathways` GKE submits may update `ResourceFlavor`/`ClusterQueue` unprompted.
   - `--dry-run-out <dir>/file.yaml` prompts `[Y/n]` if `<dir>` is missing (`mkdir -p <dir>` first), overwrites (`0600`), and writes `kueue.x-k8s.io/queue-name` even when missing—verify before `kubectl apply`.
   - `--gke-nap-provisioning`/`--gke-nap-reservation` fail **late** without NAP; check `gcluster cluster describe` first.
   - `gcluster job cancel` sweeps unused toolkit-managed gateway PVCs/PVs (2m grace; bucket/share data intact), not extra objects (`ComputeDomain`, `Secret`).

## 3. Packaging, ARM64 & Weight Exclusion

- **External build (`--image`):** Required for `Dockerfile`, `requirements.txt`, `pyproject.toml`, `uv.lock`, or C++/CUDA (never mix `--image` + `--build-context`). Move inline `pip install` into a `Dockerfile` with a pinned base tag (never `:latest`), build and push via gated `gcloud builds submit` (x86/TPU) or the ARM64 build below, and pass the pre-built `--image`.
- **Crane (`--base-image` + `--build-context`):** Pure-Python overlays only (copies into `WORKDIR`; ignores `Dockerfile`/`pip`; base image must include `/bin/bash`). Check `--help` for an image-repo flag; else `export GCLUSTER_IMAGE_REPO=<repo>` (GAR needs `USER`/`USERNAME`; Docker Hub rejected).
- **ARM64 (`a4x`, `a4x-max-bm`, `a5x-bm`, and ARM64 CPU pools `c4a`/`n4a`/`t2a`):**
  - Check `--help` for `--platform` auto-detection or ARM64 support.
  - Otherwise, `--platform` (default `linux/amd64`) applies **only to Crane** and is **ignored with `--image`**; pass `--platform linux/arm64` for Crane.
  - For `--image`, `gcloud builds submit --tag` builds `linux/amd64` on x86_64 workers (`exec format error` on ARM64). Use a `cloudbuild.yaml` with `docker buildx build --platform linux/arm64 --push` ([`skills/cluster-job-submit/references/starter-recipes.md`](references/starter-recipes.md)) or a native ARM64 host (`c4a` / Apple Silicon).
  - **ARM64 toleration:** Always call out adding `kubernetes.io/arch=arm64:NoSchedule` for tainted ARM64 pools (`a4x*`, `a5x-bm`, `c4a`/`n4a`/`t2a`) (unless live `gcluster job submit --help` shows native support; never run `--dry-run-out` or `gke-template-extract` yourself to check), via gated `gcluster job gke-template-extract` + `--gke-custom-templates-path` (required for Crane since `--dry-run-out` skips pushes) or gated `--dry-run-out` + patch + `kubectl apply` for `--image`.
- **Exclude weights & secrets:** Put `**/`-prefixed patterns in `.dockerignore` at the **root of `--build-context`** (Crane ignores parent `.dockerignore`), mirrored in `.gcloudignore`/`.gitignore` for Cloud Build. Crane ignores `pkg` by default; if your repo has a top-level `pkg/` Python package, put `!pkg` / `!pkg/**` **before** exclusions (last-match-wins).
- **Require `/bin/bash`:** `gcluster` wraps `--command` in `/bin/bash -c`, so every base or custom container image must include `/bin/bash` (minimal images like `alpine:*` lack `/bin/bash` by default and fail as-is unless bash is installed or a bash-equipped base image is used).

## 4. Secrets & Writable Storage

- **Never put secrets in `--env`:** Leaks plain text to pod spec, `~/.gcluster/generated/<name>.yaml` (`0600`), `--dry-run-out` (`0600`), and `kubectl describe pods`.
- **Kubernetes Secrets:** Reuse blueprint Secrets (e.g. `hf-secret`) or create (gated) via `--from-env-file` from a `0600` temp file outside build context read interactively (`stty -echo`) and deleted on exit—**never `--from-literal`** and **never hardcode placeholder tokens in `printf`**. Rotate existing Secrets with `kubectl replace -f -`, never `kubectl apply -f -` (which leaks values into `last-applied-configuration`); always include the gated `--from-env-file` `kubectl create secret` (or `kubectl replace -f -`) snippet inside `[PROPOSED REMEDIATION PLAN]` (never outside the plan, and even in headless mode so the user can review/run it). Use any native secret flag in `--help`; otherwise always show `valueFrom.secretKeyRef` via custom templates or patched `--dry-run-out` ([`skills/cluster-job-submit/references/starter-recipes.md`](references/starter-recipes.md)).
- **Quote `--mount "..."`:** Defaults to `ro`. Mount weights `;ro` and checkpoints `;rw` (e.g. `--mount "gs://<bucket>/ckpts;/mnt/ckpts;rw;profile=checkpointing"`). Add `options=implicit-dirs` on flat GCS buckets.
- **Stage weights once:** Use `gcloud storage cp` or a gated CPU staging job with `--service-account <ksa>` (GPU keeps `hostNetwork: true`, bypassing Workload Identity; TPU/Pathways disables `hostNetwork` with a DCN warning).

## 5. RDMA, TPU Recipes & GKE Serving

- **Multi-node GPU RDMA (`gIB`/`TCPX`/`TCPXO`):** Unless live `gcluster job submit --help` shows native RDMA/`ComputeDomain` flags (never run `--dry-run-out` or `gke-template-extract` yourself to check), default templates omit RDMA `hostPath` volumes, DRANET `rdma` `resourceClaims`, and `ComputeDomain`. Start from matching `examples/gke-<family>/nccl-*.yaml` (cite the exact matching path) or patch custom templates/`--dry-run-out`: `a3-highgpu`/`a3-megagpu` (`TCPX`/`TCPXO`), `a3-ultragpu`/`a4` (DRANET `rdma` `default-rdma`), `a4x`/`a4x-max-bm`/`a5x-bm` (`resource.nvidia.com/v1beta1` `ComputeDomain` + `compute-domain-channel` DRA `resourceClaims` + `kubernetes.io/arch=arm64:NoSchedule`; `a4x` uses `nvidia-gb200` + DRANET `default-rdma` + `gib` `hostPath`, `a4x-max-bm` uses `nvidia-gb300` + DRANET `default-rdma` and omits `gib` `hostPath`, `a5x-bm` defaults `enable_dranet: true` with RDMA claim `all-mrdma`, see `examples/gke-a5x-bm/nccl-jobset-rdma-example.yaml`), and `gke-g4` (TCP/IP only, `examples/gke-g4/nccl-test.yaml`). Always remind the user to preserve `gcluster.google.com/workload` (and `workload-container` prefix) when patching templates or manifests.
- **GKE Serving:** Always include both the read-only GIQ commands (`gcloud container ai profiles list --model=...` and `gcloud container ai profiles benchmarks list --model=... --model-server=...`, auto-approved to run live or show) or a local `gke-inference` skill **and** cite `community/examples/gke-inference-benchmarks/g4-diffusiongemma-26b-a4b/` (`README.md`, `manifests/vllm-serve.yaml.tftpl` pinned to `vllm/vllm-openai:v0.30.0`, `manifests/stage-weights.yaml.tftpl`) as the repository's sole bundled vLLM + `hf-secret` + weight-staging reference template (adapt its manifests to any GPU family such as A3 Ultra or A4, and use as offline fallback; do not search `examples/` for arbitrary vLLM manifests). Always pin serving image tags (never `:latest`).
- **Deploy serving via manifests, not `gcluster job submit`:** `gcluster job submit` creates a `JobSet`/`Job` with no `Service`. Deploy serving via gated `kubectl apply` of Kubernetes manifests (`Deployment`, `Service`, or `LeaderWorkerSet`), grouping `kubectl apply` and any Secret creation/rotation (`kubectl replace -f -`) inside `[PROPOSED REMEDIATION PLAN]` (never print ungated Secret rotation or `kubectl apply` commands outside the plan). For gated models (e.g., `hf-secret`), inject tokens via `valueFrom.secretKeyRef` (never dump Secret values); after deployment, verify pod `Ready` status plus `/health`, `/v1/models`, and `/v1/chat/completions`.
- **Starter recipes:** Read [`skills/cluster-job-submit/references/starter-recipes.md`](references/starter-recipes.md) before drafting GPU, standalone TPU (no XPK required), ARM64 `cloudbuild.yaml`, `.dockerignore`, Secret, RDMA, serving, or `k8s` commands.

## 6. Observe Startup & Hand Off

Check `kubectl config get-contexts -o name` for `gke_<project>_<location>_<cluster>` before GKE `gcluster job list|logs` (gate `get-credentials` if missing/unreachable, §1 step 3). Always gate `gcluster job inspect` (takes no positional args; `--name <job-name>` is optional for cluster-wide health and required for a specific job or `--filter=pathways-sps`; writes/truncates `--output` and runs `kubectl exec` on SPS worker sidecars):

```bash
# Read-only once context exists (omit --project/--location in k8s mode):
gcluster job list --project <project> --cluster <cluster> --location <location> --gke-namespace <ns>
gcluster job logs <job-name> --main-only --project <project> --cluster <cluster> --location <location> --gke-namespace <ns>
kubectl --context <ctx> get pods -l gcluster.google.com/workload=<job-name> -n <ns>
kubectl --context <ctx> get events -n <ns> --sort-by=.metadata.creationTimestamp | tail -n 25

# Gated (--name is optional for cluster-wide health; cleans up temp --output file on exit):
(umask 077 && out="$(mktemp "${TMPDIR:-/tmp}/gcluster-inspect-XXXXXX")" && trap 'rm -f "$out"' EXIT && gcluster job inspect [--name <job-name>] --show --output "$out" --project <project> --cluster <cluster> --location <location> --gke-namespace <ns>)
```

- `Suspended` -> hand off to the `gke-kueue-debugging` skill (`skills/gke-kueue-debugging/SKILL.md`).
- `Running` with `Pending` or `ImagePullBackOff` pods -> stay in this skill (do not hand off to `gke-kueue-debugging`); always include the pinned read-only `kubectl --context <ctx> get pods -l gcluster.google.com/workload=<job-name>` and `get events` commands above and check `roles/artifactregistry.reader` on the node pool SA.
