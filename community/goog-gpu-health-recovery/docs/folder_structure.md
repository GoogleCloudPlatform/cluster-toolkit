# Folder structure

This page describes how the `gpu-health-recovery` source tree is organized and
which parts may depend on which. Read it before adding a package, a plugin, or a
test that crosses folders.

## Overview

`community/goog-gpu-health-recovery/` holds the documentation (`README.md` and
`docs/`), the tool itself (`gpu-health-recovery/`, one Go module), and the
Kubernetes integration (`kubernetes/`).

The tool has two layers, the **Engine** and the **Health Recovery Knowledge**, joined by
a schema boundary (see [architecture.md](architecture.md#overview)):

* **Engine** (`engine/`): the `gpu-health-recovery` binary. It runs health
    checks, diagnoses failures, recommends recovery actions, and validates the
    result. It calls plugins but never contains them.
* **Health Recovery Knowledge** (`spec/config/` and `spec/plugin/`): everything the
    engine is configured with or calls.
  * `spec/config/`: the Declarative Knowledge, which is the shipped
        HealthRecoverySpec.
  * `spec/plugin/`: the Executable Knowledge, which is the plugins,
        standalone binaries the engine runs. Test plugins run a health check
        and return measurements; recovery plugins return a recovery command
        for the user.
* **Schema boundary** (`spec/schema/`): JSON Schemas for every message
    between the engine and plugins, the spec, and the summary report. It sits
    under `spec/` beside the Health Recovery Knowledge and is shared by both layers.

The engine and plugins talk only through JSON on stdin and stdout, as defined in
`spec/schema/`.

## Layout

```text
community/goog-gpu-health-recovery/
├── README.md                         User guide
├── docs/                             User and contributor documentation
├── kubernetes/                       Kubernetes integration
└── gpu-health-recovery/              The tool (Go module root)
    ├── go.mod
    ├── go.sum
    ├── engine/
    │   ├── cmd/
    │   │   └── gpu_health_recovery/  Entry point of the gpu-health-recovery
    │   │                             binary and the shipped cloud config
    │   │                             (cloud_config.json)
    │   ├── pkg/
    │   │   ├── engine/               Orchestrator and the detection,
    │   │   │   │                     diagnostic, recovery, and validation
    │   │   │   │                     stages; spec loading, schema checks, and
    │   │   │   │                     journey state
    │   │   │   └── testdata/         Fixtures for engine tests
    │   │   └── plugin/
    │   │       └── api/              Go types and interfaces the engine uses
    │   │                             to call plugins
    │   └── internal/                 Engine-only packages (not importable
    │       │                         outside engine/)
    │       └── plugin/
    │           ├── runner/           Finds plugin binaries in the plugin
    │           │                     directory and runs them as child
    │           │                     processes
    │           └── fake/             In-memory test plugins for engine tests
    │               └── fakeplugin/   Configurable plugin binary for testing
    │                                 runner
    ├── e2etest/                      End-to-end tests: the engine with the
    │   │                             shipped spec and the plugins
    │   ├── journey/                  In-process journey tests: real engines
    │   │                             with the shipped spec and scripted
    │   │                             plugins
    │   ├── cli/                      CLI smoke tests: compiled
    │   │                             gpu-health-recovery and real plugin
    │   │                             binaries with fake external tools
    │   └── internal/
    │       └── testutil/             Shared helpers and constants for
    │                                 journey/ and cli/ (not importable
    │                                 outside e2etest/)
    └── spec/
        ├── schema/                   JSON Schemas for the spec, plugin
        │   │                         requests and responses, and the summary
        │   │                         report
        │   └── examples/             One valid example per schema
        ├── config/                   The shipped HealthRecoverySpec
        │                             (health_recovery_spec.yaml)
        └── plugin/
            ├── dsx_hv/                    Test plugin: runs NVIDIA health
            │                              validation
            ├── gce_emergent_maintenance/  Test plugin (emergent maintenance
            │                              check) and recovery plugin
            │                              (customer-triggered maintenance),
            │                              one binary
            ├── gce_report_faulty/         Recovery plugin: command to report
            │                              the host as faulty
            ├── linux_os_reboot/           Recovery plugin: Linux OS reboot
            └── hold_node/                 Recovery plugin: hold the instance
                                           for manual follow-up
```

The rest of this page gives paths relative to `gpu-health-recovery/`.

## Dependency rules

```text
engine/  ──►  spec/schema/  ◄──  spec/plugin/<name>/
   ▲                                 ▲      ┆ (tests only)
   │                                 │      ▼
   │                                 │  spec/config/
   └────────── e2etest/ ─────────────┘
```

1. **`spec/schema/` depends on nothing** in this repository. **`spec/config/`
    has no non-test dependencies**; its **tests** may depend only on
    `spec/schema/` outside `spec/config/`, to validate the shipped spec.
2. **`engine/` may depend only on `spec/schema/`** outside `engine/`. It must
    not import or read files from `spec/plugin/` or `spec/config/`. Engine
    tests use their own fixtures in `engine/pkg/engine/testdata/`.
3. **Each plugin may depend only on `spec/schema/`** outside its own folder.
    Its **tests** may also read the shipped spec in `spec/config/`, to check
    that the plugin's output matches what the spec expects from it (for
    example, the `emittedValues` of its checks). A plugin must not import
    `engine/` or another plugin, and its non-test code must not read
    `spec/config/`.
4. **The engine and plugins never import each other.** They meet only at the
    JSON contract in `spec/schema/`, so the engine builds and tests with
    `spec/plugin/` removed, and each plugin builds on its own and needs only
    `spec/schema/` and `spec/config/` for its tests.
5. **`e2etest/` is the only place that combines them.** It may depend on
    `engine/`, `spec/`, and the plugin binaries and their test data, to test
    the whole product. Nothing depends on `e2etest/`. It uses only the
    engine's public packages (`engine/pkg/...`), for example
    `engine.NewTestPluginDirResolver` to run real plugin binaries.

Plugins get the `spec/config/` exception and the engine does not because a
plugin's contract is partly in the shipped spec: the schemas define the shape of
plugin messages, but which values each check emits is set per check in
`spec/config/`. The engine works with any valid spec, so its tests use their own
fixture specs.

Inside `engine/`, dependencies point one way:

```text
cmd/gpu_health_recovery ──► pkg/engine ──► pkg/plugin/api
                               │                  ▲
                               └──► internal/plugin/runner
internal/plugin/fake ──► pkg/plugin/api   (tests only)
```

## Plugin layout

Plugins share one layout:

```text
spec/plugin/<name>/
├── README.md                 Optional: what the plugin does, its inputs and
│                             outputs, and its plugin config
├── cmd/<name>/main.go        Entry point; keep it thin
├── pkg/<pkg>/                The plugin's logic and unit tests
├── e2etest/                  Tests that run the built binary against
│                             spec/schema/
└── testdata/                 Optional: fixtures and golden files
```

The binary name is the name the spec uses in `testRegistry` or
`recoveryActionRegistry` (for example, `dsx-hv-plugin`). The engine finds it at
`<plugin-dir>/<binary-name>`.

## Adding code

* **A new plugin**: create `spec/plugin/<name>/` with the layout above,
    define its messages with the schemas in `spec/schema/`, and register it in
    the spec. No engine change is needed.
* **A new message field**: change the schema in `spec/schema/` and its example
    first, then update `engine/pkg/plugin/api/` and the plugins that use it.
* **A new engine package**: put it under `engine/pkg/`. If only the engine
    should use it, put it under `engine/internal/`.
