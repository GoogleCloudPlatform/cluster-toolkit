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

// Contract tests for the Detection engine, organized into one test function
// per area and one subtest per test case.
//
// Areas 1 to 6 build a real Detection engine from the inline fixture spec and
// in-process fake plugins. Area 7 runs the same fixture spec through the
// production plugin directory resolver against fake plugin executables. A row
// lists only what it changes from the default setup.

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/internal/plugin/fake"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/internal/plugin/runner"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/engine"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

// ---------------------------------------------------------------------------
// Detection engine: shared runner
// ---------------------------------------------------------------------------

// detEngineCase is one row of Areas 1 to 6.
type detEngineCase struct {
	name string

	// Input: only what the row changes from the default setup.
	specText      string              // the whole spec text, in place of the fixture spec
	spec          func(d *detSpecDoc) // "Spec: ..."
	nilSpec       bool                // the constructor is given a nil spec
	nilResolver   bool                // the constructor is given a nil resolver
	notRegistered string              // a fake the resolver does not have
	// ownResolverWith, when not nil, gives the constructor the test's own
	// resolver in place of the registry. It holds the default fakes plus one
	// more fake under each of these names.
	ownResolverWith []string
	platform        string            // "Platform ..."; empty means gb200, detBlankPlat means ""
	noOptions       bool              // the engine is built with no options
	fakes           func(f *detFakes) // changes to what the fakes do
	request         []string          // "Request: ..."; nil means suite-main
	noSuiteIDs      bool              // the request has no suite IDs
	callerTimeout   time.Duration     // caller context deadline offset, when set
	cancelFirst     bool              // the context is cancelled before the run
	cancelOnStart   string            // the test cancels once this fake has started

	// Expected output.
	want detWant
}

func runDetEngineCases(t *testing.T, cases []detEngineCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { runDetEngineCase(t, tc) })
	}
}

type detRunOutcome struct {
	result *engine.DetectionResult
	err    error
}

func detBuildResolver(t *testing.T, tc detEngineCase, fakes *detFakes) api.TestPluginResolver {
	t.Helper()
	switch {
	case tc.nilResolver:
		return nil
	case tc.ownResolverWith != nil:
		own := detMapResolver{}
		for _, f := range fakes.all() {
			own[f.name] = f
		}
		for _, name := range tc.ownResolverWith {
			own[name] = fakes.another(name)
		}
		return own
	default:
		registry := fake.NewTestPluginRegistry()
		// Every Register call a test makes must succeed.
		for _, f := range fakes.all() {
			if f.name == tc.notRegistered {
				continue
			}
			if err := registry.Register(f.name, f); err != nil {
				t.Fatalf("Register(%q) returned an error: %v", f.name, err)
			}
		}
		return registry
	}
}

func detBuildSpec(t *testing.T, tc detEngineCase, fakes *detFakes) (*engine.HealthRecoverySpec, bool) {
	t.Helper()
	if tc.nilSpec {
		return nil, true
	}
	text := tc.specText
	if text == "" {
		doc := newDetSpecDoc(t)
		if tc.spec != nil {
			tc.spec(doc)
		}
		text = doc.yaml()
	}
	detAssertSpecSchema(t, tc.name, text)
	parsed, err := engine.ParseSpec([]byte(text))
	if err != nil {
		// `spec rejected` accepts an error at either step.
		if tc.want.label != detLabelSpecRejected {
			t.Fatalf("ParseSpec returned an error: %v\nspec:\n%s", err, text)
		}
		detAssertCalls(t, fakes.calls.snapshot(), tc.want, time.Time{}, time.Time{})
		return nil, false
	}
	return parsed, true
}

func detConstructEngine(t *testing.T, tc detEngineCase, spec *engine.HealthRecoverySpec, resolver api.TestPluginResolver, fakes *detFakes) (*engine.Detection, *detLogBuffer, bool) {
	t.Helper()
	logger, logs := newDetLogger()
	platform := detGB200
	if tc.platform != "" {
		platform = tc.platform
	}
	if tc.platform == detBlankPlat {
		// `blank-plat` is the empty string, passed to the constructor as is.
		platform = ""
	}
	var det *engine.Detection
	var err error
	if tc.noOptions {
		det, err = engine.NewDetection(spec, platform, resolver)
	} else {
		det, err = engine.NewDetection(spec, platform, resolver, engine.WithLogger(logger))
	}
	if tc.want.label == detLabelSpecRejected || tc.want.label == detLabelConstructorFails {
		if det != nil || err == nil {
			t.Errorf("NewDetection returned engine %v and error %v; want no engine and an error", det, err)
		}
		detAssertCalls(t, fakes.calls.snapshot(), tc.want, time.Time{}, time.Time{})
		return nil, logs, false
	}
	if err != nil || det == nil {
		t.Fatalf("NewDetection returned engine %v and error %v; want an engine and no error", det, err)
	}
	return det, logs, true
}

func detExecuteRun(t *testing.T, tc detEngineCase, det *engine.Detection, fakes *detFakes) (detRunOutcome, time.Duration, time.Time, time.Time) {
	t.Helper()
	suiteIDs := []string{detSuiteMain}
	if tc.request != nil {
		suiteIDs = slices.Clone(tc.request)
	}
	if tc.noSuiteIDs {
		suiteIDs = nil
	}
	req := engine.DetectionRequest{SuiteIDs: suiteIDs}
	suiteIDsBefore := slices.Clone(suiteIDs)

	// Unless the row sets an earlier caller deadline, the caller's context has
	// no deadline of its own, so every deadline a fake sees comes from Detection.
	var ctx context.Context
	var cancel context.CancelFunc
	var callerDeadline time.Time
	if tc.callerTimeout > 0 {
		ctx, cancel = context.WithTimeout(context.Background(), tc.callerTimeout)
		callerDeadline, _ = ctx.Deadline()
	} else {
		ctx, cancel = context.WithCancel(context.Background())
	}
	defer cancel()
	if tc.cancelFirst {
		cancel()
	}

	done := make(chan detRunOutcome, 1)
	runStart := time.Now()
	go func() {
		result, err := det.RunTestSuite(ctx, req)
		done <- detRunOutcome{result, err}
	}()
	if tc.cancelOnStart != "" {
		detAwait(t, fakes.named(tc.cancelOnStart).started, tc.cancelOnStart+" starting")
		cancel()
	}
	out := detAwait(t, done, "RunTestSuite")
	elapsed := time.Since(runStart)

	// Request untouched.
	if diff := cmp.Diff(suiteIDsBefore, req.SuiteIDs); diff != "" {
		t.Errorf("the request's suite IDs changed during the run (-before +after):\n%s", diff)
	}
	return out, elapsed, runStart, callerDeadline
}

func detAssertRunOutcome(t *testing.T, tc detEngineCase, wantResult *engine.DetectionResult, out detRunOutcome) {
	t.Helper()
	// Result or error, never both.
	if (out.result != nil) == (out.err != nil) {
		t.Errorf("RunTestSuite returned result %+v and error %v; want exactly one of the two", out.result, out.err)
	}
	if wantResult != nil {
		if out.err != nil || out.result == nil {
			t.Errorf("RunTestSuite returned result %+v and error %v; want a result and no error", out.result, out.err)
		} else {
			detAssertResult(t, wantResult, out.result)
		}
		return
	}
	if out.result != nil || out.err == nil {
		t.Errorf("RunTestSuite returned result %+v and error %v; want no result and an error", out.result, out.err)
		return
	}
	for _, text := range tc.want.errHolds {
		if !regexp.MustCompile(`\b` + regexp.QuoteMeta(text) + `\b`).MatchString(out.err.Error()) {
			t.Errorf("RunTestSuite error %q does not hold %q as whole words", out.err.Error(), text)
		}
	}
}

