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

// In-process GKE Container v1 REST API cluster describe client with gcloud fallback
// and zonal-to-regional discovery. Shared REST transport helpers live in google_rest.go.

package gke

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/shell"

	container "google.golang.org/api/container/v1"
)

const (
	containerDefaultEndpointTemplate = "https://container.UNIVERSE_DOMAIN/"
	containerDefaultMTLSEndpoint     = "https://container.mtls.googleapis.com/"
	maxClusterDescribeResponseBytes  = 16 << 20
)

var containerRESTSpec = googleRESTSpec{
	apiService:          "container",
	apiLabel:            "Container API",
	endpointTemplate:    containerDefaultEndpointTemplate,
	defaultUniverse:     googleDefaultUniverseDomain,
	mtlsEndpoint:        containerDefaultMTLSEndpoint,
	endpointOverrideEnv: "CLOUDSDK_API_ENDPOINT_OVERRIDES_CONTAINER",
	pathPrefix:          "/v1",
	scope:               container.CloudPlatformScope,
	maxResponseBytes:    maxClusterDescribeResponseBytes,
}

func (d *defaultGKEClusterDescriber) describeCluster(ctx context.Context, projectID, location, clusterName string) ([]byte, error) {
	resourcePath := fmt.Sprintf("/projects/%s/locations/%s/clusters/%s",
		url.PathEscape(strings.TrimSpace(projectID)),
		url.PathEscape(strings.TrimSpace(location)),
		url.PathEscape(strings.TrimSpace(clusterName)),
	)
	return d.getREST(ctx, containerRESTSpec, resourcePath)
}

func (g *GKEOrchestrator) getClusterDescriber() gkeClusterDescriber {
	if g.clusterDescriber == nil {
		g.clusterDescriber = &defaultGKEClusterDescriber{}
	}
	return g.clusterDescriber
}

func clusterDescribeTimeoutMsg(clusterName, locationDesc string) string {
	return fmt.Sprintf("timed out after %v while trying to reach GKE cluster '%s' in %s. Please check your network connection", shell.DefaultCloudAPITimeout, clusterName, locationDesc)
}

func clusterDescribePermissionErr(clusterName, projectID string) error {
	return fmt.Errorf("your account lacks the required permission to access cluster '%s' in project '%s'. Please ask your project administrator to grant you the Kubernetes Engine Viewer role (roles/container.viewer)", clusterName, projectID)
}

func (g *GKEOrchestrator) describeGKECluster(clusterName, location, projectID string) ([]byte, string, error) {
	loc := strings.TrimSpace(location)
	d := g.getClusterDescriber()
	raw, err := callClusterDescribeWithTimeout(d, projectID, loc, clusterName)
	if err == nil {
		return raw, loc, nil
	}
	if errors.Is(err, errGKEAPIFallbackToGCloud) {
		return g.describeGKEClusterViaGCloud(clusterName, loc, projectID, true, err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, "", fmt.Errorf("%s: %w", clusterDescribeTimeoutMsg(clusterName, fmt.Sprintf("'%s'", loc)), err)
	}
	if isGKEAPIStatus(err, http.StatusNotFound) && shell.ExtractRegion(loc) != loc {
		return g.describeGKEClusterRegionalFallbackAPI(d, clusterName, loc, projectID, err)
	}
	return nil, "", fmt.Errorf("failed to describe GKE cluster %s: %s", clusterName, err.Error())
}

func callClusterDescribeWithTimeout(d gkeClusterDescriber, projectID, location, clusterName string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), shell.DefaultCloudAPITimeout)
	defer cancel()
	return d.describeCluster(ctx, projectID, location, clusterName)
}

func (g *GKEOrchestrator) describeGKEClusterRegionalFallbackAPI(d gkeClusterDescriber, clusterName, zone, projectID string, primaryErr error) ([]byte, string, error) {
	region := shell.ExtractRegion(zone)
	logging.Info("Failed to find cluster in zone %s. Trying fallback to region %s...", zone, region)
	fallbackRaw, fallbackErr := callClusterDescribeWithTimeout(d, projectID, region, clusterName)
	if fallbackErr == nil {
		logRegionalFallbackWarning(clusterName, zone, region)
		return fallbackRaw, region, nil
	}
	if errors.Is(fallbackErr, errGKEAPIFallbackToGCloud) {
		return g.describeGKEClusterViaGCloud(clusterName, zone, projectID, false, fallbackErr)
	}
	if errors.Is(fallbackErr, context.DeadlineExceeded) {
		return nil, "", fmt.Errorf("%s: %w", clusterDescribeTimeoutMsg(clusterName, fmt.Sprintf("fallback region '%s'", region)), fallbackErr)
	}
	detail := primaryErr.Error()
	if !isGKEAPIStatus(fallbackErr, http.StatusNotFound) {
		detail = fallbackErr.Error()
	}
	return nil, "", fmt.Errorf("failed to describe GKE cluster %s in zone %s and fallback region %s: %s", clusterName, zone, region, detail)
}

