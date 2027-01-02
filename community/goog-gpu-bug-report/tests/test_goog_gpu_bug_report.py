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

"""Tests for goog-gpu-bug-report.py."""

import hashlib
import importlib.util
import io
import os
from pathlib import Path
import stat
import sys
import tarfile
import tempfile
import types
import unittest
from unittest import mock

_APP_DIR = Path(__file__).resolve().parents[1] / "app"


def _load(name, filename):
  spec = importlib.util.spec_from_file_location(name, _APP_DIR / filename)
  module = importlib.util.module_from_spec(spec)
  sys.modules[name] = module
  spec.loader.exec_module(module)
  return module


# Stub the third-party packages, which are only installed in the container.
_STUBS = {
    name: mock.MagicMock()
    for name in (
        "absl",
        "google",
        "google.api_core",
        "google.cloud",
        "immutabledict",
        "packaging",
        "requests",
        "retry",
    )
}
_STUBS["absl"].flags.DEFINE_string = (
    lambda _name, default, _help: types.SimpleNamespace(value=default)
)
_STUBS["absl"].flags.DEFINE_enum = (
    lambda _name, default, _enum_values, _help: types.SimpleNamespace(
        value=default
    )
)
_STUBS["immutabledict"].immutabledict = dict
_STUBS["packaging"].version.parse = lambda s: tuple(
    int(part) for part in s.split(".")
)
_STUBS["retry"].retry = lambda *args, **kwargs: lambda func: func
with mock.patch.dict(sys.modules, _STUBS):
  constants = _load("constants", "constants.py")
  bug_report = _load("goog_gpu_bug_report", "goog-gpu-bug-report.py")


def _make_mft_archive(archive_stem):
  buffer = io.BytesIO()
  with tarfile.open(fileobj=buffer, mode="w:gz") as tar:
    tar.addfile(tarfile.TarInfo(f"{archive_stem}/install.sh"))
  return buffer.getvalue()


class VerifyOutputBaseDirTest(unittest.TestCase):

  def setUp(self):
    super().setUp()
    tmpdir = tempfile.TemporaryDirectory()
    self.addCleanup(tmpdir.cleanup)
    self.root = Path(tmpdir.name)

  def test_creates_missing_directory_with_0755_mode(self):
    target = self.root / "goog_gpu_bug_reports"
    old_umask = os.umask(0o077)
    self.addCleanup(os.umask, old_umask)

    bug_report._VerifyOutputBaseDir(str(target))

    self.assertTrue(target.is_dir())
    self.assertEqual(stat.S_IMODE(target.stat().st_mode), 0o755)

  def test_accepts_existing_owned_directory(self):
    for mode in (0o755, 0o700):
      with self.subTest(mode=oct(mode)):
        target = self.root / f"dir_{oct(mode)}"
        target.mkdir(mode=mode)
        target.chmod(mode)
        bug_report._VerifyOutputBaseDir(str(target))

  def test_rejects_symlink(self):
    real_dir = self.root / "real"
    real_dir.mkdir(mode=0o755)
    link = self.root / "link"
    link.symlink_to(real_dir)

    with self.assertRaises(OSError):
      bug_report._VerifyOutputBaseDir(str(link))

  def test_rejects_regular_file(self):
    regular_file = self.root / "not_a_dir"
    regular_file.write_text("data", encoding="utf-8")

    with self.assertRaises(NotADirectoryError):
      bug_report._VerifyOutputBaseDir(str(regular_file))

  def test_rejects_group_or_world_writable_directory(self):
    for mode in (0o775, 0o777):
      with self.subTest(mode=oct(mode)):
        target = self.root / f"writable_{oct(mode)}"
        target.mkdir()
        target.chmod(mode)
        with self.assertRaisesRegex(
            ValueError, "must be owned by uid .* not group/world-writable"
        ):
          bug_report._VerifyOutputBaseDir(str(target))

  def test_rejects_directory_owned_by_other_uid(self):
    target = self.root / "owned"
    target.mkdir()
    target.chmod(0o755)

    with mock.patch.object(
        bug_report.os, "geteuid", return_value=os.geteuid() + 1
    ):
      with self.assertRaisesRegex(
          ValueError, "must be owned by uid .* not group/world-writable"
      ):
        bug_report._VerifyOutputBaseDir(str(target))

  def test_generate_bug_report_verifies_output_base_dir(self):
    base_dir = self.root / "goog_gpu_bug_reports"
    base_dir.mkdir()
    base_dir.chmod(0o775)
    output_dir = base_dir / "utc_2026_01_01_00_00_00" / "vm_id_123"

    with mock.patch.object(bug_report, "_OUTPUT_BASE_DIR", str(base_dir)):
      with self.assertRaisesRegex(ValueError, "not group/world-writable"):
        bug_report.GenerateBugReport(
            gce_instance_info=bug_report.GceInstanceInfo(
                machine_type="a4-highgpu-8g"
            ),
            output_directory=str(output_dir),
        )
    self.assertFalse(output_dir.exists())


