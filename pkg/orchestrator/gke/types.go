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
	"encoding/json"
	"fmt"
	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/filestore/apiv1/filestorepb"
	"github.com/google/safetext/yamltemplate"
	crm "google.golang.org/api/cloudresourcemanager/v1"
	compute "google.golang.org/api/compute/v1"
	iamapi "google.golang.org/api/iam/v1"
	"google.golang.org/api/option"
	gcs "google.golang.org/api/storage/v1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

const (
	// tpuTopologyLabel is the GKE label for TPU topology.
	tpuTopologyLabel = k8s.GKETPUTopologyLabel
	// tpuSliceLabelPrefix and tpuPartitionLabelPrefix identify GKE TPU slice and TPU 7x partition topology labels.
	tpuSliceLabelPrefix     = "cloud.google.com/gke-tpu-slice-"
	tpuPartitionLabelPrefix = "cloud.google.com/gke-tpu-partition-"
	// nodePoolLabel is the GKE label for the node pool name.
	nodePoolLabel = k8s.GKENodePoolLabel
	// machineFamilyLabel is the GKE label selecting a GCE machine family (used by NAP).
	machineFamilyLabel = "cloud.google.com/machine-family"
	// computeClassLabel is the GKE label selecting a custom ComputeClass.
	computeClassLabel = "cloud.google.com/compute-class"
	// placementPolicyNameLabel selects nodes carrying a named GCE compact placement or workload policy.
	placementPolicyNameLabel = "cloud.google.com/placement-policy-name"
	// placementGroupLabel is the GKE-managed compact placement group identifier used by NAP.
	placementGroupLabel = "cloud.google.com/gke-placement-group"
	// multitierCheckpointCSIDriver is the CSI driver for Multi-Tier Checkpointing (MTC).
	multitierCheckpointCSIDriver = "multitier-checkpoint.csi.storage.gke.io"
)

// checkpointConfigurationGVR defines the GroupVersionResource for GKE CheckpointConfiguration resources.
var checkpointConfigurationGVR = schema.GroupVersionResource{
	Group:    "checkpointing.gke.io",
	Version:  "v1",
	Resource: "checkpointconfigurations",
}

// namespaceGVR defines the GroupVersionResource for core Kubernetes Namespace resources.
var namespaceGVR = schema.GroupVersionResource{
	Group:    "",
	Version:  "v1",
	Resource: "namespaces",
}

// jobSetGVR defines the GroupVersionResource for JobSet resources.
var jobSetGVR = schema.GroupVersionResource{
	Group:    "jobset.x-k8s.io",
	Version:  "v1alpha2",
	Resource: "jobsets",
}

// podGVR defines the GroupVersionResource for core Kubernetes Pod resources.
var podGVR = schema.GroupVersionResource{
	Group:    "",
	Version:  "v1",
	Resource: "pods",
}

// daemonsetGVR defines the GroupVersionResource for apps/v1 DaemonSet resources.
var daemonsetGVR = schema.GroupVersionResource{
	Group:    "apps",
	Version:  "v1",
	Resource: "daemonsets",
}

var jobGVR = schema.GroupVersionResource{
	Group:    "batch",
	Version:  "v1",
	Resource: "jobs",
}

var cronJobGVR = schema.GroupVersionResource{
	Group:    "batch",
	Version:  "v1",
	Resource: "cronjobs",
}

var deploymentGVR = schema.GroupVersionResource{
	Group:    "apps",
	Version:  "v1",
	Resource: "deployments",
}

var statefulSetGVR = schema.GroupVersionResource{
	Group:    "apps",
	Version:  "v1",
	Resource: "statefulsets",
}

var pvcGVR = schema.GroupVersionResource{
	Group:    "",
	Version:  "v1",
	Resource: "persistentvolumeclaims",
}

var pvGVR = schema.GroupVersionResource{
	Group:    "",
	Version:  "v1",
	Resource: "persistentvolumes",
}

var serviceGVR = schema.GroupVersionResource{
	Group:    "",
	Version:  "v1",
	Resource: "services",
}

var crdGVR = schema.GroupVersionResource{
	Group:    "apiextensions.k8s.io",
	Version:  "v1",
	Resource: "customresourcedefinitions",
}

var endpointSliceGVR = schema.GroupVersionResource{
	Group:    "discovery.k8s.io",
	Version:  "v1",
	Resource: "endpointslices",
}

var priorityClassGVR = schema.GroupVersionResource{
	Group:    "scheduling.k8s.io",
	Version:  "v1",
	Resource: "priorityclasses",
}

var limitRangeGVR = schema.GroupVersionResource{
	Group:    "",
	Version:  "v1",
	Resource: "limitranges",
}

var resourceQuotaGVR = schema.GroupVersionResource{
	Group:    "",
	Version:  "v1",
	Resource: "resourcequotas",
}

var storageClassGVR = schema.GroupVersionResource{
	Group:    "storage.k8s.io",
	Version:  "v1",
	Resource: "storageclasses",
}

var csiDriverGVR = schema.GroupVersionResource{
	Group:    "storage.k8s.io",
	Version:  "v1",
	Resource: "csidrivers",
}

func kueueGVR(version, resource string) schema.GroupVersionResource {
	return schema.GroupVersionResource{
		Group:    "kueue.x-k8s.io",
		Version:  version,
		Resource: resource,
	}
}

// HTTPClient abstracts HTTP GET calls for testability and thread safety.
type HTTPClient interface {
	Get(url string) (*http.Response, error)
}

type Executor interface {
	ExecuteCommand(name string, args ...string) shell.CommandResult
	ExecuteCommandWithTimeout(timeout time.Duration, name string, args ...string) shell.CommandResult
	ExecuteCommandStream(name string, args ...string) error
}

