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
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"

	"golang.org/x/mod/semver"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	// DefaultTelemetryCollectorPort is the default container port exposed by ai-telemetry-collector.
	DefaultTelemetryCollectorPort = 8889
	// defaultTPURuntimeMetricsPorts lists the libtpu runtime metric ports exposed on TPU hosts.
	defaultTPURuntimeMetricsPorts = "8431,8432,8433,8434,8435,8436,8437,8438"
	// TelemetryCollectorContainerName is the container name of the native ML Diagnostics collector sidecar.
	TelemetryCollectorContainerName = "ai-telemetry-collector"
	// TPUWorkloadNameLabel is the pod label used by cluster PodMonitors to group TPU metrics per workload.
	TPUWorkloadNameLabel = "tpu-workload-name"
	// managedMLDiagnosticsLabel asks GKE's managed webhook to inject its own collector; it must not be set
	// on a workload that already carries the native sidecar, or two collectors scrape the same chips.
	managedMLDiagnosticsLabel = "managed-mldiagnostics-gke"
	// telemetryCollectorHealthPort is the collector's own health-check listener.
	telemetryCollectorHealthPort = 13133
	// tpuSliceBuilderPort is libtpu's default SliceBuilder/ICI worker gRPC port on hostNetwork.
	tpuSliceBuilderPort = 8471
	// minTPUProcessPort and maxTPUProcessPort bound libtpu's per-process SliceBuilder / barrier ports
	// (TPU_PROCESS_PORT=8476..8479) bound on hostNetwork by multi-container TPU 7x and multi-process TPU pods.
	minTPUProcessPort = 8476
	maxTPUProcessPort = 8479
	// TelemetryImageEnvVar supplies the collector image when --ml-diagnostics-image is omitted.
	TelemetryImageEnvVar = "GCLUSTER_TELEMETRY_IMAGE"

	telemetryImageHint = "specify --ml-diagnostics-image or set " + TelemetryImageEnvVar
)

// ValidateTelemetryPort checks that port is a usable TCP port for the collector's Prometheus endpoint and does
// not collide with listeners the collector itself depends on (libtpu runtime metric ports and its own health
// check) or with libtpu's SliceBuilder / TPU_PROCESS_PORT worker ports (which standard TPU manifests do not declare in ports:).
// Ports declared by other containers in the pod are checked against the rendered manifest by ValidatePodTelemetry.
func ValidateTelemetryPort(port int) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("invalid --ml-diagnostics-telemetry-port %d: must be between 1 and 65535", port)
	}
	if strings.Contains(","+defaultTPURuntimeMetricsPorts+",", fmt.Sprintf(",%d,", port)) {
		return fmt.Errorf("invalid --ml-diagnostics-telemetry-port %d: ports %s are the libtpu runtime metrics endpoints the collector scrapes", port, defaultTPURuntimeMetricsPorts)
	}
	if port == tpuSliceBuilderPort || (port >= minTPUProcessPort && port <= maxTPUProcessPort) {
		return fmt.Errorf("invalid --ml-diagnostics-telemetry-port %d: ports %d and %d-%d are libtpu SliceBuilder / multi-process coordination ports", port, tpuSliceBuilderPort, minTPUProcessPort, maxTPUProcessPort)
	}
	if port == telemetryCollectorHealthPort {
		return fmt.Errorf("invalid --ml-diagnostics-telemetry-port %d: it is the collector's own health-check port", port)
	}
	return nil
}

// telemetryImageFromEnv returns the collector image configured through GCLUSTER_TELEMETRY_IMAGE, or "".
func telemetryImageFromEnv() string {
	return strings.TrimSpace(os.Getenv(TelemetryImageEnvVar))
}

