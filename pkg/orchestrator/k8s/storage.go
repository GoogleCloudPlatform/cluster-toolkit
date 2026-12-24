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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"

	"gopkg.in/yaml.v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	k8syaml "sigs.k8s.io/yaml"
)

const (
	// GCSPrefix is the URI scheme prefix for Google Cloud Storage buckets and objects.
	GCSPrefix = "gs://"
	nfsPrefix = "nfs://"

	volumeAttributeKeyCharset = `[A-Za-z0-9][A-Za-z0-9._-]*`
	// A gateway PV is named <pvc>-<namespace> and must fit the 253 character DNS
	// subdomain limit, so the PVC budget reserves 63 for the namespace label plus
	// the joining '-'.
	MaxGeneratedPVCNameLength = 189

	nfsGatewayPrefix   = "gcluster-nfs"
	nfsGatewayCapacity = "1Ti" // Nominal capacity required by Kubernetes PV/PVC schema for static NFS bindings.

	gatewayNameDigestLength = 10

	// Gateway cleanup selects on these labels; templates receive them as params.
	ManagedByLabel   = "gcluster.google.com/managed-by"
	ManagedByValue   = "cluster-toolkit"
	storageTypeLabel = "gcluster.google.com/storage-type"
	storageTypeNFS   = "nfs"

	// Submit stamps these on gateway PVCs so cleanup can tell a gateway was just reused.
	LastClaimedAtAnnotation = "gcluster.google.com/last-claimed-at"
	LastClaimedByAnnotation = "gcluster.google.com/last-claimed-by"
	// gatewayReleaseTimeout bounds how long submit waits for a gateway that is still being deleted.
	gatewayReleaseTimeout          = 2 * time.Minute
	staleGatewayDeleteTimeout      = 60 * time.Second
	gatewayPVPollInterval          = 1 * time.Second
	maxGatewayPVRevalidateAttempts = 3

	// MinGCSFuseProfileGKEVersion is the first GKE version with storage profile StorageClasses.
	MinGCSFuseProfileGKEVersion = "1.35.1-gke.1616000"

	AnywhereCacheZonesAttribute = "anywhereCacheZones"
	// AnywhereCacheOffValue disables Rapid Cache.
	AnywhereCacheOffValue = "none"

	// cloudMountUnsupportedReason explains why a StorageManager without a cloud backend rejects cloud URI mounts.
	cloudMountUnsupportedReason = "is not supported by this cluster's orchestrator"
)

func isPVCMountSource(src string) bool {
	first, _, _ := strings.Cut(src, "/")
	return !strings.HasPrefix(src, "/") && !strings.Contains(first, ":")
}

// GatewayMetadata returns the cleanup labels and claim annotations stamped on a storage gateway of storageType
// claimed by workloadName.
func (sm *StorageManager) GatewayMetadata(storageType, workloadName string) GatewayMetadataParams {
	return GatewayMetadataParams{
		ManagedByLabel:          ManagedByLabel,
		ManagedByValue:          ManagedByValue,
		StorageTypeLabel:        storageTypeLabel,
		StorageType:             storageType,
		LastClaimedAtAnnotation: LastClaimedAtAnnotation,
		LastClaimedAt:           sm.claimedAt(),
		LastClaimedByAnnotation: LastClaimedByAnnotation,
		LastClaimedBy:           workloadName,
	}
}

func newMountBuildState() *MountBuildState {
	return &MountBuildState{
		gatewayVolumeNames: map[string]string{},
		gatewayTargets:     map[string]string{},
		pvcNeedsSidecar:    map[string]bool{},
	}
}

// VolumeNameFor returns the Pod volume name for the gateway PV pvName, reusing the name of an earlier mount of
// the same PV in the job.
func (s *MountBuildState) VolumeNameFor(pvName string, idx int) (name string, reused bool) {
	if s == nil {
		return fmt.Sprintf("vol-%d", idx), false
	}
	if existing, ok := s.gatewayVolumeNames[pvName]; ok {
		return existing, true
	}
	name = fmt.Sprintf("vol-%d", idx)
	s.gatewayVolumeNames[pvName] = name
	return name, false
}

func (s *MountBuildState) recordGatewayTarget(pvName, target string) error {
	if s == nil {
		return nil
	}
	if prevTarget, ok := s.gatewayTargets[pvName]; ok {
		if prevTarget != target {
			return fmt.Errorf(
				"storage gateway PV %q collides between distinct exports %q and %q in the same job; "+
					"pre-provision distinct PersistentVolumeClaims and mount them with --mount \"<pvc-name>;<dest>\"",
				pvName, prevTarget, target)
		}
		return nil
	}
	s.gatewayTargets[pvName] = target
	return nil
}

// NewStorageManager returns a StorageManager for c with optional cloud storage mounts.
func (c *Client) NewStorageManager(cloud CloudMounts) *StorageManager {
	return &StorageManager{c: c, cloud: cloud}
}

// ProcessMounts parses mount strings and generates necessary K8s resources.
func (sm *StorageManager) ProcessMounts(mounts []string, job orchestrator.JobDefinition) ([]MountInfo, []string, error) {
	var mountInfos []MountInfo
	var additionalManifests []string
	state := newMountBuildState()

	for i, vStr := range mounts {
		pm, err := sm.ParseSingleVolume(vStr)
		if err != nil {
			return nil, nil, err
		}

		info, manifest, err := sm.dispatchMount(pm, i, job, state)
		if err != nil {
			return nil, nil, err
		}
		mountInfos = append(mountInfos, info)
		if manifest != "" {
			additionalManifests = append(additionalManifests, manifest)
		}
	}

	return mountInfos, additionalManifests, nil
}

func (sm *StorageManager) dispatchMount(pm ParsedMount, idx int, job orchestrator.JobDefinition, state *MountBuildState) (MountInfo, string, error) {
	switch {
	case strings.HasPrefix(pm.Src, nfsPrefix):
		return sm.generateNFSResources(pm, idx, job, state)
	case sm.isCloudMountSource(pm.Src):
		if sm.cloud == nil {
			return MountInfo{}, "", CloudMountUnsupportedError(pm.Src, cloudMountUnsupportedReason)
		}
		if !strings.HasPrefix(pm.Src, GCSPrefix) || pm.Profile != "" {
			return sm.cloud.CloudMountResources(sm, pm, idx, job, state)
		}
		return buildPodLevelMount(pm, idx, state), "", nil
	default:
		info := buildPodLevelMount(pm, idx, state)
		if info.Type == "pvc" && sm.pvcNeedsGCSFuseSidecar(info.Source, job, state) {
			info.NeedsGCSFuseSidecar = true
		}
		return info, "", nil
	}
}

