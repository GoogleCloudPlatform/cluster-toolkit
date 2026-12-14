# Engine/plugin contract schemas

This directory holds the
[JSON Schema Draft 2020-12](https://json-schema.org/draft/2020-12) definitions
for the JSON envelopes that the engines and plugins exchange over stdin and
stdout, the `SummaryReport` JSON written to stdout, and the `HealthRecoverySpec`
YAML that configures them. **These files are the source of truth for those
formats.** Documentation links here instead of duplicating the schemas, and the
engine and each plugin generate or check their Go types against them.

## Schemas, producers, and consumers

The schemas in this directory cover three contract boundaries:

* **Plugin wire contracts** (`test_plugin_*` and `recovery_plugin_*`): JSON
  envelopes exchanged over stdin/stdout between engine stages and
  out-of-process plugins. The Detection engine produces test-plugin requests
  for test plugins (such as `dsx-hv-plugin` and
  `gce-emergent-maintenance-plugin`), which produce test-plugin responses back
  to the Detection engine. The Recovery engine produces recovery-plugin
  requests for recovery plugins (such as `linux-os-reboot-plugin`,
  `gce-report-faulty-plugin`, `gce-emergent-maintenance-plugin`, and
  `hold-node-plugin`), which produce recovery-plugin responses back to the
  Recovery engine.
* **CLI output contract** (`summary_report.v1.schema.json`): The
  `SummaryReport` JSON produced by the `gpu-health-recovery` engines on
  stdout and consumed by end users, automation, and K8s integrations.
* **Configuration schema** (`health_recovery_spec.v1alpha1.schema.json`): The
  `HealthRecoverySpec` YAML authored by spec and plugin maintainers and
  operators, and consumed by the spec loader and engines (Detection,
  Diagnosis, Recovery, and Validation).

Schema                                                                                   | Purpose / Message                                                                                | Producer                                  | Consumer
---------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------ | ----------------------------------------- | ---------------------------------
[`test_plugin_request.v1.schema.json`](test_plugin_request.v1.schema.json)               | `{"schema_version", "request": TestPluginRequest}` (stdin)                                       | Detection engine                          | Test plugins
[`test_plugin_response.v1.schema.json`](test_plugin_response.v1.schema.json)             | `{"schema_version", "response" \| "error"}` (stdout; `response` with exit 0, `error` with exit 1) | Test plugins                              | Detection engine
[`recovery_plugin_request.v1.schema.json`](recovery_plugin_request.v1.schema.json)       | `{"schema_version", "request": RecoveryPluginRequest}` (stdin)                                   | Recovery engine                           | Recovery plugins
[`recovery_plugin_response.v1.schema.json`](recovery_plugin_response.v1.schema.json)     | `{"schema_version", "response" \| "error"}` (stdout; `response` with exit 0, `error` with non-zero exit) | Recovery plugins                          | Recovery engine
[`summary_report.v1.schema.json`](summary_report.v1.schema.json)                         | `SummaryReport` JSON (stdout)                                                                    | Engines                                   | Users, automation, K8s integrations
[`health_recovery_spec.v1alpha1.schema.json`](health_recovery_spec.v1alpha1.schema.json) | `HealthRecoverySpec` YAML ([below](#healthrecoveryspec))                                         | Spec and plugin maintainers and operators | Spec loader, engines

[`examples/`](examples/) has one valid document per message and an example spec.
[`schema_test.go`](schema_test.go) checks that every schema compiles, every
example validates, known-bad documents are rejected, and property names follow
the casing of their format.

For the `SummaryReport` schema and sample payloads, see
[`summary_report.v1.schema.json`](summary_report.v1.schema.json),
[`examples/summary_report_pass.json`](examples/summary_report_pass.json), and
[`examples/summary_report_recovery.json`](examples/summary_report_recovery.json).
For CLI usage, how to act on a report, and the `{"error": ...}` JSON that
runtime failures print with exit code `1` (not part of the report schema), see
the [top-level README](../../../README.md).

The process rules (exit codes, timeouts, process groups, and stdout/stderr
limits) are not expressible in JSON Schema and are documented in the
[Architecture Guide](../../../docs/architecture.md).

## Conventions

* **snake_case keys** in all wire-contract JSON, matching the engine's own
  JSON (`engine/pkg/engine/schema.go`, history files). The `HealthRecoverySpec`
  YAML keeps camelCase keys; it is a different format (see
  [below](#healthrecoveryspec)).
* **One file per message**, named `<message>.<version>.schema.json`, where the
  version is `v<major>` for the JSON documents and `v1alpha1` for the
  `HealthRecoverySpec`.
* **Absolute, stable `$id`.** Each schema's `$id` is
  `https://healthrecovery.cloud.google.com/schemas/<message>/<version>`, with
  the message name in kebab-case and the version of the file name, for example
  `https://healthrecovery.cloud.google.com/schemas/test-plugin-request/v1`.
  The URI is an identifier only: it does not resolve to a document, so load
  the schema from this directory. It never changes for a published version; a
  new major version gets a new file and a new `$id`.
* **Self-contained files.** No cross-file `$ref`, so any validator or code
  generator can load one file on its own. Shared shapes (for example `entity`)
  are repeated in each file that uses them.
* **Unknown fields:**
  * Test-plugin request: allowed at every level, so newer engines can add
    fields. Plugins ignore fields they don't know.
  * Test-plugin response envelope, and its `response` and `error` bodies:
    rejected (`"additionalProperties": false`), so the engine catches typos
    and casing mistakes in plugin output.
  * Recovery request and response: allowed at every level. Adding fields
    does not bump `schema_version`.
  * `SummaryReport`: allowed at every level (no
    `"additionalProperties": false`).
  * `HealthRecoverySpec`: rejected on structured objects
    (`"additionalProperties": false`), except free-form `parameters` maps.
* **Opaque fields.** `params`, `parameters`, and `raw_output` are passed
  through without interpretation. Their contents belong to each plugin (see
  [What is not here](#what-is-not-here)). By contrast, `Measurement.values`
  leaves its keys open in JSON Schema only—its expected signal names and types
  are defined per check in `HealthRecoverySpec` (`emittedValues` / `criteria`)
  and evaluated by Detection.

## Versioning

* Adding an optional field is backward compatible: edit the existing file and
  keep the version.
* Renaming or removing a field, changing its type or meaning, or making it
  required is a new major version. Add new files (`*.v2.schema.json`, `$id`
  ending in `/v2`) next to the old ones, and keep the old files until no
  engine or plugin uses them.
* Every JSON document carries one required `schema_version` field whose value
  (`"v1"`) matches the major version in the schema file name: the test-plugin
  and recovery-plugin envelopes, and the `SummaryReport`. A reader can tell
  which schema it is parsing, and rejects a version it does not support.
* The `HealthRecoverySpec` YAML is identified by `apiVersion`
  (`healthrecovery.cloud.google.com/v1alpha1`) together with `kind`
  (`HealthRecoverySpec`). The schema pins both, and the spec loader rejects
  any other value. `metadata.specVersion` versions the content of a spec and
  is required.

## Using the schemas

### Validating a document in Go

```go
import "github.com/santhosh-tekuri/jsonschema/v5"

c := jsonschema.NewCompiler()
c.Draft = jsonschema.Draft2020
// data is the content of test_plugin_response.v1.schema.json.
if err := c.AddResource("file:///schemas/test_plugin_response.v1.schema.json", bytes.NewReader(data)); err != nil {
    return err
}
s, err := c.Compile("file:///schemas/test_plugin_response.v1.schema.json")
if err != nil {
    return err
}
// Decode with UseNumber so large integers keep their exact value.
dec := json.NewDecoder(bytes.NewReader(stdout))
dec.UseNumber()
var doc any
if err := dec.Decode(&doc); err != nil {
    return err
}
if err := s.Validate(doc); err != nil {
    return fmt.Errorf("plugin output does not match the contract: %w", err)
}
```

[`schema_test.go`](schema_test.go) is a complete working example.

### Go types for the engine and plugins

The engine and each plugin keep their own Go types for these messages, so no Go
package is shared between them; only these schema files are. Two ways to keep
the types in line with the schemas:

1. **Generate them** with
   [`go-jsonschema`](https://github.com/atombender/go-jsonschema) so the types
   never drift. Review the generated types before adopting them (pointer
   fields, `map[string]interface{}` for opaque maps, and the `entity` `oneOf`).
2. **Write them by hand** with snake_case `json:` tags, and add a test like
   `schema_test.go` that encodes sample values and validates them against the
   schema, and decodes `examples/` with `DisallowUnknownFields`.

Either way, validate at least in tests. Validating at runtime as well (the
engine on plugin output, a plugin on its request) turns a contract mismatch into
a clear error instead of a silently missing field.

## HealthRecoverySpec

[`health_recovery_spec.v1alpha1.schema.json`](health_recovery_spec.v1alpha1.schema.json)
describes `health_recovery_spec.yaml` (`spec/config/`). The schema is applied to
the parsed YAML after converting it to JSON-compatible types, as
[`schema_test.go`](schema_test.go) does for
[`examples/health_recovery_spec.yaml`](examples/health_recovery_spec.yaml).

Keys are camelCase, except `emittedValues[].name` and `criteria[].signal`, which
are snake_case because they name keys in the plugin's `Measurement.values`.

For the full `HealthRecoverySpec` editing guide (sections, threshold syntax, and
semantic rules enforced by the spec loader), see the
[Architecture Guide](../../../docs/architecture.md#healthrecoveryspec-declarative-knowledge).

## What is not here

Plugin-specific JSON payloads (such as plugin `raw_output` wrappers) and
plugin configs (such as `dsx-hv-plugin.config.json` and
`gce-emergent-maintenance-plugin.config.json`) belong to each plugin rather than
the shared wire contract. See the individual plugin directories under
[`../plugin/`](../plugin/) (for example,
[`../plugin/dsx_hv/README.md`](../plugin/dsx_hv/README.md)) for plugin configs
and plugin-specific details.

## Changing a schema

1. Edit the schema (or add a `v<N+1>` file for a breaking change).
2. Update or add the matching document in `examples/`, and add a rejected case
   to `TestInvalidDocumentsRejected` for any new constraint.
3. Run the schema tests from `community/goog-gpu-health-recovery/gpu-health-recovery/`:

   ```shell
   go test ./spec/schema/...
   ```

4. Update the generated or hand-written Go types in the engine and plugins, and
   keep the [Architecture Guide](../../../docs/architecture.md) and the sample
   reports in the [top-level README](../../../README.md) in sync.
