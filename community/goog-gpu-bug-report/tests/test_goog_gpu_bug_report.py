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

import hashlib
import importlib.util
import os
from pathlib import Path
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
  """Loads constants.py and goog-gpu-bug-report.py with minimal stubs if needed."""
  saved_modules = {}

  def _ensure_stub(name: str, builder) -> None:
    if name in sys.modules:
      return
    try:
      __import__(name)
    except ImportError:
      saved_modules[name] = None
      sys.modules[name] = builder()

  class _FakeFlag:

    def __init__(self, default):
      self.value = default

  def _build_absl():
    absl_mod = types.ModuleType("absl")
    app_mod = types.ModuleType("absl.app")
    app_mod.UsageError = type("UsageError", (Exception,), {})
    app_mod.run = lambda fn: fn([])
    flags_mod = types.ModuleType("absl.flags")
    flags_mod.DEFINE_string = lambda _n, default, _h: _FakeFlag(default)
    flags_mod.DEFINE_enum = lambda _n, default, _e, _h: _FakeFlag(default)
    logging_mod = types.ModuleType("absl.logging")
    for level in ("debug", "info", "warning", "error"):
      setattr(logging_mod, level, lambda *args, **kwargs: None)
    absl_mod.app = app_mod
    absl_mod.flags = flags_mod
    absl_mod.logging = logging_mod
    sys.modules["absl.app"] = app_mod
    sys.modules["absl.flags"] = flags_mod
    sys.modules["absl.logging"] = logging_mod
    saved_modules["absl.app"] = None
    saved_modules["absl.flags"] = None
    saved_modules["absl.logging"] = None
    return absl_mod

  def _build_immutabledict():
    mod = types.ModuleType("immutabledict")
    mod.immutabledict = dict
    return mod

  def _build_packaging():
    mod = types.ModuleType("packaging")
    ver_mod = types.ModuleType("packaging.version")
    ver_mod.parse = lambda s: tuple(int(p) for p in s.split("."))
    mod.version = ver_mod
    sys.modules["packaging.version"] = ver_mod
    saved_modules["packaging.version"] = None
    return mod

  def _build_retry():
    mod = types.ModuleType("retry")
    mod.retry = lambda *args, **kwargs: (lambda fn: fn)
    return mod

  def _build_google_cloud():
    google_mod = sys.modules.get("google") or types.ModuleType("google")
    api_core_mod = types.ModuleType("google.api_core")
    exceptions_mod = types.ModuleType("google.api_core.exceptions")
    exceptions_mod.GoogleAPIError = type("GoogleAPIError", (Exception,), {})
    api_core_mod.exceptions = exceptions_mod
    cloud_mod = types.ModuleType("google.cloud")
    storage_mod = types.ModuleType("google.cloud.storage")
    storage_mod.Blob = type("Blob", (), {})
    storage_mod.Bucket = type("Bucket", (), {})
    storage_mod.Client = type("Client", (), {})
    cloud_mod.storage = storage_mod
    google_mod.api_core = api_core_mod
    google_mod.cloud = cloud_mod
    for sub_name, sub_mod in (
        ("google", google_mod),
        ("google.api_core", api_core_mod),
        ("google.api_core.exceptions", exceptions_mod),
        ("google.cloud", cloud_mod),
        ("google.cloud.storage", storage_mod),
    ):
      if sub_name not in sys.modules:
        sys.modules[sub_name] = sub_mod
        saved_modules[sub_name] = None
    return storage_mod

  def _build_requests():
    mod = types.ModuleType("requests")
    exc_mod = types.ModuleType("requests.exceptions")
    exc_mod.RequestException = type("RequestException", (Exception,), {})
    mod.exceptions = exc_mod
    sys.modules["requests.exceptions"] = exc_mod
    saved_modules["requests.exceptions"] = None
    return mod

  _ensure_stub("absl", _build_absl)
  _ensure_stub("immutabledict", _build_immutabledict)
  _ensure_stub("packaging", _build_packaging)
  _ensure_stub("retry", _build_retry)
  _ensure_stub("google.cloud.storage", _build_google_cloud)
  _ensure_stub("requests", _build_requests)

  app_dir_str = str(_APP_DIR)
  added_sys_path = False
  if app_dir_str not in sys.path:
    sys.path.insert(0, app_dir_str)
    added_sys_path = True

  prev_constants = sys.modules.get("constants")
  try:
    const_spec = importlib.util.spec_from_file_location(
        "constants", _APP_DIR / "constants.py"
    )
    constants_mod = importlib.util.module_from_spec(const_spec)
    sys.modules["constants"] = constants_mod
    const_spec.loader.exec_module(constants_mod)

    app_spec = importlib.util.spec_from_file_location(
        "goog_gpu_bug_report", _APP_DIR / "goog-gpu-bug-report.py"
    )
    app_mod = importlib.util.module_from_spec(app_spec)
    app_spec.loader.exec_module(app_mod)
    return constants_mod, app_mod
  finally:
    if added_sys_path:
      sys.path.remove(app_dir_str)
    if prev_constants is None:
      sys.modules.pop("constants", None)
    else:
      sys.modules["constants"] = prev_constants
    for mod_name in saved_modules:
      sys.modules.pop(mod_name, None)


