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

output "network_storage" {
  description = "Describes a remote network storage to be mounted by fs-tab."
  value = {
    server_ip               = var.server_ip
    remote_mount            = local.remote_mount
    local_mount             = var.local_mount
    local_mount_owner       = var.local_mount_owner
    local_mount_permissions = var.local_mount_permissions
    fs_type                 = local.fs_type
    mount_options           = var.mount_options
    client_install_runner   = local.client_install_runner
    mount_runner            = local.mount_runner
  }
}

check "gcs_owner" {
  assert {
    condition     = !(var.fs_type == "gcsfuse" && var.local_mount_owner != "")
    error_message = <<-EOT
      To change the ownership of the files with GCS Fuse mount use `uid` and `gid` mount_options.
    EOT
  }
}

check "gcs_mode" {
  assert {
    condition     = !(var.fs_type == "gcsfuse" && var.local_mount_permissions != "")
    error_message = <<-EOT
      To change the mode of the files with GCS Fuse mount use `dir_mode` and `file_mode` mount_options.
    EOT
  }
}


locals {
  # Update remote mount to include a slash if the fs_type requires one to exist
  remote_mount_with_slash = length(regexall("^/.*", var.remote_mount)) > 0 ? (
    var.remote_mount
  ) : format("/%s", var.remote_mount)
  remote_mount = contains(local.mount_vanilla_supported_fstype, local.fs_type) ? (
    local.remote_mount_with_slash
  ) : var.remote_mount

  ml_gke_support_enabled = coalesce(try(var.managed_lustre_options.gke_support_enabled, false), false)

  # Collapse fs_type lustre and managed lustre for most uses, only needs to be
  # different for client installation
  fs_type = strcontains(var.fs_type, "lustre") ? "lustre" : var.fs_type

  # Client Install
  ddn_lustre_installer_protocol       = coalesce(try(var.lustre_options.installer_protocol, "https"), "https")
  ddn_lustre_client_setup_tool_sha256 = lower(try(coalesce(var.lustre_options.client_setup_tool_sha256), ""))
  ddn_lustre_ca_cert_path             = replace(try(coalesce(var.lustre_options.ca_cert_path), ""), "'", "'\\''")

  ddn_lustre_client_install_script = templatefile(
    "${path.module}/templates/ddn_exascaler_luster_client_install.tftpl",
    {
      server_ip                = split("@", var.server_ip)[0]
      remote_mount             = local.remote_mount
      local_mount              = var.local_mount
      installer_protocol       = local.ddn_lustre_installer_protocol
      client_setup_tool_sha256 = local.ddn_lustre_client_setup_tool_sha256
      ca_cert_path             = local.ddn_lustre_ca_cert_path
    }
  )
  managed_lustre_client_install_script = file("${path.module}/scripts/install-managed-lustre-client.sh")
  nfs_client_install_script            = file("${path.module}/scripts/install-nfs-client.sh")
  gcs_fuse_install_script              = file("${path.module}/scripts/install-gcs-fuse.sh")
  daos_client_install_script           = file("${path.module}/scripts/install-daos-client.sh")

  install_scripts = {
    "lustre"         = local.ddn_lustre_client_install_script
    "managed_lustre" = local.managed_lustre_client_install_script
    "nfs"            = local.nfs_client_install_script
    "gcsfuse"        = local.gcs_fuse_install_script
    "daos"           = local.daos_client_install_script
  }

  client_install_runner = {
    "type"        = "shell"
    "content"     = lookup(local.install_scripts, var.fs_type, "echo 'skipping: client_install_runner not yet supported for ${var.fs_type}'")
    "destination" = "install_filesystem_client${replace(var.local_mount, "/", "_")}.sh"
    "args"        = local.ml_gke_support_enabled ? "1" : ""
  }

  mount_vanilla_supported_fstype = ["lustre", "nfs"]
  mount_runner_vanilla = {
    "type"        = "shell"
    "destination" = "mount_filesystem${replace(var.local_mount, "/", "_")}.sh"
    "args"        = "\"${var.server_ip}\" \"${local.remote_mount}\" \"${var.local_mount}\" \"${local.fs_type}\" \"${var.mount_options}\" \"${var.local_mount_permissions}\"  \"${var.local_mount_owner}\""
    "content" = (
      contains(local.mount_vanilla_supported_fstype, local.fs_type) ?
      file("${path.module}/scripts/mount.sh") :
      "echo 'skipping: mount_runner not yet supported for ${var.fs_type}'"
    )
  }
  gcsbucket = trimprefix(var.remote_mount, "gs://")
  mount_runner_gcsfuse = {
    "type"        = "shell"
    "destination" = "mount_filesystem${replace(var.local_mount, "/", "_")}.sh"
    "args"        = "\"not-used\" \"${local.gcsbucket}\" \"${var.local_mount}\" \"${local.fs_type}\" \"${var.mount_options}\""
    "content"     = file("${path.module}/scripts/mount.sh")
  }

  mount_runner_daos = {
    "type" = "shell"
    "content" = templatefile("${path.module}/templates/mount-daos.sh.tftpl", {
      access_points           = var.remote_mount
      daos_agent_config       = var.parallelstore_options.daos_agent_config
      dfuse_environment       = var.parallelstore_options.dfuse_environment
      local_mount             = var.local_mount
      local_mount_owner       = var.local_mount_owner
      local_mount_permissions = var.local_mount_permissions
      # avoid passing "--" as mount option to dfuse
      mount_options = length(var.mount_options) == 0 ? "" : join(" ", [for opt in split(",", var.mount_options) : "--${opt}"])
    })
    "destination" = "mount_filesystem${replace(var.local_mount, "/", "_")}.sh"
  }

  mount_scripts = {
    "lustre"  = local.mount_runner_vanilla
    "nfs"     = local.mount_runner_vanilla
    "gcsfuse" = local.mount_runner_gcsfuse
    "daos"    = local.mount_runner_daos
  }

  mount_runner = lookup(local.mount_scripts, local.fs_type, local.mount_runner_vanilla)
}

output "client_install_runner" {
  description = "Runner that performs client installation needed to use file system."
  value       = local.client_install_runner
}

output "mount_runner" {
  description = "Runner that mounts the file system."
  value       = local.mount_runner
}
