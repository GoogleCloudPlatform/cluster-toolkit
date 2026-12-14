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

// Tests for journey log packaging.

package e2etest

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
)

// journeyLogWarningRE matches a stderr warning line about the journey log
// without pinning its exact wording.
var journeyLogWarningRE = regexp.MustCompile(`(?i)journey[_ ]log`)

// wantLogPath checks the description's log_path. An empty want means the key
// is left out.
func wantLogPath(t *testing.T, r *result, want string) {
	t.Helper()
	got := wantCommand(t, r).Description.LogPath
	switch {
	case want == "" && got != nil:
		t.Errorf("log_path = %q, want the key left out", *got)
	case want != "" && got == nil:
		t.Errorf("log_path is left out, want %q", want)
	case want != "" && *got != want:
		t.Errorf("log_path = %q, want %q", *got, want)
	}
}

// wantMessage checks the response's message: want, or the key left out when
// want is "".
func wantMessage(t *testing.T, r *result, want string) {
	t.Helper()
	wantCommand(t, r)
	switch got := r.message; {
	case want == "" && got != nil:
		t.Errorf("message = %q, want the key left out", *got)
	case want != "" && got == nil:
		t.Errorf("message is left out, want %q", want)
	case want != "" && *got != want:
		t.Errorf("message = %q, want %q", *got, want)
	}
}

// TestJourneyLogPackaged checks that the plugin archives the journey log
// directory into a sibling <journey_log_dir>.tar.gz, reports its absolute
// path as log_path, leaves the directory as it was and leaves no temporary
// file behind.
func TestJourneyLogPackaged(t *testing.T) {
	t.Parallel()
	log := defaultJourneyLog(t)

	r := run(t, canonicalRequest(log.dir))

	wantLogPath(t, r, log.tarball)
	log.wantPackaged(t)
}

// TestJourneyLogContentPreserved checks that every file and subdirectory is
// archived byte for byte, whatever it holds. The plugin doesn't parse the
// histories, so invalid JSON is archived like anything else.
func TestJourneyLogContentPreserved(t *testing.T) {
	t.Parallel()
	binary := make([]byte, 256)
	for i := range binary {
		binary[i] = byte(i)
	}
	// 3 MiB that gzip can't shrink to nothing, larger than any buffer the
	// plugin is likely to use.
	large := bytes.Repeat([]byte("0123456789abcdef-journey-log-line\n"), 3<<20/34)
	log := newJourneyLog(t, map[string]string{
		"history_journey.json":         "{not valid json",
		"empty.log":                    "",
		"binary.bin":                   string(binary),
		"large.log":                    string(large),
		"a/b/c/deeply/nested.txt":      "nested\n",
		"a/sibling.txt":                "sibling\n",
		"name with spaces.log":         "spaces\n",
		"ünïcödé-名前.log":               "unicode\n",
		".hidden":                      "hidden\n",
		"empty_dir/":                   "",
		"looks-like-a-tarball.tar.gz":  "not a tarball\n",
		"it's a 'quoted' | piped name": "quoted\n",
	})

	r := run(t, canonicalRequest(log.dir))

	wantLogPath(t, r, log.tarball)
	log.wantPackaged(t)
}

// TestJourneyLogDirTrailingSlash checks that the tarball is named after
// journey_log_dir with a trailing "/" trimmed, so it is a sibling of the
// directory, not a file inside it.
func TestJourneyLogDirTrailingSlash(t *testing.T) {
	t.Parallel()
	log := defaultJourneyLog(t)

	r := run(t, canonicalRequest(log.dir+"/"))

	wantLogPath(t, r, log.tarball)
	log.wantPackaged(t)
}

