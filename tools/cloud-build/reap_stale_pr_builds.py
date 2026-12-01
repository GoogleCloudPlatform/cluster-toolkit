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

"""Cancels QUEUED/WORKING PR Cloud Builds that are superseded or whose PR closed.

Open PR membership comes from GitHub's REST API (`GET /pulls?state=open`, or a
single PR lookup with `--pr`), while live PR head SHAs are resolved directly via
`git ls-remote` on `refs/pull/<n>/head` so cached REST `head.sha` responses
never cancel builds for current commits. Builds younger than the grace period
(`MIN_BUILD_AGE_SECONDS`) are left untouched; older mismatched builds require
either a newer active HEAD build or directionality confirmation from GitHub's
compare API.

Intentional fail-safe trade-off: if a PR is force-pushed backward (for example
`git reset --hard HEAD~1`) or force-pushed with a preserved older committer
timestamp and no newer active Cloud Build for the new HEAD is running, the
reaper skips cancelling the older build rather than risking a false-positive
cancellation.

Unauthenticated GitHub REST requests count against a 60/hour per-IP limit, so
run this every few minutes, or set GITHUB_TOKEN / GH_TOKEN to raise the limit.
"""

from __future__ import annotations

import argparse
import base64
from datetime import datetime, timezone
import json
import os
import re
import subprocess
import sys
from typing import AbstractSet, Callable, Iterable, Mapping, Optional
import urllib.request

DEFAULT_PROJECT = "hpc-toolkit-dev"
DEFAULT_REPO = "GoogleCloudPlatform/cluster-toolkit"
SUBPROCESS_TIMEOUT_SECONDS = 60
GITHUB_TIMEOUT_SECONDS = 10
GITHUB_PAGE_SIZE = 100
MIN_BUILD_AGE_SECONDS = 120
MAX_COMPARE_CALLS_PER_RUN = 10
GIT_LS_REMOTE_CHUNK_SIZE = 100

_REPO_RE = re.compile(r"^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$")
_SHA_RE = re.compile(r"^[0-9a-f]{40}$")
_PR_REF_LINE_RE = re.compile(r"^([0-9a-fA-F]{40})\trefs/pull/(\d+)/head$")
_RFC3339_RE = re.compile(
    r"^(\d{4}-\d{2}-\d{2})[Tt](\d{2}:\d{2}:\d{2})(?:\.(\d{1,9}))?([Zz]|[+-]\d{2}:\d{2})$"
)


def _validate_repo(repo: str) -> str:
    """Validate that repo is a safe owner/name GitHub slug."""
    if not isinstance(repo, str) or not _REPO_RE.fullmatch(repo):
        raise ValueError(f"invalid GitHub repo: {repo!r}")
    owner, name = repo.split("/")
    if owner in (".", "..") or name in (".", ".."):
        raise ValueError(f"invalid GitHub repo: {repo!r}")
    return repo


def _is_valid_sha(sha: str) -> bool:
    """Return True iff sha is a lowercase 40-character hexadecimal git SHA."""
    return isinstance(sha, str) and bool(_SHA_RE.fullmatch(sha))


def _is_positive_int(value: object) -> bool:
    """Return True iff value is a positive int (excluding booleans)."""
    return isinstance(value, int) and not isinstance(value, bool) and value > 0


def _is_numeric_pr(pr: object) -> bool:
    """Return True iff pr is a positive base-10 ASCII PR number string."""
    return isinstance(pr, str) and pr.isascii() and pr.isdigit() and int(pr) > 0


def _github_token() -> str:
    """Return a sanitized GitHub token from GITHUB_TOKEN or GH_TOKEN, or empty string."""
    token = (os.environ.get("GITHUB_TOKEN") or "").strip() or (
        os.environ.get("GH_TOKEN") or ""
    ).strip()
    if "\r" in token or "\n" in token:
        print("WARNING: ignoring GitHub token containing newline characters.", file=sys.stderr)
        return ""
    return token


