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
import shutil
import subprocess
import tempfile
import unittest

REPO_ROOT = Path(__file__).resolve().parents[1]
STARTUP_FILES_DIR = REPO_ROOT / "modules/scripts/startup-script/files"
SCRIPT_PATH = STARTUP_FILES_DIR / "install_ansible.sh"


def _write_executable(path: Path, content: str) -> None:
    path.write_text(content, encoding="utf-8")
    path.chmod(0o755)


def _available_shells() -> list[str]:
    shells = ["/bin/sh"]
    for candidate in ("/usr/bin/dash", "/bin/dash", "/bin/bash"):
        if Path(candidate).is_file() and candidate not in shells:
            shells.append(candidate)
    return shells


class InstallAnsiblePipRetryTests(unittest.TestCase):
    """Tests POSIX sh pip install retry behavior and end-to-end wiring."""

    def setUp(self) -> None:
        self._tmpdir = tempfile.TemporaryDirectory()
        self.tmp = Path(self._tmpdir.name)
        self.mock_bin = self.tmp / "mock-bin"
        self.mock_bin.mkdir()
        self.sleep_log = self.tmp / "sleep.log"
        self.attempts_file = self.tmp / "attempts"

        _write_executable(
            self.mock_bin / "sleep",
            f'#!/bin/sh\necho "$1" >> "{self.sleep_log}"\n',
        )

    def tearDown(self) -> None:
        self._tmpdir.cleanup()

    def _script_without_main_call(self) -> str:
        text = SCRIPT_PATH.read_text(encoding="utf-8")
        lines = text.splitlines()
        self.assertEqual(lines[-1].strip(), 'main "$@"')
        return "\n".join(lines[:-1]) + "\n"

    def _run_retry_helper(
        self,
        shell: str,
        command_snippet: str,
        *,
        extra_env: dict[str, str] | None = None,
    ) -> subprocess.CompletedProcess[str]:
        if self.sleep_log.exists():
            self.sleep_log.unlink()
        if self.attempts_file.exists():
            self.attempts_file.unlink()

        harness = self.tmp / "harness.sh"
        harness.write_text(
            self._script_without_main_call() + "\n" + command_snippet + "\n",
            encoding="utf-8",
        )
        harness.chmod(0o755)

        env = {"PATH": f"{self.mock_bin}:/usr/bin:/bin"}
        if extra_env:
            env.update(extra_env)

        return subprocess.run(
            [shell, str(harness)],
            env=env,
            text=True,
            capture_output=True,
            timeout=30,
            check=False,
        )

    def _sleep_delays(self) -> list[str]:
        if not self.sleep_log.exists():
            return []
        return self.sleep_log.read_text(encoding="utf-8").splitlines()

    def test_syntax_valid_across_shells(self) -> None:
        for shell in _available_shells():
            with self.subTest(shell=shell):
                res = subprocess.run(
                    [shell, "-n", str(SCRIPT_PATH)],
                    text=True,
                    capture_output=True,
                    timeout=15,
                    check=False,
                )
                self.assertEqual(res.returncode, 0, res.stderr)

    def test_succeeds_on_first_attempt_without_sleeping(self) -> None:
        fake_cmd = self.mock_bin / "fake-pip"
        _write_executable(
            fake_cmd,
            f'#!/bin/sh\necho "$*" >> "{self.attempts_file}"\nexit 0\n',
        )
        for shell in _available_shells():
            with self.subTest(shell=shell):
                res = self._run_retry_helper(
                    shell,
                    f'pip_install_with_retry "{fake_cmd}" --require-hashes -r reqs.txt',
                )
                self.assertEqual(res.returncode, 0, res.stderr)
                self.assertEqual(
                    self.attempts_file.read_text(encoding="utf-8").splitlines(),
                    ["--require-hashes -r reqs.txt"],
                )
                self.assertEqual(self._sleep_delays(), [])

    def test_retries_transient_failure_with_exponential_backoff(self) -> None:
        fake_cmd = self.mock_bin / "fake-pip"
        _write_executable(
            fake_cmd,
            f"""#!/bin/sh
count=0
if [ -f "{self.attempts_file}" ]; then
    count=$(cat "{self.attempts_file}")
fi
count=$((count + 1))
echo "${{count}}" > "{self.attempts_file}"
if [ "${{count}}" -lt 3 ]; then
    echo "ConnectionResetError: [Errno 104] Connection reset by peer" >&2
    exit 2
fi
exit 0
""",
        )
        for shell in _available_shells():
            with self.subTest(shell=shell):
                res = self._run_retry_helper(
                    shell,
                    f'pip_install_with_retry "{fake_cmd}" -m pip install',
                )
                self.assertEqual(res.returncode, 0, res.stderr)
                self.assertEqual(
                    self.attempts_file.read_text(encoding="utf-8").strip(), "3"
                )
                self.assertEqual(self._sleep_delays(), ["5", "10"])
                self.assertIn(
                    "Warning: pip install failed (attempt 1/5, exit code 2); retrying in 5s...",
                    res.stderr,
                )
                self.assertIn(
                    "Warning: pip install failed (attempt 2/5, exit code 2); retrying in 10s...",
                    res.stderr,
                )

    def test_exhausts_retries_and_preserves_exit_code(self) -> None:
        fake_cmd = self.mock_bin / "fake-pip"
        _write_executable(
            fake_cmd,
            f"""#!/bin/sh
count=0
if [ -f "{self.attempts_file}" ]; then
    count=$(cat "{self.attempts_file}")
fi
count=$((count + 1))
echo "${{count}}" > "{self.attempts_file}"
exit 2
""",
        )
        for shell in _available_shells():
            with self.subTest(shell=shell):
                res = self._run_retry_helper(
                    shell,
                    f'pip_install_with_retry "{fake_cmd}" -m pip install',
                )
                self.assertEqual(res.returncode, 2)
                self.assertEqual(
                    self.attempts_file.read_text(encoding="utf-8").strip(), "5"
                )
                self.assertEqual(self._sleep_delays(), ["5", "10", "20", "40"])
                self.assertIn(
                    "Error: pip install failed after 5 attempts (exit code 2)",
                    res.stderr,
                )

    def test_custom_retry_env_overrides(self) -> None:
        fake_cmd = self.mock_bin / "fake-pip"
        _write_executable(
            fake_cmd,
            f"""#!/bin/sh
count=0
if [ -f "{self.attempts_file}" ]; then
    count=$(cat "{self.attempts_file}")
fi
count=$((count + 1))
echo "${{count}}" > "{self.attempts_file}"
exit 1
""",
        )
        res = self._run_retry_helper(
            "/bin/sh",
            f'pip_install_with_retry "{fake_cmd}"',
            extra_env={
                "PIP_INSTALL_MAX_ATTEMPTS": "3",
                "PIP_INSTALL_RETRY_DELAY": "2",
            },
        )
        self.assertEqual(res.returncode, 1)
        self.assertEqual(
            self.attempts_file.read_text(encoding="utf-8").strip(), "3"
        )
        self.assertEqual(self._sleep_delays(), ["2", "4"])

    def test_caps_exponential_backoff_at_60_seconds(self) -> None:
        fake_cmd = self.mock_bin / "fake-pip"
        _write_executable(
            fake_cmd,
            f"""#!/bin/sh
count=0
if [ -f "{self.attempts_file}" ]; then
    count=$(cat "{self.attempts_file}")
fi
count=$((count + 1))
echo "${{count}}" > "{self.attempts_file}"
exit 2
""",
        )
        res = self._run_retry_helper(
            "/bin/sh",
            f'pip_install_with_retry "{fake_cmd}"',
            extra_env={
                "PIP_INSTALL_MAX_ATTEMPTS": "5",
                "PIP_INSTALL_RETRY_DELAY": "20",
            },
        )
        self.assertEqual(res.returncode, 2)
        self.assertEqual(
            self.attempts_file.read_text(encoding="utf-8").strip(), "5"
        )
        self.assertEqual(self._sleep_delays(), ["20", "40", "60", "60"])

    def test_single_attempt_does_not_sleep(self) -> None:
        fake_cmd = self.mock_bin / "fake-pip"
        _write_executable(fake_cmd, "#!/bin/sh\nexit 2\n")
        res = self._run_retry_helper(
            "/bin/sh",
            f'pip_install_with_retry "{fake_cmd}"',
            extra_env={"PIP_INSTALL_MAX_ATTEMPTS": "1"},
        )
        self.assertEqual(res.returncode, 2)
        self.assertEqual(self._sleep_delays(), [])

    def test_preserves_arguments_with_spaces(self) -> None:
        fake_cmd = self.mock_bin / "fake-pip"
        _write_executable(
            fake_cmd,
            f'#!/bin/sh\nfor arg in "$@"; do printf "%s\\n" "$arg" >> "{self.attempts_file}"; done\n',
        )
        res = self._run_retry_helper(
            "/bin/sh",
            f'pip_install_with_retry "{fake_cmd}" -r "/tmp/dir with spaces/reqs.txt"',
        )
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertEqual(
            self.attempts_file.read_text(encoding="utf-8").splitlines(),
            ["-r", "/tmp/dir with spaces/reqs.txt"],
        )

    def _run_sandboxed_main(
        self,
        *,
        build_tools_failures: int,
        ansible_failures: int,
        shell: str = "/bin/sh",
        max_attempts: int = 5,
    ) -> tuple[subprocess.CompletedProcess[str], Path, Path, Path]:
        run_dir = self.tmp / f"e2e-{build_tools_failures}-{ansible_failures}-{Path(shell).name}"
        if run_dir.exists():
            shutil.rmtree(run_dir)
        run_dir.mkdir(parents=True)

        script_dir = run_dir / "scripts"
        script_dir.mkdir()
        (script_dir / "build-tools.txt").write_text("# mock\n", encoding="utf-8")
        (script_dir / "install_ansible_requirements.txt").write_text(
            "# mock\n", encoding="utf-8"
        )

        etc_dir = run_dir / "etc"
        etc_dir.mkdir()
        usr_bin_dir = run_dir / "usr-bin"
        usr_bin_dir.mkdir()
        venv_dir = run_dir / "ghpc-venv"
        pip_log = run_dir / "pip.log"
        build_tools_count = run_dir / "build_tools.count"
        ansible_count = run_dir / "ansible.count"

        mock_python = self.mock_bin / "python3"
        _write_executable(
            mock_python,
            f"""#!/bin/sh
if [ "$1" = "-c" ]; then
    exit 0
fi
if [ "$1" = "-m" ] && [ "$2" = "pip" ] && [ "$3" = "--version" ]; then
    echo "pip 23.2.1 (mock)"
    exit 0
fi
if [ "$1" = "-m" ] && [ "$2" = "venv" ]; then
    target="$3"
    mkdir -p "${{target}}/bin"
    printf 'include-system-site-packages = false\\n' > "${{target}}/pyvenv.cfg"
    cp "{mock_python}" "${{target}}/bin/python3"
    chmod +x "${{target}}/bin/python3"
    cat > "${{target}}/bin/ansible-playbook" <<'EOF'
#!/bin/sh
echo "ansible-playbook [core 2.19.0]"
EOF
    chmod +x "${{target}}/bin/ansible-playbook"
    exit 0
fi
if [ "$1" = "-m" ] && [ "$2" = "pip" ] && [ "$3" = "install" ]; then
    echo "$*" >> "{pip_log}"
    case "$*" in
        *build-tools.txt*)
            c=0
            [ -f "{build_tools_count}" ] && c=$(cat "{build_tools_count}")
            c=$((c + 1))
            echo "$c" > "{build_tools_count}"
            if [ "$c" -le {build_tools_failures} ]; then
                echo "ConnectionResetError: [Errno 104] Connection reset by peer" >&2
                exit 2
            fi
            exit 0
            ;;
        *install_ansible_requirements.txt*)
            c=0
            [ -f "{ansible_count}" ] && c=$(cat "{ansible_count}")
            c=$((c + 1))
            echo "$c" > "{ansible_count}"
            if [ "$c" -le {ansible_failures} ]; then
                echo "ConnectionResetError: [Errno 104] Connection reset by peer" >&2
                exit 2
            fi
            exit 0
            ;;
    esac
fi
echo "Unexpected mock python3 args: $*" >&2
exit 99
""",
        )

        # Redirect only host-global paths so main() can run unprivileged.
        sandboxed_script = script_dir / "install_ansible.sh"
        content = SCRIPT_PATH.read_text(encoding="utf-8")
        content = content.replace("/etc/debian_version", str(run_dir / "no_debian"))
        content = content.replace("/etc/ansible", str(etc_dir / "ansible"))
        content = content.replace('"/usr/bin/${cmd}"', f'"{usr_bin_dir}/${{cmd}}"')
        _write_executable(sandboxed_script, content)

        if self.sleep_log.exists():
            self.sleep_log.unlink()

        res = subprocess.run(
            [shell, str(sandboxed_script), str(venv_dir)],
            env={
                "PATH": f"{self.mock_bin}:/usr/bin:/bin",
                "PIP_INSTALL_MAX_ATTEMPTS": str(max_attempts),
                "PIP_INSTALL_RETRY_DELAY": "1",
            },
            text=True,
            capture_output=True,
            timeout=30,
            check=False,
        )
        return res, pip_log, etc_dir / "ansible/ansible.cfg", usr_bin_dir

    def test_main_retries_both_pip_installs_end_to_end(self) -> None:
        for shell in _available_shells():
            with self.subTest(shell=shell):
                res, pip_log, ansible_cfg, usr_bin_dir = self._run_sandboxed_main(
                    build_tools_failures=1,
                    ansible_failures=2,
                    shell=shell,
                )
                self.assertEqual(res.returncode, 0, res.stderr)
                calls = pip_log.read_text(encoding="utf-8").splitlines()
                self.assertEqual(len(calls), 5)
                self.assertTrue(
                    all("--require-hashes" in call for call in calls), calls
                )
                self.assertEqual(
                    sum("build-tools.txt" in call for call in calls), 2
                )
                self.assertEqual(
                    sum("install_ansible_requirements.txt" in call for call in calls),
                    3,
                )
                self.assertEqual(self._sleep_delays(), ["1", "1", "2"])
                self.assertTrue(ansible_cfg.is_file())
                self.assertTrue((usr_bin_dir / "ansible-playbook").is_symlink())

    def test_main_aborts_if_build_tools_retries_exhausted(self) -> None:
        res, pip_log, ansible_cfg, _ = self._run_sandboxed_main(
            build_tools_failures=3,
            ansible_failures=0,
            max_attempts=3,
        )
        self.assertEqual(res.returncode, 2)
        calls = pip_log.read_text(encoding="utf-8").splitlines()
        self.assertEqual(len(calls), 3)
        self.assertTrue(all("build-tools.txt" in call for call in calls))
        self.assertFalse(ansible_cfg.exists())

    def test_main_aborts_if_ansible_requirements_retries_exhausted(self) -> None:
        res, pip_log, ansible_cfg, _ = self._run_sandboxed_main(
            build_tools_failures=0,
            ansible_failures=3,
            max_attempts=3,
        )
        self.assertEqual(res.returncode, 2)
        calls = pip_log.read_text(encoding="utf-8").splitlines()
        self.assertEqual(len(calls), 4)
        self.assertEqual(sum("build-tools.txt" in call for call in calls), 1)
        self.assertEqual(
            sum("install_ansible_requirements.txt" in call for call in calls), 3
        )
        self.assertFalse(ansible_cfg.exists())


if __name__ == "__main__":
    unittest.main()
