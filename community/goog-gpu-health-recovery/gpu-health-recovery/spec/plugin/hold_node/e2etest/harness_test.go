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

// Package e2etest holds the binary end-to-end tests for hold-node-plugin,
// the hold-node recovery plugin.
//
// The tests are black-box. They run the real plugin binary the way a caller
// does: no CLI arguments, one request envelope on stdin. Each run has its own
// process group, so a test can signal the whole group. The tests observe only
// stdout, stderr, the exit status, and the file system.
//
// This file is the harness. It checks the invariants that hold for every run,
// so no test has to repeat them:
//
//   - Output format and exit codes: runPlugin requires stdout to be exactly
//     one JSON object that validates against the shared recovery plugin
//     response schema (spec/schema), with only a response body and exit
//     code 0, or only an error body and exit code 1.
//   - Fixed response payload: runPlugin requires every response.command to
//     equal holdCommand and every response.message to equal holdInstruction.
//   - Panic freedom: neither stream may contain a Go panic or stack trace.
//
// Verifying that the envelope is written in a single Write call is covered by
// unit tests rather than here.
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
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

const (
	// pluginBinEnv overrides where the tests find the plugin binary. By
	// default the binary is built with `go build` on first use and cleaned up
	// in TestMain.
	pluginBinEnv = "HOLD_NODE_PLUGIN_BIN"

	schemaDir = "spec/schema"

	// maxReasonBytes is the byte cap on error.reason.
	maxReasonBytes = 4096

	// maxStdoutBytes is one Linux pipe buffer. Every envelope fits in it,
	// because the command and the message are fixed and error.reason is
	// capped.
	maxStdoutBytes = 64 << 10

	// runDeadline bounds one plugin run. The plugin does no I/O, so a run
	// takes milliseconds; the deadline only stops a plugin that hangs.
	runDeadline = 30 * time.Second

	// termGrace is how long the plugin may take to exit after a signal.
	termGrace = 3 * time.Second
)

// envelope is the JSON document the plugin writes to stdout.
type envelope struct {
	SchemaVersion string `json:"schema_version"`
	Response      *struct {
		Command string `json:"command"`
		Message string `json:"message"`
	} `json:"response"`
	Error *struct {
		Reason string `json:"reason"`
	} `json:"error"`
}

// result is the outcome of one plugin run. After runPlugin, env is set and
// exactly one of env.Response and env.Error is non-nil.
type result struct {
	stdout []byte
	stderr []byte
	// exitCode is -1 when the plugin died from a signal.
	exitCode int
	// signal is the signal that killed the plugin, or 0.
	signal  syscall.Signal
	elapsed time.Duration
	env     *envelope
}

func (r *result) String() string {
	return fmt.Sprintf("exit=%d signal=%d elapsed=%v\nstdout: %.2000s\nstderr: %.4000s", r.exitCode, r.signal, r.elapsed, r.stdout, r.stderr)
}

// ---------------------------------------------------------------------------
// Plugin binary, module-relative files, and schemas.

var builtPlugin struct {
	once sync.Once
	dir  string
	path string
	err  error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if builtPlugin.dir != "" {
		_ = os.RemoveAll(builtPlugin.dir)
	}
	os.Exit(code)
}

// repoFile resolves a module-relative path from the e2etest package directory.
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
		dir, err := os.MkdirTemp("", "hold-node-e2etest-*")
		if err != nil {
			builtPlugin.err = err
			return
		}
		builtPlugin.dir = dir
		dst := filepath.Join(dir, "hold-node-plugin")
		if out, err := exec.Command("go", "build", "-o", dst, "../cmd/hold_node").CombinedOutput(); err != nil {
			builtPlugin.err = fmt.Errorf("go build hold-node-plugin: %v\n%s", err, out)
			return
		}
		builtPlugin.path = dst
	})
	if builtPlugin.err != nil {
		t.Fatalf("%v", builtPlugin.err)
	}
	return builtPlugin.path
}

