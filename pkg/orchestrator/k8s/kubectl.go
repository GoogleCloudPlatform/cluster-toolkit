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
	"encoding/json"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/shell"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func FirstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(line)
}

func (c *Client) LoadKubeconfig() (*clientcmdapi.Config, error) {
	if c.KubeconfigLoader != nil {
		return c.KubeconfigLoader()
	}
	return orchestrator.DefaultKubeconfigLoader()
}

// KubectlCommandLine renders a kubectl command, pinned like the ones gcluster runs, for users to copy.
// Arguments that contain whitespace or commas (which PowerShell splits as arrays) are double-quoted.
func KubectlCommandLine(kubeContext string, args ...string) string {
	parts := append([]string{"kubectl"}, orchestrator.WithContext(kubeContext, args)...)
	for i, p := range parts {
		if strings.ContainsAny(p, " \t,") {
			parts[i] = `"` + p + `"`
		}
	}
	return strings.Join(parts, " ")
}

// KubectlOutputError returns an error wrapping kubectl's combined stderr/stdout for non-spawn failures,
// or nil when ExitCode == -1 (process spawn failure or timeout) so callers never misclassify spawn errors as HTTP/RBAC statuses.
func KubectlOutputError(res shell.CommandResult) error {
	if res.ExitCode == -1 {
		return nil
	}
	return errors.New(strings.TrimSpace(res.Stderr + "\n" + res.Stdout))
}

func kubectlCommandError(prefix string, res shell.CommandResult) error {
	detail := strings.TrimSpace(res.Stderr + "\n" + res.Stdout)
	if detail == "" {
		if res.Err != nil {
			return fmt.Errorf("%s: %w", prefix, res.Err)
		}
		return fmt.Errorf("%s: exit status %d", prefix, res.ExitCode)
	}
	if res.Err != nil {
		return fmt.Errorf("%s: %s (%w)", prefix, detail, res.Err)
	}
	return fmt.Errorf("%s: %s", prefix, detail)
}

func IsKubectlConflictError(err error) bool {
	if err == nil {
		return false
	}
	if apierrors.IsConflict(err) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "(conflict)") || strings.Contains(msg, "the object has been modified")
}

// CmdErrorText returns the most informative failure text from a subprocess result,
// preferring stderr over execution error and falling back to the exit code.
func CmdErrorText(res shell.CommandResult) string {
	if strings.TrimSpace(res.Stderr) != "" {
		return res.Stderr
	}
	if res.Err != nil {
		return res.Err.Error()
	}
	return fmt.Sprintf("exit code %d", res.ExitCode)
}

// KubectlFailureDetail returns a trimmed failure summary for kubectl commands,
// falling back to stdout before res.Err and exit code.
func KubectlFailureDetail(res shell.CommandResult) string {
	if s := strings.TrimSpace(res.Stderr); s != "" {
		return s
	}
	if s := strings.TrimSpace(res.Stdout); s != "" {
		return s
	}
	if res.Err != nil {
		return res.Err.Error()
	}
	return fmt.Sprintf("exit code %d", res.ExitCode)
}

// Kubectl runs kubectl against the context chosen by ConfigureKubectl.
func (c *Client) Kubectl(args ...string) shell.CommandResult {
	return c.Executor.ExecuteCommand("kubectl", orchestrator.WithContext(c.KubeContext, args)...)
}

// KubectlWithTimeout runs kubectl with a process timeout against the context chosen by ConfigureKubectl.
func (c *Client) KubectlWithTimeout(timeout time.Duration, args ...string) shell.CommandResult {
	return c.Executor.ExecuteCommandWithTimeout(timeout, "kubectl", orchestrator.WithContext(c.KubeContext, args)...)
}

// KubectlStream streams kubectl output against the context chosen by ConfigureKubectl.
func (c *Client) KubectlStream(args ...string) error {
	return c.Executor.ExecuteCommandStream("kubectl", orchestrator.WithContext(c.KubeContext, args)...)
}

