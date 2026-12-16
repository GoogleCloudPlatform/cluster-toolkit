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

"""Tests for storing Terraform state in each resource's own bucket.

Every resource the front end provisions keeps its Terraform state in a Cloud
Storage bucket of its own, created by the first ("buckets") group of its
blueprint and deleted with it, rather than in a terraform.tfstate on the
server's local disk, which is lost when the server is rebuilt.

These tests are deliberately importable WITHOUT Django. The repository's
pre-commit configuration runs a bare `pytest` from the repository root on any
changed Python file, with no rootdir configuration and no DJANGO_SETTINGS_MODULE,
so a module that imported Django (or any ghpcfe module that does) at import time
would error during collection in CI. `utils` itself imports only the standard
library and PyYAML, so it is loaded here directly by path. filesystem.py is
loaded the same way, with its Django-dependent imports (models, site settings)
stubbed.
"""

import importlib.util
import json
import subprocess
import sys
import tempfile
import types
import unittest
from pathlib import Path
from unittest import mock

import yaml

OFE_DIR = Path(__file__).resolve().parents[3]
CLUSTER_MANAGER = OFE_DIR / "website" / "ghpcfe" / "cluster_manager"


def _load_utils():
    """Import cluster_manager/utils.py without importing the ghpcfe package."""
    spec = importlib.util.spec_from_file_location(
        "ofe_cluster_manager_utils", CLUSTER_MANAGER / "utils.py"
    )
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


utils = _load_utils()


class GetTerraformStateTests(unittest.TestCase):
    """State is read through `terraform state pull`, not from a local file."""

    STATE = {"version": 4, "outputs": {"vpc_id": {"value": "my-net"}}}

    def test_parses_pulled_state(self):
        completed = subprocess.CompletedProcess(
            args=[], returncode=0, stdout=json.dumps(self.STATE).encode()
        )
        with mock.patch.object(subprocess, "run", return_value=completed) as run:
            state = utils.get_terraform_state("/some/dir", {"A": "b"})
        self.assertEqual(state["outputs"]["vpc_id"]["value"], "my-net")
        cmdline = run.call_args.args[0]
        self.assertEqual(cmdline, ["terraform", "state", "pull"])

    def test_credentials_are_passed_through(self):
        completed = subprocess.CompletedProcess(
            args=[], returncode=0, stdout=json.dumps(self.STATE).encode()
        )
        creds = {"GOOGLE_APPLICATION_CREDENTIALS": "/tmp/creds.json"}
        with mock.patch.object(subprocess, "run", return_value=completed) as run:
            utils.get_terraform_state("/some/dir", creds)
        env = run.call_args.kwargs["env"]
        self.assertEqual(
            env["GOOGLE_APPLICATION_CREDENTIALS"], "/tmp/creds.json"
        )

    def test_unparseable_state_raises(self):
        completed = subprocess.CompletedProcess(
            args=[], returncode=0, stdout=b"not json"
        )
        with mock.patch.object(subprocess, "run", return_value=completed):
            with self.assertRaises(RuntimeError):
                utils.get_terraform_state("/some/dir")


class ResourceBucketsTests(unittest.TestCase):
    """The buckets group every blueprint starts with, and its names."""

    def test_bucket_base_is_ofe_name_and_random_hex(self):
        base = utils.new_bucket_base("My_Cluster.1")
        self.assertRegex(base, r"^ofe-my-cluster-1-[0-9a-f]{8}$")
        self.assertNotEqual(base, utils.new_bucket_base("My_Cluster.1"))

    def test_bucket_names_are_valid_whatever_the_name(self):
        for name in ("x" * 200, "google-net", "G00GLE", "---", ""):
            with self.subTest(name=name):
                bucket = utils.state_bucket_name(utils.new_bucket_base(name))
                self.assertLessEqual(len(bucket), 63)
                self.assertRegex(bucket, r"^[a-z0-9][a-z0-9-]*[a-z0-9]$")
                self.assertNotRegex(bucket, r"g[o0]{2}g[l1]e")

    def test_buckets_group_creates_exactly_the_named_bucket(self):
        group = utils.resource_buckets_group("s-tfstate")
        self.assertEqual(group["group"], utils.BUCKETS_GROUP)
        self.assertNotIn("terraform_backend", group)  # local state
        [module] = group["modules"]
        self.assertEqual(module["source"],
                         "modules/file-system/cloud-storage-bucket")
        self.assertEqual(module["settings"], {
            "name_prefix": "s-tfstate",
            "use_deployment_name_in_bucket_name": False,
            "random_suffix": False,
            "force_destroy": True,
            "enable_versioning": True,
        })

    def test_each_group_has_its_own_prefix(self):
        self.assertEqual(utils.state_backend("s-tfstate", "primary"), {
            "type": "gcs",
            "configuration": {"bucket": "s-tfstate", "prefix": "primary"},
        })


