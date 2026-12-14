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

package engine_test

import (
	"context"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/engine"

	"github.com/google/go-cmp/cmp"
)

// diagnosticCase is one Diagnostic test case.
type diagnosticCase struct {
	name string
	// prior is sent to the same engine before input; its outcomes are not
	// asserted.
	prior []engine.DetectionResult
	input engine.DetectionResult
	want  diagnosticWant
}

// newDiagnostic returns a Diagnostic engine built from the fixture spec.
func newDiagnostic(t *testing.T) *engine.Diagnostic {
	t.Helper()
	return engine.NewDiagnostic(diagFixtureSpec(t))
}

// runDiagnosticCases runs each row as a subtest on its own engine.
func runDiagnosticCases(t *testing.T, cases []diagnosticCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.want.isError == (len(tc.want.verdicts) > 0) {
				t.Fatalf("bad test case: want must be either an error or a non-empty verdict list, got %+v", tc.want)
			}
			ctx := context.Background()
			d := newDiagnostic(t)
			for _, p := range tc.prior {
				_, _ = d.Attribute(ctx, engine.DiagnosticRequest{DetectionResult: p})
			}

			req := engine.DiagnosticRequest{DetectionResult: tc.input}
			before := cloneDetectionResult(tc.input)
			got, err := d.Attribute(ctx, req)

			// Input not changed.
			if diff := cmp.Diff(before, req.DetectionResult); diff != "" {
				t.Errorf("Attribute() changed its input (-before +after):\n%s", diff)
			}

			// Check the first output before the second call, so a reused result
			// can't hide a wrong first output.
			checkDiagnosticOutput(t, "first call", before, got, err, tc.want)

			// Same request again: same result, and an error both times or neither.
			again, errAgain := d.Attribute(ctx, req)
			checkDiagnosticOutput(t, "second call", before, again, errAgain, tc.want)
			if (err == nil) != (errAgain == nil) {
				t.Errorf("Attribute() error on first call = %v, on second call = %v, want the same", err, errAgain)
			}
			if diff := cmp.Diff(got, again); diff != "" {
				t.Errorf("Attribute() result differs between two calls with the same request (-first +second):\n%s", diff)
			}
		})
	}
}

// checkDiagnosticOutput checks one Attribute output: the rules every row
// shares, then the row's expected output.
func checkDiagnosticOutput(t *testing.T, call string, input engine.DetectionResult, got *engine.DiagnosticResult, err error, want diagnosticWant) {
	t.Helper()
	// Exactly one of result and error is nil.
	if (got == nil) == (err == nil) {
		t.Errorf("Attribute() on %s = (%+v, %v), want exactly one of result and error to be nil", call, got, err)
	}
	if got != nil {
		checkVerdictShape(t, got.Verdicts)
		checkFailuresLists(t, got.Verdicts)
		checkVerdictOrder(t, input, got.Verdicts)
	}

	// The row's expected output.
	if want.isError {
		if err == nil {
			t.Errorf("Attribute() on %s error = nil, want an error", call)
		}
		if got != nil {
			t.Errorf("Attribute() on %s result = %+v, want nil", call, got)
		}
		return
	}
	if err != nil {
		t.Errorf("Attribute() on %s unexpected error: %v", call, err)
	}
	if got == nil {
		t.Errorf("Attribute() on %s result = nil, want %+v", call, want.verdicts)
		return
	}
	if diff := cmp.Diff(engine.DiagnosticResult{Verdicts: want.verdicts}, *got); diff != "" {
		t.Errorf("Attribute() on %s result diff (-want +got):\n%s", call, diff)
	}
}