class IdentifyMftKernelModulesTest(unittest.TestCase):

  def setUp(self):
    super().setUp()
    self.instance_info = bug_report.GceInstanceInfo(
        machine_type="a4-highgpu-8g",
        architecture=bug_report.Architecture.X86,
        zone="us-central1-a",
    )
    patcher = mock.patch.object(
        bug_report,
        "ExtractCosToolsBucketInfo",
        return_value=("cos-tools", "12345.0.0"),
    )
    self.addCleanup(patcher.stop)
    patcher.start()

  def test_prefers_listed_version_over_newer_unlisted_version(self):
    listed_blob = mock.Mock()
    listed_blob.name = "12345.0.0/mft-kernel-modules-4.33.0-169-cos.tgz"
    unlisted_blob = mock.Mock()
    unlisted_blob.name = "12345.0.0/mft-kernel-modules-99.0.0-1-cos.tgz"

    with (
        mock.patch.object(
            bug_report,
            "ListObjectsInGcs",
            return_value=[listed_blob, unlisted_blob],
        ),
        mock.patch.object(bug_report.logging, "warning") as warning,
    ):
      blob, mft_version, build_version = bug_report.IdentifyMftKernelModules(
          self.instance_info
      )

    self.assertIs(blob, listed_blob)
    self.assertEqual((mft_version, build_version), ("4.33.0", "169"))
    messages = [call.args[0] % call.args[1:] for call in warning.call_args_list]
    self.assertTrue(
        any(
            "99.0.0-1" in msg and "mft-99.0.0-1-x86_64-deb.tgz" in msg
            for msg in messages
        ),
        messages,
    )

  def test_raises_when_only_unlisted_versions_exist(self):
    unlisted_blob = mock.Mock()
    unlisted_blob.name = "12345.0.0/mft-kernel-modules-99.0.0-1-cos.tgz"

    with mock.patch.object(
        bug_report, "ListObjectsInGcs", return_value=[unlisted_blob]
    ):
      with self.assertRaisesRegex(
          ValueError, r"99\.0\.0-1.*--mft_kernel_modules=never"
      ):
        bug_report.IdentifyMftKernelModules(self.instance_info)