// schemas holds the shared recovery plugin schemas of spec/schema.
type schemas struct {
	// request is the envelope a caller writes to the plugin's stdin.
	request *jsonschema.Schema
	// response is the envelope the plugin writes to stdout, with a response
	// body or an error body.
	response *jsonschema.Schema
}

var (
	schemasOnce sync.Once
	schemaSet   schemas
	schemaErr   error
)

// loadSchemas compiles the two schemas with a 2020-12 validator.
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
			request:  compile("recovery_plugin_request.v1.schema.json"),
			response: compile("recovery_plugin_response.v1.schema.json"),
		}
	})
	if schemaErr != nil {
		t.Fatalf("load schemas: %v", schemaErr)
	}
	return schemaSet
}

// ---------------------------------------------------------------------------
// Running the plugin.

// invocation is one run of the plugin.
type invocation struct {
	// args are the CLI arguments. A caller passes none.
	args []string
	// stdin is written to the plugin's stdin, which is then closed.
	stdin string
	// env holds KEY=VALUE entries added to a small environment: PATH, HOME
	// and TMPDIR. The test's own environment is never inherited.
	env []string
	// emptyEnv starts the plugin with no environment at all, not even PATH.
	// env must be empty.
	emptyEnv bool
	// dir is the working directory. Empty means a new temporary directory.
	dir string
	// bin runs this executable in place of the plugin binary.
	bin string
	// holdStdin leaves the write end of stdin open after writing stdin, so
	// the plugin does not see EOF until the test calls closeStdin.
	holdStdin bool
}

// run returns an invocation with stdin as the request envelope and no CLI
// arguments.
func run(stdin string) invocation {
	return invocation{stdin: stdin}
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
	// written is closed once stdin has been written.
	written chan struct{}
	// stdinEOF closes the write end of stdin. It can be called more than
	// once.
	stdinEOF func()
}

// startPlugin starts the plugin in its own process group, so a test can
// signal the whole group. When the test ends, the process is killed.
func startPlugin(t *testing.T, inv invocation) *process {
	t.Helper()
	bin := inv.bin
	if bin == "" {
		bin = pluginBin(t)
	}
	dir := inv.dir
	if dir == "" {
		dir = t.TempDir()
	}

	p := &process{t: t, exited: make(chan struct{}), written: make(chan struct{})}
	p.cmd = exec.Command(bin, inv.args...)
	p.cmd.Dir = dir
	if inv.emptyEnv {
		if len(inv.env) != 0 {
			t.Fatalf("invocation sets both emptyEnv and env %q", inv.env)
		}
		p.cmd.Env = []string{}
	} else {
		scratch := t.TempDir()
		p.cmd.Env = append([]string{"PATH=/usr/bin:/bin", "HOME=" + scratch, "TMPDIR=" + scratch}, inv.env...)
	}
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// If the plugin leaves a child holding stdout or stderr, don't wait for
	// it forever.
	p.cmd.WaitDelay = 5 * time.Second
	p.cmd.Stdout = &p.stdout
	p.cmd.Stderr = &p.stderr

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	p.cmd.Stdin = stdinR
	p.stdinEOF = sync.OnceFunc(func() { _ = stdinW.Close() })

	p.started = time.Now()
	if err := p.cmd.Start(); err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		t.Fatalf("start %s: %v", bin, err)
	}
	_ = stdinR.Close()
	go func() {
		// The write fails if the plugin exits without reading stdin; the
		// test then judges the plugin by its output.
		_, _ = io.WriteString(stdinW, inv.stdin)
		close(p.written)
		if !inv.holdStdin {
			p.stdinEOF()
		}
	}()
	go func() {
		_ = p.cmd.Wait()
		p.elapsed = time.Since(p.started)
		close(p.exited)
	}()
	t.Cleanup(func() {
		p.signal(syscall.SIGKILL)
		<-p.exited
		p.stdinEOF()
	})
	return p
}

