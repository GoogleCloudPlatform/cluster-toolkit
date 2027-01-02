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

package config

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/modulereader"
	"hpc-toolkit/pkg/sourcereader"

	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
	"golang.org/x/exp/maps"
)

const (
	blueprintLabel        = "ghpc_blueprint"
	deploymentLabel       = "ghpc_deployment"
	aiAssistedLabel       = "ghpc_ai_assisted"
	GoogleProviderVersion = ">= 6.9.0, <= 8.12.0"
)

var validLabelValueRegex = regexp.MustCompile("[^a-z0-9_-]")

var autoInjectedGlobals = map[string]bool{
	"project_id":      true,
	"deployment_name": true,
	"region":          true,
	"zone":            true,
	"labels":          true,
}

var genericOutputNames = map[string]bool{
	"capacity_gb":      true,
	"gcp_service_list": true,
	"id":               true,
	"instance_name":    true,
	"mode":             true,
	"name":             true,
	"self_link":        true,
	"type":             true,
}

var integrationInputNames = map[string]bool{
	"network_storage":           true,
	"partitions":                true,
	"nodeset":                   true,
	"nodeset_dyn":               true,
	"login_nodes":               true,
	"runners":                   true,
	"startup_script":            true,
	"compute_startup_script":    true,
	"controller_startup_script": true,
}

// IsAutoInjectedGlobal reports whether name is a top-level deployment variable
// automatically injected into modules by gcluster.
func IsAutoInjectedGlobal(name string) bool {
	return autoInjectedGlobals[name]
}

// IsGenericOutputName reports whether name is too generic for name-based
// output-to-input module wiring suggestions.
func IsGenericOutputName(name string) bool {
	return genericOutputNames[name]
}

// IsIntegrationInputName reports whether name is a common optional module
// integration input wired via `use:` in Cluster Toolkit blueprints.
func IsIntegrationInputName(name string) bool {
	return integrationInputNames[name]
}

func validateModuleInputs(mp ModulePath, m Module, bp Blueprint) error {
	mi := m.InfoOrDie()
	errs := Errors{}
	for _, input := range mi.Inputs {
		ip := mp.Settings.Dot(input.Name)

		if !m.Settings.Has(input.Name) {
			if input.Required {
				errs.At(ip,
					HintError{
						Err:  fmt.Errorf("a required setting %q is missing from a module %q", input.Name, m.ID),
						Hint: buildMissingInputHint(input, m, bp)})
			}
			continue
		}

		errs.At(ip, checkInputValueMatchesType(m.Settings.Get(input.Name), input, bp))
	}
	return errs.OrNil()
}

func buildMissingInputHint(input modulereader.VarInfo, m Module, bp Blueprint) string {
	base := fmt.Sprintf("%q description: %s", input.Name, input.Description)
	useHint := missingInputUseHint(input.Name, m, bp)
	if useHint == "" {
		return base
	}
	if strings.HasSuffix(base, "\n") {
		return base + useHint
	}
	return base + " " + useHint
}

func missingInputUseHint(inputName string, m Module, bp Blueprint) string {
	if autoInjectedGlobals[inputName] || genericOutputNames[inputName] {
		return ""
	}
	if candIDs := findBlueprintProviders(inputName, m, bp); len(candIDs) > 0 {
		return formatBlueprintProvidersHint(candIDs, m)
	}
	if sources := findEmbeddedProviders(inputName, m, bp); len(sources) > 0 {
		return formatEmbeddedProvidersHint(sources, m)
	}
	return ""
}

// IsTrueProviderOutput reports whether outputName is a non-generic, non-global
// output of info that originates from the module rather than echoing an input
// (allowing root providers with no required non-global inputs to expose
// optional name-override outputs).
func IsTrueProviderOutput(info modulereader.ModuleInfo, outputName string) bool {
	if autoInjectedGlobals[outputName] || genericOutputNames[outputName] {
		return false
	}
	if !slices.ContainsFunc(info.Outputs, func(o modulereader.OutputInfo) bool { return o.Name == outputName }) {
		return false
	}
	allInputs, hasRequiredNonGlobalInputs := analyzeModuleInputs(info)
	if !allInputs[outputName] {
		return true
	}
	return !hasRequiredNonGlobalInputs && !integrationInputNames[outputName]
}

func analyzeModuleInputs(info modulereader.ModuleInfo) (map[string]bool, bool) {
	allInputs := make(map[string]bool, len(info.Inputs))
	injectedID := info.Metadata.Ghpc.InjectModuleId
	hasRequiredNonGlobal := false
	for _, in := range info.Inputs {
		allInputs[in.Name] = true
		if in.Required && !autoInjectedGlobals[in.Name] && in.Name != injectedID {
			hasRequiredNonGlobal = true
		}
	}
	return allInputs, hasRequiredNonGlobal
}

