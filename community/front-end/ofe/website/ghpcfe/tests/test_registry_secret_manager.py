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

"""Unit tests for Secret Manager container registry credentials and lifecycle."""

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
VIEWS_CLUSTERS_PATH = GHPCFE_DIR / "views" / "clusters.py"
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


class _StubNotFound(Exception):
    """Minimal stand-in for google.api_core.exceptions.NotFound."""

    code = 404


class _DummyFormBase:
    """Base stand-in for Django ModelForm/Form."""

    class Meta:
        pass

    def __init__(self, cleaned_data=None, instance=None, fields=None):
        self.cleaned_data = cleaned_data if cleaned_data is not None else {}
        self.instance = instance
        if fields is not None:
            self.fields = fields

    def clean(self):
        return self.cleaned_data


class _DummyField:
    def __init__(self, *args, **kwargs):
        self.args = args
        self.kwargs = kwargs


class _DummyViewBase:
    """Minimal stand-in for Django UpdateView/DeleteView."""

    def form_valid(self, form):
        return types.SimpleNamespace(status="ok", form=form)

    def form_invalid(self, form):
        return types.SimpleNamespace(status="invalid", form=form)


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


def _load_utils_module(sm_client=None, name="utils_secret_test_mod"):
    """Load ghpcfe/cluster_manager/utils.py with stubbed GCP/YAML deps."""
    stubs = _stub_modules(
        "google.cloud.secretmanager",
        "google.oauth2.service_account",
        "google.api_core.exceptions",
        "yaml",
    )
    if sm_client is None:
        sm_client = mock.MagicMock()
    stubs["google.cloud.secretmanager"].SecretManagerServiceClient = mock.MagicMock(
        return_value=sm_client
    )
    fake_creds = mock.MagicMock()
    fake_creds.with_scopes.return_value = fake_creds
    stubs["google.oauth2.service_account"].Credentials = types.SimpleNamespace(
        from_service_account_info=mock.MagicMock(return_value=fake_creds)
    )
    stubs["google.api_core.exceptions"].NotFound = _StubNotFound
    stubs["yaml"].safe_load = lambda *a, **kw: {}
    with mock.patch.dict(sys.modules, stubs):
        utils_mod = _load_module(name, UTILS_PATH)
    return utils_mod, stubs


def _load_forms_module():
    """Load ghpcfe/forms.py with lightweight stubs and real cluster_manager.utils."""
    utils_mod, _ = _load_utils_module(name="reg_forms_test_pkg.cluster_manager.utils")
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
    cm_pkg.utils = utils_mod
    cm_pkg.validate_credential = mock.MagicMock()
    stubs["reg_forms_test_pkg.cluster_manager.utils"] = utils_mod
    stubs["reg_forms_test_pkg.views.view_utils"].RegistryDataHelper = mock.MagicMock()

    with mock.patch.dict(sys.modules, stubs):
        return _load_module("reg_forms_test_pkg.forms", FORMS_PATH)


def _load_clusterinfo_module():
    """Load ghpcfe/cluster_manager/clusterinfo.py with stubbed Django imports."""
    utils_mod, _ = _load_utils_module(name="reg_ci_test_pkg.cluster_manager.utils")
    stubs = _stub_modules(
        "reg_ci_test_pkg.cluster_manager",
        "reg_ci_test_pkg.models",
        "reg_ci_test_pkg.grafana",
        "django.core.exceptions",
        "django.template",
        "django.utils",
        "google.api_core.exceptions",
        "website.settings",
    )
    cm_pkg = stubs["reg_ci_test_pkg.cluster_manager"]
    cm_pkg.c2 = mock.MagicMock()
    cm_pkg.cloud_info = mock.MagicMock()
    cm_pkg.utils = utils_mod
    stubs["reg_ci_test_pkg.cluster_manager.utils"] = utils_mod
    stubs["reg_ci_test_pkg.cluster_manager.c2"] = cm_pkg.c2
    stubs["reg_ci_test_pkg.cluster_manager.cloud_info"] = cm_pkg.cloud_info

    models_mod = stubs["reg_ci_test_pkg.models"]
    for name in ("Cluster", "ApplicationInstallationLocation", "ComputeInstance", "ContainerRegistry"):
        setattr(models_mod, name, mock.MagicMock())

    stubs["django.core.exceptions"].ValidationError = _StubValidationError
    stubs["django.template"].engines = {"django": mock.MagicMock()}
    stubs["django.utils"].timezone = mock.MagicMock()
    stubs["google.api_core.exceptions"].PermissionDenied = type("PermissionDenied", (Exception,), {})
    stubs["website.settings"].SITE_NAME = "test-site"

    with mock.patch.dict(sys.modules, stubs):
        ci_mod = _load_module("reg_ci_test_pkg.cluster_manager.clusterinfo", CLUSTERINFO_PATH)
    return ci_mod, utils_mod, models_mod


