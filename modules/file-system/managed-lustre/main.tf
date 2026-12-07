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
  labels = merge(var.labels, { ghpc_module = "managed-lustre", ghpc_role = "file-system" })
}

resource "random_id" "resource_name_suffix" {
  byte_length = 4
}

data "google_compute_network_peering" "private_peering" {
  name    = var.private_vpc_connection_peering
  network = var.network_self_link
}

locals {
  server_ip                   = split(":", google_lustre_instance.lustre_instance.mount_point)[0]
  remote_mount                = split(":", google_lustre_instance.lustre_instance.mount_point)[1]
  fs_type                     = "lustre"
  mount_options               = var.mount_options
  instance_id                 = var.name != null ? var.name : "${var.deployment_name}-${random_id.resource_name_suffix.hex}"
  destination_path            = "/"
  per_unit_storage_throughput = var.enable_dynamic_tier ? null : coalesce(var.per_unit_storage_throughput, 500)

  multinic_setup_script = file("${path.module}/scripts/multi-nic-lustre-setup.sh")

  multinic_unit = "/etc/systemd/system/multi-nic-lustre.service"

  # Drop-in that makes google-startup-scripts.service (where slurm-gcp mounts
  # Lustre) wait for multi-nic-lustre.service. Needed on first boot only, when
  # cloud-init starts the unit too late; later boots order the unit through its
  # own Before=. bootcmd runs before write_files, so it writes the drop-in only
  # while the unit file does not exist yet, under /run so that it is gone after
  # the first reboot and a later "systemctl disable" is respected. The first
  # ExecStartPre reloads systemd if the unit (written later by write_files) is
  # not loaded yet, for systemd < 246. A failed unit does not block startup
  # scripts ("-" prefix).
  multinic_gss_dropin = "/run/systemd/system/google-startup-scripts.service.d/50-multi-nic-lustre.conf"

  # Drop-in that makes slurmd wait for this Lustre mount, so a node does not
  # take jobs without it. On reboot the mount comes from fstab, and if it fails
  # (see multi-nic-lustre-check.timer) slurmd would otherwise start anyway: it
  # is ordered after remote-fs.target, which does not require the mount. The
  # wait is skipped when the mount is not in fstab, and slurmd fails if the
  # mount is not back within TimeoutStartSec. Ignored on nodes without slurmd.
  multinic_slurmd_dropin = join("\n", [
    "[Service]",
    "ExecStartPre=/usr/local/sbin/multi-nic-lustre-setup.sh --wait-mount ${var.local_mount}",
    "TimeoutStartSec=300",
    "",
  ])

  # Defines the cloud-init payload that provisions the Multi-NIC setup script,
  # systemd service, and environment configuration on client nodes at boot.
  # Built as a map and yamlencode'd to ensure `#cloud-config` stays on line 1.
  multinic_cloud_config = merge({ create_hostname_file = true }, var.multinic.extra_cloud_config, {
    bootcmd = concat(lookup(var.multinic.extra_cloud_config, "bootcmd", []), [
      "test -e ${local.multinic_unit} || { mkdir -p ${dirname(local.multinic_gss_dropin)} && printf '[Service]\\nExecStartPre=-/bin/sh -c \"systemctl cat multi-nic-lustre.service >/dev/null 2>&1 || systemctl daemon-reload\"\\nExecStartPre=-/bin/systemctl start multi-nic-lustre.service\\n' > ${local.multinic_gss_dropin} && systemctl daemon-reload; }",
    ])
    write_files = concat(lookup(var.multinic.extra_cloud_config, "write_files", []), [
      {
        path        = "/usr/local/sbin/multi-nic-lustre-setup.sh"
        permissions = "0755"
        content     = local.multinic_setup_script
      },
      {
        path        = local.multinic_unit
        permissions = "0644"
        content     = file("${path.module}/files/multi-nic-lustre.service")
      },
      {
        path        = "/etc/systemd/system/slurmd.service.d/50-multi-nic-lustre.conf"
        permissions = "0644"
        content     = local.multinic_slurmd_dropin
      },
      {
        path        = "/etc/systemd/system/multi-nic-lustre-check.service"
        permissions = "0644"
        content     = file("${path.module}/files/multi-nic-lustre-check.service")
      },
      {
        path        = "/etc/systemd/system/multi-nic-lustre-check.timer"
        permissions = "0644"
        content     = file("${path.module}/files/multi-nic-lustre-check.timer")
      },
      {
        path        = "/etc/google/multinic-lustre.env"
        permissions = "0644"
        content = join("\n", [
          "MULTINIC_LNET_OPTIONS=\"${var.multinic.lnet_options}\"",
          "MULTINIC_TABLE_BASE=${var.multinic.table_base}",
          "MULTINIC_RP_FILTER=${var.multinic.rp_filter}",
          "",
        ])
      },
    ])
    runcmd = concat(lookup(var.multinic.extra_cloud_config, "runcmd", []), [
      "systemctl daemon-reload",
      "systemctl enable --now multi-nic-lustre.service",
      "systemctl enable --now multi-nic-lustre-check.timer",
    ])
  })

  multinic_user_data = "#cloud-config\n${yamlencode(local.multinic_cloud_config)}"

  install_managed_lustre_client_runner = {
    "type"        = "shell"
    "source"      = "${path.module}/scripts/install-managed-lustre-client.sh"
    "destination" = "install-managed-lustre-client${replace(var.local_mount, "/", "_")}.sh"
    "args"        = var.gke_support_enabled ? "1" : "0"
  }
  mount_runner = {
    "type"        = "shell"
    "source"      = "${path.module}/scripts/mount.sh"
    "args"        = "\"${local.server_ip}\" \"${local.remote_mount}\" \"${var.local_mount}\" \"${local.fs_type}\" \"${local.mount_options}\""
    "destination" = "mount${replace(var.local_mount, "/", "_")}.sh"
  }

  bucket_count = try(length(data.google_storage_bucket.lustre_import_bucket), 0)
}

