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
"""Unit and regression tests for named C2 response callbacks and JSON payloads."""

import ast
from decimal import Decimal
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import textwrap
import types
import unittest
from unittest import mock
import uuid

OFE_DIR = Path(__file__).resolve().parents[3]
GHPCFE_DIR = OFE_DIR / "website" / "ghpcfe"
CLUSTER_MANAGER_DIR = GHPCFE_DIR / "cluster_manager"
VIEWS_DIR = GHPCFE_DIR / "views"

_SKIP_TOP_LEVEL_DIRS = frozenset(
    {"dependencies", "clusters", "workbenches", "fs", "vpcs", "images"}
)
_SKIP_ANY_DIRS = frozenset({"tests", "static", ".terraform", "__pycache__"})


def _module(name, **attrs):
    mod = types.ModuleType(name)
    mod.__dict__.update(attrs)
    return mod


def _package(name, **attrs):
    pkg = _module(name, **attrs)
    pkg.__path__ = []
    return pkg


class _FakeDoesNotExist(Exception):
    pass


class _FakeC2CallbackEntry:
    def __init__(self, store, ackid, callback_name, callback_data):
        self._store = store
        self.ackid = ackid
        self.callback_name = callback_name
        self.callback_data = callback_data
        self.deleted = False

    def delete(self):
        self.deleted = True
        self._store.pop(self.ackid, None)


class _FakeC2CallbackQuerySet:
    def __init__(self, store, ackid):
        self._store = store
        self._ackid = ackid

    def delete(self):
        removed = self._store.pop(self._ackid, None)
        if removed is not None:
            removed.deleted = True
            return (1, {"ghpcfe.C2Callback": 1})
        return (0, {})


class _FakeC2CallbackManager:
    def __init__(self, store):
        self._store = store

    def create(self, callback_name="", callback_data=None):
        ackid = uuid.uuid4()
        entry = _FakeC2CallbackEntry(
            self._store,
            ackid,
            callback_name,
            {} if callback_data is None else callback_data,
        )
        self._store[ackid] = entry
        return entry

    def get(self, ackid):
        if ackid not in self._store:
            raise _FakeDoesNotExist(ackid)
        return self._store[ackid]

    def filter(self, ackid=None):
        return _FakeC2CallbackQuerySet(self._store, ackid)


def _make_fake_c2callback_model():
    store = {}
    cls = type(
        "C2Callback",
        (),
        {
            "DoesNotExist": _FakeDoesNotExist,
            "objects": _FakeC2CallbackManager(store),
        },
    )
    return cls, store


class _InMemoryQuerySet:
    """Minimal stateful QuerySet matching Django filter/exclude/update/values."""

    def __init__(self, rows):
        self._rows = list(rows)

    def _matches(self, row, lookups):
        for key, expected in lookups.items():
            if key.endswith("__in"):
                field = key[: -len("__in")]
                if row.get(field) not in expected:
                    return False
            elif key.endswith("__isnull"):
                field = key[: -len("__isnull")]
                is_null = row.get(field) is None
                if is_null != expected:
                    return False
            else:
                if row.get(key) != expected:
                    return False
        return True

    def filter(self, **lookups):
        return _InMemoryQuerySet(
            [row for row in self._rows if self._matches(row, lookups)]
        )

    def exclude(self, **lookups):
        return _InMemoryQuerySet(
            [row for row in self._rows if not self._matches(row, lookups)]
        )

    def update(self, **fields):
        for row in self._rows:
            row.update(fields)
        return len(self._rows)

    def exists(self):
        return bool(self._rows)

    def values(self, *fields):
        return _InMemoryValues(
            [{field: row.get(field) for field in fields} for row in self._rows]
        )


class _InMemoryValues:
    def __init__(self, items):
        self._items = items

    def first(self):
        return self._items[0] if self._items else None


def _make_in_memory_model(name, rows):
    return types.SimpleNamespace(
        __name__=name,
        objects=types.SimpleNamespace(
            filter=lambda **kw: _InMemoryQuerySet(rows).filter(**kw)
        ),
    )


def _load_c2_stack(pkg_name="ofe_c2_cb_test"):
    """Load real c2.py and c2_callbacks.py under a synthetic package."""
    c2_callback_cls, store = _make_fake_c2callback_model()

    class _FakeExceptions:
        Aborted = type("Aborted", (Exception,), {})
        AlreadyExists = type("AlreadyExists", (Exception,), {})
        NotFound = type("NotFound", (Exception,), {})

    fake_models = _module(f"{pkg_name}.models", C2Callback=c2_callback_cls)
    fake_utils = _module(
        f"{pkg_name}.cluster_manager.utils",
        load_config=lambda: {
            "server": {"gcp_project": "test-proj", "c2_topic": "test-topic"}
        },
    )
    fake_pubsub = _module(
        "google.cloud.pubsub",
        PublisherClient=mock.MagicMock(),
        SubscriberClient=mock.MagicMock(),
    )
    stubs = {
        pkg_name: _package(pkg_name),
        f"{pkg_name}.models": fake_models,
        f"{pkg_name}.cluster_manager": _package(f"{pkg_name}.cluster_manager"),
        f"{pkg_name}.cluster_manager.utils": fake_utils,
        "google": _package("google"),
        "google.api_core": _package("google.api_core"),
        "google.api_core.exceptions": _FakeExceptions,
        "google.cloud": _package("google.cloud", pubsub=fake_pubsub),
        "google.cloud.pubsub": fake_pubsub,
    }
    with mock.patch.dict(sys.modules, stubs):
        cb_spec = importlib.util.spec_from_file_location(
            f"{pkg_name}.cluster_manager.c2_callbacks",
            CLUSTER_MANAGER_DIR / "c2_callbacks.py",
        )
        cb_mod = importlib.util.module_from_spec(cb_spec)
        sys.modules[cb_spec.name] = cb_mod
        cb_spec.loader.exec_module(cb_mod)

        c2_spec = importlib.util.spec_from_file_location(
            f"{pkg_name}.cluster_manager.c2",
            CLUSTER_MANAGER_DIR / "c2.py",
        )
        c2_mod = importlib.util.module_from_spec(c2_spec)
        sys.modules[c2_spec.name] = c2_mod
        c2_spec.loader.exec_module(c2_mod)

    return c2_mod, cb_mod, fake_models, store, stubs


