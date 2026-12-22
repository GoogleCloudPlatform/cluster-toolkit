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

package fake

import (
	"context"
	"strings"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"
)

type stubTestPlugin struct{}

func (s *stubTestPlugin) Run(_ context.Context, _ []string, _ api.TestPluginRequest) (*api.TestPluginResponse, error) {
	return &api.TestPluginResponse{}, nil
}

func TestTestPluginRegistry(t *testing.T) {
	reg := NewTestPluginRegistry()
	want := &stubTestPlugin{}
	if err := reg.Register("fake", want); err != nil {
		t.Fatalf("Register(%q) = %v, want nil", "fake", err)
	}
	if got, err := reg.Resolve("fake"); err != nil || got != want {
		t.Errorf("Resolve(%q) = (%v, %v), want the registered plugin", "fake", got, err)
	}
	if _, err := reg.Resolve("missing"); err == nil || !strings.Contains(err.Error(), `"missing"`) {
		t.Errorf("Resolve(%q) error = %v, want an error naming the plugin", "missing", err)
	}

	for _, tc := range []struct {
		name string
		reg  *TestPluginRegistry
		key  string
		p    api.TestPlugin
	}{
		{name: "nil_registry", reg: nil, key: "x", p: want},
		{name: "empty_name", reg: reg, key: "", p: want},
		{name: "nil_plugin", reg: reg, key: "x", p: nil},
		{name: "typed_nil_plugin", reg: reg, key: "x", p: (*stubTestPlugin)(nil)},
		{name: "duplicate", reg: reg, key: "fake", p: want},
	} {
		if err := tc.reg.Register(tc.key, tc.p); err == nil {
			t.Errorf("%s: Register(%q, %v) = nil, want an error", tc.name, tc.key, tc.p)
		}
	}

	if _, err := (*TestPluginRegistry)(nil).Resolve("fake"); err == nil {
		t.Error("nil registry Resolve() = nil error, want an error")
	}
	if err := (&TestPluginRegistry{}).Register("fake", want); err != nil {
		t.Errorf("zero registry Register() = %v, want nil", err)
	}
}
