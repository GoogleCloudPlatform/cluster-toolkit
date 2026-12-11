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
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

// History files of the open journey. They live in <state-dir>/journey, so
// archiving the journey is one rename.
const (
	detectionFile  = "detection_history.json"
	diagnosticFile = "diagnostic_history.json"
	recoveryFile   = "recovery_history.json"
	validationFile = "validation_history.json"
)

// historySchemaVersion is the schema_version of every history file. Bump it
// when a field is removed, renamed, or changes meaning.
const historySchemaVersion uint32 = 1

type stateDir string

func (d stateDir) lock() (func(), error) {
	if d == "" {
		return nil, errors.New("state directory is not set")
	}
	if err := os.MkdirAll(string(d), 0o700); err != nil {
		return nil, err
	}
	// O_NOFOLLOW, so a planted symlink can't point the lock file elsewhere.
	f, err := os.OpenFile(filepath.Join(string(d), "lock"), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("locking %s: %w", f.Name(), err)
	}
	return func() { _ = f.Close() }, nil
}

type historyFile struct {
	name string
	v    any
}

func (j *Journey) files() []historyFile {
	return []historyFile{
		{detectionFile, j.Detection},
		{diagnosticFile, j.Diagnostic},
		{recoveryFile, j.Recovery},
		{validationFile, j.Validation},
	}
}

func newJourney(id string) *Journey {
	// Empty slices, not nil, so new files show "runs": [].
	return &Journey{
		JourneyID:  id,
		Detection:  &DetectionHistory{SchemaVersion: historySchemaVersion, JourneyID: id, Runs: []DetectionRun{}},
		Diagnostic: &DiagnosticHistory{SchemaVersion: historySchemaVersion, JourneyID: id, Runs: []DiagnosticRun{}},
		Recovery:   &RecoveryHistory{SchemaVersion: historySchemaVersion, JourneyID: id, Runs: []RecoveryRun{}},
		Validation: &ValidationHistory{SchemaVersion: historySchemaVersion, JourneyID: id, Runs: []ValidationRun{}},
	}
}

// badStateError means the journey files can't be used. A new run archives them
// and starts over; a resume leaves them untouched and fails.
type badStateError struct {
	journeyID string // First valid journey_id in the files, for the archive name. May be empty.
	reason    string
}

func (e *badStateError) Error() string { return e.reason }

func (d stateDir) startJourney() (*Journey, error) {
	j := newJourney(newJourneyID())
	if err := os.Mkdir(d.journeyDir(), 0o700); err != nil {
		return nil, err
	}
	if err := syncDir(string(d)); err != nil {
		return nil, err
	}
	if err := d.saveAll(j); err != nil {
		return nil, err
	}
	return j, nil
}

func (d stateDir) saveAll(j *Journey) error {
	for _, f := range j.files() {
		if err := d.save(f.name, f.v); err != nil {
			return err
		}
	}
	return nil
}

