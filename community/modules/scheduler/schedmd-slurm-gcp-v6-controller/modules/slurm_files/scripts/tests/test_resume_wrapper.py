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

import contextlib
import json
import os
import shutil
import signal
import stat
import subprocess
import sys
import textwrap
import time
from pathlib import Path

import pytest

pytestmark = pytest.mark.skipif(
    sys.platform != "linux" or shutil.which("setsid") is None,
    reason="resume_wrapper.sh requires Linux /dev/fd semantics and setsid",
)

SCRIPTS_DIR = Path(__file__).resolve().parent.parent
WRAPPER_SRC = SCRIPTS_DIR / "resume_wrapper.sh"


def _setup_stub(
    tmp_path: Path, wait_for_ready: bool, dir_name: str = "scripts"
) -> tuple[Path, Path, Path]:
    script_dir = tmp_path / dir_name
    script_dir.mkdir()
    wrapper = script_dir / "resume_wrapper.sh"
    shutil.copy2(WRAPPER_SRC, wrapper)
    wrapper.chmod(0o755)

    ready = tmp_path / "ready"
    out = tmp_path / "out.json"
    stub = script_dir / "resume.py"
    stub.write_text(
        textwrap.dedent(
            f"""\
            #!{sys.executable}
            import json
            import os
            import sys
            import time
            from pathlib import Path

            sys.stderr.write("detached stderr should be discarded\\n")
            sys.stderr.flush()

            ready = Path({str(ready)!r})
            if {wait_for_ready!r}:
                deadline = time.monotonic() + 15.0
                while not ready.exists() and time.monotonic() < deadline:
                    time.sleep(0.02)

            env_val = os.environ.get("SLURM_RESUME_FILE")
            reads = []
            if env_val:
                reads.append(Path(env_val).read_text(encoding="utf-8"))
                reads.append(Path(env_val).read_text(encoding="utf-8"))

            tmp_out = Path({str(out)!r} + ".tmp")
            tmp_out.write_text(
                json.dumps({{
                    "env": env_val,
                    "reads": reads,
                    "args": sys.argv[1:],
                    "pid": os.getpid(),
                    "pgid": os.getpgrp(),
                    "sid": os.getsid(0),
                    "saw_ready": ready.exists(),
                }}),
                encoding="utf-8",
            )
            os.replace(tmp_out, {str(out)!r})
            """
        ),
        encoding="utf-8",
    )
    stub.chmod(0o755)
    return wrapper, ready, out


def _wait_for_json(path: Path, timeout: float = 5.0) -> dict:
    deadline = time.monotonic() + timeout
    while not path.exists() and time.monotonic() < deadline:
        time.sleep(0.02)
    assert path.exists(), f"Timed out waiting for {path}"
    return json.loads(path.read_text(encoding="utf-8"))


def _run_wrapper(
    cmd: list[str], env: dict[str, str]
) -> tuple[int, int, str, str]:
    # Simulate slurmscriptd (start_new_session + killpg on exit) while using
    # PIPE to confirm the detached resume.py does not hold caller pipes open.
    with subprocess.Popen(
        cmd,
        env=env,
        start_new_session=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
    ) as proc:
        try:
            stdout, stderr = proc.communicate(timeout=5)
        finally:
            with contextlib.suppress(ProcessLookupError):
                os.killpg(proc.pid, signal.SIGKILL)
            if proc.returncode is None:
                proc.wait(timeout=5)
        assert proc.returncode is not None
        return proc.pid, proc.returncode, stdout, stderr


def _assert_detached(result: dict, wrapper_pid: int) -> None:
    assert result["pgid"] != wrapper_pid
    assert result["sid"] == result["pid"] == result["pgid"]


