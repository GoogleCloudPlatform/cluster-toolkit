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
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ignoredCheck is not a passive check and is currently ignored. The check
// config disables it in health-validation. Should a result or a skip of it
// appear all the same, it is dropped from check_results and skipped_checks,
// never emitted, and never retried.
const ignoredCheck = "gpu_compute_apps"

const (
	// skippedPrefix starts the error of every skipped check.
	skippedPrefix = "skipped by health-validation"
	// defaultCollectionError is the error of a collection failure whose
	// messages give no reason.
	defaultCollectionError = "measurement unavailable"
)

// collectionFailure is a check whose observed_values could not be turned
// into its values. The plugin retries health-validation while any are left
// and logs Reason to stderr on each retried attempt.
type collectionFailure struct {
	CheckID string
	Reason  string
}

// buildMeasurements turns a NodeVerdict into measurements: one per
// check_results[] entry, then one per skipped_checks[] entry, in order, with
// gpu_compute_apps dropped. It also returns the collection failures; their
// measurements already carry the final error. warn receives warnings for
// stderr.
//
// Only check_id, skipped, observed_values, messages and, for attribution,
// affected_entities are read; vendor evaluation fields are ignored.
func buildMeasurements(v *nodeVerdict, warn func(string)) ([]Measurement, []collectionFailure) {
	ms := []Measurement{}
	var failures []collectionFailure
	for _, r := range v.CheckResults {
		if r.CheckID == ignoredCheck {
			continue
		}
		observed, obsErr := observedValues(r.ObservedValues)
		m := Measurement{
			CheckID:  r.CheckID,
			Entity:   entityFor(r.CheckID, observed, r.AffectedEntities, warn),
			Values:   MeasurementValues{},
			Messages: nonNil(r.Messages),
		}
		if r.Skipped {
			m.Error = ptr(skippedResultError(r.Messages))
			ms = append(ms, m)
			continue
		}
		values, err := shapeValues(r.CheckID, observed)
		if err != nil {
			if obsErr != nil && errors.Is(err, errEmptyObservedValues) {
				err = obsErr
			}
			m.Error = ptr(collectionFailureError(r.Messages, err))
			failures = append(failures, collectionFailure{CheckID: r.CheckID, Reason: err.Error()})
		} else {
			m.Values = values
		}
		ms = append(ms, m)
	}
	for _, s := range v.SkippedChecks {
		if s.CheckID == ignoredCheck {
			continue
		}
		ms = append(ms, Measurement{
			CheckID:  s.CheckID,
			Entity:   nodeEntity(),
			Error:    ptr(skippedCheckError(s)),
			Values:   MeasurementValues{},
			Messages: []string{},
		})
	}
	return ms, failures
}

// observedValues decodes observed_values. It returns (nil, nil) when the field
// is omitted or null, and an error when it is present but not a JSON object;
// evaluated checks then fail collection with that reason.
func observedValues(raw json.RawMessage) (map[string]json.RawMessage, error) {
	if len(raw) == 0 || isNull(raw) {
		return nil, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("observed_values is not an object: %s", quoteRaw(raw))
	}
	return m, nil
}

// gpuUUIDPrefix starts every GPU UUID that health-validation reports.
const gpuUUIDPrefix = "GPU-"

// entityFor attributes a measurement to the GPU named by
// observed_values.gpu_id when it is a non-empty string.
//
// When gpu_id is absent or empty, which includes a result without
// observed_values (health-validation's shape for a check it could not
// collect), the measurement goes to the GPU named by affected_entities, if
// that names exactly one GPU (see affectedGPU), and otherwise to the node.
//
// A gpu_id that is present but not a string is warned about and goes to the
// node; affected_entities is not consulted. events[].pci_address is not used.
func entityFor(checkID string, observed map[string]json.RawMessage, affected json.RawMessage, warn func(string)) Entity {
	raw, ok := observed["gpu_id"]
	if !ok {
		return affectedEntity(affected)
	}
	var id string
	if isJSONString(raw) && json.Unmarshal(raw, &id) == nil {
		if id == "" {
			return affectedEntity(affected)
		}
		return Entity{GPU: &EntityGPU{UUID: id}}
	}
	if warn == nil {
		return nodeEntity()
	}
	warn(fmt.Sprintf("check %s: observed_values.gpu_id is %s, not a string; attributing the measurement to the node", quoteString(checkID), quoteRaw(raw)))
	return nodeEntity()
}

// affectedEntity returns the GPU that affected_entities names, or the node
// when it does not name exactly one GPU.
func affectedEntity(affected json.RawMessage) Entity {
	if uuid, ok := affectedGPU(affected); ok {
		return Entity{GPU: &EntityGPU{UUID: uuid}}
	}
	return nodeEntity()
}

// affectedGPU returns the GPU UUID in affected_entities when it is an array
// of exactly one string that starts with gpuUUIDPrefix and has something
// after it. Anything else is not a single GPU and reports false: an omitted,
// null or malformed value, several entries, an entry that is not a string,
// or an identifier of another kind, such as the PCI address of a GPU that
// has no UUID or an InfiniBand port.
func affectedGPU(affected json.RawMessage) (string, bool) {
	var entries []json.RawMessage
	if json.Unmarshal(affected, &entries) != nil || len(entries) != 1 {
		return "", false
	}
	id, err := jsonString(entries[0])
	if err != nil || !strings.HasPrefix(id, gpuUUIDPrefix) || len(id) == len(gpuUUIDPrefix) {
		return "", false
	}
	return id, true
}

// nodeEntity returns {"node": {}}.
func nodeEntity() Entity {
	return Entity{Node: EntityNode{}}
}

// collectionFailureError returns Measurement.error for a collection failure.
// When observed_values was omitted, null, or empty (the upstream
// ErroredVerdict shape), the error comes from health-validation's first
// messages entry or "measurement unavailable". When the plugin itself
// detected the problem (non-object observed_values, or a missing, null,
// malformed, or negative signal), the error carries the plugin's own bounded
// reason so an empty or unrelated rule message does not hide why collection
// failed.
func collectionFailureError(messages []string, err error) string {
	if errors.Is(err, errEmptyObservedValues) {
		if len(messages) > 0 && messages[0] != "" {
			return messages[0]
		}
		return defaultCollectionError
	}
	return defaultCollectionError + ": " + err.Error()
}

// skippedResultError is the error of a check_results[] entry with skipped:
// true.
func skippedResultError(messages []string) string {
	if len(messages) > 0 && messages[0] != "" {
		return skippedPrefix + ": " + messages[0]
	}
	return skippedPrefix
}

// skippedCheckError is the error of a skipped_checks[] entry. An empty
// skip_reason keeps a non-empty skip_detail, like the check_results[] form.
func skippedCheckError(s skippedCheck) string {
	switch {
	case s.SkipReason == "" && s.SkipDetail == "":
		return skippedPrefix
	case s.SkipReason == "":
		return skippedPrefix + ": " + s.SkipDetail
	case s.SkipDetail == "":
		return skippedPrefix + ": " + s.SkipReason
	default:
		return fmt.Sprintf("%s: %s (%s)", skippedPrefix, s.SkipReason, s.SkipDetail)
	}
}

// nonNil returns s, or an empty slice when s is nil, so it encodes as [].
func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func ptr[T any](v T) *T {
	return &v
}
