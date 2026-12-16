#! /bin/bash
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

################################################################################
#                                                                              #
#                 Google Cluster Toolkit FrontEnd teardown script                  #
#                                                                              #
################################################################################

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" &>/dev/null && pwd)

#
#
#
delete_service_account() {

	local project=${1}
	local server_name=${2}
	local service_account="${server_name}-tkfe-sa"
	local ready

	# -- If no detected service account, just return ok
	if ! bash "${SCRIPT_DIR}/script/service_account.sh" check \
		"${project}" "${service_account}"; then
		return 0
	fi

	echo "  Service account found: ${service_account}"
	read -r -p "           Delete [y/N] > " ready
	case "$ready" in
	[Yy]*)
		if ! bash "${SCRIPT_DIR}/script/service_account.sh" delete \
			"${project}" "${service_account}"; then
			echo ""
			echo "  Error: Failed to delete service account"
			echo "         Please manually check and clean up using gcloud"
			echo ""
			return 1
		else
			echo "  Deleted"
			return 0
		fi
		;;
	*)
		return 0
		;;
	esac
}

#
# Safety-net removal of the terraform-managed server service account
# (<dname>-fe-sa). terraform destroy normally deletes it; this catches the
# case where a partial or aborted destroy leaves it behind, which would
# otherwise block a later redeploy that reuses the same deployment name.
#
cleanup_server_service_account() {

	local project=${1}
	local server_name=${2}
	local service_account="${server_name}-fe-sa"

	if ! bash "${SCRIPT_DIR}/script/service_account.sh" check \
		"${project}" "${service_account}"; then
		return 0
	fi

	echo "  Removing leftover service account: ${service_account}"
	if ! bash "${SCRIPT_DIR}/script/service_account.sh" delete \
		"${project}" "${service_account}"; then
		echo "  Warning: Failed to delete ${service_account}; please check with gcloud"
	fi
	return 0
}

#
#
tfdestroy() {

	# All action happens in tf subdirectory
	(
		cd tf

		# -- Start the deployment using Terraform
		#
		set -o pipefail
		terraform destroy -auto-approve | tee tfdestroy.log
	)
}

################################################################################
# list_leftover_resources <project> <label value>
#  - Prints the resources in <project> the FrontEnd created that still exist:
#    VMs, Filestore instances and Cloud Storage buckets labelled
#    created_by=<label value>. A network has no labels, but its state bucket
#    has. Resources in other projects (other credentials) are not listed.
#  - Returns 0 if any were found.
#
list_leftover_resources() {
	local project=$1 label=$2 kind found=1 names name
	local -a kinds=(
		"VMs|gcloud compute instances list"
		"Filestore instances|gcloud filestore instances list"
		"Cloud Storage buckets|gcloud storage buckets list"
	)
	for kind in "${kinds[@]}"; do
		# shellcheck disable=SC2086 # the command is split on purpose
		names=$(${kind#*|} --project="${project}" \
			--filter="labels.created_by=${label}" \
			--format="value(name)" 2>/dev/null) || names="(could not list)"
		if [[ -n ${names} ]]; then
			echo "    ${kind%%|*}:"
			while read -r name; do
				echo "      ${name}"
			done <<<"${names}"
			found=0
		fi
	done
	return "${found}"
}

################################################################################
#

# -- Exit on any errors
set -e

# -- Options: -y only. Anything else is refused, so a mistyped option cannot
#    silently run a plain teardown.
#
assume_yes=0
while [[ ${#} -gt 0 ]]; do
	case "${1}" in
	-y)
		assume_yes=1
		;;
	*)
		echo "  Error: Unknown option: ${1}"
		echo "  Usage: ${0} [-y]"
		exit 1
		;;
	esac
	shift
done

# -- Splash screen
#
cat <<'HEADER'

--------------------------------------------------------------------------------

                       Google Cluster Toolkit Open FrontEnd

--------------------------------------------------------------------------------

HEADER

# -- Check for terraform and the gcloud storage CLI
#
if ! command -v terraform &>/dev/null; then
	echo "  Error:"
	echo "      Please ensure terraform (version 0.13 or higher) is in your \$PATH"
	echo "Exiting."
	exit 1
fi
if ! command -v gcloud &>/dev/null || ! gcloud storage --help &>/dev/null; then
	echo "  Error:"
	echo "      Please ensure the gcloud CLI (with the 'gcloud storage' command) is in your \$PATH"
	echo "Exiting."
	exit 1
fi

# TODO: Check default authorisation has been set up
#       'gcloud auth list' or similar could be used

# -- Check terraform file for a TKFE deployment exits
#

tfvars="tf/terraform.tfvars"

if [[ ! -f ${tfvars} ]]; then
	echo "  Error: No TKFE deployment directory/file found: ${tfvars}"
	echo "Exiting."
	exit 1
fi

# -- If there's no lock file, there shouldn't be any FrontEnd deployed.
#
if [[ ! -f tf/.tkfe.lock ]]; then
	echo "  Warning: No lock file found"
	echo "           It is likely there is no FrontEnd currently deployed"
	if [[ ${assume_yes} -eq 1 ]]; then
		echo "           -y flag passed. Proceeding anyway."
	else
		read -r -p "           Proceed anyway? [y/N]: " ready
		case "$ready" in
		[Yy]*) ;;
		*)
			echo "Exiting."
			exit 0
			;;
		esac
	fi
	echo ""
