# Copyright 2026 "Google LLC"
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

# Build the manager and sidecar binaries
FROM --platform=${BUILDPLATFORM} google-go.pkg.dev/golang:1.25.14@sha256:c0dc9ab49a7547b063025c63d61fc0a4e001dfc01ff9b1e0460e259195880a8b AS builder
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=unknown
ARG COMMIT=unknown
ARG BUILD_TIMESTAMP=unknown

WORKDIR /workspace
# Copy the Go Modules manifests
COPY go.mod go.mod
COPY go.sum go.sum

# Copy the go source
COPY apis/ apis/
COPY health-diag-operator/ health-diag-operator/

# Build
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build \
    -ldflags="-X main.semver=${VERSION} -X main.buildCommit=${COMMIT} -X main.buildTimestamp=${BUILD_TIMESTAMP}" \
    -o /workspace/manager ./health-diag-operator/cmd/main.go
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build \
    -o /workspace/sidecar ./health-diag-operator/cmd/sidecar/main.go

# Use gke-distroless static as minimal base image to package the manager and sidecar binaries
FROM gke.gcr.io/gke-distroless/static:gke_distroless_20260928.00_p0@sha256:5be3fd27c2f9f66be05372660b7f0db30a6efd5498e766ffba522a85c886d1e6
WORKDIR /
COPY --from=builder --chmod=0755 /workspace/manager /manager
COPY --from=builder --chmod=0755 /workspace/sidecar /sidecar
USER 65532:65532

ENTRYPOINT ["/manager"]
