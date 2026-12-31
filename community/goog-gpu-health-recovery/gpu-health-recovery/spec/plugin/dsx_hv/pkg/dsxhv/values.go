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
	"math/big"
	"strconv"
	"strings"
)

// Measurement.values holds only the values the spec's criteria evaluate: the
// check's emittedValues in testRegistry. The tables below are that list,
// built into the plugin because the request does not carry the spec. They
// must match testRegistry[dsx-hv-passive-check].checks[].emittedValues
// (verified by spec_consistency_test.go).

// directValues lists the checks whose values are copied unchanged from
// observed_values, by key.
var directValues = map[string][]string{
	"numa_node_count":              {"numa_node_count"},
	"gpu_average_power_draw":       {"average_power_draw_w"},
	"gpu_power_limit":              {"power_limit_w", "enforced_power_limit_w"},
	"gpu_performance_state":        {"gpu_pstate"},
	"gpu_sensor_throttle":          {"hw_slowdown", "hw_thermal_slowdown", "hw_power_brake_slowdown"},
	"gpu_count":                    {"gpu_count"},
	"nvlink_active":                {"inactive_count"},
	"nvlink_bandwidth_count_speed": {"link_count", "speed_mbytes_per_sec"},
	"nvlink_capabilities": {
		"all_links_support_p2p",
		"all_links_support_sysmem_access",
		"all_links_support_p2p_atomics",
		"all_links_support_sysmem_atomics",
		"all_links_support_sli",
		"all_links_support_link",
	},
	"nvlink_fabric": {"fabric_registration_incomplete", "fabric_registration_failed"},
	"nvlink_fabric_health": {
		"fabric_bandwidth_degraded",
		"fabric_route_recovery_in_progress",
		"fabric_route_unhealthy",
		"fabric_access_timeout_recovery",
	},
	"nvlink_p2p": {"unhealthy_p2p_peer_count"},
}

// Checks whose single value the plugin derives from observed_values.
const (
	cpuCountCheck     = "cpu_count"           // offline_cpu_count
	rdmaLinkflapCheck = "rdma_linkflap_fatal" // max_outage_seconds
)

// XID checks. Each evaluated XID check emits its count map narrowed to its
// own keys, with an explicit 0 for a key that was not observed.
var (
	// criticalXIDCodes are the gpu_xid_<code> checks evaluated on xid_counts.
	criticalXIDCodes = []string{"46", "48", "62", "64", "79", "95", "109", "110", "119", "120", "140", "142", "143", "151", "155", "156", "158", "159"}
	// nvlink5XIDCodes are the gpu_xid_<code> checks evaluated on
	// fatal_xid_counts (only the fatal criterion is currently evaluated).
	nvlink5XIDCodes = []string{"144", "145", "146", "147", "148", "149", "150"}
	// nvlink5SubXIDCodes are the critical gpu_xid_149_<subcode> checks, each
	// evaluated on sub_xid_code_counts under the uppercase hex key
	// "149.<SUBCODE>" (health-validation lowercases the check ID and formats
	// the map key with %X, so gpu_xid_149_2a reads "149.2A"). A fatal Xid 149
	// of one of these subtypes also fails gpu_xid_149.
	nvlink5SubXIDCodes = []string{"1", "2", "4", "a", "f", "10", "11", "12", "15", "16", "20", "21", "22", "23", "24", "25", "2a", "2b"}
	// recoveryActionCodes are the recovery_action_counts keys gpu_xid_154 is
	// evaluated on: the recovery actions that disrupt the GPU or the node
	// (GPU Reset, OS Reboot, Drain P2P, Drain and Reset, Bus Reset, System
	// Reboot). None (0x0) and actions health-validation only warns about are
	// left out.
	recoveryActionCodes = []string{"0x1", "0x2", "0x3", "0x4", "0x6", "0x7"}
)

const (
	xidCountsKey            = "xid_counts"
	fatalXIDCountsKey       = "fatal_xid_counts"
	subXIDCodeCountsKey     = "sub_xid_code_counts"
	recoveryActionCountsKey = "recovery_action_counts"

	// recoveryActionCheck is the check evaluated on recovery_action_counts.
	recoveryActionCheck = "gpu_xid_154"
)

var (
	criticalXIDChecks = xidChecks(criticalXIDCodes)
	nvlink5XIDChecks  = xidChecks(nvlink5XIDCodes)
	// nvlink5SubXIDChecks maps the lowercase check ID gpu_xid_149_<subcode> to
	// its uppercase hex sub_xid_code_counts key, "149.<SUBCODE>".
	nvlink5SubXIDChecks = func() map[string]string {
		m := make(map[string]string, len(nvlink5SubXIDCodes))
		for _, c := range nvlink5SubXIDCodes {
			m["gpu_xid_149_"+c] = "149." + strings.ToUpper(c)
		}
		return m
	}()
)

// xidChecks maps the check ID gpu_xid_<code> to <code> for each code.
func xidChecks(codes []string) map[string]string {
	m := make(map[string]string, len(codes))
	for _, c := range codes {
		m["gpu_xid_"+c] = c
	}
	return m
}

