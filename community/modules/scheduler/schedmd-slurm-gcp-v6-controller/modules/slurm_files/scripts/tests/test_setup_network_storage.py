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

from contextlib import contextmanager
import pytest
import socket
import sys
from pathlib import Path
from typing import Optional, Set
from unittest.mock import MagicMock, call, mock_open, patch

PARENT_DIR = str(Path(__file__).resolve().parent.parent)
if PARENT_DIR not in sys.path:
    sys.path.insert(0, PARENT_DIR)

import setup_network_storage
from setup_network_storage import (
    _check_nfs_exports_showmount,
    _is_controller_nfs_server,
    _is_path_exported,
    _probe_tcp_port,
    setup_network_storage as run_setup_network_storage,
    wait_for_controller_nfs,
)
from util import NSDict, NSMount


def _mnt(server="10.0.0.1", path="/home", fs_type="nfs"):
    return NSMount(server_ip=server, remote_mount=Path(path), local_mount=Path(path), fs_type=fs_type, mount_options="_netdev")


@contextmanager
def _client_env(mounts, lkp=None):
    if lkp is None:
        lkp = MagicMock(is_controller=False, control_host="slurm-controller", control_addr="10.0.0.1")
        lkp.controller_mount_server_ip.return_value = "10.0.0.1"
        lkp.cfg = NSDict(enable_slurm_auth=False)
        lkp.munge_mount = None
    with patch("setup_network_storage.lookup", return_value=lkp), \
         patch("setup_network_storage.resolve_network_storage", return_value=mounts), \
         patch("setup_network_storage.wait_for_controller_nfs", return_value=True) as mock_wait, \
         patch("setup_network_storage.mount_fstab") as mock_mount_fstab, \
         patch("setup_network_storage.slurm_key_mount_handler"), \
         patch("setup_network_storage.munge_mount_handler"), \
         patch("pathlib.Path.is_file", return_value=True), \
         patch("shutil.copy2") as mock_copy, \
         patch("util.mkdirp"), \
         patch("builtins.open", mock_open()) as mock_fstab:
        yield lkp, mock_wait, mock_mount_fstab, mock_copy, mock_fstab


def test_probe_tcp_port():
    with patch("socket.create_connection") as mock_conn:
        mock_conn.return_value.__enter__.return_value = MagicMock()
        assert _probe_tcp_port("10.0.0.1", port=2049, timeout=1.0) is True
        assert _probe_tcp_port("::1", port=2049, timeout=1.0) is True
    for invalid in ("", "   ", None):
        assert _probe_tcp_port(invalid, port=2049) is False  # type: ignore
    for err in (OSError("refused"), TypeError("bad"), OverflowError("overflow")):
        with patch("socket.create_connection", side_effect=err):
            assert _probe_tcp_port("10.0.0.1", port=2049) is False


def test_is_path_exported():
    active = {"/home", "/opt/apps"}
    for valid in ("/home", "/home/", "/home/shared", "//home/shared", "/opt/apps/cuda/12.0"):
        assert _is_path_exported(valid, active) is True
    for rejected in ("/home2", "/home_other", "/opt/apps2", "/scratch", "", "relative/path"):
        assert _is_path_exported(rejected, active) is False
    assert _is_path_exported("", {""}) is False
    assert _is_path_exported("/home", {""}) is False
    assert _is_path_exported("/any/nested/path", {"/"}) is True
    assert _is_path_exported("/home", {"//"}) is True


def test_check_nfs_exports_showmount():
    out = "Export list for 10.0.0.1:\n/home *\n/opt/apps 10.0.0.0/16\n"
    with patch("shutil.which", return_value="/usr/sbin/showmount"), \
         patch("setup_network_storage._probe_tcp_port", return_value=True), \
         patch("setup_network_storage.run", return_value=MagicMock(returncode=0, stdout=out)):
        assert _check_nfs_exports_showmount("10.0.0.1", {"/home", "/opt/apps"}) is True
        assert _check_nfs_exports_showmount("10.0.0.1", {"/home/shared", "/opt/apps/cuda/12.0"}) is True
        assert _check_nfs_exports_showmount("10.0.0.1", {"/home", "/scratch"}) is False
        assert _check_nfs_exports_showmount("10.0.0.1", {"/home_other"}) is False

    with patch("shutil.which", return_value=None):
        assert _check_nfs_exports_showmount("10.0.0.1", {"/home"}) is None

    with patch("shutil.which", return_value="/usr/sbin/showmount"), \
         patch("setup_network_storage._probe_tcp_port", return_value=False), \
         patch("setup_network_storage.run") as mock_run:
        assert _check_nfs_exports_showmount("10.0.0.1", {"/home"}) is None
        mock_run.assert_not_called()

    for side_effect in ([MagicMock(returncode=1, stderr="err")], RuntimeError("boom")):
        with patch("shutil.which", return_value="/usr/sbin/showmount"), \
             patch("setup_network_storage._probe_tcp_port", return_value=True), \
             patch("setup_network_storage.run", side_effect=side_effect):
            assert _check_nfs_exports_showmount("10.0.0.1", {"/home"}) is None


