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

package journey_test

// Tests of runs that return an error instead of a report: a resume with
// nothing open, a ladder with no step left, a plugin missing at startup, a
// test plugin error in the middle of detection, and checks that all give no
// result.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/e2etest/internal/testutil"
	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/engine"

	"github.com/google/go-cmp/cmp"
	"gopkg.in/yaml.v3"
)

// Expected substrings in orchestrator error messages.
const (
	noOpenJourneyText = "no open journey to resume"
	// verdictNotInSpecText is in the message of ErrVerdictNotInSpec.
	verdictNotInSpecText = "the open journey has a verdict that is no longer in the spec (this can happen after a spec update); run without --resume-after-recovery to start a new check"
	ladderExhaustedText  = "recovery ladder exhausted"
)

// checkErrorContains checks that the message of err, which call returned,
// holds each of want.
func checkErrorContains(t *testing.T, call string, err error, want ...string) {
	t.Helper()
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	for _, w := range want {
		if !strings.Contains(msg, w) {
			t.Errorf("%s error = %v, want its message to contain %q", call, err, w)
		}
	}
}

// logRecorder is a slog.Handler that keeps every record at every level, with
// the attributes it carries or got through Logger.With. It drops group names,
// so a test finds an attribute by its own key.
type logRecorder struct {
	mu    *sync.Mutex
	kept  *[]logRecord
	attrs []slog.Attr
}

// logRecord is one record a logRecorder kept: its level, its message, and its
// attributes as text, in order.
type logRecord struct {
	level   slog.Level
	message string
	attrs   []logAttr
}

type logAttr struct{ key, value string }

func newLogRecorder() *logRecorder {
	return &logRecorder{mu: new(sync.Mutex), kept: new([]logRecord)}
}

func (r *logRecorder) Enabled(context.Context, slog.Level) bool { return true }

func (r *logRecorder) Handle(_ context.Context, record slog.Record) error {
	kept := logRecord{level: record.Level, message: record.Message}
	for _, a := range r.attrs {
		kept.attrs = appendAttr(kept.attrs, a)
	}
	record.Attrs(func(a slog.Attr) bool {
		kept.attrs = appendAttr(kept.attrs, a)
		return true
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	*r.kept = append(*r.kept, kept)
	return nil
}

func (r *logRecorder) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &logRecorder{mu: r.mu, kept: r.kept, attrs: append(slices.Clone(r.attrs), attrs...)}
}

func (r *logRecorder) WithGroup(string) slog.Handler { return r }

// records returns the records kept so far.
func (r *logRecorder) records() []logRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(*r.kept)
}

// appendAttr adds a to attrs as text, or each attribute in a if it is a group.
func appendAttr(attrs []logAttr, a slog.Attr) []logAttr {
	v := a.Value.Resolve()
	if v.Kind() == slog.KindGroup {
		for _, member := range v.Group() {
			attrs = appendAttr(attrs, member)
		}
		return attrs
	}
	return append(attrs, logAttr{key: a.Key, value: v.String()})
}

// attr returns the text of the first attribute named key, or "".
func (rec logRecord) attr(key string) string {
	for _, a := range rec.attrs {
		if a.key == key {
			return a.value
		}
	}
	return ""
}

// text is the message and the value of every attribute not named in skip, one
// per line.
func (rec logRecord) text(skip ...string) string {
	lines := []string{rec.message}
	for _, a := range rec.attrs {
		if !slices.Contains(skip, a.key) {
			lines = append(lines, a.value)
		}
	}
	return strings.Join(lines, "\n")
}

// checkResumeFindsNoJourney runs call, a resume with testutil.ActionReboot, and
// checks that it fails with ErrNoOpenJourney and noOpenJourneyText, returns no
// report, runs no plugin, and leaves the archive empty.
func checkResumeFindsNoJourney(t *testing.T, h *lifecycleHarness, call string) {
	t.Helper()
	report, err := h.run(t.Context(), testutil.ActionReboot)
	if !errors.Is(err, engine.ErrNoOpenJourney) {
		t.Errorf("%s error = %v, want %v", call, err, engine.ErrNoOpenJourney)
	}
	checkErrorContains(t, call, err, noOpenJourneyText)
	if report != nil {
		t.Errorf("%s report = %+v, want nil", call, report)
	}
	checkPluginsRan(t, h, call)
	if got := h.archived(t); len(got) != 0 {
		t.Errorf("%s archived %q, want nothing", call, got)
	}
}

