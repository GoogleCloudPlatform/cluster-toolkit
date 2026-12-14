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
	"errors"
	"fmt"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"
	"reflect"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/dynamic"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

const (
	testClaim = "gcluster-gcsfuse-bucket-training-abc123"
	testPV    = testClaim + "-default"
)

func claimVolumes(claims []string) []interface{} {
	volumes := make([]interface{}, 0, len(claims))
	for i, c := range claims {
		volumes = append(volumes, map[string]interface{}{
			"name":                  fmt.Sprintf("vol-%d", i),
			"persistentVolumeClaim": map[string]interface{}{"claimName": c},
		})
	}
	return volumes
}

// workloadWithClaims builds a controller whose pod template mounts claims.
func workloadWithClaims(kind, name string, labels map[string]interface{}, spec map[string]interface{}, claims ...string) unstructured.Unstructured {
	if spec == nil {
		spec = map[string]interface{}{}
	}
	spec["template"] = map[string]interface{}{"spec": map[string]interface{}{"volumes": claimVolumes(claims)}}
	meta := map[string]interface{}{"name": name, "namespace": "default"}
	if labels != nil {
		meta["labels"] = labels
	}
	return unstructured.Unstructured{Object: map[string]interface{}{"kind": kind, "metadata": meta, "spec": spec}}
}

func jobSetWithClaims(name string, suspend bool, claims ...string) *unstructured.Unstructured {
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
								"spec": map[string]interface{}{"volumes": claimVolumes(claims)},
							},
						},
					},
				},
			},
		},
	}}
}

func withCondition(obj unstructured.Unstructured, condType string) unstructured.Unstructured {
	obj.Object["status"] = map[string]interface{}{
		"conditions": []interface{}{map[string]interface{}{"type": condType, "status": "True"}},
	}
	return obj
}

func completedJobSet(name string, claims ...string) *unstructured.Unstructured {
	js := withCondition(*jobSetWithClaims(name, false, claims...), "Completed")
	return &js
}

func podWithClaims(name, phase, jobSetName string, claims ...string) unstructured.Unstructured {
	meta := map[string]interface{}{"name": name, "namespace": "default"}
	if jobSetName != "" {
		meta["labels"] = map[string]interface{}{"jobset.sigs.k8s.io/jobset-name": jobSetName}
	}
	return unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata":   meta,
		"spec":       map[string]interface{}{"volumes": claimVolumes(claims)},
		"status":     map[string]interface{}{"phase": phase},
	}}
}

// gatewayPVC builds a managed gateway claim of the given age bound to volumeName ("" means unbound).
func gatewayPVC(name, volumeName string, age time.Duration) unstructured.Unstructured {
	pvc := *managedStorageObject("PersistentVolumeClaim", name)
	pvc.SetCreationTimestamp(metav1.NewTime(time.Now().Add(-age)))
	if volumeName != "" {
		pvc.Object["spec"] = map[string]interface{}{"volumeName": volumeName}
	}
	return pvc
}

// gatewayMock returns a client holding one old, bound, fully labelled gateway plus extra objects.
func gatewayMock(extra map[string][]unstructured.Unstructured) *k8stest.MockKubeClient {
	objects := map[string][]unstructured.Unstructured{
		"persistentvolumeclaims": {gatewayPVC(testClaim, testPV, time.Hour)},
		"persistentvolumes":      {*managedStorageObject("PersistentVolume", testPV)},
	}
	for k, v := range extra {
		objects[k] = v
	}
	return &k8stest.MockKubeClient{Namespace: "default", Objects: objects}
}

func assertDeleted(t *testing.T, mock *k8stest.MockKubeClient, wantPVCs, wantPVs []string) {
	t.Helper()
	if got := mock.Deleted["persistentvolumeclaims"]; !reflect.DeepEqual(got, wantPVCs) {
		t.Errorf("deleted PVCs = %v, want %v", got, wantPVCs)
	}
	if got := mock.Deleted["persistentvolumes"]; !reflect.DeepEqual(got, wantPVs) {
		t.Errorf("deleted PVs = %v, want %v", got, wantPVs)
	}
}

func TestCollectClaimNames(t *testing.T) {
	js := jobSetWithClaims("job-a", false, "gcluster-gcsfuse-b-training", "my-own-pvc")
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

// nopDynamicClient satisfies getDynamicClient without a kubeconfig; CancelJob
// only talks to the cluster through the mocked KubeClient.
type nopDynamicClient struct{ dynamic.Interface }

// cancelTestOrchestrator returns an orchestrator whose CancelJob runs with no
// cluster contact: gcloud/kubectl calls succeed and the namespace is preset.
func cancelTestOrchestrator(kc k8s.KubeClient) *GKEOrchestrator {
	ex := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud":  {{ExitCode: 0}, {ExitCode: 0}, {ExitCode: 0}},
		"kubectl": {{ExitCode: 0}, {ExitCode: 0}, {ExitCode: 0}},
	})
	return newTestOrchestrator("", func(o *GKEOrchestrator) {
		o.client.Executor = ex
		o.client.KubeClient = kc
		o.client.Namespace = "default"
		o.client.DynClient = nopDynamicClient{}
		o.client.KubeconfigLoader = k8stest.StaticLoader(clientcmdapi.NewConfig())
		o.clusterDescriber = gcloudFallbackClusterDescriber{}
		o.client.ContextProber = func(string) (k8s.ProbeOutcome, string) { return k8s.ProbeOK, "" }
	})
}

var cancelOpts = orchestrator.CancelOptions{ClusterName: "c", ClusterLocation: "us-central1", ProjectID: "p"}

// TestCancelJob_SweepsGatewaysLeftByTTLExpiredJobs covers a gateway whose
// JobSet was already removed by --gke-ttl-after-finished: it is no longer
// referenced by any JobSet, but the namespace sweep must still reclaim it.
func TestCancelJob_SweepsGatewaysLeftByTTLExpiredJobs(t *testing.T) {
	mock := gatewayMock(nil)
	orc := cancelTestOrchestrator(mock)
	if err := orc.CancelJob("job-b", cancelOpts); err != nil {
		t.Fatalf("CancelJob() unexpected error: %v", err)
	}
	assertDeleted(t, mock, []string{testClaim}, []string{testPV})
	if orc.client.KubeContext != "gke_p_us-central1_c" {
		t.Errorf("kubeContext = %q, want %q", orc.client.KubeContext, "gke_p_us-central1_c")
	}
	if len(orc.client.Executor.(*k8stest.MockExecutor).Contexts) != 0 {
		t.Errorf("expected 0 kubectl subprocess calls during CancelJob, got %v", orc.client.Executor.(*k8stest.MockExecutor).Calls)
	}
}

// TestCancelJob_NotFoundStillReclaimsAndReportsError covers cancelling a job
// that TTL already deleted: storage is still swept, but the caller is told the
// job was not found so a mistyped name is not silently accepted.
func TestCancelJob_NotFoundStillReclaimsAndReportsError(t *testing.T) {
	mock := gatewayMock(nil)
	mock.DeleteJobSetErr = apierrors.NewNotFound(k8s.JobSetGVR.GroupResource(), "job-a")

	err := cancelTestOrchestrator(mock).CancelJob("job-a", cancelOpts)
	if err == nil || !apierrors.IsNotFound(errors.Unwrap(err)) {
		t.Fatalf("CancelJob() = %v, want a wrapped NotFound error", err)
	}
	assertDeleted(t, mock, []string{testClaim}, []string{testPV})
}

// TestCancelJob_OtherDeleteErrorSkipsCleanup makes sure a real API failure on
// the JobSet delete aborts before any storage is touched.
func TestCancelJob_OtherDeleteErrorSkipsCleanup(t *testing.T) {
	mock := gatewayMock(nil)
	mock.DeleteJobSetErr = fmt.Errorf("forbidden")
	if err := cancelTestOrchestrator(mock).CancelJob("job-a", cancelOpts); err == nil {
		t.Fatal("CancelJob() expected an error")
	}
	assertDeleted(t, mock, nil, nil)
}

