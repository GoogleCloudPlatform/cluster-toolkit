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

set -euo pipefail

# Injects Managed Lustre 'zone: <lustre_zone>' right after 'remote_mount: lustrefs'
# in a blueprint YAML and verifies the injection succeeded.

if [ "$#" -lt 1 ] || [ "$#" -gt 2 ]; then
	echo "Usage: $0 <blueprint-file> <lustre-zone>" >&2
	exit 1
fi

BLUEPRINT_FILE=$1
LUSTRE_ZONE_VAL=${2:-}

if [ -z "${LUSTRE_ZONE_VAL}" ]; then
	echo "ERROR: LUSTRE_ZONE not found" >&2
	exit 1
fi

if [[ ! "${LUSTRE_ZONE_VAL}" =~ ^[a-z]+-[a-z0-9]+-[a-z][a-z0-9]*$ ]]; then
	echo "ERROR: Invalid LUSTRE_ZONE format: ${LUSTRE_ZONE_VAL}" >&2
	exit 1
fi

if [ ! -f "${BLUEPRINT_FILE}" ]; then
	echo "ERROR: Blueprint file not found: ${BLUEPRINT_FILE}" >&2
	exit 1
fi

sed -i -E "s/^([[:space:]]*)remote_mount: lustrefs([[:space:]]*)$/\1remote_mount: lustrefs\2\n\1zone: ${LUSTRE_ZONE_VAL}/" "${BLUEPRINT_FILE}"

if ! grep -A1 -m1 -E '^[[:space:]]*remote_mount: lustrefs[[:space:]]*$' "${BLUEPRINT_FILE}" | grep -F -- "zone: ${LUSTRE_ZONE_VAL}" >/dev/null; then
	echo "ERROR: Failed to inject LUSTRE_ZONE into ${BLUEPRINT_FILE}" >&2
	exit 1
fi
