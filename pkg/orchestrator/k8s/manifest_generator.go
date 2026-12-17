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
	"bufio"
	"bytes"
	"cmp"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"

	"gopkg.in/yaml.v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8syamlutil "k8s.io/apimachinery/pkg/util/yaml"
	k8syaml "sigs.k8s.io/yaml"
)

const (
	// TemplateExtractCmd is the user-facing CLI command to extract default workload templates.
	TemplateExtractCmd = "gcluster job gke-template-extract --output-dir=<new-dir>"
	// workloadTemplateExtractHintFmt takes the workload template name (jobset.tmpl or job.tmpl).
	workloadTemplateExtractHintFmt = "If you use --gke-custom-templates-path, re-extract %s and base.tmpl with '" + TemplateExtractCmd + "' and merge your customizations"
)

const workloadWrapperScript = `echo "GCluster Start: $(date 2>/dev/null || true)" >&2

# Run workload in a separate process group
set -m
/bin/bash -c 'trap : TERM; cmd="$1"; shift; eval "$cmd"' gcluster "$1" &
child=$!

# Forward signals to the workload process group
got_sigterm=0
_fwd() {
  got_sigterm=1
  echo "gcluster: SIGTERM received, running cleanup" >&2
  kill -TERM -- "-$child" 2>/dev/null
}
trap _fwd TERM INT

# Wait for workload to exit
while :; do
  wait "$child"; rc=$?
  is_job=0
  for p in $(jobs -p); do
    [ "$p" = "$child" ] && is_job=1
  done
  [ "$is_job" -eq 1 ] || break
done

# Interrupted workloads should not exit 0 even if cleanup succeeded
if [ "$got_sigterm" -ne 0 ] && [ "$rc" -eq 0 ]; then
  rc=143
fi

echo "GCluster End: $(date 2>/dev/null || true)" >&2
echo "Exit code: $rc" >&2
exit "$rc"
`

// WorkloadContainerCommand wraps the user's workload command with SIGTERM
// forwarding and lifecycle logging.
func WorkloadContainerCommand(userCommand string) []string {
	return []string{"/bin/bash", "-c", workloadWrapperScript, "gcluster", userCommand}
}

// WorkloadContainerNames returns the workload container names for parallelContainers.
func WorkloadContainerNames(parallelContainers int) []string {
	if parallelContainers > 1 {
		names := make([]string, parallelContainers)
		for i := range parallelContainers {
			names[i] = fmt.Sprintf("workload-container-%d", i+1)
		}
		return names
	}
	return []string{"workload-container"}
}

// SplitYAMLDocuments splits a multi-document YAML stream into non-empty document strings.
func SplitYAMLDocuments(content string) ([]string, error) {
	var docs []string
	reader := k8syamlutil.NewYAMLReader(bufio.NewReader(strings.NewReader(content)))
	for {
		doc, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("failed to read YAML document stream: %w", err)
		}
		if len(bytes.TrimSpace(doc)) > 0 {
			docs = append(docs, string(doc))
		}
	}
	return docs, nil
}

// ForEachWorkloadObject visits every JobSet replicatedJob and standalone batch/v1 Job in manifestContent.
func ForEachWorkloadObject(manifestContent string, visit func(WorkloadManifestObject) error) error {
	docs, err := SplitYAMLDocuments(manifestContent)
	if err != nil {
		return err
	}
	for _, doc := range docs {
		var meta metav1.TypeMeta
		if err := k8syaml.Unmarshal([]byte(doc), &meta); err != nil {
			return fmt.Errorf("failed to parse manifest document: %w", err)
		}
		switch meta.Kind {
		case "JobSet":
			var jsDoc JobSetValidationSpec
			if err := k8syaml.Unmarshal([]byte(doc), &jsDoc); err != nil {
				return fmt.Errorf("failed to parse JobSet manifest spec: %w", err)
			}
			for i := range jsDoc.Spec.ReplicatedJobs {
				rj := &jsDoc.Spec.ReplicatedJobs[i]
				if err := visit(WorkloadManifestObject{
					Kind:           "JobSet",
					JobName:        rj.Name,
					ObjectMeta:     jsDoc.ObjectMeta,
					jobLabels:      rj.Template.Labels,
					jobAnnotations: rj.Template.Annotations,
					Pfp:            rj.Template.Spec.PodFailurePolicy,
					Tmpl:           &rj.Template.Spec.Template,
				}); err != nil {
					return err
				}
			}
		case "Job":
			var jDoc batchv1.Job
			if err := k8syaml.Unmarshal([]byte(doc), &jDoc); err != nil {
				return fmt.Errorf("failed to parse Job manifest spec: %w", err)
			}
			if err := visit(WorkloadManifestObject{
				Kind:       "Job",
				ObjectMeta: jDoc.ObjectMeta,
				Pfp:        jDoc.Spec.PodFailurePolicy,
				Tmpl:       &jDoc.Spec.Template,
			}); err != nil {
				return err
			}
		case "Service":
			var svc corev1.Service
			if err := k8syaml.Unmarshal([]byte(doc), &svc); err != nil {
				return fmt.Errorf("failed to parse Service manifest spec: %w", err)
			}
		}
	}
	return nil
}

