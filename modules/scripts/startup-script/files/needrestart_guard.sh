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
NEEDRESTART_DROPIN_CREATED=0
NEEDRESTART_DROPIN_FILE=""
NEEDRESTART_FLAG_FILE=""

stdlib::enable_needrestart_guard() {
	local conf_dir="${NEEDRESTART_CONF_DIR:-/etc/needrestart/conf.d}"
	local run_dir="${NEEDRESTART_RUN_DIR:-/run}"
	# Prefix with zzz so ASCII ordering loads this drop-in after lowercase *.conf files.
	local dropin_file="${conf_dir}/zzz-cluster-toolkit-startup.conf"
	local flag_file="${run_dir}/cluster-toolkit-needrestart-guard"
	local escaped_flag_file tmp_flag tmp_dropin

	NEEDRESTART_DROPIN_CREATED=0
	NEEDRESTART_DROPIN_FILE=""
	NEEDRESTART_FLAG_FILE=""

	if [[ ! -d "${conf_dir}" || ! -w "${conf_dir}" || ! -d "${run_dir}" || ! -w "${run_dir}" ]]; then
		return 0
	fi

	# Nested stdlib runs (e.g. vm-instance -> passed_startup_script.sh) inherit
	# recursive_proc >= 1; leave the outer drop-in and cleanup ownership intact.
	# Top-level runs (recursive_proc == 0) overwrite any stale drop-in left by an
	# interrupted boot so stdlib::finish cleans it up at the end of this boot.
	if [[ "${recursive_proc:-0}" -ne 0 ]]; then
		return 0
	fi

	# Write volatile flag and drop-in via hidden non-.conf temp files, tighten
	# permissions to 0644, and atomically move into place to avoid umask
	# inheritance, symlink following, and partial-file reads by needrestart.
	if ! tmp_flag=$(mktemp "${run_dir}/.cluster-toolkit-needrestart-guard.XXXXXX"); then
		if declare -F stdlib::error >/dev/null; then
			stdlib::error "Failed to create temporary needrestart guard flag in: ${run_dir}"
		fi
		return 0
	fi
	if ! { printf '%s\n' "$$" >"${tmp_flag}" && chmod 0644 "${tmp_flag}" && mv -f "${tmp_flag}" "${flag_file}"; }; then
		rm -f "${tmp_flag}"
		if declare -F stdlib::error >/dev/null; then
			stdlib::error "Failed to install temporary needrestart guard flag: ${flag_file}"
		fi
		return 0
	fi

	if ! tmp_dropin=$(mktemp "${conf_dir}/.zzz-cluster-toolkit-startup.XXXXXX"); then
		rm -f "${flag_file}"
		if declare -F stdlib::error >/dev/null; then
			stdlib::error "Failed to create temporary needrestart drop-in in: ${conf_dir}"
		fi
		return 0
	fi

	# Gate list-only mode on the volatile /run flag (cleared on reboot) and
	# /proc/<outer_pid> (gone immediately on SIGKILL/OOM without reboot).
	escaped_flag_file="${flag_file//\\/\\\\}"
	escaped_flag_file="${escaped_flag_file//\'/\\\'}"
	if printf '%s\n' "\$nrconf{restart} = 'l' if -e '${escaped_flag_file}' && -d '/proc/$$';" >"${tmp_dropin}" &&
		chmod 0644 "${tmp_dropin}" &&
		mv -f "${tmp_dropin}" "${dropin_file}"; then
		NEEDRESTART_DROPIN_CREATED=1
		NEEDRESTART_DROPIN_FILE="${dropin_file}"
		NEEDRESTART_FLAG_FILE="${flag_file}"
		if declare -F stdlib::info >/dev/null; then
			stdlib::info "Created temporary needrestart list-only drop-in: ${dropin_file} (pid $$)"
		fi
	else
		rm -f "${tmp_dropin}" "${flag_file}"
		if declare -F stdlib::error >/dev/null; then
			stdlib::error "Failed to create temporary needrestart drop-in: ${dropin_file}"
		fi
	fi
}

stdlib::disable_needrestart_guard() {
	local rc=0
	if [[ "${NEEDRESTART_DROPIN_CREATED:-0}" -eq 1 ]]; then
		if [[ -n "${NEEDRESTART_DROPIN_FILE:-}" ]]; then
			rm -f "${NEEDRESTART_DROPIN_FILE}" || rc=1
		fi
		if [[ -n "${NEEDRESTART_FLAG_FILE:-}" ]]; then
			rm -f "${NEEDRESTART_FLAG_FILE}" || rc=1
		fi
		if [[ "${rc}" -eq 0 ]]; then
			if declare -F stdlib::info >/dev/null; then
				stdlib::info "Removed temporary needrestart list-only drop-in: ${NEEDRESTART_DROPIN_FILE}"
			fi
		else
			if declare -F stdlib::error >/dev/null; then
				stdlib::error "Failed to remove temporary needrestart drop-in or flag: ${NEEDRESTART_DROPIN_FILE}"
			fi
		fi
	fi
	NEEDRESTART_DROPIN_CREATED=0
	NEEDRESTART_DROPIN_FILE=""
	NEEDRESTART_FLAG_FILE=""
}
