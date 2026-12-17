<!--
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
-->

# Canonical Starter Recipes (`cluster-job-submit`)

On-demand index of repository recipes plus starter patterns for builds, TPU/GPU training, Crane, Secrets, RDMA, serving, and `k8s` mode. Inspect `gcluster job submit --help` live (follow the CLI if it disagrees) and gate state-changing commands inside `[PROPOSED REMEDIATION PLAN]`.

---

## 1. Existing Repository Recipes (Reuse First)

Point users to these files first. Release bundles keep `examples/` and `community/examples/` at the bundle root; pip/uv/pipx installs place them under `<prefix>/share/cluster-toolkit/` (shown by `gcluster explain` as `Blueprints from:`):

| Workload | Repository Path |
| :--- | :--- |
| GPU `gcluster job submit` (`--dry-run-out`, `rtx-6000-1`, `nvcr.io/nvidia/pytorch:24.01-py3`) & multi-slice GCS/Lustre | `examples/gke-g4-confidential/README.md`, `examples/gke-large-scale/README.md` |
| GPU NCCL manifests (`JobSet`, `ComputeDomain`+`JobSet` on `a4x*`/`a5x-bm`, `Service`+`Pod` on `a3-highgpu`/`a3-megagpu`, `ConfigMap` on `a3-highgpu`, TCP/IP `Job` on `g4` — not RDMA/gIB) | `examples/gke-a3-highgpu/nccl-*.yaml`, `examples/gke-a3-megagpu/nccl-*.yaml`, `examples/gke-a3-ultragpu/nccl-*.yaml`, `examples/gke-a4/nccl-*.yaml`, `examples/gke-a4x/nccl-jobset-example.yaml`, `examples/gke-a4x-max-bm/nccl-jobset-example.yaml`, `examples/gke-a5x-bm/nccl-*.yaml`, `examples/gke-consumption-options/dws-flex-start*/nccl-jobset-example.yaml`, `examples/gke-g4/nccl-test.yaml` |
| TPU sample manifests | `examples/gke-tpu-v4/tpu-kueue-jax-sample.yaml`, `examples/gke-tpu-v5e/tpu-kueue-jax-sample.yaml`, `examples/gke-tpu-v5p/tpu-kueue-jax-sample.yaml`, `examples/gke-tpu-v6e/kueue-job-sample.yaml`, `examples/gke-tpu-v6e/tpu-multislice.yaml`, `examples/gke-tpu-7x/gke-tpu-7x-job.yaml`, `examples/gke-tpu-7x/kueue-job-sample.yaml` |
| GKE serving benchmark (pinned `vllm/vllm-openai:v0.30.0`, `stage-weights.yaml.tftpl`, `hf-secret`, Run:ai Model Streamer) | `community/examples/gke-inference-benchmarks/g4-diffusiongemma-26b-a4b/README.md` |
| GKE Inference Gateway blueprint (cluster + CRDs only; no vLLM manifests) | `examples/gke-a3-highgpu-inference-gateway.yaml` |

---

## 2. Modernize Inline `pip install` to `Dockerfile` + Cloud Build (x86_64 & ARM64)

Replace inline `pip install` with a pinned base image tag (never `:latest`):

```dockerfile
# Pin a tag for your accelerator (e.g., jax0.6.1-rev1 for TPU v6e, jax0.8.2-rev1 for TPU 7x):
FROM us-docker.pkg.dev/cloud-tpu-images/jax-ai-image/tpu:jax0.6.1-rev1
WORKDIR /app
COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt
COPY . .
```

Create the Artifact Registry repo if missing, then build `linux/amd64` (gated):

```bash
# Optional (only if the repository does not exist):
gcloud artifacts repositories create "${IMAGE_REPO}" \
  --repository-format=docker --location="${REGION}" --project="${PROJECT_ID}"

# Standard x86_64 build (--quiet avoids API-enablement prompts):
gcloud builds submit --quiet --project="${PROJECT_ID}" \
  --tag="${REGION}-docker.pkg.dev/${PROJECT_ID}/${IMAGE_REPO}/train:v1" .
```

