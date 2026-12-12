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

"""Unit tests for tools/cloud-build/reap_stale_pr_builds.py.

Run: python3 -m unittest tools/tests/test_reap_stale_pr_builds.py -v
"""

import base64
from datetime import datetime, timedelta, timezone
import io
import json
import os
import stat
import subprocess
import sys
import tempfile
import unittest
from unittest import mock
import urllib.error

sys.path.insert(
    0,
    os.path.abspath(os.path.join(os.path.dirname(__file__), "../cloud-build")),
)
import reap_stale_pr_builds as reaper  # noqa: E402

OLD = "a" * 40
MID = "c" * 40
NEW = "b" * 40

NOW = datetime(2026, 12, 1, 12, 0, 0, tzinfo=timezone.utc)
OLD_TS = (NOW - timedelta(minutes=10)).isoformat().replace("+00:00", "Z")
NEW_TS = (NOW - timedelta(minutes=1)).isoformat().replace("+00:00", "Z")
JUST_UNDER_GRACE_TS = (NOW - timedelta(seconds=119)).isoformat().replace("+00:00", "Z")
AT_GRACE_TS = (NOW - timedelta(seconds=120)).isoformat().replace("+00:00", "Z")
FUTURE_TS = (NOW + timedelta(seconds=60)).isoformat().replace("+00:00", "Z")
# Wall-clock-independent timestamps (>120s in the past) for end-to-end tests using now=None.
PAST_OLD_TS = "2020-01-01T00:00:00Z"
PAST_NEW_TS = "2020-01-01T00:05:00Z"


def _build(build_id, pr, sha, status="WORKING", create_time=OLD_TS):
    b = {
        "id": build_id,
        "status": status,
        "substitutions": {"_PR_NUMBER": pr, "COMMIT_SHA": sha, "TRIGGER_NAME": "PR-test-gke"},
    }
    if create_time is not None:
        b["createTime"] = create_time
    return b


def _http_response(payload):
    resp = mock.MagicMock()
    resp.read.return_value = json.dumps(payload).encode("utf-8")
    resp.__enter__.return_value = resp
    return resp


def _http_error(code, msg):
    return urllib.error.HTTPError("https://api.github.com", code, msg, {}, io.BytesIO(b""))


def _fake_subprocess(builds, git_stdout="", git_rc=0, git_stderr="", recorded=None):
    def run(cmd, **kwargs):
        if recorded is not None:
            recorded.append((list(cmd), kwargs.get("env")))
        if cmd[:3] == ["gcloud", "builds", "list"]:
            return subprocess.CompletedProcess(cmd, 0, stdout=json.dumps(builds), stderr="")
        if cmd[:3] == ["gcloud", "builds", "cancel"]:
            return subprocess.CompletedProcess(cmd, 0, stdout="", stderr="")
        if cmd and cmd[0] == "git" and "ls-remote" in cmd:
            return subprocess.CompletedProcess(cmd, git_rc, stdout=git_stdout, stderr=git_stderr)
        raise AssertionError(f"unexpected command: {cmd}")

    return run


class ValidationAndParsingTest(unittest.TestCase):
    """Input validation, token hygiene, and RFC 3339 parsing."""

    def test_validate_repo_accepts_valid_slugs(self):
        for slug in ("GoogleCloudPlatform/cluster-toolkit", "o/r", "a.b_c-1/d.e_f-2"):
            self.assertEqual(reaper._validate_repo(slug), slug)

    def test_validate_repo_rejects_invalid_slugs(self):
        invalid = [
            "",
            "noslash",
            "a/b/c",
            "./r",
            "../r",
            "o/.",
            "o/..",
            "o/r extra",
            "o/r?x=1",
            "o/r\n",
            None,
        ]
        for bad in invalid:
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                reaper._validate_repo(bad)

    def test_is_valid_sha(self):
        self.assertTrue(reaper._is_valid_sha(OLD))
        self.assertTrue(reaper._is_valid_sha("0123456789abcdef" * 2 + "01234567"))
        for bad in ("", "a" * 39, "a" * 41, OLD.upper(), "g" * 40, "../main", None):
            with self.subTest(bad=bad):
                self.assertFalse(reaper._is_valid_sha(bad))

    def test_github_token_strips_falls_back_and_rejects_newlines(self):
        with mock.patch.dict(os.environ, {"GITHUB_TOKEN": " t0k ", "GH_TOKEN": "other"}, clear=True):
            self.assertEqual(reaper._github_token(), "t0k")

        with mock.patch.dict(os.environ, {"GITHUB_TOKEN": "  \n\t ", "GH_TOKEN": " fb_tok "}, clear=True):
            self.assertEqual(reaper._github_token(), "fb_tok")

        for injected in ("tok\r\nEvil: 1", "tok\nEvil: 1", "tok\rEvil: 1"):
            with (
                mock.patch.dict(os.environ, {"GITHUB_TOKEN": injected}, clear=True),
                mock.patch("sys.stderr", new=io.StringIO()) as err,
            ):
                self.assertEqual(reaper._github_token(), "")
                self.assertIn("WARNING", err.getvalue())

        with mock.patch.dict(os.environ, {}, clear=True):
            self.assertEqual(reaper._github_token(), "")

    def test_parse_rfc3339_valid_formats(self):
        self.assertEqual(
            reaper._parse_rfc3339("2026-12-01T10:00:00Z"),
            datetime(2026, 12, 1, 10, 0, 0, tzinfo=timezone.utc),
        )
        self.assertEqual(
            reaper._parse_rfc3339(" 2026-12-01t10:00:00.12345z "),
            datetime(2026, 12, 1, 10, 0, 0, 123450, tzinfo=timezone.utc),
        )
        self.assertEqual(
            reaper._parse_rfc3339("2026-12-01T10:00:00.123456Z"),
            datetime(2026, 12, 1, 10, 0, 0, 123456, tzinfo=timezone.utc),
        )
        self.assertEqual(
            reaper._parse_rfc3339("2026-12-01T10:00:00.123456789+05:30"),
            datetime(2026, 12, 1, 4, 30, 0, 123456, tzinfo=timezone.utc),
        )
        self.assertEqual(
            reaper._parse_rfc3339("2026-12-01t10:00:00.5-02:00"),
            datetime(2026, 12, 1, 12, 0, 0, 500000, tzinfo=timezone.utc),
        )

    def test_parse_rfc3339_rejects_invalid_inputs(self):
        invalid = [
            None,
            123,
            "",
            "   ",
            "2026-12-01",
            "2026-12-01T10:00:00",
            "2026-12-01 10:00:00Z",
            "2026-02-30T10:00:00Z",
            "2026-12-01T10:00:00+25:00",
            "2026-12-01T10:00:00.1234567890Z",
        ]
        for bad in invalid:
            with self.subTest(bad=bad):
                self.assertIsNone(reaper._parse_rfc3339(bad))


