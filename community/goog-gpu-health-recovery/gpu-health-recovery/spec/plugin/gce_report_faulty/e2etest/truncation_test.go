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

// Tests for size limits and truncation.
//
// The harness checks both caps on every run: no error_message is longer than
// 1024 bytes and no description is longer than 32768 bytes. These tests
// check what is kept and what the truncation looks like.

package e2etest

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/go-cmp/cmp"
)

// truncationWarningRE matches a stderr warning line about truncation without
// pinning its exact wording.
var truncationWarningRE = regexp.MustCompile(`(?i)truncated|truncation|omitted`)

// tooLargeRE is the reason for a description that is over the cap without
// any health check.
var tooLargeRE = regexp.MustCompile(`^description too large: (\d+) bytes without health checks, want at most 32768$`)

func wantTruncationWarning(t *testing.T, r *result) {
	t.Helper()
	if !truncationWarningRE.Match(r.stderr) {
		t.Errorf("stderr has no warning about the truncation (no match for %s)\nstderr: %.4000s", truncationWarningRE, r.stderr)
	}
}

// runWithMessages runs the canonical request with one failure that has
// messages and returns its error_message.
func runWithMessages(t *testing.T, messages ...string) (*result, string) {
	t.Helper()
	req := requestWithoutLog()
	journeyOf(req)[fieldFailures] = arr{failure("some_check", nodeTarget, messages...)}
	r := run(t, req)
	checks := checksOf(t, wantCommand(t, r))
	if len(checks) != 1 {
		t.Fatalf("got %d health checks, want 1\n%s", len(checks), r)
	}
	return r, checks[0].ErrorMessage
}

// TestErrorMessageWithinLimit checks that an error_message of at most 1024
// bytes is not truncated, even when it looks truncated.
func TestErrorMessageWithinLimit(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		messages []string
	}{
		{name: "1023_bytes", messages: []string{strings.Repeat("a", 1023)}},
		{name: "exactly_1024_bytes", messages: []string{strings.Repeat("a", 1024)}},
		{name: "exactly_1024_bytes_joined", messages: []string{strings.Repeat("a", 511), strings.Repeat("b", 511)}},
		{name: "exactly_1024_bytes_multibyte", messages: []string{strings.Repeat("é", 512)}},
		{name: "ends_with_the_suffix", messages: []string{"short" + truncationSuffix}},
		// 1024 bytes that take more than 1024 bytes once escaped.
		{name: "exactly_1024_quotes", messages: []string{strings.Repeat("'", 1024)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, got := runWithMessages(t, tc.messages...)

			if want := strings.Join(tc.messages, "; "); got != want {
				t.Errorf("error_message (%d bytes) differs from the joined messages (%d bytes), want it unchanged\ngot: %q", len(got), len(want), got)
			}
		})
	}
}

// TestErrorMessageTruncated checks that an error_message of more than 1024
// UTF-8 bytes is cut at a rune boundary so that the prefix plus
// "... [truncated]" fits within 1024 bytes, and stderr has a warning.
//
// The prefix is as long as fits: the result is longer than 1024 bytes minus
// the width of the first rune that was cut.
func TestErrorMessageTruncated(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		messages []string
	}{
		{name: "1025_bytes", messages: []string{strings.Repeat("a", 1025)}},
		{name: "one_long_message", messages: []string{strings.Repeat("0123456789", 500)}},
		{name: "long_only_when_joined", messages: []string{strings.Repeat("a", 600), strings.Repeat("b", 600)}},
		{name: "many_short_messages", messages: strings.Split(strings.Repeat("message,", 400), ",")},
		{name: "cut_in_the_separator", messages: []string{strings.Repeat("a", 1008), strings.Repeat("b", 100)}},
		{name: "two_byte_runes", messages: []string{strings.Repeat("é", 600)}},
		{name: "two_byte_runes_odd_offset", messages: []string{"a" + strings.Repeat("é", 600)}},
		{name: "three_byte_runes", messages: []string{strings.Repeat("名", 400)}},
		{name: "three_byte_runes_offset_1", messages: []string{"a" + strings.Repeat("名", 400)}},
		{name: "three_byte_runes_offset_2", messages: []string{"ab" + strings.Repeat("名", 400)}},
		{name: "four_byte_runes", messages: []string{strings.Repeat("🔥", 300)}},
		{name: "four_byte_runes_offset_1", messages: []string{"a" + strings.Repeat("🔥", 300)}},
		{name: "four_byte_runes_offset_2", messages: []string{"ab" + strings.Repeat("🔥", 300)}},
		{name: "four_byte_runes_offset_3", messages: []string{"abc" + strings.Repeat("🔥", 300)}},
		{name: "quotes_and_pipes", messages: []string{strings.Repeat("'|", 600)}},
		{name: "ends_with_the_suffix", messages: []string{strings.Repeat("a", 1100) + truncationSuffix}},
		{name: "one_megabyte", messages: []string{strings.Repeat("0123456789abcdef", 1<<16)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			full := strings.Join(tc.messages, "; ")

			r, got := runWithMessages(t, tc.messages...)

			prefix, ok := strings.CutSuffix(got, truncationSuffix)
			if !ok {
				t.Fatalf("error_message doesn't end with %q: %q", truncationSuffix, got)
			}
			if !strings.HasPrefix(full, prefix) {
				t.Fatalf("error_message without the suffix is not a prefix of the joined messages: %q", got)
			}
			if !utf8.ValidString(prefix) {
				t.Errorf("error_message was cut inside a rune: %q", got)
			}
			// The harness has checked len(got) <= 1024.
			_, cut := utf8.DecodeRuneInString(full[len(prefix):])
			if len(got)+cut <= maxErrorMessageBytes {
				t.Errorf("error_message is %d bytes and the next rune is %d bytes, so a longer prefix fits within %d bytes", len(got), cut, maxErrorMessageBytes)
			}
			wantTruncationWarning(t, r)
		})
	}
}

