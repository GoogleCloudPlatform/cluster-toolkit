#!/usr/bin/env bash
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

# Shared per-worktree .tf atime flock guard for gcluster.sh and make.sh.
# Usage: _run_with_tf_atime_guard <wt_root> <shim_dir> <audit_dir> <cmd> [args...]
_run_with_tf_atime_guard() {
	local wt_root="$1"
	local guard_shim_dir="$2"
	local guard_audit_dir="$3"
	shift 3
	local marker="$guard_shim_dir/marker"
	local mod_dirs=()
	[ -d "$wt_root/modules" ] && mod_dirs+=("$wt_root/modules")
	[ -d "$wt_root/community/modules" ] && mod_dirs+=("$wt_root/community/modules")
	local rc=0
	(
		flock -x 9 2>/dev/null || true
		untouched=""
		if [ -f "$marker" ] && [ "${#mod_dirs[@]}" -gt 0 ]; then
			untouched="$(mktemp "${guard_audit_dir}/.tf-untouched.XXXXXX" 2>/dev/null || mktemp 2>/dev/null || true)"
			if [ -n "$untouched" ]; then
				trap 'rm -f "$untouched"' EXIT
				find "${mod_dirs[@]}" -name '*.tf' ! -anewer "$marker" -print0 2>/dev/null >"$untouched" || true
			fi
		fi
		cmd_rc=0
		"$@" 9>&- || cmd_rc=$?
		if [ -n "$untouched" ]; then
			if [ -s "$untouched" ]; then
				xargs -0 touch -a -t 200001010000 -- <"$untouched" 2>/dev/null || true
			fi
			rm -f "$untouched"
		elif [ ! -f "$marker" ] && [ "${#mod_dirs[@]}" -gt 0 ]; then
			find "${mod_dirs[@]}" -name '*.tf' -exec touch -a -t 200001010000 {} + 2>/dev/null || true
		fi
		exit "$cmd_rc"
	) 9>"$guard_audit_dir/.tf-atime.lock" || rc=$?
	return "$rc"
}
