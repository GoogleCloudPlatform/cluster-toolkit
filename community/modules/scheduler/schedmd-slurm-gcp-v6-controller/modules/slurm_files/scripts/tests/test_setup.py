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

import json
import shlex
import stat
import subprocess
import tempfile
from pathlib import Path

import pytest
from mock import Mock, patch
from common import TstCfg  # needed to import util
import util
import setup


@pytest.mark.parametrize("data_type,altered", [("text", True), ("mediumtext", False), ("", False)])
def test_widen_event_cluster_nodes(data_type, altered):
    lkp = util.Lookup(TstCfg(slurm_cluster_name="m22"))
    with patch.object(setup, "run", return_value=Mock(stdout=f"{data_type}\n")) as run:
        setup.widen_event_cluster_nodes(lkp)
    sql = [shlex.split(c.args[0])[-1] for c in run.call_args_list]
    assert "table_name='m22_event_table'" in sql[0]
    assert len(sql) == (2 if altered else 1)
    if altered:
        assert sql[1] == "alter table `m22_event_table` modify `cluster_nodes` mediumtext not null default ''"


@pytest.mark.parametrize("data_type,warned", [("mediumtext", False), ("", True)])
def test_widen_event_cluster_nodes_missing_column_is_a_warning(data_type, warned):
    lkp = util.Lookup(TstCfg(slurm_cluster_name="m22"))
    with patch.object(setup, "run", return_value=Mock(stdout=f"{data_type}\n")), \
            patch.object(setup.log, "warning") as warning, patch.object(setup.log, "info") as info:
        setup.widen_event_cluster_nodes(lkp)
    assert warning.called == warned
    assert info.called != warned


def test_widen_event_cluster_nodes_failure_is_logged():
    lkp = util.Lookup(TstCfg(slurm_cluster_name="m22"))
    err = subprocess.CalledProcessError(1, "mysql")
    with patch.object(setup, "run", side_effect=[Mock(stdout="text\n"), err]), \
            patch.object(setup.log, "exception") as log_exc:
        setup.widen_event_cluster_nodes(lkp)
    log_exc.assert_called_once()


def _cloudsql_lkp():
    cfg = util.NSDict(project="p", slurm_cluster_name="m22", cloudsql_secret="projects/p/secrets/m22-slurm-secret-cloudsql")
    return util.Lookup(cfg)


# server_ip is a bare IP, as the slurm-cloudsql-federation module outputs it.
CLOUDSQL_SECRET = {"db_name": "slurm_accounting", "user": "slurm", "password": 's3cr"et\\#pass', "server_ip": "10.80.0.25"}


def _cnf_path(cmd: str) -> Path:
    """Option file of a mysql command. mysql only accepts --defaults-file as the first argument."""
    tokens = shlex.split(cmd)
    assert tokens[0] == "mysql" and tokens[1].startswith("--defaults-file=")
    return Path(tokens[1].split("=", 1)[1])


@pytest.mark.parametrize("data_type,altered", [("text", True), ("mediumtext", False), ("", False)])
def test_widen_event_cluster_nodes_cloudsql(data_type, altered):
    seen = []  # (option file path, its text, its mode) for every mysql call

    def fake_run(cmd, **kwargs):
        assert "s3cr" not in cmd  # the password must never be on a command line
        cnf = _cnf_path(cmd)
        seen.append((cnf, cnf.read_text(), stat.S_IMODE(cnf.stat().st_mode)))
        return Mock(stdout=f"{data_type}\n")

    with patch.object(util, "access_secret_version", return_value=json.dumps(CLOUDSQL_SECRET)) as secret, \
            patch.object(setup, "run", side_effect=fake_run) as run:
        setup.widen_event_cluster_nodes(_cloudsql_lkp())

    secret.assert_called_once_with("p", "m22-slurm-secret-cloudsql")
    assert len(seen) == (2 if altered else 1)
    assert all(mode == 0o600 for _, _, mode in seen)
    assert not seen[0][0].exists()  # removed afterwards
    assert seen[0][1] == '[client]\nhost="10.80.0.25"\nport=3306\nuser="slurm"\npassword="s3cr\\"et\\\\#pass"\nloose-ssl-verify-server-cert=0\n'
    sql = [shlex.split(c.args[0])[-1] for c in run.call_args_list]
    assert "table_schema='slurm_accounting'" in sql[0] and "table_name='m22_event_table'" in sql[0]
    if altered:
        assert shlex.split(run.call_args_list[1].args[0])[-3] == "slurm_accounting"
        assert sql[1] == "set session lock_wait_timeout=120; alter table `m22_event_table` modify `cluster_nodes` mediumtext not null"