class IdentifyStaleBuildsTest(unittest.TestCase):
    """Pure classification logic."""

    def _never_closed(self, pr):
        self.fail(f"unexpected closed-PR lookup for #{pr}")

    def _never_superseded(self, old_sha, new_sha):
        self.fail(f"unexpected compare lookup for {old_sha}..{new_sha}")

    def test_open_pr_fast_path_cancels_older_builds_after_grace_period(self):
        builds = [
            _build("old-working", "6550", OLD, create_time=OLD_TS),
            _build("old-queued", "6550", OLD, status="QUEUED", create_time=AT_GRACE_TS),
            _build("head", "6550", NEW, create_time=NEW_TS),
        ]
        stale = reaper.identify_stale_builds(
            builds,
            {"6550"},
            self._never_closed,
            {"6550": NEW},
            self._never_superseded,
            now=NOW,
        )
        self.assertEqual([b["id"] for b in stale], ["old-working", "old-queued"])
        self.assertTrue(all(f"superseded by PR #6550 HEAD {NEW[:7]}" in b["stale_reason"] for b in stale))

    def test_grace_period_blocks_fast_and_slow_path_even_with_newer_head_build(self):
        builds = [
            _build("too-new", "6550", OLD, create_time=JUST_UNDER_GRACE_TS),
            _build("no-time", "6550", OLD, create_time=None),
            _build("bad-time", "6550", OLD, create_time="not-a-timestamp"),
            _build("future-time", "6550", OLD, create_time=FUTURE_TS),
            _build("head", "6550", NEW, create_time=NEW_TS),
        ]
        stale = reaper.identify_stale_builds(
            builds,
            {"6550"},
            self._never_closed,
            {"6550": NEW},
            self._never_superseded,
            now=NOW,
        )
        self.assertEqual(stale, [])

    def test_head_sha_comparison_is_case_insensitive(self):
        builds = [_build("head", "1", NEW.upper(), create_time=OLD_TS)]
        stale = reaper.identify_stale_builds(
            builds,
            {"1"},
            self._never_closed,
            {"1": NEW},
            self._never_superseded,
            now=NOW,
        )
        self.assertEqual(stale, [])

    def test_slow_path_runs_when_older_commit_retriggered_after_head_build(self):
        builds = [
            _build("head-earlier", "6550", NEW, create_time=OLD_TS),
            _build("old-retriggered", "6550", OLD, create_time=AT_GRACE_TS),
        ]
        calls = []

        def fake_superseded(old_sha, new_sha):
            calls.append((old_sha, new_sha))
            return True

        stale = reaper.identify_stale_builds(
            builds, {"6550"}, self._never_closed, {"6550": NEW}, fake_superseded, now=NOW
        )
        self.assertEqual(calls, [(OLD, NEW)])
        self.assertEqual([b["id"] for b in stale], ["old-retriggered"])

    def test_slow_path_caches_and_enforces_compare_cap(self):
        builds = [
            _build("pr1-t1", "1", OLD, create_time=OLD_TS),
            _build("pr1-t2", "1", OLD, create_time=OLD_TS),
            _build("pr2-b1", "2", MID, create_time=OLD_TS),
            _build("pr3-b1", "3", "d" * 40, create_time=OLD_TS),
            _build("pr1-t3", "1", OLD, create_time=OLD_TS),
        ]
        calls = []

        def fake_superseded(old_sha, new_sha):
            calls.append((old_sha, new_sha))
            return old_sha == OLD

        with mock.patch("sys.stderr", new=io.StringIO()) as err:
            stale = reaper.identify_stale_builds(
                builds,
                {"1", "2", "3"},
                self._never_closed,
                {"1": NEW, "2": NEW, "3": NEW},
                fake_superseded,
                now=NOW,
                max_compare_calls=2,
            )

        self.assertEqual(calls, [(OLD, NEW), (MID, NEW)])
        self.assertEqual([b["id"] for b in stale], ["pr1-t1", "pr1-t2", "pr1-t3"])
        self.assertIn("reached max compare calls (2)", err.getvalue())

    def test_live_pr_heads_none_skips_open_prs_but_cancels_closed_prs(self):
        builds = [
            _build("open-old", "6550", OLD, create_time=OLD_TS),
            _build("closed-new", "6551", NEW, create_time=NEW_TS),
            _build("closed-old", "6551", OLD, status="QUEUED", create_time=OLD_TS),
        ]
        stale = reaper.identify_stale_builds(
            builds,
            {"6550"},
            lambda pr: pr == "6551",
            None,
            self._never_superseded,
            now=NOW,
        )
        self.assertEqual([b["id"] for b in stale], ["closed-new", "closed-old"])
        self.assertTrue(all("PR #6551 is closed" in b["stale_reason"] for b in stale))

    def test_pr_missing_from_open_list_is_cancelled_only_when_confirmed_closed(self):
        builds = [_build("b1", "6551", NEW), _build("b2", "6551", OLD, status="QUEUED")]
        stale = reaper.identify_stale_builds(
            builds, set(), lambda pr: True, {}, self._never_superseded, now=NOW
        )
        self.assertEqual([b["id"] for b in stale], ["b1", "b2"])
        self.assertTrue(all("closed" in b["stale_reason"] for b in stale))
        self.assertEqual(
            reaper.identify_stale_builds(
                builds, set(), lambda pr: False, {}, self._never_superseded, now=NOW
            ),
            [],
        )

    def test_builds_without_numeric_pr_or_valid_commit_are_ignored(self):
        builds = [
            _build("no-pr", "", OLD),
            _build("zero-pr", "0", OLD),
            _build("bad-pr", "../1", OLD),
            _build("no-sha", "7", ""),
            _build("bad-sha", "7", "not-a-sha"),
        ]
        self.assertEqual(
            reaper.identify_stale_builds(
                builds, {"7"}, self._never_closed, {"7": NEW}, self._never_superseded, now=NOW
            ),
            [],
        )


