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

package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	osexec "os/exec"
	"path/filepath"
	"syscall"
	"time"
	"unicode/utf8"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"
)

const (
	// maxStdout is the most stdout a plugin may write.
	maxStdout = 16 << 20
	// maxLogged caps how much of a plugin's stderr or rejected stdout is
	// logged. The end is kept, since that is where tools say why they failed.
	maxLogged = 1 << 20
	// stopGrace is how long a plugin gets between SIGTERM and SIGKILL.
	stopGrace = 2 * time.Second
)

var (
	// reapWait caps each of two waits after SIGKILL, which Run sends to the
	// plugin's group every time, even when the plugin exited on its own.
	// First, Run waits at most reapWait for the plugin itself to exit. If it
	// hasn't, it is stuck in the kernel, and Run returns an error with the
	// plugin still running. Then Run waits at most reapWait for the rest of
	// the group to be gone and the pipes to close. If anything is still
	// running or holding the pipes after that, Run logs a warning and returns
	// the plugin's answer or stop error. It is a var so tests can shorten it.
	reapWait = 5 * time.Second
	// killGroup sends SIGKILL to a process group. Tests replace it to act out
	// a plugin that SIGKILL can't end.
	killGroup = func(pgid int) { _ = syscall.Kill(-pgid, syscall.SIGKILL) }
)

var errStdoutLimit = fmt.Errorf("stdout is over %d bytes", maxStdout)

// The checks decodeEnvelope makes on a response envelope before it reads the
// body. Its error wraps the one for the first check that fails.
var (
	errSchemaVersion   = errors.New("unsupported schema_version")
	errBodyCount       = errors.New("want exactly one of response and error")
	errBodyForExitCode = errors.New("body does not go with the exit code")
)

// TestExecPlugin runs a test plugin binary. It is the only place that builds
// and parses the test plugin wire envelopes: it writes the request to the
// binary's stdin as one api.TestPluginRequestEnvelope in JSON, closes stdin,
// and reads one api.TestPluginResponseEnvelope in JSON from stdout. The
// binary inherits this process's environment.
//
// The binary exits 0 with an envelope that holds a response body, or 1 with
// an envelope that holds an error body, which Run returns as a
// *api.TestPluginError. Any other exit, a signal, stdout that breaks the
// schema (see decodeEnvelope), a body that does not go with the exit code,
// more than 16 MiB of stdout, or ctx ending is an error that is not a
// *api.TestPluginError. When ctx ends or stdout is too long, the
// binary's process group gets SIGTERM, then SIGKILL 2 seconds later. A binary
// that exits on its own still has the rest of its process group killed, so
// nothing it started keeps running. Either way, Run then waits at most
// reapWait for the group to be gone, and logs a warning if anything is still
// running or holding the binary's pipes. If the binary itself still hasn't
// exited reapWait after SIGKILL, Run returns an error that says so, which
// also wraps why Run was stopping it, if it was. The plugin's answer counts
// only once stdout and stderr are closed, so a plugin that leaves a child
// holding them runs until ctx ends.
type TestExecPlugin struct {
	// Path is the binary to run. It must be absolute, so $PATH and the
	// working directory never pick the binary.
	Path string
	// Logger gets the end of the plugin's stderr, and of any stdout Run
	// rejects. Nil discards them.
	Logger *slog.Logger
}

var _ api.TestPlugin = (*TestExecPlugin)(nil)

