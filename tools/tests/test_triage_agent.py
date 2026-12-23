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

import io
import json
import os
import subprocess
import sys
import unittest
from unittest import mock
import urllib.error

sys.path.insert(
    0, os.path.abspath(os.path.join(os.path.dirname(__file__), "../cloud-build"))
)
import trigger_triage_agent  # noqa: E402
import wait_for_triage_agent  # noqa: E402


def _resp(payload: object, status: int = 200) -> mock.MagicMock:
    r = mock.MagicMock(status=status)
    r.read.return_value = json.dumps(payload).encode("utf-8")
    r.__enter__.return_value = r
    return r


def _http_err(code: int, body: bytes = b"err") -> urllib.error.HTTPError:
    return urllib.error.HTTPError(
        "https://example.invalid", code, "err", {}, io.BytesIO(body)  # type: ignore[arg-type]
    )


class TriggerTriageAgentTest(unittest.TestCase):
    ENV = {
        "TRIAGE_BUILD_ID": "b-123",
        "TRIAGE_PROJECT_NUMBER": "999",
        "TRIAGE_CLOUD_RUN_URL": "https://agent.run.app/",
        "TRIAGE_INVOKER_SA": "invoker@proj.iam.gserviceaccount.com",
    }

    def test_trigger_sends_identity_token_payload_and_prints_timestamp(self) -> None:
        tok = subprocess.CompletedProcess(["gcloud"], 0, stdout="id-tok\n", stderr="")
        stdout = io.StringIO()
        with (
            mock.patch.dict(os.environ, self.ENV, clear=True),
            mock.patch.object(
                trigger_triage_agent.subprocess, "run", return_value=tok
            ) as run_mock,
            mock.patch.object(
                trigger_triage_agent.urllib.request,
                "urlopen",
                return_value=_resp({}, status=202),
            ) as url_mock,
            mock.patch.object(sys, "stdout", stdout),
        ):
            trigger_triage_agent.main()

        self.assertEqual(
            run_mock.call_args[0][0],
            [
                "gcloud",
                "auth",
                "print-identity-token",
                "--impersonate-service-account",
                "invoker@proj.iam.gserviceaccount.com",
                "--audiences",
                "https://agent.run.app/",
            ],
        )
        self.assertEqual(run_mock.call_args.kwargs["timeout"], 30)
        req = url_mock.call_args[0][0]
        self.assertEqual(req.full_url, "https://agent.run.app/trigger")
        self.assertEqual(
            json.loads(req.data.decode("utf-8")),
            {"build_id": "b-123", "project_number": "999"},
        )
        ts = stdout.getvalue().strip()
        self.assertRegex(ts, r"^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$")

    def test_trigger_exits_on_missing_env(self) -> None:
        with (
            mock.patch.dict(os.environ, {}, clear=True),
            self.assertRaises(SystemExit) as ctx,
        ):
            trigger_triage_agent.main()
        self.assertEqual(ctx.exception.code, 1)

    def test_trigger_exits_on_gcloud_timeout(self) -> None:
        with (
            mock.patch.dict(os.environ, self.ENV, clear=True),
            mock.patch.object(
                trigger_triage_agent.subprocess,
                "run",
                side_effect=subprocess.TimeoutExpired(["gcloud"], 30),
            ),
            self.assertRaises(SystemExit) as ctx,
        ):
            trigger_triage_agent.main()
        self.assertEqual(ctx.exception.code, 1)

    def test_trigger_exits_on_non_202(self) -> None:
        tok = subprocess.CompletedProcess(["gcloud"], 0, stdout="id-tok\n", stderr="")
        with (
            mock.patch.dict(os.environ, self.ENV, clear=True),
            mock.patch.object(
                trigger_triage_agent.subprocess, "run", return_value=tok
            ),
            mock.patch.object(
                trigger_triage_agent.urllib.request,
                "urlopen",
                return_value=_resp({"error": "bad"}, status=500),
            ),
            self.assertRaises(SystemExit) as ctx,
        ):
            trigger_triage_agent.main()
        self.assertEqual(ctx.exception.code, 1)