// closeStdin closes the plugin's stdin once the whole of it has been written.
// It is for an invocation with holdStdin.
func (p *process) closeStdin() {
	<-p.written
	p.stdinEOF()
}

// signal sends sig to the plugin's process group while the plugin is running.
// It does nothing once the plugin has exited: the plugin has then been reaped,
// so its PID can be reused, and the group ID could name an unrelated process
// group.
func (p *process) signal(sig syscall.Signal) {
	if !p.running() {
		return
	}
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
	for _, stream := range []struct {
		name   string
		output []byte
	}{{"stdout", r.stdout}, {"stderr", r.stderr}} {
		for _, marker := range []string{"panic:", "goroutine ", "runtime error", "fatal error:"} {
			if bytes.Contains(stream.output, []byte(marker)) {
				p.t.Errorf("%s contains %q, want no panic or stack trace\n%s: %.4000s", stream.name, marker, stream.name, stream.output)
			}
		}
	}
	return r
}

// finish waits for the plugin to exit and checks the output contract: stdout
// is exactly one JSON object that is valid under the shared response schema,
// either a response envelope with exit code 0 and the fixed command and
// message, or an error envelope with exit code 1.
func (p *process) finish() *result {
	p.t.Helper()
	r := p.wait(runDeadline)
	if err := r.decodeOutput(loadSchemas(p.t)); err != nil {
		p.t.Fatalf("output contract: %v\n%s", err, r)
	}
	return r
}

// runPlugin runs the plugin to completion and checks the output contract.
func runPlugin(t *testing.T, inv invocation) *result {
	t.Helper()
	return startPlugin(t, inv).finish()
}

// decodeOutput checks r against the output contract and fills in env.
func (r *result) decodeOutput(s schemas) error {
	if len(r.stdout) > maxStdoutBytes {
		return fmt.Errorf("stdout is %d bytes, want at most %d (one pipe buffer)", len(r.stdout), maxStdoutBytes)
	}
	env, err := decodeEnvelope(r.stdout, r.exitCode, s)
	if err != nil {
		if r.signal != 0 {
			return fmt.Errorf("plugin was killed by signal %d: %v", r.signal, err)
		}
		return err
	}
	r.env = env
	return nil
}

// decodeEnvelope checks that stdout is exactly one JSON object that is the
// envelope exitCode calls for: a response envelope for 0 and an error
// envelope for 1. The shared schema accepts an envelope with either body, or
// with both, so the pairing of body and exit code, the fixed command and
// message, and the byte cap on error.reason are checked here.
func decodeEnvelope(stdout []byte, exitCode int, s schemas) (*envelope, error) {
	doc := bytes.TrimSpace(stdout)
	if len(doc) == 0 || doc[0] != '{' || !json.Valid(doc) {
		return nil, errors.New("stdout is not exactly one JSON object")
	}
	var v any
	if err := json.Unmarshal(doc, &v); err != nil {
		return nil, fmt.Errorf("decode stdout: %v", err)
	}
	env := new(envelope)
	if err := json.Unmarshal(doc, env); err != nil {
		return nil, fmt.Errorf("decode envelope: %v", err)
	}
	if err := s.response.Validate(v); err != nil {
		return nil, fmt.Errorf("stdout violates the recovery plugin response schema: %v", err)
	}
	if env.SchemaVersion != "v1" {
		return nil, fmt.Errorf("schema_version = %q, want %q", env.SchemaVersion, "v1")
	}
	switch exitCode {
	case 0:
		if err := checkSuccessEnvelope(env); err != nil {
			return nil, err
		}
	case 1:
		if err := checkErrorEnvelope(env, doc); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("exit code = %d, want 0 or 1", exitCode)
	}
	return env, nil
}

