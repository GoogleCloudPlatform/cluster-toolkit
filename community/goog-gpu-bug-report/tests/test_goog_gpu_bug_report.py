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

"""Unit tests for goog-gpu-bug-report MFT staging and launcher configuration."""

import contextlib
import hashlib
import importlib.util
import os
from pathlib import Path
import re
import stat
import sys
import tarfile
import tempfile
import types
import unittest
from unittest import mock

_COMPONENT_DIR = Path(__file__).resolve().parents[1]
_APP_DIR = _COMPONENT_DIR / "app"


def _load_bug_report_modules():
  """Loads constants.py and goog-gpu-bug-report.py with isolated stubs."""
  app_mod = types.SimpleNamespace(
      UsageError=type("UsageError", (Exception,), {}),
      run=lambda fn: fn([]),
  )
  flags_mod = types.SimpleNamespace(
      DEFINE_string=lambda _n, default, _h: types.SimpleNamespace(
          value=default
      ),
      DEFINE_enum=lambda _n, default, _e, _h: types.SimpleNamespace(
          value=default
      ),
  )
  logging_mod = types.SimpleNamespace(
      **{
          level: (lambda *args, **kwargs: None)
          for level in ("debug", "info", "warning", "error")
      }
  )
  ver_mod = types.SimpleNamespace(
      parse=lambda s: tuple(int(p) for p in s.split("."))
  )
  exceptions_mod = types.SimpleNamespace(
      GoogleAPIError=type("GoogleAPIError", (Exception,), {})
  )
  api_core_mod = types.SimpleNamespace(exceptions=exceptions_mod)
  storage_mod = types.SimpleNamespace(
      **{attr: type(attr, (), {}) for attr in ("Blob", "Bucket", "Client")}
  )
  cloud_mod = types.SimpleNamespace(storage=storage_mod)
  requests_exc_mod = types.SimpleNamespace(
      RequestException=type("RequestException", (Exception,), {})
  )
  const_spec = importlib.util.spec_from_file_location(
      "constants", _APP_DIR / "constants.py"
  )
  constants_mod = importlib.util.module_from_spec(const_spec)
  stubs = {
      "absl": types.SimpleNamespace(
          app=app_mod, flags=flags_mod, logging=logging_mod
      ),
      "absl.app": app_mod,
      "absl.flags": flags_mod,
      "absl.logging": logging_mod,
      "constants": constants_mod,
      "immutabledict": types.SimpleNamespace(immutabledict=dict),
      "packaging": types.SimpleNamespace(version=ver_mod),
      "packaging.version": ver_mod,
      "retry": types.SimpleNamespace(retry=lambda *a, **kw: (lambda fn: fn)),
      "google": types.SimpleNamespace(api_core=api_core_mod, cloud=cloud_mod),
      "google.api_core": api_core_mod,
      "google.api_core.exceptions": exceptions_mod,
      "google.cloud": cloud_mod,
      "google.cloud.storage": storage_mod,
      "requests": types.SimpleNamespace(exceptions=requests_exc_mod),
      "requests.exceptions": requests_exc_mod,
  }
  with mock.patch.dict(sys.modules, stubs):
    const_spec.loader.exec_module(constants_mod)
    app_spec = importlib.util.spec_from_file_location(
        "goog_gpu_bug_report", _APP_DIR / "goog-gpu-bug-report.py"
    )
    app_mod_loaded = importlib.util.module_from_spec(app_spec)
    app_spec.loader.exec_module(app_mod_loaded)
  return constants_mod, app_mod_loaded


_CONSTANTS, _APP = _load_bug_report_modules()

_TEST_INSTANCE_INFO = _APP.GceInstanceInfo(
    project_id="test-proj",
    instance_id="12345",
    zone="us-central1-a",
    image="ubuntu-2204",
    machine_type="a4-highgpu-8g",
    architecture=_APP.Architecture.X86,
)


def _create_mft_tarball(archive_path: Path, top_dir_name: str) -> str:
  """Creates a minimal .tgz archive and returns its SHA-256 hex digest."""
  with tempfile.TemporaryDirectory() as build_dir:
    root = Path(build_dir) / top_dir_name
    root.mkdir()
    installer = root / "install.sh"
    installer.write_text("#!/bin/bash\nexit 0\n", encoding="utf-8")
    installer.chmod(0o755)
    with tarfile.open(archive_path, "w:gz") as tar:
      tar.add(root, arcname=top_dir_name)
  return hashlib.sha256(archive_path.read_bytes()).hexdigest()


