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

# Shared fail-closed policy evaluation and block logging helpers for live CLI shims.

_shim_block() {
	local tool="$1" shim_dir="$2" audit_dir="$3" msg="$4"
	shift 4
	echo "$tool $*" >>"$audit_dir/blocked.log"
	[ "$audit_dir" != "$shim_dir" ] && [ -f "$shim_dir/blocked.log" ] && echo "$tool $*" >>"$shim_dir/blocked.log"
	echo "$msg: $tool $*" >&2
	exit 1
}

_eval_shim_policy() {
	local tool="$1" shim_dir="$2" audit_dir="$3" msg="$4"
	shift 4
	local policy="" py_bin="$shim_dir/python3.real" decision=""
	if [ -f "$shim_dir/command_safety.py" ] || [ -L "$shim_dir/command_safety.py" ]; then
		policy="$shim_dir/command_safety.py"
	elif [ -f "$audit_dir/command_safety.py" ] || [ -L "$audit_dir/command_safety.py" ]; then
		policy="$audit_dir/command_safety.py"
	elif [ -n "${CTK_POLICY_HELPER:-}" ]; then
		policy="$CTK_POLICY_HELPER"
	fi
	if [ ! -x "$py_bin" ] || [ -z "$policy" ] || [ -L "$policy" ] || [ ! -f "$policy" ] || [ ! -r "$policy" ] ||
		! decision="$("$py_bin" -I "$policy" --shim "$tool" -- "$@")" || [ -z "$decision" ]; then
		_shim_block "$tool" "$shim_dir" "$audit_dir" "$msg" "$@"
	fi
	printf '%s\n' "$decision"
}
