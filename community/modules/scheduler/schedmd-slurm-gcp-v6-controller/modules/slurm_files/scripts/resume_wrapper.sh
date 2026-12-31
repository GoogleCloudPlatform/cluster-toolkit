#!/bin/bash
#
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

set -e -o pipefail

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" &>/dev/null && pwd)
PYTHON_SCRIPT="${SCRIPT_DIR}/resume.py"

# Keep SLURM_RESUME_FILE open on fd 3 so resume.py can read it after slurmctld
# removes the original path when this wrapper exits.
if [ -n "${SLURM_RESUME_FILE-}" ] && [ -f "$SLURM_RESUME_FILE" ] && exec 3<"$SLURM_RESUME_FILE"; then
	SLURM_RESUME_FILE="/dev/fd/3"
else
	SLURM_RESUME_FILE=""
fi
export SLURM_RESUME_FILE

# Block until the detached child calls setsid() and redirects stderr then
# stdout to /dev/null (closing the command-substitution pipe), so pre-exec
# launch errors reach slurmscriptd while callers never block on open pipes and
# slurmscriptd cannot terminate the child via killpg() on exit. resume.py
# writes to resume.log.
_=$(setsid -f bash -c 'exec 2>/dev/null >/dev/null -- "$@"' _ "${PYTHON_SCRIPT}" "$@" </dev/null)

exit 0
