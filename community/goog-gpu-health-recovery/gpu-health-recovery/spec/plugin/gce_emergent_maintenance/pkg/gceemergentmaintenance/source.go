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

package gceemergentmaintenance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// Metadata ingestion modes: the values of params["source"], and of "source" in
// rawOutput.
const (
	// sourceMDS queries the GCE Metadata Server. It is the default.
	sourceMDS = "mds"
	// sourceFile reads the file configKeyEMFilePath names. It is for hermetic
	// tests and local simulation.
	sourceFile = "file"
)

// Metadata server request.
const (
	// defaultMetadataHost is the host queried when configKeyMetadataHost is
	// omitted or empty.
	defaultMetadataHost = "169.254.169.254"
	// upcomingMaintenancePath is the path and query of the request URL.
	upcomingMaintenancePath = "/computeMetadata/v1/instance/upcoming-maintenance?alt=json"
	// metadataFlavorHeader and metadataFlavorValue are the header every
	// request must carry.
	metadataFlavorHeader = "Metadata-Flavor"
	metadataFlavorValue  = "Google"
	// requestTimeout bounds one metadata server request, headers and body.
	requestTimeout = 5 * time.Second
	// queryErrorPrefix starts the reason of every failed metadata server
	// request.
	queryErrorPrefix = "querying upcoming-maintenance from mds: "
)

// Collection limits.
const (
	// maxPayloadBytes is the largest metadata server response body or
	// configKeyEMFilePath file the plugin accepts.
	maxPayloadBytes = 1 << 20
	// maxRetries is how many times collect retries a failed attempt, so a
	// run makes at most maxRetries+1 attempts.
	maxRetries = 2
)

// fileKeyUpcomingMaintenance is the only top-level key allowed in the
// configKeyEMFilePath file.
const fileKeyUpcomingMaintenance = "upcoming_maintenance"

// logFunc writes one line to the plugin's log.
type logFunc func(format string, args ...any)

// attempt is the outcome of one read of a source.
type attempt struct {
	// raw is the verbatim payload, copied into rawOutput. It is "" when the
	// read produced no payload, or when the payload is larger than
	// maxPayloadBytes or is not valid UTF-8.
	raw string
	// state is the normalized maintenance state. It is set only when err is
	// nil.
	state maintenanceState
	// err says why the attempt failed; its text is the testPluginError
	// reason. Nil means the attempt succeeded.
	err error
}

// source reads the upcoming-maintenance state from one place.
type source interface {
	// label returns the "source" value for rawOutput: sourceMDS or sourceFile.
	label() string
	// read makes one attempt to read and parse the payload. It does not retry.
	read(ctx context.Context) attempt
}

// newSource returns the source for mode, which is sourceMDS or sourceFile. An
// error is a configuration error that is never retried.
//
//   - sourceMDS selects an mdsSource for cfg.metadataHost, and ignores
//     cfg.emFilePath. An invalid host is an error.
//   - sourceFile selects a fileSource for cfg.emFilePath, and ignores
//     cfg.metadataHost. An empty path is an error:
//     `em_file_path must be set when params["source"] is "file"`.
func newSource(mode string, cfg pluginConfig) (source, error) {
	switch mode {
	case sourceMDS:
		host, err := metadataHost(cfg.metadataHost)
		if err != nil {
			return nil, err
		}
		return newMDSSource(host), nil
	case sourceFile:
		path := cfg.emFilePath
		if path == "" {
			return nil, fmt.Errorf("%s must be set when params[%q] is %q", configKeyEMFilePath, paramSource, sourceFile)
		}
		return &fileSource{path: path}, nil
	}
	// Unreachable: validateRequest only returns the two modes above.
	return nil, fmt.Errorf("unsupported source %q", mode)
}

