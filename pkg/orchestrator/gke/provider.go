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
	"fmt"
	"strings"
	"sync"

	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
)

var registerProvidersOnce sync.Once

func init() {
	RegisterProviders()
}

// RegisterProviders registers the GKE orchestrator provider once.
func RegisterProviders() {
	registerProvidersOnce.Do(func() {
		orchestrator.RegisterProvider(orchestrator.ProviderSpec{
			Type:           orchestrator.TypeGKE,
			Prerequisites:  []orchestrator.PrereqKind{orchestrator.PrereqGKE},
			ResolveContext: resolveGKEContext,
			Probe:          detectGKE,
			Factory:        newDetectedOrchestrator,
		})
	})
}

func newDetectedOrchestrator(_ orchestrator.Detection) orchestrator.JobOrchestrator {
	return NewGKEOrchestrator()
}

func gkeGuidance() k8s.Guidance {
	return k8s.Guidance{
		ClusterKind:            "GKE cluster",
		CancelCommand:          formatGKECancelCommand,
		WorkloadConsoleURL:     gkeWorkloadConsoleURL,
		MainOnlyLogsNotice:     gkeMainOnlyLogsNotice,
		TooManyLogStreamsError: gkeTooManyLogStreamsError,
	}
}

func formatGKECancelCommand(name, clusterName, location, projectID, ns string) string {
	parts := []string{"gcluster", "job", "cancel", name}
	if c := strings.TrimSpace(clusterName); c != "" {
		parts = append(parts, "--cluster", c)
	}
	if l := strings.TrimSpace(location); l != "" {
		parts = append(parts, "--location", l)
	}
	if p := strings.TrimSpace(projectID); p != "" {
		parts = append(parts, "--project", p)
	}
	if trimmedNS := strings.TrimSpace(ns); trimmedNS != "" {
		parts = append(parts, "--gke-namespace", trimmedNS)
	}
	return strings.Join(parts, " ")
}

func gkeWorkloadConsoleURL(clusterName, location, projectID, _, workloadName string) string {
	return fmt.Sprintf("https://console.cloud.google.com/kubernetes/workload/gke/%s/%s/details/%s?project=%s",
		location, clusterName, workloadName, projectID)
}

func gkeMainOnlyLogsNotice(name, namespace string, opts orchestrator.LogsOptions, podCount, _ int, _ bool) string {
	consoleURL := getCloudConsoleLogsURL(opts.ProjectID, opts.ClusterLocation, opts.ClusterName, namespace, name)
	return fmt.Sprintf("Job has %d pods (> %d). Defaulting to --main-only logs. To view logs from all pods, use the Google Cloud Console:\n%s", podCount, k8s.MaxLogRequests, consoleURL)
}

func gkeTooManyLogStreamsError(name, namespace string, opts orchestrator.LogsOptions, podCount, _ int, _ bool) error {
	consoleURL := getCloudConsoleLogsURL(opts.ProjectID, opts.ClusterLocation, opts.ClusterName, namespace, name)
	return fmt.Errorf("job '%s' has %d pods matching logs query, which exceeds the max fetch limit (%d). Please view logs directly in the Google Cloud Console:\n%s", name, podCount, k8s.MaxLogRequests, consoleURL)
}
