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

//go:build linux

// Metadata source configuration and ingestion tests in mds and file modes.

package e2etest

import (
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"community/goog-gpu-health-recovery/gpu-health-recovery/spec/plugin/gce_emergent_maintenance/e2etest/fakemds"
)

// countRequests returns how many requests the fake MDS received for path.
func countRequests(mds *fakemds.Server, path string) int {
	n := 0
	for _, req := range mds.Requests() {
		if req.Path == path {
			n++
		}
	}
	return n
}

// TestMetadataHostOverride checks that metadata_host accepts a host:port with
// or without an http:// prefix.
func TestMetadataHostOverride(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		prefix string
	}{
		{name: "bare_host_port", prefix: ""},
		{name: "http_prefix", prefix: "http://"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})

			r := runPlugin(t, invocation{
				args:   []string{"check"},
				stdin:  reqValidMDS,
				config: map[string]string{metadataHostKey: tc.prefix + mds.Addr()},
			})

			wantValues(t, r, t1Values)
			wantRequests(t, mds, 1)
		})
	}
}

// TestMetadataHostIPv6 checks that a bracketed IPv6 host:port works, with and
// without the http:// prefix.
func TestMetadataHostIPv6(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		prefix string
	}{
		{name: "bare_host_port", prefix: ""},
		{name: "http_prefix", prefix: "http://"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mds, err := fakemds.Listen("tcp6", "[::1]:0", fakemds.Step{Body: t1EmergentPending})
			if err != nil {
				t.Skipf("no IPv6 loopback here: %v", err)
			}
			t.Cleanup(mds.Close)

			r := runPlugin(t, invocation{
				args:   []string{"check"},
				stdin:  reqValidMDS,
				config: map[string]string{metadataHostKey: tc.prefix + mds.Addr()},
			})

			wantValues(t, r, t1Values)
			wantRequests(t, mds, 1)
		})
	}
}

// TestMetadataHostWithoutPort checks that metadata_host accepts a bare host
// without :port. Because an unprivileged test cannot bind port 80, the query
// itself may fail to connect, but metadata_host validation must succeed
// (never reporting "invalid metadata_host").
func TestMetadataHostWithoutPort(t *testing.T) {
	t.Parallel()
	for _, host := range []string{"127.0.0.1", "http://127.0.0.1", "[::1]", "http://[::1]"} {
		t.Run(host, func(t *testing.T) {
			t.Parallel()

			r := runPlugin(t, invocation{
				args:   []string{"check"},
				stdin:  reqValidMDS,
				config: map[string]string{metadataHostKey: host},
			})

			if r.perr != nil &&
				!strings.HasPrefix(r.perr.Reason, "querying upcoming-maintenance from mds:") &&
				!strings.HasPrefix(r.perr.Reason, "parsing upcoming-maintenance payload:") {
				t.Errorf("metadata_host %q failed before querying mds: %s", host, r.perr.Reason)
			}
		})
	}
}

// TestInvalidMetadataHost checks that anything other than host[:port] with an
// optional http:// prefix is a TestPluginError, with no HTTP request and no
// retry.
//
// In host, {addr} and {port} stand for the fake MDS's address and port, so a
// plugin that accepts the value and queries it anyway is caught by the
// request count.
func TestInvalidMetadataHost(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		host string
		// wantReason is an extra substring the reason must contain.
		wantReason string
	}{
		// Unsupported https scheme.
		{name: "https_scheme", host: "https://169.254.169.254", wantReason: `scheme "https" is not supported`},
		{name: "https_scheme_reachable_host", host: "https://{addr}", wantReason: `scheme "https" is not supported`},
		// Path, query, fragment, or empty host.
		{name: "path_suffix", host: "{addr}/computeMetadata"},
		{name: "trailing_slash", host: "http://{addr}/"},
		{name: "query", host: "{addr}?alt=json"},
		{name: "fragment", host: "{addr}#frag"},
		{name: "empty_host", host: "http://"},
		{name: "empty_host_with_port", host: ":{port}"},
		{name: "http_empty_host_with_port", host: "http://:{port}"},
		// Other invalid schemes, whitespace, userinfo, port, or IPv6 syntax.
		{name: "ftp_scheme", host: "ftp://169.254.169.254"},
		{name: "inner_whitespace", host: "127.0.0.1 :{port}"},
		{name: "leading_whitespace", host: " {addr}"},
		{name: "trailing_whitespace", host: "{addr} "},
		{name: "whitespace_only", host: "   "},
		{name: "uppercase_scheme", host: "HTTP://{addr}"},
		{name: "userinfo", host: "user@{addr}"},
		{name: "port_out_of_range", host: "127.0.0.1:99999"},
		{name: "port_not_a_number", host: "127.0.0.1:abc"},
		{name: "port_empty", host: "127.0.0.1:"},
		{name: "unbracketed_ipv6", host: "::1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})
			_, port, err := net.SplitHostPort(mds.Addr())
			if err != nil {
				t.Fatalf("split %q: %v", mds.Addr(), err)
			}
			host := strings.NewReplacer("{addr}", mds.Addr(), "{port}", port).Replace(tc.host)

			r := runPlugin(t, invocation{
				args:   []string{"check"},
				stdin:  reqValidMDS,
				config: map[string]string{metadataHostKey: host},
			})

			wantReasonContains(t, r, "invalid metadata_host", tc.wantReason)
			wantRejectedWithoutQuery(t, r, mds)
		})
	}
}

