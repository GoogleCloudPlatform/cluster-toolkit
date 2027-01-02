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

"""Unit tests for OFE secret key, private config file, and startup permissions.

Importable without Django so root pytest/unittest runs these tests directly.
"""

import ast
import errno
import importlib.util
import os
import shutil
import stat
import sys
import tempfile
import types
import unittest
from pathlib import Path
from unittest import mock

OFE_DIR = Path(__file__).resolve().parents[3]
WEBSITE_DIR = OFE_DIR / "website"
GHPCFE_DIR = WEBSITE_DIR / "ghpcfe"
CLUSTER_MANAGER = GHPCFE_DIR / "cluster_manager"
STARTUP_SH = (
    OFE_DIR / "infrastructure_files" / "gcs_bucket" / "webserver" / "startup.sh"
)


def _module(name, **attrs):
    mod = types.ModuleType(name)
    for k, v in attrs.items():
        setattr(mod, k, v)
    return mod


def _package(name, **attrs):
    pkg = _module(name, **attrs)
    pkg.__path__ = []
    return pkg


def _load_utils(name="ofe_cfg_perms_utils"):
    spec = importlib.util.spec_from_file_location(
        name, CLUSTER_MANAGER / "utils.py"
    )
    mod = importlib.util.module_from_spec(spec)
    sys.modules[name] = mod
    spec.loader.exec_module(mod)
    return mod


def _load_settings_in_tempdir(
    tmpdir, generated_keys=("generated-secret-key", "generated-grafana-pw")
):
    """Load a copy of website/settings.py with BASE_DIR anchored inside tmpdir."""
    base_dir = Path(tmpdir) / "a" / "b" / "c" / "d"
    pkg_dir = base_dir / "website"
    pkg_dir.mkdir(parents=True, exist_ok=True)
    settings_copy = pkg_dir / "settings.py"
    shutil.copyfile(WEBSITE_DIR / "website" / "settings.py", settings_copy)

    fake_requests = _module(
        "requests",
        get=mock.MagicMock(side_effect=OSError("offline")),
    )
    if isinstance(generated_keys, str):
        get_random_secret_key = mock.MagicMock(return_value=generated_keys)
    else:
        get_random_secret_key = mock.MagicMock(side_effect=list(generated_keys))
    stubs = {
        "django": _package("django"),
        "django.core": _package("django.core"),
        "django.core.management": _package("django.core.management"),
        "django.core.management.utils": _module(
            "django.core.management.utils",
            get_random_secret_key=get_random_secret_key,
        ),
        "requests": fake_requests,
    }
    mod_name = f"ofe_settings_test_{id(tmpdir)}"
    with mock.patch.dict(sys.modules, stubs):
        spec = importlib.util.spec_from_file_location(mod_name, settings_copy)
        mod = importlib.util.module_from_spec(spec)
        sys.modules[mod_name] = mod
        spec.loader.exec_module(mod)
        return mod, base_dir / ".secret_key"


