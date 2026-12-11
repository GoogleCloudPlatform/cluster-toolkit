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

package gcereportfaulty

import "strings"

// disruptionSchedule is the --disruption-schedule value. gcloud requires the
// flag.
const disruptionSchedule = "IMMEDIATE"

// formatCommand returns the single-line gcloud command that reports the host
// of node as faulty. behaviors must be non-empty; description is the payload
// of buildDescription.
//
// The command has one --fault-reasons flag per behavior. Only the first one
// carries the description. Its value is single-quoted for a POSIX shell and
// starts with "^|^", which makes gcloud split its key=value entries on "|"
// instead of ",". This is safe only because node passed validation, the
// behaviors are enum names, and the description contains neither "|" nor "'".
func formatCommand(node nodeIdentity, behaviors []string, description string) string {
	var b strings.Builder
	b.WriteString("gcloud compute instances report-host-as-faulty ")
	b.WriteString(node.InstanceName)
	b.WriteString(" --zone=")
	b.WriteString(node.Zone)
	b.WriteString(" --disruption-schedule=" + disruptionSchedule)
	b.WriteString(" --fault-reasons='^|^behavior=")
	b.WriteString(behaviors[0])
	b.WriteString("|description=")
	b.WriteString(description)
	b.WriteString("'")
	for _, behavior := range behaviors[1:] {
		b.WriteString(" --fault-reasons=behavior=")
		b.WriteString(behavior)
	}
	return b.String()
}
