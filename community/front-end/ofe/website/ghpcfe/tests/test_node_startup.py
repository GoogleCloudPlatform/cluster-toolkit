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

"""Tests for the Spack directory and what cluster nodes boot from.

Each node role boots from a startup-script module (ClusterInfo._startup_module):
the role's setup scripts and, on the controller, the C2 daemon.
clusterinfo.py is loaded without Django, as in test_post_apply_state.py.
"""

import ast
import importlib.util
import shutil
import string
import subprocess
import sys
import types
import unittest
from pathlib import Path
from unittest import mock

import yaml

OFE_DIR = Path(__file__).resolve().parents[3]
GHPCFE = OFE_DIR / "website" / "ghpcfe"
CLUSTER_MANAGER = GHPCFE / "cluster_manager"
STARTUP = OFE_DIR / "infrastructure_files" / "cluster_startup"
BASH = shutil.which("bash") or "/bin/bash"

BUCKET = "ofe-bucket"
TOPIC = "projects/p/topics/t"
SUBSCRIPTION = "projects/p/subscriptions/s"


def _module(name, **attrs):
    module = types.ModuleType(name)
    module.__dict__.update(attrs)
    return module


def _package(name, **attrs):
    package = _module(name, **attrs)
    package.__path__ = []
    return package


def _load_utils():
    spec = importlib.util.spec_from_file_location(
        "ofe_bootstrap_utils", CLUSTER_MANAGER / "utils.py"
    )
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


utils = _load_utils()


def _load_clusterinfo():
    """Load clusterinfo.py by path with its Django and cloud imports stubbed."""
    stubs = {
        "ofe_bootstrap": _package("ofe_bootstrap"),
        "ofe_bootstrap.cluster_manager": _package(
            "ofe_bootstrap.cluster_manager", utils=utils
        ),
        "ofe_bootstrap.cluster_manager.utils": utils,
        "ofe_bootstrap.cluster_manager.c2": mock.MagicMock(),
        "ofe_bootstrap.cluster_manager.cloud_info": mock.MagicMock(),
        "ofe_bootstrap.models": mock.MagicMock(),
        "django": _package("django"),
        "django.template": _module("django.template", engines={}),
        "django.utils": _module("django.utils", timezone=mock.MagicMock()),
        "google": _package("google"),
        "google.api_core": _package("google.api_core"),
        "google.api_core.exceptions": _module(
            "google.api_core.exceptions", PermissionDenied=Exception
        ),
        "website": _package("website"),
        "website.settings": _module("website.settings", SITE_NAME="test-site"),
    }
    with mock.patch.dict(sys.modules, stubs):
        spec = importlib.util.spec_from_file_location(
            "ofe_bootstrap.cluster_manager.clusterinfo",
            CLUSTER_MANAGER / "clusterinfo.py",
        )
        module = importlib.util.module_from_spec(spec)
        sys.modules[spec.name] = module
        spec.loader.exec_module(module)
    return module


clusterinfo = _load_clusterinfo()


class ValidateSpackDirTests(unittest.TestCase):
    """validate_spack_dir accepts plain absolute paths only."""

    def test_valid_paths(self):
        for path in (
            "/opt/cluster/spack",
            "/home/spack",
            "/apps/spack-v0.23.1_gcc",
            "/opt/cluster/.spack/",
            "/opt/spack..old",
        ):
            with self.subTest(path=path):
                self.assertIsNone(utils.validate_spack_dir(path))

    def test_invalid_paths(self):
        for path in (
            "",
            "/",
            "opt/cluster/spack",
            "~/spack",
            "/opt/cluster/spack\n",
            "/opt/my spack",
            "/opt/sp\u00e4ck",
            "/opt/cluster/../spack",
            "/opt/..",
            None,
            42,
        ):
            with self.subTest(path=path):
                self.assertIsNotNone(utils.validate_spack_dir(path))

    def test_rejects_every_other_ascii_character(self):
        allowed = set(string.ascii_letters + string.digits + "._/-")
        for char in map(chr, range(128)):
            if char not in allowed:
                with self.subTest(char=char):
                    self.assertIsNotNone(
                        utils.validate_spack_dir(f"/opt/a{char}b")
                    )


class ClusterModelTests(unittest.TestCase):
    """Cluster.spackdir is validated by the model, which ClusterForm, the
    cluster API serializer and the admin all run. models.py needs Django, so
    the field is checked on its source, and SpackDirValidator is compiled from
    that source and run with a stand-in ValidationError.
    """

    @classmethod
    def setUpClass(cls):
        cls.tree = ast.parse((GHPCFE / "models.py").read_text(encoding="utf-8"))

    def test_spackdir_field_uses_validator(self):
        cluster = next(
            node
            for node in self.tree.body
            if isinstance(node, ast.ClassDef) and node.name == "Cluster"
        )
        field = next(
            node.value
            for node in cluster.body
            if isinstance(node, ast.Assign)
            and [ast.unparse(target) for target in node.targets] == ["spackdir"]
        )
        validators = next(
            (
                keyword.value
                for keyword in field.keywords
                if keyword.arg == "validators"
            ),
            None,
        )
        self.assertIsNotNone(validators, "Cluster.spackdir has no validators")
        self.assertIn(
            "SpackDirValidator", [ast.unparse(v) for v in validators.elts]
        )

    def test_validator_raises_for_invalid_values(self):
        definition = next(
            node
            for node in self.tree.body
            if isinstance(node, ast.FunctionDef)
            and node.name == "SpackDirValidator"
        )
        namespace = {
            "validate_spack_dir": utils.validate_spack_dir,
            "ValidationError": ValueError,
        }
        module = ast.Module(body=[definition], type_ignores=[])
        exec(compile(module, "models.py", "exec"), namespace)  # pylint: disable=exec-used
        validator = namespace["SpackDirValidator"]
        validator("/opt/cluster/spack")
        for value in ("relative/spack", "/opt/my spack", "/opt/cluster/../spack"):
            with self.subTest(value=value):
                with self.assertRaises(ValueError):
                    validator(value)


