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

package gke

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"

	corev1 "k8s.io/api/core/v1"
)

func TestResolveReservationTolerations(t *testing.T) {
	tests := []struct {
		name            string
		machineType     string
		reservationName string
		nodePools       []gkeJobNodePool
		wantTolerations []corev1.Toleration
	}{
		{
			name:            "Reservation only, no matching node pools (NAP case)",
			machineType:     "a3-highgpu-8g",
			reservationName: "projects/my-project/reservations/my-res-1",
			nodePools:       nil,
			wantTolerations: []corev1.Toleration{
				{
					Key:      "cloud.google.com/reservation-name",
					Operator: corev1.TolerationOpEqual,
					Value:    "my-res-1",
					Effect:   corev1.TaintEffectNoSchedule,
				},
			},
		},
		{
			name:            "Reservation with matching node pool with additional taints",
			machineType:     "a3-highgpu-8g",
			reservationName: "my-res-2",
			nodePools: []gkeJobNodePool{
				{
					Config: gkeNodePoolConfig{
						MachineType: "a3-highgpu-8g",
						Labels: map[string]string{
							"cloud.google.com/reservation-name": "my-res-2",
						},
						Taints: []gkeTaint{
							{
								Key:    "my-custom-taint",
								Value:  "custom-value",
								Effect: "NoSchedule",
							},
						},
					},
				},
			},
			wantTolerations: []corev1.Toleration{
				{
					Key:      "cloud.google.com/reservation-name",
					Operator: corev1.TolerationOpEqual,
					Value:    "my-res-2",
					Effect:   corev1.TaintEffectNoSchedule,
				},
				{
					Key:      "my-custom-taint",
					Operator: corev1.TolerationOpEqual,
					Value:    "custom-value",
					Effect:   corev1.TaintEffectNoSchedule,
				},
			},
		},
		{
			name:            "Reservation with matching node pool that duplicates reservation taint",
			machineType:     "a3-highgpu-8g",
			reservationName: "my-res-3",
			nodePools: []gkeJobNodePool{
				{
					Config: gkeNodePoolConfig{
						MachineType: "a3-highgpu-8g",
						Labels: map[string]string{
							"cloud.google.com/reservation-name": "my-res-3",
						},
						Taints: []gkeTaint{
							{
								Key:    "cloud.google.com/reservation-name",
								Value:  "my-res-3",
								Effect: "NoSchedule",
							},
							{
								Key:    "another-taint",
								Value:  "value",
								Effect: "NoSchedule",
							},
						},
					},
				},
			},
			wantTolerations: []corev1.Toleration{
				{
					Key:      "cloud.google.com/reservation-name",
					Operator: corev1.TolerationOpEqual,
					Value:    "my-res-3",
					Effect:   corev1.TaintEffectNoSchedule,
				},
				{
					Key:      "another-taint",
					Operator: corev1.TolerationOpEqual,
					Value:    "value",
					Effect:   corev1.TaintEffectNoSchedule,
				},
			},
		},
		{
			name:            "Reservation with matching node pool using full URI",
			machineType:     "a3-highgpu-8g",
			reservationName: "projects/my-project/reservations/my-res-4",
			nodePools: []gkeJobNodePool{
				{
					Config: gkeNodePoolConfig{
						MachineType: "a3-highgpu-8g",
						Labels: map[string]string{
							"cloud.google.com/reservation-name": "my-res-4",
						},
						Taints: []gkeTaint{
							{
								Key:    "cloud.google.com/reservation-name",
								Value:  "my-res-4",
								Effect: "NoSchedule",
							},
						},
					},
				},
			},
			wantTolerations: []corev1.Toleration{
				{
					Key:      "cloud.google.com/reservation-name",
					Operator: corev1.TolerationOpEqual,
					Value:    "my-res-4",
					Effect:   corev1.TaintEffectNoSchedule,
				},
			},
		},
		{
			name:            "Reservation with matching node pool, case-insensitive reservation name",
			machineType:     "a3-highgpu-8g",
			reservationName: "My-ReS-5",
			nodePools: []gkeJobNodePool{
				{
					Config: gkeNodePoolConfig{
						MachineType: "a3-highgpu-8g",
						Labels: map[string]string{
							"cloud.google.com/reservation-name": "my-res-5",
						},
						Taints: []gkeTaint{
							{
								Key:    "cloud.google.com/reservation-name",
								Value:  "my-res-5",
								Effect: "NoSchedule",
							},
						},
					},
				},
			},
			wantTolerations: []corev1.Toleration{
				{
					Key:      "cloud.google.com/reservation-name",
					Operator: corev1.TolerationOpEqual,
					Value:    "my-res-5",
					Effect:   corev1.TaintEffectNoSchedule,
				},
			},
		},
		{
			name:            "Reservation with matching node pool, converts GKE NO_SCHEDULE taint to Kubernetes NoSchedule",
			machineType:     "a3-highgpu-8g",
			reservationName: "my-res-6",
			nodePools: []gkeJobNodePool{
				{
					Config: gkeNodePoolConfig{
						MachineType: "a3-highgpu-8g",
						Labels: map[string]string{
							"cloud.google.com/reservation-name": "my-res-6",
						},
						Taints: []gkeTaint{
							{
								Key:    "cloud.google.com/reservation-name",
								Value:  "my-res-6",
								Effect: "NO_SCHEDULE",
							},
							{
								Key:    "custom-taint-prefer",
								Value:  "prefer-val",
								Effect: "PREFER_NO_SCHEDULE",
							},
							{
								Key:    "custom-taint-execute",
								Value:  "execute-val",
								Effect: "NO_EXECUTE",
							},
						},
					},
				},
			},
			wantTolerations: []corev1.Toleration{
				{
					Key:      "cloud.google.com/reservation-name",
					Operator: corev1.TolerationOpEqual,
					Value:    "my-res-6",
					Effect:   corev1.TaintEffectNoSchedule,
				},
				{
					Key:      "custom-taint-prefer",
					Operator: corev1.TolerationOpEqual,
					Value:    "prefer-val",
					Effect:   corev1.TaintEffectPreferNoSchedule,
				},
				{
					Key:      "custom-taint-execute",
					Operator: corev1.TolerationOpEqual,
					Value:    "execute-val",
					Effect:   corev1.TaintEffectNoExecute,
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newTestOrchestrator(func(o *GKEOrchestrator) {
				o.clusterDesc = gkeCluster{
					NodePools: tt.nodePools,
				}
			})
			got := g.resolveReservationTolerations(tt.machineType, tt.reservationName)
			if len(got) != len(tt.wantTolerations) {
				t.Fatalf("expected %d tolerations, got %d", len(tt.wantTolerations), len(got))
			}
			for i, wt := range tt.wantTolerations {
				gt := got[i]
				if gt.Key != wt.Key || gt.Operator != wt.Operator || gt.Value != wt.Value || gt.Effect != wt.Effect {
					t.Errorf("toleration %d mismatch: got %+v, want %+v", i, gt, wt)
				}
			}
		})
	}
}

func TestResolveTolerations(t *testing.T) {
	tests := []struct {
		name             string
		acceleratorType  string
		consumptionModel string
		reservationName  string
		nodePools        []gkeJobNodePool
		wantContains     []string
	}{
		{
			name:             "TPU with Spot consumption model",
			acceleratorType:  "v5p-8",
			consumptionModel: "spot",
			wantContains: []string{
				"key: google.com/tpu",
				"key: cloud.google.com/gke-provisioning",
				"value: spot",
			},
		},
		{
			name:             "TPU with Reservation consumption model",
			acceleratorType:  "v5p-8",
			consumptionModel: "reservation",
			reservationName:  "my-res",
			wantContains: []string{
				"key: google.com/tpu",
				"key: cloud.google.com/reservation-name",
				"value: my-res",
			},
		},
		{
			name:             "Non-TPU with Spot consumption model",
			acceleratorType:  "nvidia-l4",
			consumptionModel: "spot",
			wantContains: []string{
				"key: cloud.google.com/gke-provisioning",
				"value: spot",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newTestOrchestrator(func(o *GKEOrchestrator) {
				o.clusterDesc = gkeCluster{
					NodePools: tt.nodePools,
				}
			})
			got, err := g.resolveTolerationsForWorkload(tt.acceleratorType, tt.consumptionModel, tt.reservationName, 16)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			for _, sub := range tt.wantContains {
				if !strings.Contains(got, sub) {
					t.Errorf("expected output to contain %q, got %q", sub, got)
				}
			}
		})
	}
}

func TestResolveTolerationsDoesNotMutateSharedArray(t *testing.T) {
	// Verify that multiple calls to resolveTolerationsForWorkload do not mutate the underlying array returned by GetTolerations.
	g := newTestOrchestrator()

	// Call resolveTolerationsForWorkload for a TPU with Spot (which appends "spot")
	got1, err := g.resolveTolerationsForWorkload("v5p-8", "spot", "", 16)
	if err != nil {
		t.Fatalf("unexpected error on first call: %v", err)
	}

	// Call resolveTolerationsForWorkload for a TPU with standard consumption model (no Spot/Reservation)
	got2, err := g.resolveTolerationsForWorkload("v5p-8", "", "", 16)
	if err != nil {
		t.Fatalf("unexpected error on second call: %v", err)
	}

	// The second result should ONLY have TPU toleration, NOT spot
	if strings.Contains(got2, "spot") {
		t.Errorf("second call unexpectedly contains 'spot'. got1: %q, got2: %q", got1, got2)
	}
}

func TestParseReservationURI(t *testing.T) {
	tests := []struct {
		input string
		want  parsedReservation
	}{
		{
			input: "my-res",
			want: parsedReservation{
				Name: "my-res",
			},
		},
		{
			input: "projects/my-project/reservations/my-res",
			want: parsedReservation{
				Project: "my-project",
				Name:    "my-res",
			},
		},
		{
			input: "projects/my-project/reservations/my-res/reservationBlocks/block-1/reservationSubBlocks/subblock-2",
			want: parsedReservation{
				Project:  "my-project",
				Name:     "my-res",
				Block:    "block-1",
				Subblock: "subblock-2",
			},
		},
		{
			input: "my-res/reservationBlocks/block-1/reservationSubBlocks/subblock-2",
			want: parsedReservation{
				Name:     "my-res",
				Block:    "block-1",
				Subblock: "subblock-2",
			},
		},
		{
			input: "nvidia-gb300-1elqwl23xva0f/reservationBlocks/nvidia-gb300-1elqwl23xva0f-block-0001/reservationSubBlocks/nvidia-gb300-1elqwl23xva0f-block-0001-subblock-0002",
			want: parsedReservation{
				Name:     "nvidia-gb300-1elqwl23xva0f",
				Block:    "nvidia-gb300-1elqwl23xva0f-block-0001",
				Subblock: "nvidia-gb300-1elqwl23xva0f-block-0001-subblock-0002",
			},
		},
		{
			input: "projects/my-project/reservations/my-res/reservationBlocks/block-1/reservationSubBlocks/subblock-2/",
			want: parsedReservation{
				Project:  "my-project",
				Name:     "my-res",
				Block:    "block-1",
				Subblock: "subblock-2",
			},
		},
		{
			input: "projects/my-project/reservations/my-res/reservationBlocks/block-1",
			want: parsedReservation{
				Project: "my-project",
				Name:    "my-res",
				Block:   "block-1",
			},
		},
		{
			input: "projects/123456789/reservations/my-res",
			want: parsedReservation{
				Project: "123456789",
				Name:    "my-res",
			},
		},
		{
			input: "https://www.googleapis.com/compute/v1/projects/my-project/zones/us-central1-a/reservations/my-res",
			want: parsedReservation{
				Project: "my-project",
				Zone:    "us-central1-a",
				Name:    "my-res",
			},
		},
		{
			input: "https://www.googleapis.com/compute/v1/projects/my-project/zones/us-central1-a/reservations/my-res/reservationBlocks/block-1/reservationSubBlocks/subblock-2",
			want: parsedReservation{
				Project:  "my-project",
				Zone:     "us-central1-a",
				Name:     "my-res",
				Block:    "block-1",
				Subblock: "subblock-2",
			},
		},
		{
			input: "folders/my-folder/my-res",
			want: parsedReservation{
				Name: "my-res",
			},
		},
		{
			input: "projects/My-Project/reservations/My-Res/reservationBlocks/Block-1/reservationSubBlocks/Subblock-2",
			want: parsedReservation{
				Project:  "my-project",
				Name:     "my-res",
				Block:    "block-1",
				Subblock: "subblock-2",
			},
		},
		{
			input: "projects/my-project/zones/us-central1-a/reservations/",
			want: parsedReservation{
				Project: "my-project",
				Zone:    "us-central1-a",
				Name:    "",
			},
		},
		{
			input: "projects/my-project/zones/us-central1-a/reservations",
			want: parsedReservation{
				Project: "my-project",
				Zone:    "us-central1-a",
				Name:    "",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := parseReservationURI(tt.input)
			if got != tt.want {
				t.Errorf("parseReservationURI(%q) = %+v, want %+v", tt.input, got, tt.want)
			}
		})
	}
}

func TestResolveTPUWorkloadPolicy(t *testing.T) {
	tests := []struct {
		name          string
		job           *orchestrator.JobDefinition
		nodePools     []gkeJobNodePool
		mockResponses map[string][]shell.CommandResult
		wantPolicy    string
		wantErr       bool
	}{
		{
			name: "Discovered from existing matching node pool",
			job: &orchestrator.JobDefinition{
				MachineType:   "tpu7x-standard-4t",
				Topology:      "2x2x2",
				NodesPerSlice: 2,
			},
			nodePools: []gkeJobNodePool{
				{
					Name: "nap-tpu7x-pool",
					Config: gkeNodePoolConfig{
						MachineType: "tpu7x-standard-4t",
						Labels: map[string]string{
							"cloud.google.com/gke-tpu-topology": "2x2x2",
						},
					},
					PlacementPolicy: &gkePlacementPolicy{
						PolicyName: "projects/my-project/regions/us-central1/resourcePolicies/existing-nodepool-policy",
					},
				},
			},
			wantPolicy: "existing-nodepool-policy",
		},
		{
			name: "Existing node pool with PROVISION_ONLY policy is skipped for static workload",
			job: &orchestrator.JobDefinition{
				MachineType:     "tpu7x-standard-4t",
				Topology:        "2x2x2",
				NodesPerSlice:   2,
				ClusterLocation: "us-central1-c",
				ProjectID:       "my-project",
			},
			nodePools: []gkeJobNodePool{
				{
					Name: "dynamic-tpu7x-pool",
					Config: gkeNodePoolConfig{
						MachineType: "tpu7x-standard-4t",
						Labels: map[string]string{
							"cloud.google.com/gke-tpu-topology": "2x2x2",
						},
					},
					PlacementPolicy: &gkePlacementPolicy{
						PolicyName:              "dynamic-slicing-policy",
						AcceleratorTopologyMode: "PROVISION_ONLY",
					},
				},
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute resource-policies describe tpu7x-16-2x2x2-placement-policy --region=us-central1 --project=my-project --format=json": {
					{ExitCode: 0, Stdout: `{"name":"tpu7x-16-2x2x2-placement-policy","region":"us-central1","workloadPolicy":{"type":"HIGH_THROUGHPUT","acceleratorTopology":"2x2x2"}}`},
				},
			},
			wantPolicy: "tpu7x-16-2x2x2-placement-policy",
		},
		{
			name: "Discovered from describe of canonical policy",
			job: &orchestrator.JobDefinition{
				MachineType:     "tpu7x-standard-4t",
				Topology:        "2x2x2",
				NodesPerSlice:   2,
				ClusterLocation: "us-central1-c",
				ProjectID:       "my-project",
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute resource-policies describe tpu7x-16-2x2x2-placement-policy --region=us-central1 --project=my-project --format=json": {
					{ExitCode: 0, Stdout: `{"name":"tpu7x-16-2x2x2-placement-policy","region":"us-central1","workloadPolicy":{"type":"HIGH_THROUGHPUT","acceleratorTopology":"2x2x2"}}`},
				},
			},
			wantPolicy: "tpu7x-16-2x2x2-placement-policy",
		},
		{
			name: "Canonical policy describe returns incompatible topology, falls back to regional list",
			job: &orchestrator.JobDefinition{
				MachineType:     "tpu7x-standard-4t",
				Topology:        "2x2x2",
				NodesPerSlice:   2,
				ClusterLocation: "us-central1-c",
				ProjectID:       "my-project",
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute resource-policies describe tpu7x-16-2x2x2-placement-policy --region=us-central1 --project=my-project --format=json": {
					{ExitCode: 0, Stdout: `{"name":"tpu7x-16-2x2x2-placement-policy","region":"us-central1","workloadPolicy":{"type":"HIGH_THROUGHPUT","acceleratorTopology":"2x2x4"}}`},
				},
				"gcloud compute resource-policies list --project=my-project --filter=region:( us-central1 ) AND workloadPolicy.acceleratorTopology=2x2x2 AND workloadPolicy.type=HIGH_THROUGHPUT --format=value(name,workloadPolicy.acceleratorTopologyMode)": {
					{ExitCode: 0, Stdout: "valid-regional-2x2x2-policy\n"},
				},
			},
			wantPolicy: "valid-regional-2x2x2-policy",
		},
		{
			name: "Canonical policy describe returns PROVISION_ONLY mode, falls back to regional list and skips non-static modes",
			job: &orchestrator.JobDefinition{
				MachineType:     "tpu7x-standard-4t",
				Topology:        "2x2x2",
				NodesPerSlice:   2,
				ClusterLocation: "us-central1-c",
				ProjectID:       "my-project",
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute resource-policies describe tpu7x-16-2x2x2-placement-policy --region=us-central1 --project=my-project --format=json": {
					{ExitCode: 0, Stdout: `{"name":"tpu7x-16-2x2x2-placement-policy","region":"us-central1","workloadPolicy":{"type":"HIGH_THROUGHPUT","acceleratorTopology":"2x2x2","acceleratorTopologyMode":"PROVISION_ONLY"}}`},
				},
				"gcloud compute resource-policies list --project=my-project --filter=region:( us-central1 ) AND workloadPolicy.acceleratorTopology=2x2x2 AND workloadPolicy.type=HIGH_THROUGHPUT --format=value(name,workloadPolicy.acceleratorTopologyMode)": {
					{ExitCode: 0, Stdout: "dynamic-candidate PROVISION_ONLY\nfuture-flavor FUTURE_MODE\nstatic-regional-2x2x2-policy AUTO_CONNECT\n"},
				},
			},
			wantPolicy: "static-regional-2x2x2-policy",
		},
		{
			name: "Permission denied on describe falls back to canonical policy name without error",
			job: &orchestrator.JobDefinition{
				MachineType:     "tpu7x-standard-4t",
				Topology:        "2x2x2",
				NodesPerSlice:   2,
				ClusterLocation: "us-central1-c",
				ProjectID:       "my-project",
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute resource-policies describe tpu7x-16-2x2x2-placement-policy": {
					{ExitCode: 1, Stderr: "ERROR: (gcloud.compute.resource-policies.describe) Some requests did not succeed: - Required 'compute.resourcePolicies.get' permission for '...'"},
				},
			},
			wantPolicy: "tpu7x-16-2x2x2-placement-policy",
		},
		{
			name: "Discovered from regional list when canonical name differs",
			job: &orchestrator.JobDefinition{
				MachineType:     "tpu7x-standard-4t",
				Topology:        "2x2x2",
				NodesPerSlice:   2,
				ClusterLocation: "us-central1-c",
				ProjectID:       "my-project",
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute resource-policies describe tpu7x-16-2x2x2-placement-policy": {
					{ExitCode: 1, Stderr: "ERROR: not found"},
				},
				"gcloud compute resource-policies list --project=my-project --filter=region:( us-central1 ) AND workloadPolicy.acceleratorTopology=2x2x2 AND workloadPolicy.type=HIGH_THROUGHPUT --format=value(name,workloadPolicy.acceleratorTopologyMode)": {
					{ExitCode: 0, Stdout: "custom-regional-2x2x2-policy\n"},
				},
			},
			wantPolicy: "custom-regional-2x2x2-policy",
		},
		{
			name: "Auto-creates policy when not found and not dry-run",
			job: &orchestrator.JobDefinition{
				MachineType:     "tpu7x-standard-4t",
				Topology:        "2x2x2",
				NodesPerSlice:   2,
				ClusterLocation: "us-central1-c",
				ProjectID:       "my-project",
				DryRunManifest:  "",
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute resource-policies describe tpu7x-16-2x2x2-placement-policy": {
					{ExitCode: 1, Stderr: "ERROR: not found"},
				},
				"gcloud compute resource-policies list": {
					{ExitCode: 0, Stdout: ""},
				},
				"gcloud compute resource-policies create workload-policy tpu7x-16-2x2x2-placement-policy --region=us-central1 --project=my-project --type=HIGH_THROUGHPUT --accelerator-topology=2x2x2": {
					{ExitCode: 0, Stdout: "Created [https://www.googleapis.com/...].\n"},
				},
			},
			wantPolicy: "tpu7x-16-2x2x2-placement-policy",
		},
		{
			name: "Dry-run does not call create command",
			job: &orchestrator.JobDefinition{
				MachineType:     "tpu7x-standard-4t",
				Topology:        "2x2x2",
				NodesPerSlice:   2,
				ClusterLocation: "us-central1-c",
				ProjectID:       "my-project",
				DryRunManifest:  "/tmp/job.yaml",
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute resource-policies describe tpu7x-16-2x2x2-placement-policy": {
					{ExitCode: 1, Stderr: "ERROR: not found"},
				},
				"gcloud compute resource-policies list": {
					{ExitCode: 0, Stdout: ""},
				},
			},
			wantPolicy: "tpu7x-16-2x2x2-placement-policy",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExecutor := k8stest.NewMockExecutor(tt.mockResponses)
			g := newTestGKEOrchestrator(mockExecutor)
			g.projectID = tt.job.ProjectID
			g.clusterDesc.NodePools = tt.nodePools

			policy, err := g.resolveWorkloadPolicy(tt.job.MachineType, tt.job.Topology, tt.job.ClusterLocation, tt.job.ProjectID, tt.job.DryRunManifest != "")
			if (err != nil) != tt.wantErr {
				t.Fatalf("resolveWorkloadPolicy() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && policy != tt.wantPolicy {
				t.Errorf("resolveWorkloadPolicy() = %q, want %q", policy, tt.wantPolicy)
			}
		})
	}
}

