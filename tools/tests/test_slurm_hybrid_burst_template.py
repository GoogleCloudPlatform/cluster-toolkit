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

"""Verifies burst-slurm.conf.tpl stays in sync with the module default template."""

from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
MODULE_TPL = (
    REPO_ROOT
    / "community/modules/scheduler/schedmd-slurm-gcp-v6-controller"
    / "modules/slurm_files/etc/slurm.conf.tpl"
)
BURST_TPL = (
    REPO_ROOT
    / "community/examples/slurm-hybrid-cloud-burst/burst-slurm.conf.tpl"
)


def _strip_leading_comments(lines: list[str]) -> list[str]:
    idx = 0
    while idx < len(lines) and (
        lines[idx].startswith("#") or lines[idx].strip() == ""
    ):
        idx += 1
    return lines[idx:]


def test_burst_slurm_conf_tpl_matches_module_default():
    module_lines = _strip_leading_comments(MODULE_TPL.read_text().splitlines())
    burst_lines = _strip_leading_comments(BURST_TPL.read_text().splitlines())

    assert "include external_accounting.conf" in burst_lines, (
        "burst-slurm.conf.tpl must include external_accounting.conf"
    )
    burst_without_include = [
        line for line in burst_lines if line != "include external_accounting.conf"
    ]
    assert burst_without_include == module_lines, (
        "burst-slurm.conf.tpl has drifted from "
        f"{MODULE_TPL.relative_to(REPO_ROOT)}; update burst-slurm.conf.tpl "
        "so only the header comment and 'include external_accounting.conf' differ."
    )
