# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

GO ?= go
CGO_ENABLED ?= 0
GOFLAGS ?=
BUILD_DIR ?= bin

DESTDIR ?=
BIN_DIR ?= /usr/local/bin
PLUGIN_DIR ?= /usr/lib/gpu-health-recovery/plugins
CONFIG_DIR ?= /etc/gpu-health-recovery
STATE_DIR ?= /var/lib/gpu-health-recovery
LOG_DIR ?= /var/log/gpu-health-recovery
HEALTH_VALIDATION_PATH ?= /usr/local/bin/health-validation

DSX_HV_REPO ?= https://github.com/dsx-ai-factory/health-validation.git
DSX_HV_VERSION ?= v0.3.3
DSX_HV_REF ?= toolkit/$(DSX_HV_VERSION)
DSX_HV_COMMIT ?= c956a46cc473db2f34a2a66430151ca79e989ebf
DSX_HV_BIN := health-validation

ENGINE_BIN := gpu-health-recovery
PLUGIN_BINS := \
	dsx-hv-plugin \
	gce-emergent-maintenance-plugin \
	gce-report-faulty-plugin \
	hold-node-plugin \
	linux-os-reboot-plugin

.PHONY: all build build-dsx-hv test vet install install-dsx-hv clean FORCE

all: build

build: $(BUILD_DIR)/$(ENGINE_BIN) $(addprefix $(BUILD_DIR)/plugins/,$(PLUGIN_BINS))

$(BUILD_DIR)/$(ENGINE_BIN): FORCE
	@mkdir -p "$(BUILD_DIR)"
	CGO_ENABLED=$(CGO_ENABLED) $(GO) build $(GOFLAGS) -o "$@" ./engine/cmd/gpu_health_recovery

$(BUILD_DIR)/plugins/dsx-hv-plugin: FORCE
	@mkdir -p "$(BUILD_DIR)/plugins"
	CGO_ENABLED=$(CGO_ENABLED) $(GO) build $(GOFLAGS) -o "$@" ./spec/plugin/dsx_hv/cmd/dsx_hv

$(BUILD_DIR)/plugins/gce-emergent-maintenance-plugin: FORCE
	@mkdir -p "$(BUILD_DIR)/plugins"
	CGO_ENABLED=$(CGO_ENABLED) $(GO) build $(GOFLAGS) -o "$@" ./spec/plugin/gce_emergent_maintenance/cmd/gce_emergent_maintenance

$(BUILD_DIR)/plugins/gce-report-faulty-plugin: FORCE
	@mkdir -p "$(BUILD_DIR)/plugins"
	CGO_ENABLED=$(CGO_ENABLED) $(GO) build $(GOFLAGS) -o "$@" ./spec/plugin/gce_report_faulty/cmd/gce_report_faulty

$(BUILD_DIR)/plugins/hold-node-plugin: FORCE
	@mkdir -p "$(BUILD_DIR)/plugins"
	CGO_ENABLED=$(CGO_ENABLED) $(GO) build $(GOFLAGS) -o "$@" ./spec/plugin/hold_node/cmd/hold_node

$(BUILD_DIR)/plugins/linux-os-reboot-plugin: FORCE
	@mkdir -p "$(BUILD_DIR)/plugins"
	CGO_ENABLED=$(CGO_ENABLED) $(GO) build $(GOFLAGS) -o "$@" ./spec/plugin/linux_os_reboot/cmd/linux_os_reboot

