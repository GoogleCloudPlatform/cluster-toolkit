#!/usr/bin/env python3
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

"""Hermetic tests for signal forwarding in tools/python-integration-tests/deployment.py."""

import contextlib
import os
import signal
import stat
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from unittest import mock

PYTHON_TESTS_DIR = os.path.abspath(
    os.path.join(os.path.dirname(__file__), "../python-integration-tests")
)
sys.path.insert(0, PYTHON_TESTS_DIR)

import deployment as deployment_mod  # noqa: E402


def _write_executable(path: str, content: str) -> None:
    with open(path, "w", encoding="utf-8") as fh:
        fh.write(content)
    os.chmod(path, os.stat(path).st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)


def _wait_for_file(path: str, timeout: float = 5.0) -> None:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if os.path.exists(path):
            return
        time.sleep(0.02)
    raise AssertionError(f"Timed out waiting for file: {path}")


class DeploymentSignalForwardingTest(unittest.TestCase):
    def setUp(self):
        self.tmpdir = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmpdir.cleanup)
        self.workspace = self.tmpdir.name
        self.deployment = deployment_mod.Deployment("dummy.yaml")
        self.deployment.workspace = self.workspace

    def _run_signal_forwarding_scenario(
        self, sig: signal.Signals, expect_cleanup: bool
    ) -> None:
        lock_file = os.path.join(self.workspace, ".terraform.tfstate.lock.info")
        ready_file = os.path.join(self.workspace, "ready")
        sig_file = os.path.join(self.workspace, "received_signal")
        pid_file = os.path.join(self.workspace, "child.pid")
        cleanup_marker = os.path.join(self.workspace, "cleanup_ran")

        fake_gcluster = os.path.join(self.workspace, "gcluster")
        _write_executable(
            fake_gcluster,
            f"""#!{sys.executable}
import os, signal, sys, time

lock_file = {lock_file!r}
ready_file = {ready_file!r}
sig_file = {sig_file!r}
pid_file = {pid_file!r}

with open(pid_file, "w", encoding="utf-8") as f:
    f.write(str(os.getpid()))
with open(lock_file, "w", encoding="utf-8") as f:
    f.write("locked")

def handle(signum, _frame):
    with open(sig_file, "w", encoding="utf-8") as f:
        f.write(str(signum))
    # Simulate Terraform flushing state and releasing the lock before exiting.
    time.sleep(0.1)
    if os.path.exists(lock_file):
        os.remove(lock_file)
    sys.exit(1)

signal.signal(signal.SIGTERM, handle)
signal.signal(signal.SIGINT, handle)

with open(ready_file, "w", encoding="utf-8") as f:
    f.write("ready")

while True:
    time.sleep(0.5)
""",
        )

        runner_script = f"""
import sys
sys.path.insert(0, {PYTHON_TESTS_DIR!r})
from deployment import Deployment

d = Deployment("dummy.yaml")
d.workspace = {self.workspace!r}
d.deployment_name = "test-depl"
d.create_deployment_directory = lambda: None
try:
    d.deploy()
finally:
    with open({cleanup_marker!r}, "w", encoding="utf-8") as f:
        f.write("ran")
"""
        child_pid = None
        rc = None
        stderr = b""
        try:
            with subprocess.Popen(
                [sys.executable, "-c", runner_script],
                cwd=self.workspace,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
            ) as proc:
                try:
                    _wait_for_file(ready_file)
                    with open(pid_file, encoding="utf-8") as fh:
                        child_pid = int(fh.read().strip())

                    proc.send_signal(sig)
                    _stdout, stderr = proc.communicate(timeout=10)
                    rc = proc.returncode
                finally:
                    if proc.poll() is None:
                        proc.kill()
                        proc.communicate()

            diag = stderr.decode("utf-8", errors="replace")
            if expect_cleanup:
                # Restored default SIGINT handler raises KeyboardInterrupt and runs finally.
                self.assertNotEqual(rc, 0, diag)
                self.assertIn("KeyboardInterrupt", diag)
                self.assertTrue(os.path.exists(cleanup_marker), diag)
            else:
                # Restored default SIGTERM handler is SIG_DFL and exits immediately.
                self.assertEqual(rc, -sig.value, diag)
                self.assertFalse(os.path.exists(cleanup_marker), diag)
            self.assertTrue(os.path.exists(sig_file), f"child gcluster did not receive signal\n{diag}")
            with open(sig_file, encoding="utf-8") as fh:
                self.assertEqual(int(fh.read().strip()), sig.value)
            self.assertFalse(os.path.exists(lock_file), f"lock file was leaked\n{diag}")
            with self.assertRaises(ProcessLookupError):
                os.kill(child_pid, 0)
        finally:
            if child_pid is not None:
                with contextlib.suppress(ProcessLookupError):
                    os.kill(child_pid, signal.SIGKILL)

    def test_forwards_sigterm_and_waits_for_lock_release(self):
        self._run_signal_forwarding_scenario(signal.SIGTERM, expect_cleanup=False)

    def test_forwards_sigint_and_waits_for_lock_release(self):
        self._run_signal_forwarding_scenario(signal.SIGINT, expect_cleanup=True)

    def test_normal_exit_and_nonzero_raises_called_process_error(self):
        self.deployment._run_gcluster([sys.executable, "-c", "import sys; sys.exit(0)"])

        with self.assertRaises(subprocess.CalledProcessError) as ctx:
            self.deployment._run_gcluster([sys.executable, "-c", "import sys; sys.exit(7)"])
        self.assertEqual(ctx.exception.returncode, 7)

    def test_pre_popen_signal_skips_spawn_and_reraises(self):
        installed = {}

        def fake_signal(signum, handler):
            prev = installed.get(signum, signal.SIG_DFL)
            installed[signum] = handler
            # Deliver SIGTERM before subprocess.Popen runs.
            if signum == signal.SIGTERM and callable(handler):
                handler(signal.SIGTERM, None)
            return prev

        with (
            mock.patch.object(deployment_mod.signal, "signal", side_effect=fake_signal),
            mock.patch.object(deployment_mod.subprocess, "Popen") as mock_popen,
            mock.patch.object(deployment_mod.signal, "raise_signal") as mock_raise,
        ):
            with self.assertRaises(subprocess.CalledProcessError) as ctx:
                self.deployment._run_gcluster(["./gcluster", "deploy", "test", "--auto-approve"])

        mock_popen.assert_not_called()
        mock_raise.assert_called_once_with(signal.SIGTERM)
        self.assertEqual(ctx.exception.returncode, -signal.SIGTERM.value)

    def test_signal_during_popen_forwards_once(self):
        handlers = {}

        def fake_signal(signum, handler):
            prev = handlers.get(signum, signal.SIG_DFL)
            handlers[signum] = handler
            return prev

        fake_proc = mock.MagicMock()
        fake_proc.poll.return_value = None
        fake_proc.wait.side_effect = lambda: (setattr(fake_proc.poll, "return_value", 0) or 0)

        def popen_side_effect(*_args, **_kwargs):
            # Deliver SIGTERM before proc is assigned.
            handlers[signal.SIGTERM](signal.SIGTERM, None)
            return fake_proc

        with (
            mock.patch.object(deployment_mod.signal, "signal", side_effect=fake_signal),
            mock.patch.object(deployment_mod.subprocess, "Popen", side_effect=popen_side_effect),
            mock.patch.object(deployment_mod.signal, "raise_signal") as mock_raise,
        ):
            self.deployment._run_gcluster(["./gcluster", "deploy", "test", "--auto-approve"])

        fake_proc.send_signal.assert_called_once_with(signal.SIGTERM)
        mock_raise.assert_called_once_with(signal.SIGTERM)

    def test_process_lookup_error_during_signal_forward_is_ignored(self):
        handlers = {}

        def fake_signal(signum, handler):
            prev = handlers.get(signum, signal.SIG_DFL)
            handlers[signum] = handler
            return prev

        fake_proc = mock.MagicMock()
        fake_proc.poll.return_value = None
        fake_proc.send_signal.side_effect = ProcessLookupError("already exited")

        def wait_side_effect():
            handlers[signal.SIGTERM](signal.SIGTERM, None)
            fake_proc.poll.return_value = 0
            return 0

        fake_proc.wait.side_effect = wait_side_effect

        with (
            mock.patch.object(deployment_mod.signal, "signal", side_effect=fake_signal),
            mock.patch.object(deployment_mod.subprocess, "Popen", return_value=fake_proc),
            mock.patch.object(deployment_mod.signal, "raise_signal") as mock_raise,
        ):
            self.deployment._run_gcluster(["./gcluster", "deploy", "test", "--auto-approve"])

        fake_proc.send_signal.assert_called_once_with(signal.SIGTERM)
        mock_raise.assert_called_once_with(signal.SIGTERM)

    def test_non_raising_restored_handler_still_raises_called_process_error(self):
        handlers = {}

        def fake_signal(signum, handler):
            prev = handlers.get(signum, signal.SIG_DFL)
            handlers[signum] = handler
            return prev

        fake_proc = mock.MagicMock()
        fake_proc.poll.return_value = None

        def wait_side_effect():
            handlers[signal.SIGTERM](signal.SIGTERM, None)
            fake_proc.poll.return_value = 1
            return 1

        fake_proc.wait.side_effect = wait_side_effect

        with (
            mock.patch.object(deployment_mod.signal, "signal", side_effect=fake_signal),
            mock.patch.object(deployment_mod.subprocess, "Popen", return_value=fake_proc),
            mock.patch.object(deployment_mod.signal, "raise_signal") as mock_raise,
        ):
            with self.assertRaises(subprocess.CalledProcessError) as ctx:
                self.deployment._run_gcluster(["./gcluster", "deploy", "test", "--auto-approve"])

        mock_raise.assert_called_once_with(signal.SIGTERM)
        self.assertEqual(ctx.exception.returncode, 1)

    def test_non_main_thread_runs_without_installing_signal_handlers(self):
        errors = []

        def worker():
            try:
                with mock.patch.object(deployment_mod.subprocess, "run") as mock_run:
                    self.deployment._run_gcluster(["./gcluster", "deploy", "test"])
                mock_run.assert_called_once_with(
                    ["./gcluster", "deploy", "test"], check=True, cwd=self.workspace
                )
            except Exception as exc:  # pragma: no cover
                errors.append(exc)

        t = threading.Thread(target=worker)
        t.start()
        t.join(timeout=5)
        self.assertFalse(t.is_alive())
        self.assertEqual(errors, [])


if __name__ == "__main__":
    unittest.main()
