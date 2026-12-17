#!/bin/bash
# Copyright 2026 "Google LLC"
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

BUILD_ID_SHORT="${BUILD_ID:0:6}"
if [[ "${LUSTRE_ONLY:-false}" == "true" ]]; then
	PROVISIONING_MODEL="${PROVISIONING_MODEL:-}"
else
	PROVISIONING_MODEL="SPOT"
fi
TERMINATION_ACTION="DELETE"
FULL_INSTANCE_PREFIX="${INSTANCE_PREFIX:-}-${BUILD_ID_SHORT}-"
MIN_NODES="${MIN_NODES:-2}" # Define minimum number of nodes required

generate_instance_names() {
	local prefix=$1
	local num=$2
	for i in $(seq -w 01 "$num"); do
		echo "${prefix}${i}"
	done
}

cleanup_vm_instances() {
	local project=$1
	local zone=$2
	local prefix=$3

	local instance_list_output
	if ! instance_list_output=$(gcloud compute instances list --project="${project}" --zones="${zone}" \
		--filter="name ~ ^${prefix}" --format='value(name)'); then
		echo "ERROR: Failed to list instances from gcloud: ${instance_list_output}" >&2
	elif [[ -n "${instance_list_output}" ]]; then
		local INSTANCES_TO_DELETE_ARRAY=()
		readarray -t INSTANCES_TO_DELETE_ARRAY <<<"${instance_list_output}"
		if ! DELETE_OUTPUT=$(gcloud compute instances delete "${INSTANCES_TO_DELETE_ARRAY[@]}" \
			--project="${project}" \
			--zone="${zone}" \
			--quiet \
			--delete-disks=all 2>&1); then
			echo "ERROR IN DELETING RESOURCE: ${DELETE_OUTPUT}" >&2
		fi
	fi
}

cleanup_tpu_nodes() {
	local project=$1
	local zone=$2
	# Shift out project and zone
	shift 2
	local tpu_names=("$@")

	if [[ "${#tpu_names[@]}" -eq 0 ]]; then
		return
	fi

	for tpu_name in "${tpu_names[@]}"; do
		if ! DELETE_OUTPUT=$(gcloud compute tpus tpu-vm delete "${tpu_name}" --project="${project}" --zone="${zone}" --quiet 2>&1); then
			echo "ERROR IN DELETING TPU RESOURCE ${tpu_name}: ${DELETE_OUTPUT}" >&2
		fi
	done
}

is_capacity_error_output() {
	printf '%s\n' "$1" | grep -i -E -- "RESOURCE[_ ]?EXHAUSTED|INSUFFICIENT_CAPACITY|ZONE_RESOURCE_POOL_EXHAUSTED|does not have enough resources available|not enough resources|resource pool is currently exhausted|stockout" >/dev/null
}