// loadJourney reads the open journey. It returns nil if there is none, and a
// *badStateError if a file can't be read or parsed, or has an unknown
// schema_version or a different journey_id.
func (d stateDir) loadJourney() (*Journey, error) {
	// Lstat, so a dangling or looping symlink is bad state, not "no journey".
	_, err := os.Lstat(d.journeyDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	j := newJourney("") // Filled in from the files below.
	bad := func(format string, args ...any) error {
		return &badStateError{journeyID: d.anyJourneyID(), reason: fmt.Sprintf(format, args...)}
	}
	for i, f := range j.files() {
		// Any read error counts, so a bad file can't fail every run.
		b, err := os.ReadFile(filepath.Join(d.journeyDir(), f.name))
		if err != nil {
			return nil, bad("reading %s: %v", f.name, err)
		}
		var h struct {
			SchemaVersion uint32 `json:"schema_version"`
			JourneyID     string `json:"journey_id"`
		}
		if err := json.Unmarshal(b, &h); err != nil {
			return nil, bad("decoding %s: %v", f.name, err)
		}
		if i == 0 {
			j.JourneyID = h.JourneyID
			// Otherwise files that all have an empty ID would match each other.
			if !journeyIDPattern.MatchString(j.JourneyID) {
				return nil, bad("%s has journey_id %q, want a UUID", f.name, j.JourneyID)
			}
		}
		if h.SchemaVersion != historySchemaVersion {
			return nil, bad("%s has unknown schema_version %d", f.name, h.SchemaVersion)
		}
		if h.JourneyID != j.JourneyID {
			return nil, bad("%s has journey_id %q, want %q", f.name, h.JourneyID, j.JourneyID)
		}
		if err := json.Unmarshal(b, f.v); err != nil {
			return nil, bad("decoding %s: %v", f.name, err)
		}
	}
	return j, nil
}

// dropUnfinished drops the runs of an attempt that stopped before saving its
// report, and reports whether there were any.
func (j *Journey) dropUnfinished() bool {
	done := j.lastAttempt()
	n := len(j.Detection.Runs) + len(j.Diagnostic.Runs) + len(j.Recovery.Runs)
	j.Detection.Runs = dropAfter(j.Detection.Runs, done, func(r DetectionRun) uint32 { return r.Attempt })
	j.Diagnostic.Runs = dropAfter(j.Diagnostic.Runs, done, func(r DiagnosticRun) uint32 { return r.Attempt })
	j.Recovery.Runs = dropAfter(j.Recovery.Runs, done, func(r RecoveryRun) uint32 { return r.Attempt })
	return len(j.Detection.Runs)+len(j.Diagnostic.Runs)+len(j.Recovery.Runs) != n
}

// anyJourneyID returns the first valid journey_id in the open journey's files,
// so an unusable journey is still archived under its ID.
func (d stateDir) anyJourneyID() string {
	for _, f := range newJourney("").files() {
		b, err := os.ReadFile(filepath.Join(d.journeyDir(), f.name))
		if err != nil {
			continue
		}
		var h struct {
			JourneyID string `json:"journey_id"`
		}
		if json.Unmarshal(b, &h) == nil && journeyIDPattern.MatchString(h.JourneyID) {
			return h.JourneyID
		}
	}
	return ""
}

func (j *Journey) lastAttempt() uint32 {
	if n := len(j.Validation.Runs); n > 0 {
		return j.Validation.Runs[n-1].Attempt
	}
	return 0
}

// dropAfter drops the runs after attempt done. Runs are in attempt order.
func dropAfter[R any](runs []R, done uint32, attempt func(R) uint32) []R {
	for len(runs) > 0 && attempt(runs[len(runs)-1]) > done {
		runs = runs[:len(runs)-1]
	}
	return runs
}

func (d stateDir) save(name string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(d.journeyDir(), name), append(b, '\n')); err != nil {
		return fmt.Errorf("saving %s: %w", name, err)
	}
	return nil
}

// archive moves the open journey to archive/<journeyID>, or to
// archive/<journeyID>.N if that name is taken. Nothing is deleted.
func (d stateDir) archive(journeyID string) error {
	dir := filepath.Join(string(d), "archive")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if !journeyIDPattern.MatchString(journeyID) { // Keep paths inside archive/.
		journeyID = "unknown"
	}
	base := filepath.Join(dir, journeyID)
	dst := base
	for n := 1; ; n++ {
		_, err := os.Lstat(dst)
		if errors.Is(err, fs.ErrNotExist) {
			break
		}
		if err != nil {
			return err
		}
		dst = fmt.Sprintf("%s.%d", base, n)
	}
	if err := os.Rename(d.journeyDir(), dst); err != nil {
		return err
	}
	if err := syncDir(dir); err != nil {
		return err
	}
	return syncDir(string(d))
}

func (d stateDir) journeyDir() string {
	return filepath.Join(string(d), "journey")
}

var journeyIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func newJourneyID() string {
	var b [16]byte
	rand.Read(b[:])         // Never returns an error.
	b[6] = b[6]&0x0f | 0x40 // Version 4.
	b[8] = b[8]&0x3f | 0x80 // Variant bits from RFC 9562.
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// writeFileAtomic writes path via a synced temp file and directory sync so a
// crash leaves either the old file or the new one.
func writeFileAtomic(path string, data []byte) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// syncDir flushes a directory, so renames in it survive a crash.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

const bootIDFile = "/proc/sys/kernel/random/boot_id"

func readBootID(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}