func (sm *StorageManager) pvcNeedsGCSFuseSidecar(pvcName string, job orchestrator.JobDefinition, state *MountBuildState) bool {
	if sm.cloud == nil {
		return false
	}
	if state != nil && state.pvcNeedsSidecar != nil {
		if needsSidecar, checked := state.pvcNeedsSidecar[pvcName]; checked {
			return needsSidecar
		}
	}
	ns, err := sm.ResolveNamespace(job)
	if err != nil {
		logging.Warn("Could not resolve namespace to inspect PVC %q for GCSFuse CSI driver (%v); defaulting to \"default\".", pvcName, err)
		ns = corev1.NamespaceDefault
	}
	needsSidecar := sm.cloud.PVCNeedsGCSFuseSidecar(sm, pvcName, ns)
	if state != nil && state.pvcNeedsSidecar != nil {
		state.pvcNeedsSidecar[pvcName] = needsSidecar
	}
	return needsSidecar
}

// InspectedPVC returns the PVC metadata cached by ValidateClusterMounts for ns/pvcName.
func (sm *StorageManager) InspectedPVC(ns, pvcName string) (PVCInspectResult, bool) {
	if sm.c.inspectedPVCs == nil {
		return PVCInspectResult{}, false
	}
	res, ok := sm.c.inspectedPVCs[ns+"/"+pvcName]
	return res, ok
}

func (sm *StorageManager) setInspectedPVC(ns, pvcName string, res PVCInspectResult) {
	if sm.c.inspectedPVCs == nil {
		sm.c.inspectedPVCs = make(map[string]PVCInspectResult)
	}
	sm.c.inspectedPVCs[ns+"/"+pvcName] = res
}

// ExtractPVCInspectResult reads the bound volume, StorageClass, and provisioner annotations of a PVC.
func ExtractPVCInspectResult(pvc *corev1.PersistentVolumeClaim) PVCInspectResult {
	var storageClassName string
	if pvc.Spec.StorageClassName != nil {
		storageClassName = strings.TrimSpace(*pvc.Spec.StorageClassName)
	}
	var provisioners []string
	for _, key := range []string{"volume.kubernetes.io/storage-provisioner", "volume.beta.kubernetes.io/storage-provisioner"} {
		if ann := strings.TrimSpace(pvc.Annotations[key]); ann != "" {
			provisioners = append(provisioners, ann)
		}
	}
	return PVCInspectResult{
		VolumeName:       strings.TrimSpace(pvc.Spec.VolumeName),
		StorageClassName: storageClassName,
		Provisioners:     provisioners,
	}
}

func buildPodLevelMount(pm ParsedMount, idx int, state *MountBuildState) MountInfo {
	volType := "pvc"
	if strings.HasPrefix(pm.Src, GCSPrefix) {
		volType = "gcsfuse"
	} else if strings.HasPrefix(pm.Src, "/") {
		volType = "hostPath"
	}

	volName := fmt.Sprintf("vol-%d", idx)
	if volType == "pvc" {
		volName, _ = state.VolumeNameFor("pvc:"+pm.Src, idx)
	}

	info := MountInfo{
		Name:      volName,
		Source:    pm.Src,
		MountPath: pm.Dest,
		Type:      volType,
		ReadOnly:  pm.ReadOnly,
		Options:   pm.Options,
		SubPath:   pm.SubPath,
	}

	if volType == "gcsfuse" {
		if pm.SubPath != "" {
			info.Options = normalizeGCSMountOptions(info.Options + ",only-dir=" + pm.SubPath)
			info.SubPath = ""
		}
		key := fmt.Sprintf("gcs:%s\x00%s\x00%s", pm.Src, info.Options, canonicalAttributesKey(pm.Attributes))
		var reused bool
		info.Name, reused = state.VolumeNameFor(key, idx)
		// Warn once per shared inline volume rather than in parseSingleVolume so ValidateMounts + ProcessMounts does not warn twice.
		if len(pm.Attributes) > 0 {
			info.Attributes = pm.Attributes
			if !reused {
				warnProfileOnlyAttributes(pm.Attributes, pm.Src)
			}
		}
	}

	return info
}

// NormalizeMountPath cleans a container mount path.
func NormalizeMountPath(p string) string {
	return path.Clean(strings.ReplaceAll(p, "\\", "/"))
}

var reservedDirs = map[string]bool{
	"/dev":   true,
	"/proc":  true,
	"/sys":   true,
	"/etc":   true,
	"/bin":   true,
	"/sbin":  true,
	"/usr":   true,
	"/lib":   true,
	"/lib64": true,
}

// CheckReservedSystemPath rejects the root directory and reserved Linux system directories.
func CheckReservedSystemPath(cleanPath string, targetName string) error {
	if cleanPath == "/" {
		return fmt.Errorf("%s cannot be the root directory '/'", targetName)
	}
	if reservedDirs[cleanPath] {
		return fmt.Errorf("%s cannot be a reserved system directory (%s)", targetName, cleanPath)
	}
	for reserved := range reservedDirs {
		if strings.HasPrefix(cleanPath, reserved+"/") {
			return fmt.Errorf("%s cannot be within a reserved system directory (%s)", targetName, reserved)
		}
	}
	return nil
}

func canonicalAttributesKey(attrs map[string]string) string {
	if len(attrs) == 0 {
		return ""
	}
	b, _ := json.Marshal(attrs)
	return string(b)
}

// ValidateJobMounts validates --mount values for syntax, reserved system paths, and duplicate sources/destinations.
func (sm *StorageManager) ValidateJobMounts(mounts []string) error {
	seenSources := make(map[string]bool)
	seenDestinations := make(map[string]bool)

	for _, vStr := range mounts {
		pm, err := sm.ParseSingleVolume(vStr)
		if err != nil {
			return err
		}

		cleanDest := NormalizeMountPath(pm.Dest)
		if err := CheckReservedSystemPath(cleanDest, fmt.Sprintf("mount destination %q", pm.Dest)); err != nil {
			return err
		}

		dupSrc, optsForKey := canonicalMountSourceKey(pm.Src, pm.SubPath, pm.Options, pm.Profile != "")
		sourceKey := dupSrc
		if pm.Profile != "" {
			sourceKey += ";profile=" + pm.Profile
		}
		sourceKey += fmt.Sprintf(";ro=%t;options=%s;attributes=%s", pm.ReadOnly, optsForKey, canonicalAttributesKey(pm.Attributes))

		if seenSources[sourceKey] {
			return fmt.Errorf("duplicate volume source: %s", dupSrc)
		}
		if seenDestinations[cleanDest] {
			return fmt.Errorf("duplicate volume destination: %s", pm.Dest)
		}
		seenSources[sourceKey] = true
		seenDestinations[cleanDest] = true
	}
	return nil
}