check_tpu_capacity() {
	local zone=$1
	local provisioning_model=$2
	local success=false

	# --- TPU Capacity Check ---
	for i in $(seq 1 "${NUM_NODES}"); do
		local tpu_name
		tpu_name="${FULL_INSTANCE_PREFIX}$(printf "%02d" "$i")"
		local gcloud_tpu_cmd=(
			gcloud compute tpus tpu-vm create "${tpu_name}"
			--project="${PROJECT_ID}"
			--zone="${zone}"
			--accelerator-type="${ACCELERATOR_TYPE}"
			--version="${TPU_RUNTIME_VERSION}"
			--quiet
		)
		if [[ "${provisioning_model}" == "SPOT" ]]; then
			gcloud_tpu_cmd+=(--spot)
		fi

		if ! tpu_create_output=$("${gcloud_tpu_cmd[@]}" 2>&1); then
			if is_capacity_error_output "${tpu_create_output}"; then
				echo "INFO: Insufficient TPU capacity in ${zone} (${provisioning_model})."
			else
				echo "ERROR: Unexpected error during TPU create in ${zone} (${provisioning_model}): ${tpu_create_output}" >&2
			fi
		fi
	done

	local created_tpu_names=()
	local tpu_created_count=0
	if tpu_list_output=$(gcloud compute tpus tpu-vm list --project="${PROJECT_ID}" --zone="${zone}" \
		--filter="name ~ ${FULL_INSTANCE_PREFIX}" --format='value(name)' 2>/dev/null); then
		if [[ -n "${tpu_list_output}" ]]; then
			readarray -t created_tpu_names <<<"${tpu_list_output}"
			tpu_created_count=${#created_tpu_names[@]}
			echo "INFO: Found ${tpu_created_count} TPU nodes: ${created_tpu_names[*]}"
		else
			echo "INFO: No matching TPU nodes found in ${zone} via list."
		fi
	else
		echo "ERROR: Failed to list TPU nodes in ${zone}: ${tpu_list_output}" >&2
	fi

	if [[ "${tpu_created_count}" -ge 1 ]]; then
		success=true
	fi

	cleanup_tpu_nodes "${PROJECT_ID}" "${zone}" "${created_tpu_names[@]}"
	[[ "${success}" == "true" ]]
}

check_vm_capacity() {
	local zone=$1
	local provisioning_model=$2
	local success=false

	readarray -t instance_names_array < <(generate_instance_names "${FULL_INSTANCE_PREFIX}" "${NUM_NODES}")
	local instance_names_str
	instance_names_str=$(
		IFS=,
		echo "${instance_names_array[*]}"
	)

	local gcloud_cmd=(
		gcloud compute instances bulk create
		--predefined-names="${instance_names_str}"
		--project="${PROJECT_ID}"
		--zone="${zone}"
		--machine-type="${MACHINE_TYPE}"
		--provisioning-model="${provisioning_model}"
		--no-address
		--quiet
		--min-count="${MIN_NODES}"
	)

	if [[ "${MACHINE_TYPE}" =~ ^(t2a|c4a)- ]]; then
		gcloud_cmd+=(--image-family="debian-12-arm64" --image-project="debian-cloud")
	fi

	if [[ "${provisioning_model}" == "SPOT" ]]; then
		gcloud_cmd+=(--instance-termination-action="${TERMINATION_ACTION}")
	else
		gcloud_cmd+=(--on-host-maintenance="TERMINATE")
	fi

	echo "INFO: Attempting to bulk create ${NUM_NODES} VMs in ${zone} (Model: ${provisioning_model})..."
	if create_output=$("${gcloud_cmd[@]}" 2>&1); then
		if instance_list_output=$(gcloud compute instances list --project="${PROJECT_ID}" --zones="${zone}" \
			--filter="name ~ ^${FULL_INSTANCE_PREFIX}" --format='value(name)'); then
			if [[ -n "${instance_list_output}" ]]; then
				readarray -t created_instances < <(echo "${instance_list_output}")
				local num_created=${#created_instances[@]}
				cleanup_vm_instances "${PROJECT_ID}" "${zone}" "${FULL_INSTANCE_PREFIX}"

				if [[ "${num_created}" -ge "${MIN_NODES}" ]]; then
					echo "INFO: Found sufficient VM capacity in ${zone}."
					success=true
				else
					echo "ERROR: Bulk create & list succeeded in ${zone}, but only ${num_created} instances found, less than min_count ${MIN_NODES}." >&2
				fi
			else
				echo "ERROR: Bulk create command apparently succeeded in ${zone}, but LIST command found no instances with the prefix." >&2
				cleanup_vm_instances "${PROJECT_ID}" "${zone}" "${FULL_INSTANCE_PREFIX}"
			fi
		else
			echo "ERROR: Bulk create command succeeded in ${zone}, but the command to list instances failed." >&2
			cleanup_vm_instances "${PROJECT_ID}" "${zone}" "${FULL_INSTANCE_PREFIX}"
		fi
	else
		if is_capacity_error_output "${create_output}"; then
			echo "INFO: Insufficient VM capacity for bulk create in ${zone} (Model: ${provisioning_model})."
		else
			echo "ERROR: Unexpected error during bulk create in ${zone}: ${create_output}" >&2
		fi
		cleanup_vm_instances "${PROJECT_ID}" "${zone}" "${FULL_INSTANCE_PREFIX}"
	fi

	[[ "${success}" == "true" ]]
}

declare -A FILESTORE_QUOTA_CACHE
check_filestore_quota() {
	local region=$1
	local required_capacity=${REQUIRED_FILESTORE_GB:-0}
	local tier=${REQUIRED_FILESTORE_TIER:-"BASIC_SSD"} # Default to BASIC_SSD if not specified
	tier="${tier^^}"

	if [[ "$required_capacity" -le 0 ]]; then
		return 0
	fi

	if [[ -n "${FILESTORE_QUOTA_CACHE[$region]:-}" ]]; then
		return "${FILESTORE_QUOTA_CACHE[$region]}"
	fi

	local quota_id
	case "${tier}" in
	"BASIC_HDD" | "STANDARD")
		quota_id="StandardStorageGbPerRegion"
		tier="BASIC_HDD"
		;;
	"BASIC_SSD" | "PREMIUM")
		quota_id="PremiumStorageGbPerRegion"
		tier="BASIC_SSD"
		;;
	"HIGH_SCALE_SSD")
		quota_id="HighScaleSSDStorageGibPerRegion"
		;;
	"ENTERPRISE")
		quota_id="EnterpriseStorageGibPerRegion"
		;;
	*)
		echo "WARN: Unknown Filestore tier '${tier}'. Falling back to PremiumStorageGbPerRegion."
		quota_id="PremiumStorageGbPerRegion"
		tier="BASIC_SSD"
		;;
	esac

	local limit
	limit=$(gcloud beta quotas info list --service=file.googleapis.com --project="${PROJECT_ID}" \
		--filter="quotaId=${quota_id}" --format="json" 2>/dev/null |
		jq -r --arg region "$region" '[.[].dimensionsInfos[]? | select(((.applicableLocations? // []) | index($region)) or (.dimensions?.region? // "") == $region) | (.details?.value? // "0") | tonumber] | max' 2>/dev/null)

	if [[ "${limit}" == "-1" ]]; then
		FILESTORE_QUOTA_CACHE[$region]=0
		return 0
	fi

	if [[ -z "$limit" || "$limit" == "null" ]]; then
		echo "WARN: Could not fetch Filestore quota limit (${quota_id}) for $region. Failing-open and assuming capacity exists."
		FILESTORE_QUOTA_CACHE[$region]=0
		return 0
	fi

	if [[ "$limit" == "0" ]]; then
		echo "INFO: Filestore quota limit (${quota_id}) for $region is explicitly 0. Skipping zone."
		FILESTORE_QUOTA_CACHE[$region]=1
		return 1
	fi

	local usage
	usage=$(gcloud filestore instances list --project="${PROJECT_ID}" --format="json" 2>/dev/null |
		jq -r --arg region "$region" --arg tier "$tier" '[.[]? | select((.name | split("/")[3]) as $loc | $loc == $region or ($loc | startswith($region + "-"))) | select(.tier == $tier) | .fileShares[]?.capacityGb | select(. != null) | tonumber] | add // 0' 2>/dev/null)

	if ! limit=$(printf "%.0f" "${limit}" 2>/dev/null); then limit=0; fi
	if ! usage=$(printf "%.0f" "${usage}" 2>/dev/null); then usage=0; fi

	if [[ ! "${limit}" =~ ^[0-9]+$ ]]; then limit=0; fi
	if [[ ! "${usage}" =~ ^[0-9]+$ ]]; then usage=0; fi

	local remaining=$((limit - usage))
	if [[ "$remaining" -ge "$required_capacity" ]]; then
		FILESTORE_QUOTA_CACHE[$region]=0
		return 0
	else
		echo "INFO: Insufficient Filestore quota (${tier}/${quota_id}) in $region (Limit: $limit, Usage: $usage, Required: $required_capacity)."
		FILESTORE_QUOTA_CACHE[$region]=1
		return 1
	fi
}

