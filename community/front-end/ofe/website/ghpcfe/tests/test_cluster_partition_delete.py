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

"""Unit tests for role checks and error handling in ClusterPartitionDeleteView.

Like test_post_apply_state.py, these tests load views/clusters.py directly with
its Django-dependent imports stubbed so they run under pytest without Django.
"""

import importlib.util
import sys
import types
from pathlib import Path
from unittest import mock

import pytest

GHPCFE_DIR = Path(__file__).resolve().parents[1]
CLUSTERS_VIEW_PATH = GHPCFE_DIR / "views" / "clusters.py"
MODELS_PATH = GHPCFE_DIR / "models.py"
URLS_PATH = GHPCFE_DIR / "urls.py"
UPDATE_FORM_TEMPLATE_PATH = GHPCFE_DIR / "templates" / "cluster" / "update_form.html"


def _module(name, **attrs):
    module = types.ModuleType(name)
    for key, value in attrs.items():
        setattr(module, key, value)
    return module


def _package(name, **attrs):
    package = _module(name, **attrs)
    package.__path__ = []
    return package


class _StubJsonResponse:
    def __init__(self, data, status=200):
        self.data = data
        self.status_code = status


class _StubHttpResponseRedirect:
    def __init__(self, url, status=302):
        self.url = url
        self.status_code = status


class _StubHttpResponseNotAllowed:
    def __init__(self, permitted_methods):
        self.permitted_methods = permitted_methods
        self.status_code = 405


class _StubView:
    http_method_names = [
        "get",
        "post",
        "put",
        "patch",
        "delete",
        "head",
        "options",
        "trace",
    ]

    def dispatch(self, request, *args, **kwargs):
        method = request.method.lower()
        if method in self.http_method_names:
            handler = getattr(self, method, self.http_method_not_allowed)
        else:
            handler = self.http_method_not_allowed
        return handler(request, *args, **kwargs)

    def http_method_not_allowed(self, request, *args, **kwargs):
        allowed = [
            m.upper() for m in self.http_method_names if hasattr(self, m)
        ]
        return _StubHttpResponseNotAllowed(allowed)


class _StubLoginRequiredMixin:
    def dispatch(self, request, *args, **kwargs):
        if not getattr(request.user, "is_authenticated", False):
            return _StubHttpResponseRedirect("/accounts/login/")
        return super().dispatch(request, *args, **kwargs)


class _FakeDoesNotExist(Exception):
    pass


class _FakePartition:
    def __init__(self, pk, name="batch", fail_delete=None):
        self.pk = pk
        self.name = name
        self.deleted = False
        self._fail_delete = fail_delete

    def delete(self):
        if self._fail_delete is not None:
            raise self._fail_delete
        self.deleted = True

    def __str__(self):
        return f"ClusterPartition({self.pk}, {self.name})"


class _FakePartitionManager:
    def __init__(self, records, fail_get=None):
        self._records = dict(records)
        self._fail_get = fail_get
        self.get_calls = []

    def get(self, pk):
        self.get_calls.append(pk)
        if self._fail_get is not None:
            raise self._fail_get
        if pk not in self._records:
            raise _FakeDoesNotExist(f"Partition {pk} not found")
        return self._records[pk]


class _StubUser:
    def __init__(
        self,
        username="user",
        *,
        is_authenticated=True,
        is_superuser=False,
        roles=(),
        fail_role_check=None,
    ):
        self.username = username
        self.is_authenticated = is_authenticated
        self.is_superuser = is_superuser
        self.roles = set(roles)
        self._fail_role_check = fail_role_check
        self.role_check_calls = 0

    def has_admin_role(self):
        self.role_check_calls += 1
        if self._fail_role_check is not None:
            raise self._fail_role_check
        return 1 in self.roles


class _MinimalUser:
    """User stub lacking is_superuser and has_admin_role attributes."""

    def __init__(self, username="minimal", *, is_authenticated=True):
        self.username = username
        self.is_authenticated = is_authenticated


class _NonCallableRoleAttrUser:
    """User stub where has_admin_role is a truthy non-callable attribute."""

    def __init__(self):
        self.is_authenticated = True
        self.is_superuser = False
        self.has_admin_role = True


class _StubRequest:
    def __init__(self, user, method="POST"):
        self.user = user
        self.method = method


