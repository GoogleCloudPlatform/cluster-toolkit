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
	"google.golang.org/api/option"
	serviceusage "google.golang.org/api/serviceusage/v1"
)

const (
	mlDiagnosticsSetting       = "enable_ml_diagnostics"
	mlDiagnosticsDaemonSetting = "enable_ml_diagnostics_daemon"
	hypercomputeClusterAPI     = "hypercomputecluster.googleapis.com"
)

var (
	mlDiagnosticsManagedAPIs = []string{hypercomputeClusterAPI}
	mlDiagnosticsDaemonAPIs  = []string{hypercomputeClusterAPI, "logging.googleapis.com", "monitoring.googleapis.com", "cloudresourcemanager.googleapis.com"}
	mlDiagnosticsAPITimeout  = 10 * time.Second
	newMLDiagServiceUsage    = func(ctx context.Context, projectID string) (*serviceusage.Service, error) {
		return serviceusage.NewService(ctx, option.WithQuotaProject(projectID))
	}
)

type mlDiagnosticsTarget struct {
	projectID  string
	hasManaged bool
	hasDaemon  bool
	explicit   bool
}

func (t mlDiagnosticsTarget) requiredAPIs() []string {
	if t.hasDaemon || t.explicit {
		return mlDiagnosticsDaemonAPIs
	}
	return mlDiagnosticsManagedAPIs
}

func (t mlDiagnosticsTarget) isDaemonOnlyWarning(disabled []string) bool {
	return !t.explicit && t.hasDaemon && (!t.hasManaged || !slices.Contains(disabled, hypercomputeClusterAPI))
}

func (t mlDiagnosticsTarget) warningCopy(disabled []string) (subject, optOut string) {
	if t.explicit {
		return "Google Cloud ML Diagnostics", "To skip this check, pass --skip-validators=test_ml_diagnostics_apis."
	}
	if t.isDaemonOnlyWarning(disabled) {
		return "the Google Cloud ML Diagnostics daemon", "To disable the daemon instead, set enable_ml_diagnostics_daemon: false in your blueprint."
	}
	if t.hasDaemon && t.hasManaged {
		return "Google Cloud ML Diagnostics", "To disable ML Diagnostics instead, set enable_ml_diagnostics_daemon: false and enable_ml_diagnostics: false in your blueprint."
	}
	return "Google Cloud ML Diagnostics", "To disable ML Diagnostics instead, set enable_ml_diagnostics: false in your blueprint."
}

func isMLDiagnosticsFlagOn(bp config.Blueprint, val cty.Value) bool {
	v := evalUnmarked(bp, val)
	if v == cty.NilVal || !v.IsKnown() || v.IsNull() || (v.Type() != cty.Bool && v.Type() != cty.String) {
		return false
	}
	converted, err := convert.Convert(v, cty.Bool)
	return err == nil && converted.IsKnown() && !converted.IsNull() && converted.True()
}

