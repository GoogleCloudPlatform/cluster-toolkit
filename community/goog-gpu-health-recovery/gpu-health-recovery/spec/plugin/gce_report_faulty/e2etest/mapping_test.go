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

// Tests for mapping the request to the report-host-as-faulty payload and
// --fault-reasons behaviors.

package e2etest

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// fallbackWarningRE matches a stderr warning line about the fallback to
// BEHAVIOR_UNSPECIFIED without pinning its exact wording.
var fallbackWarningRE = regexp.MustCompile(`(?i)unspecified|behavior|categor|diagnosis`)

// TestNodeIdentityUnchanged checks that instance_name and zone reach the
// command unchanged, for every shape the format allows.
func TestNodeIdentityUnchanged(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		instance, zone string
	}{
		{name: "one_character", instance: "a", zone: "z"},
		{name: "63_characters", instance: longName(63), zone: longName(63)},
		{name: "digits_and_dashes", instance: "a-1-b--2", zone: "europe-west4-b"},
		{name: "looks_like_a_flag_value", instance: "zone", zone: "immediate"},
		// A qualified zone, as the GCE Metadata Server reports it, is passed
		// on as it is, not shortened.
		{name: "qualified_zone_project_number", instance: instanceName, zone: "projects/123456789/zones/us-central1-a"},
		{name: "qualified_zone_project_id", instance: instanceName, zone: "projects/my-project-1/zones/europe-west4-b"},
		{name: "qualified_zone_longest_zone", instance: instanceName, zone: "projects/p/zones/" + longName(63)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := requestWithoutLog()
			nodeOf(req)[fieldInstanceName] = tc.instance
			nodeOf(req)[fieldZone] = tc.zone

			r := run(t, req)

			c := wantCommand(t, r)
			if c.Instance != tc.instance || c.Zone != tc.zone {
				t.Errorf("command targets instance %q in zone %q, want %q in %q", c.Instance, c.Zone, tc.instance, tc.zone)
			}
		})
	}
}

// TestDescriptionConstants checks that version is "1.1" and plugin_version is
// the semantic version of the binary. --disruption-schedule=IMMEDIATE is
// checked on every run by the harness.
func TestDescriptionConstants(t *testing.T) {
	t.Parallel()

	r := run(t, requestWithoutLog())

	d := wantCommand(t, r).Description
	if *d.Version != "1.1" {
		t.Errorf("version = %q, want %q", *d.Version, "1.1")
	}
	if !pluginVersionRE.MatchString(*d.PluginVersion) {
		t.Errorf("plugin_version = %q, want a semantic version (a match for %s)", *d.PluginVersion, pluginVersionRE)
	}
}

