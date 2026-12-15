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
	"bufio"
	"bytes"
	"fmt"
	"io"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8syamlutil "k8s.io/apimachinery/pkg/util/yaml"
	k8syaml "sigs.k8s.io/yaml"
)

func SplitYAMLDocuments(content string) ([]string, error) {
	var docs []string
	reader := k8syamlutil.NewYAMLReader(bufio.NewReader(strings.NewReader(content)))
	for {
		doc, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("failed to read YAML document stream: %w", err)
		}
		if len(bytes.TrimSpace(doc)) > 0 {
			docs = append(docs, string(doc))
		}
	}
	return docs, nil
}

// ForEachWorkloadObject is forEachWorkloadJobSpec plus the JobSet/Job object's own ObjectMeta and
// (for JobSet) each replicatedJob's template annotations, for checks that concern the workload object
// rather than its pod template.
func ForEachWorkloadObject(manifestContent string, visit func(WorkloadManifestObject) error) error {
	docs, err := SplitYAMLDocuments(manifestContent)
	if err != nil {
		return err
	}
	for _, doc := range docs {
		var meta metav1.TypeMeta
		if err := k8syaml.Unmarshal([]byte(doc), &meta); err != nil {
			// splitYAMLDocuments does not validate syntax, so this is where a malformed custom template surfaces.
			return fmt.Errorf("failed to parse manifest document: %w", err)
		}
		switch meta.Kind {
		case "JobSet":
			var jsDoc JobSetValidationSpec
			if err := k8syaml.Unmarshal([]byte(doc), &jsDoc); err != nil {
				return fmt.Errorf("failed to parse JobSet manifest spec: %w", err)
			}
			for i := range jsDoc.Spec.ReplicatedJobs {
				rj := &jsDoc.Spec.ReplicatedJobs[i]
				if err := visit(WorkloadManifestObject{
					Kind:           "JobSet",
					JobName:        rj.Name,
					ObjectMeta:     jsDoc.ObjectMeta,
					jobLabels:      rj.Template.Labels,
					jobAnnotations: rj.Template.Annotations,
					Pfp:            rj.Template.Spec.PodFailurePolicy,
					Tmpl:           &rj.Template.Spec.Template,
				}); err != nil {
					return err
				}
			}
		case "Job":
			var jDoc batchv1.Job
			if err := k8syaml.Unmarshal([]byte(doc), &jDoc); err != nil {
				return fmt.Errorf("failed to parse Job manifest spec: %w", err)
			}
			if err := visit(WorkloadManifestObject{
				Kind:       "Job",
				ObjectMeta: jDoc.ObjectMeta,
				Pfp:        jDoc.Spec.PodFailurePolicy,
				Tmpl:       &jDoc.Spec.Template,
			}); err != nil {
				return err
			}
		case "Service":
			var svc corev1.Service
			if err := k8syaml.Unmarshal([]byte(doc), &svc); err != nil {
				return fmt.Errorf("failed to parse Service manifest spec: %w", err)
			}
		}
	}
	return nil
}
