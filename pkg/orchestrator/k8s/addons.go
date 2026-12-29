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
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/shell"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v2"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Keep in sync with the jobset.version default in modules/management/kubectl-apply/variables.tf (no 'v' prefix there).
// Update defaultJobSetManifestSHA256 whenever bumping DefaultJobSetVersion (unit tests override ManifestSHA256).
const (
	DefaultJobSetVersion        = "v0.12.0"
	defaultJobSetManifestSHA256 = "a41aaf12dd0b7b0a3d626b8d6107f32c3dc889d7e7830adc46b8cdb77a8963bb"
	maxManifestDownloadBytes    = 10 << 20 // 10 MiB
	maxManifestRedirects        = 10
)

// DefaultJobSetManifestURL is the pinned release manifest URL for DefaultJobSetVersion.
const DefaultJobSetManifestURL = "https://github.com/kubernetes-sigs/jobset/releases/download/" + DefaultJobSetVersion + "/manifests.yaml"

// DefaultKueueManifestURL is the pinned release manifest URL for DefaultKueueVersion.
const DefaultKueueManifestURL = "https://github.com/kubernetes-sigs/kueue/releases/download/" + DefaultKueueVersion + "/manifests.yaml"

var (
	pinnedManifestSHA256 = map[string]string{
		DefaultJobSetManifestURL: defaultJobSetManifestSHA256,
		DefaultKueueManifestURL:  defaultKueueManifestSHA256,
	}
	allowedManifestHosts = map[string]bool{
		"github.com":                           true,
		"objects.githubusercontent.com":        true,
		"release-assets.githubusercontent.com": true,
	}
)

const (
	jobSetNamespace             = "jobset-system"
	jobSetControllerManagerName = "jobset-controller-manager"
	jobSetHelmControllerName    = "jobset-controller"
	jobSetWebhookServiceName    = "jobset-webhook-service"
	jobSetMetricsServiceName    = "jobset-controller-manager-metrics-service"
	jobSetCRDName               = "jobsets.jobset.x-k8s.io"
	appVersionLabel             = "app.kubernetes.io/version"
	// jobSetWebhookPollAttempts caps the endpoint reads, so the wait also ends when tests remove the poll interval.
	jobSetWebhookPollAttempts = 100
	// jobSetWaitLogInterval is how often the endpoint wait reports that it is still waiting.
	jobSetWaitLogInterval = 30 * time.Second

	// githubConnectivityProbeURL is probed lazily via HTTP HEAD when considering an add-on install.
	githubConnectivityProbeURL         = "https://github.com"
	connectivityProbeTimeout           = 1500 * time.Millisecond
	defaultConnectivityProbeRetryDelay = 200 * time.Millisecond
)

var (
	// jobSetWebhookWaitTimeout bounds the whole wait for a ready JobSet webhook endpoint, including slow
	// Kubernetes API reads; tests shorten it.
	jobSetWebhookWaitTimeout = 5 * time.Minute
	// jobSetWebhookPollInterval is the pause between JobSet webhook endpoint reads; tests shorten it.
	jobSetWebhookPollInterval = 3 * time.Second
)

// errEndpointsUnreadable marks a failed endpoint read that callers may retry.
var errEndpointsUnreadable = errors.New("endpoints could not be read")

// addonInstallPermissionChecks are the cluster-scoped RBAC permissions required to install JobSet or Kueue.
var addonInstallPermissionChecks = []permissionCheck{
	{verb: "create", gr: schema.GroupResource{Resource: "namespaces"}},
	{verb: "create", gr: schema.GroupResource{Group: "apiextensions.k8s.io", Resource: "customresourcedefinitions"}},
	{verb: "create", gr: schema.GroupResource{Group: "rbac.authorization.k8s.io", Resource: "clusterroles"}},
	{verb: "create", gr: schema.GroupResource{Group: "rbac.authorization.k8s.io", Resource: "clusterrolebindings"}},
	{verb: "create", gr: schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "mutatingwebhookconfigurations"}},
	{verb: "create", gr: schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "validatingwebhookconfigurations"}},
}

// jobSetObjectsWithSelectors are the controller Deployments and Services in jobset-system whose
// selectors or pods an install would collide with if any of them already existed.
var jobSetObjectsWithSelectors = []struct {
	kind string
	gvr  schema.GroupVersionResource
	name string
}{
	{"Deployment", DeploymentGVR, jobSetControllerManagerName},
	{"Deployment", DeploymentGVR, jobSetHelmControllerName},
	{"Service", ServiceGVR, jobSetWebhookServiceName},
	{"Service", ServiceGVR, jobSetMetricsServiceName},
}

func (c *Client) checkJobSetInstallPermissions() error {
	missing, err := c.missingPermissions(addonInstallPermissionChecks)
	if err != nil {
		return fmt.Errorf("failed to verify RBAC permissions to install JobSet: %w", err)
	}
	if len(missing) > 0 {
		return fmt.Errorf("JobSet is not installed, and your account cannot install it: missing RBAC permissions [%s]. gcluster made no changes. "+
			"Ask your cluster administrator to install JobSet (for example with jobset.install: true in the kubectl-apply module) or to run this command once, "+
			"or set %s=1 to submit single-slice, non-Pathways workloads using a standalone batch/v1 Indexed Job", strings.Join(missing, ", "), DisableJobSetEnvVar)
	}
	return nil
}

// InstallJobSet downloads, cleans, applies, and waits for the default JobSet release on a cluster without JobSet.
func (c *Client) InstallJobSet() error {
	if c.isOfflineForAddons() {
		return fmt.Errorf("JobSet is not installed and cannot be downloaded %s; pre-install JobSet %s on the cluster first", c.airGapReason(), DefaultJobSetVersion)
	}
	logging.Info("Installing JobSet %s cluster-wide in namespace %s...", DefaultJobSetVersion, jobSetNamespace)
	if err := c.installJobSetCRD(DefaultJobSetManifestURL); err != nil {
		return fmt.Errorf("failed to install JobSet: %w", err)
	}
	logging.Info("JobSet %s is installed.", DefaultJobSetVersion)
	return nil
}

// partialJobSetInstallError explains a JobSet installation that has only one of its CRD and webhook
// Service. Its fixes never re-apply a JobSet release older than the installed one, or over a
// controller Deployment of another release: either can leave the webhook without endpoints.
func (c *Client) partialJobSetInstallError(crdExists bool) error {
	kubectl := func(args ...string) string { return KubectlCommandLine(c.KubeContext, args...) }
	if !crdExists {
		return fmt.Errorf("JobSet is only partly installed: Service %s/%s exists (or could not be read; see the warning above), but CRD %s was not found. gcluster made no changes.\n"+
			"No JobSet can exist without its CRD, so reinstalling JobSet loses nothing: remove what is left with '%s' (or uninstall its Helm release), "+
			"then re-run this command, or re-run gcluster deploy if JobSet is installed with jobset.install: true in the kubectl-apply module.\n"+
			"If the warning above says your account cannot read the Service, ask your cluster administrator to check the JobSet installation, or set %s=1 to submit using a standalone batch/v1 Indexed Job",
			jobSetNamespace, jobSetWebhookServiceName, jobSetCRDName, kubectl("delete", "namespace", jobSetNamespace), DisableJobSetEnvVar)
	}
	return fmt.Errorf("JobSet is only partly installed: CRD %[1]s exists (or could not be read; see the warning above), but Service %[2]s/%[3]s was not found. gcluster made no changes.\n"+
		"While that Service is missing, any remaining JobSet webhook configurations reject every JobSet create in the cluster. Find the case that applies:\n"+
		"  - If the warning above says your account cannot read the CRD, JobSet may simply not be installed: ask your cluster administrator to install it, for example with jobset.install: true in the kubectl-apply module.\n"+
		"  - If JobSet is being installed right now, wait a minute and re-run this command.\n"+
		"  - If JobSet was installed with Helm (for example with jobset.install: true) and then uninstalled, which keeps the CRD, re-run gcluster deploy or reinstall the Helm release.\n"+
		"  - If JobSet was installed with kubectl or by gcluster and its namespace or Service was deleted, re-apply the same JobSet release with server-side apply (Helm cannot take over the objects that are left):\n"+
		"      %[4]s\n"+
		"    If Deployment jobset-controller-manager still exists, use the version of its image (%[5]s); otherwise use the installed version or a newer one (this gcluster installs %[6]s), never an older one.\n"+
		"  - If a gcluster run was interrupted while installing JobSet, run the command it printed to finish. If that output is lost and '%[7]s' lists no JobSets, "+
		"run '%[8]s' and '%[9]s' and re-run this command to install JobSet from scratch. Never delete the CRD while JobSets exist: that deletes them.\n"+
		"  - If JobSet runs in another namespace: gcluster job submit currently requires JobSet in namespace %[2]s.\n"+
		"  - To bypass JobSet and submit a standalone batch/v1 Indexed Job, set %[10]s=1",
		jobSetCRDName, jobSetNamespace, jobSetWebhookServiceName,
		kubectl("apply", "--server-side", "--force-conflicts", "-f", "https://github.com/kubernetes-sigs/jobset/releases/download/<version>/manifests.yaml"),
		kubectl("-n", jobSetNamespace, "get", "deployments", "-o", "wide"),
		DefaultJobSetVersion,
		kubectl("get", "jobsets", "-A"),
		kubectl("delete", "crd", jobSetCRDName),
		kubectl("delete", "namespace", jobSetNamespace),
		DisableJobSetEnvVar)
}

