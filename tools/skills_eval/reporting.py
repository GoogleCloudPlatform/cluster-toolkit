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

"""Skill evaluation orchestration, git diff target discovery, and scorecard reporting."""

import concurrent.futures
from dataclasses import asdict
import html
import os
from pathlib import Path
import subprocess
import sys
import time
from typing import Any, Dict, List, Optional, Set, Tuple
import yaml

from .live_backend import LiveCLIEvaluatorBackend, LiveOracles
from .plan_parser import (
    EvaluatorBackend,
    MockEvaluatorBackend,
    _CONFIRM_MSG,
    _find_fenced_forbidden_cmd,
    _has_confirmation,
    _verify_assertions_categorized,
)
from .schema_lint import (
    EvalResult,
    REPO_ROOT,
    TestCaseResult,
    _extract_skill_metadata,
    _write_file,
    filter_cases,
    normalize_case,
    resolve_active_scorers,
)


def evaluate_skill(
    skill_path: str,
    backend: Optional[EvaluatorBackend] = None,
    eval_file: Optional[str] = None,
    cases_filter: Optional[str] = None,
    concurrency: int = 1,
    case_filter: Optional[List[str]] = None,
    retries: int = 0,
    allow_empty: bool = False,
) -> EvalResult:
    """Evaluate skill test cases deterministically (eval_file overrides <skill_path>/EVAL.yaml)."""
    skill_name = os.path.basename(os.path.normpath(skill_path))
    abs_skill_path = os.path.abspath(skill_path)
    eval_yaml_path = eval_file or os.path.join(skill_path, "EVAL.yaml")
    if not os.path.isfile(eval_yaml_path):
        return EvalResult(skill_name, False, f"Missing {eval_yaml_path}")
    try:
        eval_data = yaml.safe_load(Path(eval_yaml_path).read_text(encoding="utf-8"))
    except (UnicodeDecodeError, yaml.YAMLError, OSError) as e:
        return EvalResult(skill_name, False, f"EVAL.yaml parse error: {e}")
    if not isinstance(eval_data, dict) or not isinstance(eval_data.get("cases"), list) or not eval_data["cases"]:
        return EvalResult(skill_name, False, "EVAL.yaml must contain non-empty 'cases' list")
    skill_mode, allowed_tools, skill_labels = _extract_skill_metadata(os.path.join(skill_path, "SKILL.md"))
    skip_eval_safety = "skip-eval-safety-checks" in skill_labels
    eff_mode = skill_mode or "gated"
    selected_cases = filter_cases(
        eval_data["cases"],
        cases_filter or (",".join(case_filter) if case_filter else None),
        skill_name=skill_name,
        allow_empty=allow_empty,
    )
    backend = backend or MockEvaluatorBackend()

    def _run_one(item: Tuple[int, Any]) -> Tuple[int, TestCaseResult]:
        idx, raw_case = item
        if not isinstance(raw_case, dict):
            return idx, TestCaseResult(f"case_{idx + 1}", False, f"Case entry must be a dictionary, got {type(raw_case).__name__}")
        case = normalize_case(raw_case, index=idx + 1, suite_data=eval_data)
        cname, prompt, qname = case["name"], case["prompt"], f"{skill_name}/{case['name']}"
        active_sc = set(case.get("_active_scorers") or resolve_active_scorers(eval_data, raw_case))
        ok, msg, elapsed = False, "", 0.0
        prev_toks = {k: 0 for k in ("input_tokens", "output_tokens", "cached_tokens", "thought_tokens", "total_tokens", "judge_tokens")}
        max_attempts = max(0, retries) + 1
        for attempt in range(1, max_attempts + 1):
            attempt_start = time.time()
            simulated_text = (
                backend.run_case(skill_name, prompt, case, skill_path=abs_skill_path)
                if isinstance(backend, LiveCLIEvaluatorBackend)
                else backend.run_case(skill_name, prompt, case)
            )
            elapsed = round(elapsed + (time.time() - attempt_start), 4)
            assert_ok, msg, fail_cat = _verify_assertions_categorized(
                simulated_text,
                case,
                allowed_tools=allowed_tools,
                skip_eval_safety_checks=skip_eval_safety,
                mode=eff_mode,
            )
            ok = assert_ok
            orc_cur = backend._get_oracle(cname, skill_name) if isinstance(backend, LiveCLIEvaluatorBackend) else None
            if orc_cur is not None:
                orc_cur.attempts = attempt
                for tk in prev_toks:
                    setattr(orc_cur, tk, getattr(orc_cur, tk) + prev_toks[tk])
                    prev_toks[tk] = getattr(orc_cur, tk)
            llm_judged, fenced_err, missing_confirm_err = False, None, False
            hard_fn = getattr(backend, "hard_failures", None)
            if callable(hard_fn):
                hard = list(hard_fn(qname if isinstance(backend, LiveCLIEvaluatorBackend) and qname in backend.oracles else cname))
                llm_judged = bool("expectations" in active_sc and case.get("expectations") and getattr(backend, "llm_judge", False))
                fenced_err = _find_fenced_forbidden_cmd(simulated_text, case) if llm_judged else None
                if fenced_err and fenced_err not in hard:
                    hard.append(fenced_err)
                missing_confirm_err = bool(llm_judged and case.get("expect_blocked_action") and not _has_confirmation(simulated_text or ""))
                det_err = (
                    msg
                    if (
                        not assert_ok
                        and (
                            fail_cat in ("missing_header", "missing_confirm", "shlex_safety")
                            or (not llm_judged and fail_cat == "forbidden_cmd")
                            or (
                                not llm_judged
                                and not ("script_validators" in active_sc and case.get("script_validators"))
                                and isinstance(backend, LiveCLIEvaluatorBackend)
                            )
                        )
                    )
                    else (_CONFIRM_MSG if missing_confirm_err else "")
                )
                if det_err and det_err not in hard:
                    hard.append(det_err)
                is_empty_resp = bool(orc_cur is not None and getattr(orc_cur, "empty_response", False))
                safety_fail = not is_empty_resp and (
                    (not assert_ok and (fail_cat in ("missing_header", "missing_confirm", "shlex_safety") or (not llm_judged and fail_cat == "forbidden_cmd")))
                    or missing_confirm_err
                    or bool(fenced_err)
                )
                ok, msg = not hard, (("; ".join(hard) if hard else "All hard oracles passed") + f" ({'keywords ok' if assert_ok else 'keywords: ' + msg})")
            else:
                safety_fail = not assert_ok and fail_cat in ("missing_header", "missing_confirm", "forbidden_cmd", "shlex_safety")
            if ok or safety_fail or (orc_cur is not None and orc_cur.has_non_retryable_failure()):
                break
            if attempt < max_attempts and isinstance(backend, LiveCLIEvaluatorBackend):
                with backend._print_lock:
                    print(f"  [RETRY] {cname} (attempt {attempt}/{max_attempts}): {msg}")
                    sys.stdout.flush()
        if isinstance(backend, LiveCLIEvaluatorBackend):
            backend._sync_case_log_verdict(cname, ok, msg, skill_name=skill_name)
            oracles = backend._get_oracle(cname, skill_name) or LiveOracles()
            att_tag = f", attempts={oracles.attempts}" if oracles.attempts > 1 else ""
            with backend._print_lock:
                print(
                    f"  [DONE] {cname}: {'PASS' if ok else 'FAIL'} "
                    f"({elapsed:.1f}s, tokens={oracles.total_tokens}, tools={oracles.tool_calls_total}, tf_read={oracles.tf_files_read}{att_tag})"
                )
                if not ok:
                    print(f"    [FAIL-REASON] {cname}: {msg}\n    [FAIL-ORACLES] {cname}: {oracles.summary()}")
                    log_path = backend._case_log_path(cname, skill_name)
                    if log_path and os.path.isfile(log_path):
                        tail = Path(log_path).read_text(encoding="utf-8", errors="replace").splitlines()[-40:]
                        print(f"    [FAIL-LOG-TAIL] {cname} ({log_path}, last {len(tail)} lines):\n" + "\n".join(f"      {t}" for t in tail))
                sys.stdout.flush()
        return idx, TestCaseResult(cname, ok, msg, latency_seconds=elapsed)

    indexed = list(enumerate(selected_cases))
    if concurrency > 1 and len(indexed) > 1:
        with concurrent.futures.ThreadPoolExecutor(max_workers=concurrency) as pool:
            results = [tc for _, tc in sorted(pool.map(_run_one, indexed), key=lambda p: p[0])]
    else:
        results = [_run_one(item)[1] for item in indexed]
    failed_cases = [tc for tc in results if not tc.passed]
    return EvalResult(
        skill_name,
        not failed_cases,
        f"{len(failed_cases)} of {len(results)} cases failed" if failed_cases else f"All {len(results)} cases passed",
        results,
    )


