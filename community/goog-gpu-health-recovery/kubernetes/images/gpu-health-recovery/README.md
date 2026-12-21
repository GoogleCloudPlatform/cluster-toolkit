# gpu-health-recovery image

The container image of the passive GPU health check for GKE A4X (GB200), A4X Max (GB300), and A5X
(VR NVL72) nodes. It holds:

- `gpu-health-recovery`, GCE's health check and recovery tool: the engine, its five plugins
  and its `health_recovery_spec.yaml`;
- NVIDIA `health-validation`, which the `dsx-hv-plugin` plugin runs. Defaults to
  `v0.4.0`, matching NodeVerdict `schema_version` `"0.7"`, and can be overridden with build
  arguments;
- NVIDIA DCGM 4 (`nv-hostengine`, `dcgmi`, `libdcgm.so.4`, and core DCGM modules) from
  `nvcr.io/nvidia/cloud-native/dcgm:4.8.0-ubuntu24.04`, required by `health-validation` `v0.4.0`'s
  DCGM-backed checks on Container-Optimized OS;
- a `journalctl` wrapper that lets health-validation read the node's journal.

[`deploy/gpu-health-recovery/diagnostic-passive.yaml`](../../deploy/gpu-health-recovery/diagnostic-passive.yaml)
runs the image as a Passive `Diagnostic`.

## Build

The gpu-health-recovery source is the Go module next to this directory, at
`community/goog-gpu-health-recovery/gpu-health-recovery`. Give it to the build as the `ghr` build context.
The build compiles and installs it with its own Makefile (`make build` and `make install`), as in the
Install section of the tool's README.

Then build for the node architecture (A4X, A4X Max, and A5X nodes are `linux/arm64`):

```bash
docker buildx build --platform linux/arm64,linux/amd64 \
  --build-context ghr=../../../gpu-health-recovery \
  --build-arg GHR_VERSION="$(git rev-parse --short HEAD)" \
  -t <registry>/gpu-health-recovery:<tag> --push .
```

The build fetches health-validation from GitHub at the pinned commit and compiles it with cgo,
using a cross compiler for a foreign target. No step runs in the target image, so an arm64 image
builds on an amd64 machine without emulation.

To build an image without bundled NVIDIA DCGM binaries (for example, if you supply DCGM 4
separately), pass `--target gpu-health-recovery-base`. If your nodes already run a compatible
DCGM 4 daemon on `127.0.0.1:5555`, the `dcgm` sidecar container in `diagnostic-passive.yaml`
detects and reuses it automatically (or you can omit the `dcgm` container from the manifest).

| Build argument | Default | Meaning |
| :-- | :-- | :-- |
| `GHR_VERSION` | `unknown` | Label for the gpu-health-recovery source, such as its commit |
| `NVHV_VERSION`, `NVHV_COMMIT` | `v0.4.0`, `d2356c2…` | The health-validation release tag and its full commit SHA. Override both together for another release `dsx-hv-plugin` supports |
| `DCGM_IMAGE` | `dcgm:4.8.0-ubuntu24.04` (pinned by digest) | Source image for `nv-hostengine`, `dcgmi`, `libdcgm.so.4`, and core DCGM modules (~25 MiB) |
| `GO_IMAGE`, `BASE_IMAGE` | pinned by digest | Go toolchain image (Go 1.27.3 or later for health-validation) and the Ubuntu base of the image |

## Layout

The paths are the defaults of `gpu-health-recovery run`, so the check container passes only the
state and log directories.

