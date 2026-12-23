## Description

This module creates a Google Kubernetes Engine
([GKE](https://cloud.google.com/kubernetes-engine)) cluster.

### Example

The following example creates a GKE cluster and a VPC designed to work with GKE.
See [VPC Network](#vpc-network) section for more information about network
requirements.

```yaml
  - id: network1
    source: modules/network/vpc
    settings:
      subnetwork_name: gke-subnet
      secondary_ranges:
        gke-subnet:
        - range_name: pods
          ip_cidr_range: 10.4.0.0/14
        - range_name: services
          ip_cidr_range: 10.0.32.0/20

  - id: gke_cluster
    source: modules/scheduler/gke-cluster
    use: [network1]
```

Also see a full [GKE example blueprint](../../../examples/hpc-gke.yaml).

### Node pool lifecycle

This module manages the system node pool separately from the cluster, following
the [Terraform provider's recommended approach](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/container_node_pool.html).
This separates node pool lifecycle management from the cluster resource in Terraform.

During creation, GKE requires an initial node pool. The module creates that
pool with one node per zone, removes it, and then creates the configured system
pool when `system_node_pool_enabled` is true (the default). This adds temporary
node usage and provisioning time. For a regional cluster using the default three
node locations, the initial pool contains three nodes.

### VPC Network

This module is configured to create a
[VPC-native cluster](https://cloud.google.com/kubernetes-engine/docs/concepts/alias-ips).
This means that alias IPs are used and that the subnetwork requires secondary
ranges for pods and services. In the example shown above these secondary ranges
are created in the VPC module. By default the `gke-cluster` module will look for
ranges with the names `pods` and `services`. These names can be configured using
the `pods_ip_range_name` and `services_ip_range_name` settings.

#### Using a Pre-existing VPC

To deploy a GKE cluster into an existing VPC and subnetwork using [pre-existing-vpc](../../network/pre-existing-vpc/README.md), ensure that the target subnetwork has [Private Google Access](https://cloud.google.com/vpc/docs/private-google-access) enabled and includes secondary IP ranges for pods and services:

```yaml
  - id: existing_network
    source: modules/network/pre-existing-vpc
    settings:
      network_name: my-existing-vpc
      subnetwork_name: my-existing-subnet

  - id: gke_cluster
    source: modules/scheduler/gke-cluster
    use: [existing_network]
    settings:
      enable_private_endpoint: false # Or set enable_external_dns_endpoint: true when deploying from outside the VPC
      pods_ip_range_name: pods
      services_ip_range_name: services
```

By default, `master_ipv4_cidr_block` is `null`, which configures GKE to use Private Service Connect (PSC) and reserve the control plane private endpoint IP directly from the cluster's primary subnetwork (`subnetwork_self_link`). This avoids `/28` CIDR collisions when deploying into pre-existing VPCs or running multiple GKE clusters in the same VPC. If you need GKE to provision a dedicated `/28` control plane endpoint subnetwork instead, set `master_ipv4_cidr_block` to an unused `/28` IPv4 CIDR range in your VPC (e.g., `1.2.3.0/28`).

### Multi-networking

To [enable Multi-networking](https://cloud.google.com/kubernetes-engine/docs/how-to/gpu-bandwidth-gpudirect-tcpx#create-gke-environment), pass multivpc module to gke-cluster module as described in example below. Passing a multivpc module enables multi networking and [Dataplane V2](https://cloud.google.com/kubernetes-engine/docs/concepts/dataplane-v2?hl=en) on the cluster.

```yaml
  - id: network
    source: modules/network/vpc
    settings:
      subnetwork_name: gke-subnet
      secondary_ranges:
        gke-subnet:
        - range_name: pods
          ip_cidr_range: 10.4.0.0/14
        - range_name: services
          ip_cidr_range: 10.0.32.0/20

  - id: multinetwork
    source: modules/network/multivpc
    settings:
      network_name_prefix: multivpc-net
      network_count: 8
      global_ip_address_range: 172.16.0.0/12
      subnetwork_cidr_suffix: 16

  - id: gke-cluster
    source: modules/scheduler/gke-cluster
    use: [network, multinetwork] ## enables multi networking and Dataplane V2 on cluster
```

Find an example of multi networking in GKE [here](../../../examples/gke-a3-megagpu/gke-a3-megagpu.yaml).

> **Note:** If you are upgrading an existing multi-network GKE cluster created with Cluster Toolkit `< v1.105.0` to `v1.105.0` or later, follow the [zero-downtime Helm release migration guide](../../management/kubectl-apply/README.md#migrating-helm-release-names-from-versions-prior-to-v11050) before running `gcluster deploy` to prevent GKE Warden admission webhook rejections on `GKENetworkParamSet` resources.

### Monitoring Components

By default, `monitoring_components` enables 10 node and system components (`SYSTEM_COMPONENTS`, `POD`, `DAEMONSET`, `DEPLOYMENT`, `STATEFULSET`, `STORAGE`, `HPA`, `CADVISOR`, `KUBELET`, `JOBSET`), and `enable_dcgm_monitoring: true` appends `DCGM` (11 components total). Kubernetes control-plane components (`APISERVER`, `SCHEDULER`, `CONTROLLER_MANAGER`) are not included in the default list; to enable or preserve them on an existing cluster, declare `monitoring_components` explicitly.

In Google Terraform Provider versions `< 8.0.0`, `monitoring_config.enable_components` is modeled as an ordered list (`schema.TypeList`), whereas the GKE API returns enabled components in an internal canonical order. Any difference in element order causes a persistent in-place update diff (`~ update in place`) on every plan.

- **Recommended (Google Terraform Provider `>= 8.0.0`, or `>= 8.7.0` with `gke-node-pool`):** Provider `8.x` evaluates `enable_components` as an unordered set (`schema.TypeSet`), eliminating order-based diffs regardless of how `monitoring_components` is sorted. Because `modules/compute/gke-node-pool` requires `google-beta >= 8.7.0`, pin `google` and `google-beta` to `>= 8.7.0, <= 8.12.0` whenever `gke-node-pool` is in the same deployment group (and run `terraform init -upgrade` when upgrading an existing `7.x` deployment). Because `terraform_providers` replaces the default provider map, repeat `project` and `region` under `configuration` (include `zone: $(vars.zone)` only if `vars.zone` is declared in your blueprint; regional blueprints that omit `vars.zone` fail expansion if it is referenced):

  ```yaml
  terraform_providers:
    google:
      source: hashicorp/google
      version: ">= 8.7.0, <= 8.12.0"
      configuration:
        project: $(vars.project_id)
        region: $(vars.region)
        # Include zone only if vars.zone is declared in your blueprint:
        # zone: $(vars.zone)
    google-beta:
      source: hashicorp/google-beta
      version: ">= 8.7.0, <= 8.12.0"
      configuration:
        project: $(vars.project_id)
        region: $(vars.region)
        # Include zone only if vars.zone is declared in your blueprint:
        # zone: $(vars.zone)
  ```

  > **Note:** For **new** clusters deployed with Google Provider `>= 8.0.0`, set `cluster_reference_type: NAME` on `gke-cluster` to avoid provider URL path concatenation errors (HTTP 404). Keep the default `SELF_LINK` on **existing** clusters to prevent destructive replacement of existing in-module node pools (`system_node_pools` and `cpu_np`).

- **Workaround for standalone `gke-cluster` or older Toolkit deployments pinned to Provider `7.x` (`>= 7.44.0, < 8.0.0`):** If a deployment without the current `gke-node-pool` module (which requires `google-beta >= 8.7.0` and fails `terraform init` on `7.x`) must remain on Google Provider `< 8.0.0`, declare `monitoring_components` in the exact canonical order returned by the GKE API. The example below includes control-plane components (`APISERVER`, `SCHEDULER`, `CONTROLLER_MANAGER`) and places `DCGM` in its canonical slot so the module does not append it at the end (omit control-plane entries if you do not need them, and set `enable_dcgm_monitoring: false` if removing `DCGM`):

  ```yaml
    - id: gke_cluster
      source: modules/scheduler/gke-cluster
      use: [network1]
      settings:
        monitoring_components:
        - SYSTEM_COMPONENTS
        - APISERVER
        - SCHEDULER
        - CONTROLLER_MANAGER
        - STORAGE
        - HPA
        - POD
        - DAEMONSET
        - DEPLOYMENT
        - STATEFULSET
        - CADVISOR
        - KUBELET
        - DCGM
        - JOBSET
  ```

### Multi-Tier Checkpointing

Set `enable_multi_tier_checkpointing: true` (alongside `enable_gcsfuse_csi: true`) to enable the GKE High Scale Checkpointing addon (Multi-Tier Checkpointing). The module emits the `high_scale_checkpointing_config` block dynamically only when `enable_multi_tier_checkpointing` is `true`, preventing spurious diffs on existing clusters that do not use it. Grant the `mtc_service_account_member` output access to a hierarchical-namespace Cloud Storage bucket and deploy the `CheckpointConfiguration` via `kubectl-apply`. For full setup instructions, see [Multi-Tier Checkpointing](../../../docs/gke-advanced-features.md#4-multi-tier-checkpointing-mtc--highscalecheckpointing).

### Cluster Limitations

The current implementation has the following limitations:

- Autopilot is not supported (Standard clusters only; Node Auto-Provisioning is supported via `cluster_autoscaling` and Zonal/Regional availability via `cluster_availability_type`)
- General addon configuration is limited to the add-ons the module exposes as inputs (for example `enable_gcsfuse_csi`, `enable_filestore_csi`, `enable_parallelstore_csi`, `enable_managed_lustre_csi`, `enable_persistent_disk_csi`, `enable_ray_operator`, `enable_inference_gateway`, `enable_node_local_dns_cache`, and `network_policy`); see the Inputs table below for the full list.

### Gateway API

Set `enable_gateway_api: true` to enable the GKE Standard
[Gateway API](https://gateway-api.sigs.k8s.io/) channel
and the `HttpLoadBalancing` addon without installing
[Inference Extension](https://gateway-api-inference-extension.sigs.k8s.io/) CRDs.
GKE requires the `HttpLoadBalancing` addon for its managed Gateway controller;
see [Deploying Gateways](https://docs.cloud.google.com/kubernetes-engine/docs/how-to/deploying-gateways#before_you_begin).
You can also install other Gateway API controllers, including agentgateway.
This setting does not install agentgateway. Since GKE owns the Gateway API CRDs,
do not replace them with separately managed manifests.

### GKE Inference Gateway

Setting `enable_inference_gateway` to `true` will enable the `HttpLoadBalancing`
addon and deploy the Inference Gateway CRDs. This feature requires a subnet with
`purpose` set to `REGIONAL_MANAGED_PROXY` in the VPC. For more information, see
the [GKE Inference Gateway documentation](https://cloud.google.com/kubernetes-engine/docs/how-to/serve-with-gke-inference-gateway).

### Google Cloud ML Diagnostics

Set `enable_ml_diagnostics: true` (alongside `configure_workload_identity_sa: true`,
on GKE `1.35.0-gke.3065000` or higher) to enable GKE-managed Google Cloud ML
Diagnostics and label `namespace` for the ML Diagnostics SDK. Set
`enable_ml_diagnostics_daemon: true` to also deploy the `diagon-daemon`
DaemonSet into its own `diagon` namespace on x86 Linux TPU and GPU nodes
(requires `enable_ml_diagnostics: true`, `namespace != "diagon"`, and GKE
`1.36.4-gke.1247000` or higher for Workload Monitoring and Auto-Capture;
optionally set `ml_diagnostics_daemon_image` to pin or mirror the image). For
full setup details covering APIs, Observability Analytics, IAM, verification,
and resource overhead, see the
[Google Cloud ML Diagnostics guide](../../../docs/ml-diagnostics.md).

## License

<!-- BEGINNING OF PRE-COMMIT-TERRAFORM DOCS HOOK -->
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

     http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.

## Requirements

| Name | Version |
| ---- | ------- |
| <a name="requirement_terraform"></a> [terraform](#requirement\_terraform) | >= 1.12.2 |
| <a name="requirement_google"></a> [google](#requirement\_google) | >= 7.44.0 |
| <a name="requirement_google-beta"></a> [google-beta](#requirement\_google-beta) | >= 7.44.0 |
| <a name="requirement_kubernetes"></a> [kubernetes](#requirement\_kubernetes) | >= 2.36 |
| <a name="requirement_time"></a> [time](#requirement\_time) | ~> 0.13 |

## Providers

| Name | Version |
| ---- | ------- |
| <a name="provider_google"></a> [google](#provider\_google) | >= 7.44.0 |
| <a name="provider_google-beta"></a> [google-beta](#provider\_google-beta) | >= 7.44.0 |
| <a name="provider_kubernetes"></a> [kubernetes](#provider\_kubernetes) | >= 2.36 |
| <a name="provider_terraform"></a> [terraform](#provider\_terraform) | n/a |
| <a name="provider_time"></a> [time](#provider\_time) | ~> 0.13 |

## Modules

| Name | Source | Version |
| ---- | ------ | ------- |
| <a name="module_high_scale_checkpointing_version_check"></a> [high\_scale\_checkpointing\_version\_check](#module\_high\_scale\_checkpointing\_version\_check) | ../../internal/semver_compare | n/a |
| <a name="module_kubectl_apply"></a> [kubectl\_apply](#module\_kubectl\_apply) | ../../management/kubectl-apply | n/a |
| <a name="module_mldiagnostics_daemon_version_check"></a> [mldiagnostics\_daemon\_version\_check](#module\_mldiagnostics\_daemon\_version\_check) | ../../internal/semver_compare | n/a |
| <a name="module_mldiagnostics_version_check"></a> [mldiagnostics\_version\_check](#module\_mldiagnostics\_version\_check) | ../../internal/semver_compare | n/a |
| <a name="module_slice_controller_version_check"></a> [slice\_controller\_version\_check](#module\_slice\_controller\_version\_check) | ../../internal/semver_compare | n/a |
| <a name="module_workload_identity"></a> [workload\_identity](#module\_workload\_identity) | terraform-google-modules/kubernetes-engine/google//modules/workload-identity | >= 46.0 |

## Resources

| Name | Type |
| ---- | ---- |
| [google-beta_google_container_cluster.gke_cluster](https://registry.terraform.io/providers/hashicorp/google-beta/latest/docs/resources/google_container_cluster) | resource |
| [google-beta_google_container_node_pool.cpu_np](https://registry.terraform.io/providers/hashicorp/google-beta/latest/docs/resources/google_container_node_pool) | resource |
| [google-beta_google_container_node_pool.system_node_pools](https://registry.terraform.io/providers/hashicorp/google-beta/latest/docs/resources/google_container_node_pool) | resource |
| [kubernetes_labels.workload_namespace_labels](https://registry.terraform.io/providers/hashicorp/kubernetes/latest/docs/resources/labels) | resource |
| [kubernetes_namespace.user_namespace](https://registry.terraform.io/providers/hashicorp/kubernetes/latest/docs/resources/namespace) | resource |
| [terraform_data.validate_high_scale_checkpointing_version](https://registry.terraform.io/providers/hashicorp/terraform/latest/docs/resources/data) | resource |
| [terraform_data.validate_ml_diagnostics_version](https://registry.terraform.io/providers/hashicorp/terraform/latest/docs/resources/data) | resource |
| [time_static.exclusion_start](https://registry.terraform.io/providers/hashicorp/time/latest/docs/resources/static) | resource |
| [google-beta_google_container_engine_versions.version_prefix_filter](https://registry.terraform.io/providers/hashicorp/google-beta/latest/docs/data-sources/google_container_engine_versions) | data source |
| [google_client_config.default](https://registry.terraform.io/providers/hashicorp/google/latest/docs/data-sources/client_config) | data source |
| [google_compute_machine_types.available_cpu_np_machines](https://registry.terraform.io/providers/hashicorp/google/latest/docs/data-sources/compute_machine_types) | data source |
| [google_compute_machine_types.available_system_machines](https://registry.terraform.io/providers/hashicorp/google/latest/docs/data-sources/compute_machine_types) | data source |
| [google_compute_zones.available](https://registry.terraform.io/providers/hashicorp/google/latest/docs/data-sources/compute_zones) | data source |
| [google_project.project](https://registry.terraform.io/providers/hashicorp/google/latest/docs/data-sources/project) | data source |

## Inputs

| Name | Description | Type | Default | Required |
| ---- | ----------- | ---- | ------- | :------: |
| <a name="input_additional_networks"></a> [additional\_networks](#input\_additional\_networks) | Additional network interface details for GKE, if any. Providing additional networks enables multi networking and creates relevant network objects on the cluster. | <pre>list(object({<br/>    network            = string<br/>    subnetwork         = string<br/>    subnetwork_project = string<br/>    network_ip         = string<br/>    nic_type           = string<br/>    stack_type         = string<br/>    queue_count        = number<br/>    access_config = list(object({<br/>      nat_ip       = string<br/>      network_tier = string<br/>    }))<br/>    ipv6_access_config = list(object({<br/>      network_tier = string<br/>    }))<br/>    alias_ip_range = list(object({<br/>      ip_cidr_range         = string<br/>      subnetwork_range_name = string<br/>    }))<br/>  }))</pre> | `[]` | no |
| <a name="input_authenticator_security_group"></a> [authenticator\_security\_group](#input\_authenticator\_security\_group) | The name of the RBAC security group for use with Google security groups in Kubernetes RBAC. Group name must be in format gke-security-groups@yourdomain.com | `string` | `null` | no |
| <a name="input_authorized_cidrs"></a> [authorized\_cidrs](#input\_authorized\_cidrs) | CIDR block(s) allowed to access the Kubernetes master through HTTPS. Accepts a single CIDR string, a comma-separated string of CIDRs, or a list of CIDR strings (including `[]`). Combined with `master_authorized_networks`. | `any` | `[]` | no |
| <a name="input_auto_monitoring_scope"></a> [auto\_monitoring\_scope](#input\_auto\_monitoring\_scope) | Scope of auto monitoring for Managed Prometheus. Valid values are 'ALL' or 'NONE'. Defaults to 'NONE'.<br/>For more information see https://docs.cloud.google.com/kubernetes-engine/docs/how-to/configure-automatic-application-monitoring | `string` | `"NONE"` | no |
| <a name="input_autoscaling_profile"></a> [autoscaling\_profile](#input\_autoscaling\_profile) | (Beta) Optimize for utilization or availability when deciding to remove nodes. Can be BALANCED or OPTIMIZE\_UTILIZATION. | `string` | `"OPTIMIZE_UTILIZATION"` | no |
| <a name="input_boot_disk_kms_key"></a> [boot\_disk\_kms\_key](#input\_boot\_disk\_kms\_key) | The Customer Managed Encryption Key (CMEK) used to encrypt the boot disks of the GKE nodes. Required if enable\_confidential\_storage is true. | `string` | `null` | no |
| <a name="input_cloud_dns_config"></a> [cloud\_dns\_config](#input\_cloud\_dns\_config) | Configuration for Using Cloud DNS for GKE.<br/><br/>  additive\_vpc\_scope\_dns\_domain: This will enable Cloud DNS additive VPC scope. Must provide a domain name that is unique within the VPC. For this to work cluster\_dns = "CLOUD\_DNS" and cluster\_dns\_scope = "CLUSTER\_SCOPE" must both be set as well.<br/>  cluster\_dns: Which in-cluster DNS provider should be used. KUBE\_DNS (default) or PROVIDER\_UNSPECIFIED or PLATFORM\_DEFAULT or CLOUD\_DNS.<br/>  cluster\_dns\_scope: The scope of access to cluster DNS records. DNS\_SCOPE\_UNSPECIFIED (default) or CLUSTER\_SCOPE or VPC\_SCOPE.<br/>  cluster\_dns\_domain: The suffix used for all cluster service records. | <pre>object({<br/>    additive_vpc_scope_dns_domain = optional(string)<br/>    cluster_dns                   = optional(string, "KUBE_DNS")<br/>    cluster_dns_scope             = optional(string, "DNS_SCOPE_UNSPECIFIED")<br/>    cluster_dns_domain            = optional(string)<br/>  })</pre> | <pre>{<br/>  "additive_vpc_scope_dns_domain": null,<br/>  "cluster_dns": "KUBE_DNS",<br/>  "cluster_dns_domain": null,<br/>  "cluster_dns_scope": "DNS_SCOPE_UNSPECIFIED"<br/>}</pre> | no |
| <a name="input_cluster_autoscaling"></a> [cluster\_autoscaling](#input\_cluster\_autoscaling) | GKE Node Auto-Provisioning (NAP) and Cluster Autoscaling configuration. Passing a non-null object enables NAP; leave null (default) to disable.<br/><br/>  service\_account\_email: The service account tied to node-provisioning. Defaults to the deployment service account.<br/>  oauth\_scopes:          Scopes assigned to nodes provisioned by NAP.<br/>  autoprovisioning\_disk\_size\_gb: The disk size of auto-provisioned nodes (GB). Default 100.<br/>  autoprovisioning\_disk\_type:    The disk type of auto-provisioned nodes. Default pd-balanced.<br/>  autoprovisioning\_cpu\_max:      The maximum number of CPU cores limit. Default 1,000,000.<br/>  autoprovisioning\_memory\_max:   The maximum Memory limit in GB. Default 10,000,000.<br/>  limits:                Explicit upper bounds to apply during scaling.<br/>    autoprovisioning\_machine\_type: GCE machine type tier (used as input).<br/>    autoprovisioning\_resource\_type: The underlying specific GKE accelerator resource name (inferred by expansion).<br/>    autoprovisioning\_max\_count:    The ceiling for specific accelerator types. Default 1000.<br/><br/>  Note: `autoprovisioning_machine_type` is consumed dynamically by the toolkit pipeline to resolve <br/>  the precise `autoprovisioning_resource_type` (e.g. `nvidia-h100-80gb`) expected by Terraform.<br/><br/>  WARNING: Enabling autoscaling defaults to effectively unlimited scaling (1,000,000 CPU cores and 10,000,000 GB of memory) unless specific limits are passed in. This may result in large unexpected billing charges if a workload misconfiguration occurs. | <pre>object({<br/>    limits = list(object({<br/>      autoprovisioning_machine_type  = optional(string)<br/>      autoprovisioning_resource_type = optional(string)<br/>      autoprovisioning_max_count     = optional(number, 1000)<br/>    }))<br/>    service_account_email         = optional(string, "")<br/>    oauth_scopes                  = optional(list(string), ["https://www.googleapis.com/auth/cloud-platform"])<br/>    autoprovisioning_disk_size_gb = optional(number, 100)<br/>    autoprovisioning_disk_type    = optional(string, "pd-balanced")<br/>    autoprovisioning_auto_upgrade = optional(bool, true)<br/>    autoprovisioning_auto_repair  = optional(bool, true)<br/>    autoprovisioning_cpu_max      = optional(number, 1000000)<br/>    autoprovisioning_memory_max   = optional(number, 10000000)<br/>  })</pre> | `null` | no |
| <a name="input_cluster_availability_type"></a> [cluster\_availability\_type](#input\_cluster\_availability\_type) | Type of cluster availability. Possible values are: {REGIONAL, ZONAL} | `string` | `"REGIONAL"` | no |
| <a name="input_cluster_reference_type"></a> [cluster\_reference\_type](#input\_cluster\_reference\_type) | How system node pools refer to the cluster. Possible values are: {SELF\_LINK, NAME}. Defaults to SELF\_LINK to prevent destructive replacement of existing node pools (since cluster is immutable). For new clusters deployed with Google Provider >= 8.0, set this to 'NAME' to avoid provider URL path concatenation errors (HTTP 404). | `string` | `"SELF_LINK"` | no |
| <a name="input_confidential_instance_type"></a> [confidential\_instance\_type](#input\_confidential\_instance\_type) | The type of technology used by the confidential nodes (e.g., SEV, SEV\_SNP, TDX). Leave null for default. | `string` | `null` | no |
| <a name="input_configure_workload_identity_sa"></a> [configure\_workload\_identity\_sa](#input\_configure\_workload\_identity\_sa) | When true, a kubernetes service account will be created and bound using workload identity to the service account used to create the cluster. | `bool` | `false` | no |
| <a name="input_default_max_pods_per_node"></a> [default\_max\_pods\_per\_node](#input\_default\_max\_pods\_per\_node) | The default maximum number of pods per node in this cluster. | `number` | `null` | no |
| <a name="input_deletion_protection"></a> [deletion\_protection](#input\_deletion\_protection) | "Determines if the cluster can be deleted by gcluster commands or not".<br/>To delete a cluster provisioned with deletion\_protection set to true, you must first set it to false and apply the changes.<br/>Then proceed with deletion as usual. | `bool` | `false` | no |
| <a name="input_deployment_name"></a> [deployment\_name](#input\_deployment\_name) | Name of the HPC deployment. Used in the GKE cluster name by default and can be configured with `prefix_with_deployment_name`. | `string` | n/a | yes |
| <a name="input_enable_confidential_nodes"></a> [enable\_confidential\_nodes](#input\_enable\_confidential\_nodes) | Enable Confidential Nodes at the cluster level. All nodes in the cluster will run on Confidential VMs. | `bool` | `false` | no |
| <a name="input_enable_confidential_storage"></a> [enable\_confidential\_storage](#input\_enable\_confidential\_storage) | Enable Confidential Storage on the cluster nodes. Node boot disks will be encrypted using keys protected by the Confidential VM. | `bool` | `false` | no |
| <a name="input_enable_dataplane_v2"></a> [enable\_dataplane\_v2](#input\_enable\_dataplane\_v2) | Enables [Dataplane v2](https://cloud.google.com/kubernetes-engine/docs/concepts/dataplane-v2). This setting is immutable on clusters. If null, will default to false unless using multi-networking, in which case it will default to true | `bool` | `null` | no |
| <a name="input_enable_dcgm_monitoring"></a> [enable\_dcgm\_monitoring](#input\_enable\_dcgm\_monitoring) | Enable GKE to collect DCGM metrics | `bool` | `true` | no |
| <a name="input_enable_external_dns_endpoint"></a> [enable\_external\_dns\_endpoint](#input\_enable\_external\_dns\_endpoint) | Allow [DNS-based approach](https://cloud.google.com/kubernetes-engine/docs/concepts/network-isolation#dns-based_endpoint) for accessing the GKE control plane.<br/>Refer this [dedicated blog](https://cloud.google.com/blog/products/containers-kubernetes/new-dns-based-endpoint-for-the-gke-control-plane) for more details. | `bool` | `false` | no |
| <a name="input_enable_filestore_csi"></a> [enable\_filestore\_csi](#input\_enable\_filestore\_csi) | The status of the Filestore Container Storage Interface (CSI) driver addon, which allows the usage of filestore instance as volumes. | `bool` | `false` | no |
| <a name="input_enable_fqdn_network_policy"></a> [enable\_fqdn\_network\_policy](#input\_enable\_fqdn\_network\_policy) | Enable FQDN Network Policy on the cluster. This feature requires GKE Dataplane V2 to be enabled. | `bool` | `false` | no |
| <a name="input_enable_gateway_api"></a> [enable\_gateway\_api](#input\_enable\_gateway\_api) | Enable the GKE Standard Gateway API channel and HttpLoadBalancing addon without installing Inference Extension CRDs. Inference Gateway also enables these prerequisites independently of this setting. | `bool` | `false` | no |
| <a name="input_enable_gcfs"></a> [enable\_gcfs](#input\_enable\_gcfs) | Enable the Google Container Filesystem (GCFS) for Image Streaming at the cluster level. | `bool` | `false` | no |
| <a name="input_enable_gcsfuse_csi"></a> [enable\_gcsfuse\_csi](#input\_enable\_gcsfuse\_csi) | The status of the GCSFuse Container Storage Interface (CSI) driver addon, which allows the usage of a GCS bucket as volumes. | `bool` | `false` | no |
| <a name="input_enable_inference_gateway"></a> [enable\_inference\_gateway](#input\_enable\_inference\_gateway) | If true, enables GKE features required for Inference Gateway, including the HttpLoadBalancing addon, and installs required CRDs. | `bool` | `false` | no |
| <a name="input_enable_k8s_beta_apis"></a> [enable\_k8s\_beta\_apis](#input\_enable\_k8s\_beta\_apis) | List of Enabled Kubernetes Beta APIs. | `list(string)` | `null` | no |
| <a name="input_enable_managed_lustre_csi"></a> [enable\_managed\_lustre\_csi](#input\_enable\_managed\_lustre\_csi) | The status of the Google Compute Engine Managed Lustre Container Storage Interface (CSI) driver addon, which allows the usage of a lustre as volumes. | `bool` | `false` | no |
| <a name="input_enable_master_global_access"></a> [enable\_master\_global\_access](#input\_enable\_master\_global\_access) | Whether the cluster master is accessible globally (from any region) or only within the same region as the private endpoint. | `bool` | `false` | no |
| <a name="input_enable_ml_diagnostics"></a> [enable\_ml\_diagnostics](#input\_enable\_ml\_diagnostics) | Enables ML Diagnostics on the GKE cluster. | `bool` | `false` | no |
| <a name="input_enable_ml_diagnostics_daemon"></a> [enable\_ml\_diagnostics\_daemon](#input\_enable\_ml\_diagnostics\_daemon) | Enables the self-managed Google Cloud ML Diagnostics daemon (`mldiagnostics-daemon`) on x86 GPU and TPU nodes. Requires `enable_ml_diagnostics = true` on GKE and the `hypercomputecluster.googleapis.com`, `logging.googleapis.com`, `monitoring.googleapis.com`, `storage.googleapis.com`, `cloudresourcemanager.googleapis.com`, and `container.googleapis.com` APIs; Workload Monitoring and Auto-Capture require GKE `1.36.4-gke.1247000`+. The node pool service account also needs `roles/storage.objectUser` and `roles/storage.bucketViewer` on the project's ML Diagnostics buckets (`diagon-<project_number>-<region>-*`). The daemon is deployed into its own `diagon` namespace, so `namespace` must not be set to `diagon`. | `bool` | `false` | no |
| <a name="input_enable_multi_networking"></a> [enable\_multi\_networking](#input\_enable\_multi\_networking) | Enables [multi networking](https://cloud.google.com/kubernetes-engine/docs/how-to/setup-multinetwork-support-for-pods#create-a-gke-cluster) (Requires GKE Enterprise). This setting is immutable on clusters and enables [Dataplane V2](https://cloud.google.com/kubernetes-engine/docs/concepts/dataplane-v2?hl=en). If null, will determine state based on if additional\_networks are passed in. | `bool` | `null` | no |
| <a name="input_enable_multi_tier_checkpointing"></a> [enable\_multi\_tier\_checkpointing](#input\_enable\_multi\_tier\_checkpointing) | The status of the High Scale Checkpointing addon (Multi-Tier Checkpointing). This feature allows GKE to manage local SSD checkpoints and background uploads to Cloud Storage for highly resilient machine learning workloads. | `bool` | `false` | no |
| <a name="input_enable_node_local_dns_cache"></a> [enable\_node\_local\_dns\_cache](#input\_enable\_node\_local\_dns\_cache) | Enable GKE NodeLocal DNSCache addon to improve DNS lookup latency | `bool` | `false` | no |
| <a name="input_enable_parallelstore_csi"></a> [enable\_parallelstore\_csi](#input\_enable\_parallelstore\_csi) | The status of the Google Compute Engine Parallelstore Container Storage Interface (CSI) driver addon, which allows the usage of a parallelstore as volumes. | `bool` | `false` | no |
| <a name="input_enable_pathways_for_tpus"></a> [enable\_pathways\_for\_tpus](#input\_enable\_pathways\_for\_tpus) | If true, deploys a dedicated CPU node pool (cpu-np) using pathways\_cpu\_node\_pool\_machine\_type (defaulting to n2d-standard-64 when enable\_confidential\_nodes is true, or n4-standard-64 otherwise) across target zones where the machine type is available. | `bool` | `false` | no |
| <a name="input_enable_persistent_disk_csi"></a> [enable\_persistent\_disk\_csi](#input\_enable\_persistent\_disk\_csi) | The status of the Google Compute Engine Persistent Disk Container Storage Interface (CSI) driver addon, which allows the usage of a PD as volumes. | `bool` | `true` | no |
| <a name="input_enable_private_endpoint"></a> [enable\_private\_endpoint](#input\_enable\_private\_endpoint) | (Beta) Whether the master's internal IP address is used as the cluster endpoint. | `bool` | `true` | no |
| <a name="input_enable_private_ipv6_google_access"></a> [enable\_private\_ipv6\_google\_access](#input\_enable\_private\_ipv6\_google\_access) | The private IPv6 google access type for the VMs in this subnet. | `bool` | `true` | no |
| <a name="input_enable_private_nodes"></a> [enable\_private\_nodes](#input\_enable\_private\_nodes) | (Beta) Whether nodes have internal IP addresses only. | `bool` | `true` | no |
| <a name="input_enable_ray_operator"></a> [enable\_ray\_operator](#input\_enable\_ray\_operator) | The status of the Ray operator addon, This feature enables Kubernetes APIs for managing and scaling Ray clusters and jobs. You control and are responsible for managing ray.io custom resources in your cluster. This feature is not compatible with GKE clusters that already have another Ray operator installed. Supports clusters on Kubernetes version 1.29.8-gke.1054000 or later. | `bool` | `false` | no |
| <a name="input_enable_shielded_nodes"></a> [enable\_shielded\_nodes](#input\_enable\_shielded\_nodes) | Enable Shielded Nodes features on all nodes in this cluster. | `bool` | `true` | no |
| <a name="input_enable_slice_controller"></a> [enable\_slice\_controller](#input\_enable\_slice\_controller) | Enables the GKE Slice Controller for Super-slicing topologies. | `bool` | `false` | no |
| <a name="input_enable_vertical_pod_autoscaling"></a> [enable\_vertical\_pod\_autoscaling](#input\_enable\_vertical\_pod\_autoscaling) | Enable vertical pod autoscaling for the cluster. | `bool` | `false` | no |
| <a name="input_gcp_public_cidrs_access_enabled"></a> [gcp\_public\_cidrs\_access\_enabled](#input\_gcp\_public\_cidrs\_access\_enabled) | Whether the cluster master is accessible via all the Google Compute Engine Public IPs. To view this list of IP addresses look here https://cloud.google.com/compute/docs/faq#find_ip_range | `bool` | `false` | no |
| <a name="input_k8s_network_names"></a> [k8s\_network\_names](#input\_k8s\_network\_names) | Kubernetes network names details for GKE. If starting index is not specified for gvnic or rdma, it would be set to the default values. | <pre>object({<br/>    gvnic_prefix      = optional(string, "")<br/>    gvnic_start_index = optional(number, 1)<br/>    gvnic_postfix     = optional(string, "")<br/>    rdma_prefix       = optional(string, "")<br/>    rdma_start_index  = optional(number, 0)<br/>    rdma_postfix      = optional(string, "")<br/>  })</pre> | <pre>{<br/>  "gvnic_postfix": "",<br/>  "gvnic_prefix": "gvnic-",<br/>  "gvnic_start_index": 1,<br/>  "rdma_postfix": "",<br/>  "rdma_prefix": "rdma-",<br/>  "rdma_start_index": 0<br/>}</pre> | no |
| <a name="input_k8s_service_account_name"></a> [k8s\_service\_account\_name](#input\_k8s\_service\_account\_name) | Kubernetes service account name to use with the gke cluster | `string` | `"workload-identity-k8s-sa"` | no |
| <a name="input_labels"></a> [labels](#input\_labels) | GCE resource labels to be applied to resources. Key-value pairs. | `map(string)` | n/a | yes |
| <a name="input_machine_mappings_json"></a> [machine\_mappings\_json](#input\_machine\_mappings\_json) | Injected JSON string containing machine mappings | `string` | `"{}"` | no |
| <a name="input_maintenance_exclusions"></a> [maintenance\_exclusions](#input\_maintenance\_exclusions) | List of maintenance exclusions. A cluster can have up to three. For each exclusion, exactly one of `end_time` or `exclusion_end_time_behavior` must be specified. If `exclusion_end_time_behavior` is used, its value must be `UNTIL_END_OF_SUPPORT`. | <pre>list(object({<br/>    name                        = string<br/>    start_time                  = optional(string)<br/>    end_time                    = optional(string)<br/>    exclusion_scope             = string<br/>    exclusion_end_time_behavior = optional(string)<br/>  }))</pre> | `[]` | no |
| <a name="input_maintenance_start_time"></a> [maintenance\_start\_time](#input\_maintenance\_start\_time) | Start time for daily maintenance operations in GMT (HH:MM format). If set to null, a daily maintenance window restriction is not configured, meaning GKE can schedule maintenance at any time. | `string` | `"09:00"` | no |
| <a name="input_master_authorized_networks"></a> [master\_authorized\_networks](#input\_master\_authorized\_networks) | External network that can access Kubernetes master through HTTPS. Must be specified in CIDR notation. | <pre>list(object({<br/>    cidr_block   = string<br/>    display_name = string<br/>  }))</pre> | `[]` | no |
| <a name="input_master_ipv4_cidr_block"></a> [master\_ipv4\_cidr\_block](#input\_master\_ipv4\_cidr\_block) | (Beta) The IP range in CIDR notation (size must be /28) to use for the hosted master network. If null (default), GKE uses Private Service Connect (PSC) and reserves the control plane endpoint IP from the cluster's primary subnetwork (`subnetwork_self_link`). | `string` | `null` | no |
| <a name="input_min_master_version"></a> [min\_master\_version](#input\_min\_master\_version) | The minimum version of the master. If unset, the cluster's version will be set by GKE to the version of the most recent official release. | `string` | `null` | no |
| <a name="input_ml_diagnostics_daemon_image"></a> [ml\_diagnostics\_daemon\_image](#input\_ml\_diagnostics\_daemon\_image) | Full container image reference (registry path plus `:tag` or `@sha256:` digest) for the Google Cloud ML Diagnostics daemon (`mldiagnostics-daemon`). Defaults to `:latest`. Avoid pinning `1.0.1`, which exceeds the daemon's `256Mi` memory limit during continuous profiling. | `string` | `"us-central1-docker.pkg.dev/hypercomputediagon-release/daemon-docker/mldiagnostics-daemon:latest"` | no |
| <a name="input_monitoring_components"></a> [monitoring\_components](#input\_monitoring\_components) | List of GKE monitoring components to enable. If empty, GKE monitoring is disabled. | `list(string)` | <pre>[<br/>  "SYSTEM_COMPONENTS",<br/>  "POD",<br/>  "DAEMONSET",<br/>  "DEPLOYMENT",<br/>  "STATEFULSET",<br/>  "STORAGE",<br/>  "HPA",<br/>  "CADVISOR",<br/>  "KUBELET",<br/>  "JOBSET"<br/>]</pre> | no |
| <a name="input_name_suffix"></a> [name\_suffix](#input\_name\_suffix) | Custom cluster name postpended to the `deployment_name`. See `prefix_with_deployment_name`. | `string` | `""` | no |
| <a name="input_namespace"></a> [namespace](#input\_namespace) | Kubernetes service account namespace to use with the gke cluster | `string` | `"default"` | no |
| <a name="input_network_id"></a> [network\_id](#input\_network\_id) | The ID of the GCE VPC network to host the cluster given in the format: `projects/<project_id>/global/networks/<network_name>`. | `string` | n/a | yes |
| <a name="input_network_policy"></a> [network\_policy](#input\_network\_policy) | Configuration for the network policy addon. Enabling network policy for clusters with GKE Dataplane V2 (ADVANCED\_DATAPATH) is not supported; GKE Dataplane V2 automatically manages network policy enforcement. | <pre>object({<br/>    enabled  = bool<br/>    provider = optional(string, "PROVIDER_UNSPECIFIED")<br/>  })</pre> | <pre>{<br/>  "enabled": false,<br/>  "provider": "PROVIDER_UNSPECIFIED"<br/>}</pre> | no |
| <a name="input_networking_mode"></a> [networking\_mode](#input\_networking\_mode) | Determines whether alias IPs or routes will be used for pod IPs in the cluster. Options are VPC\_NATIVE or ROUTES. VPC\_NATIVE enables IP aliasing. The default is VPC\_NATIVE. | `string` | `"VPC_NATIVE"` | no |
| <a name="input_pathways_cpu_node_pool_machine_type"></a> [pathways\_cpu\_node\_pool\_machine\_type](#input\_pathways\_cpu\_node\_pool\_machine\_type) | Machine type for the dedicated Pathways CPU node pool (cpu-np). Defaults to 'n2d-standard-64' if confidential nodes are enabled, or 'n4-standard-64' otherwise. Changing this on an existing cluster recreates the cpu-np nodes (evicting running pathways-head pods, so apply between runs), whereas changing min/max node counts updates autoscaling in place without recreating nodes. | `string` | `null` | no |
| <a name="input_pathways_cpu_node_pool_total_max_nodes"></a> [pathways\_cpu\_node\_pool\_total\_max\_nodes](#input\_pathways\_cpu\_node\_pool\_total\_max\_nodes) | Maximum total number of nodes in the dedicated Pathways CPU node pool (cpu-np) across all zones. | `number` | `100` | no |
| <a name="input_pathways_cpu_node_pool_total_min_nodes"></a> [pathways\_cpu\_node\_pool\_total\_min\_nodes](#input\_pathways\_cpu\_node\_pool\_total\_min\_nodes) | Minimum total number of nodes in the dedicated Pathways CPU node pool (cpu-np) across all zones. Set to 1 or more to keep a coordinator node warm and avoid scale-from-zero delays. | `number` | `0` | no |
| <a name="input_pods_ip_range_name"></a> [pods\_ip\_range\_name](#input\_pods\_ip\_range\_name) | The name of the secondary subnet ip range to use for pods. | `string` | `"pods"` | no |
| <a name="input_prefix_with_deployment_name"></a> [prefix\_with\_deployment\_name](#input\_prefix\_with\_deployment\_name) | If true, cluster name will be prefixed by `deployment_name` (ex: <deployment\_name>-<name\_suffix>). | `bool` | `true` | no |
| <a name="input_project_id"></a> [project\_id](#input\_project\_id) | The project ID to host the cluster in. | `string` | n/a | yes |
| <a name="input_region"></a> [region](#input\_region) | The region to host the cluster in. | `string` | n/a | yes |
| <a name="input_release_channel"></a> [release\_channel](#input\_release\_channel) | The release channel of this cluster. Accepted values are `RAPID`, `REGULAR`, `STABLE` and `EXTENDED`. `UNSPECIFIED` (no release channel) is still accepted but is deprecated by GKE and is rejected when creating clusters for customers that do not already use it. To hold a cluster on its version while it is enrolled in a channel, use `maintenance_exclusions`. Refer this documentation for more details: https://docs.cloud.google.com/kubernetes-engine/docs/concepts/release-channels#channels | `string` | `"REGULAR"` | no |
| <a name="input_service_account"></a> [service\_account](#input\_service\_account) | DEPRECATED: use service\_account\_email and scopes. | <pre>object({<br/>    email  = string,<br/>    scopes = set(string)<br/>  })</pre> | `null` | no |
| <a name="input_service_account_email"></a> [service\_account\_email](#input\_service\_account\_email) | Service account e-mail address to use with the system node pool | `string` | `null` | no |
| <a name="input_service_account_scopes"></a> [service\_account\_scopes](#input\_service\_account\_scopes) | Scopes to use with the system node pool. | `set(string)` | <pre>[<br/>  "https://www.googleapis.com/auth/cloud-platform"<br/>]</pre> | no |
| <a name="input_services_ip_range_name"></a> [services\_ip\_range\_name](#input\_services\_ip\_range\_name) | The name of the secondary subnet range to use for services. | `string` | `"services"` | no |
| <a name="input_subnetwork_self_link"></a> [subnetwork\_self\_link](#input\_subnetwork\_self\_link) | The self link of the subnetwork to host the cluster in. | `string` | n/a | yes |
| <a name="input_system_node_pool_disk_size_gb"></a> [system\_node\_pool\_disk\_size\_gb](#input\_system\_node\_pool\_disk\_size\_gb) | Size of disk for each node of the system node pool. | `number` | `100` | no |
| <a name="input_system_node_pool_disk_type"></a> [system\_node\_pool\_disk\_type](#input\_system\_node\_pool\_disk\_type) | Disk type for each node of the system node pool. | `string` | `null` | no |
| <a name="input_system_node_pool_enable_secure_boot"></a> [system\_node\_pool\_enable\_secure\_boot](#input\_system\_node\_pool\_enable\_secure\_boot) | Enable secure boot for the nodes.  Keep enabled unless custom kernel modules need to be loaded. See [here](https://cloud.google.com/compute/shielded-vm/docs/shielded-vm#secure-boot) for more info. | `bool` | `true` | no |
| <a name="input_system_node_pool_enabled"></a> [system\_node\_pool\_enabled](#input\_system\_node\_pool\_enabled) | Create a system node pool. | `bool` | `true` | no |
| <a name="input_system_node_pool_image_type"></a> [system\_node\_pool\_image\_type](#input\_system\_node\_pool\_image\_type) | The OS image type used for the system node pool nodes. Use either COS\_CONTAINERD or UBUNTU\_CONTAINERD. | `string` | `"COS_CONTAINERD"` | no |
| <a name="input_system_node_pool_kubernetes_labels"></a> [system\_node\_pool\_kubernetes\_labels](#input\_system\_node\_pool\_kubernetes\_labels) | Kubernetes labels to be applied to each node in the node group. Key-value pairs.<br/>(The `kubernetes.io/` and `k8s.io/` prefixes are reserved by Kubernetes Core components and cannot be specified) | `map(string)` | `null` | no |
| <a name="input_system_node_pool_machine_type"></a> [system\_node\_pool\_machine\_type](#input\_system\_node\_pool\_machine\_type) | Machine type for the system node pool. Defaults to 'n2d-standard-4' if confidential nodes are enabled. Otherwise, it defaults to 'n4-standard-4' if available in the target region/zones, falling back to 'n2d-standard-4'. | `string` | `null` | no |
| <a name="input_system_node_pool_name"></a> [system\_node\_pool\_name](#input\_system\_node\_pool\_name) | Name of the system node pool. | `string` | `"system"` | no |
| <a name="input_system_node_pool_node_count"></a> [system\_node\_pool\_node\_count](#input\_system\_node\_pool\_node\_count) | The total min and max nodes to be maintained in the system node pool. | <pre>object({<br/>    total_min_nodes = number<br/>    total_max_nodes = number<br/>  })</pre> | <pre>{<br/>  "total_max_nodes": 150,<br/>  "total_min_nodes": 2<br/>}</pre> | no |
| <a name="input_system_node_pool_taints"></a> [system\_node\_pool\_taints](#input\_system\_node\_pool\_taints) | Taints to be applied to the system node pool. | <pre>list(object({<br/>    key    = string<br/>    value  = any<br/>    effect = string<br/>  }))</pre> | <pre>[<br/>  {<br/>    "effect": "NO_SCHEDULE",<br/>    "key": "components.gke.io/gke-managed-components",<br/>    "value": true<br/>  }<br/>]</pre> | no |
| <a name="input_system_node_pool_zones"></a> [system\_node\_pool\_zones](#input\_system\_node\_pool\_zones) | The zones to use for the system node pool (and candidate zones for cpu-np when enable\_pathways\_for\_tpus is true, filtered by pathways\_cpu\_node\_pool\_machine\_type availability). If not specified, the cluster default node zone(s) will be used. | `list(string)` | `null` | no |
| <a name="input_timeout_create"></a> [timeout\_create](#input\_timeout\_create) | Timeout for creating a cluster and its node pools (e.g., '30m', '60m', '2h', '1h30m'). Must be a positive duration string with 's', 'm', or 'h' units. If null, defaults to the Terraform provider timeout (90m for cluster, 2h for node pools). | `string` | `null` | no |
| <a name="input_timeout_delete"></a> [timeout\_delete](#input\_timeout\_delete) | Timeout for deleting a cluster and its node pools (e.g., '30m', '60m', '2h', '1h30m'). Must be a positive duration string with 's', 'm', or 'h' units. If null, defaults to the Terraform provider timeout (90m for cluster, 2h for node pools). | `string` | `null` | no |
| <a name="input_timeout_update"></a> [timeout\_update](#input\_timeout\_update) | Timeout for updating a cluster and its node pools (e.g., '30m', '60m', '2h', '1h30m'). Must be a positive duration string with 's', 'm', or 'h' units. If null, defaults to the Terraform provider timeout (90m for cluster, 2h for node pools). | `string` | `null` | no |
| <a name="input_upgrade_settings"></a> [upgrade\_settings](#input\_upgrade\_settings) | Defines gke cluster upgrade settings. It is highly recommended that you define all max\_surge and max\_unavailable.<br/>If max\_surge is not specified, it would be set to a default value of 0.<br/>If max\_unavailable is not specified, it would be set to a default value of 1. | <pre>object({<br/>    strategy        = string<br/>    max_surge       = optional(number)<br/>    max_unavailable = optional(number)<br/>  })</pre> | <pre>{<br/>  "max_surge": 0,<br/>  "max_unavailable": 1,<br/>  "strategy": "SURGE"<br/>}</pre> | no |
| <a name="input_version_prefix"></a> [version\_prefix](#input\_version\_prefix) | If provided, Terraform will only return versions that match the string prefix. For example, `1.35.` will match all `1.35` series releases. Since this is just a string match, it's recommended that you append a `.` after minor versions to ensure that prefixes such as `1.3` don't match versions like `1.30.1-gke.10` accidentally. | `string` | `"1.35."` | no |
| <a name="input_zone"></a> [zone](#input\_zone) | Zone for a zonal cluster. | `string` | `null` | no |

## Outputs

| Name | Description |
| ---- | ----------- |
| <a name="output_boot_disk_kms_key"></a> [boot\_disk\_kms\_key](#output\_boot\_disk\_kms\_key) | The Customer Managed Encryption Key (CMEK) used to encrypt the boot disks of the GKE nodes. |
| <a name="output_cluster_ca_certificate"></a> [cluster\_ca\_certificate](#output\_cluster\_ca\_certificate) | The base64 encoded public certificate authority data for the GKE cluster. |
| <a name="output_cluster_endpoint"></a> [cluster\_endpoint](#output\_cluster\_endpoint) | The IP address or endpoint of the GKE cluster control plane. |
| <a name="output_cluster_id"></a> [cluster\_id](#output\_cluster\_id) | An identifier for the resource with format projects/{{project\_id}}/locations/{{region}}/clusters/{{name}}. |
| <a name="output_confidential_instance_type"></a> [confidential\_instance\_type](#output\_confidential\_instance\_type) | The type of technology used by the confidential nodes. |
| <a name="output_enable_confidential_nodes"></a> [enable\_confidential\_nodes](#output\_enable\_confidential\_nodes) | Indicates whether Confidential Nodes are enabled at the cluster level. |
| <a name="output_enable_confidential_storage"></a> [enable\_confidential\_storage](#output\_enable\_confidential\_storage) | Indicates whether Confidential Storage is enabled at the cluster level. |
| <a name="output_enable_multi_tier_checkpointing"></a> [enable\_multi\_tier\_checkpointing](#output\_enable\_multi\_tier\_checkpointing) | Indicates whether High Scale Checkpointing (Multi-Tier Checkpointing) is enabled. |
| <a name="output_enable_pathways_for_tpus"></a> [enable\_pathways\_for\_tpus](#output\_enable\_pathways\_for\_tpus) | Indicates whether Pathways for TPUs is enabled. |
| <a name="output_enable_slice_controller"></a> [enable\_slice\_controller](#output\_enable\_slice\_controller) | Indicates whether the GKE Slice Controller is enabled. |
| <a name="output_gke_cluster_exists"></a> [gke\_cluster\_exists](#output\_gke\_cluster\_exists) | A static flag that signals to downstream modules that a cluster has been created. |
| <a name="output_gke_version"></a> [gke\_version](#output\_gke\_version) | GKE cluster's version. |
| <a name="output_instructions"></a> [instructions](#output\_instructions) | Instructions on how to connect to the created cluster. |
| <a name="output_k8s_service_account_name"></a> [k8s\_service\_account\_name](#output\_k8s\_service\_account\_name) | Name of k8s service account. |
| <a name="output_mtc_service_account_member"></a> [mtc\_service\_account\_member](#output\_mtc\_service\_account\_member) | Workload Identity Federation principal of the Multi-Tier Checkpointing (MTC) driver's Kubernetes service account. Grant it object access on the MTC checkpoint bucket; it is only used when enable\_multi\_tier\_checkpointing is true. |
| <a name="output_namespace"></a> [namespace](#output\_namespace) | The namespace where Workload Identity is configured (created if not 'default'). |
| <a name="output_node_service_account"></a> [node\_service\_account](#output\_node\_service\_account) | The GCP Service Account email used by the GKE node pools. |
| <a name="output_system_node_pool_id"></a> [system\_node\_pool\_id](#output\_system\_node\_pool\_id) | The ID of the system node pool. |
<!-- END OF PRE-COMMIT-TERRAFORM DOCS HOOK -->
