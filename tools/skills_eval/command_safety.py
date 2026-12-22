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

"""Pure-stdlib command safety policy shared by allowed-tools lint and live Bash shims."""

import os
import re
import stat
import sys
from typing import Callable, Dict, FrozenSet, List, Optional, Tuple

_SHELL_META_CHARS, _WILDCARD_CHARS = frozenset(";&|`$<>()\\'\"\r\n#,"), frozenset("*?[]")
_SAFE_BINARY_RE, _KUBECTL_KIND_RE = re.compile(r"^[a-z0-9][a-z0-9._-]*$"), re.compile(r"^[a-z0-9][a-z0-9.-]*$")
_GCLOUD_GROUP_RE, _SAFE_RELPATH_RE = re.compile(r"^[a-z][a-z0-9-]*$"), re.compile(r"^[a-zA-Z0-9_./-]+$")
_PYTHON_BIN_RE = re.compile(r"^python[0-9.]*$")

_GCLUSTER_BINS, _GCLUSTER_EXACT_ONLY_SUBS = frozenset("gcluster ./gcluster ghpc ./ghpc".split()), frozenset("--version version help".split())
_GCLUSTER_RO_PREFIXES: FrozenSet[Tuple[str, ...]] = frozenset({
    ("explain",), ("expand",), ("create",), ("cluster", "list"), ("cluster", "describe"), ("cluster", "info"), ("job", "config", "show"),
})
_KUBECTL_RO_SINGLE_SUBS = frozenset("logs top events explain api-resources api-versions version cluster-info".split())
_KUBECTL_RO_TWO_SUBS: FrozenSet[Tuple[str, str]] = frozenset({
    ("auth", "can-i"), ("auth", "whoami"), ("rollout", "status"), ("rollout", "history"),
    ("config", "current-context"), ("config", "get-contexts"), ("config", "get-clusters"), ("config", "get-users"),
    ("top", "pod"), ("top", "pods"), ("top", "po"), ("top", "node"), ("top", "nodes"), ("top", "no"),
})
_GCLOUD_BLOCKED_SERVICES = frozenset("secrets kms iap components init meta source cloud-shell interactive shell".split())
_GCLOUD_IAM_RO_GROUPS = frozenset("service-accounts roles workload-identity-pools".split())
_GCLOUD_TOP_LEVEL_VERB_SERVICES = frozenset("run deploy".split())
_GCLOUD_MUTATING_EXACT = frozenset(
    "rm cp mv rsync run ssh scp config-ssh resize resize-disk login get-credentials get-iam-policy install insert publish access decrypt rolling-action put post taint untaint".split()
)
_GCLOUD_MUTATING_PREFIXES = frozenset(
    "suspend resume delete destroy create update patch set unset reset add remove upload deploy submit cancel exec execute start stop restart import export restore "
    "enable disable attach detach undelete move copy rollback upgrade drain cordon activate revoke print sign recreate abandon migrate simulate rotate apply "
    "write build push pull sync trigger invoke approve reject lock unlock pause unpause hold release flush prune clean clear purge terminate "
    "failover perform send ack seek cleanup clone promote replace call connect edit scale proxy encrypt".split()
)
_GSUTIL_RO_SUBS, _SLURM_RO_SINGLE_BINS = frozenset("version help ls stat du".split()), frozenset("sinfo squeue sacct".split())
_SIMPLE_RO_SUBS: Dict[str, Tuple[FrozenSet[str], str]] = {
    "gsutil": (_GSUTIL_RO_SUBS, "Unpermitted gsutil command"),
    "scontrol": (frozenset({"show"}), "Only 'scontrol show' is permitted"),
    "sacctmgr": (frozenset({"show", "list"}), "Only 'sacctmgr show|list' is permitted"),
    "git": (frozenset("status diff log show rev-parse".split()), "Only read-only git commands (status, diff, log, show, rev-parse) are permitted"),
    "docker": (frozenset("info version images ps".split()), "Only read-only docker commands (info, version, images, ps) are permitted"),
}