| Path | Content |
| :-- | :-- |
| `/usr/local/bin/gpu-health-recovery` | The engine CLI |
| `/usr/lib/gpu-health-recovery/plugins/` | `dsx-hv-plugin`, `gce-emergent-maintenance-plugin`, `gce-report-faulty-plugin`, `linux-os-reboot-plugin`, `hold-node-plugin`: the file names the spec refers to. All must be there or every run fails at startup |
| `/usr/lib/gpu-health-recovery/plugins/dsx-hv-plugin.config.json` | Tells `dsx-hv-plugin` where health-validation is. It must be next to the plugin |
| `/usr/lib/gpu-health-recovery/plugins/dsx-hv-plugin.health-validation.yaml` | Check configuration passed to `health-validation --config` (disables `gpu_compute_apps`) |
| `/etc/gpu-health-recovery/cloud_config.json` | Maps Compute Engine machine types to platforms when `--platform` is omitted |
| `/etc/gpu-health-recovery/health_recovery_spec.yaml` | The spec shipped with the source |
| `/usr/local/bin/health-validation` | NVIDIA health-validation `v0.4.0` by default, or the overridden `NVHV_VERSION` and `NVHV_COMMIT` |
| `/usr/bin/nv-hostengine`, `/usr/bin/dcgmi` | NVIDIA DCGM 4 hostengine daemon (run in the same-image sidecar container) and CLI |
| `/usr/lib/<arch>-linux-gnu/libdcgm.so.4`, `/usr/libexec/datacenter-gpu-manager-4/libdcgmmodule*.so.4` | NVIDIA DCGM 4 userspace client and core module libraries |
| `/usr/share/datacenter-gpu-manager-4/*.yaml` | NVIDIA DCGM 4 runtime configuration (`error_thresholds.yaml` and schemas required by `nv-hostengine`) |
| `/usr/local/bin/journalctl` | The wrapper for the node's journal (see below) |

## What the container needs at run time

| Need | Why |
| :-- | :-- |
| `privileged`, `/dev` and the NVIDIA driver directory mounted, with the driver's `bin` on `PATH` and its `lib64` on `LD_LIBRARY_PATH` | health-validation reads all GPUs of the node through NVML. Test plugins inherit the environment of the container |
| The host root mounted at `/host` (read-only is enough) | The `journalctl` wrapper |
| `/usr/local/bin` ahead of any other `journalctl` on `PATH` | health-validation runs `journalctl` from `PATH` |
| `hostNetwork: true`, or a node pool without Workload Identity Federation | Bypasses the GKE metadata server so `gpu-health-recovery` can read `instance/upcoming-maintenance` and `instance/machine-type` directly from the GCE VM metadata server; GKE's metadata server omits both, and a missing maintenance check or identity lookup fails the run |
| `--state-dir` and `--log-dir` on the node, at the same paths as in the container | The journey must survive a reboot for `--resume-after-recovery`; `log_path` in a report is then a path on the node |

## health-validation and the node's journal

health-validation finds Xid and RDMA link-flap events in the kernel journal of the current boot. In a
container that needs two things from this image: the first on any Kubernetes node, the second on GKE
nodes running Container-Optimized OS.

**The journal is the node's.** `/usr/local/bin/journalctl` is a wrapper that runs the node's own
`journalctl` through `chroot /host`, so the journal format always matches. It passes the arguments and
the exit status through, and hands the node's binary nothing of the container's environment but `PATH`.

**health-validation must not use `journalctl --grep`.** The `journalctl` of Container-Optimized OS is
built without PCRE2: `--grep` fails with `PCRE2 support is not compiled in`, exit status 1 and no
output. Earlier releases that searched with `--grep` treated that failure as "no matching entries", so
every Xid check passed without reading anything
([health-validation#148](https://github.com/dsx-ai-factory/health-validation/issues/148)).

- `health-validation version --short` matches `NVHV_VERSION`.
- The build fails if the fetched source passes `--grep` to `journalctl`.

Check the upstream repository's `LICENSE` file for the `NVHV_VERSION` and `NVHV_COMMIT` you build.

To check the path end to end on a test node, write an Xid line to the kernel log from a privileged
container and wait for the next run:

```bash
echo 'kernel: NVRM: Xid (PCI:0008:06:00): 119, pid=1234, name=python3, Timeout waiting for RPC from GSP!' > /dev/kmsg
```

The `kernel:` prefix, with its trailing space, matters: a line written to `/dev/kmsg` from user space is not a kernel-facility
message, so journald takes its first word as the syslog identifier. Without the prefix the stored message
starts at `Xid (PCI…`, and health-validation, which looks for `NVRM: Xid (PCI:`, does not see it. The
line stays in the journal of the current boot until the node reboots.
