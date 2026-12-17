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

"""Top level Django app definitions"""

import logging

from django.apps import AppConfig
from .cluster_manager import c2, utils

logger = logging.getLogger(__name__)


class GHPCFEConfig(AppConfig):
    name = "ghpcfe"
    default_auto_field = "django.db.models.AutoField"

    def ready(self):
        # Has side effect of registering various receiver callbacks
        import ghpcfe.signals # pylint:disable=unused-import,import-outside-toplevel

        try:
            utils.tighten_existing_private_files(utils.load_config()["baseDir"])
        except Exception as err:  # pylint: disable=broad-except
            logger.warning(
                "Skipping startup file permission check: %s", err
            )

        c2.startup()
        c2.start_cloud_build_log_subscriber()
