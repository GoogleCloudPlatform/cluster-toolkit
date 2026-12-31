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
"""Cluster Manager Backend for GHPCFE"""
import functools
import json
import logging
import re
import threading
import time
import uuid

from google.api_core.exceptions import Aborted, AlreadyExists, NotFound
from google.cloud import pubsub

from . import utils

# Note: We can't import Models here, because this module gets run as part of
# startup, and the Models haven't yet been created.
# Instead, import Models in the Callback Functions as appropriate

# pylint: disable=import-outside-toplevel

logger = logging.getLogger(__name__)

_CLUSTER_SUB_ID_RE = re.compile(r"^cluster_[0-9]+$")

# Current design:
#  - Dedicated per-cluster command topic (<c2_topic>-cmd-cluster_<id>) and
#    subscription (<c2_topic>-cluster_<id>) for FE -> cluster commands. Only
#    the FE SA publishes to command topics; each cluster SA receives ONLY
#    roles/pubsub.subscriber on its own command subscription.
#  - Dedicated per-cluster response topic (<c2_topic>-resp-cluster_<id>) and
#    FE subscription (<c2_topic>-c2resp-cluster_<id>) for cluster -> FE replies.
#    Each cluster SA receives roles/pubsub.publisher ONLY on its own response
#    topic, and the FE binds expected_source to each response subscription so a
#    compromised cluster cannot spoof another cluster's status or callbacks.

# Message data should be json-encoded.
# Message attributes are used by the C2-infrastructure - data is for programmer
# use
# Messages should have the following attributes:
#   * target={subscription_name}  (or no target, to come to FE)
#   * command=('ping', 'sub_job', etc...)
# If no 'target' (aka, coming from the clusters:
#   * source={cluster_id} - Who sent it?

# Command with response callback
#
# Commands that require a response should encode a unique key as a message
# field ('ackid').
# When receiver finishes the command, they should then send an ACK with that
# same 'ackid', and any associated data.

_c2_callbackMap = {}


def c2_ping(message, source_id):
    # Expect source_id in the form of 'cluster_{id}'
    if not isinstance(source_id, str) or not _CLUSTER_SUB_ID_RE.fullmatch(
        source_id
    ):
        logger.warning("Ignoring PING with invalid source_id %r", source_id)
        return True
    if "id" in message:
        pid = message["id"]
        logger.info(
            "Received PING id %s from cluster %s. Sending PONG", pid, source_id
        )
        _C2STATE.send_message("PONG", {"id": pid}, target=source_id)
    else:
        logger.info("Received anonymous PING from cluster %s", source_id)
    return True


def c2_pong(message, source_id):
    # Expect source_id in the form of 'cluster_{id}'
    if "id" in message:
        logger.info(
            "Received PONG id %s from cluster %s.", message["id"], source_id
        )
    else:
        logger.info("Received PONG from cluster %s", source_id)
    return True


def _is_valid_cluster_id(value):
    return isinstance(value, int) and not isinstance(value, bool) and value >= 0


