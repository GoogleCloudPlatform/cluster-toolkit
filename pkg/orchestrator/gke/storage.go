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

package gke

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"

	filestore "cloud.google.com/go/filestore/apiv1"
	"cloud.google.com/go/filestore/apiv1/filestorepb"
	crm "google.golang.org/api/cloudresourcemanager/v1"
	iamapi "google.golang.org/api/iam/v1"
	"google.golang.org/api/iterator"
	gcs "google.golang.org/api/storage/v1"

	"gopkg.in/yaml.v2"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	k8syaml "sigs.k8s.io/yaml"
)

const (
	volumeAttributeKeyCharset = `[A-Za-z0-9][A-Za-z0-9._-]*`
	// A gateway PV is named <pvc>-<namespace> and must fit the 253 character DNS
	// subdomain limit, so the PVC budget reserves 63 for the namespace label plus
	// the joining '-'.
	maxGeneratedPVCNameLength = 189

	gcsFuseGatewayPrefix   = "gcluster-gcsfuse"
	filestoreGatewayPrefix = "gcluster-filestore"
	nfsGatewayPrefix       = "gcluster-nfs"
	gcsFuseGatewayCapacity = "5Gi" // Ignored by GCSFuse CSI driver, required by Kubernetes.
	nfsGatewayCapacity     = "1Ti" // Nominal capacity required by Kubernetes PV/PVC schema for static NFS bindings.

	gatewayNameDigestLength = 10

	// Gateway cleanup selects on these labels; templates receive them as params.
	managedByLabel       = "gcluster.google.com/managed-by"
	managedByValue       = "cluster-toolkit"
	storageTypeLabel     = "gcluster.google.com/storage-type"
	storageTypeGCSFuse   = "gcsfuse"
	storageTypeFilestore = "filestore"
	storageTypeNFS       = "nfs"

	// Submit stamps these on gateway PVCs so cleanup can tell a gateway was just reused.
	lastClaimedAtAnnotation = "gcluster.google.com/last-claimed-at"
	lastClaimedByAnnotation = "gcluster.google.com/last-claimed-by"
	// gatewayReleaseTimeout bounds how long submit waits for a gateway that is still being deleted.
	gatewayReleaseTimeout = 2 * time.Minute

	gcsFuseCSIDriver                 = "gcsfuse.csi.storage.gke.io"
	servingProfileStorageClass       = "gcsfusecsi-serving"
	checkpointingProfileStorageClass = "gcsfusecsi-checkpointing"

	// minGCSFuseProfileGKEVersion is the first GKE version with storage profile StorageClasses.
	minGCSFuseProfileGKEVersion = "1.35.1-gke.1616000"
	gcsFuseProfileSelector      = "gke-gcsfuse/profile=true"

	gcsFuseProfileDocsURL = "https://cloud.google.com/kubernetes-engine/docs/how-to/persistent-volumes/gcsfuse-profiles"
	gcsFuseProfileIAMURL  = gcsFuseProfileDocsURL + "#configure_permissions"
	anywhereCacheDocsURL  = "https://cloud.google.com/storage/docs/anywhere-cache"

	gkeServiceAgentTemplate = "service-%d@container-engine-robot.iam.gserviceaccount.com"

	anywhereCacheAttributePrefix = "anywhereCache"
	anywhereCacheZonesAttribute  = "anywhereCacheZones"
	// "*" lets GKE pick cache zones; "none" disables Rapid Cache.
	anywhereCacheAllZonesValue = "*"
	anywhereCacheOffValue      = "none"

	bucketRegionLocationType = "region"

	// storageAPITimeout bounds the pre-flight Cloud API calls.
	storageAPITimeout = 30 * time.Second
)

func isToolkitGatewayClaimName(claim string) bool {
	return strings.HasPrefix(claim, gcsFuseGatewayPrefix+"-") ||
		strings.HasPrefix(claim, filestoreGatewayPrefix+"-") ||
		strings.HasPrefix(claim, nfsGatewayPrefix+"-")
}

