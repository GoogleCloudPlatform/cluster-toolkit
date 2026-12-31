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

package dsxhv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

const (
	// maxAttempts is the initial run plus up to 2 retries.
	maxAttempts = 3

	// retryBackoff is the fixed wait before each retry.
	retryBackoff = 5 * time.Second

	// maxLoggedCollectionFailures caps how many failing checks are expanded in
	// one retry stderr line so diagnostics stay bounded.
	maxLoggedCollectionFailures = 5
)

// runAttempts runs `health-validation run --config <checkConfigPath>` up to
// maxAttempts times with a fixed retryBackoff between attempts, returning
// either the response body or the error body of the response envelope, built
// strictly from the last attempt.
func runAttempts(
	ctx context.Context,
	runner commandRunner,
	sleep func(time.Duration),
	hvPath, checkConfigPath, pluginVersion, binaryVersion string,
	stderr io.Writer,
) (*Response, *Error) {
	warn := func(msg string) {
		_, _ = fmt.Fprintf(stderr, "dsx-hv-plugin: warning: %s\n", msg)
	}

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		res := runner.Run(ctx, hvPath, []string{"run", "--config", checkConfigPath}, stderr)

		if retryReason, exhaustedDetail, failed := checkExecutionFailure(res); failed {
			if attempt < maxAttempts {
				logRetry(stderr, attempt, res.ExitCode, retryReason)
				sleep(retryBackoff)
				continue
			}
			reason := fmt.Sprintf("health-validation produced no verdict after %d attempts: %s", maxAttempts, exhaustedDetail)
			return nil, makePluginError(reason, res.Stdout, false, "", binaryVersion)
		}

		v, err := parseVerdict(res.Stdout)
		if err != nil {
			var noVerdict *noVerdictError
			if errors.As(err, &noVerdict) {
				detail := oneLineBounded(noVerdict.Error())
				if attempt < maxAttempts {
					logRetry(stderr, attempt, res.ExitCode, detail)
					sleep(retryBackoff)
					continue
				}
				reason := fmt.Sprintf("health-validation produced no verdict after %d attempts: %s", maxAttempts, detail)
				return nil, makePluginError(reason, res.Stdout, false, "", binaryVersion)
			}
			// JSON-object verdict with an unsupported schema_version or
			// malformed fields: fail fast with no retry, embedding the
			// unmodified verdict and its catalog_version if present.
			catalogVersion := verdictCatalogVersion(res.Stdout)
			return nil, makePluginError(err.Error(), res.Stdout, true, catalogVersion, binaryVersion)
		}

		ms, failures := buildMeasurements(v, warn)
		if len(failures) > 0 && attempt < maxAttempts {
			logRetry(stderr, attempt, res.ExitCode, "collection failure in "+formatCollectionFailures(failures))
			sleep(retryBackoff)
			continue
		}

		raw, err := buildRawOutput(res.Stdout, true, v.catalogVersion(), binaryVersion)
		if err != nil {
			return nil, makePluginError(fmt.Sprintf("build raw_output: %s", quoteString(err.Error())), nil, false, "", binaryVersion)
		}
		return &Response{
			PluginVersion: pluginVersion,
			Measurements:  ms,
			RawOutput:     raw,
		}, nil
	}

	// Unreachable: the loop returns on attempt == maxAttempts.
	return nil, makePluginError("health-validation produced no verdict", nil, false, "", binaryVersion)
}

// checkExecutionFailure reports whether res produced no verdict because the
// subprocess failed to run, died by signal, or exited with a code other than
// 0 or 1.
func checkExecutionFailure(res commandResult) (retryReason, exhaustedDetail string, failed bool) {
	switch {
	case res.Err != nil:
		msg := fmt.Sprintf("execution failed: %s", quoteString(res.Err.Error()))
		return msg, msg, true
	case res.Signal != 0:
		msg := fmt.Sprintf("terminated by signal %d (%s)", res.Signal, res.Signal.String())
		return msg, msg, true
	case res.ExitCode != 0 && res.ExitCode != 1:
		return fmt.Sprintf("unexpected exit code %d", res.ExitCode), fmt.Sprintf("last exit code %d", res.ExitCode), true
	default:
		return "", "", false
	}
}

func logRetry(stderr io.Writer, attempt, exitCode int, reason string) {
	_, _ = fmt.Fprintf(stderr, "dsx-hv-plugin: attempt %d/%d failed (exit code %d): %s; retrying in %s\n", attempt, maxAttempts, exitCode, reason, retryBackoff)
}

func formatCollectionFailures(failures []collectionFailure) string {
	limit := len(failures)
	if limit > maxLoggedCollectionFailures {
		limit = maxLoggedCollectionFailures
	}
	parts := make([]string, 0, limit)
	for _, f := range failures[:limit] {
		parts = append(parts, fmt.Sprintf("%s (%s)", quoteString(f.CheckID), f.Reason))
	}
	s := strings.Join(parts, "; ")
	if len(failures) > limit {
		s += fmt.Sprintf(" (+%d more)", len(failures)-limit)
	}
	return s
}

// oneLineBounded ensures an internal error string cannot span multiple lines
// or flood stderr/reasons.
func oneLineBounded(s string) string {
	if !strings.ContainsAny(s, "\n\r") && len(s) <= maxQuotedRaw {
		return s
	}
	return quoteString(s)
}

// makePluginError returns the error body of a response envelope: reason plus
// the raw_output built from the last attempt's stdout (see buildRawOutput).
func makePluginError(reason string, stdout []byte, verdict bool, catalogVersion, binaryVersion string) *Error {
	raw, err := buildRawOutput(stdout, verdict, catalogVersion, binaryVersion)
	if err != nil {
		// Fall back to an empty wrapper so stdout always carries valid JSON.
		raw, _ = buildRawOutput(nil, false, "", binaryVersion)
	}
	return &Error{
		Reason:    reason,
		RawOutput: raw,
	}
}
