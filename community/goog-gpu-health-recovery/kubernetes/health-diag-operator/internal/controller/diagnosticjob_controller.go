/*
Copyright 2026 Google LLC.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	accelhealthv1alpha1 "community/goog-gpu-health-recovery/kubernetes/apis/accelhealth/v1alpha1"
	"community/goog-gpu-health-recovery/kubernetes/health-diag-operator/internal/sidecar"
)

const (
	LabelDiagnosticJob          = "accelhealth.google.com/diagnostic-job"
	LabelDiagnostic             = "accelhealth.google.com/diagnostic"
	AnnotationSpecHash          = "accelhealth.google.com/spec-hash"
	AnnotationRecoveryPerformed = sidecar.AnnotationRecoveryPerformed

	DefaultDiagNamespace = "accelhealth-system"

	PassiveSidecarContainerName = "accelhealth-sidecar"
	PassiveSharedVolumeName     = "accelhealth-shared"
)

// DiagnosticJobReconciler reconciles DiagnosticJob and Diagnostic objects,
// assembling and scheduling DaemonSets for Passive jobs.
type DiagnosticJobReconciler struct {
	client.Client
	Scheme              *runtime.Scheme
	DiagNamespace       string
	PassiveSidecarImage string
}

// BuildCacheOptions returns scoped controller-runtime cache.Options that:
// 1. Restricts DaemonSet informers to diagNamespace and objects labeled with LabelDiagnosticJob.
// 2. Strips ManagedFields, Spec (except Taints), and Status (except NodeInfo.BootID) from cached Node
// objects to minimize memory footprint.
func BuildCacheOptions(diagNamespace string) (cache.Options, error) {
	if diagNamespace == "" {
		diagNamespace = DefaultDiagNamespace
	}
	// Build a selector that matches only resources managed by a DiagnosticJob.
	req, err := labels.NewRequirement(LabelDiagnosticJob, selection.Exists, nil)
	if err != nil {
		return cache.Options{}, err
	}
	managedSelector := labels.NewSelector().Add(*req)
	scopedByObj := cache.ByObject{
		Namespaces: map[string]cache.Config{
			diagNamespace: {},
		},
		Label: managedSelector,
	}
	return cache.Options{
		ByObject: map[client.Object]cache.ByObject{
			// Only cache controller-managed DaemonSets in diagNamespace.
			&appsv1.DaemonSet{}: scopedByObj,
			// Retain only Node metadata (name, UID, labels, annotations), Spec.Taints, and
			// Status.NodeInfo.BootID for target selector matching, recovery-state tracking, and quarantine.
			&corev1.Node{}: {
				Transform: func(obj any) (any, error) {
					node, ok := obj.(*corev1.Node)
					if !ok {
						return obj, nil
					}
					node.ManagedFields = nil
					node.Spec = corev1.NodeSpec{
						Taints: node.Spec.Taints,
					}
					node.Status = corev1.NodeStatus{
						NodeInfo: corev1.NodeSystemInfo{
							BootID: node.Status.NodeInfo.BootID,
						},
					}
					return node, nil
				},
			},
		},
	}, nil
}

// Reconcile reads DiagnosticJob and referenced Diagnostic CRs, schedules the corresponding
// Kubernetes DaemonSets (Passive), and updates status/reports.
//
//gocyclo:ignore
func (r *DiagnosticJobReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// 1. Fetch the DiagnosticJob and ignore deleted or deleting objects (owned DaemonSets are garbage-collected via OwnerReferences).
	var djob accelhealthv1alpha1.DiagnosticJob
	if err := r.Get(ctx, req.NamespacedName, &djob); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if !djob.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	ns := r.DiagNamespace
	if ns == "" {
		ns = DefaultDiagNamespace
	}

	// 2. Ignore unsupported job types other than Passive, cleaning up any previously created DaemonSets.
	// TODO: Remove once all DiagnosticJob types are supported.
	if djob.Spec.Type != accelhealthv1alpha1.DiagnosticJobTypePassive {
		if err := r.cleanupUnsupportedJobWorkloads(ctx, ns, &djob); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	originalStatus := djob.Status.DeepCopy()

	// 3. Resolve all Diagnostic CRs referenced by name or label selector in DiagnosticJob.Spec.Diagnostics.
	resolvedDiags, err := r.resolveDiagnostics(ctx, &djob)
	if err != nil {
		logger.Error(err, "failed to resolve referenced Diagnostics", "diagnosticJob", djob.Name)
		r.recordResolutionFailure(ctx, &djob, originalStatus, "DiagnosticResolutionFailed", err)
		return ctrl.Result{}, err
	}

	// 4. Resolve target cluster Nodes matching DiagnosticJob.Spec.Target.LabelSelector.
	targetNodes, err := r.resolveTargetNodes(ctx, &djob)
	if err != nil {
		logger.Error(err, "failed to resolve target nodes", "diagnosticJob", djob.Name)
		r.recordResolutionFailure(ctx, &djob, originalStatus, "TargetResolutionFailed", err)
		return ctrl.Result{}, err
	}

	totalTargets := int32(len(targetNodes))

	// 5. Clean up orphaned child DaemonSets whose Diagnostic was removed from Spec.Diagnostics.
	activeDiagLabels := make(map[string]bool, len(resolvedDiags))
	for _, diag := range resolvedDiags {
		if diag.Spec.Template != nil {
			activeDiagLabels[truncateName(diag.Name)] = true
		}
	}
	if err := r.cleanupOrphanedDiagnosticWorkloads(ctx, ns, &djob, activeDiagLabels); err != nil {
		return ctrl.Result{}, err
	}

	// 6. Reconcile per-node DiagnosticReport CRs and index current reports by node name.
	var errs []error
	hasConflict := false
	reportsByNode := make(map[string]*accelhealthv1alpha1.DiagnosticReport, len(targetNodes))
	for i := range targetNodes {
		node := &targetNodes[i]
		report, repErr := r.reconcileNodeDiagnosticReport(ctx, node)
		if report != nil {
			reportsByNode[node.Name] = report
		}
		if repErr != nil {
			if apierrors.IsConflict(repErr) {
				hasConflict = true
			} else {
				logger.Error(repErr, "failed to reconcile node DiagnosticReport", "node", node.Name)
				errs = append(errs, repErr)
			}
		}
	}

	// 7. Generate/update DaemonSets according to DiagnosticJob spec and aggregate summary counts.
	var summaries []accelhealthv1alpha1.DiagnosticSummary
	for i := range resolvedDiags {
		diag := &resolvedDiags[i]
		summary := accelhealthv1alpha1.DiagnosticSummary{
			Name: diag.Name,
		}

		// Ignore Diagnostics that do not define a workload Pod template.
		if diag.Spec.Template == nil {
			summaries = append(summaries, summary)
			continue
		}

		// Ensure the Passive DaemonSet matches the desired Diagnostic and target selector.
		if err := r.ensurePassiveDaemonSet(ctx, ns, &djob, diag); err != nil {
			return ctrl.Result{}, err
		}

		// Aggregate Passed, Failed, and Incomplete counts across matched target nodes from their DiagnosticReports.
		for _, node := range targetNodes {
			report := reportsByNode[node.Name]
			if report == nil {
				summary.Incomplete++
				continue
			}
			var matched *accelhealthv1alpha1.DiagnosticResultRecord
			for j := range report.Status.Results {
				if report.Status.Results[j].DiagnosticName == diag.Name {
					matched = &report.Status.Results[j]
					break
				}
			}
			if matched == nil {
				summary.Incomplete++
				continue
			}
			switch matched.Outcome {
			case accelhealthv1alpha1.OutcomePassed:
				summary.Passed++
			case accelhealthv1alpha1.OutcomeFailed:
				summary.Failed++
			default:
				summary.Incomplete++
			}
		}

		summaries = append(summaries, summary)
	}

	// 8. Update DiagnosticJob status summary, Progressing, and QuarantinePaused conditions if changed.
	updateDiagnosticJobStatusConditions(&djob, totalTargets, summaries)
	setQuarantinePausedCondition(&djob, reportsByNode)

	if !apiequality.Semantic.DeepEqual(originalStatus, &djob.Status) {
		if err := r.Status().Update(ctx, &djob); err != nil {
			if apierrors.IsConflict(err) {
				hasConflict = true
			} else {
				errs = append(errs, err)
			}
		}
	}

	if len(errs) > 0 {
		return ctrl.Result{}, errors.Join(errs...)
	}
	if hasConflict {
		return ctrl.Result{RequeueAfter: 100 * time.Millisecond}, nil
	}
	return ctrl.Result{}, nil
}

// recordResolutionFailure sets Progressing=False on the DiagnosticJob when referenced Diagnostics
// or target Nodes cannot be resolved.
func (r *DiagnosticJobReconciler) recordResolutionFailure(
	ctx context.Context,
	djob *accelhealthv1alpha1.DiagnosticJob,
	originalStatus *accelhealthv1alpha1.DiagnosticJobStatus,
	reason string,
	err error,
) {
	meta.SetStatusCondition(&djob.Status.Conditions, metav1.Condition{
		Type:               accelhealthv1alpha1.JobConditionProgressing,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: djob.Generation,
		Reason:             reason,
		Message:            err.Error(),
	})
	if !apiequality.Semantic.DeepEqual(originalStatus, &djob.Status) {
		_ = r.Status().Update(ctx, djob)
	}
}

// updateDiagnosticJobStatusConditions populates TotalTargets, DiagnosticSummary, and marks
// Passive DiagnosticJobs as Progressing=True.
func updateDiagnosticJobStatusConditions(
	djob *accelhealthv1alpha1.DiagnosticJob,
	totalTargets int32,
	summaries []accelhealthv1alpha1.DiagnosticSummary,
) {
	djob.Status.TotalTargets = totalTargets
	djob.Status.DiagnosticSummary = summaries

	meta.SetStatusCondition(&djob.Status.Conditions, metav1.Condition{
		Type:               accelhealthv1alpha1.JobConditionProgressing,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: djob.Generation,
		Reason:             "Running",
		Message:            fmt.Sprintf("Managing passive DaemonSet(s) across %d matched target node(s).", totalTargets),
	})
}

// resolveDiagnostics resolves all Diagnostic CRs referenced by name or label selector in DiagnosticJob.Spec.Diagnostics.
func (r *DiagnosticJobReconciler) resolveDiagnostics(
	ctx context.Context,
	djob *accelhealthv1alpha1.DiagnosticJob,
) ([]accelhealthv1alpha1.Diagnostic, error) {
	var resolved []accelhealthv1alpha1.Diagnostic
	seen := make(map[string]bool)

	for _, ref := range djob.Spec.Diagnostics {
		if ref.Name != "" {
			// Direct lookup by Diagnostic CR name.
			var diag accelhealthv1alpha1.Diagnostic
			if err := r.Get(ctx, types.NamespacedName{Name: ref.Name}, &diag); err != nil {
				return nil, fmt.Errorf("getting Diagnostic %q: %w", ref.Name, err)
			}
			if !seen[diag.Name] {
				seen[diag.Name] = true
				resolved = append(resolved, diag)
			}
		} else if ref.Selector != nil {
			// Label selector lookup, sorted by name for deterministic status output.
			sel, err := metav1.LabelSelectorAsSelector(ref.Selector)
			if err != nil {
				return nil, fmt.Errorf("invalid diagnostic label selector: %w", err)
			}
			var diagList accelhealthv1alpha1.DiagnosticList
			if err := r.List(ctx, &diagList, client.MatchingLabelsSelector{Selector: sel}); err != nil {
				return nil, fmt.Errorf("listing Diagnostics by selector: %w", err)
			}
			sort.Slice(diagList.Items, func(i, j int) bool {
				return diagList.Items[i].Name < diagList.Items[j].Name
			})
			for _, diag := range diagList.Items {
				if !seen[diag.Name] {
					seen[diag.Name] = true
					resolved = append(resolved, diag)
				}
			}
		}
	}

	return resolved, nil
}

// resolveTargetNodes lists all cluster v1.Nodes matching DiagnosticJob.Spec.Target.LabelSelector.
func (r *DiagnosticJobReconciler) resolveTargetNodes(
	ctx context.Context,
	djob *accelhealthv1alpha1.DiagnosticJob,
) ([]corev1.Node, error) {
	if djob.Spec.Target.LabelSelector == nil {
		return nil, nil
	}
	sel, err := metav1.LabelSelectorAsSelector(djob.Spec.Target.LabelSelector)
	if err != nil {
		return nil, fmt.Errorf("invalid target nodeSelector: %w", err)
	}
	var nodeList corev1.NodeList
	if err := r.List(ctx, &nodeList, client.MatchingLabelsSelector{Selector: sel}); err != nil {
		return nil, fmt.Errorf("listing target nodes: %w", err)
	}
	sort.Slice(nodeList.Items, func(i, j int) bool {
		return nodeList.Items[i].Name < nodeList.Items[j].Name
	})
	return nodeList.Items, nil
}

// cleanupUnsupportedJobWorkloads deletes any child DaemonSets owned by djob when djob.Spec.Type
// is not Passive.
// TODO: Remove this function once all DiagnosticJob types are supported.
func (r *DiagnosticJobReconciler) cleanupUnsupportedJobWorkloads(
	ctx context.Context,
	namespace string,
	djob *accelhealthv1alpha1.DiagnosticJob,
) error {
	var dsList appsv1.DaemonSetList
	if err := r.List(ctx, &dsList,
		client.InNamespace(namespace),
		client.MatchingLabels{LabelDiagnosticJob: truncateName(djob.Name)},
	); err != nil {
		return fmt.Errorf("listing DaemonSets for unsupported job cleanup: %w", err)
	}
	for i := range dsList.Items {
		ds := &dsList.Items[i]
		if !ds.DeletionTimestamp.IsZero() {
			continue
		}
		if err := r.Delete(ctx, ds); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("deleting DaemonSet %s/%s for unsupported job type %s: %w", namespace, ds.Name, djob.Spec.Type, err)
		}
	}
	return nil
}

// cleanupOrphanedDiagnosticWorkloads deletes any child DaemonSets owned by djob
// whose diagnostic label is no longer in activeDiagLabels.
func (r *DiagnosticJobReconciler) cleanupOrphanedDiagnosticWorkloads(
	ctx context.Context,
	namespace string,
	djob *accelhealthv1alpha1.DiagnosticJob,
	activeDiagLabels map[string]bool,
) error {
	var dsList appsv1.DaemonSetList
	if err := r.List(ctx, &dsList,
		client.InNamespace(namespace),
		client.MatchingLabels{LabelDiagnosticJob: truncateName(djob.Name)},
	); err != nil {
		return fmt.Errorf("listing DaemonSets for cleanup: %w", err)
	}
	for i := range dsList.Items {
		ds := &dsList.Items[i]
		if !ds.DeletionTimestamp.IsZero() {
			continue
		}
		if !activeDiagLabels[ds.Labels[LabelDiagnostic]] {
			if err := r.Delete(ctx, ds); err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("deleting orphaned DaemonSet %s/%s: %w", namespace, ds.Name, err)
			}
		}
	}
	return nil
}

// truncateName caps Kubernetes resource names and label values at 63 characters,
// appending an 8-char SHA-256 hash suffix when truncated.
func truncateName(name string) string {
	if len(name) <= 63 {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	prefix := strings.TrimRight(name[:54], "-._")
	return fmt.Sprintf("%s-%s", prefix, hex.EncodeToString(sum[:])[:8])
}

// nodePredicate filters Node watch events so reconciliation only triggers on node creation,
// deletion, label changes, BootID changes, or changes to the accelhealth.google.com/recovery-performed annotation.
func nodePredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return true
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return false
			}
			if !maps.Equal(e.ObjectOld.GetLabels(), e.ObjectNew.GetLabels()) {
				return true
			}
			if oldNode, ok := e.ObjectOld.(*corev1.Node); ok {
				if newNode, ok := e.ObjectNew.(*corev1.Node); ok &&
					oldNode.Status.NodeInfo.BootID != newNode.Status.NodeInfo.BootID {
					return true
				}
			}
			oldVal, oldOK := e.ObjectOld.GetAnnotations()[AnnotationRecoveryPerformed]
			newVal, newOK := e.ObjectNew.GetAnnotations()[AnnotationRecoveryPerformed]
			return oldOK != newOK || oldVal != newVal
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return true
		},
		GenericFunc: func(e event.GenericEvent) bool {
			return false
		},
	}
}

// findJobsForDiagnostic maps a changed Diagnostic CR back to all DiagnosticJobs that reference it by name or selector.
func (r *DiagnosticJobReconciler) findJobsForDiagnostic(ctx context.Context, obj client.Object) []reconcile.Request {
	diag, ok := obj.(*accelhealthv1alpha1.Diagnostic)
	if !ok {
		return nil
	}
	var jobList accelhealthv1alpha1.DiagnosticJobList
	if err := r.List(ctx, &jobList); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for _, djob := range jobList.Items {
		matched := false
		for _, ref := range djob.Spec.Diagnostics {
			if ref.Name == diag.Name {
				matched = true
				break
			}
			if ref.Selector != nil {
				sel, err := metav1.LabelSelectorAsSelector(ref.Selector)
				if err == nil && sel.Matches(labels.Set(diag.Labels)) {
					matched = true
					break
				}
			}
		}
		if matched {
			reqs = append(reqs, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: djob.Name},
			})
		}
	}
	return reqs
}

// findDiagnosticJobsForNode maps a Node event back to all DiagnosticJobs whose target nodeSelector matches the node's labels.
func (r *DiagnosticJobReconciler) findDiagnosticJobsForNode(ctx context.Context, obj client.Object) []reconcile.Request {
	node, ok := obj.(*corev1.Node)
	if !ok {
		return nil
	}
	var jobList accelhealthv1alpha1.DiagnosticJobList
	if err := r.List(ctx, &jobList); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for _, djob := range jobList.Items {
		if djob.Spec.Target.LabelSelector == nil {
			continue
		}
		sel, err := metav1.LabelSelectorAsSelector(djob.Spec.Target.LabelSelector)
		if err == nil && sel.Matches(labels.Set(node.Labels)) {
			reqs = append(reqs, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: djob.Name},
			})
		}
	}
	return reqs
}

// enqueueFromOldAndNew runs mapFn on both the old and new object during Update events so DiagnosticJobs
// are reconciled even when a Node or Diagnostic loses a matching label.
func enqueueFromOldAndNew(mapFn handler.MapFunc) handler.EventHandler {
	enqueueDedup := func(q workqueue.TypedRateLimitingInterface[reconcile.Request], reqQueues ...[]reconcile.Request) {
		seen := make(map[types.NamespacedName]bool)
		for _, reqQueue := range reqQueues {
			for _, req := range reqQueue {
				if !seen[req.NamespacedName] {
					seen[req.NamespacedName] = true
					q.Add(req)
				}
			}
		}
	}
	return handler.Funcs{
		CreateFunc: func(ctx context.Context, e event.TypedCreateEvent[client.Object], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			if e.Object != nil {
				enqueueDedup(q, mapFn(ctx, e.Object))
			}
		},
		UpdateFunc: func(ctx context.Context, e event.TypedUpdateEvent[client.Object], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			var oldReqs, newReqs []reconcile.Request
			if e.ObjectOld != nil {
				oldReqs = mapFn(ctx, e.ObjectOld)
			}
			if e.ObjectNew != nil {
				newReqs = mapFn(ctx, e.ObjectNew)
			}
			enqueueDedup(q, oldReqs, newReqs)
		},
		DeleteFunc: func(ctx context.Context, e event.TypedDeleteEvent[client.Object], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			if e.Object != nil {
				enqueueDedup(q, mapFn(ctx, e.Object))
			}
		},
		GenericFunc: func(ctx context.Context, e event.TypedGenericEvent[client.Object], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			if e.Object != nil {
				enqueueDedup(q, mapFn(ctx, e.Object))
			}
		},
	}
}

// findDiagnosticJobsForReport maps a node-targeted DiagnosticReport event back to all DiagnosticJobs targeting its Node.
func (r *DiagnosticJobReconciler) findDiagnosticJobsForReport(ctx context.Context, obj client.Object) []reconcile.Request {
	report, ok := obj.(*accelhealthv1alpha1.DiagnosticReport)
	if !ok {
		return nil
	}
	nodeName := report.Spec.Target.NodeName
	if nodeName == "" {
		return nil
	}
	var node corev1.Node
	if err := r.Get(ctx, types.NamespacedName{Name: nodeName}, &node); err != nil {
		return nil
	}
	return r.findDiagnosticJobsForNode(ctx, &node)
}

// SetupWithManager registers the controller and its watches with the manager:
// - Reconciles DiagnosticJob spec updates (GenerationChangedPredicate).
// - Owns generated child DaemonSets.
// - Watches Diagnostic CRs, Node label/BootID/recovery-performed changes, and DiagnosticReports to re-evaluate matching DiagnosticJobs.
func (r *DiagnosticJobReconciler) SetupWithManager(mgr ctrl.Manager, maxConcurrentReconciles int) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&accelhealthv1alpha1.DiagnosticJob{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&appsv1.DaemonSet{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(
			&accelhealthv1alpha1.Diagnostic{},
			enqueueFromOldAndNew(r.findJobsForDiagnostic),
		).
		Watches(
			&corev1.Node{},
			enqueueFromOldAndNew(r.findDiagnosticJobsForNode),
			builder.WithPredicates(nodePredicate()),
		).
		Watches(
			&accelhealthv1alpha1.DiagnosticReport{},
			handler.EnqueueRequestsFromMapFunc(r.findDiagnosticJobsForReport),
		).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles}).
		Complete(r)
}
