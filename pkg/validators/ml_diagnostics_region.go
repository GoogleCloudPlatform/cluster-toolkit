// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package validators

import (
	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/logging"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
)

const (
	enableMLDiagnosticsDaemonSetting = "enable_ml_diagnostics_daemon"
	mlDiagnosticsDocsURL             = "https://docs.cloud.google.com/tpu/docs/ml-diagnostics/overview"
)

var (
	mlDiagnosticsDaemonSupportedRegions = []string{
		"asia-south1", "europe-west1", "us-central1", "us-east1", "us-east4", "us-east5", "us-west1",
	}
	gcpZoneRegex = regexp.MustCompile(`^([a-z]+-[a-z0-9]+[0-9]+)-[a-z][a-z0-9]*$`)
)

type daemonSettingState uint8

const (
	daemonSettingIgnored daemonSettingState = iota
	daemonSettingEnabled
	daemonSettingRegionDefaultDisabled
)

// MLDiagnosticsDaemonSupportedRegions returns a fresh sorted slice of the
// Google Cloud regions currently supported by the Google Cloud ML Diagnostics daemon.
func MLDiagnosticsDaemonSupportedRegions() []string {
	return slices.Clone(mlDiagnosticsDaemonSupportedRegions)
}

func extractRegionFromZone(zone string) string {
	if m := gcpZoneRegex.FindStringSubmatch(strings.TrimSpace(zone)); len(m) >= 2 {
		return m[1]
	}
	return ""
}

func evalZoneRegion(bp config.Blueprint, val cty.Value) string {
	z, _ := evalTrimmedString(bp, val)
	return extractRegionFromZone(z)
}

func unwrapDaemonGlobalRefs(bp config.Blueprint, val cty.Value) (cty.Value, bool) {
	if val == cty.NilVal {
		return cty.NilVal, false
	}
	visited := map[string]struct{}{}
	for {
		name := directGlobalRefName(val)
		if name == "" || name == "region" || name == "zone" || !bp.Vars.Has(name) {
			return val, val != cty.NilVal
		}
		if _, seen := visited[name]; seen {
			return cty.NilVal, false
		}
		visited[name] = struct{}{}
		val = bp.Vars.Get(name)
	}
}

// regionGatedDaemonExpr returns the leaf expression value and true when val
// (directly or via global variable references) is an HCL expression referencing
// only vars.region and/or vars.zone.
func regionGatedDaemonExpr(bp config.Blueprint, val cty.Value) (cty.Value, bool) {
	unwrapped, ok := unwrapDaemonGlobalRefs(bp, val)
	if !ok {
		return cty.NilVal, false
	}
	expr, ok := config.IsExpressionValue(unwrapped)
	if !ok || len(expr.References()) == 0 {
		return cty.NilVal, false
	}
	for _, ref := range expr.References() {
		if !ref.GlobalVar || (ref.Name != "region" && ref.Name != "zone") {
			return cty.NilVal, false
		}
	}
	return unwrapped, true
}

func evalScopedRegionExpr(bp config.Blueprint, exprVal cty.Value) cty.Value {
	vars := map[string]cty.Value{}
	for _, k := range []string{"region", "zone"} {
		if v := evalUnmarked(bp, bp.Vars.Get(k)); v != cty.NilVal {
			vars[k] = v
		}
	}
	return evalUnmarked(config.Blueprint{Vars: config.NewDict(vars)}, exprVal)
}

func evalMLDiagnosticsDaemonBool(bp config.Blueprint, val, regionExpr cty.Value, isRegionGated bool) (bool, bool) {
	v := evalUnmarked(bp, val)
	if (v == cty.NilVal || !v.IsKnown()) && isRegionGated {
		v = evalScopedRegionExpr(bp, regionExpr)
	}
	if v == cty.NilVal || !v.IsKnown() || v.IsNull() || (v.Type() != cty.Bool && v.Type() != cty.String) {
		return false, false
	}
	converted, err := convert.Convert(v, cty.Bool)
	if err != nil || !converted.IsKnown() || converted.IsNull() {
		return false, false
	}
	return converted.True(), true
}

func classifyDaemonSetting(bp config.Blueprint, val cty.Value) daemonSettingState {
	regionExpr, isRegionGated := regionGatedDaemonExpr(bp, val)
	if on, ok := evalMLDiagnosticsDaemonBool(bp, val, regionExpr, isRegionGated); ok {
		if on {
			return daemonSettingEnabled
		}
		if isRegionGated {
			return daemonSettingRegionDefaultDisabled
		}
	}
	return daemonSettingIgnored
}

func moduleSourceMatches(source, suffix string) bool {
	s := strings.TrimSpace(source)
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimRight(s, "/")
	return s == suffix || strings.HasSuffix(s, "/"+suffix)
}

func resolveBlueprintRegion(bp config.Blueprint) string {
	if r, _ := evalTrimmedString(bp, bp.Vars.Get("region")); r != "" {
		return r
	}
	return evalZoneRegion(bp, bp.Vars.Get("zone"))
}

