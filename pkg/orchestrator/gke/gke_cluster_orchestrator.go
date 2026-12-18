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

package gke

import (
	"encoding/json"
	"fmt"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// ListEnvironments discovers all available target environments.
func (g *GKEOrchestrator) ListEnvironments(opts orchestrator.ListOptions) ([]orchestrator.ClusterStatus, error) {
	result := g.client.Executor.ExecuteCommandWithTimeout(shell.DefaultCloudAPITimeout, "gcloud", "container", "clusters", "list", "--project", opts.ProjectID, "--format=json")
	if err := shell.HandleExecError(result, "gcloud", fmt.Sprintf("timed out after %v while listing GKE clusters. Please check your network connection", shell.DefaultCloudAPITimeout)); err != nil {
		return nil, err
	}
	if result.ExitCode != 0 {
		return nil, fmt.Errorf("gcloud container clusters list failed: %s", shell.CmdErrorText(result))
	}

	var clusters []orchestrator.ClusterStatus
	if err := json.Unmarshal([]byte(result.Stdout), &clusters); err != nil {
		return nil, fmt.Errorf("failed to unmarshal clusters list: %w", err)
	}

	return clusters, nil
}

// GetClusterInfo shows summarized status of the current target cluster's resources.
func (g *GKEOrchestrator) GetClusterInfo(name string, opts orchestrator.ListOptions) (string, error) {
	raw, _, err := g.describeGKECluster(name, opts.ClusterLocation, opts.ProjectID)
	if err != nil {
		return "", err
	}

	var cluster gkeCluster
	if err := json.Unmarshal(raw, &cluster); err != nil {
		return "", fmt.Errorf("failed to unmarshal cluster describe: %w", err)
	}

	return cluster.String(), nil
}

func (g *GKEOrchestrator) runGCloudDescribeClusterYAML(clusterName, location, projectID string) shell.CommandResult {
	return g.client.Executor.ExecuteCommandWithTimeout(shell.DefaultCloudAPITimeout, "gcloud", "container", "clusters", "describe",
		"--location="+location,
		"--project="+projectID,
		"--format=yaml",
		"--",
		clusterName)
}

// DescribeEnvironment details the specific environment exhaustively.
func (g *GKEOrchestrator) DescribeEnvironment(name string, opts orchestrator.ListOptions) (string, error) {
	loc := strings.TrimSpace(opts.ClusterLocation)
	result := g.runGCloudDescribeClusterYAML(name, loc, opts.ProjectID)
	if err := handleGCloudDescribeExecOrAuthErr(result, name, fmt.Sprintf("'%s'", loc), opts.ProjectID, nil); err != nil {
		return "", err
	}
	if result.ExitCode == 0 {
		return result.Stdout, nil
	}
	region := shell.ExtractRegion(loc)
	if region == loc {
		return "", fmt.Errorf("gcloud container clusters describe failed: %s", shell.SanitizeErrorText(shell.CmdErrorText(result)))
	}
	logging.Info("Failed to find cluster in zone %s. Trying fallback to region %s...", loc, region)
	fallbackRes := g.runGCloudDescribeClusterYAML(name, region, opts.ProjectID)
	if err := handleGCloudDescribeExecOrAuthErr(fallbackRes, name, fmt.Sprintf("fallback region '%s'", region), opts.ProjectID, nil); err != nil {
		return "", err
	}
	if fallbackRes.ExitCode != 0 {
		detail := shell.CmdErrorText(result)
		if fallbackStderr := strings.TrimSpace(fallbackRes.Stderr); fallbackStderr != "" && !isGCloudNotFound(fallbackStderr) {
			detail = fallbackStderr
		}
		return "", fmt.Errorf("gcloud container clusters describe failed in zone %s and fallback region %s: %s", loc, region, shell.SanitizeErrorText(detail))
	}
	return fallbackRes.Stdout, nil
}

// ListVolumes discovers and lists available storage options (PVCs labeled ghpc_role=file-system).
func (g *GKEOrchestrator) ListVolumes(opts orchestrator.ListOptions) ([]orchestrator.VolumeStatus, error) {
	if opts.ClusterName == "" || opts.ClusterLocation == "" {
		return nil, fmt.Errorf("cluster name and location are required to list volumes")
	}
	resolvedLocation, err := g.Initialize(opts.ClusterName, opts.ClusterLocation, opts.ProjectID)
	if err != nil {
		return nil, err
	}
	if err := g.configureKubectl(opts.ClusterName, resolvedLocation, opts.ProjectID); err != nil {
		return nil, err
	}
	// Query PVCs with the managed role label
	result := g.client.KubectlWithTimeout(shell.DefaultCloudAPITimeout, "get", "pvc", "--all-namespaces", "-l", "ghpc_role=file-system", "-o", "json", k8s.KubectlReadTimeout)
	if result.ExitCode != 0 {
		return nil, fmt.Errorf("kubectl get pvc failed: %s", shell.CmdErrorText(result))
	}

	var pvcList corev1.PersistentVolumeClaimList
	if err := json.Unmarshal([]byte(result.Stdout), &pvcList); err != nil {
		return nil, fmt.Errorf("failed to unmarshal PVC list: %w", err)
	}

	var volumes []orchestrator.VolumeStatus
	for _, pvc := range pvcList.Items {
		volType := "Standard"
		if module, ok := pvc.Labels["ghpc_module"]; ok {
			volType = module
		} else if sc := pvc.Spec.StorageClassName; sc != nil {
			volType = *sc
		}

		volumes = append(volumes, orchestrator.VolumeStatus{
			Name:    pvc.Name,
			Type:    volType,
			Cluster: opts.ClusterName,
		})
	}

	return volumes, nil
}