def _load_clusters_view(records=None, fail_get=None):
    """Import ghpcfe/views/clusters.py inside a throwaway package."""
    manager = _FakePartitionManager(records or {}, fail_get=fail_get)
    cluster_partition_cls = type(
        "ClusterPartition",
        (),
        {"DoesNotExist": _FakeDoesNotExist, "objects": manager},
    )

    generic_mod = _module(
        "django.views.generic",
        ListView=type("ListView", (_StubView,), {}),
        DetailView=type("DetailView", (_StubView,), {}),
        View=_StubView,
    )
    generic_edit_mod = _module(
        "django.views.generic.edit",
        CreateView=type("CreateView", (_StubView,), {}),
        UpdateView=type("UpdateView", (_StubView,), {}),
        DeleteView=type("DeleteView", (_StubView,), {}),
    )
    views_mod = _package("django.views", generic=generic_mod, View=_StubView)

    pkg = "ofe_partition_delete_stub"
    models_mod = _module(
        f"{pkg}.models",
        Application=type("Application", (), {}),
        Cluster=type("Cluster", (), {}),
        Credential=type("Credential", (), {}),
        Job=type("Job", (), {}),
        Filesystem=type("Filesystem", (), {}),
        FilesystemExport=type("FilesystemExport", (), {}),
        MountPoint=type("MountPoint", (), {}),
        FilesystemImpl=type("FilesystemImpl", (), {}),
        Role=type("Role", (), {"CLUSTERADMIN": 1, "NORMALUSER": 2, "VIEWER": 3}),
        ClusterPartition=cluster_partition_cls,
        VirtualSubnet=type("VirtualSubnet", (), {}),
        Task=type("Task", (), {}),
        User=type("User", (), {}),
        ContainerRegistry=type("ContainerRegistry", (), {}),
    )
    cm_utils = _module(
        f"{pkg}.cluster_manager.utils",
        load_config=lambda: {"server": {"gcs_bucket": "test-bucket"}},
    )
    cm_pkg = _package(
        f"{pkg}.cluster_manager",
        cloud_info=_module(f"{pkg}.cluster_manager.cloud_info"),
        c2=_module(f"{pkg}.cluster_manager.c2"),
        utils=cm_utils,
    )

    stubs = {
        "asgiref": _package("asgiref"),
        "asgiref.sync": _module("asgiref.sync", sync_to_async=lambda fn: fn),
        "rest_framework": _package(
            "rest_framework",
            viewsets=_module(
                "rest_framework.viewsets",
                ModelViewSet=type("ModelViewSet", (), {}),
                ViewSet=type("ViewSet", (), {}),
            ),
        ),
        "rest_framework.authentication": _module(
            "rest_framework.authentication",
            SessionAuthentication=type("SessionAuthentication", (), {}),
            TokenAuthentication=type("TokenAuthentication", (), {}),
        ),
        "rest_framework.permissions": _module(
            "rest_framework.permissions",
            IsAuthenticated=type("IsAuthenticated", (), {}),
        ),
        "rest_framework.decorators": _module(
            "rest_framework.decorators",
            action=lambda *a, **kw: (lambda fn: fn),
        ),
        "rest_framework.response": _module(
            "rest_framework.response",
            Response=type("Response", (), {}),
        ),
        "django": _package("django"),
        "django.shortcuts": _module(
            "django.shortcuts",
            render=lambda *a, **kw: None,
            get_object_or_404=lambda *a, **kw: None,
            redirect=lambda *a, **kw: None,
        ),
        "django.db": _package(
            "django.db",
            transaction=_module("django.db.transaction"),
        ),
        "django.db.models": _module("django.db.models", Q=type("Q", (), {})),
        "django.utils": _package(
            "django.utils",
            timezone=_module("django.utils.timezone"),
        ),
        "django.contrib": _package(
            "django.contrib",
            messages=_module("django.contrib.messages"),
        ),
        "django.contrib.auth": _package("django.contrib.auth"),
        "django.contrib.auth.mixins": _module(
            "django.contrib.auth.mixins",
            LoginRequiredMixin=_StubLoginRequiredMixin,
        ),
        "django.contrib.auth.views": _module(
            "django.contrib.auth.views",
            redirect_to_login=lambda *a, **kw: None,
        ),
        "django.core": _package("django.core"),
        "django.core.exceptions": _module(
            "django.core.exceptions",
            ValidationError=type("ValidationError", (Exception,), {}),
        ),
        "django.http": _module(
            "django.http",
            HttpResponse=type("HttpResponse", (), {}),
            HttpResponseRedirect=_StubHttpResponseRedirect,
            JsonResponse=_StubJsonResponse,
            HttpResponseNotFound=type("HttpResponseNotFound", (), {}),
        ),
        "django.urls": _module("django.urls", reverse=lambda *a, **kw: "/"),
        "django.forms": _module(
            "django.forms",
            inlineformset_factory=lambda *a, **kw: None,
        ),
        "django.views": views_mod,
        "django.views.generic": generic_mod,
        "django.views.generic.edit": generic_edit_mod,
        pkg: _package(pkg),
        f"{pkg}.models": models_mod,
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
        f"{pkg}.cluster_manager": cm_pkg,
        f"{pkg}.cluster_manager.clusterinfo": _module(
            f"{pkg}.cluster_manager.clusterinfo",
            ClusterInfo=type("ClusterInfo", (), {}),
        ),
        f"{pkg}.views": _package(f"{pkg}.views"),
        f"{pkg}.views.asyncview": _module(
            f"{pkg}.views.asyncview",
            BackendAsyncView=type("BackendAsyncView", (_StubView,), {}),
        ),
        f"{pkg}.views.view_utils": _module(
            f"{pkg}.views.view_utils",
            TerraformLogFile=type("TerraformLogFile", (), {}),
            GCSFile=type("GCSFile", (), {}),
            StreamingFileView=type("StreamingFileView", (_StubView,), {}),
        ),
    }

    with mock.patch.dict(sys.modules, stubs):
        spec = importlib.util.spec_from_file_location(
            f"{pkg}.views.clusters", CLUSTERS_VIEW_PATH
        )
        module = importlib.util.module_from_spec(spec)
        sys.modules[spec.name] = module
        spec.loader.exec_module(module)
    return module, manager


