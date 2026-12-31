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

"""Unit tests for OFE view access mixins, querysets, and log viewer templates.

Importable without Django so root pytest/unittest runs these tests directly.
"""

import ast
import asyncio
import importlib.util
import sys
import types
import unittest
from pathlib import Path
from unittest import mock

WEBSITE_DIR = Path(__file__).resolve().parents[2]
GHPCFE_DIR = WEBSITE_DIR / "ghpcfe"
VIEWS_DIR = GHPCFE_DIR / "views"
TEMPLATES_DIR = GHPCFE_DIR / "templates"


def _module(name, **attrs):
    mod = types.ModuleType(name)
    for k, v in attrs.items():
        setattr(mod, k, v)
    return mod


def _package(name, **attrs):
    pkg = _module(name, **attrs)
    pkg.__path__ = []
    return pkg


class _PermissionDenied(Exception):
    pass


class _StubLoginRequiredMixin:
    pass


class _StubUserPassesTestMixin:
    pass


class _StubSuperUserRequiredMixin(_StubLoginRequiredMixin, _StubUserPassesTestMixin):
    pass


class _StubClusterAdminRequiredMixin(_StubLoginRequiredMixin, _StubUserPassesTestMixin):
    pass


class _StubBasePermission:
    pass


class _StubIsAuthenticated:
    pass


class _StubCredentialPermission:
    pass


class _StubSessionAuthentication:
    pass


class _StubTokenAuthentication:
    pass


class _StubView:
    pass


class _StubQuerySet:
    def __init__(self, items=None):
        self.items = list(items or [])
        self.filters = []
        self.distinct_called = False
        self.none_called = False

    def filter(self, **kwargs):
        child = _StubQuerySet(self.items)
        child.filters = self.filters + [kwargs]
        child.distinct_called = self.distinct_called
        return child

    def distinct(self):
        child = _StubQuerySet(self.items)
        child.filters = list(self.filters)
        child.distinct_called = True
        return child

    def none(self):
        child = _StubQuerySet([])
        child.none_called = True
        return child

    def order_by(self, *args):
        child = _StubQuerySet(self.items)
        child.filters = list(self.filters)
        child.distinct_called = self.distinct_called
        child.none_called = self.none_called
        child.order_by_args = args
        return child


class _StubDetailView(_StubView):
    base_qs = None

    def get_queryset(self):
        return self.base_qs if self.base_qs is not None else _StubQuerySet()

    def get_context_data(self, **kwargs):
        return dict(kwargs)


class _StubListView(_StubView):
    def get_queryset(self):
        return _StubQuerySet()

    def get_context_data(self, *args, **kwargs):
        return dict(kwargs)


class _StubFormView(_StubView):
    def form_valid(self, form):
        return "ok"


class _StubUser:
    def __init__(self, is_authenticated=True, is_superuser=False, admin_role=False):
        self.is_authenticated = is_authenticated
        self.is_superuser = is_superuser
        self._admin_role = admin_role

    def has_admin_role(self):
        return self._admin_role


def _load_file(module_name, file_path, stubs):
    with mock.patch.dict(sys.modules, stubs):
        spec = importlib.util.spec_from_file_location(module_name, file_path)
        mod = importlib.util.module_from_spec(spec)
        sys.modules[module_name] = mod
        spec.loader.exec_module(mod)
        return mod


class RestFrameworkSettingsTests(unittest.TestCase):
    """Verify REST_FRAMEWORK default permission configuration."""

    def test_default_permission_classes_require_authentication(self):
        src = (WEBSITE_DIR / "website" / "settings.py").read_text(encoding="utf-8")
        tree = ast.parse(src)
        rf_node = None
        for node in tree.body:
            if isinstance(node, ast.Assign):
                for target in node.targets:
                    if isinstance(target, ast.Name) and target.id == "REST_FRAMEWORK":
                        rf_node = node.value
        self.assertIsNotNone(rf_node, "REST_FRAMEWORK assignment not found")
        rf_config = ast.literal_eval(rf_node)
        self.assertIn(
            "rest_framework.permissions.IsAuthenticated",
            rf_config.get("DEFAULT_PERMISSION_CLASSES", []),
        )


class PermissionsModuleTests(unittest.TestCase):
    """Verify is_cluster_admin and ClusterAdminRequiredMixin behavior."""

    def setUp(self):
        pkg = "ofe_perm_test"
        stubs = {
            "rest_framework": _package("rest_framework"),
            "rest_framework.permissions": _module(
                "rest_framework.permissions", BasePermission=_StubBasePermission
            ),
            "django": _package("django"),
            "django.contrib": _package("django.contrib"),
            "django.contrib.auth": _package("django.contrib.auth"),
            "django.contrib.auth.mixins": _module(
                "django.contrib.auth.mixins",
                LoginRequiredMixin=_StubLoginRequiredMixin,
                UserPassesTestMixin=_StubUserPassesTestMixin,
            ),
            pkg: _package(pkg),
            f"{pkg}.models": _module(
                f"{pkg}.models",
                Role=types.SimpleNamespace(CLUSTERADMIN=1, NORMALUSER=2, VIEWER=3),
            ),
        }
        self.perms = _load_file(
            f"{pkg}.permissions", GHPCFE_DIR / "permissions.py", stubs
        )

    def test_is_cluster_admin_handles_roles_and_superusers(self):
        fn = self.perms.is_cluster_admin
        self.assertFalse(fn(_StubUser(is_authenticated=False, is_superuser=True)))
        self.assertFalse(fn(_StubUser(is_authenticated=True, is_superuser=False, admin_role=False)))
        self.assertTrue(fn(_StubUser(is_authenticated=True, is_superuser=True, admin_role=False)))
        self.assertTrue(fn(_StubUser(is_authenticated=True, is_superuser=False, admin_role=True)))

        non_callable = types.SimpleNamespace(
            is_authenticated=True, is_superuser=False, has_admin_role=True
        )
        self.assertFalse(fn(non_callable))

    def test_cluster_admin_mixin_bases_and_test_func(self):
        mixin_cls = self.perms.ClusterAdminRequiredMixin
        self.assertTrue(issubclass(mixin_cls, _StubLoginRequiredMixin))
        self.assertTrue(issubclass(mixin_cls, _StubUserPassesTestMixin))

        inst = mixin_cls()
        inst.request = types.SimpleNamespace(
            user=_StubUser(is_authenticated=True, is_superuser=True, admin_role=False)
        )
        self.assertTrue(inst.test_func())

        inst.request = types.SimpleNamespace(
            user=_StubUser(is_authenticated=True, is_superuser=False, admin_role=False)
        )
        self.assertFalse(inst.test_func())

    def test_credential_permission_requires_superuser(self):
        perm = self.perms.CredentialPermission()
        self.assertTrue(
            perm.has_permission(
                types.SimpleNamespace(
                    user=_StubUser(
                        is_authenticated=True, is_superuser=True, admin_role=False
                    )
                ),
                None,
            )
        )
        self.assertFalse(
            perm.has_permission(
                types.SimpleNamespace(
                    user=_StubUser(
                        is_authenticated=True, is_superuser=False, admin_role=True
                    )
                ),
                None,
            )
        )
        self.assertFalse(
            perm.has_permission(
                types.SimpleNamespace(
                    user=_StubUser(
                        is_authenticated=True, is_superuser=False, admin_role=False
                    )
                ),
                None,
            )
        )
        self.assertFalse(
            perm.has_permission(
                types.SimpleNamespace(
                    user=_StubUser(
                        is_authenticated=False, is_superuser=True, admin_role=False
                    )
                ),
                None,
            )
        )
        self.assertFalse(
            perm.has_permission(types.SimpleNamespace(user=None), None)
        )
        self.assertFalse(
            perm.has_permission(types.SimpleNamespace(), None)
        )


