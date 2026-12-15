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

# Provisions an ephemeral credential-free Ubuntu 24.04 GCE VM from Cloud Build,
# runs the hermetic kind Kubernetes E2E harness over SSH, and deletes the VM on
# exit. See tools/k8s-kind-test/README.md.

set -euo pipefail

PROJECT_ID="${PROJECT_ID:?PROJECT_ID must be set}"
BUILD_ID="${BUILD_ID:-}"
ZONES="${ZONES:-us-central1-a us-central1-b us-central1-c us-central1-f}"
MACHINE_TYPE="${MACHINE_TYPE:-e2-standard-4}"
BOOT_DISK_SIZE="${BOOT_DISK_SIZE:-50GB}"
IMAGE_FAMILY="${IMAGE_FAMILY:-ubuntu-2404-lts-amd64}"
IMAGE_PROJECT="${IMAGE_PROJECT:-ubuntu-os-cloud}"
VM_TTL_HOURS="${VM_TTL_HOURS:-2}"
SSH_KEY_TTL="${SSH_KEY_TTL:-1h}"
WORKSPACE_DIR="${WORKSPACE_DIR:-/workspace}"

# Sanitize BUILD_ID into a short RFC-1035 suffix for the VM name.
build_short="$(printf '%s' "${BUILD_ID}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9' | cut -c1-8)"
if [[ -z "${build_short}" ]]; then
	build_short="$(date -u +%s)-$$"
fi
VM_NAME="k8s-kind-${build_short}"
TTL_LABEL="$(date -u -d "+${VM_TTL_HOURS} hours" +%Y-%m-%d_%H-%M)"

CREATED_VM=""
CREATED_ZONE=""
SSH_KEY_DIR=""
OS_LOGIN_KEY_ADDED=false

log() {
	printf '[cb %s] %s\n' "$(date -u +%H:%M:%S)" "$*"
}

cleanup() {
	if [[ -n "${CREATED_VM}" && -n "${CREATED_ZONE}" ]]; then
		log "Deleting ephemeral VM ${CREATED_VM} in ${CREATED_ZONE}..."
		local del_out=""
		if ! del_out="$(gcloud compute instances delete "${CREATED_VM}" \
			--project="${PROJECT_ID}" \
			--zone="${CREATED_ZONE}" \
			--quiet 2>&1)"; then
			if [[ "${del_out}" != *"was not found"* && "${del_out}" != *"NOT_FOUND"* ]]; then
				log "WARNING: failed to delete ${CREATED_VM}: ${del_out}"
				log "WARNING: daily tools/cleanup.sh will sweep ${CREATED_VM} after time-to-live=${TTL_LABEL}."
			fi
		fi
		CREATED_VM=""
		CREATED_ZONE=""
	fi
	if [[ "${OS_LOGIN_KEY_ADDED}" == "true" && -f "${SSH_KEY_DIR}/id_ed25519.pub" ]]; then
		log "Removing ephemeral OS Login SSH key..."
		gcloud compute os-login ssh-keys remove \
			--key-file="${SSH_KEY_DIR}/id_ed25519.pub" \
			--project="${PROJECT_ID}" \
			--quiet >/dev/null 2>&1 || true
		OS_LOGIN_KEY_ADDED=false
	fi
	if [[ -n "${SSH_KEY_DIR}" ]]; then
		rm -rf "${SSH_KEY_DIR}"
		SSH_KEY_DIR=""
	fi
}

trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

if [[ ! -d "${WORKSPACE_DIR}" ]]; then
	echo "Workspace directory '${WORKSPACE_DIR}' does not exist." >&2
	exit 1
fi

# Register a per-build ed25519 key with a bounded TTL to avoid hitting the SA's 32 KiB OS Login limit.
SSH_KEY_DIR="$(mktemp -d)"
ssh-keygen -q -t ed25519 -N "" -f "${SSH_KEY_DIR}/id_ed25519"
log "Registering ephemeral OS Login SSH key (ttl=${SSH_KEY_TTL})..."
gcloud compute os-login ssh-keys add \
	--key-file="${SSH_KEY_DIR}/id_ed25519.pub" \
	--ttl="${SSH_KEY_TTL}" \
	--project="${PROJECT_ID}" \
	--quiet >/dev/null
OS_LOGIN_KEY_ADDED=true

