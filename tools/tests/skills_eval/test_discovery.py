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
    _GLOBAL_EVAL_TRIGGERS,
    _GLOBAL_EVAL_TRIGGER_PREFIXES,
    discover_skills,
    resolve_changed_skills,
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
            for sn, tool, ev_hdr in (("s-reexp", "gcluster explain", "extra_scorers: [blueprint_hygiene]\n"), ("s-ro", "kubectl get", "")):
                _make_skill(os.path.join(gr, "skills"), sn, f"name: {sn}\ndescription: d\ncompatibility: c\nmetadata:\n  status: stable\nallowed-tools: Bash({tool}:*)",
                            eval_yaml=f"{ev_hdr}cases:\n  - name: c1\n    prompt: p\n    expect_keywords_all: [ok]\n")
            for cs in ("xpk-to-clustertoolkit", "cluster-blueprint-assistant", "s-other"):
                _make_skill(os.path.join(gr, "custom_skills"), cs, f"name: {cs}\ndescription: d\nstatus: stable")
            _g = self._init_git_repo(gr, {"AGENTS.md": "# R\n", "llms.txt": "l\n", "llms-full.txt": "lf\n", "skills/README.md": "# D\n", "skills/s-ro/references/catalog.yaml": "modules: []\n",
                                          "docs/migration/xpk_to_clustertoolkit.md": "# X\n", "tools/catalog-gen/main.go": "package main\n", "pkg/catalog/catalog.go": "package catalog\n",
                                          "tools/skills_eval/README.md": "# SE\n", "tools/cloud-build/provision/README.md": "# P\n", "cmd/root.go": "package cmd\n"})
            _g("checkout", "-b", "feat-one")
            self._write(os.path.join(gr, "skills", "s-ro", "SKILL.md"), "---\nname: s-ro\ndescription: d2\ncompatibility: c\nmetadata:\n  status: stable\nallowed-tools: Bash(kubectl get:*)\n---\n")
            _g("commit", "-am", "touch s-ro")
            self.assertEqual(resolve_changed_skills("main", skills_dir="skills", repo_root=gr), ["skills/s-ro"])

            _g("checkout", "-B", "feat-skip", "main")
            for rel, body in (("skills/README.md", "# D2\n"), ("skills/s-ro/references/catalog.yaml", "modules: [a]\n"),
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
                         {"skills/README.md", "skills/**/references/catalog.yaml", "tools/skills_eval/README.md", "tools/cloud-build/provision/README.md"})
        m_full = re.search(r'resource\s+"google_cloudbuild_trigger"\s+"pr_test_skills_full_eval"\s*\{(.*)\}', tf_text, re.DOTALL)
        full_blk = m_full.group(1) if m_full else ""
        self.assertTrue("approval_required = true" in full_blk and 'comment_control = "COMMENTS_ENABLED_FOR_EXTERNAL_CONTRIBUTORS_ONLY"' in full_blk)
        self.assertTrue("skills-eval-runner@" in tf_text and "roles/serviceusage.serviceUsageConsumer" in tf_text and "roles/storage.objectUser" in tf_text and "roles/storage.legacyBucketReader" in tf_text)
        wf_data = yaml.safe_load(Path(REPO_ROOT, ".github", "workflows", "skills-lint.yml").read_text(encoding="utf-8"))
        wf_on = wf_data.get("on") or wf_data.get(True)
        non_cb = {p for p in tf_included if not p.startswith("tools/cloud-build/")}
        self.assertTrue(non_cb.issubset(set(wf_on["pull_request"]["paths"])) and non_cb.issubset(set(wf_on["push"]["paths"])))
        for sym in ("_GLOBAL_EVAL_TRIGGERS", "_GLOBAL_EVAL_TRIGGER_PREFIXES", "_SKILL_SPECIFIC_TRIGGER_PREFIXES", "discover_skills", "resolve_changed_skills", "skills_need_gcluster"):
            self.assertIs(getattr(reporting_mod, sym), getattr(discovery_mod, sym), sym)


if __name__ == "__main__":
    unittest.main()
