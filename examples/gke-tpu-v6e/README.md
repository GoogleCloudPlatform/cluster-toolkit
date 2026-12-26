# GKE TPU V6 blueprint

This example shows how a TPU cluster with v6e machines and topology 4x4 can be created. The example also includes a `tpu-multislice.yaml` that creates a kubernetes service and job. The job includes commands to install `jax` and run a simple command using jax, on the TPU.

Key parameters when working with TPUs:

* `num_slices`: Number of TPU slices required. A slice is a collection of chips all located inside the same TPU Pod connected by high-speed inter chip interconnects (ICI). Slices are described in terms of chips or TensorCores, depending on the TPU version.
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

* If you want to use the Google Cloud CLI for this task, [install](https://cloud.google.com/sdk/docs/install) and then [initialize](https://cloud.google.com/sdk/docs/initializing) the gcloud CLI. If you previously installed the gcloud CLI, get the latest version by running gcloud components update.
  > **NOTE:** For existing gcloud CLI installations, make sure to set the compute/region and compute/zone properties. By setting default locations, you can avoid errors in gcloud CLI like the following: One of [--zone, --region] must be supplied: Please specify location.

* Ensure that you have enough quota for TPUs.

* Ensure that you have the following roles enabled:
  * `roles/editor`
  * `roles/container.clusterAdmin`
  * `roles/iam.serviceAccountAdmin`

## Create a cluster using Cluster Toolkit

This section guides you through the cluster creation process, ensuring that your project follows best practices.

> **NOTE:** If you would like to create more than one cluster in a project, make sure you update the deployment name.

1. [Launch Cloud Shell](https://cloud.google.com/shell/docs/launching-cloud-shell). You can use a different environment; however, we recommend Cloud Shell because the dependencies are already pre-installed for Cluster Toolkit. If you don't want to use Cloud Shell, follow the instructions to [install dependencies](https://cloud.google.com/cluster-toolkit/docs/setup/install-dependencies) to prepare a different environment.

1. From the root of the [`cluster-toolkit`](https://github.com/GoogleCloudPlatform/cluster-toolkit) repository, build `./gcluster` (if not already built):

    ```sh
    test -x ./gcluster || make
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

1. In the [`examples/gke-tpu-v6e/gke-tpu-v6e-deployment.yaml`](https://github.com/GoogleCloudPlatform/cluster-toolkit/blob/main/examples/gke-tpu-v6e/gke-tpu-v6e-deployment.yaml) file, replace the following variables in the `terraform_backend_defaults` and `vars` sections to match the specific values for your deployment:

   * `bucket`: the name of the Cloud Storage bucket you created in the previous step.
   * `project_id`: your Google Cloud project ID.
   * `region`: the compute region for the cluster.
   * `zone`: the compute zone for the TPUs.
   * `num_slices`: the number of TPU slices to create.
   * `compute_machine_type`: the machine type of the TPU.
   * `tpu_topology`: the TPU placement topology for pod slice node pool.
   * `authorized_cidr`: The IP address range(s) that you want to allow to connect with the cluster (accepts a single CIDR, comma-separated CIDRs, or a YAML list). This must include the IP address of the machine to call Terraform.
   * `reservation_affinity`: the reservation settings (by default, specify the reservation name under Option 1, or uncomment an alternative consumption model such as DWS Flex Start, DWS Flex Start + Queued Provisioning, Spot, or On-Demand).

    > **Note:** The `static_node_count` is now automatically calculated from `compute_machine_type`, `num_slices` and `tpu_topology`. It is derived using the formula: `(total_chips_in_topology / chips_per_machine)`.

    To modify advanced settings, edit `examples/gke-tpu-v6e/gke-tpu-v6e.yaml`.

    > **Note:** Queued provisioning (Option 3) is only supported on multi-host TPU slices. For more information, see [About flex-start provisioning mode](https://cloud.google.com/kubernetes-engine/docs/concepts/dws).

1. Generate [Application Default Credentials (ADC)](https://cloud.google.com/docs/authentication/provide-credentials-adc#google-idp) to provide access to Terraform.

1. Deploy the blueprint to provision the GKE  infrastructure
    using TPU v6e machine types:

   ```sh
    ./gcluster deploy -d \
    examples/gke-tpu-v6e/gke-tpu-v6e-deployment.yaml \
    examples/gke-tpu-v6e/gke-tpu-v6e.yaml
   ```

## Advanced Blueprint: GKE TPU with GCS Integration

This repository also includes an advanced blueprint, `gke-tpu-v6e-advanced.yaml`, designed for production-ready workloads. It builds on the basic blueprint by adding several key features:
* **Dedicated Service Accounts** for nodes and workloads, following security best practices.
* **Automatic creation of two GCS buckets** for training data and checkpoints.
* **Performance-tuned GCS FUSE mounts** pre-configured in the cluster as Persistent Volumes.
* **[Multi-Tier Checkpointing (MTC)](https://cloud.google.com/kubernetes-engine/docs/how-to/machine-learning/training/multi-tier-checkpointing)** pre-configured on the TPU v6e nodes and backed by the hierarchical-namespace checkpoint bucket.
* **Optional** High-Performance Storage: [Managed Lustre](https://cloud.google.com/managed-lustre/docs/overview) for high-performance, fully managed parallel file system optimized for heavy AI and HPC workloads. For details of configuring Managed Lustre, please refer to the [appendix](#understanding-managed-lustre-integration)
* **Optional** High-Performance Storage: [Hyperdisk Balanced](https://docs.cloud.google.com/compute/docs/disks/hyperdisks) support for highly available and consistent performance across GKE nodes. For details of configuring Hyperdisk Balanced, please refer to the [appendix](#understanding-hyperdisk-balanced-integration).
* **Optional** Shared File Storage: [Filestore](https://docs.cloud.google.com/filestore/docs/overview) for managed NFS capabilities allowing multiple TPU hosts to share logs, code, or datasets. For details, refer to the [appendix](#understanding-filestore-integration).

### Deploying the Advanced Blueprint

The process is nearly identical to the basic deployment.

1. Ensure you have completed steps 1-6 from the "Create a cluster" section above. The same `gke-tpu-v6e-deployment.yaml` file can be used.

1. In the final deploy command, simply point to the `gke-tpu-v6e-advanced.yaml` blueprint instead.

    ```sh
    ./gcluster deploy -d \
    examples/gke-tpu-v6e/gke-tpu-v6e-deployment.yaml \
    examples/gke-tpu-v6e/gke-tpu-v6e-advanced.yaml
    ```

1. After deployment, the blueprint will output instructions for running a fio benchmark job. This job serves as a validation test to confirm that the GCS mounts are working correctly for both reading and writing. Follow the printed instructions to run the test.

### Advanced Scheduling with Kueue

This blueprint supports [Kueue](https://kueue.sigs.k8s.io/), a kubernetes-native system for managing quotas and job queuing. This is enabled by default in the advanced blueprint (`gke-tpu-v6e-advanced.yaml`).

**NOTE**:
By default, the toolkit dynamically applies an embedded kueue configuration based on your **Pathways** and **Dynamic Slicing** settings.

1. **Custom Configurations:**
   * If you explicitly disable both Pathways and Dynamic Slicing, the toolkit will still install the Kueue engine/controllers, but it leaves them unconfigured(no default queues or resource flavors are created).
   * If you want to override the default embedded configurations, or apply configuration in the scenario above, you can uncomment and set `config_path` in the `kueue` section of the `workload-manager-install` module in the blueprint.
   * For more details on default configurations and variables, see the [`kubectl-apply` documentation](https://github.com/GoogleCloudPlatform/cluster-toolkit/tree/main/modules/management/kubectl-apply#inputs).

2. **Quota:** The blueprint automatically calculates and sets a `google.com/tpu` quota in the `ClusterQueue`. The node count is automatically derived from your `compute_machine_type` and `tpu_topology`, and the quota is calculated as: `num_slices` × `(total_chips_in_topology / chips_per_machine)` × `chips_per_machine`.
3. **Submit a Job:** To submit a job to the queue, add the label `kueue.x-k8s.io/queue-name: user-queue` to your Job or JobSet manifest.

    A sample job file is provided: `kueue-job-sample.yaml`.

    ```sh
    kubectl create -f examples/gke-tpu-v6e/kueue-job-sample.yaml
    ```

4. **Validation:** Check the status of your workload.

    ```sh
    kubectl get workloads
    ```

## Run the sample job

The [tpu-multislice.yaml](https://github.com/GoogleCloudPlatform/cluster-toolkit/blob/main/examples/gke-tpu-v6e/tpu-multislice.yaml) file creates a service and a job resource in kubernetes. It is based on https://cloud.google.com/kubernetes-engine/docs/how-to/tpus#tpu-chips-node-pool. The  workload returns the number of TPU chips across all of the nodes in a multi-host TPU slice.

1. Connect to your cluster:

    ```sh
    gcloud container clusters get-credentials DEPLOYMENT_NAME --region=REGION --project=PROJECT_ID
    ```

    Replace `DEPLOYMENT_NAME`, `REGION`, and `PROJECT_ID` with the ones used in the blueprint.

1. Update the nodeSelector under the template spec of tpu-multislice.yaml file. The values depend on the tpu accelerator and tpu topology used in the blueprint.

    ```yaml
    nodeSelector:
        cloud.google.com/gke-tpu-accelerator: tpu-v6e-slice
        cloud.google.com/gke-tpu-topology: 4x4
    ```

1. Create the resources:

    ```sh
    kubectl create -f examples/gke-tpu-v6e/tpu-multislice.yaml
    ```

    This command returns a service and a job name.

    The output should be:

    ```sh
    jobset.jobset.x-k8s.io/multislice-job configured
    ```

1. Obtain list of pods using:

    ```sh
    kubectl get pods
    ```

    Identify two pods with prefix `multislice-job-slice`.

1. Display logs of either of the pods using:

    ```sh
    kubectl logs <pod-name>
    ```

    This should display `Global device count: 32` at the end of the logs which is the number of TPU chips across all of the nodes in a multi-host TPU slice.

## Configuring ML Diagnostics

This blueprint supports [Google Cloud ML Diagnostics](https://docs.cloud.google.com/tpu/docs/ml-diagnostics/overview) (also known as Diagon++). This managed service simplifies the observability of AI/ML workloads on GKE by providing integrated profiling, automated log analysis, and topology-aware monitoring directly within the Google Cloud Console.

This feature is enabled by default and requires GKE version 1.35.0-gke.3065000 or higher. It can be configured using the `enable_ml_diagnostics` setting in the `gke-tpu-v6e-cluster` module. When enabled, the cluster is automatically configured with the necessary ML Diagnostics components, the designated user namespace is labeled, and the Workload Identity service accounts required by the ML Diagnostics SDK are provisioned.

To leverage ML Diagnostics in your own workloads, you need to integrate the ML Diagnostics SDK within your job scripts. For detailed instructions on SDK integration and viewing your profiling data, please refer to the [Google Cloud ML Diagnostics documentation](https://docs.cloud.google.com/tpu/docs/ml-diagnostics/sdk).

To test ML Diagnostics with a sample workload, refer to the [ML Diagnostics Sample Workload Test README](./ml-diagnostics-sample-workload-test/README.md). This guide explains how to build a test image and run a job to verify metrics and profiling in the Google Cloud Console.

<a id="optional-google-cloud-ml-diagnostics-daemon"></a>
### Google Cloud ML Diagnostics daemon

Both `gke-tpu-v6e.yaml` and `gke-tpu-v6e-advanced.yaml` deploy the self-managed Google Cloud ML Diagnostics daemon (`mldiagnostics-daemon`) on TPU nodes by default in supported regions (`asia-south1`, `europe-west1`, `us-central1`, `us-east1`, `us-east4`, `us-east5`, `us-west1`), and default to `false` in other regions. To opt out in a supported region, uncomment `enable_ml_diagnostics_daemon: false` in the `vars` section of `examples/gke-tpu-v6e/gke-tpu-v6e-deployment.yaml` (if re-deploying an existing cluster in a supported region that previously omitted this setting, set `enable_ml_diagnostics_daemon: false` first unless you are ready to enable the daemon, its required APIs, conditional project IAM bindings, and the `diagon` namespace); to explicitly enable it in another region, set `enable_ml_diagnostics_daemon: true` in `vars`. For setup details and the latest updates, see the [ML Diagnostics overview](https://docs.cloud.google.com/tpu/docs/ml-diagnostics/overview) and [ML Diagnostics with Cluster Toolkit](https://docs.cloud.google.com/tpu/docs/ml-diagnostics/cluster-toolkit).

> **Note:** [Automatic profile capture](https://docs.cloud.google.com/tpu/docs/ml-diagnostics/workload-monitoring) is in Preview and requires your project to be allowlisted. In `us-central1`, workload monitoring also currently requires project allowlisting, while daemon registration, on-demand profiling, and continuous profiling work without it. Contact your Google Cloud account team to request access.

* Keep `enable_ml_diagnostics: true` (the default) on `gke-tpu-v6e-cluster`; use `ml_diagnostics_daemon_image` on the same module to pin or mirror the image.
* For new clusters on `gke-tpu-v6e.yaml` (`version_prefix` in `gke-tpu-v6e-cluster` module settings) and `gke-tpu-v6e-advanced.yaml` (`vars.version_prefix`), the GKE version prefix defaults to `"1.36."` to meet the GKE `1.36.4-gke.1247000+` requirement for Workload Monitoring (GA; currently requires project allowlisting in `us-central1`) and Auto-Capture (Preview; requires project allowlisting). Existing clusters deployed on GKE `1.35` stay on their current minor version because minor auto-upgrades are disabled; upgrade existing clusters via the GKE console or `gcloud container clusters upgrade` to use Workload Monitoring and Auto-Capture. To change the version prefix on a new cluster, edit `version_prefix` in the `gke-tpu-v6e-cluster` module settings for `gke-tpu-v6e.yaml`, or, for `gke-tpu-v6e-advanced.yaml`, set `vars.version_prefix` in `gke-tpu-v6e-deployment.yaml` or `gke-tpu-v6e-advanced.yaml` (if set to `"1.35."`, enabling the daemon prints a non-blocking version warning while continuous and on-demand profiling still work).
* For required APIs, Observability Analytics setup, bucket-scoped IAM roles, the reserved `diagon` namespace, networking prerequisites, and `kubectl` verification commands, see [Google Cloud ML Diagnostics daemon](../gke-tpu-7x/README.md#google-cloud-ml-diagnostics-daemon).

## Clean up

To avoid recurring charges for the resources used on this page, clean up the resources provisioned by Cluster Toolkit, including the VPC networks and GKE cluster:

   ```sh
   ./gcluster destroy gke-tpu-v6e/
   ```

**Note:** GCS buckets created for Terraform state are not deleted by the `./gcluster destroy` command and must be deleted manually.

## Appendix

### Useful TPU links
1. [TPU architecture](https://cloud.google.com/tpu/docs/system-architecture-tpu-vm)
2. [TPU v6e](https://cloud.google.com/tpu/docs/v6e)

### Understanding the GCS Integration

The advanced blueprint provisions several key technologies to create a robust data pipeline for your TPU workloads. Here are some resources to understand how they work together:
* [Cloud Storage Overview](https://cloud.google.com/storage/docs/introduction#quickstarts): Start here to understand what Cloud Storage buckets are and their role in storing large-scale data.
* [Cloud TPU Storage Options](https://cloud.google.com/tpu/docs/storage-options): Learn about the recommended storage patterns for Cloud TPUs, including why GCS FUSE is a best practice for providing training data.
* [Access GCS Buckets with the GCS FUSE CSI Driver](https://cloud.google.com/kubernetes-engine/docs/how-to/persistent-volumes/cloud-storage-fuse-csi-driver): This is the core technical guide explaining how GKE mounts GCS buckets into your pods, which this blueprint automates.
* [Configure Workload Identity](https://cloud.google.com/kubernetes-engine/docs/how-to/workload-identity): Read this to understand the secure, recommended method for GKE applications to access Google Cloud services like GCS, which this blueprint configures for you.

### Understanding DWS Flex Start Integration

Google Kubernetes Engine (GKE) supports [Dynamic Workload Scheduler (DWS)](https://cloud.google.com/kubernetes-engine/docs/how-to/dws-flex-start-training), which allows you to request TPU resources using a flexible "Flex Start" model. This is ideal for training jobs that can wait for capacity and require lower costs.

For a pre-configured example and detailed documentation on using Flex Start with TPU v6e, please refer to:
* [GKE TPU v6e Flex Start Blueprint](../gke-consumption-options/dws-flex-start/gke-tpu-v6e/gke-tpu-v6e.yaml)
* [DWS Flex Start README.md](../gke-consumption-options/dws-flex-start/gke-tpu-v6e/README.md)

Additionally, for **Queued Provisioning (QP)** support with DWS Flex Start:
* [GKE TPU v6e DWS Flex with QP Blueprint](../gke-consumption-options/dws-flex-start-queued-provisioning/gke-tpu-v6e/gke-tpu-v6e.yaml)
* [DWS Flex with QP README.md](../gke-consumption-options/dws-flex-start-queued-provisioning/gke-tpu-v6e/README.md)

### Understanding Managed Lustre integration
The advanced blueprint `gke-tpu-v6e-advanced.yaml` can also be configured to deploy a Managed Lustre filesystem. Google Cloud **Managed Lustre** delivers a high-performance, fully managed parallel file system optimized for AI and HPC applications. With multi-petabyte-scale capacity and up to 1 TBps throughput, [Managed Lustre](https://cloud.google.com/architecture/optimize-ai-ml-workloads-managed-lustre) facilitates the migration of demanding workloads to the cloud.

#### Enabling Managed Lustre
To enable Managed Lustre, you must make these changes before deploying:

1. In the `gke-tpu-v6e-advanced.yaml`:
Find the **vars:** section and **uncomment** the Managed Lustre variables. The defaults provide a high-performance **36000GiB** (~35.16TiB) filesystem with **18 GB/s** of throughput.

2. In the `gke-tpu-v6e-advanced.yaml`:
Find the section commented # --- MANAGED LUSTRE ADDITIONS ---. **Uncomment** the entire block of four modules: `private_service_access`, `lustre_firewall_rule`, `managed-lustre`, and `lustre-pv`.

After making these changes, run the `gcluster deploy` command as usual.

#### Using Managed Lustre in a Pod
Once deployed, the `Lustre` filesystem is available to the cluster as a `Persistent Volume (PV)`. To use it in your workloads, you need to create a `Persistent Volume Claim (PVC)` and mount it in your pod.

#### Testing the Lustre Mount

1. Create a file named `lustre-claim-pod.yaml`:

    ```yaml
    apiVersion: v1
    kind: PersistentVolumeClaim
    metadata:
      name: my-lustre-claim
    spec:
      accessModes:
      - ReadWriteMany
      # storageClassName must be empty to bind to the manually created PV
      storageClassName: ""
      resources:
        requests:
          # This size must match lustre_size_gib from your variables
          storage: 36000Gi
    ---
    apiVersion: v1
    kind: Pod
    metadata:
      name: lustre-test-pod
    spec:
      containers:
      - name: test-container
        image: ubuntu:22.04
        command: ["/bin/sleep", "infinity"]
        volumeMounts:
        - name: lustre-storage
          mountPath: /mnt/lustre
      volumes:
      - name: lustre-storage
        persistentVolumeClaim:
          claimName: my-lustre-claim
    ```

2. Apply the manifest to your cluster:

    ```sh
    kubectl apply -f lustre-claim-pod.yaml
    ```

The pod will start, and the Managed Lustre filesystem will be available inside the container at `/mnt/lustre`.

### Understanding Hyperdisk Balanced Integration
The blueprint also supports [Hyperdisk Balanced](https://docs.cloud.google.com/compute/docs/disks/hyperdisks), Google Cloud's high-performance, persistent block storage solution.

To enable Hyperdisk Balanced integration, you must make these changes before deploying:

1. Ensure the GKE cluster is configured to support standard Persistent Disks (the Hyperdisk CSI driver runs automatically once enabled). Verify the `gke-tpu-v6e-cluster` module setting `enable_persistent_disk_csi: true` is present.

2. Find the section commented `--- HYPERDISK BALANCED ADDITIONS ---`. Uncomment the entire block containing the following two modules:
   * `hyperdisk-balanced-setup`: This module creates a **StorageClass** and a **PersistentVolumeClaim (PVC)** that will dynamically provision a Hyperdisk Balanced volume in your cluster.
   * `fio-bench-job-hyperdisk`: This job is pre-configured to mount the Hyperdisk volume and run performance tests.

After making these changes, run the `gcluster deploy` command as usual.

#### Testing the Hyperdisk Balanced Mount

1. Connect to your cluster:

    ```sh
    gcloud container clusters get-credentials DEPLOYMENT_NAME --region=REGION --project=PROJECT_ID
    ```

    Replace the `DEPLOYMENT_NAME`,`REGION` and `PROJECT_ID` with the ones used in the blueprint.
2. Apply the generated FIO Job manifest, whose path is provided in the final deployment instructions.

    ```sh
    kubectl apply -f <path/to/fio-benchmark.yaml>
    ```

    The job created in the cluster will be named `fio-benchmark`.
  
3. Monitor the job until it completes and obtain the list of pods:

    ```bash
    kubectl get jobs 
    kubectl get pods
    ```

4. View the logs of the completed pod to check the benchmark results:

    ```bash
    kubectl logs <pod-name>
    ```

The logs of the pod verifies the disk is mounted successfully and performs a mixed I/O test to validate the disk's provisioned performance.

### Understanding Filestore integration

To enable Filestore integration, perform the following steps before deploying:

1. In the `gke-tpu-v6e-cluster` module settings, ensure `enable_filestore_csi: true` is set.
2. Find the section commented `--- FILESTORE ADDITIONS ---`. Uncomment the following modules:

* `filestore`: Provisions the Filestore instance and specifies the `local_mount` point.
* `shared-filestore-pv`: Creates the Kubernetes Persistent Volume and Claim.
* `shared-fs-job`: (Optional) A test job template to verify multi-node shared writing.

#### Testing the Shared Filestore Mount
The blueprint includes a sample job (`shared-fs-job`) that demonstrates how two different pods can write to and read from the same file simultaneously.

1. Connect to your cluster:

    ```sh
    gcloud container clusters get-credentials DEPLOYMENT_NAME --region=REGION --project=PROJECT_ID
    ```

    Replace the `DEPLOYMENT_NAME`,`REGION` and `PROJECT_ID` with the ones used in the blueprint.

2. Apply the Filestore test manifest,whose path is provided in the final deployment instructions:

    ```sh
    kubectl apply -f <path/to/shared-fs-job.yaml>
    ```

3. Verify the Shared Output: Once the pods are running, check the logs of the first pod to see it reading data written by the second pod:

    ```sh
    # Get pod names
    kubectl get pods
    
    # Check logs for the first pod
    kubectl logs <pod-name-0>
    ```

The logs will display content from `shared_output.txt`, showing timestamps and hostnames from both pods, confirming that the filesystem is truly shared.
