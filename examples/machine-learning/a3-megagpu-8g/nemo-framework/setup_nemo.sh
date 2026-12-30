#!/bin/bash
# Copyright 2026 Google LLC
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

#SBATCH --nodes=1
#SBATCH --ntasks-per-node=1
#SBATCH --partition=a3mega
#SBATCH --exclusive

set -eo pipefail

: "${NEMOFW_VERSION:=24.12}"

# Auto-discover GPUDirect-TCPXO NIC names on this A3 Mega compute node
# (handles both enp6s0 and Ubuntu 24.04 enp6s0f0 naming) in a subshell so
# LD_LIBRARY_PATH is not altered for the build commands below. Disable
# errexit/pipefail inside the subshell and use a non-whitespace delimiter so
# non-zero probes or empty fields still reach the exact :? check below.
IFS='|' read -r NCCL_FASTRAK_CTRL_DEV NCCL_FASTRAK_IFNAME NCCL_SOCKET_IFNAME < <(
	set +eo pipefail
	# shellcheck source=/dev/null
	NCCL_LIB_DIR="/var/lib/tcpxo/lib64" source /var/lib/tcpxo/lib64/nccl-env-profile.sh >/dev/null
	printf '%s|%s|%s\n' "${NCCL_FASTRAK_CTRL_DEV}" "${NCCL_FASTRAK_IFNAME}" "${NCCL_SOCKET_IFNAME}"
) || true
: "${NCCL_FASTRAK_CTRL_DEV:?Failed to detect NCCL_FASTRAK_CTRL_DEV from nccl-env-profile.sh}"
: "${NCCL_FASTRAK_IFNAME:?Failed to detect NCCL_FASTRAK_IFNAME from nccl-env-profile.sh}"
: "${NCCL_SOCKET_IFNAME:?Failed to detect NCCL_SOCKET_IFNAME from nccl-env-profile.sh}"
: "${GLOO_SOCKET_IFNAME:=${NCCL_SOCKET_IFNAME}}"

srun docker build \
	--build-arg="NEMOFW_VERSION=${NEMOFW_VERSION}" \
	--build-arg="NCCL_FASTRAK_CTRL_DEV=${NCCL_FASTRAK_CTRL_DEV}" \
	--build-arg="NCCL_FASTRAK_IFNAME=${NCCL_FASTRAK_IFNAME}" \
	--build-arg="NCCL_SOCKET_IFNAME=${NCCL_SOCKET_IFNAME}" \
	--build-arg="GLOO_SOCKET_IFNAME=${GLOO_SOCKET_IFNAME}" \
	-t nemofw:tcpxo-"${NEMOFW_VERSION}" .
srun rm -f nemofw+tcpxo-"${NEMOFW_VERSION}".sqsh
srun enroot import dockerd://nemofw:tcpxo-"${NEMOFW_VERSION}"

srun \
	--container-mounts="${PWD}":/workspace/mount_dir,/var/tmp:/var/tmp \
	--container-image=./nemofw+tcpxo-"${NEMOFW_VERSION}".sqsh \
	bash -c "cp -r /opt/NeMo-Framework-Launcher/requirements.txt /opt/NeMo-Framework-Launcher/launcher_scripts /opt/NeMo-Framework-Launcher/auto_configurator /workspace/mount_dir/"