@pytest.mark.parametrize("secret,cnf_text,db_name", [
    # explicit port
    ({**CLOUDSQL_SECRET, "server_ip": "10.80.0.25:3307"},
     '[client]\nhost="10.80.0.25"\nport=3307\nuser="slurm"\npassword="s3cr\\"et\\\\#pass"\nloose-ssl-verify-server-cert=0\n', "slurm_accounting"),
    # empty and omitted fields fall back to the defaults slurmdbd.conf uses
    ({"server_ip": "10.80.0.25", "db_name": "", "user": ""},
     '[client]\nhost="10.80.0.25"\nport=3306\nuser="slurm"\npassword=""\nloose-ssl-verify-server-cert=0\n', "slurm_acct_db"),
    # numbers are used as text
    ({**CLOUDSQL_SECRET, "user": 42, "password": 123456},
     '[client]\nhost="10.80.0.25"\nport=3306\nuser="42"\npassword="123456"\nloose-ssl-verify-server-cert=0\n', "slurm_accounting"),
])
def test_widen_event_cluster_nodes_cloudsql_option_file(secret, cnf_text, db_name):
    seen = []

    def fake_run(cmd, **kwargs):
        seen.append(_cnf_path(cmd).read_text())
        return Mock(stdout="mediumtext\n")

    with patch.object(util, "access_secret_version", return_value=json.dumps(secret)), \
            patch.object(setup, "run", side_effect=fake_run) as run:
        setup.widen_event_cluster_nodes(_cloudsql_lkp())
    assert seen == [cnf_text]
    assert f"table_schema='{db_name}'" in shlex.split(run.call_args.args[0])[-1]


def test_mysql_cnf_value_keeps_a_value_on_one_quoted_line():
    assert setup._mysql_cnf_value('a\nb\rc"d\\e #f') == '"a\\nb\\rc\\"d\\\\e #f"'


@pytest.mark.parametrize("failing_call", [1, 2])  # 1: the column query, 2: the ALTER
def test_widen_event_cluster_nodes_cloudsql_removes_option_file_on_failure(failing_call):
    paths = []

    def fake_run(cmd, **kwargs):
        paths.append(_cnf_path(cmd))
        if len(paths) == failing_call:
            raise subprocess.CalledProcessError(1, "mysql")
        return Mock(stdout="text\n")

    with patch.object(util, "access_secret_version", return_value=json.dumps(CLOUDSQL_SECRET)), \
            patch.object(setup, "run", side_effect=fake_run), \
            patch.object(setup.log, "exception") as log_exc:
        setup.widen_event_cluster_nodes(_cloudsql_lkp())
    log_exc.assert_called_once()
    assert len(paths) == failing_call and not paths[0].exists()


@pytest.mark.parametrize("secret,logged", [
    (None, "warning"),                                                             # secret missing
    ("not json", "exception"),
    (json.dumps({**CLOUDSQL_SECRET, "server_ip": ""}), "warning"),                 # no host
    (json.dumps({**CLOUDSQL_SECRET, "server_ip": "10.80.0.25:x"}), "warning"),     # bad port
    (json.dumps({**CLOUDSQL_SECRET, "server_ip": "10.80.0.25:0"}), "warning"),     # port out of range
    (json.dumps({**CLOUDSQL_SECRET, "server_ip": "10.80.0.25:99999"}), "warning"), # port out of range
    (json.dumps({**CLOUDSQL_SECRET, "server_ip": "10.80.0.25:\u0663\u0663\u0660\u0666"}), "warning"),  # non-ASCII digits
    (json.dumps({**CLOUDSQL_SECRET, "db_name": "a' or '1'='1"}), "warning"),       # unexpected database name
    (json.dumps({**CLOUDSQL_SECRET, "db_name": "--skip-ssl"}), "warning"),         # would be read by mysql as an option
    (json.dumps({**CLOUDSQL_SECRET, "db_name": "a" * 65}), "warning"),             # longer than a MySQL database name
    (json.dumps({**CLOUDSQL_SECRET, "password": "ab\x00cd"}), "warning"),          # NUL character in a value
])
def test_widen_event_cluster_nodes_cloudsql_unusable_secret_is_skipped(secret, logged):
    with patch.object(util, "access_secret_version", return_value=secret), \
            patch.object(setup, "run") as run, \
            patch.object(setup.log, "warning") as warning, patch.object(setup.log, "exception") as exception:
        setup.widen_event_cluster_nodes(_cloudsql_lkp())  # must not raise
    run.assert_not_called()
    assert warning.called == (logged == "warning")
    assert exception.called == (logged == "exception")


