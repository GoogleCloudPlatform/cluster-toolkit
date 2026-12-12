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

// Package runner provides out-of-process plugin runners and directory
// resolvers for recovery and test plugins.
package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	osexec "os/exec"
	"strings"
	"syscall"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"
)

// DefaultTimeout bounds one plugin run when RecoveryExecPlugin.Timeout is zero.
const DefaultTimeout = 30 * time.Second

// Output caps, fixed by the adapter (not per plugin).
const (
	// MaxStdoutBytes is the most stdout the adapter reads from a plugin;
	// more is an error (no retry).
	MaxStdoutBytes = 16 << 20
	// StderrTailBytes is how much of the end of a plugin's stderr is kept
	// and forwarded to the engine log; older output is dropped.
	StderrTailBytes = 1 << 20
)

// killGrace is how long the adapter waits after cancelling a plugin before
// it stops waiting for its pipes to close.
const killGrace = 2 * time.Second

var _ api.RecoveryPlugin = (*RecoveryExecPlugin)(nil)

// RecoveryExecPlugin runs a recovery plugin binary over the wire protocol. It
// is plumbing only: it wraps the request in the schema_version envelope,
// runs the binary once, and maps its output, exit code and timeout to a
// response or an error. No retry. It is the only place the envelope is
// produced or parsed; plugin binaries see the envelope, never a bare
// RecoveryPluginRequest.
type RecoveryExecPlugin struct {
	// Path is the plugin binary, <plugin_dir>/<name>. The spec never carries
	// paths; RecoveryPluginDirResolver builds them for the Recovery engine.
	Path string
	// Args is recoveryActionRegistry[].args for the action this adapter was
	// built for: argv is [Path] + Args, nothing more. Nil means argv == [Path].
	// Static, from the spec; nothing from the request is put on argv.
	Args []string
	// Timeout bounds one run. Zero means DefaultTimeout. On expiry the
	// process is killed and Execute returns an error.
	Timeout time.Duration
	// Env is the child's complete environment. Nil means a minimal one
	// (PATH only): the plugin inherits nothing from the engine.
	Env []string
	// Logger receives the plugin's stderr, one record per run, and nothing
	// else. Nil discards it.
	Logger *slog.Logger
}

