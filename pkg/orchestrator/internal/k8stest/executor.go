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

// Package k8stest provides fakes shared by the Kubernetes orchestrator tests.
package k8stest

import (
	"fmt"
	"hpc-toolkit/pkg/shell"
	"strings"
	"sync"
	"testing"
	"time"
)

// NFSCanICmd is the kubectl permission check gcluster runs before creating an NFS gateway PersistentVolume.
const NFSCanICmd = "kubectl auth can-i create persistentvolumes --all-namespaces --request-timeout=10s"

// MockExecutor answers commands from canned responses keyed by command prefix and records every call.
type MockExecutor struct {
	mu          sync.Mutex
	Responses   map[string][]shell.CommandResult
	CallCount   map[string]int
	Calls       []string        // every command passed to ExecuteCommand, in order
	StreamCalls []string        // commands passed to ExecuteCommandStream
	Contexts    []string        // --context values stripped from kubectl calls, in order
	Timeouts    []time.Duration // timeouts passed to ExecuteCommandWithTimeout, in order
}

// NewMockExecutor returns a MockExecutor that answers from responses.
func NewMockExecutor(responses map[string][]shell.CommandResult) *MockExecutor {
	return &MockExecutor{
		Responses: responses,
		CallCount: make(map[string]int),
	}
}

func (m *MockExecutor) ExecuteCommand(name string, args ...string) shell.CommandResult {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Match keys without the pinned --context; the stripped value is recorded for assertions.
	args = m.stripContext(name, args)
	cmdKey := name + " " + strings.Join(args, " ")
	m.Calls = append(m.Calls, cmdKey)

	for key, results := range m.Responses {
		if strings.HasPrefix(cmdKey, key) {
			count := m.CallCount[key]
			if count < len(results) {
				m.CallCount[key]++
				return results[count]
			}
		}
	}

	return shell.CommandResult{
		ExitCode: 1,
		Stderr:   fmt.Sprintf("mock error: unexpected command: %s", cmdKey),
	}
}

func (m *MockExecutor) ExecuteCommandWithTimeout(timeout time.Duration, name string, args ...string) shell.CommandResult {
	m.mu.Lock()
	m.Timeouts = append(m.Timeouts, timeout)
	m.mu.Unlock()
	return m.ExecuteCommand(name, args...)
}

func (m *MockExecutor) ExecuteCommandStream(name string, args ...string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	args = m.stripContext(name, args)
	m.StreamCalls = append(m.StreamCalls, name+" "+strings.Join(args, " "))
	return nil
}

func (m *MockExecutor) stripContext(name string, args []string) []string {
	if name != "kubectl" {
		return args
	}
	if len(args) > 2 && args[0] == "--context" {
		m.Contexts = append(m.Contexts, args[1])
		return args[2:]
	}
	if len(args) == 0 || args[0] != "config" {
		m.Contexts = append(m.Contexts, "")
	}
	return args
}

// AssertAllKubectlPinned fails unless every kubectl call carried --context ctx.
func (m *MockExecutor) AssertAllKubectlPinned(t *testing.T, ctx string) {
	t.Helper()
	if len(m.Contexts) == 0 {
		t.Fatalf("no kubectl call carried --context; expected %q", ctx)
	}
	for _, got := range m.Contexts {
		if got != ctx {
			t.Errorf("kubectl pinned to %q, want %q", got, ctx)
		}
	}
}

// ExactExecutor is a strict, order-recording executor. Unlike MockExecutor it
// matches the full command string, which matters here because the IP-mode
// get-credentials command is a strict prefix of the DNS-mode one.
type ExactExecutor struct {
	responses map[string][]shell.CommandResult
	Calls     []string
	timeouts  []time.Duration
	CallCount map[string]int
}

// NewExactExecutor returns an ExactExecutor that answers from responses.
func NewExactExecutor(responses map[string][]shell.CommandResult) *ExactExecutor {
	return &ExactExecutor{responses: responses, CallCount: map[string]int{}}
}

func (e *ExactExecutor) ExecuteCommand(name string, args ...string) shell.CommandResult {
	return e.execute(0, name, args...)
}

func (e *ExactExecutor) ExecuteCommandWithTimeout(timeout time.Duration, name string, args ...string) shell.CommandResult {
	return e.execute(timeout, name, args...)
}

func (e *ExactExecutor) execute(timeout time.Duration, name string, args ...string) shell.CommandResult {
	key := name + " " + strings.Join(args, " ")
	e.Calls = append(e.Calls, key)
	e.timeouts = append(e.timeouts, timeout)
	results, ok := e.responses[key]
	if !ok {
		return shell.CommandResult{ExitCode: 1, Stderr: "exactExecutor: unexpected command: " + key}
	}
	idx := e.CallCount[key]
	if idx >= len(results) {
		idx = len(results) - 1
	}
	e.CallCount[key]++
	return results[idx]
}

func (e *ExactExecutor) ExecuteCommandStream(name string, args ...string) error { return nil }

func (e *ExactExecutor) Count(key string) int { return e.CallCount[key] }

// FuncExecutor adapts a callback to shell.CommandExecutor, serializing
// invocations so test closures that mutate local state remain race-free.
type FuncExecutor struct {
	mu          sync.Mutex
	ExecuteFunc func(name string, args ...string) shell.CommandResult
}

func (f *FuncExecutor) ExecuteCommand(name string, args ...string) shell.CommandResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ExecuteFunc != nil {
		return f.ExecuteFunc(name, args...)
	}
	return shell.CommandResult{ExitCode: 0}
}

func (f *FuncExecutor) ExecuteCommandWithTimeout(_ time.Duration, name string, args ...string) shell.CommandResult {
	return f.ExecuteCommand(name, args...)
}

func (f *FuncExecutor) ExecuteCommandStream(name string, args ...string) error {
	res := f.ExecuteCommand(name, args...)
	if res.ExitCode != 0 {
		return fmt.Errorf("command failed with exit code %d: %s", res.ExitCode, res.Stderr)
	}
	return nil
}