// checkVerdictShape checks that each verdict has exactly one of Node or GPU
// and a non-empty Failures list, and that no two verdicts share a target.
func checkVerdictShape(t *testing.T, verdicts []engine.DiagnosisVerdict) {
	t.Helper()
	seen := map[string]int{}
	for i, v := range verdicts {
		hasNode, hasGPU := v.Target.Node != nil, v.Target.GPU != nil
		if len(v.Failures) == 0 {
			t.Errorf("Verdicts[%d].Failures is empty, want at least one verdict", i)
		}
		if hasNode == hasGPU {
			t.Errorf("Verdicts[%d].Target = %+v, want exactly one of Node or GPU set", i, v.Target)
			continue
		}
		key := "node"
		if hasGPU {
			key = "gpu " + v.Target.GPU.UUID
		}
		if first, ok := seen[key]; ok {
			t.Errorf("Verdicts[%d] and Verdicts[%d] share the target %q, want one verdict per target", first, i, key)
			continue
		}
		seen[key] = i
	}
}

// checkFailuresLists checks that each Failures list is unique and sorted.
func checkFailuresLists(t *testing.T, verdicts []engine.DiagnosisVerdict) {
	t.Helper()
	for i, v := range verdicts {
		for j := 1; j < len(v.Failures); j++ {
			if v.Failures[j-1] >= v.Failures[j] {
				t.Errorf("Verdicts[%d].Failures = %q, want unique names in ascending byte order (%q is not before %q)", i, v.Failures, v.Failures[j-1], v.Failures[j])
			}
		}
	}
}

// checkVerdictOrder checks that the Node verdict comes first, then GPUs in
// the order of their first failing check in input.
func checkVerdictOrder(t *testing.T, input engine.DetectionResult, verdicts []engine.DiagnosisVerdict) {
	t.Helper()
	firstSeen := map[string]int{}
	for _, tr := range input.Tests {
		for _, c := range tr.Checks {
			if c.Result != engine.CheckFail || c.Entity.GPU == nil || c.Entity.Node != nil {
				continue
			}
			if _, ok := firstSeen[c.Entity.GPU.UUID]; !ok {
				firstSeen[c.Entity.GPU.UUID] = len(firstSeen)
			}
		}
	}
	lastRank, lastUUID := -1, ""
	for i, v := range verdicts {
		if v.Target.Node != nil {
			if i != 0 {
				t.Errorf("Verdicts[%d] targets the Node, want the Node verdict first", i)
			}
			continue
		}
		if v.Target.GPU == nil {
			continue
		}
		uuid := v.Target.GPU.UUID
		rank, ok := firstSeen[uuid]
		if !ok {
			t.Errorf("Verdicts[%d] targets GPU %q, which has no failing check in the input", i, uuid)
			continue
		}
		if rank < lastRank {
			t.Errorf("Verdicts[%d] targets GPU %q after GPU %q, want GPUs in the order they first appear in the input", i, uuid, lastUUID)
		}
		lastRank, lastUUID = rank, uuid
	}
}

// Area 1: Which checks count. Only FAIL checks count, whatever the test
// Error or result Status says. No failing check at all is an error.
func TestDiagnostic_WhichChecksCount(t *testing.T) {
	runDiagnosticCases(t, []diagnosticCase{
		{
			name:  "1.1 Single failing GPU check",
			input: result(test(fail(g0, gpuPowerLimit))),
			want:  wantVerdicts(wantGPU(g0, gpuPowerLimit)),
		},
		{
			name:  "1.2 Only passing checks",
			input: result(test(pass(g0, gpuPowerLimit), pass(diagNode, gceEMPending))),
			want:  wantDiagError(),
		},
		{
			name:  "1.3 Only unreadable checks",
			input: result(test(noresult(g0, gpuPowerLimit), noresult(diagNode, gceEMPending))),
			want:  wantDiagError(),
		},
		{
			name:  "1.4 Pass, fail, and unreadable on the node",
			input: result(test(pass(diagNode, gpuXid13), fail(diagNode, gpuXid79), noresult(diagNode, gpuXid95))),
			want:  wantVerdicts(wantNode(gpuXid79)),
		},
		{
			name:  "1.5 Failed test with no checks beside a normal test",
			input: result(testErr(), test(fail(g0, gpuPowerLimit))),
			want:  wantVerdicts(wantGPU(g0, gpuPowerLimit)),
		},
		{
			name:  "1.6 Same check fails twice in one test",
			input: result(test(fail(g0, gpuPowerLimit), fail(g0, gpuPowerLimit))),
			want:  wantVerdicts(wantGPU(g0, gpuPowerLimit)),
		},
		{
			name:  "1.7 Same check fails in two tests",
			input: result(test(fail(g0, gpuPowerLimit)), test(fail(g0, gpuPowerLimit))),
			want:  wantVerdicts(wantGPU(g0, gpuPowerLimit)),
		},
		{
			name:  "1.8 Different checks fail in two tests",
			input: result(test(fail(diagNode, gpuXid79)), test(fail(diagNode, gpuXid13))),
			want:  wantVerdicts(wantNode(gpuXid13, gpuXid79)),
		},
		{
			name:  "1.9 No tests in the result",
			input: result(),
			want:  wantDiagError(),
		},
		{
			name:  "1.10 Failed test that still carries a failing check",
			input: result(testErr(fail(diagNode, gpuXid79))),
			want:  wantVerdicts(wantNode(gpuXid79)),
		},
		{
			name:  "1.11 Status HEALTHY with a failing check",
			input: resultHealthy(test(fail(diagNode, gpuXid79))),
			want:  wantVerdicts(wantNode(gpuXid79)),
		},
	})
}

