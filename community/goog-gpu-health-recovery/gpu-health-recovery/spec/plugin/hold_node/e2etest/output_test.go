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

// Invocation, output contract, and cross-cutting invariant tests.
//
// Per-run output invariants are checked by the harness rather than a dedicated
// test here: runPlugin checks stdout purity and schema compliance, the pairing
// of exit code and envelope, and the fixed command and message; wait checks
// for panics.

package e2etest

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

// TestCanonicalRequest checks that the canonical envelope gets a response
// envelope. runPlugin checks that its command and message are the fixed ones
// and that the plugin exits with code 0.
func TestCanonicalRequest(t *testing.T) {
	t.Parallel()

	r := runPlugin(t, run(reqCanonical))

	wantResponse(t, r)
}

// TestArgumentsIgnored checks that the binary takes no arguments and ignores
// any passed arguments, logging a note on stderr. A valid request gets the
// same stdout as without arguments, and an invalid request gets its request
// error.
func TestArgumentsIgnored(t *testing.T) {
	t.Parallel()
	baseline := runPlugin(t, run(reqCanonical))
	wantResponse(t, baseline)
	invalid := editRequest(func(r *request) { r.action = `"reboot-os"` })

	tests := []struct {
		name string
		args []string
	}{
		{name: "execute", args: []string{"execute"}},
		{name: "check", args: []string{"check"}},
		{name: "help_flag", args: []string{"--help"}},
		{name: "short_flag", args: []string{"-h"}},
		{name: "version_flag", args: []string{"--version"}},
		{name: "unknown_flag", args: []string{"--force"}},
		{name: "empty_argument", args: []string{""}},
		{name: "double_dash", args: []string{"--"}},
		{name: "several", args: []string{"execute", "--now", "extra"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			valid := run(reqCanonical)
			valid.args = tc.args
			rejected := run(invalid)
			rejected.args = tc.args

			r := runPlugin(t, valid)
			e := runPlugin(t, rejected)

			wantSameStdout(t, r, baseline, fmt.Sprintf("arguments %q", tc.args))
			if len(r.stderr) == 0 {
				t.Errorf("stderr is empty with arguments %q, want a note that they are ignored", tc.args)
			}
			wantReason(t, e, unsupportedActionReason("reboot-os"))
		})
	}
}

// TestReadsStdinToEOF checks that the plugin reads stdin to EOF. With a whole
// envelope on a stdin that stays open it keeps running, and it answers once
// stdin is closed.
func TestReadsStdinToEOF(t *testing.T) {
	t.Parallel()
	inv := run(reqCanonical)
	inv.holdStdin = true
	p := startPlugin(t, inv)
	<-p.written
	// Let the plugin read the envelope. A plugin that answers before EOF has
	// exited by now; a slow one that has not is not caught, but it is not
	// failed wrongly either.
	time.Sleep(300 * time.Millisecond)
	if !p.running() {
		t.Fatalf("plugin exited before stdin reached EOF\nstdout: %.2000s\nstderr: %.4000s", p.stdout.Bytes(), p.stderr.Bytes())
	}

	p.closeStdin()
	r := p.finish()

	wantResponse(t, r)
}

