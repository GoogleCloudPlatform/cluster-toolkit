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
import html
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


class _SafeStr(str):
    """Stand-in for Django's SafeString returned by mark_safe."""


class _ValidationError(Exception):
    """Stand-in for Django's ValidationError."""

    def __init__(self, message):
        super().__init__(message)
        self.message = message

    def __str__(self):
        return repr([self.message])


def _load_yaml_str():
    registered = {}
    library = mock.Mock(
        filter=lambda func: registered.setdefault(func.__name__, func)
    )
    mod = _load(
        "ofe_bp.templatetags.yaml_extras",
        GHPCFE / "templatetags" / "yaml_extras.py",
        {
            "django": _module(
                "django", template=mock.Mock(Library=lambda: library)
            ),
            "django.utils": _module("django.utils"),
            "django.utils.safestring": _module(
                "django.utils.safestring", mark_safe=_SafeStr
            ),
            "ofe_bp": _module("ofe_bp"),
            "ofe_bp.templatetags": _module("ofe_bp.templatetags"),
            "ofe_bp.cluster_manager": _module(
                "ofe_bp.cluster_manager", utils=utils
            ),
        },
    )
    assert mod.register is library
    assert "yaml_str" in registered
    return registered["yaml_str"]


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


def _load_clusterinfo(no_whitespace_or_control, no_leading_hyphen):
    names = (
        "django",
        "django.core",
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
            "django.core.exceptions": _module(
                "django.core.exceptions",
                ValidationError=_ValidationError,
            ),
            "ofe_bp.models": mock.MagicMock(
                no_whitespace_or_control_validator=no_whitespace_or_control,
                no_leading_hyphen_validator=no_leading_hyphen,
            ),
        },
    )


