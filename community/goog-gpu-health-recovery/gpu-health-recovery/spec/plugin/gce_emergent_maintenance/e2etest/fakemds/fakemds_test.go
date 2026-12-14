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

package fakemds_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/spec/plugin/gce_emergent_maintenance/e2etest/fakemds"
)

func TestUnknownRouteDoesNotReflectPath(t *testing.T) {
	t.Parallel()

	srv, err := fakemds.Start(fakemds.Step{Body: `{}`})
	if err != nil {
		t.Fatalf("fakemds.Start: %v", err)
	}
	t.Cleanup(srv.Close)

	const probe = "/%3Cscript%3Ealert(1)%3C/script%3E"
	resp, err := http.Get("http://" + srv.Addr() + probe)
	if err != nil {
		t.Fatalf("http.Get: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("io.ReadAll: %v", err)
	}
	body := string(bodyBytes)

	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusNotFound)
	}
	if body != "fakemds: route not found" {
		t.Errorf("body = %q, want %q", body, "fakemds: route not found")
	}
	if strings.Contains(body, "<script>") || strings.Contains(body, "alert(1)") {
		t.Errorf("body %q unexpectedly reflected request path", body)
	}
	if got := resp.Header.Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Errorf("Content-Type = %q, want %q", got, "text/plain; charset=utf-8")
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want %q", got, "nosniff")
	}
}
