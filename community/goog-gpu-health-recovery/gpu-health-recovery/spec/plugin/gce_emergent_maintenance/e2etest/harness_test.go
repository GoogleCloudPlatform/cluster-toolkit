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

// Package e2etest holds the binary end-to-end tests for
// gce-emergent-maintenance-plugin's `check` and `execute` subcommands.
//
// The tests are black-box. They run the real plugin binary the way the
// Detection Engine does: CLI arguments, one request envelope on stdin, its
// own process group. Each run has its own plugin directory, laid out the way
// an install is: the plugin binary and, next to it, the plugin config
// gce-emergent-maintenance-plugin.config.json. The plugin config is the only
// way a test points the plugin at the fake metadata server or at a file. The
// tests observe only stdout, stderr, the exit status, and the requests the
// fake metadata server received.
//
// This file is the harness. runPlugin checks the output contract on every run:
// stdout is exactly one JSON object that validates against the canonical test
// plugin response schema in spec/schema, an envelope with a response or an
// error, and a response comes with exit code 0 and an error with exit code 1.
// wantResponse checks the response contract, including the plugin_version
// format.
//
// In file mode, retries are observed through the per-attempt failure reasons
// on stderr.
package e2etest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/spec/plugin/gce_emergent_maintenance/e2etest/fakemds"

	"github.com/google/go-cmp/cmp"
	"github.com/santhosh-tekuri/jsonschema/v5"
)

const (
	// pluginBinEnv overrides where the tests find the plugin binary. By
	// default pluginBin builds it once with `go build` into TestMain's temp
	// directory.
	pluginBinEnv = "GCE_EMERGENT_MAINTENANCE_PLUGIN_BIN"

	// schemaDir holds the canonical test plugin and recovery plugin v1 JSON
	// schemas.
	schemaDir = "spec/schema"
	goldenDir = "spec/plugin/gce_emergent_maintenance/testdata/golden"

	// pluginName is the plugin's file name in its plugin directory.
	pluginName = "gce-emergent-maintenance-plugin"
	// pluginConfigName is the plugin config, which the plugin reads from
	// the directory that holds its own executable.
	pluginConfigName = pluginName + ".config.json"

	// Plugin config keys.
	metadataHostKey = "metadata_host"
	emFilePathKey   = "em_file_path"

	// maxAttempts is the first query plus 2 retries.
	maxAttempts = 3

	// runDeadline bounds one plugin run. The slowest legitimate run is three
	// attempts that each wait out the 5s per-request timeout.
	runDeadline = 60 * time.Second

	// termGrace is how long the plugin may take to exit after SIGTERM. It is
	// shorter than the 5s per-request timeout, so a plugin that only stops
	// when its request times out fails.
	termGrace = 3 * time.Second
)

// pluginVersionRE is the expected plugin_version format.
var pluginVersionRE = regexp.MustCompile(`^gce-emergent-maintenance-plugin v\d+\.\d+\.\d+\S* \(commit [0-9a-f]{7,}\)$`)

// schemaVersion is the schema_version of every envelope.
const schemaVersion = "v1"

// envelope is the JSON object the plugin writes to stdout. It holds a
// response or an error.
type envelope struct {
	SchemaVersion string       `json:"schema_version"`
	Response      *response    `json:"response"`
	Error         *pluginError `json:"error"`
}

// response is a TestPluginResponse, the response body of an envelope.
type response struct {
	PluginVersion string        `json:"plugin_version"`
	Measurements  []measurement `json:"measurements"`
	RawOutput     string        `json:"raw_output"`
}

type measurement struct {
	CheckID string `json:"check_id"`
	Entity  any    `json:"entity"`
	// Error is nil when the plugin omits the field.
	Error    *string        `json:"error"`
	Values   map[string]any `json:"values"`
	Messages []string       `json:"messages"`
}

// pluginError is a TestPluginError, the error body of an envelope.
type pluginError struct {
	Reason    string `json:"reason"`
	RawOutput string `json:"raw_output"`
}

// rawOutput is the JSON wrapper inside the raw_output string.
type rawOutput struct {
	Source              string
	UpcomingMaintenance string
}

