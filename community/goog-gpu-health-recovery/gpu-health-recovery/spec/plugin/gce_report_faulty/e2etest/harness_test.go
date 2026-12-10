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

// Package e2etest holds the black-box binary end-to-end tests for
// gce-report-faulty-plugin, the report-host-as-faulty recovery plugin.
//
// The tests run the real plugin binary the way the Recovery engine does: no
// arguments, one request envelope on stdin, its own process group, and a
// minimal environment. They observe only stdout, stderr, the exit status and
// the journey log tarball, which is the one file the plugin writes.
//
// This file is the harness. runPlugin checks the output contract on every
// run: stdout is exactly one envelope, a response with exit code 0 or an
// error with exit code 1. For a response it also parses the command the way
// a POSIX shell and gcloud would, checks the size limits that hold for every
// command, and checks the response's message against the command.
package e2etest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/go-cmp/cmp"
	"github.com/santhosh-tekuri/jsonschema/v5"
)

const (
	// pluginBinEnv overrides where the tests find the plugin binary. By
	// default the tests build it with "go build" inside the temporary
	// directory created by TestMain.
	pluginBinEnv = "GCE_REPORT_FAULTY_PLUGIN_BIN"

	requestSchemaPath  = "spec/schema/recovery_plugin_request.v1.schema.json"
	responseSchemaPath = "spec/schema/recovery_plugin_response.v1.schema.json"
	goldenDir          = "spec/plugin/gce_report_faulty/testdata/golden"

	// pluginName is the plugin's file name in its plugin directory.
	pluginName = "gce-report-faulty-plugin"

	// runDeadline bounds one plugin run. It matches the engine's default
	// plugin timeout, the only time limit the plugin has.
	runDeadline = 30 * time.Second

	// termGrace is how long the plugin may take to exit after SIGTERM.
	termGrace = 3 * time.Second

	// Size limits for the description payload and per-check error messages.
	maxErrorMessageBytes = 1024
	maxDescriptionBytes  = 32768
	// maxArgBytes is Linux's MAX_ARG_STRLEN, the limit on one argument.
	maxArgBytes = 128 * 1024

	// truncationSuffix ends a truncated error_message.
	truncationSuffix = "... [truncated]"
	// truncationMarkerName is the name of the entry that replaces the
	// health checks omitted by the total size cap.
	truncationMarkerName = "truncated"

	unspecified = "BEHAVIOR_UNSPECIFIED"

	// messageFormat is response.message for a run that packaged the journey
	// log. Its argument is the tarball's path.
	messageFormat = "The diagnostic log archive is saved on this node's local disk (path: %s). Copy it to persistent storage before the host is repaired or replaced, and share it with Google Support for Root Cause Analysis (RCA)."
)

