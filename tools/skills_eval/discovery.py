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

from dataclasses import dataclass
import os
from pathlib import Path
import subprocess
from typing import List, Optional, Set, Tuple
import yaml

from .schema_lint import (
    REPO_ROOT,
    _norm_parent_realpath,
    filter_cases,
    resolve_active_scorers,
)


@dataclass(frozen=True)
class ChangedSkills:
    """Structured git-diff target resolution across core and community skill roots."""

    core: Tuple[str, ...]
    community: Tuple[str, ...]
    global_trigger: bool = False


def discover_skills(skills_dir: str) -> List[str]:
    """Recursively discover all directories containing SKILL.md (and orphaned symlinks), ignoring hidden directories."""
    skills: List[str] = []
    if not os.path.isdir(skills_dir):
        return skills
    base_abs = os.path.abspath(skills_dir)
    skill_roots: List[str] = []
    for root, dirs, files in os.walk(skills_dir):
        dirs[:] = [d for d in dirs if not d.startswith(".")]
        root_abs = os.path.abspath(root)
        if "SKILL.md" in files:
            skills.append(root)
            if root_abs != base_abs:
                skill_roots.append(root_abs)
            continue
        if any(root_abs.startswith(sr + os.sep) for sr in skill_roots):
            continue
        skills.extend(os.path.join(root, d) for d in dirs if os.path.islink(os.path.join(root, d)))
        skills.extend(
            os.path.join(root, fn) for fn in files
            if not fn.startswith(".") and fn != "README.md" and os.path.islink(os.path.join(root, fn))
        )
    return sorted(skills)


def _discover_community_skills(community_dir: str) -> List[str]:
    norm = os.path.normpath(community_dir)
    if not os.path.lexists(norm):
        return []
    if os.path.islink(norm) or not os.path.isdir(norm):
        return [community_dir]
    found = discover_skills(community_dir)
    found_abs = [os.path.abspath(p) for p in found]
    extras: List[str] = []
    for entry in sorted(os.listdir(community_dir)):
        entry_p = os.path.join(community_dir, entry)
        if entry == "README.md" and not os.path.islink(entry_p) and os.path.isfile(entry_p):
            continue
        entry_abs = os.path.abspath(entry_p)
        if any(fa == entry_abs or fa.startswith(entry_abs + os.sep) for fa in found_abs):
            continue
        extras.append(entry_p)
    return sorted([*found, *extras])


def discover_all_skills(
    skills_dir: str = "skills", community_dir: str = "community/skills", *, include_core: bool = True, include_community: bool = True
) -> List[str]:
    """Discover skills across core and/or community roots in deterministic order."""
    found = (*(discover_skills(skills_dir) if include_core else ()), *(_discover_community_skills(community_dir) if include_community else ()))
    return list(dict.fromkeys(os.path.normpath(p) for p in found))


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


def _dir_prefix(dir_arg: str, root: str, default_prefix: str) -> Tuple[str, str]:
    abs_dir = _norm_parent_realpath(dir_arg if os.path.isabs(dir_arg) else os.path.join(root, dir_arg))
    same_drv = os.path.normcase(os.path.splitdrive(abs_dir)[0]) == os.path.normcase(os.path.splitdrive(root)[0])
    rel = os.path.relpath(abs_dir, root).replace("\\", "/").strip("/") if same_drv else ".."
    return abs_dir, (default_prefix if (rel.startswith("..") or not rel or rel == ".") else f"{rel}/")


def _find_enclosing_skill(root: str, changed_path: str, dir_arg: str, dir_abs: str) -> str:
    dir_nc = os.path.normcase(dir_abs)
    cur = os.path.abspath(os.path.dirname(os.path.join(root, changed_path)))
    while os.path.normcase(cur) == dir_nc or os.path.normcase(cur).startswith(dir_nc + os.sep):
        sm = os.path.join(cur, "SKILL.md")
        if os.path.lexists(sm) and not os.path.isdir(sm):
            return os.path.normpath(os.path.join(dir_arg, os.path.relpath(cur, dir_abs)))
        parent = os.path.dirname(cur)
        if parent == cur:
            break
        cur = parent
    full_p = os.path.normpath(os.path.abspath(os.path.join(root, changed_path)))
    if os.path.islink(full_p) and os.path.normcase(full_p).startswith(dir_nc + os.sep):
        return os.path.normpath(os.path.join(dir_arg, os.path.relpath(full_p, dir_abs)))
    return ""


