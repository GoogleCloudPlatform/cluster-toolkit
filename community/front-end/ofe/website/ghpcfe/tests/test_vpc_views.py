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

"""A network's deploys and destroys cannot overlap, its subnets keep their
own deployed state, and its subnets are edited only while that is safe.

Importable without Django: views/vpc.py and signals.py are loaded with
stubbed imports.
"""

import asyncio
import contextlib
import importlib.util
import sys
import types
import unittest
from pathlib import Path
from unittest import mock

GHPCFE_DIR = Path(__file__).resolve().parents[1]
PKG = "ofe_vpc_views"


def _cls(name):
    """A distinct empty base class, as views mix several in."""
    return type(name, (), {"__init__": lambda self, *a, **kw: None})


class _RestrictedError(Exception):
    pass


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


def _load(name, path, stubs):
    with mock.patch.dict(sys.modules, stubs):
        spec = importlib.util.spec_from_file_location(name, path)
        mod = importlib.util.module_from_spec(spec)
        sys.modules[name] = mod
        spec.loader.exec_module(mod)
    return mod


def _load_modules():
    messages = _module(
        "django.contrib.messages", ERROR=40, error=mock.MagicMock(),
        add_message=mock.MagicMock(), success=mock.MagicMock(),
    )
    generic = _module("django.views.generic", ListView=_cls("ListView"),
                      DetailView=_cls("DetailView"), TemplateView=_cls("TemplateView"))
    cluster_manager_vpc = _module(
        f"{PKG}.cluster_manager.vpc",
        **{name: mock.MagicMock(name=name) for name in (
            "create_vpc", "start_vpc", "destroy_vpc",
            "destroy_blocked_by_psa", "get_log_file",
            "refuse_unmanageable",
        )},
    )
    models = _module(
        f"{PKG}.models",
        **{name: mock.MagicMock(name=name) for name in (
            "Credential", "VirtualNetwork", "VirtualSubnet", "Cluster",
            "Workbench", "Filesystem",
        )},
    )
    stubs = {
        "asgiref": _package("asgiref"),
        "asgiref.sync": _module("asgiref.sync",
                                sync_to_async=_sync_to_async),
        "rest_framework": _package(
            "rest_framework",
            viewsets=_module("rest_framework.viewsets",
                             ReadOnlyModelViewSet=_cls("ReadOnlyModelViewSet")),
        ),
        "rest_framework.permissions": _module(
            "rest_framework.permissions", IsAuthenticated=_cls("IsAuthenticated")),
        "django": _package("django"),
        "django.shortcuts": _module(
            "django.shortcuts",
            redirect=lambda *a, **kw: ("redirect", a),
            get_object_or_404=mock.MagicMock(),
        ),
        "django.contrib": _package("django.contrib", messages=messages),
        "django.contrib.messages": messages,
        "django.contrib.auth": _package("django.contrib.auth"),
        "django.contrib.auth.views": _module(
            "django.contrib.auth.views", redirect_to_login=mock.MagicMock()),
        "django.http": _module(
            "django.http", HttpResponseRedirect=lambda url: ("redirect", url)),
        "django.urls": _module(
            "django.urls", reverse=lambda name, **kw: name,
            reverse_lazy=lambda name, **kw: name,
        ),
        "django.db": _package(
            "django.db",
            transaction=types.SimpleNamespace(
                atomic=contextlib.nullcontext),
        ),
        "django.db.models": _module(
            "django.db.models", RestrictedError=_RestrictedError),
        "django.db.models.signals": _module(
            "django.db.models.signals", pre_save=None, post_delete=None,
            post_save=None,
        ),
        "django.dispatch": _module(
            "django.dispatch", receiver=lambda *a, **kw: (lambda fn: fn)),
        "django.forms": _module("django.forms",
                                inlineformset_factory=mock.MagicMock()),
        "django.views": _package("django.views", generic=generic),
        "django.views.generic": generic,
        "django.views.generic.edit": _module(
            "django.views.generic.edit", CreateView=_cls("CreateView"), UpdateView=_cls("UpdateView"),
            DeleteView=_cls("DeleteView"),
        ),
        PKG: _package(PKG),
        f"{PKG}.models": models,
        f"{PKG}.forms": _module(
            f"{PKG}.forms", VPCForm=_cls("VPCForm"), VPCImportForm=_cls("VPCImportForm"),
            VirtualSubnetForm=_cls("VirtualSubnetForm"),
        ),
        f"{PKG}.cluster_manager": _package(
            f"{PKG}.cluster_manager", cloud_info=mock.MagicMock()),
        f"{PKG}.cluster_manager.vpc": cluster_manager_vpc,
        f"{PKG}.views": _package(f"{PKG}.views"),
        f"{PKG}.views.view_utils": _module(
            f"{PKG}.views.view_utils", LocalFile=_cls("LocalFile"),
            StreamingFileView=_cls("StreamingFileView"),
        ),
        f"{PKG}.views.asyncview": _module(
            f"{PKG}.views.asyncview", BackendAsyncView=_cls("BackendAsyncView")),
        f"{PKG}.serializers": _module(
            f"{PKG}.serializers", VirtualNetworkSerializer=_cls("VirtualNetworkSerializer"),
            VirtualSubnetSerializer=_cls("VirtualSubnetSerializer"),
        ),
        f"{PKG}.permissions": _module(
            f"{PKG}.permissions", ClusterAdminPermission=_cls("ClusterAdminPermission"),
            SuperUserRequiredMixin=_cls("SuperUserRequiredMixin"),
        ),
    }
    signals = _load(f"{PKG}.signals", GHPCFE_DIR / "signals.py", stubs)
    stubs[f"{PKG}.signals"] = signals
    views = _load(f"{PKG}.views.vpc", GHPCFE_DIR / "views" / "vpc.py", stubs)
    return signals, views


