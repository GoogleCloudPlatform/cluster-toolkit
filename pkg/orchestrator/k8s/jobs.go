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

package k8s

import "fmt"

// MaxLogRequests caps the number of pods from which gcluster fetches logs in the terminal before
// redirecting to Cloud Logging, and serves as the floor for kubectl's --max-log-requests flag.
const MaxLogRequests = 10

// WorkloadPodSelector returns the label selector matching the pods of a JobSet, or of a standalone batch/v1
// Job when isBatchJob is set.
func WorkloadPodSelector(name string, isBatchJob bool) string {
	if isBatchJob {
		return fmt.Sprintf("%s=%s,batch.kubernetes.io/job-name=%s", WorkloadLabel, name, name)
	}
	return fmt.Sprintf("jobset.sigs.k8s.io/jobset-name=%s", name)
}
