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

"""Verifies Cluster Director export lifecycle in integration tests."""

import argparse
import json
import os
import subprocess
import sys
import urllib.error
import urllib.parse
import urllib.request
from typing import Any, Dict, Optional, Tuple

CLUSTER_DIRECTOR_API_BASE = "https://hypercomputecluster.googleapis.com/v1alpha"
MARKER_REL_PATH = os.path.join(".ghpc", "artifacts", "cluster-director-export.json")
IMPORTED_LABEL_KEY = "imported_from_cluster_toolkit"
DEPLOYMENT_LABEL_KEY = "ghpc_deployment"
REQUEST_TIMEOUT_SECONDS = 30


def get_access_token() -> str:
    """Returns an OAuth2 access token from ADC, falling back to gcloud auth."""
    commands = [
        ["gcloud", "auth", "application-default", "print-access-token"],
        ["gcloud", "auth", "print-access-token"],
    ]
    errors = []
    for cmd in commands:
        try:
            res = subprocess.run(cmd, capture_output=True, text=True, check=False)
        except OSError as err:
            errors.append(f"{' '.join(cmd)} failed to execute: {err}")
            continue
        token = res.stdout.strip()
        if res.returncode == 0 and token:
            return token
        errors.append(f"{' '.join(cmd)} (rc={res.returncode}): {res.stderr.strip()}")
    raise RuntimeError("Failed to obtain GCP access token:\n  " + "\n  ".join(errors))


def marker_path(deployment_dir: str) -> str:
    """Returns the expected Cluster Director export marker path."""
    return os.path.join(deployment_dir, MARKER_REL_PATH)


def read_marker(deployment_dir: str) -> Dict[str, Any]:
    """Reads and validates the Cluster Director export marker file."""
    path = marker_path(deployment_dir)
    if not os.path.isfile(path):
        raise AssertionError(f"Expected Cluster Director export marker not found: {path}")
    with open(path, "r", encoding="utf-8") as f:
        data = json.load(f)
    if not isinstance(data, dict):
        raise AssertionError(f"Cluster Director export marker is not a JSON object: {path}")
    for key in ("project_id", "region", "cluster_name"):
        val = data.get(key)
        if not isinstance(val, str) or not val.strip():
            raise AssertionError(
                f"Cluster Director export marker {path} missing required field {key!r}: {data}"
            )
    return data


def cluster_url(project_id: str, region: str, cluster_name: str) -> str:
    """Builds the Cluster Director v1alpha GET cluster URL."""
    return (
        f"{CLUSTER_DIRECTOR_API_BASE}/projects/{urllib.parse.quote(project_id, safe='')}"
        f"/locations/{urllib.parse.quote(region, safe='')}"
        f"/clusters/{urllib.parse.quote(cluster_name, safe='')}"
    )


def get_cluster(
    project_id: str, region: str, cluster_name: str, token: str
) -> Tuple[int, Any]:
    """Fetches a Cluster Director cluster record and returns (http_status, parsed_body)."""
    url = cluster_url(project_id, region, cluster_name)
    req = urllib.request.Request(
        url,
        headers={
            "Authorization": f"Bearer {token}",
            "x-goog-user-project": project_id,
            "Accept": "application/json",
        },
        method="GET",
    )
    try:
        with urllib.request.urlopen(req, timeout=REQUEST_TIMEOUT_SECONDS) as resp:
            raw = resp.read().decode("utf-8", errors="replace")
            try:
                return resp.status, json.loads(raw) if raw else {}
            except json.JSONDecodeError:
                return resp.status, raw
    except urllib.error.HTTPError as err:
        raw = err.read().decode("utf-8", errors="replace")
        try:
            body: Any = json.loads(raw) if raw else {}
        except json.JSONDecodeError:
            body = raw
        return err.code, body