// TestHealthChecksFollowFailures checks that every failure becomes one
// health_checks entry, in request order, with nothing merged, sorted or
// dropped.
func TestHealthChecksFollowFailures(t *testing.T) {
	t.Parallel()
	const (
		gpuA = `{"gpu":{"uuid":"GPU-aaaa"}}`
		gpuB = `{"gpu":{"uuid":"GPU-bbbb"}}`
	)
	tests := []struct {
		name     string
		failures arr
		want     []Check
	}{
		{
			name:     "single",
			failures: arr{failure("gpu_xid_79", nodeTarget, "Xid 79")},
			want:     []Check{{Name: "gpu_xid_79", Target: nodeTarget, ErrorMessage: "Xid 79"}},
		},
		{
			// Not sorted by name or by entity.
			name: "request_order",
			failures: arr{
				failure("zzz_check", gpuB, "z"),
				failure("aaa_check", nodeTarget, "a"),
				failure("mmm_check", gpuA, "m"),
			},
			want: []Check{
				{Name: "zzz_check", Target: gpuB, ErrorMessage: "z"},
				{Name: "aaa_check", Target: nodeTarget, ErrorMessage: "a"},
				{Name: "mmm_check", Target: gpuA, ErrorMessage: "m"},
			},
		},
		{
			// A check that fails on two GPUs gives two entries with the same
			// name.
			name: "same_check_on_two_gpus",
			failures: arr{
				failure("gpu_sensor_throttle", gpuA, "GPU A throttled"),
				failure("gpu_xid_79", nodeTarget, "Xid 79"),
				failure("gpu_sensor_throttle", gpuB, "GPU B throttled"),
			},
			want: []Check{
				{Name: "gpu_sensor_throttle", Target: gpuA, ErrorMessage: "GPU A throttled"},
				{Name: "gpu_xid_79", Target: nodeTarget, ErrorMessage: "Xid 79"},
				{Name: "gpu_sensor_throttle", Target: gpuB, ErrorMessage: "GPU B throttled"},
			},
		},
		{
			name: "identical_entries_kept",
			failures: arr{
				failure("gpu_xid_79", nodeTarget, "Xid 79"),
				failure("gpu_xid_79", nodeTarget, "Xid 79"),
			},
			want: []Check{
				{Name: "gpu_xid_79", Target: nodeTarget, ErrorMessage: "Xid 79"},
				{Name: "gpu_xid_79", Target: nodeTarget, ErrorMessage: "Xid 79"},
			},
		},
		{
			// check_id is copied unchanged: no trimming, no case folding.
			name: "check_id_unchanged",
			failures: arr{
				failure("emergent_maintenance_pending", nodeTarget),
				failure(" Mixed Case.check-ID/7 ", nodeTarget),
			},
			want: []Check{
				{Name: "emergent_maintenance_pending", Target: nodeTarget},
				{Name: " Mixed Case.check-ID/7 ", Target: nodeTarget},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := requestWithoutLog()
			journeyOf(req)[fieldFailures] = tc.failures

			r := run(t, req)

			wantChecks(t, r, tc.want...)
		})
	}
}

// TestTargetCopiedFromEntity checks that target is the failure's entity,
// copied verbatim: every field, including fields the plugin doesn't know, in
// the order received and with numbers spelled as received. Only
// insignificant whitespace is removed.
func TestTargetCopiedFromEntity(t *testing.T) {
	t.Parallel()
	entities := []struct {
		name   string
		entity string
	}{
		{name: "node", entity: `{"node":{}}`},
		{name: "gpu_uuid_only", entity: `{"gpu":{"uuid":"GPU-3333"}}`},
		{name: "gpu_all_fields", entity: `{"gpu":{"bus_id":"0008:06:00","uuid":"GPU-00000000-0000-4000-8000-000000000001","index":3}}`},
		{name: "gpu_index_zero", entity: `{"gpu":{"bus_id":"0000:01:00","uuid":"GPU-0","index":0}}`},
		{name: "gpu_empty_bus_id", entity: `{"gpu":{"bus_id":"","uuid":"GPU-1","index":1}}`},
		{name: "gpu_uuid_and_index", entity: `{"gpu":{"uuid":"GPU-2","index":2}}`},
		{name: "gpu_uuid_and_bus_id", entity: `{"gpu":{"uuid":"GPU-2","bus_id":"0009:06:00"}}`},
		{name: "gpu_large_index", entity: `{"gpu":{"uuid":"GPU-2","index":4294967295}}`},
		{name: "key_order_kept", entity: `{"gpu":{"zzz":1,"uuid":"GPU-2","aaa":2,"index":3,"bus_id":"b"}}`},
		{name: "unknown_gpu_fields", entity: `{"gpu":{"uuid":"GPU-2","serial":"1320","slot":{"riser":2,"lanes":[8,8]},"healthy":false,"note":null}}`},
		{name: "unknown_entity_field", entity: `{"node":{},"cluster":"c1"}`},
		{name: "number_spelling_kept", entity: `{"gpu":{"uuid":"GPU-2","index":3.0,"power_w":1.40e3,"big":12345678901234567890}}`},
		{name: "whitespace_removed", entity: "{ \"gpu\" : {\n\t\"uuid\" : \"GPU 2\" ,\n\t\"index\" : 1\n} }"},
		{name: "quote_and_pipe_in_unknown_field", entity: `{"gpu":{"uuid":"GPU-2","note":"it's a | pipe"}}`},
	}
	for _, tc := range entities {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// The entity is put into the envelope as text, so that it reaches
			// the plugin exactly as written here.
			const placeholder = `"@@ENTITY@@"`
			req := requestWithoutLog()
			journeyOf(req)[fieldFailures] = arr{failure("some_check", placeholder, "m")}
			stdin := strings.Replace(envelope(t, req), placeholder, tc.entity, 1)

			r := runPlugin(t, invocation{stdin: stdin})

			wantChecks(t, r, Check{Name: "some_check", Target: tc.entity, ErrorMessage: "m"})
		})
	}
}

