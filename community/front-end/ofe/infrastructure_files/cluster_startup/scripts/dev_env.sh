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

# Login and compute nodes: a current compiler toolset, cmake and Python
# headers, with the toolset on every login shell's PATH.
set -euo pipefail

dnf install -y gcc-toolset-13 cmake python3-devel
if [[ ! -f /etc/profile.d/98-devtools.sh ]]; then
	echo ". /opt/rh/gcc-toolset-13/enable" >/etc/profile.d/98-devtools.sh
	chmod 0755 /etc/profile.d/98-devtools.sh
fi
