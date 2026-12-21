/**
 * Copyright 2026 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *      http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package shell

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/modulereader"
	"hpc-toolkit/pkg/modulewriter"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/terraform-exec/tfexec"
	tfjson "github.com/hashicorp/terraform-json"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/gocty"
)

// OutputFormat determines the format in which the errors are reported.
// Current supported format are text (default option) and JSON.
type OutputFormat uint

// Future option could be ProtoBuf
const (
	TextOutput OutputFormat = iota
	JsonOutput
)

// ApplyBehavior abstracts behaviors for making changes to cloud infrastructure
// when gcluster believes that they may be necessary
type ApplyBehavior uint

// 3 behaviors making changes: never, automatic, and explicit approval
const (
	NeverApply ApplyBehavior = iota
	AutomaticApply
	PromptBeforeApply
)

var (
	parallelismMu        sync.RWMutex
	terraformParallelism int
	warnedInvalidEnv     bool
)

// SetTerraformParallelism sets the global parallelism factor for Terraform operations
func SetTerraformParallelism(p int) {
	parallelismMu.Lock()
	defer parallelismMu.Unlock()
	terraformParallelism = p
	warnedInvalidEnv = false
}

func getGlobalParallelism() int {
	parallelismMu.RLock()
	defer parallelismMu.RUnlock()
	return terraformParallelism
}

// GetTerraformParallelism returns the parallelism factor to use.
// If set via SetTerraformParallelism (> 0), it returns that value.
// Otherwise, it checks GCLUSTER_TERRAFORM_PARALLELISM.
// If unset, 0, or invalid, it returns 0 (which defaults to Terraform's built-in default of 10).
func GetTerraformParallelism() int {
	if p := getGlobalParallelism(); p > 0 {
		return p
	}
	const env = "GCLUSTER_TERRAFORM_PARALLELISM"
	if val := os.Getenv(env); val != "" {
		n, err := strconv.Atoi(strings.TrimSpace(val))
		if err != nil || n < 0 {
			parallelismMu.Lock()
			if !warnedInvalidEnv {
				logging.Warn("Ignoring invalid %s value %q: must be a non-negative integer", env, val)
				warnedInvalidEnv = true
			}
			parallelismMu.Unlock()
			return 0
		}
		return n
	}
	return 0
}

type outputValue struct {
	Name      string
	Sensitive bool
	Type      cty.Type
	Value     cty.Value
}

func tfExecPath() (string, error) {
	path, err := exec.LookPath("terraform")
	if err != nil {
		return "", config.HintError{
			Hint: "must have a copy of terraform installed in PATH (obtain at https://terraform.io)",
			Err:  err}
	}
	return path, nil
}

// DefaultTerraformWaitDelay is the grace period after SIGINT for Terraform to
// flush state and release backend locks before forced termination.
const DefaultTerraformWaitDelay = 60 * time.Second

// runTF runs a terraform-exec call with per-subprocess signal interception
// (when WithGracefulSignals is set) and OS-appropriate context cancellation,
// normalizing cancellation errors before returning.
func runTF(ctx context.Context, fn func(context.Context) error) error {
	if ctx.Err() != nil {
		return NormalizeCancelErr(ctx, nil)
	}
	sigCtx, finishSig := withSubprocessSignalContext(ctx)
	defer func() { _ = finishSig(nil) }()
	tfCtx, stopTF := withTerraformExecContext(sigCtx)
	defer stopTF()
	return finishSig(fn(tfCtx))
}

// ShowState reads the current Terraform state with graceful signal handling.
func ShowState(ctx context.Context, tf TerraformCLI) (*tfjson.State, error) {
	var state *tfjson.State
	err := runTF(ctx, func(c context.Context) error {
		var showErr error
		state, showErr = tf.Show(c)
		return showErr
	})
	if err != nil {
		return nil, err
	}
	return state, nil
}

// ConfigureTerraform returns a Terraform object used to execute commands
func ConfigureTerraform(workingDir string) (*tfexec.Terraform, error) {
	path, err := tfExecPath()
	if err != nil {
		return nil, err
	}
	tf, err := tfexec.NewTerraform(workingDir, path)
	if err != nil {
		return nil, err
	}
	if runtime.GOOS != "windows" {
		if err := tf.SetWaitDelay(DefaultTerraformWaitDelay); err != nil {
			return nil, err
		}
	}
	return tf, nil
}

// this function executes a lightweight "terraform init" that is designed to
// test if the root module was previously initialized and is consistent with
// the current code; it will not download modules or configure backends, but it
// will download plugins (e.g. google provider) as needed; no reliable mechanism
// has been found (e.g. tfexec.PluginDir("/dev/null")) that avoids erroring on
// properly-initialized root modules
func needsInit(ctx context.Context, tf *tfexec.Terraform) (bool, error) {
	getOpt := tfexec.Get(false)
	backendOpt := tfexec.Backend(false)
	err := runTF(ctx, func(c context.Context) error {
		return tf.Init(c, getOpt, backendOpt)
	})
	if errors.Is(err, context.Canceled) {
		return false, err
	}
	return err != nil, nil
}

// InitModule initializes the Terraform working directory when needed, returning
// a HintError with actionable guidance on failure.
func InitModule(ctx context.Context, tf *tfexec.Terraform) error {
	if ctx.Err() != nil {
		return NormalizeCancelErr(ctx, nil)
	}
	initNeeded, err := needsInit(ctx, tf)
	if err != nil {
		return err
	}
	if initNeeded {
		logging.Info("Initializing deployment group %s", tf.WorkingDir())
		err = runTF(ctx, func(c context.Context) error {
			return tf.Init(c)
		})
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	if err != nil {
		if strings.Contains(err.Error(), "git must be available") {
			return config.HintError{
				Hint: "Git is required to fetch remote modules. Please install git via your OS package manager (e.g., `apt install git` or `brew install git`).",
				Err:  err,
			}
		}
		return config.HintError{
			Hint: fmt.Sprintf("initialization of deployment group %s failed; manually resolve errors", tf.WorkingDir()),
			Err:  err}
	}

	return nil
}

func outputModule(ctx context.Context, tf *tfexec.Terraform) (map[string]cty.Value, error) {
	logging.Info("Collecting terraform outputs from %s", tf.WorkingDir())
	var output map[string]tfexec.OutputMeta
	err := runTF(ctx, func(c context.Context) error {
		var outErr error
		output, outErr = tf.Output(c)
		return outErr
	})
	if errors.Is(err, context.Canceled) {
		return map[string]cty.Value{}, err
	}
	if err != nil {
		return map[string]cty.Value{}, config.HintError{
			Hint: fmt.Sprintf("collecting terraform outputs from deployment group %s failed; manually resolve errors", tf.WorkingDir()),
			Err:  err}
	}

	outputValues := make(map[string]cty.Value, len(output))
	for k, v := range output {
		ov := outputValue{Name: k, Sensitive: v.Sensitive}
		if err := json.Unmarshal(v.Type, &ov.Type); err != nil {
			return map[string]cty.Value{}, err
		}

		var s interface{}
		if err := json.Unmarshal(v.Value, &s); err != nil {
			return map[string]cty.Value{}, err
		}

		if ov.Value, err = gocty.ToCtyValue(s, ov.Type); err != nil {
			return map[string]cty.Value{}, err
		}
		outputValues[ov.Name] = ov.Value
	}
	return outputValues, nil
}

// See https://github.com/hashicorp/terraform/blob/4ce385a19b93cf7f1b7780d9b2d3cadc5d0ddb31/internal/command/views/json/diagnostic.go#L34
type Diagnostic struct {
	Severity string `json:"severity"`
	Summary  string `json:"summary"`
	Detail   string `json:"detail"`
}

type JsonMessage struct {
	Level      string     `json:"@level"`
	Diagnostic Diagnostic `json:"diagnostic"`
}

func parseJsonMessages(data string) []JsonMessage {
	res := []JsonMessage{}
	// Every message is on a single line
	sc := bufio.NewScanner(strings.NewReader(data))
	for sc.Scan() {
		var msg JsonMessage
		if err := json.Unmarshal([]byte(sc.Text()), &msg); err != nil {
			continue // silently skip the message
		}
		res = append(res, msg)
	}
	return res
}

func helpOnPlanError(msgs []JsonMessage) string {
	missingVar := false
	for _, msg := range msgs {
		missingVar = missingVar || msg.Diagnostic.Summary == "No value for required variable"
	}
	if missingVar {
		// Based on assumption that the only undefined variables can possibly come from IGC references.
		// This may change in the future.
		return `run "gcluster export-outputs" on previous deployment groups to define inputs`
	} else {
		return ""
	}
}

func planModule(ctx context.Context, tf *tfexec.Terraform, path string, destroy bool) (bool, error) {
	outOpt := tfexec.Out(path)
	var jsonOut strings.Builder
	planOpts := []tfexec.PlanOption{outOpt, tfexec.Destroy(destroy)}
	if p := GetTerraformParallelism(); p > 0 {
		planOpts = append(planOpts, tfexec.Parallelism(p))
	}
	var wantsChange bool
	err := runTF(ctx, func(c context.Context) error {
		var planErr error
		wantsChange, planErr = tf.PlanJSON(c, &jsonOut, planOpts...)
		return planErr
	})
	if errors.Is(err, context.Canceled) {
		return false, err
	}
	if err != nil {
		// Invoke `Plan` to get human-readable error.
		// TODO: implement rendering to avoid double-call.
		// Note planned deprecration of Plan in favor of JSON-only format
		// https://github.com/hashicorp/terraform-exec/blob/1b7714111a94813e92936051fb3014fec81218d5/tfexec/plan.go#L128-L129
		fallbackOpts := []tfexec.PlanOption{tfexec.Destroy(destroy)}
		if p := GetTerraformParallelism(); p > 0 {
			fallbackOpts = append(fallbackOpts, tfexec.Parallelism(p))
		}
		plainError := runTF(ctx, func(c context.Context) error {
			_, pErr := tf.Plan(c, fallbackOpts...)
			return pErr
		})
		if errors.Is(plainError, context.Canceled) {
			return false, plainError
		}
		if plainError == nil { // shouldn't happen
			plainError = err // fallback to original error (simple `exit status 1`)
		}
		msg := fmt.Sprintf("terraform plan for deployment group %s failed", tf.WorkingDir())
		help := helpOnPlanError(parseJsonMessages(jsonOut.String()))
		if len(help) > 0 {
			msg = fmt.Sprintf("%s; %s", msg, help)
		}
		return false, config.HintError{Hint: msg, Err: plainError}
	}

	return wantsChange, nil
}

func promptForApply(ctx context.Context, tf *tfexec.Terraform, path string, b ApplyBehavior) (bool, error) {
	if ctx.Err() != nil {
		return false, NormalizeCancelErr(ctx, nil)
	}
	switch b {
	case AutomaticApply:
		return true, nil
	case PromptBeforeApply:
		var plan string
		err := runTF(ctx, func(c context.Context) error {
			var showErr error
			plan, showErr = tf.ShowPlanFileRaw(c, path)
			return showErr
		})
		if errors.Is(err, context.Canceled) {
			return false, err
		}
		if err != nil {
			return false, nil
		}

		re := regexp.MustCompile(`Plan: .*\n`)
		summary := re.FindString(plan)
		if summary == "" {
			summary = fmt.Sprintf("Please review full proposed changes for deployment group %s", tf.WorkingDir())
		}

		approved := ApplyChangesChoice(ProposedChanges{Summary: summary, Full: plan})
		if ctx.Err() != nil {
			return false, NormalizeCancelErr(ctx, nil)
		}
		return approved, nil
	default:
		return false, nil
	}
}

// ErrDestroySkipped is returned by Destroy when the user chose to continue
// without applying the destroy plan at the interactive prompt.
var ErrDestroySkipped = errors.New("destroy plan was not applied")

// generate a Terraform plan to apply or destroy a module
// recall "destroy" is just an alias for "apply -destroy"!
// apply the plan automatically or after prompting the user
func applyOrDestroy(ctx context.Context, tf *tfexec.Terraform, b ApplyBehavior, of OutputFormat, destroy bool) error {
	action := "adding or changing"
	pastTense := "applied"
	if destroy {
		action = "destroying"
		pastTense = "destroyed"
	}

	if err := InitModule(ctx, tf); err != nil {
		return err
	}

	logging.Info("Testing if deployment group %s requires %s cloud infrastructure", tf.WorkingDir(), action)
	// capture Terraform plan in a file
	f, err := os.CreateTemp("", "plan-)")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	wantsChange, err := planModule(ctx, tf, f.Name(), destroy)
	if err != nil {
		return err
	}

	var apply bool
	if wantsChange {
		logging.Info("Deployment group %s requires %s cloud infrastructure", tf.WorkingDir(), action)
		apply, err = promptForApply(ctx, tf, f.Name(), b)
		if err != nil {
			return err
		}
	} else {
		logging.Info("Cloud infrastructure in deployment group %s is already %s", tf.WorkingDir(), pastTense)
	}

	if !apply {
		if destroy && wantsChange {
			return ErrDestroySkipped
		}
		return nil
	}

	return applyPlan(ctx, tf, f.Name(), of)
}

// applyPlan applies the Terraform plan at path and writes output in format of.
func applyPlan(ctx context.Context, tf *tfexec.Terraform, path string, of OutputFormat) error {
	if ctx.Err() != nil {
		return NormalizeCancelErr(ctx, nil)
	}
	logging.Info("Running terraform apply on deployment group %s", tf.WorkingDir())
	applyOpts := []tfexec.ApplyOption{tfexec.DirOrPlan(path)}
	if p := GetTerraformParallelism(); p > 0 {
		applyOpts = append(applyOpts, tfexec.Parallelism(p))
	}

	tf.SetStdout(newTimestampWriter(os.Stdout))
	tf.SetStderr(newTimestampWriter(os.Stderr))
	defer func() {
		tf.SetStdout(nil)
		tf.SetStderr(nil)
	}()

	switch of {
	case JsonOutput:
		jsonFilename := "gcluster_output-" + strings.ReplaceAll(tf.WorkingDir(), string(os.PathSeparator), ".") + ".json"
		logging.Info("Writing output to JSON file %s", jsonFilename)
		jsonFile, createErr := os.Create(jsonFilename)
		if createErr != nil {
			logging.Info("Cannot create JSON output file %s", jsonFilename)
			return createErr
		}
		defer func() { _ = jsonFile.Close() }()
		return runTF(ctx, func(c context.Context) error {
			return tf.ApplyJSON(c, jsonFile, applyOpts...)
		})
	case TextOutput:
		return runTF(ctx, func(c context.Context) error {
			return tf.Apply(c, applyOpts...)
		})
	default:
		panic("Unknown output format requested")
	}
}

func getOutputs(ctx context.Context, tf *tfexec.Terraform, b ApplyBehavior, o OutputFormat) (map[string]cty.Value, error) {
	err := applyOrDestroy(ctx, tf, b, o, false)
	if err != nil {
		return nil, err
	}

	outputValues, err := outputModule(ctx, tf)
	if err != nil {
		return nil, err
	}
	return outputValues, nil
}

func outputsFile(artifactsDir string, group config.GroupName) (string, error) {
	if err := group.Validate(); err != nil {
		return "", err
	}
	return modulewriter.ConfinedPath(artifactsDir, fmt.Sprintf("%s_outputs.tfvars", string(group)))
}

// ExportOutputs will run terraform output and capture data needed for
// subsequent deployment groups
func ExportOutputs(ctx context.Context, tf *tfexec.Terraform, artifactsDir string, applyBehavior ApplyBehavior, o OutputFormat) error {
	thisGroup := config.GroupName(filepath.Base(tf.WorkingDir()))
	outPath, err := outputsFile(artifactsDir, thisGroup)
	if err != nil {
		return err
	}

	outputValues, err := getOutputs(ctx, tf, applyBehavior, o)
	if err != nil {
		return err
	}

	// TODO: confirm that outputValues has keys we would expect from the
	// blueprint; edge case is that "terraform output" can be missing keys
	// whose values are null
	if len(outputValues) == 0 {
		logging.Info("Deployment group %s contains no artifacts to export", thisGroup)
		return nil
	}

	logging.Info("Writing outputs artifact from deployment group %s to file %s", thisGroup, outPath)
	if err := modulewriter.WriteHclAttributes(outputValues, outPath); err != nil {
		return err
	}

	return nil
}

// for each prior group, read all output values and filter for those needed as input values to this group
func gatherUpstreamOutputs(deploymentRoot string, artifactsDir string, g config.Group, bp config.Blueprint) (map[string]cty.Value, error) {
	outputsByGroup, err := config.OutputNamesByGroup(g, bp)
	if err != nil {
		return nil, err
	}

	res := map[string]cty.Value{}
	for pg, outputs := range outputsByGroup {
		if len(outputs) == 0 {
			continue
		}
		logging.Info("collecting outputs for group %q from group %q", g.Name, pg)
		outPath, err := outputsFile(artifactsDir, pg)
		if err != nil {
			return nil, err
		}
		gVals, err := modulereader.ReadHclAttributes(outPath)
		if err != nil {
			return nil, config.HintError{
				Hint: fmt.Sprintf("consider running \"gcluster export-outputs %s/%s\"", deploymentRoot, pg),
				Err:  err}
		}
		vals := intersectMapKeys(outputs, gVals) // filter for needed outputs
		if err := mergeMapsWithoutLoss(res, vals); err != nil {
			return nil, err
		}
	}
	return res, nil

}

func packerInputsToImport(g config.Group, bp config.Blueprint, inputs map[string]cty.Value) ([]string, map[string]cty.Value, error) {
	// Packer groups are enforced to have length 1
	mod := g.Modules[0]
	modPath, err := modulewriter.DeploymentSource(mod)
	if err != nil {
		return nil, nil, err
	}

	// evaluate Packer settings that contain intergroup references in the
	// context of deployment variables and intergroup output values
	intergroupSettings := map[string]cty.Value{}
	for setting, value := range mod.Settings.Items() {
		igcRefs := config.FindIntergroupReferences(value, mod, bp)
		if len(igcRefs) > 0 {
			intergroupSettings[setting] = value
		}
	}

	igcVars := modulewriter.FindIntergroupVariables(g, bp)
	newModule, err := modulewriter.SubstituteIgcReferencesInModule(config.Module{Settings: config.NewDict(intergroupSettings)}, igcVars)
	if err != nil {
		return nil, nil, err
	}

	if err := mergeMapsWithoutLoss(inputs, bp.Vars.Items()); err != nil {
		return nil, nil, err
	}

	fakeBP := config.Blueprint{Vars: config.NewDict(inputs)}
	evaluatedSettings, err := fakeBP.EvalDict(newModule.Settings)
	if err != nil {
		return nil, nil, err
	}

	outElems := []string{modPath, fmt.Sprintf("%s_inputs.auto.pkrvars.hcl", mod.ID)}
	return outElems, evaluatedSettings.Items(), nil
}

// ImportInputs will search artifactsDir for files produced by ExportOutputs and
// combine/filter them for the input values needed by the group in the Terraform
// working directory
func ImportInputs(groupDir string, artifactsDir string, bp config.Blueprint) error {
	deploymentRoot := filepath.Clean(filepath.Join(groupDir, ".."))

	g, err := bp.Group(config.GroupName(filepath.Base(groupDir)))
	if err != nil {
		return err
	}
	if err := g.Name.Validate(); err != nil {
		return err
	}

	inputs, err := gatherUpstreamOutputs(deploymentRoot, artifactsDir, g, bp)
	if err != nil {
		return err
	}
	if len(inputs) == 0 {
		return nil
	}

	var outElems []string
	var toImport map[string]cty.Value // input values to be imported

	switch g.Kind() {
	case config.TerraformKind:
		outElems = []string{fmt.Sprintf("%s_inputs.auto.tfvars", g.Name)}
		toImport = inputs // import all
	case config.PackerKind:
		outElems, toImport, err = packerInputsToImport(g, bp, inputs)
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown module kind for deployment group %s", g.Name)
	}

	outPath, err := modulewriter.ConfinedPath(groupDir, outElems...)
	if err != nil {
		return err
	}
	logging.Info("Writing outputs for deployment group %s to file %s", g.Name, outPath)
	return modulewriter.WriteHclAttributes(toImport, outPath)
}

// Destroy destroys all infrastructure in the module working directory
func Destroy(ctx context.Context, tf *tfexec.Terraform, b ApplyBehavior, o OutputFormat) error {
	return applyOrDestroy(ctx, tf, b, o, true)
}

func TfVersion() (string, error) {
	path, err := tfExecPath()
	if err != nil {
		return "", err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	out, err := exec.CommandContext(ctx, path, "version", "--json").Output()
	if err != nil {
		return "", err
	}

	var version struct {
		TerraformVersion string `json:"terraform_version"`
	}
	if err := json.Unmarshal(out, &version); err != nil {
		return "", err
	}

	return version.TerraformVersion, nil
}

// IsKubernetesUnreachableError returns true if the error indicates GKE is unreachable
func IsKubernetesUnreachableError(err error) bool {
	if err == nil {
		return false
	}
	// Convert to lowercase to ensure case-insensitive matching
	msg := strings.ToLower(err.Error())

	isKubernetesRelated := strings.Contains(msg, "kubernetes_") ||
		strings.Contains(msg, "helm_") ||
		strings.Contains(msg, "kubectl_")

	isDialError := strings.Contains(msg, "dial tcp")

	return (isDialError && isKubernetesRelated) ||
		strings.Contains(msg, "kubernetes cluster unreachable") ||
		strings.Contains(msg, "failed to create kubernetes rest client") ||
		strings.Contains(msg, "no configuration has been provided, try setting kubernetes_master")
}

// TerraformCLI is an interface wrapping the required tfexec.Terraform methods for state manipulation.
type TerraformCLI interface {
	Show(ctx context.Context, opts ...tfexec.ShowOption) (*tfjson.State, error)
	StateRm(ctx context.Context, address string, opts ...tfexec.StateRmCmdOption) error
}

func isKubernetesResourceType(resType string) bool {
	return strings.HasPrefix(resType, "kubernetes_") ||
		strings.HasPrefix(resType, "helm_") ||
		strings.HasPrefix(resType, "kubectl_")
}

// RemoveKubernetesResourcesFromState removes all kubernetes/helm/kubectl provider resources from the state
func RemoveKubernetesResourcesFromState(ctx context.Context, tf TerraformCLI) error {
	state, err := ShowState(ctx, tf)
	if errors.Is(err, context.Canceled) {
		return err
	}
	if err != nil {
		return fmt.Errorf("failed to show state: %w", err)
	}
	if state == nil || state.Values == nil || state.Values.RootModule == nil {
		return nil
	}

	for _, res := range getResourcesRecursively(state.Values.RootModule) {
		if ctx.Err() != nil {
			return NormalizeCancelErr(ctx, nil)
		}
		if !isKubernetesResourceType(res.Type) {
			continue
		}
		logging.Info("GKE cluster unreachable: removing resource %s from state", res.Address)
		err := runTF(ctx, func(c context.Context) error {
			return tf.StateRm(c, res.Address)
		})
		if errors.Is(err, context.Canceled) {
			return err
		}
		if err != nil {
			logging.Error("failed to remove resource %s from state: %v", res.Address, err)
		}
	}
	return nil
}

func getResourcesRecursively(module *tfjson.StateModule) []*tfjson.StateResource {
	if module == nil {
		return nil
	}
	var resources []*tfjson.StateResource
	resources = append(resources, module.Resources...)
	for _, child := range module.ChildModules {
		resources = append(resources, getResourcesRecursively(child)...)
	}
	return resources
}
