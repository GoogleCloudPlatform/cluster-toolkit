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

// Fixtures for the Detection contract tests:
// the fixture spec, the fake plugins and their behaviors, the entities, and
// the expected output labels.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/engine"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/santhosh-tekuri/jsonschema/v5"
	"gopkg.in/yaml.v3"
)

// Shared fixture vocabulary names.
const (
	detSuiteMain    = "suite-main"
	detSuiteOverlap = "suite-overlap"
	detSuiteMissing = "suite-missing"

	detTestNode    = "test-node"
	detTestGPU     = "test-gpu"
	detTestExtra   = "test-extra"
	detTestMissing = "test-missing"

	detFakeNode  = "fake-node"
	detFakeGPU   = "fake-gpu"
	detFakeExtra = "fake-extra"

	detGB200        = "gb200"
	detGB300        = "gb300"
	detUnlistedPlat = "unlisted-plat"
	// detBlankPlat is `blank-plat`, the empty platform. A row that leaves its
	// platform empty gets gb200, so a row asks for the empty platform by this
	// name and the shared runner passes "" to the constructor.
	detBlankPlat = "blank-plat"

	detUUIDA = "GPU-aaaa"
	detUUIDB = "GPU-bbbb"

	detRequestSchemaFile  = "test_plugin_request.v1.schema.json"
	detResponseSchemaFile = "test_plugin_response.v1.schema.json"
	detSpecSchemaFile     = "health_recovery_spec.v1alpha1.schema.json"

	// detDefaultTimeout is the timeout of a test that sets none.
	detDefaultTimeout = 60 * time.Second
	// detWaitLimit bounds every wait that might never end. Its only job is to
	// fail the test.
	detWaitLimit = 30 * time.Second

	detMiB = 1 << 20
)

func detCompileSchema(t *testing.T, name string) *jsonschema.Schema {
	t.Helper()
	p := filepath.Join("..", "..", "..", "spec", "schema", name)
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read schema %s: %v", name, err)
	}
	c := jsonschema.NewCompiler()
	c.Draft = jsonschema.Draft2020
	url := "file:///schemas/" + name
	if err := c.AddResource(url, bytes.NewReader(raw)); err != nil {
		t.Fatalf("add schema %s: %v", name, err)
	}
	s, err := c.Compile(url)
	if err != nil {
		t.Fatalf("compile schema %s: %v", name, err)
	}
	return s
}

func detValidateJSON(t *testing.T, schema *jsonschema.Schema, data []byte) error {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return err
	}
	return schema.Validate(v)
}

// detAwait returns the next value from ch, or fails the test after
// detWaitLimit.
func detAwait[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	limit := time.NewTimer(detWaitLimit)
	defer limit.Stop()
	var zero T
	select {
	case v := <-ch:
		return v
	case <-limit.C:
		t.Fatalf("%s did not finish within %v", what, detWaitLimit)
	}
	return zero
}

// detPadded returns size bytes of text that begin with head and end with tail.
func detPadded(head, tail string, size int) string {
	return head + strings.Repeat("x", size-len(head)-len(tail)) + tail
}

// ---------------------------------------------------------------------------
// Fixture spec
// ---------------------------------------------------------------------------

// detSpecDoc is the fixture spec as data, so that a row can change one thing
// before the spec is written out as YAML and parsed.
type detSpecDoc struct {
	t      *testing.T
	suites []detSuiteDoc
	tests  []detTestDoc
}

type detSuiteDoc struct {
	id    string
	tests []string
}

type detTestDoc struct {
	id            string
	plugin        string
	args          []string
	intrusiveness string
	timeoutSec    string // YAML text; empty leaves the field out
	extraField    string // raw YAML line inside the test entry, when set
	parameters    map[string]string
	checks        []detCheckDoc
}

type detCheckDoc struct {
	id            string
	emittedValues []detSignalDoc
	criteria      []detCriterionDoc
}

type detSignalDoc struct {
	name, typ, unit string
}

type detPlatformValueDoc struct {
	platform string
	value    string // YAML text of the limit
}

type detCriterionDoc struct {
	id              string
	signal          string
	key             string
	operator        string
	value           string // YAML text of the limit; empty leaves the field out
	valueByPlatform []detPlatformValueDoc
}

// newDetSpecDoc returns the shared fixture spec: two suites, three
// tests, six checks. Every number limit is a whole number.
func newDetSpecDoc(t *testing.T) *detSpecDoc {
	return &detSpecDoc{
		t: t,
		suites: []detSuiteDoc{
			{id: detSuiteMain, tests: []string{detTestNode, detTestGPU}},
			{id: detSuiteOverlap, tests: []string{detTestGPU, detTestExtra}},
		},
		tests: []detTestDoc{
			{
				id:            detTestNode,
				plugin:        detFakeNode,
				args:          []string{"check"},
				intrusiveness: "PASSIVE",
				parameters:    map[string]string{"mode": "fast"},
				checks: []detCheckDoc{
					{
						id:            "node-maintenance",
						emittedValues: []detSignalDoc{{name: "pending", typ: "boolean"}},
						criteria: []detCriterionDoc{
							{id: "crit-node-maintenance", signal: "pending", operator: "NOT_EQUAL", value: "true"},
						},
					},
					{
						id:            "node-mode",
						emittedValues: []detSignalDoc{{name: "mode", typ: "string"}},
						criteria: []detCriterionDoc{
							{id: "crit-node-mode", signal: "mode", operator: "EQUAL", value: `"enabled"`},
						},
					},
				},
			},
			{
				id:            detTestGPU,
				plugin:        detFakeGPU,
				intrusiveness: "PASSIVE",
				timeoutSec:    "30",
				checks: []detCheckDoc{
					{
						id:            "gpu-xid",
						emittedValues: []detSignalDoc{{name: "xid_counts", typ: "map<string,integer>"}},
						criteria: []detCriterionDoc{
							{id: "crit-gpu-xid", signal: "xid_counts", key: "79", operator: "EQUAL", value: "0"},
						},
					},
					{
						id:            "gpu-power",
						emittedValues: []detSignalDoc{{name: "power_limit_w", typ: "float"}},
						criteria: []detCriterionDoc{
							{
								id:       "crit-gpu-power",
								signal:   "power_limit_w",
								operator: "EQUAL",
								valueByPlatform: []detPlatformValueDoc{
									{platform: detGB200, value: "1200"},
									{platform: detGB300, value: "1400"},
								},
							},
						},
					},
					{
						id: "gpu-thermal",
						emittedValues: []detSignalDoc{
							{name: "temp_c", typ: "float"},
							{name: "fan_rpm", typ: "integer"},
						},
						criteria: []detCriterionDoc{
							{id: "crit-temp", signal: "temp_c", operator: "LESS_THAN", value: "90"},
							{id: "crit-fan", signal: "fan_rpm", operator: "GREATER_THAN_OR_EQUAL", value: "1000"},
						},
					},
				},
			},
			{
				id:            detTestExtra,
				plugin:        detFakeExtra,
				intrusiveness: "PASSIVE",
				checks: []detCheckDoc{
					{
						id:            "extra-count",
						emittedValues: []detSignalDoc{{name: "count", typ: "integer"}},
						criteria: []detCriterionDoc{
							{id: "crit-extra-count", signal: "count", operator: "EQUAL", value: "0"},
						},
					},
				},
			},
		},
	}
}

func (d *detSpecDoc) suite(id string) *detSuiteDoc {
	d.t.Helper()
	for i := range d.suites {
		if d.suites[i].id == id {
			return &d.suites[i]
		}
	}
	d.t.Fatalf("test table: the fixture spec has no suite %q", id)
	return nil
}

