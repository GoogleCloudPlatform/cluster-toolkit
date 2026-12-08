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
	"fmt"
	"hpc-toolkit/pkg/logging"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
)

// notifySignalContext cancels the returned context on the first SIGINT or SIGTERM
// and restores default signal handling so a second signal forces exit.
func notifySignalContext(parent context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		defer signal.Stop(sigCh)
		select {
		case sig := <-sigCh:
			signal.Stop(sigCh)
			logging.Warn("Received %s signal; waiting for in-progress operation to finish cleanly (send signal again to force exit; may leave Terraform state locks behind)", sig)
			cancel(fmt.Errorf("received signal %s", sig))
		case <-ctx.Done():
		}
	}()

	return ctx, func() {
		cancel(nil)
		<-stopped
	}
}

// withSignalCommandContext sets a signal-canceled context on cmd.
// Call the returned cleanup function to stop signal handling and restore cmd's context.
func withSignalCommandContext(cmd *cobra.Command) (context.Context, func()) {
	origCtx := cmd.Context()
	runCtx, stopSignals := notifySignalContext(commandContext(cmd))
	cmd.SetContext(runCtx)
	return runCtx, func() {
		stopSignals()
		cmd.SetContext(origCtx)
	}
}
