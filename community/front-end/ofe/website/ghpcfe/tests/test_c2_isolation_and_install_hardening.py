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

"""Tests for OFE C2 Pub/Sub channel isolation, SA separation, and daemon hardening."""

import concurrent.futures
import importlib.util
import json
import logging
import logging.handlers
import os
import pathlib
import re
import sys
import tempfile
import types
import unittest
from pathlib import Path
from unittest import mock

OFE_DIR = Path(__file__).resolve().parents[3]
CLUSTER_MANAGER = OFE_DIR / "website" / "ghpcfe" / "cluster_manager"
C2_DAEMON_PATH = (
    OFE_DIR
    / "infrastructure_files"
    / "gcs_bucket"
    / "clusters"
    / "ansible_setup"
    / "roles"
    / "c2_daemon"
    / "files"
    / "ghpcfe_c2daemon.py"
)
CLUSTER_CONFIG_TEMPLATE = (
    OFE_DIR
    / "website"
    / "ghpcfe"
    / "templates"
    / "blueprint"
    / "cluster_config.yaml.j2"
)
PARTITION_CONFIG_TEMPLATE = (
    OFE_DIR
    / "website"
    / "ghpcfe"
    / "templates"
    / "blueprint"
    / "partition_config.yaml.j2"
)
TF_MAIN = OFE_DIR / "tf" / "main.tf"
C2_DAEMON_TASKS = (
    OFE_DIR
    / "infrastructure_files"
    / "gcs_bucket"
    / "clusters"
    / "ansible_setup"
    / "roles"
    / "c2_daemon"
    / "tasks"
    / "main.yaml"
)


class _AlreadyExists(Exception):
    pass


class _NotFound(Exception):
    pass


class _Aborted(Exception):
    pass


class _FakeFuture:
    def __init__(self, result=None, error=None):
        self._result = result
        self._error = error
        self.callbacks = []
        self.cancelled = False

    def result(self, timeout=None):
        if self._error is not None:
            raise self._error
        return self._result

    def add_done_callback(self, fn):
        self.callbacks.append(fn)
        fn(self)

    def cancel(self):
        self.cancelled = True
        return True

    def done(self):
        return self.cancelled


class _SyncExecutor:
    def submit(self, fn, *args, **kwargs):
        fut = concurrent.futures.Future()
        try:
            fut.set_result(fn(*args, **kwargs))
        except BaseException as exc:  # pylint: disable=broad-except
            fut.set_exception(exc)
        return fut


class _Binding:
    """Attribute-based binding matching google.iam.v1.policy_pb2.Binding."""

    def __init__(self, role, members=None, condition=None):
        self.role = role
        self.members = list(members or [])
        self.condition = condition


class _Bindings(list):
    def add(self, role=None, members=None, condition=None):
        self.append(_Binding(role=role, members=members, condition=condition))


class _Policy:
    def __init__(self, bindings=None, version=1):
        self.bindings = _Bindings(bindings or [])
        self.version = version


def _has_binding(policy, role, member):
    return any(
        b.role == role and member in b.members for b in policy.bindings
    )


class _FakeBroker:
    def __init__(self):
        self.topics = set()
        self.subscriptions = {}
        self.topic_policies = {}
        self.sub_policies = {}
        self.published = []
        self.iam_get_requests = []
        self.abort_next_set_iam = 0

    @staticmethod
    def matches(filt, attrs):
        if not filt:
            return True
        match = re.fullmatch(r'attributes\.target="([^"]+)"', filt)
        if match:
            return attrs.get("target") == match.group(1)
        if filt == "NOT attributes:target":
            return "target" not in attrs
        raise ValueError(f"unexpected filter: {filt}")


def _make_pubsub_clients(broker, frontend_sa="fe-sa@fe-proj.iam.gserviceaccount.com"):
    class FakePublisherClient:
        principal = frontend_sa

        def topic_path(self, project, topic):
            return f"projects/{project}/topics/{topic}"

        def get_topic(self, request):
            name = request["topic"]
            if name not in broker.topics:
                raise _NotFound(name)
            return types.SimpleNamespace(name=name)

        def create_topic(self, request):
            name = request["name"]
            if name in broker.topics:
                raise _AlreadyExists(name)
            broker.topics.add(name)
            return types.SimpleNamespace(name=name)

        def delete_topic(self, request):
            name = request["topic"]
            if name not in broker.topics:
                raise _NotFound(name)
            broker.topics.remove(name)
            broker.topic_policies.pop(name, None)

        def get_iam_policy(self, request):
            broker.iam_get_requests.append(dict(request))
            resource = request["resource"]
            if resource not in broker.topics:
                raise _NotFound(resource)
            return broker.topic_policies.setdefault(resource, _Policy())

        def set_iam_policy(self, request):
            if broker.abort_next_set_iam > 0:
                broker.abort_next_set_iam -= 1
                raise _Aborted("etag mismatch")
            broker.topic_policies[request["resource"]] = request["policy"]
            return request["policy"]

        def publish(self, topic, data, **attrs):
            if topic not in broker.topics:
                raise _NotFound(topic)
            if self.principal != frontend_sa:
                policy = broker.topic_policies.get(topic)
                member = f"serviceAccount:{self.principal}"
                if not policy or not _has_binding(
                    policy, "roles/pubsub.publisher", member
                ):
                    raise PermissionError(
                        f"{member} lacks roles/pubsub.publisher on {topic}"
                    )
            delivered = [
                name
                for name, sub in broker.subscriptions.items()
                if sub["topic"] == topic
                and _FakeBroker.matches(sub.get("filter"), attrs)
            ]
            broker.published.append(
                {
                    "topic": topic,
                    "data": data,
                    "attrs": attrs,
                    "principal": self.principal,
                    "delivered": delivered,
                }
            )
            return _FakeFuture("msg-1")

    class FakeSubscriberClient:
        def subscription_path(self, project, sub):
            return f"projects/{project}/subscriptions/{sub}"

        def create_subscription(self, request):
            name = request["name"]
            if name in broker.subscriptions:
                raise _AlreadyExists(name)
            broker.subscriptions[name] = {
                "topic": request["topic"],
                "filter": request.get("filter"),
            }
            return broker.subscriptions[name]

        def get_subscription(self, request):
            sub = broker.subscriptions.get(request["subscription"])
            if sub is None:
                raise _NotFound(request["subscription"])
            return types.SimpleNamespace(topic=sub["topic"])

        def delete_subscription(self, request):
            name = request["subscription"]
            if name not in broker.subscriptions:
                raise _NotFound(name)
            broker.subscriptions.pop(name)
            broker.sub_policies.pop(name, None)

        def get_iam_policy(self, request):
            broker.iam_get_requests.append(dict(request))
            return broker.sub_policies.setdefault(
                request["resource"], _Policy()
            )

        def set_iam_policy(self, request):
            broker.sub_policies[request["resource"]] = request["policy"]
            return request["policy"]

        def list_subscriptions(self, request):
            prefix = f"{request['project']}/subscriptions/"
            return [
                types.SimpleNamespace(name=name, topic=sub["topic"])
                for name, sub in broker.subscriptions.items()
                if name.startswith(prefix)
            ]

        def subscribe(self, sub_path, callback):
            broker.subscriptions.setdefault(sub_path, {})["callback"] = callback
            return _FakeFuture()

    return FakePublisherClient, FakeSubscriberClient


