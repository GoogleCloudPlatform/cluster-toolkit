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
DSX_HV_VERSION ?= v0.4.0
DSX_HV_REF ?= $(DSX_HV_VERSION)
DSX_HV_COMMIT ?= d2356c296b14ed36aadbc6336d87a7ed83d38a03
DSX_HV_BIN := health-validation

ENGINE_BIN := gpu-health-recovery
PLUGIN_BINS := \
	dsx-hv-plugin \
	gce-emergent-maintenance-plugin \
	gce-report-faulty-plugin \
	hold-node-plugin \
	linux-os-reboot-plugin

.PHONY: all build build-dsx-hv build-all test vet install install-dsx-hv install-all upgrade clean FORCE

all: build

build: $(BUILD_DIR)/$(ENGINE_BIN) $(addprefix $(BUILD_DIR)/plugins/,$(PLUGIN_BINS))

build-all: build build-dsx-hv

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
	build_date=$$(date -u +%Y-%m-%dT%H:%M:%SZ); \
	version_pkg=github.com/dsx-ai-factory/health-validation/internal/version; \
	ldflags="-X $$version_pkg.version=$(DSX_HV_VERSION) -X $$version_pkg.commit=$$got -X $$version_pkg.date=$$build_date"; \
	cd "$$tmpdir" && CGO_ENABLED=1 $(GO) build $(GOFLAGS) -ldflags="$$ldflags" -o "$$out" ./toolkit/cmd/health-validation

vet:
	$(GO) vet ./...

test:
	$(GO) test ./...

# Shared shell helpers for install, install-dsx-hv, and install-all.
define INSTALL_HELPERS
check_plugin_config_drift() { \
	mode="$$1"; \
	cfg="$(DESTDIR)$(PLUGIN_DIR)/dsx-hv-plugin.config.json"; \
	[ -f "$$cfg" ] || return 0; \
	configured=$$(tr '\n\r\t' '   ' < "$$cfg" | sed -n 's/.*"health_validation_path"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p'); \
	if [ -n "$$configured" ] && [ "$$configured" != "$(HEALTH_VALIDATION_PATH)" ]; then \
		if [ "$$mode" = "fail" ]; then \
			echo "Error: $$cfg points to $$configured, but HEALTH_VALIDATION_PATH is $(HEALTH_VALIDATION_PATH). Pass HEALTH_VALIDATION_PATH=$$configured or edit $$cfg before running install-all." >&2; \
			return 1; \
		fi; \
		echo "Warning: $$cfg points to $$configured, but HEALTH_VALIDATION_PATH is $(HEALTH_VALIDATION_PATH). Edit $$cfg if dsx-hv-plugin should use $(HEALTH_VALIDATION_PATH)." >&2; \
	fi; \
}; \
warn_open_journey() { \
	if [ -z "$(DESTDIR)" ] && [ -d "$(STATE_DIR)/journey" ]; then \
		echo "Warning: an open recovery journey exists in $(STATE_DIR)/journey; upgrading does not pause or migrate open journeys. If --resume-after-recovery fails after a check rename, run 'sudo gpu-health-recovery run' to start a fresh journey." >&2; \
	fi; \
}; \
check_core_sources() { \
	if [ ! -x "$(BUILD_DIR)/$(ENGINE_BIN)" ] || [ ! -r "$(BUILD_DIR)/$(ENGINE_BIN)" ]; then \
		echo "Missing built binary $(BUILD_DIR)/$(ENGINE_BIN); run 'make build' (or 'make build-all') first." >&2; \
		return 1; \
	fi; \
	for bin in $(PLUGIN_BINS); do \
		if [ ! -x "$(BUILD_DIR)/plugins/$$bin" ] || [ ! -r "$(BUILD_DIR)/plugins/$$bin" ]; then \
			echo "Missing built binary $(BUILD_DIR)/plugins/$$bin; run 'make build' (or 'make build-all') first." >&2; \
			return 1; \
		fi; \
	done; \
	for src in spec/config/health_recovery_spec.yaml engine/cmd/gpu_health_recovery/cloud_config.json spec/plugin/dsx_hv/dsx-hv-plugin.health-validation.yaml; do \
		if [ ! -f "$$src" ] || [ ! -r "$$src" ]; then \
			echo "Missing or unreadable source file $$src." >&2; \
			return 1; \
		fi; \
	done; \
}; \
check_dsx_hv_sources() { \
	if [ ! -x "$(BUILD_DIR)/$(DSX_HV_BIN)" ] || [ ! -r "$(BUILD_DIR)/$(DSX_HV_BIN)" ]; then \
		echo "Missing built binary $(BUILD_DIR)/$(DSX_HV_BIN); run 'make build-dsx-hv' (or 'make build-all') first." >&2; \
		return 1; \
	fi; \
}; \
backup_spec_if_changed() { \
	spec_src="spec/config/health_recovery_spec.yaml"; \
	spec_dst="$(DESTDIR)$(CONFIG_DIR)/health_recovery_spec.yaml"; \
	if [ -f "$$spec_dst" ] && ! cmp -s "$$spec_src" "$$spec_dst"; then \
		spec_bak="$$spec_dst.bak.$$(date -u +%Y%m%dT%H%M%SZ)"; \
		cp -p "$$spec_dst" "$$spec_bak"; \
		echo "Backed up existing $$spec_dst to $$spec_bak; compare with: diff -u $$spec_bak $$spec_dst" >&2; \
	fi; \
}; \
install_core() { \
	install -d -m 0755 "$(DESTDIR)$(BIN_DIR)"; \
	install -d -m 0755 "$(DESTDIR)$(PLUGIN_DIR)"; \
	install -d -m 0755 "$(DESTDIR)$(CONFIG_DIR)"; \
	install -d -m 0700 "$(DESTDIR)$(STATE_DIR)"; \
	install -d -m 0700 "$(DESTDIR)$(LOG_DIR)"; \
	install -m 0755 "$(BUILD_DIR)/$(ENGINE_BIN)" "$(DESTDIR)$(BIN_DIR)/$(ENGINE_BIN)"; \
	for bin in $(PLUGIN_BINS); do \
		install -m 0755 "$(BUILD_DIR)/plugins/$$bin" "$(DESTDIR)$(PLUGIN_DIR)/$$bin"; \
	done; \
	backup_spec_if_changed; \
	install -m 0644 spec/config/health_recovery_spec.yaml "$(DESTDIR)$(CONFIG_DIR)/health_recovery_spec.yaml"; \
	install -m 0644 engine/cmd/gpu_health_recovery/cloud_config.json "$(DESTDIR)$(CONFIG_DIR)/cloud_config.json"; \
	install -m 0644 spec/plugin/dsx_hv/dsx-hv-plugin.health-validation.yaml "$(DESTDIR)$(PLUGIN_DIR)/dsx-hv-plugin.health-validation.yaml"; \
	cfg="$(DESTDIR)$(PLUGIN_DIR)/dsx-hv-plugin.config.json"; \
	if [ ! -e "$$cfg" ] && [ ! -L "$$cfg" ]; then \
		printf '{"health_validation_path": "%s"}\n' "$(HEALTH_VALIDATION_PATH)" > "$$cfg"; \
		chmod 0644 "$$cfg"; \
	fi; \
}; \
install_dsx_hv() { \
	hv_dir=$$(dirname "$(DESTDIR)$(HEALTH_VALIDATION_PATH)"); \
	[ -d "$$hv_dir" ] || install -d -m 0755 "$$hv_dir"; \
	install -m 0755 "$(BUILD_DIR)/$(DSX_HV_BIN)" "$(DESTDIR)$(HEALTH_VALIDATION_PATH)"; \
}
endef

