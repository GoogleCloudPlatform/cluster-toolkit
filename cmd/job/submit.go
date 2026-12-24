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

package job

import (
	"context"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/imagebuilder"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"time"

	"hpc-toolkit/pkg/hardware"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"

	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

var (
	imageName      string
	baseImage      string
	buildContext   string
	commandToRun   string
	computeType    string
	dryRunManifest string

	workloadName     string
	kueueQueueName   string
	numNodes         int
	numSlices        int
	cpuRequest       string
	memoryRequest    string
	restarts         int
	ttlAfterFinished string
	gracePeriodStr   string

	gkeDisableParallelContainers bool

	placementPolicy string
	nodeConstraint  map[string]string

	cpuAffinityStr         string
	restartOnExitCodes     []int
	imagePullSecrets       string
	serviceAccountName     string
	topology               string
	gkeCustomTemplatesPath string
	gkeScheduler           string
	platform               string

	awaitJobCompletion         bool
	timeout                    string
	priority                   string
	verbose                    bool
	enableMLDiagnostics        bool
	mlDiagnosticsImage         string
	mlDiagnosticsTelemetryPort int
	volumeStr                  []string

	gkeMtcEnabled          bool
	gkeMtcRamdiskDirectory string

	isPathwaysJob bool
	pathways      orchestrator.PathwaysJobDefinition

	gkeNapProvisioning string
	gkeNapReservation  string

	envVars            []string
	pathwaysProxyEnv   []string
	pathwaysServerEnv  []string
	pathwaysWorkerEnv  []string
	pathwaysSidecarEnv []string
	validEnvKeyRegex   = regexp.MustCompile("^[a-zA-Z_][a-zA-Z0-9_]*$")
)

var SubmitCmd = &cobra.Command{
	Use:   "submit",
	Short: "Submits a workload on a GKE or Kubernetes cluster.",
	Long: `The 'submit' command deploys a workload on a GKE or Kubernetes cluster using
Kubernetes JobSet with optional Kueue integration, or falls back to a standalone
batch/v1 Indexed Job when JobSet is absent or disabled (single-slice, non-Pathways
workloads). Image can be pre-built (--image) or built on-the-fly using Crane
(--base-image with --build-context).

It accepts parameters for the container image, command to execute, accelerator type,
and workload scheduling configurations like workload name, queue, nodes, and restarts.`,
	RunE: runSubmitCmd,
	PreRunE: func(cmd *cobra.Command, args []string) error {
		if detectedOrchestratorType == orchestrator.TypeK8s {
			if err := validateK8sSubmitPreRun(cmd); err != nil {
				return err
			}
		}
		pathways.RunSPSWorkload = strings.TrimSpace(pathways.RunSPSWorkload)
		pathways.ColocatedPythonSidecarImage = strings.TrimSpace(pathways.ColocatedPythonSidecarImage)
		gkeCustomTemplatesPath = strings.TrimSpace(gkeCustomTemplatesPath)
		if cmd.Flags().Changed("pathways-run-sps-workload") && pathways.RunSPSWorkload == "" {
			return fmt.Errorf("--pathways-run-sps-workload cannot be empty")
		}
		if !cmd.Flags().Changed("name") {
			return fmt.Errorf("required flag(s) \"name\" not set")
		}
		if err := validateWorkloadName(workloadName, isPathwaysJob); err != nil {
			return err
		}
		if err := validateNonNegativeInt32("--restarts", restarts); err != nil {
			return err
		}
		computeType = strings.TrimSpace(computeType)
		if cmd.Flags().Changed("compute-type") && computeType == "" {
			return fmt.Errorf("flag \"compute-type\" cannot be empty")
		}
		if computeType == "" && pathways.RunSPSWorkload == "" && detectedOrchestratorType != orchestrator.TypeK8s {
			return fmt.Errorf("required flag(s) \"compute-type\" not set")
		}

		if !pathways.Headless && !pathways.DeploySPS && commandToRun == "" {
			return fmt.Errorf("required flag \"command\" not set")
		}

		if isPathwaysJob {
			if err := validateSPSModeFlags(cmd); err != nil {
				return err
			}
		}

		if err := validateCPUResourceFlags(cmd); err != nil {
			return err
		}
		if err := validatePathwaysFlags(cmd); err != nil {
			return err
		}

		if err := validateGKENAPFlags(); err != nil {
			return err
		}

		for _, envs := range [][]string{envVars, pathwaysProxyEnv, pathwaysServerEnv, pathwaysWorkerEnv, pathwaysSidecarEnv} {
			if err := validateEnvFlags(envs); err != nil {
				return err
			}
		}

		if err := validateRestartOnExitCodes(restartOnExitCodes); err != nil {
			return err
		}

		if err := validateMLDiagnosticsFlags(cmd); err != nil {
			return err
		}

		if err := validateImageFlags(cmd.Context(), projectID, location); err != nil {
			return err
		}

		if !skipPrereqs && buildContext != "" && !pathways.Headless && !pathways.DeploySPS {
			if err := ensureBuildPrerequisites(cmd, projectID, location); err != nil {
				return err
			}
		}

		priority = strings.ToLower(priority)

		return nil
	},
	SilenceUsage: true,
}

func init() {
	SubmitCmd.Flags().StringVarP(&imageName, "image", "i", "", "Name of the pre-built container image to run. Must include the full path including registry (e.g., us-docker.pkg.dev/my-project/my-repo/my-image:tag).")
	SubmitCmd.Flags().StringVarP(&baseImage, "base-image", "B", "", "Name of the base image for Crane to build upon (e.g., python:3.9-slim). Requires --build-context.")
	SubmitCmd.Flags().StringVarP(&buildContext, "build-context", "b", "", "Path to the build context directory for Crane (e.g., .). Required with --base-image.")
	SubmitCmd.Flags().StringVarP(&commandToRun, "command", "e", "", "Command to execute in the container (e.g., 'python train.py'). Required.")
	SubmitCmd.Flags().StringVar(&computeType, "compute-type", "", "Type of compute to request (e.g., 'n2-standard-32', 'nvidia-l4', 'v6e-8').")
	SubmitCmd.Flags().StringVarP(&dryRunManifest, "dry-run-out", "o", "", "Path to output the generated Kubernetes manifest instead of applying it.")
	SubmitCmd.Flags().StringVarP(&platform, "platform", "f", "linux/amd64", "Target platform for the image build (e.g., 'linux/amd64', 'linux/arm64'). Used with --base-image.")

	SubmitCmd.Flags().StringArrayVar(&volumeStr, "mount", nil, "Volumes to mount (format: \"<src>;<dest>[;<mode>][;profile=<profile>][;options=<options>][;attributes=<k=v,...>]\", quoted so ';' does not split shell commands; <src> is gs://<bucket>[/<path>], filestore://<instance-or-ip>/<share>, nfs://<server>/<export>, <pvc-name>[/<sub-path>], or /host/path; mode can be 'ro' or 'rw', default 'ro'). profile=, options=, and attributes= apply to gs:// sources only; profile= selects a GKE GCSFuse storage profile (training, checkpointing or serving) and provisions a shared PV/PVC gateway instead of an inline CSI volume.")
	SubmitCmd.Flags().StringArrayVar(&envVars, "env", []string{}, "Workload container env var in KEY=VALUE format (repeatable). Replaces matching gcluster defaults.")

	SubmitCmd.Flags().StringVarP(&workloadName, "name", "n", "", "Name of the workload to create. Required.")
	SubmitCmd.Flags().StringVarP(&kueueQueueName, "queue", "q", "", "Name of the Kueue LocalQueue to submit the workload to. If empty, it will be auto-discovered.")
	SubmitCmd.Flags().IntVar(&numNodes, "num-nodes", 1, "The number of nodes to use per group/slice. Defaults to 1 for CPU/GPU, or auto-calculated for TPUs.")
	SubmitCmd.Flags().IntVar(&numSlices, "num-slices", 1, "The number of independent groups/slices to use.")
	SubmitCmd.Flags().StringVar(&cpuRequest, "cpu", "", "CPU request per pod for CPU-only jobs (e.g. 8, 4500m); sets requests only and enables node sharing.")
	SubmitCmd.Flags().StringVar(&memoryRequest, "memory", "", "Memory request per pod for CPU-only jobs (e.g. 64Gi, 200G); sets requests only and enables node sharing.")
	SubmitCmd.Flags().IntVar(&restarts, "restarts", 1, "Max JobSet restarts (0..2147483647; 30 with --pathways-deploy-sps, 0 with --pathways-run-sps-workload, otherwise 1).")
	SubmitCmd.Flags().StringVar(&ttlAfterFinished, "gke-ttl-after-finished", "1h", "Time to retain the JobSet after it finishes (e.g. 5m, 1h).")
	SubmitCmd.Flags().StringVar(&gracePeriodStr, "grace-period", "30s", "Pod termination grace period (e.g. 30s, 2m). On Pathways jobs, applies only to worker pods (pathways-head keeps 30s; ignored by --pathways-run-sps-workload).")
	SubmitCmd.Flags().BoolVar(&gkeDisableParallelContainers, "gke-disable-parallel-containers", false, "Disable parallel containers for TPU7x on GKE.")

	SubmitCmd.Flags().StringVar(&placementPolicy, "placement-policy", "", "Name of an existing GCE compact placement or workload policy attached to the target node pool. Under NAP on machines that support compact placement it is also used as the GKE placement group identifier.")
	SubmitCmd.Flags().StringToStringVar(&nodeConstraint, "node-constraint", nil, "Key=value pairs for node labels to target specific nodes (maps to nodeSelector in Kubernetes/GKE).")
	SubmitCmd.Flags().StringVar(&cpuAffinityStr, "cpu-affinity", "", "CPU affinity rules (e.g., 'numa').")
	SubmitCmd.Flags().IntSliceVar(&restartOnExitCodes, "restart-on-exit-codes", nil, "List of exit codes that should not trigger a job failure.")
	SubmitCmd.Flags().StringVar(&imagePullSecrets, "image-pull-secret", "", "Comma-separated list of secrets for pulling images. If omitted, matching dockerconfigjson secrets in the target namespace are attached; pass \"\" to attach none.")
	SubmitCmd.Flags().StringVar(&serviceAccountName, "service-account", "", "Kubernetes ServiceAccount for the pods (GKE Workload Identity). On GKE TPU and Pathways jobs, setting it disables hostNetwork.")
	SubmitCmd.Flags().StringVar(&topology, "topology", "", "TPU slice topology (e.g., 2x2x1, or *_twisted such as 4x4x8_twisted for TPU 7x dynamic slicing).")
	SubmitCmd.Flags().StringVar(&gkeScheduler, "gke-scheduler", "", "Kubernetes Scheduler name (e.g., gke.io/topology-aware-auto).")
	SubmitCmd.Flags().BoolVar(&awaitJobCompletion, "await-job-completion", false, "If true, gcluster will wait for the submitted job to complete.")
	SubmitCmd.Flags().StringVar(&timeout, "timeout", "-1s", "Time to wait for job in seconds or string format (e.g. 1h, 10m). Default is max timeout (-1s).")
	SubmitCmd.Flags().StringVar(&priority, "priority", "", "A priority class name (e.g., low, medium, high, or any custom PriorityClass defined in the cluster). If empty, the cluster's default priority class will be used.")
	SubmitCmd.Flags().BoolVar(&verbose, "verbose", false, "Enable verbose TPU/GPU logging. Matching --env or --pathways-worker-env values take precedence.")
	SubmitCmd.Flags().StringVar(&gkeNapProvisioning, "gke-nap-provisioning", "", "Compute provisioning model for GKE NAP. Allowed values: on-demand, spot, reservation.")
	SubmitCmd.Flags().StringVar(&gkeNapReservation, "gke-nap-reservation", "", "Name of the Google Cloud Reservation for GKE NAP (required if --gke-nap-provisioning=reservation).")

	SubmitCmd.Flags().BoolVar(&isPathwaysJob, "pathways", false, "If present, gcluster will generate a manifest for a Pathways job.")
	SubmitCmd.Flags().StringVar(&pathways.ProxyServerImage, "pathways-proxy-server-image", "", "Image for pathways-proxy (defaults to pathways/proxy_server:latest, the public colocated sidecar release, or derived from the SPS instance; required for digest-pinned SPS servers).")
	SubmitCmd.Flags().StringVar(&pathways.ServerImage, "pathways-server-image", "", "Image for pathways-rm and default for pathways-worker (defaults to pathways/server:latest, or the public colocated sidecar release).")
	SubmitCmd.Flags().StringVar(&pathways.WorkerImage, "pathways-worker-image", "", "Image for pathways-worker (defaults to --pathways-server-image).")
	SubmitCmd.Flags().BoolVar(&pathways.Headless, "pathways-headless", false, "If present, the user's workload container will not be deployed within the `pathways-head` job.")
	SubmitCmd.Flags().BoolVar(&pathways.DeploySPS, "pathways-deploy-sps", false, "Deploy a Shared Pathways Service (SPS) instance with a resource-manager-only head pod and persistent TPU workers.")
	SubmitCmd.Flags().StringVar(&pathways.RunSPSWorkload, "pathways-run-sps-workload", "", "Run --command against an existing SPS JobSet name or endpoint. Without an image, runs locally via port-forward (sets JAX_PLATFORMS=proxy unless overridden via --env); with --image or --base-image, runs in-cluster.")
	SubmitCmd.Flags().StringVar(&pathways.GCSLocation, "pathways-gcs-location", "", "Please provide the GCS location to store Pathways artifacts. This flag is required when using --pathways.")
	SubmitCmd.Flags().IntVar(&pathways.ElasticSlices, "pathways-elastic-slices", 0, "Configures the number of elastic slices, potentially allowing for more flexible resource allocation.")
	SubmitCmd.Flags().IntVar(&pathways.MaxSliceRestarts, "pathways-max-slice-restarts", 0, "Max failed-pod replacements (N) per worker index (default 0; 4000 if elastic/headless; 1000000 if deploy-SPS). Sets backoffLimitPerIndex=N and backoffLimit=max(N,4)*nodesPerSlice (min 4 per node, max 2147483647).")
	SubmitCmd.Flags().StringVar(&pathways.ProxyArgs, "pathways-proxy-args", "", "Arbitrary additional command-line arguments to pass directly to the `pathways-proxy` executable.")
	SubmitCmd.Flags().StringVar(&pathways.ServerArgs, "pathways-server-args", "", "Arbitrary additional command-line arguments to pass directly to the `pathways-rm` (resource manager) executable.")
	SubmitCmd.Flags().StringVar(&pathways.WorkerArgs, "pathways-worker-args", "", "Arbitrary additional command-line arguments to pass directly to the `pathways-worker` executable.")
	SubmitCmd.Flags().StringArrayVar(&pathwaysProxyEnv, "pathways-proxy-env", []string{}, "Pathways proxy container env var in KEY=VALUE format (repeatable). Replaces matching gcluster defaults.")
	SubmitCmd.Flags().StringArrayVar(&pathwaysServerEnv, "pathways-server-env", []string{}, "Pathways server container env var in KEY=VALUE format (repeatable). Replaces matching gcluster defaults.")
	SubmitCmd.Flags().StringArrayVar(&pathwaysWorkerEnv, "pathways-worker-env", []string{}, "Pathways worker container env var in KEY=VALUE format (repeatable). Replaces matching gcluster defaults.")
	SubmitCmd.Flags().StringVar(&pathways.ColocatedPythonSidecarImage, "pathways-colocated-python-sidecar-image", "", "Optional colocated Python sidecar image sharing /tmp/sidecar with workers. Auto-matches public cloud-pathways server/proxy tags; pass matching image flags for custom or digest-only sidecars.")
	SubmitCmd.Flags().StringArrayVar(&pathwaysSidecarEnv, "pathways-sidecar-env", []string{}, "Colocated Python sidecar container env var in KEY=VALUE format (repeatable; requires --pathways-colocated-python-sidecar-image). Replaces matching gcluster defaults.")
	SubmitCmd.Flags().StringVar(&pathways.HeadNodePool, "pathways-head-np", "", "The node pool to use for the Pathways head job. If empty, it will be auto-detected (looking for 'cpu-np' or 'pathways-np').")

	SubmitCmd.Flags().BoolVar(&gkeMtcEnabled, "gke-mtc-enabled", false, "Enable Multi-Tier Checkpointing (MTC).")
	SubmitCmd.Flags().StringVar(&gkeMtcRamdiskDirectory, "gke-mtc-ramdisk-dir", "", "Ramdisk directory path for Multi-Tier Checkpointing (MTC). Required when --gke-mtc-enabled is set.")
	SubmitCmd.Flags().BoolVar(&enableMLDiagnostics, "enable-ml-diagnostics", false, "Enables ML Diagnostics for the workload (uses the GKE managed webhook by default on GKE, or injects the collector native sidecar on Kubernetes 1.29+ TPU pods when --ml-diagnostics-image or GCLUSTER_TELEMETRY_IMAGE is set, or automatically in Kubernetes (k8s) mode via TPU node image cache discovery).")
	SubmitCmd.Flags().StringVar(&mlDiagnosticsImage, "ml-diagnostics-image", "", "Container image for the ML Diagnostics telemetry collector native sidecar on Kubernetes 1.29+ TPU workloads (requires --enable-ml-diagnostics; overrides GCLUSTER_TELEMETRY_IMAGE and k8s TPU node auto-discovery, and --ml-diagnostics-image=\"\" ignores GCLUSTER_TELEMETRY_IMAGE so GKE uses the managed webhook).")
	SubmitCmd.Flags().IntVar(&mlDiagnosticsTelemetryPort, "ml-diagnostics-telemetry-port", k8s.DefaultTelemetryCollectorPort, "Prometheus metrics port exposed by the ML Diagnostics collector sidecar (requires --enable-ml-diagnostics with --ml-diagnostics-image or GCLUSTER_TELEMETRY_IMAGE on GKE; ports 8431-8438, 8471, 8476-8479, and 13133 are reserved).")
	SubmitCmd.Flags().StringVar(&gkeCustomTemplatesPath, "gke-custom-templates-path", "", "Path to a local directory containing custom GKE templates overrides.")

	_ = SubmitCmd.MarkFlagRequired("name")
}

func buildSubmitJobDefinitionBase(cmd *cobra.Command) orchestrator.JobDefinition {
	return orchestrator.JobDefinition{
		ImageName:                   imageName,
		BaseImage:                   baseImage,
		BuildContext:                buildContext,
		Platform:                    platform,
		CommandToRun:                commandToRun,
		ComputeType:                 computeType,
		DryRunManifest:              dryRunManifest,
		ProjectID:                   projectID,
		ClusterName:                 clusterName,
		ClusterLocation:             location,
		GKENamespace:                gkeNamespace,
		WorkloadName:                workloadName,
		KueueQueueName:              kueueQueueName,
		NumSlices:                   numSlices,
		NodesPerSlice:               numNodes,
		NumNodesSpecified:           cmd.Flags().Changed("num-nodes"),
		CPURequest:                  strings.TrimSpace(cpuRequest),
		MemoryRequest:               strings.TrimSpace(memoryRequest),
		MaxRestarts:                 restarts,
		PlacementPolicy:             placementPolicy,
		NodeConstraint:              nodeConstraint,
		RestartOnExitCodes:          restartOnExitCodes,
		ImagePullSecrets:            imagePullSecrets,
		ServiceAccountName:          serviceAccountName,
		Topology:                    strings.ToLower(strings.TrimSpace(topology)),
		GKEScheduler:                gkeScheduler,
		AwaitJobCompletion:          awaitJobCompletion,
		UseParallelContainers:       !gkeDisableParallelContainers,
		Timeout:                     timeout,
		PriorityClassName:           priority,
		Verbose:                     verbose,
		MLDiagnosticsEnabled:        enableMLDiagnostics,
		MLDiagnosticsImageSpecified: cmd.Flags().Changed("ml-diagnostics-image"),
		GKEMTCEnabled:               gkeMtcEnabled,
		GKEMTCRamdiskDirectory:      gkeMtcRamdiskDirectory,
		GkeCustomTemplatesPath:      gkeCustomTemplatesPath,
		GKENAPProvisioning:          gkeNapProvisioning,
		GKENAPReservation:           gkeNapReservation,
		IsPathwaysJob:               isPathwaysJob,
		Pathways:                    pathways,
		RawMounts:                   volumeStr,
		ImagePullSecretsSpecified:   cmd.Flags().Changed("image-pull-secret"),
	}
}

func validateK8sSubmitPreRun(cmd *cobra.Command) error {
	if cmd.Flags().Changed("gke-disable-parallel-containers") {
		return fmt.Errorf("--gke-disable-parallel-containers is a GKE-only flag and is not supported in Kubernetes (k8s) mode")
	}
	jobDef := buildSubmitJobDefinitionBase(cmd)
	if isPathwaysJob || hasChangedPathwaysFlags(cmd) {
		jobDef.IsPathwaysJob = true
	}
	return orchestrator.ValidateK8sSubmitJob(jobDef)
}

func runSubmitCmd(cmd *cobra.Command, args []string) error {
	if dryRunManifest != "" {
		if err := ensureDryRunDir(dryRunManifest); err != nil {
			return err
		}
	}

	ttlSeconds, err := parseDurationToSeconds(ttlAfterFinished, "--gke-ttl-after-finished")
	if err != nil {
		return err
	}

	gracePeriodSeconds, err := parseDurationToSeconds(gracePeriodStr, "--grace-period")
	if err != nil {
		return err
	}

	affinity := map[string]string{}
	if cpuAffinityStr != "" {
		affinity["cpu-affinity"] = cpuAffinityStr
	}

	if timeout != "-1s" {
		awaitJobCompletion = true
	}

	applyPathwaysSubmitDefaults(cmd)
	resolvedMLDiagImg, resolvedMLDiagPort := resolveSubmitMLDiagnostics(cmd)

	jobDef := buildSubmitJobDefinitionBase(cmd)
	jobDef.TtlSecondsAfterFinished = ttlSeconds
	jobDef.TerminationGracePeriodSeconds = gracePeriodSeconds
	jobDef.Affinity = affinity
	jobDef.MLDiagnosticsImage = resolvedMLDiagImg
	jobDef.MLDiagnosticsTelemetryPort = resolvedMLDiagPort
	jobDef.Env = parseEnvFlags(envVars)

	return orc.SubmitJob(jobDef)
}

func parseEnvFlags(envs []string) map[string]string {
	if len(envs) == 0 {
		return nil
	}
	res := make(map[string]string)
	for _, env := range envs {
		parts := strings.SplitN(env, "=", 2)
		if len(parts) == 2 {
			res[parts[0]] = parts[1]
		}
	}
	return res
}

func validateEnvFlags(envs []string) error {
	for _, env := range envs {
		parts := strings.SplitN(env, "=", 2)
		if len(parts) != 2 {
			return fmt.Errorf("invalid environment variable format: %q. Must be in KEY=VALUE format", env)
		}
		key := parts[0]
		if key == "" {
			return fmt.Errorf("invalid environment variable key in %q: key cannot be empty", env)
		}
		if !validEnvKeyRegex.MatchString(key) {
			return fmt.Errorf("invalid environment variable name: %q. Must conform to POSIX environment variable naming rules (letters, numbers, and underscores, cannot start with a digit)", key)
		}
	}
	return nil
}

func parseDurationToSeconds(dStr string, flagName string) (int, error) {
	trimmed := strings.TrimSpace(dStr)
	if trimmed == "" {
		return 0, fmt.Errorf("invalid duration format for %s: %q. Expected formats: 1h, 30m, 3600", flagName, dStr)
	}

	if d, err := time.ParseDuration(trimmed); err == nil {
		if d < 0 {
			return 0, fmt.Errorf("%s must be non-negative (got %q)", flagName, dStr)
		}
		if d%time.Second != 0 {
			return 0, fmt.Errorf("%s must be a whole number of seconds (got %q)", flagName, dStr)
		}
		secs := d / time.Second
		if secs > math.MaxInt32 {
			return 0, fmt.Errorf("%s must be at most %d seconds (got %q)", flagName, math.MaxInt32, dStr)
		}
		return int(secs), nil
	}

	seconds, err := strconv.Atoi(trimmed)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			return 0, fmt.Errorf("%s must be between 0 and %d seconds (got %q)", flagName, math.MaxInt32, dStr)
		}
		return 0, fmt.Errorf("invalid duration format for %s: %s. Expected formats: 1h, 30m, 3600", flagName, dStr)
	}
	if err := validateNonNegativeInt32(flagName, seconds); err != nil {
		return 0, err
	}
	return seconds, nil
}