# Opt-in: clone and build NVIDIA health-validation
# (dsx-ai-factory/health-validation) from source at the pinned commit. Requires
# git, gcc (CGO_ENABLED=1 for NVML), and network access; not part of 'build' or
# 'install'.
build-dsx-hv:
	@mkdir -p "$(BUILD_DIR)"
	set -e; \
	case "$(BUILD_DIR)" in \
		/*) out="$(BUILD_DIR)/$(DSX_HV_BIN)" ;; \
		*) out="$$(pwd)/$(BUILD_DIR)/$(DSX_HV_BIN)" ;; \
	esac; \
	tmpdir=$$(mktemp -d); \
	trap 'rm -rf "$$tmpdir"' EXIT; \
	git clone --depth 1 --branch "$(DSX_HV_REF)" -- "$(DSX_HV_REPO)" "$$tmpdir"; \
	got=$$(git -C "$$tmpdir" rev-parse HEAD); \
	if [ -n "$(DSX_HV_COMMIT)" ] && [ "$$got" != "$(DSX_HV_COMMIT)" ]; then \
		echo "Unexpected $(DSX_HV_REF) commit: got $$got, want $(DSX_HV_COMMIT)" >&2; \
		exit 1; \
	fi; \
	short_commit=$$(git -C "$$tmpdir" rev-parse --short=7 HEAD); \
	build_date=$$(date -u +%Y-%m-%dT%H:%M:%SZ); \
	ldflags="-X github.com/dsx-ai-factory/health-validation/catalog/version.version=$(DSX_HV_VERSION) -X github.com/dsx-ai-factory/health-validation/toolkit/internal/version.version=$(DSX_HV_VERSION) -X github.com/dsx-ai-factory/health-validation/toolkit/internal/version.commit=$$short_commit -X github.com/dsx-ai-factory/health-validation/toolkit/internal/version.date=$$build_date"; \
	cd "$$tmpdir/toolkit" && CGO_ENABLED=1 $(GO) build $(GOFLAGS) -ldflags="$$ldflags" -o "$$out" ./cmd/health-validation

vet:
	$(GO) vet ./...

test:
	$(GO) test ./...

# Install previously built binaries; run 'make build' first (as a non-root user
# when invoking 'sudo make install'). Like health_recovery_spec.yaml,
# cloud_config.json is overwritten on every install; unlike the spec, it is
# Google-managed and not meant for hand edits.
install:
	@if [ ! -x "$(BUILD_DIR)/$(ENGINE_BIN)" ]; then \
		echo "Missing built binary $(BUILD_DIR)/$(ENGINE_BIN); run 'make build' first." >&2; \
		exit 1; \
	fi
	@set -e; for bin in $(PLUGIN_BINS); do \
		if [ ! -x "$(BUILD_DIR)/plugins/$$bin" ]; then \
			echo "Missing built binary $(BUILD_DIR)/plugins/$$bin; run 'make build' first." >&2; \
			exit 1; \
		fi; \
	done
	install -d -m 0755 "$(DESTDIR)$(BIN_DIR)"
	install -d -m 0755 "$(DESTDIR)$(PLUGIN_DIR)"
	install -d -m 0755 "$(DESTDIR)$(CONFIG_DIR)"
	install -d -m 0700 "$(DESTDIR)$(STATE_DIR)"
	install -d -m 0700 "$(DESTDIR)$(LOG_DIR)"
	install -m 0755 "$(BUILD_DIR)/$(ENGINE_BIN)" "$(DESTDIR)$(BIN_DIR)/$(ENGINE_BIN)"
	set -e; for bin in $(PLUGIN_BINS); do \
		install -m 0755 "$(BUILD_DIR)/plugins/$$bin" "$(DESTDIR)$(PLUGIN_DIR)/$$bin"; \
	done
	install -m 0644 spec/config/health_recovery_spec.yaml "$(DESTDIR)$(CONFIG_DIR)/health_recovery_spec.yaml"
	install -m 0644 engine/cmd/gpu_health_recovery/cloud_config.json "$(DESTDIR)$(CONFIG_DIR)/cloud_config.json"
	if [ ! -e "$(DESTDIR)$(PLUGIN_DIR)/dsx-hv-plugin.config.json" ] && [ ! -L "$(DESTDIR)$(PLUGIN_DIR)/dsx-hv-plugin.config.json" ]; then \
		printf '{"health_validation_path": "%s"}\n' "$(HEALTH_VALIDATION_PATH)" > "$(DESTDIR)$(PLUGIN_DIR)/dsx-hv-plugin.config.json"; \
		chmod 0644 "$(DESTDIR)$(PLUGIN_DIR)/dsx-hv-plugin.config.json"; \
	fi

# Opt-in: install the previously built health-validation binary to
# HEALTH_VALIDATION_PATH; run 'make build-dsx-hv' first (as a non-root user when
# invoking 'sudo make install-dsx-hv').
install-dsx-hv:
	@if [ ! -x "$(BUILD_DIR)/$(DSX_HV_BIN)" ]; then \
		echo "Missing built binary $(BUILD_DIR)/$(DSX_HV_BIN); run 'make build-dsx-hv' first." >&2; \
		exit 1; \
	fi
	install -d -m 0755 "$$(dirname "$(DESTDIR)$(HEALTH_VALIDATION_PATH)")"
	install -m 0755 "$(BUILD_DIR)/$(DSX_HV_BIN)" "$(DESTDIR)$(HEALTH_VALIDATION_PATH)"

clean:
	rm -rf "$(BUILD_DIR)"