// metadataHost returns the host or host:port to query, given the value of
// configKeyMetadataHost. An empty value means defaultMetadataHost. A
// leading "http://" is stripped, and the rest must be a bare host or host:port.
// Anything else is an error: another scheme such as "https://", a path or
// trailing slash, a query, userinfo, whitespace, or an invalid port. The error
// reads like
// `invalid metadata_host "https://169.254.169.254": scheme "https" is not supported`.
func metadataHost(value string) (string, error) {
	if value == "" {
		return defaultMetadataHost, nil
	}
	fail := func(err error) (string, error) {
		return "", fmt.Errorf("invalid %s %q: %v", configKeyMetadataHost, value, err)
	}

	rest := strings.TrimPrefix(value, "http://")
	if i := strings.Index(rest, "://"); i >= 0 {
		return fail(fmt.Errorf("scheme %q is not supported", rest[:i]))
	}
	if err := checkMetadataHostChars(rest); err != nil {
		return fail(err)
	}

	port, hasPort, err := parseMetadataHostPort(rest)
	if err != nil {
		return fail(err)
	}
	if hasPort {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return fail(fmt.Errorf("invalid port %q", port))
		}
	}
	return rest, nil
}

// checkMetadataHostChars rejects an empty host, whitespace/control characters,
// and URL delimiters that are not permitted in metadata_host.
func checkMetadataHostChars(rest string) error {
	if rest == "" {
		return errors.New("host is empty")
	}
	for _, r := range rest {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return errors.New("whitespace and control characters are not allowed")
		}
	}
	switch {
	case strings.ContainsAny(rest, `/\`):
		return errors.New("a path is not allowed")
	case strings.Contains(rest, "?"):
		return errors.New("a query is not allowed")
	case strings.Contains(rest, "#"):
		return errors.New("a fragment is not allowed")
	case strings.Contains(rest, "@"):
		return errors.New("userinfo is not allowed")
	}
	return nil
}

// parseMetadataHostPort validates the host portion of rest and extracts an
// optional port string.
func parseMetadataHostPort(rest string) (port string, hasPort bool, err error) {
	if strings.HasPrefix(rest, "[") {
		return parseIPv6HostPort(rest)
	}
	return parsePlainHostPort(rest)
}

// parseIPv6HostPort validates a bracketed IPv6 literal ([addr] or [addr]:port).
func parseIPv6HostPort(rest string) (port string, hasPort bool, err error) {
	end := strings.Index(rest, "]")
	if end < 0 {
		return "", false, errors.New("missing ']' after the IPv6 address")
	}
	addr, err := netip.ParseAddr(rest[1:end])
	if err != nil || !addr.Is6() || addr.Zone() != "" {
		return "", false, fmt.Errorf("invalid IPv6 address %q", rest[1:end])
	}
	tail := rest[end+1:]
	if tail == "" {
		return "", false, nil
	}
	if tail[0] != ':' {
		return "", false, errors.New("unexpected text after the IPv6 address")
	}
	return tail[1:], true, nil
}

// parsePlainHostPort validates a hostname or IPv4 address with an optional port.
func parsePlainHostPort(rest string) (port string, hasPort bool, err error) {
	host := rest
	if i := strings.LastIndex(rest, ":"); i >= 0 {
		host, port, hasPort = rest[:i], rest[i+1:], true
	}
	if host == "" {
		return "", false, errors.New("host is empty")
	}
	for _, r := range host {
		if !isHostRune(r) {
			return "", false, fmt.Errorf("invalid host %q", host)
		}
	}
	return port, hasPort, nil
}

// isHostRune reports whether r may appear in a host name or IPv4 address.
func isHostRune(r rune) bool {
	return 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || r == '.' || r == '-' || r == '_'
}

// mdsSource reads upcoming-maintenance from the GCE Metadata Server.
type mdsSource struct {
	// url is http://<host><upcomingMaintenancePath>.
	url string
	// client sends the requests. It ignores the proxy environment variables,
	// does not follow redirects, and times out after requestTimeout.
	client *http.Client
}

// newMDSSource returns the mdsSource for host, a host or host:port.
func newMDSSource(host string) *mdsSource {
	return &mdsSource{
		url: "http://" + host + upcomingMaintenancePath,
		client: &http.Client{
			Timeout: requestTimeout,
			// A nil Proxy ignores the proxy environment variables. Each
			// attempt uses its own connection, so one broken connection
			// can't fail the retries too.
			Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true},
			// A redirect is returned as the response, a non-200 status.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// label returns sourceMDS.
func (s *mdsSource) label() string { return sourceMDS }

// read sends one GET for s.url with the Metadata-Flavor header, bound to ctx
// and to requestTimeout.
//
//   - HTTP 200 with a non-empty body: the body goes to parsePayload.
//   - HTTP 200 with an empty or whitespace-only body: the attempt fails with
//     parseErrorPrefix + "empty response body from mds".
//   - HTTP 503 whose body parsePayload maps to noMaintenance through a
//     "no notifications" error: the attempt succeeds.
//   - Any other status, including a 503 with any other body: the attempt fails
//     with `querying upcoming-maintenance from mds: GET <url> returned HTTP
//     <code>`.
//   - A network error or timeout: the attempt fails with
//     `querying upcoming-maintenance from mds: <error>`.
//
// A body larger than maxPayloadBytes or not valid UTF-8 is not kept in
// attempt.raw, and with HTTP 200 fails the attempt as unparsable.
func (s *mdsSource) read(ctx context.Context) attempt {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url, nil)
	if err != nil {
		return attempt{err: errors.New(queryErrorPrefix + err.Error())}
	}
	req.Header.Set(metadataFlavorHeader, metadataFlavorValue)

	resp, err := s.client.Do(req)
	if err != nil {
		return attempt{err: queryError(ctx, err)}
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPayloadBytes+1))
	if err != nil {
		return attempt{err: queryError(ctx, err)}
	}
	return s.parseResponse(resp.StatusCode, body)
}