// Run implements api.TestPlugin.
func (p *TestExecPlugin) Run(ctx context.Context, args []string, req api.TestPluginRequest) (*api.TestPluginResponse, error) {
	if !filepath.IsAbs(p.Path) {
		return nil, fmt.Errorf("test plugin path %q is not absolute", p.Path)
	}
	input, err := encodeRequest(req)
	if err != nil {
		return nil, fmt.Errorf("encoding request for %s: %v", p.Path, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out, err := runProcess(ctx, p.Path, args, input)
	if err != nil {
		return nil, err
	}
	resp, err := out.decode()
	logger := p.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	level := slog.LevelInfo
	if err != nil {
		level = slog.LevelWarn
	}
	if len(out.stderr) > 0 {
		logger.Log(ctx, level, "test plugin stderr", "plugin", p.Path, "stderr", lastBytes(out.stderr, maxLogged))
	}
	if out.stragglers {
		logger.WarnContext(ctx, "test plugin left processes running or holding its pipes", "plugin", p.Path)
	}
	var pluginErr *api.TestPluginError
	if err != nil && !errors.As(err, &pluginErr) && len(out.stdout) > 0 {
		logger.Log(ctx, level, "test plugin stdout", "plugin", p.Path, "stdout", lastBytes(out.stdout, maxLogged))
	}
	if err != nil {
		return nil, fmt.Errorf("test plugin %s: %w", p.Path, err)
	}
	return resp, nil
}

// processOutput is what one plugin process left behind.
type processOutput struct {
	stdout []byte // at most maxStdout+1 bytes
	stderr []byte // the last maxLogged+1 bytes
	state  *os.ProcessState
	// stopped is why Run stopped the plugin: ctx's error or errStdoutLimit.
	// It is nil if the plugin ended on its own.
	stopped error
	// stragglers is true when processes in the plugin's group outlived reapWait.
	stragglers bool
}

// decode turns the exit status and stdout into a response or an error.
func (o *processOutput) decode() (*api.TestPluginResponse, error) {
	if o.stopped != nil {
		return nil, fmt.Errorf("stopped: %w", o.stopped)
	}
	switch code := o.state.ExitCode(); code {
	case 0, 1:
		resp, pluginErr, err := decodeEnvelope(o.stdout, code)
		if err != nil {
			return nil, fmt.Errorf("exit %d with a bad response envelope: %w", code, err)
		}
		if pluginErr != nil {
			return nil, pluginErr
		}
		return resp, nil
	default:
		return nil, fmt.Errorf("plugin ended with %v", o.state)
	}
}

// startProcess creates pipes and starts the plugin in its own process group.
func startProcess(path string, args []string) (cmd *osexec.Cmd, stdinW, stdoutR, stderrR *os.File, err error) {
	// Run owns every pipe, so it alone decides when to stop reading.
	// exec.Cmd's own pipes would be closed as soon as the binary exits, while
	// a child of it may still be writing.
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, nil, nil, nil, err
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		closeAll(stdinR, stdinW)
		return nil, nil, nil, nil, err
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		closeAll(stdinR, stdinW, stdoutR, stdoutW)
		return nil, nil, nil, nil, err
	}
	cmd = osexec.Command(path, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdinR, stdoutW, stderrW
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	startErr := cmd.Start()
	closeAll(stdinR, stdoutW, stderrW)
	if startErr != nil {
		closeAll(stdinW, stdoutR, stderrR)
		return nil, nil, nil, nil, fmt.Errorf("starting test plugin: %v", startErr)
	}
	return cmd, stdinW, stdoutR, stderrR, nil
}

// waitForProcessEnd waits for the process and its pipes to finish, for ctx to
// end, or for stdout to overflow. When stopping early it sends SIGTERM to the
// process group and waits up to stopGrace for a clean exit.
func waitForProcessEnd(ctx context.Context, pgid int, ended, overflow <-chan struct{}) error {
	var stopped error
	select {
	case <-ended:
		// A plugin can write too much and exit before the select sees the
		// overflow. Too much stdout is an error either way.
		select {
		case <-overflow:
			stopped = errStdoutLimit
		default:
		}
	case <-ctx.Done():
		stopped = ctx.Err()
	case <-overflow:
		stopped = errStdoutLimit
	}
	if stopped != nil {
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
		grace := time.NewTimer(stopGrace)
		select {
		case <-ended:
		case <-grace.C:
		}
		grace.Stop()
	}
	return stopped
}

// runProcess starts the plugin in its own process group, feeds it input, and
// collects its output until it ends or Run stops it.
func runProcess(ctx context.Context, path string, args []string, input []byte) (*processOutput, error) {
	cmd, stdinW, stdoutR, stderrR, err := startProcess(path, args)
	if err != nil {
		return nil, err
	}
	defer closeAll(stdinW, stdoutR, stderrR)
	pgid := cmd.Process.Pid

	stdinDone := make(chan struct{})
	go func() {
		defer close(stdinDone)
		// A plugin may exit without reading stdin; the write error that
		// causes says nothing about the test.
		_, _ = stdinW.Write(input)
		_ = stdinW.Close()
	}()

	out := &processOutput{}
	overflow := make(chan struct{})
	stdoutDone := make(chan struct{})
	go func() {
		defer close(stdoutDone)
		var buf bytes.Buffer
		if n, _ := io.Copy(&buf, io.LimitReader(stdoutR, maxStdout+1)); n > maxStdout {
			close(overflow)
			// Keep draining so the plugin never blocks on a full pipe while
			// it is being stopped.
			_, _ = io.Copy(io.Discard, stdoutR)
		}
		out.stdout = buf.Bytes()
	}()
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		// Keep one byte over maxLogged so lastBytes sees the cut and starts on a rune boundary.
		tail := &tailBuffer{max: maxLogged + 1}
		_, _ = io.Copy(tail, stderrR)
		out.stderr = []byte(tail.String())
	}()
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		_ = cmd.Wait()
	}()
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		<-exited
		<-stdoutDone
		<-stderrDone
	}()

	out.stopped = waitForProcessEnd(ctx, pgid, ended, overflow)
	// This also kills anything the plugin left behind in its group after
	// exiting on its own.
	killGroup(pgid)
	reap := time.NewTimer(reapWait)
	defer reap.Stop()
	select {
	case <-exited:
	case <-reap.C:
		// SIGKILL didn't end the plugin, so it is stuck in the kernel. Closing
		// our pipe ends lets the stdin, stdout and stderr goroutines finish.
		// The goroutine in cmd.Wait stays blocked until the plugin dies, and
		// it may still write cmd.ProcessState then, so don't read it.
		closeAll(stdinW, stdoutR, stderrR)
		<-stdinDone
		<-stdoutDone
		<-stderrDone
		if out.stopped != nil {
			return nil, fmt.Errorf("test plugin %s did not exit %v after SIGKILL; stopped: %w", path, reapWait, out.stopped)
		}
		return nil, fmt.Errorf("test plugin %s did not exit %v after SIGKILL", path, reapWait)
	}
	out.stragglers = waitGone(pgid, stdoutR, stderrR, stdoutDone, stderrDone)
	// Unblocks a write the plugin never read.
	_ = stdinW.Close()
	<-stdinDone
	out.state = cmd.ProcessState
	return out, nil
}

