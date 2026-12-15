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
  `tpu.google.com/{type,slice-name,partition-id-*}`,
  taint `google.com/tpu=present:NoSchedule`, and `google.com/tpu=4` advertised
  via the Kubernetes extended-resource node status patch API)
- **TPU Slice & PartitionTree CRDs** (`slice.tpu.google.com/v1alpha1`,
  `partition.tpu.google.com/v1alpha1`) and mock fixtures
  (`tpu7x`, `v5p`, `v6e`, plus an unready slice)
- **No Kueue** (and no JobSet initially, so Phase A exercises the Tier-3
  `batch/v1` Indexed `Job` fallback before Phase B installs pinned JobSet)

All network downloads happen in `setup-cluster.sh`: `registry:2` (pulled via
`mirror.gcr.io`) runs the local registry itself and `kind` pulls `kindest/node`
directly by digest; `python:3.12-slim` (via `mirror.gcr.io`) and the JobSet
controller image are pulled by digest and mirrored into the local registry, and
the SHA256-verified JobSet manifest is cached under
`${XDG_CACHE_HOME:-~/.cache}/gcluster-k8s-kind-test/`.

## What `run-e2e.sh` Verifies

- **Air-gap tripwires:**
  - Prepends a failing `gcloud` stub (`exit 99`) to `PATH`.
  - Routes `HTTP_PROXY`/`HTTPS_PROXY` to a loopback listener that records
    proxy-aware HTTP(S) requests (a negative-control `curl` proves it fires).
    Loopback traffic to the `kind` API server and `localhost:5001` is never
    proxied.
  - Isolates `HOME` (avoiding `~/.gcluster/context.json` and
    `~/.docker/config.json`), unsets every inherited `GCLUSTER_*` variable,
    exports `GCLUSTER_AIR_GAPPED=true`, and enforces wall-clock bounds on
    non-blocking CLI commands (`<=3s`, `<=5s` for `inspect`).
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
    `--build-context` against the local plain-HTTP registry using Crane's
    automatic `localhost` plain-HTTP fallback without `GCLUSTER_INSECURE_REGISTRY`),
    verifying relative execution inside `/workspace`, `--await-job-completion`,
    and `logs`
  - `gcluster job inspect -n <name> --show` from a read-only (`chmod 555`)
    working directory falling back to `$HOME/.gcluster/logs/` with zero
    Kueue/GKE errors
  - Live CPU worker `JobSet` proving mixed-pool scheduling isolation
    (`nodeSelector` and CPU/memory requests)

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
installed. Note that `setup-cluster.sh` switches your active `kubectl` context
to `kind-k8s-e2e` (export `KUBECONFIG=/tmp/k8s-e2e.kubeconfig` first if you want
to leave `~/.kube/config` untouched).

Teardown when finished:

```bash
kind delete cluster --name k8s-e2e
docker rm -f kind-registry
```

## CI Trigger

In Cloud Build (`tools/cloud-build/provision/k8s-kind-e2e.tf`), this suite runs
via two triggers:

- **`PR-k8s-kind-e2e`:** Runs automatically on pull requests targeting any
  branch (with `/gcbrun` approval for external contributors) whenever Go CLI
  source (`cmd/**`, `pkg/**`, `gcluster.go`, `go.mod`, `go.sum`, `Makefile`),
  `tools/k8s-kind-test/`, or the Cloud Build config changes. Embeds
  `tools/k8s-kind-test/gce-run.sh` via `file()` so PR branches cannot alter
  what runs on the Cloud Build worker.
- **`DAILY-k8s-kind-e2e`:** Runs daily against `develop` in
  `var.daily_tests_project_id` (via `tools/cloud-build/k8s-kind-e2e.yaml` and
  `./trigger-schedule`, with `notify_chat_on_failure`) using the dedicated
  `k8s-kind-e2e-runner` service account (override with
  `TF_VAR_daily_k8s_kind_service_account`; see
  `tools/cloud-build/provision/README.md`).

`gce-run.sh` registers a short-lived ephemeral OS Login SSH key (`--ttl=1h`),
provisions an ephemeral Ubuntu 24.04 `e2-standard-4` GCE VM on the `default`
VPC with `--no-service-account --no-scopes` (verified via a 404 check on the
metadata token endpoint) and a `time-to-live` label for `tools/cleanup.sh`,
copies the workspace over IAP SSH (`--tunnel-through-iap`), builds `./gcluster`,
runs `setup-cluster.sh` and `run-e2e.sh` as a non-root user, and deletes the VM
and SSH key on exit.

> **Maintainer note:** Because `PR-k8s-kind-e2e` in `k8s-kind-e2e.tf` embeds
> `gce-run.sh` via `file()`, edits to `gce-run.sh` must be tested via
> `gcloud builds submit` below and take effect in the PR trigger after running
> `terraform apply` in `tools/cloud-build/provision/`. Target projects must
> allow IAP SSH (`35.235.240.0/20` TCP port 22) to the `default` VPC, and the
> Cloud Build service account needs `roles/compute.instanceAdmin.v1`,
> `roles/compute.osAdminLogin`, and `roles/iap.tunnelResourceAccessor`. When
> using a custom service account with `REGIONAL_USER_OWNED_BUCKET`, it also
> needs `roles/logging.logWriter` plus write access to the regional logs bucket
> (or `roles/cloudbuild.builds.builder`).

To test unpushed local changes remotely in Cloud Build:

```bash
gcloud builds submit --project=<PROJECT_ID> --config=tools/cloud-build/k8s-kind-e2e.yaml .
```

In projects that require a custom service account (BYOSA), also pass
`--service-account=projects/<PROJECT_ID>/serviceAccounts/<SA_EMAIL>`.
