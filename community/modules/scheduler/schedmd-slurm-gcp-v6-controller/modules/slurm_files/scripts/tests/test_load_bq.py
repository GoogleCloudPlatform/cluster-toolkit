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
import re
import shelve
import time
from datetime import datetime, timedelta, timezone
from types import SimpleNamespace

import pytest
from unittest.mock import Mock, PropertyMock, patch
from google.api_core import exceptions
from google.cloud import bigquery as bq

from common import TstCfg  # needed to import util
import util
import load_bq


@pytest.fixture(autouse=True)
def reset_load_bq_globals():
    load_bq.client = None
    load_bq.dataset = None
    load_bq.table = None
    yield
    load_bq.client = None
    load_bq.dataset = None
    load_bq.table = None


@pytest.mark.parametrize(
    "raw_zone,expected_region",
    [
        ("projects/123456789/zones/europe-west9-a", "europe-west9"),
        ("https://www.googleapis.com/compute/v1/projects/my-proj/zones/asia-northeast1-b", "asia-northeast1"),
        ("us-central1-c", "us-central1"),
        ("  us-central1-c  ", "us-central1"),
        ("us-east1-b/", "us-east1"),
        ("", None),
        (None, None),
        ("global", None),
        ("-a", None),
        ("us-central1-", None),
        ("projects/my-proj", None),
    ],
)
def test_get_controller_region(raw_zone, expected_region):
    lkp = Mock()
    lkp.zone = raw_zone
    with patch.object(load_bq, "lookup", return_value=lkp):
        assert load_bq.get_controller_region() == expected_region


@pytest.mark.parametrize(
    "exc",
    [
        util.MetadataNotFoundError("no metadata server"),
        RuntimeError("unexpected failure"),
    ],
)
def test_get_controller_region_exception(exc):
    lkp = Mock()
    type(lkp).zone = PropertyMock(side_effect=exc)
    with patch.object(load_bq, "lookup", return_value=lkp), \
         patch.object(util.log, "warning") as mock_warn:
        assert load_bq.get_controller_region() is None
    mock_warn.assert_called_once()


def test_init_table_existing_dataset():
    cfg = TstCfg(slurm_cluster_name="m22", project="my-proj")
    lkp = util.Lookup(cfg)
    mock_client = Mock()
    mock_creds = Mock()
    mock_opts = Mock()
    dataset_ref = bq.DatasetReference(project="my-proj", dataset_id="m22_job_data")
    existing_ds = bq.Dataset(dataset_ref)
    mock_client.get_dataset.return_value = existing_ds
    mock_table = Mock()
    mock_client.create_table.return_value = mock_table
    mock_client.get_table.return_value = mock_table
    mock_client.update_table.return_value = mock_table

    with patch.object(load_bq, "lookup", return_value=lkp), \
         patch.object(load_bq.bq, "Client", return_value=mock_client) as client_cls, \
         patch.object(util, "default_credentials", return_value=mock_creds), \
         patch.object(util, "create_client_options", return_value=mock_opts):
        load_bq.init_table()

    client_cls.assert_called_once_with(
        project="my-proj",
        credentials=mock_creds,
        client_options=mock_opts,
    )
    mock_client.get_dataset.assert_called_once_with(dataset_ref)
    mock_client.create_dataset.assert_not_called()
    mock_client.create_table.assert_called_once()
    table_arg = mock_client.create_table.call_args.args[0]
    assert isinstance(table_arg, bq.Table)
    assert table_arg.reference == bq.TableReference(dataset_ref, "jobs_m22")
    assert mock_client.create_table.call_args.kwargs == {"exists_ok": True}
    mock_client.get_table.assert_called_once()
    mock_client.update_table.assert_called_once_with(mock_table, ["schema"])
    assert load_bq.dataset is existing_ds


