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
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	accelhealthv1alpha1 "community/goog-gpu-health-recovery/kubernetes/apis/accelhealth/v1alpha1"
	"community/goog-gpu-health-recovery/kubernetes/health-diag-operator/internal/sidecar"
)

// quarantineDecision is the outcome of evaluating a Node's DiagnosticReport against its quarantine policy.
type quarantineDecision int

const (
	// quarantineNoChange leaves the Node and its DiagnosticReport as they are.
	quarantineNoChange quarantineDecision = iota
	// quarantineApply quarantines the Node.
	quarantineApply
	// quarantineKeep keeps an existing quarantine while no decisive result is available. It applies the
	// current quarantine action, so policy edits take effect right away, keeps the recommended action and
	// command already on the Node, and leaves the Quarantined condition alone.
	quarantineKeep
	// quarantineRelease removes the Node's quarantine.
	quarantineRelease
)

// maxRecommendedCommandBytes caps the AnnotationRecommendedCommand value to match the 32 KiB
// condition message cap. A longer command is omitted rather than truncated, because a truncated
// command is not safe to run.
const maxRecommendedCommandBytes = 32768

// quarantineConflictRequeueDelay is how soon a reconcile that lost an optimistic-lock race is retried.
// Conflicts come from cache lag or a concurrent writer such as the node sidecar; the retry reads the
// newer cached object, so a short fixed delay is enough. It matches the DiagnosticJob reconciler.
const quarantineConflictRequeueDelay = 100 * time.Millisecond

// quarantineTaintRetryDelay is how often a Node whose taint was held back by the circuit breaker
// re-checks whether the limit has room again. Each retry adds up to 50% jitter so that held-back Nodes
// do not all re-check at once.
const quarantineTaintRetryDelay = time.Minute

// DefaultMaxTaintedPercent is the default NodeQuarantineReconciler.MaxTaintedPercent.
const DefaultMaxTaintedPercent = 10

// desiredQuarantine is the quarantine state computed for one Node.
type desiredQuarantine struct {
	decision quarantineDecision
	// action is the QuarantineAction applied when the Node stays or becomes quarantined. On quarantineNoChange
	// it is the action that keepQuarantine applies if the Node is already quarantined.
	action accelhealthv1alpha1.QuarantineAction
	// recommendedAction is the LabelRecommendedAction value; empty removes the label.
	recommendedAction string
	// recommendedCommand is the AnnotationRecommendedCommand value; empty removes the annotation.
	recommendedCommand string
	// message explains the decision in the Quarantined condition and the Node Event.
	message string
	// heldBackBy names the DiagnosticJob whose taint limit held the taint back, in which case action was
	// downgraded to Label. It is empty otherwise.
	heldBackBy string
}

// quarantines reports whether the Node is quarantined once the desired state is applied.
func (d desiredQuarantine) quarantines() bool {
	return d.decision == quarantineApply || d.decision == quarantineKeep
}

// jobQuarantinePolicy is the quarantine configuration of one Passive DiagnosticJob that selects a Node.
type jobQuarantinePolicy struct {
	job *accelhealthv1alpha1.DiagnosticJob
	// action is the strongest QuarantineAction that the job asks for.
	action accelhealthv1alpha1.QuarantineAction
	// diagnostics are the Diagnostics that the job runs; only their results count for the job. Results of
	// other Diagnostics, such as one removed from the job, are ignored. nil means that every result counts,
	// which is the fallback when a diagnostic selector cannot be parsed.
	diagnostics sets.Set[string]
}

// counts reports whether a result of the Diagnostic named diagnostic counts for the job.
func (p jobQuarantinePolicy) counts(diagnostic string) bool {
	return p.diagnostics == nil || p.diagnostics.Has(diagnostic)
}

// quarantinePolicy is the quarantine configuration that the Passive DiagnosticJobs selecting one Node
// apply to it. Each job is judged by the results of its own Diagnostics, so a job whose Diagnostics pass
// never adds its action to the Node.
type quarantinePolicy struct {
	// jobs are the selecting Passive DiagnosticJobs that ask for a quarantine action, sorted by name.
	jobs []jobQuarantinePolicy
	// unresolved is true when a Passive DiagnosticJob with a quarantine action has a target selector that
	// cannot be parsed, so that job might select the Node.
	unresolved bool
}

// jobsAsking returns the selecting jobs that ask for action. The taint circuit breaker counts their targets.
func (p quarantinePolicy) jobsAsking(action accelhealthv1alpha1.QuarantineAction) []*accelhealthv1alpha1.DiagnosticJob {
	var jobs []*accelhealthv1alpha1.DiagnosticJob
	for _, jp := range p.jobs {
		if jp.action == action {
			jobs = append(jobs, jp.job)
		}
	}
	return jobs
}