// KubeClient defines the interface for specific Kubernetes API operations needed by the orchestrator.
type KubeClient interface {
	ListWorkloads(namespace string, workloadName string) ([]string, error)
	DeleteJobSet(namespace string, name string) error
	ListJobSets(namespace string, labelSelector string) ([]orchestrator.JobStatus, error)
	GetCurrentNamespace(clusterName, location, projectID string) (string, error)
	// An empty namespace means cluster-scoped.
	ListResources(gvr schema.GroupVersionResource, namespace, labelSelector, fieldSelector string) ([]unstructured.Unstructured, error)
	GetResource(gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error)
	// A nil pre deletes unconditionally.
	DeleteResource(gvr schema.GroupVersionResource, namespace, name string, pre *metav1.Preconditions) error
	// ApplyResource applies obj using Server-Side Apply (fieldManager="gcluster", force=true).
	// An empty namespace means cluster-scoped.
	ApplyResource(gvr schema.GroupVersionResource, namespace string, obj *unstructured.Unstructured) error
	// ResolveGVR resolves an unknown GroupVersionKind to its GroupVersionResource and scope via single-GV discovery.
	ResolveGVR(gvk schema.GroupVersionKind) (schema.GroupVersionResource, bool, error)
}

type MachineTypeClient interface {
	GetMachineType(project, zone, machineType string) (*compute.MachineType, error)
}

type DefaultMachineTypeClient struct{}

func (c DefaultMachineTypeClient) GetMachineType(project, zone, machineType string) (*compute.MachineType, error) {
	return config.GetMachineType(project, zone, machineType)
}

// DefaultKubeClient implements KubeClient using the actual dynamic client.
type DefaultKubeClient struct {
	dynClient        dynamic.Interface
	discClient       gvrDiscoverer
	gvrCache         *gvrDiscoveryCache
	kubeconfigLoader orchestrator.KubeconfigLoader
	jobSetEnabled    func() bool
}

type DefaultExecutor struct{}

// MachineAcceleratorCap describes an accelerator type and count attached to a GCE machine type.
type MachineAcceleratorCap struct {
	Count int    `json:"guestAcceleratorCount"`
	Type  string `json:"guestAcceleratorType"`
}

// MachineTypeCap holds GCE machine type capacity metadata resolved from Compute Engine.
type MachineTypeCap struct {
	Accelerators []MachineAcceleratorCap `json:"accelerators"`
	GuestCpus    int                     `json:"guestCpus"`
	MemoryMb     int                     `json:"memoryMb"`
}

// cachedTopology stores a resolved topology and whether dynamic slicing was active for that lookup.
type cachedTopology struct {
	topology         string
	isDynamicSlicing bool
}

// resourcePolicyCacheEntry records a terminal resource-policy lookup result for the submission session.
// A zero-value entry represents a confirmed 404 NotFound; a non-nil err caches ErrResourcePolicyPermissionDenied.
type resourcePolicyCacheEntry struct {
	policy *GCEWorkloadPolicy
	err    error
}

// submissionSession holds per-submission transient state reset at the start of every SubmitJob call.
// Keeping these fields isolated ensures reused GKEOrchestrator instances never leak stale inventory,
// add-on decisions, slicing flags, or cluster-scoped caches across submissions.
type submissionSession struct {
	capacity                    ClusterCapacity
	acceleratorToMachineType    map[string]string
	resolvedHeadNodePool        string
	machineTypeToThreadsPerCore map[string]string
	capacityResolved            bool
	capacityLocation            string
	dynamicSlicingCache         map[string]bool
	staticSlicingCache          map[string]bool
	topologyCache               map[string]cachedTopology
	discoveredTopologiesCache   map[string]map[string]bool
	resourcePolicyCache         map[string]resourcePolicyCacheEntry
	slicingTopologiesChecked    bool
	slicingTopologiesDetected   bool
	sliceAdmissionCheckChecked  bool
	sliceAdmissionCheckDetected bool
	// sliceAdmissionChecks maps each accelerator.gke.io/slice AdmissionCheck name to whether Active=True.
	sliceAdmissionChecks    map[string]bool
	localQueueClusterQueues map[string]string
	kueueAPIVer             string
	kueueTopologyAPIVer     string
	// inspectedPVCs caches per-submit PVC metadata inspected during ValidateClusterMounts.
	inspectedPVCs  map[string]pvcInspectResult
	nfsAuthChecked bool
	// inventory caches pure-Kubernetes node, slice, and label-scheme discovery results for the current run.
	inventory *k8s.Inventory
	// addons caches the resolved 3-state JobSet/Kueue matrix once per submission.
	addons       addonPlan
	githubProbed bool
	githubOnline bool
	// jobSetAPI* caches the lightweight /apis/jobset.x-k8s.io probe per kubeContext on 403 fallback paths.
	jobSetAPIProbed  bool
	jobSetAPIPresent bool
	jobSetAPIContext string
	// tpuSliceAPI* caches the lightweight /apis/slice.tpu.google.com probe per kubeContext when inventory is nil.
	tpuSliceAPIChecked bool
	tpuSliceAPIPresent bool
	tpuSliceAPIContext string
	// resourceFlavorsCached caches successful cluster-wide LIST resourceflavors results for the session.
	resourceFlavorsCached bool
	resourceFlavors       []unstructured.Unstructured
}

func newSubmissionSession() submissionSession {
	return submissionSession{
		acceleratorToMachineType:  make(map[string]string),
		dynamicSlicingCache:       make(map[string]bool),
		staticSlicingCache:        make(map[string]bool),
		topologyCache:             make(map[string]cachedTopology),
		discoveredTopologiesCache: make(map[string]map[string]bool),
		resourcePolicyCache:       make(map[string]resourcePolicyCacheEntry),
		localQueueClusterQueues:   make(map[string]string),
		inspectedPVCs:             make(map[string]pvcInspectResult),
	}
}