def _load_clusters_view_module():
    """Load ghpcfe/views/clusters.py with stubbed Django/DRF imports and real utils."""
    utils_mod, _ = _load_utils_module(name="reg_views_test_pkg.cluster_manager.utils")
    utils_mod.load_config = lambda: {"server": {"gcs_bucket": "test-bucket"}}

    stubs = _stub_modules(
        "asgiref.sync",
        "reg_views_test_pkg.models",
        "reg_views_test_pkg.serializers",
        "reg_views_test_pkg.permissions",
        "reg_views_test_pkg.forms",
        "reg_views_test_pkg.cluster_manager.clusterinfo",
        "reg_views_test_pkg.views.asyncview",
        "reg_views_test_pkg.views.view_utils",
        "rest_framework.viewsets",
        "rest_framework.authentication",
        "rest_framework.permissions",
        "rest_framework.decorators",
        "rest_framework.response",
        "django.shortcuts",
        "django.db.models",
        "django.utils.timezone",
        "django.contrib.auth.mixins",
        "django.contrib.auth.views",
        "django.core.exceptions",
        "django.http",
        "django.urls",
        "django.forms",
        "django.views.generic.edit",
    )
    stubs["asgiref.sync"].sync_to_async = lambda fn, **kw: fn
    stubs["rest_framework.viewsets"].ReadOnlyModelViewSet = type("ROMVS", (), {})
    stubs["rest_framework.viewsets"].ViewSet = type("VS", (), {})
    stubs["rest_framework.authentication"].SessionAuthentication = type("SA", (), {})
    stubs["rest_framework.authentication"].TokenAuthentication = type("TA", (), {})
    stubs["rest_framework.permissions"].IsAuthenticated = type("IA", (), {})
    stubs["rest_framework.decorators"].action = lambda *a, **kw: (lambda fn: fn)
    stubs["rest_framework.response"].Response = mock.MagicMock()

    stubs["django.shortcuts"].render = mock.MagicMock()
    stubs["django.shortcuts"].get_object_or_404 = mock.MagicMock()
    stubs["django.shortcuts"].redirect = mock.MagicMock()
    stubs["django.db"].transaction = types.SimpleNamespace(
        atomic=mock.MagicMock(
            return_value=mock.MagicMock(
                __enter__=lambda s: None, __exit__=lambda s, *a: False
            )
        )
    )
    stubs["django.db.models"].Q = type("Q", (), {})
    stubs["django.utils.timezone"].now = mock.MagicMock()
    stubs["django.contrib"].messages = mock.MagicMock()
    stubs["django.contrib.auth.mixins"].LoginRequiredMixin = type("LRM", (), {})
    stubs["django.contrib.auth.views"].redirect_to_login = mock.MagicMock()
    stubs["django.core.exceptions"].ValidationError = _StubValidationError
    stubs["django.http"].HttpResponse = mock.MagicMock()
    stubs["django.http"].HttpResponseRedirect = mock.MagicMock()
    stubs["django.http"].JsonResponse = mock.MagicMock()
    stubs["django.urls"].reverse = lambda name, **kw: f"/{name}/{kw}"
    stubs["django.forms"].inlineformset_factory = lambda *a, **kw: None

    generic_mod = stubs["django.views.generic"]
    for attr in ("ListView", "DetailView", "View"):
        setattr(generic_mod, attr, _DummyViewBase)
    stubs["django.views"].View = _DummyViewBase
    generic_edit_mod = stubs["django.views.generic.edit"]
    for attr in ("CreateView", "UpdateView", "DeleteView"):
        setattr(generic_edit_mod, attr, _DummyViewBase)

    models_mod = stubs["reg_views_test_pkg.models"]
    for model_name in _MODEL_STUB_NAMES:
        setattr(models_mod, model_name, type(model_name, (), {"objects": mock.MagicMock()}))
    models_mod.FilesystemImpl = types.SimpleNamespace(BUILT_IN="b")

    stubs["reg_views_test_pkg.serializers"].ClusterSerializer = type("CS", (), {})
    perms_mod = stubs["reg_views_test_pkg.permissions"]
    perms_mod.ClusterAdminRequiredMixin = type("CARM", (), {})
    perms_mod.filter_clusters_for_user = mock.MagicMock()
    perms_mod.is_cluster_admin = mock.MagicMock()

    forms_mod = stubs["reg_views_test_pkg.forms"]
    for name in (
        "ClusterForm", "ClusterMountPointForm",
        "ClusterPartitionForm", "ContainerRegistryForm",
    ):
        setattr(forms_mod, name, type(name, (), {}))

    cm_pkg = stubs["reg_views_test_pkg.cluster_manager"]
    cm_pkg.cloud_info = mock.MagicMock()
    cm_pkg.c2 = mock.MagicMock()
    cm_pkg.utils = utils_mod
    stubs["reg_views_test_pkg.cluster_manager.utils"] = utils_mod
    stubs["reg_views_test_pkg.cluster_manager.clusterinfo"].ClusterInfo = mock.MagicMock()

    stubs["reg_views_test_pkg.views.asyncview"].BackendAsyncView = mock.MagicMock()
    vu_mod = stubs["reg_views_test_pkg.views.view_utils"]
    vu_mod.TerraformLogFile = type("TLF", (), {})
    vu_mod.GCSFile = type("GCSF", (), {})
    vu_mod.StreamingFileView = type("SFV", (_DummyViewBase,), {})

    with mock.patch.dict(sys.modules, stubs):
        views_mod = _load_module("reg_views_test_pkg.views.clusters", VIEWS_CLUSTERS_PATH)
    return views_mod, utils_mod, models_mod