def test_wait_for_controller_nfs():
    with patch("setup_network_storage.log.warning") as mock_warn:
        assert wait_for_controller_nfs("10.0.0.1", ["/home"], timeout=0) is False
        assert wait_for_controller_nfs("10.0.0.1", ["/home"], timeout=-5) is False
        assert mock_warn.call_count == 2

    cases: list[tuple[Optional[bool], list[str]]] = [(True, ["/home", "/apps"]), (None, ["/home"]), (True, [])]
    for showmount_ret, paths in cases:
        with patch("setup_network_storage._probe_tcp_port", return_value=True), \
             patch("setup_network_storage._check_nfs_exports_showmount", return_value=showmount_ret), \
             patch("time.sleep") as mock_sleep:
            assert wait_for_controller_nfs("10.0.0.1", paths, timeout=10) is True
            mock_sleep.assert_called_once_with(0.5)

    with patch("setup_network_storage._probe_tcp_port", return_value=True), \
         patch("setup_network_storage._check_nfs_exports_showmount", side_effect=[False, False, True]) as mock_chk, \
         patch("time.sleep"):
        assert wait_for_controller_nfs("10.0.0.1", ["/home"], timeout=30) is True
        assert mock_chk.call_count == 3


def test_wait_for_controller_nfs_timeouts():
    t = [100.0]
    with patch("setup_network_storage._probe_tcp_port", return_value=False), \
         patch("time.monotonic", side_effect=lambda: t.__setitem__(0, t[0] + 5.0) or t[0]), \
         patch("time.sleep"), \
         patch("setup_network_storage.log.warning") as mock_warn:
        assert wait_for_controller_nfs("10.0.0.1", ["/home"], timeout=5) is False
        assert "NFS port 2049" in mock_warn.call_args[0][0]

    with patch("setup_network_storage._probe_tcp_port", return_value=True), \
         patch("setup_network_storage._check_nfs_exports_showmount", return_value=False), \
         patch("time.monotonic", side_effect=lambda: t.__setitem__(0, t[0] + 5.0) or t[0]), \
         patch("time.sleep"), \
         patch("setup_network_storage.log.warning") as mock_warn:
        assert wait_for_controller_nfs("10.0.0.1", ["/home"], timeout=5) is False
        assert "to export ['/home']" in mock_warn.call_args[0][0]


def test_is_controller_nfs_server():
    lkp = setup_network_storage.util.Lookup(NSDict(slurm_control_host="slurm-controller", slurm_control_addr="10.0.0.2"))
    with patch("util.host_lookup") as mock_hl, patch("socket.gethostbyname") as mock_ghbn:
        assert _is_controller_nfs_server("", lkp) is False
        assert _is_controller_nfs_server("slurm-controller", lkp) is True
        assert _is_controller_nfs_server("10.0.0.2", lkp) is True
        mock_hl.assert_not_called()
        mock_ghbn.assert_not_called()

    with patch("util.host_lookup") as mock_hl, \
         patch("socket.gethostbyname", side_effect=socket.gaierror("no host")) as mock_ghbn:
        assert _is_controller_nfs_server("ext.internal", lkp) is False
        mock_ghbn.assert_called_once_with("ext.internal")
        mock_hl.assert_not_called()

    with patch("util.host_lookup") as mock_hl, \
         patch("socket.gethostbyname", side_effect=lambda h: "10.99.0.5" if h == "filestore.internal" else "10.0.0.2"):
        assert _is_controller_nfs_server("filestore.internal", lkp) is False
        assert _is_controller_nfs_server("controller-alias.internal", lkp) is True
        mock_hl.assert_not_called()

    lkp_no_addr = setup_network_storage.util.Lookup(NSDict(slurm_control_host="slurm-controller", slurm_control_addr=None))
    with patch("util.host_lookup") as mock_hl, patch("socket.gethostbyname", return_value="10.0.0.2"):
        assert _is_controller_nfs_server("10.0.0.2", lkp_no_addr) is True
        mock_hl.assert_not_called()


def test_setup_network_storage_controller_and_client_preflight():
    with _client_env([_mnt(server="127.0.0.1")], lkp=MagicMock(is_controller=True)) as (_, mock_wait, _, _, _), \
         patch("setup_network_storage.separate", return_value=([], [_mnt(server="127.0.0.1")])):
        run_setup_network_storage()
        mock_wait.assert_not_called()

    with _client_env([_mnt(path="/home", fs_type="NFS"), _mnt(path="/apps", fs_type="Nfs")]) as (lkp, mock_wait, _, _, _):
        lkp.cfg.enable_slurm_auth = True
        lkp.slurm_key_mount = _mnt(path="/var/spool/slurm/key")
        run_setup_network_storage()
        mock_wait.assert_called_once_with("10.0.0.1", {"/home", "/apps", "/var/spool/slurm/key"}, timeout=600)


def test_setup_network_storage_timeout_scaling_and_fallback():
    with _client_env([_mnt()]) as (lkp, mock_wait, _, _, _):
        run_setup_network_storage()
        mock_wait.assert_called_once_with("10.0.0.1", {"/home"}, timeout=600)
        assert "controller_startup_scripts_timeout" not in lkp.cfg

    for cfg_val, expected in ((None, 600), (True, 600), (120, 600), (300, 600), (900, 1200)):
        with _client_env([_mnt()]) as (lkp, mock_wait, _, _, _):
            lkp.cfg = NSDict(enable_slurm_auth=False, controller_startup_scripts_timeout=cfg_val)
            run_setup_network_storage()
            mock_wait.assert_called_once_with("10.0.0.1", {"/home"}, timeout=expected)

    with _client_env([_mnt()]) as (_, mock_wait, mock_mount_fstab, mock_copy, mock_fstab):
        mock_wait.return_value = False
        run_setup_network_storage()
        assert mock_copy.called and mock_fstab.called
        mock_mount_fstab.assert_called_once()