func (d *detSpecDoc) test(id string) *detTestDoc {
	d.t.Helper()
	for i := range d.tests {
		if d.tests[i].id == id {
			return &d.tests[i]
		}
	}
	d.t.Fatalf("test table: the fixture spec has no test %q", id)
	return nil
}

func (d *detSpecDoc) check(id string) *detCheckDoc {
	d.t.Helper()
	for i := range d.tests {
		for j := range d.tests[i].checks {
			if d.tests[i].checks[j].id == id {
				return &d.tests[i].checks[j]
			}
		}
	}
	d.t.Fatalf("test table: the fixture spec has no check %q", id)
	return nil
}

func (d *detSpecDoc) signal(checkID, name string) *detSignalDoc {
	d.t.Helper()
	c := d.check(checkID)
	for i := range c.emittedValues {
		if c.emittedValues[i].name == name {
			return &c.emittedValues[i]
		}
	}
	d.t.Fatalf("test table: check %q has no emittedValues entry %q", checkID, name)
	return nil
}

// criterion returns the criterion with the given ID across the fixture spec.
func (d *detSpecDoc) criterion(id string) *detCriterionDoc {
	d.t.Helper()
	for i := range d.tests {
		for j := range d.tests[i].checks {
			for k := range d.tests[i].checks[j].criteria {
				if d.tests[i].checks[j].criteria[k].id == id {
					return &d.tests[i].checks[j].criteria[k]
				}
			}
		}
	}
	d.t.Fatalf("test table: the fixture spec has no criterion %q", id)
	return nil
}

// ignoredFields applies the `ignored fields` fixture spec variation.
func (d *detSpecDoc) ignoredFields() {
	d.t.Helper()
	d.signal("node-mode", "mode").unit = "none"
	d.signal("gpu-power", "power_limit_w").unit = "W"
}

func detYAMLList(items []string) string {
	quoted := make([]string, 0, len(items))
	for _, item := range items {
		quoted = append(quoted, strconv.Quote(item))
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func writeCriterionYAML(b *strings.Builder, cr detCriterionDoc) {
	fmt.Fprintf(b, "          - id: %s\n", strconv.Quote(cr.id))
	fmt.Fprintf(b, "            signal: %s\n", strconv.Quote(cr.signal))
	if cr.key != "" {
		fmt.Fprintf(b, "            key: %s\n", strconv.Quote(cr.key))
	}
	fmt.Fprintf(b, "            operator: %s\n", strconv.Quote(cr.operator))
	if cr.value != "" {
		fmt.Fprintf(b, "            value: %s\n", cr.value)
	}
	if len(cr.valueByPlatform) == 0 {
		return
	}
	b.WriteString("            valueByPlatform:\n")
	for _, pv := range cr.valueByPlatform {
		fmt.Fprintf(b, "              - platform: %s\n", strconv.Quote(pv.platform))
		fmt.Fprintf(b, "                value: %s\n", pv.value)
	}
}

func writeCheckYAML(b *strings.Builder, c detCheckDoc) {
	fmt.Fprintf(b, "      - id: %s\n", strconv.Quote(c.id))
	if len(c.emittedValues) == 0 {
		b.WriteString("        emittedValues: []\n")
	} else {
		b.WriteString("        emittedValues:\n")
		for _, v := range c.emittedValues {
			fmt.Fprintf(b, "          - name: %s\n", strconv.Quote(v.name))
			fmt.Fprintf(b, "            type: %s\n", strconv.Quote(v.typ))
			if v.unit != "" {
				fmt.Fprintf(b, "            unit: %s\n", strconv.Quote(v.unit))
			}
		}
	}
	if len(c.criteria) == 0 {
		b.WriteString("        criteria: []\n")
		return
	}
	b.WriteString("        criteria:\n")
	for _, cr := range c.criteria {
		writeCriterionYAML(b, cr)
	}
}

func writeTestYAML(b *strings.Builder, tt detTestDoc) {
	fmt.Fprintf(b, "  - id: %s\n", strconv.Quote(tt.id))
	fmt.Fprintf(b, "    plugin: %s\n", strconv.Quote(tt.plugin))
	if len(tt.args) > 0 {
		fmt.Fprintf(b, "    args: %s\n", detYAMLList(tt.args))
	}
	if tt.intrusiveness != "" {
		fmt.Fprintf(b, "    intrusiveness: %s\n", strconv.Quote(tt.intrusiveness))
	}
	if tt.timeoutSec != "" {
		fmt.Fprintf(b, "    timeoutSec: %s\n", tt.timeoutSec)
	}
	if tt.extraField != "" {
		fmt.Fprintf(b, "    %s\n", tt.extraField)
	}
	if len(tt.parameters) > 0 {
		b.WriteString("    parameters:\n")
		for _, name := range slices.Sorted(maps.Keys(tt.parameters)) {
			fmt.Fprintf(b, "      %s: %s\n", strconv.Quote(name), strconv.Quote(tt.parameters[name]))
		}
	}
	if len(tt.checks) == 0 {
		b.WriteString("    checks: []\n")
		return
	}
	b.WriteString("    checks:\n")
	for _, c := range tt.checks {
		writeCheckYAML(b, c)
	}
}

// yaml writes the spec out as the inline YAML each row parses. Empty lists are
// written as [] so that "an empty list" in a row means a present, empty list.
// attributionRules is present and empty so the spec passes schema validation.
func (d *detSpecDoc) yaml() string {
	var b strings.Builder
	fmt.Fprintf(&b, `apiVersion: %s
kind: %s
metadata:
  name: detection-contract-fixture
  specVersion: %d
  targetPlatform: [%s, %s]
attributionRules: []
recoveryActionRegistry:
  - id: fixture-noop-action
    priority: 1
    applicableEntity: NODE
    plugin: fixture-noop-plugin
    lifecycle: RESUME_AFTER_ACTION
verdictMappings:
  - verdict: fixture-noop-verdict
    recoveryActions: [fixture-noop-action]
    validationSuite: %s
`, engine.SpecAPIVersion, engine.SpecKind, engine.SupportedSpecVersion, detGB200, detGB300, detSuiteMain)
	b.WriteString("testSuites:\n")
	for _, s := range d.suites {
		fmt.Fprintf(&b, "  - id: %s\n", strconv.Quote(s.id))
		fmt.Fprintf(&b, "    tests: %s\n", detYAMLList(s.tests))
	}
	b.WriteString("testRegistry:\n")
	for _, tt := range d.tests {
		writeTestYAML(&b, tt)
	}
	return b.String()
}

// detSpecJSON returns the spec YAML text as JSON, for the spec schema check.
// The schema validates JSON, and yaml.v3 decodes a mapping with string keys
// into map[string]any, which json.Marshal accepts.
func detSpecJSON(t *testing.T, text string) []byte {
	t.Helper()
	var v any
	if err := yaml.Unmarshal([]byte(text), &v); err != nil {
		t.Fatalf("spec is not YAML: %v\nspec:\n%s", err, text)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("spec as JSON: %v\nspec:\n%s", err, text)
	}
	return b
}

// ---------------------------------------------------------------------------
// Entities
// ---------------------------------------------------------------------------

// detNodeEntity is `node`: the node part set and no GPU part.
func detNodeEntity() api.Entity {
	return api.Entity{Node: &api.NodeRef{}}
}

// detGPUAEntity is `gpu-a`: a GPU with UUID GPU-aaaa.
func detGPUAEntity() api.Entity {
	return api.Entity{GPU: &api.GPURef{UUID: detUUIDA}}
}

// detGPUBlankEntity is `gpu-blank`: a GPU entity whose UUID is empty.
func detGPUBlankEntity() api.Entity {
	return api.Entity{GPU: &api.GPURef{}}
}

// ---------------------------------------------------------------------------
// Fake plugin behaviors
// ---------------------------------------------------------------------------

// detSignals is the values map of one measurement. Numbers are float64, the
// way decoded JSON reports them.
type detSignals = map[string]any

// detNull is a JSON `null` in a measurement's values, the way decoded JSON
// reports it.
var detNull any

// detNodeHealthy is `node healthy`, the default for fake-node.
func detNodeHealthy() *api.TestPluginResponse {
	return &api.TestPluginResponse{
		PluginVersion: "fake-node 1.0",
		RawOutput:     "node raw",
		Measurements: []api.Measurement{
			{
				CheckID:  "node-maintenance",
				Entity:   detNodeEntity(),
				Values:   detSignals{"pending": false},
				Messages: []string{"no maintenance pending"},
			},
			{
				CheckID:  "node-mode",
				Entity:   detNodeEntity(),
				Values:   detSignals{"mode": "enabled"},
				Messages: []string{},
			},
		},
	}
}

// detGPUChecksOn returns the measurements `gpu healthy` reports, on the given
// GPU.
func detGPUChecksOn(uuid string) []api.Measurement {
	return []api.Measurement{
		{
			CheckID:  "gpu-xid",
			Entity:   api.Entity{GPU: &api.GPURef{UUID: uuid}},
			Values:   detSignals{"xid_counts": map[string]any{"79": 0.0}},
			Messages: []string{},
		},
		{
			CheckID:  "gpu-power",
			Entity:   api.Entity{GPU: &api.GPURef{UUID: uuid}},
			Values:   detSignals{"power_limit_w": 1200.0},
			Messages: []string{},
		},
		{
			CheckID:  "gpu-thermal",
			Entity:   api.Entity{GPU: &api.GPURef{UUID: uuid}},
			Values:   detSignals{"temp_c": 70.0, "fan_rpm": 2000.0},
			Messages: []string{},
		},
	}
}

// detGPUHealthy is `gpu healthy`, the default for fake-gpu.
func detGPUHealthy() *api.TestPluginResponse {
	return &api.TestPluginResponse{
		PluginVersion: "fake-gpu 2.0",
		RawOutput:     "gpu raw",
		Measurements:  detGPUChecksOn(detUUIDA),
	}
}

// detExtraHealthy is `extra healthy`, the default for fake-extra.
func detExtraHealthy() *api.TestPluginResponse {
	return &api.TestPluginResponse{
		PluginVersion: "fake-extra 3.0",
		RawOutput:     "extra raw",
		Measurements: []api.Measurement{
			{
				CheckID:  "extra-count",
				Entity:   detNodeEntity(),
				Values:   detSignals{"count": 0.0},
				Messages: []string{},
			},
		},
	}
}

func detCloneValue(v any) any {
	if m, ok := v.(map[string]any); ok {
		return maps.Clone(m)
	}
	return v
}

// detCloneMeasurement copies m. The copy always has a values map and a
// messages list that are present, matching the fake plugin contract.
func detCloneMeasurement(m api.Measurement) api.Measurement {
	c := m
	c.Entity = api.Entity{}
	if m.Entity.Node != nil {
		c.Entity.Node = &api.NodeRef{}
	}
	if m.Entity.GPU != nil {
		gpu := *m.Entity.GPU
		c.Entity.GPU = &gpu
	}
	c.Values = make(map[string]any, len(m.Values))
	for name, v := range m.Values {
		c.Values[name] = detCloneValue(v)
	}
	c.Messages = append([]string{}, m.Messages...)
	return c
}

// ---------------------------------------------------------------------------
// Fake plugins
// ---------------------------------------------------------------------------

// detPluginCall is what a fake records about one call it got.
type detPluginCall struct {
	fake        string
	args        []string
	req         api.TestPluginRequest
	deadline    time.Time
	hasDeadline bool
	start       time.Time
	end         time.Time // zero while the call is still running
	ctxEnded    bool      // the fake waited for its context and saw it end
}

// detCallRecorder collects the calls of every fake of one engine, in the order
// the calls started. Each subtest gets its own recorder, so counts never carry
// over from another run.
type detCallRecorder struct {
	mu    sync.Mutex
	calls []detPluginCall
}

func (r *detCallRecorder) begin(c detPluginCall) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, c)
	return len(r.calls) - 1
}

