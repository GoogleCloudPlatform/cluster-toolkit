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
	"errors"
	"fmt"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"os"
	"slices"
	"strings"
	"testing"

	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/shell"

	compute "google.golang.org/api/compute/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8syaml "sigs.k8s.io/yaml"
)

type parsedTestClusterQueue struct {
	Metadata map[string]any `json:"metadata"`
	Status   map[string]any `json:"status"`
	Spec     struct {
		ResourceGroups []struct {
			CoveredResources []string `json:"coveredResources"`
			Flavors          []struct {
				Name      string `json:"name"`
				Resources []struct {
					Name         string `json:"name"`
					NominalQuota any    `json:"nominalQuota"`
				} `json:"resources"`
			} `json:"flavors"`
		} `json:"resourceGroups"`
	} `json:"spec"`
}

func parseTestClusterQueueYAML(t *testing.T, rawYAML string) parsedTestClusterQueue {
	t.Helper()
	var cq parsedTestClusterQueue
	if err := k8syaml.Unmarshal([]byte(rawYAML), &cq); err != nil {
		t.Fatalf("failed to parse ClusterQueue YAML: %v\n%s", err, rawYAML)
	}
	if len(cq.Spec.ResourceGroups) == 0 {
		t.Fatalf("parsed ClusterQueue missing resourceGroups:\n%s", rawYAML)
	}
	return cq
}

func newPathwaysAlignmentHarness(t *testing.T, cqJSON, rfListJSON string, writeFn func(verb, content string) shell.CommandResult) (*GKEOrchestrator, *k8stest.MockKubeClient, *[]string, *[]string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	var writtenVerbs, writtenContents []string
	kc := &k8stest.MockKubeClient{
		Namespace:  "default",
		GetCounts:  make(map[string]int),
		ListCounts: make(map[string]int),
		Objects: map[string][]unstructured.Unstructured{
			"localqueues":     {testLocalQueueObject("default", "user-queue", "cluster-queue")},
			"clusterqueues":   {k8stest.UnstructuredFromJSON(t, cqJSON)},
			"resourceflavors": testUnstructuredListFromJSON(t, rfListJSON),
		},
	}
	kc.ApplyFunc = func(gvr schema.GroupVersionResource, ns string, obj *unstructured.Unstructured) error {
		if obj.GetKind() == "ResourceFlavor" {
			if ns != "" || gvr.Resource != "resourceflavors" {
				t.Errorf("ResourceFlavor ApplyFunc got (gvr=%v, ns=%q), want cluster-scoped resourceflavors", gvr, ns)
			}
		}
		b, err := k8syaml.Marshal(obj.Object)
		if err != nil {
			return err
		}
		content := string(b)
		writtenVerbs = append(writtenVerbs, "apply")
		writtenContents = append(writtenContents, content)
		if writeFn != nil {
			res := writeFn("apply", content)
			if res.ExitCode != 0 {
				return errors.New(strings.TrimSpace(res.Stderr + "\n" + res.Stdout))
			}
		}
		return nil
	}
	mock := &mockExecutor{
		executeCommandFunc: func(name string, args ...string) shell.CommandResult {
			fullCmd := name + " " + strings.Join(args, " ")
			if !strings.Contains(fullCmd, "kubectl replace -f") {
				t.Errorf("unexpected kubectl subprocess during KubeClient-backed alignment: %q", fullCmd)
				return shell.CommandResult{ExitCode: 1, Stderr: "unexpected subprocess"}
			}
			b, _ := os.ReadFile(kubectlApplyFileArg(args))
			content := string(b)
			writtenVerbs = append(writtenVerbs, "replace")
			writtenContents = append(writtenContents, content)
			if writeFn != nil {
				return writeFn("replace", content)
			}
			return shell.CommandResult{ExitCode: 0}
		},
	}
	orc := newTestGKEOrchestrator(mock)
	orc.client.KubeClient = kc
	orc.client.Namespace = "default"
	return orc, kc, &writtenVerbs, &writtenContents
}

func TestEnsurePathwaysFlavorAlignment_AlreadyAligned(t *testing.T) {
	cqJSON := `{"apiVersion":"kueue.x-k8s.io/v1beta2","kind":"ClusterQueue","metadata":{"name":"cluster-queue"},"spec":{"resourceGroups":[{"coveredResources":["google.com/tpu","cpu","memory"],"flavors":[{"name":"pathways-flavor","resources":[{"name":"cpu","nominalQuota":480}]},{"name":"flavor-tpu-v6e-slice","resources":[{"name":"google.com/tpu","nominalQuota":"16"}]}]}]}}`
	rfJSON := `{"items":[{"metadata":{"name":"pathways-flavor"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"cpu-np"}}},{"metadata":{"name":"flavor-tpu-v6e-slice"},"spec":{"nodeLabels":{"cloud.google.com/gke-tpu-accelerator":"tpu-v6e-slice"}}}]}`
	orc, _, writtenVerbs, _ := newPathwaysAlignmentHarness(t, cqJSON, rfJSON, nil)
	orc.resolvedHeadNodePool = "cpu-np"

	if err := orc.ensurePathwaysFlavorAlignment("user-queue", "default"); err != nil {
		t.Fatalf("ensurePathwaysFlavorAlignment failed: %v", err)
	}
	if len(*writtenVerbs) != 0 {
		t.Errorf("expected 0 writes when already aligned, got %v", *writtenVerbs)
	}
}

func TestEnsurePathwaysFlavorAlignment_StaleCpuNpUpdatedInPlace(t *testing.T) {
	cqJSON := `{"apiVersion":"kueue.x-k8s.io/v1beta2","kind":"ClusterQueue","metadata":{"name":"cluster-queue"},"spec":{"resourceGroups":[{"coveredResources":["google.com/tpu","cpu","memory"],"flavors":[{"name":"pathways-flavor","resources":[{"name":"cpu","nominalQuota":480}]},{"name":"flavor-tpu-v6e-slice","resources":[{"name":"google.com/tpu","nominalQuota":"16"}]}]}]}}`
	rfJSON := `{"items":[{"metadata":{"name":"pathways-flavor"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"cpu-np"}}},{"metadata":{"name":"flavor-tpu-v6e-slice"},"spec":{"nodeLabels":{"cloud.google.com/gke-tpu-accelerator":"tpu-v6e-slice"}}}]}`
	orc, _, writtenVerbs, writtenContents := newPathwaysAlignmentHarness(t, cqJSON, rfJSON, nil)
	orc.resolvedHeadNodePool = "pathways-np"
	orc.clusterDesc.NodePools = []gkeJobNodePool{{Name: "system"}, {Name: "pathways-np"}}

	if err := orc.ensurePathwaysFlavorAlignment("user-queue", "default"); err != nil {
		t.Fatalf("ensurePathwaysFlavorAlignment failed: %v", err)
	}
	if !slices.Equal(*writtenVerbs, []string{"apply"}) {
		t.Fatalf("writes = %v, want [apply] (in-place pathways-flavor update only)", *writtenVerbs)
	}
	if !strings.Contains((*writtenContents)[0], "name: pathways-flavor") || !strings.Contains((*writtenContents)[0], "cloud.google.com/gke-nodepool: pathways-np") {
		t.Errorf("unexpected ResourceFlavor manifest:\n%s", (*writtenContents)[0])
	}
}

