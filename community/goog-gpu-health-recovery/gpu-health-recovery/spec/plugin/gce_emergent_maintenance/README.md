# gce-emergent-maintenance-plugin (Google Compute Engine emergent maintenance)

`gce-emergent-maintenance-plugin` is the Google Compute Engine (GCE) emergent
maintenance plugin of gpu-health-recovery. It tells gpu-health-recovery when
Google Cloud already plans to repair the host an instance runs on, and how to
start that repair.

When Google Cloud finds a host problem that needs a repair, such as faulty GPU
hardware, it schedules emergent (unscheduled) host maintenance for the instance
and announces it through the instance's metadata server. That maintenance can
often be started right away instead of waiting for its scheduled window. With
this plugin, gpu-health-recovery notices the announcement and recommends
starting the maintenance. For more about these host events, see
[Manage host events across compute instances](https://docs.cloud.google.com/ai-hypercomputer/docs/manage/host-events#start-maintenance)
in the Google Cloud documentation.

One binary serves two plugins, selected by its only command-line argument:

* `check` is a test plugin. It reads the instance's upcoming-maintenance
  metadata and reports whether emergent host maintenance (an unscheduled
  repair, such as a hardware or GPU fix) is pending.
* `execute` is a recovery plugin. It returns the `gcloud` command that starts
  the pending maintenance on the instance. It never runs the command.

Each reads one request envelope on stdin and writes one envelope to stdout: a
response, or an error. The envelopes are defined in
[`spec/schema/`](../../schema/README.md). Any other argument, a missing
argument, or an extra argument is an error.

The plugin only collects and normalizes the signal; it does not decide
pass/fail verdicts. Exit code 0 means stdout holds a response, including when
maintenance is pending or ongoing. Exit code 1 means stdout holds an error.

## Layout

Path                            | Contents
------------------------------- | ---------------------------------------------------------------
`cmd/gce_emergent_maintenance/` | The `gce-emergent-maintenance-plugin` plugin binary entrypoint.
`pkg/gceemergentmaintenance/`   | The plugin library and its unit/component tests.
`testdata/golden/`              | E2E golden responses and errors.
`e2etest/`                      | Binary tests against a fake metadata server (`e2etest/fakemds/`).

## Test mode: `check`

The request must have `test_id: emergent-maintenance-check`. The `source`
parameter selects where the plugin reads the maintenance state:

`source`                    | Reads
--------------------------- | ---------------------------------------------------------------------
`mds` (default, or omitted) | The metadata server's `instance/upcoming-maintenance` entry.
`file`                      | The JSON file that `em_file_path` in the plugin config names. For tests and local simulation.

Any other `source` value is an error. Other parameters are ignored, and their
names are logged to stderr.

In `mds` mode the plugin sends
`GET http://<metadata_host>/computeMetadata/v1/instance/upcoming-maintenance?alt=json`
with the `Metadata-Flavor: Google` header. Each request times out after 5
seconds, ignores the proxy environment variables, and does not follow
redirects. A failed attempt is retried immediately, up to 3 attempts in total.

The response has one measurement, `emergent_maintenance_pending`, on the node:

Value                          | Type    | Meaning
------------------------------ | ------- | ---------------------------------------------------------------
`maintenance_status`           | string  | `PENDING`, `ONGOING`, or `NONE` (no maintenance notification).
`maintenance_type`             | string  | `SCHEDULED` or `UNSCHEDULED`; empty when the status is `NONE`.
`can_reschedule`               | boolean | Whether the maintenance can be started now; `false` when the status is `NONE`.
`emergent_maintenance_pending` | boolean | `true` only when the status is `PENDING`, the type is `UNSCHEDULED`, and `can_reschedule` is `true`.

`raw_output` is a JSON object in a string, with the `source` used and the
payload as read in `upcoming_maintenance`:

```json
{"source":"mds","upcoming_maintenance":"{\"can_reschedule\":\"true\",\"maintenance_status\":\"PENDING\",\"type\":\"UNSCHEDULED\"}"}
```

The plugin returns an error instead of a response when the request or the
plugin config is invalid, or when it still cannot read or parse the
maintenance state after the retries.

## Recovery mode: `execute`

The request must have `context.action: approve-emergent-maintenance`, exactly
one target of kind `NODE`, and the instance's name and zone in
`context.node.instance_name` and `context.node.zone`. The zone is a bare zone
name (`us-central1-a`) or `projects/<project>/zones/<zone>`. Parameters are
ignored, and their names are logged to stderr.

The response holds the command for you to run:

```json
{"schema_version":"v1","response":{"command":"gcloud compute instances perform-maintenance my-instance --zone=us-central1-a"}}
```

The plugin only formats the command from the request. It does not read the
plugin config, any other file, or the network, and it does not check that
maintenance is still pending.

## Plugin config

The plugin config is optional, and `make install` does not create it. Without
it, `check` queries the metadata server at `169.254.169.254`. Only `check`
reads it.

To change a setting, place `gce-emergent-maintenance-plugin.config.json` in the
same directory as the `gce-emergent-maintenance-plugin` binary. Both keys are
optional strings, and unknown keys are rejected:

Key             | Used when        | Meaning
--------------- | ---------------- | ---------------------------------------------------------------
`metadata_host` | `source: "mds"`  | Metadata server to query, as `host` or `host:port`, with an optional leading `http://`. Defaults to `169.254.169.254` when omitted or empty.
`em_file_path`  | `source: "file"` | Path of the file to read instead of the metadata server; use an absolute path. Required in `file` mode.

```json
{
  "metadata_host": "metadata.google.internal",
  "em_file_path": "/var/tmp/upcoming_maintenance.json"
}
```

A config file that exists but is not valid (not a regular file, larger than
1 MiB, not a single JSON object, an unknown or duplicate key, or a value that
is not a string) fails every `check` run with an error that starts with
`invalid plugin config:`.

The `em_file_path` file holds one JSON object whose only allowed key is
`upcoming_maintenance`. Its value is the payload the metadata server would
return, as a JSON object or as a string:

```json
{
  "upcoming_maintenance": {
    "maintenance_status": "PENDING",
    "type": "UNSCHEDULED",
    "can_reschedule": true
  }
}
```

An omitted key, `null`, an empty string, or `"NONE"` means no maintenance.

## Prerequisites and permissions

* `check` in `mds` mode must run on a Google Compute Engine instance that can
  reach the metadata server over HTTP. It needs no credentials, IAM
  permissions, or root access.
* `check` in `file` mode needs read access to the `em_file_path` file.
* `execute` needs nothing on the instance. Whoever runs the returned command
  needs the `gcloud` CLI and permission to perform maintenance on the
  instance.

## Testing

From `community/goog-gpu-health-recovery/gpu-health-recovery/`:

```shell
go test ./spec/plugin/gce_emergent_maintenance/...
```
