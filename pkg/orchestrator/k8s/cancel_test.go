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
	"fmt"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"reflect"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	testCancelClaim = "gcluster-nfs-10-0-0-1-export-abc123"
	testCancelPV    = testCancelClaim + "-default"
)

var testExtraGatewayPrefixes = []string{"gcluster-gcsfuse-", "gcluster-filestore-"}

func cancelManagedObj(kind, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       kind,
		"metadata": map[string]interface{}{
			"name":   name,
			"labels": map[string]interface{}{ManagedByLabel: ManagedByValue},
		},
	}}
}

func cancelUnmanagedObj(kind, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       kind,
		"metadata":   map[string]interface{}{"name": name},
	}}
}

func cancelClaimVolumes(claims []string) []interface{} {
	volumes := make([]interface{}, 0, len(claims))
	for i, c := range claims {
		volumes = append(volumes, map[string]interface{}{
			"name":                  fmt.Sprintf("vol-%d", i),
			"persistentVolumeClaim": map[string]interface{}{"claimName": c},
		})
	}
	return volumes
}

func cancelWorkloadWithClaims(kind, name string, labels, spec map[string]interface{}, claims ...string) unstructured.Unstructured {
	if spec == nil {
		spec = map[string]interface{}{}
	}
	spec["template"] = map[string]interface{}{"spec": map[string]interface{}{"volumes": cancelClaimVolumes(claims)}}
	m := map[string]interface{}{"name": name, "namespace": "default"}
	if labels != nil {
		m["labels"] = labels
	}
	return unstructured.Unstructured{Object: map[string]interface{}{"kind": kind, "metadata": m, "spec": spec}}
}

func cancelJobSetWithClaims(name string, suspend bool, claims ...string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "jobset.x-k8s.io/v1alpha2",
		"kind":       "JobSet",
		"metadata":   map[string]interface{}{"name": name, "namespace": "default"},
		"spec": map[string]interface{}{
			"suspend": suspend,
			"replicatedJobs": []interface{}{
				map[string]interface{}{
					"name": "main-job",
					"template": map[string]interface{}{
						"spec": map[string]interface{}{
							"template": map[string]interface{}{
								"spec": map[string]interface{}{"volumes": cancelClaimVolumes(claims)},
							},
						},
					},
				},
			},
		},
	}}
}

func cancelWithCondition(obj unstructured.Unstructured, condType string) unstructured.Unstructured {
	obj.Object["status"] = map[string]interface{}{
		"conditions": []interface{}{map[string]interface{}{"type": condType, "status": "True"}},
	}
	return obj
}

func cancelCompletedJobSet(name string, claims ...string) *unstructured.Unstructured {
	js := cancelWithCondition(*cancelJobSetWithClaims(name, false, claims...), "Completed")
	return &js
}

func cancelPodWithClaims(name, phase, jobSetName string, claims ...string) unstructured.Unstructured {
	m := map[string]interface{}{"name": name, "namespace": "default"}
	if jobSetName != "" {
		m["labels"] = map[string]interface{}{"jobset.sigs.k8s.io/jobset-name": jobSetName}
	}
	return unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata":   m,
		"spec":       map[string]interface{}{"volumes": cancelClaimVolumes(claims)},
		"status":     map[string]interface{}{"phase": phase},
	}}
}

func cancelGatewayPVC(name, volumeName string, age time.Duration) unstructured.Unstructured {
	pvc := *cancelManagedObj("PersistentVolumeClaim", name)
	pvc.SetCreationTimestamp(metav1.NewTime(time.Now().Add(-age)))
	if volumeName != "" {
		pvc.Object["spec"] = map[string]interface{}{"volumeName": volumeName}
	}
	return pvc
}

func cancelGatewayMock(extra map[string][]unstructured.Unstructured) *k8stest.MockKubeClient {
	objects := map[string][]unstructured.Unstructured{
		"persistentvolumeclaims": {cancelGatewayPVC(testCancelClaim, testCancelPV, time.Hour)},
		"persistentvolumes":      {*cancelManagedObj("PersistentVolume", testCancelPV)},
	}
	for k, v := range extra {
		objects[k] = v
	}
	return &k8stest.MockKubeClient{Namespace: "default", Objects: objects}
}

func assertCancelDeleted(t *testing.T, mock *k8stest.MockKubeClient, wantPVCs, wantPVs []string) {
	t.Helper()
	if got := mock.Deleted["persistentvolumeclaims"]; !reflect.DeepEqual(got, wantPVCs) {
		t.Errorf("deleted PVCs = %v, want %v", got, wantPVCs)
	}
	if got := mock.Deleted["persistentvolumes"]; !reflect.DeepEqual(got, wantPVs) {
		t.Errorf("deleted PVs = %v, want %v", got, wantPVs)
	}
}

func TestCollectClaimNames(t *testing.T) {
	t.Parallel()
	js := cancelJobSetWithClaims("job-a", false, "gcluster-gcsfuse-b-training", "my-own-pvc")
	got := collectClaimNames(js.Object)
	want := []string{"gcluster-gcsfuse-b-training", "my-own-pvc"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("collectClaimNames() = %v, want %v", got, want)
	}

	empty := &unstructured.Unstructured{Object: map[string]interface{}{"kind": "JobSet"}}
	if got := collectClaimNames(empty.Object); len(got) != 0 {
		t.Errorf("collectClaimNames() on empty object = %v, want empty", got)
	}
}

