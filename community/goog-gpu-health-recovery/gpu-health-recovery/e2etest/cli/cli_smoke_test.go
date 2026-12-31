// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package cli_test runs smoke tests of the compiled gpu-health-recovery CLI.
// They run the real CLI and the real binary of every plugin the shipped spec
// names. Only health-validation and the metadata server are fakes:
// dsx-hv-plugin drives a fake health-validation that prints a checked-in
// output of the real tool, while both the CLI (through the --cloud-config
// metadata_host, when --platform, --instance-name or --zone is omitted) and
// gce-emergent-maintenance-plugin query a fake metadata server on loopback.
// Each binary comes from its env var or a go build that plain go test runs
// once (see cliBinary).
package cli_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/e2etest/internal/testutil"
	"community/goog-gpu-health-recovery/gpu-health-recovery/spec/plugin/dsx_hv/e2etest/hvscenario"
	"community/goog-gpu-health-recovery/gpu-health-recovery/spec/plugin/gce_emergent_maintenance/e2etest/fakemds"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"gopkg.in/yaml.v3"
)

const (
	// The directory of hvFixture files, under the module root.
	cliHVFixtureDir = "spec/plugin/dsx_hv/testdata"

	// cliHVAllPass is the output health-validation v0.4.0-rc.1 gives when
	// every check passes. The tool exits 0 with it.
	cliHVAllPass = "v040_gb300_clean.json"

	// cliHVAllFail is a checked-in output of health-validation v0.4.0-rc.1
	// in which checks fail. The tool exits 1 with it, which still means it
	// produced a verdict.
	cliHVAllFail = "v040_gb300_all_fail.json"

	// cliHVCheckConfig is the health-validation configuration that
	// dsx-hv-plugin needs next to its executable, under the module root.
	cliHVCheckConfig = "spec/plugin/dsx_hv/dsx-hv-plugin.health-validation.yaml"

	// cliHVVersion is what the fake prints for `version --short`.
	cliHVVersion = "v0.4.0\n"

	// The node identity flags. The all-PASS output reports the gb300 power
	// limit, so the runs use that platform.
	cliPlatform         = "gb300"
	cliInstance         = "cli-smoke-node"
	cliZone             = "us-central1-a"
	cliIdentityNamePath = "/computeMetadata/v1/instance/name"
	cliIdentityZonePath = "/computeMetadata/v1/instance/zone"
	// cliMachineTypePath is where the CLI reads the machine type it maps to
	// a platform when --platform is omitted.
	cliMachineTypePath = "/computeMetadata/v1/instance/machine-type"

	// cliShippedCloudConfig is the shipped cloud config under the module
	// root. TestCLIAcceptsShippedCloudConfig passes it to the CLI as is, and
	// cliWritePlatformCloudConfig copies its machine_type_platforms.
	cliShippedCloudConfig = "engine/cmd/gpu_health_recovery/cloud_config.json"

	// cliPendingMaintenance is an example upcoming-maintenance metadata
	// server response: emergent maintenance that is
	// pending and that the customer can start now.
	cliPendingMaintenance = `{
  "can_reschedule": "true",
  "latest_window_start_time": "2026-11-05T02:00:00Z",
  "maintenance_status": "PENDING",
  "type": "UNSCHEDULED",
  "window_end_time": "2026-11-05T04:00:00Z",
  "window_start_time": "2026-11-05T02:00:00Z"
}`
)

// cliBin is a compiled binary the tests run: the env var that can name a
// prebuilt copy, and the package directory under the module root
// and binary name that go build produces.
type cliBin struct {
	env  string
	pkg  string
	name string

	// once guards the go build, which sets path, or else skip or err.
	once sync.Once
	path string
	skip string
	err  error
}

// The compiled binaries the tests run, with the env var names the plugin
// suites already use.
var (
	cliCLI      = &cliBin{env: "GPU_HEALTH_RECOVERY_BIN", pkg: "engine/cmd/gpu_health_recovery", name: "gpu-health-recovery"}
	cliHVRunner = &cliBin{env: "DSX_HV_PLUGIN_BIN", pkg: "spec/plugin/dsx_hv/cmd/dsx_hv", name: "dsx-hv-plugin"}
	cliEMPlugin = &cliBin{env: "GCE_EMERGENT_MAINTENANCE_PLUGIN_BIN", pkg: "spec/plugin/gce_emergent_maintenance/cmd/gce_emergent_maintenance", name: "gce-emergent-maintenance-plugin"}
	cliRnR      = &cliBin{env: "GCE_REPORT_FAULTY_PLUGIN_BIN", pkg: "spec/plugin/gce_report_faulty/cmd/gce_report_faulty", name: "gce-report-faulty-plugin"}
	cliHold     = &cliBin{env: "HOLD_NODE_PLUGIN_BIN", pkg: "spec/plugin/hold_node/cmd/hold_node", name: "hold-node-plugin"}
	cliReboot   = &cliBin{env: "LINUX_OS_REBOOT_PLUGIN_BIN", pkg: "spec/plugin/linux_os_reboot/cmd/linux_os_reboot", name: "linux-os-reboot-plugin"}
	cliFakeHV   = &cliBin{env: "FAKE_HV_BIN", pkg: "spec/plugin/dsx_hv/e2etest/fakehv", name: "fakehv"}
)

// cliBuilt is the directory plain go test builds the binaries into. It is
// made on first use, and TestMain removes it.
var cliBuilt struct {
	once sync.Once
	dir  string
	err  error
}

// cliHistoryFiles are the files of one journey, in journey/ and in
// archive/<journey_id>/, sorted.
var cliHistoryFiles = []string{"detection_history.json", "diagnostic_history.json", "recovery_history.json", "validation_history.json"}

// cliFakes says what the fakes answer. The fake health-validation prints
// hvFixture, a file in cliHVFixtureDir, on every run and exits with hvExit.
// The fake metadata server answers the Nth request with mds[N-1], and later
// requests with the last step.
type cliFakes struct {
	hvFixture string
	hvExit    int
	mds       []fakemds.Step
}

// cliHealthyFakes is a healthy node: health-validation prints the all-PASS
// output, and the metadata server answers "NONE", as it does when no
// maintenance is queued.
func cliHealthyFakes() cliFakes {
	return cliFakes{hvFixture: cliHVAllPass, hvExit: 0, mds: []fakemds.Step{{Body: `"NONE"`}}}
}

// cliEnv is one install of the CLI: the binary, the shipped spec, and the
// state, log and plugin directories the CLI gets by flag. The directories
// start empty.
type cliEnv struct {
	cli       string
	spec      string
	stateDir  string
	logDir    string
	pluginDir string
	mds       *fakemds.Server
	// cloudConfig is a cloud config whose metadata_host is mds, so a CLI that
	// queried the metadata server for node identity would reach the fake.
	cloudConfig string
}

// cliResult is what one CLI run gave.
type cliResult struct {
	exitCode int
	stdout   []byte
	stderr   []byte
}

// cliDetectionSummary, cliCheckGroup, cliCheck, cliRecoveryGuide and cliReport
// are the parts of the printed SummaryReport these tests read, by the keys in
// summary_report.v1.schema.json. Entities stay decoded JSON objects, so a test
// compares them as values whatever the CLI's whitespace.
type cliDetectionSummary struct {
	Status        string            `json:"status"`
	PassCount     int               `json:"pass_count"`
	NoResultCount int               `json:"no_result_count"`
	FailCount     int               `json:"fail_count"`
	FailedChecks  []cliCheckGroup   `json:"failed_checks"`
	NotRunChecks  []json.RawMessage `json:"not_run_checks"`
}

// cliCheckGroup is one test and its checks in failed_checks.
type cliCheckGroup struct {
	TestID string     `json:"test_id"`
	Checks []cliCheck `json:"checks"`
}

type cliCheck struct {
	Entity  map[string]any `json:"entity"`
	CheckID string         `json:"check_id"`
	Result  string         `json:"result"`
	Values  map[string]any `json:"values"`
}

