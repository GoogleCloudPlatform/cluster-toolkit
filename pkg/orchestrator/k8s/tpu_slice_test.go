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
	"encoding/json"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/shell"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type recordingSliceLister struct {
	listFunc func(gvr schema.GroupVersionResource, namespace, labelSelector, fieldSelector string) ([]unstructured.Unstructured, error)
}

func (r *recordingSliceLister) ListResources(gvr schema.GroupVersionResource, namespace, labelSelector, fieldSelector string) ([]unstructured.Unstructured, error) {
	return r.listFunc(gvr, namespace, labelSelector, fieldSelector)
}

func TestSliceInfo_IsSchedulable(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		s    SliceInfo
		want bool
	}{
		{name: "ready_no_label_condition", s: SliceInfo{Ready: true}, want: true},
		{name: "ready_and_labeled", s: SliceInfo{Ready: true, NodesLabeledKnown: true, NodesLabeled: true}, want: true},
		{name: "ready_but_unlabeled", s: SliceInfo{Ready: true, NodesLabeledKnown: true, NodesLabeled: false}, want: false},
		{name: "ready_but_terminating", s: SliceInfo{Ready: true, Terminating: true}, want: false},
		{name: "not_ready", s: SliceInfo{Ready: false, NodesLabeledKnown: true, NodesLabeled: true}, want: false},
	}
	for _, tc := range cases {
		if got := tc.s.isSchedulable(); got != tc.want {
			t.Errorf("%s: isSchedulable() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSelectDefaultSlice_SkipsTerminatingAndUnlabeled(t *testing.T) {
	t.Parallel()
	tpu := &TPUInventory{TPUType: "tpu7x"}
	slicesIn := []SliceInfo{
		{Name: "s-term", TPUType: "tpu7x", Ready: true, Terminating: true},
		{Name: "s-unlabeled", TPUType: "tpu7x", Ready: true, NodesLabeledKnown: true, NodesLabeled: false},
		{Name: "s-ready", TPUType: "tpu7x", Topology: "2x2x2", NodesPerSlice: 2, Ready: true, NodesLabeledKnown: true, NodesLabeled: true},
	}
	inv := &Inventory{Slices: slicesIn}
	applyDefaultSlice(inv, tpu)
	if tpu.DefaultSliceName != "s-ready" || tpu.Topology != "2x2x2" {
		t.Fatalf("applyDefaultSlice = (%q, %q), want (s-ready, 2x2x2)", tpu.DefaultSliceName, tpu.Topology)
	}

	// Only an unlabeled slice present: hardware metadata backfills, but DefaultSliceName stays empty.
	tpuOnlyUnlabeled := &TPUInventory{}
	applyDefaultSlice(&Inventory{Slices: []SliceInfo{
		{Name: "s-term", TPUType: "v6e", Ready: false, Terminating: true},
		{Name: "s-unlabeled", TPUType: "tpu7x", Topology: "2x2x1", Ready: true, NodesLabeledKnown: true, NodesLabeled: false},
	}}, tpuOnlyUnlabeled)
	if tpuOnlyUnlabeled.DefaultSliceName != "" || tpuOnlyUnlabeled.TPUType != "tpu7x" {
		t.Errorf("unlabeled-only backfill = %+v, want empty DefaultSliceName + TPUType=tpu7x", tpuOnlyUnlabeled)
	}
}

func TestListTPUSlicesByOwner(t *testing.T) {
	t.Parallel()
	noMatchAlpha := &meta.NoResourceMatchError{PartialResource: TPUSliceGVR}
	betaSlice := unstructured.Unstructured{
		Object: map[string]interface{}{
			"metadata": map[string]interface{}{
				"name": "my-job-main-job-0",
				"labels": map[string]interface{}{
					tpuSliceOwnerNameLabel:      "my-job",
					tpuSliceOwnerNamespaceLabel: "ml",
					tpuSliceOwnerKindLabel:      "JobSet",
				},
			},
			"spec": map[string]interface{}{
				"type":     "tpu7x",
				"topology": "2x2x1",
			},
			"status": map[string]interface{}{
				"conditions": []interface{}{
					map[string]interface{}{"type": "Ready", "status": "False", "reason": "NotCreated", "message": "waiting on slice controller"},
					map[string]interface{}{"type": "SliceNodesLabeled", "status": "False", "reason": "LabelingNodes"},
				},
			},
		},
	}
	otherNsSlice := unstructured.Unstructured{
		Object: map[string]interface{}{
			"metadata": map[string]interface{}{
				"name": "other-ns-slice",
				"labels": map[string]interface{}{
					tpuSliceOwnerNameLabel:      "my-job",
					tpuSliceOwnerNamespaceLabel: "other-ns",
				},
			},
			"spec": map[string]interface{}{"type": "tpu7x", "topology": "2x2x1"},
		},
	}
	type listCall struct {
		gvr      schema.GroupVersionResource
		selector string
	}
	var calls []listCall
	lister := &recordingSliceLister{
		listFunc: func(gvr schema.GroupVersionResource, _, labelSelector, _ string) ([]unstructured.Unstructured, error) {
			calls = append(calls, listCall{gvr: gvr, selector: labelSelector})
			if gvr == TPUSliceGVR {
				return nil, noMatchAlpha
			}
			return []unstructured.Unstructured{betaSlice, otherNsSlice}, nil
		},
	}

	got, err := listTPUSlicesByOwner(lister, "ml", "my-job")
	if err != nil || len(got) != 1 {
		t.Fatalf("listTPUSlicesByOwner() = (%+v, %v), want 1 slice", got, err)
	}
	wantCalls := []listCall{{TPUSliceGVR, ""}, {TPUSliceV1Beta1GVR, ""}}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("ListResources calls = %+v, want %+v", calls, wantCalls)
	}
	wantSlice := SliceInfo{
		Name:               "my-job-main-job-0",
		TPUType:            "tpu7x",
		MachineType:        "tpu7x-standard-4t",
		Topology:           "2x2x1",
		State:              "NotCreated",
		Ready:              false,
		ReadyMessage:       "waiting on slice controller",
		NodesLabeled:       false,
		NodesLabeledKnown:  true,
		NodesLabeledReason: "LabelingNodes",
		OwnerName:          "my-job",
		OwnerNamespace:     "ml",
		OwnerKind:          "JobSet",
		NodesPerSlice:      1,
		ChipsPerNode:       4,
	}
	if !reflect.DeepEqual(got[0], wantSlice) {
		t.Errorf("parsed SliceInfo = %+v, want %+v", got[0], wantSlice)
	}
}

func TestListTPUSlicesByOwner_InputValidation(t *testing.T) {
	t.Parallel()
	lister := &recordingSliceLister{
		listFunc: func(schema.GroupVersionResource, string, string, string) ([]unstructured.Unstructured, error) {
			return nil, nil
		},
	}
	if _, err := listTPUSlicesByOwner(nil, "ml", "my-job"); err == nil {
		t.Errorf("listTPUSlicesByOwner(nil lister) = nil, want error")
	}
	if emptyGot, err := listTPUSlicesByOwner(lister, "ml", "   "); err != nil || len(emptyGot) != 0 {
		t.Errorf("listTPUSlicesByOwner(blank owner) = (%+v, %v), want (nil, nil)", emptyGot, err)
	}
}

func TestListTPUSlicesByOwner_DirectAlphaAndForbidden(t *testing.T) {
	t.Parallel()
	alphaSlice := unstructured.Unstructured{
		Object: map[string]interface{}{
			"metadata": map[string]interface{}{
				"name": "alpha-job-main-job-0",
				"labels": map[string]interface{}{
					tpuSliceSchedulerOwnerNameLabel: "alpha-job",
					tpuSliceSchedulerOwnerNSLabel:   "ml",
					tpuSliceSchedulerOwnerKindLabel: "JobSet",
				},
			},
			"spec": map[string]interface{}{"type": "tpu7x", "topology": "2x2x2"},
		},
	}
	alphaCalls := 0
	alphaLister := &recordingSliceLister{
		listFunc: func(gvr schema.GroupVersionResource, _, labelSelector, _ string) ([]unstructured.Unstructured, error) {
			alphaCalls++
			if gvr != TPUSliceGVR || labelSelector != "" {
				t.Errorf("unexpected call (%v, %q)", gvr, labelSelector)
			}
			return []unstructured.Unstructured{alphaSlice}, nil
		},
	}
	if got, err := listTPUSlicesByOwner(alphaLister, "ml", "alpha-job"); err != nil || len(got) != 1 || alphaCalls != 1 {
		t.Fatalf("listTPUSlicesByOwner(v1alpha1) = (%+v, %v, calls=%d), want 1 slice in 1 call", got, err, alphaCalls)
	}

	forbErr := apierrors.NewForbidden(TPUSliceGVR.GroupResource(), "", errors.New("denied"))
	calls := 0
	forbLister := &recordingSliceLister{
		listFunc: func(schema.GroupVersionResource, string, string, string) ([]unstructured.Unstructured, error) {
			calls++
			return nil, forbErr
		},
	}
	if _, err := listTPUSlicesByOwner(forbLister, "ml", "my-job"); !errors.Is(err, forbErr) || calls != 1 {
		t.Errorf("listTPUSlicesByOwner(403) = (%v, calls=%d), want 403 in 1 call", err, calls)
	}
}

func TestFilterOwnedTPUSlices_NamespaceAndLifecycle(t *testing.T) {
	t.Parallel()
	all := []SliceInfo{
		{Name: "s-js", OwnerName: "train", OwnerNamespace: "ns-a", OwnerKind: "JobSet"},
		{Name: "s-child-0", OwnerName: "train-main-job-0", OwnerNamespace: "ns-a", OwnerKind: "Job"},
		{Name: "s-child-other-ns", OwnerName: "train-main-job-1", OwnerNamespace: "ns-b", OwnerKind: "Job"},
		{Name: "s-prefix-collision", OwnerName: "train-v2-main-job-0", OwnerNamespace: "ns-a", OwnerKind: "Job"},
		{Name: "s-nested-collision", OwnerName: "train-main-job-main-job-0", OwnerNamespace: "ns-a", OwnerKind: "Job"},
		{Name: "s-direct-sts", OwnerName: "train", OwnerNamespace: "ns-a", OwnerKind: "StatefulSet"},
		{Name: "s-direct-pod", OwnerName: "train", OwnerNamespace: "ns-a", OwnerKind: "Pod"},
		{Name: "s-wrong-kind", OwnerName: "train-main-job-2", OwnerNamespace: "ns-a", OwnerKind: "StatefulSet"},
		{Name: "s-unscoped", OwnerName: "train"},
	}
	got := filterOwnedTPUSlices(all, "ns-a", "train")
	if len(got) != 3 || got[0].Name != "s-js" || got[1].Name != "s-child-0" || got[2].Name != "s-unscoped" {
		t.Fatalf("filterOwnedTPUSlices(ns-a, train) = %+v, want [s-js, s-child-0, s-unscoped]", got)
	}
	if empty := filterOwnedTPUSlices(all, "ns-a", "  "); len(empty) != 0 {
		t.Errorf("filterOwnedTPUSlices(blank) = %+v, want empty", empty)
	}
}

func TestFilterOwnedTPUSlices_AnnotationOwnerIsolation(t *testing.T) {
	t.Parallel()
	longOwner := strings.Repeat("w", 70)
	annotJSON := `{"metadata":{"name":"s-annot","labels":{"slice-scheduler.tpu.google.com/owner-namespace":"ns-a","slice-scheduler.tpu.google.com/owner-kind":"JobSet"},"annotations":{"slice-scheduler.tpu.google.com/owner-name":"` + longOwner + `"}},"spec":{"type":"tpu7x","topology":"2x2x1"}}`
	parsed, err := parseTPUSliceJSON(annotJSON)
	if err != nil || parsed.OwnerName != longOwner || parsed.OwnerNamespace != "ns-a" || parsed.OwnerKind != "JobSet" {
		t.Fatalf("parseTPUSliceJSON(annotation owner-name) = (%+v, %v)", parsed, err)
	}
	if matched := filterOwnedTPUSlices([]SliceInfo{parsed}, "ns-a", longOwner); len(matched) != 1 {
		t.Errorf("filterOwnedTPUSlices(ns-a, longOwner) = %+v, want 1 match", matched)
	}
	if matched := filterOwnedTPUSlices([]SliceInfo{parsed}, "ns-b", longOwner); len(matched) != 0 {
		t.Errorf("filterOwnedTPUSlices(ns-b, longOwner) = %+v, want 0 matches", matched)
	}

	allAnnotJSON := `{"metadata":{"name":"s-all-annot","annotations":{"tpu.google.com/owner-name":"train","tpu.google.com/owner-namespace":"ns-a","tpu.google.com/owner-kind":"JobSet"}},"spec":{"type":"tpu7x","topology":"2x2x1"}}`
	parsedAnnot, err := parseTPUSliceJSON(allAnnotJSON)
	if err != nil || parsedAnnot.OwnerName != "train" || parsedAnnot.OwnerNamespace != "ns-a" || parsedAnnot.OwnerKind != "JobSet" {
		t.Fatalf("parseTPUSliceJSON(all-annotation owner) = (%+v, %v)", parsedAnnot, err)
	}
	if matched := filterOwnedTPUSlices([]SliceInfo{parsedAnnot}, "ns-a", "train"); len(matched) != 1 {
		t.Errorf("filterOwnedTPUSlices(ns-a, train) = %+v, want 1 match", matched)
	}
	if matched := filterOwnedTPUSlices([]SliceInfo{parsedAnnot}, "ns-b", "train"); len(matched) != 0 {
		t.Errorf("filterOwnedTPUSlices(ns-b, train) = %+v, want 0 matches (cross-namespace isolation)", matched)
	}
}

func TestFormatSliceReadiness(t *testing.T) {
	t.Parallel()
	if got := formatSliceReadiness(nil); got != "" {
		t.Errorf("formatSliceReadiness(nil) = %q, want empty", got)
	}
	pending := SliceInfo{
		Name:               "my-job-main-job-0",
		TPUType:            "tpu7x",
		Topology:           "2x2x1",
		State:              "NotCreated",
		Ready:              false,
		ReadyMessage:       "waiting on slice controller",
		NodesLabeled:       false,
		NodesLabeledKnown:  true,
		NodesLabeledReason: "LabelingNodes",
	}
	formatted := formatSliceReadiness([]SliceInfo{pending})
	for _, want := range []string{"my-job-main-job-0", "waiting for TPU capacity / gang completion", "Ready=False reason=NotCreated: waiting on slice controller", "SliceNodesLabeled=False reason=LabelingNodes"} {
		if !strings.Contains(formatted, want) {
			t.Errorf("formatSliceReadiness missing %q:\n%s", want, formatted)
		}
	}

	withPart := pending
	withPart.PartitionIDs = []string{"p-0"}
	if out := formatSliceReadiness([]SliceInfo{withPart}); strings.Contains(out, "spec.partitionIds is empty") || !strings.Contains(out, "Ready=False reason=NotCreated") {
		t.Errorf("formatSliceReadiness(with partitionIds) = %q", out)
	}
	readyOut := formatSliceReadiness([]SliceInfo{{Name: "s-ready", TPUType: "tpu7x", Topology: "2x2x2", Ready: true, State: "READY", NodesLabeledKnown: true, NodesLabeled: true}})
	if readyOut != "Slice s-ready (type=tpu7x, topology=2x2x2): Ready (READY)" {
		t.Errorf("formatSliceReadiness(ready) = %q", readyOut)
	}
	readyEmptyState := formatSliceReadiness([]SliceInfo{{Name: "s-plain", Ready: true}})
	if readyEmptyState != "Slice s-plain: Ready (Ready)" {
		t.Errorf("formatSliceReadiness(ready empty state) = %q", readyEmptyState)
	}
	readyUnlabeled := formatSliceReadiness([]SliceInfo{{Name: "s-lbl", TPUType: "tpu7x", Topology: "2x2x1", Ready: true, State: "READY", NodesLabeledKnown: true, NodesLabeled: false, NodesLabeledReason: "LabelingNodes"}})
	if !strings.Contains(readyUnlabeled, "Ready (READY); SliceNodesLabeled=False reason=LabelingNodes") {
		t.Errorf("formatSliceReadiness(ready + unlabeled) = %q", readyUnlabeled)
	}
	termOut := formatSliceReadiness([]SliceInfo{{Name: "s-term", TPUType: "tpu7x", Topology: "2x2x1", Ready: false, Terminating: true, State: "Terminating"}})
	if termOut != "Slice s-term (type=tpu7x, topology=2x2x1): Terminating" {
		t.Errorf("formatSliceReadiness(terminating) = %q, want clean Terminating without capacity wait", termOut)
	}
}

func TestParseTPUSliceListJSON(t *testing.T) {
	t.Parallel()
	listJSON := `{"items":[null,{"metadata":{"name":"s2","deletionTimestamp":"2026-11-25T00:00:00Z"},"spec":{"type":"tpu7x","topology":"2x2x1"},"status":{"conditions":[{"type":"Ready","status":"True","reason":"READY","message":"synced"}]}},{"metadata":{"name":"s1"},"spec":{"type":"v6e","topology":"2x2","partitionIds":["p0"]},"status":{"conditions":[{"type":"Ready","status":"True","reason":"READY"}]}}]}`
	list, err := parseTPUSliceListJSON(listJSON)
	if err != nil || len(list) != 2 {
		t.Fatalf("parseTPUSliceListJSON = (%+v, %v), want 2 sorted non-null slices", list, err)
	}
	if list[0].Name != "s1" || !list[0].Ready || list[0].MachineType == "" {
		t.Errorf("list[0] = %+v, want sorted ready s1 with resolved MachineType", list[0])
	}
	if !list[1].Terminating || list[1].Ready || list[1].State != "Terminating" {
		t.Errorf("list[1] (terminating) = %+v, want Terminating=true Ready=false State=Terminating", list[1])
	}
	if list[1].Name != "s2" || list[1].ReadyMessage != "" {
		t.Errorf("list[1] name/message = (%q, %q), want (s2, '')", list[1].Name, list[1].ReadyMessage)
	}
}

func TestParseTPUSliceListJSON_EdgeCases(t *testing.T) {
	t.Parallel()
	if emptyList, err := parseTPUSliceListJSON("  "); err != nil || len(emptyList) != 0 {
		t.Errorf("parseTPUSliceListJSON(empty) = (%+v, %v), want nil, nil", emptyList, err)
	}
	for _, bad := range []string{"{bad", "null"} {
		if _, err := parseTPUSliceListJSON(bad); err == nil {
			t.Errorf("parseTPUSliceListJSON(%q) = nil, want error", bad)
		}
	}
	if unnamed, err := parseTPUSliceListJSON(`{"items":[{"metadata":{}},{"metadata":{"name":"s-ok"}}]}`); err != nil || len(unnamed) != 1 || unnamed[0].Name != "s-ok" {
		t.Errorf("parseTPUSliceListJSON(unnamed item) = (%+v, %v), want [s-ok]", unnamed, err)
	}
}

func TestParseTPUSliceJSON(t *testing.T) {
	t.Parallel()
	singleJSON := `{"metadata":{"name":"s3"},"spec":{"type":"tpu7x","topology":"2x2x2","partitionIds":["p1"]},"status":{"conditions":[{"type":"Ready","status":"True","reason":"READY"}]}}`
	single, err := parseTPUSliceJSON(singleJSON)
	if err != nil || single.Name != "s3" || single.TPUType != "tpu7x" || !single.Ready {
		t.Fatalf("parseTPUSliceJSON = (%+v, %v), want ready tpu7x slice s3", single, err)
	}
	for _, bad := range []string{"", "null", "{}", "{bad", `{"metadata":{}}`, `{"kind":"Status","status":"Failure"}`} {
		if _, err := parseTPUSliceJSON(bad); err == nil {
			t.Errorf("parseTPUSliceJSON(%q) = nil, want error", bad)
		}
	}
}

func TestFilterSliceEventsJSON_ChronologicalCapAndAPIVersionFilter(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	var events []corev1.Event
	for i := 0; i < 20; i++ {
		events = append(events, corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: fmt.Sprintf("ev-%02d", i)},
			InvolvedObject: corev1.ObjectReference{APIVersion: TPUSliceAPIGroupVersion + "/v1alpha1", Kind: "Slice", Name: "slice-b"},
			Type:           "Normal",
			Reason:         "Scheduling",
			LastTimestamp:  metav1.NewTime(base.Add(time.Duration(i) * time.Second)),
			Message:        fmt.Sprintf("older-%02d", i),
		})
	}
	events = append(events,
		corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "ev-other-group"},
			InvolvedObject: corev1.ObjectReference{APIVersion: "other.io/v1", Kind: "Slice", Name: "slice-a"},
			Type:           "Warning",
			Reason:         "WrongGroup",
			LastTimestamp:  metav1.NewTime(base.Add(200 * time.Second)),
			Message:        "must be filtered out",
		},
		corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "ev-other-kind"},
			InvolvedObject: corev1.ObjectReference{APIVersion: "v1", Kind: "Pod", Name: "slice-a"},
			Type:           "Warning",
			Reason:         "WrongKind",
			LastTimestamp:  metav1.NewTime(base.Add(201 * time.Second)),
			Message:        "pod must be filtered out",
		},
		corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "ev-newest-series"},
			InvolvedObject: corev1.ObjectReference{APIVersion: TPUSliceAPIGroupVersion + "/v1beta1", Kind: "Slice", Name: "slice-a"},
			Type:           "Warning",
			Reason:         "CapacityWait",
			Series:         &corev1.EventSeries{LastObservedTime: metav1.NewMicroTime(base.Add(100 * time.Second))},
			Message:        "line1\nline2\r\nline3",
		},
		corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "ev-mid-empty-apiversion"},
			InvolvedObject: corev1.ObjectReference{Name: "slice-a"},
			Type:           "Normal",
			Reason:         "Queued",
			EventTime:      metav1.NewMicroTime(base.Add(50 * time.Second)),
			Message:        "queued in gang",
		},
	)
	raw, err := json.Marshal(corev1.EventList{Items: events})
	if err != nil {
		t.Fatal(err)
	}
	out := filterSliceEventsJSON(string(raw), map[string]bool{"slice-a": true, "slice-b": true})
	lines := strings.Split(out, "\n")
	if len(lines) != maxSliceEvents {
		t.Fatalf("len(lines) = %d, want %d:\n%s", len(lines), maxSliceEvents, out)
	}
	for _, forbid := range []string{"older-00", "older-01", "WrongGroup", "WrongKind"} {
		if strings.Contains(out, forbid) {
			t.Errorf("filterSliceEventsJSON unexpectedly included %q:\n%s", forbid, out)
		}
	}
	if !strings.HasSuffix(lines[len(lines)-1], "slice-a [Warning] CapacityWait: line1 | line2 | line3") {
		t.Errorf("last event = %q, want newest multi-line slice-a event", lines[len(lines)-1])
	}
	if !strings.Contains(lines[len(lines)-2], "slice-a [Normal] Queued: queued in gang") {
		t.Errorf("second-to-last event = %q, want empty-apiVersion slice-a event", lines[len(lines)-2])
	}
}

