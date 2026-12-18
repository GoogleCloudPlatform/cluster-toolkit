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
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/logging"
	"io"
	"os"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

// knownApplyResourceMappings resolves standard Kubernetes, JobSet, Kueue, and GKE GVKs
// in zero API round-trips. Unknown custom-template CRDs fall back to single-GV discovery.
var knownApplyResourceMappings = map[schema.GroupVersionKind]staticGVREntry{
	// Core v1
	{Group: "", Version: "v1", Kind: "PersistentVolume"}:      {gvr: PVGVR, namespaced: false},
	{Group: "", Version: "v1", Kind: "PersistentVolumeClaim"}: {gvr: PVCGVR, namespaced: true},
	{Group: "", Version: "v1", Kind: "Service"}:               {gvr: ServiceGVR, namespaced: true},
	{Group: "", Version: "v1", Kind: "ConfigMap"}:             {gvr: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, namespaced: true},
	{Group: "", Version: "v1", Kind: "Secret"}:                {gvr: SecretGVR, namespaced: true},
	{Group: "", Version: "v1", Kind: "ServiceAccount"}:        {gvr: ServiceAccountGVR, namespaced: true},
	{Group: "", Version: "v1", Kind: "Namespace"}:             {gvr: NamespaceGVR, namespaced: false},
	{Group: "", Version: "v1", Kind: "Pod"}:                   {gvr: PodGVR, namespaced: true},
	{Group: "", Version: "v1", Kind: "ResourceQuota"}:         {gvr: resourceQuotaGVR, namespaced: true},
	{Group: "", Version: "v1", Kind: "LimitRange"}:            {gvr: limitRangeGVR, namespaced: true},

	// apps/v1 & batch/v1
	{Group: "apps", Version: "v1", Kind: "Deployment"}:  {gvr: DeploymentGVR, namespaced: true},
	{Group: "apps", Version: "v1", Kind: "DaemonSet"}:   {gvr: DaemonsetGVR, namespaced: true},
	{Group: "apps", Version: "v1", Kind: "StatefulSet"}: {gvr: statefulSetGVR, namespaced: true},
	{Group: "apps", Version: "v1", Kind: "ReplicaSet"}:  {gvr: schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}, namespaced: true},
	{Group: "batch", Version: "v1", Kind: "Job"}:        {gvr: JobGVR, namespaced: true},
	{Group: "batch", Version: "v1", Kind: "CronJob"}:    {gvr: cronJobGVR, namespaced: true},

	// jobset.x-k8s.io/v1alpha2
	{Group: "jobset.x-k8s.io", Version: "v1alpha2", Kind: "JobSet"}: {gvr: JobSetGVR, namespaced: true},

	// kueue.x-k8s.io/v1beta2
	{Group: KueueAPIGroup, Version: "v1beta2", Kind: "ResourceFlavor"}:        {gvr: KueueGVR("v1beta2", "resourceflavors"), namespaced: false},
	{Group: KueueAPIGroup, Version: "v1beta2", Kind: "ClusterQueue"}:          {gvr: KueueGVR("v1beta2", "clusterqueues"), namespaced: false},
	{Group: KueueAPIGroup, Version: "v1beta2", Kind: "LocalQueue"}:            {gvr: KueueGVR("v1beta2", "localqueues"), namespaced: true},
	{Group: KueueAPIGroup, Version: "v1beta2", Kind: "WorkloadPriorityClass"}: {gvr: KueueGVR("v1beta2", "workloadpriorityclasses"), namespaced: false},
	{Group: KueueAPIGroup, Version: "v1beta2", Kind: "Topology"}:              {gvr: KueueGVR("v1beta2", "topologies"), namespaced: false},
	{Group: KueueAPIGroup, Version: "v1beta2", Kind: "AdmissionCheck"}:        {gvr: KueueGVR("v1beta2", "admissionchecks"), namespaced: false},
	{Group: KueueAPIGroup, Version: "v1beta2", Kind: "Workload"}:              {gvr: KueueGVR("v1beta2", "workloads"), namespaced: true},

	// kueue.x-k8s.io/v1beta1 & v1alpha1
	{Group: KueueAPIGroup, Version: "v1beta1", Kind: "ResourceFlavor"}:        {gvr: KueueGVR("v1beta1", "resourceflavors"), namespaced: false},
	{Group: KueueAPIGroup, Version: "v1beta1", Kind: "ClusterQueue"}:          {gvr: KueueGVR("v1beta1", "clusterqueues"), namespaced: false},
	{Group: KueueAPIGroup, Version: "v1beta1", Kind: "LocalQueue"}:            {gvr: KueueGVR("v1beta1", "localqueues"), namespaced: true},
	{Group: KueueAPIGroup, Version: "v1beta1", Kind: "WorkloadPriorityClass"}: {gvr: KueueGVR("v1beta1", "workloadpriorityclasses"), namespaced: false},
	{Group: KueueAPIGroup, Version: "v1beta1", Kind: "Topology"}:              {gvr: KueueGVR("v1beta1", "topologies"), namespaced: false},
	{Group: KueueAPIGroup, Version: "v1beta1", Kind: "AdmissionCheck"}:        {gvr: KueueGVR("v1beta1", "admissionchecks"), namespaced: false},
	{Group: KueueAPIGroup, Version: "v1beta1", Kind: "Workload"}:              {gvr: KueueGVR("v1beta1", "workloads"), namespaced: true},
	{Group: KueueAPIGroup, Version: "v1alpha1", Kind: "Topology"}:             {gvr: KueueGVR("v1alpha1", "topologies"), namespaced: false},

	// Cluster add-ons, scheduling, RBAC, networking, storage
	{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"}: {gvr: CRDGVR, namespaced: false},
	{Group: "scheduling.k8s.io", Version: "v1", Kind: "PriorityClass"}:               {gvr: priorityClassGVR, namespaced: false},
	{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "Role"}:                {gvr: schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"}, namespaced: true},
	{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "RoleBinding"}:         {gvr: schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"}, namespaced: true},
	{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRole"}:         {gvr: schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}, namespaced: false},
	{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRoleBinding"}:  {gvr: schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterrolebindings"}, namespaced: false},
	{Group: "networking.k8s.io", Version: "v1", Kind: "NetworkPolicy"}:               {gvr: schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "networkpolicies"}, namespaced: true},
	{Group: "networking.k8s.io", Version: "v1", Kind: "Ingress"}:                     {gvr: schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "ingresses"}, namespaced: true},
	{Group: "storage.k8s.io", Version: "v1", Kind: "StorageClass"}:                   {gvr: StorageClassGVR, namespaced: false},
}