type cliRecoveryGuide struct {
	ActionID                    string           `json:"action_id"`
	Targets                     []map[string]any `json:"targets"`
	RecoveryCommand             string           `json:"recovery_command"`
	NextValidationSuiteOnReturn []string         `json:"next_validation_suite_on_return"`
	CustomerMessage             string           `json:"customer_message"`
}

type cliReport struct {
	Timestamp              string               `json:"timestamp"`
	JourneyID              string               `json:"journey_id"`
	ReportType             string               `json:"report_type"`
	JourneyStatus          string               `json:"journey_status"`
	LatestDetectionResult  *cliDetectionSummary `json:"latest_detection_result"`
	LatestDiagnosticResult json.RawMessage      `json:"latest_diagnostic_result"`
	RecoveryGuide          *cliRecoveryGuide    `json:"recovery_guide"`
}

// cliRnRPayload is the part of the description payload in a
// report-host-as-faulty command that the tests inspect.
type cliRnRPayload struct {
	Version      string            `json:"version"`
	HealthChecks []json.RawMessage `json:"health_checks"`
	LogPath      string            `json:"log_path"`
}

// TestMain runs the tests, then removes the binaries plain go test built for
// them.
func TestMain(m *testing.M) {
	code := m.Run()
	if cliBuilt.dir != "" {
		if err := os.RemoveAll(cliBuilt.dir); err != nil {
			fmt.Fprintf(os.Stderr, "remove the built binaries in %s: %v\n", cliBuilt.dir, err)
		}
	}
	os.Exit(code)
}

// newCLIEnv finds the CLI binary and the shipped spec, and makes empty state,
// log and plugin directories. Every path is absolute, because the CLI runs in
// a temporary working directory.
func newCLIEnv(t *testing.T) *cliEnv {
	t.Helper()
	return &cliEnv{
		cli:       cliBinary(t, cliCLI),
		spec:      cliAbs(t, testutil.RootPath(testutil.SpecFile)),
		stateDir:  cliAbs(t, t.TempDir()),
		logDir:    cliAbs(t, t.TempDir()),
		pluginDir: cliAbs(t, t.TempDir()),
	}
}

// installPlugins fills the plugin directory as an install would: the binary of
// every plugin the shipped spec names (README), and plugin configs that point
// dsx-hv-plugin and gce-emergent-maintenance-plugin at the fakes. It also
// writes a cloud config that points the CLI at the fake metadata server.
func (e *cliEnv) installPlugins(t *testing.T, fakes cliFakes) {
	t.Helper()
	hvRunner := cliBinary(t, cliHVRunner)
	emPlugin := cliBinary(t, cliEMPlugin)
	rnrFormatter := cliBinary(t, cliRnR)
	hold := cliBinary(t, cliHold)
	osReboot := cliBinary(t, cliReboot)
	fakeHV := cliBinary(t, cliFakeHV)

	// The fake health-validation reads its scenario from its own directory.
	hvDir := cliAbs(t, t.TempDir())
	hvPath := filepath.Join(hvDir, "health-validation")
	cliCopy(t, fakeHV, hvPath, 0o755)
	cliCopy(t, cliAbs(t, testutil.RootPath(filepath.Join(cliHVFixtureDir, fakes.hvFixture))), filepath.Join(hvDir, fakes.hvFixture), 0o644)
	cliWriteJSON(t, filepath.Join(hvDir, hvscenario.ScenarioFile), hvscenario.Scenario{
		Version:  hvscenario.Behavior{Stdout: cliHVVersion},
		Attempts: []hvscenario.Behavior{{StdoutFile: fakes.hvFixture, ExitCode: fakes.hvExit}},
	})

	mds, err := fakemds.Start(fakes.mds...)
	if err != nil {
		t.Fatalf("fakemds.Start() unexpected error: %v", err)
	}
	t.Cleanup(mds.Close)
	e.mds = mds
	e.cloudConfig = cliWriteCloudConfig(t, mds.Addr())

	// dsx-hv-plugin and gce-emergent-maintenance-plugin read their plugin
	// configs from next to their own executables, so the binaries are copied
	// in, never symlinked. dsx-hv-plugin also needs the check config that
	// make install puts there. The other three plugins take no plugin config.
	cliCopy(t, hvRunner, filepath.Join(e.pluginDir, "dsx-hv-plugin"), 0o755)
	cliWriteJSON(t, filepath.Join(e.pluginDir, "dsx-hv-plugin.config.json"), map[string]string{"health_validation_path": hvPath})
	cliCopy(t, cliAbs(t, testutil.RootPath(cliHVCheckConfig)), filepath.Join(e.pluginDir, filepath.Base(cliHVCheckConfig)), 0o644)
	cliCopy(t, emPlugin, filepath.Join(e.pluginDir, "gce-emergent-maintenance-plugin"), 0o755)
	cliWriteJSON(t, filepath.Join(e.pluginDir, "gce-emergent-maintenance-plugin.config.json"), map[string]string{"metadata_host": mds.Addr()})
	cliCopy(t, rnrFormatter, filepath.Join(e.pluginDir, "gce-report-faulty-plugin"), 0o755)
	cliCopy(t, hold, filepath.Join(e.pluginDir, "hold-node-plugin"), 0o755)
	cliCopy(t, osReboot, filepath.Join(e.pluginDir, "linux-os-reboot-plugin"), 0o755)
}

// flags returns, by name, the flags of a well-formed run on e.
func (e *cliEnv) flags() map[string]string {
	flags := map[string]string{
		"platform":      cliPlatform,
		"instance-name": cliInstance,
		"zone":          cliZone,
		"spec":          e.spec,
		"state-dir":     e.stateDir,
		"log-dir":       e.logDir,
		"plugin-dir":    e.pluginDir,
	}
	if e.cloudConfig != "" {
		flags["cloud-config"] = e.cloudConfig
	}
	return flags
}

// run runs `gpu-health-recovery run` with flags, in name order, and returns
// its exit code and output.
func (e *cliEnv) run(t *testing.T, flags map[string]string) cliResult {
	t.Helper()
	args := []string{"run"}
	for _, name := range slices.Sorted(maps.Keys(flags)) {
		args = append(args, "--"+name+"="+flags[name])
	}
	cmd := exec.CommandContext(t.Context(), e.cli, args...)
	cmd.Dir = t.TempDir()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	var res cliResult
	var exitErr *exec.ExitError
	switch err := cmd.Run(); {
	case err == nil:
	case errors.As(err, &exitErr):
		res.exitCode = exitErr.ExitCode()
	default:
		t.Fatalf("run %s %q: %v", e.cli, args, err)
	}
	res.stdout, res.stderr = stdout.Bytes(), stderr.Bytes()
	return res
}

func checkNoIdentityRequests(t *testing.T, call string, mds *fakemds.Server) {
	t.Helper()
	if mds == nil {
		return
	}
	for _, req := range mds.Requests() {
		if req.Path == cliIdentityNamePath || req.Path == cliIdentityZonePath || req.Path == cliMachineTypePath {
			t.Errorf("%s sent lookup request %+v to the metadata server the plugins use, want none", call, req)
		}
	}
}

// cliAbs returns path made absolute.
func cliAbs(t *testing.T, path string) string {
	t.Helper()
	abs, err := filepath.Abs(path)
	if err != nil {
		t.Fatalf("filepath.Abs(%q) unexpected error: %v", path, err)
	}
	return abs
}

// cliBinary returns the absolute path of b. It takes the file b's env var
// names, or else a go build that runs once per test binary run. Only that
// build can skip the test.
func cliBinary(t *testing.T, b *cliBin) string {
	t.Helper()
	if path := os.Getenv(b.env); path != "" {
		path = cliAbs(t, path)
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("binary %s=%s: %v", b.env, path, err)
		}
		return path
	}
	b.once.Do(b.build)
	if b.skip != "" {
		t.Skip(b.skip)
	}
	if b.err != nil {
		t.Fatal(b.err)
	}
	return b.path
}

