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

"""An IAP gateway's load balancer follows its project's routes, never
routes to a backend service about to be deleted, and reports its apps'
health and DNS.

Importable without Django: cluster_manager/iap_gateway.py is loaded with
stubbed imports.
"""

import importlib.util
import sys
import tempfile
import types
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path
from unittest import mock

GHPCFE_DIR = Path(__file__).resolve().parents[1]
PKG = "ofe_iap_gateway"


def _module(name, **attrs):
    mod = types.ModuleType(name)
    mod.__dict__.update(attrs)
    return mod


def _package(name, **attrs):
    mod = _module(name, **attrs)
    mod.__path__ = []
    return mod


class _Routes:
    """IAPRoute.objects over a list of rows."""

    def __init__(self):
        self.rows = []

    def _matching(self, rows, **kw):
        out = []
        for row in rows:
            ok = True
            for key, value in kw.items():
                if key.endswith("__in"):
                    ok &= getattr(row, key[:-4]) in value
                else:
                    ok &= getattr(row, key) == value
            if ok:
                out.append(row)
        return out

    def filter(self, **kw):
        return _RouteQuery(self, self._matching(self.rows, **kw))

    def update_or_create(self, defaults, **kw):
        found = self._matching(self.rows, **kw)
        row = found[0] if found else _Route(**kw)
        for key, value in defaults.items():
            setattr(row, key, value)
        if not found:
            self.rows.append(row)
        return row, not found


class _RouteQuery:
    def __init__(self, store, rows):
        self.store, self.rows = store, rows

    def exclude(self, **kw):
        drop = self.store._matching(self.rows, **kw)
        return _RouteQuery(self.store, [r for r in self.rows if r not in drop])

    def order_by(self, field):
        return sorted(self.rows, key=lambda r: getattr(r, field))

    def exists(self):
        return bool(self.rows)

    def delete(self):
        for row in self.rows:
            self.store.rows.remove(row)
        return len(self.rows), {}


class _Route:
    def __init__(self, project_id, name, owner=None, backend_service="",
                 title="", link="", path="/", install_seconds=None):
        self.project_id, self.name, self.owner = project_id, name, owner
        self.backend_service, self.title, self.link = backend_service, title, link
        self.path, self.install_seconds = path, install_seconds

    def url(self, gateway):
        return f"https://{gateway.hostname(self.name)}{self.path}"


class _Gateway:
    """An IAPGateway row; save() records each update."""

    STATUS = {"n": "Not yet deployed", "r": "Ready", "e": "Failed",
              "c": "Creating certificate", "u": "Updating routes"}

    def __init__(self, status="r", deployed=(), project_id="proj"):
        self.id = 4
        self.project_id = project_id
        self.domain = "apps.example.com"
        self.address = "203.0.113.7"
        self.status = status
        self.cloud_state = "m" if status == "r" else "nm"
        self.deployed_routes = list(deployed)
        self.certificate_dns_record = ""
        self.cloud_credential = types.SimpleNamespace(detail="{}")
        self.saves = []

    def save(self, update_fields):
        self.saves.append({f: getattr(self, f) for f in update_fields})

    def refresh_from_db(self):
        pass

    def get_status_display(self):
        return self.STATUS[self.status]

    def hostname(self, name):
        return f"{name}.{self.domain}"

    def dns_records(self):
        return [{"name": f"*.{self.domain}.", "type": "A",
                 "data": self.address},
                {"name": "_acme-challenge.apps.example.com.", "type": "CNAME",
                 "data": "abc.authorize.certificatemanager.goog."}]

    def __str__(self):
        return f"IAP gateway '{self.domain}'"