func TestParseTPUSliceJSON_OmittedTopologyMultiHostFamilies(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		raw         string
		wantMachine string
		wantChips   int
	}{
		{
			name:        "tpu7x_omitted_topology",
			raw:         `{"metadata":{"name":"s-7x"},"spec":{"type":"tpu7x"}}`,
			wantMachine: "",
			wantChips:   0,
		},
		{
			name:        "v6e_omitted_topology",
			raw:         `{"metadata":{"name":"s-6e"},"spec":{"type":"v6e"}}`,
			wantMachine: "",
			wantChips:   0,
		},
		{
			name:        "v5e_omitted_topology",
			raw:         `{"metadata":{"name":"s-5e"},"spec":{"type":"v5e"}}`,
			wantMachine: "",
			wantChips:   0,
		},
		{
			name:        "v5p_omitted_topology_single_host_size",
			raw:         `{"metadata":{"name":"s-5p"},"spec":{"type":"v5p"}}`,
			wantMachine: "ct5p-hightpu-4t",
			wantChips:   4,
		},
		{
			name:        "v6e_ambiguous_8_chips",
			raw:         `{"metadata":{"name":"s-6e-8"},"spec":{"type":"v6e","topology":"2x4"}}`,
			wantMachine: "",
			wantChips:   0,
		},
	}
	for _, tc := range cases {
		got, err := parseTPUSliceJSON(tc.raw)
		if err != nil {
			t.Fatalf("%s: parseTPUSliceJSON err = %v", tc.name, err)
		}
		if got.MachineType != tc.wantMachine || got.ChipsPerNode != tc.wantChips {
			t.Errorf("%s: got (MachineType=%q, ChipsPerNode=%d), want (%q, %d)",
				tc.name, got.MachineType, got.ChipsPerNode, tc.wantMachine, tc.wantChips)
		}
	}
}

