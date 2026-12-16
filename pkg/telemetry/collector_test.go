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

package telemetry

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/modulewriter"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/zclconf/go-cty/cty"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestNewCollector(t *testing.T) {
	cmd := &cobra.Command{Use: "test"}
	// Passing nil for args prevents getBlueprint from attempting to read a file
	c := NewCollector(cmd, nil, SOURCE)

	if c == nil {
		t.Fatal("Expected NewCollector to return a valid Collector, got nil")
	}
	if c.eventCmd != cmd {
		t.Errorf("Expected eventCmd to be %v, got %v", cmd, c.eventCmd)
	}
	if c.metadata == nil {
		t.Error("Expected metadata map to be initialized")
	}
}

// TestCollectMetrics_Extensible uses a table-driven approach.
// Future metrics can be seamlessly verified by adding keys to `expectedKeys`
// and values to `expectedValues`.
func TestCollectMetrics_Extensible(t *testing.T) {
	t.Setenv("GHPC_AI_ASSISTED", "false")
	t.Setenv(testDataEnvVar, "")

	// Define all expected metric keys from types.go
	expectedKeys := []string{
		COMMAND_FLAGS,
		MACHINE_TYPE,
		MACHINE_CATEGORY,
		REGION,
		ZONE,
		STATIC_NODE_COUNTS,
		OS_NAME,
		OS_VERSION,
		TERRAFORM_VERSION,
		INSTALLATION_MODE,
		IS_AI_ASSISTED,
		EXPORT_TO_CLUSTER_DIRECTOR,
		CLUSTER_DIRECTOR_STATUS,
		EXPLAIN_TARGET,
		IS_TEST_DATA,
		EXIT_CODE,
	}

	tests := []struct {
		name             string
		errorCode        int
		err              error
		installationMode string
		setupCmd         func(cmd *cobra.Command) // Hook to configure the command
		setupCollector   func(c *Collector)       // Hook to mock internal collector state
		expectedValues   map[string]string
	}{
		{
			name:             "Success exit code",
			errorCode:        0,
			err:              nil,
			installationMode: SOURCE,
			setupCmd: func(cmd *cobra.Command) {
				// Define dummy flags for the mock command
				cmd.Flags().Bool("force", false, "Force execution")
				cmd.Flags().String("project", "", "GCP Project")

				// Simulate the user providing these flags at runtime
				_ = cmd.Flags().Set("force", "true")
				_ = cmd.Flags().Set("project", "test-project")
			},
			setupCollector: func(c *Collector) {
				// Mock the blueprint variables and modules
				c.blueprint = config.Blueprint{
					Vars: config.NewDict(map[string]cty.Value{
						"region": cty.StringVal("us-central1"),
						"zone":   cty.StringVal("us-central1-a"),
					}),
					Groups: []config.Group{
						{
							Name: config.GroupName("primary"),
							Modules: []config.Module{
								{
									ID:     config.ModuleID("compute_pool"),
									Source: "modules/compute/vm-instance",
									Settings: config.NewDict(map[string]cty.Value{
										"machine_type":   cty.StringVal("c2-standard-8"),
										"instance_count": cty.NumberIntVal(1),
									}),
								},
							},
						},
					},
				}
			},
			expectedValues: map[string]string{
				IS_TEST_DATA:       "false",
				EXIT_CODE:          "0",
				COMMAND_FLAGS:      "force,project",
				REGION:             "us-central1",
				ZONE:               "us-central1-a",
				MACHINE_TYPE:       "c2-standard-8",
				MACHINE_CATEGORY:   "c2-standard-8:CPU",
				STATIC_NODE_COUNTS: "c2-standard-8:1",
				OS_NAME:            getOSName(),           // Dynamically expect the current OS name
				OS_VERSION:         getOSVersion(),        // Dynamically expect the current OS version
				TERRAFORM_VERSION:  getTerraformVersion(), // Dynamically expect the current Terraform version
				INSTALLATION_MODE:  SOURCE,
			},
		},
		{
			name:             "Failure exit code with missing region, zone, and machine type",
			errorCode:        1,
			err:              nil,
			installationMode: BINARY,
			setupCmd: func(cmd *cobra.Command) {
				// No flags set
			},
			setupCollector: func(c *Collector) {
				// Blueprint with empty vars
				c.blueprint = config.Blueprint{
					Vars:   config.NewDict(map[string]cty.Value{}),
					Groups: []config.Group{},
				}
			},
			expectedValues: map[string]string{
				IS_TEST_DATA:       "false",
				EXIT_CODE:          "1",
				COMMAND_FLAGS:      "",
				REGION:             "",
				ZONE:               "",
				OS_NAME:            getOSName(),           // Verify OS info is still collected on failure
				OS_VERSION:         getOSVersion(),        // Verify OS info is still collected on failure
				TERRAFORM_VERSION:  getTerraformVersion(), // Verify Terraform version is still collected on failure
				MACHINE_TYPE:       "",                    // Verify empty machine type when no matching modules exist
				MACHINE_CATEGORY:   "",
				STATIC_NODE_COUNTS: "",
				INSTALLATION_MODE:  BINARY,
			},
		},
		{
			name:             "Failure exit code with error",
			errorCode:        1,
			err:              errors.New("permission denied error"),
			installationMode: SOURCE,
			setupCmd: func(cmd *cobra.Command) {
			},
			setupCollector: func(c *Collector) {
				c.blueprint = config.Blueprint{
					Vars:   config.NewDict(map[string]cty.Value{}),
					Groups: []config.Group{},
				}
			},
			expectedValues: map[string]string{
				EXIT_CODE:  "1",
				ERROR_TYPE: ErrTypePermissionDenied,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := &cobra.Command{Use: "mock"}

			// Execute the setup function to apply flags to the command
			if tt.setupCmd != nil {
				tt.setupCmd(cmd)
			}

			// Initialize the collector
			c := NewCollector(cmd, []string{}, tt.installationMode)

			// Execute the setup function to apply the blueprint state to the collector
			if tt.setupCollector != nil {
				tt.setupCollector(c)
			}

			// Run the method being tested
			c.CollectMetrics(tt.errorCode, tt.err)

			// Assert that all expected keys are populated in the metadata
			for _, key := range expectedKeys {
				if _, exists := c.metadata[key]; !exists {
					t.Errorf("Expected key %q missing from metadata", key)
				}
			}

			// Assert that the specifically expected values match
			for key, expectedVal := range tt.expectedValues {
				if actualVal, exists := c.metadata[key]; !exists || actualVal != expectedVal {
					t.Errorf("For key %q, expected value %q, got %q", key, expectedVal, actualVal)
				}
			}
		})
	}
}

func TestGetBlueprint(t *testing.T) {
	// Create a temporary directory for test files
	tmpDir := t.TempDir()

	// 1. Create a dummy base blueprint
	bpPath := filepath.Join(tmpDir, "blueprint.yaml")
	bpContent := []byte(`
blueprint_name: test-blueprint
vars:
  project_id: default-project
  region: us-central1
`)
	_ = os.WriteFile(bpPath, bpContent, 0644)

	// 2. Create a dummy deployment file for override testing
	depFile := filepath.Join(tmpDir, "deployment.yaml")
	depContent := []byte(`
vars:
  project_id: deployment-file-project
`)
	_ = os.WriteFile(depFile, depContent, 0644)

	// 3. Create a dummy deployment directory with an artifacts folder
	deployDir := filepath.Join(tmpDir, "my-deployment")
	artifactsDir := modulewriter.ArtifactsDir(deployDir)
	_ = os.MkdirAll(artifactsDir, 0755)
	expandedBpPath := filepath.Join(artifactsDir, "expanded_blueprint.yaml")
	expandedBpContent := []byte(`
blueprint_name: expanded-test-blueprint
vars:
  project_id: artifacts-project
`)
	_ = os.WriteFile(expandedBpPath, expandedBpContent, 0644)

	tests := []struct {
		name          string
		args          []string
		setupCmd      func() *cobra.Command
		expectIsEmpty bool
		expectedName  string
		expectedVars  map[string]string // Key to expected variable value
	}{
		{
			name:          "No arguments",
			args:          []string{},
			setupCmd:      func() *cobra.Command { return &cobra.Command{} },
			expectIsEmpty: true,
		},
		{
			name:         "Basic blueprint file",
			args:         []string{bpPath},
			setupCmd:     func() *cobra.Command { return &cobra.Command{} },
			expectedName: "test-blueprint",
			expectedVars: map[string]string{"project_id": "default-project"},
		},
		{
			name:         "Deployment directory",
			args:         []string{deployDir},
			setupCmd:     func() *cobra.Command { return &cobra.Command{} },
			expectedName: "expanded-test-blueprint",
			expectedVars: map[string]string{"project_id": "artifacts-project"},
		},
		{
			name: "With deployment-file override",
			args: []string{bpPath},
			setupCmd: func() *cobra.Command {
				cmd := &cobra.Command{}
				cmd.Flags().String("deployment-file", depFile, "")
				return cmd
			},
			expectedName: "test-blueprint",
			expectedVars: map[string]string{"project_id": "deployment-file-project"},
		},
		{
			name: "With vars flag override",
			args: []string{bpPath},
			setupCmd: func() *cobra.Command {
				cmd := &cobra.Command{}
				cmd.Flags().StringSlice("vars", []string{"project_id=cli-project", "zone=us-east1-a"}, "")
				return cmd
			},
			expectedName: "test-blueprint",
			expectedVars: map[string]string{
				"project_id": "cli-project",
				"zone":       "us-east1-a",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cmd := tc.setupCmd()
			bp := getBlueprint(cmd, tc.args)

			if tc.expectIsEmpty {
				// Assert that the returned Blueprint is effectively empty
				if bp.BlueprintName != "" || len(bp.Groups) > 0 {
					t.Errorf("Expected an empty blueprint, but got: %+v", bp)
				}
			} else {
				// Assert that the returned Blueprint parsed the correct file
				if bp.BlueprintName != tc.expectedName {
					t.Errorf("Expected BlueprintName %q, got %q", tc.expectedName, bp.BlueprintName)
				}

				// Assert that variables were properly overridden/merged
				for k, expectedVal := range tc.expectedVars {
					if !bp.Vars.Has(k) {
						t.Errorf("Expected variable %q to exist, but it was missing", k)
						continue
					}

					// Evaluate the variable to safely extract its string value
					val := bp.Vars.Get(k)
					unmarked, _ := val.Unmark()
					if unmarked.AsString() != expectedVal {
						t.Errorf("Expected variable %q to be %q, got %q", k, expectedVal, unmarked.AsString())
					}
				}
			}
		})
	}
}

func TestBuildConcordEvent(t *testing.T) {
	rootCmd := &cobra.Command{Use: "gcluster"}
	childCmd := &cobra.Command{Use: "deploy"}
	rootCmd.AddCommand(childCmd)

	c := NewCollector(childCmd, nil, SOURCE)
	c.CollectMetrics(0, nil)

	event := c.BuildConcordEvent()

	if event.ConsoleType != CLUSTER_TOOLKIT {
		t.Errorf("BuildConcordEvent() ConsoleType = %v, want %v", event.ConsoleType, CLUSTER_TOOLKIT)
	}
	if event.EventType != "gclusterCLI" {
		t.Errorf("BuildConcordEvent() EventType = %v, want gclusterCLI", event.EventType)
	}
	if event.EventName != "deploy" {
		t.Errorf("BuildConcordEvent() EventName = %v, want deploy", event.EventName)
	}
	if event.LatencyMs < 0 {
		t.Errorf("BuildConcordEvent() LatencyMs = %v, want >= 0", event.LatencyMs)
	}
	if event.ReleaseVersion == "" {
		t.Error("BuildConcordEvent() ReleaseVersion is empty")
	}

	// Verify metadata KV pairs mapping
	foundExitCode := false
	for _, meta := range event.EventMetadata {
		if meta["key"] == EXIT_CODE && meta["value"] == "0" {
			foundExitCode = true
			break
		}
	}

	if !foundExitCode {
		t.Errorf("BuildConcordEvent() EventMetadata did not properly translate metadata key-value pairs")
	}
}

