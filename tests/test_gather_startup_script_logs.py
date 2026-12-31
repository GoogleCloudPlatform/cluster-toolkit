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

"""Unit tests for gather_startup_script_logs.yml serial command extraction."""

import ast
from pathlib import Path
import re
import shlex
import unittest
import yaml

REPO_ROOT = Path(__file__).resolve().parents[1]
TASK_FILE = (
    REPO_ROOT
    / "tools/cloud-build/daily-tests/ansible_playbooks/tasks/gather_startup_script_logs.yml"
)


def _load_serial_port_cmd_expr() -> str:
    tasks = yaml.safe_load(TASK_FILE.read_text(encoding="utf-8"))
    for task in tasks:
        if task.get("name") == "Get serial port command":
            return task["ansible.builtin.set_fact"]["serial_port_cmd"]
    raise AssertionError("Task 'Get serial port command' not found")


def _eval_serial_port_cmd(gcluster_stderr: str) -> str:
    """Evaluates the Jinja2 regex filter pipeline from gather_startup_script_logs.yml."""
    expr = _load_serial_port_cmd_expr().strip()
    if not (expr.startswith("{{") and expr.endswith("}}")):
        raise AssertionError(f"Unexpected Jinja2 expression: {expr!r}")
    inner = expr[2:-2].strip()

    # Split pipeline stages at top-level '|' (outside quotes and parentheses).
    stages: list[str] = []
    buf: list[str] = []
    depth = 0
    in_quote: str | None = None
    escaped = False
    for ch in inner:
        if escaped:
            buf.append(ch)
            escaped = False
            continue
        if ch == "\\" and in_quote:
            buf.append(ch)
            escaped = True
            continue
        if in_quote:
            buf.append(ch)
            if ch == in_quote:
                in_quote = None
            continue
        if ch in ("'", '"'):
            in_quote = ch
            buf.append(ch)
        elif ch == "(":
            depth += 1
            buf.append(ch)
        elif ch == ")":
            depth -= 1
            buf.append(ch)
        elif ch == "|" and depth == 0:
            stages.append("".join(buf).strip())
            buf = []
        else:
            buf.append(ch)
    stages.append("".join(buf).strip())

    if stages[0] != "gcluster_stderr":
        raise AssertionError(f"Expected pipeline to start with gcluster_stderr: {stages}")

    value: object = gcluster_stderr
    for stage in stages[1:]:
        if stage.startswith("regex_replace(") and stage.endswith(")"):
            args = ast.literal_eval(f"({stage[len('regex_replace('):-1]},)")
            pattern, replacement = args[0], args[1]
            value = re.sub(pattern, replacement, str(value))
        elif stage.startswith("regex_findall(") and stage.endswith(")"):
            args = ast.literal_eval(f"({stage[len('regex_findall('):-1]},)")
            pattern = args[0]
            value = re.findall(pattern, str(value))
        elif stage == "first":
            matches = list(value)  # type: ignore[arg-type]
            value = matches[0] if matches else None
        elif stage.startswith("default(") and stage.endswith(")"):
            default_val = ast.literal_eval(stage[len("default("):-1])
            if value is None:
                value = default_val
        else:
            raise AssertionError(f"Unsupported Jinja2 stage in test harness: {stage!r}")
    return str(value)