func findBlueprintProviders(inputName string, m Module, bp Blueprint) []string {
	var candidates []string
	seen := make(map[ModuleID]bool)
	for _, g := range eligibleCandidateGroups(bp, m) {
		for _, cand := range g.Modules {
			if seen[cand.ID] || !isBlueprintCandidateProvider(cand, m, inputName, bp) {
				continue
			}
			seen[cand.ID] = true
			candidates = append(candidates, string(cand.ID))
		}
	}
	return candidates
}

func eligibleCandidateGroups(bp Blueprint, m Module) []Group {
	idx := slices.IndexFunc(bp.Groups, func(g Group) bool { return g.ModuleIndex(m.ID) != -1 })
	if idx < 0 {
		return bp.Groups
	}
	if m.Kind == PackerKind {
		return bp.Groups[:idx]
	}
	return bp.Groups[:idx+1]
}

func isBlueprintCandidateProvider(cand Module, consumer Module, inputName string, bp Blueprint) bool {
	if cand.ID == "" || cand.ID == consumer.ID || cand.Kind == PackerKind {
		return false
	}
	if slices.Contains(consumer.Use, cand.ID) {
		return false
	}
	candInfo, err := cand.Info()
	if err != nil {
		return false
	}
	return IsTrueProviderOutput(candInfo, inputName) && !violatesConsumerExclusiveRules(candInfo, consumer, bp)
}

func violatesConsumerExclusiveRules(candInfo modulereader.ModuleInfo, consumer Module, bp Blueprint) bool {
	consumerInfo, err := consumer.Info()
	if err != nil || len(consumerInfo.Metadata.Ghpc.Validators) == 0 {
		return false
	}
	consumerInputs := make(map[string]bool, len(consumerInfo.Inputs))
	for _, in := range consumerInfo.Inputs {
		if in.Name != "labels" {
			consumerInputs[in.Name] = true
		}
	}
	candOutputs := make(map[string]bool, len(candInfo.Outputs))
	for _, out := range candInfo.Outputs {
		candOutputs[out.Name] = true
	}
	for _, rule := range consumerInfo.Metadata.Ghpc.Validators {
		if rule.Validator == "exclusive" && ruleViolatesExclusive(rule, consumer, bp, consumerInputs, candOutputs) {
			return true
		}
	}
	return false
}

func ruleViolatesExclusive(rule modulereader.ValidationRule, consumer Module, bp Blueprint, consumerInputs, candOutputs map[string]bool) bool {
	alreadySetCount := 0
	newlyInjectedCount := 0
	for _, varName := range extractRuleVars(rule.Inputs["vars"]) {
		if isConsumerSettingSet(consumer, bp, varName) {
			alreadySetCount++
		} else if consumerInputs[varName] && candOutputs[varName] {
			newlyInjectedCount++
		}
	}
	return newlyInjectedCount > 0 && (alreadySetCount+newlyInjectedCount) > 1
}