func TestReclaimStorageGateways_Consumers(t *testing.T) {
	suspended := map[string]interface{}{"suspend": true}
	tests := []struct {
		name    string
		objects map[string][]unstructured.Unstructured
		keep    bool
	}{
		{name: "no other consumers reclaims the gateway"},
		{name: "pods of the cancelled jobset are ignored",
			objects: map[string][]unstructured.Unstructured{"pods": {cancelPodWithClaims("job-a-0", "Running", "job-a", testCancelClaim)}}},
		{name: "terminated pods do not keep the gateway alive",
			objects: map[string][]unstructured.Unstructured{"pods": {cancelPodWithClaims("b-0", "Succeeded", "job-b", testCancelClaim), cancelPodWithClaims("c-0", "Failed", "job-c", testCancelClaim)}}},
		{name: "running pod of another job preserves the gateway", keep: true,
			objects: map[string][]unstructured.Unstructured{"pods": {cancelPodWithClaims("b-0", "Running", "job-b", testCancelClaim)}}},
		{name: "pending pod of another job preserves the gateway", keep: true,
			objects: map[string][]unstructured.Unstructured{"pods": {cancelPodWithClaims("b-0", "Pending", "job-b", testCancelClaim)}}},
		{name: "suspended kueue-queued jobset preserves the gateway", keep: true,
			objects: map[string][]unstructured.Unstructured{"jobsets": {*cancelJobSetWithClaims("job-queued", true, testCancelClaim)}}},
		{name: "completed jobset does not preserve the gateway",
			objects: map[string][]unstructured.Unstructured{"jobsets": {*cancelCompletedJobSet("job-done", testCancelClaim)}}},
		{name: "the cancelled jobset itself does not preserve the gateway",
			objects: map[string][]unstructured.Unstructured{"jobsets": {*cancelJobSetWithClaims("job-a", false, testCancelClaim)}}},
		{name: "a job left behind by the cancelled jobset is ignored",
			objects: map[string][]unstructured.Unstructured{"jobs": {cancelWorkloadWithClaims("Job", "job-a-main-0", map[string]interface{}{"jobset.sigs.k8s.io/jobset-name": "job-a"}, nil, testCancelClaim)}}},
		{name: "deployment scaled to zero preserves the gateway", keep: true,
			objects: map[string][]unstructured.Unstructured{"deployments": {cancelWorkloadWithClaims("Deployment", "web", nil, map[string]interface{}{"replicas": int64(0)}, testCancelClaim)}}},
		{name: "statefulset preserves the gateway", keep: true,
			objects: map[string][]unstructured.Unstructured{"statefulsets": {cancelWorkloadWithClaims("StatefulSet", "db", nil, nil, testCancelClaim)}}},
		{name: "suspended batch job preserves the gateway", keep: true,
			objects: map[string][]unstructured.Unstructured{"jobs": {cancelWorkloadWithClaims("Job", "batch", nil, suspended, testCancelClaim)}}},
		{name: "completed batch job does not preserve the gateway",
			objects: map[string][]unstructured.Unstructured{"jobs": {cancelWithCondition(cancelWorkloadWithClaims("Job", "batch", nil, nil, testCancelClaim), "Complete")}}},
		{name: "cronjob preserves the gateway", keep: true,
			objects: map[string][]unstructured.Unstructured{"cronjobs": {cancelWorkloadWithClaims("CronJob", "nightly", nil, nil, testCancelClaim)}}},
		{name: "consumers of a different claim are ignored",
			objects: map[string][]unstructured.Unstructured{"pods": {cancelPodWithClaims("b-0", "Running", "job-b", "some-other-pvc")}}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock := cancelGatewayMock(tc.objects)
			c := newTestClient(func(o *Client) { o.KubeClient = mock })
			c.reclaimStorageGatewaysForWorkload("default", "job-a", nil, false, nil)
			if tc.keep {
				assertCancelDeleted(t, mock, nil, nil)
			} else {
				assertCancelDeleted(t, mock, []string{testCancelClaim}, []string{testCancelPV})
			}
		})
	}
}

func TestReclaimStorageGateways_Ownership(t *testing.T) {
	forbidden := fmt.Errorf("forbidden")
	gcsClaim := "gcluster-gcsfuse-bucket-training-abc123"
	gcsPV := gcsClaim + "-default"
	nfsClaim := NFSGatewayPVCName("10.0.0.1", "exports/train")
	nfsPV := nfsClaim + "-default"

	tests := []struct {
		name          string
		pvcs          []unstructured.Unstructured
		pvs           []unstructured.Unstructured
		extraPrefixes []string
		getErr        error
		wantPVCs      []string
		wantPVs       []string
	}{
		{name: "labelled pair with extra prefix is deleted",
			pvcs:          []unstructured.Unstructured{cancelGatewayPVC(gcsClaim, "custom-pv-name", time.Hour)},
			pvs:           []unstructured.Unstructured{*cancelManagedObj("PersistentVolume", "custom-pv-name")},
			extraPrefixes: testExtraGatewayPrefixes,
			wantPVCs:      []string{gcsClaim}, wantPVs: []string{"custom-pv-name"}},
		{name: "extra prefix claim ignored when extraPrefixes is empty",
			pvcs: []unstructured.Unstructured{cancelGatewayPVC(gcsClaim, gcsPV, time.Hour)},
			pvs:  []unstructured.Unstructured{*cancelManagedObj("PersistentVolume", gcsPV)}},
		{name: "unused NFS gateway PVC and bound PV pair is reclaimed",
			pvcs:     []unstructured.Unstructured{cancelGatewayPVC(nfsClaim, nfsPV, time.Hour)},
			pvs:      []unstructured.Unstructured{*cancelManagedObj("PersistentVolume", nfsPV)},
			wantPVCs: []string{nfsClaim}, wantPVs: []string{nfsPV}},
		{name: "unlabelled bound PV blocks the whole gateway",
			pvcs: []unstructured.Unstructured{cancelGatewayPVC(testCancelClaim, testCancelPV, time.Hour)},
			pvs:  []unstructured.Unstructured{*cancelUnmanagedObj("PersistentVolume", testCancelPV)}},
		{name: "an already absent PV does not block reclaiming its PVC",
			pvcs:     []unstructured.Unstructured{cancelGatewayPVC(testCancelClaim, testCancelPV, time.Hour)},
			wantPVCs: []string{testCancelClaim}},
		{name: "an unbound PVC is deleted without touching any PV",
			pvcs:     []unstructured.Unstructured{cancelGatewayPVC(testCancelClaim, "", time.Hour)},
			wantPVCs: []string{testCancelClaim}},
		{name: "an unreadable PV fails safe and deletes nothing",
			pvcs:   []unstructured.Unstructured{cancelGatewayPVC(testCancelClaim, testCancelPV, time.Hour)},
			getErr: forbidden},
		{name: "a claim without the toolkit prefix is never deleted",
			pvcs: []unstructured.Unstructured{cancelGatewayPVC("my-own-pvc", testCancelPV, time.Hour)},
			pvs:  []unstructured.Unstructured{*cancelManagedObj("PersistentVolume", testCancelPV)}},
		{name: "a fresh gateway of another job is kept for the grace period",
			pvcs: []unstructured.Unstructured{cancelGatewayPVC(testCancelClaim, testCancelPV, time.Second)},
			pvs:  []unstructured.Unstructured{*cancelManagedObj("PersistentVolume", testCancelPV)}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock := &k8stest.MockKubeClient{Namespace: "default", GetErr: tc.getErr, Objects: map[string][]unstructured.Unstructured{
				"persistentvolumeclaims": tc.pvcs,
				"persistentvolumes":      tc.pvs,
			}}
			c := newTestClient(func(o *Client) { o.KubeClient = mock })
			c.reclaimStorageGatewaysForWorkload("default", "job-a", nil, false, tc.extraPrefixes)
			assertCancelDeleted(t, mock, tc.wantPVCs, tc.wantPVs)
		})
	}
}

