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

import contextlib
import hashlib
import importlib.util
import io
import os
from pathlib import Path
import re
import shlex
import shutil
import stat
import subprocess
import sys
import tarfile
import tempfile
import types
import unittest
from unittest import mock

try:
  import yaml
except ImportError:
  yaml = None

_COMPONENT_DIR = Path(__file__).resolve().parents[1]
_APP_DIR = _COMPONENT_DIR / "app"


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

  def test_creates_missing_directory_respecting_umask(self):
    for mask, expected_mode in ((0o000, 0o755), (0o077, 0o700)):
      with self.subTest(umask=oct(mask)):
        target = self.root / f"goog_gpu_bug_reports_{oct(mask)}"
        old_umask = os.umask(mask)
        try:
          bug_report._VerifyOutputBaseDir(str(target))
        finally:
          os.umask(old_umask)
        self.assertTrue(target.is_dir())
        self.assertEqual(stat.S_IMODE(target.stat().st_mode), expected_mode)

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
    expected_rm = "sudo rm -rf --" if os.geteuid() == 0 else "rm -rf --"
    for mode in (0o775, 0o757, 0o777):
      with self.subTest(mode=oct(mode)):
        target = self.root / f"writable_{oct(mode)}"
        target.mkdir()
        target.chmod(mode)
        quoted_target = re.escape(shlex.quote(str(target)))
        with self.assertRaisesRegex(
            ValueError,
            r"must be owned by uid .* not group/world-writable.*\. Fix by"
            rf" removing it \({re.escape(expected_rm)} {quoted_target}\) and"
            r" rerunning\.",
        ):
          bug_report._VerifyOutputBaseDir(str(target))

  def test_rejects_directory_owned_by_other_uid(self):
    target = self.root / "owned"
    target.mkdir()
    target.chmod(0o755)
    quoted_target = re.escape(shlex.quote(str(target)))

    with mock.patch.object(
        bug_report.os, "geteuid", return_value=os.geteuid() + 1
    ):
      with self.assertRaisesRegex(
          ValueError,
          r"must be owned by uid .* not group/world-writable.*\. Fix by"
          rf" removing it \(sudo rm -rf -- {quoted_target}\) and rerunning\.",
      ):
        bug_report._VerifyOutputBaseDir(str(target))
    target.chmod(0o775)
    with mock.patch.object(bug_report.os, "geteuid", return_value=0):
      with self.assertRaisesRegex(
          ValueError,
          rf"Fix by removing it \(sudo rm -rf -- {quoted_target}\) and"
          r" rerunning\.",
      ):
        bug_report._VerifyOutputBaseDir(str(target))

  def _run_generate_bug_report(
      self, base_dir, output_dir, stub_collectors=False
  ):
    instance_info = bug_report.GceInstanceInfo(machine_type="a4-highgpu-8g")
    with contextlib.ExitStack() as stack:
      stack.enter_context(
          mock.patch.object(
              bug_report.os, "getcwd", return_value=str(self.root)
          )
      )
      stack.enter_context(
          mock.patch.object(bug_report, "_OUTPUT_BASE_DIR", str(base_dir))
      )
      if stub_collectors:
        stack.enter_context(
            mock.patch.object(bug_report.shutil, "which", return_value=None)
        )
        stack.enter_context(
            mock.patch.object(bug_report, "CollectImexLogs", return_value=[])
        )
        for name in (
            "CollectIostat",
            "CollectIbvDevinfo",
            "CollectNvidiaSmiTopo",
        ):
          stack.enter_context(
              mock.patch.object(
                  bug_report,
                  name,
                  return_value=bug_report.Artifact(
                      filepath=str(output_dir / f"{name}.txt")
                  ),
              )
          )
      return bug_report.GenerateBugReport(
          gce_instance_info=instance_info,
          output_directory=str(output_dir),
      )

  def test_generate_bug_report_verifies_output_base_dir(self):
    base_dir = self.root / "goog_gpu_bug_reports"
    base_dir.mkdir()
    base_dir.chmod(0o775)
    nested_dir = base_dir / "utc_2026_01_01_00_00_00" / "vm_id_123"

    for output_dir in (base_dir, nested_dir):
      with self.subTest(output_dir=output_dir.name):
        with self.assertRaisesRegex(ValueError, "not group/world-writable"):
          self._run_generate_bug_report(base_dir, output_dir)
    self.assertFalse(nested_dir.exists())

  def test_generate_bug_report_verifies_nested_directories(self):
    base_dir = self.root / "goog_gpu_bug_reports"
    base_dir.mkdir(mode=0o755)
    base_dir.chmod(0o755)
    outside_dir = self.root / "outside"
    outside_dir.mkdir(mode=0o755)

    writable_ts = base_dir / "utc_writable"
    writable_ts.mkdir()
    writable_ts.chmod(0o775)
    with self.assertRaisesRegex(
        ValueError,
        rf"{re.escape(str(writable_ts))}.*not group/world-writable",
    ):
      self._run_generate_bug_report(base_dir, writable_ts / "vm_id_123")
    self.assertFalse((writable_ts / "vm_id_123").exists())

    link_ts = base_dir / "utc_link"
    link_ts.symlink_to(outside_dir)
    with self.assertRaises(OSError):
      self._run_generate_bug_report(base_dir, link_ts / "vm_id_123")
    self.assertFalse((outside_dir / "vm_id_123").exists())

    valid_ts = base_dir / "utc_valid"
    valid_ts.mkdir(mode=0o755)
    valid_ts.chmod(0o755)
    link_leaf = valid_ts / "vm_id_link"
    link_leaf.symlink_to(outside_dir)
    with self.assertRaises(OSError):
      self._run_generate_bug_report(base_dir, link_leaf, stub_collectors=True)
    self.assertFalse((outside_dir / "instance_info.txt").exists())

    file_leaf = valid_ts / "vm_id_file"
    file_leaf.write_text("data", encoding="utf-8")
    with self.assertRaises(NotADirectoryError):
      self._run_generate_bug_report(base_dir, file_leaf)

  def test_generate_bug_report_skips_base_check_for_sibling_prefix(self):
    base_dir = self.root / "goog_gpu_bug_reports"
    base_dir.mkdir()
    base_dir.chmod(0o775)
    sibling_dir = self.root / "goog_gpu_bug_reports_other"

    self._run_generate_bug_report(base_dir, sibling_dir, stub_collectors=True)

    self.assertTrue((sibling_dir / "instance_info.txt").is_file())

  def test_generate_bug_report_creates_output_and_instance_info(self):
    base_dir = self.root / "goog_gpu_bug_reports"
    output_dir = base_dir / "utc_2026_01_01_00_00_00" / "vm_id_123"

    artifacts = self._run_generate_bug_report(
        base_dir, output_dir, stub_collectors=True
    )

    self.assertTrue(output_dir.is_dir())
    instance_info_file = output_dir / "instance_info.txt"
    self.assertTrue(instance_info_file.is_file())
    self.assertIn(
        "a4-highgpu-8g", instance_info_file.read_text(encoding="utf-8")
    )
    self.assertIn(str(instance_info_file), [a.filepath for a in artifacts])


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
          ValueError, r"99\.0\.0-1.*MFT_ARCHIVE_SHA256"
      ) as ctx:
        bug_report.IdentifyMftKernelModules(self.instance_info)
    self.assertNotIn("--mft_kernel_modules", str(ctx.exception))
    self.assertFalse(str(ctx.exception).endswith("."))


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

  def _serve_default_x86_archive(self):
    archive_stem = (
        f"{constants.MFT_FILENAME_PREFIX}-{constants.MFT_DEFAULT_VERSION}-"
        f"{constants.MFT_DEFAULT_BUILD_VERSION}-x86_64-deb"
    )
    archive = _make_mft_archive(archive_stem)
    self._serve(archive)
    digest = hashlib.sha256(archive).hexdigest()
    self._patch(
        constants, "MFT_ARCHIVE_SHA256", new={f"{archive_stem}.tgz": digest}
    )
    return archive_stem

  def _patch_main_common(self):
    self._patch(
        bug_report,
        "_OUTPUT_BASE_DIR",
        new=str(self.staging_root / "goog_gpu_bug_reports"),
    )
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
    self.download.assert_called_once_with(
        f"{constants.MFT_DOWNLOAD_URL_PREFIX}mft-1.2.3-4-x86_64-deb.tgz",
        str(staging_dir / "mft-1.2.3-4-x86_64-deb.tgz"),
    )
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

  def test_rejects_unlisted_checksum(self):
    with self.assertRaisesRegex(
        ValueError, r"MFT_ARCHIVE_SHA256.*mft-99\.0\.0-1-x86_64-deb\.tgz"
    ) as ctx:
      bug_report.DownloadAndUnpackMft(bug_report.Architecture.X86, "99.0.0", "1")
    self.assertNotIn("--mft_kernel_modules", str(ctx.exception))
    self.download.assert_not_called()
    self.mkdtemp.assert_not_called()

  def test_main_fails_fast_on_invalid_output_base_dir(self):
    bad_dir = self.staging_root / "goog_gpu_bug_reports"
    bad_dir.mkdir()
    bad_dir.chmod(0o775)
    get_info = self._patch(bug_report, "GetGceInstanceInformationOrDie")
    with mock.patch.object(bug_report, "_OUTPUT_BASE_DIR", str(bad_dir)):
      with self.assertRaisesRegex(ValueError, "not group/world-writable"):
        bug_report.main(["goog-gpu-bug-report.py"])
    get_info.assert_not_called()
    self.download.assert_not_called()
    self.mkdtemp.assert_not_called()

  def test_main_cos_unlisted_bucket_falls_back_to_default_mft(self):
    generate, upload = self._patch_main_common()
    self._patch(bug_report, "IsCosHost", return_value=True)
    self._patch(
        bug_report,
        "ExtractCosToolsBucketInfo",
        return_value=("cos-tools", "12345.0.0"),
    )
    unlisted_blob = mock.Mock()
    unlisted_blob.name = "12345.0.0/mft-kernel-modules-99.0.0-1-cos.tgz"
    self._patch(bug_report, "ListObjectsInGcs", return_value=[unlisted_blob])
    cos_download = self._patch(
        bug_report, "DownloadMftKernelModulesFromCosTools"
    )
    cos_insert = self._patch(bug_report, "InsertMftKernelModulesIfNotLoaded")
    install_userspace = self._patch(bug_report, "InstallMftUserspaceSoftware")
    warning = self._patch(bug_report.logging, "warning")
    archive_stem = self._serve_default_x86_archive()

    bug_report.main(["goog-gpu-bug-report.py"])

    staging_dir = self.created_staging_dirs[0]
    expected_installer = staging_dir / archive_stem / "install.sh"
    self.assertTrue(expected_installer.is_file())
    self.mkdtemp.assert_called_once_with(dir="/var/tmp")
    self.download.assert_called_once_with(
        f"{constants.MFT_DOWNLOAD_URL_PREFIX}{archive_stem}.tgz",
        str(staging_dir / f"{archive_stem}.tgz"),
    )
    install_userspace.assert_called_once_with(
        mft_installer_path=str(expected_installer)
    )
    cos_download.assert_not_called()
    cos_insert.assert_not_called()
    generate.assert_called_once()
    upload.assert_not_called()
    messages = [call.args[0] % call.args[1:] for call in warning.call_args_list]
    self.assertTrue(
        any(
            "99.0.0-1" in msg
            and "Continuing in driverless mode." in msg
            and ".." not in msg
            and "--mft_kernel_modules" not in msg
            for msg in messages
        ),
        messages,
    )

  def test_main_cos_unlisted_bucket_required_raises(self):
    generate, _ = self._patch_main_common()
    self._patch(bug_report, "IsCosHost", return_value=True)
    self._patch(bug_report._MFT_KERNEL_MODULES, "value", new="required")
    self._patch(
        bug_report,
        "ExtractCosToolsBucketInfo",
        return_value=("cos-tools", "12345.0.0"),
    )
    unlisted_blob = mock.Mock()
    unlisted_blob.name = "12345.0.0/mft-kernel-modules-99.0.0-1-cos.tgz"
    self._patch(bug_report, "ListObjectsInGcs", return_value=[unlisted_blob])

    with self.assertRaisesRegex(
        bug_report.MftKernelModulesError,
        r"99\.0\.0-1.*--mft_kernel_modules=auto or --mft_kernel_modules=never",
    ):
      bug_report.main(["goog-gpu-bug-report.py"])

    self.download.assert_not_called()
    self.mkdtemp.assert_not_called()
    generate.assert_not_called()

  def test_main_non_cos_does_not_retry_failed_mft_download(self):
    generate, upload = self._patch_main_common()
    self._patch(bug_report, "IsCosHost", return_value=False)
    self.download.side_effect = OSError("network unreachable")
    dkms = self._patch(bug_report, "InstallMftKernelModulesViaDkms")
    install_userspace = self._patch(bug_report, "InstallMftUserspaceSoftware")
    warning = self._patch(bug_report.logging, "warning")

    bug_report.main(["goog-gpu-bug-report.py"])

    self.download.assert_called_once()
    self.mkdtemp.assert_called_once_with(dir="/var/tmp")
    self.assertFalse(self.created_staging_dirs[0].exists())
    self.atexit_register.assert_not_called()
    dkms.assert_not_called()
    install_userspace.assert_not_called()
    warning.assert_any_call(
        "Skipping MFT userspace installation because preparing the MFT"
        " installer failed."
    )
    generate.assert_called_once()
    upload.assert_not_called()

  def test_main_non_cos_reuses_staged_installer_after_dkms_failure(self):
    generate, upload = self._patch_main_common()
    self._patch(bug_report, "IsCosHost", return_value=False)
    dkms = self._patch(
        bug_report, "InstallMftKernelModulesViaDkms", return_value=False
    )
    install_userspace = self._patch(bug_report, "InstallMftUserspaceSoftware")
    archive_stem = self._serve_default_x86_archive()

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


