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
	"context"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/shell"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
	"google.golang.org/api/googleapi"
	serviceusage "google.golang.org/api/serviceusage/v1"
)

const (
	mlDiagnosticsSetting       = "enable_ml_diagnostics"
	mlDiagnosticsDaemonSetting = "enable_ml_diagnostics_daemon"
	hypercomputeClusterAPI     = "hypercomputecluster.googleapis.com"
)

var (
	mlDiagnosticsManagedAPIs = []string{
		hypercomputeClusterAPI,
	}
	mlDiagnosticsDaemonAPIs = []string{
		hypercomputeClusterAPI,
		"logging.googleapis.com",
		"monitoring.googleapis.com",
	}
	mlDiagnosticsAPITimeout = 10 * time.Second
)

type mlDiagnosticsProjectTarget struct {
	projectID  string
	hasManaged bool
	hasDaemon  bool
	explicit   bool
}

func (t mlDiagnosticsProjectTarget) requiredAPIs() []string {
	if t.hasDaemon || t.explicit {
		return mlDiagnosticsDaemonAPIs
	}
	return mlDiagnosticsManagedAPIs
}

func (t mlDiagnosticsProjectTarget) warningSubject(disabled []string) string {
	if !t.explicit && t.hasDaemon && (!t.hasManaged || !slices.Contains(disabled, hypercomputeClusterAPI)) {
		return "the Google Cloud ML Diagnostics daemon"
	}
	return "Google Cloud ML Diagnostics"
}

func (t mlDiagnosticsProjectTarget) optOutHint(disabled []string) string {
	if t.explicit {
		return "To skip this check, pass --skip-validators=test_ml_diagnostics_apis."
	}
	if t.hasDaemon && !t.hasManaged {
		return "To disable the daemon instead, set enable_ml_diagnostics_daemon: false in your blueprint."
	}
	if !t.hasDaemon && t.hasManaged {
		return "To disable ML Diagnostics instead, set enable_ml_diagnostics: false in your blueprint."
	}
	if slices.Contains(disabled, hypercomputeClusterAPI) {
		return "To disable ML Diagnostics instead, set enable_ml_diagnostics_daemon: false and enable_ml_diagnostics: false in your blueprint."
	}
	return "To disable the daemon instead, set enable_ml_diagnostics_daemon: false in your blueprint."
}

func isMLDiagnosticsBoolSettingEnabled(bp config.Blueprint, val cty.Value) bool {
	v := evalUnmarked(bp, val)
	if v == cty.NilVal || !v.IsKnown() || v.IsNull() {
		return false
	}
	if v.Type() != cty.Bool && v.Type() != cty.String {
		return false
	}
	converted, err := convert.Convert(v, cty.Bool)
	return err == nil && converted.IsKnown() && !converted.IsNull() && converted.True()
}

func moduleMLDiagnosticsModes(bp config.Blueprint, m *config.Module) (managed, daemon bool) {
	managed = isMLDiagnosticsBoolSettingEnabled(bp, m.Settings.Get(mlDiagnosticsSetting))
	daemon = isMLDiagnosticsBoolSettingEnabled(bp, m.Settings.Get(mlDiagnosticsDaemonSetting))
	return managed, daemon
}

func defaultMLDiagnosticsAPIValidators(bp config.Blueprint) []config.Validator {
	hasEnabled := false
	hasModuleProject := false
	bp.WalkModulesSafe(func(_ config.ModulePath, m *config.Module) {
		managed, daemon := moduleMLDiagnosticsModes(bp, m)
		if !managed && !daemon {
			return
		}
		hasEnabled = true
		if proj, known := evalTrimmedString(bp, m.Settings.Get("project_id")); known && proj != "" {
			hasModuleProject = true
		}
	})
	if !hasEnabled {
		return nil
	}
	if bp.Vars.Has("project_id") {
		return []config.Validator{{
			Validator: testMLDiagnosticsApisName,
			Inputs:    config.Dict{}.With("project_id", config.GlobalRef("project_id").AsValue()),
		}}
	}
	if hasModuleProject {
		return []config.Validator{{Validator: testMLDiagnosticsApisName}}
	}
	return nil
}

