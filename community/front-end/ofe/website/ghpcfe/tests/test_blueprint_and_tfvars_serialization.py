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

"""Tests for values written to cluster blueprints and network Terraform files."""

import ast
import importlib.util
import json
import re
import sys
import tempfile
import types
import unittest
from pathlib import Path
from unittest import mock

import yaml

GHPCFE = Path(__file__).resolve().parents[1]
CLUSTER_MANAGER = GHPCFE / "cluster_manager"
BLUEPRINT_DIR = GHPCFE / "templates" / "blueprint"

SPECIAL = 'a"b\\c\n- id: x # \'&\' $(vars.region) ${y}'

# Outputs that need no quoting: numbers, booleans, names and YAML built by
# clusterinfo.py, and values from the server configuration.
PLAIN_OUTPUTS = {
    "artifact_registry_yaml | safe",
    "cloudsql_yaml | safe",
    "cluster.controller_disk_size",
    "cluster.enable_slurm_auth | lower",
    "cluster.id",
    "cluster.login_node_disk_size",
    "cluster.num_login_nodes",
    "cluster.use_bigquery",
    "controller_image_yaml | safe",
    "controller_sa",
    "controller_uses | safe",
    "disk_index",
    "filesystems_yaml | safe",
    "login_image_yaml | safe",
    "login_sa",
    "part.GPU_per_node",
    "part.additional_disk_auto_delete",
    "part.additional_disk_size",
    "part.boot_disk_size",
    "part.dynamic_node_count",
    "part.enable_placement",
    "part.exclusive",
    "part.static_node_count",
    "part_id",
    "partitions_yaml | safe",
    "registry_id",
    "startup_bucket",
    "state_bucket",
    "state_prefix",
    "storage_id",
    "use_upstream_credentials",
    "uses_str",
}


def _module(name, **attrs):
    mod = types.ModuleType(name)
    mod.__path__ = []
    vars(mod).update(attrs)
    return mod


def _load(name, path, stubs=None):
    with mock.patch.dict(sys.modules, stubs or {}):
        spec = importlib.util.spec_from_file_location(name, path)
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)
    return mod


utils = _load("ofe_bp_utils", CLUSTER_MANAGER / "utils.py")


def _rfc1035_validator(max_length, message):
    """Stand-in for models.RFC1035Validator, which needs Django."""

    def validate(value):
        pattern = rf"[a-z]([-a-z0-9]{{0,{max_length - 2}}}[a-z0-9])?"
        if not re.fullmatch(pattern, str(value)):
            raise ValueError(message)

    return validate


def _load_yaml_str():
    library = mock.Mock(filter=lambda func: func)
    return _load(
        "ofe_bp.templatetags.yaml_extras",
        GHPCFE / "templatetags" / "yaml_extras.py",
        {
            "django": _module(
                "django", template=mock.Mock(Library=lambda: library)
            ),
            "django.utils": _module("django.utils"),
            "django.utils.safestring": _module(
                "django.utils.safestring", mark_safe=str
            ),
            "ofe_bp": _module("ofe_bp"),
            "ofe_bp.templatetags": _module("ofe_bp.templatetags"),
            "ofe_bp.cluster_manager": _module(
                "ofe_bp.cluster_manager", utils=utils
            ),
        },
    ).yaml_str


def _load_vpc():
    return _load(
        "ofe_bp.cluster_manager.vpc",
        CLUSTER_MANAGER / "vpc.py",
        {
            "ofe_bp": _module("ofe_bp"),
            "ofe_bp.cluster_manager": _module(
                "ofe_bp.cluster_manager", utils=utils
            ),
            "ofe_bp.models": _module(
                "ofe_bp.models",
                RFC1035Validator=_rfc1035_validator,
                VirtualNetwork=object,
                VirtualSubnet=object,
            ),
        },
    )


def _load_clusterinfo(validator):
    names = (
        "django",
        "django.core",
        "django.core.exceptions",
        "django.template",
        "django.utils",
        "google",
        "google.api_core",
        "google.api_core.exceptions",
        "website",
        "website.settings",
        "ofe_bp",
        "ofe_bp.cluster_manager",
    )
    return _load(
        "ofe_bp.cluster_manager.clusterinfo",
        CLUSTER_MANAGER / "clusterinfo.py",
        {
            **{name: mock.MagicMock() for name in names},
            "ofe_bp.models": mock.MagicMock(no_line_breaks_validator=validator),
        },
    )


