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

"""Unit tests for tools/validate_readme_snippets.py."""

import glob
import os
import re
import sys
import tempfile
import unittest
import unittest.mock
import yaml

sys.path.insert(0, os.path.abspath(os.path.join(os.path.dirname(__file__), "..")))
import validate_readme_snippets as vrs


class TestValidateReadmeSnippets(unittest.TestCase):

    def test_hcl_block_body_ignores_braces_in_comments_and_strings(self):
        hcl = (
            'variable "deprecated_var" {\n'
            '  description = "Legacy {brace} and } in string \\"}\\"\n"\n'
            "  # Comment with unmatched }\n"
            "  // Another comment with }\n"
            "  /* Block comment with } and { */\n"
            "  type = any\n"
            "  default = null\n"
            "  validation {\n"
            "    condition = var.deprecated_var == null # inline comment\n"
            '    error_message = "Deprecated"\n'
            "  }\n"
            "}\n"
        )
        with tempfile.TemporaryDirectory() as tmpdir:
            with open(os.path.join(tmpdir, "variables.tf"), "w", encoding="utf-8") as f:
                f.write(hcl)
            inputs, deprecated, _ = vrs.get_tf_vars_and_outputs(tmpdir)
            self.assertEqual(inputs, set())
            self.assertEqual(deprecated, {"deprecated_var"})

    def test_extract_modules_from_yaml_group_list(self):
        snippet = """
- group: cloud-build
  modules:
  - id: cloud-build
    source: community/modules/container/cloud-build
    settings:
      project_id: $(vars.project_id)
"""
        data = yaml.safe_load(snippet)
        mods = vrs.extract_modules_from_yaml(data)
        self.assertEqual(len(mods), 1)
        self.assertEqual(mods[0]["id"], "cloud-build")

    def test_is_remote_source_prefixes(self):
        self.assertTrue(vrs.is_remote_source("git@github.com:org/repo.git"))
        self.assertTrue(vrs.is_remote_source("gcs::https://www.googleapis.com/storage/v1/b/m"))
        self.assertTrue(vrs.is_remote_source("github.com/GoogleCloudPlatform/pb"))
        self.assertFalse(vrs.is_remote_source("modules/network/vpc"))

    def test_is_checked_repo_file_and_path_filter_ignored_targets(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            tracked_dir = os.path.join(tmpdir, "tracked_dir")
            ignored_dir = os.path.join(tmpdir, "ignored_dir")
            os.makedirs(tracked_dir)
            os.makedirs(ignored_dir)
            tracked = os.path.join(tracked_dir, "tracked.md")
            ignored = os.path.join(ignored_dir, "ignored.md")
            for p in (tracked, ignored):
                with open(p, "w", encoding="utf-8") as f:
                    f.write("# test\n")
            non_ignored = {os.path.normpath(tracked)}
            non_ignored_dirs = {os.path.normpath(tmpdir), os.path.normpath(tracked_dir)}
            self.assertTrue(vrs._is_checked_repo_file(tracked, non_ignored))
            self.assertFalse(vrs._is_checked_repo_file(ignored, non_ignored))
            self.assertTrue(vrs._is_checked_repo_file(ignored, None))
            self.assertTrue(vrs._is_checked_repo_path(tracked_dir, non_ignored, non_ignored_dirs))
            self.assertFalse(vrs._is_checked_repo_path(ignored_dir, non_ignored, non_ignored_dirs))

    def test_get_tf_vars_and_outputs_skips_ignored_tf_files(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            tracked_tf = os.path.join(tmpdir, "variables.tf")
            ignored_tf = os.path.join(tmpdir, "ignored.tf")
            with open(tracked_tf, "w", encoding="utf-8") as f:
                f.write('variable "project_id" {\n  type = string\n}\n')
            with open(ignored_tf, "w", encoding="utf-8") as f:
                f.write('variable "local_scratch_var" {\n  type = string\n}\n')
            inputs, _, _ = vrs.get_tf_vars_and_outputs(tmpdir, {os.path.normpath(tracked_tf)})
            self.assertEqual(inputs, {"project_id"})

    def test_find_markdown_files_under_filters_non_ignored_set(self):
        readme = os.path.join(vrs.REPO_ROOT, "cmd", "README.md")
        outside = os.path.join(vrs.REPO_ROOT, "README.md")
        found = vrs._find_markdown_files_under(("cmd",), {readme, outside})
        self.assertEqual(found, [readme])

    def test_validate_markdown_links_checks_llms_files(self):
        llms_txt = os.path.join(vrs.REPO_ROOT, "llms.txt")
        llms_full = os.path.join(vrs.REPO_ROOT, "llms-full.txt")
        errs = vrs.validate_markdown_links_and_cli(
            vrs._get_non_ignored_repo_files() | {llms_txt, llms_full}
        )
        self.assertEqual(errs, [])

    def test_validate_yaml_block_nested_object_keys(self):
        snippet = """
- id: gke_cluster
  source: modules/scheduler/gke-cluster
  settings:
    cluster_autoscaling:
      enabled: true
      limits:
        - autoprovisioning_machine_type: g2-standard-48
          invalid_limit_field: 10
- id: workload_mgr
  source: modules/management/kubectl-apply
  settings:
    kueue:
      install: true
      wait: true
      wait_for_pods_ready:
        bad_timeout_key: 30m
    jobset:
      install: true
      wait: true
"""
        tf_cache = {}
        errs = vrs.validate_yaml_block(snippet, "test.md", tf_cache)
        self.assertEqual(len(errs), 5)
        self.assertIn("cluster_autoscaling.enabled", errs[0])
        self.assertIn("cluster_autoscaling.limits.invalid_limit_field", errs[1])
        self.assertIn("kueue.wait", errs[2])
        self.assertIn("kueue.wait_for_pods_ready.bad_timeout_key", errs[3])
        self.assertIn("jobset.wait", errs[4])

    def test_strip_yaml_elision_lines(self):
        raw = (
            "    vars:\n"
            "      project_id: test\n"
            "      # ...\n"
            "    ---\n"
            "    deployment_groups: []\n"
        )
        cleaned = vrs._strip_yaml_elision_lines(raw)
        docs = list(yaml.safe_load_all(cleaned))
        self.assertEqual(len(docs), 2)
        self.assertEqual(docs[0]["vars"]["project_id"], "test")

    def test_uncommented_yaml_ellipsis_is_rejected(self):
        for raw in (
            "  ...\n  - id: script\n    source: modules/scripts/startup-script\n",
            "  - id: script\n    source: modules/scripts/startup-script\n  ...\n",
            "  - id: script\n    source: modules/scripts/startup-script\n  ... # more modules\n",
        ):
            errs = vrs.validate_yaml_block(raw, "test.md", {})
            self.assertEqual(len(errs), 1)
            self.assertIn("invalid YAML syntax in snippet", errs[0])
            self.assertIn("use '# ...' for elided lines", errs[0])

    def test_backticked_and_leading_slash_links_rejected(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            md_path = os.path.join(tmpdir, "README.md")
            with open(md_path, "w", encoding="utf-8") as f:
                f.write(
                    "See [`missing`](missing.md) and [abs](/modules/foo.md).\n"
                )
            with unittest.mock.patch.object(vrs, "REPO_ROOT", tmpdir), unittest.mock.patch.object(
                vrs, "_find_markdown_files_under", return_value=[]
            ):
                errs = vrs.validate_markdown_links_and_cli({os.path.normpath(md_path)})
            self.assertEqual(len(errs), 2)
            self.assertTrue(any("missing.md" in e for e in errs))
            self.assertTrue(any("/modules/foo.md" in e for e in errs))

    def test_validate_yaml_block_required_kms_key_settings(self):
        snippet = """
- id: kms_key
  source: community/modules/security/kms-key
  settings:
    project_id: $(vars.project_id)
    location: $(vars.region)
    key_ring_name: my-keyring
    key_name: my-key
"""
        errs = vrs.validate_yaml_block(snippet, "kms-key-iam/README.md", {})
        self.assertEqual(len(errs), 1)
        self.assertIn("missing required setting 'deletion_policy'", errs[0])

    def test_nested_object_keys_match_variables_tf(self):
        """NESTED_OBJECT_KEYS must mirror the object({...}) attributes declared in variables.tf."""

        def object_attrs(type_expr: str) -> dict[str, str]:
            start = type_expr.index("object({") + len("object({")
            body = vrs._hcl_block_body(type_expr, start)[:-1]
            attrs: dict[str, str] = {}
            depth, cur = 0, None
            for line in body.splitlines():
                m = re.match(r"\s*([A-Za-z_]\w*)\s*=\s*(.*)$", line)
                if depth == 0 and m:
                    cur = m.group(1)
                    attrs[cur] = m.group(2)
                elif cur:
                    attrs[cur] += "\n" + line
                depth += sum(line.count(c) for c in "({[") - sum(line.count(c) for c in ")}]")
            return attrs

        for (module, dotted), allowed in vrs.NESTED_OBJECT_KEYS.items():
            with self.subTest(module=module, key=dotted):
                root, *rest = dotted.split(".")
                text = ""
                for tf in sorted(glob.glob(os.path.join(vrs.REPO_ROOT, module, "*.tf"))):
                    with open(tf, encoding="utf-8") as f:
                        text += vrs._strip_hcl_comments(f.read())
                m = re.search(rf'variable\s+"{root}"\s*\{{', text)
                self.assertIsNotNone(m, f"variable {root!r} not found in {module}")
                body = vrs._hcl_block_body(text, m.end())
                type_attr = re.search(r"^\s*type\s*=", body, re.MULTILINE)
                self.assertIsNotNone(type_attr, f"no type for {root!r} in {module}")
                attrs = object_attrs(body[type_attr.start():])
                for part in rest:
                    attrs = object_attrs(attrs[part])
                self.assertEqual(allowed, set(attrs))

    def test_required_module_settings_have_no_default(self):
        """REQUIRED_MODULE_SETTINGS entries must be variables without a default in variables.tf."""
        for module, required in vrs.REQUIRED_MODULE_SETTINGS.items():
            text = ""
            for tf in sorted(glob.glob(os.path.join(vrs.REPO_ROOT, module, "*.tf"))):
                with open(tf, encoding="utf-8") as f:
                    text += vrs._strip_hcl_comments(f.read())
            for name in sorted(required):
                with self.subTest(module=module, var=name):
                    m = re.search(rf'variable\s+"{name}"\s*\{{', text)
                    self.assertIsNotNone(m, f"variable {name!r} not found in {module}")
                    body = vrs._hcl_block_body(text, m.end())
                    self.assertIsNone(
                        re.search(r"^\s*default\s*=", body, re.MULTILINE),
                        f"{module}: {name!r} now has a default; drop it from REQUIRED_MODULE_SETTINGS",
                    )

    def test_validate_community_skills_catalog_empty_passes(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            # Non-existent community/skills/ directory passes cleanly.
            with unittest.mock.patch.object(vrs, "REPO_ROOT", tmpdir):
                self.assertEqual(vrs.validate_community_skills_catalog(set()), [])
            readme = os.path.join(tmpdir, "community", "skills", "README.md")
            os.makedirs(os.path.dirname(readme), exist_ok=True)
            with open(readme, "w", encoding="utf-8") as f:
                f.write("# Community Skills\n\n| Skill |\n| :--- |\n")
            with unittest.mock.patch.object(vrs, "REPO_ROOT", tmpdir):
                errs = vrs.validate_community_skills_catalog({os.path.normpath(readme)})
            self.assertEqual(errs, [])

    def test_validate_community_skills_catalog_missing_readme_fails(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            os.makedirs(os.path.join(tmpdir, "community", "skills"), exist_ok=True)
            with unittest.mock.patch.object(vrs, "REPO_ROOT", tmpdir):
                errs = vrs.validate_community_skills_catalog(set())
            self.assertEqual(len(errs), 1)
            self.assertIn("community/skills/README.md", errs[0])

    def test_validate_community_skills_catalog_linked_and_unlinked(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            comm = os.path.join(tmpdir, "community", "skills")
            readme = os.path.join(comm, "README.md")
            skill_a = os.path.join(comm, "alpha-skill", "SKILL.md")
            skill_b = os.path.join(comm, "beta-skill", "SKILL.md")
            skill_c = os.path.join(comm, "gamma-skill", "SKILL.md")
            skill_d = os.path.join(comm, "delta-skill", "SKILL.md")
            skill_ignored = os.path.join(comm, "ignored-skill", "SKILL.md")
            for p in (skill_a, skill_b, skill_c, skill_d, skill_ignored):
                os.makedirs(os.path.dirname(p), exist_ok=True)
                with open(p, "w", encoding="utf-8") as f:
                    f.write("---\nname: test\n---\n")
            with open(readme, "w", encoding="utf-8") as f:
                f.write(
                    "# Community Skills\n\n"
                    "```inline``` text on a normal line must not swallow following rows.\n\n"
                    "| Skill | Scope |\n"
                    "| :--- | :--- |\n"
                    "| [`alpha-skill`](alpha-skill/SKILL.md) | Alpha |\n"
                    "| [beta-skill](./beta-skill/SKILL.md) | Beta |\n"
                    "| [delta-skill][delta-ref] | Delta |\n"
                    "![gamma-skill](gamma-skill/SKILL.md)\n"
                    "<!-- [gamma-skill](gamma-skill/SKILL.md) -->\n\n"
                    "[delta-ref]: delta-skill/SKILL.md\n\n"
                    "```markdown\n"
                    "```yaml\n"
                    "| [`gamma-skill`](gamma-skill/SKILL.md) | Spoof inside fence |\n"
                    "```\n\n"
                    "1. Example catalog row inside a list item:\n\n"
                    "    ```markdown\n"
                    "    | [`gamma-skill`](gamma-skill/SKILL.md) | Spoof inside list fence |\n"
                    "    ```\n\n"
                    "> ```markdown\n"
                    "> | [`gamma-skill`](gamma-skill/SKILL.md) | Spoof inside blockquote fence |\n"
                    "> ```\n\n"
                    "``foo`` and `[gamma-skill](gamma-skill/SKILL.md)`\n"
                    "`prefix [`gamma-skill`](gamma-skill/SKILL.md)\n"
                )
            non_ignored = {os.path.normpath(p) for p in (readme, skill_a, skill_b, skill_c, skill_d)}
            with unittest.mock.patch.object(vrs, "REPO_ROOT", tmpdir):
                errs = vrs.validate_community_skills_catalog(non_ignored)
            self.assertEqual(len(errs), 1)
            self.assertIn("gamma-skill/SKILL.md", errs[0])

            # Adding the real catalog row makes validation pass (ignored-skill stays skipped).
            with open(readme, "a", encoding="utf-8") as f:
                f.write("| [`gamma-skill`](gamma-skill/SKILL.md) | Gamma |\n")
            with unittest.mock.patch.object(vrs, "REPO_ROOT", tmpdir):
                errs = vrs.validate_community_skills_catalog(non_ignored)
            self.assertEqual(errs, [])

            # Invalid UTF-8 in community/skills/README.md fails closed cleanly.
            with open(readme, "wb") as f:
                f.write(b"\xff\xfe invalid utf8")
            with unittest.mock.patch.object(vrs, "REPO_ROOT", tmpdir):
                errs = vrs.validate_community_skills_catalog(non_ignored)
            self.assertEqual(len(errs), 1)
            self.assertIn("failed to read file", errs[0])

    def test_validate_community_skills_catalog_rejects_symlinks(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            comm = os.path.join(tmpdir, "community", "skills")
            os.makedirs(comm, exist_ok=True)
            real_readme = os.path.join(tmpdir, "outside.md")
            with open(real_readme, "w", encoding="utf-8") as f:
                f.write("# Outside\n")
            readme_link = os.path.join(comm, "README.md")
            os.symlink(real_readme, readme_link)
            with unittest.mock.patch.object(vrs, "REPO_ROOT", tmpdir):
                errs = vrs.validate_community_skills_catalog({os.path.normpath(readme_link)})
            self.assertEqual(len(errs), 1)
            self.assertIn("symlink is not permitted", errs[0])

            os.unlink(readme_link)
            with open(readme_link, "w", encoding="utf-8") as f:
                f.write("# Community Skills\n")
            skill_dir = os.path.join(comm, "sym-skill")
            os.makedirs(skill_dir, exist_ok=True)
            skill_md_link = os.path.join(skill_dir, "SKILL.md")
            os.symlink(os.path.join(tmpdir, "does-not-exist.md"), skill_md_link)
            dir_link = os.path.join(comm, "dir-link")
            os.symlink(tmpdir, dir_link)
            hidden_link = os.path.join(comm, ".shared")
            os.symlink(tmpdir, hidden_link)
            dotfile = os.path.join(comm, ".DS_Store")
            with open(dotfile, "w", encoding="utf-8") as f:
                f.write("")
            hidden_skill_md = os.path.join(comm, ".hidden-skill", "SKILL.md")
            os.makedirs(os.path.dirname(hidden_skill_md), exist_ok=True)
            with open(hidden_skill_md, "w", encoding="utf-8") as f:
                f.write("---\nname: hidden-skill\n---\n")
            with unittest.mock.patch.object(vrs, "REPO_ROOT", tmpdir):
                errs = vrs.validate_community_skills_catalog(
                    {
                        os.path.normpath(readme_link),
                        os.path.normpath(skill_md_link),
                        os.path.normpath(hidden_skill_md),
                    }
                )
            self.assertEqual(len(errs), 4)
            self.assertTrue(any("dir-link: symlink is not permitted" in e for e in errs))
            self.assertTrue(any(".shared: symlink is not permitted" in e for e in errs))
            self.assertTrue(any("sym-skill/SKILL.md: symlink is not permitted" in e for e in errs))
            self.assertTrue(any("missing catalog entry linking '.hidden-skill/SKILL.md'" in e for e in errs))

    def test_validate_markdown_links_ignores_tilde_and_four_backtick_fences(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            md_path = os.path.join(tmpdir, "README.md")
            with open(md_path, "w", encoding="utf-8") as f:
                f.write(
                    "# Real Heading\n\n"
                    "~~~markdown\n"
                    "<a id=\"fake-html-anchor\"></a>\n"
                    "# Fake Tilde Heading\n"
                    "[fake](does-not-exist.md)\n"
                    "~~~\n\n"
                    "````markdown\n"
                    "```yaml\n"
                    "# Fake Four-Backtick Heading\n"
                    "[also-fake](missing.md)\n"
                    "```\n"
                    "````\n\n"
                    "1. Numbered step with indented fence:\n\n"
                    "    ```bash\n"
                    "    # Fake Indented Heading\n"
                    "    jq '.[0][1]' # [indented-fake](missing.md)\n"
                    "    ```\n\n"
                    "> ```markdown\n"
                    "> # Fake Blockquote Heading\n"
                    "> [quoted-fake](missing.md)\n"
                    "> ```\n\n"
                    "```markdown\n"
                    "    ```\n"
                    "[still-inside-outer-fence](missing.md)\n"
                    "```\n\n"
                    "``foo`` and `[inline-example](missing.md)` and ``unclosed and `[ok](missing.md)`\n"
                )
            with unittest.mock.patch.object(vrs, "REPO_ROOT", tmpdir), unittest.mock.patch.object(
                vrs, "_find_markdown_files_under", return_value=[]
            ):
                errs = vrs.validate_markdown_links_and_cli({os.path.normpath(md_path)})
            self.assertEqual(errs, [])
            self.assertEqual(vrs.get_markdown_anchors(md_path), {"real-heading"})

            # Valid backticked reference-link definition is preserved (not stripped to []:).
            exists_md = os.path.join(tmpdir, "exists.md")
            with open(exists_md, "w", encoding="utf-8") as f:
                f.write("# Exists\n")
            with open(md_path, "w", encoding="utf-8") as f:
                f.write("See [`exists`][].\n\n[`exists`]: exists.md\n")
            with unittest.mock.patch.object(vrs, "REPO_ROOT", tmpdir), unittest.mock.patch.object(
                vrs, "_find_markdown_files_under", return_value=[]
            ):
                errs = vrs.validate_markdown_links_and_cli(
                    {os.path.normpath(md_path), os.path.normpath(exists_md)}
                )
            self.assertEqual(errs, [])

            # Broken links across multi-backtick spans, adjacent code, ref defs, and inner-backtick labels are caught.
            with open(md_path, "w", encoding="utf-8") as f:
                f.write(
                    "> ```markdown\n"
                    "> [quoted-only](ignored.md)\n\n"
                    "``foo`` [broken-between](still-missing.md) ``bar``\n"
                    "`prefix`[`adj`](adj-missing.md)\n"
                    "[``foo `bar` ``](inner-bt-missing.md)\n"
                    "[`refdef`]: refdef-missing.md\n"
                )
            with unittest.mock.patch.object(vrs, "REPO_ROOT", tmpdir), unittest.mock.patch.object(
                vrs, "_find_markdown_files_under", return_value=[]
            ):
                errs = vrs.validate_markdown_links_and_cli({os.path.normpath(md_path)})
            joined = "\n".join(errs)
            for target in ("still-missing.md", "adj-missing.md", "inner-bt-missing.md", "refdef-missing.md"):
                self.assertIn(target, joined)
            self.assertEqual(len(errs), 4, errs)

            # Non-exponential ReDoS sanity check on long blockquote and backtick runs.
            redos_text = ("> " * 500 + "x\n") + (" " * 500 + "x\n") + ("`a" * 500 + "\n")
            prose, blocks, unclosed = vrs._parse_markdown_fences(redos_text)
            self.assertFalse(unclosed)
            self.assertEqual(blocks, [])
            self.assertEqual(len(prose.splitlines()), 3)
            self.assertTrue(vrs._strip_inline_code_keep_link_labels("`a" * 500))
            self.assertEqual(vrs._strip_block_line_prefix(">\t>foo", 2, 0), "foo")
            self.assertEqual(vrs._strip_block_line_prefix(">\t> foo", 2, 0), "foo")

    def test_validate_module_readme_snippets_checks_community_skills(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            skill_md = os.path.join(tmpdir, "community", "skills", "partner-skill", "SKILL.md")
            os.makedirs(os.path.dirname(skill_md), exist_ok=True)
            with open(skill_md, "w", encoding="utf-8") as f:
                f.write(
                    "---\nname: partner-skill\n---\n\n"
                    "```inline``` text on a prose line.\n\n"
                    "````markdown\n"
                    "```bash\n"
                    "echo ok\n"
                    "```\n"
                    "````\n\n"
                    "```yaml\n"
                    "bad: [unclosed\n"
                    "```\n\n"
                    "~~~yaml\n"
                    "bad_tilde: [unclosed\n"
                    "~~~\n\n"
                    "````yaml\n"
                    "bad_four: [unclosed\n"
                    "````\n\n"
                    "1. Indented YAML:\n\n"
                    "    ```yaml\n"
                    "    bad_indented: [unclosed\n"
                    "    ```\n\n"
                    "> ```yaml\n"
                    "> bad_quoted: [unclosed\n"
                    "> ```\n\n"
                    "```yaml\n"
                    "vars:\n"
                    "\tproject_id: tab_indent_is_invalid_yaml\n"
                    "```\n\n"
                    "1. Tab-indented YAML inside list fence:\n\n"
                    "    ```yaml\n"
                    "    vars:\n"
                    "    \tproject_id: tab_indent_in_list_fence\n"
                    "    ```\n"
                )
            with unittest.mock.patch.object(vrs, "REPO_ROOT", tmpdir):
                errs = vrs.validate_module_readme_snippets({os.path.normpath(skill_md)})
            self.assertEqual(len(errs), 7, errs)
            self.assertTrue(all("community/skills/partner-skill/SKILL.md" in e.replace("\\", "/") for e in errs))
            self.assertTrue(all("invalid YAML syntax in snippet" in e for e in errs))


if __name__ == "__main__":
    unittest.main()
