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
NS = types.SimpleNamespace


class _StubValidationError(Exception):
    pass


class _StubNotFound(Exception):
    code = 404


class _DummyFormBase:
    class Meta:
        pass

    def __init__(self, cleaned_data=None, instance=None, fields=None):
        self.cleaned_data = {} if cleaned_data is None else cleaned_data
        self.instance = instance
        if fields is not None:
            self.fields = fields

    def clean(self):
        return self.cleaned_data


class _DummyField:
    def __init__(self, *args, **kwargs):
        self.args, self.kwargs = args, kwargs


class _DummyViewBase:
    def form_valid(self, form):
        return NS(status="ok", form=form)

    def form_invalid(self, form):
        return NS(status="invalid", form=form)


def _stub_modules(*names):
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


_FORMS_MODEL_NAMES = (
    "Application ApplicationInstallationLocation AuthorisedUser Benchmark "
    "C2Callback Cluster ClusterPartition ComputeInstance ContainerApplication "
    "ContainerJob ContainerRegistry Credential CustomInstallationApplication "
    "Filesystem FilesystemExport FilesystemImpl GCPFilestoreFilesystem Image "
    "Job MountPoint Role SpackApplication StartupScript StateNamespace Task "
    "User VirtualNetwork VirtualSubnet Workbench WorkbenchMountPoint "
    "WorkbenchPreset"
).split()


def _dynamic_models_stub(mod, populate=()):
    for name in populate:
        setattr(mod, name, type(name, (), {"objects": mock.MagicMock()}))

    def _getattr(name):
        if name.startswith("__"):
            raise AttributeError(name)
        val = _DummyField if name.endswith("Validator") else type(name, (), {"objects": mock.MagicMock()})
        setattr(mod, name, val)
        return val

    mod.__getattr__ = _getattr
    return mod


def _load_module(name, rel_path, stubs):
    with mock.patch.dict(sys.modules, stubs):
        spec = importlib.util.spec_from_file_location(name, GHPCFE_DIR / rel_path)
        assert spec is not None and spec.loader is not None
        module = importlib.util.module_from_spec(spec)
        sys.modules[name] = module
        spec.loader.exec_module(module)
    return module


def _load_utils(sm_client=None, name="utils_secret_test_mod"):
    stubs = _stub_modules(
        "google.cloud.secretmanager",
        "google.oauth2.service_account",
        "google.api_core.exceptions",
        "yaml",
    )
    sm_client = sm_client or mock.MagicMock()
    stubs["google.cloud.secretmanager"].SecretManagerServiceClient = mock.MagicMock(
        return_value=sm_client
    )
    fake_creds = mock.MagicMock()
    fake_creds.with_scopes.return_value = fake_creds
    stubs["google.oauth2.service_account"].Credentials = NS(
        from_service_account_info=mock.MagicMock(return_value=fake_creds)
    )
    stubs["google.api_core.exceptions"].NotFound = _StubNotFound
    stubs["yaml"].safe_load = lambda *a, **kw: {}
    return _load_module(name, "cluster_manager/utils.py", stubs), stubs


def _load_forms():
    pkg = "reg_forms_pkg"
    utils_mod, _ = _load_utils(name=f"{pkg}.cluster_manager.utils")
    stubs = _stub_modules(
        f"{pkg}.models",
        f"{pkg}.cluster_manager",
        f"{pkg}.views.view_utils",
        "django.forms",
        "django.contrib.auth.forms",
        "django.db.models",
        "django.utils.html",
        "crispy_forms.helper",
        "crispy_forms.layout",
        "crispy_forms.bootstrap",
    )
    models_mod = _dynamic_models_stub(stubs[f"{pkg}.models"], populate=_FORMS_MODEL_NAMES)
    for attr in ("RegexValidator", "MinValueValidator", "MaxLengthValidator"):
        setattr(models_mod, attr, _DummyField)
    df = stubs["django.forms"]
    df.ModelForm = df.Form = _DummyFormBase
    df.ValidationError = _StubValidationError
    df.__getattr__ = lambda _n: _DummyField
    stubs["django.contrib.auth.forms"].__getattr__ = lambda _n: _DummyFormBase
    stubs["django.db.models"].Q = mock.MagicMock()
    stubs["django.utils.html"].format_html = lambda fmt, *a, **kw: fmt.format(*a, **kw)
    for mod in ("crispy_forms.helper", "crispy_forms.layout", "crispy_forms.bootstrap"):
        stubs[mod].__getattr__ = lambda _n: mock.MagicMock()
    cm = stubs[f"{pkg}.cluster_manager"]
    cm.utils = stubs[f"{pkg}.cluster_manager.utils"] = utils_mod
    cm.__getattr__ = lambda _n: mock.MagicMock()
    stubs[f"{pkg}.views.view_utils"].RegistryDataHelper = mock.MagicMock()
    return _load_module(f"{pkg}.forms", "forms.py", stubs)


