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

package tests

import (
	"slices"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/ext/tryfunc"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
	"github.com/zclconf/go-cty/cty/function/stdlib"
)

type gkeReservationExprs struct {
	inputNames             hcl.Expression
	inputProjects          hcl.Expression
	inputSuffixes          hcl.Expression
	inputCount             hcl.Expression
	resourceLabel          hcl.Expression
	isValid                hcl.Expression
	activeValues           hcl.Expression
	defaultValues          hcl.Expression
	affinityKey            hcl.Expression
	affinityValues         hcl.Expression
	subblockAffinityKey    hcl.Expression
	subblockAffinityValues hcl.Expression
}

func findNodePoolReservationAffinity(t *testing.T, mainBody *hclsyntax.Body, resourceName string) (hcl.Expression, hcl.Expression) {
	t.Helper()
	for _, block := range mainBody.Blocks {
		if block.Type != "resource" || !slices.Equal(block.Labels, []string{"google_container_node_pool", resourceName}) {
			continue
		}
		blocks := flattenBlocks(block.Body)
		key := findBlockAttribute(t, blocks, "reservation_affinity", "key")
		values := findBlockAttribute(t, blocks, "reservation_affinity", "values")
		return key, values
	}
	t.Fatalf(`resource "google_container_node_pool" %q not found`, resourceName)
	return nil, nil
}

func readGKEReservationExpressions(t *testing.T) gkeReservationExprs {
	t.Helper()
	resBody := parseHCLFile(t, "../modules/compute/gke-node-pool/reservation_definitions.tf")
	resBlocks := flattenBlocks(resBody)
	mainBody := parseHCLFile(t, "../modules/compute/gke-node-pool/main.tf")
	keyExpr, valuesExpr := findNodePoolReservationAffinity(t, mainBody, "node_pool")
	subblockKeyExpr, subblockValuesExpr := findNodePoolReservationAffinity(t, mainBody, "subblock_node_pool")

	return gkeReservationExprs{
		inputNames:             findBlockAttribute(t, resBlocks, "locals", "input_reservation_names"),
		inputProjects:          findBlockAttribute(t, resBlocks, "locals", "input_reservation_projects"),
		inputSuffixes:          findBlockAttribute(t, resBlocks, "locals", "input_reservation_suffixes"),
		inputCount:             findBlockAttribute(t, resBlocks, "locals", "input_specific_reservations_count"),
		resourceLabel:          findBlockAttribute(t, resBlocks, "locals", "reservation_resource_api_label"),
		isValid:                findBlockAttribute(t, resBlocks, "locals", "is_valid_reservation"),
		activeValues:           findBlockAttribute(t, resBlocks, "locals", "active_reservation_values"),
		defaultValues:          findBlockAttribute(t, resBlocks, "locals", "default_reservation_values"),
		affinityKey:            keyExpr,
		affinityValues:         valuesExpr,
		subblockAffinityKey:    subblockKeyExpr,
		subblockAffinityValues: subblockValuesExpr,
	}
}

// terraformLengthFunc matches Terraform's built-in length(), accepting both
// strings (via stdlib.StrlenFunc) and collections (via stdlib.LengthFunc).
var terraformLengthFunc = function.New(&function.Spec{
	Params: []function.Parameter{{Name: "value", Type: cty.DynamicPseudoType}},
	Type:   function.StaticReturnType(cty.Number),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		if args[0].Type() == cty.String {
			return stdlib.StrlenFunc.Call(args)
		}
		return stdlib.LengthFunc.Call(args)
	},
})

func tosetCtyFunc() function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{{Name: "list", Type: cty.DynamicPseudoType}},
		Type:   function.StaticReturnType(cty.Set(cty.String)),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			if args[0].LengthInt() == 0 {
				return cty.SetValEmpty(cty.String), nil
			}
			var vals []cty.Value
			for it := args[0].ElementIterator(); it.Next(); {
				_, v := it.Element()
				vals = append(vals, v)
			}
			return cty.SetVal(vals), nil
		},
	})
}

func gkeReservationEvalFuncs() map[string]function.Function {
	return map[string]function.Function{
		"coalesce": terraformCoalesceFunc,
		"distinct": stdlib.DistinctFunc,
		"length":   terraformLengthFunc,
		"split":    stdlib.SplitFunc,
		"substr":   stdlib.SubstrFunc,
		"toset":    tosetCtyFunc(),
		"try":      tryfunc.TryFunc,
	}
}

type gkeReservationInput struct {
	consumeType         string
	specificResNames    []string
	isReservationActive bool
	zones               []string
	verifiedResNames    []string
}

