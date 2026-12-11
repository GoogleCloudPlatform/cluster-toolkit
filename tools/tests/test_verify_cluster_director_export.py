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

import http.client
import io
import json
import os
import subprocess
import sys
import tempfile
import unittest
import urllib.error
from unittest import mock
import yaml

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


class _FakeResponse:
    def __init__(self, status, body_bytes):
        self.status = status
        self._body = body_bytes
        self.closed = False
        self.read_limits = []

    def read(self, amt=-1):
        self.read_limits.append(amt)
        return self._body if amt < 0 else self._body[:amt]

    def __enter__(self):
        return self

    def __exit__(self, exc_type, exc, tb):
        self.closed = True
        return False


class VerifyClusterDirectorExportTest(unittest.TestCase):
    def test_cluster_url_uses_v1beta(self):
        self.assertEqual(
            vcd.cluster_url("my-proj", "us-central1", "e2eabc123"),
            "https://hypercomputecluster.googleapis.com/v1beta/projects/my-proj/locations/us-central1/clusters/e2eabc123",
        )

    def test_verify_exported_success_and_saves_state(self):
        with tempfile.TemporaryDirectory() as tmp:
            depl_dir = os.path.join(tmp, "e2e-abc123")
            _write_marker(
                depl_dir,
                {
                    "project_id": "my-proj",
                    "region": "us-central1",
                    "cluster_name": "e2eabc123",
                    "deployment_name": "e2e-abc123",
                },
            )
            state_file = os.path.join(tmp, "nested", "dir", "state.json")

            with mock.patch.object(
                vcd, "get_cluster", return_value=(200, _valid_cluster_body("e2e-abc123"))
            ) as mock_get:
                state = vcd.verify_exported(
                    depl_dir,
                    expected_deployment_name="e2e-abc123",
                    save_state_path=state_file,
                    token="fake-token",
                )

            mock_get.assert_called_once_with("my-proj", "us-central1", "e2eabc123", "fake-token")
            expected = {
                "project_id": "my-proj",
                "region": "us-central1",
                "cluster_name": "e2eabc123",
            }
            self.assertEqual(state, expected)
            with open(state_file, "r", encoding="utf-8") as f:
                self.assertEqual(json.load(f), expected)

    def test_get_access_token_handles_oserror_timeout_and_multiline(self):
        with mock.patch.object(vcd.subprocess, "run") as mock_run:
            mock_run.side_effect = FileNotFoundError("gcloud not found")
            with self.assertRaisesRegex(RuntimeError, "failed to execute"):
                vcd.get_access_token()
            self.assertEqual(mock_run.call_count, 2)
            for call in mock_run.call_args_list:
                self.assertEqual(call.kwargs.get("timeout"), vcd.TOKEN_TIMEOUT_SECONDS)

        with mock.patch.object(vcd.subprocess, "run") as mock_run:
            mock_run.side_effect = [
                subprocess.TimeoutExpired(cmd=["gcloud"], timeout=30),
                mock.Mock(returncode=0, stdout="tok-line1\ntok-line2\n", stderr=""),
            ]
            with self.assertRaisesRegex(RuntimeError, "multiline token"):
                vcd.get_access_token()
            self.assertEqual(mock_run.call_count, 2)

    def test_get_cluster_retries_transient_http_and_closes_http_error(self):
        err_503 = urllib.error.HTTPError(
            url="https://example.test",
            code=503,
            msg="Service Unavailable",
            hdrs=None,
            fp=io.BytesIO(b'{"error":{"code":503,"status":"UNAVAILABLE"}}'),
        )
        ok_resp = _FakeResponse(200, json.dumps(_valid_cluster_body()).encode("utf-8"))

        with mock.patch.object(vcd.urllib.request, "urlopen", side_effect=[err_503, ok_resp]) as mock_open, mock.patch.object(
            vcd.time, "sleep"
        ) as mock_sleep:
            status, body = vcd.get_cluster("my-proj", "us-central1", "e2eabc123", "tok")

        self.assertEqual(status, 200)
        self.assertIsInstance(body, dict)
        self.assertEqual(mock_open.call_count, 2)
        mock_sleep.assert_called_once()
        self.assertTrue(err_503.fp.closed)
        self.assertTrue(ok_resp.closed)
        self.assertEqual(ok_resp.read_limits, [vcd.MAX_RESPONSE_BYTES])

    def test_get_cluster_retries_network_and_read_errors(self):
        class _BrokenReadResp(_FakeResponse):
            def read(self, amt=-1):
                raise http.client.IncompleteRead(b"partial")

        ok_resp = _FakeResponse(404, b'{"error":{"code":404,"status":"NOT_FOUND"}}')
        with mock.patch.object(
            vcd.urllib.request,
            "urlopen",
            side_effect=[urllib.error.URLError("reset"), _BrokenReadResp(200, b""), ok_resp],
        ) as mock_open, mock.patch.object(vcd.time, "sleep") as mock_sleep:
            status, body = vcd.get_cluster("my-proj", "us-central1", "e2eabc123", "tok")

        self.assertEqual(status, 404)
        self.assertEqual(body["error"]["status"], "NOT_FOUND")
        self.assertEqual(mock_open.call_count, 3)
        self.assertEqual(mock_sleep.call_count, 2)

    def test_get_cluster_rejects_newline_in_token(self):
        with self.assertRaisesRegex(ValueError, "newline"):
            vcd.get_cluster("my-proj", "us-central1", "c1", "bad\ntoken")

    def test_verify_exported_missing_marker(self):
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertRaisesRegex(AssertionError, "marker not found"):
                vcd.verify_exported(os.path.join(tmp, "missing"), token="fake-token")

    def test_verify_exported_missing_required_marker_field(self):
        with tempfile.TemporaryDirectory() as tmp:
            depl_dir = os.path.join(tmp, "depl")
            _write_marker(depl_dir, {"project_id": "my-proj", "region": "us-central1"})
            with self.assertRaisesRegex(AssertionError, "cluster_name"):
                vcd.verify_exported(depl_dir, token="fake-token")

    def test_verify_exported_non_200_fails(self):
        with tempfile.TemporaryDirectory() as tmp:
            depl_dir = os.path.join(tmp, "depl")
            _write_marker(
                depl_dir,
                {"project_id": "my-proj", "region": "us-central1", "cluster_name": "c1"},
            )
            with mock.patch.object(vcd, "get_cluster", return_value=(404, {"error": "not found"})):
                with self.assertRaisesRegex(AssertionError, "Expected HTTP 200"):
                    vcd.verify_exported(depl_dir, token="fake-token")

    def test_verify_exported_rejects_non_dict_nested_fields(self):
        with tempfile.TemporaryDirectory() as tmp:
            depl_dir = os.path.join(tmp, "depl")
            _write_marker(
                depl_dir,
                {"project_id": "my-proj", "region": "us-central1", "cluster_name": "c1"},
            )
            for bad_field, bad_body in (
                ("labels", {"labels": ["not-a-dict"]}),
                (
                    "orchestrator",
                    {
                        "labels": {
                            "imported_from_cluster_toolkit": "true",
                            "ghpc_deployment": "depl",
                        },
                        "orchestrator": "bad",
                    },
                ),
                (
                    "computeEngine",
                    {
                        "labels": {
                            "imported_from_cluster_toolkit": "true",
                            "ghpc_deployment": "depl",
                        },
                        "orchestrator": {"computeEngine": []},
                    },
                ),
                (
                    "existingInstances",
                    {
                        "labels": {
                            "imported_from_cluster_toolkit": "true",
                            "ghpc_deployment": "depl",
                        },
                        "orchestrator": {"computeEngine": {"existingInstances": "bad"}},
                    },
                ),
            ):
                with self.subTest(bad_field=bad_field):
                    with mock.patch.object(vcd, "get_cluster", return_value=(200, bad_body)):
                        with self.assertRaisesRegex(AssertionError, bad_field):
                            vcd.verify_exported(
                                depl_dir, expected_deployment_name="depl", token="fake-token"
                            )

    def test_verify_exported_missing_imported_label_fails(self):
        with tempfile.TemporaryDirectory() as tmp:
            depl_dir = os.path.join(tmp, "depl")
            _write_marker(
                depl_dir,
                {"project_id": "my-proj", "region": "us-central1", "cluster_name": "c1"},
            )
            body = _valid_cluster_body("depl")
            del body["labels"]["imported_from_cluster_toolkit"]
            with mock.patch.object(vcd, "get_cluster", return_value=(200, body)):
                with self.assertRaisesRegex(AssertionError, "imported_from_cluster_toolkit"):
                    vcd.verify_exported(depl_dir, expected_deployment_name="depl", token="fake-token")

    def test_verify_exported_wrong_deployment_label_fails(self):
        with tempfile.TemporaryDirectory() as tmp:
            depl_dir = os.path.join(tmp, "depl")
            _write_marker(
                depl_dir,
                {"project_id": "my-proj", "region": "us-central1", "cluster_name": "c1"},
            )
            with mock.patch.object(
                vcd, "get_cluster", return_value=(200, _valid_cluster_body("other-depl"))
            ):
                with self.assertRaisesRegex(AssertionError, "ghpc_deployment"):
                    vcd.verify_exported(depl_dir, expected_deployment_name="depl", token="fake-token")

    def test_verify_exported_empty_orchestrator_fails(self):
        with tempfile.TemporaryDirectory() as tmp:
            depl_dir = os.path.join(tmp, "depl")
            _write_marker(
                depl_dir,
                {"project_id": "my-proj", "region": "us-central1", "cluster_name": "c1"},
            )
            body = _valid_cluster_body("depl")
            body["orchestrator"] = {}
            with mock.patch.object(vcd, "get_cluster", return_value=(200, body)):
                with self.assertRaisesRegex(AssertionError, "existingInstances"):
                    vcd.verify_exported(depl_dir, expected_deployment_name="depl", token="fake-token")

    def test_verify_deleted_success_and_status_check(self):
        with tempfile.TemporaryDirectory() as tmp:
            depl_dir = os.path.join(tmp, "e2e-abc123")
            os.makedirs(depl_dir)
            with mock.patch.object(
                vcd, "get_cluster", return_value=(404, {"error": {"code": 404, "status": "NOT_FOUND"}})
            ) as mock_get:
                vcd.verify_deleted(depl_dir, "my-proj", "us-central1", "e2eabc123", token="fake-token")
            mock_get.assert_called_once_with("my-proj", "us-central1", "e2eabc123", "fake-token")

            for bad_body in (
                {"error": {"code": 404, "status": "UNIMPLEMENTED"}},
                {},
                {"error": {"code": 404}},
                "<html>404 Not Found</html>",
            ):
                with self.subTest(bad_body=bad_body):
                    with mock.patch.object(vcd, "get_cluster", return_value=(404, bad_body)):
                        with self.assertRaisesRegex(AssertionError, "NOT_FOUND"):
                            vcd.verify_deleted(
                                depl_dir, "my-proj", "us-central1", "e2eabc123", token="fake-token"
                            )

    def test_verify_deleted_marker_still_present_fails(self):
        with tempfile.TemporaryDirectory() as tmp:
            depl_dir = os.path.join(tmp, "e2e-abc123")
            _write_marker(
                depl_dir,
                {"project_id": "my-proj", "region": "us-central1", "cluster_name": "e2eabc123"},
            )
            with self.assertRaisesRegex(AssertionError, "still exists"):
                vcd.verify_deleted(depl_dir, "my-proj", "us-central1", "e2eabc123", token="fake-token")

    def test_verify_deleted_still_exists_remotely_fails(self):
        with tempfile.TemporaryDirectory() as tmp:
            depl_dir = os.path.join(tmp, "e2e-abc123")
            os.makedirs(depl_dir)
            with mock.patch.object(vcd, "get_cluster", return_value=(200, _valid_cluster_body())):
                with self.assertRaisesRegex(AssertionError, "Expected HTTP 404"):
                    vcd.verify_deleted(depl_dir, "my-proj", "us-central1", "e2eabc123", token="fake-token")

    def test_cli_round_trip_and_invalid_state_exits_1(self):
        with tempfile.TemporaryDirectory() as tmp:
            depl_dir = os.path.join(tmp, "e2e-abc123")
            marker = _write_marker(
                depl_dir,
                {
                    "project_id": "my-proj",
                    "region": "us-central1",
                    "cluster_name": "e2eabc123",
                    "deployment_name": "e2e-abc123",
                },
            )
            state_file = os.path.join(tmp, "state.json")

            with mock.patch.object(vcd, "get_access_token", return_value="fake-token"), mock.patch.object(
                vcd, "get_cluster", return_value=(200, _valid_cluster_body("e2e-abc123"))
            ):
                rc = vcd.main(
                    [
                        "check-exported",
                        "--deployment-dir",
                        depl_dir,
                        "--deployment-name",
                        "e2e-abc123",
                        "--save-state",
                        state_file,
                    ]
                )
            self.assertEqual(rc, 0)

            os.remove(marker)
            with mock.patch.object(vcd, "get_access_token", return_value="fake-token"), mock.patch.object(
                vcd, "get_cluster", return_value=(404, {"error": {"code": 404, "status": "NOT_FOUND"}})
            ):
                rc = vcd.main(
                    [
                        "check-deleted",
                        "--deployment-dir",
                        depl_dir,
                        "--state-file",
                        state_file,
                    ]
                )
            self.assertEqual(rc, 0)

            bad_state = os.path.join(tmp, "bad-state.json")
            with open(bad_state, "w", encoding="utf-8") as f:
                json.dump({"project_id": "my-proj"}, f)
            rc = vcd.main(["check-deleted", "--deployment-dir", depl_dir, "--state-file", bad_state])
            self.assertEqual(rc, 1)

    def test_verify_exported_min_networks(self):
        with tempfile.TemporaryDirectory() as tmp:
            depl_dir = os.path.join(tmp, "jbvm-abc123")
            _write_marker(
                depl_dir,
                {
                    "project_id": "my-proj",
                    "region": "us-central1",
                    "cluster_name": "jbvmabc123",
                    "deployment_name": "jbvm-abc123",
                },
            )
            body = _valid_cluster_body("jbvm-abc123")
            body["networkResources"] = {
                f"net-{i}": {
                    "config": {
                        "existingNetwork": {
                            "network": f"projects/my-proj/global/networks/vpc-{i // 8}",
                            "subnetwork": f"projects/my-proj/regions/us-central1/subnetworks/sub-{i}",
                        }
                    }
                }
                for i in range(10)
            }
            with mock.patch.object(vcd, "get_cluster", return_value=(200, body)):
                vcd.verify_exported(
                    depl_dir,
                    expected_deployment_name="jbvm-abc123",
                    token="fake-token",
                    min_networks=10,
                )
                with self.assertRaisesRegex(AssertionError, "at least 11 exported network"):
                    vcd.verify_exported(
                        depl_dir,
                        expected_deployment_name="jbvm-abc123",
                        token="fake-token",
                        min_networks=11,
                    )
                with self.assertRaisesRegex(ValueError, "min_networks must be >= 0"):
                    vcd.verify_exported(
                        depl_dir,
                        expected_deployment_name="jbvm-abc123",
                        token="fake-token",
                        min_networks=-1,
                    )

            bad_body = _valid_cluster_body("jbvm-abc123")
            bad_body["networkResources"] = {
                "net-0": {"config": {"existingNetwork": {"network": "projects/p/global/networks/n"}}}
            }
            with mock.patch.object(vcd, "get_cluster", return_value=(200, bad_body)):
                with self.assertRaisesRegex(AssertionError, "existingNetwork.network and subnetwork"):
                    vcd.verify_exported(
                        depl_dir,
                        expected_deployment_name="jbvm-abc123",
                        token="fake-token",
                        min_networks=1,
                    )

    def test_verify_exported_expected_storage_types(self):
        with tempfile.TemporaryDirectory() as tmp:
            depl_dir = os.path.join(tmp, "storage-abc123")
            _write_marker(
                depl_dir,
                {
                    "project_id": "my-proj",
                    "region": "us-central1",
                    "cluster_name": "storabc123",
                    "deployment_name": "storage-abc123",
                },
            )
            body = _valid_cluster_body("storage-abc123")
            body["storageResources"] = {
                "ctk-lustre-0": {
                    "config": {
                        "existingLustre": {
                            "lustre": "projects/my-proj/locations/us-central1-a/instances/l0"
                        }
                    }
                },
                "ctk-filestore-0": {
                    "config": {
                        "existingFilestore": {
                            "filestore": "projects/my-proj/locations/us-central1-a/instances/f0"
                        }
                    }
                },
                "ctk-bucket-0": {
                    "config": {
                        "existingBucket": {
                            "bucket": "my-cluster-bucket"
                        }
                    }
                },
            }
            with mock.patch.object(vcd, "get_cluster", return_value=(200, body)):
                vcd.verify_exported(
                    depl_dir,
                    expected_deployment_name="storage-abc123",
                    token="fake-token",
                    expected_storage_types=["lustre", "filestore", "bucket"],
                )
                with self.assertRaisesRegex(ValueError, "Unsupported expected storage type"):
                    vcd.verify_exported(
                        depl_dir,
                        expected_deployment_name="storage-abc123",
                        token="fake-token",
                        expected_storage_types=["netapp"],
                    )

            lustre_only = _valid_cluster_body("storage-abc123")
            lustre_only["storageResources"] = {
                "ctk-lustre-0": {
                    "config": {
                        "existingLustre": {
                            "lustre": "projects/my-proj/locations/us-central1-a/instances/l0"
                        }
                    }
                }
            }
            with mock.patch.object(vcd, "get_cluster", return_value=(200, lustre_only)):
                with self.assertRaisesRegex(AssertionError, r"\['filestore'\]"):
                    vcd.verify_exported(
                        depl_dir,
                        expected_deployment_name="storage-abc123",
                        token="fake-token",
                        expected_storage_types=["lustre", "filestore"],
                    )

            empty_val = _valid_cluster_body("storage-abc123")
            empty_val["storageResources"] = {
                "ctk-bucket-0": {"config": {"existingBucket": {"bucket": "   "}}}
            }
            with mock.patch.object(vcd, "get_cluster", return_value=(200, empty_val)):
                with self.assertRaisesRegex(AssertionError, r"\['bucket'\]"):
                    vcd.verify_exported(
                        depl_dir,
                        expected_deployment_name="storage-abc123",
                        token="fake-token",
                        expected_storage_types=["bucket"],
                    )

    def test_cli_network_and_storage_flags(self):
        with tempfile.TemporaryDirectory() as tmp:
            depl_dir = os.path.join(tmp, "lustre-abc123")
            _write_marker(
                depl_dir,
                {
                    "project_id": "my-proj",
                    "region": "us-central1",
                    "cluster_name": "lustabc123",
                    "deployment_name": "lustre-abc123",
                },
            )
            body = _valid_cluster_body("lustre-abc123")
            body["networkResources"] = {
                "net-0": {
                    "config": {
                        "existingNetwork": {
                            "network": "projects/my-proj/global/networks/n0",
                            "subnetwork": "projects/my-proj/regions/us-central1/subnetworks/s0",
                        }
                    }
                }
            }
            body["storageResources"] = {
                "lustre-0": {
                    "config": {
                        "existingLustre": {
                            "lustre": "projects/my-proj/locations/us-central1-a/instances/l0"
                        }
                    }
                }
            }
            with mock.patch.object(vcd, "get_access_token", return_value="fake-token"), mock.patch.object(
                vcd, "get_cluster", return_value=(200, body)
            ):
                rc = vcd.main(
                    [
                        "check-exported",
                        "--deployment-dir",
                        depl_dir,
                        "--deployment-name",
                        "lustre-abc123",
                        "--min-networks",
                        "1",
                        "--expect-storage-type=lustre",
                    ]
                )
                self.assertEqual(rc, 0)

                rc_fail = vcd.main(
                    [
                        "check-exported",
                        "--deployment-dir",
                        depl_dir,
                        "--deployment-name",
                        "lustre-abc123",
                        "--min-networks",
                        "1",
                        "--expect-storage-type=filestore",
                    ]
                )
                self.assertEqual(rc_fail, 1)

                # Regression checks: main() must actually forward --min-networks and every
                # repeated --expect-storage-type flag (not only the first).
                rc_min_net_fail = vcd.main(
                    [
                        "check-exported",
                        "--deployment-dir",
                        depl_dir,
                        "--deployment-name",
                        "lustre-abc123",
                        "--min-networks",
                        "2",
                    ]
                )
                self.assertEqual(rc_min_net_fail, 1)

                rc_second_storage_fail = vcd.main(
                    [
                        "check-exported",
                        "--deployment-dir",
                        depl_dir,
                        "--deployment-name",
                        "lustre-abc123",
                        "--min-networks",
                        "1",
                        "--expect-storage-type=lustre",
                        "--expect-storage-type=filestore",
                    ]
                )
                self.assertEqual(rc_second_storage_fail, 1)

            body_two_storage = _valid_cluster_body("lustre-abc123")
            body_two_storage["networkResources"] = body["networkResources"]
            body_two_storage["storageResources"] = {
                **body["storageResources"],
                "filestore-0": {
                    "config": {
                        "existingFilestore": {
                            "filestore": "projects/my-proj/locations/us-central1-a/instances/f0"
                        }
                    }
                },
            }
            with mock.patch.object(vcd, "get_access_token", return_value="fake-token"), mock.patch.object(
                vcd, "get_cluster", return_value=(200, body_two_storage)
            ):
                rc_two_storage_ok = vcd.main(
                    [
                        "check-exported",
                        "--deployment-dir",
                        depl_dir,
                        "--deployment-name",
                        "lustre-abc123",
                        "--min-networks",
                        "1",
                        "--expect-storage-type=lustre",
                        "--expect-storage-type=filestore",
                    ]
                )
                self.assertEqual(rc_two_storage_ok, 0)