def test_setup_network_storage_external_nfs_server_avoids_host_lookup_retries():
    lkp = setup_network_storage.util.Lookup(NSDict(slurm_control_host="slurm-controller", enable_slurm_auth=False))
    mounts = [_mnt(server="unresolvable-filestore.local", path="/datasets"), _mnt(server="slurm-controller", path="/home")]
    with patch.object(setup_network_storage.util.Lookup, "is_controller", new=False), \
         _client_env(mounts, lkp=lkp) as (_, mock_wait, _, _, _), \
         patch("setup_network_storage.is_controller_mount") as mock_icm, \
         patch("util.host_lookup") as mock_hl, \
         patch("socket.gethostbyname", side_effect=socket.gaierror("DNS failed")) as mock_ghbn:
        run_setup_network_storage()
        mock_icm.assert_not_called()
        mock_hl.assert_not_called()
        mock_ghbn.assert_called_once_with("unresolvable-filestore.local")
        mock_wait.assert_called_once_with("slurm-controller", {"/home", "/etc/munge"}, timeout=600)


def _controller_lkp(**cfg):
    lkp = MagicMock(is_controller=True)
    lkp.cfg = NSDict(enable_slurm_auth=True, **cfg)
    lkp.slurm_key_mount = _mnt(server=None, path="/slurm/key_distribution")
    return lkp


def test_nfs_export_clients_uses_config_and_drops_wildcard(caplog):
    lkp = _controller_lkp(nfs_export_clients=["10.0.0.0/24", "*", "", "10.9.0.5/24", "bogus", "10.1.0.0/16"])
    with patch("util.lookup", return_value=lkp):
        assert setup_network_storage.nfs_export_clients() == ["10.0.0.0/24", "10.1.0.0/16"]
    assert "Ignoring wildcard NFS export client range '*'" in caplog.text
    assert "Ignoring invalid NFS export client range '10.9.0.5/24'" in caplog.text

    lkp_host = _controller_lkp(nfs_export_clients=["10.2.3.4"])
    with patch("util.lookup", return_value=lkp_host):
        assert setup_network_storage.nfs_export_clients() == ["10.2.3.4/32"]


@pytest.mark.parametrize(
    "broad",
    [
        "0.0.0.0/0",
        "::/0",
        "0.0.0.0/1",
        "128.0.0.0/1",
        "10.0.0.0/7",
        "2001:db8::/31",
        "::ffff:0.0.0.0/96",
        "::ffff:10.0.0.0/104",
        "::/32",
        "::/64",
    ],
)
def test_nfs_export_clients_rejects_broad_ranges(broad):
    lkp = _controller_lkp(nfs_export_clients=[broad, "10.0.0.0/8", "2001:db8::/32"])
    with patch("util.lookup", return_value=lkp):
        assert setup_network_storage.nfs_export_clients() == ["10.0.0.0/8", "2001:db8::/32"]


def test_nfs_export_clients_only_broad_ranges_falls_back_to_controller_subnet():
    lkp = _controller_lkp(nfs_export_clients=["0.0.0.0/1", "128.0.0.0/1"])
    md = {"network-interfaces/0/ip": "10.2.3.4", "network-interfaces/0/subnetmask": "255.255.255.0"}
    with patch("util.lookup", return_value=lkp), \
         patch("util.instance_metadata", side_effect=lambda p, silent=False: md[p]):
        assert setup_network_storage.nfs_export_clients() == ["10.2.3.0/24"]


def test_nfs_export_clients_falls_back_to_controller_subnet():
    lkp = _controller_lkp()
    md = {"network-interfaces/0/ip": "10.2.3.4", "network-interfaces/0/subnetmask": "255.255.240.0"}
    with patch("util.lookup", return_value=lkp), \
         patch("util.instance_metadata", side_effect=lambda p, silent=False: md[p]):
        assert setup_network_storage.nfs_export_clients() == ["10.2.0.0/20"]


def test_nfs_export_clients_psc_fallback_uses_last_interface(caplog):
    lkp = _controller_lkp(
        nfs_export_clients=["*"],
        controller_network_attachment="projects/p/regions/us-central1/networkAttachments/na",
    )
    md = {
        "network-interfaces": "0/\n1/\n",
        "network-interfaces/1/ip": "10.50.1.5",
        "network-interfaces/1/subnetmask": "255.255.255.0",
    }
    with patch("util.lookup", return_value=lkp), \
         patch("util.instance_metadata", side_effect=lambda p, silent=False: md[p]):
        assert setup_network_storage.nfs_export_clients() == ["10.50.1.0/24"]
    assert "No valid NFS export client ranges configured" in caplog.text


