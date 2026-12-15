//go:build windows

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

package gke

import (
	"cmp"
	"os"
	"os/exec"
	"strings"
	"syscall"
)

func localShellCommand(command string) *exec.Cmd {
	if bashPath, err := exec.LookPath("bash"); err == nil && !isWindowsSystemBash(bashPath, os.Getenv("SystemRoot"), os.Getenv("WINDIR")) {
		return exec.Command(bashPath, "-c", command)
	}
	comspec := cmp.Or(strings.TrimSpace(os.Getenv("COMSPEC")), "cmd.exe")
	cmd := exec.Command(comspec)
	// cmd.exe /C does not unescape Go's syscall.EscapeArg \" sequences; pass the raw command with /S /C "...".
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine: syscall.EscapeArg(comspec) + ` /S /C "` + command + `"`,
	}
	return cmd
}

func terminateLocalProcess(proc *os.Process, _ os.Signal) {
	_ = proc.Kill()
}
