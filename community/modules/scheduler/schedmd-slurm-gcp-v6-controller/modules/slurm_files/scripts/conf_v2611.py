#!/slurm/python/venv/bin/python3.13

# Copyright (C) SchedMD LLC.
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

import logging
from typing import Any

from conf_v2605 import SlurmConfigGeneratorV2605

log = logging.getLogger()


def _drop_value(conf_options: dict[str, Any], param: str, value: str) -> None:
    """Removes value from a list-valued option, and the option itself if nothing is left."""
    values = conf_options.get(param)
    if not isinstance(values, list):
        return
    kept = [v for v in values if v != value]
    if kept:
        conf_options[param] = kept
    else:
        del conf_options[param]


class SlurmConfigGeneratorV2611(SlurmConfigGeneratorV2605):
    """Slurm 26.11 configuration generator."""

    def get_conf_options(self) -> dict:
        """Slurm 26.11 removed enable_async_reply and made slurmctld replies always asynchronous."""
        conf_options = super().get_conf_options()
        _drop_value(conf_options, "SlurmctldParameters", "enable_async_reply")
        return conf_options

    def _add_tpu_conflines(self, conf_options: dict[str, Any]) -> None:
        """Slurm 26.11 has no cli_filter/tpu plugin, so CliFilterPlugins=tpu is not set."""
        super()._add_tpu_conflines(conf_options)
        _drop_value(conf_options, "CliFilterPlugins", "tpu")

    def _install_tpu_conf(self) -> None:
        """Slurm 26.11 reads tpu.yaml, instead of tpu.conf."""
        tpu_yaml = self.lkp.etc_dir / "tpu.yaml"
        if not tpu_yaml.exists():
            log.warning(f"{tpu_yaml} not found; job_submit/tpu will reject --layout requests.")