class StartupModuleTests(unittest.TestCase):
    """The startup-script module each node role boots from."""

    def setUp(self):
        c2 = mock.MagicMock()
        c2.get_topic_path.return_value = TOPIC
        c2.get_cluster_subscription_path.return_value = SUBSCRIPTION
        patcher = mock.patch.object(clusterinfo, "c2", c2)
        patcher.start()
        self.addCleanup(patcher.stop)

    def _module(self, role, use_containers=False, spack_dir="/opt/cluster/spack"):
        info = object.__new__(clusterinfo.ClusterInfo)
        info.cluster = types.SimpleNamespace(id=7, spackdir=spack_dir)
        info.config = {"baseDir": OFE_DIR, "server": {"gcs_bucket": BUCKET}}
        info.use_containers = use_containers
        return info._startup_module(role)  # pylint: disable=protected-access

    @staticmethod
    def _destinations(module):
        return [r["destination"] for r in module["settings"]["runners"]]

    def test_each_role_runs_its_scripts_in_order(self):
        self.assertEqual(self._destinations(self._module("controller")), [
            "node_setup.sh", "spack_install.sh", "spack_setup.sh",
            "/usr/local/sbin/ghpcfe_c2daemon.py",
            "/usr/local/etc/ghpcfe_c2.yaml",
            "/etc/systemd/system/ghpcfe_c2.service",
            # Last: the daemon reporting in marks the cluster ready.
            "c2_daemon_install.sh",
        ])
        for role in ("login", "compute"):
            with self.subTest(role=role):
                self.assertEqual(self._destinations(self._module(role)), [
                    "node_setup.sh", "dev_env.sh", "spack_setup.sh"])

    def test_containers_only_where_jobs_run_them(self):
        for role, expected in (("controller", True), ("compute", True),
                               ("login", False)):
            with self.subTest(role=role):
                destinations = self._destinations(
                    self._module(role, use_containers=True))
                self.assertEqual("containers.sh" in destinations, expected)
                self.assertNotIn("containers.sh",
                                 self._destinations(self._module(role)))

    def test_only_the_roles_account_reads_its_bucket(self):
        for role, profile in clusterinfo.ClusterInfo._SA_PROFILES.items():
            with self.subTest(role=role):
                module = self._module(role)
                self.assertEqual(module["id"], f"{role}_startup")
                self.assertEqual(module["source"], "modules/scripts/startup-script")
                self.assertEqual(module["settings"]["bucket_viewers"], [
                    f"serviceAccount:$({profile}.service_account_email)"])

    def test_every_source_exists_and_every_script_parses(self):
        for role in ("controller", "login", "compute"):
            for runner in self._module(role, use_containers=True)["settings"]["runners"]:
                if "source" not in runner:
                    continue
                with self.subTest(role=role, runner=runner["destination"]):
                    source = Path(runner["source"])
                    self.assertTrue(source.is_file(), source)
                    if runner["type"] == "shell":
                        result = subprocess.run([BASH, "-n", str(source)],
                                                capture_output=True, text=True,
                                                check=False)
                        self.assertEqual(result.returncode, 0, result.stderr)

    def test_spack_scripts_get_the_spack_directory(self):
        for runner in self._module("controller")["settings"]["runners"]:
            with self.subTest(runner=runner["destination"]):
                if runner["destination"].startswith("spack_"):
                    self.assertEqual(runner["args"], "/opt/cluster/spack")
                else:
                    self.assertNotIn("args", runner)

    def test_invalid_spack_dir_is_refused(self):
        for value in ("relative/spack", "/opt/my spack", "/opt/cluster/../spack",
                      "/opt/x; rm -rf /"):
            with self.subTest(value=value):
                with self.assertRaises(ValueError):
                    self._module("compute", spack_dir=value)

    def test_c2_daemon_configuration(self):
        runners = {r["destination"]: r
                   for r in self._module("controller")["settings"]["runners"]}
        config = yaml.safe_load(runners["/usr/local/etc/ghpcfe_c2.yaml"]["content"])
        self.assertEqual(config, {
            "topic_path": TOPIC,
            "subscription_path": SUBSCRIPTION,
            "cluster_id": 7,
            "cluster_bucket": BUCKET,
            "spack_path": "/opt/cluster/spack",
        })

    def test_c2_daemon_runs_in_the_virtualenv_it_is_installed_in(self):
        install = (STARTUP / "c2_daemon" / "install.sh").read_text()
        unit = (STARTUP / "c2_daemon" / "ghpcfe_c2.service").read_text()
        self.assertIn("venv=/opt/ofe/c2-venv", install)
        self.assertIn("ExecStart=/opt/ofe/c2-venv/bin/python "
                      "/usr/local/sbin/ghpcfe_c2daemon.py", unit)


if __name__ == "__main__":
    unittest.main()
