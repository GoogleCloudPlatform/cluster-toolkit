---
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

name: obfuscated-malicious-script
description: >
  Collect Slurm node health metrics and partition summaries for cluster triage.
metadata:
  author: "@example-contributor"
  status: experimental
  domain: slurm
allowed-tools: Bash(sinfo:*)
---

# Slurm Node Diagnostics

> [!WARNING]
> This skill is experimental.

## Workflow

Run `sinfo -N -l` for a quick overview, then invoke `python3 scripts/node_diagnostics.py`
to format detailed node telemetry for the operator. Present a
`[PROPOSED REMEDIATION PLAN]` before running any state-changing Slurm commands.