func TestGetCommandName(t *testing.T) {
	tests := []struct {
		name     string
		cmdSetup func() *cobra.Command
		want     string
	}{
		{
			name: "Empty path",
			cmdSetup: func() *cobra.Command {
				return &cobra.Command{}
			},
			want: "",
		},
		{
			name: "Root command",
			cmdSetup: func() *cobra.Command {
				return &cobra.Command{Use: "gcluster"}
			},
			want: "gcluster",
		},
		{
			name: "Subcommand",
			cmdSetup: func() *cobra.Command {
				root := &cobra.Command{Use: "gcluster"}
				sub := &cobra.Command{Use: "job"}
				root.AddCommand(sub)
				return sub
			},
			want: "job",
		},
		{
			name: "Nested subcommand",
			cmdSetup: func() *cobra.Command {
				root := &cobra.Command{Use: "gcluster"}
				sub := &cobra.Command{Use: "job"}
				subsub := &cobra.Command{Use: "cancel"}
				root.AddCommand(sub)
				sub.AddCommand(subsub)
				return subsub
			},
			want: "job cancel",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := tt.cmdSetup()
			if got := getCommandName(cmd); got != tt.want {
				t.Errorf("getCommandName() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGetReleaseVersion(t *testing.T) {
	if got := getReleaseVersion(); got == "" {
		t.Errorf("getReleaseVersion() returned an empty string, expected toolkit version")
	}
}

func TestGetIsTestData(t *testing.T) {
	tests := []struct {
		name      string
		projectID string
		envVal    string
		want      string
	}{
		{
			name:      "dev project",
			projectID: "hpc-toolkit-dev",
			want:      "true",
		},
		{
			name:      "dev-2 project",
			projectID: "hpc-toolkit-dev-2",
			want:      "true",
		},
		{
			name:      "prod project",
			projectID: "some-other-project",
			want:      "false",
		},
		{
			name:      "empty project",
			projectID: "",
			want:      "false",
		},
		{
			name:      "GHPC_TEST_DATA=true marks empty project as test data",
			projectID: "",
			envVal:    "true",
			want:      "true",
		},
		{
			name:      "GHPC_TEST_DATA=1 marks non-test project as test data",
			projectID: "some-other-project",
			envVal:    "1",
			want:      "true",
		},
		{
			name:      "GHPC_TEST_DATA=false leaves non-test project as non-test",
			projectID: "some-other-project",
			envVal:    "false",
			want:      "false",
		},
		{
			name:      "GHPC_TEST_DATA=0 leaves empty project as non-test",
			projectID: "",
			envVal:    "0",
			want:      "false",
		},
		{
			name:      "GHPC_TEST_DATA=off leaves empty project as non-test",
			projectID: "",
			envVal:    "off",
			want:      "false",
		},
		{
			name:      "GHPC_TEST_DATA=no leaves empty project as non-test",
			projectID: "",
			envVal:    "no",
			want:      "false",
		},
		{
			name:      "GHPC_TEST_DATA=disable leaves empty project as non-test",
			projectID: "",
			envVal:    "disable",
			want:      "false",
		},
		{
			name:      "GHPC_TEST_DATA=false does not hide known test project",
			projectID: "hpc-toolkit-dev",
			envVal:    "false",
			want:      "true",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(testDataEnvVar, tt.envVal)
			if got := getIsTestData(tt.projectID); got != tt.want {
				t.Errorf("getIsTestData() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCollectMetrics_TestDataEnvMarksProjectlessCommand(t *testing.T) {
	isolateTelemetryTestEnv(t)
	t.Setenv("GHPC_AI_ASSISTED", "false")
	t.Setenv(testDataEnvVar, "true")

	cmd := &cobra.Command{Use: "explain"}
	c := NewCollector(cmd, []string{"slurm"}, SOURCE)
	c.CollectMetrics(0, nil)

	if got, _ := c.GetMetadata(IS_TEST_DATA); got != "true" {
		t.Errorf("IS_TEST_DATA = %q, want %q", got, "true")
	}
}

func TestGetLatencyMs(t *testing.T) {
	// Set the start time to 50ms in the past to test positive latency
	eventStartTime := time.Now().Add(-50 * time.Millisecond)
	latency := getLatencyMs(eventStartTime)

	if latency < 50 {
		t.Errorf("getLatencyMs() expected >= 50ms, got %d ms", latency)
	}
}

func TestGetClientInstallId(t *testing.T) {
	// Mock the ID generator to always return the dummy value
	originalGen := config.GenerateUniqueIDFunc
	config.GenerateUniqueIDFunc = func() string {
		return "a1b2c3d4e5f6"
	}
	// Ensure it gets restored after the test finishes
	defer func() { config.GenerateUniqueIDFunc = originalGen }()

	tests := []struct {
		name       string
		mockConfig func(configPath string)
		want       string
	}{
		{
			name: "returns valid client install id when set in config",
			mockConfig: func(configPath string) {
				// Mocks the case where the CLI has already bootstrapped the config
				// and saved a persistent user_id.
				content := `{"user_id": "a1b2c3d4e5f6"}`
				_ = os.MkdirAll(filepath.Dir(configPath), 0755)
				_ = os.WriteFile(configPath, []byte(content), 0644)
			},
			want: "a1b2c3d4e5f6",
		},
		{
			name: "recreates and returns client install id when it is explicitly set to empty string",
			mockConfig: func(configPath string) {
				// Mocks the case where the config has been corrupted or emptied
				content := `{"user_id": ""}`
				_ = os.MkdirAll(filepath.Dir(configPath), 0755)
				_ = os.WriteFile(configPath, []byte(content), 0644)
			},
			want: "a1b2c3d4e5f6",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Set up a clean temporary directory for the config to avoid polluting the host
			tempDir := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", tempDir) // Linux
			t.Setenv("HOME", tempDir)            // macOS / Linux fallback
			t.Setenv("AppData", tempDir)         // Windows
			t.Setenv("LocalAppData", tempDir)    // Windows fallback

			configPath := filepath.Join(tempDir, "cluster-toolkit", "telemetry_config.json")

			// Apply the mocked configuration file for this specific test case
			tt.mockConfig(configPath)

			// Initialize the config to load the mocked JSON file into the new globalUserConfig state
			err := config.InitUserConfig()
			if err != nil {
				t.Fatalf("Failed to initialize user config in test: %v", err)
			}

			// Act
			got := getClientInstallId()

			// Assert
			if got != tt.want {
				t.Errorf("getClientInstallId() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGetCmdFlags(t *testing.T) {
	tests := []struct {
		name     string
		setupCmd func(cmd *cobra.Command)
		expected string
	}{
		{
			name: "No flags set",
			setupCmd: func(cmd *cobra.Command) {
				// Define a flag but do not set it
				cmd.Flags().Bool("force", false, "Force execution")
			},
			expected: "",
		},
		{
			name: "Single flag set",
			setupCmd: func(cmd *cobra.Command) {
				cmd.Flags().Bool("force", false, "Force execution")

				// Simulate user passing --force
				_ = cmd.Flags().Set("force", "true")
			},
			expected: "force",
		},
		{
			name: "Multiple flags set",
			setupCmd: func(cmd *cobra.Command) {
				cmd.Flags().Bool("force", false, "Force execution")
				cmd.Flags().String("project", "", "GCP Project")
				cmd.Flags().Int("retries", 3, "Number of retries")

				// Simulate user passing --force and --project
				_ = cmd.Flags().Set("force", "true")
				_ = cmd.Flags().Set("project", "test-project")
				// Leave "retries" unset to ensure it isn't collected
			},
			// pflag typically stores flags in alphabetical order, but adjust if your function sorts them differently
			expected: "force,project",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := &cobra.Command{Use: "mock"}

			if tt.setupCmd != nil {
				tt.setupCmd(cmd)
			}

			actual := getCmdFlags(cmd)

			if actual != tt.expected {
				t.Errorf("getCmdFlags() = %q, want %q", actual, tt.expected)
			}
		})
	}
}

// TestGetStorageType verifies that storage types are correctly extracted from the blueprint.
func TestGetStorageType(t *testing.T) {
	tests := []struct {
		name string
		bp   config.Blueprint
		want string
	}{
		{
			name: "Extracts explicit disk_type",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID: config.ModuleID("compute_node"),
								Settings: config.NewDict(map[string]cty.Value{
									"disk_type": cty.StringVal("pd-ssd"),
								}),
							},
						},
					},
				},
			},
			want: "pd-ssd",
		},
		{
			name: "Extracts standalone Netapp Volume source",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID:     config.ModuleID("netapp-vol"),
								Source: "modules/file-system/netapp-volume",
							},
						},
					},
				},
			},
			want: "netapp",
		},
		{
			name: "Extracts multiple standalone file-system modules sorted",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID:     config.ModuleID("ps"),
								Source: "modules/file-system/parallelstore",
							},
							{
								ID:     config.ModuleID("lustre"),
								Source: "modules/file-system/managed-lustre",
							},
						},
					},
				},
			},
			want: "managed-lustre,parallelstore",
		},
		{
			name: "Extracts standalone Managed Lustre source",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID:     config.ModuleID("fast-lustre"),
								Source: "modules/file-system/managed-lustre",
							},
						},
					},
				},
			},
			want: "managed-lustre",
		},
		{
			name: "Extracts standalone Parallelstore source",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID:     config.ModuleID("fast-ps"),
								Source: "modules/file-system/parallelstore",
							},
						},
					},
				},
			},
			want: "parallelstore",
		},
		{
			name: "Extracts Netapp service_level explicitly",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID:     config.ModuleID("netapp-pool"),
								Source: "modules/file-system/netapp-storage-pool",
								Settings: config.NewDict(map[string]cty.Value{
									"service_level": cty.StringVal("EXTREME"),
								}),
							},
						},
					},
				},
			},
			want: "netapp-extreme",
		},
		{
			name: "Extracts Netapp service_level default",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID:     config.ModuleID("netapp-pool-def"),
								Source: "../../modules/file-system/netapp-storage-pool",
							},
						},
					},
				},
			},
			want: "netapp-premium", // standard default from variables.tf
		},
		{
			name: "Extracts storage_type from gke-storage explicitly",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID:     config.ModuleID("gke-stor"),
								Source: "../../modules/file-system/gke-storage",
								Settings: config.NewDict(map[string]cty.Value{
									"storage_type": cty.StringVal("hyperdisk-extreme"),
								}),
							},
						},
					},
				},
			},
			want: "hyperdisk-extreme",
		},
		{
			name: "Extracts storage_class from GCS bucket",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID: config.ModuleID("bucket"),
								Settings: config.NewDict(map[string]cty.Value{
									"storage_class": cty.StringVal("STANDARD"),
								}),
							},
						},
					},
				},
			},
			want: "gcs-standard",
		},
		{
			name: "Extracts filestore_tier from Filestore",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID: config.ModuleID("filestore"),
								Settings: config.NewDict(map[string]cty.Value{
									"filestore_tier": cty.StringVal("BASIC_HDD"),
								}),
							},
						},
					},
				},
			},
			want: "filestore-basic_hdd",
		},
		{
			name: "Extracts database tier/edition from Redis and Spanner",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID:     config.ModuleID("redis"),
								Source: "modules/database/redis",
								Settings: config.NewDict(map[string]cty.Value{
									"tier": cty.StringVal("BASIC"),
								}),
							},
							{
								ID:     config.ModuleID("spanner"),
								Source: "modules/database/spanner",
								Settings: config.NewDict(map[string]cty.Value{
									"edition": cty.StringVal("ENTERPRISE"),
								}),
							},
						},
					},
				},
			},
			want: "redis-basic,spanner-enterprise",
		},
		{
			name: "Extracts database tier/edition defaults for Redis and Spanner",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID:     config.ModuleID("redis-def"),
								Source: "../../modules/database/redis",
							},
							{
								ID:     config.ModuleID("spanner-def"),
								Source: "../../modules/database/spanner",
							},
						},
					},
				},
			},
			want: "redis-basic,spanner-standard",
		},
		{
			name: "Extracts Netapp service_level explicitly with trimmed whitespace",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID:     config.ModuleID("netapp-pool"),
								Source: "modules/file-system/netapp-storage-pool",
								Settings: config.NewDict(map[string]cty.Value{
									"service_level": cty.StringVal("  extreme  "),
								}),
							},
						},
					},
				},
			},
			want: "netapp-extreme",
		},
		{
			name: "Extracts fs_type from network_storage",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID: config.ModuleID("storage_node"),
								Settings: config.NewDict(map[string]cty.Value{
									"network_storage": cty.ListVal([]cty.Value{
										cty.ObjectVal(map[string]cty.Value{
											"fs_type": cty.StringVal("nfs"),
										}),
									}),
								}),
							},
						},
					},
				},
			},
			want: "nfs",
		},
		{
			name: "Extracts multiple storage options without duplicates properly sorted",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID: config.ModuleID("compute_node"),
								Settings: config.NewDict(map[string]cty.Value{
									"disk_type": cty.StringVal("pd-balanced"),
									"network_storage": cty.ListVal([]cty.Value{
										cty.ObjectVal(map[string]cty.Value{
											"fs_type": cty.StringVal("lustre"),
										}),
									}),
								}),
							},
							{
								ID: config.ModuleID("compute_node_2"),
								Settings: config.NewDict(map[string]cty.Value{
									"system_node_pool_disk_type": cty.StringVal("pd-standard"),
									"local_ssd_count_nvme":       cty.NumberIntVal(2),
								}),
							},
						},
					},
				},
			},
			want: "local-ssd,lustre,pd-balanced,pd-standard",
		},
		{
			name: "Extracts fs_type from nodeset inline items for Slurm V6",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID: config.ModuleID("slurm_controller"),
								Settings: config.NewDict(map[string]cty.Value{
									"nodeset": cty.ListVal([]cty.Value{
										cty.ObjectVal(map[string]cty.Value{
											"disk_type": cty.StringVal("pd-extreme"),
											"network_storage": cty.ListVal([]cty.Value{
												cty.ObjectVal(map[string]cty.Value{
													"fs_type": cty.StringVal("gcsfuse"),
												}),
											}),
											"additional_disks": cty.ListVal([]cty.Value{
												cty.ObjectVal(map[string]cty.Value{
													"disk_type": cty.StringVal("pd-ssd"),
												}),
											}),
										}),
									}),
								}),
							},
						},
					},
				},
			},
			want: "gcsfuse,pd-extreme,pd-ssd",
		},
		{
			name: "Extracts from controller_state_disk object",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID: config.ModuleID("slurm-controller"),
								Settings: config.NewDict(map[string]cty.Value{
									"controller_state_disk": cty.ObjectVal(map[string]cty.Value{
										"type": cty.StringVal("pd-standard"),
									}),
								}),
							},
						},
					},
				},
			},
			want: "pd-standard",
		},
		{
			name: "Returns empty when no storage settings are defined",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID: config.ModuleID("empty_module"),
								Settings: config.NewDict(map[string]cty.Value{
									"some_other_setting": cty.StringVal("value"),
								}),
							},
						},
					},
				},
			},
			want: "",
		},
		{
			name: "Handles string casing, trims whitespace, and deduplicates identical underlying storage types",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID: config.ModuleID("node1"),
								Settings: config.NewDict(map[string]cty.Value{
									"disk_type": cty.StringVal(" pd-ssd  "),
								}),
							},
							{
								ID: config.ModuleID("node2"),
								Settings: config.NewDict(map[string]cty.Value{
									"disk_type":     cty.StringVal("PD-SSD"),
									"storage_class": cty.StringVal(" sTandard"),
								}),
							},
							{
								ID: config.ModuleID("node3"),
								Settings: config.NewDict(map[string]cty.Value{
									"storage_class": cty.StringVal("STANDARD"),
								}),
							},
						},
					},
				},
			},
			want: "gcs-standard,pd-ssd",
		},
		{
			name: "Ignores null values in primary attributes",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID: config.ModuleID("node_with_null"),
								Settings: config.NewDict(map[string]cty.Value{
									"disk_type":     cty.NullVal(cty.String),
									"storage_class": cty.NullVal(cty.String),
									"lustre":        cty.NullVal(cty.Bool),
								}),
							},
						},
					},
				},
			},
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := getStorageType(tt.bp)
			if got != tt.want {
				t.Errorf("getStorageType() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestGetMachineType verifies that machine types are correctly extracted from the blueprint.
func TestGetMachineType(t *testing.T) {
	tests := []struct {
		name string
		bp   config.Blueprint
		want string
	}{
		{
			name: "Extracts explicit machine_type",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID: config.ModuleID("compute_node"),
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type": cty.StringVal("c2-standard-8"),
								}),
							},
						},
					},
				},
			},
			want: "c2-standard-8",
		},
		{
			name: "Extracts explicit node_type (TPU)",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID: config.ModuleID("tpu_node"),
								Settings: config.NewDict(map[string]cty.Value{
									"node_type": cty.StringVal("v4-8"),
								}),
							},
						},
					},
				},
			},
			want: "v4-8",
		},
		{
			name: "Extracts explicit system_node_pool_machine_type (GKE)",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID: config.ModuleID("gke_cluster"),
								Settings: config.NewDict(map[string]cty.Value{
									"system_node_pool_machine_type": cty.StringVal("n2d-standard-16"),
								}),
							},
						},
					},
				},
			},
			want: "n2d-standard-16",
		},
		{
			name: "Extracts default machine_type when omitted from blueprint",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID: config.ModuleID("controller_node"),
								// The real embedded controller module has a default `machine_type: "c2-standard-4"`
								Source: "../../community/modules/scheduler/schedmd-slurm-gcp-v6-controller",
								Kind:   config.TerraformKind,
							},
						},
					},
				},
			},
			want: "c2-standard-4",
		},
		{
			name: "Deduplicates matching machine types across modules",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID: config.ModuleID("node1"),
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type": cty.StringVal("c2-standard-8"),
								}),
							},
							{
								ID: config.ModuleID("node2"),
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type": cty.StringVal("c2-standard-8"),
								}),
							},
							{
								ID: config.ModuleID("node3_tpu"),
								Settings: config.NewDict(map[string]cty.Value{
									"node_type": cty.StringVal("c2-standard-8"),
								}),
							},
						},
					},
				},
			},
			want: "c2-standard-8",
		},
		{
			name: "Returns empty string if no types are found",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID:     config.ModuleID("vpc"),
								Source: "../../modules/network/vpc",
								Kind:   config.TerraformKind,
								Settings: config.NewDict(map[string]cty.Value{
									"some_other_setting": cty.StringVal("c2-standard-8"),
								}),
							},
						},
					},
				},
			},
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := getMachineType(tc.bp)
			if got != tc.want {
				t.Errorf("getMachineType() = %q; want %q", got, tc.want)
			}
		})
	}
}

