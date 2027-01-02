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

"""Unit tests for OFE per-object view scoping, admin checks, and read-only APIs.

Importable without Django so root pytest/unittest runs these tests directly.
"""

import asyncio
import contextlib
from decimal import Decimal
import importlib.util
import sys
import types
import unittest
from pathlib import Path
from unittest import mock

WEBSITE_DIR = Path(__file__).resolve().parents[2]
GHPCFE_DIR = WEBSITE_DIR / "ghpcfe"
VIEWS_DIR = GHPCFE_DIR / "views"


def _module(name, **attrs):
    mod = types.ModuleType(name)
    for k, v in attrs.items():
        setattr(mod, k, v)
    return mod


def _package(name, **attrs):
    pkg = _module(name, **attrs)
    pkg.__path__ = []
    return pkg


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


class _StubClusterAdminPermission(_StubBasePermission):
    pass


class _StubIsAuthenticated:
    pass


class _StubSessionAuthentication:
    pass


class _StubTokenAuthentication:
    pass


class _StubModelViewSet:
    pass


class _StubReadOnlyModelViewSet:
    pass


class _StubViewSet:
    pass


class _StubView:
    pass


class _PermissionDenied(Exception):
    pass


class _Http404(Exception):
    pass


class _StubQ:
    def __init__(self, **kwargs):
        self.kwargs = kwargs
        self.children = [kwargs]

    def __or__(self, other):
        combined = _StubQ()
        combined.children = self.children + other.children
        return combined


class _StubQuerySet:
    def __init__(self, items=None, exists_val=True):
        self.items = list(items or [])
        self.filters = []
        self.args_filters = []
        self.distinct_called = False
        self.none_called = False
        self.order_by_args = None
        self._exists = exists_val

    def filter(self, *args, **kwargs):
        child = _StubQuerySet(self.items, exists_val=self._exists)
        child.filters = self.filters + ([kwargs] if kwargs else [])
        child.args_filters = self.args_filters + list(args)
        child.distinct_called = self.distinct_called
        child.none_called = self.none_called
        return child

    def distinct(self):
        child = _StubQuerySet(self.items, exists_val=self._exists)
        child.filters = list(self.filters)
        child.args_filters = list(self.args_filters)
        child.distinct_called = True
        child.none_called = self.none_called
        return child

    def none(self):
        child = _StubQuerySet([], exists_val=False)
        child.none_called = True
        return child

    def order_by(self, *args):
        child = _StubQuerySet(self.items, exists_val=self._exists)
        child.filters = list(self.filters)
        child.args_filters = list(self.args_filters)
        child.distinct_called = self.distinct_called
        child.none_called = self.none_called
        child.order_by_args = args
        return child

    def exists(self):
        return False if self.none_called else self._exists

    def __or__(self, other):
        combined = _StubQuerySet(
            self.items + other.items, exists_val=self._exists or other._exists
        )
        combined.filters = self.filters + other.filters
        combined.args_filters = self.args_filters + other.args_filters
        return combined

    def __iter__(self):
        return iter(self.items)


class _StubDetailView(_StubView):
    base_qs = None

    def get_queryset(self):
        return self.base_qs if self.base_qs is not None else _StubQuerySet()

    def get_context_data(self, **kwargs):
        return dict(kwargs)


class _StubListView(_StubView):
    base_qs = None

    def get_queryset(self):
        return self.base_qs if self.base_qs is not None else _StubQuerySet()

    def get_context_data(self, *args, **kwargs):
        return dict(kwargs)


class _StubFormView(_StubView):
    base_qs = None

    def get_queryset(self):
        return self.base_qs if self.base_qs is not None else _StubQuerySet()

    def get_initial(self):
        return {}

    def get_context_data(self, **kwargs):
        return dict(kwargs)

    def form_valid(self, form):
        return "ok"

    def form_invalid(self, form):
        return "invalid"


class _StubUser:
    def __init__(self, pk=1, is_authenticated=True, is_superuser=False, admin_role=False):
        self.pk = pk
        self.id = pk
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


def _load_permissions(pkg="ofe_scoping_perms"):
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


class PermissionsHelpersTests(unittest.TestCase):
    """Verify shared permission and queryset-scoping helpers in permissions.py."""

    def test_cluster_admin_permission_and_queryset_filters(self):
        perms = _load_permissions("ofe_scoping_perms_helpers")
        anon = _StubUser(is_authenticated=False, is_superuser=True)
        normal = _StubUser(pk=7, is_authenticated=True, is_superuser=False, admin_role=False)
        admin = _StubUser(pk=8, is_authenticated=True, is_superuser=False, admin_role=True)
        superuser = _StubUser(pk=9, is_authenticated=True, is_superuser=True, admin_role=False)

        self.assertTrue(issubclass(perms.CredentialPermission, perms.ClusterAdminPermission))
        cap = perms.ClusterAdminPermission()
        self.assertFalse(cap.has_permission(types.SimpleNamespace(user=anon), None))
        self.assertFalse(cap.has_permission(types.SimpleNamespace(user=normal), None))
        self.assertTrue(cap.has_permission(types.SimpleNamespace(user=admin), None))
        self.assertTrue(cap.has_permission(types.SimpleNamespace(user=superuser), None))

        base = _StubQuerySet(["item"])
        for fn, expected_filter, expects_distinct in (
            (perms.filter_clusters_for_user, {"authorised_users": normal}, True),
            (perms.filter_jobs_for_user, {"user": normal}, False),
            (perms.filter_applications_for_user, {"cluster__authorised_users": normal}, True),
            (perms.filter_registries_for_user, {"cluster__authorised_users": normal}, True),
        ):
            self.assertTrue(fn(base, anon).none_called)
            self.assertIs(fn(base, admin), base)
            self.assertIs(fn(base, superuser), base)
            scoped = fn(base, normal)
            self.assertEqual(scoped.filters, [expected_filter])
            self.assertEqual(scoped.distinct_called, expects_distinct)