// TestCancelJob_FinishedJobUsesCleanupVerb checks the Cancel/Cleanup choice comes from the fetched JobSet.
func TestCancelJob_FinishedJobUsesCleanupVerb(t *testing.T) {
	for name, tc := range map[string]struct {
		js   *unstructured.Unstructured
		verb string
	}{
		"finished job": {js: completedJobSet("job-a"), verb: "cleanup operation failed"},
		"running job":  {js: jobSetWithClaims("job-a", false), verb: "cancel operation failed"},
	} {
		t.Run(name, func(t *testing.T) {
			mock := gatewayMock(map[string][]unstructured.Unstructured{"jobsets": {*tc.js}})
			mock.DeleteJobSetErr = fmt.Errorf("forbidden")
			err := cancelTestOrchestrator(mock).CancelJob("job-a", cancelOpts)
			if err == nil || !strings.Contains(err.Error(), tc.verb) {
				t.Fatalf("CancelJob() = %v, want error containing %q", err, tc.verb)
			}
		})
	}
}

// TestCancelJob_GracePeriodExemptsOwnGateways covers cancelling right after submit: the job's own fresh
// gateway is reclaimed, while a fresh gateway of another job that may still be mid-submit is kept.
func TestCancelJob_GracePeriodExemptsOwnGateways(t *testing.T) {
	const own, other = "gcluster-gcsfuse-own-serving-111111", "gcluster-gcsfuse-other-serving-222222"
	mock := &k8stest.MockKubeClient{Namespace: "default", Objects: map[string][]unstructured.Unstructured{
		"persistentvolumeclaims": {gatewayPVC(own, own+"-default", time.Second), gatewayPVC(other, other+"-default", time.Second)},
		"persistentvolumes":      {*managedStorageObject("PersistentVolume", own+"-default"), *managedStorageObject("PersistentVolume", other+"-default")},
		"jobsets":                {*jobSetWithClaims("job-a", false, own)},
	}}
	if err := cancelTestOrchestrator(mock).CancelJob("job-a", cancelOpts); err != nil {
		t.Fatalf("CancelJob() unexpected error: %v", err)
	}
	assertDeleted(t, mock, []string{own}, []string{own + "-default"})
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
			objects: map[string][]unstructured.Unstructured{"pods": {podWithClaims("job-a-0", "Running", "job-a", testClaim)}}},
		{name: "terminated pods do not keep the gateway alive",
			objects: map[string][]unstructured.Unstructured{"pods": {podWithClaims("b-0", "Succeeded", "job-b", testClaim), podWithClaims("c-0", "Failed", "job-c", testClaim)}}},
		{name: "running pod of another job preserves the gateway", keep: true,
			objects: map[string][]unstructured.Unstructured{"pods": {podWithClaims("b-0", "Running", "job-b", testClaim)}}},
		{name: "pending pod of another job preserves the gateway", keep: true,
			objects: map[string][]unstructured.Unstructured{"pods": {podWithClaims("b-0", "Pending", "job-b", testClaim)}}},
		{name: "suspended kueue-queued jobset preserves the gateway", keep: true,
			objects: map[string][]unstructured.Unstructured{"jobsets": {*jobSetWithClaims("job-queued", true, testClaim)}}},
		{name: "completed jobset does not preserve the gateway",
			objects: map[string][]unstructured.Unstructured{"jobsets": {*completedJobSet("job-done", testClaim)}}},
		{name: "the cancelled jobset itself does not preserve the gateway",
			objects: map[string][]unstructured.Unstructured{"jobsets": {*jobSetWithClaims("job-a", false, testClaim)}}},
		{name: "a job left behind by the cancelled jobset is ignored",
			objects: map[string][]unstructured.Unstructured{"jobs": {workloadWithClaims("Job", "job-a-main-0", map[string]interface{}{"jobset.sigs.k8s.io/jobset-name": "job-a"}, nil, testClaim)}}},
		{name: "deployment scaled to zero preserves the gateway", keep: true,
			objects: map[string][]unstructured.Unstructured{"deployments": {workloadWithClaims("Deployment", "web", nil, map[string]interface{}{"replicas": int64(0)}, testClaim)}}},
		{name: "statefulset preserves the gateway", keep: true,
			objects: map[string][]unstructured.Unstructured{"statefulsets": {workloadWithClaims("StatefulSet", "db", nil, nil, testClaim)}}},
		{name: "suspended batch job preserves the gateway", keep: true,
			objects: map[string][]unstructured.Unstructured{"jobs": {workloadWithClaims("Job", "batch", nil, suspended, testClaim)}}},
		{name: "completed batch job does not preserve the gateway",
			objects: map[string][]unstructured.Unstructured{"jobs": {withCondition(workloadWithClaims("Job", "batch", nil, nil, testClaim), "Complete")}}},
		{name: "cronjob preserves the gateway", keep: true,
			objects: map[string][]unstructured.Unstructured{"cronjobs": {workloadWithClaims("CronJob", "nightly", nil, nil, testClaim)}}},
		{name: "consumers of a different claim are ignored",
			objects: map[string][]unstructured.Unstructured{"pods": {podWithClaims("b-0", "Running", "job-b", "some-other-pvc")}}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock := gatewayMock(tc.objects)
			(newTestOrchestrator("", func(o *GKEOrchestrator) {
				o.client.KubeClient = mock
			})).reclaimStorageGateways("default", "job-a", nil)
			if tc.keep {
				assertDeleted(t, mock, nil, nil)
			} else {
				assertDeleted(t, mock, []string{testClaim}, []string{testPV})
			}
		})
	}
}

func TestReclaimStorageGateways_Ownership(t *testing.T) {
	forbidden := fmt.Errorf("forbidden")
	tests := []struct {
		name     string
		pvcs     []unstructured.Unstructured
		pvs      []unstructured.Unstructured
		getErr   error
		wantPVCs []string
		wantPVs  []string
	}{
		{name: "labelled pair is deleted, PV found through spec.volumeName",
			pvcs:     []unstructured.Unstructured{gatewayPVC(testClaim, "custom-pv-name", time.Hour)},
			pvs:      []unstructured.Unstructured{*managedStorageObject("PersistentVolume", "custom-pv-name")},
			wantPVCs: []string{testClaim}, wantPVs: []string{"custom-pv-name"}},
		{name: "unused NFS gateway PVC and bound PV pair is reclaimed",
			pvcs:     []unstructured.Unstructured{gatewayPVC(k8s.NFSGatewayPVCName("10.0.0.1", "exports/train"), k8s.NFSGatewayPVCName("10.0.0.1", "exports/train")+"-default", time.Hour)},
			pvs:      []unstructured.Unstructured{*managedStorageObject("PersistentVolume", k8s.NFSGatewayPVCName("10.0.0.1", "exports/train")+"-default")},
			wantPVCs: []string{k8s.NFSGatewayPVCName("10.0.0.1", "exports/train")}, wantPVs: []string{k8s.NFSGatewayPVCName("10.0.0.1", "exports/train") + "-default"}},
		{name: "unlabelled bound PV blocks the whole gateway",
			pvcs: []unstructured.Unstructured{gatewayPVC(testClaim, testPV, time.Hour)},
			pvs:  []unstructured.Unstructured{*unmanagedStorageObject("PersistentVolume", testPV)}},
		{name: "an already absent PV does not block reclaiming its PVC",
			pvcs:     []unstructured.Unstructured{gatewayPVC(testClaim, testPV, time.Hour)},
			wantPVCs: []string{testClaim}},
		{name: "an unbound PVC is deleted without touching any PV",
			pvcs:     []unstructured.Unstructured{gatewayPVC(testClaim, "", time.Hour)},
			wantPVCs: []string{testClaim}},
		{name: "an unreadable PV fails safe and deletes nothing",
			pvcs:   []unstructured.Unstructured{gatewayPVC(testClaim, testPV, time.Hour)},
			getErr: forbidden},
		{name: "a claim without the toolkit prefix is never deleted",
			pvcs: []unstructured.Unstructured{gatewayPVC("my-own-pvc", testPV, time.Hour)},
			pvs:  []unstructured.Unstructured{*managedStorageObject("PersistentVolume", testPV)}},
		{name: "a fresh gateway of another job is kept for the grace period",
			pvcs: []unstructured.Unstructured{gatewayPVC(testClaim, testPV, time.Second)},
			pvs:  []unstructured.Unstructured{*managedStorageObject("PersistentVolume", testPV)}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock := &k8stest.MockKubeClient{Namespace: "default", GetErr: tc.getErr, Objects: map[string][]unstructured.Unstructured{
				"persistentvolumeclaims": tc.pvcs,
				"persistentvolumes":      tc.pvs,
			}}
			(newTestOrchestrator("", func(o *GKEOrchestrator) {
				o.client.KubeClient = mock
			})).reclaimStorageGateways("default", "job-a", nil)
			assertDeleted(t, mock, tc.wantPVCs, tc.wantPVs)
		})
	}
}