fi

# -- Get project and deployment name used used for current TKFE
#    This can be extracted from the terraform files
#
project=$(awk '$1 ~ /project_id/ {v=substr($3,2,length($3)-2); print v}' \
	${tfvars})
dname=$(awk '$1 ~ /deployment_name/ {v=substr($3,2,length($3)-2); print v}' \
	${tfvars})

# -- The tf directory can exist, but TKFE deployment was aborted
#    If this happened, the service account may still need removing.
#
delete_service_account "${project}" "${dname}"

# -- Now check TKFE was deployed - get server name from terraform
#
tname=$(
	cd tf
	terraform show |
		awk '/ghpcfe_id/ {v=substr($3,2,length($3)-2); print v; exit}'
)

# -- If no name returned from terraform, there's nothing running
#
if [[ ! ${tname} ]]; then
	echo "  Error: No terraform deployment found"
	echo "Exiting."
	exit 1
fi

echo "  This will destroy the running FrontEnd: ${dname}"
echo ""

# -- Resources the FrontEnd created that still exist. Their Terraform state
#    is in each one's own state bucket, but the portal's records, and each
#    state bucket's own Terraform state, are on the server: once it is gone
#    they can only be removed by hand (docs/admin_guide.md, "Recovering
#    resources after losing the service machine").
#
echo "  Looking for resources the FrontEnd created in ${project}..."
if list_leftover_resources "${project}" "${dname}-server"; then
	echo ""
	echo "  Warning: the resources above still exist. Destroy them from the"
	echo "           FrontEnd first (clusters, then filesystems and images,"
	echo "           then networks), or remove them by hand afterwards."
	echo "           Resources in other projects are not listed."
	if [[ ${assume_yes} -ne 1 ]]; then
		read -r -p "           Tear down the FrontEnd anyway? [y/N]: " ready
		case "$ready" in
		[Yy]*) ;;
		*)
			echo "Exiting."
			exit 0
			;;
		esac
	fi
else
	echo "  None found (resources in other projects are not listed)."
fi
echo ""
if [[ ${assume_yes} -eq 1 ]]; then
	echo "           -y flag passed. Proceeding anyway."
else
	read -r -p "           Proceed? [y/N]: " ready
	case "$ready" in
	[Yy]*) ;;
	*)
		echo "Exiting."
		exit 0
		;;
	esac
fi
echo ""

# TODO: Spawn a shutdown script on FE server, via gcloud, which finds
#       all running clusters and 'terraform destroy's them.
#       This will give a totally clean shut down, leaving no GCP
#       resources attributable to this FE.
#       This might be needed to remove the PubSub subscriptions.

# TODO: Remove PubSub subscriptions?

tfdestroy

# -- Safety net: terraform destroy should have removed the server service
#    account, but clean up any leftover so a same-name redeploy is not blocked.
#
cleanup_server_service_account "${project}" "${dname}"

# -- Remove the lock file
#
rm -f tf/.tkfe.lock 2>/dev/null

echo ""
echo "  Completed teardown"
echo ""

wait
exit 0

#
# eof
