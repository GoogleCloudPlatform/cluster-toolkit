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

output "node_pool_names" {
  description = "Names of the node pools."
  value       = local.all_node_pools[*].name
}

locals {
  # Shared core machines only have 1 cpu allocatable, even if they have 2 cpu capacity
  vcpu        = local.machine_shared_core ? 1 : local.guest_cpus
  useable_cpu = local.set_threads_per_core ? local.threads_per_core * local.vcpu / 2 : local.vcpu

  # allocatable resource definition: https://cloud.google.com/kubernetes-engine/docs/concepts/plan-node-sizes#cpu_reservations
  second_core       = local.useable_cpu > 1 ? 1 : 0
  third_fourth_core = local.useable_cpu == 3 ? 1 : local.useable_cpu > 3 ? 2 : 0
  cores_above_four  = local.useable_cpu > 4 ? local.useable_cpu - 4 : 0

  allocatable_cpu = 0.94 + (0.99 * local.second_core) + (0.995 * local.third_fourth_core) + (0.9975 * local.cores_above_four)
}

output "allocatable_cpu_per_node" {
  description = "Number of CPUs available for scheduling pods on each node."
  value       = local.allocatable_cpu
}

output "has_gpu" {
  description = "Boolean value indicating whether nodes in the pool are configured with GPUs."
  value       = local.has_gpu
}

output "allocatable_gpu_per_node" {
  description = "Number of GPUs available for scheduling pods on each node."
  value       = local.allocatable_gpu_per_node
}

output "static_gpu_count" {
  description = "Total number of GPUs in one node pool. Available only for static node pools. See total_static_gpu_count for all node pools created by this module."
  value       = local.static_gpu_count
}

output "node_pool_count" {
  description = "Number of node pools created by this module."
  value       = length(local.all_node_pools)
}

output "total_static_node_count" {
  description = "Number of static nodes summed across all node pools created by this module."
  value       = coalesce(var.static_node_count, var.initial_node_count, 0) * length(local.all_node_pools)
}

output "total_static_gpu_count" {
  description = "Number of GPUs summed across all static node pools created by this module. Use for cluster-wide quotas."
  value       = local.static_gpu_count * length(local.all_node_pools)
}

output "reservation_subblock_node_pools" {
  description = "Map of reservation_subblocks key to the node pool name and reservation sub-block it is pinned to. Empty when reservation_subblocks is not set."
  value = {
    for k, np in google_container_node_pool.subblock_node_pool : k => {
      node_pool_name       = np.name
      reservation_subblock = local.reservation_subblocks[k]
    }
  }
}

locals {
  translate_toleration = {
    PREFER_NO_SCHEDULE = "PreferNoSchedule"
    NO_SCHEDULE        = "NoSchedule"
    NO_EXECUTE         = "NoExecute"
  }
  taints = try(local.all_node_pools[0].node_config[0].taint, [])
  tolerations = [for taint in local.taints : {
    key      = taint.key
    operator = "Equal"
    value    = taint.value
    effect   = lookup(local.translate_toleration, taint.effect, null)
  }]
}

output "tolerations" {
  description = "Tolerations needed for a pod to be scheduled on this node pool."
  value       = local.tolerations
}

