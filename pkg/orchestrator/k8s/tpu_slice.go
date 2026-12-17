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
	"cmp"
	"encoding/json"
	"fmt"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	k8syaml "sigs.k8s.io/yaml"
)

// TPU slice resource, label, annotation, finalizer, and scheduler constants used across
// slice.tpu.google.com discovery, manifest rendering, validation, diagnostics, and teardown.
const (
	TPUSliceResource                = "slices.slice.tpu.google.com"
	tpuSliceLabelPrefix             = "tpu.google.com/"
	tpuSliceNameLabel               = "tpu.google.com/slice-name"
	tpuSliceSchedulerNameLabel      = "slice-scheduler.tpu.google.com/slice-name"
	tpuSlicePrefixLabel             = "tpu.google.com/slice-prefix"
	tpuSliceSchedulerPrefixLabel    = "slice-scheduler.tpu.google.com/slice-prefix"
	tpuSliceOwnerNameLabel          = "tpu.google.com/owner-name"
	tpuSliceOwnerNamespaceLabel     = "tpu.google.com/owner-namespace"
	tpuSliceOwnerKindLabel          = "tpu.google.com/owner-kind"
	tpuSliceSchedulerOwnerNameLabel = "slice-scheduler.tpu.google.com/owner-name"
	tpuSliceSchedulerOwnerNSLabel   = "slice-scheduler.tpu.google.com/owner-namespace"
	tpuSliceSchedulerOwnerKindLabel = "slice-scheduler.tpu.google.com/owner-kind"
	tpuSliceLegacyFinalizer         = "tpu.google.com/delete-slice-cr"
	tpuSliceSchedulerFinalizer      = "slice-scheduler.tpu.google.com/delete-slices"
	tpuSliceTypeLabel               = "tpu.google.com/type"
	tpuSliceTopologyLabel           = "tpu.google.com/topology"
	tpuSlicePartitionLabelPrefix    = "tpu.google.com/partition-id-"
	tpuNumSlicesAnnotation          = "tpu.google.com/num-slices"
	tpuSliceGroupNameAnnotation     = "tpu.google.com/slice-group-name"
	tpuSliceSchedulerName           = "slice-scheduler"

	// maxSliceEvents caps the number of recent Slice events surfaced in inspect and logs output.
	maxSliceEvents = 20
)

// isSchedulable reports whether the TPU slice is Ready, not terminating, and either has
// SliceNodesLabeled=True or does not expose the SliceNodesLabeled condition.
func (s SliceInfo) isSchedulable() bool {
	return s.Ready && !s.Terminating && (!s.NodesLabeledKnown || s.NodesLabeled)
}

// listTPUSlices queries slice.tpu.google.com/v1alpha1 (spec.{type,topology,partitionIds} and
// status.conditions Ready) and falls back to v1beta1 strictly on NotFound/NoMatch.
func listTPUSlices(lister resourceLister, hw tpuHardwareResolver) ([]SliceInfo, bool, error) {
	items, err := lister.ListResources(TPUSliceGVR, "", "", "")
	if err != nil && IsNotFoundOrNoMatchError(err) {
		items, err = lister.ListResources(TPUSliceV1Beta1GVR, "", "", "")
	}
	if err != nil {
		return nil, false, err
	}
	result := make([]SliceInfo, 0, len(items))
	for i := range items {
		result = append(result, parseTPUSlice(items[i], hw))
	}
	sortSlices(result)
	return result, true, nil
}

// listTPUSlicesByOwner lists cluster-scoped slice.tpu.google.com Slice resources owned by ownerName
// (scoped to ownerNamespace when both ownerNamespace and a slice's owner-namespace label are non-empty),
// falling back from v1alpha1 to v1beta1 strictly on NotFound/NoMatch.
// It matches both JobSet-owned slices (owner-name=<ownerName>) and per-Job lifecycle slices created for
// standard JobSet child Jobs (owner-name=<ownerName>-main-job-<index>), across legacy tpu.google.com/*
// and slice-scheduler.tpu.google.com/* metadata keys.
func listTPUSlicesByOwner(lister resourceLister, ownerNamespace, ownerName string, hw tpuHardwareResolver) ([]SliceInfo, error) {
	if lister == nil {
		return nil, errListerRequired
	}
	ownerName = strings.TrimSpace(ownerName)
	if ownerName == "" {
		return nil, nil
	}
	if hw == nil {
		hw = noopHardwareResolver{}
	}
	allSlices, _, err := listTPUSlices(lister, hw)
	if err != nil {
		return nil, err
	}
	return filterOwnedTPUSlices(allSlices, ownerNamespace, ownerName), nil
}

// filterOwnedTPUSlices returns the subset of slices owned by workloadName (scoped to ownerNamespace
// when both ownerNamespace and a slice's OwnerNamespace are set).
func filterOwnedTPUSlices(all []SliceInfo, ownerNamespace, workloadName string) []SliceInfo {
	workloadName = strings.TrimSpace(workloadName)
	if workloadName == "" {
		return nil
	}
	ownerNamespace = strings.TrimSpace(ownerNamespace)
	var matched []SliceInfo
	for _, s := range all {
		if sliceOwnedByWorkload(s, ownerNamespace, workloadName) {
			matched = append(matched, s)
		}
	}
	return matched
}

func sliceOwnedByWorkload(s SliceInfo, ownerNamespace, workloadName string) bool {
	if ownerNamespace != "" && s.OwnerNamespace != "" && s.OwnerNamespace != ownerNamespace {
		return false
	}
	if s.OwnerName == workloadName && (s.OwnerKind == "" || strings.EqualFold(s.OwnerKind, "JobSet")) {
		return true
	}
	return isJobSetChildOwner(s.OwnerName, s.OwnerKind, workloadName)
}

// isJobSetChildOwner matches legacy per-Job slice-provisioner ownership where each JobSet child Job
// (<workloadName>-main-job-<replicaIndex>) owns its own Slice CR rather than the parent JobSet.
func isJobSetChildOwner(ownerName, ownerKind, workloadName string) bool {
	if ownerKind != "" && !strings.EqualFold(ownerKind, "Job") {
		return false
	}
	rest, ok := strings.CutPrefix(ownerName, workloadName+"-main-job-")
	if !ok || rest == "" {
		return false
	}
	for i := 0; i < len(rest); i++ {
		if rest[i] < '0' || rest[i] > '9' {
			return false
		}
	}
	return true
}

