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
   suites.

Because the request envelope does not carry the spec, the plugin keeps a
built-in table in [`pkg/dsxhv/values.go`](pkg/dsxhv/values.go) for only the
**evaluated checks** defined in `health_recovery_spec.yaml`—not for every check
`health-validation` can run. For checks in that table, the plugin extracts or
derives the declared `emittedValues` into `measurement.values`. Unlisted checks
are emitted with empty `values: {}` and skipped by Detection (`raw_output` only,
not included in `SummaryReport`), and `gpu_compute_apps` is dropped before
`measurements[]` is built (still preserved in `raw_output`).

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

## Supporting new or changed health-validation checks

The plugin targets one `health-validation` release (`toolkit/v0.3.3` today).
Because a check is only evaluated when it is present in both the spec and the
plugin's evaluated-check table, update both together in one change whenever a
new `health-validation` release adds, removes, or renames an evaluated check or
one of its `observed_values` keys.

### 1. Update the spec entries

In
[`spec/config/health_recovery_spec.yaml`](../../config/health_recovery_spec.yaml)
(see the [Architecture Guide](../../../../docs/architecture.md#healthrecoveryspec-declarative-knowledge) for spec
syntax and validation rules):

* Add or change the check under `testRegistry[dsx-hv-passive-check].checks[]`:
  its `id` (the health-validation `check_id`), `emittedValues`, and
  `criteria` with health-validation's catalog thresholds.
* For an XID check, use the narrowed map: `signal: xid_counts` (or
  `fatal_xid_counts` for an NVLink5 fatal check) with `key: "<code>"`.
* Add its `attributionRules` and `verdictMappings` entries.

### 2. Update the plugin's built-in table

In [`pkg/dsxhv/values.go`](pkg/dsxhv/values.go):

* A check whose values are copied unchanged: add it to `directValues` with
  its `emittedValues` names.
* A critical XID check `gpu_xid_<code>`: add `<code>` to `criticalXIDCodes`.
* An NVLink5 fatal XID check: add `<code>` to `nvlink5XIDCodes`.
* A check whose value the plugin must compute (like `cpu_count` and
  `rdma_linkflap_fatal`): add a function next to `offlineCPUCount` and
  `maxOutageSeconds`, a case in `shapeValues`, and an entry in
  `emittedValueNames`.

`TestEmittedValuesMatchSpec` fails until `pkg/dsxhv/values.go` and
`spec/config/health_recovery_spec.yaml` list the same checks and value names,
so a change on one side alone is caught.

### 3. Update the test data, tests and docs

* Add the new release's health-validation output under `testdata/` (an
  all-pass and an all-fail run, like the `v032_*.json` files) and update the
  golden measurements in `testdata/golden/` to match.
* If `NodeVerdict.schema_version` changes, update `nodeVerdictSchemaVersion` in
  `pkg/dsxhv/verdict.go`.
* Update the target `health-validation` release version in this README.

## Testing

From `community/goog-gpu-health-recovery/gpu-health-recovery/`:

```shell
go test ./spec/plugin/dsx_hv/...
```