def test_init_table_missing_dataset_sets_controller_region():
    cfg = TstCfg(slurm_cluster_name="m22", project="my-proj")
    lkp = util.Lookup(cfg)
    mock_client = Mock()
    dataset_ref = bq.DatasetReference(project="my-proj", dataset_id="m22_job_data")
    created_ds = bq.Dataset(dataset_ref)
    created_ds.location = "europe-west9"
    mock_client.get_dataset.side_effect = exceptions.NotFound("Dataset not found")
    mock_client.create_dataset.return_value = created_ds
    mock_table = Mock()
    mock_client.create_table.return_value = mock_table
    mock_client.get_table.return_value = mock_table
    mock_client.update_table.return_value = mock_table

    with patch.object(load_bq, "lookup", return_value=lkp), \
         patch.object(util, "instance_metadata", return_value="projects/my-proj/zones/europe-west9-a") as mock_meta, \
         patch.object(load_bq.bq, "Client", return_value=mock_client), \
         patch.object(util, "default_credentials", return_value=Mock()), \
         patch.object(util, "create_client_options", return_value=Mock()):
        load_bq.init_table()

    mock_meta.assert_called_once_with("zone")
    mock_client.get_dataset.assert_called_once_with(dataset_ref)
    mock_client.create_dataset.assert_called_once()
    ds_arg = mock_client.create_dataset.call_args.args[0]
    assert isinstance(ds_arg, bq.Dataset)
    assert ds_arg.reference == dataset_ref
    assert ds_arg.location == "europe-west9"
    assert mock_client.create_dataset.call_args.kwargs == {"exists_ok": True}
    mock_client.create_table.assert_called_once()
    mock_client.get_table.assert_called_once()
    mock_client.update_table.assert_called_once_with(mock_table, ["schema"])


def test_init_table_missing_dataset_when_region_is_none():
    cfg = TstCfg(slurm_cluster_name="m22", project="my-proj")
    lkp = util.Lookup(cfg)
    mock_client = Mock()
    dataset_ref = bq.DatasetReference(project="my-proj", dataset_id="m22_job_data")
    mock_client.get_dataset.side_effect = exceptions.NotFound("Dataset not found")
    mock_client.create_dataset.return_value = bq.Dataset(dataset_ref)
    mock_table = Mock()
    mock_client.create_table.return_value = mock_table
    mock_client.get_table.return_value = mock_table
    mock_client.update_table.return_value = mock_table

    with patch.object(load_bq, "lookup", return_value=lkp), \
         patch.object(util, "instance_metadata", side_effect=util.MetadataNotFoundError("no metadata")), \
         patch.object(load_bq.bq, "Client", return_value=mock_client), \
         patch.object(util, "default_credentials", return_value=Mock()), \
         patch.object(util, "create_client_options", return_value=Mock()):
        load_bq.init_table()

    mock_client.create_dataset.assert_called_once()
    ds_arg = mock_client.create_dataset.call_args.args[0]
    assert isinstance(ds_arg, bq.Dataset)
    assert ds_arg.reference == dataset_ref
    assert ds_arg.location is None
    assert mock_client.create_dataset.call_args.kwargs == {"exists_ok": True}


def test_init_table_get_dataset_forbidden_propagates():
    cfg = TstCfg(slurm_cluster_name="m22", project="my-proj")
    lkp = util.Lookup(cfg)
    mock_client = Mock()
    mock_client.get_dataset.side_effect = exceptions.Forbidden("org policy")

    with patch.object(load_bq, "lookup", return_value=lkp), \
         patch.object(load_bq.bq, "Client", return_value=mock_client), \
         patch.object(util, "default_credentials", return_value=Mock()), \
         patch.object(util, "create_client_options", return_value=Mock()):
        with pytest.raises(exceptions.Forbidden):
            load_bq.init_table()

    mock_client.create_dataset.assert_not_called()


def test_init_table_idempotent():
    cfg = TstCfg(slurm_cluster_name="m22", project="my-proj")
    lkp = util.Lookup(cfg)
    mock_client = Mock()
    dataset_ref = bq.DatasetReference(project="my-proj", dataset_id="m22_job_data")
    existing_ds = bq.Dataset(dataset_ref)
    mock_client.get_dataset.return_value = existing_ds
    mock_table = Mock()
    mock_client.create_table.return_value = mock_table
    mock_client.get_table.return_value = mock_table
    mock_client.update_table.return_value = mock_table

    with patch.object(load_bq, "lookup", return_value=lkp), \
         patch.object(load_bq.bq, "Client", return_value=mock_client) as client_cls, \
         patch.object(util, "default_credentials", return_value=Mock()), \
         patch.object(util, "create_client_options", return_value=Mock()):
        load_bq.init_table()
        assert isinstance(load_bq.dataset, bq.Dataset)
        load_bq.init_table()

    client_cls.assert_called_once()
    assert mock_client.get_dataset.call_count == 2
    for call_args in mock_client.get_dataset.call_args_list:
        assert call_args.args[0] == dataset_ref