func TestValidateConsumptionForStaticCluster(t *testing.T) {
	tests := []struct {
		name        string
		napEnabled  bool
		napLimits   map[string]int64
		nodePools   []gkeJobNodePool
		job         orchestrator.JobDefinition
		wantErr     bool
		expectedErr string
	}{
		{
			name:       "Static Cluster - Explicit on-demand flag fails",
			napEnabled: false,
			job: orchestrator.JobDefinition{
				GKENAPProvisioning: "on-demand",
			},
			wantErr:     true,
			expectedErr: "GKE NAP provisioning options (--gke-nap-provisioning \"on-demand\", --gke-nap-reservation \"\") are only supported on GKE clusters with Node Auto-Provisioning (NAP) enabled",
		},
		{
			name:       "Static Cluster - Empty string consumption model",
			napEnabled: false,
			job: orchestrator.JobDefinition{
				GKENAPProvisioning: "",
			},
			wantErr: false,
		},
		{
			name:       "Static Cluster - Consumption model flag set to spot",
			napEnabled: false,
			job: orchestrator.JobDefinition{
				GKENAPProvisioning: "spot",
			},
			wantErr:     true,
			expectedErr: "GKE NAP provisioning options (--gke-nap-provisioning \"spot\", --gke-nap-reservation \"\") are only supported on GKE clusters with Node Auto-Provisioning (NAP) enabled",
		},
		{
			name:       "Static Cluster - Reservation name flag set",
			napEnabled: false,
			job: orchestrator.JobDefinition{
				GKENAPProvisioning: "on-demand",
				GKENAPReservation:  "my-res",
			},
			wantErr:     true,
			expectedErr: "GKE NAP provisioning options (--gke-nap-provisioning \"on-demand\", --gke-nap-reservation \"my-res\") are only supported on GKE clusters with Node Auto-Provisioning (NAP) enabled",
		},
		{
			name:       "NAP Cluster - Machine type in NAP limits",
			napEnabled: true,
			napLimits: map[string]int64{
				"tpu-v6e-slice": 100,
			},
			job: orchestrator.JobDefinition{
				MachineType:        "ct6e-standard-8t", // TPU
				GKENAPProvisioning: "spot",
			},
			wantErr: false,
		},
		{
			name:       "NAP Cluster - Machine type not in limits, but matches static pool",
			napEnabled: true,
			napLimits:  map[string]int64{},
			nodePools: []gkeJobNodePool{
				{
					Config: gkeNodePoolConfig{
						MachineType: "n2-standard-4",
						Labels: map[string]string{
							"cloud.google.com/gke-provisioning": "spot",
						},
					},
				},
			},
			job: orchestrator.JobDefinition{
				ComputeType:        "n2-standard-4",
				MachineType:        "n2-standard-4",
				GKENAPProvisioning: "spot",
			},
			wantErr:     true,
			expectedErr: "is not configured within your cluster's Node Auto-Provisioning (NAP) limits",
		},
		{
			name:       "NAP Cluster - Machine type not in limits, and mismatches static pool",
			napEnabled: true,
			napLimits:  map[string]int64{},
			nodePools: []gkeJobNodePool{
				{
					Config: gkeNodePoolConfig{
						MachineType: "n2-standard-4",
						Labels: map[string]string{
							"cloud.google.com/gke-provisioning": "standard",
						},
					},
				},
			},
			job: orchestrator.JobDefinition{
				ComputeType:        "n2-standard-4",
				MachineType:        "n2-standard-4",
				GKENAPProvisioning: "spot",
			},
			wantErr:     true,
			expectedErr: "is not configured within your cluster's Node Auto-Provisioning (NAP) limits",
		},
		{
			name:       "NAP Cluster - Machine type covered by generic TPU limit fallback",
			napEnabled: true,
			napLimits: map[string]int64{
				"google.com/tpu": 100,
			},
			job: orchestrator.JobDefinition{
				MachineType:        "ct6e-standard-8t",
				GKENAPProvisioning: "spot",
			},
			wantErr: false,
		},
		{
			name:       "NAP Cluster - Machine type with unknown GPU accelerator fails fast",
			napEnabled: true,
			napLimits:  map[string]int64{},
			job: orchestrator.JobDefinition{
				MachineType:        "my-unknown-gpu-machine",
				GKENAPProvisioning: "spot",
			},
			wantErr:     true,
			expectedErr: "unknown accelerator label: \"unknown-gpu\"",
		},
		{
			name:       "NAP Cluster - TPU: Specific limit configured, requesting different TPU (Should Fail)",
			napEnabled: true,
			napLimits: map[string]int64{
				"tpu-v6e-slice":  8,
				"google.com/tpu": 8,
			},
			job: orchestrator.JobDefinition{
				MachineType:        "ct5lp-hightpu-4t", // TPU v5e (tpu-v5-lite-podslice)
				GKENAPProvisioning: "spot",
			},
			wantErr:     true,
			expectedErr: "is not configured within your cluster's Node Auto-Provisioning (NAP) limits",
		},
		{
			name:       "NAP Cluster - GPU: Specific limit configured, requesting different GPU (Should Fail)",
			napEnabled: true,
			napLimits: map[string]int64{
				"nvidia-h100-mega-80gb": 8,
				"nvidia.com/gpu":        8,
			},
			job: orchestrator.JobDefinition{
				MachineType:        "g2-standard-12", // L4 GPU (nvidia-l4)
				GKENAPProvisioning: "spot",
			},
			wantErr:     true,
			expectedErr: "is not configured within your cluster's Node Auto-Provisioning (NAP) limits",
		},
		{
			name:       "NAP Cluster - GPU: Generic limit only, requesting GPU (Should Pass)",
			napEnabled: true,
			napLimits: map[string]int64{
				"nvidia.com/gpu": 8,
			},
			job: orchestrator.JobDefinition{
				MachineType:        "g2-standard-12",
				GKENAPProvisioning: "spot",
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orc := newTestGKEOrchestrator(nil)
			orc.napEnabled = tt.napEnabled
			orc.napLimits = tt.napLimits
			orc.clusterDesc.NodePools = tt.nodePools
			orc.machineCapCache = map[string]machineTypeCap{
				"n2-standard-4:": {
					GuestCpus: 4,
					MemoryMb:  16000,
				},
				"my-unknown-gpu-machine:": {
					GuestCpus:    8,
					MemoryMb:     32000,
					Accelerators: []machineAcceleratorCap{{Count: 1, Type: "unknown-gpu"}},
				},
				"g2-standard-12:": {
					GuestCpus:    12,
					MemoryMb:     48000,
					Accelerators: []machineAcceleratorCap{{Count: 1, Type: "nvidia-l4"}},
				},
			}

			err := orc.validateConsumptionForStaticCluster(&tt.job)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if !strings.Contains(err.Error(), tt.expectedErr) {
					t.Errorf("expected error containing %q, got: %v", tt.expectedErr, err)
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
		})
	}
}

func TestValidateNAPReservation(t *testing.T) {
	tests := []struct {
		name            string
		job             *orchestrator.JobDefinition
		mockResponses   map[string][]shell.CommandResult
		wantErr         bool
		wantErrContains string
	}{
		{
			name: "Valid reservation matching machine type succeeds",
			job: &orchestrator.JobDefinition{
				GKENAPProvisioning: "reservation",
				GKENAPReservation:  "my-res",
				MachineType:        "ct5p-hightpu-4t",
				ClusterLocation:    "us-central1-a",
				ProjectID:          "my-project",
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute reservations describe my-res --zone=us-central1-a --project=my-project --format=json": {
					{ExitCode: 0, Stdout: `{"name":"my-res","specificReservation":{"instanceProperties":{"machineType":"ct5p-hightpu-4t"}}}`},
				},
			},
			wantErr: false,
		},
		{
			name: "Reservation in full HTTPS URL with zone parsed and validated",
			job: &orchestrator.JobDefinition{
				GKENAPProvisioning: "reservation",
				GKENAPReservation:  "https://www.googleapis.com/compute/v1/projects/my-owner/zones/us-central1-b/reservations/shared-res",
				MachineType:        "ct5p-hightpu-4t",
				ClusterLocation:    "us-central1-a",
				ProjectID:          "my-project",
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute reservations describe shared-res --zone=us-central1-b --project=my-owner --format=json": {
					{ExitCode: 0, Stdout: `{"name":"shared-res","specificReservation":{"instanceProperties":{"machineType":"ct5p-hightpu-4t"}}}`},
				},
			},
			wantErr: false,
		},
		{
			name: "Reservation not found (404) returns error",
			job: &orchestrator.JobDefinition{
				GKENAPProvisioning: "reservation",
				GKENAPReservation:  "missing-res",
				MachineType:        "ct5p-hightpu-4t",
				ClusterLocation:    "us-central1-a",
				ProjectID:          "my-project",
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute reservations describe missing-res --zone=us-central1-a --project=my-project --format=json": {
					{ExitCode: 1, Stderr: "ERROR: (gcloud.compute.reservations.describe) The resource 'projects/my-project/zones/us-central1-a/reservations/missing-res' was not found"},
				},
			},
			wantErr: true,
		},
		{
			name: "Reservation machine type mismatch returns error",
			job: &orchestrator.JobDefinition{
				GKENAPProvisioning: "reservation",
				GKENAPReservation:  "wrong-type-res",
				MachineType:        "ct5p-hightpu-4t",
				ClusterLocation:    "us-central1-a",
				ProjectID:          "my-project",
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute reservations describe wrong-type-res --zone=us-central1-a --project=my-project --format=json": {
					{ExitCode: 0, Stdout: `{"name":"wrong-type-res","specificReservation":{"instanceProperties":{"machineType":"a3-highgpu-8g"}}}`},
				},
			},
			wantErr: true,
		},
		{
			name: "Reservation 403 Forbidden degrades gracefully with warning",
			job: &orchestrator.JobDefinition{
				GKENAPProvisioning: "reservation",
				GKENAPReservation:  "forbidden-res",
				MachineType:        "ct5p-hightpu-4t",
				ClusterLocation:    "us-central1-a",
				ProjectID:          "my-project",
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute reservations describe forbidden-res --zone=us-central1-a --project=my-project --format=json": {
					{ExitCode: 1, Stderr: "ERROR: (gcloud.compute.reservations.describe) 403 Forbidden: Required 'compute.reservations.get' permission"},
				},
			},
			wantErr: false,
		},
		{
			name: "Reservation check skipped on dry-run",
			job: &orchestrator.JobDefinition{
				GKENAPProvisioning: "reservation",
				GKENAPReservation:  "dry-run-res",
				MachineType:        "ct5p-hightpu-4t",
				ClusterLocation:    "us-central1-a",
				ProjectID:          "my-project",
				DryRunManifest:     "/tmp/job.yaml",
			},
			wantErr: false,
		},
		{
			name: "Regional cluster reservation matching region and partial URI machine type succeeds",
			job: &orchestrator.JobDefinition{
				GKENAPProvisioning: "reservation",
				GKENAPReservation:  "reg-res",
				MachineType:        "ct5p-hightpu-4t",
				ClusterLocation:    "us-central1",
				ProjectID:          "my-project",
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute reservations list": {
					{ExitCode: 0, Stdout: `[{"zone":"projects/my-project/zones/us-central1-a","specificReservation":{"instanceProperties":{"machineType":"zones/us-central1-a/machineTypes/ct5p-hightpu-4t"}}}]`},
				},
			},
			wantErr: false,
		},
		{
			name: "Sovereign zonal cluster validates as a zonal reservation",
			job: &orchestrator.JobDefinition{
				GKENAPProvisioning: "reservation",
				GKENAPReservation:  "sov-res",
				MachineType:        "ct5p-hightpu-4t",
				ClusterLocation:    "u-france-east1-a",
				ProjectID:          "my-project",
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute reservations describe sov-res --zone=u-france-east1-a --project=my-project --format=json": {
					{ExitCode: 0, Stdout: `{"name":"sov-res","specificReservation":{"instanceProperties":{"machineType":"ct5p-hightpu-4t"}}}`},
				},
			},
			wantErr: false,
		},
		{
			name: "Sovereign regional cluster validates as a regional reservation",
			job: &orchestrator.JobDefinition{
				GKENAPProvisioning: "reservation",
				GKENAPReservation:  "sov-reg-res",
				MachineType:        "ct5p-hightpu-4t",
				ClusterLocation:    "u-france-east1",
				ProjectID:          "my-project",
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute reservations list": {
					{ExitCode: 0, Stdout: `[{"zone":"projects/my-project/zones/u-france-east1-a","specificReservation":{"instanceProperties":{"machineType":"ct5p-hightpu-4t"}}}]`},
				},
			},
			wantErr: false,
		},
		{
			name: "AI zone reservation URI matches cluster region",
			job: &orchestrator.JobDefinition{
				GKENAPProvisioning: "reservation",
				GKENAPReservation:  "projects/my-project/zones/us-central1-ai1a/reservations/ai-res",
				MachineType:        "ct5p-hightpu-4t",
				ClusterLocation:    "us-central1",
				ProjectID:          "my-project",
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute reservations describe ai-res --zone=us-central1-ai1a --project=my-project --format=json": {
					{ExitCode: 0, Stdout: `{"name":"ai-res","specificReservation":{"instanceProperties":{"machineType":"ct5p-hightpu-4t"}}}`},
				},
			},
			wantErr: false,
		},
		{
			name: "Regional cluster reservation found in different region returns error",
			job: &orchestrator.JobDefinition{
				GKENAPProvisioning: "reservation",
				GKENAPReservation:  "reg-res",
				MachineType:        "ct5p-hightpu-4t",
				ClusterLocation:    "us-central1",
				ProjectID:          "my-project",
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute reservations list": {
					{ExitCode: 0, Stdout: `[{"zone":"europe-west4-a","specificReservation":{"instanceProperties":{"machineType":"ct5p-hightpu-4t"}}}]`},
				},
			},
			wantErr: true,
		},
		{
			name: "Reservation URI with region locality mismatch returns error",
			job: &orchestrator.JobDefinition{
				GKENAPProvisioning: "reservation",
				GKENAPReservation:  "projects/my-project/zones/europe-west4-a/reservations/my-res",
				MachineType:        "ct5p-hightpu-4t",
				ClusterLocation:    "us-central1",
				ProjectID:          "my-project",
			},
			wantErr: true,
		},
		{
			name: "Zonal reservation with malformed JSON returns error",
			job: &orchestrator.JobDefinition{
				GKENAPProvisioning: "reservation",
				GKENAPReservation:  "corrupt-res",
				MachineType:        "ct5p-hightpu-4t",
				ClusterLocation:    "us-central1-a",
				ProjectID:          "my-project",
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute reservations describe corrupt-res --zone=us-central1-a --project=my-project --format=json": {
					{ExitCode: 0, Stdout: `{invalid-json`},
				},
			},
			wantErr: true,
		},
		{
			name: "Regional cluster multi-zone reservation with first zone mismatch and second zone match succeeds",
			job: &orchestrator.JobDefinition{
				GKENAPProvisioning: "reservation",
				GKENAPReservation:  "reg-res",
				MachineType:        "ct5p-hightpu-4t",
				ClusterLocation:    "us-central1",
				ProjectID:          "my-project",
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute reservations list": {
					{ExitCode: 0, Stdout: `[
						{"zone":"projects/my-project/zones/us-central1-a","specificReservation":{"instanceProperties":{"machineType":"a3-highgpu-8g"}}},
						{"zone":"projects/my-project/zones/us-central1-b","specificReservation":{"instanceProperties":{"machineType":"ct5p-hightpu-4t"}}}
					]`},
				},
			},
			wantErr: false,
		},
		{
			name: "Regional cluster reservation in europe-west10-a does not match europe-west1 prefix",
			job: &orchestrator.JobDefinition{
				GKENAPProvisioning: "reservation",
				GKENAPReservation:  "reg-res",
				MachineType:        "ct5p-hightpu-4t",
				ClusterLocation:    "europe-west1",
				ProjectID:          "my-project",
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute reservations list": {
					{ExitCode: 0, Stdout: `[{"zone":"projects/my-project/zones/europe-west10-a","specificReservation":{"instanceProperties":{"machineType":"ct5p-hightpu-4t"}}}]`},
				},
			},
			wantErr:         true,
			wantErrContains: `do not match cluster region "europe-west1"`,
		},
		{
			name: "Regional cluster multi-zone reservation with all zones mismatched returns error",
			job: &orchestrator.JobDefinition{
				GKENAPProvisioning: "reservation",
				GKENAPReservation:  "reg-res",
				MachineType:        "ct5p-hightpu-4t",
				ClusterLocation:    "us-central1",
				ProjectID:          "my-project",
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud compute reservations list": {
					{ExitCode: 0, Stdout: `[
						{"zone":"projects/my-project/zones/us-central1-a","specificReservation":{"instanceProperties":{"machineType":"a3-highgpu-8g"}}},
						{"zone":"projects/my-project/zones/us-central1-b","specificReservation":{"instanceProperties":{"machineType":"n1-standard-4"}}}
					]`},
				},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExecutor := k8stest.NewMockExecutor(tt.mockResponses)
			g := newTestGKEOrchestrator(mockExecutor)
			g.projectID = tt.job.ProjectID

			err := g.validateNAPReservation(tt.job)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateNAPReservation() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErrContains != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErrContains)) {
				t.Errorf("validateNAPReservation() error = %v, want substring %q", err, tt.wantErrContains)
			}
		})
	}
}