_CONSTANTS, _APP = _load_bug_report_modules()


def _create_mft_tarball(
    archive_path: Path, top_dir_name: str, include_installer: bool = True
) -> str:
  """Creates a minimal .tgz archive and returns its SHA-256 hex digest."""
  with tempfile.TemporaryDirectory() as build_dir:
    root = Path(build_dir) / top_dir_name
    root.mkdir()
    if include_installer:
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


class RunCommandTest(unittest.TestCase):
  """Tests for RunCommand argv-list and shell-string handling."""

  def test_run_command_list_uses_shell_false(self):
    fake_proc = mock.Mock()
    fake_proc.communicate.return_value = (b"ok\n", b"")
    fake_proc.returncode = 0
    with mock.patch.object(
        _APP.subprocess, "Popen", return_value=fake_proc
    ) as mock_popen:
      rc, stdout, stderr = _APP.RunCommand(["echo", "ok"])
    self.assertEqual((rc, stdout, stderr), (0, "ok\n", ""))
    mock_popen.assert_called_once_with(
        ["echo", "ok"],
        shell=False,
        stdout=_APP.subprocess.PIPE,
        stderr=_APP.subprocess.PIPE,
        start_new_session=True,
    )

  def test_run_command_str_preserves_shell_true(self):
    fake_proc = mock.Mock()
    fake_proc.communicate.return_value = (b"ok\n", b"")
    fake_proc.returncode = 0
    with mock.patch.object(
        _APP.subprocess, "Popen", return_value=fake_proc
    ) as mock_popen:
      rc, stdout, stderr = _APP.RunCommand("echo ok")
    self.assertEqual((rc, stdout, stderr), (0, "ok\n", ""))
    mock_popen.assert_called_once_with(
        "echo ok",
        shell=True,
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

  def test_download_and_unpack_mft_creates_tempdir_under_staging_parent(self):
    with tempfile.TemporaryDirectory() as staging_parent:
      filename = "mft-4.33.0-169-arm64-deb.tgz"
      source_tgz = Path(staging_parent) / "source.tgz"
      sha256 = _create_mft_tarball(source_tgz, "mft-4.33.0-169-arm64-deb")

      def fake_download(_url, dest_path):
        Path(dest_path).write_bytes(source_tgz.read_bytes())

      with (
          mock.patch.object(
              _CONSTANTS, "MFT_STAGING_PARENT_DIR", staging_parent
          ),
          mock.patch.object(
              _CONSTANTS, "MFT_ARCHIVE_SHA256", {filename: sha256}
          ),
          mock.patch.object(
              _APP, "DownloadFileFromUrl", side_effect=fake_download
          ),
          mock.patch.object(
              _APP, "RunCommand", side_effect=_extract_tar_command
          ),
      ):
        installer_path = _APP.DownloadAndUnpackMft(
            architecture=_APP.Architecture.ARM,
            mft_version="4.33.0",
            mft_build_version="169",
        )

      self.assertTrue(installer_path.startswith(staging_parent + os.sep))
      self.assertIn("mft-", Path(installer_path).parents[1].name)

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

  def test_download_and_unpack_mft_cleans_up_auto_tempdir_on_error(self):
    with tempfile.TemporaryDirectory() as staging_parent:
      filename = "mft-4.33.0-169-x86_64-deb.tgz"

      def fake_download(_url, dest_path):
        Path(dest_path).write_bytes(b"corrupted-archive-bytes")

      with (
          mock.patch.object(
              _CONSTANTS, "MFT_STAGING_PARENT_DIR", staging_parent
          ),
          mock.patch.object(
              _CONSTANTS, "MFT_ARCHIVE_SHA256", {filename: "0" * 64}
          ),
          mock.patch.object(
              _APP, "DownloadFileFromUrl", side_effect=fake_download
          ),
      ):
        with self.assertRaisesRegex(ValueError, "SHA-256 checksum mismatch"):
          _APP.DownloadAndUnpackMft(
              architecture=_APP.Architecture.X86,
              mft_version="4.33.0",
              mft_build_version="169",
          )
      self.assertEqual(os.listdir(staging_parent), [])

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
      self.assertTrue(installer_path.endswith("mft-4.99.0-1-x86_64-deb/install.sh"))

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
    with tempfile.TemporaryDirectory() as staging_parent:
      created_dirs = []
      real_mkdtemp = tempfile.mkdtemp

      def tracking_mkdtemp(*args, **kwargs):
        path = real_mkdtemp(*args, **kwargs)
        created_dirs.append(path)
        return path

      instance_info = _APP.GceInstanceInfo(
          project_id="test-proj",
          instance_id="12345",
          zone="us-central1-a",
          image="ubuntu-2204",
          machine_type="a4-highgpu-8g",
          architecture=_APP.Architecture.X86,
      )

      with (
          mock.patch.object(
              _CONSTANTS, "MFT_STAGING_PARENT_DIR", staging_parent
          ),
          mock.patch.object(
              _APP.tempfile, "mkdtemp", side_effect=tracking_mkdtemp
          ),
          mock.patch.object(
              _APP, "GetGceInstanceInformationOrDie", return_value=instance_info
          ),
          mock.patch.object(_APP, "RemoveMftKernelModulesBlock"),
          mock.patch.object(_APP, "IsCosHost", return_value=False),
          mock.patch.object(
              _APP,
              "DownloadAndUnpackMft",
              return_value="/var/tmp/mft-test/install.sh",
          ) as mock_download,
          mock.patch.object(
              _APP, "InstallMftKernelModulesViaDkms", return_value=False
          ),
          mock.patch.object(_APP, "IsMftInstalled", return_value=False),
          mock.patch.object(_APP, "InstallMftUserspaceSoftware") as mock_install,
          mock.patch.object(_APP, "AreMftKernelModulesLoaded", return_value=False),
          mock.patch.object(_APP, "LinkUnversionedLibraryAliases"),
          mock.patch.object(_APP, "IsNvidiaDriverInstalled", return_value=True),
          mock.patch.object(
              _APP,
              "_CreateRunOutputDirectory",
              return_value="/tmp/goog_gpu_bug_reports/utc_test_vm_id_12345_abc",
          ),
          mock.patch.object(_APP, "GenerateBugReport", return_value=[]),
          mock.patch.object(
              _APP,
              "CreateMasterBugReportArchive",
              return_value=_APP.Artifact(filepath="/tmp/fake.tar.gz"),
          ),
          mock.patch.object(
              _APP, "_MFT_KERNEL_MODULES", mock.Mock(value="auto")
          ),
          mock.patch.object(_APP, "_GCS_BUCKET", mock.Mock(value=None)),
      ):
        _APP.main(["goog-gpu-bug-report.py"])

      # Downloaded once and reused across DKMS fallback and userspace install.
      mock_download.assert_called_once()
      mock_install.assert_called_once_with(
          mft_installer_path="/var/tmp/mft-test/install.sh"
      )
      self.assertEqual(len(created_dirs), 1)
      self.assertFalse(os.path.exists(created_dirs[0]))

  def test_main_cleans_up_mft_staging_dir_on_required_failure(self):
    with tempfile.TemporaryDirectory() as staging_parent:
      created_dirs = []
      real_mkdtemp = tempfile.mkdtemp

      def tracking_mkdtemp(*args, **kwargs):
        path = real_mkdtemp(*args, **kwargs)
        created_dirs.append(path)
        return path

      instance_info = _APP.GceInstanceInfo(
          project_id="test-proj",
          instance_id="12345",
          zone="us-central1-a",
          image="ubuntu-2204",
          machine_type="a4-highgpu-8g",
          architecture=_APP.Architecture.X86,
      )

      with (
          mock.patch.object(
              _CONSTANTS, "MFT_STAGING_PARENT_DIR", staging_parent
          ),
          mock.patch.object(
              _APP.tempfile, "mkdtemp", side_effect=tracking_mkdtemp
          ),
          mock.patch.object(
              _APP, "GetGceInstanceInformationOrDie", return_value=instance_info
          ),
          mock.patch.object(_APP, "RemoveMftKernelModulesBlock"),
          mock.patch.object(_APP, "IsCosHost", return_value=False),
          mock.patch.object(
              _APP,
              "DownloadAndUnpackMft",
              return_value="/var/tmp/mft-test/install.sh",
          ),
          mock.patch.object(
              _APP, "InstallMftKernelModulesViaDkms", return_value=False
          ),
          mock.patch.object(
              _APP, "_MFT_KERNEL_MODULES", mock.Mock(value="required")
          ),
          mock.patch.object(_APP, "_GCS_BUCKET", mock.Mock(value=None)),
      ):
        with self.assertRaises(_APP.MftKernelModulesError):
          _APP.main(["goog-gpu-bug-report.py"])

      self.assertEqual(len(created_dirs), 1)
      self.assertFalse(os.path.exists(created_dirs[0]))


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

  def test_ensure_output_directory_rejects_link_ancestor(self):
    with tempfile.TemporaryDirectory() as tmpdir:
      real_dir = Path(tmpdir) / "real"
      real_dir.mkdir()
      link_dir = Path(tmpdir) / "link"
      os.symlink(real_dir, link_dir)
      with self.assertRaisesRegex(ValueError, "must be a regular directory"):
        _APP._EnsureOutputDirectory(str(link_dir / "nested" / "leaf"))

  def test_ensure_output_directory_rejects_regular_file(self):
    with tempfile.TemporaryDirectory() as tmpdir:
      file_path = Path(tmpdir) / "not_a_dir"
      file_path.write_text("data", encoding="utf-8")
      with self.assertRaisesRegex(ValueError, "must be a regular directory"):
        _APP._EnsureOutputDirectory(str(file_path))

  def test_create_run_output_directory_creates_unique_restricted_dir(self):
    with tempfile.TemporaryDirectory() as tmpdir:
      base = Path(tmpdir) / "goog_gpu_bug_reports"
      run_dir_1 = _APP._CreateRunOutputDirectory(
          str(base), "utc_2026_12_31_00_00_00", "12345"
      )
      run_dir_2 = _APP._CreateRunOutputDirectory(
          str(base), "utc_2026_12_31_00_00_00", "12345"
      )
      self.assertNotEqual(run_dir_1, run_dir_2)
      self.assertTrue(run_dir_1.startswith(str(base) + os.sep))
      self.assertIn("utc_2026_12_31_00_00_00_vm_id_12345_", Path(run_dir_1).name)
      self.assertEqual(stat.S_IMODE(os.stat(run_dir_1).st_mode), 0o700)


class LauncherAndPodConfigTest(unittest.TestCase):
  """Tests for launcher script and pod manifest mount paths."""

  def test_launcher_mounts_only_bug_reports_directory(self):
    script = (_COMPONENT_DIR / "run-goog-gpu-bug-report.sh").read_text(
        encoding="utf-8"
    )
    self.assertNotIn("-v /tmp:/tmp", script)
    self.assertIn('output_dir="/tmp/goog_gpu_bug_reports"', script)
    self.assertIn('[[ -L "${output_dir}" ]]', script)
    self.assertIn('mkdir -m 0700 "${output_dir}"', script)
    self.assertIn('-v "${output_dir}:${output_dir}"', script)

  def test_pod_manifest_mounts_only_bug_reports_directory(self):
    manifest = (_COMPONENT_DIR / "bug-report-pod.yaml").read_text(
        encoding="utf-8"
    )
    self.assertNotIn("mountPath: /tmp\n", manifest)
    self.assertIn("mountPath: /tmp/goog_gpu_bug_reports", manifest)
    self.assertIn("path: /tmp/goog_gpu_bug_reports", manifest)


if __name__ == "__main__":
  unittest.main()
