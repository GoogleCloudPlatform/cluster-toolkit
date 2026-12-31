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

// Package config_test checks the content of the shipped HealthRecoverySpec,
// health_recovery_spec.yaml: it validates against the spec schema in
// spec/schema, it registers the expected tests, recovery actions and recovery
// ladders, and every check is attributed and mapped. It reads the YAML on its
// own and does not import the engine; that the engine accepts this spec is
// tested in e2etest.
package config_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/santhosh-tekuri/jsonschema/v5"
	"gopkg.in/yaml.v3"
)

// Paths relative to the gpu-health-recovery module root.
const (
	shippedSpecFile = "spec/config/health_recovery_spec.yaml"
	specSchemaFile  = "spec/schema/health_recovery_spec.v1alpha1.schema.json"
)

// The parts of a HealthRecoverySpec these tests read.
type (
	healthRecoverySpec struct {
		APIVersion             string               `yaml:"apiVersion"`
		Kind                   string               `yaml:"kind"`
		Metadata               specMetadata         `yaml:"metadata"`
		TestRegistry           []testSpec           `yaml:"testRegistry"`
		TestSuites             []testSuite          `yaml:"testSuites"`
		AttributionRules       []attributionRule    `yaml:"attributionRules"`
		RecoveryActionRegistry []recoveryActionSpec `yaml:"recoveryActionRegistry"`
		VerdictMappings        []verdictMapping     `yaml:"verdictMappings"`
	}
	specMetadata struct {
		Name           string   `yaml:"name"`
		SpecVersion    int      `yaml:"specVersion"`
		TargetPlatform []string `yaml:"targetPlatform"`
	}
	testSpec struct {
		ID     string `yaml:"id"`
		Plugin string `yaml:"plugin"`
		Checks []struct {
			ID       string `yaml:"id"`
			Criteria []struct {
				ID              string `yaml:"id"`
				Operator        string `yaml:"operator"`
				ValueByPlatform []struct {
					Platform string `yaml:"platform"`
					Value    int    `yaml:"value"`
				} `yaml:"valueByPlatform"`
			} `yaml:"criteria"`
		} `yaml:"checks"`
	}
	testSuite struct {
		ID    string   `yaml:"id"`
		Tests []string `yaml:"tests"`
	}
	attributionRule struct {
		CheckID string `yaml:"checkId"`
		Verdict string `yaml:"verdict"`
	}
	recoveryActionSpec struct {
		ID                    string   `yaml:"id"`
		Priority              int      `yaml:"priority"`
		ApplicableEntity      string   `yaml:"applicableEntity"`
		Plugin                string   `yaml:"plugin"`
		Args                  []string `yaml:"args"`
		Lifecycle             string   `yaml:"lifecycle"`
		RequireJourneyContext bool     `yaml:"requireJourneyContext"`
	}
	verdictMapping struct {
		Verdict         string   `yaml:"verdict"`
		Category        string   `yaml:"category"`
		RecoveryActions []string `yaml:"recoveryActions"`
		ValidationSuite string   `yaml:"validationSuite"`
	}
)

// path returns the path of rel relative to the repository root.
func path(rel string) string {
	return filepath.Join("..", "..", rel)
}

func read(t *testing.T, rel string) []byte {
	t.Helper()
	data, err := os.ReadFile(path(rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return data
}

func loadShippedSpec(t *testing.T) *healthRecoverySpec {
	t.Helper()
	var spec healthRecoverySpec
	if err := yaml.Unmarshal(read(t, shippedSpecFile), &spec); err != nil {
		t.Fatalf("parse %s: %v", shippedSpecFile, err)
	}
	return &spec
}

func TestShippedSpecPassesSchema(t *testing.T) {
	var doc any
	if err := yaml.Unmarshal(read(t, shippedSpecFile), &doc); err != nil {
		t.Fatalf("parse %s: %v", shippedSpecFile, err)
	}
	j, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("convert %s to JSON: %v", shippedSpecFile, err)
	}
	dec := json.NewDecoder(bytes.NewReader(j))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("decode %s as JSON: %v", shippedSpecFile, err)
	}

	c := jsonschema.NewCompiler()
	c.Draft = jsonschema.Draft2020
	const url = "file:///schemas/health_recovery_spec.v1alpha1.schema.json"
	if err := c.AddResource(url, bytes.NewReader(read(t, specSchemaFile))); err != nil {
		t.Fatalf("add %s: %v", specSchemaFile, err)
	}
	schema, err := c.Compile(url)
	if err != nil {
		t.Fatalf("compile %s: %v", specSchemaFile, err)
	}
	if err := schema.Validate(v); err != nil {
		t.Errorf("%s fails %s: %v", shippedSpecFile, specSchemaFile, err)
	}
}