def _parse_rfc3339(ts: object) -> Optional[datetime]:
    """Parse an RFC 3339 timestamp into a UTC datetime, or None if invalid."""
    if not isinstance(ts, str):
        return None
    match = _RFC3339_RE.fullmatch(ts.strip())
    if not match:
        return None
    date_part, time_part, frac_part, tz_part = match.groups()
    frac_iso = f".{frac_part[:6].ljust(6, '0')}" if frac_part else ""
    tz_iso = "+00:00" if tz_part.upper() == "Z" else tz_part
    normalized = f"{date_part}T{time_part}{frac_iso}{tz_iso}"
    try:
        return datetime.fromisoformat(normalized).astimezone(timezone.utc)
    except ValueError:
        return None


def _github_get(path: str):
    """GET https://api.github.com/<path> and return the decoded JSON payload."""
    headers = {
        "Accept": "application/vnd.github+json",
        "User-Agent": "cluster-toolkit-pr-reaper",
    }
    token = _github_token()
    if token:
        headers["Authorization"] = f"Bearer {token}"
    req = urllib.request.Request(f"https://api.github.com/{path}", headers=headers)
    with urllib.request.urlopen(req, timeout=GITHUB_TIMEOUT_SECONDS) as resp:
        return json.loads(resp.read().decode("utf-8"))


def fetch_open_pr_numbers(repo: str) -> Optional[set[str]]:
    """Return string PR numbers for every open PR, or None if GitHub is unavailable."""
    _validate_repo(repo)
    open_prs: set[str] = set()
    page = 1
    try:
        while True:
            prs = _github_get(
                f"repos/{repo}/pulls?state=open&per_page={GITHUB_PAGE_SIZE}&page={page}"
            )
            if not isinstance(prs, list):
                return None
            for pr in prs:
                if not isinstance(pr, dict):
                    continue
                num = pr.get("number")
                if _is_positive_int(num):
                    open_prs.add(str(num))
            if len(prs) < GITHUB_PAGE_SIZE:
                return open_prs
            page += 1
    except (OSError, ValueError) as exc:  # URLError, HTTPError and timeouts are OSErrors.
        print(f"WARNING: listing open PRs failed ({exc}); skipping this run.", file=sys.stderr)
        return None


def _fetch_pr_state(repo: str, pr_number: str) -> Optional[str]:
    """Return GitHub PR state (e.g. 'open', 'closed'), or None on error."""
    _validate_repo(repo)
    if not _is_numeric_pr(pr_number):
        return None
    try:
        pr = _github_get(f"repos/{repo}/pulls/{pr_number}")
    except (OSError, ValueError) as exc:
        print(f"WARNING: looking up PR #{pr_number} failed ({exc}); skipping it.", file=sys.stderr)
        return None
    if not isinstance(pr, dict):
        return None
    state = pr.get("state")
    return state if isinstance(state, str) else None


def is_pr_closed(repo: str, pr_number: str) -> bool:
    """Return True only if GitHub confirms the PR is closed."""
    return _fetch_pr_state(repo, pr_number) == "closed"


def _sanitized_git_env(token: str) -> dict[str, str]:
    """Build a sanitized environment for git ls-remote without inherited config leaks."""
    env = os.environ.copy()
    for key in list(env):
        if key in (
            "GIT_CONFIG_COUNT",
            "GIT_CONFIG_PARAMETERS",
            "GIT_DIR",
            "GIT_WORK_TREE",
        ) or key.startswith(("GIT_CONFIG_KEY_", "GIT_CONFIG_VALUE_")):
            del env[key]
    env["GIT_TERMINAL_PROMPT"] = "0"
    if token:
        basic = base64.b64encode(f"x-access-token:{token}".encode("utf-8")).decode("ascii")
        env["GIT_CONFIG_COUNT"] = "2"
        env["GIT_CONFIG_KEY_0"] = "http.https://github.com/.extraheader"
        env["GIT_CONFIG_VALUE_0"] = ""
        env["GIT_CONFIG_KEY_1"] = "http.https://github.com/.extraheader"
        env["GIT_CONFIG_VALUE_1"] = f"Authorization: Basic {basic}"
    return env