class _FakePubSubMessage:
    def __init__(self, payload, attributes):
        self.data = json.dumps(payload).encode("utf-8")
        self.attributes = dict(attributes)
        self.acked = False
        self.nacked = False

    def ack(self):
        self.acked = True

    def nack(self):
        self.nacked = True


class C2CallbackRegistryDispatchTests(unittest.TestCase):
    """Tests for send_command validation, ACK/UPDATE dispatch, and startup order."""

    def setUp(self):
        (
            self.c2,
            self.cb_mod,
            self.fake_models,
            self.store,
            self.stubs,
        ) = _load_c2_stack()
        self.stubs[self.cb_mod.__name__] = self.cb_mod
        self.stubs[self.c2.__name__] = self.c2
        self.mock_state = mock.MagicMock()
        self.c2._C2STATE = self.mock_state  # pylint: disable=protected-access

    def test_send_command_registers_callback_and_sets_cluster_id(self):
        input_data = {"app_id": 7}
        cb_data = {"app_id": 7, "cluster_id": 999}
        with mock.patch.dict(sys.modules, self.stubs):
            ackid = self.c2.send_command(
                cluster_id=12,
                cmd="INSTALL_APPLICATION",
                data=input_data,
                callback_name="app_install",
                callback_data=cb_data,
            )
        self.assertIsNotNone(ackid)
        # Neither caller dict is mutated in-place, and authoritative cluster_id wins.
        self.assertNotIn("ackid", input_data)
        self.assertEqual(cb_data, {"app_id": 7, "cluster_id": 999})
        entry = self.store[uuid.UUID(ackid)]
        self.assertEqual(entry.callback_name, "app_install")
        self.assertEqual(entry.callback_data, {"app_id": 7, "cluster_id": 12})
        self.mock_state.send_message.assert_called_once_with(
            command="INSTALL_APPLICATION",
            message={"app_id": 7, "ackid": ackid},
            target="cluster_12",
        )

    def test_send_command_without_callback_skips_db_and_handles_missing_ackid(
        self,
    ):
        with mock.patch.dict(sys.modules, self.stubs):
            res_with = self.c2.send_command(2, "PING", {"ackid": "a1"})
            res_without = self.c2.send_command(2, "PING", {"id": 9})
        self.assertEqual(res_with, "a1")
        self.assertIsNone(res_without)
        self.assertEqual(self.store, {})

    def test_send_command_rejects_invalid_cluster_id_callback_name_and_payloads(
        self,
    ):
        with mock.patch.dict(sys.modules, self.stubs):
            for bad_cluster_id in ("12", True, False, -1, None, 1.5):
                with self.subTest(bad_cluster_id=bad_cluster_id):
                    with self.assertRaisesRegex(ValueError, "Invalid cluster_id"):
                        self.c2.send_command(
                            bad_cluster_id,
                            "SYNC",
                            {},
                            callback_name="cluster_sync",
                        )

            for bad_name in ("", "not_registered", 123, ["r"], lambda msg: None):
                with self.subTest(bad_name=bad_name):
                    with self.assertRaisesRegex(
                        ValueError, "Unknown C2 response callback"
                    ):
                        self.c2.send_command(
                            1, "SYNC", {}, callback_name=bad_name
                        )

            with self.assertRaisesRegex(
                ValueError, "callback_data cannot be provided without"
            ):
                self.c2.send_command(
                    1, "SYNC", {}, callback_data={"cluster_id": 1}
                )

            for bad_type in ("not-a-dict", [1, 2], 42):
                with self.subTest(bad_type=bad_type):
                    with self.assertRaisesRegex(
                        TypeError, "callback_data must be a dict"
                    ):
                        self.c2.send_command(
                            1,
                            "SYNC",
                            {},
                            callback_name="cluster_sync",
                            callback_data=bad_type,
                        )

            with self.assertRaisesRegex(TypeError, "not JSON serializable"):
                self.c2.send_command(
                    1,
                    "SYNC",
                    {},
                    callback_name="cluster_sync",
                    callback_data={"fn": object()},
                )
            for non_finite in (float("nan"), float("inf"), float("-inf")):
                with self.subTest(non_finite=non_finite):
                    with self.assertRaisesRegex(
                        ValueError, "Out of range float values"
                    ):
                        self.c2.send_command(
                            1,
                            "SYNC",
                            {},
                            callback_name="cluster_sync",
                            callback_data={"val": non_finite},
                        )

        self.assertEqual(self.store, {})
        self.mock_state.send_message.assert_not_called()

    def test_send_command_publish_failure_rollback_and_error_preservation(self):
        self.mock_state.send_message.side_effect = RuntimeError("publish boom")
        with mock.patch.dict(sys.modules, self.stubs):
            # With callback: deletes created row and re-raises original error.
            with self.assertRaisesRegex(RuntimeError, "publish boom"):
                self.c2.send_command(
                    5, "SYNC", {}, callback_name="cluster_sync"
                )
            self.assertEqual(self.store, {})

            # Without callback: re-raises cleanly without touching DB.
            with self.assertRaisesRegex(RuntimeError, "publish boom"):
                self.c2.send_command(5, "PING", {})

            # Rollback delete error must not mask the original publish error.
            orig_create = self.fake_models.C2Callback.objects.create

            def failing_delete_create(**kwargs):
                entry = orig_create(**kwargs)
                entry.delete = mock.MagicMock(
                    side_effect=OSError("db locked")
                )
                return entry

            with mock.patch.object(
                self.fake_models.C2Callback.objects,
                "create",
                side_effect=failing_delete_create,
            ):
                with self.assertRaisesRegex(RuntimeError, "publish boom"):
                    self.c2.send_command(
                        5, "SYNC", {}, callback_name="cluster_sync"
                    )

    def test_update_keeps_row_and_ack_deletes_after_handler_succeeds(self):
        events = []

        def fake_handler(message, data):
            events.append((message["step"], dict(data), len(self.store)))

        with mock.patch.dict(sys.modules, self.stubs), mock.patch.dict(
            self.cb_mod.RESPONSE_CALLBACKS, {"cluster_sync": fake_handler}
        ):
            ackid = self.c2.send_command(
                3, "SYNC", {}, callback_name="cluster_sync"
            )
            self.assertEqual(len(self.store), 1)

            # Valid reply omitting cluster_id is accepted when source_id matches.
            res_upd = self.c2._dispatch_response(  # pylint: disable=protected-access
                {"ackid": ackid, "step": "update"},
                source_id="cluster_3",
                command="UPDATE",
            )
            self.assertTrue(res_upd)
            self.assertEqual(len(self.store), 1)

            res_ack = self.c2._dispatch_response(  # pylint: disable=protected-access
                {"ackid": ackid, "cluster_id": 3, "step": "ack"},
                source_id="cluster_3",
                command="ACK",
            )
            self.assertTrue(res_ack)
            self.assertEqual(len(self.store), 0)

        self.assertEqual(
            events,
            [
                ("update", {"cluster_id": 3}, 1),
                # Row stays present during handler execution and is deleted after.
                ("ack", {"cluster_id": 3}, 1),
            ],
        )

    def test_ack_retains_row_on_transient_handler_error_for_redelivery(self):
        attempts = []

        def flaky_handler(message, data):
            attempts.append(message["status"])
            if len(attempts) == 1:
                raise RuntimeError("transient db lock")

        with mock.patch.dict(sys.modules, self.stubs), mock.patch.dict(
            self.cb_mod.RESPONSE_CALLBACKS, {"cluster_sync": flaky_handler}
        ):
            ackid = self.c2.send_command(
                3, "SYNC", {}, callback_name="cluster_sync"
            )
            with self.assertRaisesRegex(RuntimeError, "transient db lock"):
                self.c2._dispatch_response(  # pylint: disable=protected-access
                    {"ackid": ackid, "cluster_id": 3, "status": "r"},
                    source_id="cluster_3",
                    command="ACK",
                )
            # Row preserved so Pub/Sub redelivery can complete and delete it.
            self.assertIn(uuid.UUID(ackid), self.store)

            self.assertTrue(
                self.c2._dispatch_response(  # pylint: disable=protected-access
                    {"ackid": ackid, "cluster_id": 3, "status": "r"},
                    source_id="cluster_3",
                    command="ACK",
                )
            )
            self.assertNotIn(uuid.UUID(ackid), self.store)
        self.assertEqual(attempts, ["r", "r"])

    def test_response_callback_command_lookup_nack_and_handler_exception(
        self,
    ):
        # Unknown and missing commands are discarded and acked.
        for attrs in (
            {"command": "NO_SUCH_CMD", "source": "cluster_1"},
            {"source": "cluster_1"},
        ):
            msg = _FakePubSubMessage({"cluster_id": 1}, attrs)
            self.c2._c2_response_callback(  # pylint: disable=protected-access
                msg, expected_source="cluster_1"
            )
            self.assertTrue(msg.acked)
            self.assertFalse(msg.nacked)

        # Handler returning False nacks instead of acking.
        with mock.patch.dict(
            self.c2._c2_callbackMap,  # pylint: disable=protected-access
            {"NACK_CMD": lambda _payload, source_id=None: False},
        ):
            nack_msg = _FakePubSubMessage(
                {"cluster_id": 1}, {"command": "NACK_CMD", "source": "cluster_1"}
            )
            self.c2._c2_response_callback(  # pylint: disable=protected-access
                nack_msg, expected_source="cluster_1"
            )
            self.assertTrue(nack_msg.nacked)
            self.assertFalse(nack_msg.acked)

        # Handler exceptions (including KeyError) nack for redelivery without
        # acking as unknown command or closing the streaming pull future.
        def buggy_handler(_payload, source_id=None):
            raise KeyError("inner_key")

        with mock.patch.dict(
            self.c2._c2_callbackMap,  # pylint: disable=protected-access
            {"CUSTOM_CMD": buggy_handler},
        ):
            msg = _FakePubSubMessage(
                {"cluster_id": 1}, {"command": "CUSTOM_CMD", "source": "cluster_1"}
            )
            self.c2._c2_response_callback(  # pylint: disable=protected-access
                msg, expected_source="cluster_1"
            )
            self.assertFalse(msg.acked)
            self.assertTrue(msg.nacked)

    def test_dispatch_handles_missing_invalid_unknown_and_legacy_entries(self):
        with mock.patch.dict(sys.modules, self.stubs):
            for cmd in ("UPDATE", "ACK"):
                self.assertTrue(
                    self.c2._dispatch_response({}, "cluster_1", cmd)  # pylint: disable=protected-access
                )
                self.assertTrue(
                    self.c2._dispatch_response(  # pylint: disable=protected-access
                        {"ackid": "not-a-uuid"}, "cluster_1", cmd
                    )
                )
                self.assertTrue(
                    self.c2._dispatch_response(  # pylint: disable=protected-access
                        {"ackid": str(uuid.uuid4())}, "cluster_1", cmd
                    )
                )

            for name, payload in (
                ("", {}),
                ("removed_callback", {"cluster_id": 1}),
                ("cluster_sync", ["not", "a", "dict"]),
            ):
                entry = self.fake_models.C2Callback.objects.create(
                    callback_name=name, callback_data=payload
                )
                self.assertTrue(
                    self.c2._dispatch_response(  # pylint: disable=protected-access
                        {"ackid": str(entry.ackid)}, "cluster_1", "UPDATE"
                    )
                )
                self.assertIn(entry.ackid, self.store)
                self.assertTrue(
                    self.c2._dispatch_response(  # pylint: disable=protected-access
                        {"ackid": str(entry.ackid)}, "cluster_1", "ACK"
                    )
                )
                self.assertNotIn(entry.ackid, self.store)

    def test_dispatch_rejects_mismatched_source_or_cluster_without_deleting(
        self,
    ):
        handler = mock.MagicMock()
        with mock.patch.dict(sys.modules, self.stubs), mock.patch.dict(
            self.cb_mod.RESPONSE_CALLBACKS, {"cluster_sync": handler}
        ):
            ackid = self.c2.send_command(
                7, "SYNC", {}, callback_name="cluster_sync"
            )
            for cmd in ("UPDATE", "ACK"):
                # Wrong Pub/Sub source_id
                self.assertTrue(
                    self.c2._dispatch_response(  # pylint: disable=protected-access
                        {"ackid": ackid, "cluster_id": 7}, "cluster_8", cmd
                    )
                )
                # Wrong payload cluster_id
                self.assertTrue(
                    self.c2._dispatch_response(  # pylint: disable=protected-access
                        {"ackid": ackid, "cluster_id": 8}, "cluster_7", cmd
                    )
                )

            # Boolean payload cluster_id (True == 1 in Python) must be rejected.
            ackid_one = self.c2.send_command(
                1, "SYNC", {}, callback_name="cluster_sync"
            )
            self.assertTrue(
                self.c2._dispatch_response(  # pylint: disable=protected-access
                    {"ackid": ackid_one, "cluster_id": True},
                    "cluster_1",
                    "ACK",
                )
            )

            # Missing stored cluster_id in callback_data
            missing_entry = self.fake_models.C2Callback.objects.create(
                callback_name="cluster_sync", callback_data={}
            )
            self.assertTrue(
                self.c2._dispatch_response(  # pylint: disable=protected-access
                    {"ackid": str(missing_entry.ackid)}, "cluster_1", "ACK"
                )
            )

            # Stored bool cluster_id with matching source_id="cluster_True"
            bool_entry = self.fake_models.C2Callback.objects.create(
                callback_name="cluster_sync",
                callback_data={"cluster_id": True},
            )
            self.assertTrue(
                self.c2._dispatch_response(  # pylint: disable=protected-access
                    {"ackid": str(bool_entry.ackid)}, "cluster_True", "ACK"
                )
            )

        handler.assert_not_called()
        self.assertIn(uuid.UUID(ackid), self.store)
        self.assertIn(uuid.UUID(ackid_one), self.store)
        self.assertIn(missing_entry.ackid, self.store)
        self.assertIn(bool_entry.ackid, self.store)

    def test_startup_dispatches_queued_update_and_ack_before_views_import(self):
        c2_mod, cb_mod, fake_models, store, stubs = _load_c2_stack(
            pkg_name="ofe_c2_startup_test"
        )
        stubs[cb_mod.__name__] = cb_mod
        stubs[c2_mod.__name__] = c2_mod

        entry = fake_models.C2Callback.objects.create(
            callback_name="cluster_sync", callback_data={"cluster_id": 9}
        )
        cluster_rows = [{"pk": 9, "status": "i"}]
        fake_models.Cluster = _make_in_memory_model("Cluster", cluster_rows)

        update_msg = _FakePubSubMessage(
            {"ackid": str(entry.ackid), "cluster_id": 9, "status": "i"},
            {"command": "UPDATE", "source": "cluster_9"},
        )
        ack_msg = _FakePubSubMessage(
            {"ackid": str(entry.ackid), "cluster_id": 9, "status": "r"},
            {"command": "ACK", "source": "cluster_9"},
        )

        fake_sub = types.SimpleNamespace(
            name="projects/test-proj/subscriptions/test-topic-c2resp-cluster_9",
            topic="projects/test-proj/topics/test-topic-resp-cluster_9",
        )
        fake_sub_client = mock.MagicMock()
        fake_sub_client.list_subscriptions.return_value = [fake_sub]
        row_after_update = {}

        def _subscribe_and_deliver(_sub_path, callback):
            callback(update_msg)
            row_after_update["present"] = entry.ackid in store
            callback(ack_msg)
            fut = mock.MagicMock()
            fut.done.return_value = False
            return fut

        fake_sub_client.subscribe.side_effect = _subscribe_and_deliver
        fake_pub_client = mock.MagicMock()
        fake_pub_client.get_topic.side_effect = stubs[
            "google.api_core.exceptions"
        ].NotFound()

        with mock.patch.dict(sys.modules, stubs), mock.patch.object(
            c2_mod.pubsub, "SubscriberClient", return_value=fake_sub_client
        ), mock.patch.object(
            c2_mod.pubsub, "PublisherClient", return_value=fake_pub_client
        ):
            c2_mod.startup()

        self.assertTrue(update_msg.acked)
        self.assertTrue(row_after_update["present"])
        self.assertTrue(ack_msg.acked)
        self.assertNotIn(entry.ackid, store)
        self.assertEqual(cluster_rows[0]["status"], "r")