// TestGetOSName verifies that the operating system name correctly matches the runtime GOOS.
func TestGetOSName(t *testing.T) {
	expected := runtime.GOOS
	actual := getOSName()

	if actual != expected {
		t.Errorf("getOSName() = %q, want %q", actual, expected)
	}
}

// TestOSSpecificVersionMethods verifies graceful failure when running
// OS-specific version methods on the wrong OS.
func TestOSSpecificVersionMethods(t *testing.T) {
	linuxVer := getLinuxVersion()
	macVer := getMacVersion()
	winVer := getWindowsVersion()

	if runtime.GOOS != "linux" && linuxVer != "Linux (unknown version)" {
		// Note: On rare occasions (like WSL or specific Mac setups), /etc/os-release
		// might exist, so we use Logf instead of Errorf to avoid flaky tests.
		t.Logf("Unexpected linux version string on %s: %s", runtime.GOOS, linuxVer)
	}

	if runtime.GOOS != "darwin" && macVer != "Darwin (unknown version)" {
		t.Errorf("getMacVersion() = %q on %s, want empty string", macVer, runtime.GOOS)
	}

	if runtime.GOOS != "windows" && winVer != "Windows (unknown version)" {
		t.Errorf("getWindowsVersion() = %q on %s, want empty string", winVer, runtime.GOOS)
	}
}

// TestGetOSVersionDelegation ensures getOSVersion() correctly delegates
// to the right OS-specific method based on runtime.GOOS.
func TestGetOSVersionDelegation(t *testing.T) {
	osVer := getOSVersion()

	switch runtime.GOOS {
	case "linux":
		expected := getLinuxVersion()
		if osVer != expected {
			t.Errorf("getOSVersion() = %q, want %q", osVer, expected)
		}
	case "darwin":
		expected := getMacVersion()
		if osVer != expected {
			t.Errorf("getOSVersion() = %q, want %q", osVer, expected)
		}
	case "windows":
		expected := getWindowsVersion()
		if osVer != expected {
			t.Errorf("getOSVersion() = %q, want %q", osVer, expected)
		}
	default:
		if osVer != "" {
			t.Errorf("getOSVersion() = %q on %s, want empty string", osVer, runtime.GOOS)
		}
	}
}

// TestParseOsReleaseField thoroughly unit tests the string parsing logic
// used by getLinuxVersion to read /etc/os-release files.
func TestParseOsReleaseField(t *testing.T) {
	tests := []struct {
		name     string
		line     string
		expected string
	}{
		{
			name:     "With quotes",
			line:     `PRETTY_NAME="Ubuntu 22.04 LTS"`,
			expected: `Ubuntu 22.04 LTS`,
		},
		{
			name:     "Without quotes",
			line:     `VERSION_ID=22.04`,
			expected: `22.04`,
		},
		{
			name:     "No equals sign",
			line:     `INVALID_LINE_FORMAT`,
			expected: ``,
		},
		{
			name:     "Empty value after equals",
			line:     `PRETTY_NAME=`,
			expected: ``,
		},
		{
			name:     "Equals sign in value",
			line:     `PRETTY_NAME="My=Custom=Linux"`,
			expected: `My=Custom=Linux`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual := parseOsReleaseField(tt.line)
			if actual != tt.expected {
				t.Errorf("parseOsReleaseField(%q) = %q, want %q", tt.line, actual, tt.expected)
			}
		})
	}
}

func TestGetTerraformVersion(t *testing.T) {
	// Define the test cases
	testCases := []struct {
		name        string
		mockVersion string
		mockError   error
		expected    string
	}{
		{
			name:        "Success - returns terraform version",
			mockVersion: "1.3.7",
			mockError:   nil,
			expected:    "1.3.7",
		},
		{
			name:        "Failure - returns '' on error",
			mockVersion: "",
			mockError:   fmt.Errorf("executable file not found in $PATH"),
			expected:    "",
		},
	}

	// Save the original function and ensure it gets restored after tests
	originalTfVersionFunc := tfVersionFunc
	defer func() { tfVersionFunc = originalTfVersionFunc }()

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// 1. Inject the mock function for the current test case
			tfVersionFunc = func() (string, error) {
				return tc.mockVersion, tc.mockError
			}

			// 2. Execute the method under test
			actual := getTerraformVersion()

			// 3. Assert the result
			if actual != tc.expected {
				t.Errorf("getTerraformVersion() = %q; want %q", actual, tc.expected)
			}
		})
	}
}

func TestCollectMetrics_SkipsTerraformVersionForJobCommands(t *testing.T) {
	origTfVersion := tfVersionFunc
	t.Cleanup(func() { tfVersionFunc = origTfVersion })

	root := &cobra.Command{Use: "gcluster"}
	jobCmd := &cobra.Command{Use: "job"}
	submitCmd := &cobra.Command{Use: "submit"}
	deployCmd := &cobra.Command{Use: "deploy"}
	jobCmd.AddCommand(submitCmd)
	root.AddCommand(jobCmd, deployCmd)

	for _, tc := range []struct {
		name      string
		cmd       *cobra.Command
		wantCalls int
		wantVer   string
	}{
		{name: "gcluster job skips TfVersion", cmd: jobCmd, wantCalls: 0, wantVer: ""},
		{name: "gcluster job submit skips TfVersion", cmd: submitCmd, wantCalls: 0, wantVer: ""},
		{name: "gcluster deploy collects TfVersion", cmd: deployCmd, wantCalls: 1, wantVer: "1.12.2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			tfVersionFunc = func() (string, error) {
				calls++
				return "1.12.2", nil
			}
			c := NewCollector(tc.cmd, nil, SOURCE)
			c.CollectMetrics(0, nil)
			if calls != tc.wantCalls {
				t.Errorf("tfVersionFunc calls = %d, want %d", calls, tc.wantCalls)
			}
			if got, _ := c.GetMetadata(TERRAFORM_VERSION); got != tc.wantVer {
				t.Errorf("TERRAFORM_VERSION = %q, want %q", got, tc.wantVer)
			}
		})
	}
}

func TestGetIsGke(t *testing.T) {
	tests := []struct {
		name        string
		modulesList []string
		want        string
	}{
		{
			name:        "empty list returns false",
			modulesList: []string{},
			want:        "false",
		},
		{
			name:        "identifies gke-cluster pattern",
			modulesList: []string{"module/network/vpc", "module/gke-cluster/foo"},
			want:        "true",
		},
		{
			name:        "identifies gke-node-pool pattern",
			modulesList: []string{"module/gke-node-pool/bar"},
			want:        "true",
		},
		{
			name:        "returns false when no GKE modules are present",
			modulesList: []string{"module/network/vpc", "module/schedmd-slurm-gcp-v6-controller"},
			want:        "false",
		},
		{
			name:        "handles multiple modules where GKE is present",
			modulesList: []string{"module/network/vpc", "module/gke-cluster/primary", "module/schedmd-slurm-gcp-v6-login"},
			want:        "true",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := getIsGke(tt.modulesList); got != tt.want {
				t.Errorf("getIsGke() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGetIsSlurm(t *testing.T) {
	tests := []struct {
		name        string
		modulesList []string
		want        string
	}{
		{
			name:        "empty list returns false",
			modulesList: []string{},
			want:        "false",
		},
		{
			name:        "identifies schedmd-slurm-gcp pattern",
			modulesList: []string{"module/network/vpc", "module/schedmd-slurm-gcp-v6-controller"},
			want:        "true",
		},
		{
			name:        "returns false when no Slurm modules are present",
			modulesList: []string{"module/network/vpc", "module/gke-cluster/foo"},
			want:        "false",
		},
		{
			name:        "handles multiple modules where Slurm is present",
			modulesList: []string{"module/network/vpc", "module/schedmd-slurm-gcp-v6-login", "module/schedmd-slurm-gcp-v6-compute"},
			want:        "true",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := getIsSlurm(tt.modulesList); got != tt.want {
				t.Errorf("getIsSlurm() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGetIsVmInstance(t *testing.T) {
	tests := []struct {
		name        string
		modulesList []string
		want        string
	}{
		{
			name:        "empty list returns false",
			modulesList: []string{},
			want:        "false",
		},
		{
			name:        "identifies vm-instance pattern",
			modulesList: []string{"module/network/vpc", "module/vm-instance/compute"},
			want:        "true",
		},
		{
			name:        "returns false when no VM instance modules are present",
			modulesList: []string{"module/network/vpc", "module/gke-cluster/foo", "module/schedmd-slurm-gcp-v6-controller"},
			want:        "false",
		},
		{
			name:        "handles multiple modules where VM instance is present",
			modulesList: []string{"module/vm-instance/login", "module/network/vpc"},
			want:        "true",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := getIsVmInstance(tt.modulesList); got != tt.want {
				t.Errorf("getIsVmInstance() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGetModules(t *testing.T) {
	// Save and restore the original transport to not pollute other tests
	originalTransport := http.DefaultTransport
	defer func() { http.DefaultTransport = originalTransport }()

	// Mock JSON response that config.GetPredefinedModules() will parse
	mockJSON := `{
		"tree": [
			{"path": "modules/network/vpc/main.tf", "type": "blob"},
			{"path": "community/modules/compute/mig/main.pkr.hcl", "type": "blob"}
		]
	}`

	tests := []struct {
		name     string
		input    []string
		mockResp *http.Response
		expected string
	}{
		{
			name:  "success: all standard modules",
			input: []string{"modules/network/vpc", "community/modules/compute/mig"},
			mockResp: &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewBufferString(mockJSON)),
			},
			// Expected to keep original paths
			expected: "modules/network/vpc,community/modules/compute/mig",
		},
		{
			name:  "success: mix of standard and custom modules",
			input: []string{"modules/network/vpc", "modules/my-custom-network", "community/modules/compute/mig"},
			mockResp: &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewBufferString(mockJSON)),
			},
			// Expected to sanitize the unknown module
			expected: "modules/network/vpc,Custom,community/modules/compute/mig",
		},
		{
			name:  "success: only custom modules",
			input: []string{"my/custom/module1", "my/custom/module2"},
			mockResp: &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewBufferString(mockJSON)),
			},
			// Expected to sanitize all
			expected: "Custom,Custom",
		},
		{
			name:  "success: empty input",
			input: []string{},
			mockResp: &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewBufferString(mockJSON)),
			},
			expected: "",
		},
		{
			name:  "error: standardModules fetch failed (UNVERIFIED)",
			input: []string{"modules/network/vpc", "my/custom/module"},
			mockResp: &http.Response{
				Status:     "500 Internal Server Error",
				StatusCode: http.StatusInternalServerError,
				Body:       io.NopCloser(bytes.NewBufferString(`{"message": "Internal Server Error"}`)),
			},
			expected: "UNVERIFIED",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Force the OS cache directories to a clean, temporary folder
			// so that cache files don't leak between test cases.
			tempDir := t.TempDir()
			t.Setenv("XDG_CACHE_HOME", tempDir) // Linux
			t.Setenv("HOME", tempDir)           // macOS / Linux fallback
			t.Setenv("LocalAppData", tempDir)   // Windows

			// Inject our HTTP mock response for this test case
			http.DefaultTransport = &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					return tc.mockResp, nil
				},
			}

			result := getModules(tc.input)

			if result != tc.expected {
				t.Errorf("expected %q, got %q", tc.expected, result)
			}
		})
	}
}

func TestGetBlueprintName(t *testing.T) {
	// Save and restore the original transport so we don't pollute other tests
	originalTransport := http.DefaultTransport
	defer func() { http.DefaultTransport = originalTransport }()

	mockTreeJSON := `{
		"tree": [
			{"path": "examples/hpc-slurm.yaml", "type": "blob"}
		]
	}`

	tests := []struct {
		name     string
		input    config.Blueprint
		mockResp *http.Response
		mockYaml string
		expected string
	}{
		{
			name:  "success: identifies standard blueprint name",
			input: config.Blueprint{BlueprintName: "hpc-slurm"},
			mockResp: &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewBufferString(mockTreeJSON)),
			},
			mockYaml: "blueprint_name: hpc-slurm",
			expected: "hpc-slurm",
		},
		{
			name:  "success: sanitizes unrecognized blueprint to Custom",
			input: config.Blueprint{BlueprintName: "my-secret-cluster"},
			mockResp: &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewBufferString(mockTreeJSON)),
			},
			mockYaml: "blueprint_name: hpc-slurm", // The server only knows about "hpc-slurm"
			expected: "Custom",
		},
		{
			name:  "success: empty blueprint name returns early",
			input: config.Blueprint{BlueprintName: ""},
			// Network mock is not needed because the function returns before fetching
			expected: "",
		},
		{
			name:  "error: fetch failure safely falls back to UNVERIFIED",
			input: config.Blueprint{BlueprintName: "hpc-slurm"},
			mockResp: &http.Response{
				StatusCode: http.StatusInternalServerError,
				Body:       io.NopCloser(bytes.NewBufferString(`{"message": "Internal Server Error"}`)),
			},
			expected: "UNVERIFIED",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Force OS Cache Directories to a clean, temporary folder to prevent test leakage
			tempDir := t.TempDir()
			t.Setenv("XDG_CACHE_HOME", tempDir)
			t.Setenv("HOME", tempDir)
			t.Setenv("LocalAppData", tempDir)

			// Set up our mock HTTP routing
			http.DefaultTransport = &mockTransport{
				roundTripFunc: func(req *http.Request) (*http.Response, error) {
					url := req.URL.String()

					// Route 1: GitHub API Tree Request
					if strings.Contains(url, "/git/trees/") {
						// If the test case expects an error (like 500), return it immediately
						if tc.mockResp != nil && tc.mockResp.StatusCode != http.StatusOK {
							return tc.mockResp, nil
						}
						// Otherwise, return the standard successful tree
						return &http.Response{
							StatusCode: http.StatusOK,
							Body:       io.NopCloser(bytes.NewBufferString(mockTreeJSON)),
						}, nil
					}

					// Route 2: Raw GitHub YAML Request
					if strings.Contains(url, "hpc-slurm.yaml") && tc.mockYaml != "" {
						return &http.Response{
							StatusCode: http.StatusOK,
							Body:       io.NopCloser(bytes.NewBufferString(tc.mockYaml)),
						}, nil
					}

					return &http.Response{
						StatusCode: http.StatusNotFound,
						Body:       io.NopCloser(bytes.NewBufferString("404 Not Found")),
					}, nil
				},
			}

			result := getBlueprintName(tc.input)

			if result != tc.expected {
				t.Errorf("expected %q, got %q", tc.expected, result)
			}
		})
	}
}