# --- Bucket 1: Baseline happy paths (zero regressions for admins) ---


def test_cluster_admin_can_delete_target_partition_only():
    target = _FakePartition(pk=42, name="batch")
    sibling = _FakePartition(pk=43, name="gpu")
    mod, manager = _load_clusters_view({42: target, 43: sibling})
    admin = _StubUser(
        username="cluster_admin",
        is_authenticated=True,
        is_superuser=False,
        roles=(1,),
    )

    response = mod.ClusterPartitionDeleteView().dispatch(
        _StubRequest(admin), partition_id=42
    )

    assert response.status_code == 200
    assert response.data == {"success": True}
    assert manager.get_calls == [42]
    assert admin.role_check_calls == 1
    assert target.deleted
    assert not sibling.deleted


def test_multi_role_admin_can_delete_partition():
    partition = _FakePartition(pk=42)
    mod, manager = _load_clusters_view({42: partition})
    admin = _StubUser(
        username="multi_role_admin",
        is_authenticated=True,
        is_superuser=False,
        roles=(1, 2, 3),
    )

    response = mod.ClusterPartitionDeleteView().dispatch(
        _StubRequest(admin), partition_id=42
    )

    assert response.status_code == 200
    assert response.data == {"success": True}
    assert manager.get_calls == [42]
    assert partition.deleted


def test_superuser_can_delete_partition_without_role_query():
    partition = _FakePartition(pk=42)
    mod, manager = _load_clusters_view({42: partition})
    superuser = _StubUser(
        username="root",
        is_authenticated=True,
        is_superuser=True,
        roles=(),
    )

    response = mod.ClusterPartitionDeleteView().dispatch(
        _StubRequest(superuser), partition_id=42
    )

    assert response.status_code == 200
    assert response.data == {"success": True}
    assert superuser.role_check_calls == 0
    assert manager.get_calls == [42]
    assert partition.deleted


def test_admin_missing_partition_returns_404():
    mod, manager = _load_clusters_view({})
    admin = _StubUser(is_authenticated=True, is_superuser=False, roles=(1,))

    response = mod.ClusterPartitionDeleteView().dispatch(
        _StubRequest(admin), partition_id=999
    )

    assert response.status_code == 404
    assert response.data == {"success": False, "error": "Partition not found."}
    assert manager.get_calls == [999]


