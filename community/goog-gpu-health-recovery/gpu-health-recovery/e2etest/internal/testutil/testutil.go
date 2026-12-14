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

// Package testutil holds constants and helpers shared by the journey and CLI
// end-to-end test packages.
package testutil

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/engine"

	"github.com/google/go-cmp/cmp"
	"github.com/santhosh-tekuri/jsonschema/v5"
)

// Recovery action IDs from the shipped health_recovery_spec.yaml.
const (
	ActionEM     = "approve-emergent-maintenance"
	ActionReboot = "reboot-os"
	ActionRnR    = "report-faulty-host"
)

// SpecFile is the shipped HealthRecoverySpec path under the
// module root.
const SpecFile = "spec/config/health_recovery_spec.yaml"

// ReportSchema is the path of the SummaryReport schema under the
// module root.
const ReportSchema = "spec/schema/summary_report.v1.schema.json"

// TerminalMessage is the customer_message template for a
// TERMINAL_ESCALATION guide, with its placeholder.
const TerminalMessage = "Unrecoverable fault detected (<checks and targets>). Follow these steps: " +
	"(1) Drain the node and move workloads off this instance. " +
	"(2) Run the command listed in 'recovery_command' field. " +
	"(3) After the issue is resolved, " +
	"run 'sudo gpu-health-recovery run' again with the same flags as this run, " +
	"without --resume-after-recovery."

// RootPath returns the path of rel, a file under the module root two
// directories above the e2etest/journey and e2etest/cli packages.
func RootPath(rel string) string {
	return filepath.Join("..", "..", rel)
}

// CompileSchema reads and compiles the JSON Schema at rel under the
// module root using Draft 2020-12.
func CompileSchema(t *testing.T, rel string) *jsonschema.Schema {
	t.Helper()
	data, err := os.ReadFile(RootPath(rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	c := jsonschema.NewCompiler()
	c.Draft = jsonschema.Draft2020
	url := "file:///" + rel
	if err := c.AddResource(url, bytes.NewReader(data)); err != nil {
		t.Fatalf("add schema %s: %v", rel, err)
	}
	s, err := c.Compile(url)
	if err != nil {
		t.Fatalf("compile schema %s: %v", rel, err)
	}
	return s
}

// ReadJourney reads the four history files of the journey in dir, and checks
// that they all carry the same journey_id.
func ReadJourney(t *testing.T, dir string) *engine.Journey {
	t.Helper()
	j := &engine.Journey{
		Detection:  &engine.DetectionHistory{},
		Diagnostic: &engine.DiagnosticHistory{},
		Recovery:   &engine.RecoveryHistory{},
		Validation: &engine.ValidationHistory{},
	}
	files := map[string]any{
		"detection_history.json":  j.Detection,
		"diagnostic_history.json": j.Diagnostic,
		"recovery_history.json":   j.Recovery,
		"validation_history.json": j.Validation,
	}
	for name, v := range files {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if err := json.Unmarshal(raw, v); err != nil {
			t.Fatalf("unmarshal %s: %v\nraw: %s", name, err, raw)
		}
	}
	// Each of the four history files carries the journey's journey_id, and
	// the orchestrator treats a journey whose files have mismatched journey
	// IDs as unusable.
	ids := map[string]string{
		"detection_history.json":  j.Detection.JourneyID,
		"diagnostic_history.json": j.Diagnostic.JourneyID,
		"recovery_history.json":   j.Recovery.JourneyID,
		"validation_history.json": j.Validation.JourneyID,
	}
	want := make(map[string]string)
	for name := range ids {
		want[name] = j.Detection.JourneyID
	}
	if diff := cmp.Diff(want, ids); diff != "" {
		t.Errorf("history files in %s carry different journey_id values (-detection_history.json's +each file's):\n%s", dir, diff)
	}
	j.JourneyID = j.Detection.JourneyID
	return j
}

// ListDir returns the names in dir, sorted, or nil if dir doesn't exist.
func ListDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read directory %s: %v", dir, err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}
