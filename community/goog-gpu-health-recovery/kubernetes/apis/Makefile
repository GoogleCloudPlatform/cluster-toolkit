# Makefile for apis

SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

CONTROLLER_TOOLS_VERSION ?= v0.18.0
CONTROLLER_GEN = go run sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_TOOLS_VERSION)

.PHONY: all
all: generate manifests

.PHONY: generate
generate: ## Generate DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./accelhealth/..."

.PHONY: manifests
manifests: ## Generate CRD manifests via controller-gen.
	$(CONTROLLER_GEN) crd:maxDescLen=0 paths="./accelhealth/..." output:crd:artifacts:config=config/crd/bases