func TestReclaimStorageGateways_ListErrors(t *testing.T) {
	for _, gvr := range append([]schema.GroupVersionResource{k8s.PVCGVR}, storageConsumerGVRs...) {
		t.Run(gvr.Resource+" failure deletes nothing", func(t *testing.T) {
			mock := gatewayMock(nil)
			mock.ListErrs = map[string]error{gvr.Resource: fmt.Errorf("api down")}
			(newTestOrchestrator("", func(o *GKEOrchestrator) {
				o.client.KubeClient = mock
			})).reclaimStorageGateways("default", "job-a", nil)
			assertDeleted(t, mock, nil, nil)
		})
	}

	t.Run("a kind the cluster does not serve is skipped", func(t *testing.T) {
		mock := gatewayMock(nil)
		mock.ListErrs = map[string]error{"jobsets": apierrors.NewNotFound(k8s.JobSetGVR.GroupResource(), "")}
		(newTestOrchestrator("", func(o *GKEOrchestrator) {
			o.client.KubeClient = mock
		})).reclaimStorageGateways("default", "job-a", nil)
		assertDeleted(t, mock, []string{testClaim}, []string{testPV})
	})
}

func TestReclaimStorageGateways_DeleteErrors(t *testing.T) {
	notFound := apierrors.NewNotFound(k8s.PVCGVR.GroupResource(), testClaim)

	gone := gatewayMock(nil)
	gone.DeleteErrs = map[string]error{"persistentvolumeclaims": notFound}
	(newTestOrchestrator("", func(o *GKEOrchestrator) {
		o.client.KubeClient = gone
	})).reclaimStorageGateways("default", "job-a", nil)
	assertDeleted(t, gone, nil, []string{testPV})

	failed := gatewayMock(nil)
	failed.DeleteErrs = map[string]error{"persistentvolumeclaims": fmt.Errorf("forbidden")}
	(newTestOrchestrator("", func(o *GKEOrchestrator) {
		o.client.KubeClient = failed
	})).reclaimStorageGateways("default", "job-a", nil)
	assertDeleted(t, failed, nil, nil)
}

// A submit that claimed the gateway after the scan bumps its resourceVersion, so the conditional delete conflicts.
func TestReclaimStorageGateways_ConflictPreservesGateway(t *testing.T) {
	mock := gatewayMock(nil)
	mock.DeleteErrs = map[string]error{"persistentvolumeclaims": apierrors.NewConflict(k8s.PVCGVR.GroupResource(), testClaim, fmt.Errorf("rv changed"))}
	(newTestOrchestrator("", func(o *GKEOrchestrator) {
		o.client.KubeClient = mock
	})).reclaimStorageGateways("default", "job-a", nil)
	assertDeleted(t, mock, nil, nil)
}

func TestDeleteStorageGateway_Preconditions(t *testing.T) {
	pvc := gatewayPVC(testClaim, testPV, time.Hour)
	pvc.SetUID("pvc-uid")
	pvc.SetResourceVersion("42")
	boundPV := func(claimUID string) unstructured.Unstructured {
		pv := *managedStorageObject("PersistentVolume", testPV)
		pv.SetUID("pv-uid")
		pv.Object["spec"] = map[string]interface{}{"claimRef": map[string]interface{}{"uid": claimUID}}
		return pv
	}

	t.Run("PVC delete pins uid and resourceVersion, PV delete pins uid", func(t *testing.T) {
		mock := &k8stest.MockKubeClient{Objects: map[string][]unstructured.Unstructured{"persistentvolumes": {boundPV("pvc-uid")}}}
		(newTestOrchestrator("", func(o *GKEOrchestrator) {
			o.client.KubeClient = mock
		})).deleteStorageGateway("default", pvc.DeepCopy())
		assertDeleted(t, mock, []string{testClaim}, []string{testPV})
		if pre := mock.DeletePre[testClaim]; pre == nil || *pre.UID != "pvc-uid" || *pre.ResourceVersion != "42" {
			t.Errorf("PVC preconditions = %+v, want uid pvc-uid and resourceVersion 42", pre)
		}
		if pre := mock.DeletePre[testPV]; pre == nil || *pre.UID != "pv-uid" || pre.ResourceVersion != nil {
			t.Errorf("PV preconditions = %+v, want uid pv-uid only", pre)
		}
	})

	t.Run("PV bound to a newer claim is kept", func(t *testing.T) {
		mock := &k8stest.MockKubeClient{Objects: map[string][]unstructured.Unstructured{"persistentvolumes": {boundPV("newer-uid")}}}
		(newTestOrchestrator("", func(o *GKEOrchestrator) {
			o.client.KubeClient = mock
		})).deleteStorageGateway("default", pvc.DeepCopy())
		assertDeleted(t, mock, []string{testClaim}, nil)
	})
}

func stampedPVC(age time.Duration, claimedAgo time.Duration, claimedBy string) unstructured.Unstructured {
	pvc := gatewayPVC(testClaim, testPV, age)
	pvc.SetAnnotations(map[string]string{
		k8s.LastClaimedAtAnnotation: time.Now().Add(-claimedAgo).UTC().Format(time.RFC3339Nano),
		k8s.LastClaimedByAnnotation: claimedBy,
	})
	return pvc
}

