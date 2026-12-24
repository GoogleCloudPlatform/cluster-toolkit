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

package gke

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"maps"
	"net"
	"slices"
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

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	gcsFuseGatewayCapacity = "5Gi" // Ignored by GCSFuse CSI driver, required by Kubernetes.

	gcsFuseGatewayPrefix   = "gcluster-gcsfuse"
	filestoreGatewayPrefix = "gcluster-filestore"
	filestorePrefix        = "filestore://"

	// gcsFuseCSIDriver is the Cloud Storage FUSE CSI driver name.
	gcsFuseCSIDriver = "gcsfuse.csi.storage.gke.io"

	storageTypeGCSFuse   = "gcsfuse"
	storageTypeFilestore = "filestore"

	servingProfileStorageClass       = "gcsfusecsi-serving"
	checkpointingProfileStorageClass = "gcsfusecsi-checkpointing"

	gcsFuseProfileSelector = "gke-gcsfuse/profile=true"

	gcsFuseProfileDocsURL = "https://cloud.google.com/kubernetes-engine/docs/how-to/persistent-volumes/gcsfuse-profiles"
	gcsFuseProfileIAMURL  = gcsFuseProfileDocsURL + "#configure_permissions"

	gkeServiceAgentTemplate = "service-%d@container-engine-robot.iam.gserviceaccount.com"

	anywhereCacheAttributePrefix = "anywhereCache"
	// "*" lets GKE pick cache zones; "none" disables Rapid Cache.
	anywhereCacheAllZonesValue = "*"

	bucketRegionLocationType = "region"

	// storageAPITimeout bounds the pre-flight Cloud API calls.
	storageAPITimeout = 30 * time.Second
)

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

// validateGKEJobMounts runs generic Kubernetes mount validation and, for Pathways jobs,
// rejects destinations that collide with built-in Pathways mounts.
func validateGKEJobMounts(sm *k8s.StorageManager, mounts []string, isPathways, hasColocatedSidecar bool) error {
	if err := sm.ValidateJobMounts(mounts); err != nil {
		return err
	}
	if !isPathways {
		return nil
	}
	for _, vStr := range mounts {
		pm, err := sm.ParseSingleVolume(vStr)
		if err != nil {
			return err
		}
		cleanDest := k8s.NormalizeMountPath(pm.Dest)
		if builtin := pathwaysMountConflict(cleanDest, hasColocatedSidecar); builtin != "" {
			return fmt.Errorf("mount destination %q conflicts with built-in Pathways mount %q; choose a different path", pm.Dest, builtin)
		}
	}
	return nil
}

