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

"""Skill directory discovery, git diff target selection, and gcluster prerequisite checks."""

import os
from pathlib import Path
import subprocess
from typing import List, Optional, Set
import yaml

from .schema_lint import (
    REPO_ROOT,
    filter_cases,
    resolve_active_scorers,
)


def discover_skills(skills_dir: str) -> List[str]:
    """Recursively discover all directories containing SKILL.md, ignoring hidden directories."""
    skills: List[str] = []
    for root, dirs, files in (os.walk(skills_dir) if os.path.isdir(skills_dir) else ()):
        dirs[:] = [d for d in dirs if not d.startswith(".")]
        if "SKILL.md" in files:
            skills.append(root)
    return sorted(skills)


_GLOBAL_EVAL_TRIGGERS = frozenset({
    "AGENTS.md",
    "CLAUDE.md",
    "GEMINI.md",
    "tools/run_eval.py",
    "tools/validate_readme_snippets.py",
    "tools/cloud-build/pr-skills-live-eval.yaml",
    "tools/cloud-build/provision/pr-skills-live-eval.tf",
})
_GLOBAL_EVAL_TRIGGER_PREFIXES = (
    "tools/skills_eval/",
    "tools/tests/skills_eval/",
    "tools/cloud-build/images/test-runner/",
)
_SKILL_SPECIFIC_TRIGGER_PREFIXES = (
    ("tools/catalog-gen/", "cluster-blueprint-assistant"),
    ("pkg/catalog/", "cluster-blueprint-assistant"),
)


def resolve_changed_skills(base_ref: str, skills_dir: str = "skills", repo_root: Optional[str] = None) -> Optional[List[str]]:
    """Return sorted skill paths impacted since base_ref, [] if none, or None to fall back to all skills."""
    ref = (base_ref or "").strip()
    if not ref:
        return None
    root = os.path.abspath(repo_root or REPO_ROOT)
    skills_root_abs = os.path.abspath(skills_dir if os.path.isabs(skills_dir) else os.path.join(root, skills_dir))
    rel_prefix = os.path.relpath(skills_root_abs, root).replace("\\", "/").strip("/")
    if rel_prefix.startswith("..") or not rel_prefix or rel_prefix == ".":
        skills_prefix = "skills/"
    else:
        skills_prefix = f"{rel_prefix}/"

    def _git_q(gargs: List[str]) -> "subprocess.CompletedProcess[str]":
        return subprocess.run(["git", *gargs], cwd=root, capture_output=True, text=True, check=False)

    base_p = _git_q(["rev-parse", "--verify", f"{ref}^{{commit}}"])
    head_p = _git_q(["rev-parse", "--verify", "HEAD^{commit}"])
    if base_p.returncode != 0 or head_p.returncode != 0 or base_p.stdout.strip() == head_p.stdout.strip():
        return None
    mb = _git_q(["merge-base", ref, "HEAD"])
    diff = _git_q(
        ["-c", "core.quotePath=false", "diff", "--name-only", "--no-renames", mb.stdout.strip(), "HEAD"]
        if (mb.returncode == 0 and mb.stdout.strip())
        else ["-c", "core.quotePath=false", "diff", "--name-only", "--no-renames", ref, "HEAD"]
    )
    if diff.returncode != 0:
        return None
    changed = [ln.strip().replace("\\", "/") for ln in diff.stdout.splitlines() if ln.strip()]
    if not changed:
        return None
    impacted: Set[str] = set()
    for p in changed:
        if p in (
            f"{skills_prefix}README.md",
            "skills/README.md",
            "tools/skills_eval/README.md",
            "tools/cloud-build/provision/README.md",
        ) or (
            p.startswith(skills_prefix) and p.endswith("/references/catalog.yaml")
        ):
            continue
        if p in _GLOBAL_EVAL_TRIGGERS or p.startswith(_GLOBAL_EVAL_TRIGGER_PREFIXES):
            return None
        if p == "docs/migration/xpk_to_clustertoolkit.md":
            xpk_abs = os.path.join(skills_root_abs, "xpk-to-clustertoolkit")
            if os.path.isfile(os.path.join(xpk_abs, "SKILL.md")):
                impacted.add(os.path.normpath(os.path.join(skills_dir, "xpk-to-clustertoolkit")))
                continue
            return None
        matched_skill = next((sk for pref, sk in _SKILL_SPECIFIC_TRIGGER_PREFIXES if p.startswith(pref)), "")
        if matched_skill:
            sk_abs = os.path.join(skills_root_abs, matched_skill)
            if os.path.isfile(os.path.join(sk_abs, "SKILL.md")):
                impacted.add(os.path.normpath(os.path.join(skills_dir, matched_skill)))
                continue
            return None
        if p.startswith(skills_prefix):
            cur = os.path.abspath(os.path.dirname(os.path.join(root, p)))
            found = ""
            while cur.startswith(skills_root_abs + os.sep):
                if os.path.isfile(os.path.join(cur, "SKILL.md")):
                    found = os.path.normpath(os.path.join(skills_dir, os.path.relpath(cur, skills_root_abs)))
                    break
                parent = os.path.dirname(cur)
                if parent == cur:
                    break
                cur = parent
            if not found:
                return None
            impacted.add(found)
    return sorted(impacted)


def skills_need_gcluster(skill_paths: List[str], cases_arg: Optional[str] = None, eval_file: Optional[str] = None) -> bool:
    """Return True if any selected case across skill_paths activates the blueprint_reexpand scorer."""
    for sp in skill_paths:
        ep = eval_file or os.path.join(sp, "EVAL.yaml")
        if not os.path.isfile(ep):
            continue
        try:
            data = yaml.safe_load(Path(ep).read_text(encoding="utf-8")) or {}
        except yaml.YAMLError:
            continue
        if not isinstance(data, dict):
            continue
        sname = os.path.basename(os.path.normpath(sp))
        for rc in filter_cases(data.get("cases") or [], cases_arg, skill_name=sname, allow_empty=True):
            if isinstance(rc, dict) and "blueprint_reexpand" in resolve_active_scorers(data, rc):
                return True
    return False
