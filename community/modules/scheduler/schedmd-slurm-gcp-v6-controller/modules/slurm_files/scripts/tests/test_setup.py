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


CLOUDSQL_SECRET = {"db_name": "slurm_accounting", "user": "slurm", "password": 's3cr"et\\#pass', "server_ip": "10.80.0.25:3307"}


@pytest.mark.parametrize("data_type,altered", [("text", True), ("mediumtext", False), ("", False)])
def test_widen_event_cluster_nodes_cloudsql(data_type, altered):
    seen = []  # (option file path, its text, its mode) for every mysql call

    def fake_run(cmd, **kwargs):
        assert "s3cr" not in cmd  # the password must never be on a command line
        cnf = Path(next(t for t in shlex.split(cmd) if t.startswith("--defaults-extra-file=")).split("=", 1)[1])
        seen.append((cnf, cnf.read_text(), stat.S_IMODE(cnf.stat().st_mode)))
        return Mock(stdout=f"{data_type}\n")

    with patch.object(util, "access_secret_version", return_value=json.dumps(CLOUDSQL_SECRET)) as secret, \
            patch.object(setup, "run", side_effect=fake_run) as run:
        setup.widen_event_cluster_nodes(_cloudsql_lkp())

    secret.assert_called_once_with("p", "m22-slurm-secret-cloudsql")
    assert len(seen) == (2 if altered else 1)
    assert all(mode == 0o600 for _, _, mode in seen)
    assert not seen[0][0].exists()  # removed afterwards
    assert seen[0][1] == '[client]\nhost="10.80.0.25"\nport=3307\nuser="slurm"\npassword="s3cr\\"et\\\\#pass"\n'
    sql = [shlex.split(c.args[0])[-1] for c in run.call_args_list]
    assert "table_schema='slurm_accounting'" in sql[0] and "table_name='m22_event_table'" in sql[0]
    if altered:
        assert shlex.split(run.call_args_list[1].args[0])[-3] == "slurm_accounting"
        assert sql[1] == "alter table `m22_event_table` modify `cluster_nodes` mediumtext not null"


def test_widen_event_cluster_nodes_cloudsql_removes_option_file_on_failure():
    paths = []

    def fake_run(cmd, **kwargs):
        paths.append(Path(next(t for t in shlex.split(cmd) if t.startswith("--defaults-extra-file=")).split("=", 1)[1]))
        raise subprocess.CalledProcessError(1, "mysql")

    with patch.object(util, "access_secret_version", return_value=json.dumps(CLOUDSQL_SECRET)), \
            patch.object(setup, "run", side_effect=fake_run), \
            patch.object(setup.log, "exception") as log_exc:
        setup.widen_event_cluster_nodes(_cloudsql_lkp())
    log_exc.assert_called_once()
    assert len(paths) == 1 and not paths[0].exists()


@pytest.mark.parametrize("secret", [
    None,                                                          # secret missing
    json.dumps({**CLOUDSQL_SECRET, "server_ip": ""}),              # no host
    json.dumps({**CLOUDSQL_SECRET, "server_ip": "10.80.0.25:x"}),  # bad port
    json.dumps({**CLOUDSQL_SECRET, "db_name": "a' or '1'='1"}),    # unexpected database name
    "not json",
])
def test_widen_event_cluster_nodes_cloudsql_unusable_secret_is_skipped(secret):
    with patch.object(util, "access_secret_version", return_value=secret), \
            patch.object(setup, "run") as run:
        setup.widen_event_cluster_nodes(_cloudsql_lkp())  # must not raise
    run.assert_not_called()


def test_configure_nfs_mountd_port(tmp_path):
    conf_file = tmp_path / "nfs.conf.d" / "slurm-mountd.conf"
    with patch.object(setup, "NFS_MOUNTD_CONF", conf_file):
        setup.configure_nfs_mountd_port()
    assert conf_file.read_text() == "[mountd]\nport = 20048\n"
