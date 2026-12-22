# Copyright 2026 Google LLC.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Image of the passive GPU health check for GKE A4X (GB200) and A4X Max (GB300) nodes: GCE's
# gpu-health-recovery (engine, plugins and spec) with NVIDIA health-validation.
#
# Build contexts (see README.md):
#   .     this directory
#   ghr   the gpu-health-recovery source tree as a Go module (go.mod, engine/, spec/)
#
# Every RUN step is in a stage that runs on the build platform, and the final stage only copies files, so
# a linux/arm64 image builds on an amd64 machine without emulation.

ARG GO_IMAGE=google-go.pkg.dev/golang:1.27.4@sha256:9ca562ec61672333bbf60fdccc6af039ff9aae1eeffecfc5402954674daadc5e
ARG BASE_IMAGE=mirror.gcr.io/library/ubuntu:24.04@sha256:562111b88caa79c71391c0c4d3c2114a7d5c35915c20561fd893cb1e07929e6b

# NVIDIA health-validation release tag toolkit/${NVHV_VERSION} and its full commit SHA. Defaults pin
# toolkit/v0.3.3, which includes the journalctl --grep fix (#154) and Apache-2.0 licensing, and can
# still be overridden via --build-arg.
ARG NVHV_VERSION=v0.3.3
ARG NVHV_COMMIT=c956a46cc473db2f34a2a66430151ca79e989ebf

FROM --platform=${BUILDPLATFORM} ${GO_IMAGE} AS go

# 1. gpu-health-recovery, its plugins, its spec and the dsx-hv-plugin config, built and installed with
#    the tool's own Makefile, as in the Install section of its README, into /out. The plugin file names
#    are the names health_recovery_spec.yaml refers to them by.
FROM go AS ghr-builder
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY --from=ghr . .
RUN set -eux; \
    GOOS="${TARGETOS:-linux}" GOARCH="${TARGETARCH}" make build GOFLAGS=-trimpath; \
    make install DESTDIR=/out

# 2. NVIDIA health-validation. It uses cgo for the NVML bindings, so it is built on the distribution of
#    the final image, so that the C library matches, with a cross compiler when the target is not the
#    build platform.
FROM --platform=${BUILDPLATFORM} ${BASE_IMAGE} AS nvhv-builder
ARG TARGETARCH
ARG NVHV_REPO=https://github.com/dsx-ai-factory/health-validation
ARG NVHV_VERSION
ARG NVHV_COMMIT
COPY --from=go /usr/local/go /usr/local/go
ENV PATH=/usr/local/go/bin:${PATH}
RUN set -eux; \
    if [ "${TARGETARCH}" = "$(dpkg --print-architecture)" ]; then \
      toolchain="gcc libc6-dev"; \
    else \
      case "${TARGETARCH}" in \
        arm64) toolchain="gcc-aarch64-linux-gnu libc6-dev-arm64-cross" ;; \
        amd64) toolchain="gcc-x86-64-linux-gnu libc6-dev-amd64-cross" ;; \
        *) echo "unsupported target architecture ${TARGETARCH}" >&2; exit 1 ;; \
      esac; \
    fi; \
    apt-get update; \
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends ca-certificates git ${toolchain}; \
    rm -rf /var/lib/apt/lists/*
WORKDIR /src
# Fetch the pinned release commit and reject any source tree that still passes --grep to journalctl:
# with it, a node without --grep support would report every Xid check as passed.
RUN set -eux; \
    test -n "${NVHV_VERSION}" || { echo "NVHV_VERSION build arg is required" >&2; exit 1; }; \
    test -n "${NVHV_COMMIT}" || { echo "NVHV_COMMIT build arg is required" >&2; exit 1; }; \
    git init -q .; \
    git remote add origin "${NVHV_REPO}"; \
    git fetch -q --depth 1 origin "${NVHV_COMMIT}"; \
    git checkout -q FETCH_HEAD; \
    test "$(git rev-parse HEAD)" = "${NVHV_COMMIT}"; \
    if grep -rn --include='*.go' --exclude='*_test.go' -e '"--grep' toolkit catalog; then \
      echo "health-validation still calls journalctl --grep; check NVHV_COMMIT" >&2; \
      exit 1; \
    fi
# Stamp both the binary and catalog versions from NVHV_VERSION alongside NVHV_COMMIT.
RUN set -eux; \
    case "${TARGETARCH}" in \
      arm64) cc=aarch64-linux-gnu-gcc ;; \
      amd64) cc=x86_64-linux-gnu-gcc ;; \
    esac; \
    module=github.com/dsx-ai-factory/health-validation; \
    CGO_ENABLED=1 CC="${cc}" GOOS=linux GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
        -ldflags="-s -w -X ${module}/toolkit/internal/version.version=${NVHV_VERSION} -X ${module}/toolkit/internal/version.commit=${NVHV_COMMIT} -X ${module}/catalog/version.version=${NVHV_VERSION}" \
        -o /out/health-validation ./toolkit/cmd/health-validation

# 3. The image. The paths are the defaults of gpu-health-recovery (--spec, --plugin-dir); dsx-hv-plugin
#    reads the path of health-validation from the config file next to it.
FROM ${BASE_IMAGE}
ARG GHR_VERSION=unknown
ARG NVHV_VERSION
LABEL org.opencontainers.image.title="gpu-health-recovery" \
      org.opencontainers.image.description="GCE gpu-health-recovery with NVIDIA health-validation for GKE A4X and A4X Max nodes" \
      com.google.gpu-health-recovery.version="${GHR_VERSION}" \
      com.nvidia.health-validation.version="${NVHV_VERSION}"
COPY --from=ghr-builder /out/ /
COPY --from=nvhv-builder --chmod=0755 /out/health-validation /usr/local/bin/health-validation
COPY --chmod=0755 journalctl /usr/local/bin/journalctl
