#!/bin/bash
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

set -eo pipefail

TEST_NAME=$1
BUILD_ID=$2

if [ -z "$TEST_NAME" ]; then
	echo "Usage: $0 <test-name>" >&2
	exit 1
fi

gcloud container clusters get-credentials test-kueue-cluster --region=us-central1
BUILD_ID_SHORT=$(echo "$BUILD_ID" | cut -c1-6)

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
JOB_FILE="${JOB_FILE:-/workspace/job.yaml}"
JOB_LOGS="${JOB_LOGS:-/workspace/job_logs.txt}"
mkdir -p "$(dirname "$JOB_LOGS")"

# Read the actual job name from the manifest to handle cases where tests use abbreviated names.
# Strip any YAML quotes and suppress errors if the file doesn't exist yet.
JOB_NAME=""
if [ -f "$JOB_FILE" ]; then
	JOB_NAME=$(grep -m 1 -E '^ *name:' "$JOB_FILE" | awk '{print $2}' | tr -d '"' | tr -d "'")
fi

if [ -z "$JOB_NAME" ]; then
	# Fallback if grep fails or file is missing
	JOB_NAME="${TEST_NAME}-${BUILD_ID_SHORT}"
fi

# Cloud Build trap: If the Cloud Build step itself receives a cancellation signal,
# delete the GKE job so the pod receives a SIGTERM and performs infrastructure cleanup.
cleanup_cb() {
	echo ""
	echo "=========================================================================="
	echo "PIPELINE CANCELLED: The Cloud Build step received a termination signal."
	echo "Deleting GKE Kueue Job ($JOB_NAME) to force the Pod to clean itself up!"
	echo "=========================================================================="
	kubectl delete job "$JOB_NAME" -n default --wait=false || true
	exit 1
}
trap cleanup_cb SIGTERM SIGINT

MAX_RETRIES="${MAX_RETRIES:-3}"
RETRY_DELAY="${RETRY_DELAY:-300}"
ATTEMPT=1
ACCUMULATED_EXCLUDE_ZONES=""
ACCUMULATED_LUSTRE_EXCLUDE_ZONES=""
IS_LUSTRE_ONLY=""
if [ -f "$JOB_FILE" ]; then
	ACCUMULATED_EXCLUDE_ZONES=$(python3 "${SCRIPT_DIR}/update_job_exclude_zones.py" --extract --file "$JOB_FILE" 2>/dev/null || true)
	ACCUMULATED_LUSTRE_EXCLUDE_ZONES=$(python3 "${SCRIPT_DIR}/update_job_exclude_zones.py" --extract --file "$JOB_FILE" --env-var LUSTRE_EXCLUDE_ZONES 2>/dev/null || true)
	IS_LUSTRE_ONLY=$(python3 "${SCRIPT_DIR}/update_job_exclude_zones.py" --extract --file "$JOB_FILE" --env-var LUSTRE_ONLY 2>/dev/null || true)
fi

ZONE_REGEX="[a-z]+-[a-z0-9]+-[a-z][a-z0-9]*"
CAPACITY_PATTERN="ZONE_RESOURCE_POOL_EXHAUSTED|does not have enough resources available|not enough resources available|resource[_ ]?exhausted|resource pool is currently exhausted|stockout"

append_exclude_zone() {
	local current=$1
	local zone_to_add=$2
	if [ -z "$current" ]; then
		echo "$zone_to_add"
	elif [[ ! " ${current} " == *" ${zone_to_add} "* ]]; then
		echo "${current} ${zone_to_add}"
	else
		echo "$current"
	fi
}

inject_exclude_zones_into_job() {
	local target_env_var=$1
	local zones_val=$2
	echo "INFO: Injecting ${target_env_var}='${zones_val}' into ${JOB_FILE} for attempt $((ATTEMPT + 1))..."
	if [ "$target_env_var" = "EXCLUDE_ZONES" ]; then
		python3 "${SCRIPT_DIR}/update_job_exclude_zones.py" --inject --file "$JOB_FILE" --zones "$zones_val"
	else
		python3 "${SCRIPT_DIR}/update_job_exclude_zones.py" --inject --file "$JOB_FILE" --zones "$zones_val" --env-var "$target_env_var"
	fi
}