# Difference between UPDATE and ACK: ACK removes the callback, UPDATE leaves it
# in place.
def _dispatch_response(message, source_id, command):
    from ..models import C2Callback

    ackid = message.get("ackid")
    logger.info("Received %s to message %s from %s", command, ackid, source_id)
    if not ackid:
        logger.error("No ackid in %s. Ignoring", command)
        return True
    try:
        ack_uuid = uuid.UUID(str(ackid))
    except (ValueError, TypeError):
        logger.warning("Invalid ackid %r in %s. Ignoring", ackid, command)
        return True
    try:
        entry = C2Callback.objects.get(ackid=ack_uuid)
    except C2Callback.DoesNotExist:
        logger.warning(
            "No callback registered for %s %s from %s",
            command,
            ackid,
            source_id,
        )
        return True

    from .c2_callbacks import RESPONSE_CALLBACKS

    data = entry.callback_data
    callback = RESPONSE_CALLBACKS.get(entry.callback_name)
    if callback is None or not isinstance(data, dict):
        if command == "ACK":
            C2Callback.objects.filter(ackid=ack_uuid).delete()
        reason = (
            f"unregistered callback {entry.callback_name!r}"
            if callback is None
            else f"invalid callback_data type {type(data).__name__}"
        )
        logger.warning(
            "Skipping %s for %s from %s: %s",
            command,
            ackid,
            source_id,
            reason,
        )
        return True

    expected_cluster_id = data.get("cluster_id")
    if not _is_valid_cluster_id(expected_cluster_id):
        logger.error(
            "%s for %s from %s has invalid stored expected cluster %r. Ignoring",
            command,
            ackid,
            source_id,
            expected_cluster_id,
        )
        return True
    payload_cluster_id = message.get("cluster_id")
    if source_id != get_cluster_sub_id(expected_cluster_id) or (
        "cluster_id" in message
        and (
            not _is_valid_cluster_id(payload_cluster_id)
            or payload_cluster_id != expected_cluster_id
        )
    ):
        logger.error(
            "%s for %s from %s (payload cluster_id=%r) did not match expected "
            "cluster %r. Ignoring",
            command,
            ackid,
            source_id,
            payload_cluster_id,
            expected_cluster_id,
        )
        return True

    logger.info(
        "Calling callback %r registered for this %s",
        entry.callback_name,
        command,
    )
    callback(message, data)
    if command == "ACK":
        C2Callback.objects.filter(ackid=ack_uuid).delete()
    return True


def cb_cluster_status(message, source_id):
    from ..models import Cluster

    try:
        cid = message["cluster_id"]
        if f"cluster_{cid}" != source_id:
            raise ValueError(
                f"Message comes from {source_id}, but claims cluster {cid}. "
                "Ignoring."
            )

        cluster = Cluster.objects.get(pk=cid)
        logger.info(
            "Cluster Status message for %s: %s", cluster.id, message["message"]
        )
        new_status = message.get("status", None)
        if new_status:
            cluster.status = new_status
            cluster.save()
    # This logs the fall-through errors
    except Exception as ex:  # pylint: disable=broad-except
        logger.error("Cluster status callback error!", exc_info=ex)
    return True


def _c2_response_callback(message, expected_source=None):
    logger.debug("Received message %s ", message)

    cmd = message.attributes.get("command", None)
    source = message.attributes.get("source", None)
    if not source:
        logger.error("Message had no Source ID")
        if expected_source:
            message.ack()
            return

    if expected_source and source != expected_source:
        logger.warning(
            "Discarding C2 response with mismatched source %r (expected %r)",
            source,
            expected_source,
        )
        message.ack()
        return

    callback = _c2_callbackMap.get(cmd)
    if callback is None:
        if cmd:
            logger.error(
                'Message requests unknown command "%s".  Discarding', cmd
            )
        else:
            logger.error(
                "Message has no command associated with it. Discarding"
            )
        message.ack()
        return

    try:
        payload = json.loads(message.data)
    except (ValueError, TypeError) as err:
        logger.warning(
            "Discarding C2 response with malformed JSON payload: %s", err
        )
        message.ack()
        return
    if not isinstance(payload, dict):
        logger.warning("Discarding C2 response with non-object JSON payload")
        message.ack()
        return
    if expected_source and "cluster_id" in payload:
        if f"cluster_{payload['cluster_id']}" != expected_source:
            logger.warning(
                "Discarding C2 response with mismatched payload "
                "cluster_id %r (expected %r)",
                payload["cluster_id"],
                expected_source,
            )
            message.ack()
            return
    authenticated_source = expected_source or source
    try:
        handled = callback(payload, source_id=authenticated_source)
    except Exception:  # pylint: disable=broad-except
        logger.exception(
            "Error running C2 %s callback from %s; nacking for redelivery",
            cmd,
            authenticated_source,
        )
        message.nack()
        return
    if handled:
        message.ack()
    else:
        message.nack()


