# Deploying Large-Scale Slurm Clusters

This guide describes how to configure Slurm clusters with thousands of nodes
or nodesets. Apply these settings to your blueprint.

For CPU clusters, see
[`community/examples/slurm-high-throughput/README.md`](../../../community/examples/slurm-high-throughput/README.md).

## 1. Prerequisites and Quotas

Check the following in your target project and region before deploying:

* **Compute and disks:** vCPUs, GPUs, VM instances, instance templates,
  managed instance groups, and boot disk capacity (`SSD_TOTAL_GB` for
  `pd-balanced` and `pd-ssd`; Hyperdisk types have their own quotas).
* **Resource policies:** A4X and A4X Max nodesets with `accelerator_topology`
  create one resource policy per slice. Other nodesets with
  `enable_placement: true` (the default) create at least one per running
  multi-node job. Compare the total with the regional `RESOURCE_POLICIES` quota
  (`gcloud compute regions describe <region>`).
* **Subnetwork ranges:** every node takes one address in each subnetwork it
  attaches to. Make each range in the blueprint larger than the planned node
  count. If the blueprint uses the `vpc` module without `subnetworks`, the
  default primary subnet is a `/24` (252 usable addresses); lower
  `default_primary_subnetwork_size` (for example `11` for a `/20`).
* **Cloud NAT:** `vpc` defaults to `ips_per_nat: 2`. If private nodes pull
  images or packages in parallel, raise `ips_per_nat` (for example `4` to `8`)
  or set `nat_ip_allocate_option: AUTO_ONLY`.
* **Shared storage:** the controller exports `/home` and `/opt/apps` by default
  and raises its `nfsd` threads for large clusters (see section 3). For job I/O
  use Filestore or Managed Lustre, and check the client and performance limits
  of the tier you pick. With controller HA (`enable_backup_controller: true`)
  or `enable_default_mounts: false`, the controller exports neither path: mount
  `/home` from another server, and `/opt/apps` too if you use
  `enable_external_prolog_epilog` or keep scripts there.
* **Remote Terraform state:** set a GCS bucket under
  `terraform_backend_defaults` so the state is not lost with the deployment
  folder.

## 2. Controller, Login, and Scale Settings

Size the controller VM (`machine_type`) for the cluster. The
[CPU scale blueprints](../../../community/examples/slurm-high-throughput/README.md)
use `n2-standard-8` for 800 nodes and `n2-standard-16` for 1,500 nodes.

Login nodes are sized with `machine_type` and `num_instances` on
`schedmd-slurm-gcp-v6-login`.

