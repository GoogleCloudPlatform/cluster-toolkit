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

package k8stest

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// PVCObject returns a PersistentVolumeClaim bound to volumeName.
func PVCObject(ns, name, volumeName, storageClass, provisioner string) unstructured.Unstructured {
	spec := map[string]any{}
	if volumeName != "" {
		spec["volumeName"] = volumeName
	}
	if storageClass != "" {
		spec["storageClassName"] = storageClass
	}
	meta := map[string]any{"name": name}
	if ns != "" {
		meta["namespace"] = ns
	}
	if provisioner != "" {
		meta["annotations"] = map[string]any{
			"volume.kubernetes.io/storage-provisioner": provisioner,
		}
	}
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "PersistentVolumeClaim",
		"metadata":   meta,
		"spec":       spec,
	}}
}

// NamespaceObject returns a Namespace.
func NamespaceObject(name string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata":   map[string]any{"name": name},
	}}
}