parse_capacity_logs() {
	local mode=$1
	awk -v mode="$mode" '
	BEGIN {
		cap_re = "(zone_resource_pool_exhausted|does not have enough resources available|not enough resources|resource[_ ]?exhausted|resource pool is currently exhausted|stockout)"
	}
	function flush_block(b, lb, is_lustre) {
		if (b == "") return
		lb = tolower(b)
		is_lustre = (lb ~ /with[ \t]+[^\n]*google_lustre_instance/)
		if (mode == "lustre") {
			if (is_lustre && lb ~ cap_re) print b
		} else {
			if (!is_lustre) print b
		}
	}
	{
		gsub(/\r/, "")
		gsub(/\033\[[0-9;]*[A-Za-z]/, "")
		sub(/^[ \t]*[0-9]+-[0-9]+-[0-9]+T[0-9]+:[0-9]+:[0-9]+(\.[0-9]+)?Z:?[ \t]*/, "")
	}
	/^[ \t]*(│[ \t]*)?Error:/ {
		flush_block(block)
		block = $0
		next
	}
	/^[ \t]*(│[ \t]*)?Warning:/ || /^[ \t]*(╵|╷)[ \t]*$/ {
		flush_block(block)
		block = ""
		next
	}
	block != "" {
		block = block "\n" $0
		next
	}
	mode == "non_lustre" {
		print $0
	}
	END {
		flush_block(block)
	}
	' "$JOB_LOGS" || true
}

while true; do
	echo "=== ATTEMPT $ATTEMPT: Submitting Kueue Job ==="

	SUBMIT_RETRIES=3
	SUBMIT_ATTEMPT=1

	while true; do
		echo "Executing job submission (attempt ${SUBMIT_ATTEMPT}/${SUBMIT_RETRIES})..."

		if kubectl apply -f "$JOB_FILE"; then
			break
		fi

		if ((SUBMIT_ATTEMPT >= SUBMIT_RETRIES)); then
			echo "ERROR: Failed to apply job manifest after ${SUBMIT_RETRIES} attempts." >&2
			exit 1
		fi

		echo "WARNING: kubectl apply failed. Retrying in 5s..." >&2
		sleep 5
		SUBMIT_ATTEMPT=$((SUBMIT_ATTEMPT + 1))
	done

	set +e
	(
		bash "${SCRIPT_DIR}/monitor_kueue_job.sh" \
			test-kueue-cluster \
			us-central1 \
			"$JOB_NAME" \
			default | tee "$JOB_LOGS"
		exit "${PIPESTATUS[0]}"
	) &
	MONITOR_PID=$!
	wait $MONITOR_PID
	EXIT_CODE=$?
	set -e

	if [ $EXIT_CODE -eq 0 ]; then
		echo "Job succeeded!"
		break
	fi

	# Check if the failure was specifically due to a lack of GCP zone capacity.
	# If so, retry. If it's a real error (like a terraform syntax error), fail immediately.
	if bash "${SCRIPT_DIR}/check_retriable_error.sh" "$JOB_LOGS"; then
		echo "WARNING: Retriable error detected. Kueue Job has already been deleted. Retrying in $RETRY_DELAY seconds..."
	else
		echo "ERROR: Test failed due to an actual error (not zone capacity). Failing pipeline." >&2
		exit 1
	fi

	if [ "$ATTEMPT" -ge "$MAX_RETRIES" ]; then
		echo "ERROR: Job failed to find zone capacity after $MAX_RETRIES attempts." >&2
		exit 1
	fi

	# Dynamically extract failed zones from the job logs if failure was due to capacity exhaustion.
	# Route Managed Lustre resource exhaustion to LUSTRE_EXCLUDE_ZONES and compute exhaustion to EXCLUDE_ZONES independently.
	FAILED_LUSTRE_ZONE=""
	LUSTRE_BLOCK=$(parse_capacity_logs "lustre")
	if [ -n "$LUSTRE_BLOCK" ]; then
		FAILED_LUSTRE_ZONE=$(echo "$LUSTRE_BLOCK" | tr '[:upper:]' '[:lower:]' | sed -n -E "s/.*resource[_ ]?exhausted: not enough resources available to fulfill the request in (${ZONE_REGEX}).*/\1/p" | tail -n 1 || true)
		if [ -z "$FAILED_LUSTRE_ZONE" ]; then
			FAILED_LUSTRE_ZONE=$(sed -n -E "s/.*LUSTRE_ZONE: (${ZONE_REGEX}).*/\1/p" "$JOB_LOGS" | tail -n 1 || true)
		fi
	fi

	if [ -n "$FAILED_LUSTRE_ZONE" ] && [ -f "$JOB_FILE" ]; then
		echo "INFO: Detected Managed Lustre capacity/resource exhaustion in zone: ${FAILED_LUSTRE_ZONE}"
		ACCUMULATED_LUSTRE_EXCLUDE_ZONES=$(append_exclude_zone "$ACCUMULATED_LUSTRE_EXCLUDE_ZONES" "$FAILED_LUSTRE_ZONE")
		inject_exclude_zones_into_job "LUSTRE_EXCLUDE_ZONES" "$ACCUMULATED_LUSTRE_EXCLUDE_ZONES"
	fi

	if [ "$IS_LUSTRE_ONLY" != "true" ]; then
		NON_LUSTRE_LOGS=$(parse_capacity_logs "non_lustre")
		FAILED_ZONE=$(echo "$NON_LUSTRE_LOGS" | tr '[:upper:]' '[:lower:]' | sed -n -E "s/.*resource[_ ]?exhausted: not enough resources available to fulfill the request in (${ZONE_REGEX}).*/\1/p" | tail -n 1 || true)
		if [ -z "$FAILED_ZONE" ]; then
			# Only fall back to deployed zone if non-Lustre logs confirm a VM/TPU/Filestore/NetApp capacity or stockout error.
			if echo "$NON_LUSTRE_LOGS" | grep -i -E "$CAPACITY_PATTERN" >/dev/null; then
				FAILED_ZONE=$(sed -n -E "s/.*Deploying in ZONE: (${ZONE_REGEX}).*/\1/p" "$JOB_LOGS" | tail -n 1 || true)
			fi
		fi

		if [ -n "$FAILED_ZONE" ] && [ -f "$JOB_FILE" ]; then
			echo "INFO: Detected capacity/resource exhaustion in zone: ${FAILED_ZONE}"
			ACCUMULATED_EXCLUDE_ZONES=$(append_exclude_zone "$ACCUMULATED_EXCLUDE_ZONES" "$FAILED_ZONE")
			inject_exclude_zones_into_job "EXCLUDE_ZONES" "$ACCUMULATED_EXCLUDE_ZONES"
		fi
	fi

	sleep "$RETRY_DELAY"
	ATTEMPT=$((ATTEMPT + 1))
done
