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

package engine

import (
	"errors"
	"fmt"
	"math"
)

const (
	signalTypeInteger = "integer"
	signalTypeFloat   = "float"
	signalTypeBoolean = "boolean"
	signalTypeString  = "string"
	signalTypeMapInt  = "map<string,integer>"
)

func isValidSignalType(t string) bool {
	switch t {
	case signalTypeInteger, signalTypeFloat, signalTypeBoolean, signalTypeString, signalTypeMapInt:
		return true
	default:
		return false
	}
}

// validateCriterion checks one criterion from the spec against its declared
// signal type. targetPlatforms is metadata.targetPlatform. It is checked only
// when the criterion uses valueByPlatform, so a spec with no per-platform
// limits doesn't need it.
func validateCriterion(cr CriterionSpec, signalType string, targetPlatforms []string) error {
	if cr.Signal == "" {
		return errors.New("signal is empty")
	}
	if err := validateCriterionOperatorAndKey(cr, signalType); err != nil {
		return err
	}
	switch {
	case cr.Value != nil && cr.ValueByPlatform != nil:
		return errors.New("set only one of value and valueByPlatform")
	case cr.Value == nil && len(cr.ValueByPlatform) == 0:
		return errors.New("set one of value and valueByPlatform")
	case cr.Value != nil:
		return validateLimitForType(cr.Value, signalType)
	}
	return validateValueByPlatform(cr.ValueByPlatform, signalType, targetPlatforms)
}

func validateCriterionOperatorAndKey(cr CriterionSpec, signalType string) error {
	switch cr.Operator {
	case OpEqual, OpNotEqual, OpLessThan, OpLessThanOrEqual, OpGreaterThanOrEqual:
	default:
		return fmt.Errorf("unknown operator %q", cr.Operator)
	}
	if signalType == signalTypeMapInt {
		if cr.Key == "" {
			return fmt.Errorf("map signal %q requires key", cr.Signal)
		}
	} else if cr.Key != "" {
		return fmt.Errorf("key %q is only allowed on map signals, not %s", cr.Key, signalType)
	}
	if (signalType == signalTypeBoolean || signalType == signalTypeString) && cr.Operator != OpEqual && cr.Operator != OpNotEqual {
		return fmt.Errorf("operator %s is not allowed on %s signal %q", cr.Operator, signalType, cr.Signal)
	}
	return nil
}

func validateValueByPlatform(values []PlatformValue, signalType string, targetPlatforms []string) error {
	if len(targetPlatforms) == 0 {
		return errors.New("valueByPlatform requires metadata.targetPlatform")
	}
	want, err := targetPlatformSet(targetPlatforms)
	if err != nil {
		return err
	}
	seen := make(map[string]bool, len(values))
	for i, pv := range values {
		if pv.Platform == "" {
			return fmt.Errorf("valueByPlatform[%d].platform is empty", i)
		}
		if seen[pv.Platform] {
			return fmt.Errorf("valueByPlatform repeats platform %q", pv.Platform)
		}
		if !want[pv.Platform] {
			return fmt.Errorf("valueByPlatform lists %q, which is not in metadata.targetPlatform", pv.Platform)
		}
		if err := validateLimitForType(pv.Value, signalType); err != nil {
			return fmt.Errorf("platform %q: %v", pv.Platform, err)
		}
		seen[pv.Platform] = true
	}
	if len(seen) != len(want) {
		return errors.New("valueByPlatform must cover every platform in metadata.targetPlatform")
	}
	return nil
}

func targetPlatformSet(targetPlatforms []string) (map[string]bool, error) {
	want := make(map[string]bool, len(targetPlatforms))
	for i, p := range targetPlatforms {
		if p == "" {
			return nil, fmt.Errorf("metadata.targetPlatform[%d] is empty", i)
		}
		if want[p] {
			return nil, fmt.Errorf("metadata.targetPlatform repeats %q", p)
		}
		want[p] = true
	}
	return want, nil
}

