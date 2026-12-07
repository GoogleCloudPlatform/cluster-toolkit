<!--
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
-->

# Canonical Starter Recipes (`cluster-job-submit`)

On-demand reference indexing existing repository recipes first, followed by concise starter patterns that live under `docs/` (absent from standalone installs) or fill gaps across GPU, serving, Secret, and `k8s`-mode workflows. Always inspect `gcluster job submit --help` live and obtain explicit user confirmation (`[PROPOSED REMEDIATION PLAN]`) before executing any state-changing command.

---

## 1. Existing Repository Recipes (Reuse First)

Do not duplicate these files—point users to them directly (outside a source checkout, `examples/` and `community/examples/` live under `<prefix>/share/cluster-toolkit/`, shown by `gcluster explain` as `Blueprints from:`):

| Workload | Repository Path |
| :--- | :--- |
| MaxText SFT/LoRA (McJAX & Pathways, TPU `v5p`), elastic Pathways, MTC (TPU `v6e`), RL/GRPO (TPU `7x`), multi-slice TPU `v6e`, NVIDIA H100 (`A3 Mega`), Managed Lustre PVC (§7) | [`skills/xpk-to-clustertoolkit/references/examples.md`](../../xpk-to-clustertoolkit/references/examples.md) |
| GPU `gcluster job submit` (`--dry-run-out`, `rtx-6000-1`, `nvcr.io/nvidia/pytorch:24.01-py3`) & multi-slice GCS/Lustre with `workload-identity-k8s-sa` | `examples/gke-g4-confidential/README.md`, `examples/gke-large-scale/README.md` |
| GPU NCCL test manifests (mixed kinds: `JobSet`, `ComputeDomain`+`JobSet` on `a4x*`/`a5x-bm`, `Service`+`Pod` on `a3-highgpu/nccl-test.yaml` & `a3-megagpu/nccl-test-latest.yaml`, `ConfigMap` on `a3-highgpu/nccl-config.yaml`, TCP/IP `batch/v1` `Job` on `g4` — **not** RDMA/gIB) | `examples/gke-a3-highgpu/nccl-*.yaml`, `examples/gke-a3-megagpu/nccl-*.yaml`, `examples/gke-a3-ultragpu/nccl-*.yaml`, `examples/gke-a4/nccl-*.yaml`, `examples/gke-a4x/nccl-jobset-example.yaml`, `examples/gke-a4x-max-bm/nccl-jobset-example.yaml`, `examples/gke-a5x-bm/nccl-*.yaml`, `examples/gke-consumption-options/dws-flex-start*/nccl-jobset-example.yaml`, `examples/gke-g4/nccl-test.yaml` |
| TPU sample job manifests | `examples/gke-tpu-v4/tpu-kueue-jax-sample.yaml`, `examples/gke-tpu-v5e/tpu-kueue-jax-sample.yaml`, `examples/gke-tpu-v5p/tpu-kueue-jax-sample.yaml`, `examples/gke-tpu-v6e/kueue-job-sample.yaml`, `examples/gke-tpu-v6e/tpu-multislice.yaml`, `examples/gke-tpu-7x/gke-tpu-7x-job.yaml`, `examples/gke-tpu-7x/kueue-job-sample.yaml` |
| GKE serving benchmark (pinned `vllm/vllm-openai:v0.30.0`, `stage-weights.yaml.tftpl`, `hf-secret` / `secretKeyRef`, Run:ai Model Streamer) | `community/examples/gke-inference-benchmarks/g4-diffusiongemma-26b-a4b/README.md` |
| GKE Inference Gateway cluster blueprint (cluster + proxy subnet + CRDs only; no vLLM manifests — see `examples/README.md` for guide link) | `examples/gke-a3-highgpu-inference-gateway.yaml` |

For TPU training submissions (standard McJAX, multi-slice, and Pathways), link directly to [`skills/xpk-to-clustertoolkit/references/examples.md`](../../xpk-to-clustertoolkit/references/examples.md) §1–§5—remember to pass explicit `;rw` on GCS checkpoint mounts, and note that `--pathways` and `--num-slices > 1` require JobSet (incompatible with `GCLUSTER_DISABLE_JOBSET=1`).

---

## 2. Modernize Inline `pip install` to `Dockerfile` + Cloud Build

Adapted from `docs/gcluster_job_guide.md` (source checkout). When replacing legacy inline `pip install` commands (e.g., `examples/gke-tpu-{v4,v5e,v5p}/README.md`), pin the base image tag rather than `:latest`:

```dockerfile
# Pin the base image tag matching your accelerator/framework (example from docs/gcluster_job_guide.md):
FROM us-docker.pkg.dev/cloud-tpu-images/jax-ai-image/tpu:jax0.8.2-rev1
WORKDIR /app
COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt
COPY . .
```

