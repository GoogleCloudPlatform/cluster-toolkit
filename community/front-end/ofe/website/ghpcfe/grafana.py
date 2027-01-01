# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

""" Grafana utilities """

import json
import logging
import os
from pathlib import Path
import secrets
import stat

from grafana_api.grafana_face import GrafanaFace

from django.conf import settings

logger = logging.getLogger(__name__)


def _read_secret_file(path):
    """Read an existing regular secret file and tighten permissions if owned."""
    flags = (
        os.O_RDONLY
        | getattr(os, "O_NOFOLLOW", 0)
        | getattr(os, "O_NONBLOCK", 0)
    )
    fd = os.open(path, flags)
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode):
            raise ValueError(f"Secret path is not a regular file: {path}")
        if st.st_uid == os.geteuid() and (stat.S_IMODE(st.st_mode) & 0o077):
            try:
                os.fchmod(fd, 0o600)
            except OSError as exc:
                logger.warning(
                    "Unable to update permissions on %s: %s", path, exc
                )
        fp = os.fdopen(fd, "r", encoding="utf-8")
    except Exception:
        os.close(fd)
        raise
    with fp:
        value = fp.read().strip()
    if not value:
        raise ValueError(f"Secret file is empty: {path}")
    return value


def get_grafana_admin_password(path=None):
    """Load or create the dedicated Grafana admin password file (0600)."""
    if path is None:
        base_dir = getattr(settings, "BASE_DIR", None)
        if base_dir is None:
            base_dir = Path(__file__).resolve().parents[1]
        pw_path = Path(base_dir) / ".grafana_admin_password"
    else:
        pw_path = Path(path)

    try:
        return _read_secret_file(pw_path)
    except FileNotFoundError:
        password = secrets.token_urlsafe(32)
        tmp_path = pw_path.with_name(
            f"{pw_path.name}.{os.getpid()}.{secrets.token_hex(8)}.tmp"
        )
        flags = (
            os.O_WRONLY
            | os.O_CREAT
            | os.O_EXCL
            | getattr(os, "O_NOFOLLOW", 0)
        )
        fd = os.open(tmp_path, flags, 0o600)
        try:
            try:
                os.fchmod(fd, 0o600)
                fp = os.fdopen(fd, "w", encoding="utf-8")
            except Exception:
                os.close(fd)
                raise
            with fp:
                fp.write(password)
                fp.flush()
                os.fsync(fp.fileno())
            try:
                os.link(tmp_path, pw_path)
            except FileExistsError:
                return _read_secret_file(pw_path)
            return password
        finally:
            try:
                os.unlink(tmp_path)
            except FileNotFoundError:
                pass


def grafana_proxy_user(user):
    """Return the stable Grafana proxy login identifier for a Django user."""
    if getattr(user, "pk", None) is None:
        raise ValueError("Authenticated user must have a primary key.")
    return f"ofe-user-{user.pk}"


def _call_grafana_admin(action, host="localhost:3000"):
    """Run action(api) as Grafana admin, rotating legacy SECRET_KEY on 401."""
    password = get_grafana_admin_password()
    api = GrafanaFace(auth=("admin", password), host=host)
    try:
        return action(api)
    except Exception as exc:  # pylint: disable=broad-except
        legacy_secret = getattr(settings, "SECRET_KEY", None)
        if (
            getattr(exc, "status_code", None) != 401
            or not legacy_secret
            or legacy_secret == password
        ):
            raise
        try:
            legacy_api = GrafanaFace(auth=("admin", legacy_secret), host=host)
            legacy_api.admin.change_user_password(1, password)
        except Exception:  # pylint: disable=broad-except
            raise exc from None
        return action(api)