func TestReclaimStorageGateways_ListAndDeleteErrors(t *testing.T) {
	for _, gvr := range append([]schema.GroupVersionResource{PVCGVR}, storageConsumerGVRs...) {
		t.Run(gvr.Resource+" failure deletes nothing", func(t *testing.T) {
			mock := cancelGatewayMock(nil)
			mock.ListErrs = map[string]error{gvr.Resource: fmt.Errorf("api down")}
			c := newTestClient(func(o *Client) { o.KubeClient = mock })
			c.reclaimStorageGatewaysForWorkload("default", "job-a", nil, false, nil)
			assertCancelDeleted(t, mock, nil, nil)
		})
	}

	t.Run("a kind the cluster does not serve is skipped", func(t *testing.T) {
		mock := cancelGatewayMock(nil)
		mock.ListErrs = map[string]error{"jobsets": apierrors.NewNotFound(JobSetGVR.GroupResource(), "")}
		c := newTestClient(func(o *Client) { o.KubeClient = mock })
		c.reclaimStorageGatewaysForWorkload("default", "job-a", nil, false, nil)
		assertCancelDeleted(t, mock, []string{testCancelClaim}, []string{testCancelPV})
	})

	t.Run("PVC NotFound still deletes bound PV", func(t *testing.T) {
		mock := cancelGatewayMock(nil)
		mock.DeleteErrs = map[string]error{"persistentvolumeclaims": apierrors.NewNotFound(PVCGVR.GroupResource(), testCancelClaim)}
		c := newTestClient(func(o *Client) { o.KubeClient = mock })
		c.reclaimStorageGatewaysForWorkload("default", "job-a", nil, false, nil)
		assertCancelDeleted(t, mock, nil, []string{testCancelPV})
	})

	t.Run("PVC delete forbidden preserves PV", func(t *testing.T) {
		mock := cancelGatewayMock(nil)
		mock.DeleteErrs = map[string]error{"persistentvolumeclaims": fmt.Errorf("forbidden")}
		c := newTestClient(func(o *Client) { o.KubeClient = mock })
		c.reclaimStorageGatewaysForWorkload("default", "job-a", nil, false, nil)
		assertCancelDeleted(t, mock, nil, nil)
	})

	t.Run("PVC delete conflict preserves gateway", func(t *testing.T) {
		mock := cancelGatewayMock(nil)
		mock.DeleteErrs = map[string]error{"persistentvolumeclaims": apierrors.NewConflict(PVCGVR.GroupResource(), testCancelClaim, fmt.Errorf("rv changed"))}
		c := newTestClient(func(o *Client) { o.KubeClient = mock })
		c.reclaimStorageGatewaysForWorkload("default", "job-a", nil, false, nil)
		assertCancelDeleted(t, mock, nil, nil)
	})
}

func TestDeleteStorageGateway_Preconditions(t *testing.T) {
	pvc := cancelGatewayPVC(testCancelClaim, testCancelPV, time.Hour)
	pvc.SetUID("pvc-uid")
	pvc.SetResourceVersion("42")
	boundPV := func(claimUID string) unstructured.Unstructured {
		pv := *cancelManagedObj("PersistentVolume", testCancelPV)
		pv.SetUID("pv-uid")
		pv.Object["spec"] = map[string]interface{}{"claimRef": map[string]interface{}{"uid": claimUID}}
		return pv
	}

	t.Run("PVC delete pins uid and resourceVersion, PV delete pins uid", func(t *testing.T) {
		mock := &k8stest.MockKubeClient{Objects: map[string][]unstructured.Unstructured{"persistentvolumes": {boundPV("pvc-uid")}}}
		c := newTestClient(func(o *Client) { o.KubeClient = mock })
		c.deleteStorageGateway("default", pvc.DeepCopy())
		assertCancelDeleted(t, mock, []string{testCancelClaim}, []string{testCancelPV})
		if pre := mock.DeletePre[testCancelClaim]; pre == nil || *pre.UID != "pvc-uid" || *pre.ResourceVersion != "42" {
			t.Errorf("PVC preconditions = %+v, want uid pvc-uid and resourceVersion 42", pre)
		}
		if pre := mock.DeletePre[testCancelPV]; pre == nil || *pre.UID != "pv-uid" || pre.ResourceVersion != nil {
			t.Errorf("PV preconditions = %+v, want uid pv-uid only", pre)
		}
	})

	t.Run("PV bound to a newer claim is kept", func(t *testing.T) {
		mock := &k8stest.MockKubeClient{Objects: map[string][]unstructured.Unstructured{"persistentvolumes": {boundPV("newer-uid")}}}
		c := newTestClient(func(o *Client) { o.KubeClient = mock })
		c.deleteStorageGateway("default", pvc.DeepCopy())
		assertCancelDeleted(t, mock, []string{testCancelClaim}, nil)
	})

	t.Run("PV delete failure logs pinned context", func(t *testing.T) {
		mock := &k8stest.MockKubeClient{
			Objects:    map[string][]unstructured.Unstructured{"persistentvolumes": {boundPV("pvc-uid")}},
			DeleteErrs: map[string]error{"persistentvolumes": fmt.Errorf("forbidden")},
		}
		c := newTestClient(func(o *Client) {
			o.KubeClient = mock
			o.KubeContext = "prod-ctx"
		})
		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		c.deleteStorageGateway("ml", pvc.DeepCopy())
		_, errOut := snap()
		want := "kubectl --context prod-ctx delete pv " + testCancelPV
		if !strings.Contains(errOut, want) {
			t.Fatalf("deleteStorageGateway stderr = %q, want %q", errOut, want)
		}
	})
}

