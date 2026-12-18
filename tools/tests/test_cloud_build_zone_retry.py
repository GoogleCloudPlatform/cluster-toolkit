#!/usr/bin/env python3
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

"""Unit tests for Cluster Toolkit Cloud Build zone retry and exclusion logic.

How to run these tests:
  Direct execution:
    python3 tools/tests/test_cloud_build_zone_retry.py

  Via unittest module:
    python3 -m unittest tools/tests/test_cloud_build_zone_retry.py -v

  Via test runner discovery:
    python3 -m unittest discover tools/tests/

  Via pre-commit (automatically run on commit):
    pre-commit run pytest-check --all-files
"""

import json
import os
import re
import shutil
import subprocess
import tempfile
import unittest
import yaml

UPDATE_SCRIPT = os.path.abspath(
    os.path.join(
        os.path.dirname(__file__),
        "../cloud-build/update_job_exclude_zones.py",
    )
)

SAMPLE_JOB_YAML = """\
apiVersion: batch/v1
kind: Job
metadata:
  name: ml-a3-ultragpu-onspot-slurm-123456
  namespace: default
  labels:
    kueue.x-k8s.io/queue-name: local-queue-test-locks
spec:
  suspend: true
  template:
    spec:
      containers:
      - name: runner
        image: us-central1-docker.pkg.dev/proj/repo/test-runner:123
        env:
        - name: CHECK_LUSTRE
          value: "true"
        - name: REQUIRED_LUSTRE_GB
          value: "36000"
        - name: BUILD_ID
          value: "123456"
"""


