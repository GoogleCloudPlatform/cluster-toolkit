# Troubleshooting

This page covers the problems people hit most often when they first run
`gpu-health-recovery`. In every case, start with the report on stdout:

* Exit code `0` means the run finished and printed a report. Read
  `report_type`, `no_result_count`, and `not_run_checks`.
* Exit code `1` means the run did not finish. The `error` field on stdout says
  why. Re-run with `--verbose` for details on stderr.

## Checks show as `NO_RESULT` (`no_result_count` above 0)

**Symptom:** `report_type` is `PASS_REPORT`, but `no_result_count` is above
`0`, and `not_run_checks` lists checks as `NO_RESULT`, each with an `error`.

A `NO_RESULT` check could not be evaluated. It is not a failure and does not
trigger recovery, but the instance is not confirmed healthy either.

**Common cause:** missing permissions. NVIDIA health-validation reads the
system journal and GPU state, so run the tool as root:

```bash
sudo gpu-health-recovery run
```

If you can't run as root, give the user read access to the system journal (for
example, membership in the `systemd-journal` group) and the other permissions
health-validation's checks need.

**Common cause:** DCGM 4 is missing or its host engine is not running.
health-validation reads `gpu_average_power_draw`, `gpu_power_limit`,
`gpu_performance_state`, `gpu_sensor_throttle`, and `nvlink_fabric` through
DCGM 4, so it needs the client library (`libdcgm.so.4`) and a running
`nv-hostengine` on the instance. Without them, these five checks are
`NO_RESULT` on every GPU, each with a `measurement unavailable` error, and the
run takes longer because `dsx-hv-plugin` retries health-validation. Check
whether your OS image already includes DCGM 4 and whether `nv-hostengine` is
running, and install or start it as needed (see
[Prerequisites](../README.md#prerequisites)).

**Fix:** read each check's `error` in `not_run_checks`, fix the cause, and run
again.

## `invalid plugin config` from `dsx-hv-plugin`

**Symptom:** the run exits with code `1`, and `error` contains
`invalid plugin config:`.

`dsx-hv-plugin` reads `dsx-hv-plugin.config.json` from its own directory
(`/usr/lib/gpu-health-recovery/plugins/` by default). The file must be a JSON
object with exactly one field, `health_validation_path`, set to the absolute
path of the `health-validation` binary:

```json
{"health_validation_path": "/usr/local/bin/health-validation"}
```

The error says what is wrong, such as an `unknown field`, a relative or empty
path, or a file that is not JSON.

**Fix:**

* If `health-validation` is somewhere else, edit the file directly.
  `sudo make install HEALTH_VALIDATION_PATH=/abs/path/to/health-validation`
  only writes the file when it doesn't exist yet.
* Check that the binary exists at that path and is executable.

## `health-validation config not found` from `dsx-hv-plugin`

**Symptom:** the run exits with code `1`, and `error` contains
`health-validation config not found at <path>: <detail>`.

`dsx-hv-plugin` runs `health-validation` with the configuration file
`dsx-hv-plugin.health-validation.yaml` from its own directory
(`/usr/lib/gpu-health-recovery/plugins/` by default).

**Fix:** check the detail after the path (OS errors appear as
`<operation>: <cause>`, such as `stat:` or `open:`):

* `no such file or directory`: run `sudo make install` again. If you copy
  the plugins to another directory, copy this file with them.
* `permission denied`: check that the user running the tool can read the file.
* `not a regular file`: check that the path points to a file, not a directory.

## NodeVerdict `schema_version` mismatch

**Symptom:** the run exits with code `1`, and `error` contains
`unsupported schema_version ... (plugin supports "0.7")`.

`dsx-hv-plugin` reads NVIDIA health-validation's NodeVerdict output and
accepts only `schema_version` `0.7`. It stops instead of guessing when it sees
another version, so renamed or restructured fields are never misread.

**Fix:** install the health-validation release that this version of
`dsx-hv-plugin` supports (`v0.4.0`; see
[Prerequisites](../README.md#prerequisites)), for example with `make build-all`
and `sudo make install-all` (or `make build-dsx-hv` and `sudo make install-dsx-hv`).
A newer health-validation release with a different output schema needs a
matching `dsx-hv-plugin` update.

## `--resume-after-recovery` problems

`--resume-after-recovery=<action>` continues the open journey after you ran the
recovery step `<action>` that the last report recommended. Use it only when the
report's `customer_message` asks for it, for example after `reboot-os`.

**No open journey.** The run exits with code `1` and this `error`:
`no open journey to resume; run without --resume-after-recovery to start a new
check`. There is nothing to resume, for example because the last run passed,
the journey was closed, or the state in `--state-dir` was removed. Run without
the flag.

**A check is no longer in the spec.** The run exits with code `1` and an
`error` that contains `the open journey has a verdict that is no longer in
the spec (this can happen after a spec update); run without
--resume-after-recovery to start a new check`, followed by the verdict. The spec
changed since the failed run, for example an upgrade renamed the check that
failed, so the tool cannot tell what to check again. The journey stays open. Run
without the flag: the tool archives the old journey and starts a new check.

**Stale or wrong action.** If `<action>` is not the action the last report
recommended, the tool logs `not the last recommended action; reprinting last
report` and prints the last report again without running any checks. Pass the
`action_id` from the last report's `recovery_guide`, or run without the flag to
start a new check.

**Resumed before the step took effect.** If the tool logs `boot ID hasn't
changed since the action was recommended`, the node has not rebooted since
`reboot-os` was recommended. Make sure the reboot happened, then run again.

## No Xid findings on Container-Optimized OS

On GKE nodes that run Container-Optimized OS, `journalctl` is built without
PCRE2, so `journalctl --grep` fails. NVIDIA health-validation releases before
`toolkit/v0.3.3` used `--grep` and treated that failure as "no matching
entries", so every Xid check passed without reading the journal
([health-validation#148](https://github.com/dsx-ai-factory/health-validation/issues/148)).

**Fix:** use `toolkit/v0.3.3` or later, which includes the fix
([#154](https://github.com/dsx-ai-factory/health-validation/pull/154)). The
GKE image pins it by default and refuses to build a health-validation source
tree that still uses `--grep`. See the
[image README](../kubernetes/images/gpu-health-recovery/README.md) for details
and for a way to test the path end to end with a synthetic Xid.

## The report recommends `reboot-os`, but `health-validation` says `reset_gpu`

**Symptom:** `raw_output` shows a `health-validation` check with
`recommended_action.remediation_actions` containing `reset_gpu`, but the
`gpu-health-recovery` report recommends `reboot-os`.

This is a current limitation of the shipped
[`HealthRecoverySpec`](../gpu-health-recovery/spec/config/health_recovery_spec.yaml)
(`verdictMappings`), which maps `health-validation`'s remediation actions as
follows:

| `health-validation` remediation action | `gpu-health-recovery` `action_id` |
| :--- | :--- |
| `reset_gpu`, `restart_os` | `reboot-os` |
| `service_required` | `report-faulty-host` |
| `hold` | `hold-node` |

**Why `reset_gpu` currently maps to `reboot-os`:**

* `health-validation` reads Xid history from kernel logs since boot. An
  in-place GPU reset does not clear that history, so post-recovery validation
  would see the earlier Xids again.
* A guest OS reboot starts a fresh boot session (new `boot_id` and clean kernel
  log), so the post-recovery result reflects only the current state. A reboot
  also covers everything an in-place GPU reset does, at the cost of a few extra
  minutes.

This is a temporary limitation: we plan to support in-place GPU reset once
post-recovery validation can be scoped to events after the reset.
