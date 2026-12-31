# dsx-hv-plugin (dsx-ai-factory/health-validation)

`dsx-hv-plugin` is the `dsx-ai-factory/health-validation` test plugin of
gpu-health-recovery. It reads a test-plugin request envelope on stdin, runs
[dsx-ai-factory/health-validation](https://github.com/dsx-ai-factory/health-validation),
and writes a response envelope to stdout: the measurements taken from the
outcome of health-validation, or an error. The envelopes are defined in
[`spec/schema/`](../../schema/README.md).

## Layout

Path          | Contents
------------- | ------------------------------------------------------------------------
`cmd/dsx_hv/` | The `dsx-hv-plugin` plugin binary entrypoint.
`pkg/dsxhv/`  | The plugin library and its unit/component tests.
`testdata/`   | Checked-in health-validation outputs and E2E golden files (`testdata/golden/`).
`e2etest/`    | Binary tests against a fake health-validation.

## How callers evaluate plugin output with the spec

`dsx-hv-plugin` only collects and normalizes check measurements; it does not
decide pass/fail verdicts. Node verdict fields from `health-validation` are
preserved in `raw_output` for diagnostics, not used as the final verdict.

A caller (such as the `gpu-health-recovery` Detection and Diagnostic engines)
combines the plugin's `TestPluginResponse` with
[`spec/config/health_recovery_spec.yaml`](../../config/health_recovery_spec.yaml)
(see the [Architecture Guide](../../../../docs/architecture.md#healthrecoveryspec-declarative-knowledge)) to evaluate
the outcome:

1. Read each entry in `response.measurements[]` (`check_id`, target `entity`,
   `values`, and `error`).
2. Match `measurement.check_id` against
   `testRegistry[dsx-hv-passive-check].checks[]` in `health_recovery_spec.yaml`
   and evaluate `checks[].criteria[]` against `measurement.values` (applying
   platform-specific thresholds from `valueByPlatform` where configured). When
   `measurement.error` is non-empty (from skipped checks or collection
   failures) or a configured check is missing from `measurements[]`, Detection
   assigns `NO_RESULT` without evaluating `criteria[]`.
3. Map failing checks through `attributionRules[]` to failure verdicts, and
   through `verdictMappings[]` to recovery actions and follow-up validation
   suites (see
   [Troubleshooting](../../../../docs/troubleshooting.md#the-report-recommends-reboot-os-but-health-validation-says-reset_gpu)
   for how `health-validation` remediation actions currently map to
   `gpu-health-recovery` actions).

Because the request envelope does not carry the spec, the plugin keeps a
built-in table in [`pkg/dsxhv/values.go`](pkg/dsxhv/values.go) for only the
**evaluated checks** defined in `health_recovery_spec.yaml`—not for every check
`health-validation` can run. For checks in that table, the plugin extracts or
derives the declared `emittedValues` into `measurement.values`. Unlisted checks
are emitted with empty `values: {}` and skipped by Detection (`raw_output` only,
not included in `SummaryReport`). `gpu_compute_apps` is disabled in
`health-validation` through the [check config](#check-config), and never
appears in `measurements[]`.

## Plugin config

Place `dsx-hv-plugin.config.json` in the same directory as the `dsx-hv-plugin`
binary. The file accepts a single required key, `health_validation_path`, which
must be a non-empty absolute path to the `health-validation` executable (unknown
keys are rejected):

```json
{
  "health_validation_path": "/usr/local/bin/health-validation"
}
```

## Check config

The plugin runs `health-validation run --config <file>`, where the file is
`dsx-hv-plugin.health-validation.yaml` in the same directory as the plugin
binary. `make install` installs it from
[`dsx-hv-plugin.health-validation.yaml`](dsx-hv-plugin.health-validation.yaml)
and overwrites it on every reinstall. It is not meant to be edited:

```yaml
disabled_checks:
- gpu_compute_apps
```

`gpu_compute_apps` is not a passive health check, and its result lists the
command lines of the processes that use the GPUs, which would otherwise be
kept in `raw_output`. With the check disabled, `health-validation` does not
collect them and reports the check as skipped.

The file sets no thresholds: `gpu-health-recovery` takes them from
`health_recovery_spec.yaml`. The plugin does not parse the file. If the path
is missing, unreadable, or not a regular file, the plugin returns
`health-validation config not found at <path>: <detail>`.

## Supporting new or changed health-validation checks

The plugin targets one `health-validation` release (`v0.4.0` today).
Because a check is only evaluated when it is present in both the spec and the
plugin's evaluated-check table, update both together in one change whenever a
new `health-validation` release adds, removes, or renames an evaluated check or
one of its `observed_values` keys.

### 1. Update the spec entries

In
[`spec/config/health_recovery_spec.yaml`](../../config/health_recovery_spec.yaml)
(see the [Architecture Guide](../../../../docs/architecture.md#healthrecoveryspec-declarative-knowledge) for spec
syntax and validation rules):

* Add or update the check under `testRegistry[dsx-hv-passive-check].checks[]`:
  its `id` (the health-validation `check_id`), `emittedValues`, and
  `criteria` using health-validation's catalog thresholds (with
  `valueByPlatform` where thresholds differ by platform).
* For a check backed by a shared count map (such as an XID check), declare
  the map signal in `emittedValues` and narrow each criterion with `key` to
  the entry it evaluates, following the existing count-map entries in
  `health_recovery_spec.yaml`.
* Add `attributionRules` and `verdictMappings` entries for checks that map
  to a recovery action. Leave out checks that call for no host recovery
  action (such as warning and informational checks) so Detection ignores
  them.

### 2. Update the plugin's built-in table

In [`pkg/dsxhv/values.go`](pkg/dsxhv/values.go), keep the plugin's check
tables aligned with `health_recovery_spec.yaml`:

* **Direct pass-through checks:** add the check ID and its `emittedValues`
  names to `directValues`.
* **Count-map checks:** add new codes or keys to the matching category list
  (or add a new count-map category and narrowing case if upstream adds a
  new map).
* **Derived checks:** if a value must be computed from `observed_values`,
  add a shaping helper, wire it into `shapeValues`, and register its
  `emittedValues` names (and narrowed count-map keys, if any).

`TestEmittedValuesMatchSpec` fails until `pkg/dsxhv/values.go` and
`spec/config/health_recovery_spec.yaml` list the same evaluated checks,
`emittedValues` names, and narrowed count-map keys, so a change on one side
alone is caught.

### 3. Update the test data, tests and docs

* Add the new release's health-validation output under `testdata/` (an
  all-pass and an all-fail run, like the `v040_gb300_*.json` files) and update the
  golden measurements in `testdata/golden/` to match. Name a fixture
  `v<release>_<platform>_<run>.json`. Run health-validation with
  `--node-id test-node`, and replace the GPU UUIDs, trace IDs and span IDs
  with placeholders, as the existing fixtures do.
* If `NodeVerdict.schema_version` changes, update `nodeVerdictSchemaVersion` in
  `pkg/dsxhv/verdict.go`.
* Update the target `health-validation` release version in this README.

## Testing

From `community/goog-gpu-health-recovery/gpu-health-recovery/`:

```shell
go test ./spec/plugin/dsx_hv/...
```
