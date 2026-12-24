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

"""Unit tests for modules/scripts/startup-script/files/needrestart_guard.sh."""

import os
from pathlib import Path
import re
import shlex
import shutil
import subprocess
import sys
import tempfile
import unittest

REPO_ROOT = Path(__file__).resolve().parents[1]
STARTUP_FILES_DIR = REPO_ROOT / "modules/scripts/startup-script/files"
STDLIB_HEAD_PATH = STARTUP_FILES_DIR / "startup-script-stdlib-head.sh"
GUARD_PATH = STARTUP_FILES_DIR / "needrestart_guard.sh"
STDLIB_BODY_PATH = STARTUP_FILES_DIR / "startup-script-stdlib-body.sh"
DROPIN_NAME = "zzz-cluster-toolkit-startup.conf"
FLAG_NAME = "cluster-toolkit-needrestart-guard"


class NeedrestartGuardTests(unittest.TestCase):
    """Tests startup-scoped needrestart conf.d drop-in creation and cleanup."""

    def setUp(self) -> None:
        self._tmpdir = tempfile.TemporaryDirectory()
        self.tmp = Path(self._tmpdir.name)
        self.conf_dir = self.tmp / "needrestart/conf.d"
        self.conf_dir.mkdir(parents=True)
        self.run_dir = self.tmp / "run"
        self.run_dir.mkdir(parents=True)
        self.dropin_path = self.conf_dir / DROPIN_NAME
        self.flag_path = self.run_dir / FLAG_NAME
        self.vardir = self.tmp / "var"
        self.vardir.mkdir()
        self.mock_bin = self.tmp / "mock-bin"
        self.mock_bin.mkdir()
        self.complete_file = self.tmp / "startup_script_msg"

        for cmd in ("wall", "logger"):
            p = self.mock_bin / cmd
            p.write_text("#!/bin/bash\nexit 0\n", encoding="utf-8")
            p.chmod(0o755)
        curl = self.mock_bin / "curl"
        curl.write_text("#!/bin/bash\nexit 22\n", encoding="utf-8")
        curl.chmod(0o755)

    def tearDown(self) -> None:
        for d in (self.conf_dir, self.run_dir):
            if d.exists():
                d.chmod(0o755)
        self._tmpdir.cleanup()

    def _build_stdlib_script(self, name: str, load_runners_body: str) -> Path:
        stdlib_head = STDLIB_HEAD_PATH.read_text(encoding="utf-8").replace(
            'SCRIPT_COMPLETE_FILE="/run/startup_script_msg"',
            f'SCRIPT_COMPLETE_FILE="{self.complete_file}"',
        )
        content = "\n".join(
            [
                stdlib_head,
                GUARD_PATH.read_text(encoding="utf-8"),
                load_runners_body,
                STDLIB_BODY_PATH.read_text(encoding="utf-8"),
            ]
        )
        script_path = self.tmp / name
        script_path.write_text(content, encoding="utf-8")
        script_path.chmod(0o755)
        return script_path

    def _run_stdlib(
        self,
        script_path: Path,
        *,
        conf_dir: Path | None = None,
        run_dir: Path | None = None,
        extra_env: dict[str, str] | None = None,
        quiet: bool = True,
    ) -> subprocess.CompletedProcess[str]:
        env = {
            "PATH": f"{self.mock_bin}:/usr/bin:/bin",
            "VARDIR": str(self.vardir),
            "NEEDRESTART_CONF_DIR": str(conf_dir or self.conf_dir),
            "NEEDRESTART_RUN_DIR": str(run_dir or self.run_dir),
        }
        if quiet:
            env["QUIET"] = "1"
        if extra_env:
            env.update(extra_env)
        return subprocess.run(
            ["/bin/bash", str(script_path)],
            env=env,
            text=True,
            capture_output=True,
            timeout=30,
            check=False,
        )

    def _assert_expected_dropin(self, content: str, pid: str) -> None:
        expected = (
            f"$nrconf{{restart}} = 'l' if -e '{self.flag_path}' && -d '/proc/{pid}';\n"
        )
        self.assertEqual(content, expected)

    def _assert_no_leftover_files(self) -> None:
        self.assertEqual(list(self.conf_dir.iterdir()), [])
        self.assertEqual(list(self.run_dir.iterdir()), [])

    def test_top_level_run_creates_0644_files_logs_info_and_cleans_up(self) -> None:
        observed_dropin = self.tmp / "observed.conf"
        observed_flag = self.tmp / "observed.flag"
        observed_modes = self.tmp / "modes.txt"
        perl_result = self.tmp / "perl.txt"
        perl_bin = shutil.which("perl")
        perl_check = ""
        if perl_bin and Path("/proc").is_dir():
            perl_check = (
                f'"{perl_bin}" -e '
                f'\'our %nrconf; do "{self.dropin_path}"; '
                f'die $@ if $@; print $nrconf{{restart}} // "";\' > "{perl_result}"\n'
            )

        script = self._build_stdlib_script(
            "outer.sh",
            f"""
stdlib::load_runners() {{
  stdlib::announce_runners_start
  env -i PATH="/usr/bin:/bin" cp "{self.dropin_path}" "{observed_dropin}"
  cp "{self.flag_path}" "{observed_flag}"
  {shlex.quote(sys.executable)} -c 'import os, stat, sys; print(oct(stat.S_IMODE(os.stat(sys.argv[1]).st_mode)), oct(stat.S_IMODE(os.stat(sys.argv[2]).st_mode)))' "{self.dropin_path}" "{self.flag_path}" > "{observed_modes}"
  {perl_check}
  stdlib::announce_runners_end "0"
}}
""",
        )
        res = self._run_stdlib(script, quiet=False)
        self.assertEqual(res.returncode, 0, msg=res.stderr)
        pid = observed_flag.read_text(encoding="utf-8").strip()
        self.assertRegex(pid, r"^[0-9]+$")
        dropin_content = observed_dropin.read_text(encoding="utf-8")
        self._assert_expected_dropin(dropin_content, pid)
        self.assertEqual(observed_modes.read_text(encoding="utf-8").strip(), "0o644 0o644")
        self.assertIn(
            f"Created temporary needrestart list-only drop-in: {self.dropin_path} (pid {pid})",
            res.stderr,
        )
        self.assertIn(
            f"Removed temporary needrestart list-only drop-in: {self.dropin_path}",
            res.stderr,
        )
        self._assert_no_leftover_files()

        if perl_bin and Path("/proc").is_dir():
            # Active while outer startup script and /run flag were present.
            self.assertEqual(perl_result.read_text(encoding="utf-8"), "l")
            # Inert after exit (both flag removed and /proc/<pid> gone).
            stranded = self.tmp / "stranded.conf"
            stranded.write_text(dropin_content, encoding="utf-8")
            inert_res = subprocess.run(
                [
                    perl_bin,
                    "-e",
                    f'our %nrconf; do "{stranded}"; die $@ if $@; print $nrconf{{restart}} // "";',
                ],
                text=True,
                capture_output=True,
                check=False,
            )
            self.assertEqual(inert_res.returncode, 0, msg=inert_res.stderr)
            self.assertEqual(inert_res.stdout, "")

    def test_dropin_and_flag_inert_if_flag_missing_even_for_live_pid(self) -> None:
        perl_bin = shutil.which("perl")
        if not (perl_bin and Path("/proc").is_dir()):
            self.skipTest("perl or /proc not available on host")
        dropin = self.tmp / "live_pid_no_flag.conf"
        dropin.write_text(
            f"$nrconf{{restart}} = 'l' if -e '{self.flag_path}' && -d '/proc/{os.getpid()}';\n",
            encoding="utf-8",
        )
        # Missing flag -> inert even though PID is alive.
        res_no_flag = subprocess.run(
            [
                perl_bin,
                "-e",
                f'our %nrconf; do "{dropin}"; die $@ if $@; print $nrconf{{restart}} // "";',
            ],
            text=True,
            capture_output=True,
            check=False,
        )
        self.assertEqual(res_no_flag.returncode, 0, msg=res_no_flag.stderr)
        self.assertEqual(res_no_flag.stdout, "")

        # With flag and live PID -> active.
        self.flag_path.write_text(f"{os.getpid()}\n", encoding="utf-8")
        res_active = subprocess.run(
            [
                perl_bin,
                "-e",
                f'our %nrconf; do "{dropin}"; die $@ if $@; print $nrconf{{restart}} // "";',
            ],
            text=True,
            capture_output=True,
            check=False,
        )
        self.assertEqual(res_active.returncode, 0, msg=res_active.stderr)
        self.assertEqual(res_active.stdout, "l")

    def test_dropin_and_flag_removed_when_runner_exits_nonzero(self) -> None:
        observed_dropin = self.tmp / "observed_fail.conf"
        observed_flag = self.tmp / "observed_fail.flag"
        script = self._build_stdlib_script(
            "failing_outer.sh",
            f"""
stdlib::load_runners() {{
  stdlib::announce_runners_start
  cp "{self.dropin_path}" "{observed_dropin}"
  cp "{self.flag_path}" "{observed_flag}"
  stdlib::announce_runners_end "2"
  exit 2
}}
""",
        )
        res = self._run_stdlib(script)
        self.assertEqual(res.returncode, 2, msg=res.stderr)
        pid = observed_flag.read_text(encoding="utf-8").strip()
        self._assert_expected_dropin(observed_dropin.read_text(encoding="utf-8"), pid)
        self._assert_no_leftover_files()

    def test_nested_stdlib_preserves_outer_dropin_and_flag_until_outer_exits(self) -> None:
        inner_seen = self.tmp / "inner_seen.conf"
        after_inner_seen = self.tmp / "after_inner_seen.conf"
        after_inner_flag = self.tmp / "after_inner.flag"
        inner_script = self._build_stdlib_script(
            "passed_startup_script.sh",
            f"""
stdlib::load_runners() {{
  stdlib::announce_runners_start
  cp "{self.dropin_path}" "{inner_seen}"
  stdlib::announce_runners_end "0"
}}
""",
        )
        outer_script = self._build_stdlib_script(
            "outer_nested.sh",
            f"""
stdlib::load_runners() {{
  stdlib::announce_runners_start
  "{inner_script}"
  cp "{self.dropin_path}" "{after_inner_seen}"
  cp "{self.flag_path}" "{after_inner_flag}"
  stdlib::announce_runners_end "0"
}}
""",
        )
        res = self._run_stdlib(outer_script)
        self.assertEqual(res.returncode, 0, msg=res.stderr)
        pid = after_inner_flag.read_text(encoding="utf-8").strip()
        self._assert_expected_dropin(inner_seen.read_text(encoding="utf-8"), pid)
        self._assert_expected_dropin(after_inner_seen.read_text(encoding="utf-8"), pid)
        self._assert_no_leftover_files()

    def test_replaces_stale_symlink_without_following_and_sets_0644(self) -> None:
        target = self.tmp / "victim.txt"
        target.write_text("original\n", encoding="utf-8")
        target.chmod(0o666)
        self.dropin_path.symlink_to(target)
        observed_mode = self.tmp / "mode.txt"
        observed_flag = self.tmp / "flag.txt"
        script = self._build_stdlib_script(
            "symlink.sh",
            f"""
stdlib::load_runners() {{
  stdlib::announce_runners_start
  cp "{self.flag_path}" "{observed_flag}"
  {shlex.quote(sys.executable)} -c 'import os, stat, sys; print(oct(stat.S_IMODE(os.lstat(sys.argv[1]).st_mode)), os.path.islink(sys.argv[1]))' "{self.dropin_path}" > "{observed_mode}"
  stdlib::announce_runners_end "0"
}}
""",
        )
        res = self._run_stdlib(script)
        self.assertEqual(res.returncode, 0, msg=res.stderr)
        self.assertEqual(target.read_text(encoding="utf-8"), "original\n")
        self.assertEqual(observed_mode.read_text(encoding="utf-8").strip(), "0o644 False")
        self.assertTrue(re.match(r"^[0-9]+$", observed_flag.read_text(encoding="utf-8").strip()))
        self._assert_no_leftover_files()

    def test_noop_when_conf_or_run_dir_missing_or_read_only(self) -> None:
        script = self._build_stdlib_script(
            "noop.sh",
            """
stdlib::load_runners() {
  stdlib::announce_runners_start
  stdlib::announce_runners_end "0"
}
""",
        )
        missing_conf = self.tmp / "does-not-exist/conf.d"
        res_missing_conf = self._run_stdlib(script, conf_dir=missing_conf)
        self.assertEqual(res_missing_conf.returncode, 0, msg=res_missing_conf.stderr)
        self.assertFalse(missing_conf.exists())
        self.assertFalse(self.flag_path.exists())

        missing_run = self.tmp / "does-not-exist/run"
        res_missing_run = self._run_stdlib(script, run_dir=missing_run)
        self.assertEqual(res_missing_run.returncode, 0, msg=res_missing_run.stderr)
        self.assertFalse(missing_run.exists())
        self.assertFalse(self.dropin_path.exists())

        if os.geteuid() != 0:
            self.conf_dir.chmod(0o555)
            res_ro_conf = self._run_stdlib(script)
            self.assertEqual(res_ro_conf.returncode, 0, msg=res_ro_conf.stderr)
            self.assertFalse(self.dropin_path.exists())
            self.assertFalse(self.flag_path.exists())
            self.conf_dir.chmod(0o755)

            self.run_dir.chmod(0o555)
            res_ro_run = self._run_stdlib(script)
            self.assertEqual(res_ro_run.returncode, 0, msg=res_ro_run.stderr)
            self.assertFalse(self.dropin_path.exists())
            self.assertFalse(self.flag_path.exists())

    def test_inherited_guard_env_does_not_delete_canary_files(self) -> None:
        canary_dropin = self.tmp / "canary.conf"
        canary_flag = self.tmp / "canary.flag"
        canary_dropin.write_text("keep\n", encoding="utf-8")
        canary_flag.write_text("keep\n", encoding="utf-8")
        missing_conf = self.tmp / "does-not-exist/conf.d"
        script = self._build_stdlib_script(
            "canary.sh",
            """
stdlib::load_runners() {
  stdlib::announce_runners_start
  stdlib::announce_runners_end "0"
}
""",
        )
        res = self._run_stdlib(
            script,
            conf_dir=missing_conf,
            extra_env={
                "NEEDRESTART_DROPIN_CREATED": "1",
                "NEEDRESTART_DROPIN_FILE": str(canary_dropin),
                "NEEDRESTART_FLAG_FILE": str(canary_flag),
            },
        )
        self.assertEqual(res.returncode, 0, msg=res.stderr)
        self.assertTrue(canary_dropin.exists())
        self.assertTrue(canary_flag.exists())

    def test_disable_logs_error_when_rm_fails(self) -> None:
        if os.geteuid() == 0:
            self.skipTest("chmod 0o555 does not block unlink for root")
        script = self._build_stdlib_script(
            "rm_fail.sh",
            f"""
stdlib::load_runners() {{
  stdlib::announce_runners_start
  chmod 0555 "{self.conf_dir}"
  stdlib::announce_runners_end "0"
}}
""",
        )
        res = self._run_stdlib(script, quiet=False)
        self.assertEqual(res.returncode, 0, msg=res.stderr)
        self.assertIn(
            f"Failed to remove temporary needrestart drop-in or flag: {self.dropin_path}",
            res.stderr,
        )
        self.assertNotIn("Removed temporary needrestart list-only drop-in:", res.stderr)
        self.assertTrue(self.dropin_path.exists())
        self.assertFalse(self.flag_path.exists())

    def test_standalone_guard_functions_without_stdlib_head(self) -> None:
        res = subprocess.run(
            [
                "/bin/bash",
                "-c",
                f'. "{GUARD_PATH}" && stdlib::enable_needrestart_guard && '
                f'test -f "{self.dropin_path}" && test -f "{self.flag_path}" && '
                "stdlib::disable_needrestart_guard",
            ],
            env={
                "PATH": "/usr/bin:/bin",
                "NEEDRESTART_CONF_DIR": str(self.conf_dir),
                "NEEDRESTART_RUN_DIR": str(self.run_dir),
            },
            text=True,
            capture_output=True,
            check=False,
        )
        self.assertEqual(res.returncode, 0, msg=res.stderr)
        self._assert_no_leftover_files()


if __name__ == "__main__":
    unittest.main()
