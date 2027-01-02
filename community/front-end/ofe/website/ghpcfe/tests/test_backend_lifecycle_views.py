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

"""Unit tests for cluster and filesystem backend lifecycle views and templates.

Importable without Django so root unittest/pytest runs these tests directly.
"""

import asyncio
import importlib.util
import re
import sys
import threading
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


def _load_file(module_name, file_path, stubs):
    spec = importlib.util.spec_from_file_location(module_name, file_path)
    mod = importlib.util.module_from_spec(spec)
    with mock.patch.dict(sys.modules, {**stubs, module_name: mod}):
        spec.loader.exec_module(mod)
    return mod


def _sync_to_async(fn, thread_sensitive=True):
    async def _wrapper(*args, **kwargs):
        return fn(*args, **kwargs)

    return _wrapper


class _PermissionDenied(Exception):
    pass


class _Http404(Exception):
    pass


class _StubView:
    pass


class _StubLoginRequiredMixin:
    pass


class _StubUserPassesTestMixin:
    pass


class _StubSuperUserRequiredMixin(
    _StubLoginRequiredMixin, _StubUserPassesTestMixin
):
    pass


class _StubClusterAdminRequiredMixin(
    _StubLoginRequiredMixin, _StubUserPassesTestMixin
):
    def handle_no_permission(self):
        raise _PermissionDenied()


class _StubFormView(_StubView):
    def form_valid(self, form):
        self.object = form.save()
        return types.SimpleNamespace(url=self.get_success_url())


class _StubUser:
    def __init__(
        self,
        username="user",
        is_authenticated=True,
        is_superuser=False,
        admin_role=False,
    ):
        self.username = username
        self.is_authenticated = is_authenticated
        self.is_superuser = is_superuser
        self._admin_role = admin_role

    def has_admin_role(self):
        return self._admin_role


class _StubQuerySet:
    def __init__(self, items=None):
        self.items = list(items or [])
        self.filters = []
        self.distinct_called = False

    def filter(self, **kwargs):
        child = _StubQuerySet(self.items)
        child.filters = list(self.filters) + [kwargs]
        return child

    def distinct(self):
        self.distinct_called = True
        return self

    def exists(self):
        return bool(self.items)

    def first(self):
        return self.items[0] if self.items else None


def _load_permissions():
    stubs = {
        "rest_framework": _package("rest_framework"),
        "rest_framework.permissions": _module(
            "rest_framework.permissions", BasePermission=type("BP", (), {})
        ),
        "django": _package("django"),
        "django.contrib": _package("django.contrib"),
        "django.contrib.auth": _package("django.contrib.auth"),
        "django.contrib.auth.mixins": _module(
            "django.contrib.auth.mixins",
            LoginRequiredMixin=_StubLoginRequiredMixin,
            UserPassesTestMixin=_StubUserPassesTestMixin,
        ),
    }
    return _load_file(
        "ofe_lifecycle_perms", GHPCFE_DIR / "permissions.py", stubs
    )


class StartBackgroundTaskTests(unittest.TestCase):
    """Verify BackendAsyncView.start_background_task lifecycle and cleanup."""

    def _load_asyncview(
        self,
        token_key="tok-123",
        token_created=False,
        delete_raises=False,
        cluster_exists=False,
    ):
        perms = _load_permissions()
        deleted = []
        created = []
        closed = []
        events = []
        token_calls = []
        on_commit_cbs = []

        class _FakeTaskRecord:
            def __init__(self, pk, owner, title, data):
                self.pk = pk
                self.id = pk
                self.owner = owner
                self.title = title
                self.data = data

            def delete(self):
                events.append("delete")
                if delete_raises:
                    raise RuntimeError("delete boom")
                deleted.append(self.pk)

        def _create_task(owner, title, data):
            rec = _FakeTaskRecord(len(created) + 1, owner, title, data)
            created.append(rec)
            return rec

        def _get_or_create_token(user=None):
            token_calls.append(user)
            return (types.SimpleNamespace(key=token_key), token_created)

        def _close_old():
            events.append("close_old")

        def _close_conn():
            events.append("close_conn")
            closed.append(True)

        task_cls = types.SimpleNamespace(
            objects=types.SimpleNamespace(create=_create_task)
        )
        token_cls = types.SimpleNamespace(
            objects=types.SimpleNamespace(get_or_create=_get_or_create_token)
        )
        cluster_qs = _StubQuerySet([object()] if cluster_exists else [])
        pkg = "ofe_asyncview_lifecycle_test"
        stubs = {
            "asgiref": _package("asgiref"),
            "asgiref.sync": _module(
                "asgiref.sync", sync_to_async=_sync_to_async
            ),
            "django": _package("django"),
            "django.core": _package("django.core"),
            "django.core.exceptions": _module(
                "django.core.exceptions", PermissionDenied=_PermissionDenied
            ),
            "django.db": _module(
                "django.db",
                close_old_connections=_close_old,
                connection=types.SimpleNamespace(close=_close_conn),
                transaction=types.SimpleNamespace(
                    on_commit=on_commit_cbs.append
                ),
            ),
            "django.utils": _package("django.utils"),
            "django.utils.decorators": _module(
                "django.utils.decorators", classonlymethod=classmethod
            ),
            "django.views": _package(
                "django.views",
                generic=_module("django.views.generic", View=_StubView),
            ),
            "rest_framework": _package(
                "rest_framework",
                viewsets=_module(
                    "rest_framework.viewsets",
                    ReadOnlyModelViewSet=type("ROMVS", (), {}),
                ),
            ),
            "rest_framework.authentication": _module(
                "rest_framework.authentication",
                SessionAuthentication=type("SA", (), {}),
                TokenAuthentication=type("TA", (), {}),
            ),
            "rest_framework.authtoken": _package("rest_framework.authtoken"),
            "rest_framework.authtoken.models": _module(
                "rest_framework.authtoken.models", Token=token_cls
            ),
            "rest_framework.permissions": _module(
                "rest_framework.permissions",
                IsAuthenticated=type("IA", (), {}),
            ),
            pkg: _package(pkg),
            f"{pkg}.models": _module(
                f"{pkg}.models",
                Cluster=types.SimpleNamespace(
                    objects=types.SimpleNamespace(filter=cluster_qs.filter)
                ),
                Task=task_cls,
            ),
            f"{pkg}.permissions": _module(
                f"{pkg}.permissions", is_cluster_admin=perms.is_cluster_admin
            ),
            f"{pkg}.serializers": _module(
                f"{pkg}.serializers",
                TaskSerializer=type("TaskSerializer", (), {}),
            ),
            f"{pkg}.views": _package(f"{pkg}.views"),
        }
        mod = _load_file(
            f"{pkg}.views.asyncview", VIEWS_DIR / "asyncview.py", stubs
        )
        return (
            mod,
            created,
            deleted,
            closed,
            events,
            token_calls,
            on_commit_cbs,
            stubs,
        )

    def test_start_background_task_defers_until_commit_and_cleans_up(self):
        (
            mod,
            created,
            deleted,
            closed,
            events,
            token_calls,
            on_commit_cbs,
            stubs,
        ) = self._load_asyncview(token_created=True)
        done = threading.Event()
        seen = []
        alice = _StubUser("alice")

        def _cmd(task_id, token, arg1, extra=None):
            seen.append((task_id, token, arg1, extra))
            done.set()

        orig_thread = threading.Thread
        threads = []

        def _capture_thread(*args, **kwargs):
            t = orig_thread(*args, **kwargs)
            threads.append(t)
            return t

        with mock.patch.dict(sys.modules, stubs), mock.patch.object(
            mod.threading, "Thread", side_effect=_capture_thread
        ):
            rec = mod.BackendAsyncView.start_background_task(
                alice,
                "Test Task",
                _cmd,
                "payload",
                task_data={"step": 1},
                extra="kw",
            )
            self.assertEqual(len(on_commit_cbs), 1)
            self.assertEqual(len(threads), 1)
            self.assertFalse(threads[0].is_alive())
            self.assertEqual(seen, [])

            on_commit_cbs[0]()
            self.assertTrue(done.wait(timeout=5))
            for t in threads:
                t.join(timeout=5)

        self.assertEqual(len(created), 1)
        self.assertEqual(created[0].data, {"step": 1})
        self.assertEqual(token_calls, [alice])
        self.assertEqual(seen, [(rec.pk, "tok-123", "payload", "kw")])
        self.assertEqual(deleted, [rec.pk])
        self.assertEqual(closed, [True])
        self.assertEqual(events, ["close_old", "delete", "close_conn"])

    def test_start_background_task_deletes_record_when_cmd_raises(self):
        mod, _, deleted, closed, _, _, on_commit_cbs, stubs = (
            self._load_asyncview()
        )

        def _failing_cmd(task_id, token):
            raise RuntimeError("boom")

        orig_thread = threading.Thread
        threads = []

        def _capture_thread(*args, **kwargs):
            t = orig_thread(*args, **kwargs)
            threads.append(t)
            return t

        with mock.patch.dict(sys.modules, stubs), mock.patch.object(
            mod.threading, "Thread", side_effect=_capture_thread
        ):
            rec = mod.BackendAsyncView.start_background_task(
                _StubUser("alice"), "Failing Task", _failing_cmd
            )
            on_commit_cbs[0]()
            for t in threads:
                t.join(timeout=5)

        self.assertEqual(deleted, [rec.pk])
        self.assertEqual(closed, [True])

    def test_start_background_task_closes_connection_when_delete_raises(self):
        mod, _, deleted, closed, _, _, on_commit_cbs, stubs = (
            self._load_asyncview(delete_raises=True)
        )

        orig_thread = threading.Thread
        threads = []

        def _capture_thread(*args, **kwargs):
            t = orig_thread(*args, **kwargs)
            threads.append(t)
            return t

        with mock.patch.dict(sys.modules, stubs), mock.patch.object(
            mod.threading, "Thread", side_effect=_capture_thread
        ):
            mod.BackendAsyncView.start_background_task(
                _StubUser("alice"), "Delete Fail", lambda tid, tok: None
            )
            on_commit_cbs[0]()
            for t in threads:
                t.join(timeout=5)

        self.assertEqual(deleted, [])
        self.assertEqual(closed, [True])

    def test_backend_async_view_access_and_token_helpers(self):
        mod, _, _, _, _, token_calls, _, _ = self._load_asyncview(
            cluster_exists=False
        )
        view = mod.BackendAsyncView()
        anon = _StubUser("anon", is_authenticated=False)
        normal = _StubUser("normal", is_authenticated=True, admin_role=False)
        admin = _StubUser("admin", is_authenticated=True, admin_role=True)

        with self.assertRaises(_PermissionDenied):
            asyncio.run(view.test_user_access_to_cluster(anon, 42))
        with self.assertRaises(_PermissionDenied):
            asyncio.run(view.test_user_access_to_cluster(normal, 42))
        asyncio.run(view.test_user_access_to_cluster(admin, 42))
        self.assertEqual(asyncio.run(view.get_user_token(admin)), "tok-123")
        self.assertEqual(token_calls, [admin])

        mod_auth, *_ = self._load_asyncview(cluster_exists=True)
        asyncio.run(
            mod_auth.BackendAsyncView().test_user_access_to_cluster(normal, 42)
        )


