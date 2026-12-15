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

# Every cluster node: environment modules (in the Slurm image) also read
# /opt/cluster/modulefiles, where the front end installs applications'
# modules, and home directories are created for OS Login users that the C2
# daemon switches to with su.
set -euo pipefail

mkdir -p /opt/cluster/modulefiles
chmod 0755 /opt/cluster/modulefiles
if [[ ! -f /etc/profile.d/zz-modules.sh ]]; then
	echo "module use /opt/cluster/modulefiles" >/etc/profile.d/zz-modules.sh
	chmod 0755 /etc/profile.d/zz-modules.sh
fi
line="session    [success=ok default=ignore] pam_mkhomedir.so"
grep -qxF "${line}" /etc/pam.d/su || echo "${line}" >>/etc/pam.d/su
