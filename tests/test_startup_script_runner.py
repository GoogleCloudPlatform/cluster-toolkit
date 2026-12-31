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

"""Unit tests for startup-script download error handling and temp paths."""

import os
from pathlib import Path
import subprocess
import tempfile
import unittest

STARTUP_DIR = Path(__file__).resolve().parents[1] / "modules/scripts/startup-script"


class StartupScriptRunnerTests(unittest.TestCase):
    """Tests startup-script bucket download exit codes and temp paths."""

    def setUp(self) -> None:
        self._tmpdir = tempfile.TemporaryDirectory()
        self.tmp = Path(self._tmpdir.name)
        self.mock_bin = self.tmp / "mock-bin"
        self.mock_bin.mkdir()
        (self.tmp / "var").mkdir()
        self.complete_file = self.tmp / "startup_script_msg"
        for cmd in ("wall", "logger", "sleep"):
            stub = self.mock_bin / cmd
            stub.write_text("#!/bin/bash\nexit 0\n", encoding="utf-8")
            stub.chmod(0o755)

    def tearDown(self) -> None:
        self._tmpdir.cleanup()

    def _run(self, body: str, gcloud_script: str) -> subprocess.CompletedProcess:
        gcloud = self.mock_bin / "gcloud"
        gcloud.write_text(gcloud_script, encoding="utf-8")
        gcloud.chmod(0o755)
        head = (STARTUP_DIR / "files/startup-script-stdlib-head.sh").read_text(encoding="utf-8").replace(
            'SCRIPT_COMPLETE_FILE="/run/startup_script_msg"',
            f'SCRIPT_COMPLETE_FILE="{self.complete_file}"',
        )
        runner_fn = (
            (STARTUP_DIR / "templates/startup-script-custom.tftpl")
            .read_text(encoding="utf-8")
            .split("stdlib::load_runners()", 1)[0]
            .replace("${bucket}", "test-bucket")
            .replace("$${", "${")
        )
        script = "\n".join([head, (STARTUP_DIR / "files/get_from_bucket.sh").read_text(encoding="utf-8"), runner_fn, body])
        env = {**os.environ, "PATH": f"{self.mock_bin}:{os.environ.get('PATH', '')}", "VARDIR": str(self.tmp / "var")}
        return subprocess.run(["bash", "-s"], input=script, capture_output=True, text=True, env=env, check=False)

    def test_get_from_bucket_returns_nonzero_after_retries(self) -> None:
        res = self._run(
            f'stdlib::init\nstdlib::get_from_bucket -u gs://test-bucket/o -d "{self.tmp}/nested/dir" -f r.sh\n',
            "#!/bin/bash\nexit 1\n",
        )
        self.assertEqual(res.returncode, 1)
        self.assertTrue((self.tmp / "nested/dir").is_dir())

    def test_runner_aborts_on_download_failure_without_running_existing_file(self) -> None:
        existing = self.tmp / "runner.sh"
        marker = self.tmp / "ran_stale"
        existing.write_text(f"#!/bin/bash\ntouch '{marker}'\n", encoding="utf-8")
        existing.chmod(0o755)
        res = self._run(
            f'stdlib::init\nstdlib::announce_runners_start\nstdlib::runner shell o "{existing}" "{self.tmp}" ""\n',
            "#!/bin/bash\nexit 1\n",
        )
        self.assertEqual(res.returncode, 1)
        self.assertFalse(marker.exists())
        self.assertIn("ERROR", self.complete_file.read_text(encoding="utf-8"))

    def test_runner_executes_downloaded_shell_script(self) -> None:
        marker = self.tmp / "ran_ok"
        res = self._run(
            f'stdlib::init\nstdlib::announce_runners_start\nstdlib::runner shell o "{self.tmp}/sub/r.sh" "{self.tmp}" ""\n',
            f'#!/bin/bash\nprintf "#!/bin/bash\\ntouch \'{marker}\'\\n" > "${{@: -1}}"\n',
        )
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertTrue(marker.exists())

    def test_startup_script_avoids_fixed_tmp_paths(self) -> None:
        main_tf = (STARTUP_DIR / "main.tf").read_text(encoding="utf-8")
        self.assertNotIn("/tmp/prefix_file.json", main_tf)
        self.assertNotIn("/tmp/ansible_docker_settings.json", main_tf)
        self.assertIn('"/usr/local/ghpc/prefix_file.json"', main_tf)
        self.assertIn('"/usr/local/ghpc/ansible_docker_settings.json"', main_tf)

        docker_yml = (STARTUP_DIR / "files/install_docker.yml").read_text(encoding="utf-8")
        self.assertNotIn("/tmp/get-docker.sh", docker_yml)
        self.assertIn("ansible.builtin.tempfile:", docker_yml)
        self.assertIn("always:", docker_yml)
