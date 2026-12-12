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

# Start condition of ocs-execd.service (ExecStartPre), run as root.
# Terraform puts the rendered configuration and ocs-common.sh in front of
# this file. It fails until the shared installation is complete, systemd
# then tries again. So the unit never waits long and never holds up the
# boot. When the installation is there, it installs the munge key of the
# cluster and makes sure munge runs: the execd cannot talk to the qmaster
# without.

# shellcheck shell=bash
# The configuration and ocs-common.sh are not part of this file.
# shellcheck disable=SC2154

# True if <file> is a munge key as the qmaster host shares it: a regular
# file of root that nobody else can read, in a directory that is not a
# symbolic link to somewhere else.
ready_key_is_trusted() {
	[ ! -L "$(dirname "$1")" ] && [ -f "$1" ] && [ ! -L "$1" ] && [ "$(stat -c '%u:%a' "$1")" = "0:400" ]
}

ready_main() {
	local arch
	if [ ! -f "$OCS_READY_MARKER" ]; then
		# The file server may have been unreachable when the VM booted.
		# Nothing is mounted again while only the qmaster host is not ready.
		ocs_mount_shared "$OCS_SGE_ROOT" || true
	fi
	if [ ! -f "$OCS_READY_MARKER" ]; then
		echo "waiting for the installation in $OCS_SGE_ROOT (no $OCS_READY_MARKER yet)" >&2
		exit 1
	fi

	arch=$(ocs_arch_for_machine "$(uname -m)") || arch="unknown"
	if [ ! -d "$OCS_SGE_ROOT/bin/$arch" ]; then
		echo "ERROR: $OCS_SGE_ROOT has no binaries for $arch. Execution hosts must have" \
			"the architecture of the qmaster host." >&2
		exit 1
	fi

	if ! ready_key_is_trusted "$OCS_SHARED_MUNGE_KEY"; then
		echo "ERROR: $OCS_SHARED_MUNGE_KEY is missing, unreadable or not a file of root with" \
			"mode 400. The file system must not squash root." >&2
		exit 1
	fi
	if ! cmp -s "$OCS_SHARED_MUNGE_KEY" /etc/munge/munge.key; then
		install -m 400 -o munge -g munge "$OCS_SHARED_MUNGE_KEY" /etc/munge/munge.key || exit 1
		systemctl restart munge || exit 1
	fi
	systemctl is-active -q munge || systemctl start munge
}

# The tests load the functions without running the script.
if [ "${OCS_SOURCE_ONLY:-}" != "1" ]; then
	set -euo pipefail
	ready_main
fi
