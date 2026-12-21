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

//go:build linux

// This file holds the binary end-to-end harness for the dsx-hv-plugin
// plugin tests: it runs the real plugin binary with a request on stdin,
// points it at the fake health-validation binary through
// dsx-hv-plugin.config.json next to the plugin binary, and checks every
// output against the canonical test-plugin envelope schemas in spec/schema.
//
// The tests are black-box: they use only the stdin/stdout/stderr/exit-code
// contract and the fake's call log. Timing cases (fixed 5s backoff,
// process-group termination) use real time.

package runnertest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/spec/plugin/dsx_hv/e2etest/hvscenario"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

const (
	// pluginConfigName is the plugin config file read from the directory
	// containing the resolved plugin executable.
	pluginConfigName = "dsx-hv-plugin.config.json"

	// checkConfigName is the health-validation configuration file that the
	// plugin passes with --config, read from the same directory.
	checkConfigName = "dsx-hv-plugin.health-validation.yaml"

	// checkConfigFile is the check config that make install installs.
	checkConfigFile = "spec/plugin/dsx_hv/" + checkConfigName

	// hvPathEnv is a legacy env var name used to verify that environment
	// variables never override dsx-hv-plugin.config.json.
	hvPathEnv = "NVHV_HEALTH_VALIDATION_PATH"

	// pluginBinEnv and fakeHVBinEnv override where the tests find the
	// binaries. By default they are built with "go build" in TestMain.
	pluginBinEnv = "DSX_HV_PLUGIN_BIN"
	fakeHVBinEnv = "FAKE_HV_BIN"

	// testdataDir holds the fixtures shared with the plugin's unit tests.
	testdataDir = "spec/plugin/dsx_hv/testdata"
	// schemaDir holds the canonical test-plugin request and response envelope
	// v1 JSON schemas.
	schemaDir = "spec/schema"
	// goldenDir holds the E2E golden outputs.
	goldenDir = "spec/plugin/dsx_hv/testdata/golden"

	testID = "dsx-hv-passive-check"

	// envelopeSchemaVersion is the schema_version of every request and response
	// envelope.
	envelopeSchemaVersion = "v1"

	// fakeBinaryVersion is what the fake prints for `version --short` by
	// default, with a trailing newline that the plugin must trim.
	fakeBinaryVersion = "v0.4.0-fake"

	// backoff is the fixed delay before each retry.
	backoff = 5 * time.Second
	// backoffSlack bounds how much later than backoff the next attempt may
	// start (process start-up and scheduling noise).
	backoffSlack = 1500 * time.Millisecond
)

// pluginVersionRE is the expected plugin_version format.
var pluginVersionRE = regexp.MustCompile(`^dsx-hv-plugin v\d+\.\d+\.\d+\S* \(commit [0-9a-f]{7,}\)$`)

// envelope is the response envelope the plugin writes to stdout. Pointers
// tell an absent body from a present one.
type envelope struct {
	SchemaVersion string       `json:"schema_version"`
	Response      *response    `json:"response"`
	Error         *pluginError `json:"error"`
}

// response is the response body of the envelope. Pointers tell omitted fields
// from empty ones.
type response struct {
	PluginVersion string        `json:"plugin_version"`
	Measurements  []measurement `json:"measurements"`
	RawOutput     string        `json:"raw_output"`
}

type measurement struct {
	CheckID  string         `json:"check_id"`
	Entity   entity         `json:"entity"`
	Error    *string        `json:"error"`
	Values   map[string]any `json:"values"`
	Messages []string       `json:"messages"`
}

type entity struct {
	Node *map[string]any `json:"node"`
	GPU  *gpuRef         `json:"gpu"`
}

type gpuRef struct {
	BusID *string      `json:"bus_id"`
	UUID  *string      `json:"uuid"`
	Index *json.Number `json:"index"`
}

// pluginError is the error body of the envelope.
type pluginError struct {
	Reason    string `json:"reason"`
	RawOutput string `json:"raw_output"`
}

// raw_output is the {tool_info, node_verdict} wrapper inside raw_output.
type rawOutput struct {
	ToolInfo struct {
		CatalogVersion string `json:"catalog_version"`
		BinaryVersion  string `json:"binary_version"`
	} `json:"tool_info"`
	NodeVerdict json.RawMessage `json:"node_verdict"`
}

// result is the outcome of one plugin run. Exactly one of resp and perr is set.
type result struct {
	stdout   []byte
	stderr   []byte
	exitCode int
	// signal is set when the plugin died by a signal (runOpts.terminated).
	signal  syscall.Signal
	elapsed time.Duration
	pid     int
	resp    *response
	perr    *pluginError
	raw     rawOutput
}