func detAssertResponseSchemas(t *testing.T) {
	t.Helper()
	twoGPUs := newDetFakes(t).gpu
	twoGPUs.twoGPUs()
	extraMeas := newDetFakes(t).gpu
	extraMeas.extraMeasurements()
	noMeas := newDetFakes(t).node
	noMeas.noMeasurements()
	schema := detCompileSchema(t, detResponseSchemaFile)
	for name, resp := range map[string]*api.TestPluginResponse{
		"node healthy":       detNodeHealthy(),
		"gpu healthy":        detGPUHealthy(),
		"extra healthy":      detExtraHealthy(),
		"two gpus":           twoGPUs.response,
		"extra measurements": extraMeas.response,
		"no measurements":    noMeas.response,
	} {
		raw, err := json.Marshal(api.TestPluginResponseEnvelope{SchemaVersion: api.TestPluginSchemaVersion, Response: resp})
		if err != nil {
			t.Fatalf("marshal %s: %v", name, err)
		}
		if err := detValidateJSON(t, schema, raw); err != nil {
			t.Errorf("%s failed %s: %v\njson: %s", name, detResponseSchemaFile, err, raw)
		}
	}
}

func detAssertRunExtras(t *testing.T, tc detEngineCase, calls []detPluginCall, elapsed time.Duration, logs *detLogBuffer) {
	t.Helper()
	if fake := tc.want.ctxEnded; fake != "" {
		if !slices.ContainsFunc(calls, func(c detPluginCall) bool { return c.fake == fake && c.ctxEnded }) {
			t.Errorf("%s did not see its context end", fake)
		}
	}
	if tc.want.minRun > 0 && elapsed < tc.want.minRun {
		t.Errorf("the run took %v; want at least %v", elapsed, tc.want.minRun)
	}
	if tc.want.checkResponseSchema {
		detAssertResponseSchemas(t)
	}
	// Detection log: only rows that name it check it.
	detAssertLog(t, "Detection", logs.String(), tc.want.logHolds, tc.want.logLacks)
	if len(tc.want.logCheckReasons) > 0 {
		detAssertCheckReasonsLogged(t, logs.snapshotRecords(), tc.want.logCheckReasons)
	}
}

// runDetEngineCase sets up one row, makes the one run call, and applies
// cross-cutting checks to the rows they cover.
func runDetEngineCase(t *testing.T, tc detEngineCase) {
	fakes := newDetFakes(t)
	if tc.fakes != nil {
		tc.fakes(fakes)
	}
	resolver := detBuildResolver(t, tc, fakes)
	spec, ok := detBuildSpec(t, tc, fakes)
	if !ok {
		return
	}
	det, logs, ok := detConstructEngine(t, tc, spec, resolver, fakes)
	if !ok {
		return
	}

	// Build the expected result before the run, from what the fakes are set
	// to return.
	var wantResult *engine.DetectionResult
	if tc.want.label == detLabelHealthy || tc.want.label == detLabelUnhealthy {
		wantResult = tc.want.result(t, fakes)
	}

	out, elapsed, runStart, callerDeadline := detExecuteRun(t, tc, det, fakes)
	calls := fakes.calls.snapshot()
	detAssertCalls(t, calls, tc.want, runStart, callerDeadline)
	detAssertRunOutcome(t, tc, wantResult, out)
	detAssertRunExtras(t, tc, calls, elapsed, logs)
}

// The two lists below list rows subject to the spec schema check by their
// exact subtest names. A name that matches no row is
// never checked, so a renamed row must be renamed here too.

// detSpecPassesSchema lists the rows whose spec must pass the spec schema: the
// fixture spec and its `ignored fields` variation.
var detSpecPassesSchema = []string{
	"2.1 Default run",
	"2.3 Fields Detection ignores",
}

// detSpecFailsSchema lists the Area 1 rows whose spec must fail the spec
// schema.
var detSpecFailsSchema = []string{
	"1.7 Empty plugin name",
	"1.8 Plugin name has a slash",
	"1.9 Empty signal name",
	"1.10 Check has no criteria",
	"1.11 Unsupported operator",
	"1.14 Suite with no tests",
	"1.15 Test with no checks",
	"1.19 Plugin name is dot-dot",
	"1.20 Suite lists a test twice",
	"1.21 Unknown field in `testRegistry`",
	"1.22 Missing intrusiveness",
	"1.23 Non-`PASSIVE` intrusiveness",
	"1.24 Check has no `emittedValues`",
	"1.26 `emittedValues` entry has empty name",
	"1.27 `emittedValues` entry has unlisted type",
	"1.29 Empty criterion ID",
	"1.34 Both `value` and `valueByPlatform` set",
	"1.35 Neither `value` nor `valueByPlatform` set",
	"1.39 Plugin name is dot",
	"1.40 Timeout is zero",
	"1.41 Timeout is negative",
}

// detAssertSpecSchema checks the spec schema. It validates the spec
// text of a listed row against health_recovery_spec.v1alpha1.schema.json and
// does nothing for a row in neither list.
func detAssertSpecSchema(t *testing.T, row, text string) {
	t.Helper()
	wantPass := slices.Contains(detSpecPassesSchema, row)
	if !wantPass && !slices.Contains(detSpecFailsSchema, row) {
		return
	}
	err := detValidateJSON(t, detCompileSchema(t, detSpecSchemaFile), detSpecJSON(t, text))
	if wantPass && err != nil {
		t.Errorf("the spec failed %s: %v\nspec:\n%s", detSpecSchemaFile, err, text)
	}
	if !wantPass && err == nil {
		t.Errorf("the spec passed %s; want schema failure\nspec:\n%s", detSpecSchemaFile, text)
	}
}

func detAssertCheckReasonsLogged(t *testing.T, records []detLogRecord, want []detCheckReason) {
	t.Helper()
	for _, w := range want {
		logged := slices.ContainsFunc(records, func(rec detLogRecord) bool {
			reason := detTrimReason(rec.attrs["reason"])
			return strings.Contains(rec.line, w.checkID) && reason != "" && strings.Contains(reason, w.holds)
		})
		if !logged {
			t.Errorf("the Detection log has no record for check %q with a reason attribute holding %q", w.checkID, w.holds)
		}
	}
}

func detTrimReason(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		if r <= 0x7f {
			return (r < '0' || r > '9') && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z')
		}
		return r == '\u00a0' || (r >= '\u2000' && r <= '\u206f')
	})
}

// detAssertLog checks that the log holds every text in holds and none in
// lacks.
func detAssertLog(t *testing.T, what, log string, holds, lacks []string) {
	t.Helper()
	for _, text := range holds {
		if !strings.Contains(log, text) {
			t.Errorf("the %s log does not hold %q", what, text)
		}
	}
	for _, text := range lacks {
		if strings.Contains(log, text) {
			t.Errorf("the %s log holds %q; want it left out", what, text)
		}
	}
}

func detAssertCallDeadline(t *testing.T, c detPluginCall, want detWant, defaultTimeout time.Duration, runStart, callerDeadline time.Time) {
	t.Helper()
	if want.callerDeadline {
		if !c.hasDeadline || !c.deadline.Equal(callerDeadline) {
			t.Errorf("%s got deadline %v (hasDeadline=%v); want caller deadline %v", c.fake, c.deadline, c.hasDeadline, callerDeadline)
		}
		return
	}
	timeout := defaultTimeout
	if d, changed := want.timeouts[c.fake]; changed {
		timeout = d
	}
	if !c.hasDeadline {
		t.Errorf("%s got a context with no deadline; want one %v after the call", c.fake, timeout)
		return
	}
	earliest, latest := runStart.Add(timeout), c.start.Add(timeout)
	if c.deadline.Before(earliest) || c.deadline.After(latest) {
		t.Errorf("%s deadline is %v after the run started and %v after the fake was called; want a %v timeout",
			c.fake, c.deadline.Sub(runStart), c.deadline.Sub(c.start), timeout)
	}
}

