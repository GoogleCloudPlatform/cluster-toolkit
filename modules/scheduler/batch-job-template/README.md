# Description

This module creates:

- **A local file:** A Google Cloud Batch job template file is created. See the
  `instructions` output for the location of the file and instructions on how to
  submit it to Batch.
- **An [instance template]:** This instance template defines the compute settings to
  be used for the Batch job such as network, machine type, image, and startup
  script. This instance template is automatically referenced from the Batch job
  template described above.

[instance template]: https://cloud.google.com/compute/docs/instance-templates

When this module is used with the `batch-login-node` module, the generated
job template will be placed on the login node.

In some cases the job template can be submitted to the Google Cloud Batch API
without modification, but for more complex workloads it is expected that the
user will modify the template after running the Cluster Toolkit.

## Example

```yaml
- id: batch-job
  source: modules/scheduler/batch-job-template
  use: [network1]
  settings:
    runnable: "echo 'hello world'"
    machine_type: n2-standard-4
  outputs: [instructions]
```

### Example with custom Cloud Storage bucket for startup scripts

When network storage requires startup script runners to mount, the module by
default creates a new Cloud Storage bucket for staging the startup scripts. An
existing bucket or bucket path can be supplied via `startup_script_path`:

```yaml
- id: startup-bucket
  source: modules/file-system/cloud-storage-bucket
  settings:
    name_prefix: my-startup-scripts
    random_suffix: true

- id: batch-job
  source: modules/scheduler/batch-job-template
  use: [network1, appfs]
  settings:
    runnable: "echo 'hello world'"
    machine_type: n2-standard-4
    startup_script_path: $(startup-bucket.gcs_bucket_path)
  outputs: [instructions]
```