func checkSuccessEnvelope(env *envelope) error {
	if env.Response == nil || env.Error != nil {
		return errors.New("exit code 0, but stdout is not an envelope with only a response body")
	}
	if cmd := env.Response.Command; cmd != holdCommand {
		return fmt.Errorf("response.command = %q, want %q", cmd, holdCommand)
	}
	if msg := env.Response.Message; msg != holdInstruction {
		return fmt.Errorf("response.message = %q, want %q", msg, holdInstruction)
	}
	return nil
}

func checkErrorEnvelope(env *envelope, doc []byte) error {
	if env.Error == nil || env.Response != nil {
		return errors.New("exit code 1, but stdout is not an envelope with only an error body")
	}
	reason := env.Error.Reason
	if len(reason) > maxReasonBytes {
		return fmt.Errorf("error.reason is %d bytes, want at most %d", len(reason), maxReasonBytes)
	}
	if !utf8.Valid(doc) {
		return errors.New("stdout is not valid UTF-8 (error.reason truncated inside a character?)")
	}
	// A JSON encoder turns half a character into U+FFFD, so a reason
	// that was cut inside a character ends with one.
	if len(reason) > maxReasonBytes-utf8.UTFMax && strings.HasSuffix(reason, string(utf8.RuneError)) {
		return fmt.Errorf("error.reason ends with U+FFFD at the length cap, want it truncated on a character boundary: %q", reason[len(reason)-32:])
	}
	return nil
}

// ---------------------------------------------------------------------------
// Assertions.

// wantResponse checks that r is a response envelope. runPlugin has already
// checked that its command and message are the fixed ones.
func wantResponse(t *testing.T, r *result) {
	t.Helper()
	if r.env.Response == nil {
		t.Errorf("got an error envelope, want a response envelope\n%s", r)
	}
}

// wantError checks that r is an error envelope and returns its reason.
func wantError(t *testing.T, r *result) string {
	t.Helper()
	if r.env.Error == nil {
		t.Fatalf("got a response envelope, want an error envelope\n%s", r)
	}
	return r.env.Error.Reason
}

// wantReason checks that r is an error envelope with exactly the reason want.
func wantReason(t *testing.T, r *result, want string) {
	t.Helper()
	if got := wantError(t, r); got != want {
		t.Errorf("reason = %q, want %q", got, want)
	}
}

// wantReasonPrefix checks that r is an error envelope whose reason starts
// with prefix.
func wantReasonPrefix(t *testing.T, r *result, prefix string) {
	t.Helper()
	if got := wantError(t, r); !strings.HasPrefix(got, prefix) {
		t.Errorf("reason = %.200q, want prefix %q", got, prefix)
	}
}

// wantSameStdout checks that r wrote the exact same bytes to stdout as
// baseline. what describes how the run of r differs from the run of baseline.
func wantSameStdout(t *testing.T, r, baseline *result, what string) {
	t.Helper()
	if !bytes.Equal(r.stdout, baseline.stdout) {
		t.Errorf("stdout with %s differs from the canonical request\ngot:  %s\nwant: %s", what, r.stdout, baseline.stdout)
	}
}

// wantStderrContains checks that the plugin's stderr contains every substring
// in subs.
func wantStderrContains(t *testing.T, r *result, subs ...string) {
	t.Helper()
	for _, sub := range subs {
		if !bytes.Contains(r.stderr, []byte(sub)) {
			t.Errorf("stderr does not contain %q\nstderr: %.4000s", sub, r.stderr)
		}
	}
}

// wantStderrLacks checks that the plugin's stderr contains none of the
// substrings in subs. Tests apply it to a run whose request does not hold
// the parameters keys that wantStderrContains looks for in another run, to
// show that a match there cannot come from unrelated log text.
func wantStderrLacks(t *testing.T, r *result, subs ...string) {
	t.Helper()
	for _, sub := range subs {
		if bytes.Contains(r.stderr, []byte(sub)) {
			t.Errorf("stderr contains %q, which the request does not hold, so finding it in stderr proves nothing\nstderr: %.4000s", sub, r.stderr)
		}
	}
}