// TestErrorMessageJoinsMessages checks that error_message is every entry of
// messages joined with "; ", and "" when there is none. values never reach
// the description.
func TestErrorMessageJoinsMessages(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// messages is the value, or nil to leave the field out.
		messages any
		want     string
	}{
		{name: "omitted", messages: nil, want: ""},
		{name: "empty_list", messages: arr{}, want: ""},
		{name: "one", messages: arr{"Xid 79: GPU has fallen off the bus"}, want: "Xid 79: GPU has fallen off the bus"},
		{name: "two", messages: arr{"first", "second"}, want: "first; second"},
		{name: "six", messages: arr{"1", "2", "3", "4", "5", "6"}, want: "1; 2; 3; 4; 5; 6"},
		{name: "empty_entries_kept", messages: arr{"first", "", "third"}, want: "first; ; third"},
		{name: "one_empty_entry", messages: arr{""}, want: ""},
		{name: "separator_in_message", messages: arr{"a; b", "c"}, want: "a; b; c"},
		{name: "surrounding_space_kept", messages: arr{" padded ", "\ttabbed"}, want: " padded ; \ttabbed"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := requestWithoutLog()
			f := obj{"check_id": "some_check", "entity": obj{"node": obj{}}, "values": obj{"secret_value": "must-not-leak"}}
			if tc.messages != nil {
				f["messages"] = tc.messages
			}
			journeyOf(req)[fieldFailures] = arr{f}

			r := run(t, req)

			wantChecks(t, r, Check{Name: "some_check", Target: nodeTarget, ErrorMessage: tc.want})
		})
	}
}

