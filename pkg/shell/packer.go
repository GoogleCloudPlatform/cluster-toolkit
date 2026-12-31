/**
 * Copyright 2026 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *      http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package shell

import (
	"bytes"
	"context"
	"errors"
	"hpc-toolkit/pkg/config"
	"io"
	"os"
	"os/exec"
	"runtime"
)

var packerWaitDelay = DefaultTerraformWaitDelay

// ConfigurePacker errors if packer is not in the user PATH
func ConfigurePacker() error {
	_, err := exec.LookPath("packer")
	if err != nil {
		return config.HintError{
			Hint: "must have a copy of packer installed in PATH (obtain at https://packer.io)",
			Err:  err}
	}
	return nil
}

// ExecPackerCmd runs packer in workingDir and streams output when printToScreen is true.
func ExecPackerCmd(ctx context.Context, workingDir string, printToScreen bool, args ...string) error {
	if ctx.Err() != nil {
		return NormalizeCancelErr(ctx, nil)
	}
	sigCtx, finishSig := withSubprocessSignalContext(ctx)
	defer func() { _ = finishSig(nil) }()

	cmd := exec.CommandContext(sigCtx, "packer", args...)
	cmd.Dir = workingDir
	cmd.WaitDelay = packerWaitDelay
	setPackerProcAttr(cmd)
	if runtime.GOOS != "windows" {
		cmd.Cancel = func() error {
			return cmd.Process.Signal(os.Interrupt)
		}
	}

	var outBuf, errBuf bytes.Buffer
	if printToScreen {
		cmd.Stdout = newTimestampWriter(os.Stdout)
		cmd.Stderr = newTimestampWriter(os.Stderr)
	} else {
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
	}

	err := finishSig(cmd.Run())
	if errors.Is(err, context.Canceled) || ctx.Err() != nil {
		return err
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		return nil
	}
	if err != nil {
		if !printToScreen {
			_, _ = io.Copy(os.Stdout, &outBuf)
			_, _ = io.Copy(os.Stderr, &errBuf)
		}
		return err
	}
	return nil
}
