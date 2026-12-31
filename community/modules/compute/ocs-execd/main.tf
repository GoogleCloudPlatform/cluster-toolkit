# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

locals {
  # This label allows for billing report tracking based on module.
  labels = merge(var.labels, { ghpc_module = "ocs-execd", ghpc_role = "compute" })
}

locals {
  name_prefix = var.name_prefix != null ? var.name_prefix : "${var.deployment_name}-ex"

  # Compute Engine names a host <name>.<zone>.c.<project>.internal, and the
  # instance group appends four characters to the prefix. The scheduler
  # writes that name into the TLS certificate of the host, which fails
  # silently above 64 characters: the host cannot join then.
  host_name          = "${local.name_prefix}-xxxx.${var.zone}.c.${var.project_id}.internal"
  tls_host_name_fits = !var.enable_tls || length(local.host_name) <= 64

  # The installation that the qmaster host made must be mounted here too.
  sge_root_is_shared = anytrue([
    for storage in var.network_storage :
    contains(["nfs", "nfs4", "lustre"], storage.fs_type) &&
    startswith(var.sge_root, "${trimsuffix(storage.local_mount, "/")}/")
  ])

  oslogin_metadata = var.enable_oslogin == "INHERIT" ? {} : {
    enable-oslogin = var.enable_oslogin == "ENABLE" ? "TRUE" : "FALSE"
  }

  # The boot script publishes its state as guest attribute ocs/status.
  metadata = merge(local.oslogin_metadata, {
    enable-guest-attributes = "TRUE"
    startup-script          = module.startup_script.startup_script
  })

  config = templatefile("${path.module}/templates/execd-config.sh.tftpl", {
    sge_root     = var.sge_root
    network_cidr = var.subnetwork_address
  })

  storage_runners = [
    for runner in flatten([
      for storage in var.network_storage : [storage.client_install_runner, storage.mount_runner]
    ]) : runner if runner != null
  ]

  # Each script is one file: configuration, shared functions, then the role.
  # The start condition of the execd unit is only copied here, the boot
  # script installs the unit.
  ready_runner = {
    type = "data"
    content = join("\n", [
      local.config,
      file("${path.module}/files/ocs-common.sh"),
      file("${path.module}/files/ocs-execd-ready.sh"),
    ])
    destination = "/usr/local/sbin/ocs-execd-ready"
  }

  init_runner = {
    type = "shell"
    content = join("\n", [
      local.config,
      file("${path.module}/files/ocs-common.sh"),
      file("${path.module}/files/execd-init.sh"),
    ])
    destination = "ocs-execd-init.sh"
  }

  all_runners = concat(local.storage_runners, [local.ready_runner, local.init_runner], var.execd_runner)
}

module "startup_script" {
  source = "../../../../modules/scripts/startup-script"

  project_id      = var.project_id
  region          = var.region
  deployment_name = var.deployment_name
  labels          = local.labels

  runners = local.all_runners

  # The startup scripts are read from a bucket. A dedicated service account
  # has no access to it unless it is named here; the default Compute Engine
  # service account reads it through its project role.
  bucket_viewers = var.service_account_email != null ? ["serviceAccount:${var.service_account_email}"] : []
}

resource "google_compute_instance_template" "execd" {
  project      = var.project_id
  name_prefix  = "${local.name_prefix}-"
  region       = var.region
  machine_type = var.machine_type
  labels       = local.labels

  disk {
    source_image = "projects/${var.instance_image.project}/global/images/family/${var.instance_image.family}"
    disk_size_gb = var.disk_size_gb
    disk_type    = "pd-balanced"
    boot         = true
    auto_delete  = true
    labels       = local.labels
  }

  # No public address: outbound access is through Cloud NAT.
  network_interface {
    subnetwork = var.subnetwork_self_link
  }

  service_account {
    email  = var.service_account_email
    scopes = var.service_account_scopes
  }

  metadata = local.metadata

  lifecycle {
    create_before_destroy = true

    precondition {
      condition     = can(regex("^[a-z]([a-z0-9-]{0,40}[a-z0-9])?$", local.name_prefix))
      error_message = "The name prefix of the execution hosts (${local.name_prefix}) must start with a lower case letter, contain only lower case letters, digits and '-', and have at most 42 characters. Set name_prefix."
    }

    precondition {
      condition     = local.sge_root_is_shared
      error_message = "sge_root (${var.sge_root}) is not on a network file system of this module: list the file system modules of the ocs-qmaster module under 'use', an execution host would otherwise wait for the installation forever."
    }

    precondition {
      condition     = local.tls_host_name_fits
      error_message = "The names of the execution hosts, ${local.host_name}, have ${length(local.host_name)} characters. With TLS the scheduler supports at most 64: set a shorter name_prefix or deployment_name, or set enable_tls of the ocs-qmaster module to false."
    }
  }
}

# No autoscaler and no health check: the group must not delete a host that
# runs jobs. A new template reaches only new hosts (OPPORTUNISTIC), so a
# change of this module never replaces running hosts by itself.
resource "google_compute_instance_group_manager" "execd" {
  project            = var.project_id
  name               = local.name_prefix
  base_instance_name = local.name_prefix
  zone               = var.zone
  target_size        = var.target_size

  # The hosts join the cluster on their own, when the qmaster is ready.
  wait_for_instances = false

  version {
    instance_template = google_compute_instance_template.execd.self_link
  }

  update_policy {
    type                  = "OPPORTUNISTIC"
    minimal_action        = "REPLACE"
    max_surge_fixed       = 0
    max_unavailable_fixed = 1
  }
}
