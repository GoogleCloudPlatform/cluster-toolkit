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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/orchestrator/k8s"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8syaml "sigs.k8s.io/yaml"

	"hpc-toolkit/pkg/shell"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func TestMain(m *testing.M) {
	_ = os.Unsetenv(refreshCredentialsEnv)
	_ = os.Unsetenv(shell.AirGappedEnvVar)
	_ = os.Unsetenv(k8s.LabelSchemeEnvVar)
	_ = os.Unsetenv(k8s.DisableJobSetEnvVar)
	_ = os.Unsetenv(k8s.DisableKueueEnvVar)
	shell.SetDefaultAirGapped(false)
	os.Exit(m.Run())
}

const (
	testProject  = "my-project"
	testLocation = "us-central1"
	testCluster  = "my-cluster"
	testDNSHost  = "gke-abc123-123456789012.us-central1.gke.goog"
	testPublicIP = "203.0.113.10"
	testCAPEM    = "-----BEGIN CERTIFICATE-----\nfakeca\n-----END CERTIFICATE-----\n"

	getCredsIP  = "gcloud container clusters get-credentials my-cluster --location us-central1 --project my-project"
	getCredsDNS = getCredsIP + " --dns-endpoint"
	probeEvent  = "probe:" + k8stest.TestContext
	setNSCmd    = "kubectl config set-context " + k8stest.TestContext + " --namespace=team-ns"
)

func gkeExec() *clientcmdapi.ExecConfig {
	return &clientcmdapi.ExecConfig{
		Command:         "gke-gcloud-auth-plugin",
		APIVersion:      "client.authentication.k8s.io/v1beta1",
		InteractiveMode: clientcmdapi.IfAvailableExecInteractiveMode,
	}
}

type stubProbeResult struct {
	outcome k8s.ProbeOutcome
	detail  string
}

func attachProbeSequence(orc *GKEOrchestrator, exec *k8stest.ExactExecutor, seq ...stubProbeResult) {
	idx := 0
	orc.client.ContextProber = func(ctx string) (k8s.ProbeOutcome, string) {
		if exec != nil {
			key := "probe:" + ctx
			exec.Calls = append(exec.Calls, key)
			exec.CallCount[key]++
		}
		if len(seq) == 0 {
			return k8s.ProbeOK, ""
		}
		res := seq[min(idx, len(seq)-1)]
		idx++
		return res.outcome, res.detail
	}
}

func testClusterDesc(allowDNS, publicIP bool) gkeCluster {
	desc := gkeCluster{
		Endpoint:   testPublicIP,
		MasterAuth: &gkeMasterAuth{ClusterCaCertificate: base64.StdEncoding.EncodeToString([]byte(testCAPEM))},
		ControlPlaneEndpointsConfig: &controlPlaneEndpointsConfig{
			DnsEndpointConfig: &dnsEndpointConfig{AllowExternalTraffic: allowDNS, Endpoint: testDNSHost},
			IPEndpointsConfig: &ipEndpointsConfig{EnablePublicEndpoint: publicIP, PublicEndpoint: testPublicIP, PrivateEndpoint: "172.16.0.34"},
		},
	}
	return desc
}

func TestKnownEndpoints(t *testing.T) {
	desc := testClusterDesc(true, true)
	desc.PrivateClusterConfig = &gkePrivateClusterConfig{PublicEndpoint: testPublicIP, PrivateEndpoint: "172.16.0.34"}

	got := desc.knownEndpoints()

	want := map[string]endpointMode{
		"https://" + testDNSHost:  endpointModeDNS,
		"https://" + testPublicIP: endpointModeIP,
		"https://172.16.0.34":     endpointModeIP,
	}
	if len(got) != len(want) {
		t.Fatalf("knownEndpoints() = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("knownEndpoints()[%q] = %v, want %v", k, got[k], v)
		}
	}
}

func TestKnownEndpoints_EmptyDescribe(t *testing.T) {
	if got := (gkeCluster{}).knownEndpoints(); len(got) != 0 {
		t.Errorf("knownEndpoints() on empty describe = %v, want empty", got)
	}
}

func TestKnownEndpoints_DNSOnlyClusterPreservesDNSMode(t *testing.T) {
	desc := gkeCluster{
		Endpoint:             testDNSHost,
		PrivateClusterConfig: &gkePrivateClusterConfig{PublicEndpoint: testPublicIP, PrivateEndpoint: "172.16.0.34"},
		ControlPlaneEndpointsConfig: &controlPlaneEndpointsConfig{
			DnsEndpointConfig: &dnsEndpointConfig{AllowExternalTraffic: true, Endpoint: testDNSHost},
			IPEndpointsConfig: &ipEndpointsConfig{Enabled: new(false), PublicEndpoint: testPublicIP, PrivateEndpoint: "172.16.0.34"},
		},
	}
	got := desc.knownEndpoints()
	if len(got) != 1 || got["https://"+testDNSHost] != endpointModeDNS {
		t.Fatalf("knownEndpoints() for DNS-only cluster = %v, want only https://%s -> DNS", got, testDNSHost)
	}

	// Even when Enabled is omitted (legacy response), DNS wins when Endpoint mirrors the DNS host.
	desc.ControlPlaneEndpointsConfig.IPEndpointsConfig.Enabled = nil
	if got := desc.knownEndpoints(); got["https://"+testDNSHost] != endpointModeDNS {
		t.Fatalf("knownEndpoints() with mirrored Endpoint = %v, want https://%s -> DNS", got, testDNSHost)
	}
}

func TestEvaluateExistingContext(t *testing.T) {
	caBytes := []byte(testCAPEM)
	desc := testClusterDesc(true, true)

	tests := []struct {
		name        string
		cfg         *clientcmdapi.Config
		desc        gkeCluster
		wantReuse   bool
		wantContext string
		wantMode    endpointMode
		wantReason  string
	}{
		{
			name:      "DNS-mode context with exec plugin and no CA data is reusable",
			cfg:       k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), k8stest.TestContext),
			desc:      desc,
			wantReuse: true,
			wantMode:  endpointModeDNS,
		},
		{
			name:      "IP-mode context with matching CA is reusable",
			cfg:       k8stest.KubeconfigWith("https://"+testPublicIP, caBytes, gkeExec(), k8stest.TestContext),
			desc:      desc,
			wantReuse: true,
			wantMode:  endpointModeIP,
		},
		{
			name:      "trailing slash on server is tolerated",
			cfg:       k8stest.KubeconfigWith("https://"+testPublicIP+"/", caBytes, gkeExec(), k8stest.TestContext),
			desc:      desc,
			wantReuse: true,
			wantMode:  endpointModeIP,
		},
		{
			name:      "explicit default port :443 on server is tolerated",
			cfg:       k8stest.KubeconfigWith("https://"+testPublicIP+":443", caBytes, gkeExec(), k8stest.TestContext),
			desc:      desc,
			wantReuse: true,
			wantMode:  endpointModeIP,
		},
		{
			name:      "explicit :443 with trailing slash on DNS server is tolerated",
			cfg:       k8stest.KubeconfigWith("https://"+testDNSHost+":443/", nil, gkeExec(), k8stest.TestContext),
			desc:      desc,
			wantReuse: true,
			wantMode:  endpointModeDNS,
		},
		{
			name:       "non-default port on server is not reusable",
			cfg:        k8stest.KubeconfigWith("https://"+testPublicIP+":8443", caBytes, gkeExec(), k8stest.TestContext),
			desc:       desc,
			wantReuse:  false,
			wantReason: "does not match any endpoint",
		},
		{
			name:       "missing context is not reusable",
			cfg:        clientcmdapi.NewConfig(),
			desc:       desc,
			wantReuse:  false,
			wantReason: "no kubeconfig context",
		},
		{
			name:       "server not among cluster endpoints is not reusable (recreated or foreign cluster)",
			cfg:        k8stest.KubeconfigWith("https://10.0.0.1", caBytes, gkeExec(), k8stest.TestContext),
			desc:       desc,
			wantReuse:  false,
			wantReason: "does not match any endpoint",
		},
		{
			name:       "IP-mode context with CA mismatch is not reusable",
			cfg:        k8stest.KubeconfigWith("https://"+testPublicIP, []byte("other-ca"), gkeExec(), k8stest.TestContext),
			desc:       desc,
			wantReuse:  false,
			wantReason: "certificate authority",
		},
		{
			name: "IP-mode context with CA referenced by file path is not reusable",
			cfg: func() *clientcmdapi.Config {
				c := k8stest.KubeconfigWith("https://"+testPublicIP, nil, gkeExec(), k8stest.TestContext)
				c.Clusters[k8stest.TestContext].CertificateAuthority = "/tmp/ca.crt"
				return c
			}(),
			desc:       desc,
			wantReuse:  false,
			wantReason: "certificate authority",
		},
		{
			name:       "IP-mode context when describe carries no CA fails closed",
			cfg:        k8stest.KubeconfigWith("https://"+testPublicIP, caBytes, gkeExec(), k8stest.TestContext),
			desc:       func() gkeCluster { d := testClusterDesc(true, true); d.MasterAuth = nil; return d }(),
			wantReuse:  false,
			wantReason: "certificate authority",
		},
		{
			name: "static token auth is not reusable",
			cfg: func() *clientcmdapi.Config {
				c := k8stest.KubeconfigWith("https://"+testDNSHost, nil, nil, k8stest.TestContext)
				c.AuthInfos[k8stest.TestContext].Token = "abc"
				return c
			}(),
			desc:       desc,
			wantReuse:  false,
			wantReason: "gke-gcloud-auth-plugin",
		},
		{
			name:       "exec plugin other than gke-gcloud-auth-plugin is not reusable",
			cfg:        k8stest.KubeconfigWith("https://"+testDNSHost, nil, &clientcmdapi.ExecConfig{Command: "aws"}, k8stest.TestContext),
			desc:       desc,
			wantReuse:  false,
			wantReason: "gke-gcloud-auth-plugin",
		},
		{
			name:      "exec plugin given by absolute path is accepted",
			cfg:       k8stest.KubeconfigWith("https://"+testDNSHost, nil, &clientcmdapi.ExecConfig{Command: "/usr/lib/google-cloud-sdk/bin/gke-gcloud-auth-plugin", APIVersion: "client.authentication.k8s.io/v1beta1", InteractiveMode: clientcmdapi.IfAvailableExecInteractiveMode}, k8stest.TestContext),
			desc:      desc,
			wantReuse: true,
			wantMode:  endpointModeDNS,
		},
		{
			name:      "exec plugin with Windows .exe suffix is accepted",
			cfg:       k8stest.KubeconfigWith("https://"+testDNSHost, nil, &clientcmdapi.ExecConfig{Command: "gke-gcloud-auth-plugin.exe", APIVersion: "client.authentication.k8s.io/v1beta1", InteractiveMode: clientcmdapi.IfAvailableExecInteractiveMode}, k8stest.TestContext),
			desc:      desc,
			wantReuse: true,
			wantMode:  endpointModeDNS,
		},
		{
			name:      "exec plugin with uppercase .EXE suffix and backslash Windows install path is accepted",
			cfg:       k8stest.KubeconfigWith("https://"+testDNSHost, nil, &clientcmdapi.ExecConfig{Command: `C:\Program Files\Google\Cloud SDK\google-cloud-sdk\bin\GKE-GCLOUD-AUTH-PLUGIN.EXE`, APIVersion: "client.authentication.k8s.io/v1beta1", InteractiveMode: clientcmdapi.IfAvailableExecInteractiveMode}, k8stest.TestContext),
			desc:      desc,
			wantReuse: true,
			wantMode:  endpointModeDNS,
		},
		{
			name:      "exec plugin with v1 apiVersion and Never interactiveMode is accepted",
			cfg:       k8stest.KubeconfigWith("https://"+testDNSHost, nil, &clientcmdapi.ExecConfig{Command: "gke-gcloud-auth-plugin", APIVersion: "client.authentication.k8s.io/v1", InteractiveMode: clientcmdapi.NeverExecInteractiveMode}, k8stest.TestContext),
			desc:      desc,
			wantReuse: true,
			wantMode:  endpointModeDNS,
		},
		{
			name:       "v1 exec plugin missing interactiveMode is not reusable",
			cfg:        k8stest.KubeconfigWith("https://"+testDNSHost, nil, &clientcmdapi.ExecConfig{Command: "gke-gcloud-auth-plugin", APIVersion: "client.authentication.k8s.io/v1"}, k8stest.TestContext),
			desc:       desc,
			wantReuse:  false,
			wantReason: "exec interactiveMode",
		},
		{
			name:       "Always exec interactiveMode is not reusable in non-TTY subprocesses",
			cfg:        k8stest.KubeconfigWith("https://"+testDNSHost, nil, &clientcmdapi.ExecConfig{Command: "gke-gcloud-auth-plugin", APIVersion: "client.authentication.k8s.io/v1", InteractiveMode: clientcmdapi.AlwaysExecInteractiveMode}, k8stest.TestContext),
			desc:       desc,
			wantReuse:  false,
			wantReason: "exec interactiveMode",
		},
		{
			name:       "invalid exec interactiveMode is not reusable",
			cfg:        k8stest.KubeconfigWith("https://"+testDNSHost, nil, &clientcmdapi.ExecConfig{Command: "gke-gcloud-auth-plugin", APIVersion: "client.authentication.k8s.io/v1beta1", InteractiveMode: "Bogus"}, k8stest.TestContext),
			desc:       desc,
			wantReuse:  false,
			wantReason: "exec interactiveMode",
		},
		{
			name: "combined static token and exec plugin is not reusable",
			cfg: func() *clientcmdapi.Config {
				c := k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), k8stest.TestContext)
				c.AuthInfos[k8stest.TestContext].Token = "stale-static-token"
				return c
			}(),
			desc:       desc,
			wantReuse:  false,
			wantReason: "static credentials with exec",
		},
		{
			name: "combined client certificate and exec plugin is not reusable",
			cfg: func() *clientcmdapi.Config {
				c := k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), k8stest.TestContext)
				c.AuthInfos[k8stest.TestContext].ClientCertificateData = []byte("cert")
				return c
			}(),
			desc:       desc,
			wantReuse:  false,
			wantReason: "static credentials with exec",
		},
		{
			name: "combined auth-provider and exec plugin is not reusable",
			cfg: func() *clientcmdapi.Config {
				c := k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), k8stest.TestContext)
				c.AuthInfos[k8stest.TestContext].AuthProvider = &clientcmdapi.AuthProviderConfig{Name: "gcp"}
				return c
			}(),
			desc:       desc,
			wantReuse:  false,
			wantReason: "auth-provider and exec",
		},
		{
			name: "context referencing missing cluster entry is not reusable",
			cfg: func() *clientcmdapi.Config {
				c := k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), k8stest.TestContext)
				delete(c.Clusters, k8stest.TestContext)
				return c
			}(),
			desc:       desc,
			wantReuse:  false,
			wantReason: "references unknown cluster entry",
		},
		{
			name:       "legacy v1alpha1 exec plugin is not reusable",
			cfg:        k8stest.KubeconfigWith("https://"+testDNSHost, nil, &clientcmdapi.ExecConfig{Command: "gke-gcloud-auth-plugin", APIVersion: "client.authentication.k8s.io/v1alpha1", InteractiveMode: clientcmdapi.IfAvailableExecInteractiveMode}, k8stest.TestContext),
			desc:       desc,
			wantReuse:  false,
			wantReason: "unsupported exec apiVersion",
		},
		{
			name:       "empty exec apiVersion is not reusable",
			cfg:        k8stest.KubeconfigWith("https://"+testDNSHost, nil, &clientcmdapi.ExecConfig{Command: "gke-gcloud-auth-plugin", InteractiveMode: clientcmdapi.IfAvailableExecInteractiveMode}, k8stest.TestContext),
			desc:       desc,
			wantReuse:  false,
			wantReason: "unsupported exec apiVersion",
		},
		{
			name: "DNS-only cluster with Endpoint mirroring DNS host and no CA data is reusable",
			cfg:  k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), k8stest.TestContext),
			desc: gkeCluster{
				Endpoint: testDNSHost,
				ControlPlaneEndpointsConfig: &controlPlaneEndpointsConfig{
					DnsEndpointConfig: &dnsEndpointConfig{AllowExternalTraffic: true, Endpoint: testDNSHost},
					IPEndpointsConfig: &ipEndpointsConfig{Enabled: new(false)},
				},
			},
			wantReuse: true,
			wantMode:  endpointModeDNS,
		},
		{
			name: "renamed GKE context alias referencing canonical cluster entry is reusable",
			cfg: func() *clientcmdapi.Config {
				c := clientcmdapi.NewConfig()
				c.Clusters[k8stest.TestContext] = &clientcmdapi.Cluster{Server: "https://" + testDNSHost}
				c.AuthInfos[k8stest.TestContext] = &clientcmdapi.AuthInfo{Exec: gkeExec()}
				c.Contexts["prod-gpu"] = &clientcmdapi.Context{Cluster: k8stest.TestContext, AuthInfo: k8stest.TestContext, Namespace: "team-ns"}
				return c
			}(),
			desc:        desc,
			wantReuse:   true,
			wantContext: "prod-gpu",
			wantMode:    endpointModeDNS,
		},
		{
			name: "legacy context named after the cluster is found",
			cfg: func() *clientcmdapi.Config {
				c := clientcmdapi.NewConfig()
				c.Clusters[testCluster] = &clientcmdapi.Cluster{Server: "https://" + testDNSHost}
				c.AuthInfos["u"] = &clientcmdapi.AuthInfo{Exec: gkeExec()}
				c.Contexts[testCluster] = &clientcmdapi.Context{Cluster: testCluster, AuthInfo: "u"}
				return c
			}(),
			desc:        desc,
			wantReuse:   true,
			wantContext: testCluster,
			wantMode:    endpointModeDNS,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := evaluateExistingContext(tt.cfg, testCluster, testLocation, testProject, tt.desc)
			if got.reusable() != tt.wantReuse {
				t.Fatalf("reusable() = %v, want %v (reason=%q)", got.reusable(), tt.wantReuse, got.reason)
			}
			if tt.wantReuse {
				wantCtx := tt.wantContext
				if wantCtx == "" {
					wantCtx = k8stest.TestContext
				}
				if got.contextName != wantCtx || got.mode != tt.wantMode {
					t.Errorf("check = (context=%q, mode=%v), want (%q, %v)", got.contextName, got.mode, wantCtx, tt.wantMode)
				}
			}
			if !tt.wantReuse && !strings.Contains(got.reason, tt.wantReason) {
				t.Errorf("reason = %q, want substring %q", got.reason, tt.wantReason)
			}
		})
	}
}