def fetch_pr_head_refs(repo: str, pr_numbers: Iterable[str]) -> Optional[dict[str, str]]:
    """Resolve live {pr_number: head_sha} via git ls-remote, or None on any chunk failure."""
    _validate_repo(repo)
    unique_prs = sorted({p for p in pr_numbers if _is_numeric_pr(p)}, key=int)
    if not unique_prs:
        return {}

    env = _sanitized_git_env(_github_token())
    remote_url = f"https://github.com/{repo}.git"
    heads: dict[str, str] = {}

    for i in range(0, len(unique_prs), GIT_LS_REMOTE_CHUNK_SIZE):
        chunk = unique_prs[i : i + GIT_LS_REMOTE_CHUNK_SIZE]
        refs = [f"refs/pull/{pr_num}/head" for pr_num in chunk]
        cmd = ["git", "-c", "protocol.version=2", "ls-remote", "--", remote_url, *refs]
        try:
            res = subprocess.run(
                cmd,
                capture_output=True,
                text=True,
                check=False,
                timeout=SUBPROCESS_TIMEOUT_SECONDS,
                env=env,
            )
        except (subprocess.TimeoutExpired, OSError) as exc:
            print(
                f"WARNING: git ls-remote failed to execute ({exc}); skipping superseded checks.",
                file=sys.stderr,
            )
            return None
        if res.returncode != 0:
            print(
                f"WARNING: git ls-remote returned exit {res.returncode}: "
                f"{res.stderr.strip()}; skipping superseded checks.",
                file=sys.stderr,
            )
            return None
        for line in (res.stdout or "").splitlines():
            match = _PR_REF_LINE_RE.fullmatch(line.strip())
            if match:
                sha, pr_num = match.groups()
                heads[pr_num] = sha.lower()
    return heads


def _extract_commit_date(commit_obj: object) -> Optional[datetime]:
    """Extract and parse commit.committer.date from a GitHub commit object."""
    if not isinstance(commit_obj, dict):
        return None
    commit = commit_obj.get("commit")
    if not isinstance(commit, dict):
        return None
    committer = commit.get("committer")
    if not isinstance(committer, dict):
        return None
    return _parse_rfc3339(committer.get("date"))


def _extract_diverged_head_date(repo: str, head_sha: str, commits: object) -> Optional[datetime]:
    """Return committer date for head_sha from compare commits or a direct commit lookup."""
    if (
        isinstance(commits, list)
        and commits
        and isinstance(commits[-1], dict)
        and str(commits[-1].get("sha") or "").strip().lower() == head_sha
    ):
        return _extract_commit_date(commits[-1])
    try:
        commit_data = _github_get(f"repos/{repo}/commits/{head_sha}")
    except (OSError, ValueError) as exc:
        print(
            f"WARNING: fetching commit {head_sha[:7]} failed ({exc}); assuming not superseded.",
            file=sys.stderr,
        )
        return None
    return _extract_commit_date(commit_data)