func TestFetchWorkloadSlices_BatchJobStaticLookupAndIndividualFallback(t *testing.T) {
	t.Run("batch_job_skips_cluster_list_and_uses_targeted_get", func(t *testing.T) {
		sliceJSON := `{"metadata":{"name":"static-job-slice"},"spec":{"type":"tpu7x","topology":"2x2x2","partitionIds":["p0"]},"status":{"conditions":[{"type":"Ready","status":"True","reason":"READY"}]}}`
		batchJobJSON := `{"spec":{"template":{"spec":{"nodeSelector":{"tpu.google.com/slice-name":"static-job-slice"}}}}}`
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get job -n ml -o json " + KubectlReadTimeout + " -- shared-name":                     {{ExitCode: 0, Stdout: batchJobJSON}},
			"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout + " -- static-job-slice": {{ExitCode: 0, Stdout: sliceJSON}},
		})
		orc := newMockedTestClient(mockExec)
		orc.KubeContext = "tpu-slice-ctx"

		gotSlices, staticNames := orc.fetchWorkloadSlices("ml", "shared-name", true)
		if len(staticNames) != 1 || staticNames[0] != "static-job-slice" || len(gotSlices) != 1 || gotSlices[0].Name != "static-job-slice" {
			t.Fatalf("fetchWorkloadSlices(isBatchJob=true) = (%+v, %v), want static-job-slice only", gotSlices, staticNames)
		}
		for _, call := range mockExec.Calls {
			if strings.HasSuffix(call, "get "+TPUSliceResource+" -o json "+KubectlReadTimeout) {
				t.Errorf("batch/v1 Job must not run cluster-wide Slice LIST: %v", mockExec.Calls)
			}
		}
	})

	t.Run("batch_job_non_tpu_makes_zero_slice_calls", func(t *testing.T) {
		cpuJobJSON := `{"spec":{"template":{"spec":{"nodeSelector":{"kubernetes.io/os":"linux"}}}}}`
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get job -n ml -o json " + KubectlReadTimeout + " -- cpu-job": {{ExitCode: 0, Stdout: cpuJobJSON}},
		})
		orc := newMockedTestClient(mockExec)
		orc.KubeContext = "tpu-slice-ctx"

		gotSlices, staticNames := orc.fetchWorkloadSlices("ml", "cpu-job", true)
		if len(gotSlices) != 0 || len(staticNames) != 0 {
			t.Fatalf("fetchWorkloadSlices(non-TPU batch Job) = (%+v, %v), want nil, nil", gotSlices, staticNames)
		}
		if len(mockExec.Calls) != 1 {
			t.Errorf("non-TPU batch Job must issue zero Slice API calls, got %v", mockExec.Calls)
		}
	})
}

