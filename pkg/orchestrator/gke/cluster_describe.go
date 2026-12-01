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

// In-process GKE Container v1 REST API cluster describe client with safe
// auth-divergence, sovereign/mTLS endpoint, and active gcloud configuration handling.

package gke

import (
	"bufio"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/shell"

	"golang.org/x/oauth2"
	container "google.golang.org/api/container/v1"
	"google.golang.org/api/option"
	"google.golang.org/api/option/internaloption"
	googlehttp "google.golang.org/api/transport/http"
)

const (
	containerDefaultEndpointTemplate = "https://container.UNIVERSE_DOMAIN/"
	googleDefaultUniverseDomain      = "googleapis.com"
	containerDefaultMTLSEndpoint     = "https://container.mtls.googleapis.com/"
	maxClusterDescribeResponseBytes  = 16 << 20
	clusterDescribeMaxAttempts       = 3
	clusterDescribeRetryBaseDelay    = 250 * time.Millisecond
)

var (
	containerRESTSpec = googleRESTSpec{
		apiService:          "container",
		apiLabel:            "Container API",
		endpointTemplate:    containerDefaultEndpointTemplate,
		defaultUniverse:     googleDefaultUniverseDomain,
		mtlsEndpoint:        containerDefaultMTLSEndpoint,
		endpointOverrideEnv: "CLOUDSDK_API_ENDPOINT_OVERRIDES_CONTAINER",
		pathPrefix:          "/v1",
		scope:               container.CloudPlatformScope,
		maxResponseBytes:    maxClusterDescribeResponseBytes,
	}

	// errGKEAPIFallbackToGCloud signals that an in-process Google Cloud REST call should
	// transparently fall back to gcloud (e.g., gcloud-only identity/config overrides,
	// missing/stale ADC, or 401/403 auth divergence).
	errGKEAPIFallbackToGCloud = errors.New("fallback to gcloud CLI")

	// gcloudBypassEnvVars lists CLOUDSDK_* environment overrides that ADC does not honor;
	// when any is set, bypass the in-process API and run gcloud directly.
	gcloudBypassEnvVars = []string{
		"CLOUDSDK_AUTH_ACCESS_TOKEN",
		"CLOUDSDK_AUTH_ACCESS_TOKEN_FILE",
		"CLOUDSDK_AUTH_IMPERSONATE_SERVICE_ACCOUNT",
		"CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE",
		"CLOUDSDK_AUTH_TOKEN_HOST",
		"CLOUDSDK_CORE_ACCOUNT",
		"CLOUDSDK_ACTIVE_CONFIG_NAME",
		"CLOUDSDK_CONFIG",
		"CLOUDSDK_CORE_CUSTOM_CA_CERTS_FILE",
		"CLOUDSDK_PROXY_ADDRESS",
		"CLOUDSDK_PROXY_TYPE",
		"CLOUDSDK_BILLING_QUOTA_PROJECT",
		// Keep in gcloudBypassEnvVars (even when "false") so it still overrides GOOGLE_API_USE_CLIENT_CERTIFICATE=true.
		"CLOUDSDK_CONTEXT_AWARE_USE_CLIENT_CERTIFICATE",
	}

	// gcloudBypassBoolEnvVars lists boolean CLOUDSDK_* overrides that alter gcloud TLS/auth
	// behavior only when set to a truthy value.
	gcloudBypassBoolEnvVars = []string{
		"CLOUDSDK_AUTH_DISABLE_SSL_VALIDATION",
		"CLOUDSDK_AUTH_DISABLE_CREDENTIALS",
	}

	gkeAPIAuthFallbackMarkers = []string{
		"oauth2:",
		"auth:",
		"universe domain",
		"cannot fetch token",
		"invalid_grant",
		"reauth",
		"application default credentials",
		"could not find default credentials",
		"token expired",
		"token source",
		"unauthorized",
	}
)

func (e *gkeAPIStatusError) Error() string {
	if strings.TrimSpace(e.Message) != "" {
		return fmt.Sprintf("HTTP %d: %s", e.StatusCode, strings.TrimSpace(e.Message))
	}
	return fmt.Sprintf("HTTP %d", e.StatusCode)
}