func TestEvaluateExistingContext_YAMLExecInteractiveModeDefaults(t *testing.T) {
	desc := testClusterDesc(true, true)
	load := func(apiVersion string) *clientcmdapi.Config {
		t.Helper()
		raw := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: %s
  cluster:
    server: https://%s
contexts:
- name: %s
  context:
    cluster: %s
    user: %s
users:
- name: %s
  user:
    exec:
      apiVersion: %s
      command: gke-gcloud-auth-plugin
`, k8stest.TestContext, testDNSHost, k8stest.TestContext, k8stest.TestContext, k8stest.TestContext, k8stest.TestContext, apiVersion)
		cfg, err := clientcmd.Load([]byte(raw))
		if err != nil {
			t.Fatalf("clientcmd.Load(%s) error = %v", apiVersion, err)
		}
		return cfg
	}

	// client-go defaults omitted interactiveMode to IfAvailable for v1beta1 YAML, but not for v1 YAML.
	if got := evaluateExistingContext(load("client.authentication.k8s.io/v1beta1"), testCluster, testLocation, testProject, desc); !got.reusable() {
		t.Fatalf("v1beta1 YAML without interactiveMode should be reusable after client-go defaulting; got reason=%q", got.reason)
	}
	if got := evaluateExistingContext(load("client.authentication.k8s.io/v1"), testCluster, testLocation, testProject, desc); got.reusable() || !strings.Contains(got.reason, "interactiveMode") {
		t.Fatalf("v1 YAML without interactiveMode must not be reusable; got reusable=%v reason=%q", got.reusable(), got.reason)
	}
}

func TestConfigureKubectl_ReusesWorkingContext(t *testing.T) {
	exec := k8stest.NewExactExecutor(nil)
	orc := newTestGKEOrchestrator(exec)
	attachProbeSequence(orc, exec, stubProbeResult{outcome: k8s.ProbeOK})
	orc.clusterDesc = testClusterDesc(true, true)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), k8stest.TestContext))

	if err := orc.configureKubectl(testCluster, testLocation, testProject); err != nil {
		t.Fatalf("ConfigureKubectl() error = %v", err)
	}
	if exec.Count(getCredsIP)+exec.Count(getCredsDNS) != 0 {
		t.Errorf("get-credentials must not run when the existing context is valid and reachable; calls=%v", exec.Calls)
	}
	if exec.Count(probeEvent) != 1 {
		t.Errorf("probe count = %d, want 1; calls=%v", exec.Count(probeEvent), exec.Calls)
	}
}

// Reuse must not write to kubeconfig: current-context stays wherever the user left it.
func TestConfigureKubectl_ReuseDoesNotSwitchCurrentContext(t *testing.T) {
	exec := k8stest.NewExactExecutor(nil)
	orc := newTestGKEOrchestrator(exec)
	attachProbeSequence(orc, exec, stubProbeResult{outcome: k8s.ProbeOK})
	orc.clusterDesc = testClusterDesc(true, true)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), "some-other-context"))

	if err := orc.configureKubectl(testCluster, testLocation, testProject); err != nil {
		t.Fatalf("ConfigureKubectl() error = %v", err)
	}
	if orc.client.KubeContext != k8stest.TestContext {
		t.Errorf("kubeContext = %q, want %q", orc.client.KubeContext, k8stest.TestContext)
	}
	if got := []string{probeEvent}; !slices.Equal(exec.Calls, got) {
		t.Errorf("calls = %v, want only the probe (no use-context, no get-credentials)", exec.Calls)
	}
}

func TestConfigureKubectl_ReuseFallsBackToOtherEndpointOnConnectivityFailure(t *testing.T) {
	// Existing context is DNS mode but DNS is blocked for this client
	// (e.g. HTTP 431 behind a proxy). Expect regeneration in IP mode.
	exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		getCredsIP: {{ExitCode: 0}},
		setNSCmd:   {{ExitCode: 0}},
	})
	orc := newTestGKEOrchestrator(exec)
	attachProbeSequence(orc, exec,
		stubProbeResult{outcome: k8s.ProbeConnectivity, detail: "Request Header Fields Too Large"},
		stubProbeResult{outcome: k8s.ProbeOK},
	)
	orc.client.KubeClient = &k8stest.MockKubeClient{Namespace: "team-ns"}
	orc.clusterDesc = testClusterDesc(true, true)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), k8stest.TestContext))

	if err := orc.configureKubectl(testCluster, testLocation, testProject); err != nil {
		t.Fatalf("ConfigureKubectl() error = %v", err)
	}
	if exec.Count(getCredsIP) != 1 || exec.Count(getCredsDNS) != 0 {
		t.Errorf("expected exactly one IP-mode get-credentials and no DNS-mode; calls=%v", exec.Calls)
	}
	if exec.Count(probeEvent) != 2 {
		t.Errorf("probe count = %d, want 2; calls=%v", exec.Count(probeEvent), exec.Calls)
	}
}

func TestConfigureKubectl_ReuseIPContextDemotesIPAndTriesDNSFirst(t *testing.T) {
	// Existing context is IP mode (which is also the cluster's policy default),
	// and probing it times out. endpointModeOrder must swap [IP, DNS] -> [DNS, IP]
	// so get-credentials --dns-endpoint is tried before IP mode.
	exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		getCredsDNS: {{ExitCode: 0}},
		setNSCmd:    {{ExitCode: 0}},
	})
	orc := newTestGKEOrchestrator(exec)
	attachProbeSequence(orc, exec,
		stubProbeResult{outcome: k8s.ProbeConnectivity, detail: "dial tcp 203.0.113.10:443: i/o timeout"},
		stubProbeResult{outcome: k8s.ProbeOK},
	)
	orc.client.KubeClient = &k8stest.MockKubeClient{Namespace: "team-ns"}
	orc.clusterDesc = testClusterDesc(true, true)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://"+testPublicIP, []byte(testCAPEM), gkeExec(), k8stest.TestContext))

	if err := orc.configureKubectl(testCluster, testLocation, testProject); err != nil {
		t.Fatalf("ConfigureKubectl() error = %v", err)
	}
	wantOrder := []string{probeEvent, getCredsDNS, setNSCmd, probeEvent}
	if len(exec.Calls) != len(wantOrder) {
		t.Fatalf("calls = %v, want %v", exec.Calls, wantOrder)
	}
	for i := range wantOrder {
		if exec.Calls[i] != wantOrder[i] {
			t.Errorf("call[%d] = %q, want %q", i, exec.Calls[i], wantOrder[i])
		}
	}
}

func TestConfigureKubectl_ReuseUnknownProbeFailureReusesWithWarning(t *testing.T) {
	// An unrecognized probe failure on a structurally valid existing context must
	// not trigger get-credentials (which would overwrite a DNS context with IP).
	exec := k8stest.NewExactExecutor(nil)
	orc := newTestGKEOrchestrator(exec)
	attachProbeSequence(orc, exec, stubProbeResult{outcome: k8s.ProbeUnknown, detail: "unexpected probe error"})
	orc.clusterDesc = testClusterDesc(true, true)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), "some-other-context"))

	if err := orc.configureKubectl(testCluster, testLocation, testProject); err != nil {
		t.Fatalf("ConfigureKubectl() error = %v, want nil on unknown probe failure", err)
	}
	if orc.client.KubeContext != k8stest.TestContext {
		t.Errorf("kubeContext = %q, want the reused context %q", orc.client.KubeContext, k8stest.TestContext)
	}
	if exec.Count(getCredsIP)+exec.Count(getCredsDNS) != 0 {
		t.Errorf("get-credentials must not run when probe outcome is unknown on reuse path; calls=%v", exec.Calls)
	}
}

func TestConfigureKubectl_ReuseAuthFailureFailsFastWithoutRegenerating(t *testing.T) {
	exec := k8stest.NewExactExecutor(nil)
	orc := newTestGKEOrchestrator(exec)
	attachProbeSequence(orc, exec, stubProbeResult{outcome: k8s.ProbeAuth, detail: "Unauthorized"})
	orc.clusterDesc = testClusterDesc(true, true)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), k8stest.TestContext))

	err := orc.configureKubectl(testCluster, testLocation, testProject)
	if err == nil {
		t.Fatal("ConfigureKubectl() expected error on auth failure, got nil")
	}
	if !strings.Contains(err.Error(), "gcloud auth application-default login") {
		t.Errorf("error should guide the user to re-authenticate, got: %v", err)
	}
	if exec.Count(getCredsIP)+exec.Count(getCredsDNS) != 0 {
		t.Errorf("get-credentials must not run on an auth failure; calls=%v", exec.Calls)
	}
}

func TestConfigureKubectl_NoContext_DefaultIPThenFallsBackToDNS(t *testing.T) {
	// Cluster has both endpoints and the default is IP, but only the DNS
	// endpoint is reachable from this client (e.g. a VM without external egress).
	exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		getCredsIP:  {{ExitCode: 0}},
		getCredsDNS: {{ExitCode: 0}},
	})
	orc := newTestGKEOrchestrator(exec)
	attachProbeSequence(orc, exec,
		stubProbeResult{outcome: k8s.ProbeConnectivity, detail: "dial tcp 203.0.113.10:443: i/o timeout"},
		stubProbeResult{outcome: k8s.ProbeOK},
	)
	orc.clusterDesc = testClusterDesc(true, true)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(clientcmdapi.NewConfig())

	if err := orc.configureKubectl(testCluster, testLocation, testProject); err != nil {
		t.Fatalf("ConfigureKubectl() error = %v", err)
	}
	wantOrder := []string{getCredsIP, probeEvent, getCredsDNS, probeEvent}
	if len(exec.Calls) != len(wantOrder) {
		t.Fatalf("calls = %v, want %v", exec.Calls, wantOrder)
	}
	for i := range wantOrder {
		if exec.Calls[i] != wantOrder[i] {
			t.Errorf("call[%d] = %q, want %q", i, exec.Calls[i], wantOrder[i])
		}
	}
}

func TestConfigureKubectl_NoContext_PolicyDefaultDNSWhenNoPublicIP(t *testing.T) {
	exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		getCredsDNS: {{ExitCode: 0}},
	})
	orc := newTestGKEOrchestrator(exec)
	attachProbeSequence(orc, exec, stubProbeResult{outcome: k8s.ProbeOK})
	orc.clusterDesc = testClusterDesc(true, false)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(clientcmdapi.NewConfig())

	if err := orc.configureKubectl(testCluster, testLocation, testProject); err != nil {
		t.Fatalf("ConfigureKubectl() error = %v", err)
	}
	if exec.Count(getCredsDNS) != 1 || exec.Count(getCredsIP) != 0 {
		t.Errorf("expected DNS-mode get-credentials only; calls=%v", exec.Calls)
	}
}

func TestConfigureKubectl_NoContext_BothEndpointsUnreachableErrors(t *testing.T) {
	exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		getCredsIP:  {{ExitCode: 0}},
		getCredsDNS: {{ExitCode: 0}},
	})
	orc := newTestGKEOrchestrator(exec)
	attachProbeSequence(orc, exec,
		stubProbeResult{outcome: k8s.ProbeConnectivity, detail: "dial tcp 203.0.113.10:443: i/o timeout"},
		stubProbeResult{outcome: k8s.ProbeConnectivity, detail: "Request Header Fields Too Large"},
	)
	orc.clusterDesc = testClusterDesc(true, true)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(clientcmdapi.NewConfig())

	err := orc.configureKubectl(testCluster, testLocation, testProject)
	if err == nil {
		t.Fatal("expected error when both endpoints are unreachable")
	}
	for _, want := range []string{"i/o timeout", "Request Header Fields Too Large", "IP endpoint", "DNS endpoint"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should mention %q", err.Error(), want)
		}
	}
	if exec.Count(getCredsIP) != 1 || exec.Count(getCredsDNS) != 1 {
		t.Errorf("expected one attempt per endpoint mode; calls=%v", exec.Calls)
	}
}

func TestConfigureKubectl_NoContext_DNSNotAllowedDoesNotFallBack(t *testing.T) {
	exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		getCredsIP: {{ExitCode: 0}},
	})
	orc := newTestGKEOrchestrator(exec)
	attachProbeSequence(orc, exec, stubProbeResult{outcome: k8s.ProbeConnectivity, detail: "dial tcp 203.0.113.10:443: i/o timeout"})
	orc.clusterDesc = testClusterDesc(false, true)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(clientcmdapi.NewConfig())

	err := orc.configureKubectl(testCluster, testLocation, testProject)
	if err == nil {
		t.Fatal("expected error when the only available endpoint is unreachable")
	}
	if exec.Count(getCredsDNS) != 0 {
		t.Errorf("must not attempt DNS mode when external DNS traffic is disallowed; calls=%v", exec.Calls)
	}
	if !strings.Contains(err.Error(), "authorized networks") {
		t.Errorf("error should mention authorized networks remediation, got: %v", err)
	}
}

func TestConfigureKubectl_UnknownProbeFailureProceedsWithWarning(t *testing.T) {
	// Unknown probe failures must not block submission; downstream calls
	// will surface the real error with full context.
	exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		getCredsIP: {{ExitCode: 0}},
	})
	orc := newTestGKEOrchestrator(exec)
	attachProbeSequence(orc, exec, stubProbeResult{outcome: k8s.ProbeUnknown, detail: "unexpected probe error"})
	orc.clusterDesc = testClusterDesc(true, true)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(clientcmdapi.NewConfig())

	if err := orc.configureKubectl(testCluster, testLocation, testProject); err != nil {
		t.Fatalf("ConfigureKubectl() error = %v, want nil on unknown probe failure", err)
	}
	if exec.Count(getCredsDNS) != 0 {
		t.Errorf("must not flip endpoint on an unknown failure; calls=%v", exec.Calls)
	}
}

func TestConfigureKubectl_ForbiddenProbeIsTreatedAsReachable(t *testing.T) {
	exec := k8stest.NewExactExecutor(nil)
	orc := newTestGKEOrchestrator(exec)
	attachProbeSequence(orc, exec, stubProbeResult{outcome: k8s.ProbeForbidden, detail: `forbidden: User cannot get path "/version"`})
	orc.clusterDesc = testClusterDesc(true, true)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), k8stest.TestContext))

	if err := orc.configureKubectl(testCluster, testLocation, testProject); err != nil {
		t.Fatalf("ConfigureKubectl() error = %v", err)
	}
	if exec.Count(getCredsIP)+exec.Count(getCredsDNS) != 0 {
		t.Errorf("403 on /version means the endpoint is reachable; must reuse; calls=%v", exec.Calls)
	}
}

func TestConfigureKubectl_RefreshEnvForcesRegeneration(t *testing.T) {
	t.Setenv(refreshCredentialsEnv, "1")
	exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		getCredsIP: {{ExitCode: 0}},
		setNSCmd:   {{ExitCode: 0}},
	})
	orc := newTestGKEOrchestrator(exec)
	attachProbeSequence(orc, exec, stubProbeResult{outcome: k8s.ProbeOK})
	orc.client.KubeClient = &k8stest.MockKubeClient{Namespace: "team-ns"}
	orc.clusterDesc = testClusterDesc(true, true)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), k8stest.TestContext))

	if err := orc.configureKubectl(testCluster, testLocation, testProject); err != nil {
		t.Fatalf("ConfigureKubectl() error = %v", err)
	}
	if exec.Count(getCredsIP) != 1 {
		t.Errorf("%s=1 must force get-credentials even when a valid context exists; calls=%v", refreshCredentialsEnv, exec.Calls)
	}
}

func TestConfigureKubectl_RefreshEnvFalseValuesDoNotForce(t *testing.T) {
	for _, v := range []string{"", "0", "false", "FALSE", "no", "off", "OFF"} {
		t.Run("value="+v, func(t *testing.T) {
			t.Setenv(refreshCredentialsEnv, v)
			exec := k8stest.NewExactExecutor(nil)
			orc := newTestGKEOrchestrator(exec)
			attachProbeSequence(orc, exec, stubProbeResult{outcome: k8s.ProbeOK})
			orc.clusterDesc = testClusterDesc(true, true)
			orc.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), k8stest.TestContext))

			if err := orc.configureKubectl(testCluster, testLocation, testProject); err != nil {
				t.Fatalf("ConfigureKubectl() error = %v", err)
			}
			if exec.Count(getCredsIP)+exec.Count(getCredsDNS) != 0 {
				t.Errorf("value %q must not force regeneration; calls=%v", v, exec.Calls)
			}
		})
	}
}

func TestConfigureKubectl_KubeconfigLoadErrorFallsBackToRegeneration(t *testing.T) {
	exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		getCredsIP: {{ExitCode: 0}},
	})
	orc := newTestGKEOrchestrator(exec)
	attachProbeSequence(orc, exec, stubProbeResult{outcome: k8s.ProbeOK})
	orc.clusterDesc = testClusterDesc(true, true)
	orc.client.KubeconfigLoader = func() (*clientcmdapi.Config, error) { return nil, k8stest.ErrLoadKubeconfig }

	if err := orc.configureKubectl(testCluster, testLocation, testProject); err != nil {
		t.Fatalf("ConfigureKubectl() error = %v; an unreadable kubeconfig should fall back to get-credentials", err)
	}
	if exec.Count(getCredsIP) != 1 {
		t.Errorf("expected get-credentials after kubeconfig load failure; calls=%v", exec.Calls)
	}
}

// The namespace restored after get-credentials is the one already in kubeconfig.
func TestConfigureKubectl_RegenerationPreservesNamespace(t *testing.T) {
	exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		getCredsIP: {{ExitCode: 0}},
		setNSCmd:   {{ExitCode: 0}},
	})
	orc := newTestGKEOrchestrator(exec)
	attachProbeSequence(orc, exec, stubProbeResult{outcome: k8s.ProbeOK})
	orc.clusterDesc = testClusterDesc(true, true)
	// Context exists with namespace team-ns but points at an unknown server, so it is regenerated.
	orc.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://198.51.100.9", nil, gkeExec(), k8stest.TestContext))

	if err := orc.configureKubectl(testCluster, testLocation, testProject); err != nil {
		t.Fatalf("ConfigureKubectl() error = %v", err)
	}
	if exec.Count(setNSCmd) != 1 {
		t.Errorf("namespace must be restored after get-credentials; calls=%v", exec.Calls)
	}
}

// A one-off --gke-namespace must not be written into the user's kubeconfig context.
func TestConfigureKubectl_RegenerationDoesNotPersistFlagNamespace(t *testing.T) {
	exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		getCredsIP: {{ExitCode: 0}},
	})
	orc := newTestGKEOrchestrator(exec)
	attachProbeSequence(orc, exec, stubProbeResult{outcome: k8s.ProbeOK})
	orc.client.Namespace = "flag-ns" // as seeded from --gke-namespace by every entry point
	orc.clusterDesc = testClusterDesc(true, true)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(clientcmdapi.NewConfig())

	if err := orc.configureKubectl(testCluster, testLocation, testProject); err != nil {
		t.Fatalf("ConfigureKubectl() error = %v", err)
	}
	for _, c := range exec.Calls {
		if strings.Contains(c, "set-context") {
			t.Errorf("flag namespace leaked into kubeconfig: %q", c)
		}
	}
}

func TestConfigureKubectl_GetCredentialsFailureIsReturned(t *testing.T) {
	exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		getCredsIP: {{ExitCode: 1, Stderr: "ERROR: (gcloud.container.clusters.get-credentials) ResponseError: code=403"}},
	})
	orc := newTestGKEOrchestrator(exec)
	attachProbeSequence(orc, exec, stubProbeResult{outcome: k8s.ProbeOK})
	orc.clusterDesc = testClusterDesc(true, true)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(clientcmdapi.NewConfig())

	err := orc.configureKubectl(testCluster, testLocation, testProject)
	if err == nil || !strings.Contains(err.Error(), "failed to get GKE cluster credentials") {
		t.Fatalf("ConfigureKubectl() error = %v, want get-credentials failure", err)
	}
	if exec.Count(probeEvent) != 0 {
		t.Errorf("must not probe after get-credentials failed; calls=%v", exec.Calls)
	}
}

func TestShouldUseDNSEndpoint(t *testing.T) {
	tests := []struct {
		name         string
		clusterDesc  gkeCluster
		wantEndpoint bool
	}{
		{
			name:         "Nil ControlPlaneEndpointsConfig returns false",
			clusterDesc:  gkeCluster{},
			wantEndpoint: false,
		},
		{
			name: "Nil DnsEndpointConfig returns false",
			clusterDesc: gkeCluster{
				ControlPlaneEndpointsConfig: &controlPlaneEndpointsConfig{},
			},
			wantEndpoint: false,
		},
		{
			name: "DnsEndpointConfig external traffic disallowed returns false",
			clusterDesc: gkeCluster{
				ControlPlaneEndpointsConfig: &controlPlaneEndpointsConfig{
					DnsEndpointConfig: &dnsEndpointConfig{
						AllowExternalTraffic: false,
					},
				},
			},
			wantEndpoint: false,
		},
		{
			name: "DnsEndpointConfig external traffic allowed with nil IPEndpointsConfig returns true",
			clusterDesc: gkeCluster{
				ControlPlaneEndpointsConfig: &controlPlaneEndpointsConfig{
					DnsEndpointConfig: &dnsEndpointConfig{
						AllowExternalTraffic: true,
					},
				},
			},
			wantEndpoint: true,
		},
		{
			name: "Public IP endpoint enabled bypasses DNS endpoint to prevent HTTP 431 header issues",
			clusterDesc: gkeCluster{
				ControlPlaneEndpointsConfig: &controlPlaneEndpointsConfig{
					DnsEndpointConfig: &dnsEndpointConfig{
						AllowExternalTraffic: true,
					},
					IPEndpointsConfig: &ipEndpointsConfig{
						EnablePublicEndpoint: true,
					},
				},
			},
			wantEndpoint: false,
		},
		{
			name: "Public IP endpoint disabled uses DNS endpoint for external connectivity",
			clusterDesc: gkeCluster{
				ControlPlaneEndpointsConfig: &controlPlaneEndpointsConfig{
					DnsEndpointConfig: &dnsEndpointConfig{
						AllowExternalTraffic: true,
					},
					IPEndpointsConfig: &ipEndpointsConfig{
						EnablePublicEndpoint: false,
					},
				},
			},
			wantEndpoint: true,
		},
		{
			name: "IP endpoints explicitly disabled uses DNS endpoint even if EnablePublicEndpoint is true",
			clusterDesc: gkeCluster{
				ControlPlaneEndpointsConfig: &controlPlaneEndpointsConfig{
					DnsEndpointConfig: &dnsEndpointConfig{
						AllowExternalTraffic: true,
					},
					IPEndpointsConfig: &ipEndpointsConfig{
						Enabled:              new(false),
						EnablePublicEndpoint: true,
					},
				},
			},
			wantEndpoint: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.clusterDesc.shouldUseDNSEndpoint()
			if got != tt.wantEndpoint {
				t.Errorf("shouldUseDNSEndpoint() = %v, want %v", got, tt.wantEndpoint)
			}
		})
	}
}

func TestEndpointModeOrder_DNSOnlyOmitsIPFallback(t *testing.T) {
	orc := newTestOrchestrator("", func(o *GKEOrchestrator) {
		o.clusterDesc = gkeCluster{
			Endpoint: testDNSHost,
			ControlPlaneEndpointsConfig: &controlPlaneEndpointsConfig{
				DnsEndpointConfig: &dnsEndpointConfig{AllowExternalTraffic: true, Endpoint: testDNSHost},
				IPEndpointsConfig: &ipEndpointsConfig{Enabled: new(false)},
			},
		}
	})
	if got := orc.endpointModeOrder(endpointModeUnknown); !slices.Equal(got, []endpointMode{endpointModeDNS}) {
		t.Fatalf("endpointModeOrder(DNS-only) = %v, want [DNS]", got)
	}
	if got := orc.endpointModeOrder(endpointModeDNS); !slices.Equal(got, []endpointMode{endpointModeDNS}) {
		t.Fatalf("endpointModeOrder(DNS-only, avoid=DNS) = %v, want [DNS]", got)
	}

	// When both IP endpoints and external DNS are disabled, endpointModeOrder returns empty and regenerateKubeContext fails fast.
	exec := k8stest.NewExactExecutor(nil)
	disabledOrc := newTestGKEOrchestrator(exec)
	disabledOrc.clusterDesc = gkeCluster{
		ControlPlaneEndpointsConfig: &controlPlaneEndpointsConfig{
			DnsEndpointConfig: &dnsEndpointConfig{AllowExternalTraffic: false, Endpoint: testDNSHost},
			IPEndpointsConfig: &ipEndpointsConfig{Enabled: new(false)},
		},
	}
	if got := disabledOrc.endpointModeOrder(endpointModeUnknown); len(got) != 0 {
		t.Fatalf("endpointModeOrder(all-disabled) = %v, want empty", got)
	}
	err := disabledOrc.regenerateKubeContext(testCluster, testLocation, testProject, endpointModeUnknown)
	if err == nil || !strings.Contains(err.Error(), "no usable control-plane endpoint") || len(exec.Calls) != 0 {
		t.Fatalf("regenerateKubeContext(all-disabled) = (%v, calls=%v), want fast-fail with 0 calls", err, exec.Calls)
	}
}

func TestConfigureKubectl_DisabledExternalDNSFallsBackToIP(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stderr string
	}{
		{name: "allow_external_traffic disabled", stderr: "Error from server (Forbidden): control_plane_endpoints_config.dns_endpoint_config.allow_external_traffic is disabled"},
		{name: "IAM clusters.connect denied", stderr: "Error from server (Forbidden): Permission 'container.googleapis.com/clusters.connect' denied on resource"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
				getCredsIP: {{ExitCode: 0}},
				setNSCmd:   {{ExitCode: 0}},
			})
			orc := newTestGKEOrchestrator(exec)
			attachProbeSequence(orc, exec,
				stubProbeResult{outcome: k8s.ProbeConnectivity, detail: tc.stderr},
				stubProbeResult{outcome: k8s.ProbeOK},
			)
			orc.clusterDesc = testClusterDesc(false, true)
			orc.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), k8stest.TestContext))

			if err := orc.configureKubectl(testCluster, testLocation, testProject); err != nil {
				t.Fatalf("ConfigureKubectl() error = %v; calls=%v", err, exec.Calls)
			}
			wantCalls := []string{probeEvent, getCredsIP, setNSCmd, probeEvent}
			if orc.client.KubeContext != k8stest.TestContext || !slices.Equal(exec.Calls, wantCalls) {
				t.Fatalf("kubeContext=%q calls=%v, want (%q, %v)", orc.client.KubeContext, exec.Calls, k8stest.TestContext, wantCalls)
			}
		})
	}
}

func TestConfigureKubectl_DNSOnlyReuseAndFailureMessage(t *testing.T) {
	dnsOnlyDesc := gkeCluster{
		Endpoint: testDNSHost,
		ControlPlaneEndpointsConfig: &controlPlaneEndpointsConfig{
			DnsEndpointConfig: &dnsEndpointConfig{AllowExternalTraffic: true, Endpoint: testDNSHost},
			IPEndpointsConfig: &ipEndpointsConfig{Enabled: new(false)},
		},
	}

	// End-to-end reuse on a DNS-only cluster with no CA data.
	reuseExec := k8stest.NewExactExecutor(nil)
	reuseOrc := newTestGKEOrchestrator(reuseExec)
	attachProbeSequence(reuseOrc, reuseExec, stubProbeResult{outcome: k8s.ProbeOK})
	reuseOrc.clusterDesc = dnsOnlyDesc
	reuseOrc.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), k8stest.TestContext))
	if err := reuseOrc.configureKubectl(testCluster, testLocation, testProject); err != nil {
		t.Fatalf("ConfigureKubectl(DNS-only reuse) error = %v", err)
	}
	if reuseOrc.client.KubeContext != k8stest.TestContext || !slices.Equal(reuseExec.Calls, []string{probeEvent}) {
		t.Fatalf("DNS-only reuse got kubeContext=%q calls=%v, want (%q, [%q])", reuseOrc.client.KubeContext, reuseExec.Calls, k8stest.TestContext, probeEvent)
	}

	// Failed DNS-only cluster omits IP-only "authorized networks" hint and points to DNS/IAM remediation.
	failExec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		getCredsDNS: {{ExitCode: 0}},
	})
	failOrc := newTestGKEOrchestrator(failExec)
	attachProbeSequence(failOrc, failExec, stubProbeResult{outcome: k8s.ProbeConnectivity, detail: "Permission 'container.googleapis.com/clusters.connect' denied"})
	failOrc.clusterDesc = dnsOnlyDesc
	failOrc.client.KubeconfigLoader = k8stest.StaticLoader(clientcmdapi.NewConfig())
	err := failOrc.configureKubectl(testCluster, testLocation, testProject)
	if err == nil || strings.Contains(err.Error(), "authorized networks") || !strings.Contains(err.Error(), "container.clusters.connect") {
		t.Fatalf("DNS-only failure err = %v, want DNS/IAM hint without authorized networks", err)
	}
	if failExec.Count(getCredsIP) != 0 || failExec.Count(getCredsDNS) != 1 {
		t.Fatalf("DNS-only failure must not fall back to IP; calls=%v", failExec.Calls)
	}
}

func TestRefreshGKEAuth_DNSEndpoint(t *testing.T) {
	tests := []struct {
		name          string
		clusterDesc   gkeCluster
		mockResponses map[string][]shell.CommandResult
		wantErr       bool
		wantErrSubstr string
	}{
		{
			name: "Appends --dns-endpoint when shouldUseDNSEndpoint is true",
			clusterDesc: gkeCluster{
				ControlPlaneEndpointsConfig: &controlPlaneEndpointsConfig{
					DnsEndpointConfig: &dnsEndpointConfig{
						AllowExternalTraffic: true,
					},
					IPEndpointsConfig: &ipEndpointsConfig{
						EnablePublicEndpoint: false,
					},
				},
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud container clusters get-credentials my-cluster --location us-central1-a --project my-project --dns-endpoint": {
					{ExitCode: 0, Stdout: "kubeconfig entry generated"},
				},
			},
			wantErr: false,
		},
		{
			name: "Omits --dns-endpoint when public IP endpoint is available",
			clusterDesc: gkeCluster{
				ControlPlaneEndpointsConfig: &controlPlaneEndpointsConfig{
					DnsEndpointConfig: &dnsEndpointConfig{
						AllowExternalTraffic: true,
					},
					IPEndpointsConfig: &ipEndpointsConfig{
						EnablePublicEndpoint: true,
					},
				},
			},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud container clusters get-credentials my-cluster --location us-central1-a --project my-project": {
					{ExitCode: 0, Stdout: "kubeconfig entry generated"},
				},
			},
			wantErr: false,
		},
		{
			name:        "Returns timeout error when get-credentials times out",
			clusterDesc: gkeCluster{},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud container clusters get-credentials my-cluster --location us-central1-a --project my-project": {
					{ExitCode: 124, Err: context.DeadlineExceeded},
				},
			},
			wantErr:       true,
			wantErrSubstr: "timed out after",
		},
		{
			name:        "Returns execution error when gcloud fails to start",
			clusterDesc: gkeCluster{},
			mockResponses: map[string][]shell.CommandResult{
				"gcloud container clusters get-credentials my-cluster --location us-central1-a --project my-project": {
					{ExitCode: -1, Err: fmt.Errorf("executable file not found in $PATH")},
				},
			},
			wantErr:       true,
			wantErrSubstr: "failed to execute gcloud: executable file not found in $PATH",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockExec := k8stest.NewMockExecutor(tt.mockResponses)
			orc := newTestGKEOrchestrator(mockExec)
			orc.clusterDesc = tt.clusterDesc
			err := orc.refreshGKEAuth("my-cluster", "us-central1-a", "my-project", tt.clusterDesc.shouldUseDNSEndpoint())
			if (err != nil) != tt.wantErr {
				t.Errorf("refreshGKEAuth() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErrSubstr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErrSubstr)) {
				t.Errorf("refreshGKEAuth() error = %v, want substring %q", err, tt.wantErrSubstr)
			}
		})
	}
}

// Later calls must hit the configured cluster even after current-context changes.
func TestConfigureKubectl_PinsReusedContextAgainstCurrentContextChange(t *testing.T) {
	const applyCmd = "kubectl --context " + k8stest.TestContext + " apply -f job.yaml"
	exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		applyCmd: {{ExitCode: 0}},
	})
	orc := newTestGKEOrchestrator(exec)
	orc.clusterDesc = testClusterDesc(true, true)
	cfg := k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), k8stest.TestContext)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(cfg)

	if err := orc.configureKubectl(testCluster, testLocation, testProject); err != nil {
		t.Fatalf("ConfigureKubectl() error = %v", err)
	}
	if orc.client.KubeContext != k8stest.TestContext {
		t.Fatalf("kubeContext = %q, want %q", orc.client.KubeContext, k8stest.TestContext)
	}

	cfg.CurrentContext = "gke_other-project_us-central1_shared-cluster"
	if res := orc.client.Kubectl("apply", "-f", "job.yaml"); res.ExitCode != 0 {
		t.Errorf("apply was not pinned to %q; calls=%v", k8stest.TestContext, exec.Calls)
	}
}

func TestConfigureKubectl_PinsRegeneratedContext(t *testing.T) {
	exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		getCredsIP: {{ExitCode: 0}},
	})
	orc := newTestGKEOrchestrator(exec)
	orc.clusterDesc = testClusterDesc(true, true)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(clientcmdapi.NewConfig())

	if err := orc.configureKubectl(testCluster, testLocation, testProject); err != nil {
		t.Fatalf("ConfigureKubectl() error = %v", err)
	}
	if orc.client.KubeContext != k8stest.TestContext {
		t.Errorf("kubeContext = %q, want %q", orc.client.KubeContext, k8stest.TestContext)
	}
}

func TestConfigureKubectl_FailureClearsPinnedContext(t *testing.T) {
	exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		getCredsIP: {{ExitCode: 1, Stderr: "ERROR: permission denied"}},
	})
	orc := newTestGKEOrchestrator(exec)
	orc.client.KubeContext = "stale-context"
	orc.clusterDesc = testClusterDesc(true, true)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(clientcmdapi.NewConfig())

	if err := orc.configureKubectl(testCluster, testLocation, testProject); err == nil {
		t.Fatal("ConfigureKubectl() error = nil, want error")
	}
	if orc.client.KubeContext != "" {
		t.Errorf("kubeContext = %q, want empty after failure", orc.client.KubeContext)
	}
}

func TestRestConfig_PersistsRotatedOIDCTokensToKubeconfig(t *testing.T) {
	freshPayload := base64.RawURLEncoding.EncodeToString([]byte(`{"exp":4102444800}`))
	freshIDToken := "eyJhbGciOiJub25lIn0." + freshPayload + ".sig"

	var idpURL string
	idpSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/.well-known/openid-configuration" {
			_, _ = fmt.Fprintf(w, `{"issuer":%q,"token_endpoint":%q}`, idpURL, idpURL+"/token")
			return
		}
		_, _ = fmt.Fprintf(w, `{"access_token":"acc-2","token_type":"Bearer","refresh_token":"rotated-rt-2","id_token":%q}`, freshIDToken)
	}))
	t.Cleanup(idpSrv.Close)
	idpURL = idpSrv.URL

	var gotBearer atomic.Value
	apiSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBearer.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"jobset.x-k8s.io/v1alpha2","kind":"JobSetList","items":[]}`))
	}))
	t.Cleanup(apiSrv.Close)

	idpCAPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: idpSrv.Certificate().Raw})
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["oidc-clus"] = &clientcmdapi.Cluster{Server: apiSrv.URL, InsecureSkipTLSVerify: true}
	cfg.AuthInfos["oidc-user"] = &clientcmdapi.AuthInfo{
		AuthProvider: &clientcmdapi.AuthProviderConfig{
			Name: "oidc",
			Config: map[string]string{
				"idp-issuer-url":                 idpSrv.URL,
				"client-id":                      "test-client",
				"refresh-token":                  "single-use-rt-1",
				"idp-certificate-authority-data": base64.StdEncoding.EncodeToString(idpCAPEM),
			},
		},
	}
	cfg.Contexts["oidc-ctx"] = &clientcmdapi.Context{Cluster: "oidc-clus", AuthInfo: "oidc-user", Namespace: "ml-ns"}
	cfg.CurrentContext = "oidc-ctx"

	raw, err := clientcmd.Write(*cfg)
	if err != nil {
		t.Fatal(err)
	}
	kcFile := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kcFile, raw, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", kcFile)

	rawOrc, err := orchestrator.NewJobOrchestrator(orchestrator.Detection{
		Type:        orchestrator.TypeK8s,
		KubeContext: "oidc-ctx",
		ClusterName: "oidc-clus",
	})
	if err != nil {
		t.Fatalf("NewJobOrchestrator error = %v", err)
	}
	orc := rawOrc.(*GKEOrchestrator)
	orc.SetExecutor(k8stest.NewMockExecutor(nil))

	if _, err := orc.ListJobs(orchestrator.ListOptions{ClusterName: "oidc-clus"}); err != nil {
		t.Fatalf("ListJobs(OIDC) error = %v", err)
	}
	if got, _ := gotBearer.Load().(string); got != "Bearer "+freshIDToken {
		t.Errorf("API Authorization header = %q, want %q", got, "Bearer "+freshIDToken)
	}

	persisted, err := clientcmd.LoadFromFile(kcFile)
	if err != nil {
		t.Fatalf("LoadFromFile(%s): %v", kcFile, err)
	}
	persistedCfg := persisted.AuthInfos["oidc-user"].AuthProvider.Config
	if persistedCfg["refresh-token"] != "rotated-rt-2" || persistedCfg["id-token"] != freshIDToken {
		t.Fatalf("persisted OIDC config = %v, want rotated refresh-token=\"rotated-rt-2\" and refreshed id-token", persistedCfg)
	}
}

