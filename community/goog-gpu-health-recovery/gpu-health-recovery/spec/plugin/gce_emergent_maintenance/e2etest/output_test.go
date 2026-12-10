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

// Output contract, process behavior, and cross-cutting invariants for `check`.
//
// The core output invariants hold for every run, so the harness checks them
// rather than a test here: runPlugin checks stdout purity, schema compliance,
// and the pairing of exit code and payload, and wantResponse checks the
// plugin_version format.

package e2etest

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/spec/plugin/gce_emergent_maintenance/e2etest/fakemds"

	"github.com/google/go-cmp/cmp"
)

// TestStderrDiagnostics checks that stderr contains the reason of a failed
// attempt that was retried and the name of an ignored params key, while
// stdout stays one JSON document.
func TestStderrDiagnostics(t *testing.T) {
	t.Parallel()
	mds := startMDS(t,
		fakemds.Step{Status: 500},
		fakemds.Step{Body: t1EmergentPending},
	)

	r := runPlugin(t, checkMDS(mds, reqExtraParam))

	wantValues(t, r, t1Values)
	wantRequests(t, mds, 2)
	wantStderrContains(t, r, "returned HTTP 500", "futureParam")
}

// TestStderrCarriesRetriedReason checks that for an attempt that is retried,
// stderr contains the reason the plugin would have reported for it. When all
// three attempts fail the same way, that reason is the final
// TestPluginError's, so stderr must contain it at least maxAttempts-1 times.
func TestStderrCarriesRetriedReason(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{name: "http_error", status: 500},
		{name: "unparseable_payload", status: 200, body: t10bUnknownStatus},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r, mds := runMDSBody(t, tc.status, tc.body)

			e := wantError(t, r)
			wantRequests(t, mds, maxAttempts)
			if n := bytes.Count(r.stderr, []byte(e.Reason)); n < maxAttempts-1 {
				t.Errorf("stderr contains %q %d times, want at least %d (one per retried attempt)\nstderr: %.4000s", e.Reason, n, maxAttempts-1, r.stderr)
			}
		})
	}
	t.Run("file_missing", func(t *testing.T) {
		t.Parallel()

		r := runFile(t, filepath.Join(t.TempDir(), "missing.json"))

		wantFileRetries(t, r)
	})
	t.Run("file_unparseable_payload", func(t *testing.T) {
		t.Parallel()

		r := runFileContent(t, fileWrapper(t10bUnknownStatus))

		wantFileRetries(t, r)
	})
}

// nested returns open repeated depth times, then leaf, then close repeated
// depth times.
func nested(open, leaf, closing string, depth int) string {
	return strings.Repeat(open, depth) + leaf + strings.Repeat(closing, depth)
}