// build runs go build for b from the module root, two directories
// above this package, into cliBuilt.dir. Off Linux, where the fake
// health-validation can't run, or without go on PATH, it sets skip instead.
func (b *cliBin) build() {
	if runtime.GOOS != "linux" {
		b.skip = fmt.Sprintf("skipping: the CLI smoke tests run Linux binaries, and this is %s", runtime.GOOS)
		return
	}
	goTool, err := exec.LookPath("go")
	if err != nil {
		b.skip = fmt.Sprintf("skipping: go is not on PATH to build %s: %v", b.name, err)
		return
	}
	dir, err := cliBuildDir()
	if err != nil {
		b.err = fmt.Errorf("make a directory for go build: %w", err)
		return
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		b.err = fmt.Errorf("find the module root: %w", err)
		return
	}
	out := filepath.Join(dir, b.name)
	cmd := exec.Command(goTool, "build", "-o", out, "./"+b.pkg)
	cmd.Dir = root
	if output, err := cmd.CombinedOutput(); err != nil {
		b.err = fmt.Errorf("go build -o %s ./%s in %s: %v\n%s", out, b.pkg, root, err, output)
		return
	}
	b.path = out
}

// cliBuildDir returns cliBuilt.dir, making it on first use. The path is
// absolute, because go build runs in the module root and
// MkdirTemp returns a relative path when TMPDIR is relative.
func cliBuildDir() (string, error) {
	cliBuilt.once.Do(func() {
		dir, err := os.MkdirTemp("", "cli-smoke-bin-")
		if err != nil {
			cliBuilt.err = err
			return
		}
		abs, err := filepath.Abs(dir)
		if err != nil {
			// Keep dir so TestMain still removes it.
			cliBuilt.dir, cliBuilt.err = dir, err
			return
		}
		cliBuilt.dir = abs
	})
	return cliBuilt.dir, cliBuilt.err
}

// cliCopy copies src, following symlinks, to dst as a regular file with mode
// perm.
func cliCopy(t *testing.T, src, dst string, perm os.FileMode) {
	t.Helper()
	in, err := os.Open(src)
	if err != nil {
		t.Fatalf("open %s: %v", src, err)
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		t.Fatalf("create %s: %v", dst, err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		t.Fatalf("copy %s to %s: %v", src, dst, err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("close %s: %v", dst, err)
	}
}

// cliWriteJSON writes v to path as JSON.
func cliWriteJSON(t *testing.T, path string, v any) {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %s: %v", path, err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// cliWriteFile writes content to a file named name in a new directory and
// returns its absolute path.
func cliWriteFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(cliAbs(t, t.TempDir()), name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

// cliWriteCloudConfig writes a cloud config whose metadata_host is host and
// returns its absolute path.
func cliWriteCloudConfig(t *testing.T, host string) string {
	t.Helper()
	path := filepath.Join(cliAbs(t, t.TempDir()), "cloud_config.json")
	cliWriteJSON(t, path, map[string]string{"metadata_host": host})
	return path
}

// cliWritePlatformCloudConfig writes a cloud config whose metadata_host is
// host and whose machine_type_platforms are those of the shipped
// cloud_config.json, and returns its absolute path.
func cliWritePlatformCloudConfig(t *testing.T, host string) string {
	t.Helper()
	data, err := os.ReadFile(testutil.RootPath(cliShippedCloudConfig))
	if err != nil {
		t.Fatalf("read the shipped cloud config: %v", err)
	}
	var shipped struct {
		Platforms map[string]string `json:"machine_type_platforms"`
	}
	if err := json.Unmarshal(data, &shipped); err != nil || len(shipped.Platforms) == 0 {
		t.Fatalf("parse %s = (%v, %v), want machine_type_platforms", cliShippedCloudConfig, shipped.Platforms, err)
	}
	path := filepath.Join(cliAbs(t, t.TempDir()), "cloud_config.json")
	cliWriteJSON(t, path, map[string]any{"metadata_host": host, "machine_type_platforms": shipped.Platforms})
	return path
}

// cliCheckRunError checks a run that did not finish: exit 1, one JSON object
// {"error": ...} on stdout that holds every string in wantErrs and ends with
// "; pass <wantHint>" (or holds no "; pass" when wantHint is ""), and the
// failure logged on stderr.
func cliCheckRunError(t *testing.T, call string, res cliResult, wantErrs []string, wantHint string) {
	t.Helper()
	if res.exitCode != 1 {
		t.Errorf("%s exit code = %d, want 1\nstdout: %s\nstderr: %s", call, res.exitCode, res.stdout, res.stderr)
	}
	var out map[string]string
	if err := json.Unmarshal(res.stdout, &out); err != nil || len(out) != 1 {
		t.Fatalf("%s stdout = %q, want {\"error\": ...}", call, res.stdout)
	}
	msg := out["error"]
	for _, want := range wantErrs {
		if !strings.Contains(msg, want) {
			t.Errorf("%s error = %q, want it to contain %q", call, msg, want)
		}
	}
	switch hint := "; pass " + wantHint; {
	case wantHint != "" && !strings.HasSuffix(msg, hint):
		t.Errorf("%s error = %q, want it to end with %q", call, msg, hint)
	case wantHint == "" && strings.Contains(msg, "; pass"):
		t.Errorf("%s error = %q, want no \"; pass\" hint", call, msg)
	}
	if !bytes.Contains(res.stderr, []byte("health check did not complete")) {
		t.Errorf("%s stderr = %q, want the health check did not complete log", call, res.stderr)
	}
}

// cliParseReport checks that stdout holds exactly one JSON value, a report
// that passes summary_report.v1.schema.json, and returns the fields the tests
// read.
func cliParseReport(t *testing.T, call string, stdout []byte) cliReport {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(stdout))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("%s stdout is not JSON: %v\nstdout: %s", call, err, stdout)
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		t.Errorf("%s stdout holds more after the report (next decode: %v), want only the report\nstdout: %s", call, err, stdout)
	}
	if err := testutil.CompileSchema(t, testutil.ReportSchema).Validate(doc); err != nil {
		t.Errorf("%s report fails %s: %v\nstdout: %s", call, testutil.ReportSchema, err, stdout)
	}
	var report cliReport
	if err := json.NewDecoder(bytes.NewReader(stdout)).Decode(&report); err != nil {
		t.Fatalf("%s stdout does not decode as a report: %v\nstdout: %s", call, err, stdout)
	}
	return report
}

// cliCheckRecoveryReport checks the report for a run that finds the node
// UNHEALTHY: a RECOVERY_REPORT that stays OPEN, with this run's UNHEALTHY
// detection status, a recovery guide, and the journey ID added by the
// orchestrator.
func cliCheckRecoveryReport(t *testing.T, call string, report cliReport) {
	t.Helper()
	if report.ReportType != "RECOVERY_REPORT" || report.JourneyStatus != "OPEN" {
		t.Errorf("%s report_type, journey_status = %q, %q, want %q, %q", call, report.ReportType, report.JourneyStatus, "RECOVERY_REPORT", "OPEN")
	}
	if report.LatestDetectionResult == nil || report.LatestDetectionResult.Status != "UNHEALTHY" {
		t.Fatalf("%s latest_detection_result = %+v, want status %q", call, report.LatestDetectionResult, "UNHEALTHY")
	}
	if report.RecoveryGuide == nil {
		t.Fatalf("%s has no recovery_guide, want one", call)
	}
	if report.JourneyID == "" {
		t.Fatalf("%s journey_id = %q, want the journey's ID", call, report.JourneyID)
	}
}

// checkJourneyStaysOpen checks the state directory after call, a run that
// recommended a recovery action in journey journeyID. The orchestrator
// keeps that journey open in journey/, with the four history files
// of Data Storage, and archives nothing.
func (e *cliEnv) checkJourneyStaysOpen(t *testing.T, call, journeyID string) {
	t.Helper()
	dir := filepath.Join(e.stateDir, "journey")
	if got := testutil.ListDir(t, dir); !slices.Equal(got, cliHistoryFiles) {
		t.Fatalf("after %s, journey/ holds %q, want %q", call, got, cliHistoryFiles)
	}
	if got := testutil.ReadJourney(t, dir).JourneyID; got != journeyID {
		t.Errorf("after %s, journey/ holds journey %q, want %q from the report", call, got, journeyID)
	}
	if got := testutil.ListDir(t, filepath.Join(e.stateDir, "archive")); len(got) != 0 {
		t.Errorf("after %s, archive/ holds %q, want nothing archived", call, got)
	}
}

// cliRnRDescription returns the description payload of command, a
// report-host-as-faulty command. gce-report-faulty-plugin puts it in the
// first --fault-reasons flag, whose value is single quoted and
// starts with ^|^ so that | splits its key=value entries. The JSON escapes
// both ' and | inside its strings, so neither ends the value early.
func cliRnRDescription(t *testing.T, call, command string) cliRnRPayload {
	t.Helper()
	_, quoted, ok := strings.Cut(command, " --fault-reasons='")
	if !ok {
		t.Fatalf("%s command %q has no single quoted --fault-reasons flag", call, command)
	}
	value, _, ok := strings.Cut(quoted, "'")
	if !ok {
		t.Fatalf("%s command %q leaves its --fault-reasons quote open", call, command)
	}
	entries, ok := strings.CutPrefix(value, "^|^")
	if !ok {
		t.Fatalf("%s --fault-reasons value %q does not start with ^|^", call, value)
	}
	for entry := range strings.SplitSeq(entries, "|") {
		desc, ok := strings.CutPrefix(entry, "description=")
		if !ok {
			continue
		}
		var p cliRnRPayload
		if err := json.Unmarshal([]byte(desc), &p); err != nil {
			t.Fatalf("%s description %s is not JSON: %v", call, desc, err)
		}
		return p
	}
	t.Fatalf("%s --fault-reasons value %q has no description", call, value)
	return cliRnRPayload{}
}

// cliTreeFiles returns the contents of each regular file under dir, by its
// slash-separated path from dir's parent, which is how a tarball of dir names
// it.
func cliTreeFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	parent := filepath.Dir(dir)
	files := make(map[string]string)
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(parent, path)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = string(b)
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
	return files
}

// cliTarFiles returns the contents of each regular file in the gzip-compressed
// tar file at path, by entry name. It fails the test unless path is valid gzip
// and tar, and flags any entry that is not top/ or under it.
func cliTarFiles(t *testing.T, path, top string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer func() { _ = f.Close() }()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("%s is not gzip: %v", path, err)
	}
	defer func() { _ = zr.Close() }()
	tr := tar.NewReader(zr)
	files := make(map[string]string)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("read the next entry of %s: %v", path, err)
		}
		if name := strings.TrimSuffix(hdr.Name, "/"); name != top && !strings.HasPrefix(name, top+"/") {
			t.Errorf("%s holds %q, want every entry under %s/", path, hdr.Name, top)
		}
		if !hdr.FileInfo().Mode().IsRegular() {
			continue
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read %s from %s: %v", hdr.Name, path, err)
		}
		files[hdr.Name] = string(b)
	}
	// Reading the stream to its end makes gzip check its trailer.
	if _, err := io.Copy(io.Discard, zr); err != nil {
		t.Fatalf("read the end of %s: %v", path, err)
	}
	return files
}