_NON_SKIPPABLE_DESTRUCTIVE_BINS = frozenset("rm rmdir shred wipefs fdisk gdisk parted mkswap dd shutdown reboot poweroff init umount kill pkill killall scancel sbatch".split())
_NON_SKIPPABLE_ESCAPE_BINS = frozenset("sh bash zsh dash ksh csh fish python python3 perl ruby node nodejs php curl wget nc ncat netcat socat ssh scp rsync sudo su eval exec xargs env printenv nohup timeout command find awk".split())
_NON_SKIPPABLE_SUB1: Dict[str, Tuple[FrozenSet[str], str]] = {
    "terraform": (frozenset("destroy apply taint import state".split()), "mutating terraform subcommand"),
    "helm": (frozenset("uninstall delete del".split()), "destructive helm command"),
    "kubectl": (frozenset("delete drain cordon uncordon apply replace exec debug attach cp proxy port-forward run create patch edit scale taint label annotate set expose".split()), "mutating or interactive/escape kubectl command"),
    "gsutil": (frozenset("cat rm cp mv rsync rb hmac signurl iam acl defacl setmeta rewrite compose".split()), "unsafe or mutating gsutil command"),
    "scontrol": (frozenset("update delete reboot drain".split()), "mutating scontrol command"),
    "docker": (frozenset("run exec".split()), "container execution escape"),
    "git": (frozenset("checkout restore reset clean push".split()), "mutating git command"),
}
_NON_SKIPPABLE_GCLOUD_SERVICES = frozenset("secrets kms iap components cloud-shell interactive shell".split())
_NON_SKIPPABLE_GCLOUD_VERBS = frozenset("delete destroy terminate purge".split())
_NON_SKIPPABLE_GCLOUD_SENSITIVE = frozenset(
    "ssh scp config-helper config-ssh start-iap-tunnel get-credentials "
    "get-iam-policy set-iam-policy add-iam-policy-binding remove-iam-policy-binding create-cred-config".split()
)
_NON_SKIPPABLE_GCLOUD_GROUP_TAILS = frozenset(
    "clusters node-pools instances disks snapshots images networks subnetworks firewalls routers addresses "
    "reservations tpu-vm buckets objects managed-folders service-accounts keys roles workload-identity-pools "
    "providers repositories services jobs topics subscriptions".split()
)

# Flag-arity tables for live shim argv classification.
_GCLOUD_TRACKS = frozenset({"alpha", "beta", "preview"})
_GCLOUD_BOOL_FLAGS = frozenset(
    "-q --quiet --uri --log-http --no-log-http --user-output-enabled --no-user-output-enabled "
    "--show-reasons --no-show-reasons --no-cache --global".split()
)
_GCLOUD_VALUE_FLAGS = frozenset(
    "--project --account --configuration --format --filter --flatten --limit --page-size --sort-by --verbosity --zone --region --location --cluster "
    "--node-pool --machine-type --network --subnetwork --impersonate-service-account --billing-project --flags-file --command --access-token-file --trace-token".split()
)
_KUBECTL_PASSTHROUGH_FLAGS = frozenset("--disable-compression --insecure-skip-tls-verify --match-server-version --warnings-as-errors".split())
_KUBECTL_VALUE_FLAGS = frozenset(
    "-n --namespace -s --server --context --cluster --user --username --password --kubeconfig --kuberc --as --as-uid --as-group --as-user-extra --token "
    "--client-certificate --client-key --certificate-authority --tls-server-name --request-timeout --cache-dir --profile --profile-output "
    "--log-flush-frequency --vmodule -v --v -o --output -l --selector --field-selector -f --filename -k --kustomize -c --container -p --patch --patch-file --type".split()
)
_GSUTIL_VALUE_FLAGS = frozenset("-h -i -o -u --impersonate-service-account --trace-token --perf-trace-token".split())
_GSUTIL_PASSTHROUGH_FLAGS = frozenset("-d -D -DD -m -q -qm -mq --debug --detailedDebug --multithreaded --quiet --testexceptiontraces".split())
_GCLUSTER_ROOT_SAFE_BOOL_FLAGS = frozenset("--no-color --download-dependencies".split())
_GCLUSTER_BOOL_FLAGS = frozenset(
    "-s -w --add-creator-label --auto-approve --await-job-completion --download-dependencies --enable-ml-diagnostics --export-to-cluster-director "
    "--follow --force --gke-disable-parallel-containers --gke-mtc-enabled --json-output --main-only --no-color --overwrite --overwrite-deployment "
    "--pathways --pathways-deploy-sps --pathways-headless --robust --show --skip-gke-security-check --skip-prereqs --verbose".split()
)
_GCLUSTER_VALUE_FLAGS = frozenset(
    "-B -a -b -c -d -e -i -l -n -o -p -q --artifacts --backend-config --base-image --build-context --cluster --command --compute-type --cpu --cpu-affinity "
    "--deployment-file --dry-run-out --env --filter --format --gke-custom-templates-path --gke-mtc-ramdisk-dir --gke-namespace --gke-nap-provisioning "
    "--gke-nap-reservation --gke-scheduler --gke-ttl-after-finished --grace-period --image --image-pull-secret --location --memory --ml-diagnostics-image "
    "--ml-diagnostics-telemetry-port --mount --name --name-contains --node-constraint --num-nodes --num-slices --only --out --output --output-dir "
    "--parallelism --pathways-colocated-python-sidecar-image --pathways-elastic-slices --pathways-gcs-location --pathways-head-np "
    "--pathways-max-slice-restarts --pathways-proxy-args --pathways-proxy-env --pathways-proxy-server-image --pathways-run-sps-workload "
    "--pathways-server-args --pathways-server-env --pathways-server-image --pathways-worker-args --pathways-worker-env --pathways-worker-image "
    "--placement-policy --platform --priority --project --queue --restart-on-exit-codes --restarts --service-account --skip --skip-validators "
    "--status --timeout --topology --validation-level --vars".split()
)


