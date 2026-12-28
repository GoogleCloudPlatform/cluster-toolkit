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
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

func TestValidateMounts(t *testing.T) {
	sm := newTestClient().NewStorageManager(nil)

	type testCase struct {
		name      string
		mounts    []string
		wantErr   bool
		errSubstr string
	}

	tests := []testCase{
		{
			name: "duplicate dest",
			mounts: []string{
				"gs://my-bucket;/data",
				"my-pvc;/data",
			},
			wantErr:   true,
			errSubstr: "duplicate volume destination",
		},
		{
			name: "duplicate src",
			mounts: []string{
				"gs://my-bucket;/data1",
				"gs://my-bucket;/data2",
			},
			wantErr:   true,
			errSubstr: "duplicate volume source",
		},
		{
			name: "unsupported scheme",
			mounts: []string{
				"parallelstore://foo;/data",
			},
			wantErr:   true,
			errSubstr: "unsupported scheme",
		},
		{
			name: "root directory",
			mounts: []string{
				"gs://my-bucket;/",
			},
			wantErr:   true,
			errSubstr: "cannot be the root directory",
		},
		{
			name: "valid mounts",
			mounts: []string{
				"gs://my-bucket;/data1",
				"my-pvc;/data2",
			},
			wantErr: false,
		},
	}

	for _, reserved := range []string{"/dev", "/proc", "/sys", "/etc", "/bin", "/sbin", "/usr", "/lib", "/lib64"} {
		tests = append(tests, testCase{
			name:      "reserved dir " + reserved,
			mounts:    []string{"gs://my-bucket;" + reserved},
			wantErr:   true,
			errSubstr: "cannot be a reserved system directory",
		})
	}

	for _, reserved := range []string{"/proc/sys", "/etc/kubernetes", "/usr/local/bin"} {
		tests = append(tests, testCase{
			name:      "nested reserved dir " + reserved,
			mounts:    []string{"gs://my-bucket;" + reserved},
			wantErr:   true,
			errSubstr: "cannot be within a reserved system directory",
		})
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := sm.ValidateJobMounts(tt.mounts)
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), tt.errSubstr) {
					t.Errorf("expected error containing %q, got %v", tt.errSubstr, err)
				}
			} else if err != nil {
				t.Errorf("expected no error, got %v", err)
			}
		})
	}
}

func TestProcessMounts_Basic(t *testing.T) {
	sm := newMockedTestClient(nil).NewStorageManager(&stubCustomCloudMounts{schemes: defaultCloudMountSchemes})
	job := orchestrator.JobDefinition{}

	mounts := []string{
		"gs://my-bucket;/data",
		"/host/path;/host",
		"my-pvc;/pvc",
	}

	infos, manifests, err := sm.ProcessMounts(mounts, job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(manifests) != 0 {
		t.Errorf("expected 0 manifests, got %d", len(manifests))
	}

	if len(infos) != 3 {
		t.Fatalf("expected 3 mount infos, got %d", len(infos))
	}

	expectedTypes := []string{"gcsfuse", "hostPath", "pvc"}
	for i, info := range infos {
		if info.Type != expectedTypes[i] {
			t.Errorf("expected type %s, got %s", expectedTypes[i], info.Type)
		}
	}
}

func TestSanitizePVCName_TruncationHyphen(t *testing.T) {
	// 252 characters of 'a', followed by '-' and 'b'
	longName := strings.Repeat("a", 252) + "-b"
	// Truncated at 253, it becomes strings.Repeat("a", 252) + "-"
	sanitized := SanitizePVCName(longName)
	if strings.HasSuffix(sanitized, "-") {
		t.Errorf("sanitized name has a trailing hyphen: %s", sanitized)
	}
	expected := strings.Repeat("a", 252)
	if sanitized != expected {
		t.Errorf("expected %s, got %s", expected, sanitized)
	}
}

func renderNFSGatewayTemplate(t *testing.T, params NFSGatewayTemplateParams) string {
	t.Helper()
	tmpl, err := ParseTextTemplate("", "filestore.tmpl")
	if err != nil {
		t.Fatalf("failed to parse filestore template: %v", err)
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, params); err != nil {
		t.Fatalf("failed to execute filestore template: %v", err)
	}
	return buf.String()
}

func TestFilestore_TemplateQuotesInjectedValues(t *testing.T) {
	// text/template applies no escaping, so every injection point must be %q-quoted.
	hostileNS := "evil\n    name: hijacked-pvc\n  # "
	hostileShare := "share\"\n    server: evil.example.com\n  # "
	hostileIP := "10.0.0.1\"\n    readOnly: true\n  # "
	manifest := renderNFSGatewayTemplate(t, NFSGatewayTemplateParams{
		PVName:    "gcluster-nfs-share-default",
		PVCName:   "gcluster-nfs-share",
		Namespace: hostileNS,
		Share:     hostileShare,
		IP:        hostileIP,
		Capacity:  "1Ti",
		GatewayMetadataParams: GatewayMetadataParams{
			ManagedByLabel:   ManagedByLabel,
			ManagedByValue:   ManagedByValue,
			StorageTypeLabel: storageTypeLabel,
			StorageType:      storageTypeNFS,
		},
	})

	docs := k8stest.SplitManifestDocs(t, manifest)
	if len(docs) != 2 {
		t.Fatalf("expected 2 documents (PV + PVC), got %d:\n%s", len(docs), manifest)
	}

	pv := k8stest.FindDoc(t, docs, "PersistentVolume")
	claimRef, ok := k8stest.Nested(t, pv, "spec", "claimRef").(map[string]interface{})
	if !ok {
		t.Fatalf("claimRef is not a map:\n%s", manifest)
	}
	wantClaimRef := map[string]interface{}{"namespace": hostileNS, "name": "gcluster-nfs-share"}
	if !reflect.DeepEqual(claimRef, wantClaimRef) {
		t.Errorf("claimRef = %#v, want %#v; an injected key means a value escaped its scalar", claimRef, wantClaimRef)
	}

	nfsSpec, ok := k8stest.Nested(t, pv, "spec", "nfs").(map[string]interface{})
	if !ok {
		t.Fatalf("spec.nfs is not a map:\n%s", manifest)
	}
	wantNFS := map[string]interface{}{"path": "/" + hostileShare, "server": hostileIP}
	if !reflect.DeepEqual(nfsSpec, wantNFS) {
		t.Errorf("spec.nfs = %#v, want %#v; an injected key means Share or IP escaped its scalar", nfsSpec, wantNFS)
	}

	if got := k8stest.NestedString(t, k8stest.FindDoc(t, docs, "PersistentVolumeClaim"), "metadata", "namespace"); got != hostileNS {
		t.Errorf("PVC namespace = %q, want %q preserved verbatim as one scalar", got, hostileNS)
	}
}

func TestUnmanagedGatewayWarning(t *testing.T) {
	const pvName = "gcluster-gcsfuse-bkt-training-default"
	tests := []struct {
		name     string
		manifest string
		wantWarn bool
	}{
		{"labelled PV", `{"metadata":{"labels":{"gcluster.google.com/managed-by":"cluster-toolkit"}}}`, false},
		{"no labels", `{"metadata":{"name":"x"}}`, true},
		{"wrong value", `{"metadata":{"labels":{"gcluster.google.com/managed-by":"someone-else"}}}`, true},
		{"unparsable manifest", "{{not yaml", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			msg := UnmanagedGatewayWarning(pvName, tc.manifest)
			if gotWarn := msg != ""; gotWarn != tc.wantWarn {
				t.Fatalf("warning = %q, wantWarn %v", msg, tc.wantWarn)
			}
			if tc.wantWarn && (!strings.Contains(msg, pvName) || !strings.Contains(msg, ManagedByLabel+"="+ManagedByValue)) {
				t.Errorf("warning %q must name the PV and the missing label", msg)
			}
		})
	}
}

func TestValidateMounts_SubPathAndCanonicalNFSDuplicates(t *testing.T) {
	sm := newTestClient().NewStorageManager(nil)
	if err := sm.ValidateJobMounts([]string{"shared-pvc/sub;/d1", "shared-pvc/sub;/d2"}); err == nil || !strings.Contains(err.Error(), "duplicate volume source: shared-pvc/sub") {
		t.Errorf("ValidateMounts(duplicate subpath) = %v, want duplicate error naming shared-pvc/sub", err)
	}
	if err := sm.ValidateJobMounts([]string{"nfs://10.0.0.1/exports;/d1", "nfs://10.0.0.1:2049/exports/;/d2"}); err == nil || !strings.Contains(err.Error(), "duplicate volume source: nfs://10.0.0.1/exports") {
		t.Errorf("ValidateMounts(canonical NFS duplicate) = %v, want duplicate error", err)
	}
	if err := sm.ValidateJobMounts([]string{"nfs://10.0.0.1/exports;/d1;rw", "nfs://10.0.0.1:2049/exports/;/d2;ro"}); err != nil {
		t.Errorf("ValidateMounts(NFS rw+ro) unexpected error: %v", err)
	}
}