func (c *Client) installJobSetCRD(jobSetManifestsURL string) error {
	if err := c.checkNoLiveJobSetObjects(); err != nil {
		return err
	}

	manifestBytes, err := c.downloadManifests(jobSetManifestsURL)
	if err != nil {
		return err
	}

	cleanedManifests, err := c.cleanJobSetManifests(manifestBytes)
	if err != nil {
		return err
	}

	manifestPath, err := writeGeneratedManifest(cleanedManifests, scopedManifestFile("jobset", c.KubeContext))
	if err != nil {
		return err
	}
	if err := c.applyManifestFile(manifestPath); err != nil {
		return fmt.Errorf("%w\nJobSet may now be partly installed, and later runs of gcluster will not modify it. To finish the installation, run:\n  %s",
			err, KubectlCommandLine(c.KubeContext, "apply", "-f", manifestPath))
	}

	logging.Info("JobSet components applied successfully.")

	if err := c.waitForJobSetWebhook(); err != nil {
		return fmt.Errorf("%w\nThe JobSet manifests were applied. Later runs of gcluster will wait for the JobSet controller and will not apply the manifests again; "+
			"re-run this command once the pods in namespace %s are ready", err, jobSetNamespace)
	}
	return nil
}

// checkNoLiveJobSetObjects fails unless every JobSet controller Deployment and Service in jobset-system is
// NotFound, so gcluster never applies manifests over leftover or concurrently created objects whose
// selectors could differ.
func (c *Client) checkNoLiveJobSetObjects() error {
	kc, err := c.RequireKubeClient()
	if err != nil {
		return err
	}
	for _, o := range jobSetObjectsWithSelectors {
		_, err := kc.GetResource(o.gvr, jobSetNamespace, o.name)
		switch {
		case apierrors.IsNotFound(err):
		case err == nil:
			return fmt.Errorf("JobSet is only partly installed: %s %s/%s already exists, so applying the JobSet manifest could change existing selectors or controller pods. gcluster made no changes. "+
				"Remove the remaining objects in namespace %s (for example with '%s', or by uninstalling its Helm release) before re-running, or ask your cluster administrator",
				o.kind, jobSetNamespace, o.name, jobSetNamespace, KubectlCommandLine(c.KubeContext, "delete", "namespace", jobSetNamespace))
		default:
			return fmt.Errorf("failed to check whether JobSet %s %s/%s already exists (gcluster made no changes): %w", o.kind, jobSetNamespace, o.name, err)
		}
	}
	return nil
}

// scopedManifestFile names a generated add-on manifest after the kube context, so an install on another
// cluster cannot overwrite the file that the recovery command of a failed install applies.
func scopedManifestFile(prefix, kubeContext string) string {
	if kubeContext == "" {
		return prefix + ".yaml"
	}
	return prefix + "-" + strings.Map(func(r rune) rune {
		if r == '.' || r == '-' || r == '_' || ('a' <= r && r <= 'z') || ('A' <= r && r <= 'Z') || ('0' <= r && r <= '9') {
			return r
		}
		return '_'
	}, kubeContext) + ".yaml"
}

// waitForJobSetWebhook waits for the controller that installJobSetCRD applied, then for a ready webhook endpoint.
func (c *Client) waitForJobSetWebhook() error {
	logging.Info("Waiting up to 10 minutes for the JobSet controller to roll out...")
	res := c.Kubectl("rollout", "status", "deployment/"+jobSetControllerManagerName, "-n", jobSetNamespace, "--timeout=600s")
	if res.ExitCode != 0 {
		return fmt.Errorf("the JobSet controller did not become ready: %s\n%s", strings.TrimSpace(res.Stderr+"\n"+res.Stdout), c.diagnoseJobSetWebhook())
	}
	return c.waitForJobSetWebhookEndpoints()
}

// waitForJobSetWebhookEndpoints polls the JobSet webhook Service until it has a ready endpoint. It works
// for any installation method because it does not depend on the controller Deployment's name.
func (c *Client) waitForJobSetWebhookEndpoints() error {
	return c.pollJobSetWebhookEndpoints(0, time.Now(), false, nil)
}

func (c *Client) pollJobSetWebhookEndpoints(startAttempt int, start time.Time, everRead bool, lastErr error) error {
	lastLog := start
	for attempt := startAttempt; attempt < jobSetWebhookPollAttempts; attempt++ {
		if attempt > 0 {
			if time.Since(start)+jobSetWebhookPollInterval >= jobSetWebhookWaitTimeout {
				break
			}
			c.Sleep(jobSetWebhookPollInterval)
		}
		ready, _, err := c.checkServiceEndpointsReady(jobSetNamespace, jobSetWebhookServiceName)
		if err != nil && !errors.Is(err, errEndpointsUnreadable) {
			return err
		}
		if ready {
			if attempt > 0 {
				logging.Info("JobSet webhook is ready after %s.", time.Since(start).Round(time.Second))
			}
			return nil
		}
		everRead = everRead || err == nil
		lastErr = err
		if attempt == 0 {
			logging.Info("Service %s/%s has no ready endpoint yet; the JobSet controller may be starting or restarting. Waiting up to %s...",
				jobSetNamespace, jobSetWebhookServiceName, jobSetWebhookWaitTimeout)
		} else if time.Since(lastLog) >= jobSetWaitLogInterval {
			lastLog = time.Now()
			logging.Info("Still waiting for a ready endpoint on Service %s/%s (%s elapsed)%s",
				jobSetNamespace, jobSetWebhookServiceName, time.Since(start).Round(time.Second), lastReadFailure(err))
		}
	}
	return c.jobSetWebhookTimeoutError(time.Since(start), everRead, lastErr)
}

// jobSetWebhookTimeoutError explains why the wait for a ready JobSet webhook endpoint ended. When no read
// ever succeeded, it skips the diagnosis, whose reads would most likely fail the same way.
func (c *Client) jobSetWebhookTimeoutError(elapsed time.Duration, everRead bool, lastErr error) error {
	elapsed = elapsed.Round(time.Second)
	if !everRead {
		return fmt.Errorf("could not read the endpoints of Service %s/%s for %s (last error: %v). Check your connection to the cluster and your credentials, then re-run the command",
			jobSetNamespace, jobSetWebhookServiceName, elapsed, lastErr)
	}
	return fmt.Errorf("the JobSet webhook Service %s/%s has no ready endpoint after %s%s. Until it has one, the JobSet admission webhooks (failurePolicy: Fail) "+
		"reject every JobSet create or update and every JobSet pod creation in the cluster, including restarts of running JobSets.\n%s",
		jobSetNamespace, jobSetWebhookServiceName, elapsed, lastReadFailure(lastErr), c.diagnoseJobSetWebhook())
}

func lastReadFailure(err error) string {
	if err == nil {
		return ""
	}
	return fmt.Sprintf("; the last read failed: %v", err)
}

// checkServiceEndpointsReady reports whether a Service has a ready endpoint. A Forbidden read counts as
// ready, like the other RBAC-tolerant checks; client-init and 401 auth errors fail fast unwrapped, while
// transient API read errors wrap errEndpointsUnreadable so webhook polling retries them.
func (c *Client) checkServiceEndpointsReady(namespace, service string) (ready, forbidden bool, err error) {
	kc, err := c.RequireKubeClient()
	if err != nil {
		return false, false, err
	}
	ready, forbidden, err = probeServiceEndpointsReadyWithClient(kc, namespace, service)
	if forbidden {
		logging.Warn("Insufficient RBAC permissions to read %s endpoints in %s (403 Forbidden). Skipping endpoint readiness check.", service, namespace)
	}
	return ready, forbidden, err
}

func probeServiceEndpointsReadyWithClient(kc KubeClient, namespace, service string) (ready, forbidden bool, err error) {
	items, err := kc.ListResources(EndpointSliceGVR, namespace, "kubernetes.io/service-name="+service, "")
	if err != nil {
		if IsForbiddenError(err) {
			return true, true, nil
		}
		if apierrors.IsUnauthorized(err) {
			return false, false, fmt.Errorf("failed to list EndpointSlices of Service %s/%s: %w", namespace, service, err)
		}
		return false, false, fmt.Errorf("%w: failed to list EndpointSlices of Service %s/%s: %w", errEndpointsUnreadable, namespace, service, err)
	}
	for i := range items {
		es, decErr := DecodeUnstructured[discoveryv1.EndpointSlice](&items[i])
		if decErr != nil {
			return false, false, fmt.Errorf("failed to parse EndpointSlices of Service %s/%s: %w", namespace, service, decErr)
		}
		if endpointSliceHasReadyEndpoint(es) {
			return true, false, nil
		}
	}
	return false, false, nil
}