const (
	maxWorkloadNameLen = 28
	maxLabelValueLen   = 63
	// JobSet labels Pathways pods with jobset.sigs.k8s.io/coordinator=<name>-pathways-head-0-0.<name>.
	pathwaysCoordinatorSuffix = "-pathways-head-0-0."
	// Longest Pathways name whose coordinator label still fits in a label value.
	maxPathwaysWorkloadNameLen     = (maxLabelValueLen - len(pathwaysCoordinatorSuffix)) / 2
	defaultElasticMaxSliceRestarts = 4000
	defaultSPSMaxSliceRestarts     = 1000000
	defaultSPSMaxRestarts          = 30
)

func applyPathwaysSubmitDefaults(cmd *cobra.Command) {
	if pathways.DeploySPS {
		if !cmd.Flags().Changed("pathways-max-slice-restarts") {
			pathways.MaxSliceRestarts = defaultSPSMaxSliceRestarts
		}
		if !cmd.Flags().Changed("restarts") {
			restarts = defaultSPSMaxRestarts
		}
	} else if (pathways.ElasticSlices > 0 || pathways.Headless) && !cmd.Flags().Changed("pathways-max-slice-restarts") {
		pathways.MaxSliceRestarts = defaultElasticMaxSliceRestarts
	}
	if pathways.RunSPSWorkload != "" && !cmd.Flags().Changed("restarts") {
		restarts = 0
	}
	pathways.ProxyEnv = parseEnvFlags(pathwaysProxyEnv)
	pathways.ServerEnv = parseEnvFlags(pathwaysServerEnv)
	pathways.WorkerEnv = parseEnvFlags(pathwaysWorkerEnv)
	pathways.SidecarEnv = parseEnvFlags(pathwaysSidecarEnv)
}

