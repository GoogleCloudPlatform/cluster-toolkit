// Copyright 2026 "Google LLC"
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

package hardware

// MachineMappings maps machine families to accelerator labels, accelerator shorthands
// to full machine types, and known CPU machine families.
type MachineMappings struct {
	MachineFamilyToLabelMap map[string]string `json:"machine_family_to_label_map"`
	AcceleratorShorthandMap map[string]string `json:"accelerator_shorthand_map"`
	CpuMachineFamilies      []string          `json:"cpu_machine_families"`
}

type tpu3DConstraints struct {
	maxCubes int
}