// TestJourneyLogRerun checks that a re-run overwrites the tarball with the
// directory's current content and never archives the earlier tarball.
func TestJourneyLogRerun(t *testing.T) {
	t.Parallel()

	t.Run("replaces_stale_tarball", func(t *testing.T) {
		t.Parallel()
		log := defaultJourneyLog(t)
		if err := os.WriteFile(log.tarball, []byte("stale, and not a tarball"), 0o644); err != nil {
			t.Fatalf("write %s: %v", log.tarball, err)
		}

		r := run(t, canonicalRequest(log.dir))

		wantLogPath(t, r, log.tarball)
		log.wantTarballMatchesDir(t)
	})

	t.Run("follows_directory_content", func(t *testing.T) {
		t.Parallel()
		log := defaultJourneyLog(t)
		req := canonicalRequest(log.dir)

		first := run(t, req)
		wantLogPath(t, first, log.tarball)
		log.wantPackaged(t)

		// The engine adds a file and rewrites the histories, as on a later
		// attempt of the same journey.
		if err := os.WriteFile(filepath.Join(log.dir, "attempt-3.log"), []byte("third attempt\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(log.dir, "history_journey.json"), []byte(`{"rewritten":true}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(log.dir, "plugins", "dsx-hv-plugin.log")); err != nil {
			t.Fatal(err)
		}
		log.before = snapshotTree(t, log.dir)

		second := run(t, req)

		// The same request gives the same command.
		wantSameStdout(t, second, first)
		log.wantPackaged(t)
	})
}

// TestJourneyLogTarballKept checks that the tarball is a log, not state: a
// later run that fails validation neither deletes nor changes it.
func TestJourneyLogTarballKept(t *testing.T) {
	t.Parallel()
	log := defaultJourneyLog(t)
	wantCommand(t, run(t, canonicalRequest(log.dir)))
	log.before = snapshotTree(t, log.parent)
	req := canonicalRequest(log.dir)
	journeyOf(req)[fieldFailures] = arr{}

	r := run(t, req)

	wantError(t, r)
	log.wantUntouched(t)
}

// TestNoJourneyLog checks that when journey_log_dir is empty or omitted
// (meaning the engine could not write the journey log), the plugin logs a
// warning, leaves log_path and the response's message out and still returns
// the command.
func TestNoJourneyLog(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		mutate func(journey obj)
	}{
		{name: "empty", mutate: func(j obj) { j[fieldJourneyLogDir] = "" }},
		{name: "omitted", mutate: func(j obj) { delete(j, fieldJourneyLogDir) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := requestWithoutLog()
			tc.mutate(journeyOf(req))

			r := run(t, req)

			wantLogPath(t, r, "")
			wantMessage(t, r, "")
			wantChecks(t, r, canonicalChecks()...)
			if !journeyLogWarningRE.Match(r.stderr) {
				t.Errorf("stderr has no warning about the journey log (no match for %s)\nstderr: %.4000s", journeyLogWarningRE, r.stderr)
			}
		})
	}
}

