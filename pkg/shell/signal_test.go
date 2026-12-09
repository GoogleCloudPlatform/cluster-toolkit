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

package shell

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

type fakeSignal string

func (s fakeSignal) String() string { return string(s) }
func (s fakeSignal) Signal()        {}

func TestNormalizeCancelErrWrapsCause(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	wantCause := SignalError{Signal: os.Interrupt}
	cancel(wantCause)

	err := NormalizeCancelErr(ctx, errors.New("ignored"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want errors.Is(context.Canceled)", err)
	}
	if !errors.Is(err, wantCause) {
		t.Fatalf("err = %v, want errors.Is(wantCause)", err)
	}
	var sigErr SignalError
	if !errors.As(err, &sigErr) || sigErr.Signal != os.Interrupt {
		t.Fatalf("errors.As(SignalError) = (%v, %v), want os.Interrupt", sigErr, err)
	}
}

func TestWithoutInterruptCancel(t *testing.T) {
	t.Run("ignores os.Interrupt cause so tfexec does not double-signal", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		tfCtx, stop := withoutInterruptCancel(ctx)
		defer stop()

		cancel(SignalError{Signal: os.Interrupt})
		// Give AfterFunc callback time to run if it were going to cancel tfCtx.
		select {
		case <-tfCtx.Done():
			t.Fatalf("tfCtx was unexpectedly canceled on os.Interrupt: %v", tfCtx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	})

	t.Run("propagates non-interrupt SignalError cause", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		tfCtx, stop := withoutInterruptCancel(ctx)
		defer stop()

		termCause := SignalError{Signal: fakeSignal("terminated")}
		cancel(termCause)
		select {
		case <-tfCtx.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for non-interrupt signal cancellation")
		}
		if !errors.Is(context.Cause(tfCtx), termCause) {
			t.Errorf("context.Cause(tfCtx) = %v, want %v", context.Cause(tfCtx), termCause)
		}
	})

	t.Run("propagates ordinary parent cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		tfCtx, stop := withoutInterruptCancel(ctx)
		defer stop()

		cancel()
		select {
		case <-tfCtx.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for parent cancellation")
		}
	})

	t.Run("already-canceled context returns canceled immediately", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(SignalError{Signal: os.Interrupt})

		tfCtx, stop := withoutInterruptCancel(ctx)
		defer stop()
		if !errors.Is(tfCtx.Err(), context.Canceled) {
			t.Fatalf("tfCtx.Err() = %v, want context.Canceled", tfCtx.Err())
		}
	})
}

func TestWithGracefulSignalsOptIn(t *testing.T) {
	if gracefulSignalsEnabled(context.Background()) {
		t.Fatal("expected graceful signals to be disabled by default")
	}
	if !gracefulSignalsEnabled(WithGracefulSignals(context.Background())) {
		t.Fatal("expected graceful signals to be enabled after WithGracefulSignals")
	}
	// Passing nil must not panic.
	if !gracefulSignalsEnabled(WithGracefulSignals(nil)) { //nolint:staticcheck // testing nil safety
		t.Fatal("expected WithGracefulSignals(nil) to enable graceful signals")
	}
}