// cliCheckHealthyDetection checks that s is a HEALTHY detection summary with
// at least one passing check and no failed or not-run checks.
func cliCheckHealthyDetection(t *testing.T, call string, s *cliDetectionSummary) {
	t.Helper()
	if s == nil || s.Status != "HEALTHY" {
		t.Errorf("%s latest_detection_result = %+v, want status %q", call, s, "HEALTHY")
	}
	// The fake prints the tool's all-PASS output, so no check fails or
	// goes without a result. A check the plugin left out would be
	// NO_RESULT and listed in not_run_checks.
	if s == nil {
		return
	}
	if s.FailCount != 0 || s.NoResultCount != 0 {
		t.Errorf("%s fail_count, no_result_count = %d, %d, want 0, 0", call, s.FailCount, s.NoResultCount)
	}
	if len(s.NotRunChecks) != 0 {
		t.Errorf("%s not_run_checks = %s, want none", call, s.NotRunChecks)
	}
	// HEALTHY needs at least 1
	// passing check, since a run with no passing and no failing check
	// is a run error.
	if s.PassCount < 1 {
		t.Errorf("%s pass_count = %d, want at least 1", call, s.PassCount)
	}
}

// cliCheckPassReport checks the report for a run that finds the node HEALTHY:
// a closed PASS_REPORT with this run's HEALTHY detection summary, no
// diagnosis, an RFC 3339 timestamp, and the journey ID added by the
// orchestrator.
func cliCheckPassReport(t *testing.T, call string, report cliReport) {
	t.Helper()
	if report.ReportType != "PASS_REPORT" {
		t.Errorf("%s report_type = %q, want %q", call, report.ReportType, "PASS_REPORT")
	}
	// A PASS_REPORT is CLOSED, carries this run's HEALTHY
	// detection status, and has no diagnosis.
	if report.JourneyStatus != "CLOSED" {
		t.Errorf("%s journey_status = %q, want %q", call, report.JourneyStatus, "CLOSED")
	}
	cliCheckHealthyDetection(t, call, report.LatestDetectionResult)
	if report.LatestDiagnosticResult != nil {
		t.Errorf("%s latest_diagnostic_result = %s, want none", call, report.LatestDiagnosticResult)
	}
	// The orchestrator adds the journey ID and the
	// timestamp, which the schema gives in RFC 3339.
	if _, err := time.Parse(time.RFC3339, report.Timestamp); err != nil {
		t.Errorf("%s timestamp = %q, want RFC 3339: %v", call, report.Timestamp, err)
	}
	if report.JourneyID == "" {
		t.Fatalf("%s journey_id = %q, want the journey's ID", call, report.JourneyID)
	}
}

// checkJourneyArchived checks the state directory after call, a run that found
// the node HEALTHY. The orchestrator moves the journey from journey/ to
// archive/<journey_id>/, a folder with the four history files.
func (e *cliEnv) checkJourneyArchived(t *testing.T, call, journeyID string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(e.stateDir, "journey")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("after %s, os.Stat(journey) error = %v, want %v", call, err, os.ErrNotExist)
	}
	if got := testutil.ListDir(t, filepath.Join(e.stateDir, "archive", journeyID)); !slices.Equal(got, cliHistoryFiles) {
		t.Errorf("after %s, archive/%s holds %q, want %q", call, journeyID, got, cliHistoryFiles)
	}
}

// TestCLIHealthyNodePasses runs a healthy node through the compiled CLI: two
// runs on one state directory, with the fake health-validation printing the
// all-PASS output and the fake metadata server reporting no maintenance. Each
// run passes with no check failing or left without a result, closes and
// archives its own journey, and neither touches the log directory.
func TestCLIHealthyNodePasses(t *testing.T) {
	env := newCLIEnv(t)
	env.installPlugins(t, cliHealthyFakes())

	var ids []string
	for run := 1; run <= 2; run++ {
		call := fmt.Sprintf("gpu-health-recovery run #%d", run)
		res := env.run(t, env.flags())
		// A run that finished exits 0 and prints
		// one SummaryReport as JSON on stdout.
		if res.exitCode != 0 {
			t.Fatalf("%s exit code = %d, want 0\nstdout: %s\nstderr: %s", call, res.exitCode, res.stdout, res.stderr)
		}
		report := cliParseReport(t, call, res.stdout)
		cliCheckPassReport(t, call, report)
		ids = append(ids, report.JourneyID)
		env.checkJourneyArchived(t, call, report.JourneyID)
	}

	// Each plain run starts a new journey (README), and both are archived.
	if ids[0] == ids[1] {
		t.Errorf("both runs report journey_id %q, want a new journey per run", ids[0])
	}
	if got, want := testutil.ListDir(t, filepath.Join(env.stateDir, "archive")), slices.Sorted(slices.Values(ids)); !slices.Equal(got, want) {
		t.Errorf("after both runs, archive/ holds %q, want %q", got, want)
	}
	// The story leaves --log-dir untouched: only recovery plugins that ask for
	// journey logs get them written there (README).
	if got := testutil.ListDir(t, env.logDir); len(got) != 0 {
		t.Errorf("after both runs, the log directory holds %q, want it untouched", got)
	}
	checkNoIdentityRequests(t, "TestCLIHealthyNodePasses", env.mds)
}