// ForEachWorkloadJobSpec visits each JobSet replicatedJob and standalone Job pod template and podFailurePolicy.
func ForEachWorkloadJobSpec(manifestContent string, visit func(kind, jobName string, pfp *batchv1.PodFailurePolicy, tmpl *corev1.PodTemplateSpec) error) error {
	return ForEachWorkloadObject(manifestContent, func(obj WorkloadManifestObject) error {
		return visit(obj.Kind, obj.JobName, obj.Pfp, obj.Tmpl)
	})
}

// RenderBlock renders a named block from base.tmpl indented to the requested column width.
func (d JobSetTemplateData) RenderBlock(name string, indent int) (string, error) {
	bt, ok := d.baseBlocks[name]
	if !ok {
		return "", fmt.Errorf("unknown base.tmpl block %q (available blocks: %v); check the block name or extract fresh defaults with '%s' to diff and merge", name, slices.Sorted(maps.Keys(d.baseBlocks)), TemplateExtractCmd)
	}
	if bt == nil {
		return "", fmt.Errorf("base.tmpl block %q renders itself via .RenderBlock; an override cannot call the block it replaces", name)
	}
	// safetext serializes Execute per template with a non-reentrant lock, so a block that re-enters itself would
	// deadlock. d is a copy: mark the block in flight for this render only, which still allows sequential reuse.
	nextBlocks := maps.Clone(d.baseBlocks)
	nextBlocks[name] = nil
	d.baseBlocks = nextBlocks
	var buf bytes.Buffer
	if err := bt.Execute(&buf, d); err != nil {
		return "", fmt.Errorf("failed to execute base template block %q: %w", name, err)
	}
	return reindentYAML(indent, buf.String()), nil
}

// BuildFractionalCPUResources renders a container resources block containing CPU/memory requests.
func BuildFractionalCPUResources(cpuReq, memReq string, indent int) (string, error) {
	requests := corev1.ResourceList{}
	if cpuReq != "" {
		q, err := ParseCPURequest(cpuReq)
		if err != nil {
			return "", err
		}
		requests[corev1.ResourceCPU] = q
	}
	if memReq != "" {
		q, err := ParseMemoryRequest(memReq)
		if err != nil {
			return "", err
		}
		requests[corev1.ResourceMemory] = q
	}
	return buildResourceRequirements(requests, nil, indent)
}

// BuildLimitResources renders a container resources block containing CPU, memory, GPU, and/or TPU limits.
func BuildLimitResources(cpu, mem, gpu, gpuResourceName, tpu string, indent int) (string, error) {
	limits := corev1.ResourceList{}
	gpuKey := corev1.ResourceName(cmp.Or(strings.TrimSpace(gpuResourceName), "nvidia.com/gpu"))
	for _, entry := range []struct {
		raw   string
		name  corev1.ResourceName
		label string
	}{
		{cpu, corev1.ResourceCPU, "CPU"},
		{mem, corev1.ResourceMemory, "memory"},
		{gpu, gpuKey, "GPU"},
		{tpu, corev1.ResourceName("google.com/tpu"), "TPU"},
	} {
		if entry.raw == "" {
			continue
		}
		q, err := resource.ParseQuantity(entry.raw)
		if err != nil {
			return "", fmt.Errorf("failed to parse %s quantity %q: %w", entry.label, entry.raw, err)
		}
		limits[entry.name] = q
	}
	return buildResourceRequirements(nil, limits, indent)
}

// buildResourceRequirements marshals Kubernetes ResourceRequirements and indents the resulting YAML block.
func buildResourceRequirements(requests, limits corev1.ResourceList, indent int) (string, error) {
	if len(requests) == 0 && len(limits) == 0 {
		return "", nil
	}
	resources := corev1.ResourceRequirements{
		Requests: requests,
		Limits:   limits,
	}
	b, err := k8syaml.Marshal(resources)
	if err != nil {
		return "", fmt.Errorf("failed to marshal resources: %w", err)
	}
	resourcesStr := "resources:\n" + IndentYAML(string(b), 2)
	return IndentYAML(resourcesStr, indent), nil
}

