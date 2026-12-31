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

// Shared in-process Google Cloud REST client helpers (used by Container v1 and Compute v1)
// with auth-divergence, sovereign/mTLS endpoint, active gcloud configuration, and retry handling.

package gke

import (
	"bufio"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"hpc-toolkit/pkg/orchestrator/k8s"
	"hpc-toolkit/pkg/shell"

	"golang.org/x/oauth2"
	"google.golang.org/api/option"
	"google.golang.org/api/option/internaloption"
	googlehttp "google.golang.org/api/transport/http"
)

const (
	googleDefaultUniverseDomain = "googleapis.com"
	googleRESTMaxAttempts       = 3
	googleRESTRetryBaseDelay    = 250 * time.Millisecond
)

var (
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

	gcloudUnauthMarkers = []string{
		"do not currently have an active account",
		"not logged in",
		"no active account",
		"reauthentication",
		"invalid_grant",
		"refreshing your current auth tokens",
		"no service account scopes",
		"could not fetch an oauth2 token",
	}

	gcloudHTTP403Pattern            = regexp.MustCompile(`(?:^|[\s(:=])403(?:$|[\s),.:;}])`)
	gcloudHTTP404Pattern            = regexp.MustCompile(`(?:^|[\s(:=])404(?:$|[\s),.:;}])`)
	gcloudHTTP409Pattern            = regexp.MustCompile(`(?:^|[\s(:=])409(?:$|[\s),.:;}])`)
	gcloudMetadataAuthStatusPattern = regexp.MustCompile(`(?:^|[\s(:=])(?:401|403|404)(?:$|[\s),.:;}])`)
	gcloudMetadataAuthMarkers       = []string{
		"not found",
		"unauthorized",
		"forbidden",
		"permission denied",
		"permission_denied",
		"no service account",
	}
)

func (e *gkeAPIStatusError) Error() string {
	if strings.TrimSpace(e.Message) != "" {
		return fmt.Sprintf("HTTP %d: %s", e.StatusCode, strings.TrimSpace(e.Message))
	}
	return fmt.Sprintf("HTTP %d", e.StatusCode)
}

func shouldBypassInProcessGoogleAPI(getenv func(string) string) bool {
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

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.IsLoopback()
}

func hasExplicitURLScheme(raw string) bool {
	scheme, _, ok := strings.Cut(raw, "://")
	return ok && scheme != "" && !strings.ContainsAny(scheme, "/?#@:")
}

func sanitizeEndpointOverrideForError(raw, trimmed string) (string, bool) {
	hasAt := strings.Contains(trimmed, "@")
	if hasAt || strings.ContainsAny(trimmed, "?#") {
		return "<redacted>", hasAt
	}
	return raw, false
}

// validateEndpointOverrideURL enforces HTTPS for CLOUDSDK_API_ENDPOINT_OVERRIDES_* so OAuth2 bearer
// tokens are never sent over cleartext HTTP to non-loopback hosts.
func validateEndpointOverrideURL(raw, envVar string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	safeRaw, hasAt := sanitizeEndpointOverrideForError(raw, trimmed)
	if !hasExplicitURLScheme(trimmed) {
		if hasAt {
			return fmt.Errorf("invalid %s endpoint override %q: userinfo is not allowed", envVar, safeRaw)
		}
		return fmt.Errorf("invalid %s endpoint override %q: missing URL scheme (must use https)", envVar, safeRaw)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		if safeRaw == "<redacted>" {
			return fmt.Errorf("invalid %s endpoint override %q: malformed URL", envVar, safeRaw)
		}
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return fmt.Errorf("invalid %s endpoint override %q: %w", envVar, safeRaw, err)
	}
	if u.User != nil {
		return fmt.Errorf("invalid %s endpoint override %q: userinfo is not allowed", envVar, safeRaw)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("invalid %s endpoint override %q: missing host", envVar, safeRaw)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		if isLoopbackHost(u.Hostname()) {
			return nil
		}
		return fmt.Errorf("insecure %s endpoint override %q: plaintext http is only allowed for loopback hosts (127.0.0.0/8, ::1, localhost)", envVar, safeRaw)
	default:
		return fmt.Errorf("invalid %s endpoint override %q: unsupported scheme %q (must use https)", envVar, safeRaw, u.Scheme)
	}
}

