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
  labels = merge(var.labels, { ghpc_module = "ocs-qmaster", ghpc_role = "scheduler" })
}

locals {
  name = "${var.deployment_name}-qmaster"

  # Execution hosts join from this network, by default the subnetwork.
  exec_host_cidr = var.exec_host_cidr != null ? var.exec_host_cidr : var.subnetwork_address

  # The installation is shared with the execution hosts, so it must lie on
  # one of the network file systems, of a type the boot script accepts. It
  # must be a subdirectory: the boot script gives everything below sge_root
  # to the admin user, which must never be a whole file system with other
  # data.
  sge_root_is_shared = anytrue([
    for storage in var.network_storage :
    contains(["nfs", "nfs4", "lustre"], storage.fs_type) &&
    startswith(var.sge_root, "${trimsuffix(storage.local_mount, "/")}/")
  ])

  # Compute Engine names a host <name>.<zone>.c.<project>.internal. The
  # scheduler writes that name into the TLS certificate of the host, which
  # fails silently above 64 characters: no client can connect then.
  host_name          = "${local.name}.${var.zone}.c.${var.project_id}.internal"
  tls_host_name_fits = !var.enable_tls || length(local.host_name) <= 64

  oslogin_metadata = var.enable_oslogin == "INHERIT" ? {} : {
    enable-oslogin = var.enable_oslogin == "ENABLE" ? "TRUE" : "FALSE"
  }

  # The boot script publishes its state as guest attribute ocs/status.
  metadata = merge(local.oslogin_metadata, {
    enable-guest-attributes = "TRUE"
    startup-script          = module.startup_script.startup_script
  })

  config = templatefile("${path.module}/templates/qmaster-config.sh.tftpl", {
    deployment_name          = var.deployment_name
    sge_root                 = var.sge_root
    scheduler_version        = var.scheduler_version
    packages_uri             = var.packages_uri != null ? var.packages_uri : ""
    extra_packages           = join(" ", var.extra_packages)
    network_cidr             = var.subnetwork_address
    exec_host_cidr           = local.exec_host_cidr
    auto_remove_hosts_after  = var.auto_remove_hosts_after
    reschedule_unknown_after = var.reschedule_unknown_after
    max_unheard              = var.max_unheard
    enable_tls               = var.enable_tls
  })

  storage_runners = [
    for runner in flatten([
      for storage in var.network_storage : [storage.client_install_runner, storage.mount_runner]
    ]) : runner if runner != null
  ]

  # One script: configuration, shared functions, then the role.
  init_runner = {
    type = "shell"
    content = join("\n", [
      local.config,
      file("${path.module}/files/ocs-common.sh"),
      file("${path.module}/files/qmaster-init.sh"),
    ])
    destination = "ocs-qmaster-init.sh"
  }

  all_runners = concat(local.storage_runners, [local.init_runner], var.qmaster_runner)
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

# The name of the qmaster host is stored in the shared installation
# (act_qmaster), so name and address stay the same for the life of the cluster.
resource "google_compute_address" "qmaster" {
  project      = var.project_id
  name         = local.name
  region       = var.region
  subnetwork   = var.subnetwork_self_link
  address_type = "INTERNAL"
  labels       = local.labels
}

resource "google_compute_instance" "qmaster" {
  project      = var.project_id
  name         = local.name
  machine_type = var.machine_type
  zone         = var.zone
  labels       = local.labels

  # A stop and start keeps the spool directory, a replacement does not.
  allow_stopping_for_update = true

  boot_disk {
    initialize_params {
      # No labels on the disk: changing them would replace the disk, which
      # holds the spool directory of the qmaster.
      image = "projects/${var.instance_image.project}/global/images/family/${var.instance_image.family}"
      size  = var.disk_size_gb
      type  = "pd-balanced"
    }
  }

  # No public address: access is through IAP, outbound through Cloud NAT.
  network_interface {
    subnetwork = var.subnetwork_self_link
    network_ip = google_compute_address.qmaster.address
  }

  service_account {
    email  = var.service_account_email
    scopes = var.service_account_scopes
  }

  metadata = local.metadata

  lifecycle {
    # Without OS Login, gcloud compute ssh may store its keys here.
    ignore_changes = [metadata["ssh-keys"]]

    precondition {
      condition     = local.sge_root_is_shared
      error_message = "sge_root (${var.sge_root}) must be a subdirectory of an NFS or Lustre file system: add a file system module whose local_mount is a parent directory of sge_root to the 'use' list of this module."
    }

    precondition {
      condition     = local.tls_host_name_fits
      error_message = "The name of the qmaster host, ${local.host_name}, has ${length(local.host_name)} characters. With TLS the scheduler supports at most 64: use a shorter deployment_name, or set enable_tls to false."
    }
  }
}