def _load_c2_module(broker, server_config):
    pub_cls, sub_cls = _make_pubsub_clients(broker)
    google = types.ModuleType("google")
    google.__path__ = []
    cloud = types.ModuleType("google.cloud")
    cloud.__path__ = []
    pubsub_mod = types.ModuleType("google.cloud.pubsub")
    pubsub_mod.PublisherClient = pub_cls
    pubsub_mod.SubscriberClient = sub_cls
    api_core = types.ModuleType("google.api_core")
    api_core.__path__ = []
    exceptions = types.ModuleType("google.api_core.exceptions")
    exceptions.Aborted = _Aborted
    exceptions.AlreadyExists = _AlreadyExists
    exceptions.NotFound = _NotFound
    cloud.pubsub = pubsub_mod
    google.cloud = cloud
    google.api_core = api_core

    utils_mod = types.ModuleType("ofe_c2_test.cluster_manager.utils")
    utils_mod.load_config = lambda: server_config
    pkg = types.ModuleType("ofe_c2_test")
    pkg.__path__ = []
    cm = types.ModuleType("ofe_c2_test.cluster_manager")
    cm.__path__ = []
    cm.utils = utils_mod

    stubs = {
        "google": google,
        "google.cloud": cloud,
        "google.cloud.pubsub": pubsub_mod,
        "google.api_core": api_core,
        "google.api_core.exceptions": exceptions,
        "ofe_c2_test": pkg,
        "ofe_c2_test.cluster_manager": cm,
        "ofe_c2_test.cluster_manager.utils": utils_mod,
    }
    with mock.patch.dict(sys.modules, stubs):
        spec = importlib.util.spec_from_file_location(
            "ofe_c2_test.cluster_manager.c2", CLUSTER_MANAGER / "c2.py"
        )
        mod = importlib.util.module_from_spec(spec)
        sys.modules[spec.name] = mod
        spec.loader.exec_module(mod)
    return mod, pub_cls


def _load_daemon_module(config_path):
    class _NullHandler(logging.Handler):
        def emit(self, record):
            pass

    google = types.ModuleType("google")
    google.__path__ = []
    cloud = types.ModuleType("google.cloud")
    cloud.__path__ = []
    pubsub_mod = types.ModuleType("google.cloud.pubsub")
    pubsub_mod.PublisherClient = lambda *a, **k: mock.MagicMock()
    pubsub_mod.SubscriberClient = lambda *a, **k: mock.MagicMock()
    storage_mod = types.ModuleType("google.cloud.storage")
    storage_mod.Client = lambda *a, **k: mock.MagicMock()
    cloud.pubsub = pubsub_mod
    cloud.storage = storage_mod
    google.cloud = cloud

    pwd_entries = {
        "ghpcfe-install": types.SimpleNamespace(
            pw_name="ghpcfe-install", pw_uid=1995, pw_gid=1995
        ),
        "nobody": types.SimpleNamespace(
            pw_name="nobody", pw_uid=65534, pw_gid=65534
        ),
        "root": types.SimpleNamespace(pw_name="root", pw_uid=0, pw_gid=0),
        "installer": types.SimpleNamespace(
            pw_name="installer", pw_uid=1001, pw_gid=1001
        ),
    }
    grp_entries = {
        1995: types.SimpleNamespace(gr_name="ghpcfe-install"),
        65534: types.SimpleNamespace(gr_name="nogroup"),
        0: types.SimpleNamespace(gr_name="root"),
        1001: types.SimpleNamespace(gr_name="installer"),
    }
    pwd_mod = types.ModuleType("pwd")
    pwd_mod.getpwnam = lambda name: pwd_entries[name]
    pwd_mod.getpwuid = lambda uid: next(
        e for e in pwd_entries.values() if e.pw_uid == uid
    )
    grp_mod = types.ModuleType("grp")
    grp_mod.getgrgid = lambda gid: grp_entries[gid]

    pexpect_mod = types.ModuleType("pexpect")
    pexpect_mod.spawn = lambda *a, **k: None
    requests_mod = types.ModuleType("requests")
    requests_mod.get = lambda *a, **k: None
    yaml_mod = types.ModuleType("yaml")
    yaml_mod.safe_load = lambda stream: json.loads(
        stream.read() if hasattr(stream, "read") else stream
    )

    stubs = {
        "google": google,
        "google.cloud": cloud,
        "google.cloud.pubsub": pubsub_mod,
        "google.cloud.storage": storage_mod,
        "pwd": pwd_mod,
        "grp": grp_mod,
        "pexpect": pexpect_mod,
        "requests": requests_mod,
        "yaml": yaml_mod,
    }
    with mock.patch.dict(sys.modules, stubs), mock.patch.object(
        logging.handlers, "SysLogHandler", lambda *a, **k: _NullHandler()
    ), mock.patch.dict(os.environ, {"GHPCFE_CFG": str(config_path)}):
        spec = importlib.util.spec_from_file_location(
            "ghpcfe_c2daemon_test", C2_DAEMON_PATH
        )
        mod = importlib.util.module_from_spec(spec)
        sys.modules[spec.name] = mod
        spec.loader.exec_module(mod)
    mod.logger.disabled = True
    return mod


class _FakeMessage:
    def __init__(self, data, attributes):
        self.data = data
        self.attributes = attributes
        self.acked = False

    def ack(self):
        self.acked = True


class _FakeSubprocess:
    PIPE = -1
    CalledProcessError = Exception

    def __init__(self):
        self.runs = []

    def run(self, cmd, **kwargs):
        if "input" in kwargs and kwargs["input"] is not None:
            script_text = kwargs["input"]
        else:
            script = Path(cmd[-1])
            script_text = (
                script.read_text(encoding="utf-8") if script.is_file() else ""
            )
        self.runs.append(
            {
                "cmd": list(cmd),
                "cwd": str(kwargs.get("cwd", "")),
                "script_text": script_text,
            }
        )
        return types.SimpleNamespace(
            stdout="Submitted batch job 1234\n", stderr="", returncode=0
        )