def test_bq_submit_uninitialized_raises():
    with pytest.raises(RuntimeError, match="init_table"):
        load_bq.bq_submit([{"job_id": "1"}])


def test_main_disabled_exits_early():
    cfg = util.NSDict(enable_bigquery_load=False)
    lkp = util.Lookup(cfg)

    with patch.object(load_bq, "lookup", return_value=lkp), \
         patch.object(load_bq, "init_table") as mock_init_table, \
         patch.object(load_bq, "purge_job_idx_cache") as mock_purge, \
         patch.object(load_bq.bq, "Client") as mock_client_cls:
        with pytest.raises(SystemExit) as exc_info:
            load_bq.main()

    assert exc_info.value.code == 0
    mock_init_table.assert_not_called()
    mock_purge.assert_not_called()
    mock_client_cls.assert_not_called()


SACCT_FIELDS = list(load_bq.slurm_field_map)
SUBMIT = "2026-01-01T00:00:00"
RESUBMIT = "2026-01-01T00:05:00"


def epoch(time_string):
    return int(datetime.strptime(time_string, load_bq.SLURM_TIME_FORMAT).timestamp())


def sacct_line(raw_id, **overrides):
    job = dict.fromkeys(SACCT_FIELDS, "")
    job.update(
        job_db_uuid=str(1000 + raw_id),
        job_id_raw=str(raw_id),
        job_id=str(raw_id),
        state="COMPLETED",
        submit_time=SUBMIT,
        start_time="2026-01-01T00:00:01",
        end_time="2026-01-01T00:00:02",
        user="alice",
        uid="1001",
    )
    job.update(overrides)
    return "|".join(job[f] for f in SACCT_FIELDS)


def json_job(
    job_id, name, comment="", wckey="", submit=SUBMIT, wckey_flags=(), admin_comment=""
):
    return {
        "job_id": job_id,
        "name": name,
        "comment": {"job": comment, "administrator": admin_comment},
        "wckey": {"wckey": wckey, "flags": list(wckey_flags)},
        "time": {"submission": epoch(submit)},
    }


@pytest.fixture
def sacct(tmp_path, monkeypatch):
    """Fakes both sacct calls.

    Set .lines, and .json to a list of jobs, an exception, or a function of the
    sacct --json command that returns one of those.
    """
    fake = SimpleNamespace(
        lines=[], json=[], env=None, cmd=None, json_cmds=[], json_kwargs=None
    )

    def run(cmd, **kwargs):
        if "--json" not in cmd:
            fake.cmd = cmd
            fake.env = kwargs.get("env")
            return SimpleNamespace(stdout="".join(f"{line}\n" for line in fake.lines))
        fake.json_cmds.append(cmd)
        fake.json_kwargs = kwargs
        res = fake.json(cmd) if callable(fake.json) else fake.json
        if isinstance(res, Exception):
            raise res
        return SimpleNamespace(stdout=json.dumps({"jobs": res}))

    cache = str(tmp_path / "cache")
    shelve.open(cache).close()
    fake.cache = cache
    fake.log = Mock()
    lkp = Mock()
    lkp.cfg.cluster_id = "c"
    lkp.cfg.slurm_cluster_name = "n"
    monkeypatch.setattr(load_bq, "job_idx_cache_path", cache)
    monkeypatch.setattr(load_bq, "run", run)
    monkeypatch.setattr(load_bq, "lookup", lambda: lkp)
    monkeypatch.setattr(load_bq.time, "sleep", lambda s: None)
    monkeypatch.setattr(util, "log", fake.log)
    return fake


WINDOW_START = datetime(2026, 1, 1)
WINDOW_END = datetime(2026, 1, 1, 0, 15)


def load_jobs():
    return load_bq.load_slurm_jobs(WINDOW_START, WINDOW_END)


