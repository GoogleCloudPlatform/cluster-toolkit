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
import http.client
import json
import os
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from typing import Any, Dict, List, Optional, Sequence, Tuple

CLUSTER_DIRECTOR_API_BASE = "https://hypercomputecluster.googleapis.com/v1beta"
MARKER_REL_PATH = os.path.join(".ghpc", "artifacts", "cluster-director-export.json")
IMPORTED_LABEL_KEY = "imported_from_cluster_toolkit"
DEPLOYMENT_LABEL_KEY = "ghpc_deployment"
REQUEST_TIMEOUT_SECONDS = 30
TOKEN_TIMEOUT_SECONDS = 30
MAX_RESPONSE_BYTES = 1024 * 1024
MAX_GET_ATTEMPTS = 3
RETRY_BACKOFF_SECONDS = 1.0
RETRIABLE_HTTP_CODES = frozenset({429, 502, 503, 504})
REQUIRED_STATE_FIELDS = ("project_id", "region", "cluster_name")
STORAGE_TYPE_FIELDS = {
    "bucket": ("existingBucket", "bucket"),
    "filestore": ("existingFilestore", "filestore"),
    "lustre": ("existingLustre", "lustre"),
}


def get_access_token() -> str:
    """Returns an OAuth2 access token from ADC, falling back to gcloud auth."""
    commands = [
        ["gcloud", "auth", "application-default", "print-access-token"],
        ["gcloud", "auth", "print-access-token"],
    ]
    errors = []
    for cmd in commands:
        try:
            res = subprocess.run(
                cmd,
                capture_output=True,
                text=True,
                check=False,
                timeout=TOKEN_TIMEOUT_SECONDS,
            )
        except (OSError, subprocess.TimeoutExpired) as err:
            errors.append(f"{' '.join(cmd)} failed to execute: {err}")
            continue
        token = res.stdout.strip()
        if "\n" in token or "\r" in token:
            errors.append(f"{' '.join(cmd)} returned invalid multiline token")
            continue
        if res.returncode == 0 and token:
            return token
        errors.append(f"{' '.join(cmd)} (rc={res.returncode}): {res.stderr.strip()}")
    raise RuntimeError("Failed to obtain GCP access token:\n  " + "\n  ".join(errors))


def marker_path(deployment_dir: str) -> str:
    """Returns the expected Cluster Director export marker path."""
    return os.path.join(deployment_dir, MARKER_REL_PATH)


def _read_json_record(path: str, label: str) -> Dict[str, Any]:
    """Reads a JSON object file and validates required Cluster Director fields."""
    if not os.path.isfile(path):
        raise AssertionError(f"Expected {label} not found: {path}")
    try:
        with open(path, "r", encoding="utf-8") as f:
            data = json.load(f)
    except json.JSONDecodeError as err:
        raise AssertionError(f"{label} {path} contains invalid JSON: {err}") from err
    if not isinstance(data, dict):
        raise AssertionError(f"{label} is not a JSON object: {path}")
    for key in REQUIRED_STATE_FIELDS:
        val = data.get(key)
        if not isinstance(val, str) or not val.strip():
            raise AssertionError(
                f"{label} {path} missing required field {key!r}: {data}"
            )
    return data


def read_marker(deployment_dir: str) -> Dict[str, Any]:
    """Reads and validates the Cluster Director export marker file."""
    return _read_json_record(marker_path(deployment_dir), "Cluster Director export marker")


def read_state_file(state_file: str) -> Dict[str, Any]:
    """Reads and validates a saved Cluster Director export state file."""
    return _read_json_record(state_file, "Cluster Director state file")


def cluster_url(project_id: str, region: str, cluster_name: str) -> str:
    """Builds the Cluster Director v1beta GET cluster URL."""
    return (
        f"{CLUSTER_DIRECTOR_API_BASE}/projects/{urllib.parse.quote(project_id, safe='')}"
        f"/locations/{urllib.parse.quote(region, safe='')}"
        f"/clusters/{urllib.parse.quote(cluster_name, safe='')}"
    )


def _parse_json_body(raw: str) -> Any:
    try:
        return json.loads(raw) if raw else {}
    except json.JSONDecodeError:
        return raw


