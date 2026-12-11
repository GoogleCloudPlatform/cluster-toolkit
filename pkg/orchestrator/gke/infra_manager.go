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
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// checkpointConfigurationGVR defines the GroupVersionResource for GKE CheckpointConfiguration resources.
var checkpointConfigurationGVR = schema.GroupVersionResource{
	Group:    "checkpointing.gke.io",
	Version:  "v1",
	Resource: "checkpointconfigurations",
}

// ValidateClusterState runs all cluster-specific validations to fail early on invalid state.
func (g *GKEOrchestrator) ValidateClusterState(job *orchestrator.JobDefinition) error {
	validators := []func() error{
		func() error {
			return g.client.ValidateTargetNamespaceExists(job.ClusterName, job.ClusterLocation, job.ProjectID)
		},
		func() error {
			return g.resolveClusterAddons(job, false)
		},
	}

	if job.PriorityClassName != "" {
		validators = append(validators, func() error {
			return g.validatePriorityClassForMode(job.PriorityClassName)
		})
	}

	for _, validate := range validators {
		if err := validate(); err != nil {
			return err
		}
	}
	return nil
}

// resolveClusterAddons resolves JobSet and Kueue add-ons once per submission via k8s.Client,
// interleaving GKE-only dynamic-slicing preflight and default ResourceFlavor/ClusterQueue creation.
func (g *GKEOrchestrator) resolveClusterAddons(job *orchestrator.JobDefinition, dryRun bool) error {
	if g.client.Addons.Resolved {
		return nil
	}
	if g.mode == orchestrator.TypeK8s {
		return g.client.ResolveClusterAddons(job, dryRun, k8s.AddonPolicy{})
	}
	policy := k8s.AddonPolicy{
		AutoInstallNonInteractive: true,
		UpgradeOutdatedKueue:      true,
	}
	decision, err := g.client.PlanClusterAddons(job, dryRun, policy)
	if err != nil {
		return err
	}
	if !decision.HasActions() {
		if err := g.client.VerifyDeferredKueueWebhook(decision, dryRun); err != nil {
			return err
		}
		g.client.Addons = decision.Plan
		return nil
	}
	return g.executeGKEAddonActions(job.ClusterName, decision)
}

func (g *GKEOrchestrator) executeGKEAddonActions(clusterName string, decision k8s.AddonDecision) error {
	if decision.InstallKueue || decision.UpgradeKueue {
		if err := g.checkDynamicSlicingBlocksKueue(clusterName); err != nil {
			return err
		}
	}
	if err := g.client.PreflightAddonMutations(decision); err != nil {
		return err
	}
	plan := decision.Plan
	if decision.UpgradeKueue {
		err := g.client.UpgradeKueue(decision)
		g.resetOwnedClusterAPICaches()
		if err != nil {
			return err
		}
		if err := g.installKueueResources(k8s.DefaultClusterQueue, k8s.DefaultLocalQueue); err != nil {
			return err
		}
	}
	if decision.InstallKueue {
		if err := g.client.InstallKueue(k8s.DefaultKueueVersion); err != nil {
			return err
		}
		if err := g.installKueueResources(k8s.DefaultClusterQueue, k8s.DefaultLocalQueue); err != nil {
			return err
		}
		plan.KueueEnabled = true
	}
	if decision.InstallJobSet {
		if err := g.client.InstallJobSet(); err != nil {
			return err
		}
		plan.JobSetEnabled = true
	}
	g.client.Addons = plan
	return nil
}

func (g *GKEOrchestrator) hasGKENodePoolLabel(machineType string, pool *k8s.PoolCapacity) bool {
	if g.mode != orchestrator.TypeK8s {
		return true
	}
	if g.client.LabelScheme() != k8s.SchemeGKE {
		return false
	}
	if g.client.Inventory == nil || g.client.Inventory.ExplicitMode || len(g.client.Inventory.Pools) == 0 {
		return true
	}
	if pool != nil {
		return pool.NodePoolName != ""
	}
	if matched, ok := g.client.FindK8sPoolForRequest("", machineType); ok {
		return matched.NodePoolName != ""
	}
	for _, p := range g.client.Inventory.Pools {
		if p.NodePoolName != "" {
			return true
		}
	}
	return false
}

