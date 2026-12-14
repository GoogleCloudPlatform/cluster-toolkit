// Copyright 2026 "Google LLC"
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

package telemetry

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
)

// TestNoOverEscapedPatterns guards against patterns being copied from the CI
// notebook's Python *source* (which contains \" and \n escapes) instead of the
// string's *value*.
func TestNoOverEscapedPatterns(t *testing.T) {
	for _, m := range substringErrMatchers {
		if strings.Contains(m.substring, `\`) {
			t.Errorf("base substring pattern contains a literal backslash: %q", m.substring)
		}
	}
	for _, m := range extraSubstringErrMatchers {
		if strings.Contains(m.substring, `\`) {
			t.Errorf("substring pattern contains a literal backslash and can never match: %q", m.substring)
		}
	}
	for _, m := range extraMultiSubstringErrMatchers {
		for _, s := range m.substrings {
			if strings.Contains(s, `\`) {
				t.Errorf("multi-substring pattern contains a literal backslash and can never match: %q", s)
			}
		}
	}
	for _, m := range extraRegexErrMatchers {
		if strings.Contains(m.pattern.String(), `\"`) {
			t.Errorf("regex pattern has redundant backslash before a quote: %q", m.pattern)
		}
	}
}

// TestEverySubstringPatternIsReachable feeds each pattern its own text and
// asserts the classifier returns that pattern's own category. A failure means
// the pattern is either unmatchable or shadowed by an earlier entry, and the
// label it was meant to produce will never appear in telemetry.
//
// Limitation: init() lowercases the substring tables in place, so the text fed
// in here is lowercase. Regexes are matched against the original-case message
// and nearly all of them contain capitals, so the regex table does not fire
// during this test. Shadowing of a substring pattern by an earlier regex is
// therefore NOT covered.
func TestEverySubstringPatternIsReachable(t *testing.T) {
	for _, m := range substringErrMatchers {
		t.Run(m.category, func(t *testing.T) {
			if got := getErrorType(errors.New(m.substring)); got != m.category {
				t.Errorf("unreachable base pattern %q\n  want category %s\n  got  category %s",
					m.substring, m.category, got)
			}
		})
	}
	for _, m := range extraSubstringErrMatchers {
		t.Run(m.category, func(t *testing.T) {
			if got := getErrorType(errors.New(m.substring)); got != m.category {
				t.Errorf("unreachable pattern %q\n  want category %s\n  got  category %s",
					m.substring, m.category, got)
			}
		})
	}
}

// TestEveryMultiSubstringPatternIsReachable does the same for the AND-matcher
// table, joining the required substrings into a single synthetic message.
func TestEveryMultiSubstringPatternIsReachable(t *testing.T) {
	for _, m := range extraMultiSubstringErrMatchers {
		t.Run(m.category, func(t *testing.T) {
			if got := getErrorType(errors.New(strings.Join(m.substrings, " "))); got != m.category {
				t.Errorf("unreachable multi-pattern %v\n  want category %s\n  got  category %s",
					m.substrings, m.category, got)
			}
		})
	}
}

func TestUpdatedRegexAndLocalExecOrdering(t *testing.T) {
	tests := []struct {
		name string
		msg  string
		want string
	}{
		{
			name: "unnamed GKE NodePool error",
			msg:  "Error: NodePool was created in the error state",
			want: ErrTypeGkeNodepoolError,
		},
		{
			name: "named GKE NodePool error",
			msg:  "Error: NodePool default-pool was created in the error state",
			want: ErrTypeGkeNodepoolError,
		},
		{
			name: "serial port output in progress inside local-exec provisioner",
			msg:  "Error: local-exec provisioner error\nCould not fetch serial port output: Cannot retrieve serial port output",
			want: ErrTypeSerialPortOutputInProgress,
		},
		{
			name: "kueue webhook unavailable inside local-exec provisioner",
			msg:  "Error: local-exec provisioner error\nInternal error occurred: no endpoints available for service \"kueue-webhook-service\"",
			want: ErrTypeKueueWebhookServiceUnavailable,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := getErrorType(errors.New(tc.msg)); got != tc.want {
				t.Errorf("getErrorType(%q) = %s, want %s", tc.msg, got, tc.want)
			}
		})
	}
}