func validateLimitForType(v any, signalType string) error {
	switch signalType {
	case signalTypeInteger, signalTypeFloat, signalTypeMapInt:
		f, ok := toFloat(v)
		if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
			return fmt.Errorf("value %v (%T) does not match %s signal", v, v, signalType)
		}
	case signalTypeBoolean:
		if _, ok := v.(bool); !ok {
			return fmt.Errorf("value %v (%T) does not match boolean signal", v, v)
		}
	case signalTypeString:
		if _, ok := v.(string); !ok {
			return fmt.Errorf("value %v (%T) does not match string signal", v, v)
		}
	default:
		return fmt.Errorf("unknown signal type %q", signalType)
	}
	return nil
}

// evaluateCriterion reports whether the criterion holds for values. It
// returns an error when the criterion can't be evaluated: a missing signal, a
// missing map key, no limit for platform, or values of the wrong type.
func evaluateCriterion(cr CriterionSpec, values map[string]any, platform string) (bool, error) {
	got, err := resolveSignalValue(cr, values)
	if err != nil {
		return false, err
	}
	limit, err := criterionLimit(cr, platform)
	if err != nil {
		return false, err
	}
	if a, ok := toFloat(got); ok {
		b, ok := toFloat(limit)
		if !ok {
			return false, fmt.Errorf("signal %q is a number but its limit %v is not", cr.Signal, limit)
		}
		return compareNumbers(a, b, cr.Operator)
	}
	if !sameKind(got, limit) {
		return false, fmt.Errorf("signal %q is %v, which can't be compared with %v", cr.Signal, got, limit)
	}
	switch cr.Operator {
	case OpEqual:
		return got == limit, nil
	case OpNotEqual:
		return got != limit, nil
	}
	return false, fmt.Errorf("operator %s needs numbers, but signal %q is %v", cr.Operator, cr.Signal, got)
}

func resolveSignalValue(cr CriterionSpec, values map[string]any) (any, error) {
	got, ok := values[cr.Signal]
	if !ok {
		return nil, fmt.Errorf("signal %q is missing", cr.Signal)
	}
	if cr.Key == "" {
		return got, nil
	}
	m, ok := got.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("signal %q is not a map, so it has no key %q", cr.Signal, cr.Key)
	}
	val, ok := m[cr.Key]
	if !ok {
		return nil, fmt.Errorf("signal %q has no key %q", cr.Signal, cr.Key)
	}
	return val, nil
}

func criterionLimit(cr CriterionSpec, platform string) (any, error) {
	if len(cr.ValueByPlatform) == 0 {
		return cr.Value, nil
	}
	for _, pv := range cr.ValueByPlatform {
		if pv.Platform == platform {
			return pv.Value, nil
		}
	}
	return nil, fmt.Errorf("no limit for platform %q", platform)
}

func compareNumbers(a, b float64, op CriterionOperator) (bool, error) {
	switch op {
	case OpEqual:
		return a == b, nil
	case OpNotEqual:
		return a != b, nil
	case OpLessThan:
		return a < b, nil
	case OpLessThanOrEqual:
		return a <= b, nil
	case OpGreaterThanOrEqual:
		return a >= b, nil
	}
	return false, fmt.Errorf("unknown operator %q", op)
}

// toFloat returns v as a float64 if it is any Go number type. JSON decodes
// numbers as float64 while YAML gives int for whole numbers, so 1400 and
// 1400.0 must compare equal.
func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int8:
		return float64(n), true
	case int16:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint8:
		return float64(n), true
	case uint16:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint64:
		return float64(n), true
	}
	return 0, false
}

// sameKind reports whether a and b are both bools or both strings.
func sameKind(a, b any) bool {
	switch a.(type) {
	case bool:
		_, ok := b.(bool)
		return ok
	case string:
		_, ok := b.(string)
		return ok
	}
	return false
}