// parseTPUSliceListJSON parses the JSON output of `kubectl get slices -o json` into sorted SliceInfo entries.
func parseTPUSliceListJSON(raw string, hw tpuHardwareResolver) ([]SliceInfo, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	if hw == nil {
		hw = noopHardwareResolver{}
	}
	var payload *struct {
		Items []map[string]interface{} `json:"items"`
	}
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return nil, fmt.Errorf("failed to parse Slice list JSON: %w", err)
	}
	if payload == nil {
		return nil, fmt.Errorf("empty or null Slice list JSON")
	}
	result := make([]SliceInfo, 0, len(payload.Items))
	for _, item := range payload.Items {
		if len(item) == 0 {
			continue
		}
		parsed := parseTPUSlice(unstructured.Unstructured{Object: item}, hw)
		if strings.TrimSpace(parsed.Name) == "" {
			continue
		}
		result = append(result, parsed)
	}
	sortSlices(result)
	return result, nil
}

// parseTPUSliceJSON parses the JSON output of `kubectl get slice <name> -o json` into a SliceInfo entry.
func parseTPUSliceJSON(raw string, hw tpuHardwareResolver) (SliceInfo, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return SliceInfo{}, fmt.Errorf("empty Slice JSON")
	}
	if hw == nil {
		hw = noopHardwareResolver{}
	}
	var obj map[string]interface{}
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		return SliceInfo{}, fmt.Errorf("failed to parse Slice JSON: %w", err)
	}
	if len(obj) == 0 {
		return SliceInfo{}, fmt.Errorf("empty or null Slice JSON")
	}
	parsed := parseTPUSlice(unstructured.Unstructured{Object: obj}, hw)
	if strings.TrimSpace(parsed.Name) == "" {
		return SliceInfo{}, fmt.Errorf("slice JSON missing metadata.name")
	}
	return parsed, nil
}

// formatSliceReadiness renders concise human-readable readiness status for discovered TPU Slice CRs,
// highlighting terminating slices, empty spec.partitionIds (capacity / gang wait), and Ready=False / SliceNodesLabeled=False states.
func formatSliceReadiness(sliceList []SliceInfo) string {
	if len(sliceList) == 0 {
		return ""
	}
	lines := make([]string, 0, len(sliceList))
	for _, s := range sliceList {
		lines = append(lines, formatSingleSliceReadiness(s))
	}
	return strings.Join(lines, "\n")
}

func formatSliceNodesLabeledNotReady(s SliceInfo) string {
	if !s.NodesLabeledKnown || s.NodesLabeled {
		return ""
	}
	detail := "SliceNodesLabeled=False"
	if s.NodesLabeledReason != "" {
		detail += " reason=" + s.NodesLabeledReason
	}
	return detail
}

func formatSingleSliceReadiness(s SliceInfo) string {
	var metaParts []string
	if s.TPUType != "" {
		metaParts = append(metaParts, "type="+s.TPUType)
	}
	if s.Topology != "" {
		metaParts = append(metaParts, "topology="+s.Topology)
	}
	header := fmt.Sprintf("Slice %s", s.Name)
	if len(metaParts) > 0 {
		header += " (" + strings.Join(metaParts, ", ") + ")"
	}
	if s.Terminating || strings.EqualFold(s.State, "Terminating") {
		return fmt.Sprintf("%s: Terminating", header)
	}
	if s.Ready {
		state := firstNonEmpty(s.State, "Ready")
		if labelDetail := formatSliceNodesLabeledNotReady(s); labelDetail != "" {
			return fmt.Sprintf("%s: Ready (%s); %s", header, state, labelDetail)
		}
		return fmt.Sprintf("%s: Ready (%s)", header, state)
	}
	var details []string
	if len(s.PartitionIDs) == 0 {
		details = append(details, "waiting for TPU capacity / gang completion (spec.partitionIds is empty)")
	}
	readyDetail := "Ready=False"
	if s.State != "" {
		readyDetail += " reason=" + s.State
	}
	if s.ReadyMessage != "" {
		readyDetail += ": " + s.ReadyMessage
	}
	details = append(details, readyDetail)
	if labelDetail := formatSliceNodesLabeledNotReady(s); labelDetail != "" {
		details = append(details, labelDetail)
	}
	return fmt.Sprintf("%s: %s", header, strings.Join(details, "; "))
}

