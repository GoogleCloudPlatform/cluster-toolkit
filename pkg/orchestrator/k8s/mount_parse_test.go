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
	"fmt"
	"reflect"
	"strings"
	"testing"

	"hpc-toolkit/pkg/orchestrator"
)

func TestParseSingleVolume(t *testing.T) {
	sm := &StorageManager{cloud: &stubCustomCloudMounts{schemes: defaultCloudMountSchemes}}

	tests := []struct {
		name        string
		input       string
		wantSrc     string
		wantDest    string
		wantRO      bool
		wantOpts    string
		wantProfile string
		wantSubPath string
		wantAttrs   map[string]string
		wantErr     bool
		wantErrSub  string
	}{
		{
			name:     "valid hostPath",
			input:    "/host/path;/container/path",
			wantSrc:  "/host/path",
			wantDest: "/container/path",
			wantRO:   true,
			wantErr:  false,
		},
		{
			name:     "valid hostPath rw",
			input:    "/host/path;/container/path;rw",
			wantSrc:  "/host/path",
			wantDest: "/container/path",
			wantRO:   false,
			wantErr:  false,
		},
		{
			name:     "valid pvc",
			input:    "my-pvc;/data",
			wantSrc:  "my-pvc",
			wantDest: "/data",
			wantRO:   true,
			wantErr:  false,
		},
		{
			name:     "valid gcsfuse",
			input:    "gs://my-bucket;/data",
			wantSrc:  "gs://my-bucket",
			wantDest: "/data",
			wantRO:   true,
			wantErr:  false,
		},
		{
			name:     "valid filestore",
			input:    "filestore://my-instance/share;/data",
			wantSrc:  "filestore://my-instance/share",
			wantDest: "/data",
			wantRO:   true,
			wantErr:  false,
		},
		{
			name:     "valid filestore with port",
			input:    "filestore://10.0.0.2:2049/share;/data",
			wantSrc:  "filestore://10.0.0.2:2049/share",
			wantDest: "/data",
			wantRO:   true,
			wantErr:  false,
		},
		{
			name:     "valid filestore with port and mode",
			input:    "filestore://10.0.0.2:2049/share;/data;rw",
			wantSrc:  "filestore://10.0.0.2:2049/share",
			wantDest: "/data",
			wantRO:   false,
			wantErr:  false,
		},
		{
			name:       "invalid scheme",
			input:      "parallelstore://my-instance/share;/data",
			wantErr:    true,
			wantErrSub: "unsupported scheme",
		},
		{
			name:       "invalid scheme with mode",
			input:      "parallelstore://my-instance/share;/data;ro",
			wantErr:    true,
			wantErrSub: "unsupported scheme",
		},
		{
			name:       "invalid pvc scheme",
			input:      "pvc://my-claim;/data",
			wantErr:    true,
			wantErrSub: "invalid volume format: pvc://my-claim;/data. unsupported scheme: pvc. Only gs://, filestore://, and nfs:// schemes are supported. To mount an existing PVC (including for other storage types), specify the volume claim name directly without a URI scheme prefix (e.g. '<pvc-name>;<destination>')",
		},
		{
			name:       "missing destination for gcsfuse",
			input:      "gs://my-bucket",
			wantErr:    true,
			wantErrSub: "Missing destination",
		},
		{
			name:       "missing destination for filestore",
			input:      "filestore://my-instance/share",
			wantErr:    true,
			wantErrSub: "Missing destination",
		},
		{
			name:       "missing destination for gcsfuse with mode",
			input:      "gs://my-bucket;rw",
			wantErr:    true,
			wantErrSub: "Missing destination",
		},
		{
			name:       "missing destination for filestore with mode",
			input:      "filestore://my-instance/share;ro",
			wantErr:    true,
			wantErrSub: "Missing destination",
		},
		{
			name:       "invalid format missing dest",
			input:      "host/path",
			wantErr:    true,
			wantErrSub: "invalid volume format",
		},
		{
			name:     "valid filestore IPv6",
			input:    "filestore://[2001:db8::1]/share;/data",
			wantSrc:  "filestore://[2001:db8::1]/share",
			wantDest: "/data",
			wantRO:   true,
			wantErr:  false,
		},
		{
			name:     "valid filestore IPv6 rw",
			input:    "filestore://[2001:db8::1]/share;/data;rw",
			wantSrc:  "filestore://[2001:db8::1]/share",
			wantDest: "/data",
			wantRO:   false,
			wantErr:  false,
		},
		{
			name:       "missing destination for filestore IPv6",
			input:      "filestore://[2001:db8::1]/share",
			wantErr:    true,
			wantErrSub: "Missing destination",
		},
		{
			name:     "valid gcsfuse with options",
			input:    "gs://my-bucket;/data;options=logging:severity:info",
			wantSrc:  "gs://my-bucket",
			wantDest: "/data",
			wantRO:   true,
			wantOpts: "logging:severity:info",
		},
		{
			name:     "valid gcsfuse with options and rw",
			input:    "gs://my-bucket;/data;rw;options=logging:severity:info",
			wantSrc:  "gs://my-bucket",
			wantDest: "/data",
			wantRO:   false,
			wantOpts: "logging:severity:info",
		},
		{
			name:     "valid gcsfuse with options and rw flipped",
			input:    "gs://my-bucket;/data;options=logging:severity:info;rw",
			wantSrc:  "gs://my-bucket",
			wantDest: "/data",
			wantRO:   false,
			wantOpts: "logging:severity:info",
		},
		{
			name:       "options not supported for non-gcs",
			input:      "my-pvc;/data;options=abc",
			wantErr:    true,
			wantErrSub: "options= can only be used with GCS",
		},
		{
			name:       "every unsupported segment is reported in one error",
			input:      "filestore://my-instance/share;/data;options=abc;profile=training;attributes=x=1",
			wantErr:    true,
			wantErrSub: "options=, profile=, attributes= can only be used with GCS",
		},
		{
			name:     "valid gcsfuse with multiple comma-separated options",
			input:    "gs://my-bucket;/data;options=logging:severity:info,enable-atomic-rename-object:true",
			wantSrc:  "gs://my-bucket",
			wantDest: "/data",
			wantRO:   true,
			wantOpts: "enable-atomic-rename-object:true,logging:severity:info",
		},
		{
			name:     "gcsfuse options are trimmed deduplicated and sorted",
			input:    "gs://my-bucket;/data;options= uid=1000 , implicit-dirs , , uid=1000 , metadata-cache:ttl-secs:-1 ",
			wantSrc:  "gs://my-bucket",
			wantDest: "/data",
			wantRO:   true,
			wantOpts: "implicit-dirs,metadata-cache:ttl-secs:-1,uid=1000",
		},
		{
			name:     "gcsfuse config-file options in same section with distinct keys",
			input:    "gs://my-bucket;/data;options=metadata-cache:ttl-secs:60,metadata-cache:negative-ttl-secs:0",
			wantSrc:  "gs://my-bucket",
			wantDest: "/data",
			wantRO:   true,
			wantOpts: "metadata-cache:negative-ttl-secs:0,metadata-cache:ttl-secs:60",
		},
		{
			name:     "gcsfuse repeatable kernel o= mount options are accepted and sorted",
			input:    "gs://my-bucket;/data;options=o=noexec,o=noatime",
			wantSrc:  "gs://my-bucket",
			wantDest: "/data",
			wantRO:   true,
			wantOpts: "o=noatime,o=noexec",
		},
		{
			name:       "ro inside options= is rejected in favor of --mount mode segment",
			input:      "gs://my-bucket;/data;rw;options=implicit-dirs,ro",
			wantErr:    true,
			wantErrSub: "specify the access mode as a ';ro' --mount segment",
		},
		{
			name:       "rw inside options= is rejected in favor of --mount mode segment",
			input:      "gs://my-bucket;/data;options=rw",
			wantErr:    true,
			wantErrSub: "specify the access mode as a ';rw' --mount segment",
		},
		{
			name:       "o=ro inside options= is rejected in favor of --mount mode segment",
			input:      "gs://my-bucket;/data;rw;options=o=ro",
			wantErr:    true,
			wantErrSub: "specify the access mode as a ';ro' --mount segment",
		},
		{
			name:       "o=rw inside options= is rejected in favor of --mount mode segment",
			input:      "gs://my-bucket;/data;options=o=rw",
			wantErr:    true,
			wantErrSub: "specify the access mode as a ';rw' --mount segment",
		},
		{
			name:        "profile alias training",
			input:       "gs://my-bucket;/data;profile=training",
			wantSrc:     "gs://my-bucket",
			wantDest:    "/data",
			wantRO:      true,
			wantProfile: "gcsfusecsi-training",
		},
		{
			name:        "profile alias checkpointing rw",
			input:       "gs://my-bucket/run1;/checkpoints;rw;profile=checkpointing",
			wantSrc:     "gs://my-bucket",
			wantDest:    "/checkpoints",
			wantRO:      false,
			wantProfile: "gcsfusecsi-checkpointing",
			wantSubPath: "run1",
		},
		{
			name:        "inline gcs subpath is split from bucket",
			input:       "gs://my-bucket/datasets/imagenet;/data",
			wantSrc:     "gs://my-bucket",
			wantDest:    "/data",
			wantRO:      true,
			wantSubPath: "datasets/imagenet",
		},
		{
			name:        "profile canonical storage class name",
			input:       "gs://my-bucket;/data;profile=gcsfusecsi-serving",
			wantSrc:     "gs://my-bucket",
			wantDest:    "/data",
			wantRO:      true,
			wantProfile: "gcsfusecsi-serving",
		},
		{
			name:        "profile is case insensitive",
			input:       "gs://my-bucket;/data;profile=Training",
			wantSrc:     "gs://my-bucket",
			wantDest:    "/data",
			wantRO:      true,
			wantProfile: "gcsfusecsi-training",
		},
		{
			name:        "profile with options and attributes",
			input:       "gs://my-bucket;/models;ro;profile=serving;options=implicit-dirs;attributes=anywhereCacheZones=us-central1-a",
			wantSrc:     "gs://my-bucket",
			wantDest:    "/models",
			wantRO:      true,
			wantOpts:    "implicit-dirs",
			wantProfile: "gcsfusecsi-serving",
			wantAttrs:   map[string]string{"anywhereCacheZones": "us-central1-a"},
		},
		{
			name:        "multiple attributes",
			input:       "gs://my-bucket;/models;profile=serving;attributes=a=1,b=2",
			wantSrc:     "gs://my-bucket",
			wantDest:    "/models",
			wantRO:      true,
			wantProfile: "gcsfusecsi-serving",
			wantAttrs:   map[string]string{"a": "1", "b": "2"},
		},
		{
			name:       "unknown profile is rejected",
			input:      "gs://my-bucket;/data;profile=bogus",
			wantErr:    true,
			wantErrSub: "unsupported storage profile",
		},
		{
			name:       "empty profile is rejected",
			input:      "gs://my-bucket;/data;profile=",
			wantErr:    true,
			wantErrSub: "unsupported storage profile",
		},
		{
			name:       "profile not supported for filestore",
			input:      "filestore://my-instance/share;/data;profile=training",
			wantErr:    true,
			wantErrSub: "profile= can only be used with GCS fuse volumes",
		},
		{
			name:       "profile not supported for pvc",
			input:      "my-pvc;/data;profile=training",
			wantErr:    true,
			wantErrSub: "profile= can only be used with GCS fuse volumes",
		},
		{
			// volumeAttributes is one CSI field that exists on an inline
			// ephemeral volume as well as on a PersistentVolume, so attributes=
			// must not be gated behind profile=.
			name:      "attributes are accepted without a profile",
			input:     "gs://my-bucket;/data;attributes=fileCacheCapacity=100Gi",
			wantSrc:   "gs://my-bucket",
			wantDest:  "/data",
			wantRO:    true,
			wantAttrs: map[string]string{"fileCacheCapacity": "100Gi"},
		},
		{
			// Profile-only keys are warned about at build time, not rejected:
			// a hard allowlist would also block attributes added by a newer
			// driver release.
			name:      "storage-profile-only attributes are not rejected without a profile",
			input:     "gs://my-bucket;/data;attributes=anywhereCacheZones=us-central1-a",
			wantSrc:   "gs://my-bucket",
			wantDest:  "/data",
			wantRO:    true,
			wantAttrs: map[string]string{"anywhereCacheZones": "us-central1-a"},
		},
		{
			// options= already feeds this field on both paths.
			name:       "mountOptions is rejected as an attribute",
			input:      "gs://my-bucket;/data;attributes=mountOptions=implicit-dirs",
			wantErr:    true,
			wantErrSub: "use options=",
		},
		{
			// The bucket already comes from the gs:// source.
			name:       "bucketName is rejected as an attribute",
			input:      "gs://my-bucket;/data;profile=training;attributes=bucketName=other",
			wantErr:    true,
			wantErrSub: "the bucket is taken from the mount source",
		},
		{
			// Whitespace is trimmed on both sides of the '=', so a naturally
			// typed ", " separator does not smuggle a leading space into the
			// value that the CSI driver would then see.
			name:        "whitespace around attribute keys and values is trimmed",
			input:       "gs://my-bucket;/data;profile=training;attributes= a =1, b = 2 ",
			wantSrc:     "gs://my-bucket",
			wantDest:    "/data",
			wantRO:      true,
			wantProfile: "gcsfusecsi-training",
			wantAttrs:   map[string]string{"a": "1", "b": "2"},
		},
		{
			// SplitN(kv, "=", 2): only the first '=' separates, so a value may
			// contain as many more as it likes.
			name:        "an attribute value may contain further '=' characters",
			input:       "gs://my-bucket;/data;profile=training;attributes=url=https://example.com/a=b",
			wantSrc:     "gs://my-bucket",
			wantDest:    "/data",
			wantRO:      true,
			wantProfile: "gcsfusecsi-training",
			wantAttrs:   map[string]string{"url": "https://example.com/a=b"},
		},
		{
			name:       "attributes without value are rejected",
			input:      "gs://my-bucket;/data;profile=training;attributes=novalue",
			wantErr:    true,
			wantErrSub: "invalid volume attribute",
		},
		{
			name:       "attribute with empty value is rejected",
			input:      "gs://my-bucket;/data;profile=training;attributes=fileCacheCapacity=",
			wantErr:    true,
			wantErrSub: "value must not be empty",
		},
		{
			name:       "attribute with whitespace-only value is rejected",
			input:      "gs://my-bucket;/data;profile=training;attributes=fileCacheCapacity=  ,bucketScanTimeout=5m",
			wantErr:    true,
			wantErrSub: "value must not be empty",
		},
		{
			name:       "empty anywhereCacheZones suggests none",
			input:      "gs://my-bucket;/data;profile=serving;attributes=anywhereCacheZones=",
			wantErr:    true,
			wantErrSub: "anywhereCacheZones=none",
		},
		{
			name:       "empty attributes are rejected",
			input:      "gs://my-bucket;/data;profile=training;attributes=",
			wantErr:    true,
			wantErrSub: "no key=value pairs",
		},
		{
			name:       "attribute key with illegal characters is rejected",
			input:      "gs://my-bucket;/data;profile=training;attributes=bad key=1",
			wantErr:    true,
			wantErrSub: "invalid volume attribute key",
		},
		{
			name:       "duplicate attribute key is rejected",
			input:      "gs://my-bucket;/data;profile=training;attributes=a=1,a=2",
			wantErr:    true,
			wantErrSub: "duplicate volume attribute key",
		},
		{
			// The Rapid Cache example in docs/gcluster_job_guide.md. The value
			// is only dangerous once it reaches YAML, where a bare '*' would be
			// an alias node; the template quotes it.
			name:        "anywhereCacheZones wildcard is accepted",
			input:       "gs://my-bucket;/data;profile=training;attributes=anywhereCacheZones=*",
			wantSrc:     "gs://my-bucket",
			wantDest:    "/data",
			wantRO:      true,
			wantProfile: "gcsfusecsi-training",
			wantAttrs:   map[string]string{"anywhereCacheZones": "*"},
		},
		{
			// Previously rejected: attributes= split on every ',', so the
			// second zone was read as a key. A ',' now only separates when a
			// '<key>=' follows it, which "us-central1-b" does not.
			name:        "anywhereCacheZones multi-zone list is accepted",
			input:       "gs://my-bucket;/data;profile=training;attributes=anywhereCacheZones=us-central1-a,us-central1-b",
			wantSrc:     "gs://my-bucket",
			wantDest:    "/data",
			wantRO:      true,
			wantProfile: "gcsfusecsi-training",
			wantAttrs:   map[string]string{"anywhereCacheZones": "us-central1-a,us-central1-b"},
		},
		{
			// The other documented GKE parameter whose value is a comma
			// separated list. ':' is not a legal key character, so none of the
			// internal commas look like the start of a new pair.
			name:        "fuseFileCacheMediumPriority list is accepted",
			input:       "gs://my-bucket;/data;profile=training;attributes=fuseFileCacheMediumPriority=gpu:ram|lssd,tpu:ram,general_purpose:ram|lssd",
			wantSrc:     "gs://my-bucket",
			wantDest:    "/data",
			wantRO:      true,
			wantProfile: "gcsfusecsi-training",
			wantAttrs: map[string]string{
				"fuseFileCacheMediumPriority": "gpu:ram|lssd,tpu:ram,general_purpose:ram|lssd",
			},
		},
		{
			// A list value followed by a genuine second pair: the ',' before
			// 'bucketScanTimeout=' separates, the ones inside the zone list do
			// not.
			name:        "list value and a following pair are both parsed",
			input:       "gs://my-bucket;/data;profile=training;attributes=anywhereCacheZones=us-central1-a,us-central1-b,bucketScanTimeout=5m",
			wantSrc:     "gs://my-bucket",
			wantDest:    "/data",
			wantRO:      true,
			wantProfile: "gcsfusecsi-training",
			wantAttrs: map[string]string{
				"anywhereCacheZones": "us-central1-a,us-central1-b",
				"bucketScanTimeout":  "5m",
			},
		},
		{
			// A trailing ',' terminated a (skipped) empty segment before the
			// change and must keep doing so, rather than becoming part of the
			// preceding value.
			name:        "trailing comma is still a separator",
			input:       "gs://my-bucket;/data;profile=training;attributes=bucketScanTimeout=5m,",
			wantSrc:     "gs://my-bucket",
			wantDest:    "/data",
			wantRO:      true,
			wantProfile: "gcsfusecsi-training",
			wantAttrs:   map[string]string{"bucketScanTimeout": "5m"},
		},
		{
			name:       "repeated attributes= is rejected",
			input:      "gs://my-bucket;/data;profile=training;attributes=a=1;attributes=b=2",
			wantErr:    true,
			wantErrSub: "attributes= may only be specified once per --mount",
		},
		{
			name:       "repeated options= is rejected",
			input:      "gs://my-bucket;/data;options=implicit-dirs;options=only-dir=x",
			wantErr:    true,
			wantErrSub: "options= may only be specified once per --mount",
		},
		{
			name:       "repeated profile= is rejected",
			input:      "gs://my-bucket;/data;profile=training;profile=serving",
			wantErr:    true,
			wantErrSub: "profile= may only be specified once per --mount",
		},
		{
			name:       "conflicting ro and rw mode segments are rejected",
			input:      "gs://my-bucket;/data;ro;rw",
			wantErr:    true,
			wantErrSub: "ro/rw mode may only be specified once per --mount",
		},
		{
			name:       "repeated rw mode segments are rejected",
			input:      "gs://my-bucket;/data;rw;options=implicit-dirs;rw",
			wantErr:    true,
			wantErrSub: "ro/rw mode may only be specified once per --mount",
		},
		{
			name:        "valid pvc with subpath",
			input:       "shared-pvc/datasets/imagenet;/data;ro",
			wantSrc:     "shared-pvc",
			wantDest:    "/data",
			wantRO:      true,
			wantSubPath: "datasets/imagenet",
		},
		{
			name:        "pvc subpath ././ cleans to empty",
			input:       "shared-pvc/./.;/data",
			wantSrc:     "shared-pvc",
			wantDest:    "/data",
			wantRO:      true,
			wantSubPath: "",
		},
		{
			name:       "pvc subpath traversal rejected",
			input:      "shared-pvc/../secret;/data",
			wantErr:    true,
			wantErrSub: "must not contain '..'",
		},
		{
			name:       "pvc nested subpath traversal rejected",
			input:      "shared-pvc/a/../../secret;/data",
			wantErr:    true,
			wantErrSub: "must not contain '..'",
		},
		{
			name:       "pvc bare dot claim name rejected",
			input:      ".;/data",
			wantErr:    true,
			wantErrSub: "absolute path starting with '/'",
		},
		{
			name:       "pvc bare dotdot claim name rejected",
			input:      "..;/data",
			wantErr:    true,
			wantErrSub: "absolute path starting with '/'",
		},
		{
			name:       "pvc dot claim name rejected",
			input:      "./sub;/data",
			wantErr:    true,
			wantErrSub: "PVC claim name is invalid",
		},
		{
			name:       "pvc dotdot claim name rejected",
			input:      "../sub;/data",
			wantErr:    true,
			wantErrSub: "PVC claim name is invalid",
		},
		{
			name:       "pvc backslash subpath rejected",
			input:      `shared-pvc\sub;/data`,
			wantErr:    true,
			wantErrSub: "use forward slashes '/'",
		},
		{
			name:       "relative destination reports absolute-path error instead of missing destination",
			input:      "nfs://10.0.0.1/exports;data",
			wantErr:    true,
			wantErrSub: `Mount destination "data" must be an absolute path starting with '/'`,
		},
		{
			name:     "valid nfs mount",
			input:    "nfs://10.0.0.1/exports/train;/data;rw",
			wantSrc:  "nfs://10.0.0.1/exports/train",
			wantDest: "/data",
			wantRO:   false,
		},
		{
			name:     "valid nfs mount with explicit port 2049 and redundant slashes canonicalized",
			input:    "nfs://10.0.0.1:2049/exports//train/;/data",
			wantSrc:  "nfs://10.0.0.1/exports/train",
			wantDest: "/data",
			wantRO:   true,
		},
		{
			name:     "valid bracketed ipv6 nfs mount with port 2049 canonicalized",
			input:    "nfs://[fd12::1]:2049/share/;/data",
			wantSrc:  "nfs://[fd12::1]/share",
			wantDest: "/data",
			wantRO:   true,
		},
		{
			name:       "nfs missing destination",
			input:      "nfs://10.0.0.1/exports",
			wantErr:    true,
			wantErrSub: "Missing destination.",
		},
		{
			name:       "nfs missing export path hints at NFSv4 root PV/PVC",
			input:      "nfs://10.0.0.1/;/data",
			wantErr:    true,
			wantErrSub: "NFSv4 root exports '/'",
		},
		{
			name:       "nfs dot export path rejected",
			input:      "nfs://10.0.0.1/.;/data",
			wantErr:    true,
			wantErrSub: `export path "." is invalid`,
		},
		{
			name:       "nfs missing server host",
			input:      "nfs:///export;/data",
			wantErr:    true,
			wantErrSub: "server host is missing",
		},
		{
			name:       "nfs empty host with port 2049",
			input:      "nfs://:2049/exports;/data",
			wantErr:    true,
			wantErrSub: "server host is missing",
		},
		{
			name:       "nfs whitespace in host rejected",
			input:      "nfs://10.0.0.1 /exports;/data",
			wantErr:    true,
			wantErrSub: "must not contain whitespace",
		},
		{
			name:       "nfs bracketed ipv4 rejected",
			input:      "nfs://[10.0.0.1]/exports;/data",
			wantErr:    true,
			wantErrSub: "invalid IPv6 server address",
		},
		{
			name:       "nfs export path traversal rejected",
			input:      "nfs://10.0.0.1/export/../secret;/data",
			wantErr:    true,
			wantErrSub: "must not contain '..'",
		},
		{
			name:       "nfs invalid bracketed ipv6",
			input:      "nfs://[bad-ipv6]/export;/data",
			wantErr:    true,
			wantErrSub: "invalid IPv6 server address",
		},
		{
			name:       "nfs invalid bracketed ipv6 with port 2049",
			input:      "nfs://[bad-ipv6]:2049/share;/data",
			wantErr:    true,
			wantErrSub: "invalid IPv6 server address",
		},
		{
			name:       "nfs malformed bracketed ipv6",
			input:      "nfs://[fd12::1/export;/data",
			wantErr:    true,
			wantErrSub: "malformed bracketed IPv6 server address",
		},
		{
			name:       "nfs custom port rejected with mountOptions guidance",
			input:      "nfs://10.0.0.1:20490/exports/train;/data",
			wantErr:    true,
			wantErrSub: `custom port "20490"`,
		},
		{
			name:       "nfs empty port after colon rejected as syntax error",
			input:      "nfs://10.0.0.1:/share;/data",
			wantErr:    true,
			wantErrSub: `invalid port ""`,
		},
		{
			name:       "nfs non-numeric ipv6 port rejected as syntax error",
			input:      "nfs://[fd12::1]:abc/share;/data",
			wantErr:    true,
			wantErrSub: `invalid port "abc"`,
		},
		{
			name:       "nfs out-of-range port rejected as syntax error",
			input:      "nfs://10.0.0.1:70000/share;/data",
			wantErr:    true,
			wantErrSub: `invalid port "70000"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pm, err := sm.ParseSingleVolume(tc.input)

			if (err != nil) != tc.wantErr {
				t.Fatalf("parseSingleVolume() error = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				if tc.wantErrSub != "" && !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Errorf("error message = %q, want sub %q", err.Error(), tc.wantErrSub)
				}
				return
			}

			want := ParsedMount{
				Src:        tc.wantSrc,
				Dest:       tc.wantDest,
				ReadOnly:   tc.wantRO,
				Options:    tc.wantOpts,
				Profile:    tc.wantProfile,
				SubPath:    tc.wantSubPath,
				Attributes: tc.wantAttrs,
			}
			if !reflect.DeepEqual(pm, want) {
				t.Errorf("parseSingleVolume() = %+v, want %+v", pm, want)
			}
		})
	}
}

func TestGCSFuseProfile_SameBucketTwoProfilesPassesValidation(t *testing.T) {
	sm := &StorageManager{}
	if err := sm.ValidateJobMounts([]string{
		"gs://shared;/train;ro;profile=training",
		"gs://shared;/ckpt;rw;profile=checkpointing",
	}); err != nil {
		t.Errorf("same bucket under two profiles must be allowed, got: %v", err)
	}

	if err := sm.ValidateJobMounts([]string{
		"gs://shared/train;/train;ro",
		"gs://shared/eval;/eval;ro",
	}); err != nil {
		t.Errorf("distinct subpaths on the same inline bucket must be allowed, got: %v", err)
	}

	if err := sm.ValidateJobMounts([]string{
		"gs://shared/train;/train;ro;profile=training",
		"gs://shared/eval;/eval;ro;profile=training",
	}); err != nil {
		t.Errorf("distinct subpaths on the same profile bucket must be allowed, got: %v", err)
	}

	if err := sm.ValidateJobMounts([]string{
		"gs://bkt;/a;profile=training;options=implicit-dirs",
		"gs://bkt;/c;profile=training;options=file-cache:max-size-mb:2000",
	}); err != nil {
		t.Errorf("same bucket+profile with distinct options= must be allowed, got: %v", err)
	}

	if err := sm.ValidateJobMounts([]string{
		"gs://bkt;/a;profile=training;options=implicit-dirs",
		"gs://bkt;/c;profile=training;options=implicit-dirs",
	}); err == nil {
		t.Error("expected a duplicate-source error for identical bucket+profile+options")
	}

	if err := sm.ValidateJobMounts([]string{
		"gs://shared;/a;ro;profile=training",
		"gs://shared;/b;ro;profile=training",
	}); err == nil {
		t.Error("expected a duplicate-source error for identical source+profile")
	}

	if err := sm.ValidateJobMounts([]string{"gs://shared;/a", "gs://shared;/b"}); err == nil {
		t.Error("expected a duplicate-source error for repeated profile-less sources")
	}
}

func TestGCSFuseProfile_InvalidSourceFailsPreflight(t *testing.T) {
	sm := &StorageManager{}
	for _, mount := range []string{
		"gs://MyBucket;/data;profile=training",
		"gs://MyBucket;/data",
		"gs://;/data;profile=training",
		"gs://;/data",
		"gs:///;/data;profile=training",
		"gs:///;/data",
	} {
		if err := sm.ValidateJobMounts([]string{mount}); err == nil {
			t.Errorf("ValidateMounts(%q) = nil, want an error before the image build", mount)
		}
	}
}

func TestGCSFuseProfile_InvalidBucket(t *testing.T) {
	sm := &StorageManager{}
	cases := []struct {
		name   string
		mount  string
		errSub string
	}{
		{"empty bucket", "gs://;/data;profile=training", "bucket name is missing"},
		{"uppercase bucket", "gs://MyBucket;/data;profile=training", "invalid GCS bucket name"},
		{"bucket with slash only", "gs:///;/data;profile=training", "bucket name is missing"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := sm.ProcessMounts([]string{tc.mount}, orchestrator.JobDefinition{})
			if err == nil || !strings.Contains(err.Error(), tc.errSub) {
				t.Errorf("error = %v, want substring %q", err, tc.errSub)
			}
		})
	}
}

func TestSplitGCSSource(t *testing.T) {
	cases := []struct {
		src         string
		wantBucket  string
		wantSubPath string
		wantErr     bool
	}{
		{src: "gs://bucket", wantBucket: "bucket"},
		{src: "gs://bucket/", wantBucket: "bucket"},
		{src: "gs://bucket/a", wantBucket: "bucket", wantSubPath: "a"},
		{src: "gs://bucket/a/b/", wantBucket: "bucket", wantSubPath: "a/b"},
		{src: "gs://my-bucket_1.x/a", wantBucket: "my-bucket_1.x", wantSubPath: "a"},
		{src: "gs://", wantErr: true},
		{src: "gs://-bad", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.src, func(t *testing.T) {
			bucket, subPath, err := splitGCSSource(tc.src)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if bucket != tc.wantBucket || subPath != tc.wantSubPath {
				t.Errorf("= (%q, %q), want (%q, %q)", bucket, subPath, tc.wantBucket, tc.wantSubPath)
			}
		})
	}
}

func TestNormalizeProfileName(t *testing.T) {
	for alias, want := range map[string]string{
		"training":            "gcsfusecsi-training",
		"checkpointing":       "gcsfusecsi-checkpointing",
		"serving":             "gcsfusecsi-serving",
		"gcsfusecsi-training": "gcsfusecsi-training",
		" Serving ":           "gcsfusecsi-serving",
	} {
		got, err := normalizeProfileName(alias)
		if err != nil {
			t.Errorf("normalizeProfileName(%q) unexpected error: %v", alias, err)
			continue
		}
		if got != want {
			t.Errorf("normalizeProfileName(%q) = %q, want %q", alias, got, want)
		}
	}

	if _, err := normalizeProfileName("gcsfusecsi-unknown"); err == nil {
		t.Error("expected an error for an unknown profile")
	}
}

func TestInlineAttributes_AcceptedWithoutProfile(t *testing.T) {
	sm := &StorageManager{}

	pm, err := sm.ParseSingleVolume("gs://my-bucket;/data;attributes=fileCacheCapacity=100Gi,gcsfuseLoggingSeverity=debug")
	if err != nil {
		t.Fatalf("attributes= without profile= must be accepted, got error: %v", err)
	}
	if pm.Profile != "" {
		t.Errorf("Profile = %q, want empty", pm.Profile)
	}
	want := map[string]string{"fileCacheCapacity": "100Gi", "gcsfuseLoggingSeverity": "debug"}
	if !reflect.DeepEqual(pm.Attributes, want) {
		t.Errorf("Attributes = %#v, want %#v", pm.Attributes, want)
	}
}

func TestInlineAttributes_ProfileOnlyKeyIsWarnedNotRejected(t *testing.T) {
	sm := &StorageManager{cloud: &stubCustomCloudMounts{schemes: defaultCloudMountSchemes}}

	infos, manifests, err := sm.ProcessMounts(
		[]string{"gs://my-bucket;/data;attributes=anywhereCacheZones=us-central1-a,us-central1-b"},
		orchestrator.JobDefinition{})
	if err != nil {
		t.Fatalf("a storage-profile-only attribute must not be rejected, got: %v", err)
	}
	if len(manifests) != 0 {
		t.Fatalf("expected no additional manifests, got %d", len(manifests))
	}
	if got := infos[0].Attributes["anywhereCacheZones"]; got != "us-central1-a,us-central1-b" {
		t.Errorf("multi-zone value was mangled: %q", got)
	}
}

// Every reserved key must be refused on both the inline and the storage-profile
// path, since each renders volumeAttributes through a different code path.
func TestVolumeAttributes_ReservedKeysRejected(t *testing.T) {
	sm := &StorageManager{}

	for key, hint := range reservedVolumeAttributes {
		for _, mount := range []string{
			fmt.Sprintf("gs://my-bucket;/data;attributes=%s=some-value", key),
			fmt.Sprintf("gs://my-bucket;/data;profile=training;attributes=%s=some-value", key),
		} {
			_, err := sm.ParseSingleVolume(mount)
			if err == nil {
				t.Errorf("%s: expected reserved attribute %q to be rejected", mount, key)
				continue
			}
			if !strings.Contains(err.Error(), hint) {
				t.Errorf("%s: error should carry the %q hint, got: %v", mount, key, err)
			}
		}
	}
}

func TestPVCSourceValidation_DNS1123ColonsAndControlChars(t *testing.T) {
	sm := &StorageManager{}

	// Colons in PVC subPath (e.g., ISO-8601 checkpoint directories) and hostPath are valid.
	if err := sm.ValidateJobMounts([]string{"shared-pvc/checkpoints/2026-04-14T12:00:00Z;/ckpt", "/host/path:with:colon;/host-dst"}); err != nil {
		t.Fatalf("expected PVC subPath and hostPath containing ':' to pass, got: %v", err)
	}
	pm, err := sm.ParseSingleVolume("shared-pvc/checkpoints/2026-04-14T12:00:00Z;/ckpt")
	if err != nil || pm.Src != "shared-pvc" || pm.SubPath != "checkpoints/2026-04-14T12:00:00Z" {
		t.Fatalf("parseSingleVolume(colon subPath) = (%+v, %v)", pm, err)
	}

	// Flag-shaped, non-DNS-1123, unsupported-scheme, and control-char PVC inputs are rejected locally.
	invalidCases := []struct {
		mount   string
		wantSub string
	}{
		{"-A;/data", "DNS-1123 subdomain"},
		{"--all-namespaces;/data", "DNS-1123 subdomain"},
		{"-l=;/data", "DNS-1123 subdomain"},
		{"--context=other-ctx;/data", "DNS-1123 subdomain"},
		{"--kubeconfig=evil.yaml;/data", "DNS-1123 subdomain"},
		{"--insecure-skip-tls-verify;/data", "DNS-1123 subdomain"},
		{"My_Invalid_PVC;/data", "DNS-1123 subdomain"},
		{"shared-pvc/sub\x00dir;/data", "must not contain control characters"},
		{"shared-pvc/sub\ndir;/data", "must not contain control characters"},
		{"s3://bucket/path;/data", "unsupported scheme: s3"},
		{"bad:pvc/sub;/data", "unsupported scheme: bad"},
	}
	for _, tc := range invalidCases {
		if err := sm.ValidateJobMounts([]string{tc.mount}); err == nil || !strings.Contains(err.Error(), tc.wantSub) {
			t.Errorf("ValidateMounts(%q) = %v, want substring %q", tc.mount, err, tc.wantSub)
		}
	}
}

func TestNFSValidation_UnbracketedIPv6CanonicalizationAndHostShare(t *testing.T) {
	sm := &StorageManager{}

	// Canonical IPv6 and case-insensitive hostnames deduplicate as duplicates, while share stays case-sensitive.
	if err := sm.ValidateJobMounts([]string{"nfs://[2001:0db8::1]/export;/d1", "nfs://[2001:db8::1]/export;/d2"}); err == nil || !strings.Contains(err.Error(), "duplicate volume source: nfs://[2001:db8::1]/export") {
		t.Errorf("expected canonical IPv6 duplicate rejection, got: %v", err)
	}
	if err := sm.ValidateJobMounts([]string{"nfs://NFS.Example.Com/Export;/d1", "nfs://nfs.example.com/Export;/d2"}); err == nil || !strings.Contains(err.Error(), "duplicate volume source: nfs://nfs.example.com/Export") {
		t.Errorf("expected case-insensitive hostname duplicate rejection, got: %v", err)
	}
	if err := sm.ValidateJobMounts([]string{"nfs://nfs.example.com/Export;/d1", "nfs://nfs.example.com/export;/d2"}); err != nil {
		t.Errorf("expected case-sensitive shares Export vs export to stay distinct, got: %v", err)
	}
	if pm, err := sm.ParseSingleVolume("nfs://NFS.Example.Com./Export;/d1"); err != nil || pm.Src != "nfs://nfs.example.com./Export" {
		t.Errorf("trailing-dot canonicalization = (%+v, %v), want nfs://nfs.example.com./Export", pm, err)
	}

	invalidCases := []struct {
		mount   string
		wantSub string
	}{
		{"nfs://fd12::1:8080/export;/data", "unbracketed colon"},
		{"nfs://fd12::1:2049/export;/data", "unbracketed colon"},
		{"nfs://fd12::1/export;/data", "unbracketed colon"},
		{"nfs://[bad:ipv6]/export;/data", "invalid IPv6 server address"},
		{"nfs://[2001:db8:::1]/export;/data", "invalid IPv6 server address"},
		{"nfs://[fe80::1%eth0]/export;/data", "invalid IPv6 server address"},
		{"nfs://[::ffff:10.0.0.1]/export;/data", "invalid IPv6 server address"},
		{"nfs://010.0.0.1/export;/data", "invalid server host"},
		{"nfs://10.0.0.256/export;/data", "invalid server host"},
		{"nfs://10.0.0.1./export;/data", "invalid server host"},
		{"nfs://user@host/export;/data", "invalid server host"},
		{"nfs://host?q=1/export;/data", "invalid server host"},
		{"nfs://host#frag/export;/data", "invalid server host"},
		{"nfs://10.0.0.1/bad\\share;/data", "must use forward slashes"},
		{"nfs://10.0.0.1/bad\nshare;/data", "must not contain control characters"},
		{"nfs://10.0.0.1:+2049/export;/data", "invalid port"},
		{"nfs://10.0.0.1:02049/export;/data", "invalid port"},
	}
	for _, tc := range invalidCases {
		if err := sm.ValidateJobMounts([]string{tc.mount}); err == nil || !strings.Contains(err.Error(), tc.wantSub) {
			t.Errorf("ValidateMounts(%q) = %v, want substring %q", tc.mount, err, tc.wantSub)
		}
	}
}

func TestHasImplicitDirsOption(t *testing.T) {
	tests := []struct {
		name    string
		options string
		want    bool
	}{
		{name: "empty", options: "", want: false},
		{name: "unrelated options", options: "uid=1000,only-dir=sub", want: false},
		{name: "bare implicit-dirs", options: "implicit-dirs", want: true},
		{name: "double dash implicit-dirs is not valid CSI syntax", options: "--implicit-dirs", want: false},
		{name: "implicit-dirs equals true", options: "implicit-dirs=true", want: true},
		{name: "implicit-dirs equals false opt-out", options: "implicit-dirs=false", want: true},
		{name: "implicit-dirs colon true", options: "implicit-dirs:true", want: true},
		{name: "implicit-dirs colon false opt-out", options: "implicit-dirs:false", want: true},
		{name: "with other options and whitespace", options: "only-dir=sub, implicit-dirs ,uid=1000", want: true},
		{name: "profile aiml-training colon does not suppress inline warning", options: "profile:aiml-training", want: false},
		{name: "profile aiml-serving colon does not suppress inline warning", options: "profile:aiml-serving", want: false},
		{name: "profile aiml-checkpointing colon does not suppress inline warning", options: "profile:aiml-checkpointing", want: false},
		{name: "profile aiml-training equals does not suppress inline warning", options: "profile=aiml-training", want: false},
		{name: "profile aiml-serving equals does not suppress inline warning", options: "profile=aiml-serving", want: false},
		{name: "profile aiml-checkpointing equals does not suppress inline warning", options: "profile=aiml-checkpointing", want: false},
		{name: "profile aiml-training with explicit opt-out", options: "profile:aiml-training,implicit-dirs=false", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := HasImplicitDirsOption(tt.options); got != tt.want {
				t.Errorf("hasImplicitDirsOption(%q) = %v, want %v", tt.options, got, tt.want)
			}
		})
	}
}

func TestParseSingleVolumeRejectsInvalidGCSFuseOptions(t *testing.T) {
	sm := &StorageManager{}
	tests := []struct {
		mount       string
		wantSuggest string
	}{
		{mount: "gs://bkt;/data;options=implicit_dirs", wantSuggest: `"implicit-dirs"`},
		{mount: "gs://bkt;/data;options=--implicit_dirs", wantSuggest: `"implicit-dirs"`},
		{mount: "gs://bkt;/data;options=uid=1000, implicit_dirs", wantSuggest: `"implicit-dirs"`},
		{mount: "gs://bkt;/data;options=uid=1000,implicit_dirs=true", wantSuggest: `"implicit-dirs=true"`},
		{mount: "gs://bkt;/data;options=implicit_dirs=false", wantSuggest: `"implicit-dirs=false"`},
		{mount: "gs://bkt;/data;options=implicit_dirs:true", wantSuggest: `"implicit-dirs:true"`},
		{mount: "gs://bkt;/data;profile=training;options=implicit_dirs", wantSuggest: `"implicit-dirs"`},
		{mount: "gs://bkt;/data;options=--implicit-dirs", wantSuggest: `"implicit-dirs"`},
		{mount: "gs://bkt;/data;options=--", wantSuggest: "flag name is empty"},
		{mount: "gs://bkt;/data;options=defaults,implicit-dirs", wantSuggest: `remove "defaults"`},
		{mount: "gs://bkt;/data;options=--defaults,implicit-dirs", wantSuggest: `remove "--defaults"`},
		{mount: "gs://bkt;/data;options=-defaults", wantSuggest: `remove "-defaults"`},
		{mount: "gs://bkt;/data;options=_netdev,implicit-dirs", wantSuggest: `remove "_netdev"`},
		{mount: "gs://bkt;/data;options=--_netdev,implicit-dirs", wantSuggest: `remove "--_netdev"`},
		{mount: "gs://bkt;/data;options=-_netdev", wantSuggest: `remove "-_netdev"`},
		{mount: "gs://bkt;/data;options=only_dir=sub", wantSuggest: `"only-dir=sub"`},
		{mount: "gs://bkt;/data;options=--only_dir=sub", wantSuggest: `"only-dir=sub"`},
		{mount: "gs://bkt;/data;options=only_dir:sub", wantSuggest: `"only-dir=sub"`},
		{mount: "gs://bkt;/data;options=only-dir", wantSuggest: "requires a directory value"},
		{mount: "gs://bkt;/data;options=only_dir", wantSuggest: "requires a directory value"},
		{mount: "gs://bkt;/data;options=--only-dir=/", wantSuggest: "must not be empty or root"},
		{mount: "gs://bkt;/data;options=only-dir: train", wantSuggest: "leading or trailing whitespace"},
		{mount: "gs://bkt;/data;options=only-dir= train", wantSuggest: "leading or trailing whitespace"},
		{mount: "gs://bkt;/data;options=only-dir=/ /", wantSuggest: "must not be empty or root"},
		{mount: "gs://bkt;/data;options=only-dir=run1 /", wantSuggest: "leading or trailing whitespace"},
		{mount: "gs://bkt;/data;options=only-dir=/ train", wantSuggest: "leading or trailing whitespace"},
		{mount: "gs://bkt;/data;options=only-dir=", wantSuggest: "must not be empty or root"},
		{mount: "gs://bkt;/data;options=only-dir:", wantSuggest: "must not be empty or root"},
		{mount: "gs://bkt;/data;options=only-dir=/", wantSuggest: "must not be empty or root"},
		{mount: "gs://bkt;/data;options=only-dir=///", wantSuggest: "must not be empty or root"},
		{mount: "gs://bkt;/data;options=only-dir=.", wantSuggest: "must not contain '.' or '..'"},
		{mount: "gs://bkt;/data;options=only-dir=..", wantSuggest: "must not contain '.' or '..'"},
		{mount: "gs://bkt;/data;options=only-dir=a/..", wantSuggest: "must not contain '.' or '..'"},
		{mount: "gs://bkt;/data;options=only-dir=a\\b", wantSuggest: "forward slashes"},
		{mount: "gs://bkt;/data;options=only-dir=a\rb", wantSuggest: "control characters"},
		{mount: "gs://bkt;/data;options=only-dir=a,only-dir=b", wantSuggest: "only be specified once"},
		{mount: "gs://bkt/.;/data", wantSuggest: "must not contain '.' or '..'"},
		{mount: "gs://bkt/..;/data", wantSuggest: "must not contain '.' or '..'"},
		{mount: "gs://bkt/team-a/../team-b;/data", wantSuggest: "must not contain '.' or '..'"},
		{mount: "gs://bkt/a/..;/data;profile=training", wantSuggest: "must not contain '.' or '..'"},
		{mount: "gs://bkt/a\\b;/data", wantSuggest: "forward slashes"},
		{mount: "gs://bkt/a\rb;/data", wantSuggest: "control characters"},
		{mount: "gs://dataset/imagenet;/data;options=--only-dir=imagenet", wantSuggest: "specifies both a GCS subpath"},
		{mount: "gs://dataset/imagenet;/data;options=only_dir=imagenet", wantSuggest: "specifies both a GCS subpath"},
		{mount: "gs://logs/a,b;/logs", wantSuggest: "profile=<training|checkpointing|serving>"},
		{mount: "gs://logs/a,b;/logs;options=only-dir=a", wantSuggest: "profile=<training|checkpointing|serving>"},
		{mount: "gs://logs/ ;/logs", wantSuggest: "leading or trailing whitespace"},
		{mount: "gs://logs/run1 /;/logs", wantSuggest: "leading or trailing whitespace"},
	}

	for _, tt := range tests {
		t.Run(tt.mount, func(t *testing.T) {
			_, err := sm.ParseSingleVolume(tt.mount)
			if err == nil {
				t.Fatalf("parseSingleVolume(%q) expected error, got nil", tt.mount)
			}
			if !strings.Contains(err.Error(), tt.wantSuggest) {
				t.Errorf("parseSingleVolume(%q) error = %v, want substring %s", tt.mount, err, tt.wantSuggest)
			}
		})
	}

	pm, err := sm.ParseSingleVolume("gs://bkt;/data;options=only-dir=sub, implicit-dirs ,uid=1000")
	if err != nil {
		t.Fatalf("parseSingleVolume() unexpected error: %v", err)
	}
	if pm.Options != "implicit-dirs,only-dir=sub,uid=1000" {
		t.Errorf("pm.Options = %q, want whitespace-trimmed sorted canonical options", pm.Options)
	}
}

func TestCanonicalizeOnlyDirMountOptions(t *testing.T) {
	sm := &StorageManager{}
	canonCases := []struct {
		mount    string
		wantOpts string
	}{
		{mount: "gs://shared;/ckpt;options=only-dir:ckpt/2026-04-14T12:00:00Z", wantOpts: "only-dir=ckpt/2026-04-14T12:00:00Z"},
		{mount: "gs://shared;/step;options=only-dir:0001", wantOpts: "only-dir=0001"},
		{mount: "gs://shared;/train;options=only-dir=/train/", wantOpts: "only-dir=train"},
		{mount: "gs://shared;/train;options=only-dir=/train//sub/", wantOpts: "only-dir=train/sub"},
		{mount: "gs://shared;/train;profile=training;options=only-dir=/train/", wantOpts: "only-dir=train"},
	}
	for _, tc := range canonCases {
		pm, err := sm.ParseSingleVolume(tc.mount)
		if err != nil {
			t.Fatalf("parseSingleVolume(%q) unexpected error: %v", tc.mount, err)
		}
		if pm.Options != tc.wantOpts {
			t.Errorf("parseSingleVolume(%q).Options = %q, want %q", tc.mount, pm.Options, tc.wantOpts)
		}
	}
}

func TestStorageManager_CustomCloudMountsSchemeParsing(t *testing.T) {
	sm := &StorageManager{cloud: &stubCustomCloudMounts{schemes: []string{" s3:// ", "s3://", "", "nfs://"}}}
	pm, err := sm.ParseSingleVolume("s3://my-bucket;/data")
	if err != nil || pm.Src != "s3://my-bucket" || pm.Dest != "/data" {
		t.Fatalf("ParseSingleVolume(s3://) = (%+v, %v), want src=s3://my-bucket dest=/data", pm, err)
	}
	if sm.isCloudMountSource("nfs://10.0.0.1/export") {
		t.Errorf("isCloudMountSource(nfs://) = true, want false even if backend lists nfs://")
	}

	errCases := []struct {
		name    string
		cloud   CloudMounts
		input   string
		wantSub string
	}{
		{"nil cloud backend advertises nfs:// only", nil, "pvc://claim;/data", "Only nfs:// scheme is supported."},
		{"nil cloud backend does not hint gs:// is supported", nil, "gs://my-bucket", "Expected format: <src>;<dest>"},
		{"nil cloud backend missing nfs:// destination", nil, "nfs://10.0.0.1/export", "Missing destination."},
		{"missing destination for custom scheme", &stubCustomCloudMounts{schemes: []string{"s3://"}}, "s3://my-bucket", "Missing destination."},
		{"deduplicated 2-scheme list", &stubCustomCloudMounts{schemes: []string{" s3:// ", "s3://", "", "nfs://"}}, "pvc://claim;/data", "Only s3:// and nfs:// schemes are supported."},
		{"0-scheme backend uses singular grammar", &stubCustomCloudMounts{schemes: []string{}}, "pvc://claim;/data", "Only nfs:// scheme is supported."},
		{"3-scheme backend uses Oxford comma", &stubCustomCloudMounts{schemes: []string{"s3://", "az://"}}, "pvc://claim;/data", "Only s3://, az://, and nfs:// schemes are supported."},
		{"GCS-only profile rejected on custom scheme", &stubCustomCloudMounts{schemes: []string{"s3://"}}, "s3://my-bucket;/data;profile=training", "profile="},
		{"GCS-only options rejected on custom scheme", &stubCustomCloudMounts{schemes: []string{"s3://"}}, "s3://my-bucket;/data;options=implicit-dirs", "options="},
		{"GCS-only attributes rejected on custom scheme", &stubCustomCloudMounts{schemes: []string{"s3://"}}, "s3://my-bucket;/data;attributes=k=v", "attributes="},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			sm := &StorageManager{cloud: tc.cloud}
			if _, err := sm.ParseSingleVolume(tc.input); err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("ParseSingleVolume(%q) err = %v, want substring %q", tc.input, err, tc.wantSub)
			}
		})
	}
}
