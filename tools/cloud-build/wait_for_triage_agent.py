#!/usr/bin/env python3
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

from datetime import datetime, timezone
import json
import os
import re
import subprocess
import sys
import time
from typing import Any, Optional
import urllib.error
import urllib.request

HYDRATION_TIMEOUT_SECONDS = 300
POLL_TIMEOUT_SECONDS = 900

_RFC3339_RE = re.compile(
    r"^(\d{4}-\d{2}-\d{2})[Tt](\d{2}:\d{2}:\d{2})(?:\.(\d{1,9}))?([Zz]|[+-]\d{2}:\d{2})$"
)


def _parse_rfc3339(value: Optional[str]) -> Optional[datetime]:
    if not value or not isinstance(value, str):
        return None
    match = _RFC3339_RE.fullmatch(value.strip())
    if not match:
        return None
    date_part, time_part, frac_part, tz_part = match.groups()
    frac_iso = f".{frac_part[:6].ljust(6, '0')}" if frac_part else ""
    tz_iso = "+00:00" if tz_part.upper() == "Z" else tz_part
    try:
        return datetime.fromisoformat(
            f"{date_part}T{time_part}{frac_iso}{tz_iso}"
        ).astimezone(timezone.utc)
    except ValueError:
        return None


def _is_fresh(doc: dict[str, Any], triggered_at: Optional[datetime]) -> bool:
    if triggered_at is None:
        return True
    update_time = _parse_rfc3339(doc.get("updateTime"))
    if update_time is None:
        return False
    return update_time >= triggered_at


def _get_status(doc: dict[str, Any]) -> str:
    fields = doc.get("fields")
    if not isinstance(fields, dict):
        return ""
    status_field = fields.get("status")
    if not isinstance(status_field, dict):
        return ""
    value = status_field.get("stringValue", "")
    return value if isinstance(value, str) else ""


def _get_executive_summary(doc: dict[str, Any]) -> str:
    try:
        fields = doc.get("fields") or {}
        report = fields.get("report") or {}
        map_val = report.get("mapValue") or {}
        rep_fields = map_val.get("fields") or {}
        exec_field = rep_fields.get("executive_summary") or {}
        value = exec_field.get("stringValue", "")
        return value if isinstance(value, str) else ""
    except (AttributeError, TypeError):
        return ""


def _handle_http_error(
    err: urllib.error.HTTPError, retryable_codes: tuple[int, ...]
) -> Optional[str]:
    if err.code in retryable_codes or 500 <= err.code < 600:
        return None if err.code == 404 else f"HTTP {err.code}"
    body = err.read().decode(errors="replace")
    print(f"Firestore request failed ({err.code}): {body}", file=sys.stderr)
    sys.exit(1)