class DownloadAndUnpackMftTest(unittest.TestCase):

  def setUp(self):
    super().setUp()
    clean_env = bug_report.os.environ.copy()
    clean_env.pop(constants.DRIVER_USERSPACE_ENV, None)
    env_patcher = mock.patch.dict(bug_report.os.environ, clean_env, clear=True)
    self.addCleanup(env_patcher.stop)
    env_patcher.start()

    tmpdir = tempfile.TemporaryDirectory()
    self.addCleanup(tmpdir.cleanup)
    self.staging_root = Path(tmpdir.name)
    self.created_staging_dirs = []

    def _make_staging_dir(**_kwargs):
      # The space makes the tar command fail if it goes through a shell.
      staging_dir = (
          self.staging_root / f"staging dir {len(self.created_staging_dirs)}"
      )
      staging_dir.mkdir()
      self.created_staging_dirs.append(staging_dir)
      return str(staging_dir)

    self.mkdtemp = self._patch(
        bug_report.tempfile, "mkdtemp", side_effect=_make_staging_dir
    )
    self.download = self._patch(bug_report, "DownloadFileFromUrl")
    self.atexit_register = self._patch(bug_report.atexit, "register")

  def _patch(self, target, name, **kwargs):
    patcher = mock.patch.object(target, name, **kwargs)
    self.addCleanup(patcher.stop)
    return patcher.start()

  def _serve(self, content):
    self.download.side_effect = lambda _, path: Path(path).write_bytes(content)

  def _patch_main_common(self):
    self._patch(
        bug_report,
        "GetGceInstanceInformationOrDie",
        return_value=bug_report.GceInstanceInfo(
            machine_type="a4-highgpu-8g",
            architecture=bug_report.Architecture.X86,
        ),
    )
    for name in (
        "CreateMasterBugReportArchive",
        "LinkUnversionedLibraryAliases",
        "RemoveMftKernelModulesBlock",
    ):
      self._patch(bug_report, name)
    self._patch(bug_report, "IsMftInstalled", return_value=False)
    self._patch(bug_report, "AreMftKernelModulesLoaded", return_value=False)
    self._patch(bug_report, "IsNvidiaDriverInstalled", return_value=True)
    generate = self._patch(bug_report, "GenerateBugReport")
    upload = self._patch(bug_report, "UploadArtifactsToGcs")
    return generate, upload

  def test_listed_checksums_are_valid_sha256_hex(self):
    self.assertTrue(constants.MFT_ARCHIVE_SHA256)
    for filename, digest in constants.MFT_ARCHIVE_SHA256.items():
      with self.subTest(filename=filename):
        self.assertRegex(digest, r"\A[0-9a-f]{64}\Z")

  def test_unpacks_into_private_dir(self):
    archive = _make_mft_archive("mft-1.2.3-4-x86_64-deb")
    self._serve(archive)
    digest = hashlib.sha256(archive).hexdigest()

    with mock.patch.object(
        constants, "MFT_ARCHIVE_SHA256", {"mft-1.2.3-4-x86_64-deb.tgz": digest}
    ):
      installer_path = bug_report.DownloadAndUnpackMft(
          bug_report.Architecture.X86, "1.2.3", "4"
      )

    staging_dir = self.created_staging_dirs[0]
    installer = staging_dir / "mft-1.2.3-4-x86_64-deb/install.sh"
    self.assertEqual(installer_path, str(installer))
    self.assertTrue(installer.is_file())
    self.mkdtemp.assert_called_once_with(dir="/var/tmp")
    self.atexit_register.assert_called_once_with(
        bug_report.shutil.rmtree, str(staging_dir), ignore_errors=True
    )

  def test_default_version_rejects_checksum_mismatch(self):
    self._serve(b"unexpected content")
    run_command = self._patch(bug_report, "RunCommand")
    for architecture in bug_report.Architecture:
      with self.subTest(architecture=architecture):
        with self.assertRaisesRegex(ValueError, "SHA-256 mismatch"):
          bug_report.DownloadAndUnpackMft(
              architecture,
              constants.MFT_DEFAULT_VERSION,
              constants.MFT_DEFAULT_BUILD_VERSION,
          )
    run_command.assert_not_called()
    self.atexit_register.assert_not_called()
    self.assertEqual(
        len(self.created_staging_dirs), len(bug_report.Architecture)
    )
    for staging_dir in self.created_staging_dirs:
      self.assertFalse(staging_dir.exists())

  def test_main_reports_without_mft_when_checksum_is_not_listed(self):
    generate, upload = self._patch_main_common()
    self._patch(bug_report, "IsCosHost", return_value=True)
    self._patch(
        bug_report,
        "IdentifyMftKernelModules",
        return_value=(mock.Mock(), "99.0.0", "1"),
    )
    self._patch(bug_report, "DownloadMftKernelModulesFromCosTools")
    self._patch(bug_report, "InsertMftKernelModulesIfNotLoaded")
    warning = self._patch(bug_report.logging, "warning")

    bug_report.main(["goog-gpu-bug-report.py"])

    self.download.assert_not_called()
    generate.assert_called_once()
    upload.assert_not_called()
    messages = [call.args[0] % call.args[1:] for call in warning.call_args_list]
    self.assertTrue(
        any(
            "Failed to install MFT userspace software: No SHA-256 listed in"
            " MFT_ARCHIVE_SHA256 (app/constants.py) for"
            " mft-99.0.0-1-x86_64-deb.tgz"
            in msg
            and "--mft_kernel_modules=never" in msg
            for msg in messages
        ),
        messages,
    )

  def test_main_non_cos_does_not_retry_failed_mft_download(self):
    generate, upload = self._patch_main_common()
    self._patch(bug_report, "IsCosHost", return_value=False)
    self.download.side_effect = OSError("network unreachable")
    dkms = self._patch(bug_report, "InstallMftKernelModulesViaDkms")
    install_userspace = self._patch(bug_report, "InstallMftUserspaceSoftware")

    bug_report.main(["goog-gpu-bug-report.py"])

    self.download.assert_called_once()
    self.mkdtemp.assert_called_once_with(dir="/var/tmp")
    self.assertFalse(self.created_staging_dirs[0].exists())
    self.atexit_register.assert_not_called()
    dkms.assert_not_called()
    install_userspace.assert_not_called()
    generate.assert_called_once()
    upload.assert_not_called()

  def test_main_non_cos_reuses_staged_installer_after_dkms_failure(self):
    generate, upload = self._patch_main_common()
    self._patch(bug_report, "IsCosHost", return_value=False)
    dkms = self._patch(
        bug_report, "InstallMftKernelModulesViaDkms", return_value=False
    )
    install_userspace = self._patch(bug_report, "InstallMftUserspaceSoftware")

    archive_stem = (
        f"{constants.MFT_FILENAME_PREFIX}-{constants.MFT_DEFAULT_VERSION}-"
        f"{constants.MFT_DEFAULT_BUILD_VERSION}-x86_64-deb"
    )
    archive = _make_mft_archive(archive_stem)
    self._serve(archive)
    digest = hashlib.sha256(archive).hexdigest()

    with mock.patch.object(
        constants, "MFT_ARCHIVE_SHA256", {f"{archive_stem}.tgz": digest}
    ):
      bug_report.main(["goog-gpu-bug-report.py"])

    expected_installer = str(
        self.created_staging_dirs[0] / archive_stem / "install.sh"
    )
    self.download.assert_called_once()
    self.mkdtemp.assert_called_once_with(dir="/var/tmp")
    dkms.assert_called_once_with(expected_installer)
    install_userspace.assert_called_once_with(
        mft_installer_path=expected_installer
    )
    generate.assert_called_once()
    upload.assert_not_called()


if __name__ == "__main__":
  unittest.main()