class C2BuiltinHandlersTests(unittest.TestCase):
    """Tests for each named handler in cluster_manager/c2_callbacks.py."""

    def setUp(self):
        (
            self.c2,
            self.cb_mod,
            self.fake_models,
            _,
            self.stubs,
        ) = _load_c2_stack(pkg_name="ofe_c2_handlers_test")
        self.stubs[self.cb_mod.__name__] = self.cb_mod

    def test_app_install_scoping_validation_and_terminal_status_rules(self):
        rows = [
            {"pk": 5, "cluster_id": 1, "status": "p"},
            {"pk": 5, "cluster_id": 2, "status": "p"},
            {"pk": 1, "cluster_id": 1, "status": "p"},
        ]
        self.fake_models.Application = _make_in_memory_model("Application", rows)

        with mock.patch.dict(sys.modules, self.stubs):
            # Missing app_id in both payload and message (None == None) ignored
            self.cb_mod.app_install({"status": "r"}, {"cluster_id": 1})
            # Boolean app_id (True == 1) ignored
            self.cb_mod.app_install(
                {"app_id": True, "status": "r"}, {"app_id": 1, "cluster_id": 1}
            )
            # Mismatched app_id ignored
            self.cb_mod.app_install(
                {"app_id": 99, "status": "r"}, {"app_id": 5, "cluster_id": 1}
            )
            # Missing or invalid status (including unhashable list) ignored
            self.cb_mod.app_install(
                {"app_id": 5, "log_message": "step 1"},
                {"app_id": 5, "cluster_id": 1},
            )
            for bad_status in ("bogus", ["r"]):
                self.cb_mod.app_install(
                    {"app_id": 5, "status": bad_status},
                    {"app_id": 5, "cluster_id": 1},
                )
            self.assertEqual(rows[0]["status"], "p")
            self.assertEqual(rows[2]["status"], "p")

            # Non-terminal update only modifies matching (pk, cluster_id)
            self.cb_mod.app_install(
                {"app_id": 5, "status": "i"}, {"app_id": 5, "cluster_id": 1}
            )
            self.assertEqual(rows[0]["status"], "i")
            self.assertEqual(rows[1]["status"], "p")

            # Terminal "r" applies unconditionally
            self.cb_mod.app_install(
                {"app_id": 5, "status": "r"}, {"app_id": 5, "cluster_id": 1}
            )
            self.assertEqual(rows[0]["status"], "r")

            # Delayed non-terminal "i" does not overwrite terminal "r"
            self.cb_mod.app_install(
                {"app_id": 5, "status": "i"}, {"app_id": 5, "cluster_id": 1}
            )
            self.assertEqual(rows[0]["status"], "r")

            # Terminal "e" applies unconditionally
            self.cb_mod.app_install(
                {"app_id": 5, "status": "e"}, {"app_id": 5, "cluster_id": 1}
            )
            self.assertEqual(rows[0]["status"], "e")

    def test_spack_install_updates_metadata_scoping_and_guards_non_terminal(
        self,
    ):
        app_rows = [
            {
                "pk": 11,
                "cluster_id": 2,
                "status": "p",
                "load_command": "",
                "installed_architecture": "",
                "compiler": "",
                "mpi": "",
            },
            {"pk": 12, "cluster_id": 9, "status": "p"},
        ]
        spack_rows = [
            {"pk": 11, "spack_hash": ""},
            {"pk": 12, "spack_hash": "keep"},
        ]
        self.fake_models.Application = _make_in_memory_model(
            "Application", app_rows
        )
        self.fake_models.SpackApplication = _make_in_memory_model(
            "SpackApplication", spack_rows
        )

        with mock.patch.dict(sys.modules, self.stubs):
            # Mismatched app_id, wrong cluster_id, and missing status ignored
            self.cb_mod.spack_install(
                {"app_id": 99, "status": "r"}, {"app_id": 11, "cluster_id": 2}
            )
            self.cb_mod.spack_install(
                {"app_id": 12, "status": "r", "spack_hash": "overwrite"},
                {"app_id": 12, "cluster_id": 2},
            )
            self.cb_mod.spack_install(
                {"app_id": 11}, {"app_id": 11, "cluster_id": 2}
            )
            self.assertEqual(app_rows[0]["status"], "p")
            self.assertEqual(app_rows[1]["status"], "p")
            self.assertEqual(spack_rows[1]["spack_hash"], "keep")

            # Non-terminal update
            self.cb_mod.spack_install(
                {"app_id": 11, "status": "q"}, {"app_id": 11, "cluster_id": 2}
            )
            self.assertEqual(app_rows[0]["status"], "q")

            # Ready updates Application + SpackApplication scoped by cluster_id.
            self.cb_mod.spack_install(
                {
                    "app_id": 11,
                    "status": "r",
                    "load_command": "spack load gcc",
                    "spack_arch": "linux-rocky9-x86_64",
                    "compiler": "gcc 11.4.1",
                    "mpi": "openmpi 4.1.6",
                    "spack_hash": "abc123",
                },
                {"app_id": 11, "cluster_id": 2},
            )
            self.assertEqual(app_rows[0]["status"], "r")
            self.assertEqual(app_rows[0]["load_command"], "spack load gcc")
            self.assertEqual(
                app_rows[0]["installed_architecture"], "linux-rocky9-x86_64"
            )
            self.assertEqual(app_rows[0]["compiler"], "gcc 11.4.1")
            self.assertEqual(app_rows[0]["mpi"], "openmpi 4.1.6")
            self.assertEqual(spack_rows[0]["spack_hash"], "abc123")
            # Peer cluster untouched
            self.assertEqual(app_rows[1]["status"], "p")
            self.assertEqual(spack_rows[1]["spack_hash"], "keep")

            # Non-string metadata fields coerce cleanly to "".
            self.cb_mod.spack_install(
                {
                    "app_id": 11,
                    "status": "r",
                    "load_command": "spack load gcc",
                    "spack_arch": "linux-rocky9-x86_64",
                    "compiler": 123,
                    "mpi": ["bad"],
                    "spack_hash": "abc123",
                },
                {"app_id": 11, "cluster_id": 2},
            )
            self.assertEqual(app_rows[0]["compiler"], "")
            self.assertEqual(app_rows[0]["mpi"], "")

            # Delayed non-terminal does not overwrite "r"
            self.cb_mod.spack_install(
                {"app_id": 11, "status": "i"}, {"app_id": 11, "cluster_id": 2}
            )
            self.assertEqual(app_rows[0]["status"], "r")

            # Terminal "e" updates status without clobbering spack_hash
            self.cb_mod.spack_install(
                {"app_id": 11, "status": "e"}, {"app_id": 11, "cluster_id": 2}
            )
            self.assertEqual(app_rows[0]["status"], "e")
            self.assertEqual(spack_rows[0]["spack_hash"], "abc123")

    def test_cluster_sync_default_explicit_null_out_of_order_and_missing(self):
        rows = [{"pk": 4, "status": "c"}, {"pk": 8, "status": "r"}]
        self.fake_models.Cluster = _make_in_memory_model("Cluster", rows)

        with mock.patch.dict(sys.modules, self.stubs):
            # Status "i" updates cluster in "c" without touching peer cluster.
            self.cb_mod.cluster_sync({"status": "i"}, {"cluster_id": 4})
            self.assertEqual(rows[0]["status"], "i")
            self.assertEqual(rows[1]["status"], "r")

            # Missing status defaults to "r"
            self.cb_mod.cluster_sync({}, {"cluster_id": 4})
            self.assertEqual(rows[0]["status"], "r")

            # Delayed ACK(status="i") does not revert r/e/re/s/d/t clusters.
            for protected in ("r", "e", "re", "s", "d", "t"):
                rows[0]["status"] = protected
                self.cb_mod.cluster_sync({"status": "i"}, {"cluster_id": 4})
                self.assertEqual(rows[0]["status"], protected)

            # Delayed ACK(status="r"|"e") must not resurrect d/t clusters.
            for terminal in ("d", "t"):
                rows[0]["status"] = terminal
                self.cb_mod.cluster_sync({"status": "r"}, {"cluster_id": 4})
                self.cb_mod.cluster_sync({"status": "e"}, {"cluster_id": 4})
                self.assertEqual(rows[0]["status"], terminal)

            # Explicit error status applies to active cluster
            rows[0]["status"] = "i"
            self.cb_mod.cluster_sync({"status": "e"}, {"cluster_id": 4})
            self.assertEqual(rows[0]["status"], "e")

            # Invalid non-choice status (including empty string and unhashable list) ignored
            for bad_status in ("", "invalid", ["r"]):
                self.cb_mod.cluster_sync(
                    {"status": bad_status}, {"cluster_id": 4}
                )
            self.assertEqual(rows[0]["status"], "e")

            # Explicit null status defaults cleanly to "r"
            self.cb_mod.cluster_sync({"status": None}, {"cluster_id": 4})
            self.assertEqual(rows[0]["status"], "r")

            # Missing cluster logs warning and does not raise
            self.cb_mod.cluster_sync({"status": "e"}, {"cluster_id": 999})

    def test_job_run_atomic_updates_cost_slurm_id_and_invalid_inputs(self):
        rows = [
            {
                "pk": 20,
                "cluster_id": 1,
                "status": "p",
                "slurm_jobid": None,
                "number_of_nodes": 2,
                "node_price": Decimal("3.60"),
                "runtime": None,
                "result_unit": "",
                "result_value": None,
                "job_cost": Decimal(0),
            },
            {"pk": 1, "cluster_id": 1, "status": "p", "slurm_jobid": None},
            {"pk": 20, "cluster_id": 9, "status": "p", "slurm_jobid": None},
            {
                "pk": 30,
                "cluster_id": 1,
                "status": "p",
                "slurm_jobid": None,
                "number_of_nodes": 2,
                "node_price": None,
                "runtime": None,
                "result_unit": "",
                "result_value": None,
                "job_cost": Decimal(0),
            },
        ]
        self.fake_models.Job = _make_in_memory_model("Job", rows)

        with mock.patch.dict(sys.modules, self.stubs):
            # Missing job_id in both dicts (None == None) ignored
            self.cb_mod.job_run({"status": "r"}, {"cluster_id": 1})
            # Boolean job_id (True == 1) ignored
            self.cb_mod.job_run(
                {"job_id": True, "status": "r"}, {"job_id": 1, "cluster_id": 1}
            )
            # Mismatched job_id / missing status / invalid status ignored
            self.cb_mod.job_run(
                {"job_id": 21, "status": "r"}, {"job_id": 20, "cluster_id": 1}
            )
            self.cb_mod.job_run({"job_id": 20}, {"job_id": 20, "cluster_id": 1})
            for bad_status in ("bad", ["r"]):
                self.cb_mod.job_run(
                    {"job_id": 20, "status": bad_status},
                    {"job_id": 20, "cluster_id": 1},
                )
            self.assertEqual(rows[0]["status"], "p")
            self.assertEqual(rows[1]["status"], "p")

            # Invalid slurm_job_id values (0, negative, bool, non-ASCII digit,
            # overlong string, >32-bit int, None) leave slurm_jobid unset.
            for bad_slurm_id in (
                0,
                -1,
                True,
                "abc",
                "\u00b2",
                "9" * 5000,
                2**31,
                None,
            ):
                self.cb_mod.job_run(
                    {"job_id": 30, "status": "q", "slurm_job_id": bad_slurm_id},
                    {"job_id": 30, "cluster_id": 1},
                )
                self.assertIsNone(rows[3]["slurm_jobid"], repr(bad_slurm_id))

            # Integer slurm_job_id sets slurm_jobid when currently None.
            self.cb_mod.job_run(
                {"job_id": 30, "status": "r", "slurm_job_id": 54321},
                {"job_id": 30, "cluster_id": 1},
            )
            self.assertEqual(rows[3]["slurm_jobid"], 54321)

            # Non-terminal update sets status and string slurm_jobid without touching runtime/cost
            self.cb_mod.job_run(
                {"job_id": 20, "status": "r", "slurm_job_id": "12345"},
                {"job_id": 20, "cluster_id": 1},
            )
            self.assertEqual(rows[0]["status"], "r")
            self.assertEqual(rows[0]["slurm_jobid"], 12345)
            self.assertIsNone(rows[0]["runtime"])
            self.assertEqual(rows[2]["status"], "p")

            # Existing slurm_jobid is preserved; completed job calculates cost & truncates unit
            self.cb_mod.job_run(
                {
                    "job_id": 20,
                    "status": "c",
                    "slurm_job_id": 99999,
                    "job_runtime": 1800,
                    "result_unit": "u" * 30,
                    "result_value": 12.5,
                },
                {"job_id": 20, "cluster_id": 1},
            )
            self.assertEqual(rows[0]["status"], "c")
            self.assertEqual(rows[0]["slurm_jobid"], 12345)
            self.assertEqual(rows[0]["runtime"], 1800.0)
            self.assertEqual(rows[0]["result_unit"], "u" * 20)
            self.assertEqual(rows[0]["result_value"], 12.5)
            self.assertEqual(rows[0]["job_cost"], Decimal("3.600"))

            # Delayed non-terminal update must not revert terminal "c" or wipe metrics
            self.cb_mod.job_run(
                {"job_id": 20, "status": "u"}, {"job_id": 20, "cluster_id": 1}
            )
            self.assertEqual(rows[0]["status"], "c")
            self.assertEqual(rows[0]["runtime"], 1800.0)
            self.assertEqual(rows[0]["job_cost"], Decimal("3.600"))

            # Non-numeric, bool, negative, NaN, and overflowing runtimes sanitize cleanly.
            for bad_rt, bad_rv, bad_unit, expected_unit in (
                ("bad", float("nan"), 123, ""),
                (True, True, None, ""),
                (-50, float("inf"), "s", "s"),
            ):
                self.cb_mod.job_run(
                    {
                        "job_id": 20,
                        "status": "e",
                        "job_runtime": bad_rt,
                        "result_value": bad_rv,
                        "result_unit": bad_unit,
                    },
                    {"job_id": 20, "cluster_id": 1},
                )
                self.assertEqual(rows[0]["status"], "e")
                self.assertEqual(rows[0]["runtime"], 0.0)
                self.assertIsNone(rows[0]["result_value"])
                self.assertEqual(rows[0]["result_unit"], expected_unit)
                self.assertEqual(rows[0]["job_cost"], Decimal(0))

            # Overflowing cost (> DecimalField(12, 3)) exercises both the
            # _MAX_JOB_COST bound (1e13) and quantize() InvalidOperation (1e30).
            for overflow_rt, expected_log in (
                (1e13, "exceeds field limit"),
                (1e30, "Error calculating job cost"),
            ):
                rows[0]["job_cost"] = Decimal("1.000")
                with self.assertLogs(
                    self.cb_mod.logger, level="ERROR"
                ) as logs:
                    self.cb_mod.job_run(
                        {"job_id": 20, "status": "c", "job_runtime": overflow_rt},
                        {"job_id": 20, "cluster_id": 1},
                    )
                self.assertEqual(rows[0]["job_cost"], Decimal(0))
                self.assertTrue(
                    any(expected_log in msg for msg in logs.output),
                    logs.output,
                )

            self.cb_mod.job_run(
                {"job_id": 30, "status": "c", "job_runtime": 1800},
                {"job_id": 30, "cluster_id": 1},
            )
            self.assertEqual(rows[3]["job_cost"], Decimal(0))

            # Missing job on cluster handled gracefully
            self.cb_mod.job_run(
                {"job_id": 999, "status": "c"}, {"job_id": 999, "cluster_id": 1}
            )
            self.cb_mod.job_run(
                {"job_id": 999, "status": "r"}, {"job_id": 999, "cluster_id": 1}
            )


