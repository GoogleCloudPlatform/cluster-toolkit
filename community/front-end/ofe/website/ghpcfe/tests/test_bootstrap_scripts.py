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

"""Tests for the Spack directory and the cluster bootstrap scripts.

ClusterInfo renders the bootstrap scripts with Django, which HTML-escapes each
template variable with django.utils.html.escape (html.escape).
_DjangoLikeEngine reproduces that substitution so the real templates render
without Django, as in test_post_apply_state.py, and the rendered scripts run
with bash against fake commands, as in test_image_startup.py.
"""

import ast
import html
import importlib.util
import re
import shutil
import string
import subprocess
import sys
import tempfile
import types
import unittest
from pathlib import Path
from unittest import mock

OFE_DIR = Path(__file__).resolve().parents[3]
GHPCFE = OFE_DIR / "website" / "ghpcfe"
CLUSTER_MANAGER = GHPCFE / "cluster_manager"
TEMPLATES = OFE_DIR / "infrastructure_files" / "cluster_startup" / "templates"
BASH = shutil.which("bash") or "/bin/bash"

BUCKET = "ofe-bucket"
TOPIC = "projects/p/topics/t"
SUBSCRIPTION = "projects/p/subscriptions/s"


def _module(name, **attrs):
    module = types.ModuleType(name)
    module.__dict__.update(attrs)
    return module


def _package(name, **attrs):
    package = _module(name, **attrs)
    package.__path__ = []
    return package


def _load_utils():
    spec = importlib.util.spec_from_file_location(
        "ofe_bootstrap_utils", CLUSTER_MANAGER / "utils.py"
    )
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


utils = _load_utils()


def _load_clusterinfo():
    """Load clusterinfo.py by path with its Django and cloud imports stubbed."""
    stubs = {
        "ofe_bootstrap": _package("ofe_bootstrap"),
        "ofe_bootstrap.cluster_manager": _package(
            "ofe_bootstrap.cluster_manager", utils=utils
        ),
        "ofe_bootstrap.cluster_manager.utils": utils,
        "ofe_bootstrap.cluster_manager.c2": mock.MagicMock(),
        "ofe_bootstrap.cluster_manager.cloud_info": mock.MagicMock(),
        "ofe_bootstrap.grafana": mock.MagicMock(),
        "ofe_bootstrap.models": mock.MagicMock(),
        "django": _package("django"),
        "django.core": _package("django.core"),
        "django.core.exceptions": _module(
            "django.core.exceptions",
            ValidationError=type("ValidationError", (Exception,), {}),
        ),
        "django.template": _module("django.template", engines={}),
        "django.utils": _module("django.utils", timezone=mock.MagicMock()),
        "google": _package("google"),
        "google.api_core": _package("google.api_core"),
        "google.api_core.exceptions": _module(
            "google.api_core.exceptions", PermissionDenied=Exception
        ),
        "website": _package("website"),
        "website.settings": _module("website.settings", SITE_NAME="test-site"),
    }
    with mock.patch.dict(sys.modules, stubs):
        spec = importlib.util.spec_from_file_location(
            "ofe_bootstrap.cluster_manager.clusterinfo",
            CLUSTER_MANAGER / "clusterinfo.py",
        )
        module = importlib.util.module_from_spec(spec)
        sys.modules[spec.name] = module
        spec.loader.exec_module(module)
    return module


clusterinfo = _load_clusterinfo()

_VARIABLE = re.compile(r"{{\s*([\w.]+)\s*}}")


def _lookup(context, name):
    value = context
    for part in name.split("."):
        value = value[part] if isinstance(value, dict) else getattr(value, part)
    return value


class _DjangoLikeEngine:
    """Renders {{ name }} and {{ name.attr }} variables as Django does.

    `paths` maps absolute paths in the template source to replacements, made in
    one pass before any value is substituted, so the rendered scripts write
    into a temporary directory.
    """

    def __init__(self, paths):
        self.paths = paths

    def from_string(self, source):
        if "{%" in source:
            raise AssertionError("only {{ variable }} substitution is emulated")
        if self.paths:
            source = re.sub(
                "|".join(re.escape(old) for old in self.paths),
                lambda m: self.paths[m.group(0)],
                source,
            )

        def render(context):
            return _VARIABLE.sub(
                lambda m: html.escape(str(_lookup(context, m.group(1)))), source
            )

        return types.SimpleNamespace(render=render)


FAKE_COMMANDS = {
    "apt": "#!/bin/bash\nexit 0\n",
    # Stands in for downloading ansible_setup into the given directory.
    "gcloud": (
        '#!/bin/bash\n'
        'if [ -n "${GCLOUD_EXIT_CODE:-}" ]; then exit "${GCLOUD_EXIT_CODE}"; fi\n'
        'mkdir -p "${@: -1}/ansible_setup"\n'
    ),
    "ansible-playbook": (
        '#!/bin/bash\n'
        'printf "%s\\n%s\\n" "$PWD" "$*" >"$PLAYBOOK_LOG"\n'
        'exit "${PLAYBOOK_EXIT_CODE:-0}"\n'
    ),
}