func detAssertSingleCall(t *testing.T, calls []detPluginCall, i int, want detWant, runStart, callerDeadline time.Time) {
	t.Helper()
	c := calls[i]
	if i > 0 && (calls[i-1].end.IsZero() || c.start.Before(calls[i-1].end)) {
		t.Errorf("%s was called before %s had returned; want one call at a time", c.fake, calls[i-1].fake)
	}
	fromSpec, ok := detSpecCalls[c.fake]
	if !ok {
		return
	}
	if diff := cmp.Diff(fromSpec.args, c.args, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("%s args (-want +got):\n%s", c.fake, diff)
	}
	// No EquateEmpty here: a test with no parameters gets an empty map,
	// not a missing one.
	wantReq := api.TestPluginRequest{TestID: fromSpec.testID, Params: fromSpec.params}
	if diff := cmp.Diff(wantReq, c.req); diff != "" {
		t.Errorf("%s request (-want +got):\n%s", c.fake, diff)
	}
	detAssertCallDeadline(t, c, want, fromSpec.timeout, runStart, callerDeadline)
}

// detAssertCalls verifies plugin call and deadline invariants: the right
// fakes, once each, one at a time and in order, each with the args, request
// and deadline the spec gives its test (or the caller's deadline when earlier).
func detAssertCalls(t *testing.T, calls []detPluginCall, want detWant, runStart, callerDeadline time.Time) {
	t.Helper()
	var called []string
	for _, c := range calls {
		called = append(called, c.fake)
	}
	if diff := cmp.Diff(want.calledFakes(), called, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("fake plugins called, in order (-want +got):\n%s", diff)
	}
	for i := range calls {
		detAssertSingleCall(t, calls, i, want, runStart, callerDeadline)
	}
}

func detAssertChecks(t *testing.T, tests []engine.TestResult) (passes, fails int) {
	t.Helper()
	for _, tr := range tests {
		for _, c := range tr.Checks {
			if (c.Entity.Node != nil) == (c.Entity.GPU != nil) {
				t.Errorf("%s/%s: entity %+v; want exactly one of node or GPU set", tr.TestID, c.CheckID, c.Entity)
			}
			if (c.Error != "") != (c.Result == engine.CheckNoResult) {
				t.Errorf("%s/%s: result %s with error %q; want an error exactly on NO_RESULT", tr.TestID, c.CheckID, c.Result, c.Error)
			}
			switch c.Result {
			case engine.CheckPass:
				passes++
			case engine.CheckFail:
				fails++
			}
		}
	}
	return passes, fails
}

func detAssertStatusMatchesChecks(t *testing.T, status engine.HealthStatus, passes, fails int) {
	t.Helper()
	if fails > 0 && status != engine.Unhealthy {
		t.Errorf("status %s with %d failing checks; want %s", status, fails, engine.Unhealthy)
	} else if fails == 0 && status != engine.Healthy {
		t.Errorf("status %s with no failing check; want %s", status, engine.Healthy)
	} else if fails == 0 && passes == 0 {
		t.Errorf("status %s with no passing check; want at least one PASS", status)
	}
}

// detAssertResult performs four checks on a returned result: the whole
// result, the test entries, the check entries, and the status.
func detAssertResult(t *testing.T, want, got *engine.DetectionResult) {
	t.Helper()

	// Whole result compared.
	if diff := detDiffResult(want, got); diff != "" {
		t.Errorf("DetectionResult (-want +got):\n%s", diff)
	}

	// Test entries: one per test that ran, in order, with exactly the test ID,
	// plugin version and raw output given, and an empty error.
	if diff := cmp.Diff(want.Tests, got.Tests, cmpopts.IgnoreFields(engine.TestResult{}, "Checks"), cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("test entries (-want +got):\n%s", diff)
	}

	// Check entries: exactly one of node or GPU, and an error exactly when the
	// check is NO_RESULT.
	passes, fails := detAssertChecks(t, got.Tests)

	// Status follows the checks.
	detAssertStatusMatchesChecks(t, got.Status, passes, fails)
}

// ---------------------------------------------------------------------------
// Detection engine: test cases
// ---------------------------------------------------------------------------