class DeploymentClusterDirectorTest(unittest.TestCase):
    def test_deployment_verifies_cd_export_when_enabled(self):
        with tempfile.TemporaryDirectory() as tmp:
            bp_path = os.path.join(tmp, "slurm-simple.yaml")
            with open(bp_path, "w", encoding="utf-8") as f:
                f.write(
                    "blueprint_name: slurm-simple\n"
                    "export_to_cluster_director: true\n"
                    "vars:\n"
                    "  zone: us-central1-a\n"
                )

            depl = deployment.Deployment(bp_path)
            depl.workspace = tmp
            depl.deployment_name = "abc123-slurm-simple"
            depl.parse_blueprint(bp_path)
            self.assertTrue(depl.export_to_cluster_director)

            depl_dir = os.path.join(tmp, depl.deployment_name)
            os.makedirs(depl_dir)
            tgz_path = os.path.join(tmp, f"{depl.deployment_name}.tgz")
            with open(tgz_path, "wb") as f:
                f.write(b"")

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
                deploy_cmd = mock_sub.run.call_args_list[0].args[0]
                self.assertNotIn("--export-to-cluster-director=false", deploy_cmd)
                mock_exp.assert_called_once_with(
                    depl_dir, expected_deployment_name="abc123-slurm-simple"
                )
                depl.destroy()
                mock_del.assert_called_once_with(
                    depl_dir,
                    project_id="my-proj",
                    region="us-central1",
                    cluster_name="cabc1234",
                )
            self.assertEqual(mock_sub.run.call_count, 2)
            self.assertFalse(os.path.exists(depl_dir))
            self.assertFalse(os.path.exists(tgz_path))

    def test_deployment_skips_cd_export_when_disabled(self):
        with tempfile.TemporaryDirectory() as tmp:
            bp_path = os.path.join(tmp, "plain.yaml")
            with open(bp_path, "w", encoding="utf-8") as f:
                f.write("blueprint_name: plain\nvars:\n  zone: us-central1-a\n")

            depl = deployment.Deployment(bp_path)
            depl.workspace = tmp
            depl.deployment_name = "abc123-plain"
            depl.parse_blueprint(bp_path)
            self.assertFalse(depl.export_to_cluster_director)

            depl_dir = os.path.join(tmp, depl.deployment_name)
            os.makedirs(depl_dir)
            with open(os.path.join(tmp, f"{depl.deployment_name}.tgz"), "wb") as f:
                f.write(b"")

            with mock.patch.object(depl, "create_deployment_directory"), mock.patch.object(
                deployment, "subprocess"
            ) as mock_sub, mock.patch.object(
                vcd, "verify_exported"
            ) as mock_exp, mock.patch.object(
                vcd, "verify_deleted"
            ) as mock_del:
                depl.deploy()
                deploy_cmd = mock_sub.run.call_args_list[0].args[0]
                self.assertIn("--export-to-cluster-director=false", deploy_cmd)
                depl.destroy()
                mock_exp.assert_not_called()
                mock_del.assert_not_called()
            self.assertEqual(mock_sub.run.call_count, 2)

    def test_destroy_returns_early_when_uninitialized(self):
        depl = deployment.Deployment("unused.yaml")
        with mock.patch.object(deployment, "subprocess") as mock_sub:
            depl.destroy()
        mock_sub.run.assert_not_called()

    def test_destroy_reads_pre_destroy_marker_and_preserves_dir_on_verify_failure(self):
        with tempfile.TemporaryDirectory() as tmp:
            bp_path = os.path.join(tmp, "slurm-simple.yaml")
            with open(bp_path, "w", encoding="utf-8") as f:
                f.write(
                    "blueprint_name: slurm-simple\n"
                    "export_to_cluster_director: true\n"
                    "vars:\n"
                    "  zone: us-central1-a\n"
                )

            depl = deployment.Deployment(bp_path)
            depl.workspace = tmp
            depl.deployment_name = "abc123-slurm-simple"
            depl.parse_blueprint(bp_path)

            depl_dir = os.path.join(tmp, depl.deployment_name)
            marker = _write_marker(
                depl_dir,
                {
                    "project_id": "my-proj",
                    "region": "us-central1",
                    "cluster_name": "cabc1234",
                },
            )
            tgz_path = os.path.join(tmp, f"{depl.deployment_name}.tgz")
            with open(tgz_path, "wb") as f:
                f.write(b"")

            # Simulate verify_exported() having failed after deploy() so _cd_export_state is None.
            with mock.patch.object(deployment, "subprocess") as mock_sub, mock.patch.object(
                vcd, "verify_deleted", side_effect=AssertionError("still exists")
            ) as mock_del:
                with self.assertRaisesRegex(AssertionError, "still exists"):
                    depl.destroy()

            mock_sub.run.assert_called_once()
            mock_del.assert_called_once_with(
                depl_dir,
                project_id="my-proj",
                region="us-central1",
                cluster_name="cabc1234",
            )
            # Preservation for rescue_gcluster_failure.yml: marker, deployment dir, and tgz remain.
            self.assertTrue(os.path.isfile(marker))
            self.assertTrue(os.path.isdir(depl_dir))
            self.assertTrue(os.path.isfile(tgz_path))

    def test_deploy_skips_create_directory_when_disabled(self):
        with tempfile.TemporaryDirectory() as tmp:
            bp_path = os.path.join(tmp, "slurm-reconfig-after.yaml")
            with open(bp_path, "w", encoding="utf-8") as f:
                f.write(
                    "blueprint_name: slurm-reconfig\n"
                    "export_to_cluster_director: true\n"
                    "vars:\n"
                    "  zone: us-central1-a\n"
                )
            depl = deployment.Deployment(bp_path)
            depl.workspace = tmp
            depl.deployment_name = "abc123-slurm-reconfig"
            depl.parse_blueprint(bp_path)
            expected_state = {
                "project_id": "my-proj",
                "region": "us-central1",
                "cluster_name": "cabc1234",
            }
            with mock.patch.object(depl, "create_deployment_directory") as mock_create, mock.patch.object(
                deployment, "subprocess"
            ) as mock_sub, mock.patch.object(
                vcd, "verify_exported", return_value=expected_state
            ):
                depl.deploy(create_directory=False)
            mock_create.assert_not_called()
            mock_sub.run.assert_called_once()
            self.assertEqual(depl._cd_export_state, expected_state)