func extractRuleVars(v interface{}) []string {
	switch vv := v.(type) {
	case []string:
		return vv
	case []interface{}:
		out := make([]string, 0, len(vv))
		for _, e := range vv {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case string:
		return []string{vv}
	default:
		return nil
	}
}

func isConsumerSettingSet(consumer Module, bp Blueprint, varName string) bool {
	val, found := getNestedSetting(consumer.Settings, bp, varName)
	if !found {
		val, found = getNestedSetting(bp.Vars, bp, varName)
	}
	if !found || val == cty.NilVal {
		return false
	}
	if evaled, err := bp.Eval(val); err == nil {
		val = evaled
	}
	return IsValueSet(val)
}

func getNestedSetting(d Dict, bp Blueprint, path string) (cty.Value, bool) {
	if path == "" {
		return cty.NilVal, false
	}
	parts := strings.Split(path, ".")
	if !d.Has(parts[0]) {
		return cty.NilVal, false
	}
	curr := d.Get(parts[0])
	for _, part := range parts[1:] {
		next, ok := stepNestedSetting(curr, bp, part)
		if !ok {
			return cty.NilVal, false
		}
		curr = next
	}
	return curr, true
}

func stepNestedSetting(curr cty.Value, bp Blueprint, key string) (cty.Value, bool) {
	if evaled, err := bp.Eval(curr); err == nil {
		curr = evaled
	}
	if curr == cty.NilVal || !curr.IsKnown() || curr.IsNull() {
		return cty.NilVal, false
	}
	curr, _ = curr.Unmark()
	if curr.Type().IsObjectType() && curr.Type().HasAttribute(key) {
		return curr.GetAttr(key), true
	}
	if curr.Type().IsMapType() && curr.HasIndex(cty.StringVal(key)).True() {
		return curr.Index(cty.StringVal(key)), true
	}
	return cty.NilVal, false
}

// IsValueSet reports whether a cty.Value is considered active ("set") using
// value truthiness rather than key presence. It returns true when val is
// non-null, known (or an expression/use reference), and holds a non-zero number
// (positive or negative), non-empty string, true boolean, non-empty collection,
// or object with at least one recursively set attribute.
//
// Zero and falsy values (0, "", false, empty collections, and objects with no
// set attributes) intentionally return false so explicitly disabled settings
// (such as spot: false or count: 0) do not trigger exclusive or conditional
// conflicts.
func IsValueSet(val cty.Value) bool {
	if val == cty.NilVal || val.IsNull() {
		return false
	}
	if !val.IsKnown() {
		_, isExpr := IsExpressionValue(val)
		return isExpr || len(IsProductOfModuleUse(val)) > 0
	}
	val, _ = val.Unmark()
	switch val.Type() {
	case cty.String:
		return val.AsString() != ""
	case cty.Number:
		return val.AsBigFloat().Sign() != 0
	case cty.Bool:
		return val.True()
	default:
		if val.Type().IsObjectType() {
			for attr := range val.Type().AttributeTypes() {
				if IsValueSet(val.GetAttr(attr)) {
					return true
				}
			}
			return false
		}
		return val.LengthInt() > 0
	}
}

func formatBlueprintProvidersHint(candIDs []string, m Module) string {
	if len(candIDs) == 1 {
		return fmt.Sprintf(
			"Consider adding module %q to the \"use\" list of module %q (e.g. use: %s).",
			candIDs[0], m.ID, formatUseListExample(m.Use, candIDs[0]))
	}
	return fmt.Sprintf(
		"Consider adding one of modules %s to the \"use\" list of module %q (e.g. use: %s).",
		formatQuotedList(candIDs), m.ID, formatUseListExample(m.Use, candIDs[0]))
}

func formatUseListExample(existing ModuleIDs, addID string) string {
	parts := make([]string, 0, len(existing)+1)
	for _, id := range existing {
		parts = append(parts, string(id))
	}
	parts = append(parts, addID)
	return "[" + strings.Join(parts, ", ") + "]"
}

func formatQuotedList(items []string) string {
	quoted := make([]string, len(items))
	for i, item := range items {
		quoted[i] = fmt.Sprintf("%q", item)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func findEmbeddedProviders(inputName string, consumer Module, bp Blueprint) []string {
	if sourcereader.ModuleFS == nil {
		return nil
	}
	var matches []string
	for _, root := range []string{"modules", "community/modules"} {
		catEntries, err := sourcereader.ModuleFS.ReadDir(root)
		if err != nil {
			continue
		}
		for _, catDir := range catEntries {
			if !catDir.IsDir() || catDir.Name() == "internal" {
				continue
			}
			catPath := path.Join(root, catDir.Name())
			matches = append(matches, scanEmbeddedCategoryProviders(catPath, inputName, consumer, bp)...)
		}
	}
	slices.Sort(matches)
	return matches
}

func scanEmbeddedCategoryProviders(catPath string, inputName string, consumer Module, bp Blueprint) []string {
	modEntries, err := sourcereader.ModuleFS.ReadDir(catPath)
	if err != nil {
		return nil
	}
	var matches []string
	for _, modDir := range modEntries {
		if !modDir.IsDir() {
			continue
		}
		modPath := path.Join(catPath, modDir.Name())
		if isEmbeddedProviderCandidate(modPath, inputName, consumer, bp) {
			matches = append(matches, modPath)
		}
	}
	return matches
}

func isEmbeddedProviderCandidate(modPath string, inputName string, consumer Module, bp Blueprint) bool {
	if isSameModuleSource(consumer.Source, modPath, bp) || !isEmbeddedTerraformModule(modPath) {
		return false
	}
	info, err := modulereader.GetModuleInfo(modPath, TerraformKind.String())
	if err != nil || info.Metadata.Ghpc.DeprecationDate != "" {
		return false
	}
	return IsTrueProviderOutput(info, inputName) && !violatesConsumerExclusiveRules(info, consumer, bp)
}

func isEmbeddedTerraformModule(modPath string) bool {
	files, err := sourcereader.ModuleFS.ReadDir(modPath)
	if err != nil {
		return false
	}
	hasTF := false
	for _, f := range files {
		if f.IsDir() {
			continue
		}
		if strings.HasSuffix(f.Name(), ".pkr.hcl") {
			return false
		}
		if strings.HasSuffix(f.Name(), ".tf") {
			hasTF = true
		}
	}
	return hasTF
}

func isSameModuleSource(consumerSource string, modPath string, bp Blueprint) bool {
	clean := strings.TrimPrefix(sourcereader.ToSlash(consumerSource), "./")
	return clean == modPath || clean == strings.TrimPrefix(sourcereader.ToSlash(bp.transformSource(modPath)), "./")
}

func formatEmbeddedProvidersHint(sources []string, m Module) string {
	groupPlacement := "an earlier or same deployment group"
	if m.Kind == PackerKind {
		groupPlacement = "an earlier deployment group"
	}
	useSuffix := ""
	if len(m.Use) > 0 {
		useSuffix = fmt.Sprintf(" (e.g. use: %s)", formatUseListExample(m.Use, "<new_module_id>"))
	}
	if len(sources) == 1 {
		return fmt.Sprintf(
			"Module source %q provides this output; add it to %s and reference its id in the \"use\" list of module %q%s.",
			sources[0], groupPlacement, m.ID, useSuffix)
	}
	return fmt.Sprintf(
		"Module sources %s provide this output; add one to %s and reference its id in the \"use\" list of module %q%s.",
		formatQuotedList(sources), groupPlacement, m.ID, useSuffix)
}

func attemptEvalModuleInput(val cty.Value, bp Blueprint) (cty.Value, bool) {
	v, err := bp.Eval(val)
	// there could be a legitimate reasons for it.
	// e.g. use of modules output or unsupported (by gcluster) functions
	// TODO:
	// * substitute module outputs with an UnknownValue
	// * skip if uses functions with side-effects, e.g. `file`
	// * add implementation of all pure terraform functions
	// * add positive selection for eval-errors to bubble up
	return v, err == nil
}

func checkInputValueMatchesType(val cty.Value, input modulereader.VarInfo, bp Blueprint) (err error) {
	// cty does panic on some edge cases, e.g. (cty.NilVal)
	// we don't anticipate any of those, but just in case, catch panic and return as error
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic during type conversion for %q: %v", input.Name, r)
		}
	}()
	v, ok := attemptEvalModuleInput(val, bp)
	if !ok || input.Type == cty.NilType {
		return nil // skip, can do nothing
	}
	if _, convErr := convert.Convert(v, input.Type); convErr != nil {
		return fmt.Errorf("unsuitable value for %q: %w", input.Name, convErr)
	}
	return nil
}

func validateModulesAreUsed(bp Blueprint) error {
	used := map[ModuleID]bool{}
	bp.WalkModulesSafe(func(_ ModulePath, m *Module) {
		for ref := range valueReferences(m.Settings.AsObject()) {
			used[ref.Module] = true
		}
	})

	errs := Errors{}
	bp.WalkModulesSafe(func(p ModulePath, m *Module) {
		if m.InfoOrDie().Metadata.Ghpc.HasToBeUsed && !used[m.ID] {
			errs.At(p.ID, HintError{
				"you need to add it to the `use`-block of downstream modules",
				fmt.Errorf("module %q was not used", m.ID)})
		}
	})
	return errs.OrNil()
}

func (bp *Blueprint) expandVars() error {
	if err := validateVars(*bp); err != nil {
		return err
	}
	bp.expandGlobalLabels()
	return nil
}

func (bp *Blueprint) substituteModuleSources() {
	bp.WalkModulesSafe(func(_ ModulePath, m *Module) {
		m.Source = bp.transformSource(m.Source)
	})
}

func (bp Blueprint) transformSource(s string) string {
	if sourcereader.IsEmbeddedPath(s) && bp.ToolkitModulesURL != "" && bp.ToolkitModulesVersion != "" {
		return fmt.Sprintf("%s//%s?ref=%s&depth=1", bp.ToolkitModulesURL, s, bp.ToolkitModulesVersion)
	}
	return s
}

func (bp *Blueprint) expandGroups() error {
	bp.addKindToModules()
	bp.substituteModuleSources()
	if err := checkModulesAndGroups(*bp); err != nil {
		return err
	}
	if err := bp.resolveReservationSubblocks(); err != nil {
		return err
	}

	var errs Errors
	for ig := range bp.Groups {
		errs.Add(bp.expandGroup(Root.Groups.At(ig), &bp.Groups[ig]))
	}

	if errs.Any() {
		return errs
	}

	bp.deduplicateDranetTemplates()

	// Following actions depend on whole blueprint being expanded
	// run it after all groups are expanded
	if err := validateModulesAreUsed(*bp); err != nil {
		return err
	}
	bp.populateOutputs()
	return nil
}

func (bp Blueprint) expandGroup(gp groupPath, g *Group) error {
	var errs Errors
	bp.expandBackend(g)
	if g.Kind() == TerraformKind {
		bp.expandProviders(g)
	}
	for im := range g.Modules {
		errs.Add(bp.expandModule(gp.Modules.At(im), &g.Modules[im]))
	}
	return errs.OrNil()
}

func (bp Blueprint) expandModule(mp ModulePath, m *Module) error {
	bp.applyUseModules(m)
	bp.applyGlobalVarsInModule(m)
	if err := expandHardwareSettings(bp, m); err != nil {
		return err
	}
	expandWorkloadPolicy(bp, m)

	// Inject machine_configs if supported by the module
	for _, input := range m.InfoOrDie().Inputs {
		if input.Name == "machine_configs" {
			cfgJson, err := getMachineConfigJSON(m, bp)
			if err != nil {
				return err
			}
			m.Settings = m.Settings.With("machine_configs", cty.StringVal(cfgJson))
			break
		}
	}

	if err := ExpandClusterAutoscaling(bp, m); err != nil {
		return err
	}
	return validateModuleInputs(mp, *m, bp)
}

func (bp Blueprint) expandBackend(grp *Group) {
	// 1. DEFAULT: use TerraformBackend configuration (if supplied)
	// 2. If top-level TerraformBackendDefaults is defined, insert that
	//    backend into resource groups which have no explicit
	//    TerraformBackend
	// 3. In all cases, add a prefix for GCS backends if one is not defined
	defaults := bp.TerraformBackendDefaults
	if defaults.Type == "" {
		return
	}

	be := &grp.TerraformBackend
	if be.Type == "" {
		(*be) = defaults
	}

	if be.Type == "gcs" && !be.Configuration.Has("prefix") {
		prefix := MustParseExpression(
			fmt.Sprintf(`"%s/${var.deployment_name}/%s"`, bp.BlueprintName, grp.Name))
		be.Configuration = be.Configuration.With("prefix", prefix.AsValue())
	}
}

func getDefaultGoogleProviders(bp Blueprint) map[string]TerraformProvider {
	gglConf := Dict{}
	for s, v := range map[string]string{
		"project": "project_id",
		"region":  "region",
		"zone":    "zone"} {
		if bp.Vars.Has(v) {
			gglConf = gglConf.With(s, GlobalRef(v).AsValue())
		}
	}
	return map[string]TerraformProvider{
		"google": {
			Source:        "hashicorp/google",
			Version:       GoogleProviderVersion,
			Configuration: gglConf},
		"google-beta": {
			Source:        "hashicorp/google-beta",
			Version:       GoogleProviderVersion,
			Configuration: gglConf}}
}

func (bp Blueprint) expandProviders(grp *Group) {
	// 1. DEFAULT: use TerraformProviders provider dictionary (if supplied)
	// 2. If top-level TerraformProviders is defined, insert that
	//    provider dictionary into resource groups which have no explicit
	//    TerraformProviders
	defaults := bp.TerraformProviders
	pv := &grp.TerraformProviders
	if defaults == nil {
		defaults = getDefaultGoogleProviders(bp)
	}
	if (*pv) == nil {
		(*pv) = maps.Clone(defaults)
	}
}

func getModuleInputMap(inputs []modulereader.VarInfo) map[string]cty.Type {
	modInputs := make(map[string]cty.Type)
	for _, input := range inputs {
		modInputs[input.Name] = input.Type
	}
	return modInputs
}

// initialize a Toolkit setting that corresponds to a module input of type list
// create new list if unset, append if already set, error if value not a list
func (mod *Module) addListValue(setting string, values ...cty.Value) {
	args := slices.Clone(values)
	mods := map[ModuleID]bool{}
	for _, v := range values {
		for _, m := range IsProductOfModuleUse(v) {
			mods[m] = true
		}
	}

	if mod.Settings.Has(setting) {
		cur := mod.Settings.Get(setting)
		for _, m := range IsProductOfModuleUse(cur) {
			mods[m] = true
		}
		args = append(args, cur)
	}

	exp := FunctionCallExpression("flatten", cty.TupleVal(args))
	val := AsProductOfModuleUse(exp.AsValue(), maps.Keys(mods)...)
	mod.Settings = mod.Settings.With(setting, val)
}

// useModule matches input variables in a "using" module to output values
// from "used" modules, applied in order of precedence. New input variables
// are added to the using
// module as Toolkit variable references (in same format as a blueprint). If
// the input variable already has a setting, it is ignored, unless the value is
// a list, in which case output values are appended and flattened using HCL.
//
//	mod: "using" module as defined above
//	usedModules: "used" modules as defined above
func useModule(mod *Module, usedModules ...Module) {
	if len(usedModules) == 0 {
		return
	}
	modInputsMap := getModuleInputMap(mod.InfoOrDie().Inputs)
	pendingLists := map[string][]cty.Value{}

	for _, use := range usedModules {
		for _, useOutput := range use.InfoOrDie().Outputs {
			setting := useOutput.Name

			// Skip settings that do not have matching module inputs
			inputType, ok := modInputsMap[setting]
			if !ok || setting == "labels" { // also do not "use" module labels
				continue
			}

			alreadySet := mod.Settings.Has(setting)
			if alreadySet && len(IsProductOfModuleUse(mod.Settings.Get(setting))) == 0 {
				continue // set explicitly, skip
			}

			// skip settings that are not of list type, but already have a value
			// these were probably added by a previous call to this function
			isList := inputType.IsListType()
			if alreadySet && !isList {
				continue
			}

			v := AsProductOfModuleUse(ModuleRef(use.ID, setting).AsValue(), use.ID)

			if !isList {
				mod.Settings = mod.Settings.With(setting, v)
			} else {
				pendingLists[setting] = append(pendingLists[setting], v)
			}
		}
	}

	for setting, vals := range pendingLists {
		// the last used module goes first, same as when the modules are applied one by one
		slices.Reverse(vals)
		mod.addListValue(setting, vals...)
	}
}

// applyUseModules applies variables from modules listed in the "use" field
// when/if applicable
func (bp Blueprint) applyUseModules(m *Module) error {
	if len(m.Use) == 0 {
		return nil
	}
	usedMods := make([]Module, 0, len(m.Use))
	for _, u := range m.Use {
		used, err := bp.Module(u)
		if err != nil { // should never happen
			panic(err)
		}
		usedMods = append(usedMods, *used)
	}
	useModule(m, usedMods...)
	return nil
}

// expandGlobalLabels sets defaults for labels based on other variables.
func (bp *Blueprint) expandGlobalLabels() {
	defaultsMap := map[string]cty.Value{
		blueprintLabel:  cty.StringVal(bp.BlueprintName),
		deploymentLabel: GlobalRef("deployment_name").AsValue(),
	}
	if bp.AddCreatorLabel {
		creator := strings.ToLower(bp.CreatorUsername)
		creator = validLabelValueRegex.ReplaceAllString(creator, "_")
		if len(creator) > 63 {
			creator = creator[:63]
		}
		defaultsMap["ghpc_creator"] = cty.StringVal(creator)
	}
	if bp.AIAssisted {
		defaultsMap[aiAssistedLabel] = cty.StringVal("true")
	}
	defaults := cty.ObjectVal(defaultsMap)

	labels := "labels"
	var gl cty.Value
	if !bp.Vars.Has(labels) {
		gl = defaults
	} else {
		gl = FunctionCallExpression("merge", defaults, bp.Vars.Get(labels)).AsValue()
	}
	bp.Vars = bp.Vars.With(labels, gl)
}

func combineModuleLabels(mod Module) cty.Value {
	ref := GlobalRef("labels").AsValue()
	set := mod.Settings.Get("labels")

	if !set.IsNull() {
		// = merge(vars.labels, {...labels_from_settings...})
		return FunctionCallExpression("merge", ref, set).AsValue()

	}
	return ref // = vars.labels
}

func (bp Blueprint) applyGlobalVarsInModule(mod *Module) {
	mi := mod.InfoOrDie()
	for _, input := range mi.Inputs {
		if input.Name == "labels" && bp.Vars.Has("labels") {
			// labels are special case, always make use of global labels
			mod.Settings = mod.Settings.With("labels", combineModuleLabels(*mod))
		}

		// Module setting exists? Nothing more needs to be done.
		if mod.Settings.Has(input.Name) {
			continue
		}

		// If it's not set, is there a global we can use?
		if bp.Vars.Has(input.Name) {
			mod.Settings = mod.Settings.With(input.Name, GlobalRef(input.Name).AsValue())
			continue
		}

		if input.Name == mi.Metadata.Ghpc.InjectModuleId {
			mod.Settings = mod.Settings.With(input.Name, cty.StringVal(string(mod.ID)))
		}
	}
}

// AutomaticOutputName generates unique deployment-group-level output names
func AutomaticOutputName(outputName string, moduleID ModuleID) string {
	return outputName + "_" + string(moduleID)
}

// Checks validity of reference to a module:
// * module exists;
// * module is not a Packer module;
// * module is not in a later deployment group.
func validateModuleReference(bp Blueprint, from Module, toID ModuleID) error {
	to, err := bp.Module(toID)
	if err != nil {
		mods := []string{}
		bp.WalkModulesSafe(func(_ ModulePath, m *Module) {
			mods = append(mods, string(m.ID))
		})
		return HintSpelling(string(toID), mods, err)
	}

	if to.Kind == PackerKind {
		return fmt.Errorf("packer modules cannot be used by other modules: %s", to.ID)
	}

	fg := bp.ModuleGroupOrDie(from.ID)
	tg := bp.ModuleGroupOrDie(to.ID)
	fgi := slices.IndexFunc(bp.Groups, func(g Group) bool { return g.Name == fg.Name })
	tgi := slices.IndexFunc(bp.Groups, func(g Group) bool { return g.Name == tg.Name })
	if tgi > fgi {
		return fmt.Errorf("%s: %s is in a later group", errMsgIntergroupOrder, to.ID)
	}
	return nil
}

// Checks validity of reference to a module output:
// * reference to an existing global variable;
// * reference to a module is valid;
// * referenced module output exists.
func validateModuleSettingReference(bp Blueprint, mod Module, r Reference) error {
	// simplest case to evaluate is a deployment variable's existence
	if r.GlobalVar {
		if !bp.Vars.Has(r.Name) {
			err := fmt.Errorf("module %q references unknown global variable %q", mod.ID, r.Name)
			return HintSpelling(r.Name, bp.Vars.Keys(), err)
		}
		return nil
	}

	if err := validateModuleReference(bp, mod, r.Module); err != nil {
		var unkModErr UnknownModuleError
		if errors.As(err, &unkModErr) {
			hints := []string{"vars"}
			bp.WalkModulesSafe(func(_ ModulePath, m *Module) {
				hints = append(hints, string(m.ID))
			})
			return HintSpelling(string(unkModErr.ID), hints, unkModErr)
		}
		return err
	}
	tm, _ := bp.Module(r.Module) // Shouldn't error if validateModuleReference didn't
	mi, err := modulereader.GetModuleInfo(tm.Source, tm.Kind.String())
	if err != nil {
		return err
	}

	outputs := []string{}
	for _, o := range mi.Outputs {
		outputs = append(outputs, o.Name)
	}

	if !slices.Contains(outputs, r.Name) {
		err := fmt.Errorf("module %q does not have output %q", tm.ID, r.Name)
		return HintSpelling(r.Name, outputs, err)
	}
	return nil
}

// FindAllIntergroupReferences finds all intergroup references within the group
func (g Group) FindAllIntergroupReferences(bp Blueprint) []Reference {
	igcRefs := map[Reference]bool{}
	for _, mod := range g.Modules {
		for _, ref := range FindIntergroupReferences(mod.Settings.AsObject(), mod, bp) {
			igcRefs[ref] = true
		}
	}
	return maps.Keys(igcRefs)
}

// FindIntergroupReferences finds all references to other groups used in the given value
func FindIntergroupReferences(v cty.Value, mod Module, bp Blueprint) []Reference {
	g := bp.ModuleGroupOrDie(mod.ID)
	res := []Reference{}
	for r := range valueReferences(v) {
		if !r.GlobalVar && bp.ModuleGroupOrDie(r.Module).Name != g.Name {
			res = append(res, r)
		}
	}
	return res
}

// propagate module output sensitivity (upgrading false to true) and add
// intergroup references to source Module.Outputs
func (bp *Blueprint) populateOutputs() {
	refs := map[Reference]bool{}
	bp.WalkModulesSafe(func(_ ModulePath, m *Module) {
		rs := FindIntergroupReferences(m.Settings.AsObject(), *m, *bp)
		for _, r := range rs {
			refs[r] = true
		}
	})

	bp.WalkModulesSafe(func(_ ModulePath, m *Module) {
		if len(m.Outputs) > 0 {
			modOutputs := m.InfoOrDie().GetOutputsAsMap()
			for i := range m.Outputs {
				if modOutputs[m.Outputs[i].Name].Sensitive {
					m.Outputs[i].Sensitive = true
				}
			}
		}
		for r := range refs {
			if r.Module != m.ID {
				continue // find IGC references pointing to this module
			}
			if slices.ContainsFunc(m.Outputs, func(o modulereader.OutputInfo) bool { return o.Name == r.Name }) {
				continue // output is already registered
			}
			m.Outputs = append(m.Outputs, modulereader.OutputInfo{
				Name:        r.Name,
				Description: "Automatically-generated output exported for use by later deployment groups",
				Sensitive:   true,
			})

		}
	})
}

// OutputNames returns the group-level output names constructed from module ID
// and module-level output name; by construction, all elements are unique
func (dg Group) OutputNames() []string {
	outputs := []string{}
	for _, mod := range dg.Modules {
		for _, output := range mod.Outputs {
			outputs = append(outputs, AutomaticOutputName(output.Name, mod.ID))
		}
	}
	return outputs
}

// OutputNamesByGroup returns the outputs from prior groups that match input
// names for this group as a map
func OutputNamesByGroup(g Group, bp Blueprint) (map[GroupName][]string, error) {
	refs := g.FindAllIntergroupReferences(bp)
	inputs := make([]string, len(refs))
	for i, ref := range refs {
		inputs[i] = AutomaticOutputName(ref.Name, ref.Module)
	}

	i := bp.GroupIndex(g.Name)
	if i == -1 {
		return nil, fmt.Errorf("group %s not found in blueprint", g.Name)
	}

	res := make(map[GroupName][]string)
	for _, pg := range bp.Groups[:i] {
		res[pg.Name] = intersection(inputs, pg.OutputNames())
	}
	return res, nil
}

// return sorted list of elements common to s1 and s2
func intersection(s1 []string, s2 []string) []string {
	first := make(map[string]bool)

	for _, v := range s1 {
		first[v] = true
	}

	both := map[string]bool{}
	for _, v := range s2 {
		if first[v] {
			both[v] = true
		}
	}
	is := maps.Keys(both)
	slices.Sort(is)
	return is
}

func isGKENodePool(m *Module) bool {
	path := strings.Split(m.Source, "?")[0]
	return strings.HasSuffix(path, "modules/compute/gke-node-pool")
}

func (bp *Blueprint) getEnableDranet(m *Module) bool {
	if !m.Settings.Has("enable_dranet") {
		return false
	}
	val, err := bp.Eval(m.Settings.Get("enable_dranet"))
	return err == nil && val.Type() == cty.Bool && val.True()
}

func (bp *Blueprint) getMachineType(m *Module) string {
	if !m.Settings.Has("machine_type") {
		return ""
	}
	val, err := bp.Eval(m.Settings.Get("machine_type"))
	if err == nil && val.Type() == cty.String {
		return val.AsString()
	}
	return ""
}

// Keep in sync with local.is_mellanox_rdma_machine in modules/compute/gke-node-pool/main.tf.
func isMellanoxRdmaMachine(machineType string) bool {
	return strings.HasPrefix(machineType, "a3-ultragpu-") ||
		strings.HasPrefix(machineType, "a4-") ||
		strings.HasPrefix(machineType, "a4x-") ||
		strings.HasPrefix(machineType, "a5x-")
}

func (bp *Blueprint) getDeviceClassName(m *Module) string {
	if m.Settings.Has("dranet_device_class_name") {
		val, err := bp.Eval(m.Settings.Get("dranet_device_class_name"))
		if err == nil && val.Type() == cty.String {
			return val.AsString()
		}
	}

	// Auto-detect based on machine type if not explicitly set
	machineType := bp.getMachineType(m)
	if isMellanoxRdmaMachine(machineType) {
		return "mrdma.google.com"
	}
	return "netdev.google.com"
}

// isDranetTemplateOptedOut reports whether the module explicitly sets
// install_dranet_template: false, for example because the blueprint applies its
// own ResourceClaimTemplate for the device class.
func (bp *Blueprint) isDranetTemplateOptedOut(m *Module) bool {
	if !m.Settings.Has("install_dranet_template") {
		return false
	}
	val, err := bp.Eval(m.Settings.Get("install_dranet_template"))
	return err == nil && val.Type() == cty.Bool && val.False()
}

func (bp *Blueprint) deduplicateDranetTemplates() {
	installedTemplates := make(map[string]ModuleID)

	bp.WalkModulesSafe(func(_ ModulePath, m *Module) {
		if !isGKENodePool(m) {
			return
		}

		if !bp.getEnableDranet(m) {
			return
		}

		deviceClassName := bp.getDeviceClassName(m)

		// Respect an explicit opt-out: keep install_dranet_template = false and
		// don't make this module the installer for the device class.
		if bp.isDranetTemplateOptedOut(m) {
			logging.Info("DRANET: Module %s sets install_dranet_template: false; skipping ResourceClaimTemplate installation for class %s", m.ID, deviceClassName)
			return
		}

		// Check for duplicates
		if primaryModuleID, exists := installedTemplates[deviceClassName]; exists {
			// Duplicate found for this device class, disable installation
			m.Settings = m.Settings.With("install_dranet_template", cty.BoolVal(false))
			logging.Info("DRANET: Module %s will skip ResourceClaimTemplate installation for class %s (handled by %s)", m.ID, deviceClassName, primaryModuleID)
		} else {
			// First module for this device class, enable installation
			installedTemplates[deviceClassName] = m.ID
			m.Settings = m.Settings.With("install_dranet_template", cty.BoolVal(true))
		}
	})
}

func isResourcePolicy(m *Module) bool {
	path := strings.Split(m.Source, "?")[0]
	return strings.HasSuffix(path, "modules/compute/resource-policy")
}

// expandWorkloadPolicy automatically configures workload_policy.accelerator_topology_mode
// on modules/compute/resource-policy when GKE TPU dynamic slicing is configured in the blueprint
// and accelerator_topology_mode is not explicitly set by the user.
func expandWorkloadPolicy(bp Blueprint, m *Module) {
	if !isResourcePolicy(m) || !m.Settings.Has("workload_policy") || !bp.Vars.Has("enable_dynamic_slicing_for_tpus") {
		return
	}

	wpVal := m.Settings.Get("workload_policy")
	if !wpVal.IsKnown() || wpVal.IsNull() || !wpVal.Type().IsObjectType() {
		return
	}

	wpMap := wpVal.AsValueMap()
	if modeVal, ok := wpMap["accelerator_topology_mode"]; ok && !modeVal.IsNull() {
		return
	}
	if !isTPUTopologyWorkloadPolicy(bp, wpMap) {
		return
	}

	wpMap["accelerator_topology_mode"] = MustParseExpression(`(var.enable_dynamic_slicing_for_tpus) ? "PROVISION_ONLY" : null`).AsValue()
	m.Settings = m.Settings.With("workload_policy", cty.ObjectVal(wpMap))
}

func isTPUTopologyWorkloadPolicy(bp Blueprint, wpMap map[string]cty.Value) bool {
	topVal, hasTopology := wpMap["accelerator_topology"]
	if !hasTopology || topVal.IsNull() {
		return false
	}
	if ev, err := bp.Eval(topVal); err == nil && ev.IsKnown() && !ev.IsNull() && ev.Type() == cty.String {
		return strings.Count(strings.ToLower(ev.AsString()), "x") == 2
	}
	return true
}