func TestClusterDirectorErrorCategories(t *testing.T) {
	tests := []struct {
		name string
		msg  string
		want string
	}{
		{
			name: "API disabled with AccessHint",
			msg:  "could not export \"demo\" to Cluster Director: POST https://hypercomputecluster.googleapis.com/v1beta/...: 403 PERMISSION_DENIED: SERVICE_DISABLED\n\nThe Cluster Director API is not enabled in project \"p\".",
			want: ErrTypeClusterDirectorApiDisabled,
		},
		{
			name: "API disabled raw SERVICE_DISABLED",
			msg:  "POST https://hypercomputecluster.googleapis.com/v1beta/projects/p/locations/us-central1/clusters: 403: SERVICE_DISABLED",
			want: ErrTypeClusterDirectorApiDisabled,
		},
		{
			name: "PERMISSION_DENIED on export",
			msg:  "could not export \"demo\" to Cluster Director: POST https://hypercomputecluster.googleapis.com/v1beta/...: 403 PERMISSION_DENIED: denied",
			want: ErrTypeClusterDirectorPermissionDenied,
		},
		{
			name: "USER_PROJECT_DENIED on inspect",
			msg:  "could not inspect existing Cluster Director cluster \"demo\": 403: USER_PROJECT_DENIED\n\nYour account lacks `serviceusage.services.use` on quota project \"p\".",
			want: ErrTypeClusterDirectorPermissionDenied,
		},
		{
			name: "non-JSON 403 with Permission denied AccessHint",
			msg:  "could not export \"demo\" to Cluster Director: 403: forbidden\n\nPermission denied in project \"p\". Check that your account can create and manage Cluster Director clusters.",
			want: ErrTypeClusterDirectorPermissionDenied,
		},
		{
			name: "UNAUTHENTICATED on update",
			msg:  "could not update the Cluster Director export for \"demo\": 401 UNAUTHENTICATED: token expired",
			want: ErrTypeClusterDirectorAuthFailed,
		},
		{
			name: "missing ADC initializing client",
			msg:  "could not initialize Cluster Director client: could not find Application Default Credentials, run `gcloud auth application-default login`",
			want: ErrTypeClusterDirectorAuthFailed,
		},
		{
			name: "ownership conflict",
			msg:  "cluster \"demo\" in Cluster Director belongs to deployment \"other\", not \"demo\"; refusing to modify or delete it",
			want: ErrTypeClusterDirectorConflict,
		},
		{
			name: "LRO timeout",
			msg:  "could not export \"demo\" to Cluster Director: export of \"demo\" did not complete: timed out waiting for operation op-1: context deadline exceeded",
			want: ErrTypeClusterDirectorTimeout,
		},
		{
			name: "HTTP client timeout",
			msg:  "could not export \"demo\" to Cluster Director: POST https://hypercomputecluster.googleapis.com/... failed: context deadline exceeded (Client.Timeout exceeded while awaiting headers)",
			want: ErrTypeClusterDirectorTimeout,
		},
		{
			name: "HTTP client timeout with Client.Timeout only",
			msg:  "could not export \"demo\" to Cluster Director: POST https://hypercomputecluster.googleapis.com/v1beta/... failed: net/http: request canceled (Client.Timeout exceeded while awaiting headers)",
			want: ErrTypeClusterDirectorTimeout,
		},
		{
			name: "dial i/o timeout",
			msg:  "could not export \"demo\" to Cluster Director: Post \"https://hypercomputecluster.googleapis.com/v1beta/...\": dial tcp 192.0.2.10:443: i/o timeout",
			want: ErrTypeClusterDirectorTimeout,
		},
		{
			name: "TLS handshake timeout",
			msg:  "could not export \"demo\" to Cluster Director: Post \"https://hypercomputecluster.googleapis.com/v1beta/...\": net/http: TLS handshake timeout",
			want: ErrTypeClusterDirectorTimeout,
		},
		{
			name: "LRO canceled",
			msg:  "could not export \"demo\" to Cluster Director: export of \"demo\" did not complete: canceled waiting for operation op-1: context canceled",
			want: ErrTypeClusterDirectorCanceled,
		},
		{
			name: "HTTP request canceled",
			msg:  "could not export \"demo\" to Cluster Director: POST https://hypercomputecluster.googleapis.com/v1beta/... failed: context canceled",
			want: ErrTypeClusterDirectorCanceled,
		},
		{
			name: "generic API validation failure",
			msg:  "could not export \"demo\" to Cluster Director: POST https://hypercomputecluster.googleapis.com/v1beta/...: 400 INVALID_ARGUMENT: bad network resource",
			want: ErrTypeClusterDirectorFailed,
		},
		{
			name: "CD connection refused is not shadowed by Kubernetes rule",
			msg:  "could not export \"demo\" to Cluster Director: POST https://hypercomputecluster.googleapis.com/v1beta/... failed: dial tcp 127.0.0.1:443: connect: connection refused",
			want: ErrTypeClusterDirectorFailed,
		},
		{
			name: "CD 502 Bad Gateway is not shadowed by generic HTTP rule",
			msg:  "could not export \"demo\" to Cluster Director: POST https://hypercomputecluster.googleapis.com/v1beta/...: received unexpected HTTP status: 502 Bad Gateway",
			want: ErrTypeClusterDirectorFailed,
		},
		{
			name: "CD HTTP2 internal error is not shadowed by generic rule",
			msg:  "could not export \"demo\" to Cluster Director: POST https://hypercomputecluster.googleapis.com/v1beta/... failed: stream error: INTERNAL_ERROR; received from peer",
			want: ErrTypeClusterDirectorFailed,
		},
		{
			name: "malformed export marker",
			msg:  "could not read Cluster Director marker /tmp/demo/.ghpc/artifacts/cluster-director-export.json: invalid character 'n'",
			want: ErrTypeClusterDirectorFailed,
		},
		{
			name: "local marker EACCES is not misclassified as IAM permission denied",
			msg:  "could not read Cluster Director marker /tmp/demo/.ghpc/artifacts/cluster-director-export.json: open /tmp/demo/.ghpc/artifacts/cluster-director-export.json: permission denied",
			want: ErrTypeClusterDirectorFailed,
		},
		{
			name: "non-CD permission denied stays generic",
			msg:  "permission denied error",
			want: ErrTypePermissionDenied,
		},
		{
			name: "flag conflict does not misclassify as CD failure",
			msg:  "cannot combine --export-to-cluster-director with --only or --skip",
			want: ErrTypeUnknown,
		},
		{
			name: "unrelated error mentioning bare Cluster Director does not misclassify",
			msg:  "invalid CLI flag documentation for Cluster Director",
			want: ErrTypeUnknown,
		},
		{
			name: "unrelated artifact error mentioning marker filename does not misclassify",
			msg:  "failed to copy artifact cluster-director-export.json during backup",
			want: ErrTypeUnknown,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := getErrorType(errors.New(tc.msg)); got != tc.want {
				t.Errorf("getErrorType(%q) = %s, want %s", tc.msg, got, tc.want)
			}
		})
	}
}