func parseTPUSlice(obj unstructured.Unstructured, hw tpuHardwareResolver) SliceInfo {
	labels := obj.GetLabels()
	rawType := firstNonEmpty(
		nestedString(obj.Object, "spec", "type"),
		labels[tpuSliceTypeLabel],
	)
	topology := strings.ToLower(strings.TrimSpace(firstNonEmpty(
		nestedString(obj.Object, "spec", "topology"),
		labels[tpuSliceTopologyLabel],
	)))
	ready, reason, readyMsg, _ := FindCondition(obj.Object, "Ready")
	nodesLabeled, nodesLabeledReason, _, nodesLabeledKnown := FindCondition(obj.Object, "SliceNodesLabeled")
	terminating := obj.GetDeletionTimestamp() != nil
	if terminating {
		ready = false
		reason = "Terminating"
		readyMsg = ""
	}
	partitionIDs, _, _ := unstructured.NestedStringSlice(obj.Object, "spec", "partitionIds")

	totalChips, _ := parseTopologyChipCount(topology)
	chipsHint := 0
	if totalChips == 1 {
		chipsHint = 1
	}
	tpuType := hw.NormalizeTPUType(rawType)
	var machineType string
	if !isAmbiguousSliceHostSize(hw, tpuType, totalChips) {
		machineType = hw.InferTPUMachine(tpuType, "", chipsHint)
	}
	chips := hw.ChipsPerNode(machineType)
	if chips == 0 && chipsHint > 0 {
		chips = chipsHint
	}

	annotations := obj.GetAnnotations()
	ownerName := firstNonEmpty(
		labels[tpuSliceSchedulerOwnerNameLabel],
		labels[tpuSliceOwnerNameLabel],
		annotations[tpuSliceSchedulerOwnerNameLabel],
		annotations[tpuSliceOwnerNameLabel],
	)
	ownerNamespace := firstNonEmpty(
		labels[tpuSliceSchedulerOwnerNSLabel],
		labels[tpuSliceOwnerNamespaceLabel],
		annotations[tpuSliceSchedulerOwnerNSLabel],
		annotations[tpuSliceOwnerNamespaceLabel],
	)
	ownerKind := firstNonEmpty(
		labels[tpuSliceSchedulerOwnerKindLabel],
		labels[tpuSliceOwnerKindLabel],
		annotations[tpuSliceSchedulerOwnerKindLabel],
		annotations[tpuSliceOwnerKindLabel],
	)

	return SliceInfo{
		Name:               obj.GetName(),
		Namespace:          obj.GetNamespace(),
		TPUType:            tpuType,
		MachineType:        machineType,
		Topology:           topology,
		State:              reason,
		Ready:              ready,
		Terminating:        terminating,
		ReadyMessage:       readyMsg,
		NodesLabeled:       nodesLabeled,
		NodesLabeledKnown:  nodesLabeledKnown,
		NodesLabeledReason: nodesLabeledReason,
		OwnerName:          ownerName,
		OwnerNamespace:     ownerNamespace,
		OwnerKind:          ownerKind,
		NodesPerSlice:      calculateNodesFromTopology(topology, chips),
		ChipsPerNode:       chips,
		PartitionIDs:       partitionIDs,
	}
}

func isAmbiguousSliceHostSize(hw tpuHardwareResolver, tpuType string, totalChips int) bool {
	if tpuType == "" {
		return false
	}
	if totalChips == 0 {
		return hasMultipleHostChipSizes(hw, tpuType)
	}
	if totalChips != 8 {
		return false
	}
	return hw.ChipsPerNode(hw.InferTPUMachine(tpuType, "", 8)) == 8 &&
		hw.ChipsPerNode(hw.InferTPUMachine(tpuType, "", 4)) == 4
}

func hasMultipleHostChipSizes(hw tpuHardwareResolver, tpuType string) bool {
	seen := 0
	for _, hint := range []int{1, 4, 8} {
		c := hw.ChipsPerNode(hw.InferTPUMachine(tpuType, "", hint))
		if c == 0 {
			continue
		}
		if seen != 0 && seen != c {
			return true
		}
		seen = c
	}
	return false
}

func sortSlices(sliceList []SliceInfo) {
	slices.SortFunc(sliceList, func(a, b SliceInfo) int {
		return cmp.Or(
			strings.Compare(a.Name, b.Name),
			strings.Compare(a.Namespace, b.Namespace),
		)
	})
}

// filterSliceEventsJSON parses a core/v1 EventList JSON payload, filters events targeting the named
// slice.tpu.google.com Slice CRs, sorts chronologically, caps to the latest maxSliceEvents, and formats
// each event onto a single line.
func filterSliceEventsJSON(raw string, wanted map[string]bool) string {
	var list corev1.EventList
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return ""
	}
	var matched []corev1.Event
	for _, ev := range list.Items {
		if isTPUSliceEventObject(ev.InvolvedObject) && wanted[strings.TrimSpace(ev.InvolvedObject.Name)] {
			matched = append(matched, ev)
		}
	}
	if len(matched) == 0 {
		return ""
	}
	slices.SortStableFunc(matched, compareSliceEvents)
	if len(matched) > maxSliceEvents {
		matched = matched[len(matched)-maxSliceEvents:]
	}
	lines := make([]string, 0, len(matched))
	for _, ev := range matched {
		lines = append(lines, formatSliceEvent(ev))
	}
	return strings.Join(lines, "\n")
}

func isTPUSliceEventObject(ref corev1.ObjectReference) bool {
	if kind := strings.TrimSpace(ref.Kind); kind != "" && kind != "Slice" {
		return false
	}
	if apiVer := strings.TrimSpace(ref.APIVersion); apiVer != "" &&
		apiVer != TPUSliceAPIGroupVersion &&
		!strings.HasPrefix(apiVer, TPUSliceAPIGroupVersion+"/") {
		return false
	}
	return true
}

func effectiveEventTime(ev corev1.Event) time.Time {
	if ev.Series != nil && !ev.Series.LastObservedTime.IsZero() {
		return ev.Series.LastObservedTime.Time
	}
	if !ev.LastTimestamp.IsZero() {
		return ev.LastTimestamp.Time
	}
	if !ev.EventTime.IsZero() {
		return ev.EventTime.Time
	}
	if !ev.FirstTimestamp.IsZero() {
		return ev.FirstTimestamp.Time
	}
	return ev.CreationTimestamp.Time
}

func compareSliceEvents(a, b corev1.Event) int {
	return cmp.Or(
		effectiveEventTime(a).Compare(effectiveEventTime(b)),
		strings.Compare(a.InvolvedObject.Name, b.InvolvedObject.Name),
		strings.Compare(a.Name, b.Name),
	)
}

func formatSliceEvent(ev corev1.Event) string {
	header := strings.TrimSpace(ev.InvolvedObject.Name)
	if evType := strings.TrimSpace(ev.Type); evType != "" {
		header += " [" + evType + "]"
	}
	if reason := strings.TrimSpace(ev.Reason); reason != "" {
		header += " " + reason
	}
	if msg := normalizeEventMessage(ev.Message); msg != "" {
		return header + ": " + msg
	}
	return header
}

func normalizeEventMessage(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	trimmed = strings.ReplaceAll(trimmed, "\r\n", "\n")
	trimmed = strings.ReplaceAll(trimmed, "\r", "\n")
	return strings.ReplaceAll(trimmed, "\n", " | ")
}

const (
	defaultSliceTeardownTimeout  = 120 * time.Second
	defaultSliceTeardownInterval = 5 * time.Second
	sliceTeardownLogInterval     = 30 * time.Second
	tpuCommContainerPort         = 8471
)

