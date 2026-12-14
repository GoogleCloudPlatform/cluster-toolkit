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

package gcereportfaulty

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// This file builds the two parts of the report-host-as-faulty payload: the
// fault behaviors and the description, a compact JSON document that follows
// version 1.1 of the standardized report-host-as-faulty input schema.
//
// The description is written by hand rather than with encoding/json, because
// its bytes are part of the command: it must stay inside one single-quoted
// shell word and one gcloud dictionary entry split on "|", and it must be
// printable ASCII. See appendString.

// descriptionVersion is the version of the report-host-as-faulty input schema
// the description follows.
const descriptionVersion = "1.1"

// pluginVersion is the semantic version of the plugin, reported as the
// description's plugin_version.
var pluginVersion = "0.1.0"

// Size limits of the description.
const (
	// maxErrorMessageBytes caps one health check's error_message, measured in
	// UTF-8 bytes before escaping.
	maxErrorMessageBytes = 1024
	// maxDescriptionBytes caps the description, measured on the escaped JSON
	// as it appears in the command.
	maxDescriptionBytes = 32768
)

// truncationSuffix ends an error_message that was cut to
// maxErrorMessageBytes.
const truncationSuffix = "... [truncated]"

// messageSeparator joins the messages of one failing check.
const messageSeparator = "; "

// Fault behaviors, the values of the --fault-reasons behavior key.
const behaviorUnspecified = "BEHAVIOR_UNSPECIFIED"

// supportedBehaviors are the verdict categories used as a behavior as is.
var supportedBehaviors = map[string]bool{
	"PERFORMANCE":             true,
	"SILENT_DATA_CORRUPTION":  true,
	"UNRECOVERABLE_GPU_ERROR": true,
	behaviorUnspecified:       true,
}

// faultBehaviors returns the distinct behaviors of the diagnosis in request
// order; it never returns an empty slice. A supported category is a behavior
// as is, any other non-empty category becomes behaviorUnspecified with a
// warning, and an empty category is ignored. When no verdict has a category,
// the result is a single behaviorUnspecified, with a warning.
func faultBehaviors(diagnosis []diagnosedEntity, warnf func(format string, args ...any)) []string {
	var behaviors []string
	seen := map[string]bool{}
	for _, d := range diagnosis {
		for _, v := range d.Verdicts {
			behavior := v.Category
			if behavior == "" {
				continue
			}
			if !supportedBehaviors[behavior] {
				warnf("verdict %s has the unsupported category %q: reporting %s", rawOrNone(v.ID), v.Category, behaviorUnspecified)
				behavior = behaviorUnspecified
			}
			if !seen[behavior] {
				seen[behavior] = true
				behaviors = append(behaviors, behavior)
			}
		}
	}
	if len(behaviors) == 0 {
		warnf("journey.diagnosis has no verdict with a category: reporting %s", behaviorUnspecified)
		behaviors = []string{behaviorUnspecified}
	}
	return behaviors
}

// buildDescription returns the description payload for the valid journey j.
// logPath is the path of the journey log tarball, or "" when there is none.
//
// The result is at most maxDescriptionBytes long. When all health checks do
// not fit, the longest prefix of them that fits is kept and the rest is
// replaced by one marker entry that counts them, with a warning. It is an
// error when the description does not fit even with the marker alone.
func buildDescription(j *journey, logPath string, warnf func(format string, args ...any)) (string, error) {
	head := []byte(`{"version":`)
	head = appendString(head, descriptionVersion)
	head = append(head, `,"plugin_version":`...)
	head = appendString(head, pluginVersion)
	head = append(head, `,"health_checks":[`...)

	tail := descriptionTail(j.ActionsTaken, logPath)

	checks := make([][]byte, len(j.Failures))
	// prefixLen[k] is the length of the first k checks, each followed by a
	// comma.
	prefixLen := make([]int, len(j.Failures)+1)
	for i, f := range j.Failures {
		checks[i] = healthCheck(i, f, warnf)
		prefixLen[i+1] = prefixLen[i] + len(checks[i]) + 1
	}
	fixedLen := len(head) + len(tail)
	n := len(checks)

	// All n checks, without the comma after the last one.
	if fixedLen+prefixLen[n]-1 <= maxDescriptionBytes {
		return assembleDescription(head, tail, checks, n, nil), nil
	}
	for kept := n - 1; kept >= 0; kept-- {
		marker := truncationMarker(n - kept)
		size := fixedLen + prefixLen[kept] + len(marker)
		if size <= maxDescriptionBytes {
			warnf("description exceeds %d bytes: health_checks truncated, %d of %d omitted", maxDescriptionBytes, n-kept, n)
			return assembleDescription(head, tail, checks, kept, marker), nil
		}
		if kept == 0 {
			return "", fmt.Errorf("description too large: %d bytes without health checks, want at most %d", size, maxDescriptionBytes)
		}
	}
	// Not reached: validation guarantees n > 0, so the loop returns.
	return "", fmt.Errorf("description too large: no health checks, want at most %d", maxDescriptionBytes)
}