def test_resume_file_readable_after_unlink_and_pipe_returns_immediately(tmp_path):
    wrapper, ready, out = _setup_stub(
        tmp_path, wait_for_ready=True, dir_name="scripts with spaces"
    )
    payload = json.dumps({"jobs": [{"job_id": 42, "partition": "debug"}]})
    resume_file = tmp_path / "resume input.json"
    fd = os.open(resume_file, os.O_CREAT | os.O_WRONLY | os.O_EXCL, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as f:
        f.write(payload)
    assert stat.S_IMODE(resume_file.stat().st_mode) == 0o600

    env = dict(os.environ, SLURM_RESUME_FILE=str(resume_file))
    try:
        wrapper_pid, rc, stdout, stderr = _run_wrapper(
            ["bash", str(wrapper), "node 0", "node 1"], env
        )
        assert rc == 0, stderr
        assert stdout == ""
        assert stderr == ""

        # Simulate slurmctld removing the original path right after wrapper exit.
        resume_file.unlink()
        assert not resume_file.exists()
    finally:
        ready.touch()

    result = _wait_for_json(out)
    assert result["env"] == "/dev/fd/3"
    assert result["reads"] == [payload, payload]
    assert result["args"] == ["node 0", "node 1"]
    _assert_detached(result, wrapper_pid)
    assert result["saw_ready"] is True


@pytest.mark.skipif(not hasattr(os, "memfd_create"), reason="memfd_create unavailable")
def test_resume_file_readable_from_memfd_after_parent_closes(tmp_path):
    wrapper, ready, out = _setup_stub(tmp_path, wait_for_ready=True)
    payload = json.dumps({"jobs": [{"job_id": 99}]})
    mfd = os.memfd_create("slurm_resume", os.MFD_CLOEXEC)
    try:
        try:
            os.write(mfd, payload.encode("utf-8"))
            env = dict(os.environ, SLURM_RESUME_FILE=f"/proc/{os.getpid()}/fd/{mfd}")
            wrapper_pid, rc, _, stderr = _run_wrapper(
                ["bash", str(wrapper), "node-a"], env
            )
        finally:
            os.close(mfd)
        assert rc == 0, stderr
    finally:
        ready.touch()

    result = _wait_for_json(out)
    assert result["env"] == "/dev/fd/3"
    assert result["reads"] == [payload, payload]
    assert result["args"] == ["node-a"]
    _assert_detached(result, wrapper_pid)
    assert result["saw_ready"] is True


@pytest.mark.parametrize("args", [[], ["-n", "node 0"], ["--", "-c", "-e"]])
def test_resume_wrapper_forwards_empty_and_flag_args(tmp_path, args):
    wrapper, _, out = _setup_stub(tmp_path, wait_for_ready=False)
    env = {k: v for k, v in os.environ.items() if k != "SLURM_RESUME_FILE"}
    wrapper_pid, rc, _, stderr = _run_wrapper(["bash", str(wrapper), *args], env)
    assert rc == 0, stderr

    result = _wait_for_json(out)
    assert result["args"] == args
    assert result["env"] == ""
    _assert_detached(result, wrapper_pid)


def test_resume_wrapper_fails_when_setsid_missing(tmp_path):
    dirname_bin = shutil.which("dirname")
    bash_bin = shutil.which("bash")
    if dirname_bin is None or bash_bin is None:
        pytest.skip("dirname or bash unavailable")
    min_bin = tmp_path / "bin"
    min_bin.mkdir()
    (min_bin / "dirname").symlink_to(dirname_bin)
    (min_bin / "bash").symlink_to(bash_bin)

    wrapper, _, out = _setup_stub(tmp_path, wait_for_ready=False)
    env = {
        k: v
        for k, v in os.environ.items()
        if k not in ("PATH", "SLURM_RESUME_FILE", "BASH_ENV")
    }
    env["PATH"] = str(min_bin)
    _, rc, _, stderr = _run_wrapper([bash_bin, str(wrapper), "node-0"], env)
    assert rc == 127
    assert "setsid" in stderr
    assert not out.exists()


def test_resume_wrapper_surfaces_setsid_stderr_when_bash_missing_in_path(tmp_path):
    dirname_bin = shutil.which("dirname")
    bash_bin = shutil.which("bash")
    setsid_bin = shutil.which("setsid")
    if dirname_bin is None or bash_bin is None or setsid_bin is None:
        pytest.skip("dirname, bash, or setsid unavailable")
    min_bin = tmp_path / "bin"
    min_bin.mkdir()
    (min_bin / "dirname").symlink_to(dirname_bin)
    (min_bin / "setsid").symlink_to(setsid_bin)

    wrapper, _, out = _setup_stub(tmp_path, wait_for_ready=False)
    env = {
        k: v
        for k, v in os.environ.items()
        if k not in ("PATH", "SLURM_RESUME_FILE", "BASH_ENV")
    }
    env["PATH"] = str(min_bin)
    _, _, _, stderr = _run_wrapper([bash_bin, str(wrapper), "node-0"], env)
    assert "bash" in stderr
    assert not out.exists()


@pytest.mark.parametrize("mode", ["unset", "empty", "missing", "directory", "unreadable"])
def test_resume_file_absent_or_unusable_sets_empty_env(tmp_path, mode):
    if mode == "unreadable" and os.geteuid() == 0:
        pytest.skip("root can read 0o000 files")
    wrapper, _, out = _setup_stub(tmp_path, wait_for_ready=False)
    env = dict(os.environ)
    unreadable: Path | None = None
    if mode == "unset":
        env.pop("SLURM_RESUME_FILE", None)
    elif mode == "empty":
        env["SLURM_RESUME_FILE"] = ""
    elif mode == "missing":
        env["SLURM_RESUME_FILE"] = str(tmp_path / "does not exist.json")
    elif mode == "directory":
        d = tmp_path / "a dir"
        d.mkdir()
        env["SLURM_RESUME_FILE"] = str(d)
    else:
        p = tmp_path / "no-read.json"
        p.write_text("{}", encoding="utf-8")
        p.chmod(0o000)
        unreadable = p
        env["SLURM_RESUME_FILE"] = str(p)

    try:
        _, rc, _, stderr = _run_wrapper(["bash", str(wrapper), "node-0"], env)
    finally:
        if unreadable is not None:
            unreadable.chmod(0o600)
    assert rc == 0, stderr

    result = _wait_for_json(out)
    assert result["env"] == ""
    assert result["reads"] == []
    assert result["args"] == ["node-0"]
