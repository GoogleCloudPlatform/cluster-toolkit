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

# Runs the hermetic air-gapped Kubernetes E2E suite for gcluster job (see README.md).

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CLUSTER_NAME="${CLUSTER_NAME:-k8s-e2e}"
NAMESPACE="${NAMESPACE:-k8s-e2e}"
REGISTRY_PORT="${REGISTRY_PORT:-5001}"
GCLUSTER_BIN="${GCLUSTER_BIN:-${REPO_ROOT}/gcluster}"
JOBSET_VERSION="${JOBSET_VERSION:-v0.12.0}"
JOBSET_MANIFEST_SHA256="${JOBSET_MANIFEST_SHA256:-a41aaf12dd0b7b0a3d626b8d6107f32c3dc889d7e7830adc46b8cdb77a8963bb}"
JOBSET_IMAGE_UPSTREAM_TAG="registry.k8s.io/jobset/jobset:${JOBSET_VERSION}"
JOBSET_IMAGE_LOCAL="localhost:${REGISTRY_PORT}/jobset/jobset:${JOBSET_VERSION}"
K8S_KIND_CACHE_DIR="${K8S_KIND_CACHE_DIR:-${XDG_CACHE_HOME:-${HOME}/.cache}/gcluster-k8s-kind-test}"
BASE_IMAGE="localhost:${REGISTRY_PORT}/test/python:3.12-slim"

FAST_CMD_MAX_MS="${FAST_CMD_MAX_MS:-3000}"
INSPECT_CMD_MAX_MS="${INSPECT_CMD_MAX_MS:-5000}"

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

if [[ ! -x "${GCLUSTER_BIN}" ]]; then
	echo "gcluster binary not found or not executable at '${GCLUSTER_BIN}'. Run 'make' first." >&2
	exit 1
fi
GCLUSTER_BIN="$(cd "$(dirname "${GCLUSTER_BIN}")" && pwd)/$(basename "${GCLUSTER_BIN}")"

for bin in kubectl python3 curl; do
	if ! command -v "${bin}" >/dev/null 2>&1; then
		echo "Required tool '${bin}' not found in PATH." >&2
		exit 1
	fi
done

JOBSET_MANIFEST="${K8S_KIND_CACHE_DIR}/jobset-${JOBSET_VERSION}.yaml"
if [[ ! -f "${JOBSET_MANIFEST}" ]]; then
	echo "Cached JobSet manifest not found at '${JOBSET_MANIFEST}'. Run setup-cluster.sh first." >&2
	exit 1
fi
JOBSET_MANIFEST="$(cd "$(dirname "${JOBSET_MANIFEST}")" && pwd)/$(basename "${JOBSET_MANIFEST}")"

