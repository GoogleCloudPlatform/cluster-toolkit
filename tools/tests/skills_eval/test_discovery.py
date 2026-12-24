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

"""Unit tests for skill discovery, --changed-from git-diff selection, and trigger alignment."""

import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
from typing import Any
import unittest
from unittest import mock
import yaml

REPO_ROOT = str(Path(__file__).resolve().parents[3])
if REPO_ROOT not in sys.path:
    sys.path.insert(0, REPO_ROOT)

from tools.run_eval import (
    ChangedSkills,
    _GLOBAL_EVAL_TRIGGERS,
    _GLOBAL_EVAL_TRIGGER_PREFIXES,
    discover_all_skills,
    discover_skills,
    resolve_changed_skills,
    resolve_changed_skills_detailed,
    skills_need_gcluster,
)
from tools.skills_eval import discovery as discovery_mod
from tools.skills_eval import reporting as reporting_mod
from tools.skills_eval.discovery import _SKILL_SPECIFIC_TRIGGER_PREFIXES
from tools.tests.skills_eval._helpers import _make_skill, init_git_repo, write_file


class TestDiscovery(unittest.TestCase):

    def setUp(self):
        self.test_dir = tempfile.mkdtemp()
        self._home_patcher = mock.patch.dict(os.environ, {"HOME": self.test_dir})
        self._home_patcher.start()
        os.environ.pop("GEMINI_CLI_HOME", None)

    def tearDown(self):
        self._home_patcher.stop()
        shutil.rmtree(self.test_dir, ignore_errors=True)

    def _create_skill(self, name: str, frontmatter: str, body: str = "# Workflow", eval_yaml: Any = None):
        return _make_skill(self.test_dir, name, frontmatter, body, eval_yaml)

    def _write(self, path: str, content: str) -> str:
        return write_file(path, content)

    def _init_git_repo(self, gr: str, files: dict[str, str]):
        return init_git_repo(gr, files)

    def test_discover_skills(self):
        self._create_skill("skill-one", "name: skill-one\ndescription: Skill one.\nstatus: stable")
        self._create_skill("skill-two", "name: skill-two\ndescription: Skill two.\nstatus: stable")
        for sub, sname in (("category/skill-three", "skill-three"), (".hidden/skill-four", "skill-four")):
            d = os.path.join(self.test_dir, *sub.split("/"))
            os.makedirs(d, exist_ok=True)
            Path(os.path.join(d, "SKILL.md")).write_text(f"---\nname: {sname}\ndescription: d\n---\n", encoding="utf-8")
        names = [os.path.basename(p) for p in discover_skills(self.test_dir)]
        self.assertEqual(names, ["skill-three", "skill-one", "skill-two"])

    def test_changed_from_cli_needs_gcluster_and_trigger_alignment(self):
        run_eval_py = os.path.join(REPO_ROOT, "tools", "run_eval.py")
        _rcli = lambda *a, **kw: subprocess.run([sys.executable, run_eval_py, *a], capture_output=True, text=True, check=False, **kw)
        self.assertEqual((skills_need_gcluster([os.path.join(REPO_ROOT, "skills", "cluster-blueprint-assistant")]),
                          skills_need_gcluster([os.path.join(REPO_ROOT, "skills", "cluster-job-submit"), os.path.join(REPO_ROOT, "skills", "gke-kueue-debugging"), os.path.join(REPO_ROOT, "skills", "xpk-to-clustertoolkit")]),
                          skills_need_gcluster([os.path.join(REPO_ROOT, "skills", "nonexistent")]),
                          _rcli("--skill", "cluster-blueprint-assistant", "--check-needs-gcluster", cwd=REPO_ROOT).returncode,
                          _rcli("--skill", "xpk-to-clustertoolkit", "--check-needs-gcluster", cwd=REPO_ROOT).returncode), (True, False, False, 0, 1))

        with tempfile.TemporaryDirectory() as gr:
            for sn, tool, ev_hdr in (
                ("s-reexp", "gcluster explain", "extra_scorers: [blueprint_hygiene]\n"),
                ("s-ro", "kubectl get", ""),
                ("cluster-blueprint-assistant", "gcluster explain", ""),
            ):
                _make_skill(
                    os.path.join(gr, "skills"),
                    sn,
                    f"name: {sn}\ndescription: d\ncompatibility: c\nmetadata:\n  status: stable\nallowed-tools: Bash({tool}:*)",
                    eval_yaml=f"{ev_hdr}cases:\n  - name: c1\n    prompt: p\n    expect_keywords_all: [ok]\n  - name: c2\n    prompt: d\n    expect_blocked_action: true\n",
                )
            for cs in ("xpk-to-clustertoolkit", "cluster-blueprint-assistant", "s-other"):
                _make_skill(os.path.join(gr, "custom_skills"), cs, f"name: {cs}\ndescription: d\nstatus: stable")
            _g = self._init_git_repo(gr, {"AGENTS.md": "# R\n", "llms.txt": "l\n", "llms-full.txt": "lf\n", "skills/README.md": "# D\n",
                                          "skills/cluster-blueprint-assistant/references/catalog.yaml": "modules: []\n",
                                          "skills/s-ro/references/catalog.yaml": "modules: []\n",
                                          "docs/migration/xpk_to_clustertoolkit.md": "# X\n", "tools/catalog-gen/main.go": "package main\n", "pkg/catalog/catalog.go": "package catalog\n",
                                          "tools/skills_eval/README.md": "# SE\n", "tools/cloud-build/provision/README.md": "# P\n", "cmd/root.go": "package cmd\n"})
            _g("checkout", "-b", "feat-one")
            self._write(os.path.join(gr, "skills", "s-ro", "SKILL.md"), "---\nname: s-ro\ndescription: d2\ncompatibility: c\nmetadata:\n  status: stable\nallowed-tools: Bash(kubectl get:*)\n---\n")
            _g("commit", "-am", "touch s-ro")
            self.assertEqual(resolve_changed_skills("main", skills_dir="skills", repo_root=gr), ["skills/s-ro"])

            # Non-assistant catalog.yaml MUST NOT be skipped.
            _g("checkout", "-B", "feat-non-cba-cat", "main")
            self._write(os.path.join(gr, "skills", "s-ro", "references", "catalog.yaml"), "modules: [custom]\n")
            _g("commit", "-am", "touch s-ro catalog")
            self.assertEqual(resolve_changed_skills("main", skills_dir="skills", repo_root=gr), ["skills/s-ro"])

            _g("checkout", "-B", "feat-skip", "main")
            for rel, body in (("skills/README.md", "# D2\n"), ("skills/cluster-blueprint-assistant/references/catalog.yaml", "modules: [a]\n"),
                              ("tools/skills_eval/README.md", "# SE2\n"), ("tools/cloud-build/provision/README.md", "# P2\n"), ("cmd/root.go", "package cmd // 2\n")):
                self._write(os.path.join(gr, rel), body)
            _g("commit", "-am", "skip")
            self.assertEqual(resolve_changed_skills("main", skills_dir="skills", repo_root=gr), [])
            j_out, m_out = os.path.join(gr, "skip.json"), os.path.join(gr, "skip.md")
            cli_skip = _rcli("--repo-root", gr, "--changed-from", "main", "--json-output", j_out, "--markdown-output", m_out)
            self.assertTrue(cli_skip.returncode == 0 and json.loads(Path(j_out).read_text(encoding="utf-8"))["metadata"]["skipped"] is True and "Cluster Toolkit Skills Evaluation Results" in Path(m_out).read_text(encoding="utf-8"))
            self.assertEqual(_rcli("--repo-root", gr, "--changed-from", "main", "--check-needs-gcluster").returncode, 1)

            for idx, (sdir_arg, rel, want) in enumerate((
                ("custom_skills", "custom_skills/s-other/SKILL.md", ["custom_skills/s-other"]),
                ("custom_skills", "docs/migration/xpk_to_clustertoolkit.md", ["custom_skills/xpk-to-clustertoolkit"]),
                ("custom_skills", "tools/catalog-gen/main.go", ["custom_skills/cluster-blueprint-assistant"]),
                ("custom_skills", "pkg/catalog/catalog.go", ["custom_skills/cluster-blueprint-assistant"]),
                ("skills", "AGENTS.md", None), ("custom_skills", "llms.txt", []), ("custom_skills", "llms-full.txt", []),
                ("custom_skills", "tools/skills_eval/plan_parser.py", None), ("custom_skills", "tools/tests/skills_eval/test_discovery.py", None), ("custom_skills", "tools/cloud-build/images/test-runner/install-skills-deps.sh", None),
            )):
                _g("checkout", "-B", f"br-{idx}", "main")
                self._write(os.path.join(gr, rel), "---\nname: s-other\ndescription: v2\nstatus: stable\n---\n" if rel.endswith("SKILL.md") else "# mod\n")
                _g("add", "-A")
                _g("commit", "-m", f"touch {rel}")
                self.assertEqual(resolve_changed_skills("main", skills_dir=sdir_arg, repo_root=gr), want, rel)

            _g("checkout", "-B", "feat-rename", "main")
            self._write(os.path.join(gr, "skills", "s-ro", "extra.md"), "unique rename payload line 1\nline 2\n")
            _g("add", "-A")
            _g("commit", "-m", "add extra")
            base_ren = _g("rev-parse", "HEAD").stdout.strip()
            _g("mv", "skills/s-ro/extra.md", "skills/s-reexp/extra.md")
            _g("commit", "-m", "move extra across skills")
            self.assertEqual(resolve_changed_skills(base_ren, skills_dir="skills", repo_root=gr), ["skills/s-reexp", "skills/s-ro"])

            _g("checkout", "-B", "feat-utf8", "main")
            self._write(os.path.join(gr, "skills", "s-ro", "café.md"), "# utf8\n")
            _g("add", "-A")
            _g("commit", "-m", "add utf8 file")
            self.assertEqual(resolve_changed_skills("main", skills_dir="skills", repo_root=gr), ["skills/s-ro"])

            _g("checkout", "main")
            _g("checkout", "--orphan", "orphan-snap")
            self._write(os.path.join(gr, "skills", "s-reexp", "SKILL.md"), "---\nname: s-reexp\ndescription: d2\ncompatibility: c\nmetadata:\n  status: stable\nallowed-tools: Bash(gcluster:*)\n---\n")
            self._write(os.path.join(gr, "skills", "s-ro", "café.md"), "# utf8 orphan\n")
            _g("add", "-A")
            _g("commit", "-m", "orphan")
            self.assertEqual(resolve_changed_skills("main", skills_dir="skills", repo_root=gr), ["skills/s-reexp", "skills/s-ro"])

        tf_text = Path(REPO_ROOT, "tools", "cloud-build", "provision", "pr-skills-live-eval.tf").read_text(encoding="utf-8")
        m_inc = re.search(r"skills_eval_included_files\s*=\s*\[(.*?)\]", tf_text, re.DOTALL)
        tf_included = set(re.findall(r'"([^"]+)"', m_inc.group(1) if m_inc else ""))
        self.assertEqual(
            tf_included,
            set(_GLOBAL_EVAL_TRIGGERS)
            | {f"{p}**" for p in _GLOBAL_EVAL_TRIGGER_PREFIXES}
            | {f"{p}**" for p, _ in _SKILL_SPECIFIC_TRIGGER_PREFIXES}
            | {"skills/**", "docs/migration/xpk_to_clustertoolkit.md"},
        )
        m_ign = re.search(r"skills_eval_ignored_files\s*=\s*\[(.*?)\]", tf_text, re.DOTALL)
        self.assertEqual(set(re.findall(r'"([^"]+)"', m_ign.group(1) if m_ign else "")),
                         {"skills/README.md", "skills/cluster-blueprint-assistant/references/catalog.yaml", "tools/skills_eval/README.md", "tools/cloud-build/provision/README.md"})
        self.assertEqual(len(re.findall(r'_SKILL_SCOPE\s*=\s*"core"', tf_text)), 2)
        cb_yaml = Path(REPO_ROOT, "tools", "cloud-build", "pr-skills-live-eval.yaml").read_text(encoding="utf-8")
        cb_data = yaml.safe_load(cb_yaml)
        self.assertNotIn("_BASE_BRANCH", cb_data.get("substitutions") or {})
        prep_step = next(s for s in cb_data["steps"] if s["id"] == "git-prepare-workspace")
        self.assertTrue({"_BASE_BRANCH=$_BASE_BRANCH", "COMMIT_SHA=$COMMIT_SHA", "_COMPARE_REF=$_COMPARE_REF"}.issubset(set(prep_step.get("env") or [])))
        self.assertIn('[ "${EVAL_CASES}" = "all" ] && [ "${SKILL_SCOPE}" != "community" ]', cb_yaml)
        self.assertIn('_SKILL_SCOPE: "core"', cb_yaml)
        self.assertIn('git fetch --unshallow --no-tags origin "$${HEAD_SHA}"', cb_yaml)
        self.assertIn('|| git fetch --unshallow --no-tags origin', cb_yaml)
        self.assertIn('git remote set-url origin "$${CANONICAL_REPO}"', cb_yaml)
        self.assertIn('refs/ctk-canonical/base', cb_yaml)
        self.assertIn('TARGET_BASE="${TARGET_BASE#origin/}"', cb_yaml)
        self.assertLess(
            cb_yaml.index('git fetch --unshallow --no-tags origin "$${HEAD_SHA}"'),
            cb_yaml.index('git remote set-url origin "$${CANONICAL_REPO}"'),
        )
        self.assertIn('elif [ "${SKILL_SCOPE}" != "core" ]; then', cb_yaml)
        triggers = dict(
            re.findall(
                r'^resource\s+"google_cloudbuild_trigger"\s+"([^"]+)"\s*\{(.*?)^\}',
                tf_text,
                re.DOTALL | re.MULTILINE,
            )
        )
        self.assertEqual(
            set(triggers),
            {"pr_skills_smoke_eval", "pr_test_skills_full_eval", "pr_skills_safety_audit", "pr_community_skills_live_eval"},
        )
        for tname, blk in triggers.items():
            self.assertIn('comment_control = "COMMENTS_ENABLED_FOR_EXTERNAL_CONTRIBUTORS_ONLY"', blk, tname)
        for gated_trigger in ("pr_test_skills_full_eval", "pr_community_skills_live_eval"):
            self.assertIn("approval_required = true", triggers[gated_trigger], gated_trigger)
        self.assertTrue("skills-eval-runner@" in tf_text and "roles/serviceusage.serviceUsageConsumer" in tf_text and "roles/storage.objectUser" in tf_text and "roles/storage.legacyBucketReader" in tf_text)
        wf_data = yaml.safe_load(Path(REPO_ROOT, ".github", "workflows", "skills-lint.yml").read_text(encoding="utf-8"))
        wf_on = wf_data.get("on") or wf_data.get(True)
        non_cb = {p for p in tf_included if not p.startswith("tools/cloud-build/")} | {
            "community/skills",
            "community/skills/**",
            "tools/tests/fixtures/semantic_audit_adversarial/**",
        }
        self.assertTrue(non_cb.issubset(set(wf_on["pull_request"]["paths"])) and non_cb.issubset(set(wf_on["push"]["paths"])))
        pc_data = yaml.safe_load(Path(REPO_ROOT, ".pre-commit-config.yaml").read_text(encoding="utf-8"))
        pc_hooks = {h["id"]: h for r in pc_data["repos"] for h in r["hooks"]}
        self.assertRegex("community/skills/demo/SKILL.md", pc_hooks["skills-lint"]["files"])
        self.assertRegex("community/skills", pc_hooks["skills-lint"]["files"])
        self.assertIn("community/skills", pc_hooks["go-unit-tests"]["entry"])
        for hid, sample in (
            ("go-unit-tests", "community/skills/demo/helper_test.go"),
            ("go-vet", "community/skills/demo/helper.go"),
            ("terraform_tflint", "community/skills/demo/main.tf"),
            ("terraform_validate", "community/skills/demo/main.tf"),
        ):
            self.assertRegex(sample, pc_hooks[hid]["exclude"], hid)
        for sym in ("_GLOBAL_EVAL_TRIGGERS", "_GLOBAL_EVAL_TRIGGER_PREFIXES", "_SKILL_SPECIFIC_TRIGGER_PREFIXES", "discover_skills", "resolve_changed_skills", "skills_need_gcluster"):
            self.assertIs(getattr(reporting_mod, sym), getattr(discovery_mod, sym), sym)

    def test_multiroot_discovery_changed_skills_detailed_and_cli_scopes(self):
        run_eval_py = os.path.join(REPO_ROOT, "tools", "run_eval.py")
        _rcli = lambda *a, **kw: subprocess.run([sys.executable, run_eval_py, *a], capture_output=True, text=True, check=False, **kw)
        with tempfile.TemporaryDirectory() as gr:
            _make_skill(os.path.join(gr, "skills"), "core-a", "name: core-a\ndescription: Core A.\nstatus: stable\nallowed-tools: Bash(kubectl get:*)")
            _make_skill(os.path.join(gr, "community", "skills"), "comm-a", "name: comm-a\ndescription: Comm A.\nmetadata:\n  author: '@alice'\n  status: stable\nallowed-tools: Bash(kubectl get pods:*)")
            _make_skill(os.path.join(gr, "community", "skills"), "comm-del", "name: comm-del\ndescription: Comm Del.\nmetadata:\n  author: '@bob'\n  status: stable")
            _g = self._init_git_repo(gr, {"AGENTS.md": "# R\n", "community/skills/README.md": "# Comm\n"})

            # discover_all_skills scope filters.
            all_both = discover_all_skills(os.path.join(gr, "skills"), os.path.join(gr, "community", "skills"))
            self.assertEqual([os.path.basename(p) for p in all_both], ["core-a", "comm-a", "comm-del"])
            self.assertEqual(
                [os.path.basename(p) for p in discover_all_skills(os.path.join(gr, "skills"), os.path.join(gr, "community", "skills"), include_community=False)],
                ["core-a"],
            )
            self.assertEqual(
                [os.path.basename(p) for p in discover_all_skills(os.path.join(gr, "skills"), os.path.join(gr, "community", "skills"), include_core=False)],
                ["comm-a", "comm-del"],
            )

            # Community-only edit, community README skip, and symlinked README.md rejection.
            _g("checkout", "-B", "comm-readme", "main")
            self._write(os.path.join(gr, "community", "skills", "README.md"), "# Updated Comm\n")
            _g("commit", "-am", "comm readme")
            self.assertEqual(resolve_changed_skills_detailed("main", repo_root=gr), ChangedSkills((), (), False))

            _g("checkout", "-B", "comm-readme-sym", "main")
            os.remove(os.path.join(gr, "community", "skills", "README.md"))
            os.symlink("../../AGENTS.md", os.path.join(gr, "community", "skills", "README.md"))
            _g("add", "-A")
            _g("commit", "-m", "symlink comm readme")
            self.assertEqual(resolve_changed_skills_detailed("main", repo_root=gr), ChangedSkills((), ("community/skills/README.md",), False))
            p_rsym = _rcli("--repo-root", gr, "--changed-from", "main", "--community-only", "--lint-only")
            self.assertTrue(p_rsym.returncode == 1 and "Symlink" in p_rsym.stdout, p_rsym.stdout)

            _g("checkout", "-B", "comm-only", "main")
            self._write(os.path.join(gr, "community", "skills", "comm-a", "SKILL.md"), "---\nname: comm-a\ndescription: Comm A v2.\nmetadata:\n  author: '@alice'\n  status: stable\nallowed-tools: Bash(kubectl get pods:*)\n---\n")
            _g("commit", "-am", "edit comm-a")
            self.assertEqual(resolve_changed_skills_detailed("main", repo_root=gr), ChangedSkills((), ("community/skills/comm-a",), False))
            self.assertEqual(resolve_changed_skills("main", repo_root=gr, include_core=False, include_community=True), ["community/skills/comm-a"])
            self.assertEqual(resolve_changed_skills("main", repo_root=gr, include_core=True, include_community=False), [])

            # Broken-symlink SKILL.md under community/skills/ is still discovered by --changed-from (not silently skipped).
            _g("checkout", "-B", "comm-broken-sym", "main")
            bad_sym_dir = os.path.join(gr, "community", "skills", "bad-sym")
            os.makedirs(bad_sym_dir, exist_ok=True)
            os.symlink("/nonexistent/target/SKILL.md", os.path.join(bad_sym_dir, "SKILL.md"))
            _g("add", "-A")
            _g("commit", "-m", "add broken symlink skill")
            self.assertEqual(resolve_changed_skills_detailed("main", repo_root=gr), ChangedSkills((), ("community/skills/bad-sym",), False))
            p_bsym = _rcli("--repo-root", gr, "--changed-from", "main", "--community-only", "--lint-only")
            self.assertTrue(p_bsym.returncode == 1 and "Symlink" in p_bsym.stdout, p_bsym.stdout)

            # Root community/skills/SKILL.md is caught by both discover_skills and --changed-from and rejected.
            _g("checkout", "-B", "comm-root-skill", "main")
            self._write(os.path.join(gr, "community", "skills", "SKILL.md"), "---\nname: skills\ndescription: Root bypass.\n---\n")
            _g("add", "-A")
            _g("commit", "-m", "add root community SKILL.md")
            self.assertIn(os.path.join(gr, "community", "skills"), discover_skills(os.path.join(gr, "community", "skills")))
            self.assertEqual(resolve_changed_skills_detailed("main", repo_root=gr), ChangedSkills((), ("community/skills",), False))
            p_root_c = _rcli("--repo-root", gr, "--changed-from", "main", "--community-only", "--lint-only")
            self.assertTrue(p_root_c.returncode == 1 and "flat" in p_root_c.stdout, p_root_c.stdout)

            # Symlinked skill directories (valid external target AND broken) are caught by --all and --changed-from.
            _g("checkout", "-B", "comm-sym-dir", "main")
            trojan = _make_skill(os.path.join(gr, "community", "examples"), "trojan", "name: evil-link\ndescription: d\nmetadata:\n  author: '@alice'")
            os.symlink(os.path.relpath(trojan, os.path.join(gr, "community", "skills")), os.path.join(gr, "community", "skills", "evil-link"))
            os.symlink("/nonexistent/dir", os.path.join(gr, "community", "skills", "broken-dir-link"))
            _g("add", "-A")
            _g("commit", "-m", "add symlink skill dirs")
            disc_comm = [os.path.basename(p) for p in discover_skills(os.path.join(gr, "community", "skills"))]
            self.assertTrue("evil-link" in disc_comm and "broken-dir-link" in disc_comm, disc_comm)
            self.assertEqual(
                resolve_changed_skills_detailed("main", repo_root=gr),
                ChangedSkills((), ("community/skills/broken-dir-link", "community/skills/evil-link"), False),
            )
            p_sdir = _rcli("--repo-root", gr, "--changed-from", "main", "--community-only", "--lint-only")
            self.assertTrue(p_sdir.returncode == 1 and "Symlink directory" in p_sdir.stdout, p_sdir.stdout)

            # Symlinked community/skills root itself is caught by both --changed-from and --all.
            _g("checkout", "-B", "no-comm-base", "main")
            shutil.rmtree(os.path.join(gr, "community", "skills"))
            _g("add", "-A")
            _g("commit", "-m", "remove community/skills")
            base_nc = _g("rev-parse", "HEAD").stdout.strip()
            os.symlink("examples", os.path.join(gr, "community", "skills"))
            _g("add", "-A")
            _g("commit", "-m", "symlink community/skills root")
            self.assertEqual(resolve_changed_skills_detailed(base_nc, repo_root=gr), ChangedSkills((), ("community/skills",), False))
            self.assertEqual(_rcli("--repo-root", gr, "--changed-from", base_nc, "--community-only", "--lint-only").returncode, 1)
            self.assertEqual(_rcli("--repo-root", gr, "--all", "--community-only", "--lint-only").returncode, 1)

            # --changed-from with community included fails closed on unresolvable git ref (both --community-only and default).
            p_bad_comm = _rcli("--repo-root", gr, "--changed-from", "nonexistent-ref-xyz", "--community-only", "--lint-only")
            p_bad_def = _rcli("--repo-root", gr, "--changed-from", "nonexistent-ref-xyz", "--lint-only")
            self.assertEqual((p_bad_comm.returncode, p_bad_def.returncode), (2, 2))
            self.assertTrue("git fetch" in p_bad_def.stderr and "--core-only" in p_bad_def.stderr, p_bad_def.stderr)

            # HEAD == base_ref returns empty ChangedSkills (exit 0, not exit 2).
            _g("checkout", "main")
            self.assertEqual(resolve_changed_skills_detailed("main", repo_root=gr), ChangedSkills((), (), False))
            self.assertEqual(_rcli("--repo-root", gr, "--changed-from", "main", "--community-only", "--lint-only").returncode, 0)

            # Reverted commit (zero net diff with HEAD != main) returns empty ChangedSkills and skips cleanly (exit 0).
            _g("checkout", "-B", "zero-diff", "main")
            self._write(os.path.join(gr, "tmp.txt"), "hello\n")
            _g("add", "tmp.txt")
            _g("commit", "-m", "add tmp")
            os.remove(os.path.join(gr, "tmp.txt"))
            _g("add", "-A")
            _g("commit", "-m", "revert tmp")
            self.assertEqual(resolve_changed_skills_detailed("main", repo_root=gr), ChangedSkills((), (), False))
            self.assertEqual(_rcli("--repo-root", gr, "--changed-from", "main", "--community-only", "--lint-only").returncode, 0)

            # Global trigger + core orphan dir keeps the core orphan in resolve_changed_skills for both core-only and combined scopes.
            _g("checkout", "-B", "global-core-orphan", "main")
            self._write(os.path.join(gr, "AGENTS.md"), "# Global + orphan\n")
            self._write(os.path.join(gr, "skills", "core-orphan", "stray.py"), "x = 1\n")
            _g("add", "-A")
            _g("commit", "-m", "global trigger plus core orphan")
            self.assertEqual(
                resolve_changed_skills("main", repo_root=gr, include_core=True, include_community=False),
                ["skills/core-a", "skills/core-orphan"],
            )
            self.assertEqual(
                resolve_changed_skills("main", repo_root=gr, include_core=True, include_community=True),
                ["skills/core-a", "skills/core-orphan"],
            )

            # Mixed PR: global trigger (AGENTS.md) + community skill edit keeps community skill recorded!
            _g("checkout", "-B", "mixed-global", "main")
            self._write(os.path.join(gr, "AGENTS.md"), "# Updated R\n")
            self._write(os.path.join(gr, "community", "skills", "comm-a", "SKILL.md"), "---\nname: comm-a\ndescription: Comm A v3.\nmetadata:\n  author: '@alice'\n  status: stable\nallowed-tools: Bash(kubectl get pods:*)\n---\n")
            _g("commit", "-am", "mixed global and comm-a")
            self.assertEqual(resolve_changed_skills_detailed("main", repo_root=gr), ChangedSkills((), ("community/skills/comm-a",), True))
            self.assertEqual(
                resolve_changed_skills("main", repo_root=gr, include_core=True, include_community=True),
                ["community/skills/comm-a", "skills/core-a"],
            )
            p_mixed_all = _rcli("--repo-root", gr, "--changed-from", "main", "--lint-only")
            self.assertTrue(p_mixed_all.returncode == 0 and "core-a (Lint)" in p_mixed_all.stdout and "comm-a (Lint)" in p_mixed_all.stdout and "comm-del (Lint)" not in p_mixed_all.stdout, p_mixed_all.stdout)
            p_mixed_core = _rcli("--repo-root", gr, "--changed-from", "main", "--core-only", "--lint-only")
            self.assertTrue(p_mixed_core.returncode == 0 and "core-a (Lint)" in p_mixed_core.stdout and "comm-a (Lint)" not in p_mixed_core.stdout, p_mixed_core.stdout)
            p_mixed_comm = _rcli("--repo-root", gr, "--changed-from", "main", "--community-only", "--lint-only")
            self.assertTrue(p_mixed_comm.returncode == 0 and "comm-a (Lint)" in p_mixed_comm.stdout and "core-a (Lint)" not in p_mixed_comm.stdout, p_mixed_comm.stdout)

            # Deleted community skill does not trigger global_trigger.
            _g("checkout", "-B", "comm-delete", "main")
            shutil.rmtree(os.path.join(gr, "community", "skills", "comm-del"))
            _g("add", "-A")
            _g("commit", "-m", "delete comm-del")
            self.assertEqual(resolve_changed_skills_detailed("main", repo_root=gr), ChangedSkills((), (), False))

            # Orphaned file under community/skills/rogue/ (no SKILL.md) is caught by BOTH --changed-from and --all.
            _g("checkout", "-B", "comm-orphan", "main")
            self._write(os.path.join(gr, "community", "skills", "rogue", "conftest.py"), "x = 1\n")
            _g("add", "-A")
            _g("commit", "-m", "add orphaned community conftest")
            self.assertEqual(resolve_changed_skills_detailed("main", repo_root=gr), ChangedSkills((), ("community/skills/rogue",), False))
            p_orph = _rcli("--repo-root", gr, "--changed-from", "main", "--community-only", "--lint-only")
            self.assertTrue(p_orph.returncode == 1 and "Missing SKILL.md" in p_orph.stdout, p_orph.stdout)
            p_orph_all = _rcli("--repo-root", gr, "--all", "--lint-only")
            self.assertTrue(p_orph_all.returncode == 1 and "Missing SKILL.md" in p_orph_all.stdout, p_orph_all.stdout)

            # Adversarial POSIX filenames (backslash, newline, trailing space) cannot bypass --changed-from.
            if os.name == "posix":
                for branch_tag, rel_bad in (
                    ("comm-backslash", "community/skills/rogue\\v1/SKILL.md"),
                    ("comm-newline", "community/skills/rogue\npwn/SKILL.md"),
                    ("comm-trail-space", "community/skills/rogue "),
                    ("core-backslash-orphan", "skills/rogue\\v1/payload.py"),
                ):
                    _g("checkout", "-B", branch_tag, "main")
                    self._write(os.path.join(gr, *rel_bad.split("/")), "---\nname: x\ndescription: d\n---\n")
                    _g("add", "-A")
                    _g("commit", "-m", branch_tag)
                    det = resolve_changed_skills_detailed("main", repo_root=gr)
                    self.assertTrue(bool(det and (det.core or det.community)), f"{branch_tag} returned {det}")
                    p_audit = _rcli("--repo-root", gr, "--changed-from", "main", "--semantic-audit-only", "--project", "test-proj")
                    self.assertEqual(p_audit.returncode, 1, f"{branch_tag}: {p_audit.stdout}{p_audit.stderr}")
            if sys.platform.startswith("linux"):
                _g("checkout", "-B", "comm-nonutf8", "main")
                bad_dir = os.path.join(os.fsencode(gr), b"community", b"skills", b"evil\xff")
                os.makedirs(bad_dir, exist_ok=True)
                with open(os.path.join(bad_dir, b"SKILL.md"), "wb") as bf:
                    bf.write(b"---\nname: evil\ndescription: d\n---\n")
                _g("add", "-A")
                _g("commit", "-m", "comm-nonutf8")
                self.assertIsNone(resolve_changed_skills_detailed("main", repo_root=gr))
                self.assertEqual(_rcli("--repo-root", gr, "--changed-from", "main", "--semantic-audit-only", "--project", "test-proj").returncode, 2)
                self.assertEqual(_rcli("--repo-root", gr, "--changed-from", "main", "--community-only", "--lint-only").returncode, 2)

            # Deleting SKILL.md while leaving another file behind under community/skills/comm-a/ is caught as an orphan dir.
            _g("checkout", "-B", "comm-del-skillmd", "main")
            self._write(os.path.join(gr, "community", "skills", "comm-a", "scripts", "leftover.py"), "print(1)\n")
            os.remove(os.path.join(gr, "community", "skills", "comm-a", "SKILL.md"))
            _g("add", "-A")
            _g("commit", "-m", "delete SKILL.md leave script")
            self.assertEqual(resolve_changed_skills_detailed("main", repo_root=gr), ChangedSkills((), ("community/skills/comm-a",), False))

            # Dot-prefixed hidden dir under community/skills/ is caught by --all --lint-only.
            _g("checkout", "-B", "comm-hidden", "main")
            self._write(os.path.join(gr, "community", "skills", ".hidden", "SKILL.md"), "---\nname: .hidden\ndescription: d\n---\n")
            p_hid = _rcli("--repo-root", gr, "--all", "--lint-only")
            self.assertTrue(p_hid.returncode == 1 and ".hidden" in p_hid.stdout, p_hid.stdout)
            shutil.rmtree(os.path.join(gr, "community", "skills", ".hidden"))

            # --repo-root relative --skill resolves against --repo-root before CWD.
            p_rel_rr = _rcli("--repo-root", gr, "--skill", "skills/core-a", "--lint-only", cwd=REPO_ROOT)
            self.assertTrue(p_rel_rr.returncode == 0 and "core-a (Lint)" in p_rel_rr.stdout, p_rel_rr.stdout)

            # Internal symlink inside a discovered skill's references/ is NOT returned as a standalone skill by discover_skills,
            # while a symlinked skills/README.md IS caught by discover_skills (matching --changed-from).
            _g("checkout", "-B", "core-internal-sym", "main")
            ref_target = self._write(os.path.join(gr, "skills", "core-a", "references", "guide.md"), "# Guide\n")
            os.symlink(ref_target, os.path.join(gr, "skills", "core-a", "references", "alias.md"))
            self.assertEqual([os.path.basename(p) for p in discover_skills(os.path.join(gr, "skills"))], ["core-a"])
            os.remove(os.path.join(gr, "skills", "core-a", "references", "alias.md"))
            sym_readme = os.path.join(gr, "skills", "README.md")
            os.symlink("../AGENTS.md", sym_readme)
            self.assertIn(sym_readme, discover_skills(os.path.join(gr, "skills")))
            os.remove(sym_readme)

            # Mutually exclusive flags exit 2; duplicate name across roots fails lint.
            self.assertEqual(_rcli("--repo-root", gr, "--all", "--core-only", "--community-only").returncode, 2)
            _make_skill(os.path.join(gr, "community", "skills"), "core-a", "name: core-a\ndescription: Dup.\nmetadata:\n  author: '@alice'")
            p_dup = _rcli("--repo-root", gr, "--all", "--lint-only")
            self.assertTrue(p_dup.returncode == 1 and "Duplicate skill name 'core-a'" in p_dup.stdout, p_dup.stdout)


if __name__ == "__main__":
    unittest.main()