// checkErrorKeepsJourneyOpen checks what call, a run that failed on a new
// journey before saving a report, leaves for the runs a customer tries next.
// It checks that through those runs rather than the history files, whose
// contents after an error no doc describes.
func checkErrorKeepsJourneyOpen(t *testing.T, h *lifecycleHarness, call string) {
	t.Helper()
	// On error the journey stays open, and a run that ends with an error
	// does not archive it.
	checkOpenJourney(t, h, call, true)
	if got := h.archived(t); len(got) != 0 {
		t.Errorf("%s archived %q, want nothing", call, got)
	}
	found := dirContents(t, h.journeyDir())

	// A run counts only once its report is saved, so the journey has no
	// recommended action yet. A resume with any action fails with
	// ErrNoOpenJourney and leaves journey/ untouched (Unfinished Runs, Resume
	// Rules, Named Errors).
	h.clearPluginCalls(t)
	resume := fmt.Sprintf("Orchestrator.Run(resume=%q) after %s", testutil.ActionReboot, call)
	checkResumeFindsNoJourney(t, h, resume)
	if diff := cmp.Diff(found, dirContents(t, h.journeyDir())); diff != "" {
		t.Errorf("%s changed journey/ (-before +after):\n%s", resume, diff)
	}

	// A plain run archives journey/ as found and starts a new journey (Resume
	// Rules, Unfinished Runs). On a healthy node that journey passes and is
	// archived too (Retention).
	shippedWritePlugin(t, h.pluginDir, shippedHV, shippedReplayScript, nil)
	h.setResponses(t, shippedRead(t, shippedEMClean), shippedHVResponse(t, shippedHVClean))
	fresh := fmt.Sprintf("Orchestrator.Run(resume=%q) after %s", "", call)
	report, err := h.run(t.Context(), "")
	if err != nil {
		t.Fatalf("%s unexpected error: %v", fresh, err)
	}
	checkReport(t, h, fresh, report, "", "")
	checkOpenJourney(t, h, fresh, false)
	archived := h.archived(t)
	i := slices.Index(archived, report.JourneyID)
	if len(archived) != 2 || i < 0 {
		t.Fatalf("%s archived %q, want the journey left open and %s", fresh, archived, report.JourneyID)
	}
	left := archived[1-i]
	if diff := cmp.Diff(found, dirContents(t, h.archiveDir(left))); diff != "" {
		t.Errorf("%s archive/%s differs from the journey left open (-want +got):\n%s", fresh, left, diff)
	}
}

// TestResumeWithoutOpenJourneyFails resumes on a state directory that never
// had a journey, as a customer who adds the flag to a first run would. There
// is no step to check, so the run fails with ErrNoOpenJourney, whose message
// says there is no open journey to resume, and starts nothing.
func TestResumeWithoutOpenJourneyFails(t *testing.T) {
	h := newLifecycleHarness(t, nil, shippedRead(t, shippedEMClean), shippedHVResponse(t, shippedHVClean))
	call := fmt.Sprintf("Orchestrator.Run(resume=%q)", testutil.ActionReboot)
	checkResumeFindsNoJourney(t, h, call)
	checkOpenJourney(t, h, call, false)
}