def test_widen_event_cluster_nodes_cloudsql_removes_option_file_when_write_fails(tmp_path, monkeypatch):
    monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))
    opened = []
    real = tempfile.NamedTemporaryFile

    def file_with_failing_write(*args, **kwargs):
        f = real(*args, **kwargs)
        setattr(f, "write", Mock(side_effect=OSError(28, "No space left on device")))
        opened.append(f)
        return f

    with patch.object(util, "access_secret_version", return_value=json.dumps(CLOUDSQL_SECRET)), \
            patch.object(setup.tempfile, "NamedTemporaryFile", side_effect=file_with_failing_write), \
            patch.object(setup, "run") as run, \
            patch.object(setup.log, "exception") as log_exc:
        setup.widen_event_cluster_nodes(_cloudsql_lkp())  # must not raise
    run.assert_not_called()
    log_exc.assert_called_once()
    assert len(opened) == 1 and opened[0].closed  # no open file handle left
    assert list(tmp_path.iterdir()) == []         # no file left


# Everything setup_controller() calls besides the two steps under test.
_CONTROLLER_STEPS = (
    "install_custom_scripts", "setup_sudoers", "setup_network_storage", "mount_save_state_disk", "setup_jwt_key",
    "setup_key", "run_custom_scripts", "check_slurmdbd_ready", "setup_slurm_health_check_service",
    "configure_nfs_mountd_port", "setup_nfs_exports", "setup_maintenance_script", "self_report_controller_address",
    "configure_controller_systemd_units", "configure_nfsd_threads",
)


@pytest.mark.parametrize("is_primary", [True, False])
@pytest.mark.parametrize("cloudsql_secret", ["projects/p/secrets/m22-slurm-secret-cloudsql", None])
def test_setup_controller_widens_on_primary_for_local_db_and_cloudsql(tmp_path, is_primary, cloudsql_secret):
    cfg = util.NSDict(slurm_cluster_name="m22", cloudsql_secret=cloudsql_secret, enable_slurm_auth=True)
    lkp = util.Lookup(cfg)
    if not is_primary:
        (tmp_path / "db_initialized").touch()  # the backup controller waits for this file
    steps = {name: Mock() for name in _CONTROLLER_STEPS}
    order = []  # the commands and the widen call, in the order setup_controller() makes them

    def fake_run(cmd, **kwargs):
        order.append(cmd)
        return Mock(stdout="", returncode=0)

    def fake_widen(lkp):
        assert not (tmp_path / "db_initialized").exists()
        order.append("widen")

    with patch.multiple(setup, **steps), \
            patch.object(setup, "widen_event_cluster_nodes", side_effect=fake_widen) as widen, \
            patch.object(setup, "configure_mysql") as configure_mysql, \
            patch.object(setup, "run", side_effect=fake_run), \
            patch.object(setup, "slurmdirs", util.NSDict(state=tmp_path, prefix=tmp_path)), \
            patch.object(setup, "dirs", util.NSDict(scripts=tmp_path)), \
            patch.object(setup.util, "lookup", return_value=lkp), \
            patch.object(setup.util, "chown_slurm"), \
            patch.object(setup.conf, "get_generator"), \
            patch("slurmsync.sync_instances") as sync_instances:
        setup.setup_controller(is_primary=is_primary)

    # slurmcmd.timer is the only caller of sync_instances; a direct call would run alongside it as root.
    sync_instances.assert_not_called()
    assert "systemctl enable --now slurmcmd.timer" in order
    assert widen.called == is_primary                        # primary only, for both databases
    if is_primary:
        # slurmdbd must be up, cluster registered, and slurmctld not started yet
        assert (
            order.index("systemctl restart slurmdbd")
            < order.index(f"{tmp_path}/bin/sacctmgr -i add cluster m22")
            < order.index("widen")
            < order.index("systemctl restart slurmctld")
        )
        assert (tmp_path / "db_initialized").exists()
    assert configure_mysql.called == (cloudsql_secret is None)  # local MariaDB is not set up with CloudSQL