class DestroyDeploymentTests(unittest.TestCase):
    """destroy_deployment: a full destroy while the state bucket exists, the
    buckets group alone if it was never created, and an error if it was
    created but is gone (the state went with it)."""

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.base = Path(tmp.name)
        self.deployment = self.base / "dep"

    def _destroy(self, exists):
        with mock.patch.object(utils, "state_bucket_exists",
                               return_value=exists), \
                mock.patch.object(utils, "restore_buckets_state"), \
                mock.patch.object(utils, "run_gcluster") as run_gcluster:
            utils.destroy_deployment(self.base, "dep", "s-tfstate", "creds")
        return [c.args[1:] for c in run_gcluster.call_args_list]

    def _record_bucket(self, name):
        group = self.deployment / utils.BUCKETS_GROUP
        group.mkdir(parents=True)
        (group / "terraform.tfstate").write_text(json.dumps({"resources": [{
            "type": "google_storage_bucket",
            "instances": [{"attributes": {"name": name}}],
        }]}))

    def test_existing_state_bucket_destroys_every_group(self):
        # The buckets group last, in a separate run: test_gcluster_runner's
        # StateBucketTests covers a failure in between.
        self.assertEqual(self._destroy(True), [
            ("destroy", "dep", "--skip", utils.BUCKETS_GROUP, "--auto-approve"),
            ("destroy", "dep", "--only", utils.BUCKETS_GROUP, "--auto-approve"),
        ])

    def test_never_created_state_bucket_destroys_only_the_buckets(self):
        self.deployment.mkdir()  # a failed first deploy left its folder
        self.assertEqual(self._destroy(False), [
            ("destroy", "dep", "--only", utils.BUCKETS_GROUP, "--auto-approve"),
        ])

    def test_never_deployed_runs_nothing(self):
        self.assertEqual(self._destroy(False), [])

    def test_state_bucket_gone_after_creation_is_an_error(self):
        self._record_bucket("s-tfstate")
        with self.assertRaises(RuntimeError) as raised:
            self._destroy(False)
        self.assertIn("lost the Terraform state", str(raised.exception))
        self.assertIn("lost the Terraform state",
                      (self.base / utils.GCLUSTER_LOG).read_text())


class BlueprintBucketsTests(unittest.TestCase):
    """Every blueprint generator starts with the buckets group and gives its
    Terraform groups their own backends; none uses a shared bucket."""

    TEMPLATE = (OFE_DIR / "website" / "ghpcfe" / "templates" / "blueprint"
                / "cluster_config.yaml.j2")

    def test_cluster_template(self):
        text = self.TEMPLATE.read_text()
        self.assertNotIn("terraform_backend_defaults", text)
        self.assertLess(text.index("{{ buckets_group_yaml | safe }}"),
                        text.index("- group: primary"))
        primary = text[text.index("- group: primary"):]
        self.assertIn("bucket: {{ cluster.state_bucket }}", primary)
        self.assertIn("prefix: primary", primary)

    def test_generators_use_the_shared_helpers(self):
        for name in ("vpc.py", "filesystem.py", "image.py"):
            with self.subTest(module=name):
                text = (CLUSTER_MANAGER / name).read_text()
                self.assertNotIn("terraform_backend_defaults", text)
                self.assertIn("utils.resource_buckets_group(", text)
                self.assertIn("utils.state_backend(", text)
                self.assertIn("utils.destroy_deployment(", text)

    def test_no_module_reads_a_local_state_file(self):
        for path in CLUSTER_MANAGER.glob("*.py"):
            with self.subTest(module=path.name):
                for line in path.read_text().splitlines():
                    if line.lstrip().startswith("#") or '"""' in line:
                        continue
                    # .terraform/terraform.tfstate is the backend record
                    # `terraform init` writes, and the buckets group's local
                    # state is only read to tell whether it created a bucket.
                    if '".terraform"' in line or "BUCKETS_GROUP" in line:
                        continue
                    self.assertNotIn(
                        'terraform.tfstate"', line,
                        f"{path.name} still references a local state file",
                    )