// TestOnlyLongMessagesTruncated checks that truncation is per health check.
// A long error_message doesn't change the entries around it.
func TestOnlyLongMessagesTruncated(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 3000)
	req := requestWithoutLog()
	journeyOf(req)[fieldFailures] = arr{
		failure("first", nodeTarget, "short first"),
		failure("long", gpu3333, long),
		failure("last", nodeTarget, "short last"),
	}

	r := run(t, req)

	wantChecks(t, r,
		Check{Name: "first", Target: nodeTarget, ErrorMessage: "short first"},
		Check{Name: "long", Target: gpu3333, ErrorMessage: long[:maxErrorMessageBytes-len(truncationSuffix)] + truncationSuffix},
		Check{Name: "last", Target: nodeTarget, ErrorMessage: "short last"},
	)
}

// numberedFailures returns n failures on the node, named check_0000 to
// check_<n-1>, each with one message made of its number and fill repeated
// to size bytes. It also returns the health checks they map to when nothing
// is cut.
func numberedFailures(n, size int, fill string) (arr, []Check) {
	var failures arr
	var checks []Check
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("check_%04d", i)
		message := fmt.Sprintf("%04d:", i)
		message += strings.Repeat(fill, (size-len(message))/len(fill))
		failures = append(failures, failure(name, nodeTarget, message))
		checks = append(checks, Check{Name: name, Target: nodeTarget, ErrorMessage: message})
	}
	return failures, checks
}

// wantTailOmitted checks the total size cap: health_checks is some leading
// entries of want, unchanged and in order, followed by one marker entry that
// counts the rest. It returns the number of entries kept.
func wantTailOmitted(t *testing.T, r *result, want []Check) int {
	t.Helper()
	got := checksOf(t, wantCommand(t, r))
	if len(got) == 0 {
		t.Fatalf("health_checks is empty\n%s", r)
	}
	for i, hc := range (*r.cmd.Description.HealthChecks)[:len(got)-1] {
		if hc.Target == nil {
			t.Errorf("health_checks[%d] has no target, want only the final marker entry without one", i)
		}
	}
	marker, kept := got[len(got)-1], got[:len(got)-1]
	if marker.Name != truncationMarkerName {
		t.Fatalf("the last health check is %q, want the marker entry %q", marker.Name, truncationMarkerName)
	}
	if marker.Target != "" {
		t.Errorf("the marker entry has the target %s, want none", marker.Target)
	}
	if len(kept) >= len(want) {
		t.Fatalf("%d health checks kept out of %d, yet there is a marker entry", len(kept), len(want))
	}
	for i := range want {
		want[i].Target = jsonTokens(t, want[i].Target)
	}
	if diff := cmp.Diff(want[:len(kept)], kept); diff != "" {
		t.Errorf("the health checks kept are not the leading entries (-want +got):\n%s", diff)
	}
	m := markerMessageRE.FindStringSubmatch(marker.ErrorMessage)
	if m == nil {
		t.Fatalf("marker error_message = %q, want a match for %s", marker.ErrorMessage, markerMessageRE)
	}
	if omitted, _ := strconv.Atoi(m[1]); omitted != len(want)-len(kept) {
		t.Errorf("the marker counts %d omitted health checks, want %d (%d of %d kept)", omitted, len(want)-len(kept), len(kept), len(want))
	}
	wantTruncationWarning(t, r)
	return len(kept)
}