// TestRecoveryActionsTaken checks that recovery_actions_taken holds the
// action and timestamp of every action taken, unchanged and in request
// order, and the key is left out when no action was taken.
func TestRecoveryActionsTaken(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// actions is the value, or nil to leave the field out.
		actions any
		want    []Action
	}{
		{name: "omitted", actions: nil, want: nil},
		{name: "empty", actions: arr{}, want: nil},
		{
			name:    "one",
			actions: arr{obj{"attempt": 1, "action": "reboot-os", "timestamp": "2026-10-22T01:15:12Z", "boot_id": "b"}},
			want:    []Action{{Action: "reboot-os", Timestamp: "2026-10-22T01:15:12Z"}},
		},
		{
			// Request order is kept, even when it isn't chronological, and a
			// repeated action is listed each time.
			name: "request_order",
			actions: arr{
				obj{"attempt": 3, "action": "gpu-reset", "timestamp": "2026-10-22T03:00:00Z"},
				obj{"attempt": 1, "action": "reboot-os", "timestamp": "2026-10-22T01:00:00Z"},
				obj{"attempt": 2, "action": "reboot-os", "timestamp": "2026-10-22T02:00:00Z"},
			},
			want: []Action{
				{Action: "gpu-reset", Timestamp: "2026-10-22T03:00:00Z"},
				{Action: "reboot-os", Timestamp: "2026-10-22T01:00:00Z"},
				{Action: "reboot-os", Timestamp: "2026-10-22T02:00:00Z"},
			},
		},
		{
			// Both values only need to be non-empty; the plugin doesn't
			// parse or reformat the timestamp.
			name: "values_unchanged",
			actions: arr{
				obj{"action": "Some Action", "timestamp": "2026-10-22T01:15:12.123456789+02:00"},
				obj{"action": "another", "timestamp": "yesterday"},
			},
			want: []Action{
				{Action: "Some Action", Timestamp: "2026-10-22T01:15:12.123456789+02:00"},
				{Action: "another", Timestamp: "yesterday"},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := requestWithoutLog()
			if tc.actions == nil {
				delete(journeyOf(req), fieldActionsTaken)
			} else {
				journeyOf(req)[fieldActionsTaken] = tc.actions
			}

			r := run(t, req)

			if diff := cmp.Diff(tc.want, actionsOf(wantCommand(t, r))); diff != "" {
				t.Errorf("recovery_actions_taken mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestFailuresAndDiagnosisNotJoined checks that health_checks comes from
// failures alone and the behaviors come from diagnosis alone. A failure
// without a verdict is still reported, and a verdict without a failure
// still contributes its behavior, whatever its id and entity.
func TestFailuresAndDiagnosisNotJoined(t *testing.T) {
	t.Parallel()
	req := requestWithoutLog()
	journey := journeyOf(req)
	journey[fieldFailures] = arr{
		failure("check_without_verdict", gpu3333, "only detected"),
		failure("gpu_xid_79", nodeTarget, "Xid 79"),
	}
	journey[fieldDiagnosis] = arr{
		diagnosed(`{"gpu":{"uuid":"GPU-not-in-failures"}}`, verdict("verdict_without_failure", "SILENT_DATA_CORRUPTION")),
		// Same id as a failing check, on another entity.
		diagnosed(`{"gpu":{"uuid":"GPU-other"}}`, verdict("gpu_xid_79", "PERFORMANCE")),
	}

	r := run(t, req)

	wantChecks(t, r,
		Check{Name: "check_without_verdict", Target: gpu3333, ErrorMessage: "only detected"},
		Check{Name: "gpu_xid_79", Target: nodeTarget, ErrorMessage: "Xid 79"},
	)
	wantBehaviors(t, r, "SILENT_DATA_CORRUPTION", "PERFORMANCE")
}

// TestBehaviors checks that the behaviors are the distinct categories of the
// verdicts, in request order. A supported category is used as is, an
// unrecognized one becomes BEHAVIOR_UNSPECIFIED, and an empty one is ignored
// unless no verdict has a category.
func TestBehaviors(t *testing.T) {
	t.Parallel()
	const (
		perf = "PERFORMANCE"
		sdc  = "SILENT_DATA_CORRUPTION"
		gpu  = "UNRECOVERABLE_GPU_ERROR"
	)
	tests := []struct {
		name       string
		categories []string
		want       []string
	}{
		// Each supported category on its own.
		{name: "performance", categories: []string{perf}, want: []string{perf}},
		{name: "silent_data_corruption", categories: []string{sdc}, want: []string{sdc}},
		{name: "unrecoverable_gpu_error", categories: []string{gpu}, want: []string{gpu}},
		{name: "explicit_unspecified", categories: []string{unspecified}, want: []string{unspecified}},

		// Request order, not sorted.
		{name: "order_kept", categories: []string{gpu, perf, sdc}, want: []string{gpu, perf, sdc}},
		{name: "order_kept_reversed", categories: []string{sdc, perf, gpu}, want: []string{sdc, perf, gpu}},
		{name: "all_four", categories: []string{unspecified, sdc, gpu, perf}, want: []string{unspecified, sdc, gpu, perf}},

		// Distinct, keeping the first occurrence.
		{name: "duplicates", categories: []string{perf, perf, perf}, want: []string{perf}},
		{name: "duplicates_interleaved", categories: []string{perf, gpu, perf, sdc, gpu}, want: []string{perf, gpu, sdc}},

		// An unrecognized category falls back to BEHAVIOR_UNSPECIFIED, in
		// the position of its first occurrence.
		{name: "unrecognized", categories: []string{"HARDWARE_FAULT"}, want: []string{unspecified}},
		{name: "unrecognized_then_known", categories: []string{"HARDWARE_FAULT", perf}, want: []string{unspecified, perf}},
		{name: "known_then_unrecognized", categories: []string{perf, "HARDWARE_FAULT"}, want: []string{perf, unspecified}},
		{name: "two_unrecognized", categories: []string{"HARDWARE_FAULT", gpu, "OTHER_FAULT"}, want: []string{unspecified, gpu}},
		{name: "unrecognized_and_explicit_unspecified", categories: []string{unspecified, "HARDWARE_FAULT", unspecified}, want: []string{unspecified}},
		// Matching is exact.
		{name: "lowercase", categories: []string{"performance"}, want: []string{unspecified}},
		{name: "padded", categories: []string{" PERFORMANCE"}, want: []string{unspecified}},
		{name: "comma_separated_list", categories: []string{"PERFORMANCE,SILENT_DATA_CORRUPTION"}, want: []string{unspecified}},
		{name: "hostile", categories: []string{"X|description={}", "'; touch pwned; '"}, want: []string{unspecified}},

		// Empty categories are ignored when another verdict gives a
		// behavior.
		{name: "empty_ignored", categories: []string{"", perf, ""}, want: []string{perf}},
		{name: "empty_ignored_with_unrecognized", categories: []string{"", "HARDWARE_FAULT"}, want: []string{unspecified}},

		// No category at all.
		{name: "all_empty", categories: []string{"", ""}, want: []string{unspecified}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := requestWithoutLog()
			setCategories(req, tc.categories...)

			r := run(t, req)

			wantBehaviors(t, r, tc.want...)
			// health_checks doesn't depend on the diagnosis.
			wantChecks(t, r, canonicalChecks()...)
		})
	}
}

// TestBehaviorsAcrossEntities checks that the walk is diagnosis[] in request
// order and, within each entry, verdicts[] in request order.
func TestBehaviorsAcrossEntities(t *testing.T) {
	t.Parallel()
	req := requestWithoutLog()
	journeyOf(req)[fieldDiagnosis] = arr{
		diagnosed(gpu3333, verdict("a", "SILENT_DATA_CORRUPTION"), verdict("b", ""), verdict("c", "PERFORMANCE")),
		diagnosed(nodeTarget),
		diagnosed(nodeTarget, verdict("d", "PERFORMANCE"), verdict("e", "UNRECOVERABLE_GPU_ERROR")),
		diagnosed(`{"gpu":{"uuid":"GPU-4444"}}`, verdictWithoutCategory("f"), verdict("g", "SILENT_DATA_CORRUPTION")),
	}

	r := run(t, req)

	wantBehaviors(t, r, "SILENT_DATA_CORRUPTION", "PERFORMANCE", "UNRECOVERABLE_GPU_ERROR")
}

// TestNoCategoryFallsBack checks that with an empty or omitted diagnosis, or
// with no verdict that has a category, the command has the single behavior
// BEHAVIOR_UNSPECIFIED, and stderr has a warning.
func TestNoCategoryFallsBack(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		mutate func(journey obj)
	}{
		{name: "diagnosis_omitted", mutate: func(j obj) { delete(j, fieldDiagnosis) }},
		{name: "diagnosis_null", mutate: func(j obj) { j[fieldDiagnosis] = nil }},
		{name: "diagnosis_empty", mutate: func(j obj) { j[fieldDiagnosis] = arr{} }},
		{name: "no_verdicts", mutate: func(j obj) { j[fieldDiagnosis] = arr{diagnosed(nodeTarget), diagnosed(gpu3333)} }},
		{name: "verdicts_omitted", mutate: func(j obj) { j[fieldDiagnosis] = arr{obj{"entity": obj{"node": obj{}}}} }},
		{name: "categories_omitted", mutate: func(j obj) {
			j[fieldDiagnosis] = arr{diagnosed(nodeTarget, verdictWithoutCategory("gpu_xid_79"), verdictWithoutCategory("other"))}
		}},
		{name: "categories_empty", mutate: func(j obj) {
			j[fieldDiagnosis] = arr{diagnosed(nodeTarget, verdict("gpu_xid_79", ""))}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := requestWithoutLog()
			tc.mutate(journeyOf(req))

			r := run(t, req)

			wantBehaviors(t, r, unspecified)
			wantChecks(t, r, canonicalChecks()...)
			if !fallbackWarningRE.Match(r.stderr) {
				t.Errorf("stderr has no warning about the fallback (no match for %s)\nstderr: %.4000s", fallbackWarningRE, r.stderr)
			}
		})
	}
}

// TestUnrecognizedCategoryWarning checks that an unrecognized category logs a
// warning to stderr that names the category and the verdict's id, which is
// the only use of the id.
func TestUnrecognizedCategoryWarning(t *testing.T) {
	t.Parallel()
	req := requestWithoutLog()
	journeyOf(req)[fieldDiagnosis] = arr{
		diagnosed(nodeTarget, verdict("gpu_xid_79", "UNRECOVERABLE_GPU_ERROR"), verdict("my_odd_verdict", "HARDWARE_FAULT")),
		diagnosed(gpu3333, verdict("another_odd_verdict", "THERMAL")),
	}

	r := run(t, req)

	wantBehaviors(t, r, "UNRECOVERABLE_GPU_ERROR", unspecified)
	wantStderrContains(t, r, "HARDWARE_FAULT", "my_odd_verdict", "THERMAL", "another_odd_verdict")
}

// TestVerdictWithoutID checks that although the request schema requires a
// verdict's id, the plugin doesn't. The id is used only in warnings, so a
// verdict with a missing or empty id still contributes its category, and an
// unrecognized category on such a verdict still falls back with a warning
// that names the category.
func TestVerdictWithoutID(t *testing.T) {
	t.Parallel()
	req := requestWithoutLog()
	journeyOf(req)[fieldDiagnosis] = arr{
		diagnosed(nodeTarget, obj{"category": "PERFORMANCE"}, obj{"id": "", "category": "SILENT_DATA_CORRUPTION"}),
		diagnosed(gpu3333, obj{"category": "HARDWARE_FAULT"}, obj{}, obj{"id": ""}),
	}

	r := run(t, req)

	wantBehaviors(t, r, "PERFORMANCE", "SILENT_DATA_CORRUPTION", unspecified)
	wantChecks(t, r, canonicalChecks()...)
	wantStderrContains(t, r, "HARDWARE_FAULT")
}

// TestManyBehaviorsOneDescription checks that only the first --fault-reasons
// carries the description; the others are behavior=<BEHAVIOR> alone. The
// harness checks the shape on every run, so this checks that the description
// is the same with one behavior or four.
func TestManyBehaviorsOneDescription(t *testing.T) {
	t.Parallel()
	one := requestWithoutLog()
	setCategories(one, "PERFORMANCE")
	four := requestWithoutLog()
	setCategories(four, "PERFORMANCE", "SILENT_DATA_CORRUPTION", "UNRECOVERABLE_GPU_ERROR", unspecified)

	oneRun, fourRun := run(t, one), run(t, four)

	wantBehaviors(t, fourRun, "PERFORMANCE", "SILENT_DATA_CORRUPTION", "UNRECOVERABLE_GPU_ERROR", unspecified)
	if got, want := wantCommand(t, fourRun).RawDescription, wantCommand(t, oneRun).RawDescription; got != want {
		t.Errorf("description depends on the number of behaviors\none behavior:   %s\nfour behaviors: %s", want, got)
	}
	wantArgs := fmt.Sprint([]string{
		"--fault-reasons=behavior=SILENT_DATA_CORRUPTION",
		"--fault-reasons=behavior=UNRECOVERABLE_GPU_ERROR",
		"--fault-reasons=behavior=" + unspecified,
	})
	if got := fmt.Sprint(fourRun.cmd.Argv[8:]); got != wantArgs {
		t.Errorf("arguments after the first --fault-reasons = %s, want %s", got, wantArgs)
	}
}