// isSPSTerminalRun reports whether --pathways-run-sps-workload runs the command on this machine (no image given).
func isSPSTerminalRun() bool {
	return pathways.RunSPSWorkload != "" && imageName == "" && baseImage == "" && buildContext == ""
}

func validateWorkloadName(name string, isPathways bool) error {
	if name == "" {
		return fmt.Errorf("--name cannot be empty")
	}
	if isPathways {
		if len(name) > maxPathwaysWorkloadNameLen {
			return fmt.Errorf("workload name cannot exceed %d characters for Pathways jobs: JobSet sets the label jobset.sigs.k8s.io/coordinator=%s%s%s (the name twice plus %q), and label values are limited to %d characters. The provided name %q has %d characters",
				maxPathwaysWorkloadNameLen, name, pathwaysCoordinatorSuffix, name, pathwaysCoordinatorSuffix, maxLabelValueLen, name, len(name))
		}
	} else if len(name) > maxWorkloadNameLen {
		return fmt.Errorf("workload name cannot exceed %d characters due to Kubernetes/GCE resource name limits. The provided name %q has %d characters", maxWorkloadNameLen, name, len(name))
	}
	return k8s.ValidateWorkloadName(name)
}

func validatePathwaysFlags(cmd *cobra.Command) error {
	if isPathwaysJob {
		if pathways.GCSLocation == "" && pathways.RunSPSWorkload == "" {
			return fmt.Errorf("pathways-gcs-location is required when using --pathways")
		}
		if pathways.ElasticSlices < 0 {
			return fmt.Errorf("--pathways-elastic-slices must be non-negative")
		}
		if err := validateNonNegativeInt32("--pathways-max-slice-restarts", pathways.MaxSliceRestarts); err != nil {
			return err
		}
		return orchestrator.ValidatePathwaysSidecarEnv(len(pathwaysSidecarEnv) > 0, pathways.ColocatedPythonSidecarImage)
	}
	if !reflect.DeepEqual(pathways, orchestrator.PathwaysJobDefinition{}) || hasPathwaysEnvFlags() || hasChangedPathwaysFlags(cmd) {
		return fmt.Errorf("pathways flags specified but --pathways flag is missing")
	}
	return nil
}