class GitHubTest(unittest.TestCase):
    """GitHub REST calls."""

    @mock.patch.dict(os.environ, {}, clear=True)
    @mock.patch("urllib.request.urlopen")
    def test_fetch_open_pr_numbers_paginates_and_filters_invalid_numbers(self, mock_urlopen):
        page1 = [{"number": n, "head": {"sha": None}} for n in range(1, 101)]
        page2 = [
            {"number": 101},
            {"number": True},
            {"number": False},
            {"number": 0},
            {"number": -3},
            {"number": "102"},
            "not-a-dict",
        ]
        mock_urlopen.side_effect = [_http_response(page1), _http_response(page2)]

        open_prs = reaper.fetch_open_pr_numbers("o/r")

        self.assertEqual(open_prs, {str(n) for n in range(1, 102)})
        self.assertEqual(
            [c.args[0].full_url for c in mock_urlopen.call_args_list],
            [
                "https://api.github.com/repos/o/r/pulls?state=open&per_page=100&page=1",
                "https://api.github.com/repos/o/r/pulls?state=open&per_page=100&page=2",
            ],
        )
        self.assertIsNone(mock_urlopen.call_args.args[0].get_header("Authorization"))

    @mock.patch.dict(os.environ, {"GITHUB_TOKEN": " t0k "}, clear=True)
    @mock.patch("urllib.request.urlopen")
    def test_fetch_open_pr_numbers_sends_stripped_token(self, mock_urlopen):
        mock_urlopen.return_value = _http_response([])
        self.assertEqual(reaper.fetch_open_pr_numbers("o/r"), set())
        self.assertEqual(mock_urlopen.call_args.args[0].get_header("Authorization"), "Bearer t0k")

    @mock.patch.dict(os.environ, {}, clear=True)
    @mock.patch("urllib.request.urlopen")
    def test_github_errors_fail_safe(self, mock_urlopen):
        for error in (_http_error(403, "rate limit exceeded"), TimeoutError("timed out")):
            mock_urlopen.side_effect = error
            self.assertIsNone(reaper.fetch_open_pr_numbers("o/r"))
            self.assertFalse(reaper.is_pr_closed("o/r", "6550"))
            self.assertIsNone(reaper._fetch_pr_state("o/r", "6550"))

    @mock.patch.dict(os.environ, {}, clear=True)
    @mock.patch("urllib.request.urlopen")
    def test_is_commit_superseded_validates_inputs_before_network(self, mock_urlopen):
        self.assertFalse(reaper.is_commit_superseded("../bad", OLD, NEW))
        self.assertFalse(reaper.is_commit_superseded("o/r", "not-a-sha", NEW))
        self.assertFalse(reaper.is_commit_superseded("o/r", OLD, "../head"))
        mock_urlopen.assert_not_called()

    @mock.patch.dict(os.environ, {}, clear=True)
    @mock.patch("urllib.request.urlopen")
    def test_is_commit_superseded_statuses(self, mock_urlopen):
        mock_urlopen.return_value = _http_response({"status": "ahead"})
        self.assertTrue(reaper.is_commit_superseded("o/r", OLD, NEW))

        for status in ("behind", "identical", "unexpected"):
            with self.subTest(status=status):
                mock_urlopen.return_value = _http_response({"status": status})
                self.assertFalse(reaper.is_commit_superseded("o/r", OLD, NEW))

        mock_urlopen.return_value = _http_response(["not-a-dict"])
        self.assertFalse(reaper.is_commit_superseded("o/r", OLD, NEW))

    @mock.patch.dict(os.environ, {}, clear=True)
    @mock.patch("urllib.request.urlopen")
    def test_is_commit_superseded_diverged_inline_and_truncated(self, mock_urlopen):
        base_commit = {"commit": {"committer": {"date": "2026-12-01T10:00:00Z"}}}
        newer_commit = {"sha": NEW, "commit": {"committer": {"date": "2026-12-01T10:05:00Z"}}}
        equal_commit = {"sha": NEW, "commit": {"committer": {"date": "2026-12-01T10:00:00Z"}}}
        older_commit = {"sha": NEW, "commit": {"committer": {"date": "2026-12-01T09:55:00Z"}}}

        mock_urlopen.return_value = _http_response(
            {"status": "diverged", "base_commit": base_commit, "commits": [newer_commit]}
        )
        self.assertTrue(reaper.is_commit_superseded("o/r", OLD, NEW))
        self.assertEqual(mock_urlopen.call_count, 1)

        for non_newer in (equal_commit, older_commit):
            mock_urlopen.reset_mock()
            mock_urlopen.return_value = _http_response(
                {"status": "diverged", "base_commit": base_commit, "commits": [non_newer]}
            )
            self.assertFalse(reaper.is_commit_superseded("o/r", OLD, NEW))

        mock_urlopen.reset_mock()
        mock_urlopen.side_effect = [
            _http_response({"status": "diverged", "base_commit": base_commit, "commits": []}),
            _http_response(newer_commit),
        ]
        self.assertTrue(reaper.is_commit_superseded("o/r", OLD, NEW))

        mock_urlopen.reset_mock()
        mock_urlopen.side_effect = [
            _http_response(
                {
                    "status": "diverged",
                    "base_commit": base_commit,
                    "commits": [{"sha": MID, "commit": {"committer": {"date": "2026-12-01T10:01:00Z"}}}],
                }
            ),
            _http_response(newer_commit),
        ]
        self.assertTrue(reaper.is_commit_superseded("o/r", OLD, NEW))
        self.assertEqual(
            [c.args[0].full_url for c in mock_urlopen.call_args_list],
            [
                f"https://api.github.com/repos/o/r/compare/{OLD}...{NEW}",
                f"https://api.github.com/repos/o/r/commits/{NEW}",
            ],
        )

    @mock.patch.dict(os.environ, {}, clear=True)
    @mock.patch("urllib.request.urlopen")
    def test_is_commit_superseded_handles_null_fields_and_http_errors(self, mock_urlopen):
        malformed_payloads = [
            {"status": "diverged", "base_commit": None, "commits": []},
            {"status": "diverged", "base_commit": {"commit": None}, "commits": []},
            {
                "status": "diverged",
                "base_commit": {"commit": {"committer": None}},
                "commits": [None],
            },
            {
                "status": "diverged",
                "base_commit": {"commit": {"committer": {"date": "2026-12-01T10:00:00Z"}}},
                "commits": [{"sha": NEW, "commit": None}],
            },
        ]
        for payload in malformed_payloads:
            mock_urlopen.side_effect = [_http_response(payload), _http_response(None)]
            self.assertFalse(reaper.is_commit_superseded("o/r", OLD, NEW))

        for err in (_http_error(404, "not found"), _http_error(422, "unprocessable"), TimeoutError("timeout")):
            mock_urlopen.side_effect = err
            self.assertFalse(reaper.is_commit_superseded("o/r", OLD, NEW))

    @mock.patch.dict(os.environ, {}, clear=True)
    @mock.patch("urllib.request.urlopen")
    def test_session_stops_after_403_or_429_and_counts_commits_fallback(self, mock_urlopen):
        for code in (403, 429):
            with self.subTest(code=code):
                mock_urlopen.reset_mock()
                session = reaper._GitHubSession(max_compare_calls=5)
                mock_urlopen.side_effect = [_http_error(code, "limited")]
                with mock.patch("sys.stderr", new=io.StringIO()) as err:
                    self.assertFalse(reaper.is_pr_closed("o/r", "1", session=session))
                self.assertTrue(session.rate_limited)
                self.assertIn(f"HTTP {code}", err.getvalue())
                # Subsequent calls must be zero-network no-ops.
                self.assertFalse(reaper.is_pr_closed("o/r", "2", session=session))
                self.assertFalse(reaper.is_commit_superseded("o/r", OLD, NEW, session=session))
                self.assertEqual(mock_urlopen.call_count, 1)

        # Cap=2: diverged truncated compare consumes 2 calls (compare + commits), blocking the 3rd.
        mock_urlopen.reset_mock()
        session = reaper._GitHubSession(max_compare_calls=2)
        base_commit = {"commit": {"committer": {"date": "2026-12-01T10:00:00Z"}}}
        newer_commit = {"sha": NEW, "commit": {"committer": {"date": "2026-12-01T10:05:00Z"}}}
        mock_urlopen.side_effect = [
            _http_response({"status": "diverged", "base_commit": base_commit, "commits": []}),
            _http_response(newer_commit),
        ]
        self.assertTrue(reaper.is_commit_superseded("o/r", OLD, NEW, session=session))
        self.assertEqual(session.compare_calls, 2)
        self.assertFalse(reaper.is_commit_superseded("o/r", MID, NEW, session=session))
        self.assertEqual(mock_urlopen.call_count, 2)

        # Cap=1: /compare uses call 1, /commits fallback is blocked and marked non-cacheable.
        mock_urlopen.reset_mock()
        session = reaper._GitHubSession(max_compare_calls=1)
        mock_urlopen.side_effect = [
            _http_response({"status": "diverged", "base_commit": base_commit, "commits": []}),
        ]
        outcome = reaper._check_commit_superseded("o/r", OLD, NEW, session=session)
        self.assertEqual((outcome.superseded, outcome.cacheable), (False, False))
        self.assertEqual(mock_urlopen.call_count, 1)