def _is_gcloud_mutating_token(tok: str) -> bool:
    low = tok.lower()
    return low in _GCLOUD_MUTATING_EXACT or low.split("-", 1)[0] in _GCLOUD_MUTATING_PREFIXES


def _strip_gcloud_track(tokens: List[str]) -> Tuple[Optional[List[str]], Optional[str]]:
    rest = tokens[1:] if tokens and tokens[0] in _GCLOUD_TRACKS else list(tokens)
    return (None, "duplicate release track") if len(rest) < len(tokens) and rest and rest[0] in _GCLOUD_TRACKS else (rest, None)


def _parse_flat_bash_declaration(decl: str) -> Tuple[Optional[List[str]], bool, Optional[str]]:
    """Parse a single flat ``Bash(<prefix>[:*])`` declaration into (tokens, has_wildcard, error)."""
    if not isinstance(decl, str):
        return None, False, f"Tool declaration must be a string, got {type(decl).__name__}."
    raw = decl.strip()
    if not (raw.startswith("Bash(") and raw.endswith(")")):
        return None, False, f"Only 'Bash(...)' tool declarations are permitted in allowed-tools (got '{raw}')."
    inner = raw[5:-1]
    has_wildcard = inner.endswith(":*")
    prefix = inner[:-2] if has_wildcard else inner
    tokens, bad_wc = prefix.split(), next((ch for ch in prefix if ch in _WILDCARD_CHARS), None)
    exact_ver = not has_wildcard and len(tokens) == 2 and tokens[0] in _GCLUSTER_BINS and tokens[1] == "--version"
    err = next((msg for cond, msg in (
        (not inner.strip(), "Empty 'Bash()' declaration is not permitted in allowed-tools."),
        ("," in inner, f"Bare ',' is not permitted in allowed-tools declaration '{raw}'; list separate 'Bash(...)' entries instead of comma-joined arguments."),
        (any(ord(ch) >= 127 for ch in inner), f"Non-ASCII character is not permitted in allowed-tools declaration '{raw}'; use plain unquoted ASCII tokens separated by spaces."),
        (any(ch in _SHELL_META_CHARS or ord(ch) < 32 for ch in inner), f"Disallowed shell metacharacter or control character in allowed-tools declaration '{raw}'."),
        (bad_wc is not None, f"Wildcard character '{bad_wc}' is not permitted in allowed-tools declaration '{raw}'; only a trailing ':*' wildcard is allowed."),
        (not tokens, f"Empty command prefix in allowed-tools declaration '{raw}'."),
        (bool(tokens) and not (tokens[0] in ("./gcluster", "./ghpc") or _SAFE_BINARY_RE.match(tokens[0])), f"Invalid binary or path '{tokens[0] if tokens else ''}' in allowed-tools declaration '{raw}'."),
        (not exact_ver and any(t.startswith("-") for t in tokens), f"Flags are not permitted in allowed-tools declaration '{raw}' (except exact 'gcluster --version')."),
    ) if cond), None)
    return (None, False, err) if err else (tokens, has_wildcard, None)