func TestWithinGracePeriod(t *testing.T) {
	t.Parallel()
	stamped := func(age, claimedAgo time.Duration, claimedBy string) unstructured.Unstructured {
		pvc := cancelGatewayPVC(testCancelClaim, testCancelPV, age)
		pvc.SetAnnotations(map[string]string{
			LastClaimedAtAnnotation: time.Now().Add(-claimedAgo).UTC().Format(time.RFC3339Nano),
			LastClaimedByAnnotation: claimedBy,
		})
		return pvc
	}
	tests := []struct {
		name      string
		pvc       unstructured.Unstructured
		cancelled string
		ownClaims []string
		want      bool
	}{
		{name: "old gateway reused seconds ago by another job", pvc: stamped(time.Hour, time.Second, "job-b"), cancelled: "job-a", want: true},
		{name: "old gateway last claimed long ago", pvc: stamped(time.Hour, time.Hour, "job-b"), cancelled: "job-a"},
		{name: "cancelled job's own fresh claim is exempt", pvc: stamped(time.Second, time.Second, "job-a"), cancelled: "job-a"},
		{name: "own claim overwritten by another job is protected", pvc: stamped(time.Hour, time.Second, "job-b"), cancelled: "job-a", ownClaims: []string{testCancelClaim}, want: true},
		{name: "unstamped fresh gateway of another job", pvc: cancelGatewayPVC(testCancelClaim, testCancelPV, time.Second), cancelled: "job-a", want: true},
		{name: "unstamped fresh own gateway is exempt", pvc: cancelGatewayPVC(testCancelClaim, testCancelPV, time.Second), cancelled: "job-a", ownClaims: []string{testCancelClaim}},
		{name: "unparsable stamp falls back to creation time", pvc: func() unstructured.Unstructured {
			p := cancelGatewayPVC(testCancelClaim, testCancelPV, time.Hour)
			p.SetAnnotations(map[string]string{LastClaimedAtAnnotation: "yesterday", LastClaimedByAnnotation: "job-b"})
			return p
		}(), cancelled: "job-a"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := withinGracePeriod(&tc.pvc, tc.cancelled, tc.ownClaims); got != tc.want {
				t.Errorf("withinGracePeriod() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsFinishedAndCreatedByWorkload(t *testing.T) {
	t.Parallel()
	finTests := map[string]struct {
		obj  unstructured.Unstructured
		want bool
	}{
		"running pod":        {cancelPodWithClaims("p", "Running", ""), false},
		"pending pod":        {cancelPodWithClaims("p", "Pending", ""), false},
		"pod without phase":  {cancelPodWithClaims("p", "", ""), false},
		"succeeded pod":      {cancelPodWithClaims("p", "Succeeded", ""), true},
		"failed pod":         {cancelPodWithClaims("p", "Failed", ""), true},
		"suspended jobset":   {*cancelJobSetWithClaims("a", true), false},
		"running jobset":     {*cancelJobSetWithClaims("a", false), false},
		"completed jobset":   {*cancelCompletedJobSet("a"), true},
		"complete batch job": {cancelWithCondition(cancelWorkloadWithClaims("Job", "j", nil, nil), "Complete"), true},
		"failed batch job":   {cancelWithCondition(cancelWorkloadWithClaims("Job", "j", nil, nil), "Failed"), true},
		"deployment":         {cancelWithCondition(cancelWorkloadWithClaims("Deployment", "d", nil, nil), "Available"), false},
	}
	for name, tc := range finTests {
		if got := isFinished(&tc.obj); got != tc.want {
			t.Errorf("isFinished(%s) = %v, want %v", name, got, tc.want)
		}
	}

	pod := cancelPodWithClaims("p", "Running", "job-a")
	job := cancelWorkloadWithClaims("Job", "job-a-main-0", map[string]interface{}{"jobset.sigs.k8s.io/jobset-name": "job-a"}, nil)
	for _, tc := range []struct {
		name         string
		obj          unstructured.Unstructured
		gvr          schema.GroupVersionResource
		wl           string
		batchJobOnly bool
		want         bool
	}{
		{"pod of jobset", pod, PodGVR, "job-a", false, true},
		{"pod of other jobset", pod, PodGVR, "job-b", false, false},
		{"job of jobset", job, JobGVR, "job-a", false, true},
		{"jobset itself", *cancelJobSetWithClaims("job-a", false), JobSetGVR, "job-a", false, true},
		{"empty name", pod, PodGVR, "", false, false},
		{"batchJobOnly skips jobset", *cancelJobSetWithClaims("shared", false), JobSetGVR, "shared", true, false},
		{"batchJobOnly skips jobset pod", unstructured.Unstructured{Object: map[string]interface{}{
			"metadata": map[string]interface{}{"name": "p", "labels": map[string]interface{}{
				"jobset.sigs.k8s.io/jobset-name": "shared", "batch.kubernetes.io/job-name": "shared",
			}},
		}}, PodGVR, "shared", true, false},
		{"batchJobOnly matches standalone job pod", unstructured.Unstructured{Object: map[string]interface{}{
			"metadata": map[string]interface{}{"name": "p", "labels": map[string]interface{}{
				"batch.kubernetes.io/job-name": "shared",
			}},
		}}, PodGVR, "shared", true, true},
	} {
		if got := createdByWorkload(&tc.obj, tc.gvr, tc.wl, tc.batchJobOnly); got != tc.want {
			t.Errorf("%s: createdByWorkload() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestCancelJob_DirectClientFlows(t *testing.T) {
	t.Run("deletes JobSet and reclaims NFS gateway", func(t *testing.T) {
		mock := cancelGatewayMock(nil)
		c := newTestClient(func(o *Client) {
			o.KubeClient = mock
			o.Namespace = "default"
		})
		if err := c.CancelJob("job-b", orchestrator.CancelOptions{ClusterName: "k8s-c"}, nil); err != nil {
			t.Fatalf("CancelJob() err = %v", err)
		}
		assertCancelDeleted(t, mock, []string{testCancelClaim}, []string{testCancelPV})
	})

	t.Run("disable jobset cancels standalone batch Job and Service", func(t *testing.T) {
		jobObj := cancelWorkloadWithClaims("Job", "t3-job", map[string]interface{}{WorkloadLabel: "t3-job"}, nil)
		svcObj := unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Service",
			"metadata":   map[string]interface{}{"name": "t3-job", "namespace": "default", "labels": map[string]interface{}{WorkloadLabel: "t3-job"}},
		}}
		mock := &k8stest.MockKubeClient{
			Namespace: "default",
			Objects: map[string][]unstructured.Unstructured{
				"jobs":     {jobObj},
				"services": {svcObj},
			},
		}
		c := newTestClient(func(o *Client) {
			o.KubeClient = mock
			o.Namespace = "default"
			o.Addons = AddonPlan{Resolved: true, JobSetEnabled: false}
		})
		if err := c.CancelJob("t3-job", orchestrator.CancelOptions{ClusterName: "k8s-c"}, nil); err != nil {
			t.Fatalf("CancelJob(Tier-3) err = %v", err)
		}
		if !reflect.DeepEqual(mock.Deleted["jobs"], []string{"t3-job"}) || !reflect.DeepEqual(mock.Deleted["services"], []string{"t3-job"}) {
			t.Errorf("Deleted = %v, want jobs=[t3-job] and services=[t3-job]", mock.Deleted)
		}
	})

	t.Run("disable jobset missing batch Job returns actionable NotFound error", func(t *testing.T) {
		mock := &k8stest.MockKubeClient{Namespace: "default"}
		c := newTestClient(func(o *Client) {
			o.KubeClient = mock
			o.Namespace = "default"
			o.Addons = AddonPlan{Resolved: true, JobSetEnabled: false}
		})
		err := c.CancelJob("missing-job", orchestrator.CancelOptions{ClusterName: "k8s-c"}, nil)
		if err == nil || !strings.Contains(err.Error(), DisableJobSetEnvVar) {
			t.Fatalf("CancelJob(missing Tier-3) = %v, want error mentioning %s", err, DisableJobSetEnvVar)
		}
	})

	t.Run("refuses to delete unmanaged batch Job", func(t *testing.T) {
		unmanaged := cancelWorkloadWithClaims("Job", "foreign-job", nil, nil)
		mock := &k8stest.MockKubeClient{
			Namespace:  "default",
			DeleteErrs: map[string]error{"jobsets": apierrors.NewNotFound(JobSetGVR.GroupResource(), "foreign-job")},
			Objects:    map[string][]unstructured.Unstructured{"jobs": {unmanaged}},
		}
		c := newTestClient(func(o *Client) {
			o.KubeClient = mock
			o.Namespace = "default"
		})
		err := c.CancelJob("foreign-job", orchestrator.CancelOptions{ClusterName: "k8s-c"}, nil)
		if err == nil || !strings.Contains(err.Error(), "missing required label") {
			t.Fatalf("CancelJob(foreign job) = %v, want missing required label error", err)
		}
	})
}

type cancelPollingSliceClient struct {
	k8stest.MockKubeClient
	listSlices func(schema.GroupVersionResource, string) ([]unstructured.Unstructured, error)
}

func (p *cancelPollingSliceClient) ListResources(gvr schema.GroupVersionResource, ns, labelSelector, fieldSelector string) ([]unstructured.Unstructured, error) {
	if gvr == TPUSliceGVR || gvr == TPUSliceV1Beta1GVR {
		return p.listSlices(gvr, labelSelector)
	}
	return p.MockKubeClient.ListResources(gvr, ns, labelSelector, fieldSelector)
}

func makeCancelOwnedSlice(name, ownerNS, ownerName string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "slice.tpu.google.com/v1alpha1",
		"kind":       "Slice",
		"metadata": map[string]interface{}{
			"name": name,
			"labels": map[string]interface{}{
				tpuSliceOwnerNameLabel:      ownerName,
				tpuSliceOwnerNamespaceLabel: ownerNS,
			},
		},
	}}
}

func TestWaitForOwnedSlicesTeardownIfNeeded(t *testing.T) {
	t.Run("transient error recovers without logging released successfully", func(t *testing.T) {
		polls, sleeps := 0, 0
		kc := &cancelPollingSliceClient{
			MockKubeClient: k8stest.MockKubeClient{Namespace: "ml"},
			listSlices: func(schema.GroupVersionResource, string) ([]unstructured.Unstructured, error) {
				polls++
				if polls == 1 {
					return nil, errors.New("503 service unavailable")
				}
				return nil, nil
			},
		}
		readLogs, restore := logging.CaptureForTesting(t)
		defer restore()
		c := newTestClient(func(o *Client) {
			o.KubeClient = kc
			o.EnableTPUSliceProbe = true
			o.SliceTeardownTimeout = 30 * time.Second
			o.SliceTeardownInterval = 5 * time.Second
			o.SleepFunc = func(time.Duration) { sleeps++ }
		})
		c.waitForOwnedSlicesTeardown("ml", "flaky-job")
		infoLogs, errLogs := readLogs()
		if polls != 2 || sleeps != 1 || !strings.Contains(infoLogs+errLogs, "Transient error polling TPU Slice teardown") || strings.Contains(infoLogs+errLogs, "released successfully") {
			t.Errorf("unexpected polls=%d sleeps=%d logs=%q/%q", polls, sleeps, infoLogs, errLogs)
		}
	})

	t.Run("persistent_transient_error_times_out_cleanly", func(t *testing.T) {
		var totalSlept time.Duration
		kc := &cancelPollingSliceClient{
			MockKubeClient: k8stest.MockKubeClient{Namespace: "ml"},
			listSlices: func(schema.GroupVersionResource, string) ([]unstructured.Unstructured, error) {
				return nil, errors.New("503 down")
			},
		}
		readLogs, restore := logging.CaptureForTesting(t)
		defer restore()
		c := newTestClient(func(o *Client) {
			o.KubeClient = kc
			o.EnableTPUSliceProbe = true
			o.SliceTeardownTimeout = 15 * time.Second
			o.SliceTeardownInterval = 5 * time.Second
			o.SleepFunc = func(d time.Duration) { totalSlept += d }
		})
		c.waitForOwnedSlicesTeardown("ml", "down-job")
		infoLogs, errLogs := readLogs()
		if totalSlept != 15*time.Second || !strings.Contains(infoLogs+errLogs, "Timed out after 15s polling TPU Slice teardown") {
			t.Errorf("slept=%v logs=%q/%q, want 15s timeout warning", totalSlept, infoLogs, errLogs)
		}
	})

	t.Run("times out after 120s with throttled wait logs", func(t *testing.T) {
		var totalSlept time.Duration
		kc := &cancelPollingSliceClient{
			MockKubeClient: k8stest.MockKubeClient{Namespace: "ml"},
			listSlices: func(schema.GroupVersionResource, string) ([]unstructured.Unstructured, error) {
				return []unstructured.Unstructured{makeCancelOwnedSlice("stuck-slice", "ml", "stuck-job")}, nil
			},
		}
		readLogs, restore := logging.CaptureForTesting(t)
		defer restore()
		c := newTestClient(func(o *Client) {
			o.KubeClient = kc
			o.EnableTPUSliceProbe = true
			o.SliceTeardownTimeout = 120 * time.Second
			o.SliceTeardownInterval = 5 * time.Second
			o.SleepFunc = func(d time.Duration) { totalSlept += d }
		})
		c.waitForOwnedSlicesTeardown("ml", "stuck-job")
		infoLogs, errLogs := readLogs()
		if totalSlept != 120*time.Second || strings.Count(infoLogs, "Waiting for TPU slice controller to release optical links...") != 4 || !strings.Contains(infoLogs+errLogs, "Timed out after 2m0s waiting for TPU Slice(s) (stuck-slice)") {
			t.Errorf("unexpected slept=%v logs=%q/%q", totalSlept, infoLogs, errLogs)
		}
	})
}

func TestWaitForOwnedSlicesTeardownIfNeeded_ErrorKinds(t *testing.T) {
	t.Run("forbidden warns and nomatch/notfound is silent", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			err      error
			wantWarn bool
		}{
			{"forbidden", apierrors.NewForbidden(TPUSliceGVR.GroupResource(), "", errors.New("denied")), true},
			{"nomatch", &meta.NoResourceMatchError{PartialResource: TPUSliceGVR}, false},
			{"notfound", apierrors.NewNotFound(TPUSliceGVR.GroupResource(), ""), false},
		} {
			sleeps := 0
			kc := &cancelPollingSliceClient{
				MockKubeClient: k8stest.MockKubeClient{Namespace: "ml"},
				listSlices:     func(schema.GroupVersionResource, string) ([]unstructured.Unstructured, error) { return nil, tc.err },
			}
			readLogs, restore := logging.CaptureForTesting(t)
			c := newTestClient(func(o *Client) {
				o.KubeClient = kc
				o.EnableTPUSliceProbe = true
				o.SleepFunc = func(time.Duration) { sleeps++ }
			})
			c.waitForOwnedSlicesTeardown("ml", "err-job")
			infoLogs, errLogs := readLogs()
			restore()
			if sleeps != 0 || (tc.wantWarn && !strings.Contains(infoLogs+errLogs, "Insufficient RBAC permissions")) || (!tc.wantWarn && infoLogs+errLogs != "") {
				t.Errorf("%s: sleeps=%d logs=%q/%q", tc.name, sleeps, infoLogs, errLogs)
			}
		}
	})

	t.Run("default client requires Inventory with TPU slice signal", func(t *testing.T) {
		polls := 0
		kc := &cancelPollingSliceClient{
			MockKubeClient: k8stest.MockKubeClient{Namespace: "ml"},
			listSlices: func(schema.GroupVersionResource, string) ([]unstructured.Unstructured, error) {
				polls++
				return nil, nil
			},
		}
		c := newTestClient(func(o *Client) {
			o.KubeClient = kc
		})
		c.waitForOwnedSlicesTeardown("ml", "gke-job")
		if polls != 0 {
			t.Fatalf("EnableTPUSliceProbe=false with nil Inventory polled %d times, want 0", polls)
		}
		c.Inventory = &Inventory{TPUSliceAPIPresent: true}
		c.waitForOwnedSlicesTeardown("ml", "gke-job")
		if polls != 1 {
			t.Fatalf("EnableTPUSliceProbe=false with TPUSliceAPIPresent=true polled %d times, want 1", polls)
		}
	})

	t.Run("generic_scheme_override_skips_teardown_polling", func(t *testing.T) {
		t.Setenv(LabelSchemeEnvVar, "generic")
		c := newTestClient(func(o *Client) {
			o.KubeClient = &k8stest.MockKubeClient{Namespace: "ml"}
			o.EnableTPUSliceProbe = true
		})
		if c.canPollTPUSliceTeardown("any-job") {
			t.Errorf("canPollTPUSliceTeardown() = true under GCLUSTER_LABEL_SCHEME=generic, want false")
		}
	})
}

func TestCancelFallbackBatchJob_UninitializedClient(t *testing.T) {
	t.Parallel()
	c := newTestClient()
	deleted, verb, claims, err := c.cancelFallbackBatchJob("default", "my-job")
	if err == nil || deleted || verb != "" || len(claims) != 0 {
		t.Fatalf("cancelFallbackBatchJob(uninitialized) = (%v, %q, %v, %v), want error without panic", deleted, verb, claims, err)
	}
}

func makeOwnedSliceObj(name, ns, owner string) unstructured.Unstructured {
	labels := map[string]interface{}{tpuSliceOwnerNameLabel: owner}
	if ns != "" {
		labels[tpuSliceOwnerNamespaceLabel] = ns
	}
	return unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{
			"name":   name,
			"labels": labels,
		},
		"spec": map[string]interface{}{"type": "tpu7x", "topology": "2x2x2"},
	}}
}