class JobViewsScopingTests(unittest.TestCase):
    """Verify job views, API scoping, form consistency, and BackendJobRun."""

    def _load_jobs(self):
        perms = _load_permissions("ofe_jobs_perms")
        pkg = "ofe_jobs_scoping_test"

        self.get_404_calls = []
        self.get_404_handler = None

        def _fake_get_object_or_404(klass, **kwargs):
            self.get_404_calls.append((klass, kwargs))
            if self.get_404_handler:
                return self.get_404_handler(klass, **kwargs)
            return types.SimpleNamespace(pk=kwargs.get("pk"), id=kwargs.get("pk"))

        self.job_base_qs = _StubQuerySet(["j1"])
        self.job_select_qs = _StubQuerySet(["j1"])
        self.app_base_qs = _StubQuerySet(["a1"])
        self.cluster_base_qs = _StubQuerySet(["c1"])
        self.cluster_filter_result = _StubQuerySet(["c1"], exists_val=True)
        self.cluster_filter_calls = []
        self.atomic_depth = 0
        self.lock_order = []
        self.locked_users = {}
        self.job_update_return = 1
        self.job_update_calls = []
        self.job_update_side_effect = None
        self.job_delete_calls = []
        self.job_delete_side_effect = None

        @contextlib.contextmanager
        def _fake_atomic():
            self.atomic_depth += 1
            try:
                yield
            finally:
                self.atomic_depth -= 1

        def _cluster_filter(**kw):
            qs = self.cluster_filter_result.filter(**kw)
            self.cluster_filter_calls.append(qs)
            return qs

        def _job_select_for_update():
            self.assertGreater(self.atomic_depth, 0)
            self.lock_order.append("Job")
            return self.job_select_qs

        def _job_filter(**filter_kw):
            def _update(**update_kw):
                if update_kw.get("status") == "p":
                    self.assertGreater(self.atomic_depth, 0)
                self.job_update_calls.append((filter_kw, update_kw))
                if self.job_update_side_effect is not None:
                    return self.job_update_side_effect(filter_kw, update_kw)
                return self.job_update_return

            def _delete():
                self.job_delete_calls.append(filter_kw)
                if self.job_delete_side_effect is not None:
                    return self.job_delete_side_effect(filter_kw)
                return (1, {})

            return types.SimpleNamespace(update=_update, delete=_delete)

        def _user_select_for_update():
            self.assertGreater(self.atomic_depth, 0)
            self.lock_order.append("User")

            def _get(pk):
                return self.locked_users[pk]

            return types.SimpleNamespace(get=_get)

        job_objects = types.SimpleNamespace(
            all=lambda: self.job_base_qs,
            filter=_job_filter,
            select_for_update=_job_select_for_update,
        )
        user_objects = types.SimpleNamespace(
            select_for_update=_user_select_for_update,
        )
        cluster_objects = types.SimpleNamespace(
            all=lambda: self.cluster_base_qs,
            filter=_cluster_filter,
        )
        app_objects = types.SimpleNamespace(
            all=lambda: self.app_base_qs,
            filter=lambda **kw: self.app_base_qs.filter(**kw),
        )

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
            "rest_framework": _package(
                "rest_framework",
                viewsets=_module(
                    "rest_framework.viewsets",
                    ModelViewSet=_StubModelViewSet,
                    ReadOnlyModelViewSet=_StubReadOnlyModelViewSet,
                ),
            ),
            "rest_framework.permissions": _module(
                "rest_framework.permissions", IsAuthenticated=_StubIsAuthenticated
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
            "django.db": _module(
                "django.db",
                transaction=types.SimpleNamespace(atomic=_fake_atomic),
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
            "django.views": _package("django.views", generic=generic_mod),
            "django.views.generic": generic_mod,
            "django.shortcuts": _module(
                "django.shortcuts", get_object_or_404=_fake_get_object_or_404
            ),
            pkg: _package(pkg),
            f"{pkg}.permissions": _module(
                f"{pkg}.permissions",
                SuperUserRequiredMixin=_StubSuperUserRequiredMixin,
                filter_applications_for_user=perms.filter_applications_for_user,
                filter_clusters_for_user=perms.filter_clusters_for_user,
                filter_jobs_for_user=perms.filter_jobs_for_user,
            ),
            f"{pkg}.models": _module(
                f"{pkg}.models",
                Application=types.SimpleNamespace(objects=app_objects),
                Job=types.SimpleNamespace(objects=job_objects),
                Cluster=types.SimpleNamespace(objects=cluster_objects),
                ContainerJob=type(
                    "ContainerJob", (), {"DoesNotExist": type("DoesNotExist", (Exception,), {})}
                ),
                User=types.SimpleNamespace(objects=user_objects),
            ),
            f"{pkg}.serializers": _module(
                f"{pkg}.serializers", JobSerializer=type("JobSerializer", (), {})
            ),
            f"{pkg}.forms": _module(
                f"{pkg}.forms",
                JobForm=type("JobForm", (), {}),
                ContainerJobForm=type("ContainerJobForm", (), {}),
            ),
            f"{pkg}.cluster_manager": _package(
                f"{pkg}.cluster_manager",
                c2=_module(f"{pkg}.cluster_manager.c2", send_command=mock.MagicMock()),
                cloud_info=_module(
                    f"{pkg}.cluster_manager.cloud_info",
                    get_instance_pricing=mock.MagicMock(return_value="1.0"),
                ),
                utils=_module(
                    f"{pkg}.cluster_manager.utils",
                    load_config=lambda: {"server": {"gcs_bucket": "bkt"}},
                ),
            ),
            f"{pkg}.views": _package(f"{pkg}.views"),
            f"{pkg}.views.view_utils": _module(
                f"{pkg}.views.view_utils",
                GCSFile=type("GCSFile", (), {"__init__": lambda self, *a: None}),
                StreamingFileView=type("StreamingFileView", (_StubView,), {}),
                RegistryDataHelper=type("RegistryDataHelper", (), {}),
            ),
        }
        return _load_file(f"{pkg}.views.jobs", VIEWS_DIR / "jobs.py", stubs)

    def test_job_views_and_viewset_scope_querysets(self):
        mod = self._load_jobs()
        normal = _StubUser(pk=2, is_authenticated=True, is_superuser=False, admin_role=False)
        superuser = _StubUser(pk=1, is_authenticated=True, is_superuser=True, admin_role=False)

        self.assertTrue(issubclass(mod.JobViewSet, _StubReadOnlyModelViewSet))
        self.assertFalse(issubclass(mod.JobViewSet, _StubModelViewSet))

        vs = mod.JobViewSet()
        vs.request = types.SimpleNamespace(user=normal)
        qs = vs.get_queryset()
        self.assertEqual(qs.filters, [{"user": normal}])
        self.assertEqual(qs.order_by_args, ("name",))

        vs.request = types.SimpleNamespace(user=superuser)
        self.assertEqual(vs.get_queryset().filters, [])

        for cls in (mod.JobListView, mod.JobDetailView, mod.JobLogView):
            view = cls()
            view.base_qs = self.job_base_qs
            view.request = types.SimpleNamespace(user=normal)
            self.assertEqual(view.get_queryset().filters, [{"user": normal}])
            view.request = types.SimpleNamespace(user=superuser)
            self.assertEqual(view.get_queryset().filters, [])

        log_view = mod.JobLogFileView()
        log_view.request = types.SimpleNamespace(user=normal)
        log_view.kwargs = {"pk": 11, "logid": 0}
        self.get_404_handler = lambda klass, **kw: types.SimpleNamespace(
            id=11, application=types.SimpleNamespace(cluster=types.SimpleNamespace(id=3))
        )
        log_view.get_file_info()
        passed_qs, kw = self.get_404_calls[-1]
        self.assertEqual(passed_qs.filters, [{"user": normal}])
        self.assertEqual(kw, {"pk": 11})

    def test_job_create_post_rejects_non_numeric_cluster_id_with_404(self):
        mod = self._load_jobs()
        normal = _StubUser(pk=2, is_authenticated=True)
        view = mod.JobCreateView()
        view.request = types.SimpleNamespace(user=normal, POST={"cluster": "not-an-int"})
        view.kwargs = {"app": 5}
        with self.assertRaises(_Http404):
            view.post(view.request, app=5)

        view.request = types.SimpleNamespace(user=normal, POST={})
        with self.assertRaises(_Http404):
            view.post(view.request, app=5)

    def test_job_create2_and_rerun_reject_cluster_app_partition_tampering(self):
        mod = self._load_jobs()
        normal = _StubUser(pk=2, is_authenticated=True)

        app = types.SimpleNamespace(pk=10, id=10, install_loc=None, cluster_id=20)
        cluster = types.SimpleNamespace(pk=20, id=20)
        self.get_404_handler = lambda klass, **kw: app if kw.get("pk") == 10 else cluster

        view = mod.JobCreateView2()
        view.request = types.SimpleNamespace(user=normal)
        view.kwargs = {"app": 10, "cluster": 20}

        # Tampered cluster_id in POST form data
        tampered_obj = types.SimpleNamespace(
            cluster_id=99,
            application_id=10,
            partition=types.SimpleNamespace(cluster_id=20, machine_type="c2"),
            save=mock.MagicMock(),
        )
        form = types.SimpleNamespace(save=lambda commit=False: tampered_obj)
        with self.assertRaises(_PermissionDenied):
            view.form_valid(form)
        tampered_obj.save.assert_not_called()

        # Tampered partition belonging to another cluster
        tampered_part_obj = types.SimpleNamespace(
            cluster_id=20,
            application_id=10,
            partition=types.SimpleNamespace(cluster_id=99, machine_type="c2"),
            save=mock.MagicMock(),
        )
        form_part = types.SimpleNamespace(save=lambda commit=False: tampered_part_obj)
        with self.assertRaises(_PermissionDenied):
            view.form_valid(form_part)
        tampered_part_obj.save.assert_not_called()

        # JobRerunView: cluster=None or revoked cluster access raises PermissionDenied
        rerun = mod.JobRerunView()
        rerun.request = types.SimpleNamespace(user=normal)
        rerun.kwargs = {"job": 77}
        self.get_404_handler = lambda klass, **kw: types.SimpleNamespace(
            pk=77, cluster_id=None, application_id=10
        )
        rerun_obj = types.SimpleNamespace(
            cluster_id=20,
            application_id=10,
            partition=types.SimpleNamespace(cluster_id=20, machine_type="c2"),
            save=mock.MagicMock(),
        )
        with self.assertRaises(_PermissionDenied):
            rerun.form_valid(types.SimpleNamespace(save=lambda commit=False: rerun_obj))
        rerun_obj.save.assert_not_called()

        # Revoked cluster access on rerun fails fast on both GET (get_initial) and POST
        self.get_404_handler = lambda klass, **kw: types.SimpleNamespace(
            pk=77, cluster_id=20, application_id=10
        )
        self.cluster_filter_result = _StubQuerySet([], exists_val=False)
        captured_cluster_qs = []
        orig_filter_clusters = mod.filter_clusters_for_user

        def _track_cluster_filter(qs, user):
            scoped = orig_filter_clusters(qs, user)
            captured_cluster_qs.append(scoped)
            return scoped

        with mock.patch.object(
            mod, "filter_clusters_for_user", side_effect=_track_cluster_filter
        ):
            rerun_get = mod.JobRerunView()
            rerun_get.request = types.SimpleNamespace(user=normal)
            rerun_get.kwargs = {"job": 77}
            with self.assertRaises(_PermissionDenied):
                rerun_get.get_initial()

            rerun_post = mod.JobRerunView()
            rerun_post.request = types.SimpleNamespace(user=normal)
            rerun_post.kwargs = {"job": 77}
            with self.assertRaises(_PermissionDenied):
                rerun_post.form_valid(
                    types.SimpleNamespace(save=lambda commit=False: rerun_obj)
                )
        rerun_obj.save.assert_not_called()
        self.assertEqual(
            captured_cluster_qs[-1].filters,
            [{"pk": 20}, {"authorised_users": normal}],
        )
        self.assertTrue(captured_cluster_qs[-1].distinct_called)

        # Revoked application access on rerun also raises PermissionDenied
        self.cluster_filter_result = _StubQuerySet(["c1"], exists_val=True)
        self.app_base_qs = _StubQuerySet([], exists_val=False)
        rerun_revoked_app = mod.JobRerunView()
        rerun_revoked_app.request = types.SimpleNamespace(user=normal)
        rerun_revoked_app.kwargs = {"job": 77}
        with self.assertRaises(_PermissionDenied):
            rerun_revoked_app.get_initial()

        # Authorized job: JobRerunView.form_valid rejects cluster, app, and partition tampering
        self.app_base_qs = _StubQuerySet(["a1"], exists_val=True)
        for tampered in (
            types.SimpleNamespace(
                cluster_id=999,
                application_id=10,
                partition=types.SimpleNamespace(cluster_id=999, machine_type="c2"),
                save=mock.MagicMock(),
            ),
            types.SimpleNamespace(
                cluster_id=20,
                application_id=999,
                partition=types.SimpleNamespace(cluster_id=20, machine_type="c2"),
                save=mock.MagicMock(),
            ),
            types.SimpleNamespace(
                cluster_id=20,
                application_id=10,
                partition=types.SimpleNamespace(cluster_id=999, machine_type="c2"),
                save=mock.MagicMock(),
            ),
        ):
            rerun_tamper = mod.JobRerunView()
            rerun_tamper.request = types.SimpleNamespace(user=normal)
            rerun_tamper.kwargs = {"job": 77}
            with self.assertRaises(_PermissionDenied):
                rerun_tamper.form_valid(
                    types.SimpleNamespace(save=lambda commit=False, obj=tampered: obj)
                )
            tampered.save.assert_not_called()

    def test_backend_job_run_enforces_owner_and_checks_cluster_before_save(self):
        mod = self._load_jobs()
        normal = _StubUser(pk=2, is_authenticated=True)
        normal.quota_type = "u"
        self.locked_users[2] = normal
        job_obj = types.SimpleNamespace(
            id=55,
            cluster_id=9,
            cluster=types.SimpleNamespace(id=9),
            status="n",
            job_cost=Decimal("5.00"),
            save=mock.MagicMock(),
        )

        def _handler(klass, **kw):
            # Ensure BackendJobRun filters strictly to user=request.user.
            self.assertEqual(klass.filters, [{"user": normal}])
            return job_obj

        self.get_404_handler = _handler
        self.cluster_filter_result = _StubQuerySet([], exists_val=False)
        captured_cluster_qs = []
        orig_filter_clusters = mod.filter_clusters_for_user

        def _track_cluster_filter(qs, user):
            scoped = orig_filter_clusters(qs, user)
            captured_cluster_qs.append(scoped)
            return scoped

        view = mod.BackendJobRun()
        self.assertIsNone(getattr(mod.BackendJobRun, "get", None))
        with mock.patch.object(
            mod, "filter_clusters_for_user", side_effect=_track_cluster_filter
        ):
            with self.assertRaises(_PermissionDenied):
                view.post(types.SimpleNamespace(user=normal), pk=55)
        self.assertEqual(self.lock_order, ["User", "Job"])
        self.assertEqual(self.atomic_depth, 0)
        self.assertEqual(job_obj.status, "n")
        self.assertEqual(self.job_update_calls, [])
        job_obj.save.assert_not_called()
        self.assertEqual(
            captured_cluster_qs[-1].filters,
            [{"pk": 9}, {"authorised_users": normal}],
        )
        self.assertTrue(captured_cluster_qs[-1].distinct_called)

        # cluster_id is None also denies before mutating status
        job_obj.cluster_id = None
        with self.assertRaises(_PermissionDenied):
            view.post(types.SimpleNamespace(user=normal), pk=55)
        self.assertEqual(job_obj.status, "n")
        self.assertEqual(self.job_update_calls, [])
        job_obj.save.assert_not_called()

        # Missing Google SocialAccount leaves status "n" without updating the job
        social_user = _StubUser(pk=2, is_authenticated=True, is_superuser=False)
        social_user.quota_type = "u"
        social_user.socialaccount_set = types.SimpleNamespace(first=lambda: None)
        self.locked_users[2] = social_user

        class _NoSocialJob:
            id = 56
            cluster_id = 9
            cluster = types.SimpleNamespace(id=9)
            user = social_user
            status = "n"
            job_cost = Decimal("5.00")
            save = mock.MagicMock()

            @property
            def containerjob(self):
                raise mod.ContainerJob.DoesNotExist()

        no_social_job = _NoSocialJob()
        self.get_404_handler = lambda klass, **kw: no_social_job
        self.cluster_filter_result = _StubQuerySet(["c1"], exists_val=True)
        stale_su_request_user = _StubUser(
            pk=2, is_authenticated=True, is_superuser=True
        )
        mod.messages.error.reset_mock()
        resp = view.post(
            types.SimpleNamespace(user=stale_su_request_user), pk=56
        )
        self.assertIn("job-detail", resp.url)
        self.assertEqual(no_social_job.status, "n")
        self.assertEqual(self.job_update_calls, [])
        no_social_job.save.assert_not_called()
        mod.c2.send_command.assert_not_called()
        mod.messages.error.assert_called_once()
        self.assertIn("Google Account", mod.messages.error.call_args[0][1])

    def test_backend_job_run_enforces_new_status_and_spend_quota(self):
        mod = self._load_jobs()
        view = mod.BackendJobRun()
        self.cluster_filter_result = _StubQuerySet(["c1"], exists_val=True)

        stale_request_user = _StubUser(
            pk=12, is_authenticated=True, is_superuser=False
        )
        stale_request_user.quota_type = "u"
        stale_request_user.quota_amount = Decimal("9999.00")
        stale_request_user.total_spend = lambda: Decimal("0.00")
        stale_request_user.socialaccount_set = types.SimpleNamespace(
            first=lambda: types.SimpleNamespace(uid="google-uid-12")
        )

        def _make_user(quota_type, quota_amount="100.00", total_spend="0.00"):
            u = _StubUser(pk=12, is_authenticated=True, is_superuser=False)
            u.quota_type = quota_type
            u.quota_amount = Decimal(quota_amount)
            u.total_spend = lambda: Decimal(total_spend)
            u.socialaccount_set = types.SimpleNamespace(
                first=lambda: types.SimpleNamespace(uid="google-uid-12")
            )
            self.locked_users[12] = u
            return u

        def _make_job(status="n", job_cost=Decimal("20.00"), container_payload=None):
            class _RunJob:
                def __init__(self):
                    self.id = 88
                    self.cluster_id = 9
                    self.cluster = types.SimpleNamespace(id=9)
                    self.status = status
                    self.job_cost = job_cost
                    self.run_script = "#!/bin/bash\necho hi"
                    self.number_of_nodes = 2
                    self.partition = types.SimpleNamespace(
                        name="compute", GPU_per_node=0
                    )
                    self.application = types.SimpleNamespace(load_command="")
                    self.ranks_per_node = 1
                    self.threads_per_rank = 1
                    self.wall_clock_time_limit = 60
                    self.input_data = ""
                    self.result_data = ""
                    self.save = mock.MagicMock()

                @property
                def containerjob(self):
                    if container_payload is None:
                        raise mod.ContainerJob.DoesNotExist()
                    return types.SimpleNamespace(
                        get_container_payload=lambda: dict(container_payload)
                    )

            return _RunJob()

        def _bind_job(job_instance, expected_user):
            def _lookup(klass, *, pk):
                self.assertEqual(klass.filters, [{"user": expected_user}])
                return {job_instance.id: job_instance}[pk]

            self.get_404_handler = _lookup

        # Non-"n" statuses are rejected without updating or dispatching to C2.
        user = _make_user("u")
        for status in ("p", "q", "d", "r", "u", "c", "e"):
            with self.subTest(status=status):
                mod.c2.send_command.reset_mock()
                mod.messages.error.reset_mock()
                self.job_update_calls.clear()
                job = _make_job(status=status)
                _bind_job(job, user)
                resp = view.post(types.SimpleNamespace(user=user), pk=88)
                self.assertIn("job-detail", resp.url)
                self.assertEqual(job.status, status)
                self.assertEqual(self.job_update_calls, [])
                mod.c2.send_command.assert_not_called()
                mod.messages.error.assert_called_once()
                self.assertIn(
                    "already been submitted",
                    mod.messages.error.call_args[0][1],
                )

        # Disabled and unknown quota types on locked User are rejected even when
        # request.user holds a stale unlimited quota snapshot.
        for bad_quota in ("d", "x"):
            with self.subTest(quota_type=bad_quota):
                mod.c2.send_command.reset_mock()
                mod.messages.error.reset_mock()
                self.job_update_calls.clear()
                _make_user(bad_quota)
                job = _make_job(status="n", job_cost=Decimal("10.00"))
                _bind_job(job, stale_request_user)
                resp = view.post(
                    types.SimpleNamespace(user=stale_request_user), pk=88
                )
                self.assertIn("job-detail", resp.url)
                self.assertEqual(job.status, "n")
                self.assertEqual(self.job_update_calls, [])
                mod.c2.send_command.assert_not_called()
                self.assertIn(
                    "quota disabled", mod.messages.error.call_args[0][1].lower()
                )

        # Limited quota: total_spend includes this job's persisted job_cost.
        # Prior spend = $40, this job = $65 => total_spend = $105 > $100 quota.
        mod.c2.send_command.reset_mock()
        mod.messages.error.reset_mock()
        self.job_update_calls.clear()
        _make_user("l", quota_amount="100.00", total_spend="105.00")
        job_over = _make_job(status="n", job_cost=Decimal("65.00"))
        _bind_job(job_over, stale_request_user)
        resp = view.post(types.SimpleNamespace(user=stale_request_user), pk=88)
        self.assertIn("job-detail", resp.url)
        self.assertEqual(job_over.status, "n")
        self.assertEqual(self.job_update_calls, [])
        mod.c2.send_command.assert_not_called()
        self.assertIn(
            "have $60.00, job would require $65.00",
            mod.messages.error.call_args[0][1],
        )

        # Limited quota: sufficient budget must NOT double-count this job.
        # Prior spend = $40, this job = $55 => total_spend = $95 <= $100 quota.
        mod.c2.send_command.reset_mock()
        mod.messages.error.reset_mock()
        self.lock_order.clear()
        self.job_update_calls.clear()
        send_atomic_depths = []
        mod.c2.send_command.side_effect = lambda *a, **kw: send_atomic_depths.append(
            self.atomic_depth
        )
        u_ok = _make_user("l", quota_amount="100.00", total_spend="95.00")
        job_ok = _make_job(
            status="n",
            job_cost=Decimal("55.00"),
            container_payload={"container_image": "gcr.io/proj/img:latest"},
        )
        _bind_job(job_ok, u_ok)
        resp = view.post(types.SimpleNamespace(user=u_ok), pk=88)
        self.assertIn("job-detail", resp.url)
        self.assertEqual(self.lock_order, ["User", "Job"])
        self.assertEqual(job_ok.status, "p")
        self.assertEqual(
            self.job_update_calls,
            [({"pk": 88, "user": u_ok, "status": "n"}, {"status": "p"})],
        )
        mod.c2.send_command.assert_called_once()
        self.assertEqual(mod.c2.send_command.call_args.args[0], 9)
        # C2 Pub/Sub dispatch must happen outside transaction.atomic().
        self.assertEqual(send_atomic_depths, [0])
        sent_data = mod.c2.send_command.call_args.kwargs["data"]
        self.assertEqual(sent_data["container_image"], "gcr.io/proj/img:latest")

        # Rounding tolerance boundary: job_cost up to quota_remaining + 0.005
        # passes; job_cost > quota_remaining + 0.005 is rejected.
        mod.c2.send_command.side_effect = None
        for edge_cost in ("10.000", "10.004", "10.005"):
            with self.subTest(edge_cost=edge_cost):
                mod.c2.send_command.reset_mock()
                u_edge_ok = _make_user(
                    "l", quota_amount="10.00", total_spend=edge_cost
                )
                job_edge_ok = _make_job(status="n", job_cost=Decimal(edge_cost))
                _bind_job(job_edge_ok, u_edge_ok)
                view.post(types.SimpleNamespace(user=u_edge_ok), pk=88)
                self.assertEqual(job_edge_ok.status, "p")
                mod.c2.send_command.assert_called_once()

        mod.c2.send_command.reset_mock()
        mod.messages.error.reset_mock()
        self.job_update_calls.clear()
        _make_user("l", quota_amount="10.00", total_spend="10.006")
        job_edge_over = _make_job(status="n", job_cost=Decimal("10.006"))
        _bind_job(job_edge_over, stale_request_user)
        view.post(types.SimpleNamespace(user=stale_request_user), pk=88)
        self.assertEqual(job_edge_over.status, "n")
        self.assertEqual(self.job_update_calls, [])
        mod.c2.send_command.assert_not_called()
        mod.messages.error.assert_called_once()
        self.assertIn(
            "have $10.00, job would require $10.01",
            mod.messages.error.call_args[0][1],
        )

        # Concurrent status transition (CAS update returns 0) rejects cleanly.
        mod.c2.send_command.reset_mock()
        mod.messages.error.reset_mock()
        self.job_update_return = 0
        try:
            u_cas = _make_user("u")
            job_cas = _make_job(status="n", job_cost=Decimal("5.00"))
            _bind_job(job_cas, u_cas)
            resp = view.post(types.SimpleNamespace(user=u_cas), pk=88)
            self.assertIn("job-detail", resp.url)
            self.assertEqual(job_cas.status, "n")
            mod.c2.send_command.assert_not_called()
            mod.messages.error.assert_called_once()
            self.assertIn(
                "already been submitted",
                mod.messages.error.call_args[0][1],
            )
        finally:
            self.job_update_return = 1

        # Dispatch failure reverts status from "p" back to "n" before re-raising.
        mod.c2.send_command.reset_mock()
        mod.messages.success.reset_mock()
        self.job_update_calls.clear()
        mod.c2.send_command.side_effect = RuntimeError("pubsub down")
        try:
            u_err = _make_user("u")
            job_err = _make_job(status="n", job_cost=Decimal("5.00"))
            _bind_job(job_err, u_err)
            with self.assertRaisesRegex(RuntimeError, "pubsub down"):
                view.post(types.SimpleNamespace(user=u_err), pk=88)
            self.assertEqual(job_err.status, "n")
            self.assertEqual(
                self.job_update_calls,
                [
                    ({"pk": 88, "user": u_err, "status": "n"}, {"status": "p"}),
                    ({"pk": 88, "user": u_err, "status": "p"}, {"status": "n"}),
                ],
            )
            mod.messages.success.assert_not_called()

            # Revert DB failure logs and preserves the original dispatch error.
            self.job_update_calls.clear()

            def _fail_on_revert(filter_kw, update_kw):
                if update_kw.get("status") == "n":
                    raise OSError("db locked")
                return 1

            self.job_update_side_effect = _fail_on_revert
            job_revert_err = _make_job(status="n", job_cost=Decimal("5.00"))
            _bind_job(job_revert_err, u_err)
            with self.assertRaisesRegex(RuntimeError, "pubsub down"):
                view.post(types.SimpleNamespace(user=u_err), pk=88)
            self.assertEqual(job_revert_err.status, "p")
            self.assertEqual(
                self.job_update_calls,
                [
                    ({"pk": 88, "user": u_err, "status": "n"}, {"status": "p"}),
                    ({"pk": 88, "user": u_err, "status": "p"}, {"status": "n"}),
                ],
            )
        finally:
            mod.c2.send_command.side_effect = None
            self.job_update_side_effect = None

        # Superuser without Google SocialAccount falls back to login_uid="0".
        mod.c2.send_command.reset_mock()
        su = _StubUser(pk=12, is_authenticated=True, is_superuser=True)
        su.quota_type = "u"
        su.socialaccount_set = types.SimpleNamespace(first=lambda: None)
        self.locked_users[12] = su
        job_su = _make_job(status="n", job_cost=Decimal("5.00"))
        _bind_job(job_su, su)
        resp = view.post(types.SimpleNamespace(user=su), pk=88)
        self.assertIn("job-detail", resp.url)
        self.assertEqual(job_su.status, "p")
        self.assertEqual(
            mod.c2.send_command.call_args.kwargs["data"]["login_uid"], "0"
        )

        # None job_cost is treated as $0 under limited quota with positive balance.
        mod.c2.send_command.reset_mock()
        u_none = _make_user("l", quota_amount="10.00", total_spend="0.00")
        job_none = _make_job(status="n", job_cost=None)
        _bind_job(job_none, u_none)
        resp = view.post(types.SimpleNamespace(user=u_none), pk=88)
        self.assertIn("job-detail", resp.url)
        self.assertEqual(job_none.status, "p")
        mod.c2.send_command.assert_called_once()

        # Falsy job_cost values (None, 0.000) still reject disabled or overdrawn users.
        for falsy_cost in (None, Decimal("0.000")):
            for bad_quota, spend, expected_err in (
                ("d", "0.00", "quota disabled"),
                ("l", "15.00", "insufficient quota remaining"),
            ):
                with self.subTest(falsy_cost=falsy_cost, quota_type=bad_quota):
                    mod.c2.send_command.reset_mock()
                    mod.messages.error.reset_mock()
                    self.job_update_calls.clear()
                    _make_user(bad_quota, quota_amount="10.00", total_spend=spend)
                    job_zero = _make_job(status="n", job_cost=falsy_cost)
                    _bind_job(job_zero, stale_request_user)
                    resp = view.post(
                        types.SimpleNamespace(user=stale_request_user), pk=88
                    )
                    self.assertIn("job-detail", resp.url)
                    self.assertEqual(job_zero.status, "n")
                    self.assertEqual(self.job_update_calls, [])
                    mod.c2.send_command.assert_not_called()
                    mod.messages.error.assert_called_once()
                    self.assertIn(
                        expected_err,
                        mod.messages.error.call_args[0][1].lower(),
                    )

    def test_job_create_and_rerun_check_quota_atomically_before_save(self):
        mod = self._load_jobs()
        stale_request_user = _StubUser(pk=21, is_authenticated=True)
        stale_request_user.quota_type = "u"
        stale_request_user.quota_amount = Decimal("9999.00")
        stale_request_user.total_spend = lambda: Decimal("0.00")

        locked_user = _StubUser(pk=21, is_authenticated=True)
        locked_user.quota_type = "l"
        locked_user.quota_amount = Decimal("10.00")
        locked_user.total_spend = lambda: Decimal("8.00")
        locked_user.socialaccount_set = types.SimpleNamespace(
            first=lambda: types.SimpleNamespace(uid="google-uid-21")
        )
        self.locked_users[21] = locked_user

        cluster = types.SimpleNamespace(
            pk=20,
            id=20,
            cloud_region="us-central1",
            cloud_zone="us-central1-a",
            cloud_credential=types.SimpleNamespace(detail="{}"),
        )
        app = types.SimpleNamespace(
            pk=10, id=10, install_loc=None, cluster_id=20, load_command=""
        )
        part = types.SimpleNamespace(
            cluster_id=20,
            name="compute",
            machine_type="n2-standard-4",
            GPU_per_node=0,
        )

        class _StubNewJob:
            def __init__(self, on_save=None):
                self.pk = None
                self.id = None
                self.cluster_id = 20
                self.application_id = 10
                self.cluster = cluster
                self.partition = part
                self.application = app
                self.number_of_nodes = 5
                self.ranks_per_node = 1
                self.threads_per_rank = 1
                self.wall_clock_time_limit = 70
                self.run_script = "#!/bin/bash\necho hi"
                self.input_data = ""
                self.result_data = ""
                self.status = "n"
                self.save = mock.MagicMock(side_effect=self._do_save)
                self._on_save = on_save

            def _do_save(self):
                self.pk = self.id = 99
                if self._on_save is not None:
                    self._on_save()

            @property
            def containerjob(self):
                raise mod.ContainerJob.DoesNotExist()

        for view_cls, kwargs, lookup in (
            (
                mod.JobCreateView2,
                {"app": 10, "cluster": 20},
                lambda klass, **kw: app if kw.get("pk") == 10 else cluster,
            ),
            (
                mod.JobRerunView,
                {"job": 77},
                lambda klass, **kw: types.SimpleNamespace(
                    pk=77, cluster_id=20, application_id=10
                ),
            ),
        ):
            with self.subTest(view=view_cls.__name__):
                self.get_404_handler = lookup
                self.cluster_filter_result = _StubQuerySet([cluster], exists_val=True)
                self.app_base_qs = _StubQuerySet([app], exists_val=True)
                self.lock_order.clear()
                invalid_atomic_depths = []

                view = view_cls()
                view.request = types.SimpleNamespace(user=stale_request_user)
                view.kwargs = kwargs
                view.form_invalid = lambda f: (
                    invalid_atomic_depths.append(self.atomic_depth),
                    "INVALID",
                )[1]

                new_job = _StubNewJob()
                form = types.SimpleNamespace(
                    save=lambda commit=False, obj=new_job: obj,
                    add_error=mock.MagicMock(),
                )
                mod.c2.send_command.reset_mock()
                res = view.form_valid(form)
                self.assertEqual(res, "INVALID")
                self.assertEqual(self.lock_order, ["User"])
                # form_invalid must run after transaction.atomic() exits.
                self.assertEqual(invalid_atomic_depths, [0])
                new_job.save.assert_not_called()
                mod.c2.send_command.assert_not_called()
                form.add_error.assert_called_once()
                self.assertIn(
                    "Insufficient quota remaining",
                    form.add_error.call_args[0][1],
                )

                # Verify job_cost is quantized to 3 decimal places before quota check.
                self.assertEqual(new_job.job_cost, Decimal("5.833"))
                self.assertEqual(new_job.job_cost.as_tuple().exponent, -3)

                # Disabled and unknown quota types also fail closed without saving.
                for bad_quota in ("d", "x"):
                    locked_user.quota_type = bad_quota
                    self.lock_order.clear()
                    new_job.save.reset_mock()
                    mod.c2.send_command.reset_mock()
                    form.add_error.reset_mock()
                    res = view.form_valid(form)
                    self.assertEqual(res, "INVALID")
                    self.assertEqual(self.lock_order, ["User"])
                    new_job.save.assert_not_called()
                    mod.c2.send_command.assert_not_called()
                    self.assertIn(
                        "quota disabled", form.add_error.call_args[0][1].lower()
                    )

                # Non-superuser without Google SocialAccount fails closed without saving.
                locked_user.quota_type = "l"
                locked_user.quota_amount = Decimal("20.00")
                locked_user.socialaccount_set = types.SimpleNamespace(
                    first=lambda: None
                )
                self.lock_order.clear()
                new_job.save.reset_mock()
                mod.c2.send_command.reset_mock()
                form.add_error.reset_mock()
                res = view.form_valid(form)
                self.assertEqual(res, "INVALID")
                self.assertEqual(self.lock_order, ["User"])
                new_job.save.assert_not_called()
                mod.c2.send_command.assert_not_called()
                self.assertIn(
                    "google account", form.add_error.call_args[0][1].lower()
                )

                # Allowed path: save() runs in status="p" inside transaction.atomic(),
                # while C2 dispatch runs after transaction.atomic() exits.
                locked_user.socialaccount_set = types.SimpleNamespace(
                    first=lambda: types.SimpleNamespace(uid="google-uid-21")
                )
                self.lock_order.clear()
                save_atomic_depths = []
                send_atomic_depths = []
                allowed_job = _StubNewJob(
                    on_save=lambda: save_atomic_depths.append(self.atomic_depth)
                )
                allowed_form = types.SimpleNamespace(
                    save=lambda commit=False, obj=allowed_job: obj,
                    add_error=mock.MagicMock(),
                )
                mod.c2.send_command.reset_mock()
                mod.c2.send_command.side_effect = (
                    lambda *a, **kw: send_atomic_depths.append(self.atomic_depth)
                )
                try:
                    res = view.form_valid(allowed_form)
                    self.assertIn("job-detail", res.url)
                    self.assertEqual(self.lock_order, ["User"])
                    self.assertEqual(save_atomic_depths, [1])
                    self.assertEqual(send_atomic_depths, [0])
                    self.assertEqual(allowed_job.status, "p")
                    allowed_form.add_error.assert_not_called()
                    mod.c2.send_command.assert_called_once()
                    self.assertEqual(
                        mod.c2.send_command.call_args.kwargs["callback_data"],
                        {"job_id": 99},
                    )
                    self.assertEqual(
                        mod.c2.send_command.call_args.kwargs["data"]["login_uid"],
                        "google-uid-21",
                    )

                    # Dispatch failure cleans up the newly created status="p" row
                    # so transient errors do not leak user quota.
                    self.job_delete_calls.clear()
                    self.job_delete_side_effect = None
                    mod.c2.send_command.side_effect = RuntimeError("pubsub down")
                    err_job = _StubNewJob()
                    with self.assertRaisesRegex(RuntimeError, "pubsub down"):
                        view.form_valid(
                            types.SimpleNamespace(
                                save=lambda commit=False, obj=err_job: obj,
                                add_error=mock.MagicMock(),
                            )
                        )
                    self.assertEqual(
                        self.job_delete_calls,
                        [{"pk": 99, "user": stale_request_user, "status": "p"}],
                    )

                    # Cleanup failure must not mask the original dispatch error.
                    self.job_delete_calls.clear()
                    self.job_delete_side_effect = mock.MagicMock(
                        side_effect=OSError("db locked")
                    )
                    err_job2 = _StubNewJob()
                    with self.assertRaisesRegex(RuntimeError, "pubsub down"):
                        view.form_valid(
                            types.SimpleNamespace(
                                save=lambda commit=False, obj=err_job2: obj,
                                add_error=mock.MagicMock(),
                            )
                        )
                    self.assertEqual(
                        self.job_delete_calls,
                        [{"pk": 99, "user": stale_request_user, "status": "p"}],
                    )
                finally:
                    mod.c2.send_command.side_effect = None
                    self.job_delete_side_effect = None
                    locked_user.quota_amount = Decimal("10.00")


class ApplicationAndAsyncScopingTests(unittest.TestCase):
    """Verify applications.py and asyncview.py access controls."""

    def test_applications_admin_mixins_and_readonly_viewset(self):
        perms = _load_permissions("ofe_apps_scoping_perms")
        pkg = "ofe_apps_scoping_test"
        app_base_qs = _StubQuerySet(["app1"])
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
                    ModelViewSet=_StubModelViewSet,
                    ReadOnlyModelViewSet=_StubReadOnlyModelViewSet,
                    ViewSet=_StubViewSet,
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
                CustomInstallationApplicationForm=type("CustomInstallationApplicationForm", (), {}),
                SpackApplicationForm=type("SpackApplicationForm", (), {}),
                ContainerApplicationForm=type("ContainerApplicationForm", (), {}),
            ),
            f"{pkg}.models": _module(
                f"{pkg}.models",
                Application=types.SimpleNamespace(
                    objects=types.SimpleNamespace(all=lambda: app_base_qs)
                ),
                Cluster=type("Cluster", (), {}),
                CustomInstallationApplication=type("CustomInstallationApplication", (), {}),
                SpackApplication=type("SpackApplication", (), {}),
                ContainerApplication=type("ContainerApplication", (), {}),
            ),
            f"{pkg}.permissions": _module(
                f"{pkg}.permissions",
                ClusterAdminRequiredMixin=_StubClusterAdminRequiredMixin,
                is_cluster_admin=perms.is_cluster_admin,
                filter_applications_for_user=perms.filter_applications_for_user,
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
        mod = _load_file(
            f"{pkg}.views.applications", VIEWS_DIR / "applications.py", stubs
        )

        for cls in (
            mod.ApplicationCreateSelectView,
            mod.ApplicationCreateView,
            mod.CustomInstallationApplicationCreateView,
            mod.SpackApplicationCreateView,
            mod.ContainerApplicationCreateView,
            mod.ApplicationUpdateView,
            mod.ApplicationDeleteView,
            mod.ApplicationLogView,
            mod.ApplicationLogFileView,
            mod.BackendCustomAppInstall,
            mod.BackendSpackInstall,
        ):
            self.assertTrue(
                issubclass(cls, _StubClusterAdminRequiredMixin),
                f"{cls.__name__} must require ClusterAdminRequiredMixin",
            )

        self.assertTrue(issubclass(mod.ApplicationViewSet, _StubReadOnlyModelViewSet))
        vs = mod.ApplicationViewSet()
        normal = _StubUser(pk=3, is_authenticated=True)
        vs.request = types.SimpleNamespace(user=normal)
        qs = vs.get_queryset()
        self.assertEqual(qs.filters, [{"cluster__authorised_users": normal}])
        self.assertTrue(qs.distinct_called)

    def test_running_tasks_viewset_and_async_cluster_access(self):
        perms = _load_permissions("ofe_async_scoping_perms")
        pkg = "ofe_async_scoping_test"
        task_base_qs = _StubQuerySet(["t1"])
        auth_users = []

        def _sync_to_async(fn):
            async def _wrapper(*args, **kwargs):
                return fn(*args, **kwargs)

            return _wrapper

        def _cluster_filter(**kw):
            matched = kw.get("pk") == 1 and kw.get("authorised_users") in auth_users
            return types.SimpleNamespace(exists=lambda: matched)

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
                "django.views", generic=types.SimpleNamespace(View=_StubView)
            ),
            "rest_framework": _module(
                "rest_framework",
                viewsets=types.SimpleNamespace(
                    ModelViewSet=_StubModelViewSet,
                    ReadOnlyModelViewSet=_StubReadOnlyModelViewSet,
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
                Cluster=types.SimpleNamespace(
                    objects=types.SimpleNamespace(filter=_cluster_filter)
                ),
                Task=types.SimpleNamespace(
                    objects=types.SimpleNamespace(
                        all=lambda: task_base_qs,
                        none=lambda: task_base_qs.none(),
                        filter=lambda **kw: task_base_qs.filter(**kw),
                    )
                ),
            ),
            f"{pkg}.permissions": _module(
                f"{pkg}.permissions", is_cluster_admin=perms.is_cluster_admin
            ),
            f"{pkg}.serializers": _module(
                f"{pkg}.serializers", TaskSerializer=type("TaskSerializer", (), {})
            ),
            f"{pkg}.views": _package(f"{pkg}.views"),
        }
        mod = _load_file(f"{pkg}.views.asyncview", VIEWS_DIR / "asyncview.py", stubs)

        self.assertTrue(issubclass(mod.RunningTasksViewSet, _StubReadOnlyModelViewSet))
        vs = mod.RunningTasksViewSet()
        anon = _StubUser(is_authenticated=False, is_superuser=True)
        normal = _StubUser(pk=4, is_authenticated=True)
        admin = _StubUser(pk=5, is_authenticated=True, admin_role=True)

        vs.request = types.SimpleNamespace(user=anon)
        self.assertTrue(vs.get_queryset().none_called)
        vs.request = types.SimpleNamespace(user=normal)
        self.assertEqual(vs.get_queryset().filters, [{"owner": normal}])
        vs.request = types.SimpleNamespace(user=admin)
        self.assertIs(vs.get_queryset(), task_base_qs)

        bv = mod.BackendAsyncView()
        with self.assertRaises(_PermissionDenied):
            asyncio.run(bv.test_user_access_to_cluster(anon, 1))
        with self.assertRaises(_PermissionDenied):
            asyncio.run(bv.test_user_access_to_cluster(normal, 1))
        asyncio.run(bv.test_user_access_to_cluster(admin, 1))
        auth_users.append(normal)
        asyncio.run(bv.test_user_access_to_cluster(normal, 1))
        with self.assertRaises(_PermissionDenied):
            asyncio.run(bv.test_user_access_to_cluster(normal, 999))