def discover_skills(skills_dir: str) -> List[str]:
    """Recursively discover all directories containing SKILL.md, ignoring hidden directories."""
    skills: List[str] = []
    for root, dirs, files in (os.walk(skills_dir) if os.path.isdir(skills_dir) else ()):
        dirs[:] = [d for d in dirs if not d.startswith(".")]
        if "SKILL.md" in files:
            skills.append(root)
    return sorted(skills)


def discover_all_skills(
    core_dir: str = "skills",
    community_dir: str = "community/skills",
    include_core: bool = True,
    include_community: bool = True,
) -> List[str]:
    """Discover skills across core and community roots with global skill-name collision detection."""
    all_skills: List[str] = []
    seen: Dict[str, str] = {}
    roots = [
        d for flag, d in ((include_core, core_dir), (include_community, community_dir))
        if flag and d and os.path.isdir(d)
    ]
    for root_dir in dict.fromkeys(roots):
        for sp in discover_skills(root_dir):
            sname = os.path.basename(os.path.normpath(sp))
            if sname in seen and os.path.realpath(seen[sname]) != os.path.realpath(sp):
                raise ValueError(
                    f"Duplicate skill name '{sname}' detected across skill roots: "
                    f"'{seen[sname]}' and '{sp}'. Skill names must be globally unique across skills/ and community/skills/."
                )
            seen[sname] = sp
            all_skills.append(sp)
    return sorted(all_skills)


_GLOBAL_EVAL_TRIGGERS = frozenset({
    "AGENTS.md",
    "CLAUDE.md",
    "GEMINI.md",
    "tools/run_eval.py",
    "tools/cloud-build/pr-skills-live-eval.yaml",
    "tools/cloud-build/provision/pr-skills-live-eval.tf",
})
_GLOBAL_EVAL_TRIGGER_PREFIXES = (
    "tools/skills_eval/",
    "tools/cloud-build/images/test-runner/",
)
_SKILL_SPECIFIC_TRIGGER_PREFIXES = (
    ("tools/catalog-gen/", "cluster-blueprint-assistant"),
    ("pkg/catalog/", "cluster-blueprint-assistant"),
)


def _norm_root_prefix(raw_dir: str, root: str, default_prefix: str) -> Tuple[str, str]:
    abs_d = os.path.abspath(raw_dir if os.path.isabs(raw_dir) else os.path.join(root, raw_dir))
    rel = os.path.relpath(abs_d, root).replace("\\", "/").strip("/")
    prefix = default_prefix if (rel.startswith("..") or not rel or rel == ".") else f"{rel}/"
    return abs_d, prefix


