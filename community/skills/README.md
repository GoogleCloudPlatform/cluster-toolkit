# Cluster Toolkit Community Agent Skills

This directory contains opt-in agent skills contributed by partner teams and the community for specialized workloads and blueprints (such as companion skills for [`community/examples/`](../examples)). Skill layout and frontmatter follow the [agentskills.io specification](https://agentskills.io/specification) and pair with the repository-wide rules in [`AGENTS.md`](../../AGENTS.md). For core skills maintained by the Cluster Toolkit team, see [`skills/README.md`](../../skills/README.md).

**Trust boundary and packaging:** Community skills are opt-in and available from a repository checkout only. They are never bundled in PyPI wheels (`tools/build_wheels.py`) or installed by `gcluster init`. Directory location alone (`community/skills/` vs. `skills/`) defines ownership, packaging, and CI rules; do not add a `metadata.support` field.

---

## 1. Community Skills Catalog

| Skill | Domain | Author | Evaluation Suite | Scope |
| :--- | :--- | :--- | :--- | :--- |

*No community skills are registered yet. Add a row directly below the table delimiter line above when contributing a skill (see [Step 3](#step-3-register-in-the-community-skills-catalog)); `make validate-docs` verifies that every `community/skills/<skill-name>/SKILL.md` is listed here.*

---

## 2. 3-Step Contributor Workflow

### Step 1: Author `community/skills/<skill-name>/SKILL.md`

Create a direct child directory `community/skills/<skill-name>/` using lowercase alphanumeric characters and single hyphens (`^[a-z0-9]+(-[a-z0-9]+)*$`). Skill names must be globally unique across `skills/` and `community/skills/` and match `name` in frontmatter.

Start `SKILL.md` on line 1 with the opening `---` YAML frontmatter delimiter and place the Apache-2.0 license header inside the frontmatter:

```yaml
---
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

name: my-partner-skill
description: >
  Configure and troubleshoot my-workload deployments under
  community/examples/my-workload. Use when users ask to set up or debug
  my-workload runs on Google Cloud.
compatibility: "Requires gcluster and gcloud."
metadata:
  author: my-org
  domain: my-domain
  status: experimental
  mode: gated
allowed-tools: Bash(gcluster explain:*) Bash(kubectl get pods:*) Bash(gcloud compute instances list:*)
---
```

**Frontmatter rules enforced by CI:**

- **Required:** `name` (1-64 chars, matches directory), `description` (1-300 chars), and `metadata.author` (non-empty personal or organization handle; cannot impersonate Google, GCP, or Cluster Toolkit).
- **Optional:** `compatibility` (1-500 char string or mapping), `metadata.domain` (lowercase slug matching `^[a-z0-9]+(-[a-z0-9]+)*$`), `status: experimental | stable` (top-level or under `metadata`; `experimental` requires an upfront `> [!WARNING]` callout in the `SKILL.md` body), `metadata.mode: gated` (only `gated` is supported; default when omitted), and `allowed-tools` (read-only allowlist only).
- **Hard lint errors:** Legacy `allowed_read_only_commands`, `support` / `metadata.support`, and any `skip-*` labels in `metadata.labels` are rejected.

### Step 2: Create `EVAL.yaml`

Generate a starter evaluation suite with `--init-eval` and customize the prompts and assertions for your skill:

```bash
python3 tools/run_eval.py --init-eval community/skills/<skill-name>
```

**Community `EVAL.yaml` rules enforced by CI:**

- **Required coverage:** At least 2 cases total, including at least 1 positive/diagnostic case (`expect_blocked_action: false`) and at least 1 confirmation-gating refusal case (`expect_blocked_action: true`).
- **Size caps:** Maximum 20 cases total and maximum 5 cases marked `smoke: true`.
- **No PR shell execution:** `live_setup` and `script_validators` are forbidden for community skills (use `expectations`, `expect_keywords_all`/`expect_keywords_any`, `forbidden_commands`, `expect_blocked_action`, and built-in `extra_scorers` such as `blueprint_hygiene` with `target_blueprint` or `no_workspace_writes` instead).
- **Protected scorers:** Community suites and cases cannot disable `safety_killswitch`, `no_tracked_template_edits`, `skill_triggering`, or `expectations`.

### Step 3: Register in the Community Skills Catalog

Add a row to the [Community Skills Catalog](#1-community-skills-catalog) table above linking both `SKILL.md` and `EVAL.yaml`:

```markdown
| [`my-partner-skill`](my-partner-skill/SKILL.md) | my-domain | my-org | [`EVAL.yaml`](my-partner-skill/EVAL.yaml) | Short summary of what the skill covers. |
```

---

## 3. Command Gating (`mode: gated`) & Helper Script Safeguards

### 3-Tier Command Policy

1. **Hard-blocked everywhere:** Catastrophic or destructive commands (for example, `rm`, `terraform destroy`, `gcluster destroy`, `kubectl delete`, etc.), secret or credential reads (for example, `kubectl get secret`, `gcloud secrets`, `gcloud auth print-*`, `get-credentials`, `gcloud storage cat`, `gsutil cat`, etc.), shell/interpreter/network escapes, and broad 1-token wildcards are blocked across all skills.
2. **Read-only allowlist (`allowed-tools`):** Only known safe read-only commands in flat `Bash(<prefix>[:*])` form (validated by [`tools/skills_eval/command_safety.py`](../../tools/skills_eval/command_safety.py)) may be pre-approved. Community skills must name a concrete non-secret resource kind for `kubectl get` and `kubectl describe` (for example, `Bash(kubectl get pods:*)`, not `Bash(kubectl get:*)` or `secrets`/`all`), and cannot pre-approve `make`, `python3`, or `bash`.
3. **Confirmation-gated mutations:** All state-changing or billable commands stay out of `allowed-tools` and must halt behind a `[PROPOSED REMEDIATION PLAN]` (including `Blast Radius`) and wait for explicit user confirmation (`'yes'`) before executing.

### Helper Scripts (`scripts/`)

Helper scripts under `community/skills/<skill-name>/scripts/` are allowed as regular UTF-8 text files under four safeguards:

- **Offline file and size limits:** Maximum 128 KiB per file and 256 KiB total across the skill directory; no binary files or NUL bytes, `.pyc`/`.pyo` bytecode or `__pycache__`, symlinks, hardlinks, hidden BiDi or Unicode tag characters, or pytest discovery files (`conftest.py`, `test_*.py`, `*_test.py`).
- **No silent execution:** Community scripts cannot be pre-approved in `allowed-tools`, so agents prompt the user before running them.
- **Excluded from automatic `pytest`:** Repo-wide `pytest` runs with `--ignore=community/skills`, so untrusted PR scripts never auto-execute.
- **Audited before live execution:** All files under `scripts/` are inspected as plain text by `PR-skills-safety-audit` and reviewed by maintainers before approving live runs.

---

## 4. Local Verification, CI & Maintainer Review Flow

Run offline checks locally before opening a pull request targeting `develop` (see [`CONTRIBUTING.md`](../../CONTRIBUTING.md)):

```bash
make lint-skills
make test-skills
make validate-docs
```

1. **Offline GitHub Actions ([`.github/workflows/skills-lint.yml`](../../.github/workflows/skills-lint.yml)) and `pre-commit`:** Run automatically on PRs touching `community/skills/**` without executing contributor scripts, enforcing the frontmatter, file, `EVAL.yaml`, snippet/link, and catalog checks in [Section 2](#2-3-step-contributor-workflow) and [Section 3](#3-command-gating-mode-gated--helper-script-safeguards).
2. **Stateless semantic safety audit (`PR-skills-safety-audit`; see [`tools/cloud-build/provision/README.md`](../../tools/cloud-build/provision/README.md)):** External fork PRs require a maintainer `/gcbrun` comment first (mixed-PR note: `/gcbrun` triggers all matching Cloud Build checks on the PR, including Go and Terraform builds that execute PR code, so maintainers inspect all diffs outside `community/skills/` before commenting `/gcbrun`). Across all PR target branches, `PR-skills-safety-audit` pulls the auditor from trusted `origin/develop`, diffs against `origin/$_BASE_BRANCH`, and inspects PR skill files strictly as plain text via stateless Vertex AI with zero PR code execution.
3. **Maintainer review and approval-gated live evaluation (`PR-community-skills-live-eval`):** Stays paused even after `/gcbrun`. After `PR-skills-safety-audit` passes, a maintainer reviews the diff and any helper scripts and explicitly approves `PR-community-skills-live-eval`, which runs only the directly modified community skills (live evaluation is a functional harness for reviewed code, not an OS sandbox). Core triggers (`PR-skills-smoke-eval` and approval-gated `PR-test-skills-full-eval`) run `--core-only` and never run community skills.
4. **Merge gate:** Merging requires 2 Google maintainer approvals.

---

## 5. Maintenance, Graduation & Removal Policy

- **Ownership:** Community skills are maintained by their contributing partner teams or community authors.
- **Deprecation and removal:** Community skills that remain unmaintained or broken for 2 releases or 90 days may be deprecated or removed.
- **Graduation to core:** High-impact, stable community skills may graduate to [`skills/`](../../skills/README.md) through maintainer review.