locals {
  gpu_direct_enabled = var.machine_type == "a3-highgpu-8g" || var.machine_type == "a3-megagpu-8g"
  script_path = {
    a3-highgpu-8g = "enable-tcpx-in-workload.py",
    a3-megagpu-8g = "enable-tcpxo-in-workload.py"
  }
  nccl_path              = var.machine_type == "a3-highgpu-8g" ? "configs" : "scripts"
  gpu_direct_instruction = <<-EOT
    Since you are using ${var.machine_type} machine type that has GPUDirect support, your nodepool had been configured with the required plugins.
    To fully utilize GPUDirect you will need to add some components into your workload manifest. Details below:

    A sample GKE job that has GPUDirect enabled and NCCL test included has been generated locally at:
      ${abspath(local.gpu_direct_setting.updated_workload_path)}

    You can use the following commands to submit the sample job:
      kubectl create -f ${abspath(local.gpu_direct_setting.updated_workload_path)}
    After submitting the sample job, you can validate the GPU performance by initiating NCCL test included in the sample workload:
      NCCL test can be initiated from any one of the sample job Pods and coordinate with the peer Pods:
      export POD_NAME=$(kubectl get pods -l job-name=my-sample-job -o go-template='{{range .items}}{{.metadata.name}}{{"\n"}}{{end}}' | head -n 1)
      export PEER_POD_IPS=$(kubectl get pods -l job-name=my-sample-job -o go-template='{{range .items}}{{.status.podIP}}{{" "}}{{end}}')
      kubectl exec --stdin --tty --container=nccl-test $POD_NAME -- /${local.nccl_path}/allgather.sh $PEER_POD_IPS

    If you would like to enable GPUDirect for your own workload, please follow the below steps:
      export WORKLOAD_PATH=<>
      python3 ${abspath("${path.module}/gpu-direct-workload/scripts/${lookup(local.script_path, var.machine_type, "")}")} --file $WORKLOAD_PATH --rxdm ${local.gpu_direct_setting.rxdm_version}
    **WARNING**
    The "--rxdm" version is tied to the nccl-tcpx/o-installer that had been deployed to your cluster, changing it to other value might have impact on performance
    **WARNING**

    Or you can also follow our GPUDirect user guide to update your workload
    https://cloud.google.com/kubernetes-engine/docs/how-to/gpu-bandwidth-gpudirect-tcpx#add-gpudirect-manifests
  EOT
}

output "instructions" {
  description = "Instructions for submitting the sample GPUDirect enabled job."
  value       = local.gpu_direct_enabled ? local.gpu_direct_instruction : null
}

output "node_count_static" {
  description = "The number of static nodes in one node pool. See total_static_node_count for all node pools created by this module."
  value       = coalesce(var.static_node_count, var.initial_node_count, 0)
}

output "guest_accelerator" {
  description = "The accelerator type of the nodes."
  value       = local.guest_accelerator
}

output "cluster_id" {
  description = "An identifier for the gke cluster with format projects/{{project_id}}/locations/{{region}}/clusters/{{name}}."
  value       = var.cluster_id
}

output "machine_type" {
  description = "Machine Type"
  value       = var.machine_type
}

output "instance_templates" {
  description = "The URLs of Instance Templates"
  value       = [for key, template in data.google_compute_region_instance_template.instance_template : template.self_link]
}

output "node_network_tags" {
  description = "Network tags on the GKE node VMs."
  value       = distinct(flatten([for t in data.google_compute_region_instance_template.instance_template : t.tags != null ? tolist(t.tags) : []]))
}

output "tpu_accelerator_type" {
  description = "The label value for the TPU accelerator type (e.g., 'tpu-v6e-slice')."
  value       = module.tpu.is_tpu ? module.tpu.tpu_accelerator_type : null
}

output "tpu_topology" {
  description = "The topology of the TPU slice (e.g., '4x4')."
  value       = module.tpu.is_tpu ? module.tpu.tpu_topology : null
}

output "tpu_chips_per_node" {
  description = "The number of TPU chips on each node in the pool."
  value       = module.tpu.is_tpu ? module.tpu.tpu_chips_per_node : null
}

output "accelerator_topology_mode" {
  description = "The accelerator topology mode for the resource policy."
  value       = var.accelerator_topology_mode
}

output "enable_dranet" {
  description = "Boolean indicating whether managed DRANET is enabled on this node pool."
  value       = local.enable_dranet_actual
}

output "accelerator_network_profile" {
  description = "The Accelerator Network Profile configured on this node pool (e.g., 'auto' or 'auto-share'), or null if DRANET is disabled."
  value       = local.enable_dranet_actual ? coalesce(try(local.all_node_pools[0].network_config[0].accelerator_network_profile, null), local.accelerator_network_profile_actual) : null
}

output "dranet_template_name" {
  description = "The name of the DRANET ResourceClaimTemplate deployed for this node pool."
  value       = local.enable_dranet_actual ? local.dranet_template_name_actual : null
}