type GKEOrchestrator struct {
	mode         orchestrator.Type
	executor     Executor
	projectID    string
	clusterZones []string
	clusterDesc  gkeCluster
	// dynClient and kubeClient are initialized and mutated from a single goroutine;
	// concurrent read fan-outs receive an already-resolved KubeClient value.
	dynClient         dynamic.Interface
	discClient        gvrDiscoverer
	gvrCache          *gvrDiscoveryCache
	kubeClient        KubeClient
	namespace         string
	machineTypeClient MachineTypeClient
	machineCapMu      sync.RWMutex
	machineCapCache   map[string]MachineTypeCap
	kueueVersionMu    sync.Mutex
	napEnabled        bool
	napLimits         map[string]int64
	submissionSession
	gkeCustomTemplatesPath string
	httpClient             HTTPClient
	httpOnce               sync.Once
	// kubeconfigLoader reads the merged kubeconfig. nil means the default
	// client-go loading rules (KUBECONFIG env or ~/.kube/config).
	kubeconfigLoader orchestrator.KubeconfigLoader
	// kubeContext is the context set by configureKubectl; all kubectl and dynamic-client calls use it.
	kubeContext      string
	dynClientManaged bool
	dynClientContext string
	// probed* caches the verified client-go REST config and HTTP transport from probeContext
	// so getDynamicClient reuses the same HTTP/2 pool and exec-plugin token cache.
	probedContext    string
	probedRestCfg    *rest.Config
	probedHTTPClient *http.Client
	// contextProber and probeHardTimeout allow hermetic testing of context liveness probing.
	contextProber           contextProber
	probeHardTimeout        time.Duration
	k8sCluster              string
	preflightClient         storagePreflightClient
	clusterDescriber        gkeClusterDescriber
	resourcePolicyDescriber gceResourcePolicyDescriber
	// connectivity lazily probes outbound GitHub reachability once per run when an add-on install is considered.
	connectivity *connectivityChecker
	// isInteractiveFunc and promptLineFunc allow race-free test injection of TTY detection and 3-way prompt reads.
	isInteractiveFunc func() bool
	promptLineFunc    func(string) (string, bool)
	// sliceTeardownTimeout, sliceTeardownInterval, and sleepFunc allow hermetic testing of CancelJob slice teardown wait.
	sliceTeardownTimeout  time.Duration
	sliceTeardownInterval time.Duration
	sleepFunc             func(time.Duration)
}

// gceTPUHardwareResolver implements k8s.TPUHardwareResolver using GCE machine-type conventions.
type gceTPUHardwareResolver struct{}

type gceTPUFamilySpec struct {
	canonical      string
	normTokens     []string
	shorthandBases []string
	tpu7xChipRules bool
}

// Types for GetClusterInfo unmarshaling
type gkeNodePool struct {
	Name   string `json:"name"`
	Config struct {
		MachineType string `json:"machineType"`
	} `json:"config"`
	Count  int    `json:"count"`
	Status string `json:"status"`
}

type gkeClusterDescribe struct {
	Name      string        `json:"name"`
	Location  string        `json:"location"`
	NodePools []gkeNodePool `json:"nodePools"`
}

func (c gkeClusterDescribe) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Cluster Resource Summary for: %s\n", c.Name)
	fmt.Fprintf(&sb, "Location: %s\n", c.Location)
	sb.WriteString("------------------------------------------\n")
	for _, np := range c.NodePools {
		fmt.Fprintf(&sb, "NodePool: %s\n", np.Name)
		fmt.Fprintf(&sb, "  MachineType: %s\n", np.Config.MachineType)
		if np.Count > 0 {
			fmt.Fprintf(&sb, "  Count: %d\n", np.Count)
		}
		fmt.Fprintf(&sb, "  Status: %s\n", np.Status)
		sb.WriteString("\n")
	}
	return sb.String()
}

// permissionCheck is one `kubectl auth can-i <verb> <resource>` query.
type permissionCheck struct {
	verb     string
	resource string
}

type SchedulingOptions struct {
	PlacementPolicy     string
	Topology            string
	Scheduler           string
	MachineType         string
	IsTPU               bool
	IsNAP               bool
	ClusterNAPEnabled   bool
	PinCPUMachine       bool
	ExcludeAccelerators bool
	NodeAffinityLabels  map[string]string
	ExcludedNodePools   []string
	IsDynamicSlicing    bool
	IsStaticSlicing     bool
	OmitGKENodePool     bool
}

type JobProfile struct {
	IsCPUMachine bool
	IsTPU        bool
	// CapacityCount holds effective vCPUs (already adjusted via getEffectiveCPUs) when IsCPUMachine is true.
	CapacityCount       int
	MemoryMb            int
	AllocatableCPUMilli int64
	GPUResourceName     string
	K8sPool             *k8s.PoolCapacity
}

