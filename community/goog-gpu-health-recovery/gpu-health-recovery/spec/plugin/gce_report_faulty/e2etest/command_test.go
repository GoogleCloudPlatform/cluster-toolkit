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

// Tests for command format, quoting and escaping.
//
// The harness parses every command the way a POSIX shell and gcloud do, so a
// quoting mistake fails any test that hits it. The tests here aim hostile
// strings at the quoting and run the command in a real shell.

package e2etest

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// hostileStrings are values that break a command built with careless
// quoting. Each one must come back out of the description unchanged.
var hostileStrings = []struct {
	name  string
	value string
}{
	{name: "single_quote", value: "GPU 'fell off' the bus"},
	{name: "only_single_quotes", value: "'''"},
	{name: "quote_break_out", value: "'; touch pwned; echo '"},
	{name: "pipe", value: "a | b || c"},
	{name: "only_pipes", value: "|||"},
	{name: "gcloud_delimiter", value: "^|^behavior=PERFORMANCE|description={}"},
	{name: "extra_entry", value: "x|behavior=SILENT_DATA_CORRUPTION"},
	{name: "comma_and_equals", value: "a=b,c=d,behavior=PERFORMANCE"},
	{name: "double_quote", value: `say "hello"`},
	{name: "backslash", value: `C:\path\n \u0027 \\`},
	{name: "command_substitution", value: "$(touch pwned) `touch pwned` ${HOME}"},
	{name: "shell_operators", value: "a; touch pwned & b && c > pwned < /dev/null"},
	{name: "glob_and_tilde", value: "* ? [a-z] ~ ~root {a,b}"},
	{name: "history_and_comment", value: "!! !$ # not a comment"},
	{name: "newline", value: "line 1\nline 2\r\nline 3"},
	{name: "tab_and_controls", value: "a\tb\x00c\x1b[31mred\x7f"},
	{name: "leading_dash", value: "--project=other -rf"},
	{name: "html", value: "<script>alert(1)</script> &amp; >"},
	{name: "unicode", value: "température élevée 🔥 名前 \u2028 \u2029 \ufeff"},
	{name: "json_like", value: `{"name":"x","target":{"node":{}}},{"name":"y"}`},
	{name: "escape_sequences_as_text", value: `\u007c \u0027 \n \"`},
}

// TestHostileStringsRoundTrip checks that whatever a health check message
// holds, the command is one line that a shell and gcloud parse into the same
// structure, and the message comes back out of the description unchanged.
// The same holds for the other request strings that reach the description:
// check_id, the GPU's uuid and bus_id, and an action's name and timestamp.
func TestHostileStringsRoundTrip(t *testing.T) {
	t.Parallel()
	for _, tc := range hostileStrings {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := requestWithoutLog()
			journey := journeyOf(req)
			gpu := map[string]any{"gpu": map[string]any{"uuid": tc.value, "bus_id": tc.value, "index": 1}}
			journey[fieldFailures] = arr{
				obj{"check_id": "in_message", "entity": obj{"node": obj{}}, "messages": arr{tc.value, tc.value}},
				obj{"check_id": tc.value, "entity": gpu},
			}
			journey[fieldActionsTaken] = arr{obj{"action": tc.value, "timestamp": tc.value}}

			r := run(t, req)

			wantChecks(t, r,
				Check{Name: "in_message", Target: nodeTarget, ErrorMessage: tc.value + "; " + tc.value},
				Check{Name: tc.value, Target: envelopeFields(t, gpu)},
			)
			if diff := cmp.Diff([]Action{{Action: tc.value, Timestamp: tc.value}}, actionsOf(r.cmd)); diff != "" {
				t.Errorf("recovery_actions_taken mismatch (-want +got):\n%s", diff)
			}
			wantBehaviors(t, r, canonicalBehaviors...)
		})
	}
}

// TestSeparatorAndQuoteEscaped checks that inside JSON strings the plugin
// writes "|" as \u007c and "'" as \u0027, so neither gcloud's separator nor
// the shell's closing quote can appear in the payload.
func TestSeparatorAndQuoteEscaped(t *testing.T) {
	t.Parallel()
	req := requestWithoutLog()
	journeyOf(req)[fieldFailures] = arr{failure("some_check", nodeTarget, "it's a | pipe")}

	r := run(t, req)

	c := wantCommand(t, r)
	wantChecks(t, r, Check{Name: "some_check", Target: nodeTarget, ErrorMessage: "it's a | pipe"})
	if strings.ContainsAny(c.RawDescription, "|'") {
		t.Errorf("description holds a raw \"|\" or \"'\": %s", c.RawDescription)
	}
	// JSON allows either case for the hex digits.
	if want := `it\u0027s a \u007c pipe`; !strings.Contains(strings.ToLower(c.RawDescription), want) {
		t.Errorf("description doesn't hold %s: %s", want, c.RawDescription)
	}
	// The whole flag is one single-quoted word.
	if want := "--fault-reasons='^|^behavior="; !strings.Contains(r.command, want) {
		t.Errorf("command doesn't hold %s: %s", want, r.command)
	}
}