func resolveGKEClusterRegion(bp config.Blueprint, m config.Module) string {
	if avail, _ := evalTrimmedString(bp, m.Settings.Get("cluster_availability_type")); strings.EqualFold(avail, "ZONAL") {
		for _, val := range []cty.Value{m.Settings.Get("zone"), bp.Vars.Get("zone")} {
			if r := evalZoneRegion(bp, val); r != "" {
				return r
			}
		}
	}
	if r, _ := evalTrimmedString(bp, m.Settings.Get("region")); r != "" {
		return r
	}
	return resolveBlueprintRegion(bp)
}

func resolveMLDiagnosticsModuleRegion(bp config.Blueprint, m config.Module) string {
	if moduleSourceMatches(m.Source, "gke-cluster") {
		return resolveGKEClusterRegion(bp, m)
	}
	if moduleSourceMatches(m.Source, "startup-script") {
		if r := resolveBlueprintRegion(bp); r != "" {
			return r
		}
		r, _ := evalTrimmedString(bp, m.Settings.Get("region"))
		return r
	}
	if r, _ := evalTrimmedString(bp, m.Settings.Get("region")); r != "" {
		return r
	}
	if r := evalZoneRegion(bp, m.Settings.Get("zone")); r != "" {
		return r
	}
	return resolveBlueprintRegion(bp)
}

func defaultMLDiagnosticsRegionValidators(bp config.Blueprint) []config.Validator {
	needs := false
	bp.WalkModulesSafe(func(_ config.ModulePath, m *config.Module) {
		if !needs && m.Settings.Has(enableMLDiagnosticsDaemonSetting) &&
			classifyDaemonSetting(bp, m.Settings.Get(enableMLDiagnosticsDaemonSetting)) != daemonSettingIgnored {
			needs = true
		}
	})
	if !needs {
		return nil
	}
	return []config.Validator{{Validator: testMLDiagnosticsRegionName}}
}

func warnUnsupportedMLDiagnosticsRegion(region string) {
	logging.Warn(
		"Region %q is not in the currently supported Google Cloud ML Diagnostics daemon regions (%s); the daemon may fail to register or report incomplete Workload Monitoring and telemetry. See %s. To disable the daemon, set enable_ml_diagnostics_daemon: false, or pass --skip-validators=%s to silence this warning.",
		region, strings.Join(mlDiagnosticsDaemonSupportedRegions, ", "), mlDiagnosticsDocsURL, testMLDiagnosticsRegionName,
	)
}

func runExplicitMLDiagnosticsRegionValidator(bp config.Blueprint, inputs config.Dict) error {
	var unexpected []string
	for _, k := range inputs.Keys() {
		if k != "region" {
			unexpected = append(unexpected, k)
		}
	}
	if len(unexpected) > 0 {
		slices.Sort(unexpected)
		logging.Warn("Validator %q received unexpected input(s) %v; only \"region\" is supported.", testMLDiagnosticsRegionName, unexpected)
	}

	var region string
	if inputs.Has("region") {
		if region, _ = evalTrimmedString(bp, inputs.Get("region")); region == "" {
			logging.Warn("Validator %q input \"region\" must be a non-empty string.", testMLDiagnosticsRegionName)
			return nil
		}
	} else if region = resolveBlueprintRegion(bp); region == "" {
		logging.Warn("Validator %q could not determine a region from inputs or blueprint vars (region/zone).", testMLDiagnosticsRegionName)
		return nil
	}
	if !slices.Contains(mlDiagnosticsDaemonSupportedRegions, region) {
		warnUnsupportedMLDiagnosticsRegion(region)
	}
	return nil
}

func testMLDiagnosticsRegion(bp config.Blueprint, inputs config.Dict) error {
	if isValidatorExplicit(bp, testMLDiagnosticsRegionName) {
		return runExplicitMLDiagnosticsRegionValidator(bp, inputs)
	}

	warned := map[string]struct{}{}
	defaultDisabled := map[string]struct{}{}
	bp.WalkModulesSafe(func(_ config.ModulePath, m *config.Module) {
		if !m.Settings.Has(enableMLDiagnosticsDaemonSetting) {
			return
		}
		state := classifyDaemonSetting(bp, m.Settings.Get(enableMLDiagnosticsDaemonSetting))
		if state == daemonSettingIgnored {
			return
		}
		region := resolveMLDiagnosticsModuleRegion(bp, *m)
		if region == "" || slices.Contains(mlDiagnosticsDaemonSupportedRegions, region) {
			return
		}
		if state == daemonSettingEnabled {
			warned[region] = struct{}{}
		} else {
			defaultDisabled[region] = struct{}{}
		}
	})
	for _, region := range slices.Sorted(maps.Keys(warned)) {
		warnUnsupportedMLDiagnosticsRegion(region)
	}
	for _, region := range slices.Sorted(maps.Keys(defaultDisabled)) {
		if _, alreadyWarned := warned[region]; !alreadyWarned {
			logging.Info(
				"Google Cloud ML Diagnostics daemon defaults to disabled in region %q (supported regions: %s). See %s. To explicitly enable it anyway, set enable_ml_diagnostics_daemon: true in your deployment variables.",
				region, strings.Join(mlDiagnosticsDaemonSupportedRegions, ", "), mlDiagnosticsDocsURL,
			)
		}
	}
	return nil
}
