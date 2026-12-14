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

// Output contract and cross-cutting invariants for `execute`.
//
// The core output invariants hold for every run, so the harness checks them
// rather than a test here: runExecute checks stdout purity, schema compliance,
// and the pairing of exit code and envelope; startPlugin checks that the
// plugin never runs gcloud; and wait checks for panics. Output determinism is
// tested in execute_golden_test.go with the scenarios it repeats.

package e2etest

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// TestExecuteStatelessAndNonMutating checks that the plugin creates and
// modifies no files, in its working directory, its temporary and home
// directories, or its own directory (which holds a plugin config), and one
// run doesn't affect the next.
func TestExecuteStatelessAndNonMutating(t *testing.T) {
	t.Parallel()
	cwd, tmpDir, homeDir := t.TempDir(), t.TempDir(), t.TempDir()
	bin := stagePlugin(t, map[string]string{metadataHostKey: "127.0.0.1:1"})
	watched := []string{filepath.Dir(bin), cwd, tmpDir, homeDir}
	before := make(map[string]map[string]string)
	for _, dir := range watched {
		before[dir] = snapshotTree(t, dir)
	}
	run := func(stdin string) *result {
		inv := execute(stdin)
		inv.env = []string{"TMPDIR=" + tmpDir, "HOME=" + homeDir}
		inv.bin = bin
		inv.dir = cwd
		return runExecute(t, inv)
	}

	first := run(reqNode)
	other := run(requestWithNode(t, "a4x-node-01", "projects/111111111111/zones/us-east4-b"))
	invalid := run(reqNameOnly)
	again := run(reqNode)

	// Each run reports what its own request says, whatever ran before it.
	wantCommand(t, first, ctxCommand)
	wantCommand(t, other, commandFor("a4x-node-01", "projects/111111111111/zones/us-east4-b"))
	wantExecuteReason(t, invalid, emptyZoneReason)
	if !bytes.Equal(first.stdout, again.stdout) {
		t.Errorf("the same request gave different output after other runs\nfirst: %s\nlater: %s", first.stdout, again.stdout)
	}
	for _, dir := range watched {
		if diff := cmp.Diff(before[dir], snapshotTree(t, dir)); diff != "" {
			t.Errorf("plugin changed files under %s (-before +after):\n%s", dir, diff)
		}
	}
}

// TestExecuteStderrDiagnostics checks that stderr holds the name of every
// ignored parameters key, while stdout stays exactly one envelope (which
// runExecute checks). That holds for a request that fails too. The request
// without parameters shows that the unique key names are not in stderr for
// another reason.
func TestExecuteStderrDiagnostics(t *testing.T) {
	t.Parallel()
	const parameters = `{"source":"mds","zz_ignored_key_1":"x","zz_ignored_key_2":"y"}`

	t.Run("response", func(t *testing.T) {
		t.Parallel()
		baseline := runExecute(t, execute(reqNode))

		r := runExecute(t, execute(editRequest(func(r *request) { r.parameters = parameters })))

		wantCommand(t, r, ctxCommand)
		wantStderrContains(t, r, "source", ignoredKey1, ignoredKey2)
		wantStderrLacks(t, baseline, ignoredKey1, ignoredKey2)
	})

	t.Run("error", func(t *testing.T) {
		t.Parallel()

		r := runExecute(t, execute(editRequest(func(r *request) {
			r.node = `{"instance_name":"node-from-ctx"}`
			r.parameters = parameters
		})))

		wantExecuteReason(t, r, emptyZoneReason)
	})
}