def _fetch_cluster_once(req: urllib.request.Request) -> Tuple[int, Any]:
    try:
        with urllib.request.urlopen(req, timeout=REQUEST_TIMEOUT_SECONDS) as resp:
            raw = resp.read(MAX_RESPONSE_BYTES).decode("utf-8", errors="replace")
            return resp.status, _parse_json_body(raw)
    except urllib.error.HTTPError as err:
        with err:
            raw = err.read(MAX_RESPONSE_BYTES).decode("utf-8", errors="replace")
        return err.code, _parse_json_body(raw)


def get_cluster(
    project_id: str, region: str, cluster_name: str, token: str
) -> Tuple[int, Any]:
    """Fetches a Cluster Director cluster record and returns (http_status, parsed_body)."""
    if "\n" in token or "\r" in token:
        raise ValueError("Access token must not contain newline characters")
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
    for attempt in range(1, MAX_GET_ATTEMPTS + 1):
        try:
            status, body = _fetch_cluster_once(req)
        except (
            urllib.error.URLError,
            TimeoutError,
            OSError,
            http.client.HTTPException,
        ) as err:
            if attempt >= MAX_GET_ATTEMPTS:
                raise RuntimeError(
                    f"GET {url} failed after {MAX_GET_ATTEMPTS} attempts: {err}"
                ) from err
            time.sleep(RETRY_BACKOFF_SECONDS * (2 ** (attempt - 1)))
            continue
        if status in RETRIABLE_HTTP_CODES and attempt < MAX_GET_ATTEMPTS:
            time.sleep(RETRY_BACKOFF_SECONDS * (2 ** (attempt - 1)))
            continue
        return status, body
    raise RuntimeError(f"GET {url} exhausted retry attempts")


def _require_dict_field(container: Dict[str, Any], key: str, context: str) -> Dict[str, Any]:
    val = container.get(key)
    if val is None:
        return {}
    if not isinstance(val, dict):
        raise AssertionError(f"Expected JSON object for {key!r} on {context}, got {val!r}")
    return val


def _verify_network_resources(
    body: Dict[str, Any], min_networks: int, cluster_ctx: str
) -> int:
    if min_networks < 0:
        raise ValueError(f"min_networks must be >= 0, got {min_networks}")
    network_resources = _require_dict_field(body, "networkResources", cluster_ctx)
    valid_count = 0
    for res_id, res in network_resources.items():
        res_ctx = f"{cluster_ctx} networkResources[{res_id!r}]"
        if not isinstance(res, dict):
            if min_networks > 0:
                raise AssertionError(f"Expected JSON object for {res_ctx}, got {res!r}")
            continue
        cfg = _require_dict_field(res, "config", res_ctx)
        existing = _require_dict_field(cfg, "existingNetwork", res_ctx)
        net = existing.get("network")
        subnet = existing.get("subnetwork")
        if (
            isinstance(net, str)
            and net.strip()
            and isinstance(subnet, str)
            and subnet.strip()
        ):
            valid_count += 1
        elif min_networks > 0:
            raise AssertionError(
                f"Expected non-empty config.existingNetwork.network and subnetwork on "
                f"{res_ctx}, got {res!r}"
            )
    if valid_count < min_networks:
        raise AssertionError(
            f"Expected at least {min_networks} exported network(s) on {cluster_ctx}, "
            f"found {valid_count}: {network_resources!r}"
        )
    return valid_count


def _verify_storage_resources(
    body: Dict[str, Any], expected_storage_types: Sequence[str], cluster_ctx: str
) -> List[str]:
    unknown = [t for t in expected_storage_types if t not in STORAGE_TYPE_FIELDS]
    if unknown:
        raise ValueError(
            f"Unsupported expected storage type(s): {unknown!r}; "
            f"valid choices are {sorted(STORAGE_TYPE_FIELDS)!r}"
        )
    storage_resources = _require_dict_field(body, "storageResources", cluster_ctx)
    found_types = set()
    for res_id, res in storage_resources.items():
        res_ctx = f"{cluster_ctx} storageResources[{res_id!r}]"
        if not isinstance(res, dict):
            if expected_storage_types:
                raise AssertionError(f"Expected JSON object for {res_ctx}, got {res!r}")
            continue
        cfg = _require_dict_field(res, "config", res_ctx)
        for stype, (cfg_key, val_key) in STORAGE_TYPE_FIELDS.items():
            sub = cfg.get(cfg_key)
            if isinstance(sub, dict):
                val = sub.get(val_key)
                if isinstance(val, str) and val.strip():
                    found_types.add(stype)
    missing = [t for t in expected_storage_types if t not in found_types]
    if missing:
        raise AssertionError(
            f"Expected storage resource type(s) {missing!r} on {cluster_ctx}, "
            f"found {sorted(found_types)!r}: {storage_resources!r}"
        )
    return sorted(found_types)


