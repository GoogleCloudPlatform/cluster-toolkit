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
import stat
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from types import SimpleNamespace

import pytest

import common  # noqa: F401  # needed to add scripts/ to sys.path
import file_cache
from util import AcceleratorInfo, MachineType

INVALID_NAMES = ["../x", "/abs", "", ".", "..", "a/b", "a\\b", "a\x00b", None, 42]
_REAL_GETEUID = os.geteuid
_REAL_FSTAT = os.fstat


def _with_uid(st: os.stat_result, uid: int) -> os.stat_result:
    return os.stat_result(
        (
            st.st_mode,
            st.st_ino,
            st.st_dev,
            st.st_nlink,
            uid,
            st.st_gid,
            st.st_size,
            st.st_atime,
            st.st_mtime,
            st.st_ctime,
        )
    )


def _mock_uid(
    mocker, target_uid: int, uid_overrides: dict[int, int] | None = None
) -> None:
    real_uid = _REAL_GETEUID()
    overrides = uid_overrides or {}

    def fake_fstat(fd: int) -> os.stat_result:
        st = _REAL_FSTAT(fd)
        if st.st_ino in overrides:
            return _with_uid(st, overrides[st.st_ino])
        return _with_uid(st, target_uid) if st.st_uid == real_uid else st

    mocker.patch("os.geteuid", return_value=target_uid)
    mocker.patch("os.fstat", side_effect=fake_fstat)


def _isolate_cache_roots(
    mocker,
    tmp_path: Path,
    *,
    uid: int = 1234,
    root_base: Path | None = None,
    slurm_home: Path | None = None,
    home: Path | None = None,
    pw_dir: Path | str | None = None,
    uid_overrides: dict[int, int] | None = None,
) -> None:
    _mock_uid(mocker, uid, uid_overrides=uid_overrides)
    mocker.patch.object(file_cache, "_ROOT_BASE", root_base or tmp_path / "missing_run")
    mocker.patch.object(
        file_cache, "_SLURM_HOME", slurm_home or tmp_path / "missing_slurm"
    )
    if home is None:
        mocker.patch.object(Path, "home", side_effect=RuntimeError("no home"))
    else:
        mocker.patch.object(Path, "home", return_value=home)
    if pw_dir is None:
        mocker.patch.object(file_cache.pwd, "getpwuid", side_effect=KeyError(uid))
    else:
        mocker.patch.object(
            file_cache.pwd, "getpwuid", return_value=SimpleNamespace(pw_dir=str(pw_dir))
        )


def test_file_cache_json_round_trip_and_mode(tmp_path):
    cache_dir = tmp_path / "cache"
    cache_dir.mkdir(mode=0o700)
    fc = file_cache.FileCache(cache_dir)
    mt = MachineType(
        name="a3-highgpu-8g",
        guest_cpus=208,
        memory_mb=1914880,
        accelerators=[AcceleratorInfo(type="nvidia-h100-80gb", count=8)],
    )
    fc.set("tpl-1", {"name": "tpl-1", "machine_type": mt, "gpu": mt.accelerators[0]})

    entry = cache_dir / "tpl-1"
    assert stat.S_IMODE(entry.stat().st_mode) == 0o600
    raw = json.loads(entry.read_text(encoding="utf-8"))
    assert raw["machine_type"]["name"] == "a3-highgpu-8g"
    assert fc.get("tpl-1") == raw


def test_file_cache_concurrent_writes_leave_no_temp_files(tmp_path):
    cache_dir = tmp_path / "cache"
    cache_dir.mkdir(mode=0o700)
    fc = file_cache.FileCache(cache_dir)

    def worker(i: int) -> None:
        fc.set("shared", {"iter": i})
        val = fc.get("shared")
        assert isinstance(val, dict) and isinstance(val.get("iter"), int)

    with ThreadPoolExecutor(max_workers=8) as pool:
        list(pool.map(worker, range(40)))

    assert sorted(p.name for p in cache_dir.iterdir()) == ["shared"]
    assert isinstance(fc.get("shared"), dict)


