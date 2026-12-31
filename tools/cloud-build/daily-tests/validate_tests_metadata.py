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

import unittest
import glob
import os
import yaml # pip install pyyaml
import re
from typing import Optional
import itertools

CATEGORICAL_TAGS = frozenset([
    "batch", 
    "crd", 
    "gke",
    "htcondor", 
    "monitoring", 
    "ofe", 
    "packer", 
    "slurm5", 
    "slurm6", 
    "gcs-rapid",
    "anywhere-cache",
    "spack",
    "tpu", 
    "vm",
    "dockerfile", 
])

def module_tag(src: str) -> Optional[str]:
    """
    Returns tag for a specific module source.
    Remote sources are not supported (None).
    Ex: "modules/network/vpc" -> "m.vpc"
    """
    if not src.startswith(("modules/", "community/modules/")):
        return None
    return f"m.{os.path.basename(src)}"


MODULE_TAGS = frozenset(
    filter(None, 
           map(module_tag, 
               glob.glob("modules/*/*") + glob.glob("community/modules/*/*"))),
)


ALL_TAGS = CATEGORICAL_TAGS | MODULE_TAGS

BUILDS_DIR="tools/cloud-build/daily-tests/builds"

def read_yaml(path: str) -> dict:
    with open(path) as yf:
        return yaml.safe_load(yf)

def get_blueprint(build_path: str) -> Optional[str]:
    """
    Extracts the blueprint path by inspecting build (and test) files
    """
    SPECIAL_CASES = {
        f"{BUILDS_DIR}/e2e.yaml": "tools/cloud-build/daily-tests/blueprints/e2e.yaml",
        f"{BUILDS_DIR}/ofe-deployment.yaml": None,
        f"{BUILDS_DIR}/chrome-remote-desktop.yaml": "tools/cloud-build/daily-tests/blueprints/crd-default.yaml",
        f"{BUILDS_DIR}/gcluster-dockerfile.yaml": "tools/cloud-build/daily-tests/blueprints/e2e.yaml",
        f"{BUILDS_DIR}/slurm-gcp-v6-reconfig-size.yaml": "tools/python-integration-tests/blueprints/slurm-reconfig-before.yaml",
        f"{BUILDS_DIR}/slurm-gcp-v6-resiliency.yaml": "tools/python-integration-tests/blueprints/slurm-resiliency.yaml",
        f"{BUILDS_DIR}/slurm-gcp-v6-scale.yaml": "tools/python-integration-tests/blueprints/slurm-scale.yaml",
        f"{BUILDS_DIR}/slurm-gcp-v6-simple-job-completion.yaml": "tools/python-integration-tests/blueprints/slurm-simple.yaml",
        f"{BUILDS_DIR}/slurm-flex.yaml": "tools/python-integration-tests/blueprints/slurm-flex.yaml",
        f"{BUILDS_DIR}/slurm-gcp-v6-topology.yaml": "tools/python-integration-tests/blueprints/topology-test.yaml",
        f"{BUILDS_DIR}/slurm-storage.yaml": "examples/storage-slurm.yaml",
    }
    if build_path in SPECIAL_CASES:
        return SPECIAL_CASES[build_path]

    with open(build_path) as yf:
        data = yf.read()
    m = re.search(r'cloud-build/daily-tests/tests/.*\.yml', data)
    if not m:
        raise ValueError(f"Couldn't find test file reference in {build_path}\nConsider adding it to validate_tests_metadata.py:SPECIAL_CASES")
    
    tst_path = "tools/" + m.group()
    tst_yaml = read_yaml(tst_path)
    if "blueprint_yaml" not in tst_yaml:
        raise ValueError(f"{tst_path} doesn't specify a `blueprint_yaml`")
    bp_path = tst_yaml["blueprint_yaml"]
    if bp_path.startswith("{{ workspace }}/"):
        bp_path = bp_path[len("{{ workspace }}/"):]
    return bp_path

