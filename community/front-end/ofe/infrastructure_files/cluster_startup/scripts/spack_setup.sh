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

# Every cluster node: make the shared Spack ($1) find this node's system MPI
# and compilers, and put it on every login shell's PATH.
set -euo pipefail

spack_dir=$1
spack=${spack_dir}/bin/spack

dnf install -y openmpi
# Loaded in this shell, so that spack external find sees the system MPI.
set +u
# shellcheck source=/dev/null
. /usr/share/Modules/init/sh
module load mpi || true
set -u
"${spack}" external find --scope=system --not-buildable || true
for package in cmake python openmpi gcc; do
	"${spack}" config --scope system add "packages:${package}:buildable:true"
done
for toolset in /opt/rh/gcc-toolset-*/; do
	[[ -d ${toolset}root/usr/bin ]] && "${spack}" compiler find --scope system "${toolset}root/usr/bin"
done
if [[ ! -f /etc/profile.d/zx-spack.sh ]]; then
	echo ". ${spack_dir}/share/spack/setup-env.sh" >/etc/profile.d/zx-spack.sh
	chmod 0755 /etc/profile.d/zx-spack.sh
fi