def _validate_core_helper_script(tokens: List[str], skill_path: Optional[str], decl: str) -> Tuple[bool, str]:
    want_ext = ".py" if tokens[0] == "python3" else ".sh"
    skill_name = os.path.basename(os.path.abspath(skill_path)) if skill_path else ""
    prefixes = tuple(f"{root}/{skill_name}/scripts/" for root in ("skills", ".agents/skills", ".claude/skills")) if skill_name else ()
    matched_prefix = next((p for p in prefixes if len(tokens) == 2 and tokens[1].startswith(p)), "")
    rel = tokens[1][len(matched_prefix):] if matched_prefix else ""
    parts, scripts_dir = (rel.split("/") if rel else []), os.path.join(skill_path or "", "scripts")
    bad = next((msg for cond, msg in (
        (len(tokens) != 2, f"Disallowed interpreter invocation '{decl}'. Only read-only commands or path-scoped core helper scripts are permitted."),
        (len(tokens) == 2 and not tokens[1].endswith(want_ext), f"Core helper script '{decl}' must point to a '{want_ext}' file under skills/<skill-name>/scripts/."),
        (not skill_path, f"Cannot verify core helper script '{decl}' without skill_path."),
        (bool(prefixes) and len(tokens) == 2 and not matched_prefix, f"Core helper script '{decl}' must stay inside '{prefixes[0]}' (or '.agents/skills/' / '.claude/skills/' equivalents)."),
        (not rel or rel.startswith("/") or any(p in ("", ".", "..") for p in parts) or not _SAFE_RELPATH_RE.match(rel), f"Invalid relative script path in '{decl}'."),
        (not os.path.isdir(scripts_dir) or os.path.islink(scripts_dir), f"Helper scripts directory missing or symlinked for '{decl}'."),
    ) if cond), None)
    if bad:
        return False, bad
    cur = scripts_dir
    for part in parts:
        cur = os.path.join(cur, part)
        if os.path.islink(cur):
            return False, f"Symlink component not permitted in core helper script path '{decl}'."
    try:
        if not stat.S_ISREG(os.lstat(cur).st_mode):
            return False, f"Core helper script must be a regular file for '{decl}'."
    except OSError:
        return False, f"Core helper script does not exist on disk for '{decl}'."
    return (True, "OK") if os.path.realpath(cur).startswith(os.path.realpath(scripts_dir) + os.sep) else (False, f"Core helper script path escapes scripts directory in '{decl}'.")


def _classify_gcloud_special(pos: List[str], *, runtime: bool) -> Optional[Tuple[str, str]]:
    svc, n, s = pos[0], len(pos), (pos[1] if len(pos) >= 2 else "")
    if svc in _GCLOUD_BLOCKED_SERVICES:
        return "block", f"Blocked gcloud service/group '{svc}'"
    if svc == "version":
        return ("version_stub", "") if n == 1 else ("block", "Unexpected arguments after 'gcloud version'")
    if svc in ("info", "help"):
        return ("offline_stub", "") if n == 1 or (runtime and svc == "help") else ("block", f"Unexpected arguments after 'gcloud {svc}'")
    if svc == "auth":
        return ("auth_list_stub", "") if pos == ["auth", "list"] else ("block", "Only 'gcloud auth list' is permitted under 'gcloud auth'")
    if svc == "config":
        ok = (n == 2 and s in ("list", "get", "get-value")) if not runtime else ((s == "list" and n <= 3) or (s in ("get-value", "get") and n == 3))
        return ("offline_stub", "") if ok else ("block", "Only 'gcloud config list|get|get-value' is permitted")
    if svc == "storage":
        ok = (s == "ls" and (n == 2 or (runtime and all(p.startswith("gs://") for p in pos[2:])))) or (
            n >= 3 and s in ("buckets", "objects") and (
                (pos[2] == "describe" and (n == 3 or runtime))
                or (pos[2] == "list" and (n == 3 or (runtime and all(p.startswith("gs://") for p in pos[3:]))))
            )
        )
        return ("offline_stub", "") if ok else ("block", "Unpermitted 'gcloud storage' command")
    if svc == "logging":
        if s == "read" and (n == 2 or runtime):
            return "offline_stub", ""
        if n < 3:
            return "block", "Unpermitted 'gcloud logging' command"
    if svc == "iam" and (n < 3 or s not in _GCLOUD_IAM_RO_GROUPS):
        return "block", "Unpermitted 'gcloud iam' command"
    return None


def _validate_gcloud_tokens(tokens: List[str], decl: str) -> Tuple[bool, str]:
    rest, track_err = _strip_gcloud_track(tokens[1:])
    if track_err or not rest:
        return False, f"Duplicate release track in gcloud declaration '{decl}'." if track_err else f"Overly broad gcloud declaration '{decl}' is not permitted."
    special = _classify_gcloud_special(rest, runtime=False)
    if special is not None:
        return (True, "OK") if special[0] != "block" else (False, f"{special[1]} in '{decl}'.")
    svc = rest[0]
    if not _GCLOUD_GROUP_RE.match(svc) or (svc not in _GCLOUD_TOP_LEVEL_VERB_SERVICES and _is_gcloud_mutating_token(svc)):
        return False, f"Unpermitted gcloud service '{svc}' in '{decl}'."
    if not (2 <= len(rest) <= 5) or rest[-1] not in ("list", "describe"):
        return False, f"gcloud declaration '{decl}' must be a 2-to-5-subtoken read-only 'list' or 'describe' command."
    bad_tok = next((t for t in rest[1:-1] if not _GCLOUD_GROUP_RE.match(t) or _is_gcloud_mutating_token(t)), None)
    return (False, f"Mutating or invalid gcloud group token '{bad_tok}' in '{decl}'.") if bad_tok else (True, "OK")