// result is the outcome of one plugin run. After runPlugin, exactly one of
// resp and perr is set. After runExecute, env is set and exactly one of
// env.Response and env.Error is non-nil.
type result struct {
	stdout []byte
	stderr []byte
	// exitCode is -1 when the plugin died from a signal.
	exitCode int
	// signal is the signal that killed the plugin, or 0.
	signal  syscall.Signal
	elapsed time.Duration
	resp    *response
	perr    *pluginError
	// raw is the decoded raw_output of resp or perr.
	raw rawOutput
	// env is the decoded recovery plugin envelope of an `execute` run.
	env *executeEnvelope
}

func (r *result) String() string {
	return fmt.Sprintf("exit=%d signal=%d elapsed=%v\nstdout: %.2000s\nstderr: %.4000s", r.exitCode, r.signal, r.elapsed, r.stdout, r.stderr)
}

// ---------------------------------------------------------------------------
// Repository files, plugin build, and schemas.

var builtPlugin struct {
	once sync.Once
	path string
	err  error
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
	builtPlugin.once.Do(func() {
		dst := filepath.Join(pluginCopy.dir, "built-gce-emergent-maintenance-plugin")
		if out, err := exec.Command("go", "build", "-o", dst, "../cmd/gce_emergent_maintenance").CombinedOutput(); err != nil {
			builtPlugin.err = fmt.Errorf("go build gce-emergent-maintenance-plugin: %v\n%s", err, out)
			return
		}
		builtPlugin.path = dst
	})
	if builtPlugin.err != nil {
		t.Fatalf("%v", builtPlugin.err)
	}
	return builtPlugin.path
}

// schemas holds the request and response envelope schemas for both the test
// plugin and recovery plugin contracts. Each response schema covers both
// bodies, response and error.
type schemas struct {
	request, response                 *jsonschema.Schema
	recoveryRequest, recoveryResponse *jsonschema.Schema
}

var (
	schemasOnce sync.Once
	schemaSet   schemas
	schemaErr   error
)

// loadSchemas compiles the test plugin and recovery plugin schemas with a
// 2020-12 validator.
func loadSchemas(t testing.TB) schemas {
	t.Helper()
	schemasOnce.Do(func() {
		compile := func(name string) *jsonschema.Schema {
			data, err := os.ReadFile(repoFile(t, filepath.Join(schemaDir, name)))
			if err != nil {
				schemaErr = errors.Join(schemaErr, err)
				return nil
			}
			c := jsonschema.NewCompiler()
			c.Draft = jsonschema.Draft2020
			url := "file:///schemas/" + name
			if err := c.AddResource(url, bytes.NewReader(data)); err != nil {
				schemaErr = errors.Join(schemaErr, fmt.Errorf("add %s: %w", name, err))
				return nil
			}
			s, err := c.Compile(url)
			if err != nil {
				schemaErr = errors.Join(schemaErr, fmt.Errorf("compile %s: %w", name, err))
			}
			return s
		}
		schemaSet = schemas{
			request:          compile("test_plugin_request.v1.schema.json"),
			response:         compile("test_plugin_response.v1.schema.json"),
			recoveryRequest:  compile("recovery_plugin_request.v1.schema.json"),
			recoveryResponse: compile("recovery_plugin_response.v1.schema.json"),
		}
	})
	if schemaErr != nil {
		t.Fatalf("load schemas: %v", schemaErr)
	}
	return schemaSet
}

// ---------------------------------------------------------------------------
// Staging the plugin.

// pluginCopy is a copy of the plugin binary as a regular file. Every staged
// plugin directory holds a hard link to it, so staging costs no copy per
// run. A symlink would not do: the plugin follows symlinks to find its
// plugin config. TestMain creates and removes dir.
var pluginCopy struct {
	dir  string
	once sync.Once
	path string
	err  error
}