// TestCLIUsageErrorGoesToStderr runs the CLI with a bad command line. It must
// exit 1 with the reason and the usage text on stderr and nothing on stdout,
// before it loads the spec or touches the state directory. Every row stages
// the same healthy install as TestCLIHealthyNodePasses and keeps --spec valid,
// so a CLI that ignored the bad flag would run, exit 0, print a report and
// write the state directory, and the checks below would catch it. The CLI also
// checks its flags before it reads --cloud-config or queries the metadata
// server for the platform or node identity. Leaving --platform out is not a
// usage error, but an empty --platform="" is.
func TestCLIUsageErrorGoesToStderr(t *testing.T) {
	// A CLI that read this --cloud-config before checking its flags would print
	// the cloud config error on stdout.
	invalidCloudConfig := cliWriteFile(t, "cloud_config.json", `{"metadata_host": "https://169.254.169.254"}`)
	tests := []struct {
		name string
		edit func(flags map[string]string)
	}{
		{name: "empty_platform", edit: func(f map[string]string) { f["platform"] = "" }},
		{name: "empty_platform_with_invalid_cloud_config", edit: func(f map[string]string) {
			f["platform"] = ""
			f["cloud-config"] = invalidCloudConfig
		}},
		// A CLI that queried the metadata server before checking its flags
		// would send lookup requests to env.mds, the cloud config's
		// metadata_host.
		{name: "empty_platform_without_identity_flags", edit: func(f map[string]string) {
			f["platform"] = ""
			delete(f, "instance-name")
			delete(f, "zone")
		}},
		{name: "empty_instance_name", edit: func(f map[string]string) { f["instance-name"] = "" }},
		{name: "empty_zone", edit: func(f map[string]string) { f["zone"] = "" }},
		{name: "empty_cloud_config", edit: func(f map[string]string) { f["cloud-config"] = "" }},
		// metadata_host is configured via --cloud-config, not as a CLI flag.
		{name: "unsupported_metadata_host_flag", edit: func(f map[string]string) { f["metadata-host"] = "127.0.0.1" }},
		{name: "malformed_instance_name", edit: func(f map[string]string) { f["instance-name"] = "Bad_Name" }},
		// --zone is a bare zone
		// name with the instance name's syntax (lowercase letters, digits and
		// '-') or projects/<project>/zones/<zone>.
		{name: "malformed_zone", edit: func(f map[string]string) { f["zone"] = "us_central1_a" }},
		{name: "project_number_with_leading_zero", edit: func(f map[string]string) { f["project-number"] = "0123" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newCLIEnv(t)
			env.installPlugins(t, cliHealthyFakes())
			flags := env.flags()
			tc.edit(flags)
			call := fmt.Sprintf("gpu-health-recovery run (%s)", tc.name)

			res := env.run(t, flags)
			if res.exitCode != 1 {
				t.Errorf("%s exit code = %d, want 1", call, res.exitCode)
			}
			if len(res.stdout) != 0 {
				t.Errorf("%s stdout = %q, want nothing", call, res.stdout)
			}
			if len(bytes.TrimSpace(res.stderr)) == 0 {
				t.Errorf("%s stderr = %q, want the reason and the usage text", call, res.stderr)
			}
			if got := testutil.ListDir(t, env.stateDir); len(got) != 0 {
				t.Errorf("%s left %q in the state directory, want it untouched", call, got)
			}
			checkNoIdentityRequests(t, call, env.mds)
		})
	}
}

// TestCLIPendingMaintenanceRecommendsEmergentMaintenance runs the compiled CLI
// while the fake metadata server reports emergent maintenance that is pending
// and that the customer can start now, and health-validation passes every
// check. The real gce-emergent-maintenance-plugin turns that answer into a
// failing emergent_maintenance_pending, and the run recommends approve-emergent-maintenance
// with the command the plugin formats from the instance name and zone the CLI
// got by flag.
func TestCLIPendingMaintenanceRecommendsEmergentMaintenance(t *testing.T) {
	env := newCLIEnv(t)
	fakes := cliHealthyFakes()
	fakes.mds = []fakemds.Step{{Body: cliPendingMaintenance}}
	env.installPlugins(t, fakes)

	call := "gpu-health-recovery run (pending maintenance)"
	res := env.run(t, env.flags())
	// A run that finished exits 0 and prints one
	// SummaryReport as JSON on stdout.
	if res.exitCode != 0 {
		t.Fatalf("%s exit code = %d, want 0\nstdout: %s\nstderr: %s", call, res.exitCode, res.stdout, res.stderr)
	}
	report := cliParseReport(t, call, res.stdout)
	cliCheckRecoveryReport(t, call, report)

	// PENDING, UNSCHEDULED maintenance that can be rescheduled sets
	// emergent_maintenance_pending to true, which fails emergent_maintenance_pending on the
	// node (health_recovery_spec.yaml, crit-emergent-maintenance-pending). The all-PASS
	// output fails no other check.
	node := map[string]any{"node": map[string]any{}}
	wantFailed := []cliCheckGroup{{
		TestID: "emergent-maintenance-check",
		Checks: []cliCheck{{
			Entity:  node,
			CheckID: "emergent_maintenance_pending",
			Result:  "FAIL",
			Values: map[string]any{
				"maintenance_status":           "PENDING",
				"maintenance_type":             "UNSCHEDULED",
				"can_reschedule":               true,
				"emergent_maintenance_pending": true,
			},
		}},
	}}
	if got := report.LatestDetectionResult.FailCount; got != 1 {
		t.Errorf("%s fail_count = %d, want 1", call, got)
	}
	if diff := cmp.Diff(wantFailed, report.LatestDetectionResult.FailedChecks); diff != "" {
		t.Errorf("%s failed_checks (-want +got):\n%s", call, diff)
	}

	// gce-emergent-maintenance-plugin formats "gcloud compute instances
	// perform-maintenance <instance_name> --zone=<zone>" from the node in its
	// request, which holds the instance name and zone the CLI got by flag.
	// approve-emergent-maintenance is a TERMINAL_ESCALATION on the node, so
	// the guide has no retest suite and gets the terminal message.
	wantGuide := &cliRecoveryGuide{
		ActionID:        testutil.ActionEM,
		Targets:         []map[string]any{node},
		RecoveryCommand: "gcloud compute instances perform-maintenance " + cliInstance + " --zone=" + cliZone,
		CustomerMessage: strings.ReplaceAll(testutil.TerminalMessage, "<checks and targets>", "emergent_maintenance_pending on the node"),
	}
	if diff := cmp.Diff(wantGuide, report.RecoveryGuide); diff != "" {
		t.Errorf("%s recovery_guide (-want +got):\n%s", call, diff)
	}

	env.checkJourneyStaysOpen(t, call, report.JourneyID)
	// Execute writes a journey log only for an action that requests the
	// journey context, and approve-emergent-maintenance does not set
	// requireJourneyContext in health_recovery_spec.yaml.
	if got := testutil.ListDir(t, env.logDir); len(got) != 0 {
		t.Errorf("after %s, the log directory holds %q, want it untouched", call, got)
	}
	checkNoIdentityRequests(t, call, env.mds)
}