// TestDescriptionWithinLimit checks that a description of at most 32768 bytes
// keeps every health check and has no marker entry.
func TestDescriptionWithinLimit(t *testing.T) {
	t.Parallel()
	// About 30 KiB.
	failures, want := numberedFailures(28, 1000, "a")
	req := requestWithoutLog()
	journeyOf(req)[fieldFailures] = failures

	r := run(t, req)

	wantChecks(t, r, want...)
	if n := len(r.cmd.RawDescription); n < 28*1000 {
		t.Errorf("description is %d bytes, want the fixture to come close to the %d byte cap", n, maxDescriptionBytes)
	}
}

// TestDescriptionTailOmitted checks that when the description is still over
// 32768 bytes after the per-message truncation, the plugin keeps the fixed
// fields and as many leading health checks as fit and replaces the rest with
// a marker entry.
func TestDescriptionTailOmitted(t *testing.T) {
	t.Parallel()
	const perEntry = 1000
	tests := []struct {
		name string
		// n failures, each with a message of size bytes made of fill.
		n, size int
		fill    string
		// minKept and maxKept bound the number of entries kept.
		minKept, maxKept int
	}{
		// Each entry is about 1060 bytes, so 29 or 30 fit.
		{name: "ascii_1000_bytes", n: 100, size: perEntry, fill: "a", minKept: 28, maxKept: 30},
		{name: "one_over", n: 32, size: perEntry, fill: "a", minKept: 28, maxKept: 30},
		// Messages over the per-message cap are cut to 1024 bytes first.
		{name: "both_truncations", n: 100, size: 5000, fill: "a", minKept: 27, maxKept: 30},
		// The cap is on the escaped JSON: each quote takes 6 bytes there,
		// so only 5 entries of 1000 quotes fit.
		{name: "measured_after_escaping_quotes", n: 40, size: perEntry, fill: "'", minKept: 4, maxKept: 5},
		{name: "measured_after_escaping_pipes", n: 40, size: perEntry, fill: "|", minKept: 4, maxKept: 5},
		// A two-byte character takes 6 bytes escaped, so each entry of 1000
		// bytes is about 3050 bytes in the description.
		{name: "measured_after_escaping_non_ascii", n: 40, size: perEntry, fill: "\u00e9", minKept: 9, maxKept: 10},
		// A four-byte character takes 12 bytes escaped.
		{name: "measured_after_escaping_surrogate_pairs", n: 40, size: perEntry, fill: "\U0001F525", minKept: 9, maxKept: 10},
		// Each entry is about 70 bytes.
		{name: "many_small_entries", n: 5000, size: 10, fill: "a", minKept: 350, maxKept: 480},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			failures, want := numberedFailures(tc.n, tc.size, tc.fill)
			for i := range want {
				if m := want[i].ErrorMessage; len(m) > maxErrorMessageBytes {
					want[i].ErrorMessage = m[:maxErrorMessageBytes-len(truncationSuffix)] + truncationSuffix
				}
			}
			log := defaultJourneyLog(t)
			req := canonicalRequest(log.dir)
			journeyOf(req)[fieldFailures] = failures

			r := run(t, req)

			kept := wantTailOmitted(t, r, want)
			// As many as fit: the bounds leave room for optional escaping of
			// other JSON characters.
			if kept < tc.minKept || kept > tc.maxKept {
				t.Errorf("%d health checks kept, want between %d and %d (description is %d bytes)", kept, tc.minKept, tc.maxKept, len(r.cmd.RawDescription))
			}
			// The fixed fields are kept whatever is omitted.
			d := r.cmd.Description
			if *d.Version != "1.1" {
				t.Errorf("version = %q, want %q", *d.Version, "1.1")
			}
			if diff := cmp.Diff(canonicalActions, actionsOf(r.cmd)); diff != "" {
				t.Errorf("recovery_actions_taken mismatch (-want +got):\n%s", diff)
			}
			wantLogPath(t, r, log.tarball)
			wantBehaviors(t, r, canonicalBehaviors...)
		})
	}
}

