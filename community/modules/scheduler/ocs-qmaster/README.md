## Description

This module creates the qmaster host of an [Open Cluster Scheduler][ocs] (OCS)
cluster. Open Cluster Scheduler is the open source successor of Sun Grid
Engine; jobs are submitted with `qsub`, `qrsh` and its other commands.

On its first boot the host installs the scheduler into a directory on a shared
file system (`sge_root`), with [munge] authentication and TLS encryption. The
host is also the place to log in to and to submit jobs from.

Execution hosts come from the [ocs-execd] module. They are not installed and
not registered one by one: the qmaster is configured with

```text
qmaster_params   ALLOW_ANY_SUBMITHOSTS=true,AUTO_ADD_HOSTS=<network>:@allhosts,AUTO_REMOVE_HOSTS_AFTER=<time>
```

so a host whose address lies in `<network>` adds itself when its execution
daemon starts, with as many slots as it has processors, and is removed again
when it has been gone for `<time>`. This needs release 9.1.7 or newer. Other
entries of `qmaster_params` that an administrator adds are kept. The module
adds two more entries, see "Jobs on lost hosts" below.

[ocs]: https://github.com/hpc-gridware/clusterscheduler
[munge]: https://dun.github.io/munge/
[ocs-execd]: ../../compute/ocs-execd/README.md

### Example

```yaml
- id: network
  source: modules/network/vpc

- id: homefs
  source: modules/file-system/filestore
  use: [network]
  settings:
    local_mount: /home

- id: ocs_qmaster
  source: community/modules/scheduler/ocs-qmaster
  use: [network, homefs]
  settings:
    sge_root: /home/ocs
  outputs: [instructions]

- id: ocs_execd
  source: community/modules/compute/ocs-execd
  use: [network, homefs, ocs_qmaster]
  settings:
    target_size: 2
```

A complete blueprint is [hpc-ocs.yaml].

[hpc-ocs.yaml]: ../../../examples/hpc-ocs.yaml

### Requirements

* **A shared file system for `sge_root`.** `sge_root` must be a subdirectory
  of one of the file systems in the `use` list (NFS or Lustre), for example
  `/home/ocs` on a file system mounted at `/home`, and the execution hosts must
  use the same file systems. The directory must be empty or absent before the
  first boot: the host refuses a directory that holds anything it did not put
  there, because everything below `sge_root` is given to the admin user of the
  scheduler. The file system must not squash root: the daemons read the
  installation as root. Filestore does not squash root by default.
* **Access to packages.** The host installs `munge` and `libtirpc` from the
  repositories of the distribution and downloads the scheduler from
  `open.clusterscheduler.io`. The [vpc] module creates the Cloud NAT that this
  needs. The host has no public address.
* **Rocky Linux or RHEL 9.** The boot scripts use `dnf`. The daemons need
  OpenSSL 3 for TLS, which release 9 has. On release 8 the boot script
  installs the package `openssl3` from EPEL, which needs access to that
  repository; release 8 has not been tested with this module.
* **The network range.** The [vpc] module provides `subnetwork_address`. With
  a network module that does not, set it to the range of the subnetwork.
* **Name resolution.** A host is accepted only if the name it announces is the
  name its address resolves back to. The internal DNS of Compute Engine
  provides that. All hosts of a cluster must be in one zone.

[vpc]: ../../../../modules/network/vpc/README.md

### Installing other packages

By default the module downloads Open Cluster Scheduler `scheduler_version` from
the public download site and checks every file against the md5sum file of the
release. The checksum detects a damaged download, it is not a signature.

To install from your own copy, for example in a project without access to the
internet or to install Gridware Cluster Scheduler, put the packages of one
release and its md5sum file into a bucket and set `packages_uri`:

```yaml
- id: ocs_qmaster
  source: community/modules/scheduler/ocs-qmaster
  use: [network, homefs]
  settings:
    sge_root: /home/gcs
    scheduler_version: 9.1.7
    packages_uri: gs://my-bucket/gridware/9.1.7
    extra_packages: [slurm-shim]
```