// emittedValueNames returns the names of the values the plugin emits for
// each check in its built-in table.
func emittedValueNames() map[string][]string {
	m := map[string][]string{
		cpuCountCheck:     {"offline_cpu_count"},
		rdmaLinkflapCheck: {"max_outage_seconds"},
	}
	for id, names := range directValues {
		m[id] = names
	}
	for id := range criticalXIDChecks {
		m[id] = []string{xidCountsKey}
	}
	for id := range nvlink5XIDChecks {
		m[id] = []string{fatalXIDCountsKey}
	}
	for id := range nvlink5SubXIDChecks {
		m[id] = []string{subXIDCodeCountsKey}
	}
	m[recoveryActionCheck] = []string{recoveryActionCountsKey}
	return m
}

// emittedCountKeys returns, for each check that emits a narrowed count map,
// the keys the plugin keeps in it. The spec's criteria can only look up
// these keys.
func emittedCountKeys() map[string][]string {
	m := map[string][]string{recoveryActionCheck: recoveryActionCodes}
	for id, code := range criticalXIDChecks {
		m[id] = []string{code}
	}
	for id, code := range nvlink5XIDChecks {
		m[id] = []string{code}
	}
	for id, key := range nvlink5SubXIDChecks {
		m[id] = []string{key}
	}
	return m
}

// errEmptyObservedValues is the collection failure of a check whose
// observed_values is omitted, null, or empty.
var errEmptyObservedValues = errors.New("observed_values is empty or missing")

// shapeValues builds Measurement.values for a check that was not skipped,
// from its observed_values (nil when omitted, null, or not an object). An
// error is a collection failure: the check's emitted values are missing,
// null, or malformed. Checks the plugin does not evaluate always get empty
// values and no error.
//
// Numbers keep their exact JSON literals (no float64 round trip).
func shapeValues(checkID string, observed map[string]json.RawMessage) (MeasurementValues, error) {
	switch {
	case checkID == cpuCountCheck:
		return withObserved(observed, offlineCPUCount)
	case checkID == rdmaLinkflapCheck:
		return withObserved(observed, maxOutageSeconds)
	case criticalXIDChecks[checkID] != "":
		code := criticalXIDChecks[checkID]
		return withObserved(observed, func(o map[string]json.RawMessage) (MeasurementValues, error) {
			return narrowCount(o, xidCountsKey, code)
		})
	case nvlink5XIDChecks[checkID] != "":
		code := nvlink5XIDChecks[checkID]
		return withObserved(observed, func(o map[string]json.RawMessage) (MeasurementValues, error) {
			return narrowCount(o, fatalXIDCountsKey, code)
		})
	case nvlink5SubXIDChecks[checkID] != "":
		key := nvlink5SubXIDChecks[checkID]
		return withObserved(observed, func(o map[string]json.RawMessage) (MeasurementValues, error) {
			return narrowCount(o, subXIDCodeCountsKey, key)
		})
	case checkID == recoveryActionCheck:
		return withObserved(observed, func(o map[string]json.RawMessage) (MeasurementValues, error) {
			return narrowCount(o, recoveryActionCountsKey, recoveryActionCodes...)
		})
	case directValues[checkID] != nil:
		names := directValues[checkID]
		return withObserved(observed, func(o map[string]json.RawMessage) (MeasurementValues, error) {
			return copyValues(o, names)
		})
	default:
		return MeasurementValues{}, nil
	}
}

// withObserved runs shape for an evaluated check, after the common check that
// observed_values is not empty.
func withObserved(observed map[string]json.RawMessage, shape func(map[string]json.RawMessage) (MeasurementValues, error)) (MeasurementValues, error) {
	if len(observed) == 0 {
		return nil, errEmptyObservedValues
	}
	return shape(observed)
}

// copyValues copies each named value unchanged; each must be present and not
// null.
func copyValues(observed map[string]json.RawMessage, names []string) (MeasurementValues, error) {
	values := MeasurementValues{}
	var missing []string
	for _, n := range names {
		raw, ok := observed[n]
		if !ok || isNull(raw) {
			missing = append(missing, n)
			continue
		}
		values[n] = raw
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("observed_values is missing %s", strings.Join(missing, ", "))
	}
	return values, nil
}

// narrowCount returns {mapKey: {key: N, ...}} with N = observed[mapKey][key]
// for each of keys. The map must be present: an absent map is a collection
// failure. A null map, or a map without a key (or with a null for it), gives
// an explicit 0 for that key. A count must be a non-negative integer.
func narrowCount(observed map[string]json.RawMessage, mapKey string, keys ...string) (MeasurementValues, error) {
	raw, ok := observed[mapKey]
	if !ok {
		return nil, fmt.Errorf("observed_values is missing %s", mapKey)
	}
	var counts map[string]json.RawMessage
	if !isNull(raw) {
		if err := json.Unmarshal(raw, &counts); err != nil {
			return nil, fmt.Errorf("observed_values.%s is not a map: %s", mapKey, quoteRaw(raw))
		}
	}
	narrowed := make(map[string]any, len(keys))
	for _, key := range keys {
		count := json.RawMessage("0")
		if c, ok := counts[key]; ok && !isNull(c) {
			n, err := parseInteger(c)
			if err != nil {
				return nil, fmt.Errorf("observed_values.%s[%s]: %v", mapKey, quoteString(key), err)
			}
			if n.Sign() < 0 {
				return nil, fmt.Errorf("observed_values.%s[%s] is negative: %s", mapKey, quoteString(key), quoteRaw(c))
			}
			count = c
		}
		narrowed[key] = count
	}
	return MeasurementValues{mapKey: narrowed}, nil
}

