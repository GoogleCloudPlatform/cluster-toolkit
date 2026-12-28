# Multi-Cluster Slurm with Cloud Bursting on Google Cloud Platform (GCP)

This directory contains the blueprints and deployment instructions for running **Multi-Cluster Slurm with Elastic Cloud Bursting** between two independent projects in standard **Google Cloud Platform (GCP)** using **H4D machine instances with Local SSD** (`h4d-highmem-192-lssd`, mounted at `/mnt/lssd`, with Cloud RDMA).

## Prerequisites & Cost Considerations

* **Two GCP projects** (`<PROJECT_A_ID>` and `<PROJECT_B_ID>`) with the Compute Engine, IAM, and Cloud Storage APIs enabled (`gcloud services enable compute.googleapis.com iam.googleapis.com storage.googleapis.com --project=<PROJECT_ID>` in each project) and quota for `h4d-highmem-192-lssd`, `c3-standard-8`, `c3-standard-4`, and `hyperdisk-balanced` disks in an H4D-capable zone (default: `us-central1-a`).
* **IAM permissions** in **both** Project A and Project B:
  * Infrastructure deployment: Compute Engine, firewall, VPC Network Peering, Cloud Storage, and Service Account User permissions (for example, `roles/compute.networkAdmin`, `roles/compute.securityAdmin`, `roles/compute.instanceAdmin.v1`, `roles/storage.admin`, and `roles/iam.serviceAccountUser`).
  * User SSH & Slurm access: OS Login (`roles/compute.osLogin` or `roles/compute.osAdminLogin`), IAP tunnel access (`roles/iap.tunnelResourceAccessor`), and `roles/iam.serviceAccountUser` (required by OS Login on VMs with an attached service account) in **both** projects so SSH via `--tunnel-through-iap` works and POSIX UIDs/GIDs match across clusters. Both projects must be in the same Google Cloud organization for OS Login POSIX UIDs/GIDs to match; across different organizations, files written to shared `/home` from Burst will have mismatched ownership.
  * Default Compute Engine service account: Both blueprints attach `<PROJECT_NUMBER>-compute@developer.gserviceaccount.com` by default; in projects where default `roles/editor` grants are disabled (`iam.automaticIamGrantsForDefaultServiceAccounts`), grant that service account `roles/compute.instanceAdmin.v1`, `roles/iam.serviceAccountUser`, and `roles/storage.objectViewer` so `resume.py` can launch dynamic H4D nodes and VMs can fetch `startup-script` runners from GCS.
* **Cluster Toolkit (`gcluster`)** built from this repository and `gcloud` authenticated. Run the `./gcluster` commands below from the repository root (`test -x ./gcluster || make`).
* **Cost**: Primary Cluster runs 1 `c3-standard-8` NFS server (2,560 GB Hyperdisk Balanced) and 2 `c3-standard-4` control/login nodes continuously, and scales dynamic `h4d-highmem-192-lssd` compute nodes from `0 -> 4` only while jobs are active (each with local NVMe SSD mounted at `/mnt/lssd` and an intra-cluster Cloud RDMA NIC). Burst Cluster runs 2 `c3-standard-4` control/login nodes continuously and scales dynamic `h4d-highmem-192-lssd` compute nodes from `0 -> 16` only while jobs are active (powered down after `SuspendTime`). You can override `h4d_cluster_size`, `h4d_node_count_dynamic_max`, `h4d_reservation_name`, `h4d_dws_flex_enabled` (see [DWS Flex Start for Slurm](../../../docs/slurm-dws-flex.md)), or `h4d_enable_spot_vm` in either blueprint as needed.

> [!WARNING]
> **Demo-Only Key Distribution**: For simplicity in this example, Primary Cluster copies `/etc/slurm/slurm.key` to `/home/.shared_slurm.key` on the shared NFS server (`community/modules/file-system/nfs-server`, which exports `/exports/home` to `*` with `no_root_squash`; network access is scoped by the VPC firewall rules). Because any VM permitted by the firewall can mount `/exports/home` with root access, treat this key-sharing mechanism as **demo/prototype only**. For production deployments, distribute `slurm.key` via Google Cloud Secret Manager or an out-of-band configuration management system.

