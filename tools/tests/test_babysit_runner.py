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

"""Unit tests for tools/cloud-build/babysit runner and core SHA handling."""

import importlib.util
import io
import os
import sys
import types
import unittest
from unittest import mock

REPO_ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), "../.."))
BABYSIT_DIR = os.path.join(REPO_ROOT, "tools/cloud-build/babysit")


def _load_babysit_modules():
    """Load babysit.core and babysit.runner with hermetic stubs for cloudbuild_v1 and requests."""
    class FakeStatus:
        STATUS_UNKNOWN = 0
        QUEUED = 1
        WORKING = 2
        SUCCESS = 3
        FAILURE = 4
        INTERNAL_ERROR = 5
        TIMEOUT = 6
        CANCELLED = 7
        EXPIRED = 8
        PENDING = 9

    class FakeBuild:
        Status = FakeStatus

        def __init__(self, substitutions=None, tags=None):
            self.substitutions = substitutions or {}
            self.tags = tags or []

    class FakeListBuildsRequest:
        def __init__(self, project_id, filter, page_size):
            self.project_id = project_id
            self.filter = filter
            self.page_size = page_size

    fake_cloudbuild_types = types.ModuleType("google.cloud.devtools.cloudbuild_v1.types.cloudbuild")
    fake_cloudbuild_types.Build = FakeBuild
    fake_cloudbuild_types.ApproveBuildRequest = object
    fake_cloudbuild_types.ApprovalResult = object
    fake_cloudbuild_types.RetryBuildRequest = object

    fake_cloudbuild_v1 = types.ModuleType("google.cloud.devtools.cloudbuild_v1")
    fake_cloudbuild_v1.ListBuildsRequest = FakeListBuildsRequest
    fake_cloudbuild_v1.services = types.SimpleNamespace(
        cloud_build=types.SimpleNamespace(CloudBuildClient=lambda: object())
    )
    fake_cloudbuild_v1.types = types.SimpleNamespace(cloudbuild=fake_cloudbuild_types)

    fake_devtools = types.ModuleType("google.cloud.devtools")
    fake_devtools.cloudbuild_v1 = fake_cloudbuild_v1
    fake_cloud = types.ModuleType("google.cloud")
    fake_cloud.devtools = fake_devtools
    fake_google = types.ModuleType("google")
    fake_google.cloud = fake_cloud

    fake_pkg = types.ModuleType("babysit")
    fake_pkg.__path__ = [BABYSIT_DIR]
    fake_requests = types.ModuleType("requests")

    stub_modules = {
        "requests": fake_requests,
        "google": fake_google,
        "google.cloud": fake_cloud,
        "google.cloud.devtools": fake_devtools,
        "google.cloud.devtools.cloudbuild_v1": fake_cloudbuild_v1,
        "google.cloud.devtools.cloudbuild_v1.types": fake_cloudbuild_v1.types,
        "google.cloud.devtools.cloudbuild_v1.types.cloudbuild": fake_cloudbuild_types,
        "babysit": fake_pkg,
    }

    with mock.patch.dict(sys.modules, stub_modules):
        core_spec = importlib.util.spec_from_file_location(
            "babysit.core", os.path.join(BABYSIT_DIR, "core.py")
        )
        core = importlib.util.module_from_spec(core_spec)
        sys.modules["babysit.core"] = core
        core_spec.loader.exec_module(core)

        runner_spec = importlib.util.spec_from_file_location(
            "babysit.runner", os.path.join(BABYSIT_DIR, "runner.py")
        )
        runner = importlib.util.module_from_spec(runner_spec)
        sys.modules["babysit.runner"] = runner
        runner_spec.loader.exec_module(runner)

    return core, runner, FakeBuild