### ARM64 `--image` Builds (`a4x`, `a4x-max-bm`, `a5x-bm`, `c4a`, `n4a`, `t2a`)

`gcloud builds submit --tag` runs on Cloud Build's default x86_64 workers and outputs `linux/amd64`. For `linux/arm64` `--image` builds, use `cloudbuild.yaml` with `docker buildx` (omit `images:` because `buildx --push` does not load into the local Docker daemon):

```yaml
steps:
  - name: gcr.io/cloud-builders/docker
    args: ["run", "--privileged", "--rm", "tonistiigi/binfmt:qemu-v10.2.3@sha256:400a4873b838d1b89194d982c45e5fb3cda4593fbfd7e08a02e76b03b21166f0", "--install", "arm64"]
  - name: gcr.io/cloud-builders/docker
    args: ["buildx", "create", "--name", "arm-builder", "--driver", "docker-container", "--use"]
  - name: gcr.io/cloud-builders/docker
    args: ["buildx", "inspect", "--bootstrap"]
  - name: gcr.io/cloud-builders/docker
    args: ["buildx", "build", "--platform", "linux/arm64", "-t", "${_IMAGE}", "--push", "."]
options:
  machineType: E2_HIGHCPU_8
```

```bash
gcloud builds submit --quiet --project="${PROJECT_ID}" --config=cloudbuild.yaml \
  --substitutions=_IMAGE="${REGION}-docker.pkg.dev/${PROJECT_ID}/${IMAGE_REPO}/train-arm64:v1" .
```

QEMU emulation is slower; in restricted environments, mirror the pinned `tonistiigi/binfmt` image to Artifact Registry, or build natively on an ARM64 VM (`c4a`) or Apple Silicon via `docker buildx build --platform linux/arm64 --push` (faster).

---

## 3. Illustrative `.dockerignore` & `.gcloudignore` (Exclude Weights & Secrets)

Crane reads `.dockerignore` **only from the root of `--build-context`** (e.g., `./scripts/.dockerignore` for `--build-context="./scripts"`). Cloud Build's source upload uses `.gcloudignore` (or `.gitignore`, **not** `.dockerignore`); the docker/buildx build step inside Cloud Build still applies `.dockerignore` from the uploaded context, so keep both.

Patterns are root-anchored (prefix with `**/` to match subdirectories) and **last-match-wins**. Crane prepends 12 default ignores: `.git`, `.terraform`, `.ghpc`, `.ansible`, `vendor`, `bin`, `pkg`, `node_modules`, `*.log`, `tmp/`, `.DS_Store`, `__pycache__`.

> [!WARNING]
> Place re-includes (`!pkg`, `!pkg/**`) **before** exclusions—appending `!pkg/**` after `**/.env` or `**/*.safetensors` leaks secrets and weights under `pkg/`.

```text
# Optional: uncomment only for a top-level `pkg/` dir (keep BEFORE exclusions):
# !pkg
# !pkg/**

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

Mirror these exclusions in `.gcloudignore` (or `.gitignore`) at the Cloud Build source root so weights and secrets never upload to GCS staging.

---

## 4. Standalone Multi-Slice TPU Training (`v6e`, Pathways & `7x`)

Build dependencies into a pinned `--image` via §2 (no inline `pip install`). Multi-slice TPU `v6e` submission:

```bash
gcluster job submit \
  --project="${PROJECT_ID}" \
  --location="${CLUSTER_LOCATION}" \
  --cluster="${CLUSTER_NAME}" \
  --gke-namespace="${NAMESPACE:-default}" \
  --name="tpu-v6e-train" \
  --queue="${LOCAL_QUEUE}" \
  --compute-type="v6e-8" \
  --topology="2x4" \
  --num-slices=2 \
  --image="${REGION}-docker.pkg.dev/${PROJECT_ID}/${IMAGE_REPO}/tpu-train:v1" \
  --mount="gs://${BUCKET}/out;/mnt/out;rw;profile=checkpointing" \
  --command="python3 train.py --output-dir /mnt/out" \
  </dev/null