def _load_clusterinfo():
    pkg = "reg_ci_pkg"
    utils_mod, _ = _load_utils(name=f"{pkg}.cluster_manager.utils")
    stubs = _stub_modules(
        f"{pkg}.cluster_manager",
        f"{pkg}.models",
        f"{pkg}.grafana",
        "django.core.exceptions",
        "django.template",
        "django.utils",
        "google.api_core.exceptions",
        "website.settings",
    )
    cm = stubs[f"{pkg}.cluster_manager"]
    cm.c2 = stubs[f"{pkg}.cluster_manager.c2"] = mock.MagicMock()
    cm.cloud_info = stubs[f"{pkg}.cluster_manager.cloud_info"] = mock.MagicMock()
    cm.utils = stubs[f"{pkg}.cluster_manager.utils"] = utils_mod
    models_mod = _dynamic_models_stub(stubs[f"{pkg}.models"])
    stubs["django.core.exceptions"].ValidationError = _StubValidationError
    stubs["django.template"].engines = {"django": mock.MagicMock()}
    stubs["django.utils"].timezone = mock.MagicMock()
    stubs["google.api_core.exceptions"].PermissionDenied = type("PermissionDenied", (Exception,), {})
    stubs["website.settings"].SITE_NAME = "test-site"
    return (
        _load_module(f"{pkg}.cluster_manager.clusterinfo", "cluster_manager/clusterinfo.py", stubs),
        utils_mod,
        models_mod,
    )