type gkeReservationEvalResult struct {
	isValid        cty.Value
	affinityKey    cty.Value
	affinityValues cty.Value
	subblockKey    cty.Value
	subblockValues cty.Value
}

func evalGKEReservationAffinity(t *testing.T, exprs gkeReservationExprs, in gkeReservationInput) gkeReservationEvalResult {
	t.Helper()
	specRes := make([]cty.Value, 0, len(in.specificResNames))
	for _, n := range in.specificResNames {
		specRes = append(specRes, cty.ObjectVal(map[string]cty.Value{
			"name":    cty.StringVal(n),
			"project": cty.NullVal(cty.String),
		}))
	}
	specResVal := cty.ListValEmpty(cty.Object(map[string]cty.Type{"name": cty.String, "project": cty.String}))
	if len(specRes) > 0 {
		specResVal = cty.TupleVal(specRes)
	}

	zonesVal := cty.ListValEmpty(cty.String)
	if len(in.zones) > 0 {
		z := make([]cty.Value, 0, len(in.zones))
		for _, zone := range in.zones {
			z = append(z, cty.StringVal(zone))
		}
		zonesVal = cty.TupleVal(z)
	}

	verified := make([]cty.Value, 0, len(in.verifiedResNames))
	for _, n := range in.verifiedResNames {
		verified = append(verified, cty.ObjectVal(map[string]cty.Value{
			"name":    cty.StringVal(n),
			"project": cty.StringVal("test-proj"),
		}))
	}
	verifiedVal := cty.EmptyTupleVal
	if len(verified) > 0 {
		verifiedVal = cty.TupleVal(verified)
	}

	varsMap := map[string]cty.Value{
		"project_id":            cty.StringVal("test-proj"),
		"is_reservation_active": cty.BoolVal(in.isReservationActive),
		"zones":                 zonesVal,
		"reservation_affinity": cty.ObjectVal(map[string]cty.Value{
			"consume_reservation_type": cty.StringVal(in.consumeType),
			"specific_reservations":    specResVal,
		}),
	}
	localsMap := map[string]cty.Value{
		"verified_specific_reservations": verifiedVal,
	}
	eachVal := cty.ObjectVal(map[string]cty.Value{
		"value": cty.StringVal("my-exr/reservationBlocks/b1/reservationSubBlocks/sb1"),
	})
	ctx := func() *hcl.EvalContext {
		return &hcl.EvalContext{
			Variables: map[string]cty.Value{
				"var":   cty.ObjectVal(varsMap),
				"local": cty.ObjectVal(localsMap),
				"each":  eachVal,
			},
			Functions: gkeReservationEvalFuncs(),
		}
	}

	localsMap["input_reservation_names"] = evalExpr(t, exprs.inputNames, ctx())
	localsMap["input_reservation_projects"] = evalExpr(t, exprs.inputProjects, ctx())
	localsMap["input_reservation_suffixes"] = evalExpr(t, exprs.inputSuffixes, ctx())
	localsMap["input_specific_reservations_count"] = evalExpr(t, exprs.inputCount, ctx())
	localsMap["reservation_resource_api_label"] = evalExpr(t, exprs.resourceLabel, ctx())
	localsMap["is_valid_reservation"] = evalExpr(t, exprs.isValid, ctx())
	localsMap["active_reservation_values"] = evalExpr(t, exprs.activeValues, ctx())
	localsMap["default_reservation_values"] = evalExpr(t, exprs.defaultValues, ctx())

	return gkeReservationEvalResult{
		isValid:        localsMap["is_valid_reservation"],
		affinityKey:    evalExpr(t, exprs.affinityKey, ctx()),
		affinityValues: evalExpr(t, exprs.affinityValues, ctx()),
		subblockKey:    evalExpr(t, exprs.subblockAffinityKey, ctx()),
		subblockValues: evalExpr(t, exprs.subblockAffinityValues, ctx()),
	}
}

