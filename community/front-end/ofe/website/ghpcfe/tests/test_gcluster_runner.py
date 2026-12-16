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
import os
import subprocess
import sys
import tempfile
import types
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
        def fake_run(cmdline, cwd=None, env=None, stdin=None, stdout=None,
                     stderr=None, check=False):
            if cmdline[0] == "gcloud":
                self.gcloud_calls.append((cmdline, env))
                return subprocess.CompletedProcess(cmdline, 0)
            stdout.write(output.encode("utf-8"))
            self.calls.append((cmdline, cwd, env))
            self.stdins.append(stdin)
            return subprocess.CompletedProcess(cmdline, returncode)

        self.calls = []
        self.stdins = []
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
        # Seeded so the SSH agent check holds without one in CI.
        with mock.patch.dict(os.environ, {"SSH_AUTH_SOCK": "/tmp/agent"}):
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
        # Never waits on a prompt.
        self.assertEqual(self.stdins, [subprocess.DEVNULL])

    def test_deployment_folder_must_be_a_plain_name(self):
        for folder in (None, "", "-w", "--force", ".", "..", "../other",
                       "/abs", "a/b", 7):
            with self.subTest(folder=folder):
                with self.assertRaises(ValueError):
                    self._run(0, args=("destroy", folder, "--auto-approve"))
                self.assertEqual(self.calls, [])

    def test_deployment_folder_may_be_a_path(self):
        self._run(0, args=("destroy", Path("dep"), "--auto-approve"))
        self.assertEqual(self.calls[0][0][2:4], ["destroy", Path("dep")])
        self.assertIn("$ gcluster destroy dep --auto-approve",
                      (self.dir / "gcluster.log").read_text())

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
            "/usr/sbin/:/usr/bin": "/usr/bin:/usr/sbin/:/usr/bin",
            "/sbin:/bin:/usr/sbin:/usr/bin":
                "/usr/bin:/sbin:/bin:/usr/sbin:/usr/bin",
            "/usr/local/bin": "/usr/local/bin",
            "": "",
        }
        for path, expected in cases.items():
            with self.subTest(path=path):
                self.assertEqual(utils._hashicorp_packer_first(path), expected)

    def test_deploy_and_destroy_applies_wait_for_the_state_lock(self):
        # gcluster's plan always passes -lock-timeout=0s, which overrides
        # TF_CLI_ARGS_plan, so only the apply can be made to wait.
        for command, waits in (("deploy", True), ("destroy", True),
                               ("create", False)):
            with self.subTest(command=command):
                self._run(0, args=(command, "dep"))
                env = self.calls[0][2]
                self.assertEqual(env.get("TF_CLI_ARGS_apply"),
                                 "-lock-timeout=45m" if waits else None)
                self.assertIsNone(env.get("TF_CLI_ARGS_plan"))

    def test_apply_lock_wait_keeps_inherited_apply_arguments(self):
        with mock.patch.dict(os.environ, {"TF_CLI_ARGS_apply": "-parallelism=4"}):
            self._run(0)
        self.assertEqual(self.calls[0][2]["TF_CLI_ARGS_apply"],
                         "-parallelism=4 -lock-timeout=45m")

    def test_deploy_uses_its_own_gcloud_config_as_the_credential(self):
        (self.dir / "cloud_credentials").write_text(
            json.dumps({"project_id": "p1"}))
        self._run(0)
        env = self.calls[0][2]
        self.assertEqual(env["CLOUDSDK_CONFIG"], str(self.dir / ".gcloud_config"))
        # gcloud keeps the service account's key there.
        self.assertEqual((self.dir / ".gcloud_config").stat().st_mode & 0o777,
                         0o700)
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

    def test_stale_lock_is_checked_after_create_moved_the_groups(self):
        # `gcluster create -w` moves the initialised groups aside and writes
        # uninitialised ones; their backend is read from the moved copy.
        dep = self.dir / "dep"
        earlier = dep / ".ghpc" / "previous_deployment_groups"
        for group in ("primary", "removed"):
            (earlier / group / ".terraform").mkdir(parents=True)
            (earlier / group / ".terraform" / "terraform.tfstate").write_text(
                "{}")
        (dep / "primary").mkdir()
        with mock.patch.object(utils, "_check_stale_state_lock") as check:
            self._run(0)
        check.assert_called_once()
        self.assertEqual(check.call_args.args[0], earlier / "primary")
        self.assertEqual(tuple(check.call_args.args[3]), (dep / "primary",))

    def test_stale_lock_check_looks_for_terraform_in_running_dirs(self):
        group, other = self.dir / "primary", self.dir / "moved"
        lock = {"ID": "1", "Who": "gcluster@" + utils.socket.gethostname()}
        with mock.patch.object(utils, "_gcs_backend_config",
                               return_value=("b", "p")), \
                mock.patch.object(utils, "_read_gcs_state_lock",
                                  return_value=lock), \
                mock.patch.object(utils, "_state_lock_message",
                                  return_value="stale"):
            for running_in, stale in ((other, False), (None, True)):
                with self.subTest(running_in=running_in), \
                        mock.patch.object(
                            utils, "_terraform_running_in",
                            side_effect=lambda d, r=running_in: d == r):
                    check = lambda: utils._check_stale_state_lock(
                        group, ["gcluster"], "creds", running_dirs=(other,))
                    if stale:
                        with self.assertRaises(utils.TerraformStateLockError):
                            check()
                    else:
                        check()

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
            # gcluster's plan does not wait, so the message must not say so.
            self.assertNotIn("waited", str(ctx.exception))
            self.assertIn("does not wait", str(ctx.exception))
            self.assertIn("1700000000000000", str(ctx.exception))
            # A later, unrelated failure is not reported as the old lock.
            with self.assertRaises(subprocess.CalledProcessError) as ctx:
                self._run(1, "Error: quota\n")
            self.assertNotIsInstance(ctx.exception,
                                     utils.TerraformStateLockError)

    def test_lock_error_found_once_deploy_initialised_the_groups(self):
        # Before the deploy, `gcluster create -w` left no initialised group;
        # the deploy's own `terraform init` set one up before failing.
        group = self.dir / "dep" / "primary"

        def fail_after_init(cmdline, cwd=None, env=None, stdin=None,
                            stdout=None, stderr=None, check=False):
            if cmdline[0] == "gcloud":
                return subprocess.CompletedProcess(cmdline, 0)
            (group / ".terraform").mkdir(parents=True)
            (group / ".terraform" / "terraform.tfstate").write_text("{}")
            stdout.write(b"Error: Error acquiring the state lock\n"
                         b"  ID:        1700000000000000\n")
            return subprocess.CompletedProcess(cmdline, 1)

        with mock.patch.object(utils.subprocess, "run",
                               side_effect=fail_after_init):
            with self.assertRaises(utils.TerraformStateLockError) as ctx:
                utils.run_gcluster(self.dir, "deploy", "dep", "--auto-approve",
                                   credentials_file=None)
        self.assertIn(f"cd {group}", str(ctx.exception))

    def test_locked_group_is_matched_on_whole_prefix(self):
        groups = []
        for name, prefix in (("a", "ns/vpcs/vpc_1"), ("b", "ns/vpcs/vpc_10")):
            group = self.dir / name
            (group / ".terraform").mkdir(parents=True)
            (group / ".terraform" / "terraform.tfstate").write_text(json.dumps(
                {"backend": {"type": "gcs",
                             "config": {"bucket": "b", "prefix": prefix}}}))
            groups.append(group)
        output = ("Path: gs://b/somewhere/else\n"  # earlier output
                  "Error: Error acquiring the state lock\n"
                  "  Path:      gs://b/ns/vpcs/vpc_10/default.tflock\n")
        self.assertEqual(utils._locked_group_dir(groups, output), groups[1])

    def test_appends_every_command_to_one_log(self):
        self._run(0, "first\n")
        self._run(0, "second\n")
        text = (self.dir / "gcluster.log").read_text()
        self.assertEqual(text.count("$ gcluster deploy dep --auto-approve"), 2)
        self.assertLess(text.index("first"), text.index("second"))

    def test_logged_command_is_shell_quoted(self):
        def fake_run(cmdline, cwd, env, stdin, stdout, stderr, check):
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


    def test_every_command_skips_gclusters_own_state_bucket(self):
        # create included: it would otherwise check, and wrongly log, that
        # deploy will create the bucket.
        for command in ("create", "deploy", "destroy"):
            with self.subTest(command=command):
                self._run(0, args=(command, "dep"))
                self.assertEqual(
                    self.calls[0][2].get("GHPC_SKIP_BUCKET_CREATION"), "true")


