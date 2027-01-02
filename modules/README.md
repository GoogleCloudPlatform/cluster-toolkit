# Modules

This directory contains a set of core modules built for the Cluster Toolkit. Modules
describe the building blocks of an AI/ML and HPC deployment. The expected fields in a
module are listed in more detail [below](#module-fields). Blueprints can be
extended in functionality by incorporating [modules from GitHub
repositories][ghmods].

[ghmods]: #github-hosted-modules-and-packages

## All Modules

Modules from various sources are all listed here for visibility. Badges are used
to indicate the source and status of many of these resources.

Modules listed below with the ![core-badge] badge are located in this
folder and are tested and maintained by the Cluster Toolkit team.

Modules labeled with the ![community-badge] badge are contributed by
the community (including the Cluster Toolkit team, partners, etc.). Community modules
are located in the [community folder](../community/modules/README.md).

Modules labeled with the ![deprecated-badge] badge are now deprecated and may be
removed in the future. Customers are advised to transition to alternatives.

Modules that are still in development and less stable are labeled with the
![experimental-badge] badge.

[core-badge]: https://img.shields.io/badge/-core-blue?style=plastic
[community-badge]: https://img.shields.io/badge/-community-%23b8def4?style=plastic
[stable-badge]: https://img.shields.io/badge/-stable-lightgrey?style=plastic
[experimental-badge]: https://img.shields.io/badge/-experimental-%23febfa2?style=plastic
[deprecated-badge]: https://img.shields.io/badge/-deprecated-%23fea2a2?style=plastic
### AI

* **[discovery-engine]** ![community-badge] ![experimental-badge] : Provisions Discovery Engine generative chat engine and assistant endpoints.

[discovery-engine]: ../community/modules/ai/discovery-engine/README.md

### Compute

* **[vm-instance]** ![core-badge] : Creates one or more VM instances.
* **[cloud-run]** ![core-badge] : Deploys a Google Cloud Run (v2) service.
* **[schedmd-slurm-gcp-v6-partition]** ![core-badge] :
  Creates a partition to be used by a [slurm-controller][schedmd-slurm-gcp-v6-controller].
* **[schedmd-slurm-gcp-v6-nodeset]** ![core-badge] :
  Creates a nodeset to be used by the [schedmd-slurm-gcp-v6-partition] module.
* **[schedmd-slurm-gcp-v6-nodeset-dynamic]** ![core-badge] ![experimental-badge]:
  Creates a dynamic nodeset to be used by the [schedmd-slurm-gcp-v6-partition] module and instance template.
* **[gke-node-pool]** ![core-badge] ![experimental-badge] : Creates a
  Kubernetes node pool using GKE.
* **[resource-policy]** ![core-badge] ![experimental-badge] : Create a resource policy for compute engines that can be applied to gke-node-pool's nodes.
* **[gke-job-template]** ![core-badge] ![experimental-badge] : Creates a
  Kubernetes job file to be used with a [gke-node-pool].
* **[htcondor-execute-point]** ![community-badge] ![experimental-badge] :
  Manages a group of execute points for use in an [HTCondor
  pool][htcondor-setup].
* **[mig]** ![community-badge] ![experimental-badge] : Creates a Managed Instance Group.
* **[ocs-execd]** ![community-badge] ![experimental-badge] : Creates a group of
  execution hosts that join an [Open Cluster Scheduler cluster][ocs-qmaster] on
  their own.
* **[notebook]** ![community-badge] ![experimental-badge] : Creates a Vertex AI
  Notebook. Primarily used for [FSI - MonteCarlo Tutorial][fsi-montecarlo-on-batch-tutorial].
* **[gke-nodeset]** ![community-badge] ![experimental-badge] : Create a slinky nodeset to be used by the [gke-partition] module.
* **[gke-partition]** ![community-badge] ![experimental-badge] : Creates a slinky partition to be used by a [slurm-controller][schedmd-slurm-gcp-v6-controller].
* **[colab]** ![community-badge] ![experimental-badge] : Creates a Vertex AI
  Colab Enterprise runtime template and runtime instance.

[vm-instance]: compute/vm-instance/README.md
[cloud-run]: compute/cloud-run/README.md
[gke-node-pool]: ../modules/compute/gke-node-pool/README.md
[resource-policy]: ../modules/compute/resource-policy/README.md
[gke-job-template]: ../modules/compute/gke-job-template/README.md
[schedmd-slurm-gcp-v6-partition]: ../community/modules/compute/schedmd-slurm-gcp-v6-partition/README.md
[schedmd-slurm-gcp-v6-nodeset]: ../community/modules/compute/schedmd-slurm-gcp-v6-nodeset/README.md
[schedmd-slurm-gcp-v6-nodeset-dynamic]: ../community/modules/compute/schedmd-slurm-gcp-v6-nodeset-dynamic/README.md
[htcondor-execute-point]: ../community/modules/compute/htcondor-execute-point/README.md
[ocs-execd]: ../community/modules/compute/ocs-execd/README.md
[mig]: ../community/modules/compute/mig/README.md
[notebook]: ../community/modules/compute/notebook/README.md
[gke-nodeset]: ../community/modules/compute/gke-nodeset/README.md
[gke-partition]: ../community/modules/compute/gke-partition/README.md
[colab]: ../community/modules/compute/colab/README.md
[fsi-montecarlo-on-batch-tutorial]: ../docs/tutorials/fsi-montecarlo-on-batch/README.md

### Container

* **[apptainer-runtime]** ![community-badge] ![experimental-badge] : Prepares
  the shared Apptainer runtime layout and modulefile tree on a mounted path.
* **[apptainer-app]** ![community-badge] ![experimental-badge] : Stages an
  Artifact Registry image as an Apptainer SIF, with a wrapper command,
  modulefile, and manifest.
* **[artifact-registry]** ![community-badge] ![experimental-badge] : Creates and
  manages Google Cloud Artifact Registry repositories, including remote
  repositories with pull-through caching.
* **[cloud-build]** ![community-badge] ![experimental-badge] : Executes Google
  Cloud Build jobs.

[apptainer-runtime]: ../community/modules/container/apptainer-runtime/README.md
[apptainer-app]: ../community/modules/container/apptainer-app/README.md
[artifact-registry]: ../community/modules/container/artifact-registry/README.md
[cloud-build]: ../community/modules/container/cloud-build/README.md

### Database

* **[redis]** ![core-badge] : Deploys a Google Cloud Memorystore for Redis instance.
* **[spanner]** ![core-badge] : Creates Spanner instances and databases.
* **[slurm-cloudsql-federation]** ![community-badge] ![experimental-badge] :
  Creates a [Google SQL Instance](https://cloud.google.com/sql/) meant to be
  integrated with a [slurm-controller][schedmd-slurm-gcp-v6-controller].
* **[bigquery-dataset]** ![community-badge] ![experimental-badge] : Creates a BQ
  dataset. Primarily used for [FSI - MonteCarlo Tutorial][fsi-montecarlo-on-batch-tutorial].
* **[bigquery-table]** ![community-badge] ![experimental-badge] : Creates a BQ
  table. Primarily used for
  [FSI - MonteCarlo Tutorial][fsi-montecarlo-on-batch-tutorial].

[redis]: database/redis/README.md
[spanner]: database/spanner/README.md
[slurm-cloudsql-federation]: ../community/modules/database/slurm-cloudsql-federation/README.md
[bigquery-dataset]: ../community/modules/database/bigquery-dataset/README.md
[bigquery-table]: ../community/modules/database/bigquery-table/README.md
[fsi-montecarlo-on-batch]: ../community/modules/files/fsi-montecarlo-on-batch/README.md

### File System

* **[filestore]** ![core-badge] : Creates a
  [filestore](https://cloud.google.com/filestore) file system.
* **[netapp-volume]** ![core-badge] : Creates a
  [netapp-volume](https://docs.cloud.google.com/netapp/volumes/docs/discover/overview) file system.
* **[parallelstore]** ![core-badge] ![experimental-badge] ![deprecated-badge]: Creates a
  [parallelstore](https://cloud.google.com/parallelstore) file system.
* **[pre-existing-network-storage]** ![core-badge] : Specifies a
  pre-existing file system that can be mounted on a VM.
* **[managed-lustre]** ![core-badge] ![experimental-badge]: Creates a
  [managed-lustre](https://cloud.google.com/managed-lustre) file system.
* **[cloud-storage-bucket]** ![core-badge] : Creates a Google Cloud Storage (GCS) bucket.
* **[gke-persistent-volume]** ![core-badge] ![experimental-badge] : Creates
  persistent volumes and persistent volume claims for shared storage.
* **[gke-storage]** ![core-badge] ![experimental-badge] : Creates a Kubernetes
  storage class and persistent volume claims to dynamically provision Google
  Cloud storage such as Hyperdisk for GKE workloads.
* **[netapp-storage-pool]** ![core-badge] : Creates a
  [Google Cloud NetApp Volumes](https://cloud.google.com/netapp/volumes/docs/discover/overview)
  storage pool for [netapp-volume] file systems.
* **[nfs-server]** ![community-badge] ![experimental-badge] : Creates a VM and
  configures an NFS server that can be mounted by other VM.
* **[weka-client]** ![community-badge] ![experimental-badge] : Installs client
  and mounts [WEKA](https://www.weka.io/) filesystems.
* **[gcs-objects]** ![community-badge] ![experimental-badge] : Declaratively creates
  and manages objects in a Google Cloud Storage (GCS) bucket from inline content, local files, or directories.
* **[gcs-sync]** ![community-badge] ![experimental-badge] : Synchronizes files
  and directories from remote Git repositories into Cloud Storage buckets at apply time.
* **[sycomp-scale]** ![community-badge] ![experimental-badge] : Documents how
  to deploy an IBM Storage Scale cluster using the
  [Sycomp Intelligent Data Storage Platform](https://sycomp.com/solution/hpc/storage/)
  Terraform modules.
* **[DDN-EXAScaler]** ![community-badge] ![deprecated-badge] : No longer
  supported. Use [managed-lustre] instead.
* **[Intel-DAOS]** ![community-badge] ![deprecated-badge] : No longer
  supported. Use [managed-lustre] instead.

[filestore]: file-system/filestore/README.md
[netapp-volume]: file-system/netapp-volume/README.md
[parallelstore]: file-system/parallelstore/README.md
[pre-existing-network-storage]: file-system/pre-existing-network-storage/README.md
[managed-lustre]: file-system/managed-lustre/README.md
[nfs-server]: ../community/modules/file-system/nfs-server/README.md
[cloud-storage-bucket]: file-system/cloud-storage-bucket/README.md
[gke-persistent-volume]: file-system/gke-persistent-volume/README.md
[weka-client]: ../community/modules/file-system/weka-client/README.md
[gke-storage]: file-system/gke-storage/README.md
[netapp-storage-pool]: file-system/netapp-storage-pool/README.md
[gcs-objects]: ../community/modules/file-system/gcs-objects/README.md
[gcs-sync]: ../community/modules/file-system/gcs-sync/README.md
[sycomp-scale]: ../community/modules/file-system/sycomp-scale/README.md
[DDN-EXAScaler]: ../community/modules/file-system/DDN-EXAScaler/README.md
[Intel-DAOS]: ../community/modules/file-system/Intel-DAOS/README.md

### IAM

* **[iap-policy]** ![core-badge] : Configures IAM policy for Identity-Aware Proxy (IAP) on a Google Cloud Backend Service.
* **[service-account-profiles]** ![community-badge] ![experimental-badge] : Applies a named least-privilege permission profile (Slurm controller, login or compute, Packer image builder, or custom) with resource-scoped IAM bindings to an existing keyless service account.

[iap-policy]: iam/iap-policy/README.md
[service-account-profiles]: ../community/modules/iam/service-account-profiles/README.md

### Management

* **[kubectl-apply]** ![core-badge] : Simplifies applying Kubernetes manifests to GKE clusters and deploying common infrastructure like Kueue, Jobset or NCCL gIB plugin.
* **[kubernetes-namespace]** ![core-badge] : Creates a Kubernetes namespace.
* **[direct-helm-install]** ![community-badge] ![experimental-badge] : Provides a standardized way to deploy Helm charts directly to a GKE cluster.
* **[helm-upgrade]** ![community-badge] ![experimental-badge] : Manages Helm chart deployment lifecycles inside a GKE cluster.
* **[dependencies-installer]** ![community-badge] ![experimental-badge] :
  Installs common GKE workload dependencies via Helm, including Kueue, JobSet,
  the NVIDIA GPU Operator, and the NVIDIA DRA driver.

[kubectl-apply]: management/kubectl-apply/README.md
[kubernetes-namespace]: management/kubernetes-namespace/README.md
[direct-helm-install]: ../community/modules/management/direct-helm-install/README.md
[helm-upgrade]: ../community/modules/management/helm-upgrade/README.md
[dependencies-installer]: ../community/modules/management/dependencies-installer/README.md

### Monitoring

* **[dashboard]** ![core-badge] : Creates a
  [monitoring dashboard](https://cloud.google.com/monitoring/dashboards) for
  visually tracking a Cluster Toolkit deployment.

[dashboard]: monitoring/dashboard/README.md

### Diagnostics

* **[cluster-health-check]** ![community-badge] : Performs passive health checks on NVIDIA GPUs within a GKE cluster using DCGM (Data Center GPU Manager) and NVML.

[cluster-health-check]: ../community/cluster-health-check/README.md

### Network

* **[vpc]** ![core-badge] : Creates a
  [Virtual Private Cloud (VPC)](https://cloud.google.com/vpc) network with
  regional subnetworks and firewall rules.
* **[dns-managed-zone]** ![core-badge] : Creates a Google Cloud DNS Managed Zone.
* **[global-static-ip]** ![core-badge] : Creates Google Cloud Global Static IP addresses.
* **[multivpc]** ![core-badge] ![experimental-badge]: Creates a variable
  number of VPC networks using the [vpc] module.
* **[pre-existing-vpc]** ![core-badge] : Used to connect newly
  built components to a pre-existing VPC network.
* **[firewall-rules]** ![core-badge] ![experimental-badge] : Add custom firewall
  rules to existing networks (commonly used with [pre-existing-vpc]).
* **[private-service-access]** ![core-badge] :
  Configures Private Services Access for a VPC network (commonly used with [filestore] and [slurm-cloudsql-federation]).
* **[pre-existing-subnetwork]** ![core-badge] : Used to connect newly built
  components to a pre-existing subnetwork.
* **[gpu-rdma-vpc]** ![core-badge] : Creates a VPC network and subnetworks for
  RDMA traffic between GPU nodes, with outputs for [vm-instance], Slurm, and
  GKE modules.
* **[int-app-lb]** ![community-badge] ![experimental-badge] : Creates a regional
  Internal Application (L7) Load Balancer in Google Cloud with support for
  Managed Instance Group backends, IAP, and custom SSL certificates.
* **[ext-app-lb]** ![community-badge] ![experimental-badge] : Creates the front
  end of a global external Application (L7) Load Balancer, routing hostnames to
  backend services created elsewhere, such as by [iap-backend-service].
* **[iap-backend-service]** ![community-badge] ![experimental-badge] : Creates a
  backend service behind Identity-Aware Proxy for a global external Application
  Load Balancer, and attaches VM instances to it.
* **[managed-certificate]** ![community-badge] ![experimental-badge] : Creates a
  Google-managed Certificate Manager certificate, authorised by DNS and able to
  cover a wildcard, and a certificate map for [ext-app-lb].

[vpc]: network/vpc/README.md
[dns-managed-zone]: network/dns-managed-zone/README.md
[global-static-ip]: network/global-static-ip/README.md
[multivpc]: network/multivpc/README.md
[pre-existing-vpc]: network/pre-existing-vpc/README.md
[firewall-rules]: network/firewall-rules/README.md
[private-service-access]: network/private-service-access/README.md
[pre-existing-subnetwork]: network/pre-existing-subnetwork/README.md
[gpu-rdma-vpc]: network/gpu-rdma-vpc/README.md
[int-app-lb]: ../community/modules/network/int-app-lb/README.md
[ext-app-lb]: ../community/modules/network/ext-app-lb/README.md
[iap-backend-service]: ../community/modules/network/iap-backend-service/README.md
[managed-certificate]: ../community/modules/network/managed-certificate/README.md

### Packer

* **[custom-image]** ![core-badge] : Creates a custom VM Image
  based on the GCP HPC VM image.

[custom-image]: packer/custom-image/README.md

### Project

* **[aiplatform-predict-iam](../community/modules/project/aiplatform-predict-iam/README.md)** ![community-badge] ![experimental-badge]:
  Creates a custom role granting only Agent Platform prediction access to a service account.

* **[service-account]** ![core-badge] : Creates [service
  accounts](https://cloud.google.com/iam/docs/service-accounts) for a GCP
  project.
* **[workload_identity_binding]** ![core-badge] : Creates a Workload Identity binding between a Google Service Account (GSA) and a Kubernetes Service Account (KSA).
* **[service-enablement]** ![community-badge] ![experimental-badge] : Allows enabling
  various APIs for a Google Cloud Project.
* **[project-metadata]** ![community-badge] ![experimental-badge] : Sets project compute
  metadata items for a Google Cloud project.
* **[service-agent]** ![community-badge] ![experimental-badge] : Creates the
  service agent for a Google Cloud API and exposes its email and IAM member
  string as outputs.
* **[pre-existing-project]** ![community-badge] ![experimental-badge] : Retrieves
  information about an existing GCP project (name, number) and exposes it as
  outputs.
* **[new-project]** ![community-badge] ![deprecated-badge] : No longer
  supported. Use the upstream
  [terraform-google-project-factory](https://github.com/terraform-google-modules/terraform-google-project-factory)
  module instead.

[service-account]: ../modules/project/service-account/README.md
[workload_identity_binding]: project/workload_identity_binding/README.md
[service-enablement]: ../community/modules/project/service-enablement/README.md
[project-metadata]: ../community/modules/project/project-metadata/README.md
[service-agent]: ../community/modules/project/service-agent/README.md
[pre-existing-project]: ../community/modules/project/pre-existing-project/README.md
[new-project]: ../community/modules/project/new-project/README.md

### Pub/Sub

* **[topic]** ![community-badge] ![experimental-badge] : Creates a
Pub/Sub topic. Primarily used for [FSI - MonteCarlo Tutorial][fsi-montecarlo-on-batch-tutorial].
* **[bigquery-sub]** ![community-badge] ![experimental-badge] : Creates a
Pub/Sub subscription. Primarily used for [FSI - MonteCarlo Tutorial][fsi-montecarlo-on-batch-tutorial].

[topic]: ../community/modules/pubsub/topic/README.md
[bigquery-sub]: ../community/modules/pubsub/bigquery-sub/README.md

### Remote Desktop

* **[chrome-remote-desktop]** ![community-badge] ![experimental-badge] : Creates
  a GPU accelerated Chrome Remote Desktop.
* **[novnc-runtime]** ![community-badge] ![experimental-badge] : Builds the
  startup-script runners for a per-user XFCE + noVNC desktop runtime, to be
  layered onto an existing host such as a Slurm login node.
* **[novnc-desktop]** ![community-badge] ![experimental-badge] : Creates a
  standalone VM that serves per-user XFCE desktops through noVNC using the
  [novnc-runtime] module.

[chrome-remote-desktop]: ../community/modules/remote-desktop/chrome-remote-desktop/README.md
[novnc-runtime]: ../community/modules/remote-desktop/novnc-runtime/README.md
[novnc-desktop]: ../community/modules/remote-desktop/novnc-desktop/README.md

### Scheduler

* **[batch-job-template]** ![core-badge] : Creates a Google Cloud Batch job
  template that works with other Toolkit modules.
* **[batch-login-node]** ![core-badge] : Creates a VM that can be used for
  submission of Google Cloud Batch jobs.
* **[gke-cluster]** ![core-badge] ![experimental-badge] : Creates a
  Kubernetes cluster using GKE.
* **[pre-existing-gke-cluster]** ![core-badge] ![experimental-badge] : Retrieves an existing GKE cluster. Substitute for ([gke-cluster]) module.
* **[schedmd-slurm-gcp-v6-controller]** ![core-badge] :
  Creates a Slurm controller node.
* **[schedmd-slurm-gcp-v6-login]** ![core-badge] :
  Creates a Slurm login node.
* **[htcondor-setup]** ![community-badge] ![experimental-badge] : Creates the
  base infrastructure for an HTCondor pool (service accounts and Cloud Storage bucket).
* **[htcondor-pool-secrets]** ![community-badge] ![experimental-badge] : Creates
  and manages access to the secrets necessary for secure operation of an
  HTCondor pool.
* **[htcondor-access-point]** ![community-badge] ![experimental-badge] : Creates
  a regional instance group managing a highly available HTCondor access point
  (login node).
* **[htcondor-central-manager]** ![community-badge] ![experimental-badge] :
  Creates a Managed Instance Group running a highly available HTCondor central
  manager.
* **[htcondor-service-accounts]** ![community-badge] ![experimental-badge] :
  Creates the default service accounts and IAM roles for an HTCondor pool.
* **[ocs-qmaster]** ![community-badge] ![experimental-badge] : Creates the
  qmaster host of an Open Cluster Scheduler cluster, which installs the
  scheduler and lets execution hosts register themselves.
* **[slinky]** ![community-badge] ![experimental-badge] : Installs the
  [Slinky](https://slinky.ai) Slurm operator and deploys a Slurm cluster with a
  login node on GKE.

[batch-job-template]: ../modules/scheduler/batch-job-template/README.md
[batch-login-node]: ../modules/scheduler/batch-login-node/README.md
[gke-cluster]: ../modules/scheduler/gke-cluster/README.md
[pre-existing-gke-cluster]: ../modules/scheduler/pre-existing-gke-cluster/README.md
[htcondor-setup]: ../community/modules/scheduler/htcondor-setup/README.md
[htcondor-pool-secrets]: ../community/modules/scheduler/htcondor-pool-secrets/README.md
[htcondor-access-point]: ../community/modules/scheduler/htcondor-access-point/README.md
[schedmd-slurm-gcp-v6-controller]: ../community/modules/scheduler/schedmd-slurm-gcp-v6-controller/README.md
[schedmd-slurm-gcp-v6-login]: ../community/modules/scheduler/schedmd-slurm-gcp-v6-login/README.md
[htcondor-central-manager]: ../community/modules/scheduler/htcondor-central-manager/README.md
[htcondor-service-accounts]: ../community/modules/scheduler/htcondor-service-accounts/README.md
[ocs-qmaster]: ../community/modules/scheduler/ocs-qmaster/README.md
[slinky]: ../community/modules/scheduler/slinky/README.md

### Scripts

* **[startup-script]** ![core-badge] : Creates a customizable startup script
  that can be fed into compute VMs.
* **[windows-startup-script]** ![community-badge] ![experimental-badge]: Creates
  Windows PowerShell (PS1) scripts that can be used to customize Windows VMs
  and VM images.
* **[htcondor-install]** ![community-badge] ![experimental-badge] : Creates
  a startup script to install HTCondor and exports a list of required APIs
* **[ramble-execute]** ![community-badge] ![experimental-badge] : Creates a
  startup script to execute
  [Ramble](https://github.com/Ramble-Project/ramble) commands on a target
  VM
* **[ramble-setup]** ![community-badge] ![experimental-badge] : Creates a
  startup script to install
  [Ramble](https://github.com/Ramble-Project/ramble) on an instance or a
  slurm login or controller.
* **[spack-setup]** ![community-badge] ![experimental-badge] : Creates a startup
  script to install [Spack](https://github.com/spack/spack) on an instance or a
  slurm login or controller.
* **[spack-execute]** ![community-badge] ![experimental-badge] : Defines a
  software build using [Spack](https://github.com/spack/spack).
* **[wait-for-startup]** ![community-badge] ![experimental-badge] : Waits for
  successful completion of a startup script on a compute VM.
* **[gcloud]** ![community-badge] ![experimental-badge] : Executes arbitrary `gcloud` commands with create/destroy lifecycle.
* **[gke-backend-fetcher]** ![community-badge] ![experimental-badge] : Fetches the BackendService associated with a GKE Ingress service.
* **[spanner-migrations-runner]** ![community-badge] ![experimental-badge] : Runs Spanner DDL migrations from a specified directory.

[startup-script]: scripts/startup-script/README.md
[windows-startup-script]: ../community/modules/scripts/windows-startup-script/README.md
[htcondor-install]: ../community/modules/scripts/htcondor-install/README.md
[ramble-execute]: ../community/modules/scripts/ramble-execute/README.md
[ramble-setup]: ../community/modules/scripts/ramble-setup/README.md
[spack-setup]: ../community/modules/scripts/spack-setup/README.md
[spack-execute]: ../community/modules/scripts/spack-execute/README.md
[wait-for-startup]: ../community/modules/scripts/wait-for-startup/README.md
[gcloud]: ../community/modules/scripts/gcloud/README.md
[gke-backend-fetcher]: ../community/modules/scripts/gke-backend-fetcher/README.md
[spanner-migrations-runner]: ../community/modules/scripts/spanner-migrations-runner/README.md

### Security

* **[kubernetes-secret]** ![core-badge] : Creates a Kubernetes secret in a specified namespace on a given GKE cluster.
* **[kms-key]** ![community-badge] ![experimental-badge] : Creates a Cloud KMS
  key ring and symmetric CryptoKey for customer-managed encryption (CMEK).
  Supports keys co-located with the workload or held in a dedicated key project.
* **[kms-key-iam]** ![community-badge] ![experimental-badge] : Grants key-level
  encrypt/decrypt access on a CryptoKey to the service agents that encrypt with
  it. CMEK consumers should `use` this module, so they are ordered behind the
  grants rather than merely behind the key.
* **[pre-existing-kms-key]** ![community-badge] ![experimental-badge] : Looks up
  a CryptoKey that already exists, for keys owned by a security team or created
  outside Terraform. Interchangeable with kms-key downstream.

[kubernetes-secret]: security/kubernetes-secret/README.md
[kms-key]: ../community/modules/security/kms-key/README.md
[kms-key-iam]: ../community/modules/security/kms-key-iam/README.md
[pre-existing-kms-key]: ../community/modules/security/pre-existing-kms-key/README.md

## Module Fields

### ID (Required)

The `id` field is used to uniquely identify and reference a defined module.
ID's are used in [variables](../examples/README.md#variables-expressions-and-functions) and become the
name of each module when writing the terraform `main.tf` file. They are also
used in the [use](#use-optional) and [outputs](#outputs-optional) lists
described below.

For terraform modules, the ID will be rendered into the terraform module label
at the top level main.tf file.

### Source (Required)

The source is a path or URL that points to the source files for Packer or
Terraform modules. A source can either be a filesystem path or a URL to a git
repository:

* Filesystem paths
  * modules embedded in the `gcluster` executable
  * modules in the local filesystem
* Remote modules using [Terraform URL syntax](https://developer.hashicorp.com/terraform/language/modules/sources)
  * Hosted on [GitHub](https://developer.hashicorp.com/terraform/language/modules/sources#github)
  * Google Cloud Storage [Buckets](https://developer.hashicorp.com/terraform/language/modules/sources#gcs-bucket)
  * Generic [git repositories](https://developer.hashicorp.com/terraform/language/modules/sources#generic-git-repository)

  when modules are in a subdirectory of the git repository, a special
  double-slash `//` notation can be required as described below

An important distinction is that those URLs are natively supported by Terraform so
they are not copied to your deployment directory. Packer does not have native
support for git-hosted modules so the Toolkit will copy these modules into the
deployment folder on your behalf.

#### Embedded Modules

Embedded modules are added to the gcluster binary during compilation and cannot
be edited. To refer to embedded modules, set the source path to
`modules/<<MODULE_PATH>>` or `community/modules/<<MODULE_PATH>>`.

The paths match the modules in the repository structure for [core modules](./)
and [community modules](../community/modules/). Because the modules are embedded
during compilation, your local copies may differ unless you recompile gcluster.

For example, this example snippet uses the embedded pre-existing-vpc module:

```yaml
  - id: network1
    source: modules/network/pre-existing-vpc
```

#### Local Modules

Local modules point to a module in the file system and can easily be edited.
They are very useful during module development. To use a local module, set
the source to a path starting with `/`, `./`, or `../`. For instance, the
following module definition refers the local pre-existing-vpc modules.

```yaml
  - id: network1
    source: ./modules/network/pre-existing-vpc
```

> **_NOTE:_** Relative paths (beginning with `.` or `..` must be relative to the
> working directory from which `gcluster` is executed. This example would have to be
> run from a local copy of the Cluster Toolkit repository. An alternative is to use
> absolute paths to modules.

#### GitHub-hosted Modules and Packages

To use a Terraform module available on GitHub, set the source to a path starting
with `github.com` (HTTPS) or `git@github.com` (SSH). For instance, the following
module definition sources the Toolkit vpc module:

```yaml
  - id: network1
    source: github.com/GoogleCloudPlatform/hpc-toolkit//modules/network/vpc
```

This example uses the [double-slash notation][tfsubdir] (`//`) to indicate that
the Toolkit is a "package" of multiple modules whose root directory is the root
of the git repository. The remainder of the path indicates the sub-directory of
the vpc module.

The example above uses the default `main` branch of the Toolkit. Specific
[revisions][tfrev] can be selected with any valid [git reference][gitref].
(git branch, commit hash or tag). If the git reference is a tag or branch, we
recommend setting `&depth=1` to reduce the data transferred over the network.
This option cannot be set when the reference is a commit hash. The following
examples select the vpc module on the active `develop` branch and also an older
release of the filestore module:

```yaml
  - id: network1
    source: github.com/GoogleCloudPlatform/hpc-toolkit//modules/network/vpc?ref=develop
  # ...
  - id: homefs
    source: github.com/GoogleCloudPlatform/hpc-toolkit//modules/file-system/filestore?ref=v1.22.1&depth=1
```

Because Terraform modules natively support this syntax, gcluster will not copy
GitHub-hosted modules into your deployment folder. Terraform will download them
into a hidden folder when you run `terraform init`.

[tfrev]: https://www.terraform.io/language/modules/sources#selecting-a-revision
[gitref]: https://git-scm.com/book/en/v2/Git-Tools-Revision-Selection#_single_revisions
[tfsubdir]: https://www.terraform.io/language/modules/sources#modules-in-package-sub-directories

##### GitHub-hosted Packer modules

Packer does not natively support GitHub-hosted modules so `gcluster create` will
copy modules into your deployment folder.

If the module uses `//` package notation, `gcluster create` will copy the entire
repository to the module path: `deployment_name/group_name/module_id`. However,
when `gcluster deploy` is invoked, it will run Packer from the subdirectory
`deployment_name/group_name/module_id/subdirectory/after/double_slash`.

If the module does not use `//` package notation, `gcluster create` will copy
only the final directory in the path to `deployment_name/group_name/module_id`.

In all cases, `gcluster create` will remove the `.git` directory from the packer
module to ensure that you can manage the entire deployment directory with its
own git versioning.

##### GitHub over SSH

Get module from GitHub over SSH:

```yaml
  - id: network1
    source: git@github.com:GoogleCloudPlatform/hpc-toolkit.git//modules/network/vpc
```

Specific versions can be selected as for HTTPS:

```yaml
  - id: network1
    source: git@github.com:GoogleCloudPlatform/hpc-toolkit.git//modules/network/vpc?ref=v1.22.1&depth=1
```

##### Generic Git Modules

To use a Terraform module available in a non-GitHub git repository such as
gitlab, set the source to a path starting `git::`. Two Standard git protocols
are supported, `git::https://` for HTTPS or `git::git@github.com` for SSH.

Additional formatting and features after `git::` are identical to that of the
[GitHub Modules](#github-hosted-modules-and-packages) described above.

#### Google Cloud Storage Modules

To use a Terraform module available in a Google Cloud Storage bucket, set the source
to a URL with the special `gcs::` prefix, followed by a [GCS bucket object URL](https://cloud.google.com/storage/docs/request-endpoints#typical).

For example:  `gcs::https://www.googleapis.com/storage/v1/BUCKET_NAME/PATH_TO_MODULE`

### Kind (May be Required)

`kind` refers to the way in which a module is deployed. Currently, `kind` can be
either `terraform` or `packer`. It must be specified for modules of type
`packer`. If omitted, it will default to `terraform`.

### Settings (May Be Required)

The settings field is a map that supplies any user-defined variables for each
module. Settings values can be simple strings, numbers or booleans, but can
also support complex data types like maps and lists of variable depth. These
settings will become the values for the variables defined in either the
`variables.tf` file for Terraform or `variable.pkr.hcl` file for Packer.

For some modules, there are mandatory variables that must be set,
therefore `settings` is a required field in that case. In many situations, a
combination of sensible defaults, deployment variables and used modules can
populated all required settings and therefore the settings field can be omitted.

### Use (Optional)

The `use` field is a powerful way of linking a module to one or more other
modules. When a module "uses" another module, the outputs of the used
module are compared to the settings of the current module. If they have
matching names and the setting has no explicit value, then it will be set to
the used module's output. For example, see the following blueprint snippet:

```yaml
modules:
- id: network1
  source: modules/network/vpc

- id: workstation
  source: modules/compute/vm-instance
  use: [network1]
  settings:
    # ...
```

In this snippet, the VM instance `workstation` uses the outputs of vpc
`network1`.

In this case both `network_self_link` and `subnetwork_self_link` in the
[workstation settings](compute/vm-instance/README.md#inputs) will be set
to `$(network1.network_self_link)` and `$(network1.subnetwork_self_link)` which
refer to the [network1 outputs](network/vpc/README.md#outputs)
of the same names.

The order of precedence that `gcluster` uses in determining when to infer a setting
value is in the following priority order:

1. Explicitly set in the blueprint using the `settings` field
1. Output from a used module, taken in the order provided in the `use` list
1. Deployment variable (`vars`) of the same name
1. Default value for the setting

> **_NOTE:_** See the
> [network storage documentation](./../docs/network_storage.md) for more
> information about mounting network storage file systems via the `use` field.

### Outputs (Optional)

The `outputs` field adds the output of individual Terraform modules to the
output of its deployment group. This enables the value to be available via
`terraform output`. This can useful for displaying the IP of a login node or
printing instructions on how to use a module, as we have in the
[monitoring dashboard module](monitoring/dashboard/README.md#outputs).

The outputs field is a lists that it can be in either of two formats: a string
equal to the name of the module output, or a map specifying the `name`,
`description`, and whether the value is `sensitive` and should be suppressed
from the standard output of Terraform commands. If the underlying Terraform
module already declares an output with `sensitive = true`, `gcluster` inherits
that setting automatically (including for string entries) and does not clear it
when `sensitive: false` is specified; read those values with
`terraform -chdir=<deployment_dir>/<group> output <output>_<module_id>` (or add
`-raw` for string values). An example is shown below
that displays the internal and public IP addresses of a VM created by the
vm-instance module:

```yaml
  - id: vm
    source: modules/compute/vm-instance
    use:
    - network1
    settings:
      machine_type: n2d-standard-2
    outputs:
    - internal_ip
    - name: external_ip
      description: "External IP of VM"
      sensitive: true
```

The outputs shown after running Terraform apply will resemble:

```text
Apply complete! Resources: 7 added, 0 changed, 0 destroyed.

Outputs:

external_ip_vm = <sensitive>
internal_ip_vm = [
  "10.128.0.19",
]
```

### Reconfigure Ignores (Optional)

The `reconfigure_ignores` field (`map[string][]string`) specifies Terraform
resource attributes to add to or subtract from `lifecycle.ignore_changes` via an automatically
generated `override.tf.json` file in the deployment directory. Keys can be a
resource type (e.g. `google_compute_instance`, applying to all resources of that
type in the module) or a specific `type.name` address (e.g.
`google_compute_instance.controller`), and values are lists of attribute names
to ignore across subsequent `gcluster deploy` re-runs, or prefixed with `-`
(e.g. `"-node_config[0].labels"`) to selectively un-ignore attributes hardcoded
in module defaults (the keyword `"all"` is not supported). `reconfigure_ignores`
is supported on local and embedded `terraform` modules only:

```yaml
  - id: workstation
    source: modules/compute/vm-instance
    use: [network1]
    reconfigure_ignores:
      google_compute_instance:
      - metadata
      - boot_disk
```

### Required Services (APIs) (optional)

Each Toolkit module depends upon Google Cloud services ("APIs") being enabled
in the project used by the AI/ML and HPC environment. For example, the [creation of
VMs](compute/vm-instance/) requires the Compute Engine API
(compute.googleapis.com). The [startup-script](scripts/startup-script/) module
requires the Cloud Storage API (storage.googleapis.com) for storage of the
scripts themselves. Each module included in the Toolkit source code describes
its required APIs internally. The Toolkit will merge the requirements from all
modules and [automatically validate](../README.md#blueprint-validation) that all
APIs are enabled in the project specified by `$(vars.project_id)`.

## Common Settings

The following common naming conventions should be used to decrease the verbosity
needed to define a blueprint. This is intentional to allow multiple
modules to share inferred settings from deployment variables or from other
modules listed under the `use` field.

For example, if all modules are to be created in a single region, that region
can be defined as a deployment variable named `region`, which is shared between
all modules without an explicit setting. Similarly, if many modules need to be
connected to the same VPC network, they all can add the vpc module ID to their
`use` list so that `network_self_link` would be inferred from that vpc module rather
than having to set it manually.

* **project_id**: The GCP project ID in which to create the GCP resources.
* **deployment_name**: The name of the current deployment of a blueprint. This
  can help to avoid naming conflicts of modules when multiple deployments are
  created from the same blueprint.
* **region**: The GCP
  [region](https://cloud.google.com/compute/docs/regions-zones) the module
  will be created in.
* **zone**: The GCP [zone](https://cloud.google.com/compute/docs/regions-zones)
  the module will be created in.
* **labels**:
  [Labels](https://cloud.google.com/resource-manager/docs/creating-managing-labels)
  added to the module. In order to include any module in advanced
  monitoring, labels must be exposed. We strongly recommend that all modules
  expose this variable.

## Writing Custom Cluster Toolkit Modules

Modules are flexible by design, however we define some [best practices](../docs/module-guidelines.md) when
creating a new module meant to be used with the Cluster Toolkit.