// validateRamdiskDir checks that --gke-mtc-ramdisk-dir is an absolute,
// non-reserved path that collides with no --mount destination and, for
// Pathways jobs, no built-in Pathways mount.
func validateRamdiskDir(sm *k8s.StorageManager, ramdiskDir string, rawMounts []string, isPathways, hasColocatedSidecar bool) error {
	if ramdiskDir == "" {
		return nil
	}
	if !strings.HasPrefix(ramdiskDir, "/") {
		return fmt.Errorf("--gke-mtc-ramdisk-dir must be an absolute path (e.g. /tmp/ramdisk), got: %q", ramdiskDir)
	}
	cleanRamdisk := k8s.NormalizeMountPath(ramdiskDir)
	if err := k8s.CheckReservedSystemPath(cleanRamdisk, "--gke-mtc-ramdisk-dir"); err != nil {
		return err
	}
	if isPathways {
		if builtin := pathwaysMountConflict(cleanRamdisk, hasColocatedSidecar); builtin != "" {
			return fmt.Errorf("--gke-mtc-ramdisk-dir path %q conflicts with built-in Pathways mount %q; choose a different path", ramdiskDir, builtin)
		}
	}
	for _, m := range rawMounts {
		pm, err := sm.ParseSingleVolume(m)
		if err != nil {
			return err
		}
		if k8s.NormalizeMountPath(pm.Dest) == cleanRamdisk {
			return fmt.Errorf("--gke-mtc-ramdisk-dir path %q conflicts with duplicate mount destination in --mount flag", ramdiskDir)
		}
	}
	return nil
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

func (c *gkeCloudMounts) effectiveProjectID(jobProjectID string) string {
	return cmp.Or(strings.TrimSpace(jobProjectID), strings.TrimSpace(c.g.projectID))
}

// PVCNeedsGCSFuseSidecar reports whether an existing PVC is backed by the GCSFuse CSI driver
// (via its storage-provisioner annotation, a bound PV with spec.csi.driver=gcsfuse.csi.storage.gke.io,
// or a GCSFuse StorageClass), which requires the pod to carry the gke-gcsfuse/volumes: "true" webhook annotation.
func (c *gkeCloudMounts) PVCNeedsGCSFuseSidecar(sm *k8s.StorageManager, pvcName, ns string) bool {
	if strings.HasPrefix(pvcName, gcsFuseGatewayPrefix+"-") {
		return true
	}

	info, ok := sm.InspectedPVC(ns, pvcName)
	var kc k8s.KubeClient
	if !ok {
		kc = c.g.client.UsableKubeClient()
		if kc == nil {
			return false
		}
		pvc, found := getDecodedForGCSFuse[corev1.PersistentVolumeClaim](kc, k8s.PVCGVR, ns, pvcName, "pvc", pvcName)
		if !found {
			return false
		}
		info = k8s.ExtractPVCInspectResult(pvc)
	}
	if prov := selectPVCProvisioner(info.Provisioners...); prov != "" {
		return prov == gcsFuseCSIDriver
	}
	if info.VolumeName == "" && info.StorageClassName == "" {
		return false
	}
	if isKnownGCSFuseProfileStorageClass(info.StorageClassName) {
		return true
	}
	if kc == nil {
		kc = c.g.client.UsableKubeClient()
		if kc == nil {
			return false
		}
	}
	return pvUsesGCSFuseCSI(kc, info.VolumeName, pvcName) ||
		storageClassUsesGCSFuseCSI(kc, info.StorageClassName, pvcName)
}

func isKnownGCSFuseProfileStorageClass(storageClassName string) bool {
	lowerSC := strings.ToLower(storageClassName)
	sc := k8s.GCSFuseProfileStorageClasses[lowerSC]
	return sc != "" && sc == lowerSC
}

func getDecodedForGCSFuse[T any](kc k8s.KubeClient, gvr schema.GroupVersionResource, ns, name, resourceKind, pvcName string) (*T, bool) {
	obj, err := kc.GetResource(gvr, ns, name)
	if err != nil {
		if !k8s.IsNotFoundOrNoMatchError(err) {
			logGCSFuseInspectWarning(resourceKind, name, pvcName, err)
		}
		return nil, false
	}
	decoded, err := k8s.DecodeUnstructured[T](obj)
	if err != nil {
		logGCSFuseInspectWarning(resourceKind, name, pvcName, err)
		return nil, false
	}
	return decoded, true
}

func pvUsesGCSFuseCSI(kc k8s.KubeClient, volumeName, pvcName string) bool {
	if volumeName == "" {
		return false
	}
	pv, ok := getDecodedForGCSFuse[corev1.PersistentVolume](kc, k8s.PVGVR, "", volumeName, "pv", pvcName)
	return ok && pv.Spec.CSI != nil && strings.TrimSpace(pv.Spec.CSI.Driver) == gcsFuseCSIDriver
}

func storageClassUsesGCSFuseCSI(kc k8s.KubeClient, storageClassName, pvcName string) bool {
	if storageClassName == "" {
		return false
	}
	sc, ok := getDecodedForGCSFuse[storagev1.StorageClass](kc, k8s.StorageClassGVR, "", storageClassName, "storageclass", pvcName)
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

// CloudMountResources builds the volume and gateway PV/PVC manifest for a filestore:// mount or a gs:// mount
// with a storage profile.
func (c *gkeCloudMounts) CloudMountResources(sm *k8s.StorageManager, pm k8s.ParsedMount, idx int, job orchestrator.JobDefinition, state *k8s.MountBuildState) (k8s.MountInfo, string, error) {
	if strings.HasPrefix(pm.Src, filestorePrefix) {
		return c.generateFilestoreResources(sm, pm, idx, job, state)
	}
	return c.generateGCSFuseProfileResources(sm, pm, idx, job, state)
}

func (c *gkeCloudMounts) generateFilestoreResources(sm *k8s.StorageManager, pm k8s.ParsedMount, idx int, job orchestrator.JobDefinition, state *k8s.MountBuildState) (k8s.MountInfo, string, error) {
	src := pm.Src
	trimmed := strings.TrimPrefix(src, filestorePrefix)
	trimmed = strings.TrimRight(trimmed, "/")
	instanceOrIP, rawShare, ok := strings.Cut(trimmed, "/")

	if !ok || instanceOrIP == "" || rawShare == "" {
		return k8s.MountInfo{}, "", fmt.Errorf("invalid filestore mount %q. Expected format: filestore://<instance_or_ip>/<share_name>", src)
	}

	share := strings.TrimLeft(rawShare, "/")

	if err := sm.CheckNFSPVCreatePermission(pm.Src, job.DryRunManifest != ""); err != nil {
		return k8s.MountInfo{}, "", err
	}

	cleanHost := strings.TrimPrefix(strings.TrimRight(instanceOrIP, "]"), "[")
	isIP := net.ParseIP(cleanHost) != nil

	ip, resolvedName, capacityGb, err := c.resolveFilestoreIP(c.effectiveProjectID(job.ProjectID), job.ClusterLocation, cleanHost, isIP)
	if err != nil {
		return k8s.MountInfo{}, "", err
	}
	capacityStr := fmt.Sprintf("%dGi", capacityGb)

	pvcName := filestoreGatewayPVCName(resolvedName, share)

	params := k8s.NFSGatewayTemplateParams{
		PVCName:               pvcName,
		IP:                    ip,
		Share:                 share,
		Capacity:              capacityStr,
		GatewayMetadataParams: sm.GatewayMetadata(storageTypeFilestore, job.WorkloadName),
	}
	info, pvYAML, pvName, ns, err := sm.RenderNFSGateway(params, pm, idx, job, state)
	if err != nil || pvYAML == "" {
		return info, pvYAML, err
	}
	if err := sm.CheckExistingGatewayPV(pvName, pvcName, ns, pvYAML, job.DryRunManifest != ""); err != nil {
		return k8s.MountInfo{}, "", err
	}
	return info, pvYAML, nil
}

// filestoreGatewayPVCName preserves legacy gcluster-filestore-<instance>-<share> names when within
// the DNS budget so existing bound gateways stay compatible, and falls back to ShortenWithDigest on truncation.
func filestoreGatewayPVCName(resolvedName, share string) string {
	prefix := filestoreGatewayPrefix + "-"
	budget := k8s.MaxGeneratedPVCNameLength - len(prefix)
	name := k8s.SanitizePVCName(resolvedName + "-" + share)
	if len(name) > budget {
		name = k8s.ShortenWithDigest(name, resolvedName+"/"+share, budget)
	}
	return k8s.SanitizePVCName(prefix + name)
}

// gcsFuseGatewayPVCName builds the deterministic PVC name for a (bucket, profile, spec) gateway.
func gcsFuseGatewayPVCName(bucket, profileShortName, specHash string) string {
	suffix := k8s.SanitizePVCName(profileShortName) + "-" + specHash

	prefix := gcsFuseGatewayPrefix + "-"
	budget := k8s.MaxGeneratedPVCNameLength - len(prefix) - len(suffix) - 1

	name := k8s.SanitizePVCName(bucket)
	// Append a digest if sanitization collapsed '.' or '_' so distinct buckets never collide.
	lossy := name != bucket
	if budget > 0 && (lossy || len(name) > budget) {
		name = k8s.ShortenWithDigest(name, bucket, budget)
	}

	return k8s.SanitizePVCName(prefix + name + "-" + suffix)
}

// generateGCSFuseProfileResources renders the PV/PVC gateway backing a storage-profile mount.
func (c *gkeCloudMounts) generateGCSFuseProfileResources(sm *k8s.StorageManager, pm k8s.ParsedMount, idx int, job orchestrator.JobDefinition, state *k8s.MountBuildState) (k8s.MountInfo, string, error) {
	bucket := strings.TrimPrefix(pm.Src, k8s.GCSPrefix)

	profileShortName := strings.TrimPrefix(pm.Profile, "gcsfusecsi-")
	if pm.Profile == checkpointingProfileStorageClass && pm.ReadOnly {
		src := pm.Src
		if pm.SubPath != "" {
			src += "/" + pm.SubPath
		}
		logging.Warn("mount %q uses profile=checkpointing with read-only access (the default when mode is omitted); checkpoint writes to %q will fail. Set ';rw' (replacing ';ro' if present) in the --mount specification if the workload writes checkpoints.",
			src, pm.Dest)
	}
	ns, err := sm.ResolveNamespace(job)
	if err != nil {
		return k8s.MountInfo{}, "", err
	}

	tmpl, err := k8s.ParseTextTemplate(c.g.client.CustomTemplatesPath, "gcs_fuse_pv_pvc.tmpl")
	if err != nil {
		return k8s.MountInfo{}, "", fmt.Errorf("failed to parse GCSFuse PV/PVC template: %w", err)
	}
	params := gcsFusePVPVCTemplateParams{
		Namespace:             ns,
		StorageClassName:      pm.Profile,
		Capacity:              gcsFuseGatewayCapacity,
		VolumeHandle:          bucket,
		MountOptions:          k8s.SplitMountOptions(pm.Options),
		VolumeAttributes:      pm.Attributes,
		GatewayMetadataParams: sm.GatewayMetadata(storageTypeGCSFuse, job.WorkloadName),
	}

	// Render once without names to derive the spec hash the names are built from.
	var specBuf bytes.Buffer
	if err := tmpl.Execute(&specBuf, params); err != nil {
		return k8s.MountInfo{}, "", fmt.Errorf("failed to execute GCSFuse PV/PVC template: %w", err)
	}
	specHash, err := k8s.GatewaySpecHash(specBuf.String())
	if err != nil {
		return k8s.MountInfo{}, "", fmt.Errorf("failed to parse rendered GCSFuse PV: %w", err)
	}
	pvcName := gcsFuseGatewayPVCName(bucket, profileShortName, specHash)
	pvName := k8s.SanitizePVCName(pvcName + "-" + ns)

	info := k8s.MountInfo{
		Source:              pvcName,
		MountPath:           pm.Dest,
		Type:                "pvc",
		ReadOnly:            pm.ReadOnly,
		SubPath:             pm.SubPath,
		NeedsGCSFuseSidecar: true,
	}

	name, reused := state.VolumeNameFor(pvName, idx)
	info.Name = name
	if reused {
		return info, "", nil
	}

	params.PVName, params.PVCName = pvName, pvcName
	params.VolumeHandle = bucket + ":" + pvName
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, params); err != nil {
		return k8s.MountInfo{}, "", fmt.Errorf("failed to execute GCSFuse PV/PVC template: %w", err)
	}
	if msg := k8s.UnmanagedGatewayWarning(pvName, buf.String()); msg != "" {
		logging.Warn("%s", msg)
	}

	if err := sm.CheckExistingGatewayPV(pvName, pvcName, ns, buf.String(), job.DryRunManifest != ""); err != nil {
		return k8s.MountInfo{}, "", err
	}

	return info, buf.String(), nil
}

// addVolumeOptions marshals and indents the volume and volume mount specifications into the manifest options,
// adding GKE GCSFuse CSI and Multi-Tier Checkpointing (MTC) volume specs as needed.
func addVolumeOptions(opts *k8s.ManifestOptions, vols []k8s.MountInfo) {
	var extraVols, extraMounts []map[string]interface{}
	// Pathways jobs get the MTC volume from pathways_jobset.tmpl, on worker pods only.
	if opts.GKEMTCEnabled && !opts.IsPathwaysJob {
		ramdiskDir := opts.GKEMTCRamdiskDirectory
		extraMounts = append(extraMounts, map[string]interface{}{"name": "cache", "mountPath": ramdiskDir})
		extraVols = append(extraVols, map[string]interface{}{"name": "cache", "csi": map[string]interface{}{"driver": multitierCheckpointCSIDriver}})
	}
	k8s.AddVolumeOptions(opts, vols, buildGCSFuseVolumeSpec, extraVols, extraMounts)
}

func buildGCSFuseVolumeSpec(v k8s.MountInfo) map[string]interface{} {
	if v.Type != "gcsfuse" {
		return nil
	}
	// Keys derived here are rejected from attributes= by reservedVolumeAttributes;
	// add any new derived key there too.
	volumeAttributes := map[string]interface{}{
		"bucketName": strings.TrimPrefix(v.Source, k8s.GCSPrefix),
	}
	if v.Options != "" {
		volumeAttributes["mountOptions"] = v.Options
	}
	for key, value := range v.Attributes {
		volumeAttributes[key] = value
	}
	return map[string]interface{}{
		"name": v.Name,
		"csi": map[string]interface{}{
			"driver":           gcsFuseCSIDriver,
			"readOnly":         v.ReadOnly,
			"volumeAttributes": volumeAttributes,
		},
	}
}

func (c *gkeCloudMounts) resolveFilestoreIP(projectID, location, nameOrIP string, isIP bool) (string, string, int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), storageAPITimeout)
	defer cancel()

	if c.getFilestoreIP != nil {
		return c.getFilestoreIP(ctx, projectID, location, nameOrIP, isIP)
	}

	projectID = c.effectiveProjectID(projectID)
	if c.instancesCache == nil && c.filestoreClient == nil && projectID == "" {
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
	if c.instancesCache != nil {
		instances = c.instancesCache
	} else {
		var err error
		instances, err = c.getFilestoreClient().listInstances(ctx, projectID)
		if err != nil {
			if isIP {
				logging.Warn("Filestore API lookup failed for %s: %v. Falling back to a default capacity of 1Ti (1024 GiB) for PV creation.", nameOrIP, err)
				return nameOrIP, strings.ReplaceAll(nameOrIP, ".", "-"), 1024, nil
			}
			return "", "", 0, fmt.Errorf("failed to list Filestore instances: %w", err)
		}
		c.instancesCache = instances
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

func (c *gkeCloudMounts) getFilestoreClient() filestoreClient {
	if c.filestoreClient != nil {
		return c.filestoreClient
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

var gcsFuseProfileAllPermissions = slices.Concat(gcsFuseProfileBasePermissions, gcsFuseAnywhereCachePermissions)

var gcsFuseProfileKnownRoles = map[string][]string{
	"roles/storage.admin":              gcsFuseProfileAllPermissions,
	"roles/storage.legacyBucketReader": gcsFuseProfileBasePermissions,
}

var multiRegionRegionPrefixes = map[string][]string{
	"US":   {"us-"},
	"EU":   {"europe-"},
	"ASIA": {"asia-"},
}

func (c *gkeCloudMounts) CloudMountSchemes() []string {
	return []string{k8s.GCSPrefix, filestorePrefix}
}

func (c *gkeCloudMounts) ValidateCloudMounts(sm *k8s.StorageManager, projectID string, cloudMounts []string) error {
	var firstGCSMount, firstFilestoreMount string
	for _, src := range cloudMounts {
		switch {
		case strings.HasPrefix(src, k8s.GCSPrefix) && firstGCSMount == "":
			firstGCSMount = src
		case strings.HasPrefix(src, filestorePrefix) && firstFilestoreMount == "":
			firstFilestoreMount = src
		}
	}
	if firstGCSMount == "" && firstFilestoreMount == "" {
		return nil
	}
	if c.effectiveProjectID(projectID) == "" {
		return k8s.CloudMountUnsupportedError(cmp.Or(firstGCSMount, firstFilestoreMount), "requires a GCP project (--project)")
	}
	if firstGCSMount != "" {
		if err := c.validateGCSFuseCSIDriver(sm, firstGCSMount); err != nil {
			return err
		}
	}
	return sm.CheckNFSPVCreatePermission(firstFilestoreMount, false)
}

func (g *GKEOrchestrator) customTemplatesPath(job orchestrator.JobDefinition) string {
	if p := strings.TrimSpace(job.GkeCustomTemplatesPath); p != "" {
		return p
	}
	if g != nil && g.client != nil {
		return strings.TrimSpace(g.client.CustomTemplatesPath)
	}
	return ""
}

func isInClusterSPSWorkload(job orchestrator.JobDefinition) bool {
	return strings.TrimSpace(job.Pathways.RunSPSWorkload) != "" && (job.ImageName != "" || job.BaseImage != "")
}

func appliesPathwaysMountTargetCheck(job orchestrator.JobDefinition) (applies, inClusterSPS bool) {
	inClusterSPS = isInClusterSPSWorkload(job)
	if len(job.RawMounts) == 0 {
		return false, inClusterSPS
	}
	return inClusterSPS || (job.IsPathwaysJob && strings.TrimSpace(job.Pathways.RunSPSWorkload) == ""), inClusterSPS
}

func (g *GKEOrchestrator) resolvePathwaysMountTargets(job orchestrator.JobDefinition) pathwaysMountTargets {
	inClusterSPS := isInClusterSPSWorkload(job)
	defaultHead := inClusterSPS || job.Pathways.RunsWorkloadContainer()
	defaultWorker := !inClusterSPS && job.Pathways.HasColocatedSidecar()
	customDir := g.customTemplatesPath(job)
	if !k8s.HasCustomWorkloadTemplate(customDir, k8s.PathwaysJobSetTemplate) {
		return pathwaysMountTargets{head: defaultHead, worker: defaultWorker}
	}
	headAttaches, workerAttaches, ok := probeCustomPathwaysMountTargets(customDir, job)
	if !ok {
		return pathwaysMountTargets{
			head:        true,
			worker:      true,
			customExtra: !defaultHead || !defaultWorker,
		}
	}
	return pathwaysMountTargets{
		head:        headAttaches,
		worker:      workerAttaches,
		customExtra: (headAttaches && !defaultHead) || (workerAttaches && !defaultWorker),
	}
}

func (g *GKEOrchestrator) validatePathwaysMountTargets(job orchestrator.JobDefinition) error {
	applies, inClusterSPS := appliesPathwaysMountTargetCheck(job)
	if !applies {
		return nil
	}
	targets := g.resolvePathwaysMountTargets(job)
	if targets.head || (!inClusterSPS && targets.worker) {
		return nil
	}
	customDir := g.customTemplatesPath(job)
	hasDefaultTarget := inClusterSPS || job.Pathways.RunsWorkloadContainer() || job.Pathways.HasColocatedSidecar()
	if hasDefaultTarget && k8s.HasCustomWorkloadTemplate(customDir, k8s.PathwaysJobSetTemplate) {
		return fmt.Errorf("custom %s in %q attaches --mount volumes to no pod; render .VolumesYAML or re-extract with '%s'", k8s.PathwaysJobSetTemplate, customDir, k8s.TemplateExtractCmd)
	}
	return job.Pathways.NoMountTargetError()
}

func (c *gkeCloudMounts) EffectiveWorkloadNodes(job orchestrator.JobDefinition) (totalNodes int, breakdown, hintSuffix string, ok bool) {
	if c.g == nil {
		return 0, "", "", false
	}
	inClusterSPS := isInClusterSPSWorkload(job)
	if !inClusterSPS && strings.TrimSpace(job.Pathways.RunSPSWorkload) != "" {
		return 1, "", "", true
	}
	if !job.IsPathwaysJob && !inClusterSPS {
		return 0, "", "", false
	}
	numSlices, nodesPerSlice := max(1, job.NumSlices), max(1, job.NodesPerSlice)
	workerNodes := numSlices * nodesPerSlice
	workerBreakdown := fmt.Sprintf("numSlices=%d, nodesPerSlice=%d", numSlices, nodesPerSlice)
	targets := c.g.resolvePathwaysMountTargets(job)
	if targets.customExtra {
		hintSuffix = ". " + pathwaysTemplateExtractHint
	}
	switch {
	case targets.head && targets.worker:
		return workerNodes + 1, workerBreakdown + ", plus 1 Pathways head node", hintSuffix, true
	case targets.worker:
		return workerNodes, workerBreakdown, hintSuffix, true
	case targets.head:
		return 1, "1 Pathways head node", hintSuffix, true
	default:
		return 0, "", "", true
	}
}

func (c *gkeCloudMounts) validateGCSFuseCSIDriver(sm *k8s.StorageManager, mountSrc string) error {
	kc, err := sm.OptionalFailClosedKubeClient()
	if err != nil {
		return fmt.Errorf("failed to initialize Kubernetes client for CSI driver %q check: %w", gcsFuseCSIDriver, err)
	}
	if kc == nil {
		return nil
	}
	_, err = kc.GetResource(k8s.CSIDriverGVR, "", gcsFuseCSIDriver)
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

// StorageProfilePreflight checks that profile= mounts can be satisfied by the cluster and bucket,
// and warns when inline gs:// mounts target flat-namespace buckets without implicit-dirs.
func (c *gkeCloudMounts) StorageProfilePreflight(sm *k8s.StorageManager, rawMounts []string, projectID, clusterLocation string, dryRun bool) error {
	profileMounts, inlineBuckets, err := c.collectPreflightMounts(sm, rawMounts)
	if err != nil || (len(profileMounts) == 0 && len(inlineBuckets) == 0) {
		return err
	}

	if len(profileMounts) > 0 {
		allFound, err := c.validateStorageClassesExist(sm, profileMounts, dryRun)
		if err != nil {
			return err
		}
		if !allFound {
			profileMounts = nil
		}
	}
	projectID = c.effectiveProjectID(projectID)
	if projectID == "" || (len(profileMounts) == 0 && len(inlineBuckets) == 0) {
		return nil
	}

	return c.runCloudStoragePreflight(projectID, clusterLocation, profileMounts, inlineBuckets, dryRun)
}

func (c *gkeCloudMounts) collectPreflightMounts(sm *k8s.StorageManager, rawMounts []string) ([]profileMount, []string, error) {
	var profiles []profileMount
	var inlineBuckets []string
	seenProfile := map[string]bool{}
	seenInline := map[string]bool{}

	for _, vStr := range rawMounts {
		pm, err := sm.ParseSingleVolume(vStr)
		if err != nil {
			return nil, nil, err
		}
		bucket, ok := strings.CutPrefix(pm.Src, k8s.GCSPrefix)
		if !ok {
			continue
		}
		if pm.Profile == "" {
			if !k8s.HasImplicitDirsOption(pm.Options) && !seenInline[bucket] {
				seenInline[bucket] = true
				inlineBuckets = append(inlineBuckets, bucket)
			}
			continue
		}

		zones := splitAnywhereCacheZones(pm.Attributes[k8s.AnywhereCacheZonesAttribute])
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

func usesAnywhereCache(pm k8s.ParsedMount) bool {
	if strings.EqualFold(strings.TrimSpace(pm.Attributes[k8s.AnywhereCacheZonesAttribute]), k8s.AnywhereCacheOffValue) {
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
		if z == "" || z == anywhereCacheAllZonesValue || z == k8s.AnywhereCacheOffValue {
			continue
		}
		zones = append(zones, z)
	}
	return zones
}

func (c *gkeCloudMounts) validateStorageClassesExist(sm *k8s.StorageManager, mounts []profileMount, dryRun bool) (bool, error) {
	kc, err := sm.OptionalFailClosedKubeClient()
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
		found, err := c.validateStorageClassExistsWithClient(kc, m.Profile, dryRun)
		if err != nil {
			return false, err
		}
		if !found {
			allFound = false
		}
	}
	return allFound, nil
}

func (c *gkeCloudMounts) validateStorageClassExistsWithClient(kc k8s.KubeClient, storageClass string, dryRun bool) (bool, error) {
	_, err := kc.GetResource(k8s.StorageClassGVR, "", storageClass)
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
		storageClass, k8s.MinGCSFuseProfileGKEVersion, k8s.KubectlCommandLine(c.g.client.KubeContext, "get", "storageclass", "-l", gcsFuseProfileSelector), gcsFuseProfileDocsURL)
	if dryRun {
		logging.Warn("%v. Writing the manifest anyway because this is a dry run.", notFoundErr)
		return false, nil
	}
	return false, notFoundErr
}

func (c *gkeCloudMounts) runCloudStoragePreflight(projectID, clusterLocation string, profileMounts []profileMount, inlineBuckets []string, dryRun bool) error {
	if shell.IsAirGappedEnv(c.g.client.Getenv()) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), storageAPITimeout)
	defer cancel()

	client, err := c.getPreflightClient(ctx)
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
	resolve := &roleResolver{client: client}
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
	var perms []string
	if usesAnywhereCache {
		perms = slices.Clone(gcsFuseProfileAllPermissions)
	} else {
		perms = slices.Clone(gcsFuseProfileBasePermissions)
	}
	slices.Sort(perms)
	return perms
}

// lazyProjectGrants reads project-level grants only when a bucket check needs them.
func lazyProjectGrants(ctx context.Context, client storagePreflightClient, resolve *roleResolver, projectID, agent string) func() (map[string]bool, error) {
	return sync.OnceValues(func() (map[string]bool, error) {
		bindings, err := client.projectIAMBindings(ctx, projectID)
		if err != nil {
			logging.Warn("Storage profile pre-flight: could not read project IAM policy for %q (%v); skipping project-level IAM checks.", projectID, err)
			return nil, err
		}
		return grantedAgentPermissions(ctx, resolve, bindings, agent), nil
	})
}

func bucketIAMWarning(ctx context.Context, client storagePreflightClient, resolve *roleResolver, agent, bucket string, required []string, projectGranted func() (map[string]bool, error)) string {
	missing, bucketErr, projectErr := bucketIAMShortfall(ctx, client, resolve, agent, bucket, required, projectGranted)
	if len(missing) == 0 {
		return ""
	}
	if bucketErr != nil {
		return fmt.Sprintf("Could not read the IAM policy of bucket gs://%s: %v. Verify manually that %s holds %s on the bucket. See %s",
			bucket, bucketErr, agent, strings.Join(required, ", "), gcsFuseProfileIAMURL)
	}

	var scopeNote string
	if projectErr != nil {
		scopeNote = fmt.Sprintf("Project-level IAM bindings could not be read (%v), so this check read bucket-level bindings only "+
			"and cannot see permissions granted at the project, folder, or organization level, or through a group.", projectErr)
	} else {
		scopeNote = "This check reads bucket-level and project-level bindings only, so it cannot see permissions inherited from a folder or organization, or granted through a group."
	}
	msg := fmt.Sprintf("Storage profile pre-flight: the GKE Service Agent %s does not appear to hold %s on bucket gs://%s. "+
		"Mounting it through a GCSFuse storage profile may fail or its Anywhere Cache may not be provisioned. %s "+
		"Proceeding with job submission. To grant them explicitly see %s",
		agent, strings.Join(missing, ", "), bucket, scopeNote, gcsFuseProfileIAMURL)
	if unreadable := slices.Sorted(maps.Keys(resolve.unreadable)); len(unreadable) > 0 {
		msg += fmt.Sprintf(" The definitions of these roles held by the agent could not be read, so any of the permissions above that they grant were not counted: %s.",
			strings.Join(unreadable, ", "))
	}
	return msg
}

func bucketIAMShortfall(ctx context.Context, client storagePreflightClient, resolve *roleResolver, agent, bucket string, required []string, projectGranted func() (map[string]bool, error)) ([]string, error, error) {
	bindings, err := client.bucketIAMBindings(ctx, bucket)
	if err != nil {
		projGrants, projErr := projectGranted()
		return missingPermissions(required, projGrants), err, projErr
	}

	granted := grantedAgentPermissions(ctx, resolve, bindings, agent)
	if len(missingPermissions(required, granted)) == 0 {
		return nil, nil, nil
	}
	projGrants, projErr := projectGranted()
	maps.Copy(granted, projGrants)
	return missingPermissions(required, granted), nil, projErr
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
			if r.unreadable == nil {
				r.unreadable = map[string]bool{}
			}
			r.unreadable[role] = true
			perms = nil
		}
	}
	if r.cache == nil {
		r.cache = map[string][]string{}
	}
	r.cache[role] = perms
	return perms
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
			m.Bucket, loc.Location, m.Profile, region, servingProfileStorageClass, region, k8s.AnywhereCacheZonesAttribute, k8s.AnywhereCacheOffValue, gcsFuseProfileDocsURL)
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
	return shell.ExtractRegion(strings.ToLower(strings.TrimSpace(location)))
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

	isRegional := shell.IsRegion(bucketLoc)
	if loc.LocationType != "" {
		isRegional = strings.EqualFold(loc.LocationType, bucketRegionLocationType)
	}
	if isRegional {
		return strings.EqualFold(bucketLoc, region)
	}
	return true
}

func (c *gkeCloudMounts) getPreflightClient(ctx context.Context) (storagePreflightClient, error) {
	if c.g.preflightClient != nil {
		return c.g.preflightClient, nil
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
