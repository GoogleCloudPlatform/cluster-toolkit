# Configuration

`gpu-health-recovery` separates runtime configuration from declarative Health
Recovery Knowledge. For editing checks, thresholds, attribution rules, and
recovery ladders in `HealthRecoverySpec`, see
[architecture.md](architecture.md#healthrecoveryspec-declarative-knowledge).

This page covers two kinds of runtime configuration:

* **Engine configuration**: host-level settings for the `gpu-health-recovery`
  CLI, starting with [Cloud config](#cloud-config).
* **Plugin config**: small JSON files placed next to plugin binaries that tell
  a plugin (the Executable Knowledge) where to find things on the machine.

## Engine configuration

### Cloud config

The cloud config is a JSON file that Google manages for the
`gpu-health-recovery` CLI. It is not meant to be edited by hand: `make install`
installs
[`engine/cmd/gpu_health_recovery/cloud_config.json`](../gpu-health-recovery/engine/cmd/gpu_health_recovery/cloud_config.json)
to `/etc/gpu-health-recovery/cloud_config.json` and overwrites it on every
reinstall. The CLI reads it from `--cloud-config` (default
`/etc/gpu-health-recovery/cloud_config.json`) before it starts the engine; pass
another file only for testing. Only the CLI reads it: the engine and plugins
never do, so a plugin such as `gce-emergent-maintenance-plugin` keeps using its
own plugin config.

The shipped file points at the default Compute Engine metadata server and maps
machine types to their platforms:

```json
{
  "metadata_host": "169.254.169.254",
  "machine_type_platforms": {
    "a4x-highgpu-4g": "gb200",
    "a4x-highgpu-4g-nolssd": "gb200",
    "a4x-maxgpu-4g-metal": "gb300",
    "a4x-maxgpu-4g-metal-nolssd": "gb300",
    "a5x-highgpu-4g-metal": "vr",
    "a5x-highgpu-4g-metal-nolssd": "vr"
  }
}
```

| Key | Type | Default | What it sets |
| --- | --- | --- | --- |
| `metadata_host` | Optional string | `169.254.169.254`, also when set to `""` | The Compute Engine metadata server the CLI queries when `--platform`, `--instance-name`, or `--zone` is omitted: a host, `host:port`, or bracketed IPv6 address such as `[::1]:8080`, with an optional `http://` prefix |
| `machine_type_platforms` | Object, required when `--platform` is omitted | None | Exact lowercase Compute Engine machine types mapped to platform IDs from `metadata.targetPlatform`. Without `--platform`, the CLI reads the machine type from the metadata server (`instance/machine-type`) and looks it up in this map |

When the CLI reads the file:

* With `--platform`, `--instance-name`, and `--zone` all given and
  `--cloud-config` omitted, it reads no file and sends no metadata server
  request.
* With `--cloud-config` given, the file must exist and be valid, even when
  all three are given.
* With `--platform` omitted, the file must exist and set
  `machine_type_platforms`.
* Otherwise, a missing default file means the defaults, and a file that
  exists there, or a broken symlink, must be valid.

The file must be a regular UTF-8 JSON object (symlinks are followed for
Kubernetes ConfigMaps, max 64 KiB) with no unknown or duplicate keys. If the
cloud config is unreadable or invalid, or the instance's machine type is not
mapped in `machine_type_platforms`, the CLI exits `1` before touching the state
directory. Pass `--platform` (and `--instance-name` / `--zone` if needed,
without `--cloud-config`) to bypass it.

## Plugin config

Some plugins read a plugin config: a JSON file placed next to the plugin binary
that holds machine-specific settings, such as the path of a tool the plugin
runs. The spec and the engine never read these files. See each plugin's README
under [`spec/plugin/`](../gpu-health-recovery/spec/plugin/) for whether it has
one and which keys it accepts.