```

- **No `--num-nodes` on TPUs:** Size with `--compute-type`, `--topology`, and `--num-slices` (`v6e-8` maps to `ct6e-standard-8t`, or `ct6e-standard-4t` across 2 hosts on 4t-only pools; `--num-slices > 1` requires JobSet; `--name` <= 28 chars).
- **Checkpoints & GCSFuse CSI:** Standard `gke-tpu-{v6e,7x}.yaml` omit `enable_gcsfuse_csi: true` (`*-advanced.yaml` enable it); verify `gcsfuse.csi.storage.gke.io` and `gcsfusecsi-checkpointing` before mounting `gs://` with `;rw`. Passing `--service-account` disables `hostNetwork` on GKE TPU/Pathways (DCN warning).
- **Pathways:** Add `--pathways` and `--pathways-gcs-location="gs://${BUCKET}/pathways"` (requires JobSet; `--name` <= 22 chars; auto-detects `cpu-np`/`pathways-np` or `--pathways-head-np`; may update `ResourceFlavor`/`ClusterQueue` unprompted).
- **TPU `7x`:** Pass `--compute-type="tpu7x"` (or `"tpu7x-standard-4t"`—never `tpu7x-32`) + explicit 3D `--topology` (`2x2x1`, `2x4x4`, `4x4x4`) + `jax0.8.2-rev1`+. Without `--placement-policy`, non-dynamic-slicing multi-host TPU `7x` submits may create a regional/project-level GCE `HIGH_THROUGHPUT` workload policy.

---

## 5. GPU LoRA Fine-Tuning With Pre-Built Image & `;rw` Checkpoints

`h200-141gb-8` resolves to `a3-ultragpu-8g` on static and NAP clusters (1 node fits 70B **LoRA**; full 70B fine-tuning typically needs `--num-nodes=2+`):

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

*(Non-Pathways jobs inject `WORKERS_0_HOSTNAME` and `MASTER_ADDR` automatically.)*

---

## 6. Pure-Python Crane Overlay on ARM64 (`a4x` & ARM64 CPU Pools)

Use Crane (`--base-image` + `--build-context`) only when dependencies are in the base image (`gb200-4` = `a4x-highgpu-4g`; check `a4x-max-bm`/`a5x-bm` via `gcluster cluster info`) and place `.dockerignore` at `./scripts/.dockerignore` (§3). Set `export GCLUSTER_IMAGE_REPO` (unless live `--help` shows an image-repo flag). Current `gcluster job submit` automatically selects `linux/arm64` when `--platform` is omitted (failing fast if an explicit `--platform` conflicts) and emits the `kubernetes.io/arch=arm64:NoSchedule` toleration on ARM64 GPU/CPU pools (`a4x*`, `a5x-bm`, `c4a`/`n4a`/`t2a`, and ARM64 `k8s` pools); on older binaries, pass `--platform="linux/arm64"` and use gated `gcluster job gke-template-extract` + `--gke-custom-templates-path` if `--dry-run-out` omits the toleration.

```bash
export GCLUSTER_IMAGE_REPO="${IMAGE_REPO}"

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
  --mount="gs://${BUCKET}/checkpoints;/mnt/checkpoints;rw;profile=checkpointing" \
  --command="python3 eval.py --checkpoint-dir /mnt/checkpoints" \
  </dev/null
```

---

## 7. Injecting a Kubernetes `Secret` (`secretKeyRef`)

If your blueprint provisions a Secret via `modules/security/kubernetes-secret`, populate it post-deploy with gated `kubectl patch secret hf-secret --patch-file` from a `0600` temp file removed on exit (never inline `-p` token payloads, which leak to shell history and process arguments) or the `--from-env-file ... | kubectl replace -f -` flow below (keeping secrets out of Terraform state). Never print Secret values (`kubectl get secret -o yaml`/`-o jsonpath`).