func TestEnsurePathwaysFlavorAlignment_DualPoolPreservesExistingFlavor(t *testing.T) {
	cqJSON := `{"apiVersion":"kueue.x-k8s.io/v1beta2","kind":"ClusterQueue","metadata":{"name":"cluster-queue","uid":"uid-1","resourceVersion":"101"},"spec":{"resourceGroups":[{"coveredResources":["google.com/tpu","cpu","memory"],"flavors":[{"name":"pathways-flavor","resources":[{"name":"google.com/tpu","nominalQuota":"0"},{"name":"cpu","nominalQuota":480},{"name":"memory","nominalQuota":"2000G"}]},{"name":"flavor-tpu-v6e-slice","resources":[{"name":"google.com/tpu","nominalQuota":"16"}]}]}]},"status":{"pendingWorkloads":0}}`
	rfJSON := `{"items":[{"metadata":{"name":"pathways-flavor"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"cpu-np"}}},{"metadata":{"name":"flavor-tpu-v6e-slice"},"spec":{"nodeLabels":{"cloud.google.com/gke-tpu-accelerator":"tpu-v6e-slice"}}}]}`
	orc, _, writtenVerbs, writtenContents := newPathwaysAlignmentHarness(t, cqJSON, rfJSON, nil)
	orc.resolvedHeadNodePool = "pathways-np"
	orc.clusterDesc.NodePools = []gkeJobNodePool{{Name: "cpu-np"}, {Name: "pathways-np"}}

	if err := orc.ensurePathwaysFlavorAlignment("user-queue", "default"); err != nil {
		t.Fatalf("ensurePathwaysFlavorAlignment failed: %v", err)
	}
	if !slices.Equal(*writtenVerbs, []string{"apply", "replace"}) {
		t.Fatalf("writes = %v, want [apply replace]", *writtenVerbs)
	}
	if !strings.Contains((*writtenContents)[0], "name: pathways-flavor-pathways-np") || !strings.Contains((*writtenContents)[0], "cloud.google.com/gke-nodepool: pathways-np") {
		t.Errorf("unexpected new ResourceFlavor manifest:\n%s", (*writtenContents)[0])
	}
	cq := parseTestClusterQueueYAML(t, (*writtenContents)[1])
	if cq.Metadata["resourceVersion"] != "101" {
		t.Errorf("expected resourceVersion preserved for replace, got %v", cq.Metadata["resourceVersion"])
	}
	if _, hasUID := cq.Metadata["uid"]; hasUID || len(cq.Status) != 0 {
		t.Errorf("expected status and uid stripped from ClusterQueue:\n%s", (*writtenContents)[1])
	}
	flavors := cq.Spec.ResourceGroups[0].Flavors
	if got := []string{flavors[0].Name, flavors[1].Name, flavors[2].Name}; !slices.Equal(got, []string{"pathways-flavor-pathways-np", "pathways-flavor", "flavor-tpu-v6e-slice"}) {
		t.Fatalf("flavor order = %v, want [pathways-flavor-pathways-np pathways-flavor flavor-tpu-v6e-slice]", got)
	}
}

func TestEnsurePathwaysFlavorAlignment_ForbiddenReadsSkipped(t *testing.T) {
	cqJSON := `{"apiVersion":"kueue.x-k8s.io/v1beta2","kind":"ClusterQueue","metadata":{"name":"cluster-queue"},"spec":{"resourceGroups":[{"coveredResources":["cpu","memory"],"flavors":[{"name":"pathways-flavor","resources":[{"name":"cpu","nominalQuota":480}]}]}]}}`
	rfJSON := `{"items":[{"metadata":{"name":"pathways-flavor"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"cpu-np"}}}]}`
	for _, resource := range []string{"localqueues", "clusterqueues", "resourceflavors"} {
		t.Run("forbidden_"+resource, func(t *testing.T) {
			orc, kc, writtenVerbs, _ := newPathwaysAlignmentHarness(t, cqJSON, rfJSON, nil)
			orc.resolvedHeadNodePool = "pathways-np"
			forbErr := apierrors.NewForbidden(schema.GroupResource{Group: "kueue.x-k8s.io", Resource: resource}, "cluster-queue", errors.New("denied"))
			if resource == "resourceflavors" {
				kc.ListErrs = map[string]error{resource: forbErr}
			} else {
				kc.GetErrs = map[string]error{resource: forbErr}
			}
			if err := orc.ensurePathwaysFlavorAlignment("user-queue", "default"); err != nil {
				t.Fatalf("expected nil on 403 reading %s, got: %v", resource, err)
			}
			if len(*writtenVerbs) != 0 {
				t.Errorf("expected 0 writes on 403 reading %s, got %v", resource, *writtenVerbs)
			}
		})
	}
}

func TestEnsurePathwaysFlavorAlignment_SplitCPUMemoryResourceGroupsReturnsError(t *testing.T) {
	cqJSON := `{"apiVersion":"kueue.x-k8s.io/v1beta2","kind":"ClusterQueue","metadata":{"name":"cluster-queue"},"spec":{"resourceGroups":[{"coveredResources":["cpu"],"flavors":[{"name":"pathways-flavor","resources":[{"name":"cpu","nominalQuota":"480"}]}]},{"coveredResources":["memory"],"flavors":[{"name":"pathways-flavor-mem","resources":[{"name":"memory","nominalQuota":"2000G"}]}]}]}}`
	rfJSON := `{"items":[{"metadata":{"name":"pathways-flavor"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"cpu-np"}}},{"metadata":{"name":"pathways-flavor-mem"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"cpu-np"}}}]}`
	orc, _, writtenVerbs, _ := newPathwaysAlignmentHarness(t, cqJSON, rfJSON, nil)
	orc.resolvedHeadNodePool = "pathways-np"

	err := orc.ensurePathwaysFlavorAlignment("user-queue", "default")
	if err == nil || !strings.Contains(err.Error(), "splits cpu and memory") {
		t.Fatalf("err = %v, want split resourceGroups error", err)
	}
	if len(*writtenVerbs) != 0 {
		t.Errorf("expected 0 writes on split resourceGroups, got %v", *writtenVerbs)
	}
}