def test_nfs_export_clients_never_wildcard_when_unknown():
    lkp = _controller_lkp(nfs_export_clients=["*"])
    with patch("util.lookup", return_value=lkp), \
         patch("util.instance_metadata", side_effect=Exception("no metadata")):
        with pytest.raises(RuntimeError):
            setup_network_storage.nfs_export_clients()


def _run_setup_nfs_exports(
    lkp,
    mounts,
    tmp_path,
    existing=None,
    prepare_paths=True,
    bucket=None,
    etc_exports=None,
    existing_paths: Optional[Set[Path]] = None,
):
    exports_file = tmp_path / "exports.d" / "slurm.exports"
    exports_file.parent.mkdir(parents=True, exist_ok=True)
    if existing is not None:
        exports_file.write_text(existing)
    etc_exports_file = tmp_path / "etc_exports"
    if etc_exports is not None:
        etc_exports_file.write_text(etc_exports)

    def is_ctrl(m):
        return bool(m) and not m.server_ip

    orig_exists = Path.exists

    def fake_exists(self: Path, *args, **kwargs) -> bool:
        if existing_paths is not None and not str(self).startswith(str(tmp_path)):
            return self in existing_paths
        return orig_exists(self, *args, **kwargs)

    with patch("util.lookup", return_value=lkp), \
         patch("setup_network_storage.lookup", return_value=lkp), \
         patch("setup_network_storage.SLURM_EXPORTS_FILE", exports_file), \
         patch("setup_network_storage.ETC_EXPORTS_FILE", etc_exports_file), \
         patch("setup_network_storage.resolve_network_storage", return_value=mounts), \
         patch("setup_network_storage.is_controller_mount", side_effect=is_ctrl), \
         patch("setup_network_storage.util.should_mount_slurm_bucket", return_value=(existing is not None) if bucket is None else bucket), \
         patch("setup_network_storage.get_slurm_bucket_mount", return_value=_mnt(server=None, path="/slurm/bucket", fs_type="gcsfuse")), \
         patch("pathlib.Path.exists", fake_exists), \
         patch("setup_network_storage.util.mkdirp") as mock_mkdirp, \
         patch("setup_network_storage.os.chmod") as mock_chmod, \
         patch("setup_network_storage.run") as mock_run:
        setup_network_storage.setup_nfs_exports(prepare_paths=prepare_paths)
    mock_run.chmod = mock_chmod
    mock_run.mkdirp = mock_mkdirp
    mock_run.etc_exports_file = etc_exports_file
    return exports_file.read_text(), mock_run


def test_setup_nfs_exports_scopes_clients_and_options(tmp_path):
    lkp = _controller_lkp(nfs_export_clients=["10.0.0.0/24", "10.1.0.0/16"])
    mounts = [_mnt(server=None, path="/home"), _mnt(server=None, path="/opt/apps"), _mnt(path="/external")]
    text, mock_run = _run_setup_nfs_exports(lkp, mounts, tmp_path)

    assert "*" not in text
    lines = {l.split()[0]: l for l in text.splitlines() if l.strip()}
    assert set(lines) == {"/home", "/opt/apps", "/slurm/key_distribution"}
    assert lines["/home"] == "/home  10.0.0.0/24(rw,no_subtree_check,no_root_squash) 10.1.0.0/16(rw,no_subtree_check,no_root_squash)"
    assert "10.0.0.0/24(ro,no_subtree_check,no_root_squash)" in lines["/slurm/key_distribution"]
    assert "rw" not in lines["/slurm/key_distribution"]
    mock_run.assert_any_call("exportfs -ra", timeout=30)


def test_setup_nfs_exports_root_squash_opt_in(tmp_path):
    lkp = _controller_lkp(nfs_export_clients=["10.0.0.0/24"], nfs_export_root_squash=True)
    text, _ = _run_setup_nfs_exports(lkp, [_mnt(server=None, path="/home")], tmp_path)
    lines = {l.split()[0]: l for l in text.splitlines() if l.strip()}
    assert lines["/home"] == "/home  10.0.0.0/24(rw,no_subtree_check,root_squash)"
    # The key mount is always no_root_squash so nodes can copy the root-owned key.
    assert lines["/slurm/key_distribution"] == "/slurm/key_distribution  10.0.0.0/24(ro,no_subtree_check,no_root_squash)"


def test_setup_nfs_exports_reuses_bucket_fsid(tmp_path):
    lkp = _controller_lkp(nfs_export_clients=["10.0.0.0/24"])
    existing = "\n/slurm/bucket  *(ro,no_subtree_check,no_root_squash,fsid=abc-123)"
    text, _ = _run_setup_nfs_exports(lkp, [], tmp_path, existing=existing)
    lines = {l.split()[0]: l for l in text.splitlines() if l.strip()}
    assert lines["/slurm/bucket"] == "/slurm/bucket  10.0.0.0/24(ro,no_subtree_check,no_root_squash,fsid=abc-123)"