class RegistriesContainersWorkbenchImagesVpcUsersTests(unittest.TestCase):
    """Verify scoping and admin enforcement across remaining OFE views."""

    def test_registries_and_containers_scoping_and_async_pull(self):
        perms = _load_permissions("ofe_reg_scoping_perms")
        pkg = "ofe_reg_scoping_test"

        class _DoesNotExist(Exception):
            pass

        reg_qs = _StubQuerySet(["r1"])
        cluster_qs = _StubQuerySet(["c1"])
        get_404_calls = []

        fake_ar_client = mock.MagicMock()

        def _fake_404(klass, **kw):
            get_404_calls.append((klass, kw))
            return types.SimpleNamespace(
                id=kw.get("id", 1),
                repository_id="repo-a",
                build_info=[],
                get_project_id=lambda: "proj-a",
                cluster=types.SimpleNamespace(
                    cloud_region="us-central1",
                    cloud_credential=types.SimpleNamespace(detail="{}"),
                ),
            )

        def _sync_to_async(fn):
            async def _wrapper(*args, **kwargs):
                return fn(*args, **kwargs)

            return _wrapper

        class _FakeBackendAsyncView(_StubView):
            async def test_user_is_cluster_admin(self, user):
                if not perms.is_cluster_admin(user):
                    raise _PermissionDenied()

            async def create_task(self, *args, **kwargs):
                return None

        reg_cls = types.SimpleNamespace(
            DoesNotExist=_DoesNotExist,
            objects=types.SimpleNamespace(all=lambda: reg_qs),
        )

        def _fake_redirect_to_login(url):
            return types.SimpleNamespace(redirect_to=url)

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
        stubs = {
            "asgiref": _package("asgiref"),
            "asgiref.sync": _module("asgiref.sync", sync_to_async=_sync_to_async),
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
            "django.contrib.auth.views": _module(
                "django.contrib.auth.views",
                redirect_to_login=_fake_redirect_to_login,
            ),
            "django.core": _package("django.core"),
            "django.core.exceptions": _module(
                "django.core.exceptions", PermissionDenied=_PermissionDenied
            ),
            "django.db": _module(
                "django.db",
                transaction=_module("django.db.transaction", atomic=mock.MagicMock()),
            ),
            "django.http": _module(
                "django.http",
                HttpResponseRedirect=lambda url: types.SimpleNamespace(url=url),
                JsonResponse=lambda payload, status=200, safe=True: types.SimpleNamespace(
                    payload=payload, status_code=status
                ),
                HttpResponse=lambda html: types.SimpleNamespace(html=html),
            ),
            "django.urls": _module(
                "django.urls", reverse=lambda name, **kw: f"/{name}/{kw}"
            ),
            "django.shortcuts": _module(
                "django.shortcuts",
                get_object_or_404=_fake_404,
                redirect=lambda *a, **kw: types.SimpleNamespace(redirected=True),
            ),
            "django.views": _package(
                "django.views", generic=generic_mod, View=_StubView
            ),
            "django.views.generic": generic_mod,
            "django.views.generic.edit": generic_edit_mod,
            "django.template": _package("django.template"),
            "django.template.loader": _module(
                "django.template.loader", render_to_string=lambda *a, **kw: "<tr/>"
            ),
            "google": _package("google"),
            "google.cloud": _package(
                "google.cloud",
                artifactregistry_v1=_module(
                    "google.cloud.artifactregistry_v1",
                    ArtifactRegistryClient=lambda credentials=None: fake_ar_client,
                ),
                secretmanager=_module("google.cloud.secretmanager"),
            ),
            "google.cloud.devtools": _module(
                "google.cloud.devtools",
                cloudbuild_v1=_module("google.cloud.devtools.cloudbuild_v1"),
            ),
            "google.oauth2": _module(
                "google.oauth2",
                service_account=_module(
                    "google.oauth2.service_account",
                    Credentials=types.SimpleNamespace(
                        from_service_account_info=lambda info: object()
                    ),
                ),
            ),
            "google.api_core": _module(
                "google.api_core",
                exceptions=_module(
                    "google.api_core.exceptions",
                    NotFound=type("NotFound", (Exception,), {}),
                    PermissionDenied=type("GCPPermissionDenied", (Exception,), {}),
                ),
            ),
            "google.protobuf": _module(
                "google.protobuf", duration_pb2=_module("google.protobuf.duration_pb2")
            ),
            pkg: _package(pkg),
            f"{pkg}.models": _module(
                f"{pkg}.models",
                ContainerRegistry=reg_cls,
                Cluster=types.SimpleNamespace(
                    objects=types.SimpleNamespace(all=lambda: cluster_qs)
                ),
            ),
            f"{pkg}.forms": _module(
                f"{pkg}.forms",
                ContainerRegistryForm=type("ContainerRegistryForm", (), {}),
                PullContainerForm=type("PullContainerForm", (), {}),
            ),
            f"{pkg}.permissions": _module(
                f"{pkg}.permissions",
                LoginRequiredMixin=_StubLoginRequiredMixin,
                ClusterAdminRequiredMixin=_StubClusterAdminRequiredMixin,
                filter_clusters_for_user=perms.filter_clusters_for_user,
                filter_registries_for_user=perms.filter_registries_for_user,
                is_cluster_admin=perms.is_cluster_admin,
            ),
            f"{pkg}.views": _package(f"{pkg}.views"),
            f"{pkg}.views.asyncview": _module(
                f"{pkg}.views.asyncview", BackendAsyncView=_FakeBackendAsyncView
            ),
            f"{pkg}.views.view_utils": _module(
                f"{pkg}.views.view_utils",
                container_images_cache={},
                RegistryDataHelper=lambda req, reg: types.SimpleNamespace(
                    get_data=lambda: ([], 0)
                ),
            ),
        }
        reg_mod = _load_file(
            f"{pkg}.views.registries", VIEWS_DIR / "registries.py", stubs
        )
        cont_mod = _load_file(
            f"{pkg}.views.containers", VIEWS_DIR / "containers.py", stubs
        )

        normal = _StubUser(pk=3, is_authenticated=True)
        anon = _StubUser(is_authenticated=False)

        for cls in (
            reg_mod.RegistryCreateView,
            reg_mod.RegistryUpdateView,
            reg_mod.RegistryDeleteView,
            cont_mod.DeleteContainerView,
        ):
            self.assertTrue(
                issubclass(cls, _StubClusterAdminRequiredMixin),
                f"{cls.__name__} must require ClusterAdminRequiredMixin",
            )

        list_view = reg_mod.RegistryListView()
        list_view.base_qs = reg_qs
        list_view.request = types.SimpleNamespace(user=normal)
        self.assertEqual(
            list_view.get_queryset().filters, [{"cluster__authorised_users": normal}]
        )
        ctx = list_view.get_context_data()
        self.assertEqual(ctx["cluster_list"].filters, [{"authorised_users": normal}])

        detail_view = reg_mod.RegistryDetailView()
        detail_view.base_qs = reg_qs
        detail_view.request = types.SimpleNamespace(user=normal)
        self.assertEqual(
            detail_view.get_queryset().filters, [{"cluster__authorised_users": normal}]
        )

        # RegistryContainersView & ContainerBuildStatusView scope registry lookups
        reg_mod.RegistryContainersView().get(
            types.SimpleNamespace(user=normal), registry_id=14
        )
        rc_qs, rc_kw = get_404_calls[-1]
        self.assertEqual(rc_qs.filters, [{"cluster__authorised_users": normal}])
        self.assertTrue(rc_qs.distinct_called)
        self.assertEqual(rc_kw, {"id": 14})

        cont_mod.ContainerBuildStatusView().get(
            types.SimpleNamespace(user=normal), registry_id=15
        )
        bs_qs, bs_kw = get_404_calls[-1]
        self.assertEqual(bs_qs.filters, [{"cluster__authorised_users": normal}])
        self.assertTrue(bs_qs.distinct_called)
        self.assertEqual(bs_kw, {"id": 15})

        # DeleteContainerView rejects cross-repo / cross-project / traversal package names
        del_view = cont_mod.DeleteContainerView()
        for bad_img in (
            "projects/other-proj/locations/us-central1/repositories/repo-a/dockerImages/pkg@sha256:abc",
            "projects/proj-a/locations/us-central1/repositories/other-repo/dockerImages/pkg@sha256:abc",
            "projects/proj-a/locations/us-central1/repositories/repo-a/dockerImages/a/b@sha256:abc",
            "projects/proj-a/locations/us-central1/repositories/repo-a/dockerImages/..@sha256:abc",
        ):
            with self.assertRaises(_PermissionDenied):
                del_view.post(types.SimpleNamespace(user=normal), 1, bad_img)
        fake_ar_client.delete_package.assert_not_called()

        valid_img = (
            "projects/proj-a/locations/us-central1/repositories/repo-a"
            "/dockerImages/my-pkg@sha256:abc"
        )
        del_view.post(types.SimpleNamespace(user=normal), 1, valid_img)
        fake_ar_client.delete_package.assert_called_once_with(
            name="projects/proj-a/locations/us-central1/repositories/repo-a/packages/my-pkg"
        )

        # PullToArtifactRegistryView inherits BackendAsyncView only, no custom dispatch
        self.assertTrue(
            issubclass(cont_mod.PullToArtifactRegistryView, _FakeBackendAsyncView)
        )
        self.assertFalse(
            issubclass(cont_mod.PullToArtifactRegistryView, _StubLoginRequiredMixin)
        )
        self.assertNotIn("dispatch", cont_mod.PullToArtifactRegistryView.__dict__)

        pull_view = cont_mod.PullToArtifactRegistryView()
        resp = asyncio.run(
            pull_view.post(types.SimpleNamespace(user=anon, POST={}), registry_id=12)
        )
        self.assertIsInstance(resp.redirect_to, str)
        self.assertIn("registry-detail", resp.redirect_to)

        with self.assertRaises(_PermissionDenied):
            asyncio.run(
                pull_view.post(
                    types.SimpleNamespace(user=normal, POST={}), registry_id=12
                )
            )

        # GetContainerImagesView preserves JSON 404 and scopes registry lookup
        img_filter_calls = []
        img_get_calls = []

        def _missing_get(**kw):
            img_get_calls.append(kw)
            raise _DoesNotExist()

        def _track_reg_filter(**kw):
            img_filter_calls.append(kw)
            return types.SimpleNamespace(
                distinct=lambda: types.SimpleNamespace(get=_missing_get)
            )

        reg_qs.filter = _track_reg_filter
        img_resp = cont_mod.GetContainerImagesView().get(
            types.SimpleNamespace(user=normal), registry_id=999
        )
        self.assertEqual(img_resp.status_code, 404)
        self.assertEqual(img_resp.payload, {"error": "Registry not found"})
        self.assertEqual(img_filter_calls, [{"cluster__authorised_users": normal}])
        self.assertEqual(img_get_calls, [{"id": 999}])

    def test_workbench_images_vpc_users_scoping_and_mixins(self):
        perms = _load_permissions("ofe_misc_scoping_perms")
        pkg = "ofe_misc_scoping_test"

        generic_mod = _module(
            "django.views.generic",
            ListView=_StubListView,
            DetailView=_StubDetailView,
            CreateView=_StubFormView,
            UpdateView=_StubFormView,
            TemplateView=_StubView,
            View=_StubView,
        )
        generic_edit_mod = _module(
            "django.views.generic.edit",
            CreateView=_StubFormView,
            UpdateView=_StubFormView,
            DeleteView=_StubFormView,
        )
        user_qs = _StubQuerySet(["u1"])
        wb_qs = _StubQuerySet(["w1"])
        stubs = {
            "asgiref": _package("asgiref"),
            "asgiref.sync": _module("asgiref.sync", sync_to_async=lambda fn: fn),
            "rest_framework": _package(
                "rest_framework",
                viewsets=_module(
                    "rest_framework.viewsets",
                    ReadOnlyModelViewSet=_StubReadOnlyModelViewSet,
                ),
            ),
            "rest_framework.permissions": _module(
                "rest_framework.permissions", IsAuthenticated=_StubIsAuthenticated
            ),
            "django": _package("django"),
            "django.conf": _module(
                "django.conf", settings=types.SimpleNamespace(MEDIA_ROOT="/tmp")
            ),
            "django.contrib": _package(
                "django.contrib", messages=_module("django.contrib.messages")
            ),
            "django.contrib.auth": _package("django.contrib.auth"),
            "django.contrib.auth.mixins": _module(
                "django.contrib.auth.mixins",
                LoginRequiredMixin=_StubLoginRequiredMixin,
                UserPassesTestMixin=_StubUserPassesTestMixin,
            ),
            "django.contrib.auth.views": _module(
                "django.contrib.auth.views", redirect_to_login=lambda *a, **kw: None
            ),
            "django.core": _package("django.core"),
            "django.core.exceptions": _module(
                "django.core.exceptions", PermissionDenied=_PermissionDenied
            ),
            "django.db": _package(
                "django.db", transaction=_module("django.db.transaction")
            ),
            "django.db.models": _module("django.db.models", Q=_StubQ),
            "django.forms": _module(
                "django.forms", inlineformset_factory=lambda *a, **kw: None
            ),
            "django.http": _module(
                "django.http",
                HttpResponseRedirect=type("HttpResponseRedirect", (), {}),
                JsonResponse=type("JsonResponse", (), {}),
            ),
            "django.shortcuts": _module(
                "django.shortcuts",
                get_object_or_404=lambda *a, **kw: None,
                redirect=lambda *a, **kw: None,
            ),
            "django.urls": _module(
                "django.urls", reverse=lambda *a, **kw: "/", reverse_lazy=lambda *a: "/"
            ),
            "django.views": _package("django.views", generic=generic_mod),
            "django.views.generic": generic_mod,
            "django.views.generic.edit": generic_edit_mod,
            pkg: _package(pkg),
            f"{pkg}.models": _module(
                f"{pkg}.models",
                Cluster=type("Cluster", (), {}),
                Credential=type("Credential", (), {}),
                Workbench=types.SimpleNamespace(
                    objects=types.SimpleNamespace(all=lambda: wb_qs)
                ),
                VirtualNetwork=types.SimpleNamespace(
                    objects=types.SimpleNamespace(all=lambda: _StubQuerySet())
                ),
                VirtualSubnet=types.SimpleNamespace(
                    objects=types.SimpleNamespace(all=lambda: _StubQuerySet())
                ),
                MountPoint=type("MountPoint", (), {}),
                WorkbenchMountPoint=type("WorkbenchMountPoint", (), {}),
                Filesystem=type("Filesystem", (), {}),
                FilesystemExport=type("FilesystemExport", (), {}),
                FilesystemImpl=type("FilesystemImpl", (), {}),
                StartupScript=types.SimpleNamespace(
                    objects=types.SimpleNamespace(
                        all=lambda: _StubQuerySet(),
                        filter=lambda **kw: _StubQuerySet().filter(**kw),
                    )
                ),
                Image=types.SimpleNamespace(
                    objects=types.SimpleNamespace(
                        all=lambda: _StubQuerySet(),
                        filter=lambda **kw: _StubQuerySet().filter(**kw),
                    )
                ),
                User=types.SimpleNamespace(
                    objects=types.SimpleNamespace(
                        all=lambda: user_qs,
                        none=lambda: user_qs.none(),
                        filter=lambda **kw: user_qs.filter(**kw),
                    )
                ),
            ),
            f"{pkg}.forms": _module(
                f"{pkg}.forms",
                WorkbenchForm=type("WorkbenchForm", (), {}),
                WorkbenchMountPointForm=type("WorkbenchMountPointForm", (), {}),
                StartupScriptForm=type("StartupScriptForm", (), {}),
                ImageForm=type("ImageForm", (), {}),
                ImageImportForm=type("ImageImportForm", (), {}),
                VPCForm=type("VPCForm", (), {}),
                VPCImportForm=type("VPCImportForm", (), {}),
                VirtualSubnetForm=type("VirtualSubnetForm", (), {}),
                UserUpdateForm=type("UserUpdateForm", (), {}),
                UserAdminUpdateForm=type("UserAdminUpdateForm", (), {}),
            ),
            f"{pkg}.serializers": _module(
                f"{pkg}.serializers",
                VirtualNetworkSerializer=type("VirtualNetworkSerializer", (), {}),
                VirtualSubnetSerializer=type("VirtualSubnetSerializer", (), {}),
                UserSerializer=type("UserSerializer", (), {}),
            ),
            f"{pkg}.permissions": _module(
                f"{pkg}.permissions",
                SuperUserRequiredMixin=_StubSuperUserRequiredMixin,
                ClusterAdminRequiredMixin=_StubClusterAdminRequiredMixin,
                ClusterAdminPermission=_StubClusterAdminPermission,
                is_cluster_admin=perms.is_cluster_admin,
            ),
            f"{pkg}.cluster_manager": _package(
                f"{pkg}.cluster_manager",
                cloud_info=_module(
                    f"{pkg}.cluster_manager.cloud_info",
                    get_region_zone_info=lambda *a: {},
                ),
            ),
            f"{pkg}.cluster_manager.workbenchinfo": _module(
                f"{pkg}.cluster_manager.workbenchinfo",
                WorkbenchInfo=type("WorkbenchInfo", (), {}),
            ),
            f"{pkg}.cluster_manager.image": _module(
                f"{pkg}.cluster_manager.image",
                ImageBackend=type("ImageBackend", (), {}),
            ),
            f"{pkg}.cluster_manager.cloud_info": _module(
                f"{pkg}.cluster_manager.cloud_info",
                get_region_zone_info=lambda *a: {},
            ),
            f"{pkg}.cluster_manager.image_import": _module(
                f"{pkg}.cluster_manager.image_import"
            ),
            f"{pkg}.cluster_manager.vpc": _module(
                f"{pkg}.cluster_manager.vpc",
                create_subnet=lambda *a: None,
                delete_subnet=lambda *a: None,
                create_vpc=lambda *a: None,
                start_vpc=lambda *a: None,
                destroy_vpc=lambda *a: None,
            ),
            f"{pkg}.views": _package(f"{pkg}.views"),
            f"{pkg}.views.asyncview": _module(
                f"{pkg}.views.asyncview",
                BackendAsyncView=type("BackendAsyncView", (_StubView,), {}),
            ),
        }

        wb_mod = _load_file(
            f"{pkg}.views.workbench", VIEWS_DIR / "workbench.py", stubs
        )
        img_mod = _load_file(f"{pkg}.views.images", VIEWS_DIR / "images.py", stubs)
        vpc_mod = _load_file(f"{pkg}.views.vpc", VIEWS_DIR / "vpc.py", stubs)
        usr_mod = _load_file(f"{pkg}.views.users", VIEWS_DIR / "users.py", stubs)

        anon = _StubUser(is_authenticated=False, is_superuser=True)
        normal = _StubUser(pk=6, is_authenticated=True)
        superuser = _StubUser(pk=1, is_authenticated=True, is_superuser=True)

        # Workbench mixins and queryset scoping
        for cls in (
            wb_mod.WorkbenchCreateView1,
            wb_mod.WorkbenchCreateView2,
            wb_mod.WorkbenchUpdate,
            wb_mod.WorkbenchDeleteView,
            wb_mod.WorkbenchDestroyView,
        ):
            self.assertTrue(
                issubclass(cls, _StubClusterAdminRequiredMixin),
                f"{cls.__name__} must require ClusterAdminRequiredMixin",
            )

        wb_detail = wb_mod.WorkbenchDetailView()
        wb_detail.base_qs = wb_qs
        wb_detail.request = types.SimpleNamespace(user=anon)
        self.assertTrue(wb_detail.get_queryset().none_called)
        wb_detail.request = types.SimpleNamespace(user=superuser)
        self.assertIs(wb_detail.get_queryset(), wb_qs)
        wb_detail.request = types.SimpleNamespace(user=normal)
        scoped_wb = wb_detail.get_queryset()
        self.assertTrue(scoped_wb.distinct_called)
        self.assertEqual(
            scoped_wb.args_filters[0].children,
            [{"owner": normal}, {"trusted_user": normal}],
        )

        # Images mixins and superuser support
        for cls in (
            img_mod.StartupScriptCreateView,
            img_mod.ImageCreateView,
            img_mod.ImageImportView,
            img_mod.BackendListRegions,
        ):
            self.assertTrue(
                issubclass(cls, _StubClusterAdminRequiredMixin),
                f"{cls.__name__} must require ClusterAdminRequiredMixin",
            )
        for cls in (img_mod.StartupScriptDeleteView, img_mod.ImageDeleteView):
            self.assertTrue(
                issubclass(cls, _StubSuperUserRequiredMixin),
                f"{cls.__name__} must require SuperUserRequiredMixin",
            )

        img_list = img_mod.ImagesListView()
        img_list.request = types.SimpleNamespace(user=normal)
        scripts_qs, images_qs = img_list.get_queryset()
        self.assertTrue(scripts_qs.distinct_called)
        self.assertTrue(images_qs.distinct_called)
        self.assertEqual(
            scripts_qs.filters, [{"owner": normal}, {"authorised_users": normal}]
        )
        self.assertEqual(
            images_qs.filters, [{"owner": normal}, {"authorised_users": normal}]
        )

        img_detail = img_mod.ImageDetailView()
        img_detail.request = types.SimpleNamespace(user=anon)
        anon_img = types.SimpleNamespace(
            owner=normal,
            authorised_users=_StubQuerySet([], exists_val=True),
        )
        self.assertFalse(img_detail.is_admin_or_authorized_user(anon_img))

        img_detail.request = types.SimpleNamespace(user=superuser)
        other_auth_calls = []

        def _make_auth_qs(exists_val):
            qs = _StubQuerySet([], exists_val=exists_val)
            orig_filter = qs.filter

            def _tracked_filter(*args, **kw):
                other_auth_calls.append(kw)
                return orig_filter(*args, **kw)

            qs.filter = _tracked_filter
            return qs

        other_img = types.SimpleNamespace(
            owner=normal,
            authorised_users=_make_auth_qs(False),
        )
        self.assertTrue(img_detail.is_admin_or_authorized_user(other_img))

        other_user = _StubUser(pk=99, is_authenticated=True)
        img_detail.request = types.SimpleNamespace(user=other_user)
        self.assertFalse(img_detail.is_admin_or_authorized_user(other_img))
        self.assertEqual(other_auth_calls[-1], {"pk": other_user.pk})
        authorized_img = types.SimpleNamespace(
            owner=normal,
            authorised_users=_make_auth_qs(True),
        )
        self.assertTrue(img_detail.is_admin_or_authorized_user(authorized_img))
        self.assertEqual(other_auth_calls[-1], {"pk": other_user.pk})

        # VPCViewSet / VirtualSubnetViewSet require ClusterAdminPermission
        self.assertEqual(
            tuple(vpc_mod.VPCViewSet.permission_classes),
            (_StubIsAuthenticated, _StubClusterAdminPermission),
        )
        self.assertEqual(
            tuple(vpc_mod.VirtualSubnetViewSet.permission_classes),
            (_StubIsAuthenticated, _StubClusterAdminPermission),
        )

        # UserViewSet scopes non-admins to self and rejects anonymous
        usr_vs = usr_mod.UserViewSet()
        usr_vs.request = types.SimpleNamespace(user=anon)
        self.assertTrue(usr_vs.get_queryset().none_called)
        usr_vs.request = types.SimpleNamespace(user=normal)
        self.assertEqual(usr_vs.get_queryset().filters, [{"pk": normal.pk}])
        usr_vs.request = types.SimpleNamespace(user=superuser)
        self.assertEqual(usr_vs.get_queryset().filters, [])


if __name__ == "__main__":
    unittest.main()