// TestExecuteWorkingDirectoryIndependence checks that the output doesn't
// depend on the working directory, including one the plugin can't write to
// and one that no longer exists. The unwritable case first checks that the
// test user really cannot write to the directory, and is skipped otherwise
// (for example when the tests run as root).
func TestExecuteWorkingDirectoryIndependence(t *testing.T) {
	t.Parallel()
	baseline := runExecute(t, execute(reqNode))
	wantCommand(t, baseline, ctxCommand)

	t.Run("root_directory", func(t *testing.T) {
		t.Parallel()
		inv := execute(reqNode)
		inv.dir = "/"

		r := runExecute(t, inv)

		if !bytes.Equal(r.stdout, baseline.stdout) {
			t.Errorf("stdout differs from a run in a temporary directory\ngot:  %s\nwant: %s", r.stdout, baseline.stdout)
		}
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
		inv := execute(reqNode)
		inv.dir = dir

		r := runExecute(t, inv)

		if !bytes.Equal(r.stdout, baseline.stdout) {
			t.Errorf("stdout differs from a run in a temporary directory\ngot:  %s\nwant: %s", r.stdout, baseline.stdout)
		}
	})

	t.Run("deleted_directory", func(t *testing.T) {
		t.Parallel()
		// A shell starts in dir, removes it, and then becomes the plugin, so
		// the plugin's working directory no longer exists.
		dir := filepath.Join(t.TempDir(), "gone")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		inv := execute(reqNode)
		inv.dir = dir
		inv.bin = "/bin/sh"
		inv.args = []string{"-c", `rmdir "$1" && shift && exec "$@"`, "sh", dir, stagePlugin(t, nil), "execute"}

		r := runExecute(t, inv)

		if !bytes.Equal(r.stdout, baseline.stdout) {
			t.Errorf("stdout differs from a run in a temporary directory\ngot:  %s\nwant: %s", r.stdout, baseline.stdout)
		}
	})
}

// TestMinimalEnvironment checks that the plugin needs nothing from the
// environment, not even PATH or HOME.
func TestMinimalEnvironment(t *testing.T) {
	t.Parallel()
	inv := execute(reqNode)
	inv.emptyEnv = true

	r := runExecute(t, inv)

	wantCommand(t, r, ctxCommand)
}

// TestBoundedReason checks that a reason that would quote a huge value is
// capped at 4096 bytes and stays valid UTF-8, so the envelope stays smaller
// than one pipe buffer. runExecute checks those bounds on every run; this
// test supplies the inputs that reach them.
func TestBoundedReason(t *testing.T) {
	t.Parallel()
	const mib = 1 << 20

	tests := []struct {
		name string
		// edit puts the huge value into the request.
		edit       func(t *testing.T, r *request)
		wantPrefix string
	}{
		// (a) One byte per character.
		{
			name:       "a_1MiB_ascii_name",
			edit:       func(t *testing.T, r *request) { r.node = nodeJSON(t, strings.Repeat("A", mib), ctxZone) },
			wantPrefix: "invalid context.node.instance_name",
		},
		// (b) Two bytes per character, at both byte parities, so a character
		// straddles byte 4096 of the reason whatever the length of the text
		// before the value.
		{
			name:       "b_1MiB_two_byte_name",
			edit:       func(t *testing.T, r *request) { r.node = nodeJSON(t, strings.Repeat("é", mib/2), ctxZone) },
			wantPrefix: "invalid context.node.instance_name",
		},
		{
			name:       "b_1MiB_two_byte_name_shifted",
			edit:       func(t *testing.T, r *request) { r.node = nodeJSON(t, "a"+strings.Repeat("é", mib/2), ctxZone) },
			wantPrefix: "invalid context.node.instance_name",
		},
		// (c) The other values a reason quotes.
		{
			name:       "c_1MiB_zone",
			edit:       func(t *testing.T, r *request) { r.node = nodeJSON(t, ctxName, strings.Repeat("é", mib/2)) },
			wantPrefix: "invalid context.node.zone",
		},
		// A project segment of valid characters that is too long. The format
		// rules reject it, so no response envelope can exceed a pipe buffer.
		{
			name: "c_1MiB_project",
			edit: func(t *testing.T, r *request) {
				r.node = nodeJSON(t, ctxName, "projects/"+strings.Repeat("p", mib)+"/zones/"+ctxZone)
			},
			wantPrefix: "invalid context.node.zone",
		},
		{
			name:       "c_1MiB_action",
			edit:       func(t *testing.T, r *request) { r.action = quoteJSON(t, strings.Repeat("A", mib)) },
			wantPrefix: "unsupported action",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := runExecute(t, execute(editRequest(func(r *request) { tc.edit(t, r) })))

			wantReasonPrefix(t, r, tc.wantPrefix)
		})
	}
}