type ManifestOptions struct {
	WorkloadName                  string
	FullImageName                 string
	CommandToRun                  string
	ComputeType                   string
	MachineType                   string
	CPURequest                    string
	MemoryRequest                 string
	ProjectID                     string
	ClusterName                   string
	ClusterLocation               string
	KueueQueueName                string
	NumSlices                     int
	NodesPerSlice                 int
	ParallelContainers            int
	MaxRestarts                   int
	TtlSecondsAfterFinished       int
	TerminationGracePeriodSeconds int
	NodeSelector                  string
	Affinity                      string
	PodFailurePolicy              string
	ImagePullSecrets              string
	ServiceAccountName            string
	WorkloadLabels                string
	PodLabels                     string
	TopologyAnnotation            string
	Topology                      string
	PathwaysInstanceType          string
	SchedulerName                 string
	SchedulingGates               string
	Tolerations                   string
	AwaitJobCompletion            bool
	PriorityClassName             string
	VolumesYAML                   string
	VolumeMountsYAML              string
	GCSFuseEnabled                bool
	IsDynamicSlicing              bool
	IsStaticSlicing               bool
	DynamicTPUSlice               bool
	IsCPUMachine                  bool
	OmitGKENodePool               bool
	K8sPool                       *k8s.PoolCapacity
	Pathways                      orchestrator.PathwaysJobDefinition
	IsPathwaysJob                 bool
	GKEMTCEnabled                 bool
	GKEMTCRamdiskDirectory        string
	MLDiagnosticsEnabled          bool
	TelemetryCollectorImage       string
	TelemetryCollectorPort        int
	Verbose                       bool
	Env                           map[string]string
	AdditionalManifests           []string
}

func (o ManifestOptions) isFractionalCPU() bool {
	return o.IsCPUMachine && !o.IsPathwaysJob && (o.CPURequest != "" || o.MemoryRequest != "")
}

// StorageManager handles parsing and validation of storage mounts.
type StorageManager struct {
	orchestrator    *GKEOrchestrator
	getFilestoreIP  func(ctx context.Context, projectID, location, nameOrIP string, isIP bool) (string, string, int64, error)
	filestoreClient filestoreClient
	instancesCache  []*filestorepb.Instance
	now             func() time.Time // stamps last-claimed-at; nil means time.Now
}

type pvcInspectResult struct {
	volumeName       string
	storageClassName string
	provisioner      string
}

type userPVCRequest struct {
	claim       string
	firstDest   string
	firstRWSrc  string
	firstRWDest string
	needsRW     bool
}

type pathwaysMountTargets struct {
	head   bool
	worker bool
	// customExtra is true when a custom pathways_jobset.tmpl attaches user volumes
	// to a pod role (head or worker) that the embedded template does not.
	customExtra bool
}

type storagePreflightClient interface {
	projectNumber(ctx context.Context, projectID string) (int64, error)
	projectIAMBindings(ctx context.Context, projectID string) ([]iamBinding, error)
	bucketIAMBindings(ctx context.Context, bucket string) ([]iamBinding, error)
	bucketLocation(ctx context.Context, bucket string) (bucketLocation, error)
	rolePermissions(ctx context.Context, role string) ([]string, error)
}

type gcpPreflightClient struct {
	storage *gcs.Service
	iam     func() (*iamapi.Service, error)
	crm     func() (*crm.Service, error)
}

type iamBinding struct {
	Role    string
	Members []string
}

// DataLocations is set only for custom dual-region buckets.
type bucketLocation struct {
	Location              string
	LocationType          string
	DataLocations         []string
	HierarchicalNamespace bool
}

type profileMount struct {
	Bucket             string
	Profile            string
	AnywhereCacheZones []string
	UsesAnywhereCache  bool
}

type roleResolver struct {
	client     storagePreflightClient
	cache      map[string][]string
	unreadable map[string]bool
}

// parsedMount is the normalized form of a single --mount string.
type parsedMount struct {
	Src        string
	Dest       string
	Options    string
	Profile    string
	SubPath    string
	Attributes map[string]string
	ReadOnly   bool
}

// mountSegments holds the optional segments parsed off a --mount string.
type mountSegments struct {
	RawProfile string
	ProfileSet bool
}

// mountBuildState maps generated PV/PVC keys -> Pod volume name to de-duplicate volumes within a job.
type mountBuildState struct {
	gatewayVolumeNames map[string]string
	pvcNeedsSidecar    map[string]bool
}

// MountInfo represents parsed volume mount options
type MountInfo struct {
	Name                string
	Source              string
	MountPath           string
	Type                string
	ReadOnly            bool
	Options             string
	SubPath             string
	NeedsGCSFuseSidecar bool
	Attributes          map[string]string
}

type GatewayMetadataParams struct {
	ManagedByLabel          string
	ManagedByValue          string
	StorageTypeLabel        string
	StorageType             string
	LastClaimedAtAnnotation string
	LastClaimedAt           string
	LastClaimedByAnnotation string
	LastClaimedBy           string
}

type filestoreTemplateParams struct {
	PVName    string
	PVCName   string
	Namespace string
	Share     string
	IP        string
	Capacity  string
	GatewayMetadataParams
}

type gcsFusePVPVCTemplateParams struct {
	PVName           string
	PVCName          string
	Namespace        string
	StorageClassName string
	Capacity         string
	VolumeHandle     string
	MountOptions     []string
	VolumeAttributes map[string]string
	GatewayMetadataParams
}

// existingGatewayPV keeps yaml-only tags on Spec (except NFS) so gatewaySpecHash's json.Marshal(pv.Spec)
// continues to hash Go field names and produce identical deterministic gateway PV/PVC names across upgrades.
type existingGatewayPV struct {
	Metadata struct {
		Labels            map[string]string `yaml:"labels"`
		DeletionTimestamp string            `yaml:"deletionTimestamp"`
	} `yaml:"metadata"`
	Spec struct {
		StorageClassName string   `yaml:"storageClassName"`
		MountOptions     []string `yaml:"mountOptions"`
		Capacity         struct {
			Storage string `yaml:"storage"`
		} `yaml:"capacity"`
		CSI *struct {
			VolumeHandle     string            `yaml:"volumeHandle"`
			VolumeAttributes map[string]string `yaml:"volumeAttributes"`
		} `yaml:"csi"`
		NFS *struct {
			Path     string `yaml:"path" json:"path,omitempty"`
			Server   string `yaml:"server" json:"server,omitempty"`
			ReadOnly bool   `yaml:"readOnly" json:"readOnly,omitempty"`
		} `yaml:"nfs" json:"nfs,omitempty"`
	} `yaml:"spec"`
	Status struct {
		Phase string `yaml:"phase"`
	} `yaml:"status"`
}