---

## 1. Experiment Setup & Architecture

The testbed deploys two autonomous Slurm clusters across two isolated GCP projects connected via VPC Network Peering (all VMs use private IPs with Cloud NAT for outbound traffic and IAP for SSH):

* **Primary Cluster (`primary-cluster`)**: Simulates the **Primary / On-Premises Cluster** in **Project A** (persistent login node, persistent controller, dynamic `0 -> 4` compute nodes by default, and a dedicated Hyperdisk-backed NFS server for `/home`).
* **Burst Cluster (`burst-cluster`)**: Simulates the **Cloud Burst Target** in **Project B** (lightweight login node, lightweight controller, 0 static nodes, and dynamic compute nodes that autoscale from `0 -> 16` on demand).

```text
====================================================================================================
                        PRIMARY CLUSTER: Simulated On-Premises (Project A)
====================================================================================================
  [Project A] (VPC: primary-cluster-net, Subnet: 10.128.0.0/20)
  +---------------------------+                 +-------------------------------------+
  |  Login Node               | --------------> |  Controller Node                    |
  |  (primary-slurm-login-001)|                 |  (primary-controller)               |
  |  User Submission Endpoint |                 |  slurmctld: 6818 | slurmdbd: 6819   |
  +---------------------------+                 +-------------------------------------+
                :                                               |
                : (mounts NFS /home)                            v
                :                               +-------------------------------------+
                :                               |  Dynamic H4D Compute Nodes (0 -> 4, |
                :                               |  /mnt/lssd + RDMA: primary-h4dnodeset)
                v                               +-------------------------------------+
  +-------------------------------------------------------------------+
  |  Dedicated NFS Server (primary-cluster-nfs-nfs-instance, 10.128.x)|
  |  Share: /exports/home -> Mounted at /home                         |
  +-------------------------------------------------------------------+
                ^
                | (VPC Network Peering: peer-a-to-b <---> peer-b-to-a)
================:===================================================================================
                :
                :       BURST CLUSTER: Elastic Cloud Burst Target (Project B)
================:===================================================================================
  [Project B] (VPC: burst-cluster-net, Subnet: 10.130.0.0/20)
  +---------------------------+                 +-------------------------------------+
  |  Login Node               | --------------> |  Controller Node                    |
  |  (burst-slurm-login-001)  |                 |  (burst-controller)                 |
  +---------------------------+                 |  slurmctld: 6818 | slurmdbd: 6819   |
                                                +-------------------------------------+
                                                                |
                                                                | (Dynamic bulkInsert on demand)
                                                                v
                                                +-------------------------------------+
                                                |  Dynamic H4D Nodes (0 -> 16,        |
                                                |  /mnt/lssd + RDMA: burst-burstnodeset)
                                                +-------------------------------------+

====================================================================================================
                              CROSS-CLUSTER CONTROL & DATA LINK
====================================================================================================
  1. Mutual SAuth Trust  : Master /etc/slurm/slurm.key synchronized via shared /home (demo-only)
  2. Cluster Discovery   : Burst sets AccountingStorageExternalHost=<PRIMARY_IP>:6819 to register
                           itself in Primary's slurmdbd (enables -M burst; Burst job records stay
                           in Burst's own slurmdbd)
  3. Shared Home State   : Both clusters mount /exports/home directly from Primary's NFS server
  4. Remote Dispatch     : Jobs submitted on Primary Cluster via 'sbatch -M burst --wrap="hostname"'
====================================================================================================
```

---

## 2. Deployment & Execution Step-by-Step

> [!IMPORTANT]
> **Strict Deployment Order (Primary Cluster before Burst Cluster)**:
> Primary Cluster **must be deployed first and finish Slurm setup** before Burst Cluster's `cluster` group is provisioned.
> Primary Cluster provisions the dedicated NFS server (`primary-cluster-nfs-nfs-instance`) for `/home` and exports `.shared_slurm.key` onto `/home`. Both blueprints use non-overlapping subnets (`10.128.0.0/20` and `10.130.0.0/20` by default, configurable via `primary_subnet_cidr` and `burst_subnet_cidr`; pass the same values to both blueprints). VM names in the commands below (for example, `primary-controller` and `burst-slurm-login-001`) assume the default `slurm_cluster_name` values `primary` and `burst`.