func isPVCMountSource(src string) bool {
	first, _, _ := strings.Cut(src, "/")
	return !strings.HasPrefix(src, "/") && !strings.Contains(first, ":")
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func hasSupportedMountScheme(src string) bool {
	return strings.HasPrefix(src, "gs://") || strings.HasPrefix(src, "filestore://") || strings.HasPrefix(src, "nfs://")
}

func selectPVCProvisioner(candidates ...string) string {
	var provisioner string
	for _, ann := range candidates {
		if ann = strings.TrimSpace(ann); ann == gcsFuseCSIDriver {
			return ann
		}
		if ann != "" && provisioner == "" {
			provisioner = ann
		}
	}
	return provisioner
}

func (sm *StorageManager) effectiveProjectID(jobProjectID string) string {
	if p := strings.TrimSpace(jobProjectID); p != "" {
		return p
	}
	if sm.orchestrator != nil {
		return strings.TrimSpace(sm.orchestrator.projectID)
	}
	return ""
}

func (sm *StorageManager) gatewayMetadata(storageType, workloadName string) GatewayMetadataParams {
	return GatewayMetadataParams{
		ManagedByLabel:          managedByLabel,
		ManagedByValue:          managedByValue,
		StorageTypeLabel:        storageTypeLabel,
		StorageType:             storageType,
		LastClaimedAtAnnotation: lastClaimedAtAnnotation,
		LastClaimedAt:           sm.claimedAt(),
		LastClaimedByAnnotation: lastClaimedByAnnotation,
		LastClaimedBy:           workloadName,
	}
}

func newMountBuildState() *mountBuildState {
	return &mountBuildState{
		gatewayVolumeNames: map[string]string{},
		gatewayTargets:     map[string]string{},
		pvcNeedsSidecar:    map[string]bool{},
	}
}

func (s *mountBuildState) volumeNameFor(pvName string, idx int) (name string, reused bool) {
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

func (s *mountBuildState) recordGatewayTarget(pvName, target string) error {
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
	if s.gatewayTargets == nil {
		s.gatewayTargets = map[string]string{}
	}
	s.gatewayTargets[pvName] = target
	return nil
}

// ProcessMounts parses mount strings and generates necessary K8s resources.
func (sm *StorageManager) ProcessMounts(mounts []string, job orchestrator.JobDefinition) ([]MountInfo, []string, error) {
	if sm.orchestrator == nil {
		sm.orchestrator = &GKEOrchestrator{namespace: "default"}
	}
	var mountInfos []MountInfo
	var additionalManifests []string
	state := newMountBuildState()

	for i, vStr := range mounts {
		pm, err := sm.parseSingleVolume(vStr)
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

func (sm *StorageManager) dispatchMount(pm parsedMount, idx int, job orchestrator.JobDefinition, state *mountBuildState) (MountInfo, string, error) {
	switch {
	case strings.HasPrefix(pm.Src, "filestore://"):
		return sm.generateFilestoreResources(pm, idx, job, state)
	case strings.HasPrefix(pm.Src, "nfs://"):
		return sm.generateNFSResources(pm, idx, job, state)
	case strings.HasPrefix(pm.Src, "gs://") && pm.Profile != "":
		return sm.generateGCSFuseProfileResources(pm, idx, job, state)
	default:
		info := buildPodLevelMount(pm, idx, state)
		if info.Type == "pvc" && sm.pvcNeedsGCSFuseSidecar(info.Source, job, state) {
			info.NeedsGCSFuseSidecar = true
		}
		return info, "", nil
	}
}

func (sm *StorageManager) pvcNeedsGCSFuseSidecar(pvcName string, job orchestrator.JobDefinition, state *mountBuildState) bool {
	if sm.orchestrator != nil && sm.orchestrator.mode == orchestrator.TypeK8s {
		return false
	}
	if state != nil && state.pvcNeedsSidecar != nil {
		if needsSidecar, checked := state.pvcNeedsSidecar[pvcName]; checked {
			return needsSidecar
		}
	}
	ns, err := sm.resolveNamespace(job)
	if err != nil {
		logging.Warn("Could not resolve namespace to inspect PVC %q for GCSFuse CSI driver (%v); defaulting to \"default\".", pvcName, err)
		ns = "default"
	}
	needsSidecar := sm.isGCSFuseBackedPVC(pvcName, ns)
	if state != nil && state.pvcNeedsSidecar != nil {
		state.pvcNeedsSidecar[pvcName] = needsSidecar
	}
	return needsSidecar
}

func (sm *StorageManager) getInspectedPVC(ns, pvcName string) (pvcInspectResult, bool) {
	if sm.orchestrator == nil || sm.orchestrator.inspectedPVCs == nil {
		return pvcInspectResult{}, false
	}
	res, ok := sm.orchestrator.inspectedPVCs[ns+"/"+pvcName]
	return res, ok
}

func (sm *StorageManager) setInspectedPVC(ns, pvcName string, res pvcInspectResult) {
	if sm.orchestrator == nil {
		return
	}
	if sm.orchestrator.inspectedPVCs == nil {
		sm.orchestrator.inspectedPVCs = make(map[string]pvcInspectResult)
	}
	sm.orchestrator.inspectedPVCs[ns+"/"+pvcName] = res
}

// isGCSFuseBackedPVC reports whether an existing PVC is backed by the GCSFuse CSI driver
// (via its storage-provisioner annotation, a bound PV with spec.csi.driver=gcsfuse.csi.storage.gke.io,
// or a GCSFuse StorageClass), which requires the pod to carry the gke-gcsfuse/volumes: "true" webhook annotation.
func (sm *StorageManager) isGCSFuseBackedPVC(pvcName, ns string) bool {
	if strings.HasPrefix(pvcName, gcsFuseGatewayPrefix+"-") {
		return true
	}
	if sm.orchestrator == nil {
		return false
	}

	info, ok := sm.getInspectedPVC(ns, pvcName)
	var kc KubeClient
	if !ok {
		kc = sm.orchestrator.usableKubeClient()
		if kc == nil {
			return false
		}
		pvc, found := getDecodedForGCSFuse[corev1.PersistentVolumeClaim](kc, pvcGVR, ns, pvcName, "pvc", pvcName)
		if !found {
			return false
		}
		info = extractPVCInspectResult(pvc)
	}
	if info.provisioner != "" {
		return info.provisioner == gcsFuseCSIDriver
	}
	if info.volumeName == "" && info.storageClassName == "" {
		return false
	}
	if isKnownGCSFuseProfileStorageClass(info.storageClassName) {
		return true
	}
	if kc == nil {
		kc = sm.orchestrator.usableKubeClient()
		if kc == nil {
			return false
		}
	}
	return pvUsesGCSFuseCSI(kc, info.volumeName, pvcName) ||
		storageClassUsesGCSFuseCSI(kc, info.storageClassName, pvcName)
}

func isKnownGCSFuseProfileStorageClass(storageClassName string) bool {
	lowerSC := strings.ToLower(storageClassName)
	sc := gcsFuseProfileStorageClasses[lowerSC]
	return sc != "" && sc == lowerSC
}

func getDecodedForGCSFuse[T any](kc KubeClient, gvr schema.GroupVersionResource, ns, name, resourceKind, pvcName string) (*T, bool) {
	obj, err := kc.GetResource(gvr, ns, name)
	if err != nil {
		if !k8s.IsNotFoundOrNoMatchError(err) {
			logGCSFuseInspectWarning(resourceKind, name, pvcName, err)
		}
		return nil, false
	}
	decoded, err := decodeUnstructured[T](obj)
	if err != nil {
		logGCSFuseInspectWarning(resourceKind, name, pvcName, err)
		return nil, false
	}
	return decoded, true
}

func extractPVCInspectResult(pvc *corev1.PersistentVolumeClaim) pvcInspectResult {
	var storageClassName string
	if pvc.Spec.StorageClassName != nil {
		storageClassName = strings.TrimSpace(*pvc.Spec.StorageClassName)
	}
	return pvcInspectResult{
		volumeName:       strings.TrimSpace(pvc.Spec.VolumeName),
		storageClassName: storageClassName,
		provisioner: selectPVCProvisioner(
			pvc.Annotations["volume.kubernetes.io/storage-provisioner"],
			pvc.Annotations["volume.beta.kubernetes.io/storage-provisioner"],
		),
	}
}

func pvUsesGCSFuseCSI(kc KubeClient, volumeName, pvcName string) bool {
	if volumeName == "" {
		return false
	}
	pv, ok := getDecodedForGCSFuse[corev1.PersistentVolume](kc, pvGVR, "", volumeName, "pv", pvcName)
	return ok && pv.Spec.CSI != nil && strings.TrimSpace(pv.Spec.CSI.Driver) == gcsFuseCSIDriver
}

func storageClassUsesGCSFuseCSI(kc KubeClient, storageClassName, pvcName string) bool {
	if storageClassName == "" {
		return false
	}
	sc, ok := getDecodedForGCSFuse[storagev1.StorageClass](kc, storageClassGVR, "", storageClassName, "storageclass", pvcName)
	return ok && strings.TrimSpace(sc.Provisioner) == gcsFuseCSIDriver
}

func logGCSFuseInspectWarning(resourceKind, name, pvcName string, err error) {
	if k8s.IsForbiddenError(err) {
		logging.Warn("Permission denied inspecting %s %q for PVC %q (%v). If %q is backed by GCS FUSE, the pod will not receive the required GCSFuse sidecar annotations and may fail to start. Grant 'get' permission on %s or mount the bucket directly with --mount \"gs://<bucket>;<dest>\".",
			resourceKind, name, pvcName, err, pvcName, resourceKind)
		return
	}
	logging.Warn("Could not inspect %s %q for PVC %q to check for GCSFuse CSI driver: %v.",
		resourceKind, name, pvcName, err)
}

func buildPodLevelMount(pm parsedMount, idx int, state *mountBuildState) MountInfo {
	volType := "pvc"
	if strings.HasPrefix(pm.Src, "gs://") {
		volType = "gcsfuse"
	} else if strings.HasPrefix(pm.Src, "/") {
		volType = "hostPath"
	}

	volName := fmt.Sprintf("vol-%d", idx)
	if volType == "pvc" {
		volName, _ = state.volumeNameFor("pvc:"+pm.Src, idx)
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
		info.Name, reused = state.volumeNameFor(key, idx)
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

func normalizeMountPath(p string) string {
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

func checkReservedSystemPath(cleanPath string, targetName string) error {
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

// ValidateMounts checks mounts for duplicate sources/destinations, reserved system paths, and valid formats.
func (sm *StorageManager) ValidateMounts(mounts []string) error {
	return sm.validateJobMounts(mounts, false, false)
}

func canonicalAttributesKey(attrs map[string]string) string {
	if len(attrs) == 0 {
		return ""
	}
	b, _ := json.Marshal(attrs)
	return string(b)
}

// validateJobMounts validates --mount values and, for Pathways jobs, rejects
// destinations that collide with the built-in Pathways mounts.
func (sm *StorageManager) validateJobMounts(mounts []string, isPathways bool, hasColocatedSidecar bool) error {
	seenSources := make(map[string]bool)
	seenDestinations := make(map[string]bool)

	for _, vStr := range mounts {
		pm, err := sm.parseSingleVolume(vStr)
		if err != nil {
			return err
		}

		cleanDest := normalizeMountPath(pm.Dest)
		if err := checkReservedSystemPath(cleanDest, fmt.Sprintf("mount destination %q", pm.Dest)); err != nil {
			return err
		}
		if isPathways {
			if builtin := pathwaysMountConflict(cleanDest, hasColocatedSidecar); builtin != "" {
				return fmt.Errorf("mount destination %q conflicts with built-in Pathways mount %q; choose a different path", pm.Dest, builtin)
			}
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

// pathwaysMountConflict returns the built-in Pathways mount that cleanPath
// collides with, or "" if there is none. /tmp/sidecar is only mounted when a
// colocated Python sidecar is configured.
func pathwaysMountConflict(cleanPath string, hasColocatedSidecar bool) string {
	if cleanPath == "/tmp" {
		return "/tmp"
	}
	if hasColocatedSidecar && (cleanPath == "/tmp/sidecar" || strings.HasPrefix(cleanPath, "/tmp/sidecar/")) {
		return "/tmp/sidecar"
	}
	return ""
}

// ValidateRamdiskDir checks that --gke-mtc-ramdisk-dir is an absolute,
// non-reserved path that collides with no --mount destination and, for
// Pathways jobs, no built-in Pathways mount.
func (sm *StorageManager) ValidateRamdiskDir(ramdiskDir string, rawMounts []string, isPathways bool, hasColocatedSidecar bool) error {
	if ramdiskDir == "" {
		return nil
	}
	if !strings.HasPrefix(ramdiskDir, "/") {
		return fmt.Errorf("--gke-mtc-ramdisk-dir must be an absolute path (e.g. /tmp/ramdisk), got: %q", ramdiskDir)
	}
	cleanRamdisk := normalizeMountPath(ramdiskDir)
	if err := checkReservedSystemPath(cleanRamdisk, "--gke-mtc-ramdisk-dir"); err != nil {
		return err
	}
	if isPathways {
		if builtin := pathwaysMountConflict(cleanRamdisk, hasColocatedSidecar); builtin != "" {
			return fmt.Errorf("--gke-mtc-ramdisk-dir path %q conflicts with built-in Pathways mount %q; choose a different path", ramdiskDir, builtin)
		}
	}
	for _, m := range rawMounts {
		pm, err := sm.parseSingleVolume(m)
		if err != nil {
			return err
		}
		if normalizeMountPath(pm.Dest) == cleanRamdisk {
			return fmt.Errorf("--gke-mtc-ramdisk-dir path %q conflicts with duplicate mount destination in --mount flag", ramdiskDir)
		}
	}
	return nil
}

func missingDestOrFormatErr(vStr string) error {
	if hasSupportedMountScheme(vStr) {
		return fmt.Errorf("invalid volume format: %s. Missing destination.", vStr)
	}
	return fmt.Errorf("invalid volume format: %s. Expected format: <src>;<dest>[;<mode>][;profile=<profile>][;options=<options>][;attributes=<k=v,...>]", vStr)
}

var gcsFuseProfileStorageClasses = map[string]string{
	"training":                 "gcsfusecsi-training",
	"checkpointing":            "gcsfusecsi-checkpointing",
	"serving":                  "gcsfusecsi-serving",
	"gcsfusecsi-training":      "gcsfusecsi-training",
	"gcsfusecsi-checkpointing": "gcsfusecsi-checkpointing",
	"gcsfusecsi-serving":       "gcsfusecsi-serving",
}

func supportedGCSFuseProfiles() []string {
	return slices.Sorted(maps.Keys(gcsFuseProfileStorageClasses))
}

func normalizeProfileName(profile string) (string, error) {
	sc, ok := gcsFuseProfileStorageClasses[strings.ToLower(strings.TrimSpace(profile))]
	if !ok {
		return "", fmt.Errorf("unsupported storage profile %q. Supported values are: %s", profile, strings.Join(supportedGCSFuseProfiles(), ", "))
	}
	return sc, nil
}

var volumeAttributeKeyPattern = regexp.MustCompile(`^` + volumeAttributeKeyCharset + `$`)

// profileOnlyVolumeAttributes override gcsfusecsi-* StorageClass parameters and have no effect on inline mounts.
var profileOnlyVolumeAttributes = map[string]bool{
	"anywhereCacheZones":                    true,
	"anywhereCacheTTL":                      true,
	"anywhereCacheAdmissionPolicy":          true,
	"bucketScanTimeout":                     true,
	"bucketScanResyncPeriod":                true,
	"fuseMemoryAllocatableFactor":           true,
	"fuseEphemeralStorageAllocatableFactor": true,
	"fuseFileCacheMediumPriority":           true,
}

func warnProfileOnlyAttributes(attrs map[string]string, src string) {
	var flagged []string
	for key := range attrs {
		if profileOnlyVolumeAttributes[key] {
			flagged = append(flagged, key)
		}
	}
	if len(flagged) == 0 {
		return
	}
	slices.Sort(flagged)
	logging.Warn("mount %q sets volume attribute(s) %s without profile=. These override storage profile StorageClass parameters and are expected to have no effect on an inline mount. Add profile=<training|checkpointing|serving> if you intended them to apply.",
		src, strings.Join(flagged, ", "))
}

// reservedVolumeAttributes are derived by gcluster from other --mount segments, so
// accepting them from attributes= would give the rendered manifest two sources of
// truth. Keys here MUST stay in sync with those written by buildVolumeSpec.
// Matching is case sensitive, as the GCSFuse CSI driver treats attribute keys.
var reservedVolumeAttributes = map[string]string{
	"mountOptions": "use options=<opt1>,<opt2> instead, which gcluster renders into the correct field for both inline and storage-profile mounts",
	"bucketName":   "the bucket is taken from the mount source (the first --mount field, gs://<bucket>)",
}

// volumeAttributeSeparator splits on ',' only when followed by `<key>=`, allowing comma-separated attribute values.
var volumeAttributeSeparator = regexp.MustCompile(`^[,\s]*(?:` + volumeAttributeKeyCharset + `\s*=|$)`)

func splitVolumeAttributes(raw string) []string {
	var parts []string
	start := 0
	for i := 0; i < len(raw); i++ {
		if raw[i] != ',' {
			continue
		}
		if !volumeAttributeSeparator.MatchString(raw[i+1:]) {
			continue
		}
		parts = append(parts, raw[start:i])
		start = i + 1
	}
	return append(parts, raw[start:])
}

func parseVolumeAttributes(raw string) (map[string]string, error) {
	attrs := map[string]string{}
	for _, kv := range splitVolumeAttributes(raw) {
		kv = strings.TrimSpace(kv)
		if kv == "" {
			continue
		}
		pair := strings.SplitN(kv, "=", 2)
		if len(pair) != 2 || strings.TrimSpace(pair[0]) == "" {
			return nil, fmt.Errorf("invalid volume attribute %q. Expected format: attributes=<key>=<value>[,<key>=<value>...]", kv)
		}
		key := strings.TrimSpace(pair[0])
		if !volumeAttributeKeyPattern.MatchString(key) {
			return nil, fmt.Errorf("invalid volume attribute key %q. Keys may only contain letters, digits, '.', '_' and '-'", key)
		}
		if hint, reserved := reservedVolumeAttributes[key]; reserved {
			return nil, fmt.Errorf("volume attribute %q is not accepted; %s", key, hint)
		}
		if _, dup := attrs[key]; dup {
			return nil, fmt.Errorf("duplicate volume attribute key %q", key)
		}
		val := strings.TrimSpace(pair[1])
		if val == "" {
			if key == anywhereCacheZonesAttribute {
				return nil, fmt.Errorf("invalid volume attribute %q: value must not be empty (use %s=%s to disable Rapid Cache)", kv, anywhereCacheZonesAttribute, anywhereCacheOffValue)
			}
			return nil, fmt.Errorf("invalid volume attribute %q: value must not be empty", kv)
		}
		attrs[key] = val
	}
	if len(attrs) == 0 {
		return nil, fmt.Errorf("attributes= was specified but no key=value pairs were provided")
	}
	return attrs, nil
}

func repeatedSegmentErr(segment, vStr, joinHint string) error {
	return fmt.Errorf("%s may only be specified once per --mount, but %q specifies it more than once.%s",
		segment, vStr, joinHint)
}

func parseMountSegments(segments []string, vStr string, pm *parsedMount) (mountSegments, error) {
	var out mountSegments
	modeSet := false
	optionsSet := false
	attributesSet := false

	for _, part := range segments {
		switch {
		case part == "ro" || part == "rw":
			if modeSet {
				return out, repeatedSegmentErr("ro/rw mode", vStr,
					" Specify the access mode once: ro or rw")
			}
			modeSet = true
			pm.ReadOnly = part == "ro"
		case strings.HasPrefix(part, "options="):
			if optionsSet {
				return out, repeatedSegmentErr("options=", vStr,
					" Pass every mount option in one comma separated list instead: options=<opt1>,<opt2>")
			}
			optionsSet = true
			pm.Options = strings.TrimPrefix(part, "options=")
		case strings.HasPrefix(part, "profile="):
			if out.ProfileSet {
				return out, repeatedSegmentErr("profile=", vStr,
					" A mount is backed by exactly one storage profile; use a second --mount to read the same bucket through another profile")
			}
			out.RawProfile = strings.TrimPrefix(part, "profile=")
			out.ProfileSet = true
		case strings.HasPrefix(part, "attributes="):
			if attributesSet {
				return out, repeatedSegmentErr("attributes=", vStr,
					" Pass every attribute in one comma separated list instead: attributes=<k1>=<v1>,<k2>=<v2>")
			}
			attributesSet = true
			attrs, err := parseVolumeAttributes(strings.TrimPrefix(part, "attributes="))
			if err != nil {
				return out, err
			}
			pm.Attributes = attrs
		default:
			return out, fmt.Errorf("invalid volume option or mode: %s", part)
		}
	}

	return out, nil
}

func validateGCSOnlySegments(pm parsedMount, profileSet bool) error {
	if strings.HasPrefix(pm.Src, "gs://") {
		return nil
	}

	var unsupportedSegments []string
	if pm.Options != "" {
		unsupportedSegments = append(unsupportedSegments, "options=")
	}
	if profileSet {
		unsupportedSegments = append(unsupportedSegments, "profile=")
	}
	if len(pm.Attributes) > 0 {
		unsupportedSegments = append(unsupportedSegments, "attributes=")
	}
	if len(unsupportedSegments) == 0 {
		return nil
	}

	return fmt.Errorf("volume source %q is not a GCS bucket; %s can only be used with GCS fuse volumes (gs://...)",
		pm.Src, strings.Join(unsupportedSegments, ", "))
}

func splitGCSOptionKeyValue(opt string) (key, sep, val string) {
	if idx := strings.IndexAny(opt, "=:"); idx >= 0 {
		return opt[:idx], opt[idx : idx+1], opt[idx+1:]
	}
	return opt, "", ""
}

func hasDotPathSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

func validateOnlyDirOption(opt, sep, val string, seenOnlyDir *bool) error {
	if sep == "" {
		return fmt.Errorf("invalid GCSFuse mount option %q: 'only-dir' requires a directory value (e.g., options=only-dir=<dir>)", opt)
	}
	if strings.Contains(val, "\\") || hasControlChar(val) {
		return fmt.Errorf("invalid GCSFuse mount option %q: 'only-dir' directory value must use forward slashes '/' and contain no control characters", opt)
	}
	trimmed := strings.Trim(val, "/")
	if strings.TrimSpace(trimmed) == "" {
		return fmt.Errorf("invalid GCSFuse mount option %q: 'only-dir' directory value must not be empty or root '/'", opt)
	}
	if strings.TrimSpace(trimmed) != trimmed {
		return fmt.Errorf("invalid GCSFuse mount option %q: 'only-dir' directory value must not have leading or trailing whitespace", opt)
	}
	if hasDotPathSegment(trimmed) {
		return fmt.Errorf("invalid GCSFuse mount option %q: 'only-dir' directory value must not contain '.' or '..' path segments", opt)
	}
	if *seenOnlyDir {
		return fmt.Errorf("invalid GCSFuse mount option %q: 'only-dir' may only be specified once per --mount", opt)
	}
	*seenOnlyDir = true
	return nil
}

func rejectDisallowedGCSOptionToken(opt, token string) error {
	switch token {
	case "defaults", "_netdev":
		return fmt.Errorf("invalid GCSFuse mount option %q: fstab-only options are not supported by the Cloud Storage FUSE CSI driver; remove %q from options=", opt, opt)
	case "ro", "rw", "o=ro", "o=rw":
		mode := strings.TrimPrefix(token, "o=")
		return fmt.Errorf("invalid GCSFuse mount option %q: specify the access mode as a ';%s' --mount segment instead of in options= (e.g., gs://<bucket>;<dest>;%s)", opt, mode, mode)
	}
	return nil
}

func validateGCSMountOptionToken(opt string, seenOnlyDir *bool) error {
	token := strings.TrimLeft(opt, "-")
	if err := rejectDisallowedGCSOptionToken(opt, token); err != nil {
		return err
	}
	key, sep, val := splitGCSOptionKeyValue(token)
	if key == "only-dir" || key == "only_dir" {
		if err := validateOnlyDirOption(opt, sep, val, seenOnlyDir); err != nil {
			return err
		}
	}
	if key == "implicit_dirs" || key == "only_dir" {
		hyphenated := strings.Replace(key, "_", "-", 1)
		suggestSep := sep
		if key == "only_dir" && sep != "" {
			suggestSep = "="
		}
		return fmt.Errorf("invalid GCSFuse mount option %q: the Cloud Storage FUSE CSI driver uses hyphenated %q (not fstab-style %q). Use %q in options= instead", opt, hyphenated, key, hyphenated+suggestSep+val)
	}
	if token != opt {
		if token == "" {
			return fmt.Errorf("invalid GCSFuse mount option %q: flag name is empty", opt)
		}
		return fmt.Errorf("invalid GCSFuse mount option %q: omit leading '-' in options= (the Cloud Storage FUSE CSI driver prepends '--' automatically). Use %q in options= instead", opt, token)
	}
	return nil
}

func validateGCSMountOptions(options string) error {
	seenOnlyDir := false
	for _, opt := range splitMountOptions(options) {
		if err := validateGCSMountOptionToken(opt, &seenOnlyDir); err != nil {
			return err
		}
	}
	return nil
}

func validateAndNormalizeGCSMount(pm *parsedMount, hasProfile bool) error {
	if !strings.HasPrefix(pm.Src, "gs://") {
		return nil
	}
	if pm.SubPath != "" {
		if err := validateGCSSubPath(pm.Src, pm.SubPath, pm.Options, hasProfile); err != nil {
			return err
		}
	}
	if err := validateGCSMountOptions(pm.Options); err != nil {
		return err
	}
	if pm.SubPath != "" {
		pm.SubPath = path.Clean(pm.SubPath)
	}
	if pm.Options != "" {
		pm.Options = normalizeGCSMountOptions(pm.Options)
	}
	return nil
}

func validateGCSSubPath(src, subPath, options string, hasProfile bool) error {
	if strings.Contains(subPath, "\\") || hasControlChar(subPath) {
		return fmt.Errorf("invalid GCS mount %q: sub-path %q must use forward slashes '/' and contain no control characters", src+"/"+subPath, subPath)
	}
	if hasDotPathSegment(subPath) {
		return fmt.Errorf("invalid GCS mount %q: sub-path %q must not contain '.' or '..' path segments", src+"/"+subPath, subPath)
	}
	if !hasProfile {
		if strings.Contains(subPath, ",") {
			return fmt.Errorf("inline GCS mount subpath %q cannot contain ',' because volumeAttributes.mountOptions is comma-delimited; mount the bucket or a comma-free parent prefix, use a pre-existing PVC, or use profile=<training|checkpointing|serving> (GKE %s+) to mount via Pod subPath", subPath, minGCSFuseProfileGKEVersion)
		}
		if strings.TrimSpace(subPath) != subPath {
			return fmt.Errorf("inline GCS mount subpath %q must not have leading or trailing whitespace", subPath)
		}
	}
	for _, opt := range splitMountOptions(options) {
		key, _, _ := splitGCSOptionKeyValue(strings.TrimLeft(opt, "-"))
		if key == "only-dir" || key == "only_dir" {
			return fmt.Errorf("mount %q specifies both a GCS subpath (%q) and %q in options=. Specify the subpath either in the URI (%s/%s without only-dir in options=) or on the bare bucket (%s with options=only-dir=<dir>), not both",
				src+"/"+subPath, subPath, opt, src, subPath, src)
		}
	}
	return nil
}

func normalizeGCSMountOptions(options string) string {
	opts := splitMountOptions(options)
	for i, opt := range opts {
		if key, sep, val := splitGCSOptionKeyValue(opt); key == "only-dir" && sep != "" {
			opts[i] = "only-dir=" + path.Clean(strings.Trim(val, "/"))
		}
	}
	slices.Sort(opts)
	return strings.Join(slices.Compact(opts), ",")
}

// canonicalMountSourceKey computes the duplicate-detection source and options key.
// For inline GCS mounts, only-dir=<dir> is equivalent to gs://<bucket>/<dir>.
func canonicalMountSourceKey(src, subPath, options string, hasProfile bool) (dupSrc, optsForKey string) {
	dupSrc = src
	if subPath != "" {
		return src + "/" + subPath, options
	}
	if !strings.HasPrefix(src, "gs://") || hasProfile || options == "" {
		return dupSrc, options
	}
	var remaining []string
	for _, opt := range splitMountOptions(options) {
		key, _, val := splitGCSOptionKeyValue(opt)
		if key == "only-dir" {
			dupSrc = src + "/" + val
			continue
		}
		remaining = append(remaining, opt)
	}
	return dupSrc, strings.Join(remaining, ",")
}

// hasImplicitDirsOption reports whether a comma-separated GCSFuse mountOptions string
// already configures implicit-dirs (including explicit opt-out).
func hasImplicitDirsOption(options string) bool {
	for _, token := range splitMountOptions(options) {
		key, _, _ := splitGCSOptionKeyValue(token)
		if key == "implicit-dirs" {
			return true
		}
	}
	return false
}

func (sm *StorageManager) parseSingleVolume(vStr string) (parsedMount, error) {
	parts := strings.Split(vStr, ";")
	if len(parts) < 2 {
		return parsedMount{}, missingDestOrFormatErr(vStr)
	}

	pm := parsedMount{
		Src:      parts[0],
		Dest:     parts[1],
		ReadOnly: true, // default
	}

	segments, err := parseMountSegments(parts[2:], vStr, &pm)
	if err != nil {
		return parsedMount{}, err
	}

	if err := validateMountDest(vStr, pm.Src, pm.Dest); err != nil {
		return parsedMount{}, err
	}

	if err := validateGCSOnlySegments(pm, segments.ProfileSet); err != nil {
		return parsedMount{}, err
	}

	if err := resolveMountSourceAndSubPath(&pm); err != nil {
		return parsedMount{}, err
	}

	if err := validateAndNormalizeGCSMount(&pm, segments.ProfileSet); err != nil {
		return parsedMount{}, err
	}

	if segments.ProfileSet {
		sc, err := normalizeProfileName(segments.RawProfile)
		if err != nil {
			return parsedMount{}, err
		}
		pm.Profile = sc
	}

	if err := validateSrcScheme(pm.Src, vStr); err != nil {
		return parsedMount{}, err
	}

	if strings.HasPrefix(pm.Src, "nfs://") {
		canonicalSrc, err := canonicalizeNFSMountSrc(pm.Src)
		if err != nil {
			return parsedMount{}, err
		}
		pm.Src = canonicalSrc
	}

	return pm, nil
}

func validateMountDest(vStr, src, dest string) error {
	if src == "" || dest == "" || dest == "ro" || dest == "rw" {
		return missingDestOrFormatErr(vStr)
	}
	if !strings.HasPrefix(dest, "/") {
		return fmt.Errorf("invalid volume format: %s. Mount destination %q must be an absolute path starting with '/'", vStr, dest)
	}
	return nil
}

func formatHostBracketed(host string) string {
	if strings.Contains(host, ":") && (!strings.HasPrefix(host, "[") || !strings.HasSuffix(host, "]")) {
		return "[" + host + "]"
	}
	return host
}

func formatNFSExport(server, exportPath string) string {
	return formatHostBracketed(server) + ":" + exportPath
}

func canonicalizeNFSMountSrc(src string) (string, error) {
	server, share, err := parseNFSSource(src)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("nfs://%s/%s", formatHostBracketed(server), share), nil
}

func resolveMountSourceAndSubPath(pm *parsedMount) error {
	if strings.HasPrefix(pm.Src, "gs://") {
		bucket, subPath, err := splitGCSSource(pm.Src)
		if err != nil {
			return err
		}
		pm.Src = "gs://" + bucket
		pm.SubPath = subPath
		return nil
	}
	if isPVCMountSource(pm.Src) {
		claim, subPath, err := splitPVCSource(pm.Src)
		if err != nil {
			return err
		}
		pm.Src = claim
		pm.SubPath = subPath
	}
	return nil
}

func splitPVCSource(src string) (claim string, subPath string, err error) {
	if strings.Contains(src, "\\") {
		return "", "", fmt.Errorf("invalid PVC mount %q: use forward slashes '/' in PVC sub-paths", src)
	}
	if hasControlChar(src) {
		return "", "", fmt.Errorf("invalid PVC mount %q: must not contain control characters", src)
	}
	claim, rawSub, hasSlash := strings.Cut(src, "/")
	if claim == "." || claim == ".." {
		return "", "", fmt.Errorf("invalid PVC mount %q: PVC claim name is invalid (for host paths, use an absolute path starting with '/')", src)
	}
	if errs := validation.IsDNS1123Subdomain(claim); len(errs) > 0 {
		return "", "", fmt.Errorf("invalid PVC mount %q: claim name %q is not a valid Kubernetes DNS-1123 subdomain (%s)", src, claim, errs[0])
	}
	if !hasSlash {
		return claim, "", nil
	}
	if slices.Contains(strings.Split(rawSub, "/"), "..") {
		return "", "", fmt.Errorf("invalid PVC mount %q: sub-path %q must not contain '..' path traversal segments", src, rawSub)
	}
	subPath = strings.Trim(rawSub, "/")
	if subPath != "" {
		subPath = path.Clean(subPath)
		if subPath == "." {
			subPath = ""
		}
	}
	return claim, subPath, nil
}

func parseNFSSource(src string) (server string, share string, err error) {
	trimmed := strings.TrimPrefix(src, "nfs://")
	rawServer, rawPath, hasSlash := strings.Cut(trimmed, "/")
	if rawServer == "" {
		return "", "", fmt.Errorf(
			"invalid NFS mount %q: server host is missing. Expected format: nfs://<server>/<export_path>;<dest>",
			src)
	}
	if !hasSlash || strings.Trim(rawPath, "/") == "" {
		return "", "", fmt.Errorf(
			"invalid NFS mount %q: export path is missing or root '/'. Expected format: nfs://<server>/<export_path>;<dest> "+
				"(for NFSv4 root exports '/', pre-provision a PV/PVC and mount it with --mount \"<pvc-name>;<dest>\")",
			src)
	}

	server, err = parseNFSServerHost(src, rawServer)
	if err != nil {
		return "", "", err
	}

	rawShare := strings.Trim(rawPath, "/")
	if strings.Contains(rawShare, "\\") {
		return "", "", fmt.Errorf("invalid NFS mount %q: export path %q must use forward slashes '/'", src, rawPath)
	}
	if hasControlChar(rawShare) {
		return "", "", fmt.Errorf("invalid NFS mount %q: export path %q must not contain control characters", src, rawPath)
	}
	if slices.Contains(strings.Split(rawShare, "/"), "..") {
		return "", "", fmt.Errorf("invalid NFS mount %q: export path %q must not contain '..' path traversal segments", src, rawShare)
	}
	share = path.Clean(rawShare)
	if share == "." {
		return "", "", fmt.Errorf("invalid NFS mount %q: export path %q is invalid. Expected format: nfs://<server>/<export_path>;<dest>", src, rawPath)
	}
	return server, share, nil
}

func validateNFSPort(src, port string) error {
	if port == "2049" {
		return nil
	}
	portNum, err := strconv.ParseUint(port, 10, 16)
	if err != nil || portNum == 0 || strings.HasPrefix(port, "0") {
		return fmt.Errorf(
			"invalid NFS mount %q: invalid port %q. Expected format: nfs://<server>/<export_path>;<dest> (omit ':' after the server host unless specifying port 2049)",
			src, port)
	}
	return fmt.Errorf(
		"invalid NFS mount %q: custom port %q is not supported by static NFS gateways (Kubernetes spec.nfs defaults to port 2049). "+
			"Pre-provision a PV/PVC with mountOptions (e.g. port=20490) and mount it with --mount \"<pvc-name>;<dest>\"",
		src, port)
}

func splitNFSServerHostPort(src, rawServer string) (host string, bracketed bool, err error) {
	bracketed = strings.ContainsAny(rawServer, "[]")
	h, port, splitErr := net.SplitHostPort(rawServer)
	if splitErr == nil {
		if err := validateNFSPort(src, port); err != nil {
			return "", bracketed, err
		}
		return h, bracketed, nil
	}
	if bracketed {
		if !strings.HasPrefix(rawServer, "[") || !strings.HasSuffix(rawServer, "]") {
			return "", true, fmt.Errorf("invalid NFS mount %q: malformed bracketed IPv6 server address %q", src, rawServer)
		}
		return rawServer[1 : len(rawServer)-1], true, nil
	}
	if strings.Contains(rawServer, ":") {
		return "", false, fmt.Errorf("invalid NFS mount %q: unbracketed colon in server %q (wrap IPv6 addresses in brackets, e.g. nfs://[fd12::1]/export, and omit ports other than 2049)", src, rawServer)
	}
	return rawServer, false, nil
}

func parseNFSServerHost(src, rawServer string) (string, error) {
	host, bracketed, err := splitNFSServerHostPort(src, rawServer)
	if err != nil {
		return "", err
	}
	if host == "" {
		return "", fmt.Errorf("invalid NFS mount %q: server host is missing. Expected format: nfs://<server>/<export_path>;<dest>", src)
	}
	if strings.ContainsAny(host, " \t\r\n") || hasControlChar(host) {
		return "", fmt.Errorf("invalid NFS mount %q: server host %q must not contain whitespace or control characters", src, rawServer)
	}
	if bracketed {
		ip := net.ParseIP(host)
		if ip == nil || ip.To4() != nil {
			return "", fmt.Errorf("invalid NFS mount %q: invalid IPv6 server address %q", src, rawServer)
		}
		return ip.String(), nil
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.String(), nil
	}
	lowerHost := strings.ToLower(host)
	trimmedDot := strings.TrimSuffix(lowerHost, ".")
	if trimmedDot == "" || len(validation.IsDNS1123Subdomain(trimmedDot)) > 0 || isAllDigits(trimmedDot[strings.LastIndex(trimmedDot, ".")+1:]) {
		return "", fmt.Errorf("invalid NFS mount %q: invalid server host %q", src, rawServer)
	}
	return lowerHost, nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func extractHost(hostStr string) string {
	h, _, err := net.SplitHostPort(hostStr)
	if err == nil {
		return h
	}
	h = hostStr
	h = strings.TrimPrefix(h, "[")
	h = strings.TrimSuffix(h, "]")
	return h
}

func validateSrcScheme(src string, vStr string) error {
	first, _, _ := strings.Cut(src, "/")
	if !strings.Contains(first, ":") {
		return nil
	}
	if strings.HasPrefix(src, "nfs://") {
		return nil
	}
	if hasSupportedMountScheme(src) {
		_, remaining, _ := strings.Cut(src, "://")
		// If the source contains a colon after the scheme (e.g., in IPv6 addresses or port),
		// verify that the host part is a valid IP address if it is IPv6.
		if strings.Contains(remaining, ":") {
			host, _, _ := strings.Cut(remaining, "/")
			actualHost := extractHost(host)
			if strings.Contains(actualHost, ":") {
				if net.ParseIP(actualHost) == nil {
					return fmt.Errorf("invalid volume format: %s", vStr)
				}
			}
		}
		return nil
	}
	scheme, _, _ := strings.Cut(src, ":")
	return fmt.Errorf("invalid volume format: %s. unsupported scheme: %s. Only gs://, filestore://, and nfs:// schemes are supported. To mount an existing PVC (including for other storage types), specify the volume claim name directly without a URI scheme prefix (e.g. '<pvc-name>;<destination>')", vStr, scheme)
}

func (sm *StorageManager) resolveNamespace(job orchestrator.JobDefinition) (string, error) {
	if ns := strings.TrimSpace(job.GKENamespace); ns != "" {
		return ns, nil
	}
	// Test-only scaffolding: all production callers populate sm.orchestrator.
	if sm.orchestrator == nil {
		return "default", nil
	}
	ns, err := sm.orchestrator.getCurrentNamespace(job.ClusterName, job.ClusterLocation, job.ProjectID)
	if err != nil {
		return "", fmt.Errorf("failed to resolve namespace for storage gateway: %w", err)
	}
	if ns == "" {
		return "", fmt.Errorf("resolved an empty namespace for storage gateway. Specify one explicitly with --gke-namespace")
	}
	return ns, nil
}

func (sm *StorageManager) generateFilestoreResources(pm parsedMount, idx int, job orchestrator.JobDefinition, state *mountBuildState) (MountInfo, string, error) {
	src := pm.Src
	trimmed := strings.TrimPrefix(src, "filestore://")
	trimmed = strings.TrimRight(trimmed, "/")
	parts := strings.SplitN(trimmed, "/", 2)

	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return MountInfo{}, "", fmt.Errorf("invalid filestore mount %q. Expected format: filestore://<instance_or_ip>/<share_name>", src)
	}

	instanceOrIP := parts[0]
	share := strings.TrimLeft(parts[1], "/")

	if err := sm.checkNFSPVCreatePermission(pm.Src, job.DryRunManifest != ""); err != nil {
		return MountInfo{}, "", err
	}

	cleanHost := strings.TrimPrefix(strings.TrimRight(instanceOrIP, "]"), "[")
	isIP := net.ParseIP(cleanHost) != nil

	ip, resolvedName, capacityGb, err := sm.resolveFilestoreIP(sm.effectiveProjectID(job.ProjectID), job.ClusterLocation, cleanHost, isIP)
	if err != nil {
		return MountInfo{}, "", err
	}
	capacityStr := fmt.Sprintf("%dGi", capacityGb)

	pvcName := filestoreGatewayPVCName(resolvedName, share)

	params := filestoreTemplateParams{
		PVCName:               pvcName,
		IP:                    ip,
		Share:                 share,
		Capacity:              capacityStr,
		GatewayMetadataParams: sm.gatewayMetadata(storageTypeFilestore, job.WorkloadName),
	}
	info, pvYAML, pvName, ns, err := sm.renderFilestoreGateway(params, pm, idx, job, state)
	if err != nil || pvYAML == "" {
		return info, pvYAML, err
	}
	if err := sm.checkExistingGatewayPV(pvName, pvcName, ns, pvYAML, job.DryRunManifest != ""); err != nil {
		return MountInfo{}, "", err
	}
	return info, pvYAML, nil
}

// filestoreGatewayPVCName preserves legacy gcluster-filestore-<instance>-<share> names when within
// the DNS budget so existing bound gateways stay compatible, and falls back to shortenWithDigest on truncation.
func filestoreGatewayPVCName(resolvedName, share string) string {
	prefix := filestoreGatewayPrefix + "-"
	budget := maxGeneratedPVCNameLength - len(prefix)
	name := sanitizePVCName(resolvedName + "-" + share)
	if len(name) > budget {
		name = shortenWithDigest(name, resolvedName+"/"+share, budget)
	}
	return sanitizePVCName(prefix + name)
}

func (sm *StorageManager) generateNFSResources(pm parsedMount, idx int, job orchestrator.JobDefinition, state *mountBuildState) (MountInfo, string, error) {
	server, share, err := parseNFSSource(pm.Src)
	if err != nil {
		return MountInfo{}, "", err
	}

	if err := sm.checkNFSPVCreatePermission(pm.Src, job.DryRunManifest != ""); err != nil {
		return MountInfo{}, "", err
	}

	pvcName := nfsGatewayPVCName(server, share)
	params := filestoreTemplateParams{
		PVCName:               pvcName,
		IP:                    server,
		Share:                 share,
		Capacity:              nfsGatewayCapacity,
		GatewayMetadataParams: sm.gatewayMetadata(storageTypeNFS, job.WorkloadName),
	}
	info, pvYAML, pvName, ns, err := sm.renderFilestoreGateway(params, pm, idx, job, state)
	if err != nil || pvYAML == "" {
		return info, pvYAML, err
	}

	if err := sm.checkExistingGatewayPV(pvName, pvcName, ns, pvYAML, job.DryRunManifest != ""); err != nil {
		return MountInfo{}, "", err
	}

	return info, pvYAML, nil
}

func nfsGatewayPVCName(server, share string) string {
	prefix := nfsGatewayPrefix + "-"
	budget := maxGeneratedPVCNameLength - len(prefix)
	name := shortenWithDigest(sanitizePVCName(server+"-"+share), server+"/"+share, budget)
	return sanitizePVCName(prefix + name)
}

func (sm *StorageManager) renderFilestoreGateway(
	params filestoreTemplateParams, pm parsedMount, idx int,
	job orchestrator.JobDefinition, state *mountBuildState,
) (info MountInfo, pvYAML, pvName, ns string, err error) {
	ns, err = sm.resolveNamespace(job)
	if err != nil {
		return MountInfo{}, "", "", "", err
	}
	pvName = sanitizePVCName(params.PVCName + "-" + ns)

	info = MountInfo{
		Source:    params.PVCName,
		MountPath: pm.Dest,
		Type:      "pvc",
		ReadOnly:  pm.ReadOnly,
	}

	target := formatNFSExport(params.IP, "/"+strings.TrimLeft(params.Share, "/"))
	name, reused := state.volumeNameFor(pvName, idx)
	info.Name = name
	if err := state.recordGatewayTarget(pvName, target); err != nil {
		return MountInfo{}, "", "", "", err
	}
	if reused {
		return info, "", pvName, ns, nil
	}

	params.PVName = pvName
	params.Namespace = ns
	pvYAML, err = sm.renderFilestoreTemplate(params)
	if err != nil {
		return MountInfo{}, "", "", "", err
	}
	return info, pvYAML, pvName, ns, nil
}

func (sm *StorageManager) renderFilestoreTemplate(params filestoreTemplateParams) (string, error) {
	var customPath string
	if sm.orchestrator != nil {
		customPath = sm.orchestrator.gkeCustomTemplatesPath
	}
	filestoreTmpl, err := k8s.ParseTextTemplate(customPath, "filestore.tmpl")
	if err != nil {
		return "", fmt.Errorf("failed to parse filestore template: %w", err)
	}
	var buf bytes.Buffer
	if err := filestoreTmpl.Execute(&buf, params); err != nil {
		return "", fmt.Errorf("failed to execute filestore template: %w", err)
	}
	pvYAML := buf.String()
	warn, err := validateRenderedFilestoreGateway(params.PVName, params.Namespace, pvYAML)
	if err != nil {
		return "", err
	}
	if warn != "" {
		logging.Warn("%s", warn)
	}
	if msg := unmanagedGatewayWarning(params.PVName, pvYAML); msg != "" {
		logging.Warn("%s", msg)
	}
	return pvYAML, nil
}

func validateRenderedFilestoreGateway(pvName, expectedNS, manifest string) (string, error) {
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

func (sm *StorageManager) checkNFSPVCreatePermission(src string, dryRun bool) error {
	if src == "" || dryRun || sm.orchestrator == nil || sm.orchestrator.executor == nil || sm.orchestrator.nfsAuthChecked {
		return nil
	}
	res := sm.orchestrator.kubectl("auth", "can-i", "create", "persistentvolumes", "--all-namespaces", kubectlReadTimeout)
	stdout := strings.TrimSpace(res.Stdout)
	if res.ExitCode == 0 && strings.EqualFold(stdout, "yes") {
		sm.orchestrator.nfsAuthChecked = true
		return nil
	}
	return nfsPVPermissionError(sm.orchestrator.kubeContext, src, res)
}

func nfsPVPermissionError(kubeContext, src string, res shell.CommandResult) error {
	stdout, stderr := strings.TrimSpace(res.Stdout), strings.TrimSpace(res.Stderr)
	lowerOut := strings.ToLower(stdout)
	canICmd := kubectlCommandLine(kubeContext, "auth", "can-i", "create", "persistentvolumes", "--all-namespaces")
	isDenial := lowerOut == "no" || strings.HasPrefix(lowerOut, "no - ")
	if !isDenial {
		return fmt.Errorf("failed to verify cluster-scoped PersistentVolume create permission for mount %q (`%s`): %s",
			src, canICmd, kubectlFailureDetail(res))
	}
	var detail string
	if strings.HasPrefix(lowerOut, "no - ") {
		detail = strings.TrimSpace(stdout[len("no - "):])
	}
	if detail == "" {
		detail = stderr
	}
	if detail != "" {
		detail = fmt.Sprintf(" (%s)", detail)
	}
	return fmt.Errorf(
		"mount %q requires cluster-scoped permission to create PersistentVolumes (`%s` returned no%s). "+
			"gcluster does not fall back to inline PodSpec NFS volumes on restricted clusters. "+
			"Ask a cluster administrator to provision a PersistentVolumeClaim for this NFS export (or use an existing StorageClass) "+
			"and mount it with --mount \"<pvc-name>;<dest>\" (or --mount \"<pvc-name>/<sub-path>;<dest>\")",
		src, canICmd, detail)
}

var gcsBucketNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

func splitGCSSource(src string) (bucket string, subPath string, err error) {
	trimmed := strings.TrimPrefix(src, "gs://")
	trimmed = strings.Trim(trimmed, "/")
	if trimmed == "" {
		return "", "", fmt.Errorf("invalid GCS mount %q: bucket name is missing. Expected format: gs://<bucket>[/<path>]", src)
	}
	parts := strings.SplitN(trimmed, "/", 2)
	bucket = parts[0]
	if !gcsBucketNamePattern.MatchString(bucket) {
		return "", "", fmt.Errorf("invalid GCS bucket name %q in mount %q", bucket, src)
	}
	if len(parts) > 1 {
		subPath = strings.Trim(parts[1], "/")
	}
	return bucket, subPath, nil
}

// gatewaySpecHash digests the PV spec fields checkExistingGatewayPV compares. Naming gateways by it means any spec
// change (options, attributes, template, capacity, new defaults) yields a new gateway instead of clashing with the
// immutable spec of an existing one.
func gatewaySpecHash(renderedYAML string) (string, error) {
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

// gcsFuseGatewayPVCName builds the deterministic PVC name for a (bucket, profile, spec) gateway.
func gcsFuseGatewayPVCName(bucket, profileShortName, specHash string) string {
	suffix := sanitizePVCName(profileShortName) + "-" + specHash

	prefix := gcsFuseGatewayPrefix + "-"
	budget := maxGeneratedPVCNameLength - len(prefix) - len(suffix) - 1

	name := sanitizePVCName(bucket)
	// Append a digest if sanitization collapsed '.' or '_' so distinct buckets never collide.
	lossy := name != bucket
	if budget > 0 && (lossy || len(name) > budget) {
		name = shortenWithDigest(name, bucket, budget)
	}

	return sanitizePVCName(prefix + name + "-" + suffix)
}

func shortenWithDigest(name, identity string, maxLen int) string {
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

func splitMountOptions(options string) []string {
	var out []string
	for _, opt := range strings.Split(options, ",") {
		if opt = strings.TrimSpace(opt); opt != "" {
			out = append(out, opt)
		}
	}
	return out
}

// generateGCSFuseProfileResources renders the PV/PVC gateway backing a storage-profile mount.
func (sm *StorageManager) generateGCSFuseProfileResources(pm parsedMount, idx int, job orchestrator.JobDefinition, state *mountBuildState) (MountInfo, string, error) {
	bucket := strings.TrimPrefix(pm.Src, "gs://")

	profileShortName := strings.TrimPrefix(pm.Profile, "gcsfusecsi-")
	if pm.Profile == checkpointingProfileStorageClass && pm.ReadOnly {
		src := pm.Src
		if pm.SubPath != "" {
			src += "/" + pm.SubPath
		}
		logging.Warn("mount %q uses profile=checkpointing with read-only access (the default when mode is omitted); checkpoint writes to %q will fail. Set ';rw' (replacing ';ro' if present) in the --mount specification if the workload writes checkpoints.",
			src, pm.Dest)
	}
	ns, err := sm.resolveNamespace(job)
	if err != nil {
		return MountInfo{}, "", err
	}

	tmpl, err := k8s.ParseTextTemplate(sm.orchestrator.gkeCustomTemplatesPath, "gcs_fuse_pv_pvc.tmpl")
	if err != nil {
		return MountInfo{}, "", fmt.Errorf("failed to parse GCSFuse PV/PVC template: %w", err)
	}
	params := gcsFusePVPVCTemplateParams{
		Namespace:             ns,
		StorageClassName:      pm.Profile,
		Capacity:              gcsFuseGatewayCapacity,
		VolumeHandle:          bucket,
		MountOptions:          splitMountOptions(pm.Options),
		VolumeAttributes:      pm.Attributes,
		GatewayMetadataParams: sm.gatewayMetadata(storageTypeGCSFuse, job.WorkloadName),
	}

	// Render once without names to derive the spec hash the names are built from.
	var specBuf bytes.Buffer
	if err := tmpl.Execute(&specBuf, params); err != nil {
		return MountInfo{}, "", fmt.Errorf("failed to execute GCSFuse PV/PVC template: %w", err)
	}
	specHash, err := gatewaySpecHash(specBuf.String())
	if err != nil {
		return MountInfo{}, "", fmt.Errorf("failed to parse rendered GCSFuse PV: %w", err)
	}
	pvcName := gcsFuseGatewayPVCName(bucket, profileShortName, specHash)
	pvName := sanitizePVCName(pvcName + "-" + ns)

	info := MountInfo{
		Source:              pvcName,
		MountPath:           pm.Dest,
		Type:                "pvc",
		ReadOnly:            pm.ReadOnly,
		SubPath:             pm.SubPath,
		NeedsGCSFuseSidecar: true,
	}

	name, reused := state.volumeNameFor(pvName, idx)
	info.Name = name
	if reused {
		return info, "", nil
	}

	params.PVName, params.PVCName = pvName, pvcName
	params.VolumeHandle = bucket + ":" + pvName
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, params); err != nil {
		return MountInfo{}, "", fmt.Errorf("failed to execute GCSFuse PV/PVC template: %w", err)
	}
	if msg := unmanagedGatewayWarning(pvName, buf.String()); msg != "" {
		logging.Warn("%s", msg)
	}

	if err := sm.checkExistingGatewayPV(pvName, pvcName, ns, buf.String(), job.DryRunManifest != ""); err != nil {
		return MountInfo{}, "", err
	}

	return info, buf.String(), nil
}

// optionalFailClosedKubeClient returns the Kubernetes API client for fail-closed
// preflights that skip silently only when no orchestrator or kubeconfig context is
// wired (e.g. isolated unit tests), while propagating real client-init failures.
func (sm *StorageManager) optionalFailClosedKubeClient() (KubeClient, error) {
	if sm.orchestrator == nil {
		return nil, nil
	}
	kc, err := sm.orchestrator.requireKubeClient()
	if errors.Is(err, errKubeClientUninitialized) {
		return nil, nil
	}
	return kc, err
}

func (sm *StorageManager) checkExistingGatewayPV(pvName, pvcName, ns, renderedYAML string, dryRun bool) error {
	if dryRun {
		return nil
	}
	kc, err := sm.optionalFailClosedKubeClient()
	if err != nil {
		return fmt.Errorf("failed to initialize Kubernetes client to inspect existing gateway PV %q: %w", pvName, err)
	}
	if kc == nil {
		return nil
	}

	obj, err := kc.GetResource(pvGVR, "", pvName)
	if err != nil {
		if k8s.IsNotFoundOrNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("failed to inspect existing gateway PV %q (needs cluster-scoped `get pv`): %w", pvName, err)
	}
	existing, rendered, err := parseExistingAndRenderedGatewayPV(obj, pvName, renderedYAML)
	if err != nil {
		return err
	}
	if existing.Metadata.DeletionTimestamp != "" {
		return sm.waitForGatewayRelease(pvName, pvcName, ns)
	}
	if existing.Status.Phase == "Released" || existing.Status.Phase == "Failed" {
		return sm.recreateStaleGatewayPV(pvName, existing)
	}
	if err := checkGatewayPVClaimRef(pvName, pvcName, ns, obj, sm.orchestrator.kubeContext); err != nil {
		return err
	}
	if !gatewayPVSpecsEqual(existing, rendered) {
		return gatewayPVSpecMismatchError(sm.orchestrator.kubeContext, pvName, pvcName, ns, existing, rendered)
	}
	return nil
}

// checkGatewayPVClaimRef verifies an active gateway PV is not bound to or reserved for a different PVC.
// It runs after DeletionTimestamp and Released/Failed checks because terminating and Released PVs retain
// stale claimRefs that must not block wait or recreation, and reads spec.claimRef via unstructured.NestedString
// rather than adding ClaimRef to existingGatewayPV.Spec so gatewaySpecHash stays invariant.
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
	deletePV := kubectlCommandLine(kubeContext, "delete", "pv", pvName)
	if claimName != "" && claimNamespace != "" {
		boundClaim := claimNamespace + "/" + claimName
		deletePVC := kubectlCommandLine(kubeContext, "delete", "pvc", claimName, "-n", claimNamespace)
		return fmt.Errorf(
			"gateway PV %q already exists and is bound to or reserved for PersistentVolumeClaim %q, so it cannot be claimed by %s/%s. "+
				"Once %q no longer needs it, delete the conflicting PVC first (`%s`) and then delete the PV (`%s`), "+
				"or pre-provision a PersistentVolumeClaim and mount it with --mount \"<pvc-name>;<dest>\"",
			pvName, boundClaim, ns, pvcName, boundClaim, deletePVC, deletePV)
	}
	refDesc := fmt.Sprintf("namespace %q (empty claimRef.name)", claimNamespace)
	if claimName != "" {
		refDesc = fmt.Sprintf("PersistentVolumeClaim %q (missing claimRef.namespace)", claimName)
	}
	return fmt.Errorf(
		"gateway PV %q already exists with a partial spec.claimRef for %s, so it cannot be claimed by %s/%s. "+
			"Once it is no longer needed, delete the PV (`%s`), "+
			"or pre-provision a PersistentVolumeClaim and mount it with --mount \"<pvc-name>;<dest>\"",
		pvName, refDesc, ns, pvcName, deletePV)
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
		kubectlCommandLine(kubeCtx, "describe", "pvc", pvcName, "-n", ns),
		kubectlCommandLine(kubeCtx, "delete", "pvc", pvcName, "-n", ns),
		kubectlCommandLine(kubeCtx, "delete", "pv", pvName),
		dataDesc)
	if existing.Spec.NFS != nil && rendered.Spec.NFS != nil {
		if existing.Spec.NFS.Server != rendered.Spec.NFS.Server || existing.Spec.NFS.Path != rendered.Spec.NFS.Path {
			existingExport := formatNFSExport(existing.Spec.NFS.Server, existing.Spec.NFS.Path)
			renderedExport := formatNFSExport(rendered.Spec.NFS.Server, rendered.Spec.NFS.Path)
			return fmt.Errorf(
				"gateway PV %q (for namespace %q) already serves a different NFS export %q (requested %q). "+
					"If both exports are needed concurrently (for example when Filestore share names collide after PVC sanitization), "+
					"pre-provision a distinct PersistentVolumeClaim and mount it with --mount \"<pvc-name>;<dest>\". %s",
				pvName, ns, existingExport, renderedExport, replaceSuffix)
		}
		if !storageQuantitiesEqual(existing.Spec.Capacity.Storage, rendered.Spec.Capacity.Storage) {
			return fmt.Errorf(
				"gateway PV %q (for namespace %q) has capacity %q, while %s now requests %q (for example after resizing a Filestore share). %s",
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

func (sm *StorageManager) recreateStaleGatewayPV(pvName string, existing existingGatewayPV) error {
	phase := existing.Status.Phase
	if existing.Metadata.Labels[managedByLabel] != managedByValue {
		return fmt.Errorf(
			"gateway PV %q already exists in %s state (left behind after its PVC was deleted) and cannot rebind. "+
				"It is not labelled %s=%s, so gcluster will not delete it. Delete it with `%s` and resubmit",
			pvName, phase, managedByLabel, managedByValue,
			kubectlCommandLine(sm.orchestrator.kubeContext, "delete", "pv", pvName))
	}

	logging.Info("Recreating stale gateway PV %q (%s)", pvName, phase)
	res := sm.orchestrator.kubectl("delete", "pv", pvName,
		"--ignore-not-found", "--wait=true", "--timeout=60s")
	if res.ExitCode != 0 {
		return fmt.Errorf("failed to delete stale gateway PV %q: %s", pvName, kubectlFailureDetail(res))
	}
	return nil
}

func (sm *StorageManager) claimedAt() string {
	now := time.Now
	if sm.now != nil {
		now = sm.now
	}
	return now().UTC().Format(time.RFC3339Nano)
}

// waitForGatewayRelease waits out a gateway deleted by a recent cleanup, so an immediate resubmit recreates it.
func (sm *StorageManager) waitForGatewayRelease(pvName, pvcName, ns string) error {
	logging.Info("Waiting up to %s for storage gateway PV %q from a previous job to finish deleting...", gatewayReleaseTimeout, pvName)
	res := sm.orchestrator.kubectl("wait", "--for=delete", "pv/"+pvName,
		"--timeout="+gatewayReleaseTimeout.String())
	if res.ExitCode == 0 {
		return nil
	}
	gone := sm.orchestrator.kubectl("get", "pv", pvName, "--ignore-not-found", kubectlReadTimeout, "-o", "name")
	if gone.ExitCode != 0 {
		return fmt.Errorf("failed to verify deletion of gateway PV %q after wait failed (%s): %s",
			pvName, kubectlFailureDetail(res), kubectlFailureDetail(gone))
	}
	if strings.TrimSpace(gone.Stdout) == "" {
		return nil
	}
	waitDetail := kubectlFailureDetail(res)
	lowerWait := strings.ToLower(waitDetail)
	isTimeout := strings.Contains(lowerWait, "timed out") || strings.Contains(lowerWait, "deadline exceeded")
	if !isTimeout || k8s.IsForbiddenError(errors.New(waitDetail)) || strings.Contains(lowerWait, "an error occurred while waiting") {
		return fmt.Errorf("failed to wait for gateway PV %q to finish deleting: %s", pvName, waitDetail)
	}
	kubeCtx := sm.orchestrator.kubeContext
	return fmt.Errorf(
		"gateway PV %q is being deleted and is waiting for PVC %s/%s to be released. "+
			"Cancel the jobs that mount it (`%s` lists them under Used By), "+
			"then run `%s` and resubmit",
		pvName, ns, pvcName,
		kubectlCommandLine(kubeCtx, "describe", "pvc", pvcName, "-n", ns),
		kubectlCommandLine(kubeCtx, "delete", "pvc", pvcName, "-n", ns, "--ignore-not-found"))
}

func unmanagedGatewayWarning(pvName, manifest string) string {
	var pv existingGatewayPV
	if yaml.Unmarshal([]byte(manifest), &pv) != nil || pv.Metadata.Labels[managedByLabel] == managedByValue {
		return ""
	}
	return fmt.Sprintf(
		"gateway PV %q is missing label %s=%s, so gcluster cannot identify it for storage cleanup. "+
			"If you override gateway templates with --gke-custom-templates-path, add the labels to the PV and PVC via "+
			"{{ .ManagedByLabel }}: {{ .ManagedByValue }}",
		pvName, managedByLabel, managedByValue)
}

func sanitizePVCName(name string) string {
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

// AddVolumeOptions marshals and indents the volume and volume mount specifications into the manifest options.
func (sm *StorageManager) AddVolumeOptions(opts *ManifestOptions, vols []MountInfo) {
	var volSpecs []map[string]interface{}
	var mountSpecs []map[string]interface{}
	gcsFuseEnabled := false
	seenVolumes := make(map[string]bool)
	volWritable := make(map[string]bool)
	for _, v := range vols {
		if !v.ReadOnly {
			volWritable[v.Name] = true
		}
	}

	for _, v := range vols {
		mountSpecs = append(mountSpecs, buildVolumeMountSpec(v))
		if !seenVolumes[v.Name] {
			seenVolumes[v.Name] = true
			volInfo := v
			if volWritable[v.Name] {
				volInfo.ReadOnly = false
			}
			volSpecs = append(volSpecs, buildVolumeSpec(volInfo))
		}
		if v.Type == "gcsfuse" || v.NeedsGCSFuseSidecar {
			gcsFuseEnabled = true
		}
	}

	// Pathways jobs get the MTC volume from pathways_jobset.tmpl, on worker pods only.
	if opts.GKEMTCEnabled && !opts.IsPathwaysJob {
		ramdiskDir := opts.GKEMTCRamdiskDirectory
		mountSpecs = append(mountSpecs,
			map[string]interface{}{"name": "cache", "mountPath": ramdiskDir},
		)
		volSpecs = append(volSpecs,
			map[string]interface{}{"name": "cache", "csi": map[string]interface{}{"driver": multitierCheckpointCSIDriver}},
		)
	}

	if len(volSpecs) == 0 {
		return
	}

	opts.GCSFuseEnabled = gcsFuseEnabled

	if b, err := yaml.Marshal(mountSpecs); err == nil {
		opts.VolumeMountsYAML = indentYaml(string(b), 16)
	}
	if b, err := yaml.Marshal(volSpecs); err == nil {
		opts.VolumesYAML = indentYaml(string(b), 14)
	}
}

func buildVolumeMountSpec(v MountInfo) map[string]interface{} {
	mountSpec := map[string]interface{}{
		"name":      v.Name,
		"mountPath": v.MountPath,
	}
	if v.SubPath != "" {
		mountSpec["subPath"] = v.SubPath
	}
	if v.ReadOnly {
		mountSpec["readOnly"] = true
	}
	return mountSpec
}

func buildVolumeSpec(v MountInfo) map[string]interface{} {
	spec := map[string]interface{}{
		"name": v.Name,
	}
	switch v.Type {
	case "gcsfuse":
		// Keys derived here are rejected from attributes= by reservedVolumeAttributes;
		// add any new derived key there too.
		volumeAttributes := map[string]interface{}{
			"bucketName": strings.TrimPrefix(v.Source, "gs://"),
		}
		if v.Options != "" {
			volumeAttributes["mountOptions"] = v.Options
		}
		for key, value := range v.Attributes {
			volumeAttributes[key] = value
		}
		spec["csi"] = map[string]interface{}{
			"driver":           gcsFuseCSIDriver,
			"readOnly":         v.ReadOnly,
			"volumeAttributes": volumeAttributes,
		}
	case "hostPath":
		spec["hostPath"] = map[string]interface{}{
			"path": v.Source,
		}
	case "pvc":
		spec["persistentVolumeClaim"] = map[string]interface{}{
			"claimName": v.Source,
		}
	}
	return spec
}

func (sm *StorageManager) resolveFilestoreIP(projectID, location, nameOrIP string, isIP bool) (string, string, int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), storageAPITimeout)
	defer cancel()

	if sm.getFilestoreIP != nil {
		return sm.getFilestoreIP(ctx, projectID, location, nameOrIP, isIP)
	}

	projectID = sm.effectiveProjectID(projectID)
	if sm.instancesCache == nil && sm.filestoreClient == nil && projectID == "" {
		if isIP {
			logging.Warn("No GCP project configured for Filestore IP %s; skipping Filestore API lookup and falling back to a default capacity of 1Ti (1024 GiB) for PV creation.", nameOrIP)
			return nameOrIP, strings.ReplaceAll(nameOrIP, ".", "-"), 1024, nil
		}
		return "", "", 0, fmt.Errorf(
			"filestore://%s requires a GCP project (--project) to resolve the Filestore instance IP. "+
				"On generic Kubernetes or off-cloud clusters, mount the NFS export directly with --mount \"nfs://<server>/<export>;<dest>\" "+
				"or mount an existing PVC with --mount \"<pvc-name>;<dest>\"",
			nameOrIP)
	}

	var instances []*filestorepb.Instance
	if sm.instancesCache != nil {
		instances = sm.instancesCache
	} else {
		var err error
		instances, err = sm.getFilestoreClient().listInstances(ctx, projectID)
		if err != nil {
			if isIP {
				logging.Warn("Filestore API lookup failed for %s: %v. Falling back to a default capacity of 1Ti (1024 GiB) for PV creation.", nameOrIP, err)
				return nameOrIP, strings.ReplaceAll(nameOrIP, ".", "-"), 1024, nil
			}
			return "", "", 0, fmt.Errorf("failed to list Filestore instances: %w", err)
		}
		sm.instancesCache = instances
	}

	isMatch := func(inst *filestorepb.Instance) bool {
		if isIP {
			return hasIPAddress(inst, nameOrIP)
		}
		name, _ := extractInstanceMetadata(inst.GetName())
		return name == nameOrIP
	}

	matches := filterMatchingInstances(instances, isMatch)
	matches = filterInstancesByLocation(matches, location)

	ip, resolvedName, capacity, err := extractInstanceInfo(matches, nameOrIP, isIP, projectID)
	if err != nil && isIP {
		logging.Warn("Filestore API resolution failed for %s: %v. Falling back to a default capacity of 1Ti (1024 GiB) for PV creation.", nameOrIP, err)
		return nameOrIP, strings.ReplaceAll(nameOrIP, ".", "-"), 1024, nil
	}
	return ip, resolvedName, capacity, err
}

func filterMatchingInstances(instances []*filestorepb.Instance, isMatch func(*filestorepb.Instance) bool) []*filestorepb.Instance {
	var matches []*filestorepb.Instance
	for _, inst := range instances {
		if isMatch(inst) {
			matches = append(matches, inst)
		}
	}
	return matches
}

func filterInstancesByLocation(matches []*filestorepb.Instance, location string) []*filestorepb.Instance {
	if len(matches) <= 1 || location == "" {
		return matches
	}
	var filtered []*filestorepb.Instance
	for _, inst := range matches {
		_, loc := extractInstanceMetadata(inst.GetName())
		if loc != "" && (loc == location || strings.HasPrefix(location, loc+"-") || strings.HasPrefix(loc, location+"-")) {
			filtered = append(filtered, inst)
		}
	}
	if len(filtered) > 0 {
		return filtered
	}
	return matches
}

type filestoreClient interface {
	listInstances(ctx context.Context, projectID string) ([]*filestorepb.Instance, error)
}

type gcpFilestoreClient struct{}

func (g *gcpFilestoreClient) listInstances(ctx context.Context, projectID string) ([]*filestorepb.Instance, error) {
	client, err := filestore.NewCloudFilestoreManagerClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create filestore client: %w", err)
	}
	defer client.Close()

	parent := fmt.Sprintf("projects/%s/locations/-", projectID)
	req := &filestorepb.ListInstancesRequest{
		Parent: parent,
	}

	var instances []*filestorepb.Instance
	it := client.ListInstances(ctx, req)
	for {
		resp, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, err
		}
		instances = append(instances, resp)
	}
	return instances, nil
}

func (sm *StorageManager) getFilestoreClient() filestoreClient {
	if sm.filestoreClient != nil {
		return sm.filestoreClient
	}
	return &gcpFilestoreClient{}
}

func hasIPAddress(inst *filestorepb.Instance, ip string) bool {
	parsedIP := net.ParseIP(ip)
	if parsedIP == nil {
		return false
	}
	for _, netConfig := range inst.GetNetworks() {
		for _, ipAddr := range netConfig.GetIpAddresses() {
			parsedAddr := net.ParseIP(ipAddr)
			if parsedAddr != nil && parsedAddr.Equal(parsedIP) {
				return true
			}
		}
	}
	return false
}

func extractInstanceMetadata(fullName string) (string, string) {
	parts := strings.Split(fullName, "/")
	if len(parts) == 6 {
		return parts[5], parts[3]
	}
	return "", ""
}

func collectLocations(instances []*filestorepb.Instance) []string {
	var locations []string
	for _, inst := range instances {
		if _, loc := extractInstanceMetadata(inst.GetName()); loc != "" {
			locations = append(locations, loc)
		}
	}
	return locations
}

func extractIPAndCapacity(inst *filestorepb.Instance, name string) (string, int64, error) {
	if len(inst.GetNetworks()) == 0 || len(inst.GetNetworks()[0].GetIpAddresses()) == 0 {
		return "", 0, fmt.Errorf("could not find IP address for Filestore instance %s", name)
	}
	if len(inst.GetFileShares()) == 0 {
		return "", 0, fmt.Errorf("Filestore instance %s has no file shares defined", name)
	}
	return inst.GetNetworks()[0].GetIpAddresses()[0], inst.GetFileShares()[0].GetCapacityGb(), nil
}

func extractInstanceInfo(matches []*filestorepb.Instance, nameOrIP string, isIP bool, projectID string) (string, string, int64, error) {
	if len(matches) == 0 {
		if isIP {
			return "", "", 0, fmt.Errorf("Filestore instance with IP %q not found in project %s", nameOrIP, projectID)
		}
		return "", "", 0, fmt.Errorf("Filestore instance %q not found in project %s", nameOrIP, projectID)
	}

	if len(matches) > 1 {
		locations := collectLocations(matches)
		if isIP {
			return "", "", 0, fmt.Errorf("multiple Filestore instances found with IP %q in locations: %v", nameOrIP, locations)
		}
		return "", "", 0, fmt.Errorf("multiple Filestore instances named %q found in locations: %v. Please resolve the ambiguity by specifying the Filestore IP address directly", nameOrIP, locations)
	}

	inst := matches[0]
	resolvedName, _ := extractInstanceMetadata(inst.GetName())
	if inst.GetState() != filestorepb.Instance_READY {
		return "", "", 0, fmt.Errorf("Filestore instance %s not in READY state (current state: %s)", resolvedName, inst.GetState())
	}

	ip, capacity, err := extractIPAndCapacity(inst, resolvedName)
	if err != nil {
		return "", "", 0, err
	}
	return ip, resolvedName, capacity, nil
}

var gcsFuseProfileBasePermissions = []string{
	"storage.buckets.get",
	"storage.objects.list",
}

var gcsFuseAnywhereCachePermissions = []string{
	"storage.anywhereCaches.create",
	"storage.anywhereCaches.get",
	"storage.anywhereCaches.list",
	"storage.anywhereCaches.update",
}

var gcsFuseProfileAllPermissions = append(append([]string{}, gcsFuseProfileBasePermissions...), gcsFuseAnywhereCachePermissions...)

var gcsFuseProfileKnownRoles = map[string][]string{
	"roles/storage.admin":              gcsFuseProfileAllPermissions,
	"roles/storage.legacyBucketReader": gcsFuseProfileBasePermissions,
}

var multiRegionRegionPrefixes = map[string][]string{
	"US":   {"us-"},
	"EU":   {"europe-"},
	"ASIA": {"asia-"},
}

var (
	gcpZonePattern   = regexp.MustCompile(`^[a-z]+-[a-z]+[0-9]+-[a-z]$`)
	gcpRegionPattern = regexp.MustCompile(`^[a-z]+-[a-z]+[0-9]+$`)
)

// ValidateClusterMounts runs pre-submit cluster checks for --mount entries (cloud URI/CSI guards, NFS/Filestore PV RBAC, PVC existence and access modes).
func (sm *StorageManager) ValidateClusterMounts(job orchestrator.JobDefinition) error {
	if sm.orchestrator != nil {
		sm.orchestrator.resetStorageCaches()
	}
	if len(job.RawMounts) == 0 || job.DryRunManifest != "" {
		return nil
	}

	pvcReqs, firstGCSMount, firstFilestoreMount, firstNFSMount, err := sm.collectClusterMountTargets(job.RawMounts)
	if err != nil {
		return err
	}

	if err := sm.validateCloudMountSchemes(job.ProjectID, firstGCSMount, firstFilestoreMount); err != nil {
		return err
	}

	if err := sm.checkNFSPVCreatePermission(cmp.Or(firstNFSMount, firstFilestoreMount), false); err != nil {
		return err
	}

	if len(pvcReqs) == 0 {
		return nil
	}
	kc, err := sm.optionalFailClosedKubeClient()
	if err != nil {
		return fmt.Errorf("failed to initialize Kubernetes client for PVC mount validation: %w", err)
	}
	if kc == nil {
		return nil
	}

	ns, err := sm.resolveNamespace(job)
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

func (sm *StorageManager) collectClusterMountTargets(rawMounts []string) (pvcReqs []userPVCRequest, firstGCS, firstFilestore, firstNFS string, err error) {
	idxByClaim := make(map[string]int)
	for _, raw := range rawMounts {
		pm, parseErr := sm.parseSingleVolume(raw)
		if parseErr != nil {
			return nil, "", "", "", parseErr
		}
		switch {
		case strings.HasPrefix(pm.Src, "gs://") && firstGCS == "":
			firstGCS = pm.Src
		case strings.HasPrefix(pm.Src, "filestore://") && firstFilestore == "":
			firstFilestore = pm.Src
		case strings.HasPrefix(pm.Src, "nfs://") && firstNFS == "":
			firstNFS = pm.Src
		case isPVCMountSource(pm.Src):
			recordUserPVCRequest(&pvcReqs, idxByClaim, pm)
		}
	}
	return pvcReqs, firstGCS, firstFilestore, firstNFS, nil
}

func recordUserPVCRequest(pvcReqs *[]userPVCRequest, idxByClaim map[string]int, pm parsedMount) {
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

func (sm *StorageManager) validateCloudMountSchemes(projectID, firstGCSMount, firstFilestoreMount string) error {
	isGKE := sm.effectiveProjectID(projectID) != ""
	if sm.orchestrator != nil {
		isGKE = sm.orchestrator.isGKE(projectID)
	}
	if (firstGCSMount != "" || firstFilestoreMount != "") && !isGKE {
		cloudMount := cmp.Or(firstGCSMount, firstFilestoreMount)
		reason := "requires a GCP project (--project)"
		if sm.orchestrator != nil && sm.orchestrator.mode == orchestrator.TypeK8s {
			reason = "is only supported on GKE clusters"
		}
		return fmt.Errorf(
			"mount %q uses a Cloud URI (filestore:// or gs://), which %s. "+
				"On generic Kubernetes or off-cloud clusters, mount an NFS export directly with --mount \"nfs://<server>/<export>;<dest>\", "+
				"mount an existing PVC with --mount \"<pvc-name>;<dest>\", or use --mount \"/host/path;<dest>\"",
			cloudMount, reason,
		)
	}
	if firstGCSMount != "" {
		return sm.validateGCSFuseCSIDriverInstalled(firstGCSMount)
	}
	return nil
}

func (sm *StorageManager) validateGCSFuseCSIDriverInstalled(mountSrc string) error {
	kc, err := sm.optionalFailClosedKubeClient()
	if err != nil {
		return fmt.Errorf("failed to initialize Kubernetes client for CSI driver %q check: %w", gcsFuseCSIDriver, err)
	}
	if kc == nil {
		return nil
	}
	_, err = kc.GetResource(csiDriverGVR, "", gcsFuseCSIDriver)
	if err == nil {
		return nil
	}
	if k8s.IsNotFoundOrNoMatchError(err) {
		return fmt.Errorf(
			"mount %q requires CSI driver %q, which is not installed on this cluster. "+
				"On GKE, enable the Cloud Storage FUSE CSI driver addon (--addons=GcsFuseCsiDriver). "+
				"On clusters without Cloud Storage FUSE, mount storage using --mount \"<pvc-name>;<dest>\", "+
				"--mount \"nfs://<server>/<export>;<dest>\", or --mount \"/host/path;<dest>\"",
			mountSrc, gcsFuseCSIDriver)
	}
	if k8s.IsForbiddenError(err) {
		logging.Warn("Could not verify CSI driver %q for mount %q (%v); proceeding with job submission.",
			gcsFuseCSIDriver, mountSrc, err)
		return nil
	}
	return fmt.Errorf("failed to verify CSI driver %q for mount %q: %w", gcsFuseCSIDriver, mountSrc, err)
}

func (sm *StorageManager) validateSingleUserPVC(kc KubeClient, req userPVCRequest, ns string, totalNodes int, breakdown string) error {
	obj, err := kc.GetResource(pvcGVR, ns, req.claim)
	if err != nil {
		if k8s.IsNotFoundOrNoMatchError(err) {
			return fmt.Errorf(
				"PersistentVolumeClaim %q (mounted at %q) was not found in namespace %q. "+
					"Verify the claim name with '%s' or specify the target namespace with --gke-namespace",
				req.claim, req.firstDest, ns, kubectlCommandLine(sm.orchestrator.kubeContext, "get", "pvc", "-n", ns))
		}
		if k8s.IsForbiddenError(err) {
			logging.Warn("Permission denied inspecting PersistentVolumeClaim %q in namespace %q (%v); skipping pre-submit PVC existence and accessMode check.",
				req.claim, ns, err)
			return nil
		}
		return fmt.Errorf("failed to inspect PersistentVolumeClaim %q in namespace %q: %w", req.claim, ns, err)
	}

	pvcObj, err := decodeUnstructured[corev1.PersistentVolumeClaim](obj)
	if err != nil {
		return fmt.Errorf("failed to parse PersistentVolumeClaim %q in namespace %q: %w", req.claim, ns, err)
	}
	if err := validatePVCState(req, pvcObj, ns); err != nil {
		return err
	}

	sm.setInspectedPVC(ns, req.claim, extractPVCInspectResult(pvcObj))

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

// RunStorageProfilePreflight checks that profile= mounts can be satisfied by the cluster and bucket,
// and warns when inline gs:// mounts target flat-namespace buckets without implicit-dirs.
func (sm *StorageManager) RunStorageProfilePreflight(rawMounts []string, projectID, clusterLocation string, dryRun bool) error {
	profileMounts, inlineBuckets, err := sm.collectPreflightMounts(rawMounts)
	if err != nil || (len(profileMounts) == 0 && len(inlineBuckets) == 0) {
		return err
	}

	if len(profileMounts) > 0 {
		allFound, err := sm.validateStorageClassesExist(profileMounts, dryRun)
		if err != nil {
			return err
		}
		if !allFound {
			profileMounts = nil
		}
	}
	projectID = sm.effectiveProjectID(projectID)
	if projectID == "" || (len(profileMounts) == 0 && len(inlineBuckets) == 0) {
		return nil
	}

	return sm.runCloudStoragePreflight(projectID, clusterLocation, profileMounts, inlineBuckets, dryRun)
}

func (sm *StorageManager) collectPreflightMounts(rawMounts []string) ([]profileMount, []string, error) {
	var profiles []profileMount
	var inlineBuckets []string
	seenProfile := map[string]bool{}
	seenInline := map[string]bool{}

	for _, vStr := range rawMounts {
		pm, err := sm.parseSingleVolume(vStr)
		if err != nil {
			return nil, nil, err
		}
		if !strings.HasPrefix(pm.Src, "gs://") {
			continue
		}
		bucket := strings.TrimPrefix(pm.Src, "gs://")
		if pm.Profile == "" {
			if !hasImplicitDirsOption(pm.Options) && !seenInline[bucket] {
				seenInline[bucket] = true
				inlineBuckets = append(inlineBuckets, bucket)
			}
			continue
		}

		zones := splitAnywhereCacheZones(pm.Attributes[anywhereCacheZonesAttribute])
		cached := usesAnywhereCache(pm)
		key := fmt.Sprintf("%s|%s|%s|%t", bucket, pm.Profile, strings.Join(zones, ","), cached)
		if seenProfile[key] {
			continue
		}
		seenProfile[key] = true

		profiles = append(profiles, profileMount{
			Bucket:             bucket,
			Profile:            pm.Profile,
			AnywhereCacheZones: zones,
			UsesAnywhereCache:  cached,
		})
	}
	return profiles, inlineBuckets, nil
}

func usesAnywhereCache(pm parsedMount) bool {
	if strings.EqualFold(strings.TrimSpace(pm.Attributes[anywhereCacheZonesAttribute]), anywhereCacheOffValue) {
		return false
	}
	if pm.Profile == servingProfileStorageClass {
		return true
	}
	for key := range pm.Attributes {
		if strings.HasPrefix(key, anywhereCacheAttributePrefix) {
			return true
		}
	}
	return false
}

func splitAnywhereCacheZones(raw string) []string {
	var zones []string
	for _, z := range strings.Split(raw, ",") {
		z = strings.ToLower(strings.TrimSpace(z))
		if z == "" || z == anywhereCacheAllZonesValue || z == anywhereCacheOffValue {
			continue
		}
		zones = append(zones, z)
	}
	return zones
}

func (sm *StorageManager) validateStorageClassesExist(mounts []profileMount, dryRun bool) (bool, error) {
	kc, err := sm.optionalFailClosedKubeClient()
	if err != nil {
		if dryRun {
			logging.Warn("Could not initialize Kubernetes client for StorageClass preflight (%v); skipping StorageClass check because this is a dry run.", err)
			return true, nil
		}
		return false, fmt.Errorf("failed to initialize Kubernetes client for StorageClass preflight: %w", err)
	}
	if kc == nil {
		return true, nil
	}

	allFound := true
	checked := map[string]bool{}
	for _, m := range mounts {
		if checked[m.Profile] {
			continue
		}
		checked[m.Profile] = true
		found, err := sm.validateStorageClassExistsWithClient(kc, m.Profile, dryRun)
		if err != nil {
			return false, err
		}
		if !found {
			allFound = false
		}
	}
	return allFound, nil
}

func (sm *StorageManager) validateStorageClassExistsWithClient(kc KubeClient, storageClass string, dryRun bool) (bool, error) {
	_, err := kc.GetResource(storageClassGVR, "", storageClass)
	if err == nil {
		return true, nil
	}
	if !k8s.IsNotFoundOrNoMatchError(err) {
		if k8s.IsForbiddenError(err) || dryRun {
			action := "Proceeding with job submission."
			if dryRun {
				action = "Writing the manifest anyway because this is a dry run."
			}
			logging.Warn("Could not verify that StorageClass %q exists on the cluster: %v. %s",
				storageClass, err, action)
			return true, nil
		}
		return false, fmt.Errorf("failed to inspect StorageClass %q: %w", storageClass, err)
	}

	notFoundErr := fmt.Errorf("StorageClass %q was not found on cluster, so the generated PersistentVolumeClaim would stay Pending forever. "+
		"GCSFuse storage profiles require a GKE cluster running %s or later with the Cloud Storage FUSE CSI driver enabled. "+
		"Run '%s' to list the profiles available on this cluster, drop profile= to use an inline GCSFuse mount, "+
		"or on non-GKE Kubernetes clusters use --mount \"<pvc-name>;<dest>\", --mount \"nfs://<server>/<export>;<dest>\", or --mount \"/host/path;<dest>\". See %s",
		storageClass, minGCSFuseProfileGKEVersion, kubectlCommandLine(sm.orchestrator.kubeContext, "get", "storageclass", "-l", gcsFuseProfileSelector), gcsFuseProfileDocsURL)
	if dryRun {
		logging.Warn("%v. Writing the manifest anyway because this is a dry run.", notFoundErr)
		return false, nil
	}
	return false, notFoundErr
}

func (sm *StorageManager) runCloudStoragePreflight(projectID, clusterLocation string, profileMounts []profileMount, inlineBuckets []string, dryRun bool) error {
	var getenv func(string) string
	if sm.orchestrator != nil {
		getenv = sm.orchestrator.getenv()
	}
	if shell.IsAirGappedEnv(getenv) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), storageAPITimeout)
	defer cancel()

	client, err := sm.getPreflightClient(ctx)
	if err != nil {
		if len(profileMounts) > 0 {
			logging.Warn("Skipping Cloud Storage pre-flight checks for storage profile mounts: %v. Proceeding with job submission.", err)
		}
		return nil
	}

	fetchBucket := newBucketMetaFetcher(ctx, client)
	if len(profileMounts) > 0 {
		if agent, err := gkeServiceAgentEmail(ctx, client, projectID); err != nil {
			logging.Warn("Skipping the GKE Service Agent IAM pre-flight check: could not resolve the project number for %q: %v. "+
				"Verify manually that the GKE Service Agent holds the required permissions on the target bucket(s). See %s",
				projectID, err, gcsFuseProfileIAMURL)
		} else {
			warnOnMissingIAM(ctx, client, projectID, agent, profileMounts)
		}
		if err := checkBucketLocations(fetchBucket, clusterLocation, profileMounts, dryRun); err != nil {
			return err
		}
	}

	warnFlatBucketsMissingImplicitDirs(fetchBucket, inlineBuckets)
	return nil
}

func newBucketMetaFetcher(ctx context.Context, client storagePreflightClient) func(string) (bucketLocation, error) {
	type cachedBucketMeta struct {
		loc bucketLocation
		err error
	}
	cache := map[string]cachedBucketMeta{}
	return func(bucket string) (bucketLocation, error) {
		if entry, ok := cache[bucket]; ok {
			return entry.loc, entry.err
		}
		loc, err := client.bucketLocation(ctx, bucket)
		cache[bucket] = cachedBucketMeta{loc: loc, err: err}
		return loc, err
	}
}

func warnFlatBucketsMissingImplicitDirs(fetchBucket func(string) (bucketLocation, error), buckets []string) {
	for _, bucket := range buckets {
		meta, err := fetchBucket(bucket)
		if err != nil || meta.HierarchicalNamespace {
			continue
		}
		logging.Warn("Bucket gs://%s uses a flat namespace (Hierarchical Namespace is disabled) and is mounted without 'implicit-dirs'. "+
			"Subdirectories uploaded without explicit 0-byte directory objects (e.g., via gcloud storage cp or SDKs) may not be visible unless GCSFuse auto-enables implicit-dirs for the machine type. "+
			"Add 'implicit-dirs' to options= (e.g., ;options=implicit-dirs) if you need implicit directory traversal, "+
			"or set 'implicit-dirs=false' in options= if you explicitly want implicit directories disabled.", bucket)
	}
}

func warnOnMissingIAM(ctx context.Context, client storagePreflightClient, projectID, agent string, mounts []profileMount) {
	resolve := newRoleResolver(client)
	projectGranted := lazyProjectGrants(ctx, client, resolve, projectID, agent)

	buckets, needsCache := bucketCacheUse(mounts)
	for _, bucket := range buckets {
		required := requiredProfilePermissions(needsCache[bucket])
		if msg := bucketIAMWarning(ctx, client, resolve, agent, bucket, required, projectGranted); msg != "" {
			logging.Warn("%s", msg)
		}
	}
}

func bucketCacheUse(mounts []profileMount) ([]string, map[string]bool) {
	var order []string
	needsCache := map[string]bool{}
	for _, m := range mounts {
		if _, seen := needsCache[m.Bucket]; !seen {
			order = append(order, m.Bucket)
		}
		needsCache[m.Bucket] = needsCache[m.Bucket] || m.UsesAnywhereCache
	}
	return order, needsCache
}

func checkBucketLocations(fetchBucket func(string) (bucketLocation, error), clusterLocation string, mounts []profileMount, dryRun bool) error {
	checked := map[string]bool{}
	for _, m := range mounts {
		key := fmt.Sprintf("%s|%s|%t|%t", m.Bucket, strings.Join(m.AnywhereCacheZones, ","), m.UsesAnywhereCache, colocationRequired(m))
		if checked[key] {
			continue
		}
		checked[key] = true
		if err := checkBucketLocation(fetchBucket, clusterLocation, m, dryRun); err != nil {
			return err
		}
	}
	return nil
}

func gkeServiceAgentEmail(ctx context.Context, client storagePreflightClient, projectID string) (string, error) {
	number, err := client.projectNumber(ctx, projectID)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(gkeServiceAgentTemplate, number), nil
}

func requiredProfilePermissions(usesAnywhereCache bool) []string {
	perms := append([]string{}, gcsFuseProfileBasePermissions...)
	if usesAnywhereCache {
		perms = append(perms, gcsFuseAnywhereCachePermissions...)
	}
	slices.Sort(perms)
	return perms
}

// lazyProjectGrants reads project-level grants only when a bucket check needs them.
func lazyProjectGrants(ctx context.Context, client storagePreflightClient, resolve *roleResolver, projectID, agent string) func() map[string]bool {
	return sync.OnceValue(func() map[string]bool {
		bindings, err := client.projectIAMBindings(ctx, projectID)
		if err != nil {
			return nil
		}
		return grantedAgentPermissions(ctx, resolve, bindings, agent)
	})
}

func bucketIAMWarning(ctx context.Context, client storagePreflightClient, resolve *roleResolver, agent, bucket string, required []string, projectGranted func() map[string]bool) string {
	missing, err := bucketIAMShortfall(ctx, client, resolve, agent, bucket, required, projectGranted)
	if len(missing) == 0 {
		return ""
	}
	if err != nil {
		return fmt.Sprintf("Could not read the IAM policy of bucket gs://%s: %v. Verify manually that %s holds %s on the bucket. See %s",
			bucket, err, agent, strings.Join(required, ", "), gcsFuseProfileIAMURL)
	}

	msg := fmt.Sprintf("Storage profile pre-flight: the GKE Service Agent %s does not appear to hold %s on bucket gs://%s. "+
		"Mounting it through a GCSFuse storage profile may fail or its Anywhere Cache may not be provisioned. This check reads "+
		"bucket-level and project-level bindings only, so it cannot see permissions inherited from a folder or organization, "+
		"or granted through a group. Proceeding with job submission. To grant them explicitly see %s",
		agent, strings.Join(missing, ", "), bucket, gcsFuseProfileIAMURL)
	if unreadable := resolve.unreadableRoles(); len(unreadable) > 0 {
		msg += fmt.Sprintf(" The definitions of these roles held by the agent could not be read, so any of the permissions above that they grant were not counted: %s.",
			strings.Join(unreadable, ", "))
	}
	return msg
}

func bucketIAMShortfall(ctx context.Context, client storagePreflightClient, resolve *roleResolver, agent, bucket string, required []string, projectGranted func() map[string]bool) ([]string, error) {
	bindings, err := client.bucketIAMBindings(ctx, bucket)
	if err != nil {
		return missingPermissions(required, projectGranted()), err
	}

	granted := grantedAgentPermissions(ctx, resolve, bindings, agent)
	if len(missingPermissions(required, granted)) == 0 {
		return nil, nil
	}
	maps.Copy(granted, projectGranted())
	return missingPermissions(required, granted), nil
}

func newRoleResolver(client storagePreflightClient) *roleResolver {
	return &roleResolver{client: client, cache: map[string][]string{}, unreadable: map[string]bool{}}
}

// permissions expands a role into its permissions, memoizing successes and failures.
func (r *roleResolver) permissions(ctx context.Context, role string) []string {
	if perms, ok := r.cache[role]; ok {
		return perms
	}
	perms, known := gcsFuseProfileKnownRoles[role]
	if !known {
		var err error
		if perms, err = r.client.rolePermissions(ctx, role); err != nil {
			r.unreadable[role] = true
			perms = nil
		}
	}
	r.cache[role] = perms
	return perms
}

func (r *roleResolver) unreadableRoles() []string {
	return slices.Sorted(maps.Keys(r.unreadable))
}

func grantedAgentPermissions(ctx context.Context, resolve *roleResolver, bindings []iamBinding, agent string) map[string]bool {
	granted := map[string]bool{}
	member := "serviceaccount:" + strings.ToLower(agent)

	for _, b := range bindings {
		if !slices.ContainsFunc(b.Members, func(m string) bool { return strings.ToLower(strings.TrimSpace(m)) == member }) {
			continue
		}
		for _, p := range resolve.permissions(ctx, b.Role) {
			granted[p] = true
		}
	}
	return granted
}

func missingPermissions(required []string, granted map[string]bool) []string {
	var missing []string
	for _, p := range required {
		if !granted[p] {
			missing = append(missing, p)
		}
	}
	return missing
}

// colocationRequired: GKE mandates co-location for serving and whenever Rapid Cache is used.
func colocationRequired(m profileMount) bool {
	return m.Profile == servingProfileStorageClass || m.UsesAnywhereCache
}

// checkBucketLocation blocks on a mismatch when co-location is required (warns on dry run), else warns.
func checkBucketLocation(fetchBucket func(string) (bucketLocation, error), clusterLocation string, m profileMount, dryRun bool) error {
	loc, err := fetchBucket(m.Bucket)
	if err != nil {
		logging.Warn("Could not read the location of bucket gs://%s: %v. Verify manually that it is in the same region as the cluster. See %s",
			m.Bucket, err, gcsFuseProfileDocsURL)
		return nil
	}
	var zones []string
	if m.UsesAnywhereCache {
		zones = m.AnywhereCacheZones
	}
	for _, region := range cacheRegions(clusterLocation, zones) {
		if regionWithinBucketLocation(region, loc) {
			continue
		}
		if !colocationRequired(m) {
			logging.Warn("Storage profile pre-flight: bucket gs://%s is located in %q but the cluster is in region %q. "+
				"GKE recommends a bucket in the same region for throughput and egress cost. See %s",
				m.Bucket, loc.Location, region, gcsFuseProfileDocsURL)
			continue
		}
		err := fmt.Errorf("storage profile pre-flight: bucket gs://%s is located in %q but mount profile %q would be served from region %q. "+
			"GKE requires the bucket and the cluster to be in the same region for the %s profile and whenever Rapid Cache is enabled. "+
			"Use a bucket in %s, or for a non-serving profile pass attributes=%s=%s to disable Rapid Cache. See %s",
			m.Bucket, loc.Location, m.Profile, region, servingProfileStorageClass, region, anywhereCacheZonesAttribute, anywhereCacheOffValue, gcsFuseProfileDocsURL)
		if !dryRun {
			return err
		}
		logging.Warn("%v. Writing the manifest anyway because this is a dry run.", err)
	}
	return nil
}

func cacheRegions(clusterLocation string, zones []string) []string {
	if len(zones) == 0 {
		if region := normalizeToRegion(clusterLocation); region != "" {
			return []string{region}
		}
		return nil
	}

	var regions []string
	seen := map[string]bool{}
	for _, z := range zones {
		region := normalizeToRegion(z)
		if region == "" || seen[region] {
			continue
		}
		seen[region] = true
		regions = append(regions, region)
	}
	return regions
}

func normalizeToRegion(location string) string {
	loc := strings.ToLower(strings.TrimSpace(location))
	if gcpZonePattern.MatchString(loc) {
		return loc[:strings.LastIndex(loc, "-")]
	}
	return loc
}

// regionWithinBucketLocation returns true when the relationship cannot be determined.
func regionWithinBucketLocation(region string, loc bucketLocation) bool {
	bucketLoc := strings.ToUpper(strings.TrimSpace(loc.Location))
	if region == "" || bucketLoc == "" {
		return true
	}

	if len(loc.DataLocations) > 0 {
		return slices.ContainsFunc(loc.DataLocations, func(l string) bool { return strings.EqualFold(strings.TrimSpace(l), region) })
	}

	if prefixes, ok := multiRegionRegionPrefixes[bucketLoc]; ok {
		return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(region, p) })
	}

	isRegional := gcpRegionPattern.MatchString(strings.ToLower(bucketLoc))
	if loc.LocationType != "" {
		isRegional = strings.EqualFold(loc.LocationType, bucketRegionLocationType)
	}
	if isRegional {
		return strings.EqualFold(bucketLoc, region)
	}
	return true
}

func (sm *StorageManager) getPreflightClient(ctx context.Context) (storagePreflightClient, error) {
	if sm.orchestrator != nil && sm.orchestrator.preflightClient != nil {
		return sm.orchestrator.preflightClient, nil
	}
	return newGCPPreflightClient(ctx)
}

func newGCPPreflightClient(ctx context.Context) (storagePreflightClient, error) {
	storageSvc, err := gcs.NewService(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create Cloud Storage client: %w", err)
	}
	return &gcpPreflightClient{
		storage: storageSvc,
		iam: sync.OnceValues(func() (*iamapi.Service, error) {
			svc, err := iamapi.NewService(ctx)
			if err != nil {
				return nil, fmt.Errorf("failed to create IAM client: %w", err)
			}
			return svc, nil
		}),
		crm: sync.OnceValues(func() (*crm.Service, error) {
			svc, err := crm.NewService(ctx)
			if err != nil {
				return nil, fmt.Errorf("failed to create Resource Manager client: %w", err)
			}
			return svc, nil
		}),
	}, nil
}

func (c *gcpPreflightClient) projectNumber(ctx context.Context, projectID string) (int64, error) {
	crmSvc, err := c.crm()
	if err != nil {
		return 0, err
	}
	project, err := crmSvc.Projects.Get(projectID).Context(ctx).Do()
	if err != nil {
		return 0, err
	}
	return project.ProjectNumber, nil
}

func (c *gcpPreflightClient) projectIAMBindings(ctx context.Context, projectID string) ([]iamBinding, error) {
	crmSvc, err := c.crm()
	if err != nil {
		return nil, err
	}
	req := &crm.GetIamPolicyRequest{Options: &crm.GetPolicyOptions{RequestedPolicyVersion: 3}}
	policy, err := crmSvc.Projects.GetIamPolicy(projectID, req).Context(ctx).Do()
	if err != nil {
		return nil, err
	}
	bindings := make([]iamBinding, 0, len(policy.Bindings))
	for _, b := range policy.Bindings {
		bindings = append(bindings, iamBinding{Role: b.Role, Members: b.Members})
	}
	return bindings, nil
}

func (c *gcpPreflightClient) bucketIAMBindings(ctx context.Context, bucket string) ([]iamBinding, error) {
	policy, err := c.storage.Buckets.GetIamPolicy(bucket).OptionsRequestedPolicyVersion(3).Context(ctx).Do()
	if err != nil {
		return nil, err
	}
	bindings := make([]iamBinding, 0, len(policy.Bindings))
	for _, b := range policy.Bindings {
		bindings = append(bindings, iamBinding{Role: b.Role, Members: b.Members})
	}
	return bindings, nil
}

func (c *gcpPreflightClient) bucketLocation(ctx context.Context, bucket string) (bucketLocation, error) {
	b, err := c.storage.Buckets.Get(bucket).Context(ctx).Do()
	if err != nil {
		return bucketLocation{}, err
	}
	loc := bucketLocation{
		Location:              b.Location,
		LocationType:          b.LocationType,
		HierarchicalNamespace: b.HierarchicalNamespace != nil && b.HierarchicalNamespace.Enabled,
	}
	if b.CustomPlacementConfig != nil {
		loc.DataLocations = b.CustomPlacementConfig.DataLocations
	}
	return loc, nil
}

func (c *gcpPreflightClient) rolePermissions(ctx context.Context, role string) ([]string, error) {
	iamSvc, err := c.iam()
	if err != nil {
		return nil, err
	}
	switch {
	case strings.HasPrefix(role, "projects/"):
		r, err := iamSvc.Projects.Roles.Get(role).Context(ctx).Do()
		if err != nil {
			return nil, err
		}
		return r.IncludedPermissions, nil
	case strings.HasPrefix(role, "organizations/"):
		r, err := iamSvc.Organizations.Roles.Get(role).Context(ctx).Do()
		if err != nil {
			return nil, err
		}
		return r.IncludedPermissions, nil
	case strings.HasPrefix(role, "roles/"):
		r, err := iamSvc.Roles.Get(role).Context(ctx).Do()
		if err != nil {
			return nil, err
		}
		return r.IncludedPermissions, nil
	}
	return nil, fmt.Errorf("unsupported role name %q", role)
}

// verifyStorageGateways runs after a successful apply and rolls the job back if a concurrent cleanup removed one of
// its gateways.
func (g *GKEOrchestrator) verifyStorageGateways(manifest, jobSetName string) error {
	claims := manifestGatewayClaims(manifest)
	if len(claims) == 0 {
		return nil
	}
	if _, err := g.requireKubeClient(); err != nil {
		logging.Warn("Could not verify storage gateways: %v", err)
		return nil
	}
	ns, err := g.getCurrentNamespace("", "", "")
	if err != nil {
		logging.Warn("Could not verify storage gateways: %v", err)
		return nil
	}
	for _, claim := range claims {
		removed, pvName, err := g.gatewayRemoved(ns, claim)
		if err != nil {
			logging.Warn("Could not verify storage gateway '%s': %v", claim, err)
			continue
		}
		if removed {
			if pvName == "" {
				pvName = sanitizePVCName(claim + "-" + ns)
			}
			return g.rollBackJob(ns, jobSetName, fmt.Errorf("storage gateway %q was removed by a concurrent cleanup; resubmit to recreate it "+
				"(if it fails again, run `%s` and `%s`)",
				claim,
				kubectlCommandLine(g.kubeContext, "delete", "pvc", claim, "-n", ns, "--ignore-not-found"),
				kubectlCommandLine(g.kubeContext, "delete", "pv", pvName, "--ignore-not-found")))
		}
	}
	return nil
}

// gatewayRemoved reports whether the gateway PVC or its PV is gone, being deleted, or still bound to a deleted PVC,
// along with the PVC's spec.volumeName when available.
func (g *GKEOrchestrator) gatewayRemoved(ns, claim string) (bool, string, error) {
	pvc, err := g.kubeClient.GetResource(pvcGVR, ns, claim)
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
	pv, err := g.kubeClient.GetResource(pvGVR, "", pvName)
	if apierrors.IsNotFound(err) {
		return true, pvName, nil
	}
	if err != nil {
		return false, pvName, err
	}
	boundUID, _, _ := unstructured.NestedString(pv.Object, "spec", "claimRef", "uid")
	return pv.GetDeletionTimestamp() != nil || (boundUID != "" && boundUID != string(pvc.GetUID())), pvName, nil
}

func (g *GKEOrchestrator) rollBackJob(ns, jobSetName string, cause error) error {
	if !g.jobSetEnabled() {
		return g.rollBackBatchJob(ns, jobSetName, cause)
	}
	if err := g.kubeClient.DeleteJobSet(ns, jobSetName); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("%w; rolling back job %q also failed, delete it with `%s`: %v", cause, jobSetName, kubectlCommandLine(g.kubeContext, "delete", "jobset", jobSetName, "-n", ns), err)
	}
	return fmt.Errorf("job %q was not started: %w", jobSetName, cause)
}

func (g *GKEOrchestrator) rollBackBatchJob(ns, name string, cause error) error {
	if _, _, _, err := g.cancelFallbackBatchJob(ns, name); err != nil {
		return fmt.Errorf("%w; rolling back batch/v1 job %q also failed, delete it with `%s` and `%s`: %v",
			cause, name,
			kubectlCommandLine(g.kubeContext, "delete", "job", name, "-n", ns),
			kubectlCommandLine(g.kubeContext, "delete", "service", name, "-n", ns),
			err)
	}
	return fmt.Errorf("job %q was not started: %w", name, cause)
}

// manifestGatewayClaims returns the toolkit gateway PVCs declared in manifest.
func manifestGatewayClaims(manifest string) []string {
	docs, err := splitYAMLDocuments(manifest)
	if err != nil {
		return nil
	}
	var claims []string
	for _, doc := range docs {
		var obj struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if k8syaml.Unmarshal([]byte(doc), &obj) == nil && obj.Kind == "PersistentVolumeClaim" && isToolkitGatewayClaimName(obj.Metadata.Name) {
			claims = append(claims, obj.Metadata.Name)
		}
	}
	return claims
}
