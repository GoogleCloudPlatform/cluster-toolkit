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

package orchestrator

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"hpc-toolkit/pkg/shell"

	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// Type identifies a workload job orchestrator platform.
type Type string

const (
	// TypeGKE selects the Google Kubernetes Engine job orchestrator.
	TypeGKE Type = "gke"
	// TypeK8s selects the generic / air-gapped Kubernetes job orchestrator.
	TypeK8s Type = "k8s"
)

// Detection holds the resolved orchestrator platform, pinned kubeconfig context, and diagnostic reason.
type Detection struct {
	Type            Type
	Forced          bool
	KubeContext     string
	ClusterName     string
	DanglingContext string
	Reason          string
}

// CommandRunner executes bounded local subprocess commands during provider probes.
type CommandRunner func(timeout time.Duration, name string, args ...string) shell.CommandResult

// KubeconfigLoader loads the merged client-go kubeconfig; injectable for hermetic tests.
type KubeconfigLoader func() (*clientcmdapi.Config, error)

// ProbeInput carries the loaded kubeconfig and CLI inputs passed to registered provider probes.
type ProbeInput struct {
	ClusterName string
	Location    string
	ProjectID   string
	Config      *clientcmdapi.Config
	AirGapped   bool
	Getenv      func(string) string
	Runner      CommandRunner
}

// Factory constructs a JobOrchestrator configured with det.
type Factory func(det Detection) JobOrchestrator

// ProviderSpec binds an orchestrator Type to its prerequisites, context resolver, detection probe, and factory.
type ProviderSpec struct {
	Type           Type
	Prerequisites  []PrereqKind
	ResolveContext func(cfg *clientcmdapi.Config, clusterName, location, projectID string) (contextName string, kubeCtx *clientcmdapi.Context, resolvedCluster string, ok bool)
	Probe          func(in ProbeInput) (Detection, bool)
	Factory        Factory
}

var (
	registryMu    sync.RWMutex
	providerSpecs = make(map[Type]ProviderSpec)
	providerOrder []Type
)

// RegisterProvider registers a workload orchestrator provider specification.
func RegisterProvider(spec ProviderSpec) {
	if spec.Type == "" || spec.Factory == nil {
		panic("orchestrator.RegisterProvider requires non-empty Type and non-nil Factory")
	}
	spec.Prerequisites = slices.Clone(spec.Prerequisites)
	registryMu.Lock()
	defer registryMu.Unlock()
	if _, exists := providerSpecs[spec.Type]; !exists {
		providerOrder = append(providerOrder, spec.Type)
	}
	providerSpecs[spec.Type] = spec
}

func unregisterProviderForTest(t Type) {
	registryMu.Lock()
	defer registryMu.Unlock()
	delete(providerSpecs, t)
	providerOrder = slices.DeleteFunc(providerOrder, func(x Type) bool { return x == t })
}

func snapshotProviders() []ProviderSpec {
	registryMu.RLock()
	defer registryMu.RUnlock()
	out := make([]ProviderSpec, 0, len(providerOrder))
	for _, t := range providerOrder {
		if spec, ok := providerSpecs[t]; ok {
			out = append(out, spec)
		}
	}
	return out
}

// RegisteredTypes returns the sorted list of registered orchestrator types.
func RegisteredTypes() []Type {
	registryMu.RLock()
	defer registryMu.RUnlock()
	return slices.Sorted(maps.Keys(providerSpecs))
}

// NewJobOrchestrator instantiates the JobOrchestrator registered for det.Type.
func NewJobOrchestrator(det Detection) (JobOrchestrator, error) {
	registryMu.RLock()
	spec, ok := providerSpecs[det.Type]
	registryMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unsupported orchestrator type %q (registered: %v)", det.Type, RegisteredTypes())
	}
	return spec.Factory(det), nil
}

var ValidPriorityClasses = []string{"very-low", "low", "medium", "high", "very-high"}

type PathwaysJobDefinition struct {
	// Core Pathways Images
	// Defaults: us-docker.pkg.dev/cloud-tpu-v2-images/pathways/{proxy_server,server}:latest, or, with the public
	// colocated Python sidecar, the cloud-pathways images of the sidecar's release. WorkerImage defaults to ServerImage.
	ProxyServerImage string
	ServerImage      string
	WorkerImage      string

	// Pathways specific configurations
	Headless         bool   // Default: false
	DeploySPS        bool   // Default: false
	RunSPSWorkload   string // SPS instance (JobSet name or endpoint) to run the workload on
	GCSLocation      string // Required for Pathways jobs.
	ElasticSlices    int    // Default: 0
	MaxSliceRestarts int    // Default: 0 (4000 for ElasticSlices > 0 or Headless; 1000000 for DeploySPS)

	// Custom Arguments for Pathways components
	ProxyArgs  string // Default: ""
	ServerArgs string // Default: ""
	WorkerArgs string // Default: ""

	// Custom Environment Variables for Pathways components
	ProxyEnv  map[string]string
	ServerEnv map[string]string
	WorkerEnv map[string]string

	// Pathways-specific sidecars
	ColocatedPythonSidecarImage string // Default: ""

	HeadNodePool string // Resolved node pool to use for the Pathways head job.
}