The module expects `<product>-<version>-common.tar.gz`,
`<product>-<version>-bin-<arch>.tar.gz` (`lx-amd64` or `lx-arm64`),
`<product>-<version>-doc.tar.gz` and `<product>-<version>-md5sum.txt`. The
product (`ocs`, `gcs`) is taken from the file names. `extra_packages` names
further packages of the release to unpack into `sge_root`. The service account
of the host needs read access to the bucket.

### Running your own setup on the hosts

`qmaster_runner` takes [startup-script runners][runners] that run on the
qmaster host after the scheduler is installed and configured, so they can use
`qconf` and everything in `sge_root`: to add queues or parallel environments,
or to start tools that come with the packages. The [ocs-execd] module has
`execd_runner` for the execution hosts. A module that outputs `qmaster_runner`
and `execd_runner` can be wired with `use`.

Runners run as root on every boot and must be safe to repeat. Their
destinations must be unique. `/usr/local/sbin/ocs-wait-ready` blocks until the
installation is complete.

[runners]: ../../../../modules/scripts/startup-script/README.md

### Is the cluster ready?

`gcluster deploy` returns when the VMs exist, before the scheduler is
installed. The boot script of each host publishes its state as a guest
attribute, `running`, `ready` or `failed`:

```shell
gcloud compute instances get-guest-attributes <deployment_name>-qmaster \
  --zone <zone> --query-path ocs/status --format 'value(value)'
```

The `instructions` output prints the command with the names filled in. After
`failed`, see `/var/log/ocs-init.log` on the host, fix the cause, and run the
boot script again with `sudo google_metadata_script_runner startup` or by
rebooting. An execution host reports `ready` when it is set up; it joins the
cluster when the qmaster host is ready.

### Security

* The cluster runs with `security_mode munge,tls`: munge authenticates users
  and hosts, TLS encrypts the communication. `enable_tls = false` installs it
  with munge alone, see "Host names and TLS" below. The setting applies when
  the cluster is installed; a later change is reported as an error.
* The admin user of the scheduler, `ocsadmin`, owns the installation that
  root runs on every host, so treat it like root.
* Jobs can use the credentials of the VM they run on. The default scopes
  therefore allow only reading Cloud Storage and writing logs and metrics.
  With broader scopes and the default Compute Engine service account, a job
  could change the startup script of the qmaster host. Use a dedicated service
  account (`service_account_email`). The module lets it read the bucket of
  the startup scripts; give it read access to the bucket of `packages_uri`,
  if set.
* A host may add itself if its address lies in `exec_host_cidr` (by default
  the range of the subnetwork) **and** it has the munge key of the cluster.
  Such a host becomes an execution host. Use a network that is under the same
  administrative control as the cluster, and set a narrower `exec_host_cidr`
  when other hosts share the subnetwork.
* The qmaster host creates the munge key and stores a copy in
  `<sge_root>/.munge`, readable by root only. Users of the cluster cannot read
  it. Root on any VM that can mount the file system can, so restrict the
  export of a file system in a shared network to the cluster (for Filestore:
  `nfs_export_options`). The key is not part of the Terraform state.
* `ALLOW_ANY_SUBMITHOSTS=true` is set, so that jobs on execution hosts can
  submit jobs and read the configuration although the hosts are not in the
  submit host list. Every host that can reach the qmaster and holds the munge
  key may then submit jobs, in the name of an authenticated user and with
  that user's rights only. Administrative requests still need an
  administrative host, which is the qmaster host alone.
* The settings that reach the boot script are validated in `variables.tf`.

### Host names and TLS

The scheduler writes the name of each host into the TLS certificate of that
host. Up to and including version 9.1.8 this fails for a name of more than 64
characters: the certificate is created without a name and no client can
connect. Compute Engine names a host `<name>.<zone>.c.<project_id>.internal`,
so a long zone name or project ID leaves little room. The qmaster host is
called `<deployment_name>-qmaster`, an execution host `<name_prefix>-` and
four more characters.

Terraform therefore refuses a deployment with TLS whose host names are longer,
before it creates anything. Either shorten `deployment_name` (and `name_prefix`
of the [ocs-execd] module), or set `enable_tls = false`. Without TLS the
communication inside the network of the cluster is authenticated by munge but
not encrypted.

### Jobs on lost hosts

