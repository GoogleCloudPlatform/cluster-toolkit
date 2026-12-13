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

package api

// TestPluginResolver turns a testRegistry[].plugin name into the TestPlugin
// that runs it. Detection resolves every test's plugin once, when it is
// built, so a missing plugin is found at startup. Production resolves names to
// binaries under the plugin directory; tests use fake resolvers or registries.
type TestPluginResolver interface {
	// Resolve returns the plugin for name, or an error that names the plugin
	// and says why it is unavailable.
	Resolve(name string) (TestPlugin, error)
}