def _load_filesystem():
    """Import cluster_manager/filesystem.py without Django.

    The module's only Django-dependent imports are the ghpcfe models and the
    site settings, neither of which write_filestore_yaml touches. They are
    stubbed in sys.modules for the duration of the import, and the module is
    placed in a throwaway package so its relative imports resolve to the
    stubs and to the already-loaded `utils`.
    """
    pkg = types.ModuleType("ofe_stub")
    pkg.__path__ = []
    manager = types.ModuleType("ofe_stub.cluster_manager")
    manager.__path__ = []
    manager.utils = utils
    models = types.ModuleType("ofe_stub.models")
    for name in ("GCPFilestoreFilesystem", "Filesystem", "FilesystemImpl"):
        setattr(models, name, mock.MagicMock())
    website = types.ModuleType("website")
    website.__path__ = []
    settings = types.ModuleType("website.settings")
    settings.SITE_NAME = "test-site"
    stubs = {
        "ofe_stub": pkg,
        "ofe_stub.cluster_manager": manager,
        "ofe_stub.cluster_manager.utils": utils,
        "ofe_stub.models": models,
        "website": website,
        "website.settings": settings,
    }
    with mock.patch.dict(sys.modules, stubs):
        spec = importlib.util.spec_from_file_location(
            "ofe_stub.cluster_manager.filesystem",
            CLUSTER_MANAGER / "filesystem.py",
        )
        module = importlib.util.module_from_spec(spec)
        sys.modules[spec.name] = module
        spec.loader.exec_module(module)
    return module


filesystem = _load_filesystem()


class FilesystemBlueprintYamlTests(unittest.TestCase):
    """The real Filestore blueprint writer: its buckets group, then the
    Filestore in a group whose state is in the filesystem's state bucket."""

    def test_generated_filesystem_yaml(self):
        fs = mock.MagicMock()
        fs.id = 12
        fs.name = "testfs"
        fs.state_bucket = "ofe-testfs-0a1b2c3d-tfstate"
        fs.cloud_credential.detail = json.dumps({"project_id": "proj"})
        fs.cloud_region = "europe-west4"
        fs.cloud_zone = "europe-west4-a"
        fs.vpc.cloud_id = "testnet"
        fs.capacity = 1024
        fs.exports.first.return_value.export_name = "/share"
        fs.get_performance_tier_display.return_value = "BASIC_HDD"

        with tempfile.TemporaryDirectory() as tmp:
            filesystem.write_filestore_yaml(fs, Path(tmp))
            doc = yaml.safe_load((Path(tmp) / "filesystem.yaml").read_text())

        self.assertNotIn("terraform_backend_defaults", doc)
        buckets, primary = doc["deployment_groups"]
        self.assertEqual(buckets, utils.resource_buckets_group(fs.state_bucket))
        self.assertEqual(primary["terraform_backend"],
                         utils.state_backend(fs.state_bucket, "primary"))
        [module] = primary["modules"]
        self.assertEqual(module["settings"], {
            "filestore_share_name": "share",
            "network_id": "projects/proj/global/networks/testnet",
            "zone": "europe-west4-a",
            "size_gb": 1024,
            "filestore_tier": "BASIC_HDD",
        })