func TestEnsurePathwaysFlavorAlignment_EdgeCases(t *testing.T) {
	t.Run("empty clusterDesc preserves existing pathways-flavor", func(t *testing.T) {
		cqJSON := `{"apiVersion":"kueue.x-k8s.io/v1beta2","kind":"ClusterQueue","metadata":{"name":"cluster-queue"},"spec":{"resourceGroups":[{"coveredResources":["google.com/tpu","cpu","memory"],"flavors":[{"name":"pathways-flavor","resources":[{"name":"cpu","nominalQuota":480},{"name":"memory","nominalQuota":"2000G"}]},{"name":"flavor-tpu-v6e-slice","resources":[{"name":"google.com/tpu","nominalQuota":"16"}]}]}]}}`
		rfJSON := `{"items":[{"metadata":{"name":"pathways-flavor"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"cpu-np"}}}]}`
		orc, _, writtenVerbs, writtenContents := newPathwaysAlignmentHarness(t, cqJSON, rfJSON, nil)
		orc.resolvedHeadNodePool = "pathways-np"

		if err := orc.ensurePathwaysFlavorAlignment("user-queue", "default"); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !slices.Equal(*writtenVerbs, []string{"apply", "replace"}) || !strings.Contains((*writtenContents)[0], "name: pathways-flavor-pathways-np") {
			t.Fatalf("expected new pool-specific flavor preserving pathways-flavor, got verbs=%v contents=%v", *writtenVerbs, *writtenContents)
		}
	})

	t.Run("reorders existing matching flavor before accelerator", func(t *testing.T) {
		cqJSON := `{"apiVersion":"kueue.x-k8s.io/v1beta2","kind":"ClusterQueue","metadata":{"name":"cluster-queue"},"spec":{"resourceGroups":[{"coveredResources":["google.com/tpu","cpu","memory"],"flavors":[{"name":"custom-accel","resources":[{"name":"google.com/tpu","nominalQuota":"16"},{"name":"cpu","nominalQuota":"999999"},{"name":"memory","nominalQuota":"999999T"}]},{"name":"pathways-flavor","resources":[{"name":"google.com/tpu","nominalQuota":"0"},{"name":"cpu","nominalQuota":480},{"name":"memory","nominalQuota":"2000G"}]}]}]}}`
		rfJSON := `{"items":[{"metadata":{"name":"custom-accel"},"spec":{"nodeLabels":{"cloud.google.com/gke-tpu-accelerator":"tpu-v6e-slice"}}},{"metadata":{"name":"pathways-flavor"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"cpu-np"}}}]}`
		orc, _, writtenVerbs, writtenContents := newPathwaysAlignmentHarness(t, cqJSON, rfJSON, nil)
		orc.resolvedHeadNodePool = "cpu-np"

		if err := orc.ensurePathwaysFlavorAlignment("user-queue", "default"); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !slices.Equal(*writtenVerbs, []string{"replace"}) {
			t.Fatalf("writes = %v, want [replace]", *writtenVerbs)
		}
		cq := parseTestClusterQueueYAML(t, (*writtenContents)[0])
		if got := cq.Spec.ResourceGroups[0].Flavors[0].Name; got != "pathways-flavor" {
			t.Errorf("first flavor = %q, want pathways-flavor", got)
		}
	})

	t.Run("pool name containing tpu and zero quantity 0m are idempotent", func(t *testing.T) {
		cqJSON := `{"apiVersion":"kueue.x-k8s.io/v1beta2","kind":"ClusterQueue","metadata":{"name":"cluster-queue"},"spec":{"resourceGroups":[{"coveredResources":["google.com/tpu","cpu","memory"],"flavors":[{"name":"pathways-flavor-tpu-head-np","resources":[{"name":"google.com/tpu","nominalQuota":"0m"},{"name":"cpu","nominalQuota":480},{"name":"memory","nominalQuota":"2000G"}]},{"name":"pathways-flavor","resources":[{"name":"google.com/tpu","nominalQuota":"0"},{"name":"cpu","nominalQuota":480},{"name":"memory","nominalQuota":"2000G"}]},{"name":"flavor-tpu-v6e-slice","resources":[{"name":"google.com/tpu","nominalQuota":"16"}]}]}]}}`
		rfJSON := `{"items":[{"metadata":{"name":"pathways-flavor-tpu-head-np"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"tpu-head-np"}}},{"metadata":{"name":"pathways-flavor"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"cpu-np"}}},{"metadata":{"name":"flavor-tpu-v6e-slice"},"spec":{"nodeLabels":{"cloud.google.com/gke-tpu-accelerator":"tpu-v6e-slice"}}}]}`
		for _, pool := range []string{"tpu-head-np", "cpu-np"} {
			orc, _, writtenVerbs, _ := newPathwaysAlignmentHarness(t, cqJSON, rfJSON, nil)
			orc.resolvedHeadNodePool = pool
			if err := orc.ensurePathwaysFlavorAlignment("user-queue", "default"); err != nil {
				t.Fatalf("pool %s err: %v", pool, err)
			}
			if len(*writtenVerbs) != 0 {
				t.Errorf("expected 0 writes for idempotent pool %q, got %v", pool, *writtenVerbs)
			}
		}
	})
}

