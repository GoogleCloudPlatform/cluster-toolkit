# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# GKE nodes mount the Slurm key directory from the controller over NFS (see
# persistent_volumes.tf). The controller module denies NFS to the controller
# from all sources except instances tagged with the cluster name, and GKE nodes
# carry GKE node tags rather than the Slurm cluster tag, so allow NFS from this
# nodeset's GKE node network tags. This rule uses the same priority as the
# controller's allow rules (998), which takes precedence over its deny rule
# (999).
locals {
  raw_nfs_firewall_name = "${var.slurm_cluster_name}-${var.nodeset_name}-nfs"
  sanitized_nfs_name    = trim(replace(lower(local.raw_nfs_firewall_name), "/[^a-z0-9-]+/", "-"), "-")
  nfs_firewall_name = length(local.sanitized_nfs_name) <= 63 ? local.sanitized_nfs_name : format(
    "%s-%s",
    trim(substr(local.sanitized_nfs_name, 0, 56), "-"),
    substr(sha1(local.raw_nfs_firewall_name), 0, 6),
  )
  nfs_ports = ["111", "2049", "20048"]

  # Prefer the authoritative slurm_cluster_name label set on controller
  # instances (avoids picking an unrelated custom "*-controller" tag when tags
  # are sorted lexicographically).
  controller_nfs_target_tag = "${coalesce(try(var.slurm_controller_instance.labels["slurm_cluster_name"], ""), var.slurm_cluster_name)}-controller"

  controller_nfs_network = try(var.slurm_controller_instance.network_interface[0].network, var.subnetwork.network)
  controller_nfs_project = try(regex("(?:^|/)projects/([^/]+)/", local.controller_nfs_network)[0], var.subnetwork.project)
  all_node_network_tags  = compact(var.node_network_tags)
  gke_default_tags       = [for t in local.all_node_network_tags : t if can(regex("^gke-.*-node$", t))]
  # source_tags uses OR logic; prefer GKE's per-cluster default node tag when
  # present so shared custom tags (e.g. allow-ssh) do not widen NFS access.
  gke_node_network_tags = length(local.gke_default_tags) > 0 ? local.gke_default_tags : local.all_node_network_tags
}

resource "google_compute_firewall" "controller_nfs_allow_gke" {
  count       = var.create_nfs_firewall_rule ? 1 : 0
  name        = local.nfs_firewall_name
  description = "Allow NFS traffic to the Slurm controller from GKE nodeset ${var.nodeset_name}"
  project     = local.controller_nfs_project
  network     = local.controller_nfs_network

  direction   = "INGRESS"
  priority    = 998
  source_tags = local.gke_node_network_tags
  target_tags = [local.controller_nfs_target_tag]

  allow {
    protocol = "tcp"
    ports    = local.nfs_ports
  }
  allow {
    protocol = "udp"
    ports    = local.nfs_ports
  }

  lifecycle {
    precondition {
      condition     = length(local.gke_node_network_tags) > 0
      error_message = "No GKE node network tags found in var.node_network_tags; wire node_network_tags from gke-node-pool or set create_nfs_firewall_rule = false to manage controller NFS firewall rules externally."
    }
  }
}