func TestPopulateNAPFlavors(t *testing.T) {
	tests := []struct {
		name            string
		napEnabled      bool
		napLimits       map[string]int64
		wantFlavors     map[string]flavorCapacity
		wantErr         bool
		wantErrContains string
	}{
		{
			name:       "NAP disabled returns nil without populating flavors",
			napEnabled: false,
			napLimits: map[string]int64{
				"cpu":       100,
				"nvidia-l4": 8,
			},
			wantFlavors: map[string]flavorCapacity{},
			wantErr:     false,
		},
		{
			name:       "Zero maxLimit and non-accelerator resources are skipped",
			napEnabled: true,
			napLimits: map[string]int64{
				"cpu":               100,
				"memory":            0,
				"ephemeral-storage": 500,
				"nvidia-l4":         0,
				"nvidia.com/gpu":    4,
			},
			wantFlavors: map[string]flavorCapacity{
				"flavor-default":        {},
				"flavor-nvidia-generic": {NodeLabels: nil},
			},
			wantErr: false,
		},
		{
			name:       "Populate flavor-default for cpu/memory, generic tpu and model specific gpu",
			napEnabled: true,
			napLimits: map[string]int64{
				"cpu":            100,
				"memory":         1024,
				"google.com/tpu": 4,
				"nvidia-l4":      8,
			},
			wantFlavors: map[string]flavorCapacity{
				"flavor-default": {},
				"flavor-tpu-generic": {
					NodeLabels: nil,
				},
				"flavor-nvidia-l4": {
					NodeLabels: map[string]string{
						"cloud.google.com/gke-accelerator": "nvidia-l4",
					},
				},
			},
			wantErr: false,
		},
		{
			name:       "Populate tpu7x and digit-prefixed tpu6x generation",
			napEnabled: true,
			napLimits: map[string]int64{
				"tpu7x": 4,
				"tpu6x": 8,
			},
			wantFlavors: map[string]flavorCapacity{
				"flavor-tpu7x": {
					NodeLabels: map[string]string{
						"cloud.google.com/gke-tpu-accelerator": "tpu7x",
					},
				},
				"flavor-tpu6x": {
					NodeLabels: map[string]string{
						"cloud.google.com/gke-tpu-accelerator": "tpu6x",
					},
				},
			},
			wantErr: false,
		},
		{
			name:       "Unknown accelerator label returns error",
			napEnabled: true,
			napLimits: map[string]int64{
				"unknown-gpu": 2,
			},
			wantFlavors:     nil,
			wantErr:         true,
			wantErrContains: "unknown accelerator label",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orc := newTestOrchestrator(func(o *GKEOrchestrator) {
				o.napEnabled = tt.napEnabled
				o.napLimits = tt.napLimits
			})
			flavors := make(map[string]flavorCapacity)
			err := orc.populateNAPFlavors(flavors)
			if (err != nil) != tt.wantErr {
				t.Fatalf("populateNAPFlavors() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				if tt.wantErrContains != "" && !strings.Contains(err.Error(), tt.wantErrContains) {
					t.Errorf("populateNAPFlavors() error = %q, want containing %q", err.Error(), tt.wantErrContains)
				}
				return
			}
			if len(flavors) != len(tt.wantFlavors) {
				t.Errorf("expected %d flavors, got %d", len(tt.wantFlavors), len(flavors))
			}
			for fName, expectedCapacity := range tt.wantFlavors {
				gotCapacity, ok := flavors[fName]
				if !ok {
					t.Errorf("missing expected flavor %s", fName)
					continue
				}
				if len(gotCapacity.NodeLabels) != len(expectedCapacity.NodeLabels) {
					t.Errorf("expected %d node labels, got %d", len(expectedCapacity.NodeLabels), len(gotCapacity.NodeLabels))
				}
				for k, v := range expectedCapacity.NodeLabels {
					if gotCapacity.NodeLabels[k] != v {
						t.Errorf("expected label %s=%s, got %s", k, v, gotCapacity.NodeLabels[k])
					}
				}
			}
		})
	}
}