def get_modules_tags(build_path) -> set[str]:
    bp_path = get_blueprint(build_path)
    if bp_path is None:
        return set()
    bp = read_yaml(bp_path)
    tags = set()
    for group in bp["deployment_groups"]:
        for module in group["modules"]:
            tag = module_tag(module["source"])
            if tag:
                tags.add(tag)
    return tags

class TestIntegrationTestsMeta(unittest.TestCase):
    def check_tags(self, build_path: str) -> None:
        y = read_yaml(build_path)
        if not "tags" in y: 
            self.fail("All integration tests must have `tags`")
        tags = set(y["tags"]) # specified tags

        # Common checks
        self.assertEqual(tags - ALL_TAGS, set(), msg="Invalid tags")
        self.assertLessEqual(len(tags), 64, msg="Too many tags")

        # Module tags check
        declared_mod_tags = set(filter(lambda t: t.startswith("m."), tags))
        required_mod_tags = get_modules_tags(build_path)
        # do "missing entries" comparison explicitly to get copy-pastable error message for addition
        missing_mod_tags = required_mod_tags - declared_mod_tags
        if missing_mod_tags:
            hint = "\n- ".join([""] + sorted(missing_mod_tags))
            self.fail(msg=f"Some used modules aren't declared\nHINT: add following tags to {build_path}: {hint}")
        self.assertEqual(declared_mod_tags, required_mod_tags)

        self.assertNotEqual(tags & CATEGORICAL_TAGS, set(), msg=f"No categorical tags, pick/add one: {CATEGORICAL_TAGS}")

    def check_hotfix_priority_gating(self, path: str, y: dict) -> None:
        steps = y.get("steps") or []
        script_priority_steps = [
            s for s in steps
            if "emergency-hotfix-priority" in str(s.get("script") or "")
        ]
        self.assertFalse(
            script_priority_steps,
            msg=f"{path} must use args: (not script:) for emergency-hotfix-priority so Cloud Build expands $$ and _HEAD_* env vars",
        )
        steps_with_priority = [
            s for s in steps
            if any("emergency-hotfix-priority" in str(a) for a in (s.get("args") or []))
        ]
        if not steps_with_priority:
            return

        self.assertEqual(
            (y.get("options") or {}).get("substitutionOption"),
            "ALLOW_LOOSE",
            msg=f"{path} must set options.substitutionOption: ALLOW_LOOSE for manual gcloud builds submit",
        )
        subs = y.get("substitutions") or {}
        for reserved_sub in ("_HEAD_BRANCH", "_HEAD_REPO_URL"):
            if reserved_sub in subs:
                self.fail(
                    f"{path} must not define {reserved_sub} in substitutions (it shadows Cloud Build's built-in PR substitution)"
                )

        gate_pattern = (
            r'if\s+\[\[\s*"\$\{_TEST_PREFIX\}"\s*==\s*"hotfix-"\s*&&\s*'
            r'"\$\$_HEAD_REPO_URL"\s*==\s*"https://github\.com/GoogleCloudPlatform/cluster-toolkit"\s*&&\s*'
            r'"\$\$_HEAD_BRANCH"\s*==\s*hotfix-\*\s*\]\]'
        )
        for step in steps_with_priority:
            self.assertEqual(
                step.get("entrypoint"),
                "/bin/bash",
                msg=f"{path} step using emergency-hotfix-priority must set entrypoint: /bin/bash",
            )
            step_env = set(step.get("env") or [])
            self.assertIn(
                "_HEAD_BRANCH=$_HEAD_BRANCH",
                step_env,
                msg=f"{path} must pass _HEAD_BRANCH via step env",
            )
            self.assertIn(
                "_HEAD_REPO_URL=$_HEAD_REPO_URL",
                step_env,
                msg=f"{path} must pass _HEAD_REPO_URL via step env",
            )
            step_args = "\n".join(str(a) for a in (step.get("args") or []))
            self.assertRegex(
                step_args,
                gate_pattern,
                msg=f"{path} step using emergency-hotfix-priority must gate it on same-repo _HEAD_REPO_URL and _HEAD_BRANCH == hotfix-* via step env",
            )

    def check_metadata(self, path: str) -> None:
        y = read_yaml(path)

        # NOTE: don't use assertIn to avoid printing the whole yaml
        if not "timeout" in y:
            self.fail("All integration tests must have a `timeout`")

        self.check_tags(path)
        self.check_hotfix_priority_gating(path, y)

    def _parse_yaml_fixture(self, content: str) -> tuple[str, dict]:
        return "fixture.yaml", yaml.safe_load(content) or {}

    def test_hotfix_priority_gating_valid_and_comment_only(self) -> None:
        valid_yaml = """
substitutions:
  _TEST_PREFIX: daily-
options:
  substitutionOption: ALLOW_LOOSE
steps:
- id: submit-job
  entrypoint: /bin/bash
  env:
  - '_HEAD_BRANCH=$_HEAD_BRANCH'
  - '_HEAD_REPO_URL=$_HEAD_REPO_URL'
  args:
  - -c
  - |
    if [[ "${_TEST_PREFIX}" == "hotfix-" && "$$_HEAD_REPO_URL" == "https://github.com/GoogleCloudPlatform/cluster-toolkit" && "$$_HEAD_BRANCH" == hotfix-* ]]; then
      PRIORITY_CLASS="emergency-hotfix-priority"
    fi
"""
        path, parsed = self._parse_yaml_fixture(valid_yaml)
        self.check_hotfix_priority_gating(path, parsed)

        comment_only_yaml = """
# Mentioning emergency-hotfix-priority in a YAML comment should not trigger gating checks.
steps:
- id: non-kueue
  entrypoint: /bin/bash
  args: ['-c', 'echo ok']
"""
        path, parsed = self._parse_yaml_fixture(comment_only_yaml)
        self.check_hotfix_priority_gating(path, parsed)

    def test_hotfix_priority_gating_negative_cases(self) -> None:
        cases = {
            "reserved_head_branch_in_substitutions": """
substitutions:
  _HEAD_BRANCH: ""
options:
  substitutionOption: ALLOW_LOOSE
steps:
- id: submit-job
  entrypoint: /bin/bash
  env: ['_HEAD_BRANCH=$_HEAD_BRANCH', '_HEAD_REPO_URL=$_HEAD_REPO_URL']
  args: ['-c', 'if [[ "${_TEST_PREFIX}" == "hotfix-" && "$$_HEAD_REPO_URL" == "https://github.com/GoogleCloudPlatform/cluster-toolkit" && "$$_HEAD_BRANCH" == hotfix-* ]]; then PRIORITY="emergency-hotfix-priority"; fi']
""",
            "reserved_head_repo_url_in_substitutions": """
substitutions:
  _HEAD_REPO_URL: ""
options:
  substitutionOption: ALLOW_LOOSE
steps:
- id: submit-job
  entrypoint: /bin/bash
  env: ['_HEAD_BRANCH=$_HEAD_BRANCH', '_HEAD_REPO_URL=$_HEAD_REPO_URL']
  args: ['-c', 'if [[ "${_TEST_PREFIX}" == "hotfix-" && "$$_HEAD_REPO_URL" == "https://github.com/GoogleCloudPlatform/cluster-toolkit" && "$$_HEAD_BRANCH" == hotfix-* ]]; then PRIORITY="emergency-hotfix-priority"; fi']
""",
            "missing_allow_loose": """
steps:
- id: submit-job
  entrypoint: /bin/bash
  env: ['_HEAD_BRANCH=$_HEAD_BRANCH', '_HEAD_REPO_URL=$_HEAD_REPO_URL']
  args: ['-c', 'if [[ "${_TEST_PREFIX}" == "hotfix-" && "$$_HEAD_REPO_URL" == "https://github.com/GoogleCloudPlatform/cluster-toolkit" && "$$_HEAD_BRANCH" == hotfix-* ]]; then PRIORITY="emergency-hotfix-priority"; fi']
""",
            "missing_step_env": """
options:
  substitutionOption: ALLOW_LOOSE
steps:
- id: submit-job
  entrypoint: /bin/bash
  args: ['-c', 'if [[ "${_TEST_PREFIX}" == "hotfix-" && "$$_HEAD_REPO_URL" == "https://github.com/GoogleCloudPlatform/cluster-toolkit" && "$$_HEAD_BRANCH" == hotfix-* ]]; then PRIORITY="emergency-hotfix-priority"; fi']
""",
            "missing_bash_entrypoint": """
options:
  substitutionOption: ALLOW_LOOSE
steps:
- id: submit-job
  env: ['_HEAD_BRANCH=$_HEAD_BRANCH', '_HEAD_REPO_URL=$_HEAD_REPO_URL']
  args: ['-c', 'if [[ "${_TEST_PREFIX}" == "hotfix-" && "$$_HEAD_REPO_URL" == "https://github.com/GoogleCloudPlatform/cluster-toolkit" && "$$_HEAD_BRANCH" == hotfix-* ]]; then PRIORITY="emergency-hotfix-priority"; fi']
""",
            "script_block_not_allowed": """
options:
  substitutionOption: ALLOW_LOOSE
steps:
- id: submit-job
  entrypoint: /bin/bash
  env: ['_HEAD_BRANCH=$_HEAD_BRANCH', '_HEAD_REPO_URL=$_HEAD_REPO_URL']
  script: |
    #!/bin/bash
    if [[ "${_TEST_PREFIX}" == "hotfix-" && "$_HEAD_REPO_URL" == "https://github.com/GoogleCloudPlatform/cluster-toolkit" && "$_HEAD_BRANCH" == hotfix-* ]]; then
      PRIORITY="emergency-hotfix-priority"
    fi
""",
            "wrong_repo_url": """
options:
  substitutionOption: ALLOW_LOOSE
steps:
- id: submit-job
  entrypoint: /bin/bash
  env: ['_HEAD_BRANCH=$_HEAD_BRANCH', '_HEAD_REPO_URL=$_HEAD_REPO_URL']
  args: ['-c', 'if [[ "${_TEST_PREFIX}" == "hotfix-" && "$$_HEAD_REPO_URL" == "https://github.com/fork/cluster-toolkit" && "$$_HEAD_BRANCH" == hotfix-* ]]; then PRIORITY="emergency-hotfix-priority"; fi']
""",
            "gate_only_in_other_step": """
options:
  substitutionOption: ALLOW_LOOSE
steps:
- id: decoy-step
  entrypoint: /bin/bash
  args: ['-c', 'if [[ "${_TEST_PREFIX}" == "hotfix-" && "$$_HEAD_REPO_URL" == "https://github.com/GoogleCloudPlatform/cluster-toolkit" && "$$_HEAD_BRANCH" == hotfix-* ]]; then echo noop; fi']
- id: submit-job
  entrypoint: /bin/bash
  env: ['_HEAD_BRANCH=$_HEAD_BRANCH', '_HEAD_REPO_URL=$_HEAD_REPO_URL']
  args: ['-c', 'PRIORITY="emergency-hotfix-priority"']
""",
        }
        for name, content in cases.items():
            with self.subTest(case=name):
                path, parsed = self._parse_yaml_fixture(content)
                with self.assertRaises(AssertionError):
                    self.check_hotfix_priority_gating(path, parsed)

    def test_integration_tests_meta(self) -> None:
        its = glob.glob(f"{BUILDS_DIR}/*.yaml")
        self.assertNotEqual(len(its), 0, msg="No integration tests found")
        for it in its:
            with self.subTest(os.path.basename(it)):
                self.check_metadata(it)

    def test_sanity_intersections(self) -> None:
        for (a, b) in itertools.combinations([CATEGORICAL_TAGS, MODULE_TAGS], 2):
            self.assertEqual(a & b, set(), msg="tag types intersect")

    def test_sanity_tag_limits(self) -> None:
        # see https://cloud.google.com/build/docs/view-build-results#filter_build_results_by_using_tags
        for tag in ALL_TAGS:
            with self.subTest(tag):
                self.assertLessEqual(len(tag), 128)
                self.assertRegex(tag, r'^[a-zA-Z0-9_\-\.]+$')
                
if __name__ == "__main__":
    unittest.main()
    