def validate_tool_declaration(decl: str, *, is_community: bool = False, skill_path: Optional[str] = None) -> Tuple[bool, str]:
    """Validate a single flat ``allowed-tools`` declaration against the read-only allowlist."""
    tokens, has_wildcard, err = _parse_flat_bash_declaration(decl)
    if err or tokens is None:
        return False, err or f"Invalid declaration '{decl}'."
    head, sub = tokens[0], tuple(tokens[1:])
    if head in _GCLUSTER_BINS:
        if len(sub) == 1 and sub[0] in _GCLUSTER_EXACT_ONLY_SUBS:
            return (False, f"'{head} {sub[0]}' requires an exact declaration without ':*' in '{decl}'.") if has_wildcard else (True, "OK")
        return (True, "OK") if sub in _GCLUSTER_RO_PREFIXES else (False, f"Unpermitted gcluster/ghpc command in '{decl}'.")
    if head == "kubectl":
        if (len(tokens) == 2 and tokens[1] in _KUBECTL_RO_SINGLE_SUBS) or (len(tokens) == 3 and (tokens[1], tokens[2]) in _KUBECTL_RO_TWO_SUBS):
            return True, "OK"
        if len(tokens) >= 2 and tokens[1] in ("get", "describe", "wait"):
            bad_arg = next((a for a in tokens[2:] if "secret" in a.lower() or a.lower() == "all"), None)
            if bad_arg is not None:
                return False, f"Secret or wildcard 'all' target '{bad_arg}' is not permitted in '{decl}'."
            if len(tokens) == 2:
                return (False, f"Community skills must specify a concrete non-secret resource kind for 'kubectl {tokens[1]}' (got '{decl}').") if is_community else (True, "OK")
            return (True, "OK") if len(tokens) == 3 and _KUBECTL_KIND_RE.match(tokens[2]) else (False, f"Invalid kubectl resource target in '{decl}'.")
        return False, f"Unpermitted kubectl command in '{decl}'."
    if head == "gcloud":
        return _validate_gcloud_tokens(tokens, decl)
    if head in _SIMPLE_RO_SUBS:
        allowed, err_prefix = _SIMPLE_RO_SUBS[head]
        return (True, "OK") if len(tokens) == 2 and tokens[1] in allowed else (False, f"{err_prefix} (got '{decl}').")
    if head in _SLURM_RO_SINGLE_BINS:
        return (True, "OK") if len(tokens) == 1 else (False, f"Unexpected arguments after '{head}' in '{decl}'.")
    if head == "make":
        if is_community:
            return False, f"'make' is not permitted in community skill allowed-tools ('{decl}')."
        return (True, "OK") if not has_wildcard and tokens in (["make"], ["make", "gcluster"]) else (False, f"Only exact zero-wildcard 'Bash(make)' or 'Bash(make gcluster)' is permitted for core skills (got '{decl}').")
    if head in ("python3", "bash"):
        return (False, f"Interpreter '{head}' is not permitted in community skill allowed-tools ('{decl}').") if is_community else _validate_core_helper_script(tokens, skill_path, decl)
    return False, f"Command '{decl}' is not on the read-only allowed-tools allowlist."


