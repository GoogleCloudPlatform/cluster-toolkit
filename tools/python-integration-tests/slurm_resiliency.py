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

"""Resiliency test: break a small cluster on purpose and check that it recovers.

    python3 slurm_resiliency.py --blueprint=tools/python-integration-tests/blueprints/slurm-resiliency.yaml
"""

import logging
import subprocess

import ssh
import test
from slurm_test_helpers import cluster_name, compute_instances, open_ssh, try_exec, wait_until

log = logging.getLogger()

# Below SlurmdTimeout (300 s), so a pass means slurmsync found the missing VM, not the timeout.
UNBACKED_NODE_TIMEOUT = 180


class SlurmResiliencyTest(test.SlurmTest):
    def runTest(self):
        controller = open_ssh(f"{cluster_name(self.deployment.deployment_name)}-controller", self.deployment)
        self.addCleanup(controller.close)

        self.vm_deleted_under_running_job()
        self.daemons_restart_after_kill(controller.ssh_client)
        self.jobs_cancelled_during_resume()

    def exec(self, cmd: str) -> str:
        return ssh.exec_and_check(self.ssh_client, cmd)

    def submit(self, args: str) -> str:
        return self.exec(f"sbatch --parsable {args}").strip()

    def job_state(self, job_id: str) -> str:
        return try_exec(self.ssh_client, f"squeue -h -j {job_id} -o %T").strip()

    def wait_running(self, *job_ids: str):
        wait_until(
            lambda: all(self.job_state(j) == "RUNNING" for j in job_ids),
            timeout=900, what=f"jobs {job_ids} to run")

    def cancel_all(self):
        self.exec("scancel --user=$(whoami)")
        wait_until(lambda: not self.exec("squeue -h").strip(), timeout=300, what="an empty queue")

    def vm_deleted_under_running_job(self):
        """A VM deleted under a running job is marked down by slurmsync; other jobs keep running."""
        lost, kept = self.submit("-N 1 --wrap 'sleep 900'"), self.submit("-N 1 --wrap 'sleep 900'")
        self.wait_running(lost, kept)
        node = self.exec(f"squeue -h -j {lost} -o %N").strip()

        log.info(f"Deleting VM {node} of job {lost}")
        subprocess.run(
            ["gcloud", "compute", "instances", "delete", node, f"--zone={self.deployment.zone}",
             f"--project={self.deployment.project_id}", "--quiet"],
            check=True)

        wait_until(
            lambda: "Unbacked instance" in self.exec(f"sinfo -h -N -n {node} -o %E"),
            timeout=UNBACKED_NODE_TIMEOUT, what=f"{node} to be marked down as an unbacked instance", interval=5)
        self.assertEqual(self.job_state(kept), "RUNNING", "the job on the other node did not keep running")
        self.cancel_all()

    def daemons_restart_after_kill(self, controller):
        """slurmctld and slurmdbd come back after SIGKILL, and a running job survives."""
        job = self.submit("-N 1 --wrap 'sleep 900'")
        self.wait_running(job)

        for unit in ("slurmctld", "slurmdbd"):
            log.info(f"Killing {unit}")
            ssh.exec_and_check(controller, f"sudo systemctl kill -s KILL {unit}")

            def restarted() -> bool:
                restarts = try_exec(controller, f"systemctl show {unit} -p NRestarts --value").strip()
                active = try_exec(controller, f"systemctl is-active {unit}").strip()
                return restarts.isdigit() and int(restarts) >= 1 and active == "active"

            wait_until(restarted, timeout=120, what=f"{unit} to restart", interval=5)

        wait_until(lambda: "UP" in try_exec(self.ssh_client, "scontrol ping"), timeout=120, what="slurmctld to answer")
        self.exec("sacctmgr -n show cluster")
        self.assertEqual(self.job_state(job), "RUNNING", "the running job did not survive the restarts")
        self.cancel_all()

    def jobs_cancelled_during_resume(self):
        """Jobs cancelled while their nodes boot leave no VM and no node stuck in a power state."""
        self.submit("--array=1-6 -N 1 --wrap 'sleep 600'")
        wait_until(
            lambda: any(s.endswith("#") for s in self.exec("sinfo -h -o %t").split()),
            timeout=180, what="a node to start powering up", interval=5)
        self.cancel_all()

        wait_until(
            lambda: not compute_instances(self.deployment),
            timeout=1500, what="all compute VMs to be deleted", interval=30)
        # '#' is powering up, '%' is powering down. '%' stays until SuspendTimeout or the next slurmsync run.
        wait_until(
            lambda: not any(s.endswith(("#", "%")) for s in self.exec("sinfo -h -o %t").split()),
            timeout=300, what="no node powering up or down")


if __name__ == "__main__":
    test.slurmtests_main()
