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
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"

	"cloud.google.com/go/filestore/apiv1/filestorepb"
	crm "google.golang.org/api/cloudresourcemanager/v1"
	iamapi "google.golang.org/api/iam/v1"
	"google.golang.org/api/option"
	gcs "google.golang.org/api/storage/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func TestAddVolumeOptions_MTC(t *testing.T) {

	t.Run("Standard job adds MTC cache volume to VolumesYAML and VolumeMountsYAML", func(t *testing.T) {
		opts := k8s.ManifestOptions{
			GKEMTCEnabled:          true,
			GKEMTCRamdiskDirectory: "/tmp/mtc",
			IsPathwaysJob:          false,
		}
		addVolumeOptions(&opts, nil)
		if !strings.Contains(opts.VolumesYAML, multitierCheckpointCSIDriver) {
			t.Errorf("expected VolumesYAML to contain MTC CSI driver for standard job, got %q", opts.VolumesYAML)
		}
		if !strings.Contains(opts.VolumeMountsYAML, "mountPath: /tmp/mtc") {
			t.Errorf("expected VolumeMountsYAML to contain /tmp/mtc for standard job, got %q", opts.VolumeMountsYAML)
		}
	})

	t.Run("Pathways job leaves MTC volumes to the Pathways template", func(t *testing.T) {
		opts := k8s.ManifestOptions{
			GKEMTCEnabled:          true,
			GKEMTCRamdiskDirectory: "/tmp/mtc",
			IsPathwaysJob:          true,
			Pathways: orchestrator.PathwaysJobDefinition{
				ColocatedPythonSidecarImage: "gcr.io/pathways/sidecar:latest",
			},
		}
		addVolumeOptions(&opts, nil)
		if opts.VolumesYAML != "" || opts.VolumeMountsYAML != "" {
			t.Errorf("expected no shared volumes for Pathways job, got VolumesYAML=%q VolumeMountsYAML=%q", opts.VolumesYAML, opts.VolumeMountsYAML)
		}
	})
}