class GatherStartupScriptLogsTests(unittest.TestCase):
    """Tests extracting the gcloud serial-port command from gcluster stderr."""

    def test_timestamped_single_line_stderr_from_base_integration_test(self) -> None:
        # Matches base-integration-test.yml which replaces '\n' with ' '.
        raw_stderr = (
            "2026-12-28T00:02:13Z Error running command '/bin/bash\n"
            "2026-12-28T00:02:13Z ../_modules/embedded/community/modules/scripts/wait-for-startup/scripts/wait-for-startup-status.sh':\n"
            "2026-12-28T00:02:13Z exit status 1. Output: Waiting for startup:\n"
            "2026-12-28T00:02:13Z instance_name='h4d-jbvms-56ad1d-0', zone='asia-southeast1-a',\n"
            "2026-12-28T00:02:13Z project_id='test-project', timeout_seconds='7200'\n"
            "2026-12-28T00:02:13Z startup-script finished with errors, To inspect the startup script output,\n"
            "2026-12-28T00:02:13Z please run:\n"
            "2026-12-28T00:02:13Z gcloud compute instances get-serial-port-output h4d-jbvms-56ad1d-0 --port 1\n"
            "2026-12-28T00:02:13Z --zone asia-southeast1-a --project test-project\n"
            "2026-12-28T00:02:13Z: Error: exit status 1\n"
        )
        cmd = _eval_serial_port_cmd(raw_stderr.replace("\n", " "))
        expected = (
            "gcloud compute instances get-serial-port-output h4d-jbvms-56ad1d-0 "
            "--port 1 --zone asia-southeast1-a --project test-project"
        )
        self.assertEqual(cmd, expected)
        self.assertEqual(shlex.split(cmd)[0], "gcloud")

    def test_timestamped_multiline_stderr_from_slurm_integration_test(self) -> None:
        # Matches slurm-integration-test.yml which passes raw deployment.stderr.
        raw_stderr = (
            "2026-12-28T00:02:13Z startup-script finished with errors, To inspect the startup script output,\n"
            "2026-12-28T00:02:13Z please run:\n"
            "2026-12-28T00:02:13Z gcloud compute instances get-serial-port-output h4d-jbvms-56ad1d-0 --port 1\n"
            "2026-12-28T00:02:13Z --zone asia-southeast1-a --project test-project\n"
        )
        cmd = _eval_serial_port_cmd(raw_stderr)
        expected = (
            "gcloud compute instances get-serial-port-output h4d-jbvms-56ad1d-0 "
            "--port 1 --zone asia-southeast1-a --project test-project"
        )
        self.assertEqual(cmd, expected)

    def test_ansi_colored_and_offset_timestamps(self) -> None:
        raw_stderr = (
            "\x1b[90m2026-12-28T00:02:13.123456+00:00\x1b[0m please run:\n"
            "\x1b[90m2026-12-28T00:02:13.123456-07:00\x1b[0m gcloud compute instances "
            "get-serial-port-output my-vm_0 --port 1\n"
            "\x1b[90m2026-12-28T00:02:13Z\x1b[0m --zone us-central1-a "
            "--project example.com:my-proj\n"
        )
        cmd = _eval_serial_port_cmd(raw_stderr)
        self.assertEqual(
            cmd,
            "gcloud compute instances get-serial-port-output my-vm_0 "
            "--port 1 --zone us-central1-a --project example.com:my-proj",
        )

    def test_plain_unwrapped_and_equals_flag_syntax(self) -> None:
        raw_stderr = (
            "startup-script timed out after 1200 seconds\n"
            "To inspect the startup script output, please run:\n"
            "gcloud compute instances get-serial-port-output test-vm-1 "
            "--port=1 --zone=us-west1-b --project=my-proj\n"
        )
        cmd = _eval_serial_port_cmd(raw_stderr)
        self.assertEqual(
            cmd,
            "gcloud compute instances get-serial-port-output test-vm-1 "
            "--port=1 --zone=us-west1-b --project=my-proj",
        )

    def test_returns_empty_when_no_serial_command_present(self) -> None:
        self.assertEqual(
            _eval_serial_port_cmd("2026-12-28T00:02:13Z Error: QUOTA_EXCEEDED"),
            "",
        )

    def test_does_not_capture_non_gcloud_command_or_shell_metacharacters(self) -> None:
        self.assertEqual(
            _eval_serial_port_cmd("please run: rm -rf / --project foo"),
            "",
        )
        cmd = _eval_serial_port_cmd(
            "please run: gcloud compute instances get-serial-port-output vm-0 "
            "--port 1 --zone us-central1-a --project my-proj; echo extra"
        )
        self.assertEqual(
            cmd,
            "gcloud compute instances get-serial-port-output vm-0 "
            "--port 1 --zone us-central1-a --project my-proj",
        )


if __name__ == "__main__":
    unittest.main()