// Area 1: A bad spec or a missing input stops construction.
func TestDetection_BadSpecOrMissingInputStopsConstruction(t *testing.T) {
	runDetEngineCases(t, []detEngineCase{
		{
			name:     "1.1 Spec is not YAML",
			specText: "{ testSuites: [suite-main, this is not valid YAML\n",
			want:     detSpecRejected(),
		},
		{
			name: "1.2 Two suites share an ID",
			spec: func(d *detSpecDoc) {
				d.suites = append(d.suites, detSuiteDoc{id: detSuiteMain, tests: []string{detTestExtra}})
			},
			want: detSpecRejected(),
		},
		{
			name: "1.3 Two tests share an ID",
			spec: func(d *detSpecDoc) {
				d.tests = append(d.tests, detTestDoc{
					id:            detTestNode,
					plugin:        detFakeExtra,
					intrusiveness: "PASSIVE",
					checks: []detCheckDoc{{
						id:            "node-second",
						emittedValues: []detSignalDoc{{name: "count", typ: "integer"}},
						criteria: []detCriterionDoc{
							{id: "crit-node-second", signal: "count", operator: "EQUAL", value: "0"},
						},
					}},
				})
			},
			want: detSpecRejected(),
		},
		{
			name: "1.4 Check ID repeated in one test",
			spec: func(d *detSpecDoc) {
				gpu := d.test(detTestGPU)
				gpu.checks = append(gpu.checks, *d.check("gpu-power"))
			},
			want: detSpecRejected(),
		},
		{
			name: "1.5 Check ID repeated across tests",
			spec: func(d *detSpecDoc) { d.check("extra-count").id = "gpu-power" },
			want: detSpecRejected(),
		},
		{
			name: "1.6 Suite names an unknown test",
			spec: func(d *detSpecDoc) {
				main := d.suite(detSuiteMain)
				main.tests = append(main.tests, detTestMissing)
			},
			want: detSpecRejected(),
		},
		{
			// The test's own resolver has a fake under the bad name, so the
			// plugin name rule is the only reason left to fail.
			name:            "1.7 Empty plugin name",
			spec:            func(d *detSpecDoc) { d.test(detTestNode).plugin = "" },
			ownResolverWith: []string{""},
			want:            detSpecRejected(),
		},
		{
			// The test's own resolver, as in 1.7.
			name:            "1.8 Plugin name has a slash",
			spec:            func(d *detSpecDoc) { d.test(detTestNode).plugin = "bin/fake-node" },
			ownResolverWith: []string{"bin/fake-node"},
			want:            detSpecRejected(),
		},
		{
			name: "1.9 Empty signal name",
			spec: func(d *detSpecDoc) { d.criterion("crit-node-mode").signal = "" },
			want: detSpecRejected(),
		},
		{
			name: "1.10 Check has no criteria",
			spec: func(d *detSpecDoc) { d.check("node-mode").criteria = nil },
			want: detSpecRejected(),
		},
		{
			name: "1.11 Unsupported operator",
			spec: func(d *detSpecDoc) { d.criterion("crit-extra-count").operator = "GREATER_THAN" },
			want: detSpecRejected(),
		},
		{
			name: "1.12 Ordering operator on string signal",
			spec: func(d *detSpecDoc) { d.criterion("crit-node-mode").operator = "LESS_THAN" },
			want: detSpecRejected(),
		},
		{
			name: "1.13 Ordering operator on boolean signal",
			spec: func(d *detSpecDoc) { d.criterion("crit-node-maintenance").operator = "LESS_THAN_OR_EQUAL" },
			want: detSpecRejected(),
		},
		{
			name: "1.14 Suite with no tests",
			spec: func(d *detSpecDoc) { d.suite(detSuiteMain).tests = nil },
			want: detSpecRejected(),
		},
		{
			name: "1.15 Test with no checks",
			spec: func(d *detSpecDoc) { d.test(detTestNode).checks = nil },
			want: detSpecRejected(),
		},
		{
			name:    "1.16 No spec",
			nilSpec: true,
			want:    detConstructorFails(),
		},
		{
			name:        "1.17 No resolver",
			nilResolver: true,
			want:        detConstructorFails(),
		},
		{
			name:          "1.18 Resolver lacks a plugin",
			notRegistered: detFakeNode,
			want:          detConstructorFails(),
		},
		{
			name:            "1.19 Plugin name is dot-dot",
			spec:            func(d *detSpecDoc) { d.test(detTestNode).plugin = ".." },
			ownResolverWith: []string{".."},
			want:            detSpecRejected(),
		},
		{
			name: "1.20 Suite lists a test twice",
			spec: func(d *detSpecDoc) {
				main := d.suite(detSuiteMain)
				main.tests = append(main.tests, detTestNode)
			},
			want: detSpecRejected(),
		},
		{
			name: "1.21 Unknown field in `testRegistry`",
			spec: func(d *detSpecDoc) { d.test(detTestNode).extraField = "timeoutSecs: 10" },
			want: detSpecRejected(),
		},
		{
			name: "1.22 Missing intrusiveness",
			spec: func(d *detSpecDoc) { d.test(detTestNode).intrusiveness = "" },
			want: detSpecRejected(),
		},
		{
			name: "1.23 Non-`PASSIVE` intrusiveness",
			spec: func(d *detSpecDoc) { d.test(detTestNode).intrusiveness = "ACTIVE" },
			want: detSpecRejected(),
		},
		{
			name: "1.24 Check has no `emittedValues`",
			spec: func(d *detSpecDoc) { d.check("node-mode").emittedValues = nil },
			want: detSpecRejected(),
		},
		{
			name: "1.25 `emittedValues` repeats a name",
			spec: func(d *detSpecDoc) {
				nm := d.check("node-mode")
				nm.emittedValues = append(nm.emittedValues, detSignalDoc{name: "mode", typ: "string"})
			},
			want: detSpecRejected(),
		},
		{
			name: "1.26 `emittedValues` entry has empty name",
			spec: func(d *detSpecDoc) {
				nm := d.check("node-mode")
				nm.emittedValues = append(nm.emittedValues, detSignalDoc{name: "", typ: "string"})
			},
			want: detSpecRejected(),
		},
		{
			name: "1.27 `emittedValues` entry has unlisted type",
			spec: func(d *detSpecDoc) { d.signal("extra-count", "count").typ = "double" },
			want: detSpecRejected(),
		},
		{
			name: "1.28 Criterion signal not in `emittedValues`",
			spec: func(d *detSpecDoc) { d.criterion("crit-node-mode").signal = "other" },
			want: detSpecRejected(),
		},
		{
			name: "1.29 Empty criterion ID",
			spec: func(d *detSpecDoc) { d.criterion("crit-node-mode").id = "" },
			want: detSpecRejected(),
		},
		{
			name: "1.30 Repeated criterion ID in one check",
			spec: func(d *detSpecDoc) { d.criterion("crit-fan").id = "crit-temp" },
			want: detSpecRejected(),
		},
		{
			name: "1.31 Threshold type mismatches signal type",
			spec: func(d *detSpecDoc) { d.criterion("crit-extra-count").value = `"zero"` },
			want: detSpecRejected(),
		},
		{
			name: "1.32 Map key set on non-map signal",
			spec: func(d *detSpecDoc) { d.criterion("crit-extra-count").key = "79" },
			want: detSpecRejected(),
		},
		{
			name: "1.33 Map signal with no key",
			spec: func(d *detSpecDoc) { d.criterion("crit-gpu-xid").key = "" },
			want: detSpecRejected(),
		},
		{
			name: "1.34 Both `value` and `valueByPlatform` set",
			spec: func(d *detSpecDoc) { d.criterion("crit-gpu-power").value = "1200" },
			want: detSpecRejected(),
		},
		{
			name: "1.35 Neither `value` nor `valueByPlatform` set",
			spec: func(d *detSpecDoc) { d.criterion("crit-node-mode").value = "" },
			want: detSpecRejected(),
		},
		{
			name: "1.36 `valueByPlatform` misses a target platform",
			spec: func(d *detSpecDoc) {
				d.criterion("crit-gpu-power").valueByPlatform = []detPlatformValueDoc{
					{platform: detGB200, value: "1200"},
				}
			},
			want: detSpecRejected(),
		},
		{
			name: "1.37 `valueByPlatform` lists a platform twice",
			spec: func(d *detSpecDoc) {
				d.criterion("crit-gpu-power").valueByPlatform = []detPlatformValueDoc{
					{platform: detGB200, value: "1200"},
					{platform: detGB200, value: "1200"},
					{platform: detGB300, value: "1400"},
				}
			},
			want: detSpecRejected(),
		},
		{
			name: "1.38 `valueByPlatform` entry has wrong type",
			spec: func(d *detSpecDoc) {
				d.criterion("crit-gpu-power").valueByPlatform = []detPlatformValueDoc{
					{platform: detGB200, value: "1200"},
					{platform: detGB300, value: `"high"`},
				}
			},
			want: detSpecRejected(),
		},
		{
			name:            "1.39 Plugin name is dot",
			spec:            func(d *detSpecDoc) { d.test(detTestNode).plugin = "." },
			ownResolverWith: []string{"."},
			want:            detSpecRejected(),
		},
		{
			name: "1.40 Timeout is zero",
			spec: func(d *detSpecDoc) { d.test(detTestNode).timeoutSec = "0" },
			want: detSpecRejected(),
		},
		{
			name: "1.41 Timeout is negative",
			spec: func(d *detSpecDoc) { d.test(detTestGPU).timeoutSec = "-1" },
			want: detSpecRejected(),
		},
	})
}

// Area 2: A healthy run, and what each plugin is sent.
func TestDetection_HealthyRunAndWhatEachPluginIsSent(t *testing.T) {
	runDetEngineCases(t, []detEngineCase{
		{
			name: "2.1 Default run",
			want: detHealthy(),
		},
		{
			name:    "2.2 Two suites share a test",
			request: []string{detSuiteOverlap, detSuiteMain},
			want:    detHealthy(detRan(detTestGPU, detTestExtra, detTestNode)),
		},
		{
			// Calls and result identical to 2.1: detHealthy() with nothing
			// added is exactly what 2.1 expects.
			name: "2.3 Fields Detection ignores",
			spec: func(d *detSpecDoc) { d.ignoredFields() },
			want: detHealthy(),
		},
		{
			name:      "2.5 No logger option",
			noOptions: true,
			want:      detHealthy(),
		},
		{
			// Calls and result identical to 2.1, as above.
			name:    "2.6 Same suite requested twice",
			request: []string{detSuiteMain, detSuiteMain},
			want:    detHealthy(),
		},
		{
			name:          "2.7 Caller deadline is earlier",
			callerTimeout: 10 * time.Second,
			want:          detHealthy(detUsesCallerDeadline()),
		},
		{
			name:    "2.8 Healthy fakes pass response schema",
			request: []string{detSuiteMain, detSuiteOverlap},
			want: detHealthy(
				detRan(detTestNode, detTestGPU, detTestExtra),
				detPassesResponseSchema(),
			),
		},
	})
}