// AssembleManifest prepends non-empty additional YAML documents ahead of mainManifest separated by "---".
func AssembleManifest(mainManifest string, additionalManifests []string) string {
	var resManifest strings.Builder
	for _, m := range additionalManifests {
		trimmed := strings.TrimSpace(m)
		if trimmed == "" {
			continue
		}
		resManifest.WriteString(trimmed)
		resManifest.WriteString("\n---\n")
	}
	resManifest.WriteString(strings.TrimSpace(mainManifest))
	return resManifest.String()
}

// IndentYAML prefixes every non-empty line in s with indent spaces.
func IndentYAML(s string, indent int) string {
	lines := strings.Split(s, "\n")
	padding := strings.Repeat(" ", indent)
	var result []string
	for _, line := range lines {
		if strings.TrimSpace(line) != "" {
			result = append(result, padding+line)
		}
	}
	return strings.Join(result, "\n")
}

// WithCoordinatorEnv sets default MASTER_ADDR and WORKERS_0_HOSTNAME pointing to the rank-0 pod.
func WithCoordinatorEnv(coordinatorHost string, userEnv map[string]string) map[string]string {
	if coordinatorHost == "" {
		return userEnv
	}
	merged := make(map[string]string, len(userEnv)+2)
	merged["MASTER_ADDR"] = coordinatorHost
	merged["WORKERS_0_HOSTNAME"] = coordinatorHost
	maps.Copy(merged, userEnv)
	return merged
}

// SortedEnvVars converts envMap to a deterministically sorted EnvVars slice.
func SortedEnvVars(envMap map[string]string) EnvVars {
	if len(envMap) == 0 {
		return nil
	}
	envKeys := make([]string, 0, len(envMap))
	for k := range envMap {
		envKeys = append(envKeys, k)
	}
	slices.Sort(envKeys)
	res := make(EnvVars, len(envKeys))
	for i, k := range envKeys {
		res[i] = EnvVar{Name: k, Value: envMap[k]}
	}
	return res
}

