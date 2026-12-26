#!/usr/bin/env bash
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Provisions the hermetic kind cluster and local OCI registry (see README.md).

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CLUSTER_NAME="${CLUSTER_NAME:-k8s-e2e}"
NAMESPACE="${NAMESPACE:-k8s-e2e}"
REGISTRY_NAME="${REGISTRY_NAME:-kind-registry}"
REGISTRY_PORT="${REGISTRY_PORT:-5001}"
# Upstream images are pinned by multi-arch index digest; the local tags stay readable.
# Pull Docker Hub images via mirror.gcr.io to avoid unauthenticated 429 rate limits.
REGISTRY_IMAGE="${REGISTRY_IMAGE:-mirror.gcr.io/library/registry:2@sha256:a3d8aaa63ed8681a604f1dea0aa03f100d5895b6a58ace528858a7b332415373}"
BASE_IMAGE_UPSTREAM="${BASE_IMAGE_UPSTREAM:-mirror.gcr.io/library/python:3.12-slim@sha256:5b5fe805d367f8f5a359ded6ab2652b7f9a206453ee6ee789c0045ba6ec15016}"
BASE_IMAGE_LOCAL="localhost:${REGISTRY_PORT}/test/python:3.12-slim"
JOBSET_VERSION="${JOBSET_VERSION:-v0.12.0}"
JOBSET_MANIFEST_SHA256="${JOBSET_MANIFEST_SHA256:-a41aaf12dd0b7b0a3d626b8d6107f32c3dc889d7e7830adc46b8cdb77a8963bb}"
JOBSET_IMAGE_UPSTREAM="${JOBSET_IMAGE_UPSTREAM:-registry.k8s.io/jobset/jobset@sha256:e75536f1135b7bb2f19f8c3b620782fbdd9091d73398e3a272f9a5fed322980d}"
JOBSET_IMAGE_LOCAL="localhost:${REGISTRY_PORT}/jobset/jobset:${JOBSET_VERSION}"
# All network downloads happen here so run-e2e.sh can run with an egress tripwire.
K8S_KIND_CACHE_DIR="${K8S_KIND_CACHE_DIR:-${XDG_CACHE_HOME:-${HOME}/.cache}/gcluster-k8s-kind-test}"

sha256_verify() {
	local want="$1"
	local file="$2"
	if command -v sha256sum >/dev/null 2>&1; then
		echo "${want}  ${file}" | sha256sum -c -
	else
		echo "${want}  ${file}" | shasum -a 256 -c -
	fi
}

detect_arch() {
	case "$(uname -m)" in
	x86_64 | amd64) echo "amd64" ;;
	aarch64 | arm64) echo "arm64" ;;
	*)
		echo "Unsupported host architecture: $(uname -m)" >&2
		exit 1
		;;
	esac
}

ARCH="$(detect_arch)"

for bin in docker kind kubectl curl; do
	if ! command -v "${bin}" >/dev/null 2>&1; then
		echo "Required tool '${bin}' not found in PATH." >&2
		exit 1
	fi
done

echo "==> Starting local plain-HTTP OCI registry (${REGISTRY_NAME} on 127.0.0.1:${REGISTRY_PORT})..."
reg_running="$(docker inspect -f '{{.State.Running}}' "${REGISTRY_NAME}" 2>/dev/null || true)"
reg_port="$(docker port "${REGISTRY_NAME}" 5000/tcp 2>/dev/null | head -n 1 || true)"
if [[ "${reg_running}" != "true" || "${reg_port}" != "127.0.0.1:${REGISTRY_PORT}" ]]; then
	docker rm -f "${REGISTRY_NAME}" >/dev/null 2>&1 || true
	docker run \
		-d \
		-p "127.0.0.1:${REGISTRY_PORT}:5000" \
		--network bridge \
		--name "${REGISTRY_NAME}" \
		"${REGISTRY_IMAGE}"
fi

for _ in $(seq 1 30); do
	if curl -sf "http://127.0.0.1:${REGISTRY_PORT}/v2/" >/dev/null 2>&1; then
		break
	fi
	sleep 1
