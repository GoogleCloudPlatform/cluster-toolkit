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

//go:build unix

package shell

import (
	"context"
	"hpc-toolkit/pkg/logging"
	"os"
	"os/signal"
	"sync"
	"syscall"
)

// withSubprocessSignalContext intercepts non-ignored SIGINT/SIGTERM for the
// duration of a Terraform or Packer subprocess when WithGracefulSignals is set.
// Call the returned finish function with the subprocess error to stop capture,
// drain any pending signal, release resources, and normalize cancellation errors.
func withSubprocessSignalContext(parent context.Context) (context.Context, func(error) error) {
	if !gracefulSignalsEnabled(parent) || parent.Err() != nil {
		return parent, func(err error) error { return NormalizeCancelErr(parent, err) }
	}
	var watched []os.Signal
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		if !signal.Ignored(sig) {
			watched = append(watched, sig)
		}
	}
	if len(watched) == 0 {
		return parent, func(err error) error { return NormalizeCancelErr(parent, err) }
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, watched...)
	return watchSubprocessSignals(parent, sigCh, func() { signal.Stop(sigCh) })
}

func watchSubprocessSignals(parent context.Context, sigCh chan os.Signal, stopNotify func()) (context.Context, func(error) error) {
	ctx, cancel := context.WithCancelCause(parent)
	stopCh := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		defer stopNotify()
		select {
		case sig := <-sigCh:
			stopNotify()
			cancel(SignalError{Signal: sig})
			logging.Warn("Received signal %s; waiting for in-progress operation to finish cleanly (send signal again to force exit; may leave Terraform state locks behind)", sig)
		case <-stopCh:
		case <-ctx.Done():
		}
	}()

	var once sync.Once
	var normErr error
	return ctx, func(err error) error {
		once.Do(func() {
			stopNotify()
			close(stopCh)
			<-stopped
			select {
			case sig := <-sigCh:
				cancel(SignalError{Signal: sig})
			default:
			}
			normErr = NormalizeCancelErr(ctx, err)
			cancel(nil)
		})
		return normErr
	}
}
