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

// Package holdnode implements hold-node-plugin, the hold-node recovery plugin of
// gpu-health-recovery.
//
// The plugin serves the hold-node recovery action, which tells the customer to
// keep the node drained and out of service instead of reporting it as faulty
// right away. It validates the request and returns one fixed response: that
// instruction as the message, and a command that is an echo of it, because the
// response must have a command. It never runs
// the command, and it does no I/O other than reading stdin and writing stdout
// and stderr: it reads no file and no environment variable, starts no child
// process, and installs no signal handlers.
package holdnode

import (
	"fmt"
	"io"
)

// pluginName is the name of the executable, which the caller runs from its
// plugins directory.
const pluginName = "hold-node-plugin"

// holdInstruction is the message of every response, and the text that
// holdCommand prints. It is a constant: no value from the request is copied
// into it. holdCommand puts it in single quotes, so it must stay printable
// ASCII without a single quote.
const holdInstruction = "Continue to monitor this node: keep it drained and do not repair or report it on its own yet. Once a threshold number of other nodes in the same NVLink domain have also reached this state (recommended: 3), have the whole domain repaired together by reporting the sub-block as faulty (https://docs.cloud.google.com/ai-hypercomputer/docs/manage/report-faulty-sub-block) or opening a support ticket."

// holdCommand is the command of every response. Running it only prints
// holdInstruction, which is in single quotes so that a shell expands nothing
// in it.
//
// The echo is a placeholder until a better command is defined.
const holdCommand = "echo '" + holdInstruction + "'"

// Process exit codes.
const (
	// exitOK is returned with a response envelope.
	exitOK = 0
	// exitError is returned with an error envelope.
	exitError = 1
)

// Env is the process state one plugin run reads and writes. The plugin must
// not depend on anything else in the process, such as the working directory.
type Env struct {
	// Stdin holds exactly one request envelope. It is read to EOF, or until
	// the request is larger than maxRequestBytes.
	Stdin io.Reader
	// Stdout receives exactly one JSON envelope and nothing else.
	Stdout io.Writer
	// Stderr receives free-form logs. They are not meant to be parsed, but
	// one content is required: a line with the name of every
	// request.parameters key.
	Stderr io.Writer
}

// logFunc logs one line of diagnostics.
type logFunc func(format string, args ...any)

// Run runs hold-node-plugin and returns the process exit code. args are the CLI
// arguments without the binary name. The plugin takes none: any that are
// passed are ignored, with a note on env.Stderr.
//
// Run reads one request envelope from env.Stdin, to EOF or until the request
// is larger than maxRequestBytes, and writes exactly one envelope to
// env.Stdout, with a single Write:
//
//   - A response envelope with holdCommand and holdInstruction, returning
//     exitOK, when the request is valid.
//   - An error envelope, returning exitError, when it is not.
//
// Nothing is retried.
func Run(args []string, env Env) int {
	logf := func(format string, a ...any) {
		_, _ = fmt.Fprintf(env.Stderr, pluginName+": "+format+"\n", a...)
	}
	if len(args) > 0 {
		logf("ignoring command-line arguments %q", args)
	}

	envelope := responseEnvelope{SchemaVersion: schemaVersion}
	code := exitOK
	if err := checkRequest(env.Stdin, logf); err != nil {
		envelope.Error = &pluginError{Reason: capReason(err.Error())}
		code = exitError
	} else {
		envelope.Response = &pluginResponse{Command: holdCommand, Message: holdInstruction}
	}
	if err := writeEnvelope(env.Stdout, envelope); err != nil {
		logf("writing envelope to stdout: %v", err)
		return exitError
	}
	return code
}

// checkRequest reads the request envelope from stdin and reports why the
// plugin cannot accept it, or nil if it can. The text of the error is the
// reason of the error envelope, before capReason.
//
// At most maxRequestBytes+1 bytes are read from stdin. A longer request is an
// error, whatever it holds.
//
// It logs the name of every request.parameters key: the plugin reads no
// parameter, so every key is ignored.
func checkRequest(stdin io.Reader, logf logFunc) error {
	data, err := io.ReadAll(io.LimitReader(stdin, maxRequestBytes+1))
	if err != nil {
		return decodeErrorf("reading stdin: %v", err)
	}
	if len(data) > maxRequestBytes {
		return decodeErrorf("request is larger than %d bytes", maxRequestBytes)
	}
	req, err := decodeRequest(data)
	if err != nil {
		return err
	}
	for _, key := range req.paramKeys {
		logf("ignoring parameters key %s", key)
	}
	return req.validate()
}