// discoverTelemetryImage returns the newest ai-telemetry-collector (or workload-observability-agent) image
// cached on the cluster's TPU nodes, preferring nodes whose instance type matches machineType.
func discoverTelemetryImage(lister resourceLister, machineType string) (string, error) {
	if lister == nil {
		return "", fmt.Errorf("unable to auto-discover the ML Diagnostics collector image without an active Kubernetes client; %s", telemetryImageHint)
	}
	nodes, err := lister.ListResources(NodeGVR, "", "", "")
	if err != nil {
		if IsForbiddenError(err) {
			return "", fmt.Errorf("lacking permission to list cluster nodes to auto-discover the ML Diagnostics collector image; %s", telemetryImageHint)
		}
		return "", fmt.Errorf("failed to inspect TPU node images for the ML Diagnostics collector (%v); %s", err, telemetryImageHint)
	}
	discovered, tpuNodes := newestCollectorImage(nodes, machineType)
	switch {
	case discovered != "":
		logging.Info("Auto-discovered ML Diagnostics collector image from TPU node cache: %s", discovered)
		return discovered, nil
	case tpuNodes == 0:
		return "", fmt.Errorf("no running TPU nodes found in cluster to auto-discover the ML Diagnostics collector image (node pool may be scaled to zero); %s", telemetryImageHint)
	default:
		return "", fmt.Errorf("no cached ai-telemetry-collector or workload-observability-agent image found across %d TPU node(s); %s", tpuNodes, telemetryImageHint)
	}
}

func newestCollectorImage(nodes []unstructured.Unstructured, machineType string) (string, int) {
	var preferred, all [4][]string
	tpuNodes := 0
	targetMT := strings.TrimSpace(machineType)
	for i := range nodes {
		nodeBuckets, isTPUNode := collectTPUNodeCollectorImages(nodes[i])
		if !isTPUNode {
			continue
		}
		tpuNodes++
		appendBuckets(&all, nodeBuckets)
		if targetMT != "" && strings.EqualFold(nodes[i].GetLabels()[corev1.LabelInstanceTypeStable], targetMT) {
			appendBuckets(&preferred, nodeBuckets)
		}
	}
	if picked := selectNewestFromBuckets(preferred); picked != "" {
		return picked, tpuNodes
	}
	return selectNewestFromBuckets(all), tpuNodes
}

func appendBuckets(dst *[4][]string, src [4][]string) {
	for b := range dst {
		dst[b] = append(dst[b], src[b]...)
	}
}

func selectNewestFromBuckets(buckets [4][]string) string {
	for b := range buckets {
		if len(buckets[b]) > 0 {
			return slices.MaxFunc(buckets[b], compareImageRefs)
		}
	}
	return ""
}

// compareImageRefs orders image references by the semantic version of their tag (v1.10.0 > v1.9.0);
// semver-tagged references rank above untagged or non-semver ones, which fall back to a lexical order.
func compareImageRefs(a, b string) int {
	va, vb := semverTag(a), semverTag(b)
	switch {
	case va != "" && vb != "":
		if c := semver.Compare(va, vb); c != 0 {
			return c
		}
	case va != "":
		return 1
	case vb != "":
		return -1
	}
	return strings.Compare(a, b)
}

func semverTag(ref string) string {
	parsed, ok := ParseImageRef(ref)
	if !ok || parsed.Tag == "" {
		return ""
	}
	tag := parsed.Tag
	if !strings.HasPrefix(tag, "v") {
		if !strings.Contains(tag, ".") {
			return ""
		}
		tag = "v" + tag
	}
	if !semver.IsValid(tag) {
		return ""
	}
	return tag
}

func collectTPUNodeCollectorImages(node unstructured.Unstructured) ([4][]string, bool) {
	var buckets [4][]string
	if !nodeHasTPUAllocatable(node) {
		return buckets, false
	}
	images, _, _ := unstructured.NestedSlice(node.Object, "status", "images")
	for _, item := range images {
		imgMap, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		names, _, _ := unstructured.NestedSlice(imgMap, "names")
		for _, rawName := range names {
			if ref, ok := rawName.(string); ok {
				if idx := classifyCollectorImageBucket(ref); idx >= 0 {
					buckets[idx] = append(buckets[idx], ref)
				}
			}
		}
	}
	return buckets, true
}

