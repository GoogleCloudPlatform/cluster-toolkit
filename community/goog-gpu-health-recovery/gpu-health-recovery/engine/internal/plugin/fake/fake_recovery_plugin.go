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

// Package fake provides testonly in-memory plugin implementations and request
// helpers for tests.
package fake

import (
	"context"
	"maps"
	"slices"
	"sync"

	"community/goog-gpu-health-recovery/gpu-health-recovery/engine/pkg/plugin/api"
)

var _ api.RecoveryPlugin = (*FakeRecoveryPlugin)(nil)

// FakeRecoveryPlugin is an in-memory api.RecoveryPlugin test double. It records
// a deep copy of every request it receives (taken before any callback runs, so
// a callback that mutates the request cannot hide what the engine sent) and
// returns a configured command, error, or callback result.
type FakeRecoveryPlugin struct {
	// Command is returned in api.RecoveryPluginResponse when Err and ExecuteFunc are nil.
	Command string
	// Err is returned by Execute when non-nil and ExecuteFunc is nil.
	Err error
	// ExecuteFunc overrides Command and Err when non-nil. It receives the
	// engine's request as is, not the recorded copy.
	ExecuteFunc func(ctx context.Context, req *api.RecoveryPluginRequest) (*api.RecoveryPluginResponse, error)

	mu       sync.Mutex
	requests []*api.RecoveryPluginRequest
}

// NewFakeRecoveryPlugin returns a FakeRecoveryPlugin configured to return command.
func NewFakeRecoveryPlugin(command string) *FakeRecoveryPlugin {
	return &FakeRecoveryPlugin{Command: command}
}

// Execute records a deep copy of req and returns the configured result.
func (f *FakeRecoveryPlugin) Execute(ctx context.Context, req *api.RecoveryPluginRequest) (*api.RecoveryPluginResponse, error) {
	f.mu.Lock()
	f.requests = append(f.requests, CloneRequest(req))
	execFn := f.ExecuteFunc
	cmd := f.Command
	err := f.Err
	f.mu.Unlock()

	if execFn != nil {
		return execFn(ctx, req)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err != nil {
		return nil, err
	}
	return &api.RecoveryPluginResponse{Command: cmd}, nil
}

// Requests returns deep copies of all requests passed to Execute, in call order.
func (f *FakeRecoveryPlugin) Requests() []*api.RecoveryPluginRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*api.RecoveryPluginRequest, len(f.requests))
	for i, req := range f.requests {
		out[i] = CloneRequest(req)
	}
	return out
}

// Calls returns how many times Execute was called.
func (f *FakeRecoveryPlugin) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

// Reset forgets the recorded requests.
func (f *FakeRecoveryPlugin) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = nil
}

// CloneRequest returns a deep copy of req (nil for nil). Nil and empty slices
// and maps are preserved as such, so tests can tell {} from null.
func CloneRequest(req *api.RecoveryPluginRequest) *api.RecoveryPluginRequest {
	if req == nil {
		return nil
	}
	out := &api.RecoveryPluginRequest{Context: req.Context}
	out.Context.Targets = slices.Clone(req.Context.Targets)
	if req.Parameters != nil {
		out.Parameters = maps.Clone(req.Parameters)
	}
	if req.Journey != nil {
		j := *req.Journey
		j.ActionsTaken = slices.Clone(req.Journey.ActionsTaken)
		if req.Journey.Failures != nil {
			j.Failures = make([]api.FailedCheck, len(req.Journey.Failures))
			for i, fc := range req.Journey.Failures {
				j.Failures[i] = cloneFailedCheck(fc)
			}
		}
		if req.Journey.Diagnosis != nil {
			j.Diagnosis = make([]api.DiagnosedEntity, len(req.Journey.Diagnosis))
			for i, de := range req.Journey.Diagnosis {
				j.Diagnosis[i] = cloneDiagnosedEntity(de)
			}
		}
		out.Journey = &j
	}
	return out
}

func cloneEntity(e api.Entity) api.Entity {
	var out api.Entity
	if e.Node != nil {
		n := *e.Node
		out.Node = &n
	}
	if e.GPU != nil {
		g := *e.GPU
		out.GPU = &g
	}
	return out
}

func cloneFailedCheck(fc api.FailedCheck) api.FailedCheck {
	out := fc
	out.Entity = cloneEntity(fc.Entity)
	if fc.Values != nil {
		out.Values = maps.Clone(fc.Values)
	}
	out.Messages = slices.Clone(fc.Messages)
	return out
}

func cloneDiagnosedEntity(de api.DiagnosedEntity) api.DiagnosedEntity {
	return api.DiagnosedEntity{
		Entity:   cloneEntity(de.Entity),
		Verdicts: slices.Clone(de.Verdicts),
	}
}