var (
	// pluginVersionRE matches a semantic version.
	pluginVersionRE = regexp.MustCompile(`^\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)
	// behaviorRE is an enum identifier, which needs no quoting.
	behaviorRE = regexp.MustCompile(`^[A-Z][A-Z_]*$`)
	// markerMessageRE is the error_message of the truncation marker entry.
	markerMessageRE = regexp.MustCompile(`^([1-9]\d*) additional health checks omitted; see journey log$`)
)

// ---------------------------------------------------------------------------
// The command, as a shell and gcloud see it.

// parsedCommand is RecoveryPluginResponse.command split the way a POSIX
// shell splits it, with the --fault-reasons flags decoded the way gcloud
// decodes them.
type parsedCommand struct {
	// Argv is the command's words after shell quote removal.
	Argv []string
	// Instance and Zone are INSTANCE_NAME and the value of --zone.
	Instance, Zone string
	// Behaviors are the behavior values of the --fault-reasons flags, in
	// order. The first one comes from the flag that carries the description.
	Behaviors []string
	// RawDescription is the description JSON as gcloud receives it.
	RawDescription string
	Description    description
}

// description is the report-host-as-faulty description payload.
type description struct {
	Version       *string        `json:"version"`
	PluginVersion *string        `json:"plugin_version"`
	HealthChecks  *[]healthCheck `json:"health_checks"`
	// RecoveryActionsTaken is nil when the key is left out.
	RecoveryActionsTaken *[]actionTaken `json:"recovery_actions_taken"`
	// LogPath is nil when the key is left out.
	LogPath *string `json:"log_path"`
}

type healthCheck struct {
	Name *string `json:"name"`
	// Target is nil when the key is left out, as in the truncation marker.
	Target       json.RawMessage `json:"target"`
	ErrorMessage *string         `json:"error_message"`
}

type actionTaken struct {
	Action    *string `json:"action"`
	Timestamp *string `json:"timestamp"`
}

// plainWordByte reports whether b needs no quoting in a POSIX shell word.
func plainWordByte(b byte) bool {
	switch {
	case 'a' <= b && b <= 'z', 'A' <= b && b <= 'Z', '0' <= b && b <= '9':
		return true
	}
	return strings.IndexByte("-_=.,:/@%+", b) >= 0
}

// shellSplit splits s into words the way a POSIX shell does, for the subset
// of the shell grammar the command may use: plain characters and
// single-quoted strings, separated by spaces. Anything a shell would
// interpret (expansions, operators, double quotes, backslashes outside single
// quotes) is an error, so a command that passes means the same in every
// POSIX shell.
func shellSplit(s string) ([]string, error) {
	var (
		words   []string
		cur     strings.Builder
		inWord  bool
		inQuote bool
	)
	for i := 0; i < len(s); i++ {
		b := s[i]
		switch {
		case inQuote:
			if b == '\'' {
				inQuote = false
			} else {
				cur.WriteByte(b)
			}
		case b == '\'':
			inQuote, inWord = true, true
		case b == ' ':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		case plainWordByte(b):
			cur.WriteByte(b)
			inWord = true
		default:
			return nil, fmt.Errorf("byte %q at offset %d is outside single quotes and a shell may interpret it", b, i)
		}
	}
	if inQuote {
		return nil, errors.New("unterminated single quote")
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words, nil
}

// parseCommand checks the structure of command and decodes it.
func parseCommand(command string) (*parsedCommand, error) {
	argv, err := splitCheckedCommand(command)
	if err != nil {
		return nil, err
	}
	c := &parsedCommand{Argv: argv, Instance: argv[4]}
	var ok bool
	if c.Zone, ok = strings.CutPrefix(argv[5], "--zone="); !ok {
		return nil, fmt.Errorf("word 5 = %q, want --zone=<zone>", argv[5])
	}
	if argv[6] != "--disruption-schedule=IMMEDIATE" {
		return nil, fmt.Errorf("word 6 = %q, want --disruption-schedule=IMMEDIATE", argv[6])
	}

	c.Behaviors, c.RawDescription, err = parseFaultReasons(argv[7:])
	if err != nil {
		return nil, err
	}
	if err := c.parseDescription(); err != nil {
		return nil, fmt.Errorf("description: %v", err)
	}
	return c, nil
}

// splitCheckedCommand verifies printable ASCII, splits command into shell
// words, checks per-argument length, and verifies the fixed gcloud command
// prefix.
func splitCheckedCommand(command string) ([]string, error) {
	// The whole command must be printable ASCII, so it is one line and
	// nothing in it can change how a terminal shows it.
	for i := 0; i < len(command); i++ {
		if b := command[i]; b < 0x20 || b > 0x7e {
			return nil, fmt.Errorf("command contains the byte 0x%02x at offset %d, want printable ASCII only", b, i)
		}
	}
	argv, err := shellSplit(command)
	if err != nil {
		return nil, err
	}
	for i, arg := range argv {
		if len(arg) >= maxArgBytes {
			return nil, fmt.Errorf("argument %d is %d bytes, want fewer than %d (MAX_ARG_STRLEN)", i, len(arg), maxArgBytes)
		}
	}
	fixed := []string{"gcloud", "compute", "instances", "report-host-as-faulty"}
	// The fixed words, INSTANCE_NAME, --zone, --disruption-schedule and at
	// least one --fault-reasons.
	if len(argv) < len(fixed)+4 {
		return nil, fmt.Errorf("command has %d words, want at least %d", len(argv), len(fixed)+4)
	}
	for i, want := range fixed {
		if argv[i] != want {
			return nil, fmt.Errorf("word %d = %q, want %q", i, argv[i], want)
		}
	}
	return argv, nil
}

// parseFaultReasons decodes the --fault-reasons flags (argv[7:]), validating
// the alternate delimiter on the first flag and distinctness of all behaviors.
func parseFaultReasons(args []string) (behaviors []string, rawDescription string, err error) {
	// The first --fault-reasons carries the description. Its value uses
	// gcloud's alternate delimiter: after "^|^", gcloud splits the key=value
	// entries on "|".
	value, ok := strings.CutPrefix(args[0], "--fault-reasons=^|^")
	if !ok {
		return nil, "", fmt.Errorf("word 7 = %.80q, want --fault-reasons=^|^behavior=...|description=...", args[0])
	}
	entries := strings.Split(value, "|")
	if len(entries) != 2 {
		return nil, "", fmt.Errorf("the first --fault-reasons has %d \"|\"-separated entries, want 2 (behavior and description)", len(entries))
	}
	behavior, ok := strings.CutPrefix(entries[0], "behavior=")
	if !ok {
		return nil, "", fmt.Errorf("first entry of the first --fault-reasons = %.80q, want behavior=...", entries[0])
	}
	rawDescription, ok = strings.CutPrefix(entries[1], "description=")
	if !ok {
		return nil, "", fmt.Errorf("second entry of the first --fault-reasons = %.80q, want description=...", entries[1])
	}
	behaviors = []string{behavior}
	for i, arg := range args[1:] {
		b, ok := strings.CutPrefix(arg, "--fault-reasons=behavior=")
		if !ok {
			return nil, "", fmt.Errorf("word %d = %.80q, want --fault-reasons=behavior=<BEHAVIOR>", 8+i, arg)
		}
		behaviors = append(behaviors, b)
	}
	seen := make(map[string]bool)
	for _, b := range behaviors {
		if !behaviorRE.MatchString(b) {
			return nil, "", fmt.Errorf("behavior %q is not an enum identifier", b)
		}
		if seen[b] {
			return nil, "", fmt.Errorf("behavior %q is repeated, want distinct behaviors", b)
		}
		seen[b] = true
	}
	return behaviors, rawDescription, nil
}

// parseDescription decodes RawDescription and checks what holds for every
// description: compact JSON within the total size cap, only the specified
// keys, and every error_message within its cap.
func (c *parsedCommand) parseDescription() error {
	raw := []byte(c.RawDescription)
	if len(raw) > maxDescriptionBytes {
		return fmt.Errorf("%d bytes, want at most %d", len(raw), maxDescriptionBytes)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return fmt.Errorf("not valid JSON: %v", err)
	}
	if compact.String() != c.RawDescription {
		return errors.New("not compact JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c.Description); err != nil {
		return err
	}
	return validateDescriptionFields(&c.Description)
}

func validateDescriptionFields(d *description) error {
	if d.Version == nil || d.PluginVersion == nil || d.HealthChecks == nil {
		return errors.New("version, plugin_version and health_checks are required")
	}
	if d.RecoveryActionsTaken != nil && len(*d.RecoveryActionsTaken) == 0 {
		return errors.New("recovery_actions_taken is empty, want the key left out")
	}
	if d.LogPath != nil && *d.LogPath == "" {
		return errors.New("log_path is empty, want the key left out")
	}
	if err := validateDescriptionHealthChecks(*d.HealthChecks); err != nil {
		return err
	}
	return validateDescriptionActions(d.RecoveryActionsTaken)
}

func validateDescriptionHealthChecks(checks []healthCheck) error {
	for i, hc := range checks {
		if hc.Name == nil || hc.ErrorMessage == nil {
			return fmt.Errorf("health_checks[%d]: name and error_message are required", i)
		}
		if n := len(*hc.ErrorMessage); n > maxErrorMessageBytes {
			return fmt.Errorf("health_checks[%d].error_message is %d bytes, want at most %d", i, n, maxErrorMessageBytes)
		}
		if !utf8.ValidString(*hc.ErrorMessage) || strings.ContainsRune(*hc.ErrorMessage, utf8.RuneError) {
			return fmt.Errorf("health_checks[%d].error_message is not valid UTF-8", i)
		}
	}
	return nil
}

func validateDescriptionActions(actions *[]actionTaken) error {
	if actions == nil {
		return nil
	}
	for i, a := range *actions {
		if a.Action == nil || a.Timestamp == nil {
			return fmt.Errorf("recovery_actions_taken[%d]: action and timestamp are required", i)
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Results.

// result is the outcome of one plugin run. After runPlugin, exactly one of
// cmd and reason is set.
type result struct {
	stdout []byte
	stderr []byte
	// exitCode is -1 when the plugin died from a signal.
	exitCode int
	// signal is the signal that killed the plugin, or 0.
	signal  syscall.Signal
	elapsed time.Duration
	// command and cmd are the response's command, raw and parsed.
	command string
	cmd     *parsedCommand
	// message is the response's message, or nil when the key is left out.
	message *string
	// reason is the error envelope's reason.
	reason string
}

func (r *result) String() string {
	return fmt.Sprintf("exit=%d signal=%d elapsed=%v\nstdout: %.4000s\nstderr: %.4000s", r.exitCode, r.signal, r.elapsed, r.stdout, r.stderr)
}

// decodeEnvelope decodes stdout as one envelope. It returns the command and
// the message of a response envelope, or the reason of an error envelope.
// message is nil when the response has no message key.
func decodeEnvelope(stdout []byte, schema *jsonschema.Schema) (command string, message *string, reason string, isError bool, err error) {
	doc := bytes.TrimSpace(stdout)
	if len(doc) == 0 || doc[0] != '{' || !json.Valid(doc) {
		return "", nil, "", false, errors.New("stdout is not exactly one JSON object")
	}
	var v any
	if err := json.Unmarshal(doc, &v); err != nil {
		return "", nil, "", false, fmt.Errorf("decode stdout: %v", err)
	}
	if err := schema.Validate(v); err != nil {
		return "", nil, "", false, fmt.Errorf("stdout violates the response envelope schema: %v", err)
	}
	var env struct {
		SchemaVersion string `json:"schema_version"`
		Response      *struct {
			Command string `json:"command"`
			// Message is the optional text of the response schema; nil
			// when the key is left out.
			Message *string `json:"message"`
		} `json:"response"`
		Error *struct {
			Reason string `json:"reason"`
		} `json:"error"`
	}
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&env); err != nil {
		return "", nil, "", false, fmt.Errorf("decode envelope: %v", err)
	}
	switch {
	case env.Response != nil && env.Error != nil:
		return "", nil, "", false, errors.New("envelope has both a response and an error")
	case env.Response != nil:
		return env.Response.Command, env.Response.Message, "", false, nil
	default:
		return "", nil, env.Error.Reason, true, nil
	}
}

// checkMessage checks a response's message against its command: the message
// is present if and only if the description has a log_path, and when present
// it equals messageFormat with that path, byte for byte.
func checkMessage(c *parsedCommand, message *string) error {
	logPath := c.Description.LogPath
	switch {
	case logPath == nil && message != nil:
		return fmt.Errorf("message = %q, want the key left out when the description has no log_path", *message)
	case logPath != nil && message == nil:
		return fmt.Errorf("message is left out, want it to name the tarball %q", *logPath)
	case logPath != nil:
		if want := fmt.Sprintf(messageFormat, *logPath); *message != want {
			return fmt.Errorf("message = %q, want %q", *message, want)
		}
	}
	return nil
}

// decodeOutput checks r against the output contract and fills in cmd and
// message, or reason.
func (r *result) decodeOutput(schema *jsonschema.Schema) error {
	command, message, reason, isError, err := decodeEnvelope(r.stdout, schema)
	if err != nil {
		return err
	}
	switch {
	case r.exitCode == 0 && !isError:
		r.command = command
		if r.cmd, err = parseCommand(command); err != nil {
			return fmt.Errorf("command: %v", err)
		}
		r.message = message
		if err := checkMessage(r.cmd, message); err != nil {
			return fmt.Errorf("message: %v", err)
		}
	case r.exitCode == 1 && isError:
		r.reason = reason
	case isError:
		return fmt.Errorf("error envelope with exit code %d (signal %d), want exit code 1", r.exitCode, r.signal)
	default:
		return fmt.Errorf("response envelope with exit code %d (signal %d), want exit code 0", r.exitCode, r.signal)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Module-relative files, the plugin binary and schemas.

var builtPlugin struct {
	once sync.Once
	path string
	err  error
}

// repoFile resolves rel relative to the gpu-health-recovery module root.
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
		dst := filepath.Join(pluginCopy.dir, "built-gce-report-faulty-plugin")
		if out, err := exec.Command("go", "build", "-o", dst, "../cmd/gce_report_faulty").CombinedOutput(); err != nil {
			builtPlugin.err = fmt.Errorf("go build gce-report-faulty-plugin: %v\n%s", err, out)
			return
		}
		builtPlugin.path = dst
	})
	if builtPlugin.err != nil {
		t.Fatalf("%v", builtPlugin.err)
	}
	return builtPlugin.path
}

var responseSchema, requestSchema compiledSchema

type compiledSchema struct {
	once   sync.Once
	schema *jsonschema.Schema
	err    error
}

// loadResponseSchema compiles the recovery-plugin-response/v1 schema, the
// engine-to-plugin contract shared by every recovery plugin, with a 2020-12
// validator.
func loadResponseSchema(t testing.TB) *jsonschema.Schema {
	t.Helper()
	return responseSchema.load(t, responseSchemaPath)
}

// loadRequestSchema compiles the recovery-plugin-request/v1 schema.
func loadRequestSchema(t testing.TB) *jsonschema.Schema {
	t.Helper()
	return requestSchema.load(t, requestSchemaPath)
}

func (s *compiledSchema) load(t testing.TB, rel string) *jsonschema.Schema {
	t.Helper()
	s.once.Do(func() {
		data, err := os.ReadFile(repoFile(t, rel))
		if err != nil {
			s.err = err
			return
		}
		c := jsonschema.NewCompiler()
		c.Draft = jsonschema.Draft2020
		url := "file:///schemas/" + filepath.Base(rel)
		if err := c.AddResource(url, bytes.NewReader(data)); err != nil {
			s.err = err
			return
		}
		s.schema, s.err = c.Compile(url)
	})
	if s.err != nil {
		t.Fatalf("load the schema %s: %v", rel, s.err)
	}
	return s.schema
}

// ---------------------------------------------------------------------------
// Staging the plugin.

// pluginCopy is a copy of the plugin binary as a regular file. Every staged
// plugin directory holds a hard link to it, so staging costs no copy per
// run. TestMain creates and removes dir.
var pluginCopy struct {
	dir  string
	once sync.Once
	path string
	err  error
}

// TestMain gives the tests the directory that holds pluginCopy.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "gce-report-faulty-plugin-e2e")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create a directory for the plugin copy: %v\n", err)
		os.Exit(1)
	}
	pluginCopy.dir = dir
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// stagePlugin makes a new plugin directory that holds only the plugin
// binary, the way an install lays it out, and returns the binary's path.
func stagePlugin(t *testing.T) string {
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
	bin := filepath.Join(t.TempDir(), pluginName)
	if err := os.Link(pluginCopy.path, bin); err != nil {
		t.Fatalf("link the plugin binary: %v", err)
	}
	return bin
}

// ---------------------------------------------------------------------------
// Running the plugin.

// invocation is one run of the plugin.
type invocation struct {
	// args are the CLI arguments. The Recovery engine passes none.
	args []string
	// stdin is written to the plugin's stdin, which is then closed.
	stdin string
	// env holds KEY=VALUE entries added to a minimal environment (PATH, HOME
	// and TMPDIR). The test's own environment is never inherited.
	env []string
	// exactEnv makes env the whole environment.
	exactEnv bool
	// dir is the working directory. Empty means a new temporary directory.
	dir string
	// bin runs this executable in place of a newly staged plugin binary.
	bin string
	// holdStdin leaves the write end of stdin open after writing stdin, so
	// the plugin never sees EOF.
	holdStdin bool
	// closedStdout gives the plugin a stdout pipe whose read end is already
	// closed.
	closedStdout bool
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

// startPlugin starts the plugin in its own process group, as the engine
// does. The process is killed when the test ends.
func startPlugin(t *testing.T, inv invocation) *process {
	t.Helper()
	bin := inv.bin
	if bin == "" {
		bin = stagePlugin(t)
	}
	dir := inv.dir
	if dir == "" {
		dir = t.TempDir()
	}

	p := &process{t: t, exited: make(chan struct{})}
	p.cmd = exec.Command(bin, inv.args...)
	p.cmd.Dir = dir
	if inv.exactEnv {
		p.cmd.Env = append([]string{}, inv.env...)
	} else {
		scratch := t.TempDir()
		p.cmd.Env = append([]string{"PATH=/usr/bin:/bin", "HOME=" + scratch, "TMPDIR=" + scratch}, inv.env...)
	}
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
	t.Cleanup(func() {
		// Once the plugin has exited and been reaped, its PID can be reused,
		// so only signal the process group while the plugin is running.
		select {
		case <-p.exited:
		default:
			p.signal(syscall.SIGKILL)
			<-p.exited
		}
		closeStdin()
	})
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

// wait waits for the plugin to exit and returns its raw result. It fails the
// test if the plugin is still running after timeout.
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
	return r
}

// runPlugin runs the plugin to completion and checks the output contract:
// stdout is exactly one envelope, either a response with exit code 0, whose
// command has the specified structure and whose message matches the command,
// or an error with exit code 1.
func runPlugin(t *testing.T, inv invocation) *result {
	t.Helper()
	r := startPlugin(t, inv).wait(runDeadline)
	if err := r.decodeOutput(loadResponseSchema(t)); err != nil {
		t.Fatalf("output contract: %v\n%s", err, r)
	}
	return r
}

// run runs the plugin with req in a request envelope on stdin.
func run(t *testing.T, req obj) *result {
	t.Helper()
	return runPlugin(t, invocation{stdin: envelope(t, req)})
}

// ---------------------------------------------------------------------------
// The journey log directory and its tarball.

// journeyLog is a journey log directory laid out the way the engine writes
// it: <log-dir>/journey_logs/<journey_id>.
type journeyLog struct {
	// dir is the journey log directory, the request's journey_log_dir.
	dir string
	// parent is the directory that holds dir, where the tarball goes.
	parent string
	// tarball is where the plugin must write the tarball.
	tarball string
	// before describes the tree under parent when the fixture was made.
	before map[string]string
}

// newJourneyLog makes a journey log directory that holds files. Each entry
// of files maps a path under the directory to its content; a path that ends
// in "/" is an empty subdirectory.
func newJourneyLog(t *testing.T, files map[string]string) *journeyLog {
	t.Helper()
	parent := filepath.Join(t.TempDir(), "journey_logs")
	dir := filepath.Join(parent, journeyID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	for name, content := range files {
		path := filepath.Join(dir, name)
		if strings.HasSuffix(name, "/") {
			if err := os.MkdirAll(path, 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", path, err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	return &journeyLog{dir: dir, parent: parent, tarball: dir + ".tar.gz", before: snapshotTree(t, parent)}
}

// defaultJourneyLogFiles is what a journey log directory holds in tests that
// don't care about its content: the engine's history_journey.json and one
// more diagnostic file in a subdirectory.
var defaultJourneyLogFiles = map[string]string{
	"history_journey.json":      `{"journey_id":"` + journeyID + `","detection":{"runs":[]},"diagnostic":{"runs":[]},"recovery":{"runs":[]},"validation":{"runs":[]}}` + "\n",
	"plugins/dsx-hv-plugin.log": "health-validation: 70 checks, 2 failed\n",
}

// defaultJourneyLog is newJourneyLog with defaultJourneyLogFiles.
func defaultJourneyLog(t *testing.T) *journeyLog {
	t.Helper()
	return newJourneyLog(t, defaultJourneyLogFiles)
}

// wantUntouched checks that nothing under the journey log's parent directory
// was created, removed or modified: no tarball and no temporary file.
func (j *journeyLog) wantUntouched(t *testing.T) {
	t.Helper()
	if diff := cmpSnapshots(j.before, snapshotTree(t, j.parent)); diff != "" {
		t.Errorf("plugin changed files under %s (-before +after):\n%s", j.parent, diff)
	}
}

// wantNothingLeft is wantUntouched for a run that got as far as writing:
// the plugin may have created and removed a temporary file, which changes
// the parent directory's modification time and nothing else.
func (j *journeyLog) wantNothingLeft(t *testing.T) {
	t.Helper()
	before, after := make(map[string]string), snapshotTree(t, j.parent)
	for path, desc := range j.before {
		before[path] = desc
	}
	delete(before, j.parent)
	delete(after, j.parent)
	if diff := cmpSnapshots(before, after); diff != "" {
		t.Errorf("plugin changed files under %s (-before +after):\n%s", j.parent, diff)
	}
}

// wantPackaged checks the journey log packaging: the parent directory holds
// the journey log directory and its tarball and nothing else, the directory
// itself is unchanged, and the tarball holds exactly the directory's
// content.
func (j *journeyLog) wantPackaged(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir(j.parent)
	if err != nil {
		t.Fatalf("read %s: %v", j.parent, err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	want := []string{filepath.Base(j.dir), filepath.Base(j.tarball)}
	sort.Strings(want)
	if diff := cmp.Diff(want, names); diff != "" {
		t.Errorf("entries of %s mismatch (-want +got):\n%s", j.parent, diff)
	}
	after := snapshotTree(t, j.parent)
	for path, desc := range j.before {
		// Writing the tarball changes the parent's modification time.
		if path == j.parent {
			continue
		}
		if after[path] != desc {
			t.Errorf("plugin changed %s: before %s, after %s", path, desc, after[path])
		}
	}
	for path := range after {
		if _, ok := j.before[path]; !ok && path != j.tarball && path != j.parent {
			t.Errorf("plugin created %s", path)
		}
	}
	j.wantTarballMatchesDir(t)
}

// wantTarballMatchesDir checks that the tarball is a gzip-compressed tar
// archive that holds every regular file under the journey log directory,
// byte for byte, and nothing else. Entries of the directory that are neither
// regular files nor directories are not archived.
func (j *journeyLog) wantTarballMatchesDir(t *testing.T) {
	t.Helper()
	gotFiles, gotDirs := readTarball(t, j.tarball, filepath.Base(j.dir))
	wantFiles := make(map[string]string)
	var wantDirs []string
	err := filepath.WalkDir(j.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(j.dir, path)
		if err != nil {
			return err
		}
		switch {
		case rel == ".":
		case d.IsDir():
			wantDirs = append(wantDirs, rel)
		case !d.Type().IsRegular():
			// Skipped by the plugin.
		default:
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			wantFiles[rel] = fmt.Sprintf("%d bytes, sha256 %x", len(data), sha256.Sum256(data))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", j.dir, err)
	}
	if diff := cmp.Diff(wantFiles, gotFiles); diff != "" {
		t.Errorf("files in %s differ from the files under %s (-want +got):\n%s", j.tarball, j.dir, diff)
	}
	for _, dir := range wantDirs {
		if !gotDirs[dir] {
			t.Errorf("%s has no entry for the subdirectory %s", j.tarball, dir)
		}
	}
}

type tarMember struct {
	name  string
	isDir bool
	desc  string
}

// readTarball reads the gzip-compressed tar archive at path. It returns a
// description of every regular file, keyed by its name relative to the
// archived directory, and the set of directories the archive holds, either
// as entries of their own or as the parent of an entry.
//
// Member names start with the archived directory's own name
// ("<journey_id>/history_journey.json"), so unpacking the tarball creates one
// directory. Any member outside that directory, and any member that is not a
// regular file or a directory, fails the test.
func readTarball(t *testing.T, path, dirName string) (files map[string]string, dirs map[string]bool) {
	t.Helper()
	members := readTarMembers(t, path)
	return indexTarMembers(t, path, dirName, members)
}

func readTarMembers(t *testing.T, path string) []tarMember {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open the journey log tarball: %v", err)
	}
	defer func() { _ = f.Close() }()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("%s is not gzip: %v", path, err)
	}
	var members []tarMember
	tr := tar.NewReader(zr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("%s is not a tar archive: %v", path, err)
		}
		members = append(members, readTarMember(t, path, tr, hdr))
	}
	// Drain the gzip stream, so a truncated or corrupt archive is an error.
	if _, err := io.Copy(io.Discard, zr); err != nil {
		t.Fatalf("%s: gzip stream: %v", path, err)
	}
	return members
}

func readTarMember(t *testing.T, path string, tr *tar.Reader, hdr *tar.Header) tarMember {
	t.Helper()
	name := filepath.Clean(hdr.Name)
	if filepath.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
		t.Fatalf("%s: member %q is not relative to the archived directory", path, hdr.Name)
	}
	switch hdr.Typeflag {
	case tar.TypeDir:
		return tarMember{name: name, isDir: true}
	case tar.TypeReg:
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("%s: read member %q: %v", path, hdr.Name, err)
		}
		return tarMember{name: name, desc: fmt.Sprintf("%d bytes, sha256 %x", len(data), sha256.Sum256(data))}
	default:
		t.Fatalf("%s: member %q has type %q, want a regular file or a directory", path, hdr.Name, hdr.Typeflag)
		return tarMember{}
	}
}

func indexTarMembers(t *testing.T, path, dirName string, members []tarMember) (files map[string]string, dirs map[string]bool) {
	t.Helper()
	files, dirs = make(map[string]string), make(map[string]bool)
	for _, m := range members {
		if m.name != dirName && !strings.HasPrefix(m.name, dirName+"/") {
			t.Errorf("%s: member %q is not under the top-level directory %q", path, m.name, dirName)
			continue
		}
		name := strings.TrimPrefix(strings.TrimPrefix(m.name, dirName), "/")
		if name == "" {
			continue
		}
		if m.isDir {
			dirs[name] = true
		} else {
			if _, dup := files[name]; dup {
				t.Errorf("%s: member %q appears more than once", path, name)
			}
			files[name] = m.desc
		}
		for dir := filepath.Dir(name); dir != "."; dir = filepath.Dir(dir) {
			dirs[dir] = true
		}
	}
	return files, dirs
}

// snapshotTree describes every file under root: its type, permissions, size
// and, for regular files, a content hash. A directory's modification time is
// included, because creating and then deleting a file in it changes it.
func snapshotTree(t *testing.T, root string) map[string]string {
	t.Helper()
	snap := make(map[string]string)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		desc := fmt.Sprintf("%v size=%d", info.Mode(), info.Size())
		switch {
		case info.Mode().IsRegular():
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			desc += fmt.Sprintf(" sha256=%x", sha256.Sum256(data))
		case info.IsDir():
			desc = fmt.Sprintf("%v mtime=%d", info.Mode(), info.ModTime().UnixNano())
		}
		snap[path] = desc
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", root, err)
	}
	return snap
}

// cmpSnapshots returns the difference between two snapshotTree results, or
// "" if they are equal.
func cmpSnapshots(before, after map[string]string) string {
	return cmp.Diff(before, after)
}

// ---------------------------------------------------------------------------
// Assertions.

// wantCommand checks that r is a response and returns its parsed command.
func wantCommand(t *testing.T, r *result) *parsedCommand {
	t.Helper()
	if r.cmd == nil {
		t.Fatalf("got an error envelope, want a response\n%s", r)
	}
	return r.cmd
}

// wantError checks that r is an error envelope and returns its reason.
func wantError(t *testing.T, r *result) string {
	t.Helper()
	if r.cmd != nil {
		t.Fatalf("got a response, want an error envelope\n%s", r)
	}
	return r.reason
}

// wantReason checks that r is an error envelope with exactly the reason
// want.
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
		t.Errorf("reason = %q, want prefix %q", got, prefix)
	}
}

// wantReasonContains checks that r is an error envelope whose reason
// contains every substring in subs.
func wantReasonContains(t *testing.T, r *result, subs ...string) {
	t.Helper()
	got := wantError(t, r)
	for _, sub := range subs {
		if !strings.Contains(got, sub) {
			t.Errorf("reason = %q, want it to contain %q", got, sub)
		}
	}
}

// wantStderrContains checks that stderr contains every substring in subs.
func wantStderrContains(t *testing.T, r *result, subs ...string) {
	t.Helper()
	for _, sub := range subs {
		if !bytes.Contains(r.stderr, []byte(sub)) {
			t.Errorf("stderr doesn't contain %q\nstderr: %.4000s", sub, r.stderr)
		}
	}
}

// wantSameStdout checks that got wrote the same bytes to stdout as want.
func wantSameStdout(t *testing.T, got, want *result) {
	t.Helper()
	if !bytes.Equal(got.stdout, want.stdout) {
		t.Errorf("stdout differs from the baseline run\ngot:  %s\nwant: %s", got.stdout, want.stdout)
	}
}

// wantBehaviors checks the behavior values of the command's --fault-reasons
// flags, in order.
func wantBehaviors(t *testing.T, r *result, want ...string) {
	t.Helper()
	if diff := cmp.Diff(want, wantCommand(t, r).Behaviors); diff != "" {
		t.Errorf("--fault-reasons behaviors mismatch (-want +got):\n%s", diff)
	}
}

// Check is one expected health_checks[] entry. Target is JSON. It is copied
// verbatim from the request, so it is compared token by token: the same
// keys in the same order, the same number literals and the same string
// values. Only spacing and the escapes inside strings may differ.
type Check struct {
	Name, Target, ErrorMessage string
}

// checksOf returns the description's health_checks as Checks, with each
// target as its JSON tokens.
func checksOf(t *testing.T, c *parsedCommand) []Check {
	t.Helper()
	checks := []Check{}
	for i, hc := range *c.Description.HealthChecks {
		check := Check{Name: *hc.Name, ErrorMessage: *hc.ErrorMessage}
		if hc.Target != nil {
			check.Target = jsonTokens(t, string(hc.Target))
		} else if *hc.Name != truncationMarkerName {
			t.Errorf("health_checks[%d] (%q) has no target", i, *hc.Name)
		}
		checks = append(checks, check)
	}
	return checks
}

// wantChecks checks the description's health_checks, in order.
func wantChecks(t *testing.T, r *result, want ...Check) {
	t.Helper()
	for i := range want {
		want[i].Target = jsonTokens(t, want[i].Target)
	}
	if diff := cmp.Diff(want, checksOf(t, wantCommand(t, r))); diff != "" {
		t.Errorf("health_checks mismatch (-want +got):\n%s", diff)
	}
}

// jsonTokens returns the tokens of the JSON value doc, one per line: object
// keys in document order, number literals as written and strings decoded.
// Two documents with the same tokens differ only in spacing and in how
// their strings are escaped. An empty doc has no tokens.
func jsonTokens(t *testing.T, doc string) string {
	t.Helper()
	if doc == "" {
		return ""
	}
	var b strings.Builder
	dec := json.NewDecoder(strings.NewReader(doc))
	dec.UseNumber()
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("decode %s: %v", doc, err)
		}
		switch v := tok.(type) {
		case json.Delim:
			fmt.Fprintf(&b, "%c\n", rune(v))
		case json.Number:
			fmt.Fprintf(&b, "number %s\n", v)
		case string:
			fmt.Fprintf(&b, "string %q\n", v)
		default:
			fmt.Fprintf(&b, "%v\n", v)
		}
	}
	return b.String()
}

// normalizeJSON returns doc as compact JSON with sorted object keys.
func normalizeJSON(t *testing.T, doc string) string {
	t.Helper()
	var v any
	dec := json.NewDecoder(strings.NewReader(doc))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("decode %s: %v", doc, err)
	}
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("encode %s: %v", doc, err)
	}
	return string(out)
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

// skipIfRoot skips a test that relies on file permissions, which root
// bypasses.
func skipIfRoot(t *testing.T) {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("file permissions don't restrict root")
	}
}