def add_gcp_datasource(name, creds):
    creds = json.loads(creds)
    payload = {
        "name": name,
        "type": "stackdriver",
        "access": "proxy",
        "jsonData": {
            "authenticationType": "jwt",
            "tokenUri": creds["token_uri"],
            "clientEmail": creds["client_email"],
            "defaultProject": creds["project_id"],
        },
        "secureJsonData": {
            "privateKey": creds["private_key"],
        },
    }
    _call_grafana_admin(lambda api: api.datasource.create_datasource(payload))


def create_cluster_dashboard(cluster):

    cred_info = json.loads(cluster.cloud_credential.detail)
    # pylint: disable=line-too-long
    panels = [
        {
            "datasource": cluster.cloud_credential.name,
            "fill": 1,
            "fillGradient": 0,
            "gridPos": {
                "h": 8,
                "w": 12,
                "x": 0,
                "y": 0,
            },
            "lines": True,
            "linewidth": 1,
            "renderer": "flot",
            "seriesOverrides": [],
            "targets": [
                {
                    "metricQuery": {
                        "aliasBy": "{{metric.label.instance_name}}",
                        "alignmentPeriod": "cloud-monitoring-auto",
                        "crossSeriesReducer": "REDUCE_NONE",
                        "editorMode": "visual",
                        "filters": [
                            "metadata.user_labels.ghpc_deployment",
                            "=",
                            f"{cluster.cloud_id}"
                        ],
                        "groupBys": [],
                        "metricKind": "GAUGE",
                        "metricType": "compute.googleapis.com/instance/cpu/utilization",
                        "perSeriesAligner": "ALIGN_INTERPOLATE",
                        "projectName": cred_info["project_id"],
                        "query": "",
                        "unit": "10^2.%",
                        "valueType": "DOUBLE",
                    },
                    "queryType": "metrics",
                    "refId": "CPU Utilization",
                }
            ],
            "title": "CPU Utilization",
            "type": "graph",
            "xaxis": {
                "buckets": None,
                "mode": "time",
                "name": None,
                "show": True,
                "values": [],
            },
            "yaxes": [
                {
                    "format": "percent",
                    "label": None,
                    "logBase": 1,
                    "max": None,
                    "min": None,
                    "show": True,
                },
                {
                    "format": "short",
                    "label": None,
                    "logBase": 1,
                    "max": None,
                    "min": None,
                    "show": False,
                },
            ],
        },
        {
            "datasource": cluster.cloud_credential.name,
            "fill": 1,
            "fillGradient": 0,
            "gridPos": {
                "h": 8,
                "w": 12,
                "x": 12,
                "y": 0,
            },
            "lines": True,
            "linewidth": 1,
            "renderer": "flot",
            "seriesOverrides": [],
            "targets": [
                {
                    "metricQuery": {
                        "aliasBy": "{{resource.label.instance_id}} - {{metric.label.state}}",
                        "alignmentPeriod": "cloud-monitoring-auto",
                        "crossSeriesReducer": "REDUCE_NONE",
                        "editorMode": "visual",
                        "filters": [
                            "metadata.user_labels.ghpc_deployment",
                            "=",
                            f"{cluster.cloud_id}"
                        ],
                        "groupBys": [],
                        "metricKind": "GAUGE",
                        "metricType": "agent.googleapis.com/memory/bytes_used",
                        "perSeriesAligner": "ALIGN_INTERPOLATE",
                        "projectName": cred_info["project_id"],
                        "query": "",
                        "unit": "By",
                        "valueType": "DOUBLE",
                    },
                    "queryType": "metrics",
                    "refId": "Memory Used",
                }
            ],
            "title": "Memory Used",
            "type": "graph",
            "xaxis": {
                "buckets": None,
                "mode": "time",
                "name": None,
                "show": True,
                "values": [],
            },
            "yaxes": [
                {
                    "format": "bytes",
                    "label": None,
                    "logBase": 1,
                    "max": None,
                    "min": None,
                    "show": True,
                },
                {
                    "format": "short",
                    "label": None,
                    "logBase": 1,
                    "max": None,
                    "min": None,
                    "show": False,
                },
            ],
        },
        {
            "datasource": cluster.cloud_credential.name,
            "fill": 1,
            "fillGradient": 0,
            "gridPos": {
                "h": 8,
                "w": 12,
                "x": 0,
                "y": 8,
            },
            "lines": True,
            "linewidth": 1,
            "renderer": "flot",
            "seriesOverrides": [],
            "targets": [
                {
                    "metricQuery": {
                        "aliasBy": "{{metric.label.instance_name}}",
                        "alignmentPeriod": "cloud-monitoring-auto",
                        "crossSeriesReducer": "REDUCE_NONE",
                        "editorMode": "visual",
                        "filters": [
                            "metadata.user_labels.ghpc_deployment",
                            "=",
                            f"{cluster.cloud_id}"
                        ],
                        "groupBys": [],
                        "metricKind": "DELTA",
                        "metricType": "compute.googleapis.com/instance/network/sent_bytes_count",
                        "perSeriesAligner": "ALIGN_DELTA",
                        "projectName": cred_info["project_id"],
                        "query": "",
                        "unit": "By",
                        "valueType": "INT64",
                    },
                    "queryType": "metrics",
                    "refId": "DataOut",
                }
            ],
            "title": "Network Bytes Out",
            "type": "graph",
            "xaxis": {
                "buckets": None,
                "mode": "time",
                "name": None,
                "show": True,
                "values": [],
            },
            "yaxes": [
                {
                    "format": "bytes",
                    "label": None,
                    "logBase": 1,
                    "max": None,
                    "min": None,
                    "show": True,
                },
                {
                    "format": "short",
                    "label": None,
                    "logBase": 1,
                    "max": None,
                    "min": None,
                    "show": False,
                },
            ],
        },
        {
            "datasource": cluster.cloud_credential.name,
            "fill": 1,
            "fillGradient": 0,
            "gridPos": {
                "h": 8,
                "w": 12,
                "x": 12,
                "y": 8,
            },
            "lines": True,
            "linewidth": 1,
            "renderer": "flot",
            "seriesOverrides": [],
            "targets": [
                {
                    "metricQuery": {
                        "aliasBy": "{{metric.label.instance_name}}",
                        "alignmentPeriod": "cloud-monitoring-auto",
                        "crossSeriesReducer": "REDUCE_NONE",
                        "editorMode": "visual",
                        "filters": [
                            "metadata.user_labels.ghpc_deployment",
                            "=",
                            f"{cluster.cloud_id}"
                        ],
                        "groupBys": [],
                        "metricKind": "DELTA",
                        "metricType": "compute.googleapis.com/instance/network/received_bytes_count",
                        "perSeriesAligner": "ALIGN_DELTA",
                        "projectName": cred_info["project_id"],
                        "query": "",
                        "unit": "By",
                        "valueType": "INT64",
                    },
                    "queryType": "metrics",
                    "refId": "DataIn",
                }
            ],
            "title": "Network Bytes In",
            "type": "graph",
            "xaxis": {
                "buckets": None,
                "mode": "time",
                "name": None,
                "show": True,
                "values": [],
            },
            "yaxes": [
                {
                    "format": "bytes",
                    "label": None,
                    "logBase": 1,
                    "max": None,
                    "min": None,
                    "show": True,
                },
                {
                    "format": "short",
                    "label": None,
                    "logBase": 1,
                    "max": None,
                    "min": None,
                    "show": False,
                },
            ],
        },

    ]
    # pylint: enable=line-too-long
    dashboard = {
        "dashboard": {
            "id": None,
            "uid": None,
            "title": f"Cluster {cluster.name}",
            "panels": panels,
            "version": 0,
        },
        "filderId": 0,
        "overwrite": True,
    }
    dash = _call_grafana_admin(
        lambda api: api.dashboard.update_dashboard(dashboard)
    )
    # {id, slug, status: success, uid, url, version}
    if dash["status"] != "success":
        logger.error("Grafana Dashboard creation failed! Ret: %s", dash)
    return dash
