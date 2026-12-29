// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package k8stest

import (
	"slices"
	"strings"
	"testing"
)

// AssertErrContains fails the test if err is nil or missing any substring in wantSubstrings.
func AssertErrContains(t testing.TB, err error, wantSubstrings ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error containing %q, got nil", wantSubstrings)
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q missing substring %q", err.Error(), want)
		}
	}
}

// PrefixedLogLines returns all log messages in logOutput whose message body (after ": ")
// starts with prefix.
func PrefixedLogLines(logOutput, prefix string) []string {
	var matched []string
	for _, line := range strings.Split(logOutput, "\n") {
		if _, msg, ok := strings.Cut(line, ": "); ok && strings.HasPrefix(msg, prefix) {
			matched = append(matched, msg)
		}
	}
	return matched
}

// AssertAddonSummaryLines verifies that infoOut contains exactly one JobSet and one Kueue
// summary line matching wantJobSet and wantKueue (or 0 lines when the expected string is "").
func AssertAddonSummaryLines(t testing.TB, infoOut, wantJobSet, wantKueue string) {
	t.Helper()
	assertSinglePrefixedLine(t, infoOut, "JobSet: ", wantJobSet)
	assertSinglePrefixedLine(t, infoOut, "Kueue: ", wantKueue)
}

func assertSinglePrefixedLine(t testing.TB, infoOut, prefix, want string) {
	t.Helper()
	lines := PrefixedLogLines(infoOut, prefix)
	if want == "" {
		if len(lines) != 0 {
			t.Errorf("expected 0 %q summary lines, got %v", strings.TrimSpace(prefix), lines)
		}
		return
	}
	if !slices.Equal(lines, []string{want}) {
		t.Errorf("%q summary lines = %v, want [%q]\nfull info:\n%s", strings.TrimSpace(prefix), lines, want, infoOut)
	}
}