// Area 3: Criteria that hold or fail.
func TestDetection_CriteriaThatHoldOrFail(t *testing.T) {
	runDetEngineCases(t, []detEngineCase{
		{
			name:  "3.1 Equal: off by a fraction",
			fakes: func(f *detFakes) { f.gpu.reports("gpu-power", detSignals{"power_limit_w": 1200.5}) },
			want:  detUnhealthy(detIs("gpu-power", engine.CheckFail)),
		},
		{
			name:  "3.2 Equal: text differs",
			fakes: func(f *detFakes) { f.node.reports("node-mode", detSignals{"mode": "disabled"}) },
			want:  detUnhealthy(detIs("node-mode", engine.CheckFail)),
		},
		{
			name:  "3.3 Not equal: value matches",
			fakes: func(f *detFakes) { f.node.reports("node-maintenance", detSignals{"pending": true}) },
			want:  detUnhealthy(detIs("node-maintenance", engine.CheckFail)),
		},
		{
			name:  "3.4 Less than: at the limit",
			fakes: func(f *detFakes) { f.gpu.reports("gpu-thermal", detSignals{"temp_c": 90.0}) },
			want:  detUnhealthy(detIs("gpu-thermal", engine.CheckFail)),
		},
		{
			name:  "3.5 Greater or equal: at the limit",
			fakes: func(f *detFakes) { f.gpu.reports("gpu-thermal", detSignals{"fan_rpm": 1000.0}) },
			want:  detHealthy(),
		},
		{
			name:  "3.6 Greater or equal: just under",
			fakes: func(f *detFakes) { f.gpu.reports("gpu-thermal", detSignals{"fan_rpm": 999.0}) },
			want:  detUnhealthy(detIs("gpu-thermal", engine.CheckFail)),
		},
		{
			name: "3.7 Map key is not zero",
			fakes: func(f *detFakes) {
				f.gpu.reports("gpu-xid", detSignals{"xid_counts": map[string]any{"79": 2.0}})
			},
			want: detUnhealthy(detIs("gpu-xid", engine.CheckFail)),
		},
		{
			name:     "3.8 `valueByPlatform` matches other platform",
			platform: detGB300,
			fakes:    func(f *detFakes) { f.gpu.reports("gpu-power", detSignals{"power_limit_w": 1400.0}) },
			want:     detHealthy(),
		},
		{
			name:     "3.9 `valueByPlatform` fails on other platform",
			platform: detGB300,
			want:     detUnhealthy(detIs("gpu-power", engine.CheckFail)),
		},
		{
			name: "3.10 Not equal on a number: value matches",
			spec: func(d *detSpecDoc) { d.criterion("crit-gpu-power").operator = "NOT_EQUAL" },
			want: detUnhealthy(detIs("gpu-power", engine.CheckFail)),
		},
		{
			name: "3.11 Not equal on text: text matches",
			spec: func(d *detSpecDoc) { d.criterion("crit-node-mode").operator = "NOT_EQUAL" },
			want: detUnhealthy(detIs("node-mode", engine.CheckFail)),
		},
		{
			name: "3.12 Equal on true or false: value differs",
			spec: func(d *detSpecDoc) { d.criterion("crit-node-maintenance").operator = "EQUAL" },
			want: detUnhealthy(detIs("node-maintenance", engine.CheckFail)),
		},
		{
			name:     "3.13 Ordering with `valueByPlatform`: at limit",
			platform: detGB300,
			spec:     func(d *detSpecDoc) { d.criterion("crit-gpu-power").operator = "LESS_THAN_OR_EQUAL" },
			fakes:    func(f *detFakes) { f.gpu.reports("gpu-power", detSignals{"power_limit_w": 1400.0}) },
			want:     detHealthy(),
		},
		{
			name:     "3.14 Ordering with `valueByPlatform`: over limit",
			platform: detGB300,
			spec:     func(d *detSpecDoc) { d.criterion("crit-gpu-power").operator = "LESS_THAN_OR_EQUAL" },
			fakes:    func(f *detFakes) { f.gpu.reports("gpu-power", detSignals{"power_limit_w": 1401.0}) },
			want:     detUnhealthy(detIs("gpu-power", engine.CheckFail)),
		},
		{
			name:     "3.15 Map key with `valueByPlatform`",
			platform: detGB300,
			spec: func(d *detSpecDoc) {
				cr := d.criterion("crit-gpu-xid")
				cr.value = ""
				cr.valueByPlatform = []detPlatformValueDoc{
					{platform: detGB200, value: "0"},
					{platform: detGB300, value: "2"},
				}
			},
			fakes: func(f *detFakes) {
				f.gpu.reports("gpu-power", detSignals{"power_limit_w": 1400.0})
				f.gpu.reports("gpu-xid", detSignals{"xid_counts": map[string]any{"79": 2.0}})
			},
			want: detHealthy(),
		},
		{
			name:     "3.16 Less or equal: under the limit",
			platform: detGB300,
			spec:     func(d *detSpecDoc) { d.criterion("crit-gpu-power").operator = "LESS_THAN_OR_EQUAL" },
			fakes:    func(f *detFakes) { f.gpu.reports("gpu-power", detSignals{"power_limit_w": 1399.0}) },
			want:     detHealthy(),
		},
		{
			name:  "3.17 Not equal on a number: value differs",
			spec:  func(d *detSpecDoc) { d.criterion("crit-gpu-power").operator = "NOT_EQUAL" },
			fakes: func(f *detFakes) { f.gpu.reports("gpu-power", detSignals{"power_limit_w": 1100.0}) },
			want:  detHealthy(),
		},
		{
			name:  "3.18 Not equal on text: text differs",
			spec:  func(d *detSpecDoc) { d.criterion("crit-node-mode").operator = "NOT_EQUAL" },
			fakes: func(f *detFakes) { f.node.reports("node-mode", detSignals{"mode": "disabled"}) },
			want:  detHealthy(),
		},
		{
			name:  "3.19 Equal on true or false: value matches",
			spec:  func(d *detSpecDoc) { d.criterion("crit-node-maintenance").operator = "EQUAL" },
			fakes: func(f *detFakes) { f.node.reports("node-maintenance", detSignals{"pending": true}) },
			want:  detHealthy(),
		},
		{
			name: "3.20 Threshold is false",
			spec: func(d *detSpecDoc) { d.criterion("crit-node-maintenance").value = "false" },
			want: detUnhealthy(detIs("node-maintenance", engine.CheckFail)),
		},
		{
			name: "3.21 Threshold is empty text",
			spec: func(d *detSpecDoc) { d.criterion("crit-node-mode").value = `""` },
			want: detUnhealthy(detIs("node-mode", engine.CheckFail)),
		},
	})
}