class _C2State:
    """Internal pubsub state management"""

    def __init__(self):
        self._pub_client = None
        self._sub_client = None
        self._resp_futures = {}
        self._lock = threading.Lock()
        self._project_id = None
        self._topic = None
        self._resp_topic_path = None

    @property
    def sub_client(self):
        if not self._sub_client:
            self._sub_client = pubsub.SubscriberClient()
        return self._sub_client

    @property
    def pub_client(self):
        if not self._pub_client:
            self._pub_client = pubsub.PublisherClient()
        return self._pub_client

    def _ensure_topic(self, topic_path):
        try:
            self.pub_client.create_topic(request={"name": topic_path})
            logger.info("PubSub Topic %s created", topic_path)
        except AlreadyExists:
            logger.info("PubSub Topic %s already exists", topic_path)
        return topic_path

    def get_command_topic_path(self, sub_id):
        topic_id = f"{self._topic}-cmd-{sub_id}"
        return self.pub_client.topic_path(self._project_id, topic_id)

    def get_response_topic_path(self, sub_id):
        topic_id = f"{self._topic}-resp-{sub_id}"
        return self.pub_client.topic_path(self._project_id, topic_id)

    def get_response_subscription_path(self, sub_id):
        return self.get_subscription_path(f"c2resp-{sub_id}")

    def _cancel_response_listener(self, sub_id):
        with self._lock:
            fut = self._resp_futures.pop(sub_id, None)
        if fut is not None:
            try:
                fut.cancel()
            except Exception as err:  # pylint: disable=broad-except
                logger.warning(
                    "Error cancelling response pull future for %s: %s",
                    sub_id,
                    err,
                )

    def _start_cluster_response_listener(self, sub_id, resp_sub_path):
        with self._lock:
            existing = self._resp_futures.get(sub_id)
            if existing is not None and not existing.done():
                return
            fut = self.sub_client.subscribe(
                resp_sub_path,
                callback=functools.partial(
                    _c2_response_callback, expected_source=sub_id
                ),
            )
            self._resp_futures[sub_id] = fut

        def _on_done(done_fut):
            with self._lock:
                if self._resp_futures.get(sub_id) is done_fut:
                    self._resp_futures.pop(sub_id, None)
            if not done_fut.cancelled():
                try:
                    done_fut.result()
                except Exception as err:  # pylint: disable=broad-except
                    logger.error(
                        "C2 response listener for %s stopped unexpectedly: %s",
                        resp_sub_path,
                        err,
                    )

        fut.add_done_callback(_on_done)

    def _ensure_cluster_response_channel(self, sub_id):
        if not isinstance(sub_id, str) or not _CLUSTER_SUB_ID_RE.fullmatch(
            sub_id
        ):
            raise ValueError(f"Invalid C2 cluster sub_id: {sub_id!r}")
        resp_topic_path = self._ensure_topic(
            self.get_response_topic_path(sub_id)
        )
        resp_sub_path = self.get_or_create_subscription(
            f"c2resp-{sub_id}",
            filter_target=False,
            topic_path=resp_topic_path,
        )
        self._start_cluster_response_listener(sub_id, resp_sub_path)
        return resp_topic_path

    def startup(self):
        conf = utils.load_config()
        self._project_id = conf["server"]["gcp_project"]
        self._topic = conf["server"]["c2_topic"]
        self._resp_topic_path = self.pub_client.topic_path(
            self._project_id, f"{self._topic}-c2resp"
        )
        self._discover_cluster_response_subscriptions()
        self._warn_if_legacy_topic_exists()
        # TODO: Currently no clean shutdown method

    def _discover_cluster_response_subscriptions(self):
        pattern = re.compile(
            rf"^projects/[^/]+/subscriptions/{re.escape(self._topic)}-c2resp-(cluster_[0-9]+)$"
        )
        try:
            subs = self.sub_client.list_subscriptions(
                request={"project": f"projects/{self._project_id}"}
            )
            for sub in subs:
                sub_name = getattr(sub, "name", "")
                if getattr(sub, "topic", "") == "_deleted-topic_":
                    continue
                match = pattern.fullmatch(sub_name)
                if match:
                    try:
                        self._start_cluster_response_listener(
                            match.group(1), sub_name
                        )
                    except Exception as err:  # pylint: disable=broad-except
                        logger.warning(
                            "Could not start C2 response listener for %s: %s",
                            sub_name,
                            err,
                        )
        except Exception as err:  # pylint: disable=broad-except
            logger.warning(
                "Could not list existing per-cluster C2 response "
                "subscriptions on startup: %s",
                err,
            )

    def _warn_if_legacy_topic_exists(self):
        for legacy_name in (self._topic, f"{self._topic}-c2resp"):
            legacy_topic_path = self.pub_client.topic_path(
                self._project_id, legacy_name
            )
            try:
                self.pub_client.get_topic(request={"topic": legacy_topic_path})
            except NotFound:
                continue
            except Exception as err:  # pylint: disable=broad-except
                logger.warning(
                    "Could not check for legacy C2 topic %s: %s",
                    legacy_topic_path,
                    err,
                )
                continue
            logger.critical(
                "Legacy shared C2 Pub/Sub topic %s still exists. Delete this "
                "topic and migrate existing clusters per "
                "docs/ClusterCommandControl.md so legacy cluster service "
                "accounts cannot publish to a shared topic.",
                legacy_topic_path,
            )

    def get_subscription_path(self, sub_id):
        sub_id = f"{self._topic}-{sub_id}"
        return self.sub_client.subscription_path(self._project_id, sub_id)

    def get_or_create_subscription(
        self, sub_id, filter_target=True, service_account=None, topic_path=None
    ):
        sub_path = self.get_subscription_path(sub_id)
        if topic_path is None:
            if filter_target:
                topic_path = self._ensure_topic(
                    self.get_command_topic_path(sub_id)
                )
            else:
                raise ValueError(
                    "topic_path is required when filter_target=False"
                )

        request = {"name": sub_path, "topic": topic_path}
        if filter_target:
            request["filter"] = f'attributes.target="{sub_id}"'
        else:
            request["filter"] = "NOT attributes:target"

        try:
            # Create subscription if it doesn't already exist
            self.sub_client.create_subscription(request=request)
            logger.info("PubSub Subscription %s created", sub_path)

            if service_account:
                self.setup_service_account(sub_id, service_account)

        except AlreadyExists:
            # A subscription with this name already exists. After an OFE
            # teardown/redeploy under the same deployment name (or migration
            # from the legacy shared topic) the old subscription may be bound
            # to a deleted or mismatched topic. Recreate it against the
            # expected topic when the binding no longer matches.
            existing = self.sub_client.get_subscription(
                request={"subscription": sub_path}
            )
            if existing.topic != topic_path:
                logger.warning(
                    "PubSub Subscription %s bound to stale topic %s "
                    "(expected %s); recreating",
                    sub_path,
                    existing.topic,
                    topic_path,
                )
                is_resp_sub = isinstance(sub_id, str) and sub_id.startswith(
                    "c2resp-"
                )
                if is_resp_sub:
                    self._cancel_response_listener(sub_id[len("c2resp-") :])
                self.sub_client.delete_subscription(
                    request={"subscription": sub_path}
                )
                self.sub_client.create_subscription(request=request)
                if is_resp_sub:
                    # Cancel any doomed listener started by a concurrent
                    # send_message while delete/create RPCs were in flight.
                    self._cancel_response_listener(sub_id[len("c2resp-") :])
                if service_account:
                    self.setup_service_account(sub_id, service_account)
            else:
                logger.info("PubSub Subscription %s already exists", sub_path)

        if filter_target and _CLUSTER_SUB_ID_RE.fullmatch(str(sub_id)):
            self._ensure_cluster_response_channel(sub_id)

        return sub_path

    @staticmethod
    def _has_iam_condition(binding):
        cond = getattr(binding, "condition", None)
        return bool(cond and getattr(cond, "expression", ""))

    @classmethod
    def _add_iam_member(cls, policy, role, member):
        for binding in policy.bindings:
            if binding.role == role and not cls._has_iam_condition(binding):
                if member in binding.members:
                    return False
                binding.members.append(member)
                return True
        policy.bindings.add(role=role, members=[member])
        return True

    @classmethod
    def _preserve_policy_version(cls, policy):
        has_conditions = any(
            cls._has_iam_condition(b) for b in policy.bindings
        )
        if has_conditions or getattr(policy, "version", 0) >= 3:
            policy.version = 3

    @classmethod
    def _remove_iam_member(cls, policy, role, member):
        changed = False
        deleted_prefix = f"deleted:{member}?"
        for idx in range(len(policy.bindings) - 1, -1, -1):
            binding = policy.bindings[idx]
            if binding.role == role and not cls._has_iam_condition(binding):
                to_remove = [
                    m
                    for m in binding.members
                    if m == member or m.startswith(deleted_prefix)
                ]
                for m in to_remove:
                    binding.members.remove(m)
                    changed = True
                if not binding.members:
                    del policy.bindings[idx]
        return changed

    @classmethod
    def _update_iam_policy(cls, client, resource, mutator, max_retries=5):
        """Read-modify-write IAM policy with v3 condition support and Aborted retry."""
        for attempt in range(max_retries):
            policy = client.get_iam_policy(
                request={
                    "resource": resource,
                    "options": {"requested_policy_version": 3},
                }
            )
            if not mutator(policy):
                return
            cls._preserve_policy_version(policy)
            try:
                client.set_iam_policy(
                    request={"resource": resource, "policy": policy}
                )
                return
            except Aborted:
                if attempt == max_retries - 1:
                    raise
                time.sleep(0.1 * (attempt + 1))

    def setup_service_account(self, sub_id, service_account):
        sub_path = self.get_subscription_path(sub_id)
        resp_topic_path = self._ensure_cluster_response_channel(sub_id)
        member = f"serviceAccount:{service_account}"
        # Grant two least-privilege policies:
        # 1. roles/pubsub.subscriber on this cluster's own command subscription
        # 2. roles/pubsub.publisher ONLY on this cluster's own response topic
        #    (never on any command topic or any peer cluster's response topic).

        self._update_iam_policy(
            self.sub_client,
            sub_path,
            lambda policy: self._add_iam_member(
                policy, "roles/pubsub.subscriber", member
            ),
        )
        self._update_iam_policy(
            self.pub_client,
            resp_topic_path,
            lambda policy: self._add_iam_member(
                policy, "roles/pubsub.publisher", member
            ),
        )

    def delete_subscription(self, sub_id, service_account):
        self._cancel_response_listener(sub_id)

        sub_path = self.get_subscription_path(sub_id)
        try:
            self.sub_client.delete_subscription(
                request={"subscription": sub_path}
            )
        except NotFound:
            logger.info("PubSub Subscription %s already deleted", sub_path)

        cmd_topic_path = self.get_command_topic_path(sub_id)
        try:
            self.pub_client.delete_topic(request={"topic": cmd_topic_path})
        except NotFound:
            logger.info("PubSub Topic %s already deleted", cmd_topic_path)

        resp_sub_path = self.get_response_subscription_path(sub_id)
        try:
            self.sub_client.delete_subscription(
                request={"subscription": resp_sub_path}
            )
        except NotFound:
            logger.info(
                "PubSub Subscription %s already deleted", resp_sub_path
            )
        # Cancel again in case a concurrent send_message re-subscribed before
        # delete_subscription completed.
        self._cancel_response_listener(sub_id)

        resp_topic_path = self.get_response_topic_path(sub_id)
        try:
            self.pub_client.delete_topic(request={"topic": resp_topic_path})
        except NotFound:
            logger.info("PubSub Topic %s already deleted", resp_topic_path)

        if service_account:
            member = f"serviceAccount:{service_account}"
            # Best-effort revoke from legacy shared response topic if it still exists.
            try:
                self._update_iam_policy(
                    self.pub_client,
                    self._resp_topic_path,
                    lambda policy: self._remove_iam_member(
                        policy, "roles/pubsub.publisher", member
                    ),
                )
            except NotFound:
                pass

    def send_message(self, command, message, target, extra_attrs=None):
        extra_attrs = extra_attrs if extra_attrs else {}
        if not isinstance(target, str) or not _CLUSTER_SUB_ID_RE.fullmatch(
            target
        ):
            raise ValueError(f"Invalid C2 target: {target!r}")
        if command != "PONG":
            try:
                self._start_cluster_response_listener(
                    target, self.get_response_subscription_path(target)
                )
            except Exception as err:  # pylint: disable=broad-except
                logger.warning(
                    "Could not ensure C2 response listener for %s: %s",
                    target,
                    err,
                )
        cmd_topic_path = self.get_command_topic_path(target)
        future = self.pub_client.publish(
            cmd_topic_path,
            bytes(json.dumps(message), "utf-8"),
            target=target,
            command=command,
            **extra_attrs,
        )

        def _log_publish_error(fut):
            try:
                fut.result()
            except Exception as err:  # pylint: disable=broad-except
                logger.error(
                    "Failed to publish C2 command %s to %s: %s",
                    command,
                    cmd_topic_path,
                    err,
                )

        future.add_done_callback(_log_publish_error)
        return future