func TestPopulateNAPFlavors_DefaultFlavorPreservationAndMemoryOnly(t *testing.T) {
	t.Run("preserves_existing_flavor_default_capacity", func(t *testing.T) {
		orc := newTestOrchestrator(func(o *GKEOrchestrator) {
			o.napEnabled = true
			o.napLimits = map[string]int64{"cpu": 256, "memory": 1024}
		})
		existing := flavorCapacity{CPUs: 64, MemoryGi: 256}
		flavors := map[string]flavorCapacity{"flavor-default": existing}
		if err := orc.populateNAPFlavors(flavors); err != nil {
			t.Fatalf("populateNAPFlavors() err = %v", err)
		}
		if got := flavors["flavor-default"]; got.CPUs != 64 || got.MemoryGi != 256 {
			t.Errorf("flavor-default = %+v, want preserved %+v", got, existing)
		}
	})

	t.Run("adds_flavor_default_for_memory_only_nap_limit", func(t *testing.T) {
		orc := newTestOrchestrator(func(o *GKEOrchestrator) {
			o.napEnabled = true
			o.napLimits = map[string]int64{"memory": 512}
		})
		flavors := map[string]flavorCapacity{}
		if err := orc.populateNAPFlavors(flavors); err != nil {
			t.Fatalf("populateNAPFlavors() err = %v", err)
		}
		if _, ok := flavors["flavor-default"]; !ok {
			t.Errorf("expected flavor-default to be added when napLimits[memory] > 0, got %+v", flavors)
		}
	})
}