func defaultMLDiagnosticsAPIValidators(bp config.Blueprint) []config.Validator {
	hasEnabled, hasModuleProject := false, false
	bp.WalkModulesSafe(func(_ config.ModulePath, m *config.Module) {
		if !isMLDiagnosticsFlagOn(bp, m.Settings.Get(mlDiagnosticsSetting)) &&
			!isMLDiagnosticsFlagOn(bp, m.Settings.Get(mlDiagnosticsDaemonSetting)) {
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

func resolveExplicitMLDiagnosticsTarget(bp config.Blueprint, inputs config.Dict) []mlDiagnosticsTarget {
	var extra []string
	for _, k := range inputs.Keys() {
		if k != "project_id" {
			extra = append(extra, k)
		}
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		logging.Warn("Validator %q received unexpected input(s) %v; only \"project_id\" is supported.", testMLDiagnosticsApisName, extra)
	}
	src := bp.Vars.Get("project_id")
	if inputs.Has("project_id") {
		src = inputs.Get("project_id")
		if v := evalUnmarked(bp, src); v != cty.NilVal && v.IsKnown() && !v.IsNull() && v.Type() != cty.String {
			logging.Warn("Skipping ML Diagnostics API check: validator %q input \"project_id\" must be a string, got %s.", testMLDiagnosticsApisName, v.Type().FriendlyName())
			return nil
		}
	}
	proj, _ := evalTrimmedString(bp, src)
	if proj == "" {
		logging.Warn("Skipping ML Diagnostics API check: validator %q could not resolve a non-empty \"project_id\".", testMLDiagnosticsApisName)
		return nil
	}
	return []mlDiagnosticsTarget{{projectID: proj, explicit: true}}
}

func collectMLDiagnosticsTargets(bp config.Blueprint, inputs config.Dict) []mlDiagnosticsTarget {
	if isValidatorExplicit(bp, testMLDiagnosticsApisName) {
		return resolveExplicitMLDiagnosticsTarget(bp, inputs)
	}
	defaultSrc := bp.Vars.Get("project_id")
	if inputs.Has("project_id") {
		defaultSrc = inputs.Get("project_id")
	}
	defaultProj, _ := evalTrimmedString(bp, defaultSrc)
	indexByProject := map[string]int{}
	var targets []mlDiagnosticsTarget
	bp.WalkModulesSafe(func(_ config.ModulePath, m *config.Module) {
		managed := isMLDiagnosticsFlagOn(bp, m.Settings.Get(mlDiagnosticsSetting))
		daemon := isMLDiagnosticsFlagOn(bp, m.Settings.Get(mlDiagnosticsDaemonSetting))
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
		targets = append(targets, mlDiagnosticsTarget{projectID: proj, hasManaged: managed, hasDaemon: daemon})
	})
	return targets
}

func disabledMLDiagnosticsAPIs(services []*serviceusage.GoogleApiServiceusageV1Service, required []string) []string {
	states := make(map[string]string, len(services))
	for _, svc := range services {
		if svc == nil {
			continue
		}
		name := svc.Name
		if svc.Config != nil && svc.Config.Name != "" {
			name = svc.Config.Name
		} else if _, after, ok := strings.Cut(svc.Name, "/services/"); ok {
			name = after
		}
		if name != "" {
			states[name] = svc.State
		}
	}
	var disabled []string
	for _, api := range required {
		if state, ok := states[api]; ok && state != "ENABLED" {
			disabled = append(disabled, api)
		}
	}
	return disabled
}

func safeAPIErrorDetail(gerr *googleapi.Error) string {
	for _, d := range gerr.Details {
		m, ok := d.(map[string]any)
		if !ok {
			continue
		}
		reason, ok := m["reason"].(string)
		if !ok || reason == "" {
			continue
		}
		if meta, ok := m["metadata"].(map[string]any); ok {
			if svcs := meta["services"]; svcs != nil && fmt.Sprint(svcs) != "" {
				return fmt.Sprintf(" (%s: %v)", reason, svcs)
			}
		}
		return " (" + reason + ")"
	}
	return ""
}

func warnServiceUsageError(projectID string, err error) {
	var gerr *googleapi.Error
	if errors.As(err, &gerr) && gerr != nil {
		lower := strings.ToLower(gerr.Message)
		isSoft := gerr.Code == 403 || (gerr.Code == 400 && (strings.Contains(lower, "not enabled") || strings.Contains(lower, "not been used")))
		if isSoft {
			logging.Warn("Skipping ML Diagnostics API check for project %q (HTTP %d%s): ensure Service Usage API is enabled and your identity has serviceusage.services.get and serviceusage.services.use permissions.", projectID, gerr.Code, safeAPIErrorDetail(gerr))
			return
		}
	}
	logging.Warn("Skipping ML Diagnostics API check for project %q: unable to query Service Usage API: %v", projectID, err)
}

func checkMLDiagnosticsAPIsForProject(target mlDiagnosticsTarget) {
	ctx, cancel := context.WithTimeout(context.Background(), mlDiagnosticsAPITimeout)
	defer cancel()

	s, err := newMLDiagServiceUsage(ctx, target.projectID)
	if err != nil {
		logging.Warn("Skipping ML Diagnostics API check for project %q: unable to initialize Service Usage client: %v", target.projectID, err)
		return
	}
	required := target.requiredAPIs()
	prefix := "projects/" + target.projectID
	names := make([]string, len(required))
	for i, api := range required {
		names[i] = prefix + "/services/" + api
	}
	resp, err := s.Services.BatchGet(prefix).Names(names...).Context(ctx).Do()
	if err != nil {
		warnServiceUsageError(target.projectID, err)
		return
	}
	disabled := disabledMLDiagnosticsAPIs(resp.Services, required)
	if len(disabled) == 0 {
		return
	}
	subject, optOut := target.warningCopy(disabled)
	logging.Warn(
		"The following required API(s) for %s are not enabled in project %q: %s. "+
			"Deployment will continue, though ML Diagnostics features will not work until these APIs are enabled. "+
			"Enable them with:\n  gcloud services enable %s --project=%s\n%s",
		subject, target.projectID, strings.Join(disabled, ", "), strings.Join(disabled, " "), target.projectID, optOut,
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