declare -A LUSTRE_QUOTA_CACHE
check_lustre_quota() {
	local zone=$1
	local required_capacity=${REQUIRED_LUSTRE_GB:-0}
	if [[ "$required_capacity" -le 0 ]]; then
		return 0
	fi

	if [[ -n "${LUSTRE_QUOTA_CACHE[$zone]:-}" ]]; then
		return "${LUSTRE_QUOTA_CACHE[$zone]}"
	fi

	local limit
	limit=$(gcloud beta quotas info list --service=lustre.googleapis.com --project="${PROJECT_ID}" \
		--filter="quotaId=Capacity" --format="json" 2>/dev/null |
		jq -r --arg zone "$zone" '[.[].dimensionsInfos[]? | select(((.applicableLocations? // []) | index($zone)) or (.dimensions?.zone? // "") == $zone) | (.details?.value? // "0") | tonumber] | max' 2>/dev/null)

	if [[ "${limit}" == "-1" ]]; then
		LUSTRE_QUOTA_CACHE[$zone]=0
		return 0
	fi

	if [[ -z "$limit" || "$limit" == "null" ]]; then
		echo "WARN: Could not fetch Lustre quota limit for $zone. Failing-open and assuming capacity exists."
		LUSTRE_QUOTA_CACHE[$zone]=0
		return 0
	fi

	if [[ "$limit" == "0" ]]; then
		echo "INFO: Lustre quota limit for $zone is explicitly 0. Skipping zone."
		LUSTRE_QUOTA_CACHE[$zone]=1
		return 1
	fi

	local usage
	usage=$(gcloud lustre instances list --location="-" --project="${PROJECT_ID}" --format="json" 2>/dev/null |
		jq -r --arg zone "$zone" '[.[]? | select((.name | split("/")[3]) == $zone) | .capacityGib | select(. != null) | tonumber] | add // 0' 2>/dev/null)

	if ! limit=$(printf "%.0f" "${limit}" 2>/dev/null); then limit=0; fi
	if ! usage=$(printf "%.0f" "${usage}" 2>/dev/null); then usage=0; fi

	if [[ ! "${limit}" =~ ^[0-9]+$ ]]; then limit=0; fi
	if [[ ! "${usage}" =~ ^[0-9]+$ ]]; then usage=0; fi

	local remaining=$((limit - usage))
	if [[ "$remaining" -ge "$required_capacity" ]]; then
		LUSTRE_QUOTA_CACHE[$zone]=0
		return 0
	else
		echo "INFO: Insufficient Lustre quota in $zone (Limit: $limit, Usage: $usage, Required: $required_capacity)."
		LUSTRE_QUOTA_CACHE[$zone]=1
		return 1
	fi
}

