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
	"errors"
	"fmt"
	"reflect"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"
)

// TestPluginRegistry maps plugin names to in-process test plugins. Register
// every plugin before handing the registry to an engine; it is not safe for
// concurrent Register calls.
type TestPluginRegistry struct {
	plugins map[string]api.TestPlugin
}

var _ api.TestPluginResolver = (*TestPluginRegistry)(nil)

// NewTestPluginRegistry returns an empty TestPluginRegistry.
func NewTestPluginRegistry() *TestPluginRegistry {
	return &TestPluginRegistry{plugins: make(map[string]api.TestPlugin)}
}

// Register adds p under name. It returns an error if r is nil, name is empty,
// p is nil, or name is already registered.
func (r *TestPluginRegistry) Register(name string, p api.TestPlugin) error {
	if r == nil {
		return errors.New("test plugin registry is nil")
	}
	if name == "" {
		return errors.New("test plugin name must not be empty")
	}
	if isNilPlugin(p) {
		return fmt.Errorf("test plugin %q must not be nil", name)
	}
	if r.plugins == nil {
		r.plugins = make(map[string]api.TestPlugin)
	}
	if _, exists := r.plugins[name]; exists {
		return fmt.Errorf("test plugin %q is already registered", name)
	}
	r.plugins[name] = p
	return nil
}

// Resolve returns the plugin registered under name.
func (r *TestPluginRegistry) Resolve(name string) (api.TestPlugin, error) {
	if r != nil {
		if p, ok := r.plugins[name]; ok {
			return p, nil
		}
	}
	return nil, fmt.Errorf("test plugin %q is not registered", name)
}

// isNilPlugin reports whether plugin is nil or a typed nil, such as a nil *T
// stored in an interface.
func isNilPlugin(plugin any) bool {
	if plugin == nil {
		return true
	}
	v := reflect.ValueOf(plugin)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}