func TestResolveWorkloadPolicy_PropagatesListFailureWithoutCreating(t *testing.T) {
	t.Run("transient list failure returns error without calling create", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud compute resource-policies describe tpu7x-16-2x2x2-placement-policy --region=us-central1 --project=my-project --format=json": {
				{ExitCode: 1, Stderr: "ERROR: (gcloud.compute.resource-policies.describe) The resource was not found"},
			},
			"gcloud compute resource-policies list": {
				{ExitCode: 1, Stderr: "ERROR: (gcloud.compute.resource-policies.list) 503 Backend Error"},
			},
		})
		orc := newTestGKEOrchestrator(mockExec)
		_, err := orc.resolveWorkloadPolicy("tpu7x-standard-4t", "2x2x2", "us-central1-a", "my-project", false)
		if err == nil || !strings.Contains(err.Error(), "failed to list workload policies") {
			t.Fatalf("resolveWorkloadPolicy() err = %v, want failed to list workload policies", err)
		}
		for _, call := range mockExec.Calls {
			if strings.Contains(call, "resource-policies create") {
				t.Errorf("must not call resource-policies create after list failure, got calls: %v", mockExec.Calls)
			}
		}
	})

	t.Run("403 on list falls back to canonical name without calling create", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			"gcloud compute resource-policies describe tpu7x-16-2x2x2-placement-policy --region=us-central1 --project=my-project --format=json": {
				{ExitCode: 1, Stderr: "ERROR: (gcloud.compute.resource-policies.describe) The resource was not found"},
			},
			"gcloud compute resource-policies list": {
				{ExitCode: 1, Stderr: "ERROR: 403 Forbidden: compute.resourcePolicies.list permission required"},
			},
		})
		orc := newTestGKEOrchestrator(mockExec)
		got, err := orc.resolveWorkloadPolicy("tpu7x-standard-4t", "2x2x2", "us-central1-a", "my-project", false)
		if err != nil || got != "tpu7x-16-2x2x2-placement-policy" {
			t.Fatalf("resolveWorkloadPolicy(403 list) = (%q, %v), want canonical policy", got, err)
		}
		for _, call := range mockExec.Calls {
			if strings.Contains(call, "resource-policies create") {
				t.Errorf("must not call resource-policies create after 403 list, got calls: %v", mockExec.Calls)
			}
		}
	})
}