func TestFetchWorkloadSlices_IndividualFallbackAndForbiddenFiltering(t *testing.T) {
	t.Run("list_failure_falls_back_to_individual_get_and_short_circuits_on_403", func(t *testing.T) {
		sliceJSON := `{"metadata":{"name":"s1"},"spec":{"type":"tpu7x","topology":"2x2x1","partitionIds":["p1"]},"status":{"conditions":[{"type":"Ready","status":"True","reason":"READY"}]}}`
		jsJSON := `{"spec":{"replicatedJobs":[{"name":"main-job","template":{"spec":{"template":{"spec":{"affinity":{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[{"matchExpressions":[{"key":"tpu.google.com/slice-name","operator":"In","values":["s1","s2","s3"]}]}]}}}}}}}}]}}`
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout:                       {{ExitCode: 1, Stderr: "list denied"}},
			"kubectl get jobsets.jobset.x-k8s.io -n ml -o json " + KubectlReadTimeout + " -- fallback": {{ExitCode: 0, Stdout: jsJSON}},
			"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout + " -- s1":            {{ExitCode: 0, Stdout: sliceJSON}},
			"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout + " -- s2":            {{ExitCode: 1, Stderr: "Error from server (Forbidden): slices is forbidden"}},
		})
		orc := newMockedTestClient(mockExec)
		orc.KubeContext = "tpu-slice-ctx"

		gotSlices, staticNames := orc.fetchWorkloadSlices("ml", "fallback", false)
		if len(staticNames) != 3 || len(gotSlices) != 1 || gotSlices[0].Name != "s1" {
			t.Fatalf("fetchWorkloadSlices(individual fallback) = (%+v, %v), want [s1] + 3 names", gotSlices, staticNames)
		}
		for _, call := range mockExec.Calls {
			if strings.HasSuffix(call, "-- s3") {
				t.Errorf("fetchSlicesIndividually must short-circuit on 403 Forbidden and skip s3: %v", mockExec.Calls)
			}
		}
	})

	t.Run("individual_get_ignores_non_rbac_forbidden_strings", func(t *testing.T) {
		s2JSON := `{"metadata":{"name":"s2"},"spec":{"type":"tpu7x","topology":"2x2x1"}}`
		s4JSON := `{"metadata":{"name":"s4"},"spec":{"type":"tpu7x","topology":"2x2x1"}}`
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout + " -- forbidden-slice": {{ExitCode: 1, Stderr: `Error from server (NotFound): slices.slice.tpu.google.com "forbidden-slice" not found`}},
			"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout + " -- s2":              {{ExitCode: 0, Stdout: s2JSON}},
			"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout + " -- spawn-fail":      {{ExitCode: -1, Stderr: "403 Forbidden"}},
			"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout + " -- proxy-html":      {{ExitCode: 1, Stderr: "<html><body>403 Forbidden</body></html>"}},
			"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout + " -- s4":              {{ExitCode: 0, Stdout: s4JSON}},
		})
		orc := newMockedTestClient(mockExec)
		got := orc.fetchSlicesIndividually([]string{"forbidden-slice", "s2", "spawn-fail", "proxy-html", "s4"})
		if len(got) != 2 || got[0].Name != "s2" || got[1].Name != "s4" {
			t.Fatalf("fetchSlicesIndividually(non-RBAC errors) = %+v, want [s2, s4]", got)
		}
	})
}

