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
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/internal/plugin/runner"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"
)

const (
	// defaultTestTimeout applies to a test whose timeoutSec is unset.
	defaultTestTimeout = 60 * time.Second
	// maxLoggedRawOutput caps how much of a failed plugin's raw output is
	// logged. The end is kept, since that is where tools say why they failed.
	maxLoggedRawOutput = 1 << 20
)

// Detection is the stage engine that runs health check suites. It runs each
// test's plugin, checks the measurements against the criteria in the spec, and
// decides pass or fail itself; plugins only collect data.
type Detection struct {
	platform string
	suites   map[string][]string // suite ID to test IDs, in spec order
	tests    map[string]*detectionTest
	logger   *slog.Logger
}

var _ DetectionEngine = (*Detection)(nil)

// detectionTest is one testRegistry entry with its plugin resolved.
type detectionTest struct {
	spec    TestSpec
	plugin  api.TestPlugin
	timeout time.Duration
	checks  map[string]CheckSpec // by check ID
}

// DetectionOption configures a Detection engine beyond the spec.
type DetectionOption interface {
	applyDetection(*Detection)
}

func (o LoggerOption) applyDetection(d *Detection) {
	if o.logger != nil {
		d.logger = o.logger
	}
}

// NewTestPluginDirResolver returns the production test plugin resolver: it
// resolves a testRegistry[].plugin name to the executable of that name in dir
// and runs it as a child process over the test plugin wire protocol. The
// plugin's stderr goes to logger; a nil logger discards it. Pass the result as
// Config.TestPlugins or to NewDetection.
func NewTestPluginDirResolver(dir string, logger *slog.Logger) api.TestPluginResolver {
	return &runner.TestPluginDirResolver{Dir: dir, Logger: logger}
}

// NewDetection returns a Detection engine that runs the tests in spec on
// platform (for example gb200), with plugins from resolver. It checks the
// testSuites and testRegistry sections and resolves every test's plugin, so a
// bad spec or a missing plugin fails here and nothing runs.
func NewDetection(spec *HealthRecoverySpec, platform string, resolver api.TestPluginResolver, opts ...DetectionOption) (*Detection, error) {
	if spec == nil {
		return nil, errors.New("detection: spec is nil")
	}
	if resolver == nil {
		return nil, errors.New("detection: plugin resolver is nil")
	}
	tests, err := buildDetectionTests(spec, resolver)
	if err != nil {
		return nil, err
	}
	suites, err := buildDetectionSuites(spec.TestSuites, tests)
	if err != nil {
		return nil, err
	}
	d := &Detection{
		platform: platform,
		suites:   suites,
		tests:    tests,
		logger:   slog.New(slog.DiscardHandler),
	}
	for _, opt := range opts {
		opt.applyDetection(d)
	}
	return d, nil
}

func buildDetectionTests(spec *HealthRecoverySpec, resolver api.TestPluginResolver) (map[string]*detectionTest, error) {
	tests := make(map[string]*detectionTest, len(spec.TestRegistry))
	checkTest := make(map[string]string) // check ID to the test that owns it
	for i, ts := range spec.TestRegistry {
		if ts.ID == "" {
			return nil, fmt.Errorf("detection: testRegistry[%d].id is empty", i)
		}
		if _, dup := tests[ts.ID]; dup {
			return nil, fmt.Errorf("detection: duplicate testRegistry id %q", ts.ID)
		}
		t, err := newDetectionTest(ts, spec.Metadata.TargetPlatform, resolver, checkTest)
		if err != nil {
			return nil, fmt.Errorf("detection: testRegistry[%q]: %v", ts.ID, err)
		}
		tests[ts.ID] = t
	}
	return tests, nil
}