func (g *GKEOrchestrator) validateGKETier3Flags(job *orchestrator.JobDefinition, warnRestarts bool) error {
	if !g.client.JobSetEnabled() && (job.IsPathwaysJob || strings.TrimSpace(job.Pathways.RunSPSWorkload) != "") {
		return fmt.Errorf("Pathways workloads (--pathways / --pathways-run-sps-workload) require JobSet, which is not installed or is disabled on this cluster; ask your cluster administrator to install JobSet (or unset %s if set)", k8s.DisableJobSetEnvVar) //nolint:staticcheck // Pathways is a proper noun
	}
	return g.client.ValidateTier3FlagsWithWarn(job, warnRestarts)
}

// validateTier3Workload enforces Tier-3 flag compatibility and the GKE multi-host co-scheduling guard
// when JobSet is absent/disabled. SchemeTPUSlice static slice validation runs earlier inside
// resolveK8sTPURequirements so missing or unready slices report before topology checks.
func (g *GKEOrchestrator) validateTier3Workload(job *orchestrator.JobDefinition, isTPU bool) error {
	if err := g.validateGKETier3Flags(job, false); err != nil {
		return err
	}
	if g.client.JobSetEnabled() || !isTPU {
		return nil
	}
	if g.mode != orchestrator.TypeK8s || g.client.LabelScheme() == k8s.SchemeGKE {
		pinnedPool := strings.TrimSpace(job.NodeConstraint[k8s.GKENodePoolLabel])
		if job.NodesPerSlice > 1 && (pinnedPool == "" || strings.Contains(pinnedPool, "|")) {
			return fmt.Errorf("multi-host TPU workloads (nodes_per_slice=%d) without JobSet on GKE cannot guarantee intra-node-pool pod co-scheduling and may split pods across TPU node pools; install/enable JobSet (or unset %s if set), or pin a single TPU node pool via --node-constraint %s=<node-pool>",
				job.NodesPerSlice, k8s.DisableJobSetEnvVar, k8s.GKENodePoolLabel)
		}
	}
	return nil
}

// Initialize records the project and loads platform cluster metadata, returning the resolved cluster location.
func (g *GKEOrchestrator) Initialize(clusterName, location, projectID string) (string, error) {
	g.projectID = projectID
	if g.mode == orchestrator.TypeK8s {
		return location, nil
	}
	return g.initializeGKECluster(clusterName, location)
}

// initializeGKECluster fetches GKE cluster metadata and resolves the cluster location,
// handling regional fallback if necessary.
func (g *GKEOrchestrator) initializeGKECluster(clusterName, location string) (string, error) {
	logging.Info("Fetching GKE cluster metadata for '%s'...", clusterName)
	rawDesc, resolvedLocation, err := g.describeGKECluster(clusterName, location, g.projectID)
	if err != nil {
		return "", err
	}

	var clusterDesc gkeCluster
	if err := json.Unmarshal(rawDesc, &clusterDesc); err != nil {
		return "", fmt.Errorf("failed to parse GKE cluster description: %w", err)
	}

	g.clusterZones = clusterDesc.Locations
	g.clusterDesc = clusterDesc

	g.napEnabled = clusterDesc.Autoscaling.EnableNodeAutoprovisioning
	g.napLimits = parseNAPLimits(clusterDesc.Autoscaling)

	return resolvedLocation, nil
}

func (g *GKEOrchestrator) verifyCheckpointConfigurationCR(job *orchestrator.JobDefinition, docRemediationMsg string) error {
	client, err := g.client.GetDynamicClient()
	if err != nil {
		return fmt.Errorf("failed to initialize dynamic client to verify CheckpointConfiguration: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	checkpointConfigList, err := client.Resource(checkpointConfigurationGVR).List(ctx, metav1.ListOptions{Limit: 1})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("the CheckpointConfiguration CustomResourceDefinition (CRD) is not registered on the cluster. %s: %w", docRemediationMsg, err)
		}
		if k8s.IsForbiddenError(err) {
			logging.Warn("Insufficient RBAC permissions to verify CheckpointConfiguration resources (403 Forbidden). Assuming CheckpointConfiguration is configured in shared cluster and proceeding with job submission.")
			return nil
		}
		return fmt.Errorf("failed to verify CheckpointConfiguration resource: %w", err)
	}
	if len(checkpointConfigList.Items) == 0 {
		return fmt.Errorf("Multi-Tier Checkpointing (MTC) requires a CheckpointConfiguration resource to be deployed on the cluster. With Cluster Toolkit, set checkpoint_configuration on the kubectl-apply module. %s", docRemediationMsg)
	}

	return g.validateCheckpointConfigurationCompatibility(client, &checkpointConfigList.Items[0], job)
}