class C2PubSubIsolationTests(unittest.TestCase):
    """Per-cluster command topics isolate cluster SAs from publishing commands."""

    def setUp(self):
        self.broker = _FakeBroker()
        self.config = {
            "server": {"gcp_project": "fe-proj", "c2_topic": "fe-dep"}
        }
        self.c2, self.pub_cls = _load_c2_module(self.broker, self.config)
        self.c2.startup()
        self.c2.create_cluster_subscription(1)
        self.c2.create_cluster_subscription(2)
        self.sa1 = "hpc-sa@cluster-1.iam.gserviceaccount.com"
        self.sa2 = "hpc-sa@cluster-2.iam.gserviceaccount.com"
        self.c2.add_cluster_subscription_service_account(1, self.sa1)
        self.c2.add_cluster_subscription_service_account(2, self.sa2)

    def test_cluster_sa_cannot_publish_to_any_command_topic(self):
        cmd1 = self.c2.get_cluster_command_topic_path(1)
        cmd2 = self.c2.get_cluster_command_topic_path(2)
        resp1 = self.c2.get_cluster_response_topic_path(1)
        resp2 = self.c2.get_cluster_response_topic_path(2)

        self.assertEqual(resp1, "projects/fe-proj/topics/fe-dep-resp-cluster_1")
        self.assertEqual(resp2, "projects/fe-proj/topics/fe-dep-resp-cluster_2")
        self.assertEqual(self.c2.get_topic_path(1), resp1)
        self.assertEqual(cmd1, "projects/fe-proj/topics/fe-dep-cmd-cluster_1")
        self.assertEqual(cmd2, "projects/fe-proj/topics/fe-dep-cmd-cluster_2")

        # Cluster 1 SA has publisher ONLY on its own response topic, never on
        # any command topic or any peer cluster's response topic.
        member1 = f"serviceAccount:{self.sa1}"
        self.assertTrue(
            _has_binding(
                self.broker.topic_policies[resp1],
                "roles/pubsub.publisher",
                member1,
            )
        )
        self.assertFalse(
            _has_binding(
                self.broker.topic_policies[resp2],
                "roles/pubsub.publisher",
                member1,
            )
        )
        self.assertNotIn(cmd1, self.broker.topic_policies)
        self.assertNotIn(cmd2, self.broker.topic_policies)

        attacker = self.pub_cls()
        attacker.principal = self.sa1
        with self.assertRaises(PermissionError):
            attacker.publish(
                cmd2,
                b'{"app_id": 1}',
                target="cluster_2",
                command="INSTALL_APPLICATION",
            )
        with self.assertRaises(PermissionError):
            attacker.publish(
                resp2,
                b'{"cluster_id": 2, "status": "e"}',
                command="CLUSTER_STATUS",
                source="cluster_2",
            )

    def test_response_topic_messages_never_reach_cluster_subscriptions(self):
        resp1 = self.c2.get_cluster_response_topic_path(1)
        resp_sub1 = self.c2.get_cluster_response_subscription_path(1)
        attacker = self.pub_cls()
        attacker.principal = self.sa1
        attacker.publish(
            resp1,
            b'{"app_id": 1}',
            target="cluster_2",
            command="INSTALL_APPLICATION",
        )
        self.assertEqual(self.broker.published[-1]["delivered"], [])

        # Normal cluster response without target reaches only this cluster's FE subscription.
        attacker.publish(
            resp1,
            b'{"cluster_id": 1, "status": "r"}',
            command="CLUSTER_STATUS",
            source="cluster_1",
        )
        self.assertEqual(
            self.broker.published[-1]["delivered"],
            [resp_sub1],
        )

        # Even if a compromised controller publishes on its own response topic
        # claiming another cluster's source or cluster_id, the FE callback bound
        # to cluster_1 discards it without invoking the handler.
        cb = self.broker.subscriptions[resp_sub1]["callback"]
        called = []
        with mock.patch.dict(
            self.c2._c2_callbackMap,  # pylint: disable=protected-access
            {"CLUSTER_STATUS": lambda payload, source_id: called.append((payload, source_id)) or True},
        ):
            for bad_msg in (
                _FakeMessage(
                    b'{"cluster_id": 2, "status": "e"}',
                    {"command": "CLUSTER_STATUS", "source": "cluster_2"},
                ),
                _FakeMessage(
                    b'{"cluster_id": 2, "status": "e"}',
                    {"command": "CLUSTER_STATUS", "source": "cluster_1"},
                ),
                _FakeMessage(
                    b'{"cluster_id": 1, "status": "r"}',
                    {"command": "CLUSTER_STATUS"},
                ),
            ):
                cb(bad_msg)
                self.assertTrue(bad_msg.acked)
            self.assertEqual(called, [])

            good_msg = _FakeMessage(
                b'{"cluster_id": 1, "status": "r"}',
                {"command": "CLUSTER_STATUS", "source": "cluster_1"},
            )
            cb(good_msg)
            self.assertTrue(good_msg.acked)
            self.assertEqual(
                called, [({"cluster_id": 1, "status": "r"}, "cluster_1")]
            )

    def test_frontend_send_command_targets_only_cluster_command_topic(self):
        self.c2.send_command(2, "PING", {"ackid": "a1"})
        pub = self.broker.published[-1]
        self.assertEqual(
            pub["topic"], "projects/fe-proj/topics/fe-dep-cmd-cluster_2"
        )
        self.assertEqual(
            pub["delivered"],
            ["projects/fe-proj/subscriptions/fe-dep-cluster_2"],
        )

    def test_delete_cluster_subscription_cleans_up_topic_and_iam(self):
        cmd1 = self.c2.get_cluster_command_topic_path(1)
        sub1 = self.c2.get_cluster_subscription_path(1)
        resp1 = self.c2.get_cluster_response_topic_path(1)
        resp_sub1 = self.c2.get_cluster_response_subscription_path(1)
        resp2 = self.c2.get_cluster_response_topic_path(2)

        fut1 = self.c2._C2STATE._resp_futures["cluster_1"]  # pylint: disable=protected-access
        self.c2.delete_cluster_subscription(1, self.sa1)
        self.assertTrue(fut1.cancelled)
        self.assertNotIn(sub1, self.broker.subscriptions)
        self.assertNotIn(cmd1, self.broker.topics)
        self.assertNotIn(resp_sub1, self.broker.subscriptions)
        self.assertNotIn(resp1, self.broker.topics)
        # Cluster 2 response topic and binding remain intact.
        self.assertIn(resp2, self.broker.topics)
        self.assertTrue(
            _has_binding(
                self.broker.topic_policies[resp2],
                "roles/pubsub.publisher",
                f"serviceAccount:{self.sa2}",
            )
        )

    def test_c2_ping_ignores_invalid_source_id(self):
        before = len(self.broker.published)
        self.c2.c2_ping({"id": 99}, "../invalid")
        self.assertEqual(len(self.broker.published), before)

    def test_startup_discovers_per_cluster_response_subs_and_warns_legacy(self):
        broker = _FakeBroker()
        broker.topics.add("projects/fe-proj/topics/fe-dep")
        broker.topics.add("projects/fe-proj/topics/fe-dep-c2resp")
        broker.topics.add("projects/fe-proj/topics/fe-dep-resp-cluster_9")
        broker.subscriptions["projects/fe-proj/subscriptions/fe-dep-c2resp-cluster_9"] = {
            "topic": "projects/fe-proj/topics/fe-dep-resp-cluster_9",
            "filter": "NOT attributes:target",
        }
        c2_mod, _ = _load_c2_module(broker, self.config)
        with self.assertLogs(c2_mod.logger, level="CRITICAL") as cm:
            c2_mod.startup()
        self.assertTrue(
            any("topics/fe-dep " in msg for msg in cm.output)
        )
        self.assertTrue(
            any("topics/fe-dep-c2resp " in msg for msg in cm.output)
        )
        self.assertIn(
            "callback",
            broker.subscriptions["projects/fe-proj/subscriptions/fe-dep-c2resp-cluster_9"],
        )

    def test_add_iam_member_and_remove_handle_conditions_v3_and_retry(self):
        # Every get_iam_policy call must request policy version 3.
        self.assertTrue(self.broker.iam_get_requests)
        for req in self.broker.iam_get_requests:
            self.assertEqual(
                req.get("options"), {"requested_policy_version": 3}
            )

        policy = _Policy()
        cond = types.SimpleNamespace(expression="resource.name.startsWith('x')")
        policy.bindings.add(
            role="roles/pubsub.publisher",
            members=["serviceAccount:existing@proj.iam.gserviceaccount.com"],
            condition=cond,
        )
        self.c2._C2State._add_iam_member(  # pylint: disable=protected-access
            policy,
            "roles/pubsub.publisher",
            "serviceAccount:new@proj.iam.gserviceaccount.com",
        )
        self.assertEqual(len(policy.bindings), 2)
        self.assertEqual(
            policy.bindings[0].members,
            ["serviceAccount:existing@proj.iam.gserviceaccount.com"],
        )
        self.assertEqual(
            policy.bindings[1].members,
            ["serviceAccount:new@proj.iam.gserviceaccount.com"],
        )
        self.c2._C2State._preserve_policy_version(policy)  # pylint: disable=protected-access
        self.assertEqual(policy.version, 3)

        # _remove_iam_member skips conditional bindings, prunes empty ones via
        # del policy.bindings[idx] (compatible with protobuf RepeatedCompositeContainer,
        # which implements __delitem__ and does not expose .pop()).
        class _ProtobufLikeBindings(list):
            def pop(self, index=-1):
                raise AttributeError(
                    "RepeatedCompositeContainer has no attribute 'pop'"
                )

        policy.bindings = _ProtobufLikeBindings(policy.bindings)
        changed = self.c2._C2State._remove_iam_member(  # pylint: disable=protected-access
            policy,
            "roles/pubsub.publisher",
            "serviceAccount:existing@proj.iam.gserviceaccount.com",
        )
        self.assertFalse(changed)
        changed = self.c2._C2State._remove_iam_member(  # pylint: disable=protected-access
            policy,
            "roles/pubsub.publisher",
            "serviceAccount:new@proj.iam.gserviceaccount.com",
        )
        self.assertTrue(changed)
        self.assertEqual(len(policy.bindings), 1)

        # Transient Aborted etag conflict is retried automatically.
        self.broker.abort_next_set_iam = 2
        with mock.patch.object(self.c2.time, "sleep"):
            self.c2.create_cluster_subscription(3)
            self.c2.add_cluster_subscription_service_account(
                3, "hpc-sa@cluster-3.iam.gserviceaccount.com"
            )
        self.assertTrue(
            _has_binding(
                self.broker.topic_policies[
                    self.c2.get_cluster_response_topic_path(3)
                ],
                "roles/pubsub.publisher",
                "serviceAccount:hpc-sa@cluster-3.iam.gserviceaccount.com",
            )
        )

    def test_response_callback_acks_malformed_and_non_dict_payloads(self):
        for raw in (b"not-json", b"[]", b"null", b'"hello"'):
            msg = _FakeMessage(raw, {"command": "PING", "source": "cluster_1"})
            self.c2._c2_response_callback(msg)  # pylint: disable=protected-access
            self.assertTrue(msg.acked)

        # Invalid UUID in ACK/UPDATE must be discarded without raising.
        fake_models = types.ModuleType("ofe_c2_test.models")
        fake_models.C2Callback = mock.MagicMock()
        with mock.patch.dict(sys.modules, {"ofe_c2_test.models": fake_models}):
            for cmd in ("ACK", "UPDATE"):
                msg = _FakeMessage(
                    b'{"ackid": "not-a-uuid"}',
                    {"command": cmd, "source": "cluster_1"},
                )
                self.c2._c2_response_callback(msg)  # pylint: disable=protected-access
                self.assertTrue(msg.acked)
                fake_models.C2Callback.objects.get.assert_not_called()


