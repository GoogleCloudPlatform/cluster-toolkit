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
	"cmp"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/shell"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/rest"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// GKEAuthPluginBinary mints tokens via client-go's exec credential provider (cached on the reused transport).
// TODO(#6872): move back into pkg/orchestrator/gke once native k8s.Orchestrator replaces k8s_bridge.go.
const GKEAuthPluginBinary = "gke-gcloud-auth-plugin"

// probeRequestTimeoutDuration keeps an unreachable endpoint from blocking for the full dial timeout.
const probeRequestTimeoutDuration = 5 * time.Second

const maxProbeErrorBodyBytes = 4096

var (
	probeAuthMarkers = []string{
		"unauthorized",
		"you must be logged in to the server",
		"asked for the client to provide credentials",
		"getting credentials",
		GKEAuthPluginBinary,
		"fetch token",
		"oauth2:",
		"no valid id-token",
		"token response did not contain an id_token",
		"could not persist new tokens",
		"auth plugin has been removed",
		"no auth provider found",
		"exec plugin: invalid apiversion",
		"could not get token",
		"application default credentials",
		"reauthentication",
	}
	probeInvalidMarkers = []string{
		"unable to read certificate-authority",
		"unable to read client-",
		"unable to read token file",
		"error loading config file",
	}
	// Only the apiserver's status error counts as RBAC-forbidden; a forward proxy's "403 Forbidden" on CONNECT is a connectivity failure.
	probeForbiddenMarkers    = []string{"error from server (forbidden)"}
	probeConnectivityMarkers = []string{
		"i/o timeout",
		"handshake timeout",
		"client.timeout",
		"timed out",
		"deadline exceeded",
		"connection refused",
		"was refused - did you specify",
		"connection reset",
		"no route to host",
		"network is unreachable",
		"no such host",
		"tls:",
		"tls handshake",
		"x509:",
		"status code 431",
		"request header fields too large",
		// Forward proxies and gateways report unreachable upstreams as HTTP 502/503/504.
		"bad gateway",
		"error from server (serviceunavailable):",
		"service unavailable",
		"error from server (timeout):",
		"gateway timeout",
		"dial tcp",
		"unexpected eof",
		"unable to connect to the server",
	}
)

func ContainsAnyMarker(lower string, markers []string) bool {
	for _, m := range markers {
		if strings.Contains(lower, m) {
			return true
		}
	}
	return false
}

// ClassifyProbeFailure maps error text to a probeOutcome. Auth and invalid-config
// markers win because client/plugin failures are often wrapped in transport prefixes.
func ClassifyProbeFailure(stderr string) ProbeOutcome {
	s := strings.ToLower(stderr)
	switch {
	case ContainsAnyMarker(s, probeInvalidMarkers):
		return ProbeInvalid
	case ContainsAnyMarker(s, probeAuthMarkers):
		return ProbeAuth
	case IsDNSGatewayRejectedText(s):
		return ProbeConnectivity
	case ContainsAnyMarker(s, probeForbiddenMarkers):
		return ProbeForbidden
	case ContainsAnyMarker(s, probeConnectivityMarkers):
		return ProbeConnectivity
	default:
		return ProbeUnknown
	}
}

// classifyProbeSetupError maps pre-request kubeconfig/TLS setup errors to ProbeAuth or ProbeInvalid.
func classifyProbeSetupError(err error) (ProbeOutcome, string) {
	msg := strings.TrimSpace(err.Error())
	lower := strings.ToLower(msg)
	if ContainsAnyMarker(lower, probeInvalidMarkers) {
		return ProbeInvalid, msg
	}
	if ContainsAnyMarker(lower, probeAuthMarkers) {
		return ProbeAuth, msg
	}
	return ProbeInvalid, msg
}

