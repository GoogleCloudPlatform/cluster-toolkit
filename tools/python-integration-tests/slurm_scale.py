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

"""Scale test: a cluster with many nodesets and tens of thousands of defined nodes.

Most nodes stay powered down. The test checks the scale settings of the
blueprint on the running cluster, then starts a few hundred nodes with one
array job. Deploy the blueprint written by gen_scale_blueprint.py:

    python3 gen_scale_blueprint.py --nodesets 900 --output /tmp/slurm-scale.yaml
    python3 slurm_scale.py --blueprint=/tmp/slurm-scale.yaml
"""

import logging
import re

import yaml

import ssh
import test
from slurm_test_helpers import cluster_name, compute_instances, open_ssh, try_exec, wait_until

log = logging.getLogger()

ARRAY_TASKS = 300  # one node each: more NFS clients than the default 8 nfsd threads can serve
NODESET_SOURCE = "community/modules/compute/schedmd-slurm-gcp-v6-nodeset"
CONTROLLER_SOURCE = "community/modules/scheduler/schedmd-slurm-gcp-v6-controller"
# cloud_parameters field -> key in `scontrol show config`
NUMERIC_SETTINGS = {
    "max_array_size": "MaxArraySize",
    "max_job_count": "MaxJobCount",
    "min_job_age": "MinJobAge",
    "resume_rate": "ResumeRate",
}


class SlurmScaleTest(test.SlurmTest):
    def runTest(self):
        modules = self.blueprint_modules()
        nodesets = [m for m in modules if m["source"] == NODESET_SOURCE]
        total_nodes = sum(
            ns["settings"].get("node_count_static", 0) + ns["settings"].get("node_count_dynamic_max", 0)
            for ns in nodesets
        )
        controller_settings = next(m for m in modules if m["source"] == CONTROLLER_SOURCE)["settings"]
        cloud_parameters = controller_settings["cloud_parameters"]

        controller = open_ssh(f"{cluster_name(self.deployment.deployment_name)}-controller", self.deployment)
        self.addCleanup(controller.close)

        # With this many nodesets, controller setup can take longer than the fixed wait after deploy.
        wait_until(lambda: "UP" in try_exec(self.ssh_client, "scontrol ping"), timeout=900, what="slurmctld to answer")
        self.check_slurm_config(cloud_parameters, len(nodesets))
        self.check_controller_files(controller.ssh_client)
        self.check_nodes_and_dry_run(total_nodes)
        self.run_array_job()

    def blueprint_modules(self) -> list:
        with open(self.deployment.blueprint_file) as f:
            blueprint = yaml.safe_load(f)
        return [m for group in blueprint["deployment_groups"] for m in group["modules"]]

    def exec(self, cmd: str) -> str:
        return ssh.exec_and_check(self.ssh_client, cmd)

    def check_slurm_config(self, cloud_parameters: dict, nodesets: int):
        """The cloud_parameters of the blueprint are in the running Slurm config."""
        config = {}
        for line in self.exec("scontrol show config").splitlines():
            key, sep, value = line.partition("=")
            if sep:
                config[key.strip()] = value.strip()

        for field, key in NUMERIC_SETTINGS.items():
            value = int(re.match(r"\d+", config[key]).group())
            self.assertEqual(value, cloud_parameters[field], f"{key} does not match cloud_parameters.{field}")
        self.assertLessEqual(
            set(cloud_parameters["scheduler_parameters"]), set(config["SchedulerParameters"].split(",")))

        # topology_region_switches: one leaf switch per region instead of one per nodeset
        switches = self.exec("scontrol show topology").count("SwitchName=")
        self.assertTrue(0 < switches < nodesets, f"topology has {switches} switches for {nodesets} nodesets")

    def check_controller_files(self, controller):
        """Checks that need files on the controller."""
        # skip_nodeset_lines: no NodeSet lines for regular nodesets
        nodeset_lines = ssh.exec_and_check(
            controller, "sudo grep -c '^NodeSet=' /usr/local/etc/slurm/cloud.conf || true")
        self.assertEqual(int(nodeset_lines), 0, "cloud.conf still has NodeSet lines")

        # setup raises the nfsd threads above the default 8 for this many clients, as its last step
        wait_until(
            lambda: int(ssh.exec_and_check(controller, "sudo cat /proc/fs/nfsd/threads")) > 8,
            timeout=600, what="the nfsd threads to be raised above 8")

    def check_nodes_and_dry_run(self, total_nodes: int):
        """Slurm knows every node, and accepts a job that uses all of them."""
        counts = self.exec("sinfo -h -o %D").split()
        self.assertEqual(sum(int(c) for c in counts), total_nodes)
        self.exec(f"sbatch --test-only -N {total_nodes} --wrap hostname")

    def run_array_job(self):
        """An array job starts one node per task, every task completes, and the nodes are deleted."""
        job_id = self.exec(f"sbatch --parsable --array=1-{ARRAY_TASKS} -N 1 --wrap hostname").strip()
        log.info(f"Submitted array job {job_id}")
        wait_until(lambda: not self.exec("squeue -h").strip(), timeout=3600, what="the array job to finish", interval=30)

        def completed() -> int:
            states = self.exec(f"sacct -j {job_id} -X -n -P -o State").split()
            log.info(f"sacct states: {len(states)} tasks, {states.count('COMPLETED')} completed")
            return states.count("COMPLETED")

        wait_until(lambda: completed() == ARRAY_TASKS, timeout=300, what=f"{ARRAY_TASKS} completed tasks in sacct")
        wait_until(
            lambda: not compute_instances(self.deployment),
            timeout=1800, what="all compute VMs to be deleted", interval=30)


if __name__ == "__main__":
    test.slurmtests_main()