// TestMain gives the tests the directory that holds pluginCopy.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "gce-emergent-maintenance-plugin-e2e")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create a directory for the plugin copy: %v\n", err)
		os.Exit(1)
	}
	pluginCopy.dir = dir
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// installPlugin puts the plugin binary at dst, as a regular file.
func installPlugin(t *testing.T, dst string) {
	t.Helper()
	src := pluginBin(t)
	pluginCopy.once.Do(func() {
		// cp -L makes a regular file even if src is a symlink. cp(1) runs in a
		// child process, because writing an executable
		// from this process and then running it can fail with ETXTBSY when a
		// parallel test forks at the wrong moment (golang.org/issue/22315).
		path := filepath.Join(pluginCopy.dir, pluginName)
		if out, err := exec.Command("cp", "-L", src, path).CombinedOutput(); err != nil {
			pluginCopy.err = fmt.Errorf("cp -L %s %s: %v\n%s", src, path, err, out)
			return
		}
		if err := os.Chmod(path, 0o555); err != nil {
			pluginCopy.err = err
			return
		}
		pluginCopy.path = path
	})
	if pluginCopy.err != nil {
		t.Fatalf("copy the plugin binary: %v", pluginCopy.err)
	}
	if err := os.Link(pluginCopy.path, dst); err != nil {
		t.Fatalf("link the plugin binary: %v", err)
	}
}

// stagePlugin makes a new plugin directory the way an install lays it out
// and returns the path of the plugin binary in it. config is written next to
// the binary as the plugin config; nil means no config file.
func stagePlugin(t *testing.T, config map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, pluginName)
	installPlugin(t, bin)
	if config != nil {
		writePluginConfig(t, dir, configJSON(t, config))
	}
	return bin
}

// configJSON returns config as the content of a plugin config file.
func configJSON(t *testing.T, config map[string]string) string {
	t.Helper()
	data, err := json.Marshal(config)
	if err != nil {
		t.Fatalf("marshal plugin config: %v", err)
	}
	return string(data)
}