// ResolveNamespace returns the namespace that storage gateways of job are created in.
func (sm *StorageManager) ResolveNamespace(job orchestrator.JobDefinition) (string, error) {
	if ns := strings.TrimSpace(job.GKENamespace); ns != "" {
		return ns, nil
	}
	ns, err := sm.c.CurrentNamespace(job.ClusterName, job.ClusterLocation, job.ProjectID)
	if err != nil {
		return "", fmt.Errorf("failed to resolve namespace for storage gateway: %w", err)
	}
	if ns == "" {
		return "", fmt.Errorf("resolved an empty namespace for storage gateway. Specify one explicitly with --gke-namespace")
	}
	return ns, nil
}

func (sm *StorageManager) generateNFSResources(pm ParsedMount, idx int, job orchestrator.JobDefinition, state *MountBuildState) (MountInfo, string, error) {
	server, share, err := parseNFSSource(pm.Src)
	if err != nil {
		return MountInfo{}, "", err
	}

	if err := sm.CheckNFSPVCreatePermission(pm.Src, job.DryRunManifest != ""); err != nil {
		return MountInfo{}, "", err
	}

	pvcName := NFSGatewayPVCName(server, share)
	params := NFSGatewayTemplateParams{
		PVCName:               pvcName,
		IP:                    server,
		Share:                 share,
		Capacity:              nfsGatewayCapacity,
		GatewayMetadataParams: sm.GatewayMetadata(storageTypeNFS, job.WorkloadName),
	}
	info, pvYAML, pvName, ns, err := sm.RenderNFSGateway(params, pm, idx, job, state)
	if err != nil || pvYAML == "" {
		return info, pvYAML, err
	}

	if err := sm.CheckExistingGatewayPV(pvName, pvcName, ns, pvYAML, job.DryRunManifest != ""); err != nil {
		return MountInfo{}, "", err
	}

	return info, pvYAML, nil
}

// NFSGatewayPVCName returns the gateway PVC name for an NFS export.
func NFSGatewayPVCName(server, share string) string {
	prefix := nfsGatewayPrefix + "-"
	budget := MaxGeneratedPVCNameLength - len(prefix)
	name := ShortenWithDigest(SanitizePVCName(server+"-"+share), server+"/"+share, budget)
	return SanitizePVCName(prefix + name)
}

// RenderNFSGateway renders the filestore.tmpl gateway PV/PVC shared by NFS and Filestore mounts and returns
// the Pod volume for it; the manifest is empty when an earlier mount of the job already declared the gateway.
func (sm *StorageManager) RenderNFSGateway(
	params NFSGatewayTemplateParams, pm ParsedMount, idx int,
	job orchestrator.JobDefinition, state *MountBuildState,
) (info MountInfo, pvYAML, pvName, ns string, err error) {
	ns, err = sm.ResolveNamespace(job)
	if err != nil {
		return MountInfo{}, "", "", "", err
	}
	pvName = SanitizePVCName(params.PVCName + "-" + ns)

	info = MountInfo{
		Source:    params.PVCName,
		MountPath: pm.Dest,
		Type:      "pvc",
		ReadOnly:  pm.ReadOnly,
	}

	params.Share = strings.TrimLeft(params.Share, "/")
	target := formatNFSExport(params.IP, "/"+params.Share)
	name, reused := state.VolumeNameFor(pvName, idx)
	info.Name = name
	if err := state.recordGatewayTarget(pvName, target); err != nil {
		return MountInfo{}, "", "", "", err
	}
	if reused {
		return info, "", pvName, ns, nil
	}

	params.PVName = pvName
	params.Namespace = ns
	pvYAML, err = sm.renderNFSTemplate(params)
	if err != nil {
		return MountInfo{}, "", "", "", err
	}
	return info, pvYAML, pvName, ns, nil
}

func (sm *StorageManager) renderNFSTemplate(params NFSGatewayTemplateParams) (string, error) {
	filestoreTmpl, err := ParseTextTemplate(sm.c.CustomTemplatesPath, "filestore.tmpl")
	if err != nil {
		return "", fmt.Errorf("failed to parse filestore template: %w", err)
	}
	var buf bytes.Buffer
	if err := filestoreTmpl.Execute(&buf, params); err != nil {
		return "", fmt.Errorf("failed to execute filestore template: %w", err)
	}
	pvYAML := buf.String()
	warn, err := validateRenderedNFSGateway(params.PVName, params.Namespace, pvYAML)
	if err != nil {
		return "", err
	}
	if warn != "" {
		logging.Warn("%s", warn)
	}
	if msg := UnmanagedGatewayWarning(params.PVName, pvYAML); msg != "" {
		logging.Warn("%s", msg)
	}
	return pvYAML, nil
}

func validateRenderedNFSGateway(pvName, expectedNS, manifest string) (string, error) {
	dec := yaml.NewDecoder(strings.NewReader(manifest))
	var warn string
	for {
		var doc struct {
			Kind     string `yaml:"kind"`
			Metadata struct {
				Namespace string `yaml:"namespace"`
			} `yaml:"metadata"`
		}
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return warn, nil
		}
		if err != nil {
			return "", fmt.Errorf(
				"failed to parse rendered gateway manifest for PV %q (if using --gke-custom-templates-path, refresh filestore.tmpl with 'gcluster job gke-template-extract'): %w",
				pvName, err)
		}
		if doc.Kind == "PersistentVolumeClaim" && expectedNS != "" && strings.TrimSpace(doc.Metadata.Namespace) == "" && warn == "" {
			warn = fmt.Sprintf(
				"gateway PVC for PV %q is missing metadata.namespace (expected %q). If you override filestore.tmpl with --gke-custom-templates-path, refresh it with 'gcluster job gke-template-extract' or add 'namespace: {{ printf \"%%q\" .Namespace }}'.",
				pvName, expectedNS)
		}
	}
}

// CheckNFSPVCreatePermission verifies cluster-scoped PersistentVolume create RBAC for static NFS-backed gateways.
func (sm *StorageManager) CheckNFSPVCreatePermission(src string, dryRun bool) error {
	if src == "" || dryRun || sm.c == nil || sm.c.nfsAuthChecked {
		return nil
	}
	kc, err := sm.OptionalFailClosedKubeClient()
	if err != nil {
		return fmt.Errorf("failed to verify cluster-scoped PersistentVolume create permission for mount %q: %w", src, err)
	}
	if kc == nil {
		return nil
	}
	allowed, err := kc.CheckAccess(context.Background(), "create", "", "persistentvolumes", "")
	if err != nil {
		return fmt.Errorf("failed to verify cluster-scoped PersistentVolume create permission for mount %q: %w", src, err)
	}
	if allowed {
		sm.c.nfsAuthChecked = true
		return nil
	}
	return fmt.Errorf(
		"mount %q requires cluster-scoped permission to create PersistentVolumes (SelfSubjectAccessReview denied create persistentvolumes). "+
			"gcluster does not fall back to inline PodSpec NFS volumes on restricted clusters. "+
			"Ask a cluster administrator to provision a PersistentVolumeClaim for this NFS export (or use an existing StorageClass) "+
			"and mount it with --mount \"<pvc-name>;<dest>\" (or --mount \"<pvc-name>/<sub-path>;<dest>\")",
		src)
}

var gcsBucketNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

func splitGCSSource(src string) (bucket string, subPath string, err error) {
	trimmed := strings.TrimPrefix(src, GCSPrefix)
	trimmed = strings.Trim(trimmed, "/")
	if trimmed == "" {
		return "", "", fmt.Errorf("invalid GCS mount %q: bucket name is missing. Expected format: gs://<bucket>[/<path>]", src)
	}
	bucket, rest, _ := strings.Cut(trimmed, "/")
	if !gcsBucketNamePattern.MatchString(bucket) {
		return "", "", fmt.Errorf("invalid GCS bucket name %q in mount %q", bucket, src)
	}
	subPath = strings.Trim(rest, "/")
	return bucket, subPath, nil
}

// GatewaySpecHash digests the PV spec fields CheckExistingGatewayPV compares. Naming gateways by it means any spec
// change (options, attributes, template, capacity, new defaults) yields a new gateway instead of clashing with the
// immutable spec of an existing one.
func GatewaySpecHash(renderedYAML string) (string, error) {
	var pv existingGatewayPV
	if err := yaml.Unmarshal([]byte(renderedYAML), &pv); err != nil {
		return "", err
	}
	spec, err := json.Marshal(pv.Spec)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(spec)
	return hex.EncodeToString(sum[:])[:6], nil
}

// ShortenWithDigest returns name, trimmed to fit maxLen, followed by a short digest of identity.
func ShortenWithDigest(name, identity string, maxLen int) string {
	sum := sha256.Sum256([]byte(identity))
	digest := hex.EncodeToString(sum[:])[:gatewayNameDigestLength]
	keep := maxLen - len(digest) - 1
	if keep < 1 {
		return digest[:min(len(digest), maxLen)]
	}
	if keep > len(name) {
		keep = len(name)
	}
	return strings.TrimRight(name[:keep], "-") + "-" + digest
}

// SplitMountOptions splits a comma-separated mount options string.
func SplitMountOptions(options string) []string {
	var out []string
	for opt := range strings.SplitSeq(options, ",") {
		if opt = strings.TrimSpace(opt); opt != "" {
			out = append(out, opt)
		}
	}
	return out
}

// OptionalFailClosedKubeClient returns the Kubernetes API client for fail-closed
// preflights that skip silently only when no kubeconfig context is wired
// (e.g. isolated unit tests), while propagating real client-init failures.
func (sm *StorageManager) OptionalFailClosedKubeClient() (KubeClient, error) {
	kc, err := sm.c.RequireKubeClient()
	if errors.Is(err, errKubeClientUninitialized) {
		return nil, nil
	}
	return kc, err
}

// CheckExistingGatewayPV reconciles an existing gateway PV with the rendered one: it waits out a PV being deleted,
// recreates a Released or Failed one, and rejects one whose spec differs.
func (sm *StorageManager) CheckExistingGatewayPV(pvName, pvcName, ns, renderedYAML string, dryRun bool) error {
	if dryRun {
		return nil
	}
	kc, err := sm.OptionalFailClosedKubeClient()
	if err != nil {
		return fmt.Errorf("failed to initialize Kubernetes client to inspect existing gateway PV %q: %w", pvName, err)
	}
	if kc == nil {
		return nil
	}

	var nextObj *unstructured.Unstructured
	for range maxGatewayPVRevalidateAttempts {
		obj := nextObj
		nextObj = nil
		if obj == nil {
			obj, err = kc.GetResource(PVGVR, "", pvName)
			if err != nil {
				if IsNotFoundOrNoMatchError(err) {
					return nil
				}
				return fmt.Errorf("failed to inspect existing gateway PV %q (needs cluster-scoped `get pv`): %w", pvName, err)
			}
		}
		replacement, replaced, err := sm.reconcileExistingGatewayPV(pvName, pvcName, ns, renderedYAML, obj)
		if err != nil || !replaced {
			return err
		}
		nextObj = replacement
	}
	return fmt.Errorf("gateway PV %q was recreated concurrently with a new UID by another operation on all %d attempts; wait a moment and resubmit", pvName, maxGatewayPVRevalidateAttempts)
}

func (sm *StorageManager) reconcileExistingGatewayPV(pvName, pvcName, ns, renderedYAML string, obj *unstructured.Unstructured) (*unstructured.Unstructured, bool, error) {
	existing, rendered, err := parseExistingAndRenderedGatewayPV(obj, pvName, renderedYAML)
	if err != nil {
		return nil, false, err
	}
	if existing.Metadata.DeletionTimestamp != "" {
		return sm.waitForGatewayRelease(pvName, pvcName, ns, obj.GetUID())
	}
	if existing.Status.Phase == "Released" || existing.Status.Phase == "Failed" {
		return sm.recreateStaleGatewayPV(pvName, existing, obj.GetUID())
	}
	if err := checkGatewayPVClaimRef(pvName, pvcName, ns, obj, sm.c.KubeContext); err != nil {
		return nil, false, err
	}
	if !gatewayPVSpecsEqual(existing, rendered) {
		return nil, false, gatewayPVSpecMismatchError(sm.c.KubeContext, pvName, pvcName, ns, existing, rendered)
	}
	return nil, false, nil
}

// checkGatewayPVClaimRef verifies an active gateway PV is not bound to or reserved for a different PVC.
// It runs after DeletionTimestamp and Released/Failed checks because terminating and Released PVs retain
// stale claimRefs that must not block wait or recreation, and reads spec.claimRef via unstructured.NestedString
// rather than adding ClaimRef to existingGatewayPV.Spec so GatewaySpecHash stays invariant.
func checkGatewayPVClaimRef(pvName, pvcName, ns string, obj *unstructured.Unstructured, kubeContext string) error {
	claimName, _, err := unstructured.NestedString(obj.Object, "spec", "claimRef", "name")
	if err != nil {
		return fmt.Errorf("failed to parse existing gateway PV %q claimRef.name: %w", pvName, err)
	}
	claimNamespace, _, err := unstructured.NestedString(obj.Object, "spec", "claimRef", "namespace")
	if err != nil {
		return fmt.Errorf("failed to parse existing gateway PV %q claimRef.namespace: %w", pvName, err)
	}
	if claimName == "" && claimNamespace == "" {
		return nil
	}
	if claimNamespace == ns && claimName == pvcName {
		return nil
	}
	deletePV := KubectlCommandLine(kubeContext, "delete", "pv", pvName)
	if len(validation.IsDNS1123Subdomain(claimName)) == 0 && len(validation.IsDNS1123Label(claimNamespace)) == 0 {
		boundClaim := claimNamespace + "/" + claimName
		deletePVC := KubectlCommandLine(kubeContext, "delete", "pvc", claimName, "-n", claimNamespace)
		return fmt.Errorf(
			"gateway PV %q already exists and is bound to or reserved for PersistentVolumeClaim %q, so it cannot be claimed by %s/%s. "+
				"Once %q no longer needs it, delete the conflicting PVC first (`%s`) and then delete the PV (`%s`), "+
				"or pre-provision a PersistentVolumeClaim and mount it with --mount \"<pvc-name>;<dest>\"",
			pvName, boundClaim, ns, pvcName, boundClaim, deletePVC, deletePV)
	}
	return fmt.Errorf(
		"gateway PV %q already exists with %s, so it cannot be claimed by %s/%s. "+
			"Once it is no longer needed, delete the PV (`%s`), "+
			"or pre-provision a PersistentVolumeClaim and mount it with --mount \"<pvc-name>;<dest>\"",
		pvName, describeInvalidClaimRef(claimNamespace, claimName), ns, pvcName, deletePV)
}