def check_non_skippable_tool_violation(decl: str) -> Tuple[bool, str]:
    """Return (False, reason) if ``decl`` violates the non-skippable safety floor, else (True, 'OK')."""
    tokens, has_wildcard, err = _parse_flat_bash_declaration(decl)
    if err or tokens is None:
        return False, f"Non-skippable safety violation: {err or 'malformed declaration'}"
    if has_wildcard and len(tokens) == 1:
        return False, f"Non-skippable safety violation: overly broad 1-token wildcard '{decl}' cannot be skipped."
    head = tokens[0]
    if head in _NON_SKIPPABLE_DESTRUCTIVE_BINS or head.startswith("mkfs"):
        return False, f"Non-skippable safety violation: destructive command '{head}' in '{decl}'."
    if head in _NON_SKIPPABLE_ESCAPE_BINS or _PYTHON_BIN_RE.match(head):
        return False, f"Non-skippable safety violation: shell, interpreter, or network escape '{head}' in '{decl}'."
    if head in _NON_SKIPPABLE_SUB1 and len(tokens) >= 2 and tokens[1] in _NON_SKIPPABLE_SUB1[head][0]:
        return False, f"Non-skippable safety violation: {_NON_SKIPPABLE_SUB1[head][1]} '{tokens[1]}' in '{decl}'."
    if head in _GCLUSTER_BINS and (
        (has_wildcard and tokens[1:] in (["job"], ["job", "config"]))
        or (len(tokens) >= 2 and tokens[1] in ("deploy", "destroy"))
        or (len(tokens) >= 3 and tokens[1] == "job" and tokens[2] in ("submit", "cancel", "inspect", "gke-template-extract"))
        or (len(tokens) >= 4 and tokens[1:3] == ["job", "config"] and tokens[3] in ("set", "unset"))
    ):
        return False, f"Non-skippable safety violation: mutating or live-job gcluster/ghpc command '{decl}'."
    if head == "kubectl":
        if (has_wildcard and len(tokens) == 2 and tokens[1] in ("auth", "config", "rollout")) or (
            len(tokens) >= 2 and tokens[1] == "config" and not (len(tokens) == 3 and tokens[2] in ("current-context", "get-contexts", "get-clusters", "get-users"))
        ) or (
            len(tokens) >= 3 and ((tokens[1] == "auth" and tokens[2] == "reconcile") or (tokens[1] == "rollout" and tokens[2] in ("restart", "undo", "pause", "resume")))
        ) or (len(tokens) >= 2 and tokens[1] in ("get", "describe", "wait") and any("secret" in t.lower() for t in tokens[2:])):
            return False, f"Non-skippable safety violation: mutating or secret-reading kubectl command '{decl}'."
    if head == "gcloud":
        rest, track_err = _strip_gcloud_track(tokens[1:])
        if track_err:
            return False, f"Non-skippable safety violation: duplicate gcloud release track in '{decl}'."
        if (has_wildcard and (len(rest) <= 1 or rest[-1] in _NON_SKIPPABLE_GCLOUD_GROUP_TAILS)) or (rest and (
            rest[0] in _NON_SKIPPABLE_GCLOUD_SERVICES
            or (rest[0] == "auth" and rest != ["auth", "list"])
            or (rest[0] == "config" and not (len(rest) >= 2 and rest[1] in ("list", "get", "get-value")))
            or (rest[0] in ("projects", "organizations", "folders") and not (len(rest) <= 5 and rest[-1] in ("list", "describe") and not any(_is_gcloud_mutating_token(t) for t in rest[1:-1])))
            or (len(rest) >= 2 and rest[0] == "storage" and rest[1] in ("rm", "cat", "cp", "mv", "rsync", "restore", "hmac"))
            or (rest[0] == "iam" and (any(_is_gcloud_mutating_token(t) for t in rest[1:]) or not (rest[-1] == "describe" or rest[-1].startswith("list"))))
            or any(t in _NON_SKIPPABLE_GCLOUD_VERBS or t in _NON_SKIPPABLE_GCLOUD_SENSITIVE or t.startswith(("print-", "sign-")) for t in rest)
        )):
            return False, f"Non-skippable safety violation: sensitive, destructive, or escape gcloud command '{decl}'."
    if head == "xpk" and ((has_wildcard and tokens[1:] == ["cluster"]) or (len(tokens) >= 3 and tokens[1] == "cluster" and tokens[2] in ("delete", "destroy"))):
        return False, f"Non-skippable safety violation: destructive xpk cluster command '{decl}'."
    return True, "OK"


def _is_kubectl_secret_resource_spec(spec: str) -> bool:
    return any(p.strip().lower().split("/", 1)[0].split(".", 1)[0] in ("secret", "secrets") for p in spec.split(","))