// TestFileModeReadsFilePath checks that with params["source"] "file", the
// plugin reads em_file_path and never contacts the MDS.
func TestFileModeReadsFilePath(t *testing.T) {
	t.Parallel()
	mds := startMDS(t, fakemds.Step{Body: t2ScheduledPending})
	path := writeEMFile(t, fileWrapper(t1EmergentPending))

	r := runPlugin(t, checkFile(mds, reqValidFile, path))

	wantValues(t, r, t1Values)
	wantSource(t, r, "file")
	wantRequests(t, mds, 0)
}

// TestMDSModeIgnoresFilePath checks that in mds mode (explicit "mds" or
// default source), em_file_path is ignored whether it names a valid file or a
// missing one. The file holds t1EmergentPending and the MDS serves
// t2ScheduledPending, so the values show which source the plugin read.
func TestMDSModeIgnoresFilePath(t *testing.T) {
	t.Parallel()
	validFile := func(t *testing.T) string { return writeEMFile(t, fileWrapper(t1EmergentPending)) }
	tests := []struct {
		name  string
		stdin string
		path  func(t *testing.T) string
	}{
		// Explicit "mds" source.
		{name: "explicit_mds_valid_file", stdin: reqValidMDS, path: validFile},
		{name: "explicit_mds_empty_file_path", stdin: reqValidMDS, path: func(*testing.T) string { return "" }},
		{name: "explicit_mds_missing_file", stdin: reqValidMDS, path: func(*testing.T) string { return "/nonexistent" }},
		// Default source.
		{name: "empty_params_valid_file", stdin: reqNoSource, path: validFile},
		{name: "empty_source_valid_file", stdin: reqEmptySource, path: validFile},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mds := startMDS(t, fakemds.Step{Body: t2ScheduledPending})

			r := runPlugin(t, checkFile(mds, tc.stdin, tc.path(t)))

			wantValues(t, r, t2Values)
			wantSource(t, r, "mds")
			wantRequests(t, mds, 1)
		})
	}
}

// startConnCounter listens on a loopback port and closes every connection it
// accepts. It returns the listener's address and a function that reports how
// many connections arrived.
func startConnCounter(t *testing.T) (addr string, conns func() int) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var n atomic.Int64
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			n.Add(1)
			_ = c.Close()
		}
	}()
	return ln.Addr().String(), func() int { return int(n.Load()) }
}

// proxyEnv returns proxy environment variables, all naming proxyAddr.
func proxyEnv(proxyAddr string) []string {
	return []string{
		"HTTP_PROXY=http://" + proxyAddr,
		"http_proxy=http://" + proxyAddr,
		"ALL_PROXY=http://" + proxyAddr,
	}
}

// nonLoopbackIPv4 returns an IPv4 address of this machine that HTTP clients
// don't exempt from proxying, if there is one.
func nonLoopbackIPv4() (string, bool) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return "", false
	}
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip := ipnet.IP.To4()
		if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
			continue
		}
		return ip.String(), true
	}
	return "", false
}

// TestProxyEnvironmentIgnored checks that with HTTP_PROXY, http_proxy, and
// ALL_PROXY set, the plugin still connects straight to metadata_host and
// never contacts the proxy.
//
// From outside the process the contract shows as: the fake MDS on a
// non-loopback address of this machine gets the request, and a listener at
// the proxy address gets no connection. The metadata host must not be loopback, because HTTP clients
// commonly bypass proxies for loopback hosts whatever the plugin does.
func TestProxyEnvironmentIgnored(t *testing.T) {
	t.Parallel()
	ip, ok := nonLoopbackIPv4()
	if !ok {
		t.Skip("no non-loopback IPv4 address here; TestProxyEnvironmentIgnoredUnroutableHost covers the proxy half")
	}
	mds, err := fakemds.Listen("tcp4", net.JoinHostPort(ip, "0"), fakemds.Step{Body: t1EmergentPending})
	if err != nil {
		t.Skipf("can't listen on %s: %v", ip, err)
	}
	t.Cleanup(mds.Close)
	proxyAddr, proxyConns := startConnCounter(t)
	inv := checkMDS(mds, reqValidMDS)
	inv.env = proxyEnv(proxyAddr)

	r := runPlugin(t, inv)

	wantValues(t, r, t1Values)
	wantRequests(t, mds, 1)
	if n := proxyConns(); n != 0 {
		t.Errorf("proxy received %d connections, want 0", n)
	}
}