func (r *detCallRecorder) finish(i int, ctxEnded bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls[i].end = time.Now()
	r.calls[i].ctxEnded = ctxEnded
}

func (r *detCallRecorder) snapshot() []detPluginCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

// detFakePlugin is a test plugin that records each call and acts out the
// configured test behavior.
type detFakePlugin struct {
	t     *testing.T
	name  string
	calls *detCallRecorder

	// response and err are what Run returns. Run hands out a copy of
	// response, so the engine cannot change what the test expects.
	response *api.TestPluginResponse
	err      error

	// waits makes Run act out `waits for context end`.
	waits       bool
	started     chan struct{}
	startedOnce sync.Once
	release     <-chan struct{} // closed when the test ends
}

var _ api.TestPlugin = (*detFakePlugin)(nil)

// Run records the args, the request, the deadline on ctx, and the start and
// return times, then returns what the fake's behavior says.
func (f *detFakePlugin) Run(ctx context.Context, args []string, req api.TestPluginRequest) (*api.TestPluginResponse, error) {
	call := detPluginCall{fake: f.name, args: slices.Clone(args), req: req, start: time.Now()}
	call.req.Params = maps.Clone(req.Params)
	call.deadline, call.hasDeadline = ctx.Deadline()
	i := f.calls.begin(call)

	if f.waits {
		f.startedOnce.Do(func() { close(f.started) })
		select {
		case <-ctx.Done():
			f.calls.finish(i, true)
			return nil, ctx.Err()
		case <-f.release:
			f.calls.finish(i, false)
			return nil, errors.New("fake plugin stopped waiting: the test ended before its context did")
		}
	}
	f.calls.finish(i, false)
	if f.response == nil {
		return nil, f.err
	}
	resp := *f.response
	resp.Measurements = make([]api.Measurement, len(f.response.Measurements))
	for i, m := range f.response.Measurements {
		resp.Measurements[i] = detCloneMeasurement(m)
	}
	return &resp, f.err
}

// nth returns the fake's nth measurement (from 1) with the check ID.
func (f *detFakePlugin) nth(checkID string, n int) *api.Measurement {
	f.t.Helper()
	if f.response == nil {
		f.t.Fatalf("test table: %s returns no response, so it has no %q measurement", f.name, checkID)
	}
	seen := 0
	for i := range f.response.Measurements {
		if f.response.Measurements[i].CheckID != checkID {
			continue
		}
		seen++
		if seen == n {
			return &f.response.Measurements[i]
		}
	}
	f.t.Fatalf("test table: %s does not return measurement %d of %q", f.name, n, checkID)
	return nil
}

// m returns the fake's first measurement with the check ID.
func (f *detFakePlugin) m(checkID string) *api.Measurement {
	f.t.Helper()
	return f.nth(checkID, 1)
}

// reports configures "<check> reports ...": it sets the named signals on
// that one measurement and leaves every other signal as it is.
func (f *detFakePlugin) reports(checkID string, signals detSignals) {
	f.t.Helper()
	m := f.m(checkID)
	for name, v := range signals {
		m.Values[name] = detCloneValue(v)
	}
}

