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

import (
	"cmp"
	"context"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/shell"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/safetext/yamltemplate"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

const (
	// TPUSliceAPIGroupVersion is the group-level Kubernetes API path exposed by the tpu.google.com slice controller
	// (covers both v1alpha1 and v1beta1).
	TPUSliceAPIGroupVersion = "slice.tpu.google.com"
	// ResourceNVIDIAGPU is the default Kubernetes extended resource name for NVIDIA GPUs.
	ResourceNVIDIAGPU = "nvidia.com/gpu"
	// ResourceGoogleTPU is the Kubernetes extended resource name for Google Cloud TPUs.
	ResourceGoogleTPU = "google.com/tpu"
	// KueueAPIGroup is the Kubernetes API group for Kueue resources.
	KueueAPIGroup = "kueue.x-k8s.io"
	// JobSetNameLabel is the pod/job label identifying the owning JobSet name.
	JobSetNameLabel = "jobset.sigs.k8s.io/jobset-name"
	// JobSetReplicatedJobLabel is the pod/job label identifying the owning JobSet ReplicatedJob name.
	JobSetReplicatedJobLabel = "jobset.sigs.k8s.io/replicatedjob-name"
	// GKETPUSliceTopologyLabel is the GKE label selecting a TPU slice topology.
	GKETPUSliceTopologyLabel = "cloud.google.com/gke-tpu-slice-topology"
	// GKEAuthPluginBinary is the executable name for the GKE kubeconfig exec auth plugin.
	GKEAuthPluginBinary = "gke-gcloud-auth-plugin"
)

// NodeGVR identifies core/v1 Node resources for dynamic Kubernetes queries.
var NodeGVR = schema.GroupVersionResource{
	Group:    "",
	Version:  "v1",
	Resource: "nodes",
}

// TPUSliceGVR identifies slice.tpu.google.com/v1alpha1 Slice resources.
var TPUSliceGVR = schema.GroupVersionResource{
	Group:    "slice.tpu.google.com",
	Version:  "v1alpha1",
	Resource: "slices",
}

// TPUSliceV1Beta1GVR identifies slice.tpu.google.com/v1beta1 Slice resources.
var TPUSliceV1Beta1GVR = schema.GroupVersionResource{
	Group:    "slice.tpu.google.com",
	Version:  "v1beta1",
	Resource: "slices",
}

// tpuPartitionTreeGVR identifies partition.tpu.google.com/v1alpha1 PartitionTree resources.
var tpuPartitionTreeGVR = schema.GroupVersionResource{
	Group:    "partition.tpu.google.com",
	Version:  "v1alpha1",
	Resource: "partitiontrees",
}

// tpuPartitionTreeV1Beta1GVR identifies partition.tpu.google.com/v1beta1 PartitionTree resources.
var tpuPartitionTreeV1Beta1GVR = schema.GroupVersionResource{
	Group:    "partition.tpu.google.com",
	Version:  "v1beta1",
	Resource: "partitiontrees",
}

// SecretGVR identifies core/v1 Secret resources for dynamic Kubernetes queries.
var SecretGVR = schema.GroupVersionResource{
	Group:    "",
	Version:  "v1",
	Resource: "secrets",
}

// ServiceAccountGVR identifies core/v1 ServiceAccount resources for dynamic Kubernetes queries.
var ServiceAccountGVR = schema.GroupVersionResource{
	Group:    "",
	Version:  "v1",
	Resource: "serviceaccounts",
}

// resourceLister lists unstructured Kubernetes resources for cluster and secret discovery.
type resourceLister interface {
	ListResources(gvr schema.GroupVersionResource, namespace, labelSelector, fieldSelector string) ([]unstructured.Unstructured, error)
}

// resourceReader lists and gets unstructured Kubernetes resources.
type resourceReader interface {
	resourceLister
	GetResource(gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error)
}

// apiGroupChecker reports whether the Kubernetes API server serves a given API group or group/version
// (for example via the non-privileged GET /apis/<group>[/<version>] discovery endpoint).
type apiGroupChecker interface {
	hasAPIGroupVersion(groupVersion string) (bool, error)
}

// dockerConfigJSON is a .dockerconfigjson payload. authn.AuthConfig decodes "auth" with the kubelet's own rules
// (base64 of "user:pass"), so a payload the kubelet would reject fails to unmarshal here as well.
type dockerConfigJSON struct {
	Auths map[string]authn.AuthConfig `json:"auths"`
}

// ImageRef holds the parsed components of an OCI image reference ([registry/]repository[:tag][@digest]).
type ImageRef struct {
	RawName   string // Reference with tag and digest stripped, preserving original registry/repo prefix.
	Host      string // Registry host preserving case ("docker.io" for Docker Hub shorthand or exact "index.docker.io").
	Repo      string // Repository path (bare Docker Hub names become "library/<name>").
	Tag       string // Explicit tag without leading ":", or empty if absent.
	HasTag    bool   // True when a ":" tag separator appeared in the final path segment (Tag is "" for a trailing ":").
	HasDigest bool   // True when an "@" digest separator was present.
}

// LabelScheme identifies which Kubernetes node label convention a cluster uses for TPU/accelerator scheduling.
type LabelScheme string

const (
	// SchemeAuto selects automatic detection from node labels and API group discovery.
	SchemeAuto LabelScheme = ""
	// SchemeTPUSlice uses tpu.google.com/* TPU slice labels (slice.tpu.google.com).
	SchemeTPUSlice LabelScheme = "tpu-slice"
	// SchemeGKE uses Google Kubernetes Engine labels (cloud.google.com/gke-*).
	SchemeGKE LabelScheme = "gke"
	// SchemeGeneric uses standard Kubernetes labels without TPU slice or GKE TPU conventions.
	SchemeGeneric LabelScheme = "generic"

	// LabelSchemeEnvVar overrides automatic label-scheme detection.
	LabelSchemeEnvVar = "GCLUSTER_LABEL_SCHEME"
)

// PoolCapacity summarizes per-node and aggregate allocatable resources for one node pool or machine-type group.
type PoolCapacity struct {
	MachineType            string
	NodePoolName           string
	TotalNodes             int
	ReadyNodes             int
	IsControlPlane         bool
	IsSystemPool           bool
	IsTPU                  bool
	IsGPU                  bool
	TPUType                string
	GPUType                string
	GPUResourceName        string
	InstanceTypeLabel      string
	GPUProductLabelKey     string
	GPUProductLabel        string
	GKEAcceleratorLabel    string
	GKETPUAcceleratorLabel string
	TPUsPerNode            int
	GPUsPerNode            int
	AllocatableCPUMilli    int64
	MemMiBPerNode          int
	Topologies             []string
}

// SliceInfo describes a discovered slice.tpu.google.com Slice resource or node-derived slice.
type SliceInfo struct {
	Name               string
	Namespace          string
	TPUType            string
	MachineType        string
	Topology           string
	State              string
	Ready              bool
	Terminating        bool
	ReadyMessage       string
	NodesLabeled       bool
	NodesLabeledKnown  bool
	NodesLabeledReason string
	OwnerName          string
	OwnerNamespace     string
	OwnerKind          string
	NodesPerSlice      int
	ChipsPerNode       int
	PartitionIDs       []string
}

// PartitionTreeInfo describes a discovered partition.tpu.google.com PartitionTree resource.
type PartitionTreeInfo struct {
	Name                string
	TPUType             string
	RootTopology        string
	SupportedTopologies []string
}

// TPUInventory summarizes the primary TPU hardware discovered in the cluster.
type TPUInventory struct {
	TPUType          string
	MachineType      string
	ChipsPerNode     int
	Topology         string
	NodesPerSlice    int
	DefaultSliceName string
	TotalTPUNodes    int
	ReadyTPUNodes    int
	Topologies       []string
}

// Inventory holds a pure-Kubernetes cluster discovery snapshot obtained without calling gcloud.
type Inventory struct {
	LabelScheme               LabelScheme
	ExplicitMode              bool
	TPUSliceAPIPresent        bool
	SliceInventoryUnavailable bool
	TotalNodes                int
	ReadyNodes                int

	// Pools maps a collision-safe deterministic pool key to its aggregated PoolCapacity.
	// PoolNames holds the deterministically sorted keys of Pools.
	Pools     map[string]PoolCapacity
	PoolNames []string

	// CPUPoolCap and TPUPoolCap are tracked separately so mixed CPU control-plane +
	// accelerator worker clusters never let small CPU nodes override accelerator pod sizing.
	CPUPoolCap *PoolCapacity
	TPUPoolCap *PoolCapacity

	TPU            *TPUInventory
	Slices         []SliceInfo
	PartitionTrees []PartitionTreeInfo
}

// discoverOptions configures pure-Kubernetes cluster inventory discovery.
// Platform label schemes are never inferred from --node-constraint or --compute-type.
type discoverOptions struct {
	// LabelSchemeOverride forces a specific LabelScheme when non-empty (from GCLUSTER_LABEL_SCHEME).
	LabelSchemeOverride LabelScheme
}

type crdDiscoveryInput struct {
	lister     resourceLister
	apiChecker apiGroupChecker
	probeErr   error
	signals    nodeSignals
	override   LabelScheme
}

type nodeSignals struct {
	hasTPUSliceLabels bool
	hasGKELabels      bool
	nodeSlices        map[string]*nodeSliceAgg
}

type nodeSliceAgg struct {
	name             string
	tpuType          string
	readyTPUType     string
	machineType      string
	readyMachineType string
	topology         string
	readyTopology    string
	chips            int
	readyChips       int
	totalNodes       int
	readyNodes       int
}

type poolGroupKey struct {
	poolKey         string
	nodePool        string
	class           string
	accelType       string
	gpuResourceName string
	controlPlane    bool
	systemPool      bool
}

type observedLabel struct {
	seen     bool
	conflict bool
	value    string
}

func (o *observedLabel) observe(val string) {
	val = strings.TrimSpace(val)
	if !o.seen {
		o.seen = true
		o.value = val
		if val == "" {
			o.conflict = true
		}
		return
	}
	if o.value != val {
		o.conflict = true
		o.value = ""
	}
}

func (o observedLabel) resolved() string {
	if !o.seen || o.conflict {
		return ""
	}
	return o.value
}

type poolBuilder struct {
	key                   poolGroupKey
	cap                   PoolCapacity
	allMachineType        string
	readyMachineType      string
	allTPUType            string
	readyTPUType          string
	allGPUType            string
	readyGPUType          string
	allInstanceLabel      observedLabel
	readyInstanceLabel    observedLabel
	allGPUProductKey      observedLabel
	readyGPUProductKey    observedLabel
	allGPUProductLabel    observedLabel
	readyGPUProductLabel  observedLabel
	allGKEAccelLabel      observedLabel
	readyGKEAccelLabel    observedLabel
	allGKETPUAccelLabel   observedLabel
	readyGKETPUAccelLabel observedLabel
	allCPUMilli           int64
	readyCPUMilli         int64
	allMemMiB             int
	readyMemMiB           int
	allTPUs               int
	readyTPUs             int
	allGPUs               int
	readyGPUs             int
	topologies            map[string]struct{}
}

type nodeSnapshot struct {
	ready              bool
	cpuMilli           int64
	memMiB             int
	tpus               int
	gpus               int
	isTPU              bool
	isGPU              bool
	tpuType            string
	gpuType            string
	gpuResourceName    string
	instanceTypeLabel  string
	gpuProductLabelKey string
	gpuProductLabel    string
	gkeAccelLabel      string
	gkeTPUAccelLabel   string
	machineType        string
	poolKey            string
	nodePool           string
	topology           string
	sliceName          string
	hasTPUSlice        bool
	hasGKE             bool
	controlPlane       bool
	systemPool         bool
}

type crdDiscoveryResult struct {
	sliceErr   error
	sliceFound bool
	treeErr    error
	slices     []SliceInfo
	trees      []PartitionTreeInfo
}

type gpuResourceRule struct {
	key          string
	isPrefix     bool
	inferredType string
}

type SchedulingOptions struct {
	Topology            string
	MachineType         string
	IsTPU               bool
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
	K8sPool             *PoolCapacity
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
	NodeConstraint                map[string]string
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
	PriorityClassName             string
	VolumesYAML                   string
	VolumeMountsYAML              string
	GCSFuseEnabled                bool
	IsDynamicSlicing              bool
	IsStaticSlicing               bool
	DynamicTPUSlice               bool
	IsCPUMachine                  bool
	OmitGKENodePool               bool
	K8sPool                       *PoolCapacity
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

func (o ManifestOptions) IsFractionalCPU() bool {
	return o.IsCPUMachine && !o.IsPathwaysJob && (o.CPURequest != "" || o.MemoryRequest != "")
}

// ContextResolver maps a cluster request to a kubeconfig context name, context entry, and resolved cluster name.
type ContextResolver func(cfg *clientcmdapi.Config, clusterName, location, projectID string) (string, *clientcmdapi.Context, string, bool)

// HTTPClient abstracts HTTP GET calls for testability and thread safety.
type HTTPClient interface {
	Get(url string) (*http.Response, error)
}

// Guidance supplies optional stateless platform-specific user-facing labels, URLs, and log/cancel hints.
// Zero-value fields fall back to generic Kubernetes defaults.
type Guidance struct {
	ClusterKind            string
	CancelCommand          func(name, clusterName, location, projectID, ns string) string
	WorkloadConsoleURL     func(clusterName, location, projectID, ns, workloadName string) string
	MainOnlyLogsNotice     func(name, ns string, opts orchestrator.LogsOptions, podCount, streamCount int, isBatchJob bool) string
	TooManyLogStreamsError func(name, ns string, opts orchestrator.LogsOptions, podCount, streamCount int, isBatchJob bool) error
}

// AddonPolicy controls non-interactive add-on installation and Kueue upgrade behavior.
type AddonPolicy struct {
	AutoInstallNonInteractive bool
	// UpgradeOutdatedKueue enables destructive Kueue replacement (deleting existing Kueue CRDs,
	// custom resources, and deployment before installing the target version) when an outdated
	// Kueue deployment is detected.
	UpgradeOutdatedKueue bool
	// BlockKueueMutation suppresses dry-run Kueue install/upgrade intent on clusters where
	// automatic Kueue mutations are blocked (for example, GKE Dynamic-Slicing clusters).
	BlockKueueMutation bool
}

// AddonDecision is the resolved add-on plan and planned mutations returned by PlanClusterAddons.
type AddonDecision struct {
	Plan              AddonPlan
	InstallJobSet     bool
	InstallKueue      bool
	UpgradeKueue      bool
	kueueProbe        kueueAddonProbe
	kueueNeedsUpgrade bool
}

// HasActions reports whether any add-on installation or upgrade mutation is planned.
func (d AddonDecision) HasActions() bool {
	return d.InstallJobSet || d.InstallKueue || d.UpgradeKueue
}

// InspectWriter runs diagnostic commands and writes their output to an inspect log stream.
type InspectWriter struct {
	Writer io.Writer
	client *Client
}

// probedClientCache caches the verified client-go REST config and HTTP transport from ProbeContext
// so GetDynamicClient reuses the same HTTP/2 pool and exec-plugin token cache.
type probedClientCache struct {
	probedContext    string
	probedRestCfg    *rest.Config
	probedHTTPClient *http.Client
}

// contextCache holds cluster- and context-scoped API discovery and inventory caches cleared
// together by resetAPICaches (excluding gvrCache which is reset in place and kueueCache which
// is guarded by Client.kueueMu).
type contextCache struct {
	// Inventory caches pure-Kubernetes node, slice, and label-scheme discovery results for the current run.
	Inventory *Inventory
	// jobSetAPI* caches the lightweight /apis/jobset.x-k8s.io probe per kubeContext on 403 fallback paths.
	jobSetAPIProbed  bool
	jobSetAPIPresent bool
	jobSetAPIContext string
	// tpuSliceAPI* caches the lightweight /apis/slice.tpu.google.com probe per kubeContext when inventory is nil.
	tpuSliceAPIChecked bool
	tpuSliceAPIPresent bool
	tpuSliceAPIContext string
}

// kueueCache holds per-session Kueue API version and read caches guarded by Client.kueueMu.
type kueueCache struct {
	kueueAPIVer             string
	kueueTopologyAPIVer     string
	localQueueClusterQueues map[string]string
	resourceFlavorsCached   bool
	resourceFlavors         []unstructured.Unstructured
}

// storageCache holds per-submission storage validation caches cleared by resetStorageCaches.
type storageCache struct {
	// inspectedPVCs caches per-submit PVC metadata inspected during ValidateClusterMounts.
	inspectedPVCs map[string]PVCInspectResult
	// nfsAuthChecked records that the user may create cluster-scoped PersistentVolumes for NFS gateways.
	nfsAuthChecked bool
}

// submissionCache holds per-submission transient state cleared by ResetSubmissionState.
type submissionCache struct {
	// Addons caches the resolved 3-state JobSet/Kueue matrix once per submission.
	Addons       AddonPlan
	githubProbed bool
	githubOnline bool
	storageCache
}

// Client owns Kubernetes cluster access, kubeconfig context pinning, API discovery caches,
// node/slice inventory, add-on lifecycle state, and generic Kubernetes storage state. Outer
// orchestrators compose it as a named field (one-way dependency: outer -> k8s.Client).
type Client struct {
	Executor Executor
	// KubeconfigLoader reads the merged kubeconfig. nil means the default
	// client-go loading rules (KUBECONFIG env or ~/.kube/config).
	KubeconfigLoader orchestrator.KubeconfigLoader
	// ContextResolver maps a cluster request to its kubeconfig context; nil defaults to orchestrator.ResolveContext.
	ContextResolver ContextResolver
	// Guidance configures optional stateless platform-specific user-facing strings and links.
	Guidance Guidance
	// EnableTPUSliceProbe opts in to slice.tpu.google.com discovery and diagnostics when Inventory is nil
	// (enabled by k8s.NewOrchestrator; disabled by default so cloud-specific orchestrators such as GKE
	// never emit unsolicited /apis/slice.tpu.google.com probes).
	EnableTPUSliceProbe bool
	// KubeContext is the pinned kubeconfig context; all kubectl and dynamic-client calls use it.
	KubeContext string
	// KubeCluster is the kubeconfig context or cluster name a generic Kubernetes cluster was selected by.
	KubeCluster string
	Namespace   string
	// DynClient and KubeClient are initialized and mutated from a single goroutine;
	// concurrent read fan-outs receive an already-resolved KubeClient value.
	DynClient        dynamic.Interface
	KubeClient       KubeClient
	discClient       *restGVRDiscoverer
	gvrCache         *gvrDiscoveryCache
	dynClientManaged bool
	dynClientContext string
	probedClientCache
	// ContextProber and probeHardTimeout allow hermetic testing of context liveness probing.
	ContextProber    contextProber
	probeHardTimeout time.Duration
	// LogsRetryInterval overrides the wait between log polling attempts; zero defaults to 5s.
	LogsRetryInterval time.Duration
	// Connectivity lazily probes outbound GitHub reachability once per run when an add-on install is considered.
	Connectivity *ConnectivityChecker
	// HTTPClient fetches remote add-on release manifests; initialized lazily to a 30s http.Client when nil.
	HTTPClient HTTPClient
	// ManifestSHA256 optionally overrides the pinned SHA-256 digest table for add-on manifest downloads in tests.
	ManifestSHA256 map[string]string
	httpOnce       sync.Once
	// IsInteractiveFunc and PromptLineFunc allow race-free test injection of TTY detection and 3-way prompt reads.
	IsInteractiveFunc func() bool
	PromptLineFunc    func(string) (string, bool)
	contextCache
	// kueueMu guards kueueCache.
	kueueMu sync.Mutex
	kueueCache
	submissionCache
	// SliceTeardownTimeout, SliceTeardownInterval, and SleepFunc allow hermetic testing of CancelJob slice teardown wait.
	SliceTeardownTimeout  time.Duration
	SliceTeardownInterval time.Duration
	SleepFunc             func(time.Duration)
	// CustomTemplatesPath is the --gke-custom-templates-path directory overriding the embedded templates.
	CustomTemplatesPath string
	warnedInvalidEnv    sync.Map
}

type invalidEnvWarningKey struct {
	key string
	raw string
}

// NamespaceGVR defines the GroupVersionResource for core Kubernetes Namespace resources.
var NamespaceGVR = schema.GroupVersionResource{
	Group:    "",
	Version:  "v1",
	Resource: "namespaces",
}

// JobSetGVR defines the GroupVersionResource for JobSet resources.
var JobSetGVR = schema.GroupVersionResource{
	Group:    "jobset.x-k8s.io",
	Version:  "v1alpha2",
	Resource: "jobsets",
}

// PodGVR defines the GroupVersionResource for core Kubernetes Pod resources.
var PodGVR = schema.GroupVersionResource{
	Group:    "",
	Version:  "v1",
	Resource: "pods",
}

// DaemonsetGVR defines the GroupVersionResource for apps/v1 DaemonSet resources.
var DaemonsetGVR = schema.GroupVersionResource{
	Group:    "apps",
	Version:  "v1",
	Resource: "daemonsets",
}

var JobGVR = schema.GroupVersionResource{
	Group:    "batch",
	Version:  "v1",
	Resource: "jobs",
}

var cronJobGVR = schema.GroupVersionResource{
	Group:    "batch",
	Version:  "v1",
	Resource: "cronjobs",
}

var DeploymentGVR = schema.GroupVersionResource{
	Group:    "apps",
	Version:  "v1",
	Resource: "deployments",
}

var statefulSetGVR = schema.GroupVersionResource{
	Group:    "apps",
	Version:  "v1",
	Resource: "statefulsets",
}

var PVCGVR = schema.GroupVersionResource{
	Group:    "",
	Version:  "v1",
	Resource: "persistentvolumeclaims",
}

var PVGVR = schema.GroupVersionResource{
	Group:    "",
	Version:  "v1",
	Resource: "persistentvolumes",
}

var ServiceGVR = schema.GroupVersionResource{
	Group:    "",
	Version:  "v1",
	Resource: "services",
}

var CRDGVR = schema.GroupVersionResource{
	Group:    "apiextensions.k8s.io",
	Version:  "v1",
	Resource: "customresourcedefinitions",
}

var EndpointSliceGVR = schema.GroupVersionResource{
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

var StorageClassGVR = schema.GroupVersionResource{
	Group:    "storage.k8s.io",
	Version:  "v1",
	Resource: "storageclasses",
}

var CSIDriverGVR = schema.GroupVersionResource{
	Group:    "storage.k8s.io",
	Version:  "v1",
	Resource: "csidrivers",
}

var ssarGVR = schema.GroupVersionResource{
	Group:    "authorization.k8s.io",
	Version:  "v1",
	Resource: "selfsubjectaccessreviews",
}

func KueueGVR(version, resource string) schema.GroupVersionResource {
	return schema.GroupVersionResource{
		Group:    KueueAPIGroup,
		Version:  version,
		Resource: resource,
	}
}

type Executor interface {
	ExecuteCommand(name string, args ...string) shell.CommandResult
	ExecuteCommandWithTimeout(timeout time.Duration, name string, args ...string) shell.CommandResult
	ExecuteCommandStream(name string, args ...string) error
}

// KubeClient defines the interface for specific Kubernetes API operations needed by the orchestrator.
type KubeClient interface {
	ListWorkloads(namespace string, workloadName string) ([]string, error)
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
	// HasAPIGroupVersion probes /apis/<groupVersion> to report whether the API server serves that group/version.
	HasAPIGroupVersion(ctx context.Context, groupVersion string) (bool, error)
	// CheckAccess runs a SelfSubjectAccessReview for (verb, group, resource) in namespace ("" = cluster-wide).
	CheckAccess(ctx context.Context, verb, group, resource, namespace string) (bool, error)
}

// DefaultKubeClient implements KubeClient using the actual dynamic client.
type DefaultKubeClient struct {
	dynClient        dynamic.Interface
	discClient       *restGVRDiscoverer
	gvrCache         *gvrDiscoveryCache
	KubeconfigLoader orchestrator.KubeconfigLoader
	jobSetEnabled    func() bool
	// resolveContext maps a cluster to its kubeconfig context; nil defaults to orchestrator.ResolveContext.
	resolveContext ContextResolver
}

type defaultExecutor struct{}

// ProbeOutcome classifies a connectivity probe result.
type ProbeOutcome int

const (
	ProbeOK           ProbeOutcome = iota
	ProbeForbidden                 // reachable and authenticated; RBAC denies /version
	ProbeConnectivity              // this endpoint is unreachable or untrusted from here
	ProbeAuth                      // credentials are broken; another endpoint will not help
	ProbeInvalid                   // blank context name or invalid kubeconfig/TLS setup
	ProbeUnknown
)

// AddonOutcome describes the per-submission lifecycle outcome of an optional cluster add-on
// (JobSet or Kueue) for consistent summary logging and downstream telemetry.
type AddonOutcome string

const (
	AddonOutcomeInstalled    AddonOutcome = "installed"
	AddonOutcomeInstalledNow AddonOutcome = "installed now"
	AddonOutcomeUpgraded     AddonOutcome = "upgraded"
	AddonOutcomeWouldInstall AddonOutcome = "would install"
	AddonOutcomeWouldUpgrade AddonOutcome = "would upgrade"
	AddonOutcomeNotInstalled AddonOutcome = "not installed"
	AddonOutcomeDisabled     AddonOutcome = "disabled"
)

// AddonStatus holds the value-comparable resolved outcome and version metadata for one add-on.
type AddonStatus struct {
	Outcome     AddonOutcome
	Version     string
	PrevVersion string
}

type AddonPlan struct {
	Resolved       bool
	JobSetEnabled  bool
	KueueEnabled   bool
	JobSet         AddonStatus
	Kueue          AddonStatus
	summaryEmitted bool
}

// MarkJobSetInstalled records that JobSet was installed during the current submission.
func (p *AddonPlan) MarkJobSetInstalled(version string) {
	p.JobSetEnabled = true
	p.JobSet = AddonStatus{Outcome: AddonOutcomeInstalledNow, Version: version}
}

// MarkKueueInstalled records that Kueue was installed during the current submission.
func (p *AddonPlan) MarkKueueInstalled(version string) {
	p.KueueEnabled = true
	p.Kueue = AddonStatus{Outcome: AddonOutcomeInstalledNow, Version: version}
}

// MarkKueueUpgraded records that an existing Kueue deployment was upgraded during the current submission.
func (p *AddonPlan) MarkKueueUpgraded(targetVersion string) {
	prev := cmp.Or(p.Kueue.PrevVersion, p.Kueue.Version)
	p.KueueEnabled = true
	p.Kueue = AddonStatus{
		Outcome:     AddonOutcomeUpgraded,
		PrevVersion: prev,
		Version:     targetVersion,
	}
}

// ConnectivityChecker holds injectable environment and GitHub reachability probe hooks.
// Per-submission probe results are cached on Client (githubProbed/githubOnline).
type ConnectivityChecker struct {
	Getenv func(string) string
	Probe  func(ctx context.Context) bool
}

// contextProber abstracts /version liveness probes for hermetic unit tests.
type contextProber func(contextName string) (ProbeOutcome, string)

type probeCallResult struct {
	err     error
	rawBody []byte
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

// WorkloadLabel marks Kubernetes resources owned by a gcluster job submission.
const WorkloadLabel = "gcluster.google.com/workload"

type gceTPUFamilySpec struct {
	canonical      string
	normTokens     []string
	shorthandBases []string
	tpu7xChipRules bool
}

type JobSetValidationSpec struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`
	Spec              struct {
		ReplicatedJobs []struct {
			Name     string                  `json:"name"`
			Template batchv1.JobTemplateSpec `json:"template"`
		} `json:"replicatedJobs"`
	} `json:"spec"`
}

type WorkloadManifestObject struct {
	Kind           string
	JobName        string
	ObjectMeta     metav1.ObjectMeta
	jobLabels      map[string]string
	jobAnnotations map[string]string
	Pfp            *batchv1.PodFailurePolicy
	Tmpl           *corev1.PodTemplateSpec
}

type tpuSliceManifestContract struct {
	WorkloadLabelsYAML string
	PodLabelsYAML      string
	TopologyAnnotYAML  string
	SchedulerName      string
	DynamicTPUSlice    bool
	CommPortEnabled    bool
}

type sliceTeardownState struct {
	sawSlices       bool
	transientWarned bool
	lastNamesKey    string
	lastLogElapsed  time.Duration
}

// StorageManager handles parsing and validation of storage mounts.
type StorageManager struct {
	c *Client
	// cloud serves optional cloud storage mounts; nil when the cluster uses only generic Kubernetes mounts.
	cloud CloudMounts
	// Now stamps the last-claimed-at annotation on storage gateways; nil means time.Now.
	Now func() time.Time
}

// CloudMounts serves the cloud storage mounts of one StorageManager.
type CloudMounts interface {
	// CloudMountSchemes returns the URI scheme prefixes served by this cloud backend (for example, "gs://", "filestore://").
	CloudMountSchemes() []string
	// CloudMountResources builds the volume and gateway PV/PVC manifest for a cloud mount.
	CloudMountResources(sm *StorageManager, pm ParsedMount, idx int, job orchestrator.JobDefinition, state *MountBuildState) (MountInfo, string, error)
	// PVCNeedsGCSFuseSidecar reports whether an existing PVC is backed by the Cloud Storage FUSE CSI driver, so the
	// pod needs the sidecar.
	PVCNeedsGCSFuseSidecar(sm *StorageManager, pvcName, ns string) bool
	// ValidateCloudMounts checks that the cluster and project can serve the matched cloud mount sources.
	ValidateCloudMounts(sm *StorageManager, projectID string, cloudMounts []string) error
	// StorageProfilePreflight checks that profile= mounts can be satisfied by the cluster and bucket.
	StorageProfilePreflight(sm *StorageManager, rawMounts []string, projectID, clusterLocation string, dryRun bool) error
}

// PVCInspectResult is the cached metadata inspected from an existing PersistentVolumeClaim.
type PVCInspectResult struct {
	VolumeName       string
	StorageClassName string
	Provisioners     []string
}

type userPVCRequest struct {
	claim       string
	firstDest   string
	firstRWSrc  string
	firstRWDest string
	needsRW     bool
}

// ParsedMount is the normalized form of a single --mount string.
type ParsedMount struct {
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

// MountBuildState maps generated PV/PVC keys -> Pod volume name to de-duplicate volumes within a job,
// tracks gatewayTargets (pvName -> export target) for same-job collision detection, and caches GCSFuse
// sidecar inspection results per PVC.
type MountBuildState struct {
	gatewayVolumeNames map[string]string
	gatewayTargets     map[string]string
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

// GatewayMetadataParams are the cleanup labels and claim annotations storage gateway templates stamp.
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

// NFSGatewayTemplateParams are the filestore.tmpl parameters of an NFS or Filestore gateway PV/PVC.
type NFSGatewayTemplateParams struct {
	PVName    string
	PVCName   string
	Namespace string
	Share     string
	IP        string
	Capacity  string
	GatewayMetadataParams
}

// existingGatewayPV keeps yaml-only tags on Spec (except NFS) so GatewaySpecHash's json.Marshal(pv.Spec)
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

// permissionCheck is one cluster-scoped RBAC SelfSubjectAccessReview query.
type permissionCheck struct {
	verb string
	gr   schema.GroupResource
}

// addonState represents the 3-state classification of an optional Kubernetes workload add-on (JobSet or Kueue),
// plus an explicit Disabled state when pinned off by environment variable.
type addonState int

const (
	_ addonState = iota
	addonStateInstalled
	addonStatePartial
	addonStateMissing
	addonStateDisabled
)

type jobSetAddonProbe struct {
	state          addonState
	crdExists      bool
	epReady        bool
	epErr          error
	checkedEP      bool
	currentVersion string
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
	depVersion   string
}

type kueueRawProbe struct {
	crdInstalled bool
	crdForbidden bool
	dep          *appsv1.Deployment
	depInstalled bool
	depForbidden bool
}

type addonActions struct {
	installJobSet      bool
	installKueue       bool
	upgradeKueue       bool
	wouldInstallJobSet bool
	wouldInstallKueue  bool
	wouldUpgradeKueue  bool
}

type forbiddenAddonCheck struct {
	apiGroupPresent bool
	crdPresent      bool
	crdForbidden    bool
	compPresent     bool
	compForbidden   bool
}

type missingAddonContext struct {
	missingJobSet   bool
	missingKueue    bool
	outdatedKueue   bool
	currentKueueVer string
	jobSetInstalled bool
	kueueInstalled  bool
}

type cancelFallbackRequest struct {
	namespace       string
	name            string
	actionVerb      string
	ownClaims       []string
	origErr         error
	opErr           error
	jobSetAttempted bool
	extraPrefixes   []string
}

type jobSetCondition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	LastTransitionTime string `json:"lastTransitionTime"`
}

type jobSetStatus struct {
	Spec struct {
		Suspend bool `json:"suspend"`
	} `json:"spec"`
	Status struct {
		Conditions []jobSetCondition `json:"conditions"`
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

const (
	// MachineFamilyLabel is the GKE label selecting a GCE machine family.
	MachineFamilyLabel = "cloud.google.com/machine-family"
	// ComputeClassLabel is the GKE label selecting a custom ComputeClass.
	ComputeClassLabel = "cloud.google.com/compute-class"
)

// Orchestrator implements orchestrator.JobOrchestrator for generic and air-gapped Kubernetes clusters.
type Orchestrator struct {
	client *Client
}

// ContainerData holds per-container rendering inputs for workload templates.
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

// JobSetTemplateData holds all template variables for jobset.tmpl, job.tmpl, and pathways_jobset.tmpl.
type JobSetTemplateData struct {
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
	PathwaysSidecarEnv            EnvVars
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

// SetBaseBlocks binds the parsed base.tmpl blocks used by RenderBlock.
func (d *JobSetTemplateData) SetBaseBlocks(blocks map[string]*yamltemplate.Template) {
	d.baseBlocks = blocks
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
