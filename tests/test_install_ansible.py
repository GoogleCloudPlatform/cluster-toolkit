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

"""Unit tests for modules/scripts/startup-script/files/install_ansible.sh."""

from pathlib import Path
import subprocess
import tempfile
import unittest

REPO_ROOT = Path(__file__).resolve().parents[1]
SCRIPT_PATH = REPO_ROOT / "modules/scripts/startup-script/files/install_ansible.sh"


def _write_executable(path: Path, content: str) -> None:
    path.write_text(content, encoding="utf-8")
    path.chmod(0o755)


class InstallAnsibleAptTests(unittest.TestCase):
    """Tests that apt transactions disable automatic needrestart restarts."""

    def setUp(self) -> None:
        self._tmpdir = tempfile.TemporaryDirectory()
        self.tmp = Path(self._tmpdir.name)
        self.mock_bin = self.tmp / "mock-bin"
        self.mock_bin.mkdir()
        self.apt_log = self.tmp / "apt.log"
        self.apt_log.write_text("", encoding="utf-8")

        _write_executable(self.mock_bin / "fuser", "#!/bin/sh\nexit 1\n")
        _write_executable(
            self.mock_bin / "apt-get",
            "#!/bin/sh\n"
            f'printf "DEBIAN_FRONTEND=%s NEEDRESTART_MODE=%s args=%s\\n" '
            '"${DEBIAN_FRONTEND:-}" "${NEEDRESTART_MODE:-}" "$*" >> "'
            f'{self.apt_log}"\n',
        )
        _write_executable(
            self.mock_bin / "python3",
            "#!/bin/sh\necho /usr/bin/python3\n",
        )

        # Strip trailing `main "$@"` so helper functions can be tested in isolation.
        script_body, marker, _ = SCRIPT_PATH.read_text(encoding="utf-8").rpartition(
            '\nmain "$@"'
        )
        if not marker:
            raise AssertionError("Expected main \"$@\" entrypoint at end of script")
        self.sourced_script = self.tmp / "install_ansible_lib.sh"
        self.sourced_script.write_text(script_body + "\n", encoding="utf-8")

    def tearDown(self) -> None:
        self._tmpdir.cleanup()

    def _run_func(self, fn_call: str) -> list[str]:
        self.apt_log.write_text("", encoding="utf-8")
        res = subprocess.run(
            ["/bin/sh", "-c", f'. "{self.sourced_script}" && {fn_call}'],
            env={"PATH": f"{self.mock_bin}:/usr/bin:/bin"},
            text=True,
            capture_output=True,
            check=False,
        )
        self.assertEqual(res.returncode, 0, msg=f"stderr:\n{res.stderr}")
        return self.apt_log.read_text(encoding="utf-8").splitlines()

    def test_install_python3_apt_sets_needrestart_list_mode(self) -> None:
        calls = self._run_func("install_python3_apt")
        self.assertEqual(len(calls), 2)
        self.assertIn("DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=l", calls[0])
        self.assertIn("update ", calls[0])
        self.assertIn("DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=l", calls[1])
        self.assertIn("python3 python3-setuptools python3-pip python3-venv", calls[1])

    def test_install_pip3_apt_sets_needrestart_list_mode(self) -> None:
        calls = self._run_func("install_pip3_apt")
        self.assertEqual(len(calls), 2)
        self.assertIn("DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=l", calls[0])
        self.assertIn("DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=l", calls[1])
        self.assertIn("python3-pip", calls[1])

    def test_install_python_deps_sets_needrestart_list_mode_on_debian(self) -> None:
        if not Path("/etc/debian_version").exists():
            self.skipTest("/etc/debian_version not present on host")
        calls = self._run_func("install_python_deps")
        self.assertEqual(len(calls), 2)
        self.assertIn("DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=l", calls[0])
        self.assertIn("DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=l", calls[1])
        self.assertIn("python3-setuptools python3-venv", calls[1])


if __name__ == "__main__":
    unittest.main()