func endpointSliceHasReadyEndpoint(es *discoveryv1.EndpointSlice) bool {
	for _, ep := range es.Endpoints {
		// discovery/v1 treats an omitted or null conditions.ready as ready.
		if (ep.Conditions.Ready == nil || *ep.Conditions.Ready) && len(ep.Addresses) > 0 {
			return true
		}
	}
	return false
}

// diagnoseJobSetWebhook explains, on a best-effort basis, why the JobSet webhook Service has no ready endpoint.
func (c *Client) diagnoseJobSetWebhook() string {
	res := c.Kubectl("get", "service", jobSetWebhookServiceName, "-n", jobSetNamespace, "-o", "jsonpath={.spec.selector}", KubectlReadTimeout)
	if res.ExitCode != 0 {
		return fmt.Sprintf("(diagnostics unavailable: %s)", strings.TrimSpace(res.Stderr))
	}
	selector := map[string]string{}
	if out := strings.TrimSpace(res.Stdout); out != "" {
		if err := json.Unmarshal([]byte(out), &selector); err != nil {
			return fmt.Sprintf("(diagnostics unavailable: %v)", err)
		}
	}
	if len(selector) == 0 {
		return fmt.Sprintf("Diagnostics: Service %s/%s has no selector.", jobSetNamespace, jobSetWebhookServiceName)
	}
	res = c.Kubectl("get", "pods", "-n", jobSetNamespace, "-o", "json", KubectlReadTimeout)
	if res.ExitCode != 0 {
		return fmt.Sprintf("(diagnostics unavailable: %s)", strings.TrimSpace(res.Stderr))
	}
	var pods corev1.PodList
	if err := json.Unmarshal([]byte(res.Stdout), &pods); err != nil {
		return fmt.Sprintf("(diagnostics unavailable: %v)", err)
	}
	return fmt.Sprintf("%s\nTo investigate, run:\n  %s\n  %s", describeJobSetPods(selector, pods.Items),
		KubectlCommandLine(c.KubeContext, "-n", jobSetNamespace, "get", "deployments,services,pods", "-o", "wide", "--show-labels"),
		KubectlCommandLine(c.KubeContext, "-n", jobSetNamespace, "describe", "pods"))
}

// describeJobSetPods reports which pods in the JobSet namespace match the webhook Service selector.
func describeJobSetPods(selector map[string]string, pods []corev1.Pod) string {
	sel := labels.SelectorFromSet(selector)
	matched := 0
	for _, p := range pods {
		if sel.Matches(labels.Set(p.Labels)) {
			matched++
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Diagnostics: Service %s/%s selects %s; %d of %d pods in %s match.", jobSetNamespace, jobSetWebhookServiceName, sel, matched, len(pods), jobSetNamespace)
	for _, p := range pods {
		podLabels := labels.Set(p.Labels)
		problem := podProblem(p)
		if problem != "" {
			problem += "; "
		}
		fmt.Fprintf(&b, "\n  - %s: %sphase=%s, ready=%t, matches selector=%t, labels=%s", p.Name, problem, p.Status.Phase, podReady(p), sel.Matches(podLabels), podLabels)
	}
	switch {
	case len(pods) == 0:
		fmt.Fprintf(&b, "\nNo pods are running in namespace %s.", jobSetNamespace)
	case matched == 0:
		b.WriteString("\nNo pod matches the Service selector. This usually means a JobSet manifest was only partly applied (the Service selector changed but the controller Deployment did not). " +
			"A cluster administrator can restore the webhook by setting the selector of the JobSet Services to the controller Deployment's selector.")
	}
	return b.String()
}

func podReady(p corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// podProblem names the first waiting init or app container with its image, or else why the pod is not scheduled.
func podProblem(p corev1.Pod) string {
	if msg := waitingContainerProblem("init container", p.Status.InitContainerStatuses); msg != "" {
		return msg
	}
	if msg := waitingContainerProblem("container", p.Status.ContainerStatuses); msg != "" {
		return msg
	}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
			return fmt.Sprintf("%s (%s)", c.Reason, c.Message)
		}
	}
	return ""
}

func waitingContainerProblem(kind string, statuses []corev1.ContainerStatus) string {
	for _, cs := range statuses {
		if w := cs.State.Waiting; w != nil && w.Reason != "" {
			detail := fmt.Sprintf("%s %s, image %s", kind, cs.Name, cs.Image)
			if w.Message != "" {
				detail += ": " + w.Message
			}
			return fmt.Sprintf("%s (%s)", w.Reason, detail)
		}
	}
	return ""
}

// missingPermissions returns the cluster-scoped checks denied by SelfSubjectAccessReview,
// formatted as 'verb resource'. Namespace is empty so namespaced RoleBindings do not count.
// Client initialization and API/evaluation errors fail fast instead of being reported as denied.
func (c *Client) missingPermissions(checks []permissionCheck) ([]string, error) {
	kc, err := c.RequireKubeClient()
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, chk := range checks {
		allowed, err := kc.CheckAccess(context.Background(), chk.verb, chk.gr.Group, chk.gr.Resource, "")
		if err != nil {
			return nil, fmt.Errorf("failed to check permission '%s %s': %w", chk.verb, chk.gr.String(), err)
		}
		if !allowed {
			missing = append(missing, fmt.Sprintf("'%s %s'", chk.verb, chk.gr.String()))
		}
	}
	return missing, nil
}

func validateManifestDownloadURL(u *url.URL) error {
	if u == nil || !strings.EqualFold(u.Scheme, "https") || u.User != nil {
		return fmt.Errorf("manifest download URL must use https without userinfo")
	}
	if !allowedManifestHosts[strings.ToLower(u.Host)] {
		return fmt.Errorf("manifest download host %q is not in the allowlist", u.Host)
	}
	return nil
}

func manifestCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxManifestRedirects {
		return fmt.Errorf("stopped after %d redirects", maxManifestRedirects)
	}
	return validateManifestDownloadURL(req.URL)
}

func (c *Client) expectedManifestSHA256(rawURL string) (string, error) {
	raw, ok := c.ManifestSHA256[rawURL]
	if !ok {
		raw = pinnedManifestSHA256[rawURL]
	}
	expected := strings.ToLower(strings.TrimSpace(raw))
	if expected == "" {
		return "", fmt.Errorf("no pinned SHA-256 digest configured for manifest URL %q; pre-install custom controller versions on the cluster", rawURL)
	}
	return expected, nil
}

func (c *Client) getHTTPClient() HTTPClient {
	c.httpOnce.Do(func() {
		if c.HTTPClient == nil {
			c.HTTPClient = &http.Client{
				Timeout:       30 * time.Second,
				CheckRedirect: manifestCheckRedirect,
			}
		}
	})
	return c.HTTPClient
}

func (c *Client) downloadManifests(rawURL string) ([]byte, error) {
	if c.isOfflineForAddons() {
		return nil, fmt.Errorf("cannot download %s %s; pre-install the controller manifests on the cluster first", rawURL, c.airGapReason())
	}
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid manifest URL %q: %w", rawURL, err)
	}
	if err := validateManifestDownloadURL(parsedURL); err != nil {
		return nil, fmt.Errorf("rejected manifest URL %q: %w", rawURL, err)
	}
	expectedSHA256, err := c.expectedManifestSHA256(rawURL)
	if err != nil {
		return nil, err
	}

	logging.Info("Downloading manifests from %s", rawURL)
	resp, err := c.getHTTPClient().Get(rawURL)
	if err != nil {
		return nil, fmt.Errorf("failed to download manifests: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to download manifests: received status code %d", resp.StatusCode)
	}

	manifestBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestDownloadBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read manifests: %w", err)
	}
	if int64(len(manifestBytes)) > maxManifestDownloadBytes {
		return nil, fmt.Errorf("manifest download from %s exceeded maximum allowed size of %d bytes", rawURL, maxManifestDownloadBytes)
	}
	sum := sha256.Sum256(manifestBytes)
	if gotSHA256 := hex.EncodeToString(sum[:]); gotSHA256 != expectedSHA256 {
		return nil, fmt.Errorf("manifest SHA-256 mismatch for %s: got %s, want %s", rawURL, gotSHA256, expectedSHA256)
	}
	return manifestBytes, nil
}

func (c *Client) cleanJobSetManifests(manifestBytes []byte) ([]byte, error) {
	logging.Info("Cleaning JobSet manifests (removing description fields)...")
	return c.cleanAndProcessManifests(manifestBytes, func(data map[interface{}]interface{}) {
		c.injectTolerationsAndLabels(data)
	})
}

func isManifestObject(doc interface{}) (map[interface{}]interface{}, bool) {
	data, ok := doc.(map[interface{}]interface{})
	if !ok {
		return nil, false
	}
	apiVer, _ := data["apiVersion"].(string)
	kind, _ := data["kind"].(string)
	return data, strings.TrimSpace(apiVer) != "" && strings.TrimSpace(kind) != ""
}