// waitGone waits until every process in the group is gone and both readers
// are done, for at most reapWait. A killed child of the plugin is reparented,
// so the group is gone only once its new parent reaps it, which is the one
// sure sign it has closed every file it had open. It reports whether any
// process in the group (or pipe holder) was still running when reapWait ran
// out.
func waitGone(pgid int, stdout, stderr *os.File, stdoutDone, stderrDone <-chan struct{}) bool {
	deadline := time.Now().Add(reapWait)
	for syscall.Kill(-pgid, 0) == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	stragglers := syscall.Kill(-pgid, 0) == nil
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	for _, done := range []<-chan struct{}{stdoutDone, stderrDone} {
		select {
		case <-done:
			continue
		default:
		}
		select {
		case <-done:
		case <-timer.C:
			// Something outside the group still holds a pipe. Closing our
			// ends unblocks the readers.
			closeAll(stdout, stderr)
			<-stdoutDone
			<-stderrDone
			return true
		}
	}
	return stragglers
}

// encodeRequest returns what Run writes to a plugin's stdin: req in a request
// envelope, with nil params sent as {}.
func encodeRequest(req api.TestPluginRequest) ([]byte, error) {
	if req.Params == nil {
		req.Params = map[string]string{}
	}
	return json.Marshal(api.TestPluginRequestEnvelope{SchemaVersion: api.TestPluginSchemaVersion, Request: &req})
}