def _expected_facts(role, spack_dir):
    lines = [
        "[config]",
        "cluster_id=7",
        f"cluster_bucket={BUCKET}",
        f"spack_dir={spack_dir}",
    ]
    if role == "controller":
        lines += [f"fec2_subscription={SUBSCRIPTION}", f"fec2_topic={TOPIC}"]
    if role in ("controller", "compute"):
        lines.append("use_containers=False")
    return "\n".join(lines) + "\n"


class ValidateSpackDirTests(unittest.TestCase):
    """validate_spack_dir accepts plain absolute paths only."""

    def test_valid_paths(self):
        for path in (
            "/opt/cluster/spack",
            "/home/spack",
            "/apps/spack-v0.23.1_gcc",
            "/opt/cluster/.spack/",
            "/opt/spack..old",
        ):
            with self.subTest(path=path):
                self.assertIsNone(utils.validate_spack_dir(path))

    def test_invalid_paths(self):
        for path in (
            "",
            "/",
            "opt/cluster/spack",
            "~/spack",
            "/opt/cluster/spack\n",
            "/opt/my spack",
            "/opt/sp\u00e4ck",
            "/opt/cluster/../spack",
            "/opt/..",
            None,
            42,
        ):
            with self.subTest(path=path):
                self.assertIsNotNone(utils.validate_spack_dir(path))

    def test_rejects_every_other_ascii_character(self):
        allowed = set(string.ascii_letters + string.digits + "._/-")
        for char in map(chr, range(128)):
            if char not in allowed:
                with self.subTest(char=char):
                    self.assertIsNotNone(
                        utils.validate_spack_dir(f"/opt/a{char}b")
                    )


class ClusterModelTests(unittest.TestCase):
    """Cluster.spackdir is validated by the model, which ClusterForm, the
    cluster API serializer and the admin all run. models.py needs Django, so
    the field is checked on its source, and SpackDirValidator is compiled from
    that source and run with a stand-in ValidationError.
    """

    @classmethod
    def setUpClass(cls):
        cls.tree = ast.parse((GHPCFE / "models.py").read_text(encoding="utf-8"))

    def test_spackdir_field_uses_validator(self):
        cluster = next(
            node
            for node in self.tree.body
            if isinstance(node, ast.ClassDef) and node.name == "Cluster"
        )
        field = next(
            node.value
            for node in cluster.body
            if isinstance(node, ast.Assign)
            and [ast.unparse(target) for target in node.targets] == ["spackdir"]
        )
        validators = next(
            (
                keyword.value
                for keyword in field.keywords
                if keyword.arg == "validators"
            ),
            None,
        )
        self.assertIsNotNone(validators, "Cluster.spackdir has no validators")
        self.assertIn(
            "SpackDirValidator", [ast.unparse(v) for v in validators.elts]
        )

    def test_validator_raises_for_invalid_values(self):
        definition = next(
            node
            for node in self.tree.body
            if isinstance(node, ast.FunctionDef)
            and node.name == "SpackDirValidator"
        )
        namespace = {
            "validate_spack_dir": utils.validate_spack_dir,
            "ValidationError": ValueError,
        }
        module = ast.Module(body=[definition], type_ignores=[])
        exec(compile(module, "models.py", "exec"), namespace)  # pylint: disable=exec-used
        validator = namespace["SpackDirValidator"]
        validator("/opt/cluster/spack")
        for value in ("relative/spack", "/opt/my spack", "/opt/cluster/../spack"):
            with self.subTest(value=value):
                with self.assertRaises(ValueError):
                    validator(value)


