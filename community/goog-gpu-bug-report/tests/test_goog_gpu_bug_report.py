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

"""Tests for the MFT download in goog-gpu-bug-report.py."""

import hashlib
import importlib.util
import io
from pathlib import Path
import sys
import tarfile
import tempfile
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
_STUBS["immutabledict"].immutabledict = dict
_STUBS["retry"].retry = lambda *args, **kwargs: lambda func: func
with mock.patch.dict(sys.modules, _STUBS):
  constants = _load("constants", "constants.py")
  bug_report = _load("goog_gpu_bug_report", "goog-gpu-bug-report.py")


class DownloadAndUnpackMftTest(unittest.TestCase):

  def setUp(self):
    super().setUp()
    tmpdir = tempfile.TemporaryDirectory()
    self.addCleanup(tmpdir.cleanup)
    # The space makes the tar command fail if it goes through a shell.
    self.staging_dir = Path(tmpdir.name) / "staging dir"
    self.staging_dir.mkdir()
    self.mkdtemp = self._patch(
        bug_report.tempfile, "mkdtemp", return_value=str(self.staging_dir)
    )
    self.download = self._patch(bug_report, "DownloadFileFromUrl")
    self.addCleanup(bug_report.DownloadAndUnpackMft.cache_clear)

  def _patch(self, target, name, **kwargs):
    patcher = mock.patch.object(target, name, **kwargs)
    self.addCleanup(patcher.stop)
    return patcher.start()

  def _serve(self, content):
    self.download.side_effect = lambda _, path: Path(path).write_bytes(content)

  def test_unpacks_once_into_private_dir(self):
    buffer = io.BytesIO()
    with tarfile.open(fileobj=buffer, mode="w:gz") as tar:
      tar.addfile(tarfile.TarInfo("mft-1.2.3-4-x86_64-deb/install.sh"))
    archive = buffer.getvalue()
    self._serve(archive)
    digest = hashlib.sha256(archive).hexdigest()

    with mock.patch.object(
        constants, "MFT_ARCHIVE_SHA256", {"mft-1.2.3-4-x86_64-deb.tgz": digest}
    ):
      paths = [
          bug_report.DownloadAndUnpackMft(
              bug_report.Architecture.X86, "1.2.3", "4"
          )
          for _ in range(2)
      ]
    installer = self.staging_dir / "mft-1.2.3-4-x86_64-deb/install.sh"
    self.assertEqual(paths, [str(installer)] * 2)
    self.assertTrue(installer.is_file())
    self.mkdtemp.assert_called_once_with(dir="/var/tmp")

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

  def test_main_reports_without_mft_when_checksum_is_not_listed(self):
    self._patch(
        bug_report,
        "GetGceInstanceInformationOrDie",
        return_value=bug_report.GceInstanceInfo(
            machine_type="a4-highgpu-8g",
            architecture=bug_report.Architecture.X86,
        ),
    )
    self._patch(bug_report, "IsCosHost", return_value=True)
    self._patch(
        bug_report,
        "IdentifyMftKernelModules",
        return_value=(mock.Mock(), "99.0.0", "1"),
    )
    for name in (
        "CreateMasterBugReportArchive",
        "DownloadMftKernelModulesFromCosTools",
        "InsertMftKernelModulesIfNotLoaded",
        "LinkUnversionedLibraryAliases",
        "UploadArtifactsToGcs",
    ):
      self._patch(bug_report, name)
    self._patch(bug_report, "RunCommand", return_value=(1, "", ""))
    generate = self._patch(bug_report, "GenerateBugReport")
    warning = self._patch(bug_report.logging, "warning")

    bug_report.main(["goog-gpu-bug-report.py"])

    self.download.assert_not_called()
    generate.assert_called_once()
    messages = [call.args[0] % call.args[1:] for call in warning.call_args_list]
    self.assertIn(
        "Failed to install MFT userspace software: No SHA-256 listed in"
        " MFT_ARCHIVE_SHA256 for mft-99.0.0-1-x86_64-deb.tgz",
        messages,
    )


if __name__ == "__main__":
  unittest.main()