An execution host can disappear while jobs run on it: the instance group was
made smaller, the VM was deleted or it failed. The qmaster counts a host as
lost after `max_unheard` without contact, 2 minutes by default, and then
waits for `reschedule_unknown_after`, 1 more minute by default. Then it gives
the jobs of that host up:

* A job that may run again goes back into the queue and starts on another
  host. This is the default in the queue `all.q` (`rerun TRUE`). Submit a job
  that must not run twice, for example one that changes a database, with
  `qsub -r n`.
* A job that may not run again (`qsub -r n`) is ended.
* A parallel job is treated the same way when any of its hosts is lost.
* An interactive job (`qrsh`, `qlogin`) is left alone: it stays in state `r`
  until it is deleted with `qdel -f`, and its host is not removed before.

The work a job had done on the lost host is gone in every case. To shrink a
cluster without losing work, follow "Resizing the cluster" in the README of
the [ocs-execd] module.

The module sets `max_unheard`, `reschedule_unknown` and the `qmaster_params`
entries `ENABLE_RESCHEDULE_KILL` and `ENABLE_RESCHEDULE_SLAVE` on every boot
of the qmaster host, and `rerun TRUE` of `all.q` once at installation, so a
later change of the queue is kept. `reschedule_unknown_after = "00:00:00"`
switches the handling of jobs off: they then stay in state `r` until they are
deleted with `qdel -f`, and their host is not removed before.

A host that only lost contact for that long, with its jobs still running, is
handled the same way. The defaults are short because a VM that was deleted
does not come back; the scheduler itself defaults to 5 minutes for
`max_unheard`. Raise the two settings if hosts can be unreachable for
minutes, for example behind a VPN.

### MPI jobs

A tightly integrated MPI job starts its processes on the other hosts with
`qrsh -inherit <host>`. With TLS, up to and including version 9.1.8, this
only works when `<host>` is the full name of the host, as it stands in
`$PE_HOSTFILE`. With a short name the job fails with
`failed sending task to execd@<host>: can't find connection`.

| MPI library | Passes | Setting for full names |
| ----------- | ------ | ---------------------- |
| Open MPI 4 | short names | `OMPI_MCA_orte_keep_fqdn_hostnames=1`, or `mpirun --mca orte_keep_fqdn_hostnames 1` |
| Open MPI 5 | short names | `PRTE_MCA_prte_keep_fqdn_hostnames=1`, or `mpirun --prtemca prte_keep_fqdn_hostnames 1` |
| MPICH | the names of `$PE_HOSTFILE` | none needed |

The module sets both variables for Open MPI, so `mpirun` works without the
option:

* for every job, with a `-v` line in the default request file of the cluster,
  `<sge_root>/default/common/sge_request`. Jobs do not run in a login shell,
  so a profile alone would not reach them.
* for login shells on all hosts, in `/etc/profile.d/ocs.sh`.

The line is added to the default request file on a boot of the qmaster host
if the file does not mention the variable yet. To switch a setting off, change
its value in the file to `0` instead of removing the line. A job submitted
with `qsub -clear` ignores the file and needs the `mpirun` option.

Only Open MPI 4.1 was tested. The setting for Open MPI 5 and the behaviour of
MPICH are taken from their sources. Libraries built on the launcher of MPICH,
such as Intel MPI and MVAPICH, should behave like MPICH. The variables do no
harm without TLS.

The installation has no parallel environment for MPI. Create one with
`control_slaves TRUE` (`qconf -ap <name>`) and add it to the queue
(`qconf -aattr queue pe_list <name> all.q`).

### Firewall

The [vpc] module allows all traffic inside the network, which is all the
cluster needs. In a network without that rule, open the following inside the
cluster subnetwork (never to `0.0.0.0/0`):

| Traffic | Direction | TCP ports |
| ------- | --------- | --------- |
| qmaster | all hosts to the qmaster host | 6444 |
| execd | qmaster host and execution hosts to execution hosts | 6445 |
| `qrsh`, `qlogin`, tightly integrated parallel jobs | between all hosts | ephemeral range, usually 32768-60999 |
| file system | all hosts to the file server | see the file system module |

If firewalld runs on the image, the boot scripts put the range of the
subnetwork into its `trusted` zone, on the qmaster host also
`exec_host_cidr`. Execution hosts trust only their own subnetwork: if they
are in another one than the qmaster host, add its range there with an
`execd_runner`.