func TestProcessMounts_NFSGatewayReuseAndCollisions(t *testing.T) {
	trainPVC := NFSGatewayPVCName("10.0.0.1", "exports/train")
	trainPV := trainPVC + "-default"
	job := orchestrator.JobDefinition{WorkloadName: "train-job"}

	t.Run("distinct exports do not collide and overlong names truncate cleanly without collision", func(t *testing.T) {
		for _, pair := range [][4]string{
			{"10.0.0.1", "exports/train_v1", "10.0.0.1", "exports/train/v1"},
			{"fd12::1", "share", "fd12:1::", "share"},
			{"nfs-prod", "data", "nfs", "prod-data"},
		} {
			if a, b := NFSGatewayPVCName(pair[0], pair[1]), NFSGatewayPVCName(pair[2], pair[3]); a == b {
				t.Errorf("expected distinct PVC names for (%q,%q) vs (%q,%q), both got %q", pair[0], pair[1], pair[2], pair[3], a)
			}
		}
		longPrefix := strings.Repeat("segment/", 30) + "leaf"
		truncA := NFSGatewayPVCName("nfs-server.storage.svc.cluster.local", longPrefix+"-a")
		truncB := NFSGatewayPVCName("nfs-server.storage.svc.cluster.local", longPrefix+"-b")
		if truncA == truncB {
			t.Errorf("colliding overlong shares produced identical name %q", truncA)
		}
		for _, name := range []string{truncA, truncB} {
			if len(name) > MaxGeneratedPVCNameLength || !strings.HasPrefix(name, nfsGatewayPrefix+"-") || strings.HasSuffix(name, "-") {
				t.Errorf("truncated nfsGatewayPVCName = %q (len=%d), want valid <=%d DNS-1123 name", name, len(name), MaxGeneratedPVCNameLength)
			}
		}
	})

	t.Run("reuses existing Bound NFS gateway PV with canonical 1Ti capacity and rejects conflicting path", func(t *testing.T) {
		existingBound := k8stest.UnstructuredFromJSON(t, `{"metadata":{"name":"`+trainPV+`","labels":{"gcluster.google.com/managed-by":"cluster-toolkit"}},"spec":{"capacity":{"storage":"1Ti"},"nfs":{"path":"/exports/train","server":"10.0.0.1"}},"status":{"phase":"Bound"}}`)
		orcReuse := newMockedTestClient(k8stest.NewMockExecutor(nil))
		orcReuse.KubeClient = &k8stest.MockKubeClient{
			Namespace: "default",
			Objects:   map[string][]unstructured.Unstructured{"persistentvolumes": {existingBound}},
		}
		smReuse := orcReuse.NewStorageManager(nil)
		if _, _, err := smReuse.ProcessMounts([]string{"nfs://10.0.0.1/exports/train;/mnt/train;rw"}, job); err != nil {
			t.Fatalf("expected existing Bound NFS gateway PV with 1Ti capacity to be reused, got: %v", err)
		}

		conflicting := k8stest.UnstructuredFromJSON(t, `{"metadata":{"name":"`+trainPV+`","labels":{"gcluster.google.com/managed-by":"cluster-toolkit"}},"spec":{"capacity":{"storage":"1Ti"},"nfs":{"path":"/exports/other","server":"10.0.0.1"}},"status":{"phase":"Bound"}}`)
		orcConflict := newMockedTestClient(k8stest.NewMockExecutor(nil))
		orcConflict.KubeClient = &k8stest.MockKubeClient{
			Namespace: "default",
			Objects:   map[string][]unstructured.Unstructured{"persistentvolumes": {conflicting}},
		}
		smConflict := orcConflict.NewStorageManager(nil)
		_, _, err := smConflict.ProcessMounts([]string{"nfs://10.0.0.1/exports/train;/mnt/train;rw"}, job)
		if err == nil || !strings.Contains(err.Error(), "this NFS export") || !strings.Contains(err.Error(), "NFS export data") {
			t.Fatalf("expected NFS-specific conflict error, got: %v", err)
		}
	})
}

func TestProcessMounts_CustomFilestoreTemplateDiagnostics(t *testing.T) {
	brokenDir := t.TempDir()
	brokenTmpl := "apiVersion: v1\nkind: PersistentVolume\nspec:\n  nfs:\n    server: {{.IP}}\n"
	if err := os.WriteFile(filepath.Join(brokenDir, "filestore.tmpl"), []byte(brokenTmpl), 0o600); err != nil {
		t.Fatalf("write broken template: %v", err)
	}
	orcBroken := newMockedTestClient(k8stest.NewMockExecutor(nil))
	orcBroken.CustomTemplatesPath = brokenDir
	smBroken := orcBroken.NewStorageManager(nil)
	_, _, err := smBroken.ProcessMounts([]string{"nfs://[fd12:1::]/share;/data"}, orchestrator.JobDefinition{DryRunManifest: "out.yaml"})
	if err == nil || !strings.Contains(err.Error(), "gke-template-extract") {
		t.Fatalf("expected gke-template-extract hint for broken custom template YAML, got: %v", err)
	}

	noNSDir := t.TempDir()
	noNSTmpl := "apiVersion: v1\nkind: PersistentVolume\nmetadata:\n  name: {{.PVName}}\n  labels:\n    {{.ManagedByLabel}}: {{.ManagedByValue}}\n---\napiVersion: v1\nkind: PersistentVolumeClaim\nmetadata:\n  name: {{.PVCName}}\n"
	if err := os.WriteFile(filepath.Join(noNSDir, "filestore.tmpl"), []byte(noNSTmpl), 0o600); err != nil {
		t.Fatalf("write no-namespace template: %v", err)
	}
	orcNoNS := newMockedTestClient(k8stest.NewMockExecutor(nil))
	orcNoNS.CustomTemplatesPath = noNSDir
	smNoNS := orcNoNS.NewStorageManager(nil)
	_, manifests, err := smNoNS.ProcessMounts([]string{"nfs://10.0.0.1/share;/data"}, orchestrator.JobDefinition{DryRunManifest: "out.yaml"})
	if err != nil || len(manifests) != 1 {
		t.Fatalf("expected custom template without PVC namespace to succeed, got err=%v manifests=%d", err, len(manifests))
	}
	warn, err := validateRenderedNFSGateway("pv-test", "default", manifests[0])
	if err != nil || !strings.Contains(warn, "missing metadata.namespace") || !strings.Contains(warn, "gke-template-extract") {
		t.Errorf("validateRenderedNFSGateway(no-ns) = (%q, %v), want missing-namespace warning", warn, err)
	}
	withNS := manifests[0] + "  namespace: \"default\"\n"
	if warn, err := validateRenderedNFSGateway("pv-test", "default", withNS); err != nil || warn != "" {
		t.Errorf("validateRenderedNFSGateway(with-ns) = (%q, %v), want empty warning and nil error", warn, err)
	}
}

func TestValidateClusterMounts_DryRunHostPathAndErrors(t *testing.T) {
	mockExec := k8stest.NewMockExecutor(nil)
	orc := newMockedTestClient(mockExec)
	orc.inspectedPVCs = map[string]PVCInspectResult{"default/stale": {VolumeName: "old"}}
	orc.nfsAuthChecked = true
	sm := orc.NewStorageManager(nil)

	if err := sm.ValidateClusterMounts(orchestrator.JobDefinition{
		RawMounts:      []string{"train-pvc;/data"},
		DryRunManifest: "out.yaml",
	}); err != nil {
		t.Fatalf("ValidateClusterMounts(dry-run) unexpected error: %v", err)
	}
	if len(mockExec.Calls) != 0 || orc.nfsAuthChecked || len(orc.inspectedPVCs) != 0 {
		t.Errorf("expected dry-run to skip kubectl and reset caches, calls=%v nfsAuthChecked=%v cache=%v", mockExec.Calls, orc.nfsAuthChecked, orc.inspectedPVCs)
	}

	if err := sm.ValidateClusterMounts(orchestrator.JobDefinition{RawMounts: []string{"/host/path;/data"}}); err != nil || len(mockExec.Calls) != 0 {
		t.Fatalf("ValidateClusterMounts(hostPath) err=%v calls=%v", err, mockExec.Calls)
	}

	if err := sm.ValidateClusterMounts(orchestrator.JobDefinition{RawMounts: []string{"nfs://10.0.0.1/exports"}}); err == nil || !strings.Contains(err.Error(), "Missing destination") {
		t.Fatalf("ValidateClusterMounts(bad mount) = %v, want parse error", err)
	}

	orcNSErr := newMockedTestClient(k8stest.NewMockExecutor(nil))
	orcNSErr.Namespace = ""
	orcNSErr.KubeClient = &k8stest.MockKubeClient{ExplicitEmpty: true, Err: fmt.Errorf("broken kubeconfig")}
	smNSErr := orcNSErr.NewStorageManager(nil)
	if err := smNSErr.ValidateClusterMounts(orchestrator.JobDefinition{RawMounts: []string{"train-pvc;/data"}}); err == nil || !strings.Contains(err.Error(), "failed to resolve namespace") {
		t.Fatalf("ValidateClusterMounts(namespace err) = %v, want namespace error", err)
	}
}

func TestValidateClusterMounts_PVCExistenceAndForbidden(t *testing.T) {
	t.Run("missing PVC, bare gcluster-* PVC, non-Forbidden error (even with 'forbidden' in name), and malformed object fail fast", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			mount       string
			namespace   string
			kubeContext string
			getErr      error
			pvcJSON     string
			wantSub     string
		}{
			{
				name:        "missing PVC includes pinned kubeContext",
				mount:       "train-pvc;/data",
				namespace:   "default",
				kubeContext: "ctx-a",
				wantSub:     `kubectl --context ctx-a get pvc -n default`,
			},
			{
				name:      "user-supplied bare gcluster-* claim is validated not skipped",
				mount:     "gcluster-nfs-old;/data",
				namespace: "default",
				wantSub:   `PersistentVolumeClaim "gcluster-nfs-old"`,
			},
			{
				name:      "non-Forbidden API failure",
				mount:     "train-pvc;/data",
				namespace: "default",
				getErr:    errors.New("Unable to connect to the server: i/o timeout"),
				wantSub:   `failed to inspect PersistentVolumeClaim "train-pvc" in namespace "default"`,
			},
			{
				name:      "server timeout echoing PVC named 'forbidden' is NOT misclassified as 403",
				mount:     "forbidden-pvc;/data",
				namespace: "forbidden-ns",
				getErr:    errors.New("Error from server (Timeout): request did not complete (get persistentvolumeclaims forbidden-pvc)"),
				wantSub:   `failed to inspect PersistentVolumeClaim "forbidden-pvc" in namespace "forbidden-ns": Error from server (Timeout)`,
			},
			{
				name:      "malformed PVC schema",
				mount:     "train-pvc;/data",
				namespace: "default",
				pvcJSON:   `{"spec":{"accessModes":"not-a-list"}}`,
				wantSub:   `failed to parse PersistentVolumeClaim "train-pvc" in namespace "default"`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				claim := strings.Split(tc.mount, ";")[0]
				kc := &k8stest.MockKubeClient{
					Namespace: tc.namespace,
					Objects:   map[string][]unstructured.Unstructured{},
					GetErrs:   map[string]error{},
				}
				if tc.getErr != nil {
					kc.GetErrs["persistentvolumeclaims/"+tc.namespace+"/"+claim] = tc.getErr
				} else if tc.pvcJSON != "" {
					obj := k8stest.UnstructuredFromJSON(t, tc.pvcJSON)
					obj.SetName(claim)
					obj.SetNamespace(tc.namespace)
					kc.Objects["persistentvolumeclaims"] = []unstructured.Unstructured{obj}
				}
				orc := newMockedTestClient(k8stest.NewMockExecutor(nil))
				orc.KubeClient = kc
				orc.KubeContext = tc.kubeContext
				sm := orc.NewStorageManager(nil)
				err := sm.ValidateClusterMounts(orchestrator.JobDefinition{
					GKENamespace:  tc.namespace,
					RawMounts:     []string{tc.mount},
					NumSlices:     1,
					NodesPerSlice: 1,
				})
				if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("ValidateClusterMounts() = %v, want %q", err, tc.wantSub)
				}
			})
		}
	})
}