@pytest.fixture
def local_tz_controller(monkeypatch):
    """Run on a controller whose local time has DST (US Pacific)."""
    with monkeypatch.context() as m:
        m.setenv("TZ", "PST8PDT,M3.2.0,M11.1.0")
        time.tzset()
        yield
    time.tzset()


@pytest.fixture
def loader(sacct, tmp_path, monkeypatch):
    """The sacct fake plus what main() needs. .submitted collects the rows sent to BigQuery."""
    sacct.submitted = []
    sacct.timestamp_file = tmp_path / "bq_timestamp"
    monkeypatch.setattr(load_bq, "timestamp_file", sacct.timestamp_file)
    monkeypatch.setattr(load_bq, "init_table", lambda: None)
    monkeypatch.setattr(load_bq, "bq_submit", sacct.submitted.extend)
    return sacct


def requested_ids(cmd):
    match = re.search(r" -j (\S+) --json$", cmd)
    assert match, cmd
    return match.group(1).split(",")


def test_free_text_fields_are_read_from_json_only():
    free_text = {"JobName", "Wckey", "Comment", "AdminComment", "Extra"}
    assert not free_text & set(load_bq.slurm_field_map.values())


def test_text_comes_from_json(sacct):
    sacct.lines = [sacct_line(1), sacct_line(2)]
    sacct.json = [
        json_job(1, "a|b\nc", comment="x|y", wckey="w|k", admin_comment="adm|z"),
        json_job(2, ""),
    ]
    rows = load_jobs()
    assert [r["job_id_raw"] for r in rows] == [1, 2]
    assert (
        rows[0]["job_name"],
        rows[0]["comment"],
        rows[0]["admin_comment"],
        rows[0]["wckey"],
    ) == ("a|b\nc", "x|y", "adm|z", "w|k")
    assert rows[1]["job_name"] == ""
    assert rows[0]["user"] == "alice" and rows[0]["uid"] == 1001
    assert not sacct.log.warning.called and not sacct.log.error.called


def test_both_sacct_calls_use_the_same_filters(sacct):
    sacct.lines = [sacct_line(1)]
    sacct.json = [json_job(1, "ok")]
    load_jobs()
    filters, _, output_flags = sacct.cmd.partition(" --format=")
    assert output_flags.endswith(" --parsable2 --noheader")
    assert sacct.json_cmds == [f"{filters} -j 1 --json"]
    assert filters == (
        "sacct --start 2026-01-01T00:00:00 --end 2026-01-01T00:15:00 -X "
        "--state=BOOT_FAIL,CANCELLED,COMPLETED,DEADLINE,FAILED,NODE_FAIL,"
        "OUT_OF_MEMORY,PREEMPTED,REQUEUED,REVOKED,TIMEOUT --allusers --duplicates"
    )
    assert sacct.json_kwargs["timeout"] == load_bq.JSON_TIMEOUT
    assert sacct.json_kwargs["encoding"] == "utf-8"
    assert sacct.json_kwargs["errors"] == "replace"


def test_json_is_read_in_batches_of_new_job_ids(sacct, monkeypatch):
    with shelve.open(sacct.cache) as cache:
        cache["1001"] = datetime.now()
    monkeypatch.setattr(load_bq, "JSON_BATCH_SIZE", 2)
    sacct.lines = [sacct_line(i) for i in range(1, 7)]
    sacct.json = lambda cmd: [json_job(int(i), f"name{i}") for i in requested_ids(cmd)]
    rows = load_jobs()
    assert [requested_ids(cmd) for cmd in sacct.json_cmds] == [
        ["2", "3"],
        ["4", "5"],
        ["6"],
    ]
    assert [r["job_name"] for r in rows] == [f"name{i}" for i in range(2, 7)]


def test_array_tasks_are_requested_by_task_id(sacct):
    sacct.lines = [sacct_line(6, job_id="4_0"), sacct_line(4, job_id="4_1")]
    sacct.json = [json_job(6, "a"), json_job(4, "a")]
    rows = load_jobs()
    assert requested_ids(sacct.json_cmds[0]) == ["4_0", "4_1"]
    assert [r["job_name"] for r in rows] == ["a", "a"]