// writePluginConfig writes content as the plugin config file in dir, which
// is read-only like the other fixtures.
func writePluginConfig(t *testing.T, dir, content string) {
	t.Helper()
	path := filepath.Join(dir, pluginConfigName)
	if err := os.WriteFile(path, []byte(content), 0o444); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// ---------------------------------------------------------------------------
// Running the plugin.

// invocation is one run of the plugin.
type invocation struct {
	// args are the CLI arguments. The Detection Engine passes ["check"].
	args []string
	// stdin is written to the plugin's stdin, which is then closed.
	stdin string
	// config is the plugin config, which is written next to the plugin
	// binary as gce-emergent-maintenance-plugin.config.json. Nil means no config file.
	config map[string]string
	// env holds KEY=VALUE entries added to a minimal environment (PATH starting
	// with the canary gcloud, HOME and TMPDIR). The test's own environment is
	// never inherited, so the plugin sees proxy variables only when a test sets
	// them.
	env []string
	// emptyEnv starts the plugin with no environment at all, not even PATH.
	// env must be empty.
	emptyEnv bool
	// dir is the working directory. Empty means a new temporary directory.
	dir string
	// bin runs this executable in place of a newly staged plugin binary.
	// config is then unused.
	bin string
	// holdStdin leaves the write end of stdin open after writing stdin, so
	// the plugin never sees EOF.
	holdStdin bool
	// closedStdout gives the plugin a stdout pipe whose read end is already
	// closed.
	closedStdout bool
}

// checkMDS returns a `check` invocation whose plugin config names mds as
// metadata_host, with stdin as the request.
func checkMDS(mds *fakemds.Server, stdin string) invocation {
	return invocation{
		args:   []string{"check"},
		stdin:  stdin,
		config: map[string]string{metadataHostKey: mds.Addr()},
	}
}

// checkFile is checkMDS with em_file_path set to path as well.
func checkFile(mds *fakemds.Server, stdin, path string) invocation {
	inv := checkMDS(mds, stdin)
	inv.config[emFilePathKey] = path
	return inv
}

// process is a running plugin.
type process struct {
	t       *testing.T
	cmd     *exec.Cmd
	stdout  bytes.Buffer
	stderr  bytes.Buffer
	started time.Time
	elapsed time.Duration
	exited  chan struct{}
}

// newCanary creates a directory that holds an executable named gcloud and
// returns the directory and the marker file that gcloud creates when it runs.
func newCanary(t *testing.T) (dir, marker string) {
	t.Helper()
	dir = t.TempDir()
	marker = filepath.Join(t.TempDir(), "gcloud-was-run")
	script := "#!/bin/sh\n: > '" + marker + "'\n"
	if err := os.WriteFile(filepath.Join(dir, "gcloud"), []byte(script), 0o755); err != nil {
		t.Fatalf("write canary gcloud: %v", err)
	}
	return dir, marker
}

func buildPluginEnv(t *testing.T, inv invocation) (env []string, marker string) {
	t.Helper()
	if inv.emptyEnv {
		if len(inv.env) != 0 {
			t.Fatalf("invocation sets both emptyEnv and env %q", inv.env)
		}
		return []string{}, ""
	}
	canaryDir, marker := newCanary(t)
	scratch := t.TempDir()
	env = append([]string{"PATH=" + canaryDir + ":/usr/bin:/bin", "HOME=" + scratch, "TMPDIR=" + scratch}, inv.env...)
	return env, marker
}

func cleanupPluginProcess(t *testing.T, p *process, closeStdin func(), marker string) {
	t.Helper()
	// Once the plugin has exited and been reaped, its PID can be reused,
	// so only signal the process group while the plugin is running.
	select {
	case <-p.exited:
	default:
		p.signal(syscall.SIGKILL)
		<-p.exited
	}
	closeStdin()
	if marker == "" {
		return
	}
	if _, err := os.Lstat(marker); err == nil {
		t.Errorf("the plugin ran gcloud, want it to only format the command")
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stat canary marker: %v", err)
	}
}

// startPlugin starts the plugin in its own process group, as the engine does.
// Unless inv.bin is set, the plugin runs from a new plugin directory that
// holds inv.config. When the test ends, the process is killed and the test
// fails if the plugin ran gcloud.
func startPlugin(t *testing.T, inv invocation) *process {
	t.Helper()
	bin := inv.bin
	if bin == "" {
		bin = stagePlugin(t, inv.config)
	}
	dir := inv.dir
	if dir == "" {
		dir = t.TempDir()
	}

	p := &process{t: t, exited: make(chan struct{})}
	p.cmd = exec.Command(bin, inv.args...)
	p.cmd.Dir = dir
	var marker string
	p.cmd.Env, marker = buildPluginEnv(t, inv)
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// If the plugin leaves a child holding stdout or stderr, don't wait for
	// it forever.
	p.cmd.WaitDelay = 5 * time.Second
	p.cmd.Stderr = &p.stderr

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	p.cmd.Stdin = stdinR
	if inv.closedStdout {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatalf("stdout pipe: %v", err)
		}
		_ = r.Close()
		defer func() { _ = w.Close() }()
		p.cmd.Stdout = w
	} else {
		p.cmd.Stdout = &p.stdout
	}

	p.started = time.Now()
	if err := p.cmd.Start(); err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		t.Fatalf("start %s: %v", bin, err)
	}
	_ = stdinR.Close()
	closeStdin := sync.OnceFunc(func() { _ = stdinW.Close() })
	go func() {
		// The write fails if the plugin exits without reading stdin; the
		// test then judges the plugin by its output.
		_, _ = io.WriteString(stdinW, inv.stdin)
		if !inv.holdStdin {
			closeStdin()
		}
	}()
	go func() {
		_ = p.cmd.Wait()
		p.elapsed = time.Since(p.started)
		close(p.exited)
	}()
	t.Cleanup(func() { cleanupPluginProcess(t, p, closeStdin, marker) })
	return p
}

// signal sends sig to the plugin's process group.
func (p *process) signal(sig syscall.Signal) {
	_ = syscall.Kill(-p.cmd.Process.Pid, sig)
}

// running reports whether the plugin has not exited yet.
func (p *process) running() bool {
	select {
	case <-p.exited:
		return false
	default:
		return true
	}
}

// groupGone reports whether no process is left in the plugin's process group.
func (p *process) groupGone() bool {
	return errors.Is(syscall.Kill(-p.cmd.Process.Pid, 0), syscall.ESRCH)
}

