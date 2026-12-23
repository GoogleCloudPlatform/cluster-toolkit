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

"""Helpers shared by the Slurm scale and resiliency tests."""

import logging
import re
import subprocess
import time
from typing import Callable, List

import paramiko

import ssh

log = logging.getLogger()


def cluster_name(deployment_name: str) -> str:
    """Slurm cluster name that the controller module derives from the deployment name."""
    return re.sub(r"^[^a-z]*|[^a-z0-9]", "", deployment_name)[:10]


def open_ssh(hostname: str, deployment) -> ssh.SSHManager:
    """Connect to a VM of the deployment. The caller closes the returned manager.

    SSHManager is a singleton: this replaces its tunnel and client, and clients opened before keep working.
    """
    manager = ssh.SSHManager()
    manager.setup_connection(hostname, deployment.project_id, deployment.zone)
    manager.ssh_client.connect(
        "localhost", manager.local_port, username=deployment.username, pkey=manager.key)
    return manager


def try_exec(client: paramiko.SSHClient, cmd: str) -> str:
    """Run a command and return its output, or an empty string if it fails."""
    try:
        return ssh.exec_and_check(client, cmd)
    except RuntimeError as e:
        log.info(e)
        return ""


def wait_until(check: Callable[[], bool], timeout: int, what: str, interval: int = 10) -> None:
    """Poll check() until it returns True, or fail after timeout seconds."""
    deadline = time.time() + timeout
    while time.time() < deadline:
        if check():
            return
        time.sleep(interval)
    raise AssertionError(f"Timed out after {timeout}s waiting for {what}")


def compute_instances(deployment) -> List[str]:
    """Names of the compute VMs of the cluster. The controller and login nodes are left out."""
    prefix = cluster_name(deployment.deployment_name)
    cmd = [
        "gcloud", "compute", "instances", "list", f"--project={deployment.project_id}",
        f"--filter=name~^{prefix}- AND NOT name~-controller AND NOT name~-slurm-login",
        "--format=value(name)",
    ]
    res = subprocess.run(cmd, text=True, check=True, stdout=subprocess.PIPE)
    return res.stdout.split()