func hasPathwaysEnvFlags() bool {
	return len(pathwaysProxyEnv) > 0 || len(pathwaysServerEnv) > 0 || len(pathwaysWorkerEnv) > 0 || len(pathwaysSidecarEnv) > 0
}

// validateNonNegativeInt32 checks that a flag backed by a Kubernetes int32
// field falls within 0..math.MaxInt32.
func validateNonNegativeInt32(flagName string, value int) error {
	if value < 0 {
		return fmt.Errorf("%s must be non-negative (got %d)", flagName, value)
	}
	if int64(value) > math.MaxInt32 {
		return fmt.Errorf("%s must be at most %d (got %d)", flagName, math.MaxInt32, value)
	}
	return nil
}

func validateCPUResourceFlags(cmd *cobra.Command) error {
	if cmd.Flags().Changed("cpu") && strings.TrimSpace(cpuRequest) == "" {
		return fmt.Errorf("--cpu cannot be empty")
	}
	if cmd.Flags().Changed("memory") && strings.TrimSpace(memoryRequest) == "" {
		return fmt.Errorf("--memory cannot be empty")
	}
	return k8s.ValidateCPURequestPreflight(computeType, cpuRequest, memoryRequest, isPathwaysJob || pathways.HasMode(), hardware.IsKnownAccelerator(computeType), detectedOrchestratorType != orchestrator.TypeK8s)
}