@pytest.mark.parametrize("bad_value", [{"obj": object()}, MachineType])
def test_file_cache_unserializable_value_cleans_up_temp_file(
    tmp_path, caplog, bad_value
):
    cache_dir = tmp_path / "cache"
    cache_dir.mkdir(mode=0o700)
    fc = file_cache.FileCache(cache_dir)
    with caplog.at_level(logging.WARNING):
        fc.set("bad", bad_value)

    assert list(cache_dir.iterdir()) == []
    assert "Failed to write cached value" in caplog.text


def test_file_cache_set_replace_failure_cleans_up_temp_file(tmp_path, mocker, caplog):
    cache_dir = tmp_path / "cache"
    cache_dir.mkdir(mode=0o700)
    mocker.patch("os.replace", side_effect=OSError("disk full"))
    fc = file_cache.FileCache(cache_dir)

    with caplog.at_level(logging.WARNING):
        fc.set("entry", {"ok": True})

    assert list(cache_dir.iterdir()) == []
    assert "Failed to write cached value" in caplog.text


def test_file_cache_get_miss_is_silent(tmp_path, caplog):
    cache_dir = tmp_path / "cache"
    cache_dir.mkdir(mode=0o700)
    fc = file_cache.FileCache(cache_dir)
    with caplog.at_level(logging.DEBUG):
        assert fc.get("missing") is None
    assert caplog.records == []


def test_file_cache_get_non_json_bytes_returns_none(tmp_path, caplog):
    cache_dir = tmp_path / "cache"
    cache_dir.mkdir(mode=0o700)
    entry = cache_dir / "legacy"
    entry.write_bytes(b"\x80\x04\x95\x00")
    entry.chmod(0o600)
    fc = file_cache.FileCache(cache_dir)
    with caplog.at_level(logging.WARNING):
        assert fc.get("legacy") is None
    assert "Failed to read cached value" in caplog.text


def test_file_cache_get_rejects_symlink_and_fifo(tmp_path, caplog):
    outside = tmp_path / "outside.json"
    outside.write_text('{"ok": true}', encoding="utf-8")
    outside.chmod(0o600)
    cache_dir = tmp_path / "cache"
    cache_dir.mkdir(mode=0o700)
    (cache_dir / "link").symlink_to(outside)
    os.mkfifo(cache_dir / "pipe", mode=0o600)

    fc = file_cache.FileCache(cache_dir)
    with caplog.at_level(logging.WARNING):
        assert fc.get("link") is None
        assert "Failed to read cached value" in caplog.text
        assert (
            f"[Errno {errno.ELOOP}]" in caplog.text
            or "Too many levels of symbolic links" in caplog.text
        )
        caplog.clear()
        assert fc.get("pipe") is None
        assert "Ignoring unexpected cache entry" in caplog.text


@pytest.mark.parametrize("mode", [0o664, 0o646])
def test_file_cache_get_rejects_writable_entry(tmp_path, caplog, mode):
    cache_dir = tmp_path / "cache"
    cache_dir.mkdir(mode=0o700)
    entry = cache_dir / "entry"
    entry.write_text('{"ok": true}', encoding="utf-8")
    entry.chmod(mode)

    fc = file_cache.FileCache(cache_dir)
    with caplog.at_level(logging.WARNING):
        assert fc.get("entry") is None
    assert "Ignoring unexpected cache entry" in caplog.text


def test_file_cache_get_rejects_different_uid(tmp_path, mocker, caplog):
    cache_dir = tmp_path / "cache"
    cache_dir.mkdir(mode=0o700)
    entry = cache_dir / "entry"
    entry.write_text('{"ok": true}', encoding="utf-8")
    entry.chmod(0o600)
    real_fstat = os.fstat

    def fake_fstat(fd: int):
        st = real_fstat(fd)
        return _with_uid(st, st.st_uid + 1) if stat.S_ISREG(st.st_mode) else st

    mocker.patch("os.fstat", side_effect=fake_fstat)
    fc = file_cache.FileCache(cache_dir)
    with caplog.at_level(logging.WARNING):
        assert fc.get("entry") is None
    assert "Ignoring unexpected cache entry" in caplog.text
    assert f"expected_uid={os.geteuid()}" in caplog.text