// Area 4: Checks with no result, and the status that follows.
func TestDetection_ChecksWithNoResultAndTheStatusThatFollows(t *testing.T) {
	runDetEngineCases(t, []detEngineCase{
		{
			name: "4.1 Read error beats failing values",
			fakes: func(f *detFakes) {
				f.gpu.reportsError("gpu-power", "read failed")
				f.gpu.reports("gpu-power", detSignals{"power_limit_w": 1100.0})
			},
			want: detHealthy(detIs("gpu-power", engine.CheckNoResult)),
		},
		{
			name:  "4.2 Signal missing, other criterion holds",
			fakes: func(f *detFakes) { f.gpu.reportsNo("gpu-thermal", "fan_rpm") },
			want:  detHealthy(detIs("gpu-thermal", engine.CheckNoResult)),
		},
		{
			name: "4.3 Map signal is missing",
			fakes: func(f *detFakes) {
				f.gpu.reports("gpu-xid", detSignals{"other_counts": map[string]any{"79": 0.0}})
				f.gpu.reportsNo("gpu-xid", "xid_counts")
			},
			want: detHealthy(detIs("gpu-xid", engine.CheckNoResult)),
		},
		{
			name:     "4.4 Engine platform not in `valueByPlatform`",
			platform: detUnlistedPlat,
			want:     detHealthy(detIs("gpu-power", engine.CheckNoResult)),
		},
		{
			name:  "4.5 Number limit, text measured",
			fakes: func(f *detFakes) { f.gpu.reports("gpu-power", detSignals{"power_limit_w": "1200"}) },
			want:  detHealthy(detIs("gpu-power", engine.CheckNoResult)),
		},
		{
			name:  "4.6 Not equal, with the wrong type",
			fakes: func(f *detFakes) { f.node.reports("node-maintenance", detSignals{"pending": "no"}) },
			want:  detHealthy(detIs("node-maintenance", engine.CheckNoResult)),
		},
		{
			name:  "4.7 Map key on a signal that is not a map",
			fakes: func(f *detFakes) { f.gpu.reports("gpu-xid", detSignals{"xid_counts": 0.0}) },
			want:  detHealthy(detIs("gpu-xid", engine.CheckNoResult)),
		},
		{
			name: "4.8 Failure wins, failing criterion first",
			fakes: func(f *detFakes) {
				f.gpu.reports("gpu-thermal", detSignals{"temp_c": 95.0})
				f.gpu.reportsNo("gpu-thermal", "fan_rpm")
			},
			want: detUnhealthy(detIs("gpu-thermal", engine.CheckFail)),
		},
		{
			name: "4.9 Failure wins, unreadable criterion first",
			fakes: func(f *detFakes) {
				f.gpu.reportsNo("gpu-thermal", "temp_c")
				f.gpu.reports("gpu-thermal", detSignals{"fan_rpm": 500.0})
			},
			want: detUnhealthy(detIs("gpu-thermal", engine.CheckFail)),
		},
		{
			name: "4.10 Failure wins across checks",
			fakes: func(f *detFakes) {
				f.gpu.reports("gpu-power", detSignals{"power_limit_w": 1100.0})
				f.gpu.reportsError("gpu-xid", "read failed")
			},
			want: detUnhealthy(
				detIs("gpu-power", engine.CheckFail),
				detIs("gpu-xid", engine.CheckNoResult),
			),
		},
		{
			name: "4.11 One pass, nothing else",
			fakes: func(f *detFakes) {
				f.node.noMeasurements()
				f.gpu.reportsOnly("gpu-power")
			},
			want: detHealthy(
				detHolds(detTestNode,
					detMissingOnNode("node-maintenance"),
					detMissingOnNode("node-mode"),
				),
				detHolds(detTestGPU,
					detReported("gpu-power"),
					detMissingOnNode("gpu-xid"),
					detMissingOnNode("gpu-thermal"),
				),
			),
		},
		{
			name: "4.12 One failure, nothing else",
			fakes: func(f *detFakes) {
				f.node.noMeasurements()
				f.gpu.reportsOnly("gpu-power")
				f.gpu.reports("gpu-power", detSignals{"power_limit_w": 1100.0})
			},
			want: detUnhealthy(
				detIs("gpu-power", engine.CheckFail),
				detHolds(detTestNode,
					detMissingOnNode("node-maintenance"),
					detMissingOnNode("node-mode"),
				),
				detHolds(detTestGPU,
					detReported("gpu-power"),
					detMissingOnNode("gpu-xid"),
					detMissingOnNode("gpu-thermal"),
				),
			),
		},
		{
			name: "4.13 No pass and no failure",
			fakes: func(f *detFakes) {
				f.node.reportsOnly("node-maintenance")
				f.node.reportsError("node-maintenance", "maint read failed")
				f.gpu.noMeasurements()
			},
			want: detRunFailsBothCalled(
				detLogsCheckReason("node-maintenance", "maint read failed"),
				detLogsCheckReasons("node-mode", "gpu-xid", "gpu-power", "gpu-thermal"),
				detErrHolds("5", "maint read failed"),
			),
		},
		{
			name: "4.14 Map key is missing",
			fakes: func(f *detFakes) {
				f.gpu.reports("gpu-xid", detSignals{"xid_counts": map[string]any{"31": 5.0}})
			},
			want: detHealthy(detIs("gpu-xid", engine.CheckNoResult)),
		},
		{
			name: "4.15 Plugin value differs from declared type",
			fakes: func(f *detFakes) {
				f.gpu.reports("gpu-xid", detSignals{"xid_counts": map[string]any{"79": "zero"}})
			},
			want: detHealthy(detIs("gpu-xid", engine.CheckNoResult)),
		},
		{
			name:     "4.16 Unlisted platform, sibling criterion fails",
			platform: detUnlistedPlat,
			spec: func(d *detSpecDoc) {
				cr := d.criterion("crit-temp")
				cr.value = ""
				cr.valueByPlatform = []detPlatformValueDoc{
					{platform: detGB200, value: "90"},
					{platform: detGB300, value: "95"},
				}
			},
			fakes: func(f *detFakes) {
				f.gpu.reports("gpu-thermal", detSignals{"fan_rpm": 500.0})
			},
			want: detUnhealthy(
				detIs("gpu-power", engine.CheckNoResult),
				detIs("gpu-thermal", engine.CheckFail),
			),
		},
		{
			name:  "4.17 Signal is present but null",
			fakes: func(f *detFakes) { f.gpu.reports("gpu-power", detSignals{"power_limit_w": detNull}) },
			want:  detHealthy(detIs("gpu-power", engine.CheckNoResult)),
		},
		{
			name: "4.18 Map key is present but null",
			fakes: func(f *detFakes) {
				f.gpu.reports("gpu-xid", detSignals{"xid_counts": map[string]any{"79": detNull}})
			},
			want: detHealthy(detIs("gpu-xid", engine.CheckNoResult)),
		},
		{
			name:  "4.19 Boolean signal, number measured",
			fakes: func(f *detFakes) { f.node.reports("node-maintenance", detSignals{"pending": 0.0}) },
			want:  detHealthy(detIs("node-maintenance", engine.CheckNoResult)),
		},
		{
			name:  "4.20 Ordering operator, text measured",
			fakes: func(f *detFakes) { f.gpu.reports("gpu-thermal", detSignals{"temp_c": "70"}) },
			want:  detHealthy(detIs("gpu-thermal", engine.CheckNoResult)),
		},
		{
			name:     "4.21 Engine platform is empty",
			platform: detBlankPlat,
			want:     detHealthy(detIs("gpu-power", engine.CheckNoResult)),
		},
	})
}

// Area 5: Turning measurements into check results.
func TestDetection_TurningMeasurementsIntoCheckResults(t *testing.T) {
	runDetEngineCases(t, []detEngineCase{
		{
			// Five GPU checks, none missing on node: test-gpu holds one result
			// per measurement `two gpus` reports, and nothing else.
			name:  "5.1 Two GPUs, one short and unhealthy",
			fakes: func(f *detFakes) { f.gpu.twoGPUs() },
			want:  detUnhealthy(detIsOn("gpu-power", detUUIDB, engine.CheckFail)),
		},
		{
			// gpu-power is reported twice in a row: 1200, then 1100.
			name: "5.2 Same check reported twice",
			fakes: func(f *detFakes) {
				f.gpu.reportsOnly("gpu-xid", "gpu-power", "gpu-power", "gpu-thermal")
				f.gpu.nth("gpu-power", 2).Values["power_limit_w"] = 1100.0
			},
			want: detUnhealthy(detNthIs("gpu-power", 2, engine.CheckFail)),
		},
		{
			name:  "5.3 Measurements the test does not expect",
			fakes: func(f *detFakes) { f.gpu.extraMeasurements() },
			want: detHealthy(
				detHolds(detTestGPU,
					detReported("gpu-xid"),
					detReported("gpu-power"),
					detReported("gpu-thermal"),
				),
			),
		},
		{
			name:  "5.4 Left-out checks go last",
			fakes: func(f *detFakes) { f.gpu.reportsOnly("gpu-thermal") },
			want: detHealthy(
				detHolds(detTestGPU,
					detReported("gpu-thermal"),
					detMissingOnNode("gpu-xid"),
					detMissingOnNode("gpu-power"),
				),
			),
		},
		{
			// The expected result carries each measurement's messages, so the
			// message must come back on the node-mode result, which is PASS.
			name:  "5.5 Messages do not decide",
			fakes: func(f *detFakes) { f.node.m("node-mode").Messages = []string{"FAILED: critical"} },
			want:  detHealthy(),
		},
		{
			name:  "5.6 GPU with an empty UUID",
			fakes: func(f *detFakes) { f.gpu.m("gpu-power").Entity = detGPUBlankEntity() },
			want:  detRunFailsBothCalled(),
		},
	})
}

