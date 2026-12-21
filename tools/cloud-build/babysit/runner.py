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

import os
import re
from typing import Optional, Collection

import requests
from dataclasses import dataclass

from .core import Babysitter, Selector, cloudbuild_v1, trig_name, UIProto

DESCRIPTION = """
babysit_tests is a tool to approve & retry CloudBuild tests.
It monitors status of builds referenced by PR commit SHA,
it will approve and retry tests according to configured concurrency and retry policies.
The tool will terminate itself once there is no more actions to take or no reasons to wait for status changes.
The subset of tests to monitor can be configured by using test selectors --tags, --names, --auto, and --all (add --hotfix to target HOTFIX-test-* triggers).

Usage:
$ tools/cloud-build/babysit/run --pr #### --auto --project <project id>
"""

GITHUB_REPO = "GoogleCloudPlatform/cluster-toolkit"
HOTFIX_TRIGGER_PREFIX = "HOTFIX-test-"
PR_TRIGGER_PREFIX = "PR-test-"
SHA_PATTERN = re.compile(r"[0-9a-fA-F]{7,40}")

def is_hotfix_trigger(build) -> bool:
    return trig_name(build).startswith(HOTFIX_TRIGGER_PREFIX)

def selector_matches_mode(build, hotfix: bool) -> bool:
    return is_hotfix_trigger(build) if hotfix else not is_hotfix_trigger(build)

def selector_by_name(name: str, hotfix: bool = False) -> Selector:
    return lambda b: (selector_matches_mode(b, hotfix) if hotfix else True) and trig_name(b) == name

def selector_by_tag(tag: str, hotfix: bool = False) -> Selector:
    return lambda b: selector_matches_mode(b, hotfix) and tag in b.tags

def _github_headers() -> dict[str, str]:
    token = os.environ.get("GITHUB_TOKEN") or os.environ.get("GH_TOKEN")
    return {"Authorization": f"Bearer {token}"} if token else {}

def get_pr(pr_num: int) -> dict:
    resp = requests.get(f"https://api.github.com/repos/{GITHUB_REPO}/pulls/{pr_num}", headers=_github_headers())
    resp.raise_for_status()
    return resp.json()

def get_pr_files(pr_num: int) -> list[str]:
    files = []
    url = f"https://api.github.com/repos/{GITHUB_REPO}/pulls/{pr_num}/files?per_page=100"
    while url:
        resp = requests.get(url, headers=_github_headers())
        resp.raise_for_status()
        files.extend(resp.json())
        url = resp.links.get("next", {}).get("url")
    return [f['filename'] for f in files]

def get_changed_files_tags(files: Collection[str]) -> set[str]:
    tags = set()
    for f in files:
        if f.startswith("community/"): f = f[len("community/"):]
        if not f.startswith("modules/"): continue
        parts = f.split("/")
        if len(parts) < 3: continue
        tags.add(f"m.{parts[2]}")
    return tags

@dataclass
class RunnerArgs:
    pr: int
    # Test selectors, at least one is required
    names: Optional[list[str]] = None
    tags: Optional[list[str]] = None
    auto: Optional[bool] = None
    all: Optional[bool] = None
    hotfix: bool = False
    
    # Optional project, if not set will use default one
    project: Optional[str] = None
    
    concurrency: int = 1
    retries: int = 1
    sha: Optional[str] = None


def validate_sha(sha: str, label: str = "--sha") -> str:
    if not SHA_PATTERN.fullmatch(sha):
        raise ValueError(
            f"Invalid {label} {sha!r}: expected a 7- to 40-character hexadecimal git commit SHA."
        )
    return sha.lower()


def validate_hotfix_args(args: RunnerArgs) -> bool:
    names = args.names or []
    if not (names or args.tags or args.auto or args.all):
        if args.hotfix:
            raise ValueError(
                "--hotfix modifies --auto, --tags, or --all and cannot be used alone; "
                "pass one of those selectors or use --names HOTFIX-test-<name>."
            )
        raise ValueError("At least one test selector is required (--names, --tags, --auto, or --all).")

    if args.hotfix:
        for name in names:
            if name.startswith(PR_TRIGGER_PREFIX):
                raise ValueError(
                    f"Cannot select standard trigger {name!r} with --hotfix; "
                    f"use a '{HOTFIX_TRIGGER_PREFIX}*' name or omit --hotfix."
                )
            if not name.startswith(HOTFIX_TRIGGER_PREFIX):
                raise ValueError(
                    f"Trigger name {name!r} with --hotfix must include the '{HOTFIX_TRIGGER_PREFIX}' prefix "
                    f"(e.g. '{HOTFIX_TRIGGER_PREFIX}{name}')."
                )

    return bool(args.hotfix or any(name.startswith(HOTFIX_TRIGGER_PREFIX) for name in names))


