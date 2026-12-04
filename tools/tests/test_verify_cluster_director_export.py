# Copyright 2026 "Google LLC"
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

"""Unit tests for Cluster Director export verification in integration tests."""

import json
import os
import sys
from unittest import mock

import pytest

REPO_ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", ".."))
PY_INT_DIR = os.path.join(REPO_ROOT, "tools", "python-integration-tests")
if PY_INT_DIR not in sys.path:
    sys.path.insert(0, PY_INT_DIR)

import deployment  # noqa: E402
import verify_cluster_director_export as vcd  # noqa: E402


def _write_marker(depl_dir, payload):
    art_dir = os.path.join(depl_dir, ".ghpc", "artifacts")
    os.makedirs(art_dir, exist_ok=True)
    path = os.path.join(art_dir, "cluster-director-export.json")
    with open(path, "w", encoding="utf-8") as f:
        json.dump(payload, f)
    return path


def _valid_cluster_body(depl_name="e2e-abc123"):
    return {
        "name": "projects/my-proj/locations/us-central1/clusters/e2eabc123",
        "labels": {
            "imported_from_cluster_toolkit": "true",
            "ghpc_deployment": depl_name,
        },
        "orchestrator": {
            "computeEngine": {
                "existingInstances": {
                    "ctk-nodes": {
                        "project": "projects/my-proj",
                        "labels": {"ghpc_deployment": depl_name},
                    }
                }
            }
        },
    }


def test_cluster_url_uses_v1beta():
    assert (
        vcd.cluster_url("my-proj", "us-central1", "e2eabc123")
        == "https://hypercomputecluster.googleapis.com/v1beta/projects/my-proj/locations/us-central1/clusters/e2eabc123"
    )


def test_verify_exported_success_and_saves_state(tmp_path):
    depl_dir = tmp_path / "e2e-abc123"
    _write_marker(
        str(depl_dir),
        {
            "project_id": "my-proj",
            "region": "us-central1",
            "cluster_name": "e2eabc123",
            "deployment_name": "e2e-abc123",
        },
    )
    state_file = tmp_path / "nested" / "dir" / "state.json"

    with mock.patch.object(
        vcd, "get_cluster", return_value=(200, _valid_cluster_body("e2e-abc123"))
    ) as mock_get:
        state = vcd.verify_exported(
            str(depl_dir),
            expected_deployment_name="e2e-abc123",
            save_state_path=str(state_file),
            token="fake-token",
        )

    mock_get.assert_called_once_with("my-proj", "us-central1", "e2eabc123", "fake-token")
    assert state == {
        "project_id": "my-proj",
        "region": "us-central1",
        "cluster_name": "e2eabc123",
    }
    assert json.loads(state_file.read_text(encoding="utf-8")) == state


def test_get_access_token_handles_oserror():
    with mock.patch.object(vcd, "subprocess") as mock_sub:
        mock_sub.run.side_effect = FileNotFoundError("gcloud not found")
        with pytest.raises(RuntimeError, match="failed to execute"):
            vcd.get_access_token()
    assert mock_sub.run.call_count == 2


def test_verify_exported_missing_marker(tmp_path):
    with pytest.raises(AssertionError, match="marker not found"):
        vcd.verify_exported(str(tmp_path / "missing"), token="fake-token")


def test_verify_exported_missing_required_marker_field(tmp_path):
    depl_dir = tmp_path / "depl"
    _write_marker(str(depl_dir), {"project_id": "my-proj", "region": "us-central1"})
    with pytest.raises(AssertionError, match="cluster_name"):
        vcd.verify_exported(str(depl_dir), token="fake-token")


def test_verify_exported_non_200_fails(tmp_path):
    depl_dir = tmp_path / "depl"
    _write_marker(
        str(depl_dir),
        {"project_id": "my-proj", "region": "us-central1", "cluster_name": "c1"},
    )
    with mock.patch.object(vcd, "get_cluster", return_value=(404, {"error": "not found"})):
        with pytest.raises(AssertionError, match="Expected HTTP 200"):
            vcd.verify_exported(str(depl_dir), token="fake-token")


def test_verify_exported_missing_imported_label_fails(tmp_path):
    depl_dir = tmp_path / "depl"
    _write_marker(
        str(depl_dir),
        {"project_id": "my-proj", "region": "us-central1", "cluster_name": "c1"},
    )
    body = _valid_cluster_body("depl")
    del body["labels"]["imported_from_cluster_toolkit"]
    with mock.patch.object(vcd, "get_cluster", return_value=(200, body)):
        with pytest.raises(AssertionError, match="imported_from_cluster_toolkit"):
            vcd.verify_exported(str(depl_dir), expected_deployment_name="depl", token="fake-token")


def test_verify_exported_wrong_deployment_label_fails(tmp_path):
    depl_dir = tmp_path / "depl"
    _write_marker(
        str(depl_dir),
        {"project_id": "my-proj", "region": "us-central1", "cluster_name": "c1"},
    )
    with mock.patch.object(
        vcd, "get_cluster", return_value=(200, _valid_cluster_body("other-depl"))
    ):
        with pytest.raises(AssertionError, match="ghpc_deployment"):
            vcd.verify_exported(str(depl_dir), expected_deployment_name="depl", token="fake-token")


def test_verify_exported_empty_orchestrator_fails(tmp_path):
    depl_dir = tmp_path / "depl"
    _write_marker(
        str(depl_dir),
        {"project_id": "my-proj", "region": "us-central1", "cluster_name": "c1"},
    )
    body = _valid_cluster_body("depl")
    body["orchestrator"] = {}
    with mock.patch.object(vcd, "get_cluster", return_value=(200, body)):
        with pytest.raises(AssertionError, match="existingInstances"):
            vcd.verify_exported(str(depl_dir), expected_deployment_name="depl", token="fake-token")