func TestParseNAPLimits_LoopOrderPreservesMaxSpecificLimit(t *testing.T) {
	setupMockMachineConfig(t)

	// Mock JSON with specific limit (nvidia-l4: 16) and generic limit (nvidia.com/gpu: 4).
	// The order doesn't matter since generic limits are computed in a second pass.
	mockDescribeOutput := `{
		"locations": ["us-central1-a"],
		"nodePools": [],
		"autoscaling": {
			"enableNodeAutoprovisioning": true,
			"resourceLimits": [
				{
					"resourceType": "nvidia-l4",
					"maximum": "16"
				},
				{
					"resourceType": "nvidia.com/gpu",
					"maximum": "4"
				}
			]
		}
	}`

	mockResponses := map[string][]shell.CommandResult{
		"gcloud container clusters describe": {
			{
				ExitCode: 0,
				Stdout:   mockDescribeOutput,
			},
		},
	}

	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(mockResponses))
	if _, err := orc.Initialize("my-cluster", "us-central1-a", "my-project"); err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}

	// The generic limit "nvidia.com/gpu" must be the MAXIMUM of specific limits (16),
	// NOT overwritten by the lower generic limit (4).
	const expectedGPULimit = int64(16)
	if limit := orc.napLimits["nvidia.com/gpu"]; limit != expectedGPULimit {
		t.Errorf("expected napLimits[nvidia.com/gpu] to be %d, got %d", expectedGPULimit, limit)
	}
}