class ClusterBackendLifecycleTests(unittest.TestCase):
    """Verify POST-only cluster backend views, access checks, and create/update flows."""

    def _load_clusters(self, cluster_items=None, cred_items=None):
        perms = _load_permissions()
        cluster_obj = types.SimpleNamespace(
            pk=42,
            status="r",
            cloud_state="m",
            cloud_credential=types.SimpleNamespace(detail='{"k":"v"}'),
            save=mock.MagicMock(),
        )
        cluster_qs = _StubQuerySet(
            [cluster_obj] if cluster_items is None else cluster_items
        )
        cred_qs = _StubQuerySet(cred_items or [])
        cred_filter_calls = []
        saved_clusters = []

        class _FakeCluster:
            objects = types.SimpleNamespace(
                all=lambda: cluster_qs,
                get=lambda pk=None: cluster_obj,
            )

            def __init__(self, **kwargs):
                self.pk = 99
                for k, v in kwargs.items():
                    setattr(self, k, v)

            def save(self):
                saved_clusters.append(self)

        class _FakeBackendAsyncView(_StubView):
            start_background_task = staticmethod(mock.MagicMock())

            def __init__(self):
                self.access_checks = []
                self.created_tasks = []
                self.deny_cluster_access = False

            async def test_user_is_cluster_admin(self, user):
                if not perms.is_cluster_admin(user):
                    raise _PermissionDenied()

            async def test_user_is_superuser(self, user):
                if not (
                    getattr(user, "is_authenticated", False)
                    and bool(getattr(user, "is_superuser", False))
                ):
                    raise _PermissionDenied()

            async def test_user_access_to_cluster(self, user, cluster_id):
                self.access_checks.append((user, cluster_id))
                if self.deny_cluster_access:
                    raise _PermissionDenied()

            async def create_task(self, title, *args):
                self.created_tasks.append((title, args))
                return types.SimpleNamespace(id=1)

        c2_mod = _module("c2", send_command=mock.MagicMock())
        messages_mod = _module(
            "django.contrib.messages",
            error=mock.MagicMock(),
            success=mock.MagicMock(),
            warning=mock.MagicMock(),
        )
        redirect_to_login_mock = mock.MagicMock(
            side_effect=lambda target: types.SimpleNamespace(login_next=target)
        )

        def _fake_404(qs_or_cls, **kwargs):
            if isinstance(qs_or_cls, _StubQuerySet):
                if not qs_or_cls.items:
                    raise _Http404()
                return qs_or_cls.items[0]
            return cluster_obj

        generic_mod = _module(
            "django.views.generic",
            ListView=_StubView,
            DetailView=_StubView,
            View=_StubView,
        )
        generic_edit_mod = _module(
            "django.views.generic.edit",
            CreateView=_StubFormView,
            UpdateView=_StubFormView,
            DeleteView=_StubFormView,
        )

        pkg = "ofe_clusters_lifecycle_test"
        stubs = {
            "asgiref": _package("asgiref"),
            "asgiref.sync": _module(
                "asgiref.sync", sync_to_async=_sync_to_async
            ),
            "rest_framework": _package(
                "rest_framework",
                viewsets=_module(
                    "rest_framework.viewsets",
                    ReadOnlyModelViewSet=type("ROMVS", (), {}),
                    ViewSet=type("VS", (), {}),
                ),
            ),
            "rest_framework.authentication": _module(
                "rest_framework.authentication",
                SessionAuthentication=type("SA", (), {}),
                TokenAuthentication=type("TA", (), {}),
            ),
            "rest_framework.permissions": _module(
                "rest_framework.permissions",
                IsAuthenticated=type("IA", (), {}),
            ),
            "rest_framework.decorators": _module(
                "rest_framework.decorators",
                action=lambda *a, **kw: (lambda fn: fn),
            ),
            "rest_framework.response": _module(
                "rest_framework.response", Response=lambda *a, **kw: None
            ),
            "django": _package("django"),
            "django.shortcuts": _module(
                "django.shortcuts",
                render=lambda *a, **kw: None,
                get_object_or_404=_fake_404,
                redirect=lambda name, **kw: types.SimpleNamespace(
                    redirect_name=name, redirect_kwargs=kw
                ),
            ),
            "django.db": _module(
                "django.db",
                transaction=types.SimpleNamespace(atomic=mock.MagicMock()),
            ),
            "django.db.models": _module(
                "django.db.models", Q=type("Q", (), {})
            ),
            "django.utils": _package("django.utils"),
            "django.utils.timezone": _module(
                "django.utils.timezone", now=lambda: None
            ),
            "django.contrib": _package(
                "django.contrib", messages=messages_mod
            ),
            "django.contrib.auth": _package("django.contrib.auth"),
            "django.contrib.auth.mixins": _module(
                "django.contrib.auth.mixins",
                LoginRequiredMixin=_StubLoginRequiredMixin,
            ),
            "django.contrib.auth.views": _module(
                "django.contrib.auth.views",
                redirect_to_login=redirect_to_login_mock,
            ),
            "django.core": _package("django.core"),
            "django.core.exceptions": _module(
                "django.core.exceptions", ValidationError=ValueError
            ),
            "django.http": _module(
                "django.http",
                HttpResponse=lambda *a, **kw: None,
                HttpResponseRedirect=lambda url: types.SimpleNamespace(
                    url=url
                ),
                JsonResponse=lambda payload, status=200: types.SimpleNamespace(
                    payload=payload, status_code=status
                ),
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
                Cluster=_FakeCluster,
                Credential=types.SimpleNamespace(
                    objects=types.SimpleNamespace(
                        filter=lambda **kw: (
                            cred_filter_calls.append(kw) or cred_qs
                        )
                    )
                ),
                Job=type("Job", (), {}),
                Filesystem=type("Filesystem", (), {}),
                FilesystemExport=type("FilesystemExport", (), {}),
                MountPoint=type("MountPoint", (), {}),
                FilesystemImpl=types.SimpleNamespace(BUILT_IN="b"),
                ClusterPartition=type("ClusterPartition", (), {}),
                VirtualSubnet=type("VirtualSubnet", (), {}),
                User=type("User", (), {}),
                ContainerRegistry=type("ContainerRegistry", (), {}),
            ),
            f"{pkg}.serializers": _module(
                f"{pkg}.serializers",
                ClusterSerializer=type("ClusterSerializer", (), {}),
            ),
            f"{pkg}.permissions": _module(
                f"{pkg}.permissions",
                ClusterAdminRequiredMixin=_StubClusterAdminRequiredMixin,
                filter_clusters_for_user=perms.filter_clusters_for_user,
                is_cluster_admin=perms.is_cluster_admin,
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
                cloud_info=_module("cloud_info"),
                c2=c2_mod,
                utils=_module(
                    "utils",
                    load_config=lambda: {"server": {"gcs_bucket": "b"}},
                ),
            ),
            f"{pkg}.cluster_manager.clusterinfo": _module(
                f"{pkg}.cluster_manager.clusterinfo",
                ClusterInfo=mock.MagicMock(),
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
        mod = _load_file(
            f"{pkg}.views.clusters", VIEWS_DIR / "clusters.py", stubs
        )
        return (
            mod,
            cluster_obj,
            saved_clusters,
            c2_mod,
            messages_mod,
            redirect_to_login_mock,
            _FakeBackendAsyncView,
            cred_filter_calls,
        )

    def test_cluster_backend_lifecycle_views_are_post_only(self):
        mod, *_ = self._load_clusters()
        for cls_name in (
            "ClusterCreateView",
            "BackendCreateCluster",
            "BackendReconfigureCluster",
            "BackendStartCluster",
            "BackendDestroyCluster",
            "BackendSyncCluster",
        ):
            cls = getattr(mod, cls_name)
            self.assertTrue(
                callable(getattr(cls, "post", None)),
                f"{cls_name} must define post()",
            )
            self.assertIsNone(
                getattr(cls, "get", None),
                f"{cls_name} must not define get()",
            )

    def test_async_cluster_lifecycle_views_enforce_admin_and_object_access(
        self,
    ):
        mod, _, _, _, _, redirect_to_login_mock, _, _ = self._load_clusters()
        anon = _StubUser("anon", is_authenticated=False)
        normal = _StubUser("normal", is_authenticated=True, admin_role=False)
        admin = _StubUser("admin", is_authenticated=True, admin_role=True)

        cases = [
            (
                mod.BackendCreateCluster,
                "Create Cluster",
                "/cluster-update/",
                "/cluster-update/",
            ),
            (
                mod.BackendReconfigureCluster,
                "Live Reconfigure the Cluster",
                "/cluster-detail/",
                "/cluster-detail/",
            ),
            (
                mod.BackendStartCluster,
                "Start Cluster",
                "/cluster-detail/",
                "/cluster-detail/",
            ),
            (
                mod.BackendDestroyCluster,
                "Destroy Cluster",
                "/cluster-detail/",
                "/cluster-destroy/",
            ),
        ]
        for cls, expected_title, expected_prefix, expected_login in cases:
            with self.subTest(view=cls.__name__):
                view = cls()
                anon_req = types.SimpleNamespace(
                    user=anon, get_full_path=lambda: "/backend/x"
                )
                resp = asyncio.run(view.post(anon_req, pk=42))
                self.assertIsInstance(resp.login_next, str)
                self.assertTrue(resp.login_next.startswith(expected_login))
                self.assertNotIn("backend-", resp.login_next)
                self.assertEqual(view.created_tasks, [])

                normal_req = types.SimpleNamespace(
                    user=normal, get_full_path=lambda: "/backend/x"
                )
                with self.assertRaises(_PermissionDenied):
                    asyncio.run(view.post(normal_req, pk=42))
                self.assertEqual(view.created_tasks, [])

                view.deny_cluster_access = True
                admin_req = types.SimpleNamespace(
                    user=admin, get_full_path=lambda: "/backend/x"
                )
                with self.assertRaises(_PermissionDenied):
                    asyncio.run(view.post(admin_req, pk=42))
                self.assertEqual(view.access_checks, [(admin, 42)])
                self.assertEqual(view.created_tasks, [])

                view.deny_cluster_access = False
                resp = asyncio.run(view.post(admin_req, pk=42))
                self.assertTrue(resp.url.startswith(expected_prefix))
                self.assertEqual(len(view.created_tasks), 1)
                self.assertEqual(view.created_tasks[0][0], expected_title)
        self.assertEqual(redirect_to_login_mock.call_count, len(cases))

    def test_post_only_mixin_views_redirect_unauthenticated_to_get_pages(self):
        mod, *_ = self._load_clusters()
        anon = _StubUser("anon", is_authenticated=False)
        normal = _StubUser("normal", is_authenticated=True, admin_role=False)

        create_view = mod.ClusterCreateView()
        create_view.request = types.SimpleNamespace(user=anon)
        resp = create_view.handle_no_permission()
        self.assertIsInstance(resp.login_next, str)
        self.assertTrue(resp.login_next.startswith("/clusters/"))

        create_view.request = types.SimpleNamespace(user=normal)
        with self.assertRaises(_PermissionDenied):
            create_view.handle_no_permission()

        sync_view = mod.BackendSyncCluster()
        sync_view.kwargs = {"pk": 42}
        sync_view.request = types.SimpleNamespace(user=anon)
        resp = sync_view.handle_no_permission()
        self.assertIsInstance(resp.login_next, str)
        self.assertTrue(resp.login_next.startswith("/cluster-detail/"))

        sync_view.request = types.SimpleNamespace(user=normal)
        with self.assertRaises(_PermissionDenied):
            sync_view.handle_no_permission()

    def test_backend_sync_cluster_requires_admin_and_uses_post(self):
        mod, cluster_obj, _, c2_mod, _, _, _, _ = self._load_clusters()
        self.assertTrue(
            issubclass(mod.BackendSyncCluster, _StubClusterAdminRequiredMixin)
        )
        admin = _StubUser("admin", is_authenticated=True, admin_role=True)
        req = types.SimpleNamespace(user=admin)
        resp = mod.BackendSyncCluster().post(req, pk=42)
        self.assertEqual(cluster_obj.status, "i")
        cluster_obj.save.assert_called_once()
        c2_mod.send_command.assert_called_once()
        self.assertEqual(c2_mod.send_command.call_args.args[:2], (42, "SYNC"))
        self.assertEqual(
            c2_mod.send_command.call_args.kwargs.get("callback_name"),
            "cluster_sync",
        )
        self.assertNotIn("on_response", c2_mod.send_command.call_args.kwargs)
        self.assertIn("cluster-detail", resp.url)

    def test_backend_sync_cluster_raises_404_when_cluster_inaccessible(self):
        mod, _, _, c2_mod, _, _, _, _ = self._load_clusters(cluster_items=[])
        admin = _StubUser("admin", is_authenticated=True, admin_role=True)
        req = types.SimpleNamespace(user=admin)
        with self.assertRaises(_Http404):
            mod.BackendSyncCluster().post(req, pk=42)
        c2_mod.send_command.assert_not_called()

    def test_cluster_create_view_redirects_when_no_credentials(self):
        mod, _, saved_clusters, _, messages_mod, _, async_base, cred_filters = (
            self._load_clusters(cred_items=[])
        )
        admin = _StubUser("admin", is_authenticated=True, admin_role=True)
        view = mod.ClusterCreateView()
        view.request = types.SimpleNamespace(user=admin)
        resp = view.post(view.request)

        self.assertEqual(cred_filters, [{"owner": admin}])
        self.assertEqual(saved_clusters, [])
        async_base.start_background_task.assert_not_called()
        messages_mod.error.assert_called_once()
        self.assertEqual(resp.redirect_name, "credentials")

    def test_cluster_create_view_posts_and_starts_background_task(self):
        cred = types.SimpleNamespace(detail='{"project_id": "p"}')
        mod, _, saved_clusters, _, _, _, async_base, cred_filters = (
            self._load_clusters(cred_items=[cred])
        )
        admin = _StubUser("admin", is_authenticated=True, admin_role=True)
        view = mod.ClusterCreateView()
        view.request = types.SimpleNamespace(user=admin)
        resp = view.post(view.request)

        self.assertEqual(cred_filters, [{"owner": admin}])
        self.assertEqual(len(saved_clusters), 1)
        self.assertEqual(resp.redirect_name, "cluster-update")
        self.assertEqual(resp.redirect_kwargs, {"pk": 99})
        async_base.start_background_task.assert_called_once()
        args = async_base.start_background_task.call_args.args
        self.assertEqual(len(args), 5)
        self.assertEqual(args[0], admin)
        self.assertEqual(args[1], "Create Cluster")
        self.assertIsInstance(args[2].__self__, mod.BackendCreateCluster)
        self.assertIs(args[2].__func__, mod.BackendCreateCluster.cmd)
        self.assertEqual(args[3], saved_clusters[0])
        self.assertEqual(args[4], cred.detail)

    def test_cluster_update_view_redirects_to_detail(self):
        mod, cluster_obj, *_ = self._load_clusters()
        view = mod.ClusterUpdateView()
        view.object = cluster_obj
        self.assertIn("cluster-detail", view.get_success_url())
        self.assertNotIn("backend-", view.get_success_url())

    def test_cluster_update_form_valid_starts_background_task_by_state(self):
        mod, _, _, _, _, _, async_base, _ = self._load_clusters()
        admin = _StubUser("admin", is_authenticated=True, admin_role=True)
        mod.cloud_info.get_machine_types = mock.MagicMock(
            return_value={"n2-standard-4": {"memory": 16384}}
        )
        mod.cloud_info.get_disk_types = mock.MagicMock(
            return_value=[
                {"name": "pd-standard", "minSizeGB": 10, "maxSizeGB": 65536}
            ]
        )
        mod.cloud_info.get_subnet_egress_info = mock.MagicMock(
            return_value={
                "found": True,
                "private_google_access": True,
                "cloud_nat": False,
            }
        )
        mod.transaction.atomic = mock.MagicMock(
            return_value=mock.MagicMock(
                __enter__=lambda s: None, __exit__=lambda s, *a: False
            )
        )
        mod.MountPoint.objects = types.SimpleNamespace(filter=lambda **kw: [])
        mod.ClusterPartition.objects = types.SimpleNamespace(
            filter=lambda **kw: []
        )

        def _make_cluster(cloud_state):
            return types.SimpleNamespace(
                pk=77,
                name="demo",
                status="r",
                cloud_state=cloud_state,
                cloud_zone="us-central1-a",
                cloud_region="us-central1",
                spackdir="/opt/cluster/spack",
                controller_instance_type="n2-standard-4",
                login_node_instance_type="n2-standard-4",
                controller_disk_type="pd-standard",
                controller_disk_size=100,
                login_node_disk_type="pd-standard",
                login_node_disk_size=100,
                subnet=types.SimpleNamespace(
                    cloud_region="us-central1", cloud_id="sub-1"
                ),
                cloud_credential=types.SimpleNamespace(detail='{"k":"v"}'),
                mount_points=types.SimpleNamespace(exclude=lambda **kw: []),
            )

        for cloud_state, expected_title, expected_cls, expect_creds in (
            (
                "m",
                "Live Reconfigure the Cluster",
                mod.BackendReconfigureCluster,
                False,
            ),
            ("nm", "Start Cluster", mod.BackendStartCluster, True),
            ("xm", None, None, False),
        ):
            with self.subTest(cloud_state=cloud_state):
                async_base.start_background_task.reset_mock()
                obj = _make_cluster(cloud_state)
                view = mod.ClusterUpdateView()
                view.request = types.SimpleNamespace(user=admin)
                view.object = obj
                mp_formset = types.SimpleNamespace(
                    is_valid=lambda: True,
                    save=lambda: [],
                    forms=[
                        types.SimpleNamespace(
                            cleaned_data={"mount_path": "/opt/cluster"},
                            instance=None,
                        )
                    ],
                )
                part_formset = types.SimpleNamespace(
                    is_valid=lambda: True,
                    forms=[],
                    save=lambda: [],
                )
                reg_formset = types.SimpleNamespace(
                    is_valid=lambda: True, forms=[]
                )
                view.get_context_data = lambda: {
                    "mountpoints_formset": mp_formset,
                    "cluster_partitions_formset": part_formset,
                    "container_registry_formset": reg_formset,
                }
                form = types.SimpleNamespace(
                    instance=types.SimpleNamespace(use_containers=False),
                    save=lambda: obj,
                    add_error=mock.MagicMock(),
                )
                resp = view.form_valid(form)
                self.assertIn("cluster-detail", resp.url)
                if expected_title is None:
                    async_base.start_background_task.assert_not_called()
                else:
                    async_base.start_background_task.assert_called_once()
                    args = async_base.start_background_task.call_args.args
                    self.assertEqual(len(args), 5 if expect_creds else 4)
                    self.assertEqual(args[0], admin)
                    self.assertEqual(args[1], expected_title)
                    self.assertIsInstance(args[2].__self__, expected_cls)
                    self.assertIs(args[2].__func__, expected_cls.cmd)
                    self.assertIs(args[3], obj)
                    if expect_creds:
                        self.assertEqual(args[4], obj.cloud_credential.detail)


class FilesystemBackendLifecycleTests(unittest.TestCase):
    """Verify POST-only filesystem backend views and filestore form flows."""

    def _load_filesystem_views(self):
        perms = _load_permissions()
        fs_obj = types.SimpleNamespace(
            pk=11,
            cloud_zone="us-central1-a",
            status="nm",
            cloud_state="nm",
            exports=types.SimpleNamespace(
                first=lambda: types.SimpleNamespace(
                    export_name="/old", save=mock.MagicMock()
                )
            ),
            save=mock.MagicMock(),
        )

        class _FakeBackendAsyncView(_StubView):
            start_background_task = staticmethod(mock.MagicMock())

            def __init__(self):
                self.created_tasks = []

            async def test_user_is_cluster_admin(self, user):
                if not perms.is_cluster_admin(user):
                    raise _PermissionDenied()

            async def test_user_is_superuser(self, user):
                if not (
                    getattr(user, "is_authenticated", False)
                    and bool(getattr(user, "is_superuser", False))
                ):
                    raise _PermissionDenied()

            async def create_task(self, title, *args):
                self.created_tasks.append((title, args))
                return types.SimpleNamespace(id=1)

        generic_mod = _module(
            "django.views.generic",
            ListView=_StubView,
            DetailView=_StubView,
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

        pkg = "ofe_fs_lifecycle_test"
        stubs = {
            "asgiref": _package("asgiref"),
            "asgiref.sync": _module(
                "asgiref.sync", sync_to_async=_sync_to_async
            ),
            "django": _package("django"),
            "django.shortcuts": _module(
                "django.shortcuts", get_object_or_404=lambda *a, **kw: fs_obj
            ),
            "django.contrib": _package(
                "django.contrib",
                messages=_module(
                    "django.contrib.messages",
                    error=mock.MagicMock(),
                    success=mock.MagicMock(),
                ),
            ),
            "django.contrib.auth": _package("django.contrib.auth"),
            "django.contrib.auth.views": _module(
                "django.contrib.auth.views",
                redirect_to_login=lambda target: types.SimpleNamespace(
                    login_next=target
                ),
            ),
            "django.http": _module(
                "django.http",
                HttpResponseRedirect=lambda url: types.SimpleNamespace(
                    url=url
                ),
                Http404=_Http404,
            ),
            "django.urls": _module(
                "django.urls", reverse=lambda name, **kw: f"/{name}/{kw}"
            ),
            "django.views": _package("django.views", generic=generic_mod),
            "django.views.generic": generic_mod,
            "django.views.generic.edit": generic_edit_mod,
            pkg: _package(pkg),
            f"{pkg}.models": _module(
                f"{pkg}.models",
                Credential=type("Credential", (), {}),
                Filesystem=types.SimpleNamespace(
                    objects=types.SimpleNamespace(get=lambda pk=None: fs_obj)
                ),
                FilesystemImpl=types.SimpleNamespace(
                    BUILT_IN=0, IMPORTED=1, GCPFILESTORE=2
                ),
                FILESYSTEM_IMPL_INFO={},
                MountPoint=type("MountPoint", (), {}),
                FilesystemExport=lambda filesystem, export_name: types.SimpleNamespace(
                    filesystem=filesystem,
                    export_name=export_name,
                    save=mock.MagicMock(),
                ),
                GCPFilestoreFilesystem=type("GCPFilestoreFilesystem", (), {}),
            ),
            f"{pkg}.cluster_manager": _package(
                f"{pkg}.cluster_manager",
                filesystem=_module(f"{pkg}.cluster_manager.filesystem"),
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
            f"{pkg}.views": _package(f"{pkg}.views"),
            f"{pkg}.views.asyncview": _module(
                f"{pkg}.views.asyncview",
                BackendAsyncView=_FakeBackendAsyncView,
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
        return fs_mod, filestore_mod, fs_obj, _FakeBackendAsyncView

    def test_filesystem_backend_views_are_post_only(self):
        fs_mod, *_ = self._load_filesystem_views()
        for cls_name in (
            "BackendCreateFilesystem",
            "BackendUpdateFilesystem",
            "BackendStartFilesystem",
            "BackendDestroyFilesystem",
        ):
            cls = getattr(fs_mod, cls_name)
            self.assertTrue(
                callable(getattr(cls, "post", None)),
                f"{cls_name} must define post()",
            )
            self.assertIsNone(
                getattr(cls, "get", None),
                f"{cls_name} must not define get()",
            )

    def test_filesystem_backend_views_require_auth_and_superuser(self):
        fs_mod, *_ = self._load_filesystem_views()
        anon = _StubUser("anon", is_authenticated=False)
        normal = _StubUser("normal", is_authenticated=True, admin_role=False)
        admin = _StubUser(
            "admin", is_authenticated=True, admin_role=True, is_superuser=False
        )
        superuser = _StubUser(
            "superuser", is_authenticated=True, is_superuser=True
        )

        cases = [
            (fs_mod.BackendCreateFilesystem, "Create Filestore", "/fs-detail/"),
            (
                fs_mod.BackendUpdateFilesystem,
                "Update Filestore TF Vars",
                "/fs-detail/",
            ),
            (fs_mod.BackendStartFilesystem, "Start Filestore", "/fs-detail/"),
            (
                fs_mod.BackendDestroyFilesystem,
                "Destroy Filesystem",
                "/fs-destroy/",
            ),
        ]
        for cls, expected_title, expected_login in cases:
            with self.subTest(view=cls.__name__):
                view = cls()
                anon_req = types.SimpleNamespace(
                    user=anon, get_full_path=lambda: "/backend/fs"
                )
                resp = asyncio.run(view.post(anon_req, pk=11))
                self.assertIsInstance(resp.login_next, str)
                self.assertTrue(resp.login_next.startswith(expected_login))
                self.assertNotIn("backend-", resp.login_next)
                self.assertEqual(view.created_tasks, [])

                for denied_user in (normal, admin):
                    denied_req = types.SimpleNamespace(
                        user=denied_user, get_full_path=lambda: "/backend/fs"
                    )
                    with self.assertRaises(_PermissionDenied):
                        asyncio.run(view.post(denied_req, pk=11))
                    self.assertEqual(view.created_tasks, [])

                super_req = types.SimpleNamespace(
                    user=superuser, get_full_path=lambda: "/backend/fs"
                )
                resp = asyncio.run(view.post(super_req, pk=11))
                self.assertIn("fs-detail", resp.url)
                self.assertEqual(len(view.created_tasks), 1)
                self.assertEqual(view.created_tasks[0][0], expected_title)

    def test_filestore_create_and_update_start_background_task_and_redirect_to_detail(
        self,
    ):
        fs_mod, filestore_mod, fs_obj, async_base = (
            self._load_filesystem_views()
        )
        admin = _StubUser("admin", is_authenticated=True, is_superuser=True)
        form = types.SimpleNamespace(
            cleaned_data={"share_name": "/data"},
            save=lambda commit=True: fs_obj,
        )

        create_view = filestore_mod.GCPFilestoreFilesystemCreateView()
        create_view.request = types.SimpleNamespace(user=admin)
        resp = create_view.form_valid(form)
        self.assertIn("fs-detail", resp.url)
        self.assertNotIn("backend-", resp.url)
        create_args = async_base.start_background_task.call_args.args
        self.assertEqual(len(create_args), 4)
        self.assertEqual(create_args[:2], (admin, "Create Filestore"))
        self.assertIsInstance(
            create_args[2].__self__, fs_mod.BackendCreateFilesystem
        )
        self.assertIs(create_args[2].__func__, fs_mod.BackendCreateFilesystem.cmd)
        self.assertIs(create_args[3], fs_obj)

        async_base.start_background_task.reset_mock()
        update_view = filestore_mod.GCPFilestoreFilesystemUpdateView()
        update_view.request = types.SimpleNamespace(user=admin)
        resp = update_view.form_valid(form)
        self.assertIn("fs-detail", resp.url)
        self.assertNotIn("backend-", resp.url)
        update_args = async_base.start_background_task.call_args.args
        self.assertEqual(len(update_args), 4)
        self.assertEqual(update_args[:2], (admin, "Update Filestore TF Vars"))
        self.assertIsInstance(
            update_args[2].__self__, fs_mod.BackendUpdateFilesystem
        )
        self.assertIs(update_args[2].__func__, fs_mod.BackendUpdateFilesystem.cmd)
        self.assertIs(update_args[3], fs_obj)


class BackendActionTemplateTests(unittest.TestCase):
    """Verify updated templates invoke lifecycle backend URLs via POST forms."""

    def test_templates_use_post_forms_with_token_for_lifecycle_actions(self):
        checks = [
            (
                TEMPLATES_DIR / "cluster" / "detail.html",
                [
                    "backend-start-cluster",
                    "backend-sync-cluster",
                    "backend-destroy-cluster",
                ],
            ),
            (
                TEMPLATES_DIR / "cluster" / "list.html",
                [
                    "backend-start-cluster",
                    "backend-sync-cluster",
                    "cluster-create",
                ],
            ),
            (
                TEMPLATES_DIR / "cluster" / "log.html",
                ["backend-sync-cluster"],
            ),
            (
                TEMPLATES_DIR / "credential" / "list.html",
                ["cluster-create"],
            ),
            (
                TEMPLATES_DIR / "filesystem" / "filestore_detail.html",
                ["backend-filesystem-start"],
            ),
            (
                TEMPLATES_DIR / "vpc" / "list.html",
                ["backend-start-vpc"],
            ),
            (
                TEMPLATES_DIR / "vpc" / "detail.html",
                ["backend-start-vpc"],
            ),
            (
                TEMPLATES_DIR / "workbench" / "list.html",
                ["backend-start-workbench"],
            ),
            (
                TEMPLATES_DIR / "workbench" / "detail.html",
                ["backend-start-workbench"],
            ),
            (
                TEMPLATES_DIR / "application" / "list.html",
                ["backend-spack-install"],
            ),
            (
                TEMPLATES_DIR / "application" / "detail.html",
                ["backend-custom-app-install"],
            ),
            (
                TEMPLATES_DIR / "application" / "spack_detail.html",
                ["backend-spack-install"],
            ),
        ]
        for path, url_names in checks:
            html = path.read_text(encoding="utf-8")
            for url_name in url_names:
                with self.subTest(template=str(path), url_name=url_name):
                    self.assertNotRegex(
                        html,
                        re.compile(
                            rf'<a\b[^>]*href=[\'"]{{%\s*url\s+[\'"]{re.escape(url_name)}[\'"]',
                            re.IGNORECASE,
                        ),
                        f"{path.name} must not link to {url_name} with <a>",
                    )
                    self.assertRegex(
                        html,
                        re.compile(
                            rf'<form\b[^>]*method=[\'"]post[\'"][^>]*action=[\'"]{{%\s*url\s+[\'"]{re.escape(url_name)}[\'"][^>]*>(?:(?!</form>)[\s\S])*?{{%\s*csrf_token\s*%}}',
                            re.IGNORECASE,
                        ),
                        f"{path.name} must submit {url_name} via POST form",
                    )

    def test_no_template_links_to_post_only_lifecycle_urls(self):
        post_only_urls = (
            "cluster-create",
            "backend-create-cluster",
            "backend-reconfigure-cluster",
            "backend-start-cluster",
            "backend-destroy-cluster",
            "backend-sync-cluster",
            "backend-filesystem-create-files",
            "backend-filesystem-update-files",
            "backend-filesystem-start",
            "backend-filesystem-destroy",
            "backend-create-vpc",
            "backend-start-vpc",
            "backend-destroy-vpc",
            "backend-create-workbench",
            "backend-start-workbench",
            "backend-destroy-workbench",
            "backend-update-workbench",
            "backend-create-image",
            "backend-user-gcp-auth",
            "backend-spack-install",
            "backend-custom-app-install",
        )
        pattern = re.compile(
            rf'<a\b[^>]*href=[\'"]{{%\s*url\s+[\'"](?:{"|".join(re.escape(u) for u in post_only_urls)})[\'"]',
            re.IGNORECASE,
        )
        for path in sorted(TEMPLATES_DIR.rglob("*.html")):
            html = path.read_text(encoding="utf-8")
            with self.subTest(template=str(path.relative_to(TEMPLATES_DIR))):
                self.assertNotRegex(html, pattern)
        container_detail = (
            TEMPLATES_DIR / "application" / "container_detail.html"
        ).read_text(encoding="utf-8")
        self.assertNotIn("backend-container-install", container_detail)

    def test_no_uncalled_get_full_path_in_views(self):
        uncalled = re.compile(r"redirect_to_login\(\s*request\.get_full_path\s*\)")
        for path in sorted(VIEWS_DIR.glob("*.py")):
            src = path.read_text(encoding="utf-8")
            with self.subTest(view_file=path.name):
                self.assertNotRegex(src, uncalled)


class RemainingBackendPostViewTests(unittest.TestCase):
    """Verify VPC, workbench, image, application, job, and auth views are POST-only."""

    def _make_async_base(self, perms):
        class _FakeBackendAsyncView(_StubView):
            start_background_task = mock.MagicMock()

            def __init__(self):
                self.created_tasks = []

            async def test_user_is_cluster_admin(self, user):
                if not perms.is_cluster_admin(user):
                    raise _PermissionDenied()

            async def test_user_is_superuser(self, user):
                if not (
                    getattr(user, "is_authenticated", False)
                    and bool(getattr(user, "is_superuser", False))
                ):
                    raise _PermissionDenied()

            async def create_task(self, title, *args):
                self.created_tasks.append((title, args))
                return types.SimpleNamespace(id=1)

        return _FakeBackendAsyncView

    def test_vpc_backend_views_post_only_superuser_and_create_starts_task(self):
        perms = _load_permissions()
        async_base = self._make_async_base(perms)
        vpc_obj = types.SimpleNamespace(
            pk=4, id=4, name="vpc-1", cloud_state="nm", in_use=lambda: False, save=mock.MagicMock()
        )
        generic_mod = _module("django.views.generic", DetailView=_StubView, TemplateView=_StubView, ListView=_StubView, View=_StubView)
        generic_edit_mod = _module("django.views.generic.edit", CreateView=_StubFormView, UpdateView=_StubFormView, DeleteView=_StubFormView)
        pkg = "ofe_vpc_lifecycle_test"
        stubs = {
            "asgiref": _package("asgiref"),
            "asgiref.sync": _module("asgiref.sync", sync_to_async=_sync_to_async),
            "rest_framework": _package("rest_framework", viewsets=_module("rest_framework.viewsets", ReadOnlyModelViewSet=_StubView)),
            "rest_framework.permissions": _module("rest_framework.permissions", IsAuthenticated=object),
            "django": _package("django"),
            "django.shortcuts": _module("django.shortcuts", redirect=mock.MagicMock(), get_object_or_404=lambda *a, **kw: vpc_obj),
            "django.contrib": _package("django.contrib", messages=_module("django.contrib.messages", add_message=mock.MagicMock(), success=mock.MagicMock())),
            "django.contrib.auth": _package("django.contrib.auth"),
            "django.contrib.auth.views": _module("django.contrib.auth.views", redirect_to_login=lambda target: types.SimpleNamespace(login_next=target)),
            "django.http": _module("django.http", HttpResponseRedirect=lambda url: types.SimpleNamespace(url=url)),
            "django.urls": _module("django.urls", reverse=lambda name, **kw: f"/{name}/{kw}", reverse_lazy=lambda name, **kw: f"/{name}/{kw}"),
            "django.forms": _module("django.forms", inlineformset_factory=mock.MagicMock()),
            "django.views": _package("django.views", generic=generic_mod),
            "django.views.generic": generic_mod,
            "django.views.generic.edit": generic_edit_mod,
            pkg: _package(pkg),
            f"{pkg}.models": _module(
                f"{pkg}.models",
                Credential=object,
                VirtualNetwork=types.SimpleNamespace(
                    objects=types.SimpleNamespace(
                        get=lambda pk=None: vpc_obj, all=lambda: []
                    )
                ),
                VirtualSubnet=types.SimpleNamespace(
                    objects=types.SimpleNamespace(all=lambda: [])
                ),
                Cluster=object,
                Workbench=object,
                Filesystem=object,
            ),
            f"{pkg}.forms": _module(f"{pkg}.forms", VPCForm=object, VPCImportForm=object, VirtualSubnetForm=object),
            f"{pkg}.cluster_manager": _package(f"{pkg}.cluster_manager", cloud_info=_module("cloud_info")),
            f"{pkg}.cluster_manager.vpc": _module(f"{pkg}.cluster_manager.vpc", create_subnet=mock.MagicMock(), delete_subnet=mock.MagicMock(), create_vpc=mock.MagicMock(), start_vpc=mock.MagicMock(), destroy_vpc=mock.MagicMock()),
            f"{pkg}.views": _package(f"{pkg}.views"),
            f"{pkg}.views.asyncview": _module(f"{pkg}.views.asyncview", BackendAsyncView=async_base),
            f"{pkg}.serializers": _module(f"{pkg}.serializers", VirtualNetworkSerializer=object, VirtualSubnetSerializer=object),
            f"{pkg}.permissions": _module(f"{pkg}.permissions", ClusterAdminPermission=object, SuperUserRequiredMixin=_StubSuperUserRequiredMixin),
        }
        mod = _load_file(f"{pkg}.views.vpc", VIEWS_DIR / "vpc.py", stubs)
        anon = _StubUser("anon", is_authenticated=False)
        admin = _StubUser("admin", is_authenticated=True, admin_role=True, is_superuser=False)
        superuser = _StubUser("super", is_authenticated=True, is_superuser=True)

        for cls, expected_login, expected_title in (
            (mod.BackendCreateVPC, "/vpc-detail/", "Create VPC"),
            (mod.BackendStartVPC, "/vpc-detail/", "Start VPC"),
            (mod.BackendDestroyVPC, "/vpc-destroy/", "Destroy VPC"),
        ):
            self.assertIsNone(getattr(cls, "get", None))
            view = cls()
            vpc_obj.save.reset_mock()
            resp = asyncio.run(view.post(types.SimpleNamespace(user=anon), pk=4))
            self.assertTrue(resp.login_next.startswith(expected_login))
            with self.assertRaises(_PermissionDenied):
                asyncio.run(view.post(types.SimpleNamespace(user=admin), pk=4))
            self.assertEqual(view.created_tasks, [])
            vpc_obj.save.assert_not_called()
            resp_ok = asyncio.run(view.post(types.SimpleNamespace(user=superuser), pk=4))
            self.assertIn("vpc-detail", resp_ok.url)
            self.assertEqual(len(view.created_tasks), 1)
            self.assertEqual(view.created_tasks[0][0], expected_title)

        create_view = mod.VPCCreateView2()
        create_view.request = types.SimpleNamespace(user=superuser)
        form = types.SimpleNamespace(save=lambda commit=True: vpc_obj, save_m2m=mock.MagicMock())
        resp = create_view.form_valid(form)
        self.assertIn("vpc-detail", resp.url)
        self.assertNotIn("backend-", resp.url)
        async_base.start_background_task.assert_called_once()
        vpc_args = async_base.start_background_task.call_args.args
        self.assertEqual(vpc_args[:2], (superuser, "Create VPC"))
        self.assertIsInstance(vpc_args[2].__self__, mod.BackendCreateVPC)
        self.assertIs(vpc_args[2].__func__, mod.BackendCreateVPC.cmd)
        self.assertIs(vpc_args[3], vpc_obj)

    def test_workbench_and_image_backend_views_post_only_and_forms_start_tasks(self):
        perms = _load_permissions()
        async_base = self._make_async_base(perms)
        wb_obj = types.SimpleNamespace(
            pk=5,
            id=5,
            name="wb-1",
            subnet=types.SimpleNamespace(cloud_region="us-central1", vpc=object()),
            cloud_credential=types.SimpleNamespace(detail="{}"),
            attached_cluster=None,
            save=mock.MagicMock(),
        )
        generic_mod = _module(
            "django.views.generic",
            DetailView=_StubView,
            ListView=_StubView,
            CreateView=_StubFormView,
            View=_StubView,
        )
        generic_edit_mod = _module("django.views.generic.edit", CreateView=_StubFormView, UpdateView=_StubFormView, DeleteView=_StubFormView)
        pkg = "ofe_wb_lifecycle_test"
        tx_ctx = mock.MagicMock()
        tx_ctx.__enter__.return_value = None
        tx_ctx.__exit__.return_value = False
        stubs = {
            "asgiref": _package("asgiref"),
            "asgiref.sync": _module("asgiref.sync", sync_to_async=_sync_to_async),
            "django": _package("django"),
            "django.shortcuts": _module("django.shortcuts", get_object_or_404=lambda *a, **kw: wb_obj),
            "django.contrib": _package("django.contrib", messages=_module("django.contrib.messages", success=mock.MagicMock())),
            "django.contrib.auth": _package("django.contrib.auth"),
            "django.contrib.auth.mixins": _module("django.contrib.auth.mixins", LoginRequiredMixin=_StubLoginRequiredMixin),
            "django.contrib.auth.views": _module("django.contrib.auth.views", redirect_to_login=lambda target: types.SimpleNamespace(login_next=target)),
            "django.http": _module("django.http", HttpResponseRedirect=lambda url: types.SimpleNamespace(url=url)),
            "django.urls": _module("django.urls", reverse=lambda name, **kw: f"/{name}/{kw}"),
            "django.views": _package("django.views", generic=generic_mod),
            "django.views.generic": generic_mod,
            "django.views.generic.edit": generic_edit_mod,
            "django.db": _package("django.db", transaction=types.SimpleNamespace(atomic=lambda: tx_ctx)),
            "django.db.models": _module("django.db.models", Q=object),
            "django.forms": _module("django.forms", inlineformset_factory=mock.MagicMock()),
            pkg: _package(pkg),
            f"{pkg}.models": _module(
                f"{pkg}.models",
                Cluster=object,
                Credential=object,
                Workbench=types.SimpleNamespace(objects=types.SimpleNamespace(get=lambda pk=None: wb_obj)),
                VirtualSubnet=object,
                MountPoint=object,
                WorkbenchMountPoint=object,
                Filesystem=object,
                FilesystemExport=object,
                FilesystemImpl=types.SimpleNamespace(BUILT_IN=0),
            ),
            f"{pkg}.forms": _module(f"{pkg}.forms", WorkbenchForm=object, WorkbenchMountPointForm=object),
            f"{pkg}.permissions": _module(f"{pkg}.permissions", ClusterAdminRequiredMixin=_StubClusterAdminRequiredMixin, is_cluster_admin=perms.is_cluster_admin),
            f"{pkg}.cluster_manager": _package(f"{pkg}.cluster_manager", cloud_info=_module("cloud_info")),
            f"{pkg}.cluster_manager.workbenchinfo": _module(f"{pkg}.cluster_manager.workbenchinfo", WorkbenchInfo=mock.MagicMock()),
            f"{pkg}.views": _package(f"{pkg}.views"),
            f"{pkg}.views.asyncview": _module(f"{pkg}.views.asyncview", BackendAsyncView=async_base),
        }
        wb_mod = _load_file(f"{pkg}.views.workbench", VIEWS_DIR / "workbench.py", stubs)
        anon = _StubUser("anon", is_authenticated=False)
        normal = _StubUser("normal", is_authenticated=True, admin_role=False)
        admin = _StubUser("admin", is_authenticated=True, admin_role=True)

        for cls, expected_login, expected_title, expected_redirect in (
            (wb_mod.BackendCreateWorkbench, "/workbench-update/", "Create Workbench", "workbench-update"),
            (wb_mod.BackendStartWorkbench, "/workbench-detail/", "Start Workbench", "workbench-detail"),
            (wb_mod.BackendUpdateWorkbench, "/workbench-detail/", "Update Workbench", "workbench-detail"),
            (wb_mod.BackendDestroyWorkbench, "/workbench-destroy/", "Destroy workbench", "workbench-detail"),
        ):
            self.assertIsNone(getattr(cls, "get", None))
            view = cls()
            wb_obj.save.reset_mock()
            resp = asyncio.run(view.post(types.SimpleNamespace(user=anon), pk=5))
            self.assertTrue(resp.login_next.startswith(expected_login))
            with self.assertRaises(_PermissionDenied):
                asyncio.run(view.post(types.SimpleNamespace(user=normal), pk=5))
            self.assertEqual(view.created_tasks, [])
            wb_obj.save.assert_not_called()
            resp_ok = asyncio.run(view.post(types.SimpleNamespace(user=admin), pk=5))
            self.assertIn(expected_redirect, resp_ok.url)
            self.assertEqual(len(view.created_tasks), 1)
            self.assertEqual(view.created_tasks[0][0], expected_title)

        # WorkbenchCreateView2.form_valid starts background task with exact args
        async_base.start_background_task.reset_mock()
        wb_create = wb_mod.WorkbenchCreateView2()
        wb_create.request = types.SimpleNamespace(user=admin)
        wb_form = types.SimpleNamespace(
            save=lambda commit=True: wb_obj, save_m2m=mock.MagicMock()
        )
        resp_create = wb_create.form_valid(wb_form)
        self.assertIn("workbench-update", resp_create.url)
        self.assertNotIn("backend-", resp_create.url)
        wbc_args = async_base.start_background_task.call_args.args
        self.assertEqual(wbc_args[:2], (admin, "Create Workbench"))
        self.assertIsInstance(wbc_args[2].__self__, wb_mod.BackendCreateWorkbench)
        self.assertIs(wbc_args[2].__func__, wb_mod.BackendCreateWorkbench.cmd)
        self.assertIs(wbc_args[3], wb_obj)
        self.assertEqual(wbc_args[4], wb_obj.cloud_credential.detail)

        # WorkbenchUpdate.form_valid saves once and starts background task without double-save
        async_base.start_background_task.reset_mock()
        upd = wb_mod.WorkbenchUpdate()
        upd.request = types.SimpleNamespace(user=admin)
        formset_mock = mock.MagicMock()
        formset_mock.__iter__.return_value = iter([])
        upd.get_context_data = lambda: {"mountpoints_formset": formset_mock}
        save_mock = mock.MagicMock(return_value=wb_obj)
        form = types.SimpleNamespace(save=save_mock, add_error=mock.MagicMock())
        resp = upd.form_valid(form)
        self.assertIn("workbench-detail", resp.url)
        self.assertNotIn("backend-", resp.url)
        save_mock.assert_called_once()
        async_base.start_background_task.assert_called_once()
        wbu_args = async_base.start_background_task.call_args.args
        self.assertEqual(wbu_args[:2], (admin, "Update Workbench"))
        self.assertIsInstance(wbu_args[2].__self__, wb_mod.BackendUpdateWorkbench)
        self.assertIs(wbu_args[2].__func__, wb_mod.BackendUpdateWorkbench.cmd)
        self.assertIs(wbu_args[3], wb_obj)

        # Images: BackendCreateImage is POST-only and ImageCreateView starts task
        img_obj = types.SimpleNamespace(pk=8, cloud_credential=object())
        async_base.start_background_task.reset_mock()
        img_pkg = "ofe_img_lifecycle_test"
        img_stubs = {
            "asgiref": _package("asgiref"),
            "asgiref.sync": _module("asgiref.sync", sync_to_async=_sync_to_async),
            "django": _package("django"),
            "django.shortcuts": _module("django.shortcuts", get_object_or_404=lambda *a, **kw: img_obj),
            "django.contrib": _package("django.contrib", messages=_module("django.contrib.messages", success=mock.MagicMock())),
            "django.contrib.auth": _package("django.contrib.auth"),
            "django.contrib.auth.mixins": _module("django.contrib.auth.mixins", LoginRequiredMixin=_StubLoginRequiredMixin),
            "django.contrib.auth.views": _module("django.contrib.auth.views", redirect_to_login=lambda target: types.SimpleNamespace(login_next=target)),
            "django.core": _package("django.core"),
            "django.core.exceptions": _module("django.core.exceptions", PermissionDenied=_PermissionDenied),
            "django.conf": _module("django.conf", settings=types.SimpleNamespace(MEDIA_ROOT="/tmp")),
            "django.http": _module("django.http", HttpResponseRedirect=lambda url: types.SimpleNamespace(url=url), JsonResponse=dict),
            "django.urls": _module("django.urls", reverse=lambda name, **kw: f"/{name}/{kw}", reverse_lazy=lambda name: f"/{name}"),
            "django.views": _package("django.views", generic=generic_mod),
            "django.views.generic": generic_mod,
            "django.views.generic.edit": generic_edit_mod,
            img_pkg: _package(img_pkg),
            f"{img_pkg}.models": _module(f"{img_pkg}.models", StartupScript=object, Image=types.SimpleNamespace(objects=types.SimpleNamespace(get=lambda pk=None: img_obj)), Credential=object),
            f"{img_pkg}.forms": _module(f"{img_pkg}.forms", StartupScriptForm=object, ImageForm=object, ImageImportForm=object),
            f"{img_pkg}.permissions": _module(f"{img_pkg}.permissions", ClusterAdminRequiredMixin=_StubClusterAdminRequiredMixin, SuperUserRequiredMixin=_StubSuperUserRequiredMixin, is_cluster_admin=perms.is_cluster_admin),
            f"{img_pkg}.cluster_manager": _package(f"{img_pkg}.cluster_manager"),
            f"{img_pkg}.cluster_manager.image": _module(f"{img_pkg}.cluster_manager.image", ImageBackend=mock.MagicMock()),
            f"{img_pkg}.cluster_manager.cloud_info": _module(f"{img_pkg}.cluster_manager.cloud_info", get_region_zone_info=mock.MagicMock()),
            f"{img_pkg}.cluster_manager.image_import": _module(f"{img_pkg}.cluster_manager.image_import", list_project_images=lambda c: []),
            f"{img_pkg}.views": _package(f"{img_pkg}.views"),
            f"{img_pkg}.views.asyncview": _module(f"{img_pkg}.views.asyncview", BackendAsyncView=async_base),
        }
        img_mod = _load_file(f"{img_pkg}.views.images", VIEWS_DIR / "images.py", img_stubs)
        self.assertIsNone(getattr(img_mod.BackendCreateImage, "get", None))
        b_img = img_mod.BackendCreateImage()
        resp_anon = asyncio.run(b_img.post(types.SimpleNamespace(user=anon), pk=8))
        self.assertEqual(resp_anon.login_next, "/images/{}")
        with self.assertRaises(_PermissionDenied):
            asyncio.run(b_img.post(types.SimpleNamespace(user=normal), pk=8))
        resp_admin = asyncio.run(b_img.post(types.SimpleNamespace(user=admin), pk=8))
        self.assertEqual(resp_admin.url, "/images/{}")
        self.assertEqual(len(b_img.created_tasks), 1)
        self.assertEqual(b_img.created_tasks[0][0], "Create Image")
        ic = img_mod.ImageCreateView()
        ic.request = types.SimpleNamespace(user=admin)
        img_form = types.SimpleNamespace(instance=img_obj, save=lambda: img_obj)
        resp_ic = ic.form_valid(img_form)
        self.assertEqual(resp_ic.url, "/images/{}")
        async_base.start_background_task.assert_called_once()
        img_args = async_base.start_background_task.call_args.args
        self.assertEqual(img_args[:2], (admin, "Create Image"))
        self.assertIsInstance(img_args[2].__self__, img_mod.BackendCreateImage)
        self.assertIs(img_args[2].__func__, img_mod.BackendCreateImage.cmd)
        self.assertIs(img_args[3], img_obj)

    def test_application_and_job_backend_views_post_only_and_form_dispatch(self):
        perms = _load_permissions()
        c2_mod = _module("c2", send_command=mock.MagicMock())
        generic_mod = _module(
            "django.views.generic",
            ListView=_StubView,
            DetailView=_StubView,
            CreateView=_StubFormView,
            UpdateView=_StubFormView,
            DeleteView=_StubFormView,
            View=_StubView,
        )
        custom_app = types.SimpleNamespace(
            id=10,
            pk=10,
            name="custom-app",
            status="n",
            cluster=types.SimpleNamespace(id=3),
            install_script="#!/bin/bash\n",
            module_name="mod",
            module_script="",
            install_partition=types.SimpleNamespace(name="p1", GPU_per_node=0),
            save=mock.MagicMock(),
        )
        spack_app = types.SimpleNamespace(
            id=11,
            pk=11,
            spack_name="openmpi",
            spack_spec="openmpi@4.1",
            status="n",
            cluster=types.SimpleNamespace(id=3),
            install_partition=types.SimpleNamespace(name="gpu", GPU_per_node=2),
            save=mock.MagicMock(),
        )
        app_pkg = "ofe_apps_lifecycle_test"
        app_stubs = {
            "rest_framework": _package(
                "rest_framework",
                viewsets=_module(
                    "rest_framework.viewsets",
                    ReadOnlyModelViewSet=_StubView,
                    ViewSet=_StubView,
                ),
            ),
            "rest_framework.authentication": _module(
                "rest_framework.authentication",
                SessionAuthentication=object,
                TokenAuthentication=object,
            ),
            "rest_framework.permissions": _module(
                "rest_framework.permissions", IsAuthenticated=object
            ),
            "rest_framework.response": _module(
                "rest_framework.response", Response=dict
            ),
            "django": _package("django"),
            "django.shortcuts": _module(
                "django.shortcuts",
                get_object_or_404=lambda cls, pk=None: (
                    custom_app if cls.__name__ == "CustomInstallationApplication" else spack_app
                ),
            ),
            "django.contrib": _package(
                "django.contrib",
                messages=_module(
                    "django.contrib.messages",
                    error=mock.MagicMock(),
                    success=mock.MagicMock(),
                ),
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
                "django.http",
                HttpResponseRedirect=lambda url: types.SimpleNamespace(url=url),
                JsonResponse=dict,
            ),
            "django.urls": _module(
                "django.urls",
                reverse=lambda name, **kw: f"/{name}/{kw}",
                reverse_lazy=lambda name: f"/{name}",
            ),
            "django.views": _package("django.views", generic=generic_mod),
            "django.views.generic": generic_mod,
            app_pkg: _package(app_pkg),
            f"{app_pkg}.models": _module(
                f"{app_pkg}.models",
                Application=type("Application", (), {}),
                Cluster=object,
                CustomInstallationApplication=type("CustomInstallationApplication", (), {}),
                SpackApplication=type("SpackApplication", (), {}),
                ContainerApplication=type("ContainerApplication", (), {}),
                ContainerRegistry=object,
            ),
            f"{app_pkg}.serializers": _module(
                f"{app_pkg}.serializers", ApplicationSerializer=object
            ),
            f"{app_pkg}.forms": _module(
                f"{app_pkg}.forms",
                ApplicationEditForm=object,
                ApplicationForm=object,
                CustomInstallationApplicationForm=object,
                SpackApplicationForm=object,
                ContainerApplicationForm=object,
            ),
            f"{app_pkg}.permissions": _module(
                f"{app_pkg}.permissions",
                ClusterAdminRequiredMixin=_StubClusterAdminRequiredMixin,
                filter_applications_for_user=lambda qs, u: qs,
                is_cluster_admin=perms.is_cluster_admin,
            ),
            f"{app_pkg}.cluster_manager": _package(
                f"{app_pkg}.cluster_manager",
                c2=c2_mod,
                spack=_module("spack"),
                utils=_module("utils", load_config=lambda: {"server": {"gcs_bucket": "b"}}),
            ),
            f"{app_pkg}.cluster_manager.clusterinfo": _module(
                f"{app_pkg}.cluster_manager.clusterinfo", ClusterInfo=object
            ),
            f"{app_pkg}.views": _package(f"{app_pkg}.views"),
            f"{app_pkg}.views.view_utils": _module(
                f"{app_pkg}.views.view_utils",
                GCSFile=object,
                StreamingFileView=_StubView,
                RegistryDataHelper=object,
            ),
        }
        app_mod = _load_file(
            f"{app_pkg}.views.applications", VIEWS_DIR / "applications.py", app_stubs
        )
        anon = _StubUser("anon", is_authenticated=False)
        normal = _StubUser("normal", is_authenticated=True, admin_role=False)
        admin = _StubUser("admin", is_authenticated=True, admin_role=True)

        for cls, expected_cmd, pk in (
            (app_mod.BackendCustomAppInstall, "INSTALL_APPLICATION", 10),
            (app_mod.BackendSpackInstall, "SPACK_INSTALL", 11),
        ):
            self.assertIsNone(getattr(cls, "get", None))
            v = cls()
            v.kwargs = {"pk": pk}
            v.request = types.SimpleNamespace(user=anon)
            self.assertTrue(
                v.handle_no_permission().login_next.startswith("/application-detail/")
            )
            v.request = types.SimpleNamespace(user=normal)
            with self.assertRaises(_PermissionDenied):
                v.handle_no_permission()
            c2_mod.send_command.reset_mock()
            resp = v.post(types.SimpleNamespace(user=admin), pk=pk)
            self.assertIn("application-detail", resp.url)
            self.assertEqual(c2_mod.send_command.call_args.args[:2], (3, expected_cmd))

        # Jobs: JobCreateView2 / JobRerunView
        from decimal import Decimal

        part = types.SimpleNamespace(
            id=2,
            cluster_id=7,
            machine_type="n2-standard-4",
            vCPU_per_node=4,
            dynamic_node_count=3,
            static_node_count=1,
        )
        cluster = types.SimpleNamespace(
            pk=7,
            id=7,
            cloud_region="us-central1",
            cloud_zone="us-central1-a",
            cloud_credential=types.SimpleNamespace(detail="{}"),
            partitions=types.SimpleNamespace(all=lambda: [part]),
        )
        app_obj = types.SimpleNamespace(pk=5, id=5, install_loc=None, cluster_id=7, cluster=cluster)
        job_user = _StubUser("alice", is_authenticated=True)
        job_user.quota_type = "l"
        job_user.quota_amount = Decimal("100.00")
        job_user.total_spend = lambda: Decimal("25.00")
        job_user.quota_remaining = lambda: Decimal("75.00")
        existing_job = types.SimpleNamespace(
            pk=20,
            id=20,
            cluster_id=7,
            application_id=5,
            application=app_obj,
            cluster=cluster,
            run_script="#!/bin/bash\necho hi",
        )
        created_job = types.SimpleNamespace(
            pk=21,
            id=21,
            cluster_id=7,
            application_id=5,
            cluster=cluster,
            partition=part,
            number_of_nodes=1,
            wall_clock_time_limit=60,
            save=mock.MagicMock(),
        )

        class _StubCreateCtxView(_StubFormView):
            def get_context_data(self, **kwargs):
                return {}

        job_generic = _module(
            "django.views.generic",
            ListView=_StubView,
            DetailView=_StubView,
            CreateView=_StubCreateCtxView,
            DeleteView=_StubFormView,
            View=_StubView,
        )
        job_pkg = "ofe_jobs_lifecycle_test"
        job_stubs = {
            "rest_framework": _package(
                "rest_framework",
                viewsets=_module(
                    "rest_framework.viewsets",
                    ReadOnlyModelViewSet=_StubView,
                    ViewSet=_StubView,
                ),
            ),
            "rest_framework.authentication": _module(
                "rest_framework.authentication",
                SessionAuthentication=object,
                TokenAuthentication=object,
            ),
            "rest_framework.permissions": _module(
                "rest_framework.permissions", IsAuthenticated=object
            ),
            "rest_framework.response": _module(
                "rest_framework.response", Response=dict
            ),
            "django": _package("django"),
            "django.contrib": _package(
                "django.contrib",
                messages=_module(
                    "django.contrib.messages",
                    error=mock.MagicMock(),
                    success=mock.MagicMock(),
                ),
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
                "django.core.exceptions", PermissionDenied=_PermissionDenied
            ),
            "django.http": _module(
                "django.http",
                Http404=_Http404,
                HttpResponseRedirect=lambda url: types.SimpleNamespace(url=url),
            ),
            "django.urls": _module(
                "django.urls",
                reverse=lambda name, **kw: f"/{name}/{kw}",
                reverse_lazy=lambda name: f"/{name}",
            ),
            "django.views": _package("django.views", generic=job_generic),
            "django.views.generic": job_generic,
            "django.shortcuts": _module(
                "django.shortcuts",
                get_object_or_404=lambda qs, pk=None: (
                    app_obj if pk == 5 else (cluster if pk == 7 else existing_job)
                ),
            ),
            job_pkg: _package(job_pkg),
            f"{job_pkg}.permissions": _module(
                f"{job_pkg}.permissions",
                SuperUserRequiredMixin=_StubSuperUserRequiredMixin,
                filter_applications_for_user=lambda qs, u: _StubQuerySet([app_obj]),
                filter_clusters_for_user=lambda qs, u: _StubQuerySet([cluster]),
                filter_jobs_for_user=lambda qs, u: _StubQuerySet([existing_job]),
            ),
            f"{job_pkg}.models": _module(
                f"{job_pkg}.models",
                Application=types.SimpleNamespace(
                    objects=types.SimpleNamespace(
                        all=lambda: _StubQuerySet([app_obj]),
                        filter=lambda **kw: _StubQuerySet([app_obj]),
                    )
                ),
                Job=types.SimpleNamespace(
                    objects=types.SimpleNamespace(all=lambda: _StubQuerySet([existing_job]))
                ),
                Cluster=types.SimpleNamespace(
                    objects=types.SimpleNamespace(
                        filter=lambda **kw: _StubQuerySet([cluster])
                    )
                ),
                ContainerJob=type("ContainerJob", (), {"DoesNotExist": Exception}),
            ),
            f"{job_pkg}.serializers": _module(
                f"{job_pkg}.serializers", JobSerializer=object
            ),
            f"{job_pkg}.forms": _module(
                f"{job_pkg}.forms", JobForm=object, ContainerJobForm=object
            ),
            f"{job_pkg}.cluster_manager": _package(
                f"{job_pkg}.cluster_manager",
                c2=c2_mod,
                cloud_info=_module(
                    "cloud_info", get_instance_pricing=lambda *a: "1.50"
                ),
                utils=_module(
                    "utils", load_config=lambda: {"server": {"gcs_bucket": "b"}}
                ),
            ),
            f"{job_pkg}.views": _package(f"{job_pkg}.views"),
            f"{job_pkg}.views.view_utils": _module(
                f"{job_pkg}.views.view_utils",
                GCSFile=object,
                StreamingFileView=_StubView,
                RegistryDataHelper=object,
            ),
        }
        job_mod = _load_file(f"{job_pkg}.views.jobs", VIEWS_DIR / "jobs.py", job_stubs)

        with mock.patch.object(
            job_mod.BackendJobRun,
            "post",
            return_value=types.SimpleNamespace(url="/job-detail/21"),
        ) as run_post:
            jc = job_mod.JobCreateView2()
            jc.request = types.SimpleNamespace(user=job_user)
            jc.kwargs = {"app": 5, "cluster": 7}
            jc_ctx = jc.get_context_data()
            self.assertNotIn("user_quota_remaining", jc_ctx)
            self.assertEqual(
                jc_ctx["job_form_data"]["partition_limits"],
                {"2": {"vcpu": 4, "nodes": 4}},
            )
            self.assertEqual(jc_ctx["job_form_data"]["user_quota_remaining"], "75.00")
            jc_resp = jc.form_valid(
                types.SimpleNamespace(save=lambda commit=False: created_job)
            )
            self.assertEqual(jc_resp.url, "/job-detail/21")
            run_post.assert_called_once_with(jc.request, pk=21)

            run_post.reset_mock()
            jr = job_mod.JobRerunView()
            jr.request = types.SimpleNamespace(user=job_user)
            jr.kwargs = {"job": 20}
            jr_ctx = jr.get_context_data()
            self.assertNotIn("user_quota_remaining", jr_ctx)
            self.assertNotIn("run_script_type", jr_ctx)
            self.assertEqual(jr_ctx["job_form_data"]["run_script_type"], "raw")
            jr_resp = jr.form_valid(
                types.SimpleNamespace(save=lambda commit=False: created_job)
            )
            self.assertEqual(jr_resp.url, "/job-detail/21")
            run_post.assert_called_once_with(jr.request, pk=21)

            # The job costs $1.50 and the user has already spent $25.00.
            for quota_type, amount, error in (
                ("d", "100.00", "quota disabled"),
                ("l", "26.00", "Insufficient quota"),
            ):
                job_user.quota_type = quota_type
                job_user.quota_amount = Decimal(amount)
                for view in (jc, jr):
                    with self.subTest(view=type(view).__name__, quota=quota_type):
                        run_post.reset_mock()
                        created_job.save.reset_mock()
                        view.form_invalid = lambda form: "invalid"
                        form = types.SimpleNamespace(
                            save=lambda commit=False: created_job,
                            add_error=mock.MagicMock(),
                        )
                        self.assertEqual(view.form_valid(form), "invalid")
                        self.assertIn(error, form.add_error.call_args.args[1])
                        created_job.save.assert_not_called()
                        run_post.assert_not_called()


if __name__ == "__main__":
    unittest.main()