class AsyncViewPermissionTests(unittest.TestCase):
    """Verify BackendAsyncView.test_user_is_cluster_admin delegates to is_cluster_admin."""

    def test_backend_async_admin_check_allows_superuser_and_rejects_normal_user(self):
        import asyncio

        pkg = "ofe_async_perm_test"

        class _PermissionDenied(Exception):
            pass

        def _sync_to_async(fn):
            async def _wrapper(*args, **kwargs):
                return fn(*args, **kwargs)

            return _wrapper

        def _is_cluster_admin(user):
            if not getattr(user, "is_authenticated", False):
                return False
            if bool(getattr(user, "is_superuser", False)):
                return True
            fn = getattr(user, "has_admin_role", None)
            return callable(fn) and bool(fn())

        stubs = {
            "asgiref": _package("asgiref"),
            "asgiref.sync": _module("asgiref.sync", sync_to_async=_sync_to_async),
            "django": _package("django"),
            "django.core": _module(
                "django.core",
                exceptions=types.SimpleNamespace(PermissionDenied=_PermissionDenied),
            ),
            "django.utils": _package("django.utils"),
            "django.utils.decorators": _module(
                "django.utils.decorators", classonlymethod=classmethod
            ),
            "django.views": _module(
                "django.views",
                generic=types.SimpleNamespace(View=_StubView),
            ),
            "rest_framework": _module(
                "rest_framework",
                viewsets=types.SimpleNamespace(
                    ModelViewSet=type("ModelViewSet", (), {}),
                    ReadOnlyModelViewSet=type("ReadOnlyModelViewSet", (), {}),
                ),
            ),
            "rest_framework.authentication": _module(
                "rest_framework.authentication",
                SessionAuthentication=_StubSessionAuthentication,
                TokenAuthentication=_StubTokenAuthentication,
            ),
            "rest_framework.authtoken": _package("rest_framework.authtoken"),
            "rest_framework.authtoken.models": _module(
                "rest_framework.authtoken.models", Token=type("Token", (), {})
            ),
            "rest_framework.permissions": _module(
                "rest_framework.permissions", IsAuthenticated=_StubIsAuthenticated
            ),
            pkg: _package(pkg),
            f"{pkg}.models": _module(
                f"{pkg}.models",
                Cluster=type("Cluster", (), {}),
                Task=type(
                    "Task",
                    (),
                    {"objects": types.SimpleNamespace(all=lambda: _StubQuerySet())},
                ),
            ),
            f"{pkg}.permissions": _module(
                f"{pkg}.permissions",
                is_cluster_admin=_is_cluster_admin,
            ),
            f"{pkg}.serializers": _module(
                f"{pkg}.serializers",
                TaskSerializer=type("TaskSerializer", (), {}),
            ),
            f"{pkg}.views": _package(f"{pkg}.views"),
        }
        mod = _load_file(f"{pkg}.views.asyncview", VIEWS_DIR / "asyncview.py", stubs)
        view = mod.BackendAsyncView()

        superuser = _StubUser(is_authenticated=True, is_superuser=True, admin_role=False)
        asyncio.run(view.test_user_is_cluster_admin(superuser))

        normal = _StubUser(is_authenticated=True, is_superuser=False, admin_role=False)
        with self.assertRaises(_PermissionDenied):
            asyncio.run(view.test_user_is_cluster_admin(normal))


class ErrorPagesTests(unittest.TestCase):
    """Verify custom_error_403 returns HTTP status 403."""

    def test_custom_error_403_sets_status_403(self):
        recorded = {}

        def _fake_render(request, template, context=None, status=200):
            recorded["template"] = template
            recorded["status"] = status
            return types.SimpleNamespace(status_code=status)

        stubs = {
            "django": _package("django"),
            "django.shortcuts": _module("django.shortcuts", render=_fake_render),
        }
        mod = _load_file("ofe_err_pages", VIEWS_DIR / "error_pages.py", stubs)
        resp = mod.custom_error_403(object(), exception=Exception("denied"))
        self.assertEqual(recorded["template"], "403.html")
        self.assertEqual(recorded["status"], 403)
        self.assertEqual(resp.status_code, 403)

        root_urls = (WEBSITE_DIR / "website" / "urls.py").read_text(encoding="utf-8")
        self.assertIn(
            'handler403 = "ghpcfe.views.error_pages.custom_error_403"', root_urls
        )