_C2STATE = None


def get_cluster_sub_id(cluster_id):
    return f"cluster_{cluster_id}"


def get_cluster_command_topic_path(cluster_id):
    return _C2STATE.get_command_topic_path(get_cluster_sub_id(cluster_id))


def get_cluster_response_topic_path(cluster_id):
    return _C2STATE.get_response_topic_path(get_cluster_sub_id(cluster_id))


def get_cluster_response_subscription_path(cluster_id):
    return _C2STATE.get_response_subscription_path(
        get_cluster_sub_id(cluster_id)
    )


def get_cluster_subscription_path(cluster_id):
    return _C2STATE.get_subscription_path(get_cluster_sub_id(cluster_id))


def create_cluster_subscription(cluster_id):
    return _C2STATE.get_or_create_subscription(
        get_cluster_sub_id(cluster_id), filter_target=True
    )


def add_cluster_subscription_service_account(cluster_id, service_account):
    return _C2STATE.setup_service_account(
        get_cluster_sub_id(cluster_id), service_account
    )


def delete_cluster_subscription(cluster_id, service_account=None):
    return _C2STATE.delete_subscription(
        get_cluster_sub_id(cluster_id), service_account=service_account
    )


def get_topic_path(cluster_id):
    """Return the per-cluster response topic path for cluster_id."""
    return get_cluster_response_topic_path(cluster_id)


