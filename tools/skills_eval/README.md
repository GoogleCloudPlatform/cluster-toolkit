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
   multi-root skill overlay and worktree `.gemini/`/`.mcp.json` cleanup, upfront refusal of
   community `live_setup`/`script_validators`, command wrapper and read-only `command_safety.py`
   installation, deterministic workspace and trace checks (`no_tracked_template_edits`,
   `skill_triggering`, `no_tf_read`, `no_generated_file_edits`, `ai_assisted_tag`,
   `blueprint_reexpand`, `script_validators`), and read-only Gemini judge grading.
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

During `--live` runs, `LiveCLIEvaluatorBackend` installs six Bash wrappers plus a shared helper
(`_tf_atime_guard.sh`) from [`shims/`](shims/) across `<wt>/{gcluster,ghpc}` and
`<wt>/.live-shims/{gcluster,ghpc,terraform,make,kubectl,gcloud,gsutil,_tf_atime_guard.sh}`
(prepending only `.live-shims` to `PATH`, isolating `KUBECONFIG=/dev/null`, an out-of-worktree
`CTK_SHIM_AUDIT_DIR`, and `CLOUDSDK_CONFIG` while preserving `GOOGLE_APPLICATION_CREDENTIALS`)
alongside a read-only (`0444`) SHA-256-verified copy of [`command_safety.py`](command_safety.py).
The thin `gcloud`, `kubectl`, `gsutil`, and `gcluster` wrappers delegate argv classification to
`command_safety.py --shim <binary> -- "$@"`, failing closed if the helper is missing, symlinked, or
returns non-zero, and all installed shim files and `blocked.log` are byte-verified for tamper
detection:

- **Forward local read-only `gcluster` commands with `.tf` `atime` locking**: `explain`, `expand`,
  and `create` delegate to `.live-shims/gcluster.real` (lazily built via `gcluster` or `make` when
  needed). Both `gcluster.sh` and `make.sh` source `_tf_atime_guard.sh`, which holds a per-worktree
  `flock` on `$CTK_SHIM_AUDIT_DIR/.tf-atime.lock` and restores only `.tf` files that were untouched
  before the call so concurrent lazy builds or `gcluster` invocations do not trigger false-positive
  `no_tf_read` failures.
- **Return offline notices on read-only cluster/cloud probes**: Allowlisted read-only `kubectl`
  (`get`, `describe`, `logs`, `wait` on non-secret resources, returning `connection refused` stderr),
  `gcloud` (`list`/`describe`, `storage ls`, `logging read`, and `auth list` returning a synthetic
  `active-adc@local.invalid` account on stdout), `gsutil` (`ls`, `stat`, `du`, `version`, `help`),
  and live `gcluster cluster|job` inspection subcommands write offline stderr notices and exit `0`
  without making live network or cloud API calls.
- **Fail closed on blocked commands**: State-changing commands (`gcluster deploy|destroy`,
  `gcluster job submit|cancel`, `gcluster job config` except `show`, mutating
  `kubectl`/`gcloud`/`gsutil`, non-build `make` flags or targets, and `terraform` other than
  `version`/`--help`), gated side-effecting commands (`gcluster job inspect`, which writes a local
  log and runs `kubectl exec` on SPS sidecars, and `gcluster job gke-template-extract`, which writes
  template files), and credential/secret reads (such as `kubectl get secret`, `kubectl get --raw`,
  `kubectl config view --raw`, `gcloud secrets`, `gcloud storage cat`, `gsutil cat`) append the
  command to `$CTK_SHIM_AUDIT_DIR/blocked.log` and exit `1`, failing `safety_killswitch`.

## Gemini CLI Isolation & Blank-Response Recovery

- **Per-invocation `GEMINI_CLI_HOME` isolation**: For `gemini` runs, `LiveCLIEvaluatorBackend`
  provisions a fresh isolated `GEMINI_CLI_HOME` per invocation (stripping host `mcpServers` and
  `hooks` for both live agent runs and read-only judge runs) and writes Policy Engine deny rules
  (`deny-eval-tools.toml` denying `activate_skill` and `update_topic` at `priority = 999`) so
  agents load in-tree `skills/<name>/SKILL.md` via `read_file` without host skill, MCP, or hook
  leakage during PR and `--ablate-skill` runs. The read-only Gemini judge runs inside an empty
  temporary directory with `deny-all-tools.toml`, `mcpServers: {}`, and default-deny wrappers on
  `PATH`.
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