// decodeManifestObjects parses a multi-document YAML/JSON manifest strictly in order,
// skipping empty/comment/null documents and expanding kind: List items prior to leaf validation.
func decodeManifestObjects(raw []byte) ([]*unstructured.Unstructured, error) {
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	var objects []*unstructured.Unstructured
	for {
		var ext runtime.RawExtension
		if err := dec.Decode(&ext); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("failed to parse manifest YAML: %w", err)
		}
		trimmed := bytes.TrimSpace(ext.Raw)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		var obj unstructured.Unstructured
		if err := obj.UnmarshalJSON(trimmed); err != nil {
			return nil, fmt.Errorf("failed to decode Kubernetes object from manifest: %w", err)
		}
		leaves, err := expandAndValidateManifestObject(&obj)
		if err != nil {
			return nil, err
		}
		objects = append(objects, leaves...)
	}
	if len(objects) == 0 {
		return nil, fmt.Errorf("manifest contains no Kubernetes objects to apply")
	}
	return objects, nil
}

func expandAndValidateManifestObject(obj *unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	if obj.GetKind() == "List" || obj.IsList() {
		return expandManifestList(obj)
	}
	if err := validateLeafManifestObject(obj); err != nil {
		return nil, err
	}
	return []*unstructured.Unstructured{obj}, nil
}

