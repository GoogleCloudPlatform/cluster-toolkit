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
	"syscall"
)

// withSubprocessSignalContext intercepts non-ignored SIGINT/SIGTERM for the
// duration of a Terraform or Packer subprocess when WithGracefulSignals is set.
// Default signal handling is restored on the first signal so a second signal
// forces immediate exit.
func withSubprocessSignalContext(parent context.Context) (context.Context, func()) {
	if !gracefulSignalsEnabled(parent) || parent.Err() != nil {
		return parent, func() {}
	}
	var watched []os.Signal
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		if !signal.Ignored(sig) {
			watched = append(watched, sig)
		}
	}
	if len(watched) == 0 {
		return parent, func() {}
	}

	ctx, cancel := context.WithCancelCause(parent)
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, watched...)

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		defer signal.Stop(sigCh)
		select {
		case sig := <-sigCh:
			signal.Stop(sigCh)
			logging.Warn("Received signal %s; waiting for in-progress operation to finish cleanly (send signal again to force exit; may leave Terraform state locks behind)", sig)
			cancel(SignalError{Signal: sig})
		case <-ctx.Done():
		}
	}()

	return ctx, func() {
		cancel(nil)
		<-stopped
	}
}
