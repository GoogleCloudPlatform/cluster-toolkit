// Copyright 2026 "Google LLC"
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
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
)

var gkeGatewayClaimPrefixes = []string{gcsFuseGatewayPrefix + "-", filestoreGatewayPrefix + "-"}

// CancelJob deletes a job from the cluster by name, waits for any owned dynamic TPU slices to tear down,
// and reclaims unused gcluster-managed storage gateways.
func (g *GKEOrchestrator) CancelJob(name string, opts orchestrator.CancelOptions) error {
	g.client.Namespace = opts.GKENamespace
	if err := g.configureKubectl(opts.ClusterName, opts.ClusterLocation, opts.ProjectID); err != nil {
		return err
	}
	var cfg k8s.CancelConfig
	if g.mode != orchestrator.TypeK8s {
		cfg.ExtraGatewayClaimPrefixes = gkeGatewayClaimPrefixes
		cfg.SkipSliceTeardownProbe = true
	}
	return g.client.CancelJob(name, opts, cfg)
}