class SecretKeyFilePermissionsTests(unittest.TestCase):
    """Verify Django .secret_key anchoring, permissions, and symlink checks."""

    def test_creates_secret_key_under_base_dir_with_0600_regardless_of_cwd(self):
        with tempfile.TemporaryDirectory() as tmpdir, tempfile.TemporaryDirectory() as other_cwd:
            orig_cwd = os.getcwd()
            try:
                os.chdir(other_cwd)
                mod, key_path = _load_settings_in_tempdir(
                    tmpdir, ("fresh-key-123", "fresh-grafana-pw-456")
                )
            finally:
                os.chdir(orig_cwd)

            grafana_pw_path = key_path.parent / ".grafana_admin_password"
            self.assertEqual(mod.SECRET_KEY, "fresh-key-123")
            self.assertEqual(mod.GRAFANA_ADMIN_PASSWORD, "fresh-grafana-pw-456")
            self.assertNotEqual(mod.GRAFANA_ADMIN_PASSWORD, mod.SECRET_KEY)
            self.assertTrue(key_path.exists())
            self.assertFalse((Path(other_cwd) / ".secret_key").exists())
            self.assertEqual(stat.S_IMODE(key_path.stat().st_mode), 0o600)
            self.assertEqual(key_path.read_text(encoding="utf-8"), "fresh-key-123")
            self.assertTrue(grafana_pw_path.exists())
            self.assertFalse((Path(other_cwd) / ".grafana_admin_password").exists())
            self.assertEqual(stat.S_IMODE(grafana_pw_path.stat().st_mode), 0o600)
            self.assertEqual(
                grafana_pw_path.read_text(encoding="utf-8"), "fresh-grafana-pw-456"
            )

    def test_existing_secret_key_is_reused_and_tightened_to_0600(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            key_path = Path(tmpdir) / "a" / "b" / "c" / "d" / ".secret_key"
            key_path.parent.mkdir(parents=True, exist_ok=True)
            key_path.write_text("existing-key-456\n", encoding="utf-8")
            os.chmod(key_path, 0o644)

            mod, _ = _load_settings_in_tempdir(tmpdir, ("unused-generated-key",))
            grafana_pw_path = key_path.parent / ".grafana_admin_password"
            self.assertEqual(mod.SECRET_KEY, "existing-key-456")
            self.assertEqual(mod.GRAFANA_ADMIN_PASSWORD, "unused-generated-key")
            self.assertEqual(stat.S_IMODE(key_path.stat().st_mode), 0o600)
            self.assertTrue(grafana_pw_path.exists())
            self.assertEqual(stat.S_IMODE(grafana_pw_path.stat().st_mode), 0o600)
            self.assertEqual(
                grafana_pw_path.read_text(encoding="utf-8"),
                "unused-generated-key",
            )

            grafana_pw_path.write_text("existing-grafana-pw-789\n", encoding="utf-8")
            os.chmod(grafana_pw_path, 0o644)
            mod, _ = _load_settings_in_tempdir(tmpdir, ("should-not-be-used",))
            self.assertEqual(mod.SECRET_KEY, "existing-key-456")
            self.assertEqual(mod.GRAFANA_ADMIN_PASSWORD, "existing-grafana-pw-789")
            self.assertEqual(stat.S_IMODE(grafana_pw_path.stat().st_mode), 0o600)
            self.assertEqual(
                grafana_pw_path.read_text(encoding="utf-8"),
                "existing-grafana-pw-789\n",
            )

    def test_rejects_regular_and_dangling_symlinks(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            mod, _ = _load_settings_in_tempdir(tmpdir, "init-key")

            target = Path(tmpdir) / "outside_target"
            target.write_text("outside-secret", encoding="utf-8")
            live_link = Path(tmpdir) / "live_link"
            live_link.symlink_to(target)
            with self.assertRaises(OSError) as live_ctx:
                mod._load_or_create_secret_key(live_link)
            if hasattr(os, "O_NOFOLLOW"):
                self.assertEqual(live_ctx.exception.errno, errno.ELOOP)

            dangling_link = Path(tmpdir) / "dangling_link"
            dangling_link.symlink_to(Path(tmpdir) / "missing_target")
            with self.assertRaises(OSError) as dangling_ctx:
                mod._load_or_create_secret_key(dangling_link)
            if hasattr(os, "O_NOFOLLOW"):
                self.assertEqual(dangling_ctx.exception.errno, errno.ELOOP)
            self.assertFalse((Path(tmpdir) / "missing_target").exists())

            dir_path = Path(tmpdir) / "secret_dir"
            dir_path.mkdir()
            with self.assertRaises(ValueError):
                mod._load_or_create_secret_key(dir_path)

            empty_file = Path(tmpdir) / "empty_secret"
            empty_file.write_text("   \n", encoding="utf-8")
            with self.assertRaises(ValueError):
                mod._load_or_create_secret_key(empty_file)

    def test_concurrent_creation_race_retries_read(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            mod, _ = _load_settings_in_tempdir(tmpdir, "init-key")
            race_path = Path(tmpdir) / "race_secret"

            def _racy_link(src, dst):
                race_path.write_text("winner-key\n", encoding="utf-8")
                os.chmod(race_path, 0o644)
                raise FileExistsError(str(dst))

            with mock.patch("os.link", side_effect=_racy_link):
                result = mod._load_or_create_secret_key(race_path)

            self.assertEqual(result, "winner-key")
            self.assertEqual(stat.S_IMODE(race_path.stat().st_mode), 0o600)
            self.assertEqual(list(Path(tmpdir).glob("race_secret.*.tmp")), [])


class PrivateFilesAndStartupTighteningTests(unittest.TestCase):
    """Verify write_private_file, startup permission sweep, and supervisord umask."""

    def test_write_private_file_sets_0600_and_rejects_symlinks(self):
        utils = _load_utils("ofe_write_private_test")
        with tempfile.TemporaryDirectory() as tmpdir:
            root = Path(tmpdir)
            yaml_path = root / "cluster.yaml"
            utils.write_private_file(yaml_path, "blueprint_name: demo\n")
            self.assertEqual(stat.S_IMODE(yaml_path.stat().st_mode), 0o600)
            self.assertEqual(
                yaml_path.read_text(encoding="utf-8"), "blueprint_name: demo\n"
            )

            os.chmod(yaml_path, 0o644)
            utils.write_private_file(yaml_path, "blueprint_name: demo2\n")
            self.assertEqual(stat.S_IMODE(yaml_path.stat().st_mode), 0o600)

            target = root / "target"
            target.write_text("orig", encoding="utf-8")
            link = root / "link.yaml"
            link.symlink_to(target)
            with self.assertRaises(OSError):
                utils.write_private_file(link, "new")
            self.assertEqual(target.read_text(encoding="utf-8"), "orig")

    def test_tighten_existing_private_files_covers_all_dirs_and_skips_symlinks(self):
        utils = _load_utils("ofe_tighten_test")
        with tempfile.TemporaryDirectory() as tmpdir:
            base = Path(tmpdir)
            targets = [
                base / "clusters" / "cluster_1" / "cloud_credentials",
                base / "clusters" / "cluster_1" / "cluster.yaml",
                base / "clusters" / "cluster_1" / "terraform.tfstate.premigration",
                base / "fs" / "fs_2" / "cloud_credentials",
                base / "vpcs" / "vpc_3" / "cloud_credentials",
                base / "workbenches" / "workbench_4" / "cloud_credentials",
                base / "images" / "image_5" / "cloud_credentials",
                base / "website" / "db.sqlite3",
                base / "website" / "db.sqlite3-wal",
                base / "website" / "db.sqlite3-shm",
                base / "website" / "db.sqlite3-journal",
            ]
            resource_dirs = [
                base / "clusters",
                base / "clusters" / "cluster_1",
                base / "fs",
                base / "fs" / "fs_2",
                base / "vpcs",
                base / "vpcs" / "vpc_3",
                base / "workbenches",
                base / "workbenches" / "workbench_4",
                base / "images",
                base / "images" / "image_5",
            ]
            for path in targets:
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text("secret", encoding="utf-8")
                os.chmod(path, 0o644)
            for rdir in resource_dirs:
                os.chmod(rdir, 0o755)

            unrelated = base / "clusters" / "cluster_1" / "README.txt"
            unrelated.write_text("keep", encoding="utf-8")
            os.chmod(unrelated, 0o644)

            # Symlinked leaf file and symlinked resource directory must not affect targets.
            ext_file = base / "outside_file"
            ext_file.write_text("outside", encoding="utf-8")
            os.chmod(ext_file, 0o644)
            sym_leaf = base / "clusters" / "cluster_2" / "cloud_credentials"
            sym_leaf.parent.mkdir(parents=True, exist_ok=True)
            sym_leaf.symlink_to(ext_file)

            ext_dir = base / "outside_dir"
            ext_dir.mkdir()
            ext_dir_cred = ext_dir / "cloud_credentials"
            ext_dir_cred.write_text("outside-dir", encoding="utf-8")
            os.chmod(ext_dir_cred, 0o644)
            (base / "vpcs" / "vpc_99").symlink_to(ext_dir)

            # Only the symlinked leaf should log an ELOOP warning; missing files stay silent.
            with self.assertLogs(utils.logger, level="WARNING") as logs:
                utils.tighten_existing_private_files(base)

            for path in targets:
                self.assertEqual(
                    stat.S_IMODE(path.stat().st_mode),
                    0o600,
                    f"{path} should be tightened to 0600",
                )
            for rdir in resource_dirs:
                self.assertEqual(
                    stat.S_IMODE(rdir.stat().st_mode),
                    0o700,
                    f"{rdir} should be tightened to 0700",
                )
            self.assertEqual(stat.S_IMODE(unrelated.stat().st_mode), 0o644)
            self.assertEqual(stat.S_IMODE(ext_file.stat().st_mode), 0o644)
            self.assertEqual(stat.S_IMODE(ext_dir_cred.stat().st_mode), 0o644)
            self.assertEqual(len(logs.output), 1)
            self.assertIn(str(sym_leaf), logs.output[0])

    def test_tighten_existing_private_files_silent_when_dirs_absent(self):
        utils = _load_utils("ofe_tighten_empty_test")
        with tempfile.TemporaryDirectory() as tmpdir:
            with mock.patch.object(utils.logger, "warning") as warn_mock:
                utils.tighten_existing_private_files(Path(tmpdir))
            warn_mock.assert_not_called()

    def test_clusterinfo_uses_write_private_file_for_cluster_yaml(self):
        tree = ast.parse((CLUSTER_MANAGER / "clusterinfo.py").read_text(encoding="utf-8"))
        prep_fn = next(
            node
            for node in ast.walk(tree)
            if isinstance(node, ast.FunctionDef) and node.name == "_prepare_ghpc_yaml"
        )
        calls = [
            (node.func.value.id, node.func.attr)
            for node in ast.walk(prep_fn)
            if isinstance(node, ast.Call)
            and isinstance(node.func, ast.Attribute)
            and isinstance(node.func.value, ast.Name)
        ]
        self.assertIn(("utils", "write_private_file"), calls)
        self.assertNotIn(("yaml_file", "open"), calls)

    def test_apps_ready_tightens_files_before_c2_startup_and_handles_missing_config(self):
        events = []
        pkg = "ofe_apps_ready_test"

        class _FakeAppConfig:
            pass

        fake_c2 = _module(
            f"{pkg}.cluster_manager.c2",
            startup=lambda: events.append("c2.startup"),
            start_cloud_build_log_subscriber=lambda: events.append("c2.logs"),
        )
        fake_utils = _module(
            f"{pkg}.cluster_manager.utils",
            load_config=lambda: {"baseDir": Path("/tmp/fake-ofe-base")},
            tighten_existing_private_files=lambda base: events.append(
                ("tighten", base)
            ),
        )
        stubs = {
            "django": _package("django"),
            "django.apps": _module("django.apps", AppConfig=_FakeAppConfig),
            "ghpcfe": _package("ghpcfe"),
            "ghpcfe.signals": _module("ghpcfe.signals"),
            pkg: _package(pkg),
            f"{pkg}.cluster_manager": _package(
                f"{pkg}.cluster_manager", c2=fake_c2, utils=fake_utils
            ),
        }
        with mock.patch.dict(sys.modules, stubs):
            spec = importlib.util.spec_from_file_location(
                f"{pkg}.apps", GHPCFE_DIR / "apps.py"
            )
            mod = importlib.util.module_from_spec(spec)
            sys.modules[f"{pkg}.apps"] = mod
            spec.loader.exec_module(mod)

            cfg = mod.GHPCFEConfig()
            cfg.ready()
            self.assertEqual(
                events,
                [
                    ("tighten", Path("/tmp/fake-ofe-base")),
                    "c2.startup",
                    "c2.logs",
                ],
            )

            # Logs and continues past the sweep if loading configuration.yaml raises OSError
            events.clear()
            fake_utils.load_config = mock.MagicMock(
                side_effect=FileNotFoundError("configuration.yaml")
            )
            with self.assertLogs(mod.logger, level="WARNING") as warn_logs:
                cfg.ready()
            self.assertEqual(events, ["c2.startup", "c2.logs"])
            self.assertIn("configuration.yaml", warn_logs.output[0])

    def test_startup_sh_and_asgi_set_umask_077(self):
        src = STARTUP_SH.read_text(encoding="utf-8")
        self.assertIn("mkdir -m 700 /opt/gcluster/run", src)
        self.assertIn(
            "(umask 077 && python manage.py makemigrations ghpcfe && python manage.py migrate)",
            src,
        )
        self.assertIn("chmod 600 db.sqlite3", src)
        start = src.index("[program:gcluster-uvicorn-background]")
        end = src.index("/etc/supervisord.d/gcluster.ini", start)
        block = src[start:end]
        self.assertIn("umask=077", block)

        asgi_src = (WEBSITE_DIR / "website" / "asgi.py").read_text(encoding="utf-8")
        self.assertLess(
            asgi_src.index("os.umask(0o077)"),
            asgi_src.index("get_asgi_application()"),
        )

        vpc_src = (CLUSTER_MANAGER / "vpc.py").read_text(encoding="utf-8")
        self.assertLess(
            vpc_src.index('shutil.copytree(_tf_source_dir_for_vpc("GCP"), target_dir)'),
            vpc_src.index("target_dir.chmod(0o700)"),
        )


if __name__ == "__main__":
    unittest.main()
