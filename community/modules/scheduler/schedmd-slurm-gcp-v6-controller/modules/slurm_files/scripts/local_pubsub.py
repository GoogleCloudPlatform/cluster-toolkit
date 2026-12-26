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


"""
Implementation of message queue that mimics interface of GCP (PubSub)[https://cloud.google.com/pubsub]

Messages are stored on controller state disk (to survive controller re-creation) with following layout:

/<controller_state_disk_mount>/<pubsub_folder>
├- <TOPIC>
|  └- <MESSAGE_ID>
└- .staging
   └- <TOPIC>
      └- <MESSAGE_ID>

One message is one immutable file, that will be deleted after acknowledgement.
NOTE: Implementation assumes that both `<TOPIC>` and `.staging/<TOPIC>` are on the same disk device,
so it can rely on atomic "move / rename" operation.
Topic names (excluding `.staging`) and entry names must be single path
components; non-regular, unreadable, or ID-mismatched entries are removed on
read, while unexpected directories are skipped without deletion.
"""
from typing import Any
import util
import json
from dataclasses import dataclass
from datetime import datetime
from pathlib import Path
import os
import stat
import uuid

import logging
log = logging.getLogger()


def _entry_path(base: Path, name: str) -> Path:
    if (
        not isinstance(name, str)
        or not name
        or name in (".", "..")
        or "/" in name
        or "\\" in name
        or "\x00" in name
    ):
        raise ValueError(f"Invalid entry name: {name!r:.128}")
    return base / name


@dataclass(frozen=True)
class Message:
    id: str
    created: datetime
    data: Any

    def to_json(self) -> dict[str, str]:
        return dict(
            id=self.id,
            created=self.created.isoformat(),
            data=self.data)
    
    @classmethod
    def from_json(cls, data: dict[str, str]) -> 'Message':
        return cls(
            id=data['id'],
            created=datetime.fromisoformat(data['created']),
            data=data['data'])

class Topic:
    """
    Acts as PubSub topic (https://cloud.google.com/pubsub/docs/reference/rest/v1/projects.topics).
    We can have multiple instances of 
    """
    def __init__(self, path: Path, staging: Path) -> None:
        self._path = path
        self._staging = staging
    
    def _gen_id(self, created: datetime) -> str:
        ts = created.strftime("%Y_%m_%d-%H_%M_%S")
        suf = str(uuid.uuid4())[:8]
        return f"{ts}-{suf}"
    
    def publish(self, data: Any) -> None:
        created = util.now()
        id = self._gen_id(created)
        msg = Message(id=id, created=created, data=data)
        
        staged = self._staging / msg.id
        dst = self._path / msg.id

        # Write to staging area first then perform atomic move
        # to prevent "reads of partial writes"
        staged.write_text(json.dumps(msg.to_json()))
        util.chown_slurm(staged)
        staged.rename(dst)