func TestConfigureKubectl_BlankContextNameIsNotReused(t *testing.T) {
	if (kubeContextCheck{}).reusable() || (kubeContextCheck{contextName: "   "}).reusable() {
		t.Fatal("expected blank/whitespace kubeContextCheck.reusable() to be false")
	}
	caBytes := []byte(testCAPEM)
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters[testCluster] = &clientcmdapi.Cluster{Server: "https://" + testPublicIP, CertificateAuthorityData: caBytes}
	cfg.AuthInfos["u"] = &clientcmdapi.AuthInfo{Exec: gkeExec()}
	cfg.Contexts["   "] = &clientcmdapi.Context{Cluster: testCluster, AuthInfo: "u"}

	exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		getCredsIP: {{ExitCode: 0}},
	})
	orc := newTestGKEOrchestrator(exec)
	attachProbeSequence(orc, exec, stubProbeResult{outcome: k8s.ProbeOK})
	orc.clusterDesc = testClusterDesc(true, true)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(cfg)

	if err := orc.configureKubectl(testCluster, testLocation, testProject); err != nil {
		t.Fatalf("ConfigureKubectl() error = %v", err)
	}
	if orc.client.KubeContext != k8stest.TestContext {
		t.Fatalf("kubeContext = %q, want %q (blank context key must not be reused)", orc.client.KubeContext, k8stest.TestContext)
	}
	if exec.Count(getCredsIP) != 1 || exec.Count(probeEvent) != 1 {
		t.Fatalf("expected get-credentials + pinned probe, got calls=%v", exec.Calls)
	}
}