func TestShippedSpecContent(t *testing.T) {
	spec := loadShippedSpec(t)

	if spec.APIVersion != "healthrecovery.cloud.google.com/v1alpha1" || spec.Kind != "HealthRecoverySpec" {
		t.Errorf("apiVersion, kind = %q, %q, want %q, %q", spec.APIVersion, spec.Kind, "healthrecovery.cloud.google.com/v1alpha1", "HealthRecoverySpec")
	}

	wantMeta := specMetadata{
		Name:           "gpu-health-recovery-spec",
		SpecVersion:    2,
		TargetPlatform: []string{"gb200", "gb300", "vr"},
	}
	if diff := cmp.Diff(wantMeta, spec.Metadata); diff != "" {
		t.Errorf("metadata diff (-want +got):\n%s", diff)
	}

	wantSuites := []testSuite{{ID: "passive-suite", Tests: []string{"emergent-maintenance-check", "dsx-hv-passive-check"}}}
	if diff := cmp.Diff(wantSuites, spec.TestSuites); diff != "" {
		t.Errorf("testSuites diff (-want +got):\n%s", diff)
	}

	wantActions := []recoveryActionSpec{
		{
			ID:               "approve-emergent-maintenance",
			Priority:         0,
			ApplicableEntity: "NODE",
			Plugin:           "gce-emergent-maintenance-plugin",
			Args:             []string{"execute"},
			Lifecycle:        "TERMINAL_ESCALATION",
		},
		{
			ID:                    "report-faulty-host",
			Priority:              1,
			ApplicableEntity:      "NODE",
			Plugin:                "gce-report-faulty-plugin",
			Lifecycle:             "TERMINAL_ESCALATION",
			RequireJourneyContext: true,
		},
		{
			ID:               "reboot-os",
			Priority:         2,
			ApplicableEntity: "NODE",
			Plugin:           "linux-os-reboot-plugin",
			Lifecycle:        "RESUME_AFTER_ACTION",
		},
		{
			ID:               "hold-node",
			Priority:         3,
			ApplicableEntity: "NODE",
			Plugin:           "hold-node-plugin",
			Lifecycle:        "TERMINAL_ESCALATION",
		},
	}
	if diff := cmp.Diff(wantActions, spec.RecoveryActionRegistry); diff != "" {
		t.Errorf("recoveryActionRegistry diff (-want +got):\n%s", diff)
	}

	checkShippedVerdictMappings(t, spec.VerdictMappings)
}