def test_admin_missing_partition_id_kwarg_returns_404():
    mod, manager = _load_clusters_view({42: _FakePartition(pk=42)})
    admin = _StubUser(is_authenticated=True, is_superuser=False, roles=(1,))

    response = mod.ClusterPartitionDeleteView().dispatch(_StubRequest(admin))

    assert response.status_code == 404
    assert response.data == {"success": False, "error": "Partition not found."}
    assert manager.get_calls == [None]


# --- Bucket 2 & 3: Negative guardrails & role enforcement ---


def test_unauthenticated_user_rejected_by_dispatch():
    partition = _FakePartition(pk=42)
    mod, manager = _load_clusters_view({42: partition})
    user = _StubUser(is_authenticated=False, is_superuser=True, roles=(1,))

    response = mod.ClusterPartitionDeleteView().dispatch(
        _StubRequest(user), partition_id=42
    )

    assert response.status_code == 302
    assert manager.get_calls == []
    assert not partition.deleted


def test_unauthenticated_direct_post_returns_403():
    partition = _FakePartition(pk=42)
    mod, manager = _load_clusters_view({42: partition})
    anon = _MinimalUser(username="anon", is_authenticated=False)

    response = mod.ClusterPartitionDeleteView().post(
        _StubRequest(anon), partition_id=42
    )

    assert response.status_code == 403
    assert response.data == {"success": False, "error": "Permission denied."}
    assert manager.get_calls == []
    assert not partition.deleted


def test_unauthenticated_superuser_direct_post_returns_403():
    partition = _FakePartition(pk=42)
    mod, manager = _load_clusters_view({42: partition})
    user = _StubUser(is_authenticated=False, is_superuser=True, roles=(1,))

    response = mod.ClusterPartitionDeleteView().post(
        _StubRequest(user), partition_id=42
    )

    assert response.status_code == 403
    assert response.data == {"success": False, "error": "Permission denied."}
    assert user.role_check_calls == 0
    assert manager.get_calls == []
    assert not partition.deleted


def test_none_user_direct_post_returns_403():
    partition = _FakePartition(pk=42)
    mod, manager = _load_clusters_view({42: partition})

    response = mod.ClusterPartitionDeleteView().post(
        _StubRequest(None), partition_id=42
    )

    assert response.status_code == 403
    assert response.data == {"success": False, "error": "Permission denied."}
    assert manager.get_calls == []
    assert not partition.deleted


@pytest.mark.parametrize(
    "roles",
    [
        (),
        (2,),
        (3,),
        (2, 3),
    ],
    ids=["no_roles", "normal_user", "viewer", "normal_and_viewer"],
)
def test_non_admin_roles_cannot_delete_partition(roles):
    partition = _FakePartition(pk=42)
    mod, manager = _load_clusters_view({42: partition})
    user = _StubUser(
        username="non_admin",
        is_authenticated=True,
        is_superuser=False,
        roles=roles,
    )

    response = mod.ClusterPartitionDeleteView().dispatch(
        _StubRequest(user), partition_id=42
    )

    assert response.status_code == 403
    assert response.data == {"success": False, "error": "Permission denied."}
    assert manager.get_calls == []
    assert not partition.deleted


def test_minimal_user_without_role_attributes_cannot_delete_partition():
    partition = _FakePartition(pk=42)
    mod, manager = _load_clusters_view({42: partition})
    user = _MinimalUser(username="basic", is_authenticated=True)

    response = mod.ClusterPartitionDeleteView().dispatch(
        _StubRequest(user), partition_id=42
    )

    assert response.status_code == 403
    assert response.data == {"success": False, "error": "Permission denied."}
    assert manager.get_calls == []
    assert not partition.deleted


def test_non_callable_has_admin_role_attribute_fails_closed():
    partition = _FakePartition(pk=42)
    mod, manager = _load_clusters_view({42: partition})
    user = _NonCallableRoleAttrUser()

    response = mod.ClusterPartitionDeleteView().dispatch(
        _StubRequest(user), partition_id=42
    )

    assert response.status_code == 403
    assert response.data == {"success": False, "error": "Permission denied."}
    assert manager.get_calls == []
    assert not partition.deleted