Otherwise, create the Secret (gated) without echoing the token:

```bash
# Portable (bash/zsh/dash); reads token without echo into a 0600 temp file and deletes on exit.
# To rotate without last-applied-configuration, append:
#   --dry-run=client -o yaml | kubectl --context "${KUBE_CONTEXT}" replace -f -
(
  set -e
  umask 077
  HF_ENV_FILE="$(mktemp "${TMPDIR:-/tmp}/hf-secret-XXXXXX")"
  trap '[ -t 0 ] && stty echo 2>/dev/null || true; rm -f "${HF_ENV_FILE}"' EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  printf 'Hugging Face token: ' >&2
  if [ -t 0 ]; then stty -echo; fi
  IFS= read -r token || { printf '\nAborted: no token read\n' >&2; exit 1; }
  printf '\n' >&2
  [ -n "${token}" ] || { printf 'Aborted: empty token\n' >&2; exit 1; }
  printf 'hf_api_token=%s\n' "${token}" > "${HF_ENV_FILE}"
  unset token
  kubectl --context "${KUBE_CONTEXT}" create secret generic hf-secret \
    -n "${NAMESPACE:-default}" \
    --from-env-file="${HF_ENV_FILE}"
)
```

Prefer any native secret flag in live `gcluster job submit --help`. Otherwise, render with `--dry-run-out` (`mkdir -p ./out` avoids a prompt; mode `0644`, never embed raw tokens) and patch `valueFrom.secretKeyRef`:

```bash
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

Add `valueFrom.secretKeyRef` under the workload container's `env:` in `./out/job.yaml` (or `HF_TOKEN`), then run gated `kubectl --context "${KUBE_CONTEXT}" apply -f ./out/job.yaml`:

```yaml
env:
  - name: HUGGING_FACE_HUB_TOKEN
    valueFrom:
      secretKeyRef:
        name: hf-secret
        key: hf_api_token