func checkShippedVerdictMappings(t *testing.T, verdictMappings []verdictMapping) {
	t.Helper()
	// 1 GCE Emergent Maintenance check + the 58 dsx-hv-passive-check checks: one
	// verdict per check that attributionRules can produce.
	const wantVerdictCount = 59
	if len(verdictMappings) != wantVerdictCount {
		t.Errorf("len(verdictMappings) = %d, want %d", len(verdictMappings), wantVerdictCount)
	}
	mappings := map[string]verdictMapping{}
	for _, m := range verdictMappings {
		if _, dup := mappings[m.Verdict]; dup {
			t.Errorf("verdict %q is mapped more than once", m.Verdict)
		}
		mappings[m.Verdict] = m
	}

	spotChecks := []verdictMapping{
		{
			Verdict:         "emergent_maintenance_pending",
			RecoveryActions: []string{"approve-emergent-maintenance"},
			ValidationSuite: "passive-suite",
		},
		{
			Verdict:         "gpu_xid_79",
			Category:        "UNRECOVERABLE_GPU_ERROR",
			RecoveryActions: []string{"reboot-os", "report-faulty-host"},
			ValidationSuite: "passive-suite",
		},
		{
			Verdict:         "gpu_xid_48",
			Category:        "UNRECOVERABLE_GPU_ERROR",
			RecoveryActions: []string{"reboot-os", "report-faulty-host"},
			ValidationSuite: "passive-suite",
		},
		{
			Verdict:         "gpu_xid_142",
			Category:        "UNRECOVERABLE_GPU_ERROR",
			RecoveryActions: []string{"report-faulty-host"},
			ValidationSuite: "passive-suite",
		},
		{
			Verdict:         "gpu_xid_144",
			Category:        "UNRECOVERABLE_GPU_ERROR",
			RecoveryActions: []string{"reboot-os", "report-faulty-host"},
			ValidationSuite: "passive-suite",
		},
		{
			Verdict:         "nvlink_fabric_health",
			Category:        "BEHAVIOR_UNSPECIFIED",
			RecoveryActions: []string{"reboot-os", "hold-node"},
			ValidationSuite: "passive-suite",
		},
		{
			Verdict:         "nvlink_bandwidth_count_speed",
			Category:        "PERFORMANCE",
			RecoveryActions: []string{"reboot-os", "report-faulty-host"},
			ValidationSuite: "passive-suite",
		},
		{
			Verdict:         "gpu_sensor_throttle",
			Category:        "PERFORMANCE",
			RecoveryActions: []string{"reboot-os", "report-faulty-host"},
			ValidationSuite: "passive-suite",
		},
		{
			Verdict:         "cpu_count",
			Category:        "BEHAVIOR_UNSPECIFIED",
			RecoveryActions: []string{"reboot-os", "report-faulty-host"},
			ValidationSuite: "passive-suite",
		},
		{
			Verdict:         "numa_node_count",
			Category:        "BEHAVIOR_UNSPECIFIED",
			RecoveryActions: []string{"reboot-os", "report-faulty-host"},
			ValidationSuite: "passive-suite",
		},
		{
			Verdict:         "gpu_count",
			Category:        "UNRECOVERABLE_GPU_ERROR",
			RecoveryActions: []string{"reboot-os", "report-faulty-host"},
			ValidationSuite: "passive-suite",
		},
		{
			Verdict:         "rdma_linkflap_fatal",
			Category:        "BEHAVIOR_UNSPECIFIED",
			RecoveryActions: []string{"reboot-os", "report-faulty-host"},
			ValidationSuite: "passive-suite",
		},
	}
	for _, want := range spotChecks {
		got, ok := mappings[want.Verdict]
		if !ok {
			t.Errorf("verdict %q has no mapping", want.Verdict)
			continue
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("verdictMappings[%q] diff (-want +got):\n%s", want.Verdict, diff)
		}
	}
	// Verdicts that no registered check produces have no mapping, including
	// catalog XIDs outside the dsx-hv-passive-check allowlist.
	for _, unmapped := range []string{"unknown", "gpu_xid_13", "gpu_xid_45", "gpu_xid_78", "gpu_xid_149_26", "gpu_xid_149_28", "gpu_xid_informational", "gpu_xid_unknown", "gpu_compute_apps"} {
		if got, ok := mappings[unmapped]; ok {
			t.Errorf("verdict %q is mapped (%+v), want no mapping", unmapped, got)
		}
	}
}