var unsupportedRunSPSWorkloadFlags = []string{
	"compute-type",
	"num-nodes",
	"cpu",
	"memory",
	"topology",
	"pathways-server-image",
	"pathways-worker-image",
	"pathways-colocated-python-sidecar-image",
	"pathways-server-args",
	"pathways-worker-args",
	"pathways-server-env",
	"pathways-worker-env",
	"pathways-sidecar-env",
	"pathways-elastic-slices",
	"pathways-max-slice-restarts",
	"gke-mtc-enabled",
	"ml-diagnostics-image",
	"ml-diagnostics-telemetry-port",
}

func validateSPSModeFlags(cmd *cobra.Command) error {
	if pathways.RunSPSWorkload != "" && (pathways.DeploySPS || pathways.Headless) {
		return fmt.Errorf("--pathways-run-sps-workload cannot be used with --pathways-deploy-sps or --pathways-headless")
	}
	if isSPSTerminalRun() && len(volumeStr) > 0 {
		return fmt.Errorf("--mount requires --image or --base-image when used with --pathways-run-sps-workload")
	}
	if err := validateUnsupportedRunSPSWorkloadFlags(cmd); err != nil {
		return err
	}
	if err := validateDeploySPSFlags(); err != nil {
		return err
	}
	return validatePathwaysMountTargetFlags()
}