func TestFormatPendingSliceDiagnostics_AllReadyReturnsEmpty(t *testing.T) {
	readySlicesJSON := `{"items":[` +
		`{"metadata":{"name":"ready-job-main-job-0","labels":{"tpu.google.com/owner-name":"ready-job","tpu.google.com/owner-namespace":"ml"}},"spec":{"type":"tpu7x","topology":"2x2x2","partitionIds":["p0"]},"status":{"conditions":[{"type":"Ready","status":"True","reason":"SliceReady"}]}},` +
		`{"metadata":{"name":"ready-job-main-job-1","labels":{"tpu.google.com/owner-name":"ready-job","tpu.google.com/owner-namespace":"ml"}},"spec":{"type":"tpu7x","topology":"2x2x2","partitionIds":["p1"]},"status":{"conditions":[{"type":"Ready","status":"True","reason":"SliceReady"}]}}` +
		`]}`
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get " + TPUSliceResource + " -o json " + KubectlReadTimeout: {{ExitCode: 0, Stdout: readySlicesJSON}},
	})
	orc := newMockedTestClient(mockExec)
	kc := &k8stest.MockKubeClient{
		Namespace: "default",
		APIGroups: map[string]bool{TPUSliceAPIGroupVersion: true},
	}
	orc.KubeClient = kc
	orc.KubeContext = "tpu-slice-ctx"
	orc.EnableTPUSliceProbe = true

	if msg := orc.formatSliceDiagnostics("ml", "ready-job", false, true); msg != "" {
		t.Errorf("formatSliceDiagnostics(all slices Ready, onlyIfNotReady=true) = %q, want empty", msg)
	}
	if len(kc.APIGroupCalls) != 1 || len(mockExec.Calls) != 1 {
		t.Errorf("formatSliceDiagnostics(all slices Ready, onlyIfNotReady=true) apiProbes=%v calls=%v, want 1 API probe + 1 slice list (no events query)", kc.APIGroupCalls, mockExec.Calls)
	}
}