func (c *Client) tpuSliceEnvOverride() (enabled, overridden bool) {
	override, err := resolveLabelSchemeOverride(c.Getenv())
	if err != nil {
		return false, false
	}
	switch override {
	case SchemeGeneric, SchemeGKE:
		return false, true
	case SchemeTPUSlice:
		return true, true
	default:
		return false, false
	}
}

// HasTPUSliceAPI reports whether the active Kubernetes cluster serves slice.tpu.google.com.
func (c *Client) HasTPUSliceAPI() bool {
	if c.Inventory != nil {
		return c.Inventory.TPUSliceAPIPresent || c.Inventory.LabelScheme == SchemeTPUSlice
	}
	if !c.EnableTPUSliceProbe {
		return false
	}
	if c.Executor == nil || strings.TrimSpace(c.KubeContext) == "" {
		return false
	}
	if enabled, overridden := c.tpuSliceEnvOverride(); overridden {
		return enabled
	}
	if c.tpuSliceAPIChecked && c.tpuSliceAPIContext == c.KubeContext {
		return c.tpuSliceAPIPresent
	}
	present, err := c.hasAPIGroupVersion(TPUSliceAPIGroupVersion)
	if err == nil {
		c.tpuSliceAPIChecked = true
		c.tpuSliceAPIContext = c.KubeContext
		c.tpuSliceAPIPresent = present
	}
	return err == nil && present
}

// shouldEnableTPUCommPort reports whether TPU containers should declare containerPort 8471 (tpu-comm).
func (c *Client) shouldEnableTPUCommPort(isTPU, isPathways bool) bool {
	return c.labelScheme() == SchemeTPUSlice && isTPU && !isPathways
}

// buildTPUSliceWorkloadLabels renders top-level JobSet.metadata.labels required by slice-provisioner
// for dynamically provisioned TPU JobSets (tpu.google.com/slice-prefix, for both single- and multi-slice).
func (c *Client) buildTPUSliceWorkloadLabels(job orchestrator.JobDefinition, isTPU bool) (string, error) {
	if err := c.validateDynamicTPUSliceWorkloadName(job, isTPU); err != nil {
		return "", err
	}
	if !c.isDynamicTPUSliceWorkload(job, isTPU) {
		return "", nil
	}
	prefix := strings.TrimSpace(job.WorkloadName)
	if prefix == "" {
		return "", nil
	}
	labels := map[string]string{
		tpuSlicePrefixLabel: prefix,
	}
	b, err := k8syaml.Marshal(labels)
	if err != nil {
		return "", fmt.Errorf("failed to marshal TPU slice workload labels: %w", err)
	}
	return strings.TrimRight(string(b), "\n"), nil
}

// buildTPUSlicePodLabels renders the tpu.google.com/{type,topology} pod-template labels required by
// slice-provisioner / slice-scheduler on SchemeTPUSlice clusters (empty for non-TPU or non-tpu-slice jobs).
// Dynamic JobSets receive tpu.google.com/slice-prefix on JobSet.metadata.labels instead of pod labels;
// static slice reuse relies on nodeSelector/nodeAffinity and never emits slice-name as a pod label.
func (c *Client) buildTPUSlicePodLabels(job orchestrator.JobDefinition, schedOpts SchedulingOptions, profile JobProfile) (string, error) {
	if c.labelScheme() != SchemeTPUSlice || !schedOpts.IsTPU || job.IsPathwaysJob {
		return "", nil
	}
	labels := make(map[string]string, 2)
	if tpuType := c.resolveTPUSliceTypeLabel(job, profile); tpuType != "" {
		labels[tpuSliceTypeLabel] = tpuType
	}
	if topo := strings.TrimSpace(schedOpts.Topology); topo != "" {
		labels[tpuSliceTopologyLabel] = topo
	}
	if len(labels) == 0 {
		return "", nil
	}
	b, err := k8syaml.Marshal(labels)
	if err != nil {
		return "", fmt.Errorf("failed to marshal TPU slice pod labels: %w", err)
	}
	return strings.TrimRight(string(b), "\n"), nil
}

func resolveWorkloadSchedulerName(explicitScheduler string, dynamicTPUSlice bool) string {
	if s := strings.TrimSpace(explicitScheduler); s != "" {
		return s
	}
	if dynamicTPUSlice {
		return tpuSliceSchedulerName
	}
	return ""
}

func (c *Client) resolveTPUSliceTypeLabel(job orchestrator.JobDefinition, profile JobProfile) string {
	if tpuType := c.resolveTPUSliceTypeFromTarget(job, profile); tpuType != "" {
		return tpuType
	}
	rawType := cmp.Or(strings.TrimSpace(job.ComputeType), strings.TrimSpace(job.MachineType))
	if defaultTPUHardwareResolver.IsTPUMachine(job.MachineType) {
		rawType = job.MachineType
	}
	jobType := defaultTPUHardwareResolver.NormalizeTPUType(rawType)
	if invType := c.inventoryTPUType(); invType != "" && c.matchesPrimaryInventoryTPU(jobType, cmp.Or(job.MachineType, job.ComputeType)) {
		return invType
	}
	return jobType
}

func (c *Client) resolveTPUSliceTypeFromTarget(job orchestrator.JobDefinition, profile JobProfile) string {
	targetSlices, _ := c.findTargetSlices(job.NodeConstraint)
	for _, s := range targetSlices {
		if s.TPUType != "" {
			return s.TPUType
		}
	}
	if profile.K8sPool != nil && profile.K8sPool.TPUType != "" {
		return profile.K8sPool.TPUType
	}
	if pool, ok := c.findK8sPoolForRequest(job.ComputeType, job.MachineType); ok && pool.TPUType != "" {
		return pool.TPUType
	}
	return ""
}

func (c *Client) inventoryTPUType() string {
	if c.Inventory == nil || c.Inventory.TPU == nil {
		return ""
	}
	return c.Inventory.TPU.TPUType
}

