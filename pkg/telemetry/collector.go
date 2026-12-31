// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package telemetry

import (
	"context"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/shell"
	"net"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

var (
	isGkeModulePatterns        = []string{"gke-node-pool", "gke-cluster"}
	isSlurmModulePatterns      = []string{"schedmd-slurm-gcp-"}
	isVmInstanceModulePatterns = []string{"vm-instance"}
	testProjects               = []string{"hpc-toolkit-dev", "hpc-toolkit-dev-2"}
)

// NewCollector creates and initializes a new Telemetry Collector.
func NewCollector(cmd *cobra.Command, args []string, installationMode string) *Collector {
	return &Collector{
		eventCmd:         cmd,
		eventArgs:        args,
		eventStartTime:   time.Now(),
		blueprint:        getBlueprint(cmd, args),
		installationMode: installationMode,
		metadata:         make(map[string]string),
	}
}

// SetMetadata sets a metadata key-value pair on the collector safely before CollectMetrics runs.
func (c *Collector) SetMetadata(key, value string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.metadata == nil {
		c.metadata = make(map[string]string)
	}
	c.metadata[key] = value
}

// GetMetadata retrieves a metadata value from the collector safely.
func (c *Collector) GetMetadata(key string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	val, ok := c.metadata[key]
	return val, ok
}

// SetProjectID sets a resolved GCP project ID on the collector safely before
// CollectMetrics and BuildConcordEvent run. Passing "" explicitly suppresses
// fallback project attribution (for example, on non-GKE Kubernetes or offline
// commands).
func (c *Collector) SetProjectID(projectID string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.projectID = strings.TrimSpace(projectID)
	c.projectIDSet = true
}

// GetProjectID returns the explicit project ID override set on the collector
// and whether SetProjectID was called (distinguishing unset from explicit "").
func (c *Collector) GetProjectID() (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.projectID, c.projectIDSet
}

// resolveProjectID returns the effective GCP project ID for telemetry.
// Must be called while holding c.mu.
// Precedence: explicit SetProjectID (including "" to suppress) > blueprint `project_id` > `--project` CLI flag.
func (c *Collector) resolveProjectID() string {
	if c.projectIDSet {
		return c.projectID
	}
	if projectID := strings.TrimSpace(config.GetKeyFromBlueprint("project_id", c.blueprint)); projectID != "" {
		return projectID
	}
	if c.eventCmd != nil {
		if flag := c.eventCmd.Flag("project"); flag != nil {
			if projectID := strings.TrimSpace(flag.Value.String()); projectID != "" {
				return projectID
			}
		}
	}
	return ""
}

// Main function for collecting Telemetry metrics.
func (c *Collector) CollectMetrics(errorCode int, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	bpModulesList := getBpModulesList(c.blueprint)
	projectID := c.resolveProjectID()

	c.metadata[COMMAND_FLAGS] = getCmdFlags(c.eventCmd)
	c.metadata[BLUEPRINT] = getBlueprintName(c.blueprint)
	c.metadata[DEPLOYMENT_FILE] = getDeploymentFile(c.eventCmd)
	c.metadata[IS_GKE] = getIsGke(bpModulesList)
	c.metadata[IS_SLURM] = getIsSlurm(bpModulesList)
	c.metadata[IS_VM_INSTANCE] = getIsVmInstance(bpModulesList)
	c.metadata[MACHINE_TYPE] = getMachineType(c.blueprint)
	c.metadata[MACHINE_CATEGORY] = getMachineCategory(c.blueprint)
	c.metadata[STORAGE_TYPE] = getStorageType(c.blueprint)
	c.metadata[REGION] = getRegion(c.blueprint)
	c.metadata[ZONE] = getZone(c.blueprint)
	c.metadata[MODULES] = getModules(bpModulesList)
	c.metadata[STATIC_NODE_COUNTS] = getStaticNodeCounts(c.blueprint)
	c.metadata[DYNAMIC_MIN_NODE_COUNTS] = getDynamicNodeCounts(c.blueprint, "min")
	c.metadata[DYNAMIC_MAX_NODE_COUNTS] = getDynamicNodeCounts(c.blueprint, "max")
	c.metadata[OS_NAME] = getOSName()
	c.metadata[OS_VERSION] = getOSVersion()
	if isJobCommand(c.eventCmd) {
		c.metadata[TERRAFORM_VERSION] = ""
	} else {
		c.metadata[TERRAFORM_VERSION] = getTerraformVersion()
	}
	c.metadata[INSTALLATION_MODE] = c.installationMode
	c.metadata[IS_AI_ASSISTED] = strconv.FormatBool(isAIAssisted(c.blueprint, c.eventCmd, c.eventArgs))
	if _, exists := c.metadata[EXPORT_TO_CLUSTER_DIRECTOR]; !exists {
		c.metadata[EXPORT_TO_CLUSTER_DIRECTOR] = strconv.FormatBool(isExportToClusterDirector(c.blueprint, c.eventCmd))
	}
	if _, exists := c.metadata[CLUSTER_DIRECTOR_STATUS]; !exists {
		c.metadata[CLUSTER_DIRECTOR_STATUS] = ""
	}
	if _, exists := c.metadata[EXPLAIN_TARGET]; !exists {
		c.metadata[EXPLAIN_TARGET] = ""
	}
	c.metadata[IS_TEST_DATA] = getIsTestData(projectID)
	c.metadata[EXIT_CODE] = strconv.Itoa(errorCode)
	c.metadata[ERROR_TYPE] = getErrorType(err)
}

// Method to collect Concord metrics and build event.
func (c *Collector) BuildConcordEvent() ConcordEvent {
	// Snapshot command latency and collector state before performing any network RPCs
	// so telemetry lookups neither hold c.mu nor inflate reported command latency.
	c.mu.Lock()
	latencyMs := getLatencyMs(c.eventStartTime)
	projectID := c.resolveProjectID()
	eventName := getCommandName(c.eventCmd)
	eventMetadata := getEventMetadataKVPairs(c.metadata)
	c.mu.Unlock()

	projectNumber, billingAccountID := resolveProjectIdentifiers(projectID)

	return ConcordEvent{
		ConsoleType:      CLUSTER_TOOLKIT,
		EventType:        "gclusterCLI",
		EventName:        eventName,
		EventMetadata:    eventMetadata,
		ProjectNumber:    projectNumber,
		ClientInstallId:  getClientInstallId(),
		BillingAccountId: billingAccountID,
		ReleaseVersion:   getReleaseVersion(),
		IsGoogler:        getIsGoogler(),
		LatencyMs:        latencyMs,
	}
}

// resolveProjectIdentifiers looks up ProjectNumber and BillingAccountId for projectID
// using the local cache first, and falling back to bounded concurrent GCP RPCs.
func resolveProjectIdentifiers(projectID string) (string, string) {
	if projectID == "" {
		return "", ""
	}
	if cached, ok := config.GetCachedProjectMetadata(projectID, projectCacheTTL); ok {
		return cached.ProjectNumber, cached.BillingAccountID
	}

	ctx, cancel := context.WithTimeout(context.Background(), projectLookupTimeout)
	defer cancel()

	var (
		projectNumber    string
		billingAccountID string
		projErr          error
		billErr          error
		wg               sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		projectName, err := fetchProjectName(ctx, projectID)
		projErr = err
		if err == nil && projectName != "" {
			projectNumber = strings.TrimPrefix(projectName, "projects/")
		}
	}()
	go func() {
		defer wg.Done()
		billingAccount, err := getProjectBillingAccount(ctx, projectID)
		billErr = err
		if err == nil && billingAccount != "" {
			billingAccountID = strings.TrimPrefix(billingAccount, "billingAccounts/")
		}
	}()
	wg.Wait()

	// Cache successful and authenticated PermissionDenied outcomes for 24h.
	// For transient network/timeout failures, write a short negative cache entry
	// (15m) so blocked networks do not pay the 3s lookup timeout on every CLI exit.
	// Missing ADC, Unauthenticated, and NotFound errors are never cached so
	// recovery takes effect immediately.
	now := time.Now().UTC()
	switch {
	case isCacheableProjectLookupErr(projErr) && isCacheableProjectLookupErr(billErr):
		_ = config.SetCachedProjectMetadata(projectID, config.ProjectMetadata{
			ProjectNumber:    projectNumber,
			BillingAccountID: billingAccountID,
			UpdatedAt:        now,
			ExpiresAt:        now.Add(projectCacheTTL),
		})
	case (isCacheableProjectLookupErr(projErr) || isTransientRPCError(projErr)) &&
		(isCacheableProjectLookupErr(billErr) || isTransientRPCError(billErr)):
		_ = config.SetCachedProjectMetadata(projectID, config.ProjectMetadata{
			ProjectNumber:    projectNumber,
			BillingAccountID: billingAccountID,
			UpdatedAt:        now,
			ExpiresAt:        now.Add(projectNegativeCacheTTL),
		})
	}

	return projectNumber, billingAccountID
}

/** Private functions **/

func getClientInstallId() string {
	return config.GetPersistentUserId()
}

func getReleaseVersion() string {
	return config.GetToolkitVersion()
}

func getCommandName(cmd *cobra.Command) string {
	path := cmd.CommandPath() // Returns the full command path (e.g., "gcluster job cancel")

	if path == "" {
		return path
	} else {
		return strings.TrimPrefix(path, "gcluster ")
	}
}

func isJobCommand(cmd *cobra.Command) bool {
	if cmd == nil {
		return false
	}
	name := getCommandName(cmd)
	return name == "job" || strings.HasPrefix(name, "job ")
}

func getCmdFlags(cmd *cobra.Command) string {
	numFlags := cmd.Flags().NFlag()
	if numFlags == 0 {
		return ""
	}
	flags := make([]string, 0, numFlags)
	cmd.Flags().Visit(func(f *pflag.Flag) {
		flags = append(flags, f.Name)
	})
	return strings.Join(flags, ",")
}

func getBlueprintName(bp config.Blueprint) string {
	bpName := bp.BlueprintName
	if bpName == "" {
		return bpName
	}

	standardBlueprints := config.GetStandardBlueprintNames()

	// If standardFiles is empty due to a fetch failure, the telemetry payload will correctly report "UNVERIFIED", rather than falsely implying no blueprint name was used.
	if len(standardBlueprints) == 0 {
		return "UNVERIFIED"
	}

	// Check if it matches a known blueprint name, otherwise mask as "Custom"
	if slices.Contains(standardBlueprints, bpName) {
		return bpName
	}

	return "Custom"
}

func getDeploymentFile(cmd *cobra.Command) string {
	flag := cmd.Flag("deployment-file")
	if flag == nil || flag.Value.String() == "" {
		return ""
	}

	path := flag.Value.String()

	// Force all backslashes to forward slashes first to ensure consistent cross-platform parsing
	path = strings.ReplaceAll(path, "\\", "/")
	// Clean the path, enforce forward slashes, and trim leading relative prefixes
	path = strings.TrimPrefix(filepath.ToSlash(filepath.Clean(path)), "./")

	standardFiles := config.GetPredefinedExampleFiles()

	// If standardFiles is empty due to a network fetch failure, the telemetry payload will correctly report "UNVERIFIED", rather than falsely implying no deployment file was used.
	if len(standardFiles) == 0 {
		return "UNVERIFIED"
	}

	// Check if it matches a known example, otherwise mask as "Custom"
	for _, sf := range standardFiles {
		if path == sf || strings.HasSuffix(path, "/"+sf) {
			return sf
		}
	}

	return "Custom"
}

func getIsGke(modulesList []string) string {
	return ifModulesMatchPatterns(modulesList, isGkeModulePatterns)
}

func getIsSlurm(modulesList []string) string {
	return ifModulesMatchPatterns(modulesList, isSlurmModulePatterns)
}

func getIsVmInstance(modulesList []string) string {
	return ifModulesMatchPatterns(modulesList, isVmInstanceModulePatterns)
}

func getMachineType(bp config.Blueprint) string {
	var machineTypes []string
	seen := make(map[string]bool) // To keep track of added machine types to avoid duplication

	for _, m := range config.GetAllBpModules(&bp) {
		var mType = getMachineTypeFromModule(m, bp)

		if mType != "" && !seen[mType] {
			machineTypes = append(machineTypes, mType)
			seen[mType] = true
		}
	}

	return strings.Join(machineTypes, ",")
}

func getMachineCategory(bp config.Blueprint) string {
	machineTypes := getMachineType(bp)
	if machineTypes == "" {
		return ""
	}

	machineTypesList := strings.Split(machineTypes, ",")
	categories := make([]string, 0, len(machineTypesList))
	for _, mt := range machineTypesList {
		categories = append(categories, fmt.Sprintf("%s:%s", mt, detectMachineCategory(mt)))
	}

	return strings.Join(categories, ",")
}

func getStorageType(bp config.Blueprint) string {
	var storageTypes []string
	seen := make(map[string]bool)

	for _, m := range config.GetAllBpModules(&bp) {
		types := getStorageTypesFromModule(m, bp)
		for _, t := range types {
			if !seen[t] {
				storageTypes = append(storageTypes, t)
				seen[t] = true
			}
		}
	}

	slices.Sort(storageTypes)
	return strings.Join(storageTypes, ",")
}

func getRegion(bp config.Blueprint) string {
	return config.GetKeyFromBlueprint("region", bp)
}

func getZone(bp config.Blueprint) string {
	return config.GetKeyFromBlueprint("zone", bp)
}

// getModules returns a comma-separated string of sanitized module names.
// It checks each module in the provided list against the officially predefined standardModules as per the user's version.
// Standard modules are preserved, while any unrecognized module is replaced with "Custom" to protect user privacy and avoid exposing proprietary module paths.
func getModules(modulesList []string) string {
	if len(modulesList) == 0 {
		return ""
	}

	standardModules := config.GetPredefinedModules()

	// If standardModules is empty due to a network fetch failure, the telemetry payload will correctly report "UNVERIFIED", rather than falsely implying the blueprint had no modules.
	if len(standardModules) == 0 {
		return "UNVERIFIED"
	}

	sanitizedModules := make([]string, 0, len(modulesList))
	for _, m := range modulesList {
		if slices.Contains(standardModules, m) {
			sanitizedModules = append(sanitizedModules, m)
		} else {
			sanitizedModules = append(sanitizedModules, "Custom")
		}
	}

	return strings.Join(sanitizedModules, ",")
}

func getStaticNodeCounts(bp config.Blueprint) string {
	countsByMachineType := make(map[string]int)

	for _, m := range config.GetAllBpModules(&bp) {
		moduleCounts := getModuleNodeCounts(m, bp)
		for mType, count := range moduleCounts {
			if count > 0 {
				countsByMachineType[mType] += count
			}
		}
	}

	if len(countsByMachineType) == 0 {
		return ""
	}

	keys := make([]string, 0, len(countsByMachineType))
	for k := range countsByMachineType {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	builder := make([]string, 0, len(keys))
	for _, k := range keys {
		builder = append(builder, fmt.Sprintf("%s:%d", k, countsByMachineType[k]))
	}
	return strings.Join(builder, ",")
}

func getDynamicNodeCounts(bp config.Blueprint, kind string) string {
	counts := make(map[string]int)
	targetKeys := dynamicMinNodeCountSettings
	if kind == "max" {
		targetKeys = dynamicMaxNodeCountSettings
	}

	for _, m := range config.GetAllBpModules(&bp) {
		moduleCounts := getModuleDynamicNodeCounts(m, bp, targetKeys)
		for mt, cnt := range moduleCounts {
			if cnt > 0 {
				counts[mt] += cnt
			}
		}
	}

	if len(counts) == 0 {
		return ""
	}

	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	builder := make([]string, 0, len(keys))
	for _, k := range keys {
		builder = append(builder, fmt.Sprintf("%s:%d", k, counts[k]))
	}
	return strings.Join(builder, ",")
}

func getOSName() string {
	return runtime.GOOS
}

// getOSVersion returns the OS version of the current system.
func getOSVersion() string {
	switch runtime.GOOS {
	case "linux":
		return getLinuxVersion()
	case "darwin":
		return getMacVersion()
	case "windows":
		return getWindowsVersion()
	default:
		return ""
	}
}

var tfVersionFunc = shell.TfVersion

// getTerraformVersion returns the version of the Terraform in use.
func getTerraformVersion() string {
	version, err := tfVersionFunc()
	if err != nil {
		return ""
	}
	return version
}

// getIsGoogler determines if the credentials belong to a Google internal user or an internal CI service account.
func getIsGoogler() bool {
	// Check if the value is already cached in the local config file
	if cached := config.GetIsGoogler(); cached != nil {
		return *cached
	}

	// Evaluate if the user is internal
	isInternal := evaluateIsGoogler()

	// Cache the evaluated result in the local config for future commands
	_ = config.SetIsGoogler(isInternal)

	return isInternal
}

// getErrorType maps an error to a broad, PII-safe category.
func getErrorType(err error) string {
	if err == nil {
		return ""
	}

	errMsgExact := err.Error()
	errMsg := strings.ToLower(errMsgExact)
	if cat := getClusterDirectorErrorType(err, errMsg); cat != "" {
		return cat
	}

	// Standard Go error checks
	for _, m := range exactErrMatchers {
		if errors.Is(err, m.target) {
			return m.category
		}
	}

	// Check for networking/timeout errors specifically
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return ErrTypeTimeout
		}
		return ErrTypeNetwork
	}

	if cat := getExtendedErrorType(errMsgExact, errMsg); cat != "" {
		return cat
	}

	for _, m := range substringErrMatchers {
		if strings.Contains(errMsg, m.substring) {
			return m.category
		}
	}

	return ErrTypeUnknown
}

// getIsTestData returns "true" when GHPC_TEST_DATA is truthy or projectID is
// a known test project, and "false" otherwise.
func getIsTestData(projectID string) string {
	if isTestDataEnv() || slices.Contains(testProjects, projectID) {
		return "true"
	}
	return "false"
}

func getLatencyMs(eventStartTime time.Time) int64 {
	return time.Since(eventStartTime).Milliseconds()
}
