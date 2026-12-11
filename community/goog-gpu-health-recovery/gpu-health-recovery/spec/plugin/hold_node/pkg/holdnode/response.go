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

package holdnode

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"unicode/utf8"
)

// This file holds the envelope the plugin writes to stdout. The types are
// private copies of the wire contract, so the plugin depends on no engine
// package.

// maxReasonBytes is the largest pluginError.Reason, in bytes. It keeps every
// envelope within one pipe buffer, so that a signal cannot leave the single
// write of the envelope partial.
const maxReasonBytes = 4096

// responseEnvelope is the JSON object written to stdout. Exactly one of
// Response and Error is set.
type responseEnvelope struct {
	// SchemaVersion is schemaVersion.
	SchemaVersion string `json:"schema_version"`
	// Response is set when the plugin accepted the request; the exit code is
	// exitOK.
	Response *pluginResponse `json:"response,omitempty"`
	// Error is set when the plugin could not accept the request; the exit
	// code is exitError.
	Error *pluginError `json:"error,omitempty"`
}

// pluginResponse is the body of a successful envelope.
type pluginResponse struct {
	// Command is the command for the customer to run. The plugin never runs
	// it.
	Command string `json:"command"`
	// Message is optional text for the customer that accompanies Command.
	Message string `json:"message,omitempty"`
}

// pluginError is the body of a failed envelope.
type pluginError struct {
	// Reason describes the failure. It is valid UTF-8 of at most
	// maxReasonBytes bytes.
	Reason string `json:"reason"`
}

// capReason returns reason as valid UTF-8 of at most maxReasonBytes bytes.
// Each run of bytes that are not valid UTF-8 is replaced by one U+FFFD. A
// longer reason is then cut to its first maxReasonBytes bytes, and back to the
// start of the character the cut would split.
func capReason(reason string) string {
	// Replace first: the JSON encoder would replace the bytes anyway, and a
	// replacement is longer than the byte it replaces.
	reason = strings.ToValidUTF8(reason, "\uFFFD")
	if len(reason) <= maxReasonBytes {
		return reason
	}
	cut := maxReasonBytes
	for cut > 0 && !utf8.RuneStart(reason[cut]) {
		cut--
	}
	return reason[:cut]
}

// writeEnvelope writes e to w as one compact JSON document followed by a
// newline, without HTML escaping, with a single Write.
func writeEnvelope(w io.Writer, e responseEnvelope) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(e); err != nil {
		return err
	}
	_, err := w.Write(buf.Bytes())
	return err
}
