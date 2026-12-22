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
	"context"
	"errors"
	"fmt"
	"slices"
)

// Diagnostic maps failing checks to verdicts using attributionRules and groups
// them by entity. It is stateless across calls.
type Diagnostic struct {
	spec *HealthRecoverySpec
}

// NewDiagnostic returns a Diagnostic that reads attributionRules from spec.
func NewDiagnostic(spec *HealthRecoverySpec) *Diagnostic {
	return &Diagnostic{spec: spec}
}

// Attribute maps FAIL checks through attributionRules and returns one sorted,
// unique verdict list per affected entity: node first, then GPUs by first
// failure. Ignores TestResult.Error and DetectionResult.Status; errors if no
// check failed or a failing check has no rule or valid node/GPU UUID target.
func (d *Diagnostic) Attribute(_ context.Context, req DiagnosticRequest) (*DiagnosticResult, error) {
	// Reserve slot 0 for the node so it comes first; drop it at the end if empty.
	res := &DiagnosticResult{Verdicts: []DiagnosisVerdict{{Target: Entity{Node: &NodeRef{}}}}}
	gpuIndex := make(map[string]int) // GPU UUID to its index in res.Verdicts.
	for _, test := range req.DetectionResult.Tests {
		for _, c := range test.Checks {
			if c.Result != CheckFail {
				continue
			}
			rule, ok := d.spec.AttributionRule(c.CheckID)
			if !ok {
				return nil, fmt.Errorf("failing check %q in test %q has no attributionRules entry", c.CheckID, test.TestID)
			}
			i, ok := verdictIndex(c.Entity, &res.Verdicts, gpuIndex)
			if !ok {
				return nil, fmt.Errorf("failing check %q in test %q must have a node or a GPU with UUID", c.CheckID, test.TestID)
			}
			if v := &res.Verdicts[i]; !slices.Contains(v.Failures, rule.Verdict) {
				v.Failures = append(v.Failures, rule.Verdict)
			}
		}
	}
	if len(res.Verdicts[0].Failures) == 0 {
		res.Verdicts = res.Verdicts[1:]
	}
	if len(res.Verdicts) == 0 {
		return nil, errors.New("detection result has no failing check")
	}
	for _, v := range res.Verdicts {
		slices.Sort(v.Failures)
	}
	return res, nil
}

func verdictIndex(entity Entity, verdicts *[]DiagnosisVerdict, gpuIndex map[string]int) (int, bool) {
	switch {
	case entity.Node != nil && entity.GPU == nil:
		return 0, true
	case entity.GPU != nil && entity.Node == nil && entity.GPU.UUID != "":
		if i, ok := gpuIndex[entity.GPU.UUID]; ok {
			return i, true
		}
		i := len(*verdicts)
		gpuIndex[entity.GPU.UUID] = i
		gpu := *entity.GPU // A copy: the result shares no pointer with the request.
		*verdicts = append(*verdicts, DiagnosisVerdict{Target: Entity{GPU: &gpu}})
		return i, true
	default:
		return 0, false
	}
}