func (c *Client) cleanAndProcessManifests(manifestBytes []byte, processFn func(map[interface{}]interface{})) ([]byte, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(manifestBytes))
	var cleanedManifests bytes.Buffer

	for {
		var doc interface{}
		if err := decoder.Decode(&doc); err != nil {
			if err == io.EOF {
				break
			}
			return nil, fmt.Errorf("failed to decode YAML document: %w", err)
		}
		if doc == nil {
			continue
		}
		data, ok := isManifestObject(doc)
		if !ok {
			return nil, fmt.Errorf("failed to decode YAML document: expected Kubernetes manifest object with apiVersion and kind")
		}
		removeDescriptionFields(data)
		if processFn != nil {
			processFn(data)
		}
		cleanedBytes, err := yaml.Marshal(data)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal cleaned YAML: %w", err)
		}
		cleanedManifests.Write(cleanedBytes)
		cleanedManifests.WriteString("---\n")
	}
	if cleanedManifests.Len() == 0 {
		return nil, fmt.Errorf("failed to decode YAML document: manifest stream is empty")
	}
	return cleanedManifests.Bytes(), nil
}

func (c *Client) injectTolerationsAndLabels(data map[interface{}]interface{}) {
	podSpec, template, ok := matchDeploymentPodSpec(data, jobSetControllerManagerName, jobSetHelmControllerName)
	if !ok {
		return
	}
	c.appendControllerTolerations(podSpec)

	if podMeta, ok := template["metadata"].(map[interface{}]interface{}); ok {
		lbls, ok := podMeta["labels"].(map[interface{}]interface{})
		if !ok {
			lbls = make(map[interface{}]interface{})
			podMeta["labels"] = lbls
		}
		lbls["app.kubernetes.io/instance"] = "jobset"
		lbls["app.kubernetes.io/name"] = "jobset"
		lbls["control-plane"] = "controller-manager"
		lbls["app.kubernetes.io/component"] = "controller-manager"
	}
}

func matchDeploymentPodSpec(data map[interface{}]interface{}, deployNames ...string) (podSpec, template map[interface{}]interface{}, ok bool) {
	kind, ok := data["kind"].(string)
	if !ok || kind != "Deployment" {
		return nil, nil, false
	}
	meta, ok := data["metadata"].(map[interface{}]interface{})
	if !ok {
		return nil, nil, false
	}
	name, ok := meta["name"].(string)
	if !ok || !slices.Contains(deployNames, name) {
		return nil, nil, false
	}
	spec, ok := data["spec"].(map[interface{}]interface{})
	if !ok {
		return nil, nil, false
	}
	template, ok = spec["template"].(map[interface{}]interface{})
	if !ok {
		return nil, nil, false
	}
	podSpec, ok = template["spec"].(map[interface{}]interface{})
	return podSpec, template, ok
}

func (c *Client) discoveredControllerGPUResources() []string {
	if c == nil || c.Inventory == nil {
		return nil
	}
	seen := make(map[string]struct{})
	for _, name := range c.Inventory.PoolNames {
		pool := c.Inventory.Pools[name]
		if !pool.IsGPU {
			continue
		}
		res := normalizeGPUResourceOrKeep(pool.GPUResourceName)
		if res == "" || res == ResourceNVIDIAGPU || strings.EqualFold(res, GKESystemTaintKey) {
			continue
		}
		seen[res] = struct{}{}
	}
	if len(seen) == 0 {
		return nil
	}
	return slices.Sorted(maps.Keys(seen))
}

func hasNoScheduleExistsToleration(existing []interface{}, key string) bool {
	for _, raw := range existing {
		m, ok := raw.(map[interface{}]interface{})
		if !ok {
			continue
		}
		k, _ := m["key"].(string)
		op, _ := m["operator"].(string)
		eff, _ := m["effect"].(string)
		val, _ := m["value"].(string)
		if k == key && op == "Exists" && (eff == "" || eff == "NoSchedule") && val == "" {
			return true
		}
	}
	return false
}

func (c *Client) appendControllerTolerations(podSpec map[interface{}]interface{}) {
	if podSpec == nil {
		return
	}
	keys := []string{ResourceNVIDIAGPU, GKESystemTaintKey}
	keys = append(keys, c.discoveredControllerGPUResources()...)

	existing, _ := podSpec["tolerations"].([]interface{})
	result := append([]interface{}(nil), existing...)
	for _, key := range keys {
		if key == "" || hasNoScheduleExistsToleration(result, key) {
			continue
		}
		result = append(result, map[interface{}]interface{}{
			"key":      key,
			"operator": "Exists",
			"effect":   "NoSchedule",
		})
	}
	podSpec["tolerations"] = result
}

// ApplyManifests saves manifests under ~/.gcluster/generated and applies them in-process via
// Server-Side Apply. A non-empty namespace places objects without metadata.namespace into that
// namespace (matching `kubectl apply -n`); cluster-scoped or self-namespaced manifests pass "".
func (c *Client) ApplyManifests(manifests []byte, filename, namespace string) error {
	logging.Info("Applying manifests for %s...", filename)
	if _, err := writeGeneratedManifest(manifests, filename); err != nil {
		return err
	}
	_, err := c.applyManifestYAML(manifests, namespace)
	return err
}

// ensureGeneratedManifestDir creates and returns ~/.gcluster/generated.
func ensureGeneratedManifestDir() (string, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to get user home directory: %w", err)
	}
	stateDir := filepath.Join(homeDir, ".gcluster", "generated")
	if err := os.MkdirAll(stateDir, 0755); err != nil {
		return "", fmt.Errorf("failed to create directory for generated manifests at %q. Please check your file system permissions for this path: %w", stateDir, err)
	}
	return stateDir, nil
}

