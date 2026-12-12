## Description

This module creates the execution hosts of an [Open Cluster Scheduler][ocs]
cluster as a managed instance group of a fixed size. It is used together with
the [ocs-qmaster] module.

An execution host is never installed and never registered by hand. On boot it
mounts the installation that the qmaster host put on the shared file system
and starts its execution daemon. The qmaster adds the host because its address
lies in the network of the cluster (`AUTO_ADD_HOSTS`), puts it into the host
group `@allhosts` and so into the queue `all.q`, and sets its slots to the
number of processors the host reports. Until the qmaster host has finished its
installation, the daemon simply waits.

[ocs]: https://github.com/hpc-gridware/clusterscheduler
[ocs-qmaster]: ../../scheduler/ocs-qmaster/README.md

### Example

```yaml
- id: ocs_execd
  source: community/modules/compute/ocs-execd
  use: [network, homefs, ocs_qmaster]
  settings:
    target_size: 2
    machine_type: c2-standard-8
```

List the same network and file system modules as for the [ocs-qmaster] module.
A complete blueprint is [hpc-ocs.yaml].

The module can be used more than once in a blueprint, for example with two
machine types. Give each use its own `name_prefix`, short enough for the
limit on host names with TLS (see "Limitations"):

```yaml
- id: ocs_execd_highmem
  source: community/modules/compute/ocs-execd
  use: [network, homefs, ocs_qmaster]
  settings:
    name_prefix: $(vars.deployment_name)-hm
    target_size: 1
    machine_type: n2-highmem-16
```

[hpc-ocs.yaml]: ../../../examples/hpc-ocs.yaml

### Resizing the cluster

To grow, raise `target_size` and deploy again. The new hosts join on their own.