func shouldBypassInProcessGKEAPI(getenv func(string) string) bool {
	for _, key := range gcloudBypassEnvVars {
		if strings.TrimSpace(getenv(key)) != "" {
			return true
		}
	}
	for _, key := range gcloudBypassBoolEnvVars {
		if isTruthySetting(getenv(key)) {
			return true
		}
	}
	return false
}

func defaultGCloudConfigDir() string {
	if runtime.GOOS == "windows" {
		if appData := strings.TrimSpace(os.Getenv("APPDATA")); appData != "" {
			return filepath.Join(appData, "gcloud")
		}
	}
	// Matches gcloud's POSIX path and Windows fallback when APPDATA is unset.
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".config", "gcloud")
}

// hasActiveGCloudConfigOverride inspects the active gcloud INI configuration for properties
// that alter endpoints (for apiService), identity, proxies, or TLS trust (which ADC does not read).
func hasActiveGCloudConfigOverride(configDir, apiService string) bool {
	configDir = strings.TrimSpace(configDir)
	if configDir == "" {
		return false
	}
	active, ok := readActiveGCloudConfigName(configDir)
	if !ok {
		return true
	}
	cfgPath := filepath.Join(configDir, "configurations", "config_"+active)
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	return parseGCloudConfigHasOverride(string(data), apiService)
}