func buildDetectionSuites(specs []TestSuite, tests map[string]*detectionTest) (map[string][]string, error) {
	suites := make(map[string][]string, len(specs))
	for i, s := range specs {
		if s.ID == "" {
			return nil, fmt.Errorf("detection: testSuites[%d].id is empty", i)
		}
		if _, dup := suites[s.ID]; dup {
			return nil, fmt.Errorf("detection: duplicate testSuites id %q", s.ID)
		}
		if len(s.Tests) == 0 {
			return nil, fmt.Errorf("detection: testSuites[%q] has no tests", s.ID)
		}
		seenTests := make(map[string]bool, len(s.Tests))
		for _, id := range s.Tests {
			if _, ok := tests[id]; !ok {
				return nil, fmt.Errorf("detection: testSuites[%q] names unknown test %q", s.ID, id)
			}
			if seenTests[id] {
				return nil, fmt.Errorf("detection: testSuites[%q] lists test %q more than once", s.ID, id)
			}
			seenTests[id] = true
		}
		suites[s.ID] = slices.Clone(s.Tests)
	}
	return suites, nil
}

// newDetectionTest checks one testRegistry entry and resolves its plugin.
// checkTest maps every check ID seen so far to its test, since check IDs are
// unique across the whole registry.
func newDetectionTest(ts TestSpec, targetPlatforms []string, resolver api.TestPluginResolver, checkTest map[string]string) (*detectionTest, error) {
	// The plugin name is joined to the plugin directory in production, so it
	// must not be able to point anywhere else.
	if !isTestPluginName(ts.Plugin) {
		return nil, fmt.Errorf("plugin %q must be a file name", ts.Plugin)
	}
	if ts.Intrusiveness != "PASSIVE" {
		return nil, fmt.Errorf("intrusiveness %q must be PASSIVE", ts.Intrusiveness)
	}
	if len(ts.Checks) == 0 {
		return nil, errors.New("no checks")
	}
	timeout, err := testTimeout(ts.TimeoutSec)
	if err != nil {
		return nil, err
	}
	t := &detectionTest{
		spec:    ts,
		timeout: timeout,
		checks:  make(map[string]CheckSpec, len(ts.Checks)),
	}
	for i, c := range ts.Checks {
		if err := validateDetectionCheck(i, c, ts.ID, targetPlatforms, checkTest); err != nil {
			return nil, err
		}
		t.checks[c.ID] = c
	}
	p, err := resolver.Resolve(ts.Plugin)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, fmt.Errorf("resolver returned no plugin for %q", ts.Plugin)
	}
	t.plugin = p
	return t, nil
}

func isTestPluginName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.Contains(name, "/")
}

func validateDetectionCheck(idx int, c CheckSpec, testID string, targetPlatforms []string, checkTest map[string]string) error {
	if c.ID == "" {
		return fmt.Errorf("checks[%d].id is empty", idx)
	}
	if owner, dup := checkTest[c.ID]; dup {
		return fmt.Errorf("check %q is already listed under test %q", c.ID, owner)
	}
	checkTest[c.ID] = testID
	signals, err := validateCheckSignals(c)
	if err != nil {
		return err
	}
	return validateCheckCriteria(c, signals, targetPlatforms)
}

func validateCheckSignals(c CheckSpec) (map[string]string, error) {
	if len(c.EmittedValues) == 0 {
		return nil, fmt.Errorf("check %q has no emittedValues", c.ID)
	}
	signals := make(map[string]string, len(c.EmittedValues))
	for j, sig := range c.EmittedValues {
		if sig.Name == "" {
			return nil, fmt.Errorf("check %q emittedValues[%d].name is empty", c.ID, j)
		}
		if _, dup := signals[sig.Name]; dup {
			return nil, fmt.Errorf("check %q emittedValues repeats %q", c.ID, sig.Name)
		}
		if !isValidSignalType(sig.Type) {
			return nil, fmt.Errorf("check %q emittedValues[%q] has unknown type %q", c.ID, sig.Name, sig.Type)
		}
		signals[sig.Name] = sig.Type
	}
	return signals, nil
}