def validate_hotfix_pr(pr: dict, pr_num: int) -> None:
    head = pr.get("head") or {}
    base = pr.get("base") or {}
    head_repo = (head.get("repo") or {}).get("full_name")
    base_repo = (base.get("repo") or {}).get("full_name")
    head_ref = head.get("ref") or ""
    if not head_repo or not base_repo or head_repo != base_repo:
        raise ValueError(
            f"Refusing to run {HOTFIX_TRIGGER_PREFIX}* triggers on cross-repository fork PR #{pr_num} "
            f"({head_repo!r} -> {base_repo!r})."
        )
    if not head_ref.startswith("hotfix-"):
        raise ValueError(
            f"Refusing to run {HOTFIX_TRIGGER_PREFIX}* triggers on non-hotfix PR #{pr_num} "
            f"(head branch {head_ref!r}; expected 'hotfix-*')."
        )


def run(args: RunnerArgs, ui: UIProto) -> None:
    uses_hotfix = validate_hotfix_args(args)
    expected_sha = validate_sha(args.sha) if args.sha is not None else None
    pr = get_pr(args.pr)
    if uses_hotfix:
        validate_hotfix_pr(pr, args.pr)
    print(f"Using PR#{args.pr}: {pr['title']}") # TODO: use UI to log
    sha = validate_sha(pr["head"]["sha"], label="PR head SHA")
    if expected_sha is not None and not sha.startswith(expected_sha):
        raise ValueError(
            f"PR #{args.pr} HEAD commit {sha} does not match requested --sha {expected_sha}."
        )
    
    selectors = []
    selectors += [selector_by_tag(t, args.hotfix) for t in args.tags or []]
    selectors += [selector_by_name(n, args.hotfix) for n in args.names or []]
    if args.all:
        selectors.append(lambda b: selector_matches_mode(b, args.hotfix))
    if args.auto:
        auto_tags = get_changed_files_tags(get_pr_files(args.pr))
        selectors += [selector_by_tag(t, args.hotfix) for t in auto_tags]
    if not selectors:
        print("No test selectors found, nothing to do.") # TODO: use UI to log
        return

    cb = cloudbuild_v1.services.cloud_build.CloudBuildClient()
    try:
        Babysitter(ui, cb, args.project, sha, selectors, args.concurrency, args.retries).do()
    except KeyboardInterrupt:
        print("User interrupted") # TODO: use UI to log

def run_from_notebook(
        pr: int,
        auto: Optional[bool] = None,
        all: Optional[bool] = None,
        names: Optional[list[str]] = None,
        tags: Optional[list[str]] = None,
        hotfix: bool = False,
        concurrency: int = 1,
        retries: int = 1,
        project: str = "hpc-toolkit-dev",
        sha: Optional[str] = None):
    
    args = RunnerArgs(pr, auto=auto, all=all, names=names, tags=tags, hotfix=hotfix, project=project, concurrency=concurrency, retries=retries, sha=sha)
    from .notebook_ui import NotebookUI
    run(args, NotebookUI())

def run_from_cli():
    import argparse

    parser = argparse.ArgumentParser(description=DESCRIPTION)
    parser.add_argument("--pr", type=int, required=True, help="PR number")
    parser.add_argument(
        "--sha",
        type=str,
        default=None,
        help="Optional git commit SHA (7-40 hex chars) to verify against the PR HEAD commit",
    )

    parser.add_argument("--names", nargs="*", type=str, help="Match tests by exact name")
    parser.add_argument("--tags", nargs="*", type=str, help="Filter tests by tags")
    parser.add_argument("--auto", action="store_true", help="If true, will inspect changed files and run tests for them")
    parser.add_argument("--all", action="store_true", help="Run all tests (excludes HOTFIX-test-* unless --hotfix is set)")
    parser.add_argument(
        "--hotfix",
        action="store_true",
        help="Select HOTFIX-test-* triggers (with emergency priority) instead of standard PR-test-* triggers for --tags, --auto, and --all",
    )

    parser.add_argument("--project", type=str, default="hpc-toolkit-dev", help="GCP ProjectID")
    parser.add_argument("-c", "--concurrency", type=int, default=1,
                        help="Number of tests to run concurrently, default is 1")
    parser.add_argument("-r", "--retries", type=int, default=1,
                        help="Number of retries, to disable retries set to 0, default is 1")
    # Non-runner args
    parser.add_argument("--nocolor", action="store_true", help="Do not use color in output")

    cli_args = vars(parser.parse_args())
    nocolor = cli_args.pop("nocolor")
    runner_args = RunnerArgs(**cli_args)
    try:
        validate_hotfix_args(runner_args)
        if runner_args.sha is not None:
            validate_sha(runner_args.sha)
    except ValueError as err:
        parser.error(str(err))

    from .cli_ui import CliUI
    short_url = runner_args.project == "hpc-toolkit-dev"
    ui = CliUI(no_color=nocolor, short_url=short_url)

    try:
        run(runner_args, ui)
    except ValueError as err:
        parser.error(str(err))