// wait waits for the plugin to exit and returns its raw result. It fails the
// test if the plugin is still running after timeout, or if either stream
// holds a Go panic or stack trace.
func (p *process) wait(timeout time.Duration) *result {
	p.t.Helper()
	select {
	case <-p.exited:
	case <-time.After(timeout):
		p.signal(syscall.SIGKILL)
		<-p.exited
		p.t.Fatalf("plugin still running after %v; killed it\nstdout: %.2000s\nstderr: %.4000s", timeout, p.stdout.Bytes(), p.stderr.Bytes())
	}
	r := &result{
		stdout:   p.stdout.Bytes(),
		stderr:   p.stderr.Bytes(),
		exitCode: p.cmd.ProcessState.ExitCode(),
		elapsed:  p.elapsed,
	}
	if ws, ok := p.cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		r.signal = ws.Signal()
	}
	wantNoStackTrace(p.t, "stdout", r.stdout)
	wantNoStackTrace(p.t, "stderr", r.stderr)
	return r
}

// runPlugin runs the plugin to completion and checks the output contract:
// stdout is exactly one JSON object, a schema-valid envelope that holds
// either a response with exit code 0 or an error with exit code 1.
func runPlugin(t *testing.T, inv invocation) *result {
	t.Helper()
	r := startPlugin(t, inv).wait(runDeadline)
	if err := r.decodeOutput(loadSchemas(t)); err != nil {
		t.Fatalf("output contract: %v\n%s", err, r)
	}
	return r
}

// decodeOutput checks r against the output contract and fills in resp or
// perr, and raw.
func (r *result) decodeOutput(s schemas) error {
	env, err := decodeCheckEnvelope(r.stdout, s)
	if err != nil {
		return err
	}
	var rawOut string
	switch r.exitCode {
	case 0:
		if env.Response == nil || env.Error != nil {
			return errors.New("exit code 0, but the envelope does not hold exactly a response")
		}
		r.resp = env.Response
		rawOut = r.resp.RawOutput
	case 1:
		if env.Error == nil || env.Response != nil {
			return errors.New("exit code 1, but the envelope does not hold exactly an error")
		}
		r.perr = env.Error
		rawOut = r.perr.RawOutput
	default:
		return fmt.Errorf("exit code = %d (signal %d), want 0 or 1", r.exitCode, r.signal)
	}
	raw, err := parseRawOutput(rawOut)
	if err != nil {
		return fmt.Errorf("raw_output %q: %v", rawOut, err)
	}
	r.raw = raw
	return nil
}

func decodeCheckEnvelope(stdout []byte, s schemas) (envelope, error) {
	doc := bytes.TrimSpace(stdout)
	if len(doc) == 0 || doc[0] != '{' || !json.Valid(doc) {
		return envelope{}, errors.New("stdout is not exactly one JSON object")
	}
	var v any
	if err := json.Unmarshal(doc, &v); err != nil {
		return envelope{}, fmt.Errorf("decode stdout: %v", err)
	}
	if err := s.response.Validate(v); err != nil {
		return envelope{}, fmt.Errorf("stdout is not a valid response envelope: %v", err)
	}
	var env envelope
	if err := json.Unmarshal(doc, &env); err != nil {
		return envelope{}, fmt.Errorf("decode the envelope: %v", err)
	}
	if env.SchemaVersion != schemaVersion {
		return envelope{}, fmt.Errorf("schema_version = %q, want %q", env.SchemaVersion, schemaVersion)
	}
	return env, nil
}

// parseRawOutput decodes the raw_output wrapper. The wrapper is compact JSON
// with exactly the string fields source and upcoming_maintenance.
func parseRawOutput(s string) (rawOutput, error) {
	var fields map[string]*string
	if err := json.Unmarshal([]byte(s), &fields); err != nil {
		return rawOutput{}, fmt.Errorf("not a JSON object of strings: %v", err)
	}
	source, payload := fields["source"], fields["upcoming_maintenance"]
	if len(fields) != 2 || source == nil || payload == nil {
		return rawOutput{}, errors.New(`want exactly the string fields "source" and "upcoming_maintenance"`)
	}
	if *source != "mds" && *source != "file" {
		return rawOutput{}, fmt.Errorf(`source = %q, want "mds" or "file"`, *source)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(s)); err != nil || compact.String() != s {
		return rawOutput{}, errors.New("not compact JSON")
	}
	return rawOutput{Source: *source, UpcomingMaintenance: *payload}, nil
}