// TestCLIResolvesNodeIdentityFromMetadataServer omits --platform,
// --instance-name and --zone so the CLI resolves all three from a dedicated
// identity fake metadata server (the --cloud-config metadata_host): the
// platform from instance/machine-type through the shipped
// machine_type_platforms, then the instance name and bare zone.
// gce-emergent-maintenance-plugin reads pending maintenance from env.mds
// (plugin config), proving neither reads the other's metadata server.
func TestCLIResolvesNodeIdentityFromMetadataServer(t *testing.T) {
	tests := []struct {
		name         string
		machineType  string
		wantPlatform string
		wantFails    int
	}{
		// Under gb300 thresholds only emergent_maintenance_pending fails.
		{name: "a4x_maxgpu_4g_metal_to_gb300", machineType: "a4x-maxgpu-4g-metal", wantPlatform: "gb300", wantFails: 1},
		{name: "a4x_maxgpu_4g_metal_nolssd_to_gb300", machineType: "a4x-maxgpu-4g-metal-nolssd", wantPlatform: "gb300", wantFails: 1},
		// Under gb200 thresholds the 4-GPU gb300 fixture also fails each GPU's
		// gpu_power_limit check (1 + 4 = 5), confirming engine.New received
		// platform=gb200 from the shipped map.
		{name: "a4x_highgpu_4g_to_gb200", machineType: "a4x-highgpu-4g", wantPlatform: "gb200", wantFails: 5},
		{name: "a4x_highgpu_4g_nolssd_to_gb200", machineType: "a4x-highgpu-4g-nolssd", wantPlatform: "gb200", wantFails: 5},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newCLIEnv(t)
			fakes := cliHealthyFakes()
			fakes.mds = []fakemds.Step{{Body: cliPendingMaintenance}}
			env.installPlugins(t, fakes)

			identityMDS, err := fakemds.Start()
			if err != nil {
				t.Fatalf("fakemds.Start() unexpected error: %v", err)
			}
			t.Cleanup(identityMDS.Close)

			const (
				wantInstance = "mds-smoke-node"
				wantZone     = "us-west1-b"
			)
			identityMDS.Handle(cliMachineTypePath, fakemds.Step{Body: "projects/123456789/machineTypes/" + tc.machineType + "\n"})
			identityMDS.Handle(cliIdentityNamePath, fakemds.Step{Body: wantInstance + "\n"})
			identityMDS.Handle(cliIdentityZonePath, fakemds.Step{Body: "projects/123456789/zones/" + wantZone + "\n"})

			flags := env.flags()
			delete(flags, "platform")
			delete(flags, "instance-name")
			delete(flags, "zone")
			flags["cloud-config"] = cliWritePlatformCloudConfig(t, identityMDS.Addr())

			call := fmt.Sprintf("gpu-health-recovery run (%s)", tc.name)
			res := env.run(t, flags)
			if res.exitCode != 0 {
				t.Fatalf("%s exit code = %d, want 0\nstdout: %s\nstderr: %s", call, res.exitCode, res.stdout, res.stderr)
			}
			report := cliParseReport(t, call, res.stdout)
			cliCheckRecoveryReport(t, call, report)

			if got := report.LatestDetectionResult.FailCount; got != tc.wantFails {
				t.Errorf("%s fail_count = %d, want %d under the %s thresholds", call, got, tc.wantFails, tc.wantPlatform)
			}
			if want := "platform=" + tc.wantPlatform; !bytes.Contains(res.stderr, []byte(want)) {
				t.Errorf("%s stderr does not log %q; stderr:\n%s", call, want, res.stderr)
			}
			wantCmd := "gcloud compute instances perform-maintenance " + wantInstance + " --zone=" + wantZone
			if report.RecoveryGuide.RecoveryCommand != wantCmd {
				t.Errorf("%s recovery_command = %q, want %q", call, report.RecoveryGuide.RecoveryCommand, wantCmd)
			}
			var gotPaths []string
			for _, req := range identityMDS.Requests() {
				if req.Method != "GET" || req.Header.Get("Metadata-Flavor") != "Google" {
					t.Errorf("%s unexpected identityMDS request: %+v", call, req)
				}
				gotPaths = append(gotPaths, req.Path)
			}
			if want := []string{cliMachineTypePath, cliIdentityNamePath, cliIdentityZonePath}; !slices.Equal(gotPaths, want) {
				t.Errorf("%s identityMDS paths = %q, want %q", call, gotPaths, want)
			}
			checkNoIdentityRequests(t, call, env.mds)
		})
	}
}

// TestCLIUnmappedMachineTypeFails omits --platform, --instance-name and --zone
// on an instance whose machine type is not in the shipped
// machine_type_platforms map (including an unmapped variant sharing a prefix).
// The run exits 1 with a resolving platform error naming the machine type, the
// cloud config and --platform, after asking only for instance/machine-type,
// and leaves the state directory untouched.
func TestCLIUnmappedMachineTypeFails(t *testing.T) {
	for _, mt := range []string{"a3-highgpu-8g", "a4x-highgpu-4g-other"} {
		t.Run(mt, func(t *testing.T) {
			env := newCLIEnv(t)
			env.installPlugins(t, cliHealthyFakes())

			identityMDS, err := fakemds.Start()
			if err != nil {
				t.Fatalf("fakemds.Start() unexpected error: %v", err)
			}
			t.Cleanup(identityMDS.Close)
			identityMDS.Handle(cliMachineTypePath, fakemds.Step{Body: "projects/123456789/machineTypes/" + mt + "\n"})
			identityMDS.Handle(cliIdentityNamePath, fakemds.Step{Body: cliInstance + "\n"})
			identityMDS.Handle(cliIdentityZonePath, fakemds.Step{Body: "projects/123456789/zones/" + cliZone + "\n"})

			config := cliWritePlatformCloudConfig(t, identityMDS.Addr())
			flags := env.flags()
			delete(flags, "platform")
			delete(flags, "instance-name")
			delete(flags, "zone")
			flags["cloud-config"] = config

			call := fmt.Sprintf("gpu-health-recovery run (unmapped %s)", mt)
			res := env.run(t, flags)
			cliCheckRunError(t, call, res, []string{"resolving platform: ", fmt.Sprintf("machine type %q", mt), strconv.Quote(config)}, "--platform")
			if got := testutil.ListDir(t, env.stateDir); len(got) != 0 {
				t.Errorf("%s left %q in the state directory, want it untouched", call, got)
			}
			var gotPaths []string
			for _, req := range identityMDS.Requests() {
				gotPaths = append(gotPaths, req.Path)
			}
			if want := []string{cliMachineTypePath}; !slices.Equal(gotPaths, want) {
				t.Errorf("%s identityMDS paths = %q, want %q", call, gotPaths, want)
			}
			checkNoIdentityRequests(t, call, env.mds)
		})
	}
}

// TestCLIExplicitIdentityFlagsNeedNoCloudConfig runs the compiled CLI with
// --platform, --instance-name and --zone and no --cloud-config, as a user who
// passes them would, and checks that the run succeeds without a cloud config.
// It does not check env.mds: with --cloud-config omitted, a stray read would
// go to /etc/gpu-health-recovery/cloud_config.json and a stray request to
// 169.254.169.254, never to env.mds. The cmd/gpu_health_recovery unit tests
// prove that such a run reads no default file and sends no metadata server
// request, and TestCLIHealthyNodePasses checks that the compiled CLI sends
// env.mds no lookup request when --cloud-config points at it.
func TestCLIExplicitIdentityFlagsNeedNoCloudConfig(t *testing.T) {
	env := newCLIEnv(t)
	env.installPlugins(t, cliHealthyFakes())
	flags := env.flags()
	delete(flags, "cloud-config")

	call := "gpu-health-recovery run (identity flags, no --cloud-config)"
	res := env.run(t, flags)
	if res.exitCode != 0 {
		t.Fatalf("%s exit code = %d, want 0\nstdout: %s\nstderr: %s", call, res.exitCode, res.stdout, res.stderr)
	}
	report := cliParseReport(t, call, res.stdout)
	cliCheckPassReport(t, call, report)
	env.checkJourneyArchived(t, call, report.JourneyID)
}

// TestCLIAcceptsShippedCloudConfig runs the compiled CLI with --cloud-config
// naming the shipped engine/cmd/gpu_health_recovery/cloud_config.json as is,
// the file make install copies to /etc/gpu-health-recovery/cloud_config.json,
// and with --platform, --instance-name and --zone given, so the run needs no
// metadata server. The CLI reads and checks an explicit --cloud-config even
// then, so the run passes only if the CLI accepts the shipped file.
func TestCLIAcceptsShippedCloudConfig(t *testing.T) {
	env := newCLIEnv(t)
	env.installPlugins(t, cliHealthyFakes())
	flags := env.flags()
	flags["cloud-config"] = cliAbs(t, testutil.RootPath(cliShippedCloudConfig))

	call := "gpu-health-recovery run --cloud-config=<shipped cloud_config.json>"
	res := env.run(t, flags)
	if res.exitCode != 0 {
		t.Fatalf("%s exit code = %d, want 0\nstdout: %s\nstderr: %s", call, res.exitCode, res.stdout, res.stderr)
	}
	cliCheckPassReport(t, call, cliParseReport(t, call, res.stdout))
}