// mtcCandidateNodePools returns the node pools pinned with --node-constraint cloud.google.com/gke-nodepool,
// or else the non-system node pools with the job's machine type.
func (g *GKEOrchestrator) mtcCandidateNodePools(nodePoolConstraint, machineType string) []*gkeJobNodePool {
	var pinned []string
	if nodePoolConstraint != "" {
		for _, name := range strings.Split(nodePoolConstraint, "|") {
			pinned = append(pinned, strings.TrimSpace(name))
		}
	}
	var pools []*gkeJobNodePool
	for i := range g.clusterDesc.NodePools {
		np := &g.clusterDesc.NodePools[i]
		match := slices.Contains(pinned, np.Name)
		if len(pinned) == 0 {
			match = machineType != "" && !isSystemPool(*np) && strings.EqualFold(np.Config.MachineType, machineType)
		}
		if match {
			pools = append(pools, np)
		}
	}
	return pools
}

// hasAccelerators reports whether the node pool or machine type has accelerators attached.
func (g *GKEOrchestrator) hasAccelerators(np *gkeJobNodePool, machineType, location string) bool {
	if np != nil && len(np.Config.Accelerators) > 0 {
		return true
	}
	if machineType == "" {
		return false
	}
	cap, err := g.FetchMachineCapabilities(machineType, location)
	return err == nil && len(cap.Accelerators) > 0
}

func tolerationMatchesTaint(tol map[string]interface{}, taint gkeTaint) bool {
	effect, _ := tol["effect"].(string)
	if effect != "" && effect != taint.Effect {
		return false
	}
	op, _ := tol["operator"].(string)
	key, _ := tol["key"].(string)
	val, _ := tol["value"].(string)

	switch op {
	case "Exists":
		return key == "" || key == taint.Key
	case "", "Equal":
		return key == taint.Key && val == taint.Value
	default:
		return false
	}
}

func tolerationsCoverTaint(rawTolerations []interface{}, taint gkeTaint) bool {
	for _, item := range rawTolerations {
		if tol, ok := item.(map[string]interface{}); ok && tolerationMatchesTaint(tol, taint) {
			return true
		}
	}
	return false
}

func nodeSelectorMatchesPool(crName string, nodeSelector map[string]string, np *gkeJobNodePool) error {
	if want := nodeSelector[nodePoolLabel]; want != "" && want != np.Name {
		return fmt.Errorf("CheckpointConfiguration %q targets %s=%q in spec.nodeSelector, which does not match the job's node pool %q; the multitier-driver DaemonSet will not run on the job's nodes", crName, nodePoolLabel, want, np.Name)
	}
	for k, v := range nodeSelector {
		if actual, ok := np.Config.Labels[k]; ok && actual != v {
			return fmt.Errorf("CheckpointConfiguration %q targets %s=%q in spec.nodeSelector, which does not match label %s=%q on node pool %q; the multitier-driver DaemonSet will not run on the job's nodes", crName, k, v, k, actual, np.Name)
		}
	}
	return nil
}