signals, vpc_views = _load_modules()


class _Subnets:
    """vpc.subnets: the subnet rows, each with a save() that records it."""

    def __init__(self, *subnets):
        self.rows = list(subnets)

    def all(self):
        return list(self.rows)


def _subnet(name, cloud_state, cloud_id):
    sn = types.SimpleNamespace(name=name, cloud_state=cloud_state,
                               cloud_id=cloud_id)
    sn.save = mock.MagicMock()
    return sn


class _Network:
    """A VirtualNetwork row: objects.filter(pk, cloud_state).update() is a
    compare-and-set on its stored state."""

    def __init__(self, cloud_state, *subnets, is_managed=True, pk=7):
        self.pk = self.id = pk
        self.name = "net"
        self.stored = cloud_state
        self.cloud_state = cloud_state
        self.is_managed = is_managed
        self.cloud_id = "net-abc123"
        self.cloud_credential = types.SimpleNamespace(detail="{}")
        self.subnets = _Subnets(*subnets)
        self.saved = []

    def refresh_from_db(self):
        self.cloud_state = self.stored

    def save(self):
        self.stored = self.cloud_state
        self.saved.append(self.cloud_state)
        signals.sync_subnet_states(self)

    @property
    def objects(self):
        network = self

        class _Filtered:
            def __init__(self, cloud_state):
                self.cloud_state = cloud_state

            def update(self, cloud_state):
                if network.stored != self.cloud_state:
                    return 0
                network.stored = cloud_state
                return 1

        return types.SimpleNamespace(
            filter=lambda pk, cloud_state: _Filtered(cloud_state),
            get=lambda pk: network,
        )


