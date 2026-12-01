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
if [ -f "$JOB_FILE" ]; then
	ACCUMULATED_EXCLUDE_ZONES=$(python3 "${SCRIPT_DIR}/update_job_exclude_zones.py" --extract --file "$JOB_FILE" 2>/dev/null || true)
	ACCUMULATED_LUSTRE_EXCLUDE_ZONES=$(python3 "${SCRIPT_DIR}/update_job_exclude_zones.py" --extract --file "$JOB_FILE" --env-var LUSTRE_EXCLUDE_ZONES 2>/dev/null || true)
fi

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

	# Dynamically extract the failed zone from the job logs if failure was due to capacity exhaustion.
	# Route Managed Lustre resource exhaustion to LUSTRE_EXCLUDE_ZONES so a working compute ZONE is preserved.
	FAILED_LUSTRE_ZONE=""
	LUSTRE_BLOCK=$(awk '
	function emit(b, lb) {
		lb = tolower(b)
		if (lb ~ /with[ \t]+.*google_lustre_instance/ && lb ~ /(zone_resource_pool_exhausted|resource[_ ]?exhausted|not enough resources|resource pool is currently exhausted|stockout)/) {
			print b
		}
	}
	/^[ \t]*(│[ \t]*)?(Error|Warning):/ {
		if (block != "") emit(block)
		block = $0
		next
	}
	/^[ \t]*╵[ \t]*$/ {
		if (block != "") {
			emit(block)
			block = ""
		}
		next
	}
	block != "" {
		block = block "\n" $0
	}
	END {
		if (block != "") emit(block)
	}
	' "$JOB_LOGS" || true)
	if [ -n "$LUSTRE_BLOCK" ]; then
		FAILED_LUSTRE_ZONE=$(echo "$LUSTRE_BLOCK" | sed -n 's/.*resource exhausted: not enough resources available to fulfill the request in \([a-z0-9-]*\).*/\1/p' | tail -n 1 || true)
		if [ -z "$FAILED_LUSTRE_ZONE" ]; then
			FAILED_LUSTRE_ZONE=$(sed -n 's/.*LUSTRE_ZONE: \([a-z0-9-]*\).*/\1/p' "$JOB_LOGS" | tail -n 1 || true)
		fi
	fi

	if [ -n "$FAILED_LUSTRE_ZONE" ] && [ -f "$JOB_FILE" ]; then
		echo "INFO: Detected Managed Lustre capacity/resource exhaustion in zone: ${FAILED_LUSTRE_ZONE}"
		if [ -z "$ACCUMULATED_LUSTRE_EXCLUDE_ZONES" ]; then
			ACCUMULATED_LUSTRE_EXCLUDE_ZONES="${FAILED_LUSTRE_ZONE}"
		elif [[ ! " ${ACCUMULATED_LUSTRE_EXCLUDE_ZONES} " == *" ${FAILED_LUSTRE_ZONE} "* ]]; then
			ACCUMULATED_LUSTRE_EXCLUDE_ZONES="${ACCUMULATED_LUSTRE_EXCLUDE_ZONES} ${FAILED_LUSTRE_ZONE}"
		fi

		echo "INFO: Injecting LUSTRE_EXCLUDE_ZONES='${ACCUMULATED_LUSTRE_EXCLUDE_ZONES}' into ${JOB_FILE} for attempt $((ATTEMPT + 1))..."
		python3 "${SCRIPT_DIR}/update_job_exclude_zones.py" --inject --file "$JOB_FILE" --zones "$ACCUMULATED_LUSTRE_EXCLUDE_ZONES" --env-var LUSTRE_EXCLUDE_ZONES
	else
		IS_LUSTRE_ONLY=""
		if [ -f "$JOB_FILE" ]; then
			IS_LUSTRE_ONLY=$(python3 "${SCRIPT_DIR}/update_job_exclude_zones.py" --extract --file "$JOB_FILE" --env-var LUSTRE_ONLY 2>/dev/null || true)
		fi
		if [ "$IS_LUSTRE_ONLY" != "true" ]; then
			FAILED_ZONE=$(sed -n 's/.*resource exhausted: not enough resources available to fulfill the request in \([a-z0-9-]*\).*/\1/p' "$JOB_LOGS" | tail -n 1 || true)
			if [ -z "$FAILED_ZONE" ]; then
				# Only fall back to deployed zone if the logs confirm a VM/TPU/NetApp capacity or stockout error
				if grep -q -i -E "ZONE_RESOURCE_POOL_EXHAUSTED|does not have enough resources available|not enough resources available|resource[_ ]?exhausted|resource pool is currently exhausted|stockout" "$JOB_LOGS"; then
					FAILED_ZONE=$(sed -n 's/.*Deploying in ZONE: \([a-z0-9-]*\).*/\1/p' "$JOB_LOGS" | tail -n 1 || true)
				fi
			fi

			if [ -n "$FAILED_ZONE" ] && [ -f "$JOB_FILE" ]; then
				echo "INFO: Detected capacity/resource exhaustion in zone: ${FAILED_ZONE}"
				if [ -z "$ACCUMULATED_EXCLUDE_ZONES" ]; then
					ACCUMULATED_EXCLUDE_ZONES="${FAILED_ZONE}"
				elif [[ ! " ${ACCUMULATED_EXCLUDE_ZONES} " == *" ${FAILED_ZONE} "* ]]; then
					ACCUMULATED_EXCLUDE_ZONES="${ACCUMULATED_EXCLUDE_ZONES} ${FAILED_ZONE}"
				fi

				echo "INFO: Injecting EXCLUDE_ZONES='${ACCUMULATED_EXCLUDE_ZONES}' into ${JOB_FILE} for attempt $((ATTEMPT + 1))..."
				python3 "${SCRIPT_DIR}/update_job_exclude_zones.py" --inject --file "$JOB_FILE" --zones "$ACCUMULATED_EXCLUDE_ZONES"
			fi
		fi
	fi

	sleep "$RETRY_DELAY"
	ATTEMPT=$((ATTEMPT + 1))
done