func (r *result) String() string {
	return fmt.Sprintf("exit=%d elapsed=%v\nstdout: %.2000s\nstderr: %.4000s", r.exitCode, r.elapsed, r.stdout, r.stderr)
}

// ---------------------------------------------------------------------------
// Test files and schemas.

var builtBins struct {
	once   sync.Once
	dir    string
	plugin string
	fakeHV string
	err    error
}

// skipIfShort skips a test that spends most of its time waiting in real time,
// on the plugin's retry backoff or on a deliberately slow health-validation run,
// so that "go test -short" stays fast. "go test ./..." (make test) runs it.
func skipIfShort(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("waits in real time for retry backoff or a slow health-validation run; skipped with -short")
	}
}

func TestMain(m *testing.M) {
	code := m.Run()
	if builtBins.dir != "" {
		_ = os.RemoveAll(builtBins.dir)
	}
	os.Exit(code)
}

func ensureBuiltBins(t testing.TB) {
	t.Helper()
	builtBins.once.Do(func() {
		dir, err := os.MkdirTemp("", "dsx-hv-e2etest-*")
		if err != nil {
			builtBins.err = err
			return
		}
		builtBins.dir = dir
		pluginDst := filepath.Join(dir, "dsx-hv-plugin")
		if out, err := exec.Command("go", "build", "-o", pluginDst, "../cmd/dsx_hv").CombinedOutput(); err != nil {
			builtBins.err = fmt.Errorf("go build dsx-hv-plugin: %v\n%s", err, out)
			return
		}
		fakeHVDst := filepath.Join(dir, "fakehv")
		if out, err := exec.Command("go", "build", "-o", fakeHVDst, "./fakehv").CombinedOutput(); err != nil {
			builtBins.err = fmt.Errorf("go build fakehv: %v\n%s", err, out)
			return
		}
		builtBins.plugin = pluginDst
		builtBins.fakeHV = fakeHVDst
	})
	if builtBins.err != nil {
		t.Fatalf("%v", builtBins.err)
	}
}

func repoFile(t testing.TB, rel string) string {
	t.Helper()
	p := filepath.Join("..", "..", "..", "..", rel)
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("repo file %s: %v", rel, err)
	}
	return p
}

func pluginBin(t testing.TB) string {
	t.Helper()
	if p := os.Getenv(pluginBinEnv); p != "" {
		return p
	}
	ensureBuiltBins(t)
	return builtBins.plugin
}

func fakeHVBin(t testing.TB) string {
	t.Helper()
	if p := os.Getenv(fakeHVBinEnv); p != "" {
		return p
	}
	ensureBuiltBins(t)
	return builtBins.fakeHV
}

func readTestdata(t testing.TB, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(repoFile(t, filepath.Join(testdataDir, name)))
	if err != nil {
		t.Fatalf("read testdata %s: %v", name, err)
	}
	return data
}

func readGolden(t testing.TB, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(repoFile(t, filepath.Join(goldenDir, name)))
	if err != nil {
		t.Fatalf("read golden %s: %v", name, err)
	}
	return data
}

// schemas holds the request envelope schema and the response envelope
// schema; the latter covers both the response body and the error body.
type schemas struct {
	request, response *jsonschema.Schema
}

var (
	schemasOnce sync.Once
	schemaSet   schemas
	schemaErr   error
)

// loadSchemas compiles the request and response envelope schemas with a
// 2020-12 validator.
func loadSchemas(t testing.TB) schemas {
	t.Helper()
	schemasOnce.Do(func() {
		compile := func(name string) *jsonschema.Schema {
			data, err := os.ReadFile(repoFile(t, filepath.Join(schemaDir, name)))
			if err != nil {
				schemaErr = err
				return nil
			}
			c := jsonschema.NewCompiler()
			c.Draft = jsonschema.Draft2020
			url := "file:///schemas/" + name
			if err := c.AddResource(url, bytes.NewReader(data)); err != nil {
				schemaErr = err
				return nil
			}
			s, err := c.Compile(url)
			if err != nil {
				schemaErr = fmt.Errorf("compile %s: %w", name, err)
			}
			return s
		}
		schemaSet = schemas{
			request:  compile("test_plugin_request.v1.schema.json"),
			response: compile("test_plugin_response.v1.schema.json"),
		}
	})
	if schemaErr != nil {
		t.Fatalf("load schemas: %v", schemaErr)
	}
	return schemaSet
}

// decodeAny decodes JSON with json.Number for numbers.
func decodeAny(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	// Token, not More: More returns false before a stray '}' or ']', so
	// stdout such as `{...}}` would pass as one value.
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("more than one JSON value")
	}
	return v, nil
}