class StaleStateLockTests(unittest.TestCase):
    """A provably stale lock fails fast with the recovery command.

    A lock is stale only if Terraform was killed while holding it. It is
    reported only when it was taken on this host and no terraform process
    here runs in the resource's directory; otherwise Terraform runs and
    waits. The lock is never removed automatically.
    """

    HOST = "livetest1-server"
    GENERATION = 1760566563123456

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = Path(tmp.name)
        self.creds = str(self.dir / "cloud_credentials")
        self._write_backend("gcs")
        self.env = {"GOOGLE_APPLICATION_CREDENTIALS": self.creds}
        for target, value in (
            ("socket.gethostname", f"{self.HOST}.c.example.internal"),
            ("_terraform_running_in", False),
        ):
            patcher = mock.patch.object(
                utils.socket if target.startswith("socket") else utils,
                target.split(".")[-1], return_value=value,
            )
            setattr(self, target.split(".")[-1].strip("_"), patcher.start())
            self.addCleanup(patcher.stop)

    def _write_backend(self, backend_type):
        marker = self.dir / ".terraform" / "terraform.tfstate"
        marker.parent.mkdir(exist_ok=True)
        marker.write_text(json.dumps({
            "version": 3,
            "backend": {
                "type": backend_type,
                "config": {"bucket": "state-bkt", "prefix": "ns/vpcs/vpc_1"},
            },
        }))

    def _client(self, who=None):
        """A storage client whose lock object is held by `who` (None: free)."""
        client = mock.MagicMock()
        if who is None:
            client.bucket.return_value.get_blob.return_value = None
            return client
        blob = mock.MagicMock()
        blob.generation = self.GENERATION
        blob.download_as_bytes.return_value = json.dumps({
            "ID": "8c0ab9f4-random-id",
            "Operation": "OperationTypeApply",
            "Who": who,
            "Version": "1.16.1",
            "Created": "2026-10-15T22:16:03.123456789Z",
            "Path": "gs://state-bkt/ns/vpcs/vpc_1/default.tflock",
        }).encode()
        client.bucket.return_value.get_blob.return_value = blob
        return client

    def _run(self, client=None):
        """The check, then a stand-in for the Terraform run it guards
        (called once if the check lets it run)."""
        run = mock.MagicMock()
        patch = mock.patch.object(utils, "_gcs_client", return_value=client) if client is not None \
            else mock.patch.object(utils, "_gcs_client", side_effect=AssertionError("not checked"))
        with patch:
            utils._check_stale_state_lock(self.dir, ["terraform", "plan"], self.creds)
        run()
        return run

    def test_no_lock_object_runs_terraform(self):
        client = self._client(None)
        run = self._run(client)
        run.assert_called_once()
        client.bucket.assert_called_with("state-bkt")
        client.bucket.return_value.get_blob.assert_called_with(
            "ns/vpcs/vpc_1/default.tflock"
        )

    def test_lock_held_by_another_host_runs_and_waits(self):
        run = self._run(self._client("gcluster@other-server"))
        run.assert_called_once()

    def test_lock_held_by_live_process_here_runs(self):
        self.terraform_running_in.return_value = True
        run = self._run(self._client(f"gcluster@{self.HOST}"))
        run.assert_called_once()

    def test_stale_lock_raises_before_terraform_runs(self):
        client = self._client(f"gcluster@{self.HOST}")
        with self.assertLogs(utils.logger, "ERROR"):
            with self.assertRaises(utils.TerraformStateLockError) as ctx:
                self._run(client)
        message = str(ctx.exception)
        for expected in (
            str(self.dir),
            f"Lock ID:   {self.GENERATION}",
            "OperationTypeApply",
            f"gcluster@{self.HOST}",
            "Age:",
            "2026-10-15T22:16:03",
            "no Terraform process on this server holds it",
            f"cd {self.dir} && GOOGLE_APPLICATION_CREDENTIALS={self.creds}"
            f" terraform force-unlock -force {self.GENERATION}",
        ):
            with self.subTest(expected=expected):
                self.assertIn(expected, message)
        self.assertNotIn("Age:       unknown", message)
        self.assertEqual(ctx.exception.stderr, message.encode())
        client.bucket.return_value.get_blob.return_value.delete.assert_not_called()

    def test_stale_lock_not_reported_if_released_meanwhile(self):
        client = self._client(f"gcluster@{self.HOST}")
        blob = client.bucket.return_value.get_blob.return_value
        client.bucket.return_value.get_blob.side_effect = [blob, None]
        run = self._run(client)
        run.assert_called_once()

    def test_check_error_logs_warning_and_runs(self):
        with mock.patch.object(
            utils, "_gcs_client", side_effect=RuntimeError("storage down")
        ):
            with self.assertLogs(utils.logger, "WARNING") as logs:
                utils._check_stale_state_lock(self.dir, ["terraform", "plan"], self.creds)
        self.assertIn("storage down", "\n".join(logs.output))

    def test_non_gcs_backend_skips_check(self):
        self._write_backend("local")
        self._run().assert_called_once()

    def test_missing_backend_record_skips_check(self):
        (self.dir / ".terraform" / "terraform.tfstate").unlink()
        self._run().assert_called_once()

    def test_lock_timeout_is_reported_from_output(self):
        output = (
            "\nError: Error acquiring the state lock\n\n"
            "Error message: writing \"gs://state-bkt/ns/vpcs/vpc_1/"
            "default.tflock\" failed: googleapi: Error 412\n"
            "Lock Info:\n"
            "  ID:        1760566999000001\n"
            "  Path:      gs://state-bkt/ns/vpcs/vpc_1/default.tflock\n"
            "  Operation: OperationTypeApply\n"
            "  Who:       gcluster@other-server\n"
            "  Version:   1.16.1\n"
            "  Created:   2026-10-15 22:16:03.123456789 +0000 UTC\n"
            "  Info:\n"
        )
        err = subprocess.CalledProcessError(1, ["terraform", "plan"])
        with mock.patch.object(utils, "_gcs_client", return_value=self._client(None)):
            with self.assertLogs(utils.logger, "ERROR"):
                with self.assertRaises(utils.TerraformStateLockError) as ctx:
                    utils._raise_if_lock_timeout_in(err, self.dir, output, self.creds)
        message = str(ctx.exception)
        self.assertIn("waited 45m", message)
        self.assertIn("gcluster@other-server", message)
        self.assertIn("terraform force-unlock -force 1760566999000001", message)
        self.assertIs(ctx.exception.__cause__, err)

    def test_other_failures_are_left_alone(self):
        err = subprocess.CalledProcessError(1, ["terraform", "plan"])
        utils._raise_if_lock_timeout_in(err, self.dir, "Error: Invalid reference\n", self.creds)

    def test_error_is_a_called_process_error(self):
        err = utils.TerraformStateLockError(["terraform", "plan"], "locked")
        self.assertIsInstance(err, subprocess.CalledProcessError)
        self.assertEqual(err.returncode, 1)
        self.assertEqual(str(err), "locked")


