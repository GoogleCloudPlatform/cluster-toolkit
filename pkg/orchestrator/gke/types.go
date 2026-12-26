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
	"hpc-toolkit/pkg/orchestrator/k8s"
	"net/http"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/filestore/apiv1/filestorepb"
	crm "google.golang.org/api/cloudresourcemanager/v1"
	compute "google.golang.org/api/compute/v1"
	iamapi "google.golang.org/api/iam/v1"
	"google.golang.org/api/option"
	gcs "google.golang.org/api/storage/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	// tpuSliceLabelPrefix and tpuPartitionLabelPrefix identify GKE TPU slice and TPU 7x partition topology labels.
	tpuSliceLabelPrefix     = "cloud.google.com/gke-tpu-slice-"
	tpuPartitionLabelPrefix = "cloud.google.com/gke-tpu-partition-"
	// placementPolicyNameLabel selects nodes carrying a named GCE compact placement or workload policy.
	placementPolicyNameLabel = "cloud.google.com/placement-policy-name"
	// placementGroupLabel is the GKE-managed compact placement group identifier used by NAP.
	placementGroupLabel = "cloud.google.com/gke-placement-group"
	// multitierCheckpointCSIDriver is the CSI driver for Multi-Tier Checkpointing (MTC).
	multitierCheckpointCSIDriver = "multitier-checkpoint.csi.storage.gke.io"
)

type machineTypeClient interface {
	getMachineType(project, zone, machineType string) (*compute.MachineType, error)
}

type defaultMachineTypeClient struct{}

func (c defaultMachineTypeClient) getMachineType(project, zone, machineType string) (*compute.MachineType, error) {
	return config.GetMachineType(project, zone, machineType)
}

// gkeSchedulingOptions extends k8s.SchedulingOptions with GKE-specific placement and NAP settings.
type gkeSchedulingOptions struct {
	k8s.SchedulingOptions
	PlacementPolicy   string
	IsNAP             bool
	ClusterNAPEnabled bool
}

// machineAcceleratorCap describes an accelerator type and count attached to a GCE machine type.
type machineAcceleratorCap struct {
	Count int    `json:"guestAcceleratorCount"`
	Type  string `json:"guestAcceleratorType"`
}

// machineTypeCap holds GCE machine type capacity metadata resolved from Compute Engine.
type machineTypeCap struct {
	Accelerators []machineAcceleratorCap `json:"accelerators"`
	GuestCpus    int                     `json:"guestCpus"`
	MemoryMb     int                     `json:"memoryMb"`
}

// cachedTopology stores a resolved topology and whether dynamic slicing was active for that lookup.
type cachedTopology struct {
	topology         string
	isDynamicSlicing bool
}

// resourcePolicyCacheEntry records a terminal resource-policy lookup result for the submission session.
// A zero-value entry represents a confirmed 404 NotFound; a non-nil err caches errResourcePolicyPermissionDenied.
type resourcePolicyCacheEntry struct {
	policy *gceWorkloadPolicy
	err    error
}

// clusterState holds GKE cluster metadata loaded by Initialize for the active cluster.
type clusterState struct {
	clusterName       string
	location          string
	requestedLocation string
	projectID         string
	clusterZones      []string
	clusterDesc       gkeCluster
	napEnabled        bool
	napLimits         map[string]int64
}

// clusterAPICaches holds cluster- and context-scoped API discovery and read caches reset when
// switching Kubernetes clients or contexts.
type clusterAPICaches struct {
	dynamicSlicingCache         map[string]bool
	staticSlicingCache          map[string]bool
	topologyCache               map[string]cachedTopology
	discoveredTopologiesCache   map[string]map[string]bool
	slicingTopologiesChecked    bool
	slicingTopologiesDetected   bool
	sliceAdmissionCheckChecked  bool
	sliceAdmissionCheckDetected bool
	// sliceAdmissionChecks maps each accelerator.gke.io/slice AdmissionCheck name to whether Active=True.
	sliceAdmissionChecks map[string]bool
}

func newClusterAPICaches() clusterAPICaches {
	return clusterAPICaches{
		dynamicSlicingCache:       make(map[string]bool),
		staticSlicingCache:        make(map[string]bool),
		topologyCache:             make(map[string]cachedTopology),
		discoveredTopologiesCache: make(map[string]map[string]bool),
	}
}

// submissionSession holds per-submission transient state reset at the start of every SubmitJob call.
// Keeping these fields isolated ensures reused GKEOrchestrator instances never leak stale inventory,
// add-on decisions, slicing flags, or cluster-scoped caches across submissions.
type submissionSession struct {
	capacity                    map[string]flavorCapacity
	acceleratorToMachineType    map[string]string
	resolvedHeadNodePool        string
	machineTypeToThreadsPerCore map[string]string
	capacityResolved            bool
	capacityLocation            string
	clusterAPICaches
	resourcePolicyCache map[string]resourcePolicyCacheEntry
	sm                  *k8s.StorageManager
}

func newSubmissionSession() submissionSession {
	return submissionSession{
		acceleratorToMachineType: make(map[string]string),
		clusterAPICaches:         newClusterAPICaches(),
		resourcePolicyCache:      make(map[string]resourcePolicyCacheEntry),
	}
}

