# linux-os-reboot-plugin (reboot the node's OS)

`linux-os-reboot-plugin` is the Linux OS reboot recovery plugin of
gpu-health-recovery. Restarting the operating system can clear a GPU fault
without a repair. This plugin returns the command that reboots the node.

The plugin never runs the command, so it never reboots the node itself. It
takes no arguments, reads one request envelope on stdin, and writes one
envelope to stdout: a response (exit code 0) or an error (exit code 1). The
envelopes are defined in [`spec/schema/`](../../schema/README.md).

## Layout

Path                   | Contents
---------------------- | ------------------------------------------------------
`cmd/linux_os_reboot/` | The `linux-os-reboot-plugin` plugin binary entrypoint.
`pkg/linuxosreboot/`   | The plugin library and its unit/component tests.
`e2etest/`             | Binary tests.

## Request and response

The request must have `context.action: reboot-os` and exactly one target of
kind `NODE`. Parameters are ignored, and their names are logged to stderr.

Every response is the same; nothing from the request is copied into it:

```json
{"schema_version":"v1","response":{"command":"sudo systemctl reboot"}}
```

## Plugin config

The plugin has no plugin config. It reads no file and no environment variable,
and it needs no permissions. Whoever runs the returned command needs `sudo`
access on a node that uses systemd.

## Testing

From `community/goog-gpu-health-recovery/gpu-health-recovery/`:

```shell
go test ./spec/plugin/linux_os_reboot/...
```
