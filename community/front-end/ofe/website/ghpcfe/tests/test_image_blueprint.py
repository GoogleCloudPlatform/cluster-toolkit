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

"""Tests for YAML serialization and input validation in image blueprints.

Importable without Django so bare root `pytest` pre-commit hooks can collect
and run this module without DJANGO_SETTINGS_MODULE.
"""

import ast
import importlib.util
import json
import sys
import tempfile
import types
import unittest
from pathlib import Path
from unittest import mock

import yaml

OFE_DIR = Path(__file__).resolve().parents[3]
CLUSTER_MANAGER = OFE_DIR / "website" / "ghpcfe" / "cluster_manager"


def _load_module(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _load_image_module():
    """Import cluster_manager/image.py without Django or google-cloud SDKs."""
    utils = _load_module(
        "ofe_img_test_utils", CLUSTER_MANAGER / "utils.py"
    )
    image_startup = _load_module(
        "ofe_img_test_startup", CLUSTER_MANAGER / "image_startup.py"
    )

    pkg = types.ModuleType("ofe_img_stub")
    pkg.__path__ = []
    manager = types.ModuleType("ofe_img_stub.cluster_manager")
    manager.__path__ = []
    manager.utils = utils
    manager.image_startup = image_startup

    django_mod = types.ModuleType("django")
    django_conf = types.ModuleType("django.conf")
    django_conf.settings = types.SimpleNamespace(MEDIA_ROOT="/var/ofe/media")

    google_mod = types.ModuleType("google")
    google_api_core = types.ModuleType("google.api_core")
    google_exceptions = types.ModuleType("google.api_core.exceptions")
    google_exceptions.NotFound = type("NotFound", (Exception,), {})
    google_cloud = types.ModuleType("google.cloud")
    google_cloud.compute_v1 = mock.MagicMock()
    google_oauth2 = types.ModuleType("google.oauth2")
    google_service_account = types.ModuleType("google.oauth2.service_account")
    google_service_account.Credentials = mock.MagicMock()
    google_oauth2.service_account = google_service_account

    stubs = {
        "ofe_img_stub": pkg,
        "ofe_img_stub.cluster_manager": manager,
        "ofe_img_stub.cluster_manager.utils": utils,
        "ofe_img_stub.cluster_manager.image_startup": image_startup,
        "django": django_mod,
        "django.conf": django_conf,
        "google": google_mod,
        "google.api_core": google_api_core,
        "google.api_core.exceptions": google_exceptions,
        "google.cloud": google_cloud,
        "google.oauth2": google_oauth2,
        "google.oauth2.service_account": google_service_account,
    }
    with mock.patch.dict(sys.modules, stubs):
        spec = importlib.util.spec_from_file_location(
            "ofe_img_stub.cluster_manager.image",
            CLUSTER_MANAGER / "image.py",
        )
        module = importlib.util.module_from_spec(spec)
        sys.modules[spec.name] = module
        spec.loader.exec_module(module)
    return module, utils


image_mod, utils_mod = _load_image_module()


def _make_image(scripts=(), **overrides):
    img = mock.MagicMock()
    img.id = 7
    img.name = "rocky9-custom"
    img.family = "rocky9-family"
    img.cloud_region = "europe-west4"
    img.cloud_zone = "europe-west4-a"
    img.source_image_project = "advanced-compute-images"
    img.source_image_family = "aci-cpu-rocky-linux-9-slurm-2605-amd64"
    img.enable_os_login = "TRUE"
    img.block_project_ssh_keys = "FALSE"
    img.cloud_credential.detail = json.dumps({"project_id": "test-project"})
    img.startup_script.all.return_value = list(scripts)
    for key, val in overrides.items():
        if key == "project_id":
            img.cloud_credential.detail = json.dumps({"project_id": val})
        else:
            setattr(img, key, val)
    return img


def _make_script(script_type="shell", name="setup.sh", rel_path="startup-scripts/setup.sh"):
    script = mock.MagicMock()
    script.type = script_type
    script.name = name
    script.content.name = rel_path
    return script


def _render_blueprint(img, bucket="state-bucket", prefix="ns/images/image_7"):
    with tempfile.TemporaryDirectory() as tmp:
        base_dir = Path(tmp)
        with mock.patch.object(
            utils_mod, "load_config", return_value={"baseDir": base_dir}
        ), mock.patch.object(
            utils_mod, "get_terraform_state_bucket", return_value=bucket
        ), mock.patch.object(
            utils_mod, "terraform_state_prefix", return_value=prefix
        ):
            backend = image_mod.ImageBackend(img)
            backend.image_dir.mkdir(parents=True, exist_ok=True)
            backend._create_blueprint()
            raw_yaml = (backend.image_dir / "image.yaml").read_text(encoding="utf-8")
    return raw_yaml, yaml.safe_load(raw_yaml)


class ImageBlueprintGenerationTests(unittest.TestCase):
    """Valid blueprints render expected structure, backend, and runners."""

    EXPECTED_VAR_KEYS = {
        "project_id",
        "deployment_name",
        "region",
        "zone",
        "network_name",
        "subnetwork_name",
        "image_name",
        "image_family",
    }
    EXPECTED_CUSTOM_IMAGE_SETTINGS = {
        "source_image_project_id",
        "source_image_family",
        "disk_size",
        "image_family",
        "state_timeout",
        "zone",
        "image_storage_locations",
        "metadata",
    }

    def test_valid_blueprint_without_scripts(self):
        _, doc = _render_blueprint(_make_image())
        self.assertEqual(doc["blueprint_name"], "image_7")
        self.assertEqual(
            doc["terraform_backend_defaults"],
            {
                "type": "gcs",
                "configuration": {
                    "bucket": "state-bucket",
                    "prefix": "ns/images/image_7",
                },
            },
        )
        self.assertEqual(set(doc["vars"].keys()), self.EXPECTED_VAR_KEYS)
        self.assertEqual(doc["vars"]["image_name"], "image-rocky9-custom")
        self.assertEqual(doc["vars"]["image_family"], "image-rocky9-family")

        self.assertEqual(len(doc["deployment_groups"]), 2)
        builder, packer = doc["deployment_groups"]
        self.assertEqual(builder["group"], "builder-env")
        self.assertEqual(
            builder["modules"][0]["settings"]["network_name"],
            "$(vars.network_name)",
        )
        self.assertEqual(builder["modules"][1]["settings"]["runners"], [])
        self.assertEqual(builder["modules"][1]["outputs"], ["startup_script"])

        self.assertEqual(packer["group"], "packer-image")
        custom_mod = packer["modules"][0]
        self.assertEqual(custom_mod["kind"], "packer")
        self.assertEqual(
            set(custom_mod["settings"].keys()),
            self.EXPECTED_CUSTOM_IMAGE_SETTINGS,
        )
        self.assertEqual(
            custom_mod["settings"]["source_image_project_id"],
            ["advanced-compute-images"],
        )
        self.assertEqual(
            custom_mod["settings"]["source_image_family"],
            "aci-cpu-rocky-linux-9-slurm-2605-amd64",
        )
        self.assertEqual(custom_mod["settings"]["disk_size"], 50)
        self.assertEqual(
            custom_mod["settings"]["image_family"], "$(vars.image_family)"
        )
        self.assertEqual(custom_mod["settings"]["zone"], "$(vars.zone)")
        self.assertEqual(
            custom_mod["settings"]["image_storage_locations"], ["europe-west4"]
        )
        # Must remain strings (map(string) in custom-image), not YAML booleans.
        self.assertEqual(
            custom_mod["settings"]["metadata"],
            {"enable-oslogin": "TRUE", "block-project-ssh-keys": "FALSE"},
        )

    def test_valid_blueprint_with_multiple_scripts(self):
        scripts = [
            _make_script("shell", "first.sh", "startup-scripts/first.sh"),
            _make_script(
                "ansible-local", "play.yml", "startup-scripts/play.yml"
            ),
        ]
        _, doc = _render_blueprint(_make_image(scripts=scripts))
        runners = doc["deployment_groups"][0]["modules"][1]["settings"]["runners"]
        self.assertEqual(
            runners,
            [
                {
                    "type": "shell",
                    "destination": "first.sh",
                    "source": "/var/ofe/media/startup-scripts/first.sh",
                },
                {
                    "type": "ansible-local",
                    "destination": "play.yml",
                    "source": "/var/ofe/media/startup-scripts/play.yml",
                },
            ],
        )


class ImageBlueprintEscapingTests(unittest.TestCase):
    """Special characters, newlines, and expression syntax stay literal scalars."""

    def test_special_chars_in_image_fields_stay_scalar(self):
        cases = {
            "source_image_project": "proj]\n      extra_setting: extra_val\n      x: [",
            "source_image_family": "rocky9\n      extra_setting: extra_val",
            "name": "img\n  extra_var: extra_val",
            "family": "fam\n  extra_var: extra_val",
            "cloud_region": 'us-central1"]\n      extra_setting: extra_val\n      y: ["',
            "cloud_zone": "us-central1-a\n  extra_var: extra_val",
            "project_id": "proj\n  extra_var: extra_val",
            "enable_os_login": "TRUE\n        extra_meta: extra_val",
            "block_project_ssh_keys": "FALSE\n      extra_setting: extra_val",
        }
        for field, value in cases.items():
            with self.subTest(field=field):
                _, doc = _render_blueprint(_make_image(**{field: value}))
                self.assertEqual(
                    set(doc["vars"].keys()),
                    ImageBlueprintGenerationTests.EXPECTED_VAR_KEYS,
                )
                self.assertEqual(len(doc["deployment_groups"]), 2)
                custom_settings = doc["deployment_groups"][1]["modules"][0]["settings"]
                self.assertEqual(
                    set(custom_settings.keys()),
                    ImageBlueprintGenerationTests.EXPECTED_CUSTOM_IMAGE_SETTINGS,
                )
                self.assertNotIn("extra_setting", custom_settings)
                self.assertEqual(
                    set(custom_settings["metadata"].keys()),
                    {"enable-oslogin", "block-project-ssh-keys"},
                )

    def test_special_chars_in_startup_script_fields_stay_scalar(self):
        multiline_name = (
            "init.sh\n      - type: shell\n"
            "        destination: other.sh\n        source: /tmp/other.sh"
        )
        multiline_path = (
            "startup-scripts/init.sh\n      - type: shell\n"
            "        destination: other.sh\n        source: /tmp/other.sh"
        )
        script = _make_script("shell", multiline_name, multiline_path)
        _, doc = _render_blueprint(_make_image(scripts=[script]))
        runners = doc["deployment_groups"][0]["modules"][1]["settings"]["runners"]
        self.assertEqual(len(runners), 1)
        self.assertEqual(set(runners[0].keys()), {"type", "destination", "source"})
        self.assertEqual(runners[0]["destination"], multiline_name)
        self.assertEqual(
            runners[0]["source"], f"/var/ofe/media/{multiline_path}"
        )

    def test_escape_bp_expr_edge_cases(self):
        cases = [
            (None, ""),
            (42, "42"),
            (True, "True"),
            ("plain-value", "plain-value"),
            ('$(vars.project_id)', r'\$(vars.project_id)'),
            (r"\$(vars.project_id)", r"\\\$(vars.project_id)"),
            (r"\\$(vars.project_id)", r"\\\\\$(vars.project_id)"),
            ("((vars.project_id))", r"\((vars.project_id))"),
            ("((foo $(bar)))", r"\((foo $(bar)))"),
            (r"\((foo))", r"\((foo))"),
            ("line1\n$(vars.project_id)\nline3", "line1\n\\$(vars.project_id)\nline3"),
        ]
        for raw, expected in cases:
            with self.subTest(raw=raw):
                self.assertEqual(image_mod._escape_bp_expr(raw), expected)

    def test_blueprint_escapes_expressions_in_all_data_fields(self):
        img = _make_image(
            source_image_project="$(vars.project_id)",
            source_image_family="((vars.project_id))",
            cloud_zone=None,
            scripts=[
                _make_script(
                    "shell",
                    "$(vars.region)",
                    "startup-scripts/$(vars.project_id).sh",
                )
            ],
        )
        _, doc = _render_blueprint(
            img,
            bucket="$(vars.project_id)",
            prefix="((vars.project_id))",
        )
        cfg = doc["terraform_backend_defaults"]["configuration"]
        self.assertEqual(cfg["bucket"], r"\$(vars.project_id)")
        self.assertEqual(cfg["prefix"], r"\((vars.project_id))")
        self.assertEqual(doc["vars"]["zone"], "")

        custom_settings = doc["deployment_groups"][1]["modules"][0]["settings"]
        self.assertEqual(
            custom_settings["source_image_project_id"],
            [r"\$(vars.project_id)"],
        )
        self.assertEqual(
            custom_settings["source_image_family"],
            r"\((vars.project_id))",
        )
        # Intentional blueprint variable references remain active.
        self.assertEqual(
            custom_settings["image_family"], "$(vars.image_family)"
        )
        self.assertEqual(custom_settings["zone"], "$(vars.zone)")

        runner = doc["deployment_groups"][0]["modules"][1]["settings"]["runners"][0]
        self.assertEqual(runner["destination"], r"\$(vars.region)")
        self.assertEqual(
            runner["source"], r"/var/ofe/media/startup-scripts/\$(vars.project_id).sh"
        )


class ImageIdentifierValidationTests(unittest.TestCase):
    """GCP identifier validation enforces expected formats and rejects newlines."""

    def test_valid_identifiers_accepted(self):
        valid = [
            ("name", "rocky9-custom"),
            ("name", "2026-build"),
            ("name", "a"),
            ("family", "rocky9-family"),
            ("family", "9-family"),
            ("source_image_family", "aci-cpu-rocky-linux-9-slurm-2605-amd64"),
            ("source_image_project", "advanced-compute-images"),
            ("source_image_project", "example.com:my-project-1"),
            ("cloud_region", "europe-west4"),
            ("cloud_zone", "europe-west4-a"),
            ("cloud_zone", ""),
            ("cloud_zone", None),
        ]
        for field, value in valid:
            with self.subTest(field=field, value=value):
                self.assertIsNone(
                    image_mod.validate_image_identifier(field, value)
                )

    def test_invalid_identifiers_rejected(self):
        invalid = [
            ("name", "valid-name\n"),
            ("name", "UpperCase"),
            ("name", "img\n  extra: true"),
            ("name", "-leading-hyphen"),
            ("name", "trailing-hyphen-"),
            ("family", "fam\n"),
            ("family", "$(vars.project_id)"),
            ("source_image_family", "rocky9\n"),
            ("source_image_family", "rocky9\n      extra: val"),
            ("source_image_family", "((vars.project_id))"),
            ("source_image_family", "9-starts-with-digit"),
            ("source_image_project", "proj]\n      extra: true"),
            ("source_image_project", "my-project\n"),
            ("source_image_project", "my_project"),
            ("source_image_project", "example.com:9bad"),
            ("source_image_project", "a:b:c"),
            ("cloud_region", "us-central1\n"),
            ("cloud_region", 'us-central1"]'),
            ("cloud_zone", "us-central1-a\n"),
            ("cloud_zone", "us-central1-a bad"),
        ]
        for field, value in invalid:
            with self.subTest(field=field, value=value):
                err = image_mod.validate_image_identifier(field, value)
                self.assertIsNotNone(err)
                self.assertIn(field, err)

    def test_unknown_field_raises_value_error(self):
        with self.assertRaises(ValueError):
            image_mod.validate_image_identifier("unknown_field", "val")

    def test_image_form_wires_identifier_validation(self):
        forms_path = OFE_DIR / "website" / "ghpcfe" / "forms.py"
        tree = ast.parse(forms_path.read_text(encoding="utf-8"))
        image_form = next(
            node
            for node in tree.body
            if isinstance(node, ast.ClassDef) and node.name == "ImageForm"
        )
        clean_fn = next(
            (
                node
                for node in image_form.body
                if isinstance(node, ast.FunctionDef) and node.name == "clean"
            ),
            None,
        )
        self.assertIsNotNone(clean_fn, "ImageForm must define clean()")
        src = ast.get_source_segment(forms_path.read_text(encoding="utf-8"), clean_fn)
        self.assertIn("IMAGE_IDENTIFIER_FIELDS", src)
        self.assertIn("validate_image_identifier", src)
        self.assertIn("add_error", src)


if __name__ == "__main__":
    unittest.main()