// NodeQuarantineReconciler quarantines unhealthy Nodes according to the quarantineActions of the Passive
// DiagnosticJobs that select them, and releases them once their diagnostics pass. It owns the
// LabelUnhealthy label and taint, the LabelRecommendedAction label, and the AnnotationRecommendedCommand
// annotation on Nodes, and the Quarantined condition on DiagnosticReports.
type NodeQuarantineReconciler struct {
	client.Client
	Recorder record.EventRecorder

	// MaxTaintedPercent is the circuit breaker for taint actions: at most this percentage (at least one
	// Node) of a DiagnosticJob's target Nodes may carry the quarantine taint at once. Further Nodes are
	// quarantined with the label only until the count drops. 0 means DefaultMaxTaintedPercent, and 100
	// disables the limit. Label-only quarantine is never limited because it does not change scheduling.
	MaxTaintedPercent int

	// taintMu serializes the decisions that add a quarantine taint, so concurrent reconciles count each
	// other's taints.
	taintMu sync.Mutex
	// tainted holds the Nodes this controller tainted whose taint the cache had not shown yet when they
	// were last reconciled, so the limit counts taints that are still in flight. It is guarded by taintMu.
	tainted sets.Set[string]
}

// Reconcile applies, keeps, or releases quarantine on one Node from its DiagnosticReport and the quarantine
// policy of the Passive DiagnosticJobs that select it.
//
//gocyclo:ignore
func (r *NodeQuarantineReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// 1. Fetch the Node; there is nothing to do once it is gone or being deleted.
	var node corev1.Node
	if err := r.Get(ctx, req.NamespacedName, &node); err != nil {
		if apierrors.IsNotFound(err) {
			r.forgetTaint(req.Name)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !node.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	// 2. Resolve the quarantine policy and the Node's DiagnosticReport, then decide.
	policy, err := r.policyFor(ctx, &node)
	if err != nil {
		return ctrl.Result{}, err
	}
	var report *accelhealthv1alpha1.DiagnosticReport
	var fetched accelhealthv1alpha1.DiagnosticReport
	if err := r.Get(ctx, types.NamespacedName{Name: node.Name}, &fetched); err == nil {
		report = &fetched
	} else if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, fmt.Errorf("getting DiagnosticReport %s: %w", node.Name, err)
	}
	want := desiredQuarantineState(node.Name, report, policy)
	if want.decision == quarantineNoChange {
		if policy.unresolved && len(policy.jobs) == 0 {
			log.FromContext(ctx).V(1).Info("keeping quarantine state: a Passive DiagnosticJob with quarantineActions "+
				"has an invalid target nodeSelector", "node", node.Name)
		}
		if want.action == "" || node.Labels[accelhealthv1alpha1.LabelUnhealthy] != "true" {
			return ctrl.Result{}, nil
		}
		want = keepQuarantine(&node, want.action)
	}

	// 3. Patch only the operator-owned Node keys; a new taint must fit under the circuit breaker.
	want, err = r.patchNode(ctx, &node, policy.jobsAsking(want.action), want)
	if err != nil {
		// A Node deleted since it was read needs nothing more.
		return requeueOnConflict(client.IgnoreNotFound(err))
	}

	// 4. Record the transition on the report.
	if report != nil {
		if err := r.syncQuarantinedCondition(ctx, report, want); err != nil {
			return requeueOnConflict(err)
		}
	}
	if want.heldBackBy != "" {
		return ctrl.Result{RequeueAfter: wait.Jitter(quarantineTaintRetryDelay, 0.5)}, nil
	}
	return ctrl.Result{}, nil
}

// requeueOnConflict retries optimistic-lock conflicts shortly without reporting them as errors.
func requeueOnConflict(err error) (ctrl.Result, error) {
	if apierrors.IsConflict(err) {
		return ctrl.Result{RequeueAfter: quarantineConflictRequeueDelay}, nil
	}
	return ctrl.Result{}, err
}

// policyFor resolves the quarantine policy of the Passive DiagnosticJobs whose target selector matches node.
func (r *NodeQuarantineReconciler) policyFor(ctx context.Context, node *corev1.Node) (quarantinePolicy, error) {
	var jobs accelhealthv1alpha1.DiagnosticJobList
	if err := r.List(ctx, &jobs); err != nil {
		return quarantinePolicy{}, fmt.Errorf("listing DiagnosticJobs: %w", err)
	}
	var policy quarantinePolicy
	for i := range jobs.Items {
		job := &jobs.Items[i]
		action := strongestQuarantineAction(job.Spec.Remediation.QuarantineActions)
		if action == "" || job.Spec.Type != accelhealthv1alpha1.DiagnosticJobTypePassive || !job.DeletionTimestamp.IsZero() {
			continue
		}
		sel, err := quarantineTargetSelector(job)
		if err != nil {
			policy.unresolved = true
			continue
		}
		if sel == nil || !sel.Matches(labels.Set(node.Labels)) {
			continue
		}
		diagnostics, err := r.diagnosticsOf(ctx, job)
		if err != nil {
			return quarantinePolicy{}, err
		}
		policy.jobs = append(policy.jobs, jobQuarantinePolicy{job: job, action: action, diagnostics: diagnostics})
	}
	// A stable order keeps the Quarantined message and the job named by a held-back taint from flapping.
	slices.SortFunc(policy.jobs, func(a, b jobQuarantinePolicy) int { return strings.Compare(a.job.Name, b.job.Name) })
	return policy, nil
}

// quarantineTargetSelector returns job's target node selector as the quarantine controller evaluates it, or
// nil when it selects no Node. Requirements on the operator-owned quarantine labels are evaluated as if those
// labels were absent, so quarantining or releasing a Node never changes which jobs select it. Otherwise a
// selector such as "accelhealth.google.com/unhealthy DoesNotExist" would release every Node it quarantines,
// then quarantine it again, forever.
func quarantineTargetSelector(job *accelhealthv1alpha1.DiagnosticJob) (labels.Selector, error) {
	if job.Spec.Target.LabelSelector == nil {
		return nil, nil
	}
	sel, err := metav1.LabelSelectorAsSelector(job.Spec.Target.LabelSelector)
	if err != nil {
		return nil, fmt.Errorf("parsing target nodeSelector of DiagnosticJob %s: %w", job.Name, err)
	}
	reqs, selectable := sel.Requirements()
	if !selectable {
		return nil, nil
	}
	effective := labels.NewSelector()
	for _, req := range reqs {
		if !isQuarantineLabel(req.Key()) {
			effective = effective.Add(req)
			continue
		}
		if !req.Matches(labels.Set{}) {
			return nil, nil
		}
	}
	return effective, nil
}

// isQuarantineLabel reports whether key is a Node label that this controller writes.
func isQuarantineLabel(key string) bool {
	return key == accelhealthv1alpha1.LabelUnhealthy || key == accelhealthv1alpha1.LabelRecommendedAction
}

// diagnosticsOf returns the names of the Diagnostics that job runs, resolving selector references against
// the cached Diagnostics. It returns nil, meaning that every result counts, when a diagnostic selector
// cannot be parsed. Diagnostic label changes are picked up on the next DiagnosticReport update.
func (r *NodeQuarantineReconciler) diagnosticsOf(
	ctx context.Context,
	job *accelhealthv1alpha1.DiagnosticJob,
) (sets.Set[string], error) {
	names := sets.New[string]()
	for _, ref := range job.Spec.Diagnostics {
		if ref.Name != "" {
			names.Insert(ref.Name)
			continue
		}
		if ref.Selector == nil {
			continue
		}
		sel, err := metav1.LabelSelectorAsSelector(ref.Selector)
		if err != nil {
			return nil, nil
		}
		var diags accelhealthv1alpha1.DiagnosticList
		if err := r.List(ctx, &diags, client.MatchingLabelsSelector{Selector: sel}); err != nil {
			return nil, fmt.Errorf("listing Diagnostics of DiagnosticJob %s: %w", job.Name, err)
		}
		for i := range diags.Items {
			names.Insert(diags.Items[i].Name)
		}
	}
	return names, nil
}

// patchNode patches node to match want and returns the state that was applied. A new quarantine taint
// must fit under the circuit breaker; otherwise only the label is applied and the result has heldBackBy
// set. The lock is held until the patch lands so that concurrent reconciles count the taint.
func (r *NodeQuarantineReconciler) patchNode(
	ctx context.Context,
	node *corev1.Node,
	jobs []*accelhealthv1alpha1.DiagnosticJob,
	want desiredQuarantine,
) (desiredQuarantine, error) {
	if !addsQuarantineTaint(node, want) {
		err := r.syncNode(ctx, node, want)
		r.taintMu.Lock()
		defer r.taintMu.Unlock()
		r.trackTaintLocked(node, want, err)
		return want, err
	}

	r.taintMu.Lock()
	defer r.taintMu.Unlock()
	// A Node in the in-flight set already holds a slot: the cache has not shown its taint yet.
	if !r.tainted.Has(node.Name) {
		limitedBy, err := r.taintLimitedByLocked(ctx, node.Name, jobs)
		if err != nil {
			return want, err
		}
		if limitedBy != "" {
			want.action = accelhealthv1alpha1.ActionLabel
			want.heldBackBy = limitedBy
		}
	}
	err := r.syncNode(ctx, node, want)
	r.trackTaintLocked(node, want, err)
	return want, err
}

// addsQuarantineTaint reports whether applying want would add the quarantine taint to a Node that
// does not carry it yet. Changing the effect of an existing quarantine taint does not count.
func addsQuarantineTaint(node *corev1.Node, want desiredQuarantine) bool {
	return want.quarantines() && quarantineTaintEffect(want) != "" && !hasQuarantineTaint(node)
}

// hasQuarantineTaint reports whether node carries the quarantine taint with any effect.
func hasQuarantineTaint(node *corev1.Node) bool {
	return len(quarantineTaintEffects(node)) > 0
}

// taintLimitedByLocked returns the name of the first of jobs whose MaxTaintedPercent limit would be exceeded
// if the Node named nodeName got the quarantine taint, or "" when the taint is allowed. The Node itself is
// not counted. The caller holds taintMu.
func (r *NodeQuarantineReconciler) taintLimitedByLocked(
	ctx context.Context,
	nodeName string,
	jobs []*accelhealthv1alpha1.DiagnosticJob,
) (string, error) {
	percent := r.MaxTaintedPercent
	if percent <= 0 {
		percent = DefaultMaxTaintedPercent
	}
	if percent >= 100 {
		return "", nil
	}
	for _, job := range jobs {
		sel, err := quarantineTargetSelector(job)
		if err != nil {
			return "", err
		}
		if sel == nil {
			continue
		}
		// The Nodes are only read, so skip the deep copy: a job can target thousands of Nodes.
		var nodes corev1.NodeList
		if err := r.List(ctx, &nodes, client.MatchingLabelsSelector{Selector: sel}, client.UnsafeDisableDeepCopy); err != nil {
			return "", fmt.Errorf("listing target Nodes of DiagnosticJob %s: %w", job.Name, err)
		}
		tainted := 0
		for i := range nodes.Items {
			n := &nodes.Items[i]
			if n.Name != nodeName && (hasQuarantineTaint(n) || r.tainted.Has(n.Name)) {
				tainted++
			}
		}
		if limit := max(1, len(nodes.Items)*percent/100); tainted >= limit {
			return job.Name, nil
		}
	}
	return "", nil
}

// trackTaintLocked updates the in-flight taint set after a Node patch computed from the cached Node before
// returned err. The caller holds taintMu.
func (r *NodeQuarantineReconciler) trackTaintLocked(before *corev1.Node, want desiredQuarantine, err error) {
	if r.tainted == nil {
		r.tainted = sets.New[string]()
	}
	switch {
	case apierrors.IsNotFound(err):
		r.tainted.Delete(before.Name)
	case err != nil:
	case hasQuarantineTaint(before):
		// The cache shows the taint, or the patch just removed it; either way the cache is authoritative.
		r.tainted.Delete(before.Name)
	case want.quarantines() && quarantineTaintEffect(want) != "":
		r.tainted.Insert(before.Name)
	}
	// Otherwise keep the entry: a taint added moments ago may not be in the cache yet, so a patch computed
	// from the cache could not have removed it. The next reconcile after the cache shows it settles it.
}

// forgetTaint stops tracking a Node that no longer exists.
func (r *NodeQuarantineReconciler) forgetTaint(nodeName string) {
	r.taintMu.Lock()
	defer r.taintMu.Unlock()
	r.tainted.Delete(nodeName)
}

// quarantineStrength orders quarantine actions from weakest to strongest. Unknown actions rank 0.
func quarantineStrength(action accelhealthv1alpha1.QuarantineAction) int {
	switch action {
	case accelhealthv1alpha1.ActionLabel:
		return 1
	case accelhealthv1alpha1.ActionTaintPreferNoSchedule:
		return 2
	case accelhealthv1alpha1.ActionTaintNoSchedule:
		return 3
	default:
		return 0
	}
}

// strongestQuarantineAction returns the strongest known action in actions, or "" when there is none.
func strongestQuarantineAction(actions []accelhealthv1alpha1.QuarantineAction) accelhealthv1alpha1.QuarantineAction {
	var strongest accelhealthv1alpha1.QuarantineAction
	for _, action := range actions {
		if quarantineStrength(action) > quarantineStrength(strongest) {
			strongest = action
		}
	}
	return strongest
}

// desiredQuarantineState decides the quarantine of the Node named nodeName from its DiagnosticReport (nil
// when it has none yet) and the quarantine policy of the jobs that select it. Each job is judged only by
// the results of its own Diagnostics:
//   - no job applies: release, unless a job with an invalid target selector might apply;
//   - a job triggers when one of its results Failed, or RecoveryRecommended=True while one of its results
//     is not Passed. This fails closed, so a failure whose recovery action could not be mapped still
//     quarantines the Node. If any job triggers, the Node is quarantined with the strongest action of the
//     triggered jobs;
//   - otherwise, every counted result Passed: release. RecoveryRecommended belongs to the whole report, and
//     the last sidecar to write it wins, so it may come from a Diagnostic that does not count;
//   - otherwise (no counted result, or some Unknown or Preempted and none Failed): no change. The result
//     then carries the strongest action of the jobs that have not passed, which keepQuarantine applies to a
//     Node that is already quarantined.
//
//gocyclo:ignore
func desiredQuarantineState(
	nodeName string,
	report *accelhealthv1alpha1.DiagnosticReport,
	policy quarantinePolicy,
) desiredQuarantine {
	if len(policy.jobs) == 0 {
		if policy.unresolved {
			return desiredQuarantine{decision: quarantineNoChange}
		}
		return desiredQuarantine{
			decision: quarantineRelease,
			message:  "No Passive DiagnosticJob with quarantineActions selects this node",
		}
	}
	var results []accelhealthv1alpha1.DiagnosticResultRecord
	var recovery *metav1.Condition
	if report != nil {
		results = report.Status.Results
		recovery = meta.FindStatusCondition(report.Status.Conditions, accelhealthv1alpha1.ReportConditionRecoveryRecommended)
	}
	recommended := recovery != nil && recovery.Status == metav1.ConditionTrue

	var triggered []jobQuarantinePolicy
	var applied, pending accelhealthv1alpha1.QuarantineAction
	counted, allPassed := false, true
	for _, jp := range policy.jobs {
		jobCounted, jobFailed, jobPassed := false, false, true
		for _, result := range results {
			if !jp.counts(result.DiagnosticName) {
				continue
			}
			jobCounted = true
			if result.Outcome != accelhealthv1alpha1.OutcomePassed {
				jobPassed = false
				jobFailed = jobFailed || result.Outcome == accelhealthv1alpha1.OutcomeFailed
			}
		}
		counted = counted || jobCounted
		allPassed = allPassed && jobPassed
		if jobFailed || (recommended && !jobPassed) {
			triggered = append(triggered, jp)
			applied = strongerQuarantineAction(applied, jp.action)
		}
		if !jobCounted || !jobPassed {
			pending = strongerQuarantineAction(pending, jp.action)
		}
	}

	switch {
	case len(triggered) > 0:
		want := desiredQuarantine{
			decision:           quarantineApply,
			action:             applied,
			recommendedCommand: recommendedCommand(nodeName, recovery),
		}
		var reasons []string
		if recommended {
			reasons = append(reasons, "recovery recommended: "+recovery.Reason)
			if len(validation.IsValidLabelValue(recovery.Reason)) == 0 {
				want.recommendedAction = recovery.Reason
			}
		}
		if failed := failedDiagnostics(results, triggered); len(failed) > 0 {
			reasons = append(reasons, "failed diagnostics: "+strings.Join(failed, ","))
		}
		want.message = strings.Join(reasons, "; ")
		return want
	case counted && allPassed:
		return desiredQuarantine{decision: quarantineRelease, message: "All diagnostics passed"}
	default:
		return desiredQuarantine{decision: quarantineNoChange, action: pending}
	}
}

// failedDiagnostics returns the Diagnostics with a Failed result that counts for any of jobs, in report order.
func failedDiagnostics(results []accelhealthv1alpha1.DiagnosticResultRecord, jobs []jobQuarantinePolicy) []string {
	var failed []string
	for _, result := range results {
		if result.Outcome != accelhealthv1alpha1.OutcomeFailed || slices.Contains(failed, result.DiagnosticName) {
			continue
		}
		if slices.ContainsFunc(jobs, func(jp jobQuarantinePolicy) bool { return jp.counts(result.DiagnosticName) }) {
			failed = append(failed, result.DiagnosticName)
		}
	}
	return failed
}

// strongerQuarantineAction returns the stronger of a and b.
func strongerQuarantineAction(a, b accelhealthv1alpha1.QuarantineAction) accelhealthv1alpha1.QuarantineAction {
	if quarantineStrength(b) > quarantineStrength(a) {
		return b
	}
	return a
}

// recommendedCommand returns the command that performs the recovery action recommended by recovery on the
// Node named nodeName, or "" when there is none. The RebootOS and TriggerMaintenance commands are built from
// the action, the same way the node agent builds them for the RecoveryRecommended message. The
// ReportAndRepair command is the condition message, which the node agent sets to it; it is used only if it
// has exactly the shape the node agent builds for this Node and fits in the annotation, so a node cannot
// put another command in front of admins.
func recommendedCommand(nodeName string, recovery *metav1.Condition) string {
	if recovery == nil || recovery.Status != metav1.ConditionTrue {
		return ""
	}
	action := accelhealthv1alpha1.RemediationAction(recovery.Reason)
	if cmd := sidecar.GKERecoveryCommand(nodeName, action); cmd != "" {
		return cmd
	}
	if action != accelhealthv1alpha1.ActionReportAndRepair {
		return ""
	}
	cmd := extractReportAndRepairCommand(strings.TrimSpace(recovery.Message))
	m := reportAndRepairCommand.FindStringSubmatch(cmd)
	if m == nil || m[1] != nodeName || len(cmd) > maxRecommendedCommandBytes {
		return ""
	}
	return cmd
}

// extractReportAndRepairCommand unwraps the GKE kubectl patch command from a dual-cluster
// RecoveryRecommended message, or returns msg unchanged for bare single-command messages.
func extractReportAndRepairCommand(msg string) string {
	if strings.ContainsAny(msg, "\r\n") {
		return ""
	}
	rest, ok := strings.CutPrefix(msg, sidecar.DualClusterGKEPrefix)
	if !ok {
		return msg
	}
	gkeCmd, after, ok := strings.Cut(rest, sidecar.DualClusterNonGKESeparator)
	if !ok || !strings.HasSuffix(after, sidecar.DualClusterSuffix) {
		return ""
	}
	return gkeCmd
}

// reportAndRepairCommand matches the ReportAndRepair command that the node agent builds: a kubectl merge
// patch of one Node whose patch is a single single-quoted shell word, with each embedded single quote
// written as the shell escape below. Anything after the patch, such as a second command, does not match.
//
//	'\''
var reportAndRepairCommand = regexp.MustCompile(`^kubectl patch node (\S+) --type=merge -p '(?:[^'\r\n]|'\\'')*'$`)

// keepQuarantine keeps node quarantined with action while no decisive result is available, so a policy
// edit takes effect without waiting for the next result. The recommended action and command already on
// the Node are kept.
func keepQuarantine(node *corev1.Node, action accelhealthv1alpha1.QuarantineAction) desiredQuarantine {
	return desiredQuarantine{
		decision:           quarantineKeep,
		action:             action,
		recommendedAction:  node.Labels[accelhealthv1alpha1.LabelRecommendedAction],
		recommendedCommand: node.Annotations[accelhealthv1alpha1.AnnotationRecommendedCommand],
		message:            "applied the current quarantine policy; no decisive diagnostic result yet",
	}
}

// syncNode patches the operator-owned quarantine keys on node to match want, using optimistic locking.
// It sends no request when the Node already matches.
func (r *NodeQuarantineReconciler) syncNode(ctx context.Context, node *corev1.Node, want desiredQuarantine) error {
	patched := node.DeepCopy()
	applyQuarantine(patched, want)
	if apiequality.Semantic.DeepEqual(node.Labels, patched.Labels) &&
		apiequality.Semantic.DeepEqual(node.Annotations, patched.Annotations) &&
		apiequality.Semantic.DeepEqual(node.Spec.Taints, patched.Spec.Taints) {
		return nil
	}
	// Both sides of the merge patch come from the same cached Node, so only the operator-owned keys
	// differ. The taint list is sent whole, which is why the Node cache keeps every taint.
	if err := r.Patch(ctx, patched, client.MergeFromWithOptions(node, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("patching quarantine on Node %s: %w", node.Name, err)
	}
	r.recordNodeEvent(node, want)
	return nil
}

// recordNodeEvent records a quarantine change on the Node: a Warning when the Node becomes quarantined, and
// a Normal Event when its quarantine is updated or released.
func (r *NodeQuarantineReconciler) recordNodeEvent(before *corev1.Node, want desiredQuarantine) {
	if r.Recorder == nil {
		return
	}
	switch {
	case !want.quarantines():
		r.Recorder.Eventf(before, corev1.EventTypeNormal, "NodeReleased", "Released quarantine: %s", want.message)
	case before.Labels[accelhealthv1alpha1.LabelUnhealthy] != "true":
		r.Recorder.Eventf(before, corev1.EventTypeWarning, "NodeQuarantined", "Applied %s quarantine%s: %s",
			want.action, heldBackNote(want), want.message)
	default:
		r.Recorder.Eventf(before, corev1.EventTypeNormal, "QuarantineUpdated", "Updated %s quarantine%s: %s",
			want.action, heldBackNote(want), want.message)
	}
}

// heldBackNote returns the Event note for a taint held back by the circuit breaker, or "".
func heldBackNote(want desiredQuarantine) string {
	if want.heldBackBy == "" {
		return ""
	}
	return fmt.Sprintf(" (taint held back: DiagnosticJob %s reached its taint limit)", want.heldBackBy)
}

// applyQuarantine sets or removes the operator-owned quarantine label, taint, recommended-action label,
// and recommended-command annotation on node. Other labels, annotations, and taints are left untouched.
func applyQuarantine(node *corev1.Node, want desiredQuarantine) {
	quarantined := want.quarantines()
	unhealthy, recommendedAction, recommendedCommand := "", "", ""
	var effect corev1.TaintEffect
	if quarantined {
		unhealthy, recommendedAction, recommendedCommand = "true", want.recommendedAction, want.recommendedCommand
		effect = quarantineTaintEffect(want)
	}
	setOrDeleteKey(&node.Labels, accelhealthv1alpha1.LabelUnhealthy, unhealthy)
	setOrDeleteKey(&node.Labels, accelhealthv1alpha1.LabelRecommendedAction, recommendedAction)
	setOrDeleteKey(&node.Annotations, accelhealthv1alpha1.AnnotationRecommendedCommand, recommendedCommand)
	node.Spec.Taints = setQuarantineTaint(node.Spec.Taints, effect)
}

// setQuarantineTaint returns taints with exactly one quarantine taint with effect, or none when effect is
// empty. An existing quarantine taint keeps its position, so a Node whose taints were appended after it is
// not patched; extra quarantine taints are dropped. The result is nil when no taints remain.
func setQuarantineTaint(taints []corev1.Taint, effect corev1.TaintEffect) []corev1.Taint {
	quarantine := corev1.Taint{Key: accelhealthv1alpha1.LabelUnhealthy, Value: "true", Effect: effect}
	placed := effect == ""
	var out []corev1.Taint
	for _, t := range taints {
		switch {
		case t.Key != accelhealthv1alpha1.LabelUnhealthy:
			out = append(out, t)
		case !placed:
			out = append(out, quarantine)
			placed = true
		}
	}
	if !placed {
		out = append(out, quarantine)
	}
	return out
}

// quarantineTaintEffect maps the applied QuarantineAction to a taint effect, or "" for no taint.
// The operator never uses NoExecute, so quarantine never evicts running workloads.
func quarantineTaintEffect(want desiredQuarantine) corev1.TaintEffect {
	switch want.action {
	case accelhealthv1alpha1.ActionTaintNoSchedule:
		return corev1.TaintEffectNoSchedule
	case accelhealthv1alpha1.ActionTaintPreferNoSchedule:
		return corev1.TaintEffectPreferNoSchedule
	default:
		return ""
	}
}

// setOrDeleteKey sets key to value in *m, or deletes key when value is empty.
func setOrDeleteKey(m *map[string]string, key, value string) {
	if value == "" {
		delete(*m, key)
		return
	}
	if *m == nil {
		*m = make(map[string]string, 1)
	}
	(*m)[key] = value
}

// syncQuarantinedCondition records quarantine transitions and the applied action on the DiagnosticReport's
// Quarantined condition. A report that was never quarantined gets no condition, so healthy Nodes cost no
// writes.
func (r *NodeQuarantineReconciler) syncQuarantinedCondition(
	ctx context.Context,
	report *accelhealthv1alpha1.DiagnosticReport,
	want desiredQuarantine,
) error {
	cond := metav1.Condition{
		Type:               accelhealthv1alpha1.ReportConditionQuarantined,
		ObservedGeneration: report.Generation,
		Message:            want.message,
	}
	reason := string(want.action)
	if want.heldBackBy != "" {
		reason = accelhealthv1alpha1.ReasonTaintHeldBack
	}
	switch want.decision {
	case quarantineApply:
		cond.Status = metav1.ConditionTrue
		cond.Reason = reason
	case quarantineKeep:
		// Only the applied action may have changed; keep the message of the last decisive result.
		existing := meta.FindStatusCondition(report.Status.Conditions, accelhealthv1alpha1.ReportConditionQuarantined)
		if existing == nil || existing.Status != metav1.ConditionTrue {
			return nil
		}
		cond.Status = metav1.ConditionTrue
		cond.Reason = reason
		cond.Message = existing.Message
	case quarantineRelease:
		if !meta.IsStatusConditionTrue(report.Status.Conditions, accelhealthv1alpha1.ReportConditionQuarantined) {
			return nil
		}
		cond.Status = metav1.ConditionFalse
		cond.Reason = accelhealthv1alpha1.ReasonQuarantineReleased
	default:
		return nil
	}

	updated := report.DeepCopy()
	if !meta.SetStatusCondition(&updated.Status.Conditions, cond) {
		return nil
	}
	// The merge patch replaces the whole conditions list, so the optimistic lock rejects it if the
	// node sidecar updated the report in the meantime; the reconcile is then retried.
	if err := r.Status().Patch(ctx, updated, client.MergeFromWithOptions(report, client.MergeFromWithOptimisticLock{})); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("patching Quarantined condition on DiagnosticReport %s: %w", report.Name, err)
	}
	return nil
}

// quarantineNodePredicate passes Node creations and deletions, label changes (DiagnosticJob selectors and
// manual removal of the quarantine labels), and changes to the quarantine taint or recommended-command
// annotation. Status-only updates, such as kubelet heartbeats, are filtered out. Deletions let the
// reconciler forget the Node's in-flight taint.
func quarantineNodePredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldNode, okOld := e.ObjectOld.(*corev1.Node)
			newNode, okNew := e.ObjectNew.(*corev1.Node)
			if !okOld || !okNew {
				return false
			}
			oldCmd, oldHasCmd := oldNode.Annotations[accelhealthv1alpha1.AnnotationRecommendedCommand]
			newCmd, newHasCmd := newNode.Annotations[accelhealthv1alpha1.AnnotationRecommendedCommand]
			return !maps.Equal(oldNode.Labels, newNode.Labels) ||
				oldHasCmd != newHasCmd || oldCmd != newCmd ||
				!slices.Equal(quarantineTaintEffects(oldNode), quarantineTaintEffects(newNode))
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// quarantineTaintEffects returns the effects of the quarantine taints on node, in order.
func quarantineTaintEffects(node *corev1.Node) []corev1.TaintEffect {
	var effects []corev1.TaintEffect
	for _, t := range node.Spec.Taints {
		if t.Key == accelhealthv1alpha1.LabelUnhealthy {
			effects = append(effects, t.Effect)
		}
	}
	return effects
}

// setQuarantinePausedCondition mirrors the taint circuit breaker onto djob from the DiagnosticReports of its
// target Nodes. QuarantinePaused is True while any of them is quarantined with Reason TaintHeldBack. Jobs
// without a taint action carry no QuarantinePaused condition.
func setQuarantinePausedCondition(djob *accelhealthv1alpha1.DiagnosticJob, reports map[string]*accelhealthv1alpha1.DiagnosticReport) {
	strongest := strongestQuarantineAction(djob.Spec.Remediation.QuarantineActions)
	if quarantineTaintEffect(desiredQuarantine{action: strongest}) == "" {
		meta.RemoveStatusCondition(&djob.Status.Conditions, accelhealthv1alpha1.JobConditionQuarantinePaused)
		return
	}
	cond := metav1.Condition{
		Type:               accelhealthv1alpha1.JobConditionQuarantinePaused,
		ObservedGeneration: djob.Generation,
		Status:             metav1.ConditionFalse,
		Reason:             "TaintLimitNotReached",
		Message:            fmt.Sprintf("Quarantined nodes receive the %s taint", strongest),
	}
	for _, report := range reports {
		q := meta.FindStatusCondition(report.Status.Conditions, accelhealthv1alpha1.ReportConditionQuarantined)
		if q != nil && q.Status == metav1.ConditionTrue && q.Reason == accelhealthv1alpha1.ReasonTaintHeldBack {
			// The message carries no count, so the job status is not rewritten for every held-back Node. The
			// limit may belong to another job that also targets the Node; its Node Events name that job.
			cond.Status = metav1.ConditionTrue
			cond.Reason = "TaintLimitReached"
			cond.Message = fmt.Sprintf("Some quarantined target nodes are labeled but not tainted because a taint limit "+
				"was reached; their DiagnosticReports have Quarantined reason %s, and their NodeQuarantined Events "+
				"name the DiagnosticJob at its limit", accelhealthv1alpha1.ReasonTaintHeldBack)
			break
		}
	}
	meta.SetStatusCondition(&djob.Status.Conditions, cond)
}

// reportToNodeRequest maps a DiagnosticReport to the Node it describes.
func reportToNodeRequest(_ context.Context, obj client.Object) []reconcile.Request {
	report, ok := obj.(*accelhealthv1alpha1.DiagnosticReport)
	if !ok || report.Spec.Target.NodeName == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: report.Spec.Target.NodeName}}}
}