### Changing and removing a cluster

* **`scheduler_version` is not an upgrade.** Once a cluster is installed, a
  different version is reported as an error in `/var/log/ocs-init.log` and
  nothing is changed.
* **Do not replace the qmaster host.** The configuration of the cluster and
  its jobs live in the spool directories on the boot disk of the host
  (`/var/spool/ocs`), its private TLS keys in `/var/lib/ocs`. Stopping
  and starting the VM keeps them. A change that replaces the VM (another
  `instance_image`, or a new image of a family whose image names do not
  contain the family name) loses them; the boot script of the new host then
  refuses to use the installation. To start over, empty `sge_root` on the file
  system, reboot the qmaster host and then the execution hosts.
* **The host never deletes an installation it cannot identify.** It removes
  only the remains of its own failed installation, which it marks with
  `<sge_root>/.ocs-installing`.
* **After a reboot** a timer on the host mounts the file systems again and
  starts the qmaster if it does not answer, for the case that the file server
  was unreachable while the host booted.
* **A file system that held another cluster** is refused in the same way:
  use another `sge_root` or remove the old installation.
* **Spooling.** The qmaster keeps its data in a Berkeley DB on the boot disk
  of the host (`/var/spool/ocs/spooldb`). Unlike classic spooling, that keeps
  the knowledge which hosts added themselves across a restart of the qmaster,
  so hosts that left are still removed automatically afterwards (see
  `sge_conf(5)`).

### Troubleshooting

| Symptom | Look at |
| ------- | ------- |
| `qhost` is not found after login | The installation is still running or failed: see "Is the cluster ready?" and `/var/log/ocs-init.log`. `sudo journalctl -u google-startup-scripts` shows all runners, including the mount of the file systems. |
| `... is not empty and holds no installation of this module` | `sge_root` holds other files. Use an empty subdirectory. |
| The download fails | Outbound access of the host (Cloud NAT), or use `packages_uri`. |
| `inst_sge failed` | `/var/log/ocs-inst_sge.log` |
| `certificate verify failed` from `qconf` or `qping` | The full name of the host has more than 64 characters, see "Host names and TLS". |
| An MPI job fails with `failed sending task to execd@<host>: can't find connection` | The MPI library passes short host names to `qrsh -inherit`, see "MPI jobs". |
| An execution host does not appear in `qhost` | On that host: `sudo journalctl -u ocs-execd -u munge`. On the qmaster host: `/var/spool/ocs/qmaster/messages` and `qconf -sconf \| grep qmaster_params`. |
| `IP based host name resolving ... doesn't match` in the messages file | Name and address of the host disagree, or the address belonged to another host until recently: the qmaster caches names for up to 10 minutes. The execution daemon retries on its own. |
| A job stays in state `r` after its host was deleted | It is rescheduled or ended about 3 minutes after the host was lost, see "Jobs on lost hosts". An interactive job, or any job with `reschedule_unknown_after = "00:00:00"`: `qdel -f <job>`; the host is removed once it has no jobs. |

## Support

The Cluster Toolkit team maintains the wrapper around Open Cluster Scheduler.
For questions about the scheduler itself, see its [repository][ocs].

## License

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

<!-- BEGINNING OF PRE-COMMIT-TERRAFORM DOCS HOOK -->
## Requirements

