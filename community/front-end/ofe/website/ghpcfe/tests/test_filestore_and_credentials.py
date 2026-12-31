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

"""Unit tests for Filestore blueprint serialization and credential file handling.

Importable without Django so root pytest/unittest runs these tests directly.
"""

import ast
import importlib.util
import json
import os
import re
import stat
import sys
import tempfile
import types
import unittest
import warnings
from pathlib import Path
from unittest import mock

import yaml

GHPCFE_DIR = Path(__file__).resolve().parents[1]
CLUSTER_MANAGER = GHPCFE_DIR / "cluster_manager"
MODELS_PATH = GHPCFE_DIR / "models.py"
FORMS_PATH = GHPCFE_DIR / "forms.py"


def _load_module(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


def _load_filesystem_module():
    utils = _load_module("ofe_fs_test_utils", CLUSTER_MANAGER / "utils.py")

    pkg = types.ModuleType("ofe_fs_stub")
    pkg.__path__ = []
    manager = types.ModuleType("ofe_fs_stub.cluster_manager")
    manager.__path__ = []
    manager.utils = utils

    class _FilesystemImpl:
        BUILT_IN = 0
        GCPFILESTORE = 1
        IMPORTED = 2

        def __init__(self, val):
            self.val = val

        def __eq__(self, other):
            return self.val == (other.val if isinstance(other, _FilesystemImpl) else other)

    models_mod = types.ModuleType("ofe_fs_stub.models")
    models_mod.GCPFilestoreFilesystem = type("GCPFilestoreFilesystem", (), {})
    models_mod.Filesystem = type("Filesystem", (), {})
    models_mod.FilesystemImpl = _FilesystemImpl

    website_pkg = types.ModuleType("website")
    website_pkg.__path__ = []
    website_settings = types.ModuleType("website.settings")
    website_settings.SITE_NAME = "test-ofe"

    stubs = {
        "ofe_fs_stub": pkg,
        "ofe_fs_stub.models": models_mod,
        "ofe_fs_stub.cluster_manager": manager,
        "ofe_fs_stub.cluster_manager.utils": utils,
        "website": website_pkg,
        "website.settings": website_settings,
    }
    with mock.patch.dict(sys.modules, stubs):
        spec = importlib.util.spec_from_file_location(
            "ofe_fs_stub.cluster_manager.filesystem",
            CLUSTER_MANAGER / "filesystem.py",
        )
        mod = importlib.util.module_from_spec(spec)
        sys.modules[spec.name] = mod
        spec.loader.exec_module(mod)
    return mod, utils


def _load_image_module():
    utils = _load_module("ofe_img_cred_utils", CLUSTER_MANAGER / "utils.py")
    image_startup = _load_module(
        "ofe_img_cred_startup", CLUSTER_MANAGER / "image_startup.py"
    )

    pkg = types.ModuleType("ofe_img_cred_stub")
    pkg.__path__ = []
    manager = types.ModuleType("ofe_img_cred_stub.cluster_manager")
    manager.__path__ = []
    manager.utils = utils
    manager.image_startup = image_startup

    django_mod = types.ModuleType("django")
    django_conf = types.ModuleType("django.conf")
    django_conf.settings = types.SimpleNamespace(MEDIA_ROOT="/var/ofe/media")

    google_mod = types.ModuleType("google")
    google_api_core = types.ModuleType("google.api_core")
    google_exceptions = types.ModuleType("google.api_core.exceptions")
    google_exceptions.NotFound = type("NotFound", (Exception,), {})
    google_cloud = types.ModuleType("google.cloud")
    google_cloud.compute_v1 = mock.MagicMock()
    google_oauth2 = types.ModuleType("google.oauth2")
    google_service_account = types.ModuleType("google.oauth2.service_account")
    google_service_account.Credentials = mock.MagicMock()
    google_oauth2.service_account = google_service_account

    stubs = {
        "ofe_img_cred_stub": pkg,
        "ofe_img_cred_stub.cluster_manager": manager,
        "ofe_img_cred_stub.cluster_manager.utils": utils,
        "ofe_img_cred_stub.cluster_manager.image_startup": image_startup,
        "django": django_mod,
        "django.conf": django_conf,
        "google": google_mod,
        "google.api_core": google_api_core,
        "google.api_core.exceptions": google_exceptions,
        "google.cloud": google_cloud,
        "google.oauth2": google_oauth2,
        "google.oauth2.service_account": google_service_account,
    }
    with mock.patch.dict(sys.modules, stubs):
        spec = importlib.util.spec_from_file_location(
            "ofe_img_cred_stub.cluster_manager.image",
            CLUSTER_MANAGER / "image.py",
        )
        mod = importlib.util.module_from_spec(spec)
        sys.modules[spec.name] = mod
        spec.loader.exec_module(mod)
    return mod, google_cloud.compute_v1, google_service_account.Credentials


def _extract_regex_from_form_field(class_name, field_name):
    tree = ast.parse(FORMS_PATH.read_text(encoding="utf-8"))
    for node in tree.body:
        if isinstance(node, ast.ClassDef) and node.name == class_name:
            for stmt in node.body:
                if isinstance(stmt, ast.Assign):
                    for target in stmt.targets:
                        if isinstance(target, ast.Name) and target.id == field_name:
                            for call in ast.walk(stmt.value):
                                if (
                                    isinstance(call, ast.Call)
                                    and getattr(call.func, "id", None) == "RegexValidator"
                                ):
                                    for kw in call.keywords:
                                        if kw.arg == "regex":
                                            return ast.literal_eval(kw.value)
    return None


class ValidatorPatternTests(unittest.TestCase):
    """Verify RFC1035Validator and filesystem form validators."""

    def test_rfc1035_validator_anchors_end_of_string_without_warnings(self):
        src = MODELS_PATH.read_text(encoding="utf-8")
        tree = ast.parse(src)
        fn_node = next(
            n
            for n in tree.body
            if isinstance(n, ast.FunctionDef) and n.name == "RFC1035Validator"
        )
        fn_src = ast.get_source_segment(src, fn_node)

        def _fake_regex_validator(regex, message=None):
            return re.compile(regex) if isinstance(regex, str) else regex

        ns = {"re": re, "RegexValidator": _fake_regex_validator}
        with warnings.catch_warnings(record=True) as caught:
            warnings.simplefilter("always")
            exec(compile(fn_src, str(MODELS_PATH), "exec"), ns)
            pat_unlimited = ns["RFC1035Validator"](0, "invalid")
            pat_40 = ns["RFC1035Validator"](40, "invalid")

        syntax_warnings = [w for w in caught if issubclass(w.category, SyntaxWarning)]
        self.assertEqual(syntax_warnings, [])

        for pat in (pat_unlimited, pat_40):
            self.assertIsNotNone(pat.search("my-fs-1"))
            self.assertIsNone(pat.search("my-fs-1\n"))
            self.assertIsNone(pat.search("../escape"))

    def test_filesystem_import_share_name_regex(self):
        regex = _extract_regex_from_form_field("FilesystemImportForm", "share_name")
        self.assertIsNotNone(regex)
        pat = re.compile(regex)
        for valid in (
            "/shared",
            "/shared/",
            "/exports/data",
            "/exports/v1.0",
            "/mnt/a_b/c-1",
        ):
            self.assertIsNotNone(pat.search(valid), f"Should accept {valid!r}")
        for invalid in (
            "/exports/../etc",
            "/exports/./etc",
            "/.",
            "/..",
            "/exports//data",
            "/a b",
            "/shared\n",
            "relative/path",
        ):
            self.assertIsNone(pat.search(invalid), f"Should reject {invalid!r}")

    def test_filestore_share_name_regex_and_name_validator(self):
        regex = _extract_regex_from_form_field("FilestoreForm", "share_name")
        self.assertIsNotNone(regex)
        pat = re.compile(regex)
        for valid in ("/a", "/share_1", "/" + "a" * 16):
            self.assertIsNotNone(pat.search(valid), f"Should accept {valid!r}")
        for invalid in (
            "/",
            "/share_1\n",
            "/share_1 extra",
            "/a/b",
            "share_1",
            "/share-1",
            "/share_",
            "/1share",
            "/_share",
            "/" + "a" * 17,
        ):
            self.assertIsNone(pat.search(invalid), f"Should reject {invalid!r}")

        forms_src = FORMS_PATH.read_text(encoding="utf-8")
        tree = ast.parse(forms_src)
        cls_node = next(
            n
            for n in tree.body
            if isinstance(n, ast.ClassDef) and n.name == "FilestoreForm"
        )
        cls_src = ast.get_source_segment(forms_src, cls_node)
        # RFC1035Validator is inherited from Filesystem.name; FilestoreForm must not duplicate it.
        self.assertNotIn("RFC1035Validator(", cls_src)
        self.assertIn("def clean_cloud_zone", cls_src)

    def test_filesystem_model_name_has_rfc1035_validator(self):
        src = MODELS_PATH.read_text(encoding="utf-8")
        tree = ast.parse(src)
        cls_node = next(
            n
            for n in tree.body
            if isinstance(n, ast.ClassDef) and n.name == "Filesystem"
        )
        name_assign = next(
            stmt
            for stmt in cls_node.body
            if isinstance(stmt, ast.Assign)
            and any(
                isinstance(t, ast.Name) and t.id == "name"
                for t in stmt.targets
            )
        )
        self.assertIsInstance(name_assign.value, ast.Call)
        validators_kw = next(
            (kw for kw in name_assign.value.keywords if kw.arg == "validators"),
            None,
        )
        self.assertIsNotNone(validators_kw, "Filesystem.name missing validators=")
        self.assertIsInstance(validators_kw.value, (ast.List, ast.Tuple))
        rfc_calls = [
            elt
            for elt in validators_kw.value.elts
            if isinstance(elt, ast.Call)
            and isinstance(elt.func, ast.Name)
            and elt.func.id == "RFC1035Validator"
        ]
        self.assertEqual(len(rfc_calls), 1)
        max_len = ast.literal_eval(rfc_calls[0].args[0])
        self.assertEqual(max_len, 40)

        # Execute the real RFC1035Validator with the extracted max_len on boundary cases.
        fn_node = next(
            n
            for n in tree.body
            if isinstance(n, ast.FunctionDef) and n.name == "RFC1035Validator"
        )
        ns = {
            "re": re,
            "RegexValidator": lambda regex, message=None: re.compile(regex),
        }
        exec(compile(ast.get_source_segment(src, fn_node), str(MODELS_PATH), "exec"), ns)
        pat = ns["RFC1035Validator"](max_len, "invalid")
        for valid in ("a", "a0", "my-fs-1", "a" * 40):
            self.assertIsNotNone(pat.search(valid), f"Should accept {valid!r}")
        for invalid in ("a" * 41, "1fs", "fs-", "My_FS", "my fs", "../escape", "my-fs\n"):
            self.assertIsNone(pat.search(invalid), f"Should reject {invalid!r}")


class FilestoreBlueprintAndPathTests(unittest.TestCase):
    """Verify safe YAML serialization and directory validation in filesystem.py."""

    def setUp(self):
        self.fs_mod, self.utils = _load_filesystem_module()

    def _make_fs(self, name="my-filestore", export_name="/vol1", capacity=1024):
        export = types.SimpleNamespace(export_name=export_name)
        return types.SimpleNamespace(
            id=12,
            name=name,
            cloud_region="us-central1",
            cloud_zone="us-central1-a",
            capacity=capacity,
            vpc=types.SimpleNamespace(cloud_id="vpc-main"),
            cloud_credential=types.SimpleNamespace(
                detail=json.dumps({"project_id": "proj-123"})
            ),
            exports=types.SimpleNamespace(first=lambda: export),
            get_performance_tier_display=lambda: "BASIC_HDD",
        )

    def test_write_filestore_yaml_serializes_valid_blueprint(self):
        fs = self._make_fs(name="fs-main", export_name="/data_share", capacity="2048")
        with tempfile.TemporaryDirectory() as tmpdir:
            target = Path(tmpdir)
            with mock.patch.object(
                self.utils, "get_terraform_state_bucket", return_value="state-bkt"
            ), mock.patch.object(
                self.utils,
                "terraform_state_prefix",
                return_value="ns/fs/fs_12",
            ):
                self.fs_mod.write_filestore_yaml(fs, target)

            data = yaml.safe_load((target / "filesystem.yaml").read_text(encoding="utf-8"))

        self.assertEqual(data["blueprint_name"], "fs-main")
        self.assertEqual(data["terraform_backend_defaults"]["type"], "gcs")
        self.assertEqual(
            data["terraform_backend_defaults"]["configuration"]["bucket"], "state-bkt"
        )
        self.assertEqual(
            data["terraform_backend_defaults"]["configuration"]["prefix"], "ns/fs/fs_12"
        )
        self.assertEqual(len(data["deployment_groups"]), 1)
        mod = data["deployment_groups"][0]["modules"][0]
        self.assertEqual(mod["id"], "fs-main")
        self.assertEqual(mod["settings"]["filestore_share_name"], "data_share")
        self.assertIsInstance(mod["settings"]["size_gb"], int)
        self.assertEqual(mod["settings"]["size_gb"], 2048)

    def test_write_filestore_yaml_rejects_invalid_name_and_escapes_scalars(self):
        bad_fs = self._make_fs(name="fs1\n- group: extra\n  modules: []")
        with tempfile.TemporaryDirectory() as tmpdir:
            with self.assertRaises(ValueError):
                self.fs_mod.write_filestore_yaml(bad_fs, Path(tmpdir))

        tricky_export = "/share\n      extra_key: value"
        fs = self._make_fs(name="fs-main", export_name=tricky_export, capacity=1024)
        fs.cloud_zone = "((vars.other))"
        fs.cloud_region = "$(vars.region)"
        with tempfile.TemporaryDirectory() as tmpdir:
            target = Path(tmpdir)
            with mock.patch.object(
                self.utils, "get_terraform_state_bucket", return_value="state-bkt"
            ), mock.patch.object(
                self.utils, "terraform_state_prefix", return_value="ns/fs/fs_12"
            ):
                self.fs_mod.write_filestore_yaml(fs, target)

            data = yaml.safe_load((target / "filesystem.yaml").read_text(encoding="utf-8"))

        self.assertEqual(len(data["deployment_groups"]), 1)
        self.assertEqual(len(data["deployment_groups"][0]["modules"]), 1)
        self.assertEqual(data["vars"]["zone"], r"\((vars.other))")
        self.assertEqual(data["vars"]["region"], r"\$(vars.region)")
        settings = data["deployment_groups"][0]["modules"][0]["settings"]
        self.assertNotIn("extra_key", settings)
        self.assertEqual(settings["zone"], r"\((vars.other))")

    def test_tf_dir_for_fs_rejects_invalid_names(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            base_root = Path(tmpdir)
            with mock.patch.object(
                self.utils, "load_config", return_value={"baseDir": base_root}
            ):
                valid_fs = self._make_fs(name="fs-valid-1")
                expected = (base_root / "fs" / "fs_12" / "fs-valid-1" / "primary").resolve()
                self.assertEqual(self.fs_mod._tf_dir_for_fs(valid_fs).resolve(), expected)

                for bad_name in ("", ".", "..", "a/b", "../escape", "/etc", "fs\n1"):
                    bad_fs = self._make_fs(name=bad_name)
                    with self.assertRaises(ValueError, msg=f"Should reject {bad_name!r}"):
                        self.fs_mod._tf_dir_for_fs(bad_fs)


class CredentialsFileAndClientTests(unittest.TestCase):
    """Verify owner-only credential file permissions and scoped ImagesClient creds."""

    def test_write_credentials_file_sets_0600_and_rejects_symlinks(self):
        utils = _load_module("ofe_cred_utils_test", CLUSTER_MANAGER / "utils.py")
        with tempfile.TemporaryDirectory() as tmpdir:
            root = Path(tmpdir)
            cred_path = root / "cloud_credentials"

            utils.write_credentials_file(cred_path, '{"project_id": "p"}\n')
            mode = stat.S_IMODE(cred_path.stat().st_mode)
            self.assertEqual(mode, 0o600)
            self.assertEqual(cred_path.read_text(encoding="utf-8"), '{"project_id": "p"}\n')

            # Tightens permissions when overwriting an existing looser file.
            os.chmod(cred_path, 0o644)
            utils.write_credentials_file(cred_path, '{"project_id": "p2"}\n')
            self.assertEqual(stat.S_IMODE(cred_path.stat().st_mode), 0o600)

            # Rejects pre-existing symlink targets.
            target = root / "target"
            target.write_text("orig", encoding="utf-8")
            link = root / "link_creds"
            link.symlink_to(target)
            with self.assertRaises(OSError):
                utils.write_credentials_file(link, "new")
            self.assertEqual(target.read_text(encoding="utf-8"), "orig")

    def test_all_cluster_manager_modules_use_write_credentials_file(self):
        for filename in (
            "clusterinfo.py",
            "filesystem.py",
            "image.py",
            "vpc.py",
            "workbenchinfo.py",
        ):
            src = (CLUSTER_MANAGER / filename).read_text(encoding="utf-8")
            self.assertIn(
                "write_credentials_file(",
                src,
                f"{filename} should use utils.write_credentials_file",
            )

    def test_delete_image_passes_credentials_without_mutating_environ(self):
        image_mod, compute_v1_mock, creds_cls_mock = _load_image_module()
        fake_creds = object()
        creds_cls_mock.from_service_account_info.return_value = fake_creds

        cred_dict = {"project_id": "my-proj", "client_email": "sa@my-proj.iam.gserviceaccount.com"}
        img = mock.MagicMock()
        img.id = 5
        img.name = "custom-img"
        img.cloud_zone = "us-central1-a"
        img.cloud_credential.detail = json.dumps(cred_dict)

        with tempfile.TemporaryDirectory() as tmpdir:
            with mock.patch.object(
                image_mod.utils, "load_config", return_value={"baseDir": Path(tmpdir)}
            ):
                backend = image_mod.ImageBackend(img)
            backend._destroy_builder_env = mock.MagicMock()

            sentinel = "/tmp/ambient-creds.json"
            with mock.patch.dict(
                os.environ, {"GOOGLE_APPLICATION_CREDENTIALS": sentinel}
            ):
                backend.delete_image()
                self.assertEqual(
                    os.environ.get("GOOGLE_APPLICATION_CREDENTIALS"), sentinel
                )

            self.assertTrue(backend.credentials_file.exists())
            self.assertEqual(
                stat.S_IMODE(backend.credentials_file.stat().st_mode), 0o600
            )
            self.assertEqual(
                json.loads(backend.credentials_file.read_text(encoding="utf-8")),
                cred_dict,
            )

        backend._destroy_builder_env.assert_called_once_with()
        creds_cls_mock.from_service_account_info.assert_called_once_with(cred_dict)
        compute_v1_mock.ImagesClient.assert_called_once_with(credentials=fake_creds)
        compute_v1_mock.ImagesClient.return_value.delete.assert_called_once_with(
            project="my-proj", image="image-custom-img"
        )
        compute_v1_mock.ImagesClient.return_value.delete.return_value.result.assert_called_once_with()


class _ClusterArgs(dict):
    """Dict/attribute namespace matching load_cluster_info's access pattern."""

    def __getattr__(self, name):
        try:
            return self[name]
        except KeyError as exc:
            raise AttributeError(name) from exc

    def __setattr__(self, name, value):
        self[name] = value


class LoadClusterInfoValidationTests(unittest.TestCase):
    """Verify cluster_id and cloud path validation in utils.load_cluster_info."""

    def setUp(self):
        self.utils = _load_module("ofe_cluster_info_utils", CLUSTER_MANAGER / "utils.py")

    def test_rejects_invalid_cluster_ids(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            base = Path(tmpdir)
            (base / "clusters").mkdir()
            with (
                mock.patch.object(self.utils, "g_baseDir", base),
                mock.patch.object(self.utils, "load_config"),
            ):
                for bad_id in (
                    "../escape",
                    "../../etc",
                    "1/../../other",
                    r"1\..\other",
                    "",
                    None,
                    True,
                    False,
                    -1,
                    1.5,
                    "-leading-dash",
                    "cluster id",
                    "42\n",
                    "1\x00",
                ):
                    args = _ClusterArgs(access_key=None, cluster_id=bad_id)
                    with self.assertRaises(ValueError, msg=f"Should reject {bad_id!r}"):
                        self.utils.load_cluster_info(args)

    def test_rejects_symlinks_in_cluster_or_terraform_paths(self):
        with tempfile.TemporaryDirectory() as tmpdir, tempfile.TemporaryDirectory() as outside:
            base = Path(tmpdir)
            outside_path = Path(outside)
            (outside_path / "google").mkdir()
            (outside_path / "google" / "terraform.tfvars").write_text('k = "v"\n', encoding="utf-8")
            (outside_path / "secret.tfvars").write_text('secret = "x"\n', encoding="utf-8")

            clusters = base / "clusters"
            clusters.mkdir()
            (clusters / "cluster_99" / "terraform" / "google").mkdir(parents=True)

            # 1. Sibling symlink cluster_42 -> cluster_99
            (clusters / "cluster_42").symlink_to(clusters / "cluster_99")
            # 2. Cluster with symlinked terraform dir -> outside
            (clusters / "cluster_43").mkdir()
            (clusters / "cluster_43" / "terraform").symlink_to(outside_path)
            # 3. Cluster with symlinked cloud dir -> outside/google
            (clusters / "cluster_44" / "terraform").mkdir(parents=True)
            (clusters / "cluster_44" / "terraform" / "google").symlink_to(outside_path / "google")
            # 4. Cluster with symlinked terraform.tfvars -> outside/secret.tfvars
            (clusters / "cluster_45" / "terraform" / "google").mkdir(parents=True)
            (clusters / "cluster_45" / "terraform" / "google" / "terraform.tfvars").symlink_to(
                outside_path / "secret.tfvars"
            )

            fake_state = {
                "outputs": {
                    "ManagementPublicIP": {"value": "10.0.0.5"},
                    "cluster_id": {"value": "my-cluster"},
                }
            }
            with (
                mock.patch.object(self.utils, "g_baseDir", base),
                mock.patch.object(self.utils, "load_config"),
                mock.patch.object(
                    self.utils, "get_terraform_state", return_value=fake_state
                ),
            ):
                for cid, expected_msg in (
                    (42, "Invalid cluster directory"),
                    (43, "Invalid terraform directory"),
                    (44, "Invalid terraform cloud directory for cloud"),
                    (45, "Invalid terraform.tfvars path"),
                ):
                    args = _ClusterArgs(access_key=None, cluster_id=cid)
                    with self.assertRaisesRegex(
                        ValueError,
                        expected_msg,
                        msg=f"Should reject symlink in cluster_{cid}",
                    ):
                        self.utils.load_cluster_info(args)

    def test_rejects_invalid_cloud_argument(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            base = Path(tmpdir)
            (base / "clusters" / "cluster_42" / "terraform" / "google").mkdir(parents=True)
            with (
                mock.patch.object(self.utils, "g_baseDir", base),
                mock.patch.object(self.utils, "load_config"),
            ):
                for bad_cloud in ("../escape", "google/../../etc", "google\\sub", "google\n", "", None, 42):
                    args = _ClusterArgs(access_key=None, cluster_id=42, cloud=bad_cloud)
                    with self.assertRaises(ValueError, msg=f"Should reject cloud {bad_cloud!r}"):
                        self.utils.load_cluster_info(args)

    def test_accepts_valid_cluster_id_and_confines_directory(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            base = Path(tmpdir)
            tf_dir = base / "clusters" / "cluster_42" / "terraform" / "google"
            tf_dir.mkdir(parents=True)
            (tf_dir / "terraform.tfvars").write_text('foo = "bar"\n', encoding="utf-8")
            fake_state = {
                "outputs": {
                    "ManagementPublicIP": {"value": "10.0.0.5"},
                    "cluster_id": {"value": "my-cluster"},
                }
            }
            with (
                mock.patch.object(self.utils, "g_baseDir", base),
                mock.patch.object(self.utils, "load_config"),
                mock.patch.object(
                    self.utils, "get_terraform_state", return_value=fake_state
                ),
            ):
                for valid_id in (42, "42"):
                    args = _ClusterArgs(access_key=None, cluster_id=valid_id)
                    self.utils.load_cluster_info(args)
                    self.assertEqual(
                        args.cluster_dir,
                        (base / "clusters" / "cluster_42").resolve(),
                    )
                    self.assertEqual(args.cloud, "google")
                    self.assertEqual(args.cluster_ip, "10.0.0.5")
                    self.assertEqual(args.cluster_vars, {"foo": "bar"})


if __name__ == "__main__":
    unittest.main()
