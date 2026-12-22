// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build linux

// Golden end-to-end scenarios. Each compares the whole stdout document with a
// file in ../testdata/golden.

package e2etest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/spec/plugin/gce_emergent_maintenance/e2etest/fakemds"

	"github.com/google/go-cmp/cmp"
)

// wantGolden compares r's stdout document with the golden file name.
//
// Two fields have no fixed value: plugin_version is stamped at build time and
// error reasons are only partially pinned. The goldens hold the placeholders
// <PLUGIN_VERSION> and <REASON> for them, and the tests check those fields
// with wantResponse and wantReasonContains.
func wantGolden(t *testing.T, r *result, name string) {
	t.Helper()
	data, err := os.ReadFile(repoFile(t, filepath.Join(goldenDir, name)))
	if err != nil {
		t.Fatalf("read golden %s: %v", name, err)
	}
	var want, got map[string]any
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatalf("decode golden %s: %v", name, err)
	}
	if err := json.Unmarshal(r.stdout, &got); err != nil {
		t.Fatalf("decode stdout: %v\n%s", err, r)
	}
	if response, ok := got["response"].(map[string]any); ok {
		if _, ok := response["plugin_version"]; ok {
			response["plugin_version"] = "<PLUGIN_VERSION>"
		}
	}
	if pluginErr, ok := got["error"].(map[string]any); ok {
		if _, ok := pluginErr["reason"]; ok {
			pluginErr["reason"] = "<REASON>"
		}
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("stdout differs from golden %s (-want +got):\n%s", name, diff)
	}
}

// TestE2EEmergentMaintenancePending checks the golden output when the MDS
// reports pending, unscheduled, reschedulable maintenance.
func TestE2EEmergentMaintenancePending(t *testing.T) {
	t.Parallel()
	mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})

	r := runPlugin(t, checkMDS(mds, reqValidMDS))

	wantResponse(t, r)
	wantGolden(t, r, "e2e01_emergent_pending_mds.response.json")
	wantRequests(t, mds, 1)
}

// TestE2EScheduledMaintenancePending checks the golden output when the MDS
// reports pending scheduled maintenance, which is not emergent.
func TestE2EScheduledMaintenancePending(t *testing.T) {
	t.Parallel()
	mds := startMDS(t, fakemds.Step{Body: t2ScheduledPending})

	r := runPlugin(t, checkMDS(mds, reqValidMDS))

	wantResponse(t, r)
	wantGolden(t, r, "e2e02_scheduled_pending_mds.response.json")
	wantRequests(t, mds, 1)
}

// TestE2ENoMaintenance checks that HTTP 503 with the "no notifications" JSON
// means no maintenance on the first attempt.
func TestE2ENoMaintenance(t *testing.T) {
	t.Parallel()
	mds := startMDS(t, fakemds.Step{Status: 503, Body: t8cNoNotifications})

	r := runPlugin(t, checkMDS(mds, reqValidMDS))

	wantResponse(t, r)
	wantGolden(t, r, "e2e03_no_notifications_mds.response.json")
	wantRequests(t, mds, 1)
}

// TestE2ETransientErrorsRecover checks that two transient MDS errors followed
// by pending emergent maintenance recover with the same output as a clean
// pending run, while stderr contains the reasons of both failed attempts.
func TestE2ETransientErrorsRecover(t *testing.T) {
	t.Parallel()
	mds := startMDS(t,
		fakemds.Step{Status: 500},
		fakemds.Step{Status: 502},
		fakemds.Step{Body: t1EmergentPending},
	)

	r := runPlugin(t, checkMDS(mds, reqValidMDS))

	wantResponse(t, r)
	wantGolden(t, r, "e2e01_emergent_pending_mds.response.json")
	wantRequests(t, mds, 3)
	wantStderrContains(t, r, "returned HTTP 500", "returned HTTP 502")
}

// TestE2EFileMode checks hermetic file mode with pending emergent maintenance
// in em_file_path: the measurement matches the MDS pending scenario and no
// HTTP request is made.
func TestE2EFileMode(t *testing.T) {
	t.Parallel()

	r := runFileContent(t, fileWrapper(t1EmergentPending))

	wantResponse(t, r)
	wantGolden(t, r, "e2e05_emergent_pending_file.response.json")
}

// TestE2EPersistentFailure checks that HTTP 404 on every attempt ends in a
// TestPluginError after three attempts.
func TestE2EPersistentFailure(t *testing.T) {
	t.Parallel()
	mds := startMDS(t, fakemds.Step{Status: 404})

	r := runPlugin(t, checkMDS(mds, reqValidMDS))

	wantReasonContains(t, r, "returned HTTP 404")
	wantGolden(t, r, "e2e06_persistent_404.error.json")
	wantRequests(t, mds, 3)
}