For production clusters, enable controller HA: `enable_backup_controller: true`,
`controller_state_disk: null`, a shared mount at `/var/spool/slurm`, two
`static_ips`, and `cloudsql` (see
[High Availability](../../../community/modules/scheduler/schedmd-slurm-gcp-v6-controller/README.md#high-availability-ha)).
Use [`slurm-cloudsql-federation`](../../../community/modules/database/slurm-cloudsql-federation/README.md)
for the database.

Key `cloud_parameters` on `schedmd-slurm-gcp-v6-controller` (see the
[controller README](../../../community/modules/scheduler/schedmd-slurm-gcp-v6-controller/README.md)
for full details):

| Setting | When to change it | Notes |
| :--- | :--- | :--- |
| `resume_rate` | Large dynamic scale-ups | Caps nodes powered up per minute (for example `100` to `300`) so boot traffic does not overload NFS or APIs. Default `0` (no limit). See [ResumeRate](../../../community/modules/scheduler/schedmd-slurm-gcp-v6-controller/README.md#resumerate-and-node-resumption). |
| `tree_width` | Message fan-out is unstable as nodes restart with new IPs | Default is `128`. A value at or above the size of the largest partition makes every node talk to the controller directly. Values above `128` are not fully tested and can congest the controller. See [TreeWidth](../../../community/modules/scheduler/schedmd-slurm-gcp-v6-controller/README.md#treewidth-and-node-communication). |
| `scheduler_parameters` | High scheduling load | List written as `SchedulerParameters` (for example `defer`, `bf_continue`, `batch_sched_delay=1`). It replaces the default list (`bf_continue`, `salloc_wait_nodes`, `ignore_prefer_validation`). |
| `topology_region_switches` | Thousands of nodesets | Puts nodes without a known physical host under one switch per region instead of one per nodeset, which shortens `slurmctld` and `slurmd` startup. The scheduler then no longer prefers to keep a multi-node job within one nodeset; leave it off if jobs rely on that. See [Clusters With Many Nodesets](../../../community/modules/scheduler/schedmd-slurm-gcp-v6-controller/README.md#clusters-with-many-nodesets). |
| `skip_nodeset_lines` | Thousands of nodesets | Omits Slurm `NodeSet` lines for regular nodesets so `squeue` / `scontrol` parse faster. Nodeset names can no longer be used as node names in Slurm commands. |
| `max_array_size` | Array index above 1,000 | Must be largest array index + 1 (for example `10001` for `--array=1-10000`). See [Large Job Counts](../../../community/modules/scheduler/schedmd-slurm-gcp-v6-controller/README.md#large-job-counts). |
| `max_job_count` | > 10,000 jobs in memory | Raises `MaxJobCount` (uses more controller RAM). Do not lower or unset on a cluster with jobs, or `slurmctld` can drop jobs above the new limit on restart. |
| `min_job_age` | High job-submission rate | Lower (for example `60` s) so finished job records leave `slurmctld` memory sooner. |

Node boot and shutdown timeouts are set per partition: use `resume_timeout` and
`suspend_timeout` on `schedmd-slurm-gcp-v6-partition`. They override the fields
of the same name in `cloud_parameters`. Keep `resume_timeout` above your
slowest node boot. `compute_startup_scripts_timeout` on the controller limits
each compute startup script.

Example controller block in a blueprint (for HA, add the required HA fields
from the [controller README](../../../community/modules/scheduler/schedmd-slurm-gcp-v6-controller/README.md#example-configuration)):

```yaml
- id: slurm_controller
  source: community/modules/scheduler/schedmd-slurm-gcp-v6-controller
  use: [network, partition, slurm_login]
  settings:
    machine_type: n2-standard-16
    cloud_parameters:
      resume_rate: 300
      max_array_size: 10001
      max_job_count: 100000
      min_job_age: 60
      # Enable these only on clusters with thousands of nodesets:
      # skip_nodeset_lines: true
      # topology_region_switches: true
```

## 3. Built-In Scale Behavior

First-boot controller setup applies two settings automatically:

* **Controller `nfsd` thread scaling:** if the controller exports NFS shares
  to more than 128 configured clients, setup writes
  `/etc/nfs.conf.d/slurm-nfsd.conf` (1 thread per 16 clients, capped at `2048`
  and by host RAM). See
  [Controller NFS Exports](../../../community/modules/scheduler/schedmd-slurm-gcp-v6-controller/README.md#controller-nfs-exports).
* **Daemon auto-restart:** setup installs `90-slurm-restart.conf` for
  `slurmctld`, `slurmdbd`, and `slurmrestd` (`Restart=on-failure`, max 5 starts
  in 300 s). After a crash loop, run `sudo systemctl reset-failed <unit>`
  before manually restarting. See
  [Daemon Auto-Restart](../../../community/modules/scheduler/schedmd-slurm-gcp-v6-controller/README.md#daemon-auto-restart).

These run on first boot only; existing controllers pick them up when the
controller VM is recreated.

## 4. Custom `slurm.conf` Templates

Use a custom `slurm.conf` template only for parameters that `cloud_parameters`
does not expose (such as `MessageTimeout`, `SlurmctldDebug`, `SlurmdDebug` or
`MaxNodeCount`).

1. Copy the default template
   [`modules/slurm_files/etc/slurm.conf.tpl`](../../../community/modules/scheduler/schedmd-slurm-gcp-v6-controller/modules/slurm_files/etc/slurm.conf.tpl)
   (or [`etc/htc-slurm.conf.tpl`](../../../community/modules/scheduler/schedmd-slurm-gcp-v6-controller/etc/htc-slurm.conf.tpl)
   for high-throughput defaults).
2. Edit only the lines **above** the `WARNING: DO NOT MODIFY SECTION BELOW`
   banner. The section below it holds the placeholders and the
   `include cloud.conf` line that the module needs.
3. Pass the template to `schedmd-slurm-gcp-v6-controller` using either:
   * `slurm_conf_tpl`: path to the `.tpl` file. Wrap it in `ghpc_stage`, which
     resolves the path relative to the blueprint and copies the file into the
     deployment folder.
   * `slurm_conf_template`: inline template string (takes precedence over
     `slurm_conf_tpl` if both are set).

```yaml
- id: slurm_controller
  source: community/modules/scheduler/schedmd-slurm-gcp-v6-controller
  use: [network, partition, slurm_login]
  settings:
    slurm_conf_tpl: $(ghpc_stage("./my-slurm.conf.tpl"))
```

`cloud.conf` is included at the end of `slurm.conf` and wins over the template.
It always sets `SchedulerParameters`, `TreeWidth`, `ResumeRate`,
`ResumeTimeout`, `SuspendRate` and `SuspendTimeout`, among others, so change
those through `cloud_parameters` and not in the template. `MaxArraySize`,
`MaxJobCount` and `MinJobAge` are written only when set in `cloud_parameters`.

## 5. Verifying the Cluster

Validate the control plane before running large jobs:

1. **Check the partitions, node counts and topology:**

   ```bash
   sinfo -s
   scontrol show topology | head -n 40
   ```

2. **Check that the scheduler accepts your largest job.** No job is submitted
   and no VMs are started:

   ```bash
   sbatch --test-only -N <node-count> --wrap="hostname"
   ```

3. **With dynamic nodes, ramp in stages:** start with a small job (for example
   10–50 nodes), check `sacct` records and the shared mounts, then scale up to
   your target job size. Static nodes are created when the controller starts.

## 6. Teardown

```bash
./gcluster destroy <deployment_folder> --auto-approve
```