class FilestoreAndFilesystemViewsTests(unittest.TestCase):
    """Verify access mixins and cleaned_data usage in filesystem views."""

    def _load_views(self):
        pkg = "ofe_fs_views_test"

        class _FakeExport:
            def __init__(self, filesystem=None, export_name=None):
                self.filesystem = filesystem
                self.export_name = export_name
                self.saved = False

            def save(self):
                self.saved = True

        self.created_exports = []

        def _make_export(*args, **kwargs):
            exp = _FakeExport(*args, **kwargs)
            self.created_exports.append(exp)
            return exp

        generic_mod = _module(
            "django.views.generic",
            ListView=_StubListView,
            DetailView=_StubDetailView,
            TemplateView=_StubView,
            RedirectView=_StubView,
            CreateView=_StubFormView,
            View=_StubView,
        )
        generic_edit_mod = _module(
            "django.views.generic.edit",
            CreateView=_StubFormView,
            UpdateView=_StubFormView,
            DeleteView=_StubFormView,
        )
        stubs = {
            "asgiref": _package("asgiref"),
            "asgiref.sync": _module("asgiref.sync", sync_to_async=lambda fn: fn),
            "django": _package("django"),
            "django.shortcuts": _module(
                "django.shortcuts",
                get_object_or_404=lambda *a, **kw: None,
                render=lambda *a, **kw: None,
            ),
            "django.contrib": _package("django.contrib"),
            "django.contrib.messages": _module("django.contrib.messages"),
            "django.contrib.auth": _package("django.contrib.auth"),
            "django.contrib.auth.mixins": _module(
                "django.contrib.auth.mixins",
                LoginRequiredMixin=_StubLoginRequiredMixin,
            ),
            "django.contrib.auth.views": _module(
                "django.contrib.auth.views",
                redirect_to_login=lambda target: types.SimpleNamespace(
                    login_next=target
                ),
            ),
            "django.http": _module(
                "django.http",
                Http404=type("Http404", (Exception,), {}),
                HttpResponseRedirect=lambda url: types.SimpleNamespace(url=url),
            ),
            "django.urls": _module(
                "django.urls",
                reverse=lambda name, **kw: f"/{name}",
                reverse_lazy=lambda name: f"/{name}",
            ),
            "django.views": _package("django.views", generic=generic_mod),
            "django.views.generic": generic_mod,
            "django.views.generic.edit": generic_edit_mod,
            pkg: _package(pkg),
            f"{pkg}.models": _module(
                f"{pkg}.models",
                Credential=type("Credential", (), {}),
                Filesystem=type("Filesystem", (), {}),
                GCPFilestoreFilesystem=type("GCPFilestoreFilesystem", (), {}),
                FilesystemImpl=types.SimpleNamespace(IMPORTED=2, GCPFILESTORE=1),
                FILESYSTEM_IMPL_INFO={},
                MountPoint=type("MountPoint", (), {}),
                FilesystemExport=_make_export,
                VirtualNetwork=type("VirtualNetwork", (), {}),
            ),
            f"{pkg}.forms": _module(
                f"{pkg}.forms",
                FilesystemImportForm=type("FilesystemImportForm", (), {}),
                FilestoreForm=type("FilestoreForm", (), {}),
            ),
            f"{pkg}.permissions": _module(
                f"{pkg}.permissions",
                SuperUserRequiredMixin=_StubSuperUserRequiredMixin,
            ),
            f"{pkg}.cluster_manager": _package(
                f"{pkg}.cluster_manager",
                filesystem=_module(f"{pkg}.cluster_manager.filesystem"),
            ),
            f"{pkg}.views": _package(f"{pkg}.views"),
            f"{pkg}.views.asyncview": _module(
                f"{pkg}.views.asyncview",
                BackendAsyncView=type(
                    "BackendAsyncView",
                    (_StubView,),
                    {"start_background_task": staticmethod(mock.MagicMock())},
                ),
            ),
            f"{pkg}.views.view_utils": _module(
                f"{pkg}.views.view_utils",
                TerraformLogFile=type("TerraformLogFile", (), {}),
                StreamingFileView=type("StreamingFileView", (_StubView,), {}),
            ),
        }
        fs_mod = _load_file(
            f"{pkg}.views.filesystems", VIEWS_DIR / "filesystems.py", stubs
        )
        stubs[f"{pkg}.views.filesystems"] = fs_mod
        filestore_mod = _load_file(
            f"{pkg}.views.gcpfilestore", VIEWS_DIR / "gcpfilestore.py", stubs
        )
        return fs_mod, filestore_mod

    def test_filestore_and_tf_log_views_require_superuser(self):
        fs_mod, filestore_mod = self._load_views()
        self.assertTrue(
            issubclass(fs_mod.FilesystemTFLogView, _StubSuperUserRequiredMixin)
        )
        self.assertTrue(
            issubclass(
                filestore_mod.GCPFilestoreFilesystemDetailView,
                _StubSuperUserRequiredMixin,
            )
        )
        self.assertTrue(
            issubclass(
                filestore_mod.GCPFilestoreFilesystemUpdateView,
                _StubSuperUserRequiredMixin,
            )
        )
        self.assertTrue(
            issubclass(
                filestore_mod.GCPFilestoreFilesystemCreateView,
                _StubSuperUserRequiredMixin,
            )
        )

    def test_form_valid_uses_cleaned_data_share_name(self):
        fs_mod, filestore_mod = self._load_views()

        class _FakeExportObj:
            def __init__(self):
                self.export_name = "/old"
                self.saved = False

            def save(self):
                self.saved = True

        def _make_model_obj():
            exp = _FakeExportObj()
            return types.SimpleNamespace(
                pk=7,
                cloud_zone="us-central1-a",
                exports=types.SimpleNamespace(first=lambda: exp),
                save=lambda: None,
            ), exp

        # Simulate a disabled share_name field missing from raw form.data
        # while still populated in form.cleaned_data.
        obj, exp = _make_model_obj()
        form = types.SimpleNamespace(
            data={},
            cleaned_data={"share_name": "/cleaned_share"},
            save=lambda commit=True: obj,
        )
        upd = filestore_mod.GCPFilestoreFilesystemUpdateView()
        upd.request = types.SimpleNamespace(user="admin")
        upd.form_valid(form)
        self.assertEqual(exp.export_name, "/cleaned_share")
        self.assertTrue(exp.saved)

        obj2, _ = _make_model_obj()
        form2 = types.SimpleNamespace(
            data={"share_name": "/raw_ignored"},
            cleaned_data={"share_name": "/created_share"},
            save=lambda commit=True: obj2,
        )
        create = filestore_mod.GCPFilestoreFilesystemCreateView()
        create.request = types.SimpleNamespace(user="admin")
        create.form_valid(form2)
        self.assertEqual(self.created_exports[-1].export_name, "/created_share")

        obj3, exp3 = _make_model_obj()
        form3 = types.SimpleNamespace(
            data={},
            cleaned_data={"share_name": "/imported_upd"},
            save=lambda commit=True: obj3,
        )
        imp_upd = fs_mod.FilesystemImportUpdateView()
        imp_upd.form_valid(form3)
        self.assertEqual(exp3.export_name, "/imported_upd")

        obj4, _ = _make_model_obj()
        form4 = types.SimpleNamespace(
            data={},
            cleaned_data={"share_name": "/imported_new"},
            save=lambda commit=True: obj4,
        )
        imp_new = fs_mod.FilesystemImportView()
        imp_new.cloud_credential = object()
        imp_new.form_valid(form4)
        self.assertEqual(self.created_exports[-1].export_name, "/imported_new")