// TestOmittedTailIsTheTail checks that entries are kept from the front, even
// when a later entry is small enough to fit in the space that is left.
func TestOmittedTailIsTheTail(t *testing.T) {
	t.Parallel()
	failures, want := numberedFailures(40, 1000, "a")
	failures = append(failures, failure("small_last", nodeTarget, "tiny"))
	want = append(want, Check{Name: "small_last", Target: nodeTarget, ErrorMessage: "tiny"})
	req := requestWithoutLog()
	journeyOf(req)[fieldFailures] = failures

	r := run(t, req)

	wantTailOmitted(t, r, want)
}

// manyActions returns n actions taken of 55 bytes each in the description,
// and what they map to.
func manyActions(n int) (arr, []Action) {
	var actions arr
	var want []Action
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("a-%04d", i)
		actions = append(actions, obj{"attempt": i, "action": name, "timestamp": "2026-10-22T01:15:12Z"})
		want = append(want, Action{Action: name, Timestamp: "2026-10-22T01:15:12Z"})
	}
	return actions, want
}

// TestNoHealthCheckFits checks that recovery_actions_taken is never
// truncated. When it leaves no room for even the first health check,
// health_checks holds only the marker entry, which counts every check.
func TestNoHealthCheckFits(t *testing.T) {
	t.Parallel()
	// 580 actions take about 31.9 KiB, which leaves room for the marker
	// entry and not for a health check of 1 KiB.
	actions, wantActions := manyActions(580)
	failures, want := numberedFailures(3, 1000, "a")
	req := requestWithoutLog()
	journeyOf(req)[fieldActionsTaken] = actions
	journeyOf(req)[fieldFailures] = failures

	r := run(t, req)

	if kept := wantTailOmitted(t, r, want); kept != 0 {
		t.Errorf("%d health checks kept, want 0", kept)
	}
	if diff := cmp.Diff(wantActions, actionsOf(r.cmd)); diff != "" {
		t.Errorf("recovery_actions_taken mismatch (-want +got):\n%s", diff)
	}
}

// TestDescriptionTooLarge checks that when the description is over 32768
// bytes even with health_checks reduced to the marker entry, the plugin
// returns an error instead of a command that breaks the cap.
func TestDescriptionTooLarge(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		actions int
	}{
		// 33 KiB and 550 KiB of actions.
		{name: "just_over", actions: 600},
		{name: "far_over", actions: 10000},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := requestWithoutLog()
			journeyOf(req)[fieldActionsTaken], _ = manyActions(tc.actions)

			r := run(t, req)

			got := wantError(t, r)
			m := tooLargeRE.FindStringSubmatch(got)
			if m == nil {
				t.Fatalf("reason = %q, want a match for %s", got, tooLargeRE)
			}
			if size, _ := strconv.Atoi(m[1]); size <= maxDescriptionBytes || size < tc.actions*55 {
				t.Errorf("reason reports %d bytes, want more than %d and at least the %d bytes of the actions", size, maxDescriptionBytes, tc.actions*55)
			}
		})
	}
}

// TestCheckNamedTruncated checks that a failing check whose check_id is
// "truncated" is a health check like any other, with its target. Only the
// marker entry has no target.
func TestCheckNamedTruncated(t *testing.T) {
	t.Parallel()
	namedTruncated := failure(truncationMarkerName, gpu3333, "3 additional health checks omitted; see journey log")
	wantNamed := Check{Name: truncationMarkerName, Target: gpu3333, ErrorMessage: "3 additional health checks omitted; see journey log"}

	t.Run("within_limit", func(t *testing.T) {
		t.Parallel()
		req := requestWithoutLog()
		journeyOf(req)[fieldFailures] = arr{
			failure("first", nodeTarget, "m"),
			namedTruncated,
		}

		r := run(t, req)

		wantChecks(t, r, Check{Name: "first", Target: nodeTarget, ErrorMessage: "m"}, wantNamed)
	})

	t.Run("with_tail_omitted", func(t *testing.T) {
		t.Parallel()
		failures, want := numberedFailures(60, 1000, "a")
		failures = append(arr{namedTruncated}, failures...)
		want = append([]Check{wantNamed}, want...)
		req := requestWithoutLog()
		journeyOf(req)[fieldFailures] = failures

		r := run(t, req)

		if kept := wantTailOmitted(t, r, want); kept < 2 {
			t.Errorf("%d health checks kept, want the check named %q and more", kept, truncationMarkerName)
		}
	})
}