func resolveDefaultProjectID(bp config.Blueprint, inputs config.Dict) string {
	if inputs.Has("project_id") {
		proj, _ := evalTrimmedString(bp, inputs.Get("project_id"))
		return proj
	}
	proj, _ := evalTrimmedString(bp, bp.Vars.Get("project_id"))
	return proj
}

func warnUnexpectedExplicitInputs(inputs config.Dict) {
	var extra []string
	for _, k := range inputs.Keys() {
		if k != "project_id" {
			extra = append(extra, k)
		}
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		logging.Warn(
			"Validator %q received unexpected input(s) %v; only \"project_id\" is supported.",
			testMLDiagnosticsApisName, extra,
		)
	}
}

func resolveExplicitMLDiagnosticsTargets(bp config.Blueprint, inputs config.Dict) []mlDiagnosticsProjectTarget {
	warnUnexpectedExplicitInputs(inputs)
	if inputs.Has("project_id") {
		v := evalUnmarked(bp, inputs.Get("project_id"))
		if v != cty.NilVal && v.IsKnown() && !v.IsNull() && v.Type() != cty.String {
			logging.Warn(
				"Skipping ML Diagnostics API check: validator %q input \"project_id\" must be a string, got %s.",
				testMLDiagnosticsApisName, v.Type().FriendlyName(),
			)
			return nil
		}
	}
	proj := resolveDefaultProjectID(bp, inputs)
	if proj == "" {
		logging.Warn(
			"Skipping ML Diagnostics API check: validator %q could not resolve a non-empty \"project_id\" from inputs or vars.project_id.",
			testMLDiagnosticsApisName,
		)
		return nil
	}
	return []mlDiagnosticsProjectTarget{{projectID: proj, explicit: true}}
}

func collectMLDiagnosticsTargets(bp config.Blueprint, inputs config.Dict) []mlDiagnosticsProjectTarget {
	if isValidatorExplicit(bp, testMLDiagnosticsApisName) {
		return resolveExplicitMLDiagnosticsTargets(bp, inputs)
	}

	defaultProj := resolveDefaultProjectID(bp, inputs)
	indexByProject := map[string]int{}
	var targets []mlDiagnosticsProjectTarget
	bp.WalkModulesSafe(func(_ config.ModulePath, m *config.Module) {
		managed, daemon := moduleMLDiagnosticsModes(bp, m)
		if !managed && !daemon {
			return
		}
		proj := resolveProject(bp, m.Settings.Get("project_id"), defaultProj)
		if proj == "" {
			return
		}
		if idx, ok := indexByProject[proj]; ok {
			targets[idx].hasManaged = targets[idx].hasManaged || managed
			targets[idx].hasDaemon = targets[idx].hasDaemon || daemon
			return
		}
		indexByProject[proj] = len(targets)
		targets = append(targets, mlDiagnosticsProjectTarget{
			projectID:  proj,
			hasManaged: managed,
			hasDaemon:  daemon,
		})
	})
	return targets
}

func serviceAPIName(svc *serviceusage.GoogleApiServiceusageV1Service) string {
	if svc == nil {
		return ""
	}
	if svc.Config != nil && svc.Config.Name != "" {
		return svc.Config.Name
	}
	if _, after, ok := strings.Cut(svc.Name, "/services/"); ok {
		return after
	}
	return svc.Name
}

func disabledMLDiagnosticsAPIs(services []*serviceusage.GoogleApiServiceusageV1Service, requiredAPIs []string) []string {
	states := make(map[string]string, len(services))
	for _, svc := range services {
		if name := serviceAPIName(svc); name != "" {
			states[name] = svc.State
		}
	}
	var disabled []string
	for _, api := range requiredAPIs {
		if state, ok := states[api]; ok && state != "ENABLED" {
			disabled = append(disabled, api)
		}
	}
	return disabled
}

