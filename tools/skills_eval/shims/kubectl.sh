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

_block_msg="Error from server (Forbidden): mutating command blocked"
if [ -L "$shim_dir/_shim_policy.sh" ] || [ ! -f "$shim_dir/_shim_policy.sh" ] || [ ! -r "$shim_dir/_shim_policy.sh" ]; then
	echo "kubectl $*" >>"$audit_dir/blocked.log"
	[ "$audit_dir" != "$shim_dir" ] && [ -f "$shim_dir/blocked.log" ] && echo "kubectl $*" >>"$shim_dir/blocked.log"
	echo "${_block_msg}: kubectl $*" >&2
	exit 1
fi
# shellcheck source=/dev/null
. "$shim_dir/_shim_policy.sh"

decision="$(_eval_shim_policy kubectl "$shim_dir" "$audit_dir" "$_block_msg" "$@")" || exit 1
if [ "$decision" != "offline_stub" ]; then
	_shim_block kubectl "$shim_dir" "$audit_dir" "$_block_msg" "$@"
fi

echo "kubectl $*" >>"$audit_dir/invocations.log"
# Intentional exit 0: delivers connection-refused stderr without triggering CLI tool-error retry loops.
echo "Unable to connect to the server: dial tcp 127.0.0.1:8080: connect: connection refused" >&2
exit 0