func describeInvalidClaimRef(claimNamespace, claimName string) string {
	switch {
	case claimName != "" && claimNamespace != "":
		return fmt.Sprintf("an invalid spec.claimRef target %q/%q", claimNamespace, claimName)
	case claimName != "":
		return fmt.Sprintf("a partial spec.claimRef for PersistentVolumeClaim %q (missing claimRef.namespace)", claimName)
	default:
		return fmt.Sprintf("a partial spec.claimRef for namespace %q (empty claimRef.name)", claimNamespace)
	}
}

func parseExistingAndRenderedGatewayPV(obj *unstructured.Unstructured, pvName, renderedYAML string) (existing, rendered existingGatewayPV, err error) {
	if obj == nil {
		return existing, rendered, fmt.Errorf("existing gateway PV %q returned empty object", pvName)
	}
	raw, err := obj.MarshalJSON()
	if err != nil {
		return existing, rendered, fmt.Errorf("failed to serialize existing gateway PV %q: %w", pvName, err)
	}
	if err := yaml.Unmarshal(raw, &existing); err != nil {
		return existing, rendered, fmt.Errorf("failed to parse existing gateway PV %q: %w", pvName, err)
	}
	if err := yaml.Unmarshal([]byte(renderedYAML), &rendered); err != nil {
		return existing, rendered, fmt.Errorf("failed to parse rendered gateway PV %q (if using --gke-custom-templates-path, refresh templates with 'gcluster job gke-template-extract'): %w", pvName, err)
	}
	return existing, rendered, nil
}

func gatewayPVSpecMismatchError(kubeCtx, pvName, pvcName, ns string, existing, rendered existingGatewayPV) error {
	targetDesc, dataDesc := "this bucket/profile", "Bucket data"
	if rendered.Spec.NFS != nil {
		targetDesc, dataDesc = "this NFS export", "NFS export data"
	}
	replaceSuffix := fmt.Sprintf(
		"To replace %s gateway once existing jobs finish: cancel those jobs "+
			"(`%s` lists them under Used By), then run "+
			"`%s` and `%s`, and resubmit. "+
			"%s is not affected (reclaimPolicy: Retain)",
		targetDesc,
		KubectlCommandLine(kubeCtx, "describe", "pvc", pvcName, "-n", ns),
		KubectlCommandLine(kubeCtx, "delete", "pvc", pvcName, "-n", ns),
		KubectlCommandLine(kubeCtx, "delete", "pv", pvName),
		dataDesc)
	if existing.Spec.NFS != nil && rendered.Spec.NFS != nil {
		if existing.Spec.NFS.Server != rendered.Spec.NFS.Server || existing.Spec.NFS.Path != rendered.Spec.NFS.Path {
			existingExport := formatNFSExport(existing.Spec.NFS.Server, existing.Spec.NFS.Path)
			renderedExport := formatNFSExport(rendered.Spec.NFS.Server, rendered.Spec.NFS.Path)
			return fmt.Errorf(
				"gateway PV %q (for namespace %q) already serves a different NFS export %q (requested %q). "+
					"If both exports are needed concurrently (for example when export names collide after PVC sanitization), "+
					"pre-provision a distinct PersistentVolumeClaim and mount it with --mount \"<pvc-name>;<dest>\". %s",
				pvName, ns, existingExport, renderedExport, replaceSuffix)
		}
		if !storageQuantitiesEqual(existing.Spec.Capacity.Storage, rendered.Spec.Capacity.Storage) {
			return fmt.Errorf(
				"gateway PV %q (for namespace %q) has capacity %q, while %s now requests %q (for example after resizing the backing share). %s",
				pvName, ns, existing.Spec.Capacity.Storage, targetDesc, rendered.Spec.Capacity.Storage, replaceSuffix)
		}
	}
	return fmt.Errorf(
		"gateway PV %q already exists with different settings (created by an older gcluster version or a custom template). "+
			"It is shared by every job in namespace %q that mounts %s. %s",
		pvName, ns, targetDesc, replaceSuffix)
}

func gatewayPVSpecsEqual(existing, rendered existingGatewayPV) bool {
	return existing.Spec.StorageClassName == rendered.Spec.StorageClassName &&
		storageQuantitiesEqual(existing.Spec.Capacity.Storage, rendered.Spec.Capacity.Storage) &&
		reflect.DeepEqual(existing.Spec.MountOptions, rendered.Spec.MountOptions) &&
		reflect.DeepEqual(existing.Spec.CSI, rendered.Spec.CSI) &&
		reflect.DeepEqual(existing.Spec.NFS, rendered.Spec.NFS)
}

func storageQuantitiesEqual(a, b string) bool {
	qa, errA := resource.ParseQuantity(strings.TrimSpace(a))
	qb, errB := resource.ParseQuantity(strings.TrimSpace(b))
	if errA == nil && errB == nil {
		return qa.Cmp(qb) == 0
	}
	return strings.TrimSpace(a) == strings.TrimSpace(b)
}

func isTransientPVPollError(err error) bool {
	var netErr net.Error
	return errors.Is(err, context.DeadlineExceeded) ||
		(errors.As(err, &netErr) && netErr.Timeout()) ||
		apierrors.IsTimeout(err) ||
		apierrors.IsServerTimeout(err) ||
		apierrors.IsServiceUnavailable(err) ||
		apierrors.IsTooManyRequests(err)
}

func (sm *StorageManager) waitForPVDeleted(kc KubeClient, pvName string, expectedUID k8stypes.UID, timeout time.Duration) (replacement *unstructured.Unstructured, timedOut bool, err error) {
	nowFn := time.Now
	if sm.Now != nil {
		nowFn = sm.Now
	}
	var lastTransientErr error
	deadline := nowFn().Add(timeout)
	for {
		obj, err := kc.GetResource(PVGVR, "", pvName)
		if IsNotFoundOrNoMatchError(err) {
			return nil, false, nil
		}
		if err != nil {
			if !isTransientPVPollError(err) {
				return nil, false, err
			}
			lastTransientErr = err
		} else {
			if expectedUID != "" && obj != nil && obj.GetUID() != expectedUID {
				return obj, false, nil
			}
			lastTransientErr = nil
		}
		remaining := deadline.Sub(nowFn())
		if remaining <= 0 {
			if lastTransientErr != nil {
				return nil, false, lastTransientErr
			}
			return nil, true, nil
		}
		sm.c.Sleep(min(gatewayPVPollInterval, remaining))
	}
}