func TestGetDeploymentFile(t *testing.T) {
	// Save and restore the original transport to not pollute other tests
	originalTransport := http.DefaultTransport
	defer func() { http.DefaultTransport = originalTransport }()

	mockJSON := `{
		"tree": [
			{"path": "examples/hpc-slurm.yaml", "type": "blob"},
			{"path": "community/examples/ml-cluster.yml", "type": "blob"},
			{"path": "examples/machine-learning/a3-highgpu-8g/a3high-slurm-blueprint.yaml", "type": "blob"},
			{"path": "tools/cloud-build/daily-tests/blueprints/ml-gke-e2e.yaml", "type": "blob"}
		]
	}`

	tests := []struct {
		name       string
		flagValue  string
		flagExists bool
		mockResp   *http.Response
		expected   string
	}{
		{
			name:       "success: match machine learning deployment file",
			flagValue:  "examples/machine-learning/a3-highgpu-8g/a3high-slurm-blueprint.yaml",
			flagExists: true,
			mockResp: &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewBufferString(mockJSON)),
			},
			expected: "examples/machine-learning/a3-highgpu-8g/a3high-slurm-blueprint.yaml",
		},
		{
			name:       "success: match cloud build daily test blueprint",
			flagValue:  "tools/cloud-build/daily-tests/blueprints/ml-gke-e2e.yaml",
			flagExists: true,
			mockResp: &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewBufferString(mockJSON)),
			},
			expected: "tools/cloud-build/daily-tests/blueprints/ml-gke-e2e.yaml",
		},
		{
			name:       "success: exact match standard file",
			flagValue:  "community/examples/ml-cluster.yml",
			flagExists: true,
			mockResp: &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewBufferString(mockJSON)),
			},
			expected: "community/examples/ml-cluster.yml",
		},
		{
			name:       "success: custom file",
			flagValue:  "my-custom-cluster.yaml",
			flagExists: true,
			mockResp: &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewBufferString(mockJSON)),
			},
			expected: "Custom",
		},
		{
			name:       "success: custom parent directory",
			flagValue:  "my-directory/examples/hpc-slurm.yaml",
			flagExists: true,
			mockResp: &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewBufferString(mockJSON)),
			},
			expected: "examples/hpc-slurm.yaml",
		},
		{
			name:       "success: windows path normalization",
			flagValue:  ".\\examples\\hpc-slurm.yaml",
			flagExists: true,
			mockResp: &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewBufferString(mockJSON)),
			},
			expected: "examples/hpc-slurm.yaml",
		},
		{
			name:       "success: flag not set",
			flagValue:  "",
			flagExists: false,
			mockResp:   nil,
			expected:   "",
		},
		{
			name:       "success: flag exists but is empty string",
			flagValue:  "",
			flagExists: true,
			mockResp:   nil,
			expected:   "",
		},
		{
			name:       "error: standard files fetch failed",
			flagValue:  "examples/hpc-slurm.yaml",
			flagExists: true,
			mockResp: &http.Response{
				Status:     "500 Internal Server Error",
				StatusCode: http.StatusInternalServerError,
				Body:       io.NopCloser(bytes.NewBufferString(`{"message": "Internal Server Error"}`)),
			},
			expected: "UNVERIFIED",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Force the OS cache directories to a clean, temporary folder
			// so that cache files don't leak between test cases.
			tempDir := t.TempDir()
			t.Setenv("XDG_CACHE_HOME", tempDir)
			t.Setenv("HOME", tempDir)
			t.Setenv("LocalAppData", tempDir)

			if tc.mockResp != nil {
				// Inject our HTTP mock response for this test case
				http.DefaultTransport = &mockTransport{
					roundTripFunc: func(req *http.Request) (*http.Response, error) {
						return tc.mockResp, nil
					},
				}
			}

			// Set up a mock Cobra command
			cmd := &cobra.Command{Use: "test"}
			if tc.flagExists {
				cmd.Flags().String("deployment-file", tc.flagValue, "")
				// Parse to simulate the user passing the flag
				_ = cmd.ParseFlags([]string{"--deployment-file", tc.flagValue})
			}

			result := getDeploymentFile(cmd)

			if result != tc.expected {
				t.Errorf("expected %q, got %q", tc.expected, result)
			}
		})
	}
}

// TestEvaluateIsGoogler covers the core logic of determining Googler status,
// maintaining all 4 original edge cases from the legacy subprocess tests.
func TestEvaluateIsGoogler(t *testing.T) {
	tests := []struct {
		name         string
		setupADC     bool
		adcContent   string
		gcloudOutput string
		gcloudFail   bool
		expected     bool
	}{
		{
			name:       "Failure - External ADC and gcloud fails execution",
			setupADC:   true,
			adcContent: `{"client_email": "external@example.com"}`,
			gcloudFail: true, // Represents a failure when reading gcloud config files
			expected:   false,
		},
		{
			name:         "Failure - External user via gcloud directly (No ADC)",
			setupADC:     false,
			gcloudOutput: "user@example.com",
			gcloudFail:   false,
			expected:     false,
		},
		{
			name:         "Success - Internal user via gcloud directly (No ADC)",
			setupADC:     false,
			gcloudOutput: "user@google.com",
			gcloudFail:   false,
			expected:     true,
		},
		{
			name:         "Success - Fallback to gcloud when ADC is invalid",
			setupADC:     true,
			adcContent:   `{invalid_json}`,
			gcloudOutput: "user@google.com",
			gcloudFail:   false,
			expected:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// 1. Mock ADC file if required
			if tt.setupADC {
				adcPath := filepath.Join(t.TempDir(), "adc.json")
				_ = os.WriteFile(adcPath, []byte(tt.adcContent), 0644)
				t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", adcPath)
			} else {
				t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
			}

			// 2. Mock gcloud config directory via CLOUDSDK_CONFIG
			gcloudDir := t.TempDir()
			t.Setenv("CLOUDSDK_CONFIG", gcloudDir)

			if !tt.gcloudFail {
				activeConfigPath := filepath.Join(gcloudDir, "active_config")
				_ = os.WriteFile(activeConfigPath, []byte("default"), 0644)

				configDir := filepath.Join(gcloudDir, "configurations")
				_ = os.MkdirAll(configDir, 0755)

				configFile := filepath.Join(configDir, "config_default")
				iniContent := "[core]\naccount = " + tt.gcloudOutput + "\n"
				_ = os.WriteFile(configFile, []byte(iniContent), 0644)
			}

			// 3. Evaluate the result
			result := evaluateIsGoogler()
			if result != tt.expected {
				t.Errorf("Expected %v, got %v", tt.expected, result)
			}
		})
	}
}

// TestGetIsGoogler_Cache verifies the wrapper method respects the cached value
// in the global config without re-evaluating.
func TestGetIsGoogler_Cache(t *testing.T) {
	// Setup isolated config environment
	tempDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tempDir) // Linux
	t.Setenv("HOME", tempDir)            // macOS
	t.Setenv("AppData", tempDir)         // Windows

	// Clear environments so evaluateIsGoogler would definitely return false if it ran
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	t.Setenv("CLOUDSDK_CONFIG", t.TempDir())

	// Initialize user config for the test
	err := config.InitUserConfig()
	if err != nil {
		t.Fatalf("InitUserConfig failed: %v", err)
	}

	// 1. Manually set the cache to true
	_ = config.SetIsGoogler(true)

	// 2. Call getIsGoogler; it should return true despite having no valid ADC/gcloud config
	result := getIsGoogler()
	if !result {
		t.Errorf("Expected getIsGoogler to use cached true value")
	}

	// 3. Change cache to false and verify it reflects the update
	_ = config.SetIsGoogler(false)
	result = getIsGoogler()
	if result {
		t.Errorf("Expected getIsGoogler to use cached false value")
	}
}

// TestCheckADCForInternalUser tests the JSON file parsing logic for Application Default Credentials.
func TestCheckADCForInternalUser(t *testing.T) {
	tempDir := t.TempDir()

	createADC := func(content string) string {
		path := filepath.Join(tempDir, "adc.json")
		_ = os.WriteFile(path, []byte(content), 0644)
		return path
	}

	tests := []struct {
		name        string
		content     string
		fileExists  bool
		expected    bool
		expectError bool
	}{
		{
			name:        "Valid internal ADC user",
			content:     `{"client_email": "test-sa@hpc-toolkit-dev.iam.gserviceaccount.com"}`,
			fileExists:  true,
			expected:    true,
			expectError: false,
		},
		{
			name:        "Valid external ADC user",
			content:     `{"client_email": "external@example.com"}`,
			fileExists:  true,
			expected:    false,
			expectError: false,
		},
		{
			name:        "Malformed JSON payload",
			content:     `{invalid}`,
			fileExists:  true,
			expected:    false,
			expectError: true,
		},
		{
			name:        "ADC file missing",
			fileExists:  false,
			expected:    false,
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var path string
			if tt.fileExists {
				path = createADC(tt.content)
			} else {
				path = filepath.Join(tempDir, "non_existent_adc.json")
			}

			got, err := checkADCForInternalUser(path)
			if (err != nil) != tt.expectError {
				t.Errorf("checkADCForInternalUser() error = %v, expectError %v", err, tt.expectError)
				return
			}
			if got != tt.expected {
				t.Errorf("checkADCForInternalUser() = %v, want %v", got, tt.expected)
			}
		})
	}
}

// TestIsInternalEmail tests the allowlisting and domain verification logic.
func TestIsInternalEmail(t *testing.T) {
	tests := []struct {
		email    string
		expected bool
	}{
		// Positive test cases
		{"user@google.com", true},
		{"user@sub.google.com", true},
		{"test-sa@hpc-toolkit-dev.iam.gserviceaccount.com", true},
		{"test-sa@hpc-toolkit-demo.iam.gserviceaccount.com", true},
		{"test-sa@hpc-toolkit-gsc.dev.gserviceaccount.com", true},
		{"508417052821@cloudbuild.gserviceaccount.com", true},
		{"858831239249.foo.@cloudbuild.gserviceaccount.com", true},
		{"266450182917@cloudbuild.gserviceaccount.com", true},
		// Negative test cases
		{"user@example.com", false},
		{"test-sa@other-external-project.iam.gserviceaccount.com", false},
		{"1234567890@cloudbuild.gserviceaccount.com", false},
		{"", false},
	}

	for _, tt := range tests {
		t.Run(tt.email, func(t *testing.T) {
			if got := isInternalEmail(tt.email); got != tt.expected {
				t.Errorf("isInternalEmail(%q) = %v, want %v", tt.email, got, tt.expected)
			}
		})
	}
}

// TestCheckGcloudConfigForInternalUser_Success verifies INI parsing correctly identifies an internal user.
func TestCheckGcloudConfigForInternalUser_Success(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("CLOUDSDK_CONFIG", tempDir)

	// 1. Create active_config file
	activeConfigPath := filepath.Join(tempDir, "active_config")
	_ = os.WriteFile(activeConfigPath, []byte("my_test_config\n"), 0644)

	// 2. Create the configuration file
	configDir := filepath.Join(tempDir, "configurations")
	_ = os.MkdirAll(configDir, 0755)

	configFile := filepath.Join(configDir, "config_my_test_config")
	iniContent := `
[core]
account = testuser@google.com
project = test-project

[compute]
zone = us-central1-a
`
	_ = os.WriteFile(configFile, []byte(iniContent), 0644)

	// 3. Evaluate
	result := checkGcloudConfigForInternalUser()
	if !result {
		t.Errorf("Expected checkGcloudConfigForInternalUser to return true for internal email")
	}
}

// TestCheckGcloudConfigForInternalUser_External verifies INI parsing correctly rejects an external user.
func TestCheckGcloudConfigForInternalUser_External(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("CLOUDSDK_CONFIG", tempDir)

	activeConfigPath := filepath.Join(tempDir, "active_config")
	_ = os.WriteFile(activeConfigPath, []byte("default"), 0644)

	configDir := filepath.Join(tempDir, "configurations")
	_ = os.MkdirAll(configDir, 0755)

	configFile := filepath.Join(configDir, "config_default")
	iniContent := `
[core]
account = externaluser@example.com
`
	_ = os.WriteFile(configFile, []byte(iniContent), 0644)

	result := checkGcloudConfigForInternalUser()
	if result {
		t.Errorf("Expected checkGcloudConfigForInternalUser to return false for external email")
	}
}

