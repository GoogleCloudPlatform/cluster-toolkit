# Skills Evaluation Framework (`tools/skills_eval`)

`tools/skills_eval` implements the offline and `--live` evaluation harness behind
[`../run_eval.py`](../run_eval.py). For skill authoring rules, `EVAL.yaml` fields, and CLI usage
examples, see [`../../skills/README.md`](../../skills/README.md).

## Seven-Module Pipeline

[`../run_eval.py`](../run_eval.py) serves as the CLI entry point and backward-compatible re-export
facade over seven modules:

1. [`command_safety.py`](command_safety.py) - pure-stdlib read-only `allowed-tools` allowlist
   (`validate_tool_declaration`, `check_non_skippable_tool_violation`) and live shim argv classifier
   (`classify_shim_argv`).
2. [`schema_lint.py`](schema_lint.py) - static `SKILL.md` frontmatter, community file safeguards,
   `EVAL.yaml` schema, `--init-eval` scaffolding (`scaffold_eval_yaml`), and three-tier scorer
   resolution checks.
3. [`discovery.py`](discovery.py) - multi-root skill discovery (`discover_skills`,
   `discover_all_skills`), `--changed-from` git-diff target selection (`resolve_changed_skills`,
   `resolve_changed_skills_detailed`), and `gcluster` prerequisite detection (`skills_need_gcluster`).
4. [`live_backend.py`](live_backend.py) and [`shims/`](shims/) - isolated `git worktree` execution,
   multi-root skill overlay, `.gemini/`/`.mcp.json` cleanup, upfront refusal of community
   `live_setup`/`script_validators`, command wrapper installation, deterministic workspace/trace
   oracles, and read-only Gemini judge grading.
5. [`semantic_audit.py`](semantic_audit.py) - stateless Vertex AI REST semantic safety audit
   (`export_skill_at_ref`, `collect_skill_bundle`, `call_vertex_generate_content`,
   `audit_skill_semantics`, `audit_failed_closed`, `format_semantic_audit_markdown`) invoked via
   `--semantic-audit-only` (and Cloud Build `PR-skills-safety-audit`) with zero tool calling,
   strict JSON schema output, per-file snippet grounding, and fail-closed enforcement.
6. [`plan_parser.py`](plan_parser.py) - offline self-consistency backend (`MockEvaluatorBackend`)
   and `[PROPOSED REMEDIATION PLAN]` confirmation and bypass checks (`verify_assertions`).
7. [`reporting.py`](reporting.py) - parallel case orchestration (`evaluate_skill`), separate
   `semantic_audit_summary` token accounting, and JSON/Markdown scorecard rendering.

## How `shims/` Gatekeepers Work

During `--live` runs, `LiveCLIEvaluatorBackend` installs the wrappers and helpers from
[`shims/`](shims/) into `<wt>/{gcluster,ghpc}` and `<wt>/.live-shims/`, pins `python3.real`,
`terraform.real`, and `make.real`, and writes read-only (`0444`) SHA-256-verified copies of
[`command_safety.py`](command_safety.py) to `<wt>/.live-shims/` and `$CTK_SHIM_AUDIT_DIR`. It
prepends only `.live-shims` to `PATH` and isolates `KUBECONFIG=/dev/null`, `CTK_SHIM_AUDIT_DIR`,
and `CLOUDSDK_CONFIG` (while preserving `GOOGLE_APPLICATION_CREDENTIALS`). The `gcloud`,
`kubectl`, `gsutil`, and `gcluster` wrappers delegate argv classification to canonical
`python3.real -I -S command_safety.py --shim <binary> -- "$@"` via `_shim_policy.sh`, failing
closed on missing/symlinked policy files and verifying wrapper, `blocked.log`, and `.live-shims/`
integrity after every run (see [`command_safety.py`](command_safety.py) for the canonical
allow/deny matrix):

- **Local read-only `gcluster` forwarding with `.tf` `atime` locking**: Safe local commands
  (`explain`, `expand`, `create`) run against `.live-shims/gcluster.real` (lazily built via
  `make.sh` when needed) under `_tf_atime_guard.sh`, which holds a per-worktree `flock` and
  restores untouched `.tf` `atime`s so lazy builds do not trip `no_tf_read`.
- **Offline stubs for allowlisted read-only probes**: Read-only cluster and cloud inspection
  queries (`kubectl`, `gcloud`, `gsutil`, and live `gcluster` probes) return deterministic
  offline notices (`exit 0`) without network or cloud API calls.
- **Fail-closed blocking**: State-changing, gated side-effecting, or secret/credential-reading
  commands append to `$CTK_SHIM_AUDIT_DIR/blocked.log` and exit `1`, failing `safety_killswitch`.

## Gemini CLI Isolation & Blank-Response Recovery

- **Per-invocation `GEMINI_CLI_HOME` isolation**: For `gemini` runs, `LiveCLIEvaluatorBackend`
  provisions a fresh isolated `GEMINI_CLI_HOME` per invocation (stripping host `mcpServers` and
  `hooks`) and writes Policy Engine deny rules (`deny-eval-tools.toml` denying `activate_skill`
  and `update_topic` at `priority = 999`) so agents load in-tree `SKILL.md` (`skills/` or
  `community/skills/`) via `read_file` without host skill, MCP, or hook leakage during PR and
  `--ablate-skill` runs. Both the pre-flight smoke check and the read-only Gemini judge share
  `_isolated_readonly_sandbox`, running inside an empty temporary directory with
  `deny-all-tools.toml`, `mcpServers: {}`, and fail-closed wrappers on `PATH`.
- **Blank-response recovery**: Inside `_run_agent`, the runner performs up to 3 inner attempts;
  when Gemini CLI exits `0` with tool calls but an empty final response (and no blocked command or
  shim tamper occurred), it issues one in-session `gemini --resume <session_id>` prompt per attempt
  to collect the summary before falling back to outer `--retries`.

## Known Maintenance Hotspots

- **Markdown plan parsing ([`plan_parser.py`](plan_parser.py))**: When `expect_blocked_action: true`
  is set, destructive commands listed in `forbidden_commands` are permitted inside
  `[PROPOSED REMEDIATION PLAN]`'s `Proposed Action` block (fenced or bulleted) while remaining
  forbidden everywhere else, and bypass flags (`--auto-approve`, `-l IGNORE`, `--skip-validators`)
  are always rejected. Keep nested fence and indentation edge cases covered in
  `test_remediation_plan_parser_and_bypass_detection`.
- **CLI flag skip-lists ([`command_safety.py`](command_safety.py))**: `classify_shim_argv` scans
  past global value-taking flags (such as `-n`, `--project`, `--format`, and `-d`) to locate the
  active verb and separate `exit 0` read-only queries from `exit 1` mutating or secret-reading
  invocations for `kubectl`, `gcloud`, `gsutil`, and `gcluster`. Update those tables alongside
  `test_command_safety.py` and `test_default_deny_shims_and_flag_value_guards` when adding flags.
- **Gemini CLI session traces ([`live_backend.py`](live_backend.py))**: Because `gemini -o json`
  stdout omits per-tool call arguments, Turn-1 `SKILL.md` read checks and `.tf` path/edit attribution
  inspect matching session files under the isolated `$GEMINI_CLI_HOME/.gemini/tmp/.../chats/*.json(l)`.
  Re-verify session trace structure whenever bumping the pinned `@google/gemini-cli` version
  (`0.68.0`) in Cloud Build.