Create the Artifact Registry repository if needed, then build (both gated):

```bash
# Optional (only if the repository does not already exist):
gcloud artifacts repositories create "${IMAGE_REPO}" \
  --repository-format=docker \
  --location="${REGION}" \
  --project="${PROJECT_ID}"

# Build and push (uses .gcloudignore—or .gitignore if absent—for upload; remote Docker build honors
# .dockerignore; pass --quiet or </dev/null non-interactively so disabled APIs fail instead of prompting):
gcloud builds submit \
  --quiet \
  --project="${PROJECT_ID}" \
  --tag="${REGION}-docker.pkg.dev/${PROJECT_ID}/${IMAGE_REPO}/train:v1" \
  .
```

For ARM64 GPU clusters (`a4x`, `a4x-max-bm`, `a5x-bm`), target `linux/arm64` in your container build (not `amd64`-only); this repository does not include a pre-built ARM64 `cloudbuild.yaml` template.

---

## 3. Illustrative `.dockerignore` & `.gcloudignore` (Exclude Model Weights & Local Secrets)

Because Crane gzips the full `--build-context` (filtered by `.dockerignore`) and `gcloud builds submit` uploads the full source directory to GCS (filtered by `.gcloudignore`, falling back to `.gitignore` if `.gcloudignore` is absent—**not** `.dockerignore`), exclude local weights, datasets, and secrets before running `--build-context` or `gcloud builds submit`. Docker/Crane `.dockerignore` patterns are **root-anchored**, so prefix them with `**/` so nested files (e.g., `models/llama-70b/model.safetensors`, `secrets/prod.env`) are matched too (illustrative—adapt to your project):

```text
**/*.safetensors
**/*.pt
**/*.pth
**/*.bin
**/*.ckpt
**/*.gguf
**/checkpoints/
**/weights/
**/datasets/
**/.env
**/.env.*
**/*.env
**/*.pem
**/*.key
```

Mirror these exclusions in `.gcloudignore` (or `.gitignore`) before running `gcloud builds submit` so local weights and secrets are never uploaded to Cloud Build's GCS staging bucket.

> [!NOTE]
> Crane prepends 12 default VCS/build ignore patterns before `.dockerignore` (listed in [`skills/cluster-job-submit/references/preflight-and-flags.md`](preflight-and-flags.md) §5), including `pkg`. If your repository has a top-level Python directory named `pkg/`, add `!pkg` and `!pkg/**` to `.dockerignore` so it is not skipped.

---

## 4. GPU LoRA Fine-Tuning With Pre-Built Image & `;rw` Checkpoints

Use when dependencies were built into `--image` via `Dockerfile` + Cloud Build. Uses shorthand `h200-141gb-8` (resolves to `a3-ultragpu-8g` on both static and NAP clusters; note 1 node fits 70B **LoRA** fine-tuning, while 70B full fine-tuning is tight on 1 node and typically needs `--num-nodes=2+`):

```bash
gcluster job submit \
  --project="${PROJECT_ID}" \
  --location="${CLUSTER_LOCATION}" \
  --cluster="${CLUSTER_NAME}" \
  --gke-namespace="${NAMESPACE:-default}" \
  --name="llama-70b-lora" \
  --queue="${LOCAL_QUEUE}" \
  --compute-type="h200-141gb-8" \
  --num-nodes=1 \
  --image="${REGION}-docker.pkg.dev/${PROJECT_ID}/${IMAGE_REPO}/train:v1" \
  --mount="gs://${BUCKET}/weights/llama-70b;/mnt/weights;ro;profile=training" \
  --mount="gs://${BUCKET}/checkpoints/llama-70b;/mnt/checkpoints;rw;profile=checkpointing" \
  --command="torchrun --nproc_per_node=8 train.py --model /mnt/weights --output-dir /mnt/checkpoints" \
  </dev/null
```

*(Non-Pathways jobs automatically inject `WORKERS_0_HOSTNAME` and `MASTER_ADDR`.)*

---

## 5. Pure-Python Crane Overlay on ARM64 GPUs (`a4x`)

Use Crane (`--base-image` + `--build-context`) **only** when all dependencies are already in the base image. Shorthand `gb200-4` maps to `a4x-highgpu-4g` (for `a4x-max-bm` / `a5x-bm`, check node pool machine types with `gcluster cluster info` rather than using `gb200-4`). Always pass `--platform="linux/arm64"` and ensure `USER` (or `USERNAME`) is set for Artifact Registry pushes:

