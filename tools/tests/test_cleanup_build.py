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

"""Unit tests for tools/cleanup-build.py."""

import importlib.util
import io
import os
import stat
import sys
import tarfile
import tempfile
import types
import unittest
from unittest import mock

REPO_ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), "../.."))
CLEANUP_BUILD_PATH = os.path.join(REPO_ROOT, "tools/cleanup-build.py")


def _load_cleanup_build():
    fake_google = types.ModuleType("google")
    fake_cloud = types.ModuleType("google.cloud")
    fake_storage = types.ModuleType("google.cloud.storage")
    fake_cloud.storage = fake_storage
    fake_google.cloud = fake_cloud

    stubs = {}
    if "google.cloud.storage" not in sys.modules:
        stubs["google"] = fake_google
        stubs["google.cloud"] = fake_cloud
        stubs["google.cloud.storage"] = fake_storage

    with mock.patch.dict(sys.modules, stubs):
        spec = importlib.util.spec_from_file_location("cleanup_build", CLEANUP_BUILD_PATH)
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
    return module


def _create_tar_gz(tar_path: str, entries: list) -> None:
    with tarfile.open(tar_path, "w:gz") as tar:
        for entry in entries:
            kind = entry[0]
            name = entry[1]
            info = tarfile.TarInfo(name=name)
            if kind == "file":
                data = entry[2]
                info.size = len(data)
                if len(entry) > 3:
                    info.mode = entry[3]
                tar.addfile(info, io.BytesIO(data))
            elif kind == "dir":
                info.type = tarfile.DIRTYPE
                info.mode = 0o755
                tar.addfile(info)
            elif kind == "symlink":
                info.type = tarfile.SYMTYPE
                info.linkname = entry[2]
                tar.addfile(info)
            elif kind == "hardlink":
                info.type = tarfile.LNKTYPE
                info.linkname = entry[2]
                tar.addfile(info)
            elif kind == "fifo":
                info.type = tarfile.FIFOTYPE
                tar.addfile(info)


class CleanupBuildTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        cls.mod = _load_cleanup_build()

    def test_gcluster_path_ignores_cwd_and_uses_path(self) -> None:
        with tempfile.TemporaryDirectory(prefix="cleanup-build-cwd-") as tmpdir:
            cwd_dir = os.path.join(tmpdir, "cwd")
            bin_dir = os.path.join(tmpdir, "bin")
            empty_dir = os.path.join(tmpdir, "empty")
            os.makedirs(cwd_dir)
            os.makedirs(bin_dir)
            os.makedirs(empty_dir)

            path_bin = os.path.join(bin_dir, "gcluster")
            for path in (os.path.join(cwd_dir, "gcluster"), path_bin):
                with open(path, "w", encoding="utf-8") as f:
                    f.write("#!/bin/sh\n")
                os.chmod(path, 0o755)

            old_cwd = os.getcwd()
            os.chdir(cwd_dir)
            try:
                with mock.patch.dict(os.environ, {"PATH": bin_dir}):
                    self.assertEqual(self.mod.gcluster_path(), path_bin)

                with mock.patch.dict(os.environ, {"PATH": empty_dir}):
                    with self.assertRaisesRegex(RuntimeError, "Could not find gcluster in PATH"):
                        self.mod.gcluster_path()
            finally:
                os.chdir(old_cwd)

    def test_destroy_passes_list_arguments_to_popen(self) -> None:
        fake_proc = mock.MagicMock()
        fake_proc.__enter__.return_value = fake_proc
        fake_proc.stdout = io.BytesIO(b"")
        fake_proc.returncode = 0

        with (
            mock.patch.object(self.mod, "gcluster_path", return_value="/opt/bin/gcluster"),
            mock.patch.object(self.mod.subprocess, "Popen", return_value=fake_proc) as popen_mock,
        ):
            self.assertTrue(self.mod.destroy("my deployment/dir"))

        popen_mock.assert_called_once_with(
            ["/opt/bin/gcluster", "destroy", "my deployment/dir", "--auto-approve"],
            stdout=self.mod.subprocess.PIPE,
            stderr=self.mod.subprocess.STDOUT,
        )

    def test_destroy_failure_returns_false_and_prints_quoted_command(self) -> None:
        fake_proc = mock.MagicMock()
        fake_proc.__enter__.return_value = fake_proc
        fake_proc.stdout = io.BytesIO(b"error output\n")
        fake_proc.returncode = 1

        stdout_buf = io.StringIO()
        stdout_buf.buffer = io.BytesIO()
        with (
            mock.patch.object(self.mod, "gcluster_path", return_value="/opt/bin/gcluster"),
            mock.patch.object(self.mod.subprocess, "Popen", return_value=fake_proc),
            mock.patch.object(self.mod.sys, "stdout", stdout_buf),
        ):
            self.assertFalse(self.mod.destroy("my deployment/dir"))

        self.assertEqual(stdout_buf.buffer.getvalue(), b"error output\n")
        self.assertIn(
            "/opt/bin/gcluster destroy 'my deployment/dir' --auto-approve",
            stdout_buf.getvalue(),
        )

    def test_unpack_tgz_extracts_valid_archive(self) -> None:
        with tempfile.TemporaryDirectory(prefix="cleanup-build-safe-") as tmpdir:
            tar_path = os.path.join(tmpdir, "build.tgz")
            dest_dir = os.path.join(tmpdir, "out")
            os.makedirs(dest_dir)
            _create_tar_gz(
                tar_path,
                [
                    ("dir", "."),
                    ("dir", "deploy"),
                    ("file", "deploy/main.tf", b"terraform {}\n", 0o644),
                    ("file", "deploy/run.sh", b"#!/bin/sh\n", 0o755),
                    ("symlink", "deploy/link.tf", "main.tf"),
                    ("hardlink", "deploy/hard.tf", "deploy/main.tf"),
                ],
            )
            self.mod.unpack_tgz(tar_path, dest_dir)

            with open(os.path.join(dest_dir, "deploy/main.tf"), "rb") as f:
                self.assertEqual(f.read(), b"terraform {}\n")
            run_mode = os.stat(os.path.join(dest_dir, "deploy/run.sh")).st_mode
            self.assertTrue(bool(run_mode & stat.S_IXUSR))
            self.assertTrue(os.path.islink(os.path.join(dest_dir, "deploy/link.tf")))
            self.assertTrue(os.path.exists(os.path.join(dest_dir, "deploy/hard.tf")))

    def test_unpack_tgz_rejects_unsafe_archives_with_data_filter(self) -> None:
        if not hasattr(tarfile, "data_filter"):
            self.skipTest("tarfile.data_filter not available on this Python version")

        cases = [
            ("parent_traversal", [("file", "../outside.txt", b"x")]),
            ("escaping_symlink", [("symlink", "escape", "../../etc/passwd")]),
            ("escaping_hardlink", [("hardlink", "escape", "../../etc/passwd")]),
            ("fifo_entry", [("fifo", "named_pipe")]),
        ]
        for label, entries in cases:
            with self.subTest(case=label):
                with tempfile.TemporaryDirectory(prefix="cleanup-build-bad-") as tmpdir:
                    tar_path = os.path.join(tmpdir, "bad.tgz")
                    dest_dir = os.path.join(tmpdir, "out")
                    os.makedirs(dest_dir)
                    _create_tar_gz(tar_path, entries)
                    with self.assertRaises(tarfile.FilterError):
                        self.mod.unpack_tgz(tar_path, dest_dir)

        # data_filter strips leading '/' so absolute paths never write outside dest_dir.
        with tempfile.TemporaryDirectory(prefix="cleanup-build-abs-") as tmpdir:
            outside_path = os.path.join(tmpdir, "outside.txt")
            tar_path = os.path.join(tmpdir, "abs.tgz")
            dest_dir = os.path.join(tmpdir, "out")
            os.makedirs(dest_dir)
            _create_tar_gz(tar_path, [("file", outside_path, b"x")])
            self.mod.unpack_tgz(tar_path, dest_dir)
            self.assertFalse(os.path.exists(outside_path))

    def test_unpack_tgz_fails_fast_without_data_filter(self) -> None:
        orig_hasattr = hasattr
        with tempfile.TemporaryDirectory(prefix="cleanup-build-nofilter-") as tmpdir:
            tar_path = os.path.join(tmpdir, "build.tgz")
            dest_dir = os.path.join(tmpdir, "out")
            os.makedirs(dest_dir)
            _create_tar_gz(tar_path, [("file", "deploy/main.tf", b"x")])
            with mock.patch(
                "builtins.hasattr",
                side_effect=lambda obj, name: (
                    False if name == "data_filter" else orig_hasattr(obj, name)
                ),
            ):
                with self.assertRaisesRegex(RuntimeError, "tarfile.data_filter"):
                    self.mod.unpack_tgz(tar_path, dest_dir)

    def test_main_uses_isolated_temp_dir_and_cleans_up_on_success(self) -> None:
        with tempfile.TemporaryDirectory(prefix="cleanup-build-main-") as parent_dir:
            work_dir = os.path.join(parent_dir, "cleanup-build-work")
            os.makedirs(work_dir)
            tar_path = os.path.join(work_dir, "build.tgz")

            def fake_cp(_uri: str, dest: str, _project: str) -> str:
                self.assertEqual(dest, work_dir)
                _create_tar_gz(tar_path, [("file", "build/main.tf", b"terraform {}\n")])
                return tar_path

            args = types.SimpleNamespace(
                gcs_tar_path="gs://bucket/test/build.tgz",
                project_id="hpc-toolkit-dev",
            )
            with (
                mock.patch.object(self.mod.tempfile, "mkdtemp", return_value=work_dir),
                mock.patch.object(self.mod, "cp_from_gcs", side_effect=fake_cp),
                mock.patch.object(self.mod, "destroy", return_value=True) as destroy_mock,
            ):
                self.mod.main(args)

            destroy_mock.assert_called_once_with(os.path.join(work_dir, "build"))
            self.assertFalse(os.path.exists(work_dir))

    def test_main_preserves_temp_dir_on_destroy_failure(self) -> None:
        with tempfile.TemporaryDirectory(prefix="cleanup-build-main-fail-") as parent_dir:
            work_dir = os.path.join(parent_dir, "cleanup-build-work")
            os.makedirs(work_dir)
            tar_path = os.path.join(work_dir, "build.tgz")

            def fake_cp(_uri: str, dest: str, _project: str) -> str:
                _create_tar_gz(tar_path, [("file", "build/main.tf", b"terraform {}\n")])
                return tar_path

            args = types.SimpleNamespace(
                gcs_tar_path="gs://bucket/test/build.tgz",
                project_id="hpc-toolkit-dev",
            )
            with (
                mock.patch.object(self.mod.tempfile, "mkdtemp", return_value=work_dir),
                mock.patch.object(self.mod, "cp_from_gcs", side_effect=fake_cp),
                mock.patch.object(self.mod, "destroy", return_value=False),
            ):
                self.mod.main(args)

            self.assertTrue(os.path.exists(os.path.join(work_dir, "build/main.tf")))


if __name__ == "__main__":
    unittest.main()