// TestUnusableJourneyLogDir checks that a non-empty journey_log_dir that is
// not an absolute path to a readable directory is an error, and the plugin
// writes nothing.
func TestUnusableJourneyLogDir(t *testing.T) {
	t.Parallel()

	t.Run("does_not_exist", func(t *testing.T) {
		t.Parallel()
		log := defaultJourneyLog(t)
		missing := filepath.Join(log.parent, "no-such-journey")

		r := run(t, canonicalRequest(missing))

		wantReasonPrefix(t, r, `reading journey log dir "`+missing+`": `)
		wantReasonContains(t, r, "no such file or directory")
		log.wantUntouched(t)
	})

	t.Run("regular_file", func(t *testing.T) {
		t.Parallel()
		log := defaultJourneyLog(t)
		file := filepath.Join(log.dir, "history_journey.json")

		r := run(t, canonicalRequest(file))

		wantReasonPrefix(t, r, `reading journey log dir "`+file+`": `)
		log.wantUntouched(t)
	})

	t.Run("dangling_symlink", func(t *testing.T) {
		t.Parallel()
		log := defaultJourneyLog(t)
		link := filepath.Join(t.TempDir(), "dangling")
		if err := os.Symlink(filepath.Join(log.parent, "no-such-journey"), link); err != nil {
			t.Fatal(err)
		}

		r := run(t, canonicalRequest(link))

		wantReasonPrefix(t, r, `reading journey log dir "`+link+`": `)
		log.wantUntouched(t)
	})

	t.Run("unreadable_directory", func(t *testing.T) {
		t.Parallel()
		skipIfRoot(t)
		log := defaultJourneyLog(t)
		if err := os.Chmod(log.dir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(log.dir, 0o755) })

		r := run(t, canonicalRequest(log.dir))

		wantReasonPrefix(t, r, `reading journey log dir "`+log.dir+`": `)
		if _, err := os.Lstat(log.tarball); err == nil {
			t.Errorf("plugin created %s for an unreadable directory", log.tarball)
		}
	})

	// A relative path is rejected with the request, even when it names a
	// directory relative to the plugin's working directory, which the
	// plugin must not depend on.
	relative := []struct {
		name string
		rel  string
	}{
		{name: "relative_plain", rel: "journey_logs/" + journeyID},
		{name: "relative_dot", rel: "./journey_logs/" + journeyID},
		{name: "relative_dot_dot", rel: "../journey_logs/" + journeyID},
	}
	for _, tc := range relative {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rel := tc.rel
			log := defaultJourneyLog(t)
			// Start the plugin where rel resolves to the journey log
			// directory.
			cwd := filepath.Dir(log.parent)
			if strings.HasPrefix(rel, "../") {
				cwd = filepath.Join(cwd, "sub")
				if err := os.Mkdir(cwd, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			before := snapshotTree(t, filepath.Dir(log.parent))

			r := runPlugin(t, invocation{stdin: envelope(t, canonicalRequest(rel)), dir: cwd})

			wantReason(t, r, `journey.journey_log_dir "`+rel+`" is not an absolute path`)
			if diff := cmpSnapshots(before, snapshotTree(t, filepath.Dir(log.parent))); diff != "" {
				t.Errorf("plugin changed files (-before +after):\n%s", diff)
			}
		})
	}
}

// TestTarballCannotBeWritten checks that when the tarball can't be written
// the plugin returns an error instead of a command without a log, and leaves
// no temporary file behind.
func TestTarballCannotBeWritten(t *testing.T) {
	t.Parallel()

	t.Run("read_only_parent", func(t *testing.T) {
		t.Parallel()
		skipIfRoot(t)
		log := defaultJourneyLog(t)
		if err := os.Chmod(log.parent, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(log.parent, 0o755) })
		log.before = snapshotTree(t, log.parent)

		r := run(t, canonicalRequest(log.dir))

		wantReasonPrefix(t, r, "writing journey log tarball: ")
		wantReasonContains(t, r, "permission denied")
		log.wantNothingLeft(t)
	})

	t.Run("tarball_path_is_a_directory", func(t *testing.T) {
		t.Parallel()
		log := defaultJourneyLog(t)
		// rename(2) can't replace a non-empty directory with a file.
		if err := os.MkdirAll(filepath.Join(log.tarball, "occupied"), 0o755); err != nil {
			t.Fatal(err)
		}
		log.before = snapshotTree(t, log.parent)

		r := run(t, canonicalRequest(log.dir))

		wantReasonPrefix(t, r, "writing journey log tarball: ")
		log.wantNothingLeft(t)
	})
}

// TestTemporaryFileNotInTMPDIR checks that the tarball is written to a
// temporary file in the journey log's parent directory, so it can be renamed
// into place. The plugin reads no environment variable, so an unusable
// TMPDIR changes nothing, and a usable one stays empty.
func TestTemporaryFileNotInTMPDIR(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		tmpdir func(t *testing.T) string
	}{
		{name: "missing", tmpdir: func(t *testing.T) string { return filepath.Join(t.TempDir(), "missing") }},
		{name: "regular_file", tmpdir: func(t *testing.T) string {
			path := filepath.Join(t.TempDir(), "file")
			if err := os.WriteFile(path, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			return path
		}},
		{name: "usable", tmpdir: func(t *testing.T) string { return t.TempDir() }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			log := defaultJourneyLog(t)
			tmpdir := tc.tmpdir(t)
			var before map[string]string
			if tc.name == "usable" {
				before = snapshotTree(t, tmpdir)
			}

			r := runPlugin(t, invocation{stdin: envelope(t, canonicalRequest(log.dir)), env: []string{"TMPDIR=" + tmpdir}})

			wantLogPath(t, r, log.tarball)
			log.wantPackaged(t)
			if before != nil {
				if diff := cmpSnapshots(before, snapshotTree(t, tmpdir)); diff != "" {
					t.Errorf("plugin changed files under TMPDIR (-before +after):\n%s", diff)
				}
			}
		})
	}
}

