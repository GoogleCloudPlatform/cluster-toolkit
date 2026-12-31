## Description

This module creates a slurm controller node via the internal
[slurm\_instance\_template] module.

More information about Slurm On GCP can be found at the [project's GitHub
page][slurm-gcp] and in the [Slurm on Google Cloud User Guide][slurm-ug].

The [user guide][slurm-ug] provides detailed instructions on customizing and
enhancing the Slurm on GCP cluster as well as recommendations on configuring the
controller for optimal performance at different scales.

[slurm\_instance\_template]: ../../internal/slurm-gcp/instance_template/README.md
[slurm-ug]: https://goo.gle/slurm-gcp-user-guide.
[enable\_cleanup\_compute]: #input\_enable\_cleanup\_compute

### Example

```yaml
- id: slurm_controller
  source: community/modules/scheduler/schedmd-slurm-gcp-v6-controller
  use:
  - network
  - homefs
  - compute_partition
  settings:
    machine_type: c2-standard-8
```

This creates a controller node with the following attributes:

* connected to the primary subnetwork of `network`
* the filesystem with the ID `homefs` (defined elsewhere in the blueprint)
    mounted
* One partition with the ID `compute_partition` (defined elsewhere in the blueprint)
* machine type upgraded from the default `c2-standard-4` to `c2-standard-8`

### Live Cluster Reconfiguration

The `schedmd-slurm-gcp-v6-controller` module supports the reconfiguration of
partitions and slurm configuration in a running, active cluster.

To reconfigure a running cluster:

1. Edit the blueprint with the desired configuration changes
2. Call `gcluster create <blueprint> -w` to overwrite the deployment directory
3. Follow instructions in terminal to deploy

The following are examples of updates that can be made to a running cluster:

* Add or remove a partition to the cluster
* Resize an existing partition
* Attach new network storage to an existing partition

> **NOTE**: Changing the VM `machine_type` of a partition may not work. It is
> better to create a new partition and delete the old one.

## High Availability (HA)

The `schedmd-slurm-gcp-v6-controller` module supports High Availability (HA) for
the Slurm controller. This feature deploys a secondary "Backup" controller that
allows the cluster to continue operating if the primary controller fails. The module
manages these controllers using a Google Compute Managed Instance Group (MIG).
By default, the MIG is **zonal** but can be configured as **regional** to increase
fault tolerance across multiple zones.

### Architecture

* **Primary Controller**: The active Slurm controller.

* **Backup Controller**: A passive standby controller that monitors the
    primary.

* **Shared State**: Both controllers share the Slurm state directory (e.g.,
    `/var/spool/slurm`) via a network mount (Filestore or NFS) to synchronize
    keys and runtime state.

### Enabling HA

To enable High Availability:

1. Set `enable_backup_controller` to `true`.
2. Set `controller_state_disk` to `null` to disable the default local state
   disk.
3. Ensure `StateSaveLocation` points to a shared network mount (e.g.,
   Filestore, NFS) that is mounted on both controllers at `/var/spool/slurm`.
4. Configure the Managed Instance Group distribution type using `controller_ha_type`
   (set to either `"zonal"` or `"regional"`, defaults to `"zonal"`).
5. Provide at least two static IP addresses in `static_ips` (one for the primary controller and one for the backup controller).
6. Configure an external database (`cloudsql`) to manage Slurm accounting and state across the controllers.

> **CRITICAL**: The `StateSaveLocation` MUST be a shared network filesystem
> (like Filestore or NFS) that supports simultaneous read/write access from both
> controllers. Zonal or Regional Persistent Disks (PD) are **NOT** supported for
> this purpose as they do not provide the necessary shared access for HA state
> management.

### Example Configuration

```yaml
- id: slurm_controller
  source: community/modules/scheduler/schedmd-slurm-gcp-v6-controller
  use:
  - network
  - homefs
  - compute_partition
  settings:
    enable_backup_controller: true
    controller_ha_type: regional
    controller_state_disk: null
    static_ips:
    - 10.80.0.10
    - 10.80.0.11
    cloudsql:
      server_ip: $(slurm_db.cloudsql.server_ip)
      user: $(slurm_db.cloudsql.user)
      password: $(slurm_db.cloudsql.password)
      db_name: $(slurm_db.cloudsql.db_name)
    network_storage:
    - server_ip: $(controller_fs.network_storage.server_ip)
      remote_mount: $(controller_fs.network_storage.remote_mount)
      local_mount: /var/spool/slurm
      fs_type: nfs
      mount_options: _netdev,hard,intr
```

### Health Checks and Autohealing

When `enable_backup_controller` is `true`, instances are managed by a Managed Instance Group (MIG) with an autohealing policy using a Google Compute Health Check. By default, a TCP health check probes port `6818` with `initial_delay_sec = 900` to allow time for controller startup.

You can customize this configuration using the `health_check` settings block.

#### Tuning Guidelines
* **Slow Startup (large state/long startup scripts)**: Increase `initial_delay_sec` (e.g. `1200+`) to prevent premature restarts.
* **Fast Failover**: Lower `initial_delay_sec` (e.g. `600`), `check_interval_sec`, and `timeout_sec`. Note: `timeout_sec` must be $\le$ `check_interval_sec`.
* **Shared VPC**: The health check firewall rule must be created in the host project. If permissions are restricted or rules are pre-configured, set `create_firewall_rule` to `false` to disable automatic creation. If configuring firewall rules manually, you must allow ingress traffic from GCP health check prober IP ranges (`35.191.0.0/16` and `130.211.0.0/22`) to the controllers on the health check port.
* **HTTP Health Checks**: Set `type` to `"http"` and configure `request_path` (e.g. `"/healthz"`) to check slurmctld endpoints. See [slurmctld HTTP server](https://slurm.schedmd.com/slurmctld.html#SECTION_HTTP-server) for more details.

Example configuration overrides:

```yaml
    health_check:
      type: "tcp"
      initial_delay_sec: 1200
      check_interval_sec: 20
      timeout_sec: 10
      create_firewall_rule: true
```

### Internal Load Balancer (ILB) and Virtual IP (VIP)

To provide stable network failover and avoid hardcoding individual controller IPs, an Internal Load Balancer (ILB) can be provisioned in front of the primary and backup controllers.

To enable the Internal Load Balancer:
1. Ensure `enable_backup_controller` is set to `true`.
2. Set `enable_controller_load_balancer` to `true`.
3. (Optional) Provide a static IP address using `controller_load_balancer_ip` to assign to the ILB's forwarding rule (VIP). If omitted, a dynamic IP is allocated from the subnetwork.

#### Active-Passive HTTP Health Check Agent

An Active-Passive HTTP health check agent automatically runs on port `6821` on each controller instance. The health check agent executes `scontrol ping` locally and reports status to the ILB:
* **Primary Controller (`-0`)**: Returns HTTP `200 OK` if the primary controller is up and active, and `503 Service Unavailable` if offline.
* **Backup Controller (`-1`)**: Returns HTTP `200 OK` only when the primary controller is down/offline and the backup controller is up and active. If the primary controller is up, the backup returns `503 Service Unavailable` (Standby) to prevent traffic routing to the standby instance.

This setup ensures that all Slurm traffic is directed exclusively to the active controller node, enabling seamless and stable failover.

#### Health Check and Network Integration Details

* **Bypassing Loopback Routing Loops**: When `enable_controller_load_balancer` is active, the primary and backup controllers are configured with their real internal IPs mapped in `/etc/hosts`. This ensures that they can communicate directly with each other and bypasses potential loopback routing loops through the load balancer VIP. Non-controller nodes (such as login and compute nodes) map the controller hostname directly to the Load Balancer VIP.
* **Multi-Threaded Probing**: The health check service uses a multi-threaded HTTPServer (`ThreadingHTTPServer`) to support simultaneous, concurrent probes from multiple Google Cloud load-balancer IP ranges without blocking or timing out.
* **Optimized Local Timeout**: The health check agent executes `scontrol ping` with a reduced timeout of `3` seconds (down from `5` seconds). This ensures that if the local Slurm daemon hangs, the health check agent times out *before* the load balancer's typical 5-second probe timeout, returning a clean `503 Service Unavailable` response and preventing abrupt TCP teardowns.
* **Security & Least Privilege**: The `slurm_health_check.service` systemd unit runs under the dedicated `slurm` user and group rather than `root`, adhering to security best practices.

### Backward Compatibility

The HA feature is **opt-in**. If `enable_backup_controller` is set to `false`
(the default), the module deploys a standard single-controller cluster,
preserving existing behavior.

## Daemon Auto-Restart

First-boot setup installs a systemd drop-in (`90-slurm-restart.conf`) for
`slurmctld`, `slurmdbd` and `slurmrestd` on every controller, so these daemons
restart after a crash (`Restart=on-failure`, at most 5 starts in 300 seconds).
The limit also counts manual starts: after a crash loop, `systemctl restart` is
refused until the 300 seconds pass, unless you first run
`sudo systemctl reset-failed <unit>`. The drop-in is written during first-boot
setup only, so an existing controller gets it when the controller VM is
recreated.

## Controller NFS Exports

The controller shares some directories with login and compute nodes over NFS:
the default `/home` and `/opt/apps` mounts (unless `enable_default_mounts` is
`false`), any `network_storage` entries served by the controller, and the Slurm
(or munge) key directory.

To limit access to these shares to cluster instances, the module:

* Limits NFS exports to the primary subnetwork CIDR ranges of the controller,
  login nodes, nodesets and dynamic nodesets (`nodeset_dyn`), plus any ranges in
  `extra_nfs_client_cidrs` and `extra_nfs_export_cidrs`. Exports are never made
  to all hosts (`*`), and both variables accept canonical IPv4 ranges of `/8` or
  narrower only.
* Exports the key directory read-only.
* Creates VPC firewall rules (when `create_nfs_firewall_rules` is `true`, the
  default) that deny NFS traffic (TCP/UDP ports 111, 2049 and 20048) to the
  controller from all sources at priority 999, and allow it at priority 998
  from instances tagged with the Slurm cluster name and, when
  `extra_nfs_client_cidrs` is non-empty, from those ranges via a separate rule
  (`extra_nfs_export_cidrs` updates exports only and does not create a CIDR-wide
  allow rule). The deny rule depends on the allow rules so upgrades never create
  the deny rule before the allow rules, and is needed because the default "allow
  internal traffic" rule created by the `vpc` module (priority 1000) admits all
  internal traffic. Nodesets created by the `gke-nodeset` module add their own
  priority 998 allow rule matching their GKE node network tags
  (`node_network_tags`).

The controller sets its exports during first-boot setup (and pins `rpc.mountd`
to port `20048` via `/etc/nfs.conf.d/slurm-mountd.conf` so Debian/Ubuntu and
Rocky images alike match the firewall rules). When the controller exports NFS
shares to more than 128 configured clients, first-boot setup also writes
`/etc/nfs.conf.d/slurm-nfsd.conf` to raise `rpc.nfsd` threads above the stock 8
(one thread per 16 clients, capped at `2048` and by host RAM). Nodes of
`schedmd-slurm-gcp-v6-nodeset-dynamic` have no configured size and are not
counted; set the threads by hand for those (see "Existing clusters" below).
After changing the cluster's subnetworks (for example, adding a nodeset in a
new subnetwork),
`extra_nfs_client_cidrs`, or `extra_nfs_export_cidrs` on a running cluster,
re-deploy and then run this as root on the controller to update the exports:

```shell
# Optional: preview the new export list and check active TCP :2049 clients
# (warns if any currently connected client IP would lose access; note that
# idle NFSv3 mounts without an established TCP socket will not appear here).
sudo /slurm/scripts/setup_network_storage.py --refresh-exports --dry-run

# Apply the updated exports.
sudo /slurm/scripts/setup_network_storage.py --refresh-exports
```

The refresh creates any newly added export directories, rewrites
`/etc/exports.d/slurm.exports` and re-exports only if the list changed; it does
not change permissions on existing directories.

Things to check:

* **Existing clusters**: first-boot setup does not run again on an existing
  controller, and `gcluster deploy` activates the priority-999 deny firewall
  rule immediately. Before re-deploying, regenerate the deployment directory
  first (`./gcluster create ... -w`) so updated module wiring (such as
  `node_network_tags` on existing `slurm-gke` setups) is applied, check
  connected clients on the running controller
  (`ss -Htn state established '( sport = :2049 )'`, noting that idle NFSv3
  mounts may not have an open TCP socket), and configure
  `extra_nfs_client_cidrs` or `create_nfs_firewall_rules: false` as needed so
  existing clients are not cut off by the firewall during `deploy` (add ranges
  to `extra_nfs_export_cidrs` only when clients already have firewall access
  and only need NFS export coverage for `--refresh-exports`). When migrating a
  CIDR from `extra_nfs_client_cidrs` to `extra_nfs_export_cidrs` on a running
  cluster, apply the replacement tag-scoped or priority-998-or-less firewall
  allow rule before removing the range from `extra_nfs_client_cidrs`. After
  re-deploying, either recreate the controller, or reboot it (which loads the
  new scripts, dropping existing TCP sockets) and then run `--refresh-exports
  --dry-run` (which checks NFS export coverage only, not VPC firewall rules)
  followed by `--refresh-exports` once. On existing Debian or Ubuntu controllers upgraded
  in place, also pin `rpc.mountd` to port `20048`:

  ```shell
  sudo install -d -m 0755 /etc/nfs.conf.d && printf '[mountd]\nport = 20048\n' | sudo tee /etc/nfs.conf.d/slurm-mountd.conf && sudo systemctl restart nfs-server
  ```

  `/etc/nfs.conf.d/slurm-nfsd.conf` is also written during first-boot setup
  only. A controller that grows past 128 clients in place gets it when the
  controller VM is recreated, or by setting the threads by hand (one per 16
  clients):

  ```shell
  sudo install -d -m 0755 /etc/nfs.conf.d && printf '[nfsd]\nthreads = <N>\n' | sudo tee /etc/nfs.conf.d/slurm-nfsd.conf && sudo systemctl restart nfs-server
  ```

  On HA clusters (`enable_backup_controller: true`) serving controller-hosted
  exports, run these in-place controller steps on both the primary and backup
  controllers.
