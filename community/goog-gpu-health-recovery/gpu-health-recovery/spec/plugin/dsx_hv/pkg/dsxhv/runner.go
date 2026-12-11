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

package dsxhv

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
	"syscall"
)

// commandResult holds the outcome of one health-validation subprocess call.
type commandResult struct {
	Stdout   []byte
	ExitCode int
	// Signal is non-zero when the subprocess was terminated by a signal.
	Signal syscall.Signal
	// Err is a non-exit execution error (e.g. exec error or context
	// cancellation). It is nil when the process ran and exited or was signaled.
	Err error
}

// commandRunner executes health-validation with the given arguments and
// forwards its stderr stream to stderr.
type commandRunner interface {
	Run(ctx context.Context, path string, args []string, stderr io.Writer) commandResult
}

// execRunner runs health-validation directly with os/exec: no shell,
// inherited environment, disconnected stdin, inherited process group so
// engine SIGTERM/SIGKILL reaches the whole group, and concurrent
// stdout/stderr draining to avoid pipe deadlocks.
type execRunner struct{}

func (execRunner) Run(ctx context.Context, path string, args []string, stderr io.Writer) commandResult {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stdin = nil
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if err == nil {
		return commandResult{Stdout: stdout.Bytes(), ExitCode: 0}
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		res := commandResult{
			Stdout:   stdout.Bytes(),
			ExitCode: exitErr.ExitCode(),
		}
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			res.Signal = ws.Signal()
		}
		return res
	}
	return commandResult{Stdout: stdout.Bytes(), ExitCode: -1, Err: err}
}

// readBinaryVersion invokes `health-validation version --short` once per
// plugin run. Surrounding whitespace is trimmed, and any failure (non-zero
// exit, signal, or execution error) yields "" without failing the run.
func readBinaryVersion(ctx context.Context, runner commandRunner, hvPath string, stderr io.Writer) string {
	res := runner.Run(ctx, hvPath, []string{"version", "--short"}, stderr)
	if res.Err != nil || res.Signal != 0 || res.ExitCode != 0 {
		return ""
	}
	return strings.TrimSpace(string(res.Stdout))
}