// ---------------------------------------------------------------------------
// Fake health-validation and plugin-config helpers.

type fakeHV struct {
	t    testing.TB
	dir  string
	path string
	n    int
}

// installFakeHV copies the fake into a new directory as "health-validation".
// sub names the directory, so tests can use paths with spaces or shell
// metacharacters.
func installFakeHV(t testing.TB, sub string) *fakeHV {
	t.Helper()
	if sub == "" {
		sub = "hv"
	}
	dir := filepath.Join(t.TempDir(), sub)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	path := filepath.Join(dir, "health-validation")
	copyExecutable(t, fakeHVBin(t), path)
	return &fakeHV{t: t, dir: dir, path: path}
}

// copyExecutable copies an executable with cp(1) in a child process. Writing
// it from the test process with os.WriteFile and then running it races with
// fork/exec in parallel tests: a child forked meanwhile inherits the write
// descriptor until it execs, and exec of the copy then fails with
// ETXTBSY ("text file busy", golang.org/issue/22315).
func copyExecutable(t testing.TB, src, dst string) {
	t.Helper()
	// -L dereferences src, so dst is a regular file even when src is a
	// symlink.
	if out, err := exec.Command("cp", "-L", src, dst).CombinedOutput(); err != nil {
		t.Fatalf("cp -L %s %s: %v\n%s", src, dst, err, out)
	}
	if err := os.Chmod(dst, 0o755); err != nil {
		t.Fatalf("chmod %s: %v", dst, err)
	}
}

// setScenario writes the scenario as given.
func (f *fakeHV) setScenario(sc hvscenario.Scenario) {
	f.t.Helper()
	data, err := json.Marshal(sc)
	if err != nil {
		f.t.Fatalf("marshal scenario: %v", err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, hvscenario.ScenarioFile), data, 0o644); err != nil {
		f.t.Fatalf("write scenario: %v", err)
	}
}

// attempts sets a scenario with the given run attempts; `version --short`
// prints fakeBinaryVersion with a trailing newline.
func (f *fakeHV) attempts(bs ...hvscenario.Behavior) {
	f.t.Helper()
	f.setScenario(hvscenario.Scenario{
		Version:  hvscenario.Behavior{Stdout: fakeBinaryVersion + "\n"},
		Attempts: bs,
	})
}

// out returns a behavior that prints data on stdout and exits with exitCode.
func (f *fakeHV) out(data []byte, exitCode int) hvscenario.Behavior {
	f.t.Helper()
	f.n++
	name := fmt.Sprintf("stdout_%03d.json", f.n)
	if err := os.WriteFile(filepath.Join(f.dir, name), data, 0o644); err != nil {
		f.t.Fatalf("write stdout fixture: %v", err)
	}
	return hvscenario.Behavior{StdoutFile: name, ExitCode: exitCode}
}

func (f *fakeHV) calls() []hvscenario.Call {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dir, hvscenario.CallLogFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		f.t.Fatalf("read call log: %v", err)
	}
	var calls []hvscenario.Call
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var c hvscenario.Call
		if err := json.Unmarshal(line, &c); err != nil {
			f.t.Fatalf("parse call log line %q: %v", line, err)
		}
		calls = append(calls, c)
	}
	return calls
}