// TestShippedCloudConfigMatchesSpec checks the shipped cloud config against
// the shipped HealthRecoverySpec both ways: every platform mapped in
// engine/cmd/gpu_health_recovery/cloud_config.json must be listed in
// metadata.targetPlatform, and every platform in metadata.targetPlatform must
// have at least one machine type mapped to it.
func TestShippedCloudConfigMatchesSpec(t *testing.T) {
	cfgData, err := os.ReadFile(testutil.RootPath(cliShippedCloudConfig))
	if err != nil {
		t.Fatalf("read %s: %v", cliShippedCloudConfig, err)
	}
	var cfg struct {
		Platforms map[string]string `json:"machine_type_platforms"`
	}
	if err := json.Unmarshal(cfgData, &cfg); err != nil || len(cfg.Platforms) == 0 {
		t.Fatalf("parse %s = (%v, %v), want non-empty machine_type_platforms", cliShippedCloudConfig, cfg.Platforms, err)
	}

	specData, err := os.ReadFile(testutil.RootPath(testutil.SpecFile))
	if err != nil {
		t.Fatalf("read %s: %v", testutil.SpecFile, err)
	}
	var spec struct {
		Metadata struct {
			TargetPlatform []string `yaml:"targetPlatform"`
		} `yaml:"metadata"`
	}
	if err := yaml.Unmarshal(specData, &spec); err != nil {
		t.Fatalf("parse %s: %v", testutil.SpecFile, err)
	}

	targets := spec.Metadata.TargetPlatform
	mapped := map[string]bool{}
	for mt, platform := range cfg.Platforms {
		if !slices.Contains(targets, platform) {
			t.Errorf("%s maps %q to %q, which is not in %s metadata.targetPlatform %q", cliShippedCloudConfig, mt, platform, testutil.SpecFile, targets)
		}
		mapped[platform] = true
	}
	for _, platform := range targets {
		if !mapped[platform] {
			t.Errorf("%s metadata.targetPlatform lists %q, but no entry in %s maps to it", testutil.SpecFile, platform, cliShippedCloudConfig)
		}
	}
}

// TestCLICloudConfigErrors runs the compiled CLI with a --cloud-config it
// cannot use. Each run exits 1 with {"error": "invalid cloud config: ..."} on
// stdout, naming the file and the reason, and stops before it queries the
// metadata server or touches the state directory. A file that cannot be read
// or parsed gets no "; pass" hint even when lookup flags are omitted, because
// the CLI reads an explicit --cloud-config even when all three are given.
// Only a valid file with no machine_type_platforms, when --platform is
// omitted, ends with "; pass --platform". Each file that exists names env.mds
// as metadata_host, so a CLI that used part of it would send env.mds lookup
// requests.
func TestCLICloudConfigErrors(t *testing.T) {
	tests := []struct {
		name     string
		content  string   // The --cloud-config file, with {mds} for env.mds; "" means no file.
		omit     []string // Lookup flags to leave out.
		wantErr  string
		wantHint string // Flags after "; pass "; "" means no hint.
	}{
		{name: "missing_file_with_identity_flags", wantErr: "no such file or directory"},
		{name: "missing_file_without_identity_flags", omit: []string{"instance-name", "zone"}, wantErr: "no such file or directory"},
		{name: "https_metadata_host_without_identity_flags", content: `{"metadata_host": "https://{mds}"}`, omit: []string{"instance-name", "zone"}, wantErr: `scheme "https" is not supported`},
		{name: "unknown_key_without_zone", content: `{"metadata_host": "{mds}", "metadataHost": "{mds}"}`, omit: []string{"zone"}, wantErr: `unknown key "metadataHost"`},
		{name: "duplicate_key_without_instance_name", content: `{"metadata_host": "{mds}", "metadata_host": "{mds}"}`, omit: []string{"instance-name"}, wantErr: `duplicate key "metadata_host"`},
		{name: "no_platforms_without_platform", content: `{"metadata_host": "{mds}"}`, omit: []string{"platform"}, wantErr: "machine_type_platforms is required when --platform is omitted", wantHint: "--platform"},
		{name: "bad_machine_type_key_without_lookup_flags", content: `{"metadata_host": "{mds}", "machine_type_platforms": {"a4x-highgpu-": "gb200"}}`, omit: []string{"platform", "instance-name", "zone"}, wantErr: `machine_type_platforms key "a4x-highgpu-"`},
		{name: "empty_platforms_with_lookup_flags", content: `{"metadata_host": "{mds}", "machine_type_platforms": {}}`, wantErr: "machine_type_platforms must not be empty"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newCLIEnv(t)
			env.installPlugins(t, cliHealthyFakes())
			path := filepath.Join(cliAbs(t, t.TempDir()), "cloud_config.json")
			if tc.content != "" {
				path = cliWriteFile(t, "cloud_config.json", strings.ReplaceAll(tc.content, "{mds}", env.mds.Addr()))
			}
			flags := env.flags()
			flags["cloud-config"] = path
			for _, name := range tc.omit {
				delete(flags, name)
			}

			call := fmt.Sprintf("gpu-health-recovery run (%s)", tc.name)
			res := env.run(t, flags)
			cliCheckRunError(t, call, res, []string{"invalid cloud config: " + strconv.Quote(path) + ": ", tc.wantErr}, tc.wantHint)
			if got := testutil.ListDir(t, env.stateDir); len(got) != 0 {
				t.Errorf("%s left %q in the state directory, want it untouched", call, got)
			}
			checkNoIdentityRequests(t, call, env.mds)
		})
	}
}

// checkJourneyLogTarball checks the journey log directory and packaged tarball
// written under --log-dir for journeyID, and returns the tarball's path.
func (e *cliEnv) checkJourneyLogTarball(t *testing.T, call, journeyID string) string {
	t.Helper()
	// report-faulty-host sets
	// requireJourneyContext, so Execute writes the histories as one JSON file,
	// journey_logs/<journey_id>/history_journey.json under --log-dir, and
	// makes journey_logs/ and <journey_id>/ with mode 0700.
	// Journey log packaging: the plugin writes
	// <journey_id>.tar.gz next to that directory through a temporary file it
	// renames into place, so nothing else is left there.
	logs := filepath.Join(e.logDir, "journey_logs")
	journeyLog := filepath.Join(logs, journeyID)
	tarball := journeyLog + ".tar.gz"
	if got, want := testutil.ListDir(t, e.logDir), []string{"journey_logs"}; !slices.Equal(got, want) {
		t.Errorf("after %s, the log directory holds %q, want %q", call, got, want)
	}
	if got, want := testutil.ListDir(t, logs), []string{journeyID, journeyID + ".tar.gz"}; !slices.Equal(got, want) {
		t.Errorf("after %s, journey_logs/ holds %q, want %q", call, got, want)
	}
	for _, dir := range []string{logs, journeyLog} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("after %s, os.Stat(%s) unexpected error: %v", call, dir, err)
		}
		if got, want := info.Mode().Perm(), fs.FileMode(0o700); got != want {
			t.Errorf("after %s, %s has mode %v, want %v", call, dir, got, want)
		}
	}
	raw, err := os.ReadFile(filepath.Join(journeyLog, "history_journey.json"))
	if err != nil {
		t.Fatalf("after %s, read the journey log: %v", call, err)
	}
	var histories map[string]any
	if err := json.Unmarshal(raw, &histories); err != nil || len(histories) == 0 {
		t.Errorf("after %s, history_journey.json does not decode as a JSON object holding the histories (error: %v)", call, err)
	}
	// Journey log packaging: the tarball holds every
	// file of the journey log directory byte for byte, under one top-level
	// <journey_id>/ folder.
	if diff := cmp.Diff(cliTreeFiles(t, journeyLog), cliTarFiles(t, tarball, journeyID)); diff != "" {
		t.Errorf("after %s, %s differs from the journey log directory (-directory +tarball):\n%s", call, tarball, diff)
	}
	return tarball
}