func TestEnsurePathwaysFlavorAlignment_LabelLessAndWrongLabelCases(t *testing.T) {
	t.Run("label-less flavor-default does not satisfy alignment when group has gke-nodepool key", func(t *testing.T) {
		cqJSON := `{"apiVersion":"kueue.x-k8s.io/v1beta2","kind":"ClusterQueue","metadata":{"name":"cluster-queue","resourceVersion":"42"},"spec":{"resourceGroups":[{"coveredResources":["google.com/tpu","cpu","memory"],"flavors":[{"name":"pathways-flavor","resources":[{"name":"google.com/tpu","nominalQuota":"0"},{"name":"cpu","nominalQuota":"480"},{"name":"memory","nominalQuota":"2000G"}]},{"name":"flavor-default","resources":[{"name":"google.com/tpu","nominalQuota":"0"},{"name":"cpu","nominalQuota":"100"},{"name":"memory","nominalQuota":"200G"}]},{"name":"flavor-tpu-v6e-slice","resources":[{"name":"google.com/tpu","nominalQuota":"16"}]}]}]}}`
		rfJSON := `{"items":[{"metadata":{"name":"pathways-flavor"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"cpu-np"}}},{"metadata":{"name":"flavor-default"},"spec":{}},{"metadata":{"name":"flavor-tpu-v6e-slice"},"spec":{"nodeLabels":{"cloud.google.com/gke-tpu-accelerator":"tpu-v6e-slice"}}}]}`
		orc, _, writtenVerbs, writtenContents := newPathwaysAlignmentHarness(t, cqJSON, rfJSON, nil)
		orc.resolvedHeadNodePool = "pathways-np"
		orc.clusterDesc.NodePools = []gkeJobNodePool{{Name: "cpu-np"}, {Name: "pathways-np"}}

		cqObj := k8stest.UnstructuredFromJSON(t, cqJSON)
		if err := orc.ensurePathwaysFlavorAlignmentForCQ("cluster-queue", &cqObj); err != nil {
			t.Fatalf("ensurePathwaysFlavorAlignmentForCQ failed: %v", err)
		}
		if !slices.Equal(*writtenVerbs, []string{"apply", "replace"}) || !strings.Contains((*writtenContents)[0], "name: pathways-flavor-pathways-np") {
			t.Fatalf("expected pathways-flavor-pathways-np created and CQ replaced, got verbs=%v", *writtenVerbs)
		}
	})

	t.Run("label-less pre-accelerator flavor satisfies alignment when group has no gke-nodepool key", func(t *testing.T) {
		cqJSON := `{"apiVersion":"kueue.x-k8s.io/v1beta2","kind":"ClusterQueue","metadata":{"name":"cluster-queue","resourceVersion":"42"},"spec":{"resourceGroups":[{"coveredResources":["google.com/tpu","cpu","memory"],"flavors":[{"name":"default-flavor","resources":[{"name":"google.com/tpu","nominalQuota":"0"},{"name":"cpu","nominalQuota":"480"},{"name":"memory","nominalQuota":"2000G"}]},{"name":"flavor-tpu-v6e-slice","resources":[{"name":"google.com/tpu","nominalQuota":"16"}]}]}]}}`
		rfJSON := `{"items":[{"metadata":{"name":"default-flavor"},"spec":{}},{"metadata":{"name":"flavor-tpu-v6e-slice"},"spec":{"nodeLabels":{"cloud.google.com/gke-tpu-accelerator":"tpu-v6e-slice"}}}]}`
		orc, _, writtenVerbs, _ := newPathwaysAlignmentHarness(t, cqJSON, rfJSON, nil)
		orc.resolvedHeadNodePool = "pathways-np"

		cqObj := k8stest.UnstructuredFromJSON(t, cqJSON)
		if err := orc.ensurePathwaysFlavorAlignmentForCQ("cluster-queue", &cqObj); err != nil {
			t.Fatalf("ensurePathwaysFlavorAlignmentForCQ failed: %v", err)
		}
		if len(*writtenVerbs) != 0 {
			t.Errorf("expected 0 writes when group has no gke-nodepool key, got %v", *writtenVerbs)
		}
	})

	t.Run("label-less pathways-flavor is preserved rather than relabeled in place", func(t *testing.T) {
		cqJSON := `{"apiVersion":"kueue.x-k8s.io/v1beta2","kind":"ClusterQueue","metadata":{"name":"cluster-queue","resourceVersion":"77"},"spec":{"resourceGroups":[{"coveredResources":["google.com/tpu","cpu","memory"],"flavors":[{"name":"pathways-flavor","resources":[{"name":"google.com/tpu","nominalQuota":"0"},{"name":"cpu","nominalQuota":"480"},{"name":"memory","nominalQuota":"2000G"}]},{"name":"flavor-tpu-v6e-slice","resources":[{"name":"google.com/tpu","nominalQuota":"16"}]}]}]}}`
		rfJSON := `{"items":[{"metadata":{"name":"pathways-flavor"},"spec":{}},{"metadata":{"name":"flavor-tpu-v6e-slice"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"tpu-np","cloud.google.com/gke-tpu-accelerator":"tpu-v6e-slice"}}}]}`
		orc, _, writtenVerbs, writtenContents := newPathwaysAlignmentHarness(t, cqJSON, rfJSON, nil)
		orc.resolvedHeadNodePool = "pathways-np"
		orc.clusterDesc.NodePools = []gkeJobNodePool{{Name: "pathways-np"}, {Name: "tpu-np"}}

		cqObj := k8stest.UnstructuredFromJSON(t, cqJSON)
		if err := orc.ensurePathwaysFlavorAlignmentForCQ("cluster-queue", &cqObj); err != nil {
			t.Fatalf("ensurePathwaysFlavorAlignmentForCQ failed: %v", err)
		}
		if !slices.Equal(*writtenVerbs, []string{"apply", "replace"}) || !strings.Contains((*writtenContents)[0], "name: pathways-flavor-pathways-np") {
			t.Fatalf("expected label-less pathways-flavor preserved and pathways-flavor-pathways-np created, got verbs=%v contents=%v", *writtenVerbs, *writtenContents)
		}
	})
}