@unittest.skipUnless(Path("/proc/self/cwd").exists(), "needs Linux /proc")
class TerraformProcessScanTests(unittest.TestCase):
    """The process scan finds a process named terraform by working directory."""

    def test_finds_terraform_only_in_its_directory(self):
        with tempfile.TemporaryDirectory() as tmp:
            work, other = Path(tmp) / "work", Path(tmp) / "other"
            work.mkdir()
            other.mkdir()
            fake = Path(tmp) / "terraform"
            fake.symlink_to(sys.executable)
            proc = subprocess.Popen(
                [str(fake), "-c", "import time; time.sleep(30)"], cwd=work
            )
            try:
                self.assertTrue(utils._terraform_running_in(work))
                self.assertFalse(utils._terraform_running_in(other))
            finally:
                proc.kill()
                proc.wait()

    def test_unreadable_process_directory_counts_as_running(self):
        # Another user's terraform: its cwd can't be read, so it may hold the
        # lock and must not let the lock be called stale.
        with tempfile.TemporaryDirectory() as tmp:
            work, proc_root = Path(tmp) / "work", Path(tmp) / "proc"
            (proc_root / "4242").mkdir(parents=True)
            (proc_root / "4242" / "comm").write_text("terraform\n")
            (proc_root / "4242" / "cwd").symlink_to(work)
            work.mkdir()
            real_resolve = Path.resolve

            def resolve(path, strict=False):
                if path.name == "cwd":
                    raise PermissionError(13, "Permission denied", str(path))
                return real_resolve(path, strict=strict)

            with mock.patch.object(Path, "resolve", resolve):
                self.assertTrue(utils._terraform_running_in(work, proc_root=proc_root))


if __name__ == "__main__":
    unittest.main()
