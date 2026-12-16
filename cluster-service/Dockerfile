# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# The Go base is named in an ARG so a build can pull it from a mirror.
# Dependabot does not read an ARG default. See hack/base-image-check.sh.
ARG GOLANG_IMAGE=docker.io/golang:1.27.5@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb

# Share dependencies and source across the manager and REST builds.
FROM ${GOLANG_IMAGE} AS builder
ENV GOPROXY=https://proxy.golang.org|direct
ARG VERSION=dev
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace/cluster-service
# Copy the Go Modules manifests
COPY cluster-service/go.mod cluster-service/go.sum ./
COPY controller/api/go.mod controller/api/go.sum /workspace/controller/api/
COPY auth/go.mod auth/go.sum /workspace/auth/
# Cache dependencies separately so source edits do not download them again.
RUN go mod download

# Copy the Go source from the repository root (filtered by Dockerfile.dockerignore).
COPY cluster-service/ ./
COPY controller/api/ /workspace/controller/api/
COPY auth/ /workspace/auth/

# Build for the requested platform; an unset TARGETARCH uses the builder architecture.
FROM builder AS manager-builder
RUN --mount=type=cache,target=/root/.cache/go-build CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -buildvcs=false -trimpath -ldflags "-X main.version=${VERSION} -s -w -buildid=" -o manager ./cmd

FROM builder AS tenant-api-builder
RUN --mount=type=cache,target=/root/.cache/go-build CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -buildvcs=false -trimpath -ldflags "-X main.version=${VERSION} -s -w -buildid=" -o tenant-api ./cmd/tenant-api

FROM builder AS operator-api-builder
RUN --mount=type=cache,target=/root/.cache/go-build CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -buildvcs=false -trimpath -ldflags "-X main.version=${VERSION} -s -w -buildid=" -o operator-api ./cmd/operator-api

# Each runtime image contains only its service binary.
# Refer to https://github.com/GoogleContainerTools/distroless for more details
FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5 AS runtime
WORKDIR /
USER 65532:65532

FROM runtime AS tenant-api
COPY --from=tenant-api-builder /workspace/cluster-service/tenant-api .
ENTRYPOINT ["/tenant-api"]

FROM runtime AS operator-api
COPY --from=operator-api-builder /workspace/cluster-service/operator-api .
ENTRYPOINT ["/operator-api"]

# Keep manager last so builds without --target preserve the existing manager image.
FROM runtime AS manager
COPY --from=manager-builder /workspace/cluster-service/manager .
ENTRYPOINT ["/manager"]
