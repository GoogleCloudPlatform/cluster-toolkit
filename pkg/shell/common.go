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
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/config"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/modulewriter"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/term"
)

const (
	DefaultLocalCommandTimeout = 15 * time.Second // For local checks: gcloud version, config reads, kubectl --client
	DefaultCloudAPITimeout     = 30 * time.Second // For remote GCP APIs: clusters describe, projects describe
)

// ProposedChanges provides summary and full description of proposed changes
// to cloud infrastructure
type ProposedChanges struct {
	Summary string
	Full    string
}

// CommandResult holds the output and exit code of an executed command.
type CommandResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
	Err      error
}

// Command represents a shell command that can be executed.
type Command struct {
	cmd    *exec.Cmd
	stdin  bytes.Buffer
	stdout bytes.Buffer
	stderr bytes.Buffer
	ctx    context.Context
	cancel context.CancelFunc
}

// NewCommand creates a new Command instance.
func NewCommand(name string, args ...string) *Command {
	cmd := exec.Command(name, args...)
	return &Command{cmd: cmd}
}

// NewCommandWithTimeout creates a new Command instance with a timeout.
func NewCommandWithTimeout(timeout time.Duration, name string, args ...string) *Command {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	cmd := exec.CommandContext(ctx, name, args...)
	// Forcefully close I/O pipes if orphaned child processes keep them open after timeout.
	// This unblocks cmd.Run() reliably on both Windows (TerminateProcess) and Unix (SIGKILL).
	cmd.WaitDelay = 100 * time.Millisecond
	return &Command{cmd: cmd, ctx: ctx, cancel: cancel}
}

// SetInput sets the standard input for the command.
func (c *Command) SetInput(input string) {
	c.stdin.WriteString(input)
	c.cmd.Stdin = &c.stdin
}

// Execute runs the command and returns a CommandResult.
func (c *Command) Execute() CommandResult {
	if c.cancel != nil {
		defer c.cancel()
	}
	c.cmd.Stdout = &c.stdout
	c.cmd.Stderr = &c.stderr

	err := c.cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		// The process exited successfully; only a child kept stdout/stderr open.
		err = nil
	} else if err != nil && c.ctx != nil && c.ctx.Err() == context.DeadlineExceeded {
		err = context.DeadlineExceeded
	}
	result := CommandResult{
		Stdout: c.stdout.String(),
		Stderr: c.stderr.String(),
		Err:    err,
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			result.ExitCode = 124
		} else if exitError, ok := err.(*exec.ExitError); ok {
			result.ExitCode = exitError.ExitCode()
		} else {
			result.ExitCode = -1
		}
	} else {
		result.ExitCode = 0
	}
	return result
}

// ExecuteCommand executes a shell command and returns its output and exit code.
// It takes the command name as the first argument, followed by its arguments.
var ExecuteCommand = func(name string, args ...string) CommandResult {
	cmd := NewCommand(name, args...)
	return cmd.Execute()
}

// RandomString generates a random string of a given length.
func RandomString(length int) (string, error) {
	b := make([]byte, (length+1)/2)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("failed to generate random string: %w", err)
	}
	return fmt.Sprintf("%x", b)[:length], nil
}

// ValidateDeploymentDirectory ensures that the deployment directory structure
// appears valid given a mapping of group names to module kinds
// TODO: verify kind fully by auto-detecting type from group directory
func ValidateDeploymentDirectory(groups []config.Group, deploymentRoot string) error {
	for _, group := range groups {
		groupPath, err := modulewriter.GroupDir(deploymentRoot, group.Name)
		if err != nil {
			return fmt.Errorf("improper deployment: %w", err)
		}
		if isDir, _ := DirInfo(groupPath); !isDir {
			return fmt.Errorf("improper deployment: %s is not a directory for group %s", groupPath, group.Name)
		}
	}
	return nil
}

func intersectMapKeys[K comparable, T any](s []K, m map[K]T) map[K]T {
	intersection := make(map[K]T)
	for _, e := range s {
		if val, ok := m[e]; ok {
			intersection[e] = val
		}
	}
	return intersection
}

func mergeMapsWithoutLoss[K comparable, V any](to map[K]V, from map[K]V) error {
	for k, v := range from {
		if _, ok := to[k]; ok {
			return fmt.Errorf("duplicate key %v", k)
		}
		to[k] = v
	}
	return nil
}

// DirInfo reports if path is a directory and new files can be written in it
func DirInfo(path string) (isDir bool, isWritable bool) {
	p, err := os.Stat(path)
	if err != nil {
		return false, false
	}

	isDir = p.Mode().IsDir()
	isWritable = isDir && isDirWritable(path)

	return isDir, isWritable
}