// offlineCPUCount returns {"offline_cpu_count": possible_cpu_count -
// online_cpu_count}. Both counts must be non-negative integers. The result is
// negative when more CPUs are online than possible, which fails the spec
// criterion like health-validation's rule does; it is not a collection
// failure.
func offlineCPUCount(observed map[string]json.RawMessage) (MeasurementValues, error) {
	possible, err := integerValue(observed, "possible_cpu_count")
	if err != nil {
		return nil, err
	}
	online, err := integerValue(observed, "online_cpu_count")
	if err != nil {
		return nil, err
	}
	offline := new(big.Int).Sub(possible, online)
	return MeasurementValues{"offline_cpu_count": json.RawMessage(offline.String())}, nil
}

// maxOutageSeconds returns {"max_outage_seconds": N}, N =
// floor(max(outage_durations)), or 0 when the list is empty or null. The list
// must be present: an absent list is a collection failure. Entries may be
// fractional. With the spec's integer threshold, the
// floor keeps "longest outage >= threshold" unchanged (e.g. 30.5 gives 30,
// which still fails LESS_THAN 30; 29.9 gives 29, which still passes).
func maxOutageSeconds(observed map[string]json.RawMessage) (MeasurementValues, error) {
	raw, ok := observed["outage_durations"]
	if !ok {
		return nil, errors.New("observed_values is missing outage_durations")
	}
	maxOutage := new(big.Rat)
	if !isNull(raw) {
		var durations []json.RawMessage
		if err := json.Unmarshal(raw, &durations); err != nil {
			return nil, fmt.Errorf("observed_values.outage_durations is not an array: %s", quoteRaw(raw))
		}
		for i, d := range durations {
			r, err := parseNumber(d)
			if err != nil {
				return nil, fmt.Errorf("observed_values.outage_durations[%d]: %v", i, err)
			}
			if r.Sign() < 0 {
				return nil, fmt.Errorf("observed_values.outage_durations[%d] is negative: %s", i, quoteRaw(d))
			}
			if r.Cmp(maxOutage) > 0 {
				maxOutage = r
			}
		}
	}
	// floor: entries are non-negative, so integer division truncates down.
	seconds := new(big.Int).Quo(maxOutage.Num(), maxOutage.Denom())
	return MeasurementValues{"max_outage_seconds": json.RawMessage(seconds.String())}, nil
}

// integerValue returns observed[name], which must be present, not null, and
// a non-negative integer literal.
func integerValue(observed map[string]json.RawMessage, name string) (*big.Int, error) {
	raw, ok := observed[name]
	if !ok || isNull(raw) {
		return nil, fmt.Errorf("observed_values is missing %s", name)
	}
	n, err := parseInteger(raw)
	if err != nil {
		return nil, fmt.Errorf("observed_values.%s: %v", name, err)
	}
	if n.Sign() < 0 {
		return nil, fmt.Errorf("observed_values.%s is negative: %s", name, quoteRaw(raw))
	}
	return n, nil
}

// parseInteger parses a JSON integer literal of any size.
func parseInteger(raw json.RawMessage) (*big.Int, error) {
	n, ok := new(big.Int).SetString(string(raw), 10)
	if !ok {
		return nil, fmt.Errorf("%s is not an integer", quoteRaw(raw))
	}
	return n, nil
}

// parseNumber parses a JSON number literal exactly. A JSON string holding a
// number is not a number.
func parseNumber(raw json.RawMessage) (*big.Rat, error) {
	if len(raw) == 0 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
		return nil, fmt.Errorf("%s is not a number", quoteRaw(raw))
	}
	r, ok := new(big.Rat).SetString(string(raw))
	if !ok {
		return nil, fmt.Errorf("%s is not a number", quoteRaw(raw))
	}
	return r, nil
}

// maxQuotedRaw caps how much of a value from health-validation's stdout or
// the request is echoed in an error or warning.
const maxQuotedRaw = 200

// quoteRaw returns raw as one quoted line for an error or warning; see
// quoteString.
func quoteRaw(raw []byte) string {
	return quoteString(string(raw))
}

// quoteString returns s as one quoted line for an error or warning: newlines
// and other control characters are escaped, and only the first maxQuotedRaw
// characters are kept ("..." marks a cut). The values come from input the
// plugin does not control, so they must not split or flood its diagnostics.
func quoteString(s string) string {
	n := 0
	for i := range s {
		if n == maxQuotedRaw {
			return strconv.Quote(s[:i]) + "..."
		}
		n++
	}
	return strconv.Quote(s)
}
