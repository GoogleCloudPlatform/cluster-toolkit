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
import subprocess
import tempfile
import unittest

REPO_ROOT = Path(__file__).resolve().parents[1]
STARTUP_FILES_DIR = REPO_ROOT / "modules/scripts/startup-script/files"
STDLIB_HEAD_PATH = STARTUP_FILES_DIR / "startup-script-stdlib-head.sh"
GUARD_PATH = STARTUP_FILES_DIR / "needrestart_guard.sh"
STDLIB_BODY_PATH = STARTUP_FILES_DIR / "startup-script-stdlib-body.sh"
DROPIN_NAME = "zzz-cluster-toolkit-startup.conf"
EXPECTED_DROPIN_CONTENT = "$nrconf{restart} = 'l';\n"


class NeedrestartGuardTests(unittest.TestCase):
    """Tests startup-scoped needrestart conf.d drop-in creation and cleanup."""

    def setUp(self) -> None:
        self._tmpdir = tempfile.TemporaryDirectory()
        self.tmp = Path(self._tmpdir.name)
        self.conf_dir = self.tmp / "needrestart/conf.d"
        self.conf_dir.mkdir(parents=True)
        self.dropin_path = self.conf_dir / DROPIN_NAME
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
        if self.conf_dir.exists():
            self.conf_dir.chmod(0o755)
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
        extra_env: dict[str, str] | None = None,
    ) -> subprocess.CompletedProcess[str]:
        env = {
            "PATH": f"{self.mock_bin}:/usr/bin:/bin",
            "VARDIR": str(self.vardir),
            "NEEDRESTART_CONF_DIR": str(conf_dir or self.conf_dir),
            "QUIET": "1",
        }
        if extra_env:
            env.update(extra_env)
        return subprocess.run(
            ["/bin/bash", str(script_path)],
            env=env,
            text=True,
            capture_output=True,
            check=False,
        )

    def test_top_level_run_creates_and_removes_dropin(self) -> None:
        observed_file = self.tmp / "observed.conf"
        script = self._build_stdlib_script(
            "outer.sh",
            f"""
stdlib::load_runners() {{
  stdlib::announce_runners_start
  env -i PATH="/usr/bin:/bin" cp "{self.dropin_path}" "{observed_file}"
  stdlib::announce_runners_end "0"
}}
""",
        )
        res = self._run_stdlib(script)
        self.assertEqual(res.returncode, 0, msg=res.stderr)
        self.assertEqual(
            observed_file.read_text(encoding="utf-8"), EXPECTED_DROPIN_CONTENT
        )
        self.assertFalse(self.dropin_path.exists())

    def test_dropin_removed_when_runner_exits_nonzero(self) -> None:
        observed_file = self.tmp / "observed_fail.conf"
        script = self._build_stdlib_script(
            "failing_outer.sh",
            f"""
stdlib::load_runners() {{
  stdlib::announce_runners_start
  cp "{self.dropin_path}" "{observed_file}"
  stdlib::announce_runners_end "2"
  exit 2
}}
""",
        )
        res = self._run_stdlib(script)
        self.assertEqual(res.returncode, 2, msg=res.stderr)
        self.assertEqual(
            observed_file.read_text(encoding="utf-8"), EXPECTED_DROPIN_CONTENT
        )
        self.assertFalse(self.dropin_path.exists())

    def test_nested_stdlib_preserves_outer_dropin_until_outer_exits(self) -> None:
        inner_seen = self.tmp / "inner_seen.conf"
        after_inner_seen = self.tmp / "after_inner_seen.conf"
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
  stdlib::announce_runners_end "0"
}}
""",
        )
        res = self._run_stdlib(outer_script)
        self.assertEqual(res.returncode, 0, msg=res.stderr)
        self.assertEqual(
            inner_seen.read_text(encoding="utf-8"), EXPECTED_DROPIN_CONTENT
        )
        self.assertEqual(
            after_inner_seen.read_text(encoding="utf-8"), EXPECTED_DROPIN_CONTENT
        )
        self.assertFalse(self.dropin_path.exists())

    def test_reclaims_stale_dropin_on_fresh_top_level_boot(self) -> None:
        self.dropin_path.write_text("# stale from interrupted boot\n", encoding="utf-8")
        observed_file = self.tmp / "observed_reclaimed.conf"
        script = self._build_stdlib_script(
            "reclaim.sh",
            f"""
stdlib::load_runners() {{
  stdlib::announce_runners_start
  cp "{self.dropin_path}" "{observed_file}"
  stdlib::announce_runners_end "0"
}}
""",
        )
        res = self._run_stdlib(
            script, extra_env={"NEEDRESTART_DROPIN_CREATED": "1"}
        )
        self.assertEqual(res.returncode, 0, msg=res.stderr)
        self.assertEqual(
            observed_file.read_text(encoding="utf-8"), EXPECTED_DROPIN_CONTENT
        )
        self.assertFalse(self.dropin_path.exists())

    def test_noop_when_conf_dir_missing_or_read_only(self) -> None:
        script = self._build_stdlib_script(
            "noop.sh",
            """
stdlib::load_runners() {
  stdlib::announce_runners_start
  stdlib::announce_runners_end "0"
}
""",
        )
        missing_dir = self.tmp / "does-not-exist/conf.d"
        res_missing = self._run_stdlib(script, conf_dir=missing_dir)
        self.assertEqual(res_missing.returncode, 0, msg=res_missing.stderr)
        self.assertFalse(missing_dir.exists())

        if os.geteuid() != 0:
            self.conf_dir.chmod(0o555)
            res_ro = self._run_stdlib(script)
            self.assertEqual(res_ro.returncode, 0, msg=res_ro.stderr)
            self.assertFalse(self.dropin_path.exists())

    def test_standalone_guard_functions_without_stdlib_head(self) -> None:
        res = subprocess.run(
            [
                "/bin/bash",
                "-c",
                f'. "{GUARD_PATH}" && stdlib::enable_needrestart_guard && '
                f'test -f "{self.dropin_path}" && stdlib::disable_needrestart_guard',
            ],
            env={
                "PATH": "/usr/bin:/bin",
                "NEEDRESTART_CONF_DIR": str(self.conf_dir),
            },
            text=True,
            capture_output=True,
            check=False,
        )
        self.assertEqual(res.returncode, 0, msg=res.stderr)
        self.assertFalse(self.dropin_path.exists())


if __name__ == "__main__":
    unittest.main()