def test_refresh_does_not_touch_permissions_or_etc_exports(tmp_path):
    lkp = _controller_lkp(nfs_export_clients=["10.0.0.0/24", "10.99.0.0/24"])
    old = "\n/home  10.0.0.0/24(rw,no_subtree_check,no_root_squash)"
    mounts = [_mnt(server=None, path="/home"), _mnt(server=None, path="/scratch")]
    text, mock_run = _run_setup_nfs_exports(
        lkp,
        mounts,
        tmp_path,
        existing=old,
        prepare_paths=False,
        bucket=False,
        etc_exports="/home *(rw)\n",
        existing_paths={Path("/home"), Path("/slurm/key_distribution")},
    )
    mock_run.mkdirp.assert_any_call(Path("/home"))
    mock_run.mkdirp.assert_any_call(Path("/scratch"))
    mock_run.chmod.assert_called_once_with(Path("/scratch"), 0o755)
    assert mock_run.etc_exports_file.read_text() == "/home *(rw)\n"
    assert "10.99.0.0/24(rw" in text
    assert "/scratch  10.0.0.0/24(rw,no_subtree_check,no_root_squash)" in text
    mock_run.assert_any_call("exportfs -ra", timeout=30)


def test_refresh_skips_exportfs_when_unchanged(tmp_path):
    lkp = _controller_lkp(nfs_export_clients=["10.0.0.0/24"])
    mounts = [_mnt(server=None, path="/home")]
    first, _ = _run_setup_nfs_exports(lkp, mounts, tmp_path, bucket=False)
    _, mock_run = _run_setup_nfs_exports(lkp, mounts, tmp_path, existing=first, prepare_paths=False, bucket=False)
    mock_run.assert_not_called()


def test_refresh_exports_requires_root():
    with patch("setup_network_storage.os.geteuid", return_value=1000), \
         patch("setup_network_storage.util._fetch_config") as mock_fetch, \
         patch("setup_network_storage.setup_nfs_exports") as mock_setup:
        with pytest.raises(SystemExit, match="must be run as root"):
            setup_network_storage.refresh_exports()
        mock_fetch.assert_not_called()
        mock_setup.assert_not_called()


def test_refresh_exports_requires_controller():
    non_ctrl = MagicMock(is_controller=False)
    with patch("setup_network_storage.os.geteuid", return_value=0), \
         patch("util.lookup", return_value=non_ctrl), \
         patch("setup_network_storage.util._fetch_config") as mock_fetch:
        with pytest.raises(SystemExit, match="must be run on the Slurm controller"):
            setup_network_storage.refresh_exports()
        mock_fetch.assert_not_called()


def test_main_prevalidates_flags_and_root_before_init_log():
    assert setup_network_storage._build_parser().description
    with patch("setup_network_storage.util.init_log_and_parse") as mock_init, \
         patch("setup_network_storage.os.geteuid", return_value=1000):
        with pytest.raises(SystemExit, match="must be run as root"):
            setup_network_storage.main(["--refresh-exports"])
        mock_init.assert_not_called()

    with patch("setup_network_storage.util.init_log_and_parse") as mock_init:
        with pytest.raises(SystemExit):
            setup_network_storage.main([])
        with pytest.raises(SystemExit):
            setup_network_storage.main(["--dry-run"])
        mock_init.assert_not_called()


def test_refresh_exports_fetches_from_gcs_without_writing_local_config(tmp_path):
    cfg_file = tmp_path / "config.yaml"
    hash_file = tmp_path / ".config.hash"
    exports_file = tmp_path / "exports.d" / "slurm.exports"
    exports_file.parent.mkdir(parents=True, exist_ok=True)
    cfg_file.write_text("nfs_export_clients: ['10.0.0.0/24']\n")
    hash_file.write_text("old-hash")
    lkp = _controller_lkp(nfs_export_clients=["10.0.0.0/24"])
    new_cfg = NSDict(enable_slurm_auth=True, nfs_export_clients=["10.0.0.0/24", "10.8.0.0/24"])

    def apply_cfg(cfg):
        lkp.cfg = cfg

    def is_ctrl(m):
        return bool(m) and not m.server_ip

    with patch("setup_network_storage.os.geteuid", return_value=0), \
         patch("setup_network_storage.util.CONFIG_FILE", cfg_file), \
         patch("util.lookup", return_value=lkp), \
         patch("setup_network_storage.lookup", return_value=lkp), \
         patch("setup_network_storage.SLURM_EXPORTS_FILE", exports_file), \
         patch("setup_network_storage.resolve_network_storage", return_value=[_mnt(server=None, path="/home")]), \
         patch("setup_network_storage.is_controller_mount", side_effect=is_ctrl), \
         patch("setup_network_storage.util.should_mount_slurm_bucket", return_value=False), \
         patch("setup_network_storage.util.mkdirp"), \
         patch("setup_network_storage.os.chmod"), \
         patch("setup_network_storage.run") as mock_run, \
         patch("setup_network_storage.util._fetch_config", return_value=(new_cfg, "new-hash")) as mock_fetch, \
         patch("setup_network_storage.util.update_config", side_effect=apply_cfg) as mock_update:
        setup_network_storage.refresh_exports()

    mock_fetch.assert_called_once_with(old_hash=None)
    mock_update.assert_called_once_with(new_cfg)
    assert "10.8.0.0/24(rw,no_subtree_check,no_root_squash)" in exports_file.read_text()
    mock_run.assert_any_call("exportfs -ra", timeout=30)
    assert cfg_file.read_text() == "nfs_export_clients: ['10.0.0.0/24']\n"
    assert hash_file.read_text() == "old-hash"