// HasMode reports whether any Pathways execution mode flag is set.
func (p PathwaysJobDefinition) HasMode() bool {
	return p.RunSPSWorkload != "" || p.DeploySPS || p.Headless
}

// RunsWorkloadContainer reports whether pathways-head runs the user's workload container
// (false for --pathways-headless and --pathways-deploy-sps).
func (p PathwaysJobDefinition) RunsWorkloadContainer() bool {
	return !p.Headless && !p.DeploySPS
}

// HasColocatedSidecar reports whether a colocated Python sidecar image is configured.
func (p PathwaysJobDefinition) HasColocatedSidecar() bool {
	return strings.TrimSpace(p.ColocatedPythonSidecarImage) != ""
}

// NoMountTargetError returns the error for passing --mount to a Pathways job mode whose
// default template runs no container that mounts user volumes, or nil when
// RunsWorkloadContainer reports true.
func (p PathwaysJobDefinition) NoMountTargetError() error {
	if p.DeploySPS {
		return fmt.Errorf("--mount requires --pathways-colocated-python-sidecar-image when used with --pathways-deploy-sps (SPS servers have no workload container, and TPU workers mount user volumes only when a colocated Python sidecar is enabled); to mount volumes on a workload targeting the SPS instance, pass --mount with in-cluster --pathways-run-sps-workload (--image or --base-image), or customize pathways_jobset.tmpl via --gke-custom-templates-path")
	}
	if p.Headless {
		return fmt.Errorf("--mount requires --pathways-colocated-python-sidecar-image when used with --pathways-headless (headless Pathways jobs have no workload container on pathways-head, and TPU workers mount user volumes only when a colocated Python sidecar is enabled), or customize pathways_jobset.tmpl via --gke-custom-templates-path")
	}
	return nil
}

type VolumeDefinition struct {
	Name      string
	Source    string // The raw <src>
	MountPath string // The <dest>
	Type      string // "gcsfuse", "hostPath", "pvc"
	ReadOnly  bool
}

type JobDefinition struct {
	ImageName       string
	BaseImage       string
	BuildContext    string
	Platform        string
	CommandToRun    string
	ComputeType     string
	MachineType     string
	DryRunManifest  string
	ProjectID       string
	ClusterName     string
	ClusterLocation string
	GKENamespace    string

	WorkloadName   string
	KueueQueueName string
	NumSlices      int
	NodesPerSlice  int
	// NumNodesSpecified reports that --num-nodes was explicitly passed on the CLI.
	NumNodesSpecified             bool
	CPURequest                    string // Optional Kubernetes CPU request quantity for CPU-only workloads (e.g. "8", "4500m").
	MemoryRequest                 string // Optional Kubernetes memory request quantity for CPU-only workloads (e.g. "64Gi", "200G").
	MaxRestarts                   int
	TtlSecondsAfterFinished       int
	TerminationGracePeriodSeconds int

	PlacementPolicy    string
	NodeConstraint     map[string]string
	Affinity           map[string]string
	PodFailurePolicy   map[string]interface{}
	RestartOnExitCodes []int

	ImagePullSecrets      string
	ServiceAccountName    string
	Topology              string
	GKEScheduler          string
	AwaitJobCompletion    bool
	UseParallelContainers bool
	Timeout               string
	PriorityClassName     string
	GKENAPProvisioning    string
	GKENAPReservation     string

	// ImagePullSecretsSpecified reports that ImagePullSecrets was given explicitly, possibly empty, and must be
	// used as is instead of discovering secrets.
	ImagePullSecretsSpecified bool

	// Pathways-specific fields
	IsPathwaysJob bool
	Pathways      PathwaysJobDefinition // Embedded struct for Pathways-specific args

	// Multi-Tier Checkpointing (MTC)
	GKEMTCEnabled          bool
	GKEMTCRamdiskDirectory string

	MLDiagnosticsEnabled bool
	MLDiagnosticsImage   string
	// MLDiagnosticsImageSpecified reports that MLDiagnosticsImage was given explicitly, possibly empty; an explicit
	// empty value ignores GCLUSTER_TELEMETRY_IMAGE (GKE then uses the managed webhook).
	MLDiagnosticsImageSpecified bool
	MLDiagnosticsTelemetryPort  int

	GkeCustomTemplatesPath string

	RawMounts []string
	Env       map[string]string

	Verbose bool
}

type JobStatus struct {
	Name           string
	Status         string
	CreationTime   string
	CompletionTime string
}

type ListOptions struct {
	ProjectID       string
	ClusterName     string
	ClusterLocation string
	GKENamespace    string
	// Filters
	Status       string
	NameContains string
}