class WaitForTriageAgentTest(unittest.TestCase):
    ENV = {
        "TRIAGE_BUILD_ID": "b-123",
        "TRIAGE_FIRESTORE_URL": "https://firestore.googleapis.com/v1/docs/",
        "TRIAGE_INVOKER_SA": "invoker@proj.iam.gserviceaccount.com",
    }

    def test_disambiguates_transient_failed_and_handles_null_fields(self) -> None:
        tok = subprocess.CompletedProcess(["gcloud"], 0, stdout="acc-tok\n", stderr="")
        responses = [
            _http_err(404),
            _resp({"name": "doc"}),
            _resp({"name": "doc", "fields": None}),
            _resp({"name": "doc", "fields": {"status": None}}),
            _resp({"name": "doc", "fields": {"status": {"stringValue": "failed"}}}),
            _resp(
                {
                    "name": "doc",
                    "fields": {
                        "status": {"stringValue": "completed"},
                        "report": {
                            "mapValue": {
                                "fields": {
                                    "executive_summary": {"stringValue": "Quota hit"}
                                }
                            }
                        },
                    },
                }
            ),
        ]
        stdout = io.StringIO()
        with (
            mock.patch.dict(os.environ, self.ENV, clear=True),
            mock.patch.object(
                wait_for_triage_agent.subprocess, "run", return_value=tok
            ) as run_mock,
            mock.patch.object(
                wait_for_triage_agent.urllib.request, "urlopen", side_effect=responses
            ),
            mock.patch.object(wait_for_triage_agent.time, "sleep"),
            mock.patch.object(sys, "stdout", stdout),
            self.assertRaises(SystemExit) as ctx,
        ):
            wait_for_triage_agent.main()

        self.assertEqual(run_mock.call_args.kwargs["timeout"], 30)
        self.assertEqual(ctx.exception.code, 0)
        self.assertEqual(
            json.loads(stdout.getvalue()),
            {"status": "completed", "executive_summary": "Quota hit"},
        )

    def test_persistent_failed_returns_failed(self) -> None:
        tok = subprocess.CompletedProcess(["gcloud"], 0, stdout="acc-tok\n", stderr="")
        responses = [
            _resp({"name": "doc"}),
            _resp({"name": "doc", "fields": {"status": {"stringValue": "failed"}}}),
            _resp({"name": "doc", "fields": {"status": {"stringValue": "failed"}}}),
        ]
        stdout = io.StringIO()
        with (
            mock.patch.dict(os.environ, self.ENV, clear=True),
            mock.patch.object(
                wait_for_triage_agent.subprocess, "run", return_value=tok
            ),
            mock.patch.object(
                wait_for_triage_agent.urllib.request, "urlopen", side_effect=responses
            ),
            mock.patch.object(wait_for_triage_agent.time, "sleep"),
            mock.patch.object(sys, "stdout", stdout),
            self.assertRaises(SystemExit) as ctx,
        ):
            wait_for_triage_agent.main()

        self.assertEqual(ctx.exception.code, 0)
        self.assertEqual(
            json.loads(stdout.getvalue()),
            {"status": "failed", "executive_summary": ""},
        )

    def test_ignores_stale_doc_from_previous_retry(self) -> None:
        env = dict(self.ENV, TRIAGE_TRIGGERED_AT="2026-12-23T10:20:00Z")
        tok = subprocess.CompletedProcess(["gcloud"], 0, stdout="acc-tok\n", stderr="")
        stale_doc = {
            "name": "doc",
            "updateTime": "2026-12-23T10:05:00.123456Z",
            "fields": {
                "status": {"stringValue": "completed"},
                "report": {
                    "mapValue": {
                        "fields": {
                            "executive_summary": {"stringValue": "Attempt 1 stale"}
                        }
                    }
                },
            },
        }
        fresh_doc = {
            "name": "doc",
            "updateTime": "2026-12-23T10:22:10.000000Z",
            "fields": {
                "status": {"stringValue": "completed"},
                "report": {
                    "mapValue": {
                        "fields": {
                            "executive_summary": {"stringValue": "Attempt 2 fresh"}
                        }
                    }
                },
            },
        }
        responses = [
            _resp(stale_doc),  # ignored during hydration
            _resp(fresh_doc),  # hydrates
            _resp(fresh_doc),  # completes
        ]
        stdout = io.StringIO()
        with (
            mock.patch.dict(os.environ, env, clear=True),
            mock.patch.object(
                wait_for_triage_agent.subprocess, "run", return_value=tok
            ),
            mock.patch.object(
                wait_for_triage_agent.urllib.request, "urlopen", side_effect=responses
            ),
            mock.patch.object(wait_for_triage_agent.time, "sleep"),
            mock.patch.object(sys, "stdout", stdout),
            self.assertRaises(SystemExit) as ctx,
        ):
            wait_for_triage_agent.main()

        self.assertEqual(ctx.exception.code, 0)
        self.assertEqual(
            json.loads(stdout.getvalue()),
            {"status": "completed", "executive_summary": "Attempt 2 fresh"},
        )

    def test_fails_fast_on_400_and_403_and_404_in_poll_loop(self) -> None:
        tok = subprocess.CompletedProcess(["gcloud"], 0, stdout="acc-tok\n", stderr="")
        for code in (400, 403):
            with self.subTest(hydration_code=code):
                stderr = io.StringIO()
                with (
                    mock.patch.dict(os.environ, self.ENV, clear=True),
                    mock.patch.object(
                        wait_for_triage_agent.subprocess, "run", return_value=tok
                    ),
                    mock.patch.object(
                        wait_for_triage_agent.urllib.request,
                        "urlopen",
                        side_effect=_http_err(code, b"bad req"),
                    ),
                    mock.patch.object(wait_for_triage_agent.time, "sleep") as sleep_mock,
                    mock.patch.object(sys, "stderr", stderr),
                    self.assertRaises(SystemExit) as ctx,
                ):
                    wait_for_triage_agent.main()
                self.assertEqual(ctx.exception.code, 1)
                sleep_mock.assert_not_called()
                self.assertIn(f"({code})", stderr.getvalue())

        # 404 after hydration should fail fast in poll loop
        stderr = io.StringIO()
        with (
            mock.patch.dict(os.environ, self.ENV, clear=True),
            mock.patch.object(
                wait_for_triage_agent.subprocess, "run", return_value=tok
            ),
            mock.patch.object(
                wait_for_triage_agent.urllib.request,
                "urlopen",
                side_effect=[_resp({"name": "doc"}), _http_err(404, b"deleted")],
            ),
            mock.patch.object(wait_for_triage_agent.time, "sleep") as sleep_mock,
            mock.patch.object(sys, "stderr", stderr),
            self.assertRaises(SystemExit) as ctx,
        ):
            wait_for_triage_agent.main()
        self.assertEqual(ctx.exception.code, 1)
        sleep_mock.assert_not_called()
        self.assertIn("(404)", stderr.getvalue())

    def test_hydration_timeout_uses_monotonic_clock_and_reports_last_error(self) -> None:
        tok = subprocess.CompletedProcess(["gcloud"], 0, stdout="acc-tok\n", stderr="")
        clock = iter([0.0, 1.0, 2.0, 301.0])
        stderr = io.StringIO()
        with (
            mock.patch.dict(os.environ, self.ENV, clear=True),
            mock.patch.object(
                wait_for_triage_agent.subprocess, "run", return_value=tok
            ),
            mock.patch.object(
                wait_for_triage_agent.urllib.request,
                "urlopen",
                side_effect=_http_err(503, b"unavailable"),
            ),
            mock.patch.object(
                wait_for_triage_agent.time, "monotonic", side_effect=lambda: next(clock)
            ),
            mock.patch.object(wait_for_triage_agent.time, "sleep"),
            mock.patch.object(sys, "stderr", stderr),
            self.assertRaises(SystemExit) as ctx,
        ):
            wait_for_triage_agent.main()

        self.assertEqual(ctx.exception.code, 1)
        self.assertIn("HTTP 503", stderr.getvalue())

    def test_wait_exits_on_gcloud_timeout(self) -> None:
        with (
            mock.patch.dict(os.environ, self.ENV, clear=True),
            mock.patch.object(
                wait_for_triage_agent.subprocess,
                "run",
                side_effect=subprocess.TimeoutExpired(["gcloud"], 30),
            ),
            self.assertRaises(SystemExit) as ctx,
        ):
            wait_for_triage_agent.main()
        self.assertEqual(ctx.exception.code, 1)


if __name__ == "__main__":
    unittest.main()