def test_configure_nfs_mountd_port(tmp_path):
    conf_file = tmp_path / "nfs.conf.d" / "slurm-mountd.conf"
    with patch.object(setup, "NFS_MOUNTD_CONF", conf_file):
        setup.configure_nfs_mountd_port()
    assert conf_file.read_text() == "[mountd]\nport = 20048\n"


def test_configure_controller_systemd_units(tmp_path):
    import os

    old_umask = os.umask(0o077)
    try:
        with patch.object(setup, "run", return_value=Mock(returncode=0)) as run_mock:
            setup.configure_controller_systemd_units(systemd_dir=tmp_path)
            assert run_mock.call_count == 1
            assert "daemon-reload" in run_mock.call_args.args[0]
            assert run_mock.call_args.kwargs.get("check", True) is True
            for svc in ("slurmctld.service", "slurmdbd.service", "slurmrestd.service"):
                dropin = tmp_path / f"{svc}.d" / "90-slurm-restart.conf"
                content = dropin.read_text()
                assert (dropin.stat().st_mode & 0o777) == 0o644
                assert "[Unit]" in content
                assert "StartLimitIntervalSec=300s" in content
                assert "StartLimitBurst=5" in content
                assert "Restart=on-failure" in content
                assert "RestartSec=5s" in content
                assert "LimitNOFILE" not in content
            # Idempotent second call must not trigger daemon-reload
            setup.configure_controller_systemd_units(systemd_dir=tmp_path)
            assert run_mock.call_count == 1
    finally:
        os.umask(old_umask)


def test_setup_key_atomic_publish_restricts_mode_and_uses_300s_default(tmp_path):
    import os
    import stat

    etc_primary = tmp_path / "primary_etc"
    etc_backup = tmp_path / "backup_etc"
    state_dir = tmp_path / "state"
    dist_dir = tmp_path / "key_distribution"
    for d in (etc_primary, etc_backup, state_dir):
        d.mkdir(parents=True)

    cfg = TstCfg(enable_slurm_auth=True)
    cfg.controller_state_disk = None  # type: ignore[attr-defined]
    cfg.backup_controller_key_timeout = None  # type: ignore[attr-defined]
    lkp = util.Lookup(cfg)

    observed_write_modes = []
    atomic_events = []
    orig_copyfileobj = setup.shutil.copyfileobj
    orig_replace = setup.os.replace

    def spy_copyfileobj(src_f, dst_f, *args, **kwargs):
        observed_write_modes.append(stat.S_IMODE(os.fstat(dst_f.fileno()).st_mode))
        return orig_copyfileobj(src_f, dst_f, *args, **kwargs)

    def spy_chown(path, mode=None):
        atomic_events.append(("chown", str(path), mode))

    def spy_replace(src, dst):
        atomic_events.append(("replace", str(src), str(dst)))
        return orig_replace(src, dst)

    fake_slurmdirs_primary = Mock(etc=etc_primary, state=state_dir, key_distribution=dist_dir)
    with patch.object(setup, "slurmdirs", fake_slurmdirs_primary), \
         patch.object(setup.util, "slurmdirs", fake_slurmdirs_primary), \
         patch.object(setup, "_generate_key", side_effect=lambda p: p.write_bytes(b"k" * 1024)), \
         patch.object(setup.shutil, "copyfileobj", side_effect=spy_copyfileobj), \
         patch.object(setup.util, "chown_slurm", side_effect=spy_chown), \
         patch.object(setup.os, "replace", side_effect=spy_replace):
        setup.setup_key(lkp, is_primary=True)

    assert len(observed_write_modes) == 2
    assert all((m & 0o077) == 0 for m in observed_write_modes)
    assert (state_dir / "slurm.key").read_bytes() == b"k" * 1024
    assert (dist_dir / "slurm.key").read_bytes() == b"k" * 1024
    assert (state_dir / "slurm.key").stat().st_mode & 0o777 == 0o400
    assert (dist_dir / "slurm.key").stat().st_mode & 0o777 == 0o400
    assert not list(state_dir.glob(".slurm.key.tmp.*"))

    # Verify chown_slurm ran on the temp file BEFORE os.replace for both atomic publishes.
    for target in (state_dir / "slurm.key", dist_dir / "slurm.key"):
        rep_idx = next(i for i, e in enumerate(atomic_events) if e[0] == "replace" and e[2] == str(target))
        tmp_path_str = atomic_events[rep_idx][1]
        assert ".slurm.key.tmp." in tmp_path_str
        chown_idx = next(i for i, e in enumerate(atomic_events) if e[0] == "chown" and e[1] == tmp_path_str)
        assert chown_idx < rep_idx

    fake_slurmdirs_backup = Mock(etc=etc_backup, state=state_dir, key_distribution=dist_dir)
    with patch.object(setup, "slurmdirs", fake_slurmdirs_backup), \
         patch.object(setup.util, "slurmdirs", fake_slurmdirs_backup), \
         patch.object(setup, "wait_for_file") as wait_mock, \
         patch.object(setup.util, "chown_slurm"):
        setup.setup_key(lkp, is_primary=False)

    # Explicit None in config still falls back to the 300s default.
    wait_mock.assert_called_once_with(state_dir / "slurm.key", timeout=300)
    assert (etc_backup / "slurm.key").read_bytes() == b"k" * 1024


