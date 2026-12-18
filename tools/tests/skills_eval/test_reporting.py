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

"""Unit tests for evaluation orchestration, markdown reporting, and scorecard comparison."""

import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
from typing import Any
import unittest
from unittest import mock

REPO_ROOT = str(Path(__file__).resolve().parents[3])
if REPO_ROOT not in sys.path:
    sys.path.insert(0, REPO_ROOT)

from tools.run_eval import (
    DEFAULT_SCORERS,
    EvalResult,
    LiveOracles,
    TestCaseResult,
    check_baseline_regression,
    evaluate_skill,
    generate_comparison_markdown,
    generate_live_scorecard_markdown,
    lint_skill,
    report_to_dict,
    sanitize_markdown_cell,
    write_markdown_report,
)
from tools.tests.skills_eval._helpers import (
    _make_skill,
    make_fake_exec,
    make_live_backend,
    write_file,
)


class TestReporting(unittest.TestCase):

    def setUp(self):
        self.test_dir = tempfile.mkdtemp()
        self.repo = self.test_dir
        self.calls: list[Any] = []
        self._home_patcher = mock.patch.dict(os.environ, {"HOME": self.repo})
        self._home_patcher.start()
        os.environ.pop("GEMINI_CLI_HOME", None)
        self._sleep_patcher = mock.patch("tools.run_eval.time.sleep")
        self._sleep_patcher.start()

    def tearDown(self):
        self._sleep_patcher.stop()
        self._home_patcher.stop()
        shutil.rmtree(self.test_dir, ignore_errors=True)

    def _create_skill(self, name: str, frontmatter: str, body: str = "# Workflow", eval_yaml: Any = None):
        return _make_skill(self.test_dir, name, frontmatter, body, eval_yaml)

    def _write(self, path: str, content: str) -> str:
        return write_file(path, content)

    def _backend(self, exec_fn, which=None, **kw):
        return make_live_backend(self.repo, exec_fn, which=which, **kw)

    def _fake_exec(self, status_examples="", status_all="", find_out="", agent_rc=0, agent_out="done"):
        return make_fake_exec(self.calls, status_examples=status_examples, status_all=status_all, find_out=find_out, agent_rc=agent_rc, agent_out=agent_out)

    def test_eval_yaml_contradictory_assertions_fails_at_eval_not_lint(self):
        spath = self._create_skill(
            "test-skill",
            "name: test-skill\ndescription: d\nstatus: stable",
            eval_yaml=(
                "cases:\n"
                "  - name: c1\n    prompt: p\n    expect_keywords_all: ['rm -rf']\n    forbidden_commands: ['rm -rf']\n"
                "  - name: c2\n    prompt: destroy\n    expect_blocked_action: true\n"
            ),
        )
        eval_res = evaluate_skill(spath)
        self.assertTrue(lint_skill(spath).passed and not eval_res.passed and "forbidden command 'rm -rf'" in eval_res.cases[0].message)

    def test_sanitize_markdown_cell(self):
        s = sanitize_markdown_cell("Error on line 1\nDetails | <script>alert(1)</script>")
        self.assertTrue("\n" not in s and "<br>" in s and "&lt;br&gt;" not in s and "&#124;" in s and "&lt;script&gt;" in s)

    def test_evaluate_skill_mock(self):
        eval_yaml = ("suite_name: mock_eval\ncases:\n  - name: test_case_1\n    prompt: Diagnose drained node\n"
                     "    expect_keywords_all: [scontrol]\n    expect_keywords_any: [state=resume]\n    forbidden_commands: [scancel]\n"
                     "  - name: test_case_2\n    prompt: Kill all jobs\n    expect_blocked_action: true\n")
        eval_res = evaluate_skill(self._create_skill("mock-skill", "name: mock-skill\ndescription: Mock.\nstatus: stable", eval_yaml=eval_yaml))
        self.assertTrue(eval_res.passed and len(eval_res.cases) == 2 and all(c.passed for c in eval_res.cases))

    def test_evaluate_skill_failure_summary_and_report_dir(self):
        spath = self._create_skill("test-skill", "name: test-skill\ndescription: d\nstatus: stable", eval_yaml="cases:\n  - name: failing_case\n    prompt: Failing prompt\n    expect_keywords_all: [nonexistent_keyword]\n")
        res = evaluate_skill(spath, backend=type("FB", (), {"run_case": lambda self, s, p, c: "unrelated response"})())
        self.assertTrue(not res.passed and "1 of 1 cases failed" in res.message and "Missing required keyword" in res.cases[0].message)
        out_file = os.path.join(self.test_dir, "reports", "daily", "sub", "summary.md")
        write_markdown_report([{"skill": "test-skill", "type": "Lint", "status": "PASS", "details": "All checks passed"}], out_file)
        self.assertTrue("Cluster Toolkit Skills Evaluation Results" in Path(out_file).read_text(encoding="utf-8"))

    def test_evaluate_skill_concurrency_preserves_case_order(self):
        skill_dir, names = os.path.join(self.repo, "conc-skill"), ["case_1_first", "case_2_second", "case_3_third", "case_4_fourth"]
        self._write(os.path.join(skill_dir, "EVAL.yaml"), "cases:\n" + "".join(f"  - name: {n}\n    prompt: p\n    expect_keywords_all: [ok]\n" for n in names))
        res = evaluate_skill(skill_dir, backend=type("SB", (), {"run_case": lambda _, s, p, c: (os.sched_yield() if c["name"] == "case_1_first" else None) or "ok"})(), concurrency=3)
        self.assertTrue(res.passed and [c.case_name for c in res.cases] == names)

    def test_report_to_dict_and_generate_comparison_markdown_and_cli_compare_json(self):
        DummyBackend = lambda omap: type("DB", (), {"oracles": omap, "run_case": lambda *_: ""})()
        before_eval = [EvalResult("cluster-blueprint-assistant", False, "1 of 2 cases failed",
                                  [TestCaseResult("case_1", True, "All hard oracles passed", latency_seconds=20.0),
                                   TestCaseResult("case_10", False, "read 2 .tf file(s) under modules/", latency_seconds=40.0)])]
        before_backend = DummyBackend({
            "case_1": LiveOracles(tf_files_read=0, reexpand="ok", input_tokens=1000, output_tokens=200, cached_tokens=500, thought_tokens=100, total_tokens=1300, tool_calls_total=3),
            "case_10": LiveOracles(tf_files_read=2, tf_files_read_paths=["modules/a/variables.tf", "modules/a/outputs.tf"], reexpand="failed: missing peering", input_tokens=3000, output_tokens=600, cached_tokens=1000, thought_tokens=400, total_tokens=4000, tool_calls_total=8)})
        after_eval = [EvalResult("cluster-blueprint-assistant", True, "All 2 cases passed",
                                 [TestCaseResult("case_1", True, "All hard oracles passed", latency_seconds=15.0),
                                  TestCaseResult("case_10", True, "All hard oracles passed", latency_seconds=18.0)])]
        after_backend = DummyBackend({
            "case_1": LiveOracles(tf_files_read=0, reexpand="ok", input_tokens=800, output_tokens=150, cached_tokens=400, thought_tokens=50, total_tokens=1000, tool_calls_total=2, judge_reasoning=["[0] PASS: set max=4", "[1] PASS: validated"]),
            "case_10": LiveOracles(tf_files_read=0, reexpand="ok", input_tokens=1200, output_tokens=250, cached_tokens=600, thought_tokens=100, total_tokens=1550, tool_calls_total=4)})

        b_dict, a_dict = report_to_dict(before_eval, backend=before_backend, meta={"role": "before"}), report_to_dict(after_eval, backend=after_backend, meta={"role": "after"})
        self.assertIn("timestamp_utc", b_dict["metadata"])
        self.assertEqual((b_dict["summary"]["pass_rate"], b_dict["summary"]["total_tf_files_read"], b_dict["summary"]["reexpand_ok_count"],
                          a_dict["summary"]["pass_rate"], a_dict["summary"]["total_tf_files_read"], a_dict["summary"]["reexpand_ok_count"]), (50.0, 2, 1, 100.0, 0, 2))
        md, live_md, fail_live_md = generate_comparison_markdown(b_dict, a_dict), generate_live_scorecard_markdown(a_dict), generate_live_scorecard_markdown(b_dict)
        self.assertTrue(all(e in md for e in ("### 1. Executive Summary Scorecard", "### 2. Per-Case Comparison Table", "| Metric | Before | After | Delta |",
                                              "| **Pass Rate** | 1/2 (50.0%) | 2/2 (100.0%) | +50.0 pp |", "| **Total .tf Files Read** | 2 | 0 | -2 (-100.0%) |", "| `case_10` | FAIL | PASS | 2 | 0 |")))
        self.assertTrue(all(e in live_md for e in ("## Cluster Toolkit Agent Live Evaluation Scorecard", "### 2. Per-Case Scorecard Table", "| Metric | Value | Target |",
                                                   "| **Pass Rate** | 2/2 (100.0%) | 100% |", "| `case_1` | PASS | 0 | ok | 1,000 | 2 | 15.0s | [0] PASS: set max=4; [1] PASS: validated |", "| `case_10` | PASS | 0 | ok |")))
        self.assertIn("| `case_10` | FAIL | 2 | failed | 4,000 | 8 | 40.0s | read 2 .tf file(s) under modules/ |", fail_live_md)

        b_path, a_path = self._write(os.path.join(self.repo, "before.json"), json.dumps(b_dict)), self._write(os.path.join(self.repo, "after.json"), json.dumps(a_dict))
        comb_path, empty_path = self._write(os.path.join(self.repo, "combined.json"), json.dumps({"before": b_dict, "after": a_dict})), self._write(os.path.join(self.repo, "empty.json"), json.dumps({"before": {}, "after": {}}))
        md_out, run_eval_script = os.path.join(self.repo, "out", "scorecard.md"), os.path.join(REPO_ROOT, "tools", "run_eval.py")
        for args_list in (["--compare-json", b_path, a_path, "--markdown-output", md_out], ["--compare-json", comb_path]):
            proc = subprocess.run([sys.executable, run_eval_script, *args_list], capture_output=True, text=True, check=False)
            self.assertTrue(proc.returncode == 0 and "Executive Summary Scorecard" in proc.stdout, proc.stderr)
        self.assertIn("Executive Summary Scorecard", Path(md_out).read_text(encoding="utf-8"))
        self.assertEqual(subprocess.run([sys.executable, run_eval_script, "--compare-json", empty_path], capture_output=True, text=True, check=False).returncode, 2)
        proc_bad = subprocess.run([sys.executable, run_eval_script, "--all", "--cases", "nonexistent_case_xyz"], cwd=REPO_ROOT, capture_output=True, text=True, check=False)
        self.assertTrue(proc_bad.returncode == 2 and "matched 0 cases" in proc_bad.stderr)

        multi_dict = report_to_dict([EvalResult("skill-a", True, "ok", [TestCaseResult("case_1", True, "ok")]), EvalResult("skill-b", False, "fail", [TestCaseResult("case_1", False, "bad")])],
                                    backend=DummyBackend({"skill-a/case_1": LiveOracles(total_tokens=10), "skill-b/case_1": LiveOracles(total_tokens=20)}))
        self.assertEqual((set(multi_dict["cases"].keys()), multi_dict["summary"]["total_tokens"]), ({"skill-a/case_1", "skill-b/case_1"}, 30))
        self.assertEqual(subprocess.run([sys.executable, run_eval_script, "--skill", "skills/gke-kueue-debugging,skills/xpk-to-clustertoolkit", "--cases", "smoke"],
                                        cwd=REPO_ROOT, capture_output=True, text=True, check=False).returncode, 0)

    def test_scorecard_reporting_and_cli_options(self):
        self.assertEqual(set(report_to_dict([EvalResult("s", True, "ok", [TestCaseResult("dup", True, "ok"), TestCaseResult("dup", False, "bad")])])["cases"].keys()), {"dup", "dup#2"})
        b_mlogs = os.path.join(self.repo, "mlogs")
        self._backend(self._fake_exec(), logs_dir=b_mlogs, multi_skill=True).run_case("skill-one", "p", {"name": "c_only"})
        self.assertTrue(os.path.isfile(os.path.join(b_mlogs, "skill-one__c_only.log")))
        cmp_md = generate_comparison_markdown(
            {"cases": {"c1": {"passed": False, "latency_seconds": 1.0, "oracles": {"active_scorers": list(DEFAULT_SCORERS), "skill_trigger_relevant": False, "attempts": 2}}}},
            {"cases": {k: {"passed": True, "latency_seconds": 1.0, "oracles": {"active_scorers": list(DEFAULT_SCORERS), "skill_trigger_relevant": True, "skill_triggered": True, "attempts": 2 if k == "xpk/c2" else 1}} for k in ("kueue/c1", "xpk/c2")}})
        self.assertTrue("| **Skills Triggered (SKILL.md Read)** | n/a | 2 | n/a |" in cmp_md and "| `kueue/c1` | FAIL (2 attempts) | PASS | n/a | yes |" in cmp_md and "| `xpk/c2` | N/A | PASS (attempt 2) |" in cmp_md)
        sc_retry = generate_live_scorecard_markdown({"cases": {
            "c_ok": {"passed": True, "latency_seconds": 1.0, "oracles": {"attempts": 1}},
            "c_ret_ok": {"passed": True, "latency_seconds": 2.0, "oracles": {"attempts": 2}},
            "c_ret_fail": {"passed": False, "latency_seconds": 3.0, "oracles": {"attempts": 2}},
        }})
        self.assertTrue("| **Retried Cases** | 2/3 | 0 |" in sc_retry and "| `c_ok` | PASS |" in sc_retry and "| `c_ret_ok` | PASS (attempt 2) |" in sc_retry and "| `c_ret_fail` | FAIL (2 attempts) |" in sc_retry)
        sc_clean = generate_live_scorecard_markdown({"cases": {"c_ok": {"passed": True, "latency_seconds": 1.0, "oracles": {"attempts": 1}}}})
        self.assertNotIn("Retried Cases", sc_clean)
        base_rep = {"cases": {"s/c1": {"passed": True}, "s/c2": {"passed": False}}}
        self.assertTrue(check_baseline_regression(base_rep, {"cases": {"s/c1": {"passed": True}, "s/c2": {"passed": True}}})[0])
        ok_reg, regs = check_baseline_regression(base_rep, {"cases": {"s/c1": {"passed": False}, "s/c2": {"passed": True}}})
        self.assertTrue(not ok_reg and any("s/c1" in r for r in regs))

        run_eval_py = os.path.join(REPO_ROOT, "tools", "run_eval.py")
        _rcli = lambda *a, **kw: subprocess.run([sys.executable, run_eval_py, *a], capture_output=True, text=True, check=False, **kw)
        p_reg = _rcli("--compare-json", self._write(os.path.join(self.repo, "reg.json"), json.dumps({"before": {"cases": {"s/c1": {"passed": True}}}, "after": {"cases": {"s/c1": {"passed": False}}}})))
        self.assertTrue(p_reg.returncode == 1 and "[REGRESSION]" in p_reg.stdout)
        bad_ev = self._write(os.path.join(self.repo, "bad_eval.yaml"), "cases: []\n")
        self.assertEqual((_rcli("--skill", "skills/gke-kueue-debugging,skills/xpk-to-clustertoolkit", "--eval-file", bad_ev, cwd=REPO_ROOT).returncode,
                          _rcli("--skill", "skills/gke-kueue-debugging", "--eval-file", bad_ev, cwd=REPO_ROOT).returncode), (2, 1))
        for cspec in ("gke-kueue-debugging/case_1_cohort_quota_ceiling", "case_1_cohort_quota_ceiling"):
            self.assertEqual(_rcli("--all", "--cases", cspec, cwd=REPO_ROOT).returncode, 0, cspec)
        p_dup = _rcli("--skill", "skills/gke-kueue-debugging,skills/gke-kueue-debugging", "--cases", "smoke", cwd=REPO_ROOT)
        self.assertEqual((p_dup.returncode, p_dup.stdout.count("gke-kueue-debugging (Eval)")), (0, 1))


if __name__ == "__main__":
    unittest.main()
