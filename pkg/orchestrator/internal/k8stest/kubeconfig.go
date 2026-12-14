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

package k8stest

import (
	"errors"

	"hpc-toolkit/pkg/orchestrator"

	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// TestContext is the shared kubeconfig context name used by KubeconfigWith.
const TestContext = "gke_my-project_us-central1_my-cluster"

// ErrLoadKubeconfig is returned by kubeconfig loaders that simulate an unreadable kubeconfig.
var ErrLoadKubeconfig = errors.New("kubeconfig unreadable")

// KubeconfigWith returns a kubeconfig whose TestContext context targets server with the given CA and exec plugin.
func KubeconfigWith(server string, caData []byte, exec *clientcmdapi.ExecConfig, current string) *clientcmdapi.Config {
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters[TestContext] = &clientcmdapi.Cluster{Server: server, CertificateAuthorityData: caData}
	authInfo := &clientcmdapi.AuthInfo{Exec: exec}
	cfg.AuthInfos[TestContext] = authInfo
	cfg.Contexts[TestContext] = &clientcmdapi.Context{Cluster: TestContext, AuthInfo: TestContext, Namespace: "team-ns"}
	cfg.CurrentContext = current
	return cfg
}

// StaticLoader returns a kubeconfig loader that always returns cfg.
func StaticLoader(cfg *clientcmdapi.Config) orchestrator.KubeconfigLoader {
	return func() (*clientcmdapi.Config, error) { return cfg, nil }
}