// reportsNo configures "<check> reports no <signal>".
func (f *detFakePlugin) reportsNo(checkID, signal string) {
	f.t.Helper()
	delete(f.m(checkID).Values, signal)
}

// reportsError configures "<check> reports the error ...": it sets the
// measurement's error and empties its values. A row that also gives a value
// calls reports afterwards.
func (f *detFakePlugin) reportsError(checkID, text string) {
	f.t.Helper()
	m := f.m(checkID)
	m.Error = text
	m.Values = detSignals{}
}

// reportsOnly configures "<fake> reports only ..." and "reports ... twice":
// the fake returns exactly these default measurements, in this order. A check
// ID listed twice is returned twice.
func (f *detFakePlugin) reportsOnly(checkIDs ...string) {
	f.t.Helper()
	kept := make([]api.Measurement, 0, len(checkIDs))
	for _, id := range checkIDs {
		kept = append(kept, detCloneMeasurement(*f.m(id)))
	}
	f.response.Measurements = kept
}

// twoGPUs switches the fake to `two gpus`: the three healthy measurements for
// gpu-a, then gpu-xid and gpu-power for gpu-b with power_limit_w at 1100, and
// no gpu-thermal for gpu-b.
func (f *detFakePlugin) twoGPUs() {
	resp := detGPUHealthy()
	onB := detGPUChecksOn(detUUIDB)[:2]
	onB[1].Values["power_limit_w"] = 1100.0
	resp.Measurements = append(resp.Measurements, onB...)
	f.response = resp
}

// extraMeasurements switches the fake to `extra measurements`: two
// measurements on gpu-a that test-gpu does not expect, then the three healthy
// ones.
func (f *detFakePlugin) extraMeasurements() {
	resp := detGPUHealthy()
	unexpected := []api.Measurement{
		{
			CheckID:  "not-in-spec",
			Entity:   detGPUAEntity(),
			Values:   detSignals{"count": 9.0},
			Messages: []string{},
		},
		{
			CheckID:  "node-mode",
			Entity:   detGPUAEntity(),
			Values:   detSignals{"mode": "disabled"},
			Messages: []string{},
		},
	}
	resp.Measurements = append(unexpected, resp.Measurements...)
	f.response = resp
}

// noMeasurements is `no measurements`: the usual plugin version and raw
// output, with an empty list of measurements.
func (f *detFakePlugin) noMeasurements() {
	f.response.Measurements = []api.Measurement{}
}

// pluginError is `plugin error`: no response, and a TestPluginError.
func (f *detFakePlugin) pluginError() {
	f.response = nil
	f.err = &api.TestPluginError{Reason: "tool failed", RawOutput: "partial"}
}

// longPluginError is `long plugin error`: the same, with 2 MiB of raw output
// that begins with RAW-START and ends with RAW-END.
func (f *detFakePlugin) longPluginError() {
	f.pluginError()
	f.err.(*api.TestPluginError).RawOutput = detPadded("RAW-START", "RAW-END", 2*detMiB)
}

// plainError is `plain error`: no response, and an error that is not a
// TestPluginError.
func (f *detFakePlugin) plainError() {
	f.response = nil
	f.err = errors.New("fake plugin: plain error")
}

// returnsNothing is `returns nothing`: no response and no error.
func (f *detFakePlugin) returnsNothing() {
	f.response = nil
	f.err = nil
}

// waitsForContextEnd is `waits for context end`: the fake signals that it has
// started, waits until its context ends, and returns that context's error.
func (f *detFakePlugin) waitsForContextEnd() { f.waits = true }

// detFakes holds the three fakes of one subtest and the recorder they share.
type detFakes struct {
	t     *testing.T
	calls *detCallRecorder
	// release unblocks a waiting fake when the test ends, so that a failed
	// test leaves no goroutine behind.
	release chan struct{}

	node, gpu, extra *detFakePlugin
}

// newDetFakes returns the default fakes: fake-node as `node healthy`, fake-gpu
// as `gpu healthy`, fake-extra as `extra healthy`.
func newDetFakes(t *testing.T) *detFakes {
	f := &detFakes{t: t, calls: &detCallRecorder{}, release: make(chan struct{})}
	t.Cleanup(func() { close(f.release) })
	f.node = f.another(detFakeNode)
	f.gpu = f.another(detFakeGPU)
	f.gpu.response = detGPUHealthy()
	f.extra = f.another(detFakeExtra)
	f.extra.response = detExtraHealthy()
	return f
}

// another returns one more fake under the given name. It behaves like
// `node healthy` and records into the same recorder.
func (f *detFakes) another(name string) *detFakePlugin {
	return &detFakePlugin{
		t:        f.t,
		name:     name,
		calls:    f.calls,
		response: detNodeHealthy(),
		started:  make(chan struct{}),
		release:  f.release,
	}
}

func (f *detFakes) all() []*detFakePlugin {
	return []*detFakePlugin{f.node, f.gpu, f.extra}
}

func (f *detFakes) named(name string) *detFakePlugin {
	f.t.Helper()
	for _, fake := range f.all() {
		if fake.name == name {
			return fake
		}
	}
	f.t.Fatalf("test table: no fake named %q", name)
	return nil
}

// detMapResolver is a resolver written in the test. Rows 1.7, 1.8, 1.19 and
// 1.39 pass it in place of the registry, because the registry rejects an empty
// name, and the registry does not promise that it accepts a slash, `.` or `..`.
type detMapResolver map[string]api.TestPlugin

var _ api.TestPluginResolver = detMapResolver(nil)

// Resolve returns the plugin stored under name, whatever the name is.
func (r detMapResolver) Resolve(name string) (api.TestPlugin, error) {
	p, ok := r[name]
	if !ok {
		return nil, fmt.Errorf("no test plugin named %q", name)
	}
	return p, nil
}

// detFakeForTest says which fake each test of the fixture spec runs.
var detFakeForTest = map[string]string{
	detTestNode:  detFakeNode,
	detTestGPU:   detFakeGPU,
	detTestExtra: detFakeExtra,
}

type detSpecCall struct {
	testID  string
	args    []string
	params  map[string]string
	timeout time.Duration
}

// detSpecCalls lists, per fake, the args, request and timeout the fixture spec
// gives its test. A test with no parameters gets an empty map.
var detSpecCalls = map[string]detSpecCall{
	detFakeNode: {
		testID:  detTestNode,
		args:    []string{"check"},
		params:  map[string]string{"mode": "fast"},
		timeout: detDefaultTimeout,
	},
	detFakeGPU: {
		testID:  detTestGPU,
		params:  map[string]string{},
		timeout: 30 * time.Second,
	},
	detFakeExtra: {
		testID:  detTestExtra,
		params:  map[string]string{},
		timeout: detDefaultTimeout,
	},
}

// ---------------------------------------------------------------------------
// Log capture
// ---------------------------------------------------------------------------

// detLogRecord is one slog record captured for structured inspection.
type detLogRecord struct {
	line  string
	attrs map[string]string
}

// detLogBuffer is safe for concurrent slog writes and records each emitted
// entry.
type detLogBuffer struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	records []detLogRecord
}

func (b *detLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *detLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *detLogBuffer) snapshotRecords() []detLogRecord {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.records)
}

type detLogHandler struct {
	inner slog.Handler
	buf   *detLogBuffer
	attrs []slog.Attr
}

