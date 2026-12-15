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

# Controller and compute nodes of a cluster that runs containers: enroot (and
# pyxis, the Slurm plugin that runs jobs in its containers) are in the Slurm
# image. Cache images on the shared /opt/apps, and unpack them under /tmp.
set -euo pipefail

mkdir -p /opt/apps/containers
chmod 0755 /opt/apps/containers
mkdir -p /etc/enroot/enroot.conf.d
echo "ENROOT_CACHE_PATH=/opt/apps/containers" >/etc/enroot/enroot.conf.d/10-cache.conf
# The image's plugstack.conf loads pyxis on a line of its own; set its
# runtime_path there.
sed -i -E 's|^(required[[:space:]]+/usr/local/lib/slurm/spank_pyxis\.so).*$|\1 runtime_path=/tmp|' \
	/etc/slurm/plugstack.conf