func expandManifestList(listObj *unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	raw, exists := listObj.Object["items"]
	if !exists || raw == nil {
		return nil, nil
	}
	rawItems, ok := raw.([]interface{})
	if !ok {
		return nil, fmt.Errorf("manifest %s has invalid items field", listObj.GetKind())
	}
	var out []*unstructured.Unstructured
	for i, item := range rawItems {
		itemMap, ok := item.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("manifest %s item %d is not a Kubernetes object", listObj.GetKind(), i)
		}
		leaves, err := expandAndValidateManifestObject(&unstructured.Unstructured{Object: itemMap})
		if err != nil {
			return nil, err
		}
		out = append(out, leaves...)
	}
	return out, nil
}

func validateLeafManifestObject(obj *unstructured.Unstructured) error {
	apiVersion := strings.TrimSpace(obj.GetAPIVersion())
	if apiVersion == "" {
		return fmt.Errorf("manifest object is missing apiVersion")
	}
	if strings.TrimSpace(obj.GetKind()) == "" {
		return fmt.Errorf("manifest object is missing kind")
	}
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil || gv.Version == "" || strings.HasPrefix(apiVersion, "/") || strings.HasSuffix(apiVersion, "/") || strings.Contains(apiVersion, "..") {
		return fmt.Errorf("manifest object %s has invalid apiVersion %q", obj.GetKind(), obj.GetAPIVersion())
	}
	if strings.TrimSpace(obj.GetName()) == "" {
		return fmt.Errorf("manifest object %s (%s) is missing metadata.name", obj.GetKind(), obj.GetAPIVersion())
	}
	return nil
}

func resolveApplyGVR(kc KubeClient, gvk schema.GroupVersionKind) (schema.GroupVersionResource, bool, error) {
	if entry, ok := knownApplyResourceMappings[gvk]; ok {
		return entry.gvr, entry.namespaced, nil
	}
	return kc.ResolveGVR(gvk)
}

func (c *Client) prepareApplyObjects(kc KubeClient, raw []byte, defaultNamespace string) ([]preparedApplyObject, error) {
	objs, err := decodeManifestObjects(raw)
	if err != nil {
		return nil, err
	}
	explicitNS := strings.TrimSpace(defaultNamespace)
	var ctxNS string
	ctxNSLoaded := false
	resolveFallbackNS := func() string {
		if explicitNS != "" {
			return explicitNS
		}
		if !ctxNSLoaded {
			ctxNS, _ = c.pinnedContextNamespace()
			ctxNSLoaded = true
		}
		return cmp.Or(ctxNS, corev1.NamespaceDefault)
	}

	plan := make([]preparedApplyObject, 0, len(objs))
	for _, obj := range objs {
		gvr, namespaced, err := resolveApplyGVR(kc, obj.GroupVersionKind())
		if err != nil {
			if IsAPIVersionMissing(err) {
				return nil, fmt.Errorf("cluster does not serve %s (%s) for %s/%s; ensure the required CRD or operator is installed on the cluster: %w",
					obj.GetKind(), obj.GetAPIVersion(), obj.GetKind(), obj.GetName(), err)
			}
			return nil, fmt.Errorf("failed to discover Kubernetes API for %s/%s (%s): %w", obj.GetKind(), obj.GetName(), obj.GetAPIVersion(), err)
		}
		targetNS, err := resolveApplyTargetNamespace(obj, namespaced, explicitNS, resolveFallbackNS)
		if err != nil {
			return nil, err
		}
		if obj.GetNamespace() != targetNS {
			obj = obj.DeepCopy()
			obj.SetNamespace(targetNS)
		}
		plan = append(plan, preparedApplyObject{
			gvr:       gvr,
			namespace: targetNS,
			obj:       obj,
		})
	}
	return plan, nil
}

func resolveApplyTargetNamespace(obj *unstructured.Unstructured, namespaced bool, explicitNS string, resolveFallbackNS func() string) (string, error) {
	objNS := strings.TrimSpace(obj.GetNamespace())
	if !namespaced {
		if objNS != "" {
			return "", fmt.Errorf("cluster-scoped %s %q cannot specify metadata.namespace %q", obj.GetKind(), obj.GetName(), objNS)
		}
		return "", nil
	}
	if explicitNS != "" && objNS != "" && objNS != explicitNS {
		return "", fmt.Errorf("the namespace from the provided object %q does not match the namespace %q for %s/%s", objNS, explicitNS, obj.GetKind(), obj.GetName())
	}
	if objNS != "" {
		return objNS, nil
	}
	return resolveFallbackNS(), nil
}

