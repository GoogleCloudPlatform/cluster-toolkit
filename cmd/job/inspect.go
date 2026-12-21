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

package job

import (
	"fmt"
	"hpc-toolkit/pkg/orchestrator"

	"github.com/spf13/cobra"
)

// InspectCmd represents the command to inspect GKE and Kubernetes clusters.
var InspectCmd = &cobra.Command{
	Use:          "inspect",
	Short:        "Inspect cluster health and workload status.",
	Args:         cobra.NoArgs,
	RunE:         runInspectCmd,
	SilenceUsage: true,
}

var (
	inspectWorkloadName string
	inspectOutputPath   string
	inspectShow         bool
	inspectFilter       string
)

func init() {
	InspectCmd.Flags().StringVarP(&inspectWorkloadName, "name", "n", "", "Specific workload name to inspect.")
	InspectCmd.Flags().StringVarP(&inspectOutputPath, "output", "o", "", "Custom path/filename to write logs to.")
	InspectCmd.Flags().BoolVarP(&inspectShow, "show", "s", false, "Print output to terminal in addition to file.")
	InspectCmd.Flags().StringVar(&inspectFilter, "filter", "", "Filter inspect output to a specific component (allowed values: pathways-sps).")
}

func runInspectCmd(cmd *cobra.Command, args []string) error {
	if inspectFilter != "" {
		if inspectFilter != "pathways-sps" {
			return fmt.Errorf("invalid value for --filter: %s. Allowed values are: pathways-sps", inspectFilter)
		}
		if inspectWorkloadName == "" {
			return fmt.Errorf("--filter=%s requires --name", inspectFilter)
		}
	}
	opts := orchestrator.InspectOptions{
		ProjectID:       projectID,
		ClusterName:     clusterName,
		ClusterLocation: location,
		GKENamespace:    gkeNamespace,
		WorkloadName:    inspectWorkloadName,
		OutputPath:      inspectOutputPath,
		Show:            inspectShow,
		Filter:          inspectFilter,
	}

	return orc.InspectCluster(opts)
}