// descriptionTail returns the JSON bytes after the health_checks elements:
// closing bracket, optional recovery_actions_taken and log_path, and closing
// brace.
func descriptionTail(actions []actionTaken, logPath string) []byte {
	tail := []byte(`]`)
	if len(actions) > 0 {
		tail = append(tail, `,"recovery_actions_taken":[`...)
		for i, a := range actions {
			if i > 0 {
				tail = append(tail, ',')
			}
			tail = append(tail, `{"action":`...)
			tail = appendString(tail, a.Action)
			tail = append(tail, `,"timestamp":`...)
			tail = appendString(tail, a.Timestamp)
			tail = append(tail, '}')
		}
		tail = append(tail, ']')
	}
	if logPath != "" {
		tail = append(tail, `,"log_path":`...)
		tail = appendString(tail, logPath)
	}
	return append(tail, '}')
}

// assembleDescription concatenates head, the first kept entries of checks,
// an optional marker, and tail.
func assembleDescription(head, tail []byte, checks [][]byte, kept int, marker []byte) string {
	var b strings.Builder
	b.Write(head)
	for i := 0; i < kept; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(checks[i])
	}
	if marker != nil {
		if kept > 0 {
			b.WriteByte(',')
		}
		b.Write(marker)
	}
	b.Write(tail)
	return b.String()
}

// healthCheck returns the health_checks entry of the failing check f, which
// is journey.failures[index].
func healthCheck(index int, f failedCheck, warnf func(format string, args ...any)) []byte {
	message, truncated := errorMessage(f.Messages)
	if truncated {
		warnf("journey.failures[%d] (%q): error_message truncated to %d bytes", index, f.CheckID, maxErrorMessageBytes)
	}
	b := []byte(`{"name":`)
	b = appendString(b, f.CheckID)
	b = append(b, `,"target":`...)
	b = appendEscapedJSON(b, f.Entity.raw)
	b = append(b, `,"error_message":`...)
	b = appendString(b, message)
	return append(b, '}')
}

// truncationMarker returns the health_checks entry that stands for omitted
// trailing checks. It is the only entry without a target.
func truncationMarker(omitted int) []byte {
	b := []byte(`{"name":"truncated","error_message":`)
	b = appendString(b, strconv.Itoa(omitted)+" additional health checks omitted; see journey log")
	return append(b, '}')
}

// errorMessage joins messages with messageSeparator and reports whether the
// result was truncated. A result longer than maxErrorMessageBytes is cut at a
// rune boundary so that it fits with truncationSuffix appended.
func errorMessage(messages []string) (message string, truncated bool) {
	message = strings.Join(messages, messageSeparator)
	if len(message) <= maxErrorMessageBytes {
		return message, false
	}
	cut := maxErrorMessageBytes - len(truncationSuffix)
	for cut > 0 && !utf8.RuneStart(message[cut]) {
		cut--
	}
	return message[:cut] + truncationSuffix, true
}

// needsEscape reports whether the ASCII byte c is written as \u00XX inside a
// JSON string: every byte outside the printable range U+0020 to U+007E, and
// the two printable characters that have a meaning in the command. '|'
// separates the entries of the --fault-reasons value, and a single quote
// closes the shell word. Neither occurs in JSON outside a string, so with both escaped
// neither occurs in the description at all.
func needsEscape(c byte) bool {
	return c < 0x20 || c > 0x7e || c == '|' || c == '\''
}

// appendString appends s to dst as a JSON string made of printable ASCII
// only. '"' and '\' get their two-character escapes; every character for
// which needsEscape holds and every non-ASCII character is written as \uXXXX,
// a surrogate pair above U+FFFF. Invalid UTF-8 is written as U+FFFD.
func appendString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			dst = append(dst, '\\', byte(r))
		case r >= utf8.RuneSelf || needsEscape(byte(r)):
			dst = appendUnicodeEscape(dst, r)
		default:
			dst = append(dst, byte(r))
		}
	}
	return append(dst, '"')
}

// appendEscapedJSON appends the compact JSON value raw to dst, changing only
// the inside of its strings, where it applies the escapes of appendString to
// the characters that are not already part of an escape sequence. Escape
// sequences, and everything outside strings, stay as received.
func appendEscapedJSON(dst, raw []byte) []byte {
	inString := false
	for i := 0; i < len(raw); {
		c := raw[i]
		switch {
		case !inString:
			inString = c == '"'
			dst = append(dst, c)
			i++
		case c == '"':
			inString = false
			dst = append(dst, c)
			i++
		case c == '\\' && i+1 < len(raw):
			// An escape sequence: the character after the backslash is one
			// of "\/bfnrtu, and the hex digits after a u are plain ASCII.
			dst = append(dst, c, raw[i+1])
			i += 2
		case c < utf8.RuneSelf:
			if needsEscape(c) {
				dst = appendUnicodeEscape(dst, rune(c))
			} else {
				dst = append(dst, c)
			}
			i++
		default:
			r, size := utf8.DecodeRune(raw[i:])
			dst = appendUnicodeEscape(dst, r)
			i += size
		}
	}
	return dst
}

// appendUnicodeEscape appends r to dst as \uXXXX with lower-case hex digits,
// as a surrogate pair when r is above U+FFFF.
func appendUnicodeEscape(dst []byte, r rune) []byte {
	if r > 0xffff {
		r -= 0x10000
		dst = appendHex4(dst, 0xd800+(r>>10))
		return appendHex4(dst, 0xdc00+(r&0x3ff))
	}
	return appendHex4(dst, r)
}

// appendHex4 appends \u and the four lower-case hex digits of r.
func appendHex4(dst []byte, r rune) []byte {
	const hex = "0123456789abcdef"
	return append(dst, '\\', 'u', hex[r>>12&0xf], hex[r>>8&0xf], hex[r>>4&0xf], hex[r&0xf])
}