func formatProbeBodyDiagnostic(code int32, rawBody []byte) string {
	bodyText := strings.TrimSpace(string(rawBody))
	if bodyText == "" {
		return ""
	}
	if msg := ExtractGoogleAPIEnvelopeMessage(rawBody); msg != "" {
		if code != 0 {
			return fmt.Sprintf("HTTP %d: %s", code, msg)
		}
		return msg
	}
	lower := strings.ToLower(bodyText)
	if strings.HasPrefix(lower, "<!doctype html") || strings.HasPrefix(lower, "<html") {
		if code != 0 {
			return fmt.Sprintf("HTTP %d %s (HTML response from proxy/gateway)", code, http.StatusText(int(code)))
		}
		return "HTML response from proxy/gateway"
	}
	line := FirstLine(bodyText)
	if code != 0 && !strings.Contains(line, fmt.Sprintf("%d", code)) {
		return fmt.Sprintf("HTTP %d: %s", code, line)
	}
	return line
}

func probeErrorDetail(err error, rawBody []byte) string {
	msg := strings.TrimSpace(err.Error())
	var code int32
	var statusErr apierrors.APIStatus
	if errors.As(err, &statusErr) {
		code = statusErr.Status().Code
	}
	formattedBody := formatProbeBodyDiagnostic(code, rawBody)
	if formattedBody != "" && (msg == "" || strings.Contains(strings.ToLower(msg), "unknown") || apierrors.IsUnexpectedServerError(err)) {
		return formattedBody
	}
	return cmp.Or(msg, formattedBody)
}

func classifyProbeAPIStatus(err error, detail string, rawBody []byte) (ProbeOutcome, string, bool) {
	var statusErr apierrors.APIStatus
	if !errors.As(err, &statusErr) {
		return ProbeUnknown, "", false
	}
	code := statusErr.Status().Code
	switch {
	case apierrors.IsUnauthorized(err) || code == http.StatusUnauthorized:
		return ProbeAuth, detail, true
	case apierrors.IsForbidden(err) || code == http.StatusForbidden:
		bodyText := strings.TrimSpace(string(rawBody))
		if IsDNSGatewayRejectedText(err.Error()) || IsDNSGatewayRejectedText(bodyText) {
			return ProbeConnectivity, cmp.Or(formatProbeBodyDiagnostic(code, rawBody), detail), true
		}
		if IsForbiddenError(err) {
			return ProbeForbidden, detail, true
		}
		return ProbeConnectivity, detail, true
	case isProbeConnectivityHTTPStatus(err, code):
		return ProbeConnectivity, detail, true
	default:
		return ProbeUnknown, detail, false
	}
}

func isProbeConnectivityHTTPStatus(err error, code int32) bool {
	if code >= http.StatusMultipleChoices && code < http.StatusBadRequest {
		return true
	}
	switch code {
	case http.StatusRequestHeaderFieldsTooLarge, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return apierrors.IsServiceUnavailable(err) || apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err)
}

// classifyProbeRequestError classifies in-process /version request errors.
// Unlike setup errors, os.ErrNotExist is never mapped to ProbeInvalid here so missing
// explicit-path exec credential binaries remain ProbeAuth and trigger credential refresh.
func classifyProbeRequestError(err error, rawBody []byte) (ProbeOutcome, string) {
	detail := probeErrorDetail(err, rawBody)
	if errors.Is(err, context.DeadlineExceeded) {
		timedOut := fmt.Sprintf("timed out after %v", probeRequestTimeoutDuration)
		if detail != "" {
			timedOut = fmt.Sprintf("%s: %s", timedOut, detail)
		}
		if ContainsAnyMarker(strings.ToLower(detail), probeAuthMarkers) {
			return ProbeAuth, timedOut
		}
		return ProbeConnectivity, timedOut
	}
	if outcome, msg, matched := classifyProbeAPIStatus(err, detail, rawBody); matched {
		return outcome, msg
	}
	if outcome := ClassifyProbeFailure(detail); outcome != ProbeUnknown {
		return outcome, detail
	}
	if isProbeTransportError(err) {
		return ProbeConnectivity, detail
	}
	return ProbeUnknown, detail
}

func IsX509CertError(err error) bool {
	var unknownAuthErr x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var certInvalidErr x509.CertificateInvalidError
	return errors.As(err, &unknownAuthErr) ||
		errors.As(err, &hostErr) ||
		errors.As(err, &certInvalidErr)
}

func isProbeTransportError(err error) bool {
	var urlErr *url.Error
	var netErr net.Error
	return errors.As(err, &urlErr) ||
		errors.As(err, &netErr) ||
		IsX509CertError(err)
}