func (f *fakeHV) callsOf(kind string) []hvscenario.Call {
	var out []hvscenario.Call
	for _, c := range f.calls() {
		if c.Kind == kind {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeHV) runCalls() []hvscenario.Call     { return f.callsOf(hvscenario.KindRun) }
func (f *fakeHV) versionCalls() []hvscenario.Call { return f.callsOf(hvscenario.KindVersion) }

// wantRuns checks the number of `run` attempts.
func (f *fakeHV) wantRuns(t testing.TB, want int) {
	t.Helper()
	if got := len(f.runCalls()); got != want {
		t.Errorf("health-validation run attempts = %d, want %d", got, want)
	}
}

// wantBackoff checks that each retry started a fixed 5s after the previous
// attempt ended. The fake records start times only, so the window is measured
// from the previous start plus that attempt's scripted delay.
func (f *fakeHV) wantBackoff(t testing.TB, delays ...time.Duration) {
	t.Helper()
	runs := f.runCalls()
	for i := 1; i < len(runs); i++ {
		var d time.Duration
		if i-1 < len(delays) {
			d = delays[i-1]
		}
		gap := time.Duration(runs[i].StartUnixNano-runs[i-1].StartUnixNano) - d
		if gap < backoff || gap > backoff+backoffSlack {
			t.Errorf("delay before retry %d = %v, want a fixed %v (+%v slack)", i, gap, backoff, backoffSlack)
		}
	}
}

// ---------------------------------------------------------------------------
// Running the plugin.

type runOpts struct {
	// bin is the plugin executable; when empty, runPlugin stages the plugin
	// binary in a temporary directory alongside dsx-hv-plugin.config.json and
	// the check config.
	bin   string
	stdin []byte
	// hvPath is the health_validation_path written to dsx-hv-plugin.config.json.
	// Leave empty to use hv.path.
	hvPath string
	hv     *fakeHV
	// configJSON overrides the raw bytes written to dsx-hv-plugin.config.json
	// when staging the plugin binary.
	configJSON []byte
	// unreadableConfig makes dsx-hv-plugin.config.json mode 0000.
	unreadableConfig bool
	// omitConfig skips writing dsx-hv-plugin.config.json when staging the plugin.
	omitConfig bool
	// omitCheckConfig skips copying the check config when staging the plugin.
	omitCheckConfig bool
	// env is added to the plugin's environment.
	env []string
	// args are passed to the plugin (the contract is: none).
	args []string
	dir  string
	// limit is when the test gives up on the plugin and kills it.
	limit time.Duration
	// onStart is called once the plugin has started.
	onStart func(cmd *exec.Cmd)
	// terminated marks a run that the test stops with engineTerminate. Any
	// exit (a signal, or any exit code) is accepted and checkOutput is
	// skipped; the test checks stdout with wantNoVerdictAfterTerm.
	terminated bool
}

// stagePlugin copies the plugin binary as a regular file into a fresh directory
// and writes dsx-hv-plugin.config.json and the shipped check config next to
// it according to o.
func stagePlugin(t testing.TB, o runOpts) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "plugin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir plugin dir: %v", err)
	}
	// Always copy: in symlinked test trees the binary entry may be a symlink,
	// and os.Link would link the symlink itself. The plugin resolves its own
	// path with symlinks followed, so it would then look for the config next
	// to the symlink target instead of here.
	dst := filepath.Join(dir, "dsx-hv-plugin")
	copyExecutable(t, pluginBin(t), dst)
	if !o.omitConfig {
		cfg := o.configJSON
		if cfg == nil {
			p := o.hvPath
			if p == "" && o.hv != nil {
				p = o.hv.path
			}
			var err error
			cfg, err = json.Marshal(map[string]string{"health_validation_path": p})
			if err != nil {
				t.Fatalf("marshal plugin config: %v", err)
			}
		}
		cfgPath := filepath.Join(dir, pluginConfigName)
		if err := os.WriteFile(cfgPath, cfg, 0o644); err != nil {
			t.Fatalf("write %s: %v", pluginConfigName, err)
		}
		if o.unreadableConfig {
			if err := os.Chmod(cfgPath, 0o000); err != nil {
				t.Fatalf("chmod %s: %v", pluginConfigName, err)
			}
			t.Cleanup(func() { _ = os.Chmod(cfgPath, 0o644) })
		}
	}
	if !o.omitCheckConfig {
		data, err := os.ReadFile(repoFile(t, checkConfigFile))
		if err != nil {
			t.Fatalf("read %s: %v", checkConfigFile, err)
		}
		if err := os.WriteFile(filepath.Join(dir, checkConfigName), data, 0o644); err != nil {
			t.Fatalf("write %s: %v", checkConfigName, err)
		}
	}
	return dst
}

// pluginEnv is the plugin's environment: the test's environment minus any
// inherited NVHV_HEALTH_VALIDATION_PATH, plus the given entries.
func pluginEnv(o runOpts) []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, hvPathEnv+"=") {
			env = append(env, kv)
		}
	}
	return append(env, o.env...)
}