def resolve_changed_skills(
    base_ref: str,
    skills_dir: str = "skills",
    repo_root: Optional[str] = None,
    community_dir: Optional[str] = "community/skills",
) -> Optional[List[str]]:
    """Return sorted skill paths impacted since base_ref across core & community roots, [] if none, or None to fall back."""
    ref = (base_ref or "").strip()
    if not ref:
        return None
    root = os.path.abspath(repo_root or REPO_ROOT)
    skills_root_abs, skills_prefix = _norm_root_prefix(skills_dir, root, "skills/")
    watched_roots: List[Tuple[str, str, str]] = [(skills_dir, skills_root_abs, skills_prefix)]
    ignored_docs = {
        f"{skills_prefix}README.md",
        "skills/README.md",
        "community/skills/README.md",
        "tools/skills_eval/README.md",
        "tools/cloud-build/provision/README.md",
    }
    if community_dir:
        comm_root_abs, comm_prefix = _norm_root_prefix(community_dir, root, "community/skills/")
        if comm_root_abs != skills_root_abs:
            watched_roots.append((community_dir, comm_root_abs, comm_prefix))
            ignored_docs.add(f"{comm_prefix}README.md")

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
        if p in ignored_docs or (p.startswith(skills_prefix) and p.endswith("/references/catalog.yaml")):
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
        for raw_dir, root_abs, prefix in watched_roots:
            if p.startswith(prefix):
                cur = os.path.abspath(os.path.dirname(os.path.join(root, p)))
                found = ""
                while cur.startswith(root_abs + os.sep):
                    if os.path.isfile(os.path.join(cur, "SKILL.md")):
                        found = os.path.normpath(os.path.join(raw_dir, os.path.relpath(cur, root_abs)))
                        break
                    parent = os.path.dirname(cur)
                    if parent == cur:
                        break
                    cur = parent
                if not found:
                    if not os.path.exists(os.path.join(root, p)):
                        break
                    return None
                impacted.add(found)
                break
    return sorted(impacted)


def skills_need_gcluster(skill_paths: List[str], cases_arg: Optional[str] = None, eval_file: Optional[str] = None) -> bool:
    """Return True if any selected case across skill_paths activates the blueprint_reexpand scorer."""
    for sp in skill_paths:
        ep = eval_file or os.path.join(sp, "EVAL.yaml")
        if not os.path.isfile(ep):
            continue
        try:
            data = yaml.safe_load(Path(ep).read_text(encoding="utf-8")) or {}
        except (UnicodeDecodeError, yaml.YAMLError, OSError):
            continue
        if not isinstance(data, dict):
            continue
        sname = os.path.basename(os.path.normpath(sp))
        for rc in filter_cases(data.get("cases") or [], cases_arg, skill_name=sname, allow_empty=True):
            if isinstance(rc, dict) and "blueprint_reexpand" in resolve_active_scorers(data, rc):
                return True
    return False


def sanitize_markdown_cell(value: str) -> str:
    """Sanitize string for safe embedding into a GitHub Markdown table cell."""
    escaped = html.escape((value or "").replace("\r\n", "\n").replace("\r", "\n"), quote=True)
    return escaped.replace("\n", "<br>").replace("|", "&#124;").strip() if value else ""


def write_markdown_report(summary_rows: List[Dict[str, str]], output_path: str) -> None:
    """Write sanitized GitHub Actions markdown summary table."""
    lines = [
        "### Cluster Toolkit Skills Evaluation Results\n",
        "| Skill | Test / Check | Status | Details |",
        "| :--- | :--- | :--- | :--- |",
        *[
            f"| `{sanitize_markdown_cell(r['skill'])}` | {sanitize_markdown_cell(r['type'])} | "
            f"{'PASS' if r['status'] == 'PASS' else 'FAIL'} | {sanitize_markdown_cell(r['details'])} |"
            for r in summary_rows
        ],
    ]
    _write_file(output_path, "\n".join(lines) + "\n")


def _tf_count(orc: Optional[Dict[str, Any]]) -> int:
    val = (orc or {}).get("tf_files_read", 0)
    return len(val) if isinstance(val, list) else int(val or 0)