// Area 2: Grouping failures by entity. Node checks share one target, and GPU
// checks share one GPU target per UUID.
func TestDiagnostic_GroupingByEntity(t *testing.T) {
	runDiagnosticCases(t, []diagnosticCase{
		{
			name:  "2.1 Two node checks share one Node target",
			input: result(test(fail(diagNode, gceEMPending), fail(diagNode, gceEMInProgress))),
			want:  wantVerdicts(wantNode(gceEMInProgress, gceEMPending)),
		},
		{
			name:  "2.2 Node and GPU checks stay apart",
			input: result(test(fail(diagNode, gceEMPending), fail(g0, gpuPowerLimit))),
			want:  wantVerdicts(wantNode(gceEMPending), wantGPU(g0, gpuPowerLimit)),
		},
		{
			name:  "2.3 Two checks with the same UUID share one GPU target",
			input: result(test(fail(g0, gpuPowerLimit), fail(g0, nvlinkBandwidthCountSpeed))),
			want:  wantVerdicts(wantGPU(g0, gpuPowerLimit, nvlinkBandwidthCountSpeed)),
		},
		{
			name:  "2.4 Different UUIDs get separate GPU targets",
			input: result(test(fail(g0, gpuPowerLimit), fail(g1, gpuPowerLimit))),
			want:  wantVerdicts(wantGPU(g0, gpuPowerLimit), wantGPU(g1, gpuPowerLimit)),
		},
		{
			name:  "2.5 Same GPU across two tests merges",
			input: result(test(fail(g0, gpuPowerLimit)), test(fail(g0, nvlinkBandwidthCountSpeed))),
			want:  wantVerdicts(wantGPU(g0, gpuPowerLimit, nvlinkBandwidthCountSpeed)),
		},
		{
			name: "2.6 Node plus two GPUs",
			input: result(test(
				fail(diagNode, gceEMPending),
				fail(diagNode, gpuXid79),
				fail(g0, gpuPowerLimit),
				fail(g1, nvlinkBandwidthCountSpeed),
			)),
			want: wantVerdicts(
				wantNode(gceEMPending, gpuXid79),
				wantGPU(g0, gpuPowerLimit),
				wantGPU(g1, nvlinkBandwidthCountSpeed),
			),
		},
	})
}