```bash
export GCLUSTER_IMAGE_REPO="${IMAGE_REPO}"

# On mixed-arch ARM64 pools with a kubernetes.io/arch=arm64:NoSchedule taint, extract templates once
# via `gcluster job gke-template-extract --output-dir "${CUSTOM_TEMPLATES_DIR}"` (gated), add the
# toleration from `examples/gke-a4x/nccl-jobset-example.yaml`, and pass `--gke-custom-templates-path`:
gcluster job submit \
  --project="${PROJECT_ID}" \
  --location="${CLUSTER_LOCATION}" \
  --cluster="${CLUSTER_NAME}" \
  --gke-namespace="${NAMESPACE:-default}" \
  --name="a4x-eval-run" \
  --queue="${LOCAL_QUEUE}" \
  --compute-type="gb200-4" \
  --num-nodes=1 \
  --base-image="${ARM64_BASE_IMAGE}" \
  --build-context="./scripts" \
  --platform="linux/arm64" \
  --gke-custom-templates-path="${CUSTOM_TEMPLATES_DIR}" \
  --mount="gs://${BUCKET}/checkpoints;/mnt/checkpoints;rw;profile=checkpointing" \
  --command="python3 eval.py --checkpoint-dir /mnt/checkpoints" \
  </dev/null
```

> [!IMPORTANT]
> `gcluster` does not emit a `kubernetes.io/arch=arm64:NoSchedule` toleration on GPU jobs, while the repository's `a4x`, `a4x-max-bm`, and `a5x-bm` blueprints use mixed-architecture pools (x86 system pool + tainted ARM64 GPU pool). Because `--dry-run-out` skips Crane builds/pushes and writes a synthetic unpushed image URI, use `--gke-custom-templates-path` for Crane overlays on tainted ARM64 pools; reserve `--dry-run-out` + patch + `kubectl apply` for pre-built `--image` submissions.

---

## 6. Injecting a Kubernetes `Secret` (`secretKeyRef`)

If your cluster blueprint already provisions a Secret via `modules/security/kubernetes-secret`, populate it post-deploy with `kubectl patch secret hf-secret` (keeping secrets out of `terraform.tfvars`/state—see `community/examples/gke-inference-benchmarks/g4-diffusiongemma-26b-a4b/README.md`).

Otherwise, create the Secret (gated) and render a manifest with `--dry-run-out` (pre-create `./out` first; `--compute-type` is required on GKE):

```bash
# 1. Read the token without echo into a private 0600 temp file outside the build context
#    and always delete it on exit (works in bash and zsh; avoids shell history, /tmp exposure, or leaks on error).
#    To rotate an existing Secret without storing it in kubectl's last-applied-configuration annotation,
#    append: --dry-run=client -o yaml | kubectl replace -f -
(
  umask 077
  HF_ENV_FILE="$(mktemp "${TMPDIR:-/tmp}/hf-secret-XXXXXX")"
  trap '[ -t 0 ] && stty echo 2>/dev/null || true; rm -f "${HF_ENV_FILE}"' EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  printf 'Hugging Face token: ' >&2
  [ -t 0 ] && stty -echo
  IFS= read -r token
  printf '\n' >&2
  printf 'hf_api_token=%s\n' "${token}" > "${HF_ENV_FILE}"
  unset token
  kubectl create secret generic hf-secret \
    -n "${NAMESPACE:-default}" \
    --from-env-file="${HF_ENV_FILE}"
)

# 2. Generate the manifest locally without submitting to the cluster:
mkdir -p ./out
gcluster job submit \
  --project="${PROJECT_ID}" \
  --location="${CLUSTER_LOCATION}" \
  --cluster="${CLUSTER_NAME}" \
  --gke-namespace="${NAMESPACE:-default}" \
  --queue="${LOCAL_QUEUE}" \
  --name="llama-finetune" \
  --compute-type="${COMPUTE_TYPE}" \
  --image="${IMAGE_URI}" \
  --command="python3 train.py" \
  --dry-run-out="./out/job.yaml" \
  </dev/null
```

Add `valueFrom.secretKeyRef` under the workload container's `env:` block in `./out/job.yaml` (matching `g4-diffusiongemma-26b-a4b/manifests/vllm-serve.yaml.tftpl`; rename `HUGGING_FACE_HUB_TOKEN` to `HF_TOKEN` if your script reads `HF_TOKEN`), preserve `gcluster.google.com/workload: llama-finetune`, and apply after confirmation:

```yaml
env:
  - name: HUGGING_FACE_HUB_TOKEN
    valueFrom:
      secretKeyRef:
        name: hf-secret
        key: hf_api_token
```

