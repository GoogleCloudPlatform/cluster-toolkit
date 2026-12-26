## Description

This module simplifies the following functionality:

* Applying Kubernetes manifests to GKE clusters: It provides flexible options for specifying manifests, allowing you to either directly embed them as strings content or reference them from URLs, files, templates, or entire .yaml and .tftpl files in directories.
* Deploying commonly used infrastructure like [Kueue](https://kueue.sigs.k8s.io/docs/),[Jobset](https://jobset.sigs.k8s.io/docs/), [NCCL gIB plugin](https://docs.cloud.google.com/ai-hypercomputer/docs/nccl/overview) or [`asapd-lite`](https://docs.cloud.google.com/ai-hypercomputer/docs/create/gke-ai-hypercompute-custom-a4x-max#configure-mrdma-nics) daemonset.

> Note: Kueue can work with a variety of frameworks out of the box, find them [here](https://kueue.sigs.k8s.io/docs/tasks/run/)

### Explanation

* **Manifest:**
  * **Raw String:** Specify manifests directly within the module configuration using the `content: manifest_body` format.
  * **File/Template/Directory Reference:** Set `source` to the path to:
    * A single URL to a manifest file. Ex.: `https://github.com/.../myrepo/manifest.yaml`.

    > **Note:** Applying from a URL has important limitations. Please review the [Considerations & Callouts for Applying from URLs](#applying-manifests-from-urls-considerations--callouts) section below.
    * A single local YAML manifest file (`.yaml` or `.yml`). Ex.: `./manifest.yaml`.
    * A template file (`.tftpl`) to generate a manifest. Ex.: `./template.yaml.tftpl`. You can pass the variables to format the template file in `template_vars`.
    * A directory containing multiple YAML or template files. Ex: `./manifests/` or `./manifests`. The module correctly identifies directories even if the trailing slash is omitted. For security and stability, the module only processes files with `.yaml`, `.yml`, or `.tftpl` extensions. Other files in the directory (like `README.md` etc. ) are automatically ignored.

#### Manifest Example

```yaml
- id: existing-gke-cluster
  source: modules/scheduler/pre-existing-gke-cluster
  settings:
    project_id: $(vars.project_id)
    cluster_name: my-gke-cluster
    region: us-central1

- id: kubectl-apply
  source: modules/management/kubectl-apply
  use: [existing-gke-cluster]
  settings:
    apply_manifests:
      - content: |
          apiVersion: v1
          kind: Namespace
          metadata:
            name: my-namespace
      - source: "https://github.com/kubernetes-sigs/jobset/releases/download/v0.6.0/manifests.yaml"
      - source: $(ghpc_stage("manifests/configmap1.yaml"))
      - source: $(ghpc_stage("manifests/configmap2.yaml.tftpl"))
        template_vars: {name: "dev-config", public: "false"}
      - source: $(ghpc_stage("manifests"))/
        template_vars: {name: "dev-config", public: "false"}
```

#### Pre-build infrastructure Example

```yaml
  - id: workload_component_install
    source: modules/management/kubectl-apply
    use: [gke_cluster]
    settings:
      kueue:
        install: true
        config_path: $(ghpc_stage("manifests/user-provided-kueue-config.yaml"))
      jobset:
        install: true
```

The `config_path` field in `kueue` installation accepts a template file, too. You will need to provide variables for the template using `config_template_vars` field.

```yaml
  - id: workload_component_install
    source: modules/management/kubectl-apply
    use: [gke_cluster]
    settings:
      kueue:
        install: true
        config_path: $(ghpc_stage("manifests/user-provided-kueue-config.yaml.tftpl"))
        config_template_vars: {name: "dev-config", public: "false"}
      jobset:
        install: true
```

### TPU Flavor Quotas Override (Pathways active)

When Pathways is active, the TPU worker pods request both TPU and CPU/Memory resources. To prevent Kueue from blocking these pods, the default configuration uses high "unlimited" defaults (`999999` and `999999T`) for CPU and Memory quotas on the TPU flavor.

If you want to enforce strict capacity sharing on the TPU pool, you can override these defaults by specifying `tpu_flavor_cpu_quota` and `tpu_flavor_memory_quota` inside `config_template_vars`. You can also set `pathways_node_pool` (default `cpu-np`) to pin `pathways-flavor` to a custom Pathways head CPU node pool:

```yaml
  - id: workload_component_install
    source: modules/management/kubectl-apply
    use: [gke_cluster]
    settings:
      kueue:
        install: true
        config_template_vars:
          tpu_flavor_cpu_quota: 1024
          tpu_flavor_memory_quota: "4096G"
```

### Kueue `waitForPodsReady` Configuration

Kueue 0.19+ enables [`waitForPodsReady`](https://kueue.sigs.k8s.io/docs/tasks/manage/setup_wait_for_pods_ready/) by default (`timeout: "30m"` and `recoveryTimeout: "30m"`). When Pathways is enabled (`enable_pathways_for_tpus: true`) on Kueue `>= 0.19.0`, this module keeps `timeout: "30m"` for initial admission deadlock protection and defaults `recoveryTimeout: "0s"`, which disables mid-run recovery eviction so elastic Pathways jobs (`--pathways-elastic-slices`) can continue training on surviving slices while waiting longer than 30 minutes for replacement TPU slice nodes. On non-Pathways clusters and earlier Kueue versions, the chart's default `waitForPodsReady` configuration is left unchanged unless `kueue.wait_for_pods_ready` is set.

You can explicitly configure `timeout`, `recovery_timeout`, and `block_admission` under `kueue.wait_for_pods_ready` (supported on Kueue `>= 0.19.0`; `timeout` must be `> 0s`, while `recovery_timeout: "0s"` disables recovery eviction):

```yaml
  - id: workload_component_install
    source: modules/management/kubectl-apply
    use: [gke_cluster]
    settings:
      kueue:
        install: true
        wait_for_pods_ready:
          timeout: "30m"
          recovery_timeout: "0s"
          block_admission: false
```

### Custom Kueue Helm Values & Manager Configuration

To customize Kueue controller-manager settings (`managerConfig.controllerManagerConfigYaml`), `controllerManager.featureGates`, metrics, or other [Kueue Helm chart values](https://kueue.sigs.k8s.io/docs/installation/#install-by-helm) during installation—while using `config_path` for post-install `ClusterQueue`, `LocalQueue`, and `ResourceFlavor` manifests—set `kueue.helm_values_path` (and optional `kueue.helm_values_template_vars` when pointing to a `.tftpl` template):

```yaml
  - id: workload_component_install
    source: modules/management/kubectl-apply
    use: [gke_cluster]
    settings:
      kueue:
        install: true
        helm_values_path: $(ghpc_stage("manifests/kueue-helm-values.yaml"))
        config_path: $(ghpc_stage("manifests/user-provided-kueue-config.yaml"))
```

Example `manifests/kueue-helm-values.yaml`:

```yaml
controllerManager:
  featureGates:
    - name: VisibilityOnDemand
      enabled: true
managerConfig:
  controllerManagerConfigYaml: |
    apiVersion: config.kueue.x-k8s.io/v1beta2
    kind: Configuration
    metrics:
      enableClusterQueueResources: true
    manageJobsWithoutQueueName: true
    managedJobsNamespaceSelector:
      matchExpressions:
        - key: kubernetes.io/metadata.name
          operator: In
          values:
            - default
    resources:
      excludeResourcePrefixes:
        - networking.gke.io.networks/
```

When `helm_values_path` is provided:
* `controllerManager.featureGates` entries are merged by `name` onto the module's base feature gates (`TopologyAwareScheduling: true`, plus disabled DRA feature gates on Kueue `0.18.0`–`0.20.x` or `KueueDRAExcludeDeviceClasses: true` on Kueue `>= 0.21.0`), with user entries taking precedence on matching gate names. Always place feature gates under `controllerManager.featureGates` (not inside `managerConfig.controllerManagerConfigYaml`), and leave `fullnameOverride` / `nameOverride` unset or `"kueue"`.
* `controllerManager.tolerations` preserves the GKE `components.gke.io/gke-managed-components` toleration unless explicitly overridden.
* `managerConfig.controllerManagerConfigYaml` (`apiVersion: config.kueue.x-k8s.io/v1beta2`, `kind: Configuration`) is merged onto the module's base `Configuration` (including Pathways / `wait_for_pods_ready` defaults and, on Kueue `>= 0.21.0`, default `resources.excludeDeviceClassNames` for GKE DRANET (`mrdma.google.com`, `irdma.google.com`, `netdev.google.com`) and NVIDIA ComputeDomain (`compute-domain-default-channel.nvidia.com`) companion device classes): nested maps such as `metrics`, `controller.groupKindConcurrency`, `waitForPodsReady`, and `resources` merge keys (with `null` omitting keys), while list fields such as `integrations.frameworks` and `resources.excludeDeviceClassNames` replace the base list when specified. Because Kueue `>= 0.21.0` keeps `KueueDRAIntegration` enabled (unlike `0.18.0`–`0.20.x`, which disabled DRA integration entirely), workloads claiming any other `DeviceClass`—such as a custom `dranet_device_class_name` on `gke-node-pool` or NVIDIA DRA GPU driver classes (`gpu.nvidia.com`, `mig.nvidia.com`)—will be rejected as inadmissible (`DeviceClass ... is not mapped in DRA configuration`) unless that class is added to `resources.excludeDeviceClassNames` or mapped in `resources.deviceClassMappings`. Place configuration overrides in `managerConfig.controllerManagerConfigYaml` rather than `managerConfig.structuredOverrides` or `managerConfig.mode: structured` (which are rejected because this module renders `controllerManagerConfigYaml`). When overriding `resources.deviceClassMappings`, entries cannot overlap `resources.excludeDeviceClassNames` (override or set `excludeDeviceClassNames: null` if mapping any of the default classes). If you disable `KueueDRAExcludeDeviceClasses` via `controllerManager.featureGates` on Kueue `>= 0.21.0`, the default `resources.excludeDeviceClassNames` entry is automatically omitted; if you disable `KueueDRAIntegration`, the module also auto-disables its dependent Beta DRA gates (`KueueDRAIntegrationExtendedResource`, `KueueDRAIntegrationPartitionableDevices`, `KueueDRAIntegrationConsumableCapacity`, `KueueDRAIntegrationPrioritizedList`) so the controller starts cleanly, defaults `KueueDRARejectWorkloadsWhenDRADisabled` to `false` (still overridable to `true`), and omits `KueueDRAExcludeDeviceClasses` and the default `resources.excludeDeviceClassNames`. When using a `NotIn` `managedJobsNamespaceSelector`, always exclude `kube-system` and `kueue-system`. On Kueue `>= 0.19.0`, setting `waitForPodsReady: null` omits the module override and reverts to Kueue's defaults (`30m` / `30m`); disabling `waitForPodsReady` completely requires setting `{name: DisableWaitForPodsReady, enabled: true}` in `controllerManager.featureGates`.
* Pass only the chart keys you want to override (not a full `helm show values` export): chart fields like `controllerManager.replicas` and `controllerManager.manager.resources` override `kueue.controller_*` (including `enable_dynamic_slicing_for_tpus` defaults of `16` CPU / `64Gi` memory—when overriding `controllerManager.manager.resources`, set both `requests` and `limits` so `requests` never exceed `limits`), and `waitForPodsReady` fields in `controllerManagerConfigYaml` override `kueue.wait_for_pods_ready`.
* Setting `enableCertManager: true` requires `cert-manager` CRDs to be pre-installed in an earlier module or deployment group (it cannot be combined with `cert_manager.install: true` in the same `kubectl-apply` module because Kueue is installed before `cert-manager`).
* After editing a staged values file (`ghpc_stage(...)`), re-run `gcluster deploy <blueprint.yaml> -w` to re-stage the updated file and apply the Helm upgrade (Helm automatically restarts `kueue-controller-manager` when `kueue-manager-config` changes).

You can specify a particular kueue version that you would like to use using the `version` flag. By default, we recommend customers to [use v0.21.0](https://github.com/GoogleCloudPlatform/cluster-toolkit/blob/main/modules/management/kubectl-apply/variables.tf#L165). You can find the list of supported kueue versions [here](https://github.com/GoogleCloudPlatform/cluster-toolkit/blob/main/modules/management/kubectl-apply/variables.tf#L24). See [Upgrading and Rolling Back Kueue 0.21.0](#upgrading-and-rolling-back-kueue-0210) before upgrading existing clusters.

```yaml
  - id: workload_component_install
    source: modules/management/kubectl-apply
    use: [gke_cluster]
    settings:
      kueue:
        install: true
        version: 0.21.0
        config_path: $(ghpc_stage("manifests/user-provided-kueue-config.yaml.tftpl"))
        config_template_vars: {name: "dev-config", public: "false"}
      jobset:
        install: true
```

You can also install [k8s-aibom](https://github.com/GoogleCloudPlatform/k8s-aibom) by setting the `k8s_aibom` input variable. It records an AI bill of materials (a CycloneDX document per inference or training workload: models, runtime, images, signatures) for namespaces that carry the `aibom.k8saibom.dev/enabled=true` label. The module installs the controller only; opt namespaces in afterwards with `kubectl label namespace <name> aibom.k8saibom.dev/enabled=true`, and read the inventory with `kubectl get aibom -A`. The controller is unprivileged and reads the Kubernetes API only. You can pick a specific chart release with the `version` field under `k8s_aibom` (the default tracks the current k8s-aibom release; the chart pins its controller image by digest).

```yaml
  - id: workload_component_install
    source: modules/management/kubectl-apply
    use: [gke_cluster]
    settings:
      k8s_aibom:
        install: true
```

You can also install the `gib` plugin by setting the `gib` input variable.
The `path` field accepts a template file. You will need to provide variables for the template using `template_vars` field and can also specify a particular gib version that you would like to use using the `version` flag. You can find the list of supported machine types for the `gib` plugin [here](https://docs.cloud.google.com/ai-hypercomputer/docs/nccl/overview).

```yaml
  - id: workload_component_install
    source: modules/management/kubectl-apply
    use: [gke_cluster]
    settings:
      gib:
        install: true
        path: $(ghpc_stage("manifests/daemonset-gib.yaml.tftpl"))
        template_vars:
          version: v1.1.0
          accelerator_count: 2
```

You can install the `asapd-lite` daemonset for **A4X-Max Bare Metal** ([gke-a4x-max-bm](https://github.com/GoogleCloudPlatform/cluster-toolkit/tree/main/examples/gke-a4x-max-bm)) by setting the `asapd_lite` input variable and providing the path to the installer manifest using the `config_path` field.

```yaml
  - id: workload_component_install
    source: modules/management/kubectl-apply
    use: [gke_cluster]
    settings:
      asapd_lite:
        install: true
        config_path: $(ghpc_stage("manifests/asapd-lite-installer.yaml"))
```

You can create the GKE Multi-Tier Checkpointing (MTC) `CheckpointConfiguration` resource by setting the `checkpoint_configuration` input variable; the module manages one such resource per cluster. The cluster needs `enable_multi_tier_checkpointing: true` and `enable_gcsfuse_csi: true`, and the bucket must have hierarchical namespace enabled and grant `$(gke_cluster.mtc_service_account_member)` object access; see [Multi-Tier Checkpointing](../../../docs/gke-advanced-features.md#4-multi-tier-checkpointing-mtc--highscalecheckpointing). Set `cloud_storage_bucket_name` to the bucket name without the `gs://` prefix. Set `tolerations` (and optionally `node_selector`) so the MTC driver runs on tainted TPU or GPU nodes, and `gcs_fuse_mount_options` to pass Cloud Storage FUSE mount options (`gcsFuseMountOptions`).

```yaml
  - id: workload_component_install
    source: modules/management/kubectl-apply
    use: [gke_cluster]
    settings:
      checkpoint_configuration:
        cloud_storage_bucket_name: $(checkpoint_bucket.gcs_bucket_name)
        in_memory_volume_size: "50Gi"
        tolerations:
        - key: google.com/tpu
          operator: Exists
          effect: NoSchedule
```

> **_NOTE:_**
>
> The `project_id` and `region` settings would be inferred from the deployment variables of the same name, but they are included here for clarity.
>
> Terraform may apply resources in parallel, leading to potential dependency issues. If a resource's dependencies aren't ready, it will be applied again up to 15 times.

## Callouts

### Helm-based Manifest Application

#### 1. Large Manifests and CRDs
Helm stores the entire release state (including the generated manifests) as a standard Kubernetes Secret in the release namespace. Before storing the state, Helm runs the YAML through [GZIP compression and base64 encoding](https://helm.sh/docs/topics/kubernetes_apis/#:~:text=The%20manifest%20is,of%20the%20release.). This effectively raises the limit to ~1MB or more, allowing for the deployment of very large manifests and complex CRDs without requiring Server-Side Apply (SSA). This behaviour is guaranteed because the [Terraform Helm Provider](https://github.com/hashicorp/terraform-provider-helm) directly imports the official [Helm Go SDK](https://github.com/helm/helm/tree/main/pkg/action).

#### 2. Helm-Release Suffixes
To make releases more identifiable, the module generates deterministic Helm release names based on the following precedence hierarchy:
* If you provide a `name` field in the `apply_manifests` list object, it will be used directly. Explicit names must be unique across the list.
* If applying from a local file or URL, it extracts the file basename and removes common extensions like `.yaml`, `.yml`, and `.tftpl` (including combined extensions like `.yaml.tftpl`).
* For raw content without a source or name, it falls back to using the module ID and a short hash: `${module_id}-raw-${hash}`.The result is truncated to 30 characters, and a short 7-character hash of the manifest configuration is appended to ensure uniqueness. This ensures the total length does not exceed Helm's 53-character limit.

#### 3. Re-deployment Conflicts
If a deployment fails, the `atomic = true` setting ensures that Helm automatically rolls back the release, preventing the cluster from being left in a "half-applied" state. If you encounter persistent conflicts during re-deployment due to immutable fields, you may need to manually delete the resource or the Helm release before re-applying.

### Migrating Helm release names from versions prior to v1.105.0

In Cluster Toolkit `v1.105.0`, caller modules (`gke-cluster`, `pre-existing-gke-cluster`, `gke-storage`, `gke-node-pool`, and `community/modules/compute/gke-nodeset`) and example blueprints switched from path- or content-hashed fallback Helm release names (such as `manifest-gke-network-paramset-<hash>-<idx>` or `manifest-kubectl-apply-raw-<hash>-<idx>`) to explicit, deterministic names (such as `manifest-netparam-<network_name>`, `manifest-netobj-<network_name>`, `manifest-inference-gateway`, `manifest-sc-<storage_type>`, `manifest-ns-<namespace>`, `manifest-pvc-<prefix>-<idx>`, `manifest-gpudir-<pool>-nic<idx>`, `manifest-dranet-<pool>`, and `manifest-nodeset-<nodeset_name>`).

Because `kubectl-apply` keys its `for_each` map by release name and `helm_release.name` is immutable (`ForceNew: true`), Terraform `moved` and `import` blocks cannot rename these releases in-place. Upgrading an existing pre-`v1.105.0` deployment without migrating first plans an unsequenced destroy and create, which causes either:

* **Helm ownership conflicts** (if create runs first),
* **GKE Warden admission webhook failures** rejecting deletion of referenced `GKENetworkParamSet` resources on multi-network clusters (if destroy runs first), or
* **Critical data loss on `gke-storage` deployments**, where destroying a legacy `manifest-kubectl-apply-raw-<hash>-<idx>` release managing a Namespace or PVC (replaced in `v1.105.0+` by `manifest-ns-*` and `manifest-pvc-*`) deletes the Kubernetes Namespace, PVCs, and—when `sc_reclaim_policy` is `Delete`—the underlying persistent volumes.

> **WARNING:** Never run `gcluster deploy` or `terraform apply` on an upgraded pre-`v1.105.0` deployment if `terraform plan` shows any `helm_release` scheduled for destruction—especially for `gke-storage` (legacy `manifest-kubectl-apply-raw-*` releases managing namespaces or PVCs), namespaces, or CRDs.

#### Step-by-step in-place migration procedure

**Prerequisites:** Ensure you have `terraform` (`>= 1.12.2`), `helm`, `jq`, and `kubectl` configured with permissions to read and delete Helm release `Secret` objects (typically in the `default` namespace) and to label and annotate the target Kubernetes resources.

This procedure applies to all affected modules and manifests—`gke-cluster` (`manifest-netparam-*`, `manifest-netobj-*`, and `manifest-inference-gateway` when `enable_inference_gateway: true`), `pre-existing-gke-cluster` (`manifest-netparam-*`, `manifest-netobj-*`), `gke-storage` (`manifest-sc-*`, `manifest-ns-*`, `manifest-pvc-*`), `gke-node-pool` (`manifest-gpudir-*`, `manifest-dranet-*`), `community/modules/compute/gke-nodeset` (`manifest-nodeset-*`), and renamed blueprint-level manifests (such as `nccl-config`, `nvidia-dra-driver`, `mpi-operator`, `slurm-namespace`, or CRD manifests):

1. **Regenerate and initialize the deployment directory** with the upgraded `gcluster` binary:

   ```shell
   ./gcluster create <blueprint.yaml> -d <deployment.yaml> -w
   terraform -chdir=<deployment>/primary init
   ```

2. **Identify legacy releases and target deterministic names** before making any changes:

   ```shell
   cd <deployment>/primary
   terraform state list | grep 'module\.kubectl_apply_manifests'
   terraform plan
   ```

   From the `terraform plan` output, record each legacy `helm_release` address scheduled for destruction alongside its corresponding new deterministic release `name` scheduled for creation. Then inspect each legacy release's current Helm `name`, `namespace` (`<release_namespace>`, which is `default` for built-in callers even when the managed objects live in another `<resource_namespace>`, such as `gke-storage`), and full rendered manifest (to catch multi-object releases and every object's namespace):

   ```shell
   terraform state show '<legacy_release_address>' | grep -E '^[[:space:]]*(name|namespace)[[:space:]]*='
   helm -n <release_namespace> get manifest <legacy_release_name>
   # Example for cluster-scoped GKE multi-networking CRDs (for namespaced objects like PVCs or DaemonSets, add -A or -n <resource_namespace>):
   kubectl get gkenetworkparamset,network \
     -o custom-columns=KIND:.kind,NAME:.metadata.name,HELM_RELEASE:.metadata.annotations."meta\.helm\.sh/release-name",NAMESPACE:.metadata.annotations."meta\.helm\.sh/release-namespace"
   ```

   *Note: For `gke-cluster` and `pre-existing-gke-cluster` network names longer than 35 characters (`netparam`) or 37 characters (`netobj`), `v1.105.0+` truncates the name and appends a 5-character SHA-1 hash (`manifest-netparam-<first-29-chars>-<sha1[0:5]>` or `manifest-netobj-<first-31-chars>-<sha1[0:5]>`). Always take the exact target name directly from `terraform plan`.*

3. **Back up Terraform state and legacy Helm release secrets** to a private directory (`umask 077`) outside `<deployment>/` so neither `gcluster create -w` nor recreating `<deployment>/` can overwrite them:

   ```shell
   umask 077
   TIMESTAMP=$(date +%s)
   BACKUP_DIR="${HOME}/ctk-helm-migration-backup-${TIMESTAMP}"
   mkdir -p "$BACKUP_DIR"

   terraform state pull > "${BACKUP_DIR}/terraform_state_backup.json"
   test -s "${BACKUP_DIR}/terraform_state_backup.json"

   # Repeat with a separate file for each legacy release being migrated:
   RELEASE_NS="<release_namespace>"
   LEGACY_RELEASE="<legacy_release_name>"
   kubectl -n "$RELEASE_NS" get secret -l "owner=helm,name=${LEGACY_RELEASE}" -o json \
     | jq -e '.items | length > 0' >/dev/null
   kubectl -n "$RELEASE_NS" get secret -l "owner=helm,name=${LEGACY_RELEASE}" -o yaml \
     > "${BACKUP_DIR}/helm_secret_${RELEASE_NS}_${LEGACY_RELEASE}.yaml"
   ```

   Note that `kubectl get secret ... -o yaml` writes a non-empty `kind: List` (`items: []`) even when zero secrets match, so always keep the `jq -e '.items | length > 0'` check to verify each release secret was actually captured.

4. **Decouple each legacy release from Terraform state** so Terraform does not schedule a destroy operation:

   ```shell
   terraform state rm '<legacy_release_address>'
   ```

5. **Update live Kubernetes labels and annotations** on every object in each migrated release so Helm 3 adopts each existing resource in-place without recreating it (include `-n <resource_namespace>` for namespaced resources such as `PersistentVolumeClaim`, `ConfigMap`, or `DaemonSet`; omit `-n` for cluster-scoped resources such as `GKENetworkParamSet`, `Network`, `StorageClass`, or `Namespace`):

   ```shell
   kubectl label <kind> <name> app.kubernetes.io/managed-by=Helm --overwrite
   kubectl annotate <kind> <name> \
     meta.helm.sh/release-name=<new_release_name> \
     meta.helm.sh/release-namespace=<release_namespace> \
     --overwrite
   ```

6. **Verify that `terraform plan` reports zero `helm_release` deletions** before deploying:

   ```shell
   terraform plan -out=tfplan
   terraform show -json tfplan | jq -r '(.resource_changes // [])[] | select(.change.actions | index("delete")) | .address'
   ```

   Confirm that no `helm_release` resources appear in the deletion output and that only the expected deterministic releases are planned for creation.

7. **Apply the saved plan and clean up legacy Helm secrets**:

   Apply the exact plan verified in Step 6, remove the temporary plan file, confirm zero drift with `terraform plan`, and delete only the legacy Helm release secrets:

   ```shell
   terraform apply tfplan
   rm -f tfplan
   kubectl -n <release_namespace> delete secret -l owner=helm,name=<legacy_release_name>
   ```

   > **WARNING:** Never run `helm uninstall` during migration or cleanup—`helm uninstall` deletes the live Kubernetes objects.
   >
   > * **`wait_for_rollout = true` (`atomic = true`, default):** If a revision-1 `helm install --atomic` fails or times out after adopting existing objects, Helm runs `helm uninstall` and deletes the adopted resources unless they carry `helm.sh/resource-policy: keep` or are blocked by an admission webhook (such as GKE Warden).
   > * **`wait_for_rollout = false` (`atomic = false`, used by `gke-storage`):** If an apply fails, Terraform marks the `helm_release` tainted and a blind retry will attempt to destroy and recreate it (deleting adopted PVCs). Do **not** recover with `terraform untaint` (which fails on subsequent Helm upgrades with `has no deployed releases`); instead, resolve the root cause, delete the failed `<new_release_name>` `Secret` (`kubectl -n <release_namespace> delete secret -l owner=helm,name=<new_release_name>`), remove the tainted resource with `terraform state rm`, and re-apply (or follow the rollback procedure below).

#### Rollback procedure

Because legacy Helm release secrets remain intact until after `terraform apply tfplan` succeeds, you can roll back safely if `terraform plan` shows unexpected deletions or an apply fails midway:

1. If an apply failed partway through, delete any newly created partial secrets with `kubectl -n <release_namespace> delete secret -l owner=helm,name=<new_release_name>` (never run `helm uninstall`).
2. Restore the prior Terraform configuration (from `<deployment>/primary`, restore both `_modules` and `primary` from `../.ghpc/previous_deployment_groups/` before running `terraform init`, or re-run `gcluster create -w` from the repo root with the previous Cluster Toolkit binary).
3. Restore the backed-up state: `terraform state push -force "${BACKUP_DIR}/terraform_state_backup.json"`.
4. Re-annotate the live Kubernetes objects back to their original `meta.helm.sh/release-name` and `meta.helm.sh/release-namespace`.

### Upgrading and Rolling Back Kueue `0.21.0`

* **Migrating `v1beta1` manifests & upgrading from `< 0.21.0`:** Kueue `0.21.0` skips `0.20.x` (see the upstream Kueue [v0.20.0](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.0) and [v0.21.0](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.21.0) release notes for skipped-version changes) and removes `kueue.x-k8s.io/v1beta1` CRDs. On any `>= 0.21.0` deployment, migrate custom Kueue manifests to `kueue.x-k8s.io/v1beta2` and replace removed `v1beta1` fields (`ClusterQueue` `spec.admissionChecks` → `spec.admissionChecksStrategy.admissionChecks`, `ClusterQueue` `spec.cohort` → `spec.cohortName`, and `Cohort` `spec.parent` → `spec.parentName`, which Helm otherwise drops silently and `kueue_validations` rejects at plan time). Because `module.install_kueue` upgrades Kueue before `module.configure_kueue` updates the `kueue-config` Helm release, existing `< 0.21.0` clusters using either `v1beta1` manifests in `kueue.config_path` or `enable_dynamic_slicing_for_tpus: true` (whose prior stored `kueue-config` release contained `v1beta1` `Topology`/`AdmissionCheck` resources and skips the `config_path` precondition check) must perform a two-step upgrade: first deploy the migrated `v1beta2` manifests with `kueue.version = "0.19.6"` pinned so the stored `kueue-config` Helm release is rewritten as `v1beta2`; then bump `kueue.version` to `0.21.0`. Note that the plan-time `v1beta1` and removed-field checks in `kueue_validations` only scan `kueue.config_path` (not `apply_manifests` or external GitOps pipelines), so migrate any `v1beta1` Kueue manifests managed outside `kueue.config_path` before upgrading.
* **Clusters originally created on `<= 0.15.x`:** Upgrade to `0.16.0`–`0.19.6` first before running Kueue's [`hack/migrate-to-v1beta2.sh`](https://github.com/kubernetes-sigs/kueue/blob/v0.21.0/hack/migrate-to-v1beta2.sh) and removing `v1beta1` from each Kueue CRD's `status.storedVersions`, then upgrade to `0.21.0`.
* **DRA `DeviceClass` handling on `>= 0.21.0`:** Kueue `0.21.0` re-enables `KueueDRAIntegration` with only `mrdma.google.com`, `irdma.google.com`, `netdev.google.com`, and `compute-domain-default-channel.nvidia.com` excluded by default. Workloads claiming any other `DeviceClass` (such as a custom `dranet_device_class_name` or NVIDIA DRA GPU driver classes) must list it in `resources.excludeDeviceClassNames` or `resources.deviceClassMappings` via `kueue.helm_values_path`. Note that overriding `resources.excludeDeviceClassNames` replaces (rather than appends to) those 4 defaults, so include any defaults your cluster still needs.
* **Rolling back `0.21.0` to `<= 0.19.6`:** Delete `apiservice v1beta2.visibility.kueue.x-k8s.io` (`kubectl delete apiservice v1beta2.visibility.kueue.x-k8s.io`) before downgrading because `0.21.0` removed `insecureSkipTLSVerify: true`, and remove any `0.20+` / `0.21.0`-only feature gates or manager configuration settings (such as `resources.excludeDeviceClassNames` or `KueueDRAExcludeDeviceClasses`) from `kueue.helm_values_path`.

### Applying Manifests from URLs: Considerations & Callouts

While this module supports applying manifests directly from remote `http://` or `https://` URLs, this method introduces complexities not present when using local files. For production environments, we recommend sourcing manifests from local paths or a version-controlled Git repository. Moreover, this method will be deprecated soon. Hence we recommend to use other methods to source manifests.

If you choose to use the URL method, be aware of the following potential issues and their solutions.

#### **1. Apply Order and Race Conditions**

The module applies manifests from the `apply_manifests` list in parallel. This can create a **race condition** if one manifest depends on another. The most common example is applying a manifest with custom resources (like a `ClusterQueue`) at the same time as the manifest that defines it (the `CustomResourceDefinition` or CRD).

There is **no guarantee** that the CRD will be applied before the resource that uses it. This can lead to non-deterministic deployment failures with errors like:

`Error: resource [kueue.x-k8s.io/v1beta2/ClusterQueue] isn't valid for cluster`

##### **Recommended Workaround: Two-Stage Apply**

To ensure a reliable deployment, you must manually enforce the correct order of operations.

1. **Initial Deployment:** In your blueprint, include **only** the manifest(s) containing the `CustomResourceDefinition` (CRD) resources in the `apply_manifests` list.

    *Example `settings` for the first run:*

    ```yaml
    settings:
      apply_manifests:
      # This manifest contains the CRDs for Kueue
      - name: kueue-crds
        source: "https://raw.githubusercontent.com/GoogleCloudPlatform/cluster-toolkit/refs/heads/develop/modules/management/kubectl-apply/manifests/kueue-v0.11.4.yaml"
    ```

2. **Run the deployment** (`gcluster deploy` or `terraform apply`).

3. **Second Deployment:** Once the first apply is successful, **add** the manifests containing your custom resources (like `ClusterQueue`, `LocalQueue`) to the list.

    *Example `settings` for the second run:*

    ```yaml
    settings:
      apply_manifests:
      # The CRD manifest is still present
      - name: kueue-crds
        source: "https://raw.githubusercontent.com/GoogleCloudPlatform/cluster-toolkit/refs/heads/develop/modules/management/kubectl-apply/manifests/kueue-v0.11.4.yaml"

      # Now, add your configuration manifest
      - name: kueue-config
        source: "https://gist.githubusercontent.com/YourUser/..." # Your configuration URL
    ```

4. **Run the deployment command again.** Since the CRDs are now guaranteed to exist in the cluster, this second apply will succeed reliably.

#### **2. Terraform Template Files (`.tftpl`)**

* **Limitation:** This module **cannot** render a template file (`.tftpl`) when sourced from a remote URL.
* **Workaround:** You must render the template into a pure YAML file locally, host that rendered file at a URL, and provide the URL of the rendered file in your blueprint.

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
| <a name="requirement_google"></a> [google](#requirement\_google) | >= 7.2 |
| <a name="requirement_helm"></a> [helm](#requirement\_helm) | ~> 2.17 |
| <a name="requirement_http"></a> [http](#requirement\_http) | ~> 3.0 |
| <a name="requirement_kubernetes"></a> [kubernetes](#requirement\_kubernetes) | >= 2.10.0 |
| <a name="requirement_time"></a> [time](#requirement\_time) | ~> 0.13 |

## Providers

| Name | Version |
| ---- | ------- |
| <a name="provider_google"></a> [google](#provider\_google) | >= 7.2 |
| <a name="provider_http"></a> [http](#provider\_http) | ~> 3.0 |
| <a name="provider_kubernetes"></a> [kubernetes](#provider\_kubernetes) | >= 2.10.0 |
| <a name="provider_terraform"></a> [terraform](#provider\_terraform) | n/a |
| <a name="provider_time"></a> [time](#provider\_time) | ~> 0.13 |

## Modules

| Name | Source | Version |
| ---- | ------ | ------- |
| <a name="module_configure_kueue"></a> [configure\_kueue](#module\_configure\_kueue) | ./helm_install | n/a |
| <a name="module_install_asapd_lite"></a> [install\_asapd\_lite](#module\_install\_asapd\_lite) | ./helm_install | n/a |
| <a name="module_install_cert_manager"></a> [install\_cert\_manager](#module\_install\_cert\_manager) | ./helm_install | n/a |
| <a name="module_install_checkpoint_configuration"></a> [install\_checkpoint\_configuration](#module\_install\_checkpoint\_configuration) | ./helm_install | n/a |
| <a name="module_install_gib"></a> [install\_gib](#module\_install\_gib) | ./helm_install | n/a |
| <a name="module_install_gpu_operator"></a> [install\_gpu\_operator](#module\_install\_gpu\_operator) | ./helm_install | n/a |
| <a name="module_install_jobset"></a> [install\_jobset](#module\_install\_jobset) | ./helm_install | n/a |
| <a name="module_install_k8s_aibom"></a> [install\_k8s\_aibom](#module\_install\_k8s\_aibom) | ./helm_install | n/a |
| <a name="module_install_k8s_aibom_crds"></a> [install\_k8s\_aibom\_crds](#module\_install\_k8s\_aibom\_crds) | ./helm_install | n/a |
| <a name="module_install_kueue"></a> [install\_kueue](#module\_install\_kueue) | ./helm_install | n/a |
| <a name="module_install_nvidia_dra_driver"></a> [install\_nvidia\_dra\_driver](#module\_install\_nvidia\_dra\_driver) | ./helm_install | n/a |
| <a name="module_install_slice_controller"></a> [install\_slice\_controller](#module\_install\_slice\_controller) | ./helm_install | n/a |
| <a name="module_kubectl_apply_manifests"></a> [kubectl\_apply\_manifests](#module\_kubectl\_apply\_manifests) | ./helm_install | n/a |
| <a name="module_kueue_dra_exclude_device_classes_check"></a> [kueue\_dra\_exclude\_device\_classes\_check](#module\_kueue\_dra\_exclude\_device\_classes\_check) | ../../internal/semver_compare | n/a |
| <a name="module_kueue_dra_version_check"></a> [kueue\_dra\_version\_check](#module\_kueue\_dra\_version\_check) | ../../internal/semver_compare | n/a |
| <a name="module_kueue_pods_ready_default_on_check"></a> [kueue\_pods\_ready\_default\_on\_check](#module\_kueue\_pods\_ready\_default\_on\_check) | ../../internal/semver_compare | n/a |

## Resources

| Name | Type |
| ---- | ---- |
| [kubernetes_annotations.sa_patch](https://registry.terraform.io/providers/hashicorp/kubernetes/latest/docs/resources/annotations) | resource |
| [terraform_data.gib_validations](https://registry.terraform.io/providers/hashicorp/terraform/latest/docs/resources/data) | resource |
| [terraform_data.initial_gib_version](https://registry.terraform.io/providers/hashicorp/terraform/latest/docs/resources/data) | resource |
| [terraform_data.jobset_validations](https://registry.terraform.io/providers/hashicorp/terraform/latest/docs/resources/data) | resource |
| [terraform_data.kueue_validations](https://registry.terraform.io/providers/hashicorp/terraform/latest/docs/resources/data) | resource |
| [time_sleep.wait_for_webhook](https://registry.terraform.io/providers/hashicorp/time/latest/docs/resources/sleep) | resource |
| [google_client_config.default](https://registry.terraform.io/providers/hashicorp/google/latest/docs/data-sources/client_config) | data source |
| [google_container_cluster.gke_cluster](https://registry.terraform.io/providers/hashicorp/google/latest/docs/data-sources/container_cluster) | data source |
| [http_http.manifest_from_url](https://registry.terraform.io/providers/hashicorp/http/latest/docs/data-sources/http) | data source |

## Inputs

| Name | Description | Type | Default | Required |
| ---- | ----------- | ---- | ------- | :------: |
| <a name="input_access_token"></a> [access\_token](#input\_access\_token) | The access token for Kubernetes/Helm providers. | `string` | `null` | no |
| <a name="input_apply_manifests"></a> [apply\_manifests](#input\_apply\_manifests) | A list of manifests to apply to the GKE cluster using helm\_install. For more details on the underlying deployment mechanism, see the [helm\_install module](helm\_install/README.md). The `enable` input acts as a FF to apply a manifest or not. By default it is always set to `true`. | <pre>list(object({<br/>    name             = optional(string, null)<br/>    enable           = optional(bool, true)<br/>    content          = optional(string, null)<br/>    source           = optional(string, null)<br/>    template_vars    = optional(map(any), null)<br/>    wait_for_rollout = optional(bool, true)<br/>    namespace        = optional(string, null)<br/>  }))</pre> | `[]` | no |
| <a name="input_asapd_lite"></a> [asapd\_lite](#input\_asapd\_lite) | Install the asapd-lite daemonset for A4X-Max Bare Metal. | <pre>object({<br/>    install              = optional(bool, false)<br/>    config_path          = optional(string, null)<br/>    config_template_vars = optional(map(any), {})<br/>  })</pre> | `{}` | no |
| <a name="input_cert_manager"></a> [cert\_manager](#input\_cert\_manager) | Install [cert-manager](https://cert-manager.io/docs/) which manages TLS certificates for Kubernetes. | <pre>object({<br/>    install = optional(bool, false)<br/>    version = optional(string, "v1.17.2")<br/>  })</pre> | `{}` | no |
| <a name="input_checkpoint_configuration"></a> [checkpoint\_configuration](#input\_checkpoint\_configuration) | Install and configure GKE Multi-Tier Checkpointing (MTC) CheckpointConfiguration Custom Resource. | <pre>object({<br/>    name                      = optional(string, "default")<br/>    cloud_storage_bucket_name = string<br/>    in_memory_volume_size     = optional(string, null)<br/>    node_selector             = optional(map(string), null)<br/>    tolerations = optional(list(object({<br/>      key      = optional(string, null)<br/>      operator = optional(string, null)<br/>      value    = optional(string, null)<br/>      effect   = optional(string, null)<br/>    })), null)<br/>    gcs_fuse_mount_options = optional(list(string), null)<br/>  })</pre> | `null` | no |
| <a name="input_cluster_ca_certificate"></a> [cluster\_ca\_certificate](#input\_cluster\_ca\_certificate) | The base64 encoded CA certificate of the GKE cluster. Must be base64 encoded; the module internally decodes this value using base64decode(...) before passing it to the providers. | `string` | `null` | no |
| <a name="input_cluster_endpoint"></a> [cluster\_endpoint](#input\_cluster\_endpoint) | The endpoint of the GKE cluster. | `string` | `null` | no |
| <a name="input_cluster_id"></a> [cluster\_id](#input\_cluster\_id) | An identifier for the gke cluster resource with format projects/<project\_id>/locations/<region>/clusters/<name>. | `string` | n/a | yes |
| <a name="input_enable_multi_tier_checkpointing"></a> [enable\_multi\_tier\_checkpointing](#input\_enable\_multi\_tier\_checkpointing) | Enable High Scale Checkpointing (Multi-Tier Checkpointing). This is automatically wired from gke-cluster module if used. | `bool` | `true` | no |
| <a name="input_enable_pathways_for_tpus"></a> [enable\_pathways\_for\_tpus](#input\_enable\_pathways\_for\_tpus) | Enable Pathways for TPUs. This is automatically wired from gke-cluster module if used. | `bool` | `false` | no |
| <a name="input_gib"></a> [gib](#input\_gib) | Install the NCCL gIB plugin | <pre>object({<br/>    install = bool<br/>    path    = string<br/>    template_vars = object({<br/>      image   = optional(string, "us-docker.pkg.dev/gce-ai-infra/gpudirect-gib/nccl-plugin-gib")<br/>      version = string<br/>      node_affinity = optional(any, {<br/>        requiredDuringSchedulingIgnoredDuringExecution = {<br/>          nodeSelectorTerms = [{<br/>            matchExpressions = [{<br/>              key      = "cloud.google.com/gke-gpu",<br/>              operator = "In",<br/>              values   = ["true"]<br/>            }]<br/>          }]<br/>        }<br/>      })<br/>      accelerator_count = number<br/>      max_unavailable   = optional(string, "50%")<br/>    })<br/>  })</pre> | <pre>{<br/>  "install": false,<br/>  "path": "",<br/>  "template_vars": {<br/>    "accelerator_count": 0,<br/>    "version": ""<br/>  }<br/>}</pre> | no |
| <a name="input_gke_cluster_exists"></a> [gke\_cluster\_exists](#input\_gke\_cluster\_exists) | A static flag that signals to downstream modules that a cluster has been created. | `bool` | `false` | no |
| <a name="input_gpu_operator"></a> [gpu\_operator](#input\_gpu\_operator) | Install [GPU Operator](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/getting-started.html) which uses the [Kubernetes operator](https://kubernetes.io/docs/concepts/extend-kubernetes/operator/) to automate the management of all NVIDIA software components needed to provision GPU. | <pre>object({<br/>    install = optional(bool, false)<br/>    version = optional(string, "v25.3.0")<br/>  })</pre> | `{}` | no |
| <a name="input_jobset"></a> [jobset](#input\_jobset) | Install [Jobset](https://github.com/kubernetes-sigs/jobset) which manages a group of K8s [jobs](https://kubernetes.io/docs/concepts/workloads/controllers/job/) as a unit. | <pre>object({<br/>    install           = optional(bool, false)<br/>    version           = optional(string, "0.12.0")<br/>    controller_cpu    = optional(string, null)<br/>    controller_memory = optional(string, null)<br/>  })</pre> | `{}` | no |
| <a name="input_k8s_aibom"></a> [k8s\_aibom](#input\_k8s\_aibom) | Install [k8s-aibom](https://github.com/GoogleCloudPlatform/k8s-aibom), which records an AI bill of materials (CycloneDX) for inference and training workloads in namespaces labeled `aibom.k8saibom.dev/enabled=true`. Unprivileged; reads the Kubernetes API only. | <pre>object({<br/>    install           = optional(bool, false)<br/>    version           = optional(string, "1.6.2")<br/>    controller_cpu    = optional(string, null)<br/>    controller_memory = optional(string, null)<br/>  })</pre> | `{}` | no |
| <a name="input_kueue"></a> [kueue](#input\_kueue) | Install and configure [Kueue](https://kueue.sigs.k8s.io/docs/overview/) workload scheduler. Custom Helm chart values (such as managerConfig.controllerManagerConfigYaml and controllerManager.featureGates) can be provided with helm\_values\_path (and helm\_values\_template\_vars for template files). A post-install configuration yaml/template file (for example ClusterQueue, LocalQueue, and ResourceFlavor manifests) can be provided with config\_path (and config\_template\_vars). | <pre>object({<br/>    # ATTENTION: If you update the KUEUE's default version below, please also review the<br/>    # DefaultKueueVersion constant in pkg/orchestrator/k8s/kueue.go (note the 'v' prefix there)<br/>    # and keep kueue/kueue-manager-config.yaml in sync with the chart's default manager configuration<br/>    # (templates/manager/_config.tpl in Kueue >= 0.21.0).<br/>    # Existing 0.19.6 clusters must migrate kueue.x-k8s.io/v1beta1 resources to v1beta2 before<br/>    # upgrading to 0.21.0 (which skips 0.20.x and removes v1beta1 CRDs).<br/>    version                         = optional(string, "0.21.0")<br/>    install                         = optional(bool, false)<br/>    config_path                     = optional(string, null)<br/>    config_template_vars            = optional(map(any), null)<br/>    helm_values_path                = optional(string, null)<br/>    helm_values_template_vars       = optional(any, null)<br/>    enable_pathways_for_tpus        = optional(bool, false)<br/>    enable_dynamic_slicing_for_tpus = optional(bool, false)<br/>    accelerator_topology_mode       = optional(string, null)<br/>    machine_type                    = optional(string, null)<br/>    controller_cpu                  = optional(string, null)<br/>    controller_memory               = optional(string, null)<br/>    controller_replicas             = optional(number, null)<br/>    slice_controller_cpu_request    = optional(string, "8000m")<br/>    slice_controller_memory_request = optional(string, "16Gi")<br/>    slice_controller_cpu_limit      = optional(string, "12000m")<br/>    slice_controller_memory_limit   = optional(string, "32Gi")<br/>    # Optional Kueue waitForPodsReady settings. On Kueue >= 0.19.0 with Pathways<br/>    # enabled, defaults to timeout = "30m" and recovery_timeout = "0s".<br/>    wait_for_pods_ready = optional(object({<br/>      timeout          = optional(string)<br/>      recovery_timeout = optional(string)<br/>      block_admission  = optional(bool)<br/>    }), null)<br/>  })</pre> | `{}` | no |
| <a name="input_module_id"></a> [module\_id](#input\_module\_id) | The ID of the module as defined in the blueprint. Injected by ghpc. | `string` | `"kubectl-apply"` | no |
| <a name="input_nvidia_dra_driver"></a> [nvidia\_dra\_driver](#input\_nvidia\_dra\_driver) | Installs [Nvidia DRA driver](https://github.com/NVIDIA/k8s-dra-driver-gpu) which supports Dynamic Resource Allocation for NVIDIA GPUs in Kubernetes. Any `tolerations` specified are appended to the default GPU and arm64 tolerations on the `kubeletPlugin` DaemonSet. | <pre>object({<br/>    install          = optional(bool, false)<br/>    version          = optional(string, "v25.3.0")<br/>    accelerator_type = optional(string, "nvidia-gb200")<br/>    tolerations = optional(list(object({<br/>      key      = optional(string, null)<br/>      operator = optional(string, null)<br/>      value    = optional(string, null)<br/>      effect   = optional(string, null)<br/>    })), [])<br/>  })</pre> | `{}` | no |
| <a name="input_project_id"></a> [project\_id](#input\_project\_id) | The project ID that hosts the gke cluster. | `string` | n/a | yes |
| <a name="input_service_account_annotations"></a> [service\_account\_annotations](#input\_service\_account\_annotations) | Optional map of service accounts and workload identity emails to patch natively via HCL. | <pre>map(object({<br/>    namespace                 = string<br/>    gcp_service_account_email = string<br/>  }))</pre> | `{}` | no |
| <a name="input_system_node_pool_id"></a> [system\_node\_pool\_id](#input\_system\_node\_pool\_id) | The ID of the system node pool. Used to ensure the node pool remains active during Kueue uninstallation. | `string` | `null` | no |
| <a name="input_target_architecture"></a> [target\_architecture](#input\_target\_architecture) | The target architecture for the GKE nodes and gIB plugin (e.g., 'x86\_64' or 'arm64'). | `string` | `"x86_64"` | no |

## Outputs

| Name | Description |
| ---- | ----------- |
| <a name="output_k8s_prerequisites_ready"></a> [k8s\_prerequisites\_ready](#output\_k8s\_prerequisites\_ready) | Ensures sequential ordering with other Helm chart modules to avoid race conditions or deployment conflicts. |
<!-- END OF PRE-COMMIT-TERRAFORM DOCS HOOK -->