class C2StaticAndMigrationTests(unittest.TestCase):
    """Static AST/dependency checks and SQLite migration upgrade check."""

    def test_models_removes_dill_and_keeps_migratable_c2callback_schema(self):
        src = (GHPCFE_DIR / "models.py").read_text(encoding="utf-8")
        tree = ast.parse(src)
        imported = set()
        for node in ast.walk(tree):
            if isinstance(node, ast.Import):
                imported.update(alias.name for alias in node.names)
            elif isinstance(node, ast.ImportFrom) and node.module:
                imported.add(node.module)
        self.assertNotIn("dill", imported)
        self.assertNotIn("base64", imported)
        self.assertNotIn("logging", imported)

        classes = {
            node.name: node
            for node in tree.body
            if isinstance(node, ast.ClassDef)
        }
        cb_field = classes["CallbackField"]
        self.assertEqual(
            [ast.unparse(b) for b in cb_field.bases], ["models.TextField"]
        )
        self.assertFalse(
            any(isinstance(n, ast.FunctionDef) for n in cb_field.body)
        )

        c2_cb = classes["C2Callback"]
        fields = {}
        for node in c2_cb.body:
            if isinstance(node, ast.Assign) and len(node.targets) == 1:
                fields[ast.unparse(node.targets[0])] = node.value
        self.assertNotIn("callback", fields)
        self.assertIn("callback_name", fields)
        self.assertIn("callback_data", fields)

        name_kw = {
            kw.arg: ast.unparse(kw.value)
            for kw in fields["callback_name"].keywords
        }
        data_kw = {
            kw.arg: ast.unparse(kw.value)
            for kw in fields["callback_data"].keywords
        }
        self.assertEqual(name_kw.get("default"), "''")
        self.assertEqual(data_kw.get("default"), "dict")

    def test_all_view_send_command_calls_bind_expected_callbacks_and_payloads(
        self,
    ):
        _, cb_mod, _, _, _ = _load_c2_stack(pkg_name="ofe_c2_ast_test")
        registered = set(cb_mod.RESPONSE_CALLBACKS)
        observed = {}

        for view_file in sorted(VIEWS_DIR.glob("*.py")):
            tree = ast.parse(view_file.read_text(encoding="utf-8"))
            for class_node in tree.body:
                if not isinstance(class_node, ast.ClassDef):
                    continue
                self.assertNotEqual(class_node.name, "BackendAuthUserGCP2")
                for node in ast.walk(class_node):
                    if (
                        isinstance(node, ast.Call)
                        and isinstance(node.func, ast.Attribute)
                        and node.func.attr == "send_command"
                    ):
                        kwargs = {kw.arg: kw.value for kw in node.keywords}
                        self.assertNotIn("on_response", kwargs, view_file.name)
                        self.assertIn("callback_name", kwargs, view_file.name)
                        cb_val = kwargs["callback_name"]
                        self.assertIsInstance(
                            cb_val, ast.Constant, view_file.name
                        )
                        self.assertIn(cb_val.value, registered, view_file.name)
                        cmd_arg = node.args[1]
                        self.assertIsInstance(cmd_arg, ast.Constant)
                        cb_data = {}
                        if "callback_data" in kwargs:
                            cb_data_node = kwargs["callback_data"]
                            self.assertIsInstance(cb_data_node, ast.Dict)
                            cb_data = {
                                k.value: ast.unparse(v)
                                for k, v in zip(
                                    cb_data_node.keys, cb_data_node.values
                                )
                            }
                        observed[class_node.name] = (
                            cmd_arg.value,
                            cb_val.value,
                            cb_data,
                        )

        self.assertEqual(
            observed,
            {
                "BackendCustomAppInstall": (
                    "INSTALL_APPLICATION",
                    "app_install",
                    {"app_id": "app.id"},
                ),
                "BackendSpackInstall": (
                    "SPACK_INSTALL",
                    "spack_install",
                    {"app_id": "app.id"},
                ),
                "BackendSyncCluster": (
                    "SYNC",
                    "cluster_sync",
                    {},
                ),
                "BackendJobRun": (
                    "RUN_JOB",
                    "job_run",
                    {"job_id": "job.id"},
                ),
            },
        )

    def test_dill_and_pickle_removed_from_ofe_code_and_direct_requirements(
        self,
    ):
        req_in = (OFE_DIR / "requirements.in").read_text(encoding="utf-8")
        self.assertNotIn("dill", req_in)

        req_lines = (OFE_DIR / "requirements.txt").read_text(
            encoding="utf-8"
        ).splitlines()
        dill_idx = next(
            (i for i, line in enumerate(req_lines) if line.startswith("dill==")),
            None,
        )
        if dill_idx is not None:
            stanza = [req_lines[dill_idx]]
            for line in req_lines[dill_idx + 1 :]:
                if line and not line[0].isspace():
                    break
                stanza.append(line)
            self.assertFalse(
                any("-r requirements.in" in line for line in stanza),
                f"dill still attributed to requirements.in: {stanza}",
            )

        forbidden = {
            "dill",
            "pickle",
            "cPickle",
            "marshal",
            "shelve",
            "cloudpickle",
        }
        scanned_rel_paths = set()
        for py_file in OFE_DIR.rglob("*.py"):
            rel_path = py_file.relative_to(OFE_DIR)
            rel_parts = rel_path.parts
            if rel_parts[0] in _SKIP_TOP_LEVEL_DIRS or any(
                part in _SKIP_ANY_DIRS or part.startswith(("venv", ".venv"))
                for part in rel_parts
            ):
                continue
            scanned_rel_paths.add(rel_path.as_posix())
            tree = ast.parse(py_file.read_text(encoding="utf-8"))
            for node in ast.walk(tree):
                if isinstance(node, ast.Import):
                    for alias in node.names:
                        self.assertNotIn(
                            alias.name.split(".")[0], forbidden, str(py_file)
                        )
                elif isinstance(node, ast.ImportFrom) and node.module:
                    self.assertNotIn(
                        node.module.split(".")[0], forbidden, str(py_file)
                    )
        self.assertTrue(
            {
                "website/ghpcfe/models.py",
                "website/ghpcfe/cluster_manager/c2.py",
                "infrastructure_files/gcs_bucket/clusters/ansible_setup/"
                "roles/c2_daemon/files/ghpcfe_c2daemon.py",
            }.issubset(scanned_rel_paths),
            f"Expected OFE files missing from scan: {sorted(scanned_rel_paths)}",
        )

    @unittest.skipUnless(
        importlib.util.find_spec("django") is not None,
        "Django not installed in this test environment",
    )
    def test_sqlite_migration_upgrades_legacy_c2callback_non_interactively(
        self,
    ):
        # Extract the real CallbackField and C2Callback definitions from models.py.
        models_tree = ast.parse(
            (GHPCFE_DIR / "models.py").read_text(encoding="utf-8")
        )
        extracted_defs = [
            ast.unparse(node)
            for node in models_tree.body
            if isinstance(node, ast.ClassDef)
            and node.name in ("CallbackField", "C2Callback")
        ]
        self.assertEqual(len(extracted_defs), 2)
        upgraded_models_src = (
            "import uuid\nfrom django.db import models\n\n"
            + "\n\n".join(extracted_defs)
            + "\n"
        )

        with tempfile.TemporaryDirectory() as tmpdir:
            root = Path(tmpdir)
            app_dir = root / "ghpcfe"
            (app_dir / "migrations").mkdir(parents=True)
            (app_dir / "__init__.py").write_text("", encoding="utf-8")
            (app_dir / "migrations" / "__init__.py").write_text(
                "", encoding="utf-8"
            )
            (root / "settings.py").write_text(
                textwrap.dedent(
                    f"""\
                    SECRET_KEY = "test"
                    INSTALLED_APPS = ["ghpcfe"]
                    DATABASES = {{
                        "default": {{
                            "ENGINE": "django.db.backends.sqlite3",
                            "NAME": {str(root / "db.sqlite3")!r},
                        }}
                    }}
                    """
                ),
                encoding="utf-8",
            )
            (app_dir / "models.py").write_text(
                textwrap.dedent(
                    """\
                    import uuid
                    from django.db import models

                    class CallbackField(models.TextField):
                        empty_strings_allowed = False

                    class C2Callback(models.Model):
                        ackid = models.UUIDField(
                            primary_key=True, default=uuid.uuid4, editable=False
                        )
                        callback = CallbackField()
                    """
                ),
                encoding="utf-8",
            )
            env = {
                **os.environ,
                "DJANGO_SETTINGS_MODULE": "settings",
                "PYTHONPATH": str(root),
            }

            def _run_manage(*args):
                res = subprocess.run(
                    [sys.executable, "-m", "django", *args],
                    cwd=str(root),
                    env=env,
                    stdin=subprocess.DEVNULL,
                    capture_output=True,
                    text=True,
                    timeout=30,
                    check=False,
                )
                self.assertEqual(
                    res.returncode, 0, f"{args} failed:\n{res.stderr}"
                )
                return res

            _run_manage("makemigrations", "ghpcfe", "--noinput")
            _run_manage("migrate", "--noinput")

            insert_code = textwrap.dedent(
                """\
                import django
                django.setup()
                from ghpcfe.models import C2Callback
                row = C2Callback.objects.create(callback="legacy-blob")
                print(row.ackid)
                """
            )
            legacy_id = subprocess.check_output(
                [sys.executable, "-c", insert_code],
                cwd=str(root),
                env=env,
                stdin=subprocess.DEVNULL,
                text=True,
                timeout=30,
            ).strip()

            (app_dir / "models.py").write_text(
                upgraded_models_src, encoding="utf-8"
            )
            _run_manage("makemigrations", "ghpcfe", "--noinput")
            _run_manage("migrate", "--noinput")
            _run_manage("makemigrations", "ghpcfe", "--check", "--dry-run")

            verify_code = textwrap.dedent(
                f"""\
                import django, uuid
                django.setup()
                from ghpcfe.models import C2Callback
                legacy = C2Callback.objects.get(ackid=uuid.UUID({legacy_id!r}))
                assert legacy.callback_name == "", legacy.callback_name
                assert legacy.callback_data == {{}}, legacy.callback_data
                fresh = C2Callback.objects.create(
                    callback_name="app_install",
                    callback_data={{"app_id": 5, "cluster_id": 2}},
                )
                loaded = C2Callback.objects.get(ackid=fresh.ackid)
                assert loaded.callback_name == "app_install"
                assert loaded.callback_data == {{"app_id": 5, "cluster_id": 2}}
                """
            )
            res = subprocess.run(
                [sys.executable, "-c", verify_code],
                cwd=str(root),
                env=env,
                stdin=subprocess.DEVNULL,
                capture_output=True,
                text=True,
                timeout=30,
                check=False,
            )
            self.assertEqual(res.returncode, 0, res.stderr)


if __name__ == "__main__":
    unittest.main()