// applyManifestYAML decodes, pre-validates, and sequentially applies all objects in raw via Server-Side Apply.
// Returns attempted=true once the first API write is initiated so callers can trigger partial-apply rollback.
func (c *Client) applyManifestYAML(raw []byte, namespace string) (bool, error) {
	kc, err := c.RequireKubeClient()
	if err != nil {
		return false, err
	}
	plan, err := c.prepareApplyObjects(kc, raw, namespace)
	if err != nil {
		return false, err
	}
	for _, item := range plan {
		if err := kc.ApplyResource(item.gvr, item.namespace, item.obj); err != nil {
			if item.namespace != "" {
				return true, fmt.Errorf("failed to apply %s %q in namespace %q: %w", item.obj.GetKind(), item.obj.GetName(), item.namespace, err)
			}
			return true, fmt.Errorf("failed to apply %s %q: %w", item.obj.GetKind(), item.obj.GetName(), err)
		}
		if item.gvr == CRDGVR {
			c.gvrCache.reset()
		}
	}
	logging.Info("Manifests applied successfully.")
	return true, nil
}

// applyManifestFile applies a cluster-wide add-on release manifest file via kubectl apply -f.
func (c *Client) applyManifestFile(filePath string) error {
	// Clear cached negative API-group lookups even on partial apply failure so newly installed CRDs are visible.
	defer c.gvrCache.reset()
	res := c.Kubectl("apply", "-f", filePath)
	if res.ExitCode != 0 {
		out := strings.TrimSpace(strings.TrimSpace(res.Stderr) + "\n" + strings.TrimSpace(res.Stdout))
		return fmt.Errorf("kubectl apply failed with exit code %d: %s", res.ExitCode, out)
	}
	logging.Info("Manifests applied successfully.")
	return nil
}

// ValidateWorkloadName verifies that a non-empty workload name is a valid Kubernetes DNS-1123 label.
func ValidateWorkloadName(name string) error {
	if name == "" {
		return nil
	}
	if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
		return fmt.Errorf("invalid workload name %q: must be a valid DNS-1123 label (%s)", name, strings.Join(errs, "; "))
	}
	return nil
}

// ApplyWorkloadManifestWithTracking validates manifestContent and either writes it to outputManifestPath
// or checks namespace resource policies, persists the generated file, applies it to the cluster in c.Namespace,
// and verifies toolkit-managed storage gateways.
func (c *Client) ApplyWorkloadManifestWithTracking(manifestContent, outputManifestPath, workloadName, manifestLabel string, extraGatewayPrefixes []string) (applyAttempted bool, err error) {
	if err := ValidateJobSetManifest(manifestContent); err != nil {
		return false, err
	}
	if outputManifestPath != "" {
		logging.Info("Saving %s manifest to %s", manifestLabel, outputManifestPath)
		if err := os.WriteFile(outputManifestPath, []byte(manifestContent), 0600); err != nil {
			return false, fmt.Errorf("failed to write %s manifest to file %s: %w", manifestLabel, outputManifestPath, err)
		}
		logging.Info("%s manifest saved successfully.", manifestLabel)
		return false, nil
	}
	c.checkNamespaceResourcePolicies(manifestContent)
	logging.Info("Applying %s manifest to cluster...", manifestLabel)
	if _, err := writeGeneratedManifest([]byte(manifestContent), workloadName+".yaml"); err != nil {
		return false, fmt.Errorf("failed to apply %s manifest: %w", manifestLabel, err)
	}
	attempted, err := c.applyManifestYAML([]byte(manifestContent), strings.TrimSpace(c.Namespace))
	if err != nil {
		return attempted, fmt.Errorf("failed to apply %s manifest: %w", manifestLabel, err)
	}
	if err := c.verifyStorageGateways(manifestContent, workloadName, extraGatewayPrefixes); err != nil {
		return true, err
	}
	logging.Info("%s workload deployed successfully.", manifestLabel)
	return true, nil
}