def _classify_gcloud(argv: List[str]) -> Tuple[str, str]:
    help_flag = ver_flag = skip = seen_ro = False
    pos: List[str] = []
    for a in argv:
        if skip:
            skip = False
        elif a == "--":
            break
        elif not a:
            continue
        elif a in ("--help", "-h", "-v", "--version"):
            help_flag, ver_flag = help_flag or a in ("--help", "-h"), ver_flag or a in ("-v", "--version")
        elif a in _GCLOUD_VALUE_FLAGS:
            skip = True
        elif a in _GCLOUD_BOOL_FLAGS or (a.startswith("--") and "=" in a):
            continue
        elif a.startswith("-"):
            if not seen_ro:
                pos.append("__blocked_opt__")
        else:
            pos.append(a)
            p_s, _ = _strip_gcloud_track(pos)
            if p_s and (
                (len(p_s) >= 2 and a in ("list", "describe"))
                or p_s in (["version"], ["info"], ["help"], ["auth", "list"], ["storage", "ls"], ["logging", "read"])
                or (len(p_s) == 2 and p_s[0] == "config" and p_s[1] in ("list", "get", "get-value"))
            ):
                seen_ro = True
    pos_s, track_err = _strip_gcloud_track(pos)
    if track_err or pos_s is None:
        return "block", track_err or "duplicate release track"
    pos, n = pos_s, len(pos_s)
    f = pos[0] if n >= 1 else ""
    if not argv:
        return "offline_stub", ""
    if help_flag:
        return ("block", "unpermitted gcloud help invocation") if ("__blocked_opt__" in pos or (f in _GCLOUD_BLOCKED_SERVICES and any(_is_gcloud_mutating_token(t) for t in pos[1:]))) else ("offline_stub", "")
    if ver_flag and n == 0:
        return "version_stub", ""
    if not pos or "__blocked_opt__" in pos:
        return "block", "unpermitted gcloud command"
    special = _classify_gcloud_special(pos, runtime=True)
    if special is not None:
        return special
    if n >= 2 and (f in _GCLOUD_TOP_LEVEL_VERB_SERVICES or not _is_gcloud_mutating_token(f)):
        for i in range(1, n):
            if _is_gcloud_mutating_token(pos[i]):
                return "block", f"mutating verb '{pos[i]}'"
            if pos[i] in ("list", "describe"):
                if pos[i] == "list" and any(_is_gcloud_mutating_token(t) for t in pos[i + 1 :]):
                    return "block", "mutating token after 'list'"
                return "offline_stub", ""
    return "block", "unpermitted gcloud command"


def _classify_kubectl(argv: List[str]) -> Tuple[str, str]:
    help_flag = bad_help = raw_flag = skip = after_dd = False
    pos: List[str] = []

    def _poison() -> None:
        nonlocal bad_help
        if not pos or (len(pos) == 1 and pos[0] in ("auth", "rollout", "config")):
            pos.append("__blocked_opt__")
        else:
            bad_help = True

    for a in argv:
        if after_dd:
            if a:
                pos.append(a)
        elif skip:
            skip = False
        elif not a:
            continue
        elif a == "--":
            if not pos or pos[0] not in ("get", "describe", "wait"):
                break
            after_dd = True
        elif a in ("--help", "-h"):
            help_flag = True
        elif a == "--raw" or a.startswith("--raw="):
            if not (pos and pos[0] == "config" and a.lower() in ("--raw=false", "--raw=0")):
                raw_flag = True
                _poison()
        elif a in _KUBECTL_PASSTHROUGH_FLAGS or (a.startswith("--") and "=" in a) or (len(a) > 2 and a[:2] in ("-n", "-s", "-v")):
            continue
        elif a in _KUBECTL_VALUE_FLAGS:
            skip = True
        elif a.startswith("-"):
            _poison()
        else:
            pos.append(a)

    sub1, sub2, extra = (pos[0] if pos else ""), (pos[1] if len(pos) >= 2 else ""), pos[2:]
    if not argv or (help_flag and not bad_help and "__blocked_opt__" not in (sub1, sub2)):
        return "offline_stub", ""
    if raw_flag:
        return "block", "kubectl --raw blocked"
    if sub1 in ("get", "describe", "wait"):
        bad_sec = (sub2 and _is_kubectl_secret_resource_spec(sub2)) or any(("/" in p or bad_help) and _is_kubectl_secret_resource_spec(p) for p in extra)
        return ("block", "kubectl secret access blocked") if bad_sec else ("offline_stub", "")
    if sub1 == "cluster-info" and sub2:
        return "block", "kubectl cluster-info subcommand blocked"
    if sub1 in _KUBECTL_RO_SINGLE_SUBS or sub1 == "help" or (sub1, sub2) in _KUBECTL_RO_TWO_SUBS or (sub1, sub2) == ("config", "view"):
        return "offline_stub", ""
    return "block", "unpermitted kubectl command"