def _extract_tar_command(command, **_kwargs):
  """Extracts a tar -xzf <archive> -C <dest> command for unit tests."""
  with tarfile.open(command[2], "r:gz") as tar:
    if hasattr(tarfile, "data_filter"):
      tar.extractall(path=command[4], filter="data")
    else:
      tar.extractall(path=command[4])
  return 0, "", ""


@contextlib.contextmanager
def _patch_main_mft_env(staging_parent: str, output_base: str, mft_mode: str):
  """Patches common host dependencies for main() MFT staging tests."""
  with contextlib.ExitStack() as stack:
    stack.enter_context(
        mock.patch.object(_CONSTANTS, "MFT_STAGING_PARENT_DIR", staging_parent)
    )
    stack.enter_context(
        mock.patch.object(_CONSTANTS, "BUG_REPORT_OUTPUT_DIR", output_base)
    )
    stack.enter_context(
        mock.patch.object(
            _APP,
            "GetGceInstanceInformationOrDie",
            return_value=_TEST_INSTANCE_INFO,
        )
    )
    stack.enter_context(mock.patch.object(_APP, "RemoveMftKernelModulesBlock"))
    stack.enter_context(mock.patch.object(_APP, "IsCosHost", return_value=False))
    def _stage_fake_installer(*, staging_dir: str, **_kwargs) -> str:
      unpacked_dir = Path(staging_dir) / "mft-test"
      unpacked_dir.mkdir()
      installer = unpacked_dir / "install.sh"
      installer.write_text("#!/bin/bash\nexit 0\n", encoding="utf-8")
      return str(installer)

    mock_download = stack.enter_context(
        mock.patch.object(
            _APP,
            "DownloadAndUnpackMft",
            side_effect=_stage_fake_installer,
        )
    )
    stack.enter_context(
        mock.patch.object(
            _APP, "InstallMftKernelModulesViaDkms", return_value=False
        )
    )
    stack.enter_context(
        mock.patch.object(
            _APP, "_MFT_KERNEL_MODULES", types.SimpleNamespace(value=mft_mode)
        )
    )
    stack.enter_context(
        mock.patch.object(_APP, "_GCS_BUCKET", types.SimpleNamespace(value=None))
    )
    yield mock_download


class RunCommandTest(unittest.TestCase):
  """Tests for RunCommand argv-list and shell-string handling."""

  def test_run_command_shell_mode_matches_input_type(self):
    for command, expected_shell in (
        (["echo", "ok"], False),
        ("echo ok", True),
    ):
      with self.subTest(command=command):
        fake_proc = mock.Mock(returncode=0)
        fake_proc.communicate.return_value = (b"ok\n", b"")
        with mock.patch.object(
            _APP.subprocess, "Popen", return_value=fake_proc
        ) as mock_popen:
          result = _APP.RunCommand(command)
        self.assertEqual(result, (0, "ok\n", ""))
        mock_popen.assert_called_once_with(
            command,
            shell=expected_shell,
            stdout=_APP.subprocess.PIPE,
            stderr=_APP.subprocess.PIPE,
            start_new_session=True,
        )


