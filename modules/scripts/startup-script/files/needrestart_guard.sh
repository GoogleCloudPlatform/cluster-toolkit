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

# Temporarily keep Ubuntu's needrestart in list-only mode while startup scripts
# are running so apt/dpkg upgrades do not restart services (e.g.
# google-guest-agent, systemd-journald, rsyslog, or systemd-networkd) mid-boot.
stdlib::enable_needrestart_guard() {
	local conf_dir="${NEEDRESTART_CONF_DIR:-/etc/needrestart/conf.d}"
	# Prefix with zzz so ASCII ordering loads this drop-in after lowercase *.conf files.
	local dropin_file="${conf_dir}/zzz-cluster-toolkit-startup.conf"

	NEEDRESTART_DROPIN_CREATED=0
	NEEDRESTART_DROPIN_FILE=""

	if [[ ! -d "${conf_dir}" || ! -w "${conf_dir}" ]]; then
		return 0
	fi

	# Nested stdlib runs (e.g. vm-instance -> passed_startup_script.sh) inherit
	# recursive_proc >= 1; leave the outer drop-in and cleanup ownership intact.
	# Top-level runs (recursive_proc == 0) overwrite any stale drop-in left by an
	# interrupted boot so stdlib::finish cleans it up at the end of this boot.
	if [[ "${recursive_proc:-0}" -ne 0 ]]; then
		return 0
	fi

	if printf '%s\n' "\$nrconf{restart} = 'l';" >"${dropin_file}"; then
		NEEDRESTART_DROPIN_CREATED=1
		NEEDRESTART_DROPIN_FILE="${dropin_file}"
		if declare -F stdlib::debug >/dev/null; then
			stdlib::debug "Created temporary needrestart list-only drop-in: ${dropin_file}"
		fi
	else
		if declare -F stdlib::error >/dev/null; then
			stdlib::error "Failed to create temporary needrestart drop-in: ${dropin_file}"
		fi
	fi
}

stdlib::disable_needrestart_guard() {
	if [[ "${NEEDRESTART_DROPIN_CREATED:-0}" -eq 1 && -n "${NEEDRESTART_DROPIN_FILE:-}" ]]; then
		rm -f "${NEEDRESTART_DROPIN_FILE}"
		if declare -F stdlib::debug >/dev/null; then
			stdlib::debug "Removed temporary needrestart drop-in: ${NEEDRESTART_DROPIN_FILE}"
		fi
	fi
	NEEDRESTART_DROPIN_CREATED=0
	NEEDRESTART_DROPIN_FILE=""
}