// ---------------------------------------------------------------------------
// Fixtures on disk and on the network.

// startMDS starts a fake metadata server that is closed when the test ends.
func startMDS(t *testing.T, steps ...fakemds.Step) *fakemds.Server {
	t.Helper()
	mds, err := fakemds.Start(steps...)
	if err != nil {
		t.Fatalf("start fake MDS: %v", err)
	}
	t.Cleanup(mds.Close)
	return mds
}

// refusingAddr returns a loopback host:port that refuses TCP connections for
// the rest of the test. The port is bound but not listening, so no other
// socket can take it.
func refusingAddr(t *testing.T) string {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socket: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Close(fd) })
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatalf("bind: %v", err)
	}
	sa, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatalf("getsockname: %v", err)
	}
	return fmt.Sprintf("127.0.0.1:%d", sa.(*syscall.SockaddrInet4).Port)
}

// writeEMFile writes content to a new read-only em.json and returns its path.
func writeEMFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "em.json")
	if err := os.WriteFile(path, []byte(content), 0o444); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

// runMDSBody runs `check` with the canonical mds request against a fake MDS
// that answers every attempt with status and body.
func runMDSBody(t *testing.T, status int, body string) (*result, *fakemds.Server) {
	t.Helper()
	mds := startMDS(t, fakemds.Step{Status: status, Body: body})
	return runPlugin(t, checkMDS(mds, reqValidMDS)), mds
}

// runFile runs `check` with the canonical file request and em_file_path set
// to path. metadata_host names a fake MDS that the plugin must not contact
// in file mode.
func runFile(t *testing.T, path string) *result {
	t.Helper()
	mds := startMDS(t, fakemds.Step{Body: t2ScheduledPending})
	r := runPlugin(t, checkFile(mds, reqValidFile, path))
	wantRequests(t, mds, 0)
	return r
}

// runFileContent is runFile with a new file that holds content.
func runFileContent(t *testing.T, content string) *result {
	t.Helper()
	return runFile(t, writeEMFile(t, content))
}

// ---------------------------------------------------------------------------
// Assertions.

// wantResponse checks that r is a TestPluginResponse satisfying the response
// contract and returns it.
func wantResponse(t *testing.T, r *result) *response {
	t.Helper()
	if r.resp == nil {
		t.Fatalf("got a TestPluginError, want a TestPluginResponse\n%s", r)
	}
	resp := r.resp
	if !pluginVersionRE.MatchString(resp.PluginVersion) {
		t.Errorf("plugin_version = %q, want a match for %s", resp.PluginVersion, pluginVersionRE)
	}
	if len(resp.Measurements) != 1 {
		t.Fatalf("got %d measurements, want 1\n%s", len(resp.Measurements), r)
	}
	m := resp.Measurements[0]
	if m.CheckID != "emergent_maintenance_pending" {
		t.Errorf("check_id = %q, want %q", m.CheckID, "emergent_maintenance_pending")
	}
	if diff := cmp.Diff(map[string]any{"node": map[string]any{}}, m.Entity); diff != "" {
		t.Errorf("entity mismatch (-want +got):\n%s", diff)
	}
	if len(m.Messages) != 0 {
		t.Errorf("messages = %q, want []", m.Messages)
	}
	if m.Error != nil {
		t.Errorf("error = %q, want the field omitted", *m.Error)
	}
	return resp
}

// wantValues checks that r is a TestPluginResponse whose measurement has
// exactly the values want.
func wantValues(t *testing.T, r *result, want map[string]any) {
	t.Helper()
	resp := wantResponse(t, r)
	if diff := cmp.Diff(want, resp.Measurements[0].Values); diff != "" {
		t.Errorf("measurement values mismatch (-want +got):\n%s", diff)
	}
}

// wantError checks that r is a TestPluginError and returns it.
func wantError(t *testing.T, r *result) *pluginError {
	t.Helper()
	if r.perr == nil {
		t.Fatalf("got a TestPluginResponse, want a TestPluginError\n%s", r)
	}
	return r.perr
}

