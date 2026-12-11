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

// In-process GCE Compute v1 resource-policy describe client with gcloud fallback,
// URI parsing, locality/workload validation, and per-session caching of found,
// not-found (404), and permission-denied (403) outcomes.

package gke

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"

	compute "google.golang.org/api/compute/v1"
)

// ErrResourcePolicyPermissionDenied indicates the caller lacks GCP IAM permissions to read the compute resource policy.
var ErrResourcePolicyPermissionDenied = errors.New("permission denied querying compute resource policy")

var computeRESTSpec = googleRESTSpec{
	apiService:          "compute",
	apiLabel:            "Compute API",
	endpointTemplate:    "https://compute.UNIVERSE_DOMAIN/compute/v1/",
	defaultUniverse:     googleDefaultUniverseDomain,
	mtlsEndpoint:        "https://compute.mtls.googleapis.com/compute/v1/",
	endpointOverrideEnv: "CLOUDSDK_API_ENDPOINT_OVERRIDES_COMPUTE",
	pathPrefix:          "/compute/v1",
	scope:               compute.ComputeReadonlyScope,
	maxResponseBytes:    1 << 20,
}

// parseResourcePolicyURI parses a GCE resource policy URI, URL, or plain name into its components.
// E.g.:
// - "my-policy" -> Name: "my-policy"
// - "projects/my-proj/regions/us-central1/resourcePolicies/my-policy" -> Project: "my-proj", Region: "us-central1", Name: "my-policy"
// - "https://www.googleapis.com/compute/v1/projects/my-proj/regions/us-central1/resourcePolicies/my-policy" -> Project: "my-proj", Region: "us-central1", Name: "my-policy"
func parseResourcePolicyURI(policyStr string) parsedResourcePolicy {
	policyStr = strings.TrimRight(strings.TrimSpace(policyStr), "/")
	if !strings.Contains(policyStr, "/") {
		if policyStr == "." || policyStr == ".." {
			return parsedResourcePolicy{}
		}
		return parsedResourcePolicy{Name: policyStr}
	}

	name := k8s.ExtractURIPart(policyStr, "resourcepolicies")
	if name == "." || name == ".." {
		name = ""
	}
	return parsedResourcePolicy{
		Project: k8s.ExtractURIPart(policyStr, "projects"),
		Region:  k8s.ExtractURIPart(policyStr, "regions"),
		Name:    name,
	}
}

func validateResourcePolicyLocality(parsed parsedResourcePolicy, projectID, clusterLocation string) error {
	if parsed.Project != "" && projectID != "" && !strings.EqualFold(parsed.Project, projectID) {
		return fmt.Errorf("placement policy %q belongs to project %q, but cluster is in project %q", parsed.Name, parsed.Project, projectID)
	}
	clusterRegion := shell.ExtractRegion(clusterLocation)
	if parsed.Region != "" && clusterRegion != "" && !strings.EqualFold(parsed.Region, clusterRegion) {
		return fmt.Errorf("placement policy %q belongs to region %q, but cluster is in region %q", parsed.Name, parsed.Region, clusterRegion)
	}
	return nil
}

func (g *GKEOrchestrator) validateWorkloadPlacementPolicy(name, region, projectID, expectedTopology string) error {
	policy, err := g.describeResourcePolicyCached(name, region, projectID)
	if err != nil {
		if errors.Is(err, ErrResourcePolicyPermissionDenied) {
			logging.Warn("Permission denied querying placement policy %q: %v. Proceeding without policy validation.", name, err)
			return nil
		}
		return fmt.Errorf("failed to describe placement policy %q: %w", name, err)
	}
	if policy == nil {
		return fmt.Errorf("placement policy %q does not exist in region %s (project %s)", name, region, projectID)
	}
	if policy.Type != "" && !strings.EqualFold(policy.Type, "HIGH_THROUGHPUT") {
		return fmt.Errorf("placement policy %q has type %q; expected %q", name, policy.Type, "HIGH_THROUGHPUT")
	}
	if !isStaticWorkloadPolicyMode(policy.AcceleratorTopologyMode) {
		return fmt.Errorf("placement policy %q has mode %q, which is incompatible with static multi-host workloads (expected AUTO_CONNECT or default static placement)", name, policy.AcceleratorTopologyMode)
	}
	if expectedTopology != "" && policy.AcceleratorTopology != "" && !strings.EqualFold(policy.AcceleratorTopology, expectedTopology) {
		return fmt.Errorf("placement policy %q has topology %q; expected %q", name, policy.AcceleratorTopology, expectedTopology)
	}
	return nil
}