const apiGroupProbeTimeout = 15 * time.Second

// HasAPIGroupVersion checks whether the Kubernetes apiserver serves /apis/<groupVersion>
// via the non-privileged API discovery endpoint (implements k8s.APIGroupChecker).
func (c *Client) HasAPIGroupVersion(groupVersion string) (bool, error) {
	gv := strings.TrimFunc(groupVersion, func(r rune) bool {
		return r == '/' || unicode.IsSpace(r)
	})
	if gv == "" {
		return false, nil
	}
	if strings.TrimSpace(c.KubeContext) == "" {
		return false, fmt.Errorf("internal error: refusing to query Kubernetes API group %q without an explicit --context", gv)
	}
	res := c.KubectlWithTimeout(apiGroupProbeTimeout, "get", "--raw", "/apis/"+gv, KubectlReadTimeout)
	if errors.Is(res.Err, context.DeadlineExceeded) {
		return false, fmt.Errorf("failed to query Kubernetes API group %q: timed out after %v: %w", gv, apiGroupProbeTimeout, res.Err)
	}
	if res.ExitCode == 0 && res.Err == nil {
		if isJSONObject(res.Stdout) {
			return true, nil
		}
		return false, fmt.Errorf("failed to query Kubernetes API group %q: unexpected non-JSON response %q", gv, cmp.Or(FirstLine(strings.TrimSpace(res.Stdout)), FirstLine(strings.TrimSpace(res.Stderr))))
	}
	combined := res.Stderr + "\n" + res.Stdout
	if isAPIGroupNotFoundText(combined) {
		return false, nil
	}
	if errLine := firstNonWarningLine(combined); errLine != "" {
		return false, fmt.Errorf("failed to query Kubernetes API group %q: %s", gv, errLine)
	}
	if res.Err != nil {
		return false, fmt.Errorf("failed to query Kubernetes API group %q: %w", gv, res.Err)
	}
	if fallback := FirstLine(strings.TrimSpace(combined)); fallback != "" {
		return false, fmt.Errorf("failed to query Kubernetes API group %q: %s", gv, fallback)
	}
	return false, fmt.Errorf("failed to query Kubernetes API group %q: exit status %d", gv, res.ExitCode)
}

func isJSONObject(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	return strings.HasPrefix(trimmed, "{") && json.Valid([]byte(trimmed))
}

func firstNonWarningLine(s string) string {
	for _, raw := range strings.Split(s, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || isKubectlWarningLine(line) {
			continue
		}
		return line
	}
	return ""
}

func isKubectlWarningLine(line string) bool {
	if strings.HasPrefix(strings.ToUpper(line), "WARNING:") {
		return true
	}
	return len(line) >= 6 && line[0] == 'W' && line[5] == ' ' && isAllDigits(line[1:5])
}

func isAPIGroupNotFoundText(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(lower, "error from server (notfound)") ||
		strings.Contains(lower, "the server could not find the requested resource") ||
		strings.Contains(lower, "404 page not found")
}

func (c *Client) SetExecutor(e Executor) {
	c.Executor = e
}

func (d *DefaultExecutor) ExecuteCommand(name string, args ...string) shell.CommandResult {
	return shell.ExecuteCommand(name, args...)
}

func (d *DefaultExecutor) ExecuteCommandWithTimeout(timeout time.Duration, name string, args ...string) shell.CommandResult {
	return shell.ExecuteCommandWithTimeout(timeout, name, args...)
}

func (d *DefaultExecutor) ExecuteCommandStream(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// KubectlReadTimeout bounds one kubectl read made while diagnosing a webhook or inspecting cluster resources.
const KubectlReadTimeout = "--request-timeout=10s"

// kubectlWriteTimeout bounds one kubectl write (such as replace) so a stalled API server cannot hang indefinitely.
const kubectlWriteTimeout = "--request-timeout=30s"

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