type GKEOrchestrator struct {
	client *k8s.Client
	clusterState
	machineTypeClient machineTypeClient
	machineCapMu      sync.RWMutex
	machineCapCache   map[string]machineTypeCap
	submissionSession
	preflightClient         storagePreflightClient
	clusterDescriber        gkeClusterDescriber
	resourcePolicyDescriber gceResourcePolicyDescriber
}

// gkeCloudMounts serves Filestore and Cloud Storage FUSE mounts on GKE. instancesCache keeps the Filestore
// instance list for the StorageManager's lifetime; getFilestoreIP and filestoreClient, when set, replace the
// Filestore API lookup.
type gkeCloudMounts struct {
	g               *GKEOrchestrator
	getFilestoreIP  func(ctx context.Context, projectID, location, nameOrIP string, isIP bool) (string, string, int64, error)
	filestoreClient filestoreClient
	instancesCache  []*filestorepb.Instance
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

type gcsFusePVPVCTemplateParams struct {
	PVName           string
	PVCName          string
	Namespace        string
	StorageClassName string
	Capacity         string
	VolumeHandle     string
	MountOptions     []string
	VolumeAttributes map[string]string
	k8s.GatewayMetadataParams
}

type flavorCapacity struct {
	CPUs       int
	MemoryGi   int
	GPUs       int
	TPUs       int
	NodeLabels map[string]string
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

// gceWorkloadPolicy represents a Google Compute Engine workload resource policy.
type gceWorkloadPolicy struct {
	AcceleratorTopology     string
	AcceleratorTopologyMode string
	Type                    string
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
	Status           string              `json:"status,omitempty"`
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
	Name                        string                       `json:"name,omitempty"`
	Location                    string                       `json:"location,omitempty"`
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

func (c gkeCluster) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Cluster Resource Summary for: %s\n", c.Name)
	fmt.Fprintf(&sb, "Location: %s\n", c.Location)
	sb.WriteString("------------------------------------------\n")
	for _, np := range c.NodePools {
		fmt.Fprintf(&sb, "NodePool: %s\n", np.Name)
		fmt.Fprintf(&sb, "  MachineType: %s\n", np.Config.MachineType)
		if np.InitialNodeCount > 0 {
			fmt.Fprintf(&sb, "  Count: %d\n", np.InitialNodeCount)
		}
		fmt.Fprintf(&sb, "  Status: %s\n", np.Status)
		sb.WriteString("\n")
	}
	return sb.String()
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
	HighScaleCheckpointingConfig *gkeEnabledConfig `json:"highScaleCheckpointingConfig,omitempty"`
	SliceControllerConfig        *gkeEnabledConfig `json:"sliceControllerConfig,omitempty"`
}

type gkeEnabledConfig struct {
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
	WorkloadPolicy struct {
		AcceleratorTopology     string `json:"acceleratorTopology"`
		AcceleratorTopologyMode string `json:"acceleratorTopologyMode"`
		Type                    string `json:"type"`
	} `json:"workloadPolicy"`
}

// isPermissionDenied returns true if the error text indicates a GCP IAM permission denial (403).
func isPermissionDenied(errStr string) bool {
	lower := strings.ToLower(errStr)
	if strings.Contains(lower, "/computemetadata/") || IsGCloudUnauthenticated(errStr) {
		return false
	}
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

type kubectlServerVersion struct {
	GitVersion string `json:"gitVersion"`
}

type kubectlVersionOutput struct {
	ServerVersion *kubectlServerVersion `json:"serverVersion"`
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
	describeCluster(ctx context.Context, projectID, location, clusterName string) ([]byte, error)
}

// defaultGKEClusterDescriber queries the GKE Container v1 REST API directly via ADC.
type defaultGKEClusterDescriber struct {
	googleRESTClient
}

// gceResourcePolicyDescriber fetches raw GCE ResourcePolicy JSON from the Compute API.
type gceResourcePolicyDescriber interface {
	describeResourcePolicy(ctx context.Context, projectID, region, policyName string) ([]byte, error)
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

type kueueResourceMatchSpec struct {
	resource   string
	label      string
	crdName    string
	noMatchMsg string
	match      func(unstructured.Unstructured) bool
}

type publicSidecarNotice struct {
	sidecar        string
	deploySPS      bool
	chosen         []string
	kept           []string
	tag            string
	exact          bool
	pinnedByDigest bool
}

type nodePoolPolicyModeRequest struct {
	inlineMode    string
	policy        string
	needModeCheck bool
	region        string
	projectID     string
	isDryRun      bool
	seenPolicies  map[string]bool
}

type nodePoolCapacity struct {
	flavor     string
	cpus       int
	memMb      int
	gpus       int
	tpus       int
	nodeLabels map[string]string
}

type portForwardRestartConfig struct {
	waitCurrent       func() error
	startNext         func(context.Context) (func() error, error)
	sleepFn           func(context.Context, time.Duration) error
	nowFn             func() time.Time
	initialBackoff    time.Duration
	maxBackoff        time.Duration
	healthyWindow     time.Duration
	maxConsecFailures int
}