def test_non_admin_gets_403_even_for_missing_partition():
    mod, manager = _load_clusters_view({})
    user = _StubUser(is_authenticated=True, is_superuser=False, roles=(2,))

    response = mod.ClusterPartitionDeleteView().dispatch(
        _StubRequest(user), partition_id=999
    )

    assert response.status_code == 403
    assert manager.get_calls == []


@pytest.mark.parametrize("method", ["GET", "PUT", "PATCH", "DELETE"])
def test_non_post_methods_rejected_with_405(method):
    partition = _FakePartition(pk=42)
    mod, manager = _load_clusters_view({42: partition})
    admin = _StubUser(is_authenticated=True, is_superuser=True, roles=(1,))

    response = mod.ClusterPartitionDeleteView().dispatch(
        _StubRequest(admin, method=method), partition_id=42
    )

    assert response.status_code == 405
    assert manager.get_calls == []
    assert not partition.deleted


# --- Bucket 4: Fault / error handling & logging ---


def test_role_lookup_failure_fails_closed_with_generic_500():
    partition = _FakePartition(pk=42)
    mod, manager = _load_clusters_view({42: partition})
    user = _StubUser(
        is_authenticated=True,
        is_superuser=False,
        fail_role_check=RuntimeError("database connection error"),
    )

    with mock.patch.object(mod.logger, "exception") as mock_log:
        response = mod.ClusterPartitionDeleteView().dispatch(
            _StubRequest(user), partition_id=42
        )

    assert response.status_code == 500
    assert response.data == {
        "success": False,
        "error": "Failed to verify permissions.",
    }
    assert "database connection error" not in response.data["error"]
    assert manager.get_calls == []
    assert not partition.deleted
    mock_log.assert_called_once()


def test_unexpected_get_error_returns_generic_500():
    partition = _FakePartition(pk=42)
    mod, manager = _load_clusters_view(
        {42: partition},
        fail_get=RuntimeError("database connection error"),
    )
    admin = _StubUser(is_authenticated=True, is_superuser=True, roles=(1,))

    with mock.patch.object(mod.logger, "exception") as mock_log:
        response = mod.ClusterPartitionDeleteView().dispatch(
            _StubRequest(admin), partition_id=42
        )

    assert response.status_code == 500
    assert response.data == {
        "success": False,
        "error": "Failed to delete partition.",
    }
    assert "database connection error" not in response.data["error"]
    assert manager.get_calls == [42]
    assert not partition.deleted
    mock_log.assert_called_once()


def test_unexpected_delete_error_returns_generic_500():
    partition = _FakePartition(
        pk=42, fail_delete=RuntimeError("database connection error")
    )
    mod, manager = _load_clusters_view({42: partition})
    admin = _StubUser(is_authenticated=True, is_superuser=True, roles=(1,))

    with mock.patch.object(mod.logger, "exception") as mock_log:
        response = mod.ClusterPartitionDeleteView().dispatch(
            _StubRequest(admin), partition_id=42
        )

    assert response.status_code == 500
    assert response.data == {
        "success": False,
        "error": "Failed to delete partition.",
    }
    assert "database connection error" not in response.data["error"]
    assert manager.get_calls == [42]
    mock_log.assert_called_once()


# --- Contract checks against urls.py, models.py, and template caller ---


def test_partition_delete_url_wiring():
    src = URLS_PATH.read_text(encoding="utf-8")
    assert '"clusters/partition-delete/<int:partition_id>"' in src
    assert "ClusterPartitionDeleteView.as_view()" in src


def test_model_admin_role_contract():
    src = MODELS_PATH.read_text(encoding="utf-8")
    assert "CLUSTERADMIN = 1" in src
    assert "def has_admin_role(self):" in src
    assert "self.roles.filter(id=1).exists()" in src


def test_template_caller_uses_post_with_csrf_token():
    src = UPDATE_FORM_TEMPLATE_PATH.read_text(encoding="utf-8")
    assert "url: '/clusters/partition-delete/' + partitionId" in src
    assert "type: 'POST'" in src
    assert "'csrfmiddlewaretoken': '{{ csrf_token }}'" in src