// buildTPUSliceGangAnnotations returns multi-slice gang scheduling annotations for slice-scheduler
// when submitting a dynamically provisioned multi-slice TPU JobSet on a SchemeTPUSlice cluster.
func buildTPUSliceGangAnnotations(workloadName string, numSlices int, dynamicTPUSlice bool) map[string]string {
	workloadName = strings.TrimSpace(workloadName)
	if !dynamicTPUSlice || numSlices <= 1 || workloadName == "" {
		return nil
	}
	return map[string]string{
		tpuNumSlicesAnnotation:      strconv.Itoa(numSlices),
		tpuSliceGroupNameAnnotation: workloadName,
	}
}

// fetchWorkloadSlices queries slice.tpu.google.com Slice CRs owned by workloadName (scoped to ns
// when owner-namespace is present), falling back to static slice lookup when the workload targets
// pre-existing slice(s) via nodeSelector or nodeAffinity.
// Standalone batch/v1 Jobs never own dynamically provisioned Slices and resolve static slices only.
// Returns the discovered slices and any static slice names referenced by the workload.
func (c *Client) fetchWorkloadSlices(ns, workloadName string, isBatchJob bool) ([]SliceInfo, []string) {
	workloadName = strings.TrimSpace(workloadName)
	if workloadName == "" {
		return nil, nil
	}
	if isBatchJob {
		staticNames := c.resolveWorkloadStaticSliceNames(ns, workloadName, true)
		if len(staticNames) == 0 {
			return nil, nil
		}
		return c.fetchSlicesIndividually(staticNames), staticNames
	}
	var allSlices []SliceInfo
	listOK := false
	res := c.Kubectl("get", TPUSliceResource, "-o", "json", KubectlReadTimeout)
	if res.ExitCode == 0 {
		if parsed, err := parseTPUSliceListJSON(res.Stdout, defaultTPUHardwareResolver); err == nil {
			allSlices = parsed
			listOK = true
			if owned := filterOwnedTPUSlices(allSlices, ns, workloadName); len(owned) > 0 {
				return owned, nil
			}
		}
	}

	staticNames := c.resolveWorkloadStaticSliceNames(ns, workloadName, false)
	if len(staticNames) == 0 {
		return nil, nil
	}
	if listOK {
		return matchSlicesByNames(allSlices, staticNames), staticNames
	}
	return c.fetchSlicesIndividually(staticNames), staticNames
}

func matchSlicesByNames(all []SliceInfo, names []string) []SliceInfo {
	byName := make(map[string]SliceInfo, len(all))
	for _, s := range all {
		byName[s.Name] = s
	}
	var matched []SliceInfo
	for _, name := range names {
		if s, ok := byName[name]; ok {
			matched = append(matched, s)
		}
	}
	return matched
}

func (c *Client) fetchSlicesIndividually(names []string) []SliceInfo {
	var matched []SliceInfo
	for _, name := range names {
		res := c.Kubectl("get", TPUSliceResource, "-o", "json", KubectlReadTimeout, "--", name)
		if res.ExitCode != 0 {
			if rawErr := KubectlOutputError(res); rawErr != nil && IsForbiddenError(rawErr) {
				return matched
			}
			continue
		}
		if s, err := parseTPUSliceJSON(res.Stdout, defaultTPUHardwareResolver); err == nil {
			matched = append(matched, s)
		}
	}
	return matched
}

func (c *Client) resolveWorkloadStaticSliceNames(ns, workloadName string, isBatchJob bool) []string {
	resource := "jobsets.jobset.x-k8s.io"
	if isBatchJob {
		resource = "job"
	}
	args := []string{"get", resource}
	if ns = strings.TrimSpace(ns); ns != "" {
		args = append(args, "-n", ns)
	}
	args = append(args, "-o", "json", KubectlReadTimeout, "--", workloadName)
	res := c.Kubectl(args...)
	if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) == "" {
		return nil
	}
	return extractStaticSliceNamesFromWorkloadJSON(res.Stdout, isBatchJob)
}

func extractStaticSliceNamesFromWorkloadJSON(raw string, isBatchJob bool) []string {
	var podSpecs []*corev1.PodSpec
	if isBatchJob {
		var jobObj batchv1.Job
		if err := json.Unmarshal([]byte(raw), &jobObj); err != nil {
			return nil
		}
		podSpecs = append(podSpecs, &jobObj.Spec.Template.Spec)
	} else {
		var jsObj JobSetValidationSpec
		if err := json.Unmarshal([]byte(raw), &jsObj); err != nil {
			return nil
		}
		for i := range jsObj.Spec.ReplicatedJobs {
			podSpecs = append(podSpecs, &jsObj.Spec.ReplicatedJobs[i].Template.Spec.Template.Spec)
		}
	}
	return collectStaticSliceNames(podSpecs)
}

func collectStaticSliceNames(podSpecs []*corev1.PodSpec) []string {
	seen := make(map[string]bool)
	var names []string
	add := func(raw string) {
		name := strings.TrimSpace(raw)
		if name == "" || seen[name] || len(validation.IsDNS1123Subdomain(name)) > 0 {
			return
		}
		seen[name] = true
		names = append(names, name)
	}
	for _, spec := range podSpecs {
		if spec == nil {
			continue
		}
		add(spec.NodeSelector[tpuSliceNameLabel])
		addAffinityStaticSliceNames(spec.Affinity, add)
	}
	return names
}

func addAffinityStaticSliceNames(affinity *corev1.Affinity, add func(string)) {
	if affinity == nil || affinity.NodeAffinity == nil || affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return
	}
	for _, term := range affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
		for _, expr := range term.MatchExpressions {
			if expr.Key == tpuSliceNameLabel && expr.Operator == corev1.NodeSelectorOpIn {
				for _, v := range expr.Values {
					add(v)
				}
			}
		}
	}
}

func (c *Client) fetchSliceEvents(sliceList []SliceInfo) string {
	wanted := wantedSliceNames(sliceList)
	if len(wanted) == 0 {
		return ""
	}
	res := c.Kubectl("get", "events", "-n", "default",
		"--field-selector=involvedObject.kind=Slice",
		"-o", "json",
		KubectlReadTimeout)
	if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) == "" {
		return ""
	}
	return filterSliceEventsJSON(res.Stdout, wanted)
}