def test_grouped_array_record_is_loaded_without_text(sacct):
    with shelve.open(sacct.cache) as cache:
        cache["1017"] = datetime.now()
    sacct.lines = [
        sacct_line(17, job_id="16_1"),
        sacct_line(16, job_id="16_[2-3]"),
        sacct_line(20),
    ]
    sacct.json = lambda cmd: [json_job(int(i), f"name{i}") for i in requested_ids(cmd)]
    rows = load_jobs()
    assert [requested_ids(cmd) for cmd in sacct.json_cmds] == [["20"]]
    assert [(r["job_id"], r.get("job_name")) for r in rows] == [
        ("16_[2-3]", None),
        ("20", "name20"),
    ]
    assert "not loaded for 1 of 2 jobs" in sacct.log.warning.call_args.args[0]


def test_json_is_not_called_when_nothing_is_new(sacct):
    assert load_jobs() == []
    assert sacct.json_cmds == []


def test_unexpected_lines_are_skipped(sacct):
    sacct.lines = [
        sacct_line(1) + "|extra",
        "short|line",
        sacct_line(2, submit_time="not-a-date"),
        sacct_line(3),
    ]
    sacct.json = [json_job(3, "ok")]
    assert [r["job_id_raw"] for r in load_jobs()] == [3]
    assert sacct.log.error.call_count == 3
    assert requested_ids(sacct.json_cmds[0]) == ["3"]
    assert not sacct.log.warning.called


@pytest.mark.parametrize(
    "lines",
    [["short|line"], [sacct_line(1, submit_time="not-a-date")]],
)
def test_load_fails_when_no_line_can_be_read(sacct, lines):
    sacct.lines = lines
    with pytest.raises(RuntimeError, match="none of the 1 sacct lines could be loaded"):
        load_jobs()
    assert sacct.json_cmds == []


def test_load_fails_when_only_already_loaded_jobs_can_be_read(sacct):
    with shelve.open(sacct.cache) as cache:
        cache["1001"] = datetime.now()
    sacct.lines = [sacct_line(1), sacct_line(2, submit_time="not-a-date")]
    with pytest.raises(RuntimeError, match="none of the 1 sacct lines could be loaded"):
        load_jobs()


def test_load_passes_when_every_job_is_already_loaded(sacct):
    with shelve.open(sacct.cache) as cache:
        cache["1001"] = datetime.now()
    sacct.lines = [sacct_line(1)]
    assert load_jobs() == []


def test_main_keeps_the_checkpoint_until_a_new_job_can_be_read(loader):
    loader.timestamp_file.write_text("2026-01-01T00:10:00")
    with shelve.open(loader.cache) as cache:
        cache["1001"] = datetime.now()
    loader.lines = [sacct_line(1), sacct_line(2, end_time="not-a-date")]
    with pytest.raises(RuntimeError):
        load_bq.main()
    assert loader.timestamp_file.read_text() == "2026-01-01T00:10:00"
    assert loader.submitted == []

    loader.lines = [sacct_line(1), sacct_line(2)]
    loader.json = [json_job(2, "ok")]
    load_bq.main()
    assert [r["job_id_raw"] for r in loader.submitted] == [2]
    assert loader.timestamp_file.read_text() != "2026-01-01T00:10:00"


def test_jobs_are_not_loaded_twice_after_a_long_run(loader):
    loader.lines = [sacct_line(1), sacct_line(2)]
    loader.json = [json_job(1, "a"), json_job(2, "b")]
    load_bq.main()
    assert [r["job_id_raw"] for r in loader.submitted] == [1, 2]

    # the first run took long: by the next one its window ended 35 minutes ago
    window_end = datetime.now().replace(microsecond=0) - timedelta(minutes=35)
    loader.timestamp_file.write_text(window_end.isoformat(timespec="seconds"))
    with shelve.open(loader.cache) as cache:
        for job_idx in list(cache):
            cache[job_idx] = window_end
        cache["older"] = window_end - timedelta(hours=2)
    load_bq.main()
    assert [r["job_id_raw"] for r in loader.submitted] == [1, 2]
    with shelve.open(loader.cache) as cache:
        assert sorted(cache) == ["1001", "1002"]