func validateCheckCriteria(c CheckSpec, signals map[string]string, targetPlatforms []string) error {
	if len(c.Criteria) == 0 {
		return fmt.Errorf("check %q has no criteria", c.ID)
	}
	seenCritIDs := make(map[string]bool, len(c.Criteria))
	for j, cr := range c.Criteria {
		if cr.ID == "" {
			return fmt.Errorf("check %q criteria[%d].id is empty", c.ID, j)
		}
		if seenCritIDs[cr.ID] {
			return fmt.Errorf("check %q repeats criterion id %q", c.ID, cr.ID)
		}
		seenCritIDs[cr.ID] = true
		sigType, ok := signals[cr.Signal]
		if !ok {
			return fmt.Errorf("check %q criteria[%q] references unknown signal %q", c.ID, cr.ID, cr.Signal)
		}
		if err := validateCriterion(cr, sigType, targetPlatforms); err != nil {
			return fmt.Errorf("check %q criteria[%q]: %v", c.ID, cr.ID, err)
		}
	}
	return nil
}

// testTimeout returns how long a test's plugin may run: the default when
// timeoutSec is unset, or else that many seconds, which must be at least 1.
func testTimeout(timeoutSec *int) (time.Duration, error) {
	if timeoutSec == nil {
		return defaultTestTimeout, nil
	}
	if *timeoutSec < 1 {
		return 0, fmt.Errorf("timeoutSec %d must be at least 1", *timeoutSec)
	}
	return time.Duration(*timeoutSec) * time.Second, nil
}

// RunTestSuite runs every test in the requested suites, once each, in suite
// and test order, and returns every check result and the overall status. It
// returns an error and no result if the request names an unknown suite, ctx
// ends, any test fails to run, or no check passed or failed. The run stops at
// the first test that fails to run.
func (d *Detection) RunTestSuite(ctx context.Context, req DetectionRequest) (*DetectionResult, error) {
	order, err := d.resolveTestOrder(req.SuiteIDs)
	if err != nil {
		return nil, err
	}

	res := &DetectionResult{Status: Healthy}
	passed := false
	var noResult []CheckResult
	for _, id := range order {
		// Checked before each test so that a cancelled run starts no plugin.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		tr, err := d.runTest(ctx, d.tests[id])
		if err != nil {
			return nil, fmt.Errorf("test %q: %w", id, err)
		}
		recordCheckOutcomes(res, tr.Checks, &passed, &noResult)
		res.Tests = append(res.Tests, *tr)
	}
	if res.Status == Healthy && !passed {
		return nil, d.noResultError(noResult)
	}
	return res, nil
}

func (d *Detection) resolveTestOrder(suiteIDs []string) ([]string, error) {
	if len(suiteIDs) == 0 {
		return nil, errors.New("no test suites requested")
	}
	var order []string
	seen := make(map[string]bool)
	for _, suiteID := range suiteIDs {
		tests, ok := d.suites[suiteID]
		if !ok {
			return nil, fmt.Errorf("unknown test suite %q", suiteID)
		}
		for _, id := range tests {
			if !seen[id] {
				seen[id] = true
				order = append(order, id)
			}
		}
	}
	return order, nil
}

func recordCheckOutcomes(res *DetectionResult, checks []CheckResult, passed *bool, noResult *[]CheckResult) {
	for _, c := range checks {
		switch c.Result {
		case CheckFail:
			res.Status = Unhealthy
		case CheckPass:
			*passed = true
		case CheckNoResult:
			*noResult = append(*noResult, c)
		}
	}
}

func (d *Detection) noResultError(noResult []CheckResult) error {
	for _, c := range noResult {
		d.logger.Warn("check had no result", "check_id", c.CheckID, "reason", c.Error)
	}
	if len(noResult) == 0 {
		return errors.New("no check passed or failed")
	}
	first := noResult[0]
	return fmt.Errorf("no check passed or failed (%d checks had no result; first: %s: %s)", len(noResult), first.CheckID, first.Error)
}