# Pin and resolve KUBECONFIG to absolute paths before isolating HOME or changing CWD (e.g. B3 inspect).
raw_kubeconfig="${KUBECONFIG:-${HOME}/.kube/config}"
resolved_kubeconfig=""
IFS=':' read -r -a kc_entries <<<"${raw_kubeconfig}"
for kc in "${kc_entries[@]}"; do
	[[ -z "${kc}" ]] && continue
	if [[ "${kc}" != /* && -e "${kc}" ]]; then
		kc="$(cd "$(dirname "${kc}")" && pwd)/$(basename "${kc}")"
	fi
	resolved_kubeconfig="${resolved_kubeconfig:+${resolved_kubeconfig}:}${kc}"
done
export KUBECONFIG="${resolved_kubeconfig}"

CURRENT_CTX="$(kubectl config current-context)"
EXPECTED_CTX="kind-${CLUSTER_NAME}"
if [[ "${CURRENT_CTX}" != "${EXPECTED_CTX}" ]]; then
	echo "Refusing to run against context '${CURRENT_CTX}' (expected '${EXPECTED_CTX}')." >&2
	exit 1
fi

CURRENT_NS="$(kubectl config view --minify --output 'jsonpath={..namespace}')"
CURRENT_NS="${CURRENT_NS:-default}"
if [[ "${CURRENT_NS}" != "${NAMESPACE}" ]]; then
	echo "Refusing to run with context namespace '${CURRENT_NS}' (expected '${NAMESPACE}')." >&2
	exit 1
fi

# Phase A requires a cluster without JobSet; a previous run leaves it installed.
if kubectl get crd jobsets.jobset.x-k8s.io >/dev/null 2>&1; then
	echo "JobSet is already installed in '${CURRENT_CTX}'. Re-run setup-cluster.sh for a fresh cluster before running this suite." >&2
	exit 1
fi

WORKDIR="$(mktemp -d)"
mkdir -p "${WORKDIR}/home"
export HOME="${WORKDIR}/home"
unset DOCKER_CONFIG
RO_DIR="${WORKDIR}/readonly-cwd"
EGRESS_PID=""
GCLOUD_MARKER=""
EGRESS_MARKER=""
cleanup() {
	if [[ -n "${GCLOUD_MARKER}" && -f "${GCLOUD_MARKER}" ]]; then
		echo "=== gcloud tripwire log ===" >&2
		cat "${GCLOUD_MARKER}" >&2 || true
	fi
	if [[ -n "${EGRESS_MARKER}" && -s "${EGRESS_MARKER}" ]]; then
		echo "=== egress tripwire log ===" >&2
		cat "${EGRESS_MARKER}" >&2 || true
	fi
	if [[ -n "${EGRESS_PID}" ]]; then
		kill "${EGRESS_PID}" 2>/dev/null || true
	fi
	if [[ -d "${RO_DIR}" ]]; then
		chmod 755 "${RO_DIR}" 2>/dev/null || true
	fi
	rm -rf "${WORKDIR}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# Install a gcloud tripwire first in PATH so any cloud CLI invocation fails loudly.
STUB_BIN="${WORKDIR}/stub-bin"
GCLOUD_MARKER="${WORKDIR}/gcloud-invoked"
mkdir -p "${STUB_BIN}"
cat <<EOF >"${STUB_BIN}/gcloud"
#!/usr/bin/env bash
echo "TRIPWIRE: unexpected gcloud invocation: \$*" >&2
printf '%s\n' "\$*" >>"${GCLOUD_MARKER}"
exit 99
EOF
chmod +x "${STUB_BIN}/gcloud"
export PATH="${STUB_BIN}:${PATH}"

if [[ "$(command -v gcloud)" != "${STUB_BIN}/gcloud" ]]; then
	echo "Failed to place gcloud tripwire first in PATH (resolved: $(command -v gcloud))." >&2
	exit 1
fi

# Egress tripwire: route all proxy-aware HTTP(S) traffic to a loopback listener that
# records every connection attempt. Go and kubectl never proxy localhost/loopback, so
# the kind API server and the local registry on localhost keep working.
EGRESS_MARKER="${WORKDIR}/egress-attempted"
EGRESS_PORT_FILE="${WORKDIR}/egress-port"
python3 - "${EGRESS_PORT_FILE}" "${EGRESS_MARKER}" <<'PY' &
import socket
import sys

port_file, marker = sys.argv[1], sys.argv[2]
srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
srv.bind(("127.0.0.1", 0))
srv.listen(16)
with open(port_file, "w") as f:
    f.write(str(srv.getsockname()[1]))
while True:
    conn, _ = srv.accept()
    try:
        conn.settimeout(2)
        first_line = conn.recv(1024).split(b"\r\n", 1)[0]
    except OSError:
        first_line = b"<no request line>"
    with open(marker, "ab") as f:
        f.write(first_line + b"\n")
    conn.close()
PY
EGRESS_PID=$!
for _ in $(seq 1 50); do
	[[ -s "${EGRESS_PORT_FILE}" ]] && break
	sleep 0.1
done
if [[ ! -s "${EGRESS_PORT_FILE}" ]]; then
	echo "Failed to start the egress tripwire listener." >&2
	exit 1
fi
EGRESS_PROXY="http://127.0.0.1:$(cat "${EGRESS_PORT_FILE}")"
export HTTP_PROXY="${EGRESS_PROXY}" HTTPS_PROXY="${EGRESS_PROXY}"
export http_proxy="${EGRESS_PROXY}" https_proxy="${EGRESS_PROXY}"
unset NO_PROXY no_proxy || true

# Negative control: prove the tripwire actually fires before trusting it.
curl -s --max-time 5 -o /dev/null https://example.com || true
if [[ ! -s "${EGRESS_MARKER}" ]]; then
	echo "FAIL: egress tripwire did not record a proxied request (negative control)." >&2
	exit 1
fi
rm -f "${EGRESS_MARKER}"

# Start from a clean gcluster environment so a developer's shell cannot leak overrides.
gcluster_bin="${GCLUSTER_BIN}"
gcluster_vars="$(compgen -e | grep '^GCLUSTER_' || true)"
while IFS= read -r var; do
	if [[ -n "${var}" ]]; then
		unset "${var}"
	fi
done <<<"${gcluster_vars}"
GCLUSTER_BIN="${gcluster_bin}"
export GCLUSTER_AIR_GAPPED=true

now_ms() {
	python3 -c 'import time; print(time.monotonic_ns() // 1_000_000)'
}

assert_no_gcloud() {
	if [[ -z "${EGRESS_PID}" ]] || ! kill -0 "${EGRESS_PID}" 2>/dev/null; then
		echo "FAIL: egress tripwire listener is no longer running!" >&2
		exit 1
	fi
	if [[ -f "${GCLOUD_MARKER}" ]]; then
		echo "FAIL: gcloud tripwire was triggered:" >&2
		cat "${GCLOUD_MARKER}" >&2
		if [[ -n "${LAST_OUT}" ]]; then
			echo "--- command output ---" >&2
			echo "${LAST_OUT}" >&2
			echo "----------------------" >&2
		fi
		exit 1
	fi
	if [[ -s "${EGRESS_MARKER}" ]]; then
		echo "FAIL: egress tripwire recorded outbound network requests:" >&2
		cat "${EGRESS_MARKER}" >&2
		if [[ -n "${LAST_OUT}" ]]; then
			echo "--- command output ---" >&2
			echo "${LAST_OUT}" >&2
			echo "----------------------" >&2
		fi
		exit 1
	fi
}

assert_contains() {
	local haystack="$1"
	local needle="$2"
	local label="$3"
	if ! grep -Fq -- "${needle}" <<<"${haystack}"; then
		echo "FAIL [${label}]: expected output to contain: ${needle}" >&2
		echo "--- output ---" >&2
		echo "${haystack}" >&2
		echo "--------------" >&2
		exit 1
	fi
}

assert_not_contains() {
	local haystack="$1"
	local needle="$2"
	local label="$3"
	if grep -Fq -- "${needle}" <<<"${haystack}"; then
		echo "FAIL [${label}]: expected output NOT to contain: ${needle}" >&2
		echo "--- output ---" >&2
		echo "${haystack}" >&2
		echo "--------------" >&2
		exit 1
	fi
}

assert_file_contains() {
	local file="$1"
	local needle="$2"
	local label="$3"
	if ! grep -Fq -- "${needle}" "${file}"; then
		echo "FAIL [${label}]: expected ${file} to contain: ${needle}" >&2
		cat "${file}" >&2
		exit 1
	fi
}

assert_file_not_contains() {
	local file="$1"
	local needle="$2"
	local label="$3"
	if grep -Fq -- "${needle}" "${file}"; then
		echo "FAIL [${label}]: expected ${file} NOT to contain: ${needle}" >&2
		cat "${file}" >&2
		exit 1
	fi
}

# Matches a whole YAML line (ignoring surrounding whitespace), so "parallelism: 1"
# does not match "parallelism: 16" and "topology: 2x2" does not match "2x2x1".
assert_file_has_line() {
	local file="$1"
	local want="$2"
	local label="$3"
	if ! awk -v want="${want}" '{ line = $0; gsub(/^[ \t]+|[ \t]+$/, "", line); if (line == want) found = 1 } END { exit !found }' "${file}"; then
		echo "FAIL [${label}]: expected ${file} to contain the exact line: ${want}" >&2
		cat "${file}" >&2
		exit 1
	fi
}

assert_no_line_matching() {
	local haystack="$1"
	local regex="$2"
	local label="$3"
	if grep -Eq -- "${regex}" <<<"${haystack}"; then
		echo "FAIL [${label}]: expected no line matching: ${regex}" >&2
		grep -E -- "${regex}" <<<"${haystack}" >&2
		exit 1
	fi
}

sha256_verify() {
	local want="$1"
	local file="$2"
	if command -v sha256sum >/dev/null 2>&1; then
		echo "${want}  ${file}" | sha256sum -c -
	else
		echo "${want}  ${file}" | shasum -a 256 -c -
	fi
}

LAST_OUT=""

run_timed_ok() {
	local max_ms="$1"
	local label="$2"
	shift 2

	echo "--> [OK <=${max_ms}ms] ${label}"
	local start end elapsed rc=0
	start="$(now_ms)"
	LAST_OUT="$("$@" 2>&1)" || rc=$?
	end="$(now_ms)"
	elapsed=$((end - start))

	assert_no_gcloud
	if [[ "${rc}" -ne 0 ]]; then
		echo "FAIL [${label}]: exited with code ${rc} after ${elapsed}ms" >&2
		echo "${LAST_OUT}" >&2
		exit 1
	fi
	if [[ "${elapsed}" -gt "${max_ms}" ]]; then
		echo "FAIL [${label}]: took ${elapsed}ms (limit ${max_ms}ms) — possible egress/timeout regression" >&2
		echo "${LAST_OUT}" >&2
		exit 1
	fi
	echo "    PASS (${elapsed}ms)"
}

run_timed_fail() {
	local max_ms="$1"
	local expected_substr="$2"
	local label="$3"
	shift 3

	echo "--> [FAIL <=${max_ms}ms] ${label}"
	local start end elapsed rc=0
	start="$(now_ms)"
	LAST_OUT="$("$@" 2>&1)" || rc=$?
	end="$(now_ms)"
	elapsed=$((end - start))

	assert_no_gcloud
	if [[ "${rc}" -eq 0 ]]; then
		echo "FAIL [${label}]: expected non-zero exit code, got 0 (${elapsed}ms)" >&2
		echo "${LAST_OUT}" >&2
		exit 1
	fi
	if [[ "${elapsed}" -gt "${max_ms}" ]]; then
		echo "FAIL [${label}]: took ${elapsed}ms (limit ${max_ms}ms) — possible egress/timeout regression" >&2
		echo "${LAST_OUT}" >&2
		exit 1
	fi
	assert_contains "${LAST_OUT}" "${expected_substr}" "${label}"
	echo "    PASS (${elapsed}ms, exit=${rc})"
}

assert_two_distinct_tpu_pods() {
	local selector="$1"
	local label="$2"

	local indices nodes distinct_nodes
	indices="$(kubectl get pods -n "${NAMESPACE}" -l "${selector}" \
		-o jsonpath='{range .items[*]}{.metadata.labels.batch\.kubernetes\.io/job-completion-index}{"\n"}{end}' | sort)"
	if [[ "${indices}" != $'0\n1' ]]; then
		echo "FAIL [${label}]: expected completion indices 0 and 1, got: ${indices}" >&2
		kubectl get pods -n "${NAMESPACE}" -l "${selector}" -o wide >&2
		exit 1
	fi

	nodes="$(kubectl get pods -n "${NAMESPACE}" -l "${selector}" \
		-o jsonpath='{range .items[*]}{.spec.nodeName}{"\n"}{end}' | sort -u)"
	distinct_nodes="$(printf '%s\n' "${nodes}" | grep -c '.' || true)"
	if [[ "${distinct_nodes}" -ne 2 ]]; then
		echo "FAIL [${label}]: expected 2 pods across 2 distinct TPU nodes, got ${distinct_nodes}: ${nodes}" >&2
		kubectl get pods -n "${NAMESPACE}" -l "${selector}" -o wide >&2
		exit 1
	fi
}

wait_for_resource_deleted() {
	local kind="$1"
	local name="$2"
	for _ in $(seq 1 30); do
		local out
		if out="$(kubectl get "${kind}" "${name}" -n "${NAMESPACE}" 2>&1)"; then
			:
		elif [[ "${out}" == *"NotFound"* ]]; then
			return 0
		fi
		sleep 1
	done
	echo "FAIL: timed out waiting for ${kind}/${name} to be deleted." >&2
	exit 1
}

wait_for_pods_gone() {
	local selector="$1"
	for _ in $(seq 1 30); do
		local out
		# Retry on transient API errors instead of aborting under errexit/pipefail.
		# Discard stderr so kubectl warnings cannot make out non-empty when 0 pods remain.
		if out="$(kubectl get pods -n "${NAMESPACE}" -l "${selector}" -o name 2>/dev/null)"; then
			if [[ -z "${out}" ]]; then
				return 0
			fi
		fi
		sleep 1
	done
	echo "FAIL: timed out waiting for pods (${selector}) to terminate." >&2
	kubectl get pods -n "${NAMESPACE}" -l "${selector}" -o wide >&2 || true
	exit 1
}

install_jobset() {
	echo "============================================================"
	echo "Installing pinned JobSet ${JOBSET_VERSION} (no Kueue)..."
	echo "============================================================"
	# The manifest and controller image were fetched by setup-cluster.sh; point the
	# controller at the local registry mirror so nodes pull nothing from the internet.
	sha256_verify "${JOBSET_MANIFEST_SHA256}" "${JOBSET_MANIFEST}"
	local manifest="${WORKDIR}/jobset-${JOBSET_VERSION}.yaml"
	sed "s#image: ${JOBSET_IMAGE_UPSTREAM_TAG}#image: ${JOBSET_IMAGE_LOCAL}#" "${JOBSET_MANIFEST}" >"${manifest}"
	if ! grep -Fq -- "image: ${JOBSET_IMAGE_LOCAL}" "${manifest}"; then
		echo "FAIL: could not rewrite the JobSet controller image to ${JOBSET_IMAGE_LOCAL}." >&2
		exit 1
	fi
	local external_images
	external_images="$(awk -v prefix="localhost:${REGISTRY_PORT}/" '
		/^[[:space:]]*(-[[:space:]]*)?image:[[:space:]]*/ {
			val = $0
			sub(/^[[:space:]]*(-[[:space:]]*)?image:[[:space:]]*/, "", val)
			gsub(/^["'\'']|["'\'']$/, "", val)
			if (index(val, prefix) != 1) print val
		}
	' "${manifest}")"
	if [[ -n "${external_images}" ]]; then
		echo "FAIL: JobSet manifest still references images outside localhost:${REGISTRY_PORT}/:" >&2
		echo "${external_images}" >&2
		exit 1
	fi
	kubectl apply --server-side --force-conflicts -f "${manifest}"
	kubectl rollout status deployment/jobset-controller-manager -n jobset-system --timeout=180s

	echo "--> Waiting for jobset-webhook-service endpoint to become Ready..."
	local ready_addr=""
	for _ in $(seq 1 60); do
		ready_addr="$(kubectl get endpointslice -n jobset-system \
			-l kubernetes.io/service-name=jobset-webhook-service \
			-o jsonpath='{.items[*].endpoints[?(@.conditions.ready!=false)].addresses[0]}' 2>/dev/null || true)"
		if [[ -n "${ready_addr}" ]]; then
			echo "    JobSet webhook endpoint ready (${ready_addr})."
			break
		fi
		sleep 1
	done
	if [[ -z "${ready_addr}" ]]; then
		echo "FAIL: jobset-webhook-service did not become ready in time." >&2
		kubectl get pods,endpointslices -n jobset-system -o wide >&2
		exit 1
	fi

	echo "--> Waiting for JobSet admission webhook to accept server dry-run requests..."
	local probe_manifest="${WORKDIR}/jobset-webhook-probe.yaml"
	cat <<EOF >"${probe_manifest}"
apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: webhook-readiness-probe
spec:
  replicatedJobs:
  - name: probe
    replicas: 1
    template:
      spec:
        parallelism: 1
        completions: 1
        template:
          spec:
            restartPolicy: Never
            containers:
            - name: probe
              image: ${BASE_IMAGE}
EOF
	local probe_err=""
	for _ in $(seq 1 60); do
		if probe_err="$(kubectl create --dry-run=server -n "${NAMESPACE}" -f "${probe_manifest}" 2>&1)"; then
			echo "    JobSet admission webhook ready."
			return 0
		fi
		sleep 1
	done
	echo "FAIL: JobSet admission webhook did not accept dry-run requests in time: ${probe_err}" >&2
	kubectl get pods,endpointslices -n jobset-system -o wide >&2
	exit 1
}

echo "============================================================"
echo "Phase A: Bare Kubernetes (No JobSet, No Kueue -> Tier-3 Job)"
echo "============================================================"

# A1: Mixed CPU + TPU worker discovery must require --compute-type and report both pools.
run_timed_fail "${FAST_CMD_MAX_MS}" "n2-standard-4" "A1 mixed-pool requires --compute-type" \
	"${GCLUSTER_BIN}" job submit \
	--name mixed-pool-err \
	--image "${BASE_IMAGE}" \
	--command "echo should-fail"
assert_contains "${LAST_OUT}" "--compute-type is required" "A1 mixed-pool error message"
assert_contains "${LAST_OUT}" "tpu7x-standard-4t" "A1 mixed-pool lists TPU pool"

# A2: GCS mounts fail fast in generic Kubernetes mode.
run_timed_fail "${FAST_CMD_MAX_MS}" "GCS mounts" "A2 gs:// mount rejected in k8s mode" \
	"${GCLUSTER_BIN}" job submit \
	--name gcs-fail \
	--compute-type n2-standard-4 \
	--mount "gs://example-bucket;/data" \
	--image "${BASE_IMAGE}" \
	--command "echo should-fail"

# A3: Pathways fails fast in generic Kubernetes mode.
run_timed_fail "${FAST_CMD_MAX_MS}" "Pathways workloads" "A3 --pathways rejected in k8s mode" \
	"${GCLUSTER_BIN}" job submit \
	--name pathways-fail \
	--compute-type tpu7x-standard-4t \
	--pathways \
	--image "${BASE_IMAGE}" \
	--command "echo should-fail"

# A4: Targeting a non-READY static slice fails fast.
run_timed_fail "${FAST_CMD_MAX_MS}" "not READY" "A4 unready static slice rejected" \
	"${GCLUSTER_BIN}" job submit \
	--name unready-slice-fail \
	--compute-type tpu7x-standard-4t \
	--node-constraint tpu.google.com/slice-name=mock-slice-unready \
	--image "${BASE_IMAGE}" \
	--command "echo should-fail"

# A5: Dynamic TPU slice provisioning without JobSet fails fast.
run_timed_fail "${FAST_CMD_MAX_MS}" "cannot dynamically provision" "A5 dynamic TPU rejected without JobSet" \
	"${GCLUSTER_BIN}" job submit \
	--name dyn-no-jobset \
	--compute-type tpu7x-standard-4t \
	--topology 2x2x1 \
	--image "${BASE_IMAGE}" \
	--command "echo should-fail"

# A6: Live multi-host Tier-3 batch/v1 Indexed Job targeting READY static 2x2x2 slice.
# shellcheck disable=SC2016 # JOB_COMPLETION_INDEX and hostname must expand inside the container.
run_timed_ok "${FAST_CMD_MAX_MS}" "A6 submit Tier-3 multi-host TPU batch/v1 Indexed Job" \
	"${GCLUSTER_BIN}" job submit \
	--name t3-tpu-job \
	--compute-type tpu7x-standard-4t \
	--node-constraint tpu.google.com/slice-name=mock-slice-2x2x2 \
	--image "${BASE_IMAGE}" \
	--command 'echo "T3_RANK=${JOB_COMPLETION_INDEX} HOST=$(hostname)"'

# Verify batch/v1 Job spec & headless Service ownership.
T3_SPEC="$(kubectl get job t3-tpu-job -n "${NAMESPACE}" \
	-o jsonpath='{.spec.completionMode}|{.spec.parallelism}|{.spec.completions}|{.spec.template.spec.containers[0].resources.limits.google\.com/tpu}|{.spec.template.spec.containers[0].ports[0].containerPort}')"
if [[ "${T3_SPEC}" != "Indexed|2|2|4|8471" ]]; then
	echo "FAIL [A6]: unexpected Tier-3 Job spec '${T3_SPEC}', want 'Indexed|2|2|4|8471'" >&2
	kubectl get job t3-tpu-job -n "${NAMESPACE}" -o yaml >&2
	exit 1
fi
T3_SVC_OWNER="$(kubectl get service t3-tpu-job -n "${NAMESPACE}" -o jsonpath='{.metadata.ownerReferences[0].name}')"
if [[ "${T3_SVC_OWNER}" != "t3-tpu-job" ]]; then
	echo "FAIL [A6]: expected headless Service ownerReference 't3-tpu-job', got '${T3_SVC_OWNER}'" >&2
	exit 1
fi

if ! kubectl wait --for=condition=Complete job/t3-tpu-job -n "${NAMESPACE}" --timeout=120s; then
	echo "FAIL [A6]: Tier-3 Job did not complete." >&2
	kubectl describe job t3-tpu-job -n "${NAMESPACE}" >&2 || true
	kubectl get pods -n "${NAMESPACE}" -l gcluster.google.com/workload=t3-tpu-job -o wide >&2 || true
	exit 1
fi
assert_two_distinct_tpu_pods "gcluster.google.com/workload=t3-tpu-job" "A6 Tier-3 TPU pods"

run_timed_ok "${FAST_CMD_MAX_MS}" "A6 list Tier-3 job" "${GCLUSTER_BIN}" job list
assert_contains "${LAST_OUT}" "t3-tpu-job" "A6 list contains job"
assert_contains "${LAST_OUT}" "Succeeded" "A6 list shows Succeeded"

run_timed_ok "${FAST_CMD_MAX_MS}" "A6 logs Tier-3 job" "${GCLUSTER_BIN}" job logs t3-tpu-job
assert_contains "${LAST_OUT}" "T3_RANK=0" "A6 logs rank 0"
assert_contains "${LAST_OUT}" "T3_RANK=1" "A6 logs rank 1"

run_timed_ok "${FAST_CMD_MAX_MS}" "A6 cancel Tier-3 job" "${GCLUSTER_BIN}" job cancel t3-tpu-job
wait_for_resource_deleted job t3-tpu-job
wait_for_resource_deleted service t3-tpu-job
wait_for_pods_gone "gcluster.google.com/workload=t3-tpu-job"

install_jobset

echo "============================================================"
echo "Phase B: JobSet Installed (No Kueue -> Tier-2 JobSet + Crane)"
echo "============================================================"

# B1a: Dynamic sub-slice 2x2x1 manifest (validates 2x2x1 sub-slice generation without Kueue).
DYN_2X2X1="${WORKDIR}/dyn-subslice.yaml"
run_timed_ok "${FAST_CMD_MAX_MS}" "B1a dry-run dynamic sub-slice 2x2x1" \
	"${GCLUSTER_BIN}" job submit \
	--name dyn-subslice \
	--compute-type tpu7x-standard-4t \
	--topology 2x2x1 \
	--image "${BASE_IMAGE}" \
	--command "echo ok" \
	--dry-run-out "${DYN_2X2X1}"
assert_file_contains "${DYN_2X2X1}" "kind: JobSet" "B1a kind"
assert_file_contains "${DYN_2X2X1}" "completionMode: Indexed" "B1a Indexed"
assert_file_has_line "${DYN_2X2X1}" "parallelism: 1" "B1a parallelism"
assert_file_contains "${DYN_2X2X1}" "tpu.google.com/slice-prefix: dyn-subslice" "B1a slice-prefix"
assert_file_contains "${DYN_2X2X1}" "tpu.google.com/type: tpu7x" "B1a type"
assert_file_has_line "${DYN_2X2X1}" "tpu.google.com/topology: 2x2x1" "B1a topology"
assert_file_contains "${DYN_2X2X1}" "schedulerName: slice-scheduler" "B1a scheduler"
assert_file_contains "${DYN_2X2X1}" "containerPort: 8471" "B1a comm port"
assert_file_contains "${DYN_2X2X1}" 'google.com/tpu: "4"' "B1a tpu resource"
assert_file_not_contains "${DYN_2X2X1}" "kueue.x-k8s.io/queue-name" "B1a no kueue"
assert_file_not_contains "${DYN_2X2X1}" "tpu.google.com/slice-name" "B1a no static slice-name"

# B1b: Dynamic multi-slice 2x2x1 gang annotations.
DYN_MULTI="${WORKDIR}/dyn-multi.yaml"
run_timed_ok "${FAST_CMD_MAX_MS}" "B1b dry-run dynamic multi-slice 2x2x1" \
	"${GCLUSTER_BIN}" job submit \
	--name dyn-multi \
	--compute-type tpu7x-standard-4t \
	--topology 2x2x1 \
	--num-slices 2 \
	--image "${BASE_IMAGE}" \
	--command "echo ok" \
	--dry-run-out "${DYN_MULTI}"
assert_file_has_line "${DYN_MULTI}" "replicas: 2" "B1b replicas"
assert_file_contains "${DYN_MULTI}" 'tpu.google.com/num-slices: "2"' "B1b num-slices"
assert_file_contains "${DYN_MULTI}" "tpu.google.com/slice-group-name: dyn-multi" "B1b group-name"

# B1c: Static v5p Slice CR dry-run.
STATIC_V5P="${WORKDIR}/static-v5p.yaml"
run_timed_ok "${FAST_CMD_MAX_MS}" "B1c dry-run static v5p Slice CR" \
	"${GCLUSTER_BIN}" job submit \
	--name static-v5p \
	--compute-type v5p-16 \
	--node-constraint tpu.google.com/slice-name=mock-slice-v5p \
	--image "${BASE_IMAGE}" \
	--command "echo ok" \
	--dry-run-out "${STATIC_V5P}"
assert_file_contains "${STATIC_V5P}" "tpu.google.com/type: v5p" "B1c v5p type"
assert_file_has_line "${STATIC_V5P}" "tpu.google.com/topology: 2x2x2" "B1c v5p topology"
assert_file_has_line "${STATIC_V5P}" "parallelism: 2" "B1c v5p parallelism"
assert_file_contains "${STATIC_V5P}" "tpu.google.com/slice-name: mock-slice-v5p" "B1c v5p selector"
assert_file_not_contains "${STATIC_V5P}" "schedulerName: slice-scheduler" "B1c no slice-scheduler"

# B1d: Static v6e Slice CR dry-run.
STATIC_V6E="${WORKDIR}/static-v6e.yaml"
run_timed_ok "${FAST_CMD_MAX_MS}" "B1d dry-run static v6e Slice CR" \
	"${GCLUSTER_BIN}" job submit \
	--name static-v6e \
	--compute-type v6e-4 \
	--node-constraint tpu.google.com/slice-name=mock-slice-v6e \
	--image "${BASE_IMAGE}" \
	--command "echo ok" \
	--dry-run-out "${STATIC_V6E}"
assert_file_contains "${STATIC_V6E}" "tpu.google.com/type: v6e" "B1d v6e type"
assert_file_has_line "${STATIC_V6E}" "tpu.google.com/topology: 2x2" "B1d v6e topology"
assert_file_has_line "${STATIC_V6E}" "parallelism: 1" "B1d v6e parallelism"
assert_file_contains "${STATIC_V6E}" "tpu.google.com/slice-name: mock-slice-v6e" "B1d v6e selector"

# B2: Live dynamic TPU JobSet admission, child Job verification, list, and cancel.
run_timed_ok "${FAST_CMD_MAX_MS}" "B2 submit live dynamic TPU JobSet" \
	"${GCLUSTER_BIN}" job submit \
	--name dyn-tpu-live \
	--compute-type tpu7x-standard-4t \
	--topology 2x2x1 \
	--image "${BASE_IMAGE}" \
	--command "echo dynamic-slice"

if ! kubectl wait --for=create job/dyn-tpu-live-main-job-0 -n "${NAMESPACE}" --timeout=60s; then
	echo "FAIL [B2]: JobSet controller did not create child Job dyn-tpu-live-main-job-0." >&2
	kubectl get jobset dyn-tpu-live -n "${NAMESPACE}" -o yaml >&2 || true
	kubectl logs deployment/jobset-controller-manager -n jobset-system --tail=50 >&2 || true
	exit 1
fi
DYN_CHILD_SPEC="$(kubectl get job dyn-tpu-live-main-job-0 -n "${NAMESPACE}" \
	-o jsonpath='{.spec.completionMode}|{.spec.template.spec.schedulerName}')"
if [[ "${DYN_CHILD_SPEC}" != "Indexed|slice-scheduler" ]]; then
	echo "FAIL [B2]: unexpected dynamic child Job spec '${DYN_CHILD_SPEC}', want 'Indexed|slice-scheduler'" >&2
	exit 1
fi

run_timed_ok "${FAST_CMD_MAX_MS}" "B2 list dynamic TPU JobSet" "${GCLUSTER_BIN}" job list
assert_contains "${LAST_OUT}" "dyn-tpu-live" "B2 list contains dyn-tpu-live"

run_timed_ok "${FAST_CMD_MAX_MS}" "B2 cancel dynamic TPU JobSet" "${GCLUSTER_BIN}" job cancel dyn-tpu-live
wait_for_resource_deleted jobset dyn-tpu-live
wait_for_pods_gone "gcluster.google.com/workload=dyn-tpu-live"

# B3: Live static-slice multi-host JobSet + Crane --base-image/--build-context + await + logs + RO inspect.
BUILD_CTX="${WORKDIR}/build-ctx"
mkdir -p "${BUILD_CTX}"
cat <<'EOF' >"${BUILD_CTX}/train.py"
import os

print(f"CRANE_OK cwd={os.getcwd()} rank={os.environ.get('JOB_COMPLETION_INDEX', '')}")
EOF

echo "--> [LIVE] B3 submit static-slice multi-host JobSet with Crane local-registry build & await"
# Omit --compute-type and --topology to verify full auto-discovery from mock-slice-2x2x2.
LAST_OUT=""
"${GCLUSTER_BIN}" job submit \
	--name t2-crane-tpu \
	--node-constraint tpu.google.com/slice-name=mock-slice-2x2x2 \
	--base-image "${BASE_IMAGE}" \
	--build-context "${BUILD_CTX}" \
	--platform "linux/${ARCH}" \
	--command "python3 train.py" \
	--await-job-completion \
	--timeout 180s
assert_no_gcloud

T2_CHILD_SPEC="$(kubectl get job t2-crane-tpu-main-job-0 -n "${NAMESPACE}" \
	-o jsonpath='{.spec.completionMode}|{.spec.parallelism}|{.spec.completions}|{.spec.template.spec.containers[0].resources.limits.google\.com/tpu}')"
if [[ "${T2_CHILD_SPEC}" != "Indexed|2|2|4" ]]; then
	echo "FAIL [B3]: unexpected JobSet child Job spec '${T2_CHILD_SPEC}', want 'Indexed|2|2|4'" >&2
	exit 1
fi
assert_two_distinct_tpu_pods "gcluster.google.com/workload=t2-crane-tpu" "B3 JobSet TPU pods"

run_timed_ok "${FAST_CMD_MAX_MS}" "B3 list JobSet" "${GCLUSTER_BIN}" job list
assert_contains "${LAST_OUT}" "t2-crane-tpu" "B3 list contains t2-crane-tpu"
assert_contains "${LAST_OUT}" "Succeeded" "B3 list shows Succeeded"

run_timed_ok "${FAST_CMD_MAX_MS}" "B3 logs JobSet" "${GCLUSTER_BIN}" job logs t2-crane-tpu
assert_contains "${LAST_OUT}" "CRANE_OK cwd=/workspace rank=0" "B3 logs rank 0 in /workspace"
assert_contains "${LAST_OUT}" "CRANE_OK cwd=/workspace rank=1" "B3 logs rank 1 in /workspace"

# Read-only CWD inspect test: must fall back to $HOME/.gcluster/logs with zero Kueue/GKE errors.
INSPECT_HOME="${WORKDIR}/inspect-home"
mkdir -p "${RO_DIR}" "${INSPECT_HOME}"
chmod 555 "${RO_DIR}"
# Root ignores directory permissions (e.g. devcontainers), so only assert the fallback when the CWD is truly read-only.
RO_ENFORCED=true
if touch "${RO_DIR}/.write-probe" 2>/dev/null; then
	rm -f "${RO_DIR}/.write-probe"
	RO_ENFORCED=false
	echo "    NOTE: ${RO_DIR} is writable (running as root?); skipping the read-only fallback assertion."
fi

# shellcheck disable=SC2016 # Positional args expand inside the inner bash subshell.
run_timed_ok "${INSPECT_CMD_MAX_MS}" "B3 inspect from read-only CWD (chmod 555)" \
	bash -c 'cd "$1" && HOME="$2" "$3" job inspect -n t2-crane-tpu --show' _ \
	"${RO_DIR}" "${INSPECT_HOME}" "${GCLUSTER_BIN}"

assert_contains "${LAST_OUT}" "t2-crane-tpu" "B3 inspect contains workload"
assert_contains "${LAST_OUT}" "mock-slice-2x2x2" "B3 inspect contains static slice"
assert_contains "${LAST_OUT}" "Slice mock-slice-2x2x2" "B3 inspect slice readiness summary"
assert_no_line_matching "${LAST_OUT}" '(^|[[:space:]])Error \([0-9]+\):' "B3 inspect zero command errors"
assert_not_contains "${LAST_OUT}" "Error from server (NotFound)" "B3 inspect zero NotFound errors"
assert_no_line_matching "${LAST_OUT}" 'Description: Kueue:' "B3 inspect skips Kueue when absent"
assert_no_line_matching "${LAST_OUT}" 'Description: GKE:' "B3 inspect skips GKE infrastructure in k8s mode"

if [[ "${RO_ENFORCED}" == "true" ]] && ! compgen -G "${INSPECT_HOME}/.gcluster/logs/gcluster-inspect-*.log" >/dev/null; then
	echo "FAIL [B3]: expected fallback inspect log under ${INSPECT_HOME}/.gcluster/logs/" >&2
	exit 1
fi

run_timed_ok "${FAST_CMD_MAX_MS}" "B3 cancel JobSet" "${GCLUSTER_BIN}" job cancel t2-crane-tpu
wait_for_resource_deleted jobset t2-crane-tpu
wait_for_pods_gone "gcluster.google.com/workload=t2-crane-tpu"

# B4: Live CPU worker JobSet verifies mixed-pool isolation (schedules onto CPU worker, not TPU).
echo "--> [LIVE] B4 submit CPU worker JobSet & await"
LAST_OUT=""
"${GCLUSTER_BIN}" job submit \
	--name t2-cpu-job \
	--compute-type n2-standard-4 \
	--cpu 100m \
	--memory 128Mi \
	--image "${BASE_IMAGE}" \
	--command "echo CPU_JOB_OK" \
	--await-job-completion \
	--timeout 120s
assert_no_gcloud

CPU_JOB_SPEC="$(kubectl get job t2-cpu-job-main-job-0 -n "${NAMESPACE}" \
	-o jsonpath='{.spec.template.spec.nodeSelector.node\.kubernetes\.io/instance-type}|{.spec.template.spec.containers[0].resources.requests.cpu}|{.spec.template.spec.containers[0].resources.requests.memory}')"
if [[ "${CPU_JOB_SPEC}" != "n2-standard-4|100m|128Mi" ]]; then
	echo "FAIL [B4]: unexpected CPU JobSet child Job spec '${CPU_JOB_SPEC}', want 'n2-standard-4|100m|128Mi'" >&2
	kubectl get job t2-cpu-job-main-job-0 -n "${NAMESPACE}" -o yaml >&2
	exit 1
fi

CPU_POD_NODE="$(kubectl get pods -n "${NAMESPACE}" -l gcluster.google.com/workload=t2-cpu-job -o jsonpath='{.items[0].spec.nodeName}')"
CPU_NODE_ROLE="$(kubectl get node "${CPU_POD_NODE}" -o jsonpath='{.metadata.labels.k8s-e2e\.cluster-toolkit\.io/role}')"
if [[ "${CPU_NODE_ROLE}" != "cpu" ]]; then
	echo "FAIL [B4]: expected CPU job on role=cpu node, landed on '${CPU_POD_NODE}' (role='${CPU_NODE_ROLE}')" >&2
	exit 1
fi

run_timed_ok "${FAST_CMD_MAX_MS}" "B4 logs CPU JobSet" "${GCLUSTER_BIN}" job logs t2-cpu-job
assert_contains "${LAST_OUT}" "CPU_JOB_OK" "B4 CPU logs"

run_timed_ok "${FAST_CMD_MAX_MS}" "B4 cancel CPU JobSet" "${GCLUSTER_BIN}" job cancel t2-cpu-job
wait_for_resource_deleted jobset t2-cpu-job
wait_for_pods_gone "gcluster.google.com/workload=t2-cpu-job"

assert_no_gcloud
echo "============================================================"
echo "ALL HERMETIC KIND KUBERNETES E2E CHECKS PASSED!"
echo "============================================================"