// runPlugin runs the plugin once and applies the cross-cutting output
// assertions to every run: exactly one JSON object on stdout that validates
// against the response envelope schema, response body <=> exit 0 and error
// body <=> exit 1 (never both), supported envelope schema_version, raw_output
// wrapper structure, and plugin_version format.
func runPlugin(t testing.TB, o runOpts) *result {
	t.Helper()
	if o.limit == 0 {
		o.limit = 90 * time.Second
	}
	bin := o.bin
	if bin == "" {
		bin = stagePlugin(t, o)
	}
	cmd := exec.Command(bin, o.args...)
	cmd.Stdin = bytes.NewReader(o.stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.Env = pluginEnv(o)
	cmd.Dir = o.dir
	// The engine starts the plugin in its own process group.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	start := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatalf("start plugin: %v", err)
	}
	pgid := cmd.Process.Pid
	// Always kill the group when the test ends, even if onStart or a check
	// fails first, so no plugin or health-validation process leaks. Tests
	// that check for orphans do so before the test ends.
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
	if o.onStart != nil {
		o.onStart(cmd)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var waitErr error
	select {
	case waitErr = <-done:
	case <-time.After(o.limit):
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		<-done
		t.Fatalf("plugin still running after %v; killed. stderr:\n%s", o.limit, stderr.String())
	}
	r := &result{stdout: stdout.Bytes(), stderr: stderr.Bytes(), elapsed: time.Since(start), pid: pgid}
	var exitErr *exec.ExitError
	switch {
	case waitErr == nil:
	case errors.As(waitErr, &exitErr):
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			if o.terminated {
				r.signal = ws.Signal()
				return r
			}
			t.Fatalf("plugin killed by signal %v\n%s", ws.Signal(), r)
		}
		r.exitCode = exitErr.ExitCode()
	default:
		t.Fatalf("wait plugin: %v", waitErr)
	}
	if o.terminated {
		return r
	}
	checkOutput(t, r)
	return r
}

// checkOutput validates the output contract on r and fills in
// r.resp / r.perr / r.raw.
func checkOutput(t testing.TB, r *result) {
	t.Helper()
	s := loadSchemas(t)
	v, err := decodeAny(r.stdout)
	if err != nil {
		t.Fatalf("stdout is not exactly one JSON value: %v\n%s", err, r)
	}
	if _, ok := v.(map[string]any); !ok {
		t.Fatalf("stdout is not a JSON object\n%s", r)
	}
	if r.exitCode != 0 && r.exitCode != 1 {
		t.Fatalf("plugin exit code = %d, want 0 or 1\n%s", r.exitCode, r)
	}
	// The schema rejects unknown fields at every level, a missing or other
	// schema_version, and an envelope with both bodies or with neither.
	if err := s.response.Validate(v); err != nil {
		t.Fatalf("stdout is not a valid response envelope: %v\n%s", err, r)
	}
	var env envelope
	if err := decodeStrict(r.stdout, &env); err != nil {
		t.Fatalf("decode response envelope: %v\n%s", err, r)
	}
	if env.SchemaVersion != envelopeSchemaVersion {
		t.Errorf("envelope schema_version = %q, want %q\n%s", env.SchemaVersion, envelopeSchemaVersion, r)
	}
	checkOutputBody(t, r, env)
	if bytes.Contains(r.stdout, []byte("goroutine ")) || bytes.Contains(r.stderr, []byte("panic:")) {
		t.Errorf("plugin output has a panic or stack trace\n%s", r)
	}
}

func checkOutputBody(t testing.TB, r *result, env envelope) {
	t.Helper()
	switch r.exitCode {
	case 0:
		if env.Response == nil || env.Error != nil {
			t.Fatalf("exit 0 but stdout has response: %t and error: %t, want only a response\n%s", env.Response != nil, env.Error != nil, r)
		}
		r.resp = env.Response
		if !pluginVersionRE.MatchString(r.resp.PluginVersion) {
			t.Errorf("plugin_version = %q, want match for %s", r.resp.PluginVersion, pluginVersionRE)
		}
		r.raw = parseRawOutput(t, r.resp.RawOutput)
	case 1:
		if env.Error == nil || env.Response != nil {
			t.Fatalf("exit 1 but stdout has response: %t and error: %t, want only an error\n%s", env.Response != nil, env.Error != nil, r)
		}
		r.perr = env.Error
		r.raw = parseRawOutput(t, r.perr.RawOutput)
	}
}

func decodeStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// parseRawOutput checks that raw_output is a JSON string holding exactly
// {"tool_info": {"catalog_version", "binary_version"}, "node_verdict": ...}.
func parseRawOutput(t testing.TB, s string) rawOutput {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &top); err != nil {
		t.Fatalf("raw_output is not a JSON object: %v\nrawOutput: %.1000s", err, s)
	}
	if len(top) != 2 || top["tool_info"] == nil || top["node_verdict"] == nil {
		t.Errorf("raw_output keys = %v, want exactly [node_verdict tool_info]", keys(top))
	}
	var ti map[string]json.RawMessage
	if err := json.Unmarshal(top["tool_info"], &ti); err != nil {
		t.Fatalf("raw_output.tool_info is not an object: %v", err)
	}
	if len(ti) != 2 {
		t.Errorf("raw_output.tool_info keys = %v, want exactly [binary_version catalog_version]", keys(ti))
	}
	var w rawOutput
	if err := decodeStrict([]byte(s), &w); err != nil {
		t.Fatalf("raw_output does not match the wrapper: %v", err)
	}
	return w
}