// TestNonASCIIEscaped checks that inside JSON strings, every character
// outside U+0020 to U+007E is written as \uXXXX, with a surrogate pair above
// U+FFFF, so the command is printable ASCII. The harness rejects any other
// byte in every command; this checks the form of the escapes and that the
// text comes back unchanged.
func TestNonASCIIEscaped(t *testing.T) {
	t.Parallel()
	// e-acute, DEL, a C1 control, a bidirectional override, a line
	// separator, a CJK character and an emoji.
	const (
		eAcute  = "\u00e9"
		message = "r\u00e9sum\u00e9 \x7f \u0085 \u202e \u2028 \u540d \U0001F525"
	)
	gpu := "{\"gpu\":{\"uuid\":\"GPU-" + eAcute + "\",\"note\":\"\u540d\"}}"
	log := newJourneyLog(t, map[string]string{"history_journey.json": "{}"})
	req := canonicalRequest(log.dir)
	journeyOf(req)[fieldFailures] = arr{failure("ch"+eAcute+"ck", gpu, message)}
	journeyOf(req)[fieldActionsTaken] = arr{obj{"action": "d" + eAcute + "marrer", "timestamp": "2026-10-22T01:15:12Z"}}

	r := run(t, req)

	wantChecks(t, r, Check{Name: "ch" + eAcute + "ck", Target: gpu, ErrorMessage: message})
	if diff := cmp.Diff([]Action{{Action: "d" + eAcute + "marrer", Timestamp: "2026-10-22T01:15:12Z"}}, actionsOf(r.cmd)); diff != "" {
		t.Errorf("recovery_actions_taken mismatch (-want +got):\n%s", diff)
	}
	// JSON allows either case for the hex digits.
	lower := strings.ToLower(r.cmd.RawDescription)
	for _, want := range []string{
		`"name":"ch\u00e9ck"`,
		`"uuid":"gpu-\u00e9"`,
		`"note":"\u540d"`,
		`"error_message":"r\u00e9sum\u00e9 \u007f \u0085 \u202e \u2028 \u540d \ud83d\udd25"`,
		`"action":"d\u00e9marrer"`,
	} {
		if !strings.Contains(lower, want) {
			t.Errorf("description doesn't hold %s: %s", want, r.cmd.RawDescription)
		}
	}
}

// fakeGcloud defines gcloud as a shell function that writes each of its
// arguments, followed by a NUL byte, to the file named by $FAKE_GCLOUD_ARGV.
// It is a function and not a script on PATH, because a test that writes an
// executable and then runs it can fail with ETXTBSY when a parallel test
// forks at the wrong moment (golang.org/issue/22315).
const fakeGcloud = `gcloud() {
  for arg in "$@"; do
    printf '%s\0' "$arg"
  done >> "$FAKE_GCLOUD_ARGV"
  printf 'end\0' >> "$FAKE_GCLOUD_ARGV"
}
`

// runInShell runs command the way a customer does, in a POSIX shell, with
// the fake gcloud in place of the real one. It returns gcloud's argv,
// without argv[0], and the directory the shell ran in.
func runInShell(t *testing.T, command string) (argv []string, dir string) {
	t.Helper()
	dir = t.TempDir()
	argvFile := filepath.Join(t.TempDir(), "argv")
	cmd := exec.Command("/bin/sh", "-c", fakeGcloud+command)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + dir, "FAKE_GCLOUD_ARGV=" + argvFile}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("/bin/sh -c failed: %v\noutput: %s\ncommand: %s", err, out, command)
	} else if len(out) != 0 {
		t.Errorf("the shell wrote output, want none: %s\ncommand: %s", out, command)
	}
	data, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatalf("gcloud was not run: %v\ncommand: %s", err, command)
	}
	// Each call of gcloud ends its arguments with "end".
	for _, arg := range bytes.Split(bytes.TrimSuffix(data, []byte{0}), []byte{0}) {
		argv = append(argv, string(arg))
	}
	if n := len(argv); n == 0 || argv[n-1] != "end" || bytes.Count(data, []byte("\x00end\x00")) != 1 {
		t.Fatalf("gcloud was not run exactly once\ncommand: %s", command)
	}
	return argv[:len(argv)-1], dir
}

// TestCommandRunsInShell checks that when run in a real POSIX shell, the
// command starts gcloud exactly once, with exactly the arguments the harness
// parsed, and has no other effect, whatever the request strings hold.
func TestCommandRunsInShell(t *testing.T) {
	t.Parallel()
	log := defaultJourneyLog(t)
	req := canonicalRequest(log.dir)
	journey := journeyOf(req)
	var failures arr
	for _, tc := range hostileStrings {
		failures = append(failures, failure("check_"+tc.name, gpu3333, tc.value, "second message"))
	}
	journey[fieldFailures] = failures
	journey[fieldActionsTaken] = arr{obj{"action": "'; touch pwned; '", "timestamp": "$(touch pwned)"}}
	setCategories(req, "PERFORMANCE", "'; touch pwned; '", "SILENT_DATA_CORRUPTION")

	r := run(t, req)
	c := wantCommand(t, r)
	argv, dir := runInShell(t, r.command)

	if diff := cmp.Diff(c.Argv[1:], argv); diff != "" {
		t.Errorf("gcloud's arguments differ from the parsed command (-parsed +shell):\n%s", diff)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("the command created files in its working directory: %v (err %v)", entries, err)
	}
	wantBehaviors(t, r, "PERFORMANCE", unspecified, "SILENT_DATA_CORRUPTION")
}

// TestCanonicalCommandRunsInShell runs the command for the canonical request
// in a real POSIX shell, with the expected arguments spelled out.
func TestCanonicalCommandRunsInShell(t *testing.T) {
	t.Parallel()

	r := run(t, requestWithoutLog())
	c := wantCommand(t, r)
	argv, _ := runInShell(t, r.command)

	want := []string{
		"compute", "instances", "report-host-as-faulty", instanceName,
		"--zone=" + zoneName,
		"--disruption-schedule=IMMEDIATE",
		"--fault-reasons=^|^behavior=UNRECOVERABLE_GPU_ERROR|description=" + c.RawDescription,
		"--fault-reasons=behavior=PERFORMANCE",
	}
	if diff := cmp.Diff(want, argv); diff != "" {
		t.Errorf("gcloud's arguments mismatch (-want +got):\n%s", diff)
	}
}