func (h *detLogHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *detLogHandler) Handle(ctx context.Context, r slog.Record) error {
	var lineBuf bytes.Buffer
	lineHandler := slog.Handler(slog.NewTextHandler(&lineBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if len(h.attrs) > 0 {
		lineHandler = lineHandler.WithAttrs(h.attrs)
	}
	_ = lineHandler.Handle(ctx, r)

	attrs := map[string]string{}
	for _, a := range h.attrs {
		attrs[a.Key] = a.Value.String()
	}
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})

	h.buf.mu.Lock()
	h.buf.records = append(h.buf.records, detLogRecord{
		line:  lineBuf.String(),
		attrs: attrs,
	})
	h.buf.mu.Unlock()
	return h.inner.Handle(ctx, r)
}

func (h *detLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	combined := append(slices.Clone(h.attrs), attrs...)
	return &detLogHandler{inner: h.inner.WithAttrs(attrs), buf: h.buf, attrs: combined}
}

func (h *detLogHandler) WithGroup(name string) slog.Handler {
	return &detLogHandler{inner: h.inner.WithGroup(name), buf: h.buf, attrs: slices.Clone(h.attrs)}
}

// newDetLogger returns a logger and the buffer that captures everything it
// writes.
func newDetLogger() (*slog.Logger, *detLogBuffer) {
	buf := &detLogBuffer{}
	inner := slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	return slog.New(&detLogHandler{inner: inner, buf: buf}), buf
}

// ---------------------------------------------------------------------------
// Expected output labels: the whole run and one check
// ---------------------------------------------------------------------------

type detLabel int

const (
	detLabelHealthy detLabel = iota + 1
	detLabelUnhealthy
	detLabelRunFailsNoneCalled
	detLabelRunFailsFirstCalled
	detLabelRunFailsBothCalled
	detLabelSpecRejected
	detLabelConstructorFails
)

// detOutcome names one check a row expects to be something other than PASS.
type detOutcome struct {
	checkID string
	uuid    string // not empty: only the result on the GPU with this UUID
	nth     int    // not zero: only the nth result with this check ID, from 1
	status  engine.CheckStatus
}

// detHeld is one check result in a test entry that a row spells out.
type detHeld struct {
	checkID string
	missing bool
}

// detReported is the result for the fake's measurement with this check ID.
func detReported(checkID string) detHeld { return detHeld{checkID: checkID} }

// detMissingOnNode represents `missing on node`.
func detMissingOnNode(checkID string) detHeld { return detHeld{checkID: checkID, missing: true} }

// detWant is the expected output of one engine row: an expected outcome label plus
// whatever the row adds to it.
type detWant struct {
	label               detLabel
	ran                 []string             // tests that ran, in order
	outcomes            []detOutcome         // every check the row names as not PASS
	holds               map[string][]detHeld // test entries whose checks the row spells out
	timeouts            map[string]time.Duration
	callerDeadline      bool          // fakes get the caller's earlier deadline
	checkResponseSchema bool          // marshal healthy fakes as response envelopes and check v1 response schema
	ctxEnded            string        // the fake that must have seen its context end
	minRun              time.Duration // the run call took at least this long
	logHolds            []string
	logLacks            []string
	logCheckReasons     []detCheckReason
	errHolds            []string // only for 4.13, which checks count and first reason
}

// detCheckReason is a check the Detection log must record with a non-empty
// reason attribute that holds the text (any reason if holds is empty).
type detCheckReason struct {
	checkID, holds string
}

type detWantOption func(*detWant)

func newDetWant(label detLabel, opts []detWantOption) detWant {
	w := detWant{
		label:    label,
		ran:      []string{detTestNode, detTestGPU},
		holds:    map[string][]detHeld{},
		timeouts: map[string]time.Duration{},
	}
	for _, opt := range opts {
		opt(&w)
	}
	return w
}

// The constructors below build expected outcomes for the whole run.

func detHealthy(opts ...detWantOption) detWant { return newDetWant(detLabelHealthy, opts) }

func detUnhealthy(opts ...detWantOption) detWant { return newDetWant(detLabelUnhealthy, opts) }

func detRunFailsNoneCalled(opts ...detWantOption) detWant {
	return newDetWant(detLabelRunFailsNoneCalled, opts)
}

func detRunFailsFirstCalled(opts ...detWantOption) detWant {
	return newDetWant(detLabelRunFailsFirstCalled, opts)
}

func detRunFailsBothCalled(opts ...detWantOption) detWant {
	return newDetWant(detLabelRunFailsBothCalled, opts)
}

func detSpecRejected() detWant { return newDetWant(detLabelSpecRejected, nil) }

func detConstructorFails() detWant { return newDetWant(detLabelConstructorFails, nil) }

// detRan lists the tests that ran, in order, for a row that does not run
// test-node and then test-gpu.
func detRan(tests ...string) detWantOption {
	return func(w *detWant) { w.ran = tests }
}

// detIs says every result of the check has this outcome.
func detIs(checkID string, status engine.CheckStatus) detWantOption {
	return func(w *detWant) {
		w.outcomes = append(w.outcomes, detOutcome{checkID: checkID, status: status})
	}
}

// detIsOn says the check's result on the GPU with this UUID has this outcome.
func detIsOn(checkID, uuid string, status engine.CheckStatus) detWantOption {
	return func(w *detWant) {
		w.outcomes = append(w.outcomes, detOutcome{checkID: checkID, uuid: uuid, status: status})
	}
}

// detNthIs says the nth result of the check, from 1, has this outcome.
func detNthIs(checkID string, n int, status engine.CheckStatus) detWantOption {
	return func(w *detWant) {
		w.outcomes = append(w.outcomes, detOutcome{checkID: checkID, nth: n, status: status})
	}
}

// detHolds spells out the checks one test entry holds, in order. Without it a
// test entry holds one result per measurement its fake reported, in the order
// reported.
func detHolds(testID string, held ...detHeld) detWantOption {
	return func(w *detWant) { w.holds[testID] = held }
}

// detDeadlineAfter says the fake's deadline uses this timeout, for a row that
// changes a timeout in the spec.
func detDeadlineAfter(fake string, timeout time.Duration) detWantOption {
	return func(w *detWant) { w.timeouts[fake] = timeout }
}

// detUsesCallerDeadline says the fakes get the caller's earlier deadline.
func detUsesCallerDeadline() detWantOption {
	return func(w *detWant) { w.callerDeadline = true }
}

// detPassesResponseSchema says the healthy fakes' responses, each marshaled
// as the response body of a response envelope, pass
// test_plugin_response.v1.schema.json.
func detPassesResponseSchema() detWantOption {
	return func(w *detWant) { w.checkResponseSchema = true }
}

// detSawContextEnd says the fake saw its context end.
func detSawContextEnd(fake string) detWantOption {
	return func(w *detWant) { w.ctxEnded = fake }
}

// detRunTookAtLeast says the run call took at least this long.
func detRunTookAtLeast(d time.Duration) detWantOption {
	return func(w *detWant) { w.minRun = d }
}

// detLogHolds says the Detection log holds the text.
func detLogHolds(text string) detWantOption {
	return func(w *detWant) { w.logHolds = append(w.logHolds, text) }
}

// detLogLacks says the Detection log does not hold the text.
func detLogLacks(text string) detWantOption {
	return func(w *detWant) { w.logLacks = append(w.logLacks, text) }
}

// detLogsCheckReasons says the Detection log records each check ID with a
// non-empty reason.
func detLogsCheckReasons(checkIDs ...string) detWantOption {
	return func(w *detWant) {
		for _, id := range checkIDs {
			w.logCheckReasons = append(w.logCheckReasons, detCheckReason{checkID: id})
		}
	}
}

// detLogsCheckReason says the Detection log records the check ID with a reason
// that holds the text.
func detLogsCheckReason(checkID, holds string) detWantOption {
	return func(w *detWant) {
		w.logCheckReasons = append(w.logCheckReasons, detCheckReason{checkID: checkID, holds: holds})
	}
}

