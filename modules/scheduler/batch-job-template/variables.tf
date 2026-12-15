/**
 * Copyright 2026 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *      http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

variable "project_id" {
  description = "Project in which the HPC deployment will be created"
  type        = string
}

variable "region" {
  description = "The region in which to run the Google Cloud Batch job"
  type        = string
}

variable "deployment_name" {
  description = "Name of the deployment, used for the job_id"
  type        = string
}

variable "labels" {
  description = "Labels to add to the Google Cloud Batch compute nodes. Key-value pairs. Ignored if `instance_template` is provided."
  type        = map(string)
}

variable "job_id" {
  description = "An id for the Google Cloud Batch job. Used for output instructions and file naming. Automatically populated by the module id if not set. If setting manually, ensure a unique value across all jobs."
  type        = string
}

variable "job_filename" {
  description = "The filename of the generated job template file. Will default to `<job_id>.yaml` if not specified"
  type        = string
  default     = null
}

variable "gcloud_version" {
  description = "The version of the gcloud cli being used. Used for output instructions. Valid inputs are `\"alpha\"`, `\"beta\"` and \"\" (empty string for default version)"
  type        = string
  default     = ""

  validation {
    condition     = contains(["alpha", "beta", ""], var.gcloud_version)
    error_message = "Allowed values for gcloud_version are 'alpha', 'beta', or '' (empty string)."
  }
}

variable "task_count" {
  description = "Number of parallel tasks"
  type        = number
  default     = 1
}

variable "task_count_per_node" {
  description = "Max number of tasks that can be run on a VM at the same time. If not specified, Batch will decide a value."
  type        = number
  default     = null
}

variable "parallelism" {
  description = "Max number of tasks that can run in parallel across the job. If null, defaults to min(task_count, 1000) for standard jobs, or task_count if mpi_mode is true. When mpi_mode is true, Batch requires parallelism == task_count."
  type        = number
  default     = null
  validation {
    condition     = var.parallelism == null ? true : (var.parallelism > 0 && floor(var.parallelism) == var.parallelism)
    error_message = "The parallelism value must be an integer greater than 0."
  }
}

variable "mpi_mode" {
  description = "Sets up barriers before and after each runnable. In addition, sets `permissiveSsh=true`, `requireHostsFile=true`, and `taskCountPerNode=1`. `taskCountPerNode` can be overridden by `task_count_per_node`."
  type        = bool
  default     = false
}

variable "max_retry_count" {
  description = "Maximum number of automatic retries for each failed task (between 0 and 10). Defaults to null (Batch default is 0)."
  type        = number
  default     = null

  validation {
    condition     = var.max_retry_count == null ? true : (var.max_retry_count >= 0 && var.max_retry_count <= 10 && floor(var.max_retry_count) == var.max_retry_count)
    error_message = "max_retry_count must be an integer between 0 and 10."
  }
}

variable "lifecycle_policies" {
  description = "List of lifecycle policies defining task retry or fail actions for specific exit codes (e.g., 50001 for Spot preemption; note that Spot VMs require a custom instance_template). Note: Cloud Batch currently supports at most 1 lifecycle policy."
  type = list(object({
    action     = string
    exit_codes = list(number)
  }))
  default = []

  validation {
    condition     = length(var.lifecycle_policies) <= 1
    error_message = "Cloud Batch currently supports at most 1 lifecycle policy."
  }

  validation {
    condition = alltrue([
      for p in var.lifecycle_policies :
      contains(["RETRY_TASK", "FAIL_TASK"], p.action) && length(p.exit_codes) > 0 &&
      alltrue([for code in p.exit_codes : code >= 0 && floor(code) == code])
    ])
    error_message = "Each lifecycle_policies entry must set action to 'RETRY_TASK' or 'FAIL_TASK' and a non-empty list of non-negative integer exit_codes."
  }
}

variable "log_policy" {
  description = <<-EOT
  Create a block to define log policy.
  When set to `CLOUD_LOGGING`, logs will be sent to Cloud Logging.
  When set to `PATH`, path must be added to generated template.
  When set to `DESTINATION_UNSPECIFIED`, logs will not be preserved.
  EOT
  type        = string
  default     = "CLOUD_LOGGING"

  validation {
    condition     = contains(["CLOUD_LOGGING", "PATH", "DESTINATION_UNSPECIFIED"], var.log_policy)
    error_message = "Allowed values for log_policy are 'CLOUD_LOGGING', 'PATH', or  'DESTINATION_UNSPECIFIED'."
  }
}

variable "runnables" {
  description = "A list of shell scripts to be executed in sequence as the main workload of the Google Batch job. These will be used to populate the generated template."
  type = list(object({
    script = string
  }))
  default = null
}

variable "runnable" {
  description = "A simplified form of `var.runnables` that only takes a single script. Use either `runnables` or `runnable`."
  type        = string
  default     = null
}

variable "instance_template" {
  description = "Compute VM instance template self-link to be used for Google Cloud Batch compute node. If provided, a number of other variables will be ignored as noted by `Ignored if instance_template is provided` in descriptions."
  type        = string
  default     = null
}

variable "subnetwork" {
  description = "The subnetwork that the Batch job should run on. Defaults to 'default' subnet. Ignored if `instance_template` is provided."
  type        = any
  default     = null
}

variable "enable_public_ips" {
  description = "If set to true, instances will have public IPs"
  type        = bool
  default     = true
}

variable "service_account" {
  description = "Service account to attach to the Google Cloud Batch compute node and Batch job allocationPolicy. If `instance_template` is provided, `scopes` is ignored and `email` must match the service account set in that template. It is given read access to the startup-script bucket this module creates (unless startup_script_path is set)."
  type = object({
    email = string,
    scopes = optional(set(string), [
      "https://www.googleapis.com/auth/devstorage.read_only",
      "https://www.googleapis.com/auth/logging.write",
      "https://www.googleapis.com/auth/monitoring.write",
      "https://www.googleapis.com/auth/servicecontrol",
      "https://www.googleapis.com/auth/service.management.readonly",
      "https://www.googleapis.com/auth/trace.append"
    ])
  })
  default = {
    email = null
    scopes = [
      "https://www.googleapis.com/auth/devstorage.read_only",
      "https://www.googleapis.com/auth/logging.write",
      "https://www.googleapis.com/auth/monitoring.write",
      "https://www.googleapis.com/auth/servicecontrol",
      "https://www.googleapis.com/auth/service.management.readonly",
      "https://www.googleapis.com/auth/trace.append"
    ]
  }
}

variable "machine_type" {
  description = "Machine type to use for Google Cloud Batch compute nodes. Ignored if `instance_template` is provided."
  type        = string
  default     = "n2-standard-4"
}

variable "startup_script" {
  description = "Startup script run before Google Cloud Batch job starts. Ignored if `instance_template` is provided."
  type        = string
  default     = null
}

variable "startup_script_path" {
  description = "The GCS bucket or bucket path (e.g. 'gs://bucket-name', 'gs://bucket-name/path', or 'bucket-name') to use for startup scripts. If provided, the module will not create a new GCS bucket for startup scripts and will not add the Batch service account to bucket_viewers; note that the underlying startup-script module still manages an authoritative roles/storage.objectViewer IAM binding on the target bucket."
  type        = string
  default     = null
}

variable "network_storage" {
  description = "An array of network attached storage mounts to be configured. Ignored if `instance_template` is provided."
  type = list(object({
    server_ip             = string
    remote_mount          = string
    local_mount           = string
    fs_type               = string
    mount_options         = string
    client_install_runner = map(string)
    mount_runner          = map(string)
  }))
  default = []
}

variable "native_batch_mounting" {
  description = "Batch can mount some fs_type nativly using the 'volumes' block in the job file. If set to false, all mounting will happen through Cluster Toolkit startup scripts."
  type        = bool
  default     = true
}

# Deprecated, replaced by instance_image
# tflint-ignore: terraform_unused_declarations
variable "image" {
  description = "DEPRECATED: Google Cloud Batch compute node image. Ignored if `instance_template` is provided."
  type        = any
  default     = null

  validation {
    condition     = var.image == null
    error_message = "The 'var.image' setting is deprecated, please use 'var.instance_image' with the fields 'project' and 'family' or 'name'."
  }
}

variable "instance_image" {
  description = <<-EOD
    Google Cloud Batch compute node image. Ignored if `instance_template` is provided.

    Expected Fields:
    name: The name of the image. Mutually exclusive with family.
    family: The image family to use. Mutually exclusive with name.
    project: The project where the image is hosted.
    EOD
  type        = map(string)
  default = {
    project = "advanced-compute-images"
    family  = "aci-cpu-rocky-linux-9-amd64"
  }

  validation {
    condition     = can(coalesce(var.instance_image.project))
    error_message = "In var.instance_image, the \"project\" field must be a string set to the Cloud project ID."
  }

  validation {
    condition     = can(coalesce(var.instance_image.name)) != can(coalesce(var.instance_image.family))
    error_message = "In var.instance_image, exactly one of \"family\" or \"name\" fields must be set to desired image family or name."
  }
}

variable "on_host_maintenance" {
  description = "Describes maintenance behavior for the instance. If left blank this will default to `MIGRATE` except the use of GPUs requires it to be `TERMINATE`"
  type        = string
  default     = null
  validation {
    condition     = var.on_host_maintenance == null ? true : contains(["MIGRATE", "TERMINATE"], var.on_host_maintenance)
    error_message = "When set, the on_host_maintenance must be set to MIGRATE or TERMINATE."
  }
}

variable "submit" {
  description = "When set to true, the generated job file will be submitted automatically to Google Cloud as part of terraform apply."
  type        = bool
  default     = false
}

variable "allow_automatic_updates" {
  description = <<-EOT
  If false, disables automatic system package updates on the created instances.  This feature is
  only available on supported images (or images derived from them).  For more details, see
  https://cloud.google.com/compute/docs/instances/create-hpc-vm#disable_automatic_updates
  EOT
  type        = bool
  default     = true
  nullable    = false
}