// CheckWritableDir errors unless path is a directory we can write to
func CheckWritableDir(path string) error {
	if path == "" {
		return nil
	}
	if isDir, isWritable := DirInfo(path); !isDir || !isWritable {
		return fmt.Errorf("%s must be a writable directory", path)
	}
	return nil
}

// ApplyChangesChoice prompts the user to decide whether they want to approve
// changes to cloud configuration, to stop execution of gcluster entirely, or to
// skip making the proposed changes and continue execution (in deploy command)
// only if the user responds with "y" or "yes" (case-insensitive)
func ApplyChangesChoice(c ProposedChanges) bool {
	logging.Info("Summary of proposed changes: %s", strings.TrimSpace(c.Summary))
	reader := bufio.NewReader(os.Stdin)

	for {
		fmt.Print(`(D)isplay full proposed changes,
(A)pply proposed changes,
(S)top and exit,
(C)ontinue without applying
Please select an option [d,a,s,c]: `)

		in, err := reader.ReadString('\n')
		if err != nil {
			logging.Fatal("%v", err)
		}

		switch strings.ToLower(strings.TrimSpace(in)) {
		case "a":
			return true
		case "c":
			return false
		case "d":
			fmt.Println(c.Full)
		case "s":
			logging.ExitWithCode(0, "user chose to stop execution of gcluster rather than make proposed changes to infrastructure")
		}
	}
}

// IsInteractive reports whether both standard input and standard output are connected to an interactive terminal (TTY).
// Requiring stdout to be a TTY avoids hanging when prompts are hidden in a pipe or command substitution.
// It is a package variable so tests can override interactivity deterministically.
var IsInteractive = func() bool {
	return isInteractiveWith(int(os.Stdin.Fd()), int(os.Stdout.Fd()), term.IsTerminal)
}

func isInteractiveWith(inFd, outFd int, isTTY func(int) bool) bool {
	return isTTY(inFd) && isTTY(outFd)
}

// PromptLine prints prompt and reads one trimmed line from standard input.
// It returns (line, true) when input was read, or ("", false) on EOF without input or read error.
var PromptLine = func(prompt string) (string, bool) {
	return promptLine(os.Stdin, prompt)
}

func promptLine(in io.Reader, prompt string) (string, bool) {
	fmt.Print(prompt)
	line, err := readLine(in)
	trimmed := strings.TrimSpace(strings.TrimPrefix(line, "\uFEFF"))
	if err != nil {
		if !errors.Is(err, io.EOF) {
			fmt.Println()
			logging.Warn("Could not read standard input (%v); aborting prompt.", err)
			return "", false
		}
		if trimmed == "" {
			fmt.Println()
			logging.Warn("No answer on standard input (it is closed or ended); aborting prompt.")
			return "", false
		}
	}
	return trimmed, true
}

// PromptYesNo prompts the user with a yes/no question and reads one line from standard input.
// It returns true for 'y', 'yes' or an empty line (Enter) and false for 'n' or 'no'. It also
// returns false, without exiting, if standard input ends or fails before a valid answer.
var PromptYesNo = func(prompt string) bool {
	return promptYesNo(os.Stdin, prompt)
}

// PromptYesNoDefaultNo prompts the user with a yes/no question defaulting to 'no' ([y/N]).
// It returns true only for 'y' or 'yes', and false for 'n', 'no', an empty line (Enter),
// or if standard input ends or fails before a valid answer.
var PromptYesNoDefaultNo = func(prompt string) bool {
	return promptYesNoDefaultNo(os.Stdin, prompt)
}

func promptYesNo(in io.Reader, prompt string) bool {
	return promptYesNoWithDefault(in, os.Stdout, prompt, true)
}

func promptYesNoDefaultNo(in io.Reader, prompt string) bool {
	return promptYesNoWithDefault(in, os.Stdout, prompt, false)
}

func promptYesNoWithDefault(in io.Reader, out io.Writer, prompt string, defaultYes bool) bool {
	suffix := "[Y/n]"
	hint := "Invalid input. Please enter 'Y' or 'n'."
	if !defaultYes {
		suffix = "[y/N]"
		hint = "Invalid input. Please enter 'y' or 'N'."
	}
	for {
		_, _ = fmt.Fprintf(out, "%s %s: ", prompt, suffix)
		line, err := readLine(in)
		if err != nil && !errors.Is(err, io.EOF) {
			_, _ = fmt.Fprintln(out)
			logging.Warn("Could not read standard input (%v); answering 'no'.", err)
			return false
		}
		// Windows PowerShell can prepend a UTF-8 byte-order mark, which TrimSpace keeps.
		switch strings.ToLower(strings.TrimSpace(strings.TrimPrefix(line, "\uFEFF"))) {
		case "y", "yes":
			return true
		case "n", "no":
			return false
		case "":
			if err == nil {
				return defaultYes
			}
		}
		if err != nil {
			_, _ = fmt.Fprintln(out)
			logging.Warn("No answer on standard input (it is closed or ended); answering 'no'.")
			return false
		}
		_, _ = fmt.Fprintln(out, hint)
	}
}