# Create the VM across fallback zones; track VM/zone before create so mid-create SIGTERM cleans up.
read -r -a zone_list <<<"${ZONES}"
for zone in "${zone_list[@]}"; do
	log "Creating VM ${VM_NAME} (${MACHINE_TYPE}) in ${zone} (ttl=${TTL_LABEL})..."
	CREATED_VM="${VM_NAME}"
	CREATED_ZONE="${zone}"
	if gcloud compute instances create "${VM_NAME}" \
		--project="${PROJECT_ID}" \
		--zone="${zone}" \
		--machine-type="${MACHINE_TYPE}" \
		--image-family="${IMAGE_FAMILY}" \
		--image-project="${IMAGE_PROJECT}" \
		--boot-disk-size="${BOOT_DISK_SIZE}" \
		--boot-disk-type=pd-balanced \
		--no-service-account \
		--no-scopes \
		--metadata=enable-oslogin=TRUE \
		--labels="time-to-live=${TTL_LABEL},purpose=k8s-kind-e2e" \
		--quiet; then
		break
	fi
	CREATED_VM=""
	CREATED_ZONE=""
	log "WARNING: VM creation failed in ${zone}; trying next zone..."
done

if [[ -z "${CREATED_VM}" ]]; then
	echo "FAIL: could not create ${VM_NAME} in any zone (${ZONES})." >&2
	exit 1
fi

SSH_OPTS=(
	"--project=${PROJECT_ID}"
	"--zone=${CREATED_ZONE}"
	"--tunnel-through-iap"
	"--quiet"
	"--ssh-key-file=${SSH_KEY_DIR}/id_ed25519"
	"--ssh-flag=-o ConnectTimeout=10"
	"--ssh-flag=-o BatchMode=yes"
	"--ssh-flag=-o ServerAliveInterval=30"
	"--ssh-flag=-o ServerAliveCountMax=6"
)

log "Waiting for SSH readiness on ${CREATED_VM}..."
ssh_ready=false
last_ssh_err=""
for _ in $(seq 1 36); do
	if last_ssh_err="$(gcloud compute ssh "${CREATED_VM}" "${SSH_OPTS[@]}" --command="true" 2>&1)"; then
		ssh_ready=true
		break
	fi
	if [[ "${last_ssh_err}" == *"PERMISSION_DENIED"* || "${last_ssh_err}" == *"INVALID_ARGUMENT"* ]]; then
		echo "FAIL: non-transient SSH error on ${CREATED_VM} (${CREATED_ZONE}):" >&2
		echo "${last_ssh_err}" >&2
		exit 1
	fi
	sleep 5
done
if [[ "${ssh_ready}" != "true" ]]; then
	echo "FAIL: timed out waiting for SSH on ${CREATED_VM} (${CREATED_ZONE}). Last error:" >&2
	echo "${last_ssh_err}" >&2
	exit 1
fi

# Stream the workspace over SSH without executing any PR-controlled files on the Cloud Build worker.
log "Copying workspace source to ${CREATED_VM}..."
# shellcheck disable=SC2016 # Expand HOME on the remote VM, not on the Cloud Build worker.
tar -C "${WORKSPACE_DIR}" \
	--exclude=./.git \
	--exclude=./gcluster \
	--exclude=./ghpc \
	-czf - . |
	gcloud compute ssh "${CREATED_VM}" "${SSH_OPTS[@]}" \
		--command='rm -rf "${HOME}/src" && mkdir -p "${HOME}/src" && tar -xzf - -C "${HOME}/src"'

log "Bootstrapping tools and running hermetic kind E2E harness on ${CREATED_VM}..."
gcloud compute ssh "${CREATED_VM}" "${SSH_OPTS[@]}" --command="bash -s" <<'VM_EOF'
set -euo pipefail

GO_VERSION="1.26.12"
GO_SHA256="625e6b3f7170876645a980a9c5813c1bba8b3182ba2d06f002b8dcbb599b9f1f"
KIND_VERSION="v0.33.0"
KIND_SHA256="aee6151561422756b764a4ae28e7f44cda5af5a9eead3cc9985112b1de8d8e0d"
# Matches the kindest/node v1.35.8 server in kind-config.yaml (kubectl skew policy is +/-1 minor).
KUBECTL_VERSION="v1.35.8"
KUBECTL_SHA256="874d5e72dbb819f43cff16bcd1e4f8bac5b7f2361fe1e55049b0a6c676fb0cbf"

CURL_OPTS=(--retry 3 --retry-delay 2 --connect-timeout 15 --max-time 180)

vm_log() {
	printf '[vm %s] %s\n' "$(date -u +%H:%M:%S)" "$*"
}

