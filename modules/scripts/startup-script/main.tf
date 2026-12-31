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
  labels = merge(var.labels, { ghpc_module = "startup-script", ghpc_role = "scripts" })
}

locals {
  monitoring_agent_installer = (
    var.install_cloud_ops_agent || var.install_stackdriver_agent ?
    [{
      type        = "shell"
      source      = "${path.module}/files/install_monitoring_agent.sh"
      destination = "install_monitoring_agent_automatic.sh"
      args        = var.install_cloud_ops_agent ? "ops" : "legacy" # install legacy (stackdriver)
    }] :
    []
  )

  warnings = [
    {
      type        = "data"
      content     = file("${path.module}/files/running-script-warning.sh")
      destination = "/etc/profile.d/99-running-script-warning.sh"
    }
  ]

  configure_ssh = length(var.configure_ssh_host_patterns) > 0
  host_args = {
    host_name_prefix = var.configure_ssh_host_patterns
  }

  prefix_file                  = "/usr/local/ghpc/prefix_file.json"
  ansible_docker_settings_file = "/usr/local/ghpc/ansible_docker_settings.json"

  # construct custom compute endpoint URL if compute version is provided
  compute_endpoint_url = var.compute_endpoint_version != null ? "https://www.googleapis.com/compute/${var.compute_endpoint_version}/" : null

  docker_config    = try(jsondecode(var.docker.daemon_config), {})
  docker_data_root = try(local.docker_config.data-root, null)

  configure_ssh_runners = local.configure_ssh ? [
    {
      type        = "data"
      source      = "${path.module}/files/setup-ssh-keys.sh"
      destination = "/usr/local/ghpc/setup-ssh-keys.sh"
    },
    {
      type        = "data"
      source      = "${path.module}/files/setup-ssh-keys.yml"
      destination = "/usr/local/ghpc/setup-ssh-keys.yml"
    },
    {
      type        = "data"
      content     = jsonencode(local.host_args)
      destination = local.prefix_file
    },
    {
      type        = "ansible-local"
      content     = file("${path.module}/files/configure-ssh.yml")
      destination = "configure-ssh.yml"
      args        = "-e  @${local.prefix_file}"
    }
  ] : []

  proxy_runner = var.http_proxy == "" ? [] : [
    {
      type        = "data"
      destination = "/etc/profile.d/http_proxy.sh"
      content     = <<-EOT
        #!/bin/bash
        export http_proxy=${var.http_proxy}
        export https_proxy=${var.http_proxy}
        export NO_PROXY=${var.http_no_proxy}
        EOT
    },
    {
      type        = "shell"
      source      = "${path.module}/files/configure_proxy.sh"
      destination = "configure_proxy.sh"
      args        = var.http_proxy
    }
  ]

  ofi_runner = !var.set_ofi_cloud_rdma_tunables ? [] : [
    {
      type        = "data"
      destination = "/etc/profile.d/set_ofi_cloud_rdma_tunables.sh"
      content     = <<-EOT
        #!/bin/bash
        export FI_PROVIDER="verbs;ofi_rxm"
        export FI_OFI_RXM_USE_RNDV_WRITE=0
        export FI_OFI_RXM_USE_SRX=0
        export FI_VERBS_INLINE_SIZE=39
        export I_MPI_FABRICS="shm:ofi"
        export FI_UNIVERSE_SIZE=1024
        export I_MPI_ADJUST_ALLTOALL=1
        export I_MPI_ADJUST_IALLTOALL=1
        export I_MPI_ADJUST_BCAST=4
        export I_MPI_ADJUST_IBCAST=1
        EOT
    },
  ]

  rdma_runner = !var.install_cloud_rdma_drivers ? [] : [
    {
      type        = "shell"
      source      = "${path.module}/files/install_cloud_rdma_drivers.sh"
      destination = "install_cloud_rdma_drivers.sh"
    }
  ]

  docker_runner = !var.docker.enabled ? [] : [
    {
      type        = "data"
      destination = local.ansible_docker_settings_file
      content = jsonencode({
        enable_docker_world_writable = var.docker.world_writable
        docker_daemon_config         = var.docker.daemon_config
        docker_data_root             = local.docker_data_root
      })
    },
    {
      type        = "ansible-local"
      destination = "install_docker.yml"
      content     = file("${path.module}/files/install_docker.yml")
      args        = "-e \"@${local.ansible_docker_settings_file}\""
    },
  ]

  managed_lustre_runner = !var.managed_lustre.enabled ? [] : [
    {
      type        = "ansible-local"
      destination = "install_managed_lustre.yml"
      content     = file("${path.module}/files/install_managed_lustre.yml")
      args        = "-e managed_lustre_port=${var.managed_lustre.port}"
    },
  ]

  gpu_network_wait_online_runner = !var.enable_gpu_network_wait_online ? [] : [
    {
      type        = "ansible-local"
      destination = "install_gpu_network_wait_online.yml"
      content     = file("${path.module}/files/install_gpu_network_wait_online.yml")
      args        = ""
    },
  ]

  local_ssd_filesystem_enabled = can(coalesce(var.local_ssd_filesystem.mountpoint))
  raid_setup = !local.local_ssd_filesystem_enabled ? [] : [
    {
      type        = "ansible-local"
      destination = "setup-raid.yml"
      content     = file("${path.module}/files/setup-raid.yml")
      args = join(" ", [
        "-e mountpoint=${var.local_ssd_filesystem.mountpoint}",
        "-e fs_type=${var.local_ssd_filesystem.fs_type}",
        "-e mode=${var.local_ssd_filesystem.permissions}",
      ])
    },
  ]

  supplied_ansible_runners = anytrue([for r in var.runners : r.type == "ansible-local"])
  has_ansible_runners = anytrue([
    local.supplied_ansible_runners,
    local.configure_ssh,
    var.docker.enabled,
    var.managed_lustre.enabled,
    var.enable_gpu_network_wait_online,
    local.local_ssd_filesystem_enabled
  ])

  install_ansible = coalesce(var.install_ansible, local.has_ansible_runners)
  ansible_installer = local.install_ansible ? [
    {
      type        = "file"
      source      = "${path.module}/files/build-tools.txt"
      destination = "build-tools.txt"
    },
    {
      type        = "file"
      source      = "${path.module}/files/install_ansible_requirements.txt"
      destination = "install_ansible_requirements.txt"
    },
    {
      type        = "shell"
      source      = "${path.module}/files/install_ansible.sh"
      destination = "install_ansible_automatic.sh"
      args        = var.ansible_virtualenv_path
    }
  ] : []

  hotfix_runner = [{
    type        = "shell"
    source      = "${path.module}/files/early_run_hotfixes.sh"
    destination = "early_run_hotfixes.sh"
  }]

  ml_diagnostics_daemon_runner = !var.enable_ml_diagnostics_daemon ? [] : [
    {
      type        = "shell"
      source      = "${path.module}/files/install_ml_diagnostics_agent.sh"
      destination = "install_ml_diagnostics_agent_automatic.sh"
      args        = var.ml_diagnostics_daemon_version != "" ? "--version=${var.ml_diagnostics_daemon_version}" : ""
    },
  ]

  runners = concat(
    local.warnings,
    local.hotfix_runner,
    local.proxy_runner,
    local.ofi_runner,
    local.rdma_runner,
    local.monitoring_agent_installer,
    local.ansible_installer,
    local.raid_setup, # order RAID early to ensure filesystem is ready for subsequent runners
    local.managed_lustre_runner,
    local.configure_ssh_runners,
    local.docker_runner,
    local.gpu_network_wait_online_runner,
    var.runners,
    # Append after var.runners so earlier GPU/NCCL runners finish installing
    # apt-transport-artifact-registry first, avoiding APT Signed-By clashes and
    # preventing Google Cloud ML Diagnostics repo issues from affecting earlier
    # runners.
    local.ml_diagnostics_daemon_runner,
  )

  bucket_regex               = "^gs://([^/]*)/*(.*)"
  gcs_bucket_path_trimmed    = var.gcs_bucket_path == null ? null : trimsuffix(var.gcs_bucket_path, "/")
  storage_folder_path        = local.gcs_bucket_path_trimmed == null ? null : regex(local.bucket_regex, local.gcs_bucket_path_trimmed)[1]
  storage_folder_path_prefix = local.storage_folder_path == null || local.storage_folder_path == "" ? "" : "${local.storage_folder_path}/"

  user_provided_bucket_name = try(regex(local.bucket_regex, local.gcs_bucket_path_trimmed)[0], null)
  storage_bucket_name       = coalesce(one(google_storage_bucket.configs_bucket[*].name), local.user_provided_bucket_name)

  load_runners = templatefile(
    "${path.module}/templates/startup-script-custom.tftpl",
    {
      bucket                      = local.storage_bucket_name,
      http_proxy                  = var.http_proxy,
      no_proxy                    = var.http_no_proxy,
      custom_compute_endpoint_url = local.compute_endpoint_url == null ? "" : local.compute_endpoint_url,
      gcloud_path_override        = var.gcloud_path_override == null ? "" : var.gcloud_path_override,
      runners = [
        for runner in local.runners : {
          object      = google_storage_bucket_object.scripts[basename(runner["destination"])].output_name
          type        = runner["type"]
          destination = runner["destination"]
          args        = contains(keys(runner), "args") ? runner["args"] : ""
        }
      ]
    }
  )

  stdlib_head       = file("${path.module}/files/startup-script-stdlib-head.sh")
  get_from_bucket   = file("${path.module}/files/get_from_bucket.sh")
  needrestart_guard = file("${path.module}/files/needrestart_guard.sh")
  stdlib_body       = file("${path.module}/files/startup-script-stdlib-body.sh")

  # List representing complete content, to be concatenated together.
  stdlib_list = [
    local.stdlib_head,
    local.get_from_bucket,
    local.needrestart_guard,
    local.load_runners,
    local.stdlib_body,
  ]

  # Final content output to the user
  stdlib = join("", local.stdlib_list)

  runners_map = { for runner in local.runners :
    basename(runner["destination"]) => {
      content = lookup(runner, "content", null)
      source  = lookup(runner, "source", null)
    }
  }
}