class LauncherAndPodConfigTest(unittest.TestCase):

  def test_launcher_mounts_only_bug_reports_directory(self):
    script = (_COMPONENT_DIR / "run-goog-gpu-bug-report.sh").read_text(
        encoding="utf-8"
    )
    self.assertNotIn("-v /tmp:/tmp", script)
    self.assertIn(
        f'readonly OUTPUT_DIR="{bug_report._OUTPUT_BASE_DIR}"', script
    )
    self.assertIn('-v "${OUTPUT_DIR}:${OUTPUT_DIR}"', script)
    main_body = script.split("main() {", 1)[1]
    verify_idx = main_body.find('verify_output_dir "${OUTPUT_DIR}"')
    pull_idx = main_body.find('docker pull "${image}"')
    self.assertNotEqual(verify_idx, -1)
    self.assertNotEqual(pull_idx, -1)
    self.assertLess(verify_idx, pull_idx)
    run_collector_match = re.search(
        r"(?ms)^run_collector\(\) \{\n(.*?)\n\}", script
    )
    self.assertIsNotNone(run_collector_match)
    run_collector_body = run_collector_match.group(1)
    self.assertIn('verify_output_dir "${OUTPUT_DIR}"', run_collector_body)
    self.assertLess(
        run_collector_body.index('verify_output_dir "${OUTPUT_DIR}"'),
        run_collector_body.index("docker run"),
    )

  @unittest.skipUnless(
      sys.platform.startswith("linux") and shutil.which("bash"),
      "verify_output_dir requires Linux stat -c and bash",
  )
  def test_verify_output_dir_behavior(self):
    script = (_COMPONENT_DIR / "run-goog-gpu-bug-report.sh").read_text(
        encoding="utf-8"
    )
    fn_match = re.search(r"(?ms)^verify_output_dir\(\) \{\n.*?\n\}", script)
    self.assertIsNotNone(fn_match)
    verify_fn = fn_match.group(0)

    def run_verify(target, stat_out=None, stat_rc=None):
      script_lines = []
      env = os.environ.copy()
      if stat_out is not None:
        env["TEST_STAT_OUT"] = stat_out
        script_lines.append('stat() { printf "%s\\n" "$TEST_STAT_OUT"; }')
      elif stat_rc is not None:
        script_lines.append(f"stat() {{ return {int(stat_rc)}; }}")
      script_lines.extend([verify_fn, 'verify_output_dir "$1"'])
      return subprocess.run(
          [
              "bash",
              "-euo",
              "pipefail",
              "-c",
              "\n".join(script_lines),
              "bash",
              str(target),
          ],
          capture_output=True,
          env=env,
          text=True,
          timeout=10,
          check=False,
      )

    with tempfile.TemporaryDirectory() as tmp:
      root = Path(tmp)
      missing = root / "missing"
      res = run_verify(missing)
      self.assertEqual(res.returncode, 0, res.stderr)
      self.assertEqual(missing.exists(), os.geteuid() == 0)

      real_dir = root / "real"
      real_dir.mkdir(mode=0o755)
      real_dir.chmod(0o755)
      expected_fix = (
          f"Fix by removing it (sudo rm -rf -- {real_dir}) and rerunning."
      )

      res = run_verify(real_dir)
      if os.geteuid() == 0:
        self.assertEqual(res.returncode, 0, res.stderr)
      else:
        self.assertEqual(res.returncode, 1)
        self.assertIn(f"uid={os.geteuid()}", res.stderr)
        self.assertIn(expected_fix, res.stderr)

      symlink_dir = root / "link"
      symlink_dir.symlink_to(real_dir)
      dangling_link = root / "dangling"
      dangling_link.symlink_to(root / "nonexistent")
      regular_file = root / "file"
      regular_file.write_text("x", encoding="utf-8")
      for bad_path in (symlink_dir, dangling_link, regular_file):
        with self.subTest(path=bad_path.name):
          res = run_verify(bad_path)
          self.assertEqual(res.returncode, 1)
          self.assertIn("Output path must be a regular directory", res.stderr)

      for stat_line, expected_rc in (
          ("0 755 directory", 0),
          ("0 700 directory", 0),
          ("1000 755 directory", 1),
          ("0 775 directory", 1),
          ("0 757 directory", 1),
          ("0 1777 directory", 1),
      ):
        with self.subTest(stat_out=stat_line):
          res = run_verify(real_dir, stat_out=stat_line)
          self.assertEqual(res.returncode, expected_rc, res.stderr)
          if expected_rc != 0:
            self.assertIn(
                "must be owned by uid 0 and not group/world-writable",
                res.stderr,
            )
            self.assertIn(expected_fix, res.stderr)

      res = run_verify(real_dir, stat_rc=1)
      self.assertEqual(res.returncode, 1)
      self.assertIn(f"Unable to inspect output path: {real_dir}", res.stderr)

  def test_pod_manifest_mounts_only_bug_reports_directory(self):
    manifest_text = (_COMPONENT_DIR / "bug-report-pod.yaml").read_text(
        encoding="utf-8"
    )
    output_dir = bug_report._OUTPUT_BASE_DIR
    if yaml is not None:
      manifest = yaml.safe_load(manifest_text)
      mounts = [
          mount
          for container in manifest["spec"]["containers"]
          for mount in container.get("volumeMounts", [])
      ]
      volumes = {v["name"]: v for v in manifest["spec"].get("volumes", [])}
      self.assertFalse(any(m.get("mountPath") == "/tmp" for m in mounts))
      self.assertFalse(
          any(
              v.get("hostPath", {}).get("path") == "/tmp"
              for v in volumes.values()
          )
      )
      output_mounts = [m for m in mounts if m.get("mountPath") == output_dir]
      self.assertEqual(len(output_mounts), 1)
      self.assertIs(output_mounts[0].get("readOnly"), False)
      volume = volumes[output_mounts[0]["name"]]
      self.assertEqual(volume["hostPath"]["path"], output_dir)
      self.assertEqual(volume["hostPath"]["type"], "DirectoryOrCreate")
    else:
      self.assertNotRegex(
          manifest_text, r"(?m)^\s*(?:mountPath|path):\s*/tmp(?:\s+#.*)?$"
      )
      mount_match = re.search(
          r"(?m)^\s*-\s*name:\s*(\S+)\s*\n\s*mountPath:\s*"
          + re.escape(output_dir)
          + r"\s*\n\s*readOnly:\s*false(?:\s+#.*)?$",
          manifest_text,
      )
      self.assertIsNotNone(mount_match)
      self.assertRegex(
          manifest_text,
          r"(?m)^\s*-\s*name:\s*"
          + re.escape(mount_match.group(1))
          + r"\s*\n\s*hostPath:\s*\n\s*path:\s*"
          + re.escape(output_dir)
          + r"\s*\n\s*type:\s*DirectoryOrCreate(?:\s+#.*)?$",
      )


if __name__ == "__main__":
  unittest.main()
