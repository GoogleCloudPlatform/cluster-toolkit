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
import subprocess
import sys
import urllib.error
import urllib.request


def main() -> None:
    """
    Triggers the asynchronous Cloud Run Triage Agent via an authenticated REST POST request.

    Required Environment Variables:
    - TRIAGE_BUILD_ID: Unique string identifying the active build execution.
    - TRIAGE_INVOKER_SA: Service Account email to safely impersonate for authorization.
    - TRIAGE_CLOUD_RUN_URL: Target endpoint URL for the backend Triage service.
    - TRIAGE_PROJECT_NUMBER: GCP project number associated with the active pipeline.
    """
    required_vars = (
        "TRIAGE_BUILD_ID",
        "TRIAGE_PROJECT_NUMBER",
        "TRIAGE_CLOUD_RUN_URL",
        "TRIAGE_INVOKER_SA",
    )
    env = {k: os.environ.get(k, "").strip() for k in required_vars}
    missing = [k for k, v in env.items() if not v]
    if missing:
        print(
            f"Missing required environment variable(s) for Triage Agent Trigger: {', '.join(missing)}",
            file=sys.stderr,
        )
        sys.exit(1)

    build_id = env["TRIAGE_BUILD_ID"]
    project_number = env["TRIAGE_PROJECT_NUMBER"]
    cloud_run_url = env["TRIAGE_CLOUD_RUN_URL"]
    invoker_sa = env["TRIAGE_INVOKER_SA"]

    try:
        proc = subprocess.run(
            [
                "gcloud",
                "auth",
                "print-identity-token",
                "--impersonate-service-account",
                invoker_sa,
                "--audiences",
                cloud_run_url,
            ],
            capture_output=True,
            text=True,
            check=True,
            timeout=30,
        )
        token = proc.stdout.strip()
    except subprocess.CalledProcessError as e:
        print(f"Failed to get identity token: {e.stderr}", file=sys.stderr)
        sys.exit(1)
    except subprocess.TimeoutExpired:
        print(
            "Timed out waiting for gcloud to mint identity token.",
            file=sys.stderr,
        )
        sys.exit(1)

    url = f"{cloud_run_url.rstrip('/')}/trigger"
    data = json.dumps(
        {"build_id": build_id, "project_number": project_number}
    ).encode("utf-8")

    req = urllib.request.Request(
        url,
        data=data,
        headers={
            "Authorization": f"Bearer {token}",
            "Content-Type": "application/json",
        },
    )

    triggered_at = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    try:
        with urllib.request.urlopen(req, timeout=30) as response:
            if response.status != 202:
                print(
                    f"Failed to trigger agent. HTTP Status: {response.status}",
                    file=sys.stderr,
                )
                print(
                    f"Response Body: {response.read().decode(errors='replace')}",
                    file=sys.stderr,
                )
                sys.exit(1)
    except urllib.error.HTTPError as e:
        print(f"Failed to trigger agent. HTTP Status: {e.code}", file=sys.stderr)
        print(
            f"Response Body: {e.read().decode(errors='replace')}",
            file=sys.stderr,
        )
        sys.exit(1)
    except urllib.error.URLError as e:
        print(f"Failed to trigger agent. Network error: {e.reason}", file=sys.stderr)
        sys.exit(1)

    print(triggered_at)


if __name__ == "__main__":
    main()