func nodeHasTPUAllocatable(node unstructured.Unstructured) bool {
	alloc, ok := nodeAllocatableMap(node)
	if !ok {
		return false
	}
	qty, ok := parseQuantityField(alloc, "google.com/tpu")
	return ok && !qty.IsZero()
}

func classifyCollectorImageBucket(ref string) int {
	parsed, ok := ParseImageRef(ref)
	if !ok {
		return -1
	}
	switch path.Base(parsed.Repo) {
	case "ai-telemetry-collector":
		if !parsed.HasDigest {
			return 0
		}
		return 1
	case "workload-observability-agent":
		if !parsed.HasDigest {
			return 2
		}
		return 3
	default:
		return -1
	}
}

// EffectiveTelemetryPort returns DefaultTelemetryCollectorPort (8889) when the telemetry sidecar is injected and port is unset.
func EffectiveTelemetryPort(collectorImage string, port int) int {
	if collectorImage != "" && port == 0 {
		return DefaultTelemetryCollectorPort
	}
	return port
}

// WithTelemetryEnv sets default TPU_RUNTIME_METRICS_PORTS unless already provided in userEnv.
func WithTelemetryEnv(userEnv map[string]string) map[string]string {
	merged := make(map[string]string, len(userEnv)+1)
	merged["TPU_RUNTIME_METRICS_PORTS"] = defaultTPURuntimeMetricsPorts
	maps.Copy(merged, userEnv)
	return merged
}

// AppendHint appends hint as a trailing sentence when hint is non-empty.
func AppendHint(msg, hint string) string {
	if hint == "" {
		return msg
	}
	return msg + ". " + hint
}

// isNativeSidecar reports whether c is a Kubernetes 1.29+ native sidecar: an init container with
// restartPolicy: Always. Without that policy the collector would run as a blocking init container and the
// pod would never leave Init.
func isNativeSidecar(c corev1.Container) bool {
	return c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways
}

// ValidatePodTelemetry verifies that a rendered pod template runs the collector as a native sidecar, carries
// the tpu-workload-name label, and that no other container in the pod declares the collector's metrics port
// (TPU pods use the host network, and the sidecar starts before the workload, so a clash breaks the job).
func ValidatePodTelemetry(contextPrefix, hint, workloadName string, pod corev1.PodSpec, labels map[string]string) error {
	idx := slices.IndexFunc(pod.InitContainers, func(c corev1.Container) bool { return c.Name == TelemetryCollectorContainerName })
	if idx < 0 {
		return fmt.Errorf("%s", AppendHint(fmt.Sprintf("%s is missing native sidecar %q in initContainers", contextPrefix, TelemetryCollectorContainerName), hint))
	}
	if !isNativeSidecar(pod.InitContainers[idx]) {
		return fmt.Errorf("%s", AppendHint(fmt.Sprintf("%s runs %q as a plain init container; it must set restartPolicy: Always to run as a native sidecar", contextPrefix, TelemetryCollectorContainerName), hint))
	}
	if workloadName != "" && labels[TPUWorkloadNameLabel] != workloadName {
		return fmt.Errorf("%s", AppendHint(fmt.Sprintf("%s is missing pod label %s=%q", contextPrefix, TPUWorkloadNameLabel, workloadName), hint))
	}
	for _, p := range pod.InitContainers[idx].Ports {
		if other := containerListeningOn(pod, p.ContainerPort, idx); other != "" {
			return fmt.Errorf("%s", AppendHint(fmt.Sprintf("%s: --ml-diagnostics-telemetry-port %d is already declared by container %q, and TPU pods share the host network; choose another port", contextPrefix, p.ContainerPort, other), hint))
		}
	}
	return nil
}