def verify_exported(
    deployment_dir: str,
    expected_deployment_name: Optional[str] = None,
    save_state_path: Optional[str] = None,
    token: Optional[str] = None,
) -> Dict[str, str]:
    """Asserts the export marker exists and Cluster Director returns the exported cluster."""
    marker = read_marker(deployment_dir)
    project_id = marker["project_id"]
    region = marker["region"]
    cluster_name = marker["cluster_name"]
    marker_depl_name = marker.get("deployment_name")

    if expected_deployment_name and marker_depl_name and marker_depl_name != expected_deployment_name:
        raise AssertionError(
            f"Marker deployment_name {marker_depl_name!r} != expected {expected_deployment_name!r}"
        )

    access_token = token if token is not None else get_access_token()
    status, body = get_cluster(project_id, region, cluster_name, access_token)
    if status != 200:
        raise AssertionError(
            f"Expected HTTP 200 from Cluster Director for cluster {cluster_name!r} "
            f"(project={project_id!r}, region={region!r}), got HTTP {status}: {body}"
        )
    if not isinstance(body, dict):
        raise AssertionError(f"Expected JSON object from Cluster Director, got: {body!r}")

    labels = body.get("labels") or {}
    if labels.get(IMPORTED_LABEL_KEY) != "true":
        raise AssertionError(
            f"Expected label {IMPORTED_LABEL_KEY}='true' on Cluster Director cluster "
            f"{cluster_name!r}, got labels={labels!r}"
        )

    target_depl_name = expected_deployment_name or marker_depl_name
    if target_depl_name and labels.get(DEPLOYMENT_LABEL_KEY) != target_depl_name:
        raise AssertionError(
            f"Expected label {DEPLOYMENT_LABEL_KEY}={target_depl_name!r} on Cluster Director "
            f"cluster {cluster_name!r}, got labels={labels!r}"
        )

    orchestrator = body.get("orchestrator") or {}
    compute_engine = orchestrator.get("computeEngine") or {}
    existing_instances = compute_engine.get("existingInstances") or {}
    if not existing_instances:
        raise AssertionError(
            f"Expected non-empty orchestrator.computeEngine.existingInstances on Cluster Director "
            f"cluster {cluster_name!r}, got body={body!r}"
        )

    state = {
        "project_id": project_id,
        "region": region,
        "cluster_name": cluster_name,
    }
    if save_state_path:
        parent_dir = os.path.dirname(save_state_path)
        if parent_dir:
            os.makedirs(parent_dir, exist_ok=True)
        with open(save_state_path, "w", encoding="utf-8") as f:
            json.dump(state, f)

    print(
        f"Verified Cluster Director export: projects/{project_id}/locations/{region}"
        f"/clusters/{cluster_name} (deployment={target_depl_name})"
    )
    return state


def verify_deleted(
    deployment_dir: str,
    project_id: str,
    region: str,
    cluster_name: str,
    token: Optional[str] = None,
) -> None:
    """Asserts the export marker was removed and Cluster Director returns HTTP 404."""
    path = marker_path(deployment_dir)
    if os.path.exists(path):
        raise AssertionError(
            f"Expected Cluster Director export marker to be removed after destroy, still exists: {path}"
        )

    access_token = token if token is not None else get_access_token()
    status, body = get_cluster(project_id, region, cluster_name, access_token)
    if status != 404:
        raise AssertionError(
            f"Expected HTTP 404 from Cluster Director after destroy for cluster {cluster_name!r} "
            f"(project={project_id!r}, region={region!r}), got HTTP {status}: {body}"
        )

    print(
        f"Verified Cluster Director export deleted: projects/{project_id}/locations/{region}"
        f"/clusters/{cluster_name}"
    )


def main(argv: Optional[list] = None) -> int:
    parser = argparse.ArgumentParser(
        description="Verify Cluster Director export creation and deletion."
    )
    sub = parser.add_subparsers(dest="command", required=True)

    exp = sub.add_parser("check-exported", help="Verify exported cluster exists (HTTP 200).")
    exp.add_argument("--deployment-dir", required=True)
    exp.add_argument("--deployment-name", default=None)
    exp.add_argument("--save-state", default=None)

    dele = sub.add_parser("check-deleted", help="Verify exported cluster was deleted (HTTP 404).")
    dele.add_argument("--deployment-dir", required=True)
    dele.add_argument("--state-file", required=True)

    args = parser.parse_args(argv)
    if args.command == "check-exported":
        verify_exported(
            deployment_dir=args.deployment_dir,
            expected_deployment_name=args.deployment_name,
            save_state_path=args.save_state,
        )
    elif args.command == "check-deleted":
        with open(args.state_file, "r", encoding="utf-8") as f:
            state = json.load(f)
        verify_deleted(
            deployment_dir=args.deployment_dir,
            project_id=state["project_id"],
            region=state["region"],
            cluster_name=state["cluster_name"],
        )
    return 0


if __name__ == "__main__":
    sys.exit(main())
