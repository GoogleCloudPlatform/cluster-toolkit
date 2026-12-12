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

package gcereportfaulty

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

// journeyID names the journey log directory in the tests.
const journeyID = "550e8400-e29b-41d4-a716-446655440000"

// newJourneyLogDir creates <temp>/journey_logs/<journeyID> holding files,
// which maps slash-separated relative paths to contents, and returns its
// path. A path that ends in "/" creates an empty directory.
func newJourneyLogDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "journey_logs", journeyID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("os.MkdirAll(%q) failed: %v", dir, err)
	}
	for rel, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if strings.HasSuffix(rel, "/") {
			if err := os.MkdirAll(path, 0o700); err != nil {
				t.Fatalf("os.MkdirAll(%q) failed: %v", path, err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("os.MkdirAll(%q) failed: %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("os.WriteFile(%q) failed: %v", path, err)
		}
	}
	return dir
}

// tarEntry is one entry of a tarball: its type and, for a regular file, its
// content.
type tarEntry struct {
	Type    byte
	Content string
}

// readTarball returns the entries of the gzip-compressed tarball at path by
// name, and their names in archive order.
func readTarball(t *testing.T, path string) (map[string]tarEntry, []string) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("os.Open(%q) failed: %v", path, err)
	}
	defer func() { _ = f.Close() }()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("gzip.NewReader(%q) failed: %v", path, err)
	}
	entries := map[string]tarEntry{}
	var names []string
	tr := tar.NewReader(zr)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("reading tarball %q failed: %v", path, err)
		}
		content, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("reading %q in tarball %q failed: %v", header.Name, path, err)
		}
		if _, dup := entries[header.Name]; dup {
			t.Fatalf("tarball %q holds %q twice", path, header.Name)
		}
		entries[header.Name] = tarEntry{Type: header.Typeflag, Content: string(content)}
		names = append(names, header.Name)
	}
	return entries, names
}

// listDir returns the names in the directory dir.
func listDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("os.ReadDir(%q) failed: %v", dir, err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// skipIfRoot skips the test for root, whom file permissions do not stop.
func skipIfRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("file permissions do not apply to root")
	}
}

func TestPackageJourneyLog(t *testing.T) {
	binary := string([]byte{0x00, 0xff, 0x1f, 0x8b, '\n', '\r', 0x00})
	dir := newJourneyLogDir(t, map[string]string{
		"history_journey.json":        `{"detection_history":{}}`,
		"empty.txt":                   "",
		"binary.bin":                  binary,
		"plugins/nvhv/raw_output.txt": "raw",
		"plugins/empty_dir/":          "",
		"notes with space.txt":        "notes",
	})
	var w warnings

	got, err := packageJourneyLog(dir, w.warnf)

	if err != nil {
		t.Fatalf("packageJourneyLog(%q) failed: %v", dir, err)
	}
	if want := dir + ".tar.gz"; got != want {
		t.Errorf("packageJourneyLog(%q) = %q, want %q", dir, got, want)
	}
	entries, names := readTarball(t, got)
	want := map[string]tarEntry{
		journeyID + "/":                            {Type: tar.TypeDir},
		journeyID + "/history_journey.json":        {Type: tar.TypeReg, Content: `{"detection_history":{}}`},
		journeyID + "/empty.txt":                   {Type: tar.TypeReg},
		journeyID + "/binary.bin":                  {Type: tar.TypeReg, Content: binary},
		journeyID + "/plugins/":                    {Type: tar.TypeDir},
		journeyID + "/plugins/nvhv/":               {Type: tar.TypeDir},
		journeyID + "/plugins/nvhv/raw_output.txt": {Type: tar.TypeReg, Content: "raw"},
		journeyID + "/plugins/empty_dir/":          {Type: tar.TypeDir},
		journeyID + "/notes with space.txt":        {Type: tar.TypeReg, Content: "notes"},
	}
	if diff := cmp.Diff(want, entries); diff != "" {
		t.Errorf("packageJourneyLog(%q) tarball mismatch (-want +got):\n%s", dir, diff)
	}
	if names[0] != journeyID+"/" {
		t.Errorf("packageJourneyLog(%q) tarball starts with %q, want the top-level directory %q", dir, names[0], journeyID+"/")
	}
	if len(w.lines) != 0 {
		t.Errorf("packageJourneyLog(%q) logged warnings %q, want none", dir, w.lines)
	}
	// Only the directory and its tarball are left: no temporary file.
	if diff := cmp.Diff([]string{journeyID, journeyID + ".tar.gz"}, listDir(t, filepath.Dir(dir))); diff != "" {
		t.Errorf("packageJourneyLog(%q) left other files next to the directory (-want +got):\n%s", dir, diff)
	}
	// The directory itself is untouched.
	if diff := cmp.Diff([]string{"binary.bin", "empty.txt", "history_journey.json", "notes with space.txt", "plugins"}, listDir(t, dir)); diff != "" {
		t.Errorf("packageJourneyLog(%q) changed the directory (-want +got):\n%s", dir, diff)
	}
}