// TestResumeAfterVerdictLeftSpecFails updates the spec between a failed run
// and its resume, as an upgrade that renames a check does. The open journey
// failed gpu_xid_79, which the new spec maps under another verdict ID, so the
// resume cannot pick the tests to rerun. It fails with ErrVerdictNotInSpec,
// whose message names the verdict and says to run without the flag, and
// leaves the journey open. A plain run then archives it and starts over.
func TestResumeAfterVerdictLeftSpecFails(t *testing.T) {
	const (
		verdict = "gpu_xid_79"
		renamed = "gpu_xid_79_renamed"
	)
	h := newLifecycleHarness(t, nil, shippedRead(t, shippedEMClean), hvWithXID(t, "79"))
	mustRecommend(t, h, "", testutil.ActionReboot)
	found := dirContents(t, h.journeyDir())

	spec := shippedLoadSpec(t)
	r := slices.IndexFunc(spec.AttributionRules, func(a engine.AttributionRule) bool { return a.Verdict == verdict })
	m := slices.IndexFunc(spec.VerdictMappings, func(m engine.VerdictMapping) bool { return m.Verdict == verdict })
	if r < 0 || m < 0 {
		t.Fatalf("the shipped spec has no attributionRules and verdictMappings entry for %s", verdict)
	}
	spec.AttributionRules[r].Verdict = renamed
	spec.VerdictMappings[m].Verdict = renamed
	raw, err := yaml.Marshal(spec)
	if err != nil {
		t.Fatalf("yaml.Marshal(spec) unexpected error: %v", err)
	}
	if h.spec, err = engine.ParseSpec(raw); err != nil {
		t.Fatalf("engine.ParseSpec(renamed spec) unexpected error: %v", err)
	}

	h.setBootID(t, "boot-2")
	h.setResponses(t, shippedRead(t, shippedEMClean), shippedHVResponse(t, shippedHVClean))
	h.clearPluginCalls(t)

	call := fmt.Sprintf("Orchestrator.Run(attempt=2, resume=%q)", testutil.ActionReboot)
	report, err := h.run(t.Context(), testutil.ActionReboot)
	if !errors.Is(err, engine.ErrVerdictNotInSpec) {
		t.Errorf("%s error = %v, want %v", call, err, engine.ErrVerdictNotInSpec)
	}
	checkErrorContains(t, call, err, verdictNotInSpecText, verdict)
	if report != nil {
		t.Errorf("%s report = %+v, want nil", call, report)
	}
	// Validation fails before Detection, so no plugin runs.
	checkPluginsRan(t, h, call)
	checkOpenJourney(t, h, call, true)
	if diff := cmp.Diff(found, dirContents(t, h.journeyDir())); diff != "" {
		t.Errorf("%s changed journey/ (-before +after):\n%s", call, diff)
	}

	fresh := fmt.Sprintf("Orchestrator.Run(resume=%q) after %s", "", call)
	report, err = h.run(t.Context(), "")
	if err != nil {
		t.Fatalf("%s unexpected error: %v", fresh, err)
	}
	checkOpenJourney(t, h, fresh, false)
	archived := h.archived(t)
	i := slices.Index(archived, report.JourneyID)
	if len(archived) != 2 || i < 0 {
		t.Fatalf("%s archived %q, want the journey left open and %s", fresh, archived, report.JourneyID)
	}
	if diff := cmp.Diff(found, dirContents(t, h.archiveDir(archived[1-i]))); diff != "" {
		t.Errorf("%s archive differs from the journey left open (-want +got):\n%s", fresh, diff)
	}
}

// TestExhaustedLadderReturnsError loads a spec file through Config.SpecPath,
// with Config.Spec unset, as a customer passing --spec would. The file narrows
// the gpu_xid_79 ladder to the reboot alone, so a fault that persists after
// the reboot has no step left. The shipped ladder would escalate to
// report-faulty-host here instead, so the error also shows the engine read the
// file. Its message names the failing check and the step already taken.
func TestExhaustedLadderReturnsError(t *testing.T) {
	// check is the failing check whose ladder the spec file narrows.
	const check = "gpu_xid_79"
	spec := shippedLoadSpec(t)
	i := slices.IndexFunc(spec.VerdictMappings, func(m engine.VerdictMapping) bool { return m.Verdict == check })
	if i < 0 {
		t.Fatalf("the shipped spec has no verdictMappings entry for %s", check)
	}
	spec.VerdictMappings[i].RecoveryActions = []string{testutil.ActionReboot}
	raw, err := yaml.Marshal(spec)
	if err != nil {
		t.Fatalf("yaml.Marshal(spec) unexpected error: %v", err)
	}
	oneStepSpec, err := engine.ParseSpec(raw)
	if err != nil {
		t.Fatalf("engine.ParseSpec(one-step spec) unexpected error: %v", err)
	}
	specPath := filepath.Join(t.TempDir(), "one_step_spec.yaml")
	if err := os.WriteFile(specPath, raw, 0o600); err != nil {
		t.Fatalf("write %s: %v", specPath, err)
	}

	h := newLifecycleHarness(t, oneStepSpec, shippedRead(t, shippedEMClean), hvWithXID(t, "79"))
	// oneStepSpec only told the harness which recovery plugins to stage. The
	// engine gets the file and no Spec.
	h.spec, h.specPath = nil, specPath

	mustRecommend(t, h, "", testutil.ActionReboot)

	h.setBootID(t, "boot-2")
	h.clearPluginCalls(t)

	call := fmt.Sprintf("Orchestrator.Run(attempt=2, resume=%q)", testutil.ActionReboot)
	report2, err := h.run(t.Context(), testutil.ActionReboot)
	if !errors.Is(err, engine.ErrLadderExhausted) {
		t.Errorf("%s error = %v, want %v", call, err, engine.ErrLadderExhausted)
	}
	// The error message has "recovery ladder exhausted" and the checks and
	// steps taken.
	checkErrorContains(t, call, err, ladderExhaustedText, check, testutil.ActionReboot)
	if report2 != nil {
		t.Errorf("%s report = %+v, want nil on exhausted ladder", call, report2)
	}
	checkOpenJourney(t, h, call, true)
	// The resume retested the node, but Recovery stopped at Plan, so no
	// recovery plugin ran.
	checkPluginsRan(t, h, call, shippedEM, shippedHV)
}