func wantedSliceNames(sliceList []SliceInfo) map[string]bool {
	wanted := make(map[string]bool, len(sliceList))
	for _, s := range sliceList {
		if s.Name != "" {
			wanted[s.Name] = true
		}
	}
	return wanted
}

// formatWorkloadSliceDiagnostics returns formatted Slice readiness and events for a workload,
// or "" if slice.tpu.google.com is absent or no associated Slice CRs exist.
func (c *Client) formatWorkloadSliceDiagnostics(ns, workloadName string, isBatchJob bool) string {
	return c.formatSliceDiagnostics(ns, workloadName, isBatchJob, false)
}

// formatPendingSliceDiagnostics returns Slice readiness and events only when at least one
// associated Slice CR is not Ready (for example waiting on TPU capacity, gang completion, or node labeling).
func (c *Client) formatPendingSliceDiagnostics(ns, workloadName string, isBatchJob bool) string {
	return c.formatSliceDiagnostics(ns, workloadName, isBatchJob, true)
}

func (c *Client) formatSliceDiagnostics(ns, workloadName string, isBatchJob, onlyIfNotReady bool) string {
	if !c.HasTPUSliceAPI() {
		return ""
	}
	sliceList, _ := c.fetchWorkloadSlices(ns, workloadName, isBatchJob)
	if len(sliceList) == 0 {
		return ""
	}
	if onlyIfNotReady && allSlicesReady(sliceList) {
		return ""
	}
	var parts []string
	if summary := formatSliceReadiness(sliceList); summary != "" {
		parts = append(parts, summary)
	}
	if events := c.fetchSliceEvents(sliceList); events != "" {
		parts = append(parts, "Slice events:\n"+events)
	}
	return strings.Join(parts, "\n")
}

func allSlicesReady(sliceList []SliceInfo) bool {
	for _, s := range sliceList {
		if !s.isSchedulable() {
			return false
		}
	}
	return true
}

func parseExpectedYAMLMap(raw, fieldDesc string) (map[string]string, error) {
	if raw == "" {
		return nil, nil
	}
	var expected map[string]string
	if err := k8syaml.Unmarshal([]byte(raw), &expected); err != nil {
		return nil, fmt.Errorf("failed to parse expected %s: %w", fieldDesc, err)
	}
	return expected, nil
}

func validateTPUSliceManifest(manifestContent string, contract tpuSliceManifestContract, hint string) error {
	if contract.WorkloadLabelsYAML == "" && contract.PodLabelsYAML == "" && !contract.CommPortEnabled && !contract.DynamicTPUSlice {
		return nil
	}
	expectedWorkloadLabels, err := parseExpectedYAMLMap(contract.WorkloadLabelsYAML, "TPU slice workload labels")
	if err != nil {
		return err
	}
	expectedPodLabels, err := parseExpectedYAMLMap(contract.PodLabelsYAML, "TPU slice pod labels")
	if err != nil {
		return err
	}
	var expectedAnnots map[string]string
	if contract.DynamicTPUSlice {
		expectedAnnots, err = parseExpectedYAMLMap(contract.TopologyAnnotYAML, "TPU slice gang annotations")
		if err != nil {
			return err
		}
	}
	return ForEachWorkloadObject(manifestContent, func(obj WorkloadManifestObject) error {
		return validateTPUSliceWorkloadObject(obj, contract, hint, expectedWorkloadLabels, expectedPodLabels, expectedAnnots)
	})
}

func validateTPUSliceWorkloadObject(obj WorkloadManifestObject, contract tpuSliceManifestContract, hint string, expectedWorkloadLabels, expectedPodLabels, expectedAnnots map[string]string) error {
	prefix := "Job pod template"
	if obj.Kind == "JobSet" {
		prefix = fmt.Sprintf("replicatedJob %q", obj.JobName)
	}
	if err := validateWorkloadTPUSliceLabels(obj.Kind, hint, obj.ObjectMeta.Labels, expectedWorkloadLabels, contract.DynamicTPUSlice); err != nil {
		return err
	}
	if contract.DynamicTPUSlice {
		if err := validateDynamicTPUSliceContract(obj, prefix, hint, contract.SchedulerName, expectedAnnots); err != nil {
			return err
		}
	}
	if err := validateJobTemplateTPUSliceLabels(obj, prefix, hint, expectedPodLabels, contract.DynamicTPUSlice); err != nil {
		return err
	}
	return validatePodTPUSliceContract(prefix, hint, expectedPodLabels, contract.CommPortEnabled, obj.Tmpl)
}

func validateJobTemplateTPUSliceLabels(obj WorkloadManifestObject, prefix, hint string, expectedLabels map[string]string, dynamicTPUSlice bool) error {
	if obj.Kind != "JobSet" {
		return nil
	}
	for _, forbiddenKey := range []string{tpuSliceNameLabel, tpuSliceSchedulerNameLabel, tpuSlicePrefixLabel, tpuSliceSchedulerPrefixLabel} {
		if val, exists := obj.jobLabels[forbiddenKey]; exists {
			return fmt.Errorf("%s", AppendHint(fmt.Sprintf("%s template.metadata.labels must not set %s (%q) on tpu-slice workloads", prefix, forbiddenKey, val), hint))
		}
	}
	if !dynamicTPUSlice {
		return nil
	}
	for _, k := range slices.Sorted(maps.Keys(expectedLabels)) {
		if want := expectedLabels[k]; obj.jobLabels[k] != want {
			return fmt.Errorf("%s", AppendHint(fmt.Sprintf("%s template.metadata.labels is missing required TPU slice label %s=%q", prefix, k, want), hint))
		}
	}
	return nil
}