type FlavorCapacity struct {
	CPUs       int
	MemoryGi   int
	GPUs       int
	TPUs       int
	NodeLabels map[string]string
}

type ClusterCapacity struct {
	CPUs     int
	MemoryGi int
	GPUs     int
	TPUs     int
	Flavors  map[string]FlavorCapacity
}

// Types for GKE Container v1 cluster metadata JSON (in-process REST API and gcloud fallback).

type gkeAccelerator struct {
	AcceleratorCount json.Number `json:"acceleratorCount"`
	AcceleratorType  string      `json:"acceleratorType"`
}

type gkeAdvancedMachineFeatures struct {
	ThreadsPerCore string `json:"threadsPerCore"`
}

type gkeTaint struct {
	Key    string `json:"key"`
	Value  string `json:"value"`
	Effect string `json:"effect"`
}

type gkeReservationAffinity struct {
	ConsumeReservationType string   `json:"consumeReservationType,omitempty"`
	Key                    string   `json:"key,omitempty"`
	Values                 []string `json:"values,omitempty"`
}

type gkeNodePoolConfig struct {
	MachineType             string                      `json:"machineType"`
	Accelerators            []gkeAccelerator            `json:"accelerators"`
	AdvancedMachineFeatures *gkeAdvancedMachineFeatures `json:"advancedMachineFeatures,omitempty"`
	Taints                  []gkeTaint                  `json:"taints"`
	Labels                  map[string]string           `json:"labels,omitempty"`
	Spot                    bool                        `json:"spot,omitempty"`
	ReservationAffinity     *gkeReservationAffinity     `json:"reservationAffinity,omitempty"`
}

type gkeAutoscaling struct {
	Enabled           bool `json:"enabled"`
	MinNodeCount      int  `json:"minNodeCount"`
	MaxNodeCount      int  `json:"maxNodeCount"`
	TotalMaxNodeCount int  `json:"totalMaxNodeCount"`
}

// GCEWorkloadPolicy represents a Google Compute Engine workload resource policy.
type GCEWorkloadPolicy struct {
	Name                    string `json:"name"`
	Region                  string `json:"region"`
	AcceleratorTopology     string `json:"acceleratorTopology,omitempty"`
	AcceleratorTopologyMode string `json:"acceleratorTopologyMode,omitempty"`
	Type                    string `json:"type,omitempty"`
}

type gkePlacementPolicy struct {
	PolicyName              string `json:"policyName,omitempty"`
	AcceleratorTopologyMode string `json:"acceleratorTopologyMode,omitempty"`
	Type                    string `json:"type,omitempty"`
	TpuTopology             string `json:"tpuTopology,omitempty"`
}

type gkeJobNodePool struct {
	Name             string              `json:"name"`
	Config           gkeNodePoolConfig   `json:"config"`
	InitialNodeCount int                 `json:"initialNodeCount"`
	Locations        []string            `json:"locations,omitempty"`
	Autoscaling      gkeAutoscaling      `json:"autoscaling"`
	PlacementPolicy  *gkePlacementPolicy `json:"placementPolicy,omitempty"`
}

type gkeResourceLimit struct {
	ResourceType string `json:"resourceType"`
	Maximum      int64  `json:"maximum,string"`
}

type gkeClusterAutoscaling struct {
	EnableNodeAutoprovisioning bool               `json:"enableNodeAutoprovisioning"`
	ResourceLimits             []gkeResourceLimit `json:"resourceLimits"`
	AutoprovisioningLocations  []string           `json:"autoprovisioningLocations,omitempty"`
}

type gkeCluster struct {
	Locations                   []string                     `json:"locations"`
	NodePools                   []gkeJobNodePool             `json:"nodePools"`
	Autoscaling                 gkeClusterAutoscaling        `json:"autoscaling"`
	ControlPlaneEndpointsConfig *controlPlaneEndpointsConfig `json:"controlPlaneEndpointsConfig,omitempty"`
	AddonsConfig                *gkeAddonsConfig             `json:"addonsConfig,omitempty"`
	// Endpoint is the legacy top-level control-plane endpoint (IP, or DNS host when IP endpoints are disabled).
	Endpoint             string                   `json:"endpoint,omitempty"`
	MasterAuth           *gkeMasterAuth           `json:"masterAuth,omitempty"`
	PrivateClusterConfig *gkePrivateClusterConfig `json:"privateClusterConfig,omitempty"`
}

type gkeMasterAuth struct {
	// ClusterCaCertificate is the base64-encoded PEM CA bundle of the control plane.
	ClusterCaCertificate string `json:"clusterCaCertificate,omitempty"`
}

type gkePrivateClusterConfig struct {
	PublicEndpoint  string `json:"publicEndpoint,omitempty"`
	PrivateEndpoint string `json:"privateEndpoint,omitempty"`
}

type gkeAddonsConfig struct {
	HighScaleCheckpointingConfig *gkeHighScaleCheckpointingConfig `json:"highScaleCheckpointingConfig,omitempty"`
	SliceControllerConfig        *gkeSliceControllerConfig        `json:"sliceControllerConfig,omitempty"`
}

type gkeHighScaleCheckpointingConfig struct {
	Enabled bool `json:"enabled"`
}

type gkeSliceControllerConfig struct {
	Enabled bool `json:"enabled"`
}

