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

//go:build !unix

package shell

import "context"

// withSubprocessSignalContext is a no-op on non-Unix systems (such as Windows),
// where exec.CommandContext cancellation immediately terminates child processes
// instead of sending a catchable interrupt signal.
func withSubprocessSignalContext(parent context.Context) (context.Context, func(error) error) {
	return parent, func(err error) error { return NormalizeCancelErr(parent, err) }
}