func TestWithinGracePeriod(t *testing.T) {
	tests := []struct {
		name      string
		pvc       unstructured.Unstructured
		cancelled string
		ownClaims []string
		want      bool
	}{
		{name: "old gateway reused seconds ago by another job", pvc: stampedPVC(time.Hour, time.Second, "job-b"), cancelled: "job-a", want: true},
		{name: "old gateway last claimed long ago", pvc: stampedPVC(time.Hour, time.Hour, "job-b"), cancelled: "job-a"},
		{name: "cancelled job's own fresh claim is exempt", pvc: stampedPVC(time.Second, time.Second, "job-a"), cancelled: "job-a"},
		{name: "own claim overwritten by another job is protected", pvc: stampedPVC(time.Hour, time.Second, "job-b"), cancelled: "job-a", ownClaims: []string{testClaim}, want: true},
		{name: "unstamped fresh gateway of another job", pvc: gatewayPVC(testClaim, testPV, time.Second), cancelled: "job-a", want: true},
		{name: "unstamped fresh own gateway is exempt", pvc: gatewayPVC(testClaim, testPV, time.Second), cancelled: "job-a", ownClaims: []string{testClaim}},
		{name: "unparsable stamp falls back to creation time", pvc: func() unstructured.Unstructured {
			p := gatewayPVC(testClaim, testPV, time.Hour)
			p.SetAnnotations(map[string]string{k8s.LastClaimedAtAnnotation: "yesterday", k8s.LastClaimedByAnnotation: "job-b"})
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

func TestToolkitGatewayClaimPrefixMatchesGenerator(t *testing.T) {
	cases := []string{
		gcsFuseGatewayPVCName("bucket", "training", "abc123"),
		filestoreGatewayPrefix + "-my-fs-share",
		k8s.NFSGatewayPVCName("10.0.0.1", "export"),
		k8s.NFSGatewayPVCName("nfs-server.example.internal", strings.Repeat("segment/", 30)+"leaf"),
	}
	for _, claim := range cases {
		if !isToolkitGatewayClaimName(claim) {
			t.Errorf("generated claim %q does not match isToolkitGatewayClaimName()", claim)
		}
	}
}

func TestIsFinished(t *testing.T) {
	tests := map[string]struct {
		obj  unstructured.Unstructured
		want bool
	}{
		"running pod":        {podWithClaims("p", "Running", ""), false},
		"pending pod":        {podWithClaims("p", "Pending", ""), false},
		"pod without phase":  {podWithClaims("p", "", ""), false},
		"succeeded pod":      {podWithClaims("p", "Succeeded", ""), true},
		"failed pod":         {podWithClaims("p", "Failed", ""), true},
		"suspended jobset":   {*jobSetWithClaims("a", true), false},
		"running jobset":     {*jobSetWithClaims("a", false), false},
		"completed jobset":   {*completedJobSet("a"), true},
		"complete batch job": {withCondition(workloadWithClaims("Job", "j", nil, nil), "Complete"), true},
		"failed batch job":   {withCondition(workloadWithClaims("Job", "j", nil, nil), "Failed"), true},
		"deployment":         {withCondition(workloadWithClaims("Deployment", "d", nil, nil), "Available"), false},
	}
	for name, tc := range tests {
		if got := isFinished(&tc.obj); got != tc.want {
			t.Errorf("isFinished(%s) = %v, want %v", name, got, tc.want)
		}
	}
}

func TestCreatedByJobSet(t *testing.T) {
	pod := podWithClaims("p", "Running", "job-a")
	job := workloadWithClaims("Job", "job-a-main-0", map[string]interface{}{"jobset.sigs.k8s.io/jobset-name": "job-a"}, nil)
	tests := []struct {
		name string
		obj  unstructured.Unstructured
		gvr  schema.GroupVersionResource
		js   string
		want bool
	}{
		{"pod of the jobset", pod, k8s.PodGVR, "job-a", true},
		{"pod of another jobset", pod, k8s.PodGVR, "job-b", false},
		{"job of the jobset", job, k8s.JobGVR, "job-a", true},
		{"the jobset itself", *jobSetWithClaims("job-a", false), k8s.JobSetGVR, "job-a", true},
		{"another jobset", *jobSetWithClaims("job-b", false), k8s.JobSetGVR, "job-a", false},
		{"empty jobset name never matches", pod, k8s.PodGVR, "", false},
	}
	for _, tc := range tests {
		if got := createdByWorkload(&tc.obj, tc.gvr, tc.js, false); got != tc.want {
			t.Errorf("%s: createdByWorkload() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func makeTestOwnedBatchJob(name, uid string) unstructured.Unstructured {
	obj := workloadWithClaims("Job", name, map[string]interface{}{k8s.WorkloadLabel: name}, nil)
	obj.Object["metadata"].(map[string]interface{})["uid"] = "job-" + uid
	return obj
}

func makeTestOwnedService(name, uid string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata": map[string]interface{}{
			"name":      name,
			"namespace": "default",
			"uid":       "svc-" + uid,
			"labels":    map[string]interface{}{k8s.WorkloadLabel: name},
		},
	}}
}

func makeTestUnownedObject(kind, name string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]interface{}{
		"kind": kind,
		"metadata": map[string]interface{}{
			"name":      name,
			"namespace": "default",
			"labels":    map[string]interface{}{"app": "other-team"},
		},
	}}
}

func TestCancelJob_FallbackBatchJobAndOwnershipGuards(t *testing.T) {
	noMatchErr := errors.New(`the server could not find the requested resource (delete jobsets.jobset.x-k8s.io)`)
	notFoundErr := apierrors.NewNotFound(k8s.JobSetGVR.GroupResource(), "tier3-job")

	t.Run("NoMatch deletes owned batch/v1 Job and headless Service", func(t *testing.T) {
		mock := &k8stest.MockKubeClient{
			Namespace:       "default",
			DeleteJobSetErr: noMatchErr,
			ListErrs:        map[string]error{"jobsets": noMatchErr},
			Objects: map[string][]unstructured.Unstructured{
				"jobs":     {makeTestOwnedBatchJob("tier3-job", "1")},
				"services": {makeTestOwnedService("tier3-job", "1")},
			},
		}
		if err := cancelTestOrchestrator(mock).CancelJob("tier3-job", cancelOpts); err != nil {
			t.Fatalf("CancelJob(NoMatch fallback) err = %v, want nil", err)
		}
		if !reflect.DeepEqual(mock.Deleted["jobs"], []string{"tier3-job"}) || !reflect.DeepEqual(mock.Deleted["services"], []string{"tier3-job"}) {
			t.Errorf("Deleted = %v, want jobs=[tier3-job] and services=[tier3-job]", mock.Deleted)
		}
	})

	t.Run("NotFound deletes owned batch/v1 Job and skips unowned same-named Service", func(t *testing.T) {
		mock := &k8stest.MockKubeClient{
			Namespace:       "default",
			DeleteJobSetErr: notFoundErr,
			Objects: map[string][]unstructured.Unstructured{
				"jobs":     {makeTestOwnedBatchJob("tier3-job", "2")},
				"services": {makeTestUnownedObject("Service", "tier3-job")},
			},
		}
		if err := cancelTestOrchestrator(mock).CancelJob("tier3-job", cancelOpts); err != nil {
			t.Fatalf("CancelJob(NotFound fallback) err = %v, want nil", err)
		}
		if !reflect.DeepEqual(mock.Deleted["jobs"], []string{"tier3-job"}) || len(mock.Deleted["services"]) != 0 {
			t.Errorf("Deleted = %v, want jobs=[tier3-job] and no services deleted", mock.Deleted)
		}
	})

	t.Run("NotFound refuses to delete unowned same-named batch/v1 Job", func(t *testing.T) {
		mock := &k8stest.MockKubeClient{
			Namespace:       "default",
			DeleteJobSetErr: notFoundErr,
			Objects: map[string][]unstructured.Unstructured{
				"jobs":     {makeTestUnownedObject("Job", "tier3-job")},
				"services": {makeTestOwnedService("tier3-job", "3")},
			},
		}
		err := cancelTestOrchestrator(mock).CancelJob("tier3-job", cancelOpts)
		if err == nil || !strings.Contains(err.Error(), "missing required label "+k8s.WorkloadLabel+"=tier3-job") {
			t.Fatalf("CancelJob(unowned Job) err = %v, want ownership refusal", err)
		}
		if len(mock.Deleted) != 0 {
			t.Errorf("Deleted = %v, want none", mock.Deleted)
		}
	})

	t.Run("TTL-expired batch/v1 Job still deletes owned headless Service while sparing unowned", func(t *testing.T) {
		mock := &k8stest.MockKubeClient{
			Namespace:       "default",
			DeleteJobSetErr: notFoundErr,
			Objects: map[string][]unstructured.Unstructured{
				"services": {makeTestOwnedService("tier3-job", "4")},
			},
		}
		if err := cancelTestOrchestrator(mock).CancelJob("tier3-job", cancelOpts); err != nil {
			t.Fatalf("CancelJob(TTL-expired Tier-3) err = %v, want nil", err)
		}
		if !reflect.DeepEqual(mock.Deleted["services"], []string{"tier3-job"}) {
			t.Errorf("Deleted services = %v, want [tier3-job]", mock.Deleted["services"])
		}
	})
}

func TestCancelJob_FallbackPropagatesForbiddenAndTimeout(t *testing.T) {
	forbiddenErr := apierrors.NewForbidden(k8s.JobSetGVR.GroupResource(), "tier3-job", errors.New("denied"))
	timeoutErr := errors.New("context deadline exceeded")
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"403 Forbidden propagates without fallback", forbiddenErr},
		{"timeout propagates without fallback", timeoutErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := &k8stest.MockKubeClient{
				Namespace:       "default",
				DeleteJobSetErr: tc.err,
				Objects: map[string][]unstructured.Unstructured{
					"jobs":     {makeTestOwnedBatchJob("tier3-job", "4")},
					"services": {makeTestOwnedService("tier3-job", "4")},
				},
			}
			err := cancelTestOrchestrator(mock).CancelJob("tier3-job", cancelOpts)
			if err == nil || !errors.Is(err, tc.err) {
				t.Fatalf("CancelJob() err = %v, want wrapped %v", err, tc.err)
			}
			if len(mock.Deleted) != 0 {
				t.Errorf("Deleted = %v, want empty (must not fall back on %s)", mock.Deleted, tc.name)
			}
		})
	}

	t.Run("403 reading fallback Job propagates without deleting", func(t *testing.T) {
		mock := &k8stest.MockKubeClient{
			Namespace:       "default",
			DeleteJobSetErr: apierrors.NewNotFound(k8s.JobSetGVR.GroupResource(), "tier3-job"),
			GetErr:          forbiddenErr,
		}
		err := cancelTestOrchestrator(mock).CancelJob("tier3-job", cancelOpts)
		if err == nil || !errors.Is(err, forbiddenErr) {
			t.Fatalf("CancelJob(fallback GetResource 403) err = %v, want wrapped 403", err)
		}
		if len(mock.Deleted) != 0 {
			t.Errorf("Deleted = %v, want none", mock.Deleted)
		}
	})
}