def test_setup_nfs_exports_filters_etc_exports_by_exact_path(tmp_path):
    lkp = _controller_lkp(nfs_export_clients=["10.0.0.0/24"])
    etc_content = (
        "# keep comment\n"
        "/home *(rw)\n"
        "\"/home\" 10.0.0.0/24(rw)\n"
        "/home \\\n"
        "  10.1.0.0/16(rw) \\\n"
        "  10.2.0.0/16(rw)\n"
        "/home2 *(rw)\n"
        "/home/  10.0.0.0/24(rw)\n"
    )
    _, mock_run = _run_setup_nfs_exports(
        lkp, [_mnt(server=None, path="/home")], tmp_path, bucket=False, etc_exports=etc_content
    )
    assert mock_run.etc_exports_file.read_text() == "# keep comment\n/home2 *(rw)\n"
    assert not any("sed" in str(c) for c in mock_run.call_args_list)


@pytest.mark.parametrize(
    "bad_path",
    ["relative/path", "/home *(rw)", "/home\n/etc *(rw)", "/home#x", "/home'x", "/home/../etc", "/.."],
)
def test_validate_export_path_rejects_unsafe_paths(bad_path):
    with pytest.raises(ValueError):
        setup_network_storage._export_line(bad_path, ["10.0.0.0/24"], "rw")


def test_validate_export_path_normalizes_and_deduplicates_key_mount(tmp_path):
    assert setup_network_storage._validate_export_path("//slurm/key_distribution/") == "/slurm/key_distribution"
    lkp = _controller_lkp(nfs_export_clients=["10.0.0.0/24"])
    text, _ = _run_setup_nfs_exports(
        lkp, [_mnt(server=None, path="//slurm/key_distribution")], tmp_path, bucket=False
    )
    lines = [l for l in text.splitlines() if l.strip()]
    assert lines == ["/slurm/key_distribution  10.0.0.0/24(ro,no_subtree_check,no_root_squash)"]


def test_setup_nfs_exports_rolls_back_on_exportfs_failure(tmp_path):
    lkp = _controller_lkp(nfs_export_clients=["10.0.0.0/24", "10.9.0.0/24"])
    exports_file = tmp_path / "exports.d" / "slurm.exports"
    exports_file.parent.mkdir(parents=True, exist_ok=True)
    old_content = "\n/home  10.0.0.0/24(rw,no_subtree_check,no_root_squash)"
    exports_file.write_text(old_content)

    def is_ctrl(m):
        return bool(m) and not m.server_ip

    with patch("util.lookup", return_value=lkp), \
         patch("setup_network_storage.lookup", return_value=lkp), \
         patch("setup_network_storage.SLURM_EXPORTS_FILE", exports_file), \
         patch("setup_network_storage.resolve_network_storage", return_value=[_mnt(server=None, path="/home")]), \
         patch("setup_network_storage.is_controller_mount", side_effect=is_ctrl), \
         patch("setup_network_storage.util.should_mount_slurm_bucket", return_value=False), \
         patch("setup_network_storage.util.mkdirp"), \
         patch("setup_network_storage.os.chmod"), \
         patch("setup_network_storage.run", side_effect=[RuntimeError("exportfs failed"), MagicMock()]) as mock_run:
        with pytest.raises(RuntimeError, match="exportfs failed"):
            setup_network_storage.setup_nfs_exports(prepare_paths=False)

    assert exports_file.read_text() == old_content
    assert mock_run.call_count == 2


def test_setup_nfs_exports_rolls_back_when_no_previous_file(tmp_path):
    lkp = _controller_lkp(nfs_export_clients=["10.0.0.0/24"])
    exports_file = tmp_path / "exports.d" / "slurm.exports"
    exports_file.parent.mkdir(parents=True, exist_ok=True)

    def is_ctrl(m):
        return bool(m) and not m.server_ip

    with patch("util.lookup", return_value=lkp), \
         patch("setup_network_storage.lookup", return_value=lkp), \
         patch("setup_network_storage.SLURM_EXPORTS_FILE", exports_file), \
         patch("setup_network_storage.resolve_network_storage", return_value=[_mnt(server=None, path="/home")]), \
         patch("setup_network_storage.is_controller_mount", side_effect=is_ctrl), \
         patch("setup_network_storage.util.should_mount_slurm_bucket", return_value=False), \
         patch("setup_network_storage.util.mkdirp"), \
         patch("setup_network_storage.os.chmod"), \
         patch("setup_network_storage.run", side_effect=[RuntimeError("exportfs failed"), MagicMock()]) as mock_run:
        with pytest.raises(RuntimeError, match="exportfs failed"):
            setup_network_storage.setup_nfs_exports(prepare_paths=False)

    assert not exports_file.exists()
    assert mock_run.call_args_list == [
        call("exportfs -ra", timeout=30),
        call("exportfs -ra", check=False, timeout=30),
    ]


