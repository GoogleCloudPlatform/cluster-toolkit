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
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	accelhealthv1alpha1 "community/goog-gpu-health-recovery/kubernetes/apis/accelhealth/v1alpha1"
	"community/goog-gpu-health-recovery/kubernetes/health-diag-operator/internal/sidecar"
)

func main() {
	// 1. Parse CLI flags and validate the required node name, diagnostic name, and kernel boot_id.
	var nodeName string
	var diagnosticName string
	var verdictFile string
	var directiveFile string
	var bootIDFile string
	var pollInterval time.Duration

	flag.StringVar(&nodeName, "node-name", strings.TrimSpace(os.Getenv("NODE_NAME")), "Name of the Kubernetes Node this sidecar runs on (required).")
	flag.StringVar(&diagnosticName, "diagnostic-name", "", "Name of the Diagnostic CR reported in DiagnosticReport.status.results (required).")
	flag.StringVar(&verdictFile, "verdict-file", sidecar.DefaultVerdictFile, "Path to the SummaryReport JSON file in the shared emptyDir.")
	flag.StringVar(&directiveFile, "directive-file", sidecar.DefaultDirectiveFile, "Path to the gpu-health-recovery resume directive env file in the shared emptyDir.")
	flag.StringVar(&bootIDFile, "boot-id-file", sidecar.DefaultBootIDFile, "Path to the kernel boot_id file used for the post-reboot startup gate.")
	flag.DurationVar(&pollInterval, "poll-interval", sidecar.DefaultPollInterval, "Interval for polling the local verdict file.")
	flag.Parse()

	nodeName = strings.TrimSpace(nodeName)
	if nodeName == "" {
		log.Fatalf("--node-name or NODE_NAME environment variable is required")
	}
	diagnosticName = strings.TrimSpace(diagnosticName)
	if diagnosticName == "" {
		log.Fatalf("--diagnostic-name is required")
	}

	bootID, err := sidecar.ReadBootID(bootIDFile)
	if err != nil {
		log.Fatalf("failed to read current boot ID: %v", err)
	}

	// 2. Build a field-selector-scoped cache watching only DiagnosticReport/<nodeName>. The agent also reads
	// its own Node, for the node identity the health check needs; those reads bypass the cache, so the
	// sidecar never lists or watches Nodes.
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(accelhealthv1alpha1.AddToScheme(scheme))

	restCfg := ctrl.GetConfigOrDie()
	reportCache, err := cache.New(restCfg, cache.Options{
		Scheme: scheme,
		ByObject: map[client.Object]cache.ByObject{
			&accelhealthv1alpha1.DiagnosticReport{}: {
				Field: fields.OneTermEqualSelector("metadata.name", nodeName),
			},
		},
	})
	if err != nil {
		log.Fatalf("failed to create DiagnosticReport cache: %v", err)
	}

	k8sClient, err := client.New(restCfg, client.Options{
		Scheme: scheme,
		Cache: &client.CacheOptions{
			Reader:     reportCache,
			DisableFor: []client.Object{&corev1.Node{}},
		},
	})
	if err != nil {
		log.Fatalf("failed to create Kubernetes client: %v", err)
	}

	agent, err := sidecar.NewAgent(sidecar.Config{
		Client:         k8sClient,
		NodeName:       nodeName,
		DiagnosticName: diagnosticName,
		VerdictFile:    verdictFile,
		DirectiveFile:  directiveFile,
		CurrentBootID:  bootID,
		PollInterval:   pollInterval,
	})
	if err != nil {
		log.Fatalf("failed to initialize sidecar agent: %v", err)
	}

	// 3. Start the informer cache and run the sidecar sync loop until termination.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		if err := reportCache.Start(ctx); err != nil {
			log.Fatalf("DiagnosticReport cache failed: %v", err)
		}
	}()
	if !reportCache.WaitForCacheSync(ctx) {
		log.Fatalf("failed to sync DiagnosticReport cache for node %s", nodeName)
	}

	log.Printf("Starting passive node-agent sidecar (node=%s, diagnostic=%s, verdictFile=%s, directiveFile=%s, bootID=%s)",
		nodeName, diagnosticName, verdictFile, directiveFile, bootID)
	if err := agent.Run(ctx); err != nil {
		log.Fatalf("sidecar agent failed: %v", err)
	}
}