### Step 1: Deploy Primary Cluster (Project A)

Create and deploy Primary Cluster (both `setup` VPC and `cluster` groups):

```bash
./gcluster create community/examples/slurm-hybrid-cloud-burst/primary-cluster.yaml \
  --vars "\
project_id=<PROJECT_A_ID>,\
deployment_name=primary-cluster,\
region=us-central1,\
zone=us-central1-a"
./gcluster deploy primary-cluster --auto-approve
```

---

### Step 2: Extract Primary Cluster NFS Server and Controller IPs

Once Primary Cluster finishes deploying, query the internal IPs of the dedicated NFS server VM (`primary-cluster-nfs-nfs-instance`) and the Controller VM (`primary-controller`):

```bash
NFS_SERVER_IP=$(gcloud compute instances list \
  --project=<PROJECT_A_ID> \
  --filter="name=primary-cluster-nfs-nfs-instance" \
  --format="value(networkInterfaces[0].networkIP)")
echo "Primary Cluster NFS Server IP: ${NFS_SERVER_IP}"

PRIMARY_CTRL_IP=$(gcloud compute instances list \
  --project=<PROJECT_A_ID> \
  --filter="name=primary-controller" \
  --format="value(networkInterfaces[0].networkIP)")
echo "Primary Cluster Controller IP: ${PRIMARY_CTRL_IP}"
```