func TestPackageJourneyLog_EmptyDirectory(t *testing.T) {
	dir := newJourneyLogDir(t, nil)

	got, err := packageJourneyLog(dir, (&warnings{}).warnf)

	if err != nil {
		t.Fatalf("packageJourneyLog(%q) failed: %v", dir, err)
	}
	entries, _ := readTarball(t, got)
	if diff := cmp.Diff(map[string]tarEntry{journeyID + "/": {Type: tar.TypeDir}}, entries); diff != "" {
		t.Errorf("packageJourneyLog(%q) tarball mismatch (-want +got):\n%s", dir, diff)
	}
}

func TestPackageJourneyLog_TrailingSlashes(t *testing.T) {
	dir := newJourneyLogDir(t, map[string]string{"history_journey.json": "{}"})

	got, err := packageJourneyLog(dir+"//", (&warnings{}).warnf)

	if err != nil {
		t.Fatalf("packageJourneyLog(%q) failed: %v", dir+"//", err)
	}
	if want := dir + ".tar.gz"; got != want {
		t.Errorf("packageJourneyLog(%q) = %q, want %q", dir+"//", got, want)
	}
	entries, _ := readTarball(t, got)
	if _, ok := entries[journeyID+"/history_journey.json"]; !ok {
		t.Errorf("packageJourneyLog(%q) tarball holds %v, want %s/history_journey.json", dir+"//", entries, journeyID)
	}
}

