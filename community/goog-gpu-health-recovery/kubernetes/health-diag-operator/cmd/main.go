/*
Copyright 2026 Google LLC.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	accelhealthv1alpha1 "community/goog-gpu-health-recovery/kubernetes/apis/accelhealth/v1alpha1"
	"community/goog-gpu-health-recovery/kubernetes/health-diag-operator/internal/controller"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")

	buildTimestamp = "unknown"
	buildCommit    = "unknown"
	semver         = "unknown"
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(accelhealthv1alpha1.AddToScheme(scheme))
}

func main() {
	var metricsAddr string
	var probeAddr string
	var diagNamespace string
	var passiveSidecarImage string
	var enableLeaderElection bool
	var maxConcurrentReconciles int
	var maxTaintedPercent int

	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metrics endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.StringVar(&diagNamespace, "diagnostic-namespace", controller.DefaultDiagNamespace, "Namespace in which diagnostic DaemonSets are created.")
	flag.StringVar(&passiveSidecarImage, "passive-sidecar-image", "", "Container image injected as the node-agent verdict sidecar in Passive DaemonSets (required).")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false, "Enable leader election for controller manager.")
	flag.IntVar(&maxConcurrentReconciles, "diagnosticjob-max-concurrent-reconciles", 1,
		"Maximum number of DiagnosticJobs to reconcile concurrently.")
	flag.IntVar(&maxTaintedPercent, "max-tainted-node-percent", controller.DefaultMaxTaintedPercent,
		"Circuit breaker for taint quarantine actions: maximum percentage (1-100) of a DiagnosticJob's target nodes "+
			"that may carry the quarantine taint at once; further nodes are only labeled. 100 disables the limit.")

	opts := zap.Options{Development: true}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// Enforce required sidecar image flag before starting the controller manager.
	passiveSidecarImage = strings.TrimSpace(passiveSidecarImage)
	if passiveSidecarImage == "" {
		setupLog.Error(errors.New("--passive-sidecar-image is required"), "missing required flag")
		os.Exit(1)
	}
	if maxTaintedPercent < 1 || maxTaintedPercent > 100 {
		setupLog.Error(fmt.Errorf("--max-tainted-node-percent=%d is outside 1-100", maxTaintedPercent), "invalid flag")
		os.Exit(1)
	}

	setupLog.Info("Initializing health-diag-operator",
		"version", semver,
		"commit", buildCommit,
		"buildTimestamp", buildTimestamp,
		"diagNamespace", diagNamespace,
		"passiveSidecarImage", passiveSidecarImage,
	)

	// Build scoped informer cache options to restrict DaemonSet watches and trim cached Node fields.
	cacheOpts, err := controller.BuildCacheOptions(diagNamespace)
	if err != nil {
		setupLog.Error(err, "unable to build cache options")
		os.Exit(1)
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                        scheme,
		Cache:                         cacheOpts,
		Metrics:                       metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress:        probeAddr,
		LeaderElection:                enableLeaderElection,
		LeaderElectionID:              "health-diag-operator.accelhealth.google.com",
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	// Register the DiagnosticJob controller with the manager.
	if err := (&controller.DiagnosticJobReconciler{
		Client:              mgr.GetClient(),
		Scheme:              mgr.GetScheme(),
		DiagNamespace:       diagNamespace,
		PassiveSidecarImage: passiveSidecarImage,
	}).SetupWithManager(mgr, maxConcurrentReconciles); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "DiagnosticJob")
		os.Exit(1)
	}

	// Register the per-Node quarantine controller with the manager.
	if err := (&controller.NodeQuarantineReconciler{
		Client:            mgr.GetClient(),
		Recorder:          mgr.GetEventRecorderFor("accelhealth-nodequarantine"),
		MaxTaintedPercent: maxTaintedPercent,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "nodequarantine")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("Starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
