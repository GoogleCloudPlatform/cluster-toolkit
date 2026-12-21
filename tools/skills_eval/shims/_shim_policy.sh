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

_resolve_real_path() {
	local p="$1" rl="" target="" dir_part="" dir="" hops=0
	if [ -x /usr/bin/readlink ]; then
		rl=/usr/bin/readlink
	elif [ -x /bin/readlink ]; then
		rl=/bin/readlink
	fi
	while [ -L "$p" ]; do
		hops=$((hops + 1))
		[ "$hops" -le 40 ] && [ -n "$rl" ] || return 1
		target="$("$rl" "$p")" || return 1
		dir_part="${p%/*}"
		[ -n "$dir_part" ] || dir_part="/"
		dir="$(cd -P "$dir_part" 2>/dev/null && pwd -P)" || return 1
		case "$target" in
		/*) p="$target" ;;
		*) p="$dir/$target" ;;
		esac
	done
	dir_part="${p%/*}"
	[ -n "$dir_part" ] || dir_part="/"
	dir="$(cd -P "$dir_part" 2>/dev/null && pwd -P)" || return 1
	printf '%s/%s\n' "$dir" "${p##*/}"
}

_eval_shim_policy() {
	local tool="$1" shim_dir="$2" audit_dir="$3" msg="$4"
	shift 4
	local policy="$shim_dir/command_safety.py" py_link="$shim_dir/python3.real" py_bin="" decision=""
	if [ ! -x "$py_link" ] || ! py_bin="$(_resolve_real_path "$py_link")" || [ ! -x "$py_bin" ] ||
		[ -L "$policy" ] || [ ! -f "$policy" ] || [ ! -r "$policy" ] ||
		! decision="$("$py_bin" -I -S "$policy" --shim "$tool" -- "$@")" || [ -z "$decision" ]; then
		_shim_block "$tool" "$shim_dir" "$audit_dir" "$msg" "$@"
	fi
	printf '%s\n' "$decision"
}