See the
[Google Cloud Batch Example](../../../examples/README.md#batchyaml-)
for how to use the `batch-job-template` module with other Cluster Toolkit modules such
as `filestore` and `startup-script`.

## MPI Mode and Node Configuration

When `mpi_mode` is enabled (set to `true`), this module automatically sets `task_count_per_node` to 1 in the generated Batch job template by default. The number of provisioned VMs is calculated as:

`Total Compute Nodes = task_count / task_count_per_node`

## Shared VPC

This module supports using a [shared VPC] with a Batch job. To accomplish this,
include a [`pre-existing-vpc`] module that references an existing shared VPC and
then have the `batch-job-template` module `use` the `pre-existing-vpc`.

[shared VPC]: https://cloud.google.com/vpc/docs/shared-vpc
[`pre-existing-vpc`]: https://github.com/GoogleCloudPlatform/hpc-toolkit/tree/main/modules/network/pre-existing-vpc

## Instance Templates

Many of the settings for a Google Cloud Batch job are set using an instance
template, `machine_type` for example. The `batch-job-template` module accomplishes
this by creating an instance template within the module, which is supplied to
the Google Cloud Batch job.

Alternatively, one can supply an instance template to the `batch-job-template`
module using the `instance_template` setting. This supplied instance template
could be generated outside of the Cluster Toolkit (via the Cloud Console UI for
example) or using a separate module within the blueprint. To define an instance
template within a blueprint, one can use the Cloud Foundation Toolkit instance
template module as shown in the following example. This can be useful when
trying to set a property not natively supported in the `batch-job-template` module.

### Example generating instance template using Cloud Foundation Toolkit module

```yaml
deployment_groups:
- group: primary
  modules:
  - id: network1
    source: modules/network/pre-existing-vpc

  - id: appfs
    source: modules/file-system/filestore
    use: [network1]

  - id: batch-startup-script
    source: modules/scripts/startup-script
    settings:
      runners: []

  - id: batch-compute-template
    source: github.com/terraform-google-modules/terraform-google-vm//modules/instance_template?ref=v15.4.1
    use: [batch-startup-script]
    settings:
      # Boiler plate to work with Cloud Foundation Toolkit
      network: $(network1.network_self_link)
      service_account: {email: null, scopes: ["https://www.googleapis.com/auth/cloud-platform"]}
      access_config: [{nat_ip: null, network_tier: null}]
      # Batch customization
      machine_type: n2-standard-4
      metadata:
        network_storage: ((jsonencode([module.appfs.network_storage])))
      source_image_family: aci-cpu-rocky-linux-9-amd64
      source_image_project: advanced-compute-images

  - id: batch-job
    source: modules/scheduler/batch-job-template
    settings:
      instance_template: $(batch-compute-template.self_link)
    outputs: [instructions]
```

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
| <a name="requirement_google"></a> [google](#requirement\_google) | >= 4.0 |
| <a name="requirement_local"></a> [local](#requirement\_local) | >= 2.0.0 |
| <a name="requirement_null"></a> [null](#requirement\_null) | ~> 3.0 |
| <a name="requirement_random"></a> [random](#requirement\_random) | >= 3.0 |

## Providers

| Name | Version |
| ---- | ------- |
| <a name="provider_google"></a> [google](#provider\_google) | >= 4.0 |
| <a name="provider_local"></a> [local](#provider\_local) | >= 2.0.0 |
| <a name="provider_null"></a> [null](#provider\_null) | ~> 3.0 |
| <a name="provider_random"></a> [random](#provider\_random) | >= 3.0 |

## Modules

| Name | Source | Version |
| ---- | ------ | ------- |
| <a name="module_instance_template"></a> [instance\_template](#module\_instance\_template) | terraform-google-modules/vm/google//modules/instance_template | ~> 15.4 |
| <a name="module_netstorage_startup_script"></a> [netstorage\_startup\_script](#module\_netstorage\_startup\_script) | ../../scripts/startup-script | n/a |

## Resources

| Name | Type |
| ---- | ---- |
| [local_file.job_template](https://registry.terraform.io/providers/hashicorp/local/latest/docs/resources/file) | resource |
| [local_file.submit_script](https://registry.terraform.io/providers/hashicorp/local/latest/docs/resources/file) | resource |
| [null_resource.submit_job](https://registry.terraform.io/providers/hashicorp/null/latest/docs/resources/resource) | resource |
| [random_id.submit_job_suffix](https://registry.terraform.io/providers/hashicorp/random/latest/docs/resources/id) | resource |
| [google_compute_image.compute_image](https://registry.terraform.io/providers/hashicorp/google/latest/docs/data-sources/compute_image) | data source |

## Inputs

| Name | Description | Type | Default | Required |
| ---- | ----------- | ---- | ------- | :------: |
| <a name="input_allow_automatic_updates"></a> [allow\_automatic\_updates](#input\_allow\_automatic\_updates) | If false, disables automatic system package updates on the created instances.  This feature is<br/>only available on supported images (or images derived from them).  For more details, see<br/>https://cloud.google.com/compute/docs/instances/create-hpc-vm#disable_automatic_updates | `bool` | `true` | no |
| <a name="input_deployment_name"></a> [deployment\_name](#input\_deployment\_name) | Name of the deployment, used for the job\_id | `string` | n/a | yes |
| <a name="input_enable_public_ips"></a> [enable\_public\_ips](#input\_enable\_public\_ips) | If set to true, instances will have public IPs | `bool` | `true` | no |
| <a name="input_gcloud_version"></a> [gcloud\_version](#input\_gcloud\_version) | The version of the gcloud cli being used. Used for output instructions. Valid inputs are `"alpha"`, `"beta"` and "" (empty string for default version) | `string` | `""` | no |
| <a name="input_image"></a> [image](#input\_image) | DEPRECATED: Google Cloud Batch compute node image. Ignored if `instance_template` is provided. | `any` | `null` | no |
| <a name="input_instance_image"></a> [instance\_image](#input\_instance\_image) | Google Cloud Batch compute node image. Ignored if `instance_template` is provided.<br/><br/>Expected Fields:<br/>name: The name of the image. Mutually exclusive with family.<br/>family: The image family to use. Mutually exclusive with name.<br/>project: The project where the image is hosted. | `map(string)` | <pre>{<br/>  "family": "aci-cpu-rocky-linux-9-amd64",<br/>  "project": "advanced-compute-images"<br/>}</pre> | no |
| <a name="input_instance_template"></a> [instance\_template](#input\_instance\_template) | Compute VM instance template self-link to be used for Google Cloud Batch compute node. If provided, a number of other variables will be ignored as noted by `Ignored if instance_template is provided` in descriptions. | `string` | `null` | no |
| <a name="input_job_filename"></a> [job\_filename](#input\_job\_filename) | The filename of the generated job template file. Will default to `<job_id>.yaml` if not specified | `string` | `null` | no |
| <a name="input_job_id"></a> [job\_id](#input\_job\_id) | An id for the Google Cloud Batch job. Used for output instructions and file naming. Automatically populated by the module id if not set. If setting manually, ensure a unique value across all jobs. | `string` | n/a | yes |
| <a name="input_labels"></a> [labels](#input\_labels) | Labels to add to the Google Cloud Batch compute nodes. Key-value pairs. Ignored if `instance_template` is provided. | `map(string)` | n/a | yes |
| <a name="input_lifecycle_policies"></a> [lifecycle\_policies](#input\_lifecycle\_policies) | List of lifecycle policies defining task retry or fail actions for specific exit codes (e.g., 50001 for Spot preemption; note that Spot VMs require a custom instance\_template). Note: Cloud Batch currently supports at most 1 lifecycle policy. | <pre>list(object({<br/>    action     = string<br/>    exit_codes = list(number)<br/>  }))</pre> | `[]` | no |
| <a name="input_log_policy"></a> [log\_policy](#input\_log\_policy) | Create a block to define log policy.<br/>When set to `CLOUD_LOGGING`, logs will be sent to Cloud Logging.<br/>When set to `PATH`, path must be added to generated template.<br/>When set to `DESTINATION_UNSPECIFIED`, logs will not be preserved. | `string` | `"CLOUD_LOGGING"` | no |
| <a name="input_machine_type"></a> [machine\_type](#input\_machine\_type) | Machine type to use for Google Cloud Batch compute nodes. Ignored if `instance_template` is provided. | `string` | `"n2-standard-4"` | no |
| <a name="input_max_retry_count"></a> [max\_retry\_count](#input\_max\_retry\_count) | Maximum number of automatic retries for each failed task (between 0 and 10). Defaults to null (Batch default is 0). | `number` | `null` | no |
| <a name="input_mpi_mode"></a> [mpi\_mode](#input\_mpi\_mode) | Sets up barriers before and after each runnable. In addition, sets `permissiveSsh=true`, `requireHostsFile=true`, and `taskCountPerNode=1`. `taskCountPerNode` can be overridden by `task_count_per_node`. | `bool` | `false` | no |
| <a name="input_native_batch_mounting"></a> [native\_batch\_mounting](#input\_native\_batch\_mounting) | Batch can mount some fs\_type nativly using the 'volumes' block in the job file. If set to false, all mounting will happen through Cluster Toolkit startup scripts. | `bool` | `true` | no |
| <a name="input_network_storage"></a> [network\_storage](#input\_network\_storage) | An array of network attached storage mounts to be configured. Ignored if `instance_template` is provided. | <pre>list(object({<br/>    server_ip             = string<br/>    remote_mount          = string<br/>    local_mount           = string<br/>    fs_type               = string<br/>    mount_options         = string<br/>    client_install_runner = map(string)<br/>    mount_runner          = map(string)<br/>  }))</pre> | `[]` | no |
| <a name="input_on_host_maintenance"></a> [on\_host\_maintenance](#input\_on\_host\_maintenance) | Describes maintenance behavior for the instance. If left blank this will default to `MIGRATE` except the use of GPUs requires it to be `TERMINATE` | `string` | `null` | no |
| <a name="input_parallelism"></a> [parallelism](#input\_parallelism) | Max number of tasks that can run in parallel across the job. If null, defaults to min(task\_count, 1000) for standard jobs, or task\_count if mpi\_mode is true. When mpi\_mode is true, Batch requires parallelism == task\_count. | `number` | `null` | no |
| <a name="input_project_id"></a> [project\_id](#input\_project\_id) | Project in which the HPC deployment will be created | `string` | n/a | yes |
| <a name="input_region"></a> [region](#input\_region) | The region in which to run the Google Cloud Batch job | `string` | n/a | yes |
| <a name="input_runnable"></a> [runnable](#input\_runnable) | A simplified form of `var.runnables` that only takes a single script. Use either `runnables` or `runnable`. | `string` | `null` | no |
| <a name="input_runnables"></a> [runnables](#input\_runnables) | A list of shell scripts to be executed in sequence as the main workload of the Google Batch job. These will be used to populate the generated template. | <pre>list(object({<br/>    script = string<br/>  }))</pre> | `null` | no |
| <a name="input_service_account"></a> [service\_account](#input\_service\_account) | Service account to attach to the Google Cloud Batch compute node and Batch job allocationPolicy. If `instance_template` is provided, `scopes` is ignored and `email` must match the service account set in that template. It is given read access to the startup-script bucket this module creates (unless startup\_script\_path is set). | <pre>object({<br/>    email = string,<br/>    scopes = optional(set(string), [<br/>      "https://www.googleapis.com/auth/devstorage.read_only",<br/>      "https://www.googleapis.com/auth/logging.write",<br/>      "https://www.googleapis.com/auth/monitoring.write",<br/>      "https://www.googleapis.com/auth/servicecontrol",<br/>      "https://www.googleapis.com/auth/service.management.readonly",<br/>      "https://www.googleapis.com/auth/trace.append"<br/>    ])<br/>  })</pre> | <pre>{<br/>  "email": null,<br/>  "scopes": [<br/>    "https://www.googleapis.com/auth/devstorage.read_only",<br/>    "https://www.googleapis.com/auth/logging.write",<br/>    "https://www.googleapis.com/auth/monitoring.write",<br/>    "https://www.googleapis.com/auth/servicecontrol",<br/>    "https://www.googleapis.com/auth/service.management.readonly",<br/>    "https://www.googleapis.com/auth/trace.append"<br/>  ]<br/>}</pre> | no |
| <a name="input_startup_script"></a> [startup\_script](#input\_startup\_script) | Startup script run before Google Cloud Batch job starts. Ignored if `instance_template` is provided. | `string` | `null` | no |
| <a name="input_startup_script_path"></a> [startup\_script\_path](#input\_startup\_script\_path) | The GCS bucket or bucket path (e.g. 'gs://bucket-name', 'gs://bucket-name/path', or 'bucket-name') to use for startup scripts. If provided, the module will not create a new GCS bucket for startup scripts and will not add the Batch service account to bucket\_viewers; note that the underlying startup-script module still manages an authoritative roles/storage.objectViewer IAM binding on the target bucket. | `string` | `null` | no |
| <a name="input_submit"></a> [submit](#input\_submit) | When set to true, the generated job file will be submitted automatically to Google Cloud as part of terraform apply. | `bool` | `false` | no |
| <a name="input_subnetwork"></a> [subnetwork](#input\_subnetwork) | The subnetwork that the Batch job should run on. Defaults to 'default' subnet. Ignored if `instance_template` is provided. | `any` | `null` | no |
| <a name="input_task_count"></a> [task\_count](#input\_task\_count) | Number of parallel tasks | `number` | `1` | no |
| <a name="input_task_count_per_node"></a> [task\_count\_per\_node](#input\_task\_count\_per\_node) | Max number of tasks that can be run on a VM at the same time. If not specified, Batch will decide a value. | `number` | `null` | no |

## Outputs

| Name | Description |
| ---- | ----------- |
| <a name="output_gcloud_version"></a> [gcloud\_version](#output\_gcloud\_version) | The version of gcloud to be used. |
| <a name="output_instance_template"></a> [instance\_template](#output\_instance\_template) | Instance template used by the Batch job. |
| <a name="output_instructions"></a> [instructions](#output\_instructions) | Instructions for submitting the Batch job. |
| <a name="output_job_data"></a> [job\_data](#output\_job\_data) | All data associated with the defined job, typically provided as input to clout-batch-login-node. |
| <a name="output_network_storage"></a> [network\_storage](#output\_network\_storage) | An array of network attached storage mounts used by the Batch job. |
| <a name="output_startup_script"></a> [startup\_script](#output\_startup\_script) | Startup script run before Google Cloud Batch job starts. |
<!-- END OF PRE-COMMIT-TERRAFORM DOCS HOOK -->
