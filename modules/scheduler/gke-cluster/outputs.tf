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

output "cluster_id" {
  description = "An identifier for the resource with format projects/{{project_id}}/locations/{{region}}/clusters/{{name}}."
  value       = google_container_cluster.gke_cluster.id
}

output "gke_cluster_exists" {
  description = "A static flag that signals to downstream modules that a cluster has been created."
  value       = true
  depends_on = [
    google_container_cluster.gke_cluster
  ]
}

locals {
  private_endpoint_message = trimspace(
    <<-EOT
      This cluster was created with 'enable_private_endpoint: true'. 
      It cannot be accessed from a public IP addresses.
      One way to access this cluster is from a VM created in the GKE cluster subnet.
    EOT
  )
  master_authorized_networks_message = length(local.master_authorized_networks) == 0 ? "" : trimspace(
    <<-EOT
    The following networks have been authorized to access this cluster:
    ${join("\n", [for x in local.master_authorized_networks : x.display_name != null && x.display_name != "" ? "  ${x.display_name}: ${x.cidr_block}" : "  ${x.cidr_block}"])}
    EOT
  )
  public_endpoint_message = trimspace(
    <<-EOT
      To add authorized networks you can allowlist your IP with this command:
        gcloud container clusters update ${google_container_cluster.gke_cluster.name} \
          --region ${google_container_cluster.gke_cluster.location} \
          --project ${var.project_id} \
          --enable-master-authorized-networks \
          --master-authorized-networks <IP Address>/32
    EOT
  )
  allowlist_your_ip_message = var.enable_private_endpoint ? local.private_endpoint_message : local.public_endpoint_message
  kubernetes_service_account_message = local.k8s_service_account_name == null ? "" : trimspace(
    <<-EOT
      Use the following Kubernetes Service Account in the ${var.namespace} namespace to run your workloads:
        ${local.k8s_service_account_name}
      The GCP Service Account mapped to this Kubernetes Service Account is:
        ${local.sa_email}
    EOT
  )
  kubernetes_cluster_fetch_credential_message = var.enable_external_dns_endpoint ? trimspace(
    <<-EOT
      Use the following command to fetch credentials for the created cluster:
        gcloud container clusters get-credentials ${google_container_cluster.gke_cluster.name} \
          --region ${google_container_cluster.gke_cluster.location} \
          --project ${var.project_id} \
          --dns-endpoint
    EOT
    ) : trimspace(
    <<-EOT
      Use the following command to fetch credentials for the created cluster:
        gcloud container clusters get-credentials ${google_container_cluster.gke_cluster.name} \
          --region ${google_container_cluster.gke_cluster.location} \
          --project ${var.project_id}
    EOT
  )

  mldiagnostics_message = !var.enable_ml_diagnostics ? "" : trimspace(
    <<-EOT
      ML Diagnostics has been configured:
        - Namespace '${var.namespace}' has been labeled 'managed-mldiagnostics-gke: "true"' to enable webhook injection.
        - Ensure workloads run in the '${var.namespace}' namespace.
        - Ensure your workload pods use the Kubernetes Service Account configured with Workload Identity: '${local.k8s_service_account_name}'.
    EOT
  )

  mldiagnostics_daemon_message = !var.enable_ml_diagnostics_daemon ? "" : trimspace(
    <<-EOT
      Google Cloud ML Diagnostics daemon has been deployed:
        - DaemonSet 'diagon-daemon' is deployed in namespace 'diagon' (targeting x86 GPU and TPU nodes with image '${var.ml_diagnostics_daemon_image}').
        - Verify daemon health: kubectl logs -n diagon ds/diagon-daemon --tail=50
        - Ensure the '_Default' log bucket has Log Analytics enabled and the node pool service account has 'roles/storage.objectUser' and 'roles/storage.bucketViewer' on the project's ML Diagnostics buckets ('diagon-<project_number>-<region>-*') for daemon profile uploads.
        - Workload Monitoring and Auto-Capture require GKE ${local.mldiagnostics_daemon_wlm_minimum_version} or higher.
    EOT
  )
}

output "instructions" {
  description = "Instructions on how to connect to the created cluster."
  value = trimspace(
    <<-EOT
      ${local.master_authorized_networks_message}

      ${local.allowlist_your_ip_message}

      ${local.kubernetes_cluster_fetch_credential_message}

      ${local.kubernetes_service_account_message}

      ${local.mldiagnostics_message}

      ${local.mldiagnostics_daemon_message}
    EOT
  )
}

output "k8s_service_account_name" {
  description = "Name of k8s service account."
  value       = local.k8s_service_account_name
}

output "gke_version" {
  description = "GKE cluster's version."
  value       = google_container_cluster.gke_cluster.master_version
}

output "system_node_pool_id" {
  description = "The ID of the system node pool."
  value       = var.system_node_pool_enabled ? one(google_container_node_pool.system_node_pools[*].id) : null
}

output "enable_slice_controller" {
  description = "Indicates whether the GKE Slice Controller is enabled."
  value       = var.enable_slice_controller
}

output "namespace" {
  description = "The namespace where Workload Identity is configured (created if not 'default')."
  value       = var.namespace
}

output "enable_pathways_for_tpus" {
  description = "Indicates whether Pathways for TPUs is enabled."
  value       = var.enable_pathways_for_tpus
}

output "cluster_endpoint" {
  description = "The IP address or endpoint of the GKE cluster control plane."
  value       = google_container_cluster.gke_cluster.endpoint
}

output "cluster_ca_certificate" {
  description = "The base64 encoded public certificate authority data for the GKE cluster."
  value       = google_container_cluster.gke_cluster.master_auth[0].cluster_ca_certificate
}

output "enable_confidential_nodes" {
  description = "Indicates whether Confidential Nodes are enabled at the cluster level."
  value       = var.enable_confidential_nodes
}

output "confidential_instance_type" {
  description = "The type of technology used by the confidential nodes."
  value       = var.confidential_instance_type
}

output "enable_confidential_storage" {
  description = "Indicates whether Confidential Storage is enabled at the cluster level."
  value       = var.enable_confidential_storage
}

output "boot_disk_kms_key" {
  description = "The Customer Managed Encryption Key (CMEK) used to encrypt the boot disks of the GKE nodes."
  value       = var.boot_disk_kms_key
}

output "node_service_account" {
  description = "The GCP Service Account email used by the GKE node pools."
  value       = local.sa_email
}

output "mtc_service_account_member" {
  description = "Workload Identity Federation principal of the Multi-Tier Checkpointing (MTC) driver's Kubernetes service account. Grant it object access on the MTC checkpoint bucket; it is only used when enable_multi_tier_checkpointing is true."
  # Referencing the cluster's workload pool makes IAM grants on this principal
  # wait for the cluster, which creates the pool in a new project.
  value = "principal://iam.googleapis.com/projects/${data.google_project.project.number}/locations/global/workloadIdentityPools/${google_container_cluster.gke_cluster.workload_identity_config[0].workload_pool}/subject/ns/gke-managed-checkpointing/sa/gke-checkpointing-multitier-node"
}

output "enable_multi_tier_checkpointing" {
  description = "Indicates whether High Scale Checkpointing (Multi-Tier Checkpointing) is enabled."
  value       = var.enable_multi_tier_checkpointing
}
