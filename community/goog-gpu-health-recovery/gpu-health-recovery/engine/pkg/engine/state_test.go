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

package engine

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestArchive(t *testing.T) {
	d := stateDir(t.TempDir())
	steps := []struct {
		journeyID string
		wantDir   string
	}{
		{journeyID: testJourneyID, wantDir: testJourneyID},
		{journeyID: testJourneyID, wantDir: testJourneyID + ".1"},
		{journeyID: "../outside", wantDir: "unknown"},
		{journeyID: "", wantDir: "unknown.1"},
	}
	for _, s := range steps {
		writeJourney(t, d, testJourney(0))
		if err := d.archive(s.journeyID); err != nil {
			t.Fatalf("archive(%q) = %v", s.journeyID, err)
		}
		if _, err := os.Stat(filepath.Join(string(d), "archive", s.wantDir, recoveryFile)); err != nil {
			t.Errorf("archive(%q) didn't move the journey to archive/%s: %v", s.journeyID, s.wantDir, err)
		}
		if _, err := os.Stat(d.journeyDir()); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("archive(%q) left the journey directory: %v", s.journeyID, err)
		}
	}
}

func TestNewJourneyID(t *testing.T) {
	uuidV4 := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	a, b := newJourneyID(), newJourneyID()
	if !uuidV4.MatchString(a) {
		t.Errorf("newJourneyID() = %q, want a version 4 UUID", a)
	}
	if a == b {
		t.Errorf("newJourneyID() returned %q twice", a)
	}
}

func TestWriteFileAtomic_Fails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatalf("os.Mkdir() = %v", err)
	}
	if err := writeFileAtomic(path, []byte("data")); err == nil {
		t.Fatal("writeFileAtomic() = nil, want an error")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Errorf("os.ReadDir() = %v, %v, want only the directory", entries, err)
	}
}

// TestDanglingJourneySymlink checks that a dangling journey symlink can still
// be archived.
func TestDanglingJourneySymlink(t *testing.T) {
	d := stateDir(t.TempDir())
	if err := os.Symlink(filepath.Join(string(d), "missing"), d.journeyDir()); err != nil {
		t.Fatalf("os.Symlink() = %v", err)
	}
	var bad *badStateError
	if _, err := d.loadJourney(); !errors.As(err, &bad) {
		t.Errorf("loadJourney() = %v, want a *badStateError", err)
	}
	if err := d.archive(""); err != nil {
		t.Errorf("archive() = %v", err)
	}
}

// TestDropUnfinished checks that loading keeps every record and dropUnfinished
// then trims the attempt that has no report.
func TestDropUnfinished(t *testing.T) {
	d := stateDir(t.TempDir())
	j := testJourney(2)
	j.Validation.Runs = j.Validation.Runs[:1]
	writeJourney(t, d, j)

	got, err := d.loadJourney()
	if err != nil {
		t.Fatalf("loadJourney() = %v", err)
	}
	if !got.dropUnfinished() {
		t.Error("dropUnfinished() = false, want true")
	}
	if diff := cmp.Diff(testJourney(1), got); diff != "" {
		t.Errorf("loadJourney() diff (-want +got):\n%s", diff)
	}
}