def _load():
    utils = _module(
        f"{PKG}.cluster_manager.utils",
        GCLUSTER_LOG="gcluster.log",
        load_config=mock.MagicMock(),
        get_terraform_state_bucket=lambda: "state-bucket",
        terraform_state_prefix=lambda kind, rid: f"ns/{kind}s/{kind}_{rid}",
        write_credentials_file=mock.MagicMock(),
        run_gcluster=mock.MagicMock(),
        get_terraform_state=mock.MagicMock(),
        escape_bp_expr=lambda v: str(v).replace("$(", "\\$("),
    )
    gateways = types.SimpleNamespace(in_project=mock.MagicMock())
    stubs = {
        "website": _package("website"),
        "website.settings": _module("website.settings", SITE_NAME="ofe"),
        PKG: _package(PKG),
        f"{PKG}.models": _module(
            f"{PKG}.models", IAPGateway=gateways,
            IAPRoute=types.SimpleNamespace(objects=_Routes())),
        f"{PKG}.cluster_manager": _package(f"{PKG}.cluster_manager"),
        f"{PKG}.cluster_manager.utils": utils,
        f"{PKG}.cluster_manager.cloud_info": mock.MagicMock(),
    }
    name = f"{PKG}.cluster_manager.iap_gateway"
    with mock.patch.dict(sys.modules, stubs):
        spec = importlib.util.spec_from_file_location(
            name, GHPCFE_DIR / "cluster_manager" / "iap_gateway.py")
        mod = importlib.util.module_from_spec(spec)
        sys.modules[name] = mod
        spec.loader.exec_module(mod)
    return mod


gw = _load()


def _route(name, owner="cluster-1", backend=None):
    return {"name": name, "backend_service": backend or f"{name}-bs",
            "title": name, "path": "/vnc.html", "install_seconds": 1800}


def _lb(*names):
    return [{"host": f"{n}.apps.example.com",
             "backend_service": f"projects/proj/global/backendServices/{n}-bs"}
            for n in sorted(names)]


class _GatewayTest(unittest.TestCase):

    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self._tmp.cleanup)
        gw.utils.load_config.return_value = {"baseDir": Path(self._tmp.name)}
        gw.utils.run_gcluster.reset_mock(side_effect=True)
        gw.IAPRoute.objects.rows.clear()
        self.owner = types.SimpleNamespace(project_id="proj", pk=1)

    def _add_rows(self, *names, owner=None):
        for name in names:
            gw.IAPRoute.objects.rows.append(_Route(
                "proj", name, owner or self.owner, f"{name}-bs", name))

    def _gcluster_commands(self):
        return [c.args[1:] for c in gw.utils.run_gcluster.call_args_list
                if c.args[1] != "create"]


class BlueprintTests(_GatewayTest):

    def test_two_groups_with_their_own_state(self):
        bp = gw.blueprint(_Gateway(), _lb("b", "a"))
        groups = {g["group"]: g for g in bp["deployment_groups"]}
        self.assertEqual(list(groups), ["certificate", "lb"])
        self.assertEqual(
            [g["terraform_backend"]["configuration"]["prefix"]
             for g in groups.values()],
            ["ns/iap_gateways/iap_gateway_4/certificate",
             "ns/iap_gateways/iap_gateway_4/lb"])
        cert = groups["certificate"]["modules"][-1]
        self.assertEqual(cert["settings"]["domains"], ["*.apps.example.com"])
        lb = groups["lb"]["modules"][0]["settings"]
        self.assertEqual(lb["address"], "203.0.113.7")
        # Named, not an output reference, so `deploy --only lb` can read it.
        self.assertEqual(lb["certificate_map"], "projects/proj/locations/"
                         "global/certificateMaps/ofe-iap-4")
        self.assertEqual([r["host"] for r in lb["routes"]],
                         ["a.apps.example.com", "b.apps.example.com"])

    def test_route_values_cannot_inject_blueprint_expressions(self):
        bp = gw.blueprint(_Gateway(), [
            {"host": "a.apps.example.com", "backend_service": "x$(vars.y)"}])
        lb = bp["deployment_groups"][1]["modules"][0]["settings"]
        self.assertEqual(lb["routes"][0]["backend_service"], "x\\$(vars.y)")


