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

package k8s

import (
	"cmp"
	"fmt"
	"hpc-toolkit/pkg/imagebuilder"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/shell"
	"os"
	"strings"
	"time"

	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// DisableKueueEnvVar pins Kueue off for the current submission.
const DisableKueueEnvVar = "GCLUSTER_DISABLE_KUEUE"

// DisableJobSetEnvVar pins JobSet off for the current submission (forces Tier-3 batch/v1 Job).
const DisableJobSetEnvVar = "GCLUSTER_DISABLE_JOBSET"

func defaultContextResolver(cfg *clientcmdapi.Config, clusterName, _, _ string) (string, *clientcmdapi.Context, string, bool) {
	return orchestrator.ResolveContext(cfg, clusterName)
}

// NewClient constructs a Kubernetes Client wired to contextResolver (defaulting to orchestrator.ResolveContext when nil).
func NewClient(contextResolver ContextResolver) *Client {
	if contextResolver == nil {
		contextResolver = defaultContextResolver
	}
	return &Client{
		Executor:        &defaultExecutor{},
		ContextResolver: contextResolver,
	}
}

// SetContext pins KubeContext and clears context-scoped caches and managed dynamic client state.
// A freshly probed HTTP client for ctxName is preserved so callers can probe before pinning without
// rebuilding the transport.
func (c *Client) SetContext(ctxName string) {
	if ctxName == "" || c.probedContext != ctxName {
		c.ClearProbedClient()
	}
	c.resetStorageCaches()
	c.resetAPICaches()
	c.Addons = AddonPlan{}
	c.clearManagedDynamicClient()
	c.KubeContext = ctxName
}

// resetAPICaches clears cluster-scoped API discovery and read caches without disturbing submission-wide
// add-on plans when a client is swapped.
func (c *Client) resetAPICaches() {
	c.gvrCache.reset()
	c.Inventory = nil
	c.resetTPUSliceAPICache()
	c.jobSetAPIProbed = false
	c.jobSetAPIPresent = false
	c.jobSetAPIContext = ""
	c.resetKueueCaches()
}

func (c *Client) resetKueueCachesLocked() {
	c.kueueAPIVer = ""
	c.kueueTopologyAPIVer = ""
	c.localQueueClusterQueues = make(map[string]string)
	c.resourceFlavorsCached = false
	c.resourceFlavors = nil
}

func (c *Client) resetKueueCaches() {
	c.kueueMu.Lock()
	c.resetKueueCachesLocked()
	c.kueueMu.Unlock()
}

// ResetContextCaches clears all cluster-scoped caches whenever kubectl switches contexts.
func (c *Client) ResetContextCaches() {
	c.ClearProbedClient()
	c.resetStorageCaches()
	c.resetAPICaches()
	c.Addons = AddonPlan{}
}

// ResetSubmissionState clears the per-submission state so a reused client starts every submission
// without a stale add-on plan, node inventory, storage check, connectivity probe, Kueue cache, or TPU Slice API probe result.
func (c *Client) ResetSubmissionState() {
	c.Addons = AddonPlan{}
	c.githubProbed = false
	c.githubOnline = false
	c.resetStorageCaches()
	c.resetAPICaches()
}

// clusterKind returns the human-readable cluster kind from Guidance, defaulting to "Kubernetes cluster".
func (c *Client) clusterKind() string {
	return cmp.Or(strings.TrimSpace(c.Guidance.ClusterKind), "Kubernetes cluster")
}

// jobCLIFlags returns the --cluster and --gke-namespace flags that point a follow-up gcluster job command at
// the same Kubernetes cluster and namespace, with a leading space, or "" if neither is known.
func (c *Client) jobCLIFlags(clusterName, ns string) string {
	var parts []string
	if cl := cmp.Or(strings.TrimSpace(clusterName), strings.TrimSpace(c.KubeCluster), strings.TrimSpace(c.KubeContext)); cl != "" {
		parts = append(parts, "--cluster", cl)
	}
	if n := cmp.Or(strings.TrimSpace(ns), strings.TrimSpace(c.Namespace)); n != "" {
		parts = append(parts, "--gke-namespace", n)
	}
	if len(parts) == 0 {
		return ""
	}
	return " " + strings.Join(parts, " ")
}

// allPodsLogsCommand renders a kubectl logs command for all pods of a JobSet or standalone batch/v1 Job.
func (c *Client) allPodsLogsCommand(namespace, name string, maxReqs int, follow, isBatchJob bool) string {
	selector := workloadPodSelector(name, isBatchJob)
	args := []string{"logs", "-n", namespace, "-l", selector, "--all-containers", "--prefix"}
	if follow {
		args = append(args, "-f")
	}
	args = append(args, fmt.Sprintf("--max-log-requests=%d", maxReqs), "--tail=-1")
	return KubectlCommandLine(c.KubeContext, args...)
}

// FormatCancelCommand returns the platform-formatted gcluster job cancel command hint.
func (c *Client) FormatCancelCommand(name, clusterName, location, projectID, ns string) string {
	if c.Guidance.CancelCommand != nil {
		return c.Guidance.CancelCommand(name, clusterName, location, projectID, ns)
	}
	return fmt.Sprintf("gcluster job cancel %s%s", name, c.jobCLIFlags(clusterName, ns))
}

// workloadConsoleURL returns a platform workload console URL when configured, or "" on generic Kubernetes.
func (c *Client) workloadConsoleURL(clusterName, location, projectID, ns, workloadName string) string {
	if c.Guidance.WorkloadConsoleURL != nil {
		return c.Guidance.WorkloadConsoleURL(clusterName, location, projectID, ns, workloadName)
	}
	return ""
}

// mainOnlyLogsNotice returns the guidance notice when logs default to --main-only above MaxLogRequests.
func (c *Client) mainOnlyLogsNotice(name, ns string, opts orchestrator.LogsOptions, podCount, streamCount int, isBatchJob bool) string {
	if c.Guidance.MainOnlyLogsNotice != nil {
		return c.Guidance.MainOnlyLogsNotice(name, ns, opts, podCount, streamCount, isBatchJob)
	}
	cmdLine := c.allPodsLogsCommand(ns, name, streamCount, opts.Follow, isBatchJob)
	return fmt.Sprintf("Job has %d pods (> %d). Defaulting to --main-only logs. To view logs from all pods, run '%s'.", podCount, MaxLogRequests, cmdLine)
}

// tooManyLogStreamsError returns the error when --main-only=false exceeds MaxLogRequests.
func (c *Client) tooManyLogStreamsError(name, ns string, opts orchestrator.LogsOptions, podCount, streamCount int, isBatchJob bool) error {
	if c.Guidance.TooManyLogStreamsError != nil {
		return c.Guidance.TooManyLogStreamsError(name, ns, opts, podCount, streamCount, isBatchJob)
	}
	cmdLine := c.allPodsLogsCommand(ns, name, streamCount, opts.Follow, isBatchJob)
	verb := "fetch"
	if opts.Follow {
		verb = "stream"
	}
	return fmt.Errorf("job %q has %d pods matching logs query, which exceeds the max fetch limit (%d). Omit --main-only=false to %s only the main pod's logs, or %s all logs directly via '%s'", name, podCount, MaxLogRequests, verb, verb, cmdLine)
}

// labelScheme returns the discovered cluster label scheme, or SchemeAuto when inventory has not been loaded.
func (c *Client) labelScheme() LabelScheme {
	if c.Inventory != nil {
		return c.Inventory.LabelScheme
	}
	return SchemeAuto
}

func (c *Client) Getenv() func(string) string {
	if c.Connectivity != nil && c.Connectivity.Getenv != nil {
		return c.Connectivity.Getenv
	}
	return os.Getenv
}

// Sleep pauses for d, using SleepFunc when configured for hermetic testing.
func (c *Client) Sleep(d time.Duration) {
	if c.SleepFunc != nil {
		c.SleepFunc(d)
		return
	}
	time.Sleep(d)
}

func (c *Client) IsEnvTruthy(key string) bool {
	raw := c.Getenv()(key)
	v, ok := shell.ParseBoolEnv(raw)
	if !ok && strings.TrimSpace(raw) != "" {
		logging.Warn("Ignoring unrecognized boolean value %q for %s (expected 1/true/yes/on or 0/false/no/off)", raw, key)
	}
	return v
}

func (c *Client) JobSetEnabled() bool {
	if !c.Addons.Resolved {
		return !c.IsEnvTruthy(DisableJobSetEnvVar)
	}
	return c.Addons.JobSetEnabled
}

func (c *Client) KueueEnabled() bool {
	if !c.Addons.Resolved {
		return !c.IsEnvTruthy(DisableKueueEnvVar)
	}
	return c.Addons.KueueEnabled
}

// configureK8sContext pins the kubeconfig context for a generic Kubernetes cluster, matched by context or
// cluster name; an empty clusterName keeps the pinned context or falls back to the current-context.
func (c *Client) configureK8sContext(clusterName string) error {
	c.ClearProbedClient()
	trimmed := strings.TrimSpace(clusterName)
	if strings.TrimSpace(c.KubeContext) != "" && (trimmed == "" || trimmed == c.KubeCluster || trimmed == c.KubeContext) {
		c.SetContext(c.KubeContext)
		return nil
	}
	cfg, err := c.LoadKubeconfig()
	if err != nil {
		c.SetContext("")
		c.KubeCluster = ""
		return fmt.Errorf("failed to load kubeconfig: %w", err)
	}
	if name, _, resolvedCluster, ok := orchestrator.ResolveContext(cfg, trimmed); ok {
		c.SetContext(name)
		if trimmed != "" {
			c.KubeCluster = trimmed
		} else {
			c.KubeCluster = resolvedCluster
		}
		return nil
	}
	c.SetContext("")
	c.KubeCluster = ""
	if trimmed != "" {
		return fmt.Errorf("kubeconfig context or cluster %q was not found; check 'kubectl config get-contexts'", trimmed)
	}
	if dangling := orchestrator.DanglingCurrentContext(cfg); dangling != "" {
		return fmt.Errorf("kubeconfig current-context %q was not found; run 'kubectl config get-contexts' or pass --cluster <context>", dangling)
	}
	return fmt.Errorf("no current-context configured in kubeconfig; run 'kubectl config use-context <context>' or pass --cluster <context>")
}

func (c *Client) resolveBuildTargetNamespace(explicitNS, clusterName, location, projectID string, dryRun bool) (string, error) {
	if ns := strings.TrimSpace(explicitNS); ns != "" {
		return ns, nil
	}
	ns, err := c.CurrentNamespace(clusterName, location, projectID)
	if err != nil {
		if dryRun {
			return "default", nil
		}
		return "", fmt.Errorf("failed to resolve target namespace for image build: %w", err)
	}
	return ns, nil
}

// BuildContainerImage returns the pre-existing image or builds an image on top of job.BaseImage via Crane.
func (c *Client) BuildContainerImage(job orchestrator.JobDefinition) (string, error) {
	if job.DryRunManifest != "" {
		if job.BaseImage != "" {
			logging.Info("[Dry Run] Skipping Crane build, generating predicted URI...")
			targetNS, err := c.resolveBuildTargetNamespace(job.GKENamespace, job.ClusterName, job.ClusterLocation, job.ProjectID, true)
			if err != nil {
				return "", err
			}
			return imagebuilder.GenerateImageName(job.ProjectID, job.ClusterLocation, targetNS, job.WorkloadName, job.BaseImage, "")
		}
		if job.ImageName != "" {
			logging.Info("[Dry Run] Using pre-existing container image: %s", job.ImageName)
			return job.ImageName, nil
		}
	}

	if job.BaseImage != "" {
		logging.Info("Building container image using Crane (Go implementation) on top of %s...", job.BaseImage)

		targetNS, err := c.resolveBuildTargetNamespace(job.GKENamespace, job.ClusterName, job.ClusterLocation, job.ProjectID, false)
		if err != nil {
			return "", err
		}

		ignorePatterns := []string{
			".git", ".terraform", ".ghpc", ".ansible", "vendor", "bin", "pkg", "node_modules", "*.log", "tmp/", ".DS_Store", "__pycache__",
		}

		ignoreMatcher, err := imagebuilder.ReadDockerignorePatterns(job.BuildContext, ignorePatterns)
		if err != nil {
			return "", fmt.Errorf("failed to read .dockerignore patterns: %w", err)
		}

		fullImageName, err := imagebuilder.BuildContainerImageFromBaseImage(
			job.ProjectID,
			job.ClusterLocation,
			targetNS,
			job.WorkloadName,
			job.BaseImage,
			job.BuildContext,
			job.Platform,
			ignoreMatcher,
		)
		if err != nil {
			return "", fmt.Errorf("crane-based image build failed: %w", err)
		}
		logging.Info("Built image will be available at: %s", fullImageName)
		return fullImageName, nil
	} else if job.ImageName != "" {
		logging.Info("Using pre-existing container image: %s", job.ImageName)
		return job.ImageName, nil
	}
	return "", fmt.Errorf("either --image or --base-image must be provided")
}