func TestOrchestratorCancelJob_TPUSliceTeardownWait(t *testing.T) {
	t.Run("end_to_end_cancel_waits_for_owned_slices_and_isolates_namespaces", func(t *testing.T) {
		polls := 0
		var sleeps []time.Duration
		otherNsSlice := makeOwnedSliceObj("other-ns-dyn-job-0", "other-ns", "dyn-job")
		dynJS := unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "jobset.x-k8s.io/v1alpha2",
			"kind":       "JobSet",
			"metadata": map[string]interface{}{
				"name":      "dyn-job",
				"namespace": "ml",
				"labels":    map[string]interface{}{tpuSlicePrefixLabel: "dyn-job"},
			},
		}}
		client := &cancelPollingSliceClient{
			MockKubeClient: k8stest.MockKubeClient{
				Namespace: "ml",
				Objects:   map[string][]unstructured.Unstructured{"jobsets": {dynJS}},
			},
			listSlices: func(_ schema.GroupVersionResource, labelSelector string) ([]unstructured.Unstructured, error) {
				if labelSelector != "" {
					t.Errorf("labelSelector = %q, want empty", labelSelector)
				}
				polls++
				if polls == 1 {
					return []unstructured.Unstructured{
						makeOwnedSliceObj("dyn-job-main-job-0", "ml", "dyn-job-main-job-0"),
						makeOwnedSliceObj("dyn-job-main-job-1", "ml", "dyn-job-main-job-1"),
						otherNsSlice,
					}, nil
				}
				if polls == 2 {
					return []unstructured.Unstructured{
						makeOwnedSliceObj("dyn-job-main-job-1", "ml", "dyn-job-main-job-1"),
						otherNsSlice,
					}, nil
				}
				return []unstructured.Unstructured{otherNsSlice}, nil
			},
		}
		readLogs, restore := logging.CaptureForTesting(t)
		defer restore()

		mockExec := k8stest.NewMockExecutor(nil)
		orc := newTestK8sOrchestrator(mockExec, func(o *Orchestrator) {
			o.client.KubeContext = k8stest.TestContext
			o.client.KubeCluster = k8stest.TestContext
			o.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://10.0.0.1:6443", nil, nil, k8stest.TestContext))
			o.client.KubeClient = client
			o.client.SliceTeardownTimeout = 120 * time.Second
			o.client.SliceTeardownInterval = 5 * time.Second
			o.client.SleepFunc = func(d time.Duration) { sleeps = append(sleeps, d) }
		})

		if err := orc.CancelJob("dyn-job", orchestrator.CancelOptions{ClusterName: k8stest.TestContext, GKENamespace: "ml"}); err != nil {
			t.Fatalf("CancelJob() err = %v", err)
		}
		infoLogs, errLogs := readLogs()
		restore()

		if polls != 3 || len(sleeps) != 2 {
			t.Fatalf("polls=%d sleeps=%v, want 3 polls and 2 sleeps", polls, sleeps)
		}
		if len(mockExec.Calls) != 0 {
			t.Errorf("CancelJob must run zero subprocesses during slice teardown wait, got %v", mockExec.Calls)
		}
		if len(client.Deleted["slices"]) != 0 {
			t.Errorf("gcluster must never delete Slice CRs directly: %v", client.Deleted)
		}
		if strings.Count(infoLogs, "Waiting for TPU slice controller to release optical links...") != 2 {
			t.Errorf("expected 2 wait logs (initial 2 slices + shrunken 1 slice), got:\n%s", infoLogs)
		}
		if !strings.Contains(infoLogs+errLogs, "released successfully") {
			t.Errorf("expected release confirmation log, got:\n%s\n%s", infoLogs, errLogs)
		}
	})
}