class SyncTests(_GatewayTest):

    def test_routes_new_apps_and_drops_removed_ones(self):
        gateway = _Gateway(deployed=_lb("old"))
        self._add_rows("new")
        self.assertTrue(gw.IAPGatewayInfo(gateway).sync())
        self.assertEqual(self._gcluster_commands(),
                         [("deploy", "ofe-iap-4", "--only", "lb",
                           "--auto-approve")])
        self.assertEqual(gateway.deployed_routes, _lb("new"))
        self.assertEqual(gateway.status, "r")
        # Every gcluster run is as the gateway's own credential.
        creds = Path(self._tmp.name) / "iap_gateways" / "gateway_4" / \
            "cloud_credentials"
        for call in gw.utils.run_gcluster.call_args_list:
            self.assertEqual(call.kwargs["credentials_file"], creds)

    def test_last_route_removed_destroys_the_load_balancer(self):
        gateway = _Gateway(deployed=_lb("old"))
        self.assertTrue(gw.IAPGatewayInfo(gateway).sync())
        self.assertEqual(self._gcluster_commands()[0][0], "destroy")
        self.assertEqual(gateway.deployed_routes, [])

    def test_nothing_runs_when_routes_are_unchanged(self):
        gateway = _Gateway(deployed=_lb("a"))
        self._add_rows("a")
        self.assertTrue(gw.IAPGatewayInfo(gateway).sync())
        gw.utils.run_gcluster.assert_not_called()

    def test_failed_update_remembers_both_route_sets(self):
        # The load balancer may have either, so withdrawing either must
        # still remove it.
        gateway = _Gateway(deployed=_lb("old"))
        self._add_rows("old", "new")

        def run(base_dir, *args, credentials_file):
            if args[0] == "deploy":
                raise RuntimeError("quota")

        gw.utils.run_gcluster.side_effect = run
        with self.assertRaises(RuntimeError):
            gw.IAPGatewayInfo(gateway).sync()
        self.assertEqual(gateway.deployed_routes, _lb("new", "old"))
        self.assertEqual(gateway.status, "e")

    def test_gateway_not_ready_refuses_to_strand_a_route_being_removed(self):
        gateway = _Gateway(status="e", deployed=_lb("old"))
        with self.assertRaises(gw.GatewayNotReady):
            gw.IAPGatewayInfo(gateway).sync()
        gw.utils.run_gcluster.assert_not_called()

    def test_gateway_not_ready_defers_new_routes(self):
        gateway = _Gateway(status="n")
        self._add_rows("new")
        self.assertFalse(gw.IAPGatewayInfo(gateway).sync())
        gw.utils.run_gcluster.assert_not_called()


class AppTests(_GatewayTest):

    def test_withdraw_removes_all_but_kept_routes_before_deletion(self):
        other = types.SimpleNamespace(project_id="proj", pk=2)
        self._add_rows("keep", "drop")
        self._add_rows("theirs", owner=other)
        with mock.patch.object(gw, "sync_project") as sync:
            gw.withdraw(self.owner, keep=["keep"])
        self.assertEqual(sorted(r.name for r in gw.IAPRoute.objects.rows),
                         ["keep", "theirs"])
        sync.assert_called_once_with("proj")

    def test_withdraw_raises_if_the_gateway_may_still_route(self):
        with mock.patch.object(gw, "sync_project",
                               side_effect=gw.GatewayNotReady("busy")):
            with self.assertRaises(gw.GatewayNotReady):
                gw.withdraw(self.owner)

    def test_publish_keeps_routes_when_the_gateway_fails(self):
        with mock.patch.object(gw, "sync_project",
                               side_effect=RuntimeError("quota")):
            self.assertFalse(gw.publish(self.owner, [_route("desk")]))
        [row] = gw.IAPRoute.objects.rows
        self.assertEqual((row.name, row.owner, row.install_seconds),
                         ("desk", self.owner, 1800))

    def test_publish_never_takes_another_apps_hostname(self):
        other = types.SimpleNamespace(project_id="proj", pk=2)
        self._add_rows("desk", owner=other)
        with mock.patch.object(gw, "sync_project"):
            gw.publish(self.owner, [_route("desk")])
        [row] = gw.IAPRoute.objects.rows
        self.assertIs(row.owner, other)

    def test_project_without_a_gateway_keeps_routes_for_a_later_one(self):
        gw.IAPGateway.in_project.return_value = None
        self.assertFalse(gw.publish(self.owner, [_route("desk")]))
        self.assertEqual(len(gw.IAPRoute.objects.rows), 1)