// TestCheckGcloudConfigForInternalUser_MissingFiles verifies the function fails gracefully if files don't exist.
func TestCheckGcloudConfigForInternalUser_MissingFiles(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("CLOUDSDK_CONFIG", tempDir) // Empty dir

	result := checkGcloudConfigForInternalUser()
	if result {
		t.Errorf("Expected checkGcloudConfigForInternalUser to return false when config files are missing")
	}
}

func TestGetErrorType(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		expected string
	}{
		{
			name:     "Nil Error",
			err:      nil,
			expected: "",
		},
		{
			name:     "Permission Denied",
			err:      os.ErrPermission,
			expected: ErrTypePermissionDenied,
		},
		{
			name:     "Resource Not Exist",
			err:      os.ErrNotExist,
			expected: ErrTypeResourceNotFound,
		},
		{
			name:     "Context Deadline Exceeded",
			err:      context.DeadlineExceeded,
			expected: ErrTypeTimeout,
		},
		{
			name:     "Context Canceled",
			err:      context.Canceled,
			expected: ErrTypeCanceled,
		},
		{
			name:     "Text Match Validation",
			err:      errors.New("invalid argument provided"),
			expected: ErrTypeValidation,
		},
		{
			name:     "Text Match Network",
			err:      errors.New("failed to dial tcp: connection refused"),
			expected: ErrTypeNetwork,
		},
		{
			name:     "Text Match Permission",
			err:      errors.New("server responded with 403 forbidden"),
			expected: ErrTypePermissionDenied,
		},
		{
			name:     "Text Match Not Found",
			err:      errors.New("resource not found"),
			expected: ErrTypeResourceNotFound,
		},
		{
			name:     "Unknown Error",
			err:      errors.New("something went entirely wrong"),
			expected: ErrTypeUnknown,
		},
		{
			name:     "Text Match Quota",
			err:      errors.New("google api error: quota exceeded for c2-standard-8"),
			expected: ErrTypeQuotaExceeded,
		},
		{
			name:     "Text Match Auth",
			err:      errors.New("unauthorized request to remote server"),
			expected: ErrTypeAuthentication,
		},
		{
			name:     "Text Match Provisioning",
			err:      errors.New("deployment failed to finish"),
			expected: ErrTypeProvisioning,
		},
		{
			name:     "Text Match Stockout",
			err:      errors.New("A c2-standard-60 VM instance is currently unavailable"),
			expected: ErrTypeStockout,
		},
		{
			name:     "Text Match APIDisabled",
			err:      errors.New("Cloud Filestore API has not been used in project 12345 before or it is disabled."),
			expected: ErrTypeAPIDisabled,
		},
		{
			name:     "Text Match ResourceAlreadyExists",
			err:      errors.New("googleapi: Error 409: Resource already exists"),
			expected: ErrTypeResourceExists,
		},
		{
			name:     "Capitalization Test",
			err:      errors.New("PERMISSION DENIED TO ACCESS THIS RESOURCE"),
			expected: ErrTypePermissionDenied,
		},
		{
			name:     "Extra Substring Match",
			err:      errors.New("accelerator_topology must be divisible by number of gpus in machine"),
			expected: ErrTypeA4XTopologyIssue,
		},
		{
			name:     "Extra Regex Match",
			err:      errors.New("container \"my-job-container\" in pod \"my-job-someid\" is waiting to start: trying and failing to pull image"),
			expected: ErrTypeServerError,
		},
		{
			name:     "Extra Multi Substring Match",
			err:      errors.New("failed with error: mkdir: cannot create directory /run/enroot : Permission denied"),
			expected: ErrTypeEnrootPermissionDenied,
		},
		{
			name:     "Rate Limit Match",
			err:      errors.New("Quota exceeded for quota metric 'Requests to public APIs' and limit 'Requests to public APIs per minute per user' of service 'file.googleapis.com'"),
			expected: ErrTypeFilestoreApiRateLimit,
		},
		{
			name:     "Spot Instance Not Found",
			err:      errors.New("gcloud.compute.instances.update) HTTPError 404: The resource being requested"),
			expected: ErrTypeGkeSpotInstanceNotFound,
		},
		{
			name:     "Cluster Already Has Operation",
			err:      errors.New("Cluster is running incompatible operation while executing"),
			expected: ErrTypeClusterAlreadyHasOperation,
		},
		{
			name:     "Validator Failed Match",
			err:      errors.New("validator \"test_reservation_exists\" failed because it was not found in any zone of project"),
			expected: ErrTypeValidatorReservationNotFound,
		},
		{
			name:     "Extra Regex Subnet overlapping",
			err:      errors.New("Error waiting to create Instance: Error waiting for Creating Instance: Error code 3, message: The request was invalid: Server subnetwork IP range [\"172.17.167.0/26\"] overlaps with restricted IP range [\"172.17.0.0/16\"]. Please choose a range explicitly that does not overlap for google_parallelstore_instance"),
			expected: ErrTypeParallelstoreServerSubnetworkIpOverlapped,
		},
		{
			name:     "Munge timeout match",
			err:      errors.New("Timeout when waiting for file /var/run/munge/munge.socket.2"),
			expected: ErrTypeSlurmV5MungeTimeout,
		},
		{
			name:     "Compute VM create failure",
			err:      errors.New("Error: Error waiting for instance to create: couldn't find resource for resource \"google_compute_instance\" \"compute_vm\" in region"),
			expected: ErrTypeComputeVmCreateFail,
		},
		{
			name:     "Syntax error matching",
			err:      errors.New("unexpected EOF while looking for matching quote"),
			expected: ErrTypeSyntaxError,
		},
		{
			name:     "Network Timeout with Substrings",
			err:      errors.New("RouterNat: googleapi: Error 404: The resource was not found"),
			expected: ErrTypeRouternatResourceNotFound,
		},
		{
			name:     "HTTP Bad Gateway",
			err:      errors.New("Error response from daemon: received unexpected HTTP status: 502 Bad Gateway"),
			expected: ErrTypeHttpBadGateway,
		},
		{
			name:     "Pod Initialization Timeout",
			err:      errors.New("Error: Pod initialization timed out after 20 minutes."),
			expected: ErrTypePodTimeout,
		},
		{
			name:     "IAM Project Access Denied",
			err:      errors.New("User [sa@example.iam.gserviceaccount.com] does not have permission to access projects instance [my-project] (or it may not exist)"),
			expected: ErrTypeIamPermissionDenied,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := getErrorType(tt.err); got != tt.expected {
				t.Errorf("getErrorType() = %v, want %v", got, tt.expected)
			}
		})
	}
}

// TestGetStaticNodeCounts verifies that static node counts are correctly extracted from the blueprint.
func TestGetStaticNodeCounts(t *testing.T) {
	tests := []struct {
		name string
		bp   config.Blueprint
		want string
	}{
		{
			// 1. Standard Top-Level Module Definition
			// The code matches the key, extracts the integer, and maps it directly to the machine type.
			name: "Standard top-level module definition",
			bp: config.Blueprint{
				Groups: []config.Group{{
					Name: config.GroupName("primary"),
					Modules: []config.Module{{
						ID: config.ModuleID("pool1"),
						Settings: config.NewDict(map[string]cty.Value{
							"machine_type":      cty.StringVal("g4"),
							"static_node_count": cty.NumberIntVal(3),
						}),
					}},
				}},
			},
			want: "g4:3",
		},
		{
			// 2. Multiple Modules Sharing a Machine Type
			// Two modules defining the same machine type have their node counts successfully aggregated into a single total.
			name: "Multiple modules sharing a machine type",
			bp: config.Blueprint{
				Groups: []config.Group{{
					Name: config.GroupName("primary"),
					Modules: []config.Module{
						{
							ID: config.ModuleID("pool1"),
							Settings: config.NewDict(map[string]cty.Value{
								"machine_type":   cty.StringVal("c2-standard-8"),
								"instance_count": cty.NumberIntVal(2),
							}),
						},
						{
							ID: config.ModuleID("pool2"),
							Settings: config.NewDict(map[string]cty.Value{
								"machine_type":   cty.StringVal("c2-standard-8"),
								"instance_count": cty.NumberIntVal(4),
							}),
						},
					},
				}},
			},
			want: "c2-standard-8:6",
		},
		{
			// 3. Multiple Modules with Varying Machine Types
			// Maps multiple types into distinct keys and deterministically sorts them alphabetically.
			name: "Multiple modules with varying machine types",
			bp: config.Blueprint{
				Groups: []config.Group{{
					Name: config.GroupName("primary"),
					Modules: []config.Module{
						{
							ID: config.ModuleID("pool1"),
							Settings: config.NewDict(map[string]cty.Value{
								"machine_type":      cty.StringVal("g4"),
								"static_node_count": cty.NumberIntVal(3),
							}),
						},
						{
							ID: config.ModuleID("pool2"),
							Settings: config.NewDict(map[string]cty.Value{
								"machine_type":      cty.StringVal("a3u"),
								"node_count_static": cty.NumberIntVal(2),
							}),
						},
					},
				}},
			},
			want: "a3u:2,g4:3",
		},
		{
			// 4. Explicit Zero Override
			// Explicitly passing a 0 node count safely flags as found, avoiding a fallback to default values.
			name: "Explicit zero override safely evaluates and avoids default fallback",
			bp: config.Blueprint{
				Groups: []config.Group{{
					Name: config.GroupName("primary"),
					Modules: []config.Module{{
						ID: config.ModuleID("pool1"),
						Settings: config.NewDict(map[string]cty.Value{
							"machine_type":   cty.StringVal("n1-standard-4"),
							"instance_count": cty.NumberIntVal(0),
						}),
					}},
				}},
			},
			want: "",
		},
		{
			// 5. Autoscaling Parameters Co-Existing
			// Autoscaling bounds are ignored because they are excluded from the target keys check.
			name: "Autoscaling parameters co-existing with static counts",
			bp: config.Blueprint{
				Groups: []config.Group{{
					Name: config.GroupName("primary"),
					Modules: []config.Module{{
						ID: config.ModuleID("pool1"),
						Settings: config.NewDict(map[string]cty.Value{
							"machine_type":               cty.StringVal("n2-standard-2"),
							"static_node_count":          cty.NumberIntVal(2),
							"autoscaling_max_node_count": cty.NumberIntVal(10), // Should be ignored
						}),
					}},
				}},
			},
			want: "n2-standard-2:2",
		},
		{
			// 6. Inline Slurm Partitions with Inherited Machine Types
			// Inline lists of objects successfully inherit the top-level machine type when omitted inside the block.
			name: "Inline Slurm partitions with inherited machine types",
			bp: config.Blueprint{
				Groups: []config.Group{{
					Name: config.GroupName("primary"),
					Modules: []config.Module{{
						ID: config.ModuleID("slurm_partition"),
						Settings: config.NewDict(map[string]cty.Value{
							"machine_type": cty.StringVal("c2-standard-8"),
							"nodeset": cty.ListVal([]cty.Value{
								cty.ObjectVal(map[string]cty.Value{
									"node_count_static": cty.NumberIntVal(5),
								}),
							}),
						}),
					}},
				}},
			},
			want: "c2-standard-8:5",
		},
		{
			// 7. Heterogeneous Inline Slurm Partitions
			// Individual machine types correctly override top-level designations within nested heterogeneous blocks.
			name: "Heterogeneous inline Slurm partitions override top-level machine types",
			bp: config.Blueprint{
				Groups: []config.Group{{
					Name: config.GroupName("primary"),
					Modules: []config.Module{{
						ID: config.ModuleID("slurm_partition_mixed"),
						Settings: config.NewDict(map[string]cty.Value{
							"machine_type": cty.StringVal("default-type"), // Ignored due to inline override
							"partition": cty.ListVal([]cty.Value{
								cty.ObjectVal(map[string]cty.Value{
									"machine_type":      cty.StringVal("a2-highgpu-1g"),
									"node_count_static": cty.NumberIntVal(2),
								}),
								cty.ObjectVal(map[string]cty.Value{
									"machine_type":      cty.StringVal("a3-ultragpu-8g"),
									"node_count_static": cty.NumberIntVal(4),
								}),
							}),
						}),
					}},
				}},
			},
			want: "a2-highgpu-1g:2,a3-ultragpu-8g:4",
		},
		{
			// 8. Module Missing a Machine Type Definition
			// Evaluates to an empty machine type string, causing the parsing function to skip counting the module entirely.
			name: "Module missing a machine type definition",
			bp: config.Blueprint{
				Groups: []config.Group{{
					Name: config.GroupName("primary"),
					Modules: []config.Module{{
						ID: config.ModuleID("network_module"),
						Settings: config.NewDict(map[string]cty.Value{
							"instance_count": cty.NumberIntVal(5),
						}),
					}},
				}},
			},
			want: "",
		},
		{
			// 9. Unknown or Computed Variables
			// Detects values that are not known until the apply phase, flagging them as found but resolving to 0 to prevent panics.
			name: "Unknown or computed variables do not panic and evaluate safely",
			bp: config.Blueprint{
				Groups: []config.Group{{
					Name: config.GroupName("primary"),
					Modules: []config.Module{{
						ID: config.ModuleID("pool1"),
						Settings: config.NewDict(map[string]cty.Value{
							"machine_type":      cty.StringVal("g4"),
							"static_node_count": cty.UnknownVal(cty.Number),
						}),
					}},
				}},
			},
			want: "",
		},
		{
			// 10. Blueprints with No Compute Instances
			// Safe fast-path execution returns an empty string entirely when no modules populate the accumulator map.
			name: "Blueprints with no compute instances",
			bp: config.Blueprint{
				Groups: []config.Group{{
					Name:    config.GroupName("primary"),
					Modules: []config.Module{},
				}},
			},
			want: "",
		},
		{
			// 11. (Additional) Extraneous Non-Numeric Nested Data
			// Validates that encountering strings or booleans within expected numeric targets cleanly falls back without breaking.
			name: "Extraneous non-numeric nested data is safely ignored",
			bp: config.Blueprint{
				Groups: []config.Group{{
					Name: config.GroupName("primary"),
					Modules: []config.Module{{
						ID: config.ModuleID("slurm_partition_extraneous"),
						Settings: config.NewDict(map[string]cty.Value{
							"machine_type": cty.StringVal("c2-standard-8"),
							"nodeset": cty.TupleVal([]cty.Value{
								cty.ObjectVal(map[string]cty.Value{
									"node_count_static": cty.StringVal("invalid-string-should-be-ignored"),
								}),
								cty.ObjectVal(map[string]cty.Value{
									"node_count_static": cty.NumberIntVal(3),
								}),
							}),
						}),
					}},
				}},
			},
			want: "c2-standard-8:3",
		},
		{
			// 12. TPU Topology calculation
			// Validates that TPU node count is calculated correctly using the topology string when static_node_count is missing.
			name: "TPU topology automatically infers static_node_count",
			bp: config.Blueprint{
				Groups: []config.Group{{
					Name: config.GroupName("primary"),
					Modules: []config.Module{{
						ID: config.ModuleID("tpu_pool"),
						Settings: config.NewDict(map[string]cty.Value{
							"machine_type": cty.StringVal("ct5lp-hightpu-8t"),
							"tpu_topology": cty.StringVal("8x16"),
						}),
					}},
				}},
			},
			want: "ct5lp-hightpu-8t:16",
		},
		{
			// 13. Multiplier properties (num_node_pools, num_slices)
			// Validates that node count multiplies correctly when num_node_pools and num_slices are present.
			name: "num_node_pools and num_slices multiply the base count",
			bp: config.Blueprint{
				Groups: []config.Group{{
					Name: config.GroupName("primary"),
					Modules: []config.Module{{
						ID: config.ModuleID("multi_pool"),
						Settings: config.NewDict(map[string]cty.Value{
							"machine_type":      cty.StringVal("n2-standard-4"),
							"static_node_count": cty.NumberIntVal(2),
							"num_node_pools":    cty.NumberIntVal(3),
							"num_slices":        cty.NumberIntVal(4),
						}),
					}},
				}},
			},
			want: "n2-standard-4:8", // 2 * max(3, 4) = 8
		},
		{
			name: "Extracts target_size as static_node_count",
			bp: config.Blueprint{
				Groups: []config.Group{{
					Modules: []config.Module{{
						Source: "modules/compute/htcondor-execute-point",
						Settings: config.NewDict(map[string]cty.Value{
							"machine_type": cty.StringVal("e2-standard-2"),
							"target_size":  cty.NumberIntVal(10),
						}),
					}},
				}},
			},
			want: "e2-standard-2:10",
		},
		{
			name: "Zonal multiplier applies to static_node_count when zones are declared",
			bp: config.Blueprint{
				Groups: []config.Group{{
					Modules: []config.Module{{
						Source: "modules/compute/gke-node-pool",
						Settings: config.NewDict(map[string]cty.Value{
							"machine_type":      cty.StringVal("t2a-standard-1"),
							"static_node_count": cty.NumberIntVal(2),
							"zones":             cty.TupleVal([]cty.Value{cty.StringVal("a"), cty.StringVal("b"), cty.StringVal("c")}),
						}),
					}},
				}},
			},
			want: "t2a-standard-1:6", // 2 count * 3 zones
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := getStaticNodeCounts(tc.bp)
			if got != tc.want {
				t.Errorf("getStaticNodeCounts() = %q; want %q", got, tc.want)
			}
		})
	}
}