class MftStagingAndInstallerTest(unittest.TestCase):
  """Tests for MFT download, checksum verification, unpacking, and execution."""

  def test_download_and_unpack_mft_uses_staging_dir_and_verifies_checksum(self):
    with tempfile.TemporaryDirectory() as tmpdir:
      staging_dir = Path(tmpdir) / "staging"
      staging_dir.mkdir()
      filename = "mft-4.33.0-169-x86_64-deb.tgz"
      source_tgz = Path(tmpdir) / filename
      sha256 = _create_mft_tarball(source_tgz, "mft-4.33.0-169-x86_64-deb")

      def fake_download(_url, dest_path):
        Path(dest_path).write_bytes(source_tgz.read_bytes())

      run_calls = []

      def fake_run(command, **kwargs):
        run_calls.append(command)
        return _extract_tar_command(command, **kwargs)

      with (
          mock.patch.object(
              _CONSTANTS, "MFT_ARCHIVE_SHA256", {filename: sha256}
          ),
          mock.patch.object(
              _APP, "DownloadFileFromUrl", side_effect=fake_download
          ),
          mock.patch.object(_APP, "RunCommand", side_effect=fake_run),
      ):
        installer_path = _APP.DownloadAndUnpackMft(
            architecture=_APP.Architecture.X86,
            mft_version="4.33.0",
            mft_build_version="169",
            staging_dir=str(staging_dir),
        )

      expected_installer = str(
          staging_dir / "mft-4.33.0-169-x86_64-deb" / "install.sh"
      )
      self.assertEqual(installer_path, expected_installer)
      self.assertEqual(
          run_calls,
          [["tar", "-xzf", str(staging_dir / filename), "-C", str(staging_dir)]],
      )

  def test_download_and_unpack_mft_checksum_mismatch_raises(self):
    with tempfile.TemporaryDirectory() as tmpdir:
      staging_dir = Path(tmpdir) / "staging"
      staging_dir.mkdir()
      filename = "mft-4.33.0-169-x86_64-deb.tgz"

      def fake_download(_url, dest_path):
        Path(dest_path).write_bytes(b"corrupted-archive-bytes")

      with (
          mock.patch.object(
              _CONSTANTS, "MFT_ARCHIVE_SHA256", {filename: "0" * 64}
          ),
          mock.patch.object(
              _APP, "DownloadFileFromUrl", side_effect=fake_download
          ),
          mock.patch.object(_APP, "RunCommand") as mock_run,
      ):
        with self.assertRaisesRegex(ValueError, "SHA-256 checksum mismatch"):
          _APP.DownloadAndUnpackMft(
              architecture=_APP.Architecture.X86,
              mft_version="4.33.0",
              mft_build_version="169",
              staging_dir=str(staging_dir),
          )
      mock_run.assert_not_called()

  def test_default_mft_version_has_pinned_sha256_for_all_architectures(self):
    for arch in _APP.Architecture:
      with self.subTest(architecture=arch):
        filename = "-".join([
            _CONSTANTS.MFT_FILENAME_PREFIX,
            _CONSTANTS.MFT_DEFAULT_VERSION,
            _CONSTANTS.MFT_DEFAULT_BUILD_VERSION,
            arch.value,
            _CONSTANTS.MFT_FILENAME_SUFFIX,
        ])
        self.assertIn(filename, _CONSTANTS.MFT_ARCHIVE_SHA256)
        self.assertRegex(
            _CONSTANTS.MFT_ARCHIVE_SHA256[filename], r"^[0-9a-fA-F]{64}$"
        )
        with tempfile.TemporaryDirectory() as tmpdir:
          with (
              mock.patch.object(
                  _APP,
                  "DownloadFileFromUrl",
                  side_effect=lambda _u, dst: Path(dst).write_bytes(b"bad"),
              ),
              mock.patch.object(_APP, "RunCommand") as mock_run,
          ):
            with self.assertRaisesRegex(ValueError, "SHA-256 checksum mismatch"):
              _APP.DownloadAndUnpackMft(
                  architecture=arch,
                  mft_version=_CONSTANTS.MFT_DEFAULT_VERSION,
                  mft_build_version=_CONSTANTS.MFT_DEFAULT_BUILD_VERSION,
                  staging_dir=tmpdir,
              )
          mock_run.assert_not_called()

  def test_download_and_unpack_mft_unpinned_version_unpacks(self):
    with tempfile.TemporaryDirectory() as tmpdir:
      staging_dir = Path(tmpdir) / "staging"
      staging_dir.mkdir()
      source_tgz = Path(tmpdir) / "mft-4.99.0-1-x86_64-deb.tgz"
      _create_mft_tarball(source_tgz, "mft-4.99.0-1-x86_64-deb")

      def fake_download(_url, dest_path):
        Path(dest_path).write_bytes(source_tgz.read_bytes())

      with (
          mock.patch.object(
              _APP, "DownloadFileFromUrl", side_effect=fake_download
          ),
          mock.patch.object(
              _APP, "RunCommand", side_effect=_extract_tar_command
          ),
      ):
        installer_path = _APP.DownloadAndUnpackMft(
            architecture=_APP.Architecture.X86,
            mft_version="4.99.0",
            mft_build_version="1",
            staging_dir=str(staging_dir),
        )
      self.assertTrue(
          installer_path.endswith("mft-4.99.0-1-x86_64-deb/install.sh")
      )

  def test_install_mft_userspace_uses_argv_list(self):
    with mock.patch.object(_APP, "RunCommand") as mock_run:
      _APP.InstallMftUserspaceSoftware("/var/tmp/mft-abc/install.sh")
    mock_run.assert_called_once_with(
        command=["bash", "/var/tmp/mft-abc/install.sh", "--without-kernel"],
        timeout_sec=600,
    )

  def test_install_mft_dkms_uses_argv_lists(self):
    with (
        mock.patch.object(_APP, "IsKernelModuleLoaded", return_value=False),
        mock.patch.object(_APP.os.path, "exists", return_value=True),
        mock.patch.object(_APP.os.path, "isdir", return_value=True),
        mock.patch.object(_APP, "RunCommand") as mock_run,
    ):
      result = _APP.InstallMftKernelModulesViaDkms("/var/tmp/mft-abc/install.sh")
    self.assertTrue(result)
    self.assertEqual(
        mock_run.call_args_list,
        [
            mock.call(
                command=["bash", "/var/tmp/mft-abc/install.sh"],
                timeout_sec=900,
            ),
            mock.call(command=["modprobe", "mst_pci"], timeout_sec=60),
            mock.call(command=["modprobe", "mst_pciconf"], timeout_sec=60),
        ],
    )

  def test_main_reuses_and_cleans_up_mft_staging_dir(self):
    with (
        tempfile.TemporaryDirectory() as staging_parent,
        tempfile.TemporaryDirectory() as output_parent,
    ):
      output_base = os.path.join(output_parent, "goog_gpu_bug_reports")
      installer_present = []
      with (
          _patch_main_mft_env(staging_parent, output_base, "auto")
          as mock_download,
          mock.patch.object(_APP, "IsMftInstalled", return_value=False),
          mock.patch.object(
              _APP,
              "InstallMftUserspaceSoftware",
              side_effect=lambda *, mft_installer_path: installer_present.append(
                  os.path.isfile(mft_installer_path)
              ),
          ) as mock_install,
          mock.patch.object(_APP, "AreMftKernelModulesLoaded", return_value=False),
          mock.patch.object(_APP, "LinkUnversionedLibraryAliases"),
          mock.patch.object(_APP, "IsNvidiaDriverInstalled", return_value=True),
          mock.patch.object(_APP, "GenerateBugReport", return_value=[]) as mock_gen,
          mock.patch.object(
              _APP,
              "CreateMasterBugReportArchive",
              return_value=_APP.Artifact(filepath="/tmp/fake.tar.gz"),
          ),
      ):
        _APP.main(["goog-gpu-bug-report.py"])

      mock_download.assert_called_once()
      staging_dir = mock_download.call_args.kwargs["staging_dir"]
      self.assertTrue(staging_dir.startswith(staging_parent + os.sep))
      self.assertFalse(os.path.exists(staging_dir))
      self.assertEqual(os.listdir(staging_parent), [])
      mock_install.assert_called_once_with(
          mft_installer_path=os.path.join(staging_dir, "mft-test", "install.sh")
      )
      self.assertEqual(installer_present, [True])
      run_dir = mock_gen.call_args.kwargs["output_directory"]
      self.assertTrue(run_dir.startswith(output_base + os.sep))
      self.assertEqual(stat.S_IMODE(os.stat(run_dir).st_mode), 0o700)

  def test_main_downloads_userspace_mft_when_installer_not_yet_staged(self):
    with (
        tempfile.TemporaryDirectory() as staging_parent,
        tempfile.TemporaryDirectory() as output_parent,
    ):
      output_base = os.path.join(output_parent, "goog_gpu_bug_reports")
      installer_present = []
      with (
          _patch_main_mft_env(staging_parent, output_base, "never")
          as mock_download,
          mock.patch.object(_APP, "DisableMftKernelModules"),
          mock.patch.object(_APP, "IsMftInstalled", return_value=False),
          mock.patch.object(
              _APP,
              "InstallMftUserspaceSoftware",
              side_effect=lambda *, mft_installer_path: installer_present.append(
                  os.path.isfile(mft_installer_path)
              ),
          ) as mock_install,
          mock.patch.object(_APP, "AreMftKernelModulesLoaded", return_value=False),
          mock.patch.object(_APP, "LinkUnversionedLibraryAliases"),
          mock.patch.object(_APP, "IsNvidiaDriverInstalled", return_value=True),
          mock.patch.object(_APP, "GenerateBugReport", return_value=[]),
          mock.patch.object(
              _APP,
              "CreateMasterBugReportArchive",
              return_value=_APP.Artifact(filepath="/tmp/fake.tar.gz"),
          ),
      ):
        _APP.main(["goog-gpu-bug-report.py"])

      mock_download.assert_called_once()
      staging_dir = mock_download.call_args.kwargs["staging_dir"]
      self.assertTrue(staging_dir.startswith(staging_parent + os.sep))
      self.assertFalse(os.path.exists(staging_dir))
      mock_install.assert_called_once_with(
          mft_installer_path=os.path.join(staging_dir, "mft-test", "install.sh")
      )
      self.assertEqual(installer_present, [True])

  def test_main_skips_userspace_mft_download_after_dkms_download_failure(self):
    with (
        tempfile.TemporaryDirectory() as staging_parent,
        tempfile.TemporaryDirectory() as output_parent,
    ):
      output_base = os.path.join(output_parent, "goog_gpu_bug_reports")
      with (
          _patch_main_mft_env(staging_parent, output_base, "auto")
          as mock_download,
          mock.patch.object(_APP, "IsMftInstalled", return_value=False),
          mock.patch.object(_APP, "InstallMftUserspaceSoftware") as mock_install,
          mock.patch.object(_APP, "AreMftKernelModulesLoaded", return_value=False),
          mock.patch.object(_APP, "LinkUnversionedLibraryAliases"),
          mock.patch.object(_APP, "IsNvidiaDriverInstalled", return_value=True),
          mock.patch.object(_APP, "GenerateBugReport", return_value=[]),
          mock.patch.object(
              _APP,
              "CreateMasterBugReportArchive",
              return_value=_APP.Artifact(filepath="/tmp/fake.tar.gz"),
          ),
      ):
        mock_download.side_effect = RuntimeError("download failed")
        _APP.main(["goog-gpu-bug-report.py"])

      mock_download.assert_called_once()
      mock_install.assert_not_called()
      self.assertEqual(os.listdir(staging_parent), [])

  def test_main_cleans_up_mft_staging_dir_on_required_failure(self):
    with (
        tempfile.TemporaryDirectory() as staging_parent,
        tempfile.TemporaryDirectory() as output_parent,
    ):
      output_base = os.path.join(output_parent, "goog_gpu_bug_reports")
      with _patch_main_mft_env(
          staging_parent, output_base, "required"
      ) as mock_download:
        with self.assertRaises(_APP.MftKernelModulesError):
          _APP.main(["goog-gpu-bug-report.py"])

      staging_dir = mock_download.call_args.kwargs["staging_dir"]
      self.assertTrue(staging_dir.startswith(staging_parent + os.sep))
      self.assertFalse(os.path.exists(staging_dir))
      self.assertEqual(os.listdir(staging_parent), [])

  def test_main_validates_output_directory_before_mft_setup(self):
    with tempfile.TemporaryDirectory() as tmpdir:
      not_a_dir = Path(tmpdir) / "not_a_dir"
      not_a_dir.write_text("data", encoding="utf-8")
      with (
          mock.patch.object(
              _CONSTANTS, "BUG_REPORT_OUTPUT_DIR", str(not_a_dir)
          ),
          mock.patch.object(_APP, "GetGceInstanceInformationOrDie") as mock_gce,
          mock.patch.object(_APP, "DownloadAndUnpackMft") as mock_download,
      ):
        with self.assertRaisesRegex(ValueError, "must be a regular directory"):
          _APP.main(["goog-gpu-bug-report.py"])
      mock_gce.assert_not_called()
      mock_download.assert_not_called()