func (d *defaultGCEResourcePolicyDescriber) DescribeResourcePolicy(ctx context.Context, projectID, region, policyName string) ([]byte, error) {
	resourcePath := fmt.Sprintf("/projects/%s/regions/%s/resourcePolicies/%s",
		url.PathEscape(strings.TrimSpace(projectID)),
		url.PathEscape(strings.TrimSpace(region)),
		url.PathEscape(strings.TrimSpace(policyName)),
	)
	return d.getREST(ctx, computeRESTSpec, resourcePath)
}

func (g *GKEOrchestrator) setResourcePolicyCache(shortPolicyName string, entry resourcePolicyCacheEntry) {
	if g.resourcePolicyCache == nil {
		g.resourcePolicyCache = make(map[string]resourcePolicyCacheEntry)
	}
	g.resourcePolicyCache[shortPolicyName] = entry
}

// describeResourcePolicyCached retrieves GCE resource policy metadata via Compute v1 REST (ADC)
// with gcloud fallback, caching 200 OK, 404 NotFound, and 403 PermissionDenied per session.
func (g *GKEOrchestrator) describeResourcePolicyCached(policyName, location, projectID string) (*GCEWorkloadPolicy, error) {
	shortPolicyName := parseResourcePolicyURI(policyName).Name
	region := strings.TrimSpace(shell.ExtractRegion(strings.TrimSpace(location)))
	projID := cmp.Or(strings.TrimSpace(projectID), strings.TrimSpace(g.projectID))
	if shortPolicyName == "" || region == "" || projID == "" {
		return nil, fmt.Errorf("cannot describe compute resource policy: policy=%q, region=%q, and project=%q must all be non-empty", shortPolicyName, region, projID)
	}
	if entry, found := g.resourcePolicyCache[shortPolicyName]; found {
		return entry.policy, entry.err
	}
	if g.resourcePolicyDescriber == nil {
		g.resourcePolicyDescriber = &defaultGCEResourcePolicyDescriber{}
	}

	ctx, cancel := context.WithTimeout(context.Background(), shell.DefaultCloudAPITimeout)
	defer cancel()
	raw, err := g.resourcePolicyDescriber.DescribeResourcePolicy(ctx, projID, region, shortPolicyName)
	cancel()
	switch {
	case err == nil:
		return g.parseAndCacheResourcePolicy(shortPolicyName, raw)
	case errors.Is(err, errGKEAPIFallbackToGCloud):
		return g.describeResourcePolicyViaGCloud(shortPolicyName, region, projID, err)
	case errors.Is(err, context.DeadlineExceeded):
		return nil, fmt.Errorf("timed out after %v while describing compute resource policy %q in region %s: %w", shell.DefaultCloudAPITimeout, shortPolicyName, region, err)
	case isGKEAPIStatus(err, http.StatusNotFound):
		g.setResourcePolicyCache(shortPolicyName, resourcePolicyCacheEntry{})
		return nil, nil
	default:
		return nil, fmt.Errorf("failed to describe compute resource policy %q in region %s: %w", shortPolicyName, region, err)
	}
}

func (g *GKEOrchestrator) describeResourcePolicyViaGCloud(shortPolicyName, region, projectID string, inProcessErr error) (*GCEWorkloadPolicy, error) {
	inProcessForbidden := isGKEAPIStatus(inProcessErr, http.StatusForbidden)
	res := g.client.Executor.ExecuteCommandWithTimeout(shell.DefaultCloudAPITimeout, "gcloud", "compute", "resource-policies", "describe", shortPolicyName, "--region="+region, "--project="+projectID, "--format=json")
	timeoutMsg := fmt.Sprintf("timed out after %v while describing compute resource policy %q in region %s", shell.DefaultCloudAPITimeout, shortPolicyName, region)
	if err := shell.HandleExecError(res, "gcloud", timeoutMsg); err != nil {
		// In ADC-only environments without gcloud installed, preserve the real in-process auth/IAM error.
		if isGCloudExecUnavailable(res) {
			if inProcessForbidden {
				return g.cacheInProcessForbidden(shortPolicyName, inProcessErr, fmt.Sprintf("gcloud unavailable: %v", res.Err))
			}
			if cause := formatInProcessFallbackCause(inProcessErr); cause != "" {
				return nil, fmt.Errorf("failed to describe compute resource policy %q: %s (and gcloud fallback is unavailable: %w)", shortPolicyName, cause, err)
			}
		}
		return nil, err
	}
	if res.ExitCode != 0 || res.Err != nil {
		return g.classifyResourcePolicyGCloudErr(shortPolicyName, region, projectID, k8s.CmdErrorText(res), inProcessErr)
	}
	return g.parseAndCacheResourcePolicy(shortPolicyName, []byte(res.Stdout))
}

