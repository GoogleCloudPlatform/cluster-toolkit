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
	"fmt"
	"os"
)

type gracefulSignalsKey struct{}

// SignalError is the context cancellation cause used when a Unix signal
// interrupts a Terraform or Packer subprocess.
type SignalError struct {
	Signal os.Signal
}

func (e SignalError) Error() string {
	return fmt.Sprintf("received signal %s", e.Signal)
}

// WithGracefulSignals marks ctx so Terraform and Packer subprocess calls
// intercept SIGINT/SIGTERM on Unix and allow graceful cleanup.
// Interactive prompts and non-Unix platforms keep default OS signal handling.
func WithGracefulSignals(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, gracefulSignalsKey{}, true)
}

func gracefulSignalsEnabled(ctx context.Context) bool {
	enabled, _ := ctx.Value(gracefulSignalsKey{}).(bool)
	return enabled
}

// NormalizeCancelErr returns ctx.Err() (wrapping its cause, if distinct) when
// ctx is canceled. This avoids a nil-pointer panic in terraform-exec's
// cmdErr.Error() when Terraform exits 0 right after cancellation.
func NormalizeCancelErr(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		if cause := context.Cause(ctx); cause != nil && cause != ctxErr {
			return fmt.Errorf("%w: %w", ctxErr, cause)
		}
		return ctxErr
	}
	return err
}

// withoutInterruptCancel returns a context that propagates cancellation from
// ctx unless the cancellation cause is os.Interrupt. On non-Linux Unix systems
// (such as macOS), tfexec shares the terminal process group with gcluster, so
// Ctrl-C already delivers SIGINT to Terraform; skipping tfexec cancellation
// avoids sending a second SIGINT that aborts Terraform without unlocking state.
func withoutInterruptCancel(ctx context.Context) (context.Context, func()) {
	if ctx.Err() != nil {
		return ctx, func() {}
	}
	tfCtx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() {
		cause := context.Cause(ctx)
		var sigErr SignalError
		if !errors.As(cause, &sigErr) || sigErr.Signal != os.Interrupt {
			cancel(cause)
		}
	})
	return tfCtx, func() {
		stop()
		cancel(nil)
	}
}