class MountFieldTests(unittest.TestCase):
    """Mount fields may not hold line breaks."""

    @classmethod
    def setUpClass(cls):
        cls.tree = ast.parse((GHPCFE / "models.py").read_text(encoding="utf-8"))
        (call,) = (
            node.value
            for node in cls.tree.body
            if isinstance(node, ast.Assign)
            and node.targets[0].id == "no_line_breaks_validator"
        )
        cls.options = {k.arg: ast.literal_eval(k.value) for k in call.keywords}

    def _validate(self, value):
        """Apply the model validator's options as RegexValidator does."""
        found = bool(re.search(self.options["regex"], str(value)))
        if found == self.options["inverse_match"]:
            raise ValueError(self.options["message"])

    def test_model_fields_use_validator(self):
        fields = {
            (cls.name, node.targets[0].id)
            for cls in self.tree.body
            if isinstance(cls, ast.ClassDef)
            for node in cls.body
            if isinstance(node, ast.Assign)
            and "no_line_breaks_validator" in ast.unparse(node.value)
        }
        self.assertEqual(
            fields,
            {
                ("Filesystem", "hostname_or_ip"),
                ("FilesystemExport", "export_name"),
                ("MountPoint", "mount_options"),
                ("MountPoint", "mount_path"),
                ("WorkbenchMountPoint", "mount_path"),
            },
        )

    def test_saved_rows_are_checked(self):
        module = _load_clusterinfo(self._validate)
        good = {
            "server_name": "10.0.0.2",
            "export_name": "/share",
            "mount_path": "/data",
            "mount_options": "",
        }
        for changes, accepted in (
            ({}, True),
            ({"server_name": None}, True),
            *(({key: "a\nb"}, False) for key in good),
            *(({key: "a\r"}, False) for key in good),
        ):
            with self.subTest(changes=changes):
                row = {**good, **changes}
                mount = mock.Mock(id=1, fstype_name="nfs", **row)
                mount.export = mock.Mock(**row)
                info = module.ClusterInfo.__new__(module.ClusterInfo)
                info.env = mock.Mock()
                render = info.env.get_template.return_value.render
                render.return_value = ""
                info.cluster = mock.MagicMock()
                info.cluster.mount_points.order_by.return_value = [mount]
                info.cluster.shared_fs.exports.all.return_value = []
                if accepted:
                    info._prepare_ghpc_filesystems()
                    render.assert_called_once()
                else:
                    with self.assertRaisesRegex(ValueError, "line breaks"):
                        info._prepare_ghpc_filesystems()
                    render.assert_not_called()


class BlueprintTemplateTests(unittest.TestCase):
    """Strings reach the blueprint as quoted YAML scalars."""

    def test_yaml_str(self):
        yaml_str = _load_yaml_str()
        for value, expected in (
            ("plain", "plain"),
            ("123", "123"),
            ("a" * 200 + " b", "a" * 200 + " b"),
            (SPECIAL, SPECIAL.replace("$(", "\\$(")),
            ("((var.x))", "\\((var.x))"),
            ("", None),
            (None, None),
        ):
            with self.subTest(value=value):
                text = yaml_str(value)
                self.assertNotIn("\n", text)
                self.assertEqual(yaml.safe_load(f"k: {text}"), {"k": expected})

    def test_string_outputs_use_yaml_str(self):
        for path in BLUEPRINT_DIR.glob("*.yaml.j2"):
            text = re.sub(
                r"{% filter yaml_str %}.*?{% endfilter %}", "", path.read_text()
            )
            for output in re.findall(r"{{ (.*?) }}", text):
                with self.subTest(template=path.name, output=output):
                    if not output.endswith(" | yaml_str"):
                        self.assertIn(output, PLAIN_OUTPUTS)

    def test_filesystem_settings_round_trip(self):
        yaml_str = _load_yaml_str()
        text = (BLUEPRINT_DIR / "filesystem_config.yaml.j2").read_text()
        text = text.split("{% load yaml_extras %}")[1]
        text = text.replace("{{ storage_id }}", "mount_num_1")
        text = re.sub(r"{{ \w+ \| yaml_str }}", lambda _: yaml_str(SPECIAL), text)
        (module,) = yaml.safe_load(text)
        self.assertEqual(module["id"], "mount_num_1")
        self.assertEqual(
            module["settings"],
            dict.fromkeys(
                ("server_ip", "remote_mount", "local_mount", "mount_options", "fs_type"),
                SPECIAL.replace("$(", "\\$("),
            ),
        )


class VpcTerraformFilesTests(unittest.TestCase):
    """Network files hold the stored values and nothing else."""

    def _create(self, base, **attrs):
        source = base / "infrastructure_files" / "vpc_tf" / "GCP"
        source.mkdir(parents=True)
        (source / "main.tf").touch()
        config = {"baseDir": base, "server": {}}
        vpc = types.SimpleNamespace(
            id=4,
            cloud_provider="GCP",
            cloud_region="us-central1",
            cloud_zone=None,
            cloud_credential=types.SimpleNamespace(
                detail=json.dumps({"project_id": "my-project"})
            ),
            **attrs,
        )
        with mock.patch.multiple(
            utils,
            load_config=lambda: config,
            terraform_state_prefix=mock.DEFAULT,
            write_backend_tf=mock.DEFAULT,
            run_terraform=mock.DEFAULT,
        ):
            _load_vpc().create_vpc(vpc)

    def test_tfvars_are_json(self):
        with tempfile.TemporaryDirectory() as tmp:
            self._create(Path(tmp), is_managed=True, cloud_id=None)
            target = Path(tmp) / "vpcs" / "vpc_4"
            self.assertEqual(
                json.loads((target / "terraform.tfvars.json").read_text()),
                {"region": "us-central1", "zone": None, "project": "my-project"},
            )
            self.assertFalse((target / "vpc.tf").exists())

    def test_imported_network_name_is_quoted(self):
        with tempfile.TemporaryDirectory() as tmp:
            self._create(Path(tmp), is_managed=False, cloud_id="my-vpc")
            text = (Path(tmp) / "vpcs" / "vpc_4" / "vpc.tf").read_text()
            self.assertIn('name = "my-vpc"', text)

    def test_other_network_names_are_rejected(self):
        for cloud_id in ('a"\n}', "${var.region}", "", None):
            with self.subTest(cloud_id=cloud_id):
                with tempfile.TemporaryDirectory() as tmp:
                    with self.assertRaises(ValueError):
                        self._create(Path(tmp), is_managed=False, cloud_id=cloud_id)
                    self.assertFalse(
                        (Path(tmp) / "vpcs" / "vpc_4" / "vpc.tf").exists()
                    )


if __name__ == "__main__":
    unittest.main()