# Install previously built gpu-health-recovery and plugins; run 'make build'
# first (as a non-root user when invoking 'sudo make install'). Excludes
# health-validation so container builds and upstream health-validation installs
# work without network or cgo. Existing differing health_recovery_spec.yaml
# files are backed up before replacement; cloud_config.json and
# dsx-hv-plugin.health-validation.yaml are Google-managed and always updated.
install:
	@set -e; \
	$(INSTALL_HELPERS); \
	check_core_sources; \
	install_core; \
	check_plugin_config_drift warn; \
	warn_open_journey

# Opt-in: install the previously built health-validation binary to
# HEALTH_VALIDATION_PATH; run 'make build-dsx-hv' first (as a non-root user when
# invoking 'sudo make install-dsx-hv').
install-dsx-hv:
	@set -e; \
	$(INSTALL_HELPERS); \
	check_dsx_hv_sources; \
	install_dsx_hv; \
	check_plugin_config_drift warn; \
	warn_open_journey

# Lockstep host install/upgrade of gpu-health-recovery, plugins, spec, configs,
# and health-validation; run 'make build-all' first (as a non-root user when
# invoking 'sudo make install-all'). Fails before mutating files if an existing
# dsx-hv-plugin.config.json points to a different path than
# HEALTH_VALIDATION_PATH.
install-all:
	@set -e; \
	$(INSTALL_HELPERS); \
	check_core_sources; \
	check_dsx_hv_sources; \
	check_plugin_config_drift fail; \
	install_core; \
	install_dsx_hv; \
	warn_open_journey

# Alias for install-all; safe for both fresh installs and lockstep upgrades.
upgrade: install-all

clean:
	rm -rf "$(BUILD_DIR)"