class Subscription:
    """
    Acts as PubSub subscription (https://cloud.google.com/pubsub/docs/reference/rest/v1/projects.subscriptions)
    with following settings:

    ```
    ackDeadlineSeconds = +Inf     # don't resend message that was already being delivered but not acked yet
    retainAckedMessages = False   # don't persist messages that were already acked 
    enableMessageOrdering = True  # delivers messages in chronoligical order
    messageRetentionDuration = +Inf # don't expire messages  
    deadLetterPolicy = None         # "deadlettering" is disabled, subscriber should take care of any poisonous messages
    retryPolicy = {                 # NACKed message will be re-delievered after some time
        minimumBackoff = 30s        # NOTE: Practically there is no timer, but Subscription instance will not try to re-deliver NACKed messages.
        maximumBackoff = 30s        # Assumes that slurmsync runs every 30+ sec.
    }
    ```

    IMPORTANT: Should only be run as part of slurmsync, 
    this is our way to ensure that at most one instance exists at a time.
    There is no concurancy safeguards in place, avoid multithreaded `pull`,
    while multithreaded `ack` & `modify_ack_deadline` are OK.
    """

    def __init__(self, path: Path) -> None:
        self._path: Path = path
        # contains ALL messages pulled by this subscription instance
        # both acked, nacked, and still being processed
        # used to prevent double delivery within lifetime of subscription (slurmsync)
        self._pulled: set[str] = set()

    def _delete(self, id: str) -> None:
        try:
            path = _entry_path(self._path, id)
        except ValueError:
            log.error(
                f"Skipping invalid message id during delete in {self._path}: {id!r:.128}"
            )
            return
        log.debug(f"removing {id!r:.128}")
        try:
            os.unlink(path)
        except FileNotFoundError:
            return
        except OSError:
            log.exception(f"Failed to remove message {id!r:.128} in {self._path}")

    def _read_msg(self, id: str) -> Message | None:
        try:
            path = _entry_path(self._path, id)
        except ValueError:
            log.error(
                f"Skipping invalid message id during read in {self._path}: {id!r:.128}"
            )
            return None
        fd: int | None = None
        try:
            fd = os.open(
                path,
                # O_NONBLOCK avoids blocking on a FIFO before S_ISREG checks it.
                os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK,
            )
            st = os.fstat(fd)
            if stat.S_ISDIR(st.st_mode):
                log.warning(
                    f"Skipping unexpected directory entry {id!r:.128} in {self._path}"
                )
                return None
            if not stat.S_ISREG(st.st_mode):
                raise OSError(
                    f"Unexpected non-regular message entry {id!r:.128} in {self._path}"
                )
            # Transfer ownership to os.fdopen (closes fd on error) before clearing fd.
            owned_fd = fd
            fd = None
            with os.fdopen(owned_fd, "r", encoding="utf-8") as f:
                content = json.load(f)
            msg = Message.from_json(content)
            if msg.id != id:
                raise ValueError(
                    f"Message id {msg.id!r:.128} does not match entry name {id!r:.128}"
                )
            return msg
        except FileNotFoundError:
            return None
        except Exception:
            log.exception(f"Failed to read message {id!r:.128} in {self._path}")
            self._delete(id)  # delete message to reduce "deadlettering"
            return None
        finally:
            if fd is not None:
                os.close(fd)

    def pull(self, max_messages: int) -> list[Message]:
        if not self._path.exists():
            log.warning(f"Topic {self._path} does not exist")
            return []
        res = []
        ls = sorted(os.listdir(self._path))
        for name in ls:
            msg = self._read_msg(name)
            if msg is not None and msg.id not in self._pulled:
                self._pulled.add(msg.id)
                res.append(msg)

            if len(res) >= max_messages:
                break
        return res


    def ack(self, ids: list[str]) -> None:
        for id in ids:
            self._delete(id)


    def modify_ack_deadline(self, ids: list[str], deadline: int) -> None:
        """
        Modifies the ack deadline for a specific message. 
        IMPORTANT: Only accepts deadline=0, which is a way to NACK
        Any other values are also meaningless due to ackDeadlineSeconds==+Inf
        """
        assert deadline == 0 # no op, next subscriber (slurmsync) will pick this up


# Topics and Subscriptions are singletons
# TODO: consider making thread-safe
_topics = {}
_subscriptions = {}

def _make_path(name: str, *, staging: bool = False) -> Path:
    if name == ".staging":
        raise ValueError(f"Invalid entry name: {name!r:.128}")
    base = util.slurmdirs.state / "pubsub"
    if staging:
        base = base / ".staging"
    p = _entry_path(base, name)
    p.mkdir(parents=True, exist_ok=True)
    util.chown_slurm(p)
    return p


def topic(name: str) -> Topic:
    if name not in _topics:
        _topics[name] = Topic(_make_path(name), _make_path(name, staging=True))
    return _topics[name]

def subscription(name: str) -> Subscription:
    if name not in _subscriptions:
        _subscriptions[name] = Subscription(_make_path(name))
    return _subscriptions[name]