// Execute runs the plugin binary for req. Anything other than a well-formed
// success response is an error: an error body (which wins over the exit
// code, even exit 0), a non-zero exit without a body, a crash, a timeout, a
// missing or non-executable binary, unparsable stdout, or a schema version
// mismatch.
func (p *RecoveryExecPlugin) Execute(ctx context.Context, req *api.RecoveryPluginRequest) (*api.RecoveryPluginResponse, error) {
	if p == nil || p.Path == "" {
		return nil, errors.New("exec plugin: no binary path")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	in, err := json.Marshal(api.RequestEnvelope{SchemaVersion: api.RecoveryPluginSchemaVersion, Request: req})
	if err != nil {
		return nil, fmt.Errorf("exec plugin %s: encoding request: %w", p.Path, err)
	}
	res := p.runCommand(ctx, in)
	exited, err := p.checkProcessOutcome(res)
	if err != nil {
		return nil, err
	}
	return p.decodeResponseEnvelope(res.stdout, res.runErr, exited)
}

type recoveryExecResult struct {
	stdout   []byte
	overflow bool
	timeout  time.Duration
	runErr   error
	ctxErr   error
}

func (p *RecoveryExecPlugin) runCommand(ctx context.Context, in []byte) recoveryExecResult {
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)

	cmd := osexec.CommandContext(runCtx, p.Path, p.Args...)
	cmd.Env = p.Env
	if cmd.Env == nil {
		cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
	}
	cmd.Stdin = bytes.NewReader(in)
	stdout := &cappedBuffer{max: MaxStdoutBytes}
	stderr := &tailBuffer{max: StderrTailBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	// Run the plugin in its own process group and kill the whole group on
	// cancel or after exit, so a helper it spawned never outlives Execute.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = killGrace

	runErr := cmd.Run()
	ctxErr := runCtx.Err()
	cancel()
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if p.Logger != nil && stderr.Len() > 0 {
		p.Logger.Info("plugin stderr", "plugin", p.Path, "stderr", strings.TrimRight(stderr.String(), "\n"))
	}
	return recoveryExecResult{
		stdout:   stdout.Bytes(),
		overflow: stdout.overflow,
		timeout:  timeout,
		runErr:   runErr,
		ctxErr:   ctxErr,
	}
}

func (p *RecoveryExecPlugin) checkProcessOutcome(res recoveryExecResult) (bool, error) {
	if res.overflow {
		return false, fmt.Errorf("exec plugin %s: stdout exceeds %d bytes", p.Path, MaxStdoutBytes)
	}
	if res.runErr == nil {
		return false, nil
	}
	// Checks run in fixed order and the error
	// names the first failing one: (1) process outcome, (2) stdout parses,
	// (3) schema_version, (4) error body, (5) exit code, (6) response body.
	var exitErr *osexec.ExitError
	exited := errors.As(res.runErr, &exitErr) && exitErr.Exited()
	switch {
	case errors.Is(res.ctxErr, context.DeadlineExceeded):
		return false, fmt.Errorf("exec plugin %s: timed out after %s: %w", p.Path, res.timeout, context.DeadlineExceeded)
	case res.ctxErr != nil:
		return false, fmt.Errorf("exec plugin %s: %w", p.Path, res.ctxErr)
	case !exited:
		// Failed to start, or killed by a signal: no exit code to report.
		return false, fmt.Errorf("exec plugin %s: %w", p.Path, res.runErr)
	}
	return exited, nil
}

func (p *RecoveryExecPlugin) decodeResponseEnvelope(stdout []byte, runErr error, exited bool) (*api.RecoveryPluginResponse, error) {
	var env api.ResponseEnvelope
	if err := json.Unmarshal(stdout, &env); err != nil {
		if exited {
			// A crash usually leaves no envelope; name the exit code too.
			return nil, fmt.Errorf("exec plugin %s: %w with unparsable response: %v", p.Path, runErr, err)
		}
		return nil, fmt.Errorf("exec plugin %s: unparsable response: %v", p.Path, err)
	}
	switch {
	case env.SchemaVersion != api.RecoveryPluginSchemaVersion:
		return nil, fmt.Errorf("exec plugin %s: schema_version %q, want %q", p.Path, env.SchemaVersion, api.RecoveryPluginSchemaVersion)
	case env.Error != nil:
		// An error body wins over the exit code, even exit 0.
		if env.Error.Reason == "" {
			return nil, fmt.Errorf("exec plugin %s: plugin returned empty error reason", p.Path)
		}
		return nil, fmt.Errorf("exec plugin %s: %s", p.Path, env.Error.Reason)
	case exited:
		if env.Response != nil {
			return nil, fmt.Errorf("exec plugin %s: %w; its success response was discarded", p.Path, runErr)
		}
		return nil, fmt.Errorf("exec plugin %s: %w", p.Path, runErr)
	case env.Response == nil:
		return nil, fmt.Errorf("exec plugin %s: response has neither response nor error", p.Path)
	case env.Response.Command == "":
		return nil, fmt.Errorf("exec plugin %s: response has empty command", p.Path)
	}
	return env.Response, nil
}

// cappedBuffer keeps at most max bytes and flags any overflow.
// cappedBuffer keeps the first max bytes written and records whether more
// arrived. It deliberately does not embed bytes.Buffer: an embedded Buffer
// would expose ReadFrom, which io.Copy (used by exec for non-file writers)
// prefers over Write, bypassing the cap.
type cappedBuffer struct {
	buf      bytes.Buffer
	max      int
	overflow bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.buf.Len(); len(p) > room {
		b.overflow = true
		b.buf.Write(p[:room])
		return len(p), nil // Keep draining so the child is not blocked.
	}
	return b.buf.Write(p)
}

func (b *cappedBuffer) Bytes() []byte { return b.buf.Bytes() }

// tailBuffer keeps the last max bytes written (same non-embedding reason).
type tailBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	n, err := b.buf.Write(p)
	if b.buf.Len() > b.max {
		b.buf.Next(b.buf.Len() - b.max)
	}
	return n, err
}

func (b *tailBuffer) Len() int       { return b.buf.Len() }
func (b *tailBuffer) String() string { return b.buf.String() }