def startup():
    global _C2STATE
    if _C2STATE:
        logger.error("ERROR:  C&C PubSub already started!")
        return

    # Register command handlers before starting per-cluster streaming pull
    # threads so queued messages delivered during startup are never dropped.
    # Difference between UPDATE and ACK: ACK removes the callback, UPDATE
    # leaves it in place.
    register_command("ACK", functools.partial(_dispatch_response, command="ACK"))
    register_command(
        "UPDATE", functools.partial(_dispatch_response, command="UPDATE")
    )
    register_command("PING", c2_ping)
    register_command("PONG", c2_pong)
    register_command("CLUSTER_STATUS", cb_cluster_status)

    _C2STATE = _C2State()
    _C2STATE.startup()


def send_command(
    cluster_id, cmd, data, callback_name=None, callback_data=None
):
    if not _is_valid_cluster_id(cluster_id):
        raise ValueError(f"Invalid cluster_id: {cluster_id!r}")
    outbound = dict(data)
    callback_entry = None
    if callback_name is not None:
        from ..models import C2Callback
        from .c2_callbacks import RESPONSE_CALLBACKS

        if (
            not isinstance(callback_name, str)
            or callback_name not in RESPONSE_CALLBACKS
        ):
            raise ValueError(
                f"Unknown C2 response callback: {callback_name!r}"
            )
        if callback_data is None:
            stored_data = {}
        elif isinstance(callback_data, dict):
            stored_data = dict(callback_data)
        else:
            raise TypeError("callback_data must be a dict")
        stored_data["cluster_id"] = cluster_id
        json.dumps(stored_data, allow_nan=False)

        callback_entry = C2Callback.objects.create(
            callback_name=callback_name,
            callback_data=stored_data,
        )
        outbound["ackid"] = str(callback_entry.ackid)
    elif callback_data is not None:
        raise ValueError(
            "callback_data cannot be provided without callback_name"
        )
    try:
        _C2STATE.send_message(
            command=cmd, message=outbound, target=get_cluster_sub_id(cluster_id)
        )
    except Exception:
        if callback_entry is not None:
            try:
                callback_entry.delete()
            except Exception:  # pylint: disable=broad-except
                logger.exception(
                    "Failed to delete C2Callback %s after send_message error",
                    callback_entry.ackid,
                )
        raise
    return outbound.get("ackid")