def resolve_changed_skills_detailed(
    base_ref: str, skills_dir: str = "skills", community_dir: str = "community/skills", repo_root: Optional[str] = None
) -> Optional[ChangedSkills]:
    """Return ChangedSkills across core and community roots since base_ref, or None on git/ref errors."""
    ref = (base_ref or "").strip()
    if not ref:
        return None
    root = os.path.realpath(repo_root or REPO_ROOT)
    skills_root_abs, skills_prefix = _dir_prefix(skills_dir, root, "skills/")
    community_root_abs, community_prefix = _dir_prefix(community_dir, root, "community/skills/")

    def _git_q(gargs: List[str]) -> "subprocess.CompletedProcess[str]":
        return subprocess.run(["git", *gargs], cwd=root, capture_output=True, text=True, encoding="utf-8", errors="replace", check=False)

    base_p, head_p = _git_q(["rev-parse", "--verify", f"{ref}^{{commit}}"]), _git_q(["rev-parse", "--verify", "HEAD^{commit}"])
    if base_p.returncode != 0 or head_p.returncode != 0:
        return None
    if base_p.stdout.strip() == head_p.stdout.strip():
        return ChangedSkills(core=(), community=(), global_trigger=False)
    mb = _git_q(["merge-base", ref, "HEAD"])
    mb_sha = mb.stdout.splitlines()[0].strip() if (mb.returncode == 0 and mb.stdout.strip()) else ""
    diff = _git_q(
        ["-c", "core.quotePath=false", "diff", "--name-only", "--no-renames", mb_sha, "HEAD"]
        if mb_sha
        else ["-c", "core.quotePath=false", "diff", "--name-only", "--no-renames", ref, "HEAD"]
    )
    if diff.returncode != 0:
        return None
    changed = [ln.strip().replace("\\", "/") for ln in diff.stdout.splitlines() if ln.strip()]
    if not changed:
        return ChangedSkills(core=(), community=(), global_trigger=False)
    ignored_exact = {
        f"{skills_prefix}README.md", "skills/README.md", f"{community_prefix}README.md", "community/skills/README.md",
        "tools/skills_eval/README.md", "tools/cloud-build/provision/README.md", "skills/cluster-blueprint-assistant/references/catalog.yaml",
    }
    core_impacted: Set[str] = set()
    community_impacted: Set[str] = set()
    global_trigger = False
    for p in changed:
        if p in ignored_exact:
            continue
        if p in _GLOBAL_EVAL_TRIGGERS or p.startswith(_GLOBAL_EVAL_TRIGGER_PREFIXES):
            global_trigger = True
            continue
        matched_skill = (
            "xpk-to-clustertoolkit" if p == "docs/migration/xpk_to_clustertoolkit.md"
            else next((sk for pref, sk in _SKILL_SPECIFIC_TRIGGER_PREFIXES if p.startswith(pref)), "")
        )
        if matched_skill:
            if os.path.isfile(os.path.join(skills_root_abs, matched_skill, "SKILL.md")):
                core_impacted.add(os.path.normpath(os.path.join(skills_dir, matched_skill)))
            else:
                global_trigger = True
            continue
        if p == community_prefix.rstrip("/") or p.startswith(community_prefix):
            found = _find_enclosing_skill(root, p, community_dir, community_root_abs)
            if found:
                community_impacted.add(found)
            else:
                rem = [seg for seg in p[len(community_prefix) :].split("/") if seg] if p.startswith(community_prefix) else []
                cand_abs = os.path.join(community_root_abs, rem[0]) if rem else community_root_abs
                if os.path.lexists(cand_abs):
                    orphan_target = os.path.join(community_dir, rem[0]) if rem else community_dir
                    community_impacted.add(os.path.normpath(orphan_target))
        elif p == skills_prefix.rstrip("/") or p.startswith(skills_prefix):
            found = _find_enclosing_skill(root, p, skills_dir, skills_root_abs)
            if found:
                core_impacted.add(found)
            else:
                rem = [seg for seg in p[len(skills_prefix) :].split("/") if seg] if p.startswith(skills_prefix) else []
                cand_abs = os.path.join(skills_root_abs, rem[0]) if rem else skills_root_abs
                if os.path.lexists(cand_abs):
                    core_impacted.add(os.path.normpath(os.path.join(skills_dir, rem[0]) if rem else skills_dir))
                else:
                    global_trigger = True
    return ChangedSkills(core=tuple(sorted(core_impacted)), community=tuple(sorted(community_impacted)), global_trigger=global_trigger)


def resolve_changed_skills(
    base_ref: str, skills_dir: str = "skills", repo_root: Optional[str] = None, *,
    community_dir: Optional[str] = None, include_core: bool = True, include_community: bool = False,
) -> Optional[List[str]]:
    """Return sorted skill paths impacted since base_ref, [] if none, or None to fall back to all skills."""
    res = resolve_changed_skills_detailed(base_ref, skills_dir=skills_dir, community_dir=community_dir or "community/skills", repo_root=repo_root)
    if res is None:
        return None
    if res.global_trigger:
        if not include_core and include_community:
            return list(res.community)
        if include_core:
            root = os.path.realpath(repo_root or REPO_ROOT)
            skills_abs, _ = _dir_prefix(skills_dir, root, "skills/")
            all_core = [os.path.normpath(os.path.join(skills_dir, os.path.relpath(p, skills_abs))) for p in discover_skills(skills_abs)]
            merged_core = sorted(dict.fromkeys([*all_core, *res.core]))
            if not include_community:
                return merged_core if set(res.core) - set(all_core) else None
            return sorted(dict.fromkeys([*merged_core, *res.community]))
        return []
    return sorted(dict.fromkeys([*(res.core if include_core else ()), *(res.community if include_community else ())]))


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