class CompareCacheTest(unittest.TestCase):
    """Persistent compare cache safety, TTL, LRU, and failure handling."""

    def test_default_compare_cache_dir_uses_uid_under_tempdir(self):
        expected = os.path.join(tempfile.gettempdir(), f"reap-stale-pr-builds-{os.getuid()}")
        self.assertEqual(reaper._default_compare_cache_dir(), expected)

    def test_persists_immutable_decisions_and_isolates_by_repo(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            cache_dir = os.path.join(tmpdir, "cache")
            cache = reaper._CompareCache(cache_dir)
            k1 = reaper._CompareCache.make_key("o/r1", OLD, NEW)
            k2 = reaper._CompareCache.make_key("o/r2", OLD, NEW)
            cache.set(k1, True, now_ts=1000.0)
            cache.set(k2, False, now_ts=1000.0)
            cache.save(now_ts=1000.0)

            reloaded = reaper._CompareCache(cache_dir)
            self.assertIs(reloaded.get(k1, now_ts=9999999.0), True)
            self.assertIs(reloaded.get(k2, now_ts=9999999.0), False)
            st = os.lstat(cache_dir)
            self.assertEqual(stat.S_IMODE(st.st_mode), 0o700)

    def test_404_ttl_expiration(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            cache = reaper._CompareCache(tmpdir, now_ts=1000.0)
            key = reaper._CompareCache.make_key("o/r", OLD, NEW)
            cache.set(key, False, ttl_seconds=reaper.NOT_FOUND_CACHE_TTL_SECONDS, now_ts=1000.0)
            cache.save(now_ts=1000.0)

            reloaded = reaper._CompareCache(tmpdir, now_ts=1000.0)
            self.assertIs(reloaded.get(key, now_ts=1000.0 + 1799.0), False)
            self.assertIsNone(reloaded.get(key, now_ts=1000.0 + 1800.0))

    def test_prunes_expired_entries_before_lru_eviction(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            cache = reaper._CompareCache(tmpdir, now_ts=1000.0)
            expired_key = f"o/r:{0:040x}:{NEW}"
            first_live_key = f"o/r:{1:040x}:{NEW}"
            cache.set(expired_key, False, ttl_seconds=10.0, now_ts=1000.0)
            for i in range(1, reaper.MAX_COMPARE_CACHE_ENTRIES):
                cache.set(f"o/r:{i:040x}:{NEW}", True, now_ts=1000.0)
            # After expired_key expires, inserting a new entry must not evict first_live_key.
            new_key = f"o/r:{9999:040x}:{NEW}"
            cache.set(new_key, False, now_ts=1020.0)
            cache.save(now_ts=1020.0)

            reloaded = reaper._CompareCache(tmpdir, now_ts=1020.0)
            self.assertEqual(len(reloaded._entries), reaper.MAX_COMPARE_CACHE_ENTRIES)
            self.assertIsNone(reloaded.get(expired_key, now_ts=1020.0))
            self.assertIs(reloaded.get(first_live_key, now_ts=1020.0), True)
            self.assertIs(reloaded.get(new_key, now_ts=1020.0), False)

    def test_lru_eviction_caps_entries_at_max(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            cache = reaper._CompareCache(tmpdir)
            for i in range(reaper.MAX_COMPARE_CACHE_ENTRIES):
                cache.set(f"o/r:{i:040x}:{NEW}", True, now_ts=1000.0)
            # Access oldest key (i=0) to promote it, then insert one new entry.
            k0 = f"o/r:{0:040x}:{NEW}"
            k1 = f"o/r:{1:040x}:{NEW}"
            self.assertIs(cache.get(k0, now_ts=1001.0), True)
            cache.set(f"o/r:{9999:040x}:{NEW}", False, now_ts=1002.0)
            cache.save(now_ts=1002.0)

            reloaded = reaper._CompareCache(tmpdir)
            self.assertEqual(len(reloaded._entries), reaper.MAX_COMPARE_CACHE_ENTRIES)
            self.assertIs(reloaded.get(k0, now_ts=1003.0), True)
            self.assertIsNone(reloaded.get(k1, now_ts=1003.0))

    def test_rejects_symlink_and_unsafe_permissions_fail_safely(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            real_dir = os.path.join(tmpdir, "real")
            os.makedirs(real_dir, mode=0o700)
            symlink_dir = os.path.join(tmpdir, "sym")
            os.symlink(real_dir, symlink_dir)

            with mock.patch("sys.stderr", new=io.StringIO()) as err:
                sym_cache = reaper._CompareCache(symlink_dir)
                sym_cache.set("k", True, now_ts=100.0)
                sym_cache.save(now_ts=100.0)
            self.assertIn("WARNING", err.getvalue())
            self.assertFalse(os.path.exists(os.path.join(real_dir, "compare_cache.json")))

            open_dir = os.path.join(tmpdir, "world_writable")
            os.makedirs(open_dir, mode=0o777)
            os.chmod(open_dir, 0o777)
            with mock.patch("sys.stderr", new=io.StringIO()) as err:
                open_cache = reaper._CompareCache(open_dir)
                open_cache.set("k", True, now_ts=100.0)
                open_cache.save(now_ts=100.0)
            self.assertIn("WARNING", err.getvalue())
            self.assertFalse(os.path.exists(os.path.join(open_dir, "compare_cache.json")))

    def test_corrupt_json_fails_safe(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            os.chmod(tmpdir, 0o700)
            cache_file = os.path.join(tmpdir, "compare_cache.json")
            with open(cache_file, "w", encoding="utf-8") as f:
                f.write("{not valid json")
            with mock.patch("sys.stderr", new=io.StringIO()) as err:
                cache = reaper._CompareCache(tmpdir)
            self.assertIn("WARNING", err.getvalue())
            self.assertEqual(len(cache._entries), 0)
            cache.set("k", True, now_ts=100.0)
            cache.save(now_ts=100.0)
            self.assertIs(reaper._CompareCache(tmpdir).get("k", now_ts=101.0), True)


class GitLsRemoteTest(unittest.TestCase):
    """git ls-remote PR head resolution."""

    @mock.patch("subprocess.run")
    def test_empty_or_non_numeric_prs_make_zero_subprocess_calls(self, mock_run):
        self.assertEqual(reaper.fetch_pr_head_refs("o/r", []), {})
        self.assertEqual(reaper.fetch_pr_head_refs("o/r", ["abc", "0", "-1"]), {})
        mock_run.assert_not_called()

    def test_invalid_repo_raises_value_error(self):
        with self.assertRaises(ValueError):
            reaper.fetch_pr_head_refs("../bad", ["1"])

    @mock.patch.dict(
        os.environ,
        {
            "GIT_DIR": "/tmp/evil",
            "GIT_WORK_TREE": "/tmp/evil",
            "GIT_CONFIG_COUNT": "1",
            "GIT_CONFIG_PARAMETERS": "'foo=bar'",
            "GIT_CONFIG_KEY_0": "http.extraheader",
            "GIT_CONFIG_VALUE_0": "evil",
            "GIT_CONFIG_KEY_9": "core.sshCommand",
            "GIT_CONFIG_VALUE_9": "false",
            "KEEP_ME": "1",
        },
        clear=True,
    )
    @mock.patch("subprocess.run")
    def test_sanitizes_env_parses_strict_refs_and_chunks_over_100(self, mock_run):
        prs = [str(n) for n in range(105, 0, -1)] + ["5", "not-a-pr"]
        chunk1_out = f"{NEW.upper()}\trefs/pull/1/head\n{OLD}\trefs/heads/refs/pull/2/head\n"
        chunk2_out = f"{MID}\trefs/pull/105/head\n"
        mock_run.side_effect = [
            subprocess.CompletedProcess([], 0, stdout=chunk1_out, stderr=""),
            subprocess.CompletedProcess([], 0, stdout=chunk2_out, stderr=""),
        ]

        heads = reaper.fetch_pr_head_refs("o/r", prs)

        self.assertEqual(heads, {"1": NEW, "105": MID})
        self.assertEqual(mock_run.call_count, 2)
        cmd1 = mock_run.call_args_list[0].args[0]
        cmd2 = mock_run.call_args_list[1].args[0]
        self.assertEqual(cmd1[:6], ["git", "-c", "protocol.version=2", "ls-remote", "--", "https://github.com/o/r.git"])
        self.assertEqual(len(cmd1[6:]), 100)
        self.assertEqual(cmd1[6], "refs/pull/1/head")
        self.assertEqual(cmd1[-1], "refs/pull/100/head")
        self.assertEqual(cmd2[6:], [f"refs/pull/{n}/head" for n in range(101, 106)])

        env = mock_run.call_args_list[0].kwargs["env"]
        self.assertEqual(env["GIT_TERMINAL_PROMPT"], "0")
        self.assertEqual(env["KEEP_ME"], "1")
        for stripped in (
            "GIT_DIR",
            "GIT_WORK_TREE",
            "GIT_CONFIG_COUNT",
            "GIT_CONFIG_PARAMETERS",
            "GIT_CONFIG_KEY_0",
            "GIT_CONFIG_VALUE_0",
            "GIT_CONFIG_KEY_9",
            "GIT_CONFIG_VALUE_9",
        ):
            self.assertNotIn(stripped, env)

    @mock.patch.dict(os.environ, {"GITHUB_TOKEN": " s3cr3t "}, clear=True)
    @mock.patch("subprocess.run")
    def test_sets_basic_auth_via_env_not_argv(self, mock_run):
        mock_run.return_value = subprocess.CompletedProcess([], 0, stdout=f"{NEW}\trefs/pull/7/head\n", stderr="")
        self.assertEqual(reaper.fetch_pr_head_refs("o/r", ["7"]), {"7": NEW})

        cmd = mock_run.call_args.args[0]
        self.assertNotIn("s3cr3t", " ".join(cmd))
        env = mock_run.call_args.kwargs["env"]
        expected_b64 = base64.b64encode(b"x-access-token:s3cr3t").decode("ascii")
        self.assertEqual(env["GIT_CONFIG_COUNT"], "2")
        self.assertEqual(env["GIT_CONFIG_KEY_0"], "http.https://github.com/.extraheader")
        self.assertEqual(env["GIT_CONFIG_VALUE_0"], "")
        self.assertEqual(env["GIT_CONFIG_KEY_1"], "http.https://github.com/.extraheader")
        self.assertEqual(env["GIT_CONFIG_VALUE_1"], f"Authorization: Basic {expected_b64}")

    @mock.patch.dict(os.environ, {}, clear=True)
    @mock.patch("subprocess.run")
    def test_partial_chunk_failure_returns_none(self, mock_run):
        prs = [str(n) for n in range(1, 102)]
        mock_run.side_effect = [
            subprocess.CompletedProcess([], 0, stdout=f"{NEW}\trefs/pull/1/head\n", stderr=""),
            subprocess.CompletedProcess([], 128, stdout="", stderr="remote failed"),
        ]
        self.assertIsNone(reaper.fetch_pr_head_refs("o/r", prs))

        mock_run.side_effect = [
            subprocess.CompletedProcess([], 0, stdout=f"{NEW}\trefs/pull/1/head\n", stderr=""),
            subprocess.TimeoutExpired(cmd=["git"], timeout=60),
        ]
        self.assertIsNone(reaper.fetch_pr_head_refs("o/r", prs))


class GcloudTest(unittest.TestCase):
    """gcloud subprocess calls."""

    @mock.patch("subprocess.run")
    def test_list_active_pr_builds_lifts_default_limit_and_includes_create_time(self, mock_run):
        mock_run.return_value = subprocess.CompletedProcess([], 0, stdout="[]", stderr="")
        reaper.list_active_pr_builds("p")
        argv = mock_run.call_args.args[0]
        self.assertIn("--ongoing", argv)
        self.assertIn("--limit=unlimited", argv)
        self.assertIn('--filter=substitutions._PR_NUMBER!=""', argv)
        self.assertIn("--format=json(id,status,createTime,substitutions)", argv)

        reaper.list_active_pr_builds("p", target_pr=6550)
        self.assertIn('--filter=substitutions._PR_NUMBER="6550"', mock_run.call_args.args[0])

    @mock.patch("subprocess.run")
    def test_list_active_pr_builds_rejects_non_positive_target_pr(self, mock_run):
        for bad_pr in (0, -1, True, False):
            with self.subTest(bad_pr=bad_pr), self.assertRaises(ValueError):
                reaper.list_active_pr_builds("p", target_pr=bad_pr)
        mock_run.assert_not_called()

    @mock.patch("subprocess.run")
    def test_list_active_pr_builds_handles_timeout_and_invalid_json(self, mock_run):
        mock_run.side_effect = subprocess.TimeoutExpired(cmd=["gcloud"], timeout=60)
        self.assertEqual(reaper.list_active_pr_builds("p"), [])
        mock_run.side_effect = None
        mock_run.return_value = subprocess.CompletedProcess([], 0, stdout="{bad", stderr="")
        self.assertEqual(reaper.list_active_pr_builds("p"), [])

    @mock.patch("subprocess.run")
    def test_cancel_isolates_per_build_failure(self, mock_run):
        def run(cmd, **kwargs):
            rc = 1 if "already-finished" in cmd else 0
            return subprocess.CompletedProcess(cmd, rc, stdout="", stderr="FAILED_PRECONDITION")

        mock_run.side_effect = run
        builds = [
            {**_build("already-finished", "1", OLD), "stale_reason": "superseded"},
            {**_build("still-working", "1", OLD), "stale_reason": "superseded"},
        ]
        self.assertEqual(reaper.cancel_active_builds("p", builds), 1)
        self.assertEqual(mock_run.call_count, 2)


class ReapStalePRBuildsTest(unittest.TestCase):
    """End-to-end flow with gcloud, git, and GitHub mocked."""

    @mock.patch("urllib.request.urlopen")
    @mock.patch("subprocess.run")
    def test_invalid_repo_rejected_before_any_calls(self, mock_run, mock_urlopen):
        with self.assertRaises(ValueError):
            reaper.reap_stale_pr_builds("p", "../bad", compare_cache_dir=None)
        mock_run.assert_not_called()
        mock_urlopen.assert_not_called()

    @mock.patch.dict(os.environ, {}, clear=True)
    @mock.patch("urllib.request.urlopen")
    @mock.patch("subprocess.run")
    def test_stale_rest_head_sha_does_not_cancel_live_head_build(self, mock_run, mock_urlopen):
        recorded = []
        mock_run.side_effect = _fake_subprocess(
            [
                _build("pr1-old", "1", OLD, create_time=PAST_OLD_TS),
                _build("pr1-live-head", "1", NEW, create_time=PAST_OLD_TS),
                _build("pr2-old", "2", OLD, create_time=PAST_OLD_TS),
            ],
            git_stdout=f"{NEW}\trefs/pull/1/head\n{NEW}\trefs/pull/2/head\n",
            recorded=recorded,
        )
        # /pulls?state=open returns stale head.sha=OLD for PR #1, while live git ls-remote returns NEW.
        mock_urlopen.side_effect = [
            _http_response([{"number": 1, "head": {"sha": OLD}}, {"number": 2, "head": {"sha": OLD}}]),
            _http_response({"status": "ahead"}),
        ]

        self.assertEqual(reaper.reap_stale_pr_builds("p", "o/r", compare_cache_dir=None), 2)
        cancelled = [cmd[3] for cmd, _ in recorded if cmd[:3] == ["gcloud", "builds", "cancel"]]
        self.assertEqual(cancelled, ["pr1-old", "pr2-old"])
        self.assertEqual(
            [c.args[0].full_url for c in mock_urlopen.call_args_list],
            [
                "https://api.github.com/repos/o/r/pulls?state=open&per_page=100&page=1",
                f"https://api.github.com/repos/o/r/compare/{OLD}...{NEW}",
            ],
        )

    @mock.patch.dict(os.environ, {}, clear=True)
    @mock.patch("urllib.request.urlopen")
    @mock.patch("subprocess.run")
    def test_target_pr_open_skips_open_list_pagination(self, mock_run, mock_urlopen):
        recorded = []
        mock_run.side_effect = _fake_subprocess(
            [
                _build("pr7-old", "7", OLD, create_time=PAST_OLD_TS),
                _build("pr7-head", "7", NEW, create_time=PAST_NEW_TS),
            ],
            git_stdout=f"{NEW}\trefs/pull/7/head\n",
            recorded=recorded,
        )
        mock_urlopen.return_value = _http_response({"state": "open"})

        self.assertEqual(reaper.reap_stale_pr_builds("p", "o/r", target_pr=7, compare_cache_dir=None), 1)
        self.assertEqual(
            [c.args[0].full_url for c in mock_urlopen.call_args_list],
            ["https://api.github.com/repos/o/r/pulls/7"],
        )
        cancelled = [cmd[3] for cmd, _ in recorded if cmd[:3] == ["gcloud", "builds", "cancel"]]
        self.assertEqual(cancelled, ["pr7-old"])

    @mock.patch.dict(os.environ, {}, clear=True)
    @mock.patch("urllib.request.urlopen")
    @mock.patch("subprocess.run")
    def test_target_pr_closed_uses_single_rest_call_and_no_git(self, mock_run, mock_urlopen):
        recorded = []
        mock_run.side_effect = _fake_subprocess(
            [_build("pr7-build", "7", OLD, create_time=PAST_OLD_TS)],
            recorded=recorded,
        )
        mock_urlopen.return_value = _http_response({"state": "closed"})

        self.assertEqual(reaper.reap_stale_pr_builds("p", "o/r", target_pr=7, compare_cache_dir=None), 1)
        self.assertEqual(mock_urlopen.call_count, 1)
        self.assertFalse(any(cmd[0] == "git" for cmd, _ in recorded))
        cancelled = [cmd[3] for cmd, _ in recorded if cmd[:3] == ["gcloud", "builds", "cancel"]]
        self.assertEqual(cancelled, ["pr7-build"])

    @mock.patch.dict(os.environ, {}, clear=True)
    @mock.patch("urllib.request.urlopen")
    @mock.patch("subprocess.run")
    def test_target_pr_github_error_cancels_nothing_and_skips_git(self, mock_run, mock_urlopen):
        recorded = []
        mock_run.side_effect = _fake_subprocess(
            [_build("pr7-build", "7", OLD, create_time=PAST_OLD_TS)],
            recorded=recorded,
        )
        mock_urlopen.side_effect = _http_error(403, "rate limit exceeded")
        self.assertEqual(reaper.reap_stale_pr_builds("p", "o/r", target_pr=7, compare_cache_dir=None), 0)
        self.assertEqual([cmd[:3] for cmd, _ in recorded], [["gcloud", "builds", "list"]])

    @mock.patch.dict(os.environ, {}, clear=True)
    @mock.patch("urllib.request.urlopen")
    @mock.patch("subprocess.run")
    def test_no_github_or_git_call_without_active_builds(self, mock_run, mock_urlopen):
        recorded = []
        mock_run.side_effect = _fake_subprocess([], recorded=recorded)
        self.assertEqual(reaper.reap_stale_pr_builds("p", "o/r", compare_cache_dir=None), 0)
        mock_urlopen.assert_not_called()
        self.assertEqual(len(recorded), 1)

    @mock.patch.dict(os.environ, {}, clear=True)
    @mock.patch("urllib.request.urlopen")
    @mock.patch("subprocess.run")
    def test_rate_limited_github_cancels_nothing_and_skips_git(self, mock_run, mock_urlopen):
        recorded = []
        mock_run.side_effect = _fake_subprocess([_build("b", "1", OLD, create_time=PAST_OLD_TS)], recorded=recorded)
        mock_urlopen.side_effect = _http_error(403, "rate limit exceeded")
        self.assertEqual(reaper.reap_stale_pr_builds("p", "o/r", compare_cache_dir=None), 0)
        self.assertEqual([cmd[:3] for cmd, _ in recorded], [["gcloud", "builds", "list"]])

    @mock.patch.dict(os.environ, {}, clear=True)
    @mock.patch("urllib.request.urlopen")
    @mock.patch("subprocess.run")
    def test_git_failure_still_cancels_closed_pr_and_skips_open_pr(self, mock_run, mock_urlopen):
        recorded = []
        mock_run.side_effect = _fake_subprocess(
            [
                _build("open-b", "1", OLD, create_time=PAST_OLD_TS),
                _build("closed-b", "2", OLD, create_time=PAST_OLD_TS),
            ],
            git_rc=128,
            git_stderr="fatal: remote error",
            recorded=recorded,
        )
        mock_urlopen.side_effect = [_http_response([{"number": 1}]), _http_response({"state": "closed"})]

        self.assertEqual(reaper.reap_stale_pr_builds("p", "o/r", compare_cache_dir=None), 1)
        cancelled = [cmd[3] for cmd, _ in recorded if cmd[:3] == ["gcloud", "builds", "cancel"]]
        self.assertEqual(cancelled, ["closed-b"])

    @mock.patch.dict(os.environ, {}, clear=True)
    @mock.patch("urllib.request.urlopen")
    @mock.patch("subprocess.run")
    def test_dry_run_performs_no_mutations(self, mock_run, mock_urlopen):
        with tempfile.TemporaryDirectory() as tmpdir:
            missing_cache_dir = os.path.join(tmpdir, "unused-cache")
            recorded = []
            mock_run.side_effect = _fake_subprocess(
                [_build("b", "1", OLD, create_time=PAST_OLD_TS)], recorded=recorded
            )
            mock_urlopen.side_effect = [_http_response([]), _http_response({"state": "closed"})]
            self.assertEqual(
                reaper.reap_stale_pr_builds(
                    "p", "o/r", dry_run=True, compare_cache_dir=missing_cache_dir
                ),
                1,
            )
            self.assertEqual([cmd[:3] for cmd, _ in recorded], [["gcloud", "builds", "list"]])
            self.assertFalse(os.path.exists(missing_cache_dir))

    @mock.patch.dict(os.environ, {}, clear=True)
    @mock.patch("urllib.request.urlopen")
    @mock.patch("subprocess.run")
    def test_compare_cache_persists_across_runs_without_consuming_budget(self, mock_run, mock_urlopen):
        with tempfile.TemporaryDirectory() as tmpdir:
            cache_dir = os.path.join(tmpdir, "cache")
            builds = [
                _build("b1", "1", OLD, create_time=PAST_OLD_TS),
                _build("b2", "2", MID, create_time=PAST_OLD_TS),
            ]
            git_out = f"{NEW}\trefs/pull/1/head\n{NEW}\trefs/pull/2/head\n"

            # Run 1: populates cache with ahead (PR 1) and behind (PR 2).
            recorded1 = []
            mock_run.side_effect = _fake_subprocess(builds, git_stdout=git_out, recorded=recorded1)
            mock_urlopen.side_effect = [
                _http_response([{"number": 1}, {"number": 2}]),
                _http_response({"status": "ahead"}),
                _http_response({"status": "behind"}),
            ]
            self.assertEqual(
                reaper.reap_stale_pr_builds("p", "o/r", compare_cache_dir=cache_dir), 1
            )
            self.assertEqual([c[0][3] for c in recorded1 if c[0][:3] == ["gcloud", "builds", "cancel"]], ["b1"])

            # Run 2: cached results do not call /compare and do not consume compare budget.
            recorded2 = []
            mock_run.reset_mock()
            mock_urlopen.reset_mock()
            sha3 = "d" * 40
            builds2 = builds + [_build("b3", "3", sha3, create_time=PAST_OLD_TS)]
            git_out2 = git_out + f"{NEW}\trefs/pull/3/head\n"
            mock_run.side_effect = _fake_subprocess(builds2, git_stdout=git_out2, recorded=recorded2)
            mock_urlopen.side_effect = [
                _http_response([{"number": 1}, {"number": 2}, {"number": 3}]),
                _http_response({"status": "ahead"}),
            ]
            with mock.patch.object(reaper, "MAX_COMPARE_CALLS_PER_RUN", 1):
                self.assertEqual(
                    reaper.reap_stale_pr_builds("p", "o/r", compare_cache_dir=cache_dir), 2
                )
            self.assertEqual(
                [c.args[0].full_url for c in mock_urlopen.call_args_list],
                [
                    "https://api.github.com/repos/o/r/pulls?state=open&per_page=100&page=1",
                    f"https://api.github.com/repos/o/r/compare/{sha3}...{NEW}",
                ],
            )
            self.assertEqual(
                [c[0][3] for c in recorded2 if c[0][:3] == ["gcloud", "builds", "cancel"]],
                ["b1", "b3"],
            )

    @mock.patch.dict(os.environ, {}, clear=True)
    @mock.patch("urllib.request.urlopen")
    @mock.patch("subprocess.run")
    def test_compare_cache_404_ttl_and_non_caching_of_transient_errors(self, mock_run, mock_urlopen):
        with tempfile.TemporaryDirectory() as tmpdir:
            cache_dir = os.path.join(tmpdir, "cache")
            builds = [_build("b1", "1", OLD, create_time=PAST_OLD_TS)]
            git_out = f"{NEW}\trefs/pull/1/head\n"

            # Run 1: 404 is cached with 30-min TTL.
            mock_run.side_effect = _fake_subprocess(builds, git_stdout=git_out)
            mock_urlopen.side_effect = [
                _http_response([{"number": 1}]),
                _http_error(404, "not found"),
            ]
            with mock.patch("time.time", return_value=1000.0):
                self.assertEqual(
                    reaper.reap_stale_pr_builds("p", "o/r", compare_cache_dir=cache_dir), 0
                )

            # Run 2 (before TTL): 0 /compare calls.
            mock_urlopen.reset_mock()
            mock_urlopen.side_effect = [_http_response([{"number": 1}])]
            with mock.patch("time.time", return_value=2000.0):
                self.assertEqual(
                    reaper.reap_stale_pr_builds("p", "o/r", compare_cache_dir=cache_dir), 0
                )
            self.assertEqual(mock_urlopen.call_count, 1)

            # Run 3 (after TTL): retries /compare; 500 error is NOT cached.
            mock_urlopen.reset_mock()
            mock_urlopen.side_effect = [
                _http_response([{"number": 1}]),
                _http_error(500, "server error"),
            ]
            with mock.patch("time.time", return_value=2900.0):
                self.assertEqual(
                    reaper.reap_stale_pr_builds("p", "o/r", compare_cache_dir=cache_dir), 0
                )
            self.assertEqual(mock_urlopen.call_count, 2)

            # Run 4: 500 was not cached, so /compare is attempted again and succeeds.
            mock_urlopen.reset_mock()
            mock_urlopen.side_effect = [
                _http_response([{"number": 1}]),
                _http_response({"status": "ahead"}),
            ]
            with mock.patch("time.time", return_value=2905.0):
                self.assertEqual(
                    reaper.reap_stale_pr_builds("p", "o/r", compare_cache_dir=cache_dir), 1
                )

    @mock.patch.dict(os.environ, {}, clear=True)
    @mock.patch("urllib.request.urlopen")
    @mock.patch("subprocess.run")
    def test_dry_run_reads_existing_cache_without_writing_updates(self, mock_run, mock_urlopen):
        with tempfile.TemporaryDirectory() as tmpdir:
            cache_dir = os.path.join(tmpdir, "cache")
            seed = reaper._CompareCache(cache_dir)
            seed.set(reaper._CompareCache.make_key("o/r", OLD, NEW), True, now_ts=1000.0)
            seed.save(now_ts=1000.0)
            cache_file = os.path.join(cache_dir, "compare_cache.json")
            with open(cache_file, encoding="utf-8") as f:
                before = f.read()

            builds = [
                _build("cached-b", "1", OLD, create_time=PAST_OLD_TS),
                _build("uncached-b", "2", MID, create_time=PAST_OLD_TS),
            ]
            git_out = f"{NEW}\trefs/pull/1/head\n{NEW}\trefs/pull/2/head\n"
            mock_run.side_effect = _fake_subprocess(builds, git_stdout=git_out)
            mock_urlopen.side_effect = [
                _http_response([{"number": 1}, {"number": 2}]),
                _http_response({"status": "ahead"}),
            ]
            self.assertEqual(
                reaper.reap_stale_pr_builds("p", "o/r", dry_run=True, compare_cache_dir=cache_dir),
                2,
            )
            with open(cache_file, encoding="utf-8") as f:
                self.assertEqual(f.read(), before)

    @mock.patch.dict(os.environ, {}, clear=True)
    @mock.patch("urllib.request.urlopen")
    @mock.patch("subprocess.run")
    def test_403_and_429_stop_all_rest_calls_but_keep_cached_and_fast_path(self, mock_run, mock_urlopen):
        for code in (403, 429):
            with self.subTest(code=code), tempfile.TemporaryDirectory() as tmpdir:
                cache_dir = os.path.join(tmpdir, "cache")
                seed = reaper._CompareCache(cache_dir)
                sha4 = "d" * 40
                seed.set(reaper._CompareCache.make_key("o/r", sha4, NEW), True, now_ts=1000.0)
                seed.save(now_ts=1000.0)

                builds = [
                    _build("pr1-miss", "1", OLD, create_time=PAST_OLD_TS),
                    _build("pr2-miss", "2", MID, create_time=PAST_OLD_TS),
                    _build("pr3-closed", "3", OLD, create_time=PAST_OLD_TS),
                    _build("pr4-cached", "4", sha4, create_time=PAST_OLD_TS),
                    _build("pr5-old-fast", "5", OLD, create_time=PAST_OLD_TS),
                    _build("pr5-head-fast", "5", NEW, create_time=PAST_NEW_TS),
                ]
                git_out = "\n".join(
                    f"{NEW}\trefs/pull/{n}/head" for n in (1, 2, 4, 5)
                ) + "\n"
                recorded = []
                mock_run.reset_mock()
                mock_urlopen.reset_mock()
                mock_run.side_effect = _fake_subprocess(builds, git_stdout=git_out, recorded=recorded)
                mock_urlopen.side_effect = [
                    _http_response([{"number": n} for n in (1, 2, 4, 5)]),
                    _http_error(code, "rate limited"),
                ]

                self.assertEqual(
                    reaper.reap_stale_pr_builds("p", "o/r", compare_cache_dir=cache_dir), 2
                )
                # Only /pulls?state=open and the single /compare that triggered 403/429 were called.
                self.assertEqual(
                    [c.args[0].full_url for c in mock_urlopen.call_args_list],
                    [
                        "https://api.github.com/repos/o/r/pulls?state=open&per_page=100&page=1",
                        f"https://api.github.com/repos/o/r/compare/{OLD}...{NEW}",
                    ],
                )
                cancelled = [c[0][3] for c in recorded if c[0][:3] == ["gcloud", "builds", "cancel"]]
                self.assertEqual(cancelled, ["pr4-cached", "pr5-old-fast"])
                # Transient rate-limit must not be cached on disk.
                self.assertIsNone(
                    reaper._CompareCache(cache_dir).get(
                        reaper._CompareCache.make_key("o/r", OLD, NEW), now_ts=1001.0
                    )
                )

    @mock.patch.dict(os.environ, {}, clear=True)
    @mock.patch("urllib.request.urlopen")
    @mock.patch("subprocess.run")
    def test_diverged_commits_fallback_caching_and_budget_cap(self, mock_run, mock_urlopen):
        with tempfile.TemporaryDirectory() as tmpdir:
            cache_dir = os.path.join(tmpdir, "cache")
            base_commit = {"commit": {"committer": {"date": "2026-12-01T10:00:00Z"}}}
            newer_commit = {"sha": NEW, "commit": {"committer": {"date": "2026-12-01T10:05:00Z"}}}
            older_commit = {"sha": NEW, "commit": {"committer": {"date": "2026-12-01T09:55:00Z"}}}
            sha3 = "d" * 40
            builds = [
                _build("b1", "1", OLD, create_time=PAST_OLD_TS),
                _build("b2", "2", MID, create_time=PAST_OLD_TS),
                _build("b3", "3", sha3, create_time=PAST_OLD_TS),
            ]
            git_out = f"{NEW}\trefs/pull/1/head\n{NEW}\trefs/pull/2/head\n{NEW}\trefs/pull/3/head\n"
            mock_run.side_effect = _fake_subprocess(builds, git_stdout=git_out)
            # PR 1: diverged truncated -> /compare (1) + /commits (2) -> True (cached).
            # PR 2: budget already 2 -> skipped with 0 REST calls (not cached).
            mock_urlopen.side_effect = [
                _http_response([{"number": 1}, {"number": 2}, {"number": 3}]),
                _http_response({"status": "diverged", "base_commit": base_commit, "commits": []}),
                _http_response(newer_commit),
            ]
            with mock.patch.object(reaper, "MAX_COMPARE_CALLS_PER_RUN", 2):
                self.assertEqual(
                    reaper.reap_stale_pr_builds("p", "o/r", compare_cache_dir=cache_dir), 1
                )
            self.assertEqual(mock_urlopen.call_count, 3)

            # Run 2: PR 1 is a cache hit (0 calls). PR 2 hits /compare (1) + /commits 404 (2, not cached).
            # PR 3 tries /compare -> cap reached.
            mock_urlopen.reset_mock()
            mock_urlopen.side_effect = [
                _http_response([{"number": 1}, {"number": 2}, {"number": 3}]),
                _http_response({"status": "diverged", "base_commit": base_commit, "commits": []}),
                _http_error(404, "commit missing"),
            ]
            with mock.patch.object(reaper, "MAX_COMPARE_CALLS_PER_RUN", 2):
                self.assertEqual(
                    reaper.reap_stale_pr_builds("p", "o/r", compare_cache_dir=cache_dir), 1
                )
            self.assertEqual(mock_urlopen.call_count, 3)
            # Verify /commits 404 was NOT cached on disk.
            reloaded = reaper._CompareCache(cache_dir)
            self.assertIs(reloaded.get(reaper._CompareCache.make_key("o/r", OLD, NEW)), True)
            self.assertIsNone(reloaded.get(reaper._CompareCache.make_key("o/r", MID, NEW)))

            # Run 3: PR 2 retries and gets inline older diverged result -> False (cached permanently).
            mock_urlopen.reset_mock()
            mock_urlopen.side_effect = [
                _http_response([{"number": 1}, {"number": 2}, {"number": 3}]),
                _http_response({"status": "diverged", "base_commit": base_commit, "commits": [older_commit]}),
                _http_response({"status": "ahead"}),
            ]
            with mock.patch.object(reaper, "MAX_COMPARE_CALLS_PER_RUN", 2):
                self.assertEqual(
                    reaper.reap_stale_pr_builds("p", "o/r", compare_cache_dir=cache_dir), 2
                )
            self.assertIs(
                reaper._CompareCache(cache_dir).get(reaper._CompareCache.make_key("o/r", MID, NEW)),
                False,
            )

    @mock.patch.dict(os.environ, {}, clear=True)
    @mock.patch("urllib.request.urlopen")
    @mock.patch("subprocess.run")
    def test_403_in_is_pr_closed_stops_subsequent_rest_calls(self, mock_run, mock_urlopen):
        builds = [
            _build("closed-1", "1", OLD, create_time=PAST_OLD_TS),
            _build("closed-2", "2", OLD, create_time=PAST_OLD_TS),
            _build("open-miss", "3", MID, create_time=PAST_OLD_TS),
            _build("open-fast-old", "4", OLD, create_time=PAST_OLD_TS),
            _build("open-fast-head", "4", NEW, create_time=PAST_NEW_TS),
        ]
        recorded = []
        mock_run.side_effect = _fake_subprocess(
            builds,
            git_stdout=f"{NEW}\trefs/pull/3/head\n{NEW}\trefs/pull/4/head\n",
            recorded=recorded,
        )
        mock_urlopen.side_effect = [
            _http_response([{"number": 3}, {"number": 4}]),
            _http_error(403, "rate limit exceeded"),
        ]
        self.assertEqual(reaper.reap_stale_pr_builds("p", "o/r", compare_cache_dir=None), 1)
        self.assertEqual(
            [c.args[0].full_url for c in mock_urlopen.call_args_list],
            [
                "https://api.github.com/repos/o/r/pulls?state=open&per_page=100&page=1",
                "https://api.github.com/repos/o/r/pulls/1",
            ],
        )
        cancelled = [c[0][3] for c in recorded if c[0][:3] == ["gcloud", "builds", "cancel"]]
        self.assertEqual(cancelled, ["open-fast-old"])

    @mock.patch.dict(os.environ, {}, clear=True)
    @mock.patch("urllib.request.urlopen")
    @mock.patch("subprocess.run")
    def test_uses_default_compare_cache_dir_when_omitted(self, mock_run, mock_urlopen):
        with tempfile.TemporaryDirectory() as tmpdir:
            default_dir = os.path.join(tmpdir, "default-cache")
            mock_run.side_effect = _fake_subprocess(
                [_build("b1", "1", OLD, create_time=PAST_OLD_TS)],
                git_stdout=f"{NEW}\trefs/pull/1/head\n",
            )
            mock_urlopen.side_effect = [_http_response([{"number": 1}]), _http_response({"status": "ahead"})]
            with mock.patch.object(reaper, "_default_compare_cache_dir", return_value=default_dir):
                self.assertEqual(reaper.reap_stale_pr_builds("p", "o/r"), 1)
            self.assertTrue(os.path.exists(os.path.join(default_dir, "compare_cache.json")))

    def test_cli_validation_rejects_bad_repo_and_non_positive_pr(self):
        for bad_args in (
            ["--pr", '6550" OR status="SUCCESS'],
            ["--pr", "0"],
            ["--pr", "-5"],
            ["--repo", "bad"],
            ["--repo", "../evil"],
            ["--repo", "o/."],
        ):
            with (
                self.subTest(bad_args=bad_args),
                mock.patch("sys.stderr", new=io.StringIO()),
                self.assertRaises(SystemExit),
            ):
                reaper.parse_args(bad_args)


if __name__ == "__main__":
    unittest.main()