func TestOrchestratorCancelJob_SkipsSlicePollForNonDynamicJobSets(t *testing.T) {
	makeJS := func(name string, labels map[string]interface{}, finalizers []interface{}, podSpec map[string]interface{}, podLabels map[string]interface{}) unstructured.Unstructured {
		metaObj := map[string]interface{}{"name": name, "namespace": "ml"}
		if labels != nil {
			metaObj["labels"] = labels
		}
		if finalizers != nil {
			metaObj["finalizers"] = finalizers
		}
		tmpl := map[string]interface{}{"spec": podSpec}
		if podLabels != nil {
			tmpl["metadata"] = map[string]interface{}{"labels": podLabels}
		}
		return unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "jobset.x-k8s.io/v1alpha2",
			"kind":       "JobSet",
			"metadata":   metaObj,
			"spec": map[string]interface{}{
				"replicatedJobs": []interface{}{
					map[string]interface{}{
						"name":     "main-job",
						"template": map[string]interface{}{"spec": map[string]interface{}{"template": tmpl}},
					},
				},
			},
		}}
	}

	cases := []struct {
		name      string
		js        unstructured.Unstructured
		wantPolls int
	}{
		{
			name:      "cpu_jobset_skips_slice_poll_and_403_warning",
			js:        makeJS("cpu-job", map[string]interface{}{"gcluster.google.com/workload": "cpu-job"}, nil, map[string]interface{}{}, nil),
			wantPolls: 0,
		},
		{
			name: "static_reuse_jobset_skips_slice_poll",
			js: makeJS("static-job", map[string]interface{}{"gcluster.google.com/workload": "static-job"}, nil,
				map[string]interface{}{"nodeSelector": map[string]interface{}{tpuSliceNameLabel: "ready-slice"}},
				map[string]interface{}{tpuSliceTypeLabel: "tpu7x"}),
			wantPolls: 0,
		},
		{
			name: "static_reuse_with_slice_scheduler_skips_slice_poll",
			js: makeJS("static-sched-job", map[string]interface{}{"gcluster.google.com/workload": "static-sched-job"}, nil,
				map[string]interface{}{
					"schedulerName": tpuSliceSchedulerName,
					"nodeSelector":  map[string]interface{}{tpuSliceNameLabel: "ready-slice"},
				},
				map[string]interface{}{tpuSliceTypeLabel: "tpu7x"}),
			wantPolls: 0,
		},
		{
			name:      "dynamic_slice_prefix_jobset_polls",
			js:        makeJS("dyn-prefix", map[string]interface{}{tpuSlicePrefixLabel: "dyn-prefix"}, nil, map[string]interface{}{}, nil),
			wantPolls: 1,
		},
		{
			name:      "finalizer_claimed_jobset_polls",
			js:        makeJS("dyn-fin", nil, []interface{}{tpuSliceSchedulerFinalizer}, map[string]interface{}{}, nil),
			wantPolls: 1,
		},
		{
			name: "legacy_dynamic_jobset_without_static_selector_polls",
			js: makeJS("dyn-legacy", nil, nil,
				map[string]interface{}{"schedulerName": tpuSliceSchedulerName},
				map[string]interface{}{tpuSliceTypeLabel: "tpu7x"}),
			wantPolls: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			polls := 0
			client := &cancelPollingSliceClient{
				MockKubeClient: k8stest.MockKubeClient{
					Namespace: "ml",
					Objects:   map[string][]unstructured.Unstructured{"jobsets": {tc.js}},
				},
				listSlices: func(schema.GroupVersionResource, string) ([]unstructured.Unstructured, error) {
					polls++
					if tc.wantPolls == 0 {
						return nil, apierrors.NewForbidden(TPUSliceGVR.GroupResource(), "", errors.New("denied"))
					}
					return nil, nil
				},
			}
			readLogs, restore := logging.CaptureForTesting(t)
			defer restore()

			orc := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil), func(o *Orchestrator) {
				o.client.KubeContext = k8stest.TestContext
				o.client.KubeCluster = k8stest.TestContext
				o.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://10.0.0.1:6443", nil, nil, k8stest.TestContext))
				o.client.KubeClient = client
			})

			if err := orc.CancelJob(tc.js.GetName(), orchestrator.CancelOptions{ClusterName: k8stest.TestContext, GKENamespace: "ml"}); err != nil {
				t.Fatalf("CancelJob(%s) err = %v", tc.name, err)
			}
			infoLogs, errLogs := readLogs()
			restore()

			if polls != tc.wantPolls {
				t.Errorf("%s: slice polls = %d, want %d", tc.name, polls, tc.wantPolls)
			}
			if tc.wantPolls == 0 && strings.Contains(infoLogs+errLogs, "Insufficient RBAC permissions") {
				t.Errorf("%s: unexpected 403 RBAC warning:\n%s\n%s", tc.name, infoLogs, errLogs)
			}
		})
	}
}