func keys[V any](m map[string]V) []string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	return ks
}

// ---------------------------------------------------------------------------
// Requests.

// request returns a valid request envelope.
func request() []byte {
	return []byte(requestEnvelope(fmt.Sprintf(`{"test_id":%q,"params":{}}`, testID)))
}

// requestEnvelope returns a request envelope with the supported
// schema_version around request, which is the JSON text of the request
// field.
func requestEnvelope(request string) string {
	return fmt.Sprintf(`{"schema_version":%q,"request":%s}`, envelopeSchemaVersion, request)
}

// ---------------------------------------------------------------------------
// Assertion helpers.

// responseFields returns the fields of the response body on stdout as
// written, for checks on the wire form that a decoded response hides.
func responseFields(t testing.TB, r *result) map[string]json.RawMessage {
	t.Helper()
	var top struct {
		Response map[string]json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(r.stdout, &top); err != nil {
		t.Fatalf("unmarshal stdout: %v\n%s", err, r)
	}
	if top.Response == nil {
		t.Fatalf("stdout has no response body\n%s", r)
	}
	return top.Response
}

// wantResponse fails the test unless r holds a response body.
func wantResponse(t testing.TB, r *result) *response {
	t.Helper()
	if r.resp == nil {
		t.Fatalf("got an error body, want a response body (exit 0)\n%s", r)
	}
	return r.resp
}

// wantError fails the test unless r holds an error body.
func wantError(t testing.TB, r *result) *pluginError {
	t.Helper()
	if r.perr == nil {
		t.Fatalf("got a response body, want an error body (exit 1)\n%s", r)
	}
	return r.perr
}

// wantReasonContains checks the error reason.
func wantReasonContains(t testing.TB, e *pluginError, subs ...string) {
	t.Helper()
	for _, s := range subs {
		if !strings.Contains(e.Reason, s) {
			t.Errorf("reason = %q, want it to contain %q", e.Reason, s)
		}
	}
}

// stderrLine returns the first stderr line that contains every one of subs
// (case-insensitive), or "" if there is none.
func stderrLine(r *result, subs ...string) string {
	for _, line := range strings.Split(string(r.stderr), "\n") {
		lower := strings.ToLower(line)
		ok := true
		for _, s := range subs {
			if !strings.Contains(lower, strings.ToLower(s)) {
				ok = false
				break
			}
		}
		if ok {
			return line
		}
	}
	return ""
}

// attemptLogWords are words that don't count as a failure reason in a retry
// log line.
var attemptLogWords = map[string]bool{"attempt": true, "attempts": true, "exit": true, "exited": true, "code": true, "status": true, "with": true}

// exitCodeRE finds an exit code next to the word exit, code or status
// (e.g. "exit code 2", "exit=2", "status: 2").
var exitCodeRE = regexp.MustCompile(`\b(?:exit|code|status)\b[^0-9a-z\n]{0,3}(?:code\b[^0-9a-z\n]{0,3})?(-?\d+)\b`)

// isAttemptLog reports whether line logs the given attempt: it mentions
// "attempt", has the exit code next to "exit", "code" or "status", has the
// attempt number as a separate number elsewhere in the line, and has at least
// one other word, the reason. Nothing else about the wording is fixed.
func isAttemptLog(line string, attempt, exitCode int) bool {
	lower := strings.ToLower(line)
	if !strings.Contains(lower, "attempt") {
		return false
	}
	rest, found := lower, false
	for _, m := range exitCodeRE.FindAllStringSubmatchIndex(lower, -1) {
		if lower[m[2]:m[3]] == fmt.Sprint(exitCode) {
			// Remove the exit code so it can't also count as the attempt number.
			rest, found = lower[:m[2]]+" "+lower[m[3]:], true
			break
		}
	}
	if !found {
		return false
	}
	if !slices.Contains(regexp.MustCompile(`-?\b\d+\b`).FindAllString(rest, -1), fmt.Sprint(attempt)) {
		return false
	}
	for _, w := range regexp.MustCompile(`[a-z]{3,}`).FindAllString(lower, -1) {
		if !attemptLogWords[w] {
			return true
		}
	}
	return false
}

// wantAttemptLog checks that one stderr line logs the attempt number, its
// exit code (next to "exit", "code" or "status") and a failure reason.
func wantAttemptLog(t testing.TB, r *result, attempt, exitCode int) {
	t.Helper()
	for _, line := range strings.Split(string(r.stderr), "\n") {
		if isAttemptLog(line, attempt, exitCode) {
			return
		}
	}
	t.Errorf("stderr has no retry log line for attempt %d with exit code %d and a reason:\n%s", attempt, exitCode, r.stderr)
}

// wantIgnoredNote checks that one stderr line says something was ignored
// ("ignor…") and names it by any of names (e.g. the key or flag, or "param" /
// "arg").
func wantIgnoredNote(t testing.TB, r *result, what string, names ...string) {
	t.Helper()
	for _, n := range names {
		if stderrLine(r, "ignor", n) != "" {
			return
		}
	}
	t.Errorf("stderr has no %s (a line with \"ignor\" and one of %q):\n%s", what, names, r.stderr)
}

// wantEmptyRawOutput checks raw_output when health-validation was never
// invoked: node_verdict is null and both tool_info versions are empty.
func wantEmptyRawOutput(t testing.TB, r *result) {
	t.Helper()
	wantNodeVerdictNull(t, r)
	if r.raw.ToolInfo.CatalogVersion != "" || r.raw.ToolInfo.BinaryVersion != "" {
		t.Errorf("tool_info = %+v, want empty catalog_version and binary_version", r.raw.ToolInfo)
	}
}

// byCheck returns the measurements for checkID, in order.
func byCheck(resp *response, checkID string) []measurement {
	var out []measurement
	for _, m := range resp.Measurements {
		if m.CheckID == checkID {
			out = append(out, m)
		}
	}
	return out
}

// one returns the only measurement for checkID.
func one(t testing.TB, resp *response, checkID string) measurement {
	t.Helper()
	ms := byCheck(resp, checkID)
	if len(ms) != 1 {
		t.Fatalf("measurements for %q = %d, want 1", checkID, len(ms))
	}
	return ms[0]
}

func isNode(m measurement) bool { return m.Entity.Node != nil && m.Entity.GPU == nil }

func gpuUUID(m measurement) string {
	if m.Entity.GPU == nil || m.Entity.GPU.UUID == nil {
		return ""
	}
	return *m.Entity.GPU.UUID
}

func errText(m measurement) string {
	if m.Error == nil {
		return "<omitted>"
	}
	return *m.Error
}

// jsonEqual compares two decoded JSON values; numbers are compared by exact
// decimal value, so 1400 == 1400 but 242.386 != 242.39 and 2^53+1 != 2^53.
func jsonEqual(a, b any) bool {
	switch x := a.(type) {
	case map[string]any:
		return jsonMapEqual(x, b)
	case []any:
		return jsonSliceEqual(x, b)
	case json.Number:
		return jsonNumberEqual(x, b)
	default:
		return a == b
	}
}

func jsonMapEqual(x map[string]any, b any) bool {
	y, ok := b.(map[string]any)
	if !ok || len(x) != len(y) {
		return false
	}
	for k, v := range x {
		w, ok := y[k]
		if !ok || !jsonEqual(v, w) {
			return false
		}
	}
	return true
}

func jsonSliceEqual(x []any, b any) bool {
	y, ok := b.([]any)
	if !ok || len(x) != len(y) {
		return false
	}
	for i := range x {
		if !jsonEqual(x[i], y[i]) {
			return false
		}
	}
	return true
}

func jsonNumberEqual(x json.Number, b any) bool {
	y, ok := b.(json.Number)
	if !ok {
		return false
	}
	rx, ok1 := new(big.Rat).SetString(string(x))
	ry, ok2 := new(big.Rat).SetString(string(y))
	return ok1 && ok2 && rx.Cmp(ry) == 0
}

// mustJSON decodes a JSON literal for comparisons.
func mustJSON(t testing.TB, s string) any {
	t.Helper()
	v, err := decodeAny([]byte(s))
	if err != nil {
		t.Fatalf("bad JSON literal %q: %v", s, err)
	}
	return v
}

// wantValues checks m.Values against a JSON literal.
func wantValues(t testing.TB, m measurement, want string) {
	t.Helper()
	got := map[string]any(m.Values)
	if got == nil {
		got = map[string]any{}
	}
	if !jsonEqual(any(got), mustJSON(t, want)) {
		gotJSON, _ := json.Marshal(m.Values)
		t.Errorf("%s values = %s, want %s", m.CheckID, gotJSON, want)
	}
}

type canonicalFrame struct {
	object, first, wantKey bool
}

type canonicalWriter struct {
	b     strings.Builder
	stack []canonicalFrame
}

func (w *canonicalWriter) before() {
	if len(w.stack) == 0 {
		return
	}
	f := &w.stack[len(w.stack)-1]
	if f.object {
		if f.wantKey {
			if !f.first {
				w.b.WriteByte(',')
			}
			f.first = false
			f.wantKey = false
		} else {
			w.b.WriteByte(':')
			f.wantKey = true
		}
		return
	}
	if !f.first {
		w.b.WriteByte(',')
	}
	f.first = false
}

func (w *canonicalWriter) writeToken(tok json.Token) error {
	switch v := tok.(type) {
	case json.Delim:
		switch v {
		case '{', '[':
			w.before()
			w.b.WriteRune(rune(v))
			w.stack = append(w.stack, canonicalFrame{object: v == '{', first: true, wantKey: true})
		case '}', ']':
			w.stack = w.stack[:len(w.stack)-1]
			w.b.WriteRune(rune(v))
		}
	case string:
		w.before()
		s, err := encodeJSONString(v)
		if err != nil {
			return err
		}
		w.b.WriteString(s)
	case json.Number:
		w.before()
		w.b.WriteString(string(v))
	case bool:
		w.before()
		_, _ = fmt.Fprint(&w.b, v)
	case nil:
		w.before()
		w.b.WriteString("null")
	}
	return nil
}

func encodeJSONString(s string) (string, error) {
	var buf bytes.Buffer
	e := json.NewEncoder(&buf)
	e.SetEscapeHTML(false)
	if err := e.Encode(s); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

// canonicalJSON re-encodes JSON token by token: object key order, number
// literals and string contents are kept, while whitespace and string escaping
// are normalized. It is used to check that node_verdict was embedded
// unmodified (encoding/json re-compacts and re-escapes embedded raw JSON).
func canonicalJSON(data []byte) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var w canonicalWriter
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		if err := w.writeToken(tok); err != nil {
			return "", err
		}
	}
	return w.b.String(), nil
}