class CredentialValidateAPIViewTests(unittest.TestCase):
    """Verify CredentialValidateAPIView enforces DRF permissions."""

    def test_permission_classes_match_credential_viewset(self):
        pkg = "ofe_cred_views_test"
        generic_mod = _module(
            "django.views.generic",
            ListView=_StubListView,
            DetailView=_StubDetailView,
        )
        generic_edit_mod = _module(
            "django.views.generic.edit",
            CreateView=_StubFormView,
            UpdateView=_StubFormView,
            DeleteView=_StubFormView,
        )
        stubs = {
            "django": _package("django"),
            "django.http": _module(
                "django.http",
                HttpResponseRedirect=type("HttpResponseRedirect", (), {}),
                JsonResponse=type("JsonResponse", (), {}),
            ),
            "django.urls": _module(
                "django.urls", reverse=lambda *a, **kw: "/", reverse_lazy=lambda *a: "/"
            ),
            "django.views": _package("django.views", generic=generic_mod),
            "django.views.generic": generic_mod,
            "django.views.generic.edit": generic_edit_mod,
            "django.contrib": _package(
                "django.contrib", messages=_module("django.contrib.messages")
            ),
            "django.db": _package("django.db"),
            "django.db.models": _module(
                "django.db.models", RestrictedError=type("RestrictedError", (Exception,), {})
            ),
            "rest_framework": _package(
                "rest_framework",
                viewsets=_module(
                    "rest_framework.viewsets",
                    ModelViewSet=type("ModelViewSet", (), {}),
                ),
                status=types.SimpleNamespace(HTTP_400_BAD_REQUEST=400),
            ),
            "rest_framework.views": _module(
                "rest_framework.views", APIView=type("APIView", (), {})
            ),
            "rest_framework.permissions": _module(
                "rest_framework.permissions", IsAuthenticated=_StubIsAuthenticated
            ),
            "rest_framework.response": _module(
                "rest_framework.response", Response=type("Response", (), {})
            ),
            "grafana_api": _package("grafana_api"),
            "grafana_api.grafana_api": _module(
                "grafana_api.grafana_api",
                GrafanaClientError=type("GrafanaClientError", (Exception,), {}),
            ),
            pkg: _package(pkg),
            f"{pkg}.models": _module(
                f"{pkg}.models",
                Credential=types.SimpleNamespace(objects=mock.MagicMock()),
            ),
            f"{pkg}.forms": _module(f"{pkg}.forms", CredentialForm=type("CredentialForm", (), {})),
            f"{pkg}.serializers": _module(
                f"{pkg}.serializers", CredentialSerializer=type("CredentialSerializer", (), {})
            ),
            f"{pkg}.permissions": _module(
                f"{pkg}.permissions",
                CredentialPermission=_StubCredentialPermission,
                SuperUserRequiredMixin=_StubSuperUserRequiredMixin,
            ),
            f"{pkg}.cluster_manager": _package(
                f"{pkg}.cluster_manager",
                validate_credential=_module(f"{pkg}.cluster_manager.validate_credential"),
            ),
            f"{pkg}.grafana": _module(f"{pkg}.grafana"),
            f"{pkg}.views": _package(f"{pkg}.views"),
        }
        mod = _load_file(
            f"{pkg}.views.credentials", VIEWS_DIR / "credentials.py", stubs
        )
        self.assertEqual(
            tuple(mod.CredentialValidateAPIView.permission_classes),
            (_StubIsAuthenticated, _StubCredentialPermission),
        )
        self.assertEqual(
            tuple(mod.CredentialViewSet.permission_classes),
            (_StubIsAuthenticated, _StubCredentialPermission),
        )
        self.assertNotIn("create", mod.CredentialViewSet.__dict__)

        viewset = mod.CredentialViewSet()
        user = _StubUser(is_authenticated=True, is_superuser=True)
        viewset.request = types.SimpleNamespace(user=user)
        serializer = mock.MagicMock()
        viewset.perform_create(serializer)
        serializer.save.assert_called_once_with(owner=user)

    def test_credential_serializer_marks_owner_read_only(self):
        pkg = "ofe_cred_serializer_test"
        serializers_mod = _module(
            "rest_framework.serializers",
            ModelSerializer=type("ModelSerializer", (), {}),
            CharField=lambda *a, **kw: ("CharField", a, kw),
            SerializerMethodField=lambda *a, **kw: ("SerializerMethodField", a, kw),
            JSONField=lambda *a, **kw: ("JSONField", a, kw),
        )
        models_mod = _module(
            f"{pkg}.models",
            Application=type("Application", (), {}),
            Cluster=type("Cluster", (), {}),
            Credential=type("Credential", (), {}),
            Job=type("Job", (), {}),
            User=type("User", (), {}),
            Task=type("Task", (), {}),
            VirtualNetwork=type("VirtualNetwork", (), {}),
            VirtualSubnet=type("VirtualSubnet", (), {}),
            MountPoint=type("MountPoint", (), {}),
        )
        stubs = {
            "rest_framework": _package(
                "rest_framework", serializers=serializers_mod
            ),
            "rest_framework.serializers": serializers_mod,
            pkg: _package(pkg),
            f"{pkg}.models": models_mod,
        }
        mod = _load_file(
            f"{pkg}.serializers", GHPCFE_DIR / "serializers.py", stubs
        )
        meta = mod.CredentialSerializer.Meta
        self.assertEqual(meta.fields, ("id", "name", "owner", "detail"))
        self.assertIn("owner", meta.read_only_fields)
        self.assertEqual(meta.extra_kwargs, {"detail": {"write_only": True}})


def _load_real_permissions(pkg):
    stubs = {
        "rest_framework": _package("rest_framework"),
        "rest_framework.permissions": _module(
            "rest_framework.permissions", BasePermission=_StubBasePermission
        ),
        "django": _package("django"),
        "django.contrib": _package("django.contrib"),
        "django.contrib.auth": _package("django.contrib.auth"),
        "django.contrib.auth.mixins": _module(
            "django.contrib.auth.mixins",
            LoginRequiredMixin=_StubLoginRequiredMixin,
            UserPassesTestMixin=_StubUserPassesTestMixin,
        ),
        pkg: _package(pkg),
    }
    return _load_file(f"{pkg}.permissions", GHPCFE_DIR / "permissions.py", stubs)