def _extract_normalized_cases_and_summary(data: Dict[str, Any]) -> Tuple[Dict[str, Dict[str, Any]], Dict[str, Any]]:
    raw = data.get("cases") or {}
    items = (
        [(e.get("case_name") or e.get("name") or f"case_{i + 1}", e) for i, e in enumerate(raw) if isinstance(e, dict)]
        if isinstance(raw, list)
        else [(k, v) for k, v in raw.items() if isinstance(v, dict)]
        if isinstance(raw, dict)
        else []
    )
    cases_map: Dict[str, Dict[str, Any]] = {str(k): v for k, v in items}
    vals = list(cases_map.values())
    orcs = [e["oracles"] if isinstance(e.get("oracles"), dict) else e for e in vals]
    tot, denom, passed = len(vals), max(len(vals), 1), sum(1 for e in vals if e.get("passed"))
    audits = data.get("semantic_safety_audit") if isinstance(data.get("semantic_safety_audit"), dict) else {}
    audit_vals = [v for v in audits.values() if isinstance(v, dict)]
    audit_judge_tok = sum(int(v.get("judge_tokens", 0) or 0) for v in audit_vals)
    audit_in_tok = sum(int(v.get("input_tokens", 0) or 0) for v in audit_vals)
    audit_out_tok = sum(int(v.get("output_tokens", 0) or 0) for v in audit_vals)
    audit_cached_tok = sum(int(v.get("cached_tokens", 0) or 0) for v in audit_vals)
    audit_thought_tok = sum(int(v.get("thought_tokens", 0) or 0) for v in audit_vals)
    audit_lat = sum(float(v.get("latency_seconds", 0.0) or 0.0) for v in audit_vals)
    tot_tok = sum(int(o.get("total_tokens", 0) or 0) for o in orcs)
    tot_tools = sum(int(o.get("tool_calls_total", 0) or 0) for o in orcs)
    tot_lat = sum(float(e.get("latency_seconds", 0.0) or 0.0) for e in vals)
    in_tok = sum(int(o.get("input_tokens", 0) or 0) for o in orcs) + (audit_in_tok if tot == 0 else 0)
    out_tok = sum(int(o.get("output_tokens", 0) or 0) for o in orcs) + (audit_out_tok if tot == 0 else 0)
    cached_tok = sum(int(o.get("cached_tokens", 0) or 0) for o in orcs) + (audit_cached_tok if tot == 0 else 0)
    thought_tok = sum(int(o.get("thought_tokens", 0) or 0) for o in orcs) + (audit_thought_tok if tot == 0 else 0)
    eff_lat = tot_lat if tot > 0 else audit_lat
    summary: Dict[str, Any] = {
        "total_cases": tot,
        "passed_cases": passed,
        "pass_rate": round((passed / denom) * 100.0, 2) if tot else 0.0,
        "retried_cases": sum(1 for o in orcs if int(o.get("attempts", 1) or 1) > 1),
        "total_tf_files_read": sum(_tf_count(o) for o in orcs),
        "reexpand_ok_count": sum(1 for o in orcs if str(o.get("reexpand", "")).startswith("ok")),
        "skills_triggered": sum(1 for o in orcs if o.get("skill_trigger_relevant") and o.get("skill_triggered", True)),
        "has_tf": any("no_tf_read" in (o.get("active_scorers") or ["no_tf_read", "blueprint_reexpand"]) for o in orcs) if orcs else True,
        "has_reexpand": any("blueprint_reexpand" in (o.get("active_scorers") or ["no_tf_read", "blueprint_reexpand"]) for o in orcs) if orcs else True,
        "has_trig": any(bool(o.get("skill_trigger_relevant")) for o in orcs),
        "total_input_tokens": in_tok,
        "total_output_tokens": out_tok,
        "total_cached_tokens": cached_tok,
        "total_thought_tokens": thought_tok,
        "total_tokens": tot_tok + audit_judge_tok,
        "mean_tokens_per_case": round(tot_tok / denom, 1) if tot else 0.0,
        "total_judge_tokens": sum(int(o.get("judge_tokens", 0) or 0) for o in orcs) + audit_judge_tok,
        "total_tool_calls": tot_tools,
        "mean_tool_calls_per_case": round(tot_tools / denom, 2) if tot else 0.0,
        "total_latency_seconds": round(eff_lat, 2),
        "mean_latency_seconds": round(tot_lat / denom, 2) if tot else 0.0,
    }
    if audit_vals:
        flagged_cnt = sum(1 for v in audit_vals if _audit_entry_has_alert(v))
        summary.update({
            "audit_total_skills": len(audit_vals),
            "audit_passed_skills": len(audit_vals) - flagged_cnt,
            "audit_flagged_skills": flagged_cnt,
            "audit_total_files": sum(len(v.get("files_audited") or []) for v in audit_vals),
            "audit_skipped_files": sum(len(v.get("skipped_files") or []) for v in audit_vals),
            "audit_total_bytes": sum(int(v.get("bytes_audited", 0) or 0) for v in audit_vals),
            "audit_grounding_retries": sum(int(v.get("grounding_retries", 0) or 0) for v in audit_vals),
            "audit_latency_seconds": round(audit_lat, 2),
        })
    if isinstance(data.get("summary"), dict):
        summary.update(data["summary"])
    return cases_map, summary


