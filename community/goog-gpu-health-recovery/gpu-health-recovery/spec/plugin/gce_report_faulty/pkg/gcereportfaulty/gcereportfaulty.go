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

// Package gcereportfaulty implements gce-report-faulty-plugin, the
// report-host-as-faulty recovery plugin of gpu-health-recovery.
//
// The plugin formats the "gcloud compute instances report-host-as-faulty"
// command a customer runs to hand a faulty host to Google Cloud for repair. It
// never runs gcloud. One run does four things, in this order:
//
//  1. Decode and validate the request envelope (request.go). No file is
//     touched before the whole request is valid.
//  2. Package the journey log directory as a tarball (journeylog.go).
//  3. Build the report-host-as-faulty description payload (description.go)
//     and format the command (command.go).
//  4. Write the response envelope, with a message that names the tarball
//     when step 2 wrote one.
//
// The first step that fails ends the run with an error envelope. Nothing is
// retried.
package gcereportfaulty

import (
	"encoding/json"
	"fmt"
	"io"
)

// pluginName is the name of the executable, which the engine runs from its
// plugins directory.
const pluginName = "gce-report-faulty-plugin"

// schemaVersion is the schema_version of the recovery plugin envelopes.
const schemaVersion = "v1"

// Process exit codes.
const (
	// exitOK goes with a response envelope.
	exitOK = 0
	// exitError goes with an error envelope.
	exitError = 1
)

// Env is the process state one plugin run reads and writes. Besides it, the
// plugin reads the journey log directory named in the request and writes the
// tarball next to it. It reads no environment variables and does not depend
// on the working directory.
type Env struct {
	// Stdin holds exactly one request envelope.
	Stdin io.Reader
	// Stdout receives exactly one JSON envelope and nothing else.
	Stdout io.Writer
	// Stderr receives free-form logs, including every warning. The engine
	// never parses them.
	Stderr io.Writer
}

// responseEnvelope is the JSON object written to stdout. Exactly one of
// Response and Error is set.
type responseEnvelope struct {
	SchemaVersion string        `json:"schema_version"`
	Response      *responseBody `json:"response,omitempty"`
	Error         *errorBody    `json:"error,omitempty"`
}

// responseBody is the RecoveryPluginResponse.
type responseBody struct {
	// Command is the single-line gcloud command for the customer to run.
	Command string `json:"command"`
	// Message tells the customer where the diagnostic log archive (the journey
	// log tarball) is, to copy it to persistent storage and to share it with
	// Google Support. It is left out when there is no tarball.
	Message string `json:"message,omitempty"`
}

// journeyLogMessageFormat is the response message of a run that packaged the
// journey log. Its argument is the absolute path of the tarball.
const journeyLogMessageFormat = "The diagnostic log archive is saved on this node's local disk (path: %s). Copy it to persistent storage before the host is repaired or replaced, and share it with Google Support for Root Cause Analysis (RCA)."

// errorBody says why the plugin could not build the command.
type errorBody struct {
	Reason string `json:"reason"`
}

// logger writes the plugin's logs to stderr, one line per call.
type logger struct {
	w io.Writer
}

// logf writes one log line.
func (l *logger) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(l.w, pluginName+": "+format+"\n", args...)
}

// warnf writes one warning line.
func (l *logger) warnf(format string, args ...any) {
	l.logf("warning: "+format, args...)
}

// Run runs gce-report-faulty-plugin and returns the process exit code. args are
// the CLI arguments without the binary name; the plugin takes none, so any
// that are passed are ignored and noted on env.Stderr.
//
// Run writes exactly one envelope to env.Stdout: a response envelope with
// exitOK, or an error envelope with exitError. It installs no signal handlers.
func Run(args []string, env Env) int {
	log := &logger{w: env.Stderr}
	if len(args) > 0 {
		log.logf("ignoring command-line arguments %q: the plugin takes none", args)
	}

	response, err := formatReport(env.Stdin, log)
	if err != nil {
		log.logf("error: %v", err)
		envelope := responseEnvelope{SchemaVersion: schemaVersion, Error: &errorBody{Reason: err.Error()}}
		writeEnvelope(env.Stdout, log, envelope)
		return exitError
	}
	envelope := responseEnvelope{SchemaVersion: schemaVersion, Response: response}
	if !writeEnvelope(env.Stdout, log, envelope) {
		return exitError
	}
	return exitOK
}

// formatReport reads one request envelope from stdin and returns the response
// for it: the gcloud command and, when the journey log was packaged, the
// message that names the tarball. The error of a failed run is the reason of
// the error envelope.
func formatReport(stdin io.Reader, log *logger) (*responseBody, error) {
	data, err := io.ReadAll(stdin)
	if err != nil {
		return nil, fmt.Errorf("decoding request: %w", err)
	}
	req, err := decodeRequest(data)
	if err != nil {
		return nil, err
	}
	if err := validateRequest(req); err != nil {
		return nil, err
	}
	logIgnored(req, log)

	logPath := ""
	if dir := req.Journey.JourneyLogDir; dir == "" {
		log.warnf("journey.journey_log_dir is empty: the report carries no log_path")
	} else if logPath, err = packageJourneyLog(dir, log.warnf); err != nil {
		return nil, err
	}

	behaviors := faultBehaviors(req.Journey.Diagnosis, log.warnf)
	description, err := buildDescription(req.Journey, logPath, log.warnf)
	if err != nil {
		return nil, err
	}
	response := &responseBody{Command: formatCommand(req.Context.Node, behaviors, description)}
	if logPath != "" {
		response.Message = fmt.Sprintf(journeyLogMessageFormat, logPath)
	}
	return response, nil
}

// writeEnvelope writes envelope to stdout as one compact JSON document
// followed by a newline, without HTML escaping, and reports whether the write
// succeeded.
func writeEnvelope(stdout io.Writer, log *logger, envelope responseEnvelope) bool {
	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(envelope); err != nil {
		log.logf("writing envelope to stdout: %v", err)
		return false
	}
	return true
}