class ApplicationViewsTests(unittest.TestCase):
    """Verify ApplicationDetailView access scoping and SpackPackageViewSet auth."""

    def _load_applications(self):
        pkg = "ofe_app_views_test"
        real_perms = _load_real_permissions("ofe_app_real_perms")

        generic_mod = _module(
            "django.views.generic",
            ListView=_StubListView,
            DetailView=_StubDetailView,
            CreateView=_StubFormView,
            UpdateView=_StubFormView,
            DeleteView=_StubFormView,
            View=_StubView,
        )
        stubs = {
            "django": _package("django"),
            "django.contrib": _package(
                "django.contrib", messages=_module("django.contrib.messages")
            ),
            "django.contrib.auth": _package("django.contrib.auth"),
            "django.contrib.auth.mixins": _module(
                "django.contrib.auth.mixins",
                LoginRequiredMixin=_StubLoginRequiredMixin,
            ),
            "django.contrib.auth.views": _module(
                "django.contrib.auth.views",
                redirect_to_login=lambda target: types.SimpleNamespace(
                    login_next=target
                ),
            ),
            "django.http": _module(
                "django.http", HttpResponseRedirect=type("HttpResponseRedirect", (), {})
            ),
            "django.shortcuts": _module(
                "django.shortcuts", get_object_or_404=lambda *a, **kw: None
            ),
            "django.urls": _module(
                "django.urls", reverse=lambda *a, **kw: "/", reverse_lazy=lambda *a: "/"
            ),
            "django.views": _package("django.views", generic=generic_mod),
            "django.views.generic": generic_mod,
            "rest_framework": _package(
                "rest_framework",
                viewsets=_module(
                    "rest_framework.viewsets",
                    ModelViewSet=type("ModelViewSet", (), {}),
                    ReadOnlyModelViewSet=type("ReadOnlyModelViewSet", (), {}),
                    ViewSet=type("ViewSet", (), {}),
                ),
            ),
            "rest_framework.authentication": _module(
                "rest_framework.authentication",
                SessionAuthentication=_StubSessionAuthentication,
                TokenAuthentication=_StubTokenAuthentication,
            ),
            "rest_framework.permissions": _module(
                "rest_framework.permissions", IsAuthenticated=_StubIsAuthenticated
            ),
            "rest_framework.response": _module(
                "rest_framework.response", Response=type("Response", (), {})
            ),
            pkg: _package(pkg),
            f"{pkg}.cluster_manager": _package(
                f"{pkg}.cluster_manager",
                c2=_module(f"{pkg}.cluster_manager.c2"),
                spack=_module(f"{pkg}.cluster_manager.spack"),
                utils=_module(
                    f"{pkg}.cluster_manager.utils",
                    load_config=lambda: {"server": {"gcs_bucket": "bkt"}},
                ),
            ),
            f"{pkg}.cluster_manager.clusterinfo": _module(
                f"{pkg}.cluster_manager.clusterinfo",
                ClusterInfo=type("ClusterInfo", (), {}),
            ),
            f"{pkg}.forms": _module(
                f"{pkg}.forms",
                ApplicationEditForm=type("ApplicationEditForm", (), {}),
                ApplicationForm=type("ApplicationForm", (), {}),
                CustomInstallationApplicationForm=type(
                    "CustomInstallationApplicationForm", (), {}
                ),
                SpackApplicationForm=type("SpackApplicationForm", (), {}),
                ContainerApplicationForm=type("ContainerApplicationForm", (), {}),
            ),
            f"{pkg}.models": _module(
                f"{pkg}.models",
                Application=types.SimpleNamespace(objects=mock.MagicMock()),
                Cluster=type("Cluster", (), {}),
                CustomInstallationApplication=type("CustomInstallationApplication", (), {}),
                SpackApplication=type("SpackApplication", (), {}),
                ContainerApplication=type("ContainerApplication", (), {}),
            ),
            f"{pkg}.permissions": _module(
                f"{pkg}.permissions",
                ClusterAdminRequiredMixin=_StubClusterAdminRequiredMixin,
                is_cluster_admin=real_perms.is_cluster_admin,
                filter_applications_for_user=real_perms.filter_applications_for_user,
            ),
            f"{pkg}.serializers": _module(
                f"{pkg}.serializers",
                ApplicationSerializer=type("ApplicationSerializer", (), {}),
            ),
            f"{pkg}.views": _package(f"{pkg}.views"),
            f"{pkg}.views.view_utils": _module(
                f"{pkg}.views.view_utils",
                GCSFile=type("GCSFile", (), {}),
                StreamingFileView=type("StreamingFileView", (_StubView,), {}),
                RegistryDataHelper=type("RegistryDataHelper", (), {}),
            ),
        }
        return _load_file(
            f"{pkg}.views.applications", VIEWS_DIR / "applications.py", stubs
        )

    def test_application_detail_view_requires_login_and_scopes_queryset(self):
        mod = self._load_applications()
        self.assertTrue(
            issubclass(mod.ApplicationDetailView, _StubLoginRequiredMixin)
        )

        view = mod.ApplicationDetailView()
        base_qs = _StubQuerySet(["app1"])
        view.base_qs = base_qs

        # Superuser without Role.CLUSTERADMIN gets full queryset & admin_view=1.
        superuser = _StubUser(is_authenticated=True, is_superuser=True, admin_role=False)
        view.request = types.SimpleNamespace(user=superuser)
        self.assertIs(view.get_queryset(), base_qs)
        view.get_object = lambda: types.SimpleNamespace(id=1)
        ctx = view.get_context_data(application=types.SimpleNamespace(id=1))
        self.assertEqual(ctx["admin_view"], 1)

        # Non-admin gets distinct queryset filtered by cluster__authorised_users.
        normal_user = _StubUser(is_authenticated=True, is_superuser=False, admin_role=False)
        view.request = types.SimpleNamespace(user=normal_user)
        qs = view.get_queryset()
        self.assertEqual(qs.filters, [{"cluster__authorised_users": normal_user}])
        self.assertTrue(qs.distinct_called)
        ctx = view.get_context_data(application=types.SimpleNamespace(id=1))
        self.assertEqual(ctx["admin_view"], 0)

    def test_spack_package_viewset_supports_session_and_token_auth(self):
        mod = self._load_applications()
        self.assertFalse(
            issubclass(mod.SpackPackageViewSet, _StubLoginRequiredMixin)
        )
        self.assertEqual(
            list(mod.SpackPackageViewSet.authentication_classes),
            [_StubSessionAuthentication, _StubTokenAuthentication],
        )
        self.assertEqual(
            tuple(mod.SpackPackageViewSet.permission_classes),
            (_StubIsAuthenticated,),
        )

    def test_application_log_views_require_cluster_admin(self):
        mod = self._load_applications()
        self.assertTrue(
            issubclass(mod.ApplicationLogView, _StubClusterAdminRequiredMixin)
        )
        self.assertTrue(
            issubclass(mod.ApplicationLogFileView, _StubClusterAdminRequiredMixin)
        )


