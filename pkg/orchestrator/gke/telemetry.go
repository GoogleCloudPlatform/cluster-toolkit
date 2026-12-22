// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package gke

import (
	"fmt"
	"strings"

	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"hpc-toolkit/pkg/orchestrator/k8s"
)

// telemetrySidecarRequested reports whether ML Diagnostics runs as the native collector sidecar on GKE:
// only when the user names a collector image via flag or GCLUSTER_TELEMETRY_IMAGE (otherwise GKE's managed webhook handles it).
func telemetrySidecarRequested(job orchestrator.JobDefinition, getenv func(string) string) bool {
	if !job.MLDiagnosticsEnabled {
		return false
	}
	return strings.TrimSpace(job.MLDiagnosticsImage) != "" || k8s.AmbientTelemetryImage(job, getenv) != ""
}

// telemetrySidecarTrigger names what selected sidecar mode, so a shell-wide GCLUSTER_TELEMETRY_IMAGE that trips the
// TPU-only check on a CPU/GPU job is visible in the error.
func telemetrySidecarTrigger(job orchestrator.JobDefinition) string {
	if strings.TrimSpace(job.MLDiagnosticsImage) != "" {
		return "--ml-diagnostics-image"
	}
	return k8s.TelemetryImageEnvVar
}

// validateTelemetryFlags is the pure (no cluster access) preflight for the ML Diagnostics options on GKE.
func validateTelemetryFlags(job orchestrator.JobDefinition, getenv func(string) string) error {
	if err := k8s.ValidateK8sTelemetryFlags(job); err != nil {
		return err
	}
	if job.MLDiagnosticsEnabled && job.MLDiagnosticsTelemetryPort != 0 && !telemetrySidecarRequested(job, getenv) {
		return fmt.Errorf("--ml-diagnostics-telemetry-port is only supported when injecting the ML Diagnostics collector sidecar; pass --ml-diagnostics-image or set %s (or omit --ml-diagnostics-telemetry-port to use the GKE managed webhook)", k8s.TelemetryImageEnvVar)
	}
	return nil
}

// nonTPUTelemetryHint returns the remediation hint when native sidecar mode is triggered on a non-TPU workload on GKE.
func nonTPUTelemetryHint(job orchestrator.JobDefinition) string {
	if strings.TrimSpace(job.MLDiagnosticsImage) != "" {
		return "omit --ml-diagnostics-image to use the GKE managed webhook (or omit --enable-ml-diagnostics)"
	}
	return fmt.Sprintf("pass --ml-diagnostics-image=\"\" or unset %s to use the GKE managed webhook (or omit --enable-ml-diagnostics)", k8s.TelemetryImageEnvVar)
}

// resolveTelemetryCollector returns the native sidecar image and metrics port for job, or an empty image when
// GKE's managed webhook provides ML Diagnostics.
func resolveTelemetryCollector(job orchestrator.JobDefinition, isTPU bool, getenv func(string) string) (string, int, error) {
	if err := validateTelemetryFlags(job, getenv); err != nil {
		return "", 0, err
	}
	if !telemetrySidecarRequested(job, getenv) {
		return "", 0, nil
	}
	if !isTPU {
		return "", 0, fmt.Errorf("ML Diagnostics collector sidecar injection (selected by %s) is only supported for TPU workloads (got compute-type=%q, machine-type=%q); %s", telemetrySidecarTrigger(job), job.ComputeType, job.MachineType, nonTPUTelemetryHint(job))
	}
	img := strings.TrimSpace(job.MLDiagnosticsImage)
	if img == "" {
		if img = k8s.AmbientTelemetryImage(job, getenv); img != "" {
			logging.Info("Using ML Diagnostics collector image from %s: %s", k8s.TelemetryImageEnvVar, img)
		}
	}
	return img, k8s.EffectiveTelemetryPort(img, job.MLDiagnosticsTelemetryPort), nil
}
