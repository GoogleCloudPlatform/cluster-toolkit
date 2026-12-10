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

if [[ -z "${INSTANCE_NAME}" ]]; then
	echo "INSTANCE_NAME is unset... exiting"
	exit 0
fi
if [[ -z "${ZONE}" ]]; then
	echo "ZONE is unset"
	exit 1
fi
if [[ -z "${PROJECT_ID}" ]]; then
	echo "PROJECT_ID is unset"
	exit 1
fi
if [[ -z "${TIMEOUT}" ]]; then
	echo "TIMEOUT is unset"
	exit 1
fi

if [[ -n "${GCLOUD_PATH}" ]]; then
	export PATH="$GCLOUD_PATH:$PATH"
fi

echo "Waiting for startup: instance_name='${INSTANCE_NAME}', zone='${ZONE}', project_id='${PROJECT_ID}', timeout_seconds='${TIMEOUT}'"

# Wrapper around grep that swallows the error status code 1
c1grep() { grep "$@" || test $? = 1; }

now=$(date +%s)

# If VM was created more than 30 days ago, serial port logs may no longer exist.
# Exit without errors if the instance is older than 30 days.
logsExpiryDays=30
createdTimestampIso=$(gcloud compute instances describe "${INSTANCE_NAME}" --project "${PROJECT_ID}" --zone "${ZONE}" --format "value(creationTimestamp)")
earliestAllowedCreatedTimestamp=$(date -d "${createdTimestampIso} +${logsExpiryDays} day" +%s)
if [[ "$earliestAllowedCreatedTimestamp" -lt "$now" ]]; then
	echo "Instance was created more than 30 days ago - serial port 1 logs are likely expired... exiting"
	exit 0
fi

deadline=$((now + TIMEOUT))
error_file=$(mktemp)
trap 'rm -f "${error_file}"' EXIT
fetch_cmd="gcloud compute instances get-serial-port-output ${INSTANCE_NAME} --port 1 --zone ${ZONE} --project ${PROJECT_ID}"
# Match string for all finish types of the old guest agent and successful
# finishes on the new guest agent
FINISH_LINE="startup-script exit status"

FAILURE_MARKERS=(
	"Script \"startup-script\" failed with error:"
	"Script \"startup-script-url\" failed with error:"
	"google-startup-scripts.service: Failed"
	"Failed to start google-startup-scripts.service"
	"Failed google-startup-scripts.service"
)

# Maps "<literal serial-console substring>|<reason>" in priority order.
# Covers legacy guest-agent messages, systemd unit messages (with or without
# description), and the Go metadata script runner completion log.
SUCCESS_MARKERS=(
	"google-startup-scripts.service: Succeeded.|startup script succeeded line detected"
	"Finished Google Compute Engine Startup Scripts.|startup script finished line detected"
	"Finished google-startup-scripts.service - Google Compute Engine Startup Scripts.|startup script service finished line detected"
	"Finished google-startup-scripts.service|startup script service finished line detected"
	"Finished running startup scripts|startup script runner finished line detected"
)

GREP_FILTER_ARGS=(-e "${FINISH_LINE}")
for marker in "${FAILURE_MARKERS[@]}"; do
	GREP_FILTER_ARGS+=(-e "${marker}")
done
for entry in "${SUCCESS_MARKERS[@]}"; do
	GREP_FILTER_ARGS+=(-e "${entry%%|*}")
done

NON_FATAL_ERRORS=(
	"Internal error"
	"SERIAL_PORT_OUTPUT_IN_PROGRESS"
)

until [[ "${now}" -gt "${deadline}" ]]; do
	ser_log=$(
		set -o pipefail
		# Strip NUL bytes, ANSI CSI color codes, and CR emitted on serial consoles.
		${fetch_cmd} 2>"${error_file}" |
			LC_ALL=C tr -d '\000' |
			LC_ALL=C sed -E $'s/\x1b\\[[0-9;?]*[[:alpha:]]//g; s/\r//g' |
			c1grep -aF "${GREP_FILTER_ARGS[@]}"
	) || {
		err=$(cat "${error_file}")
		echo "$err"
		fatal_error="true"
		for e in "${NON_FATAL_ERRORS[@]}"; do
			if [[ $err = *"$e"* ]]; then
				fatal_error="false"
				break
			fi
		done

		if [[ $fatal_error = "true" ]]; then
			exit 1
		fi
	}
	if [[ -n "${ser_log}" ]]; then break; fi
	sleep 15
	now=$(date +%s)
done

# This line checks for an exit code - the assumption is that there is a number
# at the end of the line and it is an exit code.
# Modified to correctly extract the last numeric exit status from the relevant log line.
LAST_EXIT_STATUS=$(grep -oP 'Script "startup-script(?:-url)?" failed with error: exit status \K[0-9]+' <<<"${ser_log}" | tail -n 1 || true)
if [[ -z "${LAST_EXIT_STATUS}" ]]; then
	LAST_EXIT_STATUS=$(grep -oP "(?<=startup-script exit status )[0-9]+" <<<"${ser_log}" | tail -n 1 || true)
fi

# This specific text is monitored for in tests, do not change.
INSPECT_OUTPUT_TEXT="To inspect the startup script output, please run:"

report_startup_error() {
	echo "startup-script finished with errors, ${INSPECT_OUTPUT_TEXT}"
	echo "${fetch_cmd}"
	exit 1
}

# --- Prioritize explicit failure from the script or systemd unit ---
if [[ -n "${LAST_EXIT_STATUS}" && "${LAST_EXIT_STATUS}" != "0" ]]; then
	report_startup_error
fi
for marker in "${FAILURE_MARKERS[@]}"; do
	if grep -qF -- "${marker}" <<<"${ser_log}"; then
		report_startup_error
	fi
done

# --- Then explicit success from the script itself ---
if [[ "${LAST_EXIT_STATUS}" == "0" ]]; then
	echo "startup-script finished successfully"
	exit 0
fi

for entry in "${SUCCESS_MARKERS[@]}"; do
	pattern="${entry%%|*}"
	reason="${entry#*|}"
	if grep -qF -- "${pattern}" <<<"${ser_log}"; then
		echo "startup-script finished successfully (${reason})"
		exit 0
	fi
done

# --- If we reached deadline, it's a timeout ---
if [[ "${now}" -ge "${deadline}" ]]; then
	echo "startup-script timed out after ${TIMEOUT} seconds"
	echo "${INSPECT_OUTPUT_TEXT}"
	echo "${fetch_cmd}"
	exit 1
fi

# --- All other cases are considered failure or invalid state ---
echo "Invalid or undetermined startup script status. Last detected exit status: '${LAST_EXIT_STATUS}'"
echo "${INSPECT_OUTPUT_TEXT}"
echo "${fetch_cmd}"
exit "${LAST_EXIT_STATUS:-1}"
