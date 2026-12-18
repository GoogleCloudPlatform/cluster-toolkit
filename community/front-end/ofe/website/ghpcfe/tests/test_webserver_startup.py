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

"""Tests for the OFE webserver VM startup.sh script."""

from pathlib import Path
import unittest

OFE_DIR = Path(__file__).resolve().parents[3]
STARTUP_SH = (
    OFE_DIR
    / "infrastructure_files"
    / "gcs_bucket"
    / "webserver"
    / "startup.sh"
)


def _non_comment_lines() -> list[str]:
    return [
        line.strip()
        for line in STARTUP_SH.read_text(encoding="utf-8").splitlines()
        if not line.lstrip().startswith("#")
    ]


class WebserverStartupScriptTests(unittest.TestCase):
    """Static checks for webserver startup.sh config handling and fetch."""

    def test_setup_config_uses_private_temp_dir_and_cleans_up_in_order(self):
        lines = _non_comment_lines()
        for line in lines:
            self.assertNotIn("/tmp/config", line)

        mktemp_idx = lines.index("CONFIG_TMPDIR=$(mktemp -d) || exit 1")
        trap_idx = lines.index("trap 'rm -rf -- \"${CONFIG_TMPDIR}\"' EXIT")
        config_file_idx = lines.index('CONFIG_FILE="${CONFIG_TMPDIR}/config"')
        cp_idx = lines.index(
            '(umask 077 && gcloud storage cp '
            '"gs://${config_bucket}/webserver/config" "${CONFIG_FILE}") || exit 1'
        )
        gcs_rm_idx = lines.index(
            'gcloud storage rm "gs://${config_bucket}/webserver/config"'
        )
        yq_indices = [
            i
            for i, line in enumerate(lines)
            if "/usr/local/bin/yq " in line and '"${CONFIG_FILE}"' in line
        ]
        cleanup_idx = lines.index('rm -rf -- "${CONFIG_TMPDIR}"')

        self.assertGreater(len(yq_indices), 0)
        self.assertLess(mktemp_idx, trap_idx)
        self.assertLess(trap_idx, config_file_idx)
        self.assertLess(config_file_idx, cp_idx)
        self.assertLess(cp_idx, gcs_rm_idx)
        self.assertLess(gcs_rm_idx, min(yq_indices))
        self.assertLess(max(yq_indices), cleanup_idx)

    def test_fetch_invokes_git_and_tar_directly_as_gcluster(self):
        lines = _non_comment_lines()
        for line in lines:
            self.assertNotIn("fetch_hpc_toolkit", line)

        self.assertIn(
            'sudo -u gcluster -H git -C /opt/gcluster clone '
            '--branch="${repo_branch}" -- '
            '"https://github.com/${repo_fork}/cluster-toolkit.git"',
            lines,
        )
        tar_idx = lines.index(
            "sudo -u gcluster -H tar -C /opt/gcluster -xzf /tmp/deployment.tar.gz"
        )
        rm_tar_idx = lines.index("rm -f /tmp/deployment.tar.gz")
        self.assertLess(tar_idx, rm_tar_idx)


if __name__ == "__main__":
    unittest.main()