class _NotFound(Exception):
    pass


def _google_stubs():
    """google.api_core.exceptions.NotFound, as utils imports it, without the
    Cloud client libraries."""
    modules = {name: types.ModuleType(name) for name in (
        "google", "google.api_core", "google.api_core.exceptions")}
    modules["google.api_core.exceptions"].NotFound = _NotFound
    return mock.patch.dict(sys.modules, modules)


class StateBucketTests(unittest.TestCase):
    """A resource's state bucket: destroyed last, and the buckets group's
    local state kept as a copy in it."""

    BUCKET = "ofe-x-0a1b2c3d-tfstate"

    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self._tmp.cleanup)
        self.base = Path(self._tmp.name)
        self.state = self.base / "dep" / "buckets" / "terraform.tfstate"
        self.blobs = {}
        client = mock.MagicMock()

        def blob(name):
            b = mock.MagicMock()
            b.upload_from_filename.side_effect = (
                lambda f: self.blobs.__setitem__(name, Path(f).read_text()))

            def download(f):
                if name not in self.blobs:
                    raise _NotFound(name)
                Path(f).write_text(self.blobs[name])
            b.download_to_filename.side_effect = download
            return b
        client.bucket.return_value.blob.side_effect = blob
        patches = [
            mock.patch.object(utils, "_gcs_client", return_value=client),
            mock.patch.object(utils, "state_bucket_exists",
                              side_effect=lambda b, c: self.exists),
            _google_stubs(),
        ]
        for patch in patches:
            patch.start()
            self.addCleanup(patch.stop)
        self.exists = True

    def _write_state(self, bucket=BUCKET):
        self.state.parent.mkdir(parents=True, exist_ok=True)
        self.state.write_text(json.dumps({"resources": [{
            "type": "google_storage_bucket",
            "instances": [{"attributes": {"name": bucket}}]}]}))

    def test_bucket_is_destroyed_only_after_the_other_groups(self):
        with mock.patch.object(utils, "run_gcluster") as run:
            utils.destroy_deployment(self.base, "dep", self.BUCKET, "c")
        self.assertEqual([c.args[1:4] for c in run.call_args_list], [
            ("destroy", "dep", "--skip"), ("destroy", "dep", "--only")])
        self.assertEqual({c.args[4] for c in run.call_args_list},
                         {utils.BUCKETS_GROUP})

    def test_a_failed_group_keeps_the_bucket_and_its_state(self):
        failed = subprocess.CalledProcessError(1, ["gcluster", "destroy"])
        with mock.patch.object(utils, "run_gcluster",
                               side_effect=failed) as run:
            with self.assertRaises(subprocess.CalledProcessError):
                utils.destroy_deployment(self.base, "dep", self.BUCKET, "c")
        run.assert_called_once()
        self.assertEqual(run.call_args.args[3:5],
                         ("--skip", utils.BUCKETS_GROUP))

    def test_deploy_copies_the_buckets_state_into_the_bucket(self):
        self._write_state()
        failed = subprocess.CalledProcessError(1, ["gcluster", "deploy"])
        # Even when a later group fails: the bucket exists by then.
        with mock.patch.object(utils, "run_gcluster", side_effect=failed):
            with self.assertRaises(subprocess.CalledProcessError):
                utils.deploy_deployment(self.base, "dep", self.BUCKET, "c")
        self.assertEqual(self.blobs[utils.BUCKETS_STATE_COPY],
                         self.state.read_text())

    def test_lost_local_state_is_restored_before_deploy_and_destroy(self):
        self._write_state()
        self.blobs[utils.BUCKETS_STATE_COPY] = self.state.read_text()
        for action in (utils.deploy_deployment, utils.destroy_deployment):
            with self.subTest(action=action.__name__):
                self.state.unlink()
                seen = []
                with mock.patch.object(
                        utils, "run_gcluster",
                        side_effect=lambda *a, **k: seen.append(
                            self.state.exists())):
                    action(self.base, "dep", self.BUCKET, "c")
                self.assertTrue(seen and all(seen))
                self.assertIn(self.BUCKET, self.state.read_text())

    def test_no_copy_leaves_the_local_state_alone(self):
        self._write_state("another-bucket")
        before = self.state.read_text()
        utils.restore_buckets_state(self.base, self.base / "dep",
                                    self.BUCKET, "c")
        self.assertEqual(self.state.read_text(), before)
        self.assertFalse(self.state.with_name(
            "terraform.tfstate.restoring").exists())


class BucketNameTests(unittest.TestCase):

    def test_no_name_contains_google(self):
        for name in ("google", "googooglegle", "my-g00gle-x", "GoOgLe1"):
            with self.subTest(name=name):
                base = utils.new_bucket_base(name)
                self.assertNotRegex(base, r"g[o0]{2}g[l1]e")
                self.assertNotIn("--", base)
                self.assertRegex(base, r"^ofe-([a-z0-9-]+-)?[0-9a-f]{8}$")


if __name__ == "__main__":
    unittest.main()