func TestOrchestratorCancelJob_GetForbiddenStillPollsOwnedSlices(t *testing.T) {
	polls := 0
	client := &cancelPollingSliceClient{
		MockKubeClient: k8stest.MockKubeClient{
			Namespace: "ml",
			APIGroups: map[string]bool{"jobset.x-k8s.io": true},
			GetErr:    apierrors.NewForbidden(schema.GroupResource{Group: "jobset.x-k8s.io", Resource: "jobsets"}, "dyn-job", errors.New("denied")),
		},
		listSlices: func(schema.GroupVersionResource, string) ([]unstructured.Unstructured, error) {
			polls++
			return nil, nil
		},
	}
	orc := newTestK8sOrchestrator(k8stest.NewMockExecutor(nil), func(o *Orchestrator) {
		o.client.KubeContext = k8stest.TestContext
		o.client.KubeCluster = k8stest.TestContext
		o.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://10.0.0.1:6443", nil, nil, k8stest.TestContext))
		o.client.KubeClient = client
	})
	if err := orc.CancelJob("dyn-job", orchestrator.CancelOptions{ClusterName: k8stest.TestContext, GKENamespace: "ml"}); err != nil {
		t.Fatalf("CancelJob(get 403) err = %v", err)
	}
	if polls != 1 {
		t.Errorf("CancelJob(get 403) slice polls = %d, want 1", polls)
	}
}
