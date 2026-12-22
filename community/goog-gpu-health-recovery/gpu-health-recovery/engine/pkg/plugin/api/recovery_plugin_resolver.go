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

// RecoveryPluginRef is what one recoveryActionRegistry entry says about its
// plugin: the binary's name under <plugin_dir> and the arguments it is run
// with. The unit of resolution is the action, not the plugin name: two
// actions that share a binary with different Args are two refs and resolve
// to two plugins.
type RecoveryPluginRef struct {
	// Name is recoveryActionRegistry[].plugin: a bare file name, never a path.
	Name string
	// Args is recoveryActionRegistry[].args: argv after the binary, verbatim;
	// nil or empty means the binary is run with no arguments.
	Args []string
}

// RecoveryPluginResolver turns a RecoveryPluginRef into the RecoveryPlugin
// that implements it. The Recovery engine calls Resolve once per
// recoveryActionRegistry entry when it is constructed and fails if any
// cannot be resolved, so a missing plugin is found at startup rather than
// mid-journey. Production resolves names to binaries under <plugin_dir>;
// tests provide in-memory fake plugins.
type RecoveryPluginResolver interface {
	// Resolve returns the plugin for ref, or an error that names the plugin
	// and says why it is unavailable. A nil plugin with a nil error is a
	// resolver bug and is treated as unavailable by the caller.
	Resolve(ref RecoveryPluginRef) (RecoveryPlugin, error)
}