func TestFindPolicyInClusterNodePools_403Deduplicates141Pools(t *testing.T) {
	pools := make([]gkeJobNodePool, 141)
	for i := range pools {
		pools[i] = gkeJobNodePool{Name: fmt.Sprintf("np-%03d", i), Config: gkeNodePoolConfig{MachineType: "tpu7x-standard-4t", Labels: map[string]string{k8s.GKETPUTopologyLabel: "2x2x2"}}, PlacementPolicy: &gkePlacementPolicy{PolicyName: "projects/p/regions/us-central1/resourcePolicies/ds-pol"}}
	}
	var apiCalls atomic.Int32
	cmd := "gcloud compute resource-policies describe ds-pol --region=us-central1 --project=my-proj --format=json"
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{cmd: {{ExitCode: 1, Stderr: "Required 'compute.resourcePolicies.get' permission"}}})
	orc := newTestGKEOrchestrator(mockExec)
	orc.clusterDesc.AddonsConfig = &gkeAddonsConfig{SliceControllerConfig: &gkeEnabledConfig{Enabled: true}}
	orc.clusterDesc.NodePools = pools
	orc.resourcePolicyDescriber = fakeResourcePolicyDescriber{fn: func(_ context.Context, proj, region, name string) ([]byte, error) {
		if proj != "my-proj" || region != "us-central1" || name != "ds-pol" {
			t.Errorf("describeResourcePolicy(%q, %q, %q), want (my-proj, us-central1, ds-pol)", proj, region, name)
		}
		apiCalls.Add(1)
		return nil, errGKEAPIFallbackToGCloud
	}}
	snap, restore := logging.CaptureForTesting(t)
	defer restore()
	got, err := orc.findPolicyInClusterNodePools("tpu7x-standard-4t", "2x2x2", "us-central1-a", "my-proj", false)
	restore()
	_, warnLogs := snap()
	if err != nil || got != "" || apiCalls.Load() != 1 || len(mockExec.Calls) != 1 {
		t.Fatalf("got (%q, %v) api=%d gcloud=%d, want empty and 1/1", got, err, apiCalls.Load(), len(mockExec.Calls))
	}
	if w := strings.Count(warnLogs, "Could not verify placement policy"); w != 1 {
		t.Errorf("warn count = %d, want 1; log=%q", w, warnLogs)
	}
	if !strings.Contains(warnLogs, "--placement-policy ds-pol") {
		t.Errorf("expected --placement-policy remediation hint in warnLogs: %q", warnLogs)
	}
}

func TestFindPolicyInClusterNodePools_MixedStaticAndErrors(t *testing.T) {
	pool := func(name, topo, pol string) gkeJobNodePool {
		return gkeJobNodePool{Name: name, Config: gkeNodePoolConfig{MachineType: "tpu7x-standard-4t", Labels: map[string]string{k8s.GKETPUTopologyLabel: topo}}, PlacementPolicy: &gkePlacementPolicy{PolicyName: pol}}
	}
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.sliceAdmissionCheckDetected = true
	orc.clusterDesc.NodePools = []gkeJobNodePool{pool("skip-topo", "8x8x8", "ignored"), pool("ds", "2x2x2", "ds-pol"), pool("st", "2x2x2", "static-pol")}
	var queried []string
	orc.resourcePolicyDescriber = fakeResourcePolicyDescriber{fn: func(_ context.Context, proj, region, name string) ([]byte, error) {
		if proj != "my-proj" || region != "us-central1" {
			t.Errorf("describeResourcePolicy(%q, %q, %q), want proj=my-proj region=us-central1", proj, region, name)
		}
		queried = append(queried, name)
		mode := "AUTO_CONNECT"
		if name == "ds-pol" {
			mode = "PROVISION_ONLY"
		}
		return fmt.Appendf(nil, `{"name":%q,"workloadPolicy":{"type":"HIGH_THROUGHPUT","acceleratorTopologyMode":%q}}`, name, mode), nil
	}}
	if got, err := orc.findPolicyInClusterNodePools("tpu7x-standard-4t", "2x2x2", "us-central1-a", "my-proj", false); err != nil || got != "static-pol" || !slices.Equal(queried, []string{"ds-pol", "static-pol"}) {
		t.Fatalf("mixed: got (%q, %v) queried=%v", got, err, queried)
	}

	// Pure static makes zero calls; slicing-capable 503 fails closed live and skips on dry-run.
	staticOrc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	staticOrc.clusterDesc.NodePools = []gkeJobNodePool{pool("st", "2x2x2", "static-pol")}
	staticOrc.resourcePolicyDescriber = fakeResourcePolicyDescriber{fn: func(context.Context, string, string, string) ([]byte, error) {
		return nil, &gkeAPIStatusError{StatusCode: http.StatusServiceUnavailable}
	}}
	if got, err := staticOrc.findPolicyInClusterNodePools("tpu7x-standard-4t", "2x2x2", "us-central1-a", "my-proj", false); err != nil || got != "static-pol" {
		t.Fatalf("static fast path: got (%q, %v)", got, err)
	}
	staticOrc.clusterDesc.AddonsConfig = &gkeAddonsConfig{SliceControllerConfig: &gkeEnabledConfig{Enabled: true}}
	if _, err := staticOrc.resolveWorkloadPolicy("tpu7x-standard-4t", "2x2x2", "us-central1-a", "my-proj", false); !isGKEAPIStatus(err, http.StatusServiceUnavailable) {
		t.Fatalf("live resolveWorkloadPolicy err = %v, want HTTP 503", err)
	}
	if got, err := staticOrc.findPolicyInClusterNodePools("tpu7x-standard-4t", "2x2x2", "us-central1-a", "my-proj", true); err != nil || got != "" {
		t.Fatalf("dry-run 503: got (%q, %v), want empty", got, err)
	}

	// Cached 404 followed by createWorkloadPolicy 409 must not panic on nil entry.policy.
	createCmd := "gcloud compute resource-policies create workload-policy tpu7x-16-2x2x2-placement-policy --region=us-central1 --project=my-proj --type=HIGH_THROUGHPUT --accelerator-topology=2x2x2"
	cOrc := newTestGKEOrchestrator(k8stest.NewMockExecutor(map[string][]shell.CommandResult{createCmd: {{ExitCode: 1, Stderr: "already exists (409)"}}}))
	cOrc.setResourcePolicyCache("tpu7x-16-2x2x2-placement-policy", resourcePolicyCacheEntry{})
	if err := cOrc.createWorkloadPolicy("tpu7x-16-2x2x2-placement-policy", "us-central1", "my-proj", "2x2x2"); err != nil {
		t.Fatalf("createWorkloadPolicy(409 after cached 404) err = %v", err)
	}
}

func testTPU7xPolicyPool(name, pol, inlineMode string) gkeJobNodePool {
	return gkeJobNodePool{
		Name:            name,
		Config:          gkeNodePoolConfig{MachineType: "tpu7x-standard-4t", Labels: map[string]string{k8s.GKETPUTopologyLabel: "2x2x2"}},
		PlacementPolicy: &gkePlacementPolicy{PolicyName: pol, AcceleratorTopologyMode: inlineMode},
	}
}

func unexpectedPolicyDescriber(calls *atomic.Int32) fakeResourcePolicyDescriber {
	return fakeResourcePolicyDescriber{fn: func(context.Context, string, string, string) ([]byte, error) {
		calls.Add(1)
		return nil, errors.New("unexpected GCE API call")
	}}
}

func TestFindPolicyInClusterNodePools_CachedEntries(t *testing.T) {
	for _, tc := range []struct {
		name, pol, wantSub, forbidSub string
		entry                         resourcePolicyCacheEntry
	}{
		{"pre-cached 403 warns once with placement-policy hint", "pol-403", "--placement-policy pol-403", "", resourcePolicyCacheEntry{err: errResourcePolicyPermissionDenied}},
		{"pre-cached 404 warns not-found without placement-policy hint", "pol-404", "was not found", "--placement-policy", resourcePolicyCacheEntry{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
			orc.resourcePolicyDescriber = unexpectedPolicyDescriber(&calls)
			orc.clusterDesc.NodePools = []gkeJobNodePool{testTPU7xPolicyPool("np-0", tc.pol, ""), testTPU7xPolicyPool("np-1", tc.pol, "")}
			orc.setResourcePolicyCache(tc.pol, tc.entry)

			snap, restore := logging.CaptureForTesting(t)
			defer restore()
			got, err := orc.findPolicyInClusterNodePools("tpu7x-standard-4t", "2x2x2", "us-central1-a", "my-proj", false)
			restore()
			_, warnLogs := snap()
			if err != nil || got != "" || calls.Load() != 0 {
				t.Fatalf("got (%q, %v) calls=%d, want empty and 0", got, err, calls.Load())
			}
			if w := strings.Count(warnLogs, tc.wantSub); w != 1 {
				t.Errorf("substring %q count=%d, want 1; log=%q", tc.wantSub, w, warnLogs)
			}
			if tc.forbidSub != "" && strings.Contains(warnLogs, tc.forbidSub) {
				t.Errorf("unexpected %q in log=%q", tc.forbidSub, warnLogs)
			}
		})
	}
}