func TestGKENodePoolReservationAffinity(t *testing.T) {
	exprs := readGKEReservationExpressions(t)
	const apiLabel = "compute.googleapis.com/reservation-name"

	cases := []struct {
		name       string
		in         gkeReservationInput
		wantValid  bool
		wantKey    cty.Value
		wantValues cty.Value
	}{
		{
			name: "NO_RESERVATION active default leaves key and values null",
			in: gkeReservationInput{
				consumeType:         "NO_RESERVATION",
				isReservationActive: true,
				zones:               []string{"us-central1-a"},
			},
			wantValid:  false,
			wantKey:    cty.NullVal(cty.String),
			wantValues: cty.NullVal(cty.DynamicPseudoType),
		},
		{
			name: "NO_RESERVATION with is_reservation_active=false leaves key and values null",
			in: gkeReservationInput{
				consumeType:         "NO_RESERVATION",
				isReservationActive: false,
				zones:               []string{"us-central1-a"},
			},
			wantValid:  false,
			wantKey:    cty.NullVal(cty.String),
			wantValues: cty.NullVal(cty.DynamicPseudoType),
		},
		{
			name: "ANY_RESERVATION with is_reservation_active=false leaves key and values null",
			in: gkeReservationInput{
				consumeType:         "ANY_RESERVATION",
				isReservationActive: false,
				zones:               []string{"us-central1-a"},
			},
			wantValid:  false,
			wantKey:    cty.NullVal(cty.String),
			wantValues: cty.NullVal(cty.DynamicPseudoType),
		},
		{
			name: "SPECIFIC_RESERVATION active and verified sets key and active values",
			in: gkeReservationInput{
				consumeType:         "SPECIFIC_RESERVATION",
				specificResNames:    []string{"my-res"},
				isReservationActive: true,
				zones:               []string{"us-central1-a"},
				verifiedResNames:    []string{"my-res"},
			},
			wantValid:  true,
			wantKey:    cty.StringVal(apiLabel),
			wantValues: cty.ListVal([]cty.Value{cty.StringVal("projects/test-proj/reservations/my-res")}),
		},
		{
			name: "SPECIFIC_RESERVATION active but unverified is invalid",
			in: gkeReservationInput{
				consumeType:         "SPECIFIC_RESERVATION",
				specificResNames:    []string{"missing-res"},
				isReservationActive: true,
				zones:               []string{"us-central1-a"},
			},
			wantValid:  false,
			wantKey:    cty.NullVal(cty.String),
			wantValues: cty.NullVal(cty.DynamicPseudoType),
		},
		{
			name: "SPECIFIC_RESERVATION future (is_reservation_active=false) uses default values",
			in: gkeReservationInput{
				consumeType:         "SPECIFIC_RESERVATION",
				specificResNames:    []string{"future-res"},
				isReservationActive: false,
				zones:               []string{"us-central1-a"},
			},
			wantValid:  true,
			wantKey:    cty.StringVal(apiLabel),
			wantValues: cty.ListVal([]cty.Value{cty.StringVal("projects/test-proj/reservations/future-res")}),
		},
		{
			name: "SPECIFIC_RESERVATION future with sub-block suffix preserves suffix",
			in: gkeReservationInput{
				consumeType:         "SPECIFIC_RESERVATION",
				specificResNames:    []string{"my-exr/reservationBlocks/b1/reservationSubBlocks/sb1"},
				isReservationActive: false,
				zones:               []string{"us-central1-a"},
			},
			wantValid:  true,
			wantKey:    cty.StringVal(apiLabel),
			wantValues: cty.ListVal([]cty.Value{cty.StringVal("projects/test-proj/reservations/my-exr/reservationBlocks/b1/reservationSubBlocks/sb1")}),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := evalGKEReservationAffinity(t, exprs, tc.in)
			if got.isValid != cty.BoolVal(tc.wantValid) {
				t.Errorf("is_valid_reservation = %#v, want %v", got.isValid, tc.wantValid)
			}
			assertCtyEqualOrNull(t, "node_pool reservation_affinity.key", got.affinityKey, tc.wantKey)
			assertCtyEqualOrNull(t, "node_pool reservation_affinity.values", got.affinityValues, tc.wantValues)
			assertCtyEqualOrNull(t, "subblock_node_pool reservation_affinity.key", got.subblockKey, tc.wantKey)
			wantSubblockValues := cty.NullVal(cty.DynamicPseudoType)
			if tc.wantValid {
				wantSubblockValues = cty.TupleVal([]cty.Value{cty.StringVal("projects/test-proj/reservations/my-exr/reservationBlocks/b1/reservationSubBlocks/sb1")})
			}
			assertCtyEqualOrNull(t, "subblock_node_pool reservation_affinity.values", got.subblockValues, wantSubblockValues)
		})
	}
}

func assertCtyEqualOrNull(t *testing.T, label string, got, want cty.Value) {
	t.Helper()
	if want.IsNull() {
		if !got.IsNull() {
			t.Errorf("%s = %#v, want null", label, got)
		}
		return
	}
	if !got.RawEquals(want) {
		t.Errorf("%s = %#v, want %#v", label, got, want)
	}
}