func validateUnsupportedRunSPSWorkloadFlags(cmd *cobra.Command) error {
	if pathways.RunSPSWorkload == "" || cmd == nil {
		return nil
	}
	for _, name := range unsupportedRunSPSWorkloadFlags {
		if f := cmd.Flags().Lookup(name); f != nil && f.Changed {
			return fmt.Errorf("--pathways-run-sps-workload connects to an existing SPS instance and cannot be used with --%s", name)
		}
	}
	return nil
}

func validatePathwaysMountTargetFlags() error {
	if len(volumeStr) == 0 || pathways.RunsWorkloadContainer() || pathways.HasColocatedSidecar() {
		return nil
	}
	if shouldDeferCustomPathwaysTemplateCheck(gkeCustomTemplatesPath) {
		return nil
	}
	return pathways.NoMountTargetError()
}

func shouldDeferCustomPathwaysTemplateCheck(customDir string) bool {
	dir := strings.TrimSpace(customDir)
	if dir == "" {
		return false
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return true
	}
	return k8s.HasCustomWorkloadTemplate(dir, k8s.PathwaysJobSetTemplate)
}

// validateDeploySPSFlags rejects flags that have no effect on an SPS instance, which runs no workload.
func validateDeploySPSFlags() error {
	if !pathways.DeploySPS {
		return nil
	}
	if pathways.Headless {
		return fmt.Errorf("--pathways-deploy-sps and --pathways-headless cannot be used together")
	}
	if imageName != "" || baseImage != "" || buildContext != "" || commandToRun != "" {
		return fmt.Errorf("--pathways-deploy-sps does not run a workload; remove --image, --base-image, --build-context and --command")
	}
	return nil
}