NETAPP_QUOTA_ID="FlexStoragePoolCapacityGiBPerRegion"
declare -A NETAPP_QUOTA_CACHE
check_netapp_quota() {
	local region=$1
	local required_capacity=${REQUIRED_NETAPP_GB:-0}

	if [[ "$required_capacity" -le 0 ]]; then
		return 0
	fi

	if [[ -n "${NETAPP_QUOTA_CACHE[$region]:-}" ]]; then
		return "${NETAPP_QUOTA_CACHE[$region]}"
	fi

	if [[ "${NETAPP_QUOTA_INFO_FETCHED}" != "true" ]]; then
		echo "WARN: Could not fetch NetApp quota limit (${NETAPP_QUOTA_ID}) for $region. Failing-open and assuming capacity exists." >&2
		NETAPP_QUOTA_CACHE[$region]=0
		return 0
	fi

	local limit
	if ! limit=$(jq -r --arg region "$region" '
		[.[].dimensionsInfos[]? | select((.dimensions?.region? // "") == $region) | (.details?.value? // "0") | tonumber] as $exact |
		[.[].dimensionsInfos[]? | select((.applicableLocations? // []) | index($region) != null) | (.details?.value? // "0") | tonumber] as $fallback |
		(if ($exact | length) > 0 then $exact else $fallback end) as $vals |
		if ($vals | length) == 0 then empty
		else ([$vals[] | select(. >= 0)] | if length > 0 then (min | floor) else -1 end)
		end
	' <<<"${NETAPP_QUOTA_INFO_JSON}" 2>/dev/null) || [[ -z "$limit" ]]; then
		echo "WARN: Could not fetch NetApp quota limit (${NETAPP_QUOTA_ID}) for $region. Failing-open and assuming capacity exists." >&2
		NETAPP_QUOTA_CACHE[$region]=0
		return 0
	fi

	if [[ "${limit}" -lt 0 ]]; then
		NETAPP_QUOTA_CACHE[$region]=0
		return 0
	fi

	if [[ "${limit}" -eq 0 ]]; then
		echo "INFO: NetApp quota limit (${NETAPP_QUOTA_ID}) for $region is explicitly 0. Skipping zone."
		NETAPP_QUOTA_CACHE[$region]=1
		return 1
	fi

	if [[ "${NETAPP_STORAGE_POOLS_FETCHED}" != "true" ]]; then
		echo "WARN: Could not list NetApp storage pools for $region. Failing-open and assuming capacity exists." >&2
		NETAPP_QUOTA_CACHE[$region]=0
		return 0
	fi

	local usage
	if ! usage=$(jq -r --arg region "$region" '([.[]? | select((.name? // "" | split("/")[3]? // "") as $loc | ($loc | length > 0) and ($loc == $region or ($loc | startswith($region + "-")))) | select(((.serviceLevel? // "") | ascii_upcase) == "FLEX") | .capacityGib | select(. != null) | tonumber] | add // 0) | floor' <<<"${NETAPP_STORAGE_POOLS_JSON}" 2>/dev/null) || [[ -z "$usage" ]]; then
		echo "WARN: Failed to parse NetApp storage pools usage for $region. Failing-open and assuming capacity exists." >&2
		NETAPP_QUOTA_CACHE[$region]=0
		return 0
	fi

	local remaining=$((limit - usage))
	if [[ "$remaining" -ge "$required_capacity" ]]; then
		NETAPP_QUOTA_CACHE[$region]=0
		return 0
	else
		echo "INFO: Insufficient NetApp quota (FLEX/${NETAPP_QUOTA_ID}) in $region (Limit: $limit, Usage: $usage, Required: $required_capacity)."
		NETAPP_QUOTA_CACHE[$region]=1
		return 1
	fi
}

declare -A CPU_QUOTA_CACHE
check_cpu_quota() {
	local region=$1
	local required_cpus=${REQUIRED_CPU_QUOTA:-0}
	local metric=${CPU_QUOTA_METRIC:-"N2D_CPUS"}
	if [[ "${required_cpus}" -le 0 ]]; then
		return 0
	fi

	if [[ -n "${CPU_QUOTA_CACHE[$region]:-}" ]]; then
		return "${CPU_QUOTA_CACHE[$region]}"
	fi

	local quota_info limit usage
	quota_info=$(gcloud compute regions describe "${region}" \
		--project="${PROJECT_ID}" --format="json(quotas)" 2>/dev/null |
		jq -r --arg m "${metric}" '.quotas[]? | select(.metric == $m) | "\(.limit | if . >= 1e15 then -1 else floor end) \((.usage // 0) | floor)"' 2>/dev/null || true)
	read -r limit usage <<<"${quota_info}"

	if [[ ! "${limit}" =~ ^-?[0-9]+$ ]]; then
		echo "WARN: Could not fetch ${metric} quota for ${region}. Failing-open and assuming capacity exists."
		CPU_QUOTA_CACHE[$region]=0
		return 0
	fi

	if [[ "${limit}" -lt 0 ]]; then
		CPU_QUOTA_CACHE[$region]=0
		return 0
	fi

	if [[ ! "${usage}" =~ ^[0-9]+$ ]]; then usage=0; fi

	local remaining=$((limit - usage))
	if [[ "${remaining}" -ge "${required_cpus}" ]]; then
		CPU_QUOTA_CACHE[$region]=0
		return 0
	else
		echo "INFO: Insufficient ${metric} quota in ${region} (Limit: ${limit}, Usage: ${usage}, Required: ${required_cpus})."
		CPU_QUOTA_CACHE[$region]=1
		return 1
	fi
}

declare -A SUPPORT_MACHINE_CACHE
check_support_machine_type() {
	local zone=$1
	local raw_types=${REQUIRED_SUPPORT_MACHINE_TYPE:-}
	if [[ -z "${raw_types}" ]]; then
		return 0
	fi

	local req_type describe_output cache_key
	for req_type in ${raw_types//,/ }; do
		[[ -z "${req_type}" ]] && continue
		cache_key="${zone}:${req_type}"
		if [[ -n "${SUPPORT_MACHINE_CACHE[$cache_key]:-}" ]]; then
			if [[ "${SUPPORT_MACHINE_CACHE[$cache_key]}" != "0" ]]; then
				return 1
			fi
			continue
		fi

		if describe_output=$(gcloud compute machine-types describe "${req_type}" \
			--zone="${zone}" --project="${PROJECT_ID}" --format="value(name)" 2>&1); then
			SUPPORT_MACHINE_CACHE[$cache_key]=0
		elif echo "${describe_output}" | grep -i -E -- "machineTypes/.*not found" >/dev/null; then
			echo "INFO: Skipping ${zone} - Machine type ${req_type} is not available in ${zone}."
			SUPPORT_MACHINE_CACHE[$cache_key]=1
			return 1
		else
			echo "WARN: Could not verify machine type ${req_type} in ${zone}: ${describe_output}. Failing-open and assuming available."
			SUPPORT_MACHINE_CACHE[$cache_key]=0
		fi
	done

	return 0
}

select_lustre_zone() {
	local region=$1
	local preferred_zone=${2:-}
	local candidates
	candidates=$(printf '%s\n' "${LUSTRE_ZONES}" | grep -x -E -- "${region}-[a-z]" || true)
	if [[ -z "${candidates}" ]]; then
		echo "INFO: No Managed Lustre candidate zones found in region ${region}."
		return 2
	fi

	# Prefer the compute zone itself first when available in the region to minimize cross-zone latency.
	if [[ -n "${preferred_zone}" ]] && echo "${candidates}" | grep -x -F -- "${preferred_zone}" >/dev/null; then
		local others
		others=$(echo "${candidates}" | grep -v -x -F -- "${preferred_zone}" || true)
		if [[ -n "${others}" ]]; then
			candidates=$(printf "%s\n%s\n" "${preferred_zone}" "${others}")
		else
			candidates="${preferred_zone}"
		fi
	fi

	local l_zone
	local checked_candidate=false
	while IFS= read -r l_zone; do
		[[ -z "${l_zone}" ]] && continue
		if [[ -n "${LUSTRE_EXCLUDE_ZONES:-}" && "${LUSTRE_EXCLUDE_ZONES}" != "none" ]]; then
			if [[ " ${LUSTRE_EXCLUDE_ZONES//,/ } " == *" ${l_zone} "* ]]; then
				echo "INFO: Skipping Lustre candidate ${l_zone} - Zone excluded via LUSTRE_EXCLUDE_ZONES."
				continue
			fi
		fi
		checked_candidate=true
		if check_lustre_quota "${l_zone}"; then
			SELECTED_LUSTRE_ZONE="${l_zone}"
			echo "INFO: Selected Managed Lustre zone: ${SELECTED_LUSTRE_ZONE}"
			return 0
		else
			echo "INFO: Skipping Lustre candidate ${l_zone} - Lustre quota check failed."
		fi
	done <<<"${candidates}"

	if [[ "${checked_candidate}" == "false" ]]; then
		return 2
	fi
	return 1
}

if [[ "${LUSTRE_ONLY:-false}" == "true" ]]; then
	if [[ -z "${ZONE:-}" ]]; then
		echo "ERROR: ZONE must be set when LUSTRE_ONLY=true." >&2
		exit 1
	fi
fi

SELECTED_ZONE=""
SELECTED_LUSTRE_ZONE=""
SUCCESS=false

LUSTRE_ZONES=""
if [[ "${CHECK_LUSTRE:-false}" == "true" || "${LUSTRE_ONLY:-false}" == "true" ]]; then
	if [[ -n "${LUSTRE_OPTIONS_GCS_PATH:-}" ]]; then
		echo "INFO: Reading Managed Lustre zones from ${LUSTRE_OPTIONS_GCS_PATH}..."
		if ! LUSTRE_ZONES=$(gcloud storage cat "${LUSTRE_OPTIONS_GCS_PATH}"); then
			echo "ERROR: Failed to read ${LUSTRE_OPTIONS_GCS_PATH}." >&2
			exit 1
		fi
	else
		echo "INFO: Fetching available Managed Lustre zones..."
		if ! LUSTRE_ZONES=$(gcloud lustre locations list --project="${PROJECT_ID}" --format="value(locationId)" 2>&1); then
			echo "ERROR: Failed to fetch available Lustre locations: ${LUSTRE_ZONES}" >&2
			exit 1
		fi
	fi
	LUSTRE_ZONES=$(printf '%s\n' "${LUSTRE_ZONES}" | tr -d '\r' | sed 's/[[:space:]]//g; /^$/d')
	if [[ -z "${LUSTRE_ZONES}" ]]; then
		echo "ERROR: No valid Managed Lustre zones found." >&2
		exit 1
	fi
fi

if [[ "${LUSTRE_ONLY:-false}" == "true" ]]; then
	REGION="${ZONE%-*}"
	lustre_rc=0
	select_lustre_zone "${REGION}" "${ZONE}" || lustre_rc=$?
	if [[ "${lustre_rc}" -eq 0 ]]; then
		SELECTED_ZONE="${ZONE}"
		SUCCESS=true
	elif [[ "${lustre_rc}" -eq 2 ]]; then
		echo "ERROR: No non-excluded Managed Lustre candidate zones remain in ${REGION}." >&2
		exit 1
	fi
else
	if ! GCS_CONTENT=$(gcloud storage cat "${OPTIONS_GCS_PATH}"); then
		echo "ERROR: Failed to read ${OPTIONS_GCS_PATH}." >&2
		exit 1
	fi

	declare -a ZONES_ARRAY=()
	while IFS= read -r line; do
		if [[ -n "${line}" ]]; then
			ZONES_ARRAY+=("${line}")
		fi
	done <<<"${GCS_CONTENT}"
	if [[ "${#ZONES_ARRAY[@]}" -eq 0 ]]; then
		echo "ERROR: No valid zones found in ${OPTIONS_GCS_PATH}" >&2
		exit 1
	fi

	# Probe STANDARD directly when a blueprint deploys on-demand nodes so Spot
	# availability does not mask On-Demand GCE_STOCKOUT.
	if [[ "${PROBE_STANDARD_ONLY:-false}" == "true" ]]; then
		declare -a PROVISIONING_MODELS=("STANDARD")
	else
		declare -a PROVISIONING_MODELS=("SPOT")
		if [[ "${ENABLE_SPOT_FALLBACK:-false}" == "true" ]]; then
			PROVISIONING_MODELS+=("STANDARD")
		fi
	fi

	FILESTORE_ZONES=""
	if [[ "${CHECK_FILESTORE:-false}" == "true" ]]; then
		echo "INFO: Fetching available Filestore zones..."
		if ! FILESTORE_ZONES=$(gcloud filestore locations list --project="${PROJECT_ID}" --format="value(locationId)" 2>&1); then
			echo "ERROR: Failed to fetch available Filestore locations: ${FILESTORE_ZONES}" >&2
			exit 1
		fi
	fi

	NETAPP_ZONES=""
	NETAPP_QUOTA_INFO_JSON=""
	NETAPP_QUOTA_INFO_FETCHED=""
	NETAPP_STORAGE_POOLS_JSON=""
	NETAPP_STORAGE_POOLS_FETCHED=""
	if [[ "${CHECK_NETAPP:-false}" == "true" ]]; then
		echo "INFO: Fetching available NetApp Volumes locations and quota data..."
		# gcloud netapp locations list returns location IDs without .metadata or
		# SCALE_TYPE_SCALEOUT flags; OPTIONS_GCS_PATH must stay curated to verified zones.
		netapp_err_file=$(mktemp)
		if ! NETAPP_ZONES=$(gcloud netapp locations list --project="${PROJECT_ID}" --format="value(locationId)" 2>"${netapp_err_file}"); then
			echo "ERROR: Failed to fetch available NetApp locations: $(<"${netapp_err_file}")" >&2
			rm -f "${netapp_err_file}"
			exit 1
		fi
		if [[ -z "${NETAPP_ZONES}" ]]; then
			echo "ERROR: No NetApp locations returned." >&2
			rm -f "${netapp_err_file}"
			exit 1
		fi

		if NETAPP_QUOTA_INFO_JSON=$(gcloud beta quotas info list --service=netapp.googleapis.com --project="${PROJECT_ID}" \
			--filter="quotaId=${NETAPP_QUOTA_ID}" --format="json" 2>"${netapp_err_file}"); then
			NETAPP_QUOTA_INFO_FETCHED="true"
		else
			echo "WARN: Failed to fetch NetApp quota info (${NETAPP_QUOTA_ID}): $(<"${netapp_err_file}")" >&2
			NETAPP_QUOTA_INFO_JSON=""
			NETAPP_QUOTA_INFO_FETCHED="false"
		fi

		if NETAPP_STORAGE_POOLS_JSON=$(gcloud netapp storage-pools list --location="-" --project="${PROJECT_ID}" --format="json" 2>"${netapp_err_file}"); then
			NETAPP_STORAGE_POOLS_FETCHED="true"
		else
			echo "WARN: Failed to list NetApp storage pools: $(<"${netapp_err_file}")" >&2
			NETAPP_STORAGE_POOLS_JSON=""
			NETAPP_STORAGE_POOLS_FETCHED="false"
		fi
		rm -f "${netapp_err_file}"
	fi

	reached_transient_probe=false
	for PROVISIONING_MODEL in "${PROVISIONING_MODELS[@]}"; do
		echo "INFO: Trying provisioning model: ${PROVISIONING_MODEL}"

		for ZONE in "${ZONES_ARRAY[@]}"; do
			REGION=${ZONE%-*}

			# Check for explicit zone exclusion (e.g. from retry harness or manual override)
			if [[ -n "${EXCLUDE_ZONES:-}" ]]; then
				if [[ " ${EXCLUDE_ZONES//,/ } " == *" ${ZONE} "* ]]; then
					echo "INFO: Skipping ${ZONE} - Zone explicitly excluded via EXCLUDE_ZONES."
					continue
				fi
			fi

			if [[ "${CHECK_FILESTORE:-false}" == "true" ]]; then
				if ! echo "${FILESTORE_ZONES}" | grep -x -E -- "${ZONE}|${REGION}" >/dev/null; then
					echo "INFO: Skipping ${ZONE} - Filestore not available in this zone or region."
					continue
				fi
				if ! check_filestore_quota "${REGION}"; then
					reached_transient_probe=true
					echo "INFO: Skipping ${ZONE} - Filestore quota check failed in region ${REGION}."
					continue
				fi
			fi

			if [[ "${CHECK_LUSTRE:-false}" == "true" && "${DECOUPLE_LUSTRE_ZONE:-false}" != "true" ]]; then
				if [[ -n "${LUSTRE_EXCLUDE_ZONES:-}" && "${LUSTRE_EXCLUDE_ZONES}" != "none" ]]; then
					if [[ " ${LUSTRE_EXCLUDE_ZONES//,/ } " == *" ${ZONE} "* ]]; then
						echo "INFO: Skipping ${ZONE} - Zone excluded due to known Managed Lustre capacity exhaustion."
						continue
					fi
				fi

				if ! echo "${LUSTRE_ZONES}" | grep -x -F -- "${ZONE}" >/dev/null; then
					echo "INFO: Skipping ${ZONE} - Managed Lustre not available in this zone."
					continue
				fi
				if ! check_lustre_quota "${ZONE}"; then
					reached_transient_probe=true
					echo "INFO: Skipping ${ZONE} - Lustre quota check failed in zone ${ZONE}."
					continue
				fi
			fi

			# Check region for support VMs.
			if ! check_cpu_quota "${REGION}"; then
				reached_transient_probe=true
				echo "INFO: Skipping ${ZONE} - CPU quota check failed in region ${REGION}."
				continue
			fi

			if ! check_support_machine_type "${ZONE}"; then
				continue
			fi

			if [[ "${CHECK_NETAPP:-false}" == "true" ]]; then
				if ! echo "${NETAPP_ZONES}" | grep -Fx -- "${ZONE}" >/dev/null; then
					echo "INFO: Skipping ${ZONE} - NetApp Volumes not available in this zone."
					continue
				fi
				if ! check_netapp_quota "${REGION}"; then
					reached_transient_probe=true
					echo "INFO: Skipping ${ZONE} - NetApp quota check failed in region ${REGION}."
					continue
				fi
			fi

			# Pre-check that at least one Managed Lustre zone exists in this region before probing compute capacity.
			if [[ "${CHECK_LUSTRE:-false}" == "true" && "${DECOUPLE_LUSTRE_ZONE:-false}" == "true" ]]; then
				lustre_rc=0
				select_lustre_zone "${REGION}" "${ZONE}" || lustre_rc=$?
				if [[ "${lustre_rc}" -ne 0 ]]; then
					if [[ "${lustre_rc}" -eq 1 ]]; then
						reached_transient_probe=true
					fi
					echo "INFO: No Managed Lustre zone available in region ${REGION} for compute zone ${ZONE}. Skipping ${ZONE}."
					continue
				fi
			else
				SELECTED_LUSTRE_ZONE="${ZONE}"
			fi

			reached_transient_probe=true
			if [[ "${MACHINE_TYPE}" == "tpu" ]]; then
				check_tpu_capacity "${ZONE}" "${PROVISIONING_MODEL}" || continue
			else
				check_vm_capacity "${ZONE}" "${PROVISIONING_MODEL}" || continue
			fi

			SELECTED_ZONE="${ZONE}"
			SUCCESS=true
			break
		done

		if [[ "${SUCCESS}" == "true" ]]; then
			break
		fi
	done
fi

if [[ "${SUCCESS}" == "true" ]]; then
	model_suffix=""
	if [[ -n "${PROVISIONING_MODEL:-}" ]]; then
		model_suffix=", MODEL: ${PROVISIONING_MODEL}"
	fi
	if [[ "${CHECK_LUSTRE:-false}" == "true" || "${LUSTRE_ONLY:-false}" == "true" ]]; then
		echo "Deploying in ZONE: ${SELECTED_ZONE}, LUSTRE_ZONE: ${SELECTED_LUSTRE_ZONE}${model_suffix}"
		export LUSTRE_ZONE="${SELECTED_LUSTRE_ZONE}"
	else
		echo "Deploying in ZONE: ${SELECTED_ZONE}${model_suffix}"
	fi
	export ZONE="${SELECTED_ZONE}"
	if [[ -n "${PROVISIONING_MODEL:-}" ]]; then
		export PROVISIONING_MODEL="${PROVISIONING_MODEL}"
	fi
else
	if [[ "${LUSTRE_ONLY:-false}" != "true" && "${reached_transient_probe:-false}" != "true" ]]; then
		echo "ERROR: All candidate zones were eliminated before reaching any quota or capacity probe." >&2
		exit 1
	fi
	echo "--- DEPLOYMENT FAILED(Couldn't find a zone to deploy) ---" >&2
	exit 1
fi
