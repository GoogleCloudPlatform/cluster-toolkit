#!/bin/bash
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#
# Slurm batch script to run the containerized AlphaEvolve Controller on the
# dedicated controller partition (`aectrl`).
#
# Usage (from the Slurm login node):
#   sbatch /opt/alphaevolve/controller-slurm.sh <user_experiment_name> [mount_path]
# Or with environment variables:
#   sbatch --export=ALL,_USER_EXPERIMENT_NAME=slurm-exp-1 /opt/alphaevolve/controller-slurm.sh
#
# Runs the built controller OCI image under Apptainer on Rocky Linux 9, minting
# and periodically refreshing a host Slurm JWT so the containerized controller
# talks to `slurmrestd` over HTTP(S) without host Slurm CLI binaries.

#SBATCH --job-name=ae-controller
#SBATCH --partition=aectrl
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --cpus-per-task=2
#SBATCH --output=ae-controller-%j.out
#SBATCH --error=ae-controller-%j.err

set -euo pipefail

export PATH="/usr/local/bin:${PATH}"
export PYTHONUNBUFFERED=1

DEFAULT_EXPERIMENT_NAME=""
DEFAULT_MOUNT_PATH=""
if [[ -f /etc/alphaevolve/controller.env && ! -L /etc/alphaevolve/controller.env && -r /etc/alphaevolve/controller.env ]]; then
	while IFS='=' read -r k v; do
		case "${k}" in
		AE_EXPERIMENT_NAME) DEFAULT_EXPERIMENT_NAME="${v}" ;;
		AE_MOUNT_PATH) DEFAULT_MOUNT_PATH="${v}" ;;
		esac
	done </etc/alphaevolve/controller.env
fi

