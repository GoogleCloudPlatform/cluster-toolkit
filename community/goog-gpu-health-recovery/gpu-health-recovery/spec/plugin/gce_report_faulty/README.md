# gce-report-faulty-plugin (report a Google Compute Engine host as faulty)

`gce-report-faulty-plugin` is the report-host-as-faulty recovery plugin of
gpu-health-recovery. When the failures found on an instance point to a host
that needs a repair, it prepares the report that hands the host to Google Cloud:
a ready-to-run `gcloud compute instances report-host-as-faulty` command that
already carries the failing checks and the recovery steps tried so far, plus an
archive of the diagnostic logs to share with Google Support. For what reporting
a host does and how to track the repair, see
[Report faulty host](https://docs.cloud.google.com/ai-hypercomputer/docs/manage/report-faulty-host)
in the Google Cloud documentation.

The plugin never runs the command. It takes no arguments, reads one request
envelope on stdin, and writes one envelope to stdout: a response (exit code 0)
or an error (exit code 1). The envelopes are defined in
[`spec/schema/`](../../schema/README.md).

## Layout

Path                     | Contents
------------------------ | --------------------------------------------------------
`cmd/gce_report_faulty/` | The `gce-report-faulty-plugin` plugin binary entrypoint.
`pkg/gcereportfaulty/`   | The plugin library and its unit/component tests.
`testdata/golden/`       | E2E golden commands.
`e2etest/`               | Binary tests.

## Request and response

The request must have `context.action: report-faulty-host`, exactly one target
of kind `NODE`, and the instance's name and zone in
`context.node.instance_name` and `context.node.zone`. It must also carry the
`journey`, with at least one entry in `journey.failures`. Parameters are
ignored, and their names are logged to stderr.

The response holds the command for you to run, on one line. For example
(shortened):

```text
gcloud compute instances report-host-as-faulty my-instance --zone=us-central1-a \
  --disruption-schedule=IMMEDIATE \
  --fault-reasons='^|^behavior=UNRECOVERABLE_GPU_ERROR|description={"version":"1.1",...}'
```

* There is one `--fault-reasons` flag per fault behavior. A behavior is the
  category of a verdict in `journey.diagnosis` when that is `PERFORMANCE`,
  `SILENT_DATA_CORRUPTION`, or `UNRECOVERABLE_GPU_ERROR`; any other category,
  or none at all, becomes `BEHAVIOR_UNSPECIFIED`.
* The `description` is a JSON object with the failing checks
  (`health_checks`), the recovery actions already taken
  (`recovery_actions_taken`), and the path of the log archive (`log_path`).
  It is at most 32768 bytes; checks that do not fit are replaced by one entry
  that counts them.

## Journey log archive

When the request sets `journey.journey_log_dir` (an absolute path), the plugin
packs that directory into `<journey_log_dir>.tar.gz` next to it, replacing an
earlier archive. The response's `message` gives the archive's path and asks you
to copy it to persistent storage before the host is repaired or replaced. The
run fails if the directory cannot be read or the archive cannot be written.

Without `journey_log_dir`, the plugin writes no archive, and the report has no
`log_path`.

## Plugin config

The plugin has no plugin config.

## Prerequisites and permissions

* The plugin needs read access to the journey log directory and write access
  to its parent directory. It uses no network and no credentials.
* Whoever runs the returned command needs the `gcloud` CLI and permission to
  report the instance's host as faulty.

## Testing

From `community/goog-gpu-health-recovery/gpu-health-recovery/`:

```shell
go test ./spec/plugin/gce_report_faulty/...
```
