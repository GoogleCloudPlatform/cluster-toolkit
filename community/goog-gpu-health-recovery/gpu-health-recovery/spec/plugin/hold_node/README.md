# hold-node-plugin (keep a node out of service)

`hold-node-plugin` is the hold-node recovery plugin of gpu-health-recovery. It
covers the case where a node should not be repaired or reported on its own yet:
it tells you to keep the node drained and out of service, and to have it
repaired together with the other held nodes of its NVLink domain once enough of
them have reached the same state.

The plugin changes nothing on the node. It takes no arguments, reads one
request envelope on stdin, and writes one envelope to stdout: a response (exit
code 0) or an error (exit code 1). The envelopes are defined in
[`spec/schema/`](../../schema/README.md).

## Layout

Path             | Contents
---------------- | ------------------------------------------------
`cmd/hold_node/` | The `hold-node-plugin` plugin binary entrypoint.
`pkg/holdnode/`  | The plugin library and its unit/component tests.
`e2etest/`       | Binary tests.

## Request and response

The request must have `context.action: hold-node` and exactly one target of
kind `NODE`. Parameters are ignored, and their names are logged to stderr.

Every response is the same; nothing from the request is copied into it:

* `message` is the hold instruction.
* `command` is an `echo` of that instruction, because a response must have a
  command. Running it only prints the text.

The `echo` command is a placeholder in
[`pkg/holdnode/holdnode.go`](pkg/holdnode/holdnode.go).

## Plugin config

The plugin has no plugin config. It reads no file and no environment variable,
and it needs no permissions.

## Testing

From `community/goog-gpu-health-recovery/gpu-health-recovery/`:

```shell
go test ./spec/plugin/hold_node/...
```