func hasChangedPathwaysFlags(cmd *cobra.Command) bool {
	if cmd == nil {
		return false
	}
	changed := false
	cmd.Flags().VisitAll(func(f *pflag.Flag) {
		if f.Changed && strings.HasPrefix(f.Name, "pathways-") {
			changed = true
		}
	})
	return changed
}

func validateImageFlags(ctx context.Context, projectID, location string) error {
	if pathways.Headless || pathways.DeploySPS || isSPSTerminalRun() {
		return nil
	}
	if err := validateImageSources(); err != nil {
		return err
	}
	return validateBuildContext(ctx, projectID, location)
}

func validateImageSources() error {
	if (imageName == "" && baseImage == "") || (buildContext != "" && baseImage == "") {
		return fmt.Errorf("either --image or --base-image must be provided")
	}
	if imageName != "" && buildContext != "" {
		return fmt.Errorf("--build-context cannot be provided when --image is used as no build is performed")
	}
	if baseImage != "" && buildContext == "" {
		return fmt.Errorf("a --build-context must be provided when --base-image is used for a Crane build")
	}
	return nil
}

func validateBuildContext(ctx context.Context, projectID, location string) error {
	if buildContext == "" {
		return nil
	}
	dest, err := imagebuilder.ResolveDestinationRepo(projectID, location, baseImage, os.Getenv("GCLUSTER_IMAGE_REPO"))
	if err != nil {
		if !errors.Is(err, imagebuilder.ErrMissingImageRepo) {
			return err
		}
		if projectID == "" && location == "" {
			return fmt.Errorf("GCLUSTER_IMAGE_REPO environment variable is required when using --build-context with base image %q. "+
				"Set GCLUSTER_IMAGE_REPO=<registry-host>/<repository> (or pass a --base-image hosted in a custom OCI registry)", baseImage)
		}
		return missingGARRepoError(ctx, projectID, location)
	}
	if dest.DerivedFromBase {
		logging.Info("GCLUSTER_IMAGE_REPO is not set; deriving destination repository %s from --base-image", dest.RepoPrefix)
	}
	if dest.IsGAR && os.Getenv("USER") == "" && os.Getenv("USERNAME") == "" {
		return fmt.Errorf("failed to determine user identity from environment (tried USER and USERNAME). This is required to ensure unique image tagging when using --build-context")
	}
	return nil
}