func TestEnsurePathwaysFlavorAlignment_RepairsWrongOrStrayLabels(t *testing.T) {
	cqJSON := `{"apiVersion":"kueue.x-k8s.io/v1beta2","kind":"ClusterQueue","metadata":{"name":"cluster-queue","resourceVersion":"10"},"spec":{"resourceGroups":[{"coveredResources":["google.com/tpu","cpu","memory"],"flavors":[{"name":"pathways-flavor","resources":[{"name":"google.com/tpu","nominalQuota":"0"},{"name":"cpu","nominalQuota":"480"},{"name":"memory","nominalQuota":"2000G"}]},{"name":"flavor-tpu-v6e-slice","resources":[{"name":"google.com/tpu","nominalQuota":"16"}]}]}]}}`
	cases := []struct {
		name      string
		rfJSON    string
		pools     []gkeJobNodePool
		wantVerbs []string
		wantSubs  []string
	}{
		{
			name:      "wrong single nodepool label uses SSA apply",
			rfJSON:    `{"items":[{"metadata":{"name":"pathways-flavor"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"cpu-np"}}},{"metadata":{"name":"pathways-flavor-pathways-np"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"stale-pool"}}}]}`,
			pools:     []gkeJobNodePool{{Name: "cpu-np"}, {Name: "pathways-np"}},
			wantVerbs: []string{"apply", "replace"},
			wantSubs:  []string{"cloud.google.com/gke-nodepool: pathways-np"},
		},
		{
			name:      "stray foreign label uses replace to prune key and preserve resourceVersion and tolerations",
			rfJSON:    `{"items":[{"metadata":{"name":"pathways-flavor"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"cpu-np"}}},{"metadata":{"name":"pathways-flavor-pathways-np","resourceVersion":"55","uid":"rf-uid"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"pathways-np","cloud.google.com/gke-tpu-accelerator":"stale-tpu"},"tolerations":[{"key":"dedicated","operator":"Exists"}]}}]}`,
			pools:     []gkeJobNodePool{{Name: "cpu-np"}, {Name: "pathways-np"}},
			wantVerbs: []string{"replace", "replace"},
			wantSubs:  []string{"apiVersion: kueue.x-k8s.io/v1beta2", "kind: ResourceFlavor", `resourceVersion: "55"`, "cloud.google.com/gke-nodepool: pathways-np", "dedicated"},
		},
		{
			name:      "deleted pool with stray foreign label replaces pathways-flavor in place",
			rfJSON:    `{"items":[{"metadata":{"name":"pathways-flavor","resourceVersion":"77","uid":"rf-uid"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"deleted-np","extra":"stale-key"}}}]}`,
			pools:     []gkeJobNodePool{{Name: "pathways-np"}},
			wantVerbs: []string{"replace"},
			wantSubs:  []string{`resourceVersion: "77"`, "cloud.google.com/gke-nodepool: pathways-np"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orc, _, writtenVerbs, writtenContents := newPathwaysAlignmentHarness(t, cqJSON, tc.rfJSON, nil)
			orc.resolvedHeadNodePool = "pathways-np"
			orc.clusterDesc.NodePools = tc.pools

			cqObj := k8stest.UnstructuredFromJSON(t, cqJSON)
			if err := orc.ensurePathwaysFlavorAlignmentForCQ("cluster-queue", &cqObj); err != nil {
				t.Fatalf("ensurePathwaysFlavorAlignmentForCQ failed: %v", err)
			}
			if !slices.Equal(*writtenVerbs, tc.wantVerbs) {
				t.Fatalf("verbs = %v, want %v (contents=%v)", *writtenVerbs, tc.wantVerbs, *writtenContents)
			}
			rfManifest := (*writtenContents)[0]
			for _, sub := range tc.wantSubs {
				if !strings.Contains(rfManifest, sub) {
					t.Errorf("ResourceFlavor manifest missing %q:\n%s", sub, rfManifest)
				}
			}
			if strings.Contains(rfManifest, "stale-") || strings.Contains(rfManifest, "rf-uid") {
				t.Errorf("ResourceFlavor manifest retained stale label or uid:\n%s", rfManifest)
			}
		})
	}
}

func TestEnsurePathwaysFlavorAlignment_ApplyReplaceAndConflictRetry(t *testing.T) {
	cqJSON := `{"apiVersion":"kueue.x-k8s.io/v1beta2","kind":"ClusterQueue","metadata":{"name":"cluster-queue","uid":"uid-1","resourceVersion":"98765","managedFields":[{"manager":"kueue"}]},"spec":{"resourceGroups":[{"coveredResources":["google.com/tpu","cpu","memory"],"flavors":[{"name":"pathways-flavor","resources":[{"name":"cpu","nominalQuota":480},{"name":"memory","nominalQuota":"2000G"}]},{"name":"flavor-tpu-v6e-slice","resources":[{"name":"google.com/tpu","nominalQuota":"16"}]}]}]},"status":{"pendingWorkloads":0}}`
	rfJSON := `{"items":[{"metadata":{"name":"pathways-flavor"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"cpu-np"}}}]}`

	for _, tc := range []struct {
		name       string
		pools      []gkeJobNodePool
		failVerb   string
		stderr     string
		wantSubs   []string
		forbidSubs []string
	}{
		{
			name:       "RF NoMatch returns actionable version guidance",
			pools:      []gkeJobNodePool{{Name: "cpu-np"}, {Name: "pathways-np"}},
			failVerb:   "apply",
			stderr:     `no matches for kind "ResourceFlavor" in version "kueue.x-k8s.io/v1beta2"`,
			wantSubs:   []string{"does not serve API v1beta2", "pathways-flavor-pathways-np", "pre-create"},
			forbidSubs: []string{`from node pool "cpu-np"`, "--queue"},
		},
		{
			name:     "CQ persistent 409 conflict surfaces concurrent modification guidance after retries",
			pools:    []gkeJobNodePool{{Name: "cpu-np"}, {Name: "pathways-np"}},
			failVerb: "replace",
			stderr:   `Error from server (Conflict): Operation cannot be fulfilled on clusterqueues.kueue.x-k8s.io "cluster-queue": the object has been modified`,
			wantSubs: []string{"modified concurrently", "re-run"},
		},
		{
			name:     "CQ non-conflict replace failure is propagated immediately",
			pools:    []gkeJobNodePool{{Name: "cpu-np"}, {Name: "pathways-np"}},
			failVerb: "replace",
			stderr:   `Error from server (Forbidden): clusterqueues.kueue.x-k8s.io "cluster-queue" is forbidden`,
			wantSubs: []string{"failed to update ClusterQueue cluster-queue"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orc, _, _, _ := newPathwaysAlignmentHarness(t, cqJSON, rfJSON, func(verb, _ string) shell.CommandResult {
				if verb == tc.failVerb {
					return shell.CommandResult{ExitCode: 1, Stderr: tc.stderr}
				}
				return shell.CommandResult{ExitCode: 0}
			})
			orc.resolvedHeadNodePool = "pathways-np"
			orc.clusterDesc.NodePools = tc.pools

			cqObj := k8stest.UnstructuredFromJSON(t, cqJSON)
			err := orc.ensurePathwaysFlavorAlignmentForCQ("cluster-queue", &cqObj)
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			for _, sub := range tc.wantSubs {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("err = %v, want substring %q", err, sub)
				}
			}
			for _, sub := range tc.forbidSubs {
				if strings.Contains(err.Error(), sub) {
					t.Errorf("err = %v, must not contain %q", err, sub)
				}
			}
		})
	}
}