func TestHasTPUSliceAPI_RespectsEnvSchemeOverride(t *testing.T) {
	for _, tc := range []struct {
		scheme string
		want   bool
	}{
		{scheme: "generic", want: false},
		{scheme: "gke", want: false},
		{scheme: "tpu-slice", want: true},
	} {
		t.Run(tc.scheme, func(t *testing.T) {
			t.Setenv(LabelSchemeEnvVar, tc.scheme)
			mockExec := k8stest.NewMockExecutor(nil)
			orc := newMockedTestClient(mockExec)
			orc.KubeContext = "tpu-slice-ctx"
			orc.EnableTPUSliceProbe = true
			if got := orc.hasTPUSliceAPI(); got != tc.want || len(mockExec.Calls) != 0 {
				t.Errorf("hasTPUSliceAPI(override=%s) = (%v, calls=%v), want (%v, 0 calls)", tc.scheme, got, mockExec.Calls, tc.want)
			}
		})
	}
}

func TestTPUSlice_ForbidsSchedulerSliceNameLabel(t *testing.T) {
	contract := tpuSliceManifestContract{
		WorkloadLabelsYAML: tpuSlicePrefixLabel + ": dyn-job",
		PodLabelsYAML:      tpuSliceTypeLabel + ": tpu7x\n" + tpuSliceTopologyLabel + ": 2x2x1",
		CommPortEnabled:    true,
		DynamicTPUSlice:    true,
		SchedulerName:      tpuSliceSchedulerName,
	}
	jobSetWithSchedSliceName := `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: dyn-job
  labels:
    tpu.google.com/slice-prefix: dyn-job
    slice-scheduler.tpu.google.com/slice-name: stolen-slice
spec:
  replicatedJobs:
  - name: main-job
    template:
      spec:
        template:
          metadata:
            labels:
              tpu.google.com/type: tpu7x
              tpu.google.com/topology: 2x2x1
          spec:
            schedulerName: slice-scheduler
            containers:
            - name: workload-container
              ports:
              - containerPort: 8471
`
	if err := validateTPUSliceManifest(jobSetWithSchedSliceName, contract, "hint"); err == nil || !strings.Contains(err.Error(), tpuSliceSchedulerNameLabel) {
		t.Errorf("validateTPUSliceManifest(JobSet scheduler slice-name) err = %v, want %s error", err, tpuSliceSchedulerNameLabel)
	}

	podWithSchedSliceName := `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: dyn-job
  labels:
    tpu.google.com/slice-prefix: dyn-job
spec:
  replicatedJobs:
  - name: main-job
    template:
      metadata:
        labels:
          tpu.google.com/type: tpu7x
          tpu.google.com/topology: 2x2x1
      spec:
        template:
          metadata:
            labels:
              tpu.google.com/type: tpu7x
              tpu.google.com/topology: 2x2x1
              slice-scheduler.tpu.google.com/slice-name: stolen-slice
          spec:
            schedulerName: slice-scheduler
            containers:
            - name: workload-container
              ports:
              - containerPort: 8471
`
	if err := validateTPUSliceManifest(podWithSchedSliceName, contract, "hint"); err == nil || !strings.Contains(err.Error(), tpuSliceSchedulerNameLabel) {
		t.Errorf("validateTPUSliceManifest(Pod scheduler slice-name) err = %v, want %s error", err, tpuSliceSchedulerNameLabel)
	}
}