// TestShippedSpecPerPlatformThresholds pins the thresholds that differ by
// platform: the criteria that have them, their operator, and the value for
// every target platform. They are health-validation's per-architecture
// thresholds for GB200, GB300 and VR.
func TestShippedSpecPerPlatformThresholds(t *testing.T) {
	spec := loadShippedSpec(t)
	want := map[string]map[string]int{
		"crit-numa-node-count":                                   {"gb200": 34, "gb300": 34, "vr": 36},
		"crit-gpu-average-power-draw-above-max":                  {"gb200": 1500, "gb300": 1500, "vr": 2300},
		"crit-gpu-power-limit-power-limit-w":                     {"gb200": 1200, "gb300": 1400, "vr": 2300},
		"crit-gpu-power-limit-enforced-power-limit-w":            {"gb200": 1200, "gb300": 1400, "vr": 2300},
		"crit-gpu-performance-state-max":                         {"gb200": 0, "gb300": 0, "vr": 5},
		"crit-nvlink-bandwidth-count-speed-link-count":           {"gb200": 18, "gb300": 18, "vr": 36},
		"crit-nvlink-bandwidth-count-speed-speed-mbytes-per-sec": {"gb200": 53125, "gb300": 53125, "vr": 41000},
	}
	// The NVLink speed is a minimum: a faster link passes.
	wantOperators := map[string]string{
		"crit-numa-node-count":                                   "EQUAL",
		"crit-gpu-average-power-draw-above-max":                  "LESS_THAN_OR_EQUAL",
		"crit-gpu-power-limit-power-limit-w":                     "EQUAL",
		"crit-gpu-power-limit-enforced-power-limit-w":            "EQUAL",
		"crit-gpu-performance-state-max":                         "LESS_THAN_OR_EQUAL",
		"crit-nvlink-bandwidth-count-speed-link-count":           "EQUAL",
		"crit-nvlink-bandwidth-count-speed-speed-mbytes-per-sec": "GREATER_THAN_OR_EQUAL",
	}
	got := map[string]map[string]int{}
	gotOperators := map[string]string{}
	for _, ts := range spec.TestRegistry {
		for _, c := range ts.Checks {
			for _, cr := range c.Criteria {
				if len(cr.ValueByPlatform) == 0 {
					continue
				}
				values := map[string]int{}
				for _, v := range cr.ValueByPlatform {
					if _, dup := values[v.Platform]; dup {
						t.Errorf("criterion %q lists platform %q more than once", cr.ID, v.Platform)
					}
					values[v.Platform] = v.Value
				}
				got[cr.ID] = values
				gotOperators[cr.ID] = cr.Operator
			}
		}
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("per-platform thresholds diff (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(wantOperators, gotOperators); diff != "" {
		t.Errorf("per-platform threshold operators diff (-want +got):\n%s", diff)
	}
}

func TestShippedSpecChecksAreAttributedAndMapped(t *testing.T) {
	spec := loadShippedSpec(t)

	rules := map[string]attributionRule{}
	for _, r := range spec.AttributionRules {
		if _, dup := rules[r.CheckID]; dup {
			t.Errorf("check %q has more than one attribution rule", r.CheckID)
		}
		rules[r.CheckID] = r
	}
	mapped := map[string]bool{}
	for _, m := range spec.VerdictMappings {
		mapped[m.Verdict] = true
	}

	type size struct{ Checks, Criteria int }
	gotSizes := map[string]size{}
	checks := map[string]bool{}
	for _, ts := range spec.TestRegistry {
		s := size{Checks: len(ts.Checks)}
		for _, c := range ts.Checks {
			checks[c.ID] = true
			s.Criteria += len(c.Criteria)
			// The verdict of a failing check is its check ID.
			want := attributionRule{CheckID: c.ID, Verdict: c.ID}
			if got, ok := rules[c.ID]; !ok || got != want {
				t.Errorf("attribution rule for %q = (%+v, %t), want (%+v, true)", c.ID, got, ok, want)
			}
			if !mapped[c.ID] {
				t.Errorf("check %q has no verdict mapping, want a mapping for every check", c.ID)
			}
		}
		gotSizes[ts.ID] = s
	}
	wantSizes := map[string]size{
		"emergent-maintenance-check": {Checks: 1, Criteria: 1},
		"dsx-hv-passive-check":       {Checks: 58, Criteria: 78},
	}
	if diff := cmp.Diff(wantSizes, gotSizes); diff != "" {
		t.Errorf("testRegistry sizes diff (-want +got):\n%s", diff)
	}

	// One rule per check, and none for anything else.
	if len(spec.AttributionRules) != 59 {
		t.Errorf("len(attributionRules) = %d, want 59", len(spec.AttributionRules))
	}
	for id := range rules {
		if !checks[id] {
			t.Errorf("attribution rule for %q, which is not a registered check", id)
		}
	}
}