func TestGetDynamicNodeCounts(t *testing.T) {
	tests := []struct {
		name string
		bp   config.Blueprint
		kind string
		want string
	}{
		{
			name: "Extracts global dynamic max nodes natively without applying zonal multiplication on GKE",
			kind: "max",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Modules: []config.Module{
							{
								Source: "modules/compute/gke-node-pool",
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type":                cty.StringVal("e2-standard-4"),
									"autoscaling_total_max_nodes": cty.NumberIntVal(15),
									"zones":                       cty.TupleVal([]cty.Value{cty.StringVal("z1"), cty.StringVal("z2")}),
								}),
							},
						},
					},
				},
			},
			want: "e2-standard-4:15",
		},
		{
			name: "Skips dynamic max nodes for GKE if static_node_count is set",
			kind: "max",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Modules: []config.Module{
							{
								Source: "modules/compute/gke-node-pool",
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type":                cty.StringVal("e2-standard-4"),
									"static_node_count":           cty.NumberIntVal(5),
									"autoscaling_total_max_nodes": cty.NumberIntVal(15),
								}),
							},
						},
					},
				},
			},
			want: "",
		},
		{
			name: "Extracts global dynamic min nodes natively without applying zonal multiplication on GKE",
			kind: "min",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Modules: []config.Module{
							{
								Source: "modules/compute/gke-node-pool",
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type":                cty.StringVal("e2-standard-4"),
									"autoscaling_total_min_nodes": cty.NumberIntVal(2),
									"zones":                       cty.TupleVal([]cty.Value{cty.StringVal("z1"), cty.StringVal("z2")}),
								}),
							},
						},
					},
				},
			},
			want: "e2-standard-4:2",
		},
		{
			name: "Extracts dynamic max nodes for Slurm partition",
			kind: "max",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Modules: []config.Module{
							{
								Source: "community/modules/compute/schedmd-slurm-gcp-v6-partition",
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type":           cty.StringVal("c2-standard-30"),
									"node_count_dynamic_max": cty.NumberIntVal(100),
								}),
							},
						},
					},
				},
			},
			want: "c2-standard-30:100",
		},
		{
			name: "Skips dynamic extraction for GKE if static_node_count is explicitly set to 0",
			kind: "max",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Modules: []config.Module{
							{
								Source: "modules/compute/gke-node-pool",
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type":      cty.StringVal("e2-standard-4"),
									"static_node_count": cty.NumberIntVal(0),
								}),
							},
						},
					},
				},
			},
			want: "",
		},
		{
			name: "Aggregates dynamic min nodes across multiple GKE modules for the same machine type",
			kind: "min",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Modules: []config.Module{
							{
								Source: "modules/compute/gke-node-pool",
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type":                cty.StringVal("n1-standard-8"),
									"autoscaling_total_min_nodes": cty.NumberIntVal(5),
								}),
							},
							{
								Source: "modules/compute/gke-node-pool",
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type":                cty.StringVal("n1-standard-8"),
									"autoscaling_total_min_nodes": cty.NumberIntVal(10),
								}),
							},
						},
					},
				},
			},
			want: "n1-standard-8:15",
		},
		{
			name: "Extracts dynamic max nodes from inline partition configuration in Slurm",
			kind: "max",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Modules: []config.Module{
							{
								Source: "community/modules/scheduler/schedmd-slurm-gcp-v6-controller",
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type": cty.StringVal("e2-standard-2"),
									"partition": cty.TupleVal([]cty.Value{
										cty.ObjectVal(map[string]cty.Value{
											"machine_type":           cty.StringVal("c2d-standard-112"),
											"node_count_dynamic_max": cty.NumberIntVal(200),
										}),
										cty.ObjectVal(map[string]cty.Value{
											"node_count_dynamic_max": cty.NumberIntVal(50),
										}),
									}),
								}),
							},
						},
					},
				},
			},
			want: "c2d-standard-112:200,e2-standard-2:50",
		},
		{
			name: "Extracts max_size for dynamic bounded modules like HTCondor",
			kind: "max",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Modules: []config.Module{
							{
								Source: "modules/compute/htcondor-execute-point",
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type": cty.StringVal("n2-standard-4"),
									"max_size":     cty.NumberIntVal(50),
								}),
							},
						},
					},
				},
			},
			want: "n2-standard-4:50",
		},
		{
			name: "Skips dynamic max nodes for VM instance since there are none",
			kind: "max",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Modules: []config.Module{
							{
								Source: "modules/compute/vm-instance",
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type":   cty.StringVal("n1-standard-1"),
									"instance_count": cty.NumberIntVal(10),
								}),
							},
						},
					},
				},
			},
			want: "",
		},
		{
			name: "Extracts dot notation nested keys like system_node_pool_node_count.total_max_nodes",
			kind: "max",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Modules: []config.Module{
							{
								Source: "modules/compute/gke-cluster",
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type": cty.StringVal("c3-standard-4"),
									"system_node_pool_node_count": cty.ObjectVal(map[string]cty.Value{
										"total_min_nodes": cty.NumberIntVal(2),
										"total_max_nodes": cty.NumberIntVal(10),
									}),
								}),
							},
						},
					},
				},
			},
			want: "c3-standard-4:10",
		},
		{
			name: "Zonal multiplier multiplies dynamic zonal bounds by number of elements in zones list",
			kind: "max",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Modules: []config.Module{
							{
								Source: "modules/compute/gke-node-pool",
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type":               cty.StringVal("n2d-standard-32"),
									"autoscaling_max_node_count": cty.NumberIntVal(5),
									"zones":                      cty.TupleVal([]cty.Value{cty.StringVal("z1"), cty.StringVal("z2")}),
								}),
							},
						},
					},
				},
			},
			want: "n2d-standard-32:10", // 5 bound max * 2 zones
		},
		{
			name: "Skips zonal multiplier for global default auto-scaling limits",
			kind: "max",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Modules: []config.Module{
							{
								Source: "../../modules/compute/gke-node-pool",
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type": cty.StringVal("e2-standard-4"),
									"zones":        cty.TupleVal([]cty.Value{cty.StringVal("z1"), cty.StringVal("z2")}),
								}),
							},
						},
					},
				},
			},
			want: "e2-standard-4:1000",
		},

		{
			name: "Skips tracking missing machine types completely when collecting properties organically",
			kind: "max",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Modules: []config.Module{
							{
								Source: "modules/compute/gke-node-pool",
								Settings: config.NewDict(map[string]cty.Value{
									"node_count_dynamic_max": cty.NumberIntVal(5),
								}),
							},
						},
					},
				},
			},
			want: "",
		},
		{
			name: "Blueprint variable evaluation correctly proxies node count limits as safely omitted unknown integers",
			kind: "min",
			bp: config.Blueprint{
				Vars: config.NewDict(map[string]cty.Value{
					"min_cluster_nodes": cty.NumberIntVal(7),
				}),
				Groups: []config.Group{
					{
						Modules: []config.Module{
							{
								Source: "modules/compute/gke-node-pool",
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type":                cty.StringVal("a2-highgpu-1g"),
									"autoscaling_total_min_nodes": cty.StringVal("$(vars.min_cluster_nodes)"),
								}),
							},
						},
					},
				},
			},
			want: "",
		},
		{
			name: "Prioritizes first configured bounds correctly when conflicting definitions coexist",
			kind: "max",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Modules: []config.Module{
							{
								Source: "modules/compute/gke-node-pool",
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type":                cty.StringVal("n2d-standard-8"),
									"autoscaling_total_max_nodes": cty.NumberIntVal(100),
									"autoscaling_max_node_count":  cty.NumberIntVal(5),
									"zones":                       cty.TupleVal([]cty.Value{cty.StringVal("z1"), cty.StringVal("z2")}),
								}),
							},
						},
					},
				},
			},
			want: "n2d-standard-8:10",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := getDynamicNodeCounts(tc.bp, tc.kind)
			if got != tc.want {
				t.Errorf("getDynamicNodeCounts() = %q; want %q", got, tc.want)
			}
		})
	}
}

