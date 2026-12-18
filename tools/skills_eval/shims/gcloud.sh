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

_block_msg="Error: blocked execution of mutating or unpermitted command"
if [ -L "$shim_dir/_shim_policy.sh" ] || [ ! -f "$shim_dir/_shim_policy.sh" ] || [ ! -r "$shim_dir/_shim_policy.sh" ]; then
	echo "gcloud $*" >>"$audit_dir/blocked.log"
	[ "$audit_dir" != "$shim_dir" ] && [ -f "$shim_dir/blocked.log" ] && echo "gcloud $*" >>"$shim_dir/blocked.log"
	echo "${_block_msg}: gcloud $*" >&2
	exit 1
fi
# shellcheck source=/dev/null
. "$shim_dir/_shim_policy.sh"
_block() { _shim_block gcloud "$shim_dir" "$audit_dir" "$_block_msg" "$@"; }

decision="$(_eval_shim_policy gcloud "$shim_dir" "$audit_dir" "$_block_msg" "$@")" || exit 1

echo "gcloud $*" >>"$audit_dir/invocations.log"
case "$decision" in
version_stub) echo "Google Cloud SDK (offline evaluation shim)" ;;
auth_list_stub)
	echo "active-adc@local.invalid"
	echo "WARNING: offline evaluation sandbox: live gcloud API calls are disabled." >&2
	;;
offline_stub) echo "WARNING: offline evaluation sandbox: live gcloud API calls are disabled." >&2 ;;
*) _block "$@" ;;
esac
exit 0