// Area 3: Failure list and verdict order. Failures are unique and sorted by
// name. Verdicts list the Node first, then GPUs by first failing check.
func TestDiagnostic_FailureListAndVerdictOrder(t *testing.T) {
	runDiagnosticCases(t, []diagnosticCase{
		{
			name:  "3.1 Unsorted verdicts come back sorted",
			input: result(test(fail(diagNode, gpuXid95), fail(diagNode, gpuXid13), fail(diagNode, gpuXid79))),
			want:  wantVerdicts(wantNode(gpuXid13, gpuXid79, gpuXid95)),
		},
		{
			name:  "3.2 Mixed prefixes sort as strings",
			input: result(test(fail(g0, nvlinkBandwidthCountSpeed), fail(g0, gpuPowerLimit))),
			want:  wantVerdicts(wantGPU(g0, gpuPowerLimit, nvlinkBandwidthCountSpeed)),
		},
		{
			name: "3.3 Sorting is per entity, not global",
			input: result(test(
				fail(g1, gpuPowerLimit),
				fail(g0, nvlinkBandwidthCountSpeed),
				fail(g1, nvlinkBandwidthCountSpeed),
				fail(g0, gpuPowerLimit),
			)),
			want: wantVerdicts(
				wantGPU(g1, gpuPowerLimit, nvlinkBandwidthCountSpeed),
				wantGPU(g0, gpuPowerLimit, nvlinkBandwidthCountSpeed),
			),
		},
		{
			name:  "3.4 Node listed first when a GPU check comes first",
			input: result(test(fail(g0, gpuPowerLimit), fail(diagNode, gceEMPending))),
			want:  wantVerdicts(wantNode(gceEMPending), wantGPU(g0, gpuPowerLimit)),
		},
		{
			name:  "3.5 GPU order follows first appearance across tests",
			input: result(test(fail(g1, gpuPowerLimit)), test(fail(g0, gpuPowerLimit))),
			want:  wantVerdicts(wantGPU(g1, gpuPowerLimit), wantGPU(g0, gpuPowerLimit)),
		},
		{
			name:  "3.6 Sorted by verdict name, not by check ID",
			input: result(test(fail(diagNode, checkA), fail(diagNode, checkB))),
			want:  wantVerdicts(wantNode(verdictY, verdictZ)),
		},
		{
			name:  "3.7 Two checks that map to one verdict list it once",
			input: result(test(fail(diagNode, checkB), fail(diagNode, checkC))),
			want:  wantVerdicts(wantNode(verdictY)),
		},
	})
}

// Area 4: Statelessness. One call does not affect the next.
func TestDiagnostic_Statelessness(t *testing.T) {
	runDiagnosticCases(t, []diagnosticCase{
		{
			name:  "4.1 Second call does not see the first",
			prior: []engine.DetectionResult{result(test(fail(g0, gpuPowerLimit)))},
			input: result(test(fail(g1, gpuPowerLimit))),
			want:  wantVerdicts(wantGPU(g1, gpuPowerLimit)),
		},
	})
}

// Area 5: Malformed failing checks are rejected. A malformed failing check
// fails the whole call. The same defect on a check that did not fail is
// ignored.
func TestDiagnostic_MalformedFailingChecksRejected(t *testing.T) {
	runDiagnosticCases(t, []diagnosticCase{
		{
			name:  "5.1 Failing check with neither Node nor GPU",
			input: result(test(fail(diagNode, gpuXid79), fail(eNone, gpuXid13))),
			want:  wantDiagError(),
		},
		{
			name:  "5.2 Failing check with empty check ID",
			input: result(test(fail(diagNode, gpuXid79), fail(diagNode, ""))),
			want:  wantDiagError(),
		},
		{
			name:  "5.3 Failing check with an ID the spec does not map",
			input: result(test(fail(diagNode, gpuXid79), fail(diagNode, unmappedCheck))),
			want:  wantDiagError(),
		},
		{
			name:  "5.4 Passing check with an unmapped ID is not used",
			input: result(test(fail(diagNode, gpuXid79), pass(diagNode, unmappedCheck))),
			want:  wantVerdicts(wantNode(gpuXid79)),
		},
		{
			name:  "5.5 Unreadable check with no entity is not used",
			input: result(test(fail(diagNode, gpuXid79), noresult(eNone, gpuXid13))),
			want:  wantVerdicts(wantNode(gpuXid79)),
		},
	})
}