// parseResponse turns one HTTP status and body from the metadata server into
// an attempt.
func (s *mdsSource) parseResponse(statusCode int, body []byte) attempt {
	raw, boundsErr := checkMDSBody(body)
	statusErr := fmt.Errorf("%sGET %s returned HTTP %d", queryErrorPrefix, s.url, statusCode)

	switch statusCode {
	case http.StatusOK:
		if boundsErr != nil {
			return attempt{err: boundsErr}
		}
		if len(bytes.TrimSpace(body)) == 0 {
			return attempt{raw: raw, err: errors.New(parseErrorPrefix + "empty response body from mds")}
		}
		state, err := parsePayload(body)
		return attempt{raw: raw, state: state, err: err}
	case http.StatusServiceUnavailable:
		if boundsErr == nil {
			if state, noNotifications, err := parse(body); err == nil && noNotifications {
				return attempt{raw: raw, state: state}
			}
		}
		return attempt{raw: raw, err: statusErr}
	default:
		return attempt{raw: raw, err: statusErr}
	}
}

// checkMDSBody verifies size and UTF-8 validity of body. When invalid, raw is
// "" and boundsErr describes why the body may not be parsed or kept.
func checkMDSBody(body []byte) (raw string, boundsErr error) {
	switch {
	case len(body) > maxPayloadBytes:
		return "", fmt.Errorf("%sresponse body from mds is larger than %d bytes", parseErrorPrefix, maxPayloadBytes)
	case !utf8.Valid(body):
		return "", errors.New(parseErrorPrefix + "response body from mds is not valid UTF-8")
	default:
		return string(body), nil
	}
}

// queryError returns the attempt error for err, a failure to send the request
// or to read the response. A cancelled ctx is reported as ctx's own error.
func queryError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	// Drop the `Get "<url>": ` that the HTTP client puts before the cause.
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	return errors.New(queryErrorPrefix + err.Error())
}

// fileSource reads the maintenance state from the file configKeyEMFilePath
// names.
type fileSource struct {
	// path is the value of configKeyEMFilePath.
	path string
}

// label returns sourceFile.
func (s *fileSource) label() string { return sourceFile }

