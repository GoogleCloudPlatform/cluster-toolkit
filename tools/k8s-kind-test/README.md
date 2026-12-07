# Hermetic `kind` Kubernetes Integration Test for `gcluster job`

This directory contains a self-contained Kubernetes integration test suite for
`gcluster job` (`submit`, `list`, `inspect`, `logs`, `cancel`) running on a
multi-node [`kind`](https://kind.sigs.k8s.io/) cluster with no GCP project, no
GCP credentials, and no physical TPU hardware.

## Topology

`setup-cluster.sh` provisions a 4-node `kind` cluster (`k8s-e2e`) and a local
plain-HTTP OCI registry (`registry:2` on `127.0.0.1:5001`):

- **1 control-plane node** (tainted as control-plane)
- **1 CPU worker node** (`node.kubernetes.io/instance-type=n2-standard-4`)
- **2 mock TPU worker nodes** (`node.kubernetes.io/instance-type=tpu7x-standard-4t`,
  `tpu.google.com/{type,topology,slice-name,partition-id-*}`,
  taint `google.com/tpu=present:NoSchedule`, and `google.com/tpu=4` advertised
  via the Kubernetes extended-resource node status patch API)
- **TPU Slice & PartitionTree CRDs** (`slices.slice.tpu.google.com/v1alpha1`,
  `partitiontrees.partition.tpu.google.com/v1alpha1`) and mock fixtures
  (`tpu7x`, `v5p`, `v6e`, plus an unready slice)
- **No Kueue** (and no JobSet initially, so Phase A exercises the Tier-3
  `batch/v1` Indexed `Job` fallback before Phase B installs pinned JobSet)

All network downloads happen in `setup-cluster.sh`: upstream images
(`registry:2`, `python:3.12-slim`, and the JobSet controller) are pulled by
digest and mirrored into the local registry, and the SHA256-verified JobSet
manifest is cached under `${XDG_CACHE_HOME:-~/.cache}/gcluster-k8s-kind-test/`.

## What `run-e2e.sh` Verifies

- **Air-gap tripwires:**
  - Prepends a failing `gcloud` stub (`exit 99`) to `PATH`.
  - Routes `HTTP_PROXY`/`HTTPS_PROXY` to a loopback listener that records any
    outbound request (a negative-control `curl` proves it fires). Loopback
    traffic to the `kind` API server and `localhost:5001` is never proxied.
  - Unsets every inherited `GCLUSTER_*` variable, exports
    `GCLUSTER_AIR_GAPPED=true`, and enforces wall-clock bounds on non-blocking
    CLI commands (`<=3s`, `<=5s` for `inspect`).
- **Phase A (Tier-3 `batch/v1` Indexed `Job`, no JobSet / no Kueue):**
  - Mixed CPU + TPU pool ambiguity detection when `--compute-type` is omitted
  - Fail-fast rejection of GKE-only features (`gs://` mounts, `--pathways`),
    unready static slices, and dynamic slicing without JobSet
  - Live multi-host 2-node TPU `batch/v1` Indexed `Job` (`submit`, `list`,
    `logs` across ranks 0 and 1 on distinct TPU nodes, and `cancel` cleaning up
    both the `Job` and its owned headless `Service`)
- **Phase B (Tier-2 `JobSet`, no Kueue):**
  - Dry-run manifest checks for dynamic sub-slice `2x2x1`, multi-slice gang
    annotations, and static `v5p`/`v6e` `Slice` CR reuse
  - Live dynamic TPU `JobSet` admission (`schedulerName: slice-scheduler`),
    `list`, and `cancel`
  - Live static-slice multi-host `JobSet` built via Crane (`--base-image` +
    `--build-context` against the local plain-HTTP registry with
    `GCLUSTER_INSECURE_REGISTRY=true`), verifying relative execution inside
    `/workspace`, `--await-job-completion`, and `logs`
  - `gcluster job inspect -n <name> --show` from a read-only (`chmod 555`)
    working directory falling back to `$HOME/.gcluster/logs/` with zero
    Kueue/GKE errors
  - Live CPU worker `JobSet` proving mixed-pool scheduling isolation

## Not Covered Yet

- JobSet + Kueue in Kubernetes (`k8s`) mode on a generic (non-`tpu-slice`)
  cluster, such as CPU or GPU jobs that should carry the
  `kueue.x-k8s.io/queue-name` label.
- Kueue without JobSet.

JobSet + Kueue on real GKE clusters is covered by the existing Cloud Build PR
tests.

## Running Locally

Prerequisites: `docker`, `kind`, `kubectl` (within one minor version of the
`kindest/node` v1.35 image), `curl`, `python3`, `sha256sum` (or `shasum` on
macOS), and `go` (`make`).

```bash
make
./tools/k8s-kind-test/setup-cluster.sh
./tools/k8s-kind-test/run-e2e.sh
```

`run-e2e.sh` installs JobSet during Phase B, so re-run `setup-cluster.sh`
before each `run-e2e.sh` run. The suite refuses to start if JobSet is already
installed.

Teardown when finished:

```bash
kind delete cluster --name k8s-e2e
docker rm -f kind-registry
```

## CI Trigger

In GitHub Actions (`.github/workflows/k8s-kind-integration.yml`), this suite
runs on `pull_request` to `develop` when anything compiled into `./gcluster`
changes (`cmd/**`, `pkg/**`, `gcluster.go`, `go.mod`, `go.sum`, `Makefile`) or
when `tools/k8s-kind-test/` or the workflow itself changes. It can also be
triggered manually via `workflow_dispatch`.

Because of the `paths:` filter, don't mark this check as a required status
check; unrelated PRs would wait on it forever.