func TestPackageJourneyLog_RerunReplacesTheTarball(t *testing.T) {
	dir := newJourneyLogDir(t, map[string]string{"history_journey.json": "first"})
	if _, err := packageJourneyLog(dir, (&warnings{}).warnf); err != nil {
		t.Fatalf("first packageJourneyLog(%q) failed: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "history_journey.json"), []byte("second"), 0o600); err != nil {
		t.Fatalf("os.WriteFile() failed: %v", err)
	}

	got, err := packageJourneyLog(dir, (&warnings{}).warnf)

	if err != nil {
		t.Fatalf("second packageJourneyLog(%q) failed: %v", dir, err)
	}
	entries, _ := readTarball(t, got)
	want := map[string]tarEntry{
		journeyID + "/":                     {Type: tar.TypeDir},
		journeyID + "/history_journey.json": {Type: tar.TypeReg, Content: "second"},
	}
	if diff := cmp.Diff(want, entries); diff != "" {
		t.Errorf("second packageJourneyLog(%q) tarball mismatch (-want +got):\n%s", dir, diff)
	}
	if diff := cmp.Diff([]string{journeyID, journeyID + ".tar.gz"}, listDir(t, filepath.Dir(dir))); diff != "" {
		t.Errorf("second packageJourneyLog(%q) left other files next to the directory (-want +got):\n%s", dir, diff)
	}
}

func TestPackageJourneyLog_SameDirectorySameTarball(t *testing.T) {
	dir := newJourneyLogDir(t, map[string]string{"b.txt": "b", "a.txt": "a", "sub/c.txt": "c"})
	tarball, err := packageJourneyLog(dir, (&warnings{}).warnf)
	if err != nil {
		t.Fatalf("first packageJourneyLog(%q) failed: %v", dir, err)
	}
	first, err := os.ReadFile(tarball)
	if err != nil {
		t.Fatalf("os.ReadFile(%q) failed: %v", tarball, err)
	}

	if _, err := packageJourneyLog(dir, (&warnings{}).warnf); err != nil {
		t.Fatalf("second packageJourneyLog(%q) failed: %v", dir, err)
	}

	second, err := os.ReadFile(tarball)
	if err != nil {
		t.Fatalf("os.ReadFile(%q) failed: %v", tarball, err)
	}
	if string(first) != string(second) {
		t.Errorf("packageJourneyLog(%q) wrote different bytes for the same directory", dir)
	}
	_, names := readTarball(t, tarball)
	wantNames := []string{journeyID + "/", journeyID + "/a.txt", journeyID + "/b.txt", journeyID + "/sub/", journeyID + "/sub/c.txt"}
	if diff := cmp.Diff(wantNames, names); diff != "" {
		t.Errorf("packageJourneyLog(%q) entry order mismatch (-want +got):\n%s", dir, diff)
	}
}

func TestPackageJourneyLog_SkipsWhatIsNotAFileOrDirectory(t *testing.T) {
	dir := newJourneyLogDir(t, map[string]string{"history_journey.json": "{}", "sub/kept.txt": "kept"})
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatalf("os.MkdirAll(%q) failed: %v", outside, err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatalf("os.WriteFile() failed: %v", err)
	}
	skipped := map[string]func(path string) error{
		"link_to_file":      func(path string) error { return os.Symlink(filepath.Join(outside, "secret.txt"), path) },
		"link_to_dir":       func(path string) error { return os.Symlink(outside, path) },
		"link_inside":       func(path string) error { return os.Symlink("history_journey.json", path) },
		"dangling_link":     func(path string) error { return os.Symlink("missing", path) },
		"fifo":              func(path string) error { return syscall.Mkfifo(path, 0o600) },
		"sub/link_in_a_sub": func(path string) error { return os.Symlink(outside, path) },
	}
	for rel, create := range skipped {
		if err := create(filepath.Join(dir, rel)); err != nil {
			t.Fatalf("creating %s failed: %v", rel, err)
		}
	}
	var w warnings

	got, err := packageJourneyLog(dir, w.warnf)

	if err != nil {
		t.Fatalf("packageJourneyLog(%q) failed: %v", dir, err)
	}
	entries, _ := readTarball(t, got)
	want := map[string]tarEntry{
		journeyID + "/":                     {Type: tar.TypeDir},
		journeyID + "/history_journey.json": {Type: tar.TypeReg, Content: "{}"},
		journeyID + "/sub/":                 {Type: tar.TypeDir},
		journeyID + "/sub/kept.txt":         {Type: tar.TypeReg, Content: "kept"},
	}
	if diff := cmp.Diff(want, entries); diff != "" {
		t.Errorf("packageJourneyLog(%q) tarball mismatch (-want +got):\n%s", dir, diff)
	}
	if len(w.lines) != len(skipped) {
		t.Errorf("packageJourneyLog(%q) logged %d warnings %q, want %d", dir, len(w.lines), w.lines, len(skipped))
	}
	all := strings.Join(w.lines, "\n")
	for rel := range skipped {
		if path := filepath.Join(dir, rel); !strings.Contains(all, path) {
			t.Errorf("packageJourneyLog(%q) warnings %q do not name %q", dir, w.lines, path)
		}
	}
}

func TestPackageJourneyLog_Errors(t *testing.T) {
	testPackageJourneyLogPathErrors(t)
	testPackageJourneyLogReadErrors(t)
	testPackageJourneyLogWriteErrors(t)
}

func testPackageJourneyLogPathErrors(t *testing.T) {
	t.Helper()
	t.Run("missing_directory", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "journey_logs", journeyID)

		_, err := packageJourneyLog(dir, (&warnings{}).warnf)

		assertReadError(t, err, dir)
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("packageJourneyLog(%q) = %v, want an os.ErrNotExist", dir, err)
		}
	})

	t.Run("regular_file", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), journeyID)
		if err := os.WriteFile(dir, nil, 0o600); err != nil {
			t.Fatalf("os.WriteFile(%q) failed: %v", dir, err)
		}

		_, err := packageJourneyLog(dir, (&warnings{}).warnf)

		assertReadError(t, err, dir)
		assertNoTarball(t, dir)
	})

	for _, dir := range []string{"/", "//", "/tmp/..", "/tmp/.", "/tmp/../"} {
		t.Run("no_directory_name_"+dir, func(t *testing.T) {
			_, err := packageJourneyLog(dir, (&warnings{}).warnf)

			assertReadError(t, err, dir)
		})
	}

	t.Run("dot_dot_segment", func(t *testing.T) {
		target := newJourneyLogDir(t, map[string]string{"history_journey.json": "{}"})
		dir := filepath.Dir(target) + "/../journey_logs/" + journeyID

		_, err := packageJourneyLog(dir, (&warnings{}).warnf)

		assertReadError(t, err, dir)
		assertNoTarball(t, target)
	})

	t.Run("symbolic_link_to_a_directory", func(t *testing.T) {
		target := newJourneyLogDir(t, map[string]string{"history_journey.json": "{}"})
		dir := filepath.Join(t.TempDir(), journeyID)
		if err := os.Symlink(target, dir); err != nil {
			t.Fatalf("os.Symlink(%q, %q) failed: %v", target, dir, err)
		}

		_, err := packageJourneyLog(dir, (&warnings{}).warnf)

		assertReadError(t, err, dir)
		assertNoTarball(t, dir)
		assertNoTarball(t, target)
	})
}