class HealthTests(unittest.TestCase):

    def _state(self, endpoints, started=None, updating=False):
        cloud_info = mock.MagicMock()
        cloud_info.get_backend_health.return_value = endpoints
        cloud_info.get_instance_last_start.return_value = started
        with mock.patch.object(gw, "cloud_info", cloud_info):
            return gw.backend_state("{}", "bs", 1800, updating)

    def test_states(self):
        now = datetime.now(timezone.utc)
        just = (now - timedelta(minutes=5)).isoformat()
        long_ago = (now - timedelta(hours=2)).isoformat()
        cases = [
            ([("vm", "HEALTHY"), ("vm2", "UNHEALTHY")], None, False, "ready"),
            ([], None, False, "starting"),          # check has not run
            ([("vm", "UNHEALTHY")], just, False, "starting"),  # installing
            ([("vm", "UNHEALTHY")], long_ago, False, "unhealthy"),
            (None, None, True, "starting"),         # gateway adding it
            (None, None, False, "unhealthy"),       # backend service gone
        ]
        for endpoints, started, updating, expected in cases:
            with self.subTest(expected=expected, endpoints=endpoints):
                self.assertEqual(
                    self._state(endpoints, started, updating), expected)

    def test_unreadable_health_is_unknown(self):
        cloud_info = mock.MagicMock()
        cloud_info.get_backend_health.side_effect = RuntimeError("403")
        with mock.patch.object(gw, "cloud_info", cloud_info):
            self.assertEqual(gw.backend_state("{}", "bs"), "unknown")


class DnsTests(unittest.TestCase):

    def test_each_record_is_checked_in_public_dns(self):
        answers = {
            ("ofe-check.apps.example.com", "A"): ["198.51.100.1"],
            ("_acme-challenge.apps.example.com", "CNAME"): [],
        }
        cloud_info = mock.MagicMock()
        cloud_info.get_public_dns_records.side_effect = (
            lambda name, kind: answers[(name, kind)])
        with mock.patch.object(gw, "cloud_info", cloud_info):
            states = gw.IAPGatewayInfo(_Gateway()).dns_status()
        self.assertEqual([s["state"] for s in states], ["outdated", "missing"])
        self.assertEqual(states[0]["found"], ["198.51.100.1"])


class DestroyTests(_GatewayTest):

    def test_load_balancer_then_certificate(self):
        gateway = _Gateway(deployed=_lb("a"))
        self._add_rows("a")
        gw.IAPGatewayInfo(gateway).destroy()
        self.assertEqual([c[0] + " " + c[3] for c in self._gcluster_commands()],
                         ["destroy lb", "destroy certificate"])
        self.assertEqual((gateway.status, gateway.cloud_state), ("d", "xm"))
        # Kept for the project's next gateway.
        self.assertEqual(len(gw.IAPRoute.objects.rows), 1)

    def test_failure_leaves_destroy_offered(self):
        gateway = _Gateway()
        gw.utils.run_gcluster.side_effect = (
            lambda base_dir, *args, credentials_file:
            (_ for _ in ()).throw(RuntimeError("x"))
            if args[0] == "destroy" else None)
        with self.assertRaises(RuntimeError):
            gw.IAPGatewayInfo(gateway).destroy()
        self.assertEqual((gateway.status, gateway.cloud_state), ("e", "um"))


if __name__ == "__main__":
    unittest.main()
