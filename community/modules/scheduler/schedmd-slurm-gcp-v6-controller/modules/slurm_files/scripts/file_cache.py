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

"""Per-user JSON file cache stored under /run, /var/lib/slurm, or ~/.cache.

Creates 0o700 cache directories and writes 0o600 entries atomically via dir_fd,
falling back to NoCache when no suitable base directory is available.
"""

import contextlib
import dataclasses
import json
import logging
import os
import pwd
import stat
import uuid
from pathlib import Path
from typing import Any

log = logging.getLogger()

_ROOT_BASE = Path("/run")
# Mirrors util.slurmdirs.home; kept stdlib-only to avoid circular imports with util.py.
_SLURM_HOME = Path("/var/lib/slurm")
_CACHE_DIR_NAME = "slurm_gcp_cache"


def _validate_name(name: str) -> None:
    if (
        not isinstance(name, str)
        or not name
        or name in (".", "..")
        or "/" in name
        or "\\" in name
        or "\x00" in name
    ):
        raise ValueError(f"Invalid cache name: {name!r:.128}")


def _json_default(obj: Any) -> Any:
    if dataclasses.is_dataclass(obj) and not isinstance(obj, type):
        return dataclasses.asdict(obj)
    raise TypeError(f"Object of type {type(obj).__name__} is not JSON serializable")


def _open_owned_dir(
    path: Path | str, uid: int, *, dir_fd: int | None = None
) -> int | None:
    try:
        fd = os.open(
            path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=dir_fd
        )
    except OSError:
        return None
    try:
        st = os.fstat(fd)
        if st.st_uid == uid and (st.st_mode & 0o022) == 0:
            return fd
    except OSError:
        pass
    os.close(fd)
    return None


def _ensure_subdir(
    parent_fd: int, name: str, uid: int, *, private: bool = False
) -> int | None:
    try:
        os.mkdir(name, mode=0o700, dir_fd=parent_fd)
    except FileExistsError:
        pass
    except OSError:
        return None
    fd = _open_owned_dir(name, uid, dir_fd=parent_fd)
    # private=False preserves existing permissions on shared dirs like ~/.cache.
    if fd is None or not private:
        return fd
    try:
        if (os.fstat(fd).st_mode & 0o077) != 0:
            os.fchmod(fd, 0o700)
        return fd
    except OSError:
        os.close(fd)
        return None


def _open_cache_base_dir(uid: int) -> tuple[Path, int] | None:
    if uid == 0:
        fd = _open_owned_dir(_ROOT_BASE, 0)
        return (_ROOT_BASE, fd) if fd is not None else None
    fd = _open_owned_dir(_SLURM_HOME, uid)
    if fd is not None:
        return _SLURM_HOME, fd

    candidates: list[Path] = []
    try:
        candidates.append(Path.home())
    except RuntimeError:
        pass
    try:
        pw_dir_str = pwd.getpwuid(uid).pw_dir
    except KeyError:
        pw_dir_str = ""
    if pw_dir_str:
        pw_dir = Path(pw_dir_str)
        if pw_dir not in candidates:
            candidates.append(pw_dir)

    for home in candidates:
        if not home.is_absolute():
            continue
        home_fd = _open_owned_dir(home, uid)
        if home_fd is None:
            continue
        try:
            dot_fd = _ensure_subdir(home_fd, ".cache", uid)
        finally:
            os.close(home_fd)
        if dot_fd is not None:
            return home / ".cache", dot_fd
    return None


class FileCache:
    def __init__(self, path: Path) -> None:
        self.path = path

    def _open_dir(self, key: str) -> tuple[int, int] | None:
        try:
            _validate_name(key)
        except ValueError:
            log.warning(f"Invalid cache key: {key!r:.128}")
            return None
        uid = os.geteuid()
        dfd = _open_owned_dir(self.path, uid)
        if dfd is None:
            log.warning(f"Ignoring unexpected cache directory at {self.path}")
            return None
        return uid, dfd

    def get(self, key: str) -> Any | None:
        opened = self._open_dir(key)
        if opened is None:
            return None
        uid, dfd = opened
        fd: int | None = None
        try:
            try:
                fd = os.open(
                    key,
                    # O_NONBLOCK avoids blocking on a FIFO before S_ISREG checks it.
                    os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK,
                    dir_fd=dfd,
                )
            finally:
                os.close(dfd)
            st = os.fstat(fd)
            if (
                not stat.S_ISREG(st.st_mode)
                or st.st_uid != uid
                or (st.st_mode & 0o022) != 0
            ):
                log.warning(
                    f"Ignoring unexpected cache entry {key!r:.128} in {self.path} "
                    f"(mode={oct(st.st_mode)}, uid={st.st_uid}, expected_uid={uid})"
                )
                return None
            # Transfer ownership to os.fdopen (closes fd on error) before clearing fd.
            owned_fd = fd
            fd = None
            with os.fdopen(owned_fd, "r", encoding="utf-8") as f:
                return json.load(f)
        except FileNotFoundError:
            return None
        except Exception as e:
            log.warning(
                f"Failed to read cached value {key!r:.128} in {self.path}: "
                f"{str(e)[:200]!r}"
            )
            return None
        finally:
            if fd is not None:
                os.close(fd)

    def set(self, key: str, data: Any) -> None:
        opened = self._open_dir(key)
        if opened is None:
            return
        _, dfd = opened
        tmp_name: str | None = None
        try:
            candidate = f".tmp-{uuid.uuid4().hex}"
            fd = os.open(
                candidate,
                os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW,
                0o600,
                dir_fd=dfd,
            )
            tmp_name = candidate
            with os.fdopen(fd, "w", encoding="utf-8") as f:
                json.dump(data, f, default=_json_default)
            os.replace(tmp_name, key, src_dir_fd=dfd, dst_dir_fd=dfd)
            tmp_name = None
        except Exception as e:
            log.warning(
                f"Failed to write cached value {key!r:.128} in {self.path}: "
                f"{str(e)[:200]!r}"
            )
        finally:
            if tmp_name is not None:
                with contextlib.suppress(OSError):
                    os.unlink(tmp_name, dir_fd=dfd)
            os.close(dfd)


class NoCache:
    def get(self, key: str) -> Any:
        log.debug("No cache used")
        return None

    def set(self, key: str, data: Any) -> None:
        log.debug("No cache used")


def cache(name: str) -> FileCache | NoCache:
    _validate_name(name)
    try:
        uid = os.geteuid()
        base_info = _open_cache_base_dir(uid)
        if base_info is None:
            log.debug(
                f"No suitable cache directory available (uid={uid}); using NoCache"
            )
            return NoCache()
        path, cur_fd = base_info
        for part in (_CACHE_DIR_NAME, name):
            try:
                path = path / part
                next_fd = _ensure_subdir(cur_fd, part, uid, private=True)
            finally:
                os.close(cur_fd)
            if next_fd is None:
                log.warning(
                    f"Unable to prepare cache directory {path} (uid={uid}); using NoCache"
                )
                return NoCache()
            cur_fd = next_fd
        os.close(cur_fd)
        return FileCache(path)
    except Exception:
        log.exception("Failed to create cache, falling back to NoCache")
        return NoCache()