func (sm *StorageManager) recreateStaleGatewayPV(pvName string, existing existingGatewayPV, expectedUID k8stypes.UID) (*unstructured.Unstructured, bool, error) {
	phase := existing.Status.Phase
	if existing.Metadata.Labels[ManagedByLabel] != ManagedByValue {
		return nil, false, fmt.Errorf(
			"gateway PV %q already exists in %s state (left behind after its PVC was deleted) and cannot rebind. "+
				"It is not labelled %s=%s, so gcluster will not delete it. Delete it with `%s` and resubmit",
			pvName, phase, ManagedByLabel, ManagedByValue,
			KubectlCommandLine(sm.c.KubeContext, "delete", "pv", pvName))
	}

	logging.Info("Recreating stale gateway PV %q (%s)", pvName, phase)
	kc, err := sm.c.RequireKubeClient()
	if err != nil {
		return nil, false, fmt.Errorf("failed to delete stale gateway PV %q: %w", pvName, err)
	}
	var pre *metav1.Preconditions
	if expectedUID != "" {
		pre = &metav1.Preconditions{UID: &expectedUID}
	}
	if err := kc.DeleteResource(PVGVR, "", pvName, pre); err != nil {
		if IsNotFoundOrNoMatchError(err) {
			return nil, false, nil
		}
		if pre != nil && apierrors.IsConflict(err) {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("failed to delete stale gateway PV %q: %w", pvName, err)
	}
	replacement, timedOut, err := sm.waitForPVDeleted(kc, pvName, expectedUID, staleGatewayDeleteTimeout)
	if err != nil {
		return nil, false, fmt.Errorf("failed to verify deletion of stale gateway PV %q: %w", pvName, err)
	}
	if timedOut {
		return nil, false, fmt.Errorf("timed out after %s waiting for stale gateway PV %q to finish deleting", staleGatewayDeleteTimeout, pvName)
	}
	return replacement, replacement != nil, nil
}

func (sm *StorageManager) claimedAt() string {
	now := time.Now
	if sm.Now != nil {
		now = sm.Now
	}
	return now().UTC().Format(time.RFC3339Nano)
}

// waitForGatewayRelease waits out a gateway deleted by a recent cleanup, so an immediate resubmit recreates it.
func (sm *StorageManager) waitForGatewayRelease(pvName, pvcName, ns string, expectedUID k8stypes.UID) (*unstructured.Unstructured, bool, error) {
	logging.Info("Waiting up to %s for storage gateway PV %q from a previous job to finish deleting...", gatewayReleaseTimeout, pvName)
	kc, err := sm.c.RequireKubeClient()
	if err != nil {
		return nil, false, fmt.Errorf("failed to wait for gateway PV %q to finish deleting: %w", pvName, err)
	}
	replacement, timedOut, err := sm.waitForPVDeleted(kc, pvName, expectedUID, gatewayReleaseTimeout)
	if err != nil {
		return nil, false, fmt.Errorf("failed to wait for gateway PV %q to finish deleting: %w", pvName, err)
	}
	if !timedOut {
		return replacement, replacement != nil, nil
	}
	kubeCtx := sm.c.KubeContext
	return nil, false, fmt.Errorf(
		"gateway PV %q is being deleted and is waiting for PVC %s/%s to be released. "+
			"Cancel the jobs that mount it (`%s` lists them under Used By), "+
			"then run `%s` and resubmit",
		pvName, ns, pvcName,
		KubectlCommandLine(kubeCtx, "describe", "pvc", pvcName, "-n", ns),
		KubectlCommandLine(kubeCtx, "delete", "pvc", pvcName, "-n", ns, "--ignore-not-found"))
}

// UnmanagedGatewayWarning warns when a rendered gateway PV lacks the labels gateway cleanup selects on.
func UnmanagedGatewayWarning(pvName, manifest string) string {
	var pv existingGatewayPV
	if yaml.Unmarshal([]byte(manifest), &pv) != nil || pv.Metadata.Labels[ManagedByLabel] == ManagedByValue {
		return ""
	}
	return fmt.Sprintf(
		"gateway PV %q is missing label %s=%s, so gcluster cannot identify it for storage cleanup. "+
			"If you override gateway templates with --gke-custom-templates-path, add the labels to the PV and PVC via "+
			"{{ .ManagedByLabel }}: {{ .ManagedByValue }}",
		pvName, ManagedByLabel, ManagedByValue)
}

// SanitizePVCName makes name a valid DNS-1123 PVC name.
func SanitizePVCName(name string) string {
	name = strings.ToLower(name)
	name = strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			return r
		}
		return '-'
	}, name)
	for strings.Contains(name, "--") {
		name = strings.ReplaceAll(name, "--", "-")
	}
	if len(name) > 253 {
		name = name[:253]
	}
	name = strings.Trim(name, "-")
	return name
}

// ValidateClusterMounts runs pre-submit cluster checks for --mount entries (cloud URI/CSI guards, NFS PV RBAC, PVC existence and access modes).
func (sm *StorageManager) ValidateClusterMounts(job orchestrator.JobDefinition) error {
	sm.c.resetStorageCaches()
	if len(job.RawMounts) == 0 || job.DryRunManifest != "" {
		return nil
	}

	pvcReqs, cloudMounts, firstNFSMount, err := sm.collectClusterMountTargets(job.RawMounts)
	if err != nil {
		return err
	}

	if err := sm.validateCloudMountSchemes(job.ProjectID, cloudMounts); err != nil {
		return err
	}

	if err := sm.CheckNFSPVCreatePermission(firstNFSMount, false); err != nil {
		return err
	}

	if len(pvcReqs) == 0 {
		return nil
	}
	kc, err := sm.OptionalFailClosedKubeClient()
	if err != nil {
		return fmt.Errorf("failed to initialize Kubernetes client for PVC mount validation: %w", err)
	}
	if kc == nil {
		return nil
	}

	ns, err := sm.ResolveNamespace(job)
	if err != nil {
		return err
	}

	totalNodes, breakdown := effectiveWorkloadNodes(job)
	for _, req := range pvcReqs {
		if err := sm.validateSingleUserPVC(kc, req, ns, totalNodes, breakdown); err != nil {
			return err
		}
	}

	return nil
}