done
curl -sf "http://127.0.0.1:${REGISTRY_PORT}/v2/" >/dev/null

echo "==> Mirroring ${BASE_IMAGE_UPSTREAM} (linux/${ARCH}) to ${BASE_IMAGE_LOCAL}..."
docker pull --platform "linux/${ARCH}" "${BASE_IMAGE_UPSTREAM}"
docker tag "${BASE_IMAGE_UPSTREAM}" "${BASE_IMAGE_LOCAL}"
docker push "${BASE_IMAGE_LOCAL}"
reg_tags="$(curl -sf "http://127.0.0.1:${REGISTRY_PORT}/v2/test/python/tags/list")"
grep -Fq -- '"3.12-slim"' <<<"${reg_tags}"

echo "==> Mirroring JobSet ${JOBSET_VERSION} controller image (linux/${ARCH}) to ${JOBSET_IMAGE_LOCAL}..."
docker pull --platform "linux/${ARCH}" "${JOBSET_IMAGE_UPSTREAM}"
docker tag "${JOBSET_IMAGE_UPSTREAM}" "${JOBSET_IMAGE_LOCAL}"
docker push "${JOBSET_IMAGE_LOCAL}"

mkdir -p "${K8S_KIND_CACHE_DIR}"
JOBSET_MANIFEST="${K8S_KIND_CACHE_DIR}/jobset-${JOBSET_VERSION}.yaml"
if [[ -f "${JOBSET_MANIFEST}" ]] && sha256_verify "${JOBSET_MANIFEST_SHA256}" "${JOBSET_MANIFEST}" >/dev/null 2>&1; then
	echo "==> Reusing verified cached JobSet ${JOBSET_VERSION} manifest at ${JOBSET_MANIFEST}."
else
	echo "==> Caching JobSet ${JOBSET_VERSION} manifest in ${K8S_KIND_CACHE_DIR}..."
	tmp_manifest="$(mktemp "${K8S_KIND_CACHE_DIR}/jobset-${JOBSET_VERSION}.yaml.XXXXXX")"
	trap 'rm -f "${tmp_manifest}"' EXIT
	curl -fsSL --retry 3 --retry-delay 2 --connect-timeout 15 --max-time 180 \
		"https://github.com/kubernetes-sigs/jobset/releases/download/${JOBSET_VERSION}/manifests.yaml" \
		-o "${tmp_manifest}"
	sha256_verify "${JOBSET_MANIFEST_SHA256}" "${tmp_manifest}"
	mv "${tmp_manifest}" "${JOBSET_MANIFEST}"
	trap - EXIT
fi

echo "==> Creating kind cluster '${CLUSTER_NAME}'..."
clusters="$(kind get clusters 2>/dev/null || true)"
if grep -Fqx -- "${CLUSTER_NAME}" <<<"${clusters}"; then
	kind delete cluster --name "${CLUSTER_NAME}"
fi
kind create cluster --name "${CLUSTER_NAME}" --config "${SCRIPT_DIR}/kind-config.yaml" --wait 180s

echo "==> Wiring local registry hosts.toml on all kind nodes..."
REGISTRY_DIR="/etc/containerd/certs.d/localhost:${REGISTRY_PORT}"
nodes="$(kind get nodes --name "${CLUSTER_NAME}")"
while IFS= read -r node; do
	[[ -z "${node}" ]] && continue
	docker exec "${node}" mkdir -p "${REGISTRY_DIR}"
	docker exec -i "${node}" tee "${REGISTRY_DIR}/hosts.toml" >/dev/null <<EOF
[host."http://${REGISTRY_NAME}:5000"]
EOF
done <<<"${nodes}"

if [[ "$(docker inspect -f '{{json .NetworkSettings.Networks.kind}}' "${REGISTRY_NAME}")" == "null" ]]; then
	docker network connect kind "${REGISTRY_NAME}"
fi

