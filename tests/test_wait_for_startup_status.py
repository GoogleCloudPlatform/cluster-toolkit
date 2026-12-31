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

"""Unit tests for wait-for-startup-status.sh."""

from pathlib import Path
import shlex
import subprocess
import sys
import tempfile
import unittest

REPO_ROOT = Path(__file__).resolve().parents[1]
SCRIPT_PATH = (
    REPO_ROOT
    / "community/modules/scripts/wait-for-startup/scripts/wait-for-startup-status.sh"
)


def _write_executable(path: Path, content: str) -> None:
    path.write_text(content, encoding="utf-8")
    path.chmod(0o755)


class WaitForStartupStatusTests(unittest.TestCase):
    """Tests serial console marker matching, ANSI stripping, and error precedence."""

    def setUp(self) -> None:
        self._tmpdir = tempfile.TemporaryDirectory()
        self.tmp = Path(self._tmpdir.name)
        self.mock_bin = self.tmp / "mock-bin"
        self.mock_bin.mkdir()
        self.serial_log = self.tmp / "serial.log"
        self.attempt_file = self.tmp / "attempt"

    def tearDown(self) -> None:
        self._tmpdir.cleanup()

    def _run_script(
        self,
        serial_output: str,
        *,
        creation_ts: str = "2099-01-01T00:00:00Z",
        timeout: int = 10,
        gcloud_behavior: str = "",
        instance_name: str = "test-vm",
    ) -> subprocess.CompletedProcess[str]:
        self.serial_log.write_text(serial_output, encoding="utf-8")
        if not gcloud_behavior:
            gcloud_behavior = (
                "#!/bin/bash\n"
                'if [[ "$*" == *"instances describe"* ]]; then\n'
                f'  echo "{creation_ts}"\n'
                "  exit 0\n"
                "fi\n"
                'if [[ "$*" == *"get-serial-port-output"* ]]; then\n'
                f'  cat "{self.serial_log}"\n'
                "  exit 0\n"
                "fi\n"
                "exit 1\n"
            )
        _write_executable(self.mock_bin / "gcloud", gcloud_behavior)
        _write_executable(self.mock_bin / "sleep", "#!/bin/bash\nexit 0\n")

        env = {
            "PATH": f"{self.mock_bin}:/usr/bin:/bin",
            "GCLOUD_PATH": str(self.mock_bin),
            "INSTANCE_NAME": instance_name,
            "ZONE": "us-central1-a",
            "PROJECT_ID": "test-project",
            "TIMEOUT": str(timeout),
        }
        return subprocess.run(
            ["/bin/bash", str(SCRIPT_PATH)],
            env=env,
            text=True,
            capture_output=True,
            timeout=30,
            check=False,
        )

    def test_empty_instance_name_exits_zero(self) -> None:
        res = self._run_script("", instance_name="")
        self.assertEqual(res.returncode, 0)
        self.assertIn("INSTANCE_NAME is unset", res.stdout)

    def test_old_instance_skips_wait(self) -> None:
        res = self._run_script("", creation_ts="2020-01-01T00:00:00.123-07:00")
        self.assertEqual(res.returncode, 0)
        self.assertEqual(res.stderr, "")
        self.assertIn("likely expired", res.stdout)

    def test_old_instance_skips_wait_with_bsd_date_fallback(self) -> None:
        # Simulate macOS BSD date (reject -d, implement -j -v+<days>d -f).
        bsd_date_py = self.tmp / "bsd_date.py"
        bsd_date_py.write_text(
            """\
import datetime
import sys
import time

args = sys.argv[1:]
if "-d" in args:
    sys.stderr.write("date: illegal option -- d\\n")
    sys.exit(1)
if args == ["+%s"]:
    print(int(time.time()))
    sys.exit(0)
if len(args) >= 6 and args[0] == "-j" and args[1].startswith("-v+") and args[2] == "-f":
    days = int(args[1][3:-1])
    dt = datetime.datetime.strptime(args[4], args[3]) + datetime.timedelta(days=days)
    print(int(dt.timestamp()))
    sys.exit(0)
sys.exit(1)
""",
            encoding="utf-8",
        )
        bsd_date = self.mock_bin / "date"
        _write_executable(
            bsd_date,
            f'#!/bin/bash\nexec {shlex.quote(sys.executable)} {shlex.quote(str(bsd_date_py))} "$@"\n',
        )
        for ts in ("2020-01-01T00:00:00.123-07:00", "2020-01-01T00:00:00Z"):
            with self.subTest(creation_ts=ts):
                res = self._run_script("", creation_ts=ts)
                self.assertEqual(res.returncode, 0, msg=res.stderr)
                self.assertEqual(res.stderr, "")
                self.assertIn("likely expired", res.stdout)

    def test_legacy_exit_status_zero(self) -> None:
        res = self._run_script("google_metadata_script_runner: startup-script exit status 0\n")
        self.assertEqual(res.returncode, 0)
        self.assertEqual(res.stdout.splitlines()[-1], "startup-script finished successfully")

    def test_legacy_exit_status_nonzero(self) -> None:
        for code in (1, 2):
            with self.subTest(code=code):
                res = self._run_script(
                    f"google_metadata_script_runner: startup-script exit status {code}\n"
                )
                self.assertEqual(res.returncode, 1)
                self.assertIn("startup-script finished with errors", res.stdout)

    def test_nonzero_exit_status_two_overrides_systemd_finished_line(self) -> None:
        serial = (
            'Script "startup-script" failed with error: exit status 2\n'
            "[  OK  ] Finished google-startup-scripts.service.\n"
        )
        res = self._run_script(serial)
        self.assertEqual(res.returncode, 1)
        self.assertIn("startup-script finished with errors", res.stdout)

    def test_non_numeric_failure_overrides_runner_finished_line(self) -> None:
        serial = (
            'Script "startup-script" failed with error: signal: terminated\n'
            "Finished running startup scripts\n"
        )
        res = self._run_script(serial)
        self.assertEqual(res.returncode, 1)
        self.assertIn("startup-script finished with errors", res.stdout)

    def test_startup_script_url_failure_overrides_runner_finished_line(self) -> None:
        serial = (
            'Script "startup-script-url" failed with error: exit status 2\n'
            "Finished running startup scripts\n"
        )
        res = self._run_script(serial)
        self.assertEqual(res.returncode, 1)
        self.assertIn("startup-script finished with errors", res.stdout)

    def test_startup_script_url_failure_overrides_legacy_zero_status(self) -> None:
        serial = (
            "google_metadata_script_runner: startup-script exit status 0\n"
            'Script "startup-script-url" failed with error: exit status 2\n'
        )
        res = self._run_script(serial)
        self.assertEqual(res.returncode, 1)
        self.assertIn("startup-script finished with errors", res.stdout)

    def test_legacy_startup_script_url_exit_status_overrides_finished_line(self) -> None:
        for finished_line in (
            "Finished running startup scripts\n",
            "Finished Google Compute Engine Startup Scripts.\n",
        ):
            with self.subTest(finished_line=finished_line):
                serial = (
                    "google_metadata_script_runner: startup-script-url exit status 1\n"
                    f"{finished_line}"
                )
                res = self._run_script(serial)
                self.assertEqual(res.returncode, 1)
                self.assertIn("startup-script finished with errors", res.stdout)

        res_ok = self._run_script(
            "google_metadata_script_runner: startup-script-url exit status 0\n"
        )
        self.assertEqual(res_ok.returncode, 0)
        self.assertEqual(
            res_ok.stdout.splitlines()[-1], "startup-script finished successfully"
        )

    def test_nul_bytes_do_not_hide_finish_marker(self) -> None:
        serial = "UEFI boot\x00\x00reset\nFinished running startup scripts\n"
        res = self._run_script(serial)
        self.assertEqual(res.returncode, 0)
        self.assertIn("startup script runner finished line detected", res.stdout)
        self.assertNotIn("binary file matches", res.stderr)

    def test_ansi_colored_systemd_finished_line(self) -> None:
        serial = (
            "[\x1b[0;32m  OK  \x1b[0m] Finished "
            "\x1b[0;1;39mgoogle-startup-scripts.service\x1b[0m.\r\n"
        )
        res = self._run_script(serial)
        self.assertEqual(res.returncode, 0)
        self.assertIn("startup script service finished line detected", res.stdout)

    def test_go_metadata_runner_finished_line(self) -> None:
        res = self._run_script("Finished running startup scripts\n")
        self.assertEqual(res.returncode, 0)
        self.assertIn("startup script runner finished line detected", res.stdout)

    def test_legacy_systemd_success_lines(self) -> None:
        for line, expected in [
            (
                "systemd[1]: google-startup-scripts.service: Succeeded.\n",
                "startup script succeeded line detected",
            ),
            (
                "Finished Google Compute Engine Startup Scripts.\n",
                "startup script finished line detected",
            ),
            (
                "Finished google-startup-scripts.service - Google Compute Engine Startup Scripts.\n",
                "startup script service finished line detected",
            ),
        ]:
            with self.subTest(line=line):
                res = self._run_script(line)
                self.assertEqual(res.returncode, 0)
                self.assertIn(expected, res.stdout)

    def test_systemd_unit_failure_line_fails(self) -> None:
        for line in (
            "Failed to start google-startup-scripts.service.\n",
            "Failed to start Google Compute Engine Startup Scripts.\n",
        ):
            with self.subTest(line=line):
                res = self._run_script(line)
                self.assertEqual(res.returncode, 1)
                self.assertIn("startup-script finished with errors", res.stdout)

    def test_retries_non_fatal_serial_error_and_succeeds(self) -> None:
        gcloud_script = (
            "#!/bin/bash\n"
            'if [[ "$*" == *"instances describe"* ]]; then\n'
            '  echo "2099-01-01T00:00:00Z"\n'
            "  exit 0\n"
            "fi\n"
            'if [[ "$*" == *"get-serial-port-output"* ]]; then\n'
            f'  count=$(cat "{self.attempt_file}" 2>/dev/null || echo 0)\n'
            "  count=$((count + 1))\n"
            f'  echo "${{count}}" > "{self.attempt_file}"\n'
            '  if [[ "${count}" -eq 1 ]]; then\n'
            '    echo "SERIAL_PORT_OUTPUT_IN_PROGRESS" >&2\n'
            "    exit 1\n"
            "  fi\n"
            '  echo "Finished running startup scripts"\n'
            "  exit 0\n"
            "fi\n"
        )
        res = self._run_script("", gcloud_behavior=gcloud_script, timeout=5)
        self.assertEqual(res.returncode, 0)
        self.assertIn("SERIAL_PORT_OUTPUT_IN_PROGRESS", res.stdout)
        self.assertIn("startup script runner finished line detected", res.stdout)

    def test_timeout_when_no_finish_marker_present(self) -> None:
        gcloud_script = (
            "#!/bin/bash\n"
            'if [[ "$*" == *"instances describe"* ]]; then\n'
            '  echo "2099-01-01T00:00:00Z"\n'
            "  exit 0\n"
            "fi\n"
            'if [[ "$*" == *"get-serial-port-output"* ]]; then\n'
            f'  count=$(cat "{self.attempt_file}" 2>/dev/null || echo 0)\n'
            "  count=$((count + 1))\n"
            f'  echo "${{count}}" > "{self.attempt_file}"\n'
            '  echo "Booting VM..."\n'
            "  exit 0\n"
            "fi\n"
        )
        res = self._run_script("", gcloud_behavior=gcloud_script, timeout=0)
        self.assertEqual(res.returncode, 1)
        self.assertIn("startup-script timed out after 0 seconds", res.stdout)
        self.assertEqual(self.attempt_file.read_text(encoding="utf-8").strip(), "1")


if __name__ == "__main__":
    unittest.main()