func TestRefreshCredentials_ZonalDoesNotCopySiblingRegionalNamespace(t *testing.T) {
	const (
		zonalLoc   = "us-central1-a"
		zonalCtx   = "gke_my-project_us-central1-a_my-cluster"
		getZonalIP = "gcloud container clusters get-credentials my-cluster --location us-central1-a --project my-project"
	)
	// Kubeconfig holds a regional cluster with the same short name and custom namespace "team-ns".
	cfg := k8stest.KubeconfigWith("https://198.51.100.99", []byte("other-ca"), gkeExec(), k8stest.TestContext)

	exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		getZonalIP: {{ExitCode: 0}},
	})
	orc := newTestGKEOrchestrator(exec)
	orc.clusterDesc = testClusterDesc(false, true)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(cfg)

	if err := orc.configureKubectl(testCluster, zonalLoc, testProject); err != nil {
		t.Fatalf("ConfigureKubectl(zonal) error = %v; calls=%v", err, exec.Calls)
	}
	for _, call := range exec.Calls {
		if strings.Contains(call, "set-context") {
			t.Fatalf("unexpected namespace carry-over from sibling regional cluster onto zonal context: calls=%v", exec.Calls)
		}
	}
	if orc.client.KubeContext != zonalCtx {
		t.Fatalf("kubeContext = %q, want %q", orc.client.KubeContext, zonalCtx)
	}
}

func TestRefreshCredentials_BareNameDoesNotCopyAndRenamedAliasPreservesNamespace(t *testing.T) {
	// Case 1: An unrelated bare-name context (e.g. local/on-prem cluster with the same short name)
	// must NOT leak its namespace onto a newly created GKE context.
	bareCfg := clientcmdapi.NewConfig()
	bareCfg.Clusters[testCluster] = &clientcmdapi.Cluster{Server: "https://127.0.0.1:6443"}
	bareCfg.Contexts[testCluster] = &clientcmdapi.Context{Cluster: testCluster, Namespace: "dev-local"}

	execBare := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		getCredsIP: {{ExitCode: 0}},
	})
	orcBare := newTestGKEOrchestrator(execBare)
	orcBare.clusterDesc = testClusterDesc(false, true)
	orcBare.client.KubeconfigLoader = k8stest.StaticLoader(bareCfg)
	if err := orcBare.configureKubectl(testCluster, testLocation, testProject); err != nil {
		t.Fatalf("ConfigureKubectl(bare-name collision) error = %v; calls=%v", err, execBare.Calls)
	}
	for _, call := range execBare.Calls {
		if strings.Contains(call, "set-context") {
			t.Fatalf("unexpected namespace carry-over from unrelated bare-name context: calls=%v", execBare.Calls)
		}
	}

	// Case 2: A renamed GKE context alias (Context.Cluster == canonical gke_<proj>_<loc>_<clus>)
	// MUST preserve its custom namespace when credentials are refreshed.
	aliasCfg := clientcmdapi.NewConfig()
	aliasCfg.Clusters[k8stest.TestContext] = &clientcmdapi.Cluster{Server: "https://198.51.100.9"} // forces regeneration
	aliasCfg.AuthInfos[k8stest.TestContext] = &clientcmdapi.AuthInfo{Exec: gkeExec()}
	aliasCfg.Contexts["prod-gpu"] = &clientcmdapi.Context{Cluster: k8stest.TestContext, AuthInfo: k8stest.TestContext, Namespace: "team-ns"}

	execAlias := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		getCredsIP: {{ExitCode: 0}},
		setNSCmd:   {{ExitCode: 0}},
	})
	orcAlias := newTestGKEOrchestrator(execAlias)
	orcAlias.clusterDesc = testClusterDesc(false, true)
	orcAlias.client.KubeconfigLoader = k8stest.StaticLoader(aliasCfg)
	if err := orcAlias.configureKubectl(testCluster, testLocation, testProject); err != nil {
		t.Fatalf("ConfigureKubectl(renamed GKE alias) error = %v; calls=%v", err, execAlias.Calls)
	}
	if execAlias.Count(setNSCmd) != 1 {
		t.Fatalf("expected namespace preservation from renamed GKE context alias, got calls=%v", execAlias.Calls)
	}
}

func TestResolveGKEContext_ZonalFallbackAndCurrentContext(t *testing.T) {
	assertResolved := func(label string, cfg *clientcmdapi.Config, cluster, loc, proj, wantCtx, wantNS, wantCluster string) {
		t.Helper()
		ctxName, kubeCtx, clus, ok := resolveGKEContext(cfg, cluster, loc, proj)
		if !ok || kubeCtx == nil || ctxName != wantCtx || kubeCtx.Namespace != wantNS || clus != wantCluster {
			t.Fatalf("resolveGKEContext(%s) = (%q, %+v, %q, %v), want (%q, ns=%q, %q, true)", label, ctxName, kubeCtx, clus, ok, wantCtx, wantNS, wantCluster)
		}
	}

	if _, _, _, ok := resolveGKEContext(nil, "reg-clus", "us-central1", "my-proj"); ok {
		t.Fatalf("expected nil config with explicit cluster to return false")
	}

	cfg := clientcmdapi.NewConfig()
	cfg.Contexts["gke_my-proj_us-central1_reg-clus"] = &clientcmdapi.Context{
		Cluster:   "gke_my-proj_us-central1_reg-clus",
		Namespace: "reg-ns",
	}
	// Competing non-gcloud context with Cluster == "reg-clus" ensures regional gcloud name wins over FindContextByCluster.
	cfg.Contexts["aaa-competing-ctx"] = &clientcmdapi.Context{Cluster: "reg-clus", Namespace: "wrong-ns"}
	cfg.Contexts["active-ctx"] = &clientcmdapi.Context{Cluster: "active-clus", Namespace: "active-ns"}
	cfg.CurrentContext = "active-ctx"

	assertResolved("zonal->regional", cfg, " reg-clus ", " us-central1-b ", " my-proj ", "gke_my-proj_us-central1_reg-clus", "reg-ns", "reg-clus")

	// Exact zonal gcloud context takes precedence over regional fallback when both exist.
	cfg.Contexts["gke_my-proj_us-central1-b_reg-clus"] = &clientcmdapi.Context{
		Cluster:   "gke_my-proj_us-central1-b_reg-clus",
		Namespace: "zonal-ns",
	}
	assertResolved("exact zonal over regional", cfg, "reg-clus", "us-central1-b", "my-proj", "gke_my-proj_us-central1-b_reg-clus", "zonal-ns", "reg-clus")
	assertResolved("current-context", cfg, "", "", "", "active-ctx", "active-ns", "active-clus")

	if _, _, _, ok := resolveGKEContext(cfg, "missing-clus", "us-central1", "my-proj"); ok {
		t.Fatalf("expected missing explicit cluster not to fall back to current-context")
	}

	// Renamed GKE context alias (Context.Cluster == canonical gke_<proj>_<loc>_<clus>) wins over bare-name collision.
	aliasCfg := clientcmdapi.NewConfig()
	aliasCfg.Contexts["prod-gpu"] = &clientcmdapi.Context{Cluster: "gke_my-proj_us-central1_reg-clus", Namespace: "alias-ns"}
	aliasCfg.Contexts["reg-clus"] = &clientcmdapi.Context{Cluster: "reg-clus", Namespace: "local-ns"}
	assertResolved("renamed GKE alias", aliasCfg, "reg-clus", "us-central1", "my-proj", "prod-gpu", "alias-ns", "reg-clus")
}

func TestRestoreNamespaceContext(t *testing.T) {
	exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		setNSCmd: {
			{ExitCode: 0},
			{ExitCode: 1, Stderr: "permission denied"},
		},
	})
	orc := newTestGKEOrchestrator(exec)

	for _, noop := range []string{"", "   ", " default "} {
		if err := orc.restoreNamespaceContext(k8stest.TestContext, noop); err != nil {
			t.Fatalf("restoreNamespaceContext(%q) unexpected error: %v", noop, err)
		}
	}
	if len(exec.Calls) != 0 {
		t.Fatalf("expected 0 kubectl calls for blank/default namespaces, got %v", exec.Calls)
	}

	if err := orc.restoreNamespaceContext(k8stest.TestContext, "  team-ns  "); err != nil {
		t.Fatalf("restoreNamespaceContext(padded) error = %v", err)
	}
	if err := orc.restoreNamespaceContext(k8stest.TestContext, "team-ns"); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("restoreNamespaceContext(error) = %v, want permission denied", err)
	}
	if exec.Count(setNSCmd) != 2 {
		t.Fatalf("expected 2 set-context calls, got calls=%v", exec.Calls)
	}
}

func newTypeK8sInspectMockExecutor() *k8stest.MockExecutor {
	okDescribe := shell.CommandResult{ExitCode: 0, Stdout: "ok"}
	okWorkloads := shell.CommandResult{ExitCode: 0, Stdout: `{"items":[]}`}
	okLogs := shell.CommandResult{ExitCode: 0, Stdout: "controller ok"}
	okPod := shell.CommandResult{ExitCode: 0, Stdout: "workload-container\n"}
	okJobSet := shell.CommandResult{ExitCode: 0, Stdout: "\tFalse\tmain-job\n1 1\tworkload-container\n"}
	return k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get --raw /apis/kueue.x-k8s.io":  {{ExitCode: 0, Stdout: "{}"}},
		"kubectl get --raw /apis/jobset.x-k8s.io": {{ExitCode: 0, Stdout: "{}"}},
		"kubectl get nodes -o wide":               {{ExitCode: 0, Stdout: "NAME STATUS\n"}},
		"kubectl get nodes -o json":               {{ExitCode: 0, Stdout: `{"items":[]}`}},
		"kubectl get pods -n ml-ns":               {okPod, okPod, okPod},
		"kubectl get jobsets -n ml-ns -o wide":    {{ExitCode: 0, Stdout: "NAME\n"}},
		"kubectl get jobs -l gcluster.google.com/workload,!jobset.sigs.k8s.io/jobset-name": {{ExitCode: 0, Stdout: "NAME\n"}},
		"kubectl get jobsets.jobset.x-k8s.io sample-job":                                   {okJobSet, okJobSet},
		"kubectl describe ": {okDescribe, okDescribe, okDescribe, okDescribe, okDescribe},
		"kubectl logs ":     {okLogs, okLogs, okLogs, okLogs},
		"kubectl get crd topologies.kueue.x-k8s.io": {{ExitCode: 1, Stderr: "NotFound"}},
		"kubectl get workloads ":                    {okWorkloads, okWorkloads, okWorkloads},
	})
}

