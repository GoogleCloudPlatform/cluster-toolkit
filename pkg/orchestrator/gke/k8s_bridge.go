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

package gke

import (
	"cmp"
	"fmt"
	"strings"
	"sync"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
)

var registerProvidersOnce sync.Once

func init() {
	RegisterProviders()
}

// RegisterProviders registers the GKE and generic Kubernetes orchestrator providers once.
func RegisterProviders() {
	registerProvidersOnce.Do(func() {
		orchestrator.RegisterProvider(orchestrator.ProviderSpec{
			Type:           orchestrator.TypeGKE,
			Prerequisites:  []orchestrator.PrereqKind{orchestrator.PrereqGKE},
			ResolveContext: resolveGKEContext,
			Probe:          detectGKE,
			Factory:        newDetectedOrchestrator,
		})
		// Temporary bridge until pure-Kubernetes domain files (cancel.go, kueue.go, infra_manager.go,
		// manifest_generator.go, scheduling.go) migrate to pkg/orchestrator/k8s in the follow-up PRs.
		orchestrator.RegisterProvider(orchestrator.ProviderSpec{
			Type:          orchestrator.TypeK8s,
			Prerequisites: []orchestrator.PrereqKind{orchestrator.PrereqKubectl},
			Factory:       newDetectedOrchestrator,
		})
	})
}

// newDetectedOrchestrator builds the orchestrator for a detected cluster type.
func newDetectedOrchestrator(det orchestrator.Detection) orchestrator.JobOrchestrator {
	g := NewGKEOrchestrator()
	g.mode = det.Type
	if det.Type == orchestrator.TypeK8s {
		g.client.ContextResolver = nil
		g.client.KubeContext = det.KubeContext
		g.client.KubeCluster = strings.TrimSpace(det.ClusterName)
	}
	return g
}

// k8sJobCLIFlags returns the --cluster and --gke-namespace flags that point a follow-up gcluster job command at
// the same Kubernetes cluster and namespace, with a leading space, or "" if neither is known.
func (g *GKEOrchestrator) k8sJobCLIFlags(clusterName, ns string) string {
	var parts []string
	if c := cmp.Or(strings.TrimSpace(clusterName), strings.TrimSpace(g.client.KubeCluster), strings.TrimSpace(g.client.KubeContext)); c != "" {
		parts = append(parts, "--cluster", c)
	}
	if n := cmp.Or(strings.TrimSpace(ns), strings.TrimSpace(g.client.Namespace)); n != "" {
		parts = append(parts, "--gke-namespace", n)
	}
	if len(parts) == 0 {
		return ""
	}
	return " " + strings.Join(parts, " ")
}

func (g *GKEOrchestrator) allPodsLogsCommand(namespace, name string, maxReqs int, follow, isBatchJob bool) string {
	selector := k8s.WorkloadPodSelector(name, isBatchJob)
	args := []string{"logs", "-n", namespace, "-l", selector, "--all-containers", "--prefix"}
	if follow {
		args = append(args, "-f")
	}
	args = append(args, fmt.Sprintf("--max-log-requests=%d", maxReqs), "--tail=-1")
	return k8s.KubectlCommandLine(g.client.KubeContext, args...)
}

func (g *GKEOrchestrator) printK8sSubmissionLinks(job orchestrator.JobDefinition) {
	flags := g.k8sJobCLIFlags(job.ClusterName, job.GKENamespace)
	logging.Info("Workload '%s' submitted. Run 'gcluster job logs %s%s' to stream logs or 'gcluster job inspect --name %s%s' for diagnostics.",
		job.WorkloadName, job.WorkloadName, flags, job.WorkloadName, flags)
}