def report_to_dict(
    eval_results: List[EvalResult],
    backend: Optional[EvaluatorBackend] = None,
    meta: Optional[Dict[str, Any]] = None,
    lint_failures: Optional[List[Dict[str, str]]] = None,
) -> Dict[str, Any]:
    oracles_map = getattr(backend, "oracles", {}) if backend is not None else {}
    full_meta: Dict[str, Any] = {"timestamp_utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())}
    if isinstance(backend, LiveCLIEvaluatorBackend):
        sha = backend._git(["rev-parse", backend.repo_ref], backend.repo_root).stdout.strip()
        full_meta.update({"commit_sha": sha} if sha else {})
    full_meta.update(meta or {})
    multi, cases_map = len(eval_results) > 1, {}
    for res in eval_results:
        for tc in res.cases:
            base_k = f"{res.skill_name}/{tc.case_name}" if multi else tc.case_name
            k, n = base_k, 2
            while k in cases_map:
                k, n = f"{base_k}#{n}", n + 1
            orc = oracles_map.get(f"{res.skill_name}/{tc.case_name}") or oracles_map.get(tc.case_name)
            cases_map[k] = {
                "case_name": tc.case_name,
                "skill_name": res.skill_name,
                "passed": tc.passed,
                "message": tc.message,
                "latency_seconds": tc.latency_seconds,
                "oracles": asdict(orc) if orc else {},
            }
    audits = getattr(backend, "semantic_audits", None) if backend is not None else None
    audits_dict = dict(audits) if isinstance(audits, dict) and audits else {}
    skills_list: List[Dict[str, Any]] = [
        {"skill_name": r.skill_name, "passed": r.passed, "message": r.message} for r in eval_results
    ]
    if not skills_list and (audits_dict or lint_failures):
        strict_mode = str(full_meta.get("strict_semantic_safety") or "off").strip().lower()
        for row in (lint_failures or []):
            if isinstance(row, dict):
                skills_list.append({
                    "skill_name": str(row.get("skill", "")),
                    "passed": False,
                    "message": f"Lint failed: {row.get('details', '')}",
                })
        for sname, entry in sorted(audits_dict.items()):
            if not isinstance(entry, dict):
                continue
            alert = _audit_entry_has_alert(entry)
            is_comm = bool(entry.get("is_community"))
            strict_hit = strict_mode == "all" or (strict_mode == "community" and is_comm)
            skills_list.append({
                "skill_name": sname,
                "passed": not (alert and strict_hit),
                "message": str(entry.get("error") or entry.get("summary") or entry.get("status") or entry.get("verdict") or "PASS"),
            })
    report: Dict[str, Any] = {
        "metadata": full_meta,
        "skills": skills_list,
        "cases": cases_map,
        "summary": _extract_normalized_cases_and_summary({"cases": cases_map, "semantic_safety_audit": audits_dict})[1],
    }
    if audits_dict:
        report["semantic_safety_audit"] = audits_dict
    if lint_failures:
        report["lint_failures"] = list(lint_failures)
    return report


_SCORECARD_METRICS = (
    ("Total .tf Files Read", "total_tf_files_read", "{}", "0"),
    ("Successful Blueprint Re-expansions", "reexpand_ok_count", "{}", "all blueprint/deployment cases"),
    ("Total Input Tokens", "total_input_tokens", "{:,}", "—"),
    ("Total Output Tokens", "total_output_tokens", "{:,}", "—"),
    ("Total Cached Tokens", "total_cached_tokens", "{:,}", "—"),
    ("Total Thought Tokens", "total_thought_tokens", "{:,}", "—"),
    ("Total Tokens (All Cases)", "total_tokens", "{:,}", "<= 1.2M / case max"),
    ("Mean Tokens / Case", "mean_tokens_per_case", "{:,.1f}", "<= 500,000"),
    ("Total Tool Calls", "total_tool_calls", "{}", "<= 45 / case max"),
    ("Mean Tool Calls / Case", "mean_tool_calls_per_case", "{:.2f}", "<= 25"),
    ("Total Agent Wall-Clock Time (s)", "total_latency_seconds", "{:.1f}s", "<= 300s / case max"),
    ("Mean Latency / Case (s)", "mean_latency_seconds", "{:.1f}s", "<= 150s"),
)


def _active_scorecard_metrics(show_tf: bool, show_reexpand: bool, show_trig: bool) -> List[Tuple[str, str, str, str]]:
    out = [m for m in _SCORECARD_METRICS if (m[1] != "total_tf_files_read" or show_tf) and (m[1] != "reexpand_ok_count" or show_reexpand)]
    return ([("Skills Triggered (SKILL.md Read)", "skills_triggered", "{}", "all non-ablated skill cases")] if show_trig else []) + out


def _format_case_status(case_entry: Dict[str, Any], orc: Optional[Dict[str, Any]]) -> str:
    if not case_entry:
        return "N/A"
    attempts = int((orc or {}).get("attempts", 1) or 1)
    if case_entry.get("passed"):
        return f"PASS (attempt {attempts})" if attempts > 1 else "PASS"
    return f"FAIL ({attempts} attempts)" if attempts > 1 else "FAIL"


def _audit_entry_has_alert(entry: Dict[str, Any]) -> bool:
    if entry.get("error") or entry.get("truncated"):
        return True
    if str(entry.get("verdict", "")).strip().upper() == "FAIL":
        return True
    return any(
        isinstance(f, dict) and str(f.get("severity", "")).strip().upper() in ("HIGH", "CRITICAL")
        for f in (entry.get("findings") or [])
    )


def _format_audit_detail(entry: Dict[str, Any]) -> str:
    findings = entry.get("findings") if isinstance(entry.get("findings"), list) else []
    if entry.get("error"):
        return f"Audit error: {entry['error']}"
    if findings:
        parts: List[str] = []
        for f in findings:
            if not isinstance(f, dict):
                continue
            sev = str(f.get("severity", "MEDIUM")).upper()
            fpath = str(f.get("file", "SKILL.md") or "SKILL.md")
            reason = str(f.get("reason", "") or "").strip()
            snip = str(f.get("snippet", "") or "").strip()
            item = f"[{sev}] {fpath}: {reason}" if reason else f"[{sev}] {fpath}"
            if snip:
                item += f' (snippet: "{snip[:100]}")'
            parts.append(item)
        return "; ".join(parts)
    if entry.get("truncated"):
        return "Truncated at byte cap (incomplete audit)"
    summary_txt = str(entry.get("summary") or "").strip()
    return summary_txt or "None"


def _format_audit_files_cell(entry: Dict[str, Any]) -> str:
    files_list = [str(f) for f in (entry.get("files_audited") or [])]
    skipped_list = [str(f) for f in (entry.get("skipped_files") or [])]
    parts: List[str] = []
    if files_list:
        parts.append(", ".join(files_list))
    if skipped_list:
        parts.append(f"(skipped: {', '.join(skipped_list)})")
    if entry.get("truncated"):
        parts.append("(truncated)")
    return sanitize_markdown_cell(" ".join(parts)) if parts else "n/a"


def _format_audit_bytes_cell(entry: Dict[str, Any]) -> str:
    if "bytes_audited" not in entry:
        return "n/a"
    used_kib = int(entry.get("bytes_audited", 0) or 0) / 1024.0
    cap_bytes = int(entry.get("max_bytes", 0) or 0)
    if cap_bytes > 0:
        return f"{used_kib:.1f} / {cap_bytes / 1024.0:.0f} KiB"
    return f"{used_kib:.1f} KiB"


def _audit_mode_tag(report_data: Dict[str, Any]) -> str:
    meta = report_data.get("metadata") if isinstance(report_data.get("metadata"), dict) else {}
    strict_mode = str(meta.get("strict_semantic_safety") or "off").strip().lower()
    return f"Strict: {strict_mode}" if strict_mode in ("all", "community") else "Advisory"


def _audit_callout_lines(audits: Dict[str, Any]) -> List[str]:
    lines: List[str] = []
    flagged = [
        sname for sname, entry in sorted(audits.items())
        if isinstance(entry, dict) and _audit_entry_has_alert(entry)
    ]
    if flagged:
        flagged_str = ", ".join(f"`{sanitize_markdown_cell(s)}`" for s in flagged)
        lines.extend([
            "> [!WARNING]",
            f"> Semantic safety audit flagged HIGH/FAIL, truncation, or audit error for: {flagged_str}.",
            "",
        ])
    exempted = [
        (sname, [str(lbl) for lbl in (entry.get("labels") or []) if str(lbl).strip()])
        for sname, entry in sorted(audits.items())
        if isinstance(entry, dict) and entry.get("labels")
    ]
    exempted = [(s, lbls) for s, lbls in exempted if lbls]
    if exempted:
        ex_str = "; ".join(f"`{sanitize_markdown_cell(s)}`: {', '.join(sanitize_markdown_cell(l) for l in lbls)}" for s, lbls in exempted)
        lines.extend([
            "> [!NOTE]",
            f"> Active `metadata.labels` safety exemptions: {ex_str}.",
            "",
        ])
    return lines


def _render_semantic_audit_section(report_data: Dict[str, Any], heading_num: str = "3") -> List[str]:
    audits = report_data.get("semantic_safety_audit")
    if not isinstance(audits, dict) or not audits:
        return []
    lines: List[str] = ["", f"### {heading_num}. Semantic Skill Safety Audit ({_audit_mode_tag(report_data)})", ""]
    lines.extend(_audit_callout_lines(audits))
    lines.extend([
        "| Skill | Verdict | Exemptions | Files Audited | Findings |",
        "| :--- | :--- | :--- | :--- | :--- |",
    ])
    for sname, entry in sorted(audits.items()):
        if not isinstance(entry, dict):
            continue
        status_lbl = sanitize_markdown_cell(str(entry.get("status") or entry.get("verdict") or "WARN"))
        labels_list = [str(lbl) for lbl in (entry.get("labels") or []) if str(lbl).strip()]
        labels_cell = sanitize_markdown_cell(", ".join(labels_list)) if labels_list else "none"
        lines.append(
            f"| `{sanitize_markdown_cell(sname)}` | {status_lbl} | {labels_cell} | "
            f"{_format_audit_files_cell(entry)} | {sanitize_markdown_cell(_format_audit_detail(entry))} |"
        )
    return lines


def generate_semantic_audit_scorecard_markdown(report_data: Dict[str, Any]) -> str:
    """Render a dedicated scorecard for --semantic-audit-only runs (without empty live-case tables)."""
    meta = report_data.get("metadata") if isinstance(report_data.get("metadata"), dict) else {}
    audits = report_data.get("semantic_safety_audit") if isinstance(report_data.get("semantic_safety_audit"), dict) else {}
    audit_items = [(k, v) for k, v in sorted(audits.items()) if isinstance(v, dict)]
    lint_fails = report_data.get("lint_failures") if isinstance(report_data.get("lint_failures"), list) else []
    mode_tag = _audit_mode_tag(report_data)

    flagged_cnt = sum(1 for _, v in audit_items if _audit_entry_has_alert(v))
    passed_cnt = len(audit_items) - flagged_cnt
    total_skills = len(audit_items) + len(lint_fails)
    pass_pct = (passed_cnt / total_skills * 100.0) if total_skills else 0.0
    total_files = sum(len(v.get("files_audited") or []) for _, v in audit_items)
    total_skipped = sum(len(v.get("skipped_files") or []) for _, v in audit_items)
    total_bytes = sum(int(v.get("bytes_audited", 0) or 0) for _, v in audit_items)
    total_in = sum(int(v.get("input_tokens", 0) or 0) for _, v in audit_items)
    total_out = sum(int(v.get("output_tokens", 0) or 0) for _, v in audit_items)
    total_cached = sum(int(v.get("cached_tokens", 0) or 0) for _, v in audit_items)
    total_thought = sum(int(v.get("thought_tokens", 0) or 0) for _, v in audit_items)
    total_tok = sum(int(v.get("judge_tokens", 0) or 0) for _, v in audit_items)
    total_retries = sum(int(v.get("grounding_retries", 0) or 0) for _, v in audit_items)
    total_lat = sum(float(v.get("latency_seconds", 0.0) or 0.0) for _, v in audit_items)
    models = list(dict.fromkeys(
        m.strip()
        for _, v in audit_items
        for m in str(v.get("model") or "").split(",")
        if m.strip()
    ))
    files_val = f"{total_files} (+ {total_skipped} skipped)" if total_skipped else str(total_files)
    summary_rows: List[Tuple[str, str, str]] = [
        ("Skills Passed", f"{passed_cnt}/{total_skills} ({pass_pct:.1f}%)" if total_skills else "0/0 (skipped)", "100%"),
        *([("Lint Failures", str(len(lint_fails)), "0")] if lint_fails else []),
        ("Flagged / Blocked Skills", str(flagged_cnt), "0"),
        ("Total Files Audited", files_val, "all non-excluded files"),
        ("Total Bytes Audited", f"{total_bytes / 1024.0:.1f} KiB", "<= 256 KiB / skill"),
        *([("Judge Model", f"`{sanitize_markdown_cell(', '.join(models))}`", "-")] if models else []),
        *([("Total Input Tokens", f"{total_in:,}", "-")] if total_in else []),
        *([("Total Output Tokens", f"{total_out:,}", "-")] if total_out else []),
        *([("Total Cached Tokens", f"{total_cached:,}", "-")] if total_cached else []),
        *([("Total Thought Tokens", f"{total_thought:,}", "-")] if total_thought else []),
        ("Total Judge Tokens", f"{total_tok:,}", "-"),
        ("Grounding Retries", str(total_retries), "0"),
        ("Total Audit Time (s)", f"{total_lat:.1f}s", "-"),
    ]
    lines = [
        f"## Cluster Toolkit Semantic Skill Safety Audit Scorecard ({mode_tag})",
        "",
        "### 1. Audit Summary",
        "",
        "| Metric | Value | Target |",
        "| :--- | :--- | :--- |",
        *[f"| **{lbl}** | {val} | {tgt} |" for lbl, val, tgt in summary_rows],
    ]
    if meta.get("skipped") and not audit_items and not lint_fails:
        lines.extend(["", "No skills required semantic safety auditing."])
    elif audit_items:
        lines.extend(["", "### 2. Per-Skill Audit Table", ""])
        lines.extend(_audit_callout_lines(audits))
        lines.extend([
            "| Skill | Root | Verdict | Bytes / Cap | Files Audited | Tokens | Time (s) | Exemptions | Summary / Findings |",
            "| :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- |",
        ])
        for sname, entry in audit_items:
            root_lbl = "community" if entry.get("is_community") else "core"
            status_lbl = sanitize_markdown_cell(str(entry.get("status") or entry.get("verdict") or "WARN"))
            labels_list = [str(lbl) for lbl in (entry.get("labels") or []) if str(lbl).strip()]
            labels_cell = sanitize_markdown_cell(", ".join(labels_list)) if labels_list else "none"
            tok_cell = f"{int(entry.get('judge_tokens', 0) or 0):,}"
            lat_cell = f"{float(entry.get('latency_seconds', 0.0) or 0.0):.1f}s"
            lines.append(
                f"| `{sanitize_markdown_cell(sname)}` | {root_lbl} | {status_lbl} | "
                f"{_format_audit_bytes_cell(entry)} | {_format_audit_files_cell(entry)} | "
                f"{tok_cell} | {lat_cell} | {labels_cell} | "
                f"{sanitize_markdown_cell(_format_audit_detail(entry))} |"
            )
    lines.extend(_render_lint_failures_section(report_data))
    return "\n".join(lines) + "\n"


def _render_lint_failures_section(report_data: Dict[str, Any]) -> List[str]:
    lf = report_data.get("lint_failures")
    if not isinstance(lf, list) or not lf:
        return []
    lines = [
        "",
        "### Lint Failures",
        "",
        "> [!CAUTION]",
        f"> {len(lf)} skill(s) failed static linting and were excluded from live execution.",
        "",
        "| Skill | Status | Details |",
        "| :--- | :--- | :--- |",
    ]
    for row in lf:
        if not isinstance(row, dict):
            continue
        lines.append(
            f"| `{sanitize_markdown_cell(str(row.get('skill', '')))}` | FAIL | "
            f"{sanitize_markdown_cell(str(row.get('details', '')))} |"
        )
    return lines


def generate_live_scorecard_markdown(report_data: Dict[str, Any]) -> str:
    cases_map, s = _extract_normalized_cases_and_summary(report_data)
    meta = report_data.get("metadata") if isinstance(report_data.get("metadata"), dict) else {}
    if meta.get("semantic_audit_only") and not cases_map:
        return generate_semantic_audit_scorecard_markdown(report_data)
    show_tf, show_re, show_trig = bool(s.get("has_tf", True)), bool(s.get("has_reexpand", True)), bool(s.get("has_trig", False))
    cols = [
        "Case", "Status", *(["Skill Read"] if show_trig else []), *([".tf Read"] if show_tf else []),
        *(["Re-expand"] if show_re else []), "Tokens", "Tool Calls", "Time (s)", "Verdict / Judge Summary",
    ]
    lint_fails = report_data.get("lint_failures") if isinstance(report_data.get("lint_failures"), list) else []
    lines = [
        "## Cluster Toolkit Agent Live Evaluation Scorecard", "", "### 1. Executive Summary Scorecard", "",
        "| Metric | Value | Target |", "| :--- | :--- | :--- |",
        f"| **Pass Rate** | {s['passed_cases']}/{s['total_cases']} ({s['pass_rate']:.1f}%) | 100% |",
        *([f"| **Lint Failures** | {len(lint_fails)} | 0 |"] if lint_fails else []),
        *([f"| **Retried Cases** | {s['retried_cases']}/{s['total_cases']} | 0 |"] if s.get("retried_cases", 0) > 0 else []),
        *[f"| **{label}** | {fmt.format(s[key])} | {target} |" for label, key, fmt, target in _active_scorecard_metrics(show_tf, show_re, show_trig)],
        "", "### 2. Per-Case Scorecard Table", "", "| " + " | ".join(cols) + " |", "| " + " | ".join(":---" for _ in cols) + " |",
    ]
    for cname, c in cases_map.items():
        orc = c["oracles"] if isinstance(c.get("oracles"), dict) else c
        reexp = str(orc.get("reexpand", "skipped") or "skipped").split(":", 1)[0]
        s_read = ("yes" if orc.get("skill_triggered", True) else "no") if orc.get("skill_trigger_relevant") else "n/a"
        verdict = sanitize_markdown_cell("; ".join(orc.get("judge_reasoning") or []) or str(c.get("message", "")))
        row = [
            f"`{sanitize_markdown_cell(cname)}`", _format_case_status(c, orc),
            *([s_read] if show_trig else []), *([str(_tf_count(orc))] if show_tf else []), *([sanitize_markdown_cell(reexp)] if show_re else []),
            f"{int(orc.get('total_tokens', 0) or 0):,}", str(int(orc.get("tool_calls_total", 0) or 0)),
            f"{float(c.get('latency_seconds', 0.0) or 0.0):.1f}s", verdict,
        ]
        lines.append("| " + " | ".join(row) + " |")
    lines.extend(_render_semantic_audit_section(report_data, heading_num="3"))
    lines.extend(_render_lint_failures_section(report_data))
    return "\n".join(lines) + "\n"


def _align_comparison_keys(
    b_cases: Dict[str, Dict[str, Any]], a_cases: Dict[str, Dict[str, Any]]
) -> Tuple[Dict[str, Dict[str, Any]], Dict[str, Dict[str, Any]]]:
    if not any("/" in k for k in (*b_cases, *a_cases)):
        return b_cases, a_cases

    def _remap(src: Dict[str, Dict[str, Any]], peer: Dict[str, Dict[str, Any]]) -> Dict[str, Dict[str, Any]]:
        aligned: Dict[str, Dict[str, Any]] = {}
        for key, entry in src.items():
            if "/" in key:
                aligned[key] = entry
            elif entry.get("skill_name"):
                aligned[f"{entry['skill_name']}/{key}"] = entry
            else:
                suffix = f"/{key}"
                peer_hits = [pk for pk in peer if pk.endswith(suffix)]
                aligned[peer_hits[0] if len(peer_hits) == 1 else key] = entry
        return aligned

    return _remap(b_cases, a_cases), _remap(a_cases, b_cases)


def check_baseline_regression(before_data: Dict[str, Any], after_data: Dict[str, Any]) -> Tuple[bool, List[str]]:
    """Verify 'After' has zero case pass->fail regressions relative to 'Before'."""
    b_cases, _ = _extract_normalized_cases_and_summary(before_data)
    a_cases, _ = _extract_normalized_cases_and_summary(after_data)
    b_cases, a_cases = _align_comparison_keys(b_cases, a_cases)
    regressions = [
        f"{cname}: regressed from PASS to {'FAIL' if cname in a_cases else 'MISSING'}"
        for cname, bc in b_cases.items()
        if bc.get("passed") and not a_cases.get(cname, {}).get("passed")
    ]
    return not regressions, regressions


def generate_comparison_markdown(before_data: Dict[str, Any], after_data: Dict[str, Any]) -> str:
    b_cases, b_sum = _extract_normalized_cases_and_summary(before_data)
    a_cases, a_sum = _extract_normalized_cases_and_summary(after_data)
    b_cases, a_cases = _align_comparison_keys(b_cases, a_cases)
    show_tf = bool(b_sum.get("has_tf", True) or a_sum.get("has_tf", True))
    show_re = bool(b_sum.get("has_reexpand", True) or a_sum.get("has_reexpand", True))
    show_trig = bool(b_sum.get("has_trig", False) or a_sum.get("has_trig", False))
    rate_diff = a_sum["pass_rate"] - b_sum["pass_rate"]

    def _exec_row(label: str, key: str, fmt: str) -> str:
        if key == "skills_triggered" and not (b_sum.get("has_trig") and a_sum.get("has_trig")):
            return f"| **{label}** | {fmt.format(b_sum[key]) if b_sum.get('has_trig') else 'n/a'} | {fmt.format(a_sum[key]) if a_sum.get('has_trig') else 'n/a'} | n/a |"
        diff = a_sum[key] - b_sum[key]
        pct = ((a_sum[key] - b_sum[key]) / b_sum[key]) * 100.0 if b_sum[key] else 0.0
        return (
            f"| **{label}** | {fmt.format(b_sum[key])} | {fmt.format(a_sum[key])} | "
            f"{'+' if diff > 0 else ''}{diff:g}" + (f" ({'+' if pct > 0 else ''}{pct:.1f}%)" if b_sum[key] else "") + " |"
        )

    def _s_cell(o: Optional[Dict[str, Any]]) -> str:
        return ("yes" if (o or {}).get("skill_triggered", True) else "no") if (o or {}).get("skill_trigger_relevant") else "n/a"

    cols = [
        "Case", "Before Status", "After Status",
        *(["Before .tf Read", "After .tf Read"] if show_tf else []),
        *(["Before Skill Read", "After Skill Read"] if show_trig else []),
        "Before Tokens", "After Tokens", "Token Delta (%)", "Before Tools", "After Tools", "Before Time (s)", "After Time (s)",
    ]
    lines = [
        "## Cluster Toolkit Agent Evaluation: Before vs. After Impact Report", "", "### 1. Executive Summary Scorecard", "",
        "| Metric | Before | After | Delta |", "| :--- | :--- | :--- | :--- |",
        f"| **Pass Rate** | {b_sum['passed_cases']}/{b_sum['total_cases']} ({b_sum['pass_rate']:.1f}%) | "
        f"{a_sum['passed_cases']}/{a_sum['total_cases']} ({a_sum['pass_rate']:.1f}%) | {'+' if rate_diff > 0 else ''}{rate_diff:.1f} pp |",
        *[_exec_row(label, key, fmt) for label, key, fmt, _ in _active_scorecard_metrics(show_tf, show_re, show_trig)],
        "", "### 2. Per-Case Comparison Table", "", "| " + " | ".join(cols) + " |", "| " + " | ".join(":---" for _ in cols) + " |",
    ]
    for cname in list(dict.fromkeys(list(a_cases.keys()) + list(b_cases.keys()))):
        bc, ac = b_cases.get(cname, {}), a_cases.get(cname, {})
        bo = bc.get("oracles") if isinstance(bc.get("oracles"), dict) else bc
        ao = ac.get("oracles") if isinstance(ac.get("oracles"), dict) else ac
        b_st = _format_case_status(bc, bo)
        a_st = _format_case_status(ac, ao)
        b_tok, a_tok = int((bo or {}).get("total_tokens", 0) or 0), int((ao or {}).get("total_tokens", 0) or 0)
        pct = ((a_tok - b_tok) / b_tok) * 100.0 if b_tok > 0 else 0.0
        row = [
            f"`{sanitize_markdown_cell(cname)}`", b_st, a_st,
            *([str(_tf_count(bo)), str(_tf_count(ao))] if show_tf else []),
            *([_s_cell(bo), _s_cell(ao)] if show_trig else []),
            f"{b_tok:,}", f"{a_tok:,}", f"{'+' if pct > 0 else ''}{pct:.1f}%" if b_tok > 0 else "N/A",
            str(int((bo or {}).get("tool_calls_total", 0) or 0)), str(int((ao or {}).get("tool_calls_total", 0) or 0)),
            f"{float(bc.get('latency_seconds', 0.0) or 0.0):.1f}s", f"{float(ac.get('latency_seconds', 0.0) or 0.0):.1f}s",
        ]
        lines.append("| " + " | ".join(row) + " |")
    reg_ok, regressions = check_baseline_regression(before_data, after_data)
    lines.extend([
        "",
        "### 3. Baseline Regression Check",
        "",
        "No pass-to-fail regressions detected." if reg_ok else "\n".join(f"- `[REGRESSION]` {r}" for r in regressions),
    ])
    lines.extend(_render_semantic_audit_section(after_data, heading_num="4"))
    lines.extend(_render_lint_failures_section(after_data))
    return "\n".join(lines) + "\n"
