// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"
)

// The lookup flags: the flags the CLI resolves from the metadata server when
// the command line leaves them out, in lookup order.
const (
	platformFlag     = "--platform"
	instanceNameFlag = "--instance-name"
	zoneFlag         = "--zone"
)

// The metadata server attributes the lookup flags come from, in the same
// order.
const (
	machineTypeAttr  = "instance/machine-type"
	instanceNameAttr = "instance/name"
	zoneAttr         = "instance/zone"
)

// gceMachineTypePathRE matches projects/<project>/machineTypes/<machine-type>,
// the form the metadata server returns for instance/machine-type.
var gceMachineTypePathRE = regexp.MustCompile(`^projects/[a-z0-9-]{1,63}/machineTypes/[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)

const (
	// metadataFlavorHeader and metadataFlavorValue identify genuine Compute
	// Engine metadata server requests and responses.
	metadataFlavorHeader = "Metadata-Flavor"
	metadataFlavorValue  = "Google"
	// metadataPathPrefix is the v1 base path on the metadata server.
	metadataPathPrefix = "/computeMetadata/v1/"
	// maxMetadataResponseBytes bounds metadata attribute responses so a hostile
	// or misconfigured endpoint cannot trigger unbounded reads.
	maxMetadataResponseBytes = 1024
	// maxErrorValueRunes bounds untrusted values echoed in error messages.
	maxErrorValueRunes = 128

	// The retry policy matches gce-emergent-maintenance-plugin: every failed
	// attempt is retried at once, up to mdsMaxAttempts attempts, each bounded
	// by mdsAttemptTimeout. mdsTotalTimeout bounds all lookups together and
	// covers one lookup's full set of attempts.
	mdsAttemptTimeout = 5 * time.Second
	mdsTotalTimeout   = 20 * time.Second
	mdsMaxAttempts    = 3
)

// mdsClient queries Compute Engine metadata attributes over HTTP.
type mdsClient struct {
	host         string
	httpClient   *http.Client
	totalTimeout time.Duration
	maxAttempts  int
}

func newMDSClient(host string) *mdsClient {
	return &mdsClient{
		host: host,
		httpClient: &http.Client{
			Timeout: mdsAttemptTimeout,
			// Nil Proxy bypasses proxy environment variables so requests always
			// reach the link-local metadata server directly. DisableKeepAlives
			// ensures each retry uses a fresh connection. MaxResponseHeaderBytes
			// caps status-line/header bytes echoed by non-HTTP endpoints.
			Transport: &http.Transport{
				Proxy:                  nil,
				DisableKeepAlives:      true,
				MaxResponseHeaderBytes: 16 << 10,
			},
			// Do not follow redirects; a redirect from the metadata address is
			// not a valid Compute Engine metadata response.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		totalTimeout: mdsTotalTimeout,
		maxAttempts:  mdsMaxAttempts,
	}
}

func (c *mdsClient) attributeURL(attrPath string) string {
	return "http://" + c.host + metadataPathPrefix + strings.TrimPrefix(attrPath, "/")
}

// fetch reads a metadata attribute path (for example "instance/name"). It
// retries every failed attempt (a network error, a timeout, a status other
// than 200, or a bad response) immediately, with no backoff, up to
// c.maxAttempts attempts in total. It makes no further attempt once ctx is
// cancelled or expires.
func (c *mdsClient) fetch(ctx context.Context, attrPath string) (string, error) {
	reqURL := c.attributeURL(attrPath)
	attempts := max(c.maxAttempts, 1)
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("GET %s: %w", reqURL, err)
		}
		val, err := c.fetchOnce(ctx, reqURL)
		if err == nil {
			return val, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", fmt.Errorf("GET %s: %w", reqURL, ctxErr)
		}
		if attempt >= attempts {
			return "", err
		}
	}
}

// fetchOnce makes one attempt to read reqURL. It does not retry.
func (c *mdsClient) fetchOnce(ctx context.Context, reqURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return "", fmt.Errorf("GET %s: %w", reqURL, err)
	}
	req.Header.Set(metadataFlavorHeader, metadataFlavorValue)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("GET %s: %w", reqURL, unwrapURLError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GET %s returned HTTP %d", reqURL, resp.StatusCode)
	}
	if resp.Header.Get(metadataFlavorHeader) != metadataFlavorValue {
		return "", fmt.Errorf("GET %s returned HTTP %d without %s: %s (not the Compute Engine metadata server)", reqURL, resp.StatusCode, metadataFlavorHeader, metadataFlavorValue)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadataResponseBytes+1))
	if err != nil {
		return "", fmt.Errorf("GET %s: %w", reqURL, unwrapURLError(err))
	}
	if len(body) > maxMetadataResponseBytes {
		return "", fmt.Errorf("GET %s response body is larger than %d bytes", reqURL, maxMetadataResponseBytes)
	}
	if !utf8.Valid(body) {
		return "", fmt.Errorf("GET %s response body is not valid UTF-8", reqURL)
	}
	return strings.TrimSpace(string(body)), nil
}

func unwrapURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

// unresolvedLookupFlags returns the lookup flags whose values the run still
// lacks, in lookup order: --platform when platform is "", then
// --instance-name and --zone for the fields of node that are "".
func unresolvedLookupFlags(platform string, node api.NodeIdentity) []string {
	var flags []string
	if platform == "" {
		flags = append(flags, platformFlag)
	}
	if node.InstanceName == "" {
		flags = append(flags, instanceNameFlag)
	}
	if node.Zone == "" {
		flags = append(flags, zoneFlag)
	}
	return flags
}

// joinFlags names flags the way errors ask the user to pass them: "--zone",
// "--instance-name and --zone", or "--platform, --instance-name, and
// --zone".
func joinFlags(flags []string) string {
	switch n := len(flags); n {
	case 0, 1:
		return strings.Join(flags, "")
	case 2:
		return flags[0] + " and " + flags[1]
	default:
		return strings.Join(flags[:n-1], ", ") + ", and " + flags[n-1]
	}
}

// resolveNodeIdentity resolves the lookup flags the command line left out
// from the Compute Engine metadata server that cfg names: platform when it is
// "", by mapping instance/machine-type through cfg's machine_type_platforms,
// and the InstanceName and Zone fields of node that are "". It returns
// platform and node with those filled in. When nothing is left out, it returns
// them without making any network calls.
func resolveNodeIdentity(ctx context.Context, logger *slog.Logger, cfg cloudConfig, platform string, node api.NodeIdentity) (string, api.NodeIdentity, error) {
	if len(unresolvedLookupFlags(platform, node)) == 0 {
		return platform, node, nil
	}
	return resolveNodeIdentityWithClient(ctx, logger, newMDSClient(cfg.metadataHost), cfg, platform, node)
}

func resolveNodeIdentityWithClient(ctx context.Context, logger *slog.Logger, client *mdsClient, cfg cloudConfig, platform string, node api.NodeIdentity) (string, api.NodeIdentity, error) {
	// One deadline covers every lookup and retry.
	lookupCtx, cancel := context.WithTimeout(ctx, client.totalTimeout)
	defer cancel()

	platform, node, resolved, err := lookupMissingIdentity(lookupCtx, client, cfg, platform, node)
	if err != nil {
		if ctx.Err() != nil {
			return "", api.NodeIdentity{}, ctx.Err()
		}
		return "", api.NodeIdentity{}, err
	}
	if logger != nil {
		logger.Info("resolved node identity from metadata server", resolved...)
	}
	return platform, node, nil
}

// lookupMissingIdentity resolves missing platform, instance name, and zone in
// lookup order using ctx, stopping at the first failure.
func lookupMissingIdentity(ctx context.Context, client *mdsClient, cfg cloudConfig, platform string, node api.NodeIdentity) (string, api.NodeIdentity, []any, error) {
	fetch := func(attrPath string) (string, error) {
		raw, err := client.fetch(ctx, attrPath)
		if err != nil {
			return "", fmt.Errorf("reading node identity: %w; pass %s if the Compute Engine metadata server is not reachable", err, joinFlags(unresolvedLookupFlags(platform, node)))
		}
		return raw, nil
	}

	var resolved []any
	if platform == "" {
		raw, err := fetch(machineTypeAttr)
		if err != nil {
			return "", api.NodeIdentity{}, nil, err
		}
		if !gceMachineTypePathRE.MatchString(raw) {
			return "", api.NodeIdentity{}, nil, fmt.Errorf("reading node identity: the metadata server returned machine type %q, which is not a GCE machine type path (projects/<project>/machineTypes/<machine-type>); pass %s", truncateForError(raw, maxErrorValueRunes), platformFlag)
		}
		machineType := raw[strings.LastIndex(raw, "/")+1:]
		p, ok := cfg.machineTypePlatforms[machineType]
		if !ok {
			return "", api.NodeIdentity{}, nil, fmt.Errorf("resolving platform: machine type %q is not mapped in %s (%q); pass %s", machineType, cloudConfigKeyMachineTypePlatforms, cfg.path, platformFlag)
		}
		platform = p
		resolved = append(resolved, "machine_type", machineType, "platform", platform)
	}
	if node.InstanceName == "" {
		raw, err := fetch(instanceNameAttr)
		if err != nil {
			return "", api.NodeIdentity{}, nil, err
		}
		if !gceNameRE.MatchString(raw) {
			return "", api.NodeIdentity{}, nil, fmt.Errorf("reading node identity: the metadata server returned instance name %q, which is not a GCE instance name; pass %s", truncateForError(raw, maxErrorValueRunes), instanceNameFlag)
		}
		node.InstanceName = raw
		resolved = append(resolved, "instance_name", raw)
	}
	if node.Zone == "" {
		raw, err := fetch(zoneAttr)
		if err != nil {
			return "", api.NodeIdentity{}, nil, err
		}
		if !gceZonePathRE.MatchString(raw) {
			return "", api.NodeIdentity{}, nil, fmt.Errorf("reading node identity: the metadata server returned zone %q, which is not a GCE zone path (projects/<project>/zones/<zone>); pass %s", truncateForError(raw, maxErrorValueRunes), zoneFlag)
		}
		node.Zone = raw[strings.LastIndex(raw, "/")+1:]
		resolved = append(resolved, "zone", node.Zone)
	}
	return platform, node, resolved, nil
}

func truncateForError(s string, maxRunes int) string {
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i] + "..."
		}
		count++
	}
	return s
}