type CancelOptions struct {
	ProjectID       string
	ClusterName     string
	ClusterLocation string
	GKENamespace    string
}

type LogsOptions struct {
	ProjectID       string
	ClusterName     string
	ClusterLocation string
	GKENamespace    string
	Follow          bool
	MainOnly        *bool
}

// InspectOptions defines configuration for GKE cluster diagnostic sweeps.
type InspectOptions struct {
	ProjectID       string
	ClusterName     string
	ClusterLocation string
	GKENamespace    string
	WorkloadName    string
	OutputPath      string
	Show            bool
	Filter          string // component filter (e.g., "pathways-sps")
}

// JobOrchestrator defines the interface to interact with job orchestrators like GKE.
type JobOrchestrator interface {
	// Initialize fetches cluster metadata and resolves the cluster location.
	Initialize(clusterName, location, projectID string) (resolvedLocation string, err error)
	SubmitJob(job JobDefinition) error
	ListJobs(opts ListOptions) ([]JobStatus, error)
	CancelJob(name string, opts CancelOptions) error
	GetJobLogs(name string, opts LogsOptions) (string, error)
	InspectCluster(opts InspectOptions) error
}

type ClusterStatus struct {
	Name     string
	Location string
	Status   string
}

type VolumeStatus struct {
	Name    string
	Type    string
	Cluster string
}

type ClusterOrchestrator interface {
	ListEnvironments(opts ListOptions) ([]ClusterStatus, error)
	GetClusterInfo(name string, opts ListOptions) (string, error)
	DescribeEnvironment(name string, opts ListOptions) (string, error)
	ListVolumes(opts ListOptions) ([]VolumeStatus, error)
}

func hasPathwaysFields(job JobDefinition) bool {
	p := job.Pathways
	if job.IsPathwaysJob || p.DeploySPS || p.Headless || p.ElasticSlices != 0 || p.MaxSliceRestarts != 0 {
		return true
	}
	if len(p.ProxyEnv) > 0 || len(p.ServerEnv) > 0 || len(p.WorkerEnv) > 0 {
		return true
	}
	return cmp.Or(
		strings.TrimSpace(p.RunSPSWorkload),
		strings.TrimSpace(p.ProxyServerImage),
		strings.TrimSpace(p.ServerImage),
		strings.TrimSpace(p.WorkerImage),
		strings.TrimSpace(p.GCSLocation),
		strings.TrimSpace(p.ColocatedPythonSidecarImage),
		strings.TrimSpace(p.HeadNodePool),
		strings.TrimSpace(p.ProxyArgs),
		strings.TrimSpace(p.ServerArgs),
		strings.TrimSpace(p.WorkerArgs),
	) != ""
}

// ValidateK8sSubmitJob rejects GKE-only submission options before cluster/image operations in TypeK8s mode.
func ValidateK8sSubmitJob(job JobDefinition) error {
	if hasPathwaysFields(job) {
		return fmt.Errorf("Pathways workloads (--pathways) require GKE mode; they are not supported in Kubernetes (k8s) mode")
	}
	if sched := strings.TrimSpace(job.GKEScheduler); strings.HasPrefix(strings.ToLower(sched), "gke.io/") {
		return fmt.Errorf("--gke-scheduler %q is a GKE-specific scheduler and is not supported in Kubernetes (k8s) mode", sched)
	}
	if strings.TrimSpace(job.PlacementPolicy) != "" {
		return fmt.Errorf("--placement-policy is a GCE/GKE-specific flag and is not supported in Kubernetes (k8s) mode; use --node-constraint for custom node labels")
	}
	if job.GKEMTCEnabled || strings.TrimSpace(job.GKEMTCRamdiskDirectory) != "" {
		return fmt.Errorf("Multi-Tier Checkpointing (--gke-mtc-enabled / --gke-mtc-ramdisk-dir) is a GKE-only feature and is not supported in Kubernetes (k8s) mode")
	}
	if strings.TrimSpace(job.GKENAPProvisioning) != "" || strings.TrimSpace(job.GKENAPReservation) != "" {
		return fmt.Errorf("GKE Node Auto-Provisioning (--gke-nap-provisioning / --gke-nap-reservation) is a GKE-only feature and is not supported in Kubernetes (k8s) mode")
	}
	for _, raw := range job.RawMounts {
		src, _, _ := strings.Cut(strings.TrimSpace(raw), ";")
		lowerSrc := strings.ToLower(strings.TrimSpace(src))
		if strings.HasPrefix(lowerSrc, "gs://") {
			return fmt.Errorf("GCS mounts (%q) require GKE mode and are not supported in Kubernetes (k8s) mode; use nfs://, a Kubernetes PVC, or a host path instead", src)
		}
		if strings.HasPrefix(lowerSrc, "filestore://") {
			return fmt.Errorf("Filestore mounts (%q) require GKE mode and are not supported in Kubernetes (k8s) mode; use nfs://, a Kubernetes PVC, or a host path instead", src)
		}
	}
	return nil
}