func TestCancelJob_NoMatchNotFoundMappingDisableJobSetAndServiceDeleteError(t *testing.T) {
	noMatchErr := &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "jobset.x-k8s.io", Kind: "JobSet"}}

	t.Run("nomatch_missing_job_returns_batch_job_notfound_not_nomatch", func(t *testing.T) {
		mock := &k8stest.MockKubeClient{
			Namespace:       "default",
			DeleteJobSetErr: noMatchErr,
		}
		err := cancelTestOrchestrator(mock).CancelJob("gone-job", cancelOpts)
		if err == nil || !apierrors.IsNotFound(err) {
			t.Fatalf("CancelJob(NoMatch + missing job) err = %v, want batch/v1 Job NotFound error", err)
		}
	})

	t.Run("disable_jobset_env_skips_jobset_delete_and_avoids_403", func(t *testing.T) {
		forbiddenErr := apierrors.NewForbidden(k8s.JobSetGVR.GroupResource(), "t3-job", errors.New("denied"))
		mock := &k8stest.MockKubeClient{
			Namespace:       "default",
			DeleteJobSetErr: forbiddenErr,
			Objects: map[string][]unstructured.Unstructured{
				"jobs":     {makeTestOwnedBatchJob("t3-job", "1")},
				"services": {makeTestOwnedService("t3-job", "1")},
			},
		}
		orc := cancelTestOrchestrator(mock)
		orc.client.Connectivity = &k8s.ConnectivityChecker{
			Getenv: func(k string) string {
				if k == k8s.DisableJobSetEnvVar {
					return "1"
				}
				return ""
			},
		}
		if err := orc.CancelJob("t3-job", cancelOpts); err != nil {
			t.Fatalf("CancelJob(GCLUSTER_DISABLE_JOBSET=1) err = %v, want nil", err)
		}
		if !reflect.DeepEqual(mock.Deleted["jobs"], []string{"t3-job"}) || !reflect.DeepEqual(mock.Deleted["services"], []string{"t3-job"}) {
			t.Errorf("Deleted = %v, want jobs+services=[t3-job]", mock.Deleted)
		}
	})

	t.Run("service_delete_error_propagates_instead_of_being_swallowed", func(t *testing.T) {
		svcDelErr := apierrors.NewForbidden(k8s.ServiceGVR.GroupResource(), "t3-job", errors.New("svc delete denied"))
		mock := &k8stest.MockKubeClient{
			Namespace:       "default",
			DeleteJobSetErr: apierrors.NewNotFound(k8s.JobSetGVR.GroupResource(), "t3-job"),
			DeleteErrs:      map[string]error{"services": svcDelErr},
			Objects: map[string][]unstructured.Unstructured{
				"jobs":     {makeTestOwnedBatchJob("t3-job", "1")},
				"services": {makeTestOwnedService("t3-job", "1")},
			},
		}
		err := cancelTestOrchestrator(mock).CancelJob("t3-job", cancelOpts)
		if err == nil || !errors.Is(err, svcDelErr) {
			t.Fatalf("CancelJob(Service delete 403) err = %v, want wrapped %v", err, svcDelErr)
		}
	})
}

func TestCancelJob_DisableJobSetPreservesQueuedJobSetPVCsAnd403Fallback(t *testing.T) {
	t.Run("disable_jobset_still_scans_jobsets_before_reclaiming_pvcs", func(t *testing.T) {
		mock := gatewayMock(map[string][]unstructured.Unstructured{
			"jobs":     {makeTestOwnedBatchJob("t3-job", "1")},
			"services": {makeTestOwnedService("t3-job", "1")},
			"jobsets": {{Object: map[string]interface{}{
				"metadata": map[string]interface{}{"name": "queued-js", "namespace": "default"},
				"spec": map[string]interface{}{
					"replicatedJobs": []interface{}{
						map[string]interface{}{
							"template": map[string]interface{}{
								"spec": map[string]interface{}{
									"template": map[string]interface{}{
										"spec": map[string]interface{}{
											"volumes": []interface{}{
												map[string]interface{}{"persistentVolumeClaim": map[string]interface{}{"claimName": testClaim}},
											},
										},
									},
								},
							},
						},
					},
				},
			}}},
		})
		orc := cancelTestOrchestrator(mock)
		orc.client.Connectivity = &k8s.ConnectivityChecker{
			Getenv: func(k string) string {
				if k == k8s.DisableJobSetEnvVar {
					return "1"
				}
				return ""
			},
		}
		if err := orc.CancelJob("t3-job", cancelOpts); err != nil {
			t.Fatalf("CancelJob() err = %v", err)
		}
		if len(mock.Deleted["persistentvolumeclaims"]) != 0 {
			t.Errorf("PVC used by queued JobSet must not be reclaimed under %s=1, deleted=%v", k8s.DisableJobSetEnvVar, mock.Deleted)
		}
	})

	t.Run("forbidden_jobset_confirmed_absent_falls_back_to_batch_job_with_cached_probe", func(t *testing.T) {
		forbErr := apierrors.NewForbidden(k8s.JobSetGVR.GroupResource(), "t3-job", errors.New("forbidden"))
		mock := gatewayMock(map[string][]unstructured.Unstructured{
			"jobs":     {makeTestOwnedBatchJob("t3-job", "1")},
			"services": {makeTestOwnedService("t3-job", "1")},
		})
		mock.DeleteJobSetErr = forbErr
		mock.ListErrs = map[string]error{"jobsets": forbErr}
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud container clusters get-credentials": {{ExitCode: 0}},
			"kubectl get --raw=/readyz":                 {{ExitCode: 0, Stdout: "ok"}},
			"kubectl get --raw /apis/jobset.x-k8s.io":   {{ExitCode: 1, Stderr: "Error from server (NotFound): the server could not find the requested resource"}},
		})
		orc := newTestGKEOrchestrator(mockExec)
		orc.client.KubeClient = mock
		orc.client.DynClient = nopDynamicClient{}
		orc.client.Namespace = "default"
		orc.client.KubeContext = "gke_p_us-central1_c"
		if err := orc.CancelJob("t3-job", cancelOpts); err != nil {
			t.Fatalf("CancelJob(403 JobSet confirmed absent) err = %v", err)
		}
		if !reflect.DeepEqual(mock.Deleted["jobs"], []string{"t3-job"}) {
			t.Errorf("expected fallback batch Job delete, deleted=%v", mock.Deleted)
		}
		if !reflect.DeepEqual(mock.Deleted["persistentvolumeclaims"], []string{testClaim}) {
			t.Errorf("expected unused gateway PVC %q to be reclaimed via cached 403 skip, deleted=%v", testClaim, mock.Deleted)
		}
		probes := 0
		for _, c := range mockExec.Calls {
			if strings.Contains(c, "/apis/jobset.x-k8s.io") {
				probes++
			}
		}
		if probes != 1 {
			t.Errorf("expected 1 cached /apis/jobset.x-k8s.io probe across cancel + PVC scan, got %d (%v)", probes, mockExec.Calls)
		}
	})
}

