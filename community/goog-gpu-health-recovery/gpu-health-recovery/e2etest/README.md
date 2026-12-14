# End-to-End Tests

These tests run the real gpu-health-recovery orchestrator and engines together
against the shipped spec.

## Run the tests

From `community/goog-gpu-health-recovery/gpu-health-recovery/`:

```shell
go test ./e2etest/...
```

The CLI smoke tests build the binaries once per run and skip without Linux and
`go` on `PATH`. See `cli/cli_smoke_test.go` for env vars to use prebuilt
binaries instead.

## Two suites

- **In-process journeys** (`journey/`). Runs the real engines with scripted
  plugins and a fake boot ID. Use this for tool behavior: recommended steps,
  resumes, escalations, history files, and errors. Copy a short test in
  `journey/new_journey_test.go` or `journey/resume_test.go` to start.
- **CLI smoke** (`cli/`). Runs the real `gpu-health-recovery` binary and real
  plugins against a fake `health-validation` tool
  (`spec/plugin/dsx_hv/e2etest/fakehv`) and a fake metadata server (serving
  machine type, node identity, and emergent maintenance endpoints). Use this for
  flags, exit codes, stdout/stderr, and plugin wiring. The binary reads the host
  boot ID, so keep reboot tests in the in-process suite.

Shared helpers and constants live in `internal/testutil/`.

## Rules

- Take expected values from the [docs](../../docs/),
  [plugin READMEs](../spec/plugin/),
  [shipped spec](../spec/config/health_recovery_spec.yaml), and
  [schemas](../spec/schema/README.md), not from the engine code. Cite the spec
  or doc section in a short comment.
- Use `checkReport` (`journey/harness_test.go`) for every in-process report. It
  checks the full report and its schema.