def is_commit_superseded(repo: str, build_sha: str, head_sha: str) -> bool:
    """Return True only if GitHub compare confirms head_sha is strictly newer than build_sha."""
    try:
        _validate_repo(repo)
    except ValueError:
        return False
    if not isinstance(build_sha, str) or not isinstance(head_sha, str):
        return False
    build_sha = build_sha.strip().lower()
    head_sha = head_sha.strip().lower()
    if not _is_valid_sha(build_sha) or not _is_valid_sha(head_sha):
        return False

    try:
        data = _github_get(f"repos/{repo}/compare/{build_sha}...{head_sha}")
    except (OSError, ValueError) as exc:
        print(
            f"WARNING: comparing {build_sha[:7]}...{head_sha[:7]} failed ({exc}); "
            "assuming not superseded.",
            file=sys.stderr,
        )
        return False
    if not isinstance(data, dict):
        print(
            f"WARNING: unexpected compare payload for {build_sha[:7]}...{head_sha[:7]}; "
            "assuming not superseded.",
            file=sys.stderr,
        )
        return False

    status = data.get("status")
    if status == "ahead":
        return True
    if status in ("behind", "identical"):
        print(
            f"WARNING: PR head {head_sha[:7]} is {status} build commit {build_sha[:7]}; "
            "skipping cancellation.",
            file=sys.stderr,
        )
        return False
    if status != "diverged":
        print(
            f"WARNING: unknown compare status {status!r} for "
            f"{build_sha[:7]}...{head_sha[:7]}; skipping cancellation.",
            file=sys.stderr,
        )
        return False

    base_date = _extract_commit_date(data.get("base_commit"))
    if base_date is None:
        print(
            f"WARNING: missing base commit date comparing {build_sha[:7]}...{head_sha[:7]}; "
            "skipping cancellation.",
            file=sys.stderr,
        )
        return False
    head_date = _extract_diverged_head_date(repo, head_sha, data.get("commits"))
    if head_date is None or head_date <= base_date:
        print(
            f"WARNING: diverged PR head {head_sha[:7]} is not newer than "
            f"{build_sha[:7]}; skipping cancellation.",
            file=sys.stderr,
        )
        return False
    return True


def list_active_pr_builds(project: str, target_pr: Optional[int] = None) -> list[dict]:
    """Return every QUEUED/WORKING Cloud Build that has a _PR_NUMBER substitution."""
    if target_pr is not None:
        if not _is_positive_int(target_pr):
            raise ValueError(f"target_pr must be a positive integer, got {target_pr!r}")
        pr_filter = f'substitutions._PR_NUMBER="{target_pr}"'
    else:
        pr_filter = 'substitutions._PR_NUMBER!=""'
    cmd = [
        "gcloud",
        "builds",
        "list",
        f"--project={project}",
        "--ongoing",
        "--limit=unlimited",
        "--page-size=500",
        f"--filter={pr_filter}",
        "--format=json(id,status,createTime,substitutions)",
    ]
    try:
        res = subprocess.run(
            cmd, capture_output=True, text=True, check=False, timeout=SUBPROCESS_TIMEOUT_SECONDS
        )
    except (subprocess.TimeoutExpired, OSError) as exc:
        print(f"WARNING: gcloud builds list failed to execute: {exc}", file=sys.stderr)
        return []
    if res.returncode != 0:
        print(
            f"WARNING: gcloud builds list failed (exit {res.returncode}): {res.stderr.strip()}",
            file=sys.stderr,
        )
        return []
    try:
        data = json.loads(res.stdout or "[]")
    except ValueError as exc:
        print(f"WARNING: Failed to parse gcloud builds list JSON: {exc}", file=sys.stderr)
        return []
    return [b for b in data if isinstance(b, dict)] if isinstance(data, list) else []


def _resolve_effective_now(now: Optional[datetime]) -> datetime:
    """Return a UTC-aware current timestamp for grace-period evaluation."""
    if now is None:
        return datetime.now(timezone.utc)
    if now.tzinfo is None:
        return now.replace(tzinfo=timezone.utc)
    return now.astimezone(timezone.utc)


