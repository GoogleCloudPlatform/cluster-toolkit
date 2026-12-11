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
	"fmt"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// CurrentNamespace is the single source of truth for the target namespace.
// It returns the cached namespace (seeded from --gke-namespace at every
// orchestrator entry point) or, if unset, resolves and caches the namespace of
// the pinned kubeconfig context, falling back to a lookup by cluster name.
func (c *Client) CurrentNamespace(clusterName, location, projectID string) (string, error) {
	if c.Namespace != "" {
		return c.Namespace, nil
	}

	if ns, ok := c.pinnedContextNamespace(); ok {
		c.Namespace = ns
		return ns, nil
	}
	ns, err := c.getKubeClient().GetCurrentNamespace(clusterName, location, projectID)
	if err != nil {
		return "", err
	}
	c.Namespace = ns
	return ns, nil
}

// pinnedContextNamespace reads the namespace of c.KubeContext from kubeconfig.
func (c *Client) pinnedContextNamespace() (string, bool) {
	if c.KubeContext == "" {
		return "", false
	}
	cfg, err := c.LoadKubeconfig()
	if err != nil || cfg == nil {
		return "", false
	}
	kubeCtx := cfg.Contexts[c.KubeContext]
	if kubeCtx == nil {
		return "", false
	}
	return orchestrator.ContextNamespace(kubeCtx), true
}

func (c *Client) ValidateTargetNamespaceExists(clusterName, location, projectID string) error {
	clusterKind := c.ClusterKind()
	ns, err := c.CurrentNamespace(clusterName, location, projectID)
	if err != nil {
		return err
	}

	if ns == "" {
		return fmt.Errorf("target namespace cannot be empty for %s %q. Please pass --gke-namespace, or set a default namespace in your kubeconfig context (e.g., 'kubectl config set-context --current --namespace=<namespace>')", clusterKind, clusterName)
	}

	kc, err := c.RequireKubeClient()
	if err != nil {
		return fmt.Errorf("failed to initialize Kubernetes client for namespace validation: %w", err)
	}

	_, err = kc.GetResource(NamespaceGVR, "", ns)
	switch {
	case err == nil:
		return nil
	case apierrors.IsNotFound(err):
		return fmt.Errorf("target namespace %q does not exist on %s %q. Please create the namespace first (e.g., '%s')", ns, clusterKind, clusterName, KubectlCommandLine(c.KubeContext, "create", "namespace", ns))
	case IsForbiddenError(err):
		logging.Warn("Insufficient RBAC permissions to verify existence of namespace %q on cluster %q (403 Forbidden). Proceeding with job submission...", ns, clusterName)
		return nil
	default:
		return fmt.Errorf("failed to verify existence of namespace %q on cluster %q: %w", ns, clusterName, err)
	}
}
