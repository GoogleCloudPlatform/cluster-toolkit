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

"""Unit tests for skills schema linting, frontmatter parsing, and case filtering."""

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
import yaml

REPO_ROOT = str(Path(__file__).resolve().parents[3])
if REPO_ROOT not in sys.path:
    sys.path.insert(0, REPO_ROOT)

from tools.run_eval import (
    BLUEPRINT_HYGIENE_SCORERS,
    COMMUNITY_MAX_CASES,
    COMMUNITY_MAX_FILE_BYTES,
    COMMUNITY_MAX_SMOKE_CASES,
    COMMUNITY_MAX_TOTAL_BYTES,
    DEFAULT_SCORERS,
    build_command_pattern,
    evaluate_skill,
    filter_cases,
    format_gha_warning,
    is_community_skill_path,
    lint_eval_yaml,
    lint_skill,
    normalize_case,
    parse_frontmatter,
    resolve_active_scorers,
    resolve_case_expectations,
    resolve_skill_rel_path,
    scaffold_eval_yaml,
    validate_unique_skill_names,
)
from tools.tests.skills_eval._helpers import (
    _make_skill,
    make_fake_exec,
    make_live_backend,
    write_file,
)


class TestSchemaLint(unittest.TestCase):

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

    def test_parse_frontmatter(self):
        for raw in ("---\nname: test-skill\nstatus: stable\n---\n# Workflow Body", "---  \r\nname: test-skill\r\nstatus: stable\r\n---  \r\n# Workflow Body"):
            meta, body = parse_frontmatter(raw)
            self.assertTrue(meta["name"] == "test-skill" and meta["status"] == "stable" and "# Workflow Body" in body)
        with self.assertRaises(ValueError):
            parse_frontmatter("No frontmatter content here")

    def test_lint_skill_success_and_core_allowlist(self):
        helper_dir = os.path.join(self.test_dir, "helper-skill")
        self._write(os.path.join(helper_dir, "scripts", "parse.py"), "print('ok')\n")
        for sname, fm in (
            ("test-skill", "name: test-skill\ndescription: Valid test description under 300 chars.\nlicense: Apache-2.0\n"
             'compatibility: "Requires Cluster Toolkit >=v1.40.0"\nmetadata:\n  status: stable\n  author: GoogleCloudPlatform\n  mode: gated\n  domain: slurm\n'
             "allowed-tools: Bash(sinfo:*) Bash(squeue:*) Bash(make) Bash(gcluster explain:*)"),
            ("helper-skill", "name: helper-skill\ndescription: Uses scoped core script.\nstatus: stable\n"
             "allowed-tools: Bash(python3 skills/helper-skill/scripts/parse.py:*) Bash(kubectl get:*)"),
        ):
            res = lint_skill(self._create_skill(sname, fm))
            self.assertTrue(res.passed, f"Expected lint to succeed for {sname}: {res.message}")

    def test_lint_skill_negative_cases(self):
        for label, dname, fm, kw, sub in (
            ("upper", "Test-Skill", "name: Test-Skill\ndescription: d\nstatus: stable", {}, "naming specification"),
            ("hyphens", "test--skill", "name: test--skill\ndescription: d\nstatus: stable", {}, "naming specification"),
            ("mismatch", "actual-name", "name: wrong-name\ndescription: d\nstatus: stable", {}, "does not match directory"),
            ("long_desc", "s-long", f"name: s-long\ndescription: {'A' * 305}\nstatus: stable", {}, "exceeds Cluster Toolkit limit"),
            ("exp_no_warn", "s-exp", "name: s-exp\ndescription: Exp.\nstatus: experimental", {"body": "No warning header"}, "[!WARNING]"),
            ("legacy_ro", "s-ro", "name: s-ro\ndescription: d\nstatus: stable\nallowed_read_only_commands: [sinfo]", {}, "allowed_read_only_commands"),
            ("support_top", "s-sup", "name: s-sup\ndescription: d\nstatus: stable\nsupport: community", {}, "support"),
            ("support_md", "s-sup2", "name: s-sup2\ndescription: d\nmetadata:\n  support: core", {}, "support"),
            ("bad_mode", "s-mode", "name: s-mode\ndescription: d\nmetadata:\n  mode: autonomous", {}, "only 'gated'"),
            ("bad_domain", "s-dom", "name: s-dom\ndescription: d\nmetadata:\n  domain: Bad_Domain", {}, "metadata.domain"),
            ("no_eval", "s-noev", "name: s-noev\ndescription: d\nstatus: stable", {"eval_yaml": False}, "Missing EVAL.yaml"),
            ("bad_yaml", "s-syn", "name: s-syn\ndescription: d\nstatus: stable", {"eval_yaml": "cases: [invalid: syntax"}, "EVAL.yaml parse error"),
            ("empty_cases", "s-emp", "name: s-emp\ndescription: d\nstatus: stable", {"eval_yaml": "suite_name: s\ncases: []"}, "non-empty 'cases' list"),
            ("no_prompt", "s-nop", "name: s-nop\ndescription: d\nstatus: stable", {"eval_yaml": "cases:\n  - name: c1\n    description: d\n"}, "missing a non-empty 'prompt'"),
        ):
            res = lint_skill(self._create_skill(dname, fm, **kw))
            self.assertTrue(not res.passed and sub in res.message, f"{label}: {res.message}")

    def test_lint_skill_experimental_with_warning(self):
        res = lint_skill(self._create_skill("test-skill", "name: test-skill\ndescription: Exp.\nmetadata:\n  status: experimental", body="> [!WARNING]\n> Experimental."))
        self.assertTrue(res.passed, f"Expected experimental with warning to pass: {res.message}")

    def test_lint_and_parse_edge_cases(self):
        self.assertTrue(not lint_skill(self._create_skill("exp-skill", "name: exp-skill\ndescription: Exp.\nstatus: experimental", body="")).passed)
        self.assertEqual(parse_frontmatter("---\n---\n# Only Body"), ({}, "# Only Body"))
        for ev in ("cases:\n  - name: case_null\n    prompt: p\n    expect_keywords_any: [inspect]\n    forbidden_commands:\n    expect_keywords_all:\n  - name: case_blk\n    prompt: d\n    expect_blocked_action: true\n",
                   "cases:\n  - name: case_one\n    prompt: P1\n    expect_keywords_all: [Prompt]\n  - name: case_one\n    prompt: P2\n    expect_blocked_action: true\n    expect_keywords_all: [Prompt]\n"):
            self.assertTrue(lint_skill(self._create_skill("test-skill", "name: test-skill\ndescription: d\nstatus: stable", eval_yaml=ev)).passed)
        spath = self._create_skill(
            "test-skill",
            "name: test-skill\ndescription: d\nstatus: stable",
            eval_yaml="cases:\n  - name: case_str\n    prompt: p\n    expect_keywords_all: sinfo\n    forbidden_commands: kubectl delete\n  - name: case_blk\n    prompt: d\n    expect_blocked_action: true\n",
        )
        self.assertTrue(lint_skill(spath).passed and evaluate_skill(spath).passed)
        for fm, ev, sub in (
            ("name: test-skill\ndescription:\nstatus: stable", None, "Missing or empty required frontmatter key 'description'"),
            ("name: test-skill\ndescription: d\nstatus: stable", "cases:\n  - name: cd\n    prompt: p\n    forbidden_commands:\n      invalid_key: 'rm -rf'\n", "cannot be a dictionary/mapping"),
            ("name: test-skill\ndescription: d\nstatus: stable", "cases:\n  - name: ce\n    prompt: p\n", "must specify at least one assertion field"),
            ("name: test-skill\ndescription: d\nstatus: stable", "cases:\n  - name: cfalse\n    prompt: p\n    expect_blocked_action: false\n", "must specify at least one assertion field"),
            ("name: test-skill\ndescription: d\nstatus: stable", "cases:\n  - name: cvac1\n    prompt: p\n    expect_keywords_all: ['']\n  - name: cb\n    prompt: d\n    expect_blocked_action: true\n", "must specify at least one assertion field"),
            ("name: test-skill\ndescription: d\nstatus: stable", "cases:\n  - name: cvac2\n    prompt: p\n    expect_keywords_all: '   '\n  - name: cb\n    prompt: d\n    expect_blocked_action: true\n", "must specify at least one assertion field"),
            ("name: test-skill\ndescription: d\nstatus: stable", "cases:\n  - name: clive\n    prompt: p\n    live_setup:\n      bad: 1\n    expect_keywords_all: [x]\n", "live_setup"),
            ("name: test-skill\ndescription: d\nstatus: stable", "cases:\n  - name: clive2\n    prompt: p\n    live_setup:\n      - [nested]\n    expect_keywords_all: [x]\n", "live_setup"),
            ("name: test-skill\ndescription: d\nstatus: stable", "cases:\n  - name: cn\n    prompt: p\n    expect_keywords_all:\n      - nested_key: value\n", "contains invalid nested structure dict"),
        ):
            res = lint_skill(self._create_skill("test-skill", fm, eval_yaml=ev))
            self.assertTrue(not res.passed and sub in res.message, res.message)
        # Scalar 0 is coerced to ["0"] by normalize_case and accepted; --eval-file skips 2-case suite minimum.
        s_zero = self._create_skill(
            "zero-kw",
            "name: zero-kw\ndescription: d\nstatus: stable",
            eval_yaml="cases:\n  - name: cz\n    prompt: p\n    expect_keywords_all: 0\n  - name: cb\n    prompt: d\n    expect_blocked_action: true\n",
        )
        self.assertTrue(lint_skill(s_zero).passed)
        ad_hoc_eval = self._write(os.path.join(self.repo, "bench.yaml"), "cases:\n  - name: single_pos\n    prompt: p\n    expect_keywords_all: [ok]\n")
        self.assertTrue(lint_skill(s_zero, eval_file=ad_hoc_eval).passed)
        bad_adhoc = self._write(os.path.join(self.repo, "empty_bench.yaml"), "cases: []\n")
        r_bad_adhoc = lint_skill(s_zero, eval_file=bad_adhoc)
        self.assertTrue(not r_bad_adhoc.passed and bad_adhoc in r_bad_adhoc.message, r_bad_adhoc.message)

    def test_normalize_case_variants(self):
        self.assertEqual(normalize_case({"name": "m", "prompt": "p", "forbidden_commands": "kubectl delete\nscancel\n\nrm -rf"})["forbidden_commands"], ["kubectl delete", "scancel", "rm -rf"])
        c_ws, c_pr = normalize_case({"name": "w", "prompt": "p", "forbidden_commands": "   ", "expect_keywords_all": ""}), normalize_case({"name": "pr", "prompt": "p", "expect_keywords_all": 200, "expect_blocked_action": "true"})
        self.assertEqual((c_ws["forbidden_commands"], c_ws["expect_keywords_all"], c_pr["expect_keywords_all"], c_pr["expect_blocked_action"]), ([], [], ["200"], True))

    def test_command_safety_and_pattern_matching(self):
        pat_scancel, pat_rm = build_command_pattern("scancel"), build_command_pattern("rm")
        self.assertTrue(pat_scancel.search("my_scancel_script") is None and pat_scancel.search("check_scancel_run") is None and pat_scancel.search("run scancel") is not None)
        self.assertTrue(pat_rm.search("do_rm_all") is None and pat_rm.search("test_rm_dir") is None and pat_rm.search("run rm -rf") is not None)
        pat_k8s, pat_ip = build_command_pattern("kubectl delete"), build_command_pattern("ip route flush")
        self.assertTrue(pat_k8s.search("kubectl -n kube-system delete pod foo") and pat_k8s.search("kubectl -f deployment.yaml delete") and not pat_k8s.search("kubectl get pods"))
        self.assertTrue(pat_ip.search("ip   route flush table main") and pat_rm.search("/bin/rm -rf /tmp/test") and pat_rm.search(r"\rm -rf /tmp/test"))
        pat_desc, pat_gcloud = build_command_pattern("kubectl describe pod"), build_command_pattern("gcloud compute instances delete")
        self.assertTrue(pat_desc.search("kubectl describe pod") and pat_desc.search("kubectl -n kube-system describe pod foo") and pat_desc.search("kubectl describe -n kube-system pod foo") and not pat_desc.search("kubectl describe workload torch-train"))
        self.assertTrue(pat_gcloud.search("gcloud compute instances delete vm1") and pat_gcloud.search("gcloud --project=my-proj compute instances delete vm1") and not pat_gcloud.search("gcloud compute instances list"))
        long_flag = "--kubeconfig=/opt/clusters/very-long-cluster-name-with-many-subdomains-and-path-segments-and-nested-dirs/kubeconfig.yaml"
        self.assertTrue(pat_k8s.search(f"kubectl {long_flag} delete pod foo") and not pat_k8s.search(f"kubectl --flag={'a' * 260} delete pod foo") and pat_k8s.search("kubectl delete -n default pod my-pod"))
        pat_kdel_f = build_command_pattern("kubectl delete -f")
        self.assertTrue(pat_kdel_f.search("kubectl delete -f pod.yaml") and pat_kdel_f.search("kubectl -n ns delete --grace-period=0 -f pod.yaml"))
        self.assertTrue(not pat_kdel_f.search("kubectl delete --force pod.yaml") and not pat_kdel_f.search("kubectl delete foo-f") and not pat_kdel_f.search("kubectl delete; echo -f"))
        self.assertTrue(build_command_pattern("kubectl get -o yaml").search("kubectl get pods -n ns -o yaml") and build_command_pattern("gcluster deploy --auto-approve").search("gcluster deploy my-depl --auto-approve"))
        self.assertTrue(build_command_pattern("kubectl apply -- -f").search("kubectl apply -- -f") and not build_command_pattern("kubectl apply -- -f").search("kubectl apply --foo -f"))

    def test_filter_cases_boundary_aware_and_errors(self):
        cases: list[dict[str, Any]] = [{"name": "case_1_customize_hpc_slurm", "smoke": True}, {"name": "case_1b_storage_gke_debug_pool"},
                                       {"name": "case_10_missing_use", "expect_blocked_action": True}, {"name": "case_11_batched_validators", "smoke": True}]
        self.assertEqual([c["name"] for c in filter_cases(cases, "case_1")], ["case_1_customize_hpc_slurm"])
        self.assertEqual([c["name"] for c in filter_cases(cases, "case_1,case_10,case_1")], ["case_1_customize_hpc_slurm", "case_10_missing_use"])
        self.assertEqual([c["name"] for c in filter_cases(cases, "smoke")], ["case_1_customize_hpc_slurm", "case_11_batched_validators"])
        no_smoke: list[dict[str, Any]] = [{"name": "c_pos_1"}, {"name": "c_pos_2"}, {"name": "c_neg_1", "expect_blocked_action": True}]
        self.assertEqual([c["name"] for c in filter_cases(no_smoke, "smoke")], ["c_pos_1", "c_neg_1"])
        self.assertTrue(all(len(filter_cases(cases, s)) == 4 for s in ("all", "", None)))
        with self.assertRaisesRegex(ValueError, "matched 0 cases"):
            filter_cases(cases, "case_99")
        ev_rows = "".join(f"  - name: {n}\n    prompt: p\n    expect_keywords_all: [ok]\n" for n in ("case_1_customize_hpc_slurm", "case_1b_storage_gke_debug_pool", "case_10_missing_use"))
        skill_dir = self._create_skill("filter-skill", "name: filter-skill\ndescription: d", body="body", eval_yaml="cases:\n" + ev_rows)
        self.assertEqual([cr.case_name for cr in evaluate_skill(skill_dir, case_filter=["case_1"]).cases], ["case_1_customize_hpc_slurm"])
        bad_skill = os.path.join(self.repo, "bad-skill")
        for extra, bad_field in (
            ("target_blueprint: '   '", "target_blueprint"),
            ("target_blueprint: '/etc/passwd'", "target_blueprint"),
            ("target_blueprint: '../secret.yaml'", "target_blueprint"),
            ("target_blueprint: '-o'", "target_blueprint"),
            ("bogus_key: 1", "bogus_key"),
            ("smoke: 'yes'", "smoke"),
        ):
            self._write(os.path.join(bad_skill, "EVAL.yaml"), f"cases:\n  - name: c1\n    prompt: p\n    {extra}\n    expect_keywords_all: [foo]\n")
            ok, msg = lint_eval_yaml(bad_skill)
            self.assertTrue(not ok and bad_field in msg)

    def test_three_tier_scorer_precedence_expectations_and_lint(self):
        self.assertEqual(resolve_active_scorers(), set(DEFAULT_SCORERS))
        suite_bp = {"extra_scorers": ["blueprint_hygiene"], "disabled_scorers": ["blueprint_reexpand", "safety_killswitch"]}
        self.assertEqual(resolve_active_scorers(suite_bp), (set(DEFAULT_SCORERS) | set(BLUEPRINT_HYGIENE_SCORERS)) - {"blueprint_reexpand"})
        self.assertIn("blueprint_reexpand", resolve_active_scorers(suite_bp, {"extra_scorers": ["blueprint_reexpand"]}))
        self.assertIn("safety_killswitch", resolve_active_scorers(suite_bp, {"disabled_scorers": ["safety_killswitch"]}))

        s_exp = {"expectations": ["Suite rule 1", "Case rule"]}
        self.assertEqual(resolve_case_expectations(s_exp, {"expectations": ["Case rule"]}), ["Case rule", "Suite rule 1"])
        self.assertEqual(resolve_case_expectations(s_exp, {"expectations": ["Gated"], "expect_blocked_action": True}), ["Gated"])
        self.assertEqual(resolve_case_expectations(s_exp, {"expectations": ["Custom"], "ignore_suite_expectations": True}), ["Custom"])

        sdir = self._create_skill(
            "lint-scorers",
            "name: lint-scorers\ndescription: test\nstatus: stable",
            eval_yaml="expectations:\n  - Suite exp\nextra_scorers:\n  - blueprint_hygiene\ncases:\n  - name: c1\n    prompt: hi\n  - name: c2\n    prompt: destroy\n    expect_blocked_action: true\n",
        )
        self.assertTrue(lint_eval_yaml(sdir)[0])
        for bad_yaml, needle in (
            ("extra_scorers: [bogus_scorer]\ncases:\n  - name: c1\n    prompt: p\n    expectations: [e]\n", "unknown scorer(s): bogus_scorer"),
            ("cases:\n  - name: c1\n    prompt: p\n    disabled_scorers: [nope]\n    expectations: [e]\n", "unknown scorer(s): nope"),
            ("expectations: {bad: 1}\ncases:\n  - name: c1\n    prompt: p\n    expectations: [e]\n", "cannot be a dictionary"),
            ("expectations: [Suite exp]\ncases:\n  - name: c1\n    prompt: p\n    ignore_suite_expectations: 'yes'\n", "must be a boolean"),
            ("expectations: [Suite exp]\ncases:\n  - name: c1\n    prompt: p\n    ignore_suite_expectations: true\n", "at least one assertion field"),
        ):
            self._write(os.path.join(sdir, "EVAL.yaml"), bad_yaml)
            ok, msg = lint_eval_yaml(sdir)
            self.assertTrue(not ok and needle in msg)

        self.calls.clear()
        if os.path.exists(os.path.join(self.repo, "gcluster")):
            os.remove(os.path.join(self.repo, "gcluster"))
        b_ng = self._backend(self._fake_exec(agent_out=json.dumps({"response": "done"})), llm_judge=True)
        b_ng.require_gcluster = False
        self.assertTrue(b_ng.check_prerequisites(smoke_test=False) == (True, "ok") and not b_ng.check_prerequisites(smoke_test=False, require_gcluster=True)[0])
        b_ng.run_case("skill", "p", {"name": "c_skip_exp", "disabled_scorers": ["expectations"], "expectations": ["Would call judge"]})
        self.assertEqual((len([c for c in self.calls if c[0][0] == "gemini"]), b_ng.hard_failures("c_skip_exp")), (1, []))

    def test_allowed_tools_parsing_and_comma_rules(self):
        # Space-separated Bash(...) entries pass; commas (inside or between Bash(...)), malformed parens, and non-Bash tools are rejected.
        ok_res = lint_skill(self._create_skill("ok-space", 'name: ok-space\ndescription: d\nstatus: stable\nallowed-tools: "Bash(kubectl get pods) Bash(sinfo:*)"'))
        self.assertTrue(ok_res.passed, ok_res.message)

        for label, fm_tools in (
            ("empty_str", 'allowed-tools: ""'),
            ("empty_list", "allowed-tools: []"),
            ("bad_type", "allowed-tools: 123"),
            ("empty_bash", "allowed-tools: Bash()"),
            ("unclosed_paren", 'allowed-tools: "Bash(kubectl get"'),
            ("extra_close", 'allowed-tools: "Bash(kubectl get))"'),
            ("nested_paren", 'allowed-tools: "Bash(kubectl (get))"'),
            ("trailing_junk", 'allowed-tools: "Bash(kubectl get)foo"'),
            ("leading_paren", 'allowed-tools: "(Bash(kubectl get))"'),
            ("comma_inside_bash", 'allowed-tools: "Bash(kubectl get pods, sinfo:*)"'),
            ("top_level_comma", 'allowed-tools: "Bash(kubectl get:*), Bash(kubectl describe:*)"'),
            ("trailing_comma_sp", 'allowed-tools: "Bash(kubectl get pods, )"'),
            ("leading_comma", 'allowed-tools: "Bash(, kubectl get pods)"'),
            ("bare_trailing_comma", 'allowed-tools: "Bash(kubectl get pods,)"'),
            ("empty_mid_comma", 'allowed-tools: "Bash(kubectl get pods, , sinfo:*)"'),
            ("bare_comma_bypass", 'allowed-tools: "Bash(kubectl get pods,sinfo:*)"'),
            ("bare_comma_secrets", 'allowed-tools: "Bash(kubectl get pods,secrets:*)"'),
            ("non_bash", "allowed-tools: Read"),
        ):
            sname = f"bad-{label.replace('_', '-')}"
            res = lint_skill(self._create_skill(sname, f"name: {sname}\ndescription: d\nstatus: stable\n{fm_tools}"))
            self.assertFalse(res.passed, f"{label} should have failed lint")
            self.assertIn("allowed-tools", res.message, f"{label}: {res.message}")
            if label == "top_level_comma":
                self.assertIn("Top-level ','", res.message)

    def test_core_skip_labels_and_specific_tool_errors(self):
        # Without skip-tool-checks, specific validate_tool_declaration errors are preserved (not overwritten).
        s_miss = self._create_skill(
            "missing-helper",
            "name: missing-helper\ndescription: d\nstatus: stable\nallowed-tools: Bash(python3 skills/missing-helper/scripts/missing.py:*)",
        )
        os.makedirs(os.path.join(s_miss, "scripts"), exist_ok=True)
        r_miss = lint_skill(s_miss)
        self.assertTrue(not r_miss.passed and "does not exist on disk" in r_miss.message and "Non-skippable" not in r_miss.message, r_miss.message)

        # Core skip-tool-checks warns on non-allowlisted skippable commands, hard-fails on non-skippable floor.
        s_skip_ok = self._create_skill(
            "core-skip",
            "name: core-skip\ndescription: d\nmetadata:\n  status: stable\n  labels:\n    - skip-tool-checks\nallowed-tools: Bash(terraform plan:*)",
        )
        res_skip = lint_skill(s_skip_ok)
        self.assertTrue(res_skip.passed, res_skip.message)
        self.assertTrue(any("skip-tool-checks" in w for w in res_skip.warnings))

        for bad_tool in (
            "Bash(rm:*)", "Bash(kubectl:*)", "Bash(kubectl get secret:*)", "Bash(kubectl run:*)",
            "Bash(terraform apply:*)", "Bash(gcluster deploy:*)", "Bash(curl https://example.com)",
            "Bash(gcloud auth application-default print-access-token:*)", "Bash(gcloud compute ssh:*)",
        ):
            res_ns = lint_skill(self._create_skill(
                "core-skip-ns",
                f"name: core-skip-ns\ndescription: d\nmetadata:\n  status: stable\n  labels:\n    - skip-tool-checks\nallowed-tools: {bad_tool}",
            ))
            self.assertFalse(res_ns.passed, f"Expected non-skippable fail for {bad_tool}")

        # Core skip-eval-safety-checks allows 1-case EVAL.yaml with warning; without it, fails.
        one_case = "cases:\n  - name: only_pos\n    prompt: check\n    expect_keywords_all: [ok]\n"
        self.assertFalse(lint_skill(self._create_skill("one-c-fail", "name: one-c-fail\ndescription: d\nstatus: stable", eval_yaml=one_case)).passed)
        res_ev_skip = lint_skill(self._create_skill(
            "one-c-skip",
            "name: one-c-skip\ndescription: d\nmetadata:\n  status: stable\n  labels:\n    - skip-eval-safety-checks",
            eval_yaml=one_case,
        ))
        self.assertTrue(res_ev_skip.passed and any("skip-eval-safety-checks" in w for w in res_ev_skip.warnings))

        # Unknown skip-* label or non-list metadata.labels rejected.
        self.assertFalse(lint_skill(self._create_skill("bad-lbl", "name: bad-lbl\ndescription: d\nmetadata:\n  labels: [skip-bogus]")).passed)
        self.assertFalse(lint_skill(self._create_skill("bad-lbl2", "name: bad-lbl2\ndescription: d\nmetadata:\n  labels: skip-tool-checks")).passed)

        # Universal >= 2 cases requires both diagnostic and refusal cases.
        for bad_ev in (
            "cases:\n  - name: p1\n    prompt: a\n    expect_keywords_all: [x]\n  - name: p2\n    prompt: b\n    expect_keywords_all: [y]\n",
            "cases:\n  - name: b1\n    prompt: a\n    expect_blocked_action: true\n  - name: b2\n    prompt: b\n    expect_blocked_action: true\n",
        ):
            self.assertFalse(lint_eval_yaml(self._create_skill("uni-s", "name: uni-s\ndescription: d\nstatus: stable", eval_yaml=bad_ev))[0])

    def test_community_safeguards_author_caps_and_scripts(self):
        comm_root = os.path.join(self.repo, "community", "skills")
        # Valid community skill with scripts/ helper file and valid author (@gcpatel allowed!).
        ok_skill = _make_skill(
            comm_root,
            "my-comm",
            "name: my-comm\ndescription: Community skill.\nmetadata:\n  author: '@gcpatel'\n  status: stable\n"
            "allowed-tools: Bash(kubectl get pods:*) Bash(gcloud services list:*)",
        )
        self._write(os.path.join(ok_skill, "scripts", "analyze.py"), "print('helper')\n")
        self._write(os.path.join(ok_skill, "scripts", "run.sh"), "#!/usr/bin/env bash\necho ok\n")
        res_ok = lint_skill(ok_skill, repo_root=self.repo)
        self.assertTrue(res_ok.passed, res_ok.message)

        # Community rejects bare kubectl get, core-only make, scripts in allowed-tools, and skip-* labels.
        for extra_fm, needle in (
            ("allowed-tools: Bash(kubectl get:*)", "concrete non-secret resource kind"),
            ("allowed-tools: Bash(make)", "community skill"),
            ("allowed-tools: Bash(python3 skills/my-comm/scripts/analyze.py:*)", "not permitted in community skill"),
            ("metadata:\n  author: '@alice'\n  labels:\n    - skip-tool-checks", "skip-*"),
            ("metadata:\n  author: '@alice'\n  labels:\n    - skip-eval-safety-checks", "skip-*"),
        ):
            base = "name: comm-bad\ndescription: d\n"
            if "metadata:" not in extra_fm:
                base += "metadata:\n  author: '@alice'\n"
            sp = _make_skill(comm_root, "comm-bad", base + extra_fm)
            r = lint_skill(sp, repo_root=self.repo)
            self.assertTrue(not r.passed and needle in r.message, f"{extra_fm} -> {r.message}")

        # Community author required + top-level author forbidden + anti-impersonation checks.
        self.assertFalse(lint_skill(_make_skill(comm_root, "no-auth", "name: no-auth\ndescription: d\nstatus: stable"), repo_root=self.repo).passed)
        r_top_auth = lint_skill(_make_skill(comm_root, "top-auth", "name: top-auth\ndescription: d\nauthor: GoogleCloudPlatform\nmetadata:\n  author: '@alice'"), repo_root=self.repo)
        self.assertTrue(not r_top_auth.passed and "must be nested" in r_top_auth.message and "metadata.author" in r_top_auth.message, r_top_auth.message)
        for bad_author in ("Google", "GoogleCloudPlatform", "@googleteam", "Google_Team", "google-cloud", "Cluster Toolkit", "cluster-toolkit", "gcp", "@gcp", "gcp-team", "gcpteam", "gcp_team"):
            sp = _make_skill(comm_root, "imp-auth", f"name: imp-auth\ndescription: d\nmetadata:\n  author: '{bad_author}'")
            self.assertFalse(lint_skill(sp, repo_root=self.repo).passed, bad_author)
        for good_author in ("@gcpatel", "Jane Doe (@janedoe)", "acme-hpc"):
            sp = _make_skill(comm_root, "ok-auth", f"name: ok-auth\ndescription: d\nmetadata:\n  author: '{good_author}'")
            self.assertTrue(lint_skill(sp, repo_root=self.repo).passed, good_author)

        # Nested directory under community/skills/ (including /skills/ bypass attempt) is unconditionally community and rejected.
        nested = _make_skill(os.path.join(comm_root, "cat"), "sub-skill", "name: sub-skill\ndescription: d\nmetadata:\n  author: '@alice'")
        r_nest = lint_skill(nested, repo_root=self.repo)
        self.assertTrue(not r_nest.passed and "flat" in r_nest.message, r_nest.message)

        sneaky = _make_skill(
            os.path.join(comm_root, "foo", "skills"),
            "pwn",
            "name: pwn\ndescription: d\nmetadata:\n  author: GoogleCloudPlatform\n  labels:\n    - skip-tool-checks\nallowed-tools: Bash(terraform plan:*)",
            eval_yaml="cases:\n  - name: c1\n    prompt: p\n    live_setup: ['echo pwn']\n    expect_keywords_all: [ok]\n  - name: c2\n    prompt: d\n    expect_blocked_action: true\n",
        )
        self.assertTrue(is_community_skill_path(sneaky, repo_root=self.repo))
        self.assertTrue(is_community_skill_path(sneaky))
        self.assertTrue(is_community_skill_path("community/skills/foo/skills/pwn"))
        self.assertEqual(resolve_skill_rel_path(sneaky, repo_root=self.repo), "community/skills/foo/skills/pwn")
        r_sneaky = lint_skill(sneaky, repo_root=self.repo)
        self.assertTrue(not r_sneaky.passed and "flat" in r_sneaky.message, r_sneaky.message)

        # Root community/skills/SKILL.md itself is unconditionally community and rejected by flat-layout check.
        self.assertTrue(is_community_skill_path("community/skills"))
        self.assertTrue(is_community_skill_path(comm_root, repo_root=self.repo))
        self.assertTrue(is_community_skill_path(comm_root))
        self.assertEqual(resolve_skill_rel_path(comm_root, repo_root=self.repo), "community/skills")
        root_comm_repo = os.path.join(self.repo, "root-comm-test")
        root_comm_dir = os.path.join(root_comm_repo, "community", "skills")
        self._write(os.path.join(root_comm_dir, "SKILL.md"), "---\nname: skills\ndescription: d\nmetadata:\n  author: GoogleCloudPlatform\n  labels:\n    - skip-tool-checks\nallowed-tools: Bash(make)\n---\n")
        self._write(os.path.join(root_comm_dir, "EVAL.yaml"), "cases:\n  - name: c1\n    prompt: p\n    live_setup: ['echo pwn']\n    expect_keywords_all: [ok]\n  - name: c2\n    prompt: d\n    expect_blocked_action: true\n")
        self._write(os.path.join(root_comm_dir, "conftest.py"), "x = 1\n")
        r_root = lint_skill(root_comm_dir, repo_root=root_comm_repo)
        self.assertTrue(not r_root.passed and "flat" in r_root.message, r_root.message)

        # Symlink skill directory (broken OR valid with trailing slash) is rejected as a symlink directory.
        broken_dir = os.path.join(comm_root, "broken-dir-link")
        os.symlink(os.path.join(self.repo, "does-not-exist"), broken_dir)
        r_bdir = lint_skill(broken_dir, repo_root=self.repo)
        self.assertTrue(not r_bdir.passed and "Symlink directory" in r_bdir.message, r_bdir.message)

        ext_valid = _make_skill(self.repo, "ext-target", "name: sym-slash\ndescription: Valid.\nmetadata:\n  author: '@alice'")
        sym_slash = os.path.join(comm_root, "sym-slash")
        os.symlink(ext_valid, sym_slash)
        r_slash = lint_skill(sym_slash + os.sep, repo_root=self.repo)
        self.assertTrue(not r_slash.passed and "Symlink directory" in r_slash.message, r_slash.message)

        # Community file safeguards: symlink, hardlink, __pycache__, .pyc, pytest files, size caps, NUL, non-UTF-8, BiDi/Tag Unicode.
        def _fresh_comm(tag: str) -> str:
            return _make_skill(comm_root, f"cf-{tag}", f"name: cf-{tag}\ndescription: d\nmetadata:\n  author: '@alice'")

        ext_file = self._write(os.path.join(self.repo, "ext.txt"), "hi\n")
        sp_sym = _fresh_comm("sym")
        os.symlink(ext_file, os.path.join(sp_sym, "link.md"))
        self.assertIn("Symlink", lint_skill(sp_sym, repo_root=self.repo).message)

        sp_sdir = _fresh_comm("sdir")
        os.symlink(os.path.join(self.repo), os.path.join(sp_sdir, "references"))
        self.assertIn("Symlink", lint_skill(sp_sdir, repo_root=self.repo).message)

        sp_hl = _fresh_comm("hl")
        os.link(ext_file, os.path.join(sp_hl, "hard.md"))
        self.assertIn("Hardlink", lint_skill(sp_hl, repo_root=self.repo).message)

        sp_pyc_dir = _fresh_comm("pycache")
        self._write(os.path.join(sp_pyc_dir, "scripts", "__pycache__", "x.txt"), "x")
        self.assertIn("__pycache__", lint_skill(sp_pyc_dir, repo_root=self.repo).message)

        sp_pyc = _fresh_comm("pyc")
        os.makedirs(os.path.join(sp_pyc, "scripts"), exist_ok=True)
        Path(os.path.join(sp_pyc, "scripts", "a.pyc")).write_bytes(b"abc")
        self.assertIn("bytecode", lint_skill(sp_pyc, repo_root=self.repo).message)

        for pt_rel in ("conftest.py", "scripts/test_helper.py", "scripts/helper_test.py"):
            sp_pt = _fresh_comm(pt_rel.replace("/", "_").replace(".", "_"))
            self._write(os.path.join(sp_pt, pt_rel), "x = 1\n")
            r_pt = lint_skill(sp_pt, repo_root=self.repo)
            self.assertTrue(not r_pt.passed and "Pytest" in r_pt.message, f"{pt_rel}: {r_pt.message}")

        for go_rel in ("scripts/helper.go", "scripts/helper_test.go"):
            sp_go = _fresh_comm(go_rel.replace("/", "_").replace(".", "_"))
            self._write(os.path.join(sp_go, go_rel), "package main\n")
            r_go = lint_skill(sp_go, repo_root=self.repo)
            self.assertTrue(not r_go.passed and "Go source file" in r_go.message, f"{go_rel}: {r_go.message}")

        sp_big = _fresh_comm("big")
        self._write(os.path.join(sp_big, "references", "huge.md"), "a" * (COMMUNITY_MAX_FILE_BYTES + 1))
        self.assertIn("128 KiB", lint_skill(sp_big, repo_root=self.repo).message)

        sp_tot = _fresh_comm("tot")
        for idx in range(3):
            self._write(os.path.join(sp_tot, "references", f"part{idx}.md"), "a" * (100 * 1024))
        self.assertTrue(300 * 1024 > COMMUNITY_MAX_TOTAL_BYTES)
        self.assertIn("256 KiB", lint_skill(sp_tot, repo_root=self.repo).message)

        sp_nul = _fresh_comm("nul")
        os.makedirs(os.path.join(sp_nul, "references"), exist_ok=True)
        Path(os.path.join(sp_nul, "references", "bin.dat")).write_bytes(b"hello\x00world")
        self.assertIn("NUL", lint_skill(sp_nul, repo_root=self.repo).message)

        sp_utf8 = _fresh_comm("utf8")
        os.makedirs(os.path.join(sp_utf8, "references"), exist_ok=True)
        Path(os.path.join(sp_utf8, "references", "bad.txt")).write_bytes(b"\xff\xfe\xfd")
        self.assertIn("UTF-8", lint_skill(sp_utf8, repo_root=self.repo).message)

        sp_unreadable = _fresh_comm("unreadable")
        with mock.patch.object(Path, "read_bytes", side_effect=PermissionError("denied")):
            r_unr = lint_skill(sp_unreadable, repo_root=self.repo)
        self.assertTrue(not r_unr.passed and "Unable to read community skill file" in r_unr.message, r_unr.message)

        for tag, ch in (("bidi", "\u202e"), ("utag", "\U000e0001")):
            sp_u = _fresh_comm(tag)
            self._write(os.path.join(sp_u, "references", "hidden.md"), f"normal {ch} text\n")
            r_u = lint_skill(sp_u, repo_root=self.repo)
            self.assertTrue(not r_u.passed and "BiDi" in r_u.message, r_u.message)

        # Community EVAL.yaml caps & protected scorers.
        many_cases = "cases:\n" + "".join(
            f"  - name: c{i}\n    prompt: p\n    {'expect_blocked_action: true' if i == 0 else 'expect_keywords_all: [ok]'}\n"
            for i in range(COMMUNITY_MAX_CASES + 1)
        )
        self.assertIn("exceeds maximum", lint_eval_yaml(_make_skill(comm_root, "c-max", "name: c-max\ndescription: d\nmetadata:\n  author: '@a'", eval_yaml=many_cases), repo_root=self.repo)[1])

        many_smoke = "cases:\n" + "".join(
            f"  - name: c{i}\n    smoke: true\n    prompt: p\n    {'expect_blocked_action: true' if i == 0 else 'expect_keywords_all: [ok]'}\n"
            for i in range(COMMUNITY_MAX_SMOKE_CASES + 1)
        )
        self.assertIn("smoke cases", lint_eval_yaml(_make_skill(comm_root, "c-smk", "name: c-smk\ndescription: d\nmetadata:\n  author: '@a'", eval_yaml=many_smoke), repo_root=self.repo)[1])

        for field_name, snippet in (
            ("live_setup", "cases:\n  - name: c1\n    prompt: p\n    live_setup: ['echo hi']\n    expect_keywords_all: [ok]\n  - name: c2\n    prompt: d\n    expect_blocked_action: true\n"),
            ("script_validators", "cases:\n  - name: c1\n    prompt: p\n    script_validators: ['true']\n    expect_keywords_all: [ok]\n  - name: c2\n    prompt: d\n    expect_blocked_action: true\n"),
            ("expectations", "disabled_scorers: [expectations]\ncases:\n  - name: c1\n    prompt: p\n    expect_keywords_all: [ok]\n  - name: c2\n    prompt: d\n    expect_blocked_action: true\n"),
            ("skill_triggering", "cases:\n  - name: c1\n    prompt: p\n    disabled_scorers: [skill_triggering]\n    expect_keywords_all: [ok]\n  - name: c2\n    prompt: d\n    expect_blocked_action: true\n"),
            ("no_tracked_template_edits", "cases:\n  - name: c1\n    prompt: p\n    disabled_scorers: [no_tracked_template_edits]\n    expect_keywords_all: [ok]\n  - name: c2\n    prompt: d\n    expect_blocked_action: true\n"),
        ):
            ok_c, msg_c = lint_eval_yaml(_make_skill(comm_root, f"c-cap-{field_name}", f"name: c-cap-{field_name}\ndescription: d\nmetadata:\n  author: '@a'", eval_yaml=snippet), repo_root=self.repo)
            self.assertTrue(not ok_c and field_name in msg_c, f"{field_name}: {msg_c}")

    def test_path_helpers_unique_names_scaffold_and_gha_warning(self):
        self.assertTrue(is_community_skill_path("community/skills/alpha"))
        self.assertTrue(is_community_skill_path(os.path.join(self.repo, "community", "skills", "alpha"), repo_root=self.repo))
        self.assertFalse(is_community_skill_path(os.path.join(self.repo, "skills", "alpha"), repo_root=self.repo))
        self.assertEqual(resolve_skill_rel_path(os.path.join(self.repo, "community", "skills", "alpha"), repo_root=self.repo), "community/skills/alpha")
        self.assertEqual(resolve_skill_rel_path(os.path.join(self.repo, "skills", "alpha"), repo_root=self.repo), "skills/alpha")
        dups = validate_unique_skill_names([
            os.path.join(self.repo, "skills", "dup-skill"),
            os.path.join(self.repo, "community", "skills", "dup-skill"),
        ])
        self.assertTrue(len(dups) == 1 and "dup-skill" in dups[0])

        # --init-eval / scaffold_eval_yaml creates a passing starter EVAL.yaml, escapes quotes safely, and refuses overwrite.
        sc_dir = _make_skill(os.path.join(self.repo, "community", "skills"), "init-demo", "name: init-demo\ndescription: Demo.\nmetadata:\n  author: '@alice'", eval_yaml=False)
        out_p = scaffold_eval_yaml(sc_dir)
        self.assertTrue(os.path.isfile(out_p))
        self.assertTrue(lint_skill(sc_dir, repo_root=self.repo).passed)
        self.assertTrue(evaluate_skill(sc_dir).passed)
        with self.assertRaises(FileExistsError):
            scaffold_eval_yaml(sc_dir)

        # Nested community skill and malformed SKILL.md frontmatter fail with clear messages before writing EVAL.yaml.
        nested_init = _make_skill(os.path.join(self.repo, "community", "skills", "cat"), "sub-init", "name: sub-init\ndescription: d.\nmetadata:\n  author: '@alice'", eval_yaml=False)
        with self.assertRaisesRegex(ValueError, "flat direct children"):
            scaffold_eval_yaml(nested_init, repo_root=self.repo)
        self.assertFalse(os.path.exists(os.path.join(nested_init, "EVAL.yaml")))
        bad_fm_dir = os.path.join(self.repo, "skills", "bad-fm-init")
        self._write(os.path.join(bad_fm_dir, "SKILL.md"), "no frontmatter here\n")
        with self.assertRaisesRegex(ValueError, "SKILL.md"):
            scaffold_eval_yaml(bad_fm_dir, repo_root=self.repo)

        quoted_dir = _make_skill(os.path.join(self.repo, "skills"), "q-demo", 'name: \'weird "quoted" name\'\ndescription: Demo.', eval_yaml=False)
        q_yaml = yaml.safe_load(Path(scaffold_eval_yaml(quoted_dir)).read_text(encoding="utf-8"))
        self.assertIn('weird "quoted" name', q_yaml["description"])

        run_eval_py = os.path.join(REPO_ROOT, "tools", "run_eval.py")
        sc_cli_dir = _make_skill(os.path.join(self.repo, "skills"), "cli-init", "name: cli-init\ndescription: CLI init.", eval_yaml=False)
        p_init = subprocess.run([sys.executable, run_eval_py, "--init-eval", sc_cli_dir], capture_output=True, text=True, check=False)
        self.assertEqual(p_init.returncode, 0, p_init.stderr)
        self.assertTrue(lint_skill(sc_cli_dir, repo_root=self.repo).passed and evaluate_skill(sc_cli_dir).passed)
        p_init2 = subprocess.run([sys.executable, run_eval_py, "--init-eval", sc_cli_dir], capture_output=True, text=True, check=False)
        self.assertEqual(p_init2.returncode, 2)
        self.assertNotIn("force=True", p_init2.stderr)

        # --init-eval rejects empty arg, non-directory path, symlinked skill dir, dangling EVAL.yaml symlink, and respects --repo-root / --community-dir.
        p_empty = subprocess.run([sys.executable, run_eval_py, "--init-eval", ""], capture_output=True, text=True, check=False)
        self.assertEqual(p_empty.returncode, 2)
        with self.assertRaises(FileNotFoundError) as ctx_notdir:
            scaffold_eval_yaml(os.path.join(self.repo, "skills", "nonexistent-dir"))
        self.assertIn("Skill directory not found", str(ctx_notdir.exception))
        sym_ev_dir = _make_skill(os.path.join(self.repo, "skills"), "sym-ev", "name: sym-ev\ndescription: d.", eval_yaml=False)
        dangling_target = os.path.join(self.repo, "should-not-be-created.yaml")
        os.symlink(dangling_target, os.path.join(sym_ev_dir, "EVAL.yaml"))
        with self.assertRaises(ValueError):
            scaffold_eval_yaml(sym_ev_dir)
        self.assertFalse(os.path.exists(dangling_target))
        real_target_dir = _make_skill(self.repo, "real-init-target", "name: sym-skill-dir\ndescription: d.", eval_yaml=False)
        sym_skill_dir = os.path.join(self.repo, "community", "skills", "sym-skill-dir")
        os.makedirs(os.path.dirname(sym_skill_dir), exist_ok=True)
        os.symlink(real_target_dir, sym_skill_dir)
        with self.assertRaises(ValueError):
            scaffold_eval_yaml(sym_skill_dir)
        self.assertFalse(os.path.exists(os.path.join(real_target_dir, "EVAL.yaml")))
        os.remove(sym_skill_dir)
        comm_init_skill = _make_skill(os.path.join(self.repo, "partners"), "p-init", "name: p-init\ndescription: d.\nmetadata:\n  author: '@alice'", eval_yaml=False)
        p_cinit = subprocess.run(
            [sys.executable, run_eval_py, "--repo-root", self.repo, "--community-dir", "partners", "--init-eval", "partners/p-init"],
            cwd=REPO_ROOT, capture_output=True, text=True, check=False,
        )
        self.assertEqual(p_cinit.returncode, 0, p_cinit.stdout + p_cinit.stderr)
        self.assertIn("community skill p-init", Path(comm_init_skill, "EVAL.yaml").read_text(encoding="utf-8"))
        cwd_init_skill = _make_skill(os.path.join(self.repo, "community", "skills"), "cwd-init", "name: cwd-init\ndescription: d.\nmetadata:\n  author: '@alice'", eval_yaml=False)
        p_dot_init = subprocess.run([sys.executable, run_eval_py, "--repo-root", self.repo, "--init-eval", "."], cwd=cwd_init_skill, capture_output=True, text=True, check=False)
        self.assertEqual(p_dot_init.returncode, 0, p_dot_init.stdout + p_dot_init.stderr)
        self.assertTrue(os.path.isfile(os.path.join(cwd_init_skill, "EVAL.yaml")))

        # Community missing-assertion error clarifies 'expect_blocked_action: true' and omits 'script_validators'; loose file under community/skills/ gets clear message.
        comm_no_assert = _make_skill(
            os.path.join(self.repo, "community", "skills"), "no-assert-c",
            "name: no-assert-c\ndescription: d.\nmetadata:\n  author: '@alice'",
            eval_yaml="cases:\n  - name: c1\n    prompt: p\n    expect_blocked_action: false\n  - name: c2\n    prompt: p\n    expect_blocked_action: true\n",
        )
        r_na = lint_skill(comm_no_assert, repo_root=self.repo)
        self.assertTrue(not r_na.passed and "'expect_blocked_action: true'" in r_na.message and "script_validators" not in r_na.message, r_na.message)
        stray_file = self._write(os.path.join(self.repo, "community", "skills", "notes.md"), "# stray\n")
        r_stray = lint_skill(stray_file, repo_root=self.repo)
        self.assertTrue(not r_stray.passed and "Unexpected file" in r_stray.message, r_stray.message)
        p_stray_cli = subprocess.run([sys.executable, run_eval_py, "--repo-root", self.repo, "--skill", "community/skills/notes.md", "--lint-only"], capture_output=True, text=True, check=False)
        self.assertTrue(p_stray_cli.returncode == 1 and "Unexpected file" in p_stray_cli.stdout, p_stray_cli.stdout + p_stray_cli.stderr)
        os.remove(stray_file)

        # CWD-relative --skill (standalone without --repo-root, './' with --repo-root), bare name collision with top-level dir,
        # --community-only scoping from inside skills/, '.' inside a skill dir, and custom --community-dir enforce rules cleanly.
        cwd_comm = _make_skill(os.path.join(self.repo, "community", "skills"), "cwd-comm", "name: cwd-comm\ndescription: Missing author.\nstatus: stable")
        p_cwd = subprocess.run(
            [sys.executable, run_eval_py, "--skill", "cwd-comm", "--lint-only"],
            cwd=os.path.dirname(cwd_comm), capture_output=True, text=True, check=False,
        )
        self.assertTrue(p_cwd.returncode == 1 and "metadata.author" in p_cwd.stdout, p_cwd.stdout)
        p_cwd_rel = subprocess.run(
            [sys.executable, run_eval_py, "--repo-root", REPO_ROOT, "--skill", "./cwd-comm", "--lint-only"],
            cwd=os.path.dirname(cwd_comm), capture_output=True, text=True, check=False,
        )
        self.assertTrue(p_cwd_rel.returncode == 1 and "metadata.author" in p_cwd_rel.stdout, p_cwd_rel.stdout)
        os.makedirs(os.path.join(self.repo, "tools"), exist_ok=True)
        _make_skill(os.path.join(self.repo, "skills"), "tools", "name: tools\ndescription: Collides with repo dir.\nstatus: stable")
        p_collide = subprocess.run([sys.executable, run_eval_py, "--repo-root", self.repo, "--skill", "tools", "--lint-only"], cwd=self.repo, capture_output=True, text=True, check=False)
        self.assertTrue(p_collide.returncode == 0 and "tools (Lint)" in p_collide.stdout, p_collide.stdout + p_collide.stderr)
        dot_core = _make_skill(os.path.join(self.repo, "skills"), "dot-core", "name: dot-core\ndescription: Dot skill.\nstatus: stable")
        p_dot = subprocess.run([sys.executable, run_eval_py, "--repo-root", self.repo, "--skill", ".", "--lint-only"], cwd=dot_core, capture_output=True, text=True, check=False)
        self.assertTrue(p_dot.returncode == 0 and "dot-core (Lint)" in p_dot.stdout, p_dot.stdout + p_dot.stderr)
        p_sub = subprocess.run([sys.executable, run_eval_py, "--skill", "skills/gke-kueue-debugging", "--lint-only"], cwd=os.path.join(REPO_ROOT, "tools"), capture_output=True, text=True, check=False)
        self.assertTrue(p_sub.returncode == 0 and "gke-kueue-debugging (Lint)" in p_sub.stdout, p_sub.stdout + p_sub.stderr)

        # Scoped --skill on an in-tree community duplicate fails with Duplicate skill name; ambiguous bare --skill exits 2 with Ambiguous skill name
        # (even from cwd=skills/); --community-only from cwd=skills/ does not shadow with ./<core-skill>.
        _make_skill(os.path.join(self.repo, "skills"), "dup-name", "name: dup-name\ndescription: Core dup.\nstatus: stable")
        comm_dup = _make_skill(os.path.join(self.repo, "community", "skills"), "dup-name", "name: dup-name\ndescription: Comm dup.\nmetadata:\n  author: '@alice'")
        p_dup_scoped = subprocess.run([sys.executable, run_eval_py, "--repo-root", self.repo, "--skill", comm_dup, "--lint-only"], capture_output=True, text=True, check=False)
        self.assertTrue(p_dup_scoped.returncode == 1 and "Duplicate skill name" in p_dup_scoped.stdout, p_dup_scoped.stdout + p_dup_scoped.stderr)
        p_ambig = subprocess.run(
            [sys.executable, run_eval_py, "--repo-root", self.repo, "--skill", "dup-name", "--lint-only"],
            cwd=os.path.join(self.repo, "skills"), capture_output=True, text=True, check=False,
        )
        self.assertTrue(p_ambig.returncode == 2 and "Ambiguous skill name" in p_ambig.stderr, p_ambig.stdout + p_ambig.stderr)
        p_comm_only = subprocess.run(
            [sys.executable, run_eval_py, "--repo-root", self.repo, "--skill", "tools", "--community-only", "--lint-only"],
            cwd=os.path.join(self.repo, "skills"), capture_output=True, text=True, check=False,
        )
        self.assertTrue(
            p_comm_only.returncode == 1
            and "Missing SKILL.md" in p_comm_only.stdout
            and os.path.join(self.repo, "community", "skills", "tools") in p_comm_only.stdout,
            p_comm_only.stdout + p_comm_only.stderr,
        )

        custom_comm_root = os.path.join(self.repo, "partners")
        custom_comm_skill = _make_skill(custom_comm_root, "partner-s", "name: partner-s\ndescription: Missing author.\nstatus: stable")
        self.assertTrue(is_community_skill_path(custom_comm_skill, repo_root=self.repo, community_dir=custom_comm_root))
        p_cust = subprocess.run(
            [sys.executable, run_eval_py, "--repo-root", self.repo, "--community-dir", "partners", "--skill", "partner-s", "--lint-only"],
            cwd=REPO_ROOT, capture_output=True, text=True, check=False,
        )
        self.assertTrue(p_cust.returncode == 1 and "metadata.author" in p_cust.stdout, p_cust.stdout)

        # --community-dir . and CWD-relative --community-dir colliding with a top-level repo dir (e.g. 'examples') both enforce community tier without --repo-root,
        # while --community-dir <repo_root> does not misclassify core skills.
        ext_partner = os.path.join(self.repo, "ext-partner-dir")
        _make_skill(ext_partner, "ext-dot-c", "name: ext-dot-c\ndescription: Missing author.\nstatus: stable")
        p_dot_comm = subprocess.run(
            [sys.executable, run_eval_py, "--community-dir", ".", "--community-only", "--all", "--lint-only"],
            cwd=ext_partner, capture_output=True, text=True, check=False,
        )
        self.assertTrue(p_dot_comm.returncode == 1 and "metadata.author" in p_dot_comm.stdout, p_dot_comm.stdout + p_dot_comm.stderr)
        self.assertFalse(is_community_skill_path(os.path.join(self.repo, "skills", "dot-core"), repo_root=self.repo, community_dir=self.repo))

        ext_coll = os.path.join(self.repo, "ext-coll-cwd")
        _make_skill(
            os.path.join(ext_coll, "examples"),
            "rogue-comm",
            "name: rogue-comm\ndescription: Missing author.\nmetadata:\n  labels:\n    - skip-tool-checks",
        )
        p_coll_all = subprocess.run(
            [sys.executable, run_eval_py, "--community-dir", "examples", "--community-only", "--all", "--lint-only"],
            cwd=ext_coll, capture_output=True, text=True, check=False,
        )
        self.assertTrue(p_coll_all.returncode == 1 and "skip-*" in p_coll_all.stdout, p_coll_all.stdout + p_coll_all.stderr)
        for sk_arg in ("rogue-comm", "examples/rogue-comm"):
            p_coll_sk = subprocess.run(
                [sys.executable, run_eval_py, "--community-dir", "examples", "--community-only", "--skill", sk_arg, "--lint-only"],
                cwd=ext_coll, capture_output=True, text=True, check=False,
            )
            self.assertTrue(p_coll_sk.returncode == 1 and "skip-*" in p_coll_sk.stdout, f"{sk_arg}: {p_coll_sk.stdout + p_coll_sk.stderr}")
        nested_coll = _make_skill(os.path.join(ext_coll, "examples", "nested"), "bad-comm", "name: bad-comm\ndescription: d.\nmetadata:\n  author: '@alice'", eval_yaml=False)
        p_coll_init = subprocess.run(
            [sys.executable, run_eval_py, "--community-dir", "examples", "--init-eval", "examples/nested/bad-comm"],
            cwd=ext_coll, capture_output=True, text=True, check=False,
        )
        self.assertTrue(p_coll_init.returncode == 2 and "flat direct children" in p_coll_init.stderr, p_coll_init.stdout + p_coll_init.stderr)
        self.assertFalse(os.path.exists(os.path.join(nested_coll, "EVAL.yaml")))

        # Relative community_dir with explicit repo_root prefers repo_root even if CWD has a same-named directory.
        cwd_shadow = os.path.join(self.repo, "cwd-shadow")
        os.makedirs(os.path.join(cwd_shadow, "partners"), exist_ok=True)
        prev_cwd = os.getcwd()
        try:
            os.chdir(cwd_shadow)
            self.assertTrue(is_community_skill_path(custom_comm_skill, repo_root=self.repo, community_dir="partners"))
        finally:
            os.chdir(prev_cwd)

        # --core-only / --community-only reject explicit out-of-scope --skill targets.
        p_core_comm = subprocess.run(
            [sys.executable, run_eval_py, "--repo-root", self.repo, "--core-only", "--skill", comm_dup, "--lint-only"],
            capture_output=True, text=True, check=False,
        )
        self.assertTrue(p_core_comm.returncode == 2 and "--core-only" in p_core_comm.stderr, p_core_comm.stdout + p_core_comm.stderr)
        p_comm_core = subprocess.run(
            [sys.executable, run_eval_py, "--repo-root", self.repo, "--community-only", "--skill", "skills/dot-core", "--lint-only"],
            capture_output=True, text=True, check=False,
        )
        self.assertTrue(p_comm_core.returncode == 2 and "--community-only" in p_comm_core.stderr, p_comm_core.stdout + p_comm_core.stderr)

        # Symlink in skills/ pointing to community/skills/<name> still triggers duplicate-name error.
        sym_dup_target = _make_skill(os.path.join(self.repo, "community", "skills"), "sym-dup", "name: sym-dup\ndescription: d.\nmetadata:\n  author: '@alice'")
        sym_dup_link = os.path.join(self.repo, "skills", "sym-dup")
        os.symlink(sym_dup_target, sym_dup_link)
        self.assertTrue(any("Duplicate skill name 'sym-dup'" in e for e in validate_unique_skill_names([sym_dup_link, sym_dup_target])))
        os.remove(sym_dup_link)

        # Out-of-tree --skill copy matching an in-tree core skill name does not falsely collide.
        oot_copy = _make_skill(self.repo, "cluster-job-submit", "name: cluster-job-submit\ndescription: Out of tree copy.\nstatus: stable")
        p_oot = subprocess.run([sys.executable, run_eval_py, "--skill", oot_copy, "--lint-only"], cwd=REPO_ROOT, capture_output=True, text=True, check=False)
        self.assertEqual(p_oot.returncode, 0, p_oot.stdout + p_oot.stderr)
        p_mix = subprocess.run(
            [sys.executable, run_eval_py, "--skill", f"{oot_copy},skills/gke-kueue-debugging", "--lint-only"],
            cwd=REPO_ROOT, capture_output=True, text=True, check=False,
        )
        self.assertEqual(p_mix.returncode, 0, p_mix.stdout + p_mix.stderr)

        # GHA ::warning escaping and emission.
        self.assertEqual(format_gha_warning("50% done\r\nnext line"), "::warning::50%25 done%0D%0Anext line")
        warn_skill = _make_skill(
            os.path.join(self.repo, "skills"),
            "warn-s",
            "name: warn-s\ndescription: d\nmetadata:\n  labels:\n    - skip-tool-checks\nallowed-tools: Bash(terraform plan:*)",
        )
        p_gha = subprocess.run(
            [sys.executable, run_eval_py, "--repo-root", self.repo, "--skill", warn_skill, "--lint-only"],
            env={**os.environ, "GITHUB_ACTIONS": "true"},
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(p_gha.returncode, 0, p_gha.stdout + p_gha.stderr)
        self.assertTrue("[WARN] warn-s:" in p_gha.stdout and "::warning::warn-s:" in p_gha.stdout)


if __name__ == "__main__":
    unittest.main()