Before deploying Burst Cluster, confirm that Primary Cluster finished Slurm setup and exported the shared key (Burst's controller setup fails fast if the key is missing):

```bash
gcloud compute ssh primary-controller \
  --zone=us-central1-a \
  --project=<PROJECT_A_ID> \
  --tunnel-through-iap \
  --command='sudo test -s /home/.shared_slurm.key && echo "slurm.key exported"'
```

---

### Step 3: Create Burst Cluster, Peer VPCs, and Deploy Burst Cluster (Project B)

> [!IMPORTANT]
> VPC Network Peering **must be configured in both directions** to become active in Google Cloud. Bi-directional connectivity is mandatory even if jobs are only submitted from Primary Cluster to Burst Cluster, because Burst Cluster nodes must initiate outbound connections to mount Primary Cluster's shared `/home` over NFS, communicate job states, and register Burst Cluster in Primary Cluster's `slurmdbd` (for `-M burst` cross-cluster dispatch).

Create Burst Cluster **once** with the real `nfs_server_ip` and `primary_controller_ip`, then deploy its `setup` VPC group:

```bash
# 1. Create Burst Cluster deployment directory and deploy its VPC (10.130.0.0/20):
./gcluster create community/examples/slurm-hybrid-cloud-burst/burst-cluster.yaml \
  --vars "\
project_id=<PROJECT_B_ID>,\
deployment_name=burst-cluster,\
region=us-central1,\
zone=us-central1-a,\
nfs_server_ip=${NFS_SERVER_IP},\
primary_controller_ip=${PRIMARY_CTRL_IP}"
./gcluster deploy burst-cluster --only setup --auto-approve
```

Next, establish bidirectional VPC Network Peering between Project A and Project B:

```bash
# 2. Establish bidirectional VPC Network Peering:
gcloud compute networks peerings create peer-a-to-b \
  --network=primary-cluster-net \
  --peer-project=<PROJECT_B_ID> \
  --peer-network=burst-cluster-net \
  --project=<PROJECT_A_ID>

gcloud compute networks peerings create peer-b-to-a \
  --network=burst-cluster-net \
  --peer-project=<PROJECT_A_ID> \
  --peer-network=primary-cluster-net \
  --project=<PROJECT_B_ID>
```

After confirming both peering commands succeeded, deploy Burst Cluster's `cluster` group:

```bash
# 3. Deploy Burst Cluster compute, controller, and login infrastructure:
./gcluster deploy burst-cluster --only cluster --auto-approve
```

---

### Step 4: Verify SlurmDBD Auto-Registration on Primary Cluster

In order to submit jobs from Primary Cluster to Burst Cluster, **no explicit manual steps or cross-registration commands are required**. All SlurmDBD registration and inter-cluster cryptographic trust are handled automatically by the cluster blueprints:
* Primary Cluster exports its master `slurm.key` to `/home/.shared_slurm.key` on the shared NFS `/home` directory.
* When Burst Cluster boots, its controller startup script imports `/home/.shared_slurm.key` (which Burst's controller then distributes to its login and compute nodes), and Burst's `slurm.conf` (rendered from the controller's `slurm_conf_template`) includes `AccountingStorageExternalHost=<PRIMARY_CTRL_IP>:6819` from the required `primary_controller_ip` variable.
* Burst Cluster's controller registers itself in Primary Cluster's `slurmdbd` so `-M burst` cross-cluster commands work, while Burst's job accounting records remain in Burst's own `slurmdbd`.

After both clusters finish Slurm initialization (typically 3–5 minutes after deployment), Primary Cluster will see both clusters without any manual intervention.

#### Check Registered Clusters on Primary Cluster Login Node

SSH to `primary-slurm-login-001` via IAP:

```bash
gcloud compute ssh primary-slurm-login-001 \
  --zone=us-central1-a \
  --project=<PROJECT_A_ID> \
  --tunnel-through-iap
```

Inside the session, run:

```bash
sacctmgr list clusters
```

*Example Output (captured from a live two-project deployment):*

```text
   Cluster     ControlHost  ControlPort   RPC     Share GrpJobs       GrpTRES GrpSubmit MaxJobs       MaxTRES MaxSubmit     MaxWall                  QOS   Def QOS
---------- --------------- ------------ ----- --------- ------- ------------- --------- ------- ------------- --------- ----------- -------------------- ---------
     burst      10.130.0.2         6818 11520
   primary      10.128.0.3         6818 11520         1                                                                                           normal
```

Both clusters are registered with their internal `ControlHost` IPs, `SlurmctldPort` (`6818`, default in `schedmd-slurm-gcp-v6-controller`), and Slurm 26.05 RPC version (`11520`), ready for cross-cluster job dispatch.

---

### Step 5: Execute and Monitor Cross-Cluster Bursting Jobs

#### 1. Local Smoke Test on Burst Cluster Login Node

SSH to `burst-slurm-login-001` via IAP to verify partition availability and local provisioning:

```bash
gcloud compute ssh burst-slurm-login-001 \
  --zone=us-central1-a \
  --project=<PROJECT_B_ID> \
  --tunnel-through-iap
```

Inside the session, run:

```bash
sinfo
srun -N1 hostname
```

#### 2. Remote Job Dispatch from Primary Cluster Login Node

SSH to `primary-slurm-login-001` via IAP:

```bash
gcloud compute ssh primary-slurm-login-001 \
  --zone=us-central1-a \
  --project=<PROJECT_A_ID> \
  --tunnel-through-iap
```

##### a. Check Local and Remote Cluster Status

```bash
# Check local cluster partition:
sinfo

# Check remote burst cluster partition:
sinfo -M burst
```

##### b. Submit Batch Job to Dynamically Burst Nodes on Burst Cluster

```bash
cat << 'EOF' > ~/hybrid_test.sh
#!/bin/bash
#SBATCH --job-name=gcp_h4d_burst
#SBATCH --output=/home/%u/gcp_burst_%j.out
#SBATCH --error=/home/%u/gcp_burst_%j.err
#SBATCH --nodes=2
#SBATCH --time=00:10:00

echo "Cluster: $SLURM_CLUSTER_NAME | Job: $SLURM_JOB_ID | Nodes: $SLURM_JOB_NODELIST"
srun bash -c '
  hca=$(ibv_devinfo -l 2>/dev/null | awk "NR==2 {print \$1}")
  rdma_ip=$(ip -o -4 addr show rdma0 2>/dev/null | awk "{print \$4}")
  lssd=$(df -h /mnt/lssd 2>/dev/null | awk "NR==2 {print \$2}")
  echo "$(hostname): HCA=${hca} | RDMA_IP=${rdma_ip} | LSSD=${lssd}"
'
EOF

sbatch -M burst ~/hybrid_test.sh
```

##### c. Monitor Remote Job and Node Lifecycle

```bash
squeue -M burst
```

*Job Lifecycle & Node Provisioning Progression:*
1. **`CF` (Configuring)**: Slurm executes `resume.py`, issuing asynchronous GCE Compute API requests in Project B to dynamically power on `burst-burstnodeset-[0-1]`.
2. **`R` (Running)**: Compute nodes boot, mount Primary Cluster's shared `/home` over VPC peering, execute the job, and write outputs directly to `/home/$USER/gcp_burst_<JOB_ID>.out`.
3. **`CG` (Completing)**: Job finishes and nodes return to `idle`.
4. **`idle~` (Power Down)**: After `SuspendTime` (default 300s of idle time; `SuspendTimeout` bounds how long power-down may take), `suspend.py` issues API deletion calls to delete the VMs, returning idle compute cost to $0.

##### d. Direct Interactive Remote Execution

```bash
srun -M burst -N1 hostname
```

#### 3. Verify Output and Shared Storage Parity

Because Burst compute nodes mount Primary Cluster's `/home` over VPC peering, batch output files written on `burst-burstnodeset-*` appear directly in `/home/$USER` on `primary-slurm-login-001`:

```bash
cat ~/gcp_burst_*.out
```

*Example Output (captured from a live 2-node H4D burst run):*

```text
Cluster: burst | Job: 6 | Nodes: burst-burstnodeset-[2,0]
burst-burstnodeset-2: HCA=irdma0 | RDMA_IP=192.168.128.4/32 | LSSD=3.7T
burst-burstnodeset-0: HCA=irdma0 | RDMA_IP=192.168.128.2/32 | LSSD=3.7T
```

---

## 3. Troubleshooting

* **Burst controller fails setup because Primary Cluster was not ready yet**: If `burst-controller` boots before Primary Cluster finishes exporting `/home/.shared_slurm.key`, its startup script exits non-zero after 60s and marks Slurm setup as failed (check `/var/log/slurm/setup.log` or the VM serial console on `burst-controller`). Rebooting does not retry setup: the Slurm startup script creates `/slurm/slurm_configured_do_not_remove` on first boot and skips setup on later boots. Once `/home/.shared_slurm.key` is present (see the check in Step 2), SSH into `burst-controller` via `--tunnel-through-iap` and re-run setup with `cd / && sudo /slurm/scripts/setup.py`. If more than about 15 minutes have passed, `burst-slurm-login-001` may also have stopped waiting for the controller; re-run the same command there.

---

## 4. Cleanup / Teardown

On `primary-slurm-login-001`, cancel any remaining Burst Cluster jobs and wait until every burst node shows `idle~` (powered down) so `resume.py` is not still creating VMs:

```bash
# 1. Drain Burst Cluster compute nodes (run on primary-slurm-login-001):
scancel -M burst -u "$USER"
sinfo -M burst
```

Then, from your workstation, destroy Burst Cluster, remove the bidirectional VPC peering links, and destroy Primary Cluster:

```bash
# 2. Destroy Burst Cluster compute, controller, and login resources:
./gcluster destroy burst-cluster --only cluster --auto-approve

# 3. Remove bidirectional VPC Network Peering:
gcloud compute networks peerings delete peer-b-to-a \
  --network=burst-cluster-net \
  --project=<PROJECT_B_ID> --quiet
gcloud compute networks peerings delete peer-a-to-b \
  --network=primary-cluster-net \
  --project=<PROJECT_A_ID> --quiet

# 4. Destroy remaining VPC setup groups and Primary Cluster:
./gcluster destroy burst-cluster --only setup --auto-approve
./gcluster destroy primary-cluster --auto-approve
```