def verify_exported(
    deployment_dir: str,
    expected_deployment_name: Optional[str] = None,
    save_state_path: Optional[str] = None,
    token: Optional[str] = None,
    min_networks: int = 0,
    expected_storage_types: Optional[Sequence[str]] = None,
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

    cluster_ctx = f"Cluster Director cluster {cluster_name!r}"
    labels = _require_dict_field(body, "labels", cluster_ctx)
    if labels.get(IMPORTED_LABEL_KEY) != "true":
        raise AssertionError(
            f"Expected label {IMPORTED_LABEL_KEY}='true' on {cluster_ctx}, got labels={labels!r}"
        )

    target_depl_name = expected_deployment_name or marker_depl_name
    if target_depl_name and labels.get(DEPLOYMENT_LABEL_KEY) != target_depl_name:
        raise AssertionError(
            f"Expected label {DEPLOYMENT_LABEL_KEY}={target_depl_name!r} on "
            f"{cluster_ctx}, got labels={labels!r}"
        )

    orchestrator = _require_dict_field(body, "orchestrator", cluster_ctx)
    compute_engine = _require_dict_field(orchestrator, "computeEngine", cluster_ctx)
    existing_instances = _require_dict_field(compute_engine, "existingInstances", cluster_ctx)
    if not existing_instances:
        raise AssertionError(
            f"Expected non-empty orchestrator.computeEngine.existingInstances on "
            f"{cluster_ctx}, got body={body!r}"
        )

    network_count = _verify_network_resources(body, min_networks, cluster_ctx)
    storage_types = _verify_storage_resources(
        body, list(expected_storage_types or ()), cluster_ctx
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
        f"/clusters/{cluster_name} (deployment={target_depl_name}, "
        f"networks={network_count}, storage={storage_types})"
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
    if not (
        isinstance(body, dict)
        and isinstance(body.get("error"), dict)
        and body["error"].get("status") == "NOT_FOUND"
    ):
        raise AssertionError(
            f"Expected JSON error.status='NOT_FOUND' on HTTP 404 from Cluster Director for "
            f"cluster {cluster_name!r}, got: {body!r}"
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
    exp.add_argument(
        "--min-networks",
        type=int,
        default=0,
        help="Minimum number of exported existingNetwork entries expected.",
    )
    exp.add_argument(
        "--expect-storage-type",
        action="append",
        choices=sorted(STORAGE_TYPE_FIELDS),
        default=[],
        dest="expect_storage_types",
        help="Storage resource type expected on the exported cluster (repeatable).",
    )

    dele = sub.add_parser("check-deleted", help="Verify exported cluster was deleted (HTTP 404).")
    dele.add_argument("--deployment-dir", required=True)
    dele.add_argument("--state-file", required=True)

    args = parser.parse_args(argv)
    try:
        if args.command == "check-exported":
            verify_exported(
                deployment_dir=args.deployment_dir,
                expected_deployment_name=args.deployment_name,
                save_state_path=args.save_state,
                min_networks=args.min_networks,
                expected_storage_types=args.expect_storage_types,
            )
        elif args.command == "check-deleted":
            state = read_state_file(args.state_file)
            verify_deleted(
                deployment_dir=args.deployment_dir,
                project_id=state["project_id"],
                region=state["region"],
                cluster_name=state["cluster_name"],
            )
    except (
        AssertionError,
        OSError,
        RuntimeError,
        ValueError,
        urllib.error.URLError,
        http.client.HTTPException,
    ) as err:
        print(f"ERROR: {err}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