class DailyTestClusterDirectorConfigTest(unittest.TestCase):
    def test_reconfig_blueprints_enable_cd_export(self):
        bp_dir = os.path.join(REPO_ROOT, "tools", "python-integration-tests", "blueprints")
        with open(os.path.join(bp_dir, "slurm-reconfig-before.yaml"), encoding="utf-8") as f:
            before = yaml.safe_load(f)
        with open(os.path.join(bp_dir, "slurm-reconfig-after.yaml"), encoding="utf-8") as f:
            after = yaml.safe_load(f)
        self.assertIs(before.get("export_to_cluster_director"), True)
        self.assertIs(after.get("export_to_cluster_director"), True)
        self.assertEqual(before.get("blueprint_name"), after.get("blueprint_name"))

    def test_ansible_daily_test_cd_configs_are_valid(self):
        tests_dir = os.path.join(REPO_ROOT, "tools", "cloud-build", "daily-tests", "tests")
        expected = {
            "pfs-managed-lustre-slurm.yml": ("explicit", 1, ["lustre"]),
            "slurm-storage.yml": ("explicit", 1, ["bucket"]),
            "pfs-managed-lustre-vm.yml": ("implicit", 1, ["lustre"]),
            "ml-a3-ultragpu-onspot-jbvms.yml": ("explicit", 10, ["filestore"]),
        }
        for filename, (mode, min_nets, storage_types) in expected.items():
            with self.subTest(filename=filename):
                with open(os.path.join(tests_dir, filename), encoding="utf-8") as f:
                    cfg = yaml.safe_load(f)
                self.assertEqual(cfg.get("cluster_director_export_mode"), mode)
                self.assertEqual(cfg.get("cluster_director_min_networks"), min_nets)
                self.assertEqual(cfg.get("cluster_director_expected_storage_types"), storage_types)
                for stype in storage_types:
                    self.assertIn(stype, vcd.STORAGE_TYPE_FIELDS)


if __name__ == "__main__":
    unittest.main()