@pytest.mark.parametrize("no_time", ["None", "Unknown", ""])
def test_job_without_start_time_is_loaded(sacct, no_time):
    sacct.lines = [sacct_line(3, start_time=no_time)]
    sacct.json = ["unexpected", json_job(3, "ok")]
    rows = load_jobs()
    assert [r["job_id_raw"] for r in rows] == [3]
    assert rows[0]["start_time"] is None and rows[0]["job_name"] == "ok"


def test_exit_code_is_loaded(sacct):
    field = next(k for k, v in load_bq.slurm_field_map.items() if v == "ExitCode")
    sacct.lines = [sacct_line(1, **{field: "1:0"})]
    assert load_jobs()[0]["exitcode"] == "1:0"


@pytest.mark.parametrize(
    "bad_json",
    [
        RuntimeError("sacct failed"),
        {"not": "a list"},
        [{"job_id": 1}],
        [
            {
                "job_id": 1,
                "name": 7,
                "comment": {"job": None, "administrator": None},
                "wckey": None,
                "time": {"submission": epoch(SUBMIT)},
            }
        ],
    ],
)
def test_json_problem_still_loads_rows(sacct, bad_json):
    sacct.lines = [sacct_line(1)]
    sacct.json = bad_json
    rows = load_jobs()
    assert [r["job_id_raw"] for r in rows] == [1]
    assert not {"job_name", "comment", "admin_comment", "wckey"} & rows[0].keys()
    assert "not loaded for 1 of 1 jobs" in sacct.log.warning.call_args.args[0]


def test_json_is_retried_and_later_batches_are_not_read(sacct, monkeypatch):
    monkeypatch.setattr(load_bq, "JSON_BATCH_SIZE", 1)
    sacct.lines = [sacct_line(1), sacct_line(2)]
    sacct.json = RuntimeError("sacct failed")
    assert len(load_jobs()) == 2
    assert len(sacct.json_cmds) == load_bq.JSON_ATTEMPTS
    assert sacct.log.error.call_count == 1


def test_json_retry_recovers_and_a_failed_batch_keeps_earlier_text(sacct, monkeypatch):
    sleeps: list[int] = []
    monkeypatch.setattr(load_bq, "JSON_BATCH_SIZE", 1)
    monkeypatch.setattr(load_bq.time, "sleep", sleeps.append)
    sacct.lines = [sacct_line(1), sacct_line(2), sacct_line(3)]
    responses = iter(
        [RuntimeError("transient"), [json_job(1, "ok")]]
        + [RuntimeError("sacct failed")] * load_bq.JSON_ATTEMPTS
    )
    sacct.json = lambda _cmd: next(responses)
    rows = load_jobs()
    assert [r.get("job_name") for r in rows] == ["ok", None, None]
    assert [requested_ids(cmd) for cmd in sacct.json_cmds] == [
        ["1"],
        ["1"],
        *([["2"]] * load_bq.JSON_ATTEMPTS),
    ]
    assert sleeps == [load_bq.JSON_RETRY_DELAY] * load_bq.JSON_ATTEMPTS
    assert "not loaded for 2 of 3 jobs" in sacct.log.warning.call_args.args[0]


def test_row_with_unusable_job_id_is_not_requested(sacct):
    sacct.lines = [sacct_line(1), sacct_line(2, job_id_raw="", job_id="")]
    sacct.json = lambda cmd: [json_job(int(i), f"name{i}") for i in requested_ids(cmd)]
    rows = load_jobs()
    assert requested_ids(sacct.json_cmds[0]) == ["1"]
    assert [r.get("job_name") for r in rows] == ["name1", None]


def test_jobs_missing_from_json_are_counted_in_a_warning(sacct):
    sacct.lines = [sacct_line(1), sacct_line(2), sacct_line(3)]
    sacct.json = [json_job(1, "ok")]
    rows = load_jobs()
    assert [r.get("job_name") for r in rows] == ["ok", None, None]
    assert "not loaded for 2 of 3 jobs" in sacct.log.warning.call_args.args[0]


@pytest.mark.parametrize("reverse_json", [False, True])
def test_runs_of_one_job_get_their_own_text(sacct, reverse_json):
    sacct.lines = [
        sacct_line(5),
        sacct_line(5, job_db_uuid="2005", submit_time=RESUBMIT),
    ]
    sacct.json = [
        json_job(5, "n", comment="first run"),
        json_job(5, "n", comment="second run", submit=RESUBMIT),
    ]
    if reverse_json:
        sacct.json.reverse()
    assert [r["comment"] for r in load_jobs()] == ["first run", "second run"]
    assert requested_ids(sacct.json_cmds[0]) == ["5"]