// detErrHolds says the returned error holds each text as whole words, so 15
// does not count as 5 (used only for row 4.13, which checks
// the NO_RESULT count and first reason).
func detErrHolds(texts ...string) detWantOption {
	return func(w *detWant) { w.errHolds = append(w.errHolds, texts...) }
}

// calledFakes returns the fakes the label says were called, in order.
func (w detWant) calledFakes() []string {
	switch w.label {
	case detLabelHealthy, detLabelUnhealthy:
		var fakes []string
		for _, testID := range w.ran {
			fakes = append(fakes, detFakeForTest[testID])
		}
		return fakes
	case detLabelRunFailsFirstCalled:
		return []string{detFakeNode}
	case detLabelRunFailsBothCalled:
		return []string{detFakeNode, detFakeGPU}
	}
	return nil
}

// detErrorSet stands for "the engine wrote some error text here". The compare
// helper checks a check's error only for being set or empty.
const detErrorSet = "set by the engine"

// detPassOf is the PASS result for one measurement: the measurement's check
// ID, entity, values and messages unchanged.
func detPassOf(m api.Measurement) engine.CheckResult {
	var entity engine.Entity
	if m.Entity.Node != nil {
		entity.Node = &engine.NodeRef{}
	}
	if m.Entity.GPU != nil {
		// GPURef holds a UUID and nothing else.
		entity.GPU = &engine.GPURef{UUID: m.Entity.GPU.UUID}
	}
	return engine.CheckResult{
		Entity:   entity,
		CheckID:  m.CheckID,
		Result:   engine.CheckPass,
		Values:   m.Values,
		Messages: m.Messages,
	}
}

func (w detWant) buildTestResult(t *testing.T, fakes *detFakes, testID string) engine.TestResult {
	t.Helper()
	fake := fakes.named(detFakeForTest[testID])
	if fake.response == nil {
		t.Fatalf("test table: %s ran but %s returns no response", testID, fake.name)
	}
	entry := engine.TestResult{
		TestID:        testID,
		PluginVersion: fake.response.PluginVersion,
		RawOutput:     fake.response.RawOutput,
	}
	if held, spelledOut := w.holds[testID]; spelledOut {
		for _, h := range held {
			if h.missing {
				entry.Checks = append(entry.Checks, engine.CheckResult{
					Entity:  engine.Entity{Node: &engine.NodeRef{}},
					CheckID: h.checkID,
					Result:  engine.CheckNoResult,
					Error:   detErrorSet,
				})
				continue
			}
			entry.Checks = append(entry.Checks, detPassOf(*fake.m(h.checkID)))
		}
		return entry
	}
	for _, m := range fake.response.Measurements {
		entry.Checks = append(entry.Checks, detPassOf(m))
	}
	return entry
}

func detOutcomeMatches(c *engine.CheckResult, o detOutcome) bool {
	if c.CheckID != o.checkID {
		return false
	}
	if o.uuid != "" && (c.Entity.GPU == nil || c.Entity.GPU.UUID != o.uuid) {
		return false
	}
	return true
}

func detApplyOutcome(t *testing.T, tests []engine.TestResult, o detOutcome) {
	t.Helper()
	seen, applied := 0, false
	for ti := range tests {
		for ci := range tests[ti].Checks {
			c := &tests[ti].Checks[ci]
			if !detOutcomeMatches(c, o) {
				continue
			}
			seen++
			if o.nth != 0 && seen != o.nth {
				continue
			}
			c.Result = o.status
			c.Error = ""
			if o.status == engine.CheckNoResult {
				c.Error = detErrorSet
			}
			applied = true
		}
	}
	if !applied {
		t.Fatalf("test table: no expected check result matches %+v", o)
	}
}

// result builds the whole result a `healthy` or `unhealthy` row expects from
// what the fakes are set to return.
func (w detWant) result(t *testing.T, fakes *detFakes) *engine.DetectionResult {
	t.Helper()
	res := &engine.DetectionResult{Status: engine.Healthy}
	if w.label == detLabelUnhealthy {
		res.Status = engine.Unhealthy
	}
	for _, testID := range w.ran {
		res.Tests = append(res.Tests, w.buildTestResult(t, fakes, testID))
	}
	for _, o := range w.outcomes {
		detApplyOutcome(t, res.Tests, o)
	}
	return res
}

func detIsCheckErrorPath(p cmp.Path) bool {
	if len(p) < 2 {
		return false
	}
	field, ok := p.Last().(cmp.StructField)
	return ok && field.Name() == "Error" && p.Index(-2).Type() == reflect.TypeOf(engine.CheckResult{})
}

// detDiffResult is the shared compare helper for Detection results: whole
// structs, with two exceptions. A nil list or map equals an
// empty one, and the error text on a check is compared only as set or empty.
func detDiffResult(want, got *engine.DetectionResult) string {
	return cmp.Diff(want, got, cmpopts.EquateEmpty(), cmp.FilterPath(detIsCheckErrorPath, cmp.Comparer(func(a, b string) bool {
		return (a == "") == (b == "")
	})))
}

// ---------------------------------------------------------------------------
// Area 7: Fake plugin executables
// ---------------------------------------------------------------------------

const (
	// detExecOtherSchemaVersion is the schema_version `answers in schema
	// version v2` prints.
	detExecOtherSchemaVersion = "v2"
	// detExecReapWait bounds the poll waiting for a child process to be reaped.
	detExecReapWait = 5 * time.Second
	// detExecEnvVar is the environment variable every Area 7 fake executable
	// records on each call.
	detExecEnvVar = "GHR_DETECTION_TEST_ENV"
	// detExecStderrMarker is the line `writes to stderr` writes to stderr.
	detExecStderrMarker = "fake-node-stderr-marker"
)

type detExecMode int

const (
	detExecModePayload detExecMode = iota
	detExecModeExitOnly
	detExecModeWaitSignal
	detExecModeMissing
)

type detExecPluginSpec struct {
	mode       detExecMode
	nonExec    bool
	exitCode   int
	payload    []byte
	response   *api.TestPluginResponse
	leaveChild bool
	stderrLine string
}

// detExecCall holds what one fake plugin executable recorded outside stdout.
type detExecCall struct {
	name     string
	pid      int
	childPID int
	args     []string
	env      string
	stdin    []byte
	startNS  int64
	exitNS   int64
	ready    bool
	signal   string
}

// detExecEnv stages fake plugin executables in one temp directory and stores
// their call records in a separate temp directory.
type detExecEnv struct {
	t          *testing.T
	pluginDir  string
	recordDir  string
	reqSchema  *jsonschema.Schema
	respSchema *jsonschema.Schema
	plugins    map[string]*detExecPluginSpec
}