// TestStdinNotAnEnvelope checks that decodable JSON that is not an envelope is
// rejected for its schema_version, because the version is checked first.
func TestStdinNotAnEnvelope(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		stdin string
	}{
		{
			name:  "bare_request",
			stdin: `{"context":{"action":"hold-node","node":{"instance_name":"a4x-node-01","zone":"us-central1-a"},"targets":[{"kind":"NODE"}]},"parameters":{}}`,
		},
		{name: "unrelated_object", stdin: `{"foo":"bar"}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runPlugin(t, run(tc.stdin))

			wantReason(t, r, unsupportedVersionReason(""))
		})
	}
}

// TestDeterministic checks that the same request always gets the same bytes on
// stdout, for both a response and an error.
func TestDeterministic(t *testing.T) {
	t.Parallel()
	const runs = 10
	tests := []struct {
		name  string
		stdin string
	}{
		{name: "response", stdin: reqCanonical},
		{name: "unsupported_action", stdin: editRequest(func(r *request) { r.action = `"reboot-os"` })},
		{name: "decoding_error", stdin: reqCanonical[:len(reqCanonical)-10]},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			first := runPlugin(t, run(tc.stdin))

			for i := 1; i < runs; i++ {
				r := runPlugin(t, run(tc.stdin))

				wantSameStdout(t, r, first, fmt.Sprintf("run %d of the same request", i+1))
			}
		})
	}
}

// snapshotTree describes every file under root: its type, permissions, size
// and, for regular files, a content hash. Directory modification times are
// included, because creating and then deleting a file changes them.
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

// TestStatelessAndNonMutating checks that the plugin creates and modifies no
// files in its working directory or its temporary and home directories, and
// that one run does not affect the next.
func TestStatelessAndNonMutating(t *testing.T) {
	t.Parallel()
	cwd, tmpDir, homeDir := t.TempDir(), t.TempDir(), t.TempDir()
	watched := []string{cwd, tmpDir, homeDir}
	before := make(map[string]map[string]string)
	for _, dir := range watched {
		before[dir] = snapshotTree(t, dir)
	}
	runIn := func(stdin string) *result {
		inv := run(stdin)
		inv.env = []string{"TMPDIR=" + tmpDir, "HOME=" + homeDir}
		inv.dir = cwd
		return runPlugin(t, inv)
	}

	first := runIn(reqCanonical)
	invalid := runIn(editRequest(func(r *request) { r.action = `"reboot-os"` }))
	malformed := runIn("{")
	again := runIn(reqCanonical)

	wantResponse(t, first)
	wantReason(t, invalid, unsupportedActionReason("reboot-os"))
	wantReasonPrefix(t, malformed, decodingPrefix)
	wantSameStdout(t, again, first, "a rejected request run before it")
	for _, dir := range watched {
		if diff := cmp.Diff(before[dir], snapshotTree(t, dir)); diff != "" {
			t.Errorf("plugin changed files under %s (-before +after):\n%s", dir, diff)
		}
	}
}

// TestWorkingDirectoryIndependence checks that the output does not depend on
// the working directory, including one the plugin cannot write to and one that
// no longer exists. The unwritable case first checks that the test user really
// cannot write to the directory, and is skipped otherwise (for example when
// the tests run as root).
func TestWorkingDirectoryIndependence(t *testing.T) {
	t.Parallel()
	baseline := runPlugin(t, run(reqCanonical))
	wantResponse(t, baseline)

	t.Run("root_directory", func(t *testing.T) {
		t.Parallel()
		inv := run(reqCanonical)
		inv.dir = "/"

		r := runPlugin(t, inv)

		wantSameStdout(t, r, baseline, "the working directory /")
	})

	t.Run("unwritable_directory", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatalf("chmod %s: %v", dir, err)
		}
		// chmod does not stop root, or a process with CAP_DAC_OVERRIDE, from
		// writing, so check that the directory really is unwritable.
		probe := filepath.Join(dir, "probe")
		if f, err := os.Create(probe); err == nil {
			_ = f.Close()
			_ = os.Remove(probe)
			t.Skip("the test user can write to a 0555 directory (root?), so this would not test an unwritable working directory")
		}
		inv := run(reqCanonical)
		inv.dir = dir

		r := runPlugin(t, inv)

		wantSameStdout(t, r, baseline, "an unwritable working directory")
	})

	t.Run("deleted_directory", func(t *testing.T) {
		t.Parallel()
		// A shell starts in dir, removes it, and then becomes the plugin, so
		// the plugin's working directory no longer exists.
		dir := filepath.Join(t.TempDir(), "gone")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		inv := run(reqCanonical)
		inv.dir = dir
		inv.bin = "/bin/sh"
		inv.args = []string{"-c", `/bin/rmdir "$1" && shift && exec "$@"`, "sh", dir, pluginBin(t)}

		r := runPlugin(t, inv)

		wantSameStdout(t, r, baseline, "a deleted working directory")
	})
}

// TestEnvironmentIndependence checks that the plugin reads no environment
// variables. It needs none, not even PATH or HOME, and none changes its
// output.
func TestEnvironmentIndependence(t *testing.T) {
	t.Parallel()
	baseline := runPlugin(t, run(reqCanonical))
	wantResponse(t, baseline)

	t.Run("empty_environment", func(t *testing.T) {
		t.Parallel()
		inv := run(reqCanonical)
		inv.emptyEnv = true

		r := runPlugin(t, inv)

		wantSameStdout(t, r, baseline, "an empty environment")
	})

	tests := []struct {
		name string
		env  []string
	}{
		{name: "command_override", env: []string{"HOLD_COMMAND=halt", "HOLD_MESSAGE=x", "COMMAND=halt"}},
		{name: "action_override", env: []string{"ACTION=reboot-os", "RECOVERY_ACTION=reboot-os"}},
		{name: "locale", env: []string{"LANG=tr_TR.UTF-8", "LC_ALL=tr_TR.UTF-8"}},
		{name: "shell", env: []string{"SHELL=/bin/false", "IFS=x"}},
		{name: "proxy", env: []string{"HTTPS_PROXY=http://127.0.0.1:1", "NO_PROXY="}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inv := run(reqCanonical)
			inv.env = tc.env

			r := runPlugin(t, inv)

			wantSameStdout(t, r, baseline, fmt.Sprintf("the environment %q", tc.env))
		})
	}
}

// TestPromptExit checks that the plugin, which does no I/O, returns as soon as
// it has read stdin.
func TestPromptExit(t *testing.T) {
	t.Parallel()
	const prompt = 5 * time.Second

	r := runPlugin(t, run(reqCanonical))

	if r.elapsed > prompt {
		t.Errorf("plugin took %v, want less than %v", r.elapsed, prompt)
	}
}

// TestCommandOnlyPrintsInstruction checks that when run by a shell, the
// command prints the instruction (which is also the message) and nothing else,
// and succeeds.
func TestCommandOnlyPrintsInstruction(t *testing.T) {
	t.Parallel()
	r := runPlugin(t, run(reqCanonical))
	wantResponse(t, r)
	command := r.env.Response.Command
	var stdout, stderr bytes.Buffer
	sh := exec.Command("/bin/sh", "-c", command)
	sh.Env = []string{"PATH=/usr/bin:/bin"}
	sh.Stdout, sh.Stderr = &stdout, &stderr

	err := sh.Run()

	if err != nil {
		t.Errorf("/bin/sh -c %q failed: %v\nstderr: %s", command, err, stderr.Bytes())
	}
	if got, want := stdout.String(), r.env.Response.Message+"\n"; got != want {
		t.Errorf("/bin/sh -c %q printed %q, want %q", command, got, want)
	}
	if stderr.Len() != 0 {
		t.Errorf("/bin/sh -c %q wrote to stderr: %s", command, stderr.Bytes())
	}
}

// TestBoundedReason checks that a reason that would quote a huge value is
// capped at 4096 bytes and stays valid UTF-8, so the envelope stays smaller
// than one pipe buffer. runPlugin checks those bounds on every run; this test
// supplies the inputs that reach them.
func TestBoundedReason(t *testing.T) {
	t.Parallel()
	const mib = 1 << 20
	tests := []struct {
		name string
		// value is the huge value.
		value string
		// field is the member that holds value.
		field      string
		wantPrefix string
	}{
		// One byte per character.
		{name: "ascii_action", value: strings.Repeat("A", mib), field: "action", wantPrefix: `unsupported action "AAAA`},
		// Two bytes per character, at both byte parities, so a character
		// straddles byte 4096 of the reason whatever the length of the text
		// before the value.
		{name: "two_byte_action", value: strings.Repeat("é", mib/2), field: "action", wantPrefix: `unsupported action "éé`},
		{name: "two_byte_action_shifted", value: "a" + strings.Repeat("é", mib/2), field: "action", wantPrefix: `unsupported action "aéé`},
		// Four bytes per character.
		{name: "four_byte_action", value: strings.Repeat("😀", mib/4), field: "action", wantPrefix: `unsupported action "😀`},
		// The other value a reason quotes.
		{name: "ascii_version", value: strings.Repeat("9", mib), field: "version", wantPrefix: `unsupported schema_version "9999`},
		{name: "two_byte_version", value: strings.Repeat("é", mib/2), field: "version", wantPrefix: `unsupported schema_version "éé`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := canonicalRequest()
			switch tc.field {
			case "action":
				req.action = quoteJSON(t, tc.value)
			case "version":
				req.version = quoteJSON(t, tc.value)
			default:
				t.Fatalf("unknown field %q", tc.field)
			}

			r := runPlugin(t, run(req.String()))

			wantReasonPrefix(t, r, tc.wantPrefix)
		})
	}
}

// TestQuotedValues checks that a value quoted in a reason uses Go %q
// formatting, so quotes, backslashes, and control characters in the value are
// escaped.
func TestQuotedValues(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// action is the value of context.action.
		action string
	}{
		{name: "double_quote", action: `say "hold-node"`},
		{name: "backslash", action: `a\b`},
		{name: "newline", action: "hold-node\nreboot-os"},
		{name: "tab", action: "a\tb"},
		{name: "nul", action: "a\x00b"},
		{name: "escape_sequence", action: "\x1b[31mred"},
		{name: "non_ascii", action: "redémarrer"},
		{name: "right_to_left_override", action: "a\u202eb"},
		{name: "shell_metacharacters", action: "$(halt); `halt`"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			action := quoteJSON(t, tc.action)

			r := runPlugin(t, run(editRequest(func(r *request) { r.action = action })))

			wantReason(t, r, unsupportedActionReason(tc.action))
		})
	}
}
