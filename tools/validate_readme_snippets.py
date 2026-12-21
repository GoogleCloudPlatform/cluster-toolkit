#!/usr/bin/env python3
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Validates module README YAML snippets, relative Markdown links, and anchors."""

import glob
import os
import posixpath
import re
import subprocess
import sys
import textwrap
import urllib.parse
import yaml

REPO_ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
TF_DOCS_MARKER = "<!-- BEGINNING OF PRE-COMMIT-TERRAFORM DOCS HOOK -->"
REMOTE_SOURCE_PREFIXES = (
    "github.com/",
    "git::",
    "git@",
    "gcs::",
    "http://",
    "https://",
    "registry.terraform.io/",
)


def _get_non_ignored_repo_files() -> set[str] | None:
    """Returns absolute paths of all tracked and non-gitignored files in REPO_ROOT, or None if git is unavailable."""
    try:
        res = subprocess.run(
            ["git", "-C", REPO_ROOT, "ls-files", "-z", "--cached", "--others", "--exclude-standard"],
            capture_output=True,
            text=True,
            encoding="utf-8",
            errors="surrogateescape",
            check=True,
        )
        return {
            os.path.normpath(os.path.join(REPO_ROOT, rel))
            for rel in res.stdout.split("\0")
            if rel
        }
    except Exception:
        return None


def _get_non_ignored_repo_dirs(non_ignored: set[str] | None) -> set[str] | None:
    """Returns absolute paths of all directories containing non-ignored repo files."""
    if non_ignored is None:
        return None
    dirs: set[str] = {REPO_ROOT}
    for fpath in non_ignored:
        cur = os.path.dirname(fpath)
        while cur and cur not in dirs and cur.startswith(REPO_ROOT):
            dirs.add(cur)
            parent = os.path.dirname(cur)
            if parent == cur:
                break
            cur = parent
    return dirs


def _is_checked_repo_file(abs_path: str, non_ignored: set[str] | None) -> bool:
    """Returns True if `abs_path` is an existing file that is not excluded by .gitignore."""
    norm = os.path.normpath(abs_path)
    if not os.path.isfile(norm) or "node_modules" in norm:
        return False
    if non_ignored is not None and norm not in non_ignored:
        return False
    return True


def _is_checked_repo_path(
    abs_path: str,
    non_ignored: set[str] | None,
    non_ignored_dirs: set[str] | None = None,
) -> bool:
    """Returns True if `abs_path` is a non-ignored repo file or a directory containing non-ignored repo files."""
    norm = os.path.normpath(abs_path)
    if not os.path.exists(norm) or "node_modules" in norm:
        return False
    if os.path.isfile(norm):
        return _is_checked_repo_file(norm, non_ignored)
    if os.path.isdir(norm):
        if non_ignored is None:
            return True
        if non_ignored_dirs is None:
            non_ignored_dirs = _get_non_ignored_repo_dirs(non_ignored)
        return non_ignored_dirs is None or norm in non_ignored_dirs
    return False


def _find_markdown_files_under(
    rel_folders: tuple[str, ...], non_ignored: set[str] | None
) -> list[str]:
    """Returns sorted absolute paths of non-ignored .md files under `rel_folders` without walking gitignored trees."""
    if non_ignored is not None:
        prefixes = tuple(
            os.path.normpath(os.path.join(REPO_ROOT, folder)) + os.sep for folder in rel_folders
        )
        return sorted(
            p
            for p in non_ignored
            if p.endswith(".md") and p.startswith(prefixes) and _is_checked_repo_file(p, non_ignored)
        )
    matched: set[str] = set()
    for folder in rel_folders:
        matched.update(
            glob.glob(
                os.path.join(REPO_ROOT, os.path.normpath(folder), "**", "*.md"), recursive=True
            )
        )
    return sorted(p for p in matched if _is_checked_repo_file(p, non_ignored))


def _hcl_block_body(content: str, start: int) -> str:
    """Returns the body of the HCL block whose opening brace ends at index `start`."""
    depth, i, n = 1, start, len(content)
    while depth and i < n:
        ch = content[i]
        if ch == "#":
            i = content.find("\n", i + 1)
            if i == -1:
                break
        elif ch == "/" and i + 1 < n and content[i + 1] == "/":
            i = content.find("\n", i + 2)
            if i == -1:
                break
        elif ch == "/" and i + 1 < n and content[i + 1] == "*":
            end_comment = content.find("*/", i + 2)
            if end_comment == -1:
                break
            i = end_comment + 1
        elif ch == '"':
            i += 1
            while i < n:
                if content[i] == "\\":
                    i += 2
                    continue
                if content[i] == '"':
                    break
                i += 1
        elif ch == "{":
            depth += 1
        elif ch == "}":
            depth -= 1
        i += 1
    return content[start:i]


def _strip_hcl_comments(content: str) -> str:
    """Strips HCL comments (#, //, /* ... */) outside double-quoted strings."""
    out: list[str] = []
    i, n = 0, len(content)
    while i < n:
        ch = content[i]
        if ch == "#" or (ch == "/" and i + 1 < n and content[i + 1] == "/"):
            nl = content.find("\n", i + 1)
            if nl == -1:
                break
            out.append("\n")
            i = nl + 1
        elif ch == "/" and i + 1 < n and content[i + 1] == "*":
            end_comment = content.find("*/", i + 2)
            if end_comment == -1:
                break
            out.append(" ")
            i = end_comment + 2
        elif ch == '"':
            out.append(ch)
            i += 1
            while i < n:
                out.append(content[i])
                if content[i] == "\\":
                    if i + 1 < n:
                        out.append(content[i + 1])
                    i += 2
                    continue
                if content[i] == '"':
                    i += 1
                    break
                i += 1
        else:
            out.append(ch)
            i += 1
    return "".join(out)


def get_tf_vars_and_outputs(
    mod_dir: str, non_ignored: set[str] | None = None
) -> tuple[set[str], set[str], set[str]]:
    """Extracts active variables, deprecated variables, and outputs from a module directory.

    In Cluster Toolkit modules, deprecated tombstone variables are kept in variables.tf with a
    `validation { condition = var.<name> == null }` (or `length(var.<name>) == 0`) block.
    """
    inputs: set[str] = set()
    deprecated_inputs: set[str] = set()
    outputs: set[str] = set()
    patterns = [
        os.path.join(mod_dir, "*.tf"),
        os.path.join(mod_dir, "*.pkr.hcl"),
    ]
    for pattern in patterns:
        for tf_file in glob.glob(pattern):
            if not _is_checked_repo_file(tf_file, non_ignored):
                continue
            try:
                with open(tf_file, encoding="utf-8") as f:
                    content = _strip_hcl_comments(f.read())
            except OSError:
                continue
            for m in re.finditer(r'variable\s+"([^"]+)"\s*\{', content):
                name = re.escape(m.group(1))
                body = _hcl_block_body(content, m.end())
                if re.search(
                    rf"condition\s*=\s*(?:var\.{name}\s*==\s*null|length\(var\.{name}\)\s*==\s*0)\s*$",
                    body,
                    re.MULTILINE,
                ):
                    deprecated_inputs.add(m.group(1))
                else:
                    inputs.add(m.group(1))
            for m in re.finditer(r'output\s+"([^"]+)"', content):
                outputs.add(m.group(1))
    return inputs, deprecated_inputs, outputs


def is_remote_source(src: str) -> bool:
    """Returns True if module source refers to a remote Git or Terraform Registry URL."""
    return src.startswith(REMOTE_SOURCE_PREFIXES)


def extract_modules_from_yaml(data: object) -> list[dict]:
    """Extracts module dictionaries from parsed YAML data."""
    mods: list[dict] = []
    if isinstance(data, list):
        for item in data:
            if isinstance(item, dict):
                if "source" in item and "id" in item:
                    mods.append(item)
                if isinstance(item.get("modules"), list):
                    for sub in item["modules"]:
                        if isinstance(sub, dict) and "source" in sub and "id" in sub:
                            mods.append(sub)
    elif isinstance(data, dict):
        if "source" in data and "id" in data:
            mods.append(data)
        for grp in data.get("deployment_groups") or []:
            if isinstance(grp, dict):
                for item in grp.get("modules") or []:
                    if isinstance(item, dict) and "source" in item and "id" in item:
                        mods.append(item)
        if isinstance(data.get("modules"), list):
            for item in data["modules"]:
                if isinstance(item, dict) and "source" in item and "id" in item:
                    mods.append(item)
    return mods


NESTED_OBJECT_KEYS: dict[tuple[str, str], set[str]] = {
    ("modules/scheduler/gke-cluster", "cluster_autoscaling"): {
        "autoprovisioning_auto_repair",
        "autoprovisioning_auto_upgrade",
        "autoprovisioning_cpu_max",
        "autoprovisioning_disk_size_gb",
        "autoprovisioning_disk_type",
        "autoprovisioning_memory_max",
        "limits",
        "oauth_scopes",
        "service_account_email",
    },
    ("modules/scheduler/gke-cluster", "cluster_autoscaling.limits"): {
        "autoprovisioning_machine_type",
        "autoprovisioning_max_count",
        "autoprovisioning_resource_type",
    },
    ("modules/management/kubectl-apply", "kueue"): {
        "accelerator_topology_mode",
        "config_path",
        "config_template_vars",
        "controller_cpu",
        "controller_memory",
        "controller_replicas",
        "enable_dynamic_slicing_for_tpus",
        "enable_pathways_for_tpus",
        "helm_values_path",
        "helm_values_template_vars",
        "install",
        "machine_type",
        "slice_controller_cpu_limit",
        "slice_controller_cpu_request",
        "slice_controller_memory_limit",
        "slice_controller_memory_request",
        "version",
        "wait_for_pods_ready",
    },
    ("modules/management/kubectl-apply", "kueue.wait_for_pods_ready"): {
        "block_admission",
        "recovery_timeout",
        "timeout",
    },
    ("modules/management/kubectl-apply", "jobset"): {
        "controller_cpu",
        "controller_memory",
        "install",
        "version",
    },
    ("modules/management/kubectl-apply", "cert_manager"): {
        "install",
        "version",
    },
    ("modules/management/kubectl-apply", "gpu_operator"): {
        "install",
        "version",
    },
    ("modules/management/kubectl-apply", "nvidia_dra_driver"): {
        "accelerator_type",
        "install",
        "tolerations",
        "version",
    },
    ("modules/management/kubectl-apply", "nvidia_dra_driver.tolerations"): {
        "effect",
        "key",
        "operator",
        "value",
    },
    ("modules/management/kubectl-apply", "gib"): {
        "install",
        "path",
        "template_vars",
    },
    ("modules/management/kubectl-apply", "gib.template_vars"): {
        "accelerator_count",
        "image",
        "max_unavailable",
        "node_affinity",
        "version",
    },
    ("modules/management/kubectl-apply", "asapd_lite"): {
        "config_path",
        "config_template_vars",
        "install",
    },
    ("modules/management/kubectl-apply", "checkpoint_configuration"): {
        "cloud_storage_bucket_name",
        "gcs_fuse_mount_options",
        "in_memory_volume_size",
        "name",
        "node_selector",
        "tolerations",
    },
    ("modules/management/kubectl-apply", "checkpoint_configuration.tolerations"): {
        "effect",
        "key",
        "operator",
        "value",
    },
}
REQUIRED_MODULE_SETTINGS: dict[str, set[str]] = {
    "community/modules/security/kms-key": {"deletion_policy", "key_name", "location"},
}
ILLUSTRATIVE_SOURCES = (
    "None",
    "modules/role/module-name",
    "path/to/module/",
    "<",
)


def _strip_yaml_elision_lines(block: str) -> str:
    """Strips blockquote prefixes and common indentation from a YAML snippet."""
    lines = block.splitlines()
    if lines and all(
        not line.strip() or line.lstrip().startswith(">") for line in lines
    ):
        lines = [re.sub(r"^\s*>\s?", "", line) for line in lines]
    # Dedent instead of rewriting indented '---' lines: a list-item fence's separator lands at
    # column 0, while '---' nested inside a block scalar keeps its indentation and stays content.
    return textwrap.dedent("\n".join(lines))


def validate_yaml_block(
    block: str,
    rel_path: str,
    tf_cache: dict[str, tuple[set[str], set[str], set[str]]],
    require_defined_refs: bool = False,
    non_ignored: set[str] | None = None,
) -> list[str]:
    """Validates a YAML block containing Cluster Toolkit module definitions."""
    errors: list[str] = []
    cleaned_block = _strip_yaml_elision_lines(block)
    try:
        if re.search(r"(?m)^\s*\.\.\.(?:\s+#.*|\s*)$", cleaned_block):
            raise ValueError("bare '...' ellipsis line")
        docs = list(yaml.safe_load_all(cleaned_block))
    except (yaml.YAMLError, ValueError) as exc:
        first_line = str(exc).splitlines()[0]
        hint = (
            " (use '# ...' for elided lines)"
            if re.search(r"(?m)^\s*\.\.\.(?:\s+#.*|\s*)$", cleaned_block)
            else ""
        )
        errors.append(f"{rel_path}: invalid YAML syntax in snippet: {first_line}{hint}")
        return errors

    mods: list[dict] = []
    global_vars: set[str] = set()
    for doc in docs:
        mods.extend(extract_modules_from_yaml(doc))
        if isinstance(doc, dict) and isinstance(doc.get("vars"), dict):
            global_vars.update(doc["vars"])

    mod_by_id: dict[str, str] = {}
    for mod in mods:
        mid = str(mod.get("id", ""))
        raw_src = str(mod.get("source", "")).strip()
        if (
            not raw_src
            or is_remote_source(raw_src)
            or raw_src.startswith(ILLUSTRATIVE_SOURCES)
        ):
            continue
        norm_src = raw_src.lstrip("./")
        abs_src = os.path.join(REPO_ROOT, norm_src)
        hcl_files = [
            f
            for f in (
                glob.glob(os.path.join(abs_src, "*.tf"))
                + glob.glob(os.path.join(abs_src, "*.pkr.hcl"))
            )
            if _is_checked_repo_file(f, non_ignored)
        ]
        has_hcl = os.path.isdir(abs_src) and bool(hcl_files)
        if not has_hcl:
            errors.append(
                f"{rel_path}: module '{mid}' references non-existent source '{raw_src}'"
            )
            continue
        mod_by_id[mid] = norm_src

        if norm_src not in tf_cache:
            tf_cache[norm_src] = get_tf_vars_and_outputs(abs_src, non_ignored)
        inputs, deprecated_inputs, mod_outputs = tf_cache[norm_src]

        settings = mod.get("settings")
        if isinstance(settings, dict):
            for key, val in settings.items():
                if key in deprecated_inputs:
                    errors.append(
                        f"{rel_path}: module '{mid}' ({norm_src}) setting '{key}' "
                        "is deprecated in variables.tf"
                    )
                elif key not in inputs:
                    errors.append(
                        f"{rel_path}: module '{mid}' ({norm_src}) setting '{key}' "
                        "does not exist in variables.tf"
                    )
                elif (norm_src, key) in NESTED_OBJECT_KEYS and isinstance(val, dict):
                    allowed_subkeys = NESTED_OBJECT_KEYS[(norm_src, key)]
                    for subkey, subval in val.items():
                        if subkey not in allowed_subkeys:
                            errors.append(
                                f"{rel_path}: module '{mid}' ({norm_src}) setting "
                                f"'{key}.{subkey}' does not exist in variables.tf"
                            )
                        elif (norm_src, f"{key}.{subkey}") in NESTED_OBJECT_KEYS:
                            leaf_allowed = NESTED_OBJECT_KEYS[(norm_src, f"{key}.{subkey}")]
                            items = subval if isinstance(subval, list) else [subval]
                            for item in items:
                                if isinstance(item, dict):
                                    for leaf_key in item:
                                        if leaf_key not in leaf_allowed:
                                            errors.append(
                                                f"{rel_path}: module '{mid}' ({norm_src}) setting "
                                                f"'{key}.{subkey}.{leaf_key}' does not exist in variables.tf"
                                            )
        if norm_src in REQUIRED_MODULE_SETTINGS:
            present_keys = set(settings.keys()) if isinstance(settings, dict) else set()
            # gcluster auto-wires unset module inputs from same-named deployment vars.
            for req_key in sorted(REQUIRED_MODULE_SETTINGS[norm_src] - present_keys - global_vars):
                errors.append(
                    f"{rel_path}: module '{mid}' ({norm_src}) is missing required "
                    f"setting '{req_key}'"
                )

        declared_outputs = mod.get("outputs")
        if isinstance(declared_outputs, list):
            for out_item in declared_outputs:
                out_name = (
                    out_item.get("name")
                    if isinstance(out_item, dict)
                    else out_item
                )
                if isinstance(out_name, str) and out_name not in mod_outputs:
                    errors.append(
                        f"{rel_path}: module '{mid}' ({norm_src}) output '{out_name}' "
                        "does not exist in outputs.tf"
                    )

    for ref in re.finditer(
        r"(?:\$\(([a-zA-Z0-9_-]+)\.([a-zA-Z0-9_-]+)\)|\(\(module\.([a-zA-Z0-9_-]+)\.([a-zA-Z0-9_-]+))",
        block,
    ):
        ref_id = ref.group(1) or ref.group(3)
        ref_out = ref.group(2) or ref.group(4)
        if ref_id == "vars":
            continue
        ref_src = mod_by_id.get(ref_id)
        if require_defined_refs and not ref_src:
            errors.append(
                f"{rel_path}: references undeclared module '{ref_id}.{ref_out}'"
            )
            continue
        if ref_src and ref_src in tf_cache:
            _, _, ref_outputs = tf_cache[ref_src]
            if ref_out not in ref_outputs:
                errors.append(
                    f"{rel_path}: snippet references non-existent output "
                    f"'{ref_id}.{ref_out}' ({ref_src})"
                )

    for mod in mods:
        mid = str(mod.get("id", ""))
        raw_src = str(mod.get("source", "")).strip()
        if not raw_src or is_remote_source(raw_src):
            continue
        norm_src = raw_src.lstrip("./")
        if norm_src not in tf_cache:
            continue
        inputs, _, _ = tf_cache[norm_src]

        use_list = mod.get("use")
        if not use_list:
            continue
        if not isinstance(use_list, list):
            errors.append(f"{rel_path}: module '{mid}' has non-list 'use' field")
            continue

        for used_id in use_list:
            if not isinstance(used_id, str):
                errors.append(
                    f"{rel_path}: module '{mid}' has invalid non-string entry in 'use': {used_id}"
                )
                continue
            used_src = mod_by_id.get(used_id)
            if require_defined_refs and not used_src:
                errors.append(
                    f"{rel_path}: module '{mid}' lists undeclared module '{used_id}' in 'use'"
                )
                continue
            if not used_src or used_src not in tf_cache:
                continue
            _, _, used_outputs = tf_cache[used_src]
            shared = (inputs & used_outputs) - {"labels"}
            if not shared:
                errors.append(
                    f"{rel_path}: module '{mid}' ({norm_src}) lists '{used_id}' "
                    f"({used_src}) in 'use', but no output from '{used_id}' matches an input of '{mid}'"
                )

    return errors


def validate_module_readme_snippets(non_ignored: set[str] | None = None) -> list[str]:
    """Validates YAML snippets in module/blueprint READMEs, docs/**/*.md, skills/**/*.md, community/skills/**/*.md, and os_compatibility_tests."""
    errors: list[str] = []
    if non_ignored is None:
        non_ignored = _get_non_ignored_repo_files()
    readme_paths = sorted(
        {
            p
            for p in (
                glob.glob(os.path.join(REPO_ROOT, "modules", "*", "*", "README.md"))
                + glob.glob(
                    os.path.join(REPO_ROOT, "community", "modules", "*", "*", "README.md")
                )
                + [
                    os.path.join(REPO_ROOT, "README.md"),
                    os.path.join(REPO_ROOT, "cmd", "README.md"),
                ]
            )
            if _is_checked_repo_file(p, non_ignored)
        }
        | set(
            _find_markdown_files_under(
                ("docs", "examples", "community/examples", "community/front-end", "skills", "community/skills"),
                non_ignored,
            )
        )
    )
    tf_cache: dict[str, tuple[set[str], set[str], set[str]]] = {}

    for abs_path in readme_paths:
        rel_path = os.path.relpath(abs_path, REPO_ROOT)
        try:
            with open(abs_path, encoding="utf-8") as f:
                text = f.read()
        except OSError as exc:
            errors.append(f"{rel_path}: failed to read file: {exc}")
            continue

        pre_hook = text.split(TF_DOCS_MARKER)[0]
        _, fenced_blocks, has_unclosed = _parse_markdown_fences(pre_hook)
        if has_unclosed:
            errors.append(f"{rel_path}: unclosed Markdown code fence")
            continue

        for info, block, line_no in fenced_blocks:
            lang = info.strip().lower()
            if lang not in ("yaml", "yml", ""):
                continue
            snippet_loc = f"{rel_path}:{line_no}"
            if "source:" in block and "id:" in block:
                errors.extend(
                    validate_yaml_block(
                        block, snippet_loc, tf_cache, require_defined_refs=False, non_ignored=non_ignored
                    )
                )
            elif lang in ("yaml", "yml"):
                cleaned_block = _strip_yaml_elision_lines(block)
                try:
                    if re.search(r"(?m)^\s*\.\.\.(?:\s+#.*|\s*)$", cleaned_block):
                        raise ValueError("bare '...' ellipsis line")
                    list(yaml.safe_load_all(cleaned_block))
                except (yaml.YAMLError, ValueError) as exc:
                    first_line = str(exc).splitlines()[0]
                    hint = (
                        " (use '# ...' for elided lines)"
                        if re.search(r"(?m)^\s*\.\.\.(?:\s+#.*|\s*)$", cleaned_block)
                        else ""
                    )
                    errors.append(f"{snippet_loc}: invalid YAML syntax in snippet: {first_line}{hint}")

    os_compat_blueprints = [
        p
        for p in sorted(
            glob.glob(
                os.path.join(REPO_ROOT, "tools", "validate_configs", "os_compatibility_tests", "*.yaml")
            )
        )
        if _is_checked_repo_file(p, non_ignored)
    ]
    for abs_path in os_compat_blueprints:
        rel_path = os.path.relpath(abs_path, REPO_ROOT)
        try:
            with open(abs_path, encoding="utf-8") as f:
                text = f.read()
        except OSError as exc:
            errors.append(f"{rel_path}: failed to read file: {exc}")
            continue
        errors.extend(
            validate_yaml_block(
                text, rel_path, tf_cache, require_defined_refs=True, non_ignored=non_ignored
            )
        )

    return errors


def slugify_github(heading: str) -> str:
    """Converts a Markdown heading string into its GitHub anchor slug."""
    h = re.sub(r"\s+#+$", "", heading.strip())
    h = re.sub(r"!\[[^\]]*\](?:\([^\)]*\)|\[[^\]]*\])?", "", h)
    h = re.sub(r"\[([^\]]*)\](?:\([^\)]*\)|\[[^\]]*\])?", r"\1", h)
    h = h.replace("\\_", "_").lower()
    res: list[str] = []
    for ch in h:
        if ch.isalnum() or ch in ("-", "_"):
            res.append(ch)
        elif ch == " ":
            res.append("-")
    return "".join(res)


def get_markdown_anchors(abs_md_path: str) -> set[str]:
    """Returns all valid HTML and heading anchors in a Markdown file."""
    anchors: set[str] = set()
    try:
        with open(abs_md_path, encoding="utf-8") as f:
            text = f.read()
    except OSError:
        return anchors

    prose, _, _ = _parse_markdown_fences(text)
    for m in re.finditer(r'<a\s+(?:name|id)=["\']?([^"\'>\s]+)["\']?', prose, re.IGNORECASE):
        anchors.add(m.group(1).replace("\\_", "_").lower())

    counts: dict[str, int] = {}
    for line in prose.splitlines():
        m = re.match(r"^#{1,6}\s+(.*)$", line)
        if m:
            slug = slugify_github(m.group(1))
            if slug in counts:
                counts[slug] += 1
                anchors.add(f"{slug}-{counts[slug]}")
            else:
                counts[slug] = 0
                anchors.add(slug)
    return anchors


def validate_markdown_links_and_cli(non_ignored: set[str] | None = None) -> list[str]:
    """Validates relative links, heading anchors, Cloud Shell repo paths, and legacy ./ghpc usage."""
    errors: list[str] = []
    if non_ignored is None:
        non_ignored = _get_non_ignored_repo_files()
    non_ignored_dirs = _get_non_ignored_repo_dirs(non_ignored)
    md_files = [
        p
        for p in (
            os.path.join(REPO_ROOT, root_doc)
            for root_doc in ("README.md", "AGENTS.md", "CONTRIBUTING.md", "llms.txt", "llms-full.txt")
        )
        if _is_checked_repo_file(p, non_ignored)
    ] + _find_markdown_files_under(
        ("docs", "examples", "modules", "community", "pkg", "cmd", "tools", "skills"),
        non_ignored,
    )
    anchor_cache: dict[str, set[str]] = {}

    for abs_path in md_files:
        rel_path = os.path.relpath(abs_path, REPO_ROOT)
        try:
            with open(abs_path, encoding="utf-8") as f:
                text = f.read()
        except OSError as exc:
            errors.append(f"{rel_path}: failed to read file: {exc}")
            continue

        # Check for legacy ./ghpc CLI invocations
        if re.search(r"(?:^|\s)\./ghpc\b", text):
            errors.append(f"{rel_path}: contains legacy './ghpc' CLI reference (use './gcluster')")

        no_fences = _strip_fenced_code_blocks(text)
        no_code = _strip_inline_code_keep_link_labels(no_fences)

        ref_defs: set[str] = set()
        targets: list[str] = []
        for m in re.finditer(r"\[(?:!\[[^\]]*\]\([^\)]*\)|[^\]]+)\]\(([^\)\s]+)(?:\s+\"[^\"]*\")?\)", no_code):
            targets.append(m.group(1))
        for m in re.finditer(r"^\s*\[([^\]]+)\]:\s*(\S+)", no_code, flags=re.MULTILINE):
            ref_defs.add(re.sub(r"\s+", " ", m.group(1).strip().lower()))
            targets.append(m.group(2))
        for m in _MD_REF_USE_RE.finditer(no_code):
            ref_label = re.sub(r"\s+", " ", (m.group(2) or m.group(1)).strip().lower())
            if ref_label not in ref_defs:
                errors.append(
                    f"{rel_path}: undefined reference-style link '[{m.group(1)}][{m.group(2)}]'"
                )
        for m in re.finditer(r'<a\s+[^>]*href=["\']([^"\'>\s]+)["\']', no_code, flags=re.IGNORECASE):
            targets.append(m.group(1))

        for target in targets:
            if target.startswith(("http://", "https://")):
                if "shell.cloud.google.com/cloudshell/editor" in target:
                    parsed = urllib.parse.urlparse(target)
                    qs = urllib.parse.parse_qs(parsed.query)
                    repo_url = qs.get("cloudshell_git_repo", [""])[0]
                    if "hpc-toolkit" in repo_url or "cluster-toolkit" in repo_url:
                        for param in ("cloudshell_open_in_editor", "cloudshell_tutorial"):
                            for rel_target in qs.get(param, []):
                                abs_target = os.path.join(REPO_ROOT, rel_target.lstrip("/"))
                                if not _is_checked_repo_path(
                                    abs_target, non_ignored, non_ignored_dirs
                                ):
                                    errors.append(
                                        f"{rel_path}: Cloud Shell link {param}='{rel_target}' "
                                        "points to non-existent file"
                                    )
                continue

            if target.startswith(("mailto:", "<")):
                continue

            if "#" in target:
                file_part, anchor_part = target.split("#", 1)
            else:
                file_part, anchor_part = target, ""

            file_part = file_part.replace("\\_", "_")
            anchor_part = anchor_part.replace("\\_", "_")

            if not file_part:
                abs_target = abs_path
            elif file_part.startswith("/"):
                errors.append(f"{rel_path}: root-relative link '{target}' is not portable; use a path relative to this file")
                continue
            else:
                abs_target = os.path.normpath(os.path.join(os.path.dirname(abs_path), file_part))

            if os.path.commonpath(
                [REPO_ROOT, os.path.abspath(abs_target)]
            ) != REPO_ROOT or not _is_checked_repo_path(
                abs_target, non_ignored, non_ignored_dirs
            ):
                errors.append(f"{rel_path}: broken relative file link '{target}'")
                continue

            if anchor_part and os.path.isfile(abs_target) and abs_target.endswith(".md"):
                if abs_target not in anchor_cache:
                    anchor_cache[abs_target] = get_markdown_anchors(abs_target)
                anchors = anchor_cache[abs_target]
                norm_anchor = anchor_part.lower()
                if norm_anchor not in anchors:
                    target_rel = os.path.relpath(abs_target, REPO_ROOT)
                    errors.append(
                        f"{rel_path}: broken heading anchor '#{anchor_part}' in '{target_rel}'"
                    )

    return errors


_MD_REF_USE_RE = re.compile(r"(?<![!\w\])])\[([^\][\n]+)\]\[([^\][\n]*)\]")
_BQ_PREFIX_RE = re.compile(r"^(?:[ ]*>)*")
_FENCE_LINE_RE = re.compile(r"^((?:[ ]*>)*)([ ]*)(`{3,}|~{3,})(.*)$")
_INLINE_CODE_OR_LINK_LABEL_RE = re.compile(
    r"\[(`+)(?!`)([^\n\]]+?)(?<!`)\1(?!`)\](?=\(|\[|:)"
    r"|(?<!`)(`+)(?!`)([^\n]+?)(?<!`)\3(?!`)"
)


def _strip_inline_code_keep_link_labels(text: str) -> str:
    """Unwraps backticked link labels (`[`name`](...)`) and removes remaining inline code spans in one pass."""
    return _INLINE_CODE_OR_LINK_LABEL_RE.sub(
        lambda m: f"[{m.group(2)}]" if m.group(1) else "",
        text,
    )


def _strip_block_line_prefix(line: str, bq_depth: int, indent: int) -> str:
    """Strips CommonMark blockquote markers and up to `indent` prefix columns without expanding body tabs."""
    if bq_depth == 0 and indent == 0:
        return line
    i = 0
    col = 0
    n = len(line)
    pending_spaces = 0
    for _ in range(bq_depth):
        while i < n and line[i] in (" ", "\t"):
            col += (4 - (col % 4)) if line[i] == "\t" else 1
            i += 1
        if i >= n or line[i] != ">":
            return (" " * pending_spaces) + line[i:]
        pending_spaces = 0
        i += 1
        col += 1
        if i < n and line[i] == " ":
            i += 1
            col += 1
        elif i < n and line[i] == "\t":
            tab_w = 4 - (col % 4)
            i += 1
            col += tab_w
            pending_spaces = tab_w - 1
    rem = indent
    if pending_spaces:
        take = min(rem, pending_spaces)
        pending_spaces -= take
        rem -= take
    while rem > 0 and i < n:
        if line[i] == " ":
            i += 1
            col += 1
            rem -= 1
        elif line[i] == "\t":
            tab_w = 4 - (col % 4)
            i += 1
            col += tab_w
            if tab_w <= rem:
                rem -= tab_w
            else:
                pending_spaces += tab_w - rem
                rem = 0
        else:
            break
    return (" " * pending_spaces) + line[i:]


def _parse_markdown_fences(text: str) -> tuple[str, list[tuple[str, str, int]], bool]:
    """Parses CommonMark fenced code blocks (including tilde, list-indented, and blockquoted fences).

    Returns (prose_without_fences, [(info_string, body, body_start_line)], has_unclosed_fence).
    """
    prose_lines: list[str] = []
    blocks: list[tuple[str, str, int]] = []
    fence_marker = ""
    fence_bq = 0
    fence_indent = 0
    fence_info = ""
    fence_body_start = 0
    block_lines: list[str] = []

    for idx, line in enumerate(text.splitlines()):
        expanded = line.expandtabs(4)
        bq_m = _BQ_PREFIX_RE.match(expanded)
        line_bq = bq_m.group(0).count(">") if bq_m else 0

        if fence_marker and line_bq < fence_bq:
            blocks.append((fence_info, "\n".join(block_lines), fence_body_start))
            fence_marker = ""
            fence_bq = 0
            fence_indent = 0
            block_lines = []

        m_fence = _FENCE_LINE_RE.match(expanded)
        if m_fence:
            bq_prefix, indent_str, marker, rest = m_fence.groups()
            bq_depth = bq_prefix.count(">")
            # A single optional space after the final '>' belongs to the CommonMark blockquote marker.
            indent_len = max(0, len(indent_str) - (1 if bq_depth > 0 else 0))
            if not fence_marker:
                if marker[0] == "`" and "`" in rest:
                    prose_lines.append(line)
                    continue
                fence_marker = marker
                fence_bq = bq_depth
                fence_indent = indent_len
                fence_info = rest.strip()
                fence_body_start = idx + 2
                block_lines = []
                continue
            # Allow up to 3 extra spaces relative to the opening fence so indented examples inside
            # an outer fence do not close it prematurely while list-indented closing fences still match.
            if (
                line_bq == fence_bq
                and marker[0] == fence_marker[0]
                and len(marker) >= len(fence_marker)
                and not rest.strip()
                and indent_len <= fence_indent + 3
            ):
                blocks.append((fence_info, "\n".join(block_lines), fence_body_start))
                fence_marker = ""
                fence_bq = 0
                fence_indent = 0
                block_lines = []
                continue

        if fence_marker:
            block_lines.append(_strip_block_line_prefix(line, fence_bq, fence_indent))
        else:
            prose_lines.append(line)

    return "\n".join(prose_lines), blocks, bool(fence_marker)


def _strip_fenced_code_blocks(text: str) -> str:
    """Removes CommonMark fenced code blocks (backtick or tilde, top-level, indented, or blockquoted)."""
    return _parse_markdown_fences(text)[0]


def validate_community_skills_catalog(non_ignored: set[str] | None = None) -> list[str]:
    """Validates that every community/skills/<name>/SKILL.md is linked in community/skills/README.md."""
    errors: list[str] = []
    if non_ignored is None:
        non_ignored = _get_non_ignored_repo_files()

    comm_dir = os.path.join(REPO_ROOT, "community", "skills")
    if os.path.islink(comm_dir):
        return ["community/skills: symlink directory is not permitted"]
    if not os.path.isdir(comm_dir):
        return errors

    readme_path = os.path.join(comm_dir, "README.md")
    if os.path.islink(readme_path):
        return ["community/skills/README.md: symlink is not permitted"]
    try:
        entries = sorted(os.listdir(comm_dir))
    except OSError as exc:
        return [f"community/skills: failed to list directory: {exc}"]

    skill_names: list[str] = []
    for entry in entries:
        entry_path = os.path.join(comm_dir, entry)
        if os.path.islink(entry_path):
            errors.append(f"community/skills/{entry}: symlink is not permitted")
            continue
        skill_md = os.path.join(entry_path, "SKILL.md")
        if os.path.islink(skill_md):
            errors.append(f"community/skills/{entry}/SKILL.md: symlink is not permitted")
            continue
        if _is_checked_repo_file(skill_md, non_ignored):
            skill_names.append(entry)

    if not _is_checked_repo_file(readme_path, non_ignored):
        errors.append(
            "community/skills/README.md: missing catalog file required when community/skills/ exists"
        )
        return errors

    if not skill_names:
        return errors

    try:
        with open(readme_path, encoding="utf-8") as f:
            text = f.read()
    except (OSError, UnicodeDecodeError) as exc:
        errors.append(f"community/skills/README.md: failed to read file: {exc}")
        return errors

    stripped = _strip_fenced_code_blocks(text)
    stripped = re.sub(r"<!--.*?-->", "", stripped, flags=re.DOTALL)
    stripped = _strip_inline_code_keep_link_labels(stripped)

    ref_targets: dict[str, str] = {}
    for m in re.finditer(r"^ {0,3}\[([^\]]+)\]:\s*(\S+)", stripped, flags=re.MULTILINE):
        label = re.sub(r"\s+", " ", m.group(1).strip().lower())
        ref_targets[label] = m.group(2)

    raw_targets = [
        m.group(1)
        for m in re.finditer(
            r"(?<!!)\[(?:!\[[^\]]*\]\([^\)]*\)|[^\]]+)\]\(([^\)\s]+)(?:\s+[\"'][^\"']*[\"'])?\)",
            stripped,
        )
    ]
    for m in _MD_REF_USE_RE.finditer(stripped):
        label = re.sub(r"\s+", " ", (m.group(2) or m.group(1)).strip().lower())
        if label in ref_targets:
            raw_targets.append(ref_targets[label])

    linked_paths: set[str] = set()
    for target in raw_targets:
        if target.startswith(("http://", "https://", "mailto:", "<")):
            continue
        file_part = target.split("#", 1)[0].replace("\\_", "_")
        if not file_part or file_part.startswith("/"):
            continue
        linked_paths.add(posixpath.normpath(file_part))

    for name in skill_names:
        expected = f"{name}/SKILL.md"
        if expected not in linked_paths:
            errors.append(
                f"community/skills/README.md: missing catalog entry linking '{expected}' "
                f"(add a row for '{name}' to the Community Skills Catalog table)"
            )

    return errors


def main() -> int:
    non_ignored = _get_non_ignored_repo_files()
    snippet_errors = validate_module_readme_snippets(non_ignored)
    link_errors = validate_markdown_links_and_cli(non_ignored)
    catalog_errors = validate_community_skills_catalog(non_ignored)
    all_errors = snippet_errors + link_errors + catalog_errors

    if all_errors:
        print(f"Found {len(all_errors)} documentation validation error(s):", file=sys.stderr)
        for err in all_errors:
            print(f"  - {err}", file=sys.stderr)
        return 1

    print("All module README YAML snippets, relative links, and anchors are valid.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