class C2DaemonHardeningTests(unittest.TestCase):
    """C2 daemon validates targets, drops root for installs, and confines paths."""

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.sink = Path(tmp.name)
        self.cfg_path = self.sink / "ghpcfe_c2.json"
        self.cfg_path.write_text(
            json.dumps(
                {
                    "cluster_id": 2,
                    "cluster_bucket": "fe-bucket",
                    "spack_path": "/opt/cluster/spack",
                    "subscription_path": "projects/p/subscriptions/s-cluster_2",
                    "topic_path": "projects/p/topics/s-c2resp",
                }
            ),
            encoding="utf-8",
        )
        self.daemon = _load_daemon_module(self.cfg_path)
        real_path = pathlib.Path
        sink = self.sink

        def sandbox_path(value):
            return real_path(sink) / str(value).replace("\\", "/").lstrip("/")

        self.sandbox_path = sandbox_path
        self.fake_subprocess = _FakeSubprocess()
        self.chown_calls = []
        self.sent = []
        self.upload_blobs_calls = []
        self.daemon.Path = sandbox_path
        self.daemon.thread_pool = _SyncExecutor()
        self.daemon.time = types.SimpleNamespace(sleep=lambda *a: None)
        chown_patch = mock.patch.object(
            os,
            "chown",
            side_effect=lambda path, uid, gid: self.chown_calls.append(
                (str(path), uid, gid)
            ),
        )
        fchown_patch = mock.patch.object(
            os,
            "fchown",
            side_effect=lambda fd, uid, gid: self.chown_calls.append(
                (f"fd:{fd}", uid, gid)
            ),
        )
        chown_patch.start()
        fchown_patch.start()
        self.addCleanup(chown_patch.stop)
        self.addCleanup(fchown_patch.stop)
        self.daemon.subprocess = self.fake_subprocess
        self.daemon._slurm_get_job_state = lambda jobid: "COMPLETED"
        self.daemon._upload_log_files = lambda *a, **k: None
        self.daemon._upload_log_blobs = lambda blobs: self.upload_blobs_calls.append(
            dict(blobs)
        )
        self.daemon.send_message = lambda cmd, msg, **k: self.sent.append(
            (cmd, dict(msg))
        )

    def test_callback_handler_rejects_missing_or_mismatched_target(self):
        payload = json.dumps(
            {
                "ackid": "a1",
                "app_id": 42,
                "name": "demo",
                "partition": "batch",
                "install_script": "#!/bin/bash\necho ok\n",
            }
        ).encode("utf-8")
        for attrs in (
            {"command": "INSTALL_APPLICATION"},
            {"command": "INSTALL_APPLICATION", "target": "cluster_1"},
        ):
            msg = _FakeMessage(payload, attrs)
            self.daemon.callback_handler(msg)
            self.assertTrue(msg.acked)
        self.assertEqual(self.fake_subprocess.runs, [])

    def test_install_app_runs_unprivileged_and_writes_confined_module(self):
        payload = {
            "ackid": "a1",
            "app_id": 42,
            "name": "OpenFOAM v10 (g++)",
            "partition": "batch",
            "install_script": "#!/bin/bash\necho hi\n",
            "module_name": "apps/demo/1.0",
            "module_script": "#%Module1.0\n",
        }
        msg = _FakeMessage(
            json.dumps(payload).encode("utf-8"),
            {"command": "INSTALL_APPLICATION", "target": "cluster_2"},
        )
        self.daemon.callback_handler(msg)
        self.assertEqual(len(self.fake_subprocess.runs), 1)
        run = self.fake_subprocess.runs[0]
        # CLI --uid/--gid flags override any #SBATCH directives, and script is
        # submitted over stdin so no writable install_submit.sh exists on NFS.
        self.assertEqual(run["cmd"], ["sbatch", "--uid=1995", "--gid=1995"])
        self.assertFalse(
            self.sandbox_path("/opt/cluster/installs/42/install_submit.sh").exists()
        )
        script_text = run["script_text"]
        self.assertIn("#SBATCH --uid=ghpcfe-install", script_text)
        self.assertIn("#SBATCH --gid=ghpcfe-install", script_text)
        self.assertIn("#SBATCH --job-name=app_42-install", script_text)
        self.assertIn("/install.out", script_text)
        self.assertIn("/install.err", script_text)
        self.assertIn("export HOME=", script_text)
        self.assertNotIn("\nexec ", script_text)
        # Never chown install artifacts to root (0:0).
        self.assertTrue(self.chown_calls)
        self.assertTrue(
            all(uid == 1995 and gid == 1995 for _, uid, gid in self.chown_calls)
        )
        mod_file = self.sandbox_path("/opt/cluster/modulefiles/apps/demo/1.0")
        self.assertTrue(mod_file.is_file())
        self.assertEqual(mod_file.read_text(encoding="utf-8"), "#%Module1.0\n")

    def test_install_app_rejects_in_tree_symlinks(self):
        installs = self.sandbox_path("/opt/cluster/installs")
        (installs / "41").mkdir(parents=True, exist_ok=True)
        (installs / "42").symlink_to(installs / "41")
        payload = {
            "ackid": "a_sym",
            "app_id": 42,
            "name": "demo",
            "partition": "batch",
            "install_script": "#!/bin/bash\necho hi\n",
        }
        msg = _FakeMessage(
            json.dumps(payload).encode("utf-8"),
            {"command": "INSTALL_APPLICATION", "target": "cluster_2"},
        )
        self.daemon.callback_handler(msg)
        self.assertEqual(self.fake_subprocess.runs, [])
        self.assertEqual(self.sent[-1][1]["status"], "e")

    def test_spack_install_hardening_quotes_spec_and_runs_unprivileged(self):
        payload = {
            "ackid": "sp1",
            "app_id": 88,
            "name": "openmpi",
            "partition": "batch",
            "spec": "@4.1.5; touch /tmp/pwned",
            "extra_sbatch": ["--time=01:00:00", "--cpus-per-task=4", "-N1"],
        }
        msg = _FakeMessage(
            json.dumps(payload).encode("utf-8"),
            {"command": "SPACK_INSTALL", "target": "cluster_2"},
        )
        self.daemon.callback_handler(msg)
        self.assertEqual(len(self.fake_subprocess.runs), 1)
        run = self.fake_subprocess.runs[0]
        self.assertEqual(run["cmd"], ["sbatch", "--uid=1995", "--gid=1995"])
        self.assertIn("'openmpi@4.1.5; touch /tmp/pwned'", run["script_text"])
        self.assertIn("#SBATCH --time=01:00:00", run["script_text"])
        self.assertIn("#SBATCH --cpus-per-task=4", run["script_text"])

        # Disallowed extra_sbatch flags (--uid/--output/short attached/abbreviated
        # long/newlines) must be rejected.
        for bad_extra in (
            ["--uid=0"],
            ["--ui=0"],
            ["-u0"],
            ["--output=/etc/cron.d/x"],
            ["--out=/etc/cron.d/x"],
            ["-o/etc/cron.d/x"],
            ["-e/tmp/err"],
            ["-D/tmp"],
            ["--time=1\n#SBATCH --uid=0"],
        ):
            self.fake_subprocess.runs.clear()
            bad_payload = dict(payload, ackid="sp2", extra_sbatch=bad_extra)
            msg = _FakeMessage(
                json.dumps(bad_payload).encode("utf-8"),
                {"command": "SPACK_INSTALL", "target": "cluster_2"},
            )
            self.daemon.callback_handler(msg)
            with self.subTest(extra_sbatch=bad_extra):
                self.assertEqual(self.fake_subprocess.runs, [])
                self.assertEqual(self.sent[-1][1]["status"], "e")

    def test_install_app_refuses_root_install_user(self):
        self.daemon.config["install_user"] = "root"
        payload = {
            "ackid": "a2",
            "app_id": 42,
            "name": "demo",
            "partition": "batch",
            "install_script": "#!/bin/bash\necho hi\n",
        }
        msg = _FakeMessage(
            json.dumps(payload).encode("utf-8"),
            {"command": "INSTALL_APPLICATION", "target": "cluster_2"},
        )
        self.daemon.callback_handler(msg)
        self.assertEqual(self.fake_subprocess.runs, [])
        self.assertEqual(self.sent[-1], ("ACK", {"ackid": "a2", "app_id": 42, "status": "e"}))

    def test_install_app_rejects_module_name_traversal_before_sbatch(self):
        for bad_name in (
            "../../escaped_module",
            "/etc/cron.d/pwn",
            "apps/../../escaped",
            "bad\\name",
            "bad\x00name",
            ".",
        ):
            self.fake_subprocess.runs.clear()
            self.sent.clear()
            payload = {
                "ackid": "a3",
                "app_id": 77,
                "name": "demo",
                "partition": "batch",
                "install_script": "#!/bin/bash\necho hi\n",
                "module_name": bad_name,
                "module_script": "# pwn\n",
            }
            msg = _FakeMessage(
                json.dumps(payload).encode("utf-8"),
                {"command": "INSTALL_APPLICATION", "target": "cluster_2"},
            )
            self.daemon.callback_handler(msg)
            with self.subTest(module_name=bad_name):
                self.assertEqual(self.fake_subprocess.runs, [])
                self.assertEqual(self.sent[-1][0], "ACK")
                self.assertEqual(self.sent[-1][1]["status"], "e")
        self.assertFalse(self.sandbox_path("/opt/escaped_module").exists())

    def test_install_app_rejects_symlink_escape_in_modulefiles(self):
        mod_root = self.sandbox_path("/opt/cluster/modulefiles")
        outside = self.sandbox_path("/opt/outside")
        mod_root.mkdir(parents=True, exist_ok=True)
        outside.mkdir(parents=True, exist_ok=True)
        (mod_root / "escape").symlink_to(outside)

        payload = {
            "ackid": "a4",
            "app_id": 78,
            "name": "demo",
            "partition": "batch",
            "install_script": "#!/bin/bash\necho hi\n",
            "module_name": "escape/pwn",
            "module_script": "# pwn\n",
        }
        msg = _FakeMessage(
            json.dumps(payload).encode("utf-8"),
            {"command": "INSTALL_APPLICATION", "target": "cluster_2"},
        )
        self.daemon.callback_handler(msg)
        self.assertEqual(self.fake_subprocess.runs, [])
        self.assertFalse((outside / "pwn").exists())

    def test_install_submit_rejects_unsafe_app_id_name_and_partition(self):
        bad_cases = [
            ({"app_id": "../1", "name": "ok", "partition": "batch"}, False),
            ({"app_id": 1, "name": "ok\nevil", "partition": "batch"}, True),
            (
                {"app_id": 1, "name": "ok", "partition": "batch\n#SBATCH --uid=root"},
                True,
            ),
        ]
        for overrides, expects_log_blob in bad_cases:
            self.fake_subprocess.runs.clear()
            self.upload_blobs_calls.clear()
            self.sent.clear()
            payload = {
                "ackid": "a5",
                "install_script": "#!/bin/bash\necho hi\n",
                **overrides,
            }
            msg = _FakeMessage(
                json.dumps(payload).encode("utf-8"),
                {"command": "INSTALL_APPLICATION", "target": "cluster_2"},
            )
            self.daemon.callback_handler(msg)
            with self.subTest(overrides=overrides):
                self.assertEqual(self.fake_subprocess.runs, [])
                if expects_log_blob:
                    self.assertTrue(self.upload_blobs_calls)
                else:
                    self.assertEqual(self.upload_blobs_calls, [])
                self.assertEqual(self.sent[-1][0], "ACK")
                self.assertEqual(self.sent[-1][1]["status"], "e")

    def test_install_submit_catches_oserror_and_acks_failure(self):
        payload = {
            "ackid": "a6",
            "app_id": 99,
            "name": "demo",
            "partition": "batch",
            "install_script": "#!/bin/bash\necho hi\n",
        }
        msg = _FakeMessage(
            json.dumps(payload).encode("utf-8"),
            {"command": "INSTALL_APPLICATION", "target": "cluster_2"},
        )
        with mock.patch.object(
            os, "fchown", side_effect=OSError("permission denied")
        ):
            self.daemon.callback_handler(msg)
        self.assertEqual(self.fake_subprocess.runs, [])
        self.assertEqual(
            self.sent[-1],
            ("ACK", {"ackid": "a6", "app_id": 99, "status": "e"}),
        )

    def test_install_submit_refuses_planted_symlinks(self):
        build_dir = self.sandbox_path("/opt/cluster/installs/55")
        build_dir.mkdir(parents=True, exist_ok=True)
        outside_file = self.sink / "outside_target"
        outside_file.write_text("original", encoding="utf-8")
        (build_dir / "job.sh").symlink_to(outside_file)

        payload = {
            "ackid": "a7",
            "app_id": 55,
            "name": "demo",
            "partition": "batch",
            "install_script": "#!/bin/bash\necho overwritten\n",
        }
        msg = _FakeMessage(
            json.dumps(payload).encode("utf-8"),
            {"command": "INSTALL_APPLICATION", "target": "cluster_2"},
        )
        self.daemon.callback_handler(msg)
        self.assertEqual(self.fake_subprocess.runs, [])
        self.assertEqual(outside_file.read_text(encoding="utf-8"), "original")
        self.assertEqual(self.sent[-1][1]["status"], "e")

    def test_callback_handler_rejects_non_dict_json_payloads(self):
        for raw in (b"[]", b"null", b'"string"', b"123"):
            msg = _FakeMessage(
                raw, {"command": "INSTALL_APPLICATION", "target": "cluster_2"}
            )
            self.daemon.callback_handler(msg)
            self.assertTrue(msg.acked)
        self.assertEqual(self.fake_subprocess.runs, [])

    def test_upload_log_files_skips_symlinks_dirs_and_fifos(self):
        secret = self.sink / "secret.txt"
        secret.write_text("top-secret", encoding="utf-8")
        symlink_log = self.sink / "fake.out"
        symlink_log.symlink_to(secret)
        dir_log = self.sink / "dir.out"
        dir_log.mkdir()
        fifo_log = self.sink / "fifo.out"
        os.mkfifo(fifo_log)
        real_log = self.sink / "real.out"
        real_log.write_text("real-log", encoding="utf-8")

        fake_client = mock.MagicMock()
        fake_bucket = fake_client.bucket.return_value
        uploaded = {}

        def make_blob(path):
            blob = mock.MagicMock()
            blob.upload_from_file.side_effect = lambda fh: uploaded.__setitem__(
                path, fh.read()
            )
            return blob

        fake_bucket.blob.side_effect = make_blob
        daemon_mod = _load_daemon_module(self.cfg_path)
        with mock.patch.object(daemon_mod.gcs, "Client", return_value=fake_client):
            daemon_mod._upload_log_files(  # pylint: disable=protected-access
                {
                    "installs/1/symlink": str(symlink_log),
                    "installs/1/dir": str(dir_log),
                    "installs/1/fifo": str(fifo_log),
                    "installs/1/ok": str(real_log),
                }
            )
        self.assertNotIn("clusters/2/installs/1/symlink", uploaded)
        self.assertNotIn("clusters/2/installs/1/dir", uploaded)
        self.assertNotIn("clusters/2/installs/1/fifo", uploaded)
        self.assertEqual(uploaded.get("clusters/2/installs/1/ok"), b"real-log")

    def test_container_job_never_embeds_controller_token_in_submit_sh(self):
        job_dir = self.sink / "user_home" / "jobs" / "77"
        job_dir.mkdir(parents=True, exist_ok=True)
        with mock.patch.object(
            self.daemon.subprocess,
            "check_output",
            create=True,
            side_effect=AssertionError("must not mint controller token"),
        ), mock.patch.object(
            self.daemon.pwd,
            "getpwuid",
            return_value=types.SimpleNamespace(pw_name="alice"),
        ), mock.patch.object(
            self.daemon.grp,
            "getgrgid",
            return_value=types.SimpleNamespace(gr_name="alice"),
        ):
            jobid, script_path, _, _ = self.daemon._submit_job(  # pylint: disable=protected-access
                uid=1001,
                gid=1001,
                job_dir=job_dir,
                job_id=77,
                partition="batch",
                num_nodes=1,
                run_script="#!/bin/bash\necho hello\n",
                is_container_job=True,
                ranksPerNode=1,
                container_image_uri="us-central1-docker.pkg.dev\\#proj/repo/app:v1",
                container_mounts="/data:/data",
            )
        self.assertEqual(jobid, 1234)
        submit_text = script_path.read_text(encoding="utf-8")
        self.assertNotIn("oauth2accesstoken", submit_text)
        self.assertIn(
            "#SBATCH --container-image=docker://us-central1-docker.pkg.dev\\#proj/repo/app:v1",
            submit_text,
        )

        # Newlines in container fields must be rejected without invoking sbatch.
        self.fake_subprocess.runs.clear()
        bad_jobid, bad_script, _, bad_err = self.daemon._submit_job(  # pylint: disable=protected-access
            uid=1001,
            gid=1001,
            job_dir=job_dir,
            job_id=78,
            partition="batch",
            num_nodes=1,
            run_script="#!/bin/bash\necho hello\n",
            is_container_job=True,
            ranksPerNode=1,
            container_image_uri="us-central1-docker.pkg.dev#p/r/i:v1\n#SBATCH --uid=root",
        )
        self.assertIsNone(bad_jobid)
        self.assertIsNone(bad_script)
        self.assertIn("Invalid container_image_uri", bad_err)
        self.assertEqual(self.fake_subprocess.runs, [])