def identify_stale_builds(
    builds: list[dict],
    open_pr_numbers: AbstractSet[str],
    is_closed: Callable[[str], bool],
    live_pr_heads: Optional[Mapping[str, str]],
    is_superseded: Callable[[str, str], bool],
    now: Optional[datetime] = None,
    min_build_age_seconds: int = MIN_BUILD_AGE_SECONDS,
    max_compare_calls: int = MAX_COMPARE_CALLS_PER_RUN,
) -> list[dict]:
    """Return builds whose PR is closed or whose commit is confirmed superseded."""
    effective_now = _resolve_effective_now(now)
    by_pr: dict[str, list[dict]] = {}
    for b in builds:
        pr_num = str((b.get("substitutions") or {}).get("_PR_NUMBER") or "").strip()
        if _is_numeric_pr(pr_num):
            by_pr.setdefault(pr_num, []).append(b)

    stale: list[dict] = []
    compare_cache: dict[tuple[str, str], bool] = {}
    compare_calls = 0
    cap_warned = False

    for pr_num, pr_builds in by_pr.items():
        if pr_num not in open_pr_numbers:
            if is_closed(pr_num):
                stale.extend({**b, "stale_reason": f"PR #{pr_num} is closed"} for b in pr_builds)
            continue

        if live_pr_heads is None:
            continue
        head_sha = (live_pr_heads.get(pr_num) or "").strip().lower()
        if not _is_valid_sha(head_sha):
            continue

        head_build_times = [
            t
            for b in pr_builds
            if ((b.get("substitutions") or {}).get("COMMIT_SHA") or "").strip().lower() == head_sha
            for t in (_parse_rfc3339(b.get("createTime")),)
            if t is not None
        ]
        newest_head_build_time = max(head_build_times) if head_build_times else None

        for b in pr_builds:
            build_sha = ((b.get("substitutions") or {}).get("COMMIT_SHA") or "").strip().lower()
            if not _is_valid_sha(build_sha) or build_sha == head_sha:
                continue

            build_time = _parse_rfc3339(b.get("createTime"))
            if (
                build_time is None
                or (effective_now - build_time).total_seconds() < min_build_age_seconds
            ):
                continue

            reason = f"superseded by PR #{pr_num} HEAD {head_sha[:7]}"
            if newest_head_build_time is not None and newest_head_build_time > build_time:
                stale.append({**b, "stale_reason": reason})
                continue

            key = (build_sha, head_sha)
            if key in compare_cache:
                superseded = compare_cache[key]
            elif compare_calls >= max_compare_calls:
                if not cap_warned:
                    print(
                        f"WARNING: reached max compare calls ({max_compare_calls}); "
                        "deferring remaining superseded checks.",
                        file=sys.stderr,
                    )
                    cap_warned = True
                superseded = False
            else:
                compare_calls += 1
                superseded = bool(is_superseded(build_sha, head_sha))
                compare_cache[key] = superseded

            if superseded:
                stale.append({**b, "stale_reason": reason})

    return stale


def cancel_active_builds(project: str, builds: list[dict], dry_run: bool = False) -> int:
    """Cancel builds one at a time so one already-finished build cannot block the rest."""
    cancelled = 0
    for b in builds:
        subs = b.get("substitutions") or {}
        print(
            f"{'[DRY-RUN] Would cancel' if dry_run else 'Cancelling'} {b.get('status')} "
            f"Cloud Build {b['id']} (PR #{subs.get('_PR_NUMBER')}, "
            f"commit {(subs.get('COMMIT_SHA') or '')[:7]}, "
            f"trigger {subs.get('TRIGGER_NAME', 'unknown')}): {b['stale_reason']}"
        )
        if dry_run:
            cancelled += 1
            continue
        cmd = ["gcloud", "builds", "cancel", b["id"], f"--project={project}", "--quiet"]
        try:
            res = subprocess.run(
                cmd, capture_output=True, text=True, check=False, timeout=SUBPROCESS_TIMEOUT_SECONDS
            )
        except (subprocess.TimeoutExpired, OSError) as exc:
            print(f"WARNING: gcloud builds cancel {b['id']} failed to execute: {exc}", file=sys.stderr)
            continue
        if res.returncode == 0:
            cancelled += 1
        else:
            print(
                f"WARNING: gcloud builds cancel {b['id']} returned exit {res.returncode}: "
                f"{res.stderr.strip()}",
                file=sys.stderr,
            )
    return cancelled