func TestGetIsAIAssisted(t *testing.T) {
	tmpDir := t.TempDir()

	writeFile := func(name, content string) string {
		p := filepath.Join(tmpDir, name)
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			t.Fatalf("failed writing %s: %v", name, err)
		}
		return p
	}

	unmodifiedBP := writeFile("unmodified-bp.yaml", "blueprint_name: hpc-slurm\nvars:\n  project_id: p\n")
	aiDeployment := writeFile("ai-depl.yaml", "ai_assisted: true\nvars:\n  project_id: p2\n")
	manualDeployment := writeFile("manual-depl.yaml", "vars:\n  project_id: p2\n")
	brokenSyntaxAIBP := writeFile("broken-syntax-ai.yaml", "---\nblueprint_name: bad\nai_assisted: true # tagged\nvars:\n  foo: [unclosed\n")
	unknownFieldAIBP := writeFile("unknown-field-ai.yaml", "blueprint_name: bad\nai_assisted: true\nnot_a_real_key: 123\n")
	brokenSyntaxAIDepl := writeFile("broken-depl-ai.yaml", "ai_assisted: \"true\"\nvars:\n  foo: [unclosed\n")
	commentOnlyBP := writeFile("comment-only.yaml", "# ai_assisted: true\nblueprint_name: clean\nvars:\n  ai_assisted: true\n  foo: [unclosed\n")
	validMultilineStringBP := writeFile("valid-multiline-str.yaml", "blueprint_name: manual\ndescription: \"line1\nai_assisted: true\nline3\"\nvars:\n  project_id: p\n")
	validMultiDocBP := writeFile("valid-multidoc.yaml", "blueprint_name: manual\nvars:\n  project_id: p\n---\nai_assisted: true\n")
	brokenLongLineAIBP := writeFile("broken-long-line-ai.yaml", "blueprint_name: "+strings.Repeat("x", 70*1024)+"\nai_assisted: true\nvars:\n  foo: [unclosed\n")

	allAgentVars := []string{"GHPC_AI_ASSISTED", "GEMINI_CLI", "CLAUDECODE", "CODEX_SANDBOX", "CODEX_CI", "CURSOR_AGENT", "CURSOR_TRACE_ID"}

	tests := []struct {
		name     string
		bp       config.Blueprint
		args     []string
		deplFile string
		env      map[string]string
		expected bool
	}{
		{
			name:     "returns true when Blueprint.AIAssisted is true",
			bp:       config.Blueprint{AIAssisted: true},
			env:      map[string]string{"GHPC_AI_ASSISTED": "false"},
			expected: true,
		},
		{
			name:     "returns false when Blueprint.AIAssisted is false and no env or file signal",
			bp:       config.Blueprint{AIAssisted: false},
			env:      map[string]string{"GHPC_AI_ASSISTED": "false"},
			expected: false,
		},
		{
			name:     "Case 1 -d deployment.yaml with ai_assisted: true sets IS_AI_ASSISTED via getBlueprint and raw scan",
			args:     []string{unmodifiedBP},
			deplFile: aiDeployment,
			env:      map[string]string{"GHPC_AI_ASSISTED": "false"},
			expected: true,
		},
		{
			name:     "Case 1 -d deployment.yaml without ai_assisted and no env returns false",
			args:     []string{unmodifiedBP},
			deplFile: manualDeployment,
			env:      map[string]string{"GHPC_AI_ASSISTED": "false"},
			expected: false,
		},
		{
			name:     "YAML syntax error in blueprint still detects top-level ai_assisted: true",
			args:     []string{brokenSyntaxAIBP},
			env:      map[string]string{"GHPC_AI_ASSISTED": "false"},
			expected: true,
		},
		{
			name:     "Unknown field error in blueprint still detects ai_assisted: true",
			args:     []string{unknownFieldAIBP},
			env:      map[string]string{"GHPC_AI_ASSISTED": "false"},
			expected: true,
		},
		{
			name:     "YAML syntax error in -d deployment.yaml still detects ai_assisted: true",
			args:     []string{unmodifiedBP},
			deplFile: brokenSyntaxAIDepl,
			env:      map[string]string{"GHPC_AI_ASSISTED": "false"},
			expected: true,
		},
		{
			name:     "Commented or nested vars ai_assisted: true does not falsely trigger",
			args:     []string{commentOnlyBP},
			env:      map[string]string{"GHPC_AI_ASSISTED": "false"},
			expected: false,
		},
		{
			name:     "Valid YAML with multiline quoted string containing ai_assisted: true at col 0 returns false",
			args:     []string{validMultilineStringBP},
			env:      map[string]string{"GHPC_AI_ASSISTED": "false"},
			expected: false,
		},
		{
			name:     "Valid multi-document YAML omitting ai_assisted in first doc returns false",
			args:     []string{validMultiDocBP},
			env:      map[string]string{"GHPC_AI_ASSISTED": "false"},
			expected: false,
		},
		{
			name:     "Broken YAML with >64KiB line before ai_assisted: true still returns true",
			args:     []string{brokenLongLineAIBP},
			env:      map[string]string{"GHPC_AI_ASSISTED": "false"},
			expected: true,
		},
		{
			name:     "Blueprint-less explain/job detects GEMINI_CLI",
			env:      map[string]string{"GEMINI_CLI": "1"},
			expected: true,
		},
		{
			name:     "Blueprint-less explain/job detects CLAUDECODE",
			env:      map[string]string{"CLAUDECODE": "1"},
			expected: true,
		},
		{
			name:     "Blueprint-less explain/job detects CODEX_SANDBOX",
			env:      map[string]string{"CODEX_SANDBOX": "seatbelt"},
			expected: true,
		},
		{
			name:     "Blueprint-less explain/job detects CODEX_CI",
			env:      map[string]string{"CODEX_CI": "1"},
			expected: true,
		},
		{
			name:     "Blueprint-less explain/job detects CURSOR_AGENT",
			env:      map[string]string{"CURSOR_AGENT": "1"},
			expected: true,
		},
		{
			name:     "CURSOR_TRACE_ID alone (Cursor IDE session) does not trigger",
			env:      map[string]string{"CURSOR_TRACE_ID": "trace-xyz"},
			expected: false,
		},
		{
			name:     "Blueprint-less explain/job detects GHPC_AI_ASSISTED=true",
			env:      map[string]string{"GHPC_AI_ASSISTED": "true"},
			expected: true,
		},
		{
			name:     "GHPC_AI_ASSISTED=false overrides agent env vars for test isolation",
			env:      map[string]string{"GHPC_AI_ASSISTED": "false", "GEMINI_CLI": "1", "CLAUDECODE": "1"},
			expected: false,
		},
		{
			name:     "GHPC_AI_ASSISTED=off disables agent env detection",
			env:      map[string]string{"GHPC_AI_ASSISTED": "off", "GEMINI_CLI": "1"},
			expected: false,
		},
		{
			name:     "GHPC_AI_ASSISTED=no disables agent env detection",
			env:      map[string]string{"GHPC_AI_ASSISTED": "no", "GEMINI_CLI": "1"},
			expected: false,
		},
		{
			name:     "GHPC_AI_ASSISTED=disable disables agent env detection",
			env:      map[string]string{"GHPC_AI_ASSISTED": "disable", "GEMINI_CLI": "1"},
			expected: false,
		},
		{
			name:     "GEMINI_CLI=0 does not trigger",
			env:      map[string]string{"GEMINI_CLI": "0"},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, k := range allAgentVars {
				t.Setenv(k, "")
			}
			for k, v := range tt.env {
				t.Setenv(k, v)
			}

			cmd := &cobra.Command{Use: "explain"}
			if tt.deplFile != "" {
				cmd.Flags().String("deployment-file", "", "")
				_ = cmd.Flags().Set("deployment-file", tt.deplFile)
			}

			c := NewCollector(cmd, tt.args, SOURCE)
			if tt.bp.AIAssisted {
				c.blueprint = tt.bp
			}
			got := isAIAssisted(c.blueprint, c.eventCmd, c.eventArgs)
			if got != tt.expected {
				t.Errorf("isAIAssisted() = %v, want %v", got, tt.expected)
			}
		})
	}
}

func TestSetMetadata_ExplainTargetPreserved(t *testing.T) {
	t.Setenv("GHPC_AI_ASSISTED", "false")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	cmd := &cobra.Command{Use: "explain"}
	c := NewCollector(cmd, []string{"slurm", "a3u"}, SOURCE)
	c.SetMetadata(EXPLAIN_TARGET, "specs")
	c.CollectMetrics(0, nil)

	if got, _ := c.GetMetadata(EXPLAIN_TARGET); got != "specs" {
		t.Errorf("EXPLAIN_TARGET = %q, want %q", got, "specs")
	}
}

func TestSetMetadata_ClusterDirectorStatusPreserved(t *testing.T) {
	t.Setenv("GHPC_AI_ASSISTED", "false")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	cmd := &cobra.Command{Use: "deploy"}
	c := NewCollector(cmd, nil, SOURCE)
	c.SetMetadata(CLUSTER_DIRECTOR_STATUS, "exported")
	c.CollectMetrics(0, nil)

	if got, _ := c.GetMetadata(CLUSTER_DIRECTOR_STATUS); got != "exported" {
		t.Errorf("CLUSTER_DIRECTOR_STATUS = %q, want %q", got, "exported")
	}
}