func testPackageJourneyLogReadErrors(t *testing.T) {
	t.Helper()
	t.Run("unreadable_directory", func(t *testing.T) {
		skipIfRoot(t)
		dir := newJourneyLogDir(t, map[string]string{"history_journey.json": "{}"})
		makeUnreadable(t, dir)
		parent := filepath.Dir(dir)
		oldTime := time.Unix(1_700_000_000, 0)
		if err := os.Chtimes(parent, oldTime, oldTime); err != nil {
			t.Fatalf("os.Chtimes(%q) failed: %v", parent, err)
		}

		_, err := packageJourneyLog(dir, (&warnings{}).warnf)

		assertReadError(t, err, dir)
		assertNoTarball(t, dir)
		info, err := os.Stat(parent)
		if err != nil {
			t.Fatalf("os.Stat(%q) failed: %v", parent, err)
		}
		if !info.ModTime().Equal(oldTime) {
			t.Errorf("packageJourneyLog(%q) modified parent directory mtime: got %v, want %v", dir, info.ModTime(), oldTime)
		}
	})

	t.Run("unreadable_directory_in_unwritable_parent", func(t *testing.T) {
		skipIfRoot(t)
		dir := newJourneyLogDir(t, map[string]string{"history_journey.json": "{}"})
		makeUnreadable(t, dir)
		parent := filepath.Dir(dir)
		if err := os.Chmod(parent, 0o500); err != nil {
			t.Fatalf("os.Chmod(%q) failed: %v", parent, err)
		}
		t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })

		_, err := packageJourneyLog(dir, (&warnings{}).warnf)

		assertReadError(t, err, dir)
		if !errors.Is(err, os.ErrPermission) {
			t.Errorf("packageJourneyLog(%q) = %v, want an os.ErrPermission", dir, err)
		}
	})

	t.Run("unreadable_file", func(t *testing.T) {
		skipIfRoot(t)
		dir := newJourneyLogDir(t, map[string]string{"history_journey.json": "{}", "plugins/raw.txt": "raw"})
		makeUnreadable(t, filepath.Join(dir, "plugins", "raw.txt"))

		_, err := packageJourneyLog(dir, (&warnings{}).warnf)

		assertReadError(t, err, dir)
		if !strings.Contains(err.Error(), "raw.txt") {
			t.Errorf("packageJourneyLog(%q) = %v, want an error that names raw.txt", dir, err)
		}
		assertNoTarball(t, dir)
	})

	t.Run("unreadable_subdirectory", func(t *testing.T) {
		skipIfRoot(t)
		dir := newJourneyLogDir(t, map[string]string{"history_journey.json": "{}", "plugins/raw.txt": "raw"})
		makeUnreadable(t, filepath.Join(dir, "plugins"))

		_, err := packageJourneyLog(dir, (&warnings{}).warnf)

		assertReadError(t, err, dir)
		assertNoTarball(t, dir)
	})
}

func testPackageJourneyLogWriteErrors(t *testing.T) {
	t.Helper()
	t.Run("failure_keeps_the_previous_tarball", func(t *testing.T) {
		skipIfRoot(t)
		dir := newJourneyLogDir(t, map[string]string{"history_journey.json": "{}"})
		tarball, err := packageJourneyLog(dir, (&warnings{}).warnf)
		if err != nil {
			t.Fatalf("first packageJourneyLog(%q) failed: %v", dir, err)
		}
		before, err := os.ReadFile(tarball)
		if err != nil {
			t.Fatalf("os.ReadFile(%q) failed: %v", tarball, err)
		}
		makeUnreadable(t, filepath.Join(dir, "history_journey.json"))

		_, err = packageJourneyLog(dir, (&warnings{}).warnf)

		assertReadError(t, err, dir)
		after, err := os.ReadFile(tarball)
		if err != nil {
			t.Fatalf("os.ReadFile(%q) failed: %v", tarball, err)
		}
		if string(before) != string(after) {
			t.Errorf("packageJourneyLog(%q) changed the tarball although it failed", dir)
		}
		if diff := cmp.Diff([]string{journeyID, journeyID + ".tar.gz"}, listDir(t, filepath.Dir(dir))); diff != "" {
			t.Errorf("packageJourneyLog(%q) left other files next to the directory (-want +got):\n%s", dir, diff)
		}
	})

	t.Run("unwritable_parent", func(t *testing.T) {
		skipIfRoot(t)
		dir := newJourneyLogDir(t, map[string]string{"history_journey.json": "{}"})
		parent := filepath.Dir(dir)
		if err := os.Chmod(parent, 0o500); err != nil {
			t.Fatalf("os.Chmod(%q) failed: %v", parent, err)
		}
		t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })

		_, err := packageJourneyLog(dir, (&warnings{}).warnf)

		assertWriteError(t, err, dir)
		if !errors.Is(err, os.ErrPermission) {
			t.Errorf("packageJourneyLog(%q) = %v, want an os.ErrPermission", dir, err)
		}
	})

	t.Run("tarball_path_is_a_directory", func(t *testing.T) {
		dir := newJourneyLogDir(t, map[string]string{"history_journey.json": "{}"})
		blocker := filepath.Join(dir+".tar.gz", "blocker")
		if err := os.MkdirAll(blocker, 0o700); err != nil {
			t.Fatalf("os.MkdirAll(%q) failed: %v", blocker, err)
		}

		_, err := packageJourneyLog(dir, (&warnings{}).warnf)

		assertWriteError(t, err, dir)
		// The temporary file is removed, and the blocking directory stays.
		if diff := cmp.Diff([]string{journeyID, journeyID + ".tar.gz"}, listDir(t, filepath.Dir(dir))); diff != "" {
			t.Errorf("packageJourneyLog(%q) left other files next to the directory (-want +got):\n%s", dir, diff)
		}
	})
}