func logRegionalFallbackWarning(clusterName, zone, region string) {
	logging.Warn("Cluster '%s' is a regional cluster in '%s'. Found it by falling back from zone '%s'. "+
		"Note: This does NOT restrict your job to '%s'. To run specifically in '%s', "+
		"please use the '--node-constraint topology.kubernetes.io/zone=%s' flag.",
		clusterName, region, zone, zone, zone, zone)
}

func (g *GKEOrchestrator) runGCloudDescribeCluster(clusterName, location, projectID string) shell.CommandResult {
	return g.client.Executor.ExecuteCommandWithTimeout(shell.DefaultCloudAPITimeout, "gcloud", "container", "clusters", "describe", clusterName,
		"--location", location,
		"--project", projectID,
		"--format=json")
}

func formatGCloudUnauthErr(clusterName, stderr string, inProcessErr error) error {
	if cause := formatInProcessFallbackCause(inProcessErr); cause != "" {
		return fmt.Errorf("failed to describe GKE cluster %s: %s (and gcloud fallback failed: %s)", clusterName, cause, stderr)
	}
	return fmt.Errorf("failed to describe GKE cluster %s: %s", clusterName, stderr)
}

func handleGCloudDescribeExecOrAuthErr(res shell.CommandResult, clusterName, locationDesc, projectID string, inProcessErr error) error {
	inProcessForbidden := isGKEAPIStatus(inProcessErr, http.StatusForbidden)
	if err := shell.HandleExecError(res, "gcloud", clusterDescribeTimeoutMsg(clusterName, locationDesc)); err != nil {
		// In ADC-only environments without gcloud installed, preserve the real in-process auth/IAM error.
		if isGCloudExecUnavailable(res) {
			if inProcessForbidden {
				return clusterDescribePermissionErr(clusterName, projectID)
			}
			if cause := formatInProcessFallbackCause(inProcessErr); cause != "" {
				return fmt.Errorf("failed to describe GKE cluster %s: %s (and gcloud fallback is unavailable: %w)", clusterName, cause, err)
			}
		}
		return err
	}
	if res.ExitCode != 0 {
		if isGCloudUnauthenticated(res.Stderr) {
			if inProcessForbidden {
				return clusterDescribePermissionErr(clusterName, projectID)
			}
			return formatGCloudUnauthErr(clusterName, res.Stderr, inProcessErr)
		}
		if isPermissionDenied(res.Stderr) || strings.Contains(res.Stderr, "403") {
			return clusterDescribePermissionErr(clusterName, projectID)
		}
	}
	return nil
}

func (g *GKEOrchestrator) describeGKEClusterViaGCloud(clusterName, location, projectID string, logZoneFallback bool, inProcessErr error) ([]byte, string, error) {
	res := g.runGCloudDescribeCluster(clusterName, location, projectID)
	if err := handleGCloudDescribeExecOrAuthErr(res, clusterName, fmt.Sprintf("'%s'", location), projectID, inProcessErr); err != nil {
		return nil, "", err
	}
	if res.ExitCode == 0 {
		return []byte(res.Stdout), location, nil
	}
	region := shell.ExtractRegion(location)
	if region == location {
		return nil, "", fmt.Errorf("failed to describe GKE cluster %s: %s", clusterName, res.Stderr)
	}
	if logZoneFallback {
		logging.Info("Failed to find cluster in zone %s. Trying fallback to region %s...", location, region)
	}
	fallbackRes := g.runGCloudDescribeCluster(clusterName, region, projectID)
	if err := handleGCloudDescribeExecOrAuthErr(fallbackRes, clusterName, fmt.Sprintf("fallback region '%s'", region), projectID, inProcessErr); err != nil {
		return nil, "", err
	}
	if fallbackRes.ExitCode != 0 {
		detail := res.Stderr
		if !isGCloudNotFound(fallbackRes.Stderr) && strings.TrimSpace(fallbackRes.Stderr) != "" {
			detail = fallbackRes.Stderr
		}
		return nil, "", fmt.Errorf("failed to describe GKE cluster %s in zone %s and fallback region %s: %s", clusterName, location, region, detail)
	}
	logRegionalFallbackWarning(clusterName, location, region)
	return []byte(fallbackRes.Stdout), region, nil
}