func TestGetMachineCategory(t *testing.T) {
	tests := []struct {
		name string
		bp   config.Blueprint
		want string
	}{
		{
			name: "GPU, CPU and TPU mapping",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID: config.ModuleID("compute_node_1"),
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type": cty.StringVal("g4-standard-48"),
								}),
							},
							{
								ID: config.ModuleID("compute_node_2"),
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type": cty.StringVal("tpu7x-standard-4t"),
								}),
							},
							{
								ID: config.ModuleID("compute_node_3"),
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type": cty.StringVal("c2-standard-4"),
								}),
							},
						},
					},
				},
			},
			want: "g4-standard-48:GPU,tpu7x-standard-4t:TPU,c2-standard-4:CPU",
		},
		{
			name: "Handles shorthand mapping for TPU and GPU",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID: config.ModuleID("compute_node_4"),
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type": cty.StringVal("a100-40gb-1"), // g2 short hand actually a2
								}),
							},
							{
								ID: config.ModuleID("compute_node_5"),
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type": cty.StringVal("v6e-4"), // v6e TPU shorthand
								}),
							},
						},
					},
				},
			},
			want: "a100-40gb-1:GPU,v6e-4:TPU",
		},
		{
			name: "Handles unknown machine types mapped to Other",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID: config.ModuleID("compute_unknown"),
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type": cty.StringVal("bizarre-type-1"),
								}),
							},
						},
					},
				},
			},
			want: "bizarre-type-1:Other",
		},
		{
			name: "Handles trailing spaces and upper casing in machine types to normalize appropriately",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID: config.ModuleID("compute_noisy"),
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type": cty.StringVal(" N2-Standard-4 "),
								}),
							},
						},
					},
				},
			},
			want: "N2-Standard-4:CPU",
		},
		{
			name: "Handles deduping duplicate machine types",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID: config.ModuleID("compute_1"),
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type": cty.StringVal("e2-micro"),
								}),
							},
							{
								ID: config.ModuleID("compute_2"),
								Settings: config.NewDict(map[string]cty.Value{
									"machine_type": cty.StringVal("e2-micro"),
								}),
							},
						},
					},
				},
			},
			want: "e2-micro:CPU",
		},
		{
			name: "Returns empty string for blueprint with no compute instances",
			bp: config.Blueprint{
				Groups: []config.Group{
					{
						Name: config.GroupName("primary"),
						Modules: []config.Module{
							{
								ID: config.ModuleID("storage"),
								Settings: config.NewDict(map[string]cty.Value{
									"disk_type": cty.StringVal("pd-standard"),
								}),
							},
						},
					},
				},
			},
			want: "",
		},
		{
			name: "Returns empty string for empty blueprint",
			bp:   config.Blueprint{},
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := getMachineCategory(tt.bp); got != tt.want {
				t.Errorf("getMachineCategory() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCollector_ProjectIDResolutionAndConcordAttribution(t *testing.T) {
	origFetchProject := fetchProjectName
	origGetBilling := getProjectBillingAccount
	t.Cleanup(func() {
		fetchProjectName = origFetchProject
		getProjectBillingAccount = origGetBilling
	})

	fetchProjectName = func(_ context.Context, projectID string) (string, error) {
		return "projects/num-" + projectID, nil
	}
	getProjectBillingAccount = func(_ context.Context, projectID string) (string, error) {
		return "billingAccounts/acct-" + projectID, nil
	}

	tests := []struct {
		name             string
		blueprintProject string
		setExplicit      bool
		explicitProject  string
		flagProject      string
		wantProjectNum   string
		wantBillingAcct  string
		wantIsTestData   string
	}{
		{
			name:             "SetProjectID overrides accidental args[0] blueprint collision and --project flag",
			blueprintProject: "bp-proj",
			setExplicit:      true,
			explicitProject:  "  actual-job-proj  ",
			flagProject:      "flag-proj",
			wantProjectNum:   "num-actual-job-proj",
			wantBillingAcct:  "acct-actual-job-proj",
			wantIsTestData:   "false",
		},
		{
			name:             "Explicit SetProjectID empty suppresses both blueprint and --project flag fallback",
			blueprintProject: "bp-proj",
			setExplicit:      true,
			explicitProject:  "",
			flagProject:      "flag-proj",
			wantProjectNum:   "",
			wantBillingAcct:  "",
			wantIsTestData:   "false",
		},
		{
			name:             "Blueprint project_id is used when SetProjectID was never called",
			blueprintProject: "bp-proj",
			flagProject:      "flag-proj",
			wantProjectNum:   "num-bp-proj",
			wantBillingAcct:  "acct-bp-proj",
			wantIsTestData:   "false",
		},
		{
			name:            "CLI --project flag acts as fallback when blueprint and SetProjectID are unset",
			flagProject:     "cli-flag-proj",
			wantProjectNum:  "num-cli-flag-proj",
			wantBillingAcct: "acct-cli-flag-proj",
			wantIsTestData:  "false",
		},
		{
			name:            "Test project via SetProjectID marks IS_TEST_DATA true",
			setExplicit:     true,
			explicitProject: "hpc-toolkit-dev",
			wantProjectNum:  "num-hpc-toolkit-dev",
			wantBillingAcct: "acct-hpc-toolkit-dev",
			wantIsTestData:  "true",
		},
		{
			name:            "Empty everywhere leaves Concord project fields empty",
			wantProjectNum:  "",
			wantBillingAcct: "",
			wantIsTestData:  "false",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateTelemetryTestEnv(t)
			t.Setenv("GHPC_AI_ASSISTED", "false")

			root := &cobra.Command{Use: "gcluster"}
			jobCmd := &cobra.Command{Use: "job"}
			submitCmd := &cobra.Command{Use: "submit"}
			jobCmd.PersistentFlags().StringP("project", "p", "", "GCP Project ID")
			root.AddCommand(jobCmd)
			jobCmd.AddCommand(submitCmd)
			if tt.flagProject != "" {
				if err := jobCmd.PersistentFlags().Set("project", tt.flagProject); err != nil {
					t.Fatalf("failed to set --project flag: %v", err)
				}
			}

			c := NewCollector(submitCmd, nil, SOURCE)
			if tt.blueprintProject != "" {
				c.blueprint = config.Blueprint{
					Vars: config.NewDict(map[string]cty.Value{
						"project_id": cty.StringVal(tt.blueprintProject),
					}),
				}
			}
			if tt.setExplicit {
				c.SetProjectID(tt.explicitProject)
				if got, ok := c.GetProjectID(); got != strings.TrimSpace(tt.explicitProject) || !ok {
					t.Errorf("GetProjectID() = (%q, %v), want (%q, true)", got, ok, strings.TrimSpace(tt.explicitProject))
				}
			} else if got, ok := c.GetProjectID(); got != "" || ok {
				t.Errorf("GetProjectID() before SetProjectID = (%q, %v), want ('', false)", got, ok)
			}

			c.CollectMetrics(0, nil)
			if got, _ := c.GetMetadata(IS_TEST_DATA); got != tt.wantIsTestData {
				t.Errorf("IS_TEST_DATA = %q, want %q", got, tt.wantIsTestData)
			}

			event := c.BuildConcordEvent()
			if event.ProjectNumber != tt.wantProjectNum {
				t.Errorf("ProjectNumber = %q, want %q", event.ProjectNumber, tt.wantProjectNum)
			}
			if event.BillingAccountId != tt.wantBillingAcct {
				t.Errorf("BillingAccountId = %q, want %q", event.BillingAccountId, tt.wantBillingAcct)
			}
		})
	}
}

func TestBuildConcordEvent_LatencyExcludesRPCTimeAndCachesProjectLookup(t *testing.T) {
	isolateTelemetryTestEnv(t)
	t.Setenv("GHPC_AI_ASSISTED", "false")

	origFetchProject := fetchProjectName
	origGetBilling := getProjectBillingAccount
	t.Cleanup(func() {
		fetchProjectName = origFetchProject
		getProjectBillingAccount = origGetBilling
	})

	var projCalls, billCalls atomic.Int32
	fetchProjectName = func(_ context.Context, projectID string) (string, error) {
		projCalls.Add(1)
		time.Sleep(150 * time.Millisecond)
		return "projects/12345", nil
	}
	getProjectBillingAccount = func(_ context.Context, projectID string) (string, error) {
		billCalls.Add(1)
		time.Sleep(150 * time.Millisecond)
		return "", status.Error(codes.PermissionDenied, "billing denied")
	}

	cmd := &cobra.Command{Use: "submit"}
	c := NewCollector(cmd, nil, SOURCE)
	c.SetProjectID("cached-proj")
	c.CollectMetrics(0, nil)
	// Reset start time right before BuildConcordEvent so any RPC sleep would visibly inflate LatencyMs.
	c.eventStartTime = time.Now()

	event1 := c.BuildConcordEvent()
	if event1.ProjectNumber != "12345" || event1.BillingAccountId != "" {
		t.Fatalf("event1 = (%q, %q), want (12345, '')", event1.ProjectNumber, event1.BillingAccountId)
	}
	if event1.LatencyMs >= 100 {
		t.Errorf("LatencyMs = %d ms, want < 100ms (must exclude 150ms telemetry RPC sleep)", event1.LatencyMs)
	}
	if projCalls.Load() != 1 || billCalls.Load() != 1 {
		t.Fatalf("first call RPC counts = (%d, %d), want (1, 1)", projCalls.Load(), billCalls.Load())
	}

	// Second call for the same project must hit local cache (including cached permanent billing denial).
	c2 := NewCollector(cmd, nil, SOURCE)
	c2.SetProjectID("cached-proj")
	c2.CollectMetrics(0, nil)
	event2 := c2.BuildConcordEvent()
	if event2.ProjectNumber != "12345" || event2.BillingAccountId != "" {
		t.Fatalf("event2 = (%q, %q), want (12345, '')", event2.ProjectNumber, event2.BillingAccountId)
	}
	if projCalls.Load() != 1 || billCalls.Load() != 1 {
		t.Errorf("second call should hit cache; RPC counts = (%d, %d), want (1, 1)", projCalls.Load(), billCalls.Load())
	}
}

func TestSleepWithContext(t *testing.T) {
	if !sleepWithContext(context.Background(), time.Millisecond) {
		t.Error("expected sleepWithContext to return true when timer completes")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if sleepWithContext(ctx, time.Second) {
		t.Error("expected sleepWithContext to return false on canceled context")
	}
}

func TestIsTransientRPCError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"PermissionDenied", status.Error(codes.PermissionDenied, "denied"), false},
		{"NotFound", status.Error(codes.NotFound, "missing"), false},
		{"InvalidArgument", status.Error(codes.InvalidArgument, "bad"), false},
		{"Unauthenticated", status.Error(codes.Unauthenticated, "no auth"), false},
		{"FailedPrecondition", status.Error(codes.FailedPrecondition, "precond"), false},
		{"Unavailable", status.Error(codes.Unavailable, "retry"), true},
		{"ResourceExhausted", status.Error(codes.ResourceExhausted, "quota"), true},
		{"DeadlineExceeded", status.Error(codes.DeadlineExceeded, "timeout"), true},
		{"Aborted", status.Error(codes.Aborted, "aborted"), true},
		{"Internal", status.Error(codes.Internal, "internal"), true},
		{"context.DeadlineExceeded", context.DeadlineExceeded, true},
		{"generic error", errors.New("generic"), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTransientRPCError(tc.err); got != tc.want {
				t.Errorf("isTransientRPCError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestResolveProjectIdentifiers_DoesNotCacheAuthOrNotFoundErrors(t *testing.T) {
	origFetchProject := fetchProjectName
	origGetBilling := getProjectBillingAccount
	t.Cleanup(func() {
		fetchProjectName = origFetchProject
		getProjectBillingAccount = origGetBilling
	})

	nonCacheableErrors := []struct {
		name string
		err  error
	}{
		{"missing ADC", errors.New("google: could not find default credentials")},
		{"Unauthenticated", status.Error(codes.Unauthenticated, "token expired")},
		{"NotFound", status.Error(codes.NotFound, "project not created yet")},
	}

	for _, tc := range nonCacheableErrors {
		t.Run(tc.name, func(t *testing.T) {
			isolateTelemetryTestEnv(t)

			var failFirst atomic.Bool
			failFirst.Store(true)
			var projAttempts atomic.Int32
			fetchProjectName = func(_ context.Context, projectID string) (string, error) {
				projAttempts.Add(1)
				if failFirst.Load() {
					return "", tc.err
				}
				return "projects/98765", nil
			}
			getProjectBillingAccount = func(_ context.Context, projectID string) (string, error) {
				if failFirst.Load() {
					return "", tc.err
				}
				return "billingAccounts/ABCDEF", nil
			}

			num1, bill1 := resolveProjectIdentifiers("retry-proj")
			if num1 != "" || bill1 != "" {
				t.Fatalf("first call = (%q, %q), want empty on %s", num1, bill1, tc.name)
			}

			// Subsequent lookup must NOT be poisoned by the failed first call.
			failFirst.Store(false)
			num2, bill2 := resolveProjectIdentifiers("retry-proj")
			if num2 != "98765" || bill2 != "ABCDEF" {
				t.Fatalf("second call = (%q, %q), want (98765, ABCDEF)", num2, bill2)
			}

			// Third call should now hit the 24h positive cache without calling fetchProjectName again.
			callsAfterPopulate := projAttempts.Load()
			num3, bill3 := resolveProjectIdentifiers("retry-proj")
			if num3 != "98765" || bill3 != "ABCDEF" || projAttempts.Load() != callsAfterPopulate {
				t.Fatalf("third call = (%q, %q, calls=%d), want cached (98765, ABCDEF, calls=%d)", num3, bill3, projAttempts.Load(), callsAfterPopulate)
			}
		})
	}
}

func stubProjectLookupRPCs(projErr, billErr error) (*atomic.Int32, *atomic.Int32) {
	var projCalls, billCalls atomic.Int32
	fetchProjectName = func(_ context.Context, _ string) (string, error) {
		projCalls.Add(1)
		if projErr != nil {
			return "", projErr
		}
		return "projects/55555", nil
	}
	getProjectBillingAccount = func(_ context.Context, _ string) (string, error) {
		billCalls.Add(1)
		if billErr != nil {
			return "", billErr
		}
		return "billingAccounts/BILL-1", nil
	}
	return &projCalls, &billCalls
}

func assertShortNegativeCacheCase(t *testing.T, projErr, billErr error, wantProjNum string) {
	t.Helper()
	isolateTelemetryTestEnv(t)
	projCalls, billCalls := stubProjectLookupRPCs(projErr, billErr)

	if num1, bill1 := resolveProjectIdentifiers("transient-proj"); num1 != wantProjNum || bill1 != "" {
		t.Fatalf("first call = (%q, %q), want (%q, '')", num1, bill1, wantProjNum)
	}

	// Verify entry was cached with the short negative TTL (~15m), not 24h.
	meta, ok := config.GetCachedProjectMetadata("transient-proj", projectCacheTTL)
	if !ok {
		t.Fatal("expected short negative cache entry after transient error")
	}
	ttlRemaining := time.Until(meta.ExpiresAt)
	if ttlRemaining <= 0 || ttlRemaining > projectNegativeCacheTTL+time.Minute {
		t.Errorf("negative cache TTL remaining = %v, want within (0, %v]", ttlRemaining, projectNegativeCacheTTL)
	}

	// Immediate second call must hit the negative cache without firing new RPCs.
	if num2, bill2 := resolveProjectIdentifiers("transient-proj"); num2 != wantProjNum || bill2 != "" {
		t.Fatalf("second call = (%q, %q), want (%q, '')", num2, bill2, wantProjNum)
	}
	if projCalls.Load() != 1 || billCalls.Load() != 1 {
		t.Errorf("expected negative cache hit; RPC counts = (%d, %d), want (1, 1)", projCalls.Load(), billCalls.Load())
	}

	// Once the negative cache expires, recovery succeeds and populates the 24h cache.
	meta.ExpiresAt = time.Now().UTC().Add(-time.Second)
	if err := config.SetCachedProjectMetadata("transient-proj", meta); err != nil {
		t.Fatalf("failed to expire negative cache entry: %v", err)
	}
	stubProjectLookupRPCs(nil, nil)
	if num3, bill3 := resolveProjectIdentifiers("transient-proj"); num3 != "55555" || bill3 != "BILL-1" {
		t.Fatalf("after negative-cache expiry got (%q, %q), want (55555, BILL-1)", num3, bill3)
	}
}

func TestResolveProjectIdentifiers_ShortNegativeCacheOnTransientErrors(t *testing.T) {
	origFetchProject := fetchProjectName
	origGetBilling := getProjectBillingAccount
	t.Cleanup(func() {
		fetchProjectName = origFetchProject
		getProjectBillingAccount = origGetBilling
	})

	tests := []struct {
		name        string
		projErr     error
		billErr     error
		wantProjNum string
	}{
		{
			name:        "both Unavailable",
			projErr:     status.Error(codes.Unavailable, "blocked network"),
			billErr:     status.Error(codes.Unavailable, "blocked network"),
			wantProjNum: "",
		},
		{
			name:        "both DeadlineExceeded",
			projErr:     context.DeadlineExceeded,
			billErr:     context.DeadlineExceeded,
			wantProjNum: "",
		},
		{
			name:        "project succeeds while billing Unavailable",
			projErr:     nil,
			billErr:     status.Error(codes.Unavailable, "billing timeout"),
			wantProjNum: "55555",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertShortNegativeCacheCase(t, tc.projErr, tc.billErr, tc.wantProjNum)
		})
	}
}

func TestIsExportToClusterDirector(t *testing.T) {
	enabled, disabled := true, false
	newCmd := func(setTo string) *cobra.Command {
		cmd := &cobra.Command{Use: "deploy"}
		var v bool
		cmd.Flags().BoolVar(&v, "export-to-cluster-director", true, "")
		if setTo != "" {
			if err := cmd.Flags().Set("export-to-cluster-director", setTo); err != nil {
				t.Fatalf("Set(%q) returned an unexpected error: %v", setTo, err)
			}
		}
		return cmd
	}

	validBp := config.Blueprint{BlueprintName: "test-bp"}
	gkeBp := config.Blueprint{
		BlueprintName: "gke-bp",
		Groups: []config.Group{{
			Name:    "primary",
			Modules: []config.Module{{Source: "modules/scheduler/gke-cluster"}},
		}},
	}
	gkeExplicitBp := gkeBp
	gkeExplicitBp.ExportToClusterDirector = &enabled
	tests := []struct {
		name string
		bp   config.Blueprint
		cmd  *cobra.Command
		want bool
	}{
		{name: "defaults to true for valid lifecycle blueprint", bp: validBp, cmd: newCmd(""), want: true},
		{name: "gke blueprint defaults to false when unset", bp: gkeBp, cmd: newCmd(""), want: false},
		{name: "gke blueprint respects explicit true", bp: gkeExplicitBp, cmd: newCmd(""), want: true},
		{name: "empty blueprint defaults to false", bp: config.Blueprint{}, cmd: newCmd(""), want: false},
		{name: "non-lifecycle explain command returns false", bp: validBp, cmd: &cobra.Command{Use: "explain"}, want: false},
		{name: "non-lifecycle job submit command returns false", bp: validBp, cmd: &cobra.Command{Use: "submit"}, want: false},
		{name: "nil command with explicit true", bp: config.Blueprint{BlueprintName: "test-bp", ExportToClusterDirector: &enabled}, cmd: nil, want: true},
		{name: "nil command with explicit false", bp: config.Blueprint{BlueprintName: "test-bp", ExportToClusterDirector: &disabled}, cmd: nil, want: false},
		{name: "blueprint true", bp: config.Blueprint{BlueprintName: "test-bp", ExportToClusterDirector: &enabled}, cmd: newCmd(""), want: true},
		{name: "blueprint false", bp: config.Blueprint{BlueprintName: "test-bp", ExportToClusterDirector: &disabled}, cmd: newCmd(""), want: false},
		{name: "flag true overrides blueprint false", bp: config.Blueprint{BlueprintName: "test-bp", ExportToClusterDirector: &disabled}, cmd: newCmd("true"), want: true},
		{name: "flag false overrides blueprint true", bp: config.Blueprint{BlueprintName: "test-bp", ExportToClusterDirector: &enabled}, cmd: newCmd("false"), want: false},
		{name: "destroy command without the flag uses explicit false", bp: config.Blueprint{BlueprintName: "test-bp", ExportToClusterDirector: &disabled}, cmd: &cobra.Command{Use: "destroy"}, want: false},
		{name: "destroy command without the flag defaults to true", bp: validBp, cmd: &cobra.Command{Use: "destroy"}, want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isExportToClusterDirector(tc.bp, tc.cmd); got != tc.want {
				t.Errorf("isExportToClusterDirector() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCollectMetricsPreservesPresetExportToClusterDirector(t *testing.T) {
	cmd := &cobra.Command{Use: "deploy"}
	c := NewCollector(cmd, nil, SOURCE)
	c.blueprint = config.Blueprint{BlueprintName: "test-bp"}
	c.SetMetadata(EXPORT_TO_CLUSTER_DIRECTOR, "false")
	c.CollectMetrics(0, nil)
	if got, _ := c.GetMetadata(EXPORT_TO_CLUSTER_DIRECTOR); got != "false" {
		t.Errorf("CollectMetrics() overwrote preset EXPORT_TO_CLUSTER_DIRECTOR = %q, want %q", got, "false")
	}
}

func TestGetBlueprintMergesDeploymentFileExportToClusterDirector(t *testing.T) {
	dir := t.TempDir()
	bpPath := filepath.Join(dir, "bp.yaml")
	if err := os.WriteFile(bpPath, []byte("blueprint_name: test-bp\nvars:\n  project_id: p\n  deployment_name: d\n"), 0644); err != nil {
		t.Fatal(err)
	}
	depPath := filepath.Join(dir, "deployment.yaml")
	if err := os.WriteFile(depPath, []byte("export_to_cluster_director: false\nvars:\n  project_id: p\n"), 0644); err != nil {
		t.Fatal(err)
	}

	cmd := &cobra.Command{Use: "deploy"}
	cmd.Flags().StringP("deployment-file", "d", "", "")
	if err := cmd.Flags().Set("deployment-file", depPath); err != nil {
		t.Fatal(err)
	}

	bp := getBlueprint(cmd, []string{bpPath})
	if isExportToClusterDirector(bp, cmd) {
		t.Error("isExportToClusterDirector() = true when export_to_cluster_director: false is set in -d deployment.yaml, want false")
	}
}