// containerListeningOn returns the name of the first container in pod, other than initContainers[skipInit],
// that declares port, or "".
func containerListeningOn(pod corev1.PodSpec, port int32, skipInit int) string {
	for i, c := range pod.InitContainers {
		if i != skipInit && slices.ContainsFunc(c.Ports, func(cp corev1.ContainerPort) bool { return cp.ContainerPort == port }) {
			return c.Name
		}
	}
	for _, c := range pod.Containers {
		if slices.ContainsFunc(c.Ports, func(cp corev1.ContainerPort) bool { return cp.ContainerPort == port }) {
			return c.Name
		}
	}
	return ""
}

// ValidateNoManagedWebhookLabel rejects the GKE managed-webhook label on a workload object when the native
// sidecar is injected, so a stale custom workload_labels block cannot produce two collectors.
func ValidateNoManagedWebhookLabel(contextPrefix, hint string, objectLabels map[string]string) error {
	if objectLabels[managedMLDiagnosticsLabel] == "true" {
		return fmt.Errorf("%s", AppendHint(fmt.Sprintf("%s sets label %s=\"true\" while the native %q sidecar is injected; remove the label (GKE's managed webhook would add a second collector)", contextPrefix, managedMLDiagnosticsLabel, TelemetryCollectorContainerName), hint))
	}
	return nil
}

// AmbientTelemetryImage returns GCLUSTER_TELEMETRY_IMAGE unless --ml-diagnostics-image was given explicitly
// (an explicit empty value opts out of the environment default, mirroring --image-pull-secret="").
func AmbientTelemetryImage(job orchestrator.JobDefinition) string {
	if job.MLDiagnosticsImageSpecified {
		return ""
	}
	return telemetryImageFromEnv()
}

// ValidateK8sTelemetryFlags is the pure (no cluster access) preflight for ML Diagnostics options on generic Kubernetes.
func ValidateK8sTelemetryFlags(job orchestrator.JobDefinition) error {
	if !job.MLDiagnosticsEnabled {
		if strings.TrimSpace(job.MLDiagnosticsImage) != "" || job.MLDiagnosticsImageSpecified || job.MLDiagnosticsTelemetryPort != 0 {
			return fmt.Errorf("--ml-diagnostics-image and --ml-diagnostics-telemetry-port require --enable-ml-diagnostics")
		}
		return nil
	}
	if job.MLDiagnosticsTelemetryPort == 0 {
		return nil
	}
	return ValidateTelemetryPort(job.MLDiagnosticsTelemetryPort)
}

func k8sTelemetrySidecarTrigger(job orchestrator.JobDefinition) string {
	switch {
	case strings.TrimSpace(job.MLDiagnosticsImage) != "":
		return "--ml-diagnostics-image"
	case AmbientTelemetryImage(job) != "":
		return TelemetryImageEnvVar
	default:
		return "the non-GKE target"
	}
}

// resolveK8sTelemetryCollector returns the native collector sidecar image and metrics port for generic Kubernetes.
// When unset, the collector image is auto-discovered from the cluster's TPU node image cache.
func (c *Client) resolveK8sTelemetryCollector(job orchestrator.JobDefinition, isTPU bool) (string, int, error) {
	if err := ValidateK8sTelemetryFlags(job); err != nil {
		return "", 0, err
	}
	if !job.MLDiagnosticsEnabled {
		return "", 0, nil
	}
	if !isTPU {
		return "", 0, fmt.Errorf("ML Diagnostics collector sidecar injection (selected by %s) is only supported for TPU workloads (got compute-type=%q, machine-type=%q); omit --enable-ml-diagnostics for non-TPU workloads", k8sTelemetrySidecarTrigger(job), job.ComputeType, job.MachineType)
	}
	img := strings.TrimSpace(job.MLDiagnosticsImage)
	if img == "" {
		if img = AmbientTelemetryImage(job); img != "" {
			logging.Info("Using ML Diagnostics collector image from %s: %s", TelemetryImageEnvVar, img)
		}
	}
	if img == "" {
		var err error
		if img, err = discoverTelemetryImage(c.UsableKubeClient(), job.MachineType); err != nil {
			return "", 0, err
		}
	}
	return img, EffectiveTelemetryPort(img, job.MLDiagnosticsTelemetryPort), nil
}