func probeAuthPluginName(cfg *rest.Config) string {
	if cfg != nil {
		if name := orchestrator.ExecPluginBaseName(&clientcmdapi.AuthInfo{Exec: cfg.ExecProvider}); name != "" {
			return name
		}
		if cfg.AuthProvider != nil && strings.TrimSpace(cfg.AuthProvider.Name) != "" {
			return cfg.AuthProvider.Name
		}
	}
	return GKEAuthPluginBinary
}

// ProbeContext runs a bounded in-process read of /version against contextName.
// Success proves network, TLS and credentials and caches the verified HTTP transport
// for reuse by GetDynamicClient.
func (c *Client) ProbeContext(contextName string) (ProbeOutcome, string) {
	if strings.TrimSpace(contextName) == "" {
		return ProbeInvalid, "internal error: refusing to probe Kubernetes cluster without an explicit --context"
	}
	if c.ContextProber != nil {
		return c.ContextProber(contextName)
	}
	return c.probeContextInProcess(contextName)
}

func (c *Client) probeContextInProcess(contextName string) (ProbeOutcome, string) {
	c.ClearProbedClient()
	cfg, err := c.restConfigForContext(contextName)
	if err != nil {
		return classifyProbeSetupError(err)
	}
	httpClient, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return classifyProbeSetupError(err)
	}
	defer func() {
		if c.probedHTTPClient != httpClient {
			httpClient.CloseIdleConnections()
		}
	}()
	// Shallow-copy with redirect disabled so exec/bearer auth does not replay tokens onto captive-portal redirects.
	restClient, err := newUnversionedRESTClient(cfg, HTTPClientWithoutRedirects(httpClient))
	if err != nil {
		return classifyProbeSetupError(err)
	}

	reqCtx, cancel := context.WithTimeout(context.Background(), probeRequestTimeoutDuration)
	defer cancel()
	ch := make(chan probeCallResult, 1)
	go func() {
		res := restClient.Get().AbsPath("/version").MaxRetries(0).Do(reqCtx)
		rawBody, _ := res.Raw()
		err := res.Error()
		if err != nil && len(rawBody) > maxProbeErrorBodyBytes {
			rawBody = rawBody[:maxProbeErrorBodyBytes]
		}
		ch <- probeCallResult{err: err, rawBody: rawBody}
	}()

	hardTimeout := cmp.Or(c.probeHardTimeout, shell.DefaultLocalCommandTimeout)
	timer := time.NewTimer(hardTimeout)
	defer timer.Stop()

	select {
	case callRes := <-ch:
		return c.handleProbeCallResult(contextName, cfg, httpClient, callRes)
	case <-timer.C:
		cancel()
		if cfg.ExecProvider != nil || cfg.AuthProvider != nil {
			return ProbeAuth, fmt.Sprintf("timed out after %v waiting for credential plugin %q", hardTimeout, probeAuthPluginName(cfg))
		}
		return ProbeConnectivity, fmt.Sprintf("timed out after %v waiting for server response", hardTimeout)
	}
}

func (c *Client) handleProbeCallResult(contextName string, cfg *rest.Config, httpClient *http.Client, callRes probeCallResult) (ProbeOutcome, string) {
	if callRes.err == nil {
		if !isJSONObject(string(callRes.rawBody)) {
			body := callRes.rawBody
			if len(body) > maxProbeErrorBodyBytes {
				body = body[:maxProbeErrorBodyBytes]
			}
			snippet := cmp.Or(formatProbeBodyDiagnostic(0, body), "empty body")
			return ProbeConnectivity, fmt.Sprintf("unexpected non-JSON response from /version: %s", snippet)
		}
		c.cacheProbedClient(contextName, cfg, httpClient)
		return ProbeOK, ""
	}
	outcome, detail := classifyProbeRequestError(callRes.err, callRes.rawBody)
	if outcome == ProbeForbidden {
		c.cacheProbedClient(contextName, cfg, httpClient)
	}
	return outcome, detail
}

func HTTPClientWithoutRedirects(c *http.Client) *http.Client {
	cp := *c
	cp.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &cp
}

func ExtractGoogleAPIEnvelopeMessage(body []byte) string {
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