func TestReadDirNoFollow(t *testing.T) {
	dir := newJourneyLogDir(t, map[string]string{"b.txt": "", "a.txt": "", "c/": ""})

	t.Run("directory", func(t *testing.T) {
		info, entries, err := readDirNoFollow(dir)

		if err != nil {
			t.Fatalf("readDirNoFollow(%q) failed: %v", dir, err)
		}
		if !info.IsDir() {
			t.Errorf("readDirNoFollow(%q) FileInfo mode = %v, want a directory", dir, info.Mode())
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		if diff := cmp.Diff([]string{"a.txt", "b.txt", "c"}, names); diff != "" {
			t.Errorf("readDirNoFollow(%q) entries mismatch (-want +got):\n%s", dir, diff)
		}
	})

	// What a subdirectory can be replaced by between Lstat and open. None is
	// read, and the FIFO does not block the open.
	notDirs := map[string]func(path string) error{
		"symbolic_link_to_a_directory": func(path string) error { return os.Symlink(dir, path) },
		"fifo":                         func(path string) error { return syscall.Mkfifo(path, 0o600) },
		"regular_file":                 func(path string) error { return os.WriteFile(path, nil, 0o600) },
	}
	for name, create := range notDirs {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "replaced")
			if err := create(path); err != nil {
				t.Fatalf("creating %s failed: %v", name, err)
			}

			_, entries, err := readDirNoFollow(path)

			if err == nil {
				t.Errorf("readDirNoFollow(%q) = %d entries, want an error", path, len(entries))
			}
		})
	}
}

// makeUnreadable removes all permissions from path until the test ends.
func makeUnreadable(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("os.Stat(%q) failed: %v", path, err)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatalf("os.Chmod(%q, 0) failed: %v", path, err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, info.Mode().Perm()) })
}

// assertReadError reports an error unless err is the error of reading the
// journey log directory dir.
func assertReadError(t *testing.T, err error, dir string) {
	t.Helper()
	prefix := `reading journey log dir "` + dir + `": `
	if err == nil || !strings.HasPrefix(err.Error(), prefix) || err.Error() == prefix {
		t.Fatalf("packageJourneyLog(%q) = %v, want an error with the prefix %q and a cause", dir, err, prefix)
	}
}

// assertWriteError reports an error unless err is the error of writing the
// tarball.
func assertWriteError(t *testing.T, err error, dir string) {
	t.Helper()
	const prefix = "writing journey log tarball: "
	if err == nil || !strings.HasPrefix(err.Error(), prefix) || err.Error() == prefix {
		t.Fatalf("packageJourneyLog(%q) = %v, want an error with the prefix %q and a cause", dir, err, prefix)
	}
}

// assertNoTarball reports an error if anything but the journey log directory
// dir is in its parent: a tarball or a temporary file.
func assertNoTarball(t *testing.T, dir string) {
	t.Helper()
	if diff := cmp.Diff([]string{filepath.Base(dir)}, listDir(t, filepath.Dir(dir))); diff != "" {
		t.Errorf("packageJourneyLog(%q) left files next to the directory (-want +got):\n%s", dir, diff)
	}
}