if [[ $# -ge 1 && -n "$1" ]]; then
	export _USER_EXPERIMENT_NAME="$1"
elif [[ -z "${_USER_EXPERIMENT_NAME:-}" && -n "${DEFAULT_EXPERIMENT_NAME}" ]]; then
	export _USER_EXPERIMENT_NAME="${DEFAULT_EXPERIMENT_NAME}"
fi
if [[ $# -ge 2 && -n "$2" ]]; then
	export _MOUNT_PATH="$2"
elif [[ -z "${_MOUNT_PATH:-}" && -n "${DEFAULT_MOUNT_PATH}" ]]; then
	export _MOUNT_PATH="${DEFAULT_MOUNT_PATH}"
fi
export _MOUNT_PATH="${_MOUNT_PATH:-/mnt/disks/share}"

if [[ ! "${_USER_EXPERIMENT_NAME:-}" =~ ^[a-z0-9][a-z0-9-]{0,62}$ ]]; then
	echo "ERROR: _USER_EXPERIMENT_NAME must match ^[a-z0-9][a-z0-9-]{0,62}$ (usage: sbatch $0 <user_experiment_name> [mount_path])." >&2
	exit 1
fi
if [[ "${_MOUNT_PATH}" != /* || "${_MOUNT_PATH}" == *".."* ]]; then
	echo "ERROR: _MOUNT_PATH must be an absolute path without '..'." >&2
	exit 1
fi

readonly SHARED_ENV_KEYS=(
	PYTHONUNBUFFERED
	_PROJECT_ID
	_REGION
	_ZONE
	_CLOUD_BUCKET_NAME
	_PROGRAMS_DIR
	_DEPLOYMENT_NAME
	_PUBSUB_TOPIC
	_PUBSUB_SUBSCRIPTION
	_REPO_NAME
	_LOCATION
	_BASE_URL
	_COLLECTION
	_ENGINE
	_ASSISTANT
	_EVALUATION_MODE
	_CONCURRENCY
	_NUM_SAMPLERS
	_POLL_INTERVAL
	_MODEL
	_MAX_PROGRAMS_GENERATED
	_MAX_PROGRAMS_EVALUATED
	_MAX_DURATION
	_IDLE_TIMEOUT
	_MAX_DURATION_SECONDS
	_DELETE_SUCCEEDED_JOBS
	_CONTROLLER_IMAGE_URI
	_EVALUATOR_IMAGE_URI
	_EVALUATOR_SIF_PATH
	_EVALUATOR_SERVICE_ACCOUNT_EMAIL
	_SLURM_PARTITION
	_SLURM_NODES
	_SLURM_NTASKS_PER_NODE
	_SLURM_CPUS_PER_TASK
	_SLURM_MEM
	_SLURM_GPUS
	_SLURM_REST_URL
	_SLURM_ALLOW_INSECURE_HTTP
	_SLURM_REST_API_VERSION
	_SLURM_USER_NAME
	_SLURM_CONTAINER_RUNTIME
)

# Record caller-supplied overrides before loading .env files so variables.env
# overrides variables-infra.env without clobbering `sbatch --export=...` values.
declare -A CALLER_ENV_SET=()
for _k in "${SHARED_ENV_KEYS[@]}" _SLURM_JWT_LIFESPAN_SECS _SLURM_JWT_REFRESH_SECS; do
	if [[ "${_k}" != "PYTHONUNBUFFERED" && -n "${!_k+x}" ]]; then
		CALLER_ENV_SET["${_k}"]=1
	fi
done
unset _k

# Parse .env files as inert KEY=VALUE pairs using an explicit allowlist instead
# of sourcing them as executable shell scripts.
load_env_file() {
	local env_path="$1"
	local key val
	local parser_pid
	exec 3< <(
		/usr/bin/python3 - "${env_path}" "${SHARED_ENV_KEYS[@]}" _SLURM_JWT_LIFESPAN_SECS _SLURM_JWT_REFRESH_SECS <<'PYEOF'
import os
import stat
import sys

path = sys.argv[1]
ALLOWED_KEYS = frozenset(sys.argv[2:])

fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
try:
  st = os.fstat(fd)
  if not stat.S_ISREG(st.st_mode):
    raise OSError(f"Not a regular file: {path}")
  with os.fdopen(fd, "rb") as f:
    fd = -1
    raw = f.read(1048577)
finally:
  if fd >= 0:
    os.close(fd)

if len(raw) > 1048576:
  raise OSError(f"Env file exceeds 1 MiB limit: {path}")

out = sys.stdout.buffer
for raw_line in raw.decode("utf-8").splitlines():
  line = raw_line.strip()
  if not line or line.startswith("#") or "=" not in line:
    continue
  if line.startswith("export "):
    line = line[len("export "):].strip()
  key, val = line.split("=", 1)
  key = key.strip()
  if key not in ALLOWED_KEYS:
    continue
  val = val.strip()
  if len(val) >= 2 and val[0] == val[-1] and val[0] in ('"', "'"):
    val = val[1:-1]
  if "\x00" in val or "\r" in val or "\n" in val:
    raise ValueError(f"Control character in {key} inside {path}")
  out.write(key.encode("ascii") + b"\x00" + val.encode("utf-8") + b"\x00")
PYEOF
	)
	parser_pid=$!
	while IFS= read -r -d '' key <&3 && IFS= read -r -d '' val <&3; do
		if [[ -z "${CALLER_ENV_SET[${key}]:-}" ]]; then
			declare -gx "${key}=${val}"
		fi
	done
	exec 3<&-
	wait "${parser_pid}"
}

if [[ -e "${_MOUNT_PATH}/config/variables-infra.env" ]]; then
	load_env_file "${_MOUNT_PATH}/config/variables-infra.env"
fi
if [[ -e "${_MOUNT_PATH}/${_USER_EXPERIMENT_NAME}/variables.env" ]]; then
	load_env_file "${_MOUNT_PATH}/${_USER_EXPERIMENT_NAME}/variables.env"
else
	echo "ERROR: Missing ${_MOUNT_PATH}/${_USER_EXPERIMENT_NAME}/variables.env" >&2
	exit 1
fi

LOGS_DIR="${_MOUNT_PATH}/${_USER_EXPERIMENT_NAME}/logs"
mkdir -p "${LOGS_DIR}" || true

if [[ -z "${_CONTROLLER_IMAGE_URI:-}" ]]; then
	echo "ERROR: _CONTROLLER_IMAGE_URI is not set in variables.env." >&2
	exit 1
fi

if ! command -v apptainer >/dev/null 2>&1; then
	echo "ERROR: apptainer was not found on PATH to run ${_CONTROLLER_IMAGE_URI}." >&2
	exit 1
fi

# Resolve slurmrestd endpoint (Cluster Toolkit v6 exposes slurmrestd on port 6842).
if [[ -z "${_SLURM_REST_URL:-}" ]]; then
	CTRL_HOST="$(scontrol show config 2>/dev/null | awk -F= '/^SlurmctldHost/{gsub(/^[ \t]+|\(.*/, "", $2); print $2; exit}' || true)"
	if [[ -z "${CTRL_HOST}" ]]; then
		echo "ERROR: _SLURM_REST_URL is unset and SlurmctldHost could not be detected via scontrol." >&2
		exit 1
	fi
	export _SLURM_REST_URL="http://${CTRL_HOST}:6842"
fi
if [[ "${_SLURM_REST_URL}" == http://* && ! "${_SLURM_REST_URL}" =~ ^http://(localhost|127\.0\.0\.1|\[::1\])(:|/|$) ]]; then
	if [[ ! "${_SLURM_ALLOW_INSECURE_HTTP:-}" =~ ^([Tt][Rr][Uu][Ee]|1|[Yy][Ee][Ss])$ ]]; then
		echo "ERROR: _SLURM_REST_URL (${_SLURM_REST_URL}) uses plaintext HTTP on a non-loopback host while _SLURM_ALLOW_INSECURE_HTTP='${_SLURM_ALLOW_INSECURE_HTTP:-false}'; configure https:// with TLS termination or set _SLURM_ALLOW_INSECURE_HTTP=true for private VPC-only slurmrestd." >&2
		exit 1
	fi
fi

export _SLURM_USER_NAME="${_SLURM_USER_NAME:-${SLURM_JOB_USER:-$(id -un)}}"
export _SLURM_CONTAINER_RUNTIME="apptainer"
export _EVALUATION_MODE="slurm"

JWT_LIFESPAN_SECS="${_SLURM_JWT_LIFESPAN_SECS:-7200}"
JWT_REFRESH_SECS="${_SLURM_JWT_REFRESH_SECS:-3600}"
if [[ ! "${JWT_LIFESPAN_SECS}" =~ ^[1-9][0-9]*$ || ! "${JWT_REFRESH_SECS}" =~ ^[1-9][0-9]*$ ]]; then
	echo "ERROR: _SLURM_JWT_LIFESPAN_SECS and _SLURM_JWT_REFRESH_SECS must be positive integers." >&2
	exit 1
fi
if ((JWT_REFRESH_SECS >= JWT_LIFESPAN_SECS)); then
	echo "ERROR: _SLURM_JWT_REFRESH_SECS (${JWT_REFRESH_SECS}) must be strictly less than _SLURM_JWT_LIFESPAN_SECS (${JWT_LIFESPAN_SECS})." >&2
	exit 1
fi

TOKEN_DIR="$(mktemp -d "${TMPDIR:-/tmp}/ae_ctrl_run.XXXXXX")"
chmod 700 "${TOKEN_DIR}"
CONTROLLER_HOME_DIR="$(mktemp -d "${TMPDIR:-/tmp}/ae_ctrl_home.XXXXXX")"
chmod 700 "${CONTROLLER_HOME_DIR}"
JWT_HOST_FILE="${TOKEN_DIR}/slurm.jwt"
ENV_FILE="${TOKEN_DIR}/controller.env"
REFRESHER_PID=""
CHILD_PID=""
_STAGE_TMP_SIF=""
APPTAINER_SCRATCH_DIR=""

cleanup_apptainer_scratch() {
	if [[ -n "${APPTAINER_SCRATCH_DIR:-}" && -d "${APPTAINER_SCRATCH_DIR}" ]]; then
		chmod -R u+rwX "${APPTAINER_SCRATCH_DIR}" 2>/dev/null || true
		rm -rf "${APPTAINER_SCRATCH_DIR}" 2>/dev/null || true
	fi
	APPTAINER_SCRATCH_DIR=""
}

cleanup() {
	if [[ -n "${REFRESHER_PID}" ]]; then
		kill "${REFRESHER_PID}" 2>/dev/null || true
		wait "${REFRESHER_PID}" 2>/dev/null || true
	fi
	[[ -n "${_STAGE_TMP_SIF:-}" ]] && rm -f "${_STAGE_TMP_SIF}"
	cleanup_apptainer_scratch
	rm -rf "${CONTROLLER_HOME_DIR}" "${TOKEN_DIR}"
}
trap cleanup EXIT

forward_signal() {
	local sig="$1"
	local exit_code=143
	if [[ "${sig}" == "INT" ]]; then
		exit_code=130
	fi
	if [[ -n "${CHILD_PID}" ]]; then
		kill -"${sig}" "${CHILD_PID}" 2>/dev/null || true
		wait "${CHILD_PID}" 2>/dev/null || true
	fi
	exit "${exit_code}"
}
trap 'forward_signal TERM' TERM
trap 'forward_signal INT' INT

mint_jwt() {
	local raw token tmp_jwt
	if ! raw="$(scontrol token "lifespan=${JWT_LIFESPAN_SECS}")"; then
		echo "ERROR: scontrol token failed." >&2
		return 1
	fi
	if [[ "${raw}" != SLURM_JWT=* ]]; then
		echo "ERROR: scontrol token returned unexpected output." >&2
		return 1
	fi
	token="${raw#SLURM_JWT=}"
	if [[ -z "${token}" ]]; then
		echo "ERROR: scontrol token returned an empty JWT." >&2
		return 1
	fi
	tmp_jwt="${TOKEN_DIR}/.slurm.jwt.tmp.${BASHPID:-$$}"
	if ! (
		umask 077
		printf '%s\n' "${token}" >"${tmp_jwt}"
	); then
		rm -f "${tmp_jwt}"
		echo "ERROR: Failed to write temporary Slurm JWT file." >&2
		return 1
	fi
	mv -f "${tmp_jwt}" "${JWT_HOST_FILE}"
}

mint_jwt

# Periodically refresh the mounted Slurm JWT so multi-hour runs (up to 24h) never expire.
(
	sleep_pid=""
	next_sleep="${JWT_REFRESH_SECS}"
	gap_secs=$(((JWT_LIFESPAN_SECS - JWT_REFRESH_SECS) / 2))
	retry_secs=$((gap_secs < 1 ? 1 : (gap_secs < 60 ? gap_secs : 60)))
	trap 'kill "${sleep_pid}" 2>/dev/null || true; exit 0' TERM INT
	while true; do
		sleep "${next_sleep}" &
		sleep_pid=$!
		wait "${sleep_pid}" || break
		if mint_jwt; then
			next_sleep="${JWT_REFRESH_SECS}"
		else
			echo "WARN: Failed to refresh Slurm JWT; retrying in ${retry_secs}s." >&2
			next_sleep="${retry_secs}"
		fi
	done
) &
REFRESHER_PID=$!

is_google_registry() {
	local uri="$1"
	local host="${uri%%/*}"
	[[ "${uri}" == *"/"* && "${host,,}" =~ ^([a-z0-9-]+-docker\.pkg\.dev|([a-z0-9-]+\.)?gcr\.io)$ ]]
}

fetch_ar_token() {
	local token=""
	token="$(/usr/bin/python3 -c '
import json, urllib.request
req = urllib.request.Request(
    "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token",
    headers={"Metadata-Flavor": "Google"},
)
with urllib.request.urlopen(req, timeout=10) as r:
    print(json.loads(r.read().decode())["access_token"])
' 2>/dev/null || true)"
	if [[ -z "${token}" ]] && command -v gcloud >/dev/null 2>&1; then
		token="$(gcloud auth print-access-token 2>/dev/null || true)"
	fi
	printf '%s' "${token}"
}

resolve_image_key() {
	local image_uri="$1"
	local token="$2"
	local scoped_token=""
	if [[ -n "${token}" ]] && is_google_registry "${image_uri}"; then
		scoped_token="${token}"
	fi
	AR_TOKEN="${scoped_token}" /usr/bin/python3 - "${image_uri}" <<'PYEOF'
import hashlib, os, sys, urllib.request
uri, token = sys.argv[1], os.environ.get("AR_TOKEN", "")
digest = ""
try:
  registry, rest = uri.split("/", 1)
  if "@sha256:" in rest:
    digest = rest.split("@sha256:", 1)[1]
  else:
    repo, tag = (rest.rsplit(":", 1) if ":" in rest else (rest, "latest"))
    url = f"https://{registry}/v2/{repo}/manifests/{tag}"
    headers = {
        "Accept": (
            "application/vnd.oci.image.index.v1+json, "
            "application/vnd.docker.distribution.manifest.list.v2+json, "
            "application/vnd.oci.image.manifest.v1+json, "
            "application/vnd.docker.distribution.manifest.v2+json"
        )
    }
    if token:
      headers["Authorization"] = f"Bearer {token}"
    req = urllib.request.Request(url, headers=headers, method="HEAD")
    with urllib.request.urlopen(req, timeout=15) as resp:
      hdr = resp.headers.get("Docker-Content-Digest", "")
      if hdr.startswith("sha256:"):
        digest = hdr.split(":", 1)[1]
except Exception as exc:
  sys.stderr.write(f"WARN: Failed to resolve image digest for {uri}; falling back to URI hash: {exc}\n")
  digest = ""
key_src = digest or uri
print(hashlib.sha256(key_src.encode("utf-8")).hexdigest()[:16])
PYEOF
}

stage_sif_image() {
	local role="$1"
	local image_uri="$2"
	local ar_token="$3"
	local -n out_sif="$4"
	local cache_dir="${HOME}/.ae_images"
	mkdir -p "${cache_dir}"
	chmod 0755 "${cache_dir}"
	local img_key sif_path tmp_sif old_sif pull_rc=0
	img_key="$(resolve_image_key "${image_uri}" "${ar_token}")"
	sif_path="${cache_dir}/${_USER_EXPERIMENT_NAME}-${role}-${img_key}.sif"
	if [[ ! -f "${sif_path}" ]]; then
		if [[ -z "${APPTAINER_SCRATCH_DIR}" && (-z "${APPTAINER_TMPDIR:-}" || -z "${APPTAINER_CACHEDIR:-}") ]]; then
			APPTAINER_SCRATCH_DIR="$(mktemp -d /var/tmp/ae_apptainer.XXXXXX)"
			chmod 700 "${APPTAINER_SCRATCH_DIR}"
			mkdir -p "${APPTAINER_SCRATCH_DIR}/tmp" "${APPTAINER_SCRATCH_DIR}/cache"
		fi
		tmp_sif="$(mktemp -u "${cache_dir}/.${_USER_EXPERIMENT_NAME}-${role}-${img_key}.sif.tmp.${HOSTNAME:-node}.XXXXXX")"
		_STAGE_TMP_SIF="${tmp_sif}"
		echo "Staging ${role} image ${image_uri} -> ${sif_path}..." >&2
		(
			export APPTAINER_TMPDIR="${APPTAINER_TMPDIR:-${APPTAINER_SCRATCH_DIR}/tmp}"
			export APPTAINER_CACHEDIR="${APPTAINER_CACHEDIR:-${APPTAINER_SCRATCH_DIR}/cache}"
			if [[ -n "${ar_token}" ]] && is_google_registry "${image_uri}"; then
				export APPTAINER_DOCKER_USERNAME="oauth2accesstoken"
				export APPTAINER_DOCKER_PASSWORD="${ar_token}"
			fi
			exec apptainer pull --force "${tmp_sif}" "docker://${image_uri}" >&2
		) &
		CHILD_PID=$!
		wait "${CHILD_PID}" || pull_rc=$?
		CHILD_PID=""
		if ((pull_rc != 0)); then
			rm -f "${tmp_sif}"
			_STAGE_TMP_SIF=""
			return "${pull_rc}"
		fi
		mv -f "${tmp_sif}" "${sif_path}" || return 1
		_STAGE_TMP_SIF=""
		# Keep previous evaluator SIFs when in-flight jobs from a prior run still
		# have active markers referencing them via _EVALUATOR_SIF_PATH.
		if [[ "${role}" != "evaluator" ]] || ! compgen -G "${_MOUNT_PATH}/${_USER_EXPERIMENT_NAME}/.ae_slurm_meta/*.json" >/dev/null; then
			for old_sif in "${cache_dir}/${_USER_EXPERIMENT_NAME}-${role}-"*.sif; do
				[[ -f "${old_sif}" && "${old_sif}" != "${sif_path}" ]] || continue
				[[ "${old_sif##*/}" =~ ^${_USER_EXPERIMENT_NAME}-${role}-[0-9a-f]{16}\.sif$ ]] || continue
				rm -f "${old_sif}"
			done
		fi
	else
		echo "Reusing cached ${role} SIF image: ${sif_path}" >&2
	fi
	# shellcheck disable=SC2034
	out_sif="${sif_path}"
}

export _SLURM_JWT_FILE="/run/alphaevolve/slurm.jwt"

write_container_env_file() {
	local k v clean
	(
		umask 077
		: >"${ENV_FILE}"
		for k in "${SHARED_ENV_KEYS[@]}" _MOUNT_PATH _USER_EXPERIMENT_NAME _SLURM_JWT_FILE; do
			v="${!k:-}"
			if [[ -n "${v}" ]]; then
				clean="${v//$'\r'/}"
				clean="${clean//$'\n'/}"
				printf '%s=%s\n' "${k}" "${clean}" >>"${ENV_FILE}"
			fi
		done
	)
}

SOURCE_DIR="${_MOUNT_PATH}/${_USER_EXPERIMENT_NAME}/source"

AR_TOKEN="$(fetch_ar_token)"
CONTROLLER_SIF_PATH=""
stage_sif_image "controller" "${_CONTROLLER_IMAGE_URI}" "${AR_TOKEN}" CONTROLLER_SIF_PATH
if [[ -n "${_EVALUATOR_IMAGE_URI:-}" && -z "${_EVALUATOR_SIF_PATH:-}" ]]; then
	stage_sif_image "evaluator" "${_EVALUATOR_IMAGE_URI}" "${AR_TOKEN}" _EVALUATOR_SIF_PATH
	export _EVALUATOR_SIF_PATH
fi
cleanup_apptainer_scratch
write_container_env_file

echo "Launching containerized AlphaEvolve controller via Apptainer (REST URL: ${_SLURM_REST_URL})..."
apptainer exec --cleanenv --no-home \
	--env HOME=/run/alphaevolve-home \
	--env MPLCONFIGDIR=/run/alphaevolve-home \
	--env-file "${ENV_FILE}" \
	--bind "${_MOUNT_PATH}:${_MOUNT_PATH}" \
	--bind "${CONTROLLER_HOME_DIR}:/run/alphaevolve-home:rw" \
	--bind "${TOKEN_DIR}:/run/alphaevolve:ro" \
	"${CONTROLLER_SIF_PATH}" \
	/opt/venv/bin/python -m alpha_evolve.runner --mode controller "${SOURCE_DIR}" &
CHILD_PID=$!
wait "${CHILD_PID}"