func TestTPUSlice_ForbidsSliceNameOnStaticReuseWorkloadMetadata(t *testing.T) {
	staticContract := tpuSliceManifestContract{
		PodLabelsYAML:   tpuSliceTypeLabel + ": tpu7x\n" + tpuSliceTopologyLabel + ": 2x2x1",
		CommPortEnabled: true,
		DynamicTPUSlice: false,
	}
	for _, key := range []string{tpuSliceNameLabel, tpuSliceSchedulerNameLabel} {
		jsManifest := fmt.Sprintf(`apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: static-job
  labels:
    %s: shared-slice
spec:
  replicatedJobs:
  - name: main-job
    template:
      spec:
        template:
          metadata:
            labels:
              tpu.google.com/type: tpu7x
              tpu.google.com/topology: 2x2x1
          spec:
            containers:
            - name: workload-container
              ports:
              - containerPort: 8471
`, key)
		if err := validateTPUSliceManifest(jsManifest, staticContract, "hint"); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("static JobSet with metadata.labels[%s] err = %v, want rejection", key, err)
		}

		batchJobManifest := fmt.Sprintf(`apiVersion: batch/v1
kind: Job
metadata:
  name: static-batch
  labels:
    %s: shared-slice
spec:
  template:
    metadata:
      labels:
        tpu.google.com/type: tpu7x
        tpu.google.com/topology: 2x2x1
    spec:
      containers:
      - name: workload-container
        ports:
        - containerPort: 8471
`, key)
		if err := validateTPUSliceManifest(batchJobManifest, staticContract, "hint"); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("static batch Job with metadata.labels[%s] err = %v, want rejection", key, err)
		}
	}
}

