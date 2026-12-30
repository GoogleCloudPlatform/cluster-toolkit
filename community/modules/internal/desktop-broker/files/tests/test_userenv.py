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

"""The user's session environment."""

import base64
import json
import os
import re
import stat
import subprocess
from pathlib import Path

import pytest

from desktop_broker.sessions.userenv import UserEnvironment


class _Backend:
    def session_command(self):
        return ["dbus-launch", "startxfce4"]

    def session_environment(self):
        return {"VGL_DISPLAY": "egl0"}


@pytest.fixture
def env(tmp_path):
    return UserEnvironment(tmp_path / "run", tmp_path / "sessions", _Backend())


@pytest.fixture
def xstartup(env):
    return env.xstartup_contents()


def test_runtime_dir_is_traversable(env):
    # Parent of the per-user 0700 directories, so it must stay traversable.
    assert stat.S_IMODE(os.stat(env.runtime_dir).st_mode) == 0o755


def test_per_user_runtime_dir_is_private(env, tmp_path):
    created = env.ensure_runtime_dir(os.getuid(), os.getgid())
    assert stat.S_IMODE(os.stat(created).st_mode) == 0o700
    assert created.parent == env.runtime_dir


def test_xstartup_sources_the_login_profile_non_fatally(xstartup):
    # Without this a login-node desktop has no sbatch and no environment
    # modules: runuser is a non-login invocation and inherits neither. A
    # profile script exiting non-zero must not stop the desktop starting.
    assert ". /etc/profile" in xstartup
    assert "|| true" in xstartup
    assert "[ -r /etc/profile ]" in xstartup


def test_xstartup_exports_backend_environment(xstartup):
    assert "export VGL_DISPLAY=egl0" in xstartup


def test_xstartup_execs_the_session_last(xstartup):
    assert xstartup.rstrip().endswith("exec dbus-launch startxfce4")


def test_xstartup_clears_inherited_session_bus(xstartup):
    assert "unset DBUS_SESSION_BUS_ADDRESS" in xstartup
    assert "unset SESSION_MANAGER" in xstartup


def test_xstartup_quotes_session_arguments(tmp_path):
    class Awkward(_Backend):
        def session_command(self):
            return ["run", "a b; rm -rf /"]

        def session_environment(self):
            return {"K": "v; rm -rf /"}

    contents = UserEnvironment(tmp_path / "run2", tmp_path / "sess2", Awkward()).xstartup_contents()
    # Neither the argv nor the environment may break out of its shell word.
    assert "'a b; rm -rf /'" in contents
    assert "export K='v; rm -rf /'" in contents


def test_run_as_builds_a_runuser_invocation(env, monkeypatch):
    captured = {}

    def fake_run(command, **kwargs):
        captured["command"] = command
        captured["kwargs"] = kwargs
        return object()

    monkeypatch.setattr("desktop_broker.sessions.userenv.subprocess.run", fake_run)
    env.run_as("alice", "/home/alice", ["id"], environment={"X": "1"})

    command = captured["command"]
    assert command[:4] == ["runuser", "-u", "alice", "--"]
    assert "HOME=/home/alice" in command
    assert "USER=alice" in command
    assert "X=1" in command
    assert command[-1] == "id"


@pytest.fixture
def recorded_run_as(env, monkeypatch):
    calls = []

    def fake_run_as(username, home_dir, args, **kwargs):
        calls.append({"args": list(args), **kwargs})

    monkeypatch.setattr(env, "run_as", fake_run_as)
    return calls


def test_per_user_session_dir_is_private_and_separate_from_runtime(env):
    created = env.ensure_session_dir(os.getuid(), os.getgid())
    assert stat.S_IMODE(os.stat(created).st_mode) == 0o700
    assert created.parent == env.session_dir
    # The runtime dir is a noexec tmpfs on Debian; the script cannot live there.
    assert env.session_dir != env.runtime_dir


def test_xstartup_is_written_to_the_node_local_session_dir(env, tmp_path, recorded_run_as):
    user_dir = env.ensure_session_dir(os.getuid(), os.getgid())
    path = env.write_xstartup("alice", "/home/alice", user_dir)
    # Home is usually shared between nodes whose backends differ; the
    # session directory is this node's alone.
    assert path == user_dir / "xstartup"
    (call,) = recorded_run_as
    assert call["input_text"] == env.xstartup_contents()
    assert call["args"][-1] == path.as_posix()
    assert "chmod 0755" in call["args"][2]


def test_ensure_home_writes_no_xstartup_into_home(env, tmp_path, recorded_run_as):
    home = tmp_path / "home" / "alice"
    env.ensure_home("alice", str(home), os.getuid(), os.getgid())
    (call,) = recorded_run_as
    assert "input_text" not in call
    assert call["args"][-1] == (home / ".vnc").as_posix()
    assert not (home / ".vnc" / "xstartup").exists()


_TEMPLATES = Path(__file__).resolve().parent.parent.parent / "templates"


def _render_retry_runner(raw_args):
    runner = "#!/bin/bash\npython3 -c 'import json, sys; print(json.dumps(sys.argv[1:]))' \"$@\"\n"
    args_b64 = base64.b64encode(raw_args.encode()).decode("ascii")
    text = (_TEMPLATES / "retry-mount-runner.sh.tftpl").read_text(encoding="utf-8")
    conds = {'runner_args_b64 != ""': bool(args_b64), "continue_on_err": False}
    text = re.sub(
        r"%\{\s*if\s+(.+?)\s*~\}\n(.*?)(?:%\{\s*else\s*~\}\n(.*?))?%\{\s*endif\s*~\}\n?",
        lambda m: m.group(2) if conds[m.group(1).strip()] else (m.group(3) or ""),
        text,
        flags=re.DOTALL,
    )
    for k, v in (
        ("${runner_content_b64}", base64.b64encode(runner.encode()).decode("ascii")),
        ("${runner_args_b64}", args_b64),
        ("${retry_attempts}", "1"),
        ("${retry_seconds}", "0"),
        ("$${", "${"),
    ):
        text = text.replace(k, v)
    return text


@pytest.mark.parametrize(
    "raw_args, expected",
    [
        ("", []),
        ('"10.0.0.1" "/share" "/mnt/my dir" "nfs" "ro" "" ""', ["10.0.0.1", "/share", "/mnt/my dir", "nfs", "ro", "", ""]),
    ],
)
def test_retry_mount_runner_preserves_quoted_arguments(raw_args, expected):
    res = subprocess.run(["bash", "-s"], input=_render_retry_runner(raw_args), capture_output=True, text=True, check=True)
    assert json.loads(res.stdout.strip()) == expected


def test_retry_mount_runner_passes_metacharacters_literally():
    raw = '"$TEST_VAR" "${TEST_VAR}" "a;b" "x|y"'
    env = {**os.environ, "TEST_VAR": "expanded"}
    res = subprocess.run(
        ["bash", "-s"],
        input=_render_retry_runner(raw),
        capture_output=True,
        text=True,
        env=env,
        check=True,
    )
    assert json.loads(res.stdout.strip()) == ["$TEST_VAR", "${TEST_VAR}", "a;b", "x|y"]


def test_installer_scripts_use_mktemp_dirs():
    for script in sorted((_TEMPLATES / "installers").glob("*.sh")):
        assert subprocess.run(["bash", "-n", str(script)], check=False).returncode == 0
        assert '"/tmp/' not in script.read_text(encoding="utf-8")