type fakeTimeoutNetErr struct{ msg string }

func (e fakeTimeoutNetErr) Error() string   { return e.msg }
func (e fakeTimeoutNetErr) Timeout() bool   { return true }
func (e fakeTimeoutNetErr) Temporary() bool { return true }

func TestClusterDirectorWrappedErrorCategories(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "wrapped context.DeadlineExceeded stays CD timeout",
			err:  fmt.Errorf("could not export %q to Cluster Director: %w", "demo", context.DeadlineExceeded),
			want: ErrTypeClusterDirectorTimeout,
		},
		{
			name: "wrapped context.Canceled stays CD canceled",
			err:  fmt.Errorf("could not export %q to Cluster Director: %w", "demo", context.Canceled),
			want: ErrTypeClusterDirectorCanceled,
		},
		{
			name: "wrapped os.ErrPermission on local marker stays CD failed",
			err:  fmt.Errorf("could not read Cluster Director marker /tmp/demo/cluster-director-export.json: %w", os.ErrPermission),
			want: ErrTypeClusterDirectorFailed,
		},
		{
			name: "wrapped net.OpError connection refused stays CD failed",
			err: fmt.Errorf("could not export %q to Cluster Director: POST https://hypercomputecluster.googleapis.com/v1beta/...: %w",
				"demo", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}),
			want: ErrTypeClusterDirectorFailed,
		},
		{
			name: "wrapped net.Error timeout stays CD timeout",
			err: fmt.Errorf("could not export %q to Cluster Director: POST https://hypercomputecluster.googleapis.com/v1beta/...: %w",
				"demo", fakeTimeoutNetErr{msg: "i/o timeout"}),
			want: ErrTypeClusterDirectorTimeout,
		},
		{
			name: "non-CD wrapped context.DeadlineExceeded stays generic timeout",
			err:  fmt.Errorf("terraform apply failed: %w", context.DeadlineExceeded),
			want: ErrTypeTimeout,
		},
		{
			name: "non-CD wrapped os.ErrPermission stays generic permission denied",
			err:  fmt.Errorf("cannot read blueprint: %w", os.ErrPermission),
			want: ErrTypePermissionDenied,
		},
		{
			name: "non-CD wrapped net.OpError stays generic network error",
			err:  fmt.Errorf("download failed: %w", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}),
			want: ErrTypeNetwork,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := getErrorType(tc.err); got != tc.want {
				t.Errorf("getErrorType(%v) = %s, want %s", tc.err, got, tc.want)
			}
		})
	}
}