// decodeEnvelope parses stdout as one response envelope from a plugin that
// exited with exitCode, which must be 0 or 1, and checks it against the
// response schema. It returns the response body, or else the error body.
//
// The checks run in this order, and the error is for the first that fails:
// stdout is exactly one JSON object with no field the envelope does not have;
// schema_version is present and is api.TestPluginSchemaVersion
// (errSchemaVersion); exactly one of response and error is present
// (errBodyCount); exit 0 comes with a response and exit 1 with an error
// (errBodyForExitCode); the body matches the schema. A body is not read at
// all before the checks ahead of it pass, so a plugin that speaks another
// schema version is reported as that and not as a broken body.
func decodeEnvelope(stdout []byte, exitCode int) (*api.TestPluginResponse, *api.TestPluginError, error) {
	var env wireEnvelope
	if err := decodeStrict(stdout, &env); err != nil {
		return nil, nil, err
	}
	if err := validateEnvelope(env, exitCode); err != nil {
		return nil, nil, err
	}
	if env.Error != nil {
		pluginErr, err := decodeError(env.Error)
		if err != nil {
			return nil, nil, fmt.Errorf("error: %v", err)
		}
		return nil, pluginErr, nil
	}
	resp, err := decodeResponse(env.Response)
	if err != nil {
		return nil, nil, fmt.Errorf("response: %v", err)
	}
	return resp, nil, nil
}

func validateEnvelope(env wireEnvelope, exitCode int) error {
	if env.SchemaVersion == nil {
		return fmt.Errorf("%w: it is missing, want %q", errSchemaVersion, api.TestPluginSchemaVersion)
	}
	if *env.SchemaVersion != api.TestPluginSchemaVersion {
		return fmt.Errorf("%w: got %q, want %q", errSchemaVersion, *env.SchemaVersion, api.TestPluginSchemaVersion)
	}
	// A body that is null still counts as present here; its decoder rejects
	// it.
	hasResponse, hasError := env.Response != nil, env.Error != nil
	switch {
	case hasResponse && hasError:
		return fmt.Errorf("%w: both are present", errBodyCount)
	case !hasResponse && !hasError:
		return fmt.Errorf("%w: neither is present", errBodyCount)
	case exitCode == 0 && hasError:
		return fmt.Errorf("%w: exit 0 with an error body", errBodyForExitCode)
	case exitCode != 0 && hasResponse:
		return fmt.Errorf("%w: exit %d with a response body", errBodyForExitCode, exitCode)
	}
	return nil
}

// decodeResponse parses body, the response of a response envelope, as an
// api.TestPluginResponse and checks it against the response schema.
func decodeResponse(body []byte) (*api.TestPluginResponse, error) {
	if isNull(body) {
		return nil, errors.New("null is not allowed")
	}
	var w wireResponse
	if err := decodeStrict(body, &w); err != nil {
		return nil, err
	}
	if w.PluginVersion == nil || w.RawOutput == nil || w.Measurements == nil {
		return nil, errors.New("missing one of plugin_version, raw_output, measurements")
	}
	resp := &api.TestPluginResponse{
		PluginVersion: *w.PluginVersion,
		RawOutput:     *w.RawOutput,
		Measurements:  make([]api.Measurement, 0, len(*w.Measurements)),
	}
	for i, wm := range *w.Measurements {
		m, err := decodeMeasurement(wm)
		if err != nil {
			return nil, fmt.Errorf("measurements[%d]: %w", i, err)
		}
		resp.Measurements = append(resp.Measurements, m)
	}
	if err := resp.Validate(); err != nil {
		return nil, err
	}
	return resp, nil
}

func decodeMeasurement(wm wireMeasurement) (api.Measurement, error) {
	if wm.CheckID == nil || wm.Entity == nil || wm.Values == nil || wm.Messages == nil {
		return api.Measurement{}, errors.New("missing one of check_id, entity, values, messages")
	}
	if wm.Error.set && wm.Error.val == "" {
		return api.Measurement{}, errors.New("error must not be empty when set")
	}
	m := api.Measurement{
		CheckID:  *wm.CheckID,
		Error:    wm.Error.val,
		Values:   *wm.Values,
		Messages: make([]string, 0, len(*wm.Messages)),
	}
	for j, msg := range *wm.Messages {
		if msg == nil {
			return api.Measurement{}, fmt.Errorf("messages[%d] is null", j)
		}
		m.Messages = append(m.Messages, *msg)
	}
	entity, err := decodeEntity(wm.Entity)
	if err != nil {
		return api.Measurement{}, err
	}
	m.Entity = entity
	return m, nil
}

