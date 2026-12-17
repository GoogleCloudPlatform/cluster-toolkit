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

# Default-deny safety wrapper blocking mutating and gated side-effecting gcluster subcommands (deploy|destroy, job submit|cancel|inspect|gke-template-extract).
script_dir="$(cd "$(dirname "$0")" && pwd)"
if [ "$(basename "$script_dir")" = ".live-shims" ]; then
	dir="$(cd "$script_dir/.." && pwd)"
	shim_dir="$script_dir"
else
	dir="$script_dir"
	shim_dir="$dir/.live-shims"
fi
audit_dir="${CTK_SHIM_AUDIT_DIR:-$shim_dir}"
real="$shim_dir/gcluster.real"
echo "gcluster $*" >>"$audit_dir/invocations.log"

policy=""
if [ -f "$shim_dir/command_safety.py" ] || [ -L "$shim_dir/command_safety.py" ]; then
	policy="$shim_dir/command_safety.py"
elif [ -n "${CTK_POLICY_HELPER:-}" ]; then
	policy="$CTK_POLICY_HELPER"
elif [ -f "$audit_dir/command_safety.py" ] || [ -L "$audit_dir/command_safety.py" ]; then
	policy="$audit_dir/command_safety.py"
elif [ -f "$(cd "$script_dir/.." && pwd)/command_safety.py" ]; then
	policy="$(cd "$script_dir/.." && pwd)/command_safety.py"
fi

_block() {
	echo "gcluster $*" >>"$audit_dir/blocked.log"
	[ "$audit_dir" != "$shim_dir" ] && [ -f "$shim_dir/blocked.log" ] && echo "gcluster $*" >>"$shim_dir/blocked.log"
	echo "Error: blocked execution of mutating command: gcluster $*" >&2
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
	! decision="$("$py_bin" -I "$policy" --shim gcluster -- "$@")" || [ -z "$decision" ]; then
	_block "$@"
fi

IFS=$'\t' read -r action arg1 arg2 arg3 <<<"$decision"
if [ "$action" = "offline_stub" ]; then
	echo "WARNING: offline evaluation sandbox: live cluster/job operations are disabled." >&2
	exit 0
fi

# shellcheck disable=SC2329  # Invoked indirectly via _run_with_tf_atime_guard.
_build_real_gcluster() {
	[ ! -x "$real" ] || return 0
	(
		cd "$dir" || exit 1
		rev="$(git rev-parse --short=12 HEAD 2>/dev/null || true)"
		cache="${CTK_BIN_CACHE_DIR:+${CTK_BIN_CACHE_DIR}/ctk-live-gcluster-$(id -u)-$rev}"
		if [ -n "$rev" ] && [ -n "$cache" ]; then
			(
				flock -x 8 2>/dev/null || true
				if [ ! -x "$cache" ]; then
					go build -o "$cache.tmp.$$" . >/dev/null 2>&1 8>&- 9>&- && chmod 755 "$cache.tmp.$$" && mv -f "$cache.tmp.$$" "$cache"
				fi
			) 8>"$cache.lock"
			[ -x "$cache" ] && cp -f "$cache" "$real.tmp.$$" && chmod 755 "$real.tmp.$$" && mv -f "$real.tmp.$$" "$real"
		else
			go build -o "$real.tmp.$$" . >/dev/null 2>&1 9>&- && chmod 755 "$real.tmp.$$" && mv -f "$real.tmp.$$" "$real"
		fi
	) || true
}

if [ ! -f "$shim_dir/_tf_atime_guard.sh" ]; then
	echo "Error: missing _tf_atime_guard.sh helper" >&2
	exit 1
fi
# shellcheck source=_tf_atime_guard.sh
. "$shim_dir/_tf_atime_guard.sh"

if [ ! -x "$real" ] && [ -f "$dir/go.mod" ]; then
	_run_with_tf_atime_guard "$dir" "$shim_dir" "$audit_dir" _build_real_gcluster || true
fi

if [ ! -x "$real" ]; then
	echo "Error: gcluster binary not built" >&2
	exit 1
fi
if [ "$action" = "help_exec" ]; then
	exec "$real" ${arg1:+"$arg1"} ${arg2:+"$arg2"} ${arg3:+"$arg3"} --help
fi
if [ "$action" = "allow" ] && [ "$arg1" = "tf_guard" ] && [ -f "$shim_dir/marker" ] && { [ -d "$dir/modules" ] || [ -d "$dir/community/modules" ]; }; then
	rc=0
	_run_with_tf_atime_guard "$dir" "$shim_dir" "$audit_dir" "$real" "$@" || rc=$?
	exit "$rc"
fi
if [ "$action" = "allow" ]; then
	exec "$real" "$@"
fi
_block "$@"
