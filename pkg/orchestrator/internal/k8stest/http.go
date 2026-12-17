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

package k8stest

import (
	"io"
	"net/http"
	"strings"
)

// MockHTTPClient implements k8s.HTTPClient for tests. When GetFunc is nil, Get
// returns a 200 OK response containing DefaultBody (or a minimal ConfigMap YAML
// if DefaultBody is empty).
type MockHTTPClient struct {
	GetFunc     func(url string) (*http.Response, error)
	DefaultBody string
}

func (m *MockHTTPClient) Get(url string) (*http.Response, error) {
	if m.GetFunc != nil {
		return m.GetFunc(url)
	}
	body := m.DefaultBody
	if body == "" {
		body = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: mock-manifest\n"
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
	}, nil
}