def test_verify_deleted_success(tmp_path):
    depl_dir = tmp_path / "e2e-abc123"
    depl_dir.mkdir()
    with mock.patch.object(vcd, "get_cluster", return_value=(404, {"error": {"code": 404}})) as mock_get:
        vcd.verify_deleted(str(depl_dir), "my-proj", "us-central1", "e2eabc123", token="fake-token")
    mock_get.assert_called_once_with("my-proj", "us-central1", "e2eabc123", "fake-token")


def test_verify_deleted_marker_still_present_fails(tmp_path):
    depl_dir = tmp_path / "e2e-abc123"
    _write_marker(
        str(depl_dir),
        {"project_id": "my-proj", "region": "us-central1", "cluster_name": "e2eabc123"},
    )
    with pytest.raises(AssertionError, match="still exists"):
        vcd.verify_deleted(str(depl_dir), "my-proj", "us-central1", "e2eabc123", token="fake-token")


def test_verify_deleted_still_exists_remotely_fails(tmp_path):
    depl_dir = tmp_path / "e2e-abc123"
    depl_dir.mkdir()
    with mock.patch.object(vcd, "get_cluster", return_value=(200, _valid_cluster_body())):
        with pytest.raises(AssertionError, match="Expected HTTP 404"):
            vcd.verify_deleted(str(depl_dir), "my-proj", "us-central1", "e2eabc123", token="fake-token")


def test_cli_round_trip(tmp_path):
    depl_dir = tmp_path / "e2e-abc123"
    marker = _write_marker(
        str(depl_dir),
        {
            "project_id": "my-proj",
            "region": "us-central1",
            "cluster_name": "e2eabc123",
            "deployment_name": "e2e-abc123",
        },
    )
    state_file = tmp_path / "state.json"

    with mock.patch.object(vcd, "get_access_token", return_value="fake-token"), mock.patch.object(
        vcd, "get_cluster", return_value=(200, _valid_cluster_body("e2e-abc123"))
    ):
        rc = vcd.main(
            [
                "check-exported",
                "--deployment-dir",
                str(depl_dir),
                "--deployment-name",
                "e2e-abc123",
                "--save-state",
                str(state_file),
            ]
        )
    assert rc == 0

    os.remove(marker)
    with mock.patch.object(vcd, "get_access_token", return_value="fake-token"), mock.patch.object(
        vcd, "get_cluster", return_value=(404, {})
    ):
        rc = vcd.main(
            [
                "check-deleted",
                "--deployment-dir",
                str(depl_dir),
                "--state-file",
                str(state_file),
            ]
        )
    assert rc == 0


def test_deployment_verifies_cd_export_when_enabled(tmp_path):
    bp_path = tmp_path / "slurm-simple.yaml"
    bp_path.write_text(
        "blueprint_name: slurm-simple\n"
        "export_to_cluster_director: true\n"
        "vars:\n"
        "  zone: us-central1-a\n",
        encoding="utf-8",
    )

    depl = deployment.Deployment(str(bp_path))
    depl.workspace = str(tmp_path)
    depl.deployment_name = "abc123-slurm-simple"
    depl.parse_blueprint(str(bp_path))
    assert depl.export_to_cluster_director is True

    depl_dir = tmp_path / depl.deployment_name
    depl_dir.mkdir()
    tgz_path = tmp_path / f"{depl.deployment_name}.tgz"
    tgz_path.write_bytes(b"")

    expected_state = {
        "project_id": "my-proj",
        "region": "us-central1",
        "cluster_name": "cabc1234",
    }

    with mock.patch.object(depl, "create_deployment_directory"), mock.patch.object(
        deployment, "subprocess"
    ) as mock_sub, mock.patch.object(
        vcd, "verify_exported", return_value=expected_state
    ) as mock_exp, mock.patch.object(
        vcd, "verify_deleted"
    ) as mock_del:
        depl.deploy()
        mock_exp.assert_called_once_with(
            str(depl_dir), expected_deployment_name="abc123-slurm-simple"
        )
        depl.destroy()
        mock_del.assert_called_once_with(
            str(depl_dir),
            project_id="my-proj",
            region="us-central1",
            cluster_name="cabc1234",
        )
    assert mock_sub.run.call_count == 2
    assert not depl_dir.exists()
    assert not tgz_path.exists()


def test_deployment_skips_cd_export_when_disabled(tmp_path):
    bp_path = tmp_path / "plain.yaml"
    bp_path.write_text(
        "blueprint_name: plain\nvars:\n  zone: us-central1-a\n",
        encoding="utf-8",
    )

    depl = deployment.Deployment(str(bp_path))
    depl.workspace = str(tmp_path)
    depl.deployment_name = "abc123-plain"
    depl.parse_blueprint(str(bp_path))
    assert depl.export_to_cluster_director is False

    depl_dir = tmp_path / depl.deployment_name
    depl_dir.mkdir()
    (tmp_path / f"{depl.deployment_name}.tgz").write_bytes(b"")

    with mock.patch.object(depl, "create_deployment_directory"), mock.patch.object(
        deployment, "subprocess"
    ) as mock_sub, mock.patch.object(
        vcd, "verify_exported"
    ) as mock_exp, mock.patch.object(
        vcd, "verify_deleted"
    ) as mock_del:
        depl.deploy()
        depl.destroy()
        mock_exp.assert_not_called()
        mock_del.assert_not_called()
    assert mock_sub.run.call_count == 2
