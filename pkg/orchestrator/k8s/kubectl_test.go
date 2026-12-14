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
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"hpc-toolkit/pkg/orchestrator/internal/k8stest"
	"hpc-toolkit/pkg/shell"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func TestKubectlCommandLine(t *testing.T) {
	const path = `C:\Users\Jane Doe\.gcluster\generated\jobset.yaml`
	args := []string{"apply", "-f", path}
	tests := []struct {
		name, kubeContext, want string
	}{
		{name: "no context", want: `kubectl apply -f "` + path + `"`},
		{name: "pinned context", kubeContext: k8stest.TestContext, want: `kubectl --context ` + k8stest.TestContext + ` apply -f "` + path + `"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := KubectlCommandLine(tc.kubeContext, args...); got != tc.want {
				t.Errorf("kubectlCommandLine() = %s, want %s", got, tc.want)
			}
			if !slices.Equal(args, []string{"apply", "-f", path}) {
				t.Errorf("kubectlCommandLine() modified its arguments: %q", args)
			}
		})
	}
	sel := "gcluster.google.com/workload=j,batch.kubernetes.io/job-name=j"
	if got := KubectlCommandLine(k8stest.TestContext, "logs", "-l", sel); got != `kubectl --context `+k8stest.TestContext+` logs -l "`+sel+`"` {
		t.Errorf("kubectlCommandLine(comma selector) = %s, want quoted selector", got)
	}
}

func TestKubectlHelpers_PinContext(t *testing.T) {
	rec := &streamRecorder{ExactExecutor: *k8stest.NewExactExecutor(map[string][]shell.CommandResult{
		"kubectl --context " + k8stest.TestContext + " get pods":   {{ExitCode: 0}},
		"kubectl --context " + k8stest.TestContext + " exec pod/p": {{ExitCode: 0}},
	})}
	g := newTestClient(func(o *Client) {
		o.Executor = rec
		o.KubeContext = k8stest.TestContext
	})

	if res := g.Kubectl("get", "pods"); res.ExitCode != 0 {
		t.Errorf("kubectl call was not pinned; calls=%v", rec.Calls)
	}
	if res := g.KubectlWithTimeout(time.Second, "exec", "pod/p"); res.ExitCode != 0 {
		t.Errorf("kubectlWithTimeout call was not pinned; calls=%v", rec.Calls)
	}
	if err := g.KubectlStream("logs", "-f"); err != nil {
		t.Fatal(err)
	}
	want := "kubectl --context " + k8stest.TestContext + " logs -f"
	if len(rec.streamed) != 1 || rec.streamed[0] != want {
		t.Errorf("streamed = %v, want [%q]", rec.streamed, want)
	}
}

type streamRecorder struct {
	k8stest.ExactExecutor
	streamed []string
}

func (s *streamRecorder) ExecuteCommandStream(name string, args ...string) error {
	s.streamed = append(s.streamed, name+" "+strings.Join(args, " "))
	return nil
}

func TestRestConfig_UsesPinnedContext(t *testing.T) {
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["current"] = &clientcmdapi.Cluster{Server: "https://current.example.com"}
	cfg.Clusters["pinned"] = &clientcmdapi.Cluster{Server: "https://pinned.example.com"}
	cfg.AuthInfos["u"] = &clientcmdapi.AuthInfo{Token: "t"}
	cfg.Contexts["current"] = &clientcmdapi.Context{Cluster: "current", AuthInfo: "u"}
	cfg.Contexts["pinned"] = &clientcmdapi.Context{Cluster: "pinned", AuthInfo: "u"}
	cfg.CurrentContext = "current"

	tests := []struct {
		kubeContext string
		wantHost    string
	}{
		{kubeContext: "pinned", wantHost: "https://pinned.example.com"},
		{kubeContext: "", wantHost: "https://current.example.com"},
	}
	for _, tt := range tests {
		g := newTestClient(func(o *Client) {
			o.KubeconfigLoader = k8stest.StaticLoader(cfg)
			o.KubeContext = tt.kubeContext
		})
		rc, err := g.restConfigForContext(g.KubeContext)
		if err != nil {
			t.Fatalf("restConfigForContext(%q) error = %v", tt.kubeContext, err)
		}
		if rc.Host != tt.wantHost {
			t.Errorf("restConfigForContext(%q) Host = %q, want %q", tt.kubeContext, rc.Host, tt.wantHost)
		}
	}
}

func auditFileForUnpinnedKubectl(relPath string, src []byte) []string {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, relPath, src, 0)
	if err != nil {
		return []string{fmt.Sprintf("%s: failed to parse Go source: %v", relPath, err)}
	}
	var violations []string
	for _, decl := range file.Decls {
		funcName := ""
		if fn, ok := decl.(*ast.FuncDecl); ok {
			funcName = fn.Name.Name
		}
		ast.Inspect(decl, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if msg := checkKubectlCall(relPath, funcName, call); msg != "" {
				pos := fset.Position(call.Pos())
				violations = append(violations, fmt.Sprintf("%s:%d %s", relPath, pos.Line, msg))
			}
			return true
		})
	}
	return violations
}

func checkKubectlCall(relPath, funcName string, call *ast.CallExpr) string {
	if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
		cmdIdx, isExec := selectorCmdArgIndex(sel)
		if cmdIdx >= 0 && isKubectlLiteralArg(call, cmdIdx) {
			return validateKubectlInvocation(relPath, funcName, call, cmdIdx, isExec)
		}
		return ""
	}
	if cmdIdx := identKubectlCmdArgIndex(call); cmdIdx >= 0 {
		return validateKubectlInvocation(relPath, funcName, call, cmdIdx, false)
	}
	return ""
}

func isKubectlLiteralArg(call *ast.CallExpr, cmdIdx int) bool {
	if len(call.Args) <= cmdIdx {
		return false
	}
	cmd, isLit := stringLitValue(call.Args[cmdIdx])
	return isLit && cmd == "kubectl"
}

func selectorCmdArgIndex(sel *ast.SelectorExpr) (int, bool) {
	if ident, ok := sel.X.(*ast.Ident); ok && ident.Name == "exec" {
		switch sel.Sel.Name {
		case "Command":
			return 0, true
		case "CommandContext":
			return 1, true
		}
	}
	switch sel.Sel.Name {
	case "ExecuteCommand", "ExecuteCommandStream", "NewCommand":
		return 0, false
	case "ExecuteCommandWithTimeout", "NewCommandWithTimeout", "Runner":
		return 1, false
	default:
		return -1, false
	}
}

func identKubectlCmdArgIndex(call *ast.CallExpr) int {
	ident, ok := call.Fun.(*ast.Ident)
	if !ok || ident.Name == "append" {
		return -1
	}
	for _, idx := range []int{0, 1} {
		if len(call.Args) >= idx+2 && isKubectlLiteralArg(call, idx) {
			return idx
		}
	}
	return -1
}

// isAllowedKubectlWrapper reports whether funcName in relPath is one of the wrappers allowed to pin the
// kubectl context itself.
func isAllowedKubectlWrapper(relPath, funcName string) bool {
	switch relPath {
	case "k8s/kubectl.go":
		return funcName == "Kubectl" || funcName == "KubectlWithTimeout" || funcName == "KubectlStream"
	case "gke/kube_auth.go":
		return funcName == "probeGKEServerVersion"
	default:
		return false
	}
}

func isAllowedRestoreNamespaceCall(call *ast.CallExpr, cmdIdx int) bool {
	if len(call.Args) < cmdIdx+4 {
		return false
	}
	subcmd, ok1 := stringLitValue(call.Args[cmdIdx+1])
	action, ok2 := stringLitValue(call.Args[cmdIdx+2])
	if !ok1 || !ok2 || subcmd != "config" || action != "set-context" {
		return false
	}
	if target, isLit := stringLitValue(call.Args[cmdIdx+3]); isLit {
		trimmed := strings.TrimSpace(target)
		return trimmed != "" && trimmed != "--current"
	}
	return true
}

func validateKubectlInvocation(relPath, funcName string, call *ast.CallExpr, cmdIdx int, isExec bool) string {
	if isExec {
		if isPinnedWithContextArg(relPath, call, cmdIdx) {
			return ""
		}
		return "invokes kubectl via os/exec without pinned context args"
	}
	if relPath == "gke/kube_auth.go" && funcName == "restoreNamespaceContext" && isAllowedRestoreNamespaceCall(call, cmdIdx) {
		return ""
	}
	orchestratorImpl := strings.HasPrefix(relPath, "gke/") || strings.HasPrefix(relPath, "k8s/")
	allowPinned := !orchestratorImpl || isAllowedKubectlWrapper(relPath, funcName)
	if allowPinned && isPinnedWithContextArg(relPath, call, cmdIdx) {
		return ""
	}
	return "runs kubectl without the pinned context; use c.Kubectl / c.KubectlWithTimeout / c.KubectlStream (or WithContext in pkg/orchestrator, orchestrator.WithContext in other packages)"
}

func isWithContextFun(relPath string, fun ast.Expr) bool {
	if path.Dir(relPath) == "." {
		ident, ok := fun.(*ast.Ident)
		return ok && ident.Name == "WithContext"
	}
	sel, ok := fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "WithContext" {
		return false
	}
	pkgIdent, ok := sel.X.(*ast.Ident)
	return ok && pkgIdent.Name == "orchestrator"
}

func isPinnedWithContextArg(relPath string, call *ast.CallExpr, cmdIdx int) bool {
	if !call.Ellipsis.IsValid() || len(call.Args) != cmdIdx+2 {
		return false
	}
	argCall, ok := call.Args[cmdIdx+1].(*ast.CallExpr)
	if !ok || len(argCall.Args) != 2 || !isWithContextFun(relPath, argCall.Fun) {
		return false
	}
	if ctxLit, isLit := stringLitValue(argCall.Args[0]); isLit && strings.TrimSpace(ctxLit) == "" {
		return false
	}
	return true
}

func stringLitValue(expr ast.Expr) (string, bool) {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	val, err := strconv.Unquote(lit.Value)
	if err != nil {
		return "", false
	}
	return val, true
}

// Guards against new kubectl calls that bypass the pinned context, whatever the executor variable is called.
func TestNoUnpinnedKubectlCalls(t *testing.T) {
	err := filepath.WalkDir("..", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		rel, err := filepath.Rel("..", p)
		if err != nil {
			return err
		}
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, v := range auditFileForUnpinnedKubectl(filepath.ToSlash(rel), src) {
			t.Error(v)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestAuditFileForUnpinnedKubectl(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		relPath     string
		src         string
		wantSubstrs []string
	}{
		{
			name:    "flags direct ExecuteCommand, Stream, Timeout with comma, and shell.NewCommand",
			relPath: "gke/sample.go",
			src: `package gke
func f() {
	g.executor.ExecuteCommand("kubectl", "get", "pods")
	g.executor.ExecuteCommandStream("kubectl", "logs", "-f")
	g.executor.ExecuteCommandWithTimeout(max(a, b), "kubectl", "get", "pods")
	shell.NewCommand("kubectl", "get", "pods")
	shell.NewCommandWithTimeout(t, "kubectl", "get", "pods")
}`,
			wantSubstrs: []string{
				"gke/sample.go:3 runs kubectl without the pinned context",
				"gke/sample.go:4 runs kubectl without the pinned context",
				"gke/sample.go:5 runs kubectl without the pinned context",
				"gke/sample.go:6 runs kubectl without the pinned context",
				"gke/sample.go:7 runs kubectl without the pinned context",
			},
		},
		{
			name:    "allows only the k8s/kubectl.go wrappers to pin the context in pkg/orchestrator/k8s",
			relPath: "k8s/kubectl.go",
			src: `package k8s
func Kubectl(args ...string) { o.Executor.ExecuteCommand("kubectl", orchestrator.WithContext(o.KubeContext, args)...) }
func KubectlStream(args ...string) error { return o.Executor.ExecuteCommandStream("kubectl", orchestrator.WithContext(o.KubeContext, args)...) }
func ProbeContext() { o.Executor.ExecuteCommand("kubectl", orchestrator.WithContext(ctx, args)...) }
func KubectlWithTimeout() { o.Executor.ExecuteCommandWithTimeout(d, "kubectl", "get", "pods") }`,
			wantSubstrs: []string{
				"k8s/kubectl.go:4 runs kubectl without the pinned context",
				"k8s/kubectl.go:5 runs kubectl without the pinned context",
			},
		},
		{
			name:    "flags pinned kubectl calls outside the wrappers in other k8s files",
			relPath: "k8s/sample.go",
			src: `package k8s
func f() { o.Executor.ExecuteCommand("kubectl", orchestrator.WithContext(o.KubeContext, args)...) }`,
			wantSubstrs: []string{
				"k8s/sample.go:2 runs kubectl without the pinned context",
			},
		},
		{
			name:    "enforces strict kube_auth.go wrapper and restoreNamespaceContext allowlists",
			relPath: "gke/kube_auth.go",
			src: `package gke
func kubectl(args ...string) { g.executor.ExecuteCommand("kubectl", orchestrator.WithContext(g.kubeContext, args)...) }
func probeGKEServerVersion() {
	runner(t, "kubectl", orchestrator.WithContext(ctx, args)...)
	runner(t, "kubectl", "version")
	runner(t, "kubectl", orchestrator.WithContext("", args)...)
}
func restoreNamespaceContext() {
	g.executor.ExecuteCommand("kubectl", "config", "set-context", ctx, "--namespace=ns")
	g.executor.ExecuteCommand("kubectl", "config", "set-context", "--current", "--namespace=ns")
	g.executor.ExecuteCommand("kubectl", "get", "pods")
}
func probeContext() { g.executor.ExecuteCommand("kubectl", orchestrator.WithContext(ctx, args)...) }`,
			wantSubstrs: []string{
				"gke/kube_auth.go:2 runs kubectl without the pinned context",
				"gke/kube_auth.go:5 runs kubectl without the pinned context",
				"gke/kube_auth.go:6 runs kubectl without the pinned context",
				"gke/kube_auth.go:10 runs kubectl without the pinned context",
				"gke/kube_auth.go:11 runs kubectl without the pinned context",
				"gke/kube_auth.go:13 runs kubectl without the pinned context",
			},
		},
		{
			name:    "allows bare WithContext inside package orchestrator and rejects blank context literal",
			relPath: "kubeconfig.go",
			src: `package orchestrator
func f() {
	exec.ExecuteCommand("kubectl", WithContext(ctx, args)...)
	exec.ExecuteCommand("kubectl", WithContext("   ", args)...)
}`,
			wantSubstrs: []string{
				"kubeconfig.go:4 runs kubectl without the pinned context",
			},
		},
		{
			name:    "audits bare runner and .Runner calls in orchestrator root package",
			relPath: "detector.go",
			src: `package orchestrator
func f() {
	runner(t, "kubectl", WithContext(ctx, args)...)
	in.Runner(t, "kubectl", WithContext(ctx, args)...)
	runner(t, "kubectl", "version")
	in.Runner(t, "kubectl", WithContext("", args)...)
}`,
			wantSubstrs: []string{
				"detector.go:5 runs kubectl without the pinned context",
				"detector.go:6 runs kubectl without the pinned context",
			},
		},
		{
			name:    "requires orchestrator.WithContext in other subpackages",
			relPath: "other/client.go",
			src: `package other
func f() {
	exec.ExecuteCommand("kubectl", orchestrator.WithContext(ctx, args)...)
	exec.ExecuteCommand("kubectl", WithContext(ctx, args)...)
	exec.ExecuteCommand("kubectl", k8s.WithContext(ctx, args)...)
}`,
			wantSubstrs: []string{
				"other/client.go:4 runs kubectl without the pinned context",
				"other/client.go:5 runs kubectl without the pinned context",
			},
		},
		{
			name:    "requires inline orchestrator.WithContext for os/exec in sps_client.go",
			relPath: "gke/sps_client.go",
			src: `package gke
func startPortForward() { exec.CommandContext(ctx, "kubectl", orchestrator.WithContext(g.kubeContext, args)...) }
func keepPortForwardAlive() { exec.CommandContext(ctx, "kubectl", args...) }
func other() { exec.CommandContext(ctx, "kubectl", "port-forward") }`,
			wantSubstrs: []string{
				"gke/sps_client.go:3 invokes kubectl via os/exec without pinned context args",
				"gke/sps_client.go:4 invokes kubectl via os/exec without pinned context args",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := auditFileForUnpinnedKubectl(tc.relPath, []byte(tc.src))
			if len(got) != len(tc.wantSubstrs) {
				t.Fatalf("auditFileForUnpinnedKubectl(%s) returned %d violations (%v), want %d (%v)", tc.relPath, len(got), got, len(tc.wantSubstrs), tc.wantSubstrs)
			}
			for i, want := range tc.wantSubstrs {
				if !strings.Contains(got[i], want) {
					t.Errorf("violation[%d] = %q, want substring %q", i, got[i], want)
				}
			}
		})
	}
}

func TestHasAPIGroupVersion(t *testing.T) {
	const testGroupVersion = "kueue.x-k8s.io"
	const rawCmd = "kubectl get --raw /apis/kueue.x-k8s.io --request-timeout=10s"

	t.Run("present API group returns true, pins context, and bounds timeout", func(t *testing.T) {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{
			rawCmd: {{ExitCode: 0, Stdout: `{"kind":"APIGroup"}`}},
		})
		orc := newMockedTestClient(mockExec)
		orc.KubeContext = "k8s-ctx"

		ok, err := orc.HasAPIGroupVersion(testGroupVersion)
		if err != nil || !ok {
			t.Fatalf("HasAPIGroupVersion = (%v, %v), want (true, nil)", ok, err)
		}
		mockExec.AssertAllKubectlPinned(t, "k8s-ctx")
		if len(mockExec.Timeouts) != 1 || mockExec.Timeouts[0] != apiGroupProbeTimeout {
			t.Errorf("timeouts = %v, want [%v]", mockExec.Timeouts, apiGroupProbeTimeout)
		}
	})

	t.Run("404 NotFound markers in stderr or stdout return false without error", func(t *testing.T) {
		for _, res := range []shell.CommandResult{
			{ExitCode: 1, Stderr: "Error from server (NotFound): group missing"},
			{ExitCode: 1, Stderr: "the server could not find the requested resource"},
			{ExitCode: 1, Stdout: "404 page not found"},
		} {
			mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{rawCmd: {res}})
			orc := newMockedTestClient(mockExec)
			orc.KubeContext = "generic-ctx"

			ok, err := orc.HasAPIGroupVersion(testGroupVersion)
			if err != nil || ok {
				t.Errorf("res %+v: HasAPIGroupVersion = (%v, %v), want (false, nil)", res, ok, err)
			}
			if !slices.Equal(mockExec.Timeouts, []time.Duration{apiGroupProbeTimeout}) {
				t.Errorf("timeouts = %v, want [%v]", mockExec.Timeouts, apiGroupProbeTimeout)
			}
			mockExec.AssertAllKubectlPinned(t, "generic-ctx")
		}
	})
}

func TestHasAPIGroupVersion_ErrorsAndBlankInputs(t *testing.T) {
	t.Parallel()
	const testGroupVersion = "kueue.x-k8s.io"
	const rawCmd = "kubectl get --raw /apis/kueue.x-k8s.io --request-timeout=10s"
	errExecNotFound := errors.New(`exec: "kubectl": executable file not found in $PATH`)
	errWarnOnly := errors.New("exit status 1")

	for _, tc := range []struct {
		name          string
		res           shell.CommandResult
		wantErrSubstr string
		wantWrapped   error
	}{
		{name: "deadline exceeded wrapped before stderr", res: shell.CommandResult{ExitCode: 0, Stderr: "404 page not found", Err: context.DeadlineExceeded}, wantErrSubstr: "timed out", wantWrapped: context.DeadlineExceeded},
		{name: "skips WARNING and klog WMMDD lines", res: shell.CommandResult{ExitCode: 1, Stderr: "WARNING: kubeconfig perm\nW1120 12:00:00.000000 1 loader.go:1] warn\nError from server (Forbidden): denied"}, wantErrSubstr: "Forbidden"},
		{name: "stderr warnings only fall through to stdout", res: shell.CommandResult{ExitCode: 1, Stderr: "\nWARNING: deprecated\nW1120 12:00:00.000000 1 loader.go:1] warn", Stdout: "proxy 503 unavailable"}, wantErrSubstr: "503 unavailable"},
		{name: "stderr warnings only with empty stdout wraps res.Err", res: shell.CommandResult{ExitCode: 1, Stderr: "WARNING: deprecated\nW1120 12:00:00.000000 1 loader.go:1] warn", Err: errWarnOnly}, wantErrSubstr: "exit status 1", wantWrapped: errWarnOnly},
		{name: "non-klog W1234x line is preserved", res: shell.CommandResult{ExitCode: 1, Stderr: "W1234x real error"}, wantErrSubstr: "W1234x real error"},
		{name: "port 4040 connection refused", res: shell.CommandResult{ExitCode: 1, Stderr: "dial tcp 127.0.0.1:4040: connect: connection refused"}, wantErrSubstr: "connection refused"},
		{name: "kubectl not in PATH wraps res.Err", res: shell.CommandResult{ExitCode: 1, Err: errExecNotFound}, wantErrSubstr: "executable file not found", wantWrapped: errExecNotFound},
		{name: "stdout error fallback", res: shell.CommandResult{ExitCode: 1, Stdout: "gateway 502 bad gateway"}, wantErrSubstr: "502 bad gateway"},
		{name: "empty output falls back to exit status", res: shell.CommandResult{ExitCode: 2}, wantErrSubstr: "exit status 2"},
		{name: "exit 0 non-JSON HTML proxy response", res: shell.CommandResult{ExitCode: 0, Stdout: "<html>login</html>"}, wantErrSubstr: "non-JSON"},
		{name: "exit 0 empty stdout", res: shell.CommandResult{ExitCode: 0, Stdout: "   "}, wantErrSubstr: "non-JSON"},
	} {
		mockExec := k8stest.NewMockExecutor(map[string][]shell.CommandResult{rawCmd: {tc.res}})
		orc := newMockedTestClient(mockExec)
		orc.KubeContext = "err-ctx"
		ok, err := orc.HasAPIGroupVersion(testGroupVersion)
		if err == nil || ok {
			t.Errorf("%s: expected error from HasAPIGroupVersion, got (%v, %v)", tc.name, ok, err)
			continue
		}
		if tc.wantWrapped != nil && !errors.Is(err, tc.wantWrapped) {
			t.Errorf("%s: expected wrapped %v, got %v", tc.name, tc.wantWrapped, err)
		}
		if !strings.Contains(err.Error(), tc.wantErrSubstr) || strings.HasSuffix(err.Error(), ": ") {
			t.Errorf("%s: err = %q, want substring %q", tc.name, err.Error(), tc.wantErrSubstr)
		}
		if !slices.Equal(mockExec.Timeouts, []time.Duration{apiGroupProbeTimeout}) {
			t.Errorf("%s: timeouts = %v, want [%v]", tc.name, mockExec.Timeouts, apiGroupProbeTimeout)
		}
		mockExec.AssertAllKubectlPinned(t, "err-ctx")
	}
	assertHasAPIGroupVersionBlankGuards(t, testGroupVersion)
}

func assertHasAPIGroupVersionBlankGuards(t *testing.T, nonBlankGV string) {
	t.Helper()
	blankExec := k8stest.NewMockExecutor(nil)
	orcBlank := newMockedTestClient(blankExec)
	for _, blank := range []string{"  ", "/ /", "/ / /", "///"} {
		if ok, err := orcBlank.HasAPIGroupVersion(blank); err != nil || ok {
			t.Fatalf("HasAPIGroupVersion(%q) = (%v, %v), want (false, nil)", blank, ok, err)
		}
	}
	if ok, err := orcBlank.HasAPIGroupVersion(nonBlankGV); err == nil || ok || !strings.Contains(err.Error(), "--context") {
		t.Fatalf("blank kubeContext HasAPIGroupVersion(%q) = (%v, %v), want explicit --context error", nonBlankGV, ok, err)
	}
	if len(blankExec.Calls) != 0 {
		t.Fatalf("expected 0 kubectl calls on blank kubeContext, got %v", blankExec.Calls)
	}
}

func TestCmdErrorText_AvoidsNilString(t *testing.T) {
	if got := CmdErrorText(shell.CommandResult{ExitCode: 2}); got != "exit code 2" || strings.Contains(got, "<nil>") {
		t.Errorf("cmdErrorText(empty stderr, nil err) = %q, want %q", got, "exit code 2")
	}
	if got := CmdErrorText(shell.CommandResult{ExitCode: 1, Err: errors.New("boom")}); got != "boom" {
		t.Errorf("cmdErrorText(empty stderr, err) = %q, want %q", got, "boom")
	}
	if got := CmdErrorText(shell.CommandResult{ExitCode: 1, Stderr: "permission denied", Err: errors.New("boom")}); got != "permission denied" {
		t.Errorf("cmdErrorText(stderr + err) = %q, want %q", got, "permission denied")
	}
	if got := CmdErrorText(shell.CommandResult{ExitCode: 1, Stderr: "  \n\t ", Err: errors.New("boom")}); got != "boom" {
		t.Errorf("cmdErrorText(whitespace stderr + err) = %q, want %q", got, "boom")
	}
}

func TestIsKubectlConflictError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "typed apierrors.Conflict", err: apierrors.NewConflict(schema.GroupResource{Group: "kueue.x-k8s.io", Resource: "clusterqueues"}, "cq", errors.New("changed")), want: true},
		{name: "kubectl Conflict stderr", err: errors.New(`Error from server (Conflict): clusterqueues "cq"`), want: true},
		{name: "object modified stderr", err: errors.New(`Operation cannot be fulfilled: the object has been modified`), want: true},
		{name: "forbidden error", err: errors.New(`Error from server (Forbidden): denied`), want: false},
	}
	for _, tc := range cases {
		if got := IsKubectlConflictError(tc.err); got != tc.want {
			t.Errorf("isKubectlConflictError(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}