func TestEnsurePathwaysFlavorAlignment_TransientConflictRetriesAndSucceeds(t *testing.T) {
	cqJSON := `{"apiVersion":"kueue.x-k8s.io/v1beta2","kind":"ClusterQueue","metadata":{"name":"cluster-queue","uid":"uid-1","resourceVersion":"98765","managedFields":[{"manager":"kueue"}]},"spec":{"resourceGroups":[{"coveredResources":["google.com/tpu","cpu","memory"],"flavors":[{"name":"pathways-flavor","resources":[{"name":"cpu","nominalQuota":480},{"name":"memory","nominalQuota":"2000G"}]},{"name":"flavor-tpu-v6e-slice","resources":[{"name":"google.com/tpu","nominalQuota":"16"}]}]}]},"status":{"pendingWorkloads":0}}`
	rfJSON := `{"items":[{"metadata":{"name":"pathways-flavor"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"cpu-np"}}}]}`
	freshCQJSON := strings.Replace(cqJSON, `"resourceVersion":"98765"`, `"resourceVersion":"98766"`, 1)
	replaceAttempts := 0
	var orc *GKEOrchestrator
	var kc *k8stest.MockKubeClient
	orc, kc, writtenVerbs, writtenContents := newPathwaysAlignmentHarness(t, freshCQJSON, rfJSON, func(verb, _ string) shell.CommandResult {
		if verb == "apply" {
			// Simulate the newly created ResourceFlavor becoming visible on the retry LIST.
			kc.Objects["resourceflavors"] = append(kc.Objects["resourceflavors"], k8stest.UnstructuredFromJSON(t, `{"metadata":{"name":"pathways-flavor-pathways-np"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"pathways-np"}}}`))
		}
		if verb == "replace" {
			replaceAttempts++
			if replaceAttempts == 1 {
				return shell.CommandResult{ExitCode: 1, Stderr: `Error from server (Conflict): the object has been modified`}
			}
		}
		return shell.CommandResult{ExitCode: 0}
	})
	orc.resolvedHeadNodePool = "pathways-np"
	orc.clusterDesc.NodePools = []gkeJobNodePool{{Name: "cpu-np"}, {Name: "pathways-np"}}

	staleObj := k8stest.UnstructuredFromJSON(t, cqJSON)
	if err := orc.ensurePathwaysFlavorAlignmentForCQ("cluster-queue", &staleObj); err != nil {
		t.Fatalf("expected retry to succeed after single 409, got: %v", err)
	}
	if !slices.Equal(*writtenVerbs, []string{"apply", "replace", "replace"}) {
		t.Fatalf("writes = %v, want [apply replace replace] (retry skips duplicate RF apply)", *writtenVerbs)
	}
	if kc.GetCounts["clusterqueues"] != 1 {
		t.Errorf("ClusterQueue refresh GET count = %d, want 1", kc.GetCounts["clusterqueues"])
	}
	retryCQ := parseTestClusterQueueYAML(t, (*writtenContents)[2])
	if retryCQ.Metadata["resourceVersion"] != "98766" {
		t.Errorf("retry resourceVersion = %v, want 98766", retryCQ.Metadata["resourceVersion"])
	}
}

func TestEnsurePathwaysFlavorAlignment_KueueV1Beta1RendersMatchingAPIVersion(t *testing.T) {
	cqJSON := `{"apiVersion":"kueue.x-k8s.io/v1beta1","kind":"ClusterQueue","metadata":{"name":"cluster-queue","resourceVersion":"5"},"spec":{"resourceGroups":[{"coveredResources":["google.com/tpu","cpu","memory"],"flavors":[{"name":"pathways-flavor","resources":[{"name":"cpu","nominalQuota":480},{"name":"memory","nominalQuota":"2000G"}]},{"name":"flavor-tpu-v6e-slice","resources":[{"name":"google.com/tpu","nominalQuota":"16"}]}]}]}}`
	rfJSON := `{"items":[{"metadata":{"name":"pathways-flavor"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"cpu-np"}}}]}`
	orc, kc, writtenVerbs, writtenContents := newPathwaysAlignmentHarness(t, cqJSON, rfJSON, nil)
	kc.GetFunc = func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
		if gvr.Group == "kueue.x-k8s.io" && gvr.Version == "v1beta2" {
			return nil, apierrors.NewNotFound(gvr.GroupResource(), "")
		}
		for _, item := range kc.Objects[gvr.Resource] {
			if item.GetName() == name {
				cp := item.DeepCopy()
				return cp, nil
			}
		}
		return nil, apierrors.NewNotFound(gvr.GroupResource(), name)
	}
	kc.ListFunc = func(gvr schema.GroupVersionResource, _, _, _ string) ([]unstructured.Unstructured, error) {
		if gvr.Group == "kueue.x-k8s.io" && gvr.Version == "v1beta2" {
			return nil, apierrors.NewNotFound(gvr.GroupResource(), "")
		}
		return kc.Objects[gvr.Resource], nil
	}
	orc.resolvedHeadNodePool = "highmem-np"
	orc.clusterDesc.NodePools = []gkeJobNodePool{{Name: "cpu-np"}, {Name: "highmem-np"}}

	if err := orc.ensurePathwaysFlavorAlignment("user-queue", "default"); err != nil {
		t.Fatalf("v1beta1 alignment err = %v", err)
	}
	if !slices.Equal(*writtenVerbs, []string{"apply", "replace"}) {
		t.Fatalf("writes = %v, want [apply replace]", *writtenVerbs)
	}
	if !strings.Contains((*writtenContents)[0], "apiVersion: kueue.x-k8s.io/v1beta1") {
		t.Errorf("expected v1beta1 ResourceFlavor manifest, got:\n%s", (*writtenContents)[0])
	}
	if !strings.Contains((*writtenContents)[1], "apiVersion: kueue.x-k8s.io/v1beta1") {
		t.Errorf("expected v1beta1 ClusterQueue replace manifest, got:\n%s", (*writtenContents)[1])
	}
}