// Area 6: Runs that end in an error.
func TestDetection_RunsThatEndInAnError(t *testing.T) {
	runDetEngineCases(t, []detEngineCase{
		{
			name:       "6.1 No suite IDs",
			noSuiteIDs: true,
			want:       detRunFailsNoneCalled(),
		},
		{
			name:    "6.2 Known suite, then unknown suite",
			request: []string{detSuiteMain, detSuiteMissing},
			want:    detRunFailsNoneCalled(),
		},
		{
			name:        "6.3 Context cancelled before the call",
			cancelFirst: true,
			want:        detRunFailsNoneCalled(),
		},
		{
			name:          "6.4 Caller cancels during a test",
			fakes:         func(f *detFakes) { f.node.waitsForContextEnd() },
			cancelOnStart: detFakeNode,
			want:          detRunFailsFirstCalled(detSawContextEnd(detFakeNode)),
		},
		{
			name:  "6.5 Test timeout passes",
			spec:  func(d *detSpecDoc) { d.test(detTestNode).timeoutSec = "1" },
			fakes: func(f *detFakes) { f.node.waitsForContextEnd() },
			want: detRunFailsFirstCalled(
				detDeadlineAfter(detFakeNode, time.Second),
				detRunTookAtLeast(time.Second),
			),
		},
		{
			name:  "6.6 First plugin reports an error",
			fakes: func(f *detFakes) { f.node.pluginError() },
			want:  detRunFailsFirstCalled(detLogHolds("partial")),
		},
		{
			name:  "6.7 Second plugin reports an error",
			fakes: func(f *detFakes) { f.gpu.pluginError() },
			want:  detRunFailsBothCalled(detLogHolds("partial")),
		},
		{
			name:  "6.8 Failed plugin's raw output over 1 MiB",
			fakes: func(f *detFakes) { f.node.longPluginError() },
			want:  detRunFailsFirstCalled(detLogHolds("RAW-END"), detLogLacks("RAW-START")),
		},
		{
			name:  "6.9 Plugin returns another kind of error",
			fakes: func(f *detFakes) { f.node.plainError() },
			want:  detRunFailsFirstCalled(),
		},
		{
			name:  "6.10 Plugin returns nothing",
			fakes: func(f *detFakes) { f.node.returnsNothing() },
			want:  detRunFailsFirstCalled(),
		},
		{
			name:  "6.11 Empty plugin version",
			fakes: func(f *detFakes) { f.node.response.PluginVersion = "" },
			want:  detRunFailsFirstCalled(),
		},
		{
			name:  "6.12 Measurement with no check ID",
			fakes: func(f *detFakes) { f.node.response.Measurements[0].CheckID = "" },
			want:  detRunFailsFirstCalled(),
		},
		{
			name:  "6.13 Entity with nothing set",
			fakes: func(f *detFakes) { f.node.m("node-mode").Entity = api.Entity{} },
			want:  detRunFailsFirstCalled(),
		},
		{
			name: "6.14 Entity with both set",
			fakes: func(f *detFakes) {
				f.node.m("node-mode").Entity = api.Entity{
					Node: detNodeEntity().Node,
					GPU:  detGPUAEntity().GPU,
				}
			},
			want: detRunFailsFirstCalled(),
		},
	})
}

// ---------------------------------------------------------------------------
// Area 7: Running real plugin executables
// ---------------------------------------------------------------------------

// detExecCase is one row of Area 7.
type detExecCase struct {
	name string

	// Input: only what the row changes from the default setup.
	spec    func(d *detSpecDoc)
	plugins func(e *detExecEnv)
	setEnv  string // value for detExecEnvVar set with t.Setenv before the run

	// Expected output.
	constructorFails bool
	errContains      string              // text the constructor's or the run's error holds
	wantStatus       engine.HealthStatus // set for 7.1, 7.2, and 7.9 to 7.11
	failChecks       []string
	wantCalled       []string
	logHolds         []string
	minRun           time.Duration
	wantReady        bool
	wantSignal       string
	wantChildGone    bool
}

func detExecSetupEngine(t *testing.T, tc detExecCase) (*detExecEnv, *engine.Detection, *detLogBuffer, bool) {
	t.Helper()
	if tc.setEnv != "" {
		t.Setenv(detExecEnvVar, tc.setEnv)
	}
	env := detExecNewEnv(t)
	if tc.plugins != nil {
		tc.plugins(env)
	}
	env.stage()

	doc := newDetSpecDoc(t)
	if tc.spec != nil {
		tc.spec(doc)
	}
	text := doc.yaml()
	spec, err := engine.ParseSpec([]byte(text))
	if err != nil {
		t.Fatalf("ParseSpec returned an error: %v\nspec:\n%s", err, text)
	}

	logger, logs := newDetLogger()
	resolver := &runner.TestPluginDirResolver{Dir: env.pluginDir, Logger: logger}
	det, err := engine.NewDetection(spec, detGB200, resolver, engine.WithLogger(logger))
	if tc.constructorFails {
		if det != nil || err == nil {
			t.Errorf("NewDetection returned engine %v and error %v; want no engine and an error", det, err)
		} else if tc.errContains != "" && !strings.Contains(err.Error(), tc.errContains) {
			t.Errorf("NewDetection error %q does not name %q", err.Error(), tc.errContains)
		}
		detExecAssertCalls(t, env, nil)
		return env, nil, logs, false
	}
	if err != nil || det == nil {
		t.Fatalf("NewDetection returned engine %v and error %v; want an engine and no error", det, err)
	}
	return env, det, logs, true
}

func detExecExecuteRun(t *testing.T, det *engine.Detection) (detRunOutcome, time.Duration) {
	t.Helper()
	suiteIDs := []string{detSuiteMain}
	req := engine.DetectionRequest{SuiteIDs: suiteIDs}
	suiteIDsBefore := slices.Clone(suiteIDs)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan detRunOutcome, 1)
	runStart := time.Now()
	go func() {
		result, err := det.RunTestSuite(ctx, req)
		done <- detRunOutcome{result, err}
	}()
	out := detAwait(t, done, "RunTestSuite")
	elapsed := time.Since(runStart)

	// Result or error, never both.
	if (out.result != nil) == (out.err != nil) {
		t.Errorf("RunTestSuite returned result %+v and error %v; want exactly one of the two", out.result, out.err)
	}
	// Request untouched.
	if diff := cmp.Diff(suiteIDsBefore, req.SuiteIDs); diff != "" {
		t.Errorf("the request's suite IDs changed during the run (-before +after):\n%s", diff)
	}
	return out, elapsed
}

func detExecAssertOutcome(t *testing.T, tc detExecCase, wantResult *engine.DetectionResult, out detRunOutcome) {
	t.Helper()
	if wantResult != nil {
		if out.err != nil || out.result == nil {
			t.Errorf("RunTestSuite returned result %+v and error %v; want a result and no error", out.result, out.err)
		} else {
			detAssertResult(t, wantResult, out.result)
		}
		return
	}
	if out.result != nil || out.err == nil {
		t.Errorf("RunTestSuite returned result %+v and error %v; want no result and an error", out.result, out.err)
		return
	}
	if tc.errContains != "" && !strings.Contains(out.err.Error(), tc.errContains) {
		t.Errorf("RunTestSuite error %q does not name %q", out.err.Error(), tc.errContains)
	}
}

func detExecAssertSignalAndTiming(t *testing.T, tc detExecCase, calls []detExecCall, elapsed time.Duration) {
	t.Helper()
	if tc.minRun > 0 && elapsed < tc.minRun {
		t.Errorf("the run took %v; want at least %v", elapsed, tc.minRun)
	}
	if tc.wantReady {
		if len(calls) == 0 || !calls[0].ready {
			t.Errorf("%s did not write its ready marker before waiting", detFakeNode)
		}
	}
	if tc.wantSignal != "" {
		gotSig := ""
		if len(calls) > 0 {
			gotSig = calls[0].signal
		}
		if gotSig != tc.wantSignal {
			t.Errorf("%s recorded signal %q; want %q", detFakeNode, gotSig, tc.wantSignal)
		}
	}
}

func detExecAssertEnvAndChild(t *testing.T, tc detExecCase, calls []detExecCall) {
	t.Helper()
	if tc.setEnv != "" {
		c, ok := detExecFindCall(calls, detFakeNode)
		if !ok {
			t.Errorf("%s was not called; cannot check %s", detFakeNode, detExecEnvVar)
		} else if c.env != tc.setEnv {
			t.Errorf("%s recorded %s=%q; want %q", detFakeNode, detExecEnvVar, c.env, tc.setEnv)
		}
	}
	if tc.wantChildGone {
		c, ok := detExecFindCall(calls, detFakeNode)
		if !ok || c.childPID <= 0 {
			t.Errorf("%s did not record a child PID", detFakeNode)
		}
		// detExecAssertCalls already waited for c.childPID to be gone via
		// detExecAssertProcessGone.
	}
}