type controlPlaneEndpointsConfig struct {
	DnsEndpointConfig *dnsEndpointConfig `json:"dnsEndpointConfig,omitempty"`
	IPEndpointsConfig *ipEndpointsConfig `json:"ipEndpointsConfig,omitempty"`
}

type ipEndpointsConfig struct {
	Enabled              *bool  `json:"enabled,omitempty"`
	EnablePublicEndpoint bool   `json:"enablePublicEndpoint,omitempty"`
	PublicEndpoint       string `json:"publicEndpoint,omitempty"`
	PrivateEndpoint      string `json:"privateEndpoint,omitempty"`
}

type dnsEndpointConfig struct {
	AllowExternalTraffic bool   `json:"allowExternalTraffic,omitempty"`
	Endpoint             string `json:"endpoint,omitempty"`
}

// Types for JobSet status unmarshaling

type JobSetCondition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	LastTransitionTime string `json:"lastTransitionTime"`
}

type JobSetStatus struct {
	Spec struct {
		Suspend bool `json:"suspend"`
	} `json:"spec"`
	Status struct {
		Conditions []JobSetCondition `json:"conditions"`
	} `json:"status"`
}

type jobSetInfo struct {
	terminalState   string
	suspended       bool
	firstJob        string
	expectedPods    int
	expectedStreams int
	queried         bool
	isBatchJob      bool
}

func (info jobSetInfo) terminal() bool {
	return info.terminalState == "Completed" || info.terminalState == "Failed"
}

type ContainerData struct {
	Name          string
	ResourcesYAML string
}

// EnvVar represents a custom environment variable key-value pair.
type EnvVar struct {
	// Name is the environment variable key.
	Name string
	// Value is the environment variable value.
	Value string
}

// EnvVars is the env list rendered into one container. The embedded workload templates call Has on the Env and
// Pathways*Env fields to skip a default the user sets, so data rendered by those templates must expose them as
// EnvVars.
type EnvVars []EnvVar

// Has reports whether the list sets the variable name.
func (e EnvVars) Has(name string) bool {
	return slices.ContainsFunc(e, func(v EnvVar) bool { return v.Name == name })
}

type jobSetTemplateData struct {
	WorkloadName string
	// Namespace is the namespace resolved for the submission; rendered as metadata.namespace so a saved manifest
	// applies to the same namespace as the PV/PVC documents appended to it. Empty when unresolved (dry-run offline).
	Namespace                     string
	ClusterName                   string
	Containers                    []ContainerData
	ProjectID                     string
	KueueQueueName                string
	TtlSecondsAfterFinished       int
	TerminationGracePeriodSeconds int
	MaxRestarts                   int
	NumSlices                     int
	NodesPerSlice                 int
	WorkerBackoffLimit            int
	WorkerBackoffLimitPerIndex    int
	PathwaysInstanceType          string
	CommandToRun                  string
	ResourcesString               string
	ProxyArgsList                 []string
	ServerArgsList                []string
	WorkerArgsList                []string
	FullImageName                 string
	Command                       []string
	ResourcesYAML                 string
	AcceleratorTypeLabel          string
	NodeSelector                  string
	Affinity                      string
	PodFailurePolicy              string
	ImagePullSecrets              string
	ServiceAccountName            string
	WorkloadLabels                string
	PodLabels                     string
	TopologyAnnotation            string
	SchedulerName                 string
	SchedulingGates               string
	Tolerations                   string
	PriorityClassName             string
	VolumesYAML                   string
	VolumeMountsYAML              string
	GCSFuseEnabled                bool
	HostNetworkEnabled            bool
	Pathways                      orchestrator.PathwaysJobDefinition
	PathwaysProxyEnabled          bool   // pathways-head runs pathways-proxy (false for an SPS server)
	PathwaysWorkloadEnabled       bool   // pathways-head runs the user's workload (false for headless and SPS)
	PathwaysRMEnabled             bool   // pathways-head runs pathways-rm (false for an SPS client)
	PathwaysWorkersEnabled        bool   // the JobSet has TPU workers (false for an SPS client)
	PathwaysRMAddress             string // remote resource manager for the proxy (SPS client); empty means the local head
	ExclusiveTopologyAnnotation   string
	Verbose                       bool
	Env                           EnvVars
	PathwaysProxyEnv              EnvVars
	PathwaysServerEnv             EnvVars
	PathwaysWorkerEnv             EnvVars
	IsTPU                         bool
	TPUCommPortEnabled            bool
	IsGPU                         bool
	GKEMTCEnabled                 bool
	GKEMTCRamdiskDirectory        string
	MLDiagnosticsEnabled          bool
	TelemetryCollectorImage       string
	TelemetryCollectorPort        int
	Subdomain                     string
	baseBlocks                    map[string]*yamltemplate.Template
}