def test_atomic_copy_key_unlinks_temp_on_failure_without_masking_error(tmp_path):
    src = tmp_path / "src.key"
    src.write_bytes(b"secret")
    target = tmp_path / "dst.key"

    with patch.object(setup.util, "chown_slurm"), \
         patch.object(setup.os, "replace", side_effect=OSError("nfs EIO")):
        with pytest.raises(OSError, match="nfs EIO"):
            setup._atomic_copy_key(src, target, mode=0o400)

    assert not target.exists()
    assert not list(tmp_path.glob(".dst.key.tmp.*"))

    # If unlink itself fails on a dropped NFS mount, the original error must still propagate.
    with patch.object(setup.util, "chown_slurm"), \
         patch.object(setup.os, "replace", side_effect=OSError("original EIO")), \
         patch.object(setup.Path, "unlink", side_effect=OSError("unlink ESTALE")):
        with pytest.raises(OSError, match="original EIO"):
            setup._atomic_copy_key(src, target, mode=0o400)


@pytest.mark.parametrize("is_primary", [True, False])
def test_setup_controller_systemd_and_nfsd_ordering(is_primary, tmp_path):
    state_dir = tmp_path / "state"
    state_dir.mkdir()
    if not is_primary:
        (state_dir / "db_initialized").touch()

    cfg = TstCfg(slurm_cluster_name="c", enable_slurm_auth=True)
    cfg.cloudsql_secret = "sec"  # type: ignore[attr-defined]
    cfg.controller_state_disk = None  # type: ignore[attr-defined]
    lkp = util.Lookup(cfg)
    fake_slurmdirs = Mock(state=state_dir, prefix=tmp_path)
    events = []

    def fake_run(cmd, **kwargs):
        events.append(f"run:{cmd}")
        return Mock(returncode=0, stdout="")

    with patch.object(setup.util, "lookup", return_value=lkp), \
         patch.object(setup, "slurmdirs", fake_slurmdirs), \
         patch.object(setup.util, "chown_slurm"), \
         patch.object(setup, "install_custom_scripts"), \
         patch.object(setup.conf, "get_generator", return_value=Mock()), \
         patch.object(setup, "setup_sudoers"), \
         patch.object(setup, "setup_network_storage"), \
         patch.object(setup, "setup_jwt_key"), \
         patch.object(setup, "setup_key"), \
         patch.object(setup, "run_custom_scripts"), \
         patch.object(setup, "check_slurmdbd_ready"), \
         patch.object(setup, "setup_slurm_health_check_service"), \
         patch.object(setup, "configure_controller_systemd_units", side_effect=lambda: events.append("systemd")), \
         patch.object(setup, "configure_nfs_mountd_port", side_effect=lambda: events.append("mountd")), \
         patch.object(setup, "configure_nfsd_threads", side_effect=lambda _lkp: events.append("nfsd")), \
         patch.object(setup, "setup_nfs_exports", side_effect=lambda: events.append("exports")), \
         patch.object(setup, "setup_maintenance_script"), \
         patch.object(setup, "self_report_controller_address"), \
         patch.object(setup, "run", side_effect=fake_run):
        setup.setup_controller(is_primary=is_primary)

    assert events.index("systemd") < events.index("run:systemctl enable slurmdbd")
    assert events.index("nfsd") < events.index("run:systemctl restart nfs-server") < events.index("exports")
