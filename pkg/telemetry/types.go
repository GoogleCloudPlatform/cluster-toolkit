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

package telemetry

import (
	"time"

	"hpc-toolkit/pkg/config"
	"sync"

	"github.com/spf13/cobra"
)

const (
	clearcutProdURL         = "https://play.googleapis.com/log"
	telemetryEndpointEnvVar = "GHPC_TELEMETRY_ENDPOINT"
	testDataEnvVar          = "GHPC_TEST_DATA"
	configDirName           = "cluster-toolkit"
	projectLookupTimeout    = 3 * time.Second
	projectCacheTTL         = 24 * time.Hour
	projectNegativeCacheTTL = 15 * time.Minute
	uploadTimeout           = 10 * time.Second
	shortTimeout            = 2 * time.Second
	CLUSTER_TOOLKIT         = "CLUSTER_TOOLKIT"
	CONCORD                 = "CONCORD"
	SOURCE                  = "SOURCE"
	BINARY                  = "BINARY"
	PIP                     = "PIP" // installed with pip, uv or pipx
)

// Collector encapsulates the telemetry state (avoids global variables).
type Collector struct {
	eventCmd         *cobra.Command
	eventArgs        []string
	eventStartTime   time.Time
	blueprint        config.Blueprint
	projectID        string
	projectIDSet     bool
	installationMode string
	metadata         map[string]string

	mu sync.Mutex // Protects state against concurrent access
}

type LogRequest struct {
	RequestTimeMs int64      `json:"request_time_ms"`
	ClientInfo    ClientInfo `json:"client_info"`
	LogSourceName string     `json:"log_source_name"`
	LogEvent      []LogEvent `json:"log_event"`
}

type LogEvent struct {
	EventTimeMs         int64  `json:"event_time_ms"`
	SourceExtensionJson string `json:"source_extension_json"` // ConcordEvent format.
}

type ConcordEvent struct {
	ConsoleType      string              `json:"console_type"`
	EventType        string              `json:"event_type"`
	EventName        string              `json:"event_name"`
	EventMetadata    []map[string]string `json:"event_metadata"`
	LatencyMs        int64               `json:"latency_ms"`
	ProjectNumber    string              `json:"project_number"`
	ClientInstallId  string              `json:"client_install_id"`
	BillingAccountId string              `json:"billing_account_id"`
	IsGoogler        bool                `json:"is_googler"`
	ReleaseVersion   string              `json:"release_version"`
}

type ClientInfo struct {
	ClientType string `json:"client_type"`
}

// ServiceAccountKey matches the structure of a GCP service account JSON key.
type ServiceAccountKey struct {
	ClientEmail string `json:"client_email"`
}

const (
	COMMAND_FLAGS           = "CLUSTER_TOOLKIT_COMMAND_FLAGS"
	BLUEPRINT               = "CLUSTER_TOOLKIT_BLUEPRINT"
	DEPLOYMENT_FILE         = "CLUSTER_TOOLKIT_DEPLOYMENT_FILE"
	IS_GKE                  = "CLUSTER_TOOLKIT_IS_GKE"
	IS_SLURM                = "CLUSTER_TOOLKIT_IS_SLURM"
	IS_VM_INSTANCE          = "CLUSTER_TOOLKIT_IS_VM_INSTANCE"
	MACHINE_TYPE            = "CLUSTER_TOOLKIT_MACHINE_TYPE"
	MACHINE_CATEGORY        = "CLUSTER_TOOLKIT_MACHINE_CATEGORY"
	STORAGE_TYPE            = "CLUSTER_TOOLKIT_STORAGE_TYPE"
	REGION                  = "CLUSTER_TOOLKIT_REGION"
	ZONE                    = "CLUSTER_TOOLKIT_ZONE"
	MODULES                 = "CLUSTER_TOOLKIT_MODULES"
	STATIC_NODE_COUNTS      = "CLUSTER_TOOLKIT_STATIC_NODE_COUNTS"
	DYNAMIC_MIN_NODE_COUNTS = "CLUSTER_TOOLKIT_DYNAMIC_MIN_NODE_COUNTS"
	DYNAMIC_MAX_NODE_COUNTS = "CLUSTER_TOOLKIT_DYNAMIC_MAX_NODE_COUNTS"
	OS_NAME                 = "CLUSTER_TOOLKIT_OS_NAME"
	OS_VERSION              = "CLUSTER_TOOLKIT_OS_VERSION"
	TERRAFORM_VERSION       = "CLUSTER_TOOLKIT_TERRAFORM_VERSION"
	INSTALLATION_MODE       = "CLUSTER_TOOLKIT_INSTALLATION_MODE"
	IS_AI_ASSISTED          = "CLUSTER_TOOLKIT_IS_AI_ASSISTED"
	// EXPORT_TO_CLUSTER_DIRECTOR records whether exporting to Cluster Director
	// was enabled for the command ("true" or "false").
	EXPORT_TO_CLUSTER_DIRECTOR = "CLUSTER_TOOLKIT_EXPORT_TO_CLUSTER_DIRECTOR"
	// CLUSTER_DIRECTOR_STATUS records the outcome of the Cluster Director
	// lifecycle hook (exported, updated, deleted, shrunk, skipped, failed, or "").
	// Warned failures on `destroy` and implicit-default `deploy` record "failed"
	// while EXIT_CODE stays "0" and ERROR_TYPE stays "".
	CLUSTER_DIRECTOR_STATUS = "CLUSTER_TOOLKIT_CLUSTER_DIRECTOR_STATUS"
	EXPLAIN_TARGET          = "CLUSTER_TOOLKIT_EXPLAIN_TARGET"
	IS_TEST_DATA            = "CLUSTER_TOOLKIT_IS_TEST_DATA"
	EXIT_CODE               = "CLUSTER_TOOLKIT_EXIT_CODE"
	ERROR_TYPE              = "CLUSTER_TOOLKIT_ERROR_TYPE"
)