func validateGeneratedManifestFilename(filename string) error {
	if filename == "" || filename == "." || filename == ".." || filepath.Base(filename) != filename || strings.ContainsAny(filename, `/\`) {
		return fmt.Errorf("invalid generated manifest filename %q", filename)
	}
	return nil
}

// writeGeneratedManifest saves manifests as ~/.gcluster/generated/<filename> and returns the file's path.
func writeGeneratedManifest(manifests []byte, filename string) (string, error) {
	if err := validateGeneratedManifestFilename(filename); err != nil {
		return "", err
	}
	stateDir, err := ensureGeneratedManifestDir()
	if err != nil {
		return "", err
	}
	filePath := filepath.Join(stateDir, filename)
	if err := writePrivateOutputFile(filePath, manifests); err != nil {
		return "", fmt.Errorf("failed to write manifests to %s: %w", filePath, err)
	}
	logging.Info("Manifests saved to %s", filePath)
	return filePath, nil
}

// ReplaceManifests writes manifests to a unique temporary file under ~/.gcluster/generated
// and executes `kubectl replace -f` so concurrent submissions do not overwrite each other's payload.
func (c *Client) ReplaceManifests(manifests []byte, filename string) error {
	if err := validateGeneratedManifestFilename(filename); err != nil {
		return err
	}
	logging.Info("Replacing manifests for %s...", filename)
	stateDir, err := ensureGeneratedManifestDir()
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(stateDir, "replace-*-"+filename)
	if err != nil {
		return fmt.Errorf("failed to create temporary manifest file for %s: %w", filename, err)
	}
	filePath := tmp.Name()
	defer func() { _ = os.Remove(filePath) }()
	if _, err := tmp.Write(manifests); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to write manifests to %s: %w", filePath, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("failed to close temporary manifest file %s: %w", filePath, err)
	}
	res := c.Kubectl("replace", "-f", filePath, kubectlWriteTimeout)
	if res.ExitCode != 0 {
		return kubectlCommandError("kubectl replace failed", res)
	}
	logging.Info("Manifests replaced successfully.")
	return nil
}

func removeDescriptionFields(data map[interface{}]interface{}) {
	for key, value := range data {
		if key == "description" {
			delete(data, key)
			continue
		}
		if subMap, ok := value.(map[interface{}]interface{}); ok {
			removeDescriptionFields(subMap)
		} else if subList, ok := value.([]interface{}); ok {
			for _, item := range subList {
				if itemMap, ok := item.(map[interface{}]interface{}); ok {
					removeDescriptionFields(itemMap)
				}
			}
		}
	}
}

// IsInteractive reports whether the current session has an interactive terminal (TTY).
func (c *Client) IsInteractive() bool {
	if c.IsInteractiveFunc != nil {
		return c.IsInteractiveFunc()
	}
	return shell.IsInteractive()
}

func (c *Client) readPromptLine(prompt string) (string, bool) {
	if c.PromptLineFunc != nil {
		return c.PromptLineFunc(prompt)
	}
	return shell.PromptLine(prompt)
}

func (c *Client) IsAirGapped() bool {
	return shell.IsAirGappedEnv(c.Getenv())
}

func (c *Client) airGapReason() string {
	if c.IsEnvTruthy(shell.AirGappedEnvVar) {
		return fmt.Sprintf("when %s is enabled", shell.AirGappedEnvVar)
	}
	return "in an air-gapped or offline environment"
}

func (c *Client) isOfflineForAddons() bool {
	return c.IsAirGapped() || (c.githubProbed && !c.githubOnline)
}

func (c *Client) IsConnected() bool {
	if c.IsAirGapped() {
		return false
	}
	if c.githubProbed {
		return c.githubOnline
	}
	logging.Info("Checking outbound connectivity to %s...", githubConnectivityProbeURL)
	if c.Connectivity != nil && c.Connectivity.Probe != nil {
		c.githubOnline = c.Connectivity.Probe(context.Background())
	} else {
		c.githubOnline = probeURLConnectivity(context.Background(), githubConnectivityProbeURL, connectivityProbeTimeout, defaultConnectivityProbeRetryDelay)
	}
	c.githubProbed = true
	return c.githubOnline
}

func isAllowedConnectivityProbeHost(host, initialHost string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	init := strings.ToLower(strings.TrimSpace(initialHost))
	if h == "" {
		return false
	}
	return (init != "" && h == init) ||
		h == "github.com" || strings.HasSuffix(h, ".github.com") ||
		h == "githubusercontent.com" || strings.HasSuffix(h, ".githubusercontent.com")
}

func probeURLConnectivity(ctx context.Context, rawURL string, timeout, retryDelay time.Duration) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	initialHost := parsed.Hostname()
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 && retryDelay > 0 {
			timer := time.NewTimer(retryDelay)
			select {
			case <-probeCtx.Done():
				timer.Stop()
				return false
			case <-timer.C:
			}
		}
		online, retryable := probeURLConnectivityOnce(probeCtx, rawURL, initialHost)
		if online {
			return true
		}
		if !retryable {
			return false
		}
	}
	return false
}

func probeURLConnectivityOnce(ctx context.Context, rawURL, initialHost string) (online, retryable bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, rawURL, nil)
	if err != nil {
		return false, false
	}
	tr := &http.Transport{Proxy: http.ProxyFromEnvironment}
	defer tr.CloseIdleConnections()
	client := &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return checkConnectivityProbeRedirect(req, via, initialHost)
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, false
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusBadRequest {
		return true, false
	}
	return false, resp.StatusCode >= http.StatusInternalServerError
}

func checkConnectivityProbeRedirect(req *http.Request, via []*http.Request, initialHost string) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if len(via) > 0 && strings.EqualFold(via[len(via)-1].URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
		return fmt.Errorf("refusing redirect scheme downgrade from https to %q", req.URL.Scheme)
	}
	if !isAllowedConnectivityProbeHost(req.URL.Hostname(), initialHost) {
		return fmt.Errorf("redirect to untrusted host %q", req.URL.Hostname())
	}
	return nil
}

// ProbeAPIGroupOnForbidden checks /apis/<group> when a privileged CRD/namespace GET returns 403 Forbidden.
// Returns (present, checked). When kubeContext is unset or discovery fails, checked is false so callers
// retain their conservative 403 assumption.
func (c *Client) ProbeAPIGroupOnForbidden(group string) (present, checked bool) {
	if strings.TrimSpace(c.KubeContext) == "" {
		return false, false
	}
	ok, err := c.hasAPIGroupVersion(group)
	if err != nil {
		return false, false
	}
	return ok, true
}

// isJobSetAPIAbsent reports whether err indicates the JobSet API/object is absent, including
// namespace-scoped 403 Forbidden responses confirmed absent via non-privileged /apis/jobset.x-k8s.io discovery.
func (c *Client) isJobSetAPIAbsent(err error) bool {
	if IsNotFoundOrNoMatchError(err) {
		return true
	}
	if !IsForbiddenError(err) {
		return false
	}
	if c.jobSetAPIProbed && c.jobSetAPIContext == c.KubeContext {
		return !c.jobSetAPIPresent
	}
	present, checked := c.ProbeAPIGroupOnForbidden("jobset.x-k8s.io")
	if !checked {
		return false
	}
	c.jobSetAPIProbed = true
	c.jobSetAPIPresent = present
	c.jobSetAPIContext = c.KubeContext
	return !present
}

// HasKueueInstalled checks the non-privileged /apis/kueue.x-k8s.io discovery endpoint.
// Unexpected errors fail open so Kueue diagnostics are not silently hidden from RBAC-restricted users.
func (c *Client) HasKueueInstalled() bool {
	if !c.KueueEnabled() {
		return false
	}
	present, err := c.hasAPIGroupVersion(KueueAPIGroup)
	if err != nil {
		return true
	}
	return present
}

// HasJobSetInstalled checks the non-privileged /apis/jobset.x-k8s.io discovery endpoint when JobSet is not disabled.
// Unexpected errors fail open so JobSet diagnostics are not silently hidden from RBAC-restricted users.
func (c *Client) HasJobSetInstalled() bool {
	if !c.JobSetEnabled() {
		return false
	}
	present, err := c.hasAPIGroupVersion("jobset.x-k8s.io")
	if err != nil {
		return true
	}
	return present
}

func resolveForbiddenAddonPresence(check forbiddenAddonCheck) (bool, bool) {
	if !check.apiGroupPresent {
		return check.crdPresent && !check.crdForbidden, check.compPresent && !check.compForbidden
	}
	return check.crdPresent || check.crdForbidden, check.compPresent || check.compForbidden
}

// ProbeDeployment fetches and decodes a Deployment via KubeClient without logging.
// A 404/NoMatch returns (nil, false, false, nil); a 403 Forbidden returns (nil, true, true, nil).
func ProbeDeployment(kc KubeClient, namespace, name string) (dep *appsv1.Deployment, exists, forbidden bool, err error) {
	obj, err := kc.GetResource(DeploymentGVR, namespace, name)
	switch {
	case err == nil:
		dep, decErr := DecodeUnstructured[appsv1.Deployment](obj)
		if decErr != nil {
			return nil, true, false, fmt.Errorf("failed to decode deployment %s/%s: %w", namespace, name, decErr)
		}
		return dep, true, false, nil
	case IsNotFoundOrNoMatchError(err):
		return nil, false, false, nil
	case IsForbiddenError(err):
		return nil, true, true, nil
	default:
		return nil, false, false, fmt.Errorf("failed to check deployment %s/%s: %w", namespace, name, err)
	}
}

// ExtractControllerVersion extracts the controller version from dep, preferring the
// image tag parsed via ParseImageRef (selecting container "manager", then a container
// matching imageHint by image leaf or container name, or the sole container when
// unambiguous) and falling back to the app.kubernetes.io/version label when no
// controller image tag can be determined.
func ExtractControllerVersion(dep *appsv1.Deployment, imageHint string) (string, error) {
	if dep == nil {
		return "", fmt.Errorf("deployment object is nil")
	}
	containers := dep.Spec.Template.Spec.Containers
	if len(containers) == 0 {
		return "", fmt.Errorf("no containers found in deployment")
	}
	image := selectControllerContainerImage(containers, imageHint)
	if parsed, ok := ParseImageRef(image); ok && parsed.Tag != "" {
		return parsed.Tag, nil
	}
	if ver := controllerVersionFromLabels(dep); ver != "" {
		return ver, nil
	}
	if image == "" {
		return "", fmt.Errorf("no controller image matched %q in deployment", imageHint)
	}
	return "", fmt.Errorf("no tag found in controller image: %s", image)
}

func selectControllerContainerImage(containers []corev1.Container, imageHint string) string {
	hint := strings.ToLower(strings.TrimSpace(imageHint))
	var leafMatch, nameMatch string
	for _, ct := range containers {
		img := strings.TrimSpace(ct.Image)
		if ct.Name == "manager" && img != "" {
			return img
		}
		if hint == "" || img == "" {
			continue
		}
		if leafMatch == "" && imageLeafMatchesHint(img, hint) {
			leafMatch = img
		} else if nameMatch == "" && strings.Contains(strings.ToLower(ct.Name), hint) {
			nameMatch = img
		}
	}
	if matched := cmp.Or(leafMatch, nameMatch); matched != "" {
		return matched
	}
	if len(containers) == 1 {
		return strings.TrimSpace(containers[0].Image)
	}
	return ""
}

func imageLeafMatchesHint(image, hint string) bool {
	parsed, ok := ParseImageRef(image)
	if !ok {
		return false
	}
	return strings.Contains(strings.ToLower(path.Base(parsed.Repo)), hint)
}

func controllerVersionFromLabels(dep *appsv1.Deployment) string {
	if v := strings.TrimSpace(dep.Labels[appVersionLabel]); v != "" {
		return v
	}
	return strings.TrimSpace(dep.Spec.Template.Labels[appVersionLabel])
}

// probeJobSetVersionWithClient reads the installed JobSet controller version from
// jobset-controller-manager, falling back to Helm's jobset-controller strictly on 404.
// Because JobSet presence is already established by CRD + Service/EndpointSlice, any
// probe, decode, or parsing error degrades to "" ("version unknown").
func probeJobSetVersionWithClient(kc KubeClient) string {
	dep, exists, forbidden, err := ProbeDeployment(kc, jobSetNamespace, jobSetControllerManagerName)
	if !exists && !forbidden && err == nil {
		dep, _, _, err = ProbeDeployment(kc, jobSetNamespace, jobSetHelmControllerName)
	}
	if err != nil || dep == nil {
		return ""
	}
	ver, err := ExtractControllerVersion(dep, "jobset")
	if err != nil {
		return ""
	}
	return ver
}

func (c *Client) classifyJobSetRaw(kc KubeClient) (jobSetRawProbe, error) {
	crdExists, crdForbidden, err := ProbeGVRResourceExists(kc, CRDGVR, "crd", jobSetCRDName, "")
	if err != nil {
		return jobSetRawProbe{}, fmt.Errorf("failed to check for the JobSet CRD: %w", err)
	}
	if !crdExists {
		serviceExists, svcForbidden, err := ProbeGVRResourceExists(kc, ServiceGVR, "service", jobSetWebhookServiceName, jobSetNamespace)
		if err != nil {
			return jobSetRawProbe{}, fmt.Errorf("failed to check for the JobSet webhook Service: %w", err)
		}
		return jobSetRawProbe{
			svcExists:    serviceExists,
			svcForbidden: svcForbidden,
		}, nil
	}

	var (
		raw    jobSetRawProbe
		rawErr error
		depVer string
		wg     sync.WaitGroup
	)
	wg.Go(func() {
		if !crdForbidden {
			raw, rawErr = c.classifyJobSetWithCRD(kc)
			return
		}
		serviceExists, svcForbidden, svcErr := ProbeGVRResourceExists(kc, ServiceGVR, "service", jobSetWebhookServiceName, jobSetNamespace)
		if svcErr != nil {
			rawErr = fmt.Errorf("failed to check for the JobSet webhook Service: %w", svcErr)
			return
		}
		raw = jobSetRawProbe{
			crdExists:    true,
			crdForbidden: true,
			svcExists:    serviceExists,
			svcForbidden: svcForbidden,
		}
	})
	wg.Go(func() {
		depVer = probeJobSetVersionWithClient(kc)
	})
	wg.Wait()
	if rawErr != nil {
		return jobSetRawProbe{}, rawErr
	}
	raw.depVersion = depVer
	return raw, nil
}

func (c *Client) finalizeJobSetProbe(raw jobSetRawProbe) jobSetAddonProbe {
	var probe jobSetAddonProbe
	if raw.ready {
		if raw.epForbidden {
			logging.Warn("Insufficient RBAC permissions to read %s endpoints in %s (403 Forbidden). Skipping endpoint readiness check.", jobSetWebhookServiceName, jobSetNamespace)
		}
		if raw.svcForbidden {
			logging.Warn("Insufficient RBAC permissions to read service %s (403 Forbidden). Assuming it exists.", jobSetWebhookServiceName)
		}
		probe = raw.probe
	} else {
		probe = c.finalizeJobSetFallbackProbe(raw)
	}
	if probe.state == addonStateInstalled {
		probe.currentVersion = raw.depVersion
	}
	return probe
}

func (c *Client) finalizeJobSetFallbackProbe(raw jobSetRawProbe) jobSetAddonProbe {
	crdExists, serviceExists := raw.crdExists, raw.svcExists
	confirmedAbsent := false
	if raw.crdForbidden || raw.svcForbidden {
		if present, checked := c.ProbeAPIGroupOnForbidden("jobset.x-k8s.io"); checked {
			confirmedAbsent = !present
			crdExists, serviceExists = resolveForbiddenAddonPresence(forbiddenAddonCheck{
				apiGroupPresent: present,
				crdPresent:      crdExists,
				crdForbidden:    raw.crdForbidden,
				compPresent:     serviceExists,
				compForbidden:   raw.svcForbidden,
			})
		}
	}
	if raw.crdForbidden && !confirmedAbsent {
		logging.Warn("Insufficient RBAC permissions to read crd %s (403 Forbidden). Assuming it exists.", jobSetCRDName)
	}
	if raw.svcForbidden && !confirmedAbsent {
		logging.Warn("Insufficient RBAC permissions to read service %s (403 Forbidden). Assuming it exists.", jobSetWebhookServiceName)
	}
	return classifyJobSetPresence(crdExists, serviceExists)
}

func (c *Client) classifyJobSetWithCRD(kc KubeClient) (jobSetRawProbe, error) {
	ready, epForbidden, epErr := probeServiceEndpointsReadyWithClient(kc, jobSetNamespace, jobSetWebhookServiceName)
	if epErr != nil && !errors.Is(epErr, errEndpointsUnreadable) {
		return jobSetRawProbe{}, epErr
	}
	if ready && !epForbidden {
		return jobSetRawProbe{
			ready: true,
			probe: jobSetAddonProbe{
				state:     addonStateInstalled,
				crdExists: true,
				epReady:   true,
				checkedEP: true,
			},
		}, nil
	}
	serviceExists, svcForbidden, err := ProbeGVRResourceExists(kc, ServiceGVR, "service", jobSetWebhookServiceName, jobSetNamespace)
	if err != nil {
		return jobSetRawProbe{}, fmt.Errorf("failed to check for the JobSet webhook Service: %w", err)
	}
	if !serviceExists {
		return jobSetRawProbe{
			ready:       true,
			epForbidden: epForbidden,
			probe:       jobSetAddonProbe{state: addonStatePartial, crdExists: true},
		}, nil
	}
	return jobSetRawProbe{
		ready:        true,
		epForbidden:  epForbidden,
		svcForbidden: svcForbidden,
		probe: jobSetAddonProbe{
			state:     addonStateInstalled,
			crdExists: true,
			epReady:   ready,
			epErr:     epErr,
			checkedEP: true,
		},
	}, nil
}

func classifyJobSetPresence(crdExists, serviceExists bool) jobSetAddonProbe {
	switch {
	case crdExists && serviceExists:
		return jobSetAddonProbe{state: addonStateInstalled, crdExists: true}
	case !crdExists && !serviceExists:
		return jobSetAddonProbe{state: addonStateMissing}
	default:
		return jobSetAddonProbe{state: addonStatePartial, crdExists: crdExists}
	}
}

func (c *Client) ensureJobSetProbeReady(probe jobSetAddonProbe) error {
	if probe.checkedEP && probe.epReady {
		return nil
	}
	if probe.checkedEP {
		logging.Info("Service %s/%s has no ready endpoint yet; the JobSet controller may be starting or restarting. Waiting up to %s...",
			jobSetNamespace, jobSetWebhookServiceName, jobSetWebhookWaitTimeout)
		if err := c.pollJobSetWebhookEndpoints(1, time.Now(), probe.epErr == nil, probe.epErr); err != nil {
			return fmt.Errorf("JobSet is installed but its webhook is not ready, and gcluster did not modify the existing JobSet installation: %w", err)
		}
		return nil
	}
	if err := c.waitForJobSetWebhookEndpoints(); err != nil {
		return fmt.Errorf("JobSet is installed but its webhook is not ready, and gcluster did not modify the existing JobSet installation: %w", err)
	}
	return nil
}

// EmitAddonSummary logs one JobSet and one Kueue summary line at most once per resolved submission.
func (c *Client) EmitAddonSummary() {
	if !c.Addons.Resolved || c.Addons.summaryEmitted {
		return
	}
	c.Addons.summaryEmitted = true
	logging.Info("%s", formatAddonSummaryLine("JobSet", DisableJobSetEnvVar, c.Addons.JobSet))
	logging.Info("%s", formatAddonSummaryLine("Kueue", DisableKueueEnvVar, c.Addons.Kueue))
}

func formatAddonSummaryLine(name, disableEnvVar string, status AddonStatus) string {
	switch status.Outcome {
	case AddonOutcomeInstalled:
		if status.Version == "" {
			return fmt.Sprintf("%s: installed, version unknown", name)
		}
		return fmt.Sprintf("%s: %s (installed)", name, status.Version)
	case AddonOutcomeInstalledNow, AddonOutcomeWouldInstall:
		return fmt.Sprintf("%s: %s (%s)", name, status.Version, status.Outcome)
	case AddonOutcomeUpgraded, AddonOutcomeWouldUpgrade:
		if status.PrevVersion != "" {
			return fmt.Sprintf("%s: %s -> %s (%s)", name, status.PrevVersion, status.Version, status.Outcome)
		}
		return fmt.Sprintf("%s: %s (%s)", name, status.Version, status.Outcome)
	case AddonOutcomeNotInstalled:
		return fmt.Sprintf("%s: not installed; continuing without %s", name, name)
	case AddonOutcomeDisabled:
		return fmt.Sprintf("%s: disabled by %s", name, disableEnvVar)
	default:
		return fmt.Sprintf("%s: installed, version unknown", name)
	}
}

func buildAddonPlan(jsProbe jobSetAddonProbe, kueueProbe kueueAddonProbe, actions addonActions, policy AddonPolicy) AddonPlan {
	return AddonPlan{
		Resolved:      true,
		JobSetEnabled: jsProbe.state == addonStateInstalled || (policy.AutoInstallNonInteractive && actions.wouldInstallJobSet),
		KueueEnabled:  kueueProbe.state == addonStateInstalled || (policy.AutoInstallNonInteractive && actions.wouldInstallKueue),
		JobSet:        buildAddonStatus(jsProbe.state, jsProbe.currentVersion, DefaultJobSetVersion, actions.wouldInstallJobSet, false),
		Kueue:         buildAddonStatus(kueueProbe.state, kueueProbe.currentVersion, DefaultKueueVersion, actions.wouldInstallKueue, actions.wouldUpgradeKueue),
	}
}

func buildAddonStatus(state addonState, currentVersion, defaultVersion string, wouldInstall, wouldUpgrade bool) AddonStatus {
	switch state {
	case addonStateDisabled:
		return AddonStatus{Outcome: AddonOutcomeDisabled}
	case addonStateInstalled:
		if wouldUpgrade {
			return AddonStatus{
				Outcome:     AddonOutcomeWouldUpgrade,
				PrevVersion: currentVersion,
				Version:     defaultVersion,
			}
		}
		return AddonStatus{Outcome: AddonOutcomeInstalled, Version: currentVersion}
	case addonStateMissing:
		if wouldInstall {
			return AddonStatus{Outcome: AddonOutcomeWouldInstall, Version: defaultVersion}
		}
		return AddonStatus{Outcome: AddonOutcomeNotInstalled}
	default:
		return AddonStatus{}
	}
}

// PlanClusterAddons classifies JobSet and Kueue into {Installed, Partial, Missing, Disabled},
// fails fast on Partial installations without mutating cluster state, verifies read-only health of installed
// add-ons before prompting, and decides which add-on mutations to execute under policy.
func (c *Client) PlanClusterAddons(job *orchestrator.JobDefinition, dryRun bool, policy AddonPolicy) (AddonDecision, error) {
	jsProbe, kueueProbe, err := c.classifyBothAddons(policy)
	if err != nil {
		return AddonDecision{}, err
	}
	if err := c.verifyInstalledAddonsReadOnly(jsProbe, kueueProbe, dryRun, policy); err != nil {
		return AddonDecision{}, err
	}
	actions, err := c.decideAddonActions(job, jsProbe, kueueProbe, dryRun, policy)
	if err != nil {
		return AddonDecision{}, err
	}
	return AddonDecision{
		Plan:              buildAddonPlan(jsProbe, kueueProbe, actions, policy),
		InstallJobSet:     actions.installJobSet,
		InstallKueue:      actions.installKueue,
		UpgradeKueue:      actions.upgradeKueue,
		kueueProbe:        kueueProbe,
		kueueNeedsUpgrade: c.needsKueueUpgrade(kueueProbe, policy),
	}, nil
}

// VerifyDeferredKueueWebhook verifies Kueue webhook readiness when an outdated Kueue installation was kept
// (for example offline or when the user chose to continue without upgrading).
func (c *Client) VerifyDeferredKueueWebhook(decision AddonDecision, dryRun bool) error {
	if !dryRun && decision.kueueProbe.state == addonStateInstalled && decision.kueueNeedsUpgrade {
		return c.verifyKueueWebhookReady(decision.kueueProbe.dep, decision.kueueProbe.depForbidden)
	}
	return nil
}

// PreflightAddonMutations verifies cluster-scoped RBAC and JobSet safety preconditions before mutating add-ons.
func (c *Client) PreflightAddonMutations(decision AddonDecision) error {
	// JobSet and Kueue share addonInstallPermissionChecks, so checking once covers both add-ons
	// without running duplicate SelfSubjectAccessReview checks.
	if decision.InstallKueue || decision.UpgradeKueue {
		verb := "install"
		if decision.UpgradeKueue {
			verb = "re-install"
		}
		if err := c.checkKueuePermissions(verb, DefaultKueueVersion); err != nil {
			return err
		}
	} else if decision.InstallJobSet {
		if err := c.checkJobSetInstallPermissions(); err != nil {
			return err
		}
	}
	if decision.InstallJobSet {
		if err := c.checkNoLiveJobSetObjects(); err != nil {
			return fmt.Errorf("failed to install JobSet: %w", err)
		}
	}
	return nil
}

// resolveClusterAddons runs the full pure-Kubernetes add-on detection, decision, preflight, and install flow.
func (c *Client) resolveClusterAddons(job *orchestrator.JobDefinition, dryRun bool, policy AddonPolicy) error {
	if c.Addons.Resolved {
		return nil
	}
	decision, err := c.PlanClusterAddons(job, dryRun, policy)
	if err != nil {
		return err
	}
	if !decision.HasActions() {
		if err := c.VerifyDeferredKueueWebhook(decision, dryRun); err != nil {
			return err
		}
		c.Addons = decision.Plan
		c.EmitAddonSummary()
		return nil
	}
	if err := c.PreflightAddonMutations(decision); err != nil {
		return err
	}
	plan := decision.Plan
	if decision.UpgradeKueue {
		if err := c.UpgradeKueue(decision); err != nil {
			return err
		}
		plan.MarkKueueUpgraded(DefaultKueueVersion)
	}
	if decision.InstallKueue {
		if err := c.InstallKueue(DefaultKueueVersion); err != nil {
			return err
		}
		logging.Info("Skipping default GKE Kueue ClusterQueue/LocalQueue creation in Kubernetes mode; pass --queue with an admin-created LocalQueue to submit queued jobs.")
		plan.MarkKueueInstalled(DefaultKueueVersion)
	}
	if decision.InstallJobSet {
		if err := c.InstallJobSet(); err != nil {
			return err
		}
		plan.MarkJobSetInstalled(DefaultJobSetVersion)
	}
	c.Addons = plan
	c.EmitAddonSummary()
	return nil
}

func (c *Client) probeAddonsConcurrently(kc KubeClient, probeJS, probeKueue bool) (jobSetRawProbe, kueueRawProbe, error) {
	var (
		jsRaw    jobSetRawProbe
		kueueRaw kueueRawProbe
		jsErr    error
		kueueErr error
		wg       sync.WaitGroup
	)
	if probeJS {
		wg.Go(func() {
			jsRaw, jsErr = c.classifyJobSetRaw(kc)
		})
	}
	if probeKueue {
		wg.Go(func() {
			kueueRaw, kueueErr = c.classifyKueueRaw(kc)
		})
	}
	wg.Wait()
	if jsErr != nil {
		return jobSetRawProbe{}, kueueRawProbe{}, jsErr
	}
	if kueueErr != nil {
		return jobSetRawProbe{}, kueueRawProbe{}, kueueErr
	}
	return jsRaw, kueueRaw, nil
}

func (c *Client) classifyBothAddons(policy AddonPolicy) (jobSetAddonProbe, kueueAddonProbe, error) {
	jsDisabled := c.IsEnvTruthy(DisableJobSetEnvVar)
	kueueDisabled := c.IsEnvTruthy(DisableKueueEnvVar)
	if jsDisabled {
		logging.Info("%s is set; disabling JobSet and using standalone batch/v1 Indexed Job.", DisableJobSetEnvVar)
	}
	if kueueDisabled {
		logging.Info("%s is set; skipping Kueue queueing.", DisableKueueEnvVar)
	}
	if jsDisabled && kueueDisabled {
		return jobSetAddonProbe{state: addonStateDisabled}, kueueAddonProbe{state: addonStateDisabled}, nil
	}
	kc, err := c.RequireKubeClient()
	if err != nil {
		if !jsDisabled {
			return jobSetAddonProbe{}, kueueAddonProbe{}, fmt.Errorf("failed to check for the JobSet CRD: %w", err)
		}
		return jobSetAddonProbe{}, kueueAddonProbe{}, fmt.Errorf("failed to verify Kueue CRD status: %w", err)
	}

	jsRaw, kueueRaw, err := c.probeAddonsConcurrently(kc, !jsDisabled, !kueueDisabled)
	if err != nil {
		return jobSetAddonProbe{}, kueueAddonProbe{}, err
	}

	// Emit deferred probe logs and any 403 /apis/<group> discovery fallbacks sequentially in deterministic order.
	jsProbe := jobSetAddonProbe{state: addonStateDisabled}
	if !jsDisabled {
		jsProbe = c.finalizeJobSetProbe(jsRaw)
	}
	kueueProbe := kueueAddonProbe{state: addonStateDisabled}
	if !kueueDisabled {
		kueueProbe = c.finalizeKueueProbe(kueueRaw, policy)
	}
	if jsProbe.state == addonStatePartial {
		return jobSetAddonProbe{}, kueueAddonProbe{}, c.partialJobSetInstallError(jsProbe.crdExists)
	}
	if kueueProbe.state == addonStatePartial {
		return jobSetAddonProbe{}, kueueAddonProbe{}, c.partialKueueInstallError(kueueProbe.crdExists)
	}
	return jsProbe, kueueProbe, nil
}

func (c *Client) verifyInstalledAddonsReadOnly(jsProbe jobSetAddonProbe, kueueProbe kueueAddonProbe, dryRun bool, policy AddonPolicy) error {
	if dryRun {
		return nil
	}
	if jsProbe.state == addonStateInstalled {
		if err := c.ensureJobSetProbeReady(jsProbe); err != nil {
			return err
		}
	}
	if kueueProbe.state == addonStateInstalled && !c.needsKueueUpgrade(kueueProbe, policy) {
		return c.verifyKueueWebhookReady(kueueProbe.dep, kueueProbe.depForbidden)
	}
	return nil
}

func (c *Client) isTPUSliceManagedWorkload(job *orchestrator.JobDefinition) bool {
	if job == nil {
		return false
	}
	if strings.TrimSpace(job.NodeConstraint[tpuSliceNameLabel]) != "" {
		return true
	}
	ct := strings.TrimSpace(job.ComputeType)
	mt := strings.TrimSpace(job.MachineType)
	if ct == "" && mt == "" {
		return c.Inventory != nil && c.Inventory.TPU != nil
	}
	return c.isK8sTPURequest(ct, mt)
}

func (c *Client) shouldBypassMissingKueue(job *orchestrator.JobDefinition, kueueProbe kueueAddonProbe) bool {
	if kueueProbe.state != addonStateMissing {
		return false
	}
	return c.labelScheme() == SchemeTPUSlice && c.isTPUSliceManagedWorkload(job)
}

func (c *Client) decideAddonActions(job *orchestrator.JobDefinition, jsProbe jobSetAddonProbe, kueueProbe kueueAddonProbe, dryRun bool, policy AddonPolicy) (addonActions, error) {
	missingJobSet := jsProbe.state == addonStateMissing
	missingKueue := kueueProbe.state == addonStateMissing
	if c.shouldBypassMissingKueue(job, kueueProbe) {
		logging.Info("Kueue is not installed; continuing without Kueue (native slice scheduler handles queueing for TPU workloads on tpu-slice clusters).")
		missingKueue = false
	}
	outdatedKueue := kueueProbe.state == addonStateInstalled && c.needsKueueUpgrade(kueueProbe, policy)
	if !missingJobSet && !missingKueue && !outdatedKueue {
		return addonActions{}, nil
	}
	if dryRun {
		return c.decideDryRunAddonActions(missingJobSet, missingKueue, outdatedKueue, policy), nil
	}
	if !missingJobSet && !missingKueue {
		if !c.IsConnected() {
			logging.Warn("Installed Kueue version %s is below recommended %s, but cannot re-install Kueue %s; continuing with installed Kueue.", kueueProbe.currentVersion, DefaultKueueVersion, c.airGapReason())
			return addonActions{}, nil
		}
		return addonActions{upgradeKueue: true}, nil
	}
	return c.decideMissingAddonActions(missingAddonContext{
		missingJobSet:   missingJobSet,
		missingKueue:    missingKueue,
		outdatedKueue:   outdatedKueue,
		currentKueueVer: kueueProbe.currentVersion,
		jobSetInstalled: jsProbe.state == addonStateInstalled,
		kueueInstalled:  kueueProbe.state == addonStateInstalled,
	}, policy)
}

func (c *Client) decideDryRunAddonActions(missingJobSet, missingKueue, outdatedKueue bool, policy AddonPolicy) addonActions {
	actions := c.dryRunAddonIntent(missingJobSet, missingKueue, outdatedKueue, policy)
	fallbackJS := missingJobSet && !(policy.AutoInstallNonInteractive && actions.wouldInstallJobSet)
	fallbackKueue := missingKueue && !(policy.AutoInstallNonInteractive && actions.wouldInstallKueue)
	if fallbackJS || fallbackKueue {
		logging.Info("Dry-run mode: %s not installed; continuing with installed Kubernetes APIs without modifying cluster add-ons.", formatMissingAddonsList(fallbackJS, fallbackKueue))
	}
	return actions
}

func (c *Client) dryRunAddonIntent(missingJobSet, missingKueue, outdatedKueue bool, policy AddonPolicy) addonActions {
	if c.IsAirGapped() {
		return addonActions{}
	}
	canInstall := c.IsInteractive() || policy.AutoInstallNonInteractive
	return addonActions{
		wouldInstallJobSet: missingJobSet && canInstall,
		wouldInstallKueue:  missingKueue && canInstall && !policy.BlockKueueMutation,
		wouldUpgradeKueue:  outdatedKueue && c.IsInteractive() && !policy.BlockKueueMutation,
	}
}

func (c *Client) decideMissingAddonActions(ctx missingAddonContext, policy AddonPolicy) (addonActions, error) {
	if !c.IsInteractive() && !policy.AutoInstallNonInteractive {
		logging.Info("Non-interactive Kubernetes mode: %s not installed; continuing with installed Kubernetes APIs without mutating cluster add-ons.", formatMissingAddonsList(ctx.missingJobSet, ctx.missingKueue))
		return addonActions{}, nil
	}
	wasAirGapped := c.IsAirGapped()
	if !c.IsConnected() {
		if wasAirGapped {
			logging.Info("Air-gapped environment: %s not installed; continuing with installed Kubernetes APIs.", formatMissingAddonsList(ctx.missingJobSet, ctx.missingKueue))
		} else {
			logging.Warn("Outbound connectivity check to %s failed; continuing with installed Kubernetes APIs (%s) without installing %s.",
				githubConnectivityProbeURL, fallbackModeSummary(ctx.jobSetInstalled, ctx.kueueInstalled), formatMissingAddonsList(ctx.missingJobSet, ctx.missingKueue))
		}
		if ctx.outdatedKueue {
			logging.Warn("Installed Kueue version %s is below recommended %s, but cannot re-install Kueue %s; continuing with installed Kueue.", ctx.currentKueueVer, DefaultKueueVersion, c.airGapReason())
		}
		return addonActions{}, nil
	}
	planned := addonActions{installJobSet: ctx.missingJobSet, installKueue: ctx.missingKueue, upgradeKueue: ctx.outdatedKueue}
	if !c.IsInteractive() {
		return planned, nil
	}
	switch c.promptMissingAddons(ctx) {
	case "install":
		return planned, nil
	case "continue":
		logging.Info("Continuing with installed Kubernetes APIs without installing %s.", formatMissingAddonsList(ctx.missingJobSet, ctx.missingKueue))
		if ctx.outdatedKueue {
			logging.Warn("Installed Kueue version %s is below recommended %s; skipping Kueue re-installation and continuing with installed APIs.", ctx.currentKueueVer, DefaultKueueVersion)
		}
		return addonActions{}, nil
	default:
		return addonActions{}, fmt.Errorf("job submission canceled by user")
	}
}

func formatMissingAddonsList(missingJobSet, missingKueue bool) string {
	switch {
	case missingJobSet && missingKueue:
		return "JobSet and Kueue"
	case missingJobSet:
		return "JobSet"
	default:
		return "Kueue"
	}
}

func fallbackModeSummary(jobSetEnabled, kueueEnabled bool) string {
	switch {
	case jobSetEnabled && !kueueEnabled:
		return "JobSet without Kueue"
	case !jobSetEnabled && kueueEnabled:
		return "batch/v1 Indexed Job with Kueue"
	default:
		return "batch/v1 Indexed Job without Kueue"
	}
}

func (c *Client) promptMissingAddons(ctx missingAddonContext) string {
	missingList := formatMissingAddonsList(ctx.missingJobSet, ctx.missingKueue)
	installLabel := fmt.Sprintf("Install %s from GitHub", missingList)
	continueLabel := fmt.Sprintf("Continue with installed Kubernetes APIs (%s)", fallbackModeSummary(ctx.jobSetInstalled, ctx.kueueInstalled))
	if ctx.outdatedKueue {
		installLabel = fmt.Sprintf("Install %s from GitHub and upgrade Kueue (%s -> %s)", missingList, ctx.currentKueueVer, DefaultKueueVersion)
		continueLabel = fmt.Sprintf("Continue with installed Kubernetes APIs (%s, keeping Kueue %s)", fallbackModeSummary(ctx.jobSetInstalled, ctx.kueueInstalled), ctx.currentKueueVer)
	}
	prompt := fmt.Sprintf(
		"%s not installed on this cluster.\n"+
			"  [1] %s\n"+
			"  [2] %s\n"+
			"  [3] Cancel submission\n"+
			"Select an option [1/2/3]: ",
		missingList, installLabel, continueLabel,
	)
	for {
		answer, ok := c.readPromptLine(prompt)
		if !ok {
			return "cancel"
		}
		switch strings.ToLower(strings.TrimSpace(answer)) {
		case "1", "install":
			return "install"
		case "2", "continue":
			return "continue"
		case "3", "cancel":
			return "cancel"
		default:
			fmt.Println("Invalid selection. Please enter 1, 2, or 3.")
		}
	}
}