kubectl apply -f - <<EOF
apiVersion: v1
kind: ConfigMap
metadata:
  name: local-registry-hosting
  namespace: kube-public
data:
  localRegistryHosting.v1: |
    host: "localhost:${REGISTRY_PORT}"
    help: "https://kind.sigs.k8s.io/docs/user/local-registry/"
EOF

echo "==> Waiting for all cluster nodes to be Ready..."
kubectl wait --for=condition=Ready nodes --all --timeout=180s

CPU_NODE="$(kubectl get nodes -l k8s-e2e.cluster-toolkit.io/role=cpu -o jsonpath='{.items[0].metadata.name}')"
TPU_NODE_0="$(kubectl get nodes -l k8s-e2e.cluster-toolkit.io/role=tpu,k8s-e2e.cluster-toolkit.io/tpu-index=0 -o jsonpath='{.items[0].metadata.name}')"
TPU_NODE_1="$(kubectl get nodes -l k8s-e2e.cluster-toolkit.io/role=tpu,k8s-e2e.cluster-toolkit.io/tpu-index=1 -o jsonpath='{.items[0].metadata.name}')"

if [[ -z "${CPU_NODE}" || -z "${TPU_NODE_0}" || -z "${TPU_NODE_1}" ]]; then
	echo "Failed to resolve expected kind worker nodes (cpu=${CPU_NODE}, tpu0=${TPU_NODE_0}, tpu1=${TPU_NODE_1})." >&2
	kubectl get nodes --show-labels
	exit 1
fi

echo "==> Configuring CPU worker (${CPU_NODE})..."
kubectl label node "${CPU_NODE}" \
	node.kubernetes.io/instance-type=n2-standard-4 \
	--overwrite

configure_tpu_worker() {
	local node="$1"
	local part_id="$2"

	echo "==> Configuring mock TPU worker (${node}, partition=${part_id})..."
	kubectl label node "${node}" \
		node.kubernetes.io/instance-type=tpu7x-standard-4t \
		tpu.google.com/type=tpu7x \
		tpu.google.com/slice-name=mock-slice-2x2x2 \
		"tpu.google.com/partition-id-2x2x1=${part_id}" \
		tpu.google.com/partition-id-2x2x2=pod0-r0-2x2x2-0 \
		--overwrite

	kubectl taint node "${node}" google.com/tpu=present:NoSchedule --overwrite

	# Advertise google.com/tpu=4 via the Kubernetes extended-resource node status patch API.
	kubectl patch node "${node}" \
		--subresource=status \
		--type=json \
		-p='[{"op":"add","path":"/status/capacity/google.com~1tpu","value":"4"},{"op":"add","path":"/status/allocatable/google.com~1tpu","value":"4"}]'

	local alloc
	alloc="$(kubectl get node "${node}" -o jsonpath='{.status.allocatable.google\.com/tpu}')"
	if [[ "${alloc}" != "4" ]]; then
		echo "Expected google.com/tpu=4 on ${node}, got '${alloc}'." >&2
		exit 1
	fi
}

configure_tpu_worker "${TPU_NODE_0}" "pod0-r0-2x2x1-0"
configure_tpu_worker "${TPU_NODE_1}" "pod0-r0-2x2x1-1"

echo "==> Installing TPU Slice and PartitionTree CRDs and mock fixtures..."
kubectl apply -f "${SCRIPT_DIR}/manifests/tpu-slice-crds.yaml"
kubectl wait --for=condition=Established \
	crd/slices.slice.tpu.google.com \
	crd/partitiontrees.partition.tpu.google.com \
	--timeout=60s
kubectl apply -f "${SCRIPT_DIR}/manifests/tpu-slice-fixtures.yaml"

echo "==> Creating test namespace '${NAMESPACE}' and selecting it in kubeconfig context..."
kubectl create namespace "${NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -
kubectl config set-context --current --namespace="${NAMESPACE}"

echo "==> Cluster setup complete:"
kubectl get nodes -o wide
kubectl get slices.slice.tpu.google.com -o wide
