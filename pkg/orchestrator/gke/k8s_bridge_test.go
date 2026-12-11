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
	"strings"
	"testing"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
)

func TestDetectedOrchestratorConfiguresModeAndClient(t *testing.T) {
	t.Parallel()
	gkeOrc := newDetectedOrchestrator(orchestrator.Detection{Type: orchestrator.TypeGKE}).(*GKEOrchestrator)
	if gkeOrc.mode != orchestrator.TypeGKE {
		t.Errorf("GKE mode = %q, want %q", gkeOrc.mode, orchestrator.TypeGKE)
	}
	if gkeOrc.client == nil || gkeOrc.client.ContextResolver == nil {
		t.Fatalf("GKE client missing GKE ContextResolver: %+v", gkeOrc.client)
	}

	k8sOrc := newDetectedOrchestrator(orchestrator.Detection{Type: orchestrator.TypeK8s, KubeContext: "kind-dev", ClusterName: " dev "}).(*GKEOrchestrator)
	if k8sOrc.mode != orchestrator.TypeK8s {
		t.Errorf("K8s mode = %q, want %q", k8sOrc.mode, orchestrator.TypeK8s)
	}
	if k8sOrc.client == nil || k8sOrc.client.ContextResolver != nil {
		t.Fatalf("K8s client should have nil ContextResolver: %+v", k8sOrc.client)
	}
	if k8sOrc.client.KubeContext != "kind-dev" || k8sOrc.client.KubeCluster != "dev" {
		t.Errorf("Kubernetes (KubeContext, KubeCluster) = (%q, %q), want (kind-dev, dev)", k8sOrc.client.KubeContext, k8sOrc.client.KubeCluster)
	}
	for name, g := range map[string]*GKEOrchestrator{"GKE": gkeOrc, "Kubernetes": k8sOrc} {
		g.client.SetLocalQueueClusterQueue("default", "lq-1", "cq-1")
		g.resourcePolicyCache = map[string]resourcePolicyCacheEntry{"policy-a": {}}
		g.resetClusterContextCaches()
		if len(g.resourcePolicyCache) != 0 {
			t.Errorf("%s orchestrator did not clear owned caches on resetClusterContextCaches (resourcePolicyCache=%v)", name, g.resourcePolicyCache)
		}
		if _, err := g.client.LookupLocalQueueClusterQueue("lq-1", "default"); err == nil {
			t.Errorf("%s orchestrator did not clear client Kueue caches on resetClusterContextCaches", name)
		}
	}
}

func TestK8sJobCLIFlagsAndSubmissionLinks(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		kubeCluster, kubeContext, ns string
		clusterArg, nsArg            string
		want                         string
	}{
		{name: "nothing known", want: ""},
		{name: "explicit arguments win", kubeCluster: "kc", kubeContext: "ctx", ns: "default", clusterArg: " c1 ", nsArg: " team ", want: " --cluster c1 --gke-namespace team"},
		{name: "falls back to the selected cluster", kubeCluster: "kc", kubeContext: "ctx", want: " --cluster kc"},
		{name: "falls back to the context and namespace", kubeContext: "ctx", ns: "ml", want: " --cluster ctx --gke-namespace ml"},
	} {
		g := newTestOrchestrator(orchestrator.TypeK8s, func(o *GKEOrchestrator) {
			o.client.KubeCluster, o.client.KubeContext, o.client.Namespace = tc.kubeCluster, tc.kubeContext, tc.ns
		})
		if got := g.client.JobCLIFlags(tc.clusterArg, tc.nsArg); got != tc.want {
			t.Errorf("%s: JobCLIFlags() = %q, want %q", tc.name, got, tc.want)
		}
	}

	snap, restore := logging.CaptureForTesting(t)
	defer restore()
	g := newTestOrchestrator(orchestrator.TypeK8s, func(o *GKEOrchestrator) { o.client.KubeContext = "kind-dev" })
	g.printK8sSubmissionLinks(orchestrator.JobDefinition{WorkloadName: "job-a", GKENamespace: "team"})
	infoLogs, _ := snap()
	want := "Workload 'job-a' submitted. Run 'gcluster job logs job-a --cluster kind-dev --gke-namespace team' to stream logs or 'gcluster job inspect --name job-a --cluster kind-dev --gke-namespace team' for diagnostics."
	if !strings.Contains(infoLogs, want) {
		t.Errorf("printK8sSubmissionLinks() logged:\n%s\nwant a line containing:\n%s", infoLogs, want)
	}
	cmd := g.client.AllPodsLogsCommand("ml", "t3-job", 10, true, true)
	if !strings.Contains(cmd, `"gcluster.google.com/workload=t3-job,batch.kubernetes.io/job-name=t3-job"`) || !strings.Contains(cmd, " -f ") {
		t.Errorf("AllPodsLogsCommand(follow, batch) = %q", cmd)
	}
}