func warnSoftServiceUsageError(projectID string, code int, err error) {
	var gerr *googleapi.Error
	var reason string
	var meta map[string]interface{}
	if errors.As(err, &gerr) && gerr != nil {
		reason, meta = getErrorReason(*gerr)
	}

	switch reason {
	case "SERVICE_DISABLED":
		logging.Warn(
			"Skipping ML Diagnostics API check for project %q (HTTP %d): Service Usage API is disabled in project %q.",
			projectID, code, projectID,
		)
	case "USER_PROJECT_DENIED":
		logging.Warn(
			"Skipping ML Diagnostics API check for project %q (HTTP %d): caller lacks serviceusage.services.use permission (for example roles/serviceusage.serviceUsageConsumer) on quota project %q.",
			projectID, code, projectID,
		)
	case "SERVICE_CONFIG_NOT_FOUND_OR_PERMISSION_DENIED":
		if svcs, ok := meta["services"]; ok && svcs != nil && fmt.Sprint(svcs) != "" {
			logging.Warn(
				"Skipping ML Diagnostics API check for project %q (HTTP %d): unable to read service config for %v. Ensure your identity has serviceusage.services.get permission and visibility to the requested service(s).",
				projectID, code, svcs,
			)
			return
		}
		logging.Warn(
			"Skipping ML Diagnostics API check for project %q (HTTP %d): unable to read service config. Ensure your identity has serviceusage.services.get permission and visibility to the requested service(s).",
			projectID, code,
		)
	default:
		logging.Warn(
			"Skipping ML Diagnostics API check for project %q (HTTP %d): unable to query Service Usage API. Ensure Service Usage API is enabled and your identity has serviceusage.services.get and serviceusage.services.use permissions.",
			projectID, code,
		)
	}
}

func checkMLDiagnosticsAPIsForProject(target mlDiagnosticsProjectTarget) {
	projectID := target.projectID
	requiredAPIs := target.requiredAPIs()

	ctx, cancel := context.WithTimeout(context.Background(), mlDiagnosticsAPITimeout)
	defer cancel()

	s, err := newServiceUsageService(ctx, projectID)
	if err != nil {
		logging.Warn(
			"Skipping ML Diagnostics API check for project %q: unable to initialize Service Usage client: %v",
			projectID, err,
		)
		return
	}

	prefix := "projects/" + projectID
	serviceNames := make([]string, 0, len(requiredAPIs))
	for _, api := range requiredAPIs {
		serviceNames = append(serviceNames, prefix+"/services/"+api)
	}

	resp, err := s.Services.BatchGet(prefix).Names(serviceNames...).Context(ctx).Do()
	if err != nil {
		if code, ok := isSoftWarningAPIError(err); ok {
			warnSoftServiceUsageError(projectID, code, err)
			return
		}
		logging.Warn(
			"Skipping ML Diagnostics API check for project %q: unable to query Service Usage API: %v",
			projectID, err,
		)
		return
	}

	if resp == nil {
		return
	}

	disabled := disabledMLDiagnosticsAPIs(resp.Services, requiredAPIs)
	if len(disabled) == 0 {
		return
	}

	logging.Warn(
		"The following required API(s) for %s are not enabled in project %q: %s. "+
			"Deployment will continue, though ML Diagnostics features will not work until these APIs are enabled. "+
			"Enable them with:\n  gcloud services enable %s --project=%s\n"+
			"%s",
		target.warningSubject(disabled),
		projectID,
		strings.Join(disabled, ", "),
		strings.Join(disabled, " "),
		projectID,
		target.optOutHint(disabled),
	)
}

func testMLDiagnosticsApis(bp config.Blueprint, inputs config.Dict) error {
	if shell.IsKnownAirGapped() {
		return nil
	}
	for _, target := range collectMLDiagnosticsTargets(bp, inputs) {
		checkMLDiagnosticsAPIsForProject(target)
	}
	return nil
}