// wantNodeVerdict checks that node_verdict holds stdout unmodified.
func wantNodeVerdict(t testing.TB, r *result, stdout []byte) {
	t.Helper()
	got, err := canonicalJSON(r.raw.NodeVerdict)
	if err != nil {
		t.Fatalf("raw_output.node_verdict is not JSON: %v", err)
	}
	want, err := canonicalJSON(stdout)
	if err != nil {
		t.Fatalf("health-validation stdout is not JSON: %v", err)
	}
	if got != want {
		t.Errorf("raw_output.node_verdict differs from the last attempt's health-validation stdout\n got: %.500s\nwant: %.500s", got, want)
	}
}

// wantNodeVerdictString checks that node_verdict is a JSON string equal to s.
func wantNodeVerdictString(t testing.TB, r *result, s string) {
	t.Helper()
	var got string
	if err := json.Unmarshal(r.raw.NodeVerdict, &got); err != nil {
		t.Fatalf("raw_output.node_verdict = %.200s, want the JSON string %q", r.raw.NodeVerdict, s)
	}
	if got != s {
		t.Errorf("raw_output.node_verdict = %q, want %q", got, s)
	}
}

// wantNodeVerdictNull checks that node_verdict is null.
func wantNodeVerdictNull(t testing.TB, r *result) {
	t.Helper()
	if string(bytes.TrimSpace(r.raw.NodeVerdict)) != "null" {
		t.Errorf("raw_output.node_verdict = %.200s, want null", r.raw.NodeVerdict)
	}
}