func missingGARRepoError(ctx context.Context, projectID, location string) error {
	suggestions, hasMore := lookupArtifactRegistryRepos(ctx, projectID, location)
	region := shell.ExtractRegion(location)

	projPrint := projectID
	if projPrint == "" {
		projPrint = "<PROJECT_ID>"
	}
	regPrint := region
	if regPrint == "" {
		regPrint = "<REGION>"
	}

	if len(suggestions) > 0 {
		reposStr := "'" + strings.Join(suggestions, "', '") + "'"
		if hasMore {
			reposStr += " (and more)"
		}
		return fmt.Errorf("GCLUSTER_IMAGE_REPO environment variable is required when using --build-context.\n\n"+
			"Available Docker repositories in project '%s' and region '%s' are: %s.\n\n"+
			"To view all repositories, you can run:\n\t> gcloud artifacts repositories list --project=%s --location=%s --filter=\"format=DOCKER\" --format=\"value(name.basename())\"\n\n"+
			"Please set your environment variable to one of these (e.g., export GCLUSTER_IMAGE_REPO=%s)",
			projPrint, regPrint, reposStr, projPrint, regPrint, suggestions[0])
	}
	return fmt.Errorf("GCLUSTER_IMAGE_REPO environment variable is required when using --build-context. "+
		"For Artifact Registry, set the repository name (e.g., export GCLUSTER_IMAGE_REPO=gcluster-repo); for another OCI registry, set <registry-host>/<repository> (e.g., export GCLUSTER_IMAGE_REPO=harbor.example.com/ml-team).\n\n"+
		"To see available Artifact Registry repositories manually, you can run:\n\t> gcloud artifacts repositories list --project=%s --location=%s --filter=\"format=DOCKER\" --format=\"value(name.basename())\"",
		projPrint, regPrint)
}

func validateGKENAPFlags() error {
	gkeNapProvisioning = strings.ToLower(gkeNapProvisioning)
	if gkeNapProvisioning != "" {
		validModels := []string{"on-demand", "spot", "reservation"}
		if !slices.Contains(validModels, gkeNapProvisioning) {
			return fmt.Errorf("invalid value %q for --gke-nap-provisioning. Allowed values: %s", gkeNapProvisioning, strings.Join(validModels, ", "))
		}

		if gkeNapProvisioning == "reservation" && gkeNapReservation == "" {
			return fmt.Errorf("--gke-nap-reservation is required when --gke-nap-provisioning=reservation")
		}
	}
	if gkeNapProvisioning != "reservation" && gkeNapReservation != "" {
		return fmt.Errorf("--gke-nap-reservation should only be provided when --gke-nap-provisioning=reservation")
	}

	return nil
}

func ensureDryRunDir(path string) error {
	if len(path) > 0 && os.IsPathSeparator(path[len(path)-1]) {
		return fmt.Errorf("the dry-run-out path %q must be a file path, not a directory path", path)
	}

	if fi, err := os.Stat(path); err == nil && fi.IsDir() {
		return fmt.Errorf("the dry-run-out path %q must be a file path, not a directory path", path)
	}

	dir := filepath.Dir(path)
	if _, err := os.Stat(dir); err != nil {
		if os.IsNotExist(err) {
			prompt := fmt.Sprintf("Directory %q does not exist. Would you like to create it?", dir)
			if shell.PromptYesNo(prompt) {
				if err := os.MkdirAll(dir, 0755); err != nil {
					return fmt.Errorf("failed to create directory %s: %w", dir, err)
				}
				return nil
			}
			return fmt.Errorf("directory %q does not exist. Please check your path for typos or create the directory manually", dir)
		}
		return fmt.Errorf("failed to check directory %s: %w", dir, err)
	}
	return nil
}

func validateRestartOnExitCodes(codes []int) error {
	for _, code := range codes {
		if code <= 0 || code > 255 {
			return fmt.Errorf("invalid exit code %d in --restart-on-exit-codes: exit codes must be between 1 and 255", code)
		}
	}
	return nil
}

func validateMLDiagnosticsFlags(cmd *cobra.Command) error {
	imgChanged := cmd.Flags().Changed("ml-diagnostics-image")
	portChanged := cmd.Flags().Changed("ml-diagnostics-telemetry-port")
	if !enableMLDiagnostics && (imgChanged || portChanged) {
		return fmt.Errorf("--ml-diagnostics-image and --ml-diagnostics-telemetry-port require --enable-ml-diagnostics")
	}
	if portChanged {
		return k8s.ValidateTelemetryPort(mlDiagnosticsTelemetryPort)
	}
	return nil
}

// resolveSubmitMLDiagnostics returns the collector image and metrics port for the job; the port is 0 unless
// --ml-diagnostics-telemetry-port was passed so the orchestrator can tell "default" from "explicit".
func resolveSubmitMLDiagnostics(cmd *cobra.Command) (string, int) {
	if !enableMLDiagnostics {
		return "", 0
	}
	port := 0
	if cmd.Flags().Changed("ml-diagnostics-telemetry-port") {
		port = mlDiagnosticsTelemetryPort
	}
	return strings.TrimSpace(mlDiagnosticsImage), port
}
