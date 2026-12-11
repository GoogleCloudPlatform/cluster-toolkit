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

// Binary fakeplugin is a recovery plugin for tests of the wire protocol. It
// speaks the stdin/stdout JSON protocol and misbehaves on request: the
// FAKE_MODE environment variable picks what it does.
//
//	ok       (default) answer {"response": {"command": "fake-plugin-command"}}, exit 0
//	echo     answer with command = the request JSON exactly as received
//	argv     answer with command = the JSON array of os.Args[1:]
//	env      answer with command = the process environment, one entry per line
//	extra    like ok, plus an unknown top-level field in the envelope
//	stderr   like ok, after writing noise to stderr
//	error    exit 2 with {"error": {"reason": "bad params"}}
//	okerror  exit 0 with an error body
//	crash    exit 1 without writing JSON
//	badjson  exit 0 writing text that is not JSON
//	version  like ok but with schema_version "v2"
//	hang     write the pid to FAKE_PID_FILE (if set), then sleep 10 minutes
//
// When FAKE_COUNT_FILE is set, every invocation appends a line ("1\n") so
// contract tests can verify the binary was executed once (no retry).
//
// When FAKE_MESSAGE is set, every success response carries it as
// response.message, as is. When it is unset or empty the response has no
// message key.
//
// Any mode first checks that stdin carries a schema_version "v1" envelope
// with a request; otherwise it exits 3 with an error body, which makes a
// wrong invocation visible in tests. argv is not checked: the adapter runs
// the binary with exactly the action's args, which may be none, and the
// argv mode reports what arrived.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const schemaVersion = "v1"

type envelope struct {
	SchemaVersion string          `json:"schema_version"`
	Request       json.RawMessage `json:"request"`
}

func main() {
	os.Exit(run())
}

func run() int {
	if len(os.Args) == 2 && os.Args[1] == "--sleep" {
		time.Sleep(10 * time.Minute)
		return 0
	}
	if err := recordCount(); err != nil {
		return fail(3, err.Error())
	}
	env, err := readEnvelope(os.Stdin)
	if err != nil {
		return fail(3, err.Error())
	}
	if len(os.Args) == 2 && os.Args[1] == "--dump-env" {
		return ok(strings.Join(os.Environ(), "\n"), "")
	}
	mode := os.Getenv("FAKE_MODE")
	handler, exists := modeHandlers[mode]
	if !exists {
		return fail(3, "unknown FAKE_MODE "+strconv.Quote(mode))
	}
	return handler(env)
}

func recordCount() error {
	path := os.Getenv("FAKE_COUNT_FILE")
	if path == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("opening count file: %w", err)
	}
	_, writeErr := f.WriteString("1\n")
	closeErr := f.Close()
	if writeErr != nil {
		return fmt.Errorf("writing count file: %w", writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("closing count file: %w", closeErr)
	}
	return nil
}

func readEnvelope(r io.Reader) (envelope, error) {
	in, err := io.ReadAll(r)
	if err != nil {
		return envelope{}, fmt.Errorf("reading stdin: %w", err)
	}
	var env envelope
	if err := json.Unmarshal(in, &env); err != nil {
		return envelope{}, fmt.Errorf("stdin is not a request envelope: %w", err)
	}
	if env.SchemaVersion != schemaVersion || len(env.Request) == 0 {
		return envelope{}, fmt.Errorf("bad envelope: schema_version %q, request present %t", env.SchemaVersion, len(env.Request) > 0)
	}
	return env, nil
}

func writePIDFile(pid int) error {
	path := os.Getenv("FAKE_PID_FILE")
	if path == "" {
		return nil
	}
	return os.WriteFile(path, []byte(strconv.Itoa(pid)), 0o600)
}

func rawOutput(line string, code int) func(envelope) int {
	return func(envelope) int {
		_, _ = fmt.Fprintln(os.Stdout, line)
		return code
	}
}

var modeHandlers = map[string]func(envelope) int{
	"":               modeOK,
	"ok":             modeOK,
	"echo":           func(env envelope) int { return ok(string(env.Request), "") },
	"argv":           modeArgv,
	"env":            func(envelope) int { return ok(strings.Join(os.Environ(), "\n"), "") },
	"extra":          func(envelope) int { return ok("fake-plugin-command", `"future_field": {"nested": true}, `) },
	"stderr":         modeStderr,
	"error":          modeError,
	"rejectparam":    modeRejectParam,
	"requirejourney": modeRequireJourney,
	"okerror":        func(envelope) int { return fail(0, "error body with exit 0") },
	"crash":          modeCrash,
	"badjson":        rawOutput("this is not json", 0),
	"version":        rawOutput(`{"schema_version": "v2", "response": {"command": "fake-plugin-command"}}`, 0),
	"okexit2":        modeOKExit2,
	"noversion":      rawOutput(`{"response": {"command": "fake-plugin-command"}}`, 0),
	"emptyenvelope":  rawOutput(fmt.Sprintf(`{"schema_version": %q}`, schemaVersion), 0),
	"emptycmd":       rawOutput(fmt.Sprintf(`{"schema_version": %q, "response": {}}`, schemaVersion), 0),
	"emptyreason":    rawOutput(fmt.Sprintf(`{"schema_version": %q, "error": {}}`, schemaVersion), 1),
	"orphan":         modeOrphan,
	"bigstdout":      modeBigStdout,
	"bigstderr":      modeBigStderr,
	"hang":           modeHang,
}