data "google_storage_bucket" "lustre_import_bucket" {
  count = try(length(var.import_gcs_bucket_uri) > 0, false) ? 1 : 0

  name = split("//", var.import_gcs_bucket_uri)[1]
}

resource "google_lustre_instance" "lustre_instance" {
  project = var.project_id

  description = var.description
  instance_id = local.instance_id
  location    = var.zone

  filesystem                  = var.remote_mount
  capacity_gib                = var.size_gib
  per_unit_storage_throughput = local.per_unit_storage_throughput

  labels  = local.labels
  network = var.network_id

  gke_support_enabled = var.gke_support_enabled
  kms_key             = var.kms_key == "" ? null : var.kms_key

  dynamic "dynamic_tier_options" {
    for_each = var.enable_dynamic_tier ? [1] : []
    content {
      mode = "DEFAULT_CACHE"
    }
  }

  timeouts {
    create = "1h"
    update = "1h"
    delete = "1h"
  }

  depends_on = [var.private_vpc_connection_peering, data.google_storage_bucket.lustre_import_bucket]

  lifecycle {
    precondition {
      condition     = data.google_compute_network_peering.private_peering.state == "ACTIVE"
      error_message = "The subnetwork that the lustre instance is hosted on must have private service access."
    }
    precondition {
      condition     = !(var.enable_dynamic_tier && var.per_unit_storage_throughput != null)
      error_message = "per_unit_storage_throughput must not be set when enable_dynamic_tier is enabled."
    }
    precondition {
      condition     = !var.enable_dynamic_tier || (var.size_gib >= 472000 && var.size_gib % 472000 == 0)
      error_message = "For Managed Lustre Dynamic Tier, size_gib must be at least 472000 (GiB) and must be in multiples of 472000."
    }
  }

  provisioner "local-exec" {
    command     = <<EOF
      if [[ ${local.bucket_count} > 0 ]]; then
        curl -X POST \
             -H "Content-Type: application/json" \
             -H "Authorization: Bearer $(gcloud auth print-access-token)" \
             -d '{"gcsPath": {"uri":"${coalesce(var.import_gcs_bucket_uri, "gs://")}"}, "lustrePath": {"path":"${local.destination_path}"}}' \
             https://lustre.googleapis.com/v1/projects/${var.project_id}/locations/${var.zone}/instances/${local.instance_id}:importData
      fi
      EOF
    interpreter = ["bash", "-c"]
  }
}

resource "google_compute_firewall" "lnet_callback_ingress" {
  count   = var.multinic.enabled && var.multinic.create_firewall ? 1 : 0
  name    = "${local.instance_id}-allow-lnet-callbacks"
  project = var.project_id

  # network_id is projects/<project>/global/networks/<name>
  network = split("/", var.network_id)[4]

  direction     = "INGRESS"
  source_ranges = var.multinic.psa_ip_ranges

  allow {
    protocol = "tcp"
    # GKE-compatible instances use LNet port 6988 instead of 988.
    ports = [var.gke_support_enabled ? "6988" : "988", "1021-1023"]
  }

  target_tags = var.multinic.client_tags
}