// checkpointConfigCoversPool returns an error if the CheckpointConfiguration's nodeSelector or
// tolerations keep the multitier driver off the node pool (np is nil when no pool is known).
func (g *GKEOrchestrator) checkpointConfigCoversPool(crName string, nodeSelector map[string]string, tolerations []interface{}, np *gkeJobNodePool, machineType, location string) error {
	var taints []gkeTaint
	if np != nil {
		machineType = np.Config.MachineType
		if err := nodeSelectorMatchesPool(crName, nodeSelector, np); err != nil {
			return err
		}
		for _, t := range np.Config.Taints {
			effect := normalizeGKETaintEffect(t.Effect)
			if effect == corev1.TaintEffectNoSchedule || effect == corev1.TaintEffectNoExecute {
				t.Effect = string(effect)
				taints = append(taints, t)
			}
		}
	}
	// GKE taints accelerator nodes without listing the taint in the node pool config;
	// as elsewhere in gcluster, a non-TPU machine with accelerators is a GPU machine.
	if config.IsTPU(machineType) {
		taints = append(taints, gkeTaint{Key: "google.com/tpu", Value: "present", Effect: "NoSchedule"})
	} else if g.hasAccelerators(np, machineType, location) {
		taints = append(taints, gkeTaint{Key: "nvidia.com/gpu", Value: "present", Effect: "NoSchedule"})
	}
	for _, t := range taints {
		if !tolerationsCoverTaint(tolerations, t) {
			return fmt.Errorf("CheckpointConfiguration %q is missing a toleration for taint \"%s=%s:%s\" on the target nodes; the multitier-driver DaemonSet will not schedule on those nodes. Add a matching toleration to your CheckpointConfiguration (e.g. under checkpoint_configuration.tolerations in your blueprint) and redeploy", crName, t.Key, t.Value, t.Effect)
		}
	}
	return nil
}

// coveredCheckpointPools returns the candidate pools the CheckpointConfiguration covers. When it covers
// none, the error is from the pool its nodeSelector targets, so it names the missing toleration or label.
func (g *GKEOrchestrator) coveredCheckpointPools(crName string, nodeSelector map[string]string, tolerations []interface{}, pools []*gkeJobNodePool, location string) ([]*gkeJobNodePool, error) {
	var covered []*gkeJobNodePool
	var bestErr error
	for _, np := range pools {
		err := g.checkpointConfigCoversPool(crName, nodeSelector, tolerations, np, np.Config.MachineType, location)
		if err == nil {
			covered = append(covered, np)
		} else if bestErr == nil || nodeSelectorMatchesPool(crName, nodeSelector, np) == nil {
			bestErr = err
		}
	}
	if len(pools) > 0 && len(covered) == 0 {
		return nil, bestErr
	}
	return covered, nil
}

func (g *GKEOrchestrator) validateCheckpointConfigurationCompatibility(client dynamic.Interface, cr *unstructured.Unstructured, job *orchestrator.JobDefinition) error {
	crName := cr.GetName()
	machineType := job.MachineType
	nodeSelector, _, _ := unstructured.NestedStringMap(cr.Object, "spec", "nodeSelector")
	tolerations, _, _ := unstructured.NestedSlice(cr.Object, "spec", "tolerations")

	if instType := nodeSelector["node.kubernetes.io/instance-type"]; instType != "" && machineType != "" && !strings.EqualFold(instType, machineType) {
		return fmt.Errorf("CheckpointConfiguration %q targets node.kubernetes.io/instance-type=%q in spec.nodeSelector, which does not match the job's machine type %q; the multitier-driver DaemonSet will not run on the job's nodes. Update checkpoint_configuration.node_selector in your blueprint and redeploy", crName, instType, machineType)
	}

	// The job can land on any candidate pool, so one pool the driver covers is enough.
	pools := g.mtcCandidateNodePools(job.NodeConstraint[nodePoolLabel], machineType)
	if len(pools) == 0 {
		if err := g.checkpointConfigCoversPool(crName, nodeSelector, tolerations, nil, machineType, job.ClusterLocation); err != nil {
			return err
		}
	}
	coveredPools, err := g.coveredCheckpointPools(crName, nodeSelector, tolerations, pools, job.ClusterLocation)
	if err != nil {
		return err
	}

	uid := string(cr.GetUID())
	if uid == "" {
		return nil
	}
	canScaleFromZero := g.napEnabled || slices.ContainsFunc(coveredPools, func(np *gkeJobNodePool) bool {
		return np.Autoscaling.Enabled && np.Autoscaling.MinNodeCount == 0
	})
	return waitForMTCDaemonSetReady(client, g.client.KubeContext, crName, uid, canScaleFromZero)
}