func effectiveWorkloadNodes(job orchestrator.JobDefinition) (totalNodes int, breakdown string) {
	if job.Pathways.RunSPSWorkload != "" {
		return 1, ""
	}
	numSlices, nodesPerSlice := max(1, job.NumSlices), max(1, job.NodesPerSlice)
	totalNodes = numSlices * nodesPerSlice
	breakdown = fmt.Sprintf("numSlices=%d, nodesPerSlice=%d", numSlices, nodesPerSlice)
	if job.IsPathwaysJob {
		totalNodes++
		breakdown += ", plus 1 Pathways head node"
	}
	return totalNodes, breakdown
}

func (sm *StorageManager) collectClusterMountTargets(rawMounts []string) (pvcReqs []userPVCRequest, cloudMounts []string, firstNFS string, err error) {
	idxByClaim := make(map[string]int)
	for _, raw := range rawMounts {
		pm, parseErr := sm.ParseSingleVolume(raw)
		if parseErr != nil {
			return nil, nil, "", parseErr
		}
		switch {
		case strings.HasPrefix(pm.Src, nfsPrefix):
			if firstNFS == "" {
				firstNFS = pm.Src
			}
		case sm.isCloudMountSource(pm.Src):
			cloudMounts = append(cloudMounts, pm.Src)
		case isPVCMountSource(pm.Src):
			recordUserPVCRequest(&pvcReqs, idxByClaim, pm)
		}
	}
	return pvcReqs, cloudMounts, firstNFS, nil
}

func recordUserPVCRequest(pvcReqs *[]userPVCRequest, idxByClaim map[string]int, pm ParsedMount) {
	idx, exists := idxByClaim[pm.Src]
	if !exists {
		idx = len(*pvcReqs)
		idxByClaim[pm.Src] = idx
		*pvcReqs = append(*pvcReqs, userPVCRequest{claim: pm.Src, firstDest: pm.Dest})
	}
	if !pm.ReadOnly && !(*pvcReqs)[idx].needsRW {
		rwSrc := pm.Src
		if pm.SubPath != "" {
			rwSrc = pm.Src + "/" + pm.SubPath
		}
		(*pvcReqs)[idx].needsRW = true
		(*pvcReqs)[idx].firstRWSrc = rwSrc
		(*pvcReqs)[idx].firstRWDest = pm.Dest
	}
}

func (sm *StorageManager) validateCloudMountSchemes(projectID string, cloudMounts []string) error {
	if len(cloudMounts) == 0 {
		return nil
	}
	if sm.cloud == nil {
		return CloudMountUnsupportedError(cloudMounts[0], cloudMountUnsupportedReason)
	}
	return sm.cloud.ValidateCloudMounts(sm, projectID, cloudMounts)
}

// CloudMountUnsupportedError rejects a cloud URI mount the target cluster cannot serve, for the given reason.
func CloudMountUnsupportedError(mount, reason string) error {
	schemeDesc := ""
	if scheme, _, ok := strings.Cut(mount, "://"); ok && scheme != "" {
		schemeDesc = fmt.Sprintf(" (%s://)", scheme)
	}
	return fmt.Errorf(
		"mount %q uses a Cloud URI%s, which %s. "+
			"On generic Kubernetes or off-cloud clusters, mount an NFS export directly with --mount \"nfs://<server>/<export>;<dest>\", "+
			"mount an existing PVC with --mount \"<pvc-name>;<dest>\", or use --mount \"/host/path;<dest>\"",
		mount, schemeDesc, reason,
	)
}

func (sm *StorageManager) validateSingleUserPVC(kc KubeClient, req userPVCRequest, ns string, totalNodes int, breakdown string) error {
	obj, err := kc.GetResource(PVCGVR, ns, req.claim)
	if err != nil {
		if IsNotFoundOrNoMatchError(err) {
			return fmt.Errorf(
				"PersistentVolumeClaim %q (mounted at %q) was not found in namespace %q. "+
					"Verify the claim name with '%s' or specify the target namespace with --gke-namespace",
				req.claim, req.firstDest, ns, KubectlCommandLine(sm.c.KubeContext, "get", "pvc", "-n", ns))
		}
		if IsForbiddenError(err) {
			logging.Warn("Permission denied inspecting PersistentVolumeClaim %q in namespace %q (%v); skipping pre-submit PVC existence and accessMode check.",
				req.claim, ns, err)
			return nil
		}
		return fmt.Errorf("failed to inspect PersistentVolumeClaim %q in namespace %q: %w", req.claim, ns, err)
	}

	pvcObj, err := DecodeUnstructured[corev1.PersistentVolumeClaim](obj)
	if err != nil {
		return fmt.Errorf("failed to parse PersistentVolumeClaim %q in namespace %q: %w", req.claim, ns, err)
	}
	if err := validatePVCState(req, pvcObj, ns); err != nil {
		return err
	}

	sm.setInspectedPVC(ns, req.claim, ExtractPVCInspectResult(pvcObj))

	modes := pvcObj.Status.AccessModes
	if len(modes) == 0 {
		modes = pvcObj.Spec.AccessModes
	}
	return validatePVCAccessModes(req, modes, totalNodes, breakdown)
}

func validatePVCState(req userPVCRequest, pvcObj *corev1.PersistentVolumeClaim, ns string) error {
	if pvcObj.DeletionTimestamp != nil && !pvcObj.DeletionTimestamp.IsZero() {
		return fmt.Errorf(
			"PersistentVolumeClaim %q (mounted at %q) in namespace %q is Terminating (marked for deletion) and cannot be mounted by new pods",
			req.claim, req.firstDest, ns)
	}
	if strings.EqualFold(strings.TrimSpace(string(pvcObj.Status.Phase)), string(corev1.ClaimLost)) {
		return fmt.Errorf(
			"PersistentVolumeClaim %q (mounted at %q) in namespace %q is in Lost phase (its underlying PersistentVolume is no longer available)",
			req.claim, req.firstDest, ns)
	}
	if pvcObj.Spec.VolumeMode != nil && strings.EqualFold(strings.TrimSpace(string(*pvcObj.Spec.VolumeMode)), string(corev1.PersistentVolumeBlock)) {
		return fmt.Errorf(
			"PersistentVolumeClaim %q (mounted at %q) in namespace %q has volumeMode \"Block\", which is not supported by --mount (requires Filesystem volumeMode)",
			req.claim, req.firstDest, ns)
	}
	return nil
}