@pytest.mark.parametrize("dir_mode", [0o775, 0o757, 0o777])
def test_file_cache_rejects_writable_or_symlink_or_foreign_dir(
    tmp_path, mocker, caplog, dir_mode
):
    target_dir = tmp_path / "real"
    target_dir.mkdir(mode=0o700)
    (target_dir / "k").write_text('{"v": 1}', encoding="utf-8")
    (target_dir / "k").chmod(0o600)

    link_dir = tmp_path / "link_dir"
    link_dir.symlink_to(target_dir)
    writable_dir = tmp_path / "writable"
    writable_dir.mkdir()
    writable_dir.chmod(dir_mode)
    (writable_dir / "k").write_text('{"v": 1}', encoding="utf-8")
    (writable_dir / "k").chmod(0o600)

    for bad_dir in (link_dir, writable_dir):
        fc = file_cache.FileCache(bad_dir)
        caplog.clear()
        with caplog.at_level(logging.WARNING):
            assert fc.get("k") is None
            fc.set("k", {"v": 2})
        assert caplog.text.count("Ignoring unexpected cache directory") == 2
        assert (bad_dir / "k").read_text(encoding="utf-8") == '{"v": 1}'

    mocker.patch("os.geteuid", return_value=os.geteuid() + 1)
    fc_foreign = file_cache.FileCache(target_dir)
    caplog.clear()
    with caplog.at_level(logging.WARNING):
        assert fc_foreign.get("k") is None
        fc_foreign.set("k", {"v": 3})
    assert caplog.text.count("Ignoring unexpected cache directory") == 2
    assert (target_dir / "k").read_text(encoding="utf-8") == '{"v": 1}'


@pytest.mark.parametrize("bad_key", INVALID_NAMES)
def test_file_cache_rejects_invalid_keys(tmp_path, caplog, bad_key):
    cache_dir = tmp_path / "cache"
    cache_dir.mkdir(mode=0o700)
    outside = tmp_path / "x"
    outside.write_text('{"k": 1}', encoding="utf-8")

    fc = file_cache.FileCache(cache_dir)
    with caplog.at_level(logging.WARNING):
        assert fc.get(bad_key) is None  # type: ignore[arg-type]
        fc.set(bad_key, {"k": 2})  # type: ignore[arg-type]

    assert outside.read_text(encoding="utf-8") == '{"k": 1}'
    assert list(cache_dir.iterdir()) == []
    assert caplog.text.count("Invalid cache key:") == 2
    assert "Invalid cache name:" not in caplog.text


@pytest.mark.parametrize("bad_name", INVALID_NAMES)
def test_cache_rejects_invalid_name(bad_name):
    with pytest.raises(ValueError, match="Invalid cache name"):
        file_cache.cache(bad_name)  # type: ignore[arg-type]


def test_cache_root_uses_run_dir_and_does_not_fall_back(tmp_path, mocker):
    fake_run = tmp_path / "run"
    fake_run.mkdir()
    fake_run.chmod(0o755)
    slurm_home = tmp_path / "var_lib_slurm"
    slurm_home.mkdir()
    slurm_home.chmod(0o755)
    _isolate_cache_roots(
        mocker, tmp_path, uid=0, root_base=fake_run, slurm_home=slurm_home, home=slurm_home
    )

    c = file_cache.cache("template_cache")
    assert isinstance(c, file_cache.FileCache)
    assert c.path == fake_run / "slurm_gcp_cache" / "template_cache"
    assert stat.S_IMODE((fake_run / "slurm_gcp_cache").stat().st_mode) == 0o700
    assert stat.S_IMODE(c.path.stat().st_mode) == 0o700

    # Invalid root base must return NoCache rather than falling back to slurm_home.
    fake_run.chmod(0o775)
    assert isinstance(file_cache.cache("template_cache"), file_cache.NoCache)


def test_cache_non_root_prefers_slurm_home(tmp_path, mocker):
    slurm_home = tmp_path / "var_lib_slurm"
    slurm_home.mkdir()
    slurm_home.chmod(0o755)
    user_home = tmp_path / "home"
    user_home.mkdir()
    user_home.chmod(0o755)
    _isolate_cache_roots(mocker, tmp_path, slurm_home=slurm_home, home=user_home)

    c = file_cache.cache("template_cache")
    assert isinstance(c, file_cache.FileCache)
    assert c.path == slurm_home / "slurm_gcp_cache" / "template_cache"
    assert stat.S_IMODE(c.path.stat().st_mode) == 0o700
    assert not (user_home / ".cache").exists()


