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
	"errors"
	"strings"
	"testing"
)

func TestSplitYAMLDocuments(t *testing.T) {
	t.Parallel()
	docs, err := SplitYAMLDocuments("\n---\n   \n---\nkind: ConfigMap\nmetadata:\n  name: cm1\n---\n\n---\nkind: Job\nmetadata:\n  name: j1\n")
	if err != nil {
		t.Fatalf("SplitYAMLDocuments() error = %v", err)
	}
	if len(docs) != 2 {
		t.Fatalf("len(docs) = %d, want 2: %v", len(docs), docs)
	}
	if !strings.Contains(docs[0], "name: cm1") || !strings.Contains(docs[1], "name: j1") {
		t.Errorf("unexpected split docs: %v", docs)
	}

	empty, err := SplitYAMLDocuments("   \n---\n  \n")
	if err != nil || len(empty) != 0 {
		t.Errorf("SplitYAMLDocuments(empty) = (%v, %v), want empty slice and nil", empty, err)
	}
}

func TestForEachWorkloadObject_JobSetAndJob(t *testing.T) {
	t.Parallel()
	manifest := `apiVersion: v1
kind: ConfigMap
metadata:
  name: ignored-cm
---
apiVersion: v1
kind: Service
metadata:
  name: headless-svc
spec:
  clusterIP: None
---
apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: train-js
  labels:
    app: train
spec:
  replicatedJobs:
    - name: workers
      template:
        metadata:
          labels:
            role: worker
          annotations:
            ann: val
        spec:
          template:
            spec:
              containers:
                - name: main
                  image: busybox
    - name: head
      template:
        spec:
          template:
            spec:
              containers:
                - name: head
                  image: busybox
---
apiVersion: batch/v1
kind: Job
metadata:
  name: standalone-job
spec:
  template:
    spec:
      containers:
        - name: runner
          image: busybox
`
	var visited []WorkloadManifestObject
	err := ForEachWorkloadObject(manifest, func(obj WorkloadManifestObject) error {
		visited = append(visited, obj)
		return nil
	})
	if err != nil {
		t.Fatalf("ForEachWorkloadObject() error = %v", err)
	}
	if len(visited) != 3 {
		t.Fatalf("visited %d objects, want 3", len(visited))
	}
	if visited[0].Kind != "JobSet" || visited[0].JobName != "workers" || visited[0].ObjectMeta.Name != "train-js" || visited[0].jobLabels["role"] != "worker" || visited[0].jobAnnotations["ann"] != "val" {
		t.Errorf("visited[0] = %+v, want JobSet workers with metadata", visited[0])
	}
	if visited[1].Kind != "JobSet" || visited[1].JobName != "head" {
		t.Errorf("visited[1] = %+v, want JobSet head", visited[1])
	}
	if visited[2].Kind != "Job" || visited[2].ObjectMeta.Name != "standalone-job" || visited[2].Tmpl == nil {
		t.Errorf("visited[2] = %+v, want standalone Job", visited[2])
	}
}

func TestForEachWorkloadObject_Errors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		manifest   string
		visitErr   error
		wantSubstr string
	}{
		{
			name:       "malformed YAML document",
			manifest:   "kind: [unclosed",
			wantSubstr: "failed to parse manifest document",
		},
		{
			name:       "malformed JobSet spec",
			manifest:   "kind: JobSet\nspec:\n  replicatedJobs: not-a-list\n",
			wantSubstr: "failed to parse JobSet manifest spec",
		},
		{
			name:       "malformed Job spec",
			manifest:   "kind: Job\nspec:\n  parallelism: not-an-int\n",
			wantSubstr: "failed to parse Job manifest spec",
		},
		{
			name:       "malformed Service spec",
			manifest:   "kind: Service\nspec:\n  ports: not-a-list\n",
			wantSubstr: "failed to parse Service manifest spec",
		},
		{
			name:       "visitor error on JobSet",
			manifest:   "kind: JobSet\nspec:\n  replicatedJobs:\n    - name: w\n",
			visitErr:   errors.New("stop jobset"),
			wantSubstr: "stop jobset",
		},
		{
			name:       "visitor error on Job",
			manifest:   "kind: Job\nmetadata:\n  name: j1\n",
			visitErr:   errors.New("stop job"),
			wantSubstr: "stop job",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ForEachWorkloadObject(tc.manifest, func(WorkloadManifestObject) error {
				return tc.visitErr
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("ForEachWorkloadObject() err = %v, want substring %q", err, tc.wantSubstr)
			}
		})
	}
}