// TestHostileInputNeverPanics checks that null fields, deeply nested values,
// and values of unexpected types end in a TestPluginError, never in a panic
// or a stack trace. A panic would also break the output contract that
// runPlugin checks.
func TestHostileInputNeverPanics(t *testing.T) {
	t.Parallel()
	const depth = 100_000
	deepObject := nested(`{"a":`, `1`, `}`, depth)
	deepArray := nested(`[`, ``, `]`, depth)

	t.Run("request", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name  string
			stdin string
		}{
			{name: "all_envelope_fields_null", stdin: `{"schema_version":null,"request":null}`},
			{name: "all_request_fields_null", stdin: requestEnvelope(`{"test_id":null,"params":null}`)},
			{name: "envelope_fields_of_wrong_types", stdin: `{"schema_version":{"v":1},"request":[{"test_id":null}]}`},
			{name: "request_fields_of_wrong_types", stdin: requestEnvelope(`{"test_id":["emergent-maintenance-check"],"params":{"source":{"a":[1,{"b":null}]}}}`)},
			{name: "deeply_nested_request", stdin: requestEnvelope(deepObject)},
			{name: "deeply_nested_source", stdin: requestEnvelope(`{"test_id":"emergent-maintenance-check","params":{"source":` + deepObject + `}}`)},
			{name: "deeply_nested_array", stdin: deepArray},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})

				r := runPlugin(t, checkMDS(mds, tc.stdin))

				wantError(t, r)
				wantRequests(t, mds, 0)
				wantNoStackTrace(t, "stderr", r.stderr)
			})
		}
	})

	t.Run("plugin_config", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name    string
			content string
		}{
			{name: "all_fields_null", content: `{"metadata_host":null,"em_file_path":null}`},
			{name: "fields_of_wrong_types", content: `{"metadata_host":{"h":1},"em_file_path":[1]}`},
			{name: "deeply_nested_value", content: `{"metadata_host":` + deepObject + `}`},
			{name: "deeply_nested_array", content: deepArray},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				bin := stagePlugin(t, nil)
				writePluginConfig(t, filepath.Dir(bin), tc.content)

				r := runPlugin(t, invocation{args: []string{"check"}, stdin: reqValidMDS, bin: bin})

				wantReasonContains(t, r, "invalid plugin config: ")
				wantRawOutput(t, r, "mds", "")
				wantNoStackTrace(t, "stderr", r.stderr)
			})
		}
	})

	payloads := []struct {
		name    string
		payload string
	}{
		{name: "all_fields_null", payload: `{"maintenance_status":null,"type":null,"can_reschedule":null}`},
		{name: "fields_of_wrong_types", payload: `{"maintenance_status":{"x":1},"type":[1],"can_reschedule":{"y":[]}}`},
		{name: "null_error", payload: `{"error":null}`},
		{name: "deeply_nested_object", payload: deepObject},
		{name: "deeply_nested_array", payload: deepArray},
	}
	t.Run("mds_payload", func(t *testing.T) {
		t.Parallel()
		for _, tc := range payloads {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				r, _ := runMDSBody(t, 200, tc.payload)

				wantError(t, r)
				wantNoStackTrace(t, "stderr", r.stderr)
			})
		}
	})
	t.Run("file_payload", func(t *testing.T) {
		t.Parallel()
		for _, tc := range payloads {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				r := runFileContent(t, fileWrapper(tc.payload))

				wantError(t, r)
				wantNoStackTrace(t, "stderr", r.stderr)
			})
		}
	})
}

// TestDeterministicOutput checks that the same input gives byte-identical
// stdout on every run, for responses and for errors. Each case reuses one
// fake MDS (so the port in any error text is the same) or one file.
func TestDeterministicOutput(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		wantErr bool
		inv     func(t *testing.T) invocation
	}{
		{
			name: "mds_response",
			inv: func(t *testing.T) invocation {
				return checkMDS(startMDS(t, fakemds.Step{Body: t1EmergentPending}), reqValidMDS)
			},
		},
		{
			name:    "mds_error_after_retries",
			wantErr: true,
			inv: func(t *testing.T) invocation {
				return checkMDS(startMDS(t, fakemds.Step{Status: 404, Body: "not found"}), reqValidMDS)
			},
		},
		{
			name: "file_response",
			inv: func(t *testing.T) invocation {
				path := writeEMFile(t, fileWrapper(t1EmergentPending))
				return checkFile(startMDS(t, fakemds.Step{Status: 500}), reqValidFile, path)
			},
		},
		{
			name:    "file_error_missing_file",
			wantErr: true,
			inv: func(t *testing.T) invocation {
				path := filepath.Join(t.TempDir(), "missing.json")
				return checkFile(startMDS(t, fakemds.Step{Status: 500}), reqValidFile, path)
			},
		},
		{
			name:    "request_validation_error",
			wantErr: true,
			inv: func(t *testing.T) invocation {
				return checkMDS(startMDS(t, fakemds.Step{Status: 500}), `{"schema_version":"v2","request":{"test_id":"emergent-maintenance-check","params":{}}}`)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inv := tc.inv(t)

			first := runPlugin(t, inv)
			second := runPlugin(t, inv)
			third := runPlugin(t, inv)

			if tc.wantErr {
				wantError(t, first)
			} else {
				wantValues(t, first, t1Values)
			}
			if !bytes.Equal(first.stdout, second.stdout) || !bytes.Equal(first.stdout, third.stdout) {
				t.Errorf("stdout differs between runs with identical input\nrun 1: %s\nrun 2: %s\nrun 3: %s", first.stdout, second.stdout, third.stdout)
			}
		})
	}
}