def _load_clusters_view():
    pkg = "reg_views_pkg"
    utils_mod, _ = _load_utils(name=f"{pkg}.cluster_manager.utils")
    utils_mod.load_config = lambda: {"server": {"gcs_bucket": "test-bucket"}}
    stubs = _stub_modules(
        "asgiref.sync",
        f"{pkg}.models",
        f"{pkg}.serializers",
        f"{pkg}.permissions",
        f"{pkg}.forms",
        f"{pkg}.cluster_manager.clusterinfo",
        f"{pkg}.views.asyncview",
        f"{pkg}.views.view_utils",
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
    stubs["rest_framework.decorators"].action = lambda *a, **kw: (lambda fn: fn)
    for mod in (
        "rest_framework.viewsets",
        "rest_framework.authentication",
        "rest_framework.permissions",
        "django.contrib.auth.mixins",
        f"{pkg}.serializers",
        f"{pkg}.forms",
    ):
        stubs[mod].__getattr__ = lambda name: type(name, (), {})
    stubs["rest_framework.response"].Response = mock.MagicMock()
    for mod in ("django.shortcuts", "django.http", "django.utils.timezone", "django.contrib.auth.views"):
        stubs[mod].__getattr__ = lambda _n: mock.MagicMock()
    stubs["django.db"].transaction = NS(
        atomic=mock.MagicMock(
            return_value=mock.MagicMock(__enter__=lambda s: None, __exit__=lambda s, *a: False)
        )
    )
    stubs["django.db.models"].Q = type("Q", (), {})
    stubs["django.contrib"].messages = mock.MagicMock()
    stubs["django.core.exceptions"].ValidationError = _StubValidationError
    stubs["django.urls"].reverse = lambda name, **kw: f"/{name}/{kw}"
    stubs["django.forms"].inlineformset_factory = lambda *a, **kw: None
    for mod in ("django.views", "django.views.generic", "django.views.generic.edit"):
        stubs[mod].__getattr__ = lambda _n: _DummyViewBase

    models_mod = _dynamic_models_stub(stubs[f"{pkg}.models"])
    models_mod.FilesystemImpl = NS(BUILT_IN="b")
    perms = stubs[f"{pkg}.permissions"]
    perms.ClusterAdminRequiredMixin = type("CARM", (), {})
    perms.filter_clusters_for_user = perms.is_cluster_admin = mock.MagicMock()
    cm = stubs[f"{pkg}.cluster_manager"]
    cm.cloud_info = cm.c2 = mock.MagicMock()
    cm.utils = stubs[f"{pkg}.cluster_manager.utils"] = utils_mod
    stubs[f"{pkg}.cluster_manager.clusterinfo"].ClusterInfo = mock.MagicMock()
    stubs[f"{pkg}.views.asyncview"].BackendAsyncView = mock.MagicMock()
    vu = stubs[f"{pkg}.views.view_utils"]
    vu.TerraformLogFile = type("TLF", (), {})
    vu.GCSFile = type("GCSF", (), {})
    vu.StreamingFileView = type("SFV", (_DummyViewBase,), {})
    return (
        _load_module(f"{pkg}.views.clusters", "views/clusters.py", stubs),
        utils_mod,
        models_mod,
    )


class RegistrySecretManagerTests(unittest.TestCase):
    """Tests for ContainerRegistryForm, Secret Manager helpers, ClusterInfo, and views."""

    def test_container_registry_form_validates_managed_or_legacy_credentials(self):
        forms_mod = _load_forms()
        self.assertNotIn("repo_password", forms_mod.ContainerRegistryForm.Meta.fields)
        self.assertEqual(
            forms_mod.ContainerRegistryForm.field_order,
            [
                "format", "repo_mode", "repo_mirror_url", "repo_username",
                "repo_password", "use_public_repository", "use_upstream_credentials",
            ],
        )
        base = {
            "repo_mode": "REMOTE_REPOSITORY",
            "use_public_repository": True,
            "use_upstream_credentials": True,
            "repo_username": "alice",
            "repo_password": "",
        }

        def _make_form(instance, pw="", with_field=False):
            pw_field = NS(widget=NS(attrs={}))
            form = forms_mod.ContainerRegistryForm(
                cleaned_data={**base, "repo_password": pw},
                instance=instance,
                fields={"repo_password": pw_field} if with_field else None,
            )
            form.add_error = mock.MagicMock()
            return form, pw_field

        # Existing OFE-managed secret allows blank password and sets placeholder
        f_managed, pw_field = _make_form(NS(secret_id="ofe-reg-existing", repo_password=""), with_field=True)
        self.assertEqual(f_managed.clean()["repo_username"], "alice")
        self.assertEqual(pw_field.widget.attrs.get("placeholder"), "Leave blank to keep stored password")

        # Legacy unmigrated DB password and soft-deleted rows allow blank form password
        for inst in (
            NS(secret_id="ar-repo-secret", repo_password="legacy-pw"),
            NS(status="d", secret_id="", repo_password=""),
        ):
            f_ok, _ = _make_form(inst)
            self.assertEqual(f_ok.clean()["repo_username"], "alice")
            f_ok.add_error.assert_not_called()

        # Legacy empty DB password or missing secret requires re-entering password
        for inst in (NS(secret_id="ar-repo-secret", repo_password=""), NS(secret_id=None, repo_password="")):
            f_bad, bad_field = _make_form(inst, with_field=True)
            self.assertNotIn("placeholder", bad_field.widget.attrs)
            with self.assertRaisesRegex(_StubValidationError, "repo_password is required"):
                f_bad.clean()
            f_bad.add_error.assert_called_once_with(
                "repo_password", "Password is required when using upstream credentials."
            )

        # New registry with submitted password succeeds
        f_new, _ = _make_form(NS(secret_id=None, repo_password=""), pw="fresh-password")
        self.assertEqual(f_new.clean()["repo_password"], "fresh-password")
        f_new.add_error.assert_not_called()

    def test_store_delete_and_destroy_version_helpers(self):
        sm = mock.MagicMock()
        sm.create_secret.return_value = NS(name="projects/proj-1/secrets/ofe-reg-created")
        sm.add_secret_version.return_value = NS(name="projects/proj-1/secrets/ofe-reg-created/versions/1")
        utils_mod, stubs = _load_utils(sm_client=sm)
        cluster = NS(project_id="proj-1", cloud_credential=NS(detail=json.dumps({"project_id": "proj-1"})))

        with mock.patch.dict(sys.modules, stubs):
            with self.assertRaises(ValueError):
                utils_mod.store_registry_password_secret(cluster, NS(secret_id=None), "")

            # New secret creation
            sid, ver = utils_mod.store_registry_password_secret(cluster, NS(secret_id=None), "my-token-123")
            self.assertTrue(sid.startswith("ofe-reg-"))
            self.assertEqual(ver, "projects/proj-1/secrets/ofe-reg-created/versions/1")
            sm.create_secret.assert_called_once_with(
                parent="projects/proj-1", secret_id=sid, secret={"replication": {"automatic": {}}}
            )
            sm.add_secret_version.assert_called_once_with(
                parent="projects/proj-1/secrets/ofe-reg-created", payload={"data": b"my-token-123"}
            )

            # Rotating existing OFE-managed secret adds a version without re-creating
            sm.reset_mock()
            sm.add_secret_version.return_value = NS(name="projects/proj-1/secrets/ofe-reg-existing/versions/2")
            self.assertEqual(
                utils_mod.store_registry_password_secret(cluster, NS(secret_id="ofe-reg-existing"), "rotated"),
                ("ofe-reg-existing", "projects/proj-1/secrets/ofe-reg-existing/versions/2"),
            )
            sm.create_secret.assert_not_called()

            # Out-of-band deleted OFE secret recovers on 404 NotFound
            sm.reset_mock()
            sm.create_secret.return_value = NS(name="projects/proj-1/secrets/ofe-reg-existing")
            sm.add_secret_version.side_effect = [
                _StubNotFound("gone"),
                NS(name="projects/proj-1/secrets/ofe-reg-existing/versions/1"),
            ]
            self.assertEqual(
                utils_mod.store_registry_password_secret(cluster, NS(secret_id="ofe-reg-existing"), "repaired"),
                ("ofe-reg-existing", "projects/proj-1/secrets/ofe-reg-existing/versions/1"),
            )
            sm.create_secret.assert_called_once_with(
                parent="projects/proj-1", secret_id="ofe-reg-existing", secret={"replication": {"automatic": {}}}
            )
            self.assertEqual(sm.add_secret_version.call_count, 2)

            # Legacy ar-* secret_id creates a fresh ofe-reg-* secret
            sm.reset_mock()
            sm.add_secret_version.side_effect = None
            sm.create_secret.return_value = NS(name="projects/proj-1/secrets/ofe-reg-migrated")
            sm.add_secret_version.return_value = NS(name="projects/proj-1/secrets/ofe-reg-migrated/versions/1")
            migrated_id, _ = utils_mod.store_registry_password_secret(
                cluster, NS(secret_id="ar-cluster-abcd-secret"), "migrated"
            )
            self.assertTrue(migrated_id.startswith("ofe-reg-"))
            sm.create_secret.assert_called_once()

            # Failed add_secret_version cleans up newly created secret, but not an existing one
            sm.reset_mock()
            sm.add_secret_version.side_effect = RuntimeError("quota")
            with self.assertRaises(RuntimeError):
                utils_mod.store_registry_password_secret(cluster, NS(secret_id=None), "pw")
            sm.delete_secret.assert_called_once_with(name="projects/proj-1/secrets/ofe-reg-migrated")

            sm.reset_mock()
            with self.assertRaises(RuntimeError):
                utils_mod.store_registry_password_secret(cluster, NS(secret_id="ofe-reg-existing"), "pw")
            sm.delete_secret.assert_not_called()

            # ID validation, best-effort delete, and best-effort version destroy
            self.assertTrue(utils_mod.is_ofe_managed_registry_secret("ofe-reg-abc123"))
            for bad in ("ar-repo-secret", "ofe-reg-bad/path", None):
                self.assertFalse(utils_mod.is_ofe_managed_registry_secret(bad))

            sm.reset_mock()
            not_found_del = RuntimeError("not found")
            not_found_del.code = 404
            sm.delete_secret.side_effect = [None, not_found_del, RuntimeError("net")]
            self.assertTrue(utils_mod.delete_registry_password_secret(cluster, "ofe-reg-orphan1"))
            self.assertFalse(utils_mod.delete_registry_password_secret(cluster, "ar-legacy-secret"))
            self.assertTrue(utils_mod.delete_registry_password_secret(cluster, "ofe-reg-gone"))
            self.assertFalse(utils_mod.delete_registry_password_secret(cluster, "ofe-reg-orphan2"))
            self.assertEqual(
                sm.delete_secret.call_args_list,
                [
                    mock.call(name="projects/proj-1/secrets/ofe-reg-orphan1"),
                    mock.call(name="projects/proj-1/secrets/ofe-reg-gone"),
                    mock.call(name="projects/proj-1/secrets/ofe-reg-orphan2"),
                ],
            )

            sm.reset_mock()
            ver_name = "projects/12345/secrets/ofe-reg-abc/versions/3"
            sm.destroy_secret_version.side_effect = [None, RuntimeError("transient")]
            utils_mod.destroy_registry_password_secret_version(cluster, ver_name)
            for bad_ver in (
                "projects/12345/secrets/ofe-reg-abc/versions/latest",
                "projects/12345/secrets/ar-legacy/versions/1",
                None,
            ):
                utils_mod.destroy_registry_password_secret_version(cluster, bad_ver)
            utils_mod.destroy_registry_password_secret_version(cluster, ver_name)
            self.assertEqual(sm.destroy_secret_version.call_count, 2)

    def test_clusterinfo_prepare_extract_and_cleanup_registry_secrets(self):
        ci_mod, utils_mod, models_mod = _load_clusterinfo()
        rendered_contexts = []

        class _CapturingTemplate:
            def render(self, context):
                rendered_contexts.append(dict(context))
                return f"id: {context['registry_id']}"

        class _QS(list):
            def exists(self):
                return bool(self)

        def _reg(rid, **kw):
            base = dict(
                id=rid, repo_mode="REMOTE_REPOSITORY", format="DOCKER",
                use_public_repository=True, repo_mirror_url=None, repo_username="alice",
                repo_password="", use_upstream_credentials=True, secret_id=None,
                repository_id=None, status="n",
                get_project_id=lambda: "proj-1",
                get_registry_url=lambda: f"us-docker.pkg.dev/proj-1/r{rid}",
                save=mock.MagicMock(),
            )
            return NS(**{**base, **kw})

        reg_legacy = _reg(1, secret_id="ar-old-secret", repo_password="migrate-me")
        reg_managed = _reg(2, secret_id="ofe-reg-keep123")
        reg_no_auth = _reg(3, use_upstream_credentials=False, secret_id="ofe-reg-unused", repo_password="stale")
        reg_std = _reg(4, repo_mode="STANDARD_REPOSITORY", use_upstream_credentials=False)

        cluster = NS(
            id=10, name="demo", project_id="proj-1", use_containers=True,
            container_registry_relations=mock.MagicMock(),
        )
        cluster.container_registry_relations.exclude.return_value = _QS([reg_legacy, reg_managed, reg_no_auth])

        ci = object.__new__(ci_mod.ClusterInfo)
        ci.cluster = cluster
        ci.env = mock.MagicMock()
        ci.env.get_template.return_value = _CapturingTemplate()

        with mock.patch.object(
            utils_mod, "store_registry_password_secret",
            return_value=("ofe-reg-migrated1", "projects/proj-1/secrets/ofe-reg-migrated1/versions/1"),
        ) as mock_store:
            _, has_regs = ci._prepare_ghpc_artifact_registry()

        self.assertTrue(has_regs)
        mock_store.assert_called_once_with(cluster, reg_legacy, "migrate-me")
        self.assertEqual((reg_legacy.secret_id, reg_legacy.repo_password), ("ofe-reg-migrated1", ""))
        reg_legacy.save.assert_called_once_with(update_fields=["status", "secret_id", "repo_password"])
        reg_managed.save.assert_called_once_with(update_fields=["status"])
        self.assertEqual(reg_no_auth.repo_password, "")
        reg_no_auth.save.assert_called_once_with(update_fields=["status", "repo_password"])
        self.assertEqual(
            [c["repo_password_secret_version"] for c in rendered_contexts],
            [
                "projects/proj-1/secrets/ofe-reg-migrated1/versions/latest",
                "projects/proj-1/secrets/ofe-reg-keep123/versions/latest",
                None,
            ],
        )

        # Fails fast when upstream credentials are enabled without a managed secret
        reg_unmanaged = _reg(5, secret_id="ar-legacy-only", repo_password="")
        cluster.container_registry_relations.exclude.return_value = _QS([reg_unmanaged])
        with self.assertRaisesRegex(ValueError, "without a managed Secret Manager secret"):
            ci._prepare_ghpc_artifact_registry()
        reg_unmanaged.save.assert_not_called()

        # extract_and_update_registry_info preserves ofe-reg-*, skips soft-deleted rows,
        # and does not synthesize {repo_id}-secret when secret_id is missing
        reg_soft_del = _reg(7, status="d", secret_id="ofe-reg-soft-del")
        reg_missing_sec = _reg(8, status="n", secret_id=None)
        by_id = {2: reg_managed, 4: reg_std, 7: reg_soft_del, 8: reg_missing_sec}
        cluster.container_registry_relations.filter.side_effect = lambda id: NS(first=lambda: by_id.get(id))
        ci.extract_and_update_registry_info({
            "resources": [
                {"module": f"module.registry_{rid}", "type": "google_artifact_registry_repository",
                 "instances": [{"attributes": {"repository_id": f"ar-demo-{rid}"}}]}
                for rid in (2, 4, 7, 8)
            ]
        })
        self.assertEqual((reg_managed.secret_id, reg_managed.status), ("ofe-reg-keep123", "r"))
        self.assertEqual((reg_std.secret_id, reg_std.status), (None, "r"))
        self.assertEqual(reg_soft_del.status, "d")
        reg_soft_del.save.assert_not_called()
        self.assertEqual((reg_missing_sec.secret_id, reg_missing_sec.status), (None, "i"))

        # _cleanup_unused_registry_secrets retains secret_id when deletion fails,
        # and clears it only once deletion succeeds.
        reg_no_auth.save.reset_mock()
        models_mod.ContainerRegistry.objects.filter.side_effect = (
            lambda **kw: [reg_managed, reg_no_auth, reg_soft_del, reg_std] if kw == {"cluster": cluster} else []
        )
        with mock.patch.object(utils_mod, "delete_registry_password_secret", return_value=False) as mock_del_fail:
            ci._cleanup_unused_registry_secrets()
        self.assertEqual(
            mock_del_fail.call_args_list,
            [mock.call(cluster, "ofe-reg-unused"), mock.call(cluster, "ofe-reg-soft-del")],
        )
        self.assertEqual((reg_no_auth.secret_id, reg_soft_del.secret_id), ("ofe-reg-unused", "ofe-reg-soft-del"))
        reg_no_auth.save.assert_not_called()
        reg_soft_del.save.assert_not_called()

        with mock.patch.object(utils_mod, "delete_registry_password_secret", return_value=True) as mock_del:
            ci._cleanup_unused_registry_secrets()
        self.assertEqual(
            mock_del.call_args_list,
            [mock.call(cluster, "ofe-reg-unused"), mock.call(cluster, "ofe-reg-soft-del")],
        )
        self.assertEqual((reg_no_auth.secret_id, reg_soft_del.secret_id, reg_managed.secret_id), ("", "", "ofe-reg-keep123"))
        reg_no_auth.save.assert_called_once_with(update_fields=["secret_id"])
        reg_soft_del.save.assert_called_once_with(update_fields=["secret_id"])

        # _apply_terraform with use_containers=False preserves secrets on failure, deletes on success
        cluster.use_containers, cluster.num_login_nodes, cluster.save = False, 0, mock.MagicMock()
        ci.get_terraform_dir = lambda: pathlib.Path("/tmp/tf")
        ci._get_credentials_file = lambda: "/tmp/creds.json"
        ci._get_service_accounts = lambda _s: []
        ci._apply_service_account_permissions = ci._configure_spack_install_loc = mock.MagicMock()
        ci._create_model_instances_from_tf_state = lambda _s, _f: []
        reg_disabled = _reg(6, status="r", secret_id="ofe-reg-disabled")
        models_mod.ContainerRegistry.objects.filter.side_effect = (
            lambda **kw: [reg_disabled] if kw == {"cluster": cluster} else []
        )
        with mock.patch.object(
            utils_mod, "run_terraform",
            side_effect=ci_mod.subprocess.CalledProcessError(1, ["terraform", "apply"]),
        ), mock.patch.object(utils_mod, "delete_registry_password_secret") as mock_del_fail:
            with self.assertRaises(ci_mod.subprocess.CalledProcessError):
                ci._apply_terraform()
        mock_del_fail.assert_not_called()

        with mock.patch.object(utils_mod, "run_terraform"), mock.patch.object(
            utils_mod, "get_terraform_state", return_value={"resources": []}
        ), mock.patch.object(utils_mod, "delete_registry_password_secret") as mock_del_ok:
            ci._apply_terraform()
        mock_del_ok.assert_called_once_with(cluster, "ofe-reg-disabled")
        self.assertEqual(reg_disabled.secret_id, "")
        reg_disabled.save.assert_called_once_with(update_fields=["secret_id"])

        # _destroy_terraform retains secret_id when deletion fails, and clears it on success
        cluster.cloud_id, cluster.controller_node = "demo-id", None
        cluster.login_nodes = mock.MagicMock()
        models_mod.Cluster.objects.get.return_value = cluster
        ci.config = {"server": {"gcs_bucket": "b"}}
        ci._sweep_orphaned_compute_nodes = mock.MagicMock()
        models_mod.ContainerRegistry.objects.filter.side_effect = (
            lambda **kw: [reg_managed, reg_std] if kw == {"cluster": cluster} else []
        )
        reg_managed.save.reset_mock()
        with mock.patch.object(utils_mod, "run_terraform"), mock.patch.object(
            utils_mod, "delete_registry_password_secret", return_value=False
        ) as mock_del_fail:
            ci._destroy_terraform()
        mock_del_fail.assert_called_once_with(cluster, "ofe-reg-keep123")
        self.assertEqual((reg_managed.secret_id, reg_managed.status), ("ofe-reg-keep123", "d"))
        reg_managed.save.assert_called_once_with(update_fields=["status", "secret_id"])

        reg_managed.save.reset_mock()
        with mock.patch.object(utils_mod, "run_terraform"), mock.patch.object(
            utils_mod, "delete_registry_password_secret", return_value=True
        ) as mock_del:
            ci._destroy_terraform()
        mock_del.assert_called_once_with(cluster, "ofe-reg-keep123")
        self.assertEqual((reg_managed.secret_id, reg_managed.status), ("", "d"))
        reg_managed.save.assert_called_once_with(update_fields=["status", "secret_id"])
        models_mod.ContainerRegistry.objects.filter.side_effect = None

        # Template and admin invariants
        tmpl = (GHPCFE_DIR / "templates/blueprint/artifact_registry_config.yaml.j2").read_text(encoding="utf-8")
        self.assertEqual(tmpl.count("{% if "), tmpl.count("{% endif %}"))
        s_start = tmpl.index("{% if repo_password_secret_version %}")
        secret_block = tmpl[s_start : tmpl.index("{% endif %}", s_start)]
        self.assertIn("repo_password_secret_version:", secret_block)
        self.assertIn("grant_secret_accessor: true", secret_block)
        self.assertNotIn("repo_password:", tmpl)
        if importlib.util.find_spec("django") is not None:
            from django.template import Context, Engine  # pylint: disable=import-outside-toplevel

            django_tmpl = Engine().from_string(tmpl)
            r_with = ci.indent_text(django_tmpl.render(Context(rendered_contexts[0])), 1)
            r_without = ci.indent_text(django_tmpl.render(Context(rendered_contexts[2])), 1)
            self.assertIn("grant_secret_accessor: true", r_with)
            self.assertNotIn("grant_secret_accessor", r_without)
            if importlib.util.find_spec("yaml") is not None:
                import yaml  # pylint: disable=import-outside-toplevel

                parsed = yaml.safe_load(f"{r_with}\n\n{r_without}")
                self.assertEqual(
                    parsed[0]["settings"]["repo_password_secret_version"],
                    "projects/proj-1/secrets/ofe-reg-migrated1/versions/latest",
                )
                self.assertTrue(parsed[0]["settings"]["grant_secret_accessor"])
                self.assertNotIn("grant_secret_accessor", parsed[1]["settings"])
        self.assertIn('exclude = ("repo_password",)', (GHPCFE_DIR / "admin.py").read_text(encoding="utf-8"))

    def test_cluster_update_and_delete_views_manage_secret_lifecycle(self):
        views_mod, utils_mod, models_mod = _load_clusters_view()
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

        def _reg_form(inst, pw="", delete=False):
            return _DummyFormBase(
                cleaned_data={
                    "repo_mode": "REMOTE_REPOSITORY",
                    "use_upstream_credentials": True,
                    "repo_password": pw,
                    "DELETE": delete,
                },
                instance=inst,
            )

        def _formset(forms=(), deleted=(), saved=()):
            return NS(
                forms=list(forms),
                deleted_objects=list(deleted),
                is_valid=lambda: True,
                save=lambda commit=True: list(saved),
            )

        def _view_and_form(reg_formset, parts=(), cloud_state="m"):
            cluster = NS(
                pk=77, name="demo", status="r", cloud_state=cloud_state, use_containers=True,
                cloud_zone="us-central1-a", cloud_region="us-central1", spackdir="/opt/cluster/spack",
                controller_instance_type="n2-standard-4", login_node_instance_type="n2-standard-4",
                controller_disk_type="pd-standard", controller_disk_size=100,
                login_node_disk_type="pd-standard", login_node_disk_size=100,
                subnet=NS(cloud_region="us-central1", cloud_id="sub-1"),
                cloud_credential=NS(detail='{"project_id":"p"}'),
                mount_points=NS(exclude=lambda **kw: []),
            )
            ctx = {
                "mountpoints_formset": NS(
                    forms=[NS(cleaned_data={"mount_path": "/opt/cluster"})],
                    is_valid=lambda: True, save=lambda: [],
                ),
                "cluster_partitions_formset": NS(
                    forms=[], is_valid=lambda: True, save=lambda: list(parts),
                ),
                "container_registry_formset": reg_formset,
            }
            view = views_mod.ClusterUpdateView()
            view.object, view.request = cluster, NS(user=NS(username="admin"))
            view.get_context_data = lambda **kw: ctx
            form = NS(instance=cluster, save=lambda: cluster, add_error=mock.MagicMock())
            return view, form, cluster

        # 1. Attaches secret_id + cluster FK even when formset.save(commit=False) returns [],
        #    migrates legacy DB repo_password when form password is blank, keeps existing managed
        #    secret on blank password, ignores DELETE=True, and defers deletion on running clusters.
        legacy_inst = NS(secret_id="ar-old-secret", repo_password="legacy-db-password", cluster=None, save=mock.MagicMock())
        kept_inst = NS(secret_id="ofe-reg-kept", repo_password="stale-db-password", cluster=None, save=mock.MagicMock())
        deleted_inst = NS(secret_id="ofe-reg-removed", delete=mock.MagicMock(), save=mock.MagicMock())
        view, form, cluster = _view_and_form(
            _formset(
                [_reg_form(legacy_inst), _reg_form(kept_inst), _reg_form(deleted_inst, pw="ignored", delete=True)],
                deleted=[deleted_inst],
                saved=[kept_inst],
            )
        )
        with mock.patch.object(
            utils_mod, "store_registry_password_secret",
            return_value=("ofe-reg-new1", "projects/p/secrets/ofe-reg-new1/versions/1"),
        ) as mock_store, mock.patch.object(utils_mod, "delete_registry_password_secret") as mock_del:
            self.assertEqual(view.form_valid(form).status, "ok")
        mock_store.assert_called_once_with(cluster, legacy_inst, "legacy-db-password")
        self.assertEqual((legacy_inst.secret_id, legacy_inst.repo_password), ("ofe-reg-new1", ""))
        self.assertEqual((kept_inst.secret_id, kept_inst.repo_password), ("ofe-reg-kept", ""))
        self.assertIs(legacy_inst.cluster, cluster)
        legacy_inst.save.assert_called_once()
        deleted_inst.delete.assert_called_once()
        deleted_inst.save.assert_not_called()
        mock_del.assert_not_called()
        self.assertEqual(deleted_inst.secret_id, "ofe-reg-removed")

        # Unprovisioned cluster (cloud_state="nm") retains secret_id on delete failure,
        # and clears secret_id when deletion succeeds.
        del_unprov_fail = NS(secret_id="ofe-reg-unprov-fail", delete=mock.MagicMock(), save=mock.MagicMock())
        del_unprov_ok = NS(secret_id="ofe-reg-unprov-ok", delete=mock.MagicMock(), save=mock.MagicMock())
        view_u, form_u, cluster_u = _view_and_form(
            _formset(deleted=[del_unprov_fail, del_unprov_ok]), cloud_state="nm"
        )
        with mock.patch.object(
            utils_mod, "delete_registry_password_secret", side_effect=[False, True]
        ) as mock_del_u:
            self.assertEqual(view_u.form_valid(form_u).status, "ok")
        del_unprov_fail.delete.assert_called_once()
        del_unprov_ok.delete.assert_called_once()
        self.assertEqual(
            mock_del_u.call_args_list,
            [
                mock.call(cluster_u, "ofe-reg-unprov-fail"),
                mock.call(cluster_u, "ofe-reg-unprov-ok"),
            ],
        )
        self.assertEqual(del_unprov_fail.secret_id, "ofe-reg-unprov-fail")
        del_unprov_fail.save.assert_not_called()
        self.assertEqual(del_unprov_ok.secret_id, "")
        del_unprov_ok.save.assert_called_once_with(update_fields=["secret_id"])

        # get_container_registry_formset excludes status="d" and uses unbound extra=1 when empty
        qs_active, qs_filtered = mock.MagicMock(), mock.MagicMock()
        qs_active.exists.return_value = True
        qs_filtered.exclude.return_value = qs_active
        models_mod.ContainerRegistry.objects.filter.side_effect = (
            lambda **kw: qs_filtered if kw == {"cluster": cluster} else mock.MagicMock()
        )
        captured, factory_kw = {}, {}
        view_fs = views_mod.ClusterUpdateView()
        view_fs.object, view_fs.request = cluster, NS(POST={})
        with mock.patch.object(
            views_mod, "ContainerRegistry", mock.MagicMock(objects=models_mod.ContainerRegistry.objects)
        ) as mock_cr, mock.patch.object(
            views_mod, "inlineformset_factory",
            side_effect=lambda *_a, **fkw: factory_kw.update(fkw) or (
                lambda instance=None, **kw: captured.update(instance=instance, **kw) or "formset"
            ),
        ):
            self.assertEqual(view_fs.get_container_registry_formset(), "formset")
            self.assertEqual(factory_kw["extra"], 0)
            qs_active.exists.return_value = False
            self.assertEqual(view_fs.get_container_registry_formset(), "formset")
            self.assertEqual(factory_kw["extra"], 1)
        self.assertEqual(qs_filtered.exclude.call_args_list, [mock.call(status="d")] * 2)
        self.assertIs(captured["queryset"], qs_active)
        mock_cr.assert_not_called()
        models_mod.ContainerRegistry.objects.filter.side_effect = None

        # 2. In-transaction ValidationError and non-ValidationError both roll back created secrets
        #    and destroy rotated versions while keeping deleted_objects' secrets intact.
        existing_inst = NS(secret_id="ofe-reg-live", repo_password="", save=mock.MagicMock())
        new_inst = NS(secret_id=None, repo_password="", save=mock.MagicMock())
        rb_deleted = NS(secret_id="ofe-reg-keep-on-rollback", delete=mock.MagicMock())
        rb_fs = _formset(
            [_reg_form(existing_inst, pw="rotated-pw"), _reg_form(new_inst, pw="brand-new-pw")],
            deleted=[rb_deleted],
            saved=[existing_inst, new_inst],
        )
        bad_part = NS(
            machine_type="n2-standard-4", enable_hyperthreads=True, enable_tier1_networking=True,
            GPU_type=None, boot_disk_type="pd-standard", reservation_name=None,
        )
        view2, form2, cluster2 = _view_and_form(rb_fs, parts=[bad_part])
        with mock.patch.object(
            utils_mod, "store_registry_password_secret",
            side_effect=[
                ("ofe-reg-live", "projects/p/secrets/ofe-reg-live/versions/9"),
                ("ofe-reg-orphan", "projects/p/secrets/ofe-reg-orphan/versions/1"),
            ],
        ), mock.patch.object(utils_mod, "delete_registry_password_secret") as mock_del, mock.patch.object(
            utils_mod, "destroy_registry_password_secret_version"
        ) as mock_destroy:
            self.assertEqual(view2.form_valid(form2).status, "invalid")
        mock_del.assert_called_once_with(cluster2, "ofe-reg-orphan")
        mock_destroy.assert_called_once_with(cluster2, "projects/p/secrets/ofe-reg-live/versions/9")

        new_inst.secret_id = None
        view_e, form_e, cluster_e = _view_and_form(rb_fs)
        form_e.save = mock.MagicMock(side_effect=RuntimeError("db write error"))
        with mock.patch.object(
            utils_mod, "store_registry_password_secret",
            side_effect=[
                ("ofe-reg-live", "projects/p/secrets/ofe-reg-live/versions/10"),
                ("ofe-reg-orphan2", "projects/p/secrets/ofe-reg-orphan2/versions/1"),
            ],
        ), mock.patch.object(utils_mod, "delete_registry_password_secret") as mock_del_e, mock.patch.object(
            utils_mod, "destroy_registry_password_secret_version"
        ) as mock_destroy_e:
            with self.assertRaises(RuntimeError):
                view_e.form_valid(form_e)
        mock_del_e.assert_called_once_with(cluster_e, "ofe-reg-orphan2")
        mock_destroy_e.assert_called_once_with(cluster_e, "projects/p/secrets/ofe-reg-live/versions/10")

        # 3. Secret Manager store failure rolls back earlier secrets and adds remediation text
        view3, form3, cluster3 = _view_and_form(_formset([
            _reg_form(NS(secret_id=None, repo_password=""), pw="pw1"),
            _reg_form(NS(secret_id=None, repo_password=""), pw="pw2"),
        ]))
        with mock.patch.object(
            utils_mod, "store_registry_password_secret",
            side_effect=[("ofe-reg-first", "projects/p/secrets/ofe-reg-first/versions/1"), RuntimeError("API disabled")],
        ), mock.patch.object(utils_mod, "delete_registry_password_secret") as mock_del:
            self.assertEqual(view3.form_valid(form3).status, "invalid")
        mock_del.assert_called_once_with(cluster3, "ofe-reg-first")
        err_msg = form3.add_error.call_args.args[1]
        self.assertIn("secretmanager.googleapis.com", err_msg)
        self.assertIn("roles/secretmanager.admin", err_msg)

        # 4. ClusterDeleteView cleans up OFE-managed secrets only after DB delete succeeds
        del_view = views_mod.ClusterDeleteView()
        del_view.object = cluster
        models_mod.ContainerRegistry.objects.filter.side_effect = (
            lambda **kw: [NS(secret_id="ofe-reg-del1"), NS(secret_id="ar-legacy-secret")]
            if kw == {"cluster": cluster} else []
        )
        call_order = []
        with mock.patch.object(
            _DummyViewBase, "form_valid",
            lambda _s, f: call_order.append("db_delete") or NS(status="ok", form=f),
        ), mock.patch.object(
            utils_mod, "delete_registry_password_secret",
            side_effect=lambda *a: call_order.append(("secret_delete", a)),
        ) as mock_del:
            del_view.form_valid(mock.MagicMock())
        mock_del.assert_called_once_with(cluster, "ofe-reg-del1")
        self.assertEqual(call_order, ["db_delete", ("secret_delete", (cluster, "ofe-reg-del1"))])

        with mock.patch.object(_DummyViewBase, "form_valid", side_effect=RuntimeError("db failure")), mock.patch.object(
            utils_mod, "delete_registry_password_secret"
        ) as mock_del_fail:
            with self.assertRaises(RuntimeError):
                del_view.form_valid(mock.MagicMock())
        mock_del_fail.assert_not_called()


if __name__ == "__main__":
    unittest.main()