// ---------------------------------------------------------------------------
// Processes.

// alive reports whether pid is a live (non-zombie) process.
func alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	// The state follows the parenthesized command name.
	s := string(data)
	i := strings.LastIndexByte(s, ')')
	if i < 0 || i+2 >= len(s) {
		return false
	}
	state := s[i+2]
	return state != 'Z' && state != 'X'
}

// waitDead waits up to d for all pids to be gone.
func waitDead(d time.Duration, pids ...int) []int {
	deadline := time.Now().Add(d)
	for {
		var live []int
		for _, p := range pids {
			if alive(p) {
				live = append(live, p)
			}
		}
		if len(live) == 0 || time.Now().After(deadline) {
			return live
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// wantNoOrphans checks that every process the fake recorded (and its
// grandchildren) is gone, and kills any that remain.
func wantNoOrphans(t testing.TB, f *fakeHV, grace time.Duration) {
	t.Helper()
	var pids []int
	for _, c := range f.calls() {
		pids = append(pids, c.PID)
		if c.GrandchildPID != 0 {
			pids = append(pids, c.GrandchildPID)
		}
	}
	if live := waitDead(grace, pids...); len(live) > 0 {
		t.Errorf("health-validation processes still running after the plugin exited: %v", live)
		for _, p := range live {
			_ = syscall.Kill(p, syscall.SIGKILL)
		}
	}
}