func readActiveGCloudConfigName(configDir string) (string, bool) {
	data, err := os.ReadFile(filepath.Join(configDir, "active_config"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "default", true
		}
		return "", false
	}
	active := cmp.Or(strings.TrimSpace(string(data)), "default")
	if active == "." || active == ".." || strings.ContainsAny(active, `/\`) {
		return "", false
	}
	return active, true
}

func parseGCloudConfigHasOverride(content, apiService string) bool {
	section := ""
	scanner := bufio.NewScanner(strings.NewReader(content))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if hasGCloudINIPropertyOverride(section, strings.ToLower(strings.TrimSpace(key)), strings.TrimSpace(val), apiService) {
			return true
		}
	}
	return scanner.Err() != nil
}

func hasGCloudINIPropertyOverride(section, key, val, apiService string) bool {
	if val == "" {
		return false
	}
	switch section {
	case "api_endpoint_overrides":
		return apiService != "" && key == apiService
	case "core":
		if key == "universe_domain" {
			return !strings.EqualFold(val, googleDefaultUniverseDomain)
		}
		return key == "custom_ca_certs_file"
	case "auth":
		return hasGCloudAuthINIOverride(key, val)
	case "proxy":
		return key == "address" || key == "type"
	case "billing":
		return key == "quota_project"
	case "context_aware":
		return key == "use_client_certificate" && isTruthySetting(val)
	default:
		return false
	}
}

func hasGCloudAuthINIOverride(key, val string) bool {
	switch key {
	case "impersonate_service_account", "credential_file_override", "access_token_file", "token_host":
		return true
	case "disable_ssl_validation", "disable_credentials":
		return isTruthySetting(val)
	default:
		return false
	}
}

func isTruthySetting(val string) bool {
	v, ok := shell.ParseBoolEnv(val)
	return v || (!ok && strings.TrimSpace(val) != "")
}

func normalizeAPIEndpoint(raw, pathPrefix string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	return strings.TrimSuffix(trimmed, pathPrefix)
}

// buildGoogleAPIClientOptions configures raw googlehttp.NewClient with the same universe-domain,
// mTLS, and auth defaults used by generated clients while preserving raw JSON parity with gcloud.
func buildGoogleAPIClientOptions(spec googleRESTSpec, getenv func(string) string, extra []option.ClientOption) []option.ClientOption {
	opts := []option.ClientOption{
		internaloption.WithDefaultEndpointTemplate(spec.endpointTemplate),
		internaloption.WithDefaultUniverseDomain(spec.defaultUniverse),
		internaloption.WithDefaultMTLSEndpoint(spec.mtlsEndpoint),
		internaloption.EnableNewAuthLibrary(),
		option.WithScopes(spec.scope),
	}
	if spec.endpointOverrideEnv != "" {
		if ep := strings.TrimSpace(getenv(spec.endpointOverrideEnv)); ep != "" {
			opts = append(opts, option.WithEndpoint(ep))
		}
	}
	if ud := strings.TrimSpace(getenv("CLOUDSDK_CORE_UNIVERSE_DOMAIN")); ud != "" {
		opts = append(opts, option.WithUniverseDomain(ud))
	}
	return append(opts, extra...)
}

func hasIncompatibleEndpointOverridePath(raw, pathPrefix string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.RawQuery != "" || u.Fragment != "" {
		return true
	}
	cleanPath := strings.TrimRight(u.Path, "/")
	return cleanPath != "" && !strings.HasSuffix(cleanPath, pathPrefix)
}

func (d *defaultGKEClusterDescriber) clientAndEndpointFor(spec googleRESTSpec) (*http.Client, string, error) {
	getenv := d.getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	configDirFn := d.gcloudConfigDir
	if configDirFn == nil {
		configDirFn = defaultGCloudConfigDir
	}
	if shouldBypassInProcessGKEAPI(getenv) ||
		hasActiveGCloudConfigOverride(configDirFn(), spec.apiService) ||
		(spec.endpointOverrideEnv != "" && hasIncompatibleEndpointOverridePath(getenv(spec.endpointOverrideEnv), spec.pathPrefix)) {
		return nil, "", errGKEAPIFallbackToGCloud
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.httpClient != nil && d.endpoint != "" {
		return d.httpClient, d.endpoint, nil
	}

	opts := buildGoogleAPIClientOptions(spec, getenv, d.extraOpts)
	httpClient, endpoint, err := googlehttp.NewClient(context.Background(), opts...)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", errGKEAPIFallbackToGCloud, err)
	}
	endpoint = normalizeAPIEndpoint(endpoint, spec.pathPrefix)
	if endpoint == "" {
		return nil, "", fmt.Errorf("%w: empty %s endpoint", errGKEAPIFallbackToGCloud, spec.apiLabel)
	}
	httpClient = httpClientWithoutRedirects(httpClient)
	d.httpClient = httpClient
	d.endpoint = endpoint
	return httpClient, endpoint, nil
}

func httpClientWithoutRedirects(c *http.Client) *http.Client {
	cp := *c
	cp.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &cp
}

func isGKEAPIAuthFallbackError(err error) bool {
	if err == nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	var retrieveErr *oauth2.RetrieveError
	if errors.As(err, &retrieveErr) {
		return true
	}
	return containsAnyMarker(strings.ToLower(err.Error()), gkeAPIAuthFallbackMarkers)
}

func extractGoogleAPIEnvelopeMessage(body []byte) string {
	var envelope struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil {
		if msg := strings.Join(strings.Fields(envelope.Error.Message), " "); msg != "" {
			return msg
		}
	}
	return ""
}

func extractGoogleAPIErrorMessage(body []byte, status string) string {
	if msg := extractGoogleAPIEnvelopeMessage(body); msg != "" {
		return msg
	}
	if line := firstLine(string(body)); line != "" {
		return line
	}
	return strings.TrimSpace(status)
}

func isRetryableClusterDescribeStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func isPermanentTransportErr(err error) bool {
	var certVerifyErr *tls.CertificateVerificationError
	var recordHeaderErr tls.RecordHeaderError
	var alertErr tls.AlertError
	var addrErr *net.AddrError
	var unknownNetErr net.UnknownNetworkError
	return isX509CertError(err) ||
		errors.As(err, &certVerifyErr) ||
		errors.As(err, &recordHeaderErr) ||
		errors.As(err, &alertErr) ||
		errors.As(err, &addrErr) ||
		errors.As(err, &unknownNetErr)
}

func isRetryableNetOpErr(err error) bool {
	if isPermanentTransportErr(err) {
		return false
	}
	for {
		var opErr *net.OpError
		if !errors.As(err, &opErr) {
			return true
		}
		if opErr.Op == "remote error" || opErr.Op == "local error" {
			return false
		}
		err = opErr.Err
	}
}

func isRetryableClusterDescribeErr(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || isGKEAPIAuthFallbackError(err) {
		return false
	}
	// Unwrap *url.Error because it satisfies net.Error even for permanent TLS/URL failures.
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		err = urlErr.Err
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return true
	}
	// Check *net.DNSError before *net.OpError because net.Dial wraps DNS errors inside OpError.
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return dnsErr.IsTimeout || dnsErr.IsTemporary
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return isRetryableNetOpErr(opErr)
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func doGoogleRESTGetAttempt(ctx context.Context, httpClient *http.Client, reqURL, apiLabel string, maxBytes int64) ([]byte, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, false, fmt.Errorf("failed to build %s request: %w", apiLabel, err)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		if isGKEAPIAuthFallbackError(err) {
			return nil, false, fmt.Errorf("%w: %v", errGKEAPIFallbackToGCloud, err)
		}
		return nil, isRetryableClusterDescribeErr(err), err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return nil, isRetryableClusterDescribeErr(err), fmt.Errorf("failed to read %s response: %w", apiLabel, err)
	}
	if resp.StatusCode == http.StatusOK {
		return body, false, nil
	}
	statusErr := &gkeAPIStatusError{
		StatusCode: resp.StatusCode,
		Message:    extractGoogleAPIErrorMessage(body, resp.Status),
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, false, errors.Join(errGKEAPIFallbackToGCloud, statusErr)
	}
	return nil, isRetryableClusterDescribeStatus(resp.StatusCode), statusErr
}

func (d *defaultGKEClusterDescriber) clientAndEndpoint() (*http.Client, string, error) {
	return d.clientAndEndpointFor(containerRESTSpec)
}

func (d *defaultGKEClusterDescriber) getREST(ctx context.Context, spec googleRESTSpec, resourcePath string) ([]byte, error) {
	httpClient, endpoint, err := d.clientAndEndpointFor(spec)
	if err != nil {
		return nil, err
	}
	reqURL := endpoint + spec.pathPrefix + resourcePath
	sleepFn := d.retrySleep
	if sleepFn == nil {
		sleepFn = sleepWithContext
	}
	var lastErr error
	for attempt := range clusterDescribeMaxAttempts {
		if attempt > 0 {
			if err := sleepFn(ctx, clusterDescribeRetryBaseDelay<<(attempt-1)); err != nil {
				return nil, err
			}
		}
		body, retryable, err := doGoogleRESTGetAttempt(ctx, httpClient, reqURL, spec.apiLabel, spec.maxResponseBytes)
		if err == nil || !retryable || ctx.Err() != nil {
			return body, err
		}
		lastErr = err
	}
	return nil, lastErr
}

func (d *defaultGKEClusterDescriber) DescribeCluster(ctx context.Context, projectID, location, clusterName string) ([]byte, error) {
	resourcePath := fmt.Sprintf("/projects/%s/locations/%s/clusters/%s",
		url.PathEscape(strings.TrimSpace(projectID)),
		url.PathEscape(strings.TrimSpace(location)),
		url.PathEscape(strings.TrimSpace(clusterName)),
	)
	return d.getREST(ctx, containerRESTSpec, resourcePath)
}

func isGKEAPIStatus(err error, statusCode int) bool {
	var statusErr *gkeAPIStatusError
	return errors.As(err, &statusErr) && statusErr.StatusCode == statusCode
}

var gcloudUnauthMarkers = []string{
	"do not currently have an active account",
	"not logged in",
	"no active account",
	"reauthentication",
	"invalid_grant",
	"refreshing your current auth tokens",
	"no service account scopes",
	"could not fetch an oauth2 token",
}

var gcloudHTTP404Pattern = regexp.MustCompile(`(?:^|[\s(:=])404(?:$|[\s),.:;}])`)

func isGCloudMetadataAuthError(lower string) bool {
	return strings.Contains(lower, "/computemetadata/") &&
		(gcloudHTTP404Pattern.MatchString(lower) ||
			strings.Contains(lower, "not found") ||
			strings.Contains(lower, "401") ||
			strings.Contains(lower, "unauthorized") ||
			strings.Contains(lower, "no service account"))
}

func isGCloudUnauthenticated(stderr string) bool {
	lower := strings.ToLower(stderr)
	return containsAnyMarker(lower, gcloudUnauthMarkers) || isGCloudMetadataAuthError(lower)
}

func (g *GKEOrchestrator) getClusterDescriber() gkeClusterDescriber {
	if g.clusterDescriber == nil {
		g.clusterDescriber = &defaultGKEClusterDescriber{}
	}
	return g.clusterDescriber
}

func clusterDescribeTimeoutMsg(clusterName, locationDesc string) string {
	return fmt.Sprintf("timed out after %v while trying to reach GKE cluster '%s' in %s. Please check your network connection", shell.DefaultCloudAPITimeout, clusterName, locationDesc)
}

func isGCloudNotFound(stderr string) bool {
	lower := strings.ToLower(stderr)
	if strings.Contains(lower, "/computemetadata/") || isGCloudUnauthenticated(stderr) {
		return false
	}
	return gcloudHTTP404Pattern.MatchString(stderr) || strings.Contains(lower, "not found") || strings.Contains(lower, "not_found")
}

func clusterDescribePermissionErr(clusterName, projectID string) error {
	return fmt.Errorf("your account lacks the required permission to access cluster '%s' in project '%s'. Please ask your project administrator to grant you the Kubernetes Engine Viewer role (roles/container.viewer)", clusterName, projectID)
}

func (g *GKEOrchestrator) describeGKECluster(clusterName, location, projectID string) ([]byte, string, error) {
	loc := strings.TrimSpace(location)
	d := g.getClusterDescriber()
	raw, err := callClusterDescribeWithTimeout(d, projectID, loc, clusterName)
	if err == nil {
		return raw, loc, nil
	}
	if errors.Is(err, errGKEAPIFallbackToGCloud) {
		return g.describeGKEClusterViaGCloud(clusterName, loc, projectID, true, err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, "", fmt.Errorf("%s: %w", clusterDescribeTimeoutMsg(clusterName, fmt.Sprintf("'%s'", loc)), err)
	}
	if isGKEAPIStatus(err, http.StatusNotFound) && shell.ExtractRegion(loc) != loc {
		return g.describeGKEClusterRegionalFallbackAPI(d, clusterName, loc, projectID, err)
	}
	return nil, "", fmt.Errorf("failed to describe GKE cluster %s: %s", clusterName, err.Error())
}

func callClusterDescribeWithTimeout(d gkeClusterDescriber, projectID, location, clusterName string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), shell.DefaultCloudAPITimeout)
	defer cancel()
	return d.DescribeCluster(ctx, projectID, location, clusterName)
}

func (g *GKEOrchestrator) describeGKEClusterRegionalFallbackAPI(d gkeClusterDescriber, clusterName, zone, projectID string, primaryErr error) ([]byte, string, error) {
	region := shell.ExtractRegion(zone)
	logging.Info("Failed to find cluster in zone %s. Trying fallback to region %s...", zone, region)
	fallbackRaw, fallbackErr := callClusterDescribeWithTimeout(d, projectID, region, clusterName)
	if fallbackErr == nil {
		logRegionalFallbackWarning(clusterName, zone, region)
		return fallbackRaw, region, nil
	}
	if errors.Is(fallbackErr, errGKEAPIFallbackToGCloud) {
		return g.describeGKEClusterViaGCloud(clusterName, zone, projectID, false, fallbackErr)
	}
	if errors.Is(fallbackErr, context.DeadlineExceeded) {
		return nil, "", fmt.Errorf("%s: %w", clusterDescribeTimeoutMsg(clusterName, fmt.Sprintf("fallback region '%s'", region)), fallbackErr)
	}
	detail := primaryErr.Error()
	if !isGKEAPIStatus(fallbackErr, http.StatusNotFound) {
		detail = fallbackErr.Error()
	}
	return nil, "", fmt.Errorf("failed to describe GKE cluster %s in zone %s and fallback region %s: %s", clusterName, zone, region, detail)
}

func logRegionalFallbackWarning(clusterName, zone, region string) {
	logging.Warn("Cluster '%s' is a regional cluster in '%s'. Found it by falling back from zone '%s'. "+
		"Note: This does NOT restrict your job to '%s'. To run specifically in '%s', "+
		"please use the '--node-constraint topology.kubernetes.io/zone=%s' flag.",
		clusterName, region, zone, zone, zone, zone)
}

func (g *GKEOrchestrator) runGCloudDescribeCluster(clusterName, location, projectID string) shell.CommandResult {
	return g.executor.ExecuteCommandWithTimeout(shell.DefaultCloudAPITimeout, "gcloud", "container", "clusters", "describe", clusterName,
		"--location", location,
		"--project", projectID,
		"--format=json")
}

func formatInProcessFallbackCause(err error) string {
	if err == nil || err == errGKEAPIFallbackToGCloud {
		return ""
	}
	var statusErr *gkeAPIStatusError
	if errors.As(err, &statusErr) {
		return statusErr.Error()
	}
	msg := strings.TrimPrefix(err.Error(), errGKEAPIFallbackToGCloud.Error())
	msg = strings.TrimLeft(msg, ":\n ")
	return strings.TrimSpace(msg)
}

func formatGCloudUnauthErr(clusterName, stderr string, inProcessErr error) error {
	if cause := formatInProcessFallbackCause(inProcessErr); cause != "" {
		return fmt.Errorf("failed to describe GKE cluster %s: %s (and gcloud fallback failed: %s)", clusterName, cause, stderr)
	}
	return fmt.Errorf("failed to describe GKE cluster %s: %s", clusterName, stderr)
}

func handleGCloudDescribeExecOrAuthErr(res shell.CommandResult, clusterName, locationDesc, projectID string, inProcessErr error) error {
	inProcessForbidden := isGKEAPIStatus(inProcessErr, http.StatusForbidden)
	if err := shell.HandleExecError(res, "gcloud", clusterDescribeTimeoutMsg(clusterName, locationDesc)); err != nil {
		// In ADC-only environments without gcloud installed, preserve the real in-process auth/IAM error.
		if res.ExitCode == -1 && !errors.Is(res.Err, context.DeadlineExceeded) {
			if inProcessForbidden {
				return clusterDescribePermissionErr(clusterName, projectID)
			}
			if cause := formatInProcessFallbackCause(inProcessErr); cause != "" {
				return fmt.Errorf("failed to describe GKE cluster %s: %s (and gcloud fallback is unavailable: %w)", clusterName, cause, err)
			}
		}
		return err
	}
	if res.ExitCode != 0 {
		unauth := isGCloudUnauthenticated(res.Stderr)
		if isPermissionDenied(res.Stderr) || strings.Contains(res.Stderr, "403") || (inProcessForbidden && unauth) {
			return clusterDescribePermissionErr(clusterName, projectID)
		}
		if unauth {
			return formatGCloudUnauthErr(clusterName, res.Stderr, inProcessErr)
		}
	}
	return nil
}

func (g *GKEOrchestrator) describeGKEClusterViaGCloud(clusterName, location, projectID string, logZoneFallback bool, inProcessErr error) ([]byte, string, error) {
	res := g.runGCloudDescribeCluster(clusterName, location, projectID)
	if err := handleGCloudDescribeExecOrAuthErr(res, clusterName, fmt.Sprintf("'%s'", location), projectID, inProcessErr); err != nil {
		return nil, "", err
	}
	if res.ExitCode == 0 {
		return []byte(res.Stdout), location, nil
	}
	region := shell.ExtractRegion(location)
	if region == location {
		return nil, "", fmt.Errorf("failed to describe GKE cluster %s: %s", clusterName, res.Stderr)
	}
	if logZoneFallback {
		logging.Info("Failed to find cluster in zone %s. Trying fallback to region %s...", location, region)
	}
	fallbackRes := g.runGCloudDescribeCluster(clusterName, region, projectID)
	if err := handleGCloudDescribeExecOrAuthErr(fallbackRes, clusterName, fmt.Sprintf("fallback region '%s'", region), projectID, inProcessErr); err != nil {
		return nil, "", err
	}
	if fallbackRes.ExitCode != 0 {
		detail := res.Stderr
		if !isGCloudNotFound(fallbackRes.Stderr) && strings.TrimSpace(fallbackRes.Stderr) != "" {
			detail = fallbackRes.Stderr
		}
		return nil, "", fmt.Errorf("failed to describe GKE cluster %s in zone %s and fallback region %s: %s", clusterName, location, region, detail)
	}
	logRegionalFallbackWarning(clusterName, location, region)
	return []byte(fallbackRes.Stdout), region, nil
}
