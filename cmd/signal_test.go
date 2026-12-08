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

package cmd

import (
	"context"
	"errors"
	"hpc-toolkit/pkg/logging"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

func TestNotifySignalContextCleanupIdempotent(t *testing.T) {
	snapshot, restore := logging.CaptureForTesting(t)
	defer restore()

	ctx, cleanup := notifySignalContext(context.Background())
	cleanup()
	cleanup()

	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Errorf("ctx.Err() = %v, want context.Canceled", ctx.Err())
	}
	_, errOut := snapshot()
	if errOut != "" {
		t.Errorf("expected no warning on normal cleanup, got %q", errOut)
	}
}

func TestNotifySignalContextPropagatesParentCancel(t *testing.T) {
	parent, parentCancel := context.WithCancelCause(context.Background())
	ctx, cleanup := notifySignalContext(parent)
	defer cleanup()

	sentinel := errors.New("parent boom")
	parentCancel(sentinel)
	select {
	case <-ctx.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for parent cancellation propagation")
	}
	if !errors.Is(context.Cause(ctx), sentinel) {
		t.Errorf("context.Cause(ctx) = %v, want %v", context.Cause(ctx), sentinel)
	}
}

func TestWithSignalCommandContextRestoresOriginal(t *testing.T) {
	type ctxKey struct{}
	orig := context.WithValue(context.Background(), ctxKey{}, "orig")
	c := &cobra.Command{Use: "test"}
	c.SetContext(orig)

	runCtx, stop := withSignalCommandContext(c)
	if c.Context() != runCtx {
		t.Fatal("expected cmd.Context() to be replaced with runCtx")
	}
	if runCtx.Value(ctxKey{}) != "orig" {
		t.Fatal("expected runCtx to inherit original context values")
	}
	stop()
	if c.Context() != orig {
		t.Fatal("expected stop() to restore original cmd.Context()")
	}
}
