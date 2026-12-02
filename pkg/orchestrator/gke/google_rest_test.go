// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package gke

import "testing"

func TestNormalizeAPIEndpoint(t *testing.T) {
	t.Parallel()
	for _, tc := range [][3]string{
		{"https://compute.googleapis.com/compute/v1/", "/compute/v1", "https://compute.googleapis.com"},
		{"https://compute.mtls.googleapis.com/compute/v1/", "/compute/v1", "https://compute.mtls.googleapis.com"},
		{"https://compute-override.example.com/", "/compute/v1", "https://compute-override.example.com"},
		{"https://proxy.example/p/compute/v1/", "/compute/v1", "https://proxy.example/p"},
		{"http://127.0.0.1:43210", "/compute/v1", "http://127.0.0.1:43210"},
	} {
		if got := normalizeAPIEndpoint(tc[0], tc[1]); got != tc[2] {
			t.Errorf("normalizeAPIEndpoint(%q, %q) = %q, want %q", tc[0], tc[1], got, tc[2])
		}
	}
}

func TestHasIncompatibleEndpointOverridePath(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		raw        string
		pathPrefix string
		want       bool
	}{
		{"", "/compute/v1", false},
		{"https://compute.example/", "/compute/v1", false},
		{"https://compute.example/compute/v1/", "/compute/v1", false},
		{"https://proxy.example/p/compute/v1/", "/compute/v1", false},
		{"https://compute.example/compute/beta/", "/compute/v1", true},
		{"https://compute.example/compute/v1/?a=1", "/compute/v1", true},
		{"https://compute.example/compute/v1/#frag", "/compute/v1", true},
		{"://bad", "/compute/v1", true},
		{"https://container.example/v1beta1/", "/v1", true},
		{"https://container.example/v1/", "/v1", false},
	} {
		if got := hasIncompatibleEndpointOverridePath(tc.raw, tc.pathPrefix); got != tc.want {
			t.Errorf("hasIncompatibleEndpointOverridePath(%q, %q) = %v, want %v", tc.raw, tc.pathPrefix, got, tc.want)
		}
	}
}

func TestIsGCloudNotFoundAndMetadataAuthError(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		stderr       string
		wantUnauth   bool
		wantNotFound bool
	}{
		{"http 404 colon", "HTTPError 404: resource missing", false, true},
		{"http 404 parens", "error (404) reading policy", false, true},
		{"http 404 equals", "ResponseError: status=404", false, true},
		{"not found text", "The resource 'projects/p/regions/r/resourcePolicies/x' was not found", false, true},
		{"NOT_FOUND code", "reason: NOT_FOUND", false, true},
		{"project number containing 404", "project 1240456 permission error", false, false},
		{"metadata 404 is unauth not not-found", "http://metadata.google.internal/computeMetadata/v1/token Status: 404", true, false},
		{"metadata 401 is unauth", "http://169.254.169.254/computeMetadata/v1/token Status: 401", true, false},
		{"metadata unauthorized text", "http://metadata.google.internal/computeMetadata/v1/token unauthorized", true, false},
		{"metadata no service account", "http://metadata.google.internal/computeMetadata/v1/token no service account", true, false},
		{"metadata 503 is neither", "http://metadata.google.internal/computeMetadata/v1/token Status: 503", false, false},
		{"unauth with not found phrase", "You do not currently have an active account selected. Token file not found.", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isGCloudUnauthenticated(tc.stderr); got != tc.wantUnauth {
				t.Errorf("isGCloudUnauthenticated(%q) = %v, want %v", tc.stderr, got, tc.wantUnauth)
			}
			if got := isGCloudNotFound(tc.stderr); got != tc.wantNotFound {
				t.Errorf("isGCloudNotFound(%q) = %v, want %v", tc.stderr, got, tc.wantNotFound)
			}
		})
	}
}