def test_setup_nfs_exports_propagates_read_oserror():
    lkp = _controller_lkp(nfs_export_clients=["10.0.0.0/24"])
    bad_file = MagicMock()
    bad_file.read_text.side_effect = PermissionError("denied")

    def is_ctrl(m):
        return bool(m) and not m.server_ip

    with patch("setup_network_storage.SLURM_EXPORTS_FILE", bad_file):
        with pytest.raises(PermissionError, match="denied"):
            setup_network_storage._existing_fsid("/slurm/bucket")

    with patch("util.lookup", return_value=lkp), \
         patch("setup_network_storage.lookup", return_value=lkp), \
         patch("setup_network_storage.SLURM_EXPORTS_FILE", bad_file), \
         patch("setup_network_storage.resolve_network_storage", return_value=[_mnt(server=None, path="/home")]), \
         patch("setup_network_storage.is_controller_mount", side_effect=is_ctrl), \
         patch("setup_network_storage.util.should_mount_slurm_bucket", return_value=False), \
         patch("setup_network_storage.util.mkdirp"), \
         patch("setup_network_storage.os.chmod"), \
         patch("setup_network_storage.run") as mock_run:
        with pytest.raises(PermissionError, match="denied"):
            setup_network_storage.setup_nfs_exports(prepare_paths=False)
    mock_run.assert_not_called()


def test_refresh_exports_dry_run_previews_and_warns_uncovered_clients(tmp_path, capsys, caplog):
    lkp = _controller_lkp(nfs_export_clients=["10.0.0.0/24"])
    exports_file = tmp_path / "exports.d" / "slurm.exports"
    ss_out = (
        "0  0  10.0.0.2:2049  10.0.0.4:751\n"
        "0  0  [::ffff:10.0.0.2]:2049  [::ffff:10.9.0.5]%eth0:832\n"
        "0  0  [::ffff:10.0.0.2]:2049  [::ffff:10.9.0.5]:833\n"
    )
    ss_res = MagicMock(returncode=0, stdout=ss_out)

    def is_ctrl(m):
        return bool(m) and not m.server_ip

    with patch("setup_network_storage.os.geteuid", return_value=0), \
         patch("setup_network_storage.util._fetch_config", return_value=None), \
         patch("util.lookup", return_value=lkp), \
         patch("setup_network_storage.SLURM_EXPORTS_FILE", exports_file), \
         patch("setup_network_storage.resolve_network_storage", return_value=[_mnt(server=None, path="/home")]), \
         patch("setup_network_storage.is_controller_mount", side_effect=is_ctrl), \
         patch("setup_network_storage.util.should_mount_slurm_bucket", return_value=False), \
         patch("setup_network_storage.run", return_value=ss_res) as mock_run:
        setup_network_storage.refresh_exports(dry_run=True)

    out = capsys.readouterr().out
    assert "/home  10.0.0.0/24(rw,no_subtree_check,no_root_squash)" in out
    assert not exports_file.exists()
    assert mock_run.call_args.args == ("ss -Htn state established '( sport = :2049 )'",)
    assert mock_run.call_args.kwargs["check"] is False
    assert "/usr/sbin:/sbin:" in mock_run.call_args.kwargs["env"]["PATH"]
    assert "10.9.0.5" in caplog.text
    assert "10.0.0.4" not in caplog.text


def test_wait_for_file_revalidates_parent_dir_and_defaults_to_300s(tmp_path):
    import inspect

    sig = inspect.signature(setup_network_storage.wait_for_file)
    assert sig.parameters["timeout"].default == 300

    key_file = tmp_path / "slurm.key"
    listdir_calls = []

    def fake_listdir(p):
        listdir_calls.append(p)
        if len(listdir_calls) == 2:
            key_file.write_bytes(b"secret-slurm-key")
        return []

    with patch("setup_network_storage.os.listdir", side_effect=fake_listdir), \
         patch("setup_network_storage.time.sleep"):
        setup_network_storage.wait_for_file(key_file)

    assert len(listdir_calls) == 2

    # Parent listdir failure (e.g. 0o711 dir) must not block reading an accessible target file.
    with patch("setup_network_storage.os.listdir", side_effect=PermissionError("no read on dir")), \
         patch("setup_network_storage.time.sleep"):
        setup_network_storage.wait_for_file(key_file)


def test_host_mem_total_bytes():
    with patch("setup_network_storage.os.sysconf", side_effect=[4096, 1024 * 1024]):
        assert setup_network_storage._host_mem_total_bytes() == 4 * 1024 * 1024 * 1024
    with patch("setup_network_storage.os.sysconf", side_effect=OSError("unsupported")):
        assert setup_network_storage._host_mem_total_bytes() is None


