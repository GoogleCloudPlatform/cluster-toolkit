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
	"fmt"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/shell"
	"os"
	"strings"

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
		Executor:        &DefaultExecutor{},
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
	c.ResetAPICaches()
	c.Addons = AddonPlan{}
	c.clearManagedDynamicClient()
	c.KubeContext = ctxName
}

// ResetAPICaches clears cluster-scoped API discovery and read caches without disturbing submission-wide
// add-on plans when a client is swapped.
func (c *Client) ResetAPICaches() {
	c.gvrCache.reset()
	c.Inventory = nil
	c.resetTPUSliceAPICache()
}

// ResetContextCaches clears all cluster-scoped caches whenever kubectl switches contexts.
func (c *Client) ResetContextCaches() {
	c.ClearProbedClient()
	c.resetStorageCaches()
	c.ResetAPICaches()
	c.Addons = AddonPlan{}
}

// ResetSubmissionState clears the per-submission state so a reused client starts every submission
// without a stale add-on plan, node inventory, storage check, or TPU Slice API probe result.
func (c *Client) ResetSubmissionState() {
	c.Addons = AddonPlan{}
	c.Inventory = nil
	c.resetStorageCaches()
	c.resetTPUSliceAPICache()
}

// LabelScheme returns the discovered cluster label scheme, or SchemeAuto when inventory has not been loaded.
func (c *Client) LabelScheme() LabelScheme {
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

func (c *Client) IsEnvTruthy(key string) bool {
	v, _ := shell.ParseBoolEnv(c.Getenv()(key))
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

// ConfigureK8sContext pins the kubeconfig context for a generic Kubernetes cluster, matched by context or
// cluster name; an empty clusterName keeps the pinned context or falls back to the current-context.
func (c *Client) ConfigureK8sContext(clusterName string) error {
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