class OutputDirectoryTest(unittest.TestCase):
  """Tests for per-run output directory creation and path validation."""

  def test_ensure_output_directory_creates_restricted_dir(self):
    with tempfile.TemporaryDirectory() as tmpdir:
      target = Path(tmpdir) / "reports" / "nested"
      _APP._EnsureOutputDirectory(str(target))
      self.assertTrue(target.is_dir())
      self.assertEqual(stat.S_IMODE(target.stat().st_mode), 0o700)

  def test_ensure_output_directory_rejects_link_target(self):
    with tempfile.TemporaryDirectory() as tmpdir:
      real_dir = Path(tmpdir) / "real"
      real_dir.mkdir()
      link_path = Path(tmpdir) / "link"
      os.symlink(real_dir, link_path)
      with self.assertRaisesRegex(ValueError, "must be a regular directory"):
        _APP._EnsureOutputDirectory(str(link_path))

  def test_ensure_output_directory_allows_link_parent(self):
    with tempfile.TemporaryDirectory() as tmpdir:
      real_dir = Path(tmpdir) / "real"
      real_dir.mkdir()
      link_dir = Path(tmpdir) / "link"
      os.symlink(real_dir, link_dir)
      target = link_dir / "nested" / "leaf"
      _APP._EnsureOutputDirectory(str(target))
      self.assertTrue(target.is_dir())
      self.assertEqual(stat.S_IMODE(target.stat().st_mode), 0o700)

  def test_ensure_output_directory_enforces_mode_on_existing_dir(self):
    with tempfile.TemporaryDirectory() as tmpdir:
      existing = Path(tmpdir) / "existing"
      existing.mkdir(mode=0o755)
      existing.chmod(0o755)
      _APP._EnsureOutputDirectory(str(existing))
      self.assertEqual(stat.S_IMODE(existing.stat().st_mode), 0o700)

  def test_ensure_output_directory_rejects_regular_file(self):
    with tempfile.TemporaryDirectory() as tmpdir:
      file_path = Path(tmpdir) / "not_a_dir"
      file_path.write_text("data", encoding="utf-8")
      with self.assertRaisesRegex(ValueError, "must be a regular directory"):
        _APP._EnsureOutputDirectory(str(file_path))

  def test_ensure_output_directory_rejects_different_owner(self):
    with tempfile.TemporaryDirectory() as tmpdir:
      existing = Path(tmpdir) / "existing"
      existing.mkdir(mode=0o755)
      existing.chmod(0o755)
      different_uid = os.geteuid() + 1
      with mock.patch.object(_APP.os, "geteuid", return_value=different_uid):
        with self.assertRaisesRegex(ValueError, "unexpected owner"):
          _APP._EnsureOutputDirectory(str(existing))
      self.assertEqual(stat.S_IMODE(existing.stat().st_mode), 0o755)

  def test_ensure_output_directory_chowns_when_running_as_root(self):
    with tempfile.TemporaryDirectory() as tmpdir:
      existing = Path(tmpdir) / "existing"
      existing.mkdir(mode=0o755)
      existing.chmod(0o755)
      with (
          mock.patch.object(_APP.os, "geteuid", return_value=0),
          mock.patch.object(
              _APP.os, "fstat", return_value=types.SimpleNamespace(st_uid=1000)
          ),
          mock.patch.object(_APP.os, "fchown") as mock_fchown,
      ):
        _APP._EnsureOutputDirectory(str(existing))
      mock_fchown.assert_called_once_with(mock.ANY, 0, 0)
      self.assertEqual(stat.S_IMODE(existing.stat().st_mode), 0o700)