func detExecRunCase(t *testing.T, tc detExecCase) {
	env, det, logs, ok := detExecSetupEngine(t, tc)
	if !ok {
		return
	}
	var wantResult *engine.DetectionResult
	if tc.wantStatus != "" {
		wantResult = detExecWantResult(t, tc.wantStatus, env, []string{detTestNode, detTestGPU}, tc.failChecks...)
	}

	out, elapsed := detExecExecuteRun(t, det)
	calls := detExecAssertCalls(t, env, tc.wantCalled)
	detExecAssertOutcome(t, tc, wantResult, out)
	detExecAssertSignalAndTiming(t, tc, calls, elapsed)
	detExecAssertEnvAndChild(t, tc, calls)
	detAssertLog(t, "Detection", logs.String(), tc.logHolds, nil)
}

func detExecFindCall(calls []detExecCall, name string) (detExecCall, bool) {
	for _, c := range calls {
		if c.name == name {
			return c, true
		}
	}
	return detExecCall{}, false
}

func detExecAssertCallOrder(t *testing.T, env *detExecEnv, calls []detExecCall, wantCalled []string) {
	t.Helper()
	var gotCalled []string
	for _, c := range calls {
		gotCalled = append(gotCalled, c.name)
	}
	if diff := cmp.Diff(wantCalled, gotCalled, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("fake plugin executables called, in order (-want +got):\n%s", diff)
	}

	var wantEvents []string
	for _, name := range wantCalled {
		wantEvents = append(wantEvents, "start "+name, "exit "+name)
	}
	if diff := cmp.Diff(wantEvents, env.events(), cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("executable start/exit order (-want +got):\n%s", diff)
	}
}

func detExecAssertCallStdin(t *testing.T, env *detExecEnv, c detExecCall, fromSpec detSpecCall) {
	t.Helper()
	if err := detValidateJSON(t, env.reqSchema, c.stdin); err != nil {
		t.Errorf("%s stdin failed %s: %v\nstdin: %s", c.name, detRequestSchemaFile, err, c.stdin)
	}
	var rawEnv struct {
		Request map[string]json.RawMessage `json:"request"`
	}
	if err := json.Unmarshal(c.stdin, &rawEnv); err != nil {
		t.Errorf("%s stdin is not a single JSON object that holds a request object: %v\nstdin: %s", c.name, err, c.stdin)
	} else {
		if _, hasTimeout := rawEnv.Request["timeout_sec"]; hasTimeout {
			t.Errorf("%s stdin request carries timeout_sec; want it omitted\nstdin: %s", c.name, c.stdin)
		}
		rawParams, hasParams := rawEnv.Request["params"]
		if !hasParams {
			t.Errorf("%s stdin request omits params\nstdin: %s", c.name, c.stdin)
		} else if strings.TrimSpace(string(rawParams)) == "null" {
			t.Errorf("%s stdin request sends null params; want JSON object\nstdin: %s", c.name, c.stdin)
		}
	}
	var gotEnv api.TestPluginRequestEnvelope
	if err := json.Unmarshal(c.stdin, &gotEnv); err != nil {
		t.Errorf("%s stdin decode as TestPluginRequestEnvelope: %v\nstdin: %s", c.name, err, c.stdin)
		return
	}
	// No EquateEmpty here: omitted params must arrive as {} (non-nil empty map).
	wantEnv := api.TestPluginRequestEnvelope{
		SchemaVersion: api.TestPluginSchemaVersion,
		Request: &api.TestPluginRequest{
			TestID: fromSpec.testID,
			Params: fromSpec.params,
		},
	}
	if diff := cmp.Diff(wantEnv, gotEnv); diff != "" {
		t.Errorf("%s stdin request envelope (-want +got):\n%s", c.name, diff)
	}
}

func detExecAssertSingleCall(t *testing.T, env *detExecEnv, c detExecCall) {
	t.Helper()
	if c.startNS <= 0 {
		t.Errorf("%s did not record a start time", c.name)
	}
	if c.exitNS <= 0 {
		t.Errorf("%s did not record an exit time", c.name)
	}
	fromSpec, ok := detSpecCalls[c.name]
	if !ok {
		return
	}
	if diff := cmp.Diff(fromSpec.args, c.args, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("%s CLI args (-want +got):\n%s", c.name, diff)
	}
	detExecAssertCallStdin(t, env, c, fromSpec)
}

func detExecAssertCalls(t *testing.T, env *detExecEnv, wantCalled []string) []detExecCall {
	t.Helper()
	calls := env.calls()
	detExecAssertCallOrder(t, env, calls, wantCalled)
	for _, c := range calls {
		detExecAssertSingleCall(t, env, c)
	}
	for _, c := range calls {
		detExecAssertProcessGone(t, c.name, c.pid)
		if c.childPID > 0 {
			detExecAssertProcessGone(t, c.name+" child", c.childPID)
		}
	}
	return calls
}

// Area 7: Running real plugin executables.
func TestDetection_RealPluginExecutables(t *testing.T) {
	cases := []detExecCase{
		{
			name:       "7.1 Healthy executable plugins",
			wantStatus: engine.Healthy,
			wantCalled: []string{detFakeNode, detFakeGPU},
		},
		{
			name: "7.2 Unhealthy executable plugin",
			plugins: func(e *detExecEnv) {
				e.setSignal(detFakeGPU, "gpu-power", "power_limit_w", 1100.0)
			},
			wantStatus: engine.Unhealthy,
			failChecks: []string{"gpu-power"},
			wantCalled: []string{detFakeNode, detFakeGPU},
		},
		{
			name:             "7.3 Missing plugin file",
			plugins:          func(e *detExecEnv) { e.setMissing(detFakeNode) },
			constructorFails: true,
			errContains:      detFakeNode,
		},
		{
			name:             "7.4 Non-executable plugin file",
			plugins:          func(e *detExecEnv) { e.setNonExecutable(detFakeNode) },
			constructorFails: true,
			errContains:      detFakeNode,
		},
		{
			name:       "7.5 Plugin exits 1 with an error envelope",
			plugins:    func(e *detExecEnv) { e.setPluginError(detFakeNode, 1) },
			wantCalled: []string{detFakeNode},
			logHolds:   []string{"partial"},
		},
		{
			name:       "7.6 Plugin exits with another non-zero exit code",
			plugins:    func(e *detExecEnv) { e.setExitCode(detFakeNode, 2) },
			wantCalled: []string{detFakeNode},
		},
		{
			name:       "7.7 Plugin writes non-JSON stdout on exit 0",
			plugins:    func(e *detExecEnv) { e.setNonJSON(detFakeNode) },
			wantCalled: []string{detFakeNode},
		},
		{
			name:       "7.8 Plugin exceeds `timeoutSec`",
			spec:       func(d *detSpecDoc) { d.test(detTestNode).timeoutSec = "1" },
			plugins:    func(e *detExecEnv) { e.setWaitSignal(detFakeNode) },
			wantCalled: []string{detFakeNode},
			minRun:     time.Second,
			wantReady:  true,
			wantSignal: "TERM",
		},
		{
			name:       "7.9 Plugin inherits the engine's environment",
			setEnv:     "from-detection-test",
			wantStatus: engine.Healthy,
			wantCalled: []string{detFakeNode, detFakeGPU},
		},
		{
			name:          "7.10 Plugin leaves a child running on exit 0",
			plugins:       func(e *detExecEnv) { e.setLeaveChild(detFakeNode) },
			wantStatus:    engine.Healthy,
			wantCalled:    []string{detFakeNode, detFakeGPU},
			wantChildGone: true,
		},
		{
			name:       "7.11 Plugin writes to stderr on exit 0",
			plugins:    func(e *detExecEnv) { e.setStderr(detFakeNode, detExecStderrMarker) },
			wantStatus: engine.Healthy,
			wantCalled: []string{detFakeNode, detFakeGPU},
			logHolds:   []string{detExecStderrMarker},
		},
		{
			name:        "7.12 Plugin answers in another schema version",
			plugins:     func(e *detExecEnv) { e.setOtherSchemaVersion(detFakeNode) },
			wantCalled:  []string{detFakeNode},
			errContains: "schema_version",
		},
		{
			name:        "7.13 Plugin exits 0 with an error envelope",
			plugins:     func(e *detExecEnv) { e.setPluginError(detFakeNode, 0) },
			wantCalled:  []string{detFakeNode},
			errContains: "error body",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { detExecRunCase(t, tc) })
	}
}