def main() -> None:
    """
    Polls the Firestore database REST API to determine when the async Triage Agent completes.

    Required Environment Variables:
    - TRIAGE_BUILD_ID: Unique string identifying the active build document.
    - TRIAGE_INVOKER_SA: Service Account email to safely impersonate for authorization.
    - TRIAGE_FIRESTORE_URL: The Firestore REST API base endpoint for the diagnostics DB.

    Optional Environment Variables:
    - TRIAGE_TRIGGERED_AT: RFC 3339 UTC timestamp from when /trigger was called;
      documents with an older Firestore `updateTime` are ignored as stale retries.
    """
    required_vars = (
        "TRIAGE_BUILD_ID",
        "TRIAGE_FIRESTORE_URL",
        "TRIAGE_INVOKER_SA",
    )
    env = {k: os.environ.get(k, "").strip() for k in required_vars}
    missing = [k for k, v in env.items() if not v]
    if missing:
        print(
            f"Missing required environment variable(s) for Triage Agent verification: {', '.join(missing)}",
            file=sys.stderr,
        )
        sys.exit(1)

    build_id = env["TRIAGE_BUILD_ID"]
    firestore_url = env["TRIAGE_FIRESTORE_URL"]
    invoker_sa = env["TRIAGE_INVOKER_SA"]
    triggered_at = _parse_rfc3339(os.environ.get("TRIAGE_TRIGGERED_AT"))

    try:
        proc = subprocess.run(
            [
                "gcloud",
                "auth",
                "print-access-token",
                "--impersonate-service-account",
                invoker_sa,
            ],
            capture_output=True,
            text=True,
            check=True,
            timeout=30,
        )
        token = proc.stdout.strip()
    except subprocess.CalledProcessError as e:
        print(f"Failed to get access token: {e.stderr}", file=sys.stderr)
        sys.exit(1)
    except subprocess.TimeoutExpired:
        print(
            "Timed out waiting for gcloud to mint access token.",
            file=sys.stderr,
        )
        sys.exit(1)

    url = f"{firestore_url.rstrip('/')}/{build_id}"
    req = urllib.request.Request(url, headers={"Authorization": f"Bearer {token}"})

    # Wait for the agent to create or update the document. Each triage runs as a
    # Cloud Run Job, and the document appeared 95-255 seconds after /trigger
    # (26 runs, Oct 2026), so wait up to 5 minutes rather than 1.
    doc_hydrated = False
    last_error: Optional[str] = None
    stale_update_time: Optional[str] = None
    hydration_deadline = time.monotonic() + HYDRATION_TIMEOUT_SECONDS
    while time.monotonic() < hydration_deadline:
        try:
            with urllib.request.urlopen(req, timeout=10) as response:
                doc = json.loads(response.read().decode())
            if isinstance(doc, dict) and "name" in doc:
                if _is_fresh(doc, triggered_at):
                    doc_hydrated = True
                    break
                stale_update_time = str(doc.get("updateTime", "unknown"))
            last_error = None
        except urllib.error.HTTPError as e:
            last_error = _handle_http_error(e, (404, 408, 429))
        except (urllib.error.URLError, json.JSONDecodeError, TimeoutError, OSError) as e:
            last_error = str(e)
        remaining = hydration_deadline - time.monotonic()
        if remaining > 0:
            time.sleep(min(5.0, remaining))

    if not doc_hydrated:
        detail = f" (last error: {last_error})" if last_error else ""
        if stale_update_time is not None:
            msg = (
                f"Agent failed to start: Database document was not updated after trigger "
                f"(found stale updateTime={stale_update_time}) within 5 minutes{detail}."
            )
        else:
            msg = f"Agent failed to start: Database document was not created within 5 minutes{detail}."
        print(msg, file=sys.stderr)
        sys.exit(1)

    # Poll for completion status
    last_error = None
    last_status: Optional[str] = None
    poll_deadline = time.monotonic() + POLL_TIMEOUT_SECONDS
    while time.monotonic() < poll_deadline:
        try:
            with urllib.request.urlopen(req, timeout=10) as response:
                doc = json.loads(response.read().decode())
            if isinstance(doc, dict) and _is_fresh(doc, triggered_at):
                status = _get_status(doc)
                last_status = status
                if status == "failed":
                    # "failed" has two meanings. The agent writes the result of the
                    # build ("failed" or "success") into `status` for a moment just
                    # before it writes "completed". "failed" that is still there a
                    # few seconds later means the agent itself failed.
                    time.sleep(10)
                    with urllib.request.urlopen(req, timeout=10) as response:
                        doc = json.loads(response.read().decode())
                    status = _get_status(doc) if isinstance(doc, dict) else ""
                    last_status = status
                if status in ("completed", "failed"):
                    exec_sum = _get_executive_summary(doc)
                    print(
                        json.dumps(
                            {"status": status, "executive_summary": exec_sum}
                        )
                    )
                    sys.exit(0)
            last_error = None
        except urllib.error.HTTPError as e:
            last_error = _handle_http_error(e, (408, 429))
        except (urllib.error.URLError, json.JSONDecodeError, TimeoutError, OSError) as e:
            last_error = str(e)
        remaining = poll_deadline - time.monotonic()
        if remaining > 0:
            time.sleep(min(30.0, remaining))

    details = []
    if last_status is not None:
        details.append(f"last status: {last_status!r}")
    if last_error:
        details.append(f"last error: {last_error}")
    detail = f" ({', '.join(details)})" if details else ""
    print(
        f"Agent failed to complete analysis within 15 minutes{detail}.",
        file=sys.stderr,
    )
    sys.exit(1)


if __name__ == "__main__":
    main()