// nodesForJob maps a DiagnosticJob to the Nodes that its target node selector matches, evaluated the way
// quarantineTargetSelector does.
func (r *NodeQuarantineReconciler) nodesForJob(ctx context.Context, obj client.Object) []reconcile.Request {
	job, ok := obj.(*accelhealthv1alpha1.DiagnosticJob)
	if !ok {
		return nil
	}
	sel, err := quarantineTargetSelector(job)
	if err != nil || sel == nil {
		return nil
	}
	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes, client.MatchingLabelsSelector{Selector: sel}, client.UnsafeDisableDeepCopy); err != nil {
		log.FromContext(ctx).Error(err, "failed to list Nodes for DiagnosticJob", "diagnosticJob", job.Name)
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(nodes.Items))
	for i := range nodes.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Name: nodes.Items[i].Name}})
	}
	return reqs
}

// SetupWithManager registers the node quarantine controller, keyed by Node name, with the manager:
//   - Nodes: creation, deletion, label changes, and changes to the quarantine taint or annotation.
//   - DiagnosticReports: every change, mapped to the reported Node.
//   - DiagnosticJobs: creation, spec changes, and deletion, mapped to the Nodes in the old and new
//     selectors. A Node that no job selects anymore is released.
func (r *NodeQuarantineReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("nodequarantine").
		For(&corev1.Node{}, builder.WithPredicates(quarantineNodePredicate())).
		Watches(
			&accelhealthv1alpha1.DiagnosticReport{},
			handler.EnqueueRequestsFromMapFunc(reportToNodeRequest),
		).
		Watches(
			&accelhealthv1alpha1.DiagnosticJob{},
			enqueueFromOldAndNew(r.nodesForJob),
			builder.WithPredicates(predicate.GenerationChangedPredicate{}),
		).
		Complete(r)
}