// GeneratePodFailurePolicy renders a podFailurePolicy YAML block for --restart-on-exit-codes.
func GeneratePodFailurePolicy(exitCodes []int, containerNames ...string) (string, error) {
	if len(exitCodes) == 0 {
		return "", nil
	}
	validCodes, err := dedupeValidExitCodes(exitCodes)
	if err != nil || len(validCodes) == 0 {
		return "", err
	}
	policy := map[string]interface{}{
		"rules": buildPodFailureRules(validCodes, containerNames),
	}
	b, err := yaml.Marshal(policy)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func dedupeValidExitCodes(exitCodes []int) ([]int, error) {
	var validCodes []int
	seen := make(map[int]bool, len(exitCodes))
	for _, code := range exitCodes {
		if code < 1 || code > 255 {
			return nil, fmt.Errorf("invalid exit code %d in restart-on-exit-codes: exit codes must be between 1 and 255", code)
		}
		if !seen[code] {
			seen[code] = true
			validCodes = append(validCodes, code)
		}
	}
	// batch/v1 declares onExitCodes.values as +listType=set: the API server rejects unordered or duplicate
	// lists ("must be ordered"), so sorting here is required, not cosmetic.
	slices.Sort(validCodes)
	return validCodes, nil
}

func buildPodFailureRules(validCodes []int, containerNames []string) []map[string]interface{} {
	if len(containerNames) == 0 {
		containerNames = []string{""} // one pod-wide rule
	}
	rules := make([]map[string]interface{}, 0, len(containerNames))
	for _, cname := range containerNames {
		onExitCodes := map[string]interface{}{"operator": "NotIn", "values": validCodes}
		if cname != "" {
			onExitCodes["containerName"] = cname
		}
		rules = append(rules, map[string]interface{}{"action": "FailJob", "onExitCodes": onExitCodes})
	}
	return rules
}

// GenerateImagePullSecrets marshals a comma-separated list of image pull secret names into YAML.
func GenerateImagePullSecrets(secrets string) string {
	if secrets == "" {
		return ""
	}
	parts := strings.Split(secrets, ",")
	var secretList []map[string]string
	for _, s := range parts {
		s = strings.TrimSpace(s)
		if s != "" {
			secretList = append(secretList, map[string]string{"name": s})
		}
	}
	if len(secretList) == 0 {
		return ""
	}
	b, _ := yaml.Marshal(secretList)
	return string(b)
}

// AddVolumeOptions marshals and indents volume and volumeMount specifications into opts.
// buildCloudSpec is optional (nil on generic Kubernetes); extraVols and extraMounts append platform volumes.
func AddVolumeOptions(opts *ManifestOptions, vols []MountInfo, buildCloudSpec func(MountInfo) map[string]interface{}, extraVols, extraMounts []map[string]interface{}) {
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
			volSpecs = append(volSpecs, buildVolumeSpec(volInfo, buildCloudSpec))
		}
		if v.Type == "gcsfuse" || v.NeedsGCSFuseSidecar {
			gcsFuseEnabled = true
		}
	}

	mountSpecs = append(mountSpecs, extraMounts...)
	volSpecs = append(volSpecs, extraVols...)

	if len(volSpecs) == 0 {
		return
	}

	opts.GCSFuseEnabled = gcsFuseEnabled

	if b, err := yaml.Marshal(mountSpecs); err == nil {
		opts.VolumeMountsYAML = IndentYAML(string(b), 16)
	}
	if b, err := yaml.Marshal(volSpecs); err == nil {
		opts.VolumesYAML = IndentYAML(string(b), 14)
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

func buildVolumeSpec(v MountInfo, buildCloudSpec func(MountInfo) map[string]interface{}) map[string]interface{} {
	if buildCloudSpec != nil {
		if custom := buildCloudSpec(v); custom != nil {
			return custom
		}
	}
	spec := map[string]interface{}{
		"name": v.Name,
	}
	switch v.Type {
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

func validatePodSpecVolumes(contextPrefix string, podSpec *corev1.PodSpec) error {
	definedVolumes := make(map[string]bool, len(podSpec.Volumes))
	for _, v := range podSpec.Volumes {
		if definedVolumes[v.Name] {
			return fmt.Errorf("%s declares duplicate volume %q", contextPrefix, v.Name)
		}
		definedVolumes[v.Name] = true
	}

	for _, c := range slices.Concat(podSpec.InitContainers, podSpec.Containers) {
		seenMountPaths := make(map[string]bool, len(c.VolumeMounts))
		for _, m := range c.VolumeMounts {
			if !definedVolumes[m.Name] {
				return fmt.Errorf("%s container %q mounts undefined volume %q at %q", contextPrefix, c.Name, m.Name, m.MountPath)
			}
			if m.MountPath != "" {
				cleanPath := path.Clean(m.MountPath)
				if seenMountPaths[cleanPath] {
					return fmt.Errorf("%s container %q has duplicate volumeMount path %q", contextPrefix, c.Name, m.MountPath)
				}
				seenMountPaths[cleanPath] = true
			}
		}
	}
	return nil
}

// validatePodSpecEnv mirrors the JobSet CRD (v0.6.0+) map-list check on env.name.
func validatePodSpecEnv(contextPrefix string, podSpec *corev1.PodSpec) error {
	for _, c := range slices.Concat(podSpec.InitContainers, podSpec.Containers) {
		seenEnv := make(map[string]bool, len(c.Env))
		for _, e := range c.Env {
			if e.Name == "" {
				continue
			}
			if seenEnv[e.Name] {
				return fmt.Errorf("%s container %q defines duplicate environment variable %q. If you use --gke-custom-templates-path, remove or guard the duplicate in your template (or re-extract fresh defaults with '%s' and merge your customizations)", contextPrefix, c.Name, e.Name, TemplateExtractCmd)
			}
			seenEnv[e.Name] = true
		}
	}
	return nil
}

func validatePodFailurePolicy(contextPrefix string, pfp *batchv1.PodFailurePolicy, podSpec *corev1.PodSpec) error {
	if pfp == nil {
		return nil
	}
	restartPolicy := string(podSpec.RestartPolicy)
	if restartPolicy != "Never" {
		return fmt.Errorf("%s specifies podFailurePolicy with restartPolicy %q; only \"Never\" is supported when podFailurePolicy is specified", contextPrefix, restartPolicy)
	}
	known := make(map[string]bool, len(podSpec.InitContainers)+len(podSpec.Containers))
	for _, c := range slices.Concat(podSpec.InitContainers, podSpec.Containers) {
		known[c.Name] = true
	}
	for i, rule := range pfp.Rules {
		if err := validatePodFailureExitCodesRule(contextPrefix, i, rule.OnExitCodes, known); err != nil {
			return err
		}
	}
	return nil
}

func validatePodFailureExitCodesRule(contextPrefix string, idx int, req *batchv1.PodFailurePolicyOnExitCodesRequirement, known map[string]bool) error {
	if req == nil {
		return nil
	}
	if req.ContainerName != nil && !known[*req.ContainerName] {
		return fmt.Errorf("%s podFailurePolicy.rules[%d].onExitCodes.containerName %q does not match any container or initContainer in the pod template. --restart-on-exit-codes scopes its rules to the workload container(s), so a custom template must keep the %q name prefix, or drop --restart-on-exit-codes and define podFailurePolicy in the template instead", contextPrefix, idx, *req.ContainerName, "workload-container")
	}
	return nil
}

// ValidateJobSetManifest validates JobSet and Job resources in the manifest.
func ValidateJobSetManifest(manifestContent string) error {
	return ForEachWorkloadJobSpec(manifestContent, func(kind, jobName string, pfp *batchv1.PodFailurePolicy, tmpl *corev1.PodTemplateSpec) error {
		prefix := "invalid Job manifest:"
		if kind == "JobSet" {
			prefix = fmt.Sprintf("invalid JobSet manifest: replicatedJob %q", jobName)
		}
		if err := validatePodFailurePolicy(prefix, pfp, &tmpl.Spec); err != nil {
			return err
		}
		if kind == "JobSet" {
			if err := validatePodSpecEnv(prefix, &tmpl.Spec); err != nil {
				return err
			}
		}
		return validatePodSpecVolumes(prefix, &tmpl.Spec)
	})
}

// validateWorkloadTelemetryManifest validates that a rendered workload manifest properly injects the native
// telemetry collector sidecar without conflicting with GKE's managed webhook label.
func validateWorkloadTelemetryManifest(manifestContent, collectorImage, workloadName, hint string) error {
	if collectorImage == "" {
		return nil
	}
	return ForEachWorkloadObject(manifestContent, func(obj WorkloadManifestObject) error {
		prefix := "Job pod template"
		if obj.Kind == "JobSet" {
			prefix = fmt.Sprintf("replicatedJob %q", obj.JobName)
		}
		if err := ValidateNoManagedWebhookLabel(obj.Kind, hint, obj.ObjectMeta.Labels); err != nil {
			return err
		}
		return ValidatePodTelemetry(prefix, hint, workloadName, obj.Tmpl.Spec, obj.Tmpl.Labels)
	})
}

// RenderAndValidateWorkloadManifest executes tmplName with data, assembles additional manifests, and runs
// JobSet/Job, telemetry, and TPU slice contract validation.
func RenderAndValidateWorkloadManifest(customTemplatesPath, tmplName string, data JobSetTemplateData, opts ManifestOptions) (string, error) {
	tmpl, baseBlocks, err := LoadWorkloadTemplate(customTemplatesPath, tmplName)
	if err != nil {
		return "", err
	}
	data.SetBaseBlocks(baseBlocks)

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("failed to execute %s template: %w", tmplName, err)
	}
	manifest := AssembleManifest(buf.String(), opts.AdditionalManifests)
	if err := ValidateJobSetManifest(manifest); err != nil {
		return "", err
	}
	customHint := ""
	if customTemplatesPath != "" {
		customHint = fmt.Sprintf(workloadTemplateExtractHintFmt, tmplName)
	}
	if err := validateWorkloadTelemetryManifest(manifest, opts.TelemetryCollectorImage, opts.WorkloadName, customHint); err != nil {
		return "", err
	}
	if err := validateTPUSliceManifest(manifest, tpuSliceManifestContract{
		WorkloadLabelsYAML: opts.WorkloadLabels,
		PodLabelsYAML:      opts.PodLabels,
		TopologyAnnotYAML:  opts.TopologyAnnotation,
		SchedulerName:      opts.SchedulerName,
		DynamicTPUSlice:    opts.DynamicTPUSlice,
		CommPortEnabled:    data.TPUCommPortEnabled,
	}, customHint); err != nil {
		return "", err
	}
	return manifest, nil
}

// generateJobSetManifest generates the Kubernetes JobSet manifest for a generic Kubernetes workload.
func (o *Orchestrator) generateJobSetManifest(opts ManifestOptions, profile JobProfile) (string, error) {
	var coordHost string
	if opts.WorkloadName != "" {
		coordHost = fmt.Sprintf("%s-main-job-0-0.%s", opts.WorkloadName, opts.WorkloadName)
	}
	return o.generateWorkloadManifest(opts, profile, JobSetTemplate, coordHost, "")
}

// generateJobManifest generates a headless Service and batch/v1 Indexed Job manifest for single-slice workloads.
func (o *Orchestrator) generateJobManifest(opts ManifestOptions, profile JobProfile) (string, error) {
	if opts.NumSlices > 1 {
		return "", fmt.Errorf("multi-slice workloads (numSlices=%d) require JobSet and cannot be rendered with job.tmpl", opts.NumSlices)
	}
	var coordHost string
	if opts.WorkloadName != "" {
		coordHost = fmt.Sprintf("%s-0.%s", opts.WorkloadName, opts.WorkloadName)
	}
	return o.generateWorkloadManifest(opts, profile, JobTemplate, coordHost, opts.WorkloadName)
}

func (o *Orchestrator) generateWorkloadManifest(opts ManifestOptions, profile JobProfile, tmplName, coordinatorHost, subdomain string) (string, error) {
	opts.IsCPUMachine = opts.IsCPUMachine || profile.IsCPUMachine
	profile.IsCPUMachine = opts.IsCPUMachine
	opts.CPURequest = strings.TrimSpace(opts.CPURequest)
	opts.MemoryRequest = strings.TrimSpace(opts.MemoryRequest)

	resourcesString, isTPU, isGPU, err := o.resolveWorkloadResourcesYAML(&opts, profile, 16)
	if err != nil {
		return "", err
	}

	cmdSlice := WorkloadContainerCommand(opts.CommandToRun)
	opts.Env = WithCoordinatorEnv(coordinatorHost, opts.Env)
	data := o.prepareJobSetTemplateData(opts, cmdSlice, resourcesString, isTPU, isGPU)
	data.Subdomain = subdomain

	return RenderAndValidateWorkloadManifest(o.client.CustomTemplatesPath, tmplName, data, opts)
}

func (o *Orchestrator) resolveWorkloadResourcesYAML(opts *ManifestOptions, profile JobProfile, indent int) (string, bool, bool, error) {
	if opts.CPURequest != "" || opts.MemoryRequest != "" {
		if !opts.IsCPUMachine {
			return "", false, false, fmt.Errorf("--cpu and --memory are only supported for CPU workloads, not accelerator machine type %q", cmp.Or(opts.MachineType, opts.ComputeType))
		}
		opts.ComputeType = ""
		resourcesString, err := BuildFractionalCPUResources(opts.CPURequest, opts.MemoryRequest, indent)
		return resourcesString, false, false, err
	}
	cpuLimit, memoryLimit, gpuLimit, tpuLimit, err := o.calculateResourceLimits(*opts, profile)
	if err != nil {
		return "", false, false, fmt.Errorf("failed to calculate resource limits: %w", err)
	}
	if opts.ComputeType != "" && gpuLimit == "" && tpuLimit == "" {
		logging.Info("Suppressing nodeSelector label for deduced CPU machine %s", opts.ComputeType)
		opts.ComputeType = ""
	}
	resourcesString, err := BuildLimitResources(cpuLimit, memoryLimit, gpuLimit, o.client.resolveGPUResourceName(opts.ComputeType, opts.MachineType, profile), tpuLimit, indent)
	return resourcesString, tpuLimit != "", gpuLimit != "", err
}

func (o *Orchestrator) calculateResourceLimits(opts ManifestOptions, profile JobProfile) (cpu, mem, gpu, tpu string, err error) {
	if profile.IsCPUMachine {
		return calculateK8sCPUResourceLimit(profile), "", "", "", nil
	}
	cpuLim, memLim, gpuLim, tpuLim, err := o.client.calculateK8sMachineResourceLimits(opts, profile)
	if err != nil {
		return "", "", "", "", fmt.Errorf("cluster resolution failed for %s: %w", opts.ComputeType, err)
	}
	tpuLim, err = SplitParallelTPULimit(tpuLim, opts.ParallelContainers)
	if err != nil {
		return "", "", "", "", err
	}
	return cpuLim, memLim, gpuLim, tpuLim, nil
}

// prepareManifestOptions resolves scheduling, storage, pull-secret, and telemetry options for Kubernetes manifest rendering.
func (o *Orchestrator) prepareManifestOptions(job orchestrator.JobDefinition, fullImageName string, profile JobProfile) (ManifestOptions, error) {
	job.CPURequest = strings.TrimSpace(job.CPURequest)
	job.MemoryRequest = strings.TrimSpace(job.MemoryRequest)
	job.Topology = strings.ToLower(strings.TrimSpace(job.Topology))
	originalAccelType := job.ComputeType

	schedOpts := o.buildSchedulingOptions(job, profile, originalAccelType)

	telemetryImg, telemetryPort, err := o.client.resolveK8sTelemetryCollector(job, schedOpts.IsTPU)
	if err != nil {
		return ManifestOptions{}, err
	}

	if job.ImagePullSecrets, err = o.client.ResolveImagePullSecrets(job, activeK8sWorkloadImages(fullImageName, telemetryImg)); err != nil {
		return ManifestOptions{}, err
	}

	dynamicTPUSlice := o.client.isDynamicTPUSliceWorkload(job, schedOpts.IsTPU)
	schedulerName := resolveWorkloadSchedulerName(job.GKEScheduler, dynamicTPUSlice)

	opts := ManifestOptions{
		DynamicTPUSlice:               dynamicTPUSlice,
		OmitGKENodePool:               schedOpts.OmitGKENodePool,
		K8sPool:                       profile.K8sPool,
		WorkloadName:                  job.WorkloadName,
		FullImageName:                 fullImageName,
		CommandToRun:                  job.CommandToRun,
		ComputeType:                   job.ComputeType,
		MachineType:                   job.MachineType,
		CPURequest:                    job.CPURequest,
		MemoryRequest:                 job.MemoryRequest,
		IsCPUMachine:                  profile.IsCPUMachine,
		ProjectID:                     job.ProjectID,
		ClusterName:                   job.ClusterName,
		ClusterLocation:               job.ClusterLocation,
		KueueQueueName:                job.KueueQueueName,
		NumSlices:                     job.NumSlices,
		NodesPerSlice:                 job.NodesPerSlice,
		ParallelContainers:            1,
		MaxRestarts:                   job.MaxRestarts,
		TtlSecondsAfterFinished:       job.TtlSecondsAfterFinished,
		TerminationGracePeriodSeconds: job.TerminationGracePeriodSeconds,
		ServiceAccountName:            job.ServiceAccountName,
		SchedulerName:                 schedulerName,
		AwaitJobCompletion:            job.AwaitJobCompletion,
		PriorityClassName:             job.PriorityClassName,
		Topology:                      schedOpts.Topology,
		Verbose:                       job.Verbose,
		Env:                           job.Env,
		MLDiagnosticsEnabled:          job.MLDiagnosticsEnabled,
		TelemetryCollectorImage:       telemetryImg,
		TelemetryCollectorPort:        telemetryPort,
	}
	if opts.TelemetryCollectorImage != "" {
		opts.Env = WithTelemetryEnv(opts.Env)
	}

	if err := o.fillManifestStrings(&opts, schedOpts, job, profile); err != nil {
		return ManifestOptions{}, err
	}

	sm := o.client.NewStorageManager(nil)
	mountInfos, manifests, err := sm.ProcessMounts(job.RawMounts, job)
	if err != nil {
		return ManifestOptions{}, err
	}
	opts.AdditionalManifests = manifests
	AddVolumeOptions(&opts, mountInfos, nil, nil, nil)
	if opts.IsFractionalCPU() {
		WarnUnpairedCPUMemory(opts.CPURequest, opts.MemoryRequest)
	}

	podFailurePolicyStr, err := GeneratePodFailurePolicy(job.RestartOnExitCodes, WorkloadContainerNames(opts.ParallelContainers)...)
	if err != nil {
		return ManifestOptions{}, err
	}
	opts.PodFailurePolicy = IndentYAML(podFailurePolicyStr, 12)

	return opts, nil
}

func (o *Orchestrator) fillManifestStrings(opts *ManifestOptions, schedOpts SchedulingOptions, job orchestrator.JobDefinition, profile JobProfile) error {
	nodeSelectorStr, err := o.buildNodeSelector(schedOpts, job, profile)
	if err != nil {
		return err
	}
	opts.NodeSelector = nodeSelectorStr

	affinityStr, err := BuildAffinityYAML(schedOpts)
	if err != nil {
		return err
	}
	opts.Affinity = affinityStr

	if imagePullSecretsStr := GenerateImagePullSecrets(job.ImagePullSecrets); imagePullSecretsStr != "" {
		opts.ImagePullSecrets = IndentYAML(imagePullSecretsStr, 16)
	}

	workloadLabelsStr, err := o.client.buildTPUSliceWorkloadLabels(job, schedOpts.IsTPU)
	if err != nil {
		return err
	}
	podLabelsStr, err := o.client.buildTPUSlicePodLabels(job, schedOpts, profile)
	if err != nil {
		return err
	}
	opts.WorkloadLabels = workloadLabelsStr
	opts.PodLabels = podLabelsStr

	opts.TopologyAnnotation = o.buildTopologyAnnotation(*opts)

	tolerationsStr, err := o.resolveTolerationsForWorkload(job, profile, schedOpts.IsTPU, 16)
	if err != nil {
		return err
	}
	opts.Tolerations = tolerationsStr

	return nil
}

func (o *Orchestrator) resolveExclusiveTopologyAnnotation(opts ManifestOptions, isTPU bool) string {
	if opts.IsFractionalCPU() || opts.DynamicTPUSlice {
		return ""
	}
	if opts.NodesPerSlice <= 1 {
		return "alpha.jobset.sigs.k8s.io/exclusive-topology: kubernetes.io/hostname"
	}
	if o.client.labelScheme() == SchemeTPUSlice && isTPU {
		return "alpha.jobset.sigs.k8s.io/exclusive-topology: " + tpuSliceNameLabel
	}
	if !opts.OmitGKENodePool && o.hasGKENodePoolLabel(opts.MachineType, opts.K8sPool) {
		return "alpha.jobset.sigs.k8s.io/exclusive-topology: " + GKENodePoolLabel
	}
	return ""
}

func (o *Orchestrator) prepareJobSetTemplateData(opts ManifestOptions, command []string, resourcesYAML string, isTPU, isGPU bool) JobSetTemplateData {
	exclusiveTopology := o.resolveExclusiveTopologyAnnotation(opts, isTPU)
	names := WorkloadContainerNames(opts.ParallelContainers)
	containers := make([]ContainerData, len(names))
	for i, name := range names {
		containers[i] = ContainerData{
			Name:          name,
			ResourcesYAML: resourcesYAML,
		}
	}
	return JobSetTemplateData{
		WorkloadName:                  opts.WorkloadName,
		Namespace:                     o.client.Namespace,
		ClusterName:                   opts.ClusterName,
		Containers:                    containers,
		ProjectID:                     opts.ProjectID,
		KueueQueueName:                opts.KueueQueueName,
		TtlSecondsAfterFinished:       opts.TtlSecondsAfterFinished,
		TerminationGracePeriodSeconds: opts.TerminationGracePeriodSeconds,
		MaxRestarts:                   opts.MaxRestarts,
		NumSlices:                     opts.NumSlices,
		NodesPerSlice:                 opts.NodesPerSlice,
		CommandToRun:                  opts.CommandToRun,
		ResourcesString:               resourcesYAML,
		FullImageName:                 opts.FullImageName,
		Command:                       command,
		ResourcesYAML:                 resourcesYAML,
		AcceleratorTypeLabel:          GenerateGKENodeSelectorLabel(opts.ComputeType),
		NodeSelector:                  opts.NodeSelector,
		Affinity:                      opts.Affinity,
		PodFailurePolicy:              opts.PodFailurePolicy,
		ImagePullSecrets:              opts.ImagePullSecrets,
		ServiceAccountName:            opts.ServiceAccountName,
		WorkloadLabels:                opts.WorkloadLabels,
		PodLabels:                     opts.PodLabels,
		TopologyAnnotation:            opts.TopologyAnnotation,
		SchedulerName:                 opts.SchedulerName,
		Tolerations:                   opts.Tolerations,
		PriorityClassName:             opts.PriorityClassName,
		VolumesYAML:                   opts.VolumesYAML,
		VolumeMountsYAML:              opts.VolumeMountsYAML,
		GCSFuseEnabled:                opts.GCSFuseEnabled,
		HostNetworkEnabled:            isTPU || isGPU,
		ExclusiveTopologyAnnotation:   exclusiveTopology,
		Verbose:                       opts.Verbose,
		Env:                           SortedEnvVars(opts.Env),
		IsTPU:                         isTPU,
		TPUCommPortEnabled:            o.client.shouldEnableTPUCommPort(isTPU, false),
		IsGPU:                         isGPU,
		MLDiagnosticsEnabled:          opts.MLDiagnosticsEnabled,
		TelemetryCollectorImage:       opts.TelemetryCollectorImage,
		TelemetryCollectorPort:        EffectiveTelemetryPort(opts.TelemetryCollectorImage, opts.TelemetryCollectorPort),
	}
}

func activeK8sWorkloadImages(fullImageName, telemetryImage string) []string {
	var images []string
	for _, img := range []string{fullImageName, telemetryImage} {
		if img != "" && !slices.Contains(images, img) {
			images = append(images, img)
		}
	}
	return images
}