func TestCancelJob_DisableJobSetProtectsLiveJobSetPVC(t *testing.T) {
	t.Run("cancelling_live_jobset_name_preserves_its_pvc_and_grace_period", func(t *testing.T) {
		pvc := gatewayPVC(testClaim, testPV, 10*time.Second)
		pvc.SetAnnotations(map[string]string{
			k8s.LastClaimedByAnnotation: "train-1",
			k8s.LastClaimedAtAnnotation: time.Now().Format(time.RFC3339Nano),
		})
		mock := &k8stest.MockKubeClient{
			Namespace: "default",
			Objects: map[string][]unstructured.Unstructured{
				"persistentvolumeclaims": {pvc},
				"persistentvolumes":      {*managedStorageObject("PersistentVolume", testPV)},
				"jobsets":                {*jobSetWithClaims("train-1", false, testClaim)},
			},
		}
		orc := cancelTestOrchestrator(mock)
		orc.client.Connectivity = &k8s.ConnectivityChecker{
			Getenv: func(k string) string {
				if k == k8s.DisableJobSetEnvVar {
					return "1"
				}
				return ""
			},
		}
		if err := orc.CancelJob("train-1", cancelOpts); err == nil || !apierrors.IsNotFound(err) || !strings.Contains(err.Error(), k8s.DisableJobSetEnvVar) {
			t.Fatalf("CancelJob(live JobSet under DISABLE_JOBSET) err = %v, want NotFound noting %s", err, k8s.DisableJobSetEnvVar)
		}
		if len(mock.Deleted["persistentvolumeclaims"]) != 0 || len(mock.Deleted["persistentvolumes"]) != 0 {
			t.Fatalf("live JobSet PVC/PV must never be reclaimed under %s=1, deleted=%v", k8s.DisableJobSetEnvVar, mock.Deleted)
		}
	})
}

func TestCancelJob_BatchJobDeletePreservesSameNamedLiveJobSetPVC(t *testing.T) {
	t.Run("deleting_same_named_batch_job_preserves_expired_pvc_used_by_live_jobset", func(t *testing.T) {
		pvc := gatewayPVC(testClaim, testPV, 2*time.Hour)
		pvc.SetAnnotations(map[string]string{
			k8s.LastClaimedByAnnotation: "shared",
			k8s.LastClaimedAtAnnotation: time.Now().Add(-2 * time.Hour).Format(time.RFC3339Nano),
		})
		mock := &k8stest.MockKubeClient{
			Namespace: "default",
			Objects: map[string][]unstructured.Unstructured{
				"persistentvolumeclaims": {pvc},
				"persistentvolumes":      {*managedStorageObject("PersistentVolume", testPV)},
				"jobs":                   {makeTestOwnedBatchJob("shared", "1")},
				"services":               {makeTestOwnedService("shared", "1")},
				"jobsets":                {*jobSetWithClaims("shared", false, testClaim)},
			},
		}
		orc := cancelTestOrchestrator(mock)
		orc.client.Connectivity = &k8s.ConnectivityChecker{
			Getenv: func(k string) string {
				if k == k8s.DisableJobSetEnvVar {
					return "1"
				}
				return ""
			},
		}
		if err := orc.CancelJob("shared", cancelOpts); err != nil {
			t.Fatalf("CancelJob(shared batch Job) err = %v, want nil", err)
		}
		if !reflect.DeepEqual(mock.Deleted["jobs"], []string{"shared"}) {
			t.Errorf("expected standalone batch/v1 Job deletion, deleted=%v", mock.Deleted)
		}
		if len(mock.Deleted["persistentvolumeclaims"]) != 0 || len(mock.Deleted["persistentvolumes"]) != 0 {
			t.Fatalf("live same-named JobSet PVC/PV must not be reclaimed when cancelling batch Job, deleted=%v", mock.Deleted)
		}
	})

	t.Run("batch_job_cancel_does_not_exempt_same_named_jobset_or_jobset_pod", func(t *testing.T) {
		js := *jobSetWithClaims("shared-name", false, testClaim)
		jsPod := unstructured.Unstructured{Object: map[string]interface{}{
			"metadata": map[string]interface{}{
				"name":      "shared-name-main-job-0-0",
				"namespace": "default",
				"labels": map[string]interface{}{
					"jobset.sigs.k8s.io/jobset-name": "shared-name",
					"batch.kubernetes.io/job-name":   "shared-name",
				},
			},
		}}
		standalonePod := unstructured.Unstructured{Object: map[string]interface{}{
			"metadata": map[string]interface{}{
				"name":      "shared-name-0",
				"namespace": "default",
				"labels":    map[string]interface{}{"batch.kubernetes.io/job-name": "shared-name"},
			},
		}}
		if createdByWorkload(&js, k8s.JobSetGVR, "shared-name", true) {
			t.Errorf("batchJobOnly must not exempt JobSet object")
		}
		if createdByWorkload(&jsPod, k8s.PodGVR, "shared-name", true) {
			t.Errorf("batchJobOnly must not exempt JobSet-owned pod")
		}
		if !createdByWorkload(&standalonePod, k8s.PodGVR, "shared-name", true) {
			t.Errorf("batchJobOnly should exempt standalone batch/v1 Job pod")
		}
	})
}

func TestCancelJob_SkipsJobSetOwnerRefService(t *testing.T) {
	notFoundErr := apierrors.NewNotFound(k8s.JobSetGVR.GroupResource(), "tier3-job")
	jsOwnedSvc := makeTestOwnedService("tier3-job", "js-ref")
	jsOwnedSvc.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "jobset.x-k8s.io/v1alpha2", Kind: "JobSet", Name: "tier3-job", UID: "js-uid"}})
	mock := &k8stest.MockKubeClient{
		Namespace:       "default",
		DeleteJobSetErr: notFoundErr,
		Objects: map[string][]unstructured.Unstructured{
			"jobs":     {makeTestOwnedBatchJob("tier3-job", "1")},
			"services": {jsOwnedSvc},
		},
	}
	if err := cancelTestOrchestrator(mock).CancelJob("tier3-job", cancelOpts); err != nil {
		t.Fatalf("CancelJob(JobSet-ownerRef Service) err = %v, want nil", err)
	}
	if !reflect.DeepEqual(mock.Deleted["jobs"], []string{"tier3-job"}) {
		t.Errorf("expected batch Job deleted, deleted=%v", mock.Deleted)
	}
	if len(mock.Deleted["services"]) != 0 {
		t.Errorf("JobSet-owned Service (via ownerReferences) must not be deleted, deleted=%v", mock.Deleted)
	}
}

type pollingSliceKubeClient struct {
	k8stest.MockKubeClient
	t          *testing.T
	listSlices func(gvr schema.GroupVersionResource, labelSelector string) ([]unstructured.Unstructured, error)
}

func (p *pollingSliceKubeClient) ListResources(gvr schema.GroupVersionResource, namespace, labelSelector, fieldSelector string) ([]unstructured.Unstructured, error) {
	if gvr == k8s.TPUSliceGVR || gvr == k8s.TPUSliceV1Beta1GVR {
		if p.t != nil && namespace != "" {
			p.t.Errorf("cluster-scoped Slice ListResources called with non-empty namespace %q", namespace)
		}
		return p.listSlices(gvr, labelSelector)
	}
	return p.MockKubeClient.ListResources(gvr, namespace, labelSelector, fieldSelector)
}