// TestMissingPluginFailsStartup removes a plugin the shipped spec names from
// the plugin directory. engine.New must fail and name the plugin before any
// plugin runs or the state directory is touched, so a broken install shows up
// before a journey starts.
func TestMissingPluginFailsStartup(t *testing.T) {
	tests := []struct {
		name      string
		plugin    string
		wantNames []string
		wantErr   error
	}{
		{
			// Detection resolves every test plugin when it is built.
			name:      "test_plugin",
			plugin:    shippedHV,
			wantNames: []string{shippedHV},
		},
		{
			// Recovery resolves the plugin of every registered action when it
			// is built, and names the action as well as the plugin.
			name:      "recovery_plugin",
			plugin:    pluginRnR,
			wantNames: []string{testutil.ActionRnR, pluginRnR},
			wantErr:   engine.ErrPluginUnavailable,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newLifecycleHarness(t, nil, shippedRead(t, shippedEMClean), shippedHVResponse(t, shippedHVClean))
			if err := os.Remove(filepath.Join(h.pluginDir, tc.plugin)); err != nil {
				t.Fatalf("remove plugin %s: %v", tc.plugin, err)
			}
			call := fmt.Sprintf("engine.New() without %s", tc.plugin)

			o, err := engine.New(h.config(""))
			if o != nil || err == nil {
				t.Fatalf("%s = (%v, %v), want no orchestrator and an error", call, o, err)
			}
			checkErrorContains(t, call, err, tc.wantNames...)
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Errorf("%s error = %v, want %v", call, err, tc.wantErr)
			}
			checkPluginsRan(t, h, call)
			if got := testutil.ListDir(t, h.stateDir); len(got) != 0 {
				t.Errorf("%s left %q in the state directory, want it untouched", call, got)
			}
		})
	}
}

// TestPluginErrorMidDetectionKeepsJourneyOpen has dsx-hv-plugin, the second
// test in the suite, exit 1 with an error body after
// gce-emergent-maintenance-plugin passes.
// Detection stops at the test that failed to run and logs the plugin's raw
// output. The run returns an error whose message holds the plugin's reason,
// and no report, and keeps the journey open with no step a resume could check.
func TestPluginErrorMidDetectionKeepsJourneyOpen(t *testing.T) {
	const call = `Orchestrator.Run(resume="")`
	h := newLifecycleHarness(t, nil, shippedRead(t, shippedEMClean), shippedHVResponse(t, shippedHVClean))
	shippedWritePlugin(t, h.pluginDir, shippedHV, hvPluginErrorScript, nil)

	rec := newLogRecorder()
	report, err := h.runLogged(t.Context(), "", rec)
	if report != nil {
		t.Errorf("%s report = %+v, want nil", call, report)
	}
	// An engine error's message includes the stage prefix and the reason,
	// and TestPluginError.Error() returns Reason.
	checkErrorContains(t, call, err, hvPluginErrorReason)
	// Detection logs a failed plugin's raw output.
	if !slices.ContainsFunc(rec.records(), func(r logRecord) bool { return strings.Contains(r.text(), hvPluginErrorRawOutput) }) {
		t.Errorf("%s logged no record holding the plugin's raw output %q, want one", call, hvPluginErrorRawOutput)
	}
	// Detection runs the tests in suite order and stops at the first that
	// fails to run. So the recorded gce-emergent-maintenance-plugin check came
	// before dsx-hv-plugin failed, and no recovery plugin ran after it.
	checkPluginsRan(t, h, call, shippedEM, shippedHV)
	if got := readTestRequest(t, h.pluginDir, shippedEM).TestID; got != shippedTestEM {
		t.Errorf("%s last %s request TestID = %q, want %q", call, shippedEM, got, shippedTestEM)
	}
	checkErrorKeepsJourneyOpen(t, h, call)
}

// noResultLogKey identifies one expected NO_RESULT log entry by check ID and
// required reason substring.
type noResultLogKey struct{ Check, Reason string }

// wantAllNoResultChecks gathers every expected check result from h's staged
// responses and verifies that there is at least one, every check is NO_RESULT,
// and the first check comes from a staged measurement error.
func wantAllNoResultChecks(t *testing.T, h *lifecycleHarness) []engine.CheckResult {
	t.Helper()
	var noResult []engine.CheckResult
	for _, test := range h.wantTests(t, h.spec) {
		noResult = append(noResult, test.Checks...)
	}
	if len(noResult) == 0 {
		t.Fatalf("staged responses give no check results, want some")
	}
	for _, c := range noResult {
		if c.Result != engine.CheckNoResult {
			t.Fatalf("staged responses give %s the result %s, want %s for every check", c.CheckID, c.Result, engine.CheckNoResult)
		}
	}
	if first := noResult[0]; first.Error == noMeasurementReason {
		t.Fatalf("first check %s has no staged measurement, want its error to be the first reason", first.CheckID)
	}
	return noResult
}