// TestEmptyJourneyLogDir checks that the plugin packages whatever the
// directory holds, without parsing it, so an empty directory gives a tarball
// with no files.
func TestEmptyJourneyLogDir(t *testing.T) {
	t.Parallel()
	log := newJourneyLog(t, nil)

	r := run(t, canonicalRequest(log.dir))

	wantLogPath(t, r, log.tarball)
	log.wantPackaged(t)
}

// TestNonRegularFilesSkipped checks that only regular files and directories
// are archived. A symbolic link, which is never followed, and a FIFO are
// skipped with a warning on stderr that names them, and the command is
// still returned. The plugin must not block on the FIFO.
func TestNonRegularFilesSkipped(t *testing.T) {
	t.Parallel()
	log := defaultJourneyLog(t)
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("must not be archived\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	links := map[string]string{
		"link-to-file-outside":   outside,
		"link-to-dir-outside":    filepath.Dir(outside),
		"link-to-file-inside":    "history_journey.json",
		"link-to-dir-inside":     "plugins",
		"dangling-link":          filepath.Join(log.dir, "no-such-file"),
		"plugins/link-to-parent": "..",
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(log.dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := syscall.Mkfifo(filepath.Join(log.dir, "a-fifo"), 0o644); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	log.before = snapshotTree(t, log.parent)

	r := run(t, canonicalRequest(log.dir))

	wantLogPath(t, r, log.tarball)
	log.wantPackaged(t)
	wantStderrContains(t, r, "a-fifo")
	for name := range links {
		wantStderrContains(t, r, filepath.Base(name))
	}
}

// TestUnreadableJourneyLogContent checks that a file or subdirectory inside
// the journey log directory that can't be read is an error, so a tarball is
// never silently incomplete. Nothing is left behind.
func TestUnreadableJourneyLogContent(t *testing.T) {
	t.Parallel()
	skipIfRoot(t)
	for _, name := range []string{"history_journey.json", "plugins"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			log := defaultJourneyLog(t)
			path := filepath.Join(log.dir, name)
			if err := os.Chmod(path, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(path, 0o755) })

			r := run(t, canonicalRequest(log.dir))

			wantReasonPrefix(t, r, `reading journey log dir "`+log.dir+`": `)
			wantReasonContains(t, r, "permission denied")
			entries, err := os.ReadDir(log.parent)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 {
				t.Errorf("%s holds %d entries, want only the journey log directory (no tarball, no temporary file)", log.parent, len(entries))
			}
		})
	}
}

// TestConcurrentRuns checks that because the tarball is renamed into place,
// runs for the same journey at the same time all succeed with the same
// command and leave one complete tarball and no temporary file.
func TestConcurrentRuns(t *testing.T) {
	t.Parallel()
	const runs = 8
	log := defaultJourneyLog(t)
	stdin := envelope(t, canonicalRequest(log.dir))
	bin := stagePlugin(t)
	processes := make([]*process, runs)
	for i := range processes {
		processes[i] = startPlugin(t, invocation{stdin: stdin, bin: bin})
	}
	results := make([]*result, runs)
	for i, p := range processes {
		results[i] = p.wait(runDeadline)
	}

	schema := loadResponseSchema(t)
	for i, r := range results {
		if err := r.decodeOutput(schema); err != nil {
			t.Fatalf("run %d: output contract: %v\n%s", i, err, r)
		}
		wantLogPath(t, r, log.tarball)
		wantSameStdout(t, r, results[0])
	}
	log.wantPackaged(t)
}