// read reads and decodes the file once. The file holds one JSON object whose
// only allowed key is fileKeyUpcomingMaintenance:
//
//   - A JSON object goes to parsePayload; attempt.raw is its compact JSON.
//   - A JSON string, such as "NONE" or stringified JSON, goes to parsePayload;
//     attempt.raw is the string.
//   - An omitted key or null maps to noMaintenance without parsing;
//     attempt.raw is "". So does an empty or whitespace-only string;
//     attempt.raw is the string.
//
// The attempt fails for any other JSON type, any other top-level key, malformed
// JSON, or a path that is missing, unreadable, or not a regular file. A read
// error reads like
// `reading em_file_path "/tmp/em.json": open /tmp/em.json: no such file or directory`.
// A file larger than maxPayloadBytes or not valid UTF-8 also fails the attempt,
// and is not kept in attempt.raw.
func (s *fileSource) read(ctx context.Context) attempt {
	data, err := s.readFile()
	if err != nil {
		return attempt{err: err}
	}

	obj, err := decodeObject(data)
	if err != nil {
		return attempt{err: fmt.Errorf("%sdecoding %s file: %v", parseErrorPrefix, configKeyEMFilePath, err)}
	}
	for key := range obj {
		if key != fileKeyUpcomingMaintenance {
			return attempt{err: fmt.Errorf("%sunsupported top-level key %q in %s file, want only %q", parseErrorPrefix, key, configKeyEMFilePath, fileKeyUpcomingMaintenance)}
		}
	}

	value := bytes.TrimSpace(obj[fileKeyUpcomingMaintenance])
	switch {
	case len(value) == 0 || string(value) == "null":
		return attempt{state: noMaintenance}
	case value[0] == '{':
		var compact bytes.Buffer
		if err := json.Compact(&compact, value); err != nil {
			// Unreachable: decodeObject only returns valid JSON values.
			return attempt{err: errors.New(parseErrorPrefix + err.Error())}
		}
		state, err := parsePayload(compact.Bytes())
		return attempt{raw: compact.String(), state: state, err: err}
	case value[0] == '"':
		str, ok := asString(value)
		if !ok {
			// Unreachable: decodeObject only returns valid JSON values.
			return attempt{err: fmt.Errorf("%sinvalid %s string", parseErrorPrefix, fileKeyUpcomingMaintenance)}
		}
		if strings.TrimSpace(str) == "" {
			return attempt{raw: str, state: noMaintenance}
		}
		state, err := parsePayload([]byte(str))
		return attempt{raw: str, state: state, err: err}
	}
	return attempt{err: fmt.Errorf("%s%s must be a JSON object or string, got %s", parseErrorPrefix, fileKeyUpcomingMaintenance, describe(value))}
}

// readFile returns the content of s.path, which must be a regular file of at
// most maxPayloadBytes of valid UTF-8.
func (s *fileSource) readFile() ([]byte, error) {
	readErr := func(err error) error {
		return fmt.Errorf("reading %s %q: %v", configKeyEMFilePath, s.path, err)
	}
	// O_NONBLOCK keeps the open from blocking on a FIFO with no writer.
	f, err := os.OpenFile(s.path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, readErr(err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, readErr(err)
	}
	if !info.Mode().IsRegular() {
		return nil, readErr(errors.New("not a regular file"))
	}
	data, err := io.ReadAll(io.LimitReader(f, maxPayloadBytes+1))
	if err != nil {
		return nil, readErr(err)
	}
	if len(data) > maxPayloadBytes {
		return nil, fmt.Errorf("%s%s file is larger than %d bytes", parseErrorPrefix, configKeyEMFilePath, maxPayloadBytes)
	}
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("%s%s file is not valid UTF-8", parseErrorPrefix, configKeyEMFilePath)
	}
	return data, nil
}

// collect reads src until an attempt succeeds, and returns the last attempt.
// It retries a failed attempt immediately, with no backoff, up to maxRetries
// times, and logs the reason of every failed attempt. A cancelled ctx stops it
// at once, with ctx's error in attempt.err.
func collect(ctx context.Context, src source, logf logFunc) attempt {
	var a attempt
	for n := 1; ; n++ {
		if err := ctx.Err(); err != nil {
			return attempt{raw: a.raw, err: err}
		}
		a = src.read(ctx)
		if a.err == nil {
			return a
		}
		if err := ctx.Err(); err != nil {
			return attempt{raw: a.raw, err: err}
		}
		if n > maxRetries {
			logf("attempt %d of %d failed: %v", n, maxRetries+1, a.err)
			return a
		}
		logf("attempt %d of %d failed, retrying: %v", n, maxRetries+1, a.err)
	}
}
