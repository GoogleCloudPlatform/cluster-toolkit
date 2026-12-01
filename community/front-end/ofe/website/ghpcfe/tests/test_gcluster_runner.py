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

"""OFE deploys its blueprints through gcluster, not Terraform directly.

Like test_tf_state_backend.py, these tests import no Django.
"""

import importlib.util
import inspect
import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest import mock

OFE_DIR = Path(__file__).resolve().parents[3]
CLUSTER_MANAGER = OFE_DIR / "website" / "ghpcfe" / "cluster_manager"


def _load_utils():
    spec = importlib.util.spec_from_file_location(
        "ofe_gcluster_runner_utils", CLUSTER_MANAGER / "utils.py"
    )
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


utils = _load_utils()


class RunGclusterTests(unittest.TestCase):
    """run_gcluster logs to <base>/gcluster.log and fails like the old helpers."""

    def _run(self, returncode, output="out\n", args=("deploy", "dep",
                                                     "--auto-approve")):
        def fake_run(cmdline, cwd=None, env=None, stdout=None, stderr=None,
                     check=False):
            if cmdline[0] == "gcloud":
                self.gcloud_calls.append((cmdline, env))
                return subprocess.CompletedProcess(cmdline, 0)
            stdout.write(output.encode("utf-8"))
            self.calls.append((cmdline, cwd, env))
            return subprocess.CompletedProcess(cmdline, returncode)

        self.calls = []
        self.gcloud_calls = []
        with mock.patch.object(utils.subprocess, "run", side_effect=fake_run):
            return utils.run_gcluster(
                self.dir, *args,
                credentials_file=self.dir / "cloud_credentials",
            )

    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        self.dir = Path(self._tmp.name)
        self.addCleanup(self._tmp.cleanup)

    def test_runs_gcluster_in_base_dir_as_the_credential(self):
        log = self._run(0)
        cmdline, cwd, env = self.calls[0]
        self.assertEqual(
            cmdline,
            [utils.GCLUSTER_PATH, "--no-color", "deploy", "dep",
             "--auto-approve"],
        )
        self.assertEqual(cwd, self.dir)
        self.assertEqual(env["GOOGLE_APPLICATION_CREDENTIALS"],
                         str(self.dir / "cloud_credentials"))
        self.assertNotIn("SSH_AUTH_SOCK", env)
        self.assertEqual(log, self.dir / "gcluster.log")

    def test_credential_is_required(self):
        param = inspect.signature(utils.run_gcluster).parameters[
            "credentials_file"]
        self.assertIs(param.default, inspect.Parameter.empty)

    def test_hashicorp_packer_comes_before_cracklib_packer(self):
        cases = {
            "/usr/local/bin:/usr/sbin:/usr/bin":
                "/usr/local/bin:/usr/bin:/usr/sbin:/usr/bin",
            "/venv/bin:/usr/bin:/usr/sbin": "/venv/bin:/usr/bin:/usr/sbin",
            "/usr/sbin": "/usr/bin:/usr/sbin",
            "/usr/local/bin": "/usr/local/bin",
            "": "",
        }
        for path, expected in cases.items():
            with self.subTest(path=path):
                self.assertEqual(utils._hashicorp_packer_first(path), expected)

    def test_deploy_and_destroy_wait_for_the_state_lock(self):
        for command, waits in (("deploy", True), ("destroy", True),
                               ("create", False)):
            with self.subTest(command=command):
                self._run(0, args=(command, "dep"))
                env = self.calls[0][2]
                for tf_command in ("plan", "apply"):
                    value = env.get(f"TF_CLI_ARGS_{tf_command}")
                    if waits:
                        self.assertEqual(value, "-lock-timeout=45m")
                    else:
                        self.assertIsNone(value)

    def test_deploy_uses_its_own_gcloud_config_as_the_credential(self):
        (self.dir / "cloud_credentials").write_text(
            json.dumps({"project_id": "p1"}))
        self._run(0)
        env = self.calls[0][2]
        self.assertEqual(env["CLOUDSDK_CONFIG"], str(self.dir / ".gcloud_config"))
        (gcloud, gcloud_env), = self.gcloud_calls
        self.assertIn("activate-service-account", gcloud)
        self.assertIn("--project=p1", gcloud)
        self.assertEqual(gcloud_env["CLOUDSDK_CONFIG"], env["CLOUDSDK_CONFIG"])

    def test_stale_lock_is_checked_for_each_initialised_group(self):
        group = self.dir / "dep" / "primary"
        (group / ".terraform").mkdir(parents=True)
        (group / ".terraform" / "terraform.tfstate").write_text("{}")
        (self.dir / "dep" / "packer-image").mkdir()  # not initialised
        with mock.patch.object(utils, "_check_stale_state_lock") as check:
            self._run(0)
        check.assert_called_once()
        self.assertEqual(check.call_args.args[0], group)

    def test_failure_reports_only_this_commands_output(self):
        self._run(0, "Error: an older failure\n")
        with self.assertRaises(subprocess.CalledProcessError) as ctx:
            self._run(1, "Error: this one\n")
        self.assertIn(b"this one", ctx.exception.output)
        self.assertNotIn(b"older failure", ctx.exception.output)

    def test_lock_timeout_becomes_a_lock_error(self):
        group = self.dir / "dep" / "primary"
        (group / ".terraform").mkdir(parents=True)
        (group / ".terraform" / "terraform.tfstate").write_text("{}")
        lock_output = ("Error: Error acquiring the state lock\n"
                       "  ID:        1700000000000000\n"
                       "  Path:      gs://b/ns/vpcs/vpc_7/default.tflock\n"
                       "  Operation: OperationTypeApply\n")
        with mock.patch.object(utils, "_check_stale_state_lock"):
            with self.assertRaises(utils.TerraformStateLockError) as ctx:
                self._run(1, lock_output)
            self.assertIn("waited 45m", str(ctx.exception))
            # A later, unrelated failure is not reported as the old lock.
            with self.assertRaises(subprocess.CalledProcessError) as ctx:
                self._run(1, "Error: quota\n")
            self.assertNotIsInstance(ctx.exception,
                                     utils.TerraformStateLockError)

    def test_appends_every_command_to_one_log(self):
        self._run(0, "first\n")
        self._run(0, "second\n")
        text = (self.dir / "gcluster.log").read_text()
        self.assertEqual(text.count("$ gcluster deploy dep --auto-approve"), 2)
        self.assertLess(text.index("first"), text.index("second"))

    def test_logged_command_is_shell_quoted(self):
        def fake_run(cmdline, cwd, env, stdout, stderr, check):
            return subprocess.CompletedProcess(cmdline, 0)

        with mock.patch.object(utils.subprocess, "run", side_effect=fake_run):
            utils.run_gcluster(self.dir, "create", "my blueprint.yaml", "-w",
                               credentials_file=None)
        self.assertIn("$ gcluster create 'my blueprint.yaml' -w",
                      (self.dir / "gcluster.log").read_text())

    def test_failure_raises_called_process_error_with_log_tail(self):
        with self.assertRaises(subprocess.CalledProcessError) as ctx:
            self._run(3, "Error: quota exceeded\n")
        self.assertEqual(ctx.exception.returncode, 3)
        self.assertIn(b"quota exceeded", ctx.exception.output)


if __name__ == "__main__":
    unittest.main()