var (
	mtcDaemonSetPollInterval = 5 * time.Second
	mtcDaemonSetPollTimeout  = 2 * time.Minute
)

// mtcDaemonSetNotReady returns why the multitier driver DaemonSet is not ready, or nil if it is.
func mtcDaemonSetNotReady(ds *unstructured.Unstructured, kubeContext, crName string, canScaleFromZero bool) error {
	gen, _, _ := unstructured.NestedInt64(ds.Object, "metadata", "generation")
	obsGen, _, _ := unstructured.NestedInt64(ds.Object, "status", "observedGeneration")
	desired, _, _ := unstructured.NestedInt64(ds.Object, "status", "desiredNumberScheduled")
	ready, _, _ := unstructured.NestedInt64(ds.Object, "status", "numberReady")
	updated, _, _ := unstructured.NestedInt64(ds.Object, "status", "updatedNumberScheduled")
	describeCmd := k8s.KubectlCommandLine(kubeContext, "describe", "pods", "-n", mtcDriverNamespace)
	switch {
	case obsGen < gen: // Also true while the status is not populated yet.
		return fmt.Errorf("the MTC CSI driver DaemonSet %s/%s is still reconciling generation %d (observedGeneration=%d)", mtcDriverNamespace, ds.GetName(), gen, obsGen)
	case desired == 0 && canScaleFromZero:
		return nil
	case desired == 0:
		return fmt.Errorf("the MTC CSI driver DaemonSet %s/%s has 0 desired pods (desiredNumberScheduled=0); verify that CheckpointConfiguration %q nodeSelector and tolerations match your target nodes", mtcDriverNamespace, ds.GetName(), crName)
	case updated < desired:
		return fmt.Errorf("the MTC CSI driver DaemonSet %s/%s has only %d of %d pods updated to the latest version; wait for the rollout to finish or check '%s'", mtcDriverNamespace, ds.GetName(), updated, desired, describeCmd)
	case ready < desired:
		return fmt.Errorf("the MTC CSI driver DaemonSet %s/%s has %d of %d pods ready; wait for the driver pods to become Ready or check '%s' (common causes: missing bucket IAM permissions or disabled Hierarchical Namespace on the checkpoint bucket)", mtcDriverNamespace, ds.GetName(), ready, desired, describeCmd)
	}
	return nil
}

// waitForMTCDaemonSetReady polls until all multitier driver pods are ready. As in the other
// gcluster wait loops, a 403 skips the check and any other error is retried until the deadline.
func waitForMTCDaemonSetReady(client dynamic.Interface, kubeContext, crName, uid string, canScaleFromZero bool) error {
	dsName := "multitier-driver-" + uid
	dsClient := client.Resource(k8s.DaemonsetGVR).Namespace(mtcDriverNamespace)
	deadline := time.Now().Add(mtcDaemonSetPollTimeout)
	loggedWait := false
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		ds, err := dsClient.Get(ctx, dsName, metav1.GetOptions{})
		cancel()

		var lastErr error
		switch {
		case k8s.IsForbiddenError(err):
			logging.Warn("Insufficient RBAC permissions to verify MTC driver DaemonSet %s/%s (403 Forbidden). Proceeding with job submission.", mtcDriverNamespace, dsName)
			return nil
		case apierrors.IsNotFound(err):
			lastErr = fmt.Errorf("the MTC CSI driver DaemonSet %q was not found in namespace %q for CheckpointConfiguration %q (uid %s); verify that the HighScaleCheckpointing controller is healthy (`%s`)", dsName, mtcDriverNamespace, crName, uid, k8s.KubectlCommandLine(kubeContext, "get", "daemonset", "-n", mtcDriverNamespace))
		case err != nil:
			lastErr = fmt.Errorf("failed to verify MTC driver DaemonSet %s/%s: %w", mtcDriverNamespace, dsName, err)
		default:
			if lastErr = mtcDaemonSetNotReady(ds, kubeContext, crName, canScaleFromZero); lastErr == nil {
				return nil
			}
		}

		if time.Now().Add(mtcDaemonSetPollInterval).After(deadline) {
			return lastErr
		}
		if !loggedWait {
			logging.Info("Waiting up to %s for MTC driver DaemonSet %s/%s to become ready...", mtcDaemonSetPollTimeout, mtcDriverNamespace, dsName)
			loggedWait = true
		}
		time.Sleep(mtcDaemonSetPollInterval)
	}
}

