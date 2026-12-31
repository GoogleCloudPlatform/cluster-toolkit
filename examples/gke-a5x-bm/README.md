# GKE A5X Bare Metal cluster with Cluster Toolkit

This blueprint creates a GKE cluster with A5X Bare Metal nodes (`a5x-highgpu-4g-metal`: 4 × NVIDIA VR200 GPUs per node, NVLink domains of up to 18 nodes / 72 GPUs) using [Cluster Toolkit](https://docs.cloud.google.com/cluster-toolkit/docs/overview).

The blueprint creates:

* A VPC with Cloud NAT for the node network (`eth0`).
* Service accounts for the nodes and for workloads (Workload Identity).
* A GKE cluster (Dataplane V2, RAPID release channel) with a system node pool. A maintenance exclusion blocks minor and node upgrades until end of support; nodes are upgraded only when you choose.
* A workload policy for a 1x72 GPU topology, and one or more A5X node pools that use the A5X reservation, pinned to reservation sub-blocks.
* A5X nodes on the standard GKE COS image (`COS_CONTAINERD`); GKE installs the NVIDIA driver and IMEX.
* The NVIDIA DRA driver (ComputeDomains for multi-node NVLink) with its pod quota, JobSet and Kueue.
* RDMA (`enable_dranet: true`, the default): the GKE accelerator network profile and GKE-managed DRANET for the 8 ConnectX-9 RDMA NICs, plus asapd-lite, l3d-lite and the `all-mrdma` ResourceClaimTemplate. See [RDMA](#rdma).
* GPUDirect Storage (`enable_gds: true`, the default): enables `nvidia_fs` and exposes `/dev/nvidia-fs*` devices to GPU pods for remote/RDMA storage. See [GPUDirect Storage](#gpudirect-storage).
* Cloud Storage buckets mounted through GCS FUSE, and the matching persistent volumes.
* Two job templates: `nvidia-smi` on each node, and a fio storage benchmark.

## Before you begin

1. A Google Cloud project with billing enabled, and these APIs enabled:

    ```bash
    gcloud services enable compute.googleapis.com container.googleapis.com \
      iam.googleapis.com storage.googleapis.com --project=PROJECT_ID
    ```

2. Permissions for the user running `gcluster` to create networks, GKE clusters, service accounts and their IAM bindings, and Cloud Storage buckets: for example `roles/owner`, or `roles/compute.admin`, `roles/container.admin`, `roles/iam.serviceAccountAdmin`, `roles/iam.serviceAccountUser`, `roles/resourcemanager.projectIamAdmin` and `roles/storage.admin`. Listing reservation sub-blocks needs `roles/compute.viewer` on the reservation's project.
3. Tools required: `gcloud`, `kubectl` and Terraform (version 1.12.2 or later). To build Cluster Toolkit from the repository instead of using the release bundle, you also need Go (version 1.26.11 or later) and `make`. [Cloud Shell](https://docs.cloud.google.com/shell/docs/launching-cloud-shell) has all of them; for another environment, see [install dependencies](https://docs.cloud.google.com/cluster-toolkit/docs/setup/install-dependencies).
4. From your account team:
   * allowlisting for the A5X machine type, and an A5X reservation;
   * access to a GKE version that supports A5X: 1.37.4-gke.1361000 or later.

## Get Cluster Toolkit

Download a Cluster Toolkit release bundle that includes this version of the blueprint (standard GKE image, RDMA, GPUDirect Storage): the first release after v1.111.0. Release v1.111.0 omits `enable_gds`, and releases v1.109.0 and v1.110.0 use the earlier custom-image version.

```bash
OS=linux        # or mac
ARCH=amd64      # or arm64
VERSION=<release_version>   # a release after v1.111.0
curl -LO https://github.com/GoogleCloudPlatform/cluster-toolkit/releases/download/${VERSION}/gcluster_bundle_${OS}_${ARCH}.tgz
mkdir -p cluster-toolkit
tar -xzf gcluster_bundle_${OS}_${ARCH}.tgz -C cluster-toolkit
cd cluster-toolkit
./gcluster --version
```

Run the remaining commands from the `cluster-toolkit` folder. New releases are published every two weeks on the [Releases page](https://github.com/GoogleCloudPlatform/cluster-toolkit/releases).

To use the repository instead of the release bundle, clone it and build `gcluster` (requires Go and `make`):

```bash
git clone https://github.com/GoogleCloudPlatform/cluster-toolkit.git
cd cluster-toolkit
make
./gcluster --version
```

## Create the cluster

1. Create a Cloud Storage bucket for the Terraform state:

    ```bash
    gcloud storage buckets create gs://BUCKET_NAME \
        --default-storage-class=STANDARD \
        --project=PROJECT_ID \
        --location=COMPUTE_REGION_TERRAFORM_STATE \
        --uniform-bucket-level-access \
        --public-access-prevention
    gcloud storage buckets update gs://BUCKET_NAME --versioning
    ```

2. Fill in `gke-a5x-bm-deployment.yaml`:

    ```yaml
    terraform_backend_defaults:
      type: gcs
      configuration:
        bucket: BUCKET_NAME
    vars:
      project_id: PROJECT_ID
      deployment_name: DEPLOYMENT_NAME   # 6-30 characters; also the cluster name
      region: COMPUTE_REGION             # region of the reservation
      zone: ZONE                         # zone of the reservation
      static_node_count: 18              # nodes per node pool, 18 or fewer
      num_node_pools: 1                  # one node pool per sub-block
      authorized_cidr: IP_ADDRESS/32     # must include the machine running gcluster
      reservation: RESERVATION_NAME      # bare reservation name
      reservation_project_id: PROJECT_ID # owner project if the reservation is shared
      pin_to_subblocks: true             # gcluster picks free sub-blocks and saves them below
      reservation_subblocks: {}          # sub-block map; leave empty on the first deploy
      version_prefix: "GKE_VERSION"      # RAPID version, 1.37.4-gke.1361000 or later
      enable_dranet: true                # RDMA over the 8 ConnectX-9 NICs (see RDMA); false: eth0 only
      enable_gds: true                   # GPUDirect Storage (/dev/nvidia-fs*); false: disabled
    ```

3. Deploy:

    ```bash
    gcloud auth application-default login
    ./gcluster deploy -d \
      examples/gke-a5x-bm/gke-a5x-bm-deployment.yaml \
      examples/gke-a5x-bm/gke-a5x-bm.yaml
    ```

    Confirm the sub-block proposal if asked, then select **(A)pply**. The output shows the credentials command and the generated job files: `DEPLOYMENT_NAME/primary/run-nvidia-smi-*.yaml` and `DEPLOYMENT_NAME/primary/storage-fio-job-*.yaml`.

To resize later, change `static_node_count` and run `./gcluster deploy` again. The node pool is resized in place.

### Sub-block pinning

A sub-block is one rack: 18 hosts, one NVLink domain. With `pin_to_subblocks: true`, each A5X node pool is pinned to its own sub-block (`num_node_pools` = number of sub-blocks). On the first deploy, `gcluster`:

1. lists the sub-blocks of your reservation;
2. proposes free ones (`HEALTHY` first, then `DEGRADED` with a warning);
3. asks before saving them to the deployment file (keeping a timestamped backup).

Later deploys reuse the saved map, so node pools don't move.

```text
module "a5x-pool": proposed sub-block map (1 new):
  reservation_subblocks:
    "01-0001": RESERVATION/reservationBlocks/RESERVATION-block-0001/reservationSubBlocks/RESERVATION-block-0001-subblock-0001  # new
Save these sub-blocks for module "a5x-pool" to examples/gke-a5x-bm/gke-a5x-bm-deployment.yaml? [y/n]
```

* Node pools are named `a5x-sb-BB-SSSS`, for example `a5x-sb-01-0001`.
* A sub-block is free only if none of its hosts are in use. `DEGRADED` means some hosts may be unhealthy, so the node pool may get fewer nodes, or nodes with broken NVLink.
* To move a node pool to another sub-block, delete its entry from `reservation_subblocks` and deploy again. The node pool is replaced.

## Advanced settings

Set these in `vars` in `gke-a5x-bm.yaml`, or override them in the deployment file.

* `version_prefix`: the GKE version for the cluster and A5X nodes. It must be a version offered in the RAPID channel, 1.37.4-gke.1361000 or later: its COS image has the NVIDIA driver, IMEX for VR200, and GPUDirect Storage support.
* `gpu_driver_version` (default `LATEST`): the NVIDIA driver that GKE installs on the A5X nodes (`LATEST` or `DEFAULT`).
* `release_channel` (default `RAPID`): the cluster's release channel. New GKE 1.37 patches for A5X reach RAPID first.
* `ignore_node_count_changes` (default `true`): keeps A5X node pool size changes made outside Terraform (for example with `gcloud` or an autoscaling controller). Changing `static_node_count` still resizes the node pool. Set `false` to reset the size to `static_node_count` on every deploy.
* Boot disk sizes: `system_node_pool_disk_size_gb` (200) and `a5x_node_pool_disk_size_gb` (400).
* Upgrades: node auto-upgrade and auto-repair are on for the A5X node pool (GKE requires auto-upgrade on release-channel clusters). A cluster maintenance exclusion (`NO_MINOR_OR_NODE_UPGRADES`, until end of support) keeps GKE from upgrading the nodes on its own; upgrade them yourself when you choose.

### RDMA

With `enable_dranet: true` (the default), the A5X node pools get the GKE accelerator network profile (`auto`) and GKE-managed DRANET, and the blueprint applies:

* `asapd-lite.yaml`: a DaemonSet that sets up the ConnectX-9 RDMA virtual functions and their IPv6 addresses on each A5X node;
* `l3d-lite.yaml`: a DaemonSet that probes the RDMA network;
* `all-mrdma-claim-template.yaml`: the `all-mrdma` ResourceClaimTemplate, which gives a pod the 8 RDMA interfaces of its node (`mrdma.google.com`, IPVLAN).

RDMA workloads claim `all-mrdma` in `resourceClaims`; see the [RDMA NCCL tests](#rdma-tests). Inside one NVLink domain (rack), NCCL sends traffic between nodes over multi-node NVLink; between NVLink domains, it uses RDMA. Set `enable_dranet: false` for `eth0` only, for example if your project has no RDMA network profile; workloads then stay within one rack.

### GPUDirect Storage

With `enable_gds: true` (the default), `a5x-pool` sets the `cloud.google.com/gke-gpudirect-storage=true` node label so GKE installs the `nvidia_fs` kernel module and mounts `/dev/nvidia-fs*` into unprivileged GPU pods (`1.37.4-gke.1361000` or later). GPUDirect Storage on A5X applies to remote/RDMA storage rather than the 4 local ephemeral SSDs (`local_ssd_count_ephemeral_storage: 4`).

> [!NOTE]
> Changing `enable_gds` on an existing node pool updates the node label in place, but `nvidia_fs` installation runs only when nodes are created. Recreate the node pool nodes if you toggle `enable_gds` after initial deployment.

### Day-2 node pool labels

The blueprint un-ignores node pool labels (`"-node_config[0].labels"` under `reconfigure_ignores`), allowing Day-2 label updates defined in `kubernetes_labels` to take effect in-place on the next `gcluster deploy`.

> [!NOTE]
> Because labels are actively managed by Terraform rather than ignored, any labels added directly to the node pool outside Terraform (such as via `gcloud container node-pools update --node-labels` or the Google Cloud Console) will be reconciled back to what the blueprint specifies. If you prefer to manage labels outside of Terraform and ignore external drift, remove `"-node_config[0].labels"` from `reconfigure_ignores` in `gke-a5x-bm.yaml`.

## Upgrade from the custom node image

Earlier versions of this blueprint used a custom node image (`CUSTOM_CONTAINERD`) with the NVIDIA driver preloaded, and installed the driver with a DaemonSet. A5X node pools on the custom image can't be converted in place to the standard GKE image (`COS_CONTAINERD`), so the A5X nodes must be recreated, on GKE 1.37.4-gke.1361000 or later.

> [!WARNING]
> Recreating A5X nodes erases their Local SSD. Copy checkpoints and data you need to Cloud Storage first.

Running `./gcluster deploy` with this version of the blueprint on an existing custom-image deployment isn't supported. The `gke-cluster` module doesn't change the GKE version of an existing cluster, so the A5X node pools would be recreated on the old GKE version, which doesn't support the standard image on A5X. This version also changes other defaults: `release_channel` is `RAPID` (was `UNSPECIFIED`) and `enable_dranet` is `true` (was `false`).

Use one of these paths instead:

* **New deployment:** create a cluster with this version of the blueprint and a new `deployment_name`, as in [Create the cluster](#create-the-cluster). Make sure the firmware and driver maintenance for GKE 1.37 has finished on your A5X racks first. If the new cluster uses the same racks as the old one, free them first: back up your data, then destroy the old deployment with the Cluster Toolkit version that created it.
* **Existing cluster:** upgrade it with the manual steps from your account team (GKE control plane upgrade to 1.37.4-gke.1361000 or later, then A5X node pool recreation on `COS_CONTAINERD`). After a manual upgrade, don't run `./gcluster deploy` for that deployment from the earlier Cluster Toolkit version: it would try to change the cluster back to the earlier configuration.

## Verify the cluster

1. Get credentials:

    ```bash
    gcloud container clusters get-credentials DEPLOYMENT_NAME --location=COMPUTE_REGION
    ```

2. Nodes are `Ready` with 4 GPUs, on the expected sub-block:

    ```bash
    kubectl get nodes -l cloud.google.com/gke-accelerator=nvidia-vr200 \
      -o custom-columns='NAME:.metadata.name,READY:.status.conditions[?(@.type=="Ready")].status,GPU:.status.allocatable.nvidia\.com/gpu,EPHEMERAL:.status.capacity.ephemeral-storage,POOL:.metadata.labels.cloud\.google\.com/gke-nodepool,SUBBLOCK:.metadata.labels.cloud\.google\.com/gce-topology-subblock'
    ```

    All nodes of a pinned node pool show the same `SUBBLOCK`. `EPHEMERAL` is about 46 TiB: the 4 local SSDs back ephemeral storage.

3. GKE installed the NVIDIA driver on every A5X node:

    ```bash
    kubectl get pods -n kube-system -l k8s-app=nvidia-gpu-device-plugin -o wide
    kubectl logs -n kube-system -l k8s-app=nvidia-gpu-device-plugin -c nvidia-driver-installer --tail=-1 --prefix | grep -i "620.70"
    ```

    One `nvidia-gpu-device-plugin` pod per A5X node is `Running`, and the driver installer logs show driver 620.70.10.

4. Every node can join multi-node NVLink:

    ```bash
    kubectl get pods -n nvidia-dra-driver-gpu
    kubectl get resourceslices -o custom-columns='DRIVER:.spec.driver,NODE:.spec.nodeName' | grep compute-domain
    ```

    All `nvidia-dra-driver-gpu-kubelet-plugin-*` pods are `Running`, with one `compute-domain.nvidia.com` slice per A5X node.

5. `nvidia-smi` on every node (replace `SUFFIX`):

    ```bash
    kubectl create -f DEPLOYMENT_NAME/primary/run-nvidia-smi-SUFFIX.yaml
    kubectl wait --for=condition=complete job/run-nvidia-smi-SUFFIX --timeout=300s
    kubectl logs -l job-name=run-nvidia-smi-SUFFIX --tail=-1 --prefix
    kubectl delete job run-nvidia-smi-SUFFIX
    ```

    Each pod lists 4 GPUs with `0MiB / 286524MiB`.

6. CUDA test with `a5x-cuda-test.yaml` (one pod on one A5X node):

    ```bash
    kubectl apply -f examples/gke-a5x-bm/a5x-cuda-test.yaml
    kubectl wait --for=jsonpath='{.status.phase}'=Succeeded pod/a5x-cuda-test --timeout=300s
    kubectl logs a5x-cuda-test
    kubectl delete -f examples/gke-a5x-bm/a5x-cuda-test.yaml
    ```

    Ends with `Test PASSED`.

7. Storage benchmark (one pod on one A5X node):

    ```bash
    kubectl create -f DEPLOYMENT_NAME/primary/storage-fio-job-SUFFIX.yaml
    kubectl wait --for=condition=complete job/storage-fio-job-SUFFIX --timeout=1200s
    kubectl logs -l job-name=storage-fio-job-SUFFIX -c storage-fio-job-container --tail=-1 | grep -E "WRITE:|READ:|Permission"
    kubectl delete job storage-fio-job-SUFFIX
    ```

8. With `enable_dranet: true`, RDMA is set up on every A5X node:

    ```bash
    kubectl get pods -n kube-system -l 'k8s-app in (asapd-lite,l3d-lite)' -o wide
    for p in $(kubectl get pods -n kube-system -l k8s-app=asapd-lite -o name); do
      echo "$p $(kubectl logs -n kube-system "$p" | grep -c 'Dynamically registering')"
    done
    kubectl get resourceclaimtemplates
    kubectl get deviceclass mrdma.google.com
    kubectl get daemonset -n gke-managed-networking-dra-driver networking-dra-driver
    ```

    One `asapd-lite` and one `l3d-lite` pod per A5X node are `Running`, each `asapd-lite` pod registers 8 RDMA interfaces, the `all-mrdma` template and the `mrdma.google.com` device class exist, and the GKE networking DRA driver has one pod ready per A5X node.

9. With `enable_gds: true`, GPUDirect Storage (`/dev/nvidia-fs*`) is exposed to unprivileged GPU pods:

    ```bash
    kubectl logs -n kube-system -l k8s-app=nvidia-gpu-device-plugin -c nvidia-gpu-device-plugin --max-log-requests=100 --tail=-1 --prefix | grep -i "nvidia-fs"
    kubectl apply -f examples/gke-a5x-bm/a5x-gds-test.yaml
    kubectl wait --for=jsonpath='{.status.phase}'=Succeeded pod/a5x-gds-test --timeout=300s
    kubectl logs a5x-gds-test
    kubectl delete -f examples/gke-a5x-bm/a5x-gds-test.yaml
    ```

    The device plugin logs show `/dev/nvidia-fs0`..`/dev/nvidia-fs15` discovered, and `a5x-gds-test` lists `/dev/nvidia-fs*` inside the unprivileged container.

## Run NCCL tests

The tests use the NCCL test image `us-docker.pkg.dev/gce-ai-infra/gpudirect-gib/nccl-vr200-container:v1.0-2.32.6`, which has NCCL 2.32.6 and nccl-tests built in.

Run one test at a time; each uses all 4 GPUs of a node.

The multi-node tests start `mpirun` over SSH. The test image has no SSH keys, so create a key pair for the tests in a Secret named `nccl-ssh-key`; the multi-node manifests mount it at `/root/.ssh`:

```bash
ssh-keygen -t ed25519 -N "" -f /tmp/nccl_id_ed25519
kubectl create secret generic nccl-ssh-key \
  --from-file=id_ed25519=/tmp/nccl_id_ed25519 \
  --from-file=id_ed25519.pub=/tmp/nccl_id_ed25519.pub \
  --from-file=authorized_keys=/tmp/nccl_id_ed25519.pub
rm -f /tmp/nccl_id_ed25519 /tmp/nccl_id_ed25519.pub
```

### Single node

`nccl-test-single-node.yaml` runs `all_reduce_perf` on the 4 GPUs of one node.

```bash
kubectl apply -f examples/gke-a5x-bm/nccl-test-single-node.yaml
kubectl wait --for=jsonpath='{.status.phase}'=Succeeded pod/nccl-test-single-node --timeout=1200s
kubectl logs nccl-test-single-node | grep -E "nccl-library|^\s+8589934592|Out of bounds|Avg bus"
kubectl delete -f examples/gke-a5x-bm/nccl-test-single-node.yaml
```

Expected: `nccl-library=23206` (NCCL 2.32.6) and `Out of bounds values : 0 OK`.

### Two nodes over multi-node NVLink (ComputeDomain)

`nccl-test-compute-domain.yaml` creates a ComputeDomain over 2 nodes and 2 test pods. Both nodes need a `compute-domain.nvidia.com` slice (verify step 4).

```bash
kubectl apply -f examples/gke-a5x-bm/nccl-test-compute-domain.yaml
kubectl get computedomain nccl-test-compute-domain -o yaml | sed -n '/^status:/,$p'
kubectl logs nccl-test-host-1 | tail -n 3
kubectl logs nccl-test-host-2 | tail -n 3
```

Wait until the ComputeDomain is `Ready` (both nodes, same `cliqueID`) and both pods print `ComputeDomain Template Booted!`. Then run all-reduce (or `all_gather_perf`):

```bash
kubectl exec nccl-test-host-1 -- bash -c '
set -eo pipefail
mpirun --allow-run-as-root \
  --hostfile /tmp/hostfile --bind-to none \
  --mca btl self,tcp --mca btl_tcp_if_include eth0 \
  --mca plm_rsh_no_tree_spawn 1 --mca btl_tcp_disable_family 6 \
  --mca plm_rsh_agent "ssh -q -p 222 -o LogLevel=ERROR -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o BatchMode=yes" \
  -x PATH="/var/nccl-tests/build:${PATH}" \
  -x LD_LIBRARY_PATH="/var/nccl/current/lib:/usr/local/cuda-13.5/lib64:/opt/rdma-core/build/lib:/usr/lib/aarch64-linux-gnu:/usr/local/nvidia/lib64:/usr/local/gib/lib64" \
  -x UCX_NET_DEVICES=eth0 \
  -x NCCL_DEBUG=INFO -x NCCL_DEBUG_SUBSYS=INIT \
  -x NCCL_SOCKET_IFNAME=eth0 -x NCCL_IB_DISABLE=1 -x NCCL_MNNVL_ENABLE=1 \
  -x NCCL_NVLINK_UTIL_CENTRIC_SCHED_ENABLE=0 \
  -x HWLOC_COMPONENTS="-pci" \
  all_reduce_perf -b 1K -e 8G -f 2 -g 1 -w 5 -n 50'
kubectl delete -f examples/gke-a5x-bm/nccl-test-compute-domain.yaml
```

Check for `via P2P/MNNVL` and `Out of bounds values : 0 OK`.

### Multiple nodes with JobSet and Kueue

`nccl-jobset-example.yaml` runs `all_gather_perf` as a JobSet submitted to the `a5x` Kueue queue. Kueue admits it only when all worker pods fit in one sub-block. It runs on 2 nodes by default. For another node count (up to 18), change the 4 values marked `# NUM_NODES` in the manifest to that count.

```bash
kubectl create -f examples/gke-a5x-bm/nccl-jobset-example.yaml
kubectl get workloads
kubectl get pods -l jobset.sigs.k8s.io/jobset-name=allgather
```

When the `allgather-worker-0-0-*` pod is `Completed`, check the results:

```bash
HEAD=$(kubectl get pods -l jobset.sigs.k8s.io/jobset-name=allgather,batch.kubernetes.io/job-completion-index=0 -o name)
kubectl logs "$HEAD" | grep -m1 "via P2P/MNNVL"
kubectl logs "$HEAD" | grep -E "^\s+8589934592|Out of bounds|Avg bus"
kubectl delete -f examples/gke-a5x-bm/nccl-jobset-example.yaml --ignore-not-found
```

Check for `via P2P/MNNVL` and `Out of bounds values : 0 OK`.

The manifest creates a ComputeDomain and the JobSet; the delete command removes both. Delete them before running the test again with a different node count.

### RDMA tests

These need `enable_dranet: true` (verify step 8). Each test pod claims the 8 RDMA interfaces of its node (`all-mrdma`) and runs NCCL over RoCE v2 (`NCCL_NET=IB`, `NCCL_IB_HCA==mlx5_0,…,mlx5_7`, IPv6). Inside one NVLink domain, NCCL sets up RDMA but sends the data over multi-node NVLink.

**ComputeDomain:** `nccl-test-compute-domain-rdma.yaml` creates a ComputeDomain over 2 nodes and 2 test pods, spread across NVLink domains when possible.

```bash
kubectl apply -f examples/gke-a5x-bm/nccl-test-compute-domain-rdma.yaml
kubectl logs nccl-xdomain-host-1 | tail -n 1
kubectl logs nccl-xdomain-host-2 | tail -n 1
```

When both pods print `Cross-Domain RDMA Pod Booted!`, run the 4 collectives with the `mpirun` command in the comment at the top of the manifest. The RDMA manifests log at `NCCL_DEBUG=WARN`; to see the transport, replace `-x NCCL_DEBUG` in the `mpirun` command with `-x NCCL_DEBUG=INFO -x NCCL_DEBUG_SUBSYS=INIT,NET`. Then delete the test:

```bash
kubectl delete -f examples/gke-a5x-bm/nccl-test-compute-domain-rdma.yaml
```

Check for `Out of bounds values : 0 OK` for each collective. With `NCCL_DEBUG=INFO`, also check for `NET/IB : Using [0]mlx5_0 … [7]mlx5_7`; inside one rack, the data goes `via P2P/MNNVL`.

To send the traffic between nodes over RDMA inside one rack, also add `-x NCCL_MNNVL_ENABLE=0`. With `NCCL_DEBUG=INFO`, check for `via NET/IB/…/GDRDMA`, and for `Out of bounds values : 0 OK`.

**JobSet and Kueue:** `nccl-jobset-rdma-example.yaml` runs `all_gather_perf` as a JobSet through the `a5x` Kueue queue, with the same RDMA settings. Run it like `nccl-jobset-example.yaml` above, and check the head worker's log for `Out of bounds values : 0 OK`. This manifest logs at `NCCL_DEBUG=WARN`, so the `via P2P/MNNVL` check doesn't apply.

When you finish the NCCL tests, delete the SSH key Secret:

```bash
kubectl delete secret nccl-ssh-key
```

## Known limitations

* Workloads that span racks need `enable_dranet: true`: traffic between NVLink domains goes over the ConnectX-9 RDMA NICs.
* Set `UCX_NET_DEVICES=eth0` and `NCCL_SOCKET_IFNAME=eth0` in your workloads so UCX and NCCL bind to `eth0`; the test manifests already do.
* GPU persistence mode is disabled on A5X nodes.

## Clean up

To avoid recurring charges for the resources, clean up the resources that are provisioned by Cluster Toolkit:

```bash
cd cluster-toolkit
./gcluster destroy DEPLOYMENT_NAME
```

The `training` and `checkpoint` Cloud Storage buckets (`training-DEPLOYMENT_NAME-*` and `checkpoint-DEPLOYMENT_NAME-*`) have `force_destroy: false` to prevent accidental data loss. If you ran `storage-fio-job` or wrote data to either bucket, empty those data buckets (for example with `gcloud storage rm -r 'gs://DATA_BUCKET_NAME/*'`, not the Terraform state `BUCKET_NAME`) before running `./gcluster destroy`. If the workload policy fails to delete on the first attempt (`resourceInUseByAnotherResource`) while GKE finishes removing the node pool's instance group manager, wait a few seconds and re-run `./gcluster destroy DEPLOYMENT_NAME`.