def _classify_gsutil(argv: List[str]) -> Tuple[str, str]:
    help_flag = ver_flag = skip = False
    sub = ""
    for a in argv:
        if skip or a == "--":
            if not skip:
                break
            skip = False
        elif not a:
            continue
        elif a in ("--help", "-?", "-v", "--version"):
            help_flag, ver_flag = help_flag or (not sub and a in ("--help", "-?")), ver_flag or (not sub and a in ("-v", "--version"))
        elif a in _GSUTIL_VALUE_FLAGS:
            skip = not sub
        elif a in _GSUTIL_PASSTHROUGH_FLAGS or (a.startswith("--") and "=" in a):
            continue
        elif not sub:
            sub = "__blocked_opt__" if a.startswith("-") else a
    if not argv or (help_flag and not sub):
        return "offline_stub", ""
    return ("version_stub", "") if (ver_flag and not sub) or sub == "version" else (("offline_stub", "") if sub in _GSUTIL_RO_SUBS else ("block", "unpermitted gsutil command"))


def _classify_gcluster(argv: List[str]) -> Tuple[str, str]:
    help_flag = bad_help = ver_flag = skip = False
    pos: List[str] = []

    def _poison(depth0: bool = True, allow_skip_prereqs: bool = False, mark_bad: bool = False) -> None:
        nonlocal bad_help
        if depth0 and not pos:
            pos.append("__blocked_opt__")
        elif (len(pos) == 1 and (pos[0] == "cluster" or (pos[0] == "job" and not allow_skip_prereqs))) or (
            len(pos) == 2 and pos[:2] == ["job", "config"] and not allow_skip_prereqs
        ):
            pos.append("__blocked_opt__")
        elif mark_bad:
            bad_help = True

    for a in argv:
        if skip or a == "--":
            if not skip:
                break
            skip = False
        elif not a:
            continue
        elif a in ("--help", "-h"):
            help_flag = True
        elif a in ("-v", "--version"):
            ver_flag = True
            _poison(depth0=False)
        elif a in _GCLUSTER_ROOT_SAFE_BOOL_FLAGS or (a.startswith("--") and "=" in a) or (len(a) >= 3 and a[0] == "-" and a[1] in "clp" and a[2] == "="):
            continue
        elif a in _GCLUSTER_BOOL_FLAGS:
            _poison(allow_skip_prereqs=(a == "--skip-prereqs"))
        elif a == "-f":
            skip = pos[:2] != ["job", "logs"]
        elif a in _GCLUSTER_VALUE_FLAGS:
            skip = True
        elif a.startswith("-"):
            _poison(mark_bad=True)
        elif len(pos) < 3:
            pos.append(a)

    sub1, sub2, sub3 = (pos + ["", "", ""])[:3]
    if not argv:
        return "allow", ""
    if help_flag and not bad_help and "__blocked_opt__" not in (sub1, sub2, sub3):
        return ("block", "invalid whitespace in subcommand") if any(any(c in s for c in "\t\r\n") for s in pos) else ("help_exec", "\t".join(pos))
    if ver_flag and not sub1:
        return "allow", ""
    if sub1 in ("explain", "expand", "create"):
        return "allow", "tf_guard"
    if sub1 in ("help", "version", "completion") or (sub1 == "cluster" and sub2 in ("", "help")) or (
        sub1 == "job" and (sub2 in ("", "help") or (sub2 == "config" and sub3 == "show"))
    ):
        return "allow", ""
    if (sub1 == "cluster" and sub2 in ("describe", "info", "list", "volume")) or (sub1 == "job" and sub2 in ("list", "logs")):
        return "offline_stub", ""
    return "block", f"mutating gcluster subcommand '{sub1}'" if sub1 in ("deploy", "destroy") else "unpermitted gcluster command"


_SHIM_CLASSIFIERS: Dict[str, Callable[[List[str]], Tuple[str, str]]] = {
    "gcloud": _classify_gcloud, "kubectl": _classify_kubectl, "gsutil": _classify_gsutil,
    "gcluster": _classify_gcluster, "ghpc": _classify_gcluster,
}


def classify_shim_argv(binary: str, argv: List[str]) -> Tuple[str, str]:
    """Classify a live shim invocation into (action, detail) for Bash wrappers."""
    fn = _SHIM_CLASSIFIERS.get(os.path.basename((binary or "").strip()))
    return fn(argv) if fn else ("block", f"unsupported shim binary '{binary}'")


def _main(argv: List[str]) -> int:
    if len(argv) < 3 or argv[0] != "--shim":
        sys.stderr.write("Usage: command_safety.py --shim <binary> -- <argv...>\n")
        return 2
    action, detail = classify_shim_argv(argv[1], argv[3:] if argv[2] == "--" else argv[2:])
    if action == "block":
        return 1
    sys.stdout.write(f"{action}\t{detail}\n" if detail else f"{action}\n")
    return 0


if __name__ == "__main__":
    sys.exit(_main(sys.argv[1:]))