func validateWorkloadTPUSliceLabels(kind, hint string, objectLabels, expected map[string]string, dynamicTPUSlice bool) error {
	for _, k := range slices.Sorted(maps.Keys(expected)) {
		if want := expected[k]; objectLabels[k] != want {
			return fmt.Errorf("%s", AppendHint(fmt.Sprintf("%s metadata.labels is missing required TPU slice label %s=%q", kind, k, want), hint))
		}
	}
	for _, forbiddenKey := range []string{tpuSliceNameLabel, tpuSliceSchedulerNameLabel} {
		if val, exists := objectLabels[forbiddenKey]; exists {
			return fmt.Errorf("%s", AppendHint(fmt.Sprintf("%s metadata.labels must not set %s (%q) on tpu-slice workloads", kind, forbiddenKey, val), hint))
		}
	}
	if !dynamicTPUSlice {
		for _, forbiddenKey := range []string{tpuSlicePrefixLabel, tpuSliceSchedulerPrefixLabel} {
			if val, exists := objectLabels[forbiddenKey]; exists {
				return fmt.Errorf("%s", AppendHint(fmt.Sprintf("%s metadata.labels must not set %s (%q) when reusing a static TPU slice", kind, forbiddenKey, val), hint))
			}
		}
	}
	return nil
}

func validateDynamicTPUSliceContract(obj WorkloadManifestObject, prefix, hint, schedulerName string, expectedAnnots map[string]string) error {
	if err := validateNoDynamicExclusiveTopology(obj.Kind, prefix, hint, obj.ObjectMeta.Annotations, obj.jobAnnotations); err != nil {
		return err
	}
	if hasPodSliceNameSelector(obj.Tmpl.Spec) {
		return fmt.Errorf("%s", AppendHint(fmt.Sprintf("%s must not target %s in nodeSelector or nodeAffinity on dynamically provisioned TPU workloads", prefix, tpuSliceNameLabel), hint))
	}
	if schedulerName != "" && obj.Tmpl.Spec.SchedulerName != schedulerName {
		return fmt.Errorf("%s", AppendHint(fmt.Sprintf("%s is missing required schedulerName %q (got %q)", prefix, schedulerName, obj.Tmpl.Spec.SchedulerName), hint))
	}
	for _, k := range slices.Sorted(maps.Keys(expectedAnnots)) {
		if want := expectedAnnots[k]; obj.Tmpl.Annotations[k] != want {
			return fmt.Errorf("%s", AppendHint(fmt.Sprintf("%s is missing required TPU slice gang annotation %s=%q", prefix, k, want), hint))
		}
	}
	return nil
}

func validateNoDynamicExclusiveTopology(kind, prefix, hint string, objectAnnots, jobAnnots map[string]string) error {
	if kind != "JobSet" {
		return nil
	}
	const key = "alpha.jobset.sigs.k8s.io/exclusive-topology"
	if val, exists := objectAnnots[key]; exists {
		return fmt.Errorf("%s", AppendHint(fmt.Sprintf("JobSet metadata.annotations must not set %s (%q) on dynamically provisioned TPU workloads", key, val), hint))
	}
	if val, exists := jobAnnots[key]; exists {
		return fmt.Errorf("%s", AppendHint(fmt.Sprintf("%s template.metadata.annotations must not set %s (%q) on dynamically provisioned TPU workloads", prefix, key, val), hint))
	}
	return nil
}

func hasPodSliceNameSelector(spec corev1.PodSpec) bool {
	if _, ok := spec.NodeSelector[tpuSliceNameLabel]; ok {
		return true
	}
	if spec.Affinity == nil || spec.Affinity.NodeAffinity == nil || spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return false
	}
	for _, term := range spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
		for _, expr := range term.MatchExpressions {
			if expr.Key == tpuSliceNameLabel {
				return true
			}
		}
	}
	return false
}

func validatePodTPUSliceContract(prefix, hint string, expectedLabels map[string]string, commPortEnabled bool, tmpl *corev1.PodTemplateSpec) error {
	for _, forbiddenKey := range []string{tpuSliceNameLabel, tpuSliceSchedulerNameLabel, tpuSlicePrefixLabel, tpuSliceSchedulerPrefixLabel} {
		if val, exists := tmpl.Labels[forbiddenKey]; exists {
			return fmt.Errorf("%s", AppendHint(fmt.Sprintf("%s must not set pod label %s (%q) on tpu-slice workloads", prefix, forbiddenKey, val), hint))
		}
	}
	for _, k := range slices.Sorted(maps.Keys(expectedLabels)) {
		if want := expectedLabels[k]; tmpl.Labels[k] != want {
			return fmt.Errorf("%s", AppendHint(fmt.Sprintf("%s is missing required TPU slice pod label %s=%q", prefix, k, want), hint))
		}
	}
	if !commPortEnabled {
		return nil
	}
	if !hasContainerPort(tmpl.Spec.Containers, tpuCommContainerPort) {
		return fmt.Errorf("%s", AppendHint(fmt.Sprintf("%s is missing required TPU communication containerPort %d", prefix, tpuCommContainerPort), hint))
	}
	return nil
}

func hasContainerPort(containers []corev1.Container, port int32) bool {
	for _, c := range containers {
		for _, p := range c.Ports {
			if p.ContainerPort == port {
				return true
			}
		}
	}
	return false
}

// jobSetMayOwnTPUSlices inspects a pre-delete JobSet to determine whether it could own dynamically
// provisioned slice.tpu.google.com Slice CRs. Returning false for CPU, GPU, GKE-labeled, and static-reuse
// JobSets avoids unnecessary cluster-scoped Slice lists and spurious 403 RBAC warnings on non-TPU clusters.
func jobSetMayOwnTPUSlices(js *unstructured.Unstructured) bool {
	if js == nil {
		return true
	}
	if hasSlicePrefixLabel(js.GetLabels()) {
		return true
	}
	for _, f := range js.GetFinalizers() {
		if f == tpuSliceLegacyFinalizer || f == tpuSliceSchedulerFinalizer {
			return true
		}
	}
	raw, err := json.Marshal(js.Object)
	if err != nil {
		return true
	}
	var spec JobSetValidationSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return true
	}
	for i := range spec.Spec.ReplicatedJobs {
		if podTemplateMayOwnTPUSlices(&spec.Spec.ReplicatedJobs[i].Template.Spec.Template) {
			return true
		}
	}
	return false
}

