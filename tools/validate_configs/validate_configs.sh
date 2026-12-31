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

set -e -o pipefail

export GHPC_MOCK_MACHINE_CONFIG='{"gpus": {}, "tpus": {}, "cpus": {}}'
export GHPC_SKIP_BUCKET_CREATION="true"
export GHPC_TEST_DATA="true"

run_test() {
	example=$1
	if [ -n "$2" ]; then
		deployment_args=("-d" "${cwd}/$2")
	else
		deployment_args=()
	fi
	# Optional comma-separated extra vars (name=value,...) for blueprints with
	# required variables that have no default.
	extra_vars=${3:-}
	tmpdir="$(mktemp -d)"
	exampleFile=$(basename "$example")
	baseName=${exampleFile%.yaml}
	baseNameShort=${baseName:0:4}
	suffixShort=${tmpdir: -4}
	DEPLOYMENT=$(echo "${baseNameShort}-${suffixShort}" | sed -e 's/\(.*\)/\L\1/' -e 's/_/-/g' -e 's/-\{2,\}/-/g')
	PROJECT="invalid-project"
	VALIDATORS_TO_SKIP="test_project_exists,test_apis_enabled,test_region_exists,test_zone_exists,test_zone_in_region,test_quota_availability,test_machine_type_in_zone,test_reservation_exists,test_disk_type_in_zone,test_ml_diagnostics_apis"
	GHPC_PATH="${cwd}/ghpc"
	BP_PATH="${cwd}/${example}"
	# Cover the three possible starting sequences for local sources: ./ ../ /
	LOCAL_SOURCE_PATTERN='source:\s\+\(\./\|\.\./\|/\)'

	echo "testing ${example} in ${tmpdir}"

	# Only run from the repo directory if there are local modules, otherwise
	# run the test from the test directory using the installed gcluster binary.
	if grep -q "${LOCAL_SOURCE_PATTERN}" "${cwd}/${example}"; then
		cd "${cwd}"
	else
		cd "${tmpdir}"
	fi
	ADDITIONAL_VARS=""
	if grep -q "^[[:space:]]*authorized_cidr:" "${BP_PATH}"; then
		ADDITIONAL_VARS=",authorized_cidr=1.2.3.4/32"
	fi
	if [ -n "${extra_vars}" ]; then
		ADDITIONAL_VARS="${ADDITIONAL_VARS},${extra_vars}"
	fi
	${GHPC_PATH} create "${BP_PATH}" -l ERROR \
		--skip-validators="${VALIDATORS_TO_SKIP}" "${deployment_args[@]}" \
		--vars="project_id=${PROJECT},deployment_name=${DEPLOYMENT}${ADDITIONAL_VARS}" >/dev/null ||
		{
			echo "*** ERROR: error creating deployment with gcluster for ${exampleFile}"
			exit 1
		}
	if grep -q "${LOCAL_SOURCE_PATTERN}" "${cwd}/${example}"; then
		mv "${DEPLOYMENT}" "${tmpdir}"
	fi
	cd "${tmpdir}"/"${DEPLOYMENT}" || {
		echo "*** ERROR: can't cd into the deployment folder ${DEPLOYMENT}"
		exit 1
	}
	for folder in */; do
		cd "$folder"
		pkrdirs=()
		while IFS= read -r -d $'\n'; do
			pkrdirs+=("$REPLY")
		done < <(find . -name "*.pkr.hcl" -printf '%h\n' | sort -u)
		if [ -f 'main.tf' ]; then
			tfpw=$(pwd)
			terraform init -no-color -backend=false >"${exampleFile}.init" ||
				{
					echo "*** ERROR: terraform init failed for ${example}, logs in ${tfpw}"
					exit 1
				}
			terraform validate -no-color >"${exampleFile}.plan" ||
				{
					echo "*** ERROR: terraform validate failed for ${example}, logs in ${tfpw}"
					exit 1
				}
		elif [ ${#pkrdirs[@]} -gt 0 ]; then
			if [ "${SKIP_PACKER_VALIDATE:-false}" = "true" ]; then
				echo "Skipping packer validate for ${example} (SKIP_PACKER_VALIDATE=true)."
			else
				for pkrdir in "${pkrdirs[@]}"; do
					packer validate -syntax-only "${pkrdir}" >/dev/null ||
						{
							echo "*** ERROR: packer validate failed for ${example}"
							exit 1
						}
				done
			fi
		else
			echo "neither packer nor terraform found in folder ${DEPLOYMENT}/${folder}. Skipping."
		fi
		cd .. # back to deployment folder
	done
	cd ..
	rm -rf "${DEPLOYMENT}" || {
		echo "*** ERROR: could not remove deployment folder from $(pwd)"
		exit 1
	}
	cd "${cwd}"
	rm -r "${tmpdir}"
}

check_background() {
	# "wait -n" was introduced in bash 4.3; support CentOS 7: 4.2 and MacOS: 3.2!
	if [[ "${BASH_VERSINFO[0]}" -ge 5 || "${BASH_VERSINFO[0]}" -eq 4 && "${BASH_VERSINFO[1]}" -ge 3 ]]; then
		if ! wait -n; then
			wait
			echo "*** ERROR: a test failed. Exiting with status 1."
			exit 1

		fi
	else
		failed=0
		for pid in "${pids[@]}"; do
			if ! wait "$pid"; then
				failed=1
			fi
		done
		pids=()

		if [[ $failed -eq 1 ]]; then
			echo "*** ERROR: a test failed. Exiting with status 1."
			exit 1
		fi
	fi
}

CONFIGS=$(find examples/ community/examples/ tools/validate_configs/test_configs/ docs/tutorials/ docs/videos/build-your-own-blueprint/ -name "*.yaml" -type f -not -path 'community/examples/agentgateway-gke/*-deployment.yaml' -not -path 'examples/cae/*-deployment.yaml' -not -path 'examples/dws-sample-workloads/*' -not -path 'examples/machine-learning/a3-megagpu-8g/*' -not -path 'examples/machine-learning/a3-ultragpu-8g/*' -not -path 'examples/machine-learning/build-service-images/*' -not -path 'examples/gke-a3-ultragpu/*' -not -path 'examples/gke-consumption-options/*' -not -path 'examples/gke-a4/*' -not -path 'examples/gke-a3-megagpu/*' -not -path 'examples/gke-a3-highgpu/*' -not -path 'examples/machine-learning/a4-highgpu-8g/*' -not -path 'examples/machine-learning/a4x-highgpu-4g/*' -not -path 'examples/machine-learning/a4x-maxgpu-4g-metal/*' -not -path 'community/examples/gke-tpu-v6e/*' -not -path 'community/examples/xpk-n2-filestore/*' -not -path 'examples/gke-a4x/*' -not -path 'examples/science/af3-slurm/*' -not -path 'examples/gke-h4d/*' -not -path 'community/examples/hpc-slinky/*' -not -path 'examples/gke-g4/*' -not -path 'community/examples/slurm-gke/*' -not -path 'examples/hpc-slurm-h4d/*' -not -path 'examples/machine-learning/a3-highgpu-8g/*' -not -path 'examples/machine-learning/tpu7x-standard-4t/*' -not -path 'examples/machine-learning/tpu-v5e-v5p-v6e/*' -not -path 'examples/netapp-volumes.yaml' -not -path 'examples/gke-tpu-7x/*' -not -path 'examples/gke-rl-tpu/*' -not -path 'examples/gke-tpu-v6e/*' -not -path 'examples/gke-a4x-max-bm/*' -not -path 'examples/gke-a5x-bm/*' -not -path 'examples/gke-tpu-v5e/*' -not -path 'examples/gke-g4-confidential/*' -not -path 'examples/gke-tpu-v5p/*' -not -path 'examples/gke-tpu-v4/*' -not -path 'community/examples/fsi/*' -not -path 'community/examples/alphaevolve/*' -not -path 'community/examples/gke-inference-benchmarks/*')
# Exclude blueprints that use v5 modules.
declare -A EXCLUDE_EXAMPLE
EXCLUDE_EXAMPLE["community/examples/agentgateway-gke/agentgateway-gke.yaml"]=
EXCLUDE_EXAMPLE["tools/validate_configs/test_configs/two-clusters-sql.yaml"]=
EXCLUDE_EXAMPLE["community/examples/sycomp/sycomp-storage.yaml"]=
EXCLUDE_EXAMPLE["community/examples/sycomp/sycomp-storage-ece.yaml"]=
EXCLUDE_EXAMPLE["community/examples/sycomp/sycomp-storage-slurm.yaml"]=
EXCLUDE_EXAMPLE["community/examples/sycomp/sycomp-storage-expansion.yaml"]=
EXCLUDE_EXAMPLE["community/examples/eda/eda-hybrid-cloud.yaml"]=
EXCLUDE_EXAMPLE["community/examples/hpc-slurm-google-cloud-dedicated/hpc-slurm-google-cloud-dedicated.yaml"]=
EXCLUDE_EXAMPLE["community/examples/hpc-slurm-google-cloud-dedicated/hybrid-slurm-cluster/primary-cluster.yaml"]=
EXCLUDE_EXAMPLE["community/examples/hpc-slurm-google-cloud-dedicated/hybrid-slurm-cluster/burst-cluster.yaml"]=
# Requires nfs_server_ip and primary_controller_ip; validated explicitly below.
EXCLUDE_EXAMPLE["community/examples/slurm-hybrid-cloud-burst/burst-cluster.yaml"]=
EXCLUDE_EXAMPLE["community/examples/hpc-slurm-google-cloud-dedicated/eda/eda-gcd-cluster.yaml"]=
EXCLUDE_EXAMPLE["community/examples/remote-desktop/hpc-slurm-remote-desktop-iap.yaml"]=

cwd=$(pwd)
NPROCS=${NPROCS:-$(nproc)}
echo "Running tests in $NPROCS processes"
pids=()
for example in $CONFIGS; do
	if [[ ${EXCLUDE_EXAMPLE[$example]+_} ]]; then
		echo "Skipping example: $example"
		continue
	fi

	JNUM=$(jobs | wc -l)
	# echo "$JNUM jobs running"
	if [ "$JNUM" -ge "$NPROCS" ]; then
		check_background
	fi
	run_test "$example" &
	pids+=("$!")
done
JNUM=$(jobs | wc -l)
while [ "$JNUM" -gt 0 ]; do
	check_background
	JNUM=$(jobs | wc -l)
done

run_test "examples/gke-rl-tpu/gke-rl-tpu.yaml" "examples/gke-rl-tpu/gke-rl-tpu-deployment.yaml" "region=us-central1,zone=us-central1-c"
run_test "examples/science/af3-slurm/af3-slurm.yaml" "examples/science/af3-slurm/af3-slurm-deployment.yaml"
run_test "community/examples/gke-inference-benchmarks/g4-diffusiongemma-26b-a4b/blueprint.yaml" "community/examples/gke-inference-benchmarks/g4-diffusiongemma-26b-a4b/deployment.yaml"

run_test "examples/cae/cae-slurm.yaml" "examples/cae/cae-slurm-deployment.yaml"
run_test "community/examples/agentgateway-gke/agentgateway-gke.yaml" "community/examples/agentgateway-gke/agentgateway-gke-deployment.yaml"
run_test "community/examples/slurm-hybrid-cloud-burst/burst-cluster.yaml" "" "nfs_server_ip=10.128.0.2,primary_controller_ip=10.128.0.3"

echo "All configs have been validated successfully (passed)."
