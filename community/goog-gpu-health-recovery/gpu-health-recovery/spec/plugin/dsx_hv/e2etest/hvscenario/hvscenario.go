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

// Package hvscenario defines the files shared by the fake health-validation
// executable and the tests that drive it.
//
// The fake reads its scenario from ScenarioFile in the directory that holds
// the fake executable, so it does not depend on the environment the plugin
// passes to it. It appends one Call per invocation to CallLogFile in the same
// directory.
package hvscenario

const (
	// ScenarioFile is the scenario file name, next to the fake executable.
	ScenarioFile = "scenario.json"
	// CallLogFile holds one JSON-encoded Call per line, next to the fake
	// executable.
	CallLogFile = "calls.jsonl"
	// RunCounterFile counts `run` calls, so the fake knows which attempt it is.
	RunCounterFile = "run_count"
	// GrandchildArg is the first argument the fake passes when it starts a
	// copy of itself as a long-lived grandchild process.
	GrandchildArg = "__fake_hv_grandchild__"
)

// Call kinds.
const (
	KindRun     = "run"
	KindVersion = "version"
	KindOther   = "other"
)

// Scenario says how the fake behaves on each call.
type Scenario struct {
	// Version is the behavior of `version --short`.
	Version Behavior `json:"version"`
	// Attempts is the behavior of the Nth `run` call (attempt N uses
	// Attempts[N-1]). Calls past the end reuse the last entry.
	Attempts []Behavior `json:"attempts"`
}

// Behavior is what the fake does on one call. Steps run in this order:
// IgnoreSIGTERM, Grandchild, record the Call, DelayMs, Stderr, stdout
// (StdoutFile or Stdout, with FloodStderrBytes written concurrently),
// PartialStdout, Hang, Signal, ExitCode.
type Behavior struct {
	// ExitCode is the exit code of the fake.
	ExitCode int `json:"exitCode,omitempty"`
	// StdoutFile is a file (relative to the scenario directory) copied to
	// stdout. It takes precedence over Stdout.
	StdoutFile string `json:"stdoutFile,omitempty"`
	// Stdout is written to stdout as-is.
	Stdout string `json:"stdout,omitempty"`
	// Stderr is written to stderr as-is before stdout.
	Stderr string `json:"stderr,omitempty"`
	// DelayMs is how long to sleep before writing any output.
	DelayMs int `json:"delayMs,omitempty"`
	// Hang makes the fake sleep forever after writing its output.
	Hang bool `json:"hang,omitempty"`
	// Signal makes the fake die by this signal ("SIGSEGV" or "SIGKILL")
	// after writing its output.
	Signal string `json:"signal,omitempty"`
	// PartialStdout writes only the first half of the stdout payload and
	// then dies by SIGKILL.
	PartialStdout bool `json:"partialStdout,omitempty"`
	// IgnoreSIGTERM makes the fake ignore SIGTERM.
	IgnoreSIGTERM bool `json:"ignoreSigterm,omitempty"`
	// Grandchild starts a long-lived child process in the same process
	// group before doing anything else.
	Grandchild bool `json:"grandchild,omitempty"`
	// FloodStderrBytes is written to stderr at the same time as stdout is
	// written, to catch pipe deadlocks in the plugin.
	FloodStderrBytes int `json:"floodStderrBytes,omitempty"`
}

// Call is what the fake records about one invocation.
type Call struct {
	Kind string `json:"kind"`
	// Attempt is the 1-based `run` attempt number (0 for other kinds).
	Attempt int `json:"attempt,omitempty"`
	// Args is os.Args[1:].
	Args []string `json:"args"`
	// Exe is os.Args[0].
	Exe  string `json:"exe"`
	PID  int    `json:"pid"`
	PPID int    `json:"ppid"`
	PGID int    `json:"pgid"`
	// Cwd is the working directory, or an error text if it can't be read.
	Cwd string   `json:"cwd"`
	Env []string `json:"env"`
	// StdinTarget is the readlink of /proc/self/fd/0.
	StdinTarget string `json:"stdinTarget"`
	// ParentStdinTarget is the readlink of /proc/<ppid>/fd/0.
	ParentStdinTarget string `json:"parentStdinTarget"`
	// StdinBytes is how many bytes the fake could read from stdin within a
	// short window.
	StdinBytes int `json:"stdinBytes"`
	// StartUnixNano is when the fake started.
	StartUnixNano int64 `json:"startUnixNano"`
	// GrandchildPID is the PID of the grandchild, if one was started.
	GrandchildPID int `json:"grandchildPid,omitempty"`
}