func podTemplateMayOwnTPUSlices(tmpl *corev1.PodTemplateSpec) bool {
	if tmpl == nil {
		return false
	}
	if hasSlicePrefixLabel(tmpl.Labels) {
		return true
	}
	if len(collectStaticSliceNames([]*corev1.PodSpec{&tmpl.Spec})) > 0 {
		return false
	}
	return tmpl.Spec.SchedulerName == tpuSliceSchedulerName || strings.TrimSpace(tmpl.Labels[tpuSliceTypeLabel]) != ""
}

func hasSlicePrefixLabel(labels map[string]string) bool {
	return strings.TrimSpace(labels[tpuSlicePrefixLabel]) != "" ||
		strings.TrimSpace(labels[tpuSliceSchedulerPrefixLabel]) != ""
}

func (c *Client) canPollTPUSliceTeardown(workloadName string) bool {
	if c.KubeClient == nil || strings.TrimSpace(workloadName) == "" {
		return false
	}
	if !c.EnableTPUSliceProbe {
		return c.Inventory != nil && (c.Inventory.TPUSliceAPIPresent || c.Inventory.LabelScheme == SchemeTPUSlice)
	}
	if enabled, overridden := c.tpuSliceEnvOverride(); overridden {
		return enabled
	}
	return true
}

func (c *Client) sliceTeardownConfig() (time.Duration, time.Duration, func(time.Duration)) {
	timeout := c.SliceTeardownTimeout
	if timeout <= 0 {
		timeout = defaultSliceTeardownTimeout
	}
	interval := c.SliceTeardownInterval
	if interval <= 0 {
		interval = defaultSliceTeardownInterval
	}
	sleepFn := c.SleepFunc
	if sleepFn == nil {
		sleepFn = time.Sleep
	}
	return timeout, interval, sleepFn
}

func (c *Client) teardownRemaining(deadline time.Time, timeout, simulatedElapsed time.Duration) time.Duration {
	if c.SleepFunc != nil {
		return timeout - simulatedElapsed
	}
	return time.Until(deadline)
}

func (c *Client) teardownElapsed(start time.Time, simulatedElapsed time.Duration) time.Duration {
	if c.SleepFunc != nil {
		return simulatedElapsed
	}
	return time.Since(start)
}

// waitForOwnedSlicesTeardown waits (bounded, default 120s) after deleting a JobSet for any
// dynamically provisioned slice.tpu.google.com Slice CRs owned by the workload to be reclaimed
// by slice-provisioner's finalizer. Uses c.KubeClient directly (zero subprocesses) and never
// deletes Slice CRs directly.
func (c *Client) waitForOwnedSlicesTeardown(ns, workloadName string) {
	if !c.canPollTPUSliceTeardown(workloadName) {
		return
	}
	timeout, interval, sleepFn := c.sliceTeardownConfig()
	start := time.Now()
	deadline := start.Add(timeout)
	var simulatedElapsed time.Duration
	var state sliceTeardownState
	for {
		sliceList, err := listTPUSlicesByOwner(c.KubeClient, ns, workloadName, defaultTPUHardwareResolver)
		if err != nil && isFatalSliceTeardownError(workloadName, err) {
			return
		}
		if err == nil && len(sliceList) == 0 {
			if state.sawSlices {
				logging.Info("TPU Slice(s) for job '%s' released successfully.", workloadName)
			}
			return
		}
		remaining := c.teardownRemaining(deadline, timeout, simulatedElapsed)
		if remaining <= 0 {
			logSliceTeardownTimeout(workloadName, sliceList, timeout, err)
			return
		}
		state.logProgress(workloadName, sliceList, c.teardownElapsed(start, simulatedElapsed), err)
		step := min(interval, remaining)
		simulatedElapsed += step
		sleepFn(step)
	}
}

func logSliceTeardownTimeout(workloadName string, sliceList []SliceInfo, timeout time.Duration, err error) {
	if err != nil {
		logging.Warn("Timed out after %s polling TPU Slice teardown for '%s' (latest error: %v); re-submitting with the same workload name before teardown completes may conflict.", timeout, workloadName, err)
		return
	}
	names := strings.Join(sliceNames(sliceList), ", ")
	logging.Warn("Timed out after %s waiting for TPU Slice(s) (%s) to be deleted; re-submitting with the same workload name before teardown completes may conflict.", timeout, names)
}

func (s *sliceTeardownState) logProgress(workloadName string, sliceList []SliceInfo, elapsed time.Duration, err error) {
	if err != nil {
		if !s.transientWarned {
			logging.Warn("Transient error polling TPU Slice teardown for '%s' (%v); retrying until timeout.", workloadName, err)
			s.transientWarned = true
		}
		return
	}
	names := strings.Join(sliceNames(sliceList), ", ")
	if !s.sawSlices || names != s.lastNamesKey || elapsed-s.lastLogElapsed >= sliceTeardownLogInterval {
		logging.Info("Waiting for TPU slice controller to release optical links... (%d slice(s) remaining: %s)", len(sliceList), names)
		s.lastNamesKey = names
		s.lastLogElapsed = elapsed
	}
	s.sawSlices = true
}

func isFatalSliceTeardownError(workloadName string, err error) bool {
	if IsNotFoundOrNoMatchError(err) {
		return true
	}
	if IsForbiddenError(err) {
		logging.Warn("Insufficient RBAC permissions to monitor TPU Slice teardown for '%s' (%v); skipping optical link release wait.", workloadName, err)
		return true
	}
	return false
}

func sliceNames(sliceList []SliceInfo) []string {
	names := make([]string, 0, len(sliceList))
	for _, s := range sliceList {
		if s.Name != "" {
			names = append(names, s.Name)
		}
	}
	return names
}

func validSliceNames(sliceList []SliceInfo) []string {
	names := make([]string, 0, len(sliceList))
	for _, s := range sliceList {
		if s.Name != "" && len(validation.IsDNS1123Subdomain(s.Name)) == 0 {
			names = append(names, s.Name)
		}
	}
	return names
}

func (c *Client) resetTPUSliceAPICache() {
	c.tpuSliceAPIChecked = false
	c.tpuSliceAPIPresent = false
	c.tpuSliceAPIContext = ""
}