// The GKE-managed MTC driver runs as this Kubernetes service account.
const (
	mtcDriverNamespace = "gke-managed-checkpointing"
	mtcDriverKSA       = "gke-checkpointing-multitier-node"
	// gcpServiceAccountAnnotation makes GKE authenticate a Kubernetes service
	// account as the annotated Google service account.
	gcpServiceAccountAnnotation = "iam.gke.io/gcp-service-account"
)

// legacyMTCDriverGSA returns the GCP service account that older gcluster
// versions annotated on the MTC driver's Kubernetes service account, or "" if
// the annotation is absent or cannot be read.
func (g *GKEOrchestrator) legacyMTCDriverGSA() string {
	client, err := g.client.GetDynamicClient()
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ksa, err := client.Resource(k8s.ServiceAccountGVR).Namespace(mtcDriverNamespace).Get(ctx, mtcDriverKSA, metav1.GetOptions{})
	if err != nil {
		return ""
	}
	return ksa.GetAnnotations()[gcpServiceAccountAnnotation]
}

// validateMTCJobFlags checks the MTC flags; SubmitJob runs it before any cluster call.
func (g *GKEOrchestrator) validateMTCJobFlags(job *orchestrator.JobDefinition) error {
	if !job.GKEMTCEnabled {
		if job.GKEMTCRamdiskDirectory != "" {
			return fmt.Errorf("--gke-mtc-ramdisk-dir requires --gke-mtc-enabled")
		}
		return nil
	}
	if strings.TrimSpace(job.GKEMTCRamdiskDirectory) == "" {
		return fmt.Errorf("ramdisk directory path (--gke-mtc-ramdisk-dir) cannot be empty when Multi-Tier Checkpointing (MTC) is enabled (e.g. --gke-mtc-ramdisk-dir=/tmp/mtc_checkpoints)")
	}
	sm := g.newStorageManager()
	return sm.ValidateRamdiskDir(job.GKEMTCRamdiskDirectory, job.RawMounts, job.IsPathwaysJob, job.Pathways.ColocatedPythonSidecarImage != "")
}

func (g *GKEOrchestrator) validateMTCConfig(job *orchestrator.JobDefinition) error {
	if job == nil || !job.GKEMTCEnabled {
		return nil
	}

	mtcDocURL := "https://cloud.google.com/kubernetes-engine/docs/how-to/machine-learning/training/multi-tier-checkpointing"
	docRemediationMsg := fmt.Sprintf("Please follow the official GKE documentation to enable this feature on your cluster: %s", mtcDocURL)

	if g.clusterDesc.AddonsConfig == nil || g.clusterDesc.AddonsConfig.HighScaleCheckpointingConfig == nil || !g.clusterDesc.AddonsConfig.HighScaleCheckpointingConfig.Enabled {
		return fmt.Errorf("Multi-Tier Checkpointing (MTC) requires the HighScaleCheckpointing addon to be enabled on the target GKE cluster. With Cluster Toolkit, set enable_multi_tier_checkpointing: true (and enable_gcsfuse_csi: true) on the gke-cluster module. %s", docRemediationMsg)
	}

	if job.DryRunManifest != "" {
		return nil
	}

	if err := g.verifyCheckpointConfigurationCR(job, docRemediationMsg); err != nil {
		return err
	}
	if gsa := g.legacyMTCDriverGSA(); gsa != "" {
		logging.Warn("The MTC driver service account %s/%s still has the %s=%s annotation added by older gcluster versions. It overrides the direct Workload Identity grant (mtc_service_account_member), so checkpoint bucket mounts may fail with PermissionDenied. See \"Migrating from earlier gcluster versions\" in docs/gke-advanced-features.md.", mtcDriverNamespace, mtcDriverKSA, gcpServiceAccountAnnotation, gsa)
	}
	return nil
}