class MountFieldTests(unittest.TestCase):
    """Mount fields may not hold whitespace, control characters, or leading hyphens."""

    @classmethod
    def setUpClass(cls):
        cls.tree = ast.parse((GHPCFE / "models.py").read_text(encoding="utf-8"))
        cls.validators = {}
        for name in (
            "no_whitespace_or_control_validator",
            "no_leading_hyphen_validator",
        ):
            (call,) = (
                node.value
                for node in cls.tree.body
                if isinstance(node, ast.Assign) and node.targets[0].id == name
            )
            cls.validators[name] = {
                k.arg: ast.literal_eval(k.value) for k in call.keywords
            }

    def _make_validator(self, name):
        """Apply a model validator's options as RegexValidator does."""
        options = self.validators[name]

        def validate(value):
            found = bool(re.search(options["regex"], str(value)))
            if found == options["inverse_match"]:
                raise _ValidationError(options["message"])

        return validate

    def _fields_with_validator(self, validator_name):
        return {
            (cls.name, node.targets[0].id)
            for cls in self.tree.body
            if isinstance(cls, ast.ClassDef)
            for node in cls.body
            if isinstance(node, ast.Assign)
            and validator_name in ast.unparse(node.value)
        }

    def test_model_fields_use_validator(self):
        self.assertEqual(
            self._fields_with_validator("no_whitespace_or_control_validator"),
            {
                ("Filesystem", "hostname_or_ip"),
                ("FilesystemExport", "export_name"),
                ("MountPoint", "mount_options"),
                ("MountPoint", "mount_path"),
                ("WorkbenchMountPoint", "mount_path"),
            },
        )
        self.assertEqual(
            self._fields_with_validator("no_leading_hyphen_validator"),
            {
                ("Filesystem", "hostname_or_ip"),
                ("MountPoint", "mount_path"),
                ("WorkbenchMountPoint", "mount_path"),
            },
        )

    def test_saved_rows_are_checked(self):
        module = _load_clusterinfo(
            self._make_validator("no_whitespace_or_control_validator"),
            self._make_validator("no_leading_hyphen_validator"),
        )
        good = {
            "server_name": "10.0.0.2",
            "export_name": "/share",
            "mount_path": "/data",
            "mount_options": "",
        }
        context_keys = {
            "server_name": "server_ip",
            "export_name": "remote_mount",
            "mount_path": "local_mount",
            "mount_options": "mount_options",
        }
        cases = [
            ({}, None),
            ({"server_name": None}, None),
            ({"mount_options": "rw,hard"}, None),
            *(
                (
                    {key: bad},
                    rf"^Mount 1 \({context_keys[key]}\): Mount fields must not contain whitespace or control",
                )
                for key in good
                for bad in ("a\nb", "a\r", "a b", "a\tb", "a\x00b")
            ),
            *(
                (
                    {key: "-o"},
                    rf"^Mount 1 \({context_keys[key]}\): Field must not start with '-'",
                )
                for key in ("server_name", "mount_path")
            ),
        ]
        for changes, expected_error in cases:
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
                if expected_error is None:
                    info._prepare_ghpc_filesystems()
                    render.assert_called_once()
                    self.assertEqual(
                        render.call_args.args[0]["server_ip"], row["server_name"]
                    )
                else:
                    with self.assertRaisesRegex(ValueError, expected_error):
                        info._prepare_ghpc_filesystems()
                    render.assert_not_called()

        with self.subTest(shared_fs=True):
            mount = mock.Mock(id=1, fstype_name="nfs", **good)
            mount.export = mock.Mock(**good)
            info = module.ClusterInfo.__new__(module.ClusterInfo)
            info.env = mock.Mock()
            render = info.env.get_template.return_value.render
            render.return_value = ""
            info.cluster = mock.MagicMock()
            info.cluster.mount_points.order_by.return_value = [mount]
            info.cluster.shared_fs.exports.all.return_value = [mount.export]
            info._prepare_ghpc_filesystems()
            render.assert_called_once()
            self.assertEqual(render.call_args.args[0]["server_ip"], "$controller")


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
                if expected is not None:
                    self.assertIsInstance(text, _SafeStr)
                self.assertEqual(yaml.safe_load(f"k: {text}"), {"k": expected})

    def test_string_outputs_use_yaml_str(self):
        for path in BLUEPRINT_DIR.glob("*.yaml.j2"):
            text = re.sub(
                r"{% filter yaml_str %}.*?{% endfilter %}", "", path.read_text()
            )
            for output in re.findall(r"\{\{\s*(.*?)\s*\}\}", text):
                with self.subTest(template=path.name, output=output):
                    if not output.endswith(" | yaml_str"):
                        self.assertIn(output, PLAIN_OUTPUTS)

    @staticmethod
    def _expected(key):
        return f"{key}:{SPECIAL.replace('$(', '\\$(')}"

    @staticmethod
    def _subst_yaml_str(text, yaml_str, overrides=None):
        overrides = overrides or {}

        def val(expr):
            key = expr.strip()
            return overrides[key] if key in overrides else f"{key}:{SPECIAL}"

        text = re.sub(
            r"\{% autoescape off %\}\{% filter yaml_str %\}(.*?)\{% endfilter %\}\{% endautoescape %\}",
            lambda m: yaml_str(
                re.sub(
                    r"\{\{\s*(.*?)\s*\}\}", lambda v: val(v.group(1)), m.group(1)
                )
            ),
            text,
        )
        text = re.sub(
            r"\{% filter yaml_str %\}(.*?)\{% endfilter %\}",
            lambda m: yaml_str(
                re.sub(
                    r"\{\{\s*(.*?)\s*\}\}",
                    lambda v: html.escape(val(v.group(1)), quote=True),
                    m.group(1),
                )
            ),
            text,
        )
        return re.sub(
            r"\{\{\s*([^}|]+?)\s*\|\s*yaml_str\s*\}\}",
            lambda m: yaml_str(val(m.group(1))),
            text,
        )

    def test_filesystem_settings_round_trip(self):
        yaml_str = _load_yaml_str()
        template = (
            (BLUEPRINT_DIR / "filesystem_config.yaml.j2")
            .read_text()
            .split("{% load yaml_extras %}")[1]
            .replace("{{ storage_id }}", "mount_num_1")
        )
        for server_ip, overrides in (
            (SPECIAL, {}),
            (None, {}),
            ("", {}),
            (SPECIAL, {"mount_options": ""}),
        ):
            with self.subTest(server_ip=server_ip, overrides=overrides):
                text = re.sub(
                    r"\{% if server_ip %\}(.*?)\{% endif %\}",
                    lambda m, ip=server_ip: m.group(1) if ip else "",
                    template,
                    flags=re.S,
                )
                text = self._subst_yaml_str(text, yaml_str, overrides=overrides)
                (module,) = yaml.safe_load(text)
                self.assertEqual(module["id"], "mount_num_1")
                expected_settings = {
                    k: (None if overrides.get(k) == "" else self._expected(k))
                    for k in (
                        "remote_mount",
                        "local_mount",
                        "mount_options",
                        "fs_type",
                    )
                }
                if server_ip:
                    expected_settings["server_ip"] = self._expected("server_ip")
                self.assertEqual(module["settings"], expected_settings)

    def test_artifact_registry_settings_round_trip(self):
        yaml_str = _load_yaml_str()
        text = (BLUEPRINT_DIR / "artifact_registry_config.yaml.j2").read_text()
        text = text.split("{% load yaml_extras %}")[1]
        text = text.replace('{% if repo_mode == "REMOTE_REPOSITORY" %}', "")
        text = text.replace(
            "{% if use_public_repository == True %}repo_public_repository: DOCKER_HUB{% else %}",
            "",
        )
        text = text.replace("{% if use_upstream_credentials == True %}", "")
        text = text.replace("{% endif %}", "")
        text = text.replace("{{ registry_id }}", "ar_1")
        text = text.replace("{{ use_upstream_credentials }}", "true")
        text = self._subst_yaml_str(text, yaml_str)
        (module,) = yaml.safe_load(text)
        self.assertEqual(module["id"], "ar_1")
        self.assertEqual(
            module["settings"],
            {
                "repo_mode": self._expected("repo_mode"),
                "format": self._expected("format"),
                "use_upstream_credentials": True,
                "repo_mirror_url": self._expected("repo_mirror_url"),
                "repo_username": self._expected("repo_username"),
                "repo_password": self._expected("repo_password"),
            },
        )

    def test_cloudsql_settings_round_trip(self):
        yaml_str = _load_yaml_str()
        text = (BLUEPRINT_DIR / "cloudsql_config.yaml.j2").read_text()
        text = text.split("{% load yaml_extras %}")[1]
        text = self._subst_yaml_str(text, yaml_str)
        (module,) = yaml.safe_load(text)
        self.assertEqual(
            module["settings"]["sql_instance_name"],
            f"sql-{self._expected('cluster_id')}",
        )

    def test_cluster_config_round_trip(self):
        yaml_str = _load_yaml_str()
        text = (BLUEPRINT_DIR / "cluster_config.yaml.j2").read_text()
        text = text.split("{% load yaml_extras %}")[1]
        text = text.replace("{% if artifact_registry_yaml %}", "")
        text = text.replace("{% endif %}", "")
        text = self._subst_yaml_str(text, yaml_str)
        for token, value in (
            ("{{ state_bucket }}", "state-bkt"),
            ("{{ state_prefix }}", "clusters/1"),
            ("{{ cluster.use_bigquery }}", "false"),
            ("{{ artifact_registry_yaml | safe }}", ""),
            ("{{ filesystems_yaml | safe }}", ""),
            ("{{ controller_sa }}", "ctrl-sa"),
            ("{{ login_sa }}", "login-sa"),
            ("{{ partitions_yaml | safe }}", ""),
            ("{{ cloudsql_yaml | safe }}", ""),
            ("{{ cluster.enable_slurm_auth | lower }}", "true"),
            ("{{ cluster.controller_disk_size }}", "100"),
            ("{{ controller_image_yaml | safe }}", ""),
            ("{{ startup_bucket }}", "startup-bkt"),
            ("{{ cluster.id }}", "1"),
            ("{{ controller_uses | safe }}", ""),
            ("{{ cluster.num_login_nodes }}", "1"),
            ("{{ cluster.login_node_disk_size }}", "100"),
            ("{{ login_image_yaml | safe }}", ""),
        ):
            text = text.replace(token, value)
        doc = yaml.safe_load(text)
        self.assertEqual(
            doc["blueprint_name"], self._expected("cluster.cloud_id")
        )
        self.assertEqual(
            doc["vars"]["project_id"], self._expected("project_id")
        )
        self.assertEqual(
            doc["vars"]["deployment_name"], self._expected("cluster.cloud_id")
        )
        self.assertEqual(
            doc["vars"]["region"], self._expected("cluster.cloud_region")
        )
        self.assertEqual(
            doc["vars"]["zone"], self._expected("cluster.cloud_zone")
        )
        self.assertEqual(
            doc["vars"]["labels"]["created_by"], self._expected("site_name")
        )
        modules = {m["id"]: m for m in doc["deployment_groups"][0]["modules"]}
        self.assertEqual(
            modules["hpc_network"]["settings"]["network_name"],
            self._expected("cluster.subnet.vpc.cloud_id"),
        )
        self.assertEqual(
            modules["hpc_network"]["settings"]["subnetwork_name"],
            self._expected("cluster.subnet.cloud_id"),
        )
        self.assertEqual(
            modules["slurm_controller"]["settings"]["machine_type"],
            self._expected("cluster.controller_instance_type"),
        )
        self.assertEqual(
            modules["slurm_controller"]["settings"]["disk_type"],
            self._expected("cluster.controller_disk_type"),
        )
        self.assertEqual(
            modules["slurm_login"]["settings"]["subnetwork_self_link"],
            f"projects/{self._expected('cluster.project_id')}"
            f"/regions/{self._expected('cluster.cloud_region')}"
            f"/subnetworks/{self._expected('cluster.subnet.cloud_id')}",
        )
        self.assertEqual(
            modules["slurm_login"]["settings"]["machine_type"],
            self._expected("cluster.login_node_instance_type"),
        )
        self.assertEqual(
            modules["slurm_login"]["settings"]["disk_type"],
            self._expected("cluster.login_node_disk_type"),
        )

    def test_partition_config_round_trip(self):
        yaml_str = _load_yaml_str()
        text = (BLUEPRINT_DIR / "partition_config.yaml.j2").read_text()
        text = text.split("{% load yaml_extras %}")[1]
        text = text.replace(
            "{% if part.enable_tier1_networking %}tier_1_enabled{% else %}platform_default{% endif %}",
            "tier_1_enabled",
        )
        text = text.replace(
            '{% if part.image.source_image_family != "Imported" %}image-{% endif %}',
            "image-",
        )
        text = re.sub(
            r"\{% else %\}\n\s+family: aci-cpu-rocky-linux-9-slurm-2605-amd64\n\s+project: advanced-compute-images\n",
            "",
            text,
        )
        text = self._subst_yaml_str(text, yaml_str)
        text = re.sub(r"\{%\s*(?:if|for|endif|endfor)[^%]*%\}", "", text)
        for token, value in (
            ("{{ part_id }}", "part_1"),
            ("{{ part.exclusive }}", "false"),
            ("{{ uses_str }}", "  - hpc_network"),
            ("{{ part.enable_placement }}", "false"),
            ("{{ part.dynamic_node_count }}", "2"),
            ("{{ part.static_node_count }}", "0"),
            ("{{ part.boot_disk_size }}", "50"),
            ("{{ disk_index }}", "0"),
            ("{{ part.additional_disk_size }}", "100"),
            ("{{ part.additional_disk_auto_delete }}", "true"),
            ("{{ part.GPU_per_node }}", "1"),
            ("{{ startup_bucket }}", "startup-bkt"),
            ("{{ cluster.id }}", "1"),
        ):
            text = text.replace(token, value)
        part_mod, nodeset_mod = yaml.safe_load(text)
        self.assertEqual(
            part_mod["settings"]["partition_name"], self._expected("part.name")
        )
        settings = nodeset_mod["settings"]
        self.assertEqual(
            settings["subnetwork_self_link"],
            f"projects/{self._expected('cluster.project_id')}"
            f"/regions/{self._expected('cluster.cloud_region')}"
            f"/subnetworks/{self._expected('cluster.subnet.cloud_id')}",
        )
        self.assertEqual(
            settings["reservation_name"],
            f"projects/{self._expected('cluster.project_id')}"
            f"/reservations/{self._expected('part.reservation_name')}",
        )
        self.assertEqual(
            settings["instance_image"],
            {
                "family": f"image-{self._expected('part.image.family')}",
                "project": self._expected("cluster.project_id"),
            },
        )
        self.assertEqual(
            settings["machine_type"], self._expected("part.machine_type")
        )
        self.assertEqual(
            settings["disk_type"], self._expected("part.boot_disk_type")
        )
        self.assertEqual(
            settings["additional_disks"][0]["disk_type"],
            self._expected("part.additional_disk_type"),
        )
        self.assertEqual(
            settings["guest_accelerator"][0]["type"],
            self._expected("part.GPU_type"),
        )