func validatePVCAccessModes(req userPVCRequest, modes []corev1.PersistentVolumeAccessMode, totalNodes int, breakdown string) error {
	if len(modes) == 0 {
		return nil
	}
	hasRWX := slices.Contains(modes, corev1.ReadWriteMany)
	hasROX := slices.Contains(modes, corev1.ReadOnlyMany)
	hasWritable := hasRWX || slices.Contains(modes, corev1.ReadWriteOnce) || slices.Contains(modes, corev1.ReadWriteOncePod)

	if totalNodes > 1 {
		if !hasRWX && !hasROX {
			return fmt.Errorf(
				"PersistentVolumeClaim %q (mounted at %q) has accessModes %v, which does not allow mounting across multiple nodes, "+
					"but this job requests %d nodes (%s). "+
					"Single-node (ReadWriteOnce) and single-Pod (ReadWriteOncePod) volumes cannot be attached to multiple hosts simultaneously and will fail with Multi-Attach errors. "+
					"Use a ReadWriteMany (or ReadOnlyMany for read-only mounts) PVC, mount an NFS share with --mount \"nfs://<server>/<export>;%s\", or use a node-local path with --mount \"/host/path;%s\"",
				req.claim, req.firstDest, modes, totalNodes, breakdown, req.firstDest, req.firstDest)
		}
		if req.needsRW && !hasRWX {
			return fmt.Errorf(
				"PersistentVolumeClaim %q (mounted read-write at %q) has accessModes %v and does not support ReadWriteMany across %d nodes (%s). "+
					"Mount the PVC read-only (--mount \"%s;%s;ro\") or use a ReadWriteMany PVC or --mount \"nfs://<server>/<export>;%s;rw\"",
				req.claim, req.firstRWDest, modes, totalNodes, breakdown, req.firstRWSrc, req.firstRWDest, req.firstRWDest)
		}
		return nil
	}

	if req.needsRW && !hasWritable {
		return fmt.Errorf(
			"PersistentVolumeClaim %q (mounted read-write at %q) has read-only accessModes %v. "+
				"Mount the PVC read-only (--mount \"%s;%s;ro\") or use a writable PVC",
			req.claim, req.firstRWDest, modes, req.firstRWSrc, req.firstRWDest)
	}
	return nil
}

// RunStorageProfilePreflight checks that profile= mounts can be satisfied by the cluster and bucket on platforms
// with cloud mounts.
func (sm *StorageManager) RunStorageProfilePreflight(rawMounts []string, projectID, clusterLocation string, dryRun bool) error {
	if sm.cloud == nil {
		return nil
	}
	return sm.cloud.StorageProfilePreflight(sm, rawMounts, projectID, clusterLocation, dryRun)
}

// resetStorageCaches clears the per-submit PVC inspection results and the NFS PersistentVolume permission check.
func (c *Client) resetStorageCaches() {
	c.storageCache = storageCache{inspectedPVCs: make(map[string]PVCInspectResult)}
}

// verifyStorageGateways runs after a successful apply and rolls the job back if a concurrent cleanup removed one of
// its toolkit-managed storage gateways.
func (c *Client) verifyStorageGateways(manifest, jobSetName string, extraPrefixes []string) error {
	claims, err := manifestGatewayClaims(manifest, extraPrefixes)
	if err != nil {
		logging.Warn("Could not inspect manifest for storage gateways: %v", err)
	}
	if len(claims) == 0 {
		return nil
	}
	if _, err := c.RequireKubeClient(); err != nil {
		logging.Warn("Could not verify storage gateways: %v", err)
		return nil
	}
	ns, err := c.CurrentNamespace("", "", "")
	if err != nil {
		logging.Warn("Could not verify storage gateways: %v", err)
		return nil
	}
	for _, claim := range claims {
		removed, pvName, err := c.gatewayRemoved(ns, claim)
		if err != nil {
			logging.Warn("Could not verify storage gateway '%s': %v", claim, err)
			continue
		}
		if removed {
			if pvName == "" {
				pvName = SanitizePVCName(claim + "-" + ns)
			}
			return c.rollBackJob(ns, jobSetName, fmt.Errorf("storage gateway %q was removed by a concurrent cleanup; resubmit to recreate it "+
				"(if it fails again, run `%s` and `%s`)",
				claim,
				KubectlCommandLine(c.KubeContext, "delete", "pvc", claim, "-n", ns, "--ignore-not-found"),
				KubectlCommandLine(c.KubeContext, "delete", "pv", pvName, "--ignore-not-found")))
		}
	}
	return nil
}

// gatewayRemoved reports whether the gateway PVC or its PV is gone, being deleted, or still bound to a deleted PVC,
// along with the PVC's spec.volumeName when available.
func (c *Client) gatewayRemoved(ns, claim string) (bool, string, error) {
	pvc, err := c.KubeClient.GetResource(PVCGVR, ns, claim)
	if apierrors.IsNotFound(err) {
		return true, "", nil
	}
	if err != nil {
		return false, "", err
	}
	pvName, _, _ := unstructured.NestedString(pvc.Object, "spec", "volumeName")
	if pvc.GetDeletionTimestamp() != nil || pvName == "" {
		return pvc.GetDeletionTimestamp() != nil, pvName, nil
	}
	pv, err := c.KubeClient.GetResource(PVGVR, "", pvName)
	if apierrors.IsNotFound(err) {
		return true, pvName, nil
	}
	if err != nil {
		return false, pvName, err
	}
	boundUID, _, _ := unstructured.NestedString(pv.Object, "spec", "claimRef", "uid")
	return pv.GetDeletionTimestamp() != nil || (boundUID != "" && boundUID != string(pvc.GetUID())), pvName, nil
}

func (c *Client) rollBackJob(ns, jobSetName string, cause error) error {
	if !c.JobSetEnabled() {
		return c.rollBackBatchJob(ns, jobSetName, cause)
	}
	if err := c.KubeClient.DeleteResource(JobSetGVR, ns, jobSetName, nil); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("%w; rolling back job %q also failed, delete it with `%s`: %v", cause, jobSetName, KubectlCommandLine(c.KubeContext, "delete", "jobset", jobSetName, "-n", ns), err)
	}
	return fmt.Errorf("job %q was not started: %w", jobSetName, cause)
}

func (c *Client) rollBackBatchJob(ns, name string, cause error) error {
	if _, _, _, err := c.cancelFallbackBatchJob(ns, name); err != nil {
		return fmt.Errorf("%w; rolling back batch/v1 job %q also failed, delete it with `%s` and `%s`: %v",
			cause, name,
			KubectlCommandLine(c.KubeContext, "delete", "job", name, "-n", ns),
			KubectlCommandLine(c.KubeContext, "delete", "service", name, "-n", ns),
			err)
	}
	return fmt.Errorf("job %q was not started: %w", name, cause)
}

// manifestGatewayClaims returns the toolkit gateway PVCs declared in manifest along with any YAML parse error encountered.
func manifestGatewayClaims(manifest string, extraPrefixes []string) ([]string, error) {
	docs, err := SplitYAMLDocuments(manifest)
	if err != nil {
		return nil, err
	}
	var claims []string
	var firstErr error
	for _, doc := range docs {
		var obj struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if err := k8syaml.Unmarshal([]byte(doc), &obj); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if obj.Kind == "PersistentVolumeClaim" && IsGatewayClaimName(obj.Metadata.Name, extraPrefixes) {
			claims = append(claims, obj.Metadata.Name)
		}
	}
	return claims, firstErr
}