class TestCloudBuildZoneRetry(unittest.TestCase):

    def setUp(self):
        self.test_dir = tempfile.mkdtemp()

    def tearDown(self):
        shutil.rmtree(self.test_dir)

    def test_extract_failed_zone_from_lustre_exhaustion_log(self):
        """Test extracting failed zone from Managed Lustre exhaustion logs."""
        log_content = (
            "module.homefs.google_lustre_instance.lustre_instance: Creating...\n"
            "Error: Error waiting for creating Instance: Error code 8, message: "
            "resource exhausted: not enough resources available to fulfill the "
            "request in us-west1-b\n"
            "with module.homefs.google_lustre_instance.lustre_instance,\n"
        )
        log_file = os.path.join(self.test_dir, "job_logs.txt")
        with open(log_file, "w", encoding="utf-8") as f:
            f.write(log_content)

        pattern = (
            r".*resource exhausted: not enough resources available to fulfill "
            r"the request in \([a-z0-9-]*\).*"
        )
        cmd = f"sed -n 's/{pattern}/\\1/p' {log_file} | tail -n 1"
        result = subprocess.run(
            cmd, shell=True, capture_output=True, text=True, check=True
        )
        self.assertEqual(result.stdout.strip(), "us-west1-b")

    def test_check_retriable_error_matches_lustre_internal_resource_exhaustion(self):
        """Test check_retriable_error.sh matches Lustre internal resource exhaustion."""
        cloud_build_dir = os.path.abspath(
            os.path.join(os.path.dirname(__file__), "../cloud-build")
        )
        check_script = os.path.join(cloud_build_dir, "check_retriable_error.sh")
        error_msg = (
            "Error waiting for creating Instance: Error code 8, message: "
            "resource exhausted: system limit for internal resources has been reached\n"
        )
        log_file = os.path.join(self.test_dir, "lustre_stockout_log.txt")
        with open(log_file, "w", encoding="utf-8") as f:
            f.write(error_msg)

        res = subprocess.run(
            ["bash", check_script, log_file],
            capture_output=True,
            text=True,
        )
        self.assertEqual(res.returncode, 0)

    def test_check_retriable_error_matches_service_networking_compute_api_propagation(self):
        """Test check_retriable_error.sh matches NetApp PSA tenant project Compute API race."""
        cloud_build_dir = os.path.abspath(
            os.path.join(os.path.dirname(__file__), "../cloud-build")
        )
        check_script = os.path.join(cloud_build_dir, "check_retriable_error.sh")
        for action in ("Create", "Update"):
            error_msg = (
                f"Error: Error waiting for {action} Service Networking Connection: "
                "Error code 7, message: Compute Engine API has not been used in "
                "project 1080449625822 before or it is disabled.\n"
            )
            log_file = os.path.join(
                self.test_dir, f"psa_compute_api_race_{action.lower()}_log.txt"
            )
            with open(log_file, "w", encoding="utf-8") as f:
                f.write(error_msg)

            res = subprocess.run(
                ["bash", check_script, log_file],
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0)

        non_psa_log = os.path.join(self.test_dir, "non_psa_compute_api_log.txt")
        with open(non_psa_log, "w", encoding="utf-8") as f:
            f.write(
                "Error: Compute Engine API has not been used in project "
                "646513834877 before or it is disabled.\n"
            )

        res_non_psa = subprocess.run(
            ["bash", check_script, non_psa_log],
            capture_output=True,
            text=True,
        )
        self.assertEqual(res_non_psa.returncode, 1)

    def test_check_retriable_error_matches_netapp_zone_resource_pool_exhausted(self):
        """Test check_retriable_error.sh matches NetApp StoragePool zone exhaustion."""
        cloud_build_dir = os.path.abspath(
            os.path.join(os.path.dirname(__file__), "../cloud-build")
        )
        check_script = os.path.join(cloud_build_dir, "check_retriable_error.sh")
        error_msg = (
            "Error: Error waiting to create StoragePool: Error waiting for "
            "Creating StoragePool: Error code 14, message: unavailable: "
            '"The zone\'s resource pool is currently exhausted with specific '
            'constraints. Please try a different zone or resource configuration."\n'
        )
        log_file = os.path.join(self.test_dir, "netapp_pool_exhausted_log.txt")
        with open(log_file, "w", encoding="utf-8") as f:
            f.write(error_msg)

        res = subprocess.run(
            ["bash", check_script, log_file],
            capture_output=True,
            text=True,
        )
        self.assertEqual(res.returncode, 0)

    def test_submit_script_extracts_zone_on_netapp_pool_exhaustion(self):
        """Test submit_and_monitor_kueue_job.sh extracts failed zone on NetApp stockout."""
        repo_dir = os.path.abspath(os.path.join(os.path.dirname(__file__), "../.."))
        submit_script = os.path.join(
            repo_dir, "tools", "cloud-build", "submit_and_monitor_kueue_job.sh"
        )
        with open(submit_script, "r", encoding="utf-8") as f:
            submit_content = f.read()

        self.assertIn("resource pool is currently exhausted", submit_content)

        log_content = (
            "+ echo 'Deploying in ZONE: us-central1-b'\n"
            "Deploying in ZONE: us-central1-b\n"
            "Error: Error waiting to create StoragePool: Error waiting for "
            "Creating StoragePool: Error code 14, message: unavailable: "
            '"The zone\'s resource pool is currently exhausted with specific '
            'constraints. Please try a different zone or resource configuration."\n'
        )
        log_file = os.path.join(self.test_dir, "netapp_job_logs.txt")
        with open(log_file, "w", encoding="utf-8") as f:
            f.write(log_content)

        # Extract CAPACITY_PATTERN from submit_and_monitor_kueue_job.sh
        capacity_pattern_line = next(
            line.strip()
            for line in submit_content.splitlines()
            if line.strip().startswith("CAPACITY_PATTERN=")
        )
        script = f"""
        JOB_LOGS="{log_file}"
        {capacity_pattern_line}
        FAILED_ZONE=$(sed -n 's/.*resource exhausted: not enough resources available to fulfill the request in \\([a-z0-9-]*\\).*/\\1/p' "$JOB_LOGS" | tail -n 1 || true)
        if [ -z "$FAILED_ZONE" ]; then
            if grep -q -i -E "$CAPACITY_PATTERN" "$JOB_LOGS"; then
                FAILED_ZONE=$(sed -n 's/.*Deploying in ZONE: \\([a-z0-9-]*\\).*/\\1/p' "$JOB_LOGS" | tail -n 1 || true)
            fi
        fi
        echo "$FAILED_ZONE"
        """
        result = subprocess.run(
            ["bash", "-c", script], capture_output=True, text=True, check=True
        )
        self.assertEqual(result.stdout.strip(), "us-central1-b")

    def test_submit_script_does_not_extract_zone_on_psa_compute_api_propagation(self):
        """Verify PSA Compute API propagation retries keep FAILED_ZONE empty."""
        repo_dir = os.path.abspath(os.path.join(os.path.dirname(__file__), "../.."))
        submit_script = os.path.join(
            repo_dir, "tools", "cloud-build", "submit_and_monitor_kueue_job.sh"
        )
        with open(submit_script, "r", encoding="utf-8") as f:
            submit_content = f.read()

        capacity_pattern_line = next(
            line.strip()
            for line in submit_content.splitlines()
            if line.strip().startswith("CAPACITY_PATTERN=")
        )

        for action in ("Create", "Update"):
            log_content = (
                "+ echo 'Deploying in ZONE: us-central1-b'\n"
                "Deploying in ZONE: us-central1-b\n"
                f"Error: Error waiting for {action} Service Networking Connection: "
                "Error code 7, message: Compute Engine API has not been used in "
                "project 1080449625822 before or it is disabled.\n"
            )
            log_file = os.path.join(
                self.test_dir, f"netapp_psa_{action.lower()}_job_logs.txt"
            )
            with open(log_file, "w", encoding="utf-8") as f:
                f.write(log_content)

            script = f"""
            JOB_LOGS="{log_file}"
            {capacity_pattern_line}
            FAILED_ZONE=$(sed -n 's/.*resource exhausted: not enough resources available to fulfill the request in \\([a-z0-9-]*\\).*/\\1/p' "$JOB_LOGS" | tail -n 1 || true)
            if [ -z "$FAILED_ZONE" ]; then
                if grep -q -i -E "$CAPACITY_PATTERN" "$JOB_LOGS"; then
                    FAILED_ZONE=$(sed -n 's/.*Deploying in ZONE: \\([a-z0-9-]*\\).*/\\1/p' "$JOB_LOGS" | tail -n 1 || true)
                fi
            fi
            echo "$FAILED_ZONE"
            """
            result = subprocess.run(
                ["bash", "-c", script], capture_output=True, text=True, check=True
            )
            self.assertEqual(result.stdout.strip(), "")

    def _render_build_job_yaml(self, build_filename):
        """Render a Cloud Build daily test's generate-job-manifest step into job.yaml."""
        repo_dir = os.path.abspath(os.path.join(os.path.dirname(__file__), "../.."))
        build_yaml_path = os.path.join(
            repo_dir,
            "tools",
            "cloud-build",
            "daily-tests",
            "builds",
            build_filename,
        )
        with open(build_yaml_path, "r", encoding="utf-8") as f:
            build_cfg = yaml.safe_load(f)

        gen_step = next(
            s for s in build_cfg["steps"] if s["id"] == "generate-job-manifest"
        )
        raw_script = gen_step["args"][1]

        # Simulate single-pass Cloud Build substitutions on the generate-job-manifest script.
        subs = {
            "$$": "$",
            "${_TEST_PREFIX}": "daily-",
            "$PROJECT_ID": "test-project",
            "$BUILD_ID": "0d6ef498-dd75-46c6-a110-b4acf6eaa84f",
        }
        rendered_cb = re.sub(
            r"\$\$|\$\{_TEST_PREFIX\}|\$PROJECT_ID\b|\$BUILD_ID\b",
            lambda m: subs[m.group(0)],
            raw_script,
        )
        # Stub out the gcloud SA describe call so we can render job.yaml offline.
        rendered_cb = rendered_cb.replace(
            'SA_UNIQUE_ID=$(gcloud iam service-accounts describe "$SA_EMAIL" '
            '--project="test-project" --format="value(uniqueId)")',
            'SA_UNIQUE_ID="1234567890"',
        )

        env = dict(
            os.environ,
            SA_EMAIL="sa@test-project.iam.gserviceaccount.com",
            GCLUSTER_GCS_PATH="gs://bucket/gcluster",
            TRIAGE_GCS_BUCKET="triage-bucket",
            TRIAGE_PROJECT_NUMBER="123456",
            TRIAGE_INVOKER_SA="invoker@test-project.iam.gserviceaccount.com",
            TRIAGE_CLOUD_RUN_URL="https://example.invalid",
        )
        subprocess.run(
            ["bash", "-c", rendered_cb],
            cwd=self.test_dir,
            env=env,
            capture_output=True,
            text=True,
            check=True,
        )

        job_file = os.path.join(self.test_dir, "job.yaml")
        with open(job_file, "r", encoding="utf-8") as f:
            job_cfg = yaml.safe_load(f)
        return job_file, job_cfg

    def test_netapp_volumes_build_zone_selection_and_exclude_zones(self):
        """Test netapp-volumes.yaml candidate zone selection and EXCLUDE_ZONES injection."""
        job_file, job_cfg = self._render_build_job_yaml("netapp-volumes.yaml")
        self.assertEqual(job_cfg["metadata"]["name"], "netapp-volumes-0d6ef4")

        runner = next(
            c
            for c in job_cfg["spec"]["template"]["spec"]["containers"]
            if c["name"] == "runner"
        )
        runner_env = {e["name"]: e["value"] for e in runner["env"]}
        self.assertEqual(runner_env.get("CHECK_NETAPP"), "true")
        self.assertEqual(runner_env.get("REQUIRED_NETAPP_GB"), "6144")
        self.assertEqual(
            runner_env.get("OPTIONS_GCS_PATH"),
            "gs://hpc-ctk1357/netappoptions.txt",
        )
        self.assertEqual(runner_env.get("ENABLE_SPOT_FALLBACK"), "true")
        self.assertNotIn("REQUIRED_NETAPP_SERVICE_LEVEL", runner_env)

        runner_script = runner["args"][0]
        self.assertIn(
            "source /workspace/tools/cloud-build/wait_for_available_zone.sh",
            runner_script,
        )
        self.assertIn('--extra-vars="region=${REGION} zone=${ZONE}"', runner_script)

        # Verify update_job_exclude_zones.py cleanly injects EXCLUDE_ZONES into rendered job.yaml
        subprocess.run(
            [
                "python3",
                UPDATE_SCRIPT,
                "--inject",
                "--file",
                job_file,
                "--zones",
                "us-central1-b",
            ],
            check=True,
        )
        with open(job_file, "r", encoding="utf-8") as f:
            updated_job = yaml.safe_load(f)
        updated_runner = next(
            c
            for c in updated_job["spec"]["template"]["spec"]["containers"]
            if c["name"] == "runner"
        )
        excl_entry = next(
            (e for e in updated_runner["env"] if e["name"] == "EXCLUDE_ZONES"),
            None,
        )
        self.assertIsNotNone(excl_entry)
        self.assertEqual(excl_entry["value"], "us-central1-b")

    def test_extract_failed_zone_from_spot_stockout_log(self):
        """Test extracting zone from 'Deploying in ZONE:' only on capacity error."""
        log_content = (
            "Deploying in ZONE: us-south1-b, MODEL: SPOT\n"
            "Starting terraform deployment...\n"
            "google_compute_region_instance_group_manager: "
            "ZONE_RESOURCE_POOL_EXHAUSTED\n"
        )
        log_file = os.path.join(self.test_dir, "job_logs.txt")
        with open(log_file, "w", encoding="utf-8") as f:
            f.write(log_content)

        extract_pattern = (
            r".*resource exhausted: not enough resources available to fulfill "
            r"the request in \([a-z0-9-]*\).*"
        )
        zone_pattern = r".*Deploying in ZONE: \([a-z0-9-]*\).*"
        capacity_pattern = (
            "ZONE_RESOURCE_POOL_EXHAUSTED|"
            "does not have enough resources available|"
            "not enough resources available|"
            "resource[_ ]?exhausted|"
            "resource pool is currently exhausted|"
            "stockout"
        )
        submit_script = os.path.abspath(
            os.path.join(
                os.path.dirname(__file__),
                "../cloud-build/submit_and_monitor_kueue_job.sh",
            )
        )
        with open(submit_script, "r", encoding="utf-8") as f:
            self.assertIn(capacity_pattern, f.read())

        script = f"""
        FAILED_ZONE=$(sed -n 's/{extract_pattern}/\\1/p' {log_file} |
            tail -n 1 || true)
        if [ -z "$FAILED_ZONE" ]; then
            if grep -q -i -E "{capacity_pattern}" {log_file}; then
                FAILED_ZONE=$(sed -n 's/{zone_pattern}/\\1/p' {log_file} |
                    tail -n 1 || true)
            fi
        fi
        echo "$FAILED_ZONE"
        """
        result = subprocess.run(
            ["bash", "-c", script], capture_output=True, text=True, check=True
        )
        self.assertEqual(result.stdout.strip(), "us-south1-b")

    def test_no_zone_extraction_on_non_capacity_retriable_error(self):
        """Verify that non-capacity transient errors do not extract healthy zones."""
        log_content = (
            "Deploying in ZONE: us-central1-a, MODEL: SPOT\n"
            "Error: googleapi: Error 429: Rate Limit Exceeded, RATE_LIMIT_EXCEEDED\n"
        )
        log_file = os.path.join(self.test_dir, "job_logs.txt")
        with open(log_file, "w", encoding="utf-8") as f:
            f.write(log_content)

        extract_pattern = (
            r".*resource exhausted: not enough resources available to fulfill "
            r"the request in \([a-z0-9-]*\).*"
        )
        zone_pattern = r".*Deploying in ZONE: \([a-z0-9-]*\).*"
        capacity_pattern = (
            "ZONE_RESOURCE_POOL_EXHAUSTED|"
            "does not have enough resources available|"
            "not enough resources available|"
            "resource[_ ]?exhausted|"
            "resource pool is currently exhausted|"
            "stockout"
        )
        script = f"""
        FAILED_ZONE=$(sed -n 's/{extract_pattern}/\\1/p' {log_file} |
            tail -n 1 || true)
        if [ -z "$FAILED_ZONE" ]; then
            if grep -q -i -E "{capacity_pattern}" {log_file}; then
                FAILED_ZONE=$(sed -n 's/{zone_pattern}/\\1/p' {log_file} |
                    tail -n 1 || true)
            fi
        fi
        echo "$FAILED_ZONE"
        """
        result = subprocess.run(
            ["bash", "-c", script], capture_output=True, text=True, check=True
        )
        self.assertEqual(result.stdout.strip(), "")

    def test_extract_failed_zone_case_insensitive_variants(self):
        """Test case-insensitive detection of all capacity exhaustion variants."""
        cases = [
            (
                "Deploying in ZONE: us-central1-a, MODEL: SPOT\n"
                "Error: googleapi: Error code 8, message: "
                "resource exhausted: system limit for internal resources "
                "has been reached\n",
                "us-central1-a",
            ),
            (
                "Deploying in ZONE: us-east4-c, MODEL: SPOT\n"
                "google_compute_region_instance_group_manager: "
                "zone_resource_pool_exhausted\n",
                "us-east4-c",
            ),
            (
                "Deploying in ZONE: us-west4-b, MODEL: SPOT\n"
                "Error: Instance group manager experienced a STOCKOUT "
                "during creation\n",
                "us-west4-b",
            ),
            (
                "Deploying in ZONE: us-central1-b, MODEL: SPOT\n"
                "Error: googleapi: Error 400: The zone "
                "'projects/my-proj/zones/us-central1-b' does not have enough "
                "resources available to fulfill the request.\n",
                "us-central1-b",
            ),
            (
                "Deploying in ZONE: us-west1-a, MODEL: SPOT\n"
                "Error: The zone DOES NOT HAVE ENOUGH RESOURCES AVAILABLE "
                "to fulfill the request.\n",
                "us-west1-a",
            ),
            (
                "Deploying in ZONE: us-west1-c, MODEL: SPOT\n"
                "Compute Engine does NOT ENOUGH RESOURCES AVAILABLE "
                "in the specified zone.\n",
                "us-west1-c",
            ),
            (
                "Deploying in ZONE: europe-west4-a, MODEL: SPOT\n"
                "Error: Resource Exhausted when creating compute instance.\n",
                "europe-west4-a",
            ),
            (
                "Deploying in ZONE: us-central1-a, MODEL: SPOT\n"
                "Error: Rate Limit Exceeded (HTTP 429)\n",
                "",
            ),
            (
                "Deploying in ZONE: us-central1-a, MODEL: SPOT\n"
                "Error: 503 Service Unavailable\n",
                "",
            ),
        ]

        extract_pattern = (
            r".*resource exhausted: not enough resources available to fulfill "
            r"the request in \([a-z0-9-]*\).*"
        )
        zone_pattern = r".*Deploying in ZONE: \([a-z0-9-]*\).*"
        capacity_pattern = (
            "ZONE_RESOURCE_POOL_EXHAUSTED|"
            "does not have enough resources available|"
            "not enough resources available|"
            "resource[_ ]?exhausted|"
            "resource pool is currently exhausted|"
            "stockout"
        )
        for log_snippet, expected_zone in cases:
            log_file = os.path.join(self.test_dir, "test_job_logs.txt")
            with open(log_file, "w", encoding="utf-8") as f:
                f.write(log_snippet)

            script = f"""
            FAILED_ZONE=$(sed -n 's/{extract_pattern}/\\1/p' {log_file} |
                tail -n 1 || true)
            if [ -z "$FAILED_ZONE" ]; then
                if grep -q -i -E "{capacity_pattern}" {log_file}; then
                    FAILED_ZONE=$(sed -n 's/{zone_pattern}/\\1/p' {log_file} |
                        tail -n 1 || true)
                fi
            fi
            echo "$FAILED_ZONE"
            """
            result = subprocess.run(
                ["bash", "-c", script], capture_output=True, text=True, check=True
            )
            self.assertEqual(
                result.stdout.strip(),
                expected_zone,
                f"Failed for log snippet:\n{log_snippet}",
            )

    def test_update_job_exclude_zones_basic_injection_and_update(self):
        """Test update_job_exclude_zones.py injecting and updating EXCLUDE_ZONES."""
        job_file = os.path.join(self.test_dir, "job.yaml")
        with open(job_file, "w", encoding="utf-8") as f:
            f.write(SAMPLE_JOB_YAML)

        # 1. First injection
        subprocess.run(
            [
                "python3",
                UPDATE_SCRIPT,
                "--inject",
                "--file",
                job_file,
                "--zones",
                "us-west1-b",
            ],
            check=True,
        )

        with open(job_file, "r", encoding="utf-8") as f:
            parsed = yaml.safe_load(f)

        runner = next(
            c
            for c in parsed["spec"]["template"]["spec"]["containers"]
            if c["name"] == "runner"
        )
        entry = next((e for e in runner["env"] if e["name"] == "EXCLUDE_ZONES"), None)
        self.assertIsNotNone(entry)
        self.assertEqual(entry["value"], "us-west1-b")

        # 2. Extraction
        res = subprocess.run(
            ["python3", UPDATE_SCRIPT, "--extract", "--file", job_file],
            capture_output=True,
            text=True,
            check=True,
        )
        self.assertEqual(res.stdout.strip(), "us-west1-b")

        # 3. Update with accumulated zones
        subprocess.run(
            [
                "python3",
                UPDATE_SCRIPT,
                "--inject",
                "--file",
                job_file,
                "--zones",
                "us-west1-b us-south1-b",
            ],
            check=True,
        )

        with open(job_file, "r", encoding="utf-8") as f:
            parsed_retry = yaml.safe_load(f)

        runner_retry = next(
            c
            for c in parsed_retry["spec"]["template"]["spec"]["containers"]
            if c["name"] == "runner"
        )
        entry_retry = next(
            (e for e in runner_retry["env"] if e["name"] == "EXCLUDE_ZONES"),
            None,
        )
        self.assertIsNotNone(entry_retry)
        self.assertEqual(entry_retry["value"], "us-west1-b us-south1-b")

    def test_update_job_exclude_zones_preserves_metadata_and_sidecars(self):
        """Test metadata labels and sidecars are not corrupted."""
        complex_job = """\
apiVersion: batch/v1
kind: Job
metadata:
  name: test-job
  labels:
    env: staging
    app: test
spec:
  template:
    spec:
      containers:
      - name: sidecar
        image: gcr.io/sidecar:latest
        env:
        - name: SIDECAR_CONFIG
          value: "default"
      - name: runner
        image: gcr.io/runner:latest
        env:
        - name: CHECK_LUSTRE
          value: "true"
      volumes:
      - name: scratch
        emptyDir: {}
"""
        job_file = os.path.join(self.test_dir, "job.yaml")
        with open(job_file, "w", encoding="utf-8") as f:
            f.write(complex_job)

        subprocess.run(
            [
                "python3",
                UPDATE_SCRIPT,
                "--inject",
                "--file",
                job_file,
                "--zones",
                "us-west1-a us-west1-b",
            ],
            check=True,
        )

        with open(job_file, "r", encoding="utf-8") as f:
            parsed = yaml.safe_load(f)

        # Verify metadata label was NOT modified or confused with container env
        self.assertEqual(parsed["metadata"]["labels"]["env"], "staging")

        # Verify sidecar container env was NOT injected
        sidecar = next(
            c
            for c in parsed["spec"]["template"]["spec"]["containers"]
            if c["name"] == "sidecar"
        )
        self.assertFalse(any(e["name"] == "EXCLUDE_ZONES" for e in sidecar["env"]))

        # Verify runner container received EXCLUDE_ZONES
        runner = next(
            c
            for c in parsed["spec"]["template"]["spec"]["containers"]
            if c["name"] == "runner"
        )
        entry = next((e for e in runner["env"] if e["name"] == "EXCLUDE_ZONES"), None)
        self.assertIsNotNone(entry)
        self.assertEqual(entry["value"], "us-west1-a us-west1-b")

    def test_update_job_exclude_zones_inverted_key_order(self):
        """Test extraction and update when value: precedes name: in YAML."""
        inverted_job = """\
apiVersion: batch/v1
kind: Job
spec:
  template:
    spec:
      containers:
      - name: runner
        image: gcr.io/runner:latest
        env:
        - value: "us-central1-a us-central1-b"
          name: EXCLUDE_ZONES
        - name: CHECK_LUSTRE
          value: "true"
"""
        job_file = os.path.join(self.test_dir, "job.yaml")
        with open(job_file, "w", encoding="utf-8") as f:
            f.write(inverted_job)

        # Extract pre-existing
        res = subprocess.run(
            ["python3", UPDATE_SCRIPT, "--extract", "--file", job_file],
            capture_output=True,
            text=True,
            check=True,
        )
        self.assertEqual(res.stdout.strip(), "us-central1-a us-central1-b")

        # Update
        subprocess.run(
            [
                "python3",
                UPDATE_SCRIPT,
                "--inject",
                "--file",
                job_file,
                "--zones",
                "us-central1-a us-central1-b us-west1-b",
            ],
            check=True,
        )

        with open(job_file, "r", encoding="utf-8") as f:
            parsed = yaml.safe_load(f)

        runner = next(
            c
            for c in parsed["spec"]["template"]["spec"]["containers"]
            if c["name"] == "runner"
        )
        entry = next((e for e in runner["env"] if e["name"] == "EXCLUDE_ZONES"), None)
        self.assertIsNotNone(entry)
        self.assertEqual(entry["value"], "us-central1-a us-central1-b us-west1-b")

    def test_update_job_exclude_zones_missing_env_fallback(self):
        """Test injection when runner container has no env block at all."""
        no_env_job = """\
apiVersion: batch/v1
kind: Job
spec:
  template:
    spec:
      containers:
      - name: runner
        image: gcr.io/runner:latest
        command: ["bash"]
"""
        job_file = os.path.join(self.test_dir, "job.yaml")
        with open(job_file, "w", encoding="utf-8") as f:
            f.write(no_env_job)

        subprocess.run(
            [
                "python3",
                UPDATE_SCRIPT,
                "--inject",
                "--file",
                job_file,
                "--zones",
                "europe-west2-c",
            ],
            check=True,
        )

        with open(job_file, "r", encoding="utf-8") as f:
            parsed = yaml.safe_load(f)

        runner = next(
            c
            for c in parsed["spec"]["template"]["spec"]["containers"]
            if c["name"] == "runner"
        )
        self.assertEqual(len(runner["env"]), 1)
        self.assertEqual(runner["env"][0]["name"], "EXCLUDE_ZONES")
        self.assertEqual(runner["env"][0]["value"], "europe-west2-c")

    def test_zone_exclusion_matching_token_safety(self):
        """Test that token-padded pattern matching correctly isolates zone names."""
        script = """
        check_zone() {
            local ZONE=$1
            local EXCLUDE_ZONES=$2
            if [[ " ${EXCLUDE_ZONES//,/ } " == *" ${ZONE} "* ]]; then
                echo "EXCLUDED"
            else
                echo "ALLOWED"
            fi
        }

        # Exact match in space-delimited list
        check_zone "us-west1-b" "us-west1-a us-west1-b us-west1-c"
        # Exact match in comma-delimited list
        check_zone "us-west1-b" "us-west1-a,us-west1-b,us-west1-c"
        # Partial prefix should NOT match (us-west1-b must not match us-west1-ba)
        check_zone "us-west1-ba" "us-west1-b"
        # Partial suffix should NOT match (us-west1-b must not match us-west1)
        check_zone "us-west1" "us-west1-b"
        # Single element match
        check_zone "europe-west2-c" "europe-west2-c"
        """
        result = subprocess.run(
            ["bash", "-c", script],
            capture_output=True,
            text=True,
            check=True,
        )
        outputs = result.stdout.strip().splitlines()
        self.assertEqual(outputs[0], "EXCLUDED")
        self.assertEqual(outputs[1], "EXCLUDED")
        self.assertEqual(outputs[2], "ALLOWED")
        self.assertEqual(outputs[3], "ALLOWED")
        self.assertEqual(outputs[4], "EXCLUDED")

    def test_find_available_zone_lustre_no_defaults_and_filtering(self):
        """Test Lustre has no default exclusions and filters when configured."""
        script = """
        filter_zones() {
            local CHECK_LUSTRE=$1
            local LUSTRE_EXCLUDE_ZONES=$2
            local EXCLUDE_ZONES=$3
            local ZONES=(
                "us-west1-a" "us-west1-b" "us-west1-c"
                "us-south1-b" "europe-west2-c" "us-central1-a"
            )
            local KEPT=()

            for ZONE in "${ZONES[@]}"; do
                if [[ -n "${EXCLUDE_ZONES:-}" ]]; then
                    if [[ " ${EXCLUDE_ZONES//,/ } " == *" ${ZONE} "* ]]; then
                        continue
                    fi
                fi

                if [[ "${CHECK_LUSTRE:-false}" == "true" ]]; then
                    if [[ -n "${LUSTRE_EXCLUDE_ZONES:-}" && \
                          "${LUSTRE_EXCLUDE_ZONES}" != "none" ]]; then
                        if [[ " ${LUSTRE_EXCLUDE_ZONES//,/ } " == *" ${ZONE} "* ]]; then
                            continue
                        fi
                    fi
                fi

                KEPT+=("${ZONE}")
            done
            echo "${KEPT[*]}"
        }

        # Case 1: CHECK_LUSTRE=true, no exclusions -> all survive
        filter_zones "true" "" ""

        # Case 2: CHECK_LUSTRE=false, no exclusions -> all survive
        filter_zones "false" "" ""

        # Case 3: CHECK_LUSTRE=true, LUSTRE_EXCLUDE_ZONES="none" -> all survive
        filter_zones "true" "none" ""

        # Case 4: Space-delimited LUSTRE_EXCLUDE_ZONES -> filtered out
        filter_zones "true" "us-west1-a us-west1-b" ""

        # Case 5: Comma-delimited LUSTRE_EXCLUDE_ZONES -> filtered out
        filter_zones "true" "us-south1-b,europe-west2-c" ""

        # Case 6: Custom EXCLUDE_ZONES with CHECK_LUSTRE=false -> filtered out
        filter_zones "false" "" "us-central1-a"

        # Case 7: Both EXCLUDE_ZONES and LUSTRE_EXCLUDE_ZONES set -> both filtered
        filter_zones "true" "us-west1-a" "us-central1-a"
        """
        result = subprocess.run(
            ["bash", "-c", script], capture_output=True, text=True, check=True
        )
        outputs = result.stdout.strip().splitlines()

        all_zones = (
            "us-west1-a us-west1-b us-west1-c us-south1-b europe-west2-c us-central1-a"
        )
        self.assertEqual(outputs[0], all_zones)
        self.assertEqual(outputs[1], all_zones)
        self.assertEqual(outputs[2], all_zones)
        self.assertEqual(
            outputs[3], "us-west1-c us-south1-b europe-west2-c us-central1-a"
        )
        self.assertEqual(
            outputs[4], "us-west1-a us-west1-b us-west1-c us-central1-a"
        )
        self.assertEqual(
            outputs[5], "us-west1-a us-west1-b us-west1-c us-south1-b europe-west2-c"
        )
        self.assertEqual(
            outputs[6], "us-west1-b us-west1-c us-south1-b europe-west2-c"
        )

    def test_script_dir_and_job_file_portability(self):
        """Test SCRIPT_DIR dynamic resolution and custom JOB_FILE/JOB_LOGS."""
        repo_dir = os.path.abspath(os.path.join(os.path.dirname(__file__), "../.."))
        cloud_build_dir = os.path.join(repo_dir, "tools", "cloud-build")
        submit_script = os.path.join(cloud_build_dir, "submit_and_monitor_kueue_job.sh")

        # 1. Verify exact portable constructs in submit_and_monitor_kueue_job.sh
        with open(submit_script, "r", encoding="utf-8") as f:
            submit_content = f.read()

        self.assertIn(
            'SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"',
            submit_content,
        )
        self.assertIn(
            'JOB_FILE="${JOB_FILE:-/workspace/job.yaml}"',
            submit_content,
        )
        self.assertIn(
            'JOB_LOGS="${JOB_LOGS:-/workspace/job_logs.txt}"',
            submit_content,
        )
        self.assertIn(
            'kubectl apply -f "$JOB_FILE"',
            submit_content,
        )
        self.assertIn(
            'bash "${SCRIPT_DIR}/check_retriable_error.sh" "$JOB_LOGS"',
            submit_content,
        )
        self.assertIn(
            'inject_exclude_zones_into_job "EXCLUDE_ZONES" "$ACCUMULATED_EXCLUDE_ZONES"',
            submit_content,
        )
        self.assertIn(
            'python3 "${SCRIPT_DIR}/update_job_exclude_zones.py" --inject'
            ' --file "$JOB_FILE" --zones "$zones_val"',
            submit_content,
        )

        # 2. Verify BASH_SOURCE resolution behavior when invoked from arbitrary CWD
        sub_dir = os.path.join(self.test_dir, "nested_bin")
        os.makedirs(sub_dir)
        dir_probe_script = os.path.join(sub_dir, "probe_dir.sh")
        with open(dir_probe_script, "w", encoding="utf-8") as f:
            f.write(
                "#!/bin/bash\n"
                'SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"\n'
                'echo "$SCRIPT_DIR"\n'
            )

        probe_res = subprocess.run(
            ["bash", dir_probe_script],
            cwd=self.test_dir,
            capture_output=True,
            text=True,
            check=True,
        )
        self.assertEqual(probe_res.stdout.strip(), sub_dir)

        # 3. Test fallback when JOB_FILE and JOB_LOGS are unset
        res_default = subprocess.run(
            [
                "bash",
                "-c",
                'JOB_FILE="${JOB_FILE:-/workspace/job.yaml}"; '
                'JOB_LOGS="${JOB_LOGS:-/workspace/job_logs.txt}"; '
                'echo "$JOB_FILE|$JOB_LOGS"',
            ],
            env={
                k: v
                for k, v in os.environ.items()
                if k not in ("JOB_FILE", "JOB_LOGS")
            },
            capture_output=True,
            text=True,
            check=True,
        )
        self.assertEqual(
            res_default.stdout.strip(),
            "/workspace/job.yaml|/workspace/job_logs.txt",
        )

        # 4. Test SCRIPT_DIR helpers and custom JOB_FILE / JOB_LOGS from arbitrary CWD
        custom_job_file = os.path.join(self.test_dir, "custom_job.yaml")
        with open(custom_job_file, "w", encoding="utf-8") as f:
            f.write(SAMPLE_JOB_YAML)

        custom_job_logs = os.path.join(self.test_dir, "logs", "custom_job_logs.txt")

        runner_script = os.path.join(self.test_dir, "run_portability_test.sh")
        with open(runner_script, "w", encoding="utf-8") as f:
            f.write(
                "#!/bin/bash\n"
                "set -e\n"
                f'SCRIPT_DIR="{cloud_build_dir}"\n'
                'JOB_FILE="${JOB_FILE:-/workspace/job.yaml}"\n'
                'JOB_LOGS="${JOB_LOGS:-/workspace/job_logs.txt}"\n'
                'mkdir -p "$(dirname "$JOB_LOGS")"\n'
                'if [ -f "$JOB_FILE" ]; then\n'
                '    JOB_NAME=$(grep -m 1 -E \'^ *name:\' "$JOB_FILE" | '
                'awk \'{print $2}\' | tr -d \'"\' | tr -d "\'")\n'
                'fi\n'
                'echo "JOB_NAME=$JOB_NAME"\n'
                'ACCUMULATED_EXCLUDE_ZONES=""\n'
                'if [ -f "$JOB_FILE" ]; then\n'
                '    ACCUMULATED_EXCLUDE_ZONES=$(python3 '
                '"${SCRIPT_DIR}/update_job_exclude_zones.py" '
                '--extract --file "$JOB_FILE" 2>/dev/null || true)\n'
                'fi\n'
                'echo "INITIAL_EXCLUDE=$ACCUMULATED_EXCLUDE_ZONES"\n'
                'python3 "${SCRIPT_DIR}/update_job_exclude_zones.py" '
                '--inject --file "$JOB_FILE" --zones "us-west1-b us-central1-a"\n'
                'echo "resource exhausted" > "$JOB_LOGS"\n'
                'bash "${SCRIPT_DIR}/check_retriable_error.sh" "$JOB_LOGS"\n'
            )

        env = dict(os.environ, JOB_FILE=custom_job_file, JOB_LOGS=custom_job_logs)
        run_res = subprocess.run(
            ["bash", runner_script],
            cwd=self.test_dir,
            env=env,
            capture_output=True,
            text=True,
            check=True,
        )
        self.assertIn("JOB_NAME=ml-a3-ultragpu-onspot-slurm-123456", run_res.stdout)
        self.assertIn("INITIAL_EXCLUDE=", run_res.stdout)
        self.assertTrue(os.path.exists(custom_job_logs))

        # Verify custom_job_file was correctly updated
        with open(custom_job_file, "r", encoding="utf-8") as f:
            parsed = yaml.safe_load(f)
        runner = next(
            c
            for c in parsed["spec"]["template"]["spec"]["containers"]
            if c["name"] == "runner"
        )
        entry = next((e for e in runner["env"] if e["name"] == "EXCLUDE_ZONES"), None)
        self.assertIsNotNone(entry)
        self.assertEqual(entry["value"], "us-west1-b us-central1-a")

    def test_update_job_exclude_zones_with_preceding_comment(self):
        """Comment directly above EXCLUDE_ZONES must not leak into previous env item."""
        commented_job = """\
apiVersion: batch/v1
kind: Job
spec:
  template:
    spec:
      containers:
      - name: runner
        image: gcr.io/runner:latest
        env:
        - name: REQUIRED_FILESTORE_TIER
          value: "BASIC_SSD"
        # Exclude us-central1 zones to avoid contention.
        - name: EXCLUDE_ZONES
          value: "us-central1-a us-central1-b"
"""
        job_file = os.path.join(self.test_dir, "commented_job.yaml")
        with open(job_file, "w", encoding="utf-8") as f:
            f.write(commented_job)

        res = subprocess.run(
            ["python3", UPDATE_SCRIPT, "--extract", "--file", job_file],
            capture_output=True,
            text=True,
            check=True,
        )
        self.assertEqual(res.stdout.strip(), "us-central1-a us-central1-b")

        subprocess.run(
            [
                "python3",
                UPDATE_SCRIPT,
                "--inject",
                "--file",
                job_file,
                "--zones",
                "us-central1-a us-central1-b us-west1-a",
            ],
            check=True,
        )
        with open(job_file, "r", encoding="utf-8") as f:
            parsed = yaml.safe_load(f)
        env_map = {
            e["name"]: e["value"]
            for e in parsed["spec"]["template"]["spec"]["containers"][0]["env"]
        }
        self.assertEqual(env_map["REQUIRED_FILESTORE_TIER"], "BASIC_SSD")
        self.assertEqual(
            env_map["EXCLUDE_ZONES"], "us-central1-a us-central1-b us-west1-a"
        )

        # Inverted key order with an inline comment between value: and name: still works.
        inverted_commented = """\
apiVersion: batch/v1
kind: Job
spec:
  template:
    spec:
      containers:
      - name: runner
        image: gcr.io/runner:latest
        env:
        - value: "us-east1-b"
          # comment inside same item
          name: EXCLUDE_ZONES
"""
        inv_file = os.path.join(self.test_dir, "inverted_commented.yaml")
        with open(inv_file, "w", encoding="utf-8") as f:
            f.write(inverted_commented)
        res_inv = subprocess.run(
            ["python3", UPDATE_SCRIPT, "--extract", "--file", inv_file],
            capture_output=True,
            text=True,
            check=True,
        )
        self.assertEqual(res_inv.stdout.strip(), "us-east1-b")

    def _run_find_available_zone(
        self,
        zones,
        extra_env,
        locations=None,
        quotas=None,
        pools=None,
        locations_stderr="",
        locations_rc=0,
        quotas_stderr="",
        quotas_rc=0,
        pools_stderr="",
        pools_rc=0,
    ):
        """Run find_available_zone.sh with a stubbed gcloud binary."""
        case_dir = tempfile.mkdtemp(dir=self.test_dir)
        bin_dir = os.path.join(case_dir, "bin")
        os.makedirs(bin_dir)

        zones_file = os.path.join(case_dir, "zones.txt")
        loc_file = os.path.join(case_dir, "locations.txt")
        loc_err = os.path.join(case_dir, "locations.err")
        quota_file = os.path.join(case_dir, "quotas.json")
        quota_err = os.path.join(case_dir, "quotas.err")
        pools_file = os.path.join(case_dir, "pools.json")
        pools_err = os.path.join(case_dir, "pools.err")
        log_file = os.path.join(case_dir, "gcloud.log")

        with open(zones_file, "w", encoding="utf-8") as f:
            f.write("\n".join(zones) + "\n")
        with open(loc_file, "w", encoding="utf-8") as f:
            if locations:
                f.write("\n".join(locations) + "\n")
        with open(loc_err, "w", encoding="utf-8") as f:
            f.write(locations_stderr)
        with open(quota_file, "w", encoding="utf-8") as f:
            json.dump(quotas or [], f)
        with open(quota_err, "w", encoding="utf-8") as f:
            f.write(quotas_stderr)
        with open(pools_file, "w", encoding="utf-8") as f:
            json.dump(pools or [], f)
        with open(pools_err, "w", encoding="utf-8") as f:
            f.write(pools_stderr)

        gcloud_stub = os.path.join(bin_dir, "gcloud")
        with open(gcloud_stub, "w", encoding="utf-8") as f:
            f.write(
                f"""#!/bin/bash
printf '%s\\n' "$*" >> "{log_file}"
case "$*" in
  "storage cat "*)
    cat "{zones_file}"
    ;;
  "netapp locations list "*)
    [[ -s "{loc_err}" ]] && cat "{loc_err}" >&2
    cat "{loc_file}"
    exit {locations_rc}
    ;;
  "beta quotas info list "*)
    [[ -s "{quota_err}" ]] && cat "{quota_err}" >&2
    cat "{quota_file}"
    exit {quotas_rc}
    ;;
  "netapp storage-pools list "*)
    [[ -s "{pools_err}" ]] && cat "{pools_err}" >&2
    cat "{pools_file}"
    exit {pools_rc}
    ;;
  "compute instances bulk create "*)
    exit 0
    ;;
  "compute instances list "*)
    echo "test-123456-01"
    ;;
  "compute instances delete "*)
    exit 0
    ;;
  *)
    echo "unexpected gcloud call: $*" >&2
    exit 1
    ;;
esac
"""
            )
        os.chmod(gcloud_stub, 0o755)

        repo_dir = os.path.abspath(os.path.join(os.path.dirname(__file__), "../.."))
        script_path = os.path.join(
            repo_dir, "tools", "cloud-build", "find_available_zone.sh"
        )
        env = dict(
            os.environ,
            PATH=f"{bin_dir}:{os.environ['PATH']}",
            PROJECT_ID="test-project",
            BUILD_ID="123456abcdef",
            INSTANCE_PREFIX="test",
            OPTIONS_GCS_PATH="gs://bucket/options.txt",
            NUM_NODES="1",
            MIN_NODES="1",
        )
        for var in (
            "EXCLUDE_ZONES",
            "LUSTRE_EXCLUDE_ZONES",
            "CHECK_FILESTORE",
            "CHECK_LUSTRE",
            "CHECK_NETAPP",
            "REQUIRED_NETAPP_GB",
            "REQUIRED_CPU_QUOTA",
            "CPU_QUOTA_METRIC",
            "ENABLE_SPOT_FALLBACK",
            "PROBE_STANDARD_ONLY",
        ):
            env.pop(var, None)
        env.update(extra_env)
        res = subprocess.run(
            ["bash", script_path],
            env=env,
            capture_output=True,
            text=True,
        )
        gcloud_log = ""
        if os.path.exists(log_file):
            with open(log_file, "r", encoding="utf-8") as f:
                gcloud_log = f.read()
        return res, gcloud_log

    def test_find_available_zone_arm64_image_selection(self):
        """ARM64 probes (t2a/c4a) use debian-12-arm64; x86 probes omit image flags."""
        for machine_type in ("c4a-standard-4", "t2a-standard-4"):
            res, gcloud_log = self._run_find_available_zone(
                zones=["us-central1-a"],
                extra_env={
                    "MACHINE_TYPE": machine_type,
                    "IMAGE_FAMILY": "ignored-family",
                    "IMAGE_PROJECT": "ignored-project",
                },
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertIn("--image-family=debian-12-arm64", gcloud_log)
            self.assertIn("--image-project=debian-cloud", gcloud_log)
            self.assertNotIn("ignored-family", gcloud_log)

        res_x86, log_x86 = self._run_find_available_zone(
            zones=["us-central1-a"],
            extra_env={"MACHINE_TYPE": "n2-standard-2"},
        )
        self.assertEqual(res_x86.returncode, 0, res_x86.stderr)
        self.assertNotIn("--image-family=", log_x86)
        self.assertNotIn("--image-project=", log_x86)

    def test_find_available_zone_netapp_filtering_and_quota(self):
        """NetApp exact-zone filtering, quota math, stderr isolation, and errors."""
        # gcloud netapp locations list emits line-delimited IDs (no .metadata).
        locations = [
            "us-regonly",
            "us-zero-a",
            "us-full-a",
            "us-ok-a",
            "us-ok-b",
        ]
        quotas = [
            {
                "dimensionsInfos": [
                    # Proto3-omitted zero exact match must override fallback.
                    {"dimensions": {"region": "us-zero"}, "details": {}},
                    {
                        "applicableLocations": ["us-zero"],
                        "details": {"value": "20000"},
                    },
                    # Mixed finite and -1 must use conservative finite min (25600).
                    {
                        "dimensions": {"region": "us-full"},
                        "details": {"value": "25600"},
                    },
                    {
                        "dimensions": {"region": "us-full"},
                        "details": {"value": "-1"},
                    },
                    # Sufficient after summing regional + zonal FLEX pools only.
                    {
                        "dimensions": {"region": "us-ok"},
                        "details": {"value": "16384"},
                    },
                ]
            }
        ]
        pools = [
            {
                "name": "projects/p/locations/us-full/storagePools/reg",
                "serviceLevel": "FLEX",
                "capacityGib": "10000",
            },
            {
                "name": "projects/p/locations/us-full-a/storagePools/zonal",
                "serviceLevel": "FLEX",
                "capacityGib": "10000",
            },
            {
                "name": "projects/p/locations/us-ok-b/storagePools/zonal",
                "serviceLevel": "FLEX",
                "capacityGib": "4096",
            },
            {
                "name": "projects/p/locations/us-ok/storagePools/std",
                "serviceLevel": "STANDARD",
                "capacityGib": "50000",
            },
        ]
        res, gcloud_log = self._run_find_available_zone(
            zones=[
                "us-ok-a",
                "us-regonly-a",
                "us-zero-a",
                "us-full-a",
                "us-ok-b",
            ],
            extra_env={
                "MACHINE_TYPE": "n2-standard-2",
                "CHECK_NETAPP": "true",
                "REQUIRED_NETAPP_GB": "6144",
                "EXCLUDE_ZONES": "us-ok-a",
            },
            locations=locations,
            quotas=quotas,
            pools=pools,
            # Stderr warnings on exit 0 must not corrupt stdout IDs or JSON.
            locations_stderr="WARNING: transient location warning\n",
            quotas_stderr="WARNING: beta quota API notice\n",
            pools_stderr="WARNING: The following locations were unreachable: asia-east9\n",
        )
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertIn("Deploying in ZONE: us-ok-b, MODEL: SPOT", res.stdout)
        self.assertIn(
            "Skipping us-regonly-a - NetApp Volumes not available in this zone.",
            res.stdout,
        )
        self.assertIn("for us-zero is explicitly 0", res.stdout)
        self.assertIn(
            "Insufficient NetApp quota (FLEX/FlexStoragePoolCapacityGiBPerRegion) in us-full",
            res.stdout,
        )
        log_lines = gcloud_log.splitlines()
        self.assertEqual(
            log_lines.count(
                "netapp locations list --project=test-project --format=value(locationId)"
            ),
            1,
            gcloud_log,
        )
        self.assertEqual(
            sum(
                1
                for line in log_lines
                if "quotaId=FlexStoragePoolCapacityGiBPerRegion" in line
            ),
            1,
            gcloud_log,
        )
        self.assertEqual(
            sum(1 for line in log_lines if "--location=-" in line),
            1,
            gcloud_log,
        )

        # All-negative quota (-1) represents unlimited capacity.
        res_unlim, _ = self._run_find_available_zone(
            zones=["us-unlim-a"],
            extra_env={
                "MACHINE_TYPE": "n2-standard-2",
                "CHECK_NETAPP": "true",
                "REQUIRED_NETAPP_GB": "6144",
            },
            locations=["us-unlim-a"],
            quotas=[
                {
                    "dimensionsInfos": [
                        {
                            "dimensions": {"region": "us-unlim"},
                            "details": {"value": "-1"},
                        }
                    ]
                }
            ],
        )
        self.assertEqual(res_unlim.returncode, 0, res_unlim.stderr)
        self.assertIn("Deploying in ZONE: us-unlim-a, MODEL: SPOT", res_unlim.stdout)

        # Fail-closed when netapp locations list exits non-zero.
        res_loc_err, _ = self._run_find_available_zone(
            zones=["us-central1-b"],
            extra_env={
                "MACHINE_TYPE": "n2-standard-2",
                "CHECK_NETAPP": "true",
                "REQUIRED_NETAPP_GB": "6144",
            },
            locations_stderr="ERROR: permission denied\n",
            locations_rc=1,
        )
        self.assertEqual(res_loc_err.returncode, 1)
        self.assertIn(
            "ERROR: Failed to fetch available NetApp locations: ERROR: permission denied",
            res_loc_err.stderr,
        )
        self.assertNotIn("Couldn't find a zone to deploy", res_loc_err.stdout + res_loc_err.stderr)

        # Fail-fast when netapp locations list exits 0 with empty output.
        res_loc_empty, _ = self._run_find_available_zone(
            zones=["us-central1-b"],
            extra_env={
                "MACHINE_TYPE": "n2-standard-2",
                "CHECK_NETAPP": "true",
                "REQUIRED_NETAPP_GB": "6144",
            },
            locations=[],
        )
        self.assertEqual(res_loc_empty.returncode, 1)
        self.assertIn("ERROR: No NetApp locations returned.", res_loc_empty.stderr)
        self.assertNotIn(
            "Couldn't find a zone to deploy",
            res_loc_empty.stdout + res_loc_empty.stderr,
        )

        # Fail-open with WARN when quota or storage-pools API fails.
        res_quota_err, _ = self._run_find_available_zone(
            zones=["us-central1-b"],
            extra_env={
                "MACHINE_TYPE": "n2-standard-2",
                "CHECK_NETAPP": "true",
                "REQUIRED_NETAPP_GB": "6144",
            },
            locations=["us-central1-b"],
            quotas_stderr="ERROR: quota backend down\n",
            quotas_rc=1,
        )
        self.assertEqual(res_quota_err.returncode, 0, res_quota_err.stderr)
        self.assertIn("WARN: Failed to fetch NetApp quota info", res_quota_err.stderr)
        self.assertIn("Deploying in ZONE: us-central1-b, MODEL: SPOT", res_quota_err.stdout)

        res_pools_err, _ = self._run_find_available_zone(
            zones=["us-central1-b"],
            extra_env={
                "MACHINE_TYPE": "n2-standard-2",
                "CHECK_NETAPP": "true",
                "REQUIRED_NETAPP_GB": "6144",
            },
            locations=["us-central1-b"],
            quotas=[
                {
                    "dimensionsInfos": [
                        {
                            "applicableLocations": ["us-central1"],
                            "details": {"value": "25600"},
                        }
                    ]
                }
            ],
            pools_stderr="ERROR: pools backend down\n",
            pools_rc=1,
        )
        self.assertEqual(res_pools_err.returncode, 0, res_pools_err.stderr)
        self.assertIn("WARN: Failed to list NetApp storage pools", res_pools_err.stderr)
        self.assertIn("Deploying in ZONE: us-central1-b, MODEL: SPOT", res_pools_err.stdout)

    def test_find_available_zone_probe_standard_only(self):
        """PROBE_STANDARD_ONLY=true skips SPOT and probes STANDARD directly."""
        res, gcloud_log = self._run_find_available_zone(
            zones=["us-central1-a"],
            extra_env={
                "MACHINE_TYPE": "g2-standard-4",
                "PROBE_STANDARD_ONLY": "true",
                "ENABLE_SPOT_FALLBACK": "true",
            },
        )
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertIn("Deploying in ZONE: us-central1-a, MODEL: STANDARD", res.stdout)
        self.assertIn("--provisioning-model=STANDARD", gcloud_log)
        self.assertIn("--on-host-maintenance=TERMINATE", gcloud_log)
        self.assertNotIn("--provisioning-model=SPOT", gcloud_log)

        for build_name in ("ml-gke.yaml", "ml-gke-e2e.yaml"):
            _, job_cfg = self._render_build_job_yaml(build_name)
            runner = next(
                c
                for c in job_cfg["spec"]["template"]["spec"]["containers"]
                if c["name"] == "runner"
            )
            runner_env = {e["name"]: e["value"] for e in runner["env"]}
            self.assertEqual(runner_env.get("PROBE_STANDARD_ONLY"), "true", build_name)
            self.assertNotIn("ENABLE_SPOT_FALLBACK", runner_env, build_name)

    def test_gke_storage_build_pinned_to_us_central1_b(self):
        """gke-storage.yaml stays pinned to pre-existing pools in us-central1-b."""
        _, job_cfg = self._render_build_job_yaml("gke-storage.yaml")
        self.assertEqual(job_cfg["metadata"]["name"], "gke-storage-0d6ef4")

        runner = next(
            c
            for c in job_cfg["spec"]["template"]["spec"]["containers"]
            if c["name"] == "runner"
        )
        runner_env = {e["name"]: e["value"] for e in runner["env"]}
        self.assertNotIn("OPTIONS_GCS_PATH", runner_env)
        runner_script = runner["args"][0]
        syntax_res = subprocess.run(
            ["bash", "-n"],
            input=runner_script,
            capture_output=True,
            text=True,
        )
        self.assertEqual(syntax_res.returncode, 0, syntax_res.stderr)
        self.assertNotIn("wait_for_available_zone.sh", runner_script)
        self.assertIn(
            "gcloud compute storage-pools describe test-pool-balanced "
            "--project=test-project --zone=us-central1-b",
            runner_script,
        )
        self.assertIn(
            "gcloud compute storage-pools describe test-pool-throughput "
            "--project=test-project --zone=us-central1-b",
            runner_script,
        )
        self.assertIn(
            "--extra-vars=\"hyperdisk_balanced_pool=test-pool-balanced "
            "hyperdisk_throughput_pool=test-pool-throughput\"",
            runner_script,
        )

    def test_gke_managed_hyperdisk_pins_system_node_pool(self):
        """gke-managed-hyperdisk.yaml pins system pool type and single zone."""
        _, job_cfg = self._render_build_job_yaml("gke-managed-hyperdisk.yaml")
        self.assertEqual(job_cfg["metadata"]["name"], "gke-managed-hyperdisk-0d6ef4")

        runner = next(
            c
            for c in job_cfg["spec"]["template"]["spec"]["containers"]
            if c["name"] == "runner"
        )
        runner_env = {e["name"]: e["value"] for e in runner["env"]}
        self.assertEqual(runner_env.get("REQUIRED_CPU_QUOTA"), "10")
        self.assertEqual(runner_env.get("CPU_QUOTA_METRIC"), "N2D_CPUS")

        runner_script = runner["args"][0]
        syntax_res = subprocess.run(
            ["bash", "-n"],
            input=runner_script,
            capture_output=True,
            text=True,
        )
        self.assertEqual(syntax_res.returncode, 0, syntax_res.stderr)

        # Execute the rendered inline PyYAML edit against a temp copy of the blueprint.
        match = re.search(
            r"python3 -c '\n(.*?)\n' \"\$SG_EXAMPLE\"",
            runner_script,
            re.DOTALL,
        )
        self.assertIsNotNone(match, "Inline PyYAML rewrite not found")
        repo_dir = os.path.abspath(os.path.join(os.path.dirname(__file__), "../.."))
        src_bp = os.path.join(repo_dir, "examples", "gke-managed-hyperdisk.yaml")
        tmp_bp = os.path.join(self.test_dir, "gke-managed-hyperdisk.yaml")
        shutil.copyfile(src_bp, tmp_bp)

        subprocess.run(
            ["python3", "-c", match.group(1), tmp_bp],
            check=True,
            capture_output=True,
            text=True,
        )
        with open(tmp_bp, "r", encoding="utf-8") as f:
            updated_bp = yaml.safe_load(f)
        gke_cluster = next(
            m
            for g in updated_bp["deployment_groups"]
            for m in g["modules"]
            if m["id"] == "gke_cluster"
        )
        self.assertEqual(
            gke_cluster["settings"]["system_node_pool_machine_type"],
            "n2d-standard-4",
        )
        self.assertEqual(
            gke_cluster["settings"]["system_node_pool_zones"],
            ["$(vars.zone)"],
        )

    def test_update_job_lustre_exclude_zones_independent_from_exclude_zones(self):
        """Test --env-var LUSTRE_EXCLUDE_ZONES does not collide with EXCLUDE_ZONES."""
        job_file = os.path.join(self.test_dir, "job.yaml")
        with open(job_file, "w", encoding="utf-8") as f:
            f.write(SAMPLE_JOB_YAML)

        subprocess.run(
            [
                "python3",
                UPDATE_SCRIPT,
                "--inject",
                "--file",
                job_file,
                "--zones",
                "us-central1-b",
                "--env-var",
                "EXCLUDE_ZONES",
            ],
            check=True,
        )
        subprocess.run(
            [
                "python3",
                UPDATE_SCRIPT,
                "--inject",
                "--file",
                job_file,
                "--zones",
                "us-central1-a us-central1-c",
                "--env-var",
                "LUSTRE_EXCLUDE_ZONES",
            ],
            check=True,
        )

        res_compute = subprocess.run(
            ["python3", UPDATE_SCRIPT, "--extract", "--file", job_file],
            capture_output=True,
            text=True,
            check=True,
        )
        self.assertEqual(res_compute.stdout.strip(), "us-central1-b")

        res_lustre = subprocess.run(
            [
                "python3",
                UPDATE_SCRIPT,
                "--extract",
                "--file",
                job_file,
                "--env-var",
                "LUSTRE_EXCLUDE_ZONES",
            ],
            capture_output=True,
            text=True,
            check=True,
        )
        self.assertEqual(res_lustre.stdout.strip(), "us-central1-a us-central1-c")

    def _run_find_available_zone_with_mock(self, extra_env):
        """Run find_available_zone.sh with mocked gcloud/jq in a temp bin dir."""
        repo_dir = os.path.abspath(os.path.join(os.path.dirname(__file__), "../.."))
        find_script = os.path.join(repo_dir, "tools", "cloud-build", "find_available_zone.sh")

        mock_bin = os.path.join(self.test_dir, "mock_bin")
        os.makedirs(mock_bin, exist_ok=True)
        gcloud_mock = os.path.join(mock_bin, "gcloud")
        with open(gcloud_mock, "w", encoding="utf-8") as f:
            f.write(
                """#!/bin/bash
if [[ -n "${GCLOUD_CALL_LOG:-}" ]]; then
    echo "$*" >> "${GCLOUD_CALL_LOG}"
fi
if [[ "$1 $2" == "storage cat" ]]; then
    if [[ "$3" == *"lustre"* ]]; then
        if [[ "${LUSTRE_GCS_MOCK_CONTENT+x}" == "x" ]]; then
            printf "%b" "${LUSTRE_GCS_MOCK_CONTENT}"
        else
            printf "europe-west1-b\\nus-west3-a\\nus-central1-a\\nus-central1-b\\nus-central1-c\\n"
        fi
    else
        if [[ "${COMPUTE_GCS_MOCK_CONTENT+x}" == "x" ]]; then
            printf "%b" "${COMPUTE_GCS_MOCK_CONTENT}"
        else
            printf "europe-west1-b\\nus-west3-b\\nus-central1-b\\n"
        fi
    fi
elif [[ "$1 $2 $3" == "lustre locations list" ]]; then
    if [[ "${LUSTRE_GCS_MOCK_CONTENT+x}" == "x" ]]; then
        printf "%b" "${LUSTRE_GCS_MOCK_CONTENT}"
    else
        printf "europe-west1-b\\nus-west3-a\\nus-central1-a\\nus-central1-b\\nus-central1-c\\n"
    fi
elif [[ "$1 $2 $3" == "compute instances bulk" ]]; then
    zone=""
    for arg in "$@"; do
        if [[ "$arg" == --zone=* ]]; then
            zone="${arg#--zone=}"
        fi
    done
    if [[ " ${VM_BULK_FAIL_ZONES:-} " == *" ${zone} "* ]]; then
        echo "ERROR: (gcloud.compute.instances.bulk-create) RESOURCE_EXHAUSTED: no capacity" >&2
        exit 1
    fi
    exit 0
elif [[ "$1 $2 $3" == "compute instances list" ]]; then
    echo "test-123456-01"
    echo "test-123456-02"
elif [[ "$1 $2 $3" == "compute instances delete" ]]; then
    exit 0
elif [[ "$1 $2 $3 $4" == "compute tpus tpu-vm create" ]]; then
    zone=""
    for arg in "$@"; do
        if [[ "$arg" == --zone=* ]]; then
            zone="${arg#--zone=}"
        fi
    done
    if [[ " ${TPU_CREATE_FAIL_ZONES:-} " == *" ${zone} "* ]]; then
        echo "ERROR: (gcloud.compute.tpus.tpu-vm.create) {\\\"code\\\": 8, \\\"message\\\": \\\"RESOURCE_EXHAUSTED: no capacity\\\"}" >&2
        exit 1
    fi
    exit 0
elif [[ "$1 $2 $3 $4" == "compute tpus tpu-vm list" ]]; then
    zone=""
    for arg in "$@"; do
        if [[ "$arg" == --zone=* ]]; then
            zone="${arg#--zone=}"
        fi
    done
    if [[ " ${TPU_CREATE_FAIL_ZONES:-} " == *" ${zone} "* ]]; then
        exit 0
    fi
    echo "test-123456-01"
elif [[ "$1 $2 $3 $4" == "compute tpus tpu-vm delete" ]]; then
    exit 0
elif [[ "$1 $2 $3" == "compute machine-types describe" ]]; then
    zone=""
    for arg in "$@"; do
        if [[ "$arg" == --zone=* ]]; then
            zone="${arg#--zone=}"
        fi
    done
    if [[ " ${UNAVAILABLE_SUPPORT_ZONES:-} " == *" ${zone} "* ]]; then
        echo "ERROR: (gcloud.compute.machine-types.describe) Could not fetch resource: - The resource 'projects/test-proj/zones/${zone}/machineTypes/$4' was not found" >&2
        exit 1
    elif [[ " ${SUPPORT_PROJECT_NOT_FOUND_ZONES:-} " == *" ${zone} "* ]]; then
        echo "ERROR: (gcloud.compute.machine-types.describe) Could not fetch resource: - The resource 'projects/bad-proj' was not found" >&2
        exit 1
    elif [[ " ${SUPPORT_DESCRIBE_TRANSIENT_ERROR_ZONES:-} " == *" ${zone} "* ]]; then
        echo "ERROR: (gcloud.compute.machine-types.describe) API rate limit exceeded" >&2
        exit 1
    fi
    echo "$4"
elif [[ "$1 $2 $3" == "beta quotas info" ]]; then
    # us-west3-a: 18000, us-central1-a/c: 36000, us-west3-b/europe-west1-b: 0
    # us-central1-b defaults to 0 unless US_CENTRAL1_B_LUSTRE_QUOTA is set
    cat <<JSON
[
  {
    "dimensionsInfos": [
      {"dimensions": {"zone": "europe-west1-b"}, "details": {"value": "0"}},
      {"dimensions": {"zone": "us-west3-b"}, "details": {"value": "0"}},
      {"dimensions": {"zone": "us-west3-a"}, "details": {"value": "18000"}},
      {"dimensions": {"zone": "us-central1-a"}, "details": {"value": "${US_CENTRAL1_A_LUSTRE_QUOTA:-36000}"}},
      {"dimensions": {"zone": "us-central1-b"}, "details": {"value": "${US_CENTRAL1_B_LUSTRE_QUOTA:-0}"}},
      {"dimensions": {"zone": "us-central1-c"}, "details": {"value": "${US_CENTRAL1_C_LUSTRE_QUOTA:-36000}"}}
    ]
  }
]
JSON
elif [[ "$1 $2 $3" == "lustre instances list" ]]; then
    echo "[]"
fi
"""
            )
        os.chmod(gcloud_mock, 0o755)

        env = dict(os.environ)
        for var in (
            "PROVISIONING_MODEL",
            "ZONE",
            "LUSTRE_ONLY",
            "DECOUPLE_LUSTRE_ZONE",
            "LUSTRE_OPTIONS_GCS_PATH",
            "EXCLUDE_ZONES",
            "LUSTRE_EXCLUDE_ZONES",
        ):
            env.pop(var, None)
        env["PATH"] = f"{mock_bin}:{env['PATH']}"
        env.update(
            {
                "PROJECT_ID": "test-proj",
                "BUILD_ID": "1234567890",
                "INSTANCE_PREFIX": "test",
                "MACHINE_TYPE": "a4-highgpu-8g",
                "NUM_NODES": "2",
                "MIN_NODES": "2",
                "CHECK_LUSTRE": "true",
                "DECOUPLE_LUSTRE_ZONE": "true",
                "REQUIRED_LUSTRE_GB": "18000",
                "OPTIONS_GCS_PATH": "gs://bucket/compute.txt",
            }
        )
        env.update(extra_env)

        cmd = (
            f'set -e -u -o pipefail; source "{find_script}"; '
            'echo "OUT_ZONE=${ZONE}"; '
            'echo "OUT_LUSTRE_ZONE=${LUSTRE_ZONE:-}"; '
            'echo "OUT_PROVISIONING_MODEL=${PROVISIONING_MODEL:-}"'
        )
        return subprocess.run(
            ["bash", "-c", cmd],
            env=env,
            capture_output=True,
            text=True,
            check=True,
        )

    def test_decoupled_lustre_zone_skips_region_without_lustre_and_selects_cross_zone(self):
        """Compute zone with 0 Lustre quota uses another zone in same region."""
        # europe-west1-b has 0 Lustre across the whole region -> skipped.
        # us-west3-b has 0 Lustre in us-west3-b, but us-west3-a has 18000 -> picked!
        res = self._run_find_available_zone_with_mock({})
        self.assertIn("OUT_ZONE=us-west3-b", res.stdout)
        self.assertIn("OUT_LUSTRE_ZONE=us-west3-a", res.stdout)

    def test_decoupled_lustre_exclude_zones_preserves_compute_zone(self):
        """LUSTRE_EXCLUDE_ZONES skips excluded Lustre zone without dropping compute zone."""
        res = self._run_find_available_zone_with_mock(
            {
                "EXCLUDE_ZONES": "europe-west1-b us-west3-b",
                "LUSTRE_EXCLUDE_ZONES": "us-central1-a",
            }
        )
        self.assertIn("OUT_ZONE=us-central1-b", res.stdout)
        self.assertIn("OUT_LUSTRE_ZONE=us-central1-c", res.stdout)

    def test_lustre_only_mode_keeps_fixed_compute_zone(self):
        """LUSTRE_ONLY=true keeps fixed ZONE and selects LUSTRE_ZONE in same region."""
        res = self._run_find_available_zone_with_mock(
            {
                "LUSTRE_ONLY": "true",
                "ZONE": "us-central1-c",
                "LUSTRE_EXCLUDE_ZONES": "us-central1-a",
            }
        )
        self.assertIn("OUT_ZONE=us-central1-c", res.stdout)
        self.assertIn("OUT_LUSTRE_ZONE=us-central1-c", res.stdout)
        self.assertIn("OUT_PROVISIONING_MODEL=\n", res.stdout)
        self.assertNotIn("MODEL: SPOT", res.stdout)

    def test_lustre_only_mode_preserves_standard_provisioning_model(self):
        """LUSTRE_ONLY=true preserves incoming PROVISIONING_MODEL=STANDARD."""
        res = self._run_find_available_zone_with_mock(
            {
                "LUSTRE_ONLY": "true",
                "ZONE": "us-central1-c",
                "PROVISIONING_MODEL": "STANDARD",
                "LUSTRE_EXCLUDE_ZONES": "us-central1-a",
            }
        )
        self.assertIn("OUT_ZONE=us-central1-c", res.stdout)
        self.assertIn("OUT_LUSTRE_ZONE=us-central1-c", res.stdout)
        self.assertIn("OUT_PROVISIONING_MODEL=STANDARD\n", res.stdout)
        self.assertIn("MODEL: STANDARD", res.stdout)

    def test_same_zone_preferred_for_lustre_over_earlier_zone_in_list(self):
        """When compute ZONE itself has Lustre quota, prefer it over earlier zones in the region."""
        res = self._run_find_available_zone_with_mock(
            {
                "EXCLUDE_ZONES": "europe-west1-b us-west3-b",
                "US_CENTRAL1_B_LUSTRE_QUOTA": "18000",
            }
        )
        self.assertIn("OUT_ZONE=us-central1-b", res.stdout)
        self.assertIn("OUT_LUSTRE_ZONE=us-central1-b", res.stdout)

    def test_lustre_precheck_runs_before_compute_capacity_check(self):
        """Regions without Lustre availability skip compute bulk probing."""
        call_log = os.path.join(self.test_dir, "gcloud_calls.log")
        res = self._run_find_available_zone_with_mock({"GCLOUD_CALL_LOG": call_log})
        self.assertIn("OUT_ZONE=us-west3-b", res.stdout)

        with open(call_log, "r", encoding="utf-8") as f:
            calls = f.read()

        # europe-west1-b has 0 Lustre across europe-west1, so compute bulk probing must not run there.
        self.assertNotIn("--zone=europe-west1-b", calls)
        # us-west3 has Lustre in us-west3-a, so compute bulk probing does run for us-west3-b.
        self.assertIn("--zone=us-west3-b", calls)

    def _run_submit_script_e2e(self, job_yaml_content, attempt1_log_content):
        """Run submit_and_monitor_kueue_job.sh end-to-end with mocked monitor/CLI."""
        repo_dir = os.path.abspath(os.path.join(os.path.dirname(__file__), "../.."))
        cb_dir = os.path.join(repo_dir, "tools", "cloud-build")

        script_dir = os.path.join(self.test_dir, "scripts")
        mock_bin = os.path.join(self.test_dir, "mock_bin")
        os.makedirs(script_dir, exist_ok=True)
        os.makedirs(mock_bin, exist_ok=True)

        for fname in (
            "submit_and_monitor_kueue_job.sh",
            "check_retriable_error.sh",
            "update_job_exclude_zones.py",
        ):
            shutil.copy(os.path.join(cb_dir, fname), os.path.join(script_dir, fname))
            os.chmod(os.path.join(script_dir, fname), 0o755)

        attempt_file = os.path.join(self.test_dir, "attempt_count")
        with open(attempt_file, "w", encoding="utf-8") as f:
            f.write("0\n")
        log_payload_file = os.path.join(self.test_dir, "attempt1_payload.log")
        with open(log_payload_file, "w", encoding="utf-8") as f:
            f.write(attempt1_log_content)

        monitor_mock = os.path.join(script_dir, "monitor_kueue_job.sh")
        with open(monitor_mock, "w", encoding="utf-8") as f:
            f.write(
                f"""#!/bin/bash
COUNT=0
if [ -f "{attempt_file}" ]; then
    COUNT=$(cat "{attempt_file}")
fi
COUNT=$((COUNT + 1))
echo "$COUNT" > "{attempt_file}"
if [ "$COUNT" -eq 1 ]; then
    cat "{log_payload_file}"
    exit 1
fi
echo "Attempt 2 succeeded"
exit 0
"""
            )
        os.chmod(monitor_mock, 0o755)

        for cli in ("gcloud", "kubectl"):
            cli_path = os.path.join(mock_bin, cli)
            with open(cli_path, "w", encoding="utf-8") as f:
                f.write("#!/bin/bash\nexit 0\n")
            os.chmod(cli_path, 0o755)

        job_file = os.path.join(self.test_dir, "job.yaml")
        job_logs = os.path.join(self.test_dir, "job_logs.txt")
        with open(job_file, "w", encoding="utf-8") as f:
            f.write(job_yaml_content)

        env = dict(os.environ)
        env["PATH"] = f"{mock_bin}:{env['PATH']}"
        env.update(
            {
                "JOB_FILE": job_file,
                "JOB_LOGS": job_logs,
                "MAX_RETRIES": "2",
                "RETRY_DELAY": "0",
            }
        )

        res = subprocess.run(
            ["bash", os.path.join(script_dir, "submit_and_monitor_kueue_job.sh"), "test-job", "123456"],
            env=env,
            capture_output=True,
            text=True,
            check=True,
        )
        with open(job_file, "r", encoding="utf-8") as f:
            updated_job = yaml.safe_load(f)
        runner = next(
            c
            for c in updated_job["spec"]["template"]["spec"]["containers"]
            if c["name"] == "runner"
        )
        env_map = {e["name"]: e["value"] for e in runner.get("env", [])}
        return res, env_map

    def test_lustre_only_mode_without_check_lustre_set(self):
        """LUSTRE_ONLY=true still loads Lustre zones even when CHECK_LUSTRE is false."""
        res = self._run_find_available_zone_with_mock(
            {
                "CHECK_LUSTRE": "false",
                "LUSTRE_ONLY": "true",
                "ZONE": "us-central1-c",
                "LUSTRE_EXCLUDE_ZONES": "us-central1-a",
            }
        )
        self.assertIn("OUT_ZONE=us-central1-c", res.stdout)
        self.assertIn("OUT_LUSTRE_ZONE=us-central1-c", res.stdout)

    def test_lustre_only_mode_fails_fast_without_gcloud_calls(self):
        """LUSTRE_ONLY=true validates ZONE before any gcloud call (LUSTRE_OPTIONS_GCS_PATH is optional)."""
        call_log = os.path.join(self.test_dir, "gcloud_failfast.log")
        with self.assertRaises(subprocess.CalledProcessError) as ctx:
            self._run_find_available_zone_with_mock(
                {
                    "GCLOUD_CALL_LOG": call_log,
                    "LUSTRE_ONLY": "true",
                }
            )
        self.assertIn("ZONE must be set when LUSTRE_ONLY=true", ctx.exception.stderr)
        self.assertFalse(os.path.exists(call_log))

    def test_lustre_options_gcs_path_optional_override(self):
        """Optional LUSTRE_OPTIONS_GCS_PATH overrides gcloud lustre locations list."""
        call_log = os.path.join(self.test_dir, "gcloud_override.log")
        res = self._run_find_available_zone_with_mock(
            {
                "GCLOUD_CALL_LOG": call_log,
                "LUSTRE_ONLY": "true",
                "ZONE": "us-central1-c",
                "LUSTRE_OPTIONS_GCS_PATH": "gs://bucket/lustre.txt",
            }
        )
        self.assertIn("OUT_ZONE=us-central1-c", res.stdout)
        self.assertIn("OUT_LUSTRE_ZONE=us-central1-c", res.stdout)
        with open(call_log, "r", encoding="utf-8") as f:
            calls = f.read()
        self.assertIn("storage cat gs://bucket/lustre.txt", calls)
        self.assertNotIn("lustre locations list", calls)

    def test_submit_script_e2e_routes_lustre_exhaustion_without_excluding_compute_zone(self):
        """E2E: Lustre stockout adds LUSTRE_EXCLUDE_ZONES without adding EXCLUDE_ZONES."""
        attempt1_log = (
            "Deploying in ZONE: us-central1-b\n"
            "LUSTRE_ZONE: us-central1-a\n"
            "module.homefs.google_lustre_instance.lustre_instance: Creating...\n"
            "Error: Error creating Instance: googleapi: Error 400: "
            "resource exhausted: not enough resources available to fulfill the request in us-central1-a\n"
            "  with module.homefs.google_lustre_instance.lustre_instance,\n"
        )
        res, env_map = self._run_submit_script_e2e(SAMPLE_JOB_YAML, attempt1_log)
        self.assertIn("Job succeeded!", res.stdout)
        self.assertEqual(env_map.get("LUSTRE_EXCLUDE_ZONES"), "us-central1-a")
        self.assertNotIn("EXCLUDE_ZONES", env_map)

    def test_submit_script_e2e_routes_compute_resource_exhausted_to_exclude_zones(self):
        """E2E: Non-Lustre resource exhausted error routes exact failed zone to EXCLUDE_ZONES."""
        attempt1_log = (
            "Deploying in ZONE: us-central1-b\n"
            "LUSTRE_ZONE: us-central1-a\n"
            "google_compute_instance_from_template.worker: Creating...\n"
            "Error: Error creating Instance: googleapi: Error 400: "
            "resource exhausted: not enough resources available to fulfill the request in us-central1-c\n"
        )
        res, env_map = self._run_submit_script_e2e(SAMPLE_JOB_YAML, attempt1_log)
        self.assertIn("Job succeeded!", res.stdout)
        self.assertEqual(env_map.get("EXCLUDE_ZONES"), "us-central1-c")
        self.assertNotIn("LUSTRE_EXCLUDE_ZONES", env_map)

    def test_submit_script_e2e_earlier_lustre_success_does_not_misclassify_compute_failure(self):
        """E2E: Earlier Lustre creation logs must not hijack a later compute stockout."""
        attempt1_log = (
            "Deploying in ZONE: us-central1-b\n"
            "LUSTRE_ZONE: us-central1-a\n"
            "module.homefs.google_lustre_instance.lustre_instance: Creating...\n"
            "module.homefs.google_lustre_instance.lustre_instance: Creation complete after 3m10s\n"
            "module.slurm_controller.google_compute_instance.controller: Creating...\n"
            "module.slurm_controller.google_compute_instance.controller: Creation complete after 20s\n"
            "module.slurm_login.google_compute_instance.login: Creating...\n"
            "module.slurm_login.google_compute_instance.login: Creation complete after 15s\n"
            "module.nodeset.google_compute_region_instance_group_manager.rigm: Creating...\n"
            "Error: ZONE_RESOURCE_POOL_EXHAUSTED: not enough resources in us-central1-b\n"
            "  with module.nodeset.google_compute_region_instance_group_manager.rigm,\n"
        )
        res, env_map = self._run_submit_script_e2e(SAMPLE_JOB_YAML, attempt1_log)
        self.assertIn("Job succeeded!", res.stdout)
        self.assertEqual(env_map.get("EXCLUDE_ZONES"), "us-central1-b")
        self.assertNotIn("LUSTRE_EXCLUDE_ZONES", env_map)

    def test_submit_script_e2e_adjacent_lustre_creation_complete_does_not_misclassify_compute_failure(self):
        """E2E: Lustre Creation complete right before compute stockout routes to EXCLUDE_ZONES."""
        attempt1_log = (
            "Deploying in ZONE: us-central1-b\n"
            "LUSTRE_ZONE: us-central1-a\n"
            "module.homefs.google_lustre_instance.lustre_instance: Creation complete after 3m10s\n"
            "module.nodeset.google_compute_region_instance_group_manager.rigm: Creating...\n"
            "Error: ZONE_RESOURCE_POOL_EXHAUSTED: not enough resources in us-central1-b\n"
            "  with module.nodeset.google_compute_region_instance_group_manager.rigm,\n"
        )
        res, env_map = self._run_submit_script_e2e(SAMPLE_JOB_YAML, attempt1_log)
        self.assertIn("Job succeeded!", res.stdout)
        self.assertEqual(env_map.get("EXCLUDE_ZONES"), "us-central1-b")
        self.assertNotIn("LUSTRE_EXCLUDE_ZONES", env_map)

    def test_submit_script_e2e_multiline_lustre_error_matches_with_clause(self):
        """E2E: Multi-line wrapped Lustre Error block matches 'with ... google_lustre_instance'."""
        attempt1_log = (
            "Deploying in ZONE: us-central1-b\n"
            "LUSTRE_ZONE: us-central1-a\n"
            "Error: Error waiting for creating Instance: Error code 8, message:\n"
            "resource exhausted: not enough resources available to fulfill the request in us-central1-a\n"
            "Details:\n"
            "  internal limit reached\n"
            "  @type: type.googleapis.com/google.rpc.ErrorInfo\n"
            "  reason: LUSTRE_CAP_REACHED\n"
            "  domain: lustre.googleapis.com\n"
            "  help token: xyz\n"
            "  request id: 12345\n"
            "  zone: us-central1-a\n"
            "  with module.homefs.google_lustre_instance.lustre_instance,\n"
        )
        res, env_map = self._run_submit_script_e2e(SAMPLE_JOB_YAML, attempt1_log)
        self.assertIn("Job succeeded!", res.stdout)
        self.assertEqual(env_map.get("LUSTRE_EXCLUDE_ZONES"), "us-central1-a")
        self.assertNotIn("EXCLUDE_ZONES", env_map)

    def test_submit_script_e2e_skips_exclude_zones_when_lustre_only_true(self):
        """E2E: When LUSTRE_ONLY=true, generic stockout fallback does not inject EXCLUDE_ZONES."""
        job_yaml = """apiVersion: batch/v1
kind: Job
metadata:
  name: test-job
spec:
  template:
    spec:
      containers:
      - name: runner
        env:
        - name: LUSTRE_ONLY
          value: "true"
        - name: ZONE
          value: "us-central1-b"
"""
        attempt1_log = (
            "Deploying in ZONE: us-central1-b\n"
            "Error: ZONE_RESOURCE_POOL_EXHAUSTED: generic capacity error\n"
        )
        res, env_map = self._run_submit_script_e2e(job_yaml, attempt1_log)
        self.assertIn("Job succeeded!", res.stdout)
        self.assertNotIn("EXCLUDE_ZONES", env_map)

    def test_submit_script_routes_lustre_exhaustion_to_lustre_exclude_zones(self):
        """Verify submit_and_monitor_kueue_job.sh separates Lustre vs compute exclusions."""
        repo_dir = os.path.abspath(os.path.join(os.path.dirname(__file__), "../.."))
        submit_script = os.path.join(
            repo_dir, "tools", "cloud-build", "submit_and_monitor_kueue_job.sh"
        )
        with open(submit_script, "r", encoding="utf-8") as f:
            content = f.read()

        self.assertIn("--env-var LUSTRE_EXCLUDE_ZONES", content)
        self.assertIn("ACCUMULATED_LUSTRE_EXCLUDE_ZONES", content)

    def test_support_machine_type_skips_zone_missing_required_vm_before_probe(self):
        """Zones lacking REQUIRED_SUPPORT_MACHINE_TYPE skip compute/Lustre probing."""
        call_log = os.path.join(self.test_dir, "gcloud_support_calls.log")
        res = self._run_find_available_zone_with_mock(
            {
                "GCLOUD_CALL_LOG": call_log,
                "EXCLUDE_ZONES": "europe-west1-b",
                "REQUIRED_SUPPORT_MACHINE_TYPE": "c2-standard-4",
                "UNAVAILABLE_SUPPORT_ZONES": "us-west3-b",
                "US_CENTRAL1_B_LUSTRE_QUOTA": "18000",
            }
        )
        self.assertIn("OUT_ZONE=us-central1-b", res.stdout)
        self.assertIn("OUT_LUSTRE_ZONE=us-central1-b", res.stdout)
        self.assertIn(
            "Skipping us-west3-b - Machine type c2-standard-4 is not available in us-west3-b.",
            res.stdout,
        )
        with open(call_log, "r", encoding="utf-8") as f:
            calls = f.read()
        before_us_central1 = calls.split("--zone=us-central1-b")[0]
        self.assertNotRegex(calls, r"compute instances bulk create.*--zone=us-west3-b")
        self.assertNotIn("beta quotas info", before_us_central1)

    def test_support_machine_type_fails_open_on_transient_gcloud_error(self):
        """Transient machine-types describe failures warn and fail-open."""
        res = self._run_find_available_zone_with_mock(
            {
                "EXCLUDE_ZONES": "europe-west1-b",
                "REQUIRED_SUPPORT_MACHINE_TYPE": "c2-standard-4",
                "SUPPORT_DESCRIBE_TRANSIENT_ERROR_ZONES": "us-west3-b",
            }
        )
        self.assertIn("WARN: Could not verify machine type c2-standard-4 in us-west3-b", res.stdout)
        self.assertIn("OUT_ZONE=us-west3-b", res.stdout)
        self.assertIn("OUT_LUSTRE_ZONE=us-west3-a", res.stdout)

    def test_ml_tpu_dynamic_builds_require_c2_standard_4(self):
        """Dynamic TPU Slurm builds using c2-standard-4 set REQUIRED_SUPPORT_MACHINE_TYPE."""
        repo_dir = os.path.abspath(os.path.join(os.path.dirname(__file__), "../.."))
        for fname in (
            "ml-tpu-v5e-onspot-slurm.yaml",
            "ml-tpu-v5p-onspot-slurm.yaml",
            "ml-tpu-v6e-onspot-slurm.yaml",
        ):
            build_path = os.path.join(
                repo_dir, "tools", "cloud-build", "daily-tests", "builds", fname
            )
            with open(build_path, "r", encoding="utf-8") as f:
                content = f.read()
            self.assertIn("machine_type: c2-standard-4", content)
            self.assertIn("- name: REQUIRED_SUPPORT_MACHINE_TYPE", content)
            self.assertIn('value: "c2-standard-4"', content)

    def test_select_lustre_zone_strips_whitespace_and_cr(self):
        """Leading/trailing spaces, tabs, and CR on selected Lustre zone still match cleanly."""
        res = self._run_find_available_zone_with_mock(
            {
                "LUSTRE_ONLY": "true",
                "ZONE": "us-central1-c",
                "LUSTRE_EXCLUDE_ZONES": "us-central1-c",
                "LUSTRE_GCS_MOCK_CONTENT": "  us-central1-a \t\r\n   us-central1-c   \n",
            }
        )
        self.assertIn("OUT_ZONE=us-central1-c", res.stdout)
        self.assertIn("OUT_LUSTRE_ZONE=us-central1-a", res.stdout)

    def test_lustre_only_mode_fails_fast_when_no_non_excluded_candidates_remain(self):
        """LUSTRE_ONLY=true exits fatally without retry message when all Lustre zones are excluded."""
        with self.assertRaises(subprocess.CalledProcessError) as ctx:
            self._run_find_available_zone_with_mock(
                {
                    "LUSTRE_ONLY": "true",
                    "ZONE": "us-central1-c",
                    "LUSTRE_EXCLUDE_ZONES": "us-central1-a,us-central1-b,us-central1-c",
                }
            )
        self.assertIn("No non-excluded Managed Lustre candidate zones remain", ctx.exception.stderr)
        self.assertNotIn("Couldn't find a zone to deploy", ctx.exception.stderr)

    def test_lustre_only_mode_retries_on_lustre_quota_failure(self):
        """LUSTRE_ONLY=true still emits Couldn't find a zone to deploy on transient quota failure."""
        with self.assertRaises(subprocess.CalledProcessError) as ctx:
            self._run_find_available_zone_with_mock(
                {
                    "LUSTRE_ONLY": "true",
                    "ZONE": "us-central1-c",
                    "US_CENTRAL1_A_LUSTRE_QUOTA": "0",
                    "US_CENTRAL1_B_LUSTRE_QUOTA": "0",
                    "US_CENTRAL1_C_LUSTRE_QUOTA": "0",
                }
            )
        self.assertIn("Couldn't find a zone to deploy", ctx.exception.stderr)

    def test_dynamic_mode_whitespace_only_lustre_gcs_fails_fast(self):
        """Whitespace-only Lustre zones list triggers immediate empty-list error."""
        with self.assertRaises(subprocess.CalledProcessError) as ctx:
            self._run_find_available_zone_with_mock(
                {
                    "LUSTRE_OPTIONS_GCS_PATH": "gs://bucket/lustre.txt",
                    "LUSTRE_GCS_MOCK_CONTENT": "   \t\r\n  \n",
                }
            )
        self.assertIn("No valid Managed Lustre zones found", ctx.exception.stderr)
        self.assertNotIn("Couldn't find a zone to deploy", ctx.exception.stderr)

    def test_check_vm_capacity_suppresses_resource_exhausted_output(self):
        """check_vm_capacity suppresses raw RESOURCE_EXHAUSTED stderr via shared helper."""
        res = self._run_find_available_zone_with_mock(
            {
                "CHECK_LUSTRE": "false",
                "COMPUTE_GCS_MOCK_CONTENT": "us-central1-a\nus-central1-b\n",
                "VM_BULK_FAIL_ZONES": "us-central1-a",
            }
        )
        self.assertIn("OUT_ZONE=us-central1-b", res.stdout)
        self.assertIn("Insufficient VM capacity for bulk create in us-central1-a", res.stdout)
        self.assertNotIn("RESOURCE_EXHAUSTED", res.stderr)

    def test_dynamic_mode_static_elimination_fails_fast_without_lock_hold(self):
        """Dynamic builds eliminated statically before any quota/capacity probe fail fast."""
        with self.assertRaises(subprocess.CalledProcessError) as ctx:
            self._run_find_available_zone_with_mock(
                {
                    "COMPUTE_GCS_MOCK_CONTENT": "us-central1-b\n",
                    "LUSTRE_EXCLUDE_ZONES": "us-central1-a,us-central1-b,us-central1-c",
                }
            )
        self.assertIn("eliminated before reaching any quota or capacity probe", ctx.exception.stderr)
        self.assertNotIn("Couldn't find a zone to deploy", ctx.exception.stderr)

    def test_check_tpu_capacity_suppresses_capacity_error_output(self):
        """check_tpu_capacity suppresses raw RESOURCE_EXHAUSTED stderr on skipped zones."""
        res = self._run_find_available_zone_with_mock(
            {
                "MACHINE_TYPE": "tpu",
                "TPU_RUNTIME_VERSION": "v2-alpha-tpuv5-lite",
                "ACCELERATOR_TYPE": "v5litepod-4",
                "CHECK_LUSTRE": "false",
                "COMPUTE_GCS_MOCK_CONTENT": "us-central1-a\nus-central1-b\n",
                "TPU_CREATE_FAIL_ZONES": "us-central1-a",
            }
        )
        self.assertIn("OUT_ZONE=us-central1-b", res.stdout)
        self.assertIn("Insufficient TPU capacity in us-central1-a", res.stdout)
        self.assertNotIn("RESOURCE_EXHAUSTED", res.stderr)

    def test_support_machine_type_fails_open_on_project_not_found(self):
        """Non-machineType 'not found' errors fail-open instead of skipping all zones."""
        res = self._run_find_available_zone_with_mock(
            {
                "REQUIRED_SUPPORT_MACHINE_TYPE": "c2-standard-4",
                "SUPPORT_PROJECT_NOT_FOUND_ZONES": "us-central1-b",
                "EXCLUDE_ZONES": "europe-west1-b us-west3-b",
            }
        )
        self.assertIn("OUT_ZONE=us-central1-b", res.stdout)
        self.assertIn("WARN: Could not verify machine type c2-standard-4", res.stdout)

    def test_submit_script_e2e_filestore_homefs_exhaustion_routes_to_exclude_zones(self):
        """E2E: Filestore exhaustion under module.homefs routes to EXCLUDE_ZONES, not Lustre."""
        attempt1_log = (
            "Deploying in ZONE: us-central1-b\n"
            "Error: Error waiting for creating Instance: Error code 8, message: "
            "RESOURCE_EXHAUSTED: not enough resources available\n"
            "  with module.homefs.google_filestore_instance.filestore_instance,\n"
        )
        res, env_map = self._run_submit_script_e2e(SAMPLE_JOB_YAML, attempt1_log)
        self.assertIn("Job succeeded!", res.stdout)
        self.assertEqual(env_map.get("EXCLUDE_ZONES"), "us-central1-b")
        self.assertNotIn("LUSTRE_EXCLUDE_ZONES", env_map)

    def test_submit_script_e2e_grpc_resource_exhausted_underscore_routes_to_lustre(self):
        """E2E: Pure uppercase RESOURCE_EXHAUSTED with google_lustre_instance routes to Lustre."""
        attempt1_log = (
            "Deploying in ZONE: us-central1-b\n"
            "LUSTRE_ZONE: us-central1-a\n"
            "Error: RESOURCE_EXHAUSTED: quota limit reached\n"
            "  with module.lustrefs.google_lustre_instance.lustre,\n"
        )
        res, env_map = self._run_submit_script_e2e(SAMPLE_JOB_YAML, attempt1_log)
        self.assertIn("Job succeeded!", res.stdout)
        self.assertEqual(env_map.get("LUSTRE_EXCLUDE_ZONES"), "us-central1-a")
        self.assertNotIn("EXCLUDE_ZONES", env_map)

    def test_submit_script_e2e_lustre_does_not_have_enough_resources_available(self):
        """E2E: Lustre 'does not have enough resources available' routes only to LUSTRE_EXCLUDE_ZONES."""
        attempt1_log = (
            "Deploying in ZONE: us-central1-b\n"
            "LUSTRE_ZONE: us-central1-a\n"
            "Error: googleapi: Error 400: The zone 'projects/p/zones/us-central1-a' "
            "does not have enough resources available to fulfill the request.\n"
            "  with module.homefs.google_lustre_instance.lustre_instance,\n"
        )
        res, env_map = self._run_submit_script_e2e(SAMPLE_JOB_YAML, attempt1_log)
        self.assertIn("Job succeeded!", res.stdout)
        self.assertEqual(env_map.get("LUSTRE_EXCLUDE_ZONES"), "us-central1-a")
        self.assertNotIn("EXCLUDE_ZONES", env_map)

    def test_submit_script_e2e_compute_error_before_lustre_routes_both_without_bleed(self):
        """E2E: Compute exhaustion before Lustre stockout does not bleed compute zone into Lustre."""
        attempt1_log = (
            "Deploying in ZONE: us-central1-b\n"
            "LUSTRE_ZONE: us-central1-a\n"
            "Error: Error creating Instance: googleapi: Error 400: "
            "RESOURCE_EXHAUSTED: not enough resources available to fulfill the request in us-central1-b\n"
            "  with module.nodeset.google_compute_instance.worker,\n"
            "\n"
            "Error: Lustre stockout during provisioning\n"
            "  with module.homefs.google_lustre_instance.lustre_instance,\n"
        )
        res, env_map = self._run_submit_script_e2e(SAMPLE_JOB_YAML, attempt1_log)
        self.assertIn("Job succeeded!", res.stdout)
        self.assertEqual(env_map.get("LUSTRE_EXCLUDE_ZONES"), "us-central1-a")
        self.assertEqual(env_map.get("EXCLUDE_ZONES"), "us-central1-b")

    def test_submit_script_e2e_lustre_zone_resource_pool_exhausted_routes_to_lustre(self):
        """E2E: Lustre ZONE_RESOURCE_POOL_EXHAUSTED routes to LUSTRE_EXCLUDE_ZONES."""
        attempt1_log = (
            "Deploying in ZONE: us-central1-b\n"
            "LUSTRE_ZONE: us-central1-a\n"
            "Error: ZONE_RESOURCE_POOL_EXHAUSTED: no capacity available\n"
            "  with module.homefs.google_lustre_instance.lustre_instance,\n"
        )
        res, env_map = self._run_submit_script_e2e(SAMPLE_JOB_YAML, attempt1_log)
        self.assertIn("Job succeeded!", res.stdout)
        self.assertEqual(env_map.get("LUSTRE_EXCLUDE_ZONES"), "us-central1-a")
        self.assertNotIn("EXCLUDE_ZONES", env_map)

    def test_submit_script_e2e_parallel_lustre_and_compute_errors_exclude_both(self):
        """E2E: Parallel Lustre and compute stockouts exclude both unless LUSTRE_ONLY=true."""
        attempt1_log = (
            "Deploying in ZONE: us-central1-b\n"
            "LUSTRE_ZONE: us-central1-a\n"
            "Error: Error creating Instance: googleapi: Error 400: "
            "RESOURCE_EXHAUSTED: not enough resources available to fulfill the request in us-central1-a\n"
            "  with module.homefs.google_lustre_instance.lustre_instance,\n"
            "Error: Error creating Instance: googleapi: Error 400: "
            "RESOURCE_EXHAUSTED: not enough resources available to fulfill the request in us-central1-b\n"
            "  with module.nodeset.google_compute_instance.worker,\n"
        )
        res, env_map = self._run_submit_script_e2e(SAMPLE_JOB_YAML, attempt1_log)
        self.assertIn("Job succeeded!", res.stdout)
        self.assertEqual(env_map.get("LUSTRE_EXCLUDE_ZONES"), "us-central1-a")
        self.assertEqual(env_map.get("EXCLUDE_ZONES"), "us-central1-b")

        lustre_only_job = SAMPLE_JOB_YAML.replace(
            '        - name: BUILD_ID\n          value: "123456"',
            '        - name: BUILD_ID\n          value: "123456"\n'
            '        - name: LUSTRE_ONLY\n          value: "true"\n'
            '        - name: ZONE\n          value: "us-central1-b"',
        )
        res_only, env_only = self._run_submit_script_e2e(lustre_only_job, attempt1_log)
        self.assertIn("Job succeeded!", res_only.stdout)
        self.assertEqual(env_only.get("LUSTRE_EXCLUDE_ZONES"), "us-central1-a")
        self.assertNotIn("EXCLUDE_ZONES", env_only)

    def test_submit_script_e2e_awk_timestamps_boxed_unclosed_and_non_capacity(self):
        """E2E: awk handles RFC3339 timestamps, boxed lines, unclosed Error:, and non-capacity Lustre."""
        # 1. RFC3339 timestamps + ANSI CSI + boxed │/╵ around Warning: & Lustre Error:
        boxed_log = (
            "2026-04-01T12:00:00Z Deploying in ZONE: us-central1-b\n"
            "2026-04-01T12:00:01Z LUSTRE_ZONE: us-central1-a\n"
            "2026-04-01T12:00:02Z \033[33m│\033[0m Warning: Ignore stockout in warning\n"
            "2026-04-01T12:00:02Z \033[33m╵\033[0m\n"
            "2026-04-01T12:00:03Z \033[31m│\033[0m Error: RESOURCE_EXHAUSTED: not enough resources available to fulfill the request in us-central1-a\n"
            "2026-04-01T12:00:03Z │ details: also mention ... in zone/projects should not wipe zone\n"
            "2026-04-01T12:00:03Z │   with module.homefs.google_lustre_instance.lustre,\n"
            "2026-04-01T12:00:04Z \033[31m╵\033[0m\n"
        )
        res_boxed, env_boxed = self._run_submit_script_e2e(SAMPLE_JOB_YAML, boxed_log)
        self.assertIn("Job succeeded!", res_boxed.stdout)
        self.assertEqual(env_boxed.get("LUSTRE_EXCLUDE_ZONES"), "us-central1-a")
        self.assertNotIn("EXCLUDE_ZONES", env_boxed)

        # 2. Unclosed compute Error: + trailing google_lustre_instance: Destroying... must not route to Lustre
        unclosed_log = (
            "Deploying in ZONE: us-central1-b\n"
            "LUSTRE_ZONE: us-central1-a\n"
            "Error: RESOURCE_EXHAUSTED: not enough resources available to fulfill the request in us-central1-b\n"
            "  with module.nodeset.google_compute_instance.worker,\n"
            "module.homefs.google_lustre_instance.lustre: Destroying...\n"
        )
        res_unclosed, env_unclosed = self._run_submit_script_e2e(SAMPLE_JOB_YAML, unclosed_log)
        self.assertIn("Job succeeded!", res_unclosed.stdout)
        self.assertEqual(env_unclosed.get("EXCLUDE_ZONES"), "us-central1-b")
        self.assertNotIn("LUSTRE_EXCLUDE_ZONES", env_unclosed)

        # 3. Non-capacity google_lustre_instance error after compute exhaustion
        non_cap_lustre_log = (
            "Deploying in ZONE: us-central1-b\n"
            "LUSTRE_ZONE: us-central1-a\n"
            "Error: ZONE_RESOURCE_POOL_EXHAUSTED: compute pool exhausted\n"
            "  with module.nodeset.google_compute_instance.worker,\n"
            "╵\n"
            "Error: Permission denied deleting volume\n"
            "  with module.homefs.google_lustre_instance.lustre,\n"
            "╵\n"
        )
        res_non_cap, env_non_cap = self._run_submit_script_e2e(SAMPLE_JOB_YAML, non_cap_lustre_log)
        self.assertIn("Job succeeded!", res_non_cap.stdout)
        self.assertEqual(env_non_cap.get("EXCLUDE_ZONES"), "us-central1-b")
        self.assertNotIn("LUSTRE_EXCLUDE_ZONES", env_non_cap)

        # 4. Triage report summary after boxed Lustre stockout must not exclude healthy compute ZONE
        triage_log = (
            "Deploying in ZONE: us-central1-b\n"
            "LUSTRE_ZONE: us-central1-a\n"
            "│ Error: RESOURCE_EXHAUSTED: " + ("x" * 1000) + " "
            "resource exhausted: not enough resources available to fulfill the request in us-central1-a\n"
            "│   with module.homefs.google_lustre_instance.lustre,\n"
            "╵\n"
            "TASK [Print Triage Report]\n"
            "TRIAGE AGENT SUMMARY: Managed Lustre hit resource exhausted stockout in us-central1-a.\n"
            "LUSTRE_ZONE: us-east1-d\n"
            "Deploying in ZONE: us-east1-b\n"
            "PLAY RECAP\n"
        )
        res_triage, env_triage = self._run_submit_script_e2e(SAMPLE_JOB_YAML, triage_log)
        self.assertIn("Job succeeded!", res_triage.stdout)
        self.assertEqual(env_triage.get("LUSTRE_EXCLUDE_ZONES"), "us-central1-a")
        self.assertNotIn("EXCLUDE_ZONES", env_triage)

        # 5. Multiple matches after a long prefix in last_resource_zone must pick the last zone cleanly
        multi_zone_log = (
            "Deploying in ZONE: us-central1-b\n"
            "LUSTRE_ZONE: us-central1-a\n"
            "│ Error: " + ("p" * 1000) + " "
            "resource exhausted: not enough resources available to fulfill the request in us-central1-a "
            "and resource exhausted: not enough resources available to fulfill the request in us-central1-c\n"
            "│   with module.homefs.google_lustre_instance.lustre,\n"
            "╵\n"
        )
        res_multi, env_multi = self._run_submit_script_e2e(SAMPLE_JOB_YAML, multi_zone_log)
        self.assertIn("Job succeeded!", res_multi.stdout)
        self.assertEqual(env_multi.get("LUSTRE_EXCLUDE_ZONES"), "us-central1-c")
        self.assertNotIn("EXCLUDE_ZONES", env_multi)

    def test_inject_lustre_zone_helper_and_build_yamls(self):
        """inject_lustre_zone.sh validates zone, ignores comments, and is used by all 9 ml-*.yaml builds."""
        repo_dir = os.path.abspath(os.path.join(os.path.dirname(__file__), "../.."))
        inject_script = os.path.join(repo_dir, "tools", "cloud-build", "inject_lustre_zone.sh")

        bp_file = os.path.join(self.test_dir, "bp.yaml")
        with open(bp_file, "w", encoding="utf-8") as f:
            f.write(
                "# Example: remote_mount: lustrefs\n"
                "vars:\n  remote_mount: lustrefs\n  lustre_size_gib: 18000\n"
            )

        subprocess.run(["bash", inject_script, bp_file, "us-central1-a"], check=True)
        with open(bp_file, "r", encoding="utf-8") as f:
            updated = f.read()
        self.assertIn("  remote_mount: lustrefs\n  zone: us-central1-a\n", updated)

        res_empty = subprocess.run(
            ["bash", inject_script, bp_file, ""],
            capture_output=True,
            text=True,
        )
        self.assertNotEqual(res_empty.returncode, 0)
        self.assertIn("ERROR: LUSTRE_ZONE not found", res_empty.stderr)

        for bad_zone in ("examples/foo/bp.yaml", "us-central1-a&extra", "us-central1-a\nextra-line"):
            res_bad = subprocess.run(
                ["bash", inject_script, bp_file, bad_zone],
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(res_bad.returncode, 0)
            self.assertIn("ERROR: Invalid LUSTRE_ZONE format", res_bad.stderr)

        for fname in (
            "ml-a3-highgpu-onspot-slurm.yaml",
            "ml-a3-megagpu-onspot-slurm-ubuntu.yaml",
            "ml-a3-ultragpu-onspot-slurm.yaml",
            "ml-a4-highgpu-onspot-slurm.yaml",
            "ml-a4x-highgpu-slurm.yaml",
            "ml-tpu-v5e-onspot-slurm.yaml",
            "ml-tpu-v5p-onspot-slurm.yaml",
            "ml-tpu-v6e-onspot-slurm.yaml",
            "ml-tpu7x-onspot-slurm.yaml",
        ):
            build_path = os.path.join(
                repo_dir, "tools", "cloud-build", "daily-tests", "builds", fname
            )
            with open(build_path, "r", encoding="utf-8") as f:
                content = f.read()
            self.assertIn('tools/cloud-build/inject_lustre_zone.sh "\\$$BLUEPRINT" "\\$$LUSTRE_ZONE"', content)
            self.assertIn("- name: DECOUPLE_LUSTRE_ZONE", content)
            self.assertNotIn("LUSTRE_OPTIONS_GCS_PATH", content)
            self.assertNotIn("Failed to inject LUSTRE_ZONE", content)

    def test_update_job_exclude_zones_validates_env_var_and_escapes_value(self):
        """update_job_exclude_zones.py rejects invalid env_var names and JSON-escapes values."""
        import importlib.util

        spec = importlib.util.spec_from_file_location("update_job_exclude_zones", UPDATE_SCRIPT)
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)

        for bad_name in ("BAD-NAME", "FOO\nbar", "1INVALID", ""):
            with self.assertRaises(ValueError):
                mod.update_job_yaml(SAMPLE_JOB_YAML, "us-central1-a", env_var=bad_name)

        _, updated_yaml = mod.update_job_yaml(
            SAMPLE_JOB_YAML, 'us-central1-a "quoted"\nline2', env_var="LUSTRE_EXCLUDE_ZONES"
        )
        parsed = yaml.safe_load(updated_yaml)
        runner = next(
            c for c in parsed["spec"]["template"]["spec"]["containers"] if c["name"] == "runner"
        )
        env_map = {e["name"]: e["value"] for e in runner["env"]}
        self.assertEqual(env_map["LUSTRE_EXCLUDE_ZONES"], 'us-central1-a "quoted"\nline2')

    def test_wait_for_available_zone_disables_xtrace_and_escapes_exports(self):
        """wait_for_available_zone.sh disables xtrace and uses printf '%q' for exports."""
        repo_dir = os.path.abspath(os.path.join(os.path.dirname(__file__), "../.."))
        wait_script = os.path.join(
            repo_dir, "tools", "cloud-build", "wait_for_available_zone.sh"
        )
        with open(wait_script, "r", encoding="utf-8") as f:
            content = f.read()
        self.assertIn("\t\tset +x\n\t\tsource /workspace/tools/cloud-build/find_available_zone.sh", content)
        self.assertIn("printf 'export ZONE=%q\\n'", content)
        self.assertIn("printf 'export LUSTRE_ZONE=%q\\n'", content)
        self.assertIn("printf 'export PROVISIONING_MODEL=%q\\n'", content)

        export_file = os.path.join(self.test_dir, "zone_export.sh")
        probe = 'SPOT "custom" $LITERAL_TOKEN'
        res = subprocess.run(
            [
                "bash",
                "-c",
                'printf \'export PROVISIONING_MODEL=%q\\n\' "$1" > "$2"; '
                'source "$2"; printf "%s" "$PROVISIONING_MODEL"',
                "_",
                probe,
                export_file,
            ],
            capture_output=True,
            text=True,
            check=True,
        )
        self.assertEqual(res.stdout, probe)

    def test_filter_zone_options_regional_lustre_without_gcs_sync(self):
        """filter-zone-options.yaml allows regional Lustre for DECOUPLE_LUSTRE_ZONE without managedlustreoptions.txt."""
        repo_dir = os.path.abspath(os.path.join(os.path.dirname(__file__), "../.."))
        filter_yaml = os.path.join(repo_dir, "tools", "cloud-build", "filter-zone-options.yaml")
        with open(filter_yaml, "r", encoding="utf-8") as f:
            doc = yaml.safe_load(f)

        script = doc["steps"][0]["args"][1]
        self.assertNotIn("sync_lustre_options", script)
        script = script.replace("${_GCS_BUCKET}", "gs://hpc-ctk1357").replace("$$", "$")

        work_dir = os.path.join(self.test_dir, "work")
        builds_dir = os.path.join(work_dir, "tools", "cloud-build", "daily-tests", "builds")
        gcs_dir = os.path.join(self.test_dir, "gcs")
        mock_bin = os.path.join(self.test_dir, "filter_mock_bin")
        os.makedirs(builds_dir, exist_ok=True)
        os.makedirs(gcs_dir, exist_ok=True)
        os.makedirs(mock_bin, exist_ok=True)

        with open(os.path.join(builds_dir, "ml-a4-highgpu-onspot-slurm.yaml"), "w", encoding="utf-8") as f:
            f.write(
                "tags:\n- m.managed-lustre\nenv:\n"
                "- name: OPTIONS_GCS_PATH\n  value: \"gs://${OPTIONS_BUCKET}/a4highoptions.txt\"\n"
                "- name: DECOUPLE_LUSTRE_ZONE\n  value: \"true\"\n"
            )
        with open(os.path.join(builds_dir, "pfs-managed-lustre-vm.yaml"), "w", encoding="utf-8") as f:
            f.write(
                "tags:\n- m.managed-lustre\nenv:\n"
                "- name: OPTIONS_GCS_PATH\n  value: \"gs://hpc-ctk1357/exactoptions.txt\"\n"
                "# - name: DECOUPLE_LUSTRE_ZONE\n#   value: \"true\"\n"
                "- name: DECOUPLE_LUSTRE_ZONE\n  value: \"false\"\n"
            )

        with open(os.path.join(gcs_dir, "a4highoptions.txt"), "w", encoding="utf-8") as f:
            f.write("europe-north1-b\nasia-east1-a\n")
        with open(os.path.join(gcs_dir, "exactoptions.txt"), "w", encoding="utf-8") as f:
            f.write("europe-north1-a\neurope-north1-b\n")

        gcloud_mock = os.path.join(mock_bin, "gcloud")
        with open(gcloud_mock, "w", encoding="utf-8") as f:
            f.write(
                f"""#!/bin/bash
if [[ "$1 $2 $3" == "filestore locations list" ]]; then
    printf "europe-north1-b\\n"
elif [[ "$1 $2 $3" == "lustre locations list" ]]; then
    printf "europe-north1-a\\neurope-north1-c\\nus-west3-c\\nus-central1\\n"
elif [[ "$1 $2" == "storage cp" ]]; then
    src="$3"
    dst="$4"
    src="${{src#gs://hpc-ctk1357/}}"
    dst="${{dst#gs://hpc-ctk1357/}}"
    [[ "$src" != /* ]] && [[ -f "{gcs_dir}/$src" ]] && cp "{gcs_dir}/$src" "$dst" && exit 0
    cp "$src" "{gcs_dir}/$dst"
fi
"""
            )
        os.chmod(gcloud_mock, 0o755)

        env = dict(os.environ)
        env["PATH"] = f"{mock_bin}:{env['PATH']}"
        subprocess.run(
            ["bash", "-c", script],
            cwd=work_dir,
            env=env,
            capture_output=True,
            text=True,
            check=True,
        )

        with open(os.path.join(gcs_dir, "a4highoptions.txt"), "r", encoding="utf-8") as f:
            a4_zones = f.read().splitlines()
        with open(os.path.join(gcs_dir, "exactoptions.txt"), "r", encoding="utf-8") as f:
            exact_zones = f.read().splitlines()

        self.assertEqual(a4_zones, ["europe-north1-b"])
        self.assertEqual(exact_zones, ["europe-north1-a"])
        self.assertFalse(os.path.exists(os.path.join(gcs_dir, "managedlustreoptions.txt")))


if __name__ == "__main__":
    unittest.main()