func makeOwnedSliceUnstructured(name, ns, owner string) unstructured.Unstructured {
	labels := map[string]interface{}{k8s.TPUSliceOwnerNameLabel: owner}
	if ns != "" {
		labels[k8s.TPUSliceOwnerNamespaceLabel] = ns
	}
	return unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{
			"name":   name,
			"labels": labels,
		},
		"spec": map[string]interface{}{"type": "tpu7x", "topology": "2x2x2"},
	}}
}

func TestCancelJob_TPUSliceTeardownWait(t *testing.T) {
	t.Run("end_to_end_cancel_waits_for_owned_slices_and_isolates_namespaces", func(t *testing.T) {
		polls := 0
		var sleeps []time.Duration
		otherNsSlice := makeOwnedSliceUnstructured("other-ns-dyn-job-0", "other-ns", "dyn-job")
		dynJS := unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "jobset.x-k8s.io/v1alpha2",
			"kind":       "JobSet",
			"metadata": map[string]interface{}{
				"name":      "dyn-job",
				"namespace": "ml",
				"labels":    map[string]interface{}{k8s.TPUSlicePrefixLabel: "dyn-job"},
			},
		}}
		client := &pollingSliceKubeClient{
			MockKubeClient: k8stest.MockKubeClient{
				Namespace: "ml",
				Objects:   map[string][]unstructured.Unstructured{"jobsets": {dynJS}},
			},
			t: t,
			listSlices: func(_ schema.GroupVersionResource, labelSelector string) ([]unstructured.Unstructured, error) {
				if labelSelector != "" {
					t.Errorf("labelSelector = %q, want empty", labelSelector)
				}
				polls++
				if polls == 1 {
					return []unstructured.Unstructured{
						makeOwnedSliceUnstructured("dyn-job-main-job-0", "ml", "dyn-job-main-job-0"),
						makeOwnedSliceUnstructured("dyn-job-main-job-1", "ml", "dyn-job-main-job-1"),
						otherNsSlice,
					}, nil
				}
				if polls == 2 {
					return []unstructured.Unstructured{
						makeOwnedSliceUnstructured("dyn-job-main-job-1", "ml", "dyn-job-main-job-1"),
						otherNsSlice,
					}, nil
				}
				return []unstructured.Unstructured{otherNsSlice}, nil
			},
		}
		readLogs, restore := logging.CaptureForTesting(t)
		defer restore()

		mockExec := k8stest.NewMockExecutor(nil)
		orc := newTestGKEOrchestrator(mockExec)
		setTestMode(orc, orchestrator.TypeK8s)
		orc.client.KubeContext = k8stest.TestContext
		orc.client.KubeCluster = k8stest.TestContext
		orc.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://10.0.0.1:6443", nil, nil, k8stest.TestContext))
		orc.client.KubeClient = client
		orc.client.SliceTeardownTimeout = 120 * time.Second
		orc.client.SliceTeardownInterval = 5 * time.Second
		orc.client.SleepFunc = func(d time.Duration) { sleeps = append(sleeps, d) }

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

	t.Run("static_reuse_zero_owned_slices_returns_immediately", func(t *testing.T) {
		sleeps := 0
		client := &pollingSliceKubeClient{
			MockKubeClient: k8stest.MockKubeClient{Namespace: "ml"},
			t:              t,
			listSlices:     func(schema.GroupVersionResource, string) ([]unstructured.Unstructured, error) { return nil, nil },
		}
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		setTestMode(orc, orchestrator.TypeK8s)
		orc.client.KubeClient = client
		orc.client.SleepFunc = func(time.Duration) { sleeps++ }

		orc.waitForOwnedSlicesTeardown("ml", "static-job")
		if sleeps != 0 {
			t.Errorf("sleeps = %d, want 0 when no owned slices exist", sleeps)
		}
	})
}

