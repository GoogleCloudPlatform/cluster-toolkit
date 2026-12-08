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

# CONFIGURATION & GLOBAL VARIABLES

# Associative array for resource names to exclude from deletion
declare -A EXCLUSION_MAP
# Associative array for active Cloud Build 6-character prefixes
declare -A ACTIVE_BUILD_PREFIXES
# Associative array for protected deployment names (from ghpc_deployment labels)
declare -A PROTECTED_DEPLOYMENTS
ERROR_COUNT=0

# To store IPs of protected instances, used to find and protect matching Address resources
declare -A PROTECTED_IPS
# To store Network URIs used by protected instances, used to protect related resources like Filestore
declare -A PROTECTED_NETWORK_URIS

# HELPER FUNCTIONS

log() {
	local level="$1"
	local message="$2"
	echo "[$(date +'%Y-%m-%d %H:%M:%S')] [$level] $message"
}

check_dependencies() {
	log "INFO" "Checking for required command-line tools..."
	local dependencies=("gcloud" "awk" "grep" "sort" "date" "sed" "basename" "python3")
	local missing_deps=()

	for cmd in "${dependencies[@]}"; do
		if ! command -v "$cmd" &>/dev/null; then
			missing_deps+=("$cmd")
		fi
	done

	if [ ${#missing_deps[@]} -ne 0 ]; then
		log "ERROR" "Missing required dependencies: ${missing_deps[*]}. Please install them and try again."
		exit 1 # Dependencies are critical, we must exit after reporting all missing ones.
	fi
	log "INFO" "All dependencies are satisfied."
}

load_exclusions() {
	log "INFO" "Loading exclusion list from $EXCLUSION_FILE..."

	local line_count=0
	# Helper function to process each line from the exclusion source
	process_line() {
		local line="$1"
		local trimmed_line
		trimmed_line=$(echo "$line" | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//')
		# Normalize gs://bucket-name or gs://bucket-name/... entries to bucket-name
		if [[ "$trimmed_line" == gs://* ]]; then
			trimmed_line="${trimmed_line#gs://}"
			trimmed_line="${trimmed_line%%/*}"
		fi
		if [[ -n "$trimmed_line" ]] && [[ "$trimmed_line" != \#* ]] && [[ -z "${EXCLUSION_MAP[${trimmed_line}]:-}" ]]; then
			EXCLUSION_MAP["${trimmed_line}"]=1
			((line_count++))
		fi
	}

	log "INFO" "Exclusion file must be a GCS object. Checking if it exists and is accessible"
	# Preliminary check to see if the GCS object (exclusion file) exists and is accessible
	if ! gcloud storage ls "$EXCLUSION_FILE" >/dev/null 2>&1; then
		log "ERROR" "Cannot access GCS exclusion file: $EXCLUSION_FILE. Please check the path and permissions."
		exit 1
	fi
	log "INFO" "Loading exclusions from GCS path: $EXCLUSION_FILE"
	# Read the exclusion file line by line from GCS
	while IFS= read -r line || [[ -n "$line" ]]; do
		process_line "$line"
	done < <(gcloud storage cat "$EXCLUSION_FILE")
	# As we make complete transition from exclusion list to use of labels, this part can be removed.
	# Currently keeping it here to prevent deletion of important resources.
	if [[ ${#EXCLUSION_MAP[@]} -eq 0 ]]; then
		log "ERROR" "No valid exclusion entries were loaded from $EXCLUSION_FILE. Exiting to prevent accidental deletion of resources."
		exit 1
	else
		# Always protect the bucket that hosts the exclusion file itself
		local exclusion_bucket
		exclusion_bucket=$(echo "$EXCLUSION_FILE" | sed -E 's|^gs://([^/]+).*|\1|')
		if [[ -n "$exclusion_bucket" && "$exclusion_bucket" != "$EXCLUSION_FILE" ]]; then
			EXCLUSION_MAP["${exclusion_bucket}"]=1
		fi
		log "INFO" "Loaded ${#EXCLUSION_MAP[@]} unique resource names to exclude from deletion."
	fi
}

populate_active_build_exclusions() {
	log "INFO" "Fetching active Cloud Build builds to protect their resources..."
	ACTIVE_BUILD_PREFIXES=()

	# --- Protect resources tied to ongoing Cloud Build builds ---
	local ongoing_builds
	local build_id
	local prefix

	if ! ongoing_builds=$(gcloud builds list --project="$PROJECT_ID" --filter="status=(QUEUED,WORKING)" --format="value(id)" 2>/dev/null); then
		log "WARNING" "Failed to list ongoing Cloud Build builds. Resources for in-flight builds may not be protected."
	elif [[ -z "$ongoing_builds" ]]; then
		log "INFO" "No ongoing Cloud Build builds found."
	else
		while IFS= read -r build_id; do
			[[ -z "$build_id" ]] && continue
			prefix="${build_id:0:6}"
			if [[ -n "$prefix" && -z "${ACTIVE_BUILD_PREFIXES[${prefix}]:-}" ]]; then
				log "INFO" "Protecting resources matching active Cloud Build prefix: ${prefix} (build ${build_id})"
				ACTIVE_BUILD_PREFIXES["${prefix}"]=1
			fi
		done <<<"$ongoing_builds"
	fi

	log "INFO" "Finished fetching active build prefixes."
}
# Checks if a resource should be excluded from deletion.
# Returns 0 if EXCLUDED (DO NOT delete)
# Returns 1 if NOT excluded (OK to delete)
is_excluded() {
	local resource_name="$1"
	local labels_str="${2:-}" # Expected format: key1=value1;key2=value2

	# Check if the resource name is in the exclusion map
	if [[ -n "${EXCLUSION_MAP[${resource_name}]:-}" ]]; then
		log "SKIP" "$resource_name is in the exclusion map."
		return 0 # Excluded
	fi

	# Check if the resource belongs to a protected deployment
	local deployment
	if deployment=$(_get_deployment_from_labels "$labels_str") && [[ -n "${PROTECTED_DEPLOYMENTS[${deployment}]:-}" ]]; then
		log "SKIP" "$resource_name is protected because its deployment '$deployment' is protected."
		return 0 # Excluded
	fi

	if [[ -n "$labels_str" ]]; then
		IFS=';' read -ra LABEL_PAIRS <<<"$labels_str"
		for PAIR in "${LABEL_PAIRS[@]}"; do
			local KEY VAL
			KEY="${PAIR%%=*}"
			VAL="${PAIR#*=}"

			if [[ "$KEY" == "time-to-live" ]]; then
				local exp_seconds
				# Regex for YYYY-MM-DD_HH-MM format (GCP Label compliant)
				if [[ "$VAL" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}(_[0-9]{2}-[0-9]{2})?$ ]]; then

					# Transform "YYYY-MM-DD_HH-MM" to "YYYY-MM-DD HH:MM" for the date command
					local VAL_FOR_DATE
					VAL_FOR_DATE=$(echo "$VAL" | sed 's/_/ /; s/-/:/3')

					if exp_seconds=$(date -d "$VAL_FOR_DATE" -u +%s 2>/dev/null); then
						local current_seconds
						current_seconds=$(date -u +%s)

						if [[ "$exp_seconds" -gt "$current_seconds" ]]; then
							log "SKIP" "$resource_name: Exempted by active label: time-to-live=$VAL"
							return 0 # Excluded
						else
							log "INFO" "$resource_name: Exemption label time-to-live=$VAL has expired."
							return 1 # Not excluded
						fi
					else
						log "WARNING" "$resource_name: Date parsing failed for value: $VAL_FOR_DATE"
						return 1
					fi
				else
					log "WARNING" "$resource_name: Invalid format for label time-to-live: $VAL. Expected YYYY-MM-DD[_HH-MM]."
					return 1 # Not excluded
				fi
			fi
		done
	fi
	return 1 # Not excluded
}

# Returns 0 if $1 (creation timestamp) is newer than or equal to $CUTOFF_TIME.
# Returns 1 otherwise (meaning resource is older and candidate for deletion).
is_newer() {
	local creation_time="$1"
	[[ -z "$creation_time" ]] && return 1

	local creation_seconds cutoff_seconds
	if ! creation_seconds=$(date -d "$creation_time" -u +%s 2>/dev/null); then
		log "WARNING" "Failed to parse creation timestamp: $creation_time"
		return 1
	fi
	if ! cutoff_seconds=$(date -d "$CUTOFF_TIME" -u +%s 2>/dev/null); then
		log "WARNING" "Failed to parse cutoff time: $CUTOFF_TIME"
		return 1
	fi

	if [[ $creation_seconds -ge $cutoff_seconds ]]; then
		return 0 # Newer (should be protected)
	else
		return 1 # Older
	fi
}

# Executes the delete command if not in DRY_RUN mode.
execute_delete() {
	local resource_type="$1"
	local resource_name="$2"
	local extra_info="$3"
	shift 3
	local -a cmd_to_run=("$@")

	if [[ "$DRY_RUN" == "true" ]]; then
		log "DRY-RUN" "Would delete $resource_type: $resource_name $extra_info"
		log "DRY-RUN" "Command: ${cmd_to_run[*]}"
	else
		log "EXECUTE" "Deleting $resource_type: $resource_name $extra_info"
		if "${cmd_to_run[@]}"; then
			log "SUCCESS" "Successfully deleted $resource_type: $resource_name"
		else
			log "ERROR" "Failed to delete $resource_type: $resource_name"
			((ERROR_COUNT++)) || true # Prevent exit if set -e is active
		fi
	fi
}

# Helper function to add network and subnetwork names to the EXCLUSION_MAP
# and network URIs to PROTECTED_NETWORK_URIS.
_protect_network_resources() {
	local source_resource_type="$1"
	local source_resource_name="$2"
	local net_url="$3"
	local sub_url="$4"
	local net_name
	local sub_name

	# Protect Network
	if [[ -n "$net_url" && "$net_url" != "None" ]]; then
		net_name=$(basename "${net_url}")
		if [[ -n "${net_name}" && -z "${EXCLUSION_MAP[${net_name}]:-}" ]]; then
			log "INFO" "Protecting Network '${net_name}' (used by ${source_resource_type} ${source_resource_name}) by adding to exclusion map."
			EXCLUSION_MAP["${net_name}"]=1
		fi
		# Store the full network URI for Filestore and Instance Template matching
		log "DEBUG" "Adding protected network URI (for ${source_resource_type} ${source_resource_name}): ${net_url}"
		PROTECTED_NETWORK_URIS["${net_url}"]=1
	fi

	# Protect Subnetwork
	if [[ -n "$sub_url" && "$sub_url" != "None" ]]; then
		sub_name=$(basename "${sub_url}")
		if [[ -n "${sub_name}" && -z "${EXCLUSION_MAP[${sub_name}]:-}" ]]; then
			log "INFO" "Protecting Subnetwork '${sub_name}' (used by ${source_resource_type} ${source_resource_name}) by adding to exclusion map."
			EXCLUSION_MAP["${sub_name}"]=1
		fi
	fi
}

# Helper function to extract ghpc_deployment from a resource's labels (key1=val1;key2=val2)
_get_deployment_from_labels() {
	local pair
	local -a label_pairs
	IFS=';' read -ra label_pairs <<<"${1:-}"
	for pair in "${label_pairs[@]}"; do
		if [[ "${pair%%=*}" == "ghpc_deployment" && -n "${pair#*=}" ]]; then
			echo "${pair#*=}"
			return 0
		fi
	done
	return 1
}

# Helper function to protect the deployment name from a resource's labels (key1=val1;key2=val2)
_protect_deployment_from_labels() {
	local deployment
	if deployment=$(_get_deployment_from_labels "${1:-}"); then
		if [[ -z "${PROTECTED_DEPLOYMENTS[${deployment}]:-}" ]]; then
			log "INFO" "Protecting deployment '${deployment}' (from label ghpc_deployment=${deployment})"
			PROTECTED_DEPLOYMENTS["${deployment}"]=1
		fi
	fi
}

# Populates EXCLUSION_MAP and other protection arrays based on resources
# that should not be deleted (e.g., resources in excluded GKE clusters,
# instances with exemption labels, and their dependencies).
populate_protected_resources() {
	log "INFO" "Identifying resources to protect from deletion..."
	declare -A INSTANCES_TO_PROTECT # Map instance_name -> zone
	declare -A TPUS_TO_PROTECT      # Map tpu_name -> zone

	# Part 1: Protect instances, templates, and networks used by EXCLUDED or NEW GKE clusters.
	log "INFO" "Checking for GKE clusters to protect..."
	local clusters_data
	if ! clusters_data=$(gcloud container clusters list --project="$PROJECT_ID" --format="value(name,location,createTime,resourceLabels.map())"); then
		log "ERROR" "Failed to list GKE clusters."
		((ERROR_COUNT++)) || true
	else
		while IFS=$'\t' read -r cluster_name location create_time labels_str; do
			if [[ -z "$cluster_name" ]]; then
				log "DEBUG" "Skipping GKE cluster line with empty name."
				continue
			fi

			local protect=false
			if is_excluded "$cluster_name" "$labels_str"; then
				protect=true
				log "INFO" "GKE Cluster ${cluster_name} is protected because it is in the exclusion list."
			elif is_newer "$create_time"; then
				protect=true
				log "INFO" "GKE Cluster ${cluster_name} (created: $create_time) is protected because it was created after cutoff time."
			fi

			if [[ "$protect" == "false" ]]; then
				continue
			fi

			log "INFO" "Protecting GKE Cluster ${cluster_name} and its sub-resources..."
			EXCLUSION_MAP["${cluster_name}"]=1 # Add cluster itself to exclusion map
			_protect_deployment_from_labels "$labels_str"

			local node_pools_data
			if ! node_pools_data=$(gcloud container node-pools list --cluster="${cluster_name}" --location="${location}" --project="${PROJECT_ID}" --format="value(name)"); then
				log "WARNING" "Failed to list node pools for protected cluster ${cluster_name}."
				continue
			fi

			while IFS=$'\t' read -r np_name; do
				local ig_urls
				if ! ig_urls=$(gcloud container node-pools describe "${np_name}" --cluster="${cluster_name}" --location="${location}" --project="${PROJECT_ID}" --format="value(instanceGroupUrls)"); then
					log "WARNING" "Failed to describe node pool ${np_name} in cluster ${cluster_name}."
					continue
				fi

				IFS=';' read -ra ig_url_list <<<"$ig_urls"
				for ig_url in "${ig_url_list[@]}"; do
					local ig_name
					ig_name=$(basename "${ig_url}")
					local ig_scope_type
					ig_scope_type=$(echo "${ig_url}" | awk -F'/' '{print $(NF-3)}')
					local ig_scope_name
					ig_scope_name=$(echo "${ig_url}" | awk -F'/' '{print $(NF-2)}')
					local scope_flag=""

					if [[ "$ig_scope_type" == "zones" ]]; then
						scope_flag="--zone=${ig_scope_name}"
					elif [[ "$ig_scope_type" == "regions" ]]; then
						scope_flag="--region=${ig_scope_name}"
					else
						log "WARNING" "Unknown scope type ('${ig_scope_type}') for instance group: ${ig_url}"
						continue
					fi

					log "DEBUG" "Processing MIG: ${ig_name} (${scope_flag}) for cluster ${cluster_name}"

					# Get the instance template from the MIG
					local template_url_from_mig
					if ! template_url_from_mig=$(gcloud compute instance-groups managed describe "${ig_name}" --project="${PROJECT_ID}" "${scope_flag}" --format="value(instanceTemplate)"); then
						log "WARNING" "Failed to get instance template for MIG ${ig_name}."
					else
						log "DEBUG" "MIG ${ig_name}: instanceTemplate URL is '${template_url_from_mig}'"
						if [[ -n "$template_url_from_mig" && "$template_url_from_mig" != "None" ]]; then
							local template_name
							template_name=$(basename "$template_url_from_mig")
							log "DEBUG" "MIG ${ig_name}: Extracted template name is '${template_name}'"
							if [[ -n "$template_name" && "$template_name" != "None" ]]; then
								if ! [[ -v EXCLUSION_MAP["$template_name"] ]]; then
									log "INFO" "Excluding Instance Template (from GKE MIG ${ig_name}): ${template_name}"
									EXCLUSION_MAP["${template_name}"]=1
								else
									log "DEBUG" "Instance Template ${template_name} (from GKE MIG ${ig_name}) is already excluded."
								fi
							else
								log "WARNING" "Could not extract a valid template name from URL '${template_url_from_mig}' for MIG ${ig_name}"
							fi
						else
							log "DEBUG" "MIG ${ig_name}: No instanceTemplate URL found or value is 'None'."
						fi
					fi

					local instances_in_mig
					if ! instances_in_mig=$(gcloud compute instance-groups managed list-instances "${ig_name}" --project="${PROJECT_ID}" "${scope_flag}" --format="value(NAME,ZONE)"); then
						log "WARNING" "Failed to list instances for MIG ${ig_name}."
						continue
					fi

					while IFS=$'\t' read -r inst_name inst_zone_url; do
						if [[ -n "$inst_name" ]]; then
							local inst_zone
							inst_zone=$(basename "$inst_zone_url")
							if ! [[ -v EXCLUSION_MAP["$inst_name"] ]]; then
								log "INFO" "Protecting Instance (from GKE ${cluster_name}): ${inst_name} in ${inst_zone}"
								EXCLUSION_MAP["${inst_name}"]=1
							fi
							INSTANCES_TO_PROTECT["${inst_name}"]="${inst_zone}"
						fi
					done <<<"$instances_in_mig"
				done
			done <<<"$node_pools_data"
		done <<<"$clusters_data"
	fi

	# Part 2: Protect instances based on their name in EXCLUSION_MAP, labels, or creation time.
	log "INFO" "Checking for Compute Instances to protect..."
	local instances_data
	if ! instances_data=$(gcloud compute instances list \
		--project="$PROJECT_ID" \
		--format="value(name,zone.basename(),creationTimestamp,labels.map())"); then
		log "ERROR" "Failed to list Compute Instances."
		((ERROR_COUNT++)) || true
	else
		while IFS=$'\t' read -r inst_name zone creation_time labels_str; do
			[[ -z "$inst_name" ]] && continue

			local protect=false
			if [[ -n "${EXCLUSION_MAP[${inst_name}]:-}" ]]; then
				protect=true
			elif is_excluded "$inst_name" "$labels_str"; then
				protect=true
			elif is_newer "$creation_time"; then
				protect=true
				log "INFO" "Instance ${inst_name} (created: $creation_time) is protected because it was created after cutoff time."
			fi

			if [[ "$protect" == "true" ]]; then
				if ! [[ -v EXCLUSION_MAP["$inst_name"] ]]; then
					log "INFO" "Protecting Instance: ${inst_name} in ${zone}"
					EXCLUSION_MAP["${inst_name}"]=1
				fi
				_protect_deployment_from_labels "$labels_str"
				INSTANCES_TO_PROTECT["${inst_name}"]="${zone}"
			fi
		done <<<"$instances_data"
	fi

	# Part 3: Protect resources associated with the collected INSTANCES_TO_PROTECT.
	if ((${#INSTANCES_TO_PROTECT[@]} > 0)); then
		log "INFO" "Protecting sub-resources for ${#INSTANCES_TO_PROTECT[@]} protected instances..."
		for inst_name in "${!INSTANCES_TO_PROTECT[@]}"; do
			local zone="${INSTANCES_TO_PROTECT[$inst_name]}"
			log "DEBUG" "Fetching details for protected instance: ${inst_name} in ${zone}"
			local inst_details
			if ! inst_details=$(gcloud compute instances describe "${inst_name}" --zone="${zone}" --project="${PROJECT_ID}" \
				--format="value(disks[].source.list(separator=';'),networkInterfaces[].network.list(separator=';'),networkInterfaces[].subnetwork.list(separator=';'),networkInterfaces[].networkIP.list(separator=';'),networkInterfaces[].accessConfigs[].natIP.list(separator=';'),sourceInstanceTemplate)"); then
				log "WARNING" "Failed to describe protected instance ${inst_name} in ${zone}. Its sub-resources might not be protected."
				continue
			fi

			local disks_list nets_list subs_list ips_list nat_ips_list template_url
			IFS=$'\t' read -r disks_list nets_list subs_list ips_list nat_ips_list template_url <<<"$inst_details"

			# Protect Instance Template (for non-MIG instances)
			if [[ -n "$template_url" ]]; then
				local template_name
				template_name=$(basename "$template_url")
				if [[ -n "$template_name" && "$template_name" != "None" ]]; then
					if ! [[ -v EXCLUSION_MAP["$template_name"] ]]; then
						log "INFO" "Protecting Instance Template '${template_name}' (used by instance ${inst_name}) by adding to exclusion map."
						EXCLUSION_MAP["${template_name}"]=1
					else
						log "DEBUG" "Instance Template ${template_name} (for ${inst_name}) is already excluded."
					fi
				else
					log "DEBUG" "Instance ${inst_name}: No valid template name found from URL '${template_url}'"
				fi
			else
				log "DEBUG" "Instance ${inst_name}: sourceInstanceTemplate is empty or not set."
			fi

			# Protect Attached Disks
			IFS=';' read -ra disk_urls <<<"$disks_list"
			for disk_url in "${disk_urls[@]}"; do
				[[ -z "$disk_url" ]] && continue
				local disk_name
				disk_name=$(basename "${disk_url}")
				if [[ -n "${disk_name}" && -z "${EXCLUSION_MAP[${disk_name}]:-}" ]]; then
					log "INFO" "Protecting Disk '${disk_name}' (attached to instance ${inst_name}) by adding to exclusion map."
					EXCLUSION_MAP["${disk_name}"]=1
				fi
			done

			# Protect Networks & Subnetworks used by the instance
			IFS=';' read -ra net_urls <<<"$nets_list"
			IFS=';' read -ra sub_urls <<<"$subs_list"
			for i in "${!net_urls[@]}"; do
				_protect_network_resources "Instance" "$inst_name" "${net_urls[$i]:-}" "${sub_urls[$i]:-}"
			done

			# Collect all IPs (internal and external) used by the instance to protect Address resources later
			IFS=';' read -ra network_ips <<<"$ips_list"
			for ip in "${network_ips[@]}"; do [[ -n "$ip" ]] && PROTECTED_IPS["${ip}"]=1; done
			IFS=';' read -ra nat_ips <<<"$nat_ips_list"
			for ip in "${nat_ips[@]}"; do [[ -n "$ip" ]] && PROTECTED_IPS["${ip}"]=1; done
		done
	fi

	# Part 4: Protect TPU VMs based on their name in EXCLUSION_MAP, labels, or creation time.
	log "INFO" "Checking for TPU VMs to protect..."
	local tpus_data
	if ! tpus_data=$(gcloud compute tpus tpu-vm list --project="$PROJECT_ID" --zone - --format="value(name,ZONE,createTime,labels.map())"); then
		log "ERROR" "Failed to list TPU VMs."
		((ERROR_COUNT++)) || true
	else
		if [[ -z "$tpus_data" ]]; then
			log "INFO" "No TPU VMs found in project $PROJECT_ID."
		else
			while IFS=$'\t' read -r tpu_name tpu_zone create_time tpu_labels; do
				[[ -z "$tpu_name" ]] && continue
				log "DEBUG" "Read TPU: name='${tpu_name}', zone='${tpu_zone}', labels='${tpu_labels}'"

				local protect=false
				if [[ -n "${EXCLUSION_MAP[${tpu_name}]:-}" ]]; then
					protect=true
				elif is_excluded "$tpu_name" "$tpu_labels"; then
					protect=true
				elif is_newer "$create_time"; then
					protect=true
					log "INFO" "TPU VM ${tpu_name} (created: $create_time) is protected because it was created after cutoff time."
				fi

				if [[ "$protect" == "true" ]]; then
					if ! [[ -v EXCLUSION_MAP["$tpu_name"] ]]; then
						log "INFO" "Protecting TPU VM '${tpu_name}' in ${tpu_zone} by adding to exclusion map."
						EXCLUSION_MAP["${tpu_name}"]=1
					fi
					_protect_deployment_from_labels "$tpu_labels"
					if [[ -n "$tpu_zone" ]]; then
						TPUS_TO_PROTECT["${tpu_name}"]="${tpu_zone}"
					else
						log "WARNING" "Zone information missing for protected TPU VM ${tpu_name}."
					fi
				fi
			done <<<"$tpus_data"
		fi
	fi

	# Part 5: Protect network resources associated with the collected TPU VMs.
	if ((${#TPUS_TO_PROTECT[@]} > 0)); then
		log "INFO" "Protecting sub-resources for ${#TPUS_TO_PROTECT[@]} protected TPU VMs..."
		for tpu_name in "${!TPUS_TO_PROTECT[@]}"; do
			local zone="${TPUS_TO_PROTECT[$tpu_name]}"
			if [[ -z "$zone" ]]; then
				log "WARNING" "Skipping network protection for TPU ${tpu_name} due to missing zone."
				continue
			fi

			log "DEBUG" "Fetching details for protected TPU VM: ${tpu_name} in ${zone}"
			local tpu_details
			if ! tpu_details=$(gcloud compute tpus tpu-vm describe "${tpu_name}" \
				--zone="${zone}" --project="${PROJECT_ID}" \
				--format="value(networkConfig.network, networkConfig.subnetwork)"); then
				log "WARNING" "Failed to describe protected TPU VM ${tpu_name} in ${zone}. Its network resources might not be protected."
				continue
			fi

			local net_url sub_url
			IFS=$'\t' read -r net_url sub_url <<<"$tpu_details"
			_protect_network_resources "TPU" "$tpu_name" "$net_url" "$sub_url"
		done
	fi

	# Part 6: Protect Address resources corresponding to PROTECTED_IPS.
	if ((${#PROTECTED_IPS[@]} > 0)); then
		log "INFO" "Protecting Compute Address resources used by protected instances/TPUs..."
		local addresses_data
		if ! addresses_data=$(gcloud compute addresses list --project="$PROJECT_ID" --format="value(name,address)"); then
			log "WARNING" "Failed to list Compute Addresses. Some Address resources might not be protected."
		else
			while IFS=$'\t' read -r addr_name addr_ip; do
				if [[ -n "${addr_ip}" && -n "${PROTECTED_IPS[${addr_ip}]:-}" ]]; then
					if [[ -n "${addr_name}" && -z "${EXCLUSION_MAP[${addr_name}]:-}" ]]; then
						log "INFO" "Protecting Address '${addr_name}' (${addr_ip}) by adding to exclusion map."
						EXCLUSION_MAP["${addr_name}"]=1
					fi
				fi
			done <<<"$addresses_data"
		fi
	fi

	# Part 7: Protect Instance Templates that use protected networks or subnetworks.
	log "INFO" "Checking Instance Templates for usage of protected networks/subnetworks..."
	local templates_data
	if ! templates_data=$(gcloud compute instance-templates list --project="$PROJECT_ID" \
		--format="value(name,properties.networkInterfaces.network.list(separator=';'),properties.networkInterfaces.subnetwork.list(separator=';'))"); then
		log "WARNING" "Failed to list instance templates. Some templates using protected networks might not be protected."
	else
		while IFS=$'\t' read -r template_name nets_str subs_str; do
			[[ -z "$template_name" ]] && continue
			if [[ -v EXCLUSION_MAP["$template_name"] ]]; then
				continue # Already protected
			fi

			local found_protected_net=false
			# Check if any Network URI used by the template is in PROTECTED_NETWORK_URIS
			if [[ -n "$nets_str" ]]; then
				IFS=';' read -ra net_uris <<<"$nets_str"
				for net_uri in "${net_uris[@]}"; do
					if [[ -n "$net_uri" ]] && [[ -v PROTECTED_NETWORK_URIS["$net_uri"] ]]; then
						log "INFO" "Protecting Instance Template '${template_name}' (uses protected network '$(basename "$net_uri")') by adding to exclusion map."
						EXCLUSION_MAP["${template_name}"]=1
						found_protected_net=true
						break
					fi
				done
			fi
			[[ "$found_protected_net" == true ]] && continue

			# Check if any Subnetwork name used by the template is in EXCLUSION_MAP
			if [[ -n "$subs_str" ]]; then
				IFS=';' read -ra sub_uris <<<"$subs_str"
				for sub_uri in "${sub_uris[@]}"; do
					if [[ -n "$sub_uri" ]]; then
						local sub_name
						sub_name=$(basename "$sub_uri")
						if [[ -n "$sub_name" ]] && [[ -v EXCLUSION_MAP["$sub_name"] ]]; then
							log "INFO" "Protecting Instance Template '${template_name}' (uses protected subnetwork '${sub_name}') by adding to exclusion map."
							EXCLUSION_MAP["${template_name}"]=1
							break
						fi
					fi
				done
			fi
		done <<<"$templates_data"
	fi

	# Part 8: Protect Networks used by EXCLUDED or NEW Managed Lustre instances.
	log "INFO" "Checking for Managed Lustre instances to protect networks for..."

	local lustre_data
	if ! lustre_data=$(gcloud lustre instances list \
		--project="$PROJECT_ID" \
		--location=- \
		--format="value(name,location,createTime)"); then
		log "WARNING" "Failed to list Managed Lustre instances for network protection."
	else
		while IFS=$'\t' read -r name location create_time; do
			[[ -z "$name" ]] && continue

			# Fetch labels correctly
			local labels_str
			labels_str=$(gcloud lustre instances describe "$name" \
				--project="$PROJECT_ID" \
				--location="$location" \
				--format="value(labels.map())" 2>/dev/null)

			local protect=false
			if is_excluded "$name" "${labels_str:-}"; then
				protect=true
			elif is_newer "$create_time"; then
				protect=true
				log "INFO" "Managed Lustre instance ${name} (created: $create_time) is protected because it was created after cutoff time."
			fi

			if [[ "$protect" == "true" ]]; then
				log "INFO" "Managed Lustre instance ${name} in ${location} is PROTECTED."
				# Add to EXCLUSION_MAP to prevent deletion of the Lustre instance itself
				EXCLUSION_MAP["${name}"]=1
				_protect_deployment_from_labels "${labels_str:-}"

				local network_uri
				network_uri=$(gcloud lustre instances describe "$name" \
					--project="$PROJECT_ID" \
					--location="$location" \
					--format="value(network)" 2>/dev/null)

				if [[ -n "$network_uri" && "$network_uri" != "None" ]]; then
					local full_network_uri="https://www.googleapis.com/compute/v1/${network_uri}"
					_protect_network_resources "Managed Lustre" "$name" "$full_network_uri" ""
				else
					log "WARNING" "Protected Managed Lustre ${name} has no network URI."
				fi
			fi
		done <<<"$lustre_data"
	fi

	# Part 9: Protect deployments associated with EXCLUDED or NEW Storage Buckets.
	log "INFO" "Checking for Storage Buckets to protect..."
	local buckets_protect_data bkt_name bkt_create_time bkt_labels
	if ! buckets_protect_data=$(gcloud storage buckets list --project="$PROJECT_ID" \
		--format="value(name,creation_time,labels.map())"); then
		log "WARNING" "Failed to list Storage Buckets for protection check."
	elif [[ -n "$buckets_protect_data" ]]; then
		while IFS=$'\t' read -r bkt_name bkt_create_time bkt_labels; do
			[[ -z "$bkt_name" ]] && continue
			bkt_name="${bkt_name#gs://}"
			bkt_name="${bkt_name%/}"
			# Skip Google-managed buckets or buckets without Cluster Toolkit labels
			if [[ "${bkt_labels:-}" == *"goog-managed-by="* || "${bkt_labels:-}" == *"goog-cloudbuild-location="* ]]; then
				continue
			fi
			if [[ "${bkt_labels:-}" != *"ghpc_deployment="* && "${bkt_labels:-}" != *"ghpc_module="* && "${bkt_labels:-}" != *"slurm_cluster_name="* ]]; then
				continue
			fi
			local protect=false
			if is_excluded "$bkt_name" "${bkt_labels:-}"; then
				protect=true
			elif is_newer "$bkt_create_time"; then
				protect=true
				log "INFO" "Storage Bucket ${bkt_name} (created: $bkt_create_time) is protected because it was created after cutoff time."
			fi
			if [[ "$protect" == "true" ]]; then
				EXCLUSION_MAP["${bkt_name}"]=1
				_protect_deployment_from_labels "${bkt_labels:-}"
			fi
		done <<<"$buckets_protect_data"
	fi

	log "INFO" "Finished identifying resources to protect."
}

log_exclusion_map() {
	log "INFO" "--- Current Exclusion Map Contents ---"
	if [ ${#EXCLUSION_MAP[@]} -eq 0 ]; then
		log "INFO" "Exclusion map is empty."
		return
	fi
	for key in "${!EXCLUSION_MAP[@]}"; do
		log "INFO" "EXCLUDED: $key"
	done
	log "INFO" "--- End of Exclusion Map ---"
}

log_protected_network_uris() {
	log "INFO" "--- Protected Network URIs ---"
	if [ ${#PROTECTED_NETWORK_URIS[@]} -eq 0 ]; then
		log "INFO" "PROTECTED_NETWORK_URIS map is empty."
		return
	fi
	for key in "${!PROTECTED_NETWORK_URIS[@]}"; do
		log "INFO" "PROTECTED NET URI: $key"
	done
	log "INFO" "--- End of Protected Network URIs ---"
}

# STANDARD RESOURCE PROCESSOR
# Arguments:
#   Label for logging (e.g., "GKE Cluster")
#   Command to list resources (as a string to be eval'd)
#   Scope type for delete command ('zone', 'location', 'region', or 'none')
#   Base delete command components (array)
process_resources() {
	local label="$1"
	local list_command="$2"
	local scope_type="$3" # Should be 'zone' or 'location' or 'region'
	shift 3
	local -a delete_command_base=("$@")

	log "INFO" "--- Processing: $label ---"

	local resources
	if ! resources=$(eval "$list_command"); then
		log "ERROR" "Failed to list $label"
		((ERROR_COUNT++)) || true
		return 0
	fi

	if [[ -z "$resources" ]]; then
		log "INFO" "No $label found matching criteria."
		return 0
	fi

	local count=0
	while IFS=$'\t' read -r name scope labels_str; do
		[[ -z "$name" ]] && continue
		log "DEBUG" "Processing line: name='${name}', scope='${scope}', labels_str='${labels_str}'"

		if ! is_excluded "$name" "${labels_str:-}"; then
			local -a cmd=("${delete_command_base[@]}")
			cmd+=("$name")
			cmd+=("--quiet")
			if [[ "$scope_type" != "none" && -n "$scope" ]]; then
				cmd+=("--$scope_type=$scope")
			fi

			execute_delete "$label" "$name" "($scope)" "${cmd[@]}"
			((count++)) || true
		fi
	done <<<"$resources"
	log "INFO" "Finished processing $label. Actioned $count resources."
}

# SPECIFIC RESOURCE HANDLERS

process_addresses() {
	log "INFO" "--- Processing: Compute Addresses ---"
	local regional_addresses
	# Process Regional Addresses
	if ! regional_addresses=$(gcloud compute addresses list --project="$PROJECT_ID" \
		--filter="creationTimestamp < '$CUTOFF_TIME' AND region:*" \
		--format="value(name,region.basename(),status,labels.map())" | sort); then
		log "ERROR" "Failed to list Regional Addresses."
		((ERROR_COUNT++)) || true
	else
		while IFS=$'\t' read -r name region status labels_str; do
			[[ -z "$name" ]] && continue
			if ! is_excluded "$name" "${labels_str:-}"; then
				if [[ "$status" == "IN_USE" ]]; then
					log "SKIP" "Skipping IN_USE Regional Address $name ($region)."
					continue
				fi
				execute_delete "Regional Address" "$name" "($region)" \
					gcloud compute addresses delete "$name" --project="$PROJECT_ID" --region="$region" --quiet
			fi
		done <<<"$regional_addresses"
	fi

	# Process Global Addresses
	local global_addresses
	if ! global_addresses=$(gcloud compute addresses list --project="$PROJECT_ID" \
		--filter="creationTimestamp < '$CUTOFF_TIME' AND NOT region:*" \
		--format="value(name, status, network.basename(), purpose, labels.map())" | sort); then
		log "ERROR" "Failed to list Global Addresses."
		((ERROR_COUNT++)) || true
	else
		while IFS=$'\t' read -r name status network_name purpose labels_str; do
			[[ -z "$name" ]] && continue
			if ! is_excluded "$name" "${labels_str:-}"; then
				if [[ "$status" == "IN_USE" ]]; then
					log "SKIP" "Skipping IN_USE Global Address $name."
					continue
				fi

				# If it is a VPC peering address, try to clean up the peering first
				if [[ "$purpose" == "VPC_PEERING" && -n "$network_name" ]]; then
					# If the network does NOT exist, the peering is dangling and we must delete it.
					# (If the network exists, it will be cleaned up in Phase 4 which also deletes its peering).
					if ! gcloud compute networks describe "$network_name" --project="$PROJECT_ID" >/dev/null 2>&1; then
						log "INFO" "Detected dangling PSA address $name for deleted network $network_name. Cleaning up peering..."
						gcloud services vpc-peerings delete \
							--service=servicenetworking.googleapis.com \
							--network="$network_name" \
							--project="$PROJECT_ID" \
							--quiet >/dev/null 2>&1 || true
					fi
				fi

				execute_delete "Global Address" "$name" "(Global)" \
					gcloud compute addresses delete "$name" --project="$PROJECT_ID" --global --quiet
			fi
		done <<<"$global_addresses"
	fi
}

process_iam_deleted_members() {
	log "INFO" "--- Processing: IAM Role Bindings for Deleted Service Accounts (Bulk) ---"

	# Run the python bulk script inline
	if ! python3 - "$PROJECT_ID" "$DRY_RUN" <<'EOF'
import json, os, subprocess, sys, tempfile

project_id = sys.argv[1]
dry_run = sys.argv[2].lower() == "true"

try:
    # 1. Fetch the current IAM policy
    res = subprocess.run(["gcloud", "projects", "get-iam-policy", project_id, "--format=json"], capture_output=True, text=True)
    if res.returncode != 0:
        print("ERROR: Failed to get IAM policy:", res.stderr)
        sys.exit(1)

    policy = json.loads(res.stdout)

    # 2. Clean up bindings
    original_member_count = 0
    cleaned_member_count = 0
    removed_members = []

    new_bindings = []
    for binding in policy.get("bindings", []):
        role = binding.get("role")
        members = binding.get("members", [])
        original_member_count += len(members)
        
        cleaned_members = []
        for m in members:
            if m.startswith("deleted:serviceAccount:"):
                removed_members.append((role, m))
            else:
                cleaned_members.append(m)
                
        if cleaned_members:
            binding["members"] = cleaned_members
            new_bindings.append(binding)
            cleaned_member_count += len(cleaned_members)

    policy["bindings"] = new_bindings
    removed_count = len(removed_members)
    print(f"Original member bindings: {original_member_count}")
    print(f"Cleaned member bindings: {cleaned_member_count}")
    print(f"Deleted service account bindings to remove: {removed_count}")

    if removed_count == 0:
        print("No deleted service accounts found in IAM policy. Nothing to do.")
        sys.exit(0)

    # 3. Apply or show changes
    if dry_run:
        print(f"[DRY-RUN] Would remove {removed_count} deleted service account bindings.")
        print("Sample bindings to remove:")
        for r, m in removed_members[:10]:
            print(f"  - Role: {r}, Member: {m}")
    else:
        print(f"Applying bulk IAM policy update to remove {removed_count} bindings...")
        temp_name = None
        try:
            with tempfile.NamedTemporaryFile(mode="w", suffix=".json", delete=False) as f:
                temp_name = f.name
                json.dump(policy, f)
                
            res2 = subprocess.run(["gcloud", "projects", "set-iam-policy", project_id, temp_name, "--format=json"], capture_output=True, text=True)
            if res2.returncode != 0:
                print("ERROR: Failed to set IAM policy:", res2.stderr)
                sys.exit(1)
            print("SUCCESS: Successfully removed all deleted service accounts from IAM policy in bulk!")
        finally:
            if temp_name and os.path.exists(temp_name):
                os.remove(temp_name)
except Exception as e:
    print(f"ERROR: An unexpected error occurred: {e}")
    sys.exit(1)
EOF
	then
		log "ERROR" "Bulk IAM cleanup failed."
		((ERROR_COUNT++)) || true
	else
		log "INFO" "Finished bulk processing of IAM deleted members."
	fi
}

process_service_accounts() {
	log "INFO" "--- Processing: Service Accounts ---"
	local sas_data
	if ! sas_data=$(gcloud iam service-accounts list --project="$PROJECT_ID" --format="value(email,displayName)"); then
		log "ERROR" "Failed to list Service Accounts."
		((ERROR_COUNT++)) || true
		return 0
	fi
	if [[ -z "$sas_data" ]]; then
		log "INFO" "No service accounts found."
		return 0
	fi

	local count=0
	while IFS=$'\t' read -r email _; do
		[[ -z "$email" ]] && continue

		local username="${email%%@*}"

		# Safety filter: only process service accounts matching integration test patterns
		if [[ "$username" != *-compute && "$username" != *-compute2 && "$username" != *-controller && "$username" != *-ctrl && "$username" != *-login && "$username" != *-builder && "$username" != *-tpu && "$username" != *-vm && "$username" != *-sa && "$username" != dummy-* && "$username" != test-* ]]; then
			log "SKIP" "Service Account $email does not match known test patterns. Skipping to prevent accidental deletion."
			continue
		fi

		# Check if the service account is protected/excluded
		local protected=false

		# 1. Check if the full email or the username part is directly in EXCLUSION_MAP
		if [[ -n "${EXCLUSION_MAP[${email}]:-}" || -n "${EXCLUSION_MAP[${username}]:-}" ]]; then
			protected=true
		fi

		# 2. Check if any protected resource name (keys of EXCLUSION_MAP) is a substring of the email
		if [[ "$protected" == "false" ]]; then
			local protected_name
			for protected_name in "${!EXCLUSION_MAP[@]}"; do
				if [[ "$email" == *"$protected_name"* ]]; then
					protected=true
					log "DEBUG" "Service Account $email is protected because it contains protected resource name: $protected_name"
					break
				fi
			done
		fi

		# 3. Check if username contains any active Cloud Build prefix
		if [[ "$protected" == "false" ]]; then
			local build_prefix
			for build_prefix in "${!ACTIVE_BUILD_PREFIXES[@]}"; do
				if [[ "$username" == *"$build_prefix"* ]]; then
					protected=true
					log "DEBUG" "Service Account $email is protected because it matches active Cloud Build prefix: $build_prefix"
					break
				fi
			done
		fi

		# 4. Check if username matches a protected deployment
		if [[ "$protected" == "false" ]]; then
			local deployment
			for deployment in "${!PROTECTED_DEPLOYMENTS[@]}"; do
				if [[ "$username" == "$deployment" || "$username" == "${deployment}-"* ]]; then
					protected=true
					log "DEBUG" "Service Account $email is protected because it belongs to protected deployment: $deployment"
					break
				fi
			done
		fi

		# 5. If not protected, delete it
		if [[ "$protected" == "false" ]]; then
			execute_delete "Service Account" "$email" "" \
				gcloud iam service-accounts delete "$email" --project="$PROJECT_ID" --quiet
			((count++)) || true
		fi
	done <<<"$sas_data"
	log "INFO" "Finished processing Service Accounts. $count service accounts actioned."
}

process_custom_roles() {
	log "INFO" "--- Processing: Custom IAM Roles ---"
	local roles_data
	if ! roles_data=$(gcloud iam roles list --project="$PROJECT_ID" --format="value(name,description)"); then
		log "ERROR" "Failed to list custom IAM roles."
		((ERROR_COUNT++)) || true
		return 0
	fi
	if [[ -z "$roles_data" ]]; then
		log "INFO" "No custom IAM roles found."
		return 0
	fi

	local count=0
	while IFS=$'\t' read -r name description; do
		[[ -z "$name" ]] && continue

		local role_id="${name##*/}"

		# Safety filter: only roles generated by community/modules/iam/service-account-profiles,
		# whose id is <deployment_name>.<name>[.<role_id_suffix>][.scoped] (dashes as underscores)
		# and whose description the module sets.
		if [[ ! "$role_id" =~ ^[a-z0-9_]+(\.[a-z0-9_]+){1,3}$ ]] ||
			[[ "$description" != "Least-privilege permissions for "* && "$description" != "Custom least-privilege permissions: "* ]]; then
			log "SKIP" "Custom role $role_id was not generated by service-account-profiles. Skipping to prevent accidental deletion."
			continue
		fi

		local protected=false
		if [[ -n "${EXCLUSION_MAP[${role_id}]:-}" ]]; then
			protected=true
		else
			for protected_name in "${!EXCLUSION_MAP[@]}"; do
				# Role ids carry the deployment name with dashes replaced by underscores.
				if [[ "$role_id" == *"${protected_name//-/_}"* ]]; then
					protected=true
					log "DEBUG" "Custom role $role_id is protected because it contains protected resource name: $protected_name"
					break
				fi
			done
		fi

		if [[ "$protected" == "false" ]]; then
			execute_delete "Custom IAM Role" "$role_id" "" \
				gcloud iam roles delete "$role_id" --project="$PROJECT_ID" --quiet
			((count++)) || true
		fi
	done <<<"$roles_data"
	log "INFO" "Finished processing custom IAM roles. $count custom roles actioned."
}

process_vm_images() {
	log "INFO" "--- Processing: VM Images ---"
	local images
	if ! images=$(gcloud compute images list --project="$PROJECT_ID" --no-standard-images \
		--filter="creationTimestamp < '$CUTOFF_TIME_IMAGES'" \
		--format="value(name,labels.map())"); then
		log "ERROR" "Failed to list VM images"
		((ERROR_COUNT++)) || true
		return 0
	fi
	if [[ -z "$images" ]]; then
		log "INFO" "No custom VM images found matching criteria."
		return 0
	fi

	local count=0
	while IFS=$'\t' read -r name labels_str; do
		[[ -z "$name" ]] && continue
		if ! is_excluded "$name" "${labels_str:-}"; then
			execute_delete "VM Image" "$name" "" \
				gcloud compute images delete "$name" --project="$PROJECT_ID" --quiet
			((count++)) || true
		fi
	done <<<"$images"
	log "INFO" "Finished processing VM Images. $count images actioned."
}

process_docker_images() {
	log "INFO" "--- Processing: Docker Images for 'test-runner' in Artifact Registry ---"
	local cutoff_date
	cutoff_date=$(date -u -d "14 days ago" '+%Y-%m-%dT%H:%M:%SZ')
	local cutoff_seconds
	if ! cutoff_seconds=$(date -u -d "$cutoff_date" +%s); then
		log "ERROR" "Failed to calculate cutoff seconds for Docker image cleanup."
		((ERROR_COUNT++)) || true
		return 0
	fi
	local location="us-central1"
	local repo_name="hpc-toolkit-repo"
	local package_name="test-runner"
	local full_package_url="${location}-docker.pkg.dev/${PROJECT_ID}/${repo_name}/${package_name}"

	local images_output
	if ! images_output=$(gcloud artifacts docker images list "$full_package_url" --format="csv[no-heading](uri,updateTime)" --sort-by="updateTime" 2>/dev/null); then
		log "WARNING" "Failed to list Docker images for $full_package_url. Repository might not exist or be empty."
		return 0
	fi
	if [[ -z "$images_output" ]]; then
		log "INFO" "No Docker image versions found for $package_name in $full_package_url."
		return 0
	fi

	local count=0
	while IFS=, read -r full_image_ref update_time; do
		if [[ -z "$full_image_ref" || -z "$update_time" || "$full_image_ref" != *"@sha256:"* ]]; then continue; fi

		local image_seconds
		if ! image_seconds=$(date -u -d "$update_time" +%s 2>/dev/null); then
			log "WARNING" "Could not parse update time '$update_time' for Docker image $full_image_ref."
			continue
		fi

		if [[ $image_seconds -lt $cutoff_seconds ]]; then
			if ! is_excluded "$package_name" && ! is_excluded "$full_image_ref"; then
				execute_delete "Docker Image Version" "$full_image_ref" "(Updated: $update_time)" \
					gcloud artifacts docker images delete "$full_image_ref" --project="$PROJECT_ID" --delete-tags --quiet
				((count++)) || true
			else
				log "SKIP" "Docker Image Version: $full_image_ref - Skipped because package/repo is protected."
			fi
		fi
	done <<<"$images_output"
	log "INFO" "Finished processing Docker Images. $count versions actioned."
}

process_filestore() {
	log "INFO" "--- Processing: Filestore Instances ---"
	local fs_data
	# Get filestore instance name, location, labels, and network URI
	if ! fs_data=$(gcloud filestore instances list --project="$PROJECT_ID" --filter="createTime < '$CUTOFF_TIME'" \
		--format="value(name.segment(5), name.segment(3), networks[0].network, labels.map())"); then
		log "ERROR" "Failed to list Filestore instances."
		((ERROR_COUNT++)) || true
		return 0
	fi
	if [[ -z "$fs_data" ]]; then
		log "INFO" "No Filestore instances found matching criteria (older than $CUTOFF_TIME)."
		return 0
	fi

	local count=0
	while IFS=$'\t' read -r name location network_uri labels_str; do
		name=$(echo "$name" | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//')
		location=$(echo "$location" | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//')
		network_uri=$(echo "$network_uri" | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//')

		if [[ -z "$name" || "$name" == "None" || -z "$location" || "$location" == "None" ]]; then
			log "WARNING" "Could not extract valid name or location for a Filestore instance from list output."
			continue
		fi
		log "DEBUG" "Filestore $name: Checking network URI: '$network_uri'"
		# Protect Filestore if its network is used by any protected VM
		local network_basename full_network_uri
		network_basename=$(basename "$network_uri")
		full_network_uri="https://www.googleapis.com/compute/v1/projects/${PROJECT_ID}/global/networks/${network_basename}"

		if [[ -n "${network_uri}" && -n "${PROTECTED_NETWORK_URIS[${full_network_uri}]:-}" ]]; then
			if [[ -z "${EXCLUSION_MAP[${name}]:-}" ]]; then
				log "SKIP" "Filestore $name ($location) on PROTECTED network $network_basename (URI: $full_network_uri)"
				EXCLUSION_MAP["${name}"]=1
			fi
			continue
		else
			if [[ -n "${network_uri}" ]]; then
				log "DEBUG" "Filestore $name: Network URI '$full_network_uri' not found in PROTECTED_NETWORK_URIS."
			else
				log "DEBUG" "Filestore $name: Network URI is empty."
			fi
		fi

		if ! is_excluded "$name" "${labels_str:-}"; then
			log "INFO" "Processing Filestore instance for potential deletion: $name in $location"

			if [[ "$DRY_RUN" == "true" ]]; then
				log "DRY-RUN" "Would disable deletion protection on Filestore: $name ($location)"
				log "DRY-RUN" "Would delete Filestore: $name ($location)"
				((count++)) || true
			else
				log "EXECUTE" "Attempting to disable deletion protection on Filestore: $name ($location)"
				local -a disable_cmd=(
					"gcloud" "filestore" "instances" "update" "$name"
					"--location=$location"
					"--project=$PROJECT_ID"
					"--no-deletion-protection"
					"--quiet"
				)
				if ! "${disable_cmd[@]}"; then
					log "WARNING" "Failed to disable deletion protection for Filestore $name. This might be okay if it was already disabled or the instance is not in a state to be updated. Continuing with delete attempt."
				else
					log "INFO" "Deletion protection disabled for Filestore $name."
				fi

				log "EXECUTE" "Deleting Filestore: $name ($location)"
				local -a delete_cmd=(
					"gcloud" "filestore" "instances" "delete" "$name"
					"--project=$PROJECT_ID"
					"--location=$location"
					"--quiet"
					"--force"
				)
				if "${delete_cmd[@]}"; then
					log "SUCCESS" "Successfully deleted Filestore $name"
					((count++)) || true
				else
					log "ERROR" "Failed to delete Filestore $name"
					((ERROR_COUNT++)) || true
				fi
			fi
		fi
	done <<<"$fs_data"
	log "INFO" "Finished processing Filestore Instances. $count instances actioned."
}

process_lustre_instances() {
	log "INFO" "--- Processing: Managed Lustre Instances ---"

	local lustre_list
	if ! lustre_list=$(gcloud lustre instances list \
		--project="$PROJECT_ID" \
		--location=- \
		--filter="createTime < '$CUTOFF_TIME'" \
		--format="value(name,location)"); then
		log "ERROR" "Failed to list Managed Lustre instances."
		((ERROR_COUNT++)) || true
		return 0
	fi

	if [[ -z "$lustre_list" ]]; then
		log "INFO" "No Managed Lustre instances found matching criteria (older than $CUTOFF_TIME)."
		return 0
	fi

	local count=0

	while IFS=$'\t' read -r name location network_uri; do
		[[ -z "$name" ]] && continue

		log "DEBUG" "Processing Lustre: $name ($location)"

		# Fetch labels properly using describe
		local labels_str
		labels_str=$(gcloud lustre instances describe "$name" \
			--project="$PROJECT_ID" \
			--location="$location" \
			--format="value(labels.map())" 2>/dev/null)

		log "DEBUG" "Lustre $name labels: '${labels_str:-}'"

		# Check exclusion by name OR label
		if is_excluded "$name" "${labels_str:-}"; then
			log "SKIP" "Lustre $name is excluded by name or label."

			# Fetch network using describe (SAFE METHOD)

			local network_uri
			network_uri=$(gcloud lustre instances describe "$name" \
				--project="$PROJECT_ID" \
				--location="$location" \
				--format="value(network)" 2>/dev/null)

			if [[ -n "$network_uri" && "$network_uri" != "None" ]]; then
				local full_network_uri="https://www.googleapis.com/compute/v1/${network_uri}"
				_protect_network_resources "Managed Lustre" "$name" "$full_network_uri" ""
			fi
			continue
		fi

		# Not excluded → delete
		execute_delete "Managed Lustre Instance" "$name" "($location)" \
			gcloud lustre instances delete "$name" \
			--project="$PROJECT_ID" \
			--location="$location" \
			--quiet

		((count++)) || true

	done <<<"$lustre_list"

	log "INFO" "Finished processing Managed Lustre Instances. $count instances actioned."
}

process_storage_buckets() {
	log "INFO" "--- Processing: Storage Buckets ---"
	local buckets_data name location creation_time labels_str protected build_prefix deployment delete_err cache_ids cache_id
	if ! buckets_data=$(gcloud storage buckets list --project="$PROJECT_ID" \
		--filter="creation_time < '$CUTOFF_TIME'" \
		--sort-by=name \
		--format="value(name,location,creation_time,labels.map())"); then
		log "ERROR" "Failed to list Storage Buckets."
		((ERROR_COUNT++)) || true
		return 0
	fi

	if [[ -z "$buckets_data" ]]; then
		log "INFO" "No Storage Buckets found matching criteria (older than $CUTOFF_TIME)."
		return 0
	fi

	local count=0
	while IFS=$'\t' read -r name location creation_time labels_str; do
		[[ -z "$name" ]] && continue
		name="${name#gs://}"
		name="${name%/}"

		# 1. Safety filter: Never delete Google-managed buckets, and only delete buckets carrying Cluster Toolkit labels
		if [[ "${labels_str:-}" == *"goog-managed-by="* || "${labels_str:-}" == *"goog-cloudbuild-location="* ]]; then
			log "SKIP" "Storage Bucket $name is Google-managed (${labels_str}). Skipping."
			continue
		fi
		if [[ "${labels_str:-}" != *"ghpc_deployment="* && "${labels_str:-}" != *"ghpc_module="* && "${labels_str:-}" != *"slurm_cluster_name="* ]]; then
			log "SKIP" "Storage Bucket $name does not carry Cluster Toolkit labels. Skipping."
			continue
		fi

		# 2. Cutoff time check (defense-in-depth on top of --filter)
		if is_newer "$creation_time"; then
			log "SKIP" "Storage Bucket $name (created: $creation_time) was created after cutoff time."
			continue
		fi

		# 3. Direct exclusion map check & 'time-to-live' label check
		if is_excluded "$name" "${labels_str:-}"; then
			continue
		fi

		# 4. Extract deployment label for active build prefix check
		deployment=$(_get_deployment_from_labels "${labels_str:-}") || true

		# 5. Check if bucket name or deployment matches any active Cloud Build prefix
		protected=false
		for build_prefix in "${!ACTIVE_BUILD_PREFIXES[@]}"; do
			if [[ "$name" == *"$build_prefix"* || "${deployment:-}" == *"$build_prefix"* ]]; then
				protected=true
				log "SKIP" "Storage Bucket $name matches active Cloud Build prefix: $build_prefix"
				break
			fi
		done

		if [[ "$protected" == "false" ]]; then
			if [[ "$DRY_RUN" == "true" ]]; then
				log "DRY-RUN" "Would delete Storage Bucket: $name ($location)"
				log "DRY-RUN" "Command: gcloud storage rm --recursive gs://$name --project=$PROJECT_ID --quiet"
				((count++)) || true
			else
				log "EXECUTE" "Deleting Storage Bucket: $name ($location)"
				if delete_err=$(gcloud storage rm --recursive "gs://$name" --project="$PROJECT_ID" --quiet 2>&1); then
					log "SUCCESS" "Successfully deleted Storage Bucket: $name"
					((count++)) || true
				elif [[ "${delete_err,,}" == *"anywhere cache"* || "${delete_err,,}" == *"anywhere_cache"* || "${delete_err,,}" == *"retention"* || "${delete_err,,}" == *"hold"* ]]; then
					if cache_ids=$(gcloud storage buckets anywhere-caches list "gs://$name" --project="$PROJECT_ID" --format="value(id)" 2>/dev/null) && [[ -n "$cache_ids" ]]; then
						while IFS= read -r cache_id; do
							[[ -z "$cache_id" ]] && continue
							log "INFO" "Disabling Anywhere Cache '${name}/${cache_id##*/}' on Storage Bucket $name for next cleanup cycle..."
							gcloud storage buckets anywhere-caches disable "${name}/${cache_id##*/}" --project="$PROJECT_ID" --quiet >/dev/null 2>&1 || true
						done <<<"$cache_ids"
					fi
					log "WARNING" "Skipping Storage Bucket $name (blocked by Anywhere Cache or retention lock; will retry on next scheduled run): ${delete_err}"
				else
					log "ERROR" "Failed to delete Storage Bucket: $name (${delete_err})"
					((ERROR_COUNT++)) || true
				fi
			fi
		fi
	done <<<"$buckets_data"
	log "INFO" "Finished processing Storage Buckets. $count buckets actioned."
}

process_storage_pools() {
	log "INFO" "--- Processing: Hyperdisk Storage Pools ---"
	local pools_data name zone creation_time build_prefix deployment
	if ! pools_data=$(gcloud compute storage-pools list --project="$PROJECT_ID" \
		--filter="creationTimestamp < '$CUTOFF_TIME'" \
		--sort-by=name \
		--format="value(name,zone.basename(),creationTimestamp)"); then
		log "ERROR" "Failed to list Hyperdisk Storage Pools."
		((ERROR_COUNT++)) || true
		return 0
	fi

	if [[ -z "$pools_data" ]]; then
		log "INFO" "No Hyperdisk Storage Pools found matching criteria (older than $CUTOFF_TIME)."
		return 0
	fi

	local count=0
	while IFS=$'\t' read -r name zone creation_time; do
		[[ -z "$name" || -z "$zone" ]] && continue

		# Safety filter: only delete build-scoped pools created by gke-storage.yaml.
		# Static test-pool-balanced and test-pool-throughput pools do not match and are preserved.
		if [[ ! "$name" =~ ^test-pool-(balanced|throughput)-([a-z0-9]{6})$ ]]; then
			log "SKIP" "Storage Pool $name ($zone) is not a build-scoped test pool. Skipping."
			continue
		fi
		build_prefix="${BASH_REMATCH[2]}"

		# Defense-in-depth cutoff check on top of --filter (storage pools do not support TTL labels).
		if is_newer "$creation_time"; then
			log "SKIP" "Storage Pool $name (created: $creation_time) was created after cutoff time."
			continue
		fi

		if is_excluded "$name"; then
			continue
		fi

		# Protect pools whose matching deployment is protected (e.g. active time-to-live label or cutoff).
		deployment="gke-storage-${build_prefix}"
		if [[ -n "${PROTECTED_DEPLOYMENTS[${deployment}]:-}" ]]; then
			log "SKIP" "Storage Pool $name ($zone) belongs to protected deployment '${deployment}'."
			continue
		fi

		# Protect pools belonging to an ongoing (QUEUED or WORKING) Cloud Build.
		if [[ -n "${ACTIVE_BUILD_PREFIXES[${build_prefix}]:-}" ]]; then
			log "SKIP" "Storage Pool $name ($zone) matches active Cloud Build prefix: ${build_prefix}"
			continue
		fi

		execute_delete "Hyperdisk Storage Pool" "$name" "($zone)" \
			gcloud compute storage-pools delete "$name" --project="$PROJECT_ID" --zone="$zone" --quiet
		((count++)) || true
	done <<<"$pools_data"
	log "INFO" "Finished processing Hyperdisk Storage Pools. $count storage pools actioned."
}

process_subnetworks() {
	log "INFO" "--- Processing: Subnetworks ---"
	local subnets
	if ! subnets=$(gcloud compute networks subnets list --project="$PROJECT_ID" --filter="creationTimestamp < '$CUTOFF_TIME'" --format="value(name,region.basename(),network)"); then
		log "ERROR" "Failed to list Subnetworks."
		((ERROR_COUNT++)) || true
		return 0
	fi

	local count=0
	while IFS=$'\t' read -r name region network_uri; do
		[[ -z "$name" ]] && continue
		local network_name
		network_name=$(basename "$network_uri")
		if [[ "$network_name" == "default" ]]; then
			log "SKIP" "Skipping Subnetwork $name as it belongs to the 'default' network."
			continue
		fi

		if [[ -n "${EXCLUSION_MAP[${network_name}]:-}" ]]; then
			log "SKIP" "Subnetwork: $name - Skipping deletion, as its network '${network_name}' is protected."
			continue
		fi
		if [[ -n "${EXCLUSION_MAP[${name}]:-}" ]]; then
			log "SKIP" "Subnetwork: $name - Skipping deletion, found in exclusion map."
			continue
		fi

		if ! is_excluded "$name"; then
			execute_delete "Subnetwork" "$name" "($region)" \
				gcloud compute networks subnets delete "$name" --project="$PROJECT_ID" --region="$region" --quiet
			((count++)) || true
		fi
	done <<<"$subnets"
	log "INFO" "Finished processing Subnetworks. $count subnetworks actioned."
}

process_networks() {
	log "INFO" "--- Processing: VPC Networks ---"
	local networks
	if ! networks=$(gcloud compute networks list --project="$PROJECT_ID" --filter="creationTimestamp < '$CUTOFF_TIME'" --format="value(name,selfLink)"); then
		log "ERROR" "Failed to list VPC Networks."
		((ERROR_COUNT++)) || true
		return 0
	fi

	local count=0
	while IFS=$'\t' read -r name self_link; do
		[[ -z "$name" || "$name" == "default" || $(is_excluded "$name") ]] && continue

		# Delete Service Networking connections (Private Service Access vpc peerings)
		# We check if a peering exists first to avoid false-alarm error counts.
		if gcloud compute networks describe "$name" --project="$PROJECT_ID" --format="value(peerings[].name)" 2>/dev/null | grep -q "servicenetworking-googleapis-com"; then
			execute_delete "Service Networking Connection" "servicenetworking.googleapis.com" "on network $name" \
				gcloud services vpc-peerings delete \
				--service=servicenetworking.googleapis.com \
				--network="$name" \
				--project="$PROJECT_ID" \
				--quiet
		fi

		gcloud compute routes list --project="$PROJECT_ID" --filter="network=\"$self_link\"" --format="value(name)" 2>/dev/null | while IFS= read -r r; do
			if [[ -n "$r" ]] && ! is_excluded "$r"; then
				execute_delete "Dependent Route" "$r" "" \
					gcloud compute routes delete "$r" --project="$PROJECT_ID" --quiet
			fi
		done || true
		# Delete dependent firewall rules
		gcloud compute firewall-rules list --project="$PROJECT_ID" --filter="network=\"$self_link\"" --format="value(name)" 2>/dev/null | while IFS= read -r r; do
			if [[ -n "$r" ]] && ! is_excluded "$r"; then
				execute_delete "Dependent Firewall Rule" "$r" "" \
					gcloud compute firewall-rules delete "$r" --project="$PROJECT_ID" --quiet
			fi
		done || true
		# Delete the network itself
		execute_delete "Network" "$name" "" \
			gcloud compute networks delete "$name" --project="$PROJECT_ID" --quiet
		((count++)) || true
	done <<<"$networks"
	log "INFO" "Finished processing VPC Networks. $count networks actioned."
}

process_routers() {
	log "INFO" "--- Processing: Cloud Routers ---"
	local routers
	if ! routers=$(gcloud compute routers list --project="$PROJECT_ID" \
		--filter="creationTimestamp < '$CUTOFF_TIME'" \
		--format="value(name,region.basename(),network,labels.map())" | sort); then
		log "ERROR" "Failed to list Cloud Routers."
		((ERROR_COUNT++)) || true
		return 0
	fi
	if [[ -z "$routers" ]]; then
		log "INFO" "No Cloud Routers found matching criteria (older than $CUTOFF_TIME)."
		return 0
	fi

	local count=0
	while IFS=$'\t' read -r name region network_uri labels_str; do
		[[ -z "$name" ]] && continue

		local network_name
		network_name=$(basename "$network_uri")
		if [[ -n "${EXCLUSION_MAP[${network_name}]:-}" ]]; then
			log "SKIP" "Cloud Router $name - Network $network_name is protected."
			continue
		fi

		if ! is_excluded "$name" "${labels_str:-}"; then
			execute_delete "Cloud Router" "$name" "($region)" \
				gcloud compute routers delete "$name" --project="$PROJECT_ID" --region="$region" --quiet
			((count++)) || true
		fi
	done <<<"$routers"
	log "INFO" "Finished processing Cloud Routers. $count routers actioned."
}

# MAIN EXECUTION

main() {
	log "INFO" "STARTING RESOURCE CLEANUP for project: $PROJECT_ID"
	log "INFO" "Resource Creation Time Cutoff (General): $CUTOFF_TIME"
	log "INFO" "Resource Creation Time Cutoff (Images): $CUTOFF_TIME_IMAGES"
	log "INFO" "DRY_RUN mode: $DRY_RUN"
	log "INFO" "Exclusion File GCS Path: $EXCLUSION_FILE"

	check_dependencies
	load_exclusions
	populate_protected_resources
	log_protected_network_uris # Log the protected network URIs for debugging
	log_exclusion_map          # Log the final exclusion map for debugging

	# --- Phase 1: High Level Compute Resources (Clusters, TPUs, Instances) ---
	log "INFO" "--- PHASE 1: Deleting high-level compute resources ---"
	process_resources "GKE Cluster" \
		"gcloud container clusters list --project=\"$PROJECT_ID\" --filter=\"createTime < '$CUTOFF_TIME'\" --format=\"value(name,location,resourceLabels.map())\" | sort" \
		"location" \
		"gcloud" "container" "clusters" "delete" "--project=$PROJECT_ID"

	process_resources "TPU VM" \
		"gcloud compute tpus tpu-vm list --project=\"$PROJECT_ID\" --filter=\"createTime < '$CUTOFF_TIME'\" --zone - --format=\"value(name,ZONE,labels.map())\" | sort" \
		"zone" \
		"gcloud" "compute" "tpus" "tpu-vm" "delete" "--project=$PROJECT_ID"

	process_resources "Compute Instance" \
		"gcloud compute instances list --project=\"$PROJECT_ID\" --filter=\"creationTimestamp < '$CUTOFF_TIME'\" --format=\"value(name,zone.basename(),labels.map())\" | sort" \
		"zone" \
		"gcloud" "compute" "instances" "delete" "--project=$PROJECT_ID" "--delete-disks=all"
	process_filestore
	process_lustre_instances

	# --- Phase 2: Images & Artifacts (VM Images, Docker Images, Instance Templates) ---
	log "INFO" "--- PHASE 2: Deleting Images and Artifacts ---"
	process_vm_images
	process_docker_images
	process_resources "Instance Template" \
		"gcloud compute instance-templates list --project=\"$PROJECT_ID\" --filter=\"creationTimestamp < '$CUTOFF_TIME'\" --format=\"value(name,'global',labels.map())\" | sort" \
		"none" \
		"gcloud" "compute" "instance-templates" "delete" "--project=$PROJECT_ID"

	# --- Phase 3: Network Infrastructure (Routers, Addresses, Disks) ---
	# Disks are here because they might be detached after instances are deleted.
	log "INFO" "--- PHASE 3: Deleting Network Infrastructure and Disks ---"
	process_routers
	process_addresses
	process_resources "Zonal Disk" \
		"gcloud compute disks list --project=\"$PROJECT_ID\" --filter=\"creationTimestamp < '$CUTOFF_TIME' AND zone:*\" --format=\"value(name,zone.basename(),labels.map())\" | sort" \
		"zone" \
		"gcloud" "compute" "disks" "delete" "--project=$PROJECT_ID"

	# --- Phase 4: Networking Hierarchies (Subnetworks, Networks) ---
	log "INFO" "--- PHASE 4: Deleting Networking Hierarchies ---"
	process_subnetworks
	process_networks # This also handles dependent firewalls and routes

	# --- Phase 5: IAM Cleanup ---
	log "INFO" "--- PHASE 5: Cleaning up IAM Policy Bindings ---"
	populate_active_build_exclusions
	process_service_accounts
	process_custom_roles
	process_iam_deleted_members

	# --- Phase 6: Storage Buckets Cleanup ---
	log "INFO" "--- PHASE 6: Deleting Storage Buckets ---"
	process_storage_buckets
	process_storage_pools

	log "INFO" "CLEANUP RUN FINISHED for project: $PROJECT_ID"

	if [[ $ERROR_COUNT -gt 0 ]]; then
		log "WARNING" "Finished with $ERROR_COUNT errors during execution."
		exit 1
	else
		log "SUCCESS" "Finished successfully with 0 errors."
		exit 0
	fi
}

main
