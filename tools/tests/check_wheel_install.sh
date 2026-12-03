#!/bin/bash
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

# Checks that a gcluster installed from a PyPI wheel works outside a repo
# checkout: it reports the expected version, lists the installed example
# blueprints, and expands one of them.
#
# Usage: tools/tests/check_wheel_install.sh <gcluster command...> -- <version>
#   e.g. tools/tests/check_wheel_install.sh /tmp/venv/bin/gcluster -- 1.110.0
#        tools/tests/check_wheel_install.sh uvx --from dist/x.whl gcluster -- 1.110.0

set -euo pipefail

cmd=()
while [[ $# -gt 0 && "$1" != "--" ]]; do
	cmd+=("$1")
	shift
done
if [[ $# -ne 2 || ${#cmd[@]} -eq 0 ]]; then
	echo "usage: $0 <gcluster command...> -- <version>" >&2
	exit 2
fi
version="$2"

# Run from an empty folder, so nothing can come from a repo checkout.
work="$(mktemp -d)"
trap 'cd / && rm -rf "$work"' EXIT
cd "$work"

fail() {
	echo "FAIL: $*" >&2
	exit 1
}

echo "== ${cmd[*]} --version"
out="$("${cmd[@]}" --version)"
echo "$out"
grep -Fxq "gcluster version v${version}" <<<"$out" ||
	fail "expected 'gcluster version v${version}'"

echo "== ${cmd[*]} explain"
out="$("${cmd[@]}" explain)"
head -5 <<<"$out"
grep -q '^Available Blueprints ([1-9][0-9]*):' <<<"$out" ||
	fail "explain lists no blueprints"
grep -q 'examples/hpc-gke.yaml' <<<"$out" ||
	fail "explain does not list examples/hpc-gke.yaml"

# hpc-gke expands offline; hpc-slurm needs a real project for machine types.
echo "== ${cmd[*]} expand examples/hpc-gke.yaml"
"${cmd[@]}" expand examples/hpc-gke.yaml \
	--vars project_id=test-project,authorized_cidr=10.0.0.1/32 \
	-l IGNORE -o expanded.yaml
grep -q '^blueprint_name: hpc-gke' expanded.yaml ||
	fail "expanded.yaml is not the hpc-gke blueprint"

echo "PASS: ${cmd[*]}"
