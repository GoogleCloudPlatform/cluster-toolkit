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

locals {
  # This label allows for billing report tracking based on module.
  labels = merge(var.labels, { ghpc_module = "schedmd-slurm-gcp-v6-controller", ghpc_role = "scheduler" })
}

locals {
  # Since deployment name may be used to create a cluster name, we remove any invalid character from the beginning
  # Also, slurm imposed a lot of restrictions to this name, so we format it to an acceptable string
  tmp_cluster_name   = substr(replace(lower(var.deployment_name), "/^[^a-z]*|[^a-z0-9]/", ""), 0, 10)
  slurm_cluster_name = var.enable_hybrid ? var.slurm_cluster_name : coalesce(var.slurm_cluster_name, local.tmp_cluster_name)

  universe_domain = { "universe_domain" = var.universe_domain }

  # Default compute service account of var.project_id, for login and compute nodes.
  # local.synth_def_sa_email (controller.tf) is the same for the controller project.
  # var.controller_project_id is checked first, so the count below is known when var.project_id is not.
  has_separate_project     = var.controller_project_id != null && var.controller_project_id != "" ? var.controller_project_id != var.project_id : false
  project_number           = local.has_separate_project ? data.google_project.project[0].number : data.google_project.controller_project.number
  default_compute_sa_email = "${local.project_number}-compute@developer.gserviceaccount.com"
}

data "google_project" "project" {
  count      = local.has_separate_project ? 1 : 0
  project_id = var.project_id
}

# See 
# * slurm_files.tf
# * controller.tf
# * partition.tf
# * login.tf