class BabysitShaValidationTest(unittest.TestCase):
    FULL_SHA = "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678"

    def setUp(self) -> None:
        self.core, self.runner, self.FakeBuild = _load_babysit_modules()

    def _pr_meta(self, head_sha: str) -> dict:
        return {
            "title": "Test PR",
            "head": {
                "sha": head_sha,
                "ref": "feature/test",
                "repo": {"full_name": "GoogleCloudPlatform/cluster-toolkit"},
            },
            "base": {
                "ref": "develop",
                "repo": {"full_name": "GoogleCloudPlatform/cluster-toolkit"},
            },
        }

    def test_validate_sha_accepts_valid_hex_and_normalizes_case(self) -> None:
        self.assertEqual(self.runner.validate_sha("A1B2C3D"), "a1b2c3d")
        self.assertEqual(self.runner.validate_sha(self.FULL_SHA.upper()), self.FULL_SHA)

    def test_validate_sha_rejects_invalid_inputs(self) -> None:
        for bad in ["", "abc123", "a" * 41, "zzzzzzz", "a1b2c3d\n", "a1b2c3d ", None, 1234567]:
            with self.subTest(sha=bad):
                with self.assertRaisesRegex(ValueError, "Invalid --sha"):
                    self.runner.validate_sha(bad)

    def test_run_rejects_invalid_pr_head_sha(self) -> None:
        with mock.patch.object(self.runner, "get_pr", return_value=self._pr_meta("not-a-sha")):
            with self.assertRaisesRegex(ValueError, "Invalid PR head SHA"):
                self.runner.run(self.runner.RunnerArgs(pr=123, all=True), object())

    def test_run_from_notebook_forwards_sha(self) -> None:
        fake_nb_ui_mod = types.ModuleType("babysit.notebook_ui")
        fake_nb_ui_mod.NotebookUI = lambda: object()
        with (
            mock.patch.dict(sys.modules, {"babysit.notebook_ui": fake_nb_ui_mod}),
            mock.patch.object(self.runner, "run") as run_mock,
        ):
            self.runner.run_from_notebook(pr=123, all=True, sha=self.FULL_SHA[:10])
        run_mock.assert_called_once()
        self.assertEqual(run_mock.call_args[0][0].sha, self.FULL_SHA[:10])

    def test_babysitter_init_validates_sha(self) -> None:
        with self.assertRaisesRegex(ValueError, "Invalid sha"):
            self.core.Babysitter(
                ui=object(),
                cb=object(),
                project="hpc-toolkit-dev",
                sha="bad OR 1",
                selectors=[lambda _: True],
                concurrency=1,
                retries=1,
            )

    def test_run_uses_pr_head_sha_when_sha_omitted(self) -> None:
        recorded = {}

        class SpyBabysitter:
            def __init__(self, ui, cb, project, sha, selectors, concurrency, retries):
                recorded["sha"] = sha

            def do(self):
                pass

        with (
            mock.patch.object(self.runner, "Babysitter", SpyBabysitter),
            mock.patch.object(self.runner, "get_pr", return_value=self._pr_meta(self.FULL_SHA)),
        ):
            self.runner.run(self.runner.RunnerArgs(pr=123, all=True), object())

        self.assertEqual(recorded["sha"], self.FULL_SHA)

    def test_run_accepts_matching_short_and_full_sha_and_passes_full_sha(self) -> None:
        for provided_sha in [self.FULL_SHA[:7], self.FULL_SHA[:12].upper(), self.FULL_SHA]:
            with self.subTest(sha=provided_sha):
                recorded = {}

                class SpyBabysitter:
                    def __init__(self, ui, cb, project, sha, selectors, concurrency, retries):
                        recorded["sha"] = sha

                    def do(self):
                        pass

                with (
                    mock.patch.object(self.runner, "Babysitter", SpyBabysitter),
                    mock.patch.object(
                        self.runner, "get_pr", return_value=self._pr_meta(self.FULL_SHA)
                    ),
                ):
                    self.runner.run(
                        self.runner.RunnerArgs(pr=123, all=True, sha=provided_sha),
                        object(),
                    )

                self.assertEqual(recorded["sha"], self.FULL_SHA)

    def test_run_rejects_mismatched_sha(self) -> None:
        with mock.patch.object(self.runner, "get_pr", return_value=self._pr_meta(self.FULL_SHA)):
            with self.assertRaisesRegex(ValueError, "does not match requested --sha"):
                self.runner.run(
                    self.runner.RunnerArgs(pr=123, all=True, sha="deadbeef"),
                    object(),
                )

    def test_cli_rejects_invalid_sha_before_github_api_call(self) -> None:
        stderr = io.StringIO()
        with (
            mock.patch.object(sys, "argv", ["run", "--pr", "123", "--all", "--sha", "not-a-sha"]),
            mock.patch.object(sys, "stderr", stderr),
            mock.patch.object(self.runner, "get_pr") as get_pr_mock,
            self.assertRaises(SystemExit) as ctx,
        ):
            self.runner.run_from_cli()

        self.assertEqual(ctx.exception.code, 2)
        self.assertIn("Invalid --sha", stderr.getvalue())
        get_pr_mock.assert_not_called()

    def test_cli_reports_mismatched_sha_via_parser_error(self) -> None:
        stderr = io.StringIO()
        fake_cli_ui_mod = types.ModuleType("babysit.cli_ui")
        fake_cli_ui_mod.CliUI = lambda **_: object()
        with (
            mock.patch.dict(sys.modules, {"babysit.cli_ui": fake_cli_ui_mod}),
            mock.patch.object(sys, "argv", ["run", "--pr", "123", "--all", "--sha", "deadbeef"]),
            mock.patch.object(sys, "stderr", stderr),
            mock.patch.object(self.runner, "get_pr", return_value=self._pr_meta(self.FULL_SHA)),
            self.assertRaises(SystemExit) as ctx,
        ):
            self.runner.run_from_cli()

        self.assertEqual(ctx.exception.code, 2)
        self.assertIn("does not match requested --sha", stderr.getvalue())

    def test_babysitter_get_builds_normalizes_short_sha_and_filters_commit_sha(self) -> None:
        captured_reqs = []
        matching = self.FakeBuild(
            substitutions={"TRIGGER_NAME": "PR-test-a", "COMMIT_SHA": self.FULL_SHA}
        )
        short_commit_sha = self.FakeBuild(
            substitutions={"TRIGGER_NAME": "PR-test-short", "COMMIT_SHA": self.FULL_SHA[:10]}
        )
        too_short_commit_sha = self.FakeBuild(
            substitutions={"TRIGGER_NAME": "PR-test-too-short", "COMMIT_SHA": self.FULL_SHA[:6]}
        )
        colliding_short_sha = self.FakeBuild(
            substitutions={
                "TRIGGER_NAME": "PR-test-b",
                "COMMIT_SHA": self.FULL_SHA[:7] + "0" * 33,
            }
        )
        no_commit_sha = self.FakeBuild(substitutions={"TRIGGER_NAME": "PR-test-c"})

        class FakeCB:
            def list_builds(self, req):
                captured_reqs.append(req)
                return types.SimpleNamespace(
                    builds=[
                        matching,
                        short_commit_sha,
                        too_short_commit_sha,
                        colliding_short_sha,
                        no_commit_sha,
                    ]
                )

        bs = self.core.Babysitter(
            ui=object(),
            cb=FakeCB(),
            project="hpc-toolkit-dev",
            sha=self.FULL_SHA.upper(),
            selectors=[lambda _: True],
            concurrency=1,
            retries=1,
        )
        result = bs._get_builds()

        self.assertEqual(len(captured_reqs), 1)
        self.assertEqual(captured_reqs[0].filter, f"substitutions.SHORT_SHA={self.FULL_SHA[:7]}")
        self.assertEqual(
            [b.substitutions["TRIGGER_NAME"] for b in result],
            ["PR-test-a"],
        )

        # Short pinned SHA still matches builds whose full COMMIT_SHA starts with it,
        # while excluding missing/too-short/non-matching COMMIT_SHA builds.
        bs_short = self.core.Babysitter(
            ui=object(),
            cb=FakeCB(),
            project="hpc-toolkit-dev",
            sha=self.FULL_SHA[:7].upper(),
            selectors=[lambda _: True],
            concurrency=1,
            retries=1,
        )
        result_short = bs_short._get_builds()
        self.assertEqual(
            [b.substitutions["TRIGGER_NAME"] for b in result_short],
            ["PR-test-a", "PR-test-short", "PR-test-b"],
        )


if __name__ == "__main__":
    unittest.main()