func TestProcessMounts_Filestore_IP(t *testing.T) {
	sm := withCloud(&gkeCloudMounts{
		getFilestoreIP: func(ctx context.Context, projectID, location, nameOrIP string, isIP bool) (string, string, int64, error) {
			if isIP && nameOrIP == "10.0.0.2" {
				return "10.0.0.2", "10-0-0-2", 1024, nil
			}
			return "", "", 0, fmt.Errorf("unexpected query")
		},
	})
	job := orchestrator.JobDefinition{}

	// Test valid IP-based Filestore mount
	mounts := []string{
		"filestore://10.0.0.2/share;/data",
	}

	infos, manifests, err := sm.ProcessMounts(mounts, job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(infos) != 1 {
		t.Fatalf("expected 1 mount info, got %d", len(infos))
	}
	info := infos[0]
	if info.Type != "pvc" || info.Source != "gcluster-filestore-10-0-0-2-share" {
		t.Errorf("unexpected mount info: %+v", info)
	}

	if len(manifests) != 1 {
		t.Fatalf("expected 1 manifest, got %d", len(manifests))
	}
	verifyFilestoreManifest(t, manifests[0], "gcluster-filestore-10-0-0-2-share", "10.0.0.2", "/share", "1024Gi")
}

func TestProcessMounts_Filestore_Sanitize(t *testing.T) {
	sm := withCloud(&gkeCloudMounts{
		getFilestoreIP: func(ctx context.Context, projectID, location, nameOrIP string, isIP bool) (string, string, int64, error) {
			if isIP && nameOrIP == "10.0.0.2" {
				return "10.0.0.2", "10-0-0-2", 1024, nil
			}
			return "", "", 0, fmt.Errorf("unexpected query")
		},
	})
	job := orchestrator.JobDefinition{}

	// Test sanitization of PVC Name (lowercase, underscores and slashes to hyphens)
	mounts := []string{
		"filestore://10.0.0.2/MY_complex_SHARE/sub_folder/sub_subfolder;/data",
	}

	infos, manifests, err := sm.ProcessMounts(mounts, job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(infos) != 1 {
		t.Fatalf("expected 1 mount info, got %d", len(infos))
	}
	info := infos[0]
	expectedPVCName := "gcluster-filestore-10-0-0-2-my-complex-share-sub-folder-sub-subfolder"
	if info.Source != expectedPVCName {
		t.Errorf("expected source %s, got %s", expectedPVCName, info.Source)
	}
	verifyFilestoreManifest(t, manifests[0], expectedPVCName, "10.0.0.2", "/MY_complex_SHARE/sub_folder/sub_subfolder", "1024Gi")

	// Test double/leading slashes in share name
	mounts = []string{
		"filestore://10.0.0.2//my_share_name;/data",
	}
	infos, manifests, err = sm.ProcessMounts(mounts, job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(infos) != 1 {
		t.Fatalf("expected 1 mount info, got %d", len(infos))
	}
	if infos[0].Source != "gcluster-filestore-10-0-0-2-my-share-name" {
		t.Errorf("expected source gcluster-filestore-10-0-0-2-my-share-name, got %s", infos[0].Source)
	}
	verifyFilestoreManifest(t, manifests[0], "gcluster-filestore-10-0-0-2-my-share-name", "10.0.0.2", "/my_share_name", "1024Gi")

	// Test special characters in share name (collapse multiple hyphens, trim trailing hyphens)
	mounts = []string{
		"filestore://10.0.0.2/share@name.with-dots_and_stuff!;/data",
	}
	infos, manifests, err = sm.ProcessMounts(mounts, job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(infos) != 1 {
		t.Fatalf("expected 1 mount info, got %d", len(infos))
	}
	expectedPVCName = "gcluster-filestore-10-0-0-2-share-name-with-dots-and-stuff"
	if infos[0].Source != expectedPVCName {
		t.Errorf("expected source %s, got %s", expectedPVCName, infos[0].Source)
	}
	verifyFilestoreManifest(t, manifests[0], expectedPVCName, "10.0.0.2", "/share@name.with-dots_and_stuff!", "1024Gi")
}

func TestProcessMounts_Filestore_Mock(t *testing.T) {
	// Test valid non-IP Filestore mount using a mocked client resolver hook
	smMock := withCloud(&gkeCloudMounts{
		getFilestoreIP: func(ctx context.Context, projectID, location, nameOrIP string, isIP bool) (string, string, int64, error) {
			if !isIP && projectID == "my-project" && location == "us-central1-a" && nameOrIP == "my-filestore-instance" {
				return "10.11.12.13", "my-filestore-instance", 1024, nil
			}
			return "", "", 0, fmt.Errorf("unexpected query params: %s, %s, %s", projectID, location, nameOrIP)
		},
	})
	jobMock := orchestrator.JobDefinition{
		ProjectID:       "my-project",
		ClusterLocation: "us-central1-a",
	}
	mountsMock := []string{
		"filestore://my-filestore-instance/my_share;/data",
	}

	infosMock, manifestsMock, errMock := smMock.ProcessMounts(mountsMock, jobMock)
	if errMock != nil {
		t.Fatalf("unexpected error: %v", errMock)
	}
	if len(infosMock) != 1 {
		t.Fatalf("expected 1 mount info, got %d", len(infosMock))
	}
	if infosMock[0].Source != "gcluster-filestore-my-filestore-instance-my-share" {
		t.Errorf("expected source gcluster-filestore-my-filestore-instance-my-share, got %s", infosMock[0].Source)
	}
	verifyFilestoreManifest(t, manifestsMock[0], "gcluster-filestore-my-filestore-instance-my-share", "10.11.12.13", "/my_share", "1024Gi")
}

func TestProcessMounts_Filestore_TrailingSlash(t *testing.T) {
	sm := withCloud(&gkeCloudMounts{
		getFilestoreIP: func(ctx context.Context, projectID, location, nameOrIP string, isIP bool) (string, string, int64, error) {
			if isIP && nameOrIP == "10.0.0.2" {
				return "10.0.0.2", "10-0-0-2", 1024, nil
			}
			return "", "", 0, fmt.Errorf("unexpected query")
		},
	})
	job := orchestrator.JobDefinition{}

	// Test trailing slash handling in Filestore mount URI (single and multiple).
	// Both spellings resolve to the same instance and share, so they collapse
	// onto one PVC/PV: the manifest is emitted once and the Pod declares one
	// volume, while each mount keeps its own mount path.
	mountsSlash := []string{
		"filestore://10.0.0.2/share/;/data",
		"filestore://10.0.0.2/share///;/data2",
	}
	infosSlash, manifestsSlash, errSlash := sm.ProcessMounts(mountsSlash, job)
	if errSlash != nil {
		t.Fatalf("unexpected error: %v", errSlash)
	}
	if len(infosSlash) != 2 {
		t.Fatalf("expected 2 mount infos, got %d", len(infosSlash))
	}
	if infosSlash[0].Source != "gcluster-filestore-10-0-0-2-share" {
		t.Errorf("expected source gcluster-filestore-10-0-0-2-share, got %s", infosSlash[0].Source)
	}
	if infosSlash[1].Source != "gcluster-filestore-10-0-0-2-share" {
		t.Errorf("expected source gcluster-filestore-10-0-0-2-share, got %s", infosSlash[1].Source)
	}
	if infosSlash[0].MountPath != "/data" || infosSlash[1].MountPath != "/data2" {
		t.Errorf("expected mount paths /data and /data2, got %q and %q", infosSlash[0].MountPath, infosSlash[1].MountPath)
	}
	if infosSlash[0].Name != infosSlash[1].Name {
		t.Errorf("expected both mounts to reuse one Pod volume, got %q and %q", infosSlash[0].Name, infosSlash[1].Name)
	}
	if len(manifestsSlash) != 1 {
		t.Fatalf("expected the shared PVC/PV manifest to be emitted once, got %d manifests", len(manifestsSlash))
	}
	verifyFilestoreManifest(t, manifestsSlash[0], "gcluster-filestore-10-0-0-2-share", "10.0.0.2", "/share", "1024Gi")
}

func verifyFilestoreManifest(t *testing.T, manifest, name, server, path, capacity string) {
	t.Helper()
	assertGatewayManifest(t, manifest, wantGatewayManifest{
		pvName:      name + "-default",
		pvcName:     name,
		namespace:   "default",
		storageType: storageTypeFilestore,
		server:      server,
		path:        path,
		capacity:    capacity,
	})
}

func TestProcessMounts_Filestore_SingleMountGolden(t *testing.T) {
	sm := withCloud(&gkeCloudMounts{
		getFilestoreIP: func(ctx context.Context, projectID, location, nameOrIP string, isIP bool) (string, string, int64, error) {
			return "10.0.0.2", "myinstance", 2048, nil
		},
	})
	sm.Now = func() time.Time { return time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC) }

	infos, manifests, err := sm.ProcessMounts([]string{"filestore://myinstance/share;/data"}, orchestrator.JobDefinition{WorkloadName: "job-a"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	wantInfo := k8s.MountInfo{
		Name:      "vol-0",
		Source:    "gcluster-filestore-myinstance-share",
		MountPath: "/data",
		Type:      "pvc",
		ReadOnly:  true,
	}
	if len(infos) != 1 || !reflect.DeepEqual(infos[0], wantInfo) {
		t.Fatalf("MountInfo = %#v, want exactly one %#v", infos, wantInfo)
	}

	if len(manifests) != 1 {
		t.Fatalf("expected exactly 1 manifest, got %d", len(manifests))
	}
	const wantManifest = `apiVersion: v1
kind: PersistentVolume
metadata:
  name: gcluster-filestore-myinstance-share-default
  labels:
    gcluster.google.com/managed-by: cluster-toolkit
    gcluster.google.com/storage-type: filestore
spec:
  storageClassName: ""
  capacity:
    storage: 2048Gi
  accessModes:
  - ReadWriteMany
  persistentVolumeReclaimPolicy: Retain
  claimRef:
    namespace: "default"
    name: "gcluster-filestore-myinstance-share"
  nfs:
    path: "/share"
    server: "10.0.0.2"
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: gcluster-filestore-myinstance-share
  namespace: "default"
  labels:
    gcluster.google.com/managed-by: cluster-toolkit
    gcluster.google.com/storage-type: filestore
  annotations:
    gcluster.google.com/last-claimed-at: "2026-09-28T12:00:00Z"
    gcluster.google.com/last-claimed-by: "job-a"
spec:
  accessModes:
  - ReadWriteMany
  storageClassName: ""
  volumeName: gcluster-filestore-myinstance-share-default
  resources:
    requests:
      storage: 2048Gi
`
	if manifests[0] != wantManifest {
		t.Errorf("rendered Filestore manifest changed.\n--- got ---\n%s\n--- want ---\n%s", manifests[0], wantManifest)
	}

	opts := &k8s.ManifestOptions{}
	addVolumeOptions(opts, infos)

	const wantVolumes = `              - name: vol-0
                persistentVolumeClaim:
                  claimName: gcluster-filestore-myinstance-share`
	if opts.VolumesYAML != wantVolumes {
		t.Errorf("Pod volumes changed.\n--- got ---\n%s\n--- want ---\n%s", opts.VolumesYAML, wantVolumes)
	}

	const wantMounts = `                - mountPath: /data
                  name: vol-0
                  readOnly: true`
	if opts.VolumeMountsYAML != wantMounts {
		t.Errorf("Pod volumeMounts changed.\n--- got ---\n%s\n--- want ---\n%s", opts.VolumeMountsYAML, wantMounts)
	}

	if opts.GCSFuseEnabled {
		t.Error("GCSFuseEnabled must stay false for a Filestore-only job")
	}
}

func TestProcessMounts_Filestore_Invalid(t *testing.T) {
	sm := withCloud(&gkeCloudMounts{})
	job := orchestrator.JobDefinition{}

	// Test invalid empty share name
	_, _, err := sm.ProcessMounts([]string{"filestore://10.0.0.2/;/data"}, job)
	if err == nil || !strings.Contains(err.Error(), "Expected format: filestore://") {
		t.Errorf("expected error for empty share name, got %v", err)
	}

	// Test invalid empty share name with multiple slashes
	_, _, err = sm.ProcessMounts([]string{"filestore://10.0.0.2///;/data"}, job)
	if err == nil || !strings.Contains(err.Error(), "Expected format: filestore://") {
		t.Errorf("expected error for empty share name with multiple slashes, got %v", err)
	}

	// Test invalid empty instance name
	_, _, err = sm.ProcessMounts([]string{"filestore:///share;/data"}, job)
	if err == nil || !strings.Contains(err.Error(), "Expected format: filestore://") {
		t.Errorf("expected error for empty instance name, got %v", err)
	}

	// Test mock Filestore client returning lookup error
	smMockError := withCloud(&gkeCloudMounts{
		getFilestoreIP: func(ctx context.Context, projectID, location, nameOrIP string, isIP bool) (string, string, int64, error) {
			return "", "", 0, fmt.Errorf("filestore API lookup failed")
		},
	})
	_, _, err = smMockError.ProcessMounts([]string{"filestore://my-instance/share;/data"}, job)
	if err == nil || !strings.Contains(err.Error(), "filestore API lookup failed") {
		t.Errorf("expected API lookup error, got %v", err)
	}
}

func TestAddVolumeOptions(t *testing.T) {
	opts := &k8s.ManifestOptions{}

	vols := []k8s.MountInfo{
		{
			Name:      "vol-0",
			Source:    "gs://my-bucket",
			MountPath: "/data1",
			Type:      "gcsfuse",
			ReadOnly:  true,
		},
		{
			Name:      "vol-1",
			Source:    "/host/path",
			MountPath: "/data2",
			Type:      "hostPath",
			ReadOnly:  false,
		},
		{
			Name:      "vol-2",
			Source:    "my-pvc",
			MountPath: "/data3",
			Type:      "pvc",
			ReadOnly:  true,
		},
	}

	addVolumeOptions(opts, vols)

	// Verify volumeMounts YAML contains readOnly for read-only mounts
	actualVolumeMounts := opts.VolumeMountsYAML
	if !strings.Contains(actualVolumeMounts, "readOnly: true") {
		t.Errorf("expected readOnly: true in volume mounts, got:\n%s", actualVolumeMounts)
	}

	// Verify vol-1 (readOnly = false) does NOT contain readOnly: true
	lines := strings.Split(actualVolumeMounts, "\n")
	var vol1LineIdx = -1
	for idx, line := range lines {
		if strings.Contains(line, "name: vol-1") {
			vol1LineIdx = idx
			break
		}
	}
	if vol1LineIdx == -1 {
		t.Fatalf("could not find vol-1 in volume mounts, got:\n%s", actualVolumeMounts)
	}
	// Verify next few lines don't contain readOnly: true
	for i := vol1LineIdx + 1; i < len(lines) && i < vol1LineIdx+3; i++ {
		if strings.Contains(lines[i], "readOnly:") {
			t.Errorf("expected vol-1 to not have readOnly field, but found: %s", lines[i])
		}
	}

	// Verify volumes YAML
	if !strings.Contains(opts.VolumesYAML, "persistentVolumeClaim") {
		t.Errorf("expected persistentVolumeClaim in volumes, got:\n%s", opts.VolumesYAML)
	}
	if !strings.Contains(opts.VolumesYAML, "gcsfuse.csi.storage.gke.io") {
		t.Errorf("expected gcsfuse CSI driver in volumes, got:\n%s", opts.VolumesYAML)
	}
}

func TestProcessMounts_Filestore_Ambiguous(t *testing.T) {
	// Mock instances: same name "my-filestore", different locations
	inst1 := &filestorepb.Instance{
		Name:  "projects/my-project/locations/us-central1-a/instances/my-filestore",
		State: filestorepb.Instance_READY,
		Networks: []*filestorepb.NetworkConfig{
			{
				IpAddresses: []string{"10.0.0.1"},
			},
		},
		FileShares: []*filestorepb.FileShareConfig{
			{
				CapacityGb: 1024,
			},
		},
	}
	inst2 := &filestorepb.Instance{
		Name:  "projects/my-project/locations/us-east1-b/instances/my-filestore",
		State: filestorepb.Instance_READY,
		Networks: []*filestorepb.NetworkConfig{
			{
				IpAddresses: []string{"10.0.0.2"},
			},
		},
		FileShares: []*filestorepb.FileShareConfig{
			{
				CapacityGb: 2048,
			},
		},
	}

	sm := withCloud(&gkeCloudMounts{
		filestoreClient: &mockFilestoreClient{
			listInstancesFunc: func(ctx context.Context, projectID string) ([]*filestorepb.Instance, error) {
				if projectID == "my-project" {
					return []*filestorepb.Instance{inst1, inst2}, nil
				}
				return nil, fmt.Errorf("unexpected project: %s", projectID)
			},
		},
	})

	// Case 1: Cluster location is us-central1-a. Should resolve to inst1.
	job1 := orchestrator.JobDefinition{
		ProjectID:       "my-project",
		ClusterLocation: "us-central1-a",
	}
	mounts1 := []string{
		"filestore://my-filestore/share;/data",
	}

	infos1, manifests1, err := sm.ProcessMounts(mounts1, job1)
	if err != nil {
		t.Fatalf("unexpected error for case 1: %v", err)
	}
	if len(infos1) != 1 {
		t.Fatalf("expected 1 mount info, got %d", len(infos1))
	}
	if infos1[0].Source != "gcluster-filestore-my-filestore-share" {
		t.Errorf("expected source gcluster-filestore-my-filestore-share, got %s", infos1[0].Source)
	}
	verifyFilestoreManifest(t, manifests1[0], "gcluster-filestore-my-filestore-share", "10.0.0.1", "/share", "1024Gi")

	// Case 2: Cluster location is us-east1-b. Should resolve to inst2.
	job2 := orchestrator.JobDefinition{
		ProjectID:       "my-project",
		ClusterLocation: "us-east1-b",
	}
	infos2, manifests2, err := sm.ProcessMounts(mounts1, job2) // reuse mounts1 as it only contains name
	if err != nil {
		t.Fatalf("unexpected error for case 2: %v", err)
	}
	if len(infos2) != 1 {
		t.Fatalf("expected 1 mount info, got %d", len(infos2))
	}
	verifyFilestoreManifest(t, manifests2[0], "gcluster-filestore-my-filestore-share", "10.0.0.2", "/share", "2048Gi")

	// Case 3: Cluster location is us-west1-a (no match). Should fail due to ambiguity.
	job3 := orchestrator.JobDefinition{
		ProjectID:       "my-project",
		ClusterLocation: "us-west1-a",
	}
	_, _, err = sm.ProcessMounts(mounts1, job3)
	if err == nil {
		t.Errorf("expected error for case 3 (no matching location), got nil")
	} else if !strings.Contains(err.Error(), "multiple Filestore instances named") {
		t.Errorf("expected ambiguity error, got: %v", err)
	}

	// Case 4: Cluster location is empty. Should fail due to ambiguity.
	job4 := orchestrator.JobDefinition{
		ProjectID:       "my-project",
		ClusterLocation: "",
	}
	_, _, err = sm.ProcessMounts(mounts1, job4)
	if err == nil {
		t.Errorf("expected error for case 4 (empty location), got nil")
	} else if !strings.Contains(err.Error(), "multiple Filestore instances named") {
		t.Errorf("expected ambiguity error, got: %v", err)
	}
}

type mockFilestoreClient struct {
	listInstancesFunc func(ctx context.Context, projectID string) ([]*filestorepb.Instance, error)
}

func (m *mockFilestoreClient) listInstances(ctx context.Context, projectID string) ([]*filestorepb.Instance, error) {
	return m.listInstancesFunc(ctx, projectID)
}

func TestProcessMounts_Filestore_Fallback(t *testing.T) {
	// Case 1: API Failure Fallback (IP)
	smAPIFail := withCloud(&gkeCloudMounts{
		filestoreClient: &mockFilestoreClient{
			listInstancesFunc: func(ctx context.Context, projectID string) ([]*filestorepb.Instance, error) {
				return nil, fmt.Errorf("API error")
			},
		},
	})
	job := orchestrator.JobDefinition{
		ProjectID: "my-project",
	}
	mountsIP := []string{
		"filestore://10.0.0.3/share;/data",
	}

	infos1, manifests1, err := smAPIFail.ProcessMounts(mountsIP, job)
	if err != nil {
		t.Fatalf("unexpected error for API failure fallback: %v", err)
	}
	if len(infos1) != 1 {
		t.Fatalf("expected 1 mount info, got %d", len(infos1))
	}
	if infos1[0].Source != "gcluster-filestore-10-0-0-3-share" {
		t.Errorf("expected source gcluster-filestore-10-0-0-3-share, got %s", infos1[0].Source)
	}
	verifyFilestoreManifest(t, manifests1[0], "gcluster-filestore-10-0-0-3-share", "10.0.0.3", "/share", "1024Gi")

	// Case 2: Not Found Fallback (IP)
	smNotFound := withCloud(&gkeCloudMounts{
		filestoreClient: &mockFilestoreClient{
			listInstancesFunc: func(ctx context.Context, projectID string) ([]*filestorepb.Instance, error) {
				return []*filestorepb.Instance{}, nil
			},
		},
	})
	infos2, manifests2, err := smNotFound.ProcessMounts(mountsIP, job)
	if err != nil {
		t.Fatalf("unexpected error for Not Found fallback: %v", err)
	}
	if len(infos2) != 1 {
		t.Fatalf("expected 1 mount info, got %d", len(infos2))
	}
	verifyFilestoreManifest(t, manifests2[0], "gcluster-filestore-10-0-0-3-share", "10.0.0.3", "/share", "1024Gi")

	// Case 3: Name Resolution Failure (Name should fail, not fallback)
	mountsName := []string{
		"filestore://my-filestore-instance/share;/data",
	}
	_, _, err = smAPIFail.ProcessMounts(mountsName, job)
	if err == nil {
		t.Errorf("expected error for Name resolution failure, got nil")
	} else if !strings.Contains(err.Error(), "failed to list Filestore instances") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestProcessMounts_Filestore_LocationOverlap(t *testing.T) {
	sm := withCloud(&gkeCloudMounts{
		filestoreClient: &mockFilestoreClient{
			listInstancesFunc: func(ctx context.Context, projectID string) ([]*filestorepb.Instance, error) {
				return []*filestorepb.Instance{
					{
						Name: "projects/my-project/locations/europe-west1/instances/my-filestore",
						Networks: []*filestorepb.NetworkConfig{
							{
								IpAddresses: []string{"10.0.0.1"},
							},
						},
						FileShares: []*filestorepb.FileShareConfig{
							{
								Name:       "share",
								CapacityGb: 1024,
							},
						},
						State: filestorepb.Instance_READY,
					},
					{
						Name: "projects/my-project/locations/europe-west10/instances/my-filestore",
						Networks: []*filestorepb.NetworkConfig{
							{
								IpAddresses: []string{"10.0.0.2"},
							},
						},
						FileShares: []*filestorepb.FileShareConfig{
							{
								Name:       "share",
								CapacityGb: 1024,
							},
						},
						State: filestorepb.Instance_READY,
					},
				}, nil
			},
		},
	})
	// Cluster in europe-west10
	job := orchestrator.JobDefinition{
		ProjectID:       "my-project",
		ClusterLocation: "europe-west10",
	}
	mounts := []string{
		"filestore://my-filestore/share;/data",
	}

	infos, manifests, err := sm.ProcessMounts(mounts, job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(infos) != 1 {
		t.Fatalf("expected 1 mount info, got %d", len(infos))
	}
	// Should resolve to the one in europe-west10 (IP 10.0.0.2)
	verifyFilestoreManifest(t, manifests[0], "gcluster-filestore-my-filestore-share", "10.0.0.2", "/share", "1024Gi")
}

func TestProcessMounts_Filestore_PVNameLengthLimit(t *testing.T) {
	sm := withCloud(&gkeCloudMounts{
		filestoreClient: &mockFilestoreClient{
			listInstancesFunc: func(ctx context.Context, projectID string) ([]*filestorepb.Instance, error) {
				return []*filestorepb.Instance{
					{
						Name: "projects/my-project/locations/us-central1/instances/a-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-long-name",
						Networks: []*filestorepb.NetworkConfig{
							{
								IpAddresses: []string{"10.0.0.1"},
							},
						},
						FileShares: []*filestorepb.FileShareConfig{
							{
								Name:       "a-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-long-share",
								CapacityGb: 1024,
							},
						},
						State: filestorepb.Instance_READY,
					},
				}, nil
			},
		},
	})
	job := orchestrator.JobDefinition{
		ProjectID:       "my-project",
		ClusterLocation: "us-central1",
	}
	mounts := []string{
		"filestore://a-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-long-name/a-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-long-share;/data",
	}

	infos, manifests, err := sm.ProcessMounts(mounts, job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(infos) != 1 {
		t.Fatalf("expected 1 mount info, got %d", len(infos))
	}
	expectedPVCName := infos[0].Source
	if len(expectedPVCName) > 189 {
		t.Errorf("expected PVC name length <= 189, got %d", len(expectedPVCName))
	}
	// The PV name should be PVCName + "-default" which will be <= 188 chars (well within 253 limit)
	verifyFilestoreManifest(t, manifests[0], expectedPVCName, "10.0.0.1", "/a-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-very-long-share", "1024Gi")
}

func TestProcessMounts_Filestore_Caching(t *testing.T) {
	callCount := 0
	sm := withCloud(&gkeCloudMounts{
		filestoreClient: &mockFilestoreClient{
			listInstancesFunc: func(ctx context.Context, projectID string) ([]*filestorepb.Instance, error) {
				callCount++
				return []*filestorepb.Instance{
					{
						Name: "projects/my-project/locations/us-central1/instances/inst1",
						Networks: []*filestorepb.NetworkConfig{
							{
								IpAddresses: []string{"10.0.0.1"},
							},
						},
						FileShares: []*filestorepb.FileShareConfig{
							{
								Name:       "share1",
								CapacityGb: 1024,
							},
						},
						State: filestorepb.Instance_READY,
					},
					{
						Name: "projects/my-project/locations/us-central1/instances/inst2",
						Networks: []*filestorepb.NetworkConfig{
							{
								IpAddresses: []string{"10.0.0.2"},
							},
						},
						FileShares: []*filestorepb.FileShareConfig{
							{
								Name:       "share2",
								CapacityGb: 1024,
							},
						},
						State: filestorepb.Instance_READY,
					},
				}, nil
			},
		},
	})
	job := orchestrator.JobDefinition{
		ProjectID:       "my-project",
		ClusterLocation: "us-central1",
	}
	mounts := []string{
		"filestore://inst1/share1;/data1",
		"filestore://inst2/share2;/data2",
	}

	_, _, err := sm.ProcessMounts(mounts, job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if callCount != 1 {
		t.Errorf("expected API to be called exactly once, called %d times", callCount)
	}
}

func TestProcessMounts_Filestore_IPv6(t *testing.T) {
	// Case 1: Resolved IPv6
	smResolved := withCloud(&gkeCloudMounts{
		filestoreClient: &mockFilestoreClient{
			listInstancesFunc: func(ctx context.Context, projectID string) ([]*filestorepb.Instance, error) {
				return []*filestorepb.Instance{
					{
						Name: "projects/my-project/locations/us-central1/instances/my-ipv6-filestore",
						Networks: []*filestorepb.NetworkConfig{
							{
								IpAddresses: []string{"2001:db8::1"},
							},
						},
						FileShares: []*filestorepb.FileShareConfig{
							{
								Name:       "share",
								CapacityGb: 1024,
							},
						},
						State: filestorepb.Instance_READY,
					},
				}, nil
			},
		},
	})
	job := orchestrator.JobDefinition{
		ProjectID:       "my-project",
		ClusterLocation: "us-central1",
	}
	mounts := []string{
		"filestore://[2001:db8::1]/share;/data",
	}

	infos, manifests, err := smResolved.ProcessMounts(mounts, job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(infos) != 1 {
		t.Fatalf("expected 1 mount info, got %d", len(infos))
	}
	if infos[0].Source != "gcluster-filestore-my-ipv6-filestore-share" {
		t.Errorf("expected source gcluster-filestore-my-ipv6-filestore-share, got %s", infos[0].Source)
	}
	verifyFilestoreManifest(t, manifests[0], "gcluster-filestore-my-ipv6-filestore-share", "2001:db8::1", "/share", "1024Gi")

	// Case 2: Fallback IPv6 (API fails)
	smFallback := withCloud(&gkeCloudMounts{
		filestoreClient: &mockFilestoreClient{
			listInstancesFunc: func(ctx context.Context, projectID string) ([]*filestorepb.Instance, error) {
				return nil, fmt.Errorf("API error")
			},
		},
	})
	infosFb, manifestsFb, err := smFallback.ProcessMounts(mounts, job)
	if err != nil {
		t.Fatalf("unexpected error for fallback: %v", err)
	}
	if len(infosFb) != 1 {
		t.Fatalf("expected 1 mount info, got %d", len(infosFb))
	}
	// gcluster-filestore-2001-db8-1-share is sanitized version of gcluster-filestore-2001:db8::1-share
	expectedPVCName := "gcluster-filestore-2001-db8-1-share"
	if infosFb[0].Source != expectedPVCName {
		t.Errorf("expected source %s, got %s", expectedPVCName, infosFb[0].Source)
	}
	verifyFilestoreManifest(t, manifestsFb[0], expectedPVCName, "2001:db8::1", "/share", "1024Gi")

	// Case 3: Invalid IPv6 format in scheme
	invalidMounts := []string{
		"filestore://[2001:db8::1:invalid]/share;/data",
	}
	_, _, err = smResolved.ProcessMounts(invalidMounts, job)
	if err == nil {
		t.Errorf("expected error for invalid IPv6 format, got nil")
	}
}

func assertNestedEquals(t *testing.T, doc map[string]interface{}, want interface{}, path ...string) {
	t.Helper()
	if got := k8stest.Nested(t, doc, path...); !reflect.DeepEqual(got, want) {
		t.Errorf("%s = %#v, want %#v", strings.Join(path, "."), got, want)
	}
}

type wantGatewayManifest struct {
	pvName      string
	pvcName     string
	namespace   string
	storageType string
	server      string
	path        string
	capacity    string
	workload    string
	claimedAt   string
}

func assertGatewayManifest(t *testing.T, manifest string, want wantGatewayManifest) {
	t.Helper()
	if err := k8s.ValidateJobSetManifest(manifest); err != nil {
		t.Fatalf("k8s.ValidateJobSetManifest() failed for gateway manifest: %v\n%s", err, manifest)
	}
	docs := k8stest.SplitManifestDocs(t, manifest)
	pv := k8stest.FindDoc(t, docs, "PersistentVolume")
	pvc := k8stest.FindDoc(t, docs, "PersistentVolumeClaim")
	rwx := []interface{}{"ReadWriteMany"}

	assertNestedEquals(t, pv, want.pvName, "metadata", "name")
	assertNestedEquals(t, pv, k8s.ManagedByValue, "metadata", "labels", k8s.ManagedByLabel)
	assertNestedEquals(t, pv, want.storageType, "metadata", "labels", "gcluster.google.com/storage-type")
	assertNestedEquals(t, pv, "", "spec", "storageClassName")
	assertNestedEquals(t, pv, "Retain", "spec", "persistentVolumeReclaimPolicy")
	assertNestedEquals(t, pv, want.namespace, "spec", "claimRef", "namespace")
	assertNestedEquals(t, pv, want.pvcName, "spec", "claimRef", "name")
	assertNestedEquals(t, pv, want.server, "spec", "nfs", "server")
	assertNestedEquals(t, pv, want.path, "spec", "nfs", "path")
	assertNestedEquals(t, pv, want.capacity, "spec", "capacity", "storage")
	assertNestedEquals(t, pv, rwx, "spec", "accessModes")

	assertNestedEquals(t, pvc, want.pvcName, "metadata", "name")
	assertNestedEquals(t, pvc, want.namespace, "metadata", "namespace")
	assertNestedEquals(t, pvc, k8s.ManagedByValue, "metadata", "labels", k8s.ManagedByLabel)
	assertNestedEquals(t, pvc, want.storageType, "metadata", "labels", "gcluster.google.com/storage-type")
	if want.claimedAt != "" {
		assertNestedEquals(t, pvc, want.claimedAt, "metadata", "annotations", k8s.LastClaimedAtAnnotation)
	}
	if want.workload != "" {
		assertNestedEquals(t, pvc, want.workload, "metadata", "annotations", k8s.LastClaimedByAnnotation)
	}
	assertNestedEquals(t, pvc, want.pvName, "spec", "volumeName")
	assertNestedEquals(t, pvc, "", "spec", "storageClassName")
	assertNestedEquals(t, pvc, rwx, "spec", "accessModes")
	assertNestedEquals(t, pvc, want.capacity, "spec", "resources", "requests", "storage")
}

func assertProfilePVSpec(t *testing.T, pv map[string]interface{}, wantPV, wantPVC string) {
	t.Helper()
	if got := k8stest.NestedString(t, pv, "metadata", "name"); got != wantPV {
		t.Errorf("PV name = %q, want %q", got, wantPV)
	}
	if got := k8stest.NestedString(t, pv, "spec", "storageClassName"); got != "gcsfusecsi-training" {
		t.Errorf("PV storageClassName = %q, want gcsfusecsi-training", got)
	}
	if got := k8stest.NestedString(t, pv, "spec", "persistentVolumeReclaimPolicy"); got != "Retain" {
		t.Errorf("PV reclaim policy = %q, want Retain", got)
	}
	if got := k8stest.NestedString(t, pv, "spec", "csi", "driver"); got != "gcsfuse.csi.storage.gke.io" {
		t.Errorf("PV csi driver = %q", got)
	}
	if got := k8stest.NestedString(t, pv, "spec", "csi", "volumeHandle"); got != "imagenet-dataset:"+wantPV {
		t.Errorf("PV volumeHandle = %q, want imagenet-dataset:%s", got, wantPV)
	}
	if got := k8stest.NestedString(t, pv, "spec", "claimRef", "name"); got != wantPVC {
		t.Errorf("PV claimRef.name = %q, want %q", got, wantPVC)
	}
	if got := k8stest.NestedString(t, pv, "spec", "claimRef", "namespace"); got != "default" {
		t.Errorf("PV claimRef.namespace = %q, want default", got)
	}
	accessModes, ok := k8stest.Nested(t, pv, "spec", "accessModes").([]interface{})
	if !ok || len(accessModes) != 1 || accessModes[0] != "ReadWriteMany" {
		t.Errorf("PV accessModes = %v, want [ReadWriteMany]", accessModes)
	}
	if _, present := pv["spec"].(map[string]interface{})["mountOptions"]; present {
		t.Error("PV must not declare mountOptions when the user supplied none")
	}
}

func assertProfilePVCSpec(t *testing.T, pvc map[string]interface{}, wantPV, wantPVC string) {
	t.Helper()
	if got := k8stest.NestedString(t, pvc, "metadata", "name"); got != wantPVC {
		t.Errorf("PVC name = %q, want %q", got, wantPVC)
	}
	if got := k8stest.NestedString(t, pvc, "metadata", "namespace"); got != "default" {
		t.Errorf("PVC namespace = %q, want default", got)
	}
	if got := k8stest.NestedString(t, pvc, "spec", "volumeName"); got != wantPV {
		t.Errorf("PVC volumeName = %q, want %q", got, wantPV)
	}
	if got := k8stest.NestedString(t, pvc, "spec", "storageClassName"); got != "gcsfusecsi-training" {
		t.Errorf("PVC storageClassName = %q", got)
	}
}

func TestGCSFuseProfile_ManifestRendering(t *testing.T) {
	sm := withCloud(&gkeCloudMounts{})
	job := orchestrator.JobDefinition{}

	infos, manifests, err := sm.ProcessMounts([]string{"gs://imagenet-dataset;/data;ro;profile=training"}, job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(manifests) != 1 || len(infos) != 1 {
		t.Fatalf("expected 1 manifest and 1 mount info, got %d manifests and %d infos", len(manifests), len(infos))
	}

	wantPVC := "gcluster-gcsfuse-imagenet-dataset-training-c8a67a"
	wantPV := wantPVC + "-default"
	wantInfo := k8s.MountInfo{
		Name:                "vol-0",
		Type:                "pvc",
		Source:              wantPVC,
		MountPath:           "/data",
		ReadOnly:            true,
		NeedsGCSFuseSidecar: true,
	}
	if !reflect.DeepEqual(infos[0], wantInfo) {
		t.Errorf("MountInfo = %+v, want %+v", infos[0], wantInfo)
	}

	docs := k8stest.SplitManifestDocs(t, manifests[0])
	if len(docs) != 2 {
		t.Fatalf("expected 2 documents (PV + PVC), got %d", len(docs))
	}

	assertProfilePVSpec(t, k8stest.FindDoc(t, docs, "PersistentVolume"), wantPV, wantPVC)
	assertProfilePVCSpec(t, k8stest.FindDoc(t, docs, "PersistentVolumeClaim"), wantPV, wantPVC)
}

func renderGCSFuseGateway(t *testing.T, params gcsFusePVPVCTemplateParams) string {
	t.Helper()
	tmpl, err := k8s.ParseTextTemplate("", "gcs_fuse_pv_pvc.tmpl")
	if err != nil {
		t.Fatalf("failed to parse template: %v", err)
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, params); err != nil {
		t.Fatalf("failed to execute template: %v", err)
	}
	return buf.String()
}

func TestGCSFuseProfile_TemplateQuotesInjectedValues(t *testing.T) {
	// text/template applies no escaping, so every injection point must be %q-quoted.
	hostileNS := "evil\n    name: hijacked-pvc\n  # "
	manifest := renderGCSFuseGateway(t, gcsFusePVPVCTemplateParams{
		PVName:           "gcluster-gcsfuse-b-training-default",
		PVCName:          "gcluster-gcsfuse-b-training",
		Namespace:        hostileNS,
		StorageClassName: "gcsfusecsi-training",
		Capacity:         "1Gi",
		VolumeHandle:     "b",
		VolumeAttributes: map[string]string{"fileCacheCapacity": "100Gi"},
	})

	docs := k8stest.SplitManifestDocs(t, manifest)
	if len(docs) != 2 {
		t.Fatalf("expected 2 documents (PV + PVC), got %d:\n%s", len(docs), manifest)
	}

	claimRef, ok := k8stest.Nested(t, k8stest.FindDoc(t, docs, "PersistentVolume"), "spec", "claimRef").(map[string]interface{})
	if !ok {
		t.Fatalf("claimRef is not a map:\n%s", manifest)
	}
	wantClaimRef := map[string]interface{}{"namespace": hostileNS, "name": "gcluster-gcsfuse-b-training"}
	if !reflect.DeepEqual(claimRef, wantClaimRef) {
		t.Errorf("claimRef = %#v, want %#v; an injected key means a value escaped its scalar", claimRef, wantClaimRef)
	}

	if got := k8stest.NestedString(t, k8stest.FindDoc(t, docs, "PersistentVolumeClaim"), "metadata", "namespace"); got != hostileNS {
		t.Errorf("PVC namespace = %q, want the hostile value preserved verbatim as one scalar", got)
	}
}

// profileStorageManager returns a StorageManager whose namespace is preset so no cluster call is made.
func profileStorageManager(customTemplatesPath string) *k8s.StorageManager {
	return (newTestOrchestrator(func(o *GKEOrchestrator) {
		o.client.CustomTemplatesPath = customTemplatesPath
		o.client.Namespace = "default"
	})).newStorageManager()
}

func writeCustomGatewayTemplate(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "gcs_fuse_pv_pvc.tmpl"), []byte(body), 0644); err != nil {
		t.Fatalf("failed to write custom template: %v", err)
	}
}

func TestGCSFuseProfile_HonorsCustomTemplateOverride(t *testing.T) {
	const mount = "gs://imagenet-dataset;/data;ro;profile=training"

	t.Run("override is used", func(t *testing.T) {
		dir := t.TempDir()
		writeCustomGatewayTemplate(t, dir, `apiVersion: v1
kind: PersistentVolume
metadata:
  name: {{ printf "%q" .PVName }}
  annotations:
    example.com/rendered-by: custom-template
spec:
  storageClassName: {{ printf "%q" .StorageClassName }}
  claimRef:
    namespace: {{ printf "%q" .Namespace }}
    name: {{ printf "%q" .PVCName }}
`)

		_, manifests, err := profileStorageManager(dir).ProcessMounts([]string{mount}, orchestrator.JobDefinition{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		pv := k8stest.FindDoc(t, k8stest.SplitManifestDocs(t, manifests[0]), "PersistentVolume")
		if got := k8stest.NestedString(t, pv, "metadata", "annotations", "example.com/rendered-by"); got != "custom-template" {
			t.Errorf("annotation = %q, want the override to have been rendered", got)
		}
		if _, embedded := pv["metadata"].(map[string]interface{})["labels"]; embedded {
			t.Error("embedded default was rendered instead of the override")
		}
		// Params the override omits must still be supplied, not error.
		if got := k8stest.NestedString(t, pv, "spec", "claimRef", "name"); got != "gcluster-gcsfuse-imagenet-dataset-training-61350c" {
			t.Errorf("claimRef.name = %q", got)
		}
	})

	t.Run("falls back to embedded when absent", func(t *testing.T) {
		_, manifests, err := profileStorageManager(t.TempDir()).ProcessMounts([]string{mount}, orchestrator.JobDefinition{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		pv := k8stest.FindDoc(t, k8stest.SplitManifestDocs(t, manifests[0]), "PersistentVolume")
		if got := k8stest.NestedString(t, pv, "metadata", "labels", "gcluster.google.com/managed-by"); got != "cluster-toolkit" {
			t.Errorf("managed-by label = %q, want the embedded default to have been used", got)
		}
	})

	t.Run("unknown field in override is reported", func(t *testing.T) {
		dir := t.TempDir()
		writeCustomGatewayTemplate(t, dir, "name: {{ .NoSuchField }}\n")

		_, _, err := profileStorageManager(dir).ProcessMounts([]string{mount}, orchestrator.JobDefinition{})
		if err == nil {
			t.Fatal("expected an error when the override references an unknown field")
		}
		if !strings.Contains(err.Error(), "GCSFuse PV/PVC template") {
			t.Errorf("error = %v, want it to name the offending template", err)
		}
	})
}

func TestGCSFuseProfile_SubPathIsDelegatedToPod(t *testing.T) {
	sm := withCloud(&gkeCloudMounts{})
	infos, manifests, err := sm.ProcessMounts(
		[]string{"gs://model-checkpoints/run1/shard2;/checkpoints;rw;profile=checkpointing"},
		orchestrator.JobDefinition{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if infos[0].SubPath != "run1/shard2" {
		t.Errorf("subPath = %q, want run1/shard2", infos[0].SubPath)
	}
	if infos[0].ReadOnly {
		t.Error("expected rw mount to not be read-only")
	}
	if infos[0].Source != "gcluster-gcsfuse-model-checkpoints-checkpointing-c75dd3" {
		t.Errorf("gateway PVC name = %q", infos[0].Source)
	}

	pv := k8stest.FindDoc(t, k8stest.SplitManifestDocs(t, manifests[0]), "PersistentVolume")
	if got := k8stest.NestedString(t, pv, "spec", "csi", "volumeHandle"); got != "model-checkpoints:gcluster-gcsfuse-model-checkpoints-checkpointing-c75dd3-default" {
		t.Errorf("PV volumeHandle = %q, want the bucket name with a per-PV suffix (sub path must not leak in)", got)
	}
	if _, present := pv["spec"].(map[string]interface{})["mountOptions"]; present {
		t.Error("PV must not receive only-dir/read-only mountOptions derived from the sub path")
	}

	opts := &k8s.ManifestOptions{}
	addVolumeOptions(opts, infos)
	if !strings.Contains(opts.VolumeMountsYAML, "subPath: run1/shard2") {
		t.Errorf("volumeMounts YAML missing subPath:\n%s", opts.VolumeMountsYAML)
	}
}

func TestGCSFuseProfile_OptionsAndAttributes(t *testing.T) {
	sm := withCloud(&gkeCloudMounts{})
	_, manifests, err := sm.ProcessMounts(
		[]string{"gs://weights;/models;profile=serving;options=implicit-dirs,file-cache:max-size-mb:2000;attributes=anywhereCacheZones=us-central1-a"},
		orchestrator.JobDefinition{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	pv := k8stest.FindDoc(t, k8stest.SplitManifestDocs(t, manifests[0]), "PersistentVolume")
	mountOptions, ok := k8stest.Nested(t, pv, "spec", "mountOptions").([]interface{})
	if !ok || len(mountOptions) != 2 {
		t.Fatalf("PV mountOptions = %v, want 2 entries", mountOptions)
	}
	if mountOptions[0] != "file-cache:max-size-mb:2000" || mountOptions[1] != "implicit-dirs" {
		t.Errorf("PV mountOptions = %v", mountOptions)
	}
	if got := k8stest.NestedString(t, pv, "spec", "csi", "volumeAttributes", "anywhereCacheZones"); got != "us-central1-a" {
		t.Errorf("volumeAttributes.anywhereCacheZones = %q", got)
	}

	name := k8stest.NestedString(t, pv, "metadata", "name")
	if !strings.HasPrefix(name, "gcluster-gcsfuse-weights-serving-") {
		t.Errorf("PV name = %q, want a hash-suffixed canonical prefix", name)
	}
	if name == "gcluster-gcsfuse-weights-serving-default" {
		t.Error("custom options must not collide with the canonical gateway name")
	}
}

func TestGCSFuseProfile_RapidCacheWildcardRendersValidYAML(t *testing.T) {
	sm := withCloud(&gkeCloudMounts{})
	_, manifests, err := sm.ProcessMounts(
		[]string{"gs://dataset/imagenet;/data;ro;profile=training;attributes=anywhereCacheZones=*"},
		orchestrator.JobDefinition{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(manifests[0], `"anywhereCacheZones": "*"`) {
		t.Errorf("expected a quoted wildcard in the rendered PV, got:\n%s", manifests[0])
	}
	pv := k8stest.FindDoc(t, k8stest.SplitManifestDocs(t, manifests[0]), "PersistentVolume")
	if got := k8stest.NestedString(t, pv, "spec", "csi", "volumeAttributes", "anywhereCacheZones"); got != "*" {
		t.Errorf("volumeAttributes.anywhereCacheZones = %q, want \"*\"", got)
	}
}

func TestGCSFuse_RejectsSubPathWithOnlyDir(t *testing.T) {
	sm := withCloud(&gkeCloudMounts{})

	infos, manifests, err := sm.ProcessMounts(
		[]string{"gs://dataset;/data;ro;profile=training;options=only-dir=imagenet"},
		orchestrator.JobDefinition{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	pv := k8stest.FindDoc(t, k8stest.SplitManifestDocs(t, manifests[0]), "PersistentVolume")
	mountOptions, ok := k8stest.Nested(t, pv, "spec", "mountOptions").([]interface{})
	if !ok || len(mountOptions) != 1 || mountOptions[0] != "only-dir=imagenet" {
		t.Fatalf("PV mountOptions = %v, want [only-dir=imagenet]", mountOptions)
	}
	if infos[0].SubPath != "" {
		t.Errorf("SubPath = %q, want empty: a bare bucket must not add a second scoping level", infos[0].SubPath)
	}

	conflicts := []string{
		"gs://dataset/imagenet;/data;ro;options=only-dir=imagenet",
		"gs://dataset/imagenet;/data;ro;options=only-dir:imagenet",
		"gs://dataset/imagenet;/data;ro;options=implicit-dirs,only-dir=other",
		"gs://dataset/imagenet;/data;ro;profile=training;options=only-dir=imagenet",
		"gs://dataset/imagenet;/data;ro;profile=training;options=only-dir:imagenet",
	}
	for _, mount := range conflicts {
		t.Run(mount, func(t *testing.T) {
			if err := sm.ValidateJobMounts([]string{mount}); err == nil || !strings.Contains(err.Error(), "specifies both a GCS subpath") {
				t.Errorf("ValidateMounts(%q) = %v, want subpath + only-dir conflict error", mount, err)
			}
			if _, _, err := sm.ProcessMounts([]string{mount}, orchestrator.JobDefinition{}); err == nil || !strings.Contains(err.Error(), "specifies both a GCS subpath") {
				t.Errorf("ProcessMounts(%q) = %v, want subpath + only-dir conflict error", mount, err)
			}
		})
	}
}

func gatewayNameFor(t *testing.T, sm *k8s.StorageManager, mount string) string {
	t.Helper()
	infos, _, err := sm.ProcessMounts([]string{mount}, orchestrator.JobDefinition{})
	if err != nil {
		t.Fatalf("ProcessMounts(%q): %v", mount, err)
	}
	return infos[0].Source
}

func TestGCSFuseGatewayNaming_FollowsPVSpec(t *testing.T) {
	sm := profileStorageManager(t.TempDir())
	base := gatewayNameFor(t, sm, "gs://b;/data;profile=training")
	if again := gatewayNameFor(t, sm, "gs://b;/data;profile=training"); again != base {
		t.Errorf("name is not deterministic: %q vs %q", again, base)
	}
	if opts := gatewayNameFor(t, sm, "gs://b;/data;profile=training;options=implicit-dirs"); opts == base {
		t.Error("custom options must change the gateway name")
	}
	a := gatewayNameFor(t, sm, "gs://b;/data;profile=training;attributes=x=1,y=2")
	if b := gatewayNameFor(t, sm, "gs://b;/data;profile=training;attributes=y=2,x=1"); a != b {
		t.Errorf("attribute ordering changed the name: %q vs %q", a, b)
	}
	if diff := gatewayNameFor(t, sm, "gs://b;/data;profile=training;attributes=x=2"); diff == a {
		t.Error("divergent attributes must produce different gateway names")
	}

	// A template or default change (e.g. a release raising capacity) must yield a new gateway, not a spec clash.
	const tmpl = "kind: PersistentVolume\nspec:\n  storageClassName: {{ printf \"%%q\" .StorageClassName }}\n  capacity:\n    storage: %s\n"
	small, large := t.TempDir(), t.TempDir()
	writeCustomGatewayTemplate(t, small, fmt.Sprintf(tmpl, "5Gi"))
	writeCustomGatewayTemplate(t, large, fmt.Sprintf(tmpl, "10Gi"))
	if gatewayNameFor(t, profileStorageManager(small), "gs://b;/data;profile=training") ==
		gatewayNameFor(t, profileStorageManager(large), "gs://b;/data;profile=training") {
		t.Error("a PV spec change must produce a different gateway name")
	}

	long := gcsFuseGatewayPVCName(strings.Repeat("a", 300), "training", "abc123")
	if len(long) > k8s.MaxGeneratedPVCNameLength {
		t.Errorf("name length = %d, want <= %d", len(long), k8s.MaxGeneratedPVCNameLength)
	}
	if strings.HasSuffix(long, "-") {
		t.Errorf("truncated name %q must not end with '-'", long)
	}
}

func TestGCSFuseGatewayNaming_TruncationIsCollisionFree(t *testing.T) {
	longBucket := strings.Repeat("a", 230)

	train := gcsFuseGatewayPVCName(longBucket, "training", "abc123")
	ckpt := gcsFuseGatewayPVCName(longBucket, "checkpointing", "abc123")
	if train == ckpt {
		t.Errorf("different profiles on a long bucket collapsed onto %q", train)
	}
	if !strings.HasSuffix(train, "-training-abc123") || !strings.HasSuffix(ckpt, "-checkpointing-abc123") {
		t.Errorf("profile suffix was truncated away: %q / %q", train, ckpt)
	}

	one := gcsFuseGatewayPVCName(strings.Repeat("a", 220)+"-one", "training", "abc123")
	two := gcsFuseGatewayPVCName(strings.Repeat("a", 220)+"-two", "training", "abc123")
	if one == two {
		t.Errorf("different long buckets collapsed onto %q", one)
	}

	withOpts := gcsFuseGatewayPVCName(longBucket, "training", "def456")
	if withOpts == train {
		t.Error("a different spec hash must still change the name after truncation")
	}

	for _, name := range []string{train, ckpt, one, two, withOpts} {
		if len(name) > k8s.MaxGeneratedPVCNameLength {
			t.Errorf("name %q is %d chars, want <= %d", name, len(name), k8s.MaxGeneratedPVCNameLength)
		}
		if strings.HasPrefix(name, "-") || strings.HasSuffix(name, "-") || strings.Contains(name, "--") {
			t.Errorf("name %q is not a valid DNS-1123 style object name", name)
		}
	}
}

func TestGCSFuseGatewayNaming_LossySanitizationIsCollisionFree(t *testing.T) {
	dotted := gcsFuseGatewayPVCName("my.bucket", "training", "abc123")
	hyphen := gcsFuseGatewayPVCName("my-bucket", "training", "abc123")
	under := gcsFuseGatewayPVCName("my_bucket", "training", "abc123")

	if dotted == hyphen {
		t.Errorf("buckets my.bucket and my-bucket collapsed onto %q", dotted)
	}
	if under == hyphen {
		t.Errorf("buckets my_bucket and my-bucket collapsed onto %q", under)
	}
	if dotted == under {
		t.Errorf("buckets my.bucket and my_bucket collapsed onto %q", dotted)
	}

	if hyphen != "gcluster-gcsfuse-my-bucket-training-abc123" {
		t.Errorf("a losslessly sanitized bucket must not gain a digest, got %q", hyphen)
	}

	if again := gcsFuseGatewayPVCName("my.bucket", "training", "abc123"); again != dotted {
		t.Errorf("lossy name is not deterministic: %q vs %q", again, dotted)
	}
	if !strings.HasPrefix(dotted, "gcluster-gcsfuse-my-bucket-") {
		t.Errorf("lossy name %q lost its readable prefix", dotted)
	}

	domain := gcsFuseGatewayPVCName("example.com.datasets", "training", "abc123")
	flat := gcsFuseGatewayPVCName("example-com-datasets", "training", "abc123")
	if domain == flat {
		t.Errorf("domain-scoped bucket collapsed onto the flattened name %q", domain)
	}

	for _, name := range []string{dotted, hyphen, under, domain, flat} {
		if len(name) > k8s.MaxGeneratedPVCNameLength {
			t.Errorf("name %q is %d chars, want <= %d", name, len(name), k8s.MaxGeneratedPVCNameLength)
		}
		if strings.HasPrefix(name, "-") || strings.HasSuffix(name, "-") || strings.Contains(name, "--") {
			t.Errorf("name %q is not a valid DNS-1123 style object name", name)
		}
	}
}

func TestGCSFuseProfile_BackwardCompatibility(t *testing.T) {
	sm := newTestOrchestrator().newStorageManager()
	infos, manifests, err := sm.ProcessMounts(
		[]string{"gs://logs/run1;/logs;rw;options=implicit-dirs"},
		orchestrator.JobDefinition{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(manifests) != 0 {
		t.Fatalf("profile-less gs:// mount must not generate manifests, got %d", len(manifests))
	}
	got := infos[0]
	want := k8s.MountInfo{
		Name:      "vol-0",
		Source:    "gs://logs",
		MountPath: "/logs",
		Type:      "gcsfuse",
		ReadOnly:  false,
		Options:   "implicit-dirs,only-dir=run1",
		SubPath:   "",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("MountInfo = %+v, want %+v", got, want)
	}

	opts := &k8s.ManifestOptions{}
	addVolumeOptions(opts, infos)
	if !opts.GCSFuseEnabled {
		t.Error("expected GCSFuseEnabled for an inline gs:// mount")
	}
	if !strings.Contains(opts.VolumesYAML, "gcsfuse.csi.storage.gke.io") {
		t.Errorf("expected inline CSI volume spec, got:\n%s", opts.VolumesYAML)
	}
	if !strings.Contains(opts.VolumesYAML, "bucketName: logs") {
		t.Errorf("expected bare bucketName in inline CSI volumeAttributes, got:\n%s", opts.VolumesYAML)
	}
	if !strings.Contains(opts.VolumesYAML, "mountOptions: implicit-dirs,only-dir=run1") {
		t.Errorf("expected only-dir=run1 in inline CSI volumeAttributes, got:\n%s", opts.VolumesYAML)
	}
	if strings.Contains(opts.VolumeMountsYAML, "subPath:") {
		t.Errorf("inline gs:// mount must use only-dir= rather than volumeMount subPath:\n%s", opts.VolumeMountsYAML)
	}
	if strings.Contains(opts.VolumesYAML, "persistentVolumeClaim") {
		t.Errorf("profile-less mount must not become a PVC:\n%s", opts.VolumesYAML)
	}
}

func TestGCSFuseProfile_MixedMounts(t *testing.T) {
	sm := withCloud(&gkeCloudMounts{})
	mounts := []string{
		"gs://training-data/train;/data;ro;profile=training",
		"gs://experiment-logs/run1;/logs;rw",
		"/host/scratch;/scratch;rw",
		"my-existing-pvc;/shared",
	}

	infos, manifests, err := sm.ProcessMounts(mounts, orchestrator.JobDefinition{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(infos) != 4 {
		t.Fatalf("expected 4 mount infos, got %d", len(infos))
	}
	if len(manifests) != 1 {
		t.Fatalf("expected exactly 1 generated manifest (the profile gateway), got %d", len(manifests))
	}

	wantTypes := []string{"pvc", "gcsfuse", "hostPath", "pvc"}
	for i, want := range wantTypes {
		if infos[i].Type != want {
			t.Errorf("mount %d type = %q, want %q", i, infos[i].Type, want)
		}
	}
	if infos[0].Source != "gcluster-gcsfuse-training-data-training-490464" {
		t.Errorf("profile gateway PVC = %q", infos[0].Source)
	}
	if infos[3].Source != "my-existing-pvc" {
		t.Errorf("user PVC must pass through untouched, got %q", infos[3].Source)
	}
	if infos[3].NeedsGCSFuseSidecar {
		t.Error("a user-provided PVC must not request the GCSFuse sidecar")
	}

	opts := &k8s.ManifestOptions{}
	addVolumeOptions(opts, infos)
	if !opts.GCSFuseEnabled {
		t.Error("expected GCSFuseEnabled when the job has GCSFuse volumes")
	}
	if n := strings.Count(opts.VolumesYAML, "name: vol-"); n != 4 {
		t.Errorf("expected 4 distinct pod volumes, got %d:\n%s", n, opts.VolumesYAML)
	}
}

func TestGCSFuseProfile_SidecarAnnotationForProfileOnlyJob(t *testing.T) {
	sm := withCloud(&gkeCloudMounts{})
	infos, _, err := sm.ProcessMounts([]string{"gs://b;/data;profile=training"}, orchestrator.JobDefinition{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	opts := &k8s.ManifestOptions{}
	addVolumeOptions(opts, infos)
	if !opts.GCSFuseEnabled {
		t.Error("GCSFuseEnabled must be true for profile-backed PVC mounts")
	}
}

func TestGCSFuseProfile_SharedGatewayDeduplication(t *testing.T) {
	sm := withCloud(&gkeCloudMounts{})
	mounts := []string{
		"gs://shared/datasets;/data;ro;profile=training;attributes=a=1,b=2",
		"gs://shared/eval;/eval;rw;profile=training;attributes=b=2,a=1",
	}

	infos, manifests, err := sm.ProcessMounts(mounts, orchestrator.JobDefinition{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(manifests) != 1 {
		t.Fatalf("expected the shared gateway manifest to be emitted once, got %d", len(manifests))
	}
	if infos[0].Name != infos[1].Name {
		t.Errorf("expected both mounts to share pod volume %q, got %q", infos[0].Name, infos[1].Name)
	}
	if infos[0].Source != infos[1].Source {
		t.Errorf("expected both mounts to share PVC %q, got %q", infos[0].Source, infos[1].Source)
	}
	if !infos[0].ReadOnly || infos[1].ReadOnly {
		t.Errorf("ReadOnly = %v / %v, want true / false on shared gateway", infos[0].ReadOnly, infos[1].ReadOnly)
	}
	if infos[0].SubPath != "datasets" || infos[1].SubPath != "eval" {
		t.Errorf("subPaths = %q / %q, want datasets / eval", infos[0].SubPath, infos[1].SubPath)
	}

	opts := &k8s.ManifestOptions{}
	addVolumeOptions(opts, infos)
	if n := strings.Count(opts.VolumesYAML, "name: vol-"); n != 1 {
		t.Errorf("expected 1 pod volume for the shared gateway, got %d:\n%s", n, opts.VolumesYAML)
	}
	if n := strings.Count(opts.VolumeMountsYAML, "mountPath:"); n != 2 {
		t.Errorf("expected 2 volumeMounts, got %d:\n%s", n, opts.VolumeMountsYAML)
	}
	if n := strings.Count(opts.VolumeMountsYAML, "readOnly: true"); n != 1 {
		t.Errorf("expected readOnly: true only on the ro volumeMount, got %d:\n%s", n, opts.VolumeMountsYAML)
	}
}

func TestGCSFuseProfile_DivergentOptionsCreateSeparateGateways(t *testing.T) {
	sm := withCloud(&gkeCloudMounts{})
	infos, manifests, err := sm.ProcessMounts([]string{
		"gs://shared/datasets;/data;ro;profile=training;options=implicit-dirs",
		"gs://shared;/eval;ro;profile=training;options=only-dir=eval",
	}, orchestrator.JobDefinition{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(manifests) != 2 || infos[0].Name == infos[1].Name || infos[0].Source == infos[1].Source {
		t.Errorf("divergent options= must not deduplicate: got %d manifests, volumes %q / %q", len(manifests), infos[0].Name, infos[1].Name)
	}
}

func TestGCSFuseProfile_ResolveNamespaceErrors(t *testing.T) {
	errSM := newTestOrchestrator(func(o *GKEOrchestrator) {
		o.client.KubeClient = &k8stest.MockKubeClient{Err: fmt.Errorf("kubeconfig broken")}
	}).newStorageManager()
	if _, _, err := errSM.ProcessMounts([]string{"gs://bkt;/data;profile=training"}, orchestrator.JobDefinition{}); err == nil || !strings.Contains(err.Error(), "failed to resolve namespace for storage gateway") {
		t.Errorf("expected failed to resolve namespace error, got: %v", err)
	}

	emptySM := newTestOrchestrator(func(o *GKEOrchestrator) {
		o.client.KubeClient = &k8stest.MockKubeClient{ExplicitEmpty: true}
	}).newStorageManager()
	if _, _, err := emptySM.ProcessMounts([]string{"gs://bkt;/data;profile=training"}, orchestrator.JobDefinition{}); err == nil || !strings.Contains(err.Error(), "Specify one explicitly with --gke-namespace") {
		t.Errorf("expected empty-namespace --gke-namespace error, got: %v", err)
	}
}

func TestGCSFuseProfile_DifferentProfilesSameBucket(t *testing.T) {
	sm := withCloud(&gkeCloudMounts{})
	mounts := []string{
		"gs://shared/a;/train;ro;profile=training",
		"gs://shared/b;/ckpt;rw;profile=checkpointing",
	}
	infos, manifests, err := sm.ProcessMounts(mounts, orchestrator.JobDefinition{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(manifests) != 2 {
		t.Fatalf("expected 2 gateway manifests, got %d", len(manifests))
	}
	if infos[0].Source == infos[1].Source {
		t.Errorf("different profiles must not share a gateway (%q)", infos[0].Source)
	}
}

func assertFilestoreSharedVolumes(t *testing.T, opts *k8s.ManifestOptions, wantClaim string) {
	t.Helper()
	if got := strings.Count(opts.VolumesYAML, "- name:"); got != 1 {
		t.Errorf("expected 1 Pod volume, got %d:\n%s", got, opts.VolumesYAML)
	}
	if got := strings.Count(opts.VolumeMountsYAML, "mountPath:"); got != 3 {
		t.Errorf("expected 3 Pod volumeMounts, got %d:\n%s", got, opts.VolumeMountsYAML)
	}
	if got := strings.Count(opts.VolumesYAML, "claimName: "+wantClaim); got != 1 {
		t.Errorf("expected the claim to be referenced by exactly 1 Pod volume, got %d:\n%s", got, opts.VolumesYAML)
	}
	if strings.Contains(opts.VolumesYAML, "readOnly") {
		t.Errorf("a PVC-backed Pod volume must not carry readOnly; it would apply to every mount of it:\n%s", opts.VolumesYAML)
	}
	const wantSharedMounts = `                - mountPath: /data
                  name: vol-0
                  readOnly: true
                - mountPath: /data2
                  name: vol-0
                - mountPath: /data3
                  name: vol-0
                  readOnly: true`
	if opts.VolumeMountsYAML != wantSharedMounts {
		t.Errorf("shared-volume volumeMounts changed.\n--- got ---\n%s\n--- want ---\n%s", opts.VolumeMountsYAML, wantSharedMounts)
	}
}

func TestProcessMounts_Filestore_SameInstanceTwoSpellings(t *testing.T) {
	sm := withCloud(&gkeCloudMounts{
		getFilestoreIP: func(ctx context.Context, projectID, location, nameOrIP string, isIP bool) (string, string, int64, error) {
			if nameOrIP == "10.0.0.2" || nameOrIP == "myinstance" {
				return "10.0.0.2", "myinstance", 2048, nil
			}
			return "", "", 0, fmt.Errorf("unexpected query %q", nameOrIP)
		},
	})
	job := orchestrator.JobDefinition{}

	mounts := []string{
		"filestore://10.0.0.2/share;/data",
		"filestore://myinstance/share;/data2;rw",
		"filestore://myinstance/share//;/data3",
	}

	if err := sm.ValidateJobMounts(mounts); err != nil {
		t.Fatalf("unexpected validation error: %v", err)
	}

	infos, manifests, err := sm.ProcessMounts(mounts, job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	const wantClaim = "gcluster-filestore-myinstance-share"
	wantInfos := []k8s.MountInfo{
		{Name: "vol-0", Type: "pvc", Source: wantClaim, MountPath: "/data", ReadOnly: true},
		{Name: "vol-0", Type: "pvc", Source: wantClaim, MountPath: "/data2", ReadOnly: false},
		{Name: "vol-0", Type: "pvc", Source: wantClaim, MountPath: "/data3", ReadOnly: true},
	}
	if !reflect.DeepEqual(infos, wantInfos) {
		t.Fatalf("infos = %+v, want %+v", infos, wantInfos)
	}

	if len(manifests) != 1 {
		t.Fatalf("expected the PVC/PV manifest to be emitted exactly once, got %d manifests:\n%s", len(manifests), strings.Join(manifests, "\n---\n"))
	}
	verifyFilestoreManifest(t, manifests[0], wantClaim, "10.0.0.2", "/share", "2048Gi")

	opts := &k8s.ManifestOptions{}
	addVolumeOptions(opts, infos)
	assertFilestoreSharedVolumes(t, opts, wantClaim)
}

func TestInlineAttributes_RenderedIntoInlineCSIVolume(t *testing.T) {
	sm := newTestOrchestrator().newStorageManager()

	infos, manifests, err := sm.ProcessMounts(
		[]string{"gs://my-bucket;/data;attributes=fileCacheCapacity=100Gi"},
		orchestrator.JobDefinition{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(manifests) != 0 {
		t.Fatalf("expected no additional manifests for an inline mount, got %d:\n%s", len(manifests), strings.Join(manifests, "\n"))
	}
	if got := infos[0].Attributes["fileCacheCapacity"]; got != "100Gi" {
		t.Fatalf("MountInfo.Attributes[fileCacheCapacity] = %q, want 100Gi", got)
	}

	opts := &k8s.ManifestOptions{}
	addVolumeOptions(opts, infos)
	if !strings.Contains(opts.VolumesYAML, "fileCacheCapacity: 100Gi") {
		t.Errorf("expected fileCacheCapacity in the inline volume, got:\n%s", opts.VolumesYAML)
	}
	if !strings.Contains(opts.VolumesYAML, "bucketName: my-bucket") {
		t.Errorf("expected bucketName to survive alongside user attributes, got:\n%s", opts.VolumesYAML)
	}
}

func TestBuildVolumeSpec_AttributesOnlyApplyToInlineGCSFuse(t *testing.T) {
	attrs := map[string]string{"fileCacheCapacity": "100Gi"}

	spec := buildGCSFuseVolumeSpec(k8s.MountInfo{
		Name: "vol-0", Source: "gs://my-bucket", Type: "gcsfuse",
		ReadOnly: true, Options: "implicit-dirs", Attributes: attrs,
	})
	csi, ok := spec["csi"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected a csi volume, got %#v", spec)
	}
	got, ok := csi["volumeAttributes"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected volumeAttributes, got %#v", csi)
	}
	want := map[string]interface{}{
		"bucketName":        "my-bucket",
		"mountOptions":      "implicit-dirs",
		"fileCacheCapacity": "100Gi",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("volumeAttributes = %#v, want %#v", got, want)
	}

	opts := &k8s.ManifestOptions{}
	addVolumeOptions(opts, []k8s.MountInfo{{
		Name: "vol-1", Source: "gcluster-gcsfuse-my-bucket-training", Type: "pvc", Attributes: attrs,
	}})
	if strings.Contains(opts.VolumesYAML, "csi:") || strings.Contains(opts.VolumesYAML, "fileCacheCapacity") {
		t.Errorf("attributes leaked onto a PVC volume:\n%s", opts.VolumesYAML)
	}
	if !strings.Contains(opts.VolumesYAML, "persistentVolumeClaim:") {
		t.Errorf("expected persistentVolumeClaim:\n%s", opts.VolumesYAML)
	}
}

func TestGCSFuseProfile_ExistingGatewayPVCheck(t *testing.T) {
	pvcName := gatewayNameFor(t, profileStorageManager(t.TempDir()), "gs://bkt;/data;profile=training")
	pvName := pvcName + "-default"
	volumeHandle := "bkt:" + pvName

	matchingPVJSON := `{
		"spec": {
			"storageClassName": "gcsfusecsi-training",
			"capacity": {"storage": "5Gi"},
			"csi": {"volumeHandle": "` + volumeHandle + `"}
		},
		"status": {"phase": "Bound"}
	}`
	mismatchedPVJSON := `{
		"spec": {
			"storageClassName": "gcsfusecsi-training",
			"capacity": {"storage": "10Gi"},
			"csi": {"volumeHandle": "` + volumeHandle + `"}
		},
		"status": {"phase": "Bound"}
	}`
	releasedPVJSON := `{
		"spec": {
			"storageClassName": "gcsfusecsi-training",
			"capacity": {"storage": "5Gi"},
			"csi": {"volumeHandle": "` + volumeHandle + `"}
		},
		"status": {"phase": "Released"}
	}`
	managedReleasedPVJSON := `{
		"metadata": {"labels": {"gcluster.google.com/managed-by": "cluster-toolkit"}},
		"spec": {
			"storageClassName": "gcsfusecsi-training",
			"capacity": {"storage": "10Gi"},
			"csi": {"volumeHandle": "` + volumeHandle + `"}
		},
		"status": {"phase": "Released"}
	}`

	terminatingPVJSON := `{
		"metadata": {"deletionTimestamp": "2026-09-24T18:00:00Z", "labels": {"gcluster.google.com/managed-by": "cluster-toolkit"}},
		"spec": {
			"storageClassName": "gcsfusecsi-training",
			"capacity": {"storage": "10Gi"},
			"csi": {"volumeHandle": "` + volumeHandle + `"}
		},
		"status": {"phase": "Bound"}
	}`

	// The mock fails any command it has no response for, so a missing del response makes a delete attempt an error.
	newSM := func(pvJSON string, pvErr error, del, wait, gone []shell.CommandResult) *k8s.StorageManager {
		exec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"kubectl delete pv " + pvName + " --ignore-not-found --wait=true --timeout=60s":           del,
			"kubectl wait --for=delete pv/" + pvName + " --timeout=" + "2m0s":                         wait,
			"kubectl get pv " + pvName + " --ignore-not-found " + k8s.KubectlReadTimeout + " -o name": gone,
		})
		kc := &k8stest.MockKubeClient{
			Namespace: "default",
			Objects:   map[string][]unstructured.Unstructured{},
			GetErrs:   map[string]error{},
		}
		if pvErr != nil {
			kc.GetErrs["persistentvolumes/"+pvName] = pvErr
		} else if strings.TrimSpace(pvJSON) != "" {
			obj := k8stest.UnstructuredFromJSON(t, pvJSON)
			obj.SetName(pvName)
			kc.Objects["persistentvolumes"] = []unstructured.Unstructured{obj}
		}
		g := newTestGKEOrchestrator(exec)
		g.client.KubeClient = kc
		g.client.Namespace = "default"
		return g.newStorageManager()
	}

	forbiddenErr := apierrors.NewForbidden(k8s.PVGVR.GroupResource(), pvName, errors.New(`persistentvolumes "x" is forbidden: User cannot get resource "persistentvolumes"`))
	tests := []struct {
		name       string
		pvJSON     string
		pvErr      error
		del        []shell.CommandResult
		wait       []shell.CommandResult
		gone       []shell.CommandResult
		dryRun     bool
		wantErr    []string // substrings; nil means success
		forbidSubs []string // substrings that must NOT appear in the error
	}{
		{name: "absent PV"},
		{name: "matching Bound PV", pvJSON: matchingPVJSON},
		{name: "mismatched PV", pvJSON: mismatchedPVJSON, wantErr: []string{"already exists with different settings", `namespace "default"`, "kubectl describe pvc " + pvcName + " -n default", "`kubectl delete pvc " + pvcName + " -n default` and `kubectl delete pv " + pvName + "`", "Bucket data is not affected"}, forbidSubs: []string{"&&"}},
		{name: "Terminating PV is waited out, then recreated", pvJSON: terminatingPVJSON, wait: []shell.CommandResult{{}}},
		{name: "Terminating PV that outlives the wait explains pending deletion", pvJSON: terminatingPVJSON, wait: []shell.CommandResult{{ExitCode: 1, Stdout: "Timed out waiting for the condition"}}, gone: []shell.CommandResult{{Stdout: "persistentvolume/" + pvName + "\n"}}, wantErr: []string{"is being deleted", "PVC default/" + pvcName, "kubectl describe pvc " + pvcName + " -n default", "kubectl delete pvc " + pvcName + " -n default --ignore-not-found"}},
		{name: "Terminating PV wait deadline exceeded explains pending deletion", pvJSON: terminatingPVJSON, wait: []shell.CommandResult{{ExitCode: 1, Stderr: "context deadline exceeded"}}, gone: []shell.CommandResult{{Stdout: "persistentvolume/" + pvName + "\n"}}, wantErr: []string{"is being deleted", "PVC default/" + pvcName, "kubectl describe pvc " + pvcName + " -n default", "kubectl delete pvc " + pvcName + " -n default --ignore-not-found"}},
		{name: "Terminating PV wait forbidden with trailing timeout surfaces wait stderr", pvJSON: terminatingPVJSON, wait: []shell.CommandResult{{ExitCode: 1, Stderr: "E0101 reflector.go:1] persistentvolumes \"" + pvName + "\" is forbidden: User cannot watch\nerror: timed out waiting for the condition on persistentvolumes/" + pvName}}, gone: []shell.CommandResult{{Stdout: "persistentvolume/" + pvName + "\n"}}, wantErr: []string{"failed to wait for gateway PV", "is forbidden: User cannot watch"}, forbidSubs: []string{"waiting for PVC"}},
		{name: "Terminating PV wait stream error with trailing timeout surfaces wait stderr", pvJSON: terminatingPVJSON, wait: []shell.CommandResult{{ExitCode: 1, Stderr: "error: An error occurred while waiting for the object to be deleted: internal error\nerror: timed out waiting for the condition on persistentvolumes/" + pvName}}, gone: []shell.CommandResult{{Stdout: "persistentvolume/" + pvName + "\n"}}, wantErr: []string{"failed to wait for gateway PV", "An error occurred while waiting"}, forbidSubs: []string{"waiting for PVC"}},
		{name: "Terminating PV wait non-timeout error surfaces wait stderr", pvJSON: terminatingPVJSON, wait: []shell.CommandResult{{ExitCode: 1, Stderr: "Unable to connect to the server: x509: certificate signed by unknown authority"}}, gone: []shell.CommandResult{{Stdout: "persistentvolume/" + pvName + "\n"}}, wantErr: []string{"failed to wait for gateway PV", "x509: certificate signed by unknown authority"}, forbidSubs: []string{"waiting for PVC"}},
		{name: "Terminating PV wait and follow-up get failure surfaces both errors", pvJSON: terminatingPVJSON, wait: []shell.CommandResult{{ExitCode: 1, Stderr: "timed out"}}, gone: []shell.CommandResult{{ExitCode: 1, Stdout: "forbidden"}}, wantErr: []string{"failed to verify deletion of gateway PV", "timed out", "forbidden"}, forbidSubs: []string{"waiting for PVC"}},
		{name: "Terminating PV already gone when the wait fails", pvJSON: terminatingPVJSON, wait: []shell.CommandResult{{ExitCode: 1, Stderr: "not found"}}, gone: []shell.CommandResult{{}}},
		{name: "unmanaged Released PV is left to the user", pvJSON: releasedPVJSON, wantErr: []string{"already exists in Released state", "will not delete it", "kubectl delete pv " + pvName}},
		{name: "managed Released PV is deleted and recreated", pvJSON: managedReleasedPVJSON, del: []shell.CommandResult{{}}},
		{name: "managed Released PV delete failure", pvJSON: managedReleasedPVJSON, del: []shell.CommandResult{{ExitCode: 1, Stderr: "forbidden"}}, wantErr: []string{"failed to delete stale gateway PV", "forbidden"}},
		{name: "managed Released PV delete failure without stderr surfaces stdout", pvJSON: managedReleasedPVJSON, del: []shell.CommandResult{{ExitCode: 1, Stdout: "webhook denied delete"}}, wantErr: []string{"failed to delete stale gateway PV", "webhook denied delete"}},
		{name: "dry-run skips cluster check", pvJSON: mismatchedPVJSON, dryRun: true},
		{name: "API failure fails fast", pvErr: forbiddenErr, wantErr: []string{"failed to inspect existing gateway PV", "is forbidden"}},
		{name: "malformed PV schema fails fast", pvJSON: `{"spec":{"capacity":"not-a-map"}}`, wantErr: []string{"failed to parse existing gateway PV"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			job := orchestrator.JobDefinition{}
			if tc.dryRun {
				job.DryRunManifest = "out.yaml"
			}
			_, _, err := newSM(tc.pvJSON, tc.pvErr, tc.del, tc.wait, tc.gone).ProcessMounts([]string{"gs://bkt;/data;profile=training"}, job)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			for _, want := range tc.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q missing %q", err, want)
				}
			}
			for _, forbid := range tc.forbidSubs {
				if strings.Contains(err.Error(), forbid) {
					t.Errorf("error %q must not contain %q", err, forbid)
				}
			}
		})
	}
}

func TestGatewayTemplates_ReceiveLabelParams(t *testing.T) {
	t.Run("gcsfuse override can use label params", func(t *testing.T) {
		dir := t.TempDir()
		writeCustomGatewayTemplate(t, dir, `apiVersion: v1
kind: PersistentVolume
metadata:
  name: {{ printf "%q" .PVName }}
  labels:
    {{ printf "%q" .ManagedByLabel }}: {{ printf "%q" .ManagedByValue }}
    {{ printf "%q" .StorageTypeLabel }}: {{ printf "%q" .StorageType }}
`)
		_, manifests, err := profileStorageManager(dir).ProcessMounts([]string{"gs://bkt;/data;profile=training"}, orchestrator.JobDefinition{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		pv := k8stest.FindDoc(t, k8stest.SplitManifestDocs(t, manifests[0]), "PersistentVolume")
		if got := k8stest.NestedString(t, pv, "metadata", "labels", k8s.ManagedByLabel); got != k8s.ManagedByValue {
			t.Errorf("%s = %q, want %q", k8s.ManagedByLabel, got, k8s.ManagedByValue)
		}
		if got := k8stest.NestedString(t, pv, "metadata", "labels", "gcluster.google.com/storage-type"); got != storageTypeGCSFuse {
			t.Errorf("%s = %q, want %q", "gcluster.google.com/storage-type", got, storageTypeGCSFuse)
		}
	})

	t.Run("embedded templates render labels on PV and PVC", func(t *testing.T) {
		_, manifests, err := profileStorageManager(t.TempDir()).ProcessMounts([]string{"gs://bkt;/data;profile=training"}, orchestrator.JobDefinition{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		docs := k8stest.SplitManifestDocs(t, manifests[0])
		for _, kind := range []string{"PersistentVolume", "PersistentVolumeClaim"} {
			if got := k8stest.NestedString(t, k8stest.FindDoc(t, docs, kind), "metadata", "labels", k8s.ManagedByLabel); got != k8s.ManagedByValue {
				t.Errorf("embedded %s %s = %q, want %q", kind, k8s.ManagedByLabel, got, k8s.ManagedByValue)
			}
		}
	})
}

// TestGCSFuseGatewayPVCName_PinnedNames pins exact gateway names for the embedded template: a change here renames
// every existing gateway on upgrade, so it must be deliberate.
func TestGCSFuseGatewayPVCName_PinnedNames(t *testing.T) {
	tests := []struct {
		name  string
		mount string
		want  string
	}{
		{"canonical", "gs://imagenet-dataset;/data;profile=training", "gcluster-gcsfuse-imagenet-dataset-training-c8a67a"},
		{"options", "gs://imagenet-dataset;/data;profile=training;options=implicit-dirs,file-cache:max-size-mb:-1", "gcluster-gcsfuse-imagenet-dataset-training-942248"},
		{"options reordered", "gs://imagenet-dataset;/data;profile=training;options=file-cache:max-size-mb:-1,implicit-dirs", "gcluster-gcsfuse-imagenet-dataset-training-942248"},
		{"attributes", "gs://imagenet-dataset;/data;profile=training;attributes=fileCacheCapacity=50Gi", "gcluster-gcsfuse-imagenet-dataset-training-38b020"},
		{"dotted bucket", "gs://my.dotted.bucket;/data;profile=serving", "gcluster-gcsfuse-my-dotted-bucket-0561d95913-serving-d7aead"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := gatewayNameFor(t, profileStorageManager(t.TempDir()), tc.mount); got != tc.want {
				t.Errorf("gateway name for %q = %q, want %q", tc.mount, got, tc.want)
			}
		})
	}
}

type fakePreflightClient struct {
	number             int64
	numberErr          error
	projectBindings    []iamBinding
	projectBindingsErr error
	bindings           map[string][]iamBinding
	bindingsErr        map[string]error
	locations          map[string]bucketLocation
	locationErr        map[string]error
	roles              map[string][]string
	roleErr            map[string]error
	roleRequests       []string
	numberRequests     []string
	bindingRequests    []string
	locationRequests   []string
	projectIAMRequests []string
}

func (f *fakePreflightClient) projectNumber(_ context.Context, projectID string) (int64, error) {
	f.numberRequests = append(f.numberRequests, projectID)
	if f.numberErr != nil {
		return 0, f.numberErr
	}
	return f.number, nil
}

func (f *fakePreflightClient) projectIAMBindings(_ context.Context, projectID string) ([]iamBinding, error) {
	f.projectIAMRequests = append(f.projectIAMRequests, projectID)
	if f.projectBindingsErr != nil {
		return nil, f.projectBindingsErr
	}
	return f.projectBindings, nil
}

func (f *fakePreflightClient) bucketIAMBindings(_ context.Context, bucket string) ([]iamBinding, error) {
	f.bindingRequests = append(f.bindingRequests, bucket)
	if err, ok := f.bindingsErr[bucket]; ok {
		return nil, err
	}
	return f.bindings[bucket], nil
}

func (f *fakePreflightClient) bucketLocation(_ context.Context, bucket string) (bucketLocation, error) {
	f.locationRequests = append(f.locationRequests, bucket)
	if err, ok := f.locationErr[bucket]; ok {
		return bucketLocation{}, err
	}
	return f.locations[bucket], nil
}

func (f *fakePreflightClient) rolePermissions(_ context.Context, role string) ([]string, error) {
	f.roleRequests = append(f.roleRequests, role)
	if err, ok := f.roleErr[role]; ok {
		return nil, err
	}
	return f.roles[role], nil
}

func newPreflightStorageManager(kc *k8stest.MockKubeClient, client storagePreflightClient) *k8s.StorageManager {
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	if kc != nil {
		orc.client.KubeClient = kc
	}
	orc.preflightClient = client
	return orc.newStorageManager()
}

func storageClassKubeClient(names ...string) *k8stest.MockKubeClient {
	objs := make([]unstructured.Unstructured, 0, len(names))
	for _, n := range names {
		objs = append(objs, testStorageClassObject(n, gcsFuseCSIDriver))
	}
	return &k8stest.MockKubeClient{
		Namespace: "default",
		Objects:   map[string][]unstructured.Unstructured{"storageclasses": objs},
		GetCounts: map[string]int{},
	}
}

func TestCollectProfileMounts(t *testing.T) {
	tests := []struct {
		name   string
		mounts []string
		want   []profileMount
	}{
		{
			name:   "no profile mounts",
			mounts: []string{"gs://bkt;/data", "/host;/local"},
		},
		{
			name:   "training profile",
			mounts: []string{"gs://bkt/sub;/data;ro;profile=training"},
			want: []profileMount{
				{Bucket: "bkt", Profile: "gcsfusecsi-training"},
			},
		},
		{
			name:   "serving profile implies anywhere cache",
			mounts: []string{"gs://bkt;/data;ro;profile=serving"},
			want: []profileMount{
				{Bucket: "bkt", Profile: "gcsfusecsi-serving", UsesAnywhereCache: true},
			},
		},
		{
			name:   "anywhere cache attribute on training profile",
			mounts: []string{"gs://bkt;/data;ro;profile=training;attributes=anywhereCacheZones=us-central1-a,us-central1-b"},
			want: []profileMount{
				{
					Bucket:             "bkt",
					Profile:            "gcsfusecsi-training",
					AnywhereCacheZones: []string{"us-central1-a", "us-central1-b"},
					UsesAnywhereCache:  true,
				},
			},
		},
		{
			name: "duplicate bucket and profile collapsed",
			mounts: []string{
				"gs://bkt/a;/data1;ro;profile=training",
				"gs://bkt/b;/data2;ro;profile=training",
			},
			want: []profileMount{
				{Bucket: "bkt", Profile: "gcsfusecsi-training"},
			},
		},
		{
			name: "same bucket different profiles kept",
			mounts: []string{
				"gs://bkt;/data1;ro;profile=training",
				"gs://bkt;/data2;ro;profile=checkpointing",
			},
			want: []profileMount{
				{Bucket: "bkt", Profile: "gcsfusecsi-training"},
				{Bucket: "bkt", Profile: "gcsfusecsi-checkpointing"},
			},
		},
		{
			name:   "all-zones sentinel names no zone",
			mounts: []string{"gs://bkt;/data;ro;profile=training;attributes=anywhereCacheZones=*"},
			want: []profileMount{
				{Bucket: "bkt", Profile: "gcsfusecsi-training", UsesAnywhereCache: true},
			},
		},
		{
			name:   "none sentinel disables the cache on serving",
			mounts: []string{"gs://bkt;/data;ro;profile=serving;attributes=anywhereCacheZones=none"},
			want: []profileMount{
				{Bucket: "bkt", Profile: "gcsfusecsi-serving"},
			},
		},
		{
			name: "plain mount does not mask a cache-enabled mount on the same bucket and profile",
			mounts: []string{
				"gs://bkt;/data1;ro;profile=training",
				"gs://bkt;/data2;ro;profile=training;attributes=anywhereCacheTTL=1h",
			},
			want: []profileMount{
				{Bucket: "bkt", Profile: "gcsfusecsi-training"},
				{Bucket: "bkt", Profile: "gcsfusecsi-training", UsesAnywhereCache: true},
			},
		},
	}

	orc := newTestOrchestrator()
	sm := orc.newStorageManager()
	cloud := newTestCloud(orc)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _, err := cloud.collectPreflightMounts(sm, tt.mounts)
			if err != nil {
				t.Fatalf("collectPreflightMounts() unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("collectPreflightMounts() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestCollectProfileMountsInvalidMount(t *testing.T) {
	orc := newTestOrchestrator()
	sm := orc.newStorageManager()
	cloud := newTestCloud(orc)
	if _, _, err := cloud.collectPreflightMounts(sm, []string{"gs://bkt;/data;profile=bogus"}); err == nil || !strings.Contains(err.Error(), "unsupported storage profile") {
		t.Fatalf("collectPreflightMounts() = %v, want unsupported storage profile error", err)
	}
	if _, _, err := cloud.collectPreflightMounts(sm, []string{"gs://bkt;/data;options=implicit_dirs"}); err == nil || !strings.Contains(err.Error(), `"implicit-dirs"`) {
		t.Fatalf("collectPreflightMounts() = %v, want implicit-dirs suggestion error", err)
	}
}

func TestValidateStorageClassExists(t *testing.T) {
	tests := []struct {
		name      string
		kc        *k8stest.MockKubeClient
		dryRun    bool
		wantFound bool
		wantErrs  []string
	}{
		{
			name:      "storage class present",
			kc:        storageClassKubeClient("gcsfusecsi-training"),
			wantFound: true,
		},
		{
			name:      "storage class absent",
			kc:        storageClassKubeClient(),
			wantFound: false,
			wantErrs:  []string{k8s.MinGCSFuseProfileGKEVersion, `--mount "nfs://<server>/<export>;<dest>"`},
		},
		{
			name:      "storage class absent on a dry run does not block",
			kc:        storageClassKubeClient(),
			dryRun:    true,
			wantFound: false,
		},
		{
			name: "403 forbidden fails open",
			kc: &k8stest.MockKubeClient{
				Namespace: "default",
				GetErrs:   map[string]error{"storageclasses": apierrors.NewForbidden(k8s.StorageClassGVR.GroupResource(), "gcsfusecsi-training", errors.New("denied"))},
				GetCounts: map[string]int{},
			},
			wantFound: true,
		},
		{
			name: "503 ServiceUnavailable fails fast on live submit",
			kc: &k8stest.MockKubeClient{
				Namespace: "default",
				GetErrs:   map[string]error{"storageclasses": apierrors.NewServiceUnavailable("apiserver busy")},
				GetCounts: map[string]int{},
			},
			wantFound: false,
			wantErrs:  []string{"failed to inspect StorageClass"},
		},
		{
			name: "503 ServiceUnavailable warns and proceeds on dry run",
			kc: &k8stest.MockKubeClient{
				Namespace: "default",
				GetErrs:   map[string]error{"storageclasses": apierrors.NewServiceUnavailable("apiserver busy")},
				GetCounts: map[string]int{},
			},
			dryRun:    true,
			wantFound: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
			orc.client.KubeClient = tt.kc
			orc.preflightClient = &fakePreflightClient{}
			found, err := newTestCloud(orc).validateStorageClassesExist(orc.newStorageManager(), []profileMount{{Profile: "gcsfusecsi-training"}}, tt.dryRun)
			if found != tt.wantFound {
				t.Errorf("validateStorageClassesExist() found = %v, want %v", found, tt.wantFound)
			}
			if (err != nil) != (len(tt.wantErrs) > 0) {
				t.Fatalf("validateStorageClassesExist() error = %v, wantErrs %q", err, tt.wantErrs)
			}
			for _, wantSubstr := range tt.wantErrs {
				if !strings.Contains(err.Error(), wantSubstr) {
					t.Errorf("validateStorageClassesExist() error %q missing %q", err, wantSubstr)
				}
			}
			if tt.kc.GetCounts["storageclasses"] != 1 {
				t.Errorf("expected single StorageClass API read, got %v", tt.kc.GetCounts)
			}
		})
	}
}

func TestRunStorageProfilePreflightDryRunDoesNotBlock(t *testing.T) {
	kc := storageClassKubeClient()
	client := &fakePreflightClient{number: 1234}
	sm := newPreflightStorageManager(kc, client)

	job := orchestrator.JobDefinition{
		ProjectID:       "proj",
		ClusterLocation: "us-central1",
		DryRunManifest:  "manifest.yaml",
		RawMounts:       []string{"gs://bkt;/data;ro;profile=training"},
	}

	if err := sm.RunStorageProfilePreflight(job.RawMounts, job.ProjectID, job.ClusterLocation, job.DryRunManifest != ""); err != nil {
		t.Fatalf("RunStorageProfilePreflight() must not block a dry run, got: %v", err)
	}
	if kc.GetCounts["storageclasses"] != 1 {
		t.Errorf("RunStorageProfilePreflight() StorageClass API reads = %d (%v), want 1", kc.GetCounts["storageclasses"], kc.GetCounts)
	}
	if len(client.numberRequests) != 0 || len(client.bindingRequests) != 0 || len(client.locationRequests) != 0 ||
		len(client.projectIAMRequests) != 0 || len(client.roleRequests) != 0 {
		t.Errorf("RunStorageProfilePreflight() cloud calls = (numbers=%v, bindings=%v, locations=%v, projectIAM=%v, roles=%v), want 0 when StorageClass is absent",
			client.numberRequests, client.bindingRequests, client.locationRequests, client.projectIAMRequests, client.roleRequests)
	}
}

func TestRunStorageProfilePreflight_SkipsCloudCallsWhenOffCloudOrAbsent(t *testing.T) {
	client := &fakePreflightClient{numberErr: fmt.Errorf("cloud API should not be called")}

	smAbsent := newPreflightStorageManager(storageClassKubeClient(), client)
	if err := smAbsent.RunStorageProfilePreflight([]string{"gs://bkt;/data;profile=training"}, "proj", "us-central1", true); err != nil {
		t.Fatalf("RunStorageProfilePreflight() unexpected error: %v", err)
	}

	smOffCloud := newPreflightStorageManager(storageClassKubeClient("gcsfusecsi-training"), client)
	if err := smOffCloud.RunStorageProfilePreflight([]string{"gs://bkt;/data;profile=training"}, "   ", "us-central1", false); err != nil {
		t.Fatalf("RunStorageProfilePreflight() with empty projectID unexpected error: %v", err)
	}
	if len(client.numberRequests) != 0 || len(client.bindingRequests) != 0 || len(client.locationRequests) != 0 {
		t.Errorf("expected 0 cloud preflight calls, got numbers=%v bindings=%v locations=%v", client.numberRequests, client.bindingRequests, client.locationRequests)
	}

	orcClient := &fakePreflightClient{number: 42}
	orcProj := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orcProj.client.KubeClient = storageClassKubeClient("gcsfusecsi-training")
	orcProj.preflightClient = orcClient
	orcProj.projectID = "orc-proj"
	if err := orcProj.newStorageManager().RunStorageProfilePreflight([]string{"gs://bkt;/data;profile=training"}, "", "us-central1", true); err != nil {
		t.Fatalf("RunStorageProfilePreflight() with orchestrator projectID unexpected error: %v", err)
	}
	if len(orcClient.numberRequests) != 1 || orcClient.numberRequests[0] != "orc-proj" {
		t.Errorf("expected projectNumber called for orc-proj, got %v", orcClient.numberRequests)
	}
}

func TestRunStorageProfilePreflightBlocksOnMissingStorageClass(t *testing.T) {
	sm := newPreflightStorageManager(storageClassKubeClient(), &fakePreflightClient{number: 1234})

	job := orchestrator.JobDefinition{
		ProjectID:       "proj",
		ClusterLocation: "us-central1",
		RawMounts:       []string{"gs://bkt;/data;ro;profile=training"},
	}

	err := sm.RunStorageProfilePreflight(job.RawMounts, job.ProjectID, job.ClusterLocation, job.DryRunManifest != "")
	if err == nil {
		t.Fatal("RunStorageProfilePreflight() expected an error when the StorageClass is missing")
	}
	if !strings.Contains(err.Error(), gcsFuseProfileSelector) {
		t.Errorf("error %q should point at the StorageClass discovery selector", err)
	}
}

func TestRunStorageProfilePreflightChecksEachBucketOnce(t *testing.T) {
	client := &fakePreflightClient{number: 42}
	sm := newPreflightStorageManager(storageClassKubeClient("gcsfusecsi-training", "gcsfusecsi-checkpointing"), client)

	job := orchestrator.JobDefinition{
		ProjectID:       "proj",
		ClusterLocation: "us-central1",
		RawMounts: []string{
			"gs://bkt;/data1;ro;profile=training",
			"gs://bkt;/data2;ro;profile=checkpointing",
		},
	}

	if err := sm.RunStorageProfilePreflight(job.RawMounts, job.ProjectID, job.ClusterLocation, job.DryRunManifest != ""); err != nil {
		t.Fatalf("RunStorageProfilePreflight() unexpected error: %v", err)
	}
	if !reflect.DeepEqual(client.bindingRequests, []string{"bkt"}) {
		t.Errorf("bucketIAMBindings calls = %v, want exactly one call for \"bkt\"", client.bindingRequests)
	}
	if !reflect.DeepEqual(client.locationRequests, []string{"bkt"}) {
		t.Errorf("bucketLocation calls = %v, want exactly one call for \"bkt\"", client.locationRequests)
	}
}

func TestRunStorageProfilePreflightNoProfileMountsSkipsCluster(t *testing.T) {
	kc := storageClassKubeClient()
	kc.ListCounts = map[string]int{}
	sm := newPreflightStorageManager(kc, &fakePreflightClient{numberErr: fmt.Errorf("should not be called")})

	job := orchestrator.JobDefinition{
		ProjectID: "proj",
		RawMounts: []string{"gs://bkt;/data", "/host;/local"},
	}

	if err := sm.RunStorageProfilePreflight(job.RawMounts, job.ProjectID, job.ClusterLocation, job.DryRunManifest != ""); err != nil {
		t.Fatalf("RunStorageProfilePreflight() unexpected error: %v", err)
	}
	if len(kc.GetCounts) != 0 || len(kc.ListCounts) != 0 {
		t.Errorf("expected 0 cluster API calls without profile mounts, got gets=%v lists=%v", kc.GetCounts, kc.ListCounts)
	}
}

func TestRunStorageProfilePreflightFailsOpenOnIAMErrors(t *testing.T) {
	client := &fakePreflightClient{
		numberErr:   fmt.Errorf("permission denied"),
		locationErr: map[string]error{"bkt": fmt.Errorf("permission denied")},
	}
	sm := newPreflightStorageManager(storageClassKubeClient("gcsfusecsi-serving"), client)

	job := orchestrator.JobDefinition{
		ProjectID:       "proj",
		ClusterLocation: "us-central1-a",
		RawMounts:       []string{"gs://bkt;/data;ro;profile=serving"},
	}

	if err := sm.RunStorageProfilePreflight(job.RawMounts, job.ProjectID, job.ClusterLocation, job.DryRunManifest != ""); err != nil {
		t.Fatalf("RunStorageProfilePreflight() must never block on IAM failures, got: %v", err)
	}
}

func TestRunStorageProfilePreflightBucketRegionMismatch(t *testing.T) {
	tests := []struct {
		name      string
		mount     string
		dryRun    bool
		wantBlock bool
	}{
		{name: "serving profile blocks", mount: "gs://bkt;/data;ro;profile=serving", wantBlock: true},
		{name: "serving profile with Rapid Cache off still blocks", mount: "gs://bkt;/data;ro;profile=serving;attributes=anywhereCacheZones=none", wantBlock: true},
		{name: "rapid cache on another profile blocks", mount: "gs://bkt;/data;ro;profile=training;attributes=anywhereCacheZones=us-central1-a", wantBlock: true},
		{name: "serving profile only warns on a dry run", mount: "gs://bkt;/data;ro;profile=serving", dryRun: true},
		{name: "training without Rapid Cache only warns", mount: "gs://bkt;/data;ro;profile=training"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			kc := storageClassKubeClient("gcsfusecsi-serving", "gcsfusecsi-training", "gcsfusecsi-checkpointing")
			client := &fakePreflightClient{
				number:    42,
				locations: map[string]bucketLocation{"bkt": {Location: "US-EAST1", LocationType: "region"}},
			}
			job := orchestrator.JobDefinition{ProjectID: "proj", ClusterLocation: "us-central1-a", RawMounts: []string{tc.mount}}
			if tc.dryRun {
				job.DryRunManifest = "manifest.yaml"
			}
			err := newPreflightStorageManager(kc, client).RunStorageProfilePreflight(job.RawMounts, job.ProjectID, job.ClusterLocation, job.DryRunManifest != "")
			if tc.wantBlock && (err == nil || !strings.Contains(err.Error(), "same region")) {
				t.Fatalf("RunStorageProfilePreflight() = %v, want a blocking co-location error", err)
			}
			if !tc.wantBlock && err != nil {
				t.Fatalf("RunStorageProfilePreflight() = %v, want only a warning", err)
			}
		})
	}
}

func TestCollectProfileMountsSplitsSubPath(t *testing.T) {
	orc := newTestOrchestrator()
	sm := orc.newStorageManager()
	cloud := newTestCloud(orc)
	got, _, err := cloud.collectPreflightMounts(sm, []string{"gs://bkt/sub/dir;/data;ro;profile=serving", "gs://bkt;/other;ro;profile=serving"})
	if err != nil {
		t.Fatalf("collectPreflightMounts() unexpected error: %v", err)
	}
	if len(got) != 1 || got[0].Bucket != "bkt" {
		t.Errorf("collectPreflightMounts() = %+v, want one mount on bucket %q (the subpath is not part of the bucket)", got, "bkt")
	}
}

func TestGrantedAgentPermissions(t *testing.T) {
	const agent = "service-42@container-engine-robot.iam.gserviceaccount.com"
	customRole := "projects/proj/roles/gke.gcsfuse.profileUser"

	tests := []struct {
		name         string
		bindings     []iamBinding
		roles        map[string][]string
		roleErr      map[string]error
		want         []string
		wantRequests []string
	}{
		{
			name:     "storage admin grants everything",
			bindings: []iamBinding{{Role: "roles/storage.admin", Members: []string{"serviceAccount:" + agent}}},
			want:     append(append([]string{}, gcsFuseProfileBasePermissions...), gcsFuseAnywhereCachePermissions...),
		},
		{
			name:     "binding for a different member ignored",
			bindings: []iamBinding{{Role: "roles/storage.admin", Members: []string{"user:someone@example.com"}}},
		},
		{
			name:         "custom role permissions are expanded",
			bindings:     []iamBinding{{Role: customRole, Members: []string{"serviceAccount:" + agent}}},
			roles:        map[string][]string{customRole: {"storage.buckets.get", "storage.objects.list"}},
			want:         []string{"storage.buckets.get", "storage.objects.list"},
			wantRequests: []string{customRole},
		},
		{
			name:         "unreadable custom role contributes nothing",
			bindings:     []iamBinding{{Role: customRole, Members: []string{"serviceAccount:" + agent}}},
			roleErr:      map[string]error{customRole: fmt.Errorf("permission denied")},
			wantRequests: []string{customRole},
		},
		{
			name:     "legacy bucket reader grants the base permissions without an API call",
			bindings: []iamBinding{{Role: "roles/storage.legacyBucketReader", Members: []string{"serviceAccount:" + agent}}},
			want:     gcsFuseProfileBasePermissions,
		},
		{
			name:         "object viewer is credited only with what it grants",
			bindings:     []iamBinding{{Role: "roles/storage.objectViewer", Members: []string{"serviceAccount:" + agent}}},
			roles:        map[string][]string{"roles/storage.objectViewer": {"storage.objects.get", "storage.objects.list"}},
			want:         []string{"storage.objects.get", "storage.objects.list"},
			wantRequests: []string{"roles/storage.objectViewer"},
		},
		{
			name: "permissions from several roles are unioned",
			bindings: []iamBinding{
				{Role: "roles/storage.objectViewer", Members: []string{"serviceAccount:" + agent}},
				{Role: "roles/storage.legacyBucketReader", Members: []string{"serviceAccount:" + agent}},
			},
			roles:        map[string][]string{"roles/storage.objectViewer": {"storage.objects.get", "storage.objects.list"}},
			want:         []string{"storage.objects.get", "storage.objects.list", "storage.buckets.get"},
			wantRequests: []string{"roles/storage.objectViewer"},
		},
		{
			name: "a role bound twice is resolved once",
			bindings: []iamBinding{
				{Role: customRole, Members: []string{"serviceAccount:" + agent}},
				{Role: customRole, Members: []string{"serviceAccount:" + agent}},
			},
			roles:        map[string][]string{customRole: {"storage.buckets.get"}},
			want:         []string{"storage.buckets.get"},
			wantRequests: []string{customRole},
		},
		{
			name:     "member match is case insensitive",
			bindings: []iamBinding{{Role: "roles/storage.admin", Members: []string{"serviceaccount:SERVICE-42@container-engine-robot.iam.gserviceaccount.com"}}},
			want:     append(append([]string{}, gcsFuseProfileBasePermissions...), gcsFuseAnywhereCachePermissions...),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakePreflightClient{roles: tt.roles, roleErr: tt.roleErr}
			got := grantedAgentPermissions(context.Background(), &roleResolver{client: client}, tt.bindings, agent)
			if len(got) != len(tt.want) {
				t.Fatalf("grantedAgentPermissions() = %v, want %v", got, tt.want)
			}
			for _, p := range tt.want {
				if !got[p] {
					t.Errorf("grantedAgentPermissions() missing %q, got %v", p, got)
				}
			}
			if !reflect.DeepEqual(client.roleRequests, tt.wantRequests) {
				t.Errorf("rolePermissions calls = %v, want %v", client.roleRequests, tt.wantRequests)
			}
		})
	}
}

func TestRequiredProfilePermissions(t *testing.T) {
	base := requiredProfilePermissions(false)
	if len(base) != len(gcsFuseProfileBasePermissions) {
		t.Errorf("requiredProfilePermissions(false) = %v, want only the base permissions", base)
	}
	withCache := requiredProfilePermissions(true)
	if len(withCache) != len(gcsFuseProfileBasePermissions)+len(gcsFuseAnywhereCachePermissions) {
		t.Errorf("requiredProfilePermissions(true) = %v, want base plus Anywhere Cache permissions", withCache)
	}
	for i := 1; i < len(withCache); i++ {
		if withCache[i-1] > withCache[i] {
			t.Fatalf("requiredProfilePermissions(true) = %v, want sorted output", withCache)
		}
	}
}

func TestMissingPermissions(t *testing.T) {
	granted := map[string]bool{"storage.buckets.get": true}
	got := missingPermissions([]string{"storage.buckets.get", "storage.objects.list"}, granted)
	if !reflect.DeepEqual(got, []string{"storage.objects.list"}) {
		t.Errorf("missingPermissions() = %v, want [storage.objects.list]", got)
	}
	if got := missingPermissions([]string{"storage.buckets.get"}, granted); got != nil {
		t.Errorf("missingPermissions() = %v, want nil", got)
	}
}

func TestNormalizeToRegion(t *testing.T) {
	tests := map[string]string{
		"us-central1-a":               "us-central1",
		"us-central1":                 "us-central1",
		"US-CENTRAL1-A":               "us-central1",
		"northamerica-northeast1-b":   "northamerica-northeast1",
		"northamerica-northeast1":     "northamerica-northeast1",
		"europe-west4-a":              "europe-west4",
		"u-france-east1":              "u-france-east1",
		"u-france-east1-a":            "u-france-east1",
		"us-central1-ai1a":            "us-central1",
		" EUROPE-WEST4-AI1A ":         "europe-west4",
		"":                            "",
		"not-a-zone-or-region-at-all": "not-a-zone-or-region-at-all",
	}
	for in, want := range tests {
		if got := normalizeToRegion(in); got != want {
			t.Errorf("normalizeToRegion(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCacheRegions(t *testing.T) {
	tests := []struct {
		name            string
		clusterLocation string
		zones           []string
		want            []string
	}{
		{name: "falls back to cluster region", clusterLocation: "us-central1-a", want: []string{"us-central1"}},
		{name: "regional cluster location", clusterLocation: "us-central1", want: []string{"us-central1"}},
		{name: "empty cluster location", clusterLocation: ""},
		{
			name:            "zones override the cluster region and are de-duplicated",
			clusterLocation: "us-central1",
			zones:           []string{"europe-west4-a", "europe-west4-b", "asia-east1-a"},
			want:            []string{"europe-west4", "asia-east1"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := cacheRegions(tt.clusterLocation, tt.zones); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("cacheRegions() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRegionWithinBucketLocation(t *testing.T) {
	tests := []struct {
		name   string
		region string
		loc    bucketLocation
		want   bool
	}{
		{name: "regional match", region: "us-central1", loc: bucketLocation{Location: "US-CENTRAL1", LocationType: "region"}, want: true},
		{name: "regional mismatch", region: "us-east1", loc: bucketLocation{Location: "US-CENTRAL1", LocationType: "region"}},
		{name: "US multi-region accepts us region", region: "us-central1", loc: bucketLocation{Location: "US", LocationType: "multi-region"}, want: true},
		{name: "US multi-region rejects northamerica region", region: "northamerica-northeast1", loc: bucketLocation{Location: "US", LocationType: "multi-region"}},
		{name: "US multi-region rejects europe region", region: "europe-west4", loc: bucketLocation{Location: "US", LocationType: "multi-region"}},
		{name: "EU multi-region accepts europe region", region: "europe-west4", loc: bucketLocation{Location: "EU", LocationType: "multi-region"}, want: true},
		{name: "EU multi-region rejects us region", region: "us-central1", loc: bucketLocation{Location: "EU", LocationType: "multi-region"}},
		{name: "ASIA multi-region accepts asia region", region: "asia-east1", loc: bucketLocation{Location: "ASIA", LocationType: "multi-region"}, want: true},
		{
			name:   "custom dual-region accepts member region",
			region: "us-east1",
			loc:    bucketLocation{Location: "US-CENTRAL1+US-EAST1", LocationType: "dual-region", DataLocations: []string{"US-CENTRAL1", "US-EAST1"}},
			want:   true,
		},
		{
			name:   "custom dual-region rejects outside region",
			region: "europe-west4",
			loc:    bucketLocation{Location: "US-CENTRAL1+US-EAST1", LocationType: "dual-region", DataLocations: []string{"US-CENTRAL1", "US-EAST1"}},
		},
		{name: "predefined dual-region is not evaluated", region: "europe-west4", loc: bucketLocation{Location: "NAM4", LocationType: "dual-region"}, want: true},
		{name: "unknown multi-region is not evaluated", region: "us-central1", loc: bucketLocation{Location: "EUR", LocationType: "multi-region"}, want: true},
		{name: "unknown location is not evaluated", region: "us-central1", loc: bucketLocation{Location: "SOMETHING-NEW"}, want: true},
		{name: "empty bucket location is not evaluated", region: "us-central1", want: true},
		{name: "empty region is not evaluated", loc: bucketLocation{Location: "US-CENTRAL1"}, want: true},
		{name: "regional mismatch without location type", region: "us-east1", loc: bucketLocation{Location: "US-CENTRAL1"}},
		{name: "sovereign regional match without location type", region: "u-france-east1", loc: bucketLocation{Location: "U-FRANCE-EAST1"}, want: true},
		{name: "sovereign regional mismatch without location type", region: "europe-west4", loc: bucketLocation{Location: "U-FRANCE-EAST1"}},
		{name: "predefined dual-region without location type is not evaluated", region: "europe-west4", loc: bucketLocation{Location: "NAM4"}, want: true},
		{name: "ASIA1 dual-region without location type is not evaluated", region: "us-central1", loc: bucketLocation{Location: "ASIA1"}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := regionWithinBucketLocation(tt.region, tt.loc); got != tt.want {
				t.Errorf("regionWithinBucketLocation(%q, %+v) = %v, want %v", tt.region, tt.loc, got, tt.want)
			}
		})
	}
}

func TestUsesAnywhereCache(t *testing.T) {
	tests := []struct {
		name string
		pm   k8s.ParsedMount
		want bool
	}{
		{name: "training without attributes", pm: k8s.ParsedMount{Profile: "gcsfusecsi-training"}},
		{name: "serving", pm: k8s.ParsedMount{Profile: "gcsfusecsi-serving"}, want: true},
		{
			name: "training with anywhere cache ttl",
			pm:   k8s.ParsedMount{Profile: "gcsfusecsi-training", Attributes: map[string]string{"anywhereCacheTTL": "86400s"}},
			want: true,
		},
		{
			name: "training with unrelated attribute",
			pm:   k8s.ParsedMount{Profile: "gcsfusecsi-training", Attributes: map[string]string{"bucketScanTimeout": "10s"}},
		},
		{
			name: "serving with zones disabled",
			pm:   k8s.ParsedMount{Profile: "gcsfusecsi-serving", Attributes: map[string]string{"anywhereCacheZones": "none"}},
		},
		{
			name: "serving with zones disabled case insensitively",
			pm:   k8s.ParsedMount{Profile: "gcsfusecsi-serving", Attributes: map[string]string{"anywhereCacheZones": " None "}},
		},
		{
			name: "serving with all zones",
			pm:   k8s.ParsedMount{Profile: "gcsfusecsi-serving", Attributes: map[string]string{"anywhereCacheZones": "*"}},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := usesAnywhereCache(tt.pm); got != tt.want {
				t.Errorf("usesAnywhereCache() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSplitAnywhereCacheZones(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{
		{in: ""},
		{in: "us-central1-a", want: []string{"us-central1-a"}},
		{in: " us-central1-a , US-CENTRAL1-B ", want: []string{"us-central1-a", "us-central1-b"}},
		{in: ",,"},
		{in: "*"},
		{in: "none"},
		{in: "NONE"},
		{in: "*,us-central1-a", want: []string{"us-central1-a"}},
	}
	for _, tt := range tests {
		if got := splitAnywhereCacheZones(tt.in); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("splitAnywhereCacheZones(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

func TestGKEServiceAgentEmail(t *testing.T) {
	got, err := gkeServiceAgentEmail(context.Background(), &fakePreflightClient{number: 123456789}, "proj")
	if err != nil {
		t.Fatalf("gkeServiceAgentEmail() unexpected error: %v", err)
	}
	want := "service-123456789@container-engine-robot.iam.gserviceaccount.com"
	if got != want {
		t.Errorf("gkeServiceAgentEmail() = %q, want %q", got, want)
	}

	if _, err := gkeServiceAgentEmail(context.Background(), &fakePreflightClient{numberErr: fmt.Errorf("denied")}, "proj"); err == nil {
		t.Error("gkeServiceAgentEmail() expected an error when the project number cannot be read")
	}
}

func TestWarnOnMissingBucketIAMQueriesCustomRoleOnce(t *testing.T) {
	const agent = "service-42@container-engine-robot.iam.gserviceaccount.com"
	customRole := "projects/proj/roles/gke.gcsfuse.profileUser"

	client := &fakePreflightClient{
		bindings: map[string][]iamBinding{
			"bkt": {{Role: customRole, Members: []string{"serviceAccount:" + agent}}},
		},
		roles: map[string][]string{customRole: append(append([]string{}, gcsFuseProfileBasePermissions...), gcsFuseAnywhereCachePermissions...)},
	}

	resolve := &roleResolver{client: client}
	if msg := bucketIAMWarning(context.Background(), client, resolve, agent, "bkt", requiredProfilePermissions(true), lazyProjectGrants(context.Background(), client, resolve, "proj", agent)); msg != "" {
		t.Errorf("unexpected warning: %s", msg)
	}

	if !reflect.DeepEqual(client.roleRequests, []string{customRole}) {
		t.Errorf("rolePermissions calls = %v, want exactly one call for %q", client.roleRequests, customRole)
	}
	if len(client.projectIAMRequests) != 0 {
		t.Errorf("projectIAMBindings calls = %v, want none when the bucket policy already grants everything", client.projectIAMRequests)
	}
}

func TestDocumentedIAMSetups(t *testing.T) {
	const agent = "service-42@container-engine-robot.iam.gserviceaccount.com"
	const customRole = "projects/proj/roles/gke.gcsfuse.profileUser"
	customRolePermissions := map[string][]string{customRole: gcsFuseProfileAllPermissions}

	tests := []struct {
		name            string
		bucketBindings  []iamBinding
		projectBindings []iamBinding
		roles           map[string][]string
		usesCache       bool
		wantMissing     []string
	}{
		{
			name:           "option A custom role bound on the bucket",
			bucketBindings: []iamBinding{{Role: customRole, Members: []string{"serviceAccount:" + agent}}},
			roles:          customRolePermissions,
			usesCache:      true,
		},
		{
			name:            "option A custom role bound on the project",
			projectBindings: []iamBinding{{Role: customRole, Members: []string{"serviceAccount:" + agent}}},
			roles:           customRolePermissions,
			usesCache:       true,
		},
		{
			name:           "option B legacy bucket reader on a training mount",
			bucketBindings: []iamBinding{{Role: "roles/storage.legacyBucketReader", Members: []string{"serviceAccount:" + agent}}},
		},
		{
			name:           "option B legacy bucket reader on a serving mount",
			bucketBindings: []iamBinding{{Role: "roles/storage.legacyBucketReader", Members: []string{"serviceAccount:" + agent}}},
			usesCache:      true,
			wantMissing:    gcsFuseAnywhereCachePermissions,
		},
		{
			name:           "object viewer alone leaves the bucket permission missing",
			bucketBindings: []iamBinding{{Role: "roles/storage.objectViewer", Members: []string{"serviceAccount:" + agent}}},
			roles:          map[string][]string{"roles/storage.objectViewer": {"storage.objects.get", "storage.objects.list"}},
			wantMissing:    []string{"storage.buckets.get"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakePreflightClient{
				number:          42,
				bindings:        map[string][]iamBinding{"bkt": tt.bucketBindings},
				projectBindings: tt.projectBindings,
				roles:           tt.roles,
			}
			required := requiredProfilePermissions(tt.usesCache)
			resolve := &roleResolver{client: client}
			got, err, _ := bucketIAMShortfall(context.Background(), client, resolve, agent, "bkt", required,
				lazyProjectGrants(context.Background(), client, resolve, "proj", agent))
			if err != nil {
				t.Fatalf("bucketIAMShortfall() unexpected error: %v", err)
			}
			assertSamePermissions(t, "bucketIAMShortfall()", got, tt.wantMissing)

			warnResolve := &roleResolver{client: client}
			msg := bucketIAMWarning(context.Background(), client, warnResolve, agent, "bkt", required,
				lazyProjectGrants(context.Background(), client, warnResolve, "proj", agent))
			if len(tt.wantMissing) == 0 {
				if msg != "" {
					t.Fatalf("bucketIAMWarning() = %q, want the pre-flight to stay silent", msg)
				}
				return
			}
			if msg == "" {
				t.Fatalf("bucketIAMWarning() stayed silent, want a warning naming %v", tt.wantMissing)
			}
			for _, p := range tt.wantMissing {
				if !strings.Contains(msg, p) {
					t.Errorf("bucketIAMWarning() = %q, want it to name the missing permission %q", msg, p)
				}
			}
			for _, p := range required {
				if !slices.Contains(tt.wantMissing, p) && strings.Contains(msg, p) {
					t.Errorf("bucketIAMWarning() = %q, must not name %q, which the agent holds", msg, p)
				}
			}
		})
	}
}

func assertSamePermissions(t *testing.T, label string, got, want []string) {
	t.Helper()
	gotSorted := append([]string{}, got...)
	wantSorted := append([]string{}, want...)
	sort.Strings(gotSorted)
	sort.Strings(wantSorted)
	if !reflect.DeepEqual(gotSorted, wantSorted) {
		t.Fatalf("%s = %v, want %v", label, gotSorted, wantSorted)
	}
}

func TestUnreadableRoleStaysSilentOnASatisfiedBucket(t *testing.T) {
	const agent = "service-42@container-engine-robot.iam.gserviceaccount.com"
	client := &fakePreflightClient{
		number: 42,
		bindings: map[string][]iamBinding{"bkt": {
			{Role: "roles/storage.admin", Members: []string{"serviceAccount:" + agent}},
			{Role: "roles/pubsub.publisher", Members: []string{"serviceAccount:" + agent}},
		}},
		roleErr: map[string]error{"roles/pubsub.publisher": fmt.Errorf("permission denied")},
	}

	resolve := &roleResolver{client: client}
	msg := bucketIAMWarning(context.Background(), client, resolve, agent, "bkt", requiredProfilePermissions(true),
		lazyProjectGrants(context.Background(), client, resolve, "proj", agent))
	if msg != "" {
		t.Fatalf("bucketIAMWarning() = %q, want silence on a bucket that grants everything", msg)
	}
	if got := slices.Sorted(maps.Keys(resolve.unreadable)); !reflect.DeepEqual(got, []string{"roles/pubsub.publisher"}) {
		t.Errorf("unreadable roles = %v, want the failure to be recorded for later reporting", got)
	}
}

func TestUnreadableRoleIsReportedWhenTheBucketFallsShort(t *testing.T) {
	const agent = "service-42@container-engine-robot.iam.gserviceaccount.com"
	customRole := "projects/proj/roles/gke.gcsfuse.profileUser"
	client := &fakePreflightClient{
		number:   42,
		bindings: map[string][]iamBinding{"bkt": {{Role: customRole, Members: []string{"serviceAccount:" + agent}}}},
		roleErr:  map[string]error{customRole: fmt.Errorf("permission denied")},
	}

	resolve := &roleResolver{client: client}
	msg := bucketIAMWarning(context.Background(), client, resolve, agent, "bkt", requiredProfilePermissions(false),
		lazyProjectGrants(context.Background(), client, resolve, "proj", agent))
	if !strings.Contains(msg, customRole) {
		t.Errorf("bucketIAMWarning() = %q, want it to name the role it could not read", msg)
	}
}

func TestProjectLevelGrantSatisfiesBucketCheck(t *testing.T) {
	const agent = "service-42@container-engine-robot.iam.gserviceaccount.com"
	customRole := "projects/proj/roles/gke.gcsfuse.profileUser"

	client := &fakePreflightClient{
		number:          42,
		projectBindings: []iamBinding{{Role: customRole, Members: []string{"serviceAccount:" + agent}}},
		roles:           map[string][]string{customRole: append(append([]string{}, gcsFuseProfileBasePermissions...), gcsFuseAnywhereCachePermissions...)},
		bindings:        map[string][]iamBinding{"bkt": nil},
	}

	grants := lazyProjectGrants(context.Background(), client, &roleResolver{client: client}, "proj", agent)
	gotGrants, err := grants()
	if err != nil {
		t.Fatalf("lazyProjectGrants() unexpected error: %v", err)
	}
	if missing := missingPermissions(requiredProfilePermissions(true), gotGrants); len(missing) != 0 {
		t.Errorf("lazyProjectGrants() left %v missing, want none", missing)
	}
	_, _ = grants()
	if !reflect.DeepEqual(client.projectIAMRequests, []string{"proj"}) {
		t.Errorf("projectIAMBindings calls = %v, want exactly one memoized call for \"proj\"", client.projectIAMRequests)
	}
}

func TestProjectLevelGrantsFailOpen(t *testing.T) {
	snap, restore := logging.CaptureForTesting(t)
	defer restore()

	client := &fakePreflightClient{projectBindingsErr: fmt.Errorf("permission denied")}
	grants := lazyProjectGrants(context.Background(), client, &roleResolver{client: client}, "proj", "agent@example.com")
	if got, err := grants(); len(got) != 0 || err == nil {
		t.Errorf("lazyProjectGrants() = (%v, %v), want empty map and non-nil error when the policy cannot be read", got, err)
	}
	restore()
	_, warnOut := snap()
	if !strings.Contains(warnOut, "could not read project IAM policy") {
		t.Errorf("expected project IAM policy warning, got:\n%s", warnOut)
	}
}

func TestBucketIAMWarning_ProjectIAMUnreadable(t *testing.T) {
	const agent = "service-42@container-engine-robot.iam.gserviceaccount.com"
	client := &fakePreflightClient{
		number:             42,
		bindings:           map[string][]iamBinding{"bkt": nil},
		projectBindingsErr: fmt.Errorf("resourcemanager 403"),
	}
	resolve := &roleResolver{client: client}
	msg := bucketIAMWarning(context.Background(), client, resolve, agent, "bkt", requiredProfilePermissions(false),
		lazyProjectGrants(context.Background(), client, resolve, "proj", agent))
	if msg == "" {
		t.Fatalf("bucketIAMWarning() stayed silent, want qualified warning")
	}
	if strings.Contains(msg, "reads bucket-level and project-level bindings only") {
		t.Errorf("bucketIAMWarning() falsely claimed project-level bindings were read:\n%s", msg)
	}
	for _, want := range []string{"Project-level IAM bindings could not be read", "resourcemanager 403", "bucket-level bindings only"} {
		if !strings.Contains(msg, want) {
			t.Errorf("bucketIAMWarning() = %q, want substring %q", msg, want)
		}
	}

	t.Run("bucket IAM unreadable surfaces manual verification warning", func(t *testing.T) {
		bktErrClient := &fakePreflightClient{
			number:      42,
			bindingsErr: map[string]error{"bkt": fmt.Errorf("storage 403")},
		}
		bktResolve := &roleResolver{client: bktErrClient}
		got := bucketIAMWarning(context.Background(), bktErrClient, bktResolve, agent, "bkt", requiredProfilePermissions(false),
			lazyProjectGrants(context.Background(), bktErrClient, bktResolve, "proj", agent))
		for _, want := range []string{"Could not read the IAM policy of bucket gs://bkt", "storage 403"} {
			if !strings.Contains(got, want) {
				t.Errorf("bucketIAMWarning(bucketErr) = %q, want substring %q", got, want)
			}
		}
	})
}

func TestWarnOnMissingIAMQueriesEachBucketOnce(t *testing.T) {
	const agent = "service-42@container-engine-robot.iam.gserviceaccount.com"
	client := &fakePreflightClient{
		number:   42,
		bindings: map[string][]iamBinding{"bkt": {{Role: "roles/storage.admin", Members: []string{"serviceAccount:" + agent}}}},
	}

	warnOnMissingIAM(context.Background(), client, "proj", agent, []profileMount{
		{Bucket: "bkt", Profile: "gcsfusecsi-training"},
		{Bucket: "bkt", Profile: "gcsfusecsi-serving", UsesAnywhereCache: true},
	})

	if !reflect.DeepEqual(client.bindingRequests, []string{"bkt"}) {
		t.Errorf("bucketIAMBindings calls = %v, want exactly one call for \"bkt\"", client.bindingRequests)
	}
}

func TestWarnOnMissingIAMFallsBackToProjectPolicy(t *testing.T) {
	const agent = "service-42@container-engine-robot.iam.gserviceaccount.com"
	client := &fakePreflightClient{
		number:          42,
		projectBindings: []iamBinding{{Role: "roles/storage.admin", Members: []string{"serviceAccount:" + agent}}},
		bindings:        map[string][]iamBinding{"b1": nil, "b2": nil},
	}

	warnOnMissingIAM(context.Background(), client, "proj", agent, []profileMount{
		{Bucket: "b1", Profile: "gcsfusecsi-training"},
		{Bucket: "b2", Profile: "gcsfusecsi-serving", UsesAnywhereCache: true},
	})

	if !reflect.DeepEqual(client.projectIAMRequests, []string{"proj"}) {
		t.Errorf("projectIAMBindings calls = %v, want exactly one memoized call for \"proj\"", client.projectIAMRequests)
	}
}

func TestBucketCacheUse(t *testing.T) {
	order, needsCache := bucketCacheUse([]profileMount{
		{Bucket: "b1", Profile: "gcsfusecsi-training"},
		{Bucket: "b2", Profile: "gcsfusecsi-serving", UsesAnywhereCache: true},
		{Bucket: "b1", Profile: "gcsfusecsi-serving", UsesAnywhereCache: true},
	})
	if !reflect.DeepEqual(order, []string{"b1", "b2"}) {
		t.Errorf("bucketCacheUse() order = %v, want [b1 b2]", order)
	}
	if !needsCache["b1"] || !needsCache["b2"] {
		t.Errorf("bucketCacheUse() needsCache = %v, want both buckets flagged", needsCache)
	}
}

func newFakeGCPPreflightClient(t *testing.T, handler http.HandlerFunc) (*gcpPreflightClient, func() []string) {
	t.Helper()
	t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")

	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.RequestURI())
		w.Header().Set("Content-Type", "application/json")
		handler(w, r)
	}))
	t.Cleanup(srv.Close)

	ctx := context.Background()
	clientOpts := []option.ClientOption{
		option.WithoutAuthentication(),
		option.WithHTTPClient(srv.Client()),
	}
	storageSvc, err := gcs.NewService(ctx, append(clientOpts, option.WithEndpoint(srv.URL+"/storage/v1/"))...)
	if err != nil {
		t.Fatalf("failed to build Cloud Storage test client: %v", err)
	}
	iamSvc, err := iamapi.NewService(ctx, append(clientOpts, option.WithEndpoint(srv.URL+"/"))...)
	if err != nil {
		t.Fatalf("failed to build IAM test client: %v", err)
	}
	crmSvc, err := crm.NewService(ctx, append(clientOpts, option.WithEndpoint(srv.URL+"/"))...)
	if err != nil {
		t.Fatalf("failed to build Resource Manager test client: %v", err)
	}

	return &gcpPreflightClient{
		storage: storageSvc,
		iam:     func() (*iamapi.Service, error) { return iamSvc, nil },
		crm:     func() (*crm.Service, error) { return crmSvc, nil },
	}, func() []string { return paths }
}

func preflightAPIHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/b/bkt/iam"):
			_, _ = fmt.Fprint(w, `{"bindings":[{"role":"roles/storage.admin","members":["serviceAccount:service-42@container-engine-robot.iam.gserviceaccount.com"]}]}`)
		case strings.Contains(r.URL.Path, "/b/bkt"):
			_, _ = fmt.Fprint(w, `{"location":"US-CENTRAL1+US-EAST1","locationType":"dual-region","customPlacementConfig":{"dataLocations":["US-CENTRAL1","US-EAST1"]}}`)
		case strings.Contains(r.URL.Path, "/roles/"):
			_, _ = fmt.Fprint(w, `{"includedPermissions":["storage.buckets.get","storage.objects.list"]}`)
		case strings.HasSuffix(r.URL.Path, ":getIamPolicy"):
			_, _ = fmt.Fprint(w, `{"bindings":[{"role":"projects/proj/roles/gke.gcsfuse.profileUser","members":["serviceAccount:service-42@container-engine-robot.iam.gserviceaccount.com"]}]}`)
		case strings.Contains(r.URL.Path, "/projects/"):
			_, _ = fmt.Fprint(w, `{"projectNumber":"42"}`)
		default:
			http.Error(w, `{"error":{"code":404,"message":"unexpected path"}}`, http.StatusNotFound)
		}
	}
}

func TestGCPPreflightClientReadsBucketMetadata(t *testing.T) {
	client, requestedPaths := newFakeGCPPreflightClient(t, preflightAPIHandler())
	ctx := context.Background()

	bindings, err := client.bucketIAMBindings(ctx, "bkt")
	if err != nil {
		t.Fatalf("bucketIAMBindings() unexpected error: %v", err)
	}
	wantBindings := []iamBinding{{
		Role:    "roles/storage.admin",
		Members: []string{"serviceAccount:service-42@container-engine-robot.iam.gserviceaccount.com"},
	}}
	if !reflect.DeepEqual(bindings, wantBindings) {
		t.Errorf("bucketIAMBindings() = %+v, want %+v", bindings, wantBindings)
	}

	loc, err := client.bucketLocation(ctx, "bkt")
	if err != nil {
		t.Fatalf("bucketLocation() unexpected error: %v", err)
	}
	wantLoc := bucketLocation{
		Location:      "US-CENTRAL1+US-EAST1",
		LocationType:  "dual-region",
		DataLocations: []string{"US-CENTRAL1", "US-EAST1"},
	}
	if !reflect.DeepEqual(loc, wantLoc) {
		t.Errorf("bucketLocation() = %+v, want %+v", loc, wantLoc)
	}

	paths := requestedPaths()
	assertRequested(t, paths, "/storage/v1/b/bkt/iam", "optionsRequestedPolicyVersion=3")
	assertRequested(t, paths, "/storage/v1/b/bkt?")
}

func TestGCPPreflightClientReadsProjectAndRole(t *testing.T) {
	client, requestedPaths := newFakeGCPPreflightClient(t, preflightAPIHandler())
	ctx := context.Background()

	number, err := client.projectNumber(ctx, "proj")
	if err != nil || number != 42 {
		t.Fatalf("projectNumber() = %d, %v, want 42, nil", number, err)
	}

	perms, err := client.rolePermissions(ctx, "projects/proj/roles/gke.gcsfuse.profileUser")
	if err != nil {
		t.Fatalf("rolePermissions() unexpected error: %v", err)
	}
	if !reflect.DeepEqual(perms, []string{"storage.buckets.get", "storage.objects.list"}) {
		t.Errorf("rolePermissions() = %v, want the two included permissions", perms)
	}

	predefined, err := client.rolePermissions(ctx, "roles/storage.legacyBucketReader")
	if err != nil {
		t.Fatalf("rolePermissions() unexpected error for a predefined role: %v", err)
	}
	if !reflect.DeepEqual(predefined, []string{"storage.buckets.get", "storage.objects.list"}) {
		t.Errorf("rolePermissions() = %v, want the two included permissions", predefined)
	}

	if _, err := client.rolePermissions(ctx, "storage.admin"); err == nil {
		t.Error("rolePermissions() expected an error for a role name with no recognized scheme")
	}

	bindings, err := client.projectIAMBindings(ctx, "proj")
	if err != nil {
		t.Fatalf("projectIAMBindings() unexpected error: %v", err)
	}
	wantBindings := []iamBinding{{
		Role:    "projects/proj/roles/gke.gcsfuse.profileUser",
		Members: []string{"serviceAccount:service-42@container-engine-robot.iam.gserviceaccount.com"},
	}}
	if !reflect.DeepEqual(bindings, wantBindings) {
		t.Errorf("projectIAMBindings() = %+v, want %+v", bindings, wantBindings)
	}

	paths := requestedPaths()
	assertRequested(t, paths, "/v1/projects/proj?")
	assertRequested(t, paths, "/v1/projects/proj/roles/gke.gcsfuse.profileUser?")
	assertRequested(t, paths, "/v1/projects/proj:getIamPolicy")
	assertRequested(t, paths, "/v1/roles/storage.legacyBucketReader?")
}

func TestGCPPreflightClientSurfacesAPIErrors(t *testing.T) {
	client, _ := newFakeGCPPreflightClient(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"code":403,"message":"permission denied"}}`, http.StatusForbidden)
	})

	ctx := context.Background()
	if _, err := client.bucketIAMBindings(ctx, "bkt"); err == nil {
		t.Error("bucketIAMBindings() expected an error on a 403 response")
	}
	if _, err := client.bucketLocation(ctx, "bkt"); err == nil {
		t.Error("bucketLocation() expected an error on a 403 response")
	}
	if _, err := client.projectNumber(ctx, "proj"); err == nil {
		t.Error("projectNumber() expected an error on a 403 response")
	}
}

func assertRequested(t *testing.T, paths []string, wantParts ...string) {
	t.Helper()
	for _, p := range paths {
		matched := true
		for _, part := range wantParts {
			if !strings.Contains(p, part) {
				matched = false
				break
			}
		}
		if matched {
			return
		}
	}
	t.Errorf("requested paths %v, want one containing %v", paths, wantParts)
}

func TestProcessMounts_GCSFuseBackedPVC(t *testing.T) {
	tests := []struct {
		name        string
		mount       string
		namespace   string
		objects     map[string][]unstructured.Unstructured
		getErrs     map[string]error
		wantGCSFuse bool
		wantCalls   int
	}{
		{
			name:  "static PVC bound to gcsfuse CSI PV enables gke-gcsfuse annotation",
			mount: "ub-verify-dataset-pvc;/data;ro",
			objects: map[string][]unstructured.Unstructured{
				"persistentvolumeclaims": {k8stest.PVCObject("default", "ub-verify-dataset-pvc", "ub-verify-dataset-pv", "", "")},
				"persistentvolumes":      {testPVObject("ub-verify-dataset-pv", gcsFuseCSIDriver)},
			},
			wantGCSFuse: true,
			wantCalls:   2,
		},
		{
			name:      "unbound PVC with built-in gcsfusecsi-training StorageClass in custom namespace",
			mount:     "profile-pvc;/data;ro",
			namespace: "team-ns",
			objects: map[string][]unstructured.Unstructured{
				"persistentvolumeclaims": {k8stest.PVCObject("team-ns", "profile-pvc", "", "gcsfusecsi-training", "")},
			},
			wantGCSFuse: true,
			wantCalls:   1,
		},
		{
			name:  "dynamically provisioned PVC with storage-provisioner annotation avoids cluster-scoped lookups",
			mount: "dynamic-gcsfuse-pvc;/data;ro",
			objects: map[string][]unstructured.Unstructured{
				"persistentvolumeclaims": {k8stest.PVCObject("default", "dynamic-gcsfuse-pvc", "pvc-dyn-123", "custom-sc", gcsFuseCSIDriver)},
			},
			wantGCSFuse: true,
			wantCalls:   1,
		},
		{
			name:  "PVC with custom StorageClass provisioned by gcsfuse.csi.storage.gke.io",
			mount: "custom-sc-pvc;/data;ro",
			objects: map[string][]unstructured.Unstructured{
				"persistentvolumeclaims": {k8stest.PVCObject("default", "custom-sc-pvc", "", "my-custom-gcsfuse-sc", "")},
				"storageclasses":         {testStorageClassObject("my-custom-gcsfuse-sc", gcsFuseCSIDriver)},
			},
			wantGCSFuse: true,
			wantCalls:   2,
		},
		{
			name:        "toolkit gcluster-gcsfuse-* PVC name enables gke-gcsfuse annotation without API lookup",
			mount:       "gcluster-gcsfuse-mybucket-training-abc123;/data;ro",
			wantGCSFuse: true,
			wantCalls:   0,
		},
		{
			name:  "dynamically provisioned non-GCSFuse PVC (Persistent Disk CSI annotation) short-circuits without cluster-scoped lookups",
			mount: "pd-pvc;/data;ro",
			objects: map[string][]unstructured.Unstructured{
				"persistentvolumeclaims": {k8stest.PVCObject("default", "pd-pvc", "pvc-12345", "standard-rwo", "pd.csi.storage.gke.io")},
			},
			wantGCSFuse: false,
			wantCalls:   1,
		},
		{
			name:  "static non-GCSFuse PVC (Persistent Disk CSI without annotation) checks PV and StorageClass",
			mount: "static-pd-pvc;/data;ro",
			objects: map[string][]unstructured.Unstructured{
				"persistentvolumeclaims": {k8stest.PVCObject("default", "static-pd-pvc", "pvc-12345", "standard-rwo", "")},
				"persistentvolumes":      {testPVObject("pvc-12345", "pd.csi.storage.gke.io")},
				"storageclasses":         {testStorageClassObject("standard-rwo", "pd.csi.storage.gke.io")},
			},
			wantGCSFuse: false,
			wantCalls:   3,
		},
		{
			name:  "StorageClass named training with non-GCSFuse provisioner leaves GCSFuseEnabled false",
			mount: "training-sc-pvc;/data;ro",
			objects: map[string][]unstructured.Unstructured{
				"persistentvolumeclaims": {k8stest.PVCObject("default", "training-sc-pvc", "", "training", "")},
				"storageclasses":         {testStorageClassObject("training", "pd.csi.storage.gke.io")},
			},
			wantGCSFuse: false,
			wantCalls:   2,
		},
		{
			name:        "missing PVC leaves GCSFuseEnabled false without failing",
			mount:       "nonexistent-pvc;/data;ro",
			wantGCSFuse: false,
			wantCalls:   1,
		},
		{
			name:  "PV Forbidden failure degrades gracefully and falls back to StorageClass check",
			mount: "rbac-restricted-pvc;/data;ro",
			objects: map[string][]unstructured.Unstructured{
				"persistentvolumeclaims": {k8stest.PVCObject("default", "rbac-restricted-pvc", "restricted-pv", "custom-gcsfuse-sc", "")},
				"storageclasses":         {testStorageClassObject("custom-gcsfuse-sc", gcsFuseCSIDriver)},
			},
			getErrs: map[string]error{
				"persistentvolumes/restricted-pv": apierrors.NewForbidden(k8s.PVGVR.GroupResource(), "restricted-pv", errors.New("forbidden")),
			},
			wantGCSFuse: true,
			wantCalls:   3,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			kc := &k8stest.MockKubeClient{
				Namespace: "default",
				Objects:   tc.objects,
				GetErrs:   tc.getErrs,
				GetCounts: map[string]int{},
			}
			orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
			orc.client.KubeClient = kc
			if tc.namespace != "" {
				orc.client.Namespace = tc.namespace
			}
			sm := orc.newStorageManager()

			infos, _, err := sm.ProcessMounts([]string{tc.mount}, orchestrator.JobDefinition{})
			if err != nil {
				t.Fatalf("ProcessMounts() unexpected error: %v", err)
			}
			if len(infos) != 1 {
				t.Fatalf("expected 1 MountInfo, got %d", len(infos))
			}
			if infos[0].NeedsGCSFuseSidecar != tc.wantGCSFuse {
				t.Errorf("MountInfo.NeedsGCSFuseSidecar = %v, want %v", infos[0].NeedsGCSFuseSidecar, tc.wantGCSFuse)
			}
			totalCalls := kc.GetCounts["persistentvolumeclaims"] + kc.GetCounts["persistentvolumes"] + kc.GetCounts["storageclasses"]
			if totalCalls != tc.wantCalls {
				t.Errorf("API GetResource call count = %d (%v), want %d", totalCalls, kc.GetCounts, tc.wantCalls)
			}

			opts := &k8s.ManifestOptions{}
			addVolumeOptions(opts, infos)
			if opts.GCSFuseEnabled != tc.wantGCSFuse {
				t.Errorf("ManifestOptions.GCSFuseEnabled = %v, want %v", opts.GCSFuseEnabled, tc.wantGCSFuse)
			}
		})
	}
}

func TestPVCSubPathMounts_VolumeDeduplication(t *testing.T) {
	kc := &k8stest.MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"persistentvolumeclaims": {k8stest.PVCObject("default", "shared-pvc", "pv-shared", "standard-rwx", "pd.csi.storage.gke.io")},
		},
		GetCounts: map[string]int{},
	}
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.client.KubeClient = kc
	smWithExec := orc.newStorageManager()

	mounts := []string{
		"shared-pvc/datasets;/mnt/data;ro",
		"shared-pvc/checkpoints;/mnt/ckpt;rw",
	}
	if err := smWithExec.ValidateJobMounts(mounts); err != nil {
		t.Fatalf("ValidateMounts() unexpected error: %v", err)
	}

	infos, manifests, err := smWithExec.ProcessMounts(mounts, orchestrator.JobDefinition{})
	if err != nil {
		t.Fatalf("ProcessMounts() unexpected error: %v", err)
	}
	if len(manifests) != 0 || len(infos) != 2 {
		t.Fatalf("expected 0 manifests and 2 MountInfo entries, got %d manifests and %d infos", len(manifests), len(infos))
	}
	if infos[0].Name != "vol-0" || infos[1].Name != "vol-0" {
		t.Errorf("expected both subPath mounts to share volume name vol-0, got %q and %q", infos[0].Name, infos[1].Name)
	}
	if kc.GetCounts["persistentvolumeclaims"] != 1 {
		t.Errorf("expected PVC to be inspected once for both subPath mounts, got %d calls: %v", kc.GetCounts["persistentvolumeclaims"], kc.GetCounts)
	}

	opts := &k8s.ManifestOptions{}
	addVolumeOptions(opts, infos)

	const wantVolumes = `              - name: vol-0
                persistentVolumeClaim:
                  claimName: shared-pvc`
	if opts.VolumesYAML != wantVolumes {
		t.Errorf("VolumesYAML mismatch.\n--- got ---\n%s\n--- want ---\n%s", opts.VolumesYAML, wantVolumes)
	}

	const wantMounts = `                - mountPath: /mnt/data
                  name: vol-0
                  readOnly: true
                  subPath: datasets
                - mountPath: /mnt/ckpt
                  name: vol-0
                  subPath: checkpoints`
	if opts.VolumeMountsYAML != wantMounts {
		t.Errorf("VolumeMountsYAML mismatch.\n--- got ---\n%s\n--- want ---\n%s", opts.VolumeMountsYAML, wantMounts)
	}
}

func TestProcessMounts_NFSGatewayRendering(t *testing.T) {
	fixedTime := time.Date(2026, 4, 14, 12, 0, 0, 0, time.UTC)
	const wantTime = "2026-04-14T12:00:00Z"
	trainPVC := k8s.NFSGatewayPVCName("10.0.0.1", "exports/train")
	trainPV := trainPVC + "-team-ns"
	ipv6PVC := k8s.NFSGatewayPVCName("fd12::1", "share")
	ipv6PV := ipv6PVC + "-team-ns"
	trailingIPv6PVC := k8s.NFSGatewayPVCName("fd12:1::", "share")
	trailingIPv6PV := trailingIPv6PVC + "-team-ns"

	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		k8stest.NFSCanICmd: {{ExitCode: 0, Stdout: "yes\n"}},
	})
	sm := newTestGKEOrchestrator(mockExec).newStorageManager()
	sm.Now = func() time.Time { return fixedTime }
	job := orchestrator.JobDefinition{WorkloadName: "train-job", GKENamespace: "team-ns"}

	mounts := []string{
		"nfs://10.0.0.1/exports/train;/mnt/train;rw",
		"nfs://10.0.0.1/exports//train/;/mnt/train-ro;ro",
		"nfs://[fd12::1]:2049/share;/mnt/ipv6",
		"nfs://[fd12::1]/share;/mnt/ipv6-portless",
		"nfs://[fd12:1::]/share;/mnt/ipv6-trailing",
	}
	infos, manifests, err := sm.ProcessMounts(mounts, job)
	if err != nil {
		t.Fatalf("ProcessMounts() unexpected error: %v", err)
	}
	if len(manifests) != 3 {
		t.Fatalf("expected 3 gateway manifests, got %d", len(manifests))
	}
	gotNames := []string{infos[0].Name, infos[1].Name, infos[2].Name, infos[3].Name, infos[4].Name}
	if !reflect.DeepEqual(gotNames, []string{"vol-0", "vol-0", "vol-2", "vol-2", "vol-4"}) {
		t.Errorf("unexpected MountInfo volume names: %v", gotNames)
	}
	if infos[0].ReadOnly || !infos[1].ReadOnly {
		t.Errorf("expected /mnt/train rw and /mnt/train-ro ro, got %+v %+v", infos[0], infos[1])
	}
	assertGatewayManifest(t, manifests[0], wantGatewayManifest{
		pvName: trainPV, pvcName: trainPVC, namespace: "team-ns", storageType: "nfs",
		server: "10.0.0.1", path: "/exports/train", capacity: "1Ti", workload: "train-job", claimedAt: wantTime,
	})
	assertGatewayManifest(t, manifests[1], wantGatewayManifest{
		pvName: ipv6PV, pvcName: ipv6PVC, namespace: "team-ns", storageType: "nfs",
		server: "fd12::1", path: "/share", capacity: "1Ti", workload: "train-job", claimedAt: wantTime,
	})
	assertGatewayManifest(t, manifests[2], wantGatewayManifest{
		pvName: trailingIPv6PV, pvcName: trailingIPv6PVC, namespace: "team-ns", storageType: "nfs",
		server: "fd12:1::", path: "/share", capacity: "1Ti", workload: "train-job", claimedAt: wantTime,
	})

	opts := &k8s.ManifestOptions{}
	addVolumeOptions(opts, infos)
	if opts.GCSFuseEnabled {
		t.Errorf("expected GCSFuseEnabled = false for NFS mounts")
	}
	for _, wantClaim := range []string{trainPVC, ipv6PVC, trailingIPv6PVC} {
		if !strings.Contains(opts.VolumesYAML, "claimName: "+wantClaim) {
			t.Errorf("AddVolumeOptions() missing claim %q:\n%s", wantClaim, opts.VolumesYAML)
		}
	}
	if !strings.Contains(opts.VolumeMountsYAML, "mountPath: /mnt/train-ro\n                  name: vol-0\n                  readOnly: true") {
		t.Errorf("AddVolumeOptions() missing readOnly: true on /mnt/train-ro:\n%s", opts.VolumeMountsYAML)
	}
}

func TestProcessMounts_CustomFilestoreTemplateParseAndExecuteErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		wantErr string
	}{
		{
			name:    "parse_error",
			body:    "apiVersion: v1\nkind: PersistentVolume\nmetadata:\n  name: {{ .Unclosed\n",
			wantErr: "failed to parse filestore template",
		},
		{
			name:    "execute_error",
			body:    "apiVersion: v1\nkind: PersistentVolume\nmetadata:\n  name: {{ .NoSuchField }}\n",
			wantErr: "failed to execute filestore template",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "filestore.tmpl"), []byte(tc.body), 0o600); err != nil {
				t.Fatalf("write custom filestore.tmpl: %v", err)
			}
			orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
			orc.client.CustomTemplatesPath = dir
			sm := orc.newStorageManager()
			_, _, err := sm.ProcessMounts([]string{"nfs://10.0.0.1/share;/data"}, orchestrator.JobDefinition{DryRunManifest: "out.yaml"})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ProcessMounts() error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestProcessMounts_NFSRBACAndValidation(t *testing.T) {
	t.Run("fails fast on RBAC denial and distinguishes non-RBAC errors", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			kubeContext string
			res         shell.CommandResult
			wantSub     string
			forbidSub   string
		}{
			{
				name:      "plain no denial",
				res:       shell.CommandResult{ExitCode: 1, Stdout: "no\n"},
				wantSub:   `--mount "<pvc-name>;<dest>"`,
				forbidSub: "returned no (no)",
			},
			{
				name:      "plain no denial falls back to stderr detail",
				res:       shell.CommandResult{ExitCode: 1, Stdout: "no\n", Stderr: "rbac denied"},
				wantSub:   "returned no (rbac denied)",
				forbidSub: "returned no (no)",
			},
			{
				name:        "no with authorizer reason includes pinned context",
				kubeContext: "ctx-prod",
				res:         shell.CommandResult{ExitCode: 1, Stdout: "no - user lacks cluster role\n"},
				wantSub:     "kubectl --context ctx-prod auth can-i create persistentvolumes --all-namespaces` returned no (user lacks cluster role)",
				forbidSub:   "returned no (no -",
			},
			{
				name:      "non-RBAC connectivity error from stderr",
				res:       shell.CommandResult{ExitCode: 1, Stderr: "Unable to connect to the server: i/o timeout"},
				wantSub:   "failed to verify cluster-scoped PersistentVolume create permission",
				forbidSub: "returned no",
			},
			{
				name:      "stdout starting with 'no ' is not misclassified as denial",
				res:       shell.CommandResult{ExitCode: 1, Stdout: "no configuration has been provided"},
				wantSub:   "no configuration has been provided",
				forbidSub: "returned no",
			},
			{
				name:      "empty stdout and stderr falls back to res.Err",
				res:       shell.CommandResult{ExitCode: 1, Err: fmt.Errorf("exec: kubectl not found")},
				wantSub:   "exec: kubectl not found",
				forbidSub: "returned no",
			},
			{
				name:      "empty stdout stderr and nil Err falls back to exit code",
				res:       shell.CommandResult{ExitCode: 127},
				wantSub:   "exit code 127",
				forbidSub: "returned no",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{k8stest.NFSCanICmd: {tc.res}})
				orc := newTestGKEOrchestrator(mockExec)
				orc.client.KubeContext = tc.kubeContext
				sm := orc.newStorageManager()
				err := sm.ValidateClusterMounts(orchestrator.JobDefinition{RawMounts: []string{"nfs://nfs.corp.local/datasets;/data"}})
				if err == nil || !strings.Contains(err.Error(), tc.wantSub) || strings.Contains(err.Error(), tc.forbidSub) {
					t.Fatalf("got err=%v, want %q and not %q", err, tc.wantSub, tc.forbidSub)
				}
			})
		}
	})

	t.Run("ProcessMounts propagates NFS can-i denial and resolveNamespace errors", func(t *testing.T) {
		mockDeny := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			k8stest.NFSCanICmd: {{ExitCode: 1, Stdout: "no\n"}},
		})
		smDeny := (newTestGKEOrchestrator(mockDeny)).newStorageManager()
		if _, _, err := smDeny.ProcessMounts([]string{"nfs://10.0.0.1/share;/data"}, orchestrator.JobDefinition{}); err == nil || !strings.Contains(err.Error(), "returned no") {
			t.Fatalf("ProcessMounts(can-i no) = %v, want denial", err)
		}

		mockNSErr := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			k8stest.NFSCanICmd: {{ExitCode: 0, Stdout: "yes\n"}},
		})
		orcNSErr := newTestGKEOrchestrator(mockNSErr)
		orcNSErr.client.Namespace = ""
		orcNSErr.client.KubeClient = &k8stest.MockKubeClient{ExplicitEmpty: true, Err: fmt.Errorf("broken kubeconfig")}
		smNSErr := orcNSErr.newStorageManager()
		if _, _, err := smNSErr.ProcessMounts([]string{"nfs://10.0.0.1/share;/data"}, orchestrator.JobDefinition{}); err == nil || !strings.Contains(err.Error(), "failed to resolve namespace") {
			t.Fatalf("ProcessMounts(namespace err) = %v, want namespace error", err)
		}
	})

	t.Run("skips RBAC check on dry-run", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{})
		sm := (newTestGKEOrchestrator(mockExec)).newStorageManager()
		_, manifests, err := sm.ProcessMounts(
			[]string{"nfs://nfs.corp.local/datasets;/data"},
			orchestrator.JobDefinition{DryRunManifest: "out.yaml"},
		)
		if err != nil || len(manifests) != 1 || len(mockExec.Calls) != 0 {
			t.Fatalf("dry-run got err=%v manifests=%d calls=%v", err, len(manifests), mockExec.Calls)
		}
	})
}

func pvcKubeClientFromJSON(t *testing.T, ns, claim, pvcJSON string) *k8stest.MockKubeClient {
	t.Helper()
	obj := k8stest.UnstructuredFromJSON(t, pvcJSON)
	obj.SetName(claim)
	obj.SetNamespace(ns)
	return &k8stest.MockKubeClient{
		Namespace: ns,
		Objects:   map[string][]unstructured.Unstructured{"persistentvolumeclaims": {obj}},
		GetCounts: map[string]int{},
	}
}

func TestValidateClusterMounts_SingleNodeCacheAndProvisioners(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pvcJSON string
	}{
		{
			name:    "GA storage-provisioner annotation",
			pvcJSON: `{"metadata":{"annotations":{"volume.kubernetes.io/storage-provisioner":"gcsfuse.csi.storage.gke.io"}},"spec":{"volumeName":"pv-1","storageClassName":"standard-rwo","accessModes":["ReadWriteOnce"]},"status":{"accessModes":["ReadWriteOnce"]}}`,
		},
		{
			name:    "whitespace GA falls back to beta storage-provisioner with null volumeName",
			pvcJSON: `{"metadata":{"annotations":{"volume.kubernetes.io/storage-provisioner":"   ","volume.beta.kubernetes.io/storage-provisioner":"gcsfuse.csi.storage.gke.io"}},"spec":{"volumeName":null,"storageClassName":"standard-rwo","accessModes":["ReadWriteOnce"]},"status":{"accessModes":["ReadWriteOnce"]}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
				k8stest.NFSCanICmd: {{ExitCode: 0, Stdout: "yes\n"}},
			})
			kc := pvcKubeClientFromJSON(t, "default", "train-pvc", tc.pvcJSON)
			orc := newTestGKEOrchestrator(mockExec)
			orc.client.KubeClient = kc
			sm := orc.newStorageManager()
			job := orchestrator.JobDefinition{
				RawMounts:     []string{"train-pvc/sub1;/data", "nfs://10.0.0.1/exports;/nfs"},
				NumSlices:     1,
				NodesPerSlice: 1,
			}
			if err := sm.ValidateClusterMounts(job); err != nil {
				t.Fatalf("ValidateClusterMounts() unexpected error: %v", err)
			}
			sm2 := orc.newStorageManager()
			infos, _, err := sm2.ProcessMounts(job.RawMounts, job)
			if err != nil || !infos[0].NeedsGCSFuseSidecar || len(mockExec.Calls) != 1 || kc.GetCounts["persistentvolumeclaims"] != 1 || kc.GetCounts["persistentvolumes"] != 1 {
				t.Fatalf("ProcessMounts() got err=%v sidecar=%v execCalls=%v kcCounts=%v", err, infos[0].NeedsGCSFuseSidecar, mockExec.Calls, kc.GetCounts)
			}
		})
	}
}

func TestValidateClusterMounts_MultiHostAccessModes(t *testing.T) {
	t.Run("multi-host and multi-target Pathways jobs reject RWO and RWOP PVCs including unbound spec fallback", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			job        orchestrator.JobDefinition
			pvcJSON    string
			wantSub    string
			forbidSubs []string
		}{
			{
				name:    "non-Pathways 1x2",
				job:     orchestrator.JobDefinition{RawMounts: []string{"train-pvc;/data"}, NumSlices: 1, NodesPerSlice: 2},
				pvcJSON: `{"spec":{"accessModes":["ReadWriteOnce"]}}`,
				wantSub: "2 nodes (numSlices=1, nodesPerSlice=2)",
			},
			{
				name:    "non-Pathways 2x1 RWOP",
				job:     orchestrator.JobDefinition{RawMounts: []string{"train-pvc;/data"}, NumSlices: 2, NodesPerSlice: 1},
				pvcJSON: `{"spec":{"accessModes":["ReadWriteOncePod"]},"status":{"accessModes":["ReadWriteOncePod"]}}`,
				wantSub: "2 nodes (numSlices=2, nodesPerSlice=1)",
			},
			{
				name: "standard Pathways with colocated sidecar counts head plus worker",
				job: orchestrator.JobDefinition{
					RawMounts:     []string{"train-pvc;/data"},
					NumSlices:     1,
					NodesPerSlice: 1,
					IsPathwaysJob: true,
					Pathways:      orchestrator.PathwaysJobDefinition{ColocatedPythonSidecarImage: "sidecar:latest"},
				},
				pvcJSON: `{"spec":{"accessModes":["ReadWriteOnce"]},"status":{"accessModes":["ReadWriteOnce"]}}`,
				wantSub: "2 nodes (numSlices=1, nodesPerSlice=1, plus 1 Pathways head node)",
			},
			{
				name: "headless Pathways with colocated sidecar on 1x2 counts workers only",
				job: orchestrator.JobDefinition{
					RawMounts:     []string{"train-pvc;/data"},
					NumSlices:     1,
					NodesPerSlice: 2,
					IsPathwaysJob: true,
					Pathways:      orchestrator.PathwaysJobDefinition{Headless: true, ColocatedPythonSidecarImage: "sidecar:latest"},
				},
				pvcJSON:    `{"spec":{"accessModes":["ReadWriteOnce"]}}`,
				wantSub:    "2 nodes (numSlices=1, nodesPerSlice=2)",
				forbidSubs: []string{"plus 1 Pathways head node"},
			},
			{
				name: "deploy-sps Pathways with colocated sidecar on 2x1 counts workers only",
				job: orchestrator.JobDefinition{
					RawMounts:     []string{"train-pvc;/data"},
					NumSlices:     2,
					NodesPerSlice: 1,
					IsPathwaysJob: true,
					Pathways:      orchestrator.PathwaysJobDefinition{DeploySPS: true, ColocatedPythonSidecarImage: "sidecar:latest"},
				},
				pvcJSON:    `{"spec":{"accessModes":["ReadWriteOnce"]}}`,
				wantSub:    "2 nodes (numSlices=2, nodesPerSlice=1)",
				forbidSubs: []string{"plus 1 Pathways head node"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
				orc.client.KubeClient = pvcKubeClientFromJSON(t, "default", "train-pvc", tc.pvcJSON)
				sm := orc.newStorageManager()
				err := sm.ValidateClusterMounts(tc.job)
				if err == nil || !strings.Contains(err.Error(), "Multi-Attach") || !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("ValidateClusterMounts(%+v) = %v, want Multi-Attach + %q", tc.job, err, tc.wantSub)
				}
				for _, forbid := range tc.forbidSubs {
					if strings.Contains(err.Error(), forbid) {
						t.Errorf("ValidateClusterMounts error unexpectedly contains %q: %v", forbid, err)
					}
				}
			})
		}
	})

	t.Run("multi-host job allows ReadWriteMany for both rw and ro", func(t *testing.T) {
		rwxJSON := `{"spec":{"accessModes":["ReadWriteMany"]},"status":{"accessModes":["ReadWriteMany"]}}`
		for _, mode := range []string{"ro", "rw"} {
			orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
			orc.client.KubeClient = pvcKubeClientFromJSON(t, "default", "train-pvc", rwxJSON)
			sm := orc.newStorageManager()
			if err := sm.ValidateClusterMounts(orchestrator.JobDefinition{
				RawMounts:     []string{"train-pvc;/data;" + mode},
				NumSlices:     2,
				NodesPerSlice: 2,
			}); err != nil {
				t.Fatalf("expected ReadWriteMany PVC (%s) to pass across 4 nodes, got: %v", mode, err)
			}
		}
	})
}

func TestValidateClusterMounts_SingleTargetPathwaysAllowsRWO(t *testing.T) {
	for _, pvcJSON := range []string{
		`{"spec":{"accessModes":["ReadWriteOnce"]},"status":{"accessModes":["ReadWriteOnce"]}}`,
		`{"spec":{"accessModes":["ReadWriteOncePod"]},"status":{"accessModes":["ReadWriteOncePod"]}}`,
	} {
		for _, tc := range []struct {
			name string
			job  orchestrator.JobDefinition
		}{
			{
				name: "standard Pathways without sidecar on 1x1",
				job: orchestrator.JobDefinition{
					RawMounts:     []string{"train-pvc;/data"},
					NumSlices:     1,
					NodesPerSlice: 1,
					IsPathwaysJob: true,
				},
			},
			{
				name: "standard Pathways without sidecar on multi-host 2x4 (head only)",
				job: orchestrator.JobDefinition{
					RawMounts:     []string{"train-pvc;/data"},
					NumSlices:     2,
					NodesPerSlice: 4,
					IsPathwaysJob: true,
				},
			},
			{
				name: "headless Pathways with sidecar on single-host 1x1 (worker only)",
				job: orchestrator.JobDefinition{
					RawMounts:     []string{"train-pvc;/data"},
					NumSlices:     1,
					NodesPerSlice: 1,
					IsPathwaysJob: true,
					Pathways:      orchestrator.PathwaysJobDefinition{Headless: true, ColocatedPythonSidecarImage: "sidecar:latest"},
				},
			},
			{
				name: "deploy-sps Pathways with sidecar on single-host 1x1 (worker only)",
				job: orchestrator.JobDefinition{
					RawMounts:     []string{"train-pvc;/data"},
					NumSlices:     1,
					NodesPerSlice: 1,
					IsPathwaysJob: true,
					Pathways:      orchestrator.PathwaysJobDefinition{DeploySPS: true, ColocatedPythonSidecarImage: "sidecar:latest"},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
				orc.client.KubeClient = pvcKubeClientFromJSON(t, "default", "train-pvc", pvcJSON)
				sm := orc.newStorageManager()
				if err := sm.ValidateClusterMounts(tc.job); err != nil {
					t.Fatalf("ValidateClusterMounts(%s) unexpected error: %v", tc.name, err)
				}
			})
		}
	}
}

func writeCustomPathwaysTemplate(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, k8s.PathwaysJobSetTemplate), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestValidateClusterMounts_CustomPathwaysTemplateRWO(t *testing.T) {
	rwoJSON := `{"spec":{"accessModes":["ReadWriteOnce"]},"status":{"accessModes":["ReadWriteOnce"]}}`
	legacyDir := writeLegacyPathwaysTemplate(t)

	freshDir := t.TempDir()
	if err := k8s.ExtractDefaultTemplates(freshDir, true); err != nil {
		t.Fatalf("ExtractDefaultTemplates failed: %v", err)
	}

	baseOnlyDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(baseOnlyDir, "base.tmpl"), []byte("{{- define \"workload_labels\" -}}\nteam: ml\n{{- end -}}\n"), 0644); err != nil {
		t.Fatal(err)
	}

	unrenderableDir := writeCustomPathwaysTemplate(t, "apiVersion: jobset.x-k8s.io/v1alpha2\nkind: JobSet\nmetadata:\n  name: {{.MissingField}}\n")
	// Exercises probeCustomPathwaysMountTargets's otherAttaches fallback: pathways-head is
	// recognized, while a renamed worker replicatedJob ("tpu-worker") also attaches .VolumesYAML.
	renamedWorkerDir := writeCustomPathwaysTemplate(t, `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: {{.WorkloadName}}
spec:
  replicatedJobs:
  - name: pathways-head
    template:
      spec:
        template:
          spec:
            volumes:
{{reindent 14 (StructuralData .VolumesYAML)}}
            containers:
            - name: workload-container
              image: workload:latest
  - name: tpu-worker
    template:
      spec:
        template:
          spec:
            volumes:
{{reindent 14 (StructuralData .VolumesYAML)}}
            containers:
            - name: pathways-worker
              image: worker:latest
`)
	// Control fixture with the same layout as renamedWorkerDir except tpu-worker omits .VolumesYAML,
	// confirming the template renders cleanly and only otherAttaches triggers the fallback above.
	renamedWorkerNoVolsDir := writeCustomPathwaysTemplate(t, `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: {{.WorkloadName}}
spec:
  replicatedJobs:
  - name: pathways-head
    template:
      spec:
        template:
          spec:
            volumes:
{{reindent 14 (StructuralData .VolumesYAML)}}
            containers:
            - name: workload-container
              image: workload:latest
  - name: tpu-worker
    template:
      spec:
        template:
          spec:
            containers:
            - name: pathways-worker
              image: worker:latest
`)
	// Exercises probeCustomPathwaysMountTargets's !sawKnownJob fallback: neither pathways-head
	// nor worker exists in spec.replicatedJobs.
	unknownJobsDir := writeCustomPathwaysTemplate(t, `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: {{.WorkloadName}}
spec:
  replicatedJobs:
  - name: custom-role
    template:
      spec:
        template:
          spec:
            containers:
            - name: app
              image: app:latest
`)

	t.Run("legacy, unrenderable, and non-standard custom pathways_jobset.tmpl reject RWO with extract hint", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			job  orchestrator.JobDefinition
		}{
			{
				name: "legacy template standard without sidecar rejects RWO",
				job: orchestrator.JobDefinition{
					RawMounts:              []string{"train-pvc;/data"},
					NumSlices:              1,
					NodesPerSlice:          1,
					IsPathwaysJob:          true,
					GkeCustomTemplatesPath: legacyDir,
				},
			},
			{
				name: "legacy template headless with sidecar on 1x1 rejects RWO",
				job: orchestrator.JobDefinition{
					RawMounts:              []string{"train-pvc;/data"},
					NumSlices:              1,
					NodesPerSlice:          1,
					IsPathwaysJob:          true,
					GkeCustomTemplatesPath: legacyDir,
					Pathways:               orchestrator.PathwaysJobDefinition{Headless: true, ColocatedPythonSidecarImage: "sidecar:latest"},
				},
			},
			{
				name: "legacy template deploy-sps with sidecar on 1x1 rejects RWO",
				job: orchestrator.JobDefinition{
					RawMounts:              []string{"train-pvc;/data"},
					NumSlices:              1,
					NodesPerSlice:          1,
					IsPathwaysJob:          true,
					GkeCustomTemplatesPath: legacyDir,
					Pathways:               orchestrator.PathwaysJobDefinition{DeploySPS: true, ColocatedPythonSidecarImage: "sidecar:latest"},
				},
			},
			{
				name: "unrenderable custom template falls back conservatively and rejects RWO",
				job: orchestrator.JobDefinition{
					RawMounts:              []string{"train-pvc;/data"},
					NumSlices:              1,
					NodesPerSlice:          1,
					IsPathwaysJob:          true,
					GkeCustomTemplatesPath: unrenderableDir,
				},
			},
			{
				name: "renamed worker job attaching volumes triggers otherAttaches conservative fallback",
				job: orchestrator.JobDefinition{
					RawMounts:              []string{"train-pvc;/data"},
					NumSlices:              1,
					NodesPerSlice:          1,
					IsPathwaysJob:          true,
					GkeCustomTemplatesPath: renamedWorkerDir,
				},
			},
			{
				name: "template without pathways-head or worker triggers !sawKnownJob conservative fallback",
				job: orchestrator.JobDefinition{
					RawMounts:              []string{"train-pvc;/data"},
					NumSlices:              1,
					NodesPerSlice:          1,
					IsPathwaysJob:          true,
					GkeCustomTemplatesPath: unknownJobsDir,
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
				orc.client.KubeClient = pvcKubeClientFromJSON(t, "default", "train-pvc", rwoJSON)
				sm := orc.newStorageManager()
				err := sm.ValidateClusterMounts(tc.job)
				if err == nil || !strings.Contains(err.Error(), "Multi-Attach") || !strings.Contains(err.Error(), "plus 1 Pathways head node") || !strings.Contains(err.Error(), "gke-template-extract") {
					t.Fatalf("ValidateClusterMounts(%s) = %v, want Multi-Attach + head node + gke-template-extract hint", tc.name, err)
				}
			})
		}
	})

	t.Run("fresh custom pathways_jobset.tmpl and base-only dir honor new gating", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			customDir string
			job       orchestrator.JobDefinition
		}{
			{
				name:      "fresh custom template standard without sidecar on 2x4 allows RWO",
				customDir: freshDir,
				job: orchestrator.JobDefinition{
					RawMounts:     []string{"train-pvc;/data"},
					NumSlices:     2,
					NodesPerSlice: 4,
					IsPathwaysJob: true,
				},
			},
			{
				name:      "fresh custom template headless with sidecar on 1x1 allows RWO",
				customDir: freshDir,
				job: orchestrator.JobDefinition{
					RawMounts:     []string{"train-pvc;/data"},
					NumSlices:     1,
					NodesPerSlice: 1,
					IsPathwaysJob: true,
					Pathways:      orchestrator.PathwaysJobDefinition{Headless: true, ColocatedPythonSidecarImage: "sidecar:latest"},
				},
			},
			{
				name:      "base.tmpl-only custom dir standard without sidecar on 2x4 allows RWO",
				customDir: baseOnlyDir,
				job: orchestrator.JobDefinition{
					RawMounts:     []string{"train-pvc;/data"},
					NumSlices:     2,
					NodesPerSlice: 4,
					IsPathwaysJob: true,
				},
			},
			{
				name:      "renamed worker job without volumes allows RWO on head only",
				customDir: renamedWorkerNoVolsDir,
				job: orchestrator.JobDefinition{
					RawMounts:     []string{"train-pvc;/data"},
					NumSlices:     2,
					NodesPerSlice: 4,
					IsPathwaysJob: true,
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
				orc.client.CustomTemplatesPath = tc.customDir
				orc.client.KubeClient = pvcKubeClientFromJSON(t, "default", "train-pvc", rwoJSON)
				sm := orc.newStorageManager()
				if err := orc.validatePathwaysMountTargets(tc.job); err != nil {
					t.Fatalf("validatePathwaysMountTargets(%s) unexpected error: %v", tc.name, err)
				}
				if err := sm.ValidateClusterMounts(tc.job); err != nil {
					t.Fatalf("ValidateClusterMounts(%s) unexpected error: %v", tc.name, err)
				}
			})
		}
	})
}

func TestValidateClusterMounts_InClusterSPSAndProbeFields(t *testing.T) {
	rwoJSON := `{"spec":{"accessModes":["ReadWriteOnce"]},"status":{"accessModes":["ReadWriteOnce"]}}`
	freshDir := t.TempDir()
	if err := k8s.ExtractDefaultTemplates(freshDir, true); err != nil {
		t.Fatalf("ExtractDefaultTemplates failed: %v", err)
	}
	renamedHeadDir := writeCustomPathwaysTemplate(t, `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: {{.WorkloadName}}
spec:
  replicatedJobs:
  - name: custom-head
    template:
      spec:
        template:
          spec:
            volumes:
{{reindent 14 (StructuralData .VolumesYAML)}}
            containers:
            - name: workload-container
              image: workload:latest
`)
	workerOnlyDir := writeCustomPathwaysTemplate(t, `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: {{.WorkloadName}}
spec:
  replicatedJobs:
  - name: pathways-head
    template:
      spec:
        template:
          spec:
            containers:
            - name: workload-container
              image: workload:latest
  - name: worker
    template:
      spec:
        template:
          spec:
            volumes:
{{reindent 14 (StructuralData .VolumesYAML)}}
            containers:
            - name: pathways-worker
              image: worker:latest
`)
	spsCheckDir := writeCustomPathwaysTemplate(t, `apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: {{.WorkloadName}}
spec:
  replicatedJobs:
  - name: pathways-head
    template:
      spec:
        template:
          spec:
            {{- if and (not .PathwaysRMEnabled) (not .PathwaysWorkersEnabled) .PathwaysProxyEnabled .PathwaysWorkloadEnabled .PathwaysRMAddress }}
            volumes:
{{reindent 14 (StructuralData .VolumesYAML)}}
            {{- end }}
            containers:
            - name: workload-container
              image: workload:latest
`)

	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.client.KubeClient = pvcKubeClientFromJSON(t, "default", "train-pvc", rwoJSON)
	sm := orc.newStorageManager()

	baseSPS := orchestrator.JobDefinition{
		ImageName: "workload:latest",
		RawMounts: []string{"train-pvc;/data"},
		NumSlices: 2,
		Pathways:  orchestrator.PathwaysJobDefinition{RunSPSWorkload: "my-sps"},
	}
	for _, dir := range []string{"", freshDir, spsCheckDir} {
		job := baseSPS
		job.GkeCustomTemplatesPath = dir
		if err := orc.validatePathwaysMountTargets(job); err != nil {
			t.Errorf("validatePathwaysMountTargets(in-cluster SPS dir=%q) unexpected err = %v", dir, err)
		}
		if err := sm.ValidateClusterMounts(job); err != nil {
			t.Errorf("ValidateClusterMounts(in-cluster SPS dir=%q) unexpected err = %v", dir, err)
		}
	}

	renamedJob := baseSPS
	renamedJob.GkeCustomTemplatesPath = renamedHeadDir
	if err := sm.ValidateClusterMounts(renamedJob); err == nil || !strings.Contains(err.Error(), "Multi-Attach") || !strings.Contains(err.Error(), "gke-template-extract") {
		t.Errorf("ValidateClusterMounts(in-cluster SPS renamed head) = %v, want Multi-Attach + extract hint", err)
	}

	workerOnlyJob := baseSPS
	workerOnlyJob.GkeCustomTemplatesPath = workerOnlyDir
	if err := orc.validatePathwaysMountTargets(workerOnlyJob); err == nil || !strings.Contains(err.Error(), "attaches --mount volumes to no pod") {
		t.Errorf("validatePathwaysMountTargets(in-cluster SPS worker-only) = %v, want custom no-pod error", err)
	}
}

func TestBuildPathwaysMountProbeData_PopulatesLocalJobFields(t *testing.T) {
	job := orchestrator.JobDefinition{
		RawMounts:                  []string{"/host/path;/data"},
		ServiceAccountName:         "ksa-train",
		Env:                        map[string]string{"HEAD_FLAG": "1"},
		GKEMTCEnabled:              true,
		GKEMTCRamdiskDirectory:     "/tmp/mtc",
		MLDiagnosticsEnabled:       true,
		MLDiagnosticsImage:         "registry.local/diag:v1",
		MLDiagnosticsTelemetryPort: 9123,
		Pathways: orchestrator.PathwaysJobDefinition{
			ColocatedPythonSidecarImage: "   ",
			WorkerArgs:                  "--xla_dump_to=/data --flag",
			WorkerEnv:                   map[string]string{"W": "2"},
		},
	}
	data := buildPathwaysMountProbeData(job)
	type probeSummary struct {
		GCSFuse       bool
		HostNetwork   bool
		Sidecar       string
		ServiceAcct   string
		MTCEnabled    bool
		MTCDir        string
		MLDiagEnabled bool
		CollectorImg  string
		CollectorPort int
		WorkerArgs    []string
		WorkerEnvLen  int
		EnvLen        int
	}
	got := probeSummary{
		GCSFuse:       data.GCSFuseEnabled,
		HostNetwork:   data.HostNetworkEnabled,
		Sidecar:       data.Pathways.ColocatedPythonSidecarImage,
		ServiceAcct:   data.ServiceAccountName,
		MTCEnabled:    data.GKEMTCEnabled,
		MTCDir:        data.GKEMTCRamdiskDirectory,
		MLDiagEnabled: data.MLDiagnosticsEnabled,
		CollectorImg:  data.TelemetryCollectorImage,
		CollectorPort: data.TelemetryCollectorPort,
		WorkerArgs:    data.WorkerArgsList,
		WorkerEnvLen:  len(data.PathwaysWorkerEnv),
		EnvLen:        len(data.Env),
	}
	want := probeSummary{
		ServiceAcct:   "ksa-train",
		MTCEnabled:    true,
		MTCDir:        "/tmp/mtc",
		MLDiagEnabled: true,
		CollectorImg:  "registry.local/diag:v1",
		CollectorPort: 9123,
		WorkerArgs:    []string{"--xla_dump_to=/data", "--flag"},
		WorkerEnvLen:  1,
		EnvLen:        1,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildPathwaysMountProbeData() = %+v, want %+v", got, want)
	}
	gcsData := buildPathwaysMountProbeData(orchestrator.JobDefinition{RawMounts: []string{"gs://my-bucket;/data"}})
	if !gcsData.GCSFuseEnabled || !gcsData.HostNetworkEnabled {
		t.Errorf("gcs probe data = (GCSFuse=%v, HostNetwork=%v), want (true, true)", gcsData.GCSFuseEnabled, gcsData.HostNetworkEnabled)
	}
}

func TestValidateClusterMounts_ReadOnlyManyAndEmptyAccessModes(t *testing.T) {
	roxJSON := `{"spec":{"accessModes":["ReadOnlyMany"]},"status":{"accessModes":["ReadOnlyMany"]}}`
	for _, pvcJSON := range []string{roxJSON, `{}`} {
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		orc.client.KubeClient = pvcKubeClientFromJSON(t, "default", "train-pvc", pvcJSON)
		sm := orc.newStorageManager()
		if err := sm.ValidateClusterMounts(orchestrator.JobDefinition{
			RawMounts:     []string{"train-pvc;/data;ro"},
			NumSlices:     1,
			NodesPerSlice: 4,
		}); err != nil {
			t.Fatalf("expected PVC JSON %s mounted ro to pass, got: %v", pvcJSON, err)
		}
	}

	orcSingleRW := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orcSingleRW.client.KubeClient = pvcKubeClientFromJSON(t, "default", "train-pvc", roxJSON)
	smSingleRW := orcSingleRW.newStorageManager()
	errSingle := smSingleRW.ValidateClusterMounts(orchestrator.JobDefinition{
		RawMounts:     []string{"train-pvc/ckpt;/mnt/ckpt;rw"},
		NumSlices:     1,
		NodesPerSlice: 1,
	})
	if errSingle == nil || !strings.Contains(errSingle.Error(), "read-only accessModes") || !strings.Contains(errSingle.Error(), `--mount "train-pvc/ckpt;/mnt/ckpt;ro"`) {
		t.Fatalf("expected single-node ReadOnlyMany + rw error, got: %v", errSingle)
	}

	orcRW := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orcRW.client.KubeClient = pvcKubeClientFromJSON(t, "default", "train-pvc", roxJSON)
	smRW := orcRW.newStorageManager()
	err := smRW.ValidateClusterMounts(orchestrator.JobDefinition{
		RawMounts:     []string{"train-pvc/datasets;/mnt/data;ro", "train-pvc/checkpoints;/mnt/ckpt;rw"},
		NumSlices:     1,
		NodesPerSlice: 4,
	})
	if err == nil || !strings.Contains(err.Error(), `mounted read-write at "/mnt/ckpt"`) || !strings.Contains(err.Error(), `--mount "train-pvc/checkpoints;/mnt/ckpt;ro"`) {
		t.Fatalf("expected ReadOnlyMany PVC mounted rw at /mnt/ckpt to report /mnt/ckpt and preserve subPath, got: %v", err)
	}
}

func TestValidateClusterMounts_OffCloudGuards(t *testing.T) {
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	sm := orc.newStorageManager()
	for _, m := range []string{"gs://my-bkt;/data", "gs://my-bkt;/data;profile=training", "filestore://my-inst/share;/data"} {
		err := sm.ValidateClusterMounts(orchestrator.JobDefinition{RawMounts: []string{m}})
		if err == nil || !strings.Contains(err.Error(), "requires a GCP project (--project)") || !strings.Contains(err.Error(), `"nfs://<server>/<export>;<dest>"`) {
			t.Errorf("ValidateClusterMounts(%q) off-cloud = %v, want GCP project error naming quoted K8s mount forms", m, err)
		}
	}
	cloud := newTestCloud(orc)
	if _, _, _, err := cloud.resolveFilestoreIP("", "us-central1", "my-inst", false); err == nil || !strings.Contains(err.Error(), "requires a GCP project") {
		t.Errorf("resolveFilestoreIP(off-cloud name) = %v, want GCP project error", err)
	}
	ip, name, capGB, err := cloud.resolveFilestoreIP("", "us-central1", "10.0.0.5", true)
	if err != nil || ip != "10.0.0.5" || name != "10-0-0-5" || capGB != 1024 {
		t.Errorf("resolveFilestoreIP(off-cloud IP) = (%q, %q, %d, %v), want immediate 1024Gi fallback", ip, name, capGB, err)
	}
}

func TestValidateClusterMounts_ProgrammaticGKERequiresProjectAndCSIDriver(t *testing.T) {
	// Programmatic GKE orchestrator (detectedGKE == false, no projectID) requires --project and runs the real CSI check once ProjectID is set.
	progKC := &k8stest.MockKubeClient{Namespace: "default", GetCounts: map[string]int{}}
	progOrc := newTestOrchestrator(func(o *GKEOrchestrator) {
		o.client.KubeClient = progKC
	})
	progSM := progOrc.newStorageManager()
	if err := progSM.ValidateClusterMounts(orchestrator.JobDefinition{RawMounts: []string{"gs://my-bkt;/data"}}); err == nil || !strings.Contains(err.Error(), "requires a GCP project (--project)") {
		t.Fatalf("programmatic GKE ValidateClusterMounts without ProjectID = %v, want requires a GCP project", err)
	}
	if progKC.GetCounts["csidrivers"] != 0 {
		t.Errorf("ValidateClusterMounts without ProjectID unexpectedly queried csidrivers: %v", progKC.GetCounts)
	}
	if err := progSM.ValidateClusterMounts(orchestrator.JobDefinition{ProjectID: "my-proj", RawMounts: []string{"gs://my-bkt;/data"}}); err == nil || !strings.Contains(err.Error(), gcsFuseCSIDriver) {
		t.Fatalf("programmatic GKE ValidateClusterMounts with missing CSI driver = %v, want %s error", err, gcsFuseCSIDriver)
	}
	progKC.Objects = map[string][]unstructured.Unstructured{"csidrivers": {testCSIDriverObject(gcsFuseCSIDriver)}}
	if err := progSM.ValidateClusterMounts(orchestrator.JobDefinition{ProjectID: "my-proj", RawMounts: []string{"gs://my-bkt;/data"}}); err != nil {
		t.Fatalf("programmatic GKE ValidateClusterMounts with installed CSI driver unexpected error: %v", err)
	}
	if progKC.GetCounts["csidrivers"] != 2 {
		t.Errorf("programmatic GKE csidrivers queries = %d, want 2", progKC.GetCounts["csidrivers"])
	}
}

func TestValidateClusterMounts_GCSFuseCSIDriverCheck(t *testing.T) {
	smMissing := (newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))).newStorageManager()
	err := smMissing.ValidateClusterMounts(orchestrator.JobDefinition{ProjectID: "my-proj", RawMounts: []string{"gs://my-bkt;/data"}})
	if err == nil || !strings.Contains(err.Error(), gcsFuseCSIDriver) || !strings.Contains(err.Error(), `"nfs://<server>/<export>;<dest>"`) {
		t.Fatalf("ValidateClusterMounts() with missing CSIDriver = %v, want CSIDriver error", err)
	}

	kcInstalled := &k8stest.MockKubeClient{
		Namespace: "default",
		Objects:   map[string][]unstructured.Unstructured{"csidrivers": {testCSIDriverObject(gcsFuseCSIDriver)}},
		GetCounts: map[string]int{},
	}
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.client.KubeClient = kcInstalled
	orc.projectID = "orc-proj"
	smInstalled := orc.newStorageManager()
	if err := smInstalled.ValidateClusterMounts(orchestrator.JobDefinition{RawMounts: []string{"gs://my-bkt;/data"}}); err != nil {
		t.Fatalf("ValidateClusterMounts() with installed CSIDriver unexpected error: %v", err)
	}
	if kcInstalled.GetCounts["csidrivers"] != 1 {
		t.Errorf("expected exactly 1 CSIDriver API read, got %v", kcInstalled.GetCounts)
	}
}

func TestCheckExistingGatewayPV_NFSReadOnlyQuantityAndPinnedContext(t *testing.T) {
	const pvName = "gcluster-nfs-10-0-0-1-export-abc123-default"
	const pvcName = "gcluster-nfs-10-0-0-1-export-abc123"

	renderedYAML := `apiVersion: v1
kind: PersistentVolume
metadata:
  name: ` + pvName + `
spec:
  storageClassName: ""
  capacity:
    storage: 1Ti
  nfs:
    path: /export
    server: 10.0.0.1
`

	// Equivalent capacity ("1024Gi" vs "1Ti") passes cleanly.
	equivObj := k8stest.UnstructuredFromJSON(t, `{"metadata":{"name":"`+pvName+`"},"spec":{"storageClassName":"","capacity":{"storage":"1024Gi"},"nfs":{"path":"/export","server":"10.0.0.1"}}}`)
	orcEquiv := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orcEquiv.client.KubeClient = &k8stest.MockKubeClient{
		Namespace: "default",
		Objects:   map[string][]unstructured.Unstructured{"persistentvolumes": {equivObj}},
	}
	smEquiv := orcEquiv.newStorageManager()
	if err := smEquiv.CheckExistingGatewayPV(pvName, pvcName, "default", renderedYAML, false); err != nil {
		t.Fatalf("expected 1024Gi vs 1Ti gateway PV capacity to match, got: %v", err)
	}

	// Existing PV with spec.nfs.readOnly: true conflicts and formats remediation commands with pinned --context.
	roObj := k8stest.UnstructuredFromJSON(t, `{"metadata":{"name":"`+pvName+`"},"spec":{"storageClassName":"","capacity":{"storage":"1Ti"},"nfs":{"path":"/export","server":"10.0.0.1","readOnly":true}}}`)
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.client.KubeClient = &k8stest.MockKubeClient{
		Namespace: "default",
		Objects:   map[string][]unstructured.Unstructured{"persistentvolumes": {roObj}},
	}
	orc.client.KubeContext = "gke_proj_loc_clus"
	smRO := orc.newStorageManager()
	err := smRO.CheckExistingGatewayPV(pvName, pvcName, "default", renderedYAML, false)
	if err == nil || !strings.Contains(err.Error(), "already exists with different settings") || !strings.Contains(err.Error(), "--context gke_proj_loc_clus") {
		t.Fatalf("expected spec.nfs.readOnly conflict with pinned --context, got: %v", err)
	}
}

func TestValidateClusterMounts_PVCStatesAndAccessModePriority(t *testing.T) {
	tests := []struct {
		name    string
		pvcJSON string
		nodes   int
		wantSub string
	}{
		{
			name:    "Terminating PVC rejected even while Bound",
			pvcJSON: `{"metadata":{"deletionTimestamp":"2026-11-18T00:00:00Z"},"spec":{"accessModes":["ReadWriteMany"]},"status":{"phase":"Bound","accessModes":["ReadWriteMany"]}}`,
			nodes:   1,
			wantSub: "is Terminating",
		},
		{
			name:    "Lost PVC rejected",
			pvcJSON: `{"spec":{"accessModes":["ReadWriteMany"]},"status":{"phase":"Lost"}}`,
			nodes:   1,
			wantSub: "is in Lost phase",
		},
		{
			name:    "Block volumeMode PVC rejected",
			pvcJSON: `{"spec":{"volumeMode":"Block","accessModes":["ReadWriteMany"]},"status":{"phase":"Bound","accessModes":["ReadWriteMany"]}}`,
			nodes:   1,
			wantSub: `volumeMode "Block"`,
		},
		{
			name:    "Pending WaitForFirstConsumer PVC allowed",
			pvcJSON: `{"spec":{"accessModes":["ReadWriteMany"]},"status":{"phase":"Pending"}}`,
			nodes:   2,
		},
		{
			name:    "status.accessModes takes precedence over spec.accessModes",
			pvcJSON: `{"spec":{"accessModes":["ReadWriteMany"]},"status":{"phase":"Bound","accessModes":["ReadWriteOnce"]}}`,
			nodes:   2,
			wantSub: "ReadWriteOnce",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
			orc.client.KubeClient = pvcKubeClientFromJSON(t, "default", "train-pvc", tc.pvcJSON)
			sm := orc.newStorageManager()
			err := sm.ValidateClusterMounts(orchestrator.JobDefinition{
				RawMounts:     []string{"train-pvc;/data"},
				NumSlices:     1,
				NodesPerSlice: tc.nodes,
			})
			if tc.wantSub == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("ValidateClusterMounts() = %v, want substring %q", err, tc.wantSub)
			}
		})
	}
}

func TestValidateToProcessMounts_StaticGCSFusePVCCacheHandoff(t *testing.T) {
	kc := &k8stest.MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"persistentvolumeclaims": {{Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "PersistentVolumeClaim",
				"metadata":   map[string]any{"name": "train-pvc", "namespace": "default"},
				"spec":       map[string]any{"volumeName": "static-gcs-pv", "storageClassName": "", "accessModes": []any{"ReadWriteMany"}},
				"status":     map[string]any{"phase": "Bound", "accessModes": []any{"ReadWriteMany"}},
			}}},
			"persistentvolumes": {testPVObject("static-gcs-pv", gcsFuseCSIDriver)},
		},
		GetCounts: map[string]int{},
	}
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.client.KubeClient = kc
	sm := orc.newStorageManager()
	job := orchestrator.JobDefinition{
		WorkloadName:  "static-gcs-job",
		RawMounts:     []string{"train-pvc/datasets;/mnt/data;ro", "train-pvc/checkpoints;/mnt/ckpt;rw"},
		NumSlices:     1,
		NodesPerSlice: 2,
	}

	if err := sm.ValidateClusterMounts(job); err != nil {
		t.Fatalf("ValidateClusterMounts() failed: %v", err)
	}
	mounts, _, err := sm.ProcessMounts(job.RawMounts, job)
	if err != nil {
		t.Fatalf("ProcessMounts() failed: %v", err)
	}
	if len(mounts) != 2 || !mounts[0].NeedsGCSFuseSidecar || !mounts[1].NeedsGCSFuseSidecar {
		t.Errorf("expected both subPath mounts to set NeedsGCSFuseSidecar=true from cached static PV handoff, got %+v", mounts)
	}
	// Exactly 2 API reads total: 1 get pvc (in ValidateClusterMounts) + 1 get pv (in ProcessMounts; 2nd subPath hits cache).
	totalCalls := kc.GetCounts["persistentvolumeclaims"] + kc.GetCounts["persistentvolumes"]
	if totalCalls != 2 || kc.GetCounts["persistentvolumeclaims"] != 1 || kc.GetCounts["persistentvolumes"] != 1 {
		t.Errorf("expected exactly 2 API reads (1 get pvc + 1 get pv), got %v", kc.GetCounts)
	}
}

func TestGCPPreflightClientReadsHierarchicalNamespace(t *testing.T) {
	handler := func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/b/hns-bkt"):
			_, _ = fmt.Fprint(w, `{"location":"US-CENTRAL1","locationType":"region","hierarchicalNamespace":{"enabled":true}}`)
		case strings.Contains(r.URL.Path, "/b/flat-bkt"):
			_, _ = fmt.Fprint(w, `{"location":"US-CENTRAL1","locationType":"region"}`)
		case strings.Contains(r.URL.Path, "/b/disabled-hns-bkt"):
			_, _ = fmt.Fprint(w, `{"location":"US-CENTRAL1","locationType":"region","hierarchicalNamespace":{"enabled":false}}`)
		default:
			http.Error(w, `{"error":{"code":404,"message":"not found"}}`, http.StatusNotFound)
		}
	}
	client, _ := newFakeGCPPreflightClient(t, handler)
	client.iam = func() (*iamapi.Service, error) {
		t.Fatal("iam client must not be initialized for bucketLocation")
		return nil, nil
	}
	client.crm = func() (*crm.Service, error) {
		t.Fatal("crm client must not be initialized for bucketLocation")
		return nil, nil
	}
	ctx := context.Background()

	hns, err := client.bucketLocation(ctx, "hns-bkt")
	if err != nil || !hns.HierarchicalNamespace {
		t.Fatalf("bucketLocation(hns-bkt) = %+v, %v; want HierarchicalNamespace=true", hns, err)
	}
	flat, err := client.bucketLocation(ctx, "flat-bkt")
	if err != nil || flat.HierarchicalNamespace {
		t.Fatalf("bucketLocation(flat-bkt) = %+v, %v; want HierarchicalNamespace=false", flat, err)
	}
	disabled, err := client.bucketLocation(ctx, "disabled-hns-bkt")
	if err != nil || disabled.HierarchicalNamespace {
		t.Fatalf("bucketLocation(disabled-hns-bkt) = %+v, %v; want HierarchicalNamespace=false", disabled, err)
	}
}

func TestGCPPreflightClientLazyServiceInitErrors(t *testing.T) {
	wantErr := errors.New("adc unavailable")
	client := &gcpPreflightClient{
		iam: func() (*iamapi.Service, error) { return nil, wantErr },
		crm: func() (*crm.Service, error) { return nil, wantErr },
	}
	ctx := context.Background()

	if _, err := client.projectNumber(ctx, "proj"); !errors.Is(err, wantErr) {
		t.Errorf("projectNumber() err = %v, want %v", err, wantErr)
	}
	if _, err := client.projectIAMBindings(ctx, "proj"); !errors.Is(err, wantErr) {
		t.Errorf("projectIAMBindings() err = %v, want %v", err, wantErr)
	}
	if _, err := client.rolePermissions(ctx, "projects/proj/roles/custom"); !errors.Is(err, wantErr) {
		t.Errorf("rolePermissions() err = %v, want %v", err, wantErr)
	}
}

func TestRunStorageProfilePreflightInlineFlatBucketWarns(t *testing.T) {
	t.Setenv("GCLUSTER_AIR_GAPPED", "")
	snapshot, _ := logging.CaptureForTesting(t)
	kc := storageClassKubeClient()
	client := &fakePreflightClient{
		numberErr: fmt.Errorf("projectNumber should not be called"),
		locations: map[string]bucketLocation{"flat-bkt": {Location: "US-CENTRAL1", LocationType: "region"}},
	}
	sm := newPreflightStorageManager(kc, client)

	if err := sm.RunStorageProfilePreflight([]string{"gs://flat-bkt/a;/a;options=implicit-dirs", "gs://flat-bkt/b;/b", "gs://flat-bkt/c;/c"}, "proj", "us-central1", false); err != nil {
		t.Fatalf("RunStorageProfilePreflight() unexpected error: %v", err)
	}
	_, errOut := snapshot()
	if strings.Count(errOut, "Bucket gs://flat-bkt") != 1 || !strings.Contains(errOut, ";options=implicit-dirs") || !strings.Contains(errOut, "implicit-dirs=false") {
		t.Errorf("expected single flat-bucket implicit-dirs warning with opt-out, got: %q", errOut)
	}
	if len(kc.GetCounts) != 0 || len(client.numberRequests) != 0 || len(client.bindingRequests) != 0 {
		t.Errorf("expected 0 cluster/IAM calls, got kc=%v numbers=%v bindings=%v", kc.GetCounts, client.numberRequests, client.bindingRequests)
	}
	if !reflect.DeepEqual(client.locationRequests, []string{"flat-bkt"}) {
		t.Errorf("locationRequests = %v, want [flat-bkt]", client.locationRequests)
	}
}

func TestRunStorageProfilePreflightInlineSkipsWarningWhenCovered(t *testing.T) {
	tests := []struct {
		name      string
		mounts    []string
		locations map[string]bucketLocation
		wantCalls []string
	}{
		{
			name:      "HNS bucket",
			mounts:    []string{"gs://hns-bkt;/data"},
			locations: map[string]bucketLocation{"hns-bkt": {Location: "US-CENTRAL1", LocationType: "region", HierarchicalNamespace: true}},
			wantCalls: []string{"hns-bkt"},
		},
		{
			name: "options implicit-dirs and explicit opt-out",
			mounts: []string{
				"gs://flat-bkt/a;/a;options=implicit-dirs",
				"gs://flat-bkt/b;/b;options=implicit-dirs=false",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GCLUSTER_AIR_GAPPED", "")
			snapshot, _ := logging.CaptureForTesting(t)
			client := &fakePreflightClient{locations: tt.locations}
			sm := newPreflightStorageManager(storageClassKubeClient(), client)

			if err := sm.RunStorageProfilePreflight(tt.mounts, "proj", "us-central1", false); err != nil {
				t.Fatalf("RunStorageProfilePreflight() unexpected error: %v", err)
			}
			if !reflect.DeepEqual(client.locationRequests, tt.wantCalls) {
				t.Errorf("locationRequests = %v, want %v", client.locationRequests, tt.wantCalls)
			}
			_, errOut := snapshot()
			if strings.Contains(errOut, "implicit-dirs") {
				t.Errorf("unexpected implicit-dirs warning: %q", errOut)
			}
		})
	}
}

func TestRunStorageProfilePreflightProfiledAndMixedFlatBucket(t *testing.T) {
	tests := []struct {
		name      string
		mounts    []string
		wantWarns int
	}{
		{
			name:      "profiled mount does not emit flat-bucket warning",
			mounts:    []string{"gs://flat-bkt;/data;profile=training"},
			wantWarns: 0,
		},
		{
			name:      "inline mount with options=profile:aiml-training still emits flat-bucket warning",
			mounts:    []string{"gs://flat-bkt;/raw;options=profile:aiml-training"},
			wantWarns: 1,
		},
		{
			name:      "mixed inline and profiled mount on same flat bucket memoizes lookup and warns once",
			mounts:    []string{"gs://flat-bkt;/raw", "gs://flat-bkt;/train;profile=training"},
			wantWarns: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GCLUSTER_AIR_GAPPED", "")
			snapshot, _ := logging.CaptureForTesting(t)
			client := &fakePreflightClient{
				number: 42,
				bindings: map[string][]iamBinding{
					"flat-bkt": {{Role: "roles/storage.admin", Members: []string{"serviceAccount:service-42@container-engine-robot.iam.gserviceaccount.com"}}},
				},
				locations: map[string]bucketLocation{"flat-bkt": {Location: "US-CENTRAL1", LocationType: "region"}},
			}
			sm := newPreflightStorageManager(storageClassKubeClient("gcsfusecsi-training"), client)

			if err := sm.RunStorageProfilePreflight(tt.mounts, "proj", "us-central1", false); err != nil {
				t.Fatalf("RunStorageProfilePreflight() unexpected error: %v", err)
			}
			if !reflect.DeepEqual(client.locationRequests, []string{"flat-bkt"}) {
				t.Errorf("locationRequests = %v, want single call [flat-bkt]", client.locationRequests)
			}
			_, errOut := snapshot()
			if got := strings.Count(errOut, "Bucket gs://flat-bkt"); got != tt.wantWarns {
				t.Errorf("flat-bucket warning count = %d, want %d; output: %q", got, tt.wantWarns, errOut)
			}
		})
	}
}

func TestRunStorageProfilePreflightInlineFlatBucketFailOpenAndDI(t *testing.T) {
	t.Setenv("GCLUSTER_AIR_GAPPED", "")

	t.Run("bucketLocation error fails open silently", func(t *testing.T) {
		snapshot, _ := logging.CaptureForTesting(t)
		client := &fakePreflightClient{locationErr: map[string]error{"flat-bkt": fmt.Errorf("googleapi: Error 403: forbidden")}}
		sm := newPreflightStorageManager(storageClassKubeClient(), client)

		if err := sm.RunStorageProfilePreflight([]string{"gs://flat-bkt;/data"}, "proj", "us-central1", false); err != nil {
			t.Fatalf("RunStorageProfilePreflight() must fail open, got: %v", err)
		}
		if !reflect.DeepEqual(client.locationRequests, []string{"flat-bkt"}) {
			t.Errorf("locationRequests = %v, want [flat-bkt]", client.locationRequests)
		}
		_, errOut := snapshot()
		if strings.Contains(errOut, "implicit-dirs") {
			t.Errorf("expected no flat-bucket warning on API error, got: %q", errOut)
		}
	})

	t.Run("empty projectID skips cloud calls", func(t *testing.T) {
		client := &fakePreflightClient{locationErr: map[string]error{"flat-bkt": fmt.Errorf("should not be called")}}
		sm := newPreflightStorageManager(storageClassKubeClient(), client)

		if err := sm.RunStorageProfilePreflight([]string{"gs://flat-bkt;/data"}, "", "us-central1", false); err != nil {
			t.Fatalf("RunStorageProfilePreflight() unexpected error: %v", err)
		}
		if len(client.locationRequests) != 0 {
			t.Errorf("expected 0 cloud calls for empty projectID, got %v", client.locationRequests)
		}
	})

	t.Run("orchestrator preflightClient seam is inherited by StorageManager", func(t *testing.T) {
		snapshot, _ := logging.CaptureForTesting(t)
		client := &fakePreflightClient{locations: map[string]bucketLocation{"flat-bkt": {Location: "US-CENTRAL1", LocationType: "region"}}}
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(map[string][]shell.CommandResult{}))
		orc.preflightClient = client
		sm := orc.newStorageManager()

		if err := sm.RunStorageProfilePreflight([]string{"gs://flat-bkt;/data"}, "proj", "us-central1", false); err != nil {
			t.Fatalf("RunStorageProfilePreflight() unexpected error: %v", err)
		}
		if !reflect.DeepEqual(client.locationRequests, []string{"flat-bkt"}) {
			t.Errorf("expected StorageManager to inherit orchestrator.preflightClient, got %v", client.locationRequests)
		}
		_, errOut := snapshot()
		if !strings.Contains(errOut, ";options=implicit-dirs") {
			t.Errorf("expected flat-bucket warning via orchestrator.preflightClient, got: %q", errOut)
		}
	})
}

func TestRunStorageProfilePreflightMixedDryRunAndAirGapped(t *testing.T) {
	t.Run("dry-run missing StorageClass skips profile checks but warns on inline flat bucket", func(t *testing.T) {
		t.Setenv("GCLUSTER_AIR_GAPPED", "")
		snapshot, _ := logging.CaptureForTesting(t)
		client := &fakePreflightClient{
			numberErr: fmt.Errorf("must not query projectNumber when StorageClass is absent"),
			locations: map[string]bucketLocation{
				"flat-bkt":    {Location: "US-CENTRAL1", LocationType: "region"},
				"profile-bkt": {Location: "US-EAST1", LocationType: "region"},
			},
		}
		sm := newPreflightStorageManager(storageClassKubeClient(), client)

		mounts := []string{"gs://flat-bkt;/raw", "gs://profile-bkt;/train;profile=training"}
		if err := sm.RunStorageProfilePreflight(mounts, "proj", "us-central1", true); err != nil {
			t.Fatalf("RunStorageProfilePreflight() unexpected error: %v", err)
		}
		if len(client.numberRequests) != 0 || !reflect.DeepEqual(client.locationRequests, []string{"flat-bkt"}) {
			t.Errorf("got numbers=%v locations=%v, want [] and [flat-bkt]", client.numberRequests, client.locationRequests)
		}
		_, errOut := snapshot()
		if strings.Count(errOut, "Bucket gs://flat-bkt") != 1 {
			t.Errorf("expected single flat-bucket warning, got: %q", errOut)
		}
	})

	t.Run("bucketLocation error is memoized across profile and inline checks", func(t *testing.T) {
		t.Setenv("GCLUSTER_AIR_GAPPED", "")
		client := &fakePreflightClient{
			number:      42,
			locationErr: map[string]error{"flat-bkt": fmt.Errorf("googleapi: Error 403: forbidden")},
		}
		sm := newPreflightStorageManager(storageClassKubeClient("gcsfusecsi-training"), client)

		mounts := []string{"gs://flat-bkt;/raw", "gs://flat-bkt;/train;profile=training"}
		if err := sm.RunStorageProfilePreflight(mounts, "proj", "us-central1", false); err != nil {
			t.Fatalf("RunStorageProfilePreflight() unexpected error: %v", err)
		}
		if !reflect.DeepEqual(client.locationRequests, []string{"flat-bkt"}) {
			t.Errorf("locationRequests = %v, want single memoized error call [flat-bkt]", client.locationRequests)
		}
	})

	t.Run("air-gapped environment skips cloud preflight", func(t *testing.T) {
		t.Setenv("GCLUSTER_AIR_GAPPED", "true")
		client := &fakePreflightClient{locationErr: map[string]error{"flat-bkt": fmt.Errorf("should not be called")}}
		sm := newPreflightStorageManager(storageClassKubeClient(), client)

		if err := sm.RunStorageProfilePreflight([]string{"gs://flat-bkt;/data"}, "proj", "us-central1", false); err != nil {
			t.Fatalf("RunStorageProfilePreflight() unexpected error: %v", err)
		}
		if len(client.locationRequests) != 0 {
			t.Errorf("expected 0 cloud calls in air-gapped mode, got %v", client.locationRequests)
		}
	})

	t.Run("client init failure fails open silently for inline mounts and warns for profile mounts", func(t *testing.T) {
		t.Setenv("GCLUSTER_AIR_GAPPED", "")
		t.Setenv("STORAGE_EMULATOR_HOST", "")
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(t.TempDir(), "missing-adc.json"))
		t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")

		snapshotInline, restoreInline := logging.CaptureForTesting(t)
		sm := newTestOrchestrator().newStorageManager()
		if err := sm.RunStorageProfilePreflight([]string{"gs://flat-bkt;/data"}, "proj", "us-central1", false); err != nil {
			t.Fatalf("inline RunStorageProfilePreflight() unexpected error: %v", err)
		}
		_, inlineErrOut := snapshotInline()
		restoreInline()
		if inlineErrOut != "" {
			t.Errorf("expected silent fail-open for inline mount when ADC fails, got: %q", inlineErrOut)
		}

		snapshotProfile, _ := logging.CaptureForTesting(t)
		if err := sm.RunStorageProfilePreflight([]string{"gs://bkt;/data;profile=training"}, "proj", "us-central1", false); err != nil {
			t.Fatalf("profile RunStorageProfilePreflight() unexpected error: %v", err)
		}
		if _, errOut := snapshotProfile(); !strings.Contains(errOut, "Skipping Cloud Storage pre-flight checks for storage profile mounts") {
			t.Errorf("expected profile warning on client init failure, got: %q", errOut)
		}
	})
}

func TestInlineGCSSubPathUsesOnlyDir(t *testing.T) {
	sm := withCloud(&gkeCloudMounts{})
	mounts := []string{
		"gs://shared/a;/a",
		"gs://shared/b;/b;rw;options=implicit-dirs",
		"gs://shared/a//b///;/nested",
		"gs://shared/ckpt/2026-04-14T12:00:00Z;/ckpt",
		"gs://shared/k=v;/kv",
	}
	infos, manifests, err := sm.ProcessMounts(mounts, orchestrator.JobDefinition{})
	if err != nil {
		t.Fatalf("ProcessMounts() unexpected error: %v", err)
	}
	if len(manifests) != 0 {
		t.Fatalf("expected 0 generated manifests for inline mounts, got %d", len(manifests))
	}
	wantOpts := []string{
		"only-dir=a",
		"implicit-dirs,only-dir=b",
		"only-dir=a/b",
		"only-dir=ckpt/2026-04-14T12:00:00Z",
		"only-dir=k=v",
	}
	for i, want := range wantOpts {
		if infos[i].Options != want || infos[i].SubPath != "" {
			t.Errorf("mount[%d]: Options=%q SubPath=%q, want Options=%q SubPath=\"\"", i, infos[i].Options, infos[i].SubPath, want)
		}
	}

	opts := &k8s.ManifestOptions{}
	addVolumeOptions(opts, infos)
	if strings.Contains(opts.VolumeMountsYAML, "subPath:") {
		t.Errorf("inline GCS subpath mounts must not emit volumeMount subPath:\n%s", opts.VolumeMountsYAML)
	}

	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(map[string][]shell.CommandResult{}))
	manifest, err := orc.generateGKEManifest(k8s.ManifestOptions{
		WorkloadName:     "only-dir-job",
		FullImageName:    "busybox:latest",
		CommandToRun:     "ls /a /b",
		NumSlices:        1,
		NodesPerSlice:    1,
		ComputeType:      "n2-standard-4",
		MachineType:      "n2-standard-4",
		ClusterLocation:  "us-central1-a",
		GCSFuseEnabled:   opts.GCSFuseEnabled,
		VolumesYAML:      opts.VolumesYAML,
		VolumeMountsYAML: opts.VolumeMountsYAML,
	}, k8s.JobProfile{IsCPUMachine: true, CapacityCount: 4})
	if err != nil {
		t.Fatalf("generateGKEManifest() unexpected error: %v", err)
	}
	if err := k8s.ValidateJobSetManifest(manifest); err != nil {
		t.Fatalf("k8s.ValidateJobSetManifest() rejected inline only-dir JobSet: %v\n%s", err, manifest)
	}
	assertDecodedInlineOnlyDir(t, manifest, wantOpts)

	// Profiled mount still allows comma-containing subpaths via Kubernetes volumeMount subPath.
	profInfos, _, err := sm.ProcessMounts([]string{"gs://logs/a,b;/logs;profile=training"}, orchestrator.JobDefinition{})
	if err != nil {
		t.Fatalf("profiled comma subpath unexpected error: %v", err)
	}
	if profInfos[0].SubPath != "a,b" {
		t.Errorf("profiled SubPath = %q, want \"a,b\"", profInfos[0].SubPath)
	}
}

func assertDecodedInlineOnlyDir(t *testing.T, manifest string, wantOpts []string) {
	t.Helper()
	_, templates := parseStrictJobSetTemplates(t, manifest)
	if len(templates) == 0 {
		t.Fatal("expected at least one decoded JobTemplateSpec from JobSet manifest")
	}
	for _, tmpl := range templates {
		podSpec := tmpl.Spec.Template.Spec
		volOpts := map[string]string{}
		for _, v := range podSpec.Volumes {
			if v.CSI != nil {
				volOpts[v.Name] = v.CSI.VolumeAttributes["mountOptions"]
			}
		}
		vmSubPath := map[string]string{}
		for _, vm := range podSpec.Containers[0].VolumeMounts {
			vmSubPath[vm.Name] = vm.SubPath
		}
		for i, want := range wantOpts {
			name := fmt.Sprintf("vol-%d", i)
			if got := volOpts[name]; got != want {
				t.Errorf("decoded volume %q CSI.VolumeAttributes[mountOptions] = %q, want %q", name, got, want)
			}
			if got := vmSubPath[name]; got != "" {
				t.Errorf("decoded volumeMount %q SubPath = %q, want empty", name, got)
			}
		}
	}
}

func TestGCSFuseProfile_OptionOrderIndependentGatewayAndDuplicateCheck(t *testing.T) {
	sm := withCloud(&gkeCloudMounts{})
	if err := sm.ValidateJobMounts([]string{
		"gs://shared;/d1;profile=training;options=implicit-dirs,uid=1000",
		"gs://shared;/d2;profile=training;options=uid=1000, implicit-dirs",
	}); err == nil || !strings.Contains(err.Error(), "duplicate volume source: gs://shared") {
		t.Errorf("ValidateMounts(reordered profile options) = %v, want duplicate volume source: gs://shared", err)
	}

	infos, manifests, err := sm.ProcessMounts([]string{
		"gs://shared/a;/d1;ro;profile=training;options=uid=1000,implicit-dirs,uid=1000",
		"gs://shared/b;/d2;rw;profile=training;options=implicit-dirs, uid=1000",
	}, orchestrator.JobDefinition{})
	if err != nil {
		t.Fatalf("ProcessMounts() unexpected error: %v", err)
	}
	if len(manifests) != 1 || infos[0].Name != infos[1].Name || infos[0].Source != infos[1].Source {
		t.Fatalf("reordered options= must share one gateway: got %d manifests, volumes %q/%q, claims %q/%q",
			len(manifests), infos[0].Name, infos[1].Name, infos[0].Source, infos[1].Source)
	}
	docs := k8stest.SplitManifestDocs(t, manifests[0])
	pv := k8stest.FindDoc(t, docs, "PersistentVolume")
	pvc := k8stest.FindDoc(t, docs, "PersistentVolumeClaim")
	mountOptions, _ := k8stest.Nested(t, pv, "spec", "mountOptions").([]interface{})
	if !reflect.DeepEqual(mountOptions, []interface{}{"implicit-dirs", "uid=1000"}) {
		t.Errorf("PV spec.mountOptions = %v, want [implicit-dirs uid=1000]", mountOptions)
	}
	if gotClaim := k8stest.NestedString(t, pv, "spec", "claimRef", "name"); gotClaim != infos[0].Source || k8stest.NestedString(t, pvc, "metadata", "name") != infos[0].Source {
		t.Errorf("PV claimRef.name=%q PVC name=%q, want %q", gotClaim, k8stest.NestedString(t, pvc, "metadata", "name"), infos[0].Source)
	}
}

func TestGCSFuseProfile_CheckpointingReadOnlyWarns(t *testing.T) {
	sm := withCloud(&gkeCloudMounts{})

	t.Run("checkpointing ro warns once on ProcessMounts for subpath and bare bucket", func(t *testing.T) {
		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		mounts := []string{
			"gs://ckpt-bucket/run1;/ckpt;profile=checkpointing",
			"gs://bare-ckpt;/ckpt2;ro;profile=checkpointing",
		}
		if err := sm.ValidateJobMounts(mounts); err != nil {
			t.Fatalf("ValidateMounts() unexpected error: %v", err)
		}
		if _, warnOut := snap(); warnOut != "" {
			t.Errorf("ValidateMounts must not warn (would duplicate ProcessMounts warning), got: %q", warnOut)
		}
		if _, _, err := sm.ProcessMounts(mounts, orchestrator.JobDefinition{}); err != nil {
			t.Fatalf("ProcessMounts() unexpected error: %v", err)
		}
		_, warnOut := snap()
		for _, want := range []string{`"gs://ckpt-bucket/run1"`, `"/ckpt"`, `"gs://bare-ckpt"`, `"/ckpt2"`, "replacing ';ro' if present"} {
			if !strings.Contains(warnOut, want) {
				t.Errorf("expected %s in checkpointing warning, got: %q", want, warnOut)
			}
		}
	})

	t.Run("checkpointing rw and training ro do not warn", func(t *testing.T) {
		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		mounts := []string{
			"gs://ckpt-bucket/run1;/ckpt;rw;profile=checkpointing",
			"gs://data-bucket;/data;ro;profile=training",
		}
		if _, _, err := sm.ProcessMounts(mounts, orchestrator.JobDefinition{}); err != nil {
			t.Fatalf("ProcessMounts() unexpected error: %v", err)
		}
		if _, warnOut := snap(); warnOut != "" {
			t.Errorf("expected no warnings, got: %q", warnOut)
		}
	})
}

func assertSharedInlineCSIVolume(t *testing.T, manifest string, wantAttrs map[string]string, wantROByPath map[string]bool) {
	t.Helper()
	if err := k8s.ValidateJobSetManifest(manifest); err != nil {
		t.Fatalf("k8s.ValidateJobSetManifest() failed: %v\n%s", err, manifest)
	}
	_, templates := parseStrictJobSetTemplates(t, manifest)
	if len(templates) == 0 {
		t.Fatal("expected at least one decoded JobTemplateSpec")
	}
	for _, tmpl := range templates {
		assertPodSpecSharedInlineCSI(t, tmpl.Spec.Template.Spec, wantAttrs, wantROByPath)
	}
}

func assertPodSpecSharedInlineCSI(t *testing.T, podSpec corev1.PodSpec, wantAttrs map[string]string, wantROByPath map[string]bool) {
	t.Helper()
	if len(podSpec.Volumes) != 2 { // vol-0 + dshm
		t.Fatalf("expected 1 GCS volume (+ dshm), got %d: %+v", len(podSpec.Volumes), podSpec.Volumes)
	}
	var csiRO *bool
	for _, v := range podSpec.Volumes {
		if v.Name == "vol-0" && v.CSI != nil {
			csiRO = v.CSI.ReadOnly
			if !reflect.DeepEqual(v.CSI.VolumeAttributes, wantAttrs) {
				t.Errorf("CSI volumeAttributes = %v, want %v", v.CSI.VolumeAttributes, wantAttrs)
			}
		}
	}
	if csiRO == nil || *csiRO {
		t.Errorf("shared CSI volume readOnly = %v, want false when any mount is rw", csiRO)
	}
	roByPath := map[string]bool{}
	for _, vm := range podSpec.Containers[0].VolumeMounts {
		if vm.Name == "vol-0" {
			roByPath[vm.MountPath] = vm.ReadOnly
		}
	}
	if !reflect.DeepEqual(roByPath, wantROByPath) {
		t.Errorf("volumeMount readOnly by path = %v, want %v", roByPath, wantROByPath)
	}
}

func TestInlineGCSMount_ReadOnlyAndReadWriteShareOneCSIVolume(t *testing.T) {
	sm := newTestOrchestrator().newStorageManager()

	t.Run("ro then rw shares one rw CSI volume with sorted options and single warning", func(t *testing.T) {
		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		mounts := []string{
			"gs://shared/ckpt;/mnt/ckpt-ro;ro;options=uid=1000,implicit-dirs;attributes=anywhereCacheTTL=1h,a=1",
			"gs://shared;/mnt/ckpt-rw;rw;options=only-dir=ckpt,uid=1000,implicit-dirs;attributes=a=1,anywhereCacheTTL=1h",
		}
		if err := sm.ValidateJobMounts(mounts); err != nil {
			t.Fatalf("ValidateMounts() unexpected error: %v", err)
		}
		infos, manifests, err := sm.ProcessMounts(mounts, orchestrator.JobDefinition{})
		if err != nil {
			t.Fatalf("ProcessMounts() unexpected error: %v", err)
		}
		if len(manifests) != 0 || infos[0].Name != "vol-0" || infos[1].Name != "vol-0" {
			t.Fatalf("expected 0 manifests and shared vol-0, got %d manifests and %q/%q", len(manifests), infos[0].Name, infos[1].Name)
		}
		if _, warnOut := snap(); strings.Count(warnOut, "anywhereCacheTTL") != 1 {
			t.Errorf("expected profile-only attribute warning once for shared inline volume, got: %q", warnOut)
		}

		opts := &k8s.ManifestOptions{}
		addVolumeOptions(opts, infos)
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(map[string][]shell.CommandResult{}))
		manifest, err := orc.generateGKEManifest(k8s.ManifestOptions{
			WorkloadName:     "shared-inline-gcs",
			FullImageName:    "busybox:latest",
			CommandToRun:     "true",
			NumSlices:        1,
			NodesPerSlice:    1,
			ComputeType:      "n2-standard-4",
			MachineType:      "n2-standard-4",
			ClusterLocation:  "us-central1-a",
			GCSFuseEnabled:   opts.GCSFuseEnabled,
			VolumesYAML:      opts.VolumesYAML,
			VolumeMountsYAML: opts.VolumeMountsYAML,
		}, k8s.JobProfile{IsCPUMachine: true, CapacityCount: 4})
		if err != nil {
			t.Fatalf("generateGKEManifest() unexpected error: %v", err)
		}
		assertSharedInlineCSIVolume(t, manifest, map[string]string{
			"bucketName":       "shared",
			"mountOptions":     "implicit-dirs,only-dir=ckpt,uid=1000",
			"a":                "1",
			"anywhereCacheTTL": "1h",
		}, map[string]bool{
			"/mnt/ckpt-ro": true,
			"/mnt/ckpt-rw": false,
		})
	})

	t.Run("pure ro mount keeps CSI readOnly true and divergent bucket options or attributes stay separate", func(t *testing.T) {
		infos, _, err := sm.ProcessMounts([]string{
			"gs://shared/a;/mnt/a;ro;options=implicit-dirs;attributes=k=1",
			"gs://shared/a;/mnt/b;ro;attributes=k=1",
			"gs://other/a;/mnt/c;ro;attributes=k=1",
			"gs://shared/a;/mnt/d;ro;attributes=k=2",
			"gs://shared/a;/mnt/e;ro;attributes=a=1 b:2",
			"gs://shared/a;/mnt/f;rw;attributes=a=1,b=2",
		}, orchestrator.JobDefinition{})
		if err != nil {
			t.Fatalf("ProcessMounts() unexpected error: %v", err)
		}
		seenNames := map[string]bool{}
		for _, info := range infos {
			if seenNames[info.Name] {
				t.Fatalf("divergent inline mounts unexpectedly shared volume %q: %+v", info.Name, infos)
			}
			seenNames[info.Name] = true
		}
		opts := &k8s.ManifestOptions{}
		addVolumeOptions(opts, infos[:1])
		if !strings.Contains(opts.VolumesYAML, "readOnly: true") {
			t.Errorf("pure ro inline CSI volume must keep readOnly: true, got:\n%s", opts.VolumesYAML)
		}
	})
}

func TestGatewaySpecHash_Invariance(t *testing.T) {
	// Pin deterministic gateway names/hashes across upgrades (depends on existingGatewayPV field tags).
	if got := gatewayNameFor(t, profileStorageManager(t.TempDir()), "gs://bkt;/data;profile=training"); got != "gcluster-gcsfuse-bkt-training-b2469c" {
		t.Errorf("gatewayNameFor(gs://bkt training) = %q, want gcluster-gcsfuse-bkt-training-b2469c", got)
	}
	nfsYAML := "apiVersion: v1\nkind: PersistentVolume\nspec:\n  storageClassName: \"\"\n  capacity:\n    storage: 1Ti\n  nfs:\n    path: /export\n    server: 10.0.0.1\n"
	hash1, err := k8s.GatewaySpecHash(nfsYAML)
	if err != nil {
		t.Fatalf("gatewaySpecHash(nfs) err = %v", err)
	}
	hash2, err := k8s.GatewaySpecHash(nfsYAML)
	if err != nil || hash1 != hash2 || len(hash1) != 6 {
		t.Fatalf("gatewaySpecHash(nfs) unstable: %q vs %q (err=%v)", hash1, hash2, err)
	}
	nfsROYAML := nfsYAML + "    readOnly: true\n"
	hashRO, err := k8s.GatewaySpecHash(nfsROYAML)
	if err != nil || hashRO == hash1 {
		t.Errorf("gatewaySpecHash(nfs readOnly=true) = %q (err=%v), want distinct from %q", hashRO, err, hash1)
	}
}

func TestStorageManager_BareUninitializedSkips(t *testing.T) {
	renderedYAML := "apiVersion: v1\nkind: PersistentVolume\nmetadata:\n  name: pv-a\nspec:\n  storageClassName: \"\"\n  capacity:\n    storage: 1Ti\n  nfs:\n    path: /export\n    server: 10.0.0.1\n"

	// Bare orchestrator (no kubeClient, no kubeContext) skips cleanly for unit-test callers.
	bareOrc := newTestOrchestrator(func(o *GKEOrchestrator) {
		o.client.Namespace = "default"
	})
	bareSM := bareOrc.newStorageManager()
	if err := bareSM.CheckExistingGatewayPV("pv-a", "pvc-a", "default", renderedYAML, false); err != nil {
		t.Errorf("bare checkExistingGatewayPV() err = %v, want nil", err)
	}
	if err := bareSM.ValidateClusterMounts(orchestrator.JobDefinition{ProjectID: "proj", RawMounts: []string{"train-pvc;/data", "gs://bkt;/gcs"}, NumSlices: 1, NodesPerSlice: 1}); err != nil {
		t.Errorf("bare ValidateClusterMounts() err = %v, want nil", err)
	}
	if found, err := newTestCloud(bareOrc).validateStorageClassesExist(bareSM, []profileMount{{Profile: "gcsfusecsi-training"}}, false); !found || err != nil {
		t.Errorf("bare validateStorageClassesExist() = (%v, %v), want (true, nil)", found, err)
	}
}

func TestStorageManager_ClientInitErrorsFailFast(t *testing.T) {
	renderedYAML := "apiVersion: v1\nkind: PersistentVolume\nmetadata:\n  name: pv-a\nspec:\n  storageClassName: \"\"\n  capacity:\n    storage: 1Ti\n  nfs:\n    path: /export\n    server: 10.0.0.1\n"

	// Real client-init failure (pinned kubeContext + unreadable kubeconfig) MUST fail fast and loud on live PV/PVC/StorageClass preflights.
	initErr := errors.New("corrupt kubeconfig")
	brokenOrc := newTestOrchestrator(func(o *GKEOrchestrator) {
		o.client.Namespace = "default"
		o.client.KubeContext = "gke_proj_loc_clus"
		o.client.KubeconfigLoader = func() (*clientcmdapi.Config, error) { return nil, initErr }
	})
	brokenSM := brokenOrc.newStorageManager()
	if err := brokenSM.CheckExistingGatewayPV("pv-a", "pvc-a", "default", renderedYAML, false); !errors.Is(err, initErr) || !strings.Contains(err.Error(), "gateway PV") {
		t.Errorf("broken checkExistingGatewayPV() err = %v, want wrapped %v mentioning gateway PV", err, initErr)
	}
	if err := brokenSM.ValidateClusterMounts(orchestrator.JobDefinition{RawMounts: []string{"train-pvc;/data"}, NumSlices: 1, NodesPerSlice: 1}); !errors.Is(err, initErr) || !strings.Contains(err.Error(), "PVC mount validation") {
		t.Errorf("broken ValidateClusterMounts(pvc) err = %v, want wrapped %v with PVC mount validation", err, initErr)
	}
	brokenCloud := newTestCloud(brokenOrc)
	if _, err := brokenCloud.validateStorageClassesExist(brokenSM, []profileMount{{Profile: "gcsfusecsi-training"}}, false); !errors.Is(err, initErr) {
		t.Errorf("broken validateStorageClassesExist(live) err = %v, want wrapped %v", err, initErr)
	}
	if found, err := brokenCloud.validateStorageClassesExist(brokenSM, []profileMount{{Profile: "gcsfusecsi-training"}}, true); !found || err != nil {
		t.Errorf("broken validateStorageClassesExist(dryRun) = (%v, %v), want (true, nil)", found, err)
	}
}

func TestValidateGCSFuseCSIDriverInstalled_FailClosedAndForbidden(t *testing.T) {
	// Broken kube client fails fast on live gs:// CSI check.
	initErr := errors.New("corrupt kubeconfig")
	brokenOrc := newTestOrchestrator(func(o *GKEOrchestrator) {
		o.client.Namespace = "default"
		o.client.KubeContext = "gke_proj_loc_clus"
		o.client.KubeconfigLoader = func() (*clientcmdapi.Config, error) { return nil, initErr }
	})
	if err := (brokenOrc.newStorageManager()).ValidateClusterMounts(orchestrator.JobDefinition{ProjectID: "proj", RawMounts: []string{"gs://bkt;/gcs"}, NumSlices: 1, NodesPerSlice: 1}); !errors.Is(err, initErr) || !strings.Contains(err.Error(), "CSI driver") {
		t.Errorf("broken ValidateClusterMounts(gs://) err = %v, want wrapped %v mentioning CSI driver", err, initErr)
	}

	// Transient 503 fails fast; 403 warns and proceeds; 404 fails with not-installed guidance.
	orc503 := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc503.client.KubeClient = &k8stest.MockKubeClient{
		GetErrs: map[string]error{"csidrivers": apierrors.NewServiceUnavailable("apiserver busy")},
	}
	if err := newTestCloud(orc503).ValidateCloudMounts(orc503.newStorageManager(), "proj", []string{"gs://bkt"}); !apierrors.IsServiceUnavailable(err) {
		t.Errorf("validateGCSFuseCSIDriverInstalled(503) err = %v, want ServiceUnavailable", err)
	}

	orc403 := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc403.client.KubeClient = &k8stest.MockKubeClient{
		GetErrs: map[string]error{"csidrivers": apierrors.NewForbidden(k8s.CSIDriverGVR.GroupResource(), gcsFuseCSIDriver, errors.New("denied"))},
	}
	snap403, restore403 := logging.CaptureForTesting(t)
	err403 := newTestCloud(orc403).ValidateCloudMounts(orc403.newStorageManager(), "proj", []string{"gs://bkt"})
	_, warn403 := snap403()
	restore403()
	if err403 != nil || !strings.Contains(warn403, "Could not verify CSI driver") {
		t.Errorf("validateGCSFuseCSIDriverInstalled(403) = (%v, warn=%q), want (nil, warning)", err403, warn403)
	}

	orc404 := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc404.client.KubeClient = &k8stest.MockKubeClient{
		GetErrs: map[string]error{"csidrivers": apierrors.NewNotFound(k8s.CSIDriverGVR.GroupResource(), gcsFuseCSIDriver)},
	}
	if err := newTestCloud(orc404).ValidateCloudMounts(orc404.newStorageManager(), "proj", []string{"gs://bkt"}); err == nil || !strings.Contains(err.Error(), "not installed on this cluster") {
		t.Errorf("validateGCSFuseCSIDriverInstalled(404) err = %v, want not-installed error", err)
	}
}

func TestGKECloudMounts_ValidateCloudMountsEdgeCases(t *testing.T) {
	// Empty or unrecognized cloud mount list returns nil without touching cluster or project.
	noopExec := k8stest.NewMockExecutor(nil)
	orcNoop := newTestGKEOrchestrator(noopExec)
	for _, cloudMounts := range [][]string{nil, {}, {"s3://other"}} {
		if err := newTestCloud(orcNoop).ValidateCloudMounts(orcNoop.newStorageManager(), "", cloudMounts); err != nil {
			t.Fatalf("ValidateCloudMounts(%v) err = %v, want nil", cloudMounts, err)
		}
	}
	if len(noopExec.Calls) != 0 {
		t.Errorf("ValidateCloudMounts(empty/unrecognized) calls = %v, want 0", noopExec.Calls)
	}

	// Filestore mounts run PV create RBAC preflight inside gkeCloudMounts.ValidateCloudMounts.
	fsAllowExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		k8stest.NFSCanICmd: {{ExitCode: 0, Stdout: "yes\n"}},
	})
	orcFSAllow := newTestGKEOrchestrator(fsAllowExec)
	if err := newTestCloud(orcFSAllow).ValidateCloudMounts(orcFSAllow.newStorageManager(), "proj", []string{"filestore://myinst/share"}); err != nil {
		t.Errorf("ValidateCloudMounts(filestore:// allow) err = %v, want nil", err)
	}
	if wantCalls := []string{k8stest.NFSCanICmd}; !slices.Equal(fsAllowExec.Calls, wantCalls) {
		t.Errorf("ValidateCloudMounts(filestore:// allow) calls = %v, want %v", fsAllowExec.Calls, wantCalls)
	}
	fsDenyExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		k8stest.NFSCanICmd: {{ExitCode: 1, Stdout: "no\n"}},
	})
	orcFSDeny := newTestGKEOrchestrator(fsDenyExec)
	k8stest.AssertErrContains(t, newTestCloud(orcFSDeny).ValidateCloudMounts(orcFSDeny.newStorageManager(), "proj", []string{"filestore://myinst/share"}), "returned no")
	if wantCalls := []string{k8stest.NFSCanICmd}; !slices.Equal(fsDenyExec.Calls, wantCalls) {
		t.Errorf("ValidateCloudMounts(filestore:// deny) calls = %v, want %v", fsDenyExec.Calls, wantCalls)
	}

	// Both filestore:// (first) and gs:// with g.projectID fallback run CSI check + Filestore RBAC;
	// combining with nfs:// in ValidateClusterMounts caches nfsAuthChecked so auth can-i runs once.
	bothExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		k8stest.NFSCanICmd: {{ExitCode: 0, Stdout: "yes\n"}},
	})
	orcBoth := newTestGKEOrchestrator(bothExec)
	orcBoth.projectID = "cluster-proj"
	orcBoth.client.KubeClient = &k8stest.MockKubeClient{
		Objects: map[string][]unstructured.Unstructured{
			"csidrivers": {{Object: map[string]any{"metadata": map[string]any{"name": gcsFuseCSIDriver}}}},
		},
	}
	if err := orcBoth.newStorageManager().ValidateClusterMounts(orchestrator.JobDefinition{
		RawMounts: []string{"filestore://myinst/share;/fs", "gs://bkt;/gcs", "nfs://10.0.0.1/export;/nfs"},
	}); err != nil {
		t.Fatalf("ValidateClusterMounts(filestore+gs+nfs) err = %v, want nil", err)
	}
	if wantCalls := []string{k8stest.NFSCanICmd}; !slices.Equal(bothExec.Calls, wantCalls) {
		t.Errorf("ValidateClusterMounts(filestore+gs+nfs) auth can-i calls = %v, want %v (cached)", bothExec.Calls, wantCalls)
	}

	// CSI driver error short-circuits before Filestore PV create RBAC check.
	csiFailExec := k8stest.NewMockExecutor(nil)
	orcCSIFail := newTestGKEOrchestrator(csiFailExec)
	orcCSIFail.client.KubeClient = &k8stest.MockKubeClient{
		GetErrs: map[string]error{"csidrivers": apierrors.NewNotFound(k8s.CSIDriverGVR.GroupResource(), gcsFuseCSIDriver)},
	}
	if err := newTestCloud(orcCSIFail).ValidateCloudMounts(orcCSIFail.newStorageManager(), "proj", []string{"filestore://myinst/share", "gs://bkt"}); err == nil || !strings.Contains(err.Error(), "not installed on this cluster") {
		t.Errorf("ValidateCloudMounts(filestore+gs, missing CSI) err = %v, want CSI not-installed error", err)
	}
	if len(csiFailExec.Calls) != 0 {
		t.Errorf("CSI error should short-circuit before auth can-i, got calls %v", csiFailExec.Calls)
	}
}

func TestValidateStorageClassesExist_DryRun503Warning(t *testing.T) {
	orcSC503 := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orcSC503.client.KubeClient = &k8stest.MockKubeClient{
		GetErrs: map[string]error{"storageclasses": apierrors.NewServiceUnavailable("apiserver busy")},
	}
	snap, restore := logging.CaptureForTesting(t)
	found, err := newTestCloud(orcSC503).validateStorageClassesExist(orcSC503.newStorageManager(), []profileMount{{Profile: "gcsfusecsi-training"}}, true)
	_, warnOut := snap()
	restore()
	if !found || err != nil {
		t.Errorf("validateStorageClassesExist(dryRun 503) = (%v, %v), want (true, nil)", found, err)
	}
	if !strings.Contains(warnOut, "dry run") {
		t.Errorf("expected dry run warning wording on 503, got:\n%s", warnOut)
	}
}

func TestIsGCSFuseBackedPVC_SilentNotFoundVsForbiddenWarn(t *testing.T) {
	t.Run("missing PVC returns false silently without warning", func(t *testing.T) {
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		orc.client.KubeClient = &k8stest.MockKubeClient{Namespace: "default"}
		snap, restore := logging.CaptureForTesting(t)
		defer restore()

		if newTestCloud(orc).PVCNeedsGCSFuseSidecar(orc.newStorageManager(), "absent-pvc", "default") {
			t.Errorf("isGCSFuseBackedPVC(absent) = true, want false")
		}
		restore()
		if _, errLogs := snap(); errLogs != "" {
			t.Errorf("expected silent NotFound, got warnings: %q", errLogs)
		}
	})

	t.Run("403 Forbidden emits explicit permission warning", func(t *testing.T) {
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		orc.client.KubeClient = &k8stest.MockKubeClient{
			Namespace: "default",
			GetErrs: map[string]error{
				"persistentvolumeclaims/default/secret-pvc": apierrors.NewForbidden(k8s.PVCGVR.GroupResource(), "secret-pvc", errors.New("denied")),
			},
		}
		snap, restore := logging.CaptureForTesting(t)
		defer restore()

		if newTestCloud(orc).PVCNeedsGCSFuseSidecar(orc.newStorageManager(), "secret-pvc", "default") {
			t.Errorf("isGCSFuseBackedPVC(403) = true, want false")
		}
		restore()
		if _, errLogs := snap(); !strings.Contains(errLogs, "Permission denied inspecting pvc") {
			t.Errorf("expected permission-denied warning, got: %q", errLogs)
		}
	})

	t.Run("PV 403 and malformed StorageClass decode emit warnings", func(t *testing.T) {
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		orc.client.KubeClient = &k8stest.MockKubeClient{
			Namespace: "default",
			Objects: map[string][]unstructured.Unstructured{
				"persistentvolumeclaims": {k8stest.PVCObject("default", "pvc-1", "pv-1", "bad-sc", "")},
				"storageclasses": {{Object: map[string]any{
					"metadata":    map[string]any{"name": "bad-sc"},
					"provisioner": []any{"not-a-string"},
				}}},
			},
			GetErrs: map[string]error{
				"persistentvolumes/pv-1": apierrors.NewForbidden(k8s.PVGVR.GroupResource(), "pv-1", errors.New("denied")),
			},
		}
		snap, restore := logging.CaptureForTesting(t)
		defer restore()

		if newTestCloud(orc).PVCNeedsGCSFuseSidecar(orc.newStorageManager(), "pvc-1", "default") {
			t.Errorf("expected false when PV is 403 and SC decode fails")
		}
		restore()
		_, errLogs := snap()
		if !strings.Contains(errLogs, `Permission denied inspecting pv "pv-1"`) || !strings.Contains(errLogs, `Could not inspect storageclass "bad-sc"`) {
			t.Errorf("expected both PV 403 and SC decode warnings, got:\n%s", errLogs)
		}
	})
}

func TestGenerateFilestoreResources_RejectsReleasedGatewayPV(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	pvcName := filestoreGatewayPVCName("myinst", "vol1")
	pvName := pvcName + "-default"

	releasedPV := unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "PersistentVolume",
		"metadata":   map[string]any{"name": pvName},
		"spec": map[string]any{
			"capacity": map[string]any{"storage": "1024Gi"},
			"nfs":      map[string]any{"path": "/vol1", "server": "10.0.0.5"},
		},
		"status": map[string]any{"phase": "Released"},
	}}
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		k8stest.NFSCanICmd: {{ExitCode: 0, Stdout: "yes\n"}},
	}))
	orc.client.Namespace = "default"
	orc.client.KubeClient = &k8stest.MockKubeClient{
		Namespace: "default",
		Objects:   map[string][]unstructured.Unstructured{"persistentvolumes": {releasedPV}},
	}
	cloud := &gkeCloudMounts{
		g: orc,
		getFilestoreIP: func(context.Context, string, string, string, bool) (string, string, int64, error) {
			return "10.0.0.5", "myinst", 1024, nil
		},
	}
	pm := k8s.ParsedMount{Src: "filestore://myinst/vol1", Dest: "/mnt/fs"}
	job := orchestrator.JobDefinition{WorkloadName: "w1", ProjectID: "proj", ClusterLocation: "us-central1-a"}
	_, _, err := cloud.generateFilestoreResources(orc.newStorageManager(), pm, 0, job, nil)
	if err == nil || !strings.Contains(err.Error(), "Released") {
		t.Fatalf("generateFilestoreResources(Released PV) err = %v, want Released PV conflict error", err)
	}
}

// withCloud returns a StorageManager for c's orchestrator served by c.
func withCloud(c *gkeCloudMounts) *k8s.StorageManager {
	if c.g == nil {
		c.g = newTestOrchestrator(func(o *GKEOrchestrator) { o.client.Namespace = "default" })
	}
	return c.g.client.NewStorageManager(c)
}

func newTestCloud(orc *GKEOrchestrator) *gkeCloudMounts {
	return &gkeCloudMounts{g: orc}
}

func TestNewStorageManagerServesGKECloudMounts(t *testing.T) {
	gkeOrc := newTestOrchestrator()
	gkeSM := gkeOrc.newStorageManager()
	if err := gkeSM.ValidateClusterMounts(orchestrator.JobDefinition{
		ProjectID: "my-proj",
		RawMounts: []string{"gs://my-bucket;/data"},
	}); err != nil {
		t.Fatalf("GKE ValidateClusterMounts(gs://) = %v, want nil", err)
	}
}

func TestValidateClusterMounts_ForbiddenFailsOpenForPVCAndCSIDriverChecks(t *testing.T) {
	kc := &k8stest.MockKubeClient{
		Namespace: "default",
		GetCounts: map[string]int{},
		GetErrs: map[string]error{
			"persistentvolumeclaims": apierrors.NewForbidden(k8s.PVCGVR.GroupResource(), "train-pvc", errors.New("user lacks get")),
			"csidrivers":             apierrors.NewForbidden(k8s.CSIDriverGVR.GroupResource(), gcsFuseCSIDriver, errors.New("forbidden")),
		},
	}
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.client.KubeClient = kc
	sm := orc.newStorageManager()
	if err := sm.ValidateClusterMounts(orchestrator.JobDefinition{
		ProjectID:     "my-proj",
		RawMounts:     []string{"gs://my-bkt;/gcs", "train-pvc;/data"},
		NumSlices:     1,
		NodesPerSlice: 2,
	}); err != nil {
		t.Fatalf("expected 403 forbidden to fail open, got: %v", err)
	}
	if kc.GetCounts["csidrivers"] != 1 || kc.GetCounts["persistentvolumeclaims"] != 1 {
		t.Errorf("expected 1 csidriver + 1 pvc API call, got %v", kc.GetCounts)
	}
}

func TestProcessMounts_GKEDryRunInspectsGCSFuseBackedPVC(t *testing.T) {
	// GKE dry-run must still inspect PVCs so gke-gcsfuse/volumes is preserved in dry-run manifests.
	gkeOrc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	gkeOrc.client.KubeClient = &k8stest.MockKubeClient{
		Namespace: "default",
		Objects: map[string][]unstructured.Unstructured{
			"persistentvolumeclaims": {k8stest.PVCObject("default", "my-gcs-pvc", "pv-gcs", "standard", gcsFuseCSIDriver)},
		},
	}
	infos, _, err := gkeOrc.newStorageManager().ProcessMounts([]string{"my-gcs-pvc;/data"}, orchestrator.JobDefinition{DryRunManifest: "/tmp/out.yaml"})
	if err != nil {
		t.Fatalf("ProcessMounts() error = %v", err)
	}
	if len(infos) != 1 || !infos[0].NeedsGCSFuseSidecar {
		t.Errorf("GKE dry-run must still emit gke-gcsfuse/volumes for GCSFuse-backed PVC, got %+v", infos)
	}
}

func testFilestoreIPResolver(ctx context.Context, projectID, location, nameOrIP string, isIP bool) (string, string, int64, error) {
	return "10.0.0.2", "myinst", 1024, nil
}

func assertFilestoreGatewayLifecycleCase(t *testing.T, scenario, pvJSON string, mockResults map[string][]shell.CommandResult, wantCalls []string) {
	t.Helper()
	const pvcName = "gcluster-filestore-myinst-share"
	wantInfo := k8s.MountInfo{
		Name:      "vol-0",
		Source:    pvcName,
		MountPath: "/data",
		Type:      "pvc",
		ReadOnly:  true,
	}

	exec := k8stest.NewMockExecutor(mockResults)
	orc := newTestGKEOrchestrator(exec)
	orc.client.Namespace = "default"
	orc.client.KubeClient = &k8stest.MockKubeClient{
		Namespace: "default",
		Objects:   map[string][]unstructured.Unstructured{"persistentvolumes": {k8stest.UnstructuredFromJSON(t, pvJSON)}},
	}
	sm := withCloud(&gkeCloudMounts{g: orc, getFilestoreIP: testFilestoreIPResolver})
	infos, manifests, err := sm.ProcessMounts([]string{"filestore://myinst/share;/data"}, orchestrator.JobDefinition{})
	if err != nil {
		t.Fatalf("%s: ProcessMounts failed: %v", scenario, err)
	}
	if !slices.Equal(exec.Calls, wantCalls) {
		t.Fatalf("%s: exec.Calls = %v, want %v", scenario, exec.Calls, wantCalls)
	}
	if len(infos) != 1 || !reflect.DeepEqual(infos[0], wantInfo) {
		t.Fatalf("%s: infos = %+v, want [%+v]", scenario, infos, wantInfo)
	}
	if len(manifests) != 1 {
		t.Fatalf("%s: len(manifests) = %d, want 1", scenario, len(manifests))
	}
	verifyFilestoreManifest(t, manifests[0], pvcName, "10.0.0.2", "/share", "1024Gi")
}

func TestFilestoreGateway_RBACParity(t *testing.T) {
	mockDeny := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		k8stest.NFSCanICmd: {
			{ExitCode: 1, Stdout: "no\n"},
			{ExitCode: 1, Stdout: "no\n"},
		},
	})
	sm := withCloud(&gkeCloudMounts{g: newTestGKEOrchestrator(mockDeny), getFilestoreIP: testFilestoreIPResolver})
	err := sm.ValidateClusterMounts(orchestrator.JobDefinition{
		ProjectID: "my-proj",
		RawMounts: []string{"filestore://myinst/share;/data"},
	})
	k8stest.AssertErrContains(t, err, "returned no")

	_, _, err = sm.ProcessMounts([]string{"filestore://myinst/share;/data"}, orchestrator.JobDefinition{ProjectID: "my-proj"})
	k8stest.AssertErrContains(t, err, "returned no")
	if wantCalls := []string{k8stest.NFSCanICmd, k8stest.NFSCanICmd}; !slices.Equal(mockDeny.Calls, wantCalls) {
		t.Fatalf("mockDeny.Calls = %v, want %v", mockDeny.Calls, wantCalls)
	}

	t.Run("dry-run skips PV create RBAC check", func(t *testing.T) {
		mockDryRun := k8stest.NewMockExecutor(nil)
		orcDryRun := newTestGKEOrchestrator(mockDryRun)
		orcDryRun.client.Namespace = "default"
		smDryRun := withCloud(&gkeCloudMounts{g: orcDryRun, getFilestoreIP: testFilestoreIPResolver})
		_, manifests, err := smDryRun.ProcessMounts([]string{"filestore://myinst/share;/data"}, orchestrator.JobDefinition{
			ProjectID:      "my-proj",
			DryRunManifest: "out.yaml",
		})
		if err != nil {
			t.Fatalf("dry-run ProcessMounts unexpected error: %v", err)
		}
		if len(mockDryRun.Calls) != 0 {
			t.Fatalf("dry-run should skip kubectl auth can-i, got calls: %v", mockDryRun.Calls)
		}
		if len(manifests) != 1 {
			t.Fatalf("expected 1 manifest in dry-run, got %d", len(manifests))
		}
	})
}

func TestFilestoreGateway_ReleasedAndBoundPVLifecycle(t *testing.T) {
	const pvcName = "gcluster-filestore-myinst-share"
	const pvName = pvcName + "-default"
	delPVCmd := "kubectl delete pv " + pvName + " --ignore-not-found --wait=true --timeout=60s"

	t.Run("recreates Released filestore PV", func(t *testing.T) {
		releasedJSON := `{"metadata":{"name":"` + pvName + `","labels":{"gcluster.google.com/managed-by":"cluster-toolkit"}},"spec":{"storageClassName":"","capacity":{"storage":"1024Gi"},"nfs":{"path":"/share","server":"10.0.0.2"}},"status":{"phase":"Released"}}`
		assertFilestoreGatewayLifecycleCase(t, "Released filestore PV", releasedJSON, map[string][]shell.CommandResult{
			k8stest.NFSCanICmd: {{ExitCode: 0, Stdout: "yes\n"}},
			delPVCmd:           {{ExitCode: 0}},
		}, []string{k8stest.NFSCanICmd, delPVCmd})
	})

	t.Run("reuses Bound PV with equivalent 1Ti capacity", func(t *testing.T) {
		bound1TiJSON := `{"metadata":{"name":"` + pvName + `"},"spec":{"storageClassName":"","capacity":{"storage":"1Ti"},"claimRef":{"namespace":"default","name":"` + pvcName + `"},"nfs":{"path":"/share","server":"10.0.0.2"}},"status":{"phase":"Bound"}}`
		assertFilestoreGatewayLifecycleCase(t, "Bound 1Ti filestore PV", bound1TiJSON, map[string][]shell.CommandResult{
			k8stest.NFSCanICmd: {{ExitCode: 0, Stdout: "yes\n"}},
		}, []string{k8stest.NFSCanICmd})
	})

	t.Run("reports capacity drift after Filestore resize", func(t *testing.T) {
		existingObj := k8stest.UnstructuredFromJSON(t, `{"metadata":{"name":"`+pvName+`"},"spec":{"storageClassName":"","capacity":{"storage":"1024Gi"},"claimRef":{"namespace":"default","name":"`+pvcName+`"},"nfs":{"path":"/share","server":"10.0.0.2"}},"status":{"phase":"Bound"}}`)
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			k8stest.NFSCanICmd: {{ExitCode: 0, Stdout: "yes\n"}},
		}))
		orc.client.Namespace = "default"
		orc.client.KubeClient = &k8stest.MockKubeClient{
			Namespace: "default",
			Objects:   map[string][]unstructured.Unstructured{"persistentvolumes": {existingObj}},
		}
		sm := withCloud(&gkeCloudMounts{
			g: orc,
			getFilestoreIP: func(ctx context.Context, projectID, location, nameOrIP string, isIP bool) (string, string, int64, error) {
				return "10.0.0.2", "myinst", 2048, nil
			},
		})
		_, _, err := sm.ProcessMounts([]string{"filestore://myinst/share;/data"}, orchestrator.JobDefinition{})
		k8stest.AssertErrContains(t, err,
			`(for namespace "default")`,
			`"1024Gi"`,
			`"2048Gi"`,
			"resizing the backing share",
			"`kubectl delete pvc "+pvcName+" -n default` and `kubectl delete pv "+pvName+"`",
			"this NFS export",
			"NFS export data",
		)
		if strings.Contains(err.Error(), "older gcluster version") || strings.Contains(err.Error(), "&&") {
			t.Fatalf("capacity drift error should not mention older version or shell && chaining: %v", err)
		}
	})
}

func TestFilestoreGateway_SameJobCollision(t *testing.T) {
	sm := withCloud(&gkeCloudMounts{getFilestoreIP: testFilestoreIPResolver})
	_, _, err := sm.ProcessMounts([]string{
		"filestore://myinst/my_share;/d1",
		"filestore://myinst/my-share;/d2",
	}, orchestrator.JobDefinition{})
	k8stest.AssertErrContains(t, err,
		"collides between distinct exports",
		`"10.0.0.2:/my_share"`,
		`"10.0.0.2:/my-share"`,
	)
}

func TestFilestoreGateway_CrossJobExportCollision(t *testing.T) {
	const pvcName = "gcluster-filestore-myinst-my-share"
	const pvName = pvcName + "-default"

	for _, tc := range []struct {
		name           string
		existingServer string
		existingPath   string
		resolvedIP     string
		mountSrc       string
		wantExisting   string
		wantRequested  string
	}{
		{
			name:           "different share path on same IPv4 server",
			existingServer: "10.0.0.2",
			existingPath:   "/my_share",
			resolvedIP:     "10.0.0.2",
			mountSrc:       "filestore://myinst/my-share;/data",
			wantExisting:   `"10.0.0.2:/my_share"`,
			wantRequested:  `"10.0.0.2:/my-share"`,
		},
		{
			name:           "different IPv6 server on same share path",
			existingServer: "fd12::1",
			existingPath:   "/my_share",
			resolvedIP:     "fd12::2",
			mountSrc:       "filestore://myinst/my_share;/data",
			wantExisting:   `"[fd12::1]:/my_share"`,
			wantRequested:  `"[fd12::2]:/my_share"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			existingObj := k8stest.UnstructuredFromJSON(t, `{"metadata":{"name":"`+pvName+`"},"spec":{"storageClassName":"","capacity":{"storage":"1024Gi"},"claimRef":{"namespace":"default","name":"`+pvcName+`"},"nfs":{"path":"`+tc.existingPath+`","server":"`+tc.existingServer+`"}},"status":{"phase":"Bound"}}`)
			orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(map[string][]shell.CommandResult{
				k8stest.NFSCanICmd: {{ExitCode: 0, Stdout: "yes\n"}},
			}))
			orc.client.Namespace = "default"
			orc.client.KubeClient = &k8stest.MockKubeClient{
				Namespace: "default",
				Objects:   map[string][]unstructured.Unstructured{"persistentvolumes": {existingObj}},
			}
			sm := withCloud(&gkeCloudMounts{
				g: orc,
				getFilestoreIP: func(ctx context.Context, projectID, location, nameOrIP string, isIP bool) (string, string, int64, error) {
					return tc.resolvedIP, "myinst", 1024, nil
				},
			})
			_, _, err := sm.ProcessMounts([]string{tc.mountSrc}, orchestrator.JobDefinition{})
			k8stest.AssertErrContains(t, err,
				`(for namespace "default")`,
				tc.wantExisting,
				tc.wantRequested,
				`--mount "<pvc-name>;<dest>"`,
				"`kubectl delete pvc "+pvcName+" -n default` and `kubectl delete pv "+pvName+"`",
				"this NFS export",
				"NFS export data",
			)
			if strings.Contains(err.Error(), "older gcluster version") || strings.Contains(err.Error(), "&&") {
				t.Fatalf("cross-job export collision should not emit older-version error or shell && chaining: %v", err)
			}
		})
	}
}

func TestValidateRamdiskDir(t *testing.T) {
	sm := newTestOrchestrator().newStorageManager()

	type testCase struct {
		name                string
		ramdiskDir          string
		rawMounts           []string
		isPathways          bool
		hasColocatedSidecar bool
		wantErr             bool
		errSubstr           string
	}

	tests := []testCase{
		{name: "Empty Ramdisk - Pass", ramdiskDir: ""},
		{name: "Relative Path - Fail", ramdiskDir: "relative/path", wantErr: true, errSubstr: "--gke-mtc-ramdisk-dir must be an absolute path"},
		{name: "Root Directory - Fail", ramdiskDir: "/", wantErr: true, errSubstr: "cannot be the root directory"},
		{name: "Mount Conflict - Fail", ramdiskDir: "/tmp/ramdisk", rawMounts: []string{"gs://bucket;/tmp/ramdisk"}, wantErr: true, errSubstr: "conflicts with duplicate mount destination"},
		{name: "Valid Path without Conflict - Pass", ramdiskDir: "/tmp/ramdisk", rawMounts: []string{"gs://bucket;/data"}},
		{name: "Valid Nested /tmp Path on Pathways - Pass", ramdiskDir: "/tmp/ramdisk", rawMounts: []string{"gs://bucket;/data"}, isPathways: true},
		{name: "Built-in /tmp Mount Conflict on Pathways - Fail", ramdiskDir: "/tmp", isPathways: true, wantErr: true, errSubstr: "conflicts with built-in Pathways mount"},
		{name: "Built-in Pathways /tmp/sidecar Mount Conflict - Fail", ramdiskDir: "/tmp/sidecar", isPathways: true, hasColocatedSidecar: true, wantErr: true, errSubstr: "conflicts with built-in Pathways mount"},
		{name: "Built-in Pathways /tmp/sidecar Subdir Mount Conflict - Fail", ramdiskDir: "/tmp/sidecar/shm", isPathways: true, hasColocatedSidecar: true, wantErr: true, errSubstr: "conflicts with built-in Pathways mount"},
		{name: "Pathways /tmp/sidecar Without Colocated Sidecar - Pass", ramdiskDir: "/tmp/sidecar", isPathways: true, hasColocatedSidecar: false},
		{name: "Pathways Sidecar Path on Non-Pathways Job - Pass", ramdiskDir: "/tmp/sidecar", isPathways: false},
	}

	for _, reserved := range []string{"/dev", "/proc", "/sys", "/etc", "/bin", "/sbin", "/usr", "/lib", "/lib64", "/proc/"} {
		tests = append(tests, testCase{
			name:       "Reserved Dir " + reserved + " - Fail",
			ramdiskDir: reserved,
			wantErr:    true,
			errSubstr:  "cannot be a reserved system directory",
		})
	}
	for _, reserved := range []string{"/proc/sys", "/etc/kubernetes", "/usr/local/bin"} {
		tests = append(tests, testCase{
			name:       "Nested Reserved Dir " + reserved + " - Fail",
			ramdiskDir: reserved,
			wantErr:    true,
			errSubstr:  "cannot be within a reserved system directory",
		})
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateRamdiskDir(sm, tt.ramdiskDir, tt.rawMounts, tt.isPathways, tt.hasColocatedSidecar)
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), tt.errSubstr) {
					t.Errorf("expected error containing %q, got %v", tt.errSubstr, err)
				}
			} else if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

func TestValidateGKEJobMounts(t *testing.T) {
	sm := newTestOrchestrator().newStorageManager()

	tests := []struct {
		name                string
		mounts              []string
		isPathways          bool
		hasColocatedSidecar bool
		errSubstr           string
	}{
		{name: "Valid Pathways mounts - Pass", mounts: []string{"gs://bucket-a;/data", "gs://bucket-b;/tmp/checkpoints"}, isPathways: true},
		{name: "Non-Pathways job may mount at /tmp", mounts: []string{"gs://bucket;/tmp"}},
		{name: "Pathways job rejects /tmp", mounts: []string{"gs://bucket;/tmp"}, isPathways: true, errSubstr: "conflicts with built-in Pathways mount \"/tmp\""},
		{name: "Pathways job rejects /tmp/ with trailing slash", mounts: []string{"gs://bucket;/tmp/"}, isPathways: true, errSubstr: "conflicts with built-in Pathways mount \"/tmp\""},
		{name: "Pathways job with sidecar rejects /tmp/sidecar", mounts: []string{"gs://bucket;/tmp/sidecar"}, isPathways: true, hasColocatedSidecar: true, errSubstr: "conflicts with built-in Pathways mount \"/tmp/sidecar\""},
		{name: "Pathways job with sidecar rejects /tmp/sidecar/ with trailing slash", mounts: []string{"gs://bucket;/tmp/sidecar/"}, isPathways: true, hasColocatedSidecar: true, errSubstr: "conflicts with built-in Pathways mount \"/tmp/sidecar\""},
		{name: "Pathways job with sidecar rejects /tmp/sidecar subpath", mounts: []string{"gs://bucket;/tmp/sidecar/ipc"}, isPathways: true, hasColocatedSidecar: true, errSubstr: "conflicts with built-in Pathways mount \"/tmp/sidecar\""},
		{name: "Pathways job without sidecar allows /tmp/sidecar", mounts: []string{"gs://bucket;/tmp/sidecar"}, isPathways: true},
		{name: "Pathways job without sidecar allows /tmp/sidecar subpath", mounts: []string{"gs://bucket;/tmp/sidecar/ipc"}, isPathways: true},
		{name: "Non-Pathways job rejects duplicate destinations", mounts: []string{"gs://a;/data", "gs://b;/data"}, errSubstr: "duplicate volume destination"},
		{name: "Pathways job rejects duplicate destinations", mounts: []string{"gs://a;/data", "gs://b;/data"}, isPathways: true, errSubstr: "duplicate volume destination"},
		{name: "Pathways job rejects duplicate sources", mounts: []string{"gs://same;/data", "gs://same;/tmp/checkpoints"}, isPathways: true, errSubstr: "duplicate volume source"},
		{name: "Pathways job rejects reserved system path", mounts: []string{"gs://bucket;/proc"}, isPathways: true, errSubstr: "reserved system directory"},
		{name: "Pathways job rejects invalid mount format", mounts: []string{"gs://bucket"}, isPathways: true, errSubstr: "Missing destination"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateGKEJobMounts(sm, tt.mounts, tt.isPathways, tt.hasColocatedSidecar)
			if tt.errSubstr == "" {
				if err != nil {
					t.Fatalf("validateGKEJobMounts() unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.errSubstr) {
				t.Errorf("validateGKEJobMounts() error = %v, want error containing %q", err, tt.errSubstr)
			}
		})
	}
}

func TestFilestoreGateway_NamingTruncation(t *testing.T) {
	if got := filestoreGatewayPVCName("myinst", "my_share"); got != "gcluster-filestore-myinst-my-share" {
		t.Errorf("short filestoreGatewayPVCName = %q, want legacy name", got)
	}

	// Exact boundary: budget = MaxGeneratedPVCNameLength - len("gcluster-filestore-") = 170.
	const inst = "inst"
	budget := k8s.MaxGeneratedPVCNameLength - len(filestoreGatewayPrefix+"-")
	exactShare := strings.Repeat("a", budget-len(inst+"-"))
	want189 := filestoreGatewayPrefix + "-" + inst + "-" + exactShare
	if got := filestoreGatewayPVCName(inst, exactShare); got != want189 || len(got) != k8s.MaxGeneratedPVCNameLength {
		t.Errorf("189-char filestoreGatewayPVCName = %q (len=%d), want %q (len=%d)", got, len(got), want189, k8s.MaxGeneratedPVCNameLength)
	}

	overA := filestoreGatewayPVCName(inst, exactShare+"a")
	overB := filestoreGatewayPVCName(inst, exactShare+"b")
	if overA == overB || overA == want189 || len(overA) > k8s.MaxGeneratedPVCNameLength || len(overB) > k8s.MaxGeneratedPVCNameLength {
		t.Errorf("190-char filestoreGatewayPVCName did not switch cleanly to ShortenWithDigest: a=%q (len=%d) b=%q (len=%d)", overA, len(overA), overB, len(overB))
	}

	longShare := strings.Repeat("segment/", 25) + "leaf"
	a := filestoreGatewayPVCName("filestore-inst", longShare+"-a")
	b := filestoreGatewayPVCName("filestore-inst", longShare+"-b")
	if a == b || len(a) > k8s.MaxGeneratedPVCNameLength || len(b) > k8s.MaxGeneratedPVCNameLength {
		t.Errorf("overlong filestoreGatewayPVCName collision or overflow: a=%q (len=%d) b=%q (len=%d)", a, len(a), b, len(b))
	}
}