func (g *GKEOrchestrator) cacheInProcessForbidden(shortPolicyName string, inProcessErr error, fallbackDetail string) (*GCEWorkloadPolicy, error) {
	cause := cmp.Or(formatInProcessFallbackCause(inProcessErr), "HTTP 403 from Compute API")
	return g.cacheResourcePolicyDenied(shortPolicyName, fmt.Sprintf("%s (%s)", cause, fallbackDetail))
}

func (g *GKEOrchestrator) cacheResourcePolicyDenied(shortPolicyName, detail string) (*GCEWorkloadPolicy, error) {
	permErr := fmt.Errorf("%w: %s", ErrResourcePolicyPermissionDenied, detail)
	g.setResourcePolicyCache(shortPolicyName, resourcePolicyCacheEntry{err: permErr})
	return nil, permErr
}

func (g *GKEOrchestrator) classifyResourcePolicyGCloudErr(shortPolicyName, region, projectID, stderr string, inProcessErr error) (*GCEWorkloadPolicy, error) {
	if isGCloudUnauthenticated(stderr) {
		if isGKEAPIStatus(inProcessErr, http.StatusForbidden) {
			return g.cacheInProcessForbidden(shortPolicyName, inProcessErr, fmt.Sprintf("gcloud fallback unauthenticated: %s", stderr))
		}
		detail := stderr
		if cause := formatInProcessFallbackCause(inProcessErr); cause != "" {
			detail = fmt.Sprintf("%s (and gcloud fallback failed: %s)", cause, stderr)
		}
		return nil, fmt.Errorf("failed to authenticate when describing compute resource policy %q in region %s (project %s): %s\n"+
			"To resolve this issue, configure Application Default Credentials ('gcloud auth application-default login') or authenticate gcloud ('gcloud auth login')",
			shortPolicyName, region, projectID, detail)
	}
	if isPermissionDenied(stderr) {
		return g.cacheResourcePolicyDenied(shortPolicyName, stderr)
	}
	if isGCloudNotFound(stderr) {
		g.setResourcePolicyCache(shortPolicyName, resourcePolicyCacheEntry{})
		return nil, nil
	}
	return nil, fmt.Errorf("gcloud compute resource-policies describe failed: %s\n"+
		"To resolve this issue:\n"+
		"  1. Check IAM: Ensure your GCP credentials have 'compute.resourcePolicies.get' permission (e.g., 'roles/compute.viewer').\n"+
		"  2. Verify Policy: Test manual access by running:\n"+
		"     gcloud compute resource-policies describe %s --region=%s --project=%s",
		stderr, shortPolicyName, region, projectID)
}

func (g *GKEOrchestrator) parseAndCacheResourcePolicy(shortPolicyName string, rawBytes []byte) (*GCEWorkloadPolicy, error) {
	var raw gceResourcePolicyRaw
	if err := json.Unmarshal(rawBytes, &raw); err != nil {
		return nil, fmt.Errorf("failed to parse resource policy json: %w", err)
	}
	policy := &GCEWorkloadPolicy{
		Name:                    raw.Name,
		Region:                  raw.Region,
		AcceleratorTopology:     raw.WorkloadPolicy.AcceleratorTopology,
		AcceleratorTopologyMode: raw.WorkloadPolicy.AcceleratorTopologyMode,
		Type:                    raw.WorkloadPolicy.Type,
	}
	g.setResourcePolicyCache(shortPolicyName, resourcePolicyCacheEntry{policy: policy})
	return policy, nil
}
