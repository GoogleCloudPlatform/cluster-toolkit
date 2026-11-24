# GPU Health Recovery

![Platform: GCE](https://img.shields.io/badge/Platform-GCE-green.svg)

`gpu-health-recovery` checks the GPUs on one A4X or A4X Max instance (GB200 or
GB300). If it finds a problem, it works out which GPU or node is at fault and
recommends a recovery step for you to run. After you run it, try your workload
again, then run the tool with `--resume-after-recovery=<action>` to check the
result, where `<action>` is the action ID from the last report (for example
`guest-os-reboot`).

TODO: Add more background and context.

## Usage

```bash
gpu-health-recovery run [--resume-after-recovery=<action>] [--spec=<file>] [--state-dir=<dir>] [--plugin-dir=<dir>] [--log-dir=<dir>] [--verbose]
```

TODO: Add the node identity and platform parameters.

| Flag | Default | Meaning |
| --- | --- | --- |
| `--resume-after-recovery=<action>` | off | Check whether the step you ran fixed the problem. If `<action>` isn't the last recommended step, the tool prints the last report again. Without the flag, the tool archives any earlier journey and starts a new one |
| `--spec=<file>` | `/etc/gpu-health-recovery/health_recovery_spec.yaml` | The HealthRecoverySpec with the rules the tool follows |
| `--state-dir=<dir>` | `/var/lib/gpu-health-recovery` | Where the tool keeps its lock file and journey history |
| `--plugin-dir=<dir>` | `/usr/lib/gpu-health-recovery/plugins` | Directory holding the plugin binaries for each plugin registered under `testRegistry` and `recoveryActionRegistry` in the spec (plugins may share a binary). The tool checks at startup that each one is there and executable |
| `--log-dir=<dir>` | `/var/log/gpu-health-recovery` | Where the tool writes journey logs (`journey_logs/<journey_id>/history_journey.json`) for recovery plugins that ask for them |
| `--verbose` | off | Also log debug details |

The tool prints the report to stdout as JSON and its logs to stderr. If the run
fails, it prints `{"error": "..."}` to stdout instead. Usage errors only go to
stderr.

| Exit code | Meaning |
| --- | --- |
| 0 | The run finished and wrote the report to stdout |
| 1 | Usage error or internal error |