```

Before `kubectl apply`, **preserve `gcluster.google.com/workload: llama-finetune`** and **verify or remove any `kueue.x-k8s.io/queue-name` label** (GKE `--dry-run-out` writes it even if that `LocalQueue` does not exist). `gcluster job cancel` does not delete extra objects like a `Secret`. For repeated runs, use gated `gcluster job gke-template-extract` + `--gke-custom-templates-path` (preserve `workload-container` prefix for `--restart-on-exit-codes`) and re-extract after upgrades.

---

## 8. Multi-Node GPU RDMA/gIB & `ComputeDomain` Patching

Unless live `gcluster job submit --help` (or a user-confirmed `--dry-run-out`) injects RDMA/`ComputeDomain` natively, default templates omit GPUDirect RDMA/gIB `hostPath` volumes, DRANET `rdma` claims, and NVIDIA DRA `ComputeDomain` objects:

- **`a3-highgpu` / `a3-megagpu`:** Start from `examples/gke-<family>/nccl-*.yaml`, or merge RDMA annotations, env vars, and `hostPath` volumes into `--dry-run-out` output.
- **`a3-ultragpu` / `a4`:** Default `enable_dranet: true`; add DRANET `rdma` DRA `resourceClaims` (`default-rdma`) from `examples/gke-<family>/nccl-jobset-example.yaml` plus RDMA annotations, env vars, and `hostPath` volumes.
- **`a4x` / `a4x-max-bm` / `a5x-bm`:** Copy from the **matching** `examples/gke-<family>/nccl-jobset-example.yaml` (`resource.nvidia.com/v1beta1` `ComputeDomain`, `compute-domain-channel` DRA `resourceClaims`, `kubernetes.io/arch=arm64:NoSchedule` toleration). Specs differ: `a4x` (`nvidia-gb200` + `gib` `hostPath`), `a4x-max-bm` (`nvidia-gb300`, no `gib` `hostPath`), `a5x-bm` (`nvidia-vr200` + `kubernetes.io/arch: arm64` `nodeSelector`). Add DRANET `rdma` `resourceClaim` when `enable_dranet: true` (default `true` on `a4x`, `a4x-max-bm` and `a5x-bm`; for `a5x-bm`, claim `all-mrdma` as in `examples/gke-a5x-bm/nccl-jobset-rdma-example.yaml`).
- **`gke-g4`:** TCP/IP (`examples/gke-g4/nccl-test.yaml`, `batch/v1` `Job`), not RDMA/gIB.
- **Apply & cleanup:** Preserve `gcluster.google.com/workload: <job-name>` on JobSet/Job and pod metadata, verify or remove any `kueue.x-k8s.io/queue-name` label from `--dry-run-out` if that `LocalQueue` does not exist, and delete extra objects (`ComputeDomain`, `Secret`) with gated `kubectl delete`—`gcluster job cancel` does not delete them.

---

## 9. GKE Serving Discovery, Manifests & Verification

1. Check read-only GKE Inference Quickstart (GIQ) profiles first (or a local `gke-inference` skill), and cite `community/examples/gke-inference-benchmarks/g4-diffusiongemma-26b-a4b/` (`README.md`, `manifests/vllm-serve.yaml.tftpl` with pinned `vllm/vllm-openai:v0.30.0`, and `manifests/stage-weights.yaml.tftpl`)—the repo's canonical vLLM + `hf-secret` + weight-staging template, adaptable to any GPU family (e.g., A3 Ultra/A4; always pin serving tags, never `:latest`):

```bash
gcloud container ai profiles list --model="<model-id>"
gcloud container ai profiles benchmarks list --model="<model-id>" --model-server="vllm"
```

2. **Deploy serving with manifests, not `gcluster job submit`:** `gcluster job submit` creates a `JobSet`/`Job` with no `Service` (and TTL cleanup via `--gke-ttl-after-finished`). Apply `Deployment`, `Service`, or `LeaderWorkerSet` manifests via gated `kubectl --context "${KUBE_CONTEXT}" apply` so `svc/${SERVICE_NAME}` exists. For multi-node serving, verify the CRD first:

```bash
kubectl --context "${KUBE_CONTEXT}" get crd leaderworkersets.leaderworkerset.x-k8s.io
```

3. After confirmed deployment, verify readiness, `/health`, `/v1/models`, and `/v1/chat/completions`:

```bash
# Terminal 1 (keep open while verifying):
kubectl --context "${KUBE_CONTEXT}" get pods -n "${NAMESPACE:-default}"
kubectl --context "${KUBE_CONTEXT}" port-forward -n "${NAMESPACE:-default}" "svc/${SERVICE_NAME}" 8000:8000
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

## 10. Generic Kubernetes (`k8s` Mode) Starter

Omit `--project`, `--location`, `gs://`, `filestore://`, and GKE-only flags. Use `nfs://`, an existing PVC (`<pvc-name>[/<sub-path>]`), or `/host/path` (`--compute-type` is optional when cluster inventory resolves unambiguously):

```bash
# Omit --queue to auto-discover a LocalQueue (submits unqueued only when none exist or Kueue is absent); set GCLUSTER_DISABLE_KUEUE=1 to force unqueued:
gcluster job submit \
  --cluster="${KUBE_CONTEXT}" \
  --gke-namespace="${NAMESPACE:-default}" \
  --name="k8s-gpu-train" \
  --queue="${LOCAL_QUEUE}" \
  --compute-type="nvidia-l4" \
  --num-nodes=1 \
  --image="harbor.example.com/ml-team/train:v1" \
  --mount="nfs://10.0.0.10/exports/datasets;/mnt/data;ro" \
  --mount="shared-checkpoints-pvc/run-1;/mnt/checkpoints;rw" \
  --command="python3 train.py --data /mnt/data --out /mnt/checkpoints" \
  </dev/null
```