// detExecNewEnv returns the Area 7 default plugin directory setup: fake-node,
// fake-gpu, and fake-extra print their default healthy responses, each as the
// JSON form of a response envelope, and exit 0.
func detExecNewEnv(t *testing.T) *detExecEnv {
	t.Helper()
	e := &detExecEnv{
		t:          t,
		pluginDir:  t.TempDir(),
		recordDir:  t.TempDir(),
		reqSchema:  detCompileSchema(t, detRequestSchemaFile),
		respSchema: detCompileSchema(t, detResponseSchemaFile),
		plugins:    map[string]*detExecPluginSpec{},
	}
	// Clean up any leaked process after the test body finishes, so a failed
	// subtest does not leave background sleep processes behind.
	t.Cleanup(func() {
		for _, pid := range e.allPIDs() {
			if pid > 0 && !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	e.setResponse(detFakeNode, detNodeHealthy())
	e.setResponse(detFakeGPU, detGPUHealthy())
	e.setResponse(detFakeExtra, detExtraHealthy())
	return e
}

// detExecEnvelope returns the JSON form of the response envelope that holds
// resp or pluginErr, whichever is not nil.
func detExecEnvelope(t *testing.T, schemaVersion string, resp *api.TestPluginResponse, pluginErr *api.TestPluginError) []byte {
	t.Helper()
	raw, err := json.Marshal(api.TestPluginResponseEnvelope{SchemaVersion: schemaVersion, Response: resp, Error: pluginErr})
	if err != nil {
		t.Fatalf("marshal response envelope (response %+v, error %+v): %v", resp, pluginErr, err)
	}
	return raw
}

func (e *detExecEnv) setResponse(name string, resp *api.TestPluginResponse) {
	e.t.Helper()
	raw := detExecEnvelope(e.t, api.TestPluginSchemaVersion, resp, nil)
	if err := detValidateJSON(e.t, e.respSchema, raw); err != nil {
		e.t.Fatalf("staged response for %s failed %s: %v\njson: %s", name, detResponseSchemaFile, err, raw)
	}
	e.plugins[name] = &detExecPluginSpec{
		mode:     detExecModePayload,
		exitCode: 0,
		payload:  raw,
		response: resp,
	}
}

func (e *detExecEnv) setSignal(pluginName, checkID, signal string, val any) {
	e.t.Helper()
	spec := e.plugins[pluginName]
	if spec == nil || spec.response == nil {
		e.t.Fatalf("test table: %s has no staged response", pluginName)
	}
	for i := range spec.response.Measurements {
		if spec.response.Measurements[i].CheckID == checkID {
			spec.response.Measurements[i].Values[signal] = detCloneValue(val)
			e.setResponse(pluginName, spec.response)
			return
		}
	}
	e.t.Fatalf("test table: %s has no measurement %q", pluginName, checkID)
}

// setPluginError configures `exits 1 with plugin error`, or with exitCode 0
// `exits 0 with plugin error`.
func (e *detExecEnv) setPluginError(name string, exitCode int) {
	e.t.Helper()
	pe := &api.TestPluginError{
		Reason:    "tool failed",
		RawOutput: "partial",
	}
	raw := detExecEnvelope(e.t, api.TestPluginSchemaVersion, nil, pe)
	if err := detValidateJSON(e.t, e.respSchema, raw); err != nil {
		e.t.Fatalf("staged plugin error for %s failed %s: %v\njson: %s", name, detResponseSchemaFile, err, raw)
	}
	e.plugins[name] = &detExecPluginSpec{
		mode:     detExecModePayload,
		exitCode: exitCode,
		payload:  raw,
	}
}

// setOtherSchemaVersion configures `answers in schema version v2`: the
// plugin prints its default response in an envelope of another schema
// version and exits 0.
func (e *detExecEnv) setOtherSchemaVersion(name string) {
	e.t.Helper()
	spec := e.plugins[name]
	if spec == nil || spec.response == nil {
		e.t.Fatalf("test table: %s has no staged response", name)
	}
	raw := detExecEnvelope(e.t, detExecOtherSchemaVersion, spec.response, nil)
	if err := detValidateJSON(e.t, e.respSchema, raw); err == nil {
		e.t.Fatalf("staged response for %s in schema version %s passes %s; want it to fail\njson: %s", name, detExecOtherSchemaVersion, detResponseSchemaFile, raw)
	}
	e.plugins[name] = &detExecPluginSpec{
		mode:     detExecModePayload,
		exitCode: 0,
		payload:  raw,
	}
}

// setExitCode configures `exits 2` (or another silent non-zero exit).
func (e *detExecEnv) setExitCode(name string, code int) {
	e.plugins[name] = &detExecPluginSpec{
		mode:     detExecModeExitOnly,
		exitCode: code,
	}
}

// setNonJSON configures `prints non-JSON`.
func (e *detExecEnv) setNonJSON(name string) {
	e.plugins[name] = &detExecPluginSpec{
		mode:     detExecModePayload,
		exitCode: 0,
		payload:  []byte("not valid json\n"),
	}
}

// setWaitSignal configures `waits for signal`.
func (e *detExecEnv) setWaitSignal(name string) {
	e.plugins[name] = &detExecPluginSpec{mode: detExecModeWaitSignal}
}

func (e *detExecEnv) setMissing(name string) {
	e.plugins[name] = &detExecPluginSpec{mode: detExecModeMissing}
}

func (e *detExecEnv) setNonExecutable(name string) {
	e.t.Helper()
	spec := e.plugins[name]
	if spec == nil {
		e.t.Fatalf("test table: no staged plugin %q", name)
	}
	spec.nonExec = true
}

// setLeaveChild configures `leaves child running`: the plugin starts a
// background child with stdin, stdout and stderr redirected to /dev/null,
// records the child's PID, prints its default response, and exits 0.
func (e *detExecEnv) setLeaveChild(name string) {
	e.t.Helper()
	spec := e.plugins[name]
	if spec == nil || spec.mode != detExecModePayload {
		e.t.Fatalf("test table: %s has no staged payload", name)
	}
	spec.leaveChild = true
}

// setStderr configures `writes to stderr`: the plugin writes one line to
// stderr, prints its default response, and exits 0.
func (e *detExecEnv) setStderr(name, line string) {
	e.t.Helper()
	spec := e.plugins[name]
	if spec == nil || spec.mode != detExecModePayload {
		e.t.Fatalf("test table: %s has no staged payload", name)
	}
	if line == "" {
		e.t.Fatalf("test table: %s stderr line is empty", name)
	}
	spec.stderrLine = line
}

func (e *detExecEnv) stage() {
	e.t.Helper()
	for _, name := range []string{detFakeNode, detFakeGPU, detFakeExtra} {
		spec := e.plugins[name]
		if spec.mode == detExecModeMissing {
			continue
		}
		var payloadPath string
		if spec.mode == detExecModePayload {
			payloadPath = filepath.Join(e.recordDir, "payload-"+name)
			if err := os.WriteFile(payloadPath, spec.payload, 0644); err != nil {
				e.t.Fatalf("write payload for %s: %v", name, err)
			}
		}
		script := detExecScript(e.recordDir, name, spec, payloadPath)
		binPath := filepath.Join(e.pluginDir, name)
		mode := os.FileMode(0755)
		if spec.nonExec {
			mode = 0644
		}
		if err := os.WriteFile(binPath, []byte(script), mode); err != nil {
			e.t.Fatalf("write fake plugin executable %s: %v", name, err)
		}
		// Chmod explicitly so the process umask cannot alter the execute bits.
		if err := os.Chmod(binPath, mode); err != nil {
			e.t.Fatalf("chmod fake plugin executable %s to %o: %v", name, mode, err)
		}
	}
}

func (e *detExecEnv) calls() []detExecCall {
	e.t.Helper()
	raw, err := os.ReadFile(filepath.Join(e.recordDir, "calls.log"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		e.t.Fatalf("read calls.log: %v", err)
	}
	var calls []detExecCall
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		calls = append(calls, e.readCall(line))
	}
	return calls
}

func (e *detExecEnv) readRequiredFile(dir, name string) ([]byte, bool) {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		e.t.Errorf("read %s/%s: %v", dir, name, err)
		return nil, false
	}
	return b, true
}

func (e *detExecEnv) readRequiredInt(dir, name string) int {
	e.t.Helper()
	b, ok := e.readRequiredFile(dir, name)
	if !ok {
		return 0
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		e.t.Errorf("parse %s/%s %q: %v", dir, name, string(b), err)
		return 0
	}
	return v
}

func (e *detExecEnv) readRequiredInt64(dir, name string) int64 {
	e.t.Helper()
	b, ok := e.readRequiredFile(dir, name)
	if !ok {
		return 0
	}
	v, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		e.t.Errorf("parse %s/%s %q: %v", dir, name, string(b), err)
		return 0
	}
	return v
}

func detReadOptionalInt(dir, name string) int {
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return 0
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return 0
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0
	}
	return v
}