def test_cache_non_root_creates_and_preserves_home_cache(tmp_path, mocker):
    user_home = tmp_path / "home"
    user_home.mkdir()
    user_home.chmod(0o755)
    _isolate_cache_roots(mocker, tmp_path, home=user_home)

    # Missing ~/.cache is created with 0o700.
    c = file_cache.cache("template_cache")
    dot_cache = user_home / ".cache"
    assert isinstance(c, file_cache.FileCache)
    assert c.path == dot_cache / "slurm_gcp_cache" / "template_cache"
    assert stat.S_IMODE(dot_cache.stat().st_mode) == 0o700

    # Pre-existing ~/.cache keeps its existing 0o755 mode.
    dot_cache.chmod(0o755)
    c2 = file_cache.cache("template_cache")
    assert isinstance(c2, file_cache.FileCache)
    assert stat.S_IMODE(dot_cache.stat().st_mode) == 0o755
    assert stat.S_IMODE(c2.path.stat().st_mode) == 0o700


def test_cache_falls_back_to_pwd_dir_when_home_unowned_or_unset(
    tmp_path, mocker, monkeypatch
):
    unowned_home = tmp_path / "root_home"
    unowned_home.mkdir()
    unowned_home.chmod(0o755)
    pw_home = tmp_path / "pw_home"
    pw_home.mkdir()
    pw_home.chmod(0o755)
    cwd_dir = tmp_path / "cwd"
    cwd_dir.mkdir(mode=0o700)
    (cwd_dir / "relative_home").mkdir(mode=0o700)
    monkeypatch.chdir(cwd_dir)

    _isolate_cache_roots(
        mocker,
        tmp_path,
        home=unowned_home,
        pw_dir=pw_home,
        uid_overrides={unowned_home.stat().st_ino: 0},
    )
    c = file_cache.cache("template_cache")
    assert isinstance(c, file_cache.FileCache)
    assert c.path == pw_home / ".cache" / "slurm_gcp_cache" / "template_cache"

    _isolate_cache_roots(mocker, tmp_path, home=None, pw_dir=pw_home)
    c2 = file_cache.cache("template_cache")
    assert isinstance(c2, file_cache.FileCache)
    assert c2.path == pw_home / ".cache" / "slurm_gcp_cache" / "template_cache"

    _isolate_cache_roots(mocker, tmp_path, home=Path("relative_home"), pw_dir=pw_home)
    c3 = file_cache.cache("template_cache")
    assert isinstance(c3, file_cache.FileCache)
    assert c3.path == pw_home / ".cache" / "slurm_gcp_cache" / "template_cache"
    assert not (cwd_dir / "relative_home" / ".cache").exists()

    _isolate_cache_roots(mocker, tmp_path, home=Path("."), pw_dir="")
    assert isinstance(file_cache.cache("template_cache"), file_cache.NoCache)
    assert not (cwd_dir / ".cache").exists()


@pytest.mark.parametrize(
    "mode,foreign",
    [(0o755, True), (0o775, False)],
)
def test_cache_rejects_foreign_or_writable_subdir(
    tmp_path, mocker, caplog, mode, foreign
):
    slurm_home = tmp_path / "var_lib_slurm"
    slurm_home.mkdir()
    slurm_home.chmod(0o755)
    root_dir = slurm_home / "slurm_gcp_cache"
    root_dir.mkdir()
    root_dir.chmod(mode)
    overrides = {root_dir.stat().st_ino: 0} if foreign else None
    _isolate_cache_roots(
        mocker, tmp_path, slurm_home=slurm_home, uid_overrides=overrides
    )

    with caplog.at_level(logging.WARNING):
        assert isinstance(file_cache.cache("template_cache"), file_cache.NoCache)
    assert f"Unable to prepare cache directory {root_dir} " in caplog.text
    assert stat.S_IMODE(root_dir.stat().st_mode) == mode


