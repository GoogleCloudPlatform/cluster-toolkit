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
#        tools/tests/check_wheel_install.sh uvx --from "$PWD/dist/x.whl" gcluster -- 1.110.0
# The command runs from an empty temporary folder, so use absolute paths.

set -euo pipefail

# No telemetry or other network calls from test runs. Machine types are mocked
# so the offline validators still run.
export GCLUSTER_AIR_GAPPED="${GCLUSTER_AIR_GAPPED:-true}"
no_machines='{"gpus": {}, "tpus": {}, "cpus": {}}'
export GHPC_MOCK_MACHINE_CONFIG="${GHPC_MOCK_MACHINE_CONFIG:-$no_machines}"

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
grep -qE '^Blueprints from: .*share/cluster-toolkit/?$' <<<"$out" ||
	fail "explain does not read the examples installed with gcluster (share/cluster-toolkit)"
grep -q '^Available Blueprints ([1-9][0-9]*):' <<<"$out" ||
	fail "explain lists no blueprints"
grep -q ' examples/hpc-gke.yaml ' <<<"$out" ||
	fail "explain does not list examples/hpc-gke.yaml"
grep -q ' community/examples/' <<<"$out" ||
	fail "explain does not list community/examples/"

# Skip only the validators that call GCP APIs, like os-support-validation.yml.
echo "== ${cmd[*]} expand examples/hpc-gke.yaml"
"${cmd[@]}" expand examples/hpc-gke.yaml \
	--vars project_id=test-project,authorized_cidr=10.0.0.1/32 \
	--skip-validators="test_project_exists,test_apis_enabled,test_region_exists,test_zone_exists,test_zone_in_region,test_quota_availability,test_machine_type_in_zone,test_reservation_exists,test_disk_type_in_zone" \
	-o expanded.yaml
grep -qx 'blueprint_name: hpc-gke' expanded.yaml ||
	fail "expanded.yaml is not the hpc-gke blueprint"
grep -qx '  project_id: test-project' expanded.yaml ||
	fail "expanded.yaml does not have the --vars project_id"

echo "PASS: ${cmd[*]}"