func detReadOptionalInt64(dir, name string) int64 {
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return 0
	}
	v, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

func (e *detExecEnv) readCall(dir string) detExecCall {
	e.t.Helper()
	var c detExecCall
	if b, ok := e.readRequiredFile(dir, "name"); ok {
		c.name = strings.TrimSpace(string(b))
	}
	c.pid = e.readRequiredInt(dir, "pid")
	c.childPID = detReadOptionalInt(dir, "child_pid")
	if b, ok := e.readRequiredFile(dir, "args"); ok {
		c.args = detExecParseArgs(b)
	}
	if b, ok := e.readRequiredFile(dir, "env"); ok {
		c.env = string(b)
	}
	if b, ok := e.readRequiredFile(dir, "stdin"); ok {
		c.stdin = b
	}
	c.startNS = e.readRequiredInt64(dir, "start")
	c.exitNS = detReadOptionalInt64(dir, "exit")
	if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
		c.ready = true
	}
	if b, err := os.ReadFile(filepath.Join(dir, "signal")); err == nil {
		c.signal = strings.TrimSpace(string(b))
	}
	return c
}

func (e *detExecEnv) events() []string {
	e.t.Helper()
	raw, err := os.ReadFile(filepath.Join(e.recordDir, "events.log"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		e.t.Fatalf("read events.log: %v", err)
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

func (e *detExecEnv) allPIDs() []int {
	raw, err := os.ReadFile(filepath.Join(e.recordDir, "calls.log"))
	if err != nil {
		return nil
	}
	var pids []int
	for _, dir := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if dir == "" {
			continue
		}
		for _, file := range []string{"pid", "child_pid"} {
			b, err := os.ReadFile(filepath.Join(dir, file))
			if err != nil {
				continue
			}
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
				pids = append(pids, pid)
			}
		}
	}
	return pids
}

func detExecShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func detExecScript(recordDir, name string, spec *detExecPluginSpec, payloadPath string) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	fmt.Fprintf(&b, "record_dir=%s\n", detExecShellQuote(recordDir))
	fmt.Fprintf(&b, "name=%s\n", detExecShellQuote(name))
	b.WriteString("events_file=\"$record_dir/events.log\"\n")
	b.WriteString("i=0\n")
	b.WriteString("while true; do\n")
	b.WriteString("  i=$((i + 1))\n")
	b.WriteString("  call_dir=\"$record_dir/call-${i}-$$\"\n")
	b.WriteString("  if mkdir \"$call_dir\" 2>/dev/null; then\n")
	b.WriteString("    break\n")
	b.WriteString("  fi\n")
	b.WriteString("done\n")
	b.WriteString("printf '%s\\n' \"$call_dir\" >> \"$record_dir/calls.log\"\n")
	b.WriteString("printf '%s\\n' \"$name\" > \"$call_dir/name\"\n")
	b.WriteString("printf '%s\\n' \"$$\" > \"$call_dir/pid\"\n")
	b.WriteString(": > \"$call_dir/args\"\n")
	b.WriteString("if [ \"$#\" -gt 0 ]; then\n")
	b.WriteString("  printf '%s\\000' \"$@\" > \"$call_dir/args\"\n")
	b.WriteString("fi\n")
	fmt.Fprintf(&b, "printf '%%s' \"${%s-}\" > \"$call_dir/env\"\n", detExecEnvVar)
	b.WriteString("date +%s%N > \"$call_dir/start\"\n")
	b.WriteString("printf 'start %s\\n' \"$name\" >> \"$events_file\"\n")
	b.WriteString("cat > \"$call_dir/stdin\"\n")
	switch spec.mode {
	case detExecModePayload:
		if spec.leaveChild {
			b.WriteString("sleep 60 </dev/null >/dev/null 2>&1 &\n")
			b.WriteString("printf '%s\\n' \"$!\" > \"$call_dir/child_pid\"\n")
		}
		if spec.stderrLine != "" {
			fmt.Fprintf(&b, "printf '%%s\\n' %s >&2\n", detExecShellQuote(spec.stderrLine))
		}
		fmt.Fprintf(&b, "cat %s\n", detExecShellQuote(payloadPath))
		b.WriteString("date +%s%N > \"$call_dir/exit\"\n")
		b.WriteString("printf 'exit %s\\n' \"$name\" >> \"$events_file\"\n")
		fmt.Fprintf(&b, "exit %d\n", spec.exitCode)
	case detExecModeExitOnly:
		b.WriteString("date +%s%N > \"$call_dir/exit\"\n")
		b.WriteString("printf 'exit %s\\n' \"$name\" >> \"$events_file\"\n")
		fmt.Fprintf(&b, "exit %d\n", spec.exitCode)
	case detExecModeWaitSignal:
		b.WriteString("child=\"\"\n")
		b.WriteString("trap 'printf \"TERM\\n\" > \"$call_dir/signal\"; date +%s%N > \"$call_dir/exit\"; printf \"exit %s\\n\" \"$name\" >> \"$events_file\"; [ -n \"$child\" ] && kill \"$child\" 2>/dev/null || true; exit 143' TERM\n")
		b.WriteString("printf 'ready\\n' > \"$call_dir/ready\"\n")
		b.WriteString("while true; do\n")
		b.WriteString("  sleep 60 </dev/null >/dev/null 2>&1 &\n")
		b.WriteString("  child=$!\n")
		b.WriteString("  printf '%s\\n' \"$child\" > \"$call_dir/child_pid\"\n")
		b.WriteString("  wait \"$child\"\n")
		b.WriteString("done\n")
	}
	return b.String()
}

func detExecParseArgs(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	trimmed := bytes.TrimSuffix(raw, []byte{0})
	parts := bytes.Split(trimmed, []byte{0})
	args := make([]string, len(parts))
	for i, p := range parts {
		args[i] = string(p)
	}
	return args
}

func detExecAssertProcessGone(t *testing.T, label string, pid int) {
	t.Helper()
	if pid <= 0 {
		t.Errorf("%s recorded invalid PID %d", label, pid)
		return
	}
	deadline := time.Now().Add(detExecReapWait)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("%s process (pid %d) is still alive after %v (kill(pid, 0) = %v; want ESRCH)", label, pid, detExecReapWait, err)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func detExecWantResult(t *testing.T, status engine.HealthStatus, env *detExecEnv, testIDs []string, failChecks ...string) *engine.DetectionResult {
	t.Helper()
	res := &engine.DetectionResult{Status: status}
	for _, testID := range testIDs {
		pluginName := detFakeForTest[testID]
		spec := env.plugins[pluginName]
		if spec == nil || spec.response == nil {
			t.Fatalf("test table: %s ran but %s has no staged response", testID, pluginName)
		}
		entry := engine.TestResult{
			TestID:        testID,
			PluginVersion: spec.response.PluginVersion,
			RawOutput:     spec.response.RawOutput,
		}
		for _, m := range spec.response.Measurements {
			c := detPassOf(m)
			if slices.Contains(failChecks, c.CheckID) {
				c.Result = engine.CheckFail
			}
			entry.Checks = append(entry.Checks, c)
		}
		res.Tests = append(res.Tests, entry)
	}
	return res
}