class ClusterViewsAccessTests(unittest.TestCase):
    """Verify cluster view access mixins and queryset scoping."""

    def _load_clusters(self):
        pkg = "ofe_cluster_views_test"
        real_perms = _load_real_permissions("ofe_cluster_real_perms")

        self.get_object_or_404_calls = []

        def _fake_get_object_or_404(klass, **kwargs):
            self.get_object_or_404_calls.append((klass, kwargs))
            return types.SimpleNamespace(
                id=kwargs.get("pk"),
                pk=kwargs.get("pk"),
                status="r",
                initialization_started=None,
                data={"ackid": "c1"},
                cloud_credential=types.SimpleNamespace(detail="{}"),
                machine_type="c2",
                cluster=types.SimpleNamespace(
                    cloud_credential=types.SimpleNamespace(detail="{}"),
                    cloud_region="r",
                    cloud_zone="z",
                ),
                GPU_type="",
                GPU_per_node=0,
            )

        class _FakeHttpResponse:
            def __init__(self, content_type=None):
                self.content_type = content_type
                self.headers = {}
                self.chunks = []

            def write(self, data):
                self.chunks.append(data)

            def __setitem__(self, k, v):
                self.headers[k] = v

        self.job_filter_calls = []

        class _FakeJobObjects:
            def filter(self, **kwargs):
                self_outer.job_filter_calls.append(kwargs)
                return types.SimpleNamespace(values_list=lambda *a: [])

        self_outer = self
        cluster_base_qs = _StubQuerySet(["c1"])
        cluster_cls = types.SimpleNamespace(
            objects=types.SimpleNamespace(all=lambda: cluster_base_qs)
        )

        generic_mod = _module(
            "django.views.generic",
            ListView=_StubListView,
            DetailView=_StubDetailView,
            View=_StubView,
        )
        generic_edit_mod = _module(
            "django.views.generic.edit",
            CreateView=_StubFormView,
            UpdateView=_StubFormView,
            DeleteView=_StubFormView,
        )
        def _async_wrap(fn, thread_sensitive=True):
            async def _inner(*a, **kw):
                return fn(*a, **kw)

            return _inner

        class _FakeBackendAsyncView(_StubView):
            def __init__(self):
                self.deny_access = False
                self.created_tasks = []

            async def test_user_access_to_cluster(self, user, cluster_id):
                if self.deny_access:
                    raise _PermissionDenied()

            async def create_task(self, title, *args):
                self.created_tasks.append((title, args))
                return types.SimpleNamespace(id=77)

        stubs = {
            "asgiref": _package("asgiref"),
            "asgiref.sync": _module("asgiref.sync", sync_to_async=_async_wrap),
            "rest_framework": _package(
                "rest_framework",
                viewsets=_module(
                    "rest_framework.viewsets",
                    ModelViewSet=type("ModelViewSet", (), {}),
                    ReadOnlyModelViewSet=type("ReadOnlyModelViewSet", (), {}),
                    ViewSet=type("ViewSet", (), {}),
                ),
            ),
            "rest_framework.authentication": _module(
                "rest_framework.authentication",
                SessionAuthentication=_StubSessionAuthentication,
                TokenAuthentication=_StubTokenAuthentication,
            ),
            "rest_framework.permissions": _module(
                "rest_framework.permissions", IsAuthenticated=_StubIsAuthenticated
            ),
            "rest_framework.decorators": _module(
                "rest_framework.decorators", action=lambda *a, **kw: (lambda fn: fn)
            ),
            "rest_framework.response": _module(
                "rest_framework.response", Response=type("Response", (), {})
            ),
            "django": _package("django"),
            "django.shortcuts": _module(
                "django.shortcuts",
                render=lambda *a, **kw: None,
                get_object_or_404=_fake_get_object_or_404,
                redirect=lambda *a, **kw: None,
            ),
            "django.db": _package(
                "django.db", transaction=_module("django.db.transaction")
            ),
            "django.db.models": _module("django.db.models", Q=type("Q", (), {})),
            "django.utils": _package(
                "django.utils", timezone=_module("django.utils.timezone")
            ),
            "django.contrib": _package(
                "django.contrib", messages=_module("django.contrib.messages")
            ),
            "django.contrib.auth": _package("django.contrib.auth"),
            "django.contrib.auth.mixins": _module(
                "django.contrib.auth.mixins",
                LoginRequiredMixin=_StubLoginRequiredMixin,
            ),
            "django.contrib.auth.views": _module(
                "django.contrib.auth.views",
                redirect_to_login=lambda target: types.SimpleNamespace(
                    login_next=target
                ),
            ),
            "django.core": _package("django.core"),
            "django.core.exceptions": _module(
                "django.core.exceptions",
                ValidationError=type("ValidationError", (Exception,), {}),
            ),
            "django.http": _module(
                "django.http",
                HttpResponse=_FakeHttpResponse,
                HttpResponseRedirect=type("HttpResponseRedirect", (), {}),
                JsonResponse=lambda payload, status=200, **kw: types.SimpleNamespace(
                    data=payload, status_code=status
                ),
                HttpResponseNotFound=type("HttpResponseNotFound", (), {}),
            ),
            "django.urls": _module(
                "django.urls", reverse=lambda name, **kw: f"/{name}/{kw}"
            ),
            "django.forms": _module(
                "django.forms", inlineformset_factory=lambda *a, **kw: None
            ),
            "django.views": _package(
                "django.views", generic=generic_mod, View=_StubView
            ),
            "django.views.generic": generic_mod,
            "django.views.generic.edit": generic_edit_mod,
            pkg: _package(pkg),
            f"{pkg}.models": _module(
                f"{pkg}.models",
                Application=type("Application", (), {}),
                Cluster=cluster_cls,
                Credential=type("Credential", (), {}),
                Job=types.SimpleNamespace(objects=_FakeJobObjects()),
                Filesystem=type("Filesystem", (), {}),
                FilesystemExport=type("FilesystemExport", (), {}),
                MountPoint=type("MountPoint", (), {}),
                FilesystemImpl=type("FilesystemImpl", (), {}),
                Role=types.SimpleNamespace(CLUSTERADMIN=1, NORMALUSER=2, VIEWER=3),
                ClusterPartition=types.SimpleNamespace(
                    objects=types.SimpleNamespace(
                        filter=lambda **kw: _StubQuerySet().filter(**kw)
                    )
                ),
                VirtualSubnet=type("VirtualSubnet", (), {}),
                User=type("User", (), {}),
                ContainerRegistry=type("ContainerRegistry", (), {}),
            ),
            f"{pkg}.permissions": _module(
                f"{pkg}.permissions",
                ClusterAdminRequiredMixin=_StubClusterAdminRequiredMixin,
                is_cluster_admin=real_perms.is_cluster_admin,
                filter_clusters_for_user=real_perms.filter_clusters_for_user,
            ),
            f"{pkg}.serializers": _module(
                f"{pkg}.serializers",
                ClusterSerializer=type("ClusterSerializer", (), {}),
            ),
            f"{pkg}.forms": _module(
                f"{pkg}.forms",
                ClusterForm=type("ClusterForm", (), {}),
                ClusterMountPointForm=type("ClusterMountPointForm", (), {}),
                ClusterPartitionForm=type("ClusterPartitionForm", (), {}),
                ContainerRegistryForm=type("ContainerRegistryForm", (), {}),
            ),
            f"{pkg}.cluster_manager": _package(
                f"{pkg}.cluster_manager",
                cloud_info=_module(
                    f"{pkg}.cluster_manager.cloud_info",
                    get_region_zone_info=lambda *a: {},
                    get_instance_pricing=lambda *a: 1.0,
                ),
                c2=_module(f"{pkg}.cluster_manager.c2"),
                utils=_module(
                    f"{pkg}.cluster_manager.utils",
                    load_config=lambda: {"server": {"gcs_bucket": "bkt"}},
                ),
            ),
            f"{pkg}.cluster_manager.clusterinfo": _module(
                f"{pkg}.cluster_manager.clusterinfo",
                ClusterInfo=type("ClusterInfo", (), {}),
            ),
            f"{pkg}.views": _package(f"{pkg}.views"),
            f"{pkg}.views.asyncview": _module(
                f"{pkg}.views.asyncview",
                BackendAsyncView=_FakeBackendAsyncView,
            ),
            f"{pkg}.views.view_utils": _module(
                f"{pkg}.views.view_utils",
                TerraformLogFile=type("TerraformLogFile", (), {}),
                GCSFile=type("GCSFile", (), {}),
                StreamingFileView=type("StreamingFileView", (_StubView,), {}),
            ),
        }
        return _load_file(
            f"{pkg}.views.clusters", VIEWS_DIR / "clusters.py", stubs
        ), cluster_base_qs

    def test_admin_only_cluster_views_use_cluster_admin_mixin(self):
        mod, _ = self._load_clusters()
        for cls in (
            mod.ClusterCreateView,
            mod.ClusterUpdateView,
            mod.ClusterDeleteView,
            mod.ClusterDestroyView,
            mod.ClusterCostView,
            mod.ClusterCostExportView,
            mod.ClusterLogView,
            mod.ClusterLogFileView,
            mod.BackendSyncCluster,
        ):
            self.assertTrue(
                issubclass(cls, _StubClusterAdminRequiredMixin),
                f"{cls.__name__} must inherit ClusterAdminRequiredMixin",
            )

        cluster_list_html = (
            TEMPLATES_DIR / "cluster" / "list.html"
        ).read_text(encoding="utf-8")
        admin_pos = cluster_list_html.index("{% if admin_view == 1 %}")
        cost_pos = cluster_list_html.index("{% url 'cluster-cost'")
        self.assertGreater(cost_pos, admin_pos)

    def test_cluster_detail_viewset_and_export_scope_queryset(self):
        mod, _ = self._load_clusters()
        superuser = _StubUser(is_authenticated=True, is_superuser=True, admin_role=False)
        normal = _StubUser(is_authenticated=True, is_superuser=False, admin_role=False)

        view = mod.ClusterDetailView()
        base_qs = _StubQuerySet(["c1"])
        view.base_qs = base_qs

        view.request = types.SimpleNamespace(user=superuser)
        self.assertIs(view.get_queryset(), base_qs)

        view.request = types.SimpleNamespace(user=normal)
        qs = view.get_queryset()
        self.assertEqual(qs.filters, [{"authorised_users": normal}])
        self.assertTrue(qs.distinct_called)

        self.assertTrue(
            issubclass(mod.ClusterViewSet, mod.viewsets.ReadOnlyModelViewSet)
        )
        viewset = mod.ClusterViewSet()
        viewset.request = types.SimpleNamespace(user=superuser)
        vs_admin_qs = viewset.get_queryset()
        self.assertEqual(vs_admin_qs.filters, [])
        self.assertEqual(vs_admin_qs.order_by_args, ("name",))

        viewset.request = types.SimpleNamespace(user=normal)
        vs_normal_qs = viewset.get_queryset()
        self.assertEqual(vs_normal_qs.filters, [{"authorised_users": normal}])
        self.assertTrue(vs_normal_qs.distinct_called)
        self.assertEqual(vs_normal_qs.order_by_args, ("name",))

        detail = mod.ClusterDetailView()
        detail.request = types.SimpleNamespace(user=superuser)
        self.assertEqual(detail.get_context_data()["admin_view"], 1)

        export = mod.ClusterCostExportView()
        export.request = types.SimpleNamespace(user=superuser)
        cluster_obj = types.SimpleNamespace(pk=42)
        export.get_object = mock.Mock(return_value=cluster_obj)
        export.kwargs = {"pk": 999}
        export.get(export.request)
        export.get_object.assert_called_once()
        self.assertEqual(self.job_filter_calls[-1], {"cluster": cluster_obj})

    def test_backend_cluster_status_uses_user_scoped_queryset(self):
        mod, base_qs = self._load_clusters()
        normal = _StubUser(is_authenticated=True, is_superuser=False, admin_role=False)
        status_view = mod.BackendClusterStatus()
        status_view.get(types.SimpleNamespace(user=normal), pk=5)
        passed_qs, kwargs = self.get_object_or_404_calls[-1]
        self.assertIsInstance(passed_qs, _StubQuerySet)
        self.assertEqual(passed_qs.filters, [{"authorised_users": normal}])
        self.assertTrue(passed_qs.distinct_called)
        self.assertEqual(kwargs, {"pk": 5})

        superuser = _StubUser(is_authenticated=True, is_superuser=True, admin_role=False)
        status_view.get(types.SimpleNamespace(user=superuser), pk=5)
        passed_qs_admin, _ = self.get_object_or_404_calls[-1]
        self.assertIs(passed_qs_admin, base_qs)

        anon = _StubUser(is_authenticated=False, is_superuser=False, admin_role=False)
        empty_qs = mod._clusters_for_user(base_qs, anon)
        self.assertTrue(empty_qs.none_called)

        auth_view = mod.AuthUserGCP()
        auth_view.get(types.SimpleNamespace(user=normal), pk=9)
        passed_qs_auth, kwargs_auth = self.get_object_or_404_calls[-1]
        self.assertEqual(passed_qs_auth.filters, [{"authorised_users": normal}])
        self.assertTrue(passed_qs_auth.distinct_called)
        self.assertEqual(kwargs_auth, {"pk": 9})

        # InstancePricingViewSet scopes ClusterPartition by user's clusters
        self.assertEqual(mod.InstancePricingViewSet.lookup_value_regex, r"\d+")
        mod.InstancePricingViewSet().retrieve(types.SimpleNamespace(user=normal), pk=7)
        price_qs, price_kw = self.get_object_or_404_calls[-1]
        self.assertEqual(price_kw, {"pk": 7})
        self.assertEqual(
            price_qs.filters[0]["cluster__in"].filters, [{"authorised_users": normal}]
        )

        # InstanceAvailabilityViewSet & DiskAvailabilityViewSet scope Cluster lookup
        avail_req = types.SimpleNamespace(
            user=normal, query_params={"cluster": 12, "region": "r", "zone": "z"}
        )
        mod.InstanceAvailabilityViewSet().list(avail_req)
        avail_qs, avail_kw = self.get_object_or_404_calls[-1]
        self.assertEqual(avail_qs.filters, [{"authorised_users": normal}])
        self.assertEqual(avail_kw, {"pk": 12})

        mod.DiskAvailabilityViewSet().list(avail_req)
        disk_qs, disk_kw = self.get_object_or_404_calls[-1]
        self.assertEqual(disk_qs.filters, [{"authorised_users": normal}])
        self.assertEqual(disk_kw, {"pk": 12})

        # Non-numeric cluster query param falls back to -1 (404 via get_object_or_404)
        bad_avail_req = types.SimpleNamespace(
            user=normal, query_params={"cluster": "not-an-int"}
        )
        mod.InstanceAvailabilityViewSet().retrieve(bad_avail_req, pk="n2")
        _, bad_avail_kw = self.get_object_or_404_calls[-1]
        self.assertEqual(bad_avail_kw, {"pk": -1})

        # Unrouted BackendAuthUserGCP2 has been removed
        self.assertFalse(hasattr(mod, "BackendAuthUserGCP2"))

        # BackendAuthUserGCP is POST-only, enforces auth/cluster access, and returns 501
        self.assertIsNone(getattr(mod.BackendAuthUserGCP, "get", None))
        self.assertTrue(callable(getattr(mod.BackendAuthUserGCP, "post", None)))
        mod.Cluster.objects.get = lambda pk=None: types.SimpleNamespace(pk=pk)
        auth_post = mod.BackendAuthUserGCP()

        anon_auth = asyncio.run(
            auth_post.post(types.SimpleNamespace(user=anon, POST={}), pk=9)
        )
        self.assertTrue(anon_auth.login_next.startswith("/user-gcp-auth/"))

        auth_post.deny_access = True
        with self.assertRaises(_PermissionDenied):
            asyncio.run(
                auth_post.post(types.SimpleNamespace(user=normal, POST={}), pk=9)
            )

        auth_post.deny_access = False
        normal.username = "normal-user"
        verify_resp = asyncio.run(
            auth_post.post(
                types.SimpleNamespace(user=normal, POST={"verify_key": "abc"}), pk=9
            )
        )
        self.assertEqual(verify_resp.status_code, 501)
        self.assertEqual(auth_post.created_tasks, [])

        start_resp = asyncio.run(
            auth_post.post(types.SimpleNamespace(user=normal, POST={}), pk=9)
        )
        self.assertEqual(start_resp.status_code, 501)
        self.assertEqual(auth_post.created_tasks, [])