Lowering `target_size` lets the instance group choose which hosts to delete.
Jobs that run there lose their work: about 3 minutes later the qmaster puts
them back into the queue, or ends those that may not run again (see "Jobs on
lost hosts" in the README of the [ocs-qmaster] module). To shrink without
losing work:

1. Disable the hosts that should go, so that no new job starts there:
   `qmod -d '*@<host>'`
1. Wait until `qstat -u '*' -s r -q '*@<host>'` shows no job.
1. Delete exactly these hosts. This also lowers the size of the group:

   ```shell
   gcloud compute instance-groups managed delete-instances <name_prefix> \
     --instances <host>,<host> --zone <zone>
   ```

1. Set `target_size` to the new size and deploy again. Otherwise the next
   deployment grows the group back.

The qmaster removes a host that left after `auto_remove_hosts_after` (see the
[ocs-qmaster] module), or at once with `qconf -de <host>`.

### Changing the hosts

A change of this module (image, machine type, boot script) creates a new
instance template, which only new hosts use. Running hosts are never replaced
by a deployment. To move a host to the new template, disable it and wait for
its jobs as above, then recreate it:

```shell
gcloud compute instance-groups managed recreate-instances <name_prefix> \
  --instances <host> --zone <zone>
```

### Limitations

* The group has no autoscaler and no health check, and Spot VMs are not
  offered. A job on a host that disappears is rescheduled or ended by the
  qmaster after about 3 minutes (`reschedule_unknown_after` of the
  [ocs-qmaster] module), it does not continue elsewhere. An interactive job
  stays in state `r` until it is deleted with `qdel -f`.
* The execution daemon runs as `ocs-execd.service`. Jobs run in systemd
  scopes of their own, so `systemctl restart ocs-execd` does not end them.
* A new host that gets the address of a host that was deleted shortly before
  can be refused by the qmaster for up to 10 minutes, because the qmaster
  caches the names of addresses. The execution daemon retries until it is
  accepted.
* With TLS the full name of a host, `<name_prefix>-<4 characters>.<zone>.c.<project_id>.internal`,
  must not exceed 64 characters. Terraform checks this; see "Host names and
  TLS" in the README of the [ocs-qmaster] module.
* The hosts must have the processor architecture of the qmaster host and be
  in its zone.
* The slots of a host are the processors it reports, which counts both threads
  of a core when simultaneous multithreading is on. The value is a limit of
  the host across all queues (`complex_values slots` of the execution host),
  and a value an administrator sets with `qconf -me <host>` is kept.

### Running your own setup on the hosts

`execd_runner` takes [startup-script runners][runners] that run as root on
every execution host on every boot, after the base setup. The execution daemon
starts on its own once the qmaster host is ready, so a runner that needs the
installation first calls `/usr/local/sbin/ocs-wait-ready`.

[runners]: ../../../../modules/scripts/startup-script/README.md

### Troubleshooting

| Symptom | Look at |
| ------- | ------- |
| A host does not appear in `qhost` | `sudo journalctl -u ocs-execd -u munge` and `/var/log/ocs-init.log` on the host. `waiting for the installation` means the qmaster host is not ready yet, see its README. |
| `no binaries for <arch>` | The host has another processor architecture than the qmaster host. |
| `.../.munge/munge.key is missing, unreadable or not a file of root with mode 400` | The file system squashes root, or the key was changed by hand. |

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
| [google_compute_instance_group_manager.execd](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/compute_instance_group_manager) | resource |
| [google_compute_instance_template.execd](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/compute_instance_template) | resource |

## Inputs

| Name | Description | Type | Default | Required |
| ---- | ----------- | ---- | ------- | :------: |
| <a name="input_deployment_name"></a> [deployment\_name](#input\_deployment\_name) | Name of the deployment, used to name the execution hosts. | `string` | n/a | yes |
| <a name="input_disk_size_gb"></a> [disk\_size\_gb](#input\_disk\_size\_gb) | Size of the boot disk of an execution host in GB. | `number` | `50` | no |
| <a name="input_enable_oslogin"></a> [enable\_oslogin](#input\_enable\_oslogin) | Enable or disable OS Login with "ENABLE" or "DISABLE". Set to "INHERIT" to inherit the project OS Login setting. Use the setting of the qmaster host, jobs run under the identity of the user who submitted them. | `string` | `"ENABLE"` | no |
| <a name="input_enable_tls"></a> [enable\_tls](#input\_enable\_tls) | Whether the cluster uses TLS, provided by the ocs-qmaster module. With TLS the full names of the hosts, <name\_prefix>-<4 characters>.<zone>.c.<project\_id>.internal, must not exceed 64 characters. | `bool` | `true` | no |
| <a name="input_execd_runner"></a> [execd\_runner](#input\_execd\_runner) | Startup-script runners to run on every execution host after its base setup, for example to install add-on tools. They run on every boot. The execd starts on its own once the qmaster is installed; a runner that needs the installation calls /usr/local/sbin/ocs-wait-ready first. | `list(map(string))` | `[]` | no |
| <a name="input_instance_image"></a> [instance\_image](#input\_instance\_image) | Image of the execution hosts. The boot scripts support Rocky Linux and RHEL 9, and release 8 with access to EPEL for OpenSSL 3. The architecture must be the one of the qmaster host. | <pre>object({<br/>    family  = string<br/>    project = string<br/>  })</pre> | <pre>{<br/>  "family": "rocky-linux-9-optimized-gcp",<br/>  "project": "rocky-linux-cloud"<br/>}</pre> | no |
| <a name="input_labels"></a> [labels](#input\_labels) | Labels to add to the resources. Key-value pairs. | `map(string)` | n/a | yes |
| <a name="input_machine_type"></a> [machine\_type](#input\_machine\_type) | Machine type of the execution hosts. The qmaster sets the slots of a host to the number of processors it reports. | `string` | `"n2-standard-4"` | no |
| <a name="input_name_prefix"></a> [name\_prefix](#input\_name\_prefix) | Name prefix of the execution hosts and their resources. If null, <deployment\_name>-ex. It must differ between the instances of this module in one deployment. | `string` | `null` | no |
| <a name="input_network_storage"></a> [network\_storage](#input\_network\_storage) | Network file systems to mount. Use the same file systems as the ocs-qmaster module: one of them contains sge\_root. | <pre>list(object({<br/>    server_ip             = string<br/>    remote_mount          = string<br/>    local_mount           = string<br/>    fs_type               = string<br/>    mount_options         = string<br/>    client_install_runner = map(string)<br/>    mount_runner          = map(string)<br/>  }))</pre> | `[]` | no |
| <a name="input_project_id"></a> [project\_id](#input\_project\_id) | Project in which the execution hosts are created. | `string` | n/a | yes |
| <a name="input_region"></a> [region](#input\_region) | Region of the execution hosts. | `string` | n/a | yes |
| <a name="input_service_account_email"></a> [service\_account\_email](#input\_service\_account\_email) | Service account of the execution hosts. If null, the default Compute Engine service account; a dedicated account with less rights is recommended. The module lets it read the bucket of the startup scripts. | `string` | `null` | no |
| <a name="input_service_account_scopes"></a> [service\_account\_scopes](#input\_service\_account\_scopes) | Scopes of the service account of the execution hosts. Jobs can use the credentials of the host, so the default allows only reading Cloud Storage and writing logs and metrics. | `set(string)` | <pre>[<br/>  "https://www.googleapis.com/auth/devstorage.read_only",<br/>  "https://www.googleapis.com/auth/logging.write",<br/>  "https://www.googleapis.com/auth/monitoring.write"<br/>]</pre> | no |
| <a name="input_sge_root"></a> [sge\_root](#input\_sge\_root) | Installation directory of the scheduler (SGE\_ROOT), provided by the ocs-qmaster module. | `string` | n/a | yes |
| <a name="input_subnetwork_address"></a> [subnetwork\_address](#input\_subnetwork\_address) | IP address range of the subnetwork (provided by the vpc module), the range that hosts trust in their local firewall. | `string` | n/a | yes |
| <a name="input_subnetwork_self_link"></a> [subnetwork\_self\_link](#input\_subnetwork\_self\_link) | Self link of the subnetwork of the execution hosts. Their addresses must lie in the network the qmaster accepts (exec\_host\_cidr of the ocs-qmaster module). | `string` | n/a | yes |
| <a name="input_target_size"></a> [target\_size](#input\_target\_size) | Number of execution hosts. To shrink a cluster without losing jobs, follow the procedure in the README. | `number` | `1` | no |
| <a name="input_zone"></a> [zone](#input\_zone) | Zone of the execution hosts. Use the zone of the qmaster host, the hosts find each other by their zonal DNS names. | `string` | n/a | yes |

## Outputs

| Name | Description |
| ---- | ----------- |
| <a name="output_instance_group_manager"></a> [instance\_group\_manager](#output\_instance\_group\_manager) | Self link of the managed instance group of the execution hosts. |
<!-- END OF PRE-COMMIT-TERRAFORM DOCS HOOK -->