For repeated submissions, extract default templates once with `gcluster job gke-template-extract` (gated; only overridden files/blocks are required—omitted files fall back to embedded defaults), preserve the `workload-container` container-name prefix if using `--restart-on-exit-codes`, pass `--gke-custom-templates-path <dir>`, and re-extract after `gcluster` upgrades.

---

## 7. Multi-Node GPU RDMA/gIB & `ComputeDomain` Patching

The default `gcluster job` templates do not inject GPUDirect RDMA/gIB `hostPath` volumes or NVIDIA DRA `ComputeDomain` resources:

- **`a3-highgpu` / `a3-megagpu`:** Start from the matching `examples/gke-<family>/nccl-*.yaml` manifest, or render with `--dry-run-out ./out/job.yaml` and merge the RDMA annotations, env vars, and `hostPath` volumes.
- **`a3-ultragpu` / `a4`:** Both default to `enable_dranet: true` and require the DRANET `rdma` DRA `resourceClaims` (`default-rdma`) from `examples/gke-<family>/nccl-jobset-example.yaml` in addition to RDMA annotations, env vars, and `hostPath` volumes.
- **`a4x` / `a4x-max-bm` / `a5x-bm`:** Copy from the **matching** `examples/gke-<family>/nccl-jobset-example.yaml` (not always `gke-a4x`): each includes a `resource.nvidia.com/v1beta1` `ComputeDomain` object, `compute-domain-channel` DRA `resourceClaims`, and the `kubernetes.io/arch=arm64:NoSchedule` toleration, while accelerator/hostPath specs differ (`a4x`: `nvidia-gb200` + `gib` `hostPath`; `a4x-max-bm`: `nvidia-gb300` without `gib` `hostPath`; `a5x-bm`: `nvidia-vr200` + `kubernetes.io/arch: arm64` in `nodeSelector`). Include the DRANET `rdma` `resourceClaim` when `enable_dranet: true` (`a4x` and `a4x-max-bm` default `true`; `a5x-bm` defaults `false`).
- **`gke-g4`:** Uses standard TCP/IP networking (`examples/gke-g4/nccl-test.yaml` is a `batch/v1` `Job`), not RDMA/gIB.
- Always **preserve `gcluster.google.com/workload: <job-name>`** on both the JobSet/Job and pod template metadata so `list`/`inspect`/`logs`/`cancel` continue to match the workload.

---

## 8. GKE Serving Discovery & Verification

1. On GKE, check read-only GKE Inference Quickstart (GIQ) commands first (or an optional locally installed `gke-inference` skill); if unavailable/offline, fall back immediately to `community/examples/gke-inference-benchmarks/g4-diffusiongemma-26b-a4b/README.md`:

```bash
gcloud container ai profiles list --model="<model-id>"
gcloud container ai profiles benchmarks list --model="<model-id>" --model-server="vllm"
```

2. For multi-node serving (models exceeding a single node's GPU memory), `LeaderWorkerSet` can be used once its CRD is installed (`kubectl get crd leaderworkersets.leaderworkerset.x-k8s.io`).
3. After user-confirmed deployment (adapted from `g4-diffusiongemma-26b-a4b/README.md`), verify pod readiness, `/health`, `/v1/models`, and `/v1/chat/completions`:

```bash
# Terminal 1 (keep open while verifying; Ctrl-C when done):
kubectl get pods -n "${NAMESPACE:-default}"
kubectl port-forward -n "${NAMESPACE:-default}" "svc/${SERVICE_NAME}" 8000:8000
```

```bash
# Terminal 2:
curl -fsS --max-time 10 http://localhost:8000/health
curl -fsS --max-time 10 http://localhost:8000/v1/models
curl -fsS --max-time 60 http://localhost:8000/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"<model-id>","messages":[{"role":"user","content":"Hello"}],"max_tokens":32}'
```

---

## 9. Generic Kubernetes (`k8s` Mode) Starter

On non-GKE Kubernetes clusters, omit `--project`, `--location`, `gs://`, `filestore://`, and all GKE-only flags. Use `nfs://`, an existing PVC (`<pvc-name>[/<sub-path>]`), or `/host/path` (`--compute-type` is optional in `k8s` mode when cluster inventory resolves unambiguously):

```bash
gcluster job submit \
  --cluster="${KUBE_CONTEXT}" \
  --gke-namespace="${NAMESPACE:-default}" \
  --name="k8s-gpu-train" \
  --compute-type="nvidia-l4" \
  --num-nodes=1 \
  --image="harbor.example.com/ml-team/train:v1" \
  --mount="nfs://10.0.0.10/exports/datasets;/mnt/data;ro" \
  --mount="shared-checkpoints-pvc/run-1;/mnt/checkpoints;rw" \
  --command="python3 train.py --data /mnt/data --out /mnt/checkpoints" \
  </dev/null
```