// readLine reads from r up to and including the next '\n' and returns the line without it.
// It reads one byte at a time so input after the line stays unread for later prompts. The
// error is nil only if a '\n' was read.
func readLine(r io.Reader) (string, error) {
	var line []byte
	b := make([]byte, 1)
	for i := 0; i < 100; {
		n, err := r.Read(b)
		if n == 1 {
			i = 0 // reset retry counter on successful read
			if b[0] == '\n' {
				return string(line), nil
			}
			line = append(line, b[0])
		}
		if err != nil {
			return string(line), err
		}
		if n == 0 {
			i++
		}
	}
	return string(line), io.ErrNoProgress
}

// regionSubpattern matches a GCP region: two or more dash-separated letter segments,
// the last of which ends in digits: us-central1, northamerica-northeast1, or sovereign
// regions such as u-france-east1. At least one hyphen is required so single-segment
// tokens such as predefined dual-regions (nam4) or machine families (n2, e2) never match.
const regionSubpattern = `[a-z]+(?:-[a-z]+)+[0-9]+`

// regionPattern matches a GCP region.
var regionPattern = regexp.MustCompile(`(?i)^` + regionSubpattern + `$`)

// zonePattern matches a GCP zone and captures its region.
//
// A zone is a region plus a dash and a suffix that starts and ends with a letter:
// "a" in us-central1-a, or "ai1a" in AI zones such as us-central1-ai1a.
// Because a region always ends in a digit and a zone suffix always ends in a letter,
// regions never match this pattern.
var zonePattern = regexp.MustCompile(`(?i)^(` + regionSubpattern + `)-[a-z](?:[a-z0-9]*[a-z])?$`)

// ExtractRegion extracts the region from a location (region or zone). Zones are
// mapped to their region; any other input (including regions) is returned unchanged.
func ExtractRegion(location string) string {
	if m := zonePattern.FindStringSubmatch(location); m != nil {
		return m[1]
	}
	return location
}

// IsZone reports whether location is a GCP zone rather than a region.
func IsZone(location string) bool {
	return zonePattern.MatchString(location)
}

// IsRegion reports whether location is a GCP region (not a zone, multi-region, or
// predefined dual-region).
func IsRegion(location string) bool {
	return regionPattern.MatchString(location)
}

// ExecuteCommandWithTimeout executes a shell command but forcibly kills the
// process if it does not complete within the provided timeout duration.
var ExecuteCommandWithTimeout = func(timeout time.Duration, name string, args ...string) CommandResult {
	return NewCommandWithTimeout(timeout, name, args...).Execute()
}

// HandleExecError checks if a CommandResult failed due to a timeout or failed to start.
func HandleExecError(result CommandResult, cmdName string, timeoutMsg string) error {
	if result.Err != nil {
		if errors.Is(result.Err, context.DeadlineExceeded) {
			return fmt.Errorf("%s: %w", timeoutMsg, result.Err)
		}
		if result.ExitCode == -1 {
			return fmt.Errorf("failed to execute %s: %w", cmdName, result.Err)
		}
	}
	return nil
}

const maxSanitizedErrorBytes = 4096

var (
	authBearerHeaderPattern = regexp.MustCompile(`(?i)(authorization\s*:\s*bearer\s+)\S+`)
	bearerTokenPattern      = regexp.MustCompile(`(?i)(\bbearer\s+)[A-Za-z0-9._~+/=-]{16,}`)
)

// RedactErrorText redacts Bearer tokens without truncating so callers that classify
// subprocess stderr never lose trailing error markers.
func RedactErrorText(s string) string {
	s = authBearerHeaderPattern.ReplaceAllString(s, "${1}[REDACTED]")
	return bearerTokenPattern.ReplaceAllString(s, "${1}[REDACTED]")
}

// SanitizeErrorText redacts Bearer tokens and caps overly long error text so displayed
// subprocess stderr or HTTP error bodies do not leak credentials or flood CLI output.
func SanitizeErrorText(s string) string {
	s = RedactErrorText(s)
	if len(s) <= maxSanitizedErrorBytes {
		return s
	}
	cut := maxSanitizedErrorBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "... (truncated)"
}

// CmdErrorText returns the most informative failure text from a subprocess result,
// preferring stderr over execution error and falling back to the exit code.
func CmdErrorText(res CommandResult) string {
	if strings.TrimSpace(res.Stderr) != "" {
		return RedactErrorText(res.Stderr)
	}
	if res.Err != nil {
		return RedactErrorText(res.Err.Error())
	}
	return fmt.Sprintf("exit code %d", res.ExitCode)
}
