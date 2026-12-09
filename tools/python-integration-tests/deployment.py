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

import contextlib
import json
import os
import shutil
import signal
import subprocess
import sys
import threading
import uuid
import verify_cluster_director_export
import yaml

class Deployment:
    def __init__(self, blueprint: str):
        self.blueprint_file = blueprint
        self.state_bucket = "daily-tests-tf-state"
        self.project_id = None
        self.workspace = None
        self.username = None
        self.deployment_name = None
        self.blueprint_name = None
        self.zone = None
        self.export_to_cluster_director = False
        self._cd_export_state = None

    def run_command(self, cmd: str, err_msg: str = None) -> subprocess.CompletedProcess:
        res = subprocess.run(cmd, shell=True, universal_newlines=True, check=True,
                         stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        return res

    def parse_blueprint(self, file_path: str):
        with open(file_path, 'r') as file:
            content = yaml.safe_load(file)
        self.zone = content["vars"]["zone"]
        self.blueprint_name = content["blueprint_name"]
        self.export_to_cluster_director = content.get("export_to_cluster_director") is True

    def get_posixAccount_info(self):
        # Extract the username from posixAccounts
        cmd = "gcloud compute os-login describe-profile --format=json"
        result = self.run_command(cmd).stdout
        posixAccounts = json.loads(result)

        for account in posixAccounts.get('posixAccounts', []):
            if 'accountId' in account:
                return account['accountId'], account['username']
        raise RuntimeError(f"Can not find a project in `{cmd}`")

    def generate_uniq_deployment_name(self):
        BUILD_ID = os.environ.get('BUILD_ID')
        prefix = (BUILD_ID if BUILD_ID else str(uuid.uuid4()))[:6]
        return f"{prefix}-{self.blueprint_name}"

    def set_deployment_variables(self):
        self.workspace = os.path.abspath(os.getcwd().strip())
        self.parse_blueprint(self.blueprint_file)
        self.deployment_name = self.generate_uniq_deployment_name()
        self.project_id, self.username = self.get_posixAccount_info()

    def _run_gcluster(self, cmd):
        """Run gcluster in a new session and forward SIGTERM/SIGINT to it.

        A new session prevents interactive Ctrl-C from delivering a duplicate SIGINT.
        Wait for gcluster to flush Terraform state locks, then re-raise the signal
        using the restored handler.
        """
        if threading.current_thread() is not threading.main_thread():
            subprocess.run(cmd, check=True, cwd=self.workspace)
            return

        proc = None
        received_signal = None
        forwarded = False

        def _send(signum):
            nonlocal forwarded
            if proc is not None and proc.poll() is None:
                forwarded = True
                with contextlib.suppress(ProcessLookupError):
                    if signum == signal.SIGINT and hasattr(os, "killpg"):
                        os.killpg(proc.pid, signum)
                    else:
                        proc.send_signal(signum)

        def _forward_signal(signum, _frame):
            nonlocal received_signal
            if received_signal is None:
                received_signal = signum
            _send(signum)

        prev = {
            sig: signal.signal(sig, _forward_signal)
            for sig in (signal.SIGTERM, signal.SIGINT)
            if signal.getsignal(sig) != signal.SIG_IGN
        }
        returncode = None
        try:
            if received_signal is None:
                proc = subprocess.Popen(cmd, cwd=self.workspace, start_new_session=True)
                if received_signal is not None and not forwarded:
                    _send(received_signal)
                returncode = proc.wait()
        finally:
            try:
                if proc is not None and proc.poll() is None:
                    _send(signal.SIGTERM)
                    proc.wait()
            finally:
                for sig, handler in prev.items():
                    signal.signal(sig, handler)

        if received_signal is not None:
            signal.raise_signal(received_signal)

        if returncode != 0:
            code = returncode if returncode is not None else -int(received_signal)
            raise subprocess.CalledProcessError(code, cmd)

    def create_blueprint(self):
        cmd = [
              "./gcluster",
              "create",
              "-l",
              "ERROR",
              self.blueprint_file,
              "--backend-config",
              f"bucket={self.state_bucket}",
              "--vars",
              f"project_id={self.project_id}",
              "--vars",
              f"deployment_name={self.deployment_name}",
              "-w"
          ]

        self._run_gcluster(cmd)

    def compress_blueprint(self):        
        cmd = [
              "tar", 
              "-czf",
              "%s.tgz" % (self.deployment_name),
              "%s" % (self.deployment_name),
          ]

        subprocess.run(cmd, check=True, cwd=self.workspace)

    def upload_deployment(self):
        cmd = [
              "gcloud",
              "storage",
              "cp",
              "%s.tgz" % (self.deployment_name),
              "gs://%s/%s/" % (self.state_bucket, self.deployment_name)
          ]

        subprocess.run(cmd, check=True, cwd=self.workspace)

    def print_download_command(self):
        print("gcloud storage cp gs://%s/%s/%s.tgz ." % (self.state_bucket, self.deployment_name, self.deployment_name))

    def create_deployment_directory(self):
        self.set_deployment_variables()
        self.create_blueprint()
        self.compress_blueprint()
        self.upload_deployment()
        self.print_download_command()

    def deploy(self, create_directory: bool = True):
        if create_directory:
            # Create deployment directory
            self.create_deployment_directory()
        cmd = [
              "./gcluster",
              "deploy",
              self.deployment_name,
              "--auto-approve"
          ]
        if self.export_to_cluster_director is not True:
            cmd.append("--export-to-cluster-director=false")

        self._run_gcluster(cmd)
        if self.export_to_cluster_director is True:
            self._cd_export_state = verify_cluster_director_export.verify_exported(
                os.path.join(self.workspace, self.deployment_name),
                expected_deployment_name=self.deployment_name,
            )

    def destroy(self):
        if not self.workspace or not self.deployment_name:
            return
        depl_path = os.path.join(self.workspace, self.deployment_name)
        if self.export_to_cluster_director is True and self._cd_export_state is None:
            marker_file = verify_cluster_director_export.marker_path(depl_path)
            if os.path.isfile(marker_file):
                try:
                    marker = verify_cluster_director_export.read_marker(depl_path)
                    self._cd_export_state = {
                        "project_id": marker["project_id"],
                        "region": marker["region"],
                        "cluster_name": marker["cluster_name"],
                    }
                except (AssertionError, OSError, ValueError) as err:
                    print(
                        f"Warning: could not read pre-destroy Cluster Director marker {marker_file}: {err}",
                        file=sys.stderr,
                    )

        cmd = [
              "./gcluster",
              "destroy",
              self.deployment_name,
              "--auto-approve"
          ]

        self._run_gcluster(cmd)
        if self.export_to_cluster_director is True and self._cd_export_state:
            verify_cluster_director_export.verify_deleted(
                depl_path,
                project_id=self._cd_export_state["project_id"],
                region=self._cd_export_state["region"],
                cluster_name=self._cd_export_state["cluster_name"],
            )
            self._cd_export_state = None
        tgz_path = os.path.join(self.workspace, f"{self.deployment_name}.tgz")
        if os.path.exists(tgz_path):
            os.remove(tgz_path)
        if os.path.exists(depl_path):
            shutil.rmtree(depl_path)