func TestResolvePathwaysResourceQuota_CopiesNonAcceleratorAndNilGuards(t *testing.T) {
	t.Run("copies non-accelerator quotas and forces zero for accelerators", func(t *testing.T) {
		cqJSON := `{"apiVersion":"kueue.x-k8s.io/v1beta2","kind":"ClusterQueue","metadata":{"name":"cluster-queue"},"spec":{"resourceGroups":[{"coveredResources":["google.com/tpu","nvidia.com/gpu","cpu","memory","ephemeral-storage","pods"],"flavors":[{"name":"pathways-flavor","resources":[{"name":"google.com/tpu","nominalQuota":"4"},{"name":"nvidia.com/gpu","nominalQuota":"2"},{"name":"cpu","nominalQuota":480},{"name":"memory","nominalQuota":"2000G"},{"name":"ephemeral-storage","nominalQuota":"1Ti"},{"name":"pods","nominalQuota":"100"}]},{"name":"flavor-tpu-v6e-slice","resources":[{"name":"google.com/tpu","nominalQuota":"16"}]}]}]}}`
		rfJSON := `{"items":[{"metadata":{"name":"pathways-flavor"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"cpu-np"}}}]}`
		orc, _, _, writtenContents := newPathwaysAlignmentHarness(t, cqJSON, rfJSON, nil)
		orc.resolvedHeadNodePool = "highmem-np"
		orc.clusterDesc.NodePools = []gkeJobNodePool{{Name: "cpu-np"}, {Name: "highmem-np"}}

		cqObj := k8stest.UnstructuredFromJSON(t, cqJSON)
		if err := orc.ensurePathwaysFlavorAlignmentForCQ("cluster-queue", &cqObj); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		cq := parseTestClusterQueueYAML(t, (*writtenContents)[1])
		gotQuotas := make(map[string]string)
		for _, r := range cq.Spec.ResourceGroups[0].Flavors[0].Resources {
			gotQuotas[r.Name] = fmt.Sprint(r.NominalQuota)
		}
		for res, want := range map[string]string{
			"google.com/tpu": "0", "nvidia.com/gpu": "0", "cpu": "480",
			"memory": "2000G", "ephemeral-storage": "1Ti", "pods": "100",
		} {
			if got := gotQuotas[res]; got != want {
				t.Errorf("quota[%q] = %q, want %q", res, got, want)
			}
		}
	})

	t.Run("nil nominalQuota in existing flavor does not propagate nil", func(t *testing.T) {
		flavors := []any{
			map[string]any{
				"name": "pathways-flavor",
				"resources": []any{
					map[string]any{"name": "cpu"},
					map[string]any{"name": "memory", "nominalQuota": nil},
					map[string]any{"name": "ephemeral-storage", "nominalQuota": nil},
					map[string]any{"name": "pods", "nominalQuota": "50"},
				},
			},
		}
		quotas := extractFlavorQuotas(flavors, "pathways-flavor")
		for _, omitted := range []string{"cpu", "memory", "ephemeral-storage"} {
			if _, exists := quotas[omitted]; exists {
				t.Errorf("extractFlavorQuotas stored nil entry for %q", omitted)
			}
		}
		if got := resolvePathwaysResourceQuota("cpu", quotas, FlavorCapacity{}, false, false); got != pathwaysFlavorDefaultCPUQuota {
			t.Errorf("cpu fallback = %v, want %v", got, pathwaysFlavorDefaultCPUQuota)
		}
		if got := resolvePathwaysResourceQuota("memory", quotas, FlavorCapacity{}, false, false); got != pathwaysFlavorDefaultMemoryQuota {
			t.Errorf("memory fallback = %v, want %q", got, pathwaysFlavorDefaultMemoryQuota)
		}
		if got := resolvePathwaysResourceQuota("ephemeral-storage", quotas, FlavorCapacity{}, false, false); got != "0" {
			t.Errorf("ephemeral-storage fallback = %v, want 0", got)
		}
		if got := resolvePathwaysResourceQuota("pods", quotas, FlavorCapacity{}, false, false); got != "50" {
			t.Errorf("pods quota = %v, want 50", got)
		}
	})
}

func TestBuildPathwaysFlavorEntry_LazyCapacityAndCustomPoolSizing(t *testing.T) {
	t.Run("skips ensureClusterCapacity on cpu-only resourceGroup when pathways-flavor already has cpu quota", func(t *testing.T) {
		mtClient := &countingMachineTypeClient{}
		orc := newTestGKEOrchestrator(nil)
		orc.machineTypeClient = mtClient
		orc.capacityLocation = "us-central1-a"
		orc.resolvedHeadNodePool = "cpu-np"
		orc.clusterDesc.NodePools = []gkeJobNodePool{
			{Name: "cpu-np", InitialNodeCount: 1, Config: gkeNodePoolConfig{MachineType: "n4-standard-64"}},
		}

		rg := map[string]any{"coveredResources": []any{"cpu"}}
		existing := []any{map[string]any{
			"name":      "pathways-flavor",
			"resources": []any{map[string]any{"name": "cpu", "nominalQuota": 480}},
		}}
		entry := orc.buildPathwaysFlavorEntry(rg, existing, "pathways-flavor")
		if mtClient.total.Load() != 0 {
			t.Errorf("expected 0 GetMachineType calls when cpu quota already exists, got %d", mtClient.total.Load())
		}
		resources := entry["resources"].([]map[string]any)
		if resources[0]["nominalQuota"] != 480 {
			t.Errorf("cpu quota = %v, want 480", resources[0]["nominalQuota"])
		}
	})

	t.Run("computes real head pool capacity lazily for pool-specific pathways-flavor-<pool>", func(t *testing.T) {
		mtClient := &countingMachineTypeClient{
			lookup: func(_, _, mt string) (*compute.MachineType, error) {
				if mt == "n4-highmem-80" {
					return &compute.MachineType{Name: mt, GuestCpus: 80, MemoryMb: 655360}, nil
				}
				return &compute.MachineType{Name: mt, GuestCpus: 16, MemoryMb: 65536}, nil
			},
		}
		orc := newTestGKEOrchestrator(nil)
		orc.machineTypeClient = mtClient
		orc.capacityLocation = "us-central1-a"
		orc.resolvedHeadNodePool = "highmem-np"
		orc.clusterDesc.NodePools = []gkeJobNodePool{
			{Name: "cpu-np", InitialNodeCount: 1, Config: gkeNodePoolConfig{MachineType: "n4-standard-16"}},
			{Name: "highmem-np", InitialNodeCount: 2, Config: gkeNodePoolConfig{MachineType: "n4-highmem-80"}},
		}

		rg := map[string]any{"coveredResources": []any{"google.com/tpu", "cpu", "memory", "pods"}}
		existing := []any{map[string]any{
			"name": "pathways-flavor",
			"resources": []any{
				map[string]any{"name": "cpu", "nominalQuota": 16},
				map[string]any{"name": "memory", "nominalQuota": "64Gi"},
				map[string]any{"name": "pods", "nominalQuota": "110"},
			},
		}}
		entry := orc.buildPathwaysFlavorEntry(rg, existing, "pathways-flavor-highmem-np")
		if mtClient.total.Load() == 0 {
			t.Fatalf("expected lazy GetMachineType call to size highmem-np")
		}
		got := make(map[string]string)
		for _, r := range entry["resources"].([]map[string]any) {
			got[r["name"].(string)] = fmt.Sprint(r["nominalQuota"])
		}
		if got["google.com/tpu"] != "0" || got["cpu"] != "160" || got["memory"] != "1280Gi" || got["pods"] != "110" {
			t.Errorf("unexpected highmem-np quotas: %v", got)
		}
	})
}