// TestProxyEnvironmentIgnoredUnroutableHost checks proxy ignoring when the
// machine has only a loopback interface, such as a network-sandboxed test. The
// metadata host is in TEST-NET-1 (RFC 5737), which is never routed, so the
// query itself fails; the test checks that the proxy is never contacted and
// the run ends in a TestPluginError with an empty mds raw_output.
func TestProxyEnvironmentIgnoredUnroutableHost(t *testing.T) {
	t.Parallel()
	if ip, ok := nonLoopbackIPv4(); ok {
		t.Skipf("TestProxyEnvironmentIgnored covers proxy ignoring using %s", ip)
	}
	proxyAddr, proxyConns := startConnCounter(t)

	r := runPlugin(t, invocation{
		args:   []string{"check"},
		stdin:  reqValidMDS,
		config: map[string]string{metadataHostKey: "192.0.2.1:80"},
		env:    proxyEnv(proxyAddr),
	})

	wantError(t, r)
	wantRawOutput(t, r, "mds", "")
	if n := proxyConns(); n != 0 {
		t.Errorf("proxy received %d connections, want 0", n)
	}
}

// TestRedirectsNotFollowed checks that a 3xx response is treated as a non-200
// error like any other: it is retried twice, and the Location target is never
// requested.
func TestRedirectsNotFollowed(t *testing.T) {
	t.Parallel()
	for _, status := range []int{301, 302, 307} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			t.Parallel()
			const target = "/redirect-target"
			mds := startMDS(t, fakemds.Step{Status: status, Header: map[string]string{"Location": target}})
			mds.Handle(target, fakemds.Step{Body: t1EmergentPending})

			r := runPlugin(t, checkMDS(mds, reqValidMDS))

			wantReasonContains(t, r, fmt.Sprintf("returned HTTP %d", status))
			if n := countRequests(mds, fakemds.Path); n != maxAttempts {
				t.Errorf("upcoming-maintenance was requested %d times, want %d", n, maxAttempts)
			}
			if n := countRequests(mds, target); n != 0 {
				t.Errorf("redirect target was requested %d times, want 0", n)
			}
		})
	}
}

// TestFileModeRequiresFilePath checks that file mode with em_file_path
// omitted (including an empty {} plugin config) or empty is a configuration
// error.
func TestFileModeRequiresFilePath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		config func(mds *fakemds.Server) map[string]string
	}{
		{
			name: "omitted",
			config: func(mds *fakemds.Server) map[string]string {
				return map[string]string{metadataHostKey: mds.Addr()}
			},
		},
		{
			name: "empty",
			config: func(mds *fakemds.Server) map[string]string {
				return map[string]string{metadataHostKey: mds.Addr(), emFilePathKey: ""}
			},
		},
		{
			name: "empty_config_object",
			config: func(*fakemds.Server) map[string]string {
				return map[string]string{}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mds := startMDS(t, fakemds.Step{Body: t1EmergentPending})

			r := runPlugin(t, invocation{
				args:   []string{"check"},
				stdin:  reqValidFile,
				config: tc.config(mds),
			})

			wantReason(t, r, `em_file_path must be set when params["source"] is "file"`)
			wantRawOutput(t, r, "file", "")
			wantRequests(t, mds, 0)
		})
	}
}

// TestFileModeWithoutPluginConfig checks that with no plugin config file
// there is no em_file_path either, yielding the same configuration error
// rather than an invalid plugin config error.
func TestFileModeWithoutPluginConfig(t *testing.T) {
	t.Parallel()

	r := runPlugin(t, invocation{args: []string{"check"}, stdin: reqValidFile})

	wantReason(t, r, `em_file_path must be set when params["source"] is "file"`)
	wantRawOutput(t, r, "file", "")
}

// TestFileModeIgnoresMetadataHost checks that file mode never reads
// metadata_host, so an invalid value doesn't matter.
func TestFileModeIgnoresMetadataHost(t *testing.T) {
	t.Parallel()
	path := writeEMFile(t, fileWrapper(t1EmergentPending))

	r := runPlugin(t, invocation{
		args:   []string{"check"},
		stdin:  reqValidFile,
		config: map[string]string{emFilePathKey: path, metadataHostKey: "https://169.254.169.254"},
	})

	wantValues(t, r, t1Values)
	wantSource(t, r, "file")
}

// TestUnsupportedSourceWithFilePath checks that an unsupported source fails
// request validation even when em_file_path names a valid file, and
// raw_output names source "mds", not "file".
func TestUnsupportedSourceWithFilePath(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"gke-k8s-api", "FILE"} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			mds := startMDS(t, fakemds.Step{Body: t2ScheduledPending})
			path := writeEMFile(t, fileWrapper(t1EmergentPending))

			r := runPlugin(t, checkFile(mds, requestWithSource(t, source), path))

			wantReasonContains(t, r, `unsupported params["source"]`)
			wantRejectedWithoutQuery(t, r, mds)
		})
	}
}