// buildNoResultLogExpectations returns the expected NO_RESULT log counts and
// word-boundary check-name regexps for noResult, verifying that no staged
// measurement error itself names a check ID.
func buildNoResultLogExpectations(t *testing.T, noResult []engine.CheckResult) (map[noResultLogKey]int, map[string]*regexp.Regexp) {
	t.Helper()
	want := make(map[noResultLogKey]int)
	for _, c := range noResult {
		k := noResultLogKey{Check: c.CheckID, Reason: c.Error}
		if c.Error == noMeasurementReason {
			k.Reason = ""
		}
		want[k]++
	}
	names := make(map[string]*regexp.Regexp)
	for k := range want {
		// \b keeps nvlink_fabric from matching nvlink_fabric_health.
		names[k.Check] = regexp.MustCompile(`\b` + regexp.QuoteMeta(k.Check) + `\b`)
	}
	// If a staged error named a check, a record that only repeats the reason
	// could pass for one the engine named.
	for k := range want {
		for id, name := range names {
			if name.MatchString(k.Reason) {
				t.Fatalf("staged error %q of %s names check %s, want staged errors that name no check", k.Reason, k.Check, id)
			}
		}
	}
	return want, names
}

// checkNoResultLogs verifies that records contain one log record per NO_RESULT
// check in noResult, naming the check ID outside reason and carrying its
// reason in the reason attribute.
func checkNoResultLogs(t *testing.T, call string, noResult []engine.CheckResult, records []logRecord) {
	t.Helper()
	// A record counts for a NO_RESULT check only when the engine names the
	// check ID itself, in the message or an attribute other than reason. Its
	// reason must hold the staged measurement error, which the Detection test
	// plan (case 4.13) takes as the check's reason. A listed check that no
	// measurement reported has a reason no doc words, so any non-empty reason
	// will do. Other records may name a check too, so each check counts at
	// most as many records as it has NO_RESULT results.
	want, names := buildNoResultLogExpectations(t, noResult)
	got := make(map[noResultLogKey]int)
	for _, r := range records {
		reason := r.attr("reason")
		if reason == "" {
			continue
		}
		own := r.text("reason")
		for k, n := range want {
			if got[k] < n && strings.Contains(reason, k.Reason) && names[k.Check].MatchString(own) {
				got[k]++
			}
		}
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("%s log records that name the NO_RESULT check outside reason and give its reason (-want +got):\n%s", call, diff)
	}
}

// TestAllChecksSkippedFailsClosed has both test plugins return an error on
// every measurement, so no check passes or fails. Detection does not call a
// node healthy with no evidence, so the run fails closed: no report, an error
// that gives the count of checks with no result and the first reason, a log
// record for each of those checks, and a journey kept open with no step a
// resume could check.
func TestAllChecksSkippedFailsClosed(t *testing.T) {
	const call = `Orchestrator.Run(resume="")`
	h := newLifecycleHarness(t, nil,
		withAllErrors(t, shippedRead(t, shippedEMClean)),
		withAllErrors(t, shippedHVResponse(t, shippedHVClean)))

	rec := newLogRecorder()
	report, err := h.runLogged(t.Context(), "", rec)
	if err == nil {
		t.Errorf("%s error = nil, want an error", call)
	}
	// Neither named error describes this failure: the journey exists and no
	// recovery step was planned.
	for _, sentinel := range []error{engine.ErrNoOpenJourney, engine.ErrLadderExhausted} {
		if errors.Is(err, sentinel) {
			t.Errorf("%s error = %v, want an error other than %v", call, err, sentinel)
		}
	}
	if report != nil {
		t.Errorf("%s report = %+v, want nil", call, report)
	}
	checkPluginsRan(t, h, call, shippedEM, shippedHV)

	// With no check passing or failing, the error has the count and the
	// first reason, and Detection logs each
	// NO_RESULT check with its reason in a reason attribute.
	noResult := wantAllNoResultChecks(t, h)
	checkErrorContains(t, call, err, strconv.Itoa(len(noResult)), noResult[0].Error)
	checkNoResultLogs(t, call, noResult, rec.records())
	checkErrorKeepsJourneyOpen(t, h, call)
}