// snapshotTree describes every file under root: its type, permissions, size
// and, for regular files, a content hash. The root's own modification time
// is included, because creating and then deleting a file changes it.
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
// files, in its working directory, its temporary and home directories, its
// plugin directory (which holds the plugin config), or the fixture's
// directory, and one run doesn't affect the next.
func TestStatelessAndNonMutating(t *testing.T) {
	t.Parallel()
	cwd, tmpDir, homeDir, fixtureDir := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	fixture := filepath.Join(fixtureDir, "em.json")
	if err := os.WriteFile(fixture, []byte(fileWrapper(t1EmergentPending)), 0o444); err != nil {
		t.Fatalf("write %s: %v", fixture, err)
	}
	pending := startMDS(t, fakemds.Step{Body: t1EmergentPending})
	retried := startMDS(t, fakemds.Step{Status: 500}, fakemds.Step{Body: t1EmergentPending})
	none := startMDS(t, fakemds.Step{Body: "NONE"})
	failing := startMDS(t, fakemds.Step{Status: 404})
	// A plugin config names one metadata host, so each fake MDS has a
	// plugin directory of its own. All of them are watched.
	watched := []string{cwd, tmpDir, homeDir, fixtureDir}
	bins := make(map[*fakemds.Server]string)
	for _, mds := range []*fakemds.Server{pending, retried, none, failing} {
		bins[mds] = stagePlugin(t, checkFile(mds, "", fixture).config)
		watched = append(watched, filepath.Dir(bins[mds]))
	}
	before := make(map[string]map[string]string)
	for _, dir := range watched {
		before[dir] = snapshotTree(t, dir)
	}
	run := func(mds *fakemds.Server, stdin string) *result {
		return runPlugin(t, invocation{
			args:  []string{"check"},
			stdin: stdin,
			env:   []string{"TMPDIR=" + tmpDir, "HOME=" + homeDir},
			dir:   cwd,
			bin:   bins[mds],
		})
	}

	fileRun := run(failing, reqValidFile)
	pendingRun := run(pending, reqValidMDS)
	retriedRun := run(retried, reqValidMDS)
	noneRun := run(none, reqValidMDS)
	failedRun := run(failing, reqValidMDS)
	pendingAgain := run(pending, reqValidMDS)

	// Each run reports what its own source says, whatever ran before it.
	wantValues(t, fileRun, t1Values)
	wantValues(t, pendingRun, t1Values)
	wantValues(t, retriedRun, t1Values)
	wantValues(t, noneRun, noneValues)
	wantError(t, failedRun)
	wantValues(t, pendingAgain, t1Values)
	wantRequests(t, pending, 2)
	wantRequests(t, retried, 2)
	wantRequests(t, none, 1)
	wantRequests(t, failing, maxAttempts)
	if !bytes.Equal(pendingRun.stdout, pendingAgain.stdout) {
		t.Errorf("the same query gave different output after other runs\nfirst: %s\nlater: %s", pendingRun.stdout, pendingAgain.stdout)
	}
	for _, dir := range watched {
		if diff := cmp.Diff(before[dir], snapshotTree(t, dir)); diff != "" {
			t.Errorf("plugin changed files under %s (-before +after):\n%s", dir, diff)
		}
	}
}

// TestWorkingDirectoryIndependence checks that the output doesn't depend on
// the working directory, including one the plugin can't write to and one
// that no longer exists. The tests run as whatever user runs them; nothing
// here needs root.
func TestWorkingDirectoryIndependence(t *testing.T) {
	t.Parallel()
	mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})
	baseline := runPlugin(t, checkMDS(mds, reqValidMDS))
	wantValues(t, baseline, t1Values)

	t.Run("root_directory", func(t *testing.T) {
		t.Parallel()
		inv := checkMDS(mds, reqValidMDS)
		inv.dir = "/"

		r := runPlugin(t, inv)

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
		inv := checkMDS(mds, reqValidMDS)
		inv.dir = dir

		r := runPlugin(t, inv)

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
		inv := checkMDS(mds, reqValidMDS)
		bin := stagePlugin(t, inv.config)
		inv.dir = dir
		inv.bin = "/bin/sh"
		inv.args = []string{"-c", `rmdir "$1" && shift && exec "$@"`, "sh", dir, bin, "check"}

		r := runPlugin(t, inv)

		if !bytes.Equal(r.stdout, baseline.stdout) {
			t.Errorf("stdout differs from a run in a temporary directory\ngot:  %s\nwant: %s", r.stdout, baseline.stdout)
		}
	})
}