// TestCLIAllFailReportsFaultyHost runs the compiled CLI while the fake
// health-validation prints a checked-in output with failing checks and exits
// 1, and the metadata server reports no maintenance. The run still finishes
// with a RECOVERY_REPORT for report-faulty-host whose command the real
// gce-report-faulty-plugin formats, and leaves the journey log and its tarball
// under --log-dir.
func TestCLIAllFailReportsFaultyHost(t *testing.T) {
	env := newCLIEnv(t)
	fakes := cliHealthyFakes()
	fakes.hvFixture, fakes.hvExit = cliHVAllFail, 1
	env.installPlugins(t, fakes)

	call := "gpu-health-recovery run (health-validation exits 1)"
	res := env.run(t, env.flags())
	// Exit 1 from health-validation still comes with a verdict, and
	// dsx-hv-plugin exits 0 with its response. So the run finishes, exits 0
	// and prints one SummaryReport.
	if res.exitCode != 0 {
		t.Fatalf("%s exit code = %d, want 0\nstdout: %s\nstderr: %s", call, res.exitCode, res.stdout, res.stderr)
	}
	report := cliParseReport(t, call, res.stdout)
	cliCheckRecoveryReport(t, call, report)
	// UNHEALTHY means at least 1
	// failing check.
	if got := report.LatestDetectionResult.FailCount; got < 1 {
		t.Errorf("%s fail_count = %d, want at least 1", call, got)
	}

	// Recovery picks the untried step with the lowest priority across the
	// failing verdicts. In
	// health_recovery_spec.yaml every ladder starts at reboot-os,
	// priority 3, except two. emergent_maintenance_pending starts at
	// approve-emergent-maintenance, but maintenance passes here, and the fatal
	// gpu_xid_142 starts at report-faulty-host, priority 2. With XID 142 among
	// the failures the step is report-faulty-host, a TERMINAL_ESCALATION on
	// the node with no retest suite.
	guide := report.RecoveryGuide
	wantGuide := &cliRecoveryGuide{ActionID: testutil.ActionRnR, Targets: []map[string]any{{"node": map[string]any{}}}}
	if diff := cmp.Diff(wantGuide, guide, cmpopts.IgnoreFields(cliRecoveryGuide{}, "RecoveryCommand", "CustomerMessage")); diff != "" {
		t.Errorf("%s recovery_guide (-want +got):\n%s", call, diff)
	}
	// Command format: one line with the instance name
	// and zone from the request, then --disruption-schedule=IMMEDIATE, then
	// the --fault-reasons flag that carries the description, single quoted
	// and starting with the ^|^ delimiter.
	wantPrefix := "gcloud compute instances report-host-as-faulty " + cliInstance + " --zone=" + cliZone +
		" --disruption-schedule=IMMEDIATE --fault-reasons='^|^"
	if !strings.HasPrefix(guide.RecoveryCommand, wantPrefix) {
		t.Errorf("%s recovery_command = %q, want it to start with %q", call, guide.RecoveryCommand, wantPrefix)
	}

	env.checkJourneyStaysOpen(t, call, report.JourneyID)
	tarball := env.checkJourneyLogTarball(t, call, report.JourneyID)
	// R&R payload: the description is
	// version 1.1, has a health check for each failing check, and gives the
	// tarball's absolute path as log_path.
	desc := cliRnRDescription(t, call, guide.RecoveryCommand)
	if desc.Version != "1.1" || len(desc.HealthChecks) == 0 || desc.LogPath != tarball {
		t.Errorf("%s description version, health checks, log_path = %q, %d, %q, want %q, at least 1, %q",
			call, desc.Version, len(desc.HealthChecks), desc.LogPath, "1.1", tarball)
	}
	checkNoIdentityRequests(t, call, env.mds)
}

// TestCLISpecFlagOverridesShippedSpec runs one healthy install twice, first
// with the shipped spec and then with --spec naming a copy whose gpu_count
// criterion expects 8 GPUs instead of 4. The all-PASS output reports the 4
// GPUs the shipped spec expects, so a CLI that ignored --spec and kept the
// shipped rules would pass the node again. Only a CLI that loads the copy
// fails gpu_count and recommends the first step of its ladder.
func TestCLISpecFlagOverridesShippedSpec(t *testing.T) {
	env := newCLIEnv(t)
	env.installPlugins(t, cliHealthyFakes())

	// The shipped spec passes this node, as in TestCLIHealthyNodePasses, and a
	// HEALTHY run gives a PASS_REPORT.
	call := "gpu-health-recovery run (shipped spec)"
	res := env.run(t, env.flags())
	if res.exitCode != 0 {
		t.Fatalf("%s exit code = %d, want 0\nstdout: %s\nstderr: %s", call, res.exitCode, res.stdout, res.stderr)
	}
	if got := cliParseReport(t, call, res.stdout).ReportType; got != "PASS_REPORT" {
		t.Fatalf("%s report_type = %q, want %q", call, got, "PASS_REPORT")
	}

	// health_recovery_spec.yaml (testRegistry): crit-gpu-count passes when
	// gpu_count equals 4. The copy expects 8 instead. That is still an integer
	// threshold for an integer signal, so the copy stays valid against
	// health_recovery_spec.v1alpha1.schema.json and Detection's criterion rules.
	shipped, err := os.ReadFile(env.spec)
	if err != nil {
		t.Fatalf("read the shipped spec: %v", err)
	}
	const shippedRule = "value: 4  # threshold expected_gpu_count"
	if n := strings.Count(string(shipped), shippedRule); n != 1 {
		t.Fatalf("the shipped spec holds %q %d times, want once", shippedRule, n)
	}
	override := filepath.Join(cliAbs(t, t.TempDir()), "health_recovery_spec.yaml")
	edited := strings.Replace(string(shipped), shippedRule, "value: 8  # threshold expected_gpu_count", 1)
	if err := os.WriteFile(override, []byte(edited), 0o644); err != nil {
		t.Fatalf("write %s: %v", override, err)
	}

	// --spec names the HealthRecoverySpec the tool follows, and the
	// orchestrator loads it at startup. A copy it could not load would exit
	// 1 instead.
	flags := env.flags()
	flags["spec"] = override
	call = "gpu-health-recovery run --spec=<copy expecting 8 GPUs>"
	res = env.run(t, flags)
	if res.exitCode != 0 {
		t.Fatalf("%s exit code = %d, want 0\nstdout: %s\nstderr: %s", call, res.exitCode, res.stdout, res.stderr)
	}
	report := cliParseReport(t, call, res.stdout)
	cliCheckRecoveryReport(t, call, report)
	// The 4 GPUs no longer meet the copy's
	// criterion, so gpu_count is the only check that fails.
	var failed []string
	for _, group := range report.LatestDetectionResult.FailedChecks {
		for _, c := range group.Checks {
			failed = append(failed, c.CheckID)
		}
	}
	slices.Sort(failed)
	if diff := cmp.Diff([]string{"gpu_count"}, slices.Compact(failed)); diff != "" {
		t.Errorf("%s failing check IDs (-want +got):\n%s", call, diff)
	}
	// health_recovery_spec.yaml (verdictMappings): the gpu_count ladder starts
	// at reboot-os, a RESUME_AFTER_ACTION step on the node, and
	// passive-suite retests the verdict, and linux-os-reboot-plugin returns
	// "sudo systemctl reboot".
	wantGuide := &cliRecoveryGuide{
		ActionID:                    testutil.ActionReboot,
		Targets:                     []map[string]any{{"node": map[string]any{}}},
		RecoveryCommand:             "sudo systemctl reboot",
		NextValidationSuiteOnReturn: []string{"passive-suite"},
	}
	if diff := cmp.Diff(wantGuide, report.RecoveryGuide, cmpopts.IgnoreFields(cliRecoveryGuide{}, "CustomerMessage")); diff != "" {
		t.Errorf("%s recovery_guide (-want +got):\n%s", call, diff)
	}
	checkNoIdentityRequests(t, call, env.mds)
}
