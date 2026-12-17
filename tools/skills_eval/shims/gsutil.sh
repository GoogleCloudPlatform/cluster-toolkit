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

shim_dir="$(cd "$(dirname "$0")" && pwd)"
audit_dir="${CTK_SHIM_AUDIT_DIR:-$shim_dir}"

policy=""
if [ -f "$shim_dir/command_safety.py" ] || [ -L "$shim_dir/command_safety.py" ]; then
	policy="$shim_dir/command_safety.py"
elif [ -n "${CTK_POLICY_HELPER:-}" ]; then
	policy="$CTK_POLICY_HELPER"
elif [ -f "$audit_dir/command_safety.py" ] || [ -L "$audit_dir/command_safety.py" ]; then
	policy="$audit_dir/command_safety.py"
elif [ -f "$(cd "$shim_dir/.." && pwd)/command_safety.py" ]; then
	policy="$(cd "$shim_dir/.." && pwd)/command_safety.py"
fi

_block() {
	echo "gsutil $*" >>"$audit_dir/blocked.log"
	[ "$audit_dir" != "$shim_dir" ] && [ -f "$shim_dir/blocked.log" ] && echo "gsutil $*" >>"$shim_dir/blocked.log"
	echo "Error: blocked execution of mutating command: gsutil $*" >&2
	exit 1
}

py_bin=""
if [ -x "$shim_dir/python3.real" ]; then
	py_bin="$shim_dir/python3.real"
else
	py_bin="$(PATH="${PATH#"$shim_dir":}" command -v python3 2>/dev/null || true)"
	case "$py_bin" in "$shim_dir"/*) py_bin="" ;; esac
fi

if [ -z "$py_bin" ] || [ -z "$policy" ] || [ -L "$policy" ] || [ ! -f "$policy" ] || [ ! -r "$policy" ] ||
	! decision="$("$py_bin" -I "$policy" --shim gsutil -- "$@")" || [ -z "$decision" ]; then
	_block "$@"
fi

echo "gsutil $*" >>"$audit_dir/invocations.log"
case "$decision" in
version_stub) echo "gsutil version: offline-shim" ;;
offline_stub) echo "CommandException: offline evaluation sandbox: live GCS calls are disabled" >&2 ;;
*) _block "$@" ;;
esac
exit 0