vm_log "Verifying cgroup v2 and zero GCP identity..."
cgroup_fs="$(stat -fc %T /sys/fs/cgroup)"
if [[ "${cgroup_fs}" != "cgroup2fs" ]]; then
	echo "FAIL: expected cgroup2fs on test VM, got '${cgroup_fs}'." >&2
	exit 1
fi
token_code="$(curl -s -o /dev/null -w '%{http_code}' -H 'Metadata-Flavor: Google' \
	http://169.254.169.254/computeMetadata/v1/instance/service-accounts/default/token || true)"
if [[ "${token_code}" != "404" ]]; then
	echo "FAIL: expected HTTP 404 from metadata token endpoint (--no-service-account), got '${token_code}'." >&2
	exit 1
fi
vm_log "Host verified: cgroup=${cgroup_fs}, metadata token HTTP=${token_code}, user=$(id -un)"

vm_log "Waiting for cloud-init and installing Docker and build prerequisites..."
if command -v cloud-init >/dev/null 2>&1; then
	cloud-init status --wait >/dev/null 2>&1 || true
fi
sudo DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=120 update -qq
sudo DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=120 install -y -qq \
	ca-certificates curl docker.io make python3
sudo systemctl enable --now docker
# Grant Docker socket access by numeric GID so OS Login users run non-root (keeps chmod 555 checks active).
sudo chgrp "$(id -g)" /var/run/docker.sock
sudo chmod 0660 /var/run/docker.sock

vm_log "Installing Go ${GO_VERSION}, kind ${KIND_VERSION}, and kubectl ${KUBECTL_VERSION}..."
tmp_dl="$(mktemp -d)"
trap 'rm -rf "${tmp_dl}"' EXIT

curl -fsSL "${CURL_OPTS[@]}" "https://go.dev/dl/go${GO_VERSION}.linux-amd64.tar.gz" -o "${tmp_dl}/go.tgz"
echo "${GO_SHA256}  ${tmp_dl}/go.tgz" | sha256sum -c -
sudo rm -rf /usr/local/go
sudo tar -C /usr/local -xzf "${tmp_dl}/go.tgz"

curl -fsSL "${CURL_OPTS[@]}" "https://github.com/kubernetes-sigs/kind/releases/download/${KIND_VERSION}/kind-linux-amd64" -o "${tmp_dl}/kind"
echo "${KIND_SHA256}  ${tmp_dl}/kind" | sha256sum -c -
sudo install -m 0755 "${tmp_dl}/kind" /usr/local/bin/kind

curl -fsSL "${CURL_OPTS[@]}" "https://dl.k8s.io/release/${KUBECTL_VERSION}/bin/linux/amd64/kubectl" -o "${tmp_dl}/kubectl"
echo "${KUBECTL_SHA256}  ${tmp_dl}/kubectl" | sha256sum -c -
sudo install -m 0755 "${tmp_dl}/kubectl" /usr/local/bin/kubectl

rm -rf "${tmp_dl}"
trap - EXIT

export PATH="/usr/local/go/bin:/usr/local/bin:${PATH}"
export GOTOOLCHAIN=local
go version
kind version
kubectl version --client

vm_log "Building gcluster..."
cd "${HOME}/src"
make

dump_diagnostics() {
	echo "=== Cluster diagnostics on failure ==="
	local k=(kubectl --request-timeout=15s)
	"${k[@]}" version || true
	"${k[@]}" get nodes -o wide --show-labels || true
	"${k[@]}" get pods,jobs,services -A -o wide || true
	"${k[@]}" get jobsets -A -o wide || true
	"${k[@]}" describe pods -n k8s-e2e || true
	"${k[@]}" get slices.slice.tpu.google.com,partitiontrees.partition.tpu.google.com -o wide || true
	"${k[@]}" get events -n k8s-e2e --sort-by=.lastTimestamp || true
	"${k[@]}" get events -n jobset-system --sort-by=.lastTimestamp || true
	"${k[@]}" logs deployment/jobset-controller-manager -n jobset-system --tail=50 || true
	docker logs kind-registry --tail=50 || true
}
trap dump_diagnostics ERR

vm_log "Running setup-cluster.sh and run-e2e.sh..."
./tools/k8s-kind-test/setup-cluster.sh
./tools/k8s-kind-test/run-e2e.sh
VM_EOF

log "Hermetic kind E2E harness completed successfully on ${CREATED_VM}."