class BootstrapScriptTests(unittest.TestCase):
    """Rendered bootstrap scripts write the expected fact file."""

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.tmp = Path(tmp.name)
        bin_dir = self.tmp / "bin"
        bin_dir.mkdir()
        for name, body in FAKE_COMMANDS.items():
            (bin_dir / name).write_text(body)
            (bin_dir / name).chmod(0o755)
        # PATH holds only bin_dir, so the scripts take the apt branch.
        for name in ("cat", "mkdir", "mktemp", "rm"):
            (bin_dir / name).symlink_to(shutil.which(name))
        self.work_dir = self.tmp / "work"
        self.work_dir.mkdir()
        facts_dir = self.tmp / "facts.d"
        self.facts_file = facts_dir / "ghpcfe.fact"
        self.playbook_log = self.tmp / "playbook.log"
        self.env = {
            "PATH": str(bin_dir),
            "TMPDIR": str(self.work_dir),
            "PLAYBOOK_LOG": str(self.playbook_log),
        }

        self.uploads = {}
        engine = _DjangoLikeEngine(
            {
                "/etc/ansible/facts.d": str(facts_dir),
            }
        )
        c2 = mock.MagicMock()
        c2.get_topic_path.return_value = TOPIC
        c2.get_cluster_subscription_path.return_value = SUBSCRIPTION
        cloud_info = mock.MagicMock()
        cloud_info.gcs_upload_file.side_effect = self._upload
        for name, value in (
            ("template_engines", {"django": engine}),
            ("c2", c2),
            ("cloud_info", cloud_info),
        ):
            patcher = mock.patch.object(clusterinfo, name, value)
            patcher.start()
            self.addCleanup(patcher.stop)

    def _upload(self, bucket, blobpath, text):
        self.assertEqual(bucket, BUCKET)
        self.uploads[blobpath] = text

    def _render(self, spack_dir):
        """Return {role: script} as uploaded by _prepare_bootstrap_gcs."""
        info = object.__new__(clusterinfo.ClusterInfo)
        info.cluster = types.SimpleNamespace(id=7, spackdir=spack_dir)
        info.config = {"baseDir": OFE_DIR, "server": {"gcs_bucket": BUCKET}}
        info.use_containers = False
        self.uploads.clear()
        info._prepare_bootstrap_gcs()  # pylint: disable=protected-access
        return {
            re.fullmatch(r"clusters/7/bootstrap_(\w+)\.sh", path).group(1): text
            for path, text in self.uploads.items()
        }

    def _run(self, script, extra_env=None):
        """Run a rendered script; return (result, fact file, playbook cwd, playbook args)."""
        for path in (self.facts_file, self.playbook_log):
            path.unlink(missing_ok=True)
        script_file = self.tmp / "bootstrap.sh"
        script_file.write_text(script)
        env = dict(self.env)
        if extra_env:
            env.update(extra_env)
        result = subprocess.run(
            [BASH, str(script_file)],
            env=env,
            capture_output=True,
            text=True,
            timeout=30,
            check=False,
        )
        facts = self.facts_file.read_text() if self.facts_file.exists() else None
        playbook_cwd, playbook_args = None, None
        if self.playbook_log.exists():
            lines = self.playbook_log.read_text().splitlines()
            playbook_cwd = lines[0] if lines else None
            playbook_args = lines[1] if len(lines) > 1 else None
        return result, facts, playbook_cwd, playbook_args

    def test_scripts_write_facts_and_run_playbook(self):
        scripts = self._render("/opt/cluster/spack")
        self.assertEqual(sorted(scripts), ["compute", "controller", "login"])
        for role, script in scripts.items():
            with self.subTest(role=role):
                result, facts, playbook_cwd, playbook = self._run(script)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(
                    facts, _expected_facts(role, "/opt/cluster/spack")
                )
                self.assertIsNotNone(playbook_cwd)
                self.assertTrue(
                    playbook_cwd.startswith(str(self.work_dir) + "/"),
                    playbook_cwd,
                )
                self.assertTrue(
                    playbook_cwd.endswith("/ansible_setup"), playbook_cwd
                )
                expected_playbook = (
                    "./controller.yaml -e c2_daemon_restart_on_change=true"
                    if role == "controller"
                    else f"./{role}.yaml"
                )
                self.assertEqual(playbook, expected_playbook)
                self.assertEqual(list(self.work_dir.iterdir()), [])

    def test_scripts_clean_up_tempdir_and_preserve_exit_code_on_failure(self):
        scripts = self._render("/opt/cluster/spack")
        for role, script in scripts.items():
            with self.subTest(role=role):
                result, _, _, _ = self._run(
                    script, extra_env={"PLAYBOOK_EXIT_CODE": "3"}
                )
                self.assertEqual(result.returncode, 3)
                self.assertEqual(list(self.work_dir.iterdir()), [])

                result, _, playbook_cwd, playbook = self._run(
                    script, extra_env={"GCLOUD_EXIT_CODE": "7"}
                )
                self.assertEqual(result.returncode, 7)
                self.assertIsNone(playbook_cwd)
                self.assertIsNone(playbook)
                self.assertEqual(list(self.work_dir.iterdir()), [])

    def test_templates_use_mktemp_without_exec_skipping_trap(self):
        for template in sorted(TEMPLATES.glob("bootstrap_*.sh")):
            with self.subTest(template=template.name):
                src = template.read_text(encoding="utf-8")
                self.assertNotIn("/tmp", src)
                self.assertNotIn("exec ansible-playbook", src)
                self.assertIn("mktemp -d", src)
                self.assertIn("trap ", src)

    def test_invalid_spack_dir_is_not_rendered(self):
        for value in ("relative/spack", "/opt/my spack", "/opt/cluster/../spack"):
            with self.subTest(value=value):
                with self.assertRaises(ValueError):
                    self._render(value)
                self.assertEqual(self.uploads, {})

    def test_template_values_are_single_quoted_assignments(self):
        assignment = re.compile(r"[A-Z0-9_]+='{{ [\w.]+ }}'")
        for template in sorted(TEMPLATES.glob("bootstrap_*.sh")):
            with self.subTest(template=template.name):
                lines = [
                    line
                    for line in template.read_text().splitlines()
                    if "{{" in line or "{%" in line
                ]
                self.assertTrue(lines)
                for line in lines:
                    self.assertTrue(assignment.fullmatch(line), line)


if __name__ == "__main__":
    unittest.main()
