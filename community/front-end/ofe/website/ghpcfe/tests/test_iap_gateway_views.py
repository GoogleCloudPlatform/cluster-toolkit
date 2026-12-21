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

"""Only one deploy or destroy of an IAP gateway runs at a time, and a
gateway's record is deleted only when nothing of it is in the cloud.

Importable without Django: views/iap_gateways.py is loaded with stubbed
imports.
"""

import asyncio
import importlib.util
import sys
import types
import unittest
from pathlib import Path
from unittest import mock

GHPCFE_DIR = Path(__file__).resolve().parents[1]
PKG = "ofe_iap_views"


def _cls(name):
    return type(name, (), {"__init__": lambda self, *a, **kw: None})


def _module(name, **attrs):
    mod = types.ModuleType(name)
    mod.__dict__.update(attrs)
    return mod


def _package(name, **attrs):
    mod = _module(name, **attrs)
    mod.__path__ = []
    return mod


def _sync_to_async(fn):
    async def run(*args, **kwargs):
        return fn(*args, **kwargs)
    return run


class _DeleteView:
    def __init__(self, *a, **kw):
        pass

    def form_valid(self, form):
        self.object.deleted = True
        return "deleted"


def _load():
    messages = _module("django.contrib.messages", error=mock.MagicMock(),
                       success=mock.MagicMock())
    generic = _module("django.views.generic", ListView=_cls("ListView"),
                      DetailView=_cls("DetailView"), View=_cls("View"))
    stubs = {
        "asgiref": _package("asgiref"),
        "asgiref.sync": _module("asgiref.sync", sync_to_async=_sync_to_async),
        "django": _package("django"),
        "django.contrib": _package("django.contrib", messages=messages),
        "django.contrib.messages": messages,
        "django.contrib.auth": _package("django.contrib.auth"),
        "django.contrib.auth.views": _module(
            "django.contrib.auth.views", redirect_to_login=mock.MagicMock()),
        "django.core": _package("django.core"),
        "django.core.exceptions": _module(
            "django.core.exceptions",
            PermissionDenied=type("PermissionDenied", (Exception,), {})),
        "django.http": _module(
            "django.http", HttpResponseRedirect=lambda url: ("redirect", url),
            JsonResponse=dict),
        "django.shortcuts": _module("django.shortcuts",
                                    get_object_or_404=mock.MagicMock()),
        "django.urls": _module("django.urls",
                               reverse=lambda name, **kw: name),
        "django.views": _package("django.views", generic=generic),
        "django.views.generic": generic,
        "django.views.generic.edit": _module(
            "django.views.generic.edit", CreateView=_cls("CreateView"),
            DeleteView=_DeleteView),
        PKG: _package(PKG),
        f"{PKG}.cluster_manager": _package(f"{PKG}.cluster_manager"),
        f"{PKG}.cluster_manager.cloud_info": mock.MagicMock(),
        f"{PKG}.cluster_manager.iap_gateway": _module(
            f"{PKG}.cluster_manager.iap_gateway", BUSY=("c", "u", "t"),
            IAPGatewayInfo=mock.MagicMock(), get_log_file=mock.MagicMock()),
        f"{PKG}.forms": _module(f"{PKG}.forms", IAPGatewayForm=object),
        f"{PKG}.models": _module(f"{PKG}.models", Credential=object,
                                 IAPGateway=mock.MagicMock()),
        f"{PKG}.permissions": _module(
            f"{PKG}.permissions",
            SuperUserRequiredMixin=_cls("SuperUserRequiredMixin")),
        f"{PKG}.views": _package(f"{PKG}.views"),
        f"{PKG}.views.asyncview": _module(
            f"{PKG}.views.asyncview",
            BackendAsyncView=_cls("BackendAsyncView")),
        f"{PKG}.views.view_utils": _module(
            f"{PKG}.views.view_utils", LocalFile=object,
            StreamingFileView=_cls("StreamingFileView")),
    }
    name = f"{PKG}.views.iap_gateways"
    with mock.patch.dict(sys.modules, stubs):
        spec = importlib.util.spec_from_file_location(
            name, GHPCFE_DIR / "views" / "iap_gateways.py")
        mod = importlib.util.module_from_spec(spec)
        sys.modules[name] = mod
        spec.loader.exec_module(mod)
    return mod


views = _load()


class _Gateway:
    """A gateway row: objects.filter(pk, status).update() is a
    compare-and-set on its stored status."""

    def __init__(self, status):
        self.pk = 4
        self.status = self.stored = status
        self.deleted = False

    def refresh_from_db(self):
        self.status = self.stored

    def get_status_display(self):
        return self.status

    @property
    def objects(self):
        gateway = self

        class _Filtered:
            def __init__(self, status):
                self.status = status

            def update(self, status):
                if gateway.stored != self.status:
                    return 0
                gateway.stored = status
                return 1

        return types.SimpleNamespace(
            get=lambda pk: gateway,
            filter=lambda pk, status: _Filtered(status))


class ClaimTests(unittest.TestCase):

    def _claim(self, view_cls, gateway):
        view = view_cls()
        view.request = object()
        with mock.patch.object(views, "IAPGateway", gateway):
            return asyncio.run(view.get_orm(gateway.pk))

    def test_deploy_and_destroy_start_only_from_their_states(self):
        cases = {
            views.BackendDeployIAPGateway: ("ne", "c"),
            views.BackendDestroyIAPGateway: ("re", "t"),
        }
        for view_cls, (allowed, claimed) in cases.items():
            for status in "ncrute d".replace(" ", ""):
                with self.subTest(view=view_cls.__name__, status=status):
                    gateway = _Gateway(status)
                    result = self._claim(view_cls, gateway)
                    if status in allowed:
                        self.assertEqual(result, (gateway,))
                        self.assertEqual(gateway.stored, claimed)
                    else:
                        self.assertIsNone(result)
                        self.assertEqual(gateway.stored, status)

    def test_a_second_click_on_the_same_read_loses(self):
        gateway = _Gateway("n")
        self.assertIsNotNone(self._claim(views.BackendDeployIAPGateway,
                                         gateway))
        stale = _Gateway("n")
        stale.stored = gateway.stored   # the first claim's "c"
        self.assertIsNone(self._claim(views.BackendDeployIAPGateway, stale))


class DeleteTests(unittest.TestCase):

    def test_record_deleted_only_with_nothing_in_the_cloud(self):
        for status in "ncrute d".replace(" ", ""):
            with self.subTest(status=status):
                view = views.IAPGatewayDeleteView()
                view.request = object()
                view.object = _Gateway(status)
                view.form_valid(None)
                self.assertEqual(view.object.deleted, status in "nd")


if __name__ == "__main__":
    unittest.main()