// hasIncompatibleEndpointOverridePath returns true when an endpoint override targets a different API
// version path (e.g., /compute/beta) or includes query/fragment components, forcing gcloud fallback
// because getREST appends spec.pathPrefix + resourcePath directly.
func hasIncompatibleEndpointOverridePath(raw, pathPrefix string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || strings.ContainsAny(raw, "?#") {
		return true
	}
	cleanPath := strings.TrimRight(u.Path, "/")
	return cleanPath != "" && !strings.HasSuffix(cleanPath, pathPrefix)
}

func (c *googleRESTClient) clientAndEndpointFor(spec googleRESTSpec) (*http.Client, string, error) {
	getenv := c.getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	configDirFn := c.gcloudConfigDir
	if configDirFn == nil {
		configDirFn = defaultGCloudConfigDir
	}
	var endpointOverride string
	if spec.endpointOverrideEnv != "" {
		endpointOverride = getenv(spec.endpointOverrideEnv)
		// Keep endpoint validation before gcloud fallback checks so insecure overrides fail closed.
		if err := validateEndpointOverrideURL(endpointOverride, spec.endpointOverrideEnv); err != nil {
			return nil, "", err
		}
	}
	if shouldBypassInProcessGoogleAPI(getenv) ||
		hasActiveGCloudConfigOverride(configDirFn(), spec.apiService) ||
		(spec.endpointOverrideEnv != "" && hasIncompatibleEndpointOverridePath(endpointOverride, spec.pathPrefix)) {
		return nil, "", errGKEAPIFallbackToGCloud
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.httpClient != nil && c.endpoint != "" {
		return c.httpClient, c.endpoint, nil
	}

	opts := buildGoogleAPIClientOptions(spec, getenv, c.extraOpts)
	httpClient, endpoint, err := googlehttp.NewClient(context.Background(), opts...)
	if err != nil {
		return nil, "", errors.Join(errGKEAPIFallbackToGCloud, err)
	}
	endpoint = normalizeAPIEndpoint(endpoint, spec.pathPrefix)
	if endpoint == "" {
		return nil, "", errors.Join(errGKEAPIFallbackToGCloud, fmt.Errorf("empty %s endpoint", spec.apiLabel))
	}
	httpClient = k8s.HTTPClientWithoutRedirects(httpClient)
	c.httpClient = httpClient
	c.endpoint = endpoint
	return httpClient, endpoint, nil
}

func isGKEAPIAuthFallbackError(err error) bool {
	if err == nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	var retrieveErr *oauth2.RetrieveError
	if errors.As(err, &retrieveErr) {
		return true
	}
	return k8s.ContainsAnyMarker(strings.ToLower(err.Error()), gkeAPIAuthFallbackMarkers)
}

func extractGoogleAPIErrorMessage(body []byte, status string) string {
	if msg := k8s.ExtractGoogleAPIEnvelopeMessage(body); msg != "" {
		return msg
	}
	if line := k8s.FirstLine(string(body)); line != "" {
		return line
	}
	return strings.TrimSpace(status)
}

func isRetryableGoogleRESTStatus(code int) bool {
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
	return k8s.IsX509CertError(err) ||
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

func isRetryableGoogleRESTErr(err error) bool {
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
			return nil, false, errors.Join(errGKEAPIFallbackToGCloud, err)
		}
		return nil, isRetryableGoogleRESTErr(err), err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return nil, isRetryableGoogleRESTErr(err), fmt.Errorf("failed to read %s response: %w", apiLabel, err)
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
	return nil, isRetryableGoogleRESTStatus(resp.StatusCode), statusErr
}

func (c *googleRESTClient) getREST(ctx context.Context, spec googleRESTSpec, resourcePath string) ([]byte, error) {
	httpClient, endpoint, err := c.clientAndEndpointFor(spec)
	if err != nil {
		return nil, err
	}
	reqURL := endpoint + spec.pathPrefix + resourcePath
	sleepFn := c.retrySleep
	if sleepFn == nil {
		sleepFn = sleepWithContext
	}
	var lastErr error
	for attempt := range googleRESTMaxAttempts {
		if attempt > 0 {
			if err := sleepFn(ctx, googleRESTRetryBaseDelay<<(attempt-1)); err != nil {
				return nil, err
			}
		}
		body, retryable, err := doGoogleRESTGetAttempt(ctx, httpClient, reqURL, spec.apiLabel, spec.maxResponseBytes)
		if err == nil || !retryable {
			return body, err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		lastErr = err
	}
	return nil, lastErr
}

func isGKEAPIStatus(err error, statusCode int) bool {
	var statusErr *gkeAPIStatusError
	return errors.As(err, &statusErr) && statusErr.StatusCode == statusCode
}

// isGCloudMetadataAuthError detects GCE metadata-server 401/403/404 auth failures (e.g., VMs without
// default service-account scopes or token access) so callers do not misclassify them as missing or forbidden target resources.
func isGCloudMetadataAuthError(lower string) bool {
	return strings.Contains(lower, "/computemetadata/") &&
		(gcloudMetadataAuthStatusPattern.MatchString(lower) || k8s.ContainsAnyMarker(lower, gcloudMetadataAuthMarkers))
}

// IsGCloudUnauthenticated reports whether gcloud stderr indicates missing or expired authentication
// (including GCE metadata-server auth failures).
func IsGCloudUnauthenticated(stderr string) bool {
	lower := strings.ToLower(stderr)
	return k8s.ContainsAnyMarker(lower, gcloudUnauthMarkers) || isGCloudMetadataAuthError(lower)
}

func isGCloudNotFound(stderr string) bool {
	lower := strings.ToLower(stderr)
	if strings.Contains(lower, "/computemetadata/") || IsGCloudUnauthenticated(stderr) {
		return false
	}
	return gcloudHTTP404Pattern.MatchString(stderr) || strings.Contains(lower, "not found") || strings.Contains(lower, "not_found")
}

// IsGCloudForbidden reports whether gcloud stderr indicates an IAM permission denial (403),
// excluding GCE metadata-server and unauthenticated responses.
func IsGCloudForbidden(stderr string) bool {
	lower := strings.ToLower(stderr)
	if strings.Contains(lower, "/computemetadata/") || IsGCloudUnauthenticated(stderr) {
		return false
	}
	return isPermissionDenied(stderr) || gcloudHTTP403Pattern.MatchString(stderr)
}

func isGCloudAlreadyExists(stderr string) bool {
	lower := strings.ToLower(stderr)
	if strings.Contains(lower, "/computemetadata/") || IsGCloudUnauthenticated(stderr) {
		return false
	}
	return gcloudHTTP409Pattern.MatchString(stderr) || strings.Contains(lower, "already exists") || strings.Contains(lower, "already_exists")
}

func formatInProcessFallbackCause(err error) string {
	if err == nil || err == errGKEAPIFallbackToGCloud {
		return ""
	}
	var statusErr *gkeAPIStatusError
	if errors.As(err, &statusErr) {
		return shell.SanitizeErrorText(statusErr.Error())
	}
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		var parts []string
		for _, sub := range joined.Unwrap() {
			if sub == nil || errors.Is(sub, errGKEAPIFallbackToGCloud) {
				continue
			}
			if s := strings.TrimSpace(sub.Error()); s != "" {
				parts = append(parts, s)
			}
		}
		return shell.SanitizeErrorText(strings.Join(parts, "; "))
	}
	if errors.Is(err, errGKEAPIFallbackToGCloud) {
		return ""
	}
	return shell.SanitizeErrorText(strings.TrimSpace(err.Error()))
}

// isGCloudExecUnavailable reports whether gcloud failed to spawn (excluding timeouts and signal-killed
// processes, whose *exec.ExitError also reports ExitCode == -1).
func isGCloudExecUnavailable(res shell.CommandResult) bool {
	var exitErr *exec.ExitError
	return res.ExitCode == -1 && !errors.Is(res.Err, context.DeadlineExceeded) && !errors.As(res.Err, &exitErr)
}
