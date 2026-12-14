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

// Package dsxhv implements dsx-hv-plugin, the NV-HV test plugin of
// gpu-health-recovery. It runs NVIDIA health-validation and turns its
// NodeVerdict into the measurements of a test-plugin response envelope for
// the Detection engine.
//
// test_plugin_types.go is generated from the JSON Schemas in spec/schema/;
// run `go generate ./spec/plugin/dsx_hv/pkg/dsxhv` to regenerate it.
//
//go:generate go tool github.com/atombender/go-jsonschema --struct-name-from-title --tags=json --only-models --disable-omitempty --capitalization=ID --capitalization=UUID --capitalization=GPU --package=dsxhv --output=test_plugin_types.go ../../../../schema/test_plugin_request.v1.schema.json ../../../../schema/test_plugin_response.v1.schema.json
package dsxhv