class LauncherAndPodConfigTest(unittest.TestCase):
  """Tests for launcher script and pod manifest mount paths."""

  def test_launcher_mounts_only_bug_reports_directory(self):
    script = (_COMPONENT_DIR / "run-goog-gpu-bug-report.sh").read_text(
        encoding="utf-8"
    )
    self.assertNotIn("-v /tmp:/tmp", script)
    self.assertIn(
        f'readonly BUG_REPORT_OUTPUT_DIR="{_CONSTANTS.BUG_REPORT_OUTPUT_DIR}"',
        script,
    )
    self.assertIn('[[ -L "${BUG_REPORT_OUTPUT_DIR}" ]]', script)
    self.assertIn('mkdir -m 0700 "${BUG_REPORT_OUTPUT_DIR}"', script)
    self.assertIn(
        '-v "${BUG_REPORT_OUTPUT_DIR}:${BUG_REPORT_OUTPUT_DIR}"', script
    )

  def test_pod_manifest_mounts_only_bug_reports_directory(self):
    manifest = (_COMPONENT_DIR / "bug-report-pod.yaml").read_text(
        encoding="utf-8"
    )
    self.assertNotRegex(
        manifest, r"(?m)^\s*(?:mountPath|path):\s*/tmp(?:\s+#.*)?$"
    )
    mount_match = re.search(
        r"(?m)^\s*-\s*name:\s*(\S+)\s*\n\s*mountPath:\s*"
        + re.escape(_CONSTANTS.BUG_REPORT_OUTPUT_DIR)
        + r"(?:\s+#.*)?$",
        manifest,
    )
    self.assertIsNotNone(mount_match)
    self.assertRegex(
        manifest,
        r"(?m)^\s*-\s*name:\s*"
        + re.escape(mount_match.group(1))
        + r"\s*\n\s*hostPath:\s*\n\s*path:\s*"
        + re.escape(_CONSTANTS.BUG_REPORT_OUTPUT_DIR)
        + r"\s*\n\s*type:\s*DirectoryOrCreate(?:\s+#.*)?$",
    )


if __name__ == "__main__":
  unittest.main()