func TestCancelJob_SkipsSlicePollForNonDynamicJobSets(t *testing.T) {
	makeJS := func(name string, labels map[string]interface{}, finalizers []interface{}, podSpec map[string]interface{}, podLabels map[string]interface{}) unstructured.Unstructured {
		meta := map[string]interface{}{"name": name, "namespace": "ml"}
		if labels != nil {
			meta["labels"] = labels
		}
		if finalizers != nil {
			meta["finalizers"] = finalizers
		}
		tmpl := map[string]interface{}{"spec": podSpec}
		if podLabels != nil {
			tmpl["metadata"] = map[string]interface{}{"labels": podLabels}
		}
		return unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "jobset.x-k8s.io/v1alpha2",
			"kind":       "JobSet",
			"metadata":   meta,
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
				map[string]interface{}{"nodeSelector": map[string]interface{}{k8s.TPUSliceNameLabel: "ready-slice"}},
				map[string]interface{}{k8s.TPUSliceTypeLabel: "tpu7x"}),
			wantPolls: 0,
		},
		{
			name: "static_reuse_with_slice_scheduler_skips_slice_poll",
			js: makeJS("static-sched-job", map[string]interface{}{"gcluster.google.com/workload": "static-sched-job"}, nil,
				map[string]interface{}{
					"schedulerName": k8s.TPUSliceSchedulerName,
					"nodeSelector":  map[string]interface{}{k8s.TPUSliceNameLabel: "ready-slice"},
				},
				map[string]interface{}{k8s.TPUSliceTypeLabel: "tpu7x"}),
			wantPolls: 0,
		},
		{
			name:      "dynamic_slice_prefix_jobset_polls",
			js:        makeJS("dyn-prefix", map[string]interface{}{k8s.TPUSlicePrefixLabel: "dyn-prefix"}, nil, map[string]interface{}{}, nil),
			wantPolls: 1,
		},
		{
			name:      "finalizer_claimed_jobset_polls",
			js:        makeJS("dyn-fin", nil, []interface{}{k8s.TPUSliceSchedulerFinalizer}, map[string]interface{}{}, nil),
			wantPolls: 1,
		},
		{
			name: "legacy_dynamic_jobset_without_static_selector_polls",
			js: makeJS("dyn-legacy", nil, nil,
				map[string]interface{}{"schedulerName": k8s.TPUSliceSchedulerName},
				map[string]interface{}{k8s.TPUSliceTypeLabel: "tpu7x"}),
			wantPolls: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			polls := 0
			client := &pollingSliceKubeClient{
				MockKubeClient: k8stest.MockKubeClient{
					Namespace: "ml",
					Objects:   map[string][]unstructured.Unstructured{"jobsets": {tc.js}},
				},
				t: t,
				listSlices: func(schema.GroupVersionResource, string) ([]unstructured.Unstructured, error) {
					polls++
					if tc.wantPolls == 0 {
						return nil, apierrors.NewForbidden(k8s.TPUSliceGVR.GroupResource(), "", errors.New("denied"))
					}
					return nil, nil
				},
			}
			readLogs, restore := logging.CaptureForTesting(t)
			defer restore()

			orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
			setTestMode(orc, orchestrator.TypeK8s)
			orc.client.KubeContext = k8stest.TestContext
			orc.client.KubeCluster = k8stest.TestContext
			orc.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://10.0.0.1:6443", nil, nil, k8stest.TestContext))
			orc.client.KubeClient = client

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

func TestWaitForOwnedSlicesTeardown_ErrorsAndTimeout(t *testing.T) {
	t.Run("transient_error_on_zero_slice_job_does_not_log_false_release", func(t *testing.T) {
		polls, sleeps := 0, 0
		client := &pollingSliceKubeClient{
			MockKubeClient: k8stest.MockKubeClient{Namespace: "ml"},
			t:              t,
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

		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		setTestMode(orc, orchestrator.TypeK8s)
		orc.client.KubeClient = client
		orc.client.SliceTeardownTimeout = 30 * time.Second
		orc.client.SliceTeardownInterval = 5 * time.Second
		orc.client.SleepFunc = func(time.Duration) { sleeps++ }

		orc.waitForOwnedSlicesTeardown("ml", "flaky-job")
		infoLogs, errLogs := readLogs()
		restore()

		if polls != 2 || sleeps != 1 {
			t.Fatalf("polls=%d sleeps=%d, want 2 polls and 1 sleep", polls, sleeps)
		}
		if !strings.Contains(infoLogs+errLogs, "Transient error polling TPU Slice teardown") {
			t.Errorf("missing transient warning:\n%s\n%s", infoLogs, errLogs)
		}
		if strings.Contains(infoLogs+errLogs, "released successfully") {
			t.Errorf("must not log 'released successfully' when 0 slices were ever observed:\n%s\n%s", infoLogs, errLogs)
		}
	})

	t.Run("persistent_transient_error_times_out_cleanly", func(t *testing.T) {
		var totalSlept time.Duration
		client := &pollingSliceKubeClient{
			MockKubeClient: k8stest.MockKubeClient{Namespace: "ml"},
			t:              t,
			listSlices: func(schema.GroupVersionResource, string) ([]unstructured.Unstructured, error) {
				return nil, errors.New("503 down")
			},
		}
		readLogs, restore := logging.CaptureForTesting(t)
		defer restore()

		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		setTestMode(orc, orchestrator.TypeK8s)
		orc.client.KubeClient = client
		orc.client.SliceTeardownTimeout = 15 * time.Second
		orc.client.SliceTeardownInterval = 5 * time.Second
		orc.client.SleepFunc = func(d time.Duration) { totalSlept += d }

		orc.waitForOwnedSlicesTeardown("ml", "down-job")
		infoLogs, errLogs := readLogs()
		restore()

		if totalSlept != 15*time.Second || !strings.Contains(infoLogs+errLogs, "Timed out after 15s polling TPU Slice teardown") {
			t.Errorf("slept=%v logs=%q/%q, want 15s timeout warning", totalSlept, infoLogs, errLogs)
		}
	})

	t.Run("times_out_after_120s_throttles_logs_and_omits_final_waiting_line", func(t *testing.T) {
		var totalSlept time.Duration
		client := &pollingSliceKubeClient{
			MockKubeClient: k8stest.MockKubeClient{Namespace: "ml"},
			t:              t,
			listSlices: func(schema.GroupVersionResource, string) ([]unstructured.Unstructured, error) {
				return []unstructured.Unstructured{makeOwnedSliceUnstructured("stuck-slice", "ml", "stuck-job")}, nil
			},
		}
		readLogs, restore := logging.CaptureForTesting(t)
		defer restore()

		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		setTestMode(orc, orchestrator.TypeK8s)
		orc.client.KubeClient = client
		orc.client.SliceTeardownTimeout = 120 * time.Second
		orc.client.SliceTeardownInterval = 5 * time.Second
		orc.client.SleepFunc = func(d time.Duration) { totalSlept += d }

		orc.waitForOwnedSlicesTeardown("ml", "stuck-job")
		infoLogs, errLogs := readLogs()
		restore()

		if totalSlept != 120*time.Second {
			t.Errorf("totalSlept = %v, want 120s", totalSlept)
		}
		waitLines := strings.Count(infoLogs, "Waiting for TPU slice controller to release optical links...")
		if waitLines != 4 {
			t.Errorf("expected exactly 4 throttled wait logs (0s, 30s, 60s, 90s; omitting 120s), got %d:\n%s", waitLines, infoLogs)
		}
		if !strings.Contains(infoLogs+errLogs, "Timed out after 2m0s waiting for TPU Slice(s) (stuck-slice)") {
			t.Errorf("expected timeout warning, got:\n%s\n%s", infoLogs, errLogs)
		}
	})
}

func TestWaitForOwnedSlicesTeardown_FatalAndSchemeOverride(t *testing.T) {
	t.Run("forbidden_warns_and_nomatch_or_notfound_is_silent", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			err      error
			wantWarn bool
		}{
			{name: "forbidden", err: apierrors.NewForbidden(k8s.TPUSliceGVR.GroupResource(), "", errors.New("denied")), wantWarn: true},
			{name: "nomatch", err: &meta.NoResourceMatchError{PartialResource: k8s.TPUSliceGVR}, wantWarn: false},
			{name: "notfound", err: apierrors.NewNotFound(k8s.TPUSliceGVR.GroupResource(), ""), wantWarn: false},
		} {
			sleeps := 0
			client := &pollingSliceKubeClient{
				MockKubeClient: k8stest.MockKubeClient{Namespace: "ml"},
				t:              t,
				listSlices:     func(schema.GroupVersionResource, string) ([]unstructured.Unstructured, error) { return nil, tc.err },
			}
			readLogs, restore := logging.CaptureForTesting(t)
			orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
			setTestMode(orc, orchestrator.TypeK8s)
			orc.client.KubeClient = client
			orc.client.SleepFunc = func(time.Duration) { sleeps++ }
			orc.waitForOwnedSlicesTeardown("ml", "err-job")
			infoLogs, errLogs := readLogs()
			restore()

			if sleeps != 0 {
				t.Errorf("%s: sleeps = %d, want 0", tc.name, sleeps)
			}
			if tc.wantWarn {
				if !strings.Contains(infoLogs+errLogs, "Insufficient RBAC permissions") {
					t.Errorf("%s: expected RBAC warning, got (%q / %q)", tc.name, infoLogs, errLogs)
				}
			} else if infoLogs != "" || errLogs != "" {
				t.Errorf("%s: expected silent return, got (%q / %q)", tc.name, infoLogs, errLogs)
			}
		}
	})

	t.Run("generic_scheme_override_skips_teardown_polling", func(t *testing.T) {
		t.Setenv(k8s.LabelSchemeEnvVar, "generic")
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		setTestMode(orc, orchestrator.TypeK8s)
		orc.client.KubeClient = &k8stest.MockKubeClient{Namespace: "ml"}
		if orc.canPollTPUSliceTeardown("any-job") {
			t.Errorf("canPollTPUSliceTeardown() = true under GCLUSTER_LABEL_SCHEME=generic, want false")
		}
	})
}

func TestCancelJob_GetForbiddenStillPollsOwnedSlices(t *testing.T) {
	polls := 0
	client := &pollingSliceKubeClient{
		MockKubeClient: k8stest.MockKubeClient{
			Namespace: "ml",
			GetErr:    apierrors.NewForbidden(schema.GroupResource{Group: "jobset.x-k8s.io", Resource: "jobsets"}, "dyn-job", errors.New("denied")),
		},
		t: t,
		listSlices: func(schema.GroupVersionResource, string) ([]unstructured.Unstructured, error) {
			polls++
			return nil, nil
		},
	}
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	setTestMode(orc, orchestrator.TypeK8s)
	orc.client.KubeContext = k8stest.TestContext
	orc.client.KubeCluster = k8stest.TestContext
	orc.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://10.0.0.1:6443", nil, nil, k8stest.TestContext))
	orc.client.KubeClient = client
	if err := orc.CancelJob("dyn-job", orchestrator.CancelOptions{ClusterName: k8stest.TestContext, GKENamespace: "ml"}); err != nil {
		t.Fatalf("CancelJob(get 403) err = %v", err)
	}
	if polls != 1 {
		t.Errorf("CancelJob(get 403) slice polls = %d, want 1", polls)
	}
}

func TestCancelJob_TypeGKE403NeverPollsTPUSlices(t *testing.T) {
	polls := 0
	client := &pollingSliceKubeClient{
		MockKubeClient: k8stest.MockKubeClient{
			Namespace: "default",
			GetErr:    apierrors.NewForbidden(schema.GroupResource{Group: "jobset.x-k8s.io", Resource: "jobsets"}, "gke-job", errors.New("denied")),
		},
		t: t,
		listSlices: func(schema.GroupVersionResource, string) ([]unstructured.Unstructured, error) {
			polls++
			return nil, nil
		},
	}
	orc := cancelTestOrchestrator(client)
	setTestMode(orc, orchestrator.TypeGKE)
	if err := orc.CancelJob("gke-job", cancelOpts); err != nil {
		t.Fatalf("CancelJob(TypeGKE 403) err = %v", err)
	}
	if polls != 0 {
		t.Errorf("CancelJob(TypeGKE 403) slice polls = %d, want 0", polls)
	}
}
