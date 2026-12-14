# GKE TPU v5e Blueprint

This example shows how a TPU cluster with v5e machines can be created. The example also includes a consolidated `tpu-kueue-jax-sample.yaml` that creates a Kueue-managed Kubernetes job to run JAX and print the active TPU device count.

Key parameters when working with TPUs:

* `num_slices`: Number of TPU slices required. A slice is a collection of chips all located inside the same TPU Pod connected by high-speed inter-chip interconnects (ICI).
* `tpu_topology`: The TPU topology desired. Topology is the number and physical arrangement of the TPU chips in a TPU slice.

## Before you begin

Before you start, make sure you have performed the following tasks:

* Enable the required Google Cloud APIs (`compute.googleapis.com`, `container.googleapis.com`, `iam.googleapis.com`, `storage.googleapis.com`):

  ```sh
  gcloud services enable \
    compute.googleapis.com \
    container.googleapis.com \
    iam.googleapis.com \
    storage.googleapis.com \
    --project=<PROJECT_ID>
  ```

  In supported regions, the Google Cloud ML Diagnostics daemon is enabled by default; see [Google Cloud ML Diagnostics daemon](#google-cloud-ml-diagnostics-daemon) for the additional required APIs, Observability Analytics setup, or opt-out instructions.

* If you want to use the Google Cloud CLI for this task, [install](https://cloud.google.com/sdk/docs/install) and then [initialize](https://cloud.google.com/sdk/docs/initializing) the gcloud CLI.
* Ensure that you have enough quota for TPUs (`tpu-v5-lite-podslice` quota in your region).
* Ensure that you have the following roles enabled on your deployment identity:
  * `roles/editor`
  * `roles/container.clusterAdmin`
  * `roles/iam.serviceAccountAdmin`

## Create a cluster using Cluster Toolkit

This section guides you through the cluster creation process, ensuring that your project follows best practices.

> **NOTE:** If you would like to create more than one cluster in a project, make sure you update the deployment name.

1. [Launch Cloud Shell](https://cloud.google.com/shell/docs/launching-cloud-shell). You can use a different environment; however, we recommend Cloud Shell because the dependencies are already pre-installed for Cluster Toolkit. If you don't want to use Cloud Shell, follow the instructions to [install dependencies](https://cloud.google.com/cluster-toolkit/docs/setup/install-dependencies) to prepare a different environment.

1. Install or build the Cluster Toolkit: Either download the pre-built `gcluster` bundle per the [Install the Cluster Toolkit](https://docs.cloud.google.com/cluster-toolkit/docs/setup/configure-environment#install) guide, or from the root of the [`cluster-toolkit`](https://github.com/GoogleCloudPlatform/cluster-toolkit) repository build `./gcluster`:

      ```sh
      test -x ./gcluster || make
      ./gcluster --version
      ```

1. Create a Cloud Storage bucket to store the state of the Terraform deployment:

    ```sh
    gcloud storage buckets create gs://BUCKET_NAME \
    --default-storage-class=STANDARD \
    --location=COMPUTE_REGION \
    --uniform-bucket-level-access \
    --public-access-prevention
    gcloud storage buckets update gs://BUCKET_NAME --versioning
    ```

   Replace the following variables:
   * `BUCKET_NAME`: the name of the new Cloud Storage bucket.
   * `COMPUTE_REGION`: the compute region where you want to store the state of the Terraform deployment.

1. In the `examples/gke-tpu-v5e/gke-tpu-v5e-deployment.yaml` file, replace the following variables in the `terraform_backend_defaults` and `vars` sections to match the specific values for your deployment:

   * `bucket`: the name of the Cloud Storage bucket you created in the previous step.
   * `project_id`: your Google Cloud project ID.
   * `region`: the compute region for the cluster.
   * `zone`: the compute zone for the TPUs.
   * `num_slices`: the number of TPU slices to create.
   * `compute_machine_type`: the machine type of the TPU (e.g.,`ct5lp-hightpu-1t`, `ct5lp-hightpu-4t`, `ct5lp-hightpu-8t`).
   * `tpu_topology`: the TPU placement topology for the pod slice node pool (e.g., `2x4`).
   * `authorized_cidr`: The IP address range that you want to allow to connect with the cluster. This CIDR block must include the IP address of the machine running Terraform.
   * `reservation`: the name of the Compute Engine reservation of TPU v5e nodes (if any).
   * `user_namespace`: The Kubernetes service account namespace where your TPU workloads will run (defaults to `default`).

    > **Note:** The `static_node_count` is automatically calculated from `compute_machine_type`, `num_slices` and `tpu_topology`. It is derived using the formula: `(total_chips_in_topology / chips_per_machine)`.

   To modify advanced settings, edit `examples/gke-tpu-v5e/gke-tpu-v5e.yaml`.

1. To use on-demand capacity, you can remove the reservation usage by making the following changes.
   1. Remove the `reservation` variable from the `gke-tpu-v5e-deployment.yaml`.
   1. Remove the `reservation_affinity` block from the nodepool module.

1. To utilize spot instances, remove the reservation variable from `gke-tpu-v5e-deployment.yaml` and add `spot: true`. In `gke-tpu-v5e.yaml`, replace the reservation_affinity block under `gke-tpu-v5e-pool` module with `spot: $(vars.spot)`.

1. Generate [Application Default Credentials (ADC)](https://cloud.google.com/docs/authentication/provide-credentials-adc#google-idp) to provide access to Terraform.

1. Deploy the blueprint to provision the GKE infrastructure:

    ```sh
    ./gcluster deploy -d \
      examples/gke-tpu-v5e/gke-tpu-v5e-deployment.yaml \
      examples/gke-tpu-v5e/gke-tpu-v5e.yaml
    ```

## Kueue Scheduling & Running a Sample JAX Job

This blueprint installs and configures [Kueue](https://kueue.sigs.k8s.io/) by default to manage TPU quotas and queue job submissions. The provided `tpu-kueue-jax-sample.yaml` file creates a Kubernetes Job that integrates both Kueue queue routing and JAX TPU device count validation.

**NOTE**:
By default, the toolkit dynamically applies an embedded kueue configuration based on your **Pathways** and **Dynamic Slicing** settings.

* **Custom Configurations:**
  * If you explicitly disable both Pathways and Dynamic Slicing, the toolkit will still install the Kueue engine/controllers, but it leaves them unconfigured(no default queues or resource flavors are created).
  * If you want to override the default embedded configurations, or apply configuration in the scenario above, you can uncomment and set `config_path` in the `kueue` section of the `workload-manager-install` module in the blueprint.
  * For more details on default configurations and variables, see the [`kubectl-apply` documentation](https://github.com/GoogleCloudPlatform/cluster-toolkit/tree/main/modules/management/kubectl-apply#inputs).

* **Quota Allocation:** The blueprint automatically calculates and sets a `google.com/tpu` quota in Kueue's `ClusterQueue`. The node count is derived from your `compute_machine_type` and `tpu_topology`, and the quota is calculated using the formula: `num_slices` × `(total_chips_in_topology / chips_per_machine)` × `chips_per_machine`.

1. **Connect to your cluster:**

    ```sh
    gcloud container clusters get-credentials DEPLOYMENT_NAME --region=REGION --project=PROJECT_ID
    ```

    Replace `DEPLOYMENT_NAME`, `REGION`, and `PROJECT_ID` with your deployment name, region, and project ID.

2. **Update the Node Selector:** Open `examples/gke-tpu-v5e/tpu-kueue-jax-sample.yaml` and verify that the `nodeSelector` values match the TPU accelerator and topology configured in your deployment:

    ```yaml
    nodeSelector:
        cloud.google.com/gke-tpu-accelerator: tpu-v5-lite-podslice
        cloud.google.com/gke-tpu-topology: 2x2
    ```

3. **Submit the Job:** Submit the workload to GKE. The job contains the label `kueue.x-k8s.io/queue-name: user-queue` which automatically routes it through Kueue:

    ```sh
    kubectl apply -f examples/gke-tpu-v5e/tpu-kueue-jax-sample.yaml
    ```

4. **Verify Workload Admission & Status:** Check if Kueue successfully admitted and queued the workload:

    ```sh
    kubectl get workloads
    ```

    Monitor the job and pod execution:

    ```sh
    kubectl get jobs
    ```

5. **Verify JAX Logs:** Print the logs of the pod to confirm JAX successfully detected the TPU devices:

    ```sh
    kubectl logs -l job-name=tpu-kueue-jax-sample -c jax-tpu
    ```

    A successful execution will output:

    ```sh
    Global device count: 4
    ```

    (Depending on your topology, e.g., 4 chips for `2x2`).

## Running Pathways Workloads

This blueprint supports [**Pathways-on-Cloud**](https://github.com/AI-Hypercomputer/pathways-utils/) orchestration, allowing you to run JAX workloads distributed across remote TPU workers coordinated by a CPU-based head node. The sections below guide you through deploying and verifying a sample job that prints the active TPU device count over the coordinated Pathways network.

*NOTE*: Refer to the [GCluster Job Submission Guide](../../docs/gcluster_job_guide.md) for detailed instructions on job submission.

### 1. Enable Pathways in the Blueprint

Before deploying, ensure Pathways is enabled in `examples/gke-tpu-v5e/gke-tpu-v5e.yaml`:

```yaml
vars:
  # Enable Pathways for TPUs (provisions CPU node pool and configures Kueue quotas)
  enable_pathways_for_tpus: true
```

*Note: Enabling Pathways statically provisions a `cpu-np` node pool (utilizing `n4-standard-64` by default, configurable via `pathways_cpu_node_pool_machine_type`) to host the coordinator head pod, while GKE autoscaling dynamically manages its size between 0 and 100 based on job load (configurable via `pathways_cpu_node_pool_total_min_nodes` and `pathways_cpu_node_pool_total_max_nodes`).*

### 2. Verify Job Manifest (Dry-Run)

Before submitting the job to the live GKE cluster, it is highly recommended to perform a dry-run to generate and inspect the Kubernetes `JobSet` manifest:

```sh
./gcluster job submit \
  --name pathways-job \
  --compute-type v5litepod-4 \
  --pathways \
  --pathways-gcs-location gs://YOUR_COORDINATION_BUCKET/pathways-scratch \
  --image us-docker.pkg.dev/cloud-tpu-images/jax-ai-image/tpu:latest \
  --command "pip install -U jax jaxlib && python -c 'import jax; print(\"JAX Device count:\", jax.device_count())'" \
  --dry-run-out my-manifest.yaml
```

This generates a local file `my-manifest.yaml` containing the complete Kubernetes `JobSet` manifest. You can inspect this file to verify that:
* The coordinator pod is assigned to the CPU node pool (`nodeSelector: cpu-np`).
* The worker pods target the TPU node pool.
* The pathways sidecar containers (`pathways-proxy`, `pathways-worker`) are correctly injected with correct ports and variables.

#### CLI Flags Description
* `--name`: A unique identifier for your job (keep it under 10 characters to avoid Kubernetes label length constraints).
* `--compute-type`: The TPU slice topology configuration (e.g., `v5litepod-4` maps to a `2x2` TPU v5e topology).
* `--pathways`: Flags GCluster to generate a Pathways JobSet coordination architecture.
* `--pathways-gcs-location`: A Cloud Storage bucket URI used by the coordinator and worker pods to synchronize network state and parameters.
* `--image`: The container image for the workload (using the standard TPU JAX image).
* `--command`: The entrypoint command. `gcluster job submit --pathways` automatically sets `JAX_PLATFORMS=proxy` and `JAX_BACKEND_TARGET=grpc://localhost:29000` so JAX delegates computations to the TPU workers via its built-in `'proxy'` backend. `pathwaysutils.initialize()` is only needed for Pathways-specific features (such as Orbax checkpoint persistence or profiling) and, if used, must be called before `jax.devices()`.
* `--dry-run-out`: Outputs the generated Kubernetes manifests to the file path specified as the argument to this flag (e.g., `my-manifest.yaml` in the example above) instead of submitting them to GKE.

### 3. Submit the Live Job

Once you have verified the manifest, submit the job to your live GKE cluster by running the command without the `--dry-run-out` flag:

```sh
./gcluster job submit \
  --name pathways-job \
  --compute-type v5litepod-4 \
  --pathways \
  --pathways-gcs-location gs://YOUR_COORDINATION_BUCKET/pathways-scratch \
  --image us-docker.pkg.dev/cloud-tpu-images/jax-ai-image/tpu:latest \
  --command "pip install -U jax jaxlib && python -c 'import jax; print(\"JAX Device count:\", jax.device_count())'"
```

### 4. Monitor and Manage the Job

1. **Monitor and Check Logs:** Use the `gcluster` CLI to track the execution status and view the workload logs:

   ```sh
   ./gcluster job logs pathways-job
   ```

   A successful execution will output logs ending with:

   ```sh
   JAX Device count: 4
   ```

2. **Cancel and Clean Up Job:** To terminate a running job or clean up resources once finished, run:

   ```sh
   ./gcluster job cancel pathways-job
   ```

## Configuring ML Diagnostics

[Google Cloud ML Diagnostics](https://docs.cloud.google.com/tpu/docs/ml-diagnostics/overview) is enabled by default (`enable_ml_diagnostics: true` on `gke-tpu-v5e-cluster`, requiring GKE `1.35.0-gke.3065000` or higher). See the [SDK documentation](https://docs.cloud.google.com/tpu/docs/ml-diagnostics/sdk) or the [ML Diagnostics Sample Workload Test README](../gke-tpu-v6e/ml-diagnostics-sample-workload-test/README.md) to run an instrumented job.

<a id="optional-google-cloud-ml-diagnostics-daemon"></a>
### Google Cloud ML Diagnostics daemon

`gke-tpu-v5e.yaml` deploys the self-managed Google Cloud ML Diagnostics daemon (`mldiagnostics-daemon`) on TPU nodes by default in supported regions (`asia-south1`, `europe-west1`, `us-central1`, `us-east1`, `us-east4`, `us-east5`, `us-west1`), and defaults to `false` in other regions. To opt out in a supported region, uncomment `enable_ml_diagnostics_daemon: false` in the `vars` section of `examples/gke-tpu-v5e/gke-tpu-v5e-deployment.yaml` (if re-deploying an existing cluster in a supported region that previously omitted this setting, set `enable_ml_diagnostics_daemon: false` first unless you are ready to enable the daemon, its required APIs, conditional project IAM bindings, and the `diagon` namespace); to explicitly enable it in another region, set `enable_ml_diagnostics_daemon: true` in `vars`. For setup details and the latest updates, see the [ML Diagnostics overview](https://docs.cloud.google.com/tpu/docs/ml-diagnostics/overview) and [ML Diagnostics with Cluster Toolkit](https://docs.cloud.google.com/tpu/docs/ml-diagnostics/cluster-toolkit).

> **Note:** [Automatic profile capture](https://docs.cloud.google.com/tpu/docs/ml-diagnostics/workload-monitoring) is in Preview and requires your project to be allowlisted. In `us-central1`, workload monitoring also currently requires project allowlisting, while daemon registration, on-demand profiling, and continuous profiling work without it. Contact your Google Cloud account team to request access.

* Keep `enable_ml_diagnostics: true` (the default) on `gke-tpu-v5e-cluster`; use `ml_diagnostics_daemon_image` on the same module to pin or mirror the image.
* For new clusters on `gke-tpu-v5e.yaml`, `version_prefix` in the `gke-tpu-v5e-cluster` module settings defaults to `"1.36."` to meet the GKE `1.36.4-gke.1247000+` requirement for Workload Monitoring (GA; currently requires project allowlisting in `us-central1`) and Auto-Capture (Preview; requires project allowlisting). Existing clusters deployed on GKE `1.35` stay on their current minor version because minor auto-upgrades are disabled; upgrade existing clusters via the GKE console or `gcloud container clusters upgrade` to use Workload Monitoring and Auto-Capture. To change the version prefix on a new cluster, edit `version_prefix` in the `gke-tpu-v5e-cluster` module settings of `examples/gke-tpu-v5e/gke-tpu-v5e.yaml` (if set to `"1.35."`, enabling the daemon prints a non-blocking version warning while continuous and on-demand profiling still work).
* For required APIs, Observability Analytics setup, bucket-scoped IAM roles, the reserved `diagon` namespace, networking prerequisites, and `kubectl` verification commands, see [Google Cloud ML Diagnostics daemon](../gke-tpu-7x/README.md#google-cloud-ml-diagnostics-daemon).

## Tear down the cluster

To avoid recurring charges for the resources used on this page, clean up the resources provisioned by Cluster Toolkit, including the VPC networks and GKE cluster:

   ```sh
   ./gcluster destroy DEPLOYMENT_NAME
   ```

**Note:** GCS buckets created for Terraform state are not deleted by the `./gcluster destroy` command and must be deleted manually.