func modeOK(envelope) int {
	cmd := os.Getenv("FAKE_COMMAND")
	if cmd == "" {
		cmd = "fake-plugin-command"
	}
	return ok(cmd, "")
}

func modeArgv(envelope) int {
	argv, _ := json.Marshal(append([]string{}, os.Args[1:]...))
	return ok(string(argv), "")
}

func modeStderr(envelope) int {
	_, _ = fmt.Fprintln(os.Stderr, "fakeplugin: noise on stderr")
	_, _ = fmt.Fprintln(os.Stderr, "{not json either}")
	return ok("fake-plugin-command", "")
}

func modeError(envelope) int {
	reason := os.Getenv("FAKE_ERROR_REASON")
	if reason == "" {
		reason = "bad params"
	}
	return fail(2, reason)
}

func modeRejectParam(env envelope) int {
	var parsed struct {
		Parameters map[string]string `json:"parameters"`
	}
	if err := json.Unmarshal(env.Request, &parsed); err != nil {
		return fail(3, "parsing request: "+err.Error())
	}
	if parsed.Parameters["timeout"] == "60" {
		return fail(2, "timeout 60 rejected")
	}
	return ok("x", "")
}

func modeRequireJourney(env envelope) int {
	var parsed struct {
		Journey json.RawMessage `json:"journey"`
	}
	if err := json.Unmarshal(env.Request, &parsed); err != nil {
		return fail(3, "parsing request: "+err.Error())
	}
	if len(parsed.Journey) == 0 || string(parsed.Journey) == "null" {
		return fail(2, "journey required")
	}
	return ok("x", "")
}

func modeCrash(envelope) int {
	_, _ = fmt.Fprintln(os.Stderr, "fakeplugin: crashing")
	return 1
}

func modeOKExit2(envelope) int {
	ok("fake-plugin-command", "")
	return 2
}

func modeOrphan(envelope) int {
	self, err := os.Executable()
	if err != nil {
		return fail(3, "resolving self: "+err.Error())
	}
	// Detach stdio so cmd.Run returns when fakeplugin exits while the child lingers.
	child := exec.Command(self, "--sleep")
	if err := child.Start(); err != nil {
		return fail(3, "spawning orphan: "+err.Error())
	}
	if err := writePIDFile(child.Process.Pid); err != nil {
		return fail(3, "writing pid file: "+err.Error())
	}
	return ok("fake-plugin-command", "")
}

func modeBigStdout(envelope) int {
	// 17 MiB of valid JSON: a success envelope padded with an ignored field.
	pad := strings.Repeat("x", 17<<20)
	_, _ = fmt.Fprintf(os.Stdout, `{"schema_version": %q, "padding": %q, "response": {"command": "fake-plugin-command"}}`+"\n", schemaVersion, pad)
	return 0
}

func modeBigStderr(envelope) int {
	// 2 MiB of stderr noise ending in a marker, then a normal success.
	_, _ = fmt.Fprint(os.Stderr, strings.Repeat("noise\n", (2<<20)/6))
	_, _ = fmt.Fprintln(os.Stderr, "tail-marker")
	return ok("fake-plugin-command", "")
}

func modeHang(envelope) int {
	if err := writePIDFile(os.Getpid()); err != nil {
		return fail(3, "writing pid file: "+err.Error())
	}
	time.Sleep(10 * time.Minute)
	return 0
}

// ok writes a success envelope. extra is injected verbatim before the
// response member to simulate unknown fields. FAKE_MESSAGE, when set, is
// added to the response as its message.
func ok(command, extra string) int {
	cmd, _ := json.Marshal(command)
	message := ""
	if m := os.Getenv("FAKE_MESSAGE"); m != "" {
		b, _ := json.Marshal(m)
		message = `, "message": ` + string(b)
	}
	_, _ = fmt.Fprintf(os.Stdout, `{"schema_version": %q, %s"response": {"command": %s%s}}`+"\n", schemaVersion, extra, cmd, message)
	return 0
}

// fail writes an error envelope and returns code.
func fail(code int, reason string) int {
	r, _ := json.Marshal(reason)
	_, _ = fmt.Fprintf(os.Stdout, `{"schema_version": %q, "error": {"reason": %s}}`+"\n", schemaVersion, r)
	return code
}