func TestValidateMountsCanonicalInlineOnlyDirDuplicates(t *testing.T) {
	sm := newTestClient().NewStorageManager(nil)
	dupCases := []struct {
		name   string
		mounts []string
	}{
		{name: "uri subpath vs only-dir=", mounts: []string{"gs://shared/train;/d1", "gs://shared;/d2;options=only-dir=train"}},
		{name: "uri subpath vs only-dir:", mounts: []string{"gs://shared/train;/d1", "gs://shared;/d2;options=only-dir:train"}},
		{name: "uri subpath vs slash-padded only-dir", mounts: []string{"gs://shared/train;/d1", "gs://shared;/d2;options=only-dir=/train/"}},
		{name: "only-dir= vs only-dir:", mounts: []string{"gs://shared;/d1;options=only-dir=train", "gs://shared;/d2;options=only-dir:train"}},
		{name: "only-dir= vs slash-padded only-dir", mounts: []string{"gs://shared;/d1;options=only-dir=train", "gs://shared;/d2;options=only-dir=/train/"}},
		{name: "matching extra options", mounts: []string{"gs://shared/train;/d1;options=implicit-dirs", "gs://shared;/d2;options=implicit-dirs,only-dir=train"}},
		{name: "reordered options", mounts: []string{"gs://shared/train;/d1;options=implicit-dirs,uid=1000", "gs://shared/train;/d2;options=uid=1000, implicit-dirs"}},
	}
	for _, tc := range dupCases {
		t.Run(tc.name, func(t *testing.T) {
			err := sm.ValidateJobMounts(tc.mounts)
			if err == nil || !strings.Contains(err.Error(), "duplicate volume source: gs://shared/train") {
				t.Errorf("ValidateMounts(%v) = %v, want duplicate volume source: gs://shared/train", tc.mounts, err)
			}
		})
	}

	okCases := []struct {
		name   string
		mounts []string
	}{
		{name: "distinct inline only-dir", mounts: []string{"gs://shared;/d1;options=only-dir=train", "gs://shared;/d2;options=only-dir=eval"}},
		{name: "profile shared gateway subpath vs dedicated only-dir gateway", mounts: []string{"gs://shared/train;/d1;profile=training", "gs://shared;/d2;profile=training;options=only-dir=train"}},
	}
	for _, tc := range okCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := sm.ValidateJobMounts(tc.mounts); err != nil {
				t.Errorf("ValidateMounts(%v) unexpected error: %v", tc.mounts, err)
			}
		})
	}
}

func TestParseExistingAndRenderedGatewayPV_NilAndMalformedGuards(t *testing.T) {
	if _, _, err := parseExistingAndRenderedGatewayPV(nil, "pv-empty", "spec: {}"); err == nil || !strings.Contains(err.Error(), "empty object") {
		t.Fatalf("parseExistingAndRenderedGatewayPV(nil) err = %v, want empty object error", err)
	}
	validObj := &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "pv-a"}}}
	if _, _, err := parseExistingAndRenderedGatewayPV(validObj, "pv-a", "spec: [\n"); err == nil || !strings.Contains(err.Error(), "failed to parse rendered gateway PV") {
		t.Fatalf("parseExistingAndRenderedGatewayPV(bad rendered YAML) err = %v, want rendered parse error", err)
	}
}

func TestGatewayRemediationCommandsPinKubeContext(t *testing.T) {
	const (
		kubeCtx = "gke_proj_us-central1_cluster"
		pvName  = "gcluster-gcsfuse-bkt-training-pv"
		pvcName = "gcluster-gcsfuse-bkt-training"
		ns      = "ml-team"
	)

	t.Run("recreateStaleGatewayPV unmanaged PV pins context", func(t *testing.T) {
		g := newMockedTestClient(nil)
		g.KubeContext = kubeCtx
		sm := g.NewStorageManager(nil)
		var existing existingGatewayPV
		existing.Status.Phase = "Released"
		_, _, err := sm.recreateStaleGatewayPV(g.KubeClient, pvName, existing, "")
		want := "kubectl --context " + kubeCtx + " delete pv " + pvName
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("recreateStaleGatewayPV() = %v, want %q", err, want)
		}
	})

	t.Run("recreateStaleGatewayPV managed PV deletes via KubeClient and polls until NotFound", func(t *testing.T) {
		exec := k8stest.NewMockExecutor(nil)
		var getCalls int
		mock := &k8stest.MockKubeClient{
			GetFunc: func(gvr schema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
				getCalls++
				if getCalls < 2 {
					return &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": name}}}, nil
				}
				return nil, apierrors.NewNotFound(PVGVR.GroupResource(), name)
			},
		}
		now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
		g := newMockedTestClient(exec)
		g.KubeContext = kubeCtx
		g.SetKubeClient(mock)
		g.SleepFunc = func(d time.Duration) { now = now.Add(d) }
		sm := g.NewStorageManager(nil)
		sm.Now = func() time.Time { return now }
		var existing existingGatewayPV
		existing.Metadata.Labels = map[string]string{ManagedByLabel: ManagedByValue}
		existing.Status.Phase = "Released"
		if _, _, err := sm.recreateStaleGatewayPV(mock, pvName, existing, ""); err != nil {
			t.Fatalf("recreateStaleGatewayPV() = %v, want nil", err)
		}
		if len(mock.Deleted["persistentvolumes"]) != 1 || mock.Deleted["persistentvolumes"][0] != pvName {
			t.Errorf("Deleted PVs = %v, want [%s]", mock.Deleted["persistentvolumes"], pvName)
		}
		if getCalls != 2 {
			t.Errorf("GetResource poll count = %d, want 2", getCalls)
		}
		if len(exec.Calls) != 0 {
			t.Errorf("expected 0 kubectl calls, got %v", exec.Calls)
		}
	})

	t.Run("waitForGatewayRelease polls via KubeClient and pins context on timeout remediation hints", func(t *testing.T) {
		exec := k8stest.NewMockExecutor(nil)
		mock := &k8stest.MockKubeClient{
			Objects: map[string][]unstructured.Unstructured{
				"persistentvolumes": {{Object: map[string]any{"metadata": map[string]any{"name": pvName}}}},
			},
		}
		g := newMockedTestClient(exec)
		g.KubeContext = kubeCtx
		g.SetKubeClient(mock)
		sm := g.NewStorageManager(nil)
		assertElapsed := newFakePollClock(t, g, sm)
		_, _, err := sm.waitForGatewayRelease(mock, pvName, pvcName, ns, "")
		assertElapsed(gatewayReleaseTimeout)
		wantDesc := "kubectl --context " + kubeCtx + " describe pvc " + pvcName + " -n " + ns
		wantDel := "kubectl --context " + kubeCtx + " delete pvc " + pvcName + " -n " + ns + " --ignore-not-found"
		if err == nil || !strings.Contains(err.Error(), wantDesc) || !strings.Contains(err.Error(), wantDel) {
			t.Fatalf("waitForGatewayRelease() = %v, want %q and %q", err, wantDesc, wantDel)
		}
		if len(exec.Calls) != 0 {
			t.Fatalf("expected 0 kubectl calls, got %v", exec.Calls)
		}
	})
}

func newFakePollClock(t *testing.T, c *Client, sm *StorageManager) func(want time.Duration) {
	t.Helper()
	start := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	now := start
	c.SleepFunc = func(d time.Duration) {
		if d != gatewayPVPollInterval {
			t.Errorf("poll sleep = %v, want %v", d, gatewayPVPollInterval)
		}
		now = now.Add(d)
	}
	sm.Now = func() time.Time { return now }
	return func(want time.Duration) {
		t.Helper()
		if got := now.Sub(start); got != want {
			t.Errorf("elapsed wait = %v, want %v", got, want)
		}
	}
}