type jobSetValidationSpec struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`
	Spec              struct {
		ReplicatedJobs []struct {
			Name     string                  `json:"name"`
			Template batchv1.JobTemplateSpec `json:"template"`
		} `json:"replicatedJobs"`
	} `json:"spec"`
}

type workloadManifestObject struct {
	kind           string
	jobName        string
	objectMeta     metav1.ObjectMeta
	jobLabels      map[string]string
	jobAnnotations map[string]string
	pfp            *batchv1.PodFailurePolicy
	tmpl           *corev1.PodTemplateSpec
}

type tpuSliceManifestContract struct {
	workloadLabelsYAML string
	podLabelsYAML      string
	topologyAnnotYAML  string
	schedulerName      string
	dynamicTPUSlice    bool
	commPortEnabled    bool
}

type sliceTeardownState struct {
	sawSlices       bool
	transientWarned bool
	lastNamesKey    string
	lastLogElapsed  time.Duration
}

type kueueWorkloadCondition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Message            string `json:"message"`
	LastTransitionTime string `json:"lastTransitionTime"`
}

type kueueWorkloadPodSet struct {
	Count int `json:"count"`
}

type kueueWorkloadOwnerRef struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

type kueueWorkload struct {
	Metadata struct {
		Name              string                  `json:"name"`
		Namespace         string                  `json:"namespace"`
		CreationTimestamp string                  `json:"creationTimestamp"`
		OwnerReferences   []kueueWorkloadOwnerRef `json:"ownerReferences"`
	} `json:"metadata"`
	Spec struct {
		PriorityClassName string                `json:"priorityClassName"`
		PodSets           []kueueWorkloadPodSet `json:"podSets"`
	} `json:"spec"`
	Status struct {
		Admission *struct {
			PodSetAssignments []kueueWorkloadPodSet `json:"podSetAssignments"`
		} `json:"admission"`
		ReclaimablePods []kueueWorkloadPodSet    `json:"reclaimablePods"`
		Conditions      []kueueWorkloadCondition `json:"conditions"`
	} `json:"status"`
}

type kueueWorkloadList struct {
	Items []kueueWorkload `json:"items"`
}

// parsedReservation holds the extracted components of a GCE reservation URI/path.
type parsedReservation struct {
	Project  string
	Zone     string
	Name     string
	Block    string
	Subblock string
}

// parsedResourcePolicy holds the extracted components of a GCE resource policy URI/path.
type parsedResourcePolicy struct {
	Project string
	Region  string
	Name    string
}

// reservationListItem represents the JSON response from gcloud compute reservations describe/list.
type reservationListItem struct {
	Zone                string `json:"zone"`
	SpecificReservation struct {
		InstanceProperties struct {
			MachineType string `json:"machineType"`
		} `json:"instanceProperties"`
	} `json:"specificReservation"`
}

// gceResourcePolicyRaw represents the raw JSON response from the Compute v1 REST API or gcloud compute resource-policies describe.
type gceResourcePolicyRaw struct {
	Name           string `json:"name"`
	Region         string `json:"region"`
	WorkloadPolicy struct {
		AcceleratorTopology     string `json:"acceleratorTopology"`
		AcceleratorTopologyMode string `json:"acceleratorTopologyMode"`
		Type                    string `json:"type"`
	} `json:"workloadPolicy"`
}

// extractURIPart returns the path segment immediately following the given key segment in a slash-delimited URI or URL.
// Comparison is case-insensitive.
// E.g., extractURIPart("projects/p/regions/r/resourcePolicies/name", "regions") -> "r"
func extractURIPart(uri, key string) string {
	uri = strings.TrimSuffix(strings.TrimSpace(uri), "/")
	for {
		part, rest, found := strings.Cut(uri, "/")
		if strings.EqualFold(part, key) {
			val, _, _ := strings.Cut(rest, "/")
			return val
		}
		if !found {
			break
		}
		uri = rest
	}
	return ""
}

// isPermissionDenied returns true if the error text indicates a GCP IAM permission denial (403).
func isPermissionDenied(errStr string) bool {
	lower := strings.ToLower(errStr)
	return strings.Contains(lower, "permission denied") ||
		strings.Contains(lower, "permission_denied") ||
		strings.Contains(lower, "required 'compute.") ||
		(strings.Contains(lower, "403") && strings.Contains(lower, "forbidden"))
}

// spsInstanceSummary is what `gcluster job inspect --name <instance> --filter=pathways-sps` writes.
type spsInstanceSummary struct {
	Name          string
	Namespace     string
	Status        string
	InstanceType  string // pathways-rm --instance_type, e.g. tpuv6e:2x4
	InstanceCount int    // pathways-rm --instance_count
	ReadySlices   string // e.g. "1/1"; empty until pathways-rm logs or JobSet status reports ready slices
	ServerImage   string
	SidecarImage  string // empty when the workers run no colocated Python sidecar
	SidecarName   string // sidecar container name on worker pods
	SidecarPython string // from running sidecar container or image tag
	SidecarJAX    string // from running sidecar container or image tag
}

// spsInstance is what an SPS client needs to know about the instance it runs on.
type spsInstance struct {
	Name           string
	Endpoint       string
	KueueQueueName string
	HeadNodePool   string
	ServerImage    string
	ProxyImage     string
	GCSLocation    string
	InstanceType   string
	InstanceCount  int
	HasSidecar     bool
}

type spsContainerView struct {
	Name  string   `json:"name"`
	Image string   `json:"image"`
	Args  []string `json:"args"`
}

type spsPodSpecView struct {
	NodeSelector   map[string]string  `json:"nodeSelector"`
	InitContainers []spsContainerView `json:"initContainers"`
	Containers     []spsContainerView `json:"containers"`
}

type spsJobSetView struct {
	Metadata struct {
		Labels map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		Suspend        bool `json:"suspend"`
		ReplicatedJobs []struct {
			Name     string `json:"name"`
			Replicas int    `json:"replicas"`
			Template struct {
				Spec struct {
					Template struct {
						Spec spsPodSpecView `json:"spec"`
					} `json:"template"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"replicatedJobs"`
	} `json:"spec"`
	Status struct {
		TerminalState string `json:"terminalState"`
		Conditions    []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
		ReplicatedJobsStatus []struct {
			Name  string `json:"name"`
			Ready int    `json:"ready"`
		} `json:"replicatedJobsStatus"`
	} `json:"status"`
}

// endpointMode identifies which control-plane endpoint a kubeconfig cluster entry targets.
type endpointMode int

const (
	endpointModeUnknown endpointMode = iota
	endpointModeIP                   // public/private IP; subject to authorized networks
	endpointModeDNS                  // *.gke.goog; IAM-gated, bypasses authorized networks
)

// kubeContextCheck is the static verdict on an existing kubeconfig context.
type kubeContextCheck struct {
	contextName string
	mode        endpointMode
	reason      string // non-empty when the context must not be reused
}

// probeOutcome classifies a connectivity probe result.
type probeOutcome int

const (
	probeOK           probeOutcome = iota
	probeForbidden                 // reachable and authenticated; RBAC denies /version
	probeConnectivity              // this endpoint is unreachable or untrusted from here
	probeAuth                      // credentials are broken; another endpoint will not help
	probeInvalid                   // blank context name or invalid kubeconfig/TLS setup
	probeUnknown
)

type kubectlServerVersion struct {
	GitVersion string `json:"gitVersion"`
}

type kubectlVersionOutput struct {
	ServerVersion *kubectlServerVersion `json:"serverVersion"`
}

// addonState represents the 3-state classification of an optional Kubernetes workload add-on (JobSet or Kueue),
// plus an explicit Disabled state when pinned off by environment variable.
type addonState int

const (
	addonStateUnknown addonState = iota
	addonStateInstalled
	addonStatePartial
	addonStateMissing
	addonStateDisabled
)

type jobSetAddonProbe struct {
	state     addonState
	crdExists bool
	epReady   bool
	epErr     error
	checkedEP bool
}

type kueueAddonProbe struct {
	state          addonState
	crdExists      bool
	dep            *appsv1.Deployment
	depForbidden   bool
	currentVersion string
}

type jobSetRawProbe struct {
	ready        bool
	probe        jobSetAddonProbe
	crdExists    bool
	crdForbidden bool
	svcExists    bool
	svcForbidden bool
	epForbidden  bool
}

type kueueRawProbe struct {
	crdInstalled bool
	crdForbidden bool
	dep          *appsv1.Deployment
	depInstalled bool
	depForbidden bool
}

type addonPlan struct {
	resolved      bool
	jobSetEnabled bool
	kueueEnabled  bool
}

type addonActions struct {
	installJobSet bool
	installKueue  bool
	upgradeKueue  bool
}

// connectivityChecker holds injectable environment and GitHub reachability probe hooks.
// Per-submission probe results are cached in submissionSession (githubProbed/githubOnline).
type connectivityChecker struct {
	getenv func(string) string
	probe  func(ctx context.Context) bool
}

type limitRangeSummary struct {
	known       bool
	defaults    map[corev1.ResourceName]bool
	defaultReqs map[corev1.ResourceName]bool
}

type quotaRequirementCheck struct {
	hardKey      corev1.ResourceName
	resName      corev1.ResourceName
	requireLimit bool
}

type cpuResourceGroupMatch struct {
	rg            map[string]any
	flavors       []any
	firstAccelIdx int
}

// googleRESTSpec describes endpoint, scope, and response-size settings for an in-process Google REST API client.
type googleRESTSpec struct {
	apiService          string
	apiLabel            string
	endpointTemplate    string
	defaultUniverse     string
	mtlsEndpoint        string
	endpointOverrideEnv string
	pathPrefix          string
	scope               string
	maxResponseBytes    int64
}

// googleRESTClient caches a lazily initialized ADC HTTP client and endpoint for a single googleRESTSpec.
type googleRESTClient struct {
	mu              sync.Mutex
	httpClient      *http.Client
	endpoint        string
	getenv          func(string) string
	gcloudConfigDir func() string
	extraOpts       []option.ClientOption
	retrySleep      func(context.Context, time.Duration) error
}

// gkeClusterDescriber fetches raw GKE Cluster JSON from the Container API.
type gkeClusterDescriber interface {
	DescribeCluster(ctx context.Context, projectID, location, clusterName string) ([]byte, error)
}

// defaultGKEClusterDescriber queries the GKE Container v1 REST API directly via ADC.
type defaultGKEClusterDescriber struct {
	googleRESTClient
}

// gceResourcePolicyDescriber fetches raw GCE ResourcePolicy JSON from the Compute API.
type gceResourcePolicyDescriber interface {
	DescribeResourcePolicy(ctx context.Context, projectID, region, policyName string) ([]byte, error)
}

// defaultGCEResourcePolicyDescriber queries the GCE Compute v1 REST API directly via ADC.
type defaultGCEResourcePolicyDescriber struct {
	googleRESTClient
}

// clusterQueueACEntry represents a single AdmissionCheck binding on a Kueue ClusterQueue.
type clusterQueueACEntry struct {
	name      string
	onFlavors []string
}

// gkeAPIStatusError captures a non-2xx HTTP response from an in-process Google Cloud REST API.
type gkeAPIStatusError struct {
	StatusCode int
	Message    string
}

// contextProber abstracts /version liveness probes for hermetic unit tests.
type contextProber func(contextName string) (probeOutcome, string)

type probeCallResult struct {
	err     error
	rawBody []byte
}

// gvrDiscoverer fetches APIResourceList for a single GroupVersion (e.g. "v1" or "example.com/v1").
type gvrDiscoverer interface {
	DiscoverGroupVersionResources(ctx context.Context, groupVersion string) (*metav1.APIResourceList, error)
}

type restGVRDiscoverer struct {
	restClient *rest.RESTClient
}

type staticGVREntry struct {
	gvr        schema.GroupVersionResource
	namespaced bool
}

type gvrDiscoveryCache struct {
	mu         sync.Mutex
	entries    map[schema.GroupVersionKind]staticGVREntry
	fetchedGVs map[string]bool
}

type preparedApplyObject struct {
	gvr       schema.GroupVersionResource
	namespace string
	obj       *unstructured.Unstructured
}
