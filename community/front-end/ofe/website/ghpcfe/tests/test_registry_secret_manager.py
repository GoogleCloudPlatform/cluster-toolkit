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

"""Unit tests for Secret Manager container registry credentials and blueprint config."""

import importlib.util
import json
import pathlib
import sys
import types
import unittest
from unittest import mock

GHPCFE_DIR = pathlib.Path(__file__).resolve().parents[1]
ADMIN_PATH = GHPCFE_DIR / "admin.py"
FORMS_PATH = GHPCFE_DIR / "forms.py"
CLUSTERINFO_PATH = GHPCFE_DIR / "cluster_manager" / "clusterinfo.py"
UTILS_PATH = GHPCFE_DIR / "cluster_manager" / "utils.py"
ARTIFACT_REGISTRY_TEMPLATE_PATH = (
    GHPCFE_DIR / "templates" / "blueprint" / "artifact_registry_config.yaml.j2"
)

_MODEL_STUB_NAMES = (
    "Application", "ApplicationInstallationLocation", "AuthorisedUser",
    "Benchmark", "C2Callback", "Cluster", "ClusterPartition",
    "ComputeInstance", "ContainerApplication", "ContainerJob",
    "ContainerRegistry", "Credential", "CustomInstallationApplication",
    "Filesystem", "FilesystemExport", "FilesystemImpl",
    "GCPFilestoreFilesystem", "Image", "Job", "MountPoint", "Role",
    "SpackApplication", "StartupScript", "StateNamespace", "Task",
    "User", "VirtualNetwork", "VirtualSubnet", "Workbench",
    "WorkbenchMountPoint", "WorkbenchPreset",
)


class _StubValidationError(Exception):
    """Minimal stand-in for django.forms.ValidationError."""


class _DummyFormBase:
    """Base stand-in for Django ModelForm/Form."""

    class Meta:
        pass

    def __init__(self, cleaned_data=None, instance=None):
        self.cleaned_data = cleaned_data if cleaned_data is not None else {}
        self.instance = instance

    def clean(self):
        return self.cleaned_data


class _DummyField:
    def __init__(self, *args, **kwargs):
        self.args = args
        self.kwargs = kwargs


def _stub_modules(*names):
    """Create a dict of stub packages/modules wired along dotted paths."""
    stubs = {}
    for dotted in names:
        parts = dotted.split(".")
        for idx in range(len(parts)):
            mod_name = ".".join(parts[: idx + 1])
            if mod_name not in stubs:
                mod = types.ModuleType(mod_name)
                if idx < len(parts) - 1:
                    mod.__path__ = []
                stubs[mod_name] = mod
                if idx > 0:
                    setattr(stubs[".".join(parts[:idx])], parts[idx], mod)
    return stubs


def _load_module(name, path):
    """Load a Python module from path and register it in sys.modules."""
    spec = importlib.util.spec_from_file_location(name, path)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


def _load_forms_module():
    """Load ghpcfe/forms.py with lightweight stubs."""
    stubs = _stub_modules(
        "reg_forms_test_pkg.models",
        "reg_forms_test_pkg.cluster_manager",
        "reg_forms_test_pkg.views.view_utils",
        "django.forms",
        "django.contrib.auth.forms",
        "django.db.models",
        "django.utils.html",
        "crispy_forms.helper",
        "crispy_forms.layout",
        "crispy_forms.bootstrap",
    )
    models_mod = stubs["reg_forms_test_pkg.models"]
    for attr in ("RegexValidator", "MinValueValidator", "MaxLengthValidator"):
        setattr(models_mod, attr, _DummyField)
    for model_name in _MODEL_STUB_NAMES:
        setattr(models_mod, model_name, type(model_name, (), {"objects": mock.MagicMock()}))

    django_forms = stubs["django.forms"]
    django_forms.ModelForm = _DummyFormBase
    django_forms.Form = _DummyFormBase
    django_forms.ValidationError = _StubValidationError
    django_forms.__getattr__ = lambda _name: _DummyField

    stubs["django.contrib.auth.forms"].UserChangeForm = _DummyFormBase
    stubs["django.contrib.auth.forms"].UserCreationForm = _DummyFormBase
    stubs["django.db.models"].Q = mock.MagicMock()
    stubs["django.utils.html"].format_html = lambda fmt, *a, **kw: fmt.format(*a, **kw)

    stubs["crispy_forms.helper"].FormHelper = mock.MagicMock()
    for name in ("Layout", "Field", "Submit", "Div", "Hidden"):
        setattr(stubs["crispy_forms.layout"], name, mock.MagicMock())
    stubs["crispy_forms.bootstrap"].InlineCheckboxes = mock.MagicMock()

    cm_pkg = stubs["reg_forms_test_pkg.cluster_manager"]
    cm_pkg.cloud_info = mock.MagicMock()
    cm_pkg.image = mock.MagicMock()
    cm_pkg.validate_credential = mock.MagicMock()
    stubs["reg_forms_test_pkg.views.view_utils"].RegistryDataHelper = mock.MagicMock()

    with mock.patch.dict(sys.modules, stubs):
        return _load_module("reg_forms_test_pkg.forms", FORMS_PATH)