// wantReasonContains checks that r is a TestPluginError whose reason contains
// every substring in subs.
func wantReasonContains(t *testing.T, r *result, subs ...string) {
	t.Helper()
	e := wantError(t, r)
	for _, sub := range subs {
		if !strings.Contains(e.Reason, sub) {
			t.Errorf("reason = %q, want it to contain %q", e.Reason, sub)
		}
	}
}

// wantReason checks that r is a TestPluginError with exactly the reason want.
func wantReason(t *testing.T, r *result, want string) {
	t.Helper()
	if e := wantError(t, r); e.Reason != want {
		t.Errorf("reason = %q, want %q", e.Reason, want)
	}
}

// wantRawOutput checks the source and upcoming_maintenance fields of r's
// raw_output wrapper.
func wantRawOutput(t *testing.T, r *result, source, payload string) {
	t.Helper()
	if diff := cmp.Diff(rawOutput{Source: source, UpcomingMaintenance: payload}, r.raw); diff != "" {
		t.Errorf("raw_output mismatch (-want +got):\n%s", diff)
	}
}

// wantSource checks the source field of r's raw_output wrapper.
func wantSource(t *testing.T, r *result, source string) {
	t.Helper()
	if r.raw.Source != source {
		t.Errorf("raw_output source = %q, want %q", r.raw.Source, source)
	}
}

// wantRequests checks that the fake MDS received exactly want requests and
// that each one is a direct GET of the upcoming-maintenance path with
// ?alt=json and the Metadata-Flavor: Google header.
func wantRequests(t *testing.T, mds *fakemds.Server, want int) {
	t.Helper()
	reqs := mds.Requests()
	if len(reqs) != want {
		t.Errorf("fake MDS received %d requests, want %d", len(reqs), want)
	}
	const wantURI = fakemds.Path + "?" + fakemds.Query
	for i, req := range reqs {
		if req.Method != "GET" {
			t.Errorf("request %d: method = %q, want GET", i+1, req.Method)
		}
		if req.RequestURI != wantURI {
			t.Errorf("request %d: request target = %q, want %q", i+1, req.RequestURI, wantURI)
		}
		if req.Host != mds.Addr() {
			t.Errorf("request %d: Host = %q, want %q", i+1, req.Host, mds.Addr())
		}
		if got := req.Header.Values("Metadata-Flavor"); len(got) != 1 || got[0] != "Google" {
			t.Errorf("request %d: Metadata-Flavor = %q, want [Google]", i+1, got)
		}
	}
}

// wantFileRetries checks that a failed file-mode run retried the read/parse
// maxAttempts-1 times before returning its TestPluginError. Because all
// attempts see the same file and fail with the same reason, stderr must
// contain the final TestPluginError.reason at least maxAttempts-1 times.
func wantFileRetries(t *testing.T, r *result) {
	t.Helper()
	e := wantError(t, r)
	if n := bytes.Count(r.stderr, []byte(e.Reason)); n < maxAttempts-1 {
		t.Errorf("stderr contains %q %d times, want at least %d (one per retried attempt)\nstderr: %.4000s", e.Reason, n, maxAttempts-1, r.stderr)
	}
}

// wantRejectedWithoutQuery checks that r is a TestPluginError from a failure
// before collection: the fake MDS got no request and raw_output is the empty
// "mds" wrapper.
func wantRejectedWithoutQuery(t *testing.T, r *result, mds *fakemds.Server) {
	t.Helper()
	wantError(t, r)
	wantRequests(t, mds, 0)
	wantRawOutput(t, r, "mds", "")
}

// wantNoStackTrace checks that output holds no Go panic or stack trace.
func wantNoStackTrace(t *testing.T, stream string, output []byte) {
	t.Helper()
	for _, marker := range []string{"panic:", "goroutine ", "runtime error", "fatal error:"} {
		if bytes.Contains(output, []byte(marker)) {
			t.Errorf("%s contains %q, want no panic or stack trace\n%s: %.4000s", stream, marker, stream, output)
		}
	}
}