func TestFindPolicyInClusterNodePools_InlineModesSkipGCE(t *testing.T) {
	var calls atomic.Int32
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	orc.clusterDesc.AddonsConfig = &gkeAddonsConfig{SliceControllerConfig: &gkeEnabledConfig{Enabled: true}}
	orc.resourcePolicyDescriber = unexpectedPolicyDescriber(&calls)
	orc.clusterDesc.NodePools = []gkeJobNodePool{testTPU7xPolicyPool("ds", "ds-pol", "PROVISION_ONLY"), testTPU7xPolicyPool("st", "st-pol", "AUTO_CONNECT")}

	got, err := orc.findPolicyInClusterNodePools("tpu7x-standard-4t", "2x2x2", "us-central1-a", "my-proj", false)
	if err != nil || got != "st-pol" || calls.Load() != 0 {
		t.Fatalf("got (%q, %v) calls=%d, want (st-pol, nil) calls=0", got, err, calls.Load())
	}
}

func TestFindPolicyInClusterNodePools_MissingMeta404AndGPU(t *testing.T) {
	t.Run("missing region or project skips unverified policy with warning", func(t *testing.T) {
		var calls atomic.Int32
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		orc.clusterDesc.AddonsConfig = &gkeAddonsConfig{SliceControllerConfig: &gkeEnabledConfig{Enabled: true}}
		orc.resourcePolicyDescriber = unexpectedPolicyDescriber(&calls)
		orc.clusterDesc.NodePools = []gkeJobNodePool{testTPU7xPolicyPool("np", "pol", "")}

		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		got, err := orc.findPolicyInClusterNodePools("tpu7x-standard-4t", "2x2x2", "", "", false)
		restore()
		_, warnLogs := snap()
		if err != nil || got != "" || calls.Load() != 0 || !strings.Contains(warnLogs, "region or project is unavailable") {
			t.Fatalf("got (%q, %v) calls=%d warnLogs=%q", got, err, calls.Load(), warnLogs)
		}
	})

	t.Run("GCE 404 skips missing policy with warning", func(t *testing.T) {
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		orc.clusterDesc.AddonsConfig = &gkeAddonsConfig{SliceControllerConfig: &gkeEnabledConfig{Enabled: true}}
		orc.clusterDesc.NodePools = []gkeJobNodePool{testTPU7xPolicyPool("np", "missing-pol", "")}
		orc.resourcePolicyDescriber = fakeResourcePolicyDescriber{fn: func(context.Context, string, string, string) ([]byte, error) {
			return nil, &gkeAPIStatusError{StatusCode: http.StatusNotFound}
		}}
		snap, restore := logging.CaptureForTesting(t)
		defer restore()
		got, err := orc.findPolicyInClusterNodePools("tpu7x-standard-4t", "2x2x2", "us-central1-a", "my-proj", false)
		restore()
		_, warnLogs := snap()
		if err != nil || got != "" || !strings.Contains(warnLogs, "was not found in region") {
			t.Fatalf("got (%q, %v) warnLogs=%q", got, err, warnLogs)
		}
	})

	t.Run("GPU pool skips mode verification even when sliceControllerConfig enabled", func(t *testing.T) {
		var calls atomic.Int32
		orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
		orc.clusterDesc.AddonsConfig = &gkeAddonsConfig{SliceControllerConfig: &gkeEnabledConfig{Enabled: true}}
		orc.resourcePolicyDescriber = unexpectedPolicyDescriber(&calls)
		orc.clusterDesc.NodePools = []gkeJobNodePool{{
			Name:            "gpu-np",
			Config:          gkeNodePoolConfig{MachineType: "a4x-highgpu-4g"},
			PlacementPolicy: &gkePlacementPolicy{PolicyName: "gpu-pol"},
		}}
		got, err := orc.findPolicyInClusterNodePools("a4x-highgpu-4g", "1x72", "us-central1-a", "my-proj", false)
		if err != nil || got != "gpu-pol" || calls.Load() != 0 {
			t.Fatalf("got (%q, %v) calls=%d, want (gpu-pol, nil) calls=0", got, err, calls.Load())
		}
	})
}

func TestNAPReservationNameValidation(t *testing.T) {
	t.Parallel()
	for _, badName := range []string{"foo' OR true", "res name", "res(1)", "UPPER", "-bad", "--flags-file=/tmp/x"} {
		mockExec := k8stest.NewMockExecutor(nil)
		orc := newTestGKEOrchestrator(mockExec)
		err := orc.validateRegionalReservation(badName, "us-central1", "my-proj", "a3-highgpu-8g")
		if err == nil || !strings.Contains(err.Error(), "invalid reservation name") {
			t.Errorf("validateRegionalReservation(%q) err = %v, want invalid reservation name", badName, err)
		}
		zErr := orc.validateZonalReservation(badName, "us-central1-a", "my-proj", "a3-highgpu-8g")
		if zErr == nil || !strings.Contains(zErr.Error(), "invalid reservation name") {
			t.Errorf("validateZonalReservation(%q) err = %v, want invalid reservation name", badName, zErr)
		}
		if len(mockExec.Calls) != 0 {
			t.Errorf("reservation validation(%q) made unexpected calls: %v", badName, mockExec.Calls)
		}
	}
	for _, badURI := range []string{"foo' OR true", "res name", "res(1)", "-bad", "projects/my-proj/zones/us-central1-a/reservations/bad'name"} {
		mockExec := k8stest.NewMockExecutor(nil)
		orc := newTestGKEOrchestrator(mockExec)
		dryRunErr := orc.validateNAPReservation(&orchestrator.JobDefinition{
			GKENAPProvisioning: "reservation",
			GKENAPReservation:  badURI,
			DryRunManifest:     "/tmp/dry-run.yaml",
		})
		if dryRunErr == nil || !strings.Contains(dryRunErr.Error(), "invalid reservation name") {
			t.Errorf("validateNAPReservation(dry-run, %q) err = %v, want invalid reservation name", badURI, dryRunErr)
		}
		if len(mockExec.Calls) != 0 {
			t.Errorf("validateNAPReservation(dry-run, %q) made unexpected calls: %v", badURI, mockExec.Calls)
		}
	}
}

func TestDiscoverRegionalWorkloadPolicy_Validation(t *testing.T) {
	t.Parallel()
	badCases := []struct {
		name     string
		region   string
		topology string
		wantErr  string
	}{
		{"injected region", "us-central1 ) OR (", "2x2x4", "invalid GCP region"},
		{"region with space", "us-central1 ", "2x2x4", "invalid GCP region"},
		{"injected topology", "us-central1", "2x2x4 OR true", "invalid accelerator topology"},
		{"topology with whitespace", "us-central1", " 4x4x8 ", "invalid accelerator topology"},
		{"topology with quotes", "us-central1", "2x2x4'\"", "invalid accelerator topology"},
	}
	for _, tc := range badCases {
		mockExec := k8stest.NewMockExecutor(nil)
		orc := newTestGKEOrchestrator(mockExec)
		var describeCalls atomic.Int32
		orc.resourcePolicyDescriber = unexpectedPolicyDescriber(&describeCalls)
		_, err := orc.discoverRegionalWorkloadPolicy("pol", tc.region, "my-proj", tc.topology)
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: err = %v, want substring %q", tc.name, err, tc.wantErr)
		}
		if len(mockExec.Calls) != 0 || describeCalls.Load() != 0 {
			t.Errorf("%s: made unexpected calls exec=%v describe=%d", tc.name, mockExec.Calls, describeCalls.Load())
		}
	}

	// Valid TPU 7x twisted topology must be accepted.
	wantCmd := "gcloud compute resource-policies list --project=my-proj --filter=region:( us-central1 ) AND workloadPolicy.acceleratorTopology=4x4x8_twisted AND workloadPolicy.type=HIGH_THROUGHPUT --format=value(name,workloadPolicy.acceleratorTopologyMode)"
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		wantCmd: {{ExitCode: 0, Stdout: "pol-twisted\n"}},
	})
	orc := newTestGKEOrchestrator(mockExec)
	orc.setResourcePolicyCache("pol-canon", resourcePolicyCacheEntry{})
	got, err := orc.discoverRegionalWorkloadPolicy("pol-canon", "us-central1", "my-proj", "4x4x8_twisted")
	if err != nil || got != "pol-twisted" {
		t.Fatalf("discoverRegionalWorkloadPolicy(4x4x8_twisted) = (%q, %v), want (pol-twisted, nil)", got, err)
	}
	if len(mockExec.Calls) != 1 || mockExec.Calls[0] != wantCmd {
		t.Errorf("mockExec.Calls = %q, want [%q]", mockExec.Calls, wantCmd)
	}
}
