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
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// This file holds the fixtures and helpers shared by the tests of the
// package.

// canonicalLogDir is the journey_log_dir of canonicalRequest.
const canonicalLogDir = "/var/log/gpu-health-recovery/journey_logs/550e8400-e29b-41d4-a716-446655440000"

// canonicalRequest is a canonical report-faulty-host request envelope.
const canonicalRequest = `{
  "schema_version": "v1",
  "request": {
    "context": {
      "action": "report-faulty-host",
      "node": { "instance_name": "a4x-node-01", "zone": "us-central1-a" },
      "targets": [ { "kind": "NODE" } ]
    },
    "journey": {
      "journey_id": "550e8400-e29b-41d4-a716-446655440000",
      "attempt": 2,
      "failures": [
        {
          "check_id": "gpu_xid_79",
          "entity": { "node": {} },
          "values": { "xid_counts": { "79": 1 } },
          "messages": ["Xid 79: GPU has fallen off the bus"]
        },
        {
          "check_id": "gpu_sensor_throttle",
          "entity": { "gpu": { "uuid": "GPU-3333" } },
          "messages": ["Thermal slowdown active"]
        }
      ],
      "diagnosis": [
        {
          "entity": { "node": {} },
          "verdicts": [
            { "id": "gpu_xid_79", "category": "UNRECOVERABLE_GPU_ERROR" }
          ]
        },
        {
          "entity": { "gpu": { "uuid": "GPU-3333" } },
          "verdicts": [
            { "id": "gpu_sensor_throttle", "category": "PERFORMANCE" }
          ]
        }
      ],
      "actions_taken": [
        { "attempt": 1, "action": "reboot-os", "timestamp": "2026-10-22T01:15:12Z", "boot_id": "8f3b1a2c-1111-4000-8000-000000000001" }
      ],
      "journey_log_dir": "/var/log/gpu-health-recovery/journey_logs/550e8400-e29b-41d4-a716-446655440000"
    },
    "parameters": {}
  }
}`

// canonicalCommand returns the expected gcloud command for canonicalRequest,
// with logPath as the description's log_path.
func canonicalCommand(logPath string) string {
	return `gcloud compute instances report-host-as-faulty a4x-node-01 --zone=us-central1-a --disruption-schedule=IMMEDIATE ` +
		`--fault-reasons='^|^behavior=UNRECOVERABLE_GPU_ERROR|description={"version":"1.1","plugin_version":"0.1.0",` +
		`"health_checks":[{"name":"gpu_xid_79","target":{"node":{}},"error_message":"Xid 79: GPU has fallen off the bus"},` +
		`{"name":"gpu_sensor_throttle","target":{"gpu":{"uuid":"GPU-3333"}},"error_message":"Thermal slowdown active"}],` +
		`"recovery_actions_taken":[{"action":"reboot-os","timestamp":"2026-10-22T01:15:12Z"}],` +
		`"log_path":"` + logPath + `"}' --fault-reasons=behavior=PERFORMANCE`
}

// object is a decoded JSON object.
type object = map[string]any

// canonicalEnvelope returns canonicalRequest decoded, for a test to edit.
func canonicalEnvelope(t *testing.T) object {
	t.Helper()
	var envelope object
	if err := json.Unmarshal([]byte(canonicalRequest), &envelope); err != nil {
		t.Fatalf("decoding canonicalRequest failed: %v", err)
	}
	return envelope
}

// The accessors below return parts of an envelope shaped like
// canonicalRequest.

func requestOf(envelope object) object { return envelope["request"].(object) }
func contextOf(envelope object) object { return requestOf(envelope)["context"].(object) }
func nodeOf(envelope object) object    { return contextOf(envelope)["node"].(object) }
func journeyOf(envelope object) object { return requestOf(envelope)["journey"].(object) }
func failureOf(envelope object, i int) object {
	return journeyOf(envelope)["failures"].([]any)[i].(object)
}
func actionOf(envelope object, i int) object {
	return journeyOf(envelope)["actions_taken"].([]any)[i].(object)
}

// encode returns v as JSON.
func encode(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal(%v) failed: %v", v, err)
	}
	return string(data)
}

// edited returns canonicalRequest with edit applied to it.
func edited(t *testing.T, edit func(envelope object)) string {
	t.Helper()
	envelope := canonicalEnvelope(t)
	edit(envelope)
	return encode(t, envelope)
}

// requestError decodes and validates the request envelope input and returns
// the first error.
func requestError(input string) error {
	req, err := decodeRequest([]byte(input))
	if err != nil {
		return err
	}
	return validateRequest(req)
}

// mustDecode returns the valid request envelope input, decoded.
func mustDecode(t *testing.T, input string) *request {
	t.Helper()
	req, err := decodeRequest([]byte(input))
	if err != nil {
		t.Fatalf("decodeRequest(%s) failed: %v", input, err)
	}
	if err := validateRequest(req); err != nil {
		t.Fatalf("validateRequest(%s) failed: %v", input, err)
	}
	return req
}

// warnings records the warnings of the code under test.
type warnings struct {
	lines []string
}

// warnf records one warning.
func (w *warnings) warnf(format string, args ...any) {
	w.lines = append(w.lines, fmt.Sprintf(format, args...))
}

// nodeEntity returns the entity of the node as the decoder produces it.
func nodeEntity() entity {
	return entity{raw: []byte(`{"node":{}}`), hasNode: true}
}

// nodeFailure returns a failing check on the node with one message.
func nodeFailure(checkID, message string) failedCheck {
	return failedCheck{CheckID: checkID, Entity: nodeEntity(), Messages: []string{message}}
}

// runResult is the outcome of one Run call.
type runResult struct {
	code   int
	stdout string
	stderr string
}

// runPlugin runs the plugin on stdin with args.
func runPlugin(stdin string, args ...string) runResult {
	var stdout, stderr bytes.Buffer
	code := Run(args, Env{Stdin: strings.NewReader(stdin), Stdout: &stdout, Stderr: &stderr})
	return runResult{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

// decodeEnvelope decodes the single envelope the plugin wrote to stdout, which
// must be one line.
func decodeEnvelope(t *testing.T, stdout string) responseEnvelope {
	t.Helper()
	if !strings.HasSuffix(stdout, "\n") || strings.Count(stdout, "\n") != 1 {
		t.Fatalf("stdout = %q, want exactly one line", stdout)
	}
	dec := json.NewDecoder(strings.NewReader(stdout))
	dec.DisallowUnknownFields()
	var envelope responseEnvelope
	if err := dec.Decode(&envelope); err != nil {
		t.Fatalf("decoding stdout %q failed: %v", stdout, err)
	}
	return envelope
}