def test_cached_run_does_not_give_its_text_to_a_new_run(sacct):
    with shelve.open(sacct.cache) as cache:
        cache["1005"] = datetime.now()
    sacct.lines = [sacct_line(5), sacct_line(5, job_db_uuid="2005", submit_time=RESUBMIT)]
    sacct.json = [
        json_job(5, "n", comment="second run", submit=RESUBMIT),
        json_job(5, "n", comment="first run"),
    ]
    assert [r["comment"] for r in load_jobs()] == ["second run"]


def test_ambiguous_records_are_left_without_text(sacct):
    sacct.lines = [sacct_line(5)]
    sacct.json = [json_job(5, "a"), json_job(5, "b")]
    rows = load_jobs()
    assert len(rows) == 1 and "job_name" not in rows[0]


def test_identical_duplicate_records_keep_their_text(sacct):
    sacct.lines = [sacct_line(5)]
    sacct.json = [json_job(5, "a"), json_job(5, "a")]
    assert [r["job_name"] for r in load_jobs()] == ["a"]


def test_submit_time_is_matched_in_the_local_time_zone(sacct, monkeypatch):
    try:
        with monkeypatch.context() as mp:
            mp.setenv("TZ", "EST+5")
            time.tzset()
            sacct.lines = [sacct_line(1, submit_time="2026-01-01T00:00:00")]
            job = json_job(1, "ok")
            job["time"]["submission"] = 1767243600  # 2026-01-01T05:00:00Z
            sacct.json = [job]
            assert [r["job_name"] for r in load_jobs()] == ["ok"]
    finally:
        time.tzset()


def test_sacct_time_format_does_not_follow_the_environment(sacct, monkeypatch):
    monkeypatch.setenv("SLURM_TIME_FORMAT", "relative")
    sacct.lines = [sacct_line(1)]
    sacct.json = [json_job(1, "ok")]
    assert len(load_jobs()) == 1
    assert sacct.env["SLURM_TIME_FORMAT"] == "%Y-%m-%dT%H:%M:%S%z"


def test_both_runs_in_the_repeated_dst_hour_get_their_own_text(sacct, local_tz_controller):
    first = datetime(2026, 11, 1, 8, 30, tzinfo=timezone.utc)  # 01:30 PDT
    second = datetime(2026, 11, 1, 9, 30, tzinfo=timezone.utc)  # 01:30 PST
    sacct.lines = [
        sacct_line(5, submit_time="2026-11-01T01:30:00-0700"),
        sacct_line(5, job_db_uuid="2005", submit_time="2026-11-01T01:30:00-0800"),
    ]
    jobs = [json_job(5, "n", comment="first run"), json_job(5, "n", comment="second run")]
    jobs[0]["time"]["submission"] = int(first.timestamp())
    jobs[1]["time"]["submission"] = int(second.timestamp())
    sacct.json = jobs
    rows = load_jobs()
    assert [r["comment"] for r in rows] == ["first run", "second run"]
    # BigQuery still gets the local time of the controller
    local = datetime(2026, 11, 1, 1, 30, tzinfo=timezone.utc)
    assert [r["submit_time"] for r in rows] == [local, local]


@pytest.mark.parametrize(
    "time_string",
    ["2026-01-01T00:00:00", "2026-01-01T00:00:00+0000", "2026-01-01T00:00:00-0800"],
)
def test_make_datetime_keeps_the_local_time(time_string):
    assert load_bq.make_datetime(time_string) == datetime(2026, 1, 1, tzinfo=timezone.utc)


def test_default_wckey_keeps_its_prefix(sacct):
    sacct.lines = [sacct_line(1), sacct_line(2)]
    sacct.json = [
        json_job(1, "a", wckey="team", wckey_flags=["ASSIGNED_DEFAULT"]),
        json_job(2, "b", wckey="team"),
    ]
    assert [r["wckey"] for r in load_jobs()] == ["*team", "team"]