class SubnetStateTests(unittest.TestCase):
    """A subnet follows its network except where that would misstate it."""

    def test_states(self):
        cases = [
            # (network state, subnet state, deployed, expected)
            ("cm", "m", True, "m"),    # re-apply leaves a live subnet usable
            ("um", "m", True, "m"),    # ...and a failed one does too
            ("cm", "nm", False, "cm"),  # a new subnet is being created
            ("um", "cm", True, "um"),  # its deploy failed
            ("m", "nm", False, "nm"),  # never deployed is never "m"
            ("um", "nm", False, "nm"),
            ("dm", "nm", False, "nm"),
            ("m", "cm", True, "m"),
            ("dm", "m", True, "dm"),   # not offered while destroyed
            ("xm", "m", True, "xm"),
            ("nm", "nm", False, "nm"),
            ("i", "i", True, "i"),
        ]
        for vpc_state, sn_state, deployed, expected in cases:
            with self.subTest(vpc=vpc_state, subnet=sn_state,
                              deployed=deployed):
                sn = _subnet("s", sn_state, "s-1" if deployed else None)
                self.assertEqual(
                    signals.subnet_cloud_state(vpc_state, sn), expected)

    def test_failed_reapply_keeps_live_subnets_deployed(self):
        live = _subnet("live", "m", "net-live")
        new = _subnet("new", "nm", None)
        vpc = _Network("m", live, new)
        with mock.patch.object(vpc_views, "VirtualNetwork", vpc):
            self.assertTrue(vpc_views._claim_vpc(vpc, "cm"))
        self.assertEqual((live.cloud_state, new.cloud_state), ("m", "cm"))
        new.cloud_id = "net-new"   # start_vpc names it before deploying
        vpc.cloud_state = "um"     # ...which then fails
        vpc.save()
        self.assertEqual((live.cloud_state, new.cloud_state), ("m", "um"))

    def test_saving_a_deployed_network_does_not_deploy_new_subnets(self):
        new = _subnet("new", "nm", None)
        vpc = _Network("m", _subnet("live", "m", "net-live"), new)
        vpc.save()   # e.g. VPCUpdateView
        self.assertEqual(new.cloud_state, "nm")
        new.save.assert_not_called()


class ClaimTests(unittest.TestCase):
    """Only one deploy or destroy runs on a network at a time."""

    def test_busy_or_unmanaged_states_are_not_claimed(self):
        for state in ("cm", "dm", "xm", "i"):
            with self.subTest(state=state):
                vpc = _Network(state)
                with mock.patch.object(vpc_views, "VirtualNetwork", vpc):
                    self.assertFalse(vpc_views._claim_vpc(vpc, "cm"))
                self.assertEqual(vpc.stored, state)

    def test_second_claim_on_the_same_read_loses(self):
        first = _Network("m")
        # A double click: both requests read the network as "m".
        stale = types.SimpleNamespace(pk=first.pk, cloud_state="m")
        with mock.patch.object(vpc_views, "VirtualNetwork", first):
            self.assertTrue(vpc_views._claim_vpc(first, "cm"))
            self.assertFalse(vpc_views._claim_vpc(stale, "dm"))
        self.assertEqual(first.stored, "cm")

    def test_destroy_claim_hides_deployed_subnets_only(self):
        live = _subnet("live", "m", "net-live")
        new = _subnet("new", "nm", None)
        vpc = _Network("m", live, new)
        with mock.patch.object(vpc_views, "VirtualNetwork", vpc):
            self.assertTrue(vpc_views._claim_vpc(vpc, "dm"))
        self.assertEqual((live.cloud_state, new.cloud_state), ("dm", "nm"))

    def test_claim_is_released_if_its_task_cannot_start(self):
        vpc = _Network("m")
        view = types.SimpleNamespace(
            create_task=mock.AsyncMock(side_effect=RuntimeError("no token")))
        with mock.patch.object(vpc_views, "VirtualNetwork", vpc):
            self.assertTrue(vpc_views._claim_vpc(vpc, "cm"))
            with self.assertRaises(RuntimeError):
                asyncio.run(vpc_views._start_vpc_task(
                    view, "Start VPC", vpc.pk, "cm", "m", vpc))
        self.assertEqual(vpc.stored, "m")

    def test_unmanageable_network_keeps_its_state(self):
        # A pre-gcluster (legacy Terraform) network stays usable by
        # clusters and filesystems when Apply or Destroy is refused.
        for view_cls in (vpc_views.BackendStartVPC,
                         vpc_views.BackendDestroyVPC):
            with self.subTest(view=view_cls.__name__):
                vpc = _Network("m")
                vpc.in_use = lambda: False
                view = view_cls()
                view.request = object()
                with mock.patch.object(vpc_views, "VirtualNetwork", vpc), \
                        mock.patch.object(vpc_views, "refuse_unmanageable",
                                          return_value="legacy"):
                    self.assertIsNone(asyncio.run(view.get_orm(vpc.pk)))
                self.assertEqual(vpc.stored, "m")