* **Dynamic nodesets**: `schedmd-slurm-gcp-v6-nodeset-dynamic` passes its
  subnetwork to the controller and tags its instances with the Slurm cluster
  name automatically. Dynamic nodes managed outside that module must carry the
  Slurm cluster name network tag (in the controller's VPC) to pass the firewall,
  or be listed in `extra_nfs_client_cidrs` (required if they are untagged or in
  a peered VPC). If they are in another subnetwork of the controller's VPC and
  carry that tag, add their subnetwork range to `extra_nfs_export_cidrs` to keep
  the firewall tag-scoped.
* **GKE nodesets**: `gke-nodeset` allows NFS from its GKE node network tags
  (`node_network_tags`, wired from `gke-node-pool`; note that GKE's default
  `gke-<cluster>-<hash>-node` tag is shared across all node pools in the GKE
  cluster). When upgrading an existing `slurm-gke` cluster in place, regenerate
  first (`./gcluster create ... -w`) so `node_network_tags` is wired and do a
  two-step apply (first deploy with `create_nfs_firewall_rules: false` on the
  controller so `gke-nodeset`'s allow rule is created, then re-deploy with
  `create_nfs_firewall_rules: true`), because `controller_nfs_deny` does not
  wait on downstream `gke-nodeset` modules. If the GKE subnetwork is not one of
  the cluster's exported subnetworks, add its primary IPv4 node range (not
  secondary Pod/Service ranges) to `extra_nfs_export_cidrs` for same-VPC
  clusters when `create_nfs_firewall_rule` is `true` (or when covered by your
  own priority-998-or-less allow rule) so the controller exports to it without
  opening a CIDR-wide firewall rule (access remains restricted to
  `gke-nodeset`'s tag-scoped allow rule). For GKE clusters connecting from a
  peered VPC, add the primary IPv4 node range to `extra_nfs_client_cidrs`
  instead, because `source_tags` do not cross VPC peering.
* **Existing firewall rules**: the deny rule (priority 999) overrides any of
  your own rules that allow NFS to the controller with a priority number of 999
  or more (at equal priority, deny wins). Give such rules a priority number of
  998 or less (and add their client CIDRs to `extra_nfs_export_cidrs` if they
  are outside the cluster's exported subnetworks), or list their sources in
  `extra_nfs_client_cidrs`.
* **Shared VPC**: creating the firewall rules requires permission to create
  firewall rules in the host project. If you manage firewall rules yourself, set
  `create_nfs_firewall_rules: false` on the controller (and
  `create_nfs_firewall_rule: false` on any `gke-nodeset` modules), create
  equivalent rules in the host project (where `CLUSTER` is the controller's
  `slurm_cluster_name`, plus optional allow rules for GKE node tags or
  `extra_nfs_client_cidrs`), and consider `nfs_export_root_squash: true` if
  root writes are not needed:

  ```shell
  gcloud compute firewall-rules create CLUSTER-controller-nfs-allow --project=HOST_PROJECT --network=NETWORK \
    --direction=INGRESS --priority=998 --action=ALLOW \
    --rules=tcp:111,tcp:2049,tcp:20048,udp:111,udp:2049,udp:20048 \
    --source-tags=CLUSTER --target-tags=CLUSTER-controller
  # Optional: add --source-tags=GKE_NODE_TAG or --source-ranges=EXTRA_CIDR
  # priority-998 allow rules if GKE nodesets or extra_nfs_client_cidrs are used.
  gcloud compute firewall-rules create CLUSTER-controller-nfs-deny --project=HOST_PROJECT --network=NETWORK \
    --direction=INGRESS --priority=999 --action=DENY \
    --rules=tcp:111,tcp:2049,tcp:20048,udp:111,udp:2049,udp:20048 \
    --source-ranges=0.0.0.0/0 --target-tags=CLUSTER-controller
  ```

* **Scope**: the tag-based allow rule only matches instances in the
  controller's VPC network; nodes in a peered VPC need `extra_nfs_client_cidrs`,
  while nodes reaching the controller via a Private Service Connect
  `controller_network_attachment` need `extra_nfs_export_cidrs` (plus firewall
  rules in the consumer VPC). The rules, `extra_nfs_client_cidrs`, and
  `extra_nfs_export_cidrs` cover IPv4 only. Network tags can be added by anyone
  allowed to set tags on instances in the network, so restrict that permission
  (`compute.instances.setTags`) accordingly.
* **Root squashing**: `/home`, `/opt/apps` and other controller-hosted storage
  are exported with `no_root_squash` by default, because login and compute nodes
  write to them as root (for example, to create a user's home directory on first
  login). Set `nfs_export_root_squash: true` to export them with `root_squash`
  if your workflows do not need this (the Slurm key directory and GCS bucket
  mount always remain `ro,no_root_squash`). After changing this on a running
  cluster, re-deploy and run `--refresh-exports` on the controller.

## Controller Script Runtime Paths

The controller helper scripts under `/slurm/scripts` keep runtime state in
per-user or script-local paths rather than under `/tmp`:

* **Template cache (`file_cache.py`)**: stores entries as JSON files (mode
  `0600`) inside `0700` `slurm_gcp_cache/<name>` directories under `/run` for
  `root` and `/var/lib/slurm` for the `slurm` user. Other users fall back to
  `.cache/slurm_gcp_cache/<name>` under `$HOME` or the user's passwd home
  directory when the home path is absolute and both directories are user-owned
  and not group- or world-writable (preserving existing `.cache` permissions),
  or to `NoCache` (logged at `DEBUG`) if none is available. Legacy
  `/tmp/slurm_gcp_cache` files are unused; entries rebuild automatically on
  lookup.
* **Sync PID lock file (`slurmsync.py`)**: stored alongside the resolved script
  path (typically `/slurm/scripts/slurmsync.pid`, mode `0600`) instead of
  `/tmp/slurmsync.pid`. When opened as `root` (and root-owned with a single
  link), ownership is aligned to the parent directory owner so subsequent runs
  as `slurm` continue to work.
* **Resume wrapper (`resume_wrapper.sh`)**: keeps `SLURM_RESUME_FILE` open on
  file descriptor `3` and exports `/dev/fd/3` to `resume.py` instead of copying
  files into `/tmp/slurm_resume_data`. It waits for the detached `setsid`
  handoff before exiting and redirects detached standard I/O to `/dev/null`
  (`resume.py` continues writing to `/var/log/slurm/resume.log`).
* **Local message queue (`local_pubsub.py`)**: requires topic names (excluding
  `.staging`) and entry names to be single path components. Unreadable,
  non-regular, or ID-mismatched entries are removed on read; unexpected
  subdirectories are skipped with a warning.
* **Existing clusters**: regenerate the deployment directory
  (`gcluster create <blueprint> -w`) and run `gcluster deploy <deployment_dir>`
  (or `gcluster deploy <blueprint> -w`) to update the script archives in GCS in
  place without recreating VMs. Reboot the controller (both primary and backup
  controllers on HA clusters), login nodes, and any long-lived compute nodes to
  refresh `/slurm/scripts` before the first-boot setup marker check (on hybrid
  controllers, re-run `./install_hybrid.sh` and update `install_dir` from
  `config.tgz`).

## Custom Images

For more information on creating valid custom images for the controller VM
instance or for custom instance templates, see our [vm-images.md] documentation
page.

[vm-images.md]: ../../../../docs/vm-images.md#slurm-on-gcp-custom-images

## GPU Support

More information on GPU support in Slurm on GCP and other Cluster Toolkit
modules can be found at [docs/gpu-support.md](../../../../docs/gpu-support.md)

## Reservation for Scheduled Maintenance

A
[maintenance event](https://cloud.google.com/compute/docs/instances/host-maintenance-overview#maintenanceevents)
is when a compute engine stops a VM to perform a hardware or software update
which is determined by the host maintenance policy. This can also affect the
running jobs if the maintenance kicks in. Now, Customers can protect jobs from
getting terminated due to maintenance using the cluster toolkit. You can enable
creation of reservation for scheduled maintenance for your compute nodeset and
Slurm will reserve your node for maintenance during the maintenance window. If
you try to schedule any jobs which overlap with the maintenance reservation,
Slurm would not schedule any job.

You can specify in your blueprint like

```yaml
  - id: compute_nodeset
    source: community/modules/compute/schedmd-slurm-gcp-v6-nodeset
    use: [network]
    settings:
      enable_maintenance_reservation: true
```

To enable creation of reservation for maintenance.

While running job on slurm cluster, you can specify total run time of the job
using [-t flag](https://slurm.schedmd.com/srun.html#OPT_time).This would only
run the job outside of the maintenance window.

```shell
srun -n1 -pcompute -t 10:00 <job.sh>
```

Currently upcoming maintenance notification is supported in ALPHA version of
compute API. You can update the API version from your blueprint,

```yaml
  - id: slurm_controller
    source: community/modules/scheduler/schedmd-slurm-gcp-v6-controller
    settings:
      endpoint_versions:
        compute: "alpha"
```

## Opportunistic GCP maintenance in Slurm

Customers can also enable running GCP maintenance as Slurm job opportunistically
to perform early maintenance. If a node is detected for maintenance, Slurm will
create a job to perform maintenance and put it in the job queue.

If [backfill](https://slurm.schedmd.com/sched_config.html#backfill) scheduler is
used, Slurm will backfill maintenance job if it can find any empty time window.

Customer can also choose builtin scheduler type. In this case, Slurm would run
maintenance job in strictly priority order. If the maintenance job doesn't kick
in, then forced maintenance will take place at scheduled window.

Customer can enable this feature at nodeset level by,

```yaml
  - id: debug_nodeset
    source: community/modules/compute/schedmd-slurm-gcp-v6-nodeset
    use: [network]
    settings:
      enable_opportunistic_maintenance: true
```

## Placement Max Distance

When using
[enable_placement](../../../../community/modules/compute/schedmd-slurm-gcp-v6-nodeset/README.md#input_enable_placement)
with Slurm, Google Compute Engine will attempt to place VMs as physically close
together as possible. Capacity constraints at the time of VM creation may still
force VMs to be spread across multiple racks. Google provides the `max-distance`
flag which can used to control the maximum spreading allowed. Read more about
`max-distance` in the
[official docs](https://cloud.google.com/compute/docs/instances/use-compact-placement-policies).

You can use the `placement_max_distance` setting on the nodeset module to
control the `max-distance` behavior. See the following example:

```yaml
  - id: nodeset
    source: community/modules/compute/schedmd-slurm-gcp-v6-nodeset
    use: [ network ]
    settings:
      machine_type: c2-standard-4
      node_count_dynamic_max: 30
      enable_placement: true
      placement_max_distance: 1
```

> [!NOTE]
> `schedmd-slurm-gcp-v6-nodeset.settings.enable_placement: true` must also be
> set for placement_max_distance to take effect.

In the above case using a value of 1 will restrict VM to be placed on the same
rack. You can confirm that the `max-distance` was applied by calling the
following command while jobs are running:

```shell
gcloud beta compute resource-policies list \
  --format='yaml(name,groupPlacementPolicy.maxDistance)'
```

> [!WARNING] If a zone lacks capacity, using a lower `max-distance` value (such
> as 1) is more likely to cause VMs creation to fail.

## TreeWidth and Node Communication

Slurm uses a fan out mechanism to communicate large groups of nodes. The shape
of this fan out tree is determined by the
[TreeWidth](https://slurm.schedmd.com/slurm.conf.html#OPT_TreeWidth)
configuration variable.

In the cloud, this fan out mechanism can become unstable when nodes restart with
new IP addresses. You can enforce that all nodes communicate directly with the
controller by setting TreeWidth to a value >= largest partition.

If the largest partition was 200 nodes, configure the blueprint as follows:

```yaml

  - id: slurm_controller
    source: community/modules/scheduler/schedmd-slurm-gcp-v6-controller
    # ...
    settings:
      cloud_parameters:
        tree_width: 200
```

The default has been set to 128. Values above this have not been fully tested
and may cause congestion on the controller. A more scalable solution is under
way.

## ResumeRate and Node Resumption

The `ResumeRate` parameter in `slurm.conf` controls the maximum number of nodes
that Slurm attempts to resume (power up) per minute. This is particularly
important in cloud environments where auto-scaling can lead to a large number of
nodes starting concurrently.

When many nodes start simultaneously, they can place a heavy load on shared
resources, especially shared filesystems, as they all try to mount filesystems
and access configuration files at the same time. By limiting the `ResumeRate`,
you can stagger the node startup process, reducing the peak load on these shared
resources and improving overall cluster stability during scaling events.

For example, to limit the node resumption rate to 100 nodes per minute,
configure the blueprint as follows:

```yaml

  - id: slurm_controller
    source: community/modules/scheduler/schedmd-slurm-gcp-v6-controller
    # ...
    settings:
      cloud_parameters:
        resume_rate: 100
```

Adjust this value based on the capabilities of your shared filesystem and the
expected scaling behavior of your cluster.

## Clusters With Many Nodesets

With thousands of nodesets, for example one per machine type and zone, `slurmctld`
can take many minutes to start or reconfigure, and `slurmd` on new compute nodes
can outlast its systemd start timeout. Two `cloud_parameters` options help:

* `topology_region_switches`: in `topology/tree`, put nodes without a known
  physical host under one switch per region instead of one per nodeset.
  `topology/tree` builds an O(switches^3) table in `slurmctld` and every `slurmd`
  on start, so this is the main fix. The scheduler then no longer prefers keeping
  a multi-node job within one nodeset, so it may get nodes from different zones
  or placement groups; leave it off if jobs rely on that. Nodesets with
  `accelerator_topology` keep their own switch.
* `skip_nodeset_lines`: don't define a Slurm `NodeSet` for regular nodesets,
  partitions list their node hostlists directly. Every Slurm command parses the
  whole config, and with ~5000 nodesets this cuts `squeue` from ~20 s to under a
  second. Those nodeset names then can't be used as node names in Slurm
  commands, e.g. `scontrol update nodename=<nodeset>`. Dynamic and TPU nodesets
  keep their `NodeSet` lines.

```yaml

  - id: slurm_controller
    source: community/modules/scheduler/schedmd-slurm-gcp-v6-controller
    # ...
    settings:
      cloud_parameters:
        skip_nodeset_lines: true
        topology_region_switches: true
```

## Large Job Counts

Slurm's defaults limit job array indices to 1,000 (`MaxArraySize=1001`) and the
controller to 10,000 jobs in memory (`MaxJobCount`). Clusters that run large
arrays or many short jobs can raise these limits with `cloud_parameters`
instead of replacing the whole `slurm.conf` template:

* `max_array_size`: sets `MaxArraySize`. Must be one more than the largest
  array index you need, e.g. `10001` for `--array=1-10000` (`0` disables job
  arrays). If queuing more than 10,000 concurrent array tasks on the default
  template, also raise `max_job_count`.
* `max_job_count`: sets `MaxJobCount`, the number of jobs `slurmctld` keeps in
  memory, including recently finished ones. Higher values use more controller
  memory. Do not lower or unset it on a cluster that has jobs: after the
  redeploy, `slurmctld` restarts and can drop jobs above the new limit.
* `min_job_age`: sets `MinJobAge`, the seconds a finished job stays in
  `slurmctld` memory. Lowering it frees job records sooner when running many
  short jobs.

Unset fields are omitted from `cloud.conf`, preserving Slurm's defaults or
values from a custom `slurm_conf_tpl` or `slurm_conf_template` (such as
`htc-slurm.conf.tpl`). Set fields are written to `cloud.conf` and override
values earlier in `slurm.conf` (if the same key is also set in a custom
`slurm_conf_tpl` or `slurm_conf_template`, `slurmctld` uses the `cloud.conf`
value and logs a non-fatal `specified more than once` error).

```yaml
  - id: slurm_controller
    source: community/modules/scheduler/schedmd-slurm-gcp-v6-controller
    # ...
    settings:
      cloud_parameters:
        max_array_size: 10001
        max_job_count: 500000
        min_job_age: 60
```

## Support

The Cluster Toolkit team maintains the wrapper around the [slurm-on-gcp]
terraform modules. For support with the underlying modules, see the instructions
in the [slurm-gcp README][slurm-gcp-readme].

[slurm-on-gcp]: https://github.com/GoogleCloudPlatform/slurm-gcp
[slurm-gcp-readme]: https://github.com/GoogleCloudPlatform/slurm-gcp#slurm-on-google-cloud-platform

## License

<!-- BEGINNING OF PRE-COMMIT-TERRAFORM DOCS HOOK -->
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

     http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.

## Requirements

| Name | Version |
| ---- | ------- |
| <a name="requirement_terraform"></a> [terraform](#requirement\_terraform) | >= 1.12.2 |
| <a name="requirement_google"></a> [google](#requirement\_google) | >= 6.41 |
| <a name="requirement_google-beta"></a> [google-beta](#requirement\_google-beta) | >= 6.0.0 |
| <a name="requirement_local"></a> [local](#requirement\_local) | ~> 2.0 |

## Providers

| Name | Version |
| ---- | ------- |
| <a name="provider_google"></a> [google](#provider\_google) | >= 6.41 |
| <a name="provider_google-beta"></a> [google-beta](#provider\_google-beta) | >= 6.0.0 |
| <a name="provider_local"></a> [local](#provider\_local) | ~> 2.0 |

## Modules

| Name | Source | Version |
| ---- | ------ | ------- |
| <a name="module_bucket"></a> [bucket](#module\_bucket) | terraform-google-modules/cloud-storage/google | >= 6.1 |
| <a name="module_daos_network_storage_scripts"></a> [daos\_network\_storage\_scripts](#module\_daos\_network\_storage\_scripts) | ../../../../modules/scripts/startup-script | n/a |
| <a name="module_gpu"></a> [gpu](#module\_gpu) | ../../../../modules/internal/gpu-definition | n/a |
| <a name="module_login"></a> [login](#module\_login) | ../../internal/slurm-gcp/login | n/a |
| <a name="module_nodeset_cleanup"></a> [nodeset\_cleanup](#module\_nodeset\_cleanup) | ./modules/cleanup_compute | n/a |
| <a name="module_slurm_controller_template"></a> [slurm\_controller\_template](#module\_slurm\_controller\_template) | ../../internal/slurm-gcp/instance_template | n/a |
| <a name="module_slurm_files"></a> [slurm\_files](#module\_slurm\_files) | ./modules/slurm_files | n/a |
| <a name="module_slurm_nodeset_template"></a> [slurm\_nodeset\_template](#module\_slurm\_nodeset\_template) | ../../internal/slurm-gcp/instance_template | n/a |

## Resources

| Name | Type |
| ---- | ---- |
| [google-beta_google_compute_instance_from_template.controller](https://registry.terraform.io/providers/hashicorp/google-beta/latest/docs/resources/google_compute_instance_from_template) | resource |
| [google_compute_address.controller_ips](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/compute_address) | resource |
| [google_compute_disk.controller_disk](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/compute_disk) | resource |
| [google_compute_firewall.controller_nfs_allow](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/compute_firewall) | resource |
| [google_compute_firewall.controller_nfs_allow_extra](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/compute_firewall) | resource |
| [google_compute_firewall.controller_nfs_deny](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/compute_firewall) | resource |
| [google_compute_firewall.health_check_firewall_rule](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/compute_firewall) | resource |
| [google_compute_forwarding_rule.slurm_controller_vip](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/compute_forwarding_rule) | resource |
| [google_compute_health_check.controller_health_check](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/compute_health_check) | resource |
| [google_compute_instance_group_manager.controller_zonal_mig](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/compute_instance_group_manager) | resource |
| [google_compute_per_instance_config.controller_zonal_stateful_ips](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/compute_per_instance_config) | resource |
| [google_compute_region_backend_service.slurm_controller_backend](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/compute_region_backend_service) | resource |
| [google_compute_region_health_check.slurm_health_check](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/compute_region_health_check) | resource |
| [google_compute_region_instance_group_manager.controller_regional_mig](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/compute_region_instance_group_manager) | resource |
| [google_compute_region_instance_group_manager.nodeset_mig](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/compute_region_instance_group_manager) | resource |
| [google_compute_region_per_instance_config.controller_regional_stateful_ips](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/compute_region_per_instance_config) | resource |
| [google_compute_resource_policy.nodeset_workload_policy](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/compute_resource_policy) | resource |
| [google_secret_manager_secret.cloudsql](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret) | resource |
| [google_secret_manager_secret_iam_member.cloudsql_secret_accessor](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret_iam_member) | resource |
| [google_secret_manager_secret_version.cloudsql_version](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/secret_manager_secret_version) | resource |
| [google_storage_bucket_iam_member.legacy_readers](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/storage_bucket_iam_member) | resource |
| [google_storage_bucket_iam_member.viewers](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/storage_bucket_iam_member) | resource |
| [google_storage_bucket_object.partition_config](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/storage_bucket_object) | resource |
| [local_file.hybrid_install](https://registry.terraform.io/providers/hashicorp/local/latest/docs/resources/file) | resource |
| [google_compute_subnetwork.controller_subnetwork](https://registry.terraform.io/providers/hashicorp/google/latest/docs/data-sources/compute_subnetwork) | data source |
| [google_compute_subnetwork.nfs_clients](https://registry.terraform.io/providers/hashicorp/google/latest/docs/data-sources/compute_subnetwork) | data source |
| [google_compute_zones.available](https://registry.terraform.io/providers/hashicorp/google/latest/docs/data-sources/compute_zones) | data source |
| [google_project.controller_project](https://registry.terraform.io/providers/hashicorp/google/latest/docs/data-sources/project) | data source |
| [google_project.project](https://registry.terraform.io/providers/hashicorp/google/latest/docs/data-sources/project) | data source |

## Inputs

| Name | Description | Type | Default | Required |
| ---- | ----------- | ---- | ------- | :------: |
| <a name="input_additional_disks"></a> [additional\_disks](#input\_additional\_disks) | List of maps of disks. | <pre>list(object({<br/>    disk_name                           = optional(string)<br/>    device_name                         = optional(string)<br/>    disk_type                           = optional(string)<br/>    disk_storage_pool                   = optional(string)<br/>    disk_provisioned_iops               = optional(number)<br/>    disk_provisioned_throughput         = optional(number)<br/>    disk_size_gb                        = optional(number)<br/>    disk_labels                         = optional(map(string), {})<br/>    auto_delete                         = optional(bool, true)<br/>    boot                                = optional(bool, false)<br/>    disk_resource_manager_tags          = optional(map(string), {})<br/>    disk_encryption_key                 = optional(string)<br/>    disk_encryption_key_service_account = optional(string)<br/>  }))</pre> | `[]` | no |
| <a name="input_additional_networks"></a> [additional\_networks](#input\_additional\_networks) | Additional network interface details for the controller, if any. For Private Service Connect interfaces, 'network\_attachment' must be the full resource URI: projects/{project}/regions/{region}/networkAttachments/{name}. | <pre>list(object({<br/>    access_config = optional(list(object({<br/>      nat_ip       = string<br/>      network_tier = string<br/>    })), [])<br/>    alias_ip_range = optional(list(object({<br/>      ip_cidr_range         = string<br/>      subnetwork_range_name = string<br/>    })), [])<br/>    ipv6_access_config = optional(list(object({<br/>      network_tier = string<br/>    })), [])<br/>    network            = optional(string)<br/>    network_attachment = optional(string)<br/>    network_ip         = optional(string, "")<br/>    nic_type           = optional(string)<br/>    queue_count        = optional(number)<br/>    stack_type         = optional(string)<br/>    subnetwork         = optional(string)<br/>    subnetwork_project = optional(string)<br/>  }))</pre> | `[]` | no |
| <a name="input_advanced_machine_features"></a> [advanced\_machine\_features](#input\_advanced\_machine\_features) | See https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/compute_instance_template#nested_advanced_machine_features | <pre>object({<br/>    enable_nested_virtualization = optional(bool)<br/>    threads_per_core             = optional(number)<br/>    turbo_mode                   = optional(string)<br/>    visible_core_count           = optional(number)<br/>    performance_monitoring_unit  = optional(string)<br/>    enable_uefi_networking       = optional(bool)<br/>  })</pre> | <pre>{<br/>  "threads_per_core": 1<br/>}</pre> | no |
| <a name="input_allow_automatic_updates"></a> [allow\_automatic\_updates](#input\_allow\_automatic\_updates) | If false, disables automatic system package updates on the created instances.  This feature is<br/>only available on supported images (or images derived from them).  For more details, see<br/>https://cloud.google.com/compute/docs/instances/create-hpc-vm#disable_automatic_updates | `bool` | `true` | no |
| <a name="input_backup_zone"></a> [backup\_zone](#input\_backup\_zone) | Zone for the backup controller. If null, it will be placed in the same region, potentially different zone. | `string` | `null` | no |
| <a name="input_bandwidth_tier"></a> [bandwidth\_tier](#input\_bandwidth\_tier) | Configures the network interface card and the maximum egress bandwidth for VMs.<br/>  - Setting `platform_default` respects the Google Cloud Platform API default values for networking.<br/>  - Setting `virtio_enabled` explicitly selects the VirtioNet network adapter.<br/>  - Setting `gvnic_enabled` selects the gVNIC network adapter (without Tier 1 high bandwidth).<br/>  - Setting `tier_1_enabled` selects both the gVNIC adapter and Tier 1 high bandwidth networking.<br/>  - Note: both gVNIC and Tier 1 networking require a VM image with gVNIC support as well as specific VM families and shapes.<br/>  - See [official docs](https://cloud.google.com/compute/docs/networking/configure-vm-with-high-bandwidth-configuration) for more details. | `string` | `"platform_default"` | no |
| <a name="input_bucket_dir"></a> [bucket\_dir](#input\_bucket\_dir) | Bucket directory for cluster files to be put into. If not specified, then one will be chosen based on slurm\_cluster\_name. | `string` | `null` | no |
| <a name="input_bucket_name"></a> [bucket\_name](#input\_bucket\_name) | Name of GCS bucket.<br/>Ignored when 'create\_bucket' is true. | `string` | `null` | no |
| <a name="input_can_ip_forward"></a> [can\_ip\_forward](#input\_can\_ip\_forward) | Enable IP forwarding, for NAT instances for example. | `bool` | `false` | no |
| <a name="input_cgroup_conf_tpl"></a> [cgroup\_conf\_tpl](#input\_cgroup\_conf\_tpl) | Slurm cgroup.conf template file path. | `string` | `null` | no |
| <a name="input_cloud_parameters"></a> [cloud\_parameters](#input\_cloud\_parameters) | cloud.conf options. Defaults inherited from [Slurm GCP repo](https://github.com/GoogleCloudPlatform/slurm-gcp/blob/master/terraform/slurm_cluster/modules/slurm_files/README_TF.md#input_cloud_parameters) | <pre>object({<br/>    no_comma_params          = optional(bool, false)<br/>    private_data             = optional(list(string))<br/>    scheduler_parameters     = optional(list(string))<br/>    resume_rate              = optional(number)<br/>    resume_timeout           = optional(number)<br/>    suspend_rate             = optional(number)<br/>    suspend_timeout          = optional(number)<br/>    slurmd_timeout           = optional(number)<br/>    unkillable_step_timeout  = optional(number)<br/>    topology_plugin          = optional(string)<br/>    topology_param           = optional(string)<br/>    tree_width               = optional(number)<br/>    prolog_flags             = optional(string)<br/>    switch_type              = optional(string)<br/>    skip_nodeset_lines       = optional(bool, false)<br/>    topology_region_switches = optional(bool, false)<br/>    max_array_size           = optional(number)<br/>    max_job_count            = optional(number)<br/>    min_job_age              = optional(number)<br/>  })</pre> | `{}` | no |
| <a name="input_cloudsql"></a> [cloudsql](#input\_cloudsql) | Use this database instead of the one on the controller.<br/>  server\_ip : Address of the database server.<br/>  user      : The user to access the database as.<br/>  password  : The password, given the user, to access the given database. (sensitive)<br/>  db\_name   : The database to access.<br/>  user\_managed\_replication : The list of location and (optional) kms\_key\_name for secret | <pre>object({<br/>    server_ip = string<br/>    user      = string<br/>    password  = string # sensitive<br/>    db_name   = string<br/>    user_managed_replication = optional(list(object({<br/>      location     = string<br/>      kms_key_name = optional(string)<br/>    })), [])<br/>  })</pre> | `null` | no |
| <a name="input_compute_startup_script"></a> [compute\_startup\_script](#input\_compute\_startup\_script) | DEPRECATED: `compute_startup_script` has been deprecated.<br/>Use `startup_script` of nodeset module instead. | `any` | `null` | no |
| <a name="input_compute_startup_scripts_timeout"></a> [compute\_startup\_scripts\_timeout](#input\_compute\_startup\_scripts\_timeout) | The timeout (seconds) applied to each startup script in compute nodes. If<br/>any script exceeds this timeout, then the instance setup process is considered<br/>failed and handled accordingly.<br/><br/>NOTE: When set to 0, the timeout is considered infinite and thus disabled. | `number` | `300` | no |
| <a name="input_controller_ha_type"></a> [controller\_ha\_type](#input\_controller\_ha\_type) | Type of Managed Instance Group for controllers: 'zonal' or 'regional'. | `string` | `"zonal"` | no |
| <a name="input_controller_load_balancer_ip"></a> [controller\_load\_balancer\_ip](#input\_controller\_load\_balancer\_ip) | Optional static IP address to assign to the controller Internal Load Balancer (VIP). If null, one will be dynamically assigned from the subnetwork. | `string` | `null` | no |
| <a name="input_controller_network_attachment"></a> [controller\_network\_attachment](#input\_controller\_network\_attachment) | SelfLink for NetworkAttachment to be attached to the controller, if any. | `string` | `null` | no |
| <a name="input_controller_project_id"></a> [controller\_project\_id](#input\_controller\_project\_id) | Optionally. Provision controller and config bucket in the different project | `string` | `null` | no |
| <a name="input_controller_startup_script"></a> [controller\_startup\_script](#input\_controller\_startup\_script) | Startup script used by the controller VM. | `string` | `"# no-op"` | no |
| <a name="input_controller_startup_scripts_timeout"></a> [controller\_startup\_scripts\_timeout](#input\_controller\_startup\_scripts\_timeout) | The timeout (seconds) applied to each script in controller\_startup\_scripts. If<br/>any script exceeds this timeout, then the instance setup process is considered<br/>failed and handled accordingly.<br/><br/>NOTE: When set to 0, the timeout is considered infinite and thus disabled. | `number` | `300` | no |
| <a name="input_controller_state_disk"></a> [controller\_state\_disk](#input\_controller\_state\_disk) | A disk that will be attached to the controller instance template to save state of slurm. The disk is created and used by default.<br/>  To disable this feature, set this variable to null.<br/><br/>  NOTE: This will not save the contents at /opt/apps and /home. To preserve those, they must be saved externally. | <pre>object({<br/>    type                        = string<br/>    size                        = number<br/>    storage_pool                = optional(string)<br/>    disk_provisioned_iops       = optional(number)<br/>    disk_provisioned_throughput = optional(number)<br/>    provisioned_iops            = optional(number)<br/>    provisioned_throughput      = optional(number)<br/>  })</pre> | <pre>{<br/>  "size": 50,<br/>  "type": "pd-ssd"<br/>}</pre> | no |
| <a name="input_create_bucket"></a> [create\_bucket](#input\_create\_bucket) | Create GCS bucket instead of using an existing one. | `bool` | `true` | no |
| <a name="input_create_nfs_firewall_rules"></a> [create\_nfs\_firewall\_rules](#input\_create\_nfs\_firewall\_rules) | If true, create VPC firewall rules that allow NFS traffic (TCP/UDP ports<br/>111, 2049 and 20048) to the controller only from instances tagged with the<br/>Slurm cluster name and from `extra_nfs_client_cidrs`, and deny it from all<br/>other sources (ranges in `extra_nfs_export_cidrs` are added to NFS exports<br/>only, without a CIDR-wide firewall allow rule). Set to false if you manage<br/>firewall rules yourself, for example in a Shared VPC where the deployer<br/>cannot create firewall rules in the host project. | `bool` | `true` | no |
| <a name="input_deployment_name"></a> [deployment\_name](#input\_deployment\_name) | Name of the deployment. | `string` | n/a | yes |
| <a name="input_disable_controller_public_ips"></a> [disable\_controller\_public\_ips](#input\_disable\_controller\_public\_ips) | DEPRECATED: Use `enable_controller_public_ips` instead. | `bool` | `null` | no |
| <a name="input_disable_default_mounts"></a> [disable\_default\_mounts](#input\_disable\_default\_mounts) | DEPRECATED: Use `enable_default_mounts` instead. | `bool` | `null` | no |
| <a name="input_disable_smt"></a> [disable\_smt](#input\_disable\_smt) | DEPRECATED: Use `advanced_machine_features.threads_per_core` instead. | `bool` | `null` | no |
| <a name="input_disk_auto_delete"></a> [disk\_auto\_delete](#input\_disk\_auto\_delete) | Whether or not the boot disk should be auto-deleted. | `bool` | `true` | no |
| <a name="input_disk_encryption_key"></a> [disk\_encryption\_key](#input\_disk\_encryption\_key) | The id of the encryption key that is stored in Google Cloud KMS to use to encrypt all the disks on this instance | `string` | `null` | no |
| <a name="input_disk_encryption_key_service_account"></a> [disk\_encryption\_key\_service\_account](#input\_disk\_encryption\_key\_service\_account) | The service account being used for the encryption request for the given KMS key. If absent, the Compute Engine default service account is used. | `string` | `null` | no |
| <a name="input_disk_labels"></a> [disk\_labels](#input\_disk\_labels) | Labels specific to the boot disk. These will be merged with var.labels. | `map(string)` | `{}` | no |
| <a name="input_disk_provisioned_iops"></a> [disk\_provisioned\_iops](#input\_disk\_provisioned\_iops) | Indicates how many IOPS to provision for the boot disk. This sets the number of I/O operations per second that the disk can handle. | `number` | `null` | no |
| <a name="input_disk_provisioned_throughput"></a> [disk\_provisioned\_throughput](#input\_disk\_provisioned\_throughput) | Indicates how much throughput to provision for the boot disk, in MB/s. This sets the amount of data that can be read or written from the disk per second. | `number` | `null` | no |
| <a name="input_disk_resource_manager_tags"></a> [disk\_resource\_manager\_tags](#input\_disk\_resource\_manager\_tags) | (Optional) A set of key/value resource manager tag pairs to bind to the instance disks. Keys must be in the format tagKeys/{tag\_key\_id}, and values are in the format tagValues/456. | `map(string)` | `{}` | no |
| <a name="input_disk_size_gb"></a> [disk\_size\_gb](#input\_disk\_size\_gb) | Boot disk size in GB. | `number` | `50` | no |
| <a name="input_disk_storage_pool"></a> [disk\_storage\_pool](#input\_disk\_storage\_pool) | Storage pool to use for the boot disk. Note that storage pools are only supported with Hyperdisk types. For boot disks, only hyperdisk-balanced is supported. You must provide an existing storage pool, as this module does not create new ones. | `string` | `null` | no |
| <a name="input_disk_type"></a> [disk\_type](#input\_disk\_type) | Boot disk type, can be either hyperdisk-balanced, pd-ssd, pd-standard, pd-balanced, or pd-extreme. | `string` | `"pd-ssd"` | no |
| <a name="input_enable_backup_controller"></a> [enable\_backup\_controller](#input\_enable\_backup\_controller) | Enables a secondary backup controller for High Availability. | `bool` | `false` | no |
| <a name="input_enable_bigquery_load"></a> [enable\_bigquery\_load](#input\_enable\_bigquery\_load) | Enables loading of cluster job usage into big query.<br/><br/>NOTE: Requires Google Bigquery API. | `bool` | `false` | no |
| <a name="input_enable_chs_gpu_health_check_epilog"></a> [enable\_chs\_gpu\_health\_check\_epilog](#input\_enable\_chs\_gpu\_health\_check\_epilog) | Enable a Cluster Health Sacnner(CHS) GPU health check that slurmd executes as an epilog script after completing a job step from a new job allocation.<br/>Compute nodes that fail GPU health check during epilog will be marked as drained. Find more details at:<br/>https://github.com/GoogleCloudPlatform/cluster-toolkit/tree/main/docs/CHS-Slurm.md | `bool` | `false` | no |
| <a name="input_enable_chs_gpu_health_check_prolog"></a> [enable\_chs\_gpu\_health\_check\_prolog](#input\_enable\_chs\_gpu\_health\_check\_prolog) | Enable a Cluster Health Sacnner(CHS) GPU health check that slurmd executes as a prolog script whenever it is asked to run a job step from a new job allocation. Compute nodes that fail GPU health check during prolog will be marked as drained. Find more details at:<br/>https://github.com/GoogleCloudPlatform/cluster-toolkit/tree/main/docs/CHS-Slurm.md | `bool` | `false` | no |
| <a name="input_enable_cleanup_compute"></a> [enable\_cleanup\_compute](#input\_enable\_cleanup\_compute) | Enables automatic cleanup of compute nodes and resource policies (e.g.<br/>placement groups) managed by this module, when cluster is destroyed.<br/><br/>*WARNING*: Toggling this off will impact the running workload.<br/>Deployed compute nodes will be destroyed. | `bool` | `true` | no |
| <a name="input_enable_confidential_vm"></a> [enable\_confidential\_vm](#input\_enable\_confidential\_vm) | Enable the Confidential VM configuration. Note: the instance image must support option. | `bool` | `false` | no |
| <a name="input_enable_controller_load_balancer"></a> [enable\_controller\_load\_balancer](#input\_enable\_controller\_load\_balancer) | Enables an Internal Load Balancer (ILB) in front of the controllers for stable Virtual IP and network-level failover. | `bool` | `false` | no |
| <a name="input_enable_controller_public_ips"></a> [enable\_controller\_public\_ips](#input\_enable\_controller\_public\_ips) | If set to true. The controller will have a random public IP assigned to it. Ignored if access\_config is set. | `bool` | `false` | no |
| <a name="input_enable_debug_logging"></a> [enable\_debug\_logging](#input\_enable\_debug\_logging) | Enables debug logging mode. | `bool` | `false` | no |
| <a name="input_enable_default_mounts"></a> [enable\_default\_mounts](#input\_enable\_default\_mounts) | Enable default global network storage from the controller<br/>- /home<br/>- /opt/apps | `bool` | `null` | no |
| <a name="input_enable_devel"></a> [enable\_devel](#input\_enable\_devel) | DEPRECATED: `enable_devel` is always on. | `bool` | `null` | no |
| <a name="input_enable_expedited_requeue"></a> [enable\_expedited\_requeue](#input\_enable\_expedited\_requeue) | Enables Expedited Requeue, which automatically requeues eligible jobs and grants them the highest priority upon node failure. (Usage: sbatch --requeue=expedite) | `bool` | `true` | no |
| <a name="input_enable_external_prolog_epilog"></a> [enable\_external\_prolog\_epilog](#input\_enable\_external\_prolog\_epilog) | Automatically enable a script that will execute prolog and epilog scripts<br/>shared by NFS from the controller to compute nodes. Find more details at:<br/>https://github.com/GoogleCloudPlatform/slurm-gcp/blob/master/tools/prologs-epilogs/README.md | `bool` | `null` | no |
| <a name="input_enable_health_check_start_only"></a> [enable\_health\_check\_start\_only](#input\_enable\_health\_check\_start\_only) | Adjusts the Slurm HealthCheckNodeState behavior to run health checks solely upon node initialization. This prevents continuous health check polling. | `bool` | `false` | no |
| <a name="input_enable_hybrid"></a> [enable\_hybrid](#input\_enable\_hybrid) | Enables use of hybrid controller mode. When true, controller\_hybrid\_config will<br/>be used instead of controller\_instance\_config and will disable login instances. | `bool` | `false` | no |
| <a name="input_enable_openmetrics"></a> [enable\_openmetrics](#input\_enable\_openmetrics) | Enable native Prometheus OpenMetrics telemetry via Slurm and Google Cloud Ops Agent | `bool` | `false` | no |
| <a name="input_enable_oslogin"></a> [enable\_oslogin](#input\_enable\_oslogin) | Enables Google Cloud os-login for user login and authentication for VMs.<br/>See https://cloud.google.com/compute/docs/oslogin | `bool` | `true` | no |
| <a name="input_enable_shielded_vm"></a> [enable\_shielded\_vm](#input\_enable\_shielded\_vm) | Enable the Shielded VM configuration. Note: the instance image must support option. | `bool` | `false` | no |
| <a name="input_enable_slurm_auth"></a> [enable\_slurm\_auth](#input\_enable\_slurm\_auth) | Enables slurm authentication instead of munge. | `bool` | `true` | no |
| <a name="input_enable_slurm_gcp_plugins"></a> [enable\_slurm\_gcp\_plugins](#input\_enable\_slurm\_gcp\_plugins) | DEPRECATED: Slurm GCP plugins have been deprecated.<br/>Instead of 'max\_hops' plugin please use the 'placement\_max\_distance' nodeset property.<br/>Instead of 'enable\_vpmu' plugin please use 'advanced\_machine\_features.performance\_monitoring\_unit' nodeset property. | `any` | `null` | no |
| <a name="input_enable_smt"></a> [enable\_smt](#input\_enable\_smt) | DEPRECATED: Use `advanced_machine_features.threads_per_core` instead. | `bool` | `null` | no |
| <a name="input_endpoint_versions"></a> [endpoint\_versions](#input\_endpoint\_versions) | Version of the API to use (The compute service is the only API currently supported) | <pre>object({<br/>    compute = string<br/>  })</pre> | <pre>{<br/>  "compute": "beta"<br/>}</pre> | no |
| <a name="input_epilog_scripts"></a> [epilog\_scripts](#input\_epilog\_scripts) | List of scripts to be used for Epilog. Programs for the slurmd to execute<br/>on every node when a user's job completes.<br/>See https://slurm.schedmd.com/slurm.conf.html#OPT_Epilog. | <pre>list(object({<br/>    filename = string<br/>    content  = optional(string)<br/>    source   = optional(string)<br/>  }))</pre> | `[]` | no |
| <a name="input_experimental"></a> [experimental](#input\_experimental) | Experimental Slurm settings. These features are subject to change and may be modified in future releases. | <pre>object({<br/>    enable_async_reply = optional(bool, false)<br/>  })</pre> | `{}` | no |
| <a name="input_extra_logging_flags"></a> [extra\_logging\_flags](#input\_extra\_logging\_flags) | The only available flag is `trace_api` | `map(bool)` | `{}` | no |
| <a name="input_extra_nfs_client_cidrs"></a> [extra\_nfs\_client\_cidrs](#input\_extra\_nfs\_client\_cidrs) | Additional IPv4 CIDR ranges allowed to mount NFS exports from the controller<br/>(/home, /opt/apps, the Slurm key directory and other controller-hosted<br/>network storage) and, when `create_nfs_firewall_rules` is `true`, allowed<br/>through a CIDR-wide priority-998 VPC firewall allow rule on the controller's<br/>primary VPC (`nic0`). By default exports are limited to the primary<br/>subnetwork ranges of the controller, login nodes, nodesets and dynamic<br/>nodesets (`nodeset_dyn`). Add ranges here for clients that need both NFS<br/>export access and a CIDR-wide priority-998 firewall allow rule, such as<br/>untagged externally managed dynamic nodes or hosts in peered VPCs (including<br/>peered GKE clusters, since `source_tags` do not cross VPC peering). For<br/>clients already covered by a same-VPC tag-scoped firewall rule (such as<br/>same-VPC GKE nodesets in a separate subnetwork or tagged dynamic nodes), or<br/>for Private Service Connect consumer networks reaching the controller via<br/>`controller_network_attachment` (which arrives on `nic1` and is governed by<br/>consumer-VPC firewall rules), use `extra_nfs_export_cidrs` instead so no<br/>CIDR-wide firewall rule is opened on the controller's primary VPC. Listing a<br/>range in both variables still opens the firewall allow rule when<br/>`create_nfs_firewall_rules` is `true`. Entries must be canonical IPv4 CIDR<br/>ranges of /8 or narrower (no host bits or leading zeros). After changing<br/>this on a running cluster, redeploy and then run<br/>`sudo /slurm/scripts/setup_network_storage.py --refresh-exports` on the<br/>controller to update its exports. | `list(string)` | `[]` | no |
| <a name="input_extra_nfs_export_cidrs"></a> [extra\_nfs\_export\_cidrs](#input\_extra\_nfs\_export\_cidrs) | Additional IPv4 CIDR ranges added to the controller's NFS exports<br/>(`/etc/exports.d/slurm.exports`) without creating a CIDR-wide VPC firewall<br/>allow rule. Use this when clients live outside the cluster's exported<br/>subnetworks and either already have same-VPC tag-scoped or operator-managed<br/>(priority 998 or less) firewall access to the controller — such as a<br/>same-VPC `gke-nodeset` in a separate subnetwork (add its primary IPv4 node<br/>range, not secondary Pod/Service ranges, when `create_nfs_firewall_rule` is<br/>`true` or covered by your own allow rule) or externally managed dynamic<br/>nodes in the controller's VPC tagged with the Slurm cluster name — or reach<br/>the controller over a Private Service Connect `controller_network_attachment`<br/>(which arrives on `nic1` and is governed by consumer-VPC firewall rules).<br/>Clients in peered VPCs cannot use `source_tags` and still require<br/>`extra_nfs_client_cidrs`. Listing a range in both `extra_nfs_export_cidrs`<br/>and `extra_nfs_client_cidrs` still opens the firewall allow rule when<br/>`create_nfs_firewall_rules` is `true`. Entries must be canonical IPv4 CIDR<br/>ranges of /8 or narrower (no host bits or leading zeros). After changing<br/>this on a running cluster, redeploy and then run<br/>`sudo /slurm/scripts/setup_network_storage.py --refresh-exports` on the<br/>controller to update its exports. | `list(string)` | `[]` | no |
| <a name="input_gcloud_path_override"></a> [gcloud\_path\_override](#input\_gcloud\_path\_override) | Directory of the gcloud executable to be used during cleanup | `string` | `""` | no |
| <a name="input_guest_accelerator"></a> [guest\_accelerator](#input\_guest\_accelerator) | List of the type and count of accelerator cards attached to the instance. | <pre>list(object({<br/>    type  = string,<br/>    count = number<br/>  }))</pre> | `[]` | no |
| <a name="input_health_check"></a> [health\_check](#input\_health\_check) | Health check and autohealing configuration for controller HA instance groups. | <pre>object({<br/>    type                 = optional(string, "tcp")<br/>    port                 = optional(number, 6818)<br/>    initial_delay_sec    = optional(number, 900)<br/>    check_interval_sec   = optional(number, 60)<br/>    timeout_sec          = optional(number, 10)<br/>    healthy_threshold    = optional(number, 2)<br/>    unhealthy_threshold  = optional(number, 5)<br/>    enable_logging       = optional(bool, true)<br/>    request_path         = optional(string, "/healthz")<br/>    create_firewall_rule = optional(bool, true)<br/>    port_name            = optional(string, "slurmctld")<br/>  })</pre> | `{}` | no |
| <a name="input_hybrid_conf"></a> [hybrid\_conf](#input\_hybrid\_conf) | The hybrid configuration | <pre>object({<br/>    slurm_bin_dir           = optional(string)<br/>    slurm_log_dir           = optional(string)<br/>    slurm_control_host      = string<br/>    slurm_control_host_port = optional(string)<br/>    slurm_control_addr      = optional(string)<br/>    slurm_uid               = optional(number)<br/>    slurm_gid               = optional(number)<br/>    service_account_email   = optional(string)<br/>    google_app_cred_path    = optional(string)<br/>    slurm_version           = optional(string)<br/>  })</pre> | `null` | no |
| <a name="input_install_dir"></a> [install\_dir](#input\_install\_dir) | Directory where the hybrid configuration directory will be installed on the<br/>on-premise controller (e.g. /etc/slurm/hybrid). This updates the prefix path<br/>for the resume and suspend scripts in the generated `cloud.conf` file.<br/><br/>This variable should be used when the TerraformHost and the SlurmctldHost<br/>are different.<br/><br/>This will default to var.output\_dir if null. | `string` | `null` | no |
| <a name="input_instance_image"></a> [instance\_image](#input\_instance\_image) | Defines the image that will be used in the Slurm controller VM instance.<br/><br/>Expected Fields:<br/>name: The name of the image. Mutually exclusive with family.<br/>family: The image family to use. Mutually exclusive with name.<br/>project: The project where the image is hosted.<br/><br/>For more information on creating custom images that comply with Slurm on GCP<br/>see the "Slurm on GCP Custom Images" section in docs/vm-images.md. | `map(string)` | <pre>{<br/>  "family": "aci-cpu-rocky-linux-9-slurm-2605-amd64",<br/>  "project": "advanced-compute-images"<br/>}</pre> | no |
| <a name="input_instance_image_custom"></a> [instance\_image\_custom](#input\_instance\_image\_custom) | A flag that designates that the user is aware that they are requesting<br/>to use a custom and potentially incompatible image for this Slurm on<br/>GCP module.<br/><br/>If the field is set to false, only the compatible families and project<br/>names will be accepted.  The deployment will fail with any other image<br/>family or name.  If set to true, no checks will be done.<br/><br/>See: https://goo.gle/hpc-slurm-images | `bool` | `false` | no |
| <a name="input_instance_template"></a> [instance\_template](#input\_instance\_template) | DEPRECATED: Instance template can not be specified for controller. | `string` | `null` | no |
| <a name="input_labels"></a> [labels](#input\_labels) | Labels, provided as a map. | `map(string)` | `{}` | no |
| <a name="input_login_network_storage"></a> [login\_network\_storage](#input\_login\_network\_storage) | An array of network attached storage mounts to be configured on all login nodes. | <pre>list(object({<br/>    server_ip               = string,<br/>    remote_mount            = string,<br/>    local_mount             = string,<br/>    local_mount_owner       = optional(string)<br/>    local_mount_permissions = optional(string)<br/>    fs_type                 = string,<br/>    mount_options           = string,<br/>  }))</pre> | `[]` | no |
| <a name="input_login_nodes"></a> [login\_nodes](#input\_login\_nodes) | List of slurm login instance definitions. | <pre>list(object({<br/>    group_name = string<br/>    access_config = optional(list(object({<br/>      nat_ip       = string<br/>      network_tier = string<br/>    })))<br/>    additional_disks = optional(list(object({<br/>      disk_name                           = optional(string)<br/>      device_name                         = optional(string)<br/>      disk_size_gb                        = optional(number)<br/>      disk_type                           = optional(string)<br/>      disk_storage_pool                   = optional(string)<br/>      disk_provisioned_iops               = optional(number)<br/>      disk_provisioned_throughput         = optional(number)<br/>      disk_labels                         = optional(map(string), {})<br/>      auto_delete                         = optional(bool, true)<br/>      boot                                = optional(bool, false)<br/>      disk_resource_manager_tags          = optional(map(string), {})<br/>      disk_encryption_key                 = optional(string)<br/>      disk_encryption_key_service_account = optional(string)<br/>    })), [])<br/>    additional_networks = optional(list(object({<br/>      access_config = optional(list(object({<br/>        nat_ip       = string<br/>        network_tier = string<br/>      })), [])<br/>      alias_ip_range = optional(list(object({<br/>        ip_cidr_range         = string<br/>        subnetwork_range_name = string<br/>      })), [])<br/>      ipv6_access_config = optional(list(object({<br/>        network_tier = string<br/>      })), [])<br/>      network            = optional(string)<br/>      network_attachment = optional(string)<br/>      network_ip         = optional(string, "")<br/>      nic_type           = optional(string)<br/>      queue_count        = optional(number)<br/>      stack_type         = optional(string)<br/>      subnetwork         = optional(string)<br/>      subnetwork_project = optional(string)<br/>    })), [])<br/>    bandwidth_tier              = optional(string, "platform_default")<br/>    can_ip_forward              = optional(bool, false)<br/>    disk_auto_delete            = optional(bool, true)<br/>    disk_labels                 = optional(map(string), {})<br/>    disk_resource_manager_tags  = optional(map(string), {})<br/>    disk_size_gb                = optional(number)<br/>    disk_type                   = optional(string, "n1-standard-1")<br/>    disk_storage_pool           = optional(string)<br/>    disk_provisioned_iops       = optional(number)<br/>    disk_provisioned_throughput = optional(number)<br/>    enable_confidential_vm      = optional(bool, false)<br/>    enable_oslogin              = optional(bool, true)<br/>    enable_shielded_vm          = optional(bool, false)<br/>    gpu = optional(object({<br/>      count = number<br/>      type  = string<br/>    }))<br/>    labels       = optional(map(string), {})<br/>    machine_type = optional(string)<br/>    advanced_machine_features = object({<br/>      enable_nested_virtualization = optional(bool)<br/>      threads_per_core             = optional(number)<br/>      turbo_mode                   = optional(string)<br/>      visible_core_count           = optional(number)<br/>      performance_monitoring_unit  = optional(string)<br/>      enable_uefi_networking       = optional(bool)<br/>    })<br/>    metadata              = optional(map(string), {})<br/>    min_cpu_platform      = optional(string)<br/>    num_instances         = optional(number, 1)<br/>    on_host_maintenance   = optional(string)<br/>    preemptible           = optional(bool, false)<br/>    region                = optional(string)<br/>    resource_manager_tags = optional(map(string), {})<br/>    service_account = optional(object({<br/>      email  = optional(string)<br/>      scopes = optional(list(string), ["https://www.googleapis.com/auth/cloud-platform"])<br/>    }))<br/>    shielded_instance_config = optional(object({<br/>      enable_integrity_monitoring = optional(bool, true)<br/>      enable_secure_boot          = optional(bool, true)<br/>      enable_vtpm                 = optional(bool, true)<br/>    }))<br/>    source_image_family                 = optional(string)<br/>    source_image_project                = optional(string)<br/>    source_image                        = optional(string)<br/>    static_ips                          = optional(list(string), [])<br/>    subnetwork                          = string<br/>    spot                                = optional(bool, false)<br/>    tags                                = optional(list(string), [])<br/>    zone                                = optional(string)<br/>    termination_action                  = optional(string)<br/>    disk_encryption_key                 = optional(string)<br/>    disk_encryption_key_service_account = optional(string)<br/>    startup_script = optional(list(object({<br/>      filename = string<br/>      content  = string<br/>    })), [])<br/>  }))</pre> | `[]` | no |
| <a name="input_login_startup_script"></a> [login\_startup\_script](#input\_login\_startup\_script) | Startup script used by the login VMs. | `string` | `"# no-op"` | no |
| <a name="input_login_startup_scripts_timeout"></a> [login\_startup\_scripts\_timeout](#input\_login\_startup\_scripts\_timeout) | The timeout (seconds) applied to each script in login\_startup\_scripts. If<br/>any script exceeds this timeout, then the instance setup process is considered<br/>failed and handled accordingly.<br/><br/>NOTE: When set to 0, the timeout is considered infinite and thus disabled. | `number` | `300` | no |
| <a name="input_machine_type"></a> [machine\_type](#input\_machine\_type) | Machine type to create. | `string` | `"c2-standard-4"` | no |
| <a name="input_metadata"></a> [metadata](#input\_metadata) | Metadata, provided as a map. | `map(string)` | `{}` | no |
| <a name="input_min_cpu_platform"></a> [min\_cpu\_platform](#input\_min\_cpu\_platform) | Specifies a minimum CPU platform. Applicable values are the friendly names of<br/>CPU platforms, such as Intel Haswell or Intel Skylake. See the complete list:<br/>https://cloud.google.com/compute/docs/instances/specify-min-cpu-platform | `string` | `null` | no |
| <a name="input_munge_mount"></a> [munge\_mount](#input\_munge\_mount) | Remote munge mount for compute and login nodes to acquire the munge.key.<br/>By default, the munge mount server will be assumed to be the<br/>`var.slurm_control_host` (or `var.slurm_control_addr` if non-null) when<br/>`server_ip=null`. | <pre>object({<br/>    server_ip     = string<br/>    remote_mount  = string<br/>    fs_type       = string<br/>    mount_options = string<br/>  })</pre> | <pre>{<br/>  "fs_type": "nfs",<br/>  "mount_options": "",<br/>  "remote_mount": "/etc/munge/",<br/>  "server_ip": null<br/>}</pre> | no |
| <a name="input_named_ports"></a> [named\_ports](#input\_named\_ports) | Named ports for the controller instance group. | <pre>list(object({<br/>    name = string<br/>    port = number<br/>  }))</pre> | `[]` | no |
| <a name="input_network_storage"></a> [network\_storage](#input\_network\_storage) | An array of network attached storage mounts to be configured on all instances. | <pre>list(object({<br/>    server_ip               = string,<br/>    remote_mount            = string,<br/>    local_mount             = string,<br/>    local_mount_owner       = optional(string)<br/>    local_mount_permissions = optional(string)<br/>    fs_type                 = string,<br/>    mount_options           = string,<br/>    client_install_runner   = optional(map(string))<br/>    mount_runner            = optional(map(string))<br/>  }))</pre> | `[]` | no |
| <a name="input_nfs_export_root_squash"></a> [nfs\_export\_root\_squash](#input\_nfs\_export\_root\_squash) | If true, export cluster-internal controller mounts (/home, /opt/apps and<br/>other controller-hosted network storage) with root\_squash instead of<br/>no\_root\_squash. Root on login and compute nodes then cannot write to these<br/>mounts as root, which breaks tasks such as creating home directories on first<br/>login or installing software into /opt/apps as root. The Slurm key directory<br/>and GCS bucket mount always remain exported `ro,no_root_squash`. After<br/>changing this on a running cluster, redeploy and then run<br/>`sudo /slurm/scripts/setup_network_storage.py --refresh-exports` on the<br/>controller to update its exports. | `bool` | `false` | no |
| <a name="input_nodeset"></a> [nodeset](#input\_nodeset) | Define nodesets, as a list. | <pre>list(object({<br/>    node_count_static      = optional(number, 0)<br/>    node_count_dynamic_max = optional(number, 1)<br/>    node_conf              = optional(map(string), {})<br/>    nodeset_name           = string<br/>    additional_disks = optional(list(object({<br/>      disk_name                   = optional(string)<br/>      device_name                 = optional(string)<br/>      disk_size_gb                = optional(number)<br/>      disk_type                   = optional(string)<br/>      disk_storage_pool           = optional(string)<br/>      disk_provisioned_iops       = optional(number)<br/>      disk_provisioned_throughput = optional(number)<br/>      disk_labels                 = optional(map(string), {})<br/>      auto_delete                 = optional(bool, true)<br/>      boot                        = optional(bool, false)<br/>      disk_resource_manager_tags  = optional(map(string), {})<br/>    })), [])<br/>    bandwidth_tier                      = optional(string, "platform_default")<br/>    can_ip_forward                      = optional(bool, false)<br/>    disk_auto_delete                    = optional(bool, true)<br/>    disk_labels                         = optional(map(string), {})<br/>    disk_resource_manager_tags          = optional(map(string), {})<br/>    disk_size_gb                        = optional(number)<br/>    disk_type                           = optional(string)<br/>    disk_storage_pool                   = optional(string)<br/>    disk_provisioned_iops               = optional(number)<br/>    disk_provisioned_throughput         = optional(number)<br/>    disk_encryption_key                 = optional(string)<br/>    disk_encryption_key_service_account = optional(string)<br/>    enable_confidential_vm              = optional(bool, false)<br/>    confidential_instance_type          = optional(string)<br/>    enable_placement                    = optional(bool, false)<br/>    placement_max_distance              = optional(number, null)<br/>    enable_oslogin                      = optional(bool, true)<br/>    enable_shielded_vm                  = optional(bool, false)<br/>    enable_maintenance_reservation      = optional(bool, false)<br/>    enable_opportunistic_maintenance    = optional(bool, false)<br/>    gpu = optional(object({<br/>      count = number<br/>      type  = string<br/>    }))<br/>    # Resolved GPU count per VM, used to derive accelerator topology slice sizes.<br/>    # Declared explicitly so it is not dropped during object type conversion.<br/>    gpu_count            = optional(number)<br/>    accelerator_topology = optional(string, null)<br/>    dws_flex = object({<br/>      enabled          = bool<br/>      max_run_duration = number<br/>      use_job_duration = bool<br/>      use_bulk_insert  = bool<br/>    })<br/>    provisioning_engine = optional(string, "AUTO")<br/>    labels              = optional(map(string), {})<br/>    machine_type        = optional(string)<br/>    advanced_machine_features = object({<br/>      enable_nested_virtualization = optional(bool)<br/>      threads_per_core             = optional(number)<br/>      turbo_mode                   = optional(string)<br/>      visible_core_count           = optional(number)<br/>      performance_monitoring_unit  = optional(string)<br/>      enable_uefi_networking       = optional(bool)<br/>    })<br/>    maintenance_interval     = optional(string)<br/>    instance_properties_json = string<br/>    metadata                 = optional(map(string), {})<br/>    min_cpu_platform         = optional(string)<br/>    network_tier             = optional(string, "STANDARD")<br/>    network_storage = optional(list(object({<br/>      server_ip               = string<br/>      remote_mount            = string<br/>      local_mount             = string<br/>      local_mount_owner       = optional(string)<br/>      local_mount_permissions = optional(string)<br/>      fs_type                 = string<br/>      mount_options           = string<br/>      client_install_runner   = optional(map(string))<br/>      mount_runner            = optional(map(string))<br/>    })), [])<br/>    on_host_maintenance   = optional(string)<br/>    preemptible           = optional(bool, false)<br/>    region                = optional(string)<br/>    resource_manager_tags = optional(map(string), {})<br/>    service_account = optional(object({<br/>      email  = optional(string)<br/>      scopes = optional(list(string), ["https://www.googleapis.com/auth/cloud-platform"])<br/>    }))<br/>    shielded_instance_config = optional(object({<br/>      enable_integrity_monitoring = optional(bool, true)<br/>      enable_secure_boot          = optional(bool, true)<br/>      enable_vtpm                 = optional(bool, true)<br/>    }))<br/>    source_image_family  = optional(string)<br/>    source_image_project = optional(string)<br/>    source_image         = optional(string)<br/>    subnetwork_self_link = string<br/>    additional_networks = optional(list(object({<br/>      network            = optional(string)<br/>      subnetwork         = optional(string)<br/>      subnetwork_project = optional(string)<br/>      network_attachment = optional(string)<br/>      network_ip         = optional(string, "")<br/>      nic_type           = optional(string)<br/>      stack_type         = optional(string)<br/>      queue_count        = optional(number)<br/>      access_config = optional(list(object({<br/>        nat_ip       = string<br/>        network_tier = string<br/>      })), [])<br/>      ipv6_access_config = optional(list(object({<br/>        network_tier = string<br/>      })), [])<br/>      alias_ip_range = optional(list(object({<br/>        ip_cidr_range         = string<br/>        subnetwork_range_name = string<br/>      })), [])<br/>    })), [])<br/>    access_config = optional(list(object({<br/>      nat_ip       = string<br/>      network_tier = string<br/>    })))<br/>    spot               = optional(bool, false)<br/>    tags               = optional(list(string), [])<br/>    termination_action = optional(string)<br/>    reservation_name   = optional(string)<br/>    future_reservation = string<br/>    startup_script = optional(list(object({<br/>      filename = string<br/>    content = string })), [])<br/><br/>    zone_target_shape = string<br/>    zone_policy_allow = set(string)<br/>    zone_policy_deny  = set(string)<br/><br/>    instance_flexibility_policy = optional(object({<br/>      instance_selections = list(object({<br/>        name          = optional(string)<br/>        rank          = optional(number, 1)<br/>        machine_types = set(string)<br/>      }))<br/>    }))<br/>  }))</pre> | `[]` | no |
| <a name="input_nodeset_dyn"></a> [nodeset\_dyn](#input\_nodeset\_dyn) | Defines dynamic nodesets, as a list. | <pre>list(object({<br/>    nodeset_name         = string<br/>    nodeset_feature      = string<br/>    subnetwork_self_link = optional(string)<br/>  }))</pre> | `[]` | no |
| <a name="input_on_host_maintenance"></a> [on\_host\_maintenance](#input\_on\_host\_maintenance) | Instance availability Policy. | `string` | `"MIGRATE"` | no |
| <a name="input_output_dir"></a> [output\_dir](#input\_output\_dir) | Directory where this module will write its files to. These files include:<br/>cloud.conf; cloud\_gres.conf; config.yaml; resume.py; suspend.py; and util.py. | `string` | `null` | no |
| <a name="input_partitions"></a> [partitions](#input\_partitions) | Cluster partitions as a list. See module slurm\_partition. | <pre>list(object({<br/>    partition_name        = string<br/>    partition_conf        = optional(map(string), {})<br/>    partition_nodeset     = optional(list(string), [])<br/>    partition_nodeset_dyn = optional(list(string), [])<br/>    enable_job_exclusive  = optional(bool, false)<br/>  }))</pre> | `[]` | no |
| <a name="input_preemptible"></a> [preemptible](#input\_preemptible) | Allow the instance to be preempted. | `bool` | `false` | no |
| <a name="input_project_id"></a> [project\_id](#input\_project\_id) | Project ID to create resources in. | `string` | n/a | yes |
| <a name="input_prolog_scripts"></a> [prolog\_scripts](#input\_prolog\_scripts) | List of scripts to be used for Prolog. Programs for the slurmd to execute<br/>whenever it is asked to run a job step from a new job allocation.<br/>See https://slurm.schedmd.com/slurm.conf.html#OPT_Prolog. | <pre>list(object({<br/>    filename = string<br/>    content  = optional(string)<br/>    source   = optional(string)<br/>  }))</pre> | `[]` | no |
| <a name="input_region"></a> [region](#input\_region) | The default region to place resources in. | `string` | n/a | yes |
| <a name="input_resource_manager_tags"></a> [resource\_manager\_tags](#input\_resource\_manager\_tags) | (Optional) A set of key/value resource manager tag pairs to bind to the instances. Keys must be in the format tagKeys/{tag\_key\_id}, and values are in the format tagValues/456. | `map(string)` | `{}` | no |
| <a name="input_service_account"></a> [service\_account](#input\_service\_account) | DEPRECATED: Use `service_account_email` and `service_account_scopes` instead. | <pre>object({<br/>    email  = string<br/>    scopes = set(string)<br/>  })</pre> | `null` | no |
| <a name="input_service_account_email"></a> [service\_account\_email](#input\_service\_account\_email) | Service account e-mail address to attach to the controller instance. | `string` | `null` | no |
| <a name="input_service_account_scopes"></a> [service\_account\_scopes](#input\_service\_account\_scopes) | Scopes to attach to the controller instance. | `set(string)` | <pre>[<br/>  "https://www.googleapis.com/auth/cloud-platform"<br/>]</pre> | no |
| <a name="input_shielded_instance_config"></a> [shielded\_instance\_config](#input\_shielded\_instance\_config) | Shielded VM configuration for the instance. Note: not used unless<br/>enable\_shielded\_vm is 'true'.<br/>  enable\_integrity\_monitoring : Compare the most recent boot measurements to the<br/>  integrity policy baseline and return a pair of pass/fail results depending on<br/>  whether they match or not.<br/>  enable\_secure\_boot : Verify the digital signature of all boot components, and<br/>  halt the boot process if signature verification fails.<br/>  enable\_vtpm : Use a virtualized trusted platform module, which is a<br/>  specialized computer chip you can use to encrypt objects like keys and<br/>  certificates. | <pre>object({<br/>    enable_integrity_monitoring = bool<br/>    enable_secure_boot          = bool<br/>    enable_vtpm                 = bool<br/>  })</pre> | <pre>{<br/>  "enable_integrity_monitoring": true,<br/>  "enable_secure_boot": true,<br/>  "enable_vtpm": true<br/>}</pre> | no |
| <a name="input_slurm_bucket_kms_key"></a> [slurm\_bucket\_kms\_key](#input\_slurm\_bucket\_kms\_key) | Customer-managed encryption key self-link to use for the Slurm configuration bucket. | `string` | `null` | no |
| <a name="input_slurm_cluster_name"></a> [slurm\_cluster\_name](#input\_slurm\_cluster\_name) | Cluster name, used for resource naming and slurm accounting.<br/>If not provided it will default to the first 8 characters of the deployment name (removing any invalid characters). | `string` | `null` | no |
| <a name="input_slurm_conf_template"></a> [slurm\_conf\_template](#input\_slurm\_conf\_template) | Slurm slurm.conf template. Content of the file in 'slurm\_conf\_tpl' is used if this is not set. | `string` | `null` | no |
| <a name="input_slurm_conf_tpl"></a> [slurm\_conf\_tpl](#input\_slurm\_conf\_tpl) | Slurm slurm.conf template file path. This path is used only if raw content is not provided in 'slurm\_conf\_template'. | `string` | `null` | no |
| <a name="input_slurm_control_host_port"></a> [slurm\_control\_host\_port](#input\_slurm\_control\_host\_port) | The port number that the Slurm controller, slurmctld, listens to for work. | `string` | `"6818"` | no |
| <a name="input_slurm_key_mount"></a> [slurm\_key\_mount](#input\_slurm\_key\_mount) | Remote mount for compute and login nodes to acquire the slurm.key. | <pre>object({<br/>    server_ip     = string<br/>    remote_mount  = string<br/>    fs_type       = string<br/>    mount_options = string<br/>  })</pre> | `null` | no |
| <a name="input_slurmdbd_conf_tpl"></a> [slurmdbd\_conf\_tpl](#input\_slurmdbd\_conf\_tpl) | Slurm slurmdbd.conf template file path. | `string` | `null` | no |
| <a name="input_static_ips"></a> [static\_ips](#input\_static\_ips) | List of static IPs for VM instances. | `list(string)` | `[]` | no |
| <a name="input_subnetwork_self_link"></a> [subnetwork\_self\_link](#input\_subnetwork\_self\_link) | Subnet to deploy to. | `string` | n/a | yes |
| <a name="input_subnetwork_stack_type"></a> [subnetwork\_stack\_type](#input\_subnetwork\_stack\_type) | Stack type of the subnet to deploy to. | `string` | `"IPV4_ONLY"` | no |
| <a name="input_tags"></a> [tags](#input\_tags) | Network tag list. | `list(string)` | `[]` | no |
| <a name="input_task_epilog_scripts"></a> [task\_epilog\_scripts](#input\_task\_epilog\_scripts) | List of scripts to be used for TaskEpilog. Programs for the slurmd to execute<br/>as the slurm job's owner after termination of each task.<br/>See https://slurm.schedmd.com/slurm.conf.html#OPT_TaskEpilog. | <pre>list(object({<br/>    filename = string<br/>    content  = optional(string)<br/>    source   = optional(string)<br/>  }))</pre> | `[]` | no |
| <a name="input_task_prolog_scripts"></a> [task\_prolog\_scripts](#input\_task\_prolog\_scripts) | List of scripts to be used for TaskProlog. Programs for the slurmd to execute<br/>as the slurm job's owner prior to initiation of each task.<br/>See https://slurm.schedmd.com/slurm.conf.html#OPT_TaskProlog. | <pre>list(object({<br/>    filename = string<br/>    content  = optional(string)<br/>    source   = optional(string)<br/>  }))</pre> | `[]` | no |
| <a name="input_universe_domain"></a> [universe\_domain](#input\_universe\_domain) | Domain address for alternate API universe | `string` | `"googleapis.com"` | no |
| <a name="input_zone"></a> [zone](#input\_zone) | Zone where the instances should be created. If not specified, instances will be<br/>spread across available zones in the region. | `string` | `null` | no |

## Outputs

| Name | Description |
| ---- | ----------- |
| <a name="output_controller_instance_group"></a> [controller\_instance\_group](#output\_controller\_instance\_group) | Self-link of the controller instance group (zonal or regional) if HA is enabled. |
| <a name="output_controller_instance_names"></a> [controller\_instance\_names](#output\_controller\_instance\_names) | Names of the controller instances when HA is enabled. |
| <a name="output_controller_mig_id"></a> [controller\_mig\_id](#output\_controller\_mig\_id) | Fully qualified group manager id (zonal or regional). |
| <a name="output_controller_mig_name"></a> [controller\_mig\_name](#output\_controller\_mig\_name) | Name of the controller Managed Instance Group. |
| <a name="output_instructions"></a> [instructions](#output\_instructions) | Post deployment instructions. |
| <a name="output_munge_deprecation_warning"></a> [munge\_deprecation\_warning](#output\_munge\_deprecation\_warning) | Deprecation warning for legacy MUNGE authentication. |
| <a name="output_slurm_bucket"></a> [slurm\_bucket](#output\_slurm\_bucket) | GCS Bucket of Slurm cluster file storage. |
| <a name="output_slurm_bucket_dir"></a> [slurm\_bucket\_dir](#output\_slurm\_bucket\_dir) | Path directory within `bucket_name` for Slurm cluster file storage. |
| <a name="output_slurm_bucket_name"></a> [slurm\_bucket\_name](#output\_slurm\_bucket\_name) | GCS Bucket name of Slurm cluster file storage. |
| <a name="output_slurm_bucket_path"></a> [slurm\_bucket\_path](#output\_slurm\_bucket\_path) | Bucket path used by cluster. |
| <a name="output_slurm_cluster_name"></a> [slurm\_cluster\_name](#output\_slurm\_cluster\_name) | Slurm cluster name. |
| <a name="output_slurm_control_host_port"></a> [slurm\_control\_host\_port](#output\_slurm\_control\_host\_port) | The port number that the Slurm controller, slurmctld, listens to for work. |
| <a name="output_slurm_controller_instance"></a> [slurm\_controller\_instance](#output\_slurm\_controller\_instance) | Compute instance of controller node |
| <a name="output_slurm_login_instances"></a> [slurm\_login\_instances](#output\_slurm\_login\_instances) | Compute instances of login nodes |
<!-- END OF PRE-COMMIT-TERRAFORM DOCS HOOK -->