class RegistrySecretManagerTests(unittest.TestCase):
    """Tests for ContainerRegistryForm, Secret Manager helpers, ClusterInfo, and views."""

    def test_container_registry_form_validates_managed_or_legacy_credentials(self):
        forms_mod = _load_forms_module()
        self.assertNotIn("repo_password", forms_mod.ContainerRegistryForm.Meta.fields)
        self.assertEqual(
            forms_mod.ContainerRegistryForm.field_order,
            [
                "format",
                "repo_mode",
                "repo_mirror_url",
                "repo_username",
                "repo_password",
                "use_public_repository",
                "use_upstream_credentials",
            ],
        )
        base_cleaned = {
            "repo_mode": "REMOTE_REPOSITORY",
            "use_public_repository": True,
            "use_upstream_credentials": True,
            "repo_username": "alice",
            "repo_password": "",
        }

        # Existing OFE-managed secret allows blank password on update and sets placeholder
        pw_field = types.SimpleNamespace(widget=types.SimpleNamespace(attrs={}))
        form_with_managed = forms_mod.ContainerRegistryForm(
            cleaned_data=dict(base_cleaned),
            instance=types.SimpleNamespace(secret_id="ofe-reg-existing", repo_password=""),
            fields={"repo_password": pw_field},
        )
        form_with_managed.add_error = mock.MagicMock()
        self.assertEqual(form_with_managed.clean()["repo_username"], "alice")
        self.assertEqual(
            pw_field.widget.attrs.get("placeholder"),
            "Leave blank to keep stored password",
        )

        # Legacy secret_id with an unmigrated DB repo_password allows blank form input
        form_with_legacy_pw = forms_mod.ContainerRegistryForm(
            cleaned_data=dict(base_cleaned),
            instance=types.SimpleNamespace(secret_id="ar-repo-secret", repo_password="legacy-pw"),
        )
        form_with_legacy_pw.add_error = mock.MagicMock()
        self.assertEqual(form_with_legacy_pw.clean()["repo_username"], "alice")

        # Soft-deleted registry rows skip upstream password requirement
        form_soft_deleted = forms_mod.ContainerRegistryForm(
            cleaned_data=dict(base_cleaned),
            instance=types.SimpleNamespace(status="d", secret_id="", repo_password=""),
        )
        form_soft_deleted.add_error = mock.MagicMock()
        self.assertEqual(form_soft_deleted.clean()["repo_username"], "alice")
        form_soft_deleted.add_error.assert_not_called()

        # Legacy secret_id with empty DB repo_password requires re-entering password
        for instance in (
            types.SimpleNamespace(secret_id="ar-repo-secret", repo_password=""),
            types.SimpleNamespace(secret_id=None, repo_password=""),
        ):
            pw_field_empty = types.SimpleNamespace(widget=types.SimpleNamespace(attrs={}))
            form_missing_pw = forms_mod.ContainerRegistryForm(
                cleaned_data=dict(base_cleaned),
                instance=instance,
                fields={"repo_password": pw_field_empty},
            )
            form_missing_pw.add_error = mock.MagicMock()
            self.assertNotIn("placeholder", pw_field_empty.widget.attrs)
            with self.assertRaisesRegex(
                _StubValidationError, "repo_password is required"
            ):
                form_missing_pw.clean()
            form_missing_pw.add_error.assert_called_once_with(
                "repo_password",
                "Password is required when using upstream credentials.",
            )

        # New registry with non-empty submitted password succeeds
        form_new_pw = forms_mod.ContainerRegistryForm(
            cleaned_data={**base_cleaned, "repo_password": "fresh-password"},
            instance=types.SimpleNamespace(secret_id=None, repo_password=""),
        )
        form_new_pw.add_error = mock.MagicMock()
        self.assertEqual(form_new_pw.clean()["repo_password"], "fresh-password")
        form_new_pw.add_error.assert_not_called()

    def test_store_delete_and_destroy_version_helpers(self):
        sm_client = mock.MagicMock()
        sm_client.create_secret.return_value = types.SimpleNamespace(
            name="projects/proj-1/secrets/ofe-reg-created"
        )
        sm_client.add_secret_version.return_value = types.SimpleNamespace(
            name="projects/proj-1/secrets/ofe-reg-created/versions/1"
        )
        utils_mod, stubs = _load_utils_module(sm_client=sm_client)

        with mock.patch.dict(sys.modules, stubs):
            cluster = types.SimpleNamespace(
                project_id="proj-1",
                cloud_credential=types.SimpleNamespace(
                    detail=json.dumps({"project_id": "proj-1"})
                ),
            )

            # Empty password rejected
            with self.assertRaises(ValueError):
                utils_mod.store_registry_password_secret(
                    cluster, types.SimpleNamespace(secret_id=None), ""
                )

            # New secret creation validates exact create_secret payload
            secret_id, version_name = utils_mod.store_registry_password_secret(
                cluster, types.SimpleNamespace(secret_id=None), "my-token-123"
            )
            self.assertTrue(secret_id.startswith("ofe-reg-"))
            self.assertEqual(
                version_name, "projects/proj-1/secrets/ofe-reg-created/versions/1"
            )
            sm_client.create_secret.assert_called_once_with(
                parent="projects/proj-1",
                secret_id=secret_id,
                secret={"replication": {"automatic": {}}},
            )
            sm_client.add_secret_version.assert_called_once_with(
                parent="projects/proj-1/secrets/ofe-reg-created",
                payload={"data": b"my-token-123"},
            )

            # Updating existing OFE-managed secret adds a new version without re-creating
            sm_client.reset_mock()
            sm_client.add_secret_version.return_value = types.SimpleNamespace(
                name="projects/proj-1/secrets/ofe-reg-existing/versions/2"
            )
            returned_id, returned_ver = utils_mod.store_registry_password_secret(
                cluster, types.SimpleNamespace(secret_id="ofe-reg-existing"), "rotated-token"
            )
            self.assertEqual(returned_id, "ofe-reg-existing")
            self.assertEqual(
                returned_ver, "projects/proj-1/secrets/ofe-reg-existing/versions/2"
            )
            sm_client.create_secret.assert_not_called()
            sm_client.add_secret_version.assert_called_once_with(
                parent="projects/proj-1/secrets/ofe-reg-existing",
                payload={"data": b"rotated-token"},
            )

            # Out-of-band deleted OFE secret recovers on 404 NotFound by recreating
            sm_client.reset_mock()
            sm_client.create_secret.return_value = types.SimpleNamespace(
                name="projects/proj-1/secrets/ofe-reg-existing"
            )
            sm_client.add_secret_version.side_effect = [
                _StubNotFound("deleted out of band"),
                types.SimpleNamespace(
                    name="projects/proj-1/secrets/ofe-reg-existing/versions/1"
                ),
            ]
            recovered_id, recovered_ver = utils_mod.store_registry_password_secret(
                cluster, types.SimpleNamespace(secret_id="ofe-reg-existing"), "repaired"
            )
            self.assertEqual(recovered_id, "ofe-reg-existing")
            self.assertEqual(
                recovered_ver, "projects/proj-1/secrets/ofe-reg-existing/versions/1"
            )
            sm_client.create_secret.assert_called_once_with(
                parent="projects/proj-1",
                secret_id="ofe-reg-existing",
                secret={"replication": {"automatic": {}}},
            )
            self.assertEqual(sm_client.add_secret_version.call_count, 2)

            # Legacy Terraform-managed secret_id creates a fresh ofe-reg-* secret
            sm_client.reset_mock()
            sm_client.add_secret_version.side_effect = None
            sm_client.create_secret.return_value = types.SimpleNamespace(
                name="projects/proj-1/secrets/ofe-reg-migrated"
            )
            sm_client.add_secret_version.return_value = types.SimpleNamespace(
                name="projects/proj-1/secrets/ofe-reg-migrated/versions/1"
            )
            migrated_id, _ = utils_mod.store_registry_password_secret(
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
                name="projects/proj-1/secrets/ofe-reg-migrated"
            )

            # Failed add_secret_version on existing OFE secret must NOT delete it
            sm_client.reset_mock()
            sm_client.add_secret_version.side_effect = RuntimeError("quota")
            with self.assertRaises(RuntimeError):
                utils_mod.store_registry_password_secret(
                    cluster, types.SimpleNamespace(secret_id="ofe-reg-existing"), "pw"
                )
            sm_client.delete_secret.assert_not_called()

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

            # destroy_registry_password_secret_version validates format and is best-effort
            sm_client.reset_mock()
            sm_client.destroy_secret_version.side_effect = None
            ver_name = "projects/12345/secrets/ofe-reg-abc/versions/3"
            utils_mod.destroy_registry_password_secret_version(cluster, ver_name)
            sm_client.destroy_secret_version.assert_called_once_with(name=ver_name)

            sm_client.reset_mock()
            for bad_ver in (
                "projects/12345/secrets/ofe-reg-abc/versions/latest",
                "projects/12345/secrets/ar-legacy/versions/1",
                None,
            ):
                utils_mod.destroy_registry_password_secret_version(cluster, bad_ver)
            sm_client.destroy_secret_version.assert_not_called()

            sm_client.destroy_secret_version.side_effect = RuntimeError("transient")
            utils_mod.destroy_registry_password_secret_version(cluster, ver_name)
            sm_client.destroy_secret_version.assert_called_once_with(name=ver_name)

    def test_clusterinfo_prepare_extract_and_cleanup_registry_secrets(self):
        ci_mod, utils_mod, models_mod = _load_clusterinfo_module()
        rendered_contexts = []

        class _CapturingTemplate:
            def render(self, context):
                rendered_contexts.append(dict(context))
                return f"id: {context['registry_id']}"

        def _make_registry(rid, **kwargs):
            defaults = {
                "id": rid,
                "repo_mode": "REMOTE_REPOSITORY",
                "format": "DOCKER",
                "use_public_repository": True,
                "repo_mirror_url": None,
                "repo_username": "alice",
                "repo_password": "",
                "use_upstream_credentials": True,
                "secret_id": None,
                "repository_id": None,
                "status": "n",
                "get_project_id": lambda: "proj-1",
                "get_registry_url": lambda: f"us-docker.pkg.dev/proj-1/r{rid}",
                "save": mock.MagicMock(),
            }
            defaults.update(kwargs)
            return types.SimpleNamespace(**defaults)

        reg_legacy = _make_registry(1, secret_id="ar-old-secret", repo_password="migrate-me")
        reg_managed = _make_registry(2, secret_id="ofe-reg-keep123")
        reg_no_auth = _make_registry(
            3, use_upstream_credentials=False, secret_id="ofe-reg-unused"
        )
        reg_std = _make_registry(
            4, repo_mode="STANDARD_REPOSITORY", use_upstream_credentials=False
        )

        class _RegistryQS(list):
            def exists(self):
                return bool(self)

        cluster = types.SimpleNamespace(
            id=10,
            name="demo",
            project_id="proj-1",
            use_containers=True,
            container_registry_relations=mock.MagicMock(),
        )
        cluster.container_registry_relations.exclude.return_value = _RegistryQS(
            [reg_legacy, reg_managed, reg_no_auth]
        )

        ci = object.__new__(ci_mod.ClusterInfo)
        ci.cluster = cluster
        ci.env = mock.MagicMock()
        ci.env.get_template.return_value = _CapturingTemplate()

        with mock.patch.object(
            utils_mod,
            "store_registry_password_secret",
            return_value=("ofe-reg-migrated1", "projects/proj-1/secrets/ofe-reg-migrated1/versions/1"),
        ) as mock_store:
            _, has_regs = ci._prepare_ghpc_artifact_registry()

        self.assertTrue(has_regs)
        mock_store.assert_called_once_with(cluster, reg_legacy, "migrate-me")
        self.assertEqual(reg_legacy.secret_id, "ofe-reg-migrated1")
        self.assertEqual(reg_legacy.repo_password, "")
        self.assertEqual(
            rendered_contexts[0]["repo_password_secret_version"],
            "projects/proj-1/secrets/ofe-reg-migrated1/versions/latest",
        )
        self.assertEqual(
            rendered_contexts[1]["repo_password_secret_version"],
            "projects/proj-1/secrets/ofe-reg-keep123/versions/latest",
        )
        self.assertIsNone(rendered_contexts[2]["repo_password_secret_version"])

        # Fails fast when upstream credentials are enabled without a managed secret
        reg_unmanaged = _make_registry(5, secret_id="ar-legacy-only", repo_password="")
        cluster.container_registry_relations.exclude.return_value = _RegistryQS(
            [reg_unmanaged]
        )
        with self.assertRaisesRegex(ValueError, "without a managed Secret Manager secret"):
            ci._prepare_ghpc_artifact_registry()
        reg_unmanaged.save.assert_not_called()

        # extract_and_update_registry_info preserves ofe-reg-* and marks needs_secret=False ready
        by_id = {2: reg_managed, 4: reg_std}
        cluster.container_registry_relations.filter.side_effect = (
            lambda id: types.SimpleNamespace(first=lambda: by_id.get(id))
        )
        tf_state = {
            "resources": [
                {
                    "module": "module.registry_2",
                    "type": "google_artifact_registry_repository",
                    "instances": [{"attributes": {"repository_id": "ar-demo-2"}}],
                },
                {
                    "module": "module.registry_4",
                    "type": "google_artifact_registry_repository",
                    "instances": [{"attributes": {"repository_id": "ar-demo-4"}}],
                },
            ]
        }
        ci.extract_and_update_registry_info(tf_state)
        self.assertEqual(reg_managed.secret_id, "ofe-reg-keep123")
        self.assertEqual(reg_managed.status, "r")
        self.assertIsNone(reg_std.secret_id)
        self.assertEqual(reg_std.status, "r")

        # _cleanup_unused_registry_secrets deletes secrets for disabled registries only
        models_mod.ContainerRegistry.objects.filter.side_effect = (
            lambda **kw: [reg_managed, reg_no_auth, reg_std]
            if kw == {"cluster": cluster}
            else []
        )
        with mock.patch.object(
            utils_mod, "delete_registry_password_secret"
        ) as mock_del:
            ci._cleanup_unused_registry_secrets()
        mock_del.assert_called_once_with(cluster, "ofe-reg-unused")
        self.assertEqual(reg_no_auth.secret_id, "")
        self.assertEqual(reg_managed.secret_id, "ofe-reg-keep123")

        # _apply_terraform with use_containers=False preserves secrets on apply
        # failure and deletes them after a successful apply.
        cluster.use_containers = False
        cluster.num_login_nodes = 0
        cluster.save = mock.MagicMock()
        ci.get_terraform_dir = lambda: pathlib.Path("/tmp/tf")
        ci._get_credentials_file = lambda: "/tmp/creds.json"
        ci._get_service_accounts = lambda _state: []
        ci._apply_service_account_permissions = mock.MagicMock()
        ci._create_model_instances_from_tf_state = lambda _s, _f: []
        ci._configure_spack_install_loc = mock.MagicMock()
        reg_disabled_containers = _make_registry(
            6, status="r", secret_id="ofe-reg-disabled"
        )
        models_mod.ContainerRegistry.objects.filter.side_effect = (
            lambda **kw: [reg_disabled_containers]
            if kw == {"cluster": cluster}
            else []
        )
        with mock.patch.object(
            utils_mod,
            "run_terraform",
            side_effect=ci_mod.subprocess.CalledProcessError(
                1, ["terraform", "apply"]
            ),
        ), mock.patch.object(
            utils_mod, "delete_registry_password_secret"
        ) as mock_del_fail:
            with self.assertRaises(ci_mod.subprocess.CalledProcessError):
                ci._apply_terraform()
        mock_del_fail.assert_not_called()

        with mock.patch.object(utils_mod, "run_terraform"), mock.patch.object(
            utils_mod, "get_terraform_state", return_value={"resources": []}
        ), mock.patch.object(
            utils_mod, "delete_registry_password_secret"
        ) as mock_del_ok:
            ci._apply_terraform()
        mock_del_ok.assert_called_once_with(cluster, "ofe-reg-disabled")
        self.assertEqual(reg_disabled_containers.secret_id, "")
        reg_disabled_containers.save.assert_called_once_with(
            update_fields=["secret_id"]
        )

        # _destroy_terraform deletes remaining OFE-managed secrets and clears secret_id
        cluster.cloud_id = "demo-id"
        cluster.controller_node = None
        cluster.login_nodes = mock.MagicMock()
        cluster.save = mock.MagicMock()
        models_mod.Cluster.objects.get.return_value = cluster
        ci.config = {"server": {"gcs_bucket": "b"}}
        ci._sweep_orphaned_compute_nodes = mock.MagicMock()
        models_mod.ContainerRegistry.objects.filter.side_effect = (
            lambda **kw: [reg_managed, reg_std]
            if kw == {"cluster": cluster}
            else []
        )
        with mock.patch.object(
            utils_mod, "run_terraform"
        ), mock.patch.object(
            utils_mod, "delete_registry_password_secret"
        ) as mock_del:
            ci._destroy_terraform()
        mock_del.assert_called_once_with(cluster, "ofe-reg-keep123")
        self.assertEqual(reg_managed.secret_id, "")
        self.assertEqual(reg_managed.status, "d")
        models_mod.ContainerRegistry.objects.filter.side_effect = None

        # Template and admin invariants
        tmpl = ARTIFACT_REGISTRY_TEMPLATE_PATH.read_text(encoding="utf-8")
        self.assertEqual(tmpl.count("{% if "), tmpl.count("{% endif %}"))
        secret_block_start = tmpl.index("{% if repo_password_secret_version %}")
        secret_block_end = tmpl.index("{% endif %}", secret_block_start)
        secret_block = tmpl[secret_block_start:secret_block_end]
        self.assertIn("repo_password_secret_version:", secret_block)
        self.assertIn("grant_secret_accessor: true", secret_block)
        self.assertNotIn("repo_password:", tmpl)
        if importlib.util.find_spec("django") is not None:
            from django.template import Context, Engine  # pylint: disable=import-outside-toplevel

            django_tmpl = Engine().from_string(tmpl)
            rendered_with_secret = ci.indent_text(
                django_tmpl.render(Context(rendered_contexts[0])), 1
            )
            rendered_without_secret = ci.indent_text(
                django_tmpl.render(Context(rendered_contexts[2])), 1
            )
            self.assertIn("grant_secret_accessor: true", rendered_with_secret)
            self.assertNotIn("grant_secret_accessor", rendered_without_secret)
            if importlib.util.find_spec("yaml") is not None:
                import yaml  # pylint: disable=import-outside-toplevel

                parsed = yaml.safe_load(
                    f"{rendered_with_secret}\n\n{rendered_without_secret}"
                )
                self.assertEqual(
                    parsed[0]["settings"]["repo_password_secret_version"],
                    "projects/proj-1/secrets/ofe-reg-migrated1/versions/latest",
                )
                self.assertTrue(parsed[0]["settings"]["grant_secret_accessor"])
                self.assertNotIn("grant_secret_accessor", parsed[1]["settings"])
        self.assertIn('exclude = ("repo_password",)', ADMIN_PATH.read_text(encoding="utf-8"))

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

    def test_cluster_update_and_delete_views_manage_secret_lifecycle(self):
        views_mod, utils_mod, models_mod = _load_clusters_view_module()
        views_mod.cloud_info.get_machine_types.return_value = {
            "n2-standard-4": {"memory": 16384, "vCPU": 4, "accelerators": {}}
        }
        views_mod.cloud_info.get_disk_types.return_value = [
            {"name": "pd-standard", "minSizeGB": 10, "maxSizeGB": 65536}
        ]
        views_mod.cloud_info.get_subnet_egress_info.return_value = {
            "found": True, "private_google_access": True, "cloud_nat": False
        }
        models_mod.MountPoint.objects.filter.return_value = []
        models_mod.ClusterPartition.objects.filter.return_value = []

        def _make_view_and_form(reg_formset, parts=None):
            cluster = types.SimpleNamespace(
                pk=77,
                name="demo",
                status="r",
                cloud_state="m",
                cloud_zone="us-central1-a",
                cloud_region="us-central1",
                spackdir="/opt/cluster/spack",
                controller_instance_type="n2-standard-4",
                login_node_instance_type="n2-standard-4",
                controller_disk_type="pd-standard",
                controller_disk_size=100,
                login_node_disk_type="pd-standard",
                login_node_disk_size=100,
                subnet=types.SimpleNamespace(cloud_region="us-central1", cloud_id="sub-1"),
                cloud_credential=types.SimpleNamespace(detail='{"project_id":"p"}'),
                mount_points=types.SimpleNamespace(exclude=lambda **kw: []),
            )
            mountpoints = types.SimpleNamespace(
                forms=[types.SimpleNamespace(cleaned_data={"mount_path": "/opt/cluster"})],
                is_valid=lambda: True,
                save=lambda: [],
            )
            partitions = types.SimpleNamespace(
                forms=[],
                is_valid=lambda: True,
                save=lambda: list(parts or []),
            )
            view = views_mod.ClusterUpdateView()
            view.object = cluster
            view.request = types.SimpleNamespace(user=types.SimpleNamespace(username="admin"))
            view.get_context_data = lambda **kw: {
                "mountpoints_formset": mountpoints,
                "cluster_partitions_formset": partitions,
                "container_registry_formset": reg_formset,
            }
            cluster.use_containers = True
            form = types.SimpleNamespace(
                instance=cluster,
                save=lambda: cluster,
                add_error=mock.MagicMock(),
            )
            return view, form, cluster

        # 1. Attaches secret_id + cluster FK even when formset.save(commit=False) returns [],
        #    migrates legacy DB repo_password when form password is blank, ignores DELETE=True
        #    forms, and defers secret deletion on running clusters (cloud_state="m").
        legacy_inst = types.SimpleNamespace(
            secret_id="ar-old-secret",
            repo_password="legacy-db-password",
            cluster=None,
            save=mock.MagicMock(),
        )
        deleted_inst = types.SimpleNamespace(
            secret_id="ofe-reg-removed",
            delete=mock.MagicMock(),
            save=mock.MagicMock(),
        )
        reg_form = _DummyFormBase(
            cleaned_data={
                "repo_mode": "REMOTE_REPOSITORY",
                "use_upstream_credentials": True,
                "repo_password": "",
                "DELETE": False,
            },
            instance=legacy_inst,
        )
        deleted_reg_form = _DummyFormBase(
            cleaned_data={
                "repo_mode": "REMOTE_REPOSITORY",
                "use_upstream_credentials": True,
                "repo_password": "ignored-on-delete",
                "DELETE": True,
            },
            instance=deleted_inst,
        )
        reg_formset = types.SimpleNamespace(
            forms=[reg_form, deleted_reg_form],
            deleted_objects=[deleted_inst],
            is_valid=lambda: True,
            save=lambda commit=True: [],
        )
        view, form, cluster = _make_view_and_form(reg_formset)
        with mock.patch.object(
            utils_mod,
            "store_registry_password_secret",
            return_value=("ofe-reg-new1", "projects/p/secrets/ofe-reg-new1/versions/1"),
        ) as mock_store, mock.patch.object(
            utils_mod, "delete_registry_password_secret"
        ) as mock_del:
            resp = view.form_valid(form)

        self.assertEqual(resp.status, "ok")
        mock_store.assert_called_once_with(cluster, legacy_inst, "legacy-db-password")
        self.assertEqual(legacy_inst.secret_id, "ofe-reg-new1")
        self.assertIs(legacy_inst.cluster, cluster)
        self.assertEqual(legacy_inst.repo_password, "")
        legacy_inst.save.assert_called_once()
        deleted_inst.delete.assert_called_once()
        deleted_inst.save.assert_not_called()
        mock_del.assert_not_called()
        self.assertEqual(deleted_inst.secret_id, "ofe-reg-removed")

        # Unprovisioned cluster (cloud_state="nm") deletes secrets synchronously and clears secret_id
        deleted_unprov = types.SimpleNamespace(
            secret_id="ofe-reg-unprov",
            delete=mock.MagicMock(),
            save=mock.MagicMock(),
        )
        reg_formset_unprov = types.SimpleNamespace(
            forms=[],
            deleted_objects=[deleted_unprov],
            is_valid=lambda: True,
            save=lambda commit=True: [],
        )
        view_unprov, form_unprov, cluster_unprov = _make_view_and_form(reg_formset_unprov)
        cluster_unprov.cloud_state = "nm"
        with mock.patch.object(
            utils_mod, "delete_registry_password_secret"
        ) as mock_del_unprov:
            resp_unprov = view_unprov.form_valid(form_unprov)
        self.assertEqual(resp_unprov.status, "ok")
        deleted_unprov.delete.assert_called_once()
        mock_del_unprov.assert_called_once_with(cluster_unprov, "ofe-reg-unprov")
        self.assertEqual(deleted_unprov.secret_id, "")
        deleted_unprov.save.assert_called_once_with(update_fields=["secret_id"])

        # get_container_registry_formset excludes soft-deleted status="d" rows
        qs_active = mock.MagicMock()
        qs_active.exists.return_value = True
        qs_filtered = mock.MagicMock()
        qs_filtered.exclude.return_value = qs_active
        models_mod.ContainerRegistry.objects.filter.side_effect = (
            lambda **kw: qs_filtered if kw == {"cluster": cluster} else mock.MagicMock()
        )
        captured_fs_kwargs = {}

        def _fake_formset_cls(instance=None, **kw):
            captured_fs_kwargs["instance"] = instance
            captured_fs_kwargs.update(kw)
            return "formset"

        view_fs = views_mod.ClusterUpdateView()
        view_fs.object = cluster
        view_fs.request = types.SimpleNamespace(POST={})
        with mock.patch.object(
            views_mod, "inlineformset_factory", return_value=_fake_formset_cls
        ):
            self.assertEqual(view_fs.get_container_registry_formset(), "formset")
        qs_filtered.exclude.assert_called_once_with(status="d")
        self.assertIs(captured_fs_kwargs["queryset"], qs_active)
        models_mod.ContainerRegistry.objects.filter.side_effect = None

        # 2. On in-transaction ValidationError: deletes newly created secrets,
        #    preserves rotated existing OFE secret, destroys newly added version,
        #    and does NOT delete secrets of deleted_objects whose delete rolled back.
        existing_inst = types.SimpleNamespace(
            secret_id="ofe-reg-live", repo_password="", save=mock.MagicMock()
        )
        new_inst = types.SimpleNamespace(
            secret_id=None, repo_password="", save=mock.MagicMock()
        )
        rollback_deleted_inst = types.SimpleNamespace(
            secret_id="ofe-reg-keep-on-rollback", delete=mock.MagicMock()
        )
        reg_formset_rb = types.SimpleNamespace(
            forms=[
                _DummyFormBase(
                    cleaned_data={
                        "repo_mode": "REMOTE_REPOSITORY",
                        "use_upstream_credentials": True,
                        "repo_password": "rotated-pw",
                        "DELETE": False,
                    },
                    instance=existing_inst,
                ),
                _DummyFormBase(
                    cleaned_data={
                        "repo_mode": "REMOTE_REPOSITORY",
                        "use_upstream_credentials": True,
                        "repo_password": "brand-new-pw",
                        "DELETE": False,
                    },
                    instance=new_inst,
                ),
            ],
            deleted_objects=[rollback_deleted_inst],
            is_valid=lambda: True,
            save=lambda commit=True: [existing_inst, new_inst],
        )
        bad_part = types.SimpleNamespace(
            machine_type="n2-standard-4",
            enable_hyperthreads=True,
            enable_tier1_networking=True,  # <30 vCPU -> triggers ValidationError
            GPU_type=None,
            boot_disk_type="pd-standard",
            reservation_name=None,
        )
        view2, form2, cluster2 = _make_view_and_form(reg_formset_rb, parts=[bad_part])
        with mock.patch.object(
            utils_mod,
            "store_registry_password_secret",
            side_effect=[
                ("ofe-reg-live", "projects/p/secrets/ofe-reg-live/versions/9"),
                ("ofe-reg-orphan", "projects/p/secrets/ofe-reg-orphan/versions/1"),
            ],
        ), mock.patch.object(
            utils_mod, "delete_registry_password_secret"
        ) as mock_del, mock.patch.object(
            utils_mod, "destroy_registry_password_secret_version"
        ) as mock_destroy_ver:
            resp2 = view2.form_valid(form2)

        self.assertEqual(resp2.status, "invalid")
        mock_del.assert_called_once_with(cluster2, "ofe-reg-orphan")
        mock_destroy_ver.assert_called_once_with(
            cluster2, "projects/p/secrets/ofe-reg-live/versions/9"
        )

        # Non-ValidationError inside transaction.atomic() rolls back secrets and re-raises
        new_inst.secret_id = None
        view_exc, form_exc, cluster_exc = _make_view_and_form(reg_formset_rb)
        form_exc.save = mock.MagicMock(side_effect=RuntimeError("db write error"))
        with mock.patch.object(
            utils_mod,
            "store_registry_password_secret",
            side_effect=[
                ("ofe-reg-live", "projects/p/secrets/ofe-reg-live/versions/10"),
                ("ofe-reg-orphan2", "projects/p/secrets/ofe-reg-orphan2/versions/1"),
            ],
        ), mock.patch.object(
            utils_mod, "delete_registry_password_secret"
        ) as mock_del_exc, mock.patch.object(
            utils_mod, "destroy_registry_password_secret_version"
        ) as mock_destroy_exc:
            with self.assertRaises(RuntimeError):
                view_exc.form_valid(form_exc)
        mock_del_exc.assert_called_once_with(cluster_exc, "ofe-reg-orphan2")
        mock_destroy_exc.assert_called_once_with(
            cluster_exc, "projects/p/secrets/ofe-reg-live/versions/10"
        )

        # 3. Secret Manager failure rolls back earlier secrets and includes remediation text
        reg_formset_err = types.SimpleNamespace(
            forms=[
                _DummyFormBase(
                    cleaned_data={
                        "repo_mode": "REMOTE_REPOSITORY",
                        "use_upstream_credentials": True,
                        "repo_password": "pw1",
                        "DELETE": False,
                    },
                    instance=types.SimpleNamespace(secret_id=None, repo_password=""),
                ),
                _DummyFormBase(
                    cleaned_data={
                        "repo_mode": "REMOTE_REPOSITORY",
                        "use_upstream_credentials": True,
                        "repo_password": "pw2",
                        "DELETE": False,
                    },
                    instance=types.SimpleNamespace(secret_id=None, repo_password=""),
                ),
            ],
            deleted_objects=[],
            is_valid=lambda: True,
            save=lambda commit=True: [],
        )
        view3, form3, cluster3 = _make_view_and_form(reg_formset_err)
        with mock.patch.object(
            utils_mod,
            "store_registry_password_secret",
            side_effect=[
                ("ofe-reg-first", "projects/p/secrets/ofe-reg-first/versions/1"),
                RuntimeError("API disabled"),
            ],
        ), mock.patch.object(
            utils_mod, "delete_registry_password_secret"
        ) as mock_del:
            resp3 = view3.form_valid(form3)

        self.assertEqual(resp3.status, "invalid")
        mock_del.assert_called_once_with(cluster3, "ofe-reg-first")
        err_msg = form3.add_error.call_args.args[1]
        self.assertIn("secretmanager.googleapis.com", err_msg)
        self.assertIn("roles/secretmanager.admin", err_msg)

        # 4. ClusterDeleteView cleans up OFE-managed secrets only after DB delete succeeds
        del_view = views_mod.ClusterDeleteView()
        del_view.object = cluster
        models_mod.ContainerRegistry.objects.filter.side_effect = (
            lambda **kw: [
                types.SimpleNamespace(secret_id="ofe-reg-del1"),
                types.SimpleNamespace(secret_id="ar-legacy-secret"),
            ]
            if kw == {"cluster": cluster}
            else []
        )
        call_order = []

        def _fake_super_delete(self_view, form_arg):
            call_order.append("db_delete")
            return types.SimpleNamespace(status="ok", form=form_arg)

        with mock.patch.object(
            _DummyViewBase, "form_valid", _fake_super_delete
        ), mock.patch.object(
            utils_mod,
            "delete_registry_password_secret",
            side_effect=lambda *args: call_order.append(("secret_delete", args)),
        ) as mock_del:
            del_view.form_valid(mock.MagicMock())
        mock_del.assert_called_once_with(cluster, "ofe-reg-del1")
        self.assertEqual(
            call_order,
            ["db_delete", ("secret_delete", (cluster, "ofe-reg-del1"))],
        )

        with mock.patch.object(
            _DummyViewBase,
            "form_valid",
            side_effect=RuntimeError("db failure"),
        ), mock.patch.object(
            utils_mod, "delete_registry_password_secret"
        ) as mock_del_fail:
            with self.assertRaises(RuntimeError):
                del_view.form_valid(mock.MagicMock())
        mock_del_fail.assert_not_called()


if __name__ == "__main__":
    unittest.main()
