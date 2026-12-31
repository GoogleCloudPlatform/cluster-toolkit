# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

import errno
import json
import logging
import os

import pytest

from common import SOME_TS  # needed to add scripts/ to sys.path
import local_pubsub
import util

INVALID_NAMES = [
    "",
    ".",
    "..",
    "../outside",
    "/abs/path",
    "a/b",
    "a\\b",
    "bad\x00id",
    None,
    123,
]


def test_publish_pull_ack_round_trip(tmp_path, monkeypatch, mocker):
    state_dir = tmp_path / "state"
    state_dir.mkdir()
    monkeypatch.setattr(util.slurmdirs, "state", state_dir)
    monkeypatch.setattr(local_pubsub, "_topics", {})
    monkeypatch.setattr(local_pubsub, "_subscriptions", {})
    mocker.patch.object(util, "chown_slurm")
    mocker.patch.object(util, "now", return_value=SOME_TS)

    t = local_pubsub.topic("events")
    sub = local_pubsub.subscription("events")
    t.publish({"op": "delete", "node": "n-0"})

    msgs = sub.pull(10)
    assert len(msgs) == 1
    assert msgs[0].data == {"op": "delete", "node": "n-0"}
    assert msgs[0].created == SOME_TS
    assert (state_dir / "pubsub" / "events" / msgs[0].id).is_file()

    sub.ack([msgs[0].id])
    assert not (state_dir / "pubsub" / "events" / msgs[0].id).exists()
    assert local_pubsub.Subscription(state_dir / "pubsub" / "events").pull(10) == []


@pytest.mark.parametrize("bad_id", INVALID_NAMES)
def test_ack_rejects_invalid_ids_and_processes_remaining_batch(
    tmp_path, caplog, bad_id
):
    topic_dir = tmp_path / "topic"
    topic_dir.mkdir()
    outside = tmp_path / "outside"
    outside.write_text("keep", encoding="utf-8")
    valid = topic_dir / "valid-msg"
    valid.write_text("{}", encoding="utf-8")

    sub = local_pubsub.Subscription(topic_dir)
    with caplog.at_level(logging.ERROR):
        sub.ack([bad_id, "valid-msg"])  # type: ignore[list-item]

    assert outside.exists()
    assert not valid.exists()
    assert f"Skipping invalid message id during delete in {topic_dir}" in caplog.text


def test_ack_does_not_strip_parent_prefix_to_match_valid_file(tmp_path):
    topic_dir = tmp_path / "topic"
    topic_dir.mkdir()
    legit = topic_dir / "legit"
    legit.write_text("keep", encoding="utf-8")

    sub = local_pubsub.Subscription(topic_dir)
    sub.ack(["../legit", "/tmp/legit"])

    assert legit.exists()


@pytest.mark.parametrize("bad_id", INVALID_NAMES)
def test_read_msg_rejects_invalid_id_without_deleting(tmp_path, mocker, caplog, bad_id):
    topic_dir = tmp_path / "topic"
    topic_dir.mkdir()
    sub = local_pubsub.Subscription(topic_dir)
    delete_spy = mocker.spy(sub, "_delete")

    with caplog.at_level(logging.ERROR):
        assert sub._read_msg(bad_id) is None  # type: ignore[arg-type]

    delete_spy.assert_not_called()
    assert f"Skipping invalid message id during read in {topic_dir}" in caplog.text


def test_pull_discards_message_with_mismatched_id(tmp_path, caplog):
    topic_dir = tmp_path / "topic"
    topic_dir.mkdir()
    outside = tmp_path / "outside"
    outside.write_text("keep", encoding="utf-8")
    msg_file = topic_dir / "msg1"
    msg_file.write_text(
        json.dumps(
            {"id": "../outside", "created": SOME_TS.isoformat(), "data": {"k": 1}}
        ),
        encoding="utf-8",
    )

    sub = local_pubsub.Subscription(topic_dir)
    with caplog.at_level(logging.ERROR):
        assert sub.pull(10) == []
    assert "does not match entry name" in caplog.text
    assert not msg_file.exists()
    assert outside.read_text(encoding="utf-8") == "keep"


def test_pull_unlinks_symlink_and_dangling_symlink_without_touching_target(
    tmp_path, caplog
):
    topic_dir = tmp_path / "topic"
    topic_dir.mkdir()
    target = tmp_path / "target.json"
    expected = json.dumps(
        {"id": "link1", "created": SOME_TS.isoformat(), "data": {"k": 1}}
    )
    target.write_text(expected, encoding="utf-8")
    link = topic_dir / "link1"
    link.symlink_to(target)

    dangling_target = tmp_path / "nonexistent.json"
    dangling = topic_dir / "link2"
    dangling.symlink_to(dangling_target)

    sub = local_pubsub.Subscription(topic_dir)
    with caplog.at_level(logging.ERROR):
        assert sub.pull(10) == []
    assert (
        f"[Errno {errno.ELOOP}]" in caplog.text
        or "Too many levels of symbolic links" in caplog.text
    )
    assert not link.exists() and not link.is_symlink()
    assert not dangling.exists() and not dangling.is_symlink()
    assert target.read_text(encoding="utf-8") == expected
    assert not dangling_target.exists()


def test_pull_handles_fifo_directory_invalid_json_and_missing_entry(tmp_path, caplog):
    topic_dir = tmp_path / "topic"
    topic_dir.mkdir()
    fifo = topic_dir / "01-fifo"
    os.mkfifo(fifo)
    subdir = topic_dir / "02-dir"
    subdir.mkdir()
    bad_json = topic_dir / "03-bad"
    bad_json.write_text("[1, 2]", encoding="utf-8")
    valid = topic_dir / "04-good"
    valid.write_text(
        json.dumps({"id": "04-good", "created": SOME_TS.isoformat(), "data": "ok"}),
        encoding="utf-8",
    )

    sub = local_pubsub.Subscription(topic_dir)
    with caplog.at_level(logging.WARNING):
        msgs = sub.pull(10)

    assert [m.id for m in msgs] == ["04-good"]
    assert not fifo.exists()
    assert "Unexpected non-regular message entry" in caplog.text
    assert subdir.is_dir()
    assert f"Skipping unexpected directory entry '02-dir' in {topic_dir}" in caplog.text
    assert not bad_json.exists()

    # Concurrent removal (FileNotFoundError) is silent on both read and delete.
    caplog.clear()
    with caplog.at_level(logging.WARNING):
        assert sub._read_msg("already-gone") is None
        sub.ack(["already-gone"])
    assert caplog.records == []


@pytest.mark.parametrize("bad_name", [*INVALID_NAMES, ".staging"])
def test_topic_and_subscription_reject_invalid_names(tmp_path, monkeypatch, bad_name):
    state_dir = tmp_path / "state"
    state_dir.mkdir()
    monkeypatch.setattr(util.slurmdirs, "state", state_dir)
    monkeypatch.setattr(local_pubsub, "_topics", {})
    monkeypatch.setattr(local_pubsub, "_subscriptions", {})

    with pytest.raises(ValueError, match="Invalid entry name"):
        local_pubsub.topic(bad_name)  # type: ignore[arg-type]
    with pytest.raises(ValueError, match="Invalid entry name"):
        local_pubsub.subscription(bad_name)  # type: ignore[arg-type]
    with pytest.raises(ValueError, match="Invalid entry name"):
        local_pubsub._make_path(bad_name, staging=True)  # type: ignore[arg-type]

    assert not (state_dir / "pubsub").exists()
    assert local_pubsub._topics == {}
    assert local_pubsub._subscriptions == {}