func TestTPUSlice_RejectsEmptyStringForbiddenLabelsAndAnnotations(t *testing.T) {
	contract := tpuSliceManifestContract{
		WorkloadLabelsYAML: tpuSlicePrefixLabel + ": dyn-job",
		PodLabelsYAML:      tpuSliceTypeLabel + ": tpu7x\n" + tpuSliceTopologyLabel + ": 2x2x1",
		CommPortEnabled:    true,
		DynamicTPUSlice:    true,
		SchedulerName:      tpuSliceSchedulerName,
	}
	emptySliceNameLabel := `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: dyn-job
  labels:
    tpu.google.com/slice-prefix: dyn-job
    tpu.google.com/slice-name: ""
spec:
  replicatedJobs:
  - name: main-job
    template:
      metadata:
        labels:
          tpu.google.com/type: tpu7x
          tpu.google.com/topology: 2x2x1
      spec:
        template:
          metadata:
            labels:
              tpu.google.com/type: tpu7x
              tpu.google.com/topology: 2x2x1
          spec:
            schedulerName: slice-scheduler
            containers:
            - name: workload-container
              ports:
              - containerPort: 8471
`
	if err := validateTPUSliceManifest(emptySliceNameLabel, contract, "hint"); err == nil || !strings.Contains(err.Error(), tpuSliceNameLabel) {
		t.Errorf("empty-value slice-name label err = %v, want rejection", err)
	}

	emptyExclusiveAnnot := `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: dyn-job
  labels:
    tpu.google.com/slice-prefix: dyn-job
  annotations:
    alpha.jobset.sigs.k8s.io/exclusive-topology: ""
spec:
  replicatedJobs:
  - name: main-job
    template:
      metadata:
        labels:
          tpu.google.com/type: tpu7x
          tpu.google.com/topology: 2x2x1
      spec:
        template:
          metadata:
            labels:
              tpu.google.com/type: tpu7x
              tpu.google.com/topology: 2x2x1
          spec:
            schedulerName: slice-scheduler
            containers:
            - name: workload-container
              ports:
              - containerPort: 8471
`
	if err := validateTPUSliceManifest(emptyExclusiveAnnot, contract, "hint"); err == nil || !strings.Contains(err.Error(), "exclusive-topology") {
		t.Errorf("empty-value exclusive-topology annotation err = %v, want rejection", err)
	}
}
