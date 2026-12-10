# Architecture

This page is for contributors. It explains how a run works, how state is kept
between runs, how the `HealthRecoverySpec` is structured, and the rules plugins
must follow. For where code lives, see [folder_structure.md](folder_structure.md).

## Overview

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="images/architecture-dark.svg">
    <img alt="Declarative Health Recovery Knowledge in HealthRecoverySpec YAML feeds the generic Engine (gpu-health-recovery CLI), which orchestrates Detection, Diagnostic, Recovery, and Validation stages and communicates with the Executable Health Recovery Knowledge (standalone Test Plugins and Recovery Plugins) over a versioned JSON schema contract on stdin and stdout." src="images/architecture-light.svg" width="920">
  </picture>
</p>

The tool has two layers, the **Engine** and the **Health Recovery Knowledge**,
joined by a schema boundary:

* The **Engine** (`engine/`) is the generic orchestration. It contains a
  state machine that runs four stages (Detection → Diagnostic → Recovery →
  Validation) and keeps the journey state, loading the spec and calling
  plugins to collect measurements, assess health, suggest recovery actions,
  and validate effectiveness. It contains no hardware, platform, or vendor
  logic: no check names, thresholds, platform names, or recovery actions.
* The **Health Recovery Knowledge** is everything that encodes *what* to
  check, *how* to judge health, and *how* to recover. It has two parts:
  * **Declarative Knowledge**
    ([`spec/config/health_recovery_spec.yaml`](../gpu-health-recovery/spec/config/health_recovery_spec.yaml)):
    the spec, which defines checks, thresholds, attribution rules, and
    recovery ladders.
  * **Executable Knowledge**
    ([`spec/plugin/`](../gpu-health-recovery/spec/plugin/)): the test and
    recovery plugins, standalone executables that collect signals and
    generate recovery commands.
* The **schema boundary**
  ([`spec/schema/`](../gpu-health-recovery/spec/schema/README.md)) is the set
  of versioned JSON contracts that connect the Engine and the Health Recovery
  Knowledge. Either layer can be updated or replaced independently, so new
  specs and plugins can be onboarded without Engine changes.

The rest of the docs call the two parts of the Health Recovery Knowledge "the
spec" and "the plugins", matching the directory and flag names (`spec/config/`,
`spec/plugin/`, `--spec`, `--plugin-dir`).