def reap_stale_pr_builds(
    project: str = DEFAULT_PROJECT,
    repo: str = DEFAULT_REPO,
    target_pr: Optional[int] = None,
    dry_run: bool = False,
) -> int:
    """Cancel stale PR builds; return how many were (or, with dry_run, would be) cancelled."""
    _validate_repo(repo)
    builds = [b for b in list_active_pr_builds(project, target_pr) if b.get("id")]
    if not builds:
        return 0

    if target_pr is not None:
        pr_key = str(target_pr)
        state = _fetch_pr_state(repo, pr_key)
        if state is None:
            return 0
        if state == "closed":
            open_pr_numbers: AbstractSet[str] = set()
            is_closed: Callable[[str], bool] = lambda pr: pr == pr_key
        elif state == "open":
            open_pr_numbers = {pr_key}
            is_closed = lambda pr: False
        else:
            return 0
    else:
        fetched_open = fetch_open_pr_numbers(repo)
        if fetched_open is None:
            return 0
        open_pr_numbers = fetched_open
        is_closed = lambda pr: is_pr_closed(repo, pr)

    active_open_prs = {
        pr_num
        for b in builds
        for pr_num in (str((b.get("substitutions") or {}).get("_PR_NUMBER") or "").strip(),)
        if pr_num in open_pr_numbers and _is_numeric_pr(pr_num)
    }
    live_heads = fetch_pr_head_refs(repo, active_open_prs) if active_open_prs else {}
    stale = identify_stale_builds(
        builds,
        open_pr_numbers,
        is_closed,
        live_heads,
        lambda old, new: is_commit_superseded(repo, old, new),
    )
    return cancel_active_builds(project, stale, dry_run=dry_run)


def _repo_arg(value: str) -> str:
    """Argparse type validator for owner/repo slugs."""
    try:
        return _validate_repo(value)
    except ValueError as exc:
        raise argparse.ArgumentTypeError(str(exc)) from exc


def _positive_int_arg(value: str) -> int:
    """Argparse type validator for positive integer PR numbers."""
    try:
        num = int(value)
    except ValueError as exc:
        raise argparse.ArgumentTypeError(f"invalid PR number: {value!r}") from exc
    if num <= 0:
        raise argparse.ArgumentTypeError(f"PR number must be > 0, got {num}")
    return num


def parse_args(argv: Optional[list[str]] = None) -> argparse.Namespace:
    """Parse CLI arguments."""
    parser = argparse.ArgumentParser(
        description="Cancel superseded or closed-PR Cloud Builds (WORKING and QUEUED)."
    )
    parser.add_argument(
        "--project",
        default=os.environ.get("PROJECT_ID") or DEFAULT_PROJECT,
        help=f"GCP project ID (default: $PROJECT_ID or {DEFAULT_PROJECT})",
    )
    parser.add_argument(
        "--repo",
        type=_repo_arg,
        default=DEFAULT_REPO,
        help=f"GitHub owner/repo (default: {DEFAULT_REPO})",
    )
    parser.add_argument(
        "--pr",
        type=_positive_int_arg,
        default=None,
        help="Only consider builds of this PR number",
    )
    parser.add_argument(
        "--dry-run",
        action="store_true",
        help="Log stale builds that would be cancelled without cancelling them",
    )
    return parser.parse_args(argv)


def main(argv: Optional[list[str]] = None) -> int:
    """CLI entrypoint."""
    args = parse_args(argv)
    cancelled = reap_stale_pr_builds(args.project, args.repo, args.pr, args.dry_run)
    if cancelled or args.dry_run:
        print(f"Reap summary: {'would cancel' if args.dry_run else 'cancelled'} {cancelled} build(s)")
    return 0


if __name__ == "__main__":
    sys.exit(main())