class StreamingFileAndLogTemplatesTests(unittest.TestCase):
    """Verify StreamingFileView response headers and log viewer templates."""

    def test_streaming_file_view_sets_utf8_and_nosniff(self):
        pkg = "ofe_view_utils_test"

        class _FakeFileResponse:
            def __init__(self, streaming_content, **kwargs):
                self.kwargs = kwargs
                self.headers = {}

            def __setitem__(self, k, v):
                self.headers[k] = v

        stubs = {
            "cachetools": _module(
                "cachetools",
                TTLCache=lambda **kw: {},
                cached=lambda cache: (lambda fn: fn),
            ),
            "django": _package("django"),
            "django.contrib": _package(
                "django.contrib", messages=_module("django.contrib.messages")
            ),
            "django.shortcuts": _module(
                "django.shortcuts", reverse=lambda *a, **kw: "/"
            ),
            "django.http": _module(
                "django.http",
                FileResponse=_FakeFileResponse,
                HttpResponseRedirect=type("HttpResponseRedirect", (), {}),
                HttpResponseNotFound=lambda msg: types.SimpleNamespace(
                    status_code=404, content=msg
                ),
            ),
            "django.views": _package(
                "django.views",
                generic=_package(
                    "django.views.generic",
                    base=_module("django.views.generic.base", View=_StubView),
                ),
            ),
            "django.views.generic": _package(
                "django.views.generic",
                base=_module("django.views.generic.base", View=_StubView),
            ),
            "django.views.generic.base": _module(
                "django.views.generic.base", View=_StubView
            ),
            "google": _package("google"),
            "google.auth": _package("google.auth"),
            "google.auth.transport": _package("google.auth.transport"),
            "google.auth.transport.requests": _module(
                "google.auth.transport.requests",
                Request=type("Request", (), {}),
            ),
            "google.api_core": _package(
                "google.api_core",
                exceptions=_module("google.api_core.exceptions"),
            ),
            "google.api_core.exceptions": _module("google.api_core.exceptions"),
            "google.cloud": _package(
                "google.cloud",
                artifactregistry_v1=_module("google.cloud.artifactregistry_v1"),
            ),
            "google.oauth2": _package(
                "google.oauth2",
                service_account=_module("google.oauth2.service_account"),
            ),
            pkg: _package(pkg),
            f"{pkg}.cluster_manager": _package(
                f"{pkg}.cluster_manager",
                cloud_info=_module(f"{pkg}.cluster_manager.cloud_info"),
            ),
            f"{pkg}.views": _package(f"{pkg}.views"),
        }
        mod = _load_file(
            f"{pkg}.views.view_utils", VIEWS_DIR / "view_utils.py", stubs
        )

        class _TestStreamView(mod.StreamingFileView):
            def get_file_info(self):
                return types.SimpleNamespace(
                    exists=lambda: True,
                    open=lambda: b"line1\n",
                    get_filename=lambda: "log.txt",
                )

        resp = _TestStreamView().get(object())
        self.assertEqual(resp.kwargs["content_type"], "text/plain; charset=utf-8")
        self.assertEqual(resp.headers.get("X-Content-Type-Options"), "nosniff")

    def test_log_viewer_templates_use_val_and_status_200_check(self):
        templates = [
            TEMPLATES_DIR / "job" / "log.html",
            TEMPLATES_DIR / "application" / "log.html",
            TEMPLATES_DIR / "cluster" / "detail.html",
            TEMPLATES_DIR / "cluster" / "log.html",
            TEMPLATES_DIR / "filesystem" / "filestore_detail.html",
        ]
        for tmpl in templates:
            text = tmpl.read_text(encoding="utf-8")
            self.assertNotIn(
                ".append(",
                text,
                f"{tmpl.name} should use .val() rather than .append() for log text",
            )
            self.assertIn(".onprogress", text, f"{tmpl.name} missing onprogress")
            self.assertIn(".onload", text, f"{tmpl.name} missing onload")
            self.assertIn(".val(", text, f"{tmpl.name} should use .val()")
            self.assertGreaterEqual(
                text.count(".status === 200"),
                2,
                f"{tmpl.name} should check xhr.status === 200 in onprogress and onload",
            )

        cluster_detail = (TEMPLATES_DIR / "cluster" / "detail.html").read_text(
            encoding="utf-8"
        )
        script_pos = cluster_detail.index("cluster-log-file")
        meta_block = cluster_detail[:script_pos]
        self.assertIn("{% if admin_view == 1 %}", meta_block)
        self.assertEqual(
            cluster_detail.count("{% if "),
            cluster_detail.count("{% endif %}"),
            "cluster/detail.html has unbalanced Django if/endif tags",
        )


if __name__ == "__main__":
    unittest.main()
