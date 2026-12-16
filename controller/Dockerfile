# SPDX-FileCopyrightText: Copyright (c) 2025 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Base images for the image this repository ships. Fully qualified and
# digest-pinned in an ARG.
#
# Dependabot does NOT update these two. Its docker ecosystem reads an image
# named on a FROM and does not resolve an ARG default, so these digests are
# bumped by hand. See the header of hack/base-image-check.sh for the evidence
# and the trade-off in closing it.
#
# Internal builds override these rather than BASE_REGISTRY, for example
#   docker build --build-arg GOLANG_IMAGE=dockerhub.nvidia.com/golang:1.27.5@sha256:... .
# A digest is content-addressed, so a mirror serving the same content answers
# to the same digest.
ARG GOLANG_IMAGE=docker.io/golang:1.27.5@sha256:6db9523eb7ed8157357b9730693b4f860d7b087b22b3beda68c31f222a90f3c4
ARG RUNTIME_IMAGE=gcr.io/distroless/static-debian12:debug-nonroot@sha256:d5563cc7f2f44313f332e91138cc8c6a158899afeeeab2fce3b0f9ccdb3cf9ee

# Set up golang build container. It runs on the build platform and
# cross-compiles for the target, so an image for the other architecture is
# not built under emulation.
FROM --platform=${BUILDPLATFORM} ${GOLANG_IMAGE} AS builder
ENV GOPROXY=https://proxy.golang.org|direct
ARG TARGETOS
ARG TARGETARCH

# The build context is the REPOSITORY ROOT, not controller/ (docker-build-local
# passes it): the controller is a member of the root Go workspace, and the
# build needs go.work and the sibling modules (../agent, ./api). Public Go
# modules are downloaded into the builder's module cache on first build.
WORKDIR /workspace
COPY . /workspace

# Build. Use make to ensure consistency between dev and CI environments.
ARG BUILD_VERSION="v0.0.0"
ARG GIT_VERSION=""
WORKDIR /workspace/controller
RUN echo "BUILD_VERSION=${BUILD_VERSION} GIT_VERSION=${GIT_VERSION} TARGETOS=${TARGETOS} TARGETARCH=${TARGETARCH}"
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} BUILD_VERSION=${BUILD_VERSION} GIT_VERSION=${GIT_VERSION} make build
# The runtime image has no shell to run mkdir in, so the empty mount point for
# operator-supplied profiles is made here and copied across.
RUN mkdir -p /out/profiles
# The SPIFFE JWT exec-auth plugin is third-party code, built here from the
# version pinned by the `tool` directive in controller/go.mod (hash-verified in
# go.sum, bumped by Dependabot's gomod ecosystem) rather than copied from the
# upstream release image. The upstream binary is built with the toolchain and
# dependency versions of its own release, so it carries fixes only when upstream
# cuts a new one. Building it here compiles it with this image's Go and the
# workspace's golang.org/x/net and go-jose versions.
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/k8s-spiffe-workload-jwt-exec-auth \
    github.com/spiffe/k8s-spiffe-workload-jwt-exec-auth/cmd

########################################################################
# Runtime image: distroless static, which carries CA certificates, time zone
# data and the nonroot user, and no package manager or package database. The
# debug variant adds busybox, so `kubectl exec ... -- sh` still gives a shell
# with wget, grep, sed and find on PATH. It has no bash and no curl.
FROM ${RUNTIME_IMAGE}

WORKDIR /
COPY --from=builder /workspace/controller/bin/controller /usr/local/bin/controller
COPY --from=builder /out/k8s-spiffe-workload-jwt-exec-auth /opt/spiffe/bin/k8s-spiffe-workload-jwt-exec-auth

# OS/config profiles are operator-supplied at runtime (profilesDir), not baked
# into the image.
COPY --from=builder /out/profiles /profiles

# Include both the project license and generated dependency notices.
COPY LICENSE NOTICE /licenses/
COPY ./controller/THIRD_PARTY_NOTICES.md /licenses/THIRD_PARTY_NOTICES.md

## https://github.com/opencontainers/image-spec/blob/main/annotations.md
LABEL org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.title="controller" \
      org.opencontainers.image.source="https://github.com/dsx-ai-factory/nvke" \
      org.opencontainers.image.description="NVKE Cloud Workflow Engine"

# The nonroot uid distroless images use. The chart sets the same uid and
# runAsNonRoot, which the kubelet can only verify against a numeric USER.
USER 65532:65532

EXPOSE 8080

# The debug base's entrypoint is /busybox/sh, which would run CMD as a shell
# script. Clear it so the container starts the controller as before, and a
# chart `command:` or `args:` override keeps its meaning.
ENTRYPOINT []
CMD ["controller"]
