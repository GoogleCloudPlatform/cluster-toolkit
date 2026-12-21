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
                HttpResponseNotFound=lambda: types.SimpleNamespace(
                    status_code=404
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
                Task=type("Task", (), {}),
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
                # A running cluster whose login desktop is turned on: its
                # login nodes are recreated, which the admin is warned of.
                form = types.SimpleNamespace(
                    instance=types.SimpleNamespace(use_containers=False),
                    save=lambda: obj,
                    add_error=mock.MagicMock(),
                    changed_data=["login_desktop", "name"],
                    fields={
                        "login_desktop": types.SimpleNamespace(
                            label="Login desktop"),
                        "name": types.SimpleNamespace(label="Name"),
                    },
                )
                mod.messages.warning.reset_mock()
                resp = view.form_valid(form)
                self.assertIn("cluster-detail", resp.url)
                [warning] = [
                    c.args[1] for c in mod.messages.warning.call_args_list
                    if "recreates the login nodes" in c.args[1]]
                self.assertIn("Login desktop", warning)
                self.assertNotIn("Name", warning)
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

    def test_filesystem_backend_views_require_auth_and_admin(self):
        fs_mod, *_ = self._load_filesystem_views()
        anon = _StubUser("anon", is_authenticated=False)
        normal = _StubUser("normal", is_authenticated=True, admin_role=False)
        admin = _StubUser("admin", is_authenticated=True, admin_role=True)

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

                normal_req = types.SimpleNamespace(
                    user=normal, get_full_path=lambda: "/backend/fs"
                )
                with self.assertRaises(_PermissionDenied):
                    asyncio.run(view.post(normal_req, pk=11))
                self.assertEqual(view.created_tasks, [])

                admin_req = types.SimpleNamespace(
                    user=admin, get_full_path=lambda: "/backend/fs"
                )
                resp = asyncio.run(view.post(admin_req, pk=11))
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
                ["backend-start-cluster", "backend-sync-cluster"],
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
        )
        pattern = re.compile(
            rf'<a\b[^>]*href=[\'"]{{%\s*url\s+[\'"](?:{"|".join(re.escape(u) for u in post_only_urls)})[\'"]',
            re.IGNORECASE,
        )
        for path in sorted(TEMPLATES_DIR.rglob("*.html")):
            html = path.read_text(encoding="utf-8")
            with self.subTest(template=str(path.relative_to(TEMPLATES_DIR))):
                self.assertNotRegex(html, pattern)


if __name__ == "__main__":
    unittest.main()