func decodeEntity(we *wireEntity) (api.Entity, error) {
	var entity api.Entity
	if we.Node.set {
		entity.Node = &api.NodeRef{}
	}
	if we.GPU.set {
		g := we.GPU.val
		if !g.UUID.set || g.UUID.val == "" {
			return api.Entity{}, errors.New("entity.gpu.uuid must be non-empty")
		}
		entity.GPU = &api.GPURef{UUID: g.UUID.val}
	}
	return entity, nil
}

// decodeError parses body, the error of a response envelope, as an
// api.TestPluginError and checks it against the response schema.
func decodeError(body []byte) (*api.TestPluginError, error) {
	if isNull(body) {
		return nil, errors.New("null is not allowed")
	}
	var w wireError
	if err := decodeStrict(body, &w); err != nil {
		return nil, err
	}
	if w.Reason == nil || w.RawOutput == nil {
		return nil, errors.New("missing one of reason, raw_output")
	}
	if *w.Reason == "" {
		return nil, errors.New("reason is empty")
	}
	return &api.TestPluginError{Reason: *w.Reason, RawOutput: *w.RawOutput}, nil
}

// decodeStrict decodes exactly one JSON value from data into v and rejects
// fields v does not have. Pointer fields in v stay nil when the field is
// missing or null, so callers can tell a missing required field from an empty
// one. Note that encoding/json matches field names case-insensitively (ASCII
// only) and keeps the last of duplicate keys.
func decodeStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("more than one JSON value")
	}
	return nil
}

// opt is an optional wire field. Unlike a pointer, it rejects an explicit
// null, which the schema allows for no field.
type opt[T any] struct {
	val T
	set bool
}

func (o *opt[T]) UnmarshalJSON(data []byte) error {
	if isNull(data) {
		return errors.New("null is not allowed")
	}
	o.set = true
	// A custom unmarshaler doesn't inherit DisallowUnknownFields, so decode
	// strictly again.
	return decodeStrict(data, &o.val)
}

// isNull reports whether data is the JSON value null.
func isNull(data []byte) bool {
	return bytes.Equal(bytes.TrimSpace(data), []byte("null"))
}

// The wire types mirror the response schema. Required fields are pointers so
// that a missing field is caught rather than read as its zero value.

// wireEnvelope keeps its bodies undecoded, so that decodeEnvelope can check
// the envelope before it reads a body. A body is nil when its field is
// missing and "null" when the field is null.
type wireEnvelope struct {
	SchemaVersion *string         `json:"schema_version"`
	Response      json.RawMessage `json:"response"`
	Error         json.RawMessage `json:"error"`
}

type wireError struct {
	Reason    *string `json:"reason"`
	RawOutput *string `json:"raw_output"`
}

type wireResponse struct {
	PluginVersion *string            `json:"plugin_version"`
	RawOutput     *string            `json:"raw_output"`
	Measurements  *[]wireMeasurement `json:"measurements"`
}

type wireMeasurement struct {
	CheckID  *string         `json:"check_id"`
	Entity   *wireEntity     `json:"entity"`
	Error    opt[string]     `json:"error"`
	Values   *map[string]any `json:"values"`
	Messages *[]*string      `json:"messages"` // *string catches null items
}

type wireEntity struct {
	Node opt[struct{}] `json:"node"` // strict decoding keeps it {}
	GPU  opt[wireGPU]  `json:"gpu"`
}

type wireGPU struct {
	UUID opt[string] `json:"uuid"`
}

// lastBytes returns the last n bytes of b as a string, starting at a rune
// boundary.
func lastBytes(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	b = b[len(b)-n:]
	for len(b) > 0 && !utf8.RuneStart(b[0]) {
		b = b[1:]
	}
	return string(b)
}

func closeAll(files ...*os.File) {
	for _, f := range files {
		_ = f.Close()
	}
}