def test_calculate_nfsd_threads_scales_and_caps_by_ram(caplog):
    from common import TstCfg, TstNodeset

    def _mk_lkp(n_static: int, n_dyn: int, login_cnt: int = 1, backup: bool = False):
        cfg = TstCfg(
            slurm_cluster_name="c",
            nodeset={
                "cpu": TstNodeset(
                    nodeset_name="cpu",
                    node_count_static=n_static,
                    node_count_dynamic_max=n_dyn,
                )
            },
        )
        cfg.login_groups = {f"lg{i}": NSDict() for i in range(login_cnt)}  # type: ignore[attr-defined]
        cfg.slurm_backup_controller_name = "c-backup" if backup else None  # type: ignore[attr-defined]
        return setup_network_storage.util.Lookup(cfg)

    gib = 1024 * 1024 * 1024
    # Ordinary clusters (<=128 clients) remain at stock 8 threads regardless of RAM.
    assert setup_network_storage.calculate_nfsd_threads(_mk_lkp(0, 10), mem_total_bytes=16 * gib) == 8
    assert setup_network_storage.calculate_nfsd_threads(_mk_lkp(0, 127, login_cnt=1), mem_total_bytes=64 * gib) == 8
    # Backup controller adds 1 client (128 compute + 0 login + 1 backup = 129 -> 9 threads).
    assert setup_network_storage.calculate_nfsd_threads(_mk_lkp(0, 128, login_cnt=0, backup=False), mem_total_bytes=16 * gib) == 8
    assert setup_network_storage.calculate_nfsd_threads(_mk_lkp(0, 128, login_cnt=0, backup=True), mem_total_bytes=16 * gib) == 9
    # Larger clusters scale at ceil(n_clients / 16).
    assert setup_network_storage.calculate_nfsd_threads(_mk_lkp(0, 250, login_cnt=0), mem_total_bytes=16 * gib) == 16
    assert setup_network_storage.calculate_nfsd_threads(_mk_lkp(0, 5900), mem_total_bytes=16 * gib) == 369
    assert setup_network_storage.calculate_nfsd_threads(_mk_lkp(0, 9216), mem_total_bytes=8 * gib) == 577
    assert setup_network_storage.calculate_nfsd_threads(_mk_lkp(0, 40000), mem_total_bytes=32 * gib) == 2048
    # Small controller with huge configured max is capped at host RAM / 12 MiB.
    assert setup_network_storage.calculate_nfsd_threads(_mk_lkp(0, 40000), mem_total_bytes=4 * gib) == 341
    assert "Capping controller nfsd threads from 2048 to 341" in caplog.text


def test_configure_nfsd_threads_writes_only_when_exporting_and_above_floor(tmp_path):
    from common import TstCfg, TstNodeset

    gib = 1024 * 1024 * 1024

    def _mk_lkp(n_dyn: int, disable_default_mounts: bool = False, external_key: bool = False):
        cfg = TstCfg(
            slurm_cluster_name="c",
            enable_slurm_auth=True,
            nodeset={"cpu": TstNodeset(nodeset_name="cpu", node_count_static=0, node_count_dynamic_max=n_dyn)},
        )
        cfg.disable_default_mounts = disable_default_mounts  # type: ignore[attr-defined]
        if external_key:
            cfg.slurm_key_mount = NSDict(  # type: ignore[attr-defined]
                server_ip="10.99.0.10",
                remote_mount="/keys",
                local_mount="/mnt/slurm-key",
                fs_type="nfs",
                mount_options="defaults",
            )
        return setup_network_storage.util.Lookup(cfg)

    # 1. Exporting controller with >128 clients writes drop-in.
    lkp_scale = _mk_lkp(512)
    conf_scale = tmp_path / "scale" / "slurm-nfsd.conf"
    with patch("setup_network_storage.lookup", return_value=lkp_scale), \
         patch("setup_network_storage.resolve_network_storage", return_value=[_mnt(server=None, path="/home")]), \
         patch("setup_network_storage.is_controller_mount", side_effect=lambda m: getattr(m, "server_ip", None) is None), \
         patch("setup_network_storage.util.should_mount_slurm_bucket", return_value=False):
        threads = setup_network_storage.configure_nfsd_threads(
            lkp=lkp_scale, conf_path=conf_scale, mem_total_bytes=16 * gib
        )
    assert threads == 32
    assert conf_scale.read_text() == "[nfsd]\nthreads = 32\n"
    assert (conf_scale.stat().st_mode & 0o777) == 0o644

    # 2. Zero-export controller (HA / disable_default_mounts + external key mount) skips drop-in.
    lkp_ha = _mk_lkp(512, disable_default_mounts=True, external_key=True)
    conf_ha = tmp_path / "ha" / "slurm-nfsd.conf"
    with patch("setup_network_storage.lookup", return_value=lkp_ha), \
         patch("setup_network_storage.resolve_network_storage", return_value=[_mnt(server="10.99.0.10", path="/home")]), \
         patch("setup_network_storage.is_controller_mount", side_effect=lambda m: getattr(m, "server_ip", None) is None), \
         patch("setup_network_storage.util.should_mount_slurm_bucket", return_value=False):
        assert setup_network_storage.configure_nfsd_threads(
            lkp=lkp_ha, conf_path=conf_ha, mem_total_bytes=16 * gib
        ) is None
    assert not conf_ha.exists()

    # 3. Exporting controller with <=128 clients skips drop-in so stock/custom /etc/nfs.conf stays untouched.
    lkp_small = _mk_lkp(64)
    conf_small = tmp_path / "small" / "slurm-nfsd.conf"
    with patch("setup_network_storage.lookup", return_value=lkp_small), \
         patch("setup_network_storage.resolve_network_storage", return_value=[_mnt(server=None, path="/home")]), \
         patch("setup_network_storage.is_controller_mount", side_effect=lambda m: getattr(m, "server_ip", None) is None), \
         patch("setup_network_storage.util.should_mount_slurm_bucket", return_value=False):
        assert setup_network_storage.configure_nfsd_threads(
            lkp=lkp_small, conf_path=conf_small, mem_total_bytes=16 * gib
        ) is None
    assert not conf_small.exists()