func TestTypeK8s_ZeroGCloudAcrossLifecycle(t *testing.T) {
	var listHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		listHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"jobset.x-k8s.io/v1alpha2","kind":"JobSetList","items":[]}`))
	}))
	t.Cleanup(srv.Close)

	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["local-k8s"] = &clientcmdapi.Cluster{Server: srv.URL}
	cfg.Contexts["k8s-ctx"] = &clientcmdapi.Context{Cluster: "local-k8s", Namespace: "ml-ns"}
	cfg.CurrentContext = "k8s-ctx"

	rawOrc, err := orchestrator.NewJobOrchestrator(orchestrator.Detection{
		Type:        orchestrator.TypeK8s,
		KubeContext: "k8s-ctx",
		ClusterName: "local-k8s",
	})
	if err != nil {
		t.Fatalf("NewJobOrchestrator(TypeK8s) error = %v", err)
	}
	orc := rawOrc.(*GKEOrchestrator)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(cfg)

	mockExec := newTypeK8sInspectMockExecutor()
	orc.SetExecutor(mockExec)

	if loc, err := orc.Initialize("local-k8s", "", ""); err != nil || loc != "" {
		t.Fatalf("Initialize(TypeK8s) = (%q, %v), want ('', nil)", loc, err)
	}
	if err := orc.configureKubectl("local-k8s", "", ""); err != nil || orc.client.KubeContext != "k8s-ctx" {
		t.Fatalf("ConfigureKubectl(TypeK8s) = (%v, %q), want (nil, \"k8s-ctx\")", err, orc.client.KubeContext)
	}
	assertTypeK8sListAndLogsZeroGCloud(t, orc, mockExec, &listHits)
	outPath := filepath.Join(t.TempDir(), "inspect.log")
	if err := orc.InspectCluster(orchestrator.InspectOptions{ClusterName: "local-k8s", OutputPath: outPath}); err != nil {
		t.Fatalf("InspectCluster(TypeK8s) error = %v", err)
	}
	assertTypeK8sInspectClean(t, mockExec, outPath)
	mockExec.AssertAllKubectlPinned(t, "k8s-ctx")

	assertInspectSanitizesClusterFilename(t, orc)
}

func assertTypeK8sListAndLogsZeroGCloud(t *testing.T, orc *GKEOrchestrator, mockExec *k8stest.MockExecutor, listHits *atomic.Int32) {
	t.Helper()
	if jobs, err := orc.ListJobs(orchestrator.ListOptions{ClusterName: "local-k8s"}); err != nil || len(jobs) != 0 || listHits.Load() != 2 {
		t.Fatalf("ListJobs(TypeK8s) = (%v, %v), listHits=%d, want ([], nil, 2)", jobs, err, listHits.Load())
	}
	if out, err := orc.GetJobLogs("sample-job", orchestrator.LogsOptions{ClusterName: "local-k8s"}); err != nil || strings.TrimSpace(out) != "controller ok" {
		t.Fatalf("GetJobLogs(TypeK8s, Follow=false) = (%q, %v), want (\"controller ok\", nil)", out, err)
	}
	if _, err := orc.GetJobLogs("sample-job", orchestrator.LogsOptions{ClusterName: "local-k8s", Follow: true}); err != nil || len(mockExec.StreamCalls) != 1 {
		t.Fatalf("GetJobLogs(TypeK8s, Follow=true) = %v, streamCalls=%v, want nil and 1 stream call", err, mockExec.StreamCalls)
	}
}

func assertTypeK8sInspectClean(t *testing.T, mockExec *k8stest.MockExecutor, outPath string) {
	t.Helper()
	for _, call := range slices.Concat(mockExec.Calls, mockExec.StreamCalls) {
		if strings.HasPrefix(call, "gcloud") {
			t.Errorf("unexpected gcloud invocation in TypeK8s mode: %q", call)
		}
		if strings.Contains(call, "local-k8s-metadata") || strings.Contains(call, "local-k8s-resources") {
			t.Errorf("TypeK8s InspectCluster queried GKE-only blueprint ConfigMap: %q", call)
		}
	}
	if len(mockExec.Calls) == 0 {
		t.Fatalf("expected kubectl diagnostic commands during InspectCluster")
	}
	inspectBytes, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", outPath, err)
	}
	if strings.Contains(string(inspectBytes), "console.cloud.google.com") {
		t.Errorf("TypeK8s InspectCluster output must not emit broken Google Cloud Console URLs")
	}
	if strings.Contains(string(inspectBytes), "mock error:") {
		t.Errorf("TypeK8s InspectCluster output contained unmocked command failure:\n%s", string(inspectBytes))
	}
}

func assertInspectSanitizesClusterFilename(t *testing.T, orc *GKEOrchestrator) {
	t.Helper()
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)
	const eksARN = "arn:aws:eks:us-west-2:123456789012:cluster/prod-ml"
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters[eksARN] = &clientcmdapi.Cluster{Server: "https://10.128.0.68:6443"}
	cfg.Contexts[eksARN] = &clientcmdapi.Context{Cluster: eksARN, Namespace: "ml-ns"}
	orc.client.KubeconfigLoader = k8stest.StaticLoader(cfg)
	orc.client.KubeContext = eksARN
	orc.client.KubeCluster = eksARN
	orc.client.ContextProber = func(string) (k8s.ProbeOutcome, string) { return k8s.ProbeOK, "" }
	orc.SetExecutor(newTypeK8sInspectMockExecutor())

	if err := orc.InspectCluster(orchestrator.InspectOptions{ClusterName: eksARN}); err != nil {
		t.Fatalf("InspectCluster(EKS ARN default output) error = %v", err)
	}
	matches, err := filepath.Glob(filepath.Join(tmpDir, "gcluster-inspect-arn-aws-eks-us-west-2-123456789012-cluster-prod-ml-*.log"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("sanitized inspect output matches = %v (err=%v), want 1 file", matches, err)
	}
	inspectBytes, err := os.ReadFile(matches[0])
	if err != nil || strings.Contains(string(inspectBytes), "mock error:") {
		t.Fatalf("sanitized inspect output err=%v or contained mock error:\n%s", err, string(inspectBytes))
	}
	for _, degenerate := range []string{"", "../..", ":::", "___"} {
		if got := sanitizeInspectFileSegment(degenerate); got != "cluster" {
			t.Errorf("sanitizeInspectFileSegment(%q) = %q, want \"cluster\"", degenerate, got)
		}
	}
}

func TestTypeK8s_ConfigureKubectlUnseeded(t *testing.T) {
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["local-k8s"] = &clientcmdapi.Cluster{Server: "https://10.128.0.68:6443"}
	cfg.Contexts["k8s-ctx"] = &clientcmdapi.Context{Cluster: "local-k8s", Namespace: "ml-ns"}
	cfg.CurrentContext = "k8s-ctx"

	orcUnseeded := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	setTestMode(orcUnseeded, orchestrator.TypeK8s)
	orcUnseeded.client.KubeconfigLoader = k8stest.StaticLoader(cfg)
	if err := orcUnseeded.configureKubectl("local-k8s", "", ""); err != nil || orcUnseeded.client.KubeContext != "k8s-ctx" {
		t.Errorf("ConfigureKubectl(unseeded TypeK8s) = (%v, %q), want (nil, \"k8s-ctx\")", err, orcUnseeded.client.KubeContext)
	}

	orcMissing := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	setTestMode(orcMissing, orchestrator.TypeK8s)
	orcMissing.client.KubeconfigLoader = k8stest.StaticLoader(cfg)
	if err := orcMissing.configureKubectl("unknown-cluster", "", ""); err == nil || !strings.Contains(err.Error(), "was not found") {
		t.Errorf("ConfigureKubectl(unknown-cluster) = %v, want context not found error", err)
	}

	orcEmpty := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	setTestMode(orcEmpty, orchestrator.TypeK8s)
	orcEmpty.client.KubeconfigLoader = k8stest.StaticLoader(clientcmdapi.NewConfig())
	if err := orcEmpty.configureKubectl("", "", ""); err == nil || !strings.Contains(err.Error(), "no current-context configured") {
		t.Errorf("ConfigureKubectl(empty kubeconfig) = %v, want no current-context configured error", err)
	}

	danglingCfg := clientcmdapi.NewConfig()
	danglingCfg.CurrentContext = "deleted-ctx"
	orcDangling := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	setTestMode(orcDangling, orchestrator.TypeK8s)
	orcDangling.client.KubeconfigLoader = k8stest.StaticLoader(danglingCfg)
	if err := orcDangling.configureKubectl("", "", ""); err == nil || !strings.Contains(err.Error(), `"deleted-ctx"`) || !strings.Contains(err.Error(), "was not found") {
		t.Errorf("ConfigureKubectl(dangling current-context) = %v, want error naming \"deleted-ctx\"", err)
	}

	orcBadLoader := newTestGKEOrchestrator(k8stest.NewMockExecutor(nil))
	setTestMode(orcBadLoader, orchestrator.TypeK8s)
	orcBadLoader.client.KubeconfigLoader = func() (*clientcmdapi.Config, error) { return nil, errors.New("load fault") }
	if err := orcBadLoader.configureKubectl("local-k8s", "", ""); err == nil || !strings.Contains(err.Error(), "load fault") {
		t.Errorf("ConfigureKubectl(bad loader) = %v, want load fault error", err)
	}
}

func TestTypeK8s_ConfigureKubectlReResolutionSyncsDynamicClient(t *testing.T) {
	var hitsA, hitsB atomic.Int32
	emptyListBody := `{"apiVersion":"jobset.x-k8s.io/v1alpha2","kind":"JobSetList","items":[]}`
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hitsA.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(emptyListBody))
	}))
	t.Cleanup(srvA.Close)
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hitsB.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(emptyListBody))
	}))
	t.Cleanup(srvB.Close)

	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["cluster-a"] = &clientcmdapi.Cluster{Server: srvA.URL}
	cfg.Clusters["cluster-b"] = &clientcmdapi.Cluster{Server: srvB.URL}
	cfg.Contexts["ctx-a"] = &clientcmdapi.Context{Cluster: "cluster-a", Namespace: "ns-a"}
	cfg.Contexts["ctx-b"] = &clientcmdapi.Context{Cluster: "cluster-b", Namespace: "ns-b"}

	rawOrc, err := orchestrator.NewJobOrchestrator(orchestrator.Detection{
		Type:        orchestrator.TypeK8s,
		KubeContext: "ctx-a",
		ClusterName: "cluster-a",
	})
	if err != nil {
		t.Fatalf("NewJobOrchestrator error = %v", err)
	}
	orc := rawOrc.(*GKEOrchestrator)
	orc.SetExecutor(k8stest.NewMockExecutor(nil))
	orc.client.KubeconfigLoader = k8stest.StaticLoader(cfg)

	if _, err := orc.ListJobs(orchestrator.ListOptions{ClusterName: "cluster-a"}); err != nil {
		t.Fatalf("ListJobs(cluster-a) error = %v", err)
	}
	if hitsA.Load() != 2 || hitsB.Load() != 0 {
		t.Fatalf("hits after cluster-a = (%d, %d), want (2, 0)", hitsA.Load(), hitsB.Load())
	}

	if _, err := orc.ListJobs(orchestrator.ListOptions{ClusterName: "cluster-b"}); err != nil {
		t.Fatalf("ListJobs(cluster-b) error = %v", err)
	}
	if hitsA.Load() != 2 || hitsB.Load() != 2 {
		t.Fatalf("hits after direct ListJobs(cluster-b) = (%d, %d), want (2, 2)", hitsA.Load(), hitsB.Load())
	}
	kc := orc.client.UsableKubeClient()
	if kc == nil {
		t.Fatal("usableKubeClient() after context switch = nil, want DefaultKubeClient bound to ctx-b")
	}
	if _, err := kc.ListJobSets("ns-b", ""); err != nil {
		t.Fatalf("usableKubeClient().ListJobSets(ns-b) error = %v", err)
	}
	if hitsA.Load() != 2 || hitsB.Load() != 3 {
		t.Fatalf("hits after cluster-b usableKubeClient = (%d, %d), want (2, 3)", hitsA.Load(), hitsB.Load())
	}
	assertUnseededClusterAndErrorInvalidation(t, cfg)
	assertSameContextGKERegenerateInvalidatesDynamicClient(t, srvA.URL, srvB.URL, &hitsA, &hitsB)
	assertInjectedDynamicClientPreserved(t, orc)
	assertSeededCurrentContextWinsOverCollidingContextName(t, emptyListBody)
}

func assertSeededCurrentContextWinsOverCollidingContextName(t *testing.T, emptyListBody string) {
	t.Helper()
	var hitsAdmin, hitsColliding atomic.Int32
	srvAdmin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hitsAdmin.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(emptyListBody))
	}))
	t.Cleanup(srvAdmin.Close)
	srvColliding := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hitsColliding.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(emptyListBody))
	}))
	t.Cleanup(srvColliding.Close)

	collidingCfg := clientcmdapi.NewConfig()
	collidingCfg.Clusters["prod"] = &clientcmdapi.Cluster{Server: srvAdmin.URL}
	collidingCfg.Clusters["other-clus"] = &clientcmdapi.Cluster{Server: srvColliding.URL}
	collidingCfg.Contexts["admin@prod"] = &clientcmdapi.Context{Cluster: "prod", Namespace: "ns-admin"}
	collidingCfg.Contexts["prod"] = &clientcmdapi.Context{Cluster: "other-clus", Namespace: "ns-other"}
	collidingCfg.CurrentContext = "admin@prod"

	det, err := (&orchestrator.Detector{
		Getenv:           func(k string) string { return map[string]string{shell.AirGappedEnvVar: "true"}[k] },
		KubeconfigLoader: k8stest.StaticLoader(collidingCfg),
	}).Detect("", "", "")
	if err != nil || det.Type != orchestrator.TypeK8s || det.KubeContext != "admin@prod" || det.ClusterName != "prod" {
		t.Fatalf("Detect() = (%+v, %v), want TypeK8s KubeContext=admin@prod ClusterName=prod", det, err)
	}
	rawOrc, err := orchestrator.NewJobOrchestrator(det)
	if err != nil {
		t.Fatalf("NewJobOrchestrator(det) error = %v", err)
	}
	orc := rawOrc.(*GKEOrchestrator)
	orc.SetExecutor(k8stest.NewMockExecutor(nil))
	orc.client.KubeconfigLoader = k8stest.StaticLoader(collidingCfg)

	if _, err := orc.ListJobs(orchestrator.ListOptions{ClusterName: det.ClusterName}); err != nil {
		t.Fatalf("ListJobs(%q) error = %v", det.ClusterName, err)
	}
	if hitsAdmin.Load() != 2 || hitsColliding.Load() != 0 {
		t.Fatalf("ListJobs(%q) hits = (admin=%d, colliding=%d), want (2, 0)", det.ClusterName, hitsAdmin.Load(), hitsColliding.Load())
	}
}

func assertSameContextGKERegenerateInvalidatesDynamicClient(t *testing.T, urlA, urlB string, hitsA, hitsB *atomic.Int32) {
	t.Helper()
	activeURL := urlA
	exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		getCredsIP: {{ExitCode: 0}},
		setNSCmd:   {{ExitCode: 0}},
	})
	orc := newTestGKEOrchestrator(exec)
	setTestMode(orc, orchestrator.TypeGKE)
	orc.client.KubeClient = nil
	orc.clusterDesc = testClusterDesc(false, true)
	orc.client.KubeconfigLoader = func() (*clientcmdapi.Config, error) {
		c := clientcmdapi.NewConfig()
		c.Clusters[k8stest.TestContext] = &clientcmdapi.Cluster{Server: activeURL}
		c.Contexts[k8stest.TestContext] = &clientcmdapi.Context{Cluster: k8stest.TestContext, Namespace: "team-ns"}
		return c, nil
	}
	orc.client.KubeContext = k8stest.TestContext

	beforeA, beforeB := hitsA.Load(), hitsB.Load()
	if kc := orc.client.UsableKubeClient(); kc == nil {
		t.Fatal("initial GKE usableKubeClient() = nil")
	} else if _, err := kc.ListJobSets("team-ns", ""); err != nil {
		t.Fatalf("initial GKE ListJobSets error = %v", err)
	}
	if hitsA.Load() != beforeA+1 || hitsB.Load() != beforeB {
		t.Fatalf("hits before same-context regenerate = (%d, %d), want (%d, %d)", hitsA.Load(), hitsB.Load(), beforeA+1, beforeB)
	}

	activeURL = urlB
	if err := orc.regenerateKubeContext(testCluster, testLocation, testProject, endpointModeUnknown); err != nil {
		t.Fatalf("regenerateKubeContext error = %v", err)
	}
	if _, err := orc.client.GetDynamicClient(); err != nil {
		t.Fatalf("getDynamicClient after same-context regenerate error = %v", err)
	}
	if _, err := orc.client.KubeClient.ListJobSets("team-ns", ""); err != nil {
		t.Fatalf("ListJobSets after same-context regenerate error = %v", err)
	}
	if hitsA.Load() != beforeA+1 || hitsB.Load() != beforeB+1 {
		t.Fatalf("hits after same-context regenerate = (%d, %d), want (%d, %d)", hitsA.Load(), hitsB.Load(), beforeA+1, beforeB+1)
	}
}

func assertUnseededClusterAndErrorInvalidation(t *testing.T, cfg *clientcmdapi.Config) {
	t.Helper()
	cfgWithCurrent := cfg.DeepCopy()
	cfgWithCurrent.CurrentContext = "ctx-a"

	rawOrc, err := orchestrator.NewJobOrchestrator(orchestrator.Detection{
		Type:        orchestrator.TypeK8s,
		KubeContext: "ctx-a",
	})
	if err != nil {
		t.Fatalf("NewJobOrchestrator(empty ClusterName) error = %v", err)
	}
	orc := rawOrc.(*GKEOrchestrator)
	orc.SetExecutor(k8stest.NewMockExecutor(nil))
	orc.client.KubeconfigLoader = k8stest.StaticLoader(cfgWithCurrent)

	if err := orc.configureKubectl("cluster-b", "", ""); err != nil || orc.client.KubeContext != "ctx-b" || orc.client.KubeCluster != "cluster-b" {
		t.Fatalf("ConfigureKubectl(cluster-b with empty initial KubeCluster) = (%v, %q, %q), want (nil, ctx-b, cluster-b)", err, orc.client.KubeContext, orc.client.KubeCluster)
	}
	if orc.client.UsableKubeClient() == nil {
		t.Fatal("usableKubeClient() after cluster-b resolution = nil, want initialized client")
	}

	if err := orc.configureKubectl("unknown-cluster", "", ""); err == nil || !strings.Contains(err.Error(), "was not found") {
		t.Fatalf("ConfigureKubectl(unknown-cluster) = %v, want error containing \"was not found\"", err)
	}
	if orc.client.DynClient != nil {
		t.Fatalf("dynClient after failed ConfigureKubectl = %v, want nil", orc.client.DynClient)
	}
	if orc.client.KubeContext != "" || orc.client.KubeCluster != "" {
		t.Fatalf("after failed ConfigureKubectl: kubeContext=%q KubeCluster=%q, want both empty", orc.client.KubeContext, orc.client.KubeCluster)
	}
	if kc := orc.client.UsableKubeClient(); kc != nil {
		t.Fatalf("usableKubeClient() after failed ConfigureKubectl = %v, want nil (must not fall back to CurrentContext)", kc)
	}
}

func assertInjectedDynamicClientPreserved(t *testing.T, orc *GKEOrchestrator) {
	t.Helper()
	// SetDynamicClient marks dynClient unmanaged so test doubles survive context switches.
	injected := &k8stest.MockDynamicClient{}
	orc.SetDynamicClient(injected)
	if err := orc.configureKubectl("cluster-a", "", ""); err != nil {
		t.Fatalf("ConfigureKubectl(cluster-a) with injected client error = %v", err)
	}
	gotDyn, err := orc.client.GetDynamicClient()
	if err != nil || gotDyn != injected {
		t.Fatalf("getDynamicClient() with injected client = (%v, %v), want (%v, nil)", gotDyn, err, injected)
	}
}

func TestTypeK8s_LogsAllPodsHintsAndBatchedStreamScaling(t *testing.T) {
	twelvePods := strings.Repeat("workload-container sidecar-a sidecar-b\n", 12)
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get pods": {
			{ExitCode: 0, Stdout: twelvePods},
			{ExitCode: 0, Stdout: twelvePods},
			{ExitCode: 0, Stdout: twelvePods},
			{ExitCode: 0, Stdout: twelvePods},
		},
		"kubectl get jobsets": {
			{ExitCode: 0, Stdout: "\tFalse\tmain-job\n12 1\n"},
			{ExitCode: 0, Stdout: "\tFalse\tmain-job\n12 1\n"},
			{ExitCode: 0, Stdout: "\tFalse\tmain-job\n12 1\n"},
			{ExitCode: 0, Stdout: "\tFalse\tmain-job\n12 1\n"},
		},
		"kubectl logs": {
			{ExitCode: 0, Stdout: "rank-0 log line\n"},
			{ExitCode: 0, Stdout: "rank-0 log line\n"},
		},
	})
	orc := newTestGKEOrchestrator(mockExec)
	setTestMode(orc, orchestrator.TypeK8s)
	orc.client.KubeContext = "k8s ctx"
	orc.client.KubeCluster = "local-k8s"
	orc.client.KubeClient = &k8stest.MockKubeClient{Namespace: "ml-ns"}

	falseVal := false
	_, err := orc.GetJobLogs("big-job", orchestrator.LogsOptions{ClusterName: "local-k8s", MainOnly: &falseVal})
	wantSnapCmd := `kubectl --context "k8s ctx" logs -n ml-ns -l jobset.sigs.k8s.io/jobset-name=big-job --all-containers --prefix --max-log-requests=36 --tail=-1`
	if err == nil || strings.Contains(err.Error(), "console.cloud.google.com") || !strings.Contains(err.Error(), `"big-job"`) || !strings.Contains(err.Error(), wantSnapCmd) {
		t.Fatalf("GetJobLogs(MainOnly=false, Follow=false) = %v, want %q without Cloud Console URL", err, wantSnapCmd)
	}

	_, err = orc.GetJobLogs("big-job", orchestrator.LogsOptions{ClusterName: "local-k8s", MainOnly: &falseVal, Follow: true})
	wantFollowCmd := `kubectl --context "k8s ctx" logs -n ml-ns -l jobset.sigs.k8s.io/jobset-name=big-job --all-containers --prefix -f --max-log-requests=36 --tail=-1`
	if err == nil || strings.Contains(err.Error(), "console.cloud.google.com") || !strings.Contains(err.Error(), wantFollowCmd) {
		t.Fatalf("GetJobLogs(MainOnly=false, Follow=true) = %v, want %q", err, wantFollowCmd)
	}

	assertTypeK8sDefaultLogsInfoOutput(t, orc, wantSnapCmd, wantFollowCmd)
	assertMainOnlyDefaultSixPodsAndGKEConsoleHints(t)
	assertTypeK8sBatchedSlowStartStreamScaling(t)
	mockExec.AssertAllKubectlPinned(t, "k8s ctx")
}

func assertMainOnlyDefaultSixPodsAndGKEConsoleHints(t *testing.T) {
	t.Helper()
	sixPods := strings.Repeat("workload-container\n", 6)
	elevenPods := strings.Repeat("workload-container\n", 11)
	exec6 := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get pods":    {{ExitCode: 0, Stdout: sixPods}},
		"kubectl get jobsets": {{ExitCode: 0, Stdout: "\tFalse\tmain-job\n6 1\tworkload-container\n"}},
		"kubectl logs":        {{ExitCode: 0, Stdout: "ok\n"}},
	})
	orc6 := newTestGKEOrchestrator(exec6)
	setTestMode(orc6, orchestrator.TypeK8s)
	orc6.client.KubeContext = "k8s-ctx"
	orc6.client.KubeCluster = "local-k8s"
	orc6.client.KubeClient = &k8stest.MockKubeClient{Namespace: "ml-ns"}
	snap6, restore6 := logging.CaptureForTesting(t)
	defer restore6()
	_, err := orc6.GetJobLogs("six-pod-job", orchestrator.LogsOptions{ClusterName: "local-k8s"})
	info6, _ := snap6()
	restore6()
	if err != nil || !strings.Contains(info6, "--main-only=false") {
		t.Fatalf("6-pod MainOnly=nil GetJobLogs = (%v, %q), want --main-only=false hint", err, info6)
	}

	exec11 := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get pods":    {{ExitCode: 0, Stdout: elevenPods}},
		"kubectl get jobsets": {{ExitCode: 0, Stdout: "\tFalse\tmain-job\n11 1\tworkload-container\n"}},
		"kubectl logs":        {{ExitCode: 0, Stdout: "ok\n"}},
	})
	orcGKE := newTestGKEOrchestrator(exec11)
	setTestMode(orcGKE, orchestrator.TypeGKE)
	orcGKE.clusterDesc = testClusterDesc(false, true)
	orcGKE.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://"+testPublicIP, []byte(testCAPEM), gkeExec(), k8stest.TestContext))
	orcGKE.client.KubeClient = &k8stest.MockKubeClient{Namespace: "ml-ns"}
	snapGKE, restoreGKE := logging.CaptureForTesting(t)
	defer restoreGKE()
	_, err = orcGKE.GetJobLogs("eleven-pod-job", orchestrator.LogsOptions{
		ClusterName:     testCluster,
		ClusterLocation: testLocation,
		ProjectID:       testProject,
	})
	infoGKE, _ := snapGKE()
	restoreGKE()
	if err != nil || !strings.Contains(infoGKE, "console.cloud.google.com") {
		t.Fatalf("11-pod GKE MainOnly=nil GetJobLogs = (%v, %q), want Cloud Console URL hint", err, infoGKE)
	}
}

func assertTypeK8sDefaultLogsInfoOutput(t *testing.T, orc *GKEOrchestrator, wantSnapCmd, wantFollowCmd string) {
	t.Helper()
	snapLogs, restoreLogs := logging.CaptureForTesting(t)
	defer restoreLogs()
	if _, err := orc.GetJobLogs("big-job", orchestrator.LogsOptions{ClusterName: "local-k8s"}); err != nil {
		t.Fatalf("GetJobLogs(MainOnly=nil, Follow=false) error = %v", err)
	}
	if _, err := orc.GetJobLogs("big-job", orchestrator.LogsOptions{ClusterName: "local-k8s", Follow: true}); err != nil {
		t.Fatalf("GetJobLogs(MainOnly=nil, Follow=true) error = %v", err)
	}
	infoOut, _ := snapLogs()
	for _, want := range []string{wantSnapCmd, wantFollowCmd} {
		if !strings.Contains(infoOut, want) {
			t.Errorf("captured info logs missing %q; got:\n%s", want, infoOut)
		}
	}
	if strings.Contains(infoOut, "console.cloud.google.com") {
		t.Errorf("captured info logs contained Cloud Console URL:\n%s", infoOut)
	}
}

func assertTypeK8sBatchedSlowStartStreamScaling(t *testing.T) {
	t.Helper()
	// Verify both JobSet container counting and live-pod ceiling fallback when only 2 of 12 pods are scheduled.
	if streams := scaleExpectedStreams(2, 6, 12, 0); streams != 36 {
		t.Errorf("scaleExpectedStreams(2, 6, 12, 0) = %d, want 36", streams)
	}
	mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get pods": {
			{ExitCode: 0, Stdout: "c1 c2 c3\nc1 c2 c3\n"},
		},
		"kubectl get jobsets": {
			{ExitCode: 0, Stdout: "\tFalse\tpathways-head\n1 1\tc1 c2\n1 11\tc1 c2 c3\n"},
		},
	})
	orc := newTestGKEOrchestrator(mockExec)
	setTestMode(orc, orchestrator.TypeK8s)
	orc.client.KubeContext = "k8s-ctx"
	orc.client.KubeCluster = "local-k8s"
	orc.client.KubeClient = &k8stest.MockKubeClient{Namespace: "ml-ns"}

	falseVal := false
	_, err := orc.GetJobLogs("batched-job", orchestrator.LogsOptions{ClusterName: "local-k8s", MainOnly: &falseVal, Follow: true})
	want := "kubectl --context k8s-ctx logs -n ml-ns -l jobset.sigs.k8s.io/jobset-name=batched-job --all-containers --prefix -f --max-log-requests=35 --tail=-1"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("GetJobLogs(batched slow-start) = %v, want %q", err, want)
	}
}

func TestTypeK8s_CancelJobPinsContextAndZeroGCloud(t *testing.T) {
	var deletedPath atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodDelete {
			deletedPath.Store(r.URL.Path)
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Status","status":"Success"}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/jobsets/job-1") {
			_, _ = w.Write([]byte(`{"apiVersion":"jobset.x-k8s.io/v1alpha2","kind":"JobSet","metadata":{"name":"job-1","namespace":"ml-ns"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"List","items":[]}`))
	}))
	t.Cleanup(srv.Close)

	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["local-k8s"] = &clientcmdapi.Cluster{Server: srv.URL}
	cfg.Contexts["k8s-ctx"] = &clientcmdapi.Context{Cluster: "local-k8s", Namespace: "ml-ns"}

	rawOrc, err := orchestrator.NewJobOrchestrator(orchestrator.Detection{
		Type:        orchestrator.TypeK8s,
		KubeContext: "k8s-ctx",
		ClusterName: "local-k8s",
	})
	if err != nil {
		t.Fatalf("NewJobOrchestrator error = %v", err)
	}
	orc := rawOrc.(*GKEOrchestrator)
	orc.client.KubeconfigLoader = k8stest.StaticLoader(cfg)
	mockExec := k8stest.NewMockExecutor(nil)
	orc.SetExecutor(mockExec)

	if err := orc.CancelJob("job-1", orchestrator.CancelOptions{ClusterName: "local-k8s"}); err != nil {
		t.Fatalf("CancelJob(TypeK8s) error = %v, want nil", err)
	}
	if got, _ := deletedPath.Load().(string); got != "/apis/jobset.x-k8s.io/v1alpha2/namespaces/ml-ns/jobsets/job-1" {
		t.Errorf("DELETE path = %q, want /apis/jobset.x-k8s.io/v1alpha2/namespaces/ml-ns/jobsets/job-1", got)
	}
	if len(mockExec.Calls) != 0 {
		t.Errorf("CancelJob(TypeK8s) unexpected subprocesses = %v, want 0", mockExec.Calls)
	}
}

func TestTypeK8s_InspectClusterFailsFastOnUnreachableOrUnauthorizedContext(t *testing.T) {
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["local-k8s"] = &clientcmdapi.Cluster{Server: "https://10.128.0.68:6443"}
	cfg.Contexts["k8s-ctx"] = &clientcmdapi.Context{Cluster: "local-k8s", Namespace: "ml-ns"}

	for _, tc := range []struct {
		name       string
		stderr     string
		wantSubstr string
	}{
		{
			name:       "unreachable_endpoint",
			stderr:     "Unable to connect to the server: dial tcp 10.128.0.68:6443: i/o timeout",
			wantSubstr: "unreachable",
		},
		{
			name:       "connection_refused_kubectl_rewrite",
			stderr:     "The connection to the server 127.0.0.1:6443 was refused - did you specify the right host or port?",
			wantSubstr: "unreachable",
		},
		{
			name:       "service_unavailable_503",
			stderr:     "Error from server (ServiceUnavailable): the server is currently unable to handle the request",
			wantSubstr: "unreachable",
		},
		{
			name:       "expired_credentials",
			stderr:     "error: You must be logged in to the server (Unauthorized)",
			wantSubstr: "authentication to Kubernetes context",
		},
		{
			name:       "expired_oidc_id_token",
			stderr:     "Unable to connect to the server: No valid id-token, and cannot refresh without refresh-token",
			wantSubstr: "authentication to Kubernetes context",
		},
		{
			name:       "missing_certificate_authority_file",
			stderr:     "error: unable to read certificate-authority /missing/ca.crt for local-k8s due to open /missing/ca.crt: no such file or directory",
			wantSubstr: "cannot verify Kubernetes context",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockExec := k8stest.NewMockExecutor(nil)
			orc := newTestGKEOrchestrator(mockExec)
			probeCalls := 0
			orc.client.ContextProber = func(string) (k8s.ProbeOutcome, string) {
				probeCalls++
				return k8s.ClassifyProbeFailure(tc.stderr), tc.stderr
			}
			setTestMode(orc, orchestrator.TypeK8s)
			orc.client.KubeconfigLoader = k8stest.StaticLoader(cfg)
			orc.client.KubeContext = "k8s-ctx"
			orc.client.KubeCluster = "local-k8s"
			outPath := filepath.Join(t.TempDir(), "must-not-exist.log")

			err := orc.InspectCluster(orchestrator.InspectOptions{ClusterName: "local-k8s", OutputPath: outPath})
			if err == nil || !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("InspectCluster(%s) = %v, want error containing %q", tc.name, err, tc.wantSubstr)
			}
			if _, statErr := os.Stat(outPath); !os.IsNotExist(statErr) {
				t.Errorf("InspectCluster(%s) created %s despite pre-flight failure", tc.name, outPath)
			}
			if probeCalls != 1 || len(mockExec.Calls) != 0 {
				t.Errorf("InspectCluster(%s) probeCalls=%d subprocess calls=%v, want 1 in-process probe and 0 subprocesses", tc.name, probeCalls, mockExec.Calls)
			}
		})
	}

	assertTypeK8sInspectProceedsOnForbiddenAndUnknownProbe(t, cfg)
}

func assertTypeK8sInspectProceedsOnForbiddenAndUnknownProbe(t *testing.T, cfg *clientcmdapi.Config) {
	t.Helper()
	for _, tc := range []struct {
		name     string
		stderr   string
		wantWarn bool
	}{
		{
			name:   "rbac_forbidden_on_version_proceeds",
			stderr: `Error from server (Forbidden): forbidden: User "dev" cannot get path "/version"`,
		},
		{
			name:     "unknown_probe_error_warns_and_proceeds",
			stderr:   "custom apiserver banner error",
			wantWarn: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockExec := newTypeK8sInspectMockExecutor()
			orc := newTestGKEOrchestrator(mockExec)
			orc.client.ContextProber = func(string) (k8s.ProbeOutcome, string) {
				return k8s.ClassifyProbeFailure(tc.stderr), tc.stderr
			}
			setTestMode(orc, orchestrator.TypeK8s)
			orc.client.KubeconfigLoader = k8stest.StaticLoader(cfg)
			orc.client.KubeContext = "k8s-ctx"
			orc.client.KubeCluster = "local-k8s"
			outPath := filepath.Join(t.TempDir(), "inspect-ok.log")

			snapLogs, restoreLogs := logging.CaptureForTesting(t)
			defer restoreLogs()
			if err := orc.InspectCluster(orchestrator.InspectOptions{ClusterName: "local-k8s", OutputPath: outPath}); err != nil {
				t.Fatalf("InspectCluster(%s) error = %v, want nil", tc.name, err)
			}
			_, warnErrOut := snapLogs()
			if tc.wantWarn != strings.Contains(warnErrOut, "Could not verify Kubernetes context") {
				t.Errorf("InspectCluster(%s) warn output = %q, wantWarn=%v", tc.name, warnErrOut, tc.wantWarn)
			}
			if _, statErr := os.Stat(outPath); statErr != nil {
				t.Errorf("InspectCluster(%s) did not create %s: %v", tc.name, outPath, statErr)
			}
		})
	}
}

func TestDetectGKE_IncompleteContextSelfHealing(t *testing.T) {
	cfg := clientcmdapi.NewConfig()
	cfg.Contexts["half-written-ctx"] = &clientcmdapi.Context{Cluster: "missing-cluster", AuthInfo: "missing-user"}
	cfg.Clusters["empty-server-clus"] = &clientcmdapi.Cluster{Server: "   "}
	cfg.Clusters["valid-server-clus"] = &clientcmdapi.Cluster{Server: "https://34.118.224.10"}
	cfg.AuthInfos["valid-user"] = &clientcmdapi.AuthInfo{Token: "tok"}
	cfg.Contexts["empty-server-ctx"] = &clientcmdapi.Context{Cluster: "empty-server-clus", AuthInfo: "valid-user"}
	cfg.Contexts["missing-user-ctx"] = &clientcmdapi.Context{Cluster: "valid-server-clus", AuthInfo: "missing-user"}
	cfg.CurrentContext = "half-written-ctx"

	runnerCalls := 0
	runner := func(_ time.Duration, _ string, _ ...string) shell.CommandResult {
		runnerCalls++
		return shell.CommandResult{ExitCode: 1}
	}

	if det, ok := detectGKE(orchestrator.ProbeInput{Config: cfg, Runner: runner}); ok || runnerCalls != 0 {
		t.Fatalf("detectGKE(incomplete context without GKE flags) = (%+v, %v), runnerCalls=%d, want (_, false, 0)", det, ok, runnerCalls)
	}
	for _, ctxName := range []string{"half-written-ctx", "empty-server-ctx", "missing-user-ctx"} {
		det, ok := detectGKE(orchestrator.ProbeInput{
			Config:      cfg,
			ClusterName: ctxName,
			Location:    "us-central1-a",
			ProjectID:   "my-proj",
			Runner:      runner,
		})
		if !ok || det.Type != orchestrator.TypeGKE || det.KubeContext != ctxName || runnerCalls != 0 {
			t.Fatalf("detectGKE(%s with GKE flags) = (%+v, %v), runnerCalls=%d, want (TypeGKE, %s, true, 0)", ctxName, det, ok, runnerCalls, ctxName)
		}
	}
}
func TestImagePullSecrets_NamespacePrecedence(t *testing.T) {
	setupMockMachineConfig(t)
	profile := k8s.JobProfile{IsCPUMachine: true, CapacityCount: 4}
	kc := &k8stest.MockKubeClient{
		Namespace:      "must-not-use-getcurrentnamespace",
		ListNamespaces: map[string]string{},
		Objects: map[string][]unstructured.Unstructured{
			"secrets": {makeDockerConfigSecret("reg-sec", "registry.local")},
		},
	}
	orc := newTestGKEOrchestrator(k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"kubectl get pv":  {{ExitCode: 0, Stdout: ""}},
		"kubectl get pvc": {{ExitCode: 0, Stdout: ""}},
	}))
	orc.machineCapCache = testMachineCapCache()
	orc.client.KubeClient = kc
	orc.client.KubeContext = "pinned-ctx"
	orc.client.KubeconfigLoader = func() (*clientcmdapi.Config, error) {
		cfg := clientcmdapi.NewConfig()
		cfg.Contexts["pinned-ctx"] = &clientcmdapi.Context{Namespace: "ctx-ns"}
		return cfg, nil
	}

	baseJob := orchestrator.JobDefinition{
		WorkloadName:    "ns-job",
		CommandToRun:    "echo hi",
		ComputeType:     "n2-standard-4",
		MachineType:     "n2-standard-4",
		ClusterLocation: "us-central1-a",
		NumSlices:       1,
		NodesPerSlice:   1,
	}

	if _, err := orc.PrepareManifestOptions(baseJob, "registry.local/app:v1", profile, false, false); err != nil || kc.ListNamespaces["secrets"] != "ctx-ns" {
		t.Fatalf("got ns=%q err=%v, want ctx-ns", kc.ListNamespaces["secrets"], err)
	}

	// SubmitJob seeds g.namespace from --gke-namespace before any manifest work.
	orc.client.Namespace = "flag-ns"
	if _, err := orc.PrepareManifestOptions(baseJob, "registry.local/app:v1", profile, false, false); err != nil || kc.ListNamespaces["secrets"] != "flag-ns" {
		t.Fatalf("got ns=%q err=%v, want flag-ns", kc.ListNamespaces["secrets"], err)
	}
}

func TestImagePullSecrets_FallbackEscapingAndLazyInit(t *testing.T) {
	setupMockMachineConfig(t)
	profile := k8s.JobProfile{IsCPUMachine: true, CapacityCount: 4}
	orc := newCachedTestOrchestrator()
	orc.client.KubeClient = &k8stest.MockKubeClient{
		ListErrs: map[string]error{
			"secrets": apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "", errors.New("forbidden")),
		},
	}
	job := orchestrator.JobDefinition{
		WorkloadName:    "forbidden-sec",
		CommandToRun:    "echo hi",
		ComputeType:     "n2-standard-4",
		MachineType:     "n2-standard-4",
		ClusterLocation: "us-central1-a",
		NumSlices:       1,
		NodesPerSlice:   1,
	}
	opts, err := orc.PrepareManifestOptions(job, "registry.local/app:v1", profile, false, false)
	if err != nil || opts.ImagePullSecrets != "" {
		t.Fatalf("expected clean fallback on 403 Forbidden, got opts.ImagePullSecrets=%q err=%v", opts.ImagePullSecrets, err)
	}

	job.ImagePullSecrets = "sec\n  hostPID: true"
	opts, err = orc.PrepareManifestOptions(job, "registry.local/app:v1", profile, false, false)
	if err != nil {
		t.Fatalf("unexpected error escaping secret name: %v", err)
	}
	assertJobSetEscapedPullSecret(t, orc, opts, profile, "sec\n  hostPID: true")

	lazyOrc := newTestOrchestrator("", func(o *GKEOrchestrator) {
		o.client.KubeClient = &k8s.DefaultKubeClient{}
		o.client.KubeContext = "missing-ctx-in-kubeconfig"
		o.machineCapCache = testMachineCapCache()
		o.client.KubeconfigLoader = func() (*clientcmdapi.Config, error) { return clientcmdapi.NewConfig(), nil }
	})
	job.ImagePullSecrets = ""
	opts, err = lazyOrc.PrepareManifestOptions(job, "registry.local/app:v1", profile, false, false)
	if err != nil || opts.ImagePullSecrets != "" {
		t.Fatalf("expected lazy init error to degrade gracefully, got opts.ImagePullSecrets=%q err=%v", opts.ImagePullSecrets, err)
	}
}

func assertJobSetEscapedPullSecret(t *testing.T, orc *GKEOrchestrator, opts k8s.ManifestOptions, profile k8s.JobProfile, wantSecret string) {
	t.Helper()
	cpuResp := shell.CommandResult{ExitCode: 0, Stdout: `{"guestCpus": 4, "memoryMb": 16384}`}
	orc.client.Executor = k8stest.NewMockExecutor(map[string][]shell.CommandResult{
		"gcloud compute machine-types describe n2-standard-4 --zone=us-central1-a --format=json": {cpuResp},
	})
	orc.clusterZones = []string{"us-central1-a"}
	manifest, err := orc.GenerateGKEManifest(opts, profile)
	if err != nil {
		t.Fatalf("GenerateGKEManifest failed: %v", err)
	}
	var js k8s.JobSetValidationSpec
	if err := k8syaml.Unmarshal([]byte(manifest), &js); err != nil {
		t.Fatalf("failed to unmarshal JobSet YAML: %v\n%s", err, manifest)
	}
	podSpec := js.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec
	if podSpec.HostPID {
		t.Fatalf("ImagePullSecrets newline injected hostPID=true into PodSpec!")
	}
	if len(podSpec.ImagePullSecrets) != 1 || podSpec.ImagePullSecrets[0].Name != wantSecret {
		t.Errorf("unexpected escaped ImagePullSecrets: %+v", podSpec.ImagePullSecrets)
	}
}

func TestImagePullSecrets_NamespaceResolutionFailureFailsFast(t *testing.T) {
	setupMockMachineConfig(t)
	profile := k8s.JobProfile{IsCPUMachine: true, CapacityCount: 4}
	mockClient := &k8stest.MockKubeClient{
		ExplicitEmpty: true,
		Err:           errors.New("no matching context found for cluster clus-1 in kubeconfig. You can explicitly specify the namespace using the --gke-namespace flag"),
		Objects: map[string][]unstructured.Unstructured{
			"secrets": {makeDockerConfigSecret("ns-sec", "registry.local")},
		},
	}
	// A usable API client whose context resolution fails: discovery must not probe "default".
	orc := newCachedTestOrchestrator()
	orc.client.KubeClient = mockClient
	job := orchestrator.JobDefinition{
		WorkloadName:    "ns-fail-job",
		CommandToRun:    "echo hi",
		ComputeType:     "n2-standard-4",
		MachineType:     "n2-standard-4",
		ClusterName:     "clus-1",
		ClusterLocation: "us-central1-a",
		NumSlices:       1,
		NodesPerSlice:   1,
	}
	_, err := orc.PrepareManifestOptions(job, "registry.local/app:v1", profile, false, false)
	if err == nil || !strings.Contains(err.Error(), "imagePullSecrets discovery") || !strings.Contains(err.Error(), "--gke-namespace") {
		t.Fatalf("expected namespace resolution error naming --gke-namespace, got: %v", err)
	}

	orc.client.Namespace = "tenant-ns" // seeded from --gke-namespace by SubmitJob
	opts, err := orc.PrepareManifestOptions(job, "registry.local/app:v1", profile, false, false)
	if err != nil || !strings.Contains(opts.ImagePullSecrets, "ns-sec") {
		t.Fatalf("explicit --gke-namespace must bypass resolution and discover ns-sec: opts=%q err=%v", opts.ImagePullSecrets, err)
	}
}

func validTestCertPEM(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{}, &x509.Certificate{}, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("x509.CreateCertificate: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestEvaluateExistingContext_TLSConfirmUsableAndServerWhitespace(t *testing.T) {
	desc := testClusterDesc(true, true)
	caBytes := []byte(testCAPEM)
	realPEM := validTestCertPEM(t)
	missingCAFile := filepath.Join(t.TempDir(), "missing-ca.crt")

	tests := []struct {
		name       string
		mutate     func(cfg *clientcmdapi.Config)
		wantReuse  bool
		wantReason string
	}{
		{
			name: "DNS-mode valid PEM CA data is reusable",
			mutate: func(cfg *clientcmdapi.Config) {
				cfg.Clusters[k8stest.TestContext].CertificateAuthorityData = realPEM
			},
			wantReuse: true,
		},
		{
			name: "DNS-mode valid user impersonation is reusable",
			mutate: func(cfg *clientcmdapi.Config) {
				cfg.AuthInfos[k8stest.TestContext].Impersonate = "system:serviceaccount:default:runner"
				cfg.AuthInfos[k8stest.TestContext].ImpersonateGroups = []string{"system:authenticated"}
			},
			wantReuse: true,
		},
		{
			name: "DNS-mode insecure-skip-tls-verify is rejected",
			mutate: func(cfg *clientcmdapi.Config) {
				cfg.Clusters[k8stest.TestContext].InsecureSkipTLSVerify = true
			},
			wantReason: "insecure-skip-tls-verify",
		},
		{
			name: "IP-mode insecure-skip-tls-verify with CA data is rejected",
			mutate: func(cfg *clientcmdapi.Config) {
				cfg.Clusters[k8stest.TestContext].Server = "https://" + testPublicIP
				cfg.Clusters[k8stest.TestContext].CertificateAuthorityData = caBytes
				cfg.Clusters[k8stest.TestContext].InsecureSkipTLSVerify = true
			},
			wantReason: "insecure-skip-tls-verify",
		},
		{
			name: "DNS-mode external certificate-authority file is rejected hermetically",
			mutate: func(cfg *clientcmdapi.Config) {
				cfg.Clusters[k8stest.TestContext].CertificateAuthority = missingCAFile
			},
			wantReason: "certificate authority",
		},
		{
			name: "DNS-mode invalid PEM certificate-authority-data is rejected",
			mutate: func(cfg *clientcmdapi.Config) {
				cfg.Clusters[k8stest.TestContext].CertificateAuthorityData = []byte("not-a-pem-block")
			},
			wantReason: "not valid PEM",
		},
		{
			name: "trailing whitespace on cluster server is rejected",
			mutate: func(cfg *clientcmdapi.Config) {
				cfg.Clusters[k8stest.TestContext].Server = "https://" + testDNSHost + " "
			},
			wantReason: "does not match any endpoint",
		},
		{
			name: "post-slash whitespace on cluster server is rejected",
			mutate: func(cfg *clientcmdapi.Config) {
				cfg.Clusters[k8stest.TestContext].Server = "https://" + testDNSHost + "/ "
			},
			wantReason: "does not match any endpoint",
		},
		{
			name: "untrimmed exec command whitespace is rejected",
			mutate: func(cfg *clientcmdapi.Config) {
				cfg.AuthInfos[k8stest.TestContext].Exec.Command = " gke-gcloud-auth-plugin "
			},
			wantReason: "leading or trailing whitespace",
		},
		{
			name: "ConfirmUsable rejects empty exec env variable name",
			mutate: func(cfg *clientcmdapi.Config) {
				cfg.AuthInfos[k8stest.TestContext].Exec.Env = []clientcmdapi.ExecEnvVar{{Name: "", Value: "1"}}
			},
			wantReason: "invalid kubeconfig context",
		},
		{
			name: "ConfirmUsable rejects unsupported proxy-url scheme",
			mutate: func(cfg *clientcmdapi.Config) {
				cfg.Clusters[k8stest.TestContext].ProxyURL = "socks5h://127.0.0.1:1080"
			},
			wantReason: "invalid kubeconfig context",
		},
		{
			name: "ConfirmUsable rejects partial impersonation without user",
			mutate: func(cfg *clientcmdapi.Config) {
				cfg.AuthInfos[k8stest.TestContext].ImpersonateGroups = []string{"system:masters"}
			},
			wantReason: "invalid kubeconfig context",
		},
		{
			name: "non-DNS-1123 context namespace does not block reuse (validated at targeting time)",
			mutate: func(cfg *clientcmdapi.Config) {
				cfg.Contexts[k8stest.TestContext].Namespace = "INVALID_NAMESPACE"
			},
			wantReuse: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), k8stest.TestContext)
			tc.mutate(cfg)
			got := evaluateExistingContext(cfg, testCluster, testLocation, testProject, desc)
			if got.reusable() != tc.wantReuse {
				t.Fatalf("reusable() = %v (reason=%q), want %v", got.reusable(), got.reason, tc.wantReuse)
			}
			if tc.wantReason != "" && !strings.Contains(got.reason, tc.wantReason) {
				t.Errorf("reason = %q, want substring %q", got.reason, tc.wantReason)
			}
		})
	}

	ipCfg := k8stest.KubeconfigWith("https://"+testPublicIP, caBytes, gkeExec(), k8stest.TestContext)
	blankCADesc := testClusterDesc(true, true)
	blankCADesc.MasterAuth.ClusterCaCertificate = "   "
	if got := evaluateExistingContext(ipCfg, testCluster, testLocation, testProject, blankCADesc); got.reusable() || !strings.Contains(got.reason, "carries no CA") {
		t.Fatalf("whitespace-only MasterAuth CA: reusable=%v reason=%q, want carries no CA", got.reusable(), got.reason)
	}
	paddedCADesc := testClusterDesc(true, true)
	paddedCADesc.MasterAuth.ClusterCaCertificate += "\n"
	if got := evaluateExistingContext(ipCfg, testCluster, testLocation, testProject, paddedCADesc); !got.reusable() {
		t.Fatalf("newline-padded MasterAuth CA must be reusable, got reason=%q", got.reason)
	}
}

func TestHasStaticCredentials_AllEightFields(t *testing.T) {
	desc := testClusterDesc(true, true)
	cases := []struct {
		name   string
		mutate func(auth *clientcmdapi.AuthInfo)
	}{
		{"Token", func(a *clientcmdapi.AuthInfo) { a.Token = "tok" }},
		{"TokenFile", func(a *clientcmdapi.AuthInfo) { a.TokenFile = "/path/to/token" }},
		{"Username", func(a *clientcmdapi.AuthInfo) { a.Username = "alice" }},
		{"Password", func(a *clientcmdapi.AuthInfo) { a.Password = "secret" }},
		{"ClientCertificate", func(a *clientcmdapi.AuthInfo) { a.ClientCertificate = "/path/to/client.crt" }},
		{"ClientCertificateData", func(a *clientcmdapi.AuthInfo) { a.ClientCertificateData = []byte("cert") }},
		{"ClientKey", func(a *clientcmdapi.AuthInfo) { a.ClientKey = "/path/to/client.key" }},
		{"ClientKeyData", func(a *clientcmdapi.AuthInfo) { a.ClientKeyData = []byte("key") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), k8stest.TestContext)
			tc.mutate(cfg.AuthInfos[k8stest.TestContext])
			got := evaluateExistingContext(cfg, testCluster, testLocation, testProject, desc)
			if got.reusable() || !strings.Contains(got.reason, "static credentials with exec") {
				t.Fatalf("field %s: reusable=%v reason=%q, want static credentials rejection", tc.name, got.reusable(), got.reason)
			}
		})
	}
	clean := k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), k8stest.TestContext)
	if hasStaticCredentials(clean.AuthInfos[k8stest.TestContext]) {
		t.Fatal("clean exec AuthInfo must not report static credentials")
	}
}

func TestConfigureKubectl_PreservesNamespaceAndTrimsIdentifiers(t *testing.T) {
	t.Run("invalid DNS-1123 namespace keeps the context and its target without get-credentials", func(t *testing.T) {
		cfg := k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), k8stest.TestContext)
		cfg.Contexts[k8stest.TestContext].Namespace = "INVALID_NAMESPACE"

		exec := k8stest.NewExactExecutor(nil)
		orc := newTestGKEOrchestrator(exec)
		attachProbeSequence(orc, exec, stubProbeResult{outcome: k8s.ProbeOK})
		orc.clusterDesc = testClusterDesc(true, true)
		orc.client.KubeconfigLoader = k8stest.StaticLoader(cfg)

		if err := orc.configureKubectl(" "+testCluster+" ", " "+testLocation+" ", " "+testProject+" "); err != nil {
			t.Fatalf("ConfigureKubectl() error = %v; calls=%v", err, exec.Calls)
		}
		if !slices.Equal(exec.Calls, []string{probeEvent}) {
			t.Fatalf("calls = %v, want [%q] (an invalid namespace must not rewrite kubeconfig)", exec.Calls, probeEvent)
		}
		if ns, err := orc.client.CurrentNamespace(testCluster, testLocation, testProject); err != nil || ns != "INVALID_NAMESPACE" {
			t.Fatalf("target namespace = %q (err=%v), want INVALID_NAMESPACE so validateTargetNamespaceExists fails fast instead of using default", ns, err)
		}
	})

	for _, tc := range []struct {
		name   string
		rawNS  string
		wantNS string
	}{
		{
			name:   "non-DNS-1123 namespace is preserved on refresh instead of resetting to default",
			rawNS:  "INVALID_NAMESPACE",
			wantNS: "INVALID_NAMESPACE",
		},
		{
			name:   "whitespace-padded namespace is restored trimmed on refresh",
			rawNS:  " team-ns ",
			wantNS: "team-ns",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(refreshCredentialsEnv, "1")
			cfg := k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), k8stest.TestContext)
			cfg.Contexts[k8stest.TestContext].Namespace = tc.rawNS

			wantSetNS := "kubectl config set-context " + k8stest.TestContext + " --namespace=" + tc.wantNS
			exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
				getCredsIP: {{ExitCode: 0}},
				wantSetNS:  {{ExitCode: 0}},
			})
			orc := newTestGKEOrchestrator(exec)
			attachProbeSequence(orc, exec, stubProbeResult{outcome: k8s.ProbeOK})
			orc.clusterDesc = testClusterDesc(true, true)
			orc.client.KubeconfigLoader = k8stest.StaticLoader(cfg)

			if err := orc.configureKubectl(" "+testCluster+" ", " "+testLocation+" ", " "+testProject+" "); err != nil {
				t.Fatalf("ConfigureKubectl() error = %v; calls=%v", err, exec.Calls)
			}
			if !slices.Equal(exec.Calls, []string{getCredsIP, wantSetNS, probeEvent}) {
				t.Fatalf("calls = %v, want [%q, %q, %q]", exec.Calls, getCredsIP, wantSetNS, probeEvent)
			}
		})
	}

	t.Run("gkeContextName and refreshGKEAuth trim identifier whitespace directly", func(t *testing.T) {
		if got := gkeContextName(" "+testProject+" ", " "+testLocation+" ", " "+testCluster+" "); got != k8stest.TestContext {
			t.Fatalf("gkeContextName() = %q, want %q", got, k8stest.TestContext)
		}
		exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
			getCredsIP: {{ExitCode: 0}},
		})
		orc := newTestGKEOrchestrator(exec)
		if err := orc.refreshGKEAuth(" "+testCluster+" ", " "+testLocation+" ", " "+testProject+" ", false); err != nil {
			t.Fatalf("refreshGKEAuth() error = %v; calls=%v", err, exec.Calls)
		}
	})
}

func TestConfigureKubectl_RefreshesStalePathExecOnlyOnMissingBinary(t *testing.T) {
	t.Run("stale path-qualified exec binary refreshes credentials across Unix and Windows missing-binary errors", func(t *testing.T) {
		for _, tc := range []struct {
			cmd    string
			stderr string
		}{
			{
				cmd:    "/opt/old-sdk/bin/gke-gcloud-auth-plugin",
				stderr: "Unable to connect to the server: getting credentials: exec: fork/exec /opt/old-sdk/bin/gke-gcloud-auth-plugin: no such file or directory",
			},
			{
				cmd:    `C:\old-sdk\bin\gke-gcloud-auth-plugin.exe`,
				stderr: `Unable to connect to the server: getting credentials: exec: executable C:\old-sdk\bin\gke-gcloud-auth-plugin.exe not found`,
			},
			{
				cmd:    `C:\old-sdk\bin\gke-gcloud-auth-plugin.exe`,
				stderr: `Unable to connect to the server: getting credentials: exec: CreateProcess C:\old-sdk\bin\gke-gcloud-auth-plugin.exe: The system cannot find the file specified.`,
			},
		} {
			execCfg := gkeExec()
			execCfg.Command = tc.cmd
			cfg := k8stest.KubeconfigWith("https://"+testDNSHost, nil, execCfg, k8stest.TestContext)

			exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
				getCredsIP: {{ExitCode: 0}},
				setNSCmd:   {{ExitCode: 0}},
			})
			orc := newTestGKEOrchestrator(exec)
			attachProbeSequence(orc, exec,
				stubProbeResult{outcome: k8s.ProbeAuth, detail: tc.stderr},
				stubProbeResult{outcome: k8s.ProbeOK},
			)
			orc.clusterDesc = testClusterDesc(true, true)
			orc.client.KubeconfigLoader = k8stest.StaticLoader(cfg)

			if err := orc.configureKubectl(testCluster, testLocation, testProject); err != nil {
				t.Fatalf("ConfigureKubectl(%q) error = %v; calls=%v", tc.stderr, err, exec.Calls)
			}
			if exec.Count(getCredsIP) != 1 || exec.Count(probeEvent) != 2 {
				t.Fatalf("expected refresh + re-probe for stale path binary; calls=%v", exec.Calls)
			}
		}
	})

	t.Run("path-qualified exec plugin exiting non-zero on missing ADC file fails fast without get-credentials", func(t *testing.T) {
		execCfg := gkeExec()
		execCfg.Command = "/opt/sdk/bin/gke-gcloud-auth-plugin"
		cfg := k8stest.KubeconfigWith("https://"+testDNSHost, nil, execCfg, k8stest.TestContext)

		adcStderr := "Unable to connect to the server: getting credentials: open /missing/adc.json: no such file or directory: exec: executable /opt/sdk/bin/gke-gcloud-auth-plugin failed with exit code 1"
		exec := k8stest.NewExactExecutor(nil)
		orc := newTestGKEOrchestrator(exec)
		attachProbeSequence(orc, exec, stubProbeResult{outcome: k8s.ProbeAuth, detail: adcStderr})
		orc.clusterDesc = testClusterDesc(true, true)
		orc.client.KubeconfigLoader = k8stest.StaticLoader(cfg)

		err := orc.configureKubectl(testCluster, testLocation, testProject)
		if err == nil || !strings.Contains(err.Error(), "Re-fetching cluster credentials will not help") {
			t.Fatalf("expected terminal auth failure without refresh, got err=%v", err)
		}
		if exec.Count(getCredsIP)+exec.Count(getCredsDNS) != 0 {
			t.Fatalf("must not invoke get-credentials when plugin binary ran and exited non-zero; calls=%v", exec.Calls)
		}
	})

	t.Run("bare PATH gke-gcloud-auth-plugin not found still fails fast with install hint", func(t *testing.T) {
		cfg := k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), k8stest.TestContext)
		exec := k8stest.NewExactExecutor(nil)
		orc := newTestGKEOrchestrator(exec)
		attachProbeSequence(orc, exec, stubProbeResult{outcome: k8s.ProbeAuth, detail: "Unable to connect to the server: getting credentials: exec: executable gke-gcloud-auth-plugin not found"})
		orc.clusterDesc = testClusterDesc(true, true)
		orc.client.KubeconfigLoader = k8stest.StaticLoader(cfg)

		err := orc.configureKubectl(" "+testCluster+" ", " "+testLocation+" ", " "+testProject+" ")
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("GKE cluster %q", testCluster)) || !strings.Contains(err.Error(), "Re-fetching cluster credentials will not help") {
			t.Fatalf("expected terminal auth failure for bare binary missing from PATH, got err=%v", err)
		}
		if exec.Count(getCredsIP)+exec.Count(getCredsDNS) != 0 {
			t.Fatalf("must not invoke get-credentials when bare plugin binary is missing from PATH; calls=%v", exec.Calls)
		}
	})
}

func TestExtractProjectIDFromContext(t *testing.T) {
	tests := []struct {
		ctxName string
		want    string
	}{
		{"gke_my-proj_us-central1_my-cluster", "my-proj"},
		{"gke_my-proj-123_us-central1-a_cluster_with_underscores", "my-proj-123"},
		{"  gke_trimmed-proj_europe-west4_c1  ", "trimmed-proj"},
		{"gke_aws_us-west1_cluster_extra", ""},
		{"gke_azure_eastus_cluster_extra", ""},
		{"gke_attached_us-central1_cluster_extra", ""},
		{"gke_ _us-central1_c1", ""},
		{"gke_my-proj_ _c1", ""},
		{"gke_my-proj_us-central1_   ", ""},
		{"admin@onprem-k8s", ""},
		{"gke_missing_cluster", ""},
		{"", ""},
	}
	for _, tc := range tests {
		if got := ExtractProjectIDFromContext(tc.ctxName); got != tc.want {
			t.Errorf("ExtractProjectIDFromContext(%q) = %q, want %q", tc.ctxName, got, tc.want)
		}
	}
}

func TestHasMissingPathExecBinary_AfterProbeAuth(t *testing.T) {
	missingBin := filepath.Join(t.TempDir(), "nonexistent-sdk", k8s.GKEAuthPluginBinary)
	cfg := k8stest.KubeconfigWith("https://127.0.0.1:6443", nil, &clientcmdapi.ExecConfig{
		APIVersion:      "client.authentication.k8s.io/v1beta1",
		Command:         missingBin,
		Args:            []string{"--unique-missing-bin-test"},
		InteractiveMode: clientcmdapi.NeverExecInteractiveMode,
	}, k8stest.TestContext)
	orc := newTestGKEOrchestrator(k8stest.NewExactExecutor(nil))
	orc.client.ContextProber = nil
	orc.client.KubeconfigLoader = k8stest.StaticLoader(cfg)

	outcome, detail := orc.client.ProbeContext(k8stest.TestContext)
	if outcome != k8s.ProbeAuth {
		t.Fatalf("missing explicit-path exec binary probeContext() = (%v, %q), want probeAuth", outcome, detail)
	}
	if !orc.hasMissingPathExecBinary(k8stest.TestContext, detail) {
		t.Errorf("hasMissingPathExecBinary(%q) = false, want true so ConfigureKubectl refreshes stale path binary", detail)
	}
}

func TestCurrentNamespace_ResolvesGCloudContexts(t *testing.T) {
	tempDir := t.TempDir()
	kubeconfigPath := filepath.Join(tempDir, "kubeconfig")

	kubeconfigContent := `
apiVersion: v1
kind: Config
preferences: {}
current-context: ""
clusters:
- cluster:
    server: https://1.2.3.4
  name: gke_test-project_us-central1-a_test-cluster
- cluster:
    server: https://1.2.3.5
  name: gke_test-project_us-central1-a_test-cluster-no-ns
- cluster:
    server: https://1.2.3.6
  name: test-cluster
contexts:
- context:
    cluster: gke_test-project_us-central1-a_test-cluster
    namespace: custom-ns
  name: gke_test-project_us-central1-a_test-cluster
- context:
    cluster: gke_test-project_us-central1-a_test-cluster-no-ns
  name: gke_test-project_us-central1-a_test-cluster-no-ns
- context:
    cluster: test-cluster
    namespace: fallback-ns
  name: test-cluster
- context:
    cluster: test-cluster-fallback-cluster
    namespace: fallback-ns-by-cluster
  name: random-context-name
- context:
    cluster: other-cluster
    namespace: other-ns
  name: other-context
users: []
`
	if err := os.WriteFile(kubeconfigPath, []byte(kubeconfigContent), 0644); err != nil {
		t.Fatalf("Failed to write temp kubeconfig: %v", err)
	}

	t.Setenv("KUBECONFIG", kubeconfigPath)

	tests := []struct {
		desc       string
		cluster    string
		location   string
		project    string
		wantNS     string
		wantErr    bool
		wantErrStr string
	}{
		{
			desc:     "standard context exists with custom namespace",
			cluster:  "test-cluster",
			location: "us-central1-a",
			project:  "test-project",
			wantNS:   "custom-ns",
		},
		{
			desc:     "standard context exists without namespace (returns default)",
			cluster:  "test-cluster-no-ns",
			location: "us-central1-a",
			project:  "test-project",
			wantNS:   "default",
		},
		{
			desc:     "fallback by context name matching cluster name",
			cluster:  "test-cluster",
			location: "us-central1-b", // different location so standard doesn't match
			project:  "test-project",
			wantNS:   "fallback-ns",
		},
		{
			desc:     "fallback by cluster name matching",
			cluster:  "test-cluster-fallback-cluster",
			location: "us-central1-b",
			project:  "test-project",
			wantNS:   "fallback-ns-by-cluster",
		},
		{
			desc:       "no matching context",
			cluster:    "non-existent",
			location:   "us-central1-a",
			project:    "test-project",
			wantErr:    true,
			wantErrStr: "no matching context found",
		},
	}

	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			ns, err := newTestOrchestrator(orchestrator.TypeGKE).client.CurrentNamespace(tc.cluster, tc.location, tc.project)
			if tc.wantErr {
				if err == nil {
					t.Errorf("expected error, got nil")
				} else if !strings.Contains(err.Error(), tc.wantErrStr) {
					t.Errorf("expected error containing %q, got %q", tc.wantErrStr, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				if ns != tc.wantNS {
					t.Errorf("expected namespace %q, got %q", tc.wantNS, ns)
				}
			}
		})
	}
}

func TestCurrentNamespace_OrchestratorLoaderPropagationGKE(t *testing.T) {
	t.Parallel()
	const ctxKey = "gke_my-proj_us-central1_my-clus"
	orcCfg := clientcmdapi.NewConfig()
	orcCfg.Contexts[ctxKey] = &clientcmdapi.Context{
		Cluster:   ctxKey,
		Namespace: " loader-ns ",
	}
	pinnedOnlyCfg := clientcmdapi.NewConfig()
	pinnedOnlyCfg.Contexts["pinned-only-ctx"] = &clientcmdapi.Context{
		Cluster:   "unrelated-cluster",
		Namespace: " loader-ns ",
	}

	for _, tc := range []struct {
		name string
		orc  *GKEOrchestrator
	}{
		{name: "pre-seeded DefaultKubeClient", orc: newTestOrchestrator(orchestrator.TypeGKE, func(o *GKEOrchestrator) {
			o.client.KubeClient = &k8s.DefaultKubeClient{}
			o.client.KubeconfigLoader = k8stest.StaticLoader(orcCfg)
		})},
		{name: "nil kubeClient", orc: newTestOrchestrator(orchestrator.TypeGKE, func(o *GKEOrchestrator) {
			o.client.KubeconfigLoader = k8stest.StaticLoader(orcCfg)
		})},
		{name: "pre-injected DefaultKubeClient loader preserved", orc: newTestOrchestrator(orchestrator.TypeGKE, func(o *GKEOrchestrator) {
			o.client.KubeClient = &k8s.DefaultKubeClient{KubeconfigLoader: k8stest.StaticLoader(orcCfg)}
		})},
		{name: "pinned context trims namespace", orc: newTestOrchestrator(orchestrator.TypeGKE, func(o *GKEOrchestrator) {
			o.client.KubeContext = "pinned-only-ctx"
			o.client.KubeClient = &k8stest.MockKubeClient{Namespace: "wrong-fallback"}
			o.client.KubeconfigLoader = k8stest.StaticLoader(pinnedOnlyCfg)
		})},
	} {
		if ns, err := tc.orc.client.CurrentNamespace("my-clus", "us-central1", "my-proj"); err != nil || ns != "loader-ns" {
			t.Fatalf("%s: CurrentNamespace = (%q, %v), want (loader-ns, nil)", tc.name, ns, err)
		}
	}
}

func TestClearProbedClient_RegenerateKubeContextSwitchesServer(t *testing.T) {
	var hitsA, hitsB atomic.Int32
	srvA := k8stest.NewCountingVersionAndListServer(t, &hitsA)
	srvB := k8stest.NewCountingVersionAndListServer(t, &hitsB)

	activeURL := srvA.URL
	cfgLoader := func() (*clientcmdapi.Config, error) {
		c := clientcmdapi.NewConfig()
		c.Clusters[k8stest.TestContext] = &clientcmdapi.Cluster{Server: activeURL}
		c.Contexts[k8stest.TestContext] = &clientcmdapi.Context{Cluster: k8stest.TestContext, Namespace: "ml"}
		return c, nil
	}

	exec := k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		getCredsIP: {{ExitCode: 0}},
		"kubectl config set-context " + k8stest.TestContext + " --namespace=ml": {{ExitCode: 0}},
	})
	orc := newTestGKEOrchestrator(exec)
	orc.client.KubeClient = nil
	orc.client.ContextProber = nil
	orc.clusterDesc = testClusterDesc(false, true)
	orc.client.KubeconfigLoader = cfgLoader

	if outcome, detail := orc.client.ProbeContext(k8stest.TestContext); outcome != k8s.ProbeOK {
		t.Fatalf("initial probeContext(srvA) = (%v, %q), want probeOK", outcome, detail)
	}
	activeURL = srvB.URL
	if err := orc.regenerateKubeContext(testCluster, testLocation, testProject, endpointModeUnknown); err != nil {
		t.Fatalf("regenerateKubeContext() err = %v", err)
	}
	kc, err := orc.client.RequireKubeClient()
	if err != nil {
		t.Fatalf("requireKubeClient() err = %v", err)
	}
	if _, err := kc.ListJobSets("ml", ""); err != nil {
		t.Fatalf("ListJobSets() err = %v", err)
	}
	if hitsB.Load() != 2 {
		t.Errorf("srvB hits = %d, want 2 (1 /version probe + 1 ListJobSets after refresh); srvA hits = %d", hitsB.Load(), hitsA.Load())
	}
}

func primeOrchInventoryAndDynClient(t *testing.T, orc *GKEOrchestrator, id string, managed bool) dynamic.Interface {
	t.Helper()
	var dyn dynamic.Interface = &k8stest.StubDynClient{ID: id}
	if managed {
		if _, err := orc.client.RequireKubeClient(); err != nil {
			t.Fatalf("requireKubeClient() error = %v", err)
		}
		dyn = orc.client.DynClient
	} else {
		orc.SetDynamicClient(dyn)
	}
	orc.client.Inventory = &k8s.Inventory{LabelScheme: k8s.SchemeTPUSlice}
	return dyn
}

func assertConfigureClearedState(t *testing.T, label string, orc *GKEOrchestrator, injected dynamic.Interface, wantKeep bool) {
	t.Helper()
	if orc.client.Inventory != nil {
		t.Errorf("%s: must clear cached inventory", label)
	}
	if wantKeep && orc.client.DynClient != injected {
		t.Errorf("%s: must preserve externally injected dynClient", label)
	}
	if !wantKeep && orc.client.DynClient != nil {
		t.Errorf("%s: must invalidate managed dynClient", label)
	}
}

func TestConfigureKubectl_InventoryAndDynClientLifecycle(t *testing.T) {
	t.Parallel()
	for _, managed := range []bool{true, false} {
		exec := k8stest.NewMockExecutor(nil)
		orc := newTestGKEOrchestrator(exec)
		orc.clusterDesc = testClusterDesc(true, true)
		orc.client.KubeconfigLoader = k8stest.StaticLoader(k8stest.KubeconfigWith("https://"+testDNSHost, nil, gkeExec(), k8stest.TestContext))
		orc.client.KubeContext = k8stest.TestContext
		dyn := primeOrchInventoryAndDynClient(t, orc, "gke", managed)
		if err := orc.configureKubectl(testCluster, testLocation, testProject); err != nil {
			t.Fatalf("ConfigureKubectl(managed=%v) error = %v", managed, err)
		}
		assertConfigureClearedState(t, fmt.Sprintf("ConfigureKubectl(managed=%v)", managed), orc, dyn, !managed)
	}
}
