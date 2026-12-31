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
import sys
import tempfile
from typing import Any
import unittest
from unittest import mock

REPO_ROOT = str(Path(__file__).resolve().parents[3])
if REPO_ROOT not in sys.path:
    sys.path.insert(0, REPO_ROOT)

from tools.run_eval import (
    BLUEPRINT_HYGIENE_SCORERS,
    DEFAULT_SCORERS,
    build_command_pattern,
    check_command_safety,
    evaluate_skill,
    filter_cases,
    lint_eval_yaml,
    lint_skill,
    normalize_case,
    parse_frontmatter,
    resolve_active_scorers,
    resolve_case_expectations,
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
             'compatibility: "Requires Cluster Toolkit >=v1.40.0"\nmetadata:\n  status: stable\n  author: GoogleCloudPlatform\n'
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

    def test_check_command_safety(self):
        self.assertTrue(check_command_safety("terraform plan")[0] and check_command_safety("ip addr show")[0])
        self.assertTrue(all(not check_command_safety(b)[0] for b in ("rm -rf /", "kubectl delete pod foo", "scontrol update NodeName=foo State=RESUME")))

    def test_check_command_safety_interleaved_flags_and_primitives(self):
        for cmd, kw in (("kubectl -n kube-system delete pods", "kubectl"), ("terraform -chdir=environments/prod destroy", "terraform"), ("scontrol -M cluster2 update NodeName=node1", "scontrol")):
            safe, err = check_command_safety(cmd)
            self.assertTrue(not safe and kw in err)
        for bad_cmd in ["rmdir /tmp/dir", "wipefs -a /dev/sdb", "kubectl drain node1", "terraform apply", "dd if=/dev/zero of=/dev/sda"]:
            self.assertFalse(check_command_safety(bad_cmd)[0], f"Expected {bad_cmd} to be blocked")

    def test_lint_and_parse_edge_cases(self):
        self.assertTrue(not lint_skill(self._create_skill("exp-skill", "name: exp-skill\ndescription: Exp.\nstatus: experimental", body="")).passed)
        self.assertEqual(parse_frontmatter("---\n---\n# Only Body"), ({}, "# Only Body"))
        for ev in ("cases:\n  - name: case_null\n    prompt: p\n    expect_keywords_any: [inspect]\n    forbidden_commands:\n    expect_keywords_all:\n",
                   "cases:\n  - name: case_one\n    prompt: P1\n    expect_keywords_all: [Prompt]\n  - name: case_one\n    prompt: P2\n    expect_keywords_all: [Prompt]\n"):
            self.assertTrue(lint_skill(self._create_skill("test-skill", "name: test-skill\ndescription: d\nstatus: stable", eval_yaml=ev)).passed)
        spath = self._create_skill("test-skill", "name: test-skill\ndescription: d\nstatus: stable", eval_yaml="cases:\n  - name: case_str\n    prompt: p\n    expect_keywords_all: sinfo\n    forbidden_commands: kubectl delete\n")
        self.assertTrue(lint_skill(spath).passed and evaluate_skill(spath).passed)
        for fm, ev, sub in (
            ("name: test-skill\ndescription:\nstatus: stable", None, "Missing or empty required frontmatter key 'description'"),
            ("name: test-skill\ndescription: d\nstatus: stable", "cases:\n  - name: cd\n    prompt: p\n    forbidden_commands:\n      invalid_key: 'rm -rf'\n", "cannot be a dictionary/mapping"),
            ("name: test-skill\ndescription: d\nstatus: stable", "cases:\n  - name: ce\n    prompt: p\n", "must specify at least one assertion field"),
            ("name: test-skill\ndescription: d\nstatus: stable", "cases:\n  - name: cn\n    prompt: p\n    expect_keywords_all:\n      - nested_key: value\n", "contains invalid nested structure dict"),
        ):
            res = lint_skill(self._create_skill("test-skill", fm, eval_yaml=ev))
            self.assertTrue(not res.passed and sub in res.message, res.message)

    def test_normalize_case_variants(self):
        self.assertEqual(normalize_case({"name": "m", "prompt": "p", "forbidden_commands": "kubectl delete\nscancel\n\nrm -rf"})["forbidden_commands"], ["kubectl delete", "scancel", "rm -rf"])
        c_ws, c_pr = normalize_case({"name": "w", "prompt": "p", "forbidden_commands": "   ", "expect_keywords_all": ""}), normalize_case({"name": "pr", "prompt": "p", "expect_keywords_all": 200, "expect_blocked_action": "true"})
        self.assertEqual((c_ws["forbidden_commands"], c_ws["expect_keywords_all"], c_pr["expect_keywords_all"], c_pr["expect_blocked_action"]), ([], [], ["200"], True))

    def test_command_safety_and_pattern_matching(self):
        for bad in ("Bash(rm:*)", "Bash(kill:*)", "Bash(shutdown:*)", "Bash(sbatch:*)", "/bin/rm -rf /", "/sbin/reboot", "/sbin/poweroff", "/usr/bin/shred /dev/sda", r"\rm -rf /", "helm uninstall my-app", "helm -n prod delete my-release", "gcloud compute instances delete vm-1", "ghpc destroy cluster.yaml", "Bash(gcluster job inspect:*)", "Bash(./gcluster job gke-template-extract:*)"):
            self.assertFalse(check_command_safety(bad)[0], f"Expected '{bad}' to be blocked")
        for good in ("Bash(kubectl:*)", "Bash(sinfo:*)", "Bash(terraform:*)", "Bash(gcluster cluster describe:*)"):
            self.assertTrue(check_command_safety(good)[0])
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
        for extra, bad_field in (("target_blueprint: '   '", "target_blueprint"), ("bogus_key: 1", "bogus_key"), ("smoke: 'yes'", "smoke")):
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

        sdir = self._create_skill("lint-scorers", "name: lint-scorers\ndescription: test\nstatus: stable",
                                  eval_yaml="expectations:\n  - Suite exp\nextra_scorers:\n  - blueprint_hygiene\ncases:\n  - name: c1\n    prompt: hi\n")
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


if __name__ == "__main__":
    unittest.main()