class VpcTerraformFilesTests(unittest.TestCase):
    """Network files hold the stored values and nothing else."""

    def _create(
        self,
        base,
        *,
        cloud_region="us-central1",
        project_id="my-project",
        run_terraform=None,
        **attrs,
    ):
        source = base / "infrastructure_files" / "vpc_tf" / "GCP"
        source.mkdir(parents=True)
        (source / "main.tf").touch()
        config = {"baseDir": base, "server": {}}
        vpc = types.SimpleNamespace(
            id=4,
            cloud_provider="GCP",
            cloud_region=cloud_region,
            cloud_zone=None,
            cloud_credential=types.SimpleNamespace(
                detail=json.dumps({"project_id": project_id})
            ),
            **attrs,
        )
        with mock.patch.multiple(
            utils,
            load_config=lambda: config,
            terraform_state_prefix=mock.DEFAULT,
            write_backend_tf=mock.DEFAULT,
            run_terraform=run_terraform if run_terraform is not None else mock.DEFAULT,
        ):
            _load_vpc().create_vpc(vpc)

    def test_tfvars_are_json(self):
        cloud_region = 'us-central1"\n${var.x}'
        project_id = 'my-project"\n${var.y}'
        with tempfile.TemporaryDirectory() as tmp:
            self._create(
                Path(tmp),
                cloud_region=cloud_region,
                project_id=project_id,
                is_managed=True,
                cloud_id=None,
            )
            target = Path(tmp) / "vpcs" / "vpc_4"
            self.assertEqual(
                json.loads((target / "terraform.tfvars.json").read_text()),
                {"region": cloud_region, "zone": None, "project": project_id},
            )
            self.assertFalse((target / "terraform.tfvars").exists())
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
                    run_terraform = mock.Mock()
                    with self.assertRaisesRegex(
                        ValueError, "Invalid VPC network name"
                    ):
                        self._create(
                            Path(tmp),
                            is_managed=False,
                            cloud_id=cloud_id,
                            run_terraform=run_terraform,
                        )
                    run_terraform.assert_not_called()
                    self.assertFalse((Path(tmp) / "vpcs" / "vpc_4").exists())

    def test_generate_vpc_tf_datablock_rejects_other_network_names(self):
        vpc_mod = _load_vpc()
        for cloud_id in ('a"\n}', "${var.region}", "", None):
            with self.subTest(cloud_id=cloud_id):
                with tempfile.TemporaryDirectory() as tmp:
                    vpc = types.SimpleNamespace(
                        id=4, cloud_provider="GCP", cloud_id=cloud_id
                    )
                    with self.assertRaisesRegex(
                        ValueError, "Invalid VPC network name"
                    ):
                        vpc_mod.generate_vpc_tf_datablock(vpc, Path(tmp))
                    self.assertFalse((Path(tmp) / "vpc.tf").exists())


if __name__ == "__main__":
    unittest.main()
