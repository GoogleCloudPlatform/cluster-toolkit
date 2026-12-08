## Description

This module templates and applies Google Kubernetes Engine (GKE)
[Custom Compute Class (`ComputeClass`)](https://cloud.google.com/kubernetes-engine/docs/concepts/about-custom-compute-classes)
CRDs (`apiVersion: cloud.google.com/v1`) to a GKE cluster by wrapping
`modules/management/kubectl-apply`.

It supports two complementary configuration modes:

* **Structured inline definitions (`compute_classes`)**: Declare one or more
  `ComputeClass` resources directly in blueprint YAML with prioritized machine
  families or explicit machine types, GPU or Cloud TPU slices, Compute Engine
  reservations, preexisting NodePools, DWS Flex-Start, Spot fallback,
  `when_unsatisfiable` and `active_migration` controls, node labels, taints,
  and autoscaling policies.
* **Custom manifest or template (`custom_manifest_path` and
  `custom_template_vars`)**: Render an external YAML manifest or `.tftpl`
  template file for advanced CRD fields not modeled in the inline schema (such
  as `podFamily`, `storage`, `nodeSystemConfig`, `maxPodsPerNode`,
  `priorityDefaults`, `nodePoolGroup`, and `activeMigration.configDrift`).

### Prerequisites

* **GKE cluster version**: GKE `1.30.3-gke.1451000` or later for Custom Compute
  Classes (`1.31.2+` for `tpu`, `1.32.1+` for `max_run_duration_seconds`,
  `1.32.2+` for `flex_start`, `1.34.1+` for `reservations.specific[*].zones`,
  `gvnic_enabled`, and `image_streaming`).
* **Node Auto-Provisioning (NAP)**: Standard GKE clusters should enable
  `cluster_autoscaling` when `node_pool_auto_creation` is enabled (`true`).
* **Image Streaming (optional)**: Setting `node_pool_config.image_streaming: true`
  requires enabling `containerfilesystem.googleapis.com` on the project.
* **Custom template staging**: Reference local files or `.tftpl` templates in
  blueprint YAML via `$(ghpc_stage("./path/to/file.yaml.tftpl"))`.

### Example: TPU Reservations → Spot → Flex-Start (`DoNotScaleUp`)

The following blueprint snippet prioritizes a specific TPU reservation, falls
back to Spot TPUs, and then falls back to DWS Flex-Start while preventing
silent fallback to on-demand capacity via `when_unsatisfiable: DoNotScaleUp`
(Spot is placed before Flex-Start so Flex-Start's queueing window does not
prevent Cluster Autoscaler from trying Spot on reservation stockout). On GKE
1.34.1+, optional `zones` can be set inside `reservations.specific[*]` instead
of priority-level `zones` (GKE admission rejects priority-level `location.zones`
on `Specific` reservation rules):

```yaml
- id: tpu_compute_class
  source: modules/management/custom-compute-class
  use: [gke_cluster]
  settings:
    compute_classes:
      - name: tpu-v6e-priority
        description: "TPU v6e 2x2 ladder: Specific Reservation -> Spot -> Flex-Start"
        node_pool_auto_creation: true
        when_unsatisfiable: DoNotScaleUp
        priorities:
          - tpu:
              type: tpu-v6e-slice
              count: 4
              topology: 2x2
            reservations:
              affinity: Specific
              specific:
                - name: my-tpu-reservation
                  project: $(vars.project_id)
            spot: false
          - tpu:
              type: tpu-v6e-slice
              count: 4
              topology: 2x2
            spot: true
            zones:
              - us-east5-a
          - tpu:
              type: tpu-v6e-slice
              count: 4
              topology: 2x2
            flex_start: true
            max_run_duration_seconds: 604800
            zones:
              - us-east5-a
```

### Example: Custom `.tftpl` Manifest

```yaml
- id: custom_ccc
  source: modules/management/custom-compute-class
  use: [gke_cluster]
  settings:
    custom_manifest_path: $(ghpc_stage("./templates/custom-compute-class.yaml.tftpl"))
    custom_template_vars:
      class_name: custom-compute-class
      machine_family: c3
```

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

## Providers

| Name | Version |
| ---- | ------- |
| <a name="provider_terraform"></a> [terraform](#provider\_terraform) | n/a |

## Modules

| Name | Source | Version |
| ---- | ------ | ------- |
| <a name="module_kubectl_apply"></a> [kubectl\_apply](#module\_kubectl\_apply) | ../kubectl-apply | n/a |

## Resources

| Name | Type |
| ---- | ---- |
| [terraform_data.validate_manifests](https://registry.terraform.io/providers/hashicorp/terraform/latest/docs/resources/data) | resource |

## Inputs

| Name | Description | Type | Default | Required |
| ---- | ----------- | ---- | ------- | :------: |
| <a name="input_access_token"></a> [access\_token](#input\_access\_token) | GCP OAuth2 access token for authenticating to Kubernetes API. | `string` | `null` | no |
| <a name="input_cluster_ca_certificate"></a> [cluster\_ca\_certificate](#input\_cluster\_ca\_certificate) | Base64 encoded cluster CA certificate. | `string` | `null` | no |
| <a name="input_cluster_endpoint"></a> [cluster\_endpoint](#input\_cluster\_endpoint) | Cluster control plane endpoint host. | `string` | `null` | no |
| <a name="input_cluster_id"></a> [cluster\_id](#input\_cluster\_id) | The GKE cluster ID (e.g. projects/PROJECT\_ID/locations/LOCATION/clusters/CLUSTER\_NAME). | `string` | n/a | yes |
| <a name="input_compute_classes"></a> [compute\_classes](#input\_compute\_classes) | List of Custom Compute Classes to template and apply. | <pre>list(object({<br/>    name                    = string<br/>    description             = optional(string, "")<br/>    node_pool_auto_creation = optional(bool)<br/>    autopilot               = optional(bool, false)<br/>    when_unsatisfiable      = optional(string)<br/>    active_migration        = optional(bool)<br/><br/>    priorities = list(object({<br/>      machine_family           = optional(string)<br/>      machine_type             = optional(string)<br/>      spot                     = optional(bool)<br/>      flex_start               = optional(bool, false)<br/>      max_run_duration_seconds = optional(number)<br/>      gpu = optional(object({<br/>        type           = string<br/>        count          = number<br/>        driver_version = optional(string)<br/>      }))<br/>      tpu = optional(object({<br/>        type     = string<br/>        count    = number<br/>        topology = string<br/>      }))<br/>      reservations = optional(object({<br/>        affinity = string<br/>        specific = optional(list(object({<br/>          name    = string<br/>          project = optional(string)<br/>          zones   = optional(list(string), [])<br/>        })), [])<br/>      }))<br/>      nodepools             = optional(list(string), [])<br/>      min_cores             = optional(number)<br/>      min_memory_gb         = optional(number)<br/>      min_cpu_platform      = optional(string)<br/>      placement_policy_name = optional(string)<br/>      zones                 = optional(list(string), [])<br/>    }))<br/><br/>    node_pool_config = optional(object({<br/>      image_type      = optional(string)<br/>      service_account = optional(string)<br/>      node_labels     = optional(map(string), {})<br/>      taints = optional(list(object({<br/>        key    = string<br/>        value  = optional(string)<br/>        effect = string<br/>      })), [])<br/>      gvnic_enabled   = optional(bool)<br/>      image_streaming = optional(bool)<br/>    }))<br/><br/>    autoscaling_policy = optional(object({<br/>      consolidation_delay_minutes = optional(number)<br/>      consolidation_threshold     = optional(number)<br/>    }))<br/>  }))</pre> | `[]` | no |
| <a name="input_custom_manifest_path"></a> [custom\_manifest\_path](#input\_custom\_manifest\_path) | Optional path to a custom ComputeClass YAML file or template. | `string` | `null` | no |
| <a name="input_custom_template_vars"></a> [custom\_template\_vars](#input\_custom\_template\_vars) | Optional template variables for custom\_manifest\_path if it is a templatefile. | `any` | `{}` | no |
| <a name="input_gke_cluster_exists"></a> [gke\_cluster\_exists](#input\_gke\_cluster\_exists) | A static flag that signals to downstream modules that a cluster has been created. | `bool` | `false` | no |
| <a name="input_module_id"></a> [module\_id](#input\_module\_id) | The ID of the module as defined in the blueprint. Injected by ghpc. | `string` | `"custom-compute-class"` | no |
| <a name="input_project_id"></a> [project\_id](#input\_project\_id) | The GCP project ID. If omitted, inferred from cluster\_id. | `string` | `null` | no |

## Outputs

| Name | Description |
| ---- | ----------- |
| <a name="output_compute_class_names"></a> [compute\_class\_names](#output\_compute\_class\_names) | List of applied ComputeClass CRD names. |
<!-- END OF PRE-COMMIT-TERRAFORM DOCS HOOK -->