Across runs and reboots, the **state directory** (`--state-dir`) holds the lock
file, open journey history, and archived journeys (see
[Journey lifecycle](#journey-lifecycle)).

## Engine

For host-level runtime settings for the CLI, see
[Engine configuration](configuration.md#engine-configuration).

### Engine stages

The orchestrator runs the stages in order and passes each one its input. Stages
never call each other and never touch the state directory.

| Stage | Goal | Input | Output | Uses plugins |
| --- | --- | --- | --- | --- |
| Detection | Collect measurements and evaluate checks against spec criteria | Suites to run | Each check as `PASS`, `FAIL`, or `NO_RESULT`; overall `HEALTHY` or `UNHEALTHY` | Test plugins |
| Diagnostic | Attribute failing checks to hardware entities (node or GPU) | Detection result | Failing verdicts per entity, from `attributionRules` | No |
| Recovery | Select the next untried recovery action and produce its command | Diagnostic result and earlier actions | Plan: the next untried action. Execute: that action's command, from its plugin | Recovery plugins |
| Validation | Build the summary report and decide what to retest on resume | All of the above | The `SummaryReport`; on resume, the suites to rerun | No |

A new run:

```text
Detection ─► HEALTHY ───────────────────────► Validation ─► PASS_REPORT, journey closed
          └► UNHEALTHY ─► Diagnostic ─► Recovery ─► Validation ─► RECOVERY_REPORT, journey open
```

Detection runs tests one at a time. A plugin that fails to run stops the run
with an error; a single check that can't be evaluated is `NO_RESULT` and the
rest continue.

### Journey lifecycle

A journey is one problem on one instance, across runs and reboots. The
orchestrator is the only reader and writer of its state:

```text
<state-dir>/
├── lock        File lock; a second concurrent run fails immediately
├── journey/    The open journey (at most one): one history file per stage
└── archive/    Closed journeys, one directory per journey ID
```

* A plain `run` archives any open journey and starts a new one.
* A journey **closes** (is archived) when Detection finds the instance
  healthy. It **stays open** after any recommended action, including a
  terminal escalation, and after an error.

#### `--resume-after-recovery=<action>`

Pass `--resume-after-recovery=<action>` (the `action_id` from the last report)
after running a recovery step to continue the open journey instead of starting
a new one.

* If the last action expects re-validation (`lifecycle: RESUME_AFTER_ACTION` in
  [Recovery actions](#recovery-actions)), Validation picks the
  `validationSuite` for the diagnosed verdicts, Detection reruns it, and the
  normal flow continues (closing the journey if healthy, or advancing if a
  further action is available).
* If the last action is a terminal escalation (`lifecycle: TERMINAL_ESCALATION`,
  handing the instance off with no further steps), the orchestrator archives
  the open journey and starts a new one.

With no open journey the run exits with an error; if `<action>` does not match
the last recommended action, the orchestrator reprints the last report without
running any stage.

## Health Recovery Knowledge

### HealthRecoverySpec (Declarative Knowledge)

The shipped `HealthRecoverySpec` is maintained by plugin and platform
contributors (such as Google and NVIDIA) as checks, thresholds, and recovery
actions evolve. Edit it when onboarding new platforms, checks, or plugins.

The tool reads the spec from `--spec` (default
`/etc/gpu-health-recovery/health_recovery_spec.yaml`). Start from the shipped
spec, [`spec/config/health_recovery_spec.yaml`](../gpu-health-recovery/spec/config/health_recovery_spec.yaml).
The format is defined by
[`health_recovery_spec.v1alpha1.schema.json`](../gpu-health-recovery/spec/schema/health_recovery_spec.v1alpha1.schema.json).

The sections build on each other. A suite lists tests. Each test runs a plugin
and applies checks to the values it reports. A check that fails becomes a
verdict, and the verdict selects a recovery action:

```text
testSuites ─► testRegistry ─► checks ─► attributionRules ─► verdictMappings ─► recoveryActionRegistry
(what runs)   (plugin)        (pass/fail)  (check → verdict)   (verdict → actions)  (action → plugin)
```

| Section | What you edit there |
| --- | --- |
| `metadata` | `name`, `specVersion`, and `targetPlatform` (the values `--platform` accepts) |
| `testSuites` | Named lists of tests to run |
| `testRegistry` | Tests: the plugin to run, and the checks and thresholds applied to its output |
| `attributionRules` | Which verdict each failing check produces |
| `verdictMappings` | The recovery actions to try for each verdict, in order |
| `recoveryActionRegistry` | Recovery actions: the plugin, priority, and what happens to the journey |

`apiVersion` and `kind` are fixed. Keys are camelCase; signal names are
snake_case because they name values in plugin output.

The tool validates the spec at startup and exits 1 before running anything if
it is invalid. Unknown fields are an error. Every `id` must be unique within
its section, and check IDs must be unique across all tests. The platform,
from `--platform` or from the cloud config's machine type mapping, must be one
of `metadata.targetPlatform`. The sections below say what else each one
requires.

#### Tests and checks

```yaml
testSuites:
  - id: passive-suite
    tests: [dsx-hv-passive-check]   # each must be a testRegistry id

testRegistry:
  - id: dsx-hv-passive-check
    plugin: dsx-hv-plugin        # file name in --plugin-dir, never a path
    intrusiveness: PASSIVE       # the only supported value
    timeoutSec: 60               # optional, default 60
    checks:
      - id: gpu_xid_79
        emittedValues:
          - {name: xid_counts, type: "map<string,integer>", unit: "count"}
        criteria:
          - id: crit-gpu-xid-79
            signal: xid_counts
            key: "79"            # required for map signals only
            operator: EQUAL
            value: 0
      - id: gpu_power_limit
        emittedValues:
          - {name: power_limit_w, type: float, unit: "watts"}
        criteria:
          - id: crit-gpu-power-limit
            signal: power_limit_w
            operator: EQUAL
            valueByPlatform:
              - {platform: gb200, value: 1200}
              - {platform: gb300, value: 1400}
```

* `plugin` is the binary's file name in `--plugin-dir` (never a path). `args`
  (the plugin's command-line arguments) and `parameters` (passed to the plugin
  unchanged) are optional.
* `emittedValues` declares the values the plugin reports for the check.
  Types: `integer`, `float`, `boolean`, `string`, `map<string,integer>`.
* Each criterion describes the **healthy** condition for one signal. A check
  fails if any criterion fails, and passes only if all hold. A criterion that
  can't be evaluated (value missing or of the wrong type) gives the check
  `NO_RESULT`, which is not a failure.
* `signal` must be the `name` of one of the check's `emittedValues`. Set
  `key` if the signal is a map, and only then.
* Operators: `EQUAL`, `NOT_EQUAL`, `LESS_THAN`, `LESS_THAN_OR_EQUAL`,
  `GREATER_THAN_OR_EQUAL`. Boolean and string signals support only `EQUAL`
  and `NOT_EQUAL`.
* Set exactly one of `value` (same threshold on every platform) or
  `valueByPlatform` (exactly one entry per platform in
  `metadata.targetPlatform`). The threshold must match the signal's type.

Every check listed here must be emitted by the named plugin (unrecognized checks
produce `NO_RESULT`); see the plugin's README, such as
[`dsx_hv`](../gpu-health-recovery/spec/plugin/dsx_hv/README.md), for supported
checks.

#### Attribution rules

```yaml
attributionRules:
  - {checkId: gpu_xid_79, verdict: gpu_xid_79}
```

Each failing check maps to one verdict. Add a rule for every check in
`testRegistry`, and give every `verdict` an entry in `verdictMappings`. The tool
does not check these two references at startup. Instead, the run ends with an
error when a check fails and either has no rule or has a verdict with no
`verdictMappings` entry.

#### Verdict mappings

```yaml
verdictMappings:
  - verdict: gpu_xid_79
    category: UNRECOVERABLE_GPU_ERROR   # optional, passed to recovery plugins
    recoveryActions: [reboot-os, report-faulty-host]
    validationSuite: passive-suite
```

* `recoveryActions` is the ordered list of actions to try for a verdict; each
  must be an `id` in `recoveryActionRegistry`. The tool skips actions already
  tried in the journey and takes the first one left.
* `validationSuite` is the suite rerun on `--resume-after-recovery`; it must
  be an `id` in `testSuites`.
* `category` is optional and opaque to the engine; it is passed through to
  recovery plugins.
* Every entry needs at least one recovery action; an empty `recoveryActions`
  list is invalid. To stop acting on a check, remove it from `testRegistry`
  and `attributionRules` as well as from `verdictMappings`. If you remove only
  the `verdictMappings` entry, the run ends with an error when the check
  fails.

#### Recovery actions

```yaml
recoveryActionRegistry:
  - id: report-faulty-host
    priority: 1                  # lower number = higher priority
    applicableEntity: NODE
    plugin: gce-report-faulty-plugin
    lifecycle: TERMINAL_ESCALATION
    requireJourneyContext: true
  - id: reboot-os
    priority: 2
    applicableEntity: NODE
    plugin: linux-os-reboot-plugin
    lifecycle: RESUME_AFTER_ACTION
```

* `plugin` is the binary's file name in `--plugin-dir` (never a path). `args`
  and `parameters` are optional.
* `priority` ranks actions against each other: the smaller the number, the
  more urgent the action (`0` comes first). No two actions may share a
  priority. The tool recommends one action per run. When several verdicts
  fail at once, it takes each verdict's next action and recommends the one
  with the smallest `priority`. For example, if one verdict's next action is
  `reboot-os` (priority 2) and another's is `report-faulty-host`
  (priority 1), it recommends `report-faulty-host`.
* `lifecycle`: `RESUME_AFTER_ACTION` expects you to run
  `--resume-after-recovery` afterwards; `TERMINAL_ESCALATION` hands the
  instance off.
* `requireJourneyContext: true` also sends the plugin the journey's failures,
  verdicts, and earlier actions, and writes a journey log under `--log-dir`.

### Plugins (Executable Knowledge)

The engine runs `<plugin-dir>/<plugin>` directly (no shell, no `$PATH` lookup)
with the `args` from the spec, writes one request envelope to stdin, and reads
one response envelope from stdout. Message formats are in
[`spec/schema/`](../gpu-health-recovery/spec/schema/README.md); the rules below
are what the schemas can't express.

A plugin must:

* Be an executable regular file at `<plugin-dir>/<plugin>`.
* Write exactly one JSON object to stdout, at most 16 MiB.
* Exit 0 with a `response` body on success. To report an error, exit non-zero
  (test plugins: exit 1) with an `error` body. Anything else, such as a
  crash or a body that doesn't match the exit code, counts as a plugin
  failure. The exit code never says whether the instance is healthy.
* Finish within the timeout: `timeoutSec` from the spec for test plugins
  (default 60s), or a fixed 30s for recovery plugins (not configurable in the
  spec). On timeout the engine kills the plugin.
* Use stderr only for logs. The engine logs the last 1 MiB and never parses
  it.
* Not leave processes behind. The plugin runs in its own process group, which
  the engine kills when the call ends.
* Not depend on the environment for configuration. Test plugins inherit the
  engine's environment; recovery plugins get only `PATH`. For machine-local
  plugin configs, see [Plugin config](configuration.md#plugin-config).

The engine never retries a plugin. A plugin failure ends the run with exit 1
and no report is saved, so the journey stays open and can be resumed.

## Schema boundary

The engine and the plugins share no code. They exchange the JSON messages
defined in `spec/schema/`, which also defines the format of the spec. Most
changes therefore stay in one place:

* Thresholds, checks, verdicts, and the order of recovery actions are edits
  to the spec ([HealthRecoverySpec](#healthrecoveryspec-declarative-knowledge)),
  with no code change.
* A plugin can change how it collects data or builds a command without
  touching the engine. A new plugin is a new directory under `spec/plugin/`
  plus its entries in the spec.
* The engine's stages, orchestration, and state storage can change without
  touching the plugins or the spec.

The schemas change only when a message or the spec format changes. The
[schema README](../gpu-health-recovery/spec/schema/README.md) has the versioning
rules.