// runTest calls one test's plugin and evaluates what it reported.
func (d *Detection) runTest(ctx context.Context, t *detectionTest) (*TestResult, error) {
	params := maps.Clone(t.spec.Parameters)
	if params == nil {
		params = map[string]string{}
	}
	req := api.TestPluginRequest{
		TestID: t.spec.ID,
		Params: params,
	}
	tctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	d.logger.Debug("running test", "test_id", t.spec.ID, "plugin", t.spec.Plugin)
	resp, err := t.plugin.Run(tctx, slices.Clone(t.spec.Args), req)
	if err != nil {
		var pluginErr *api.TestPluginError
		if errors.As(err, &pluginErr) {
			d.logRawOutput(t, pluginErr.RawOutput)
		}
		return nil, fmt.Errorf("plugin %q: %w", t.spec.Plugin, err)
	}
	if resp == nil {
		return nil, fmt.Errorf("plugin %q returned no response", t.spec.Plugin)
	}
	// A plugin that answers after its deadline has still timed out.
	if err := tctx.Err(); err != nil {
		return nil, fmt.Errorf("plugin %q: %w", t.spec.Plugin, err)
	}
	if err := resp.Validate(); err != nil {
		d.logRawOutput(t, resp.RawOutput)
		return nil, fmt.Errorf("plugin %q: bad response: %v", t.spec.Plugin, err)
	}

	tr := &TestResult{TestID: t.spec.ID, PluginVersion: resp.PluginVersion, RawOutput: resp.RawOutput}
	reported := make(map[string]bool)
	for _, m := range resp.Measurements {
		c, ok := t.checks[m.CheckID]
		if !ok {
			// Not a check this test expects. It stays in RawOutput only.
			continue
		}
		reported[m.CheckID] = true
		tr.Checks = append(tr.Checks, evaluateCheck(c, m, d.platform))
	}
	for _, c := range t.spec.Checks {
		if !reported[c.ID] {
			tr.Checks = append(tr.Checks, CheckResult{
				Entity:  Entity{Node: &NodeRef{}},
				CheckID: c.ID,
				Result:  CheckNoResult,
				Error:   "the plugin reported no measurement for this check",
			})
		}
	}
	return tr, nil
}

// logRawOutput logs the end of a failed plugin's raw output.
func (d *Detection) logRawOutput(t *detectionTest, raw string) {
	if len(raw) > maxLoggedRawOutput {
		raw = raw[len(raw)-maxLoggedRawOutput:]
		for len(raw) > 0 && !utf8.RuneStart(raw[0]) {
			raw = raw[1:]
		}
	}
	d.logger.Warn("test plugin failed", "test_id", t.spec.ID, "plugin", t.spec.Plugin, "raw_output", raw)
}

// evaluateCheck turns one measurement into a check result. A measurement
// error gives NO_RESULT without looking at the values. Otherwise any failing
// criterion gives FAIL, else any criterion that could not be evaluated gives
// NO_RESULT, else PASS.
func evaluateCheck(c CheckSpec, m api.Measurement, platform string) CheckResult {
	res := CheckResult{
		Entity:   resultEntity(m.Entity),
		CheckID:  m.CheckID,
		Values:   m.Values,
		Messages: m.Messages,
	}
	if m.Error != "" {
		res.Result = CheckNoResult
		res.Error = m.Error
		return res
	}
	var unknown []string
	for _, cr := range c.Criteria {
		ok, err := evaluateCriterion(cr, m.Values, platform)
		switch {
		case err != nil:
			unknown = append(unknown, err.Error())
		case !ok:
			res.Result = CheckFail
			return res
		}
	}
	if len(unknown) > 0 {
		res.Result = CheckNoResult
		res.Error = strings.Join(unknown, "; ")
		return res
	}
	res.Result = CheckPass
	return res
}

// resultEntity converts a plugin entity to an engine entity.
func resultEntity(e api.Entity) Entity {
	if e.GPU == nil {
		return Entity{Node: &NodeRef{}}
	}
	return Entity{GPU: &GPURef{UUID: e.GPU.UUID}}
}