class UpdateViewTests(unittest.TestCase):

    def test_editing_a_managed_network_keeps_its_subnets(self):
        # The form's subnet choices are an imported network's; a managed
        # network has none selected, which must not delete its subnets.
        for state in ("nm", "m", "um"):
            with self.subTest(state=state):
                sn = _subnet("sa", "m", "net-sa")
                sn.delete = mock.MagicMock()
                vpc = _Network(state, sn)
                form = types.SimpleNamespace(
                    save=lambda commit=True, v=vpc: v,
                    cleaned_data={"subnets": []},
                )
                view = vpc_views.VPCUpdateView()
                view.request = object()
                view.kwargs = {"pk": vpc.pk}
                with mock.patch.object(vpc_views, "VirtualNetwork", vpc):
                    view.form_valid(form)
                sn.delete.assert_not_called()


class DeleteViewTests(unittest.TestCase):

    def test_refused_while_in_use_or_busy(self):
        for in_use, state in ((True, "xm"), (False, "cm"), (False, "dm")):
            with self.subTest(in_use=in_use, state=state):
                vpc = _Network(state)
                vpc.in_use = lambda u=in_use: u
                vpc.delete = mock.MagicMock()
                view = vpc_views.VPCDeleteView()
                view.request = object()
                view.kwargs = {"pk": vpc.pk}
                with mock.patch.object(vpc_views, "VirtualNetwork", vpc):
                    view.form_valid(object())
                vpc.delete.assert_not_called()


class _Formset:
    def __init__(self, new=(), changed=(), deleted=()):
        self.new_objects = list(new)
        self.changed_objects = [(o, []) for o in changed]
        self.deleted_objects = list(deleted)

    def is_valid(self):
        return True

    def save(self, commit=True):
        pass


def _row(pk):
    row = types.SimpleNamespace(pk=pk)
    row.save = mock.MagicMock()
    row.delete = mock.MagicMock()
    return row


class SubnetEditTests(unittest.TestCase):

    def _view(self):
        view = vpc_views.VirtualSubnetView()
        view.request = types.SimpleNamespace(POST={})
        view.render_to_response = mock.MagicMock(return_value="form")
        return view

    def test_refused_unless_managed_idle_and_deployable(self):
        cases = [
            (_Network("m", is_managed=False), None),
            (_Network("cm"), None),
            (_Network("dm"), None),
            (_Network("xm"), None),
            (_Network("m"), "legacy"),
        ]
        for vpc, reason in cases:
            with self.subTest(state=vpc.cloud_state, managed=vpc.is_managed,
                              reason=reason), \
                    mock.patch.object(vpc_views, "refuse_unmanageable",
                                      return_value=reason):
                self.assertIsNotNone(self._view()._refuse(vpc))
        for state in ("nm", "m", "um"):
            with self.subTest(state=state), \
                    mock.patch.object(vpc_views, "refuse_unmanageable",
                                      return_value=None):
                self.assertIsNone(self._view()._refuse(_Network(state)))

    def _post(self, vpc, formset, remaining):
        view = self._view()
        rows = mock.MagicMock()
        rows.filter.return_value.exclude.return_value.count.return_value = (
            remaining)
        with mock.patch.object(vpc_views, "VirtualNetwork", vpc), \
                mock.patch.object(vpc_views, "VirtualSubnet",
                                  types.SimpleNamespace(objects=rows)), \
                mock.patch.object(vpc_views, "refuse_unmanageable",
                                  return_value=None), \
                mock.patch.object(view, "get_formset",
                                  return_value=lambda **kw: formset):
            return view.post(vpc_id=vpc.pk)

    def test_last_subnet_of_a_deployed_network_is_kept(self):
        vpc = _Network("m")
        last = _row(1)
        self.assertEqual(
            self._post(vpc, _Formset(deleted=[last]), remaining=0), "form")
        last.delete.assert_not_called()

    def test_subnet_in_use_is_not_deleted_and_nothing_is_saved(self):
        vpc = _Network("m")
        new, used = _row(None), _row(2)
        used.delete.side_effect = _RestrictedError("in use")
        vpc_views.messages.error.reset_mock()
        result = self._post(vpc, _Formset(new=[new], deleted=[used]),
                            remaining=1)
        # Shown on the form, not a server error; the transaction rolls
        # back the new subnet saved before it.
        self.assertEqual(result, "form")
        self.assertIn("still uses",
                      vpc_views.messages.error.call_args.args[1])


if __name__ == "__main__":
    unittest.main()