resource "random_id" "resource_name_suffix" {
  byte_length = 4
}

resource "google_storage_bucket" "configs_bucket" {
  count                       = var.gcs_bucket_path == null ? 1 : 0
  project                     = var.project_id
  name                        = "${var.deployment_name}-startup-scripts-${random_id.resource_name_suffix.hex}"
  uniform_bucket_level_access = true
  location                    = var.region
  storage_class               = "REGIONAL"
  labels                      = local.labels
}

resource "google_storage_bucket_iam_binding" "viewers" {
  bucket  = local.storage_bucket_name
  role    = "roles/storage.objectViewer"
  members = var.bucket_viewers
}

resource "google_storage_bucket_object" "scripts" {
  # this writes all scripts exactly once into GCS
  for_each       = local.runners_map
  name           = "${local.storage_folder_path_prefix}${each.key}-${substr(try(md5(each.value.content), filemd5(each.value.source)), 0, 4)}"
  content        = each.value.content
  source         = each.value.source
  source_md5hash = each.value.content != null && each.value.content != "" ? md5(each.value.content) : filemd5(each.value.source)
  bucket         = local.storage_bucket_name
  timeouts {
    create = "10m"
    update = "10m"
  }

  lifecycle {
    precondition {
      condition     = !(var.install_cloud_ops_agent && var.install_stackdriver_agent)
      error_message = "Only one of var.install_stackdriver_agent or var.install_cloud_ops_agent can be set. Stackdriver is recommended for best performance."
    }
  }
}

resource "local_file" "debug_file" {
  for_each = toset(var.debug_file != null ? [var.debug_file] : [])
  filename = var.debug_file
  content  = local.stdlib
}
