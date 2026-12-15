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

# Controller only: install Spack into the cluster's shared spack directory
# ($1) and configure it for the cluster's Slurm and MPI. The front end
# installs applications with it through the C2 daemon.
set -euo pipefail

spack_dir=$1
spack=${spack_dir}/bin/spack

if [[ ! -x ${spack} ]]; then
	mkdir -p "${spack_dir}"
	git clone --depth 1 --branch v0.21.0 https://github.com/spack/spack.git "${spack_dir}"
fi
"${spack}" config --scope site add config:db_lock_timeout:30
[[ -f ${spack_dir}/opt/spack/.spack-db/index.json ]] || "${spack}" reindex

slurm_version=$(/usr/local/bin/scontrol --version | awk '{print $2}' | tr '.' '-')
packages=$(mktemp)
cat >"${packages}" <<YAML
packages:
  slurm:
    externals:
    - spec: slurm@${slurm_version}
      prefix: /usr/local
    buildable: false
YAML
"${spack}" config --scope site add -f "${packages}"
rm -f "${packages}"

"${spack}" config --scope site add 'packages:all:providers:mpi:[intel-mpi,intel-oneapi-mpi,openmpi,mpich]'
"${spack}" config --scope site add "packages:openmpi:variants:'+pmi +legacylaunchers schedulers=slurm fabrics=auto'"
"${spack}" config --scope site add "packages:mpich:variants:'+slurm netmod=tcp'"