| Name | Version |
| ---- | ------- |
| <a name="requirement_terraform"></a> [terraform](#requirement\_terraform) | >= 1.12.2 |
| <a name="requirement_google"></a> [google](#requirement\_google) | >= 6.41 |

## Providers

| Name | Version |
| ---- | ------- |
| <a name="provider_google"></a> [google](#provider\_google) | >= 6.41 |

## Modules

| Name | Source | Version |
| ---- | ------ | ------- |
| <a name="module_startup_script"></a> [startup\_script](#module\_startup\_script) | ../../../../modules/scripts/startup-script | n/a |

## Resources

| Name | Type |
| ---- | ---- |
| [google_compute_address.qmaster](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/compute_address) | resource |
| [google_compute_instance.qmaster](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/compute_instance) | resource |

## Inputs

| Name | Description | Type | Default | Required |
| ---- | ----------- | ---- | ------- | :------: |
| <a name="input_auto_remove_hosts_after"></a> [auto\_remove\_hosts\_after](#input\_auto\_remove\_hosts\_after) | How long an execution host that added itself may stay silent before the qmaster removes it again (qmaster\_params AUTO\_REMOVE\_HOSTS\_AFTER), in seconds or as hours:minutes:seconds. 0 switches the removal off. | `string` | `"00:05:00"` | no |
| <a name="input_deployment_name"></a> [deployment\_name](#input\_deployment\_name) | Name of the deployment, used to name the qmaster host and to tell its installation from others on a shared file system. | `string` | n/a | yes |
| <a name="input_disk_size_gb"></a> [disk\_size\_gb](#input\_disk\_size\_gb) | Size of the boot disk of the qmaster host in GB. It holds the spool directory of the qmaster. | `number` | `50` | no |
| <a name="input_enable_oslogin"></a> [enable\_oslogin](#input\_enable\_oslogin) | Enable or disable OS Login with "ENABLE" or "DISABLE". Set to "INHERIT" to inherit the project OS Login setting. Jobs run under the identity of the user on the execution hosts, so use the same setting there. | `string` | `"ENABLE"` | no |
| <a name="input_enable_tls"></a> [enable\_tls](#input\_enable\_tls) | Encrypt the communication of the scheduler with TLS (security\_mode munge,tls). Applies when the cluster is installed and cannot be changed afterwards. Up to and including version 9.1.8 the scheduler cannot create a certificate for a host name of more than 64 characters, so with TLS the full names of all hosts, <name>.<zone>.c.<project\_id>.internal, must be that short: use a shorter deployment\_name, or set this to false, which leaves munge authentication without encryption. | `bool` | `true` | no |
| <a name="input_exec_host_cidr"></a> [exec\_host\_cidr](#input\_exec\_host\_cidr) | IPv4 network from which execution hosts may add themselves to the cluster (qmaster\_params AUTO\_ADD\_HOSTS). If null, the range of the subnetwork. Use a network under the same administrative control as the cluster. | `string` | `null` | no |
| <a name="input_extra_packages"></a> [extra\_packages](#input\_extra\_packages) | Names of further packages of the same release to unpack into sge\_root, for example ["slurm-shim"] for <product>-<version>-slurm-shim.tar.gz. They are checked against the md5sum file like the base packages. | `list(string)` | `[]` | no |
| <a name="input_instance_image"></a> [instance\_image](#input\_instance\_image) | Image of the qmaster host. The boot scripts support Rocky Linux and RHEL 9, and release 8 with access to EPEL for OpenSSL 3. Changing it replaces the host and loses the cluster, see the README. | <pre>object({<br/>    family  = string<br/>    project = string<br/>  })</pre> | <pre>{<br/>  "family": "rocky-linux-9-optimized-gcp",<br/>  "project": "rocky-linux-cloud"<br/>}</pre> | no |
| <a name="input_labels"></a> [labels](#input\_labels) | Labels to add to the resources. Key-value pairs. | `map(string)` | n/a | yes |
| <a name="input_machine_type"></a> [machine\_type](#input\_machine\_type) | Machine type of the qmaster host. | `string` | `"n2-standard-4"` | no |
| <a name="input_max_unheard"></a> [max\_unheard](#input\_max\_unheard) | How long an execution host may stay silent before the qmaster counts it as lost (max\_unheard), as hours:minutes:seconds, at least one minute. Hosts report every 40 seconds. The default of the scheduler is 5 minutes; a VM that was deleted does not come back, so the module uses less. | `string` | `"00:02:00"` | no |
| <a name="input_network_storage"></a> [network\_storage](#input\_network\_storage) | Network file systems to mount. sge\_root must be a subdirectory of one of them, usually by listing a file system module under 'use'. The file system must not squash root. | <pre>list(object({<br/>    server_ip             = string<br/>    remote_mount          = string<br/>    local_mount           = string<br/>    fs_type               = string<br/>    mount_options         = string<br/>    client_install_runner = map(string)<br/>    mount_runner          = map(string)<br/>  }))</pre> | `[]` | no |
| <a name="input_packages_uri"></a> [packages\_uri](#input\_packages\_uri) | Cloud Storage location (gs://bucket/path) of the packages <product>-<version>-{common,bin-<arch>,doc}.tar.gz and <product>-<version>-md5sum.txt. The product is taken from the file names, so ocs and gcs packages both work. If null, Open Cluster Scheduler is downloaded from open.clusterscheduler.io. | `string` | `null` | no |
| <a name="input_project_id"></a> [project\_id](#input\_project\_id) | Project in which the qmaster host is created. | `string` | n/a | yes |
| <a name="input_qmaster_runner"></a> [qmaster\_runner](#input\_qmaster\_runner) | Startup-script runners to run on the qmaster host after the scheduler is installed and configured, for example to install add-on tools. They run on every boot. | `list(map(string))` | `[]` | no |
| <a name="input_region"></a> [region](#input\_region) | Region of the qmaster host. | `string` | n/a | yes |
| <a name="input_reschedule_unknown_after"></a> [reschedule\_unknown\_after](#input\_reschedule\_unknown\_after) | How long the qmaster waits before it gives up the jobs of an execution host it counts as lost (reschedule\_unknown), as hours:minutes:seconds. The time starts when the host has been silent for max\_unheard. Jobs that may run again are put back into the queue, which is the default in the queue all.q (rerun TRUE, changed per job with qsub -r n); jobs that may not are ended. Interactive jobs are left alone. 00:00:00 switches this off: the jobs then stay in state r until they are deleted with qdel -f. | `string` | `"00:01:00"` | no |
| <a name="input_scheduler_version"></a> [scheduler\_version](#input\_scheduler\_version) | Release of Open Cluster Scheduler (or Gridware Cluster Scheduler) to install. Execution hosts join through AUTO\_ADD\_HOSTS, which needs 9.1.7 or newer. Changing it does not upgrade an installed cluster. | `string` | `"9.1.8"` | no |
| <a name="input_service_account_email"></a> [service\_account\_email](#input\_service\_account\_email) | Service account of the qmaster host. If null, the default Compute Engine service account; a dedicated account with less rights is recommended. The module lets it read the bucket of the startup scripts; it needs read access to the bucket of packages\_uri, if set. | `string` | `null` | no |
| <a name="input_service_account_scopes"></a> [service\_account\_scopes](#input\_service\_account\_scopes) | Scopes of the service account of the qmaster host. Jobs can use the credentials of the host, so the default allows only reading Cloud Storage and writing logs and metrics. | `set(string)` | <pre>[<br/>  "https://www.googleapis.com/auth/devstorage.read_only",<br/>  "https://www.googleapis.com/auth/logging.write",<br/>  "https://www.googleapis.com/auth/monitoring.write"<br/>]</pre> | no |
| <a name="input_sge_root"></a> [sge\_root](#input\_sge\_root) | Installation directory of the scheduler (SGE\_ROOT). It must be a subdirectory of a file system from network\_storage and must be empty before the first boot; the execution hosts see it at the same path. | `string` | `"/opt/ocs"` | no |
| <a name="input_subnetwork_address"></a> [subnetwork\_address](#input\_subnetwork\_address) | IP address range of the subnetwork (provided by the vpc module). It is the range that hosts trust in their local firewall and, unless exec\_host\_cidr is set, the range from which execution hosts may join. | `string` | n/a | yes |
| <a name="input_subnetwork_self_link"></a> [subnetwork\_self\_link](#input\_subnetwork\_self\_link) | Self link of the subnetwork of the qmaster host. | `string` | n/a | yes |
| <a name="input_zone"></a> [zone](#input\_zone) | Zone of the qmaster host. | `string` | n/a | yes |

## Outputs

| Name | Description |
| ---- | ----------- |
| <a name="output_enable_tls"></a> [enable\_tls](#output\_enable\_tls) | Whether the cluster uses TLS, for the execution hosts. |
| <a name="output_instructions"></a> [instructions](#output\_instructions) | How to see whether the cluster is ready, how to reach the qmaster host and where to look when something is missing. |
| <a name="output_sge_root"></a> [sge\_root](#output\_sge\_root) | Installation directory of the scheduler, for the execution hosts. |
<!-- END OF PRE-COMMIT-TERRAFORM DOCS HOOK -->