func TestDeleteStorageGateway_PVDeleteFailurePinsContext(t *testing.T) {
	const (
		kubeCtx = "gke_proj_us-central1_cluster"
		pvName  = "gcluster-gcsfuse-bkt-training-pv"
		pvcName = "gcluster-gcsfuse-bkt-training"
		ns      = "ml-team"
	)
	pvc := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "PersistentVolumeClaim",
		"metadata": map[string]interface{}{
			"name":              pvcName,
			"uid":               "pvc-uid",
			"creationTimestamp": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
			"labels":            map[string]interface{}{ManagedByLabel: ManagedByValue},
		},
		"spec": map[string]interface{}{"volumeName": pvName},
	}}
	pv := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "PersistentVolume",
		"metadata": map[string]interface{}{
			"name":   pvName,
			"uid":    "pv-uid",
			"labels": map[string]interface{}{ManagedByLabel: ManagedByValue},
		},
		"spec": map[string]interface{}{"claimRef": map[string]interface{}{"uid": "pvc-uid"}},
	}}
	js := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "jobset.x-k8s.io/v1alpha2",
		"kind":       "JobSet",
		"metadata":   map[string]interface{}{"name": "job-a"},
		"spec": map[string]interface{}{
			"replicatedJobs": []interface{}{
				map[string]interface{}{
					"template": map[string]interface{}{
						"spec": map[string]interface{}{
							"template": map[string]interface{}{
								"spec": map[string]interface{}{
									"volumes": []interface{}{
										map[string]interface{}{
											"name":                  "data",
											"persistentVolumeClaim": map[string]interface{}{"claimName": pvcName},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}}
	mock := &k8stest.MockKubeClient{
		Namespace: ns,
		Objects: map[string][]unstructured.Unstructured{
			"jobsets":                {js},
			"persistentvolumeclaims": {pvc},
			"persistentvolumes":      {pv},
		},
		DeleteErrs: map[string]error{"persistentvolumes": fmt.Errorf("forbidden")},
	}
	c := newMockedTestClient(nil)
	c.KubeClient = mock
	c.KubeContext = kubeCtx
	snap, restore := logging.CaptureForTesting(t)
	defer restore()
	if err := c.CancelJob("job-a", orchestrator.CancelOptions{ClusterName: "clus"}, []string{"gcluster-gcsfuse-"}); err != nil {
		t.Fatalf("CancelJob() err = %v", err)
	}
	_, errOut := snap()
	want := "kubectl --context " + kubeCtx + " delete pv " + pvName
	if !strings.Contains(errOut, want) {
		t.Fatalf("deleteStorageGateway stderr = %q, want %q", errOut, want)
	}
}

func TestCheckNFSPVCreatePermission(t *testing.T) {
	t.Run("allowed caches nfsAuthChecked and uses CheckAccess", func(t *testing.T) {
		exec := k8stest.NewMockExecutor(nil)
		mock := &k8stest.MockKubeClient{}
		c := newMockedTestClient(exec)
		c.SetKubeClient(mock)
		sm := c.NewStorageManager(nil)
		if err := sm.CheckNFSPVCreatePermission("10.0.0.1:/export", false); err != nil {
			t.Fatalf("first CheckNFSPVCreatePermission() err = %v", err)
		}
		if err := sm.CheckNFSPVCreatePermission("10.0.0.1:/export", false); err != nil {
			t.Fatalf("second CheckNFSPVCreatePermission() err = %v", err)
		}
		if len(mock.AccessChecks) != 1 {
			t.Fatalf("CheckAccess calls = %d, want 1 (cached)", len(mock.AccessChecks))
		}
		want := k8stest.AccessCheck{Verb: "create", Group: "", Resource: "persistentvolumes", Namespace: ""}
		if mock.AccessChecks[0] != want {
			t.Errorf("CheckAccess = %+v, want %+v", mock.AccessChecks[0], want)
		}
		if len(exec.Calls) != 0 {
			t.Errorf("expected 0 kubectl calls, got %v", exec.Calls)
		}
	})

	t.Run("denied returns actionable PVC guidance", func(t *testing.T) {
		mock := &k8stest.MockKubeClient{
			CheckAccessFunc: func(context.Context, string, string, string, string) (bool, error) {
				return false, nil
			},
		}
		c := newMockedTestClient(k8stest.NewMockExecutor(nil))
		c.SetKubeClient(mock)
		err := c.NewStorageManager(nil).CheckNFSPVCreatePermission("10.0.0.1:/export", false)
		if err == nil || !strings.Contains(err.Error(), `--mount "<pvc-name>;<dest>"`) {
			t.Fatalf("denied CheckNFSPVCreatePermission() err = %v, want PVC mount hint", err)
		}
	})

	t.Run("API error propagates verification failure", func(t *testing.T) {
		boom := errors.New("apiserver timeout")
		mock := &k8stest.MockKubeClient{
			CheckAccessFunc: func(context.Context, string, string, string, string) (bool, error) {
				return false, boom
			},
		}
		c := newMockedTestClient(k8stest.NewMockExecutor(nil))
		c.SetKubeClient(mock)
		err := c.NewStorageManager(nil).CheckNFSPVCreatePermission("10.0.0.1:/export", false)
		if !errors.Is(err, boom) || !strings.Contains(err.Error(), "failed to verify cluster-scoped PersistentVolume create permission") {
			t.Fatalf("error CheckNFSPVCreatePermission() err = %v, want wrapped %v", err, boom)
		}
	})

	t.Run("fails closed on KubeClient init error and skips when context is unset", func(t *testing.T) {
		cUnset := newMockedTestClient(k8stest.NewMockExecutor(nil))
		cUnset.SetKubeClient(nil)
		if err := cUnset.NewStorageManager(nil).CheckNFSPVCreatePermission("10.0.0.1:/export", false); err != nil {
			t.Fatalf("unconfigured CheckNFSPVCreatePermission() err = %v, want nil", err)
		}

		cBroken := newMockedTestClient(k8stest.NewMockExecutor(nil))
		cBroken.SetKubeClient(nil)
		cBroken.KubeContext = "missing-ctx"
		if err := cBroken.NewStorageManager(nil).CheckNFSPVCreatePermission("10.0.0.1:/export", false); err == nil || !strings.Contains(err.Error(), "failed to verify cluster-scoped PersistentVolume create permission") {
			t.Fatalf("broken-context CheckNFSPVCreatePermission() err = %v, want fail-closed init error", err)
		}
	})
}

func TestStaleGatewayPVCleanup_ErrorsAndEdgeCases(t *testing.T) {
	const pvName = "gcluster-gcsfuse-bkt-pv"
	var managed existingGatewayPV
	managed.Metadata.Labels = map[string]string{ManagedByLabel: ManagedByValue}
	managed.Status.Phase = "Released"

	t.Run("recreateStaleGatewayPV ignores NotFound from DeleteResource", func(t *testing.T) {
		mock := &k8stest.MockKubeClient{
			DeleteErrs: map[string]error{"persistentvolumes": apierrors.NewNotFound(PVGVR.GroupResource(), pvName)},
		}
		c := newMockedTestClient(k8stest.NewMockExecutor(nil))
		c.SetKubeClient(mock)
		if replacement, replaced, err := c.NewStorageManager(nil).recreateStaleGatewayPV(mock, pvName, managed, ""); err != nil || replaced || replacement != nil {
			t.Fatalf("recreateStaleGatewayPV(NotFound) = (%v, %v, %v), want (nil, false, nil)", replacement, replaced, err)
		}
	})

	t.Run("recreateStaleGatewayPV returns DeleteResource error and timeout error", func(t *testing.T) {
		boom := errors.New("delete forbidden")
		c := newMockedTestClient(k8stest.NewMockExecutor(nil))
		mockDelErr := &k8stest.MockKubeClient{DeleteErrs: map[string]error{"persistentvolumes": boom}}
		c.SetKubeClient(mockDelErr)
		if _, _, err := c.NewStorageManager(nil).recreateStaleGatewayPV(mockDelErr, pvName, managed, ""); !errors.Is(err, boom) {
			t.Fatalf("recreateStaleGatewayPV(delete err) = %v, want %v", err, boom)
		}

		c2 := newMockedTestClient(k8stest.NewMockExecutor(nil))
		mockTimeout := &k8stest.MockKubeClient{
			GetFunc: func(schema.GroupVersionResource, string, string) (*unstructured.Unstructured, error) {
				return &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": pvName}}}, nil
			},
		}
		c2.SetKubeClient(mockTimeout)
		sm := c2.NewStorageManager(nil)
		assertElapsed := newFakePollClock(t, c2, sm)
		if _, _, err := sm.recreateStaleGatewayPV(mockTimeout, pvName, managed, ""); err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("recreateStaleGatewayPV(timeout) = %v, want timeout error", err)
		}
		assertElapsed(staleGatewayDeleteTimeout)

		pollForbidden := apierrors.NewForbidden(PVGVR.GroupResource(), pvName, errors.New("get forbidden"))
		c3 := newMockedTestClient(k8stest.NewMockExecutor(nil))
		mockPollErr := &k8stest.MockKubeClient{GetErr: pollForbidden}
		c3.SetKubeClient(mockPollErr)
		if _, _, err := c3.NewStorageManager(nil).recreateStaleGatewayPV(mockPollErr, pvName, managed, ""); !errors.Is(err, pollForbidden) || !strings.Contains(err.Error(), "failed to verify deletion of stale gateway PV") {
			t.Fatalf("recreateStaleGatewayPV(poll err) = %v, want wrapped %v", err, pollForbidden)
		}
	})

	t.Run("waitForGatewayRelease succeeds when PV disappears and fails fast on API error", func(t *testing.T) {
		var calls int
		now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
		c := newMockedTestClient(k8stest.NewMockExecutor(nil))
		mock := &k8stest.MockKubeClient{
			GetFunc: func(schema.GroupVersionResource, string, string) (*unstructured.Unstructured, error) {
				calls++
				if calls < 3 {
					return &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": pvName}}}, nil
				}
				return nil, apierrors.NewNotFound(PVGVR.GroupResource(), pvName)
			},
		}
		c.SetKubeClient(mock)
		c.SleepFunc = func(d time.Duration) { now = now.Add(d) }
		sm := c.NewStorageManager(nil)
		sm.Now = func() time.Time { return now }
		if _, _, err := sm.waitForGatewayRelease(mock, pvName, "pvc", "ns", ""); err != nil {
			t.Fatalf("waitForGatewayRelease() = %v, want nil", err)
		}
		if calls != 3 {
			t.Errorf("poll calls = %d, want 3", calls)
		}

		apiErr := apierrors.NewForbidden(PVGVR.GroupResource(), pvName, errors.New("forbidden"))
		cErr := newMockedTestClient(k8stest.NewMockExecutor(nil))
		mockErr := &k8stest.MockKubeClient{GetErr: apiErr}
		cErr.SetKubeClient(mockErr)
		if _, _, err := cErr.NewStorageManager(nil).waitForGatewayRelease(mockErr, pvName, "pvc", "ns", ""); !errors.Is(err, apiErr) {
			t.Fatalf("waitForGatewayRelease(apiErr) = %v, want %v", err, apiErr)
		}
	})
}

func TestWaitForGatewayRelease_TransientErrors(t *testing.T) {
	const pvName = "gcluster-gcsfuse-bkt-pv"

	t.Run("retries transient 503 until PV disappears", func(t *testing.T) {
		var calls int
		now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
		c := newMockedTestClient(k8stest.NewMockExecutor(nil))
		mock := &k8stest.MockKubeClient{
			GetFunc: func(schema.GroupVersionResource, string, string) (*unstructured.Unstructured, error) {
				calls++
				switch calls {
				case 1:
					return &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": pvName}}}, nil
				case 2:
					return nil, apierrors.NewServiceUnavailable("apiserver busy")
				default:
					return nil, apierrors.NewNotFound(PVGVR.GroupResource(), pvName)
				}
			},
		}
		c.SetKubeClient(mock)
		c.SleepFunc = func(d time.Duration) { now = now.Add(d) }
		sm := c.NewStorageManager(nil)
		sm.Now = func() time.Time { return now }
		if _, _, err := sm.waitForGatewayRelease(mock, pvName, "pvc", "ns", ""); err != nil {
			t.Fatalf("waitForGatewayRelease(transient 503) = %v, want nil", err)
		}
		if calls != 3 {
			t.Errorf("poll calls = %d, want 3", calls)
		}
	})

	t.Run("surfaces persistent transient error at deadline without PVC hint", func(t *testing.T) {
		transientErr := apierrors.NewServiceUnavailable("apiserver busy")
		now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
		c := newMockedTestClient(k8stest.NewMockExecutor(nil))
		mock := &k8stest.MockKubeClient{GetErr: transientErr}
		c.SetKubeClient(mock)
		c.SleepFunc = func(d time.Duration) { now = now.Add(d) }
		sm := c.NewStorageManager(nil)
		sm.Now = func() time.Time { return now }
		_, _, err := sm.waitForGatewayRelease(mock, pvName, "pvc", "ns", "")
		if !errors.Is(err, transientErr) || strings.Contains(err.Error(), "waiting for PVC") {
			t.Fatalf("waitForGatewayRelease(persistent 503) = %v, want wrapped ServiceUnavailable without PVC hint", err)
		}
	})
}

func TestWaitForGatewayRelease_AllTransientPredicatesAndRecovery(t *testing.T) {
	const pvName = "gcluster-gcsfuse-bkt-pv"

	t.Run("retries 429, 504/timeout, DeadlineExceeded, and net.Error timeout and fails fast on 401", func(t *testing.T) {
		for _, trErr := range []error{
			apierrors.NewTooManyRequests("throttled", 1),
			apierrors.NewServerTimeout(PVGVR.GroupResource(), "get", 1),
			apierrors.NewTimeoutError("gateway timeout", 1),
			fmt.Errorf("Get PV: %w", context.DeadlineExceeded),
			&net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded},
		} {
			var calls int
			now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
			c := newMockedTestClient(k8stest.NewMockExecutor(nil))
			mock := &k8stest.MockKubeClient{
				GetFunc: func(schema.GroupVersionResource, string, string) (*unstructured.Unstructured, error) {
					calls++
					if calls == 1 {
						return nil, trErr
					}
					return nil, apierrors.NewNotFound(PVGVR.GroupResource(), pvName)
				},
			}
			c.SetKubeClient(mock)
			c.SleepFunc = func(d time.Duration) { now = now.Add(d) }
			sm := c.NewStorageManager(nil)
			sm.Now = func() time.Time { return now }
			if _, _, err := sm.waitForGatewayRelease(mock, pvName, "pvc", "ns", ""); err != nil || calls != 2 {
				t.Fatalf("waitForGatewayRelease(%v) = %v (calls=%d), want nil after 2 polls", trErr, err, calls)
			}
		}

		unauthErr := apierrors.NewUnauthorized("expired token")
		cUnauth := newMockedTestClient(k8stest.NewMockExecutor(nil))
		mockUnauth := &k8stest.MockKubeClient{GetErr: unauthErr}
		cUnauth.SetKubeClient(mockUnauth)
		if _, _, err := cUnauth.NewStorageManager(nil).waitForGatewayRelease(mockUnauth, pvName, "pvc", "ns", ""); !errors.Is(err, unauthErr) {
			t.Fatalf("waitForGatewayRelease(401) = %v, want wrapped Unauthorized", err)
		}
	})

	t.Run("clears recovered transient error so subsequent timeout still reports PVC hint", func(t *testing.T) {
		var calls int
		now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
		c := newMockedTestClient(k8stest.NewMockExecutor(nil))
		mock := &k8stest.MockKubeClient{
			GetFunc: func(schema.GroupVersionResource, string, string) (*unstructured.Unstructured, error) {
				calls++
				if calls == 1 {
					return nil, apierrors.NewServiceUnavailable("apiserver busy")
				}
				return &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": pvName}}}, nil
			},
		}
		c.SetKubeClient(mock)
		c.SleepFunc = func(d time.Duration) { now = now.Add(d) }
		sm := c.NewStorageManager(nil)
		sm.Now = func() time.Time { return now }
		if _, _, err := sm.waitForGatewayRelease(mock, pvName, "pvc", "ns", ""); err == nil || !strings.Contains(err.Error(), "waiting for PVC ns/pvc") {
			t.Fatalf("waitForGatewayRelease(recovered transient -> timeout) = %v, want PVC remediation hint", err)
		}
	})
}

func TestGatewayPVCleanup_UIDPreconditionsAndConcurrentRecreate(t *testing.T) {
	const pvName = "gcluster-gcsfuse-bkt-pv"
	var managed existingGatewayPV
	managed.Metadata.Labels = map[string]string{ManagedByLabel: ManagedByValue}
	managed.Status.Phase = "Released"

	t.Run("waitForGatewayRelease exits immediately when concurrent submit recreates PV with new UID", func(t *testing.T) {
		const oldUID k8stypes.UID = "uid-old-111"
		const newUID k8stypes.UID = "uid-new-222"
		var calls int
		now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
		c := newMockedTestClient(k8stest.NewMockExecutor(nil))
		c.SetKubeClient(&k8stest.MockKubeClient{
			GetFunc: func(schema.GroupVersionResource, string, string) (*unstructured.Unstructured, error) {
				calls++
				if calls == 1 {
					return &unstructured.Unstructured{Object: map[string]any{
						"metadata": map[string]any{"name": pvName, "uid": string(oldUID), "deletionTimestamp": "2026-12-16T00:00:00Z"},
					}}, nil
				}
				return &unstructured.Unstructured{Object: map[string]any{
					"metadata": map[string]any{"name": pvName, "uid": string(newUID)},
				}}, nil
			},
		})
		c.SleepFunc = func(d time.Duration) { now = now.Add(d) }
		sm := c.NewStorageManager(nil)
		sm.Now = func() time.Time { return now }
		if err := sm.CheckExistingGatewayPV(pvName, "pvc", "ns", "metadata:\n  name: "+pvName+"\n", false); err != nil {
			t.Fatalf("CheckExistingGatewayPV(terminating -> recreated UID) = %v, want nil", err)
		}
		if calls != 2 {
			t.Errorf("GetResource calls = %d, want 2 (initial inspect + 1 poll returning replacement PV reused for re-validation)", calls)
		}
	})

	t.Run("recreateStaleGatewayPV passes UID precondition and exits when replaced with new UID", func(t *testing.T) {
		const oldUID k8stypes.UID = "uid-stale-111"
		const newUID k8stypes.UID = "uid-fresh-222"
		var calls int
		mock := &k8stest.MockKubeClient{
			GetFunc: func(schema.GroupVersionResource, string, string) (*unstructured.Unstructured, error) {
				calls++
				if calls == 1 {
					return &unstructured.Unstructured{Object: map[string]any{
						"metadata": map[string]any{
							"name":   pvName,
							"uid":    string(oldUID),
							"labels": map[string]any{ManagedByLabel: ManagedByValue},
						},
						"status": map[string]any{"phase": "Released"},
					}}, nil
				}
				return &unstructured.Unstructured{Object: map[string]any{
					"metadata": map[string]any{"name": pvName, "uid": string(newUID)},
				}}, nil
			},
		}
		now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
		c := newMockedTestClient(k8stest.NewMockExecutor(nil))
		c.SetKubeClient(mock)
		c.SleepFunc = func(d time.Duration) { now = now.Add(d) }
		sm := c.NewStorageManager(nil)
		sm.Now = func() time.Time { return now }
		if err := sm.CheckExistingGatewayPV(pvName, "pvc", "ns", "metadata:\n  name: "+pvName+"\n", false); err != nil {
			t.Fatalf("CheckExistingGatewayPV(stale -> recreated UID) = %v, want nil", err)
		}
		pre := mock.DeletePre[pvName]
		if pre == nil || pre.UID == nil || *pre.UID != oldUID {
			t.Fatalf("DeleteResource precondition = %+v, want UID %q", pre, oldUID)
		}
		if calls != 2 {
			t.Errorf("GetResource calls = %d, want 2", calls)
		}
	})

	t.Run("recreateStaleGatewayPV treats UID precondition Conflict as already replaced", func(t *testing.T) {
		const oldUID k8stypes.UID = "uid-stale-111"
		mock := &k8stest.MockKubeClient{
			DeleteErrs: map[string]error{
				"persistentvolumes": apierrors.NewConflict(PVGVR.GroupResource(), pvName, errors.New("UID precondition failed")),
			},
		}
		c := newMockedTestClient(k8stest.NewMockExecutor(nil))
		c.SetKubeClient(mock)
		if replacement, replaced, err := c.NewStorageManager(nil).recreateStaleGatewayPV(mock, pvName, managed, oldUID); err != nil || !replaced || replacement != nil {
			t.Fatalf("recreateStaleGatewayPV(Conflict) = (%v, %v, %v), want (nil, true, nil)", replacement, replaced, err)
		}
	})
}

func TestCheckExistingGatewayPV_RevalidatesReplacement(t *testing.T) {
	const pvName = "gcluster-filestore-myinst-my-share-default"
	const pvcName = "gcluster-filestore-myinst-my-share"
	renderedYAML := "apiVersion: v1\nkind: PersistentVolume\nmetadata:\n  name: " + pvName + "\nspec:\n  storageClassName: \"\"\n  capacity:\n    storage: 1024Gi\n  nfs:\n    path: /my-share\n    server: 10.0.0.2\n"
	pvJSON := func(uid, extraMeta, path, storage, claimRef, phase string) *unstructured.Unstructured {
		obj := k8stest.UnstructuredFromJSON(t, `{"metadata":{"name":"`+pvName+`","uid":"`+uid+`"`+extraMeta+`},"spec":{"storageClassName":"","capacity":{"storage":"`+storage+`"}`+claimRef+`,"nfs":{"path":"`+path+`","server":"10.0.0.2"}},"status":{"phase":"`+phase+`"}}`)
		return &obj
	}
	managedMeta := `,"labels":{"` + ManagedByLabel + `":"` + ManagedByValue + `"}`
	termMeta := `,"deletionTimestamp":"2026-12-16T00:00:00Z"`

	tests := []struct {
		name           string
		gets           []*unstructured.Unstructured
		deleteConflict bool
		wantErr        string
		wantGets       int
	}{
		{
			name:           "409 conflict with mismatched NFS export fails",
			gets:           []*unstructured.Unstructured{pvJSON("uid-1", managedMeta, "/my-share", "1024Gi", "", "Released"), pvJSON("uid-2", "", "/my_share", "1024Gi", "", "Bound")},
			deleteConflict: true,
			wantErr:        "already serves a different NFS export",
			wantGets:       2,
		},
		{
			name:     "pvReplaced with mismatched capacity fails",
			gets:     []*unstructured.Unstructured{pvJSON("uid-1", termMeta, "/my-share", "1024Gi", "", "Bound"), pvJSON("uid-2", "", "/my-share", "2048Gi", "", "Bound")},
			wantErr:  "2048Gi",
			wantGets: 2,
		},
		{
			name:     "pvReplaced with conflicting claimRef fails",
			gets:     []*unstructured.Unstructured{pvJSON("uid-1", termMeta, "/my-share", "1024Gi", "", "Bound"), pvJSON("uid-2", "", "/my-share", "1024Gi", `,"claimRef":{"namespace":"other-ns","name":"other-pvc"}`, "Bound")},
			wantErr:  "other-ns/other-pvc",
			wantGets: 2,
		},
		{
			name:           "409 conflict with unmanaged Released PV fails",
			gets:           []*unstructured.Unstructured{pvJSON("uid-1", managedMeta, "/my-share", "1024Gi", "", "Released"), pvJSON("uid-2", "", "/my-share", "1024Gi", "", "Released")},
			deleteConflict: true,
			wantErr:        "will not delete it",
			wantGets:       2,
		},
		{
			name:           "409 conflict with terminating replacement waits until deleted",
			gets:           []*unstructured.Unstructured{pvJSON("uid-1", managedMeta, "/my-share", "1024Gi", "", "Released"), pvJSON("uid-2", termMeta, "/my-share", "1024Gi", "", "Bound"), nil},
			deleteConflict: true,
			wantGets:       3,
		},
		{
			name:           "409 conflict where replacement already disappeared succeeds",
			gets:           []*unstructured.Unstructured{pvJSON("uid-1", managedMeta, "/my-share", "1024Gi", "", "Released"), nil},
			deleteConflict: true,
			wantGets:       2,
		},
		{
			name:           "repeated replacements stop after max attempts",
			gets:           []*unstructured.Unstructured{pvJSON("uid-1", managedMeta, "/my-share", "1024Gi", "", "Released"), pvJSON("uid-2", managedMeta, "/my-share", "1024Gi", "", "Released"), pvJSON("uid-3", managedMeta, "/my-share", "1024Gi", "", "Released")},
			deleteConflict: true,
			wantErr:        "was recreated concurrently with a new UID by another operation on all 3 attempts; wait a moment and resubmit",
			wantGets:       3,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			mock := &k8stest.MockKubeClient{
				GetFunc: func(schema.GroupVersionResource, string, string) (*unstructured.Unstructured, error) {
					if calls >= len(tc.gets) {
						t.Fatalf("unexpected GetResource call %d", calls+1)
					}
					obj := tc.gets[calls]
					calls++
					if obj == nil {
						return nil, apierrors.NewNotFound(PVGVR.GroupResource(), pvName)
					}
					return obj.DeepCopy(), nil
				},
			}
			if tc.deleteConflict {
				mock.DeleteErrs = map[string]error{"persistentvolumes": apierrors.NewConflict(PVGVR.GroupResource(), pvName, errors.New("UID precondition failed"))}
			}
			now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
			c := newMockedTestClient(k8stest.NewMockExecutor(nil))
			c.SetKubeClient(mock)
			c.SleepFunc = func(d time.Duration) { now = now.Add(d) }
			sm := c.NewStorageManager(nil)
			sm.Now = func() time.Time { return now }
			err := sm.CheckExistingGatewayPV(pvName, pvcName, "default", renderedYAML, false)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("CheckExistingGatewayPV() = %v, want nil", err)
				}
			} else {
				k8stest.AssertErrContains(t, err, tc.wantErr)
			}
			if calls != tc.wantGets {
				t.Errorf("GetResource calls = %d, want %d", calls, tc.wantGets)
			}
		})
	}
}

func TestStorageManager_KubernetesSkipsGCSFuseSidecar(t *testing.T) {
	mockExec := k8stest.NewMockExecutor(nil)
	k8sKC := &k8stest.MockKubeClient{
		Namespace: "default",
		GetCounts: map[string]int{},
		Objects: map[string][]unstructured.Unstructured{
			"persistentvolumeclaims": {k8stest.PVCObject("default", "shared-pvc", "pv-shared", "standard", "gcsfuse.csi.storage.gke.io")},
		},
	}
	k8sOrc := newMockedTestClient(mockExec)
	k8sOrc.KubeClient = k8sKC
	k8sSM := k8sOrc.NewStorageManager(nil)
	if k8sSM.pvcNeedsGCSFuseSidecar("shared-pvc", orchestrator.JobDefinition{}, newMountBuildState()) {
		t.Errorf("TypeK8s must never inject GCSFuse sidecar for PVCs")
	}
	if len(k8sKC.GetCounts) != 0 || len(mockExec.Calls) != 0 {
		t.Errorf("TypeK8s pvcNeedsGCSFuseSidecar made unexpected calls: kube=%v exec=%v", k8sKC.GetCounts, mockExec.Calls)
	}
}

func TestStorageManagerWithoutCloudMountsRejectsThem(t *testing.T) {
	sm := newMockedTestClient(k8stest.NewMockExecutor(nil)).NewStorageManager(nil)
	if sm.cloud != nil {
		t.Fatalf("Kubernetes NewStorageManager(nil).cloud = %#v, want nil", sm.cloud)
	}
	job := orchestrator.JobDefinition{WorkloadName: "w1", GKENamespace: "default"}
	for _, mount := range []string{"filestore://inst/share;/data", "gs://bkt;/data", "gs://bkt;/data;profile=training"} {
		if _, _, err := sm.ProcessMounts([]string{mount}, job); err == nil || !strings.Contains(err.Error(), "is not supported by this cluster's orchestrator") {
			t.Errorf("ProcessMounts(%q) err = %v, want unsupported cloud mount error", mount, err)
		}
	}
	if err := sm.RunStorageProfilePreflight([]string{"gs://bkt;/data;profile=training"}, "proj", "us-central1", false); err != nil {
		t.Errorf("RunStorageProfilePreflight() = %v, want nil", err)
	}
	if sm.pvcNeedsGCSFuseSidecar("gcluster-gcsfuse-bkt", job, newMountBuildState()) {
		t.Error("pvcNeedsGCSFuseSidecar() = true, want false")
	}
}

func TestResetStorageCaches_PreservesClusterAPICaches(t *testing.T) {
	t.Parallel()
	inv := &Inventory{LabelScheme: SchemeTPUSlice}
	addons := AddonPlan{Resolved: true, JobSetEnabled: true, KueueEnabled: true}
	o := newTestClient(func(o *Client) {
		o.inspectedPVCs = map[string]PVCInspectResult{"default/pvc": {VolumeName: "pv-1"}}
		o.nfsAuthChecked = true
		o.tpuSliceAPIChecked = true
		o.tpuSliceAPIPresent = true
		o.tpuSliceAPIContext = "ctx-1"
		o.Inventory = inv
		o.Addons = addons
	})
	o.resetStorageCaches()
	if len(o.inspectedPVCs) != 0 || o.nfsAuthChecked {
		t.Errorf("resetStorageCaches() left pvcs=%v nfs=%v, want both cleared", o.inspectedPVCs, o.nfsAuthChecked)
	}
	if !o.tpuSliceAPIChecked || !o.tpuSliceAPIPresent || o.tpuSliceAPIContext != "ctx-1" {
		t.Errorf("resetStorageCaches() cleared TPU slice API cache: checked=%v present=%v ctx=%q", o.tpuSliceAPIChecked, o.tpuSliceAPIPresent, o.tpuSliceAPIContext)
	}
	if o.Inventory != inv || o.Addons != addons {
		t.Errorf("resetStorageCaches() disturbed Inventory=%v or Addons=%+v", o.Inventory, o.Addons)
	}
}

func TestCheckExistingGatewayPV_ClaimRef(t *testing.T) {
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

	t.Run("matching claimRef succeeds", func(t *testing.T) {
		pvObj := k8stest.UnstructuredFromJSON(t, `{"metadata":{"name":"`+pvName+`"},"spec":{"storageClassName":"","capacity":{"storage":"1Ti"},"claimRef":{"namespace":"default","name":"`+pvcName+`"},"nfs":{"path":"/export","server":"10.0.0.1"}},"status":{"phase":"Bound"}}`)
		c := newMockedTestClient(k8stest.NewMockExecutor(nil))
		c.KubeClient = &k8stest.MockKubeClient{
			Namespace: "default",
			Objects:   map[string][]unstructured.Unstructured{"persistentvolumes": {pvObj}},
		}
		sm := c.NewStorageManager(nil)
		if err := sm.CheckExistingGatewayPV(pvName, pvcName, "default", renderedYAML, false); err != nil {
			t.Fatalf("expected matching claimRef to pass, got: %v", err)
		}
	})

	for _, tc := range []struct {
		name     string
		claimRef string
		want     []string
		forbid   []string
	}{
		{
			name:     "different PVC same namespace",
			claimRef: `"namespace":"default","name":"other-pvc"`,
			want: []string{
				"default/other-pvc",
				"kubectl --context ctx-prod delete pvc other-pvc -n default",
			},
		},
		{
			name:     "same PVC different namespace",
			claimRef: `"namespace":"other-ns","name":"` + pvcName + `"`,
			want: []string{
				"other-ns/" + pvcName,
				"kubectl --context ctx-prod delete pvc " + pvcName + " -n other-ns",
			},
		},
		{
			name:     "claimRef with namespace only",
			claimRef: `"namespace":"other-ns"`,
			want: []string{
				`namespace "other-ns" (empty claimRef.name)`,
			},
			forbid: []string{"delete pvc", "other-ns/"},
		},
		{
			name:     "claimRef with name only",
			claimRef: `"name":"other-pvc"`,
			want: []string{
				`PersistentVolumeClaim "other-pvc" (missing claimRef.namespace)`,
			},
			forbid: []string{"delete pvc"},
		},
		{
			name:     "claimRef with flag-like name omits delete pvc hint",
			claimRef: `"namespace":"default","name":"--all"`,
			want: []string{
				`invalid spec.claimRef target "default"/"--all"`,
			},
			forbid: []string{"delete pvc"},
		},
		{
			name:     "claimRef with shell metacharacters in namespace omits delete pvc hint",
			claimRef: `"namespace":"bad;ns","name":"other-pvc"`,
			want: []string{
				`invalid spec.claimRef target "bad;ns"/"other-pvc"`,
			},
			forbid: []string{"delete pvc"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pvObj := k8stest.UnstructuredFromJSON(t, `{"metadata":{"name":"`+pvName+`"},"spec":{"storageClassName":"","capacity":{"storage":"1Ti"},"claimRef":{`+tc.claimRef+`},"nfs":{"path":"/export","server":"10.0.0.1"}},"status":{"phase":"Bound"}}`)
			c := newMockedTestClient(k8stest.NewMockExecutor(nil))
			c.KubeClient = &k8stest.MockKubeClient{
				Namespace: "default",
				Objects:   map[string][]unstructured.Unstructured{"persistentvolumes": {pvObj}},
			}
			c.KubeContext = "ctx-prod"
			sm := c.NewStorageManager(nil)
			err := sm.CheckExistingGatewayPV(pvName, pvcName, "default", renderedYAML, false)
			k8stest.AssertErrContains(t, err, append(tc.want,
				"kubectl --context ctx-prod delete pv "+pvName,
				`--mount "<pvc-name>;<dest>"`,
			)...)
			for _, f := range tc.forbid {
				if strings.Contains(err.Error(), f) {
					t.Fatalf("error %q must not contain %q", err.Error(), f)
				}
			}
			if strings.Count(err.Error(), "default/"+pvcName) != 1 {
				t.Fatalf("expected target claim default/%s to appear once, got: %v", pvcName, err)
			}
		})
	}

	t.Run("malformed non-string spec.claimRef fails closed", func(t *testing.T) {
		pvObj := k8stest.UnstructuredFromJSON(t, `{"metadata":{"name":"`+pvName+`"},"spec":{"storageClassName":"","capacity":{"storage":"1Ti"},"claimRef":{"name":123,"namespace":"default"},"nfs":{"path":"/export","server":"10.0.0.1"}},"status":{"phase":"Bound"}}`)
		c := newMockedTestClient(k8stest.NewMockExecutor(nil))
		c.KubeClient = &k8stest.MockKubeClient{
			Namespace: "default",
			Objects:   map[string][]unstructured.Unstructured{"persistentvolumes": {pvObj}},
		}
		sm := c.NewStorageManager(nil)
		err := sm.CheckExistingGatewayPV(pvName, pvcName, "default", renderedYAML, false)
		k8stest.AssertErrContains(t, err, "failed to parse existing gateway PV", "claimRef.name")
	})

	t.Run("Released PV with stale claimRef is still deleted and recreated", func(t *testing.T) {
		pvObj := k8stest.UnstructuredFromJSON(t, `{"metadata":{"name":"`+pvName+`","labels":{"gcluster.google.com/managed-by":"cluster-toolkit"}},"spec":{"storageClassName":"","capacity":{"storage":"1Ti"},"claimRef":{"namespace":"other-ns","name":"old-pvc"},"nfs":{"path":"/export","server":"10.0.0.1"}},"status":{"phase":"Released"}}`)
		exec := k8stest.NewMockExecutor(nil)
		kc := &k8stest.MockKubeClient{
			Namespace: "default",
			Objects:   map[string][]unstructured.Unstructured{"persistentvolumes": {pvObj}},
		}
		c := newMockedTestClient(exec)
		c.KubeClient = kc
		sm := c.NewStorageManager(nil)
		if err := sm.CheckExistingGatewayPV(pvName, pvcName, "default", renderedYAML, false); err != nil {
			t.Fatalf("expected Released PV to be recreated, got: %v", err)
		}
		if len(exec.Calls) != 0 {
			t.Fatalf("expected 0 kubectl calls, got %v", exec.Calls)
		}
		if wantDeleted := []string{pvName}; !slices.Equal(kc.Deleted["persistentvolumes"], wantDeleted) {
			t.Fatalf("Deleted[persistentvolumes] = %v, want %v", kc.Deleted["persistentvolumes"], wantDeleted)
		}
	})
}

func TestValidateClusterMounts_TypeK8sRejectsCloudURIsWithProjectID(t *testing.T) {
	for _, proj := range []string{"ar-build-proj", ""} {
		mockExec := k8stest.NewMockExecutor(nil)
		orc := newTestK8sOrchestrator(mockExec)
		sm := orc.client.NewStorageManager(nil)
		for _, tc := range []struct {
			mount      string
			wantScheme string
		}{
			{"gs://my-bkt;/data", "(gs://)"},
			{"gs://my-bkt;/data;profile=training", "(gs://)"},
			{"filestore://my-inst/share;/data", "(filestore://)"},
		} {
			err := sm.ValidateClusterMounts(orchestrator.JobDefinition{
				ProjectID: proj,
				RawMounts: []string{tc.mount},
			})
			if err == nil || !strings.Contains(err.Error(), "uses a Cloud URI "+tc.wantScheme) || !strings.Contains(err.Error(), "is not supported by this cluster's orchestrator") || !strings.Contains(err.Error(), `"nfs://<server>/<export>;<dest>"`) {
				t.Fatalf("ValidateClusterMounts(%q, proj=%q) on TypeK8s = %v, want Cloud URI %s unsupported error naming nfs://", tc.mount, proj, err, tc.wantScheme)
			}
			if strings.Contains(err.Error(), "requires a GCP project") {
				t.Errorf("ValidateClusterMounts(%q, proj=%q) on TypeK8s emitted --project error: %v", tc.mount, proj, err)
			}
			if len(mockExec.Calls) != 0 {
				t.Errorf("ValidateClusterMounts(%q, proj=%q) on TypeK8s spawned subprocesses %v, want 0", tc.mount, proj, mockExec.Calls)
			}
		}
	}

	// Positive allow-path: nfs:// on a TypeK8s orchestrator proceeds to cluster RBAC preflight.
	nfsExec := k8stest.NewMockExecutor(nil)
	mk := &k8stest.MockKubeClient{Namespace: "default"}
	orc := newTestK8sOrchestrator(nfsExec, func(o *Orchestrator) {
		o.client.KubeClient = mk
	})
	sm := orc.client.NewStorageManager(nil)
	if err := sm.ValidateClusterMounts(orchestrator.JobDefinition{
		ProjectID: "ar-build-proj",
		RawMounts: []string{"nfs://10.0.0.1/exports;/data"},
	}); err != nil {
		t.Fatalf("ValidateClusterMounts(nfs://) on TypeK8s unexpected error: %v", err)
	}
	if len(nfsExec.Calls) != 0 {
		t.Errorf("ValidateClusterMounts(nfs://) on TypeK8s spawned subprocesses %v, want 0", nfsExec.Calls)
	}
	if len(mk.AccessChecks) != 1 {
		t.Errorf("ValidateClusterMounts(nfs://) on TypeK8s access checks = %+v, want 1 CheckAccess call", mk.AccessChecks)
	}
}

type stubCustomCloudMounts struct {
	schemes     []string
	projectID   string
	validated   []string
	dispatched  []string
	validateErr error
}

func (s *stubCustomCloudMounts) CloudMountSchemes() []string { return s.schemes }

func (s *stubCustomCloudMounts) CloudMountResources(_ *StorageManager, pm ParsedMount, idx int, _ orchestrator.JobDefinition, _ *MountBuildState) (MountInfo, string, error) {
	s.dispatched = append(s.dispatched, pm.Src)
	return MountInfo{Name: fmt.Sprintf("vol-%d", idx), Source: pm.Src, MountPath: pm.Dest, Type: "s3"}, "", nil
}

func (s *stubCustomCloudMounts) PVCNeedsGCSFuseSidecar(_ *StorageManager, _, _ string) bool {
	return false
}

func (s *stubCustomCloudMounts) ValidateCloudMounts(_ *StorageManager, projectID string, cloudMounts []string) error {
	s.projectID = projectID
	s.validated = append(s.validated, cloudMounts...)
	return s.validateErr
}

func (s *stubCustomCloudMounts) StorageProfilePreflight(_ *StorageManager, _ []string, _, _ string, _ bool) error {
	return nil
}

func TestStorageManager_CustomCloudMountsValidateAndDispatch(t *testing.T) {
	mockExec := k8stest.NewMockExecutor(nil)
	cloud := &stubCustomCloudMounts{schemes: []string{"s3://"}}
	sm := newMockedTestClient(mockExec).NewStorageManager(cloud)

	if err := sm.ValidateClusterMounts(orchestrator.JobDefinition{
		ProjectID: "proj",
		RawMounts: []string{"s3://my-bucket;/data", "s3://other-bucket;/data2"},
	}); err != nil {
		t.Fatalf("ValidateClusterMounts(s3://) err = %v", err)
	}
	wantValidated := []string{"s3://my-bucket", "s3://other-bucket"}
	if cloud.projectID != "proj" || !slices.Equal(cloud.validated, wantValidated) || len(mockExec.Calls) != 0 {
		t.Errorf("ValidateClusterMounts(s3://) projectID=%q validated=%v calls=%v, want proj, %v, and 0 calls", cloud.projectID, cloud.validated, mockExec.Calls, wantValidated)
	}

	wantErr := errors.New("s3 validation failed")
	cloud.validateErr = wantErr
	if err := sm.ValidateClusterMounts(orchestrator.JobDefinition{
		ProjectID: "proj",
		RawMounts: []string{"s3://my-bucket;/data"},
	}); !errors.Is(err, wantErr) {
		t.Fatalf("ValidateClusterMounts(s3:// err) = %v, want %v", err, wantErr)
	}
	cloud.validateErr = nil

	infos, _, err := sm.ProcessMounts([]string{"s3://my-bucket;/data"}, orchestrator.JobDefinition{})
	if err != nil || len(infos) != 1 || infos[0].Type != "s3" {
		t.Fatalf("ProcessMounts(s3://) = (%+v, %v), want single s3 mount", infos, err)
	}
	if !slices.Equal(cloud.dispatched, []string{"s3://my-bucket"}) {
		t.Errorf("CloudMountResources received %v, want [s3://my-bucket]", cloud.dispatched)
	}
}

func TestCloudMountUnsupportedError_NoScheme(t *testing.T) {
	for _, raw := range []string{"plain-mount", "://empty-scheme"} {
		err := CloudMountUnsupportedError(raw, "is unsupported")
		if strings.Contains(err.Error(), "()") || !strings.Contains(err.Error(), "uses a Cloud URI, which is unsupported") {
			t.Errorf("CloudMountUnsupportedError(%q) = %v, want clean message without empty scheme parens", raw, err)
		}
	}
}

func TestVerifyStorageGateways_NFSGatewayAndBatchRollback(t *testing.T) {
	claim := "gcluster-nfs-10-0-0-1-export-abc123"
	manifest := "apiVersion: v1\nkind: PersistentVolumeClaim\nmetadata:\n  name: " + claim + "\n"
	kc := &k8stest.MockKubeClient{
		Namespace:  "ml",
		DeleteErrs: map[string]error{"jobsets": errors.New("delete forbidden")},
	}
	c := newTestClient(func(c *Client) {
		c.KubeClient = kc
		c.KubeContext = "ctx-1"
		c.Namespace = "ml"
	})
	err := c.verifyStorageGateways(manifest, "train-job", nil)
	wantPVC := "kubectl --context ctx-1 delete pvc " + claim + " -n ml --ignore-not-found"
	wantPV := "kubectl --context ctx-1 delete pv " + SanitizePVCName(claim+"-ml") + " --ignore-not-found"
	wantJob := "kubectl --context ctx-1 delete jobset train-job -n ml"
	if err == nil || !strings.Contains(err.Error(), wantPVC) || !strings.Contains(err.Error(), wantPV) || !strings.Contains(err.Error(), wantJob) {
		t.Fatalf("VerifyStorageGateways() = %v, want %q, %q, and %q", err, wantPVC, wantPV, wantJob)
	}

	// Tier-3 batch/v1 Job rollback path when JobSet is disabled.
	ownedJob := unstructured.Unstructured{Object: map[string]interface{}{
		"kind": "Job",
		"metadata": map[string]interface{}{
			"name":      "t3-job",
			"namespace": "ml",
			"labels":    map[string]interface{}{WorkloadLabel: "t3-job"},
		},
	}}
	ownedSvc := unstructured.Unstructured{Object: map[string]interface{}{
		"kind": "Service",
		"metadata": map[string]interface{}{
			"name":      "t3-job",
			"namespace": "ml",
			"labels":    map[string]interface{}{WorkloadLabel: "t3-job"},
		},
	}}
	kcBatch := &k8stest.MockKubeClient{
		Namespace: "ml",
		Objects: map[string][]unstructured.Unstructured{
			"jobs":     {ownedJob},
			"services": {ownedSvc},
		},
	}
	cBatch := newTestClient(func(c *Client) {
		c.KubeClient = kcBatch
		c.KubeContext = "ctx-1"
		c.Namespace = "ml"
		c.Addons = AddonPlan{Resolved: true, JobSetEnabled: false}
	})
	if err := cBatch.verifyStorageGateways(manifest, "t3-job", nil); err == nil || !strings.Contains(err.Error(), `job "t3-job" was not started`) {
		t.Fatalf("verifyStorageGateways(batch rollback) = %v, want rollback error", err)
	}
	if len(kcBatch.Deleted["jobsets"]) != 0 {
		t.Errorf("Tier-3 batch rollback must not delete JobSets, got %v", kcBatch.Deleted["jobsets"])
	}
	if !slices.Contains(kcBatch.Deleted["jobs"], "t3-job") || !slices.Contains(kcBatch.Deleted["services"], "t3-job") {
		t.Errorf("Tier-3 batch rollback Deleted = %v, want jobs+services=[t3-job]", kcBatch.Deleted)
	}
}

func TestVerifyStorageGateways_BatchRollbackDeleteErrorHints(t *testing.T) {
	claim := "gcluster-nfs-10-0-0-1-export-abc123"
	manifest := "apiVersion: v1\nkind: PersistentVolumeClaim\nmetadata:\n  name: " + claim + "\n---\napiVersion: batch/v1\nkind: Job\nmetadata:\n  name: t3-job\n"
	ownedJob := unstructured.Unstructured{Object: map[string]interface{}{
		"kind": "Job",
		"metadata": map[string]interface{}{
			"name":      "t3-job",
			"namespace": "ml",
			"labels":    map[string]interface{}{WorkloadLabel: "t3-job"},
		},
	}}
	ownedSvc := unstructured.Unstructured{Object: map[string]interface{}{
		"kind": "Service",
		"metadata": map[string]interface{}{
			"name":      "t3-job",
			"namespace": "ml",
			"labels":    map[string]interface{}{WorkloadLabel: "t3-job"},
		},
	}}
	kcBatchErr := &k8stest.MockKubeClient{
		Namespace: "ml",
		Objects: map[string][]unstructured.Unstructured{
			"jobs":     {ownedJob},
			"services": {ownedSvc},
		},
		DeleteErrs: map[string]error{
			"jobs":     errors.New("job delete forbidden"),
			"services": errors.New("svc delete forbidden"),
		},
	}
	cBatchErr := newTestClient(func(c *Client) {
		c.KubeClient = kcBatchErr
		c.KubeContext = "ctx-1"
		c.Namespace = "ml"
		c.Addons = AddonPlan{Resolved: true, JobSetEnabled: false}
	})
	errBatch := cBatchErr.verifyStorageGateways(manifest, "t3-job", nil)
	if errBatch == nil || !strings.Contains(errBatch.Error(), "kubectl --context ctx-1 delete job t3-job -n ml") || !strings.Contains(errBatch.Error(), "kubectl --context ctx-1 delete service t3-job -n ml") {
		t.Errorf("Tier-3 batch rollback delete error = %v, want kubectl delete job and service hints", errBatch)
	}
}

func TestManifestGatewayClaims(t *testing.T) {
	const claim = "gcluster-gcsfuse-new-training-aaaaaa"
	manifest := "apiVersion: v1\nkind: PersistentVolumeClaim\nmetadata:\n  name: " + claim + "\n---\napiVersion: v1\nkind: PersistentVolumeClaim\nmetadata:\n  name: my-own-pvc\n---\napiVersion: jobset.x-k8s.io/v1alpha2\nkind: JobSet\nmetadata:\n  name: job-new\n"
	if got, err := manifestGatewayClaims(manifest, []string{"gcluster-gcsfuse-"}); err != nil || !reflect.DeepEqual(got, []string{claim}) {
		t.Errorf("manifestGatewayClaims() = (%v, %v), want ([%s], nil)", got, err, claim)
	}
	if got, err := manifestGatewayClaims("kind: JobSet\nmetadata:\n  name: x\n", []string{"gcluster-gcsfuse-"}); err != nil || len(got) != 0 {
		t.Errorf("manifestGatewayClaims() without gateways = (%v, %v), want (none, nil)", got, err)
	}
	if _, err := manifestGatewayClaims("kind: [broken", nil); err == nil {
		t.Errorf("manifestGatewayClaims(malformed YAML) = nil, want parse error")
	}
	if !IsGatewayClaimName(NFSGatewayPVCName("10.0.0.1", "export"), nil) {
		t.Errorf("NFS gateway PVC name did not match IsGatewayClaimName")
	}
	if IsGatewayClaimName("my-own-pvc", nil) {
		t.Errorf("non-gateway PVC name unexpectedly matched IsGatewayClaimName")
	}
}

func TestVerifyStorageGateways_Matrix(t *testing.T) {
	const claim = "gcluster-gcsfuse-new-training-aaaaaa"
	extra := []string{"gcluster-gcsfuse-", "gcluster-filestore-"}
	manifest := "apiVersion: v1\nkind: PersistentVolumeClaim\nmetadata:\n  name: " + claim + "\n---\napiVersion: v1\nkind: PersistentVolumeClaim\nmetadata:\n  name: my-own-pvc\n---\napiVersion: jobset.x-k8s.io/v1alpha2\nkind: JobSet\nmetadata:\n  name: job-new\n"
	mkPVC := func(volName string) unstructured.Unstructured {
		return unstructured.Unstructured{Object: map[string]interface{}{
			"kind":     "PersistentVolumeClaim",
			"metadata": map[string]interface{}{"name": claim, "namespace": "default", "uid": "new-uid"},
			"spec":     map[string]interface{}{"volumeName": volName},
		}}
	}
	terminating := mkPVC(claim + "-default")
	terminating.SetDeletionTimestamp(&metav1.Time{Time: time.Now()})

	tests := []struct {
		name         string
		pvc          *unstructured.Unstructured
		pvClaimUID   string
		rollbackErr  error
		wantErr      []string
		wantRollback bool
	}{
		{name: "healthy gateway keeps job", pvc: func() *unstructured.Unstructured { p := mkPVC(claim + "-default"); return &p }()},
		{name: "gateway deleted rolls back", wantErr: []string{`job "job-new" was not started`, "concurrent cleanup"}, wantRollback: true},
		{name: "terminating gateway rolls back", pvc: &terminating, wantErr: []string{"was not started"}, wantRollback: true},
		{name: "gateway PV deleted rolls back", pvc: func() *unstructured.Unstructured { p := mkPVC("gone-pv"); return &p }(), wantErr: []string{"was not started", "kubectl delete pv gone-pv --ignore-not-found"}, wantRollback: true},
		{name: "PV bound to deleted claim rolls back", pvc: func() *unstructured.Unstructured { p := mkPVC(claim + "-default"); return &p }(), pvClaimUID: "old-uid", wantErr: []string{"was not started", "kubectl delete pvc " + claim + " -n default"}, wantRollback: true},
		{name: "PV bound to this claim keeps job", pvc: func() *unstructured.Unstructured { p := mkPVC(claim + "-default"); return &p }(), pvClaimUID: "new-uid"},
		{name: "failed rollback instructs cleanup", rollbackErr: errors.New("forbidden"), wantErr: []string{"kubectl delete jobset job-new -n default", "forbidden"}, wantRollback: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock := &k8stest.MockKubeClient{
				Namespace:  "default",
				DeleteErrs: map[string]error{"jobsets": tc.rollbackErr},
				Objects:    map[string][]unstructured.Unstructured{},
			}
			if tc.pvc != nil {
				mock.Objects["persistentvolumeclaims"] = []unstructured.Unstructured{*tc.pvc}
			}
			pv := unstructured.Unstructured{Object: map[string]interface{}{
				"kind":     "PersistentVolume",
				"metadata": map[string]interface{}{"name": claim + "-default"},
			}}
			if tc.pvClaimUID != "" {
				pv.Object["spec"] = map[string]interface{}{"claimRef": map[string]interface{}{"uid": tc.pvClaimUID}}
			}
			mock.Objects["persistentvolumes"] = []unstructured.Unstructured{pv}
			c := newTestClient(func(c *Client) {
				c.KubeClient = mock
				c.Namespace = "default"
			})
			err := c.verifyStorageGateways(manifest, "job-new", extra)
			if tc.wantErr == nil && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			for _, want := range tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("error %v missing %q", err, want)
				}
			}
			assertOnlyJobSetDeleted(t, mock.Deleted, "job-new", tc.wantRollback && tc.rollbackErr == nil)
		})
	}
}

func assertOnlyJobSetDeleted(t *testing.T, deleted map[string][]string, jobName string, wantDeleted bool) {
	t.Helper()
	if got := slices.Contains(deleted["jobsets"], jobName); got != wantDeleted {
		t.Errorf("rolled back = %v, want %v", got, wantDeleted)
	}
	for resource, names := range deleted {
		if resource != "jobsets" && len(names) > 0 {
			t.Errorf("verifyStorageGateways must not delete non-JobSet resources, got %v", deleted)
		}
	}
}

func TestVerifyStorageGateways_NoGatewaysIsANoOp(t *testing.T) {
	mock := &k8stest.MockKubeClient{Namespace: "default"}
	c := newTestClient(func(c *Client) {
		c.KubeClient = mock
		c.Namespace = "default"
	})
	if err := c.verifyStorageGateways("kind: JobSet\nmetadata:\n  name: x\n", "x", nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(mock.Deleted) != 0 {
		t.Errorf("expected no deletions for manifest without gateways, got Deleted=%v", mock.Deleted)
	}
}
