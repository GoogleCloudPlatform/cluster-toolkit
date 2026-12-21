# GPU Health Recovery

![Platform: GCP](https://img.shields.io/badge/Platform-GCP-green.svg)

> **Status: Preview.** The CLI, report fields, and `HealthRecoverySpec` format (`v1alpha1`) may change before a stable release. Supported on the A4X and A4X Max platforms listed in [Supported Platforms](#supported-platforms), on Compute Engine instances and GKE clusters.

`gpu-health-recovery` runs health checks on a Compute Engine GPU instance. If it finds a problem, it identifies the GPU or node at fault and recommends a recovery step with the command to run. After you run that step, re-run the tool to confirm the fix or move to the next step.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/recovery-loop-dark.svg">
    <img alt="Run gpu-health-recovery. On a pass (PASS_REPORT), check that no_result_count is 0, then return the instance to service. On a failure, recover as the report instructs, for example with reboot-os or report-faulty-host, then run again, adding --resume-after-recovery if the report asks for it." src="docs/images/recovery-loop-light.svg" width="920">
  </picture>
</p>

## Supported Platforms

| Platform | Machine types | `--platform` value |
| :--- | :--- | :--- |
| A4X | `a4x-highgpu-4g`, `a4x-highgpu-4g-nolssd` | `gb200` |
| A4X Max | `a4x-maxgpu-4g-metal`, `a4x-maxgpu-4g-metal-nolssd` | `gb300` |

On a Compute Engine instance, the tool picks the `--platform` value from the instance's machine type, so you only pass `--platform` to override it.

- On a Compute Engine VM or bare-metal arm64 instance (tested on Ubuntu 24.04 LTS), see [Running on a Compute Engine Instance](#running-on-a-compute-engine-instance).
- On a GKE cluster, including Container-Optimized OS (COS) nodes, see [Running on a Kubernetes Cluster](#running-on-a-kubernetes-cluster).

## Running on a Compute Engine Instance

### Prerequisites

- A [supported instance](#supported-platforms) with the NVIDIA driver installed.
- [NVIDIA health-validation](https://github.com/dsx-ai-factory/health-validation) (release `v0.4.0`, output schema `0.7`), built with `make build-all` below or installed separately from upstream. See the [health-validation prerequisites](https://github.com/dsx-ai-factory/health-validation/blob/v0.4.0/README.md#prerequisites) and [integration guide](https://github.com/dsx-ai-factory/health-validation/blob/v0.4.0/docs/integration.md) for its system requirements, permissions (such as reading the system journal), and setup:
  - [NVIDIA DCGM](https://github.com/NVIDIA/DCGM) 4 (`libdcgm.so.4` and a running `nv-hostengine`), used for the GPU power, power-limit, performance-state, and throttle checks and `nvlink_fabric` (reported as `NO_RESULT` without it). Check whether your OS image already includes DCGM 4 and has `nv-hostengine` running (for example, `ldconfig -p | grep libdcgm.so.4` and `systemctl status nvidia-dcgm` or `pgrep -x nv-hostengine`) before installing it.
- Write access to `/var/lib/gpu-health-recovery` and `/var/log/gpu-health-recovery`.
- [Go 1.25](https://go.dev/dl/) or later and `make` to build and install the binaries (plus `git`, `gcc`, and network access when building `health-validation` with `make build-all` or `make build-dsx-hv`).

### Install and Upgrade

Run the following on the instance from the top of your `cluster-toolkit` checkout to build and install `gpu-health-recovery`, its plugins, the spec, the configs, and the pinned `health-validation` release (the `health-validation` build may download a newer Go toolchain):

```bash
cd community/goog-gpu-health-recovery/gpu-health-recovery
make build-all
sudo make install-all
```

To upgrade an existing installation after pulling a newer release, run `make build-all` and `sudo make upgrade` to update all binaries and Google-managed configs together. Any customized `health_recovery_spec.yaml` is backed up to `.bak.<timestamp>` so you can re-apply local edits.

`sudo make install-all` (and `sudo make upgrade`) installs to these paths:

| Path | Contents |
| :--- | :--- |
| `/usr/local/bin/gpu-health-recovery` | `gpu-health-recovery` binary |
| `/usr/local/bin/health-validation` | Pinned NVIDIA `health-validation` binary (`HEALTH_VALIDATION_PATH`) |
| `/usr/lib/gpu-health-recovery/plugins/` | Plugin binaries |
| `/usr/lib/gpu-health-recovery/plugins/dsx-hv-plugin.config.json` | Default `dsx-hv-plugin` config (kept on reinstall) |
| `/usr/lib/gpu-health-recovery/plugins/dsx-hv-plugin.health-validation.yaml` | `health-validation` configuration that `dsx-hv-plugin` runs it with (Google-managed, overwritten on reinstall) |
| `/etc/gpu-health-recovery/health_recovery_spec.yaml` | Default spec (existing differing file is backed up to `.bak.<timestamp>` before replacement) |
| `/etc/gpu-health-recovery/cloud_config.json` | Cloud config that maps machine types to platforms (Google-managed, overwritten on reinstall) |
| `/var/lib/gpu-health-recovery` and `/var/log/gpu-health-recovery` | State and log directories |

If you installed `health-validation` separately from upstream (and do not want `install-all` to overwrite `/usr/local/bin/health-validation`), or want to build only the Go components without `git`, `gcc`, or network access, use the split targets instead:

```bash
make build
sudo make install
```

You can also build and install `health-validation` on its own with `make build-dsx-hv` and `sudo make install-dsx-hv`.

If `health-validation` is not at `/usr/local/bin/health-validation`, pass `HEALTH_VALIDATION_PATH=/abs/path/to/health-validation` to `sudo make install-all` (or `sudo make install`). Re-running install leaves an existing `/usr/lib/gpu-health-recovery/plugins/dsx-hv-plugin.config.json` intact: `install-all` (and `upgrade`) fails before modifying files if that config points to a different path than `HEALTH_VALIDATION_PATH`, while `install` and `install-dsx-hv` print a warning. Edit `dsx-hv-plugin.config.json` directly if you need to move `health-validation`.

### Quick Start

You can run the tool at any time, for example before or after a job, or after a failed job. A run without `--resume-after-recovery` starts fresh, without considering earlier recovery history.

1. **Run a health check.** On a Compute Engine instance, the tool reads the platform (from the instance's machine type), `--instance-name`, and `--zone` from the metadata server (`169.254.169.254`) when they are omitted. To override the platform, add `--platform` with the value from [Supported Platforms](#supported-platforms). The report goes to stdout as JSON, and logs go to stderr.

   ```bash
   sudo gpu-health-recovery run
   ```

   - Exit code `0` only means the run finished and printed a report. Always read `report_type` and `no_result_count` from the report on stdout.
   - If `report_type` is `PASS_REPORT` and `no_result_count` is `0`, the instance is healthy.
   - If `report_type` is `PASS_REPORT` and `no_result_count` is above `0`, some checks could not run, so the instance is not confirmed healthy. They are listed as `NO_RESULT` in `not_run_checks`, each with its `error`, and do not trigger recovery. Fix the issue and run again.
   - If `report_type` is `RECOVERY_REPORT`, a check failed. Continue to step 2.
   - If the exit code is `1`, the run did not finish. Check the `error` field on stdout, or stderr for a usage error.

2. **Drain the instance and recover as instructed.** Stop or move GPU workloads first, then follow `customer_message` and run `recovery_command` from the report's `recovery_guide`. The shipped spec includes these recovery actions:

   | `action_id` | Where it runs | What it does | Next run |
   | :--- | :--- | :--- | :--- |
   | `approve-emergent-maintenance` | Off-host | [Starts pending emergent maintenance](https://docs.cloud.google.com/ai-hypercomputer/docs/manage/host-events#start-maintenance) | Start a fresh run |
   | `report-faulty-host` | Off-host | [Reports the host as faulty](https://docs.cloud.google.com/ai-hypercomputer/docs/manage/report-faulty-host) for repair | Start a fresh run |
   | `reboot-os` | On-host | Reboots the guest OS (currently also used where `health-validation` recommends `reset_gpu`; see [troubleshooting](docs/troubleshooting.md#the-report-recommends-reboot-os-but-health-validation-says-reset_gpu)) | Resume with `--resume-after-recovery=reboot-os` |
   | `hold-node` | None | Holds the instance drained for [sub-block repair](https://docs.cloud.google.com/ai-hypercomputer/docs/manage/report-faulty-sub-block) | Start a fresh run |

   From Cloud Shell or another machine with IAM permission to manage the instance, run the `gcloud` commands unchanged. Make sure the instance's project is the active `gcloud` project there.

3. **Run your workload again (if you can).** Once the recovery step finishes, run a workload or test job so the checks catch errors that come back under load. If you skip this, the next check only sees events since the instance came back up.

4. **Run the tool again.** Re-run the step 1 command as `customer_message` describes: add `--resume-after-recovery=<action>` when it asks for it (for example after `reboot-os`) to keep the recovery history, or run without the flag once the issue is resolved.

   - A `PASS_REPORT` means no errors were found. If you skipped step 3, return your workload and run the tool again if the problem returns.
   - A `RECOVERY_REPORT` means the problem is still there and recommends the next action. Go back to step 2.

#### Example Output

This recovery report is trimmed to the fields you act on. The `gpu_xid_48` check failed on one GPU, and the recommended action is `reboot-os`:

```json
{
  "report_type": "RECOVERY_REPORT",
  "journey_status": "OPEN",
  "latest_detection_result": {
    "status": "UNHEALTHY",
    "pass_count": 88,
    "no_result_count": 0,
    "fail_count": 1,
    "failed_checks": [
      {
        "test_id": "dsx-hv-passive-check",
        "checks": [
          {
            "entity": {"gpu": {"uuid": "GPU-00000000-0000-4000-8000-000000000004"}},
            "check_id": "gpu_xid_48",
            "messages": ["GPU Xid 48 detected: double bit ECC error."]
          }
        ]
      }
    ]
  },
  "recovery_guide": {
    "action_id": "reboot-os",
    "recovery_command": "sudo systemctl reboot",
    "customer_message": "Detected gpu_xid_48 on GPU (GPU-00000000-0000-4000-8000-000000000004). Follow these steps: ..."
  }
}
```

An XID check reports for the GPU that logged the XID, so `entity` names that GPU. `reboot-os` still applies to the whole node.

<details>
<summary>Full JSON reports (recovery and pass)</summary>

Recovery report, as the first run prints it:

```json
{
  "schema_version": "v1",
  "timestamp": "2026-12-07T17:42:08Z",
  "journey_id": "00000000-0000-4000-8000-000000000001",
  "report_type": "RECOVERY_REPORT",
  "journey_status": "OPEN",
  "latest_detection_result": {
    "status": "UNHEALTHY",
    "pass_count": 88,
    "no_result_count": 0,
    "fail_count": 1,
    "failed_checks": [
      {
        "test_id": "dsx-hv-passive-check",
        "checks": [
          {
            "entity": {
              "gpu": {
                "uuid": "GPU-00000000-0000-4000-8000-000000000004"
              }
            },
            "check_id": "gpu_xid_48",
            "result": "FAIL",
            "values": {
              "xid_counts": {
                "48": 1
              }
            },
            "messages": [
              "GPU Xid 48 detected: double bit ECC error."
            ]
          }
        ]
      }
    ]
  },
  "latest_diagnostic_result": {
    "verdicts": [
      {
        "target": {
          "gpu": {
            "uuid": "GPU-00000000-0000-4000-8000-000000000004"
          }
        },
        "failures": [
          "gpu_xid_48"
        ]
      }
    ]
  },
  "recovery_guide": {
    "action_id": "reboot-os",
    "targets": [
      {
        "node": {}
      }
    ],
    "recovery_command": "sudo systemctl reboot",
    "next_validation_suite_on_return": [
      "passive-suite"
    ],
    "customer_message": "Detected gpu_xid_48 on GPU (GPU-00000000-0000-4000-8000-000000000004). Follow these steps: (1) Drain the node and stop running GPU workloads. (2) Run the command listed in 'recovery_command' field. (3) After the command completes and the instance is back up, run 'sudo gpu-health-recovery run' again with the same flags as this run, adding or updating --resume-after-recovery=reboot-os, to re-validate GPU health."
  }
}
```

Pass report, from the resume run after the reboot:

```json
{
  "schema_version": "v1",
  "timestamp": "2026-12-07T17:48:15Z",
  "journey_id": "00000000-0000-4000-8000-000000000001",
  "report_type": "PASS_REPORT",
  "journey_status": "CLOSED",
  "latest_detection_result": {
    "status": "HEALTHY",
    "pass_count": 89,
    "no_result_count": 0,
    "fail_count": 0
  }
}
```

</details>

The report schema and more examples are in `gpu-health-recovery/spec/schema/` (see [JSON message formats](gpu-health-recovery/spec/schema/README.md)).

`journey_id` and `journey_status` track a problem on an instance across runs and reboots in the state directory until a pass closes it. When `customer_message` asks you to resume (such as after `reboot-os`), running with `--resume-after-recovery` continues the same journey so the tool can move to the next step if the fix did not hold. Running without the flag archives any open journey and starts a new one.

## Running on a Kubernetes Cluster

On Kubernetes clusters, a Kubernetes operator (`health-diag-operator`) runs `gpu-health-recovery` continuously on the GPU nodes you select. It records each node's result in the cluster, puts a quarantine label or taint on nodes that fail, shows the `kubectl` command for the recommended recovery step, and checks the node again after that step.

The operator adds three cluster-scoped resources in the `accelhealth.google.com/v1alpha1` API group:

| Resource | Short name | Purpose |
| :--- | :--- | :--- |
| `Diagnostic` | `diag` | A health check, defined as a pod template. The built-in `Diagnostic` runs `gpu-health-recovery` continuously. |
| `DiagnosticJob` | `djob` | Which nodes to check, which `Diagnostic` resources to run on them, and how to quarantine a node that fails. |
| `DiagnosticReport` | `drep` | One per node, created by the node agent. Shows the latest result of each check and the recommended recovery action. |

1. For each `DiagnosticJob`, the operator creates a DaemonSet in the `accelhealth-system` namespace that runs the check on the selected nodes, with a node agent container in each pod.
2. The node agent writes each result to the node's `DiagnosticReport`.
3. When a check fails, the operator quarantines the node: it sets the label `accelhealth.google.com/unhealthy=true`, adds a taint if the `DiagnosticJob` is configured for one, and puts the recommended recovery command on the node. It never evicts running pods.
4. After the recovery step, the check runs again. When it passes, the operator lifts the quarantine; otherwise, it escalates to the next recommended recovery action on the ladder.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/kubernetes-recovery-loop-dark.svg">
    <img alt="DiagnosticJob runs gpu-health-recovery Diagnostic on nodes. On a pass (Passed), the node stays unquarantined or its quarantine is lifted. On a failure (Failed), the operator quarantines the node and recommends a recovery step such as RebootOS, ReportAndRepair, TriggerMaintenance, or Hold; after GKE-managed recovery triggers and a reboot, the operator re-checks automatically, or else you annotate recovery-performed." src="docs/images/kubernetes-recovery-loop-light.svg" width="920">
  </picture>
</p>

This release implements `Passive` jobs, which check continuously, and the `Recommend` remediation mode, in which you trigger the recovery command. See the [Kubernetes guide](kubernetes/README.md) for prerequisites, building images, installation, quick start, quarantine policy, recovery, and uninstallation.

## Flags

```text
gpu-health-recovery run [--platform=<platform>] [--instance-name=<name>] [--zone=<zone>]
    [--project-number=<number>] [--cloud-config=<file>] [--resume-after-recovery=<action>]
    [--spec=<file>] [--state-dir=<dir>] [--plugin-dir=<dir>] [--log-dir=<dir>] [--verbose]
```

| Flag | Required / Optional | Description |
| :--- | :--- | :--- |
| `--platform` | Optional | Default: from the instance's Compute Engine machine type, mapped through the cloud config. Value for your instance from [Supported Platforms](#supported-platforms). Case does not matter. |
| `--instance-name` | Optional | Default: read from the Compute Engine metadata server. Compute Engine name of this instance, used in recovery commands. |
| `--zone` | Optional | Default: read from the Compute Engine metadata server. Zone of this instance, as `us-central1-a` or `projects/<project>/zones/us-central1-a`. |
| `--project-number` | Optional | Number of this instance's Google Cloud project, such as `123456789012`. Logged and passed to recovery plugins. |
| `--cloud-config` | Optional | Default: `/etc/gpu-health-recovery/cloud_config.json`. Google-managed JSON file with the metadata server host and machine-type platform map. The shipped file is `gpu-health-recovery/engine/cmd/gpu_health_recovery/cloud_config.json`. See [Cloud config](docs/configuration.md#cloud-config). |
| `--resume-after-recovery` | Optional | The last report's `action_id`, once that recovery step is done and `customer_message` asks for the flag. The tool continues the open journey and checks again. Any other value reprints the last report. With no open journey, the run exits `1`. |
| `--spec` | Optional | Default: `/etc/gpu-health-recovery/health_recovery_spec.yaml`. HealthRecoverySpec with the tool's rules. The shipped spec is `gpu-health-recovery/spec/config/health_recovery_spec.yaml`. |
| `--state-dir` | Optional | Default: `/var/lib/gpu-health-recovery`. Lock file and journey history, created on first run with mode `0700`. Old journeys are archived, never deleted. A concurrent run exits `1`. |
| `--plugin-dir` | Optional | Default: `/usr/lib/gpu-health-recovery/plugins`. Plugin binaries named in the spec. The tool checks at startup that each exists and is executable. |
| `--log-dir` | Optional | Default: `/var/log/gpu-health-recovery`. Journey logs (`journey_logs/<journey_id>/history_journey.json`) for recovery steps that need them, such as `report-faulty-host`. Created with mode `0700` when one of those steps runs (existing permissions are kept); healthy runs and other steps do not create it. |
| `--verbose` | Optional | Log debug details to stderr. |

## Developer Guide

The Go module lives in `gpu-health-recovery/`, and the code paths below are relative to it. From the top of your `cluster-toolkit` checkout, run `go vet` and the short tests:

```bash
cd community/goog-gpu-health-recovery/gpu-health-recovery
go vet ./...
go test -timeout 120s -short ./...
```

The engine (`engine/`) and plugins (`spec/plugin/<name>/`) are decoupled and communicate over JSON (`spec/schema/`). See [docs/architecture.md](docs/architecture.md) for the rules that plugins follow and how to register a plugin in `HealthRecoverySpec`. Add the new plugin to `Makefile` and add tests for it, then run the commands above.

Follow [CONTRIBUTING.md](../../CONTRIBUTING.md) for the CLA, the `develop` branch, and pre-commit checks. The project is covered by the repository [LICENSE](../../LICENSE).

## Where to Go Next

- [docs/architecture.md](docs/architecture.md): Engine (stages and journey lifecycle), Health Recovery Knowledge (`HealthRecoverySpec` and plugins), and schema boundary.
- [docs/configuration.md](docs/configuration.md): Engine configuration (cloud config) and plugin config.
- [docs/folder_structure.md](docs/folder_structure.md): Source layout and dependency rules.
- [docs/troubleshooting.md](docs/troubleshooting.md): Common problems on a first run and how to fix them.
- [kubernetes/README.md](kubernetes/README.md): GKE and Kubernetes usage.
- [gpu-health-recovery/spec/schema/README.md](gpu-health-recovery/spec/schema/README.md): Schemas and versioning for engine/plugin contracts, reports, and the spec.
- [gpu-health-recovery/spec/plugin/dsx_hv/README.md](gpu-health-recovery/spec/plugin/dsx_hv/README.md): NVIDIA health-validation plugin guide.
- [gpu-health-recovery/e2etest/README.md](gpu-health-recovery/e2etest/README.md): How to run the end-to-end tests.