def send_update(cluster_id, comm_id, data):
    # comm_id is result from `send_command()`
    data["ackid"] = comm_id
    _C2STATE.send_message(
        command="UPDATE", message=data, target=get_cluster_sub_id(cluster_id)
    )


def register_command(command_id, callback):
    _c2_callbackMap[command_id] = callback

def _cloud_build_logs_callback(message):
    import json
    try:
        raw_data = message.data.decode("utf-8")
        logger.debug("Received Pub/Sub message: %s", raw_data)
        log_entry = json.loads(raw_data)
        logger.debug("Parsed log entry: %s", log_entry)

        # Try to get the full build object from jsonPayload or protoPayload.
        build = log_entry.get("jsonPayload", {}).get("build")
        if not build:
            build = log_entry.get("protoPayload", {}).get("build")

        # If still no build object, use fallback: look for final step messages.
        if not build:
            build_id = log_entry.get("resource", {}).get("labels", {}).get("build_id")
            text = log_entry.get("textPayload", "").strip().upper()
            if text in ["DONE", "PUSH"]:
                status_str = "SUCCESS"
                logger.info("Interpreting textPayload '%s' as final success for build_id=%s", text, build_id)
            elif "FAIL" in text or "ERROR" in text or "CANCELLED" in text or "FAILED" in text:
                status_str = "FAILURE"
                logger.info("Interpreting textPayload '%s' as failure for build_id=%s", text, build_id)
            else:
                logger.debug("Ignoring non-final log for build_id=%s with textPayload: %s", build_id, text)
                message.ack()
                return
        else:
            build_id = build.get("id")
            status_str = build.get("status")
            logger.info("Extracted build object: build_id=%s, status=%s", build_id, status_str)

        logger.info("Processing Cloud Build log for build_id=%s with status=%s", build_id, status_str)

        # Only update if final status is reached.
        if status_str in ["SUCCESS", "FAILURE", "CANCELLED", "ERROR"]:
            from ..models import ContainerRegistry
            updated_count = 0
            for reg in ContainerRegistry.objects.all():
                modified = False
                for binfo in reg.build_info:
                    if binfo.get("build_id") == build_id:
                        logger.info("Before update for build_id=%s: current status=%s", build_id, binfo.get("status"))
                        if status_str == "SUCCESS":
                            binfo["status"] = "s"
                        elif status_str in ["FAILURE", "CANCELLED", "ERROR"]:
                            binfo["status"] = "f"
                        logger.info("After update for build_id=%s: new status=%s", build_id, binfo["status"])
                        modified = True
                if modified:
                    logger.info("Saving updated status for build_id=%s in registry ID %s", build_id, reg.id)
                    reg.save(update_fields=["build_info"])
                    updated_count += 1
            if updated_count:
                logger.info("Updated %d ContainerRegistry record(s) for build_id=%s", updated_count, build_id)
            else:
                logger.warning("No ContainerRegistry record updated for build_id=%s", build_id)
        else:
            logger.debug("Log for build_id=%s has non-final status (%s); no DB update.", build_id, status_str)

        message.ack()
        logger.debug("Message acknowledged for build_id=%s", build_id)

    except Exception as e:
        logger.exception("Error processing Cloud Build log entry: %s", e)
        message.nack()


def start_cloud_build_log_subscriber():
    conf = utils.load_config()
    project_id = conf["server"]["gcp_project"]
    deployment_name = conf["server"]["deployment_name"]
    subscription_id = f"{deployment_name}-build-logs-sub"

    subscriber = pubsub.SubscriberClient()
    subscription_path = subscriber.subscription_path(project_id, subscription_id)

    logger.info("Starting Cloud Build subscription: %s", subscription_path)
    subscriber.subscribe(subscription_path, callback=_cloud_build_logs_callback)
    logger.info("Cloud Build subscriber started.")