class RegistrySecretManagerTests(unittest.TestCase):
    """Tests for ContainerRegistryForm, Secret Manager helper, and blueprint template."""

    def test_container_registry_form_excludes_repo_password_from_model_fields(self):
        forms_mod = _load_forms_module()
        self.assertNotIn("repo_password", forms_mod.ContainerRegistryForm.Meta.fields)
        base_cleaned = {
            "repo_mode": "REMOTE_REPOSITORY",
            "use_public_repository": True,
            "use_upstream_credentials": True,
            "repo_username": "alice",
            "repo_password": "",
        }

        form_with_secret = forms_mod.ContainerRegistryForm(
            cleaned_data=dict(base_cleaned),
            instance=types.SimpleNamespace(secret_id="ofe-reg-existing"),
        )
        form_with_secret.add_error = mock.MagicMock()
        self.assertEqual(form_with_secret.clean()["repo_username"], "alice")

        form_missing_pw = forms_mod.ContainerRegistryForm(
            cleaned_data=dict(base_cleaned),
            instance=types.SimpleNamespace(secret_id=None),
        )
        form_missing_pw.add_error = mock.MagicMock()
        with self.assertRaises(_StubValidationError):
            form_missing_pw.clean()

    def test_store_registry_password_secret_creates_and_updates_versions(self):
        sm_client = mock.MagicMock()
        sm_client.create_secret.return_value = types.SimpleNamespace(
            name="projects/proj-1/secrets/ofe-reg-created"
        )
        stubs = _stub_modules(
            "google.cloud.secretmanager",
            "google.oauth2.service_account",
            "yaml",
        )
        stubs["google.cloud.secretmanager"].SecretManagerServiceClient = mock.MagicMock(
            return_value=sm_client
        )
        fake_creds = mock.MagicMock()
        fake_creds.with_scopes.return_value = fake_creds
        stubs["google.oauth2.service_account"].Credentials = types.SimpleNamespace(
            from_service_account_info=mock.MagicMock(return_value=fake_creds)
        )
        stubs["yaml"].safe_load = lambda *a, **kw: {}

        with mock.patch.dict(sys.modules, stubs):
            utils_mod = _load_module("utils_secret_test_mod", UTILS_PATH)
            cluster = types.SimpleNamespace(
                project_id="proj-1",
                cloud_credential=types.SimpleNamespace(
                    detail=json.dumps({"project_id": "proj-1"})
                ),
            )

            # New secret creation
            secret_id = utils_mod.store_registry_password_secret(
                cluster, types.SimpleNamespace(secret_id=None), "my-token-123"
            )
            self.assertTrue(secret_id.startswith("ofe-reg-"))
            sm_client.create_secret.assert_called_once()
            sm_client.add_secret_version.assert_called_once_with(
                parent="projects/proj-1/secrets/ofe-reg-created",
                payload={"data": b"my-token-123"},
            )

            # Updating existing OFE-managed secret adds a new version without re-creating
            sm_client.reset_mock()
            returned_id = utils_mod.store_registry_password_secret(
                cluster, types.SimpleNamespace(secret_id="ofe-reg-existing"), "rotated-token"
            )
            self.assertEqual(returned_id, "ofe-reg-existing")
            sm_client.create_secret.assert_not_called()
            sm_client.add_secret_version.assert_called_once_with(
                parent="projects/proj-1/secrets/ofe-reg-existing",
                payload={"data": b"rotated-token"},
            )

            # Legacy Terraform-managed secret_id creates a fresh ofe-reg-* secret
            sm_client.reset_mock()
            migrated_id = utils_mod.store_registry_password_secret(
                cluster, types.SimpleNamespace(secret_id="ar-cluster-abcd-secret"), "migrated-token"
            )
            self.assertTrue(migrated_id.startswith("ofe-reg-"))
            self.assertNotEqual(migrated_id, "ar-cluster-abcd-secret")
            sm_client.create_secret.assert_called_once()

            # Failed add_secret_version cleans up newly created empty secret
            sm_client.reset_mock()
            sm_client.add_secret_version.side_effect = RuntimeError("quota")
            with self.assertRaises(RuntimeError):
                utils_mod.store_registry_password_secret(
                    cluster, types.SimpleNamespace(secret_id=None), "pw"
                )
            sm_client.delete_secret.assert_called_once_with(
                name="projects/proj-1/secrets/ofe-reg-created"
            )

            # is_ofe_managed_registry_secret rejects non-OFE and invalid IDs
            self.assertTrue(utils_mod.is_ofe_managed_registry_secret("ofe-reg-abc123"))
            for invalid in ("ar-repo-secret", "ofe-reg-bad/path", None):
                self.assertFalse(utils_mod.is_ofe_managed_registry_secret(invalid))

            # delete_registry_password_secret deletes OFE-managed secrets and ignores others
            sm_client.reset_mock()
            sm_client.delete_secret.side_effect = None
            utils_mod.delete_registry_password_secret(cluster, "ofe-reg-orphan1")
            sm_client.delete_secret.assert_called_once_with(
                name="projects/proj-1/secrets/ofe-reg-orphan1"
            )
            sm_client.reset_mock()
            utils_mod.delete_registry_password_secret(cluster, "ar-legacy-secret")
            sm_client.delete_secret.assert_not_called()

            # Best-effort cleanup never raises on delete error
            sm_client.delete_secret.side_effect = RuntimeError("network")
            utils_mod.delete_registry_password_secret(cluster, "ofe-reg-orphan2")
            sm_client.delete_secret.assert_called_once_with(
                name="projects/proj-1/secrets/ofe-reg-orphan2"
            )

    def test_artifact_registry_template_and_clusterinfo_use_valid_fields(self):
        tmpl = ARTIFACT_REGISTRY_TEMPLATE_PATH.read_text(encoding="utf-8")
        self.assertIn("repo_password_secret_version", tmpl)
        self.assertIn("grant_secret_accessor: true", tmpl)
        self.assertNotIn("repo_password:", tmpl)
        self.assertIn('exclude = ("repo_password",)', ADMIN_PATH.read_text(encoding="utf-8"))

        # ContainerRegistry does not inherit from CloudResource and has no cloud_state field.
        ci_src = CLUSTERINFO_PATH.read_text(encoding="utf-8")
        self.assertNotIn("registry.cloud_state", ci_src)

    def test_artifact_registry_module_grants_service_agent_secret_accessor(self):
        tf_dir = (
            GHPCFE_DIR.parents[3]
            / "modules"
            / "container"
            / "artifact-registry"
        )
        main_tf = (tf_dir / "main.tf").read_text(encoding="utf-8")
        self.assertIn('resource "google_project_service_identity" "artifact_registry"', main_tf)
        self.assertIn('service  = "artifactregistry.googleapis.com"', main_tf)
        self.assertIn("google_secret_manager_secret_iam_member", main_tf)
        self.assertIn('role      = "roles/secretmanager.secretAccessor"', main_tf)
        self.assertIn(
            "serviceAccount:${google_project_service_identity.artifact_registry[0].email}",
            main_tf,
        )
        self.assertIn("count = local.grant_secret_accessor ? 1 : 0", main_tf)
        self.assertIn(
            "google_secret_manager_secret_iam_member.artifact_registry_secret_accessor",
            main_tf,
        )

        vars_tf = (tf_dir / "variables.tf").read_text(encoding="utf-8")
        self.assertIn(
            "^projects/[A-Za-z0-9._:-]+/secrets/[A-Za-z0-9_-]+/versions/([0-9]+|latest)$",
            vars_tf,
        )
        self.assertIn('variable "grant_secret_accessor"', vars_tf)

    def test_cluster_update_view_sets_cluster_fk_and_cleans_up_orphans(self):
        views_src = (GHPCFE_DIR / "views" / "clusters.py").read_text(
            encoding="utf-8"
        )
        self.assertIn("registry.cluster = self.object", views_src)
        self.assertIn("delete_registry_password_secret", views_src)


if __name__ == "__main__":
    unittest.main()