def test_file_cache_operations_anchor_via_dir_fd(tmp_path, mocker):
    cache_dir = tmp_path / "cache"
    cache_dir.mkdir(mode=0o700)
    expected_ino = cache_dir.stat().st_ino
    real_open = os.open
    real_replace = os.replace
    tmp_opens: list[bool] = []
    get_opens: list[bool] = []
    replaces: list[bool] = []

    def spy_open(path, flags, mode=0o777, *, dir_fd=None):
        if isinstance(path, str) and path.startswith(".tmp-"):
            tmp_opens.append(
                isinstance(dir_fd, int) and _REAL_FSTAT(dir_fd).st_ino == expected_ino
            )
        elif path == "k":
            get_opens.append(
                isinstance(dir_fd, int) and _REAL_FSTAT(dir_fd).st_ino == expected_ino
            )
        return real_open(path, flags, mode, dir_fd=dir_fd)

    def spy_replace(src, dst, *, src_dir_fd=None, dst_dir_fd=None):
        replaces.append(
            isinstance(src_dir_fd, int)
            and isinstance(dst_dir_fd, int)
            and _REAL_FSTAT(src_dir_fd).st_ino == expected_ino
            and _REAL_FSTAT(dst_dir_fd).st_ino == expected_ino
        )
        return real_replace(src, dst, src_dir_fd=src_dir_fd, dst_dir_fd=dst_dir_fd)

    mocker.patch("os.open", side_effect=spy_open)
    mocker.patch("os.replace", side_effect=spy_replace)
    fc = file_cache.FileCache(cache_dir)
    fc.set("k", {"v": 1})
    assert fc.get("k") == {"v": 1}
    assert tmp_opens == [True]
    assert replaces == [True]
    assert get_opens == [True]


def test_cache_tightens_permissive_subdir_and_rejects_symlinks_or_writable_base(
    tmp_path, mocker, caplog
):
    slurm_home = tmp_path / "var_lib_slurm"
    slurm_home.mkdir()
    slurm_home.chmod(0o755)
    root_dir = slurm_home / "slurm_gcp_cache"
    root_dir.mkdir()
    root_dir.chmod(0o755)
    _isolate_cache_roots(mocker, tmp_path, slurm_home=slurm_home)

    c = file_cache.cache("template_cache")
    assert isinstance(c, file_cache.FileCache)
    assert stat.S_IMODE(root_dir.stat().st_mode) == 0o700

    # Symlinked target subdir logs exact target path and returns NoCache.
    elsewhere = tmp_path / "elsewhere"
    elsewhere.mkdir()
    c.path.rmdir()
    c.path.symlink_to(elsewhere)
    with caplog.at_level(logging.WARNING):
        caplog.clear()
        assert isinstance(file_cache.cache("template_cache"), file_cache.NoCache)
    assert f"Unable to prepare cache directory {c.path}" in caplog.text

    # Symlinked root subdir logs exact root path and returns NoCache.
    c.path.unlink()
    root_dir.rmdir()
    root_dir.symlink_to(elsewhere)
    with caplog.at_level(logging.WARNING):
        caplog.clear()
        assert isinstance(file_cache.cache("template_cache"), file_cache.NoCache)
    assert f"Unable to prepare cache directory {root_dir} " in caplog.text

    # Group-writable base returns NoCache, which logs at DEBUG only.
    root_dir.unlink()
    slurm_home.chmod(0o775)
    with caplog.at_level(logging.WARNING):
        caplog.clear()
        nc = file_cache.cache("template_cache")
        assert isinstance(nc, file_cache.NoCache)
        assert nc.get("k") is None
        nc.set("k", {"v": 1})
    assert caplog.records == []
    with caplog.at_level(logging.DEBUG):
        nc.get("k")
        nc.set("k", {"v": 1})
    assert caplog.text.count("No cache used") == 2


def test_cache_readonly_home_and_no_home_return_nocache(tmp_path, mocker):
    if os.geteuid() != 0:
        ro_home = tmp_path / "ro_home"
        ro_home.mkdir()
        ro_home.chmod(0o555)
        try:
            _isolate_cache_roots(mocker, tmp_path, home=ro_home)
            assert isinstance(file_cache.cache("template_cache"), file_cache.NoCache)
        finally:
            ro_home.chmod(0o755)

    _isolate_cache_roots(mocker, tmp_path, home=None, pw_dir=None)
    assert isinstance(file_cache.cache("template_cache"), file_cache.NoCache)