func TestResourceFlavorsSessionCache_SharedAndInvalidated(t *testing.T) {
	cqJSON := `{"apiVersion":"kueue.x-k8s.io/v1beta2","kind":"ClusterQueue","metadata":{"name":"cluster-queue","resourceVersion":"11"},"spec":{"resourceGroups":[{"coveredResources":["google.com/tpu","cpu","memory"],"flavors":[{"name":"pathways-flavor","resources":[{"name":"cpu","nominalQuota":480},{"name":"memory","nominalQuota":"2000G"}]},{"name":"flavor-tpu-v6e-slice","resources":[{"name":"google.com/tpu","nominalQuota":"16"}]}]}]}}`
	rfJSON := `{"items":[{"metadata":{"name":"pathways-flavor"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"cpu-np"}}},{"metadata":{"name":"flavor-tpu-v6e-slice"},"spec":{"nodeLabels":{"cloud.google.com/gke-tpu-accelerator":"tpu-v6e-slice","cloud.google.com/gke-tpu-topology":"2x4"}}}]}`

	orc, kc, _, _ := newPathwaysAlignmentHarness(t, cqJSON, rfJSON, nil)
	orc.resolvedHeadNodePool = "cpu-np"

	topos, _, err := orc.queryResourceFlavorTopologies(kc, "tpu-v6e-slice")
	if err != nil || !slices.Equal(topos, []string{"2x4"}) {
		t.Fatalf("queryResourceFlavorTopologies() = (%v, %v), want ([2x4], nil)", topos, err)
	}
	cqObj := k8stest.UnstructuredFromJSON(t, cqJSON)
	if err := orc.ensurePathwaysFlavorAlignmentForCQ("cluster-queue", &cqObj); err != nil {
		t.Fatalf("ensurePathwaysFlavorAlignmentForCQ() err = %v", err)
	}
	if kc.ListCounts["resourceflavors"] != 1 {
		t.Errorf("resourceflavors LIST count = %d, want 1 (shared across topology discovery and Pathways alignment)", kc.ListCounts["resourceflavors"])
	}

	// After ResourceFlavor mutation + subsequent 403, pathwaysFlavorNodePools must not resurrect stale data.
	if err := orc.ensureNodePoolResourceFlavor("pathways-flavor-new", "", "new-np", false); err != nil {
		t.Fatalf("ensureNodePoolResourceFlavor() err = %v", err)
	}
	kc.ListErrs = map[string]error{
		"resourceflavors": apierrors.NewForbidden(schema.GroupResource{Group: "kueue.x-k8s.io", Resource: "resourceflavors"}, "", errors.New("denied")),
	}
	if pools := orc.pathwaysFlavorNodePools(); len(pools) != 0 {
		t.Errorf("expected nil/empty pools after invalidation + 403, got %v", pools)
	}
	if pools := orc.pathwaysFlavorNodePools(); len(pools) != 0 {
		t.Errorf("expected nil/empty pools on subsequent call after 403 (no stale resurrection), got %v", pools)
	}
}

func TestEnsureJobQueueCoverage_PathwaysFlavorAlignment(t *testing.T) {
	cqJSON := `{"apiVersion":"kueue.x-k8s.io/v1beta2","kind":"ClusterQueue","metadata":{"name":"cluster-queue","resourceVersion":"11"},"spec":{"resourceGroups":[{"coveredResources":["google.com/tpu","cpu","memory"],"flavors":[{"name":"pathways-flavor","resources":[{"name":"cpu","nominalQuota":480},{"name":"memory","nominalQuota":"2000G"}]},{"name":"flavor-tpu-v6e-slice","resources":[{"name":"google.com/tpu","nominalQuota":"16"}]}]}]}}`
	rfJSON := `{"items":[{"metadata":{"name":"pathways-flavor"},"spec":{"nodeLabels":{"cloud.google.com/gke-nodepool":"cpu-np"}}}]}`

	for _, tc := range []struct {
		name       string
		mode       orchestrator.Type
		wantWrites []string
		wantCQGets int
	}{
		{name: "GKE aligns without re-reading ClusterQueue", mode: orchestrator.TypeGKE, wantWrites: []string{"apply", "replace"}, wantCQGets: 1},
		{name: "TypeK8s never mutates Kueue", mode: orchestrator.TypeK8s, wantWrites: nil, wantCQGets: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orc, kc, writtenVerbs, _ := newPathwaysAlignmentHarness(t, cqJSON, rfJSON, nil)
			setTestMode(orc, tc.mode)
			orc.resolvedHeadNodePool = "pathways-np"
			orc.clusterDesc.NodePools = []gkeJobNodePool{{Name: "cpu-np"}, {Name: "pathways-np"}}

			job := orchestrator.JobDefinition{IsPathwaysJob: true, KueueQueueName: "user-queue"}
			if err := orc.ensureJobQueueCoverage(job, k8s.JobProfile{IsTPU: true}); err != nil {
				t.Fatalf("ensureJobQueueCoverage() err = %v", err)
			}
			if !slices.Equal(*writtenVerbs, tc.wantWrites) {
				t.Errorf("writes = %v, want %v", *writtenVerbs, tc.wantWrites)
			}
			if got := kc.GetCounts["clusterqueues"]; got != tc.wantCQGets {
				t.Errorf("ClusterQueue KubeClient Get count = %d, want %d (no duplicate read)", got, tc.wantCQGets)
			}
		})
	}
}