class ServiceAccountSeparationTests(unittest.TestCase):
    """Login nodes use a dedicated minimal SA and read-only GCS bucket access."""

    def test_cluster_blueprint_separates_controller_and_login_sas(self):
        text = CLUSTER_CONFIG_TEMPLATE.read_text(encoding="utf-8")
        self.assertIn("id: hpc_login_service_account", text)
        self.assertIn(
            "service_account_email: $(hpc_login_service_account.service_account_email)",
            text,
        )
        self.assertEqual(
            text.count(
                "service_account_email: $(hpc_service_account.service_account_email)"
            ),
            1,
        )
        for forbidden_role in (
            "- pubsub.admin",
            "- iam.serviceAccountAdmin",
            "- resourcemanager.projectIamAdmin",
            "- storage.objectAdmin",
            "- iam.serviceAccountUser",
            "- compute.securityAdmin",
            "- compute.networkAdmin",
            "- artifactregistry.admin",
            "- secretmanager.secretAccessor",
        ):
            self.assertNotIn(forbidden_role, text)
        self.assertIn("id: hpc_controller_act_as_login_sa", text)
        self.assertIn("roles/iam.serviceAccountUser:", text)
        self.assertIn("- artifactregistry.reader", text)

        login_section = text.split("id: slurm_login", maxsplit=1)[1]
        self.assertNotIn("cloud-platform", login_section)
        self.assertNotIn("devstorage.read_write", login_section)
        self.assertIn("devstorage.read_only", login_section)

        # Compute nodeset must also attach the minimal login/compute SA instead of
        # falling back to the Compute Engine default service account.
        part_text = PARTITION_CONFIG_TEMPLATE.read_text(encoding="utf-8")
        self.assertIn(
            "service_account_email: $(hpc_login_service_account.service_account_email)",
            part_text,
        )
        self.assertNotIn("cloud-platform", part_text)
        self.assertIn("devstorage.read_only", part_text)

        # Bootstrap startup scripts must use mktemp -d + gcloud storage cp
        # (avoiding ARG_MAX on shell variables and predictable /tmp paths).
        self.assertIn("login_startup_scripts_timeout: 1200", text)
        for tpl in (text, part_text):
            self.assertIn("tmp_dir=$(mktemp -d)", tpl)
            self.assertIn("gcloud storage cp", tpl)
            self.assertNotIn("gcloud storage cat", tpl)
            self.assertNotIn("/tmp/bootstrap_", tpl)

    def test_login_sa_suffix_fits_gcp_30_char_limit(self):
        # Cluster.name max_length=17 + '-' + 8 hex chars = 26 chars max cloud_id.
        max_cloud_id = "a" * 17 + "-" + "01234567"
        clusterinfo_src = (CLUSTER_MANAGER / "clusterinfo.py").read_text(
            encoding="utf-8"
        )
        match = re.search(r'"login_sa":\s*"([^"]+)"', clusterinfo_src)
        self.assertIsNotNone(match)
        sa_id = f"{max_cloud_id}-{match.group(1)}"
        self.assertLessEqual(len(sa_id), 30)

    def test_gcs_apply_bucket_acl_adds_new_role_as_single_member_set(self):
        fake_gcs = types.ModuleType("google.cloud.storage")
        fake_client = mock.MagicMock()
        fake_bucket = fake_client.get_bucket.return_value
        fake_policy = types.SimpleNamespace(
            bindings=[
                {
                    "role": "roles/storage.objectAdmin",
                    "members": {"serviceAccount:fe@proj.iam.gserviceaccount.com"},
                }
            ]
        )
        fake_bucket.get_iam_policy.return_value = fake_policy
        fake_gcs.Client = lambda: fake_client

        google_pkg = types.ModuleType("google")
        google_pkg.__path__ = []
        cloud_pkg = types.ModuleType("google.cloud")
        cloud_pkg.__path__ = []
        cloud_pkg.storage = fake_gcs
        google_pkg.cloud = cloud_pkg

        stubs = {
            "archspec": mock.MagicMock(),
            "archspec.cpu": mock.MagicMock(),
            "google": google_pkg,
            "google.cloud": cloud_pkg,
            "google.cloud.storage": fake_gcs,
            "google.cloud.exceptions": mock.MagicMock(),
            "google.cloud.secretmanager": mock.MagicMock(),
            "google.cloud.billing_v1": mock.MagicMock(),
            "google.cloud.billing_v1.services": mock.MagicMock(),
            "google.cloud.compute_v1": mock.MagicMock(),
            "google.oauth2": mock.MagicMock(),
            "google.oauth2.service_account": mock.MagicMock(),
            "google.api_core": mock.MagicMock(),
            "google.api_core.exceptions": mock.MagicMock(),
            "googleapiclient": mock.MagicMock(),
            "googleapiclient.discovery": mock.MagicMock(),
            "googleapiclient.errors": mock.MagicMock(),
            "boto3": mock.MagicMock(),
            "botocore": mock.MagicMock(),
            "botocore.exceptions": mock.MagicMock(),
            "requests": mock.MagicMock(),
        }
        with mock.patch.dict(sys.modules, stubs):
            spec = importlib.util.spec_from_file_location(
                "ofe_cloud_info_test", CLUSTER_MANAGER / "cloud_info.py"
            )
            mod = importlib.util.module_from_spec(spec)
            spec.loader.exec_module(mod)
            mod.gcs_apply_bucket_acl(
                "ctrl-bucket",
                "serviceAccount:login@proj.iam.gserviceaccount.com",
                permission="roles/storage.objectViewer",
            )
            cond = {
                "title": "cluster-5-prefix-only",
                "description": "Restrict writes to clusters/5/",
                "expression": 'resource.name.startsWith("projects/_/buckets/ctrl-bucket/objects/clusters/5/")',
            }
            mod.gcs_apply_bucket_acl(
                "ctrl-bucket",
                "serviceAccount:ctrl@proj.iam.gserviceaccount.com",
                permission="roles/storage.objectAdmin",
                condition=cond,
            )

            fake_bucket.get_iam_policy.assert_called_with(
                requested_policy_version=3
            )
            self.assertEqual(fake_policy.version, 3)

            viewer_bindings = [
                b
                for b in fake_policy.bindings
                if b["role"] == "roles/storage.objectViewer"
            ]
            self.assertEqual(len(viewer_bindings), 1)
            self.assertEqual(
                viewer_bindings[0]["members"],
                {"serviceAccount:login@proj.iam.gserviceaccount.com"},
            )
            cond_bindings = [
                b
                for b in fake_policy.bindings
                if b["role"] == "roles/storage.objectAdmin"
                and b.get("condition") == cond
            ]
            self.assertEqual(len(cond_bindings), 1)
            self.assertEqual(
                cond_bindings[0]["members"],
                {"serviceAccount:ctrl@proj.iam.gserviceaccount.com"},
            )

            # Removing revokes both unconditional and conditional bindings and
            # prunes empty ones.
            mod.gcs_remove_bucket_acl(
                "ctrl-bucket",
                "serviceAccount:ctrl@proj.iam.gserviceaccount.com",
            )
            self.assertFalse(
                any(
                    "serviceAccount:ctrl@proj.iam.gserviceaccount.com"
                    in b["members"]
                    for b in fake_policy.bindings
                )
            )
            self.assertEqual(len(fake_policy.bindings), 2)

    def test_apply_service_account_permissions_scopes_and_deduplicates_gcs_and_c2(
        self,
    ):
        from .test_post_apply_state import clusterinfo

        info = object.__new__(clusterinfo.ClusterInfo)
        info.cluster = types.SimpleNamespace(id=5, project_id="proj-a")
        info.config = {
            "server": {"gcs_bucket": "ctrl-bucket", "gcp_project": "proj-fe"}
        }
        cloud_info_mock = mock.MagicMock()
        c2_mock = mock.MagicMock()
        with mock.patch.object(
            clusterinfo, "cloud_info", cloud_info_mock
        ), mock.patch.object(clusterinfo, "c2", c2_mock):
            info._apply_service_account_permissions(  # pylint: disable=protected-access
                {
                    "controller": "ctrl@proj-a.iam.gserviceaccount.com",
                    "login": "login@proj-a.iam.gserviceaccount.com",
                    "compute": "login@proj-a.iam.gserviceaccount.com",
                }
            )

        # 3 GCS ACL calls: IAM-conditioned objectViewer + objectAdmin for
        # controller, plus 1 deduplicated IAM-conditioned objectViewer for
        # login/compute (strictly bootstrap_ + ansible_setup, never webserver/*).
        self.assertEqual(cloud_info_mock.gcs_apply_bucket_acl.call_count, 3)
        cloud_info_mock.gcs_apply_bucket_acl.assert_any_call(
            "ctrl-bucket",
            "serviceAccount:ctrl@proj-a.iam.gserviceaccount.com",
            permission="roles/storage.objectViewer",
            condition={
                "title": "cluster-5-ctrl-read-only",
                "description": (
                    "Restrict controller control-bucket reads to "
                    "clusters/5/ and clusters/ansible_setup/"
                ),
                "expression": (
                    'resource.name == "projects/_/buckets/ctrl-bucket" '
                    '|| resource.name.startsWith("projects/_/buckets/ctrl-bucket/objects/clusters/5/") '
                    '|| resource.name.startsWith("projects/_/buckets/ctrl-bucket/objects/clusters/ansible_setup/")'
                ),
            },
        )
        cloud_info_mock.gcs_apply_bucket_acl.assert_any_call(
            "ctrl-bucket",
            "serviceAccount:ctrl@proj-a.iam.gserviceaccount.com",
            permission="roles/storage.objectAdmin",
            condition={
                "title": "cluster-5-prefix-only",
                "description": "Restrict control-bucket writes to clusters/5/",
                "expression": 'resource.name.startsWith("projects/_/buckets/ctrl-bucket/objects/clusters/5/")',
            },
        )
        cloud_info_mock.gcs_apply_bucket_acl.assert_any_call(
            "ctrl-bucket",
            "serviceAccount:login@proj-a.iam.gserviceaccount.com",
            permission="roles/storage.objectViewer",
            condition={
                "title": "cluster-5-node-bootstrap-read",
                "description": (
                    "Restrict node control-bucket reads to "
                    "clusters/5/bootstrap_ and clusters/ansible_setup/"
                ),
                "expression": (
                    'resource.name == "projects/_/buckets/ctrl-bucket" '
                    '|| resource.name.startsWith("projects/_/buckets/ctrl-bucket/objects/clusters/5/bootstrap_") '
                    '|| resource.name.startsWith("projects/_/buckets/ctrl-bucket/objects/clusters/ansible_setup/")'
                ),
            },
        )
        c2_mock.add_cluster_subscription_service_account.assert_called_once_with(
            5, "ctrl@proj-a.iam.gserviceaccount.com"
        )

    def test_get_service_accounts_falls_back_to_nested_login_sa_module(self):
        from .test_post_apply_state import clusterinfo

        info = object.__new__(clusterinfo.ClusterInfo)
        tf_state = {
            "resources": [
                {
                    "module": "module.slurm_controller",
                    "type": "google_compute_instance_from_template",
                    "name": "controller",
                    "instances": [
                        {
                            "attributes": {
                                "service_account": [
                                    {"email": "ctrl@proj.iam.gserviceaccount.com"}
                                ]
                            }
                        }
                    ],
                },
                {
                    "module": "module.hpc_login_service_account.module.service_account",
                    "type": "google_service_account",
                    "name": "service_accounts",
                    "instances": [
                        {
                            "attributes": {
                                "email": "lsa@proj.iam.gserviceaccount.com"
                            }
                        }
                    ],
                },
            ]
        }
        sas = info._get_service_accounts(tf_state)  # pylint: disable=protected-access
        self.assertEqual(sas["controller"], "ctrl@proj.iam.gserviceaccount.com")
        self.assertEqual(sas["login"], "lsa@proj.iam.gserviceaccount.com")
        self.assertEqual(sas["compute"], "lsa@proj.iam.gserviceaccount.com")

        # Empty instances lists must not raise IndexError.
        empty_state = {
            "resources": [
                {
                    "module": "module.slurm_controller",
                    "type": "google_compute_instance_from_template",
                    "name": "controller",
                    "instances": [],
                }
            ]
        }
        self.assertEqual(
            info._get_service_accounts(empty_state), {}  # pylint: disable=protected-access
        )

    def test_tf_ansible_and_teardown_hardening_configs(self):
        tf_text = TF_MAIN.read_text(encoding="utf-8")
        self.assertNotIn('module "pubsub"', tf_text)
        self.assertIn("ghpcfe-c2-topic         = var.deployment_name,", tf_text)
        tasks_text = C2_DAEMON_TASKS.read_text(encoding="utf-8")
        self.assertIn("dest: /usr/local/etc/ghpcfe_c2.yaml", tasks_text)
        self.assertIn("mode: '0640'", tasks_text)
        service_text = (C2_DAEMON_PATH.parent / "ghpcfe_c2.service").read_text(
            encoding="utf-8"
        )
        self.assertIn("Restart=on-failure", service_text)
        common_text = (
            OFE_DIR
            / "infrastructure_files"
            / "gcs_bucket"
            / "clusters"
            / "ansible_setup"
            / "roles"
            / "common"
            / "tasks"
            / "main.yaml"
        ).read_text(encoding="utf-8")
        self.assertIn("name: ghpcfe-install", common_text)
        self.assertIn("/opt/apps", common_text)
        containers_tasks = (
            OFE_DIR
            / "infrastructure_files"
            / "gcs_bucket"
            / "clusters"
            / "ansible_setup"
            / "roles"
            / "containers"
            / "tasks"
            / "main.yaml"
        ).read_text(encoding="utf-8")
        self.assertIn("/etc/enroot/enroot.conf.d/20-credentials.conf", containers_tasks)
        self.assertIn("ENROOT_CONFIG_PATH /etc/enroot/config", containers_tasks)
        self.assertIn("/etc/enroot/config/.credentials", containers_tasks)
        enroot_creds = (
            OFE_DIR
            / "infrastructure_files"
            / "gcs_bucket"
            / "clusters"
            / "ansible_setup"
            / "roles"
            / "containers"
            / "templates"
            / "enroot_credentials.j2"
        ).read_text(encoding="utf-8")
        self.assertIn("$(gcloud auth print-access-token)", enroot_creds)
        teardown_text = (OFE_DIR / "teardown.sh").read_text(encoding="utf-8")
        self.assertIn("cleanup_c2_pubsub_resources", teardown_text)
        self.assertIn("(cmd|resp)-cluster_", teardown_text)
        self.assertIn("(c2resp-)?cluster_", teardown_text)


if __name__ == "__main__":
    unittest.main()
