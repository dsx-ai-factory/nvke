# SPDX-FileCopyrightText: Copyright (c) 2025 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Base images for the image this repository ships. Fully qualified and
# digest-pinned in an ARG.
#
# Dependabot does NOT update these two. Its docker ecosystem reads an image
# named on a FROM and does not resolve an ARG default, so these digests are
# bumped by hand. (The SPIFFE base below is a direct FROM and is still covered.)
# See the header of hack/base-image-check.sh for the evidence and the trade-off
# in closing it.
#
# Internal builds override these rather than BASE_REGISTRY, for example
#   docker build --build-arg GOLANG_IMAGE=dockerhub.nvidia.com/golang:1.27.4@sha256:... .
# A digest is content-addressed, so a mirror serving the same content answers
# to the same digest.
ARG GOLANG_IMAGE=docker.io/golang:1.27.4@sha256:5f1b98fa02fe396ebce2a0227a0e08309e11792915b9dd2e1f71053d7e7e6666
ARG RUNTIME_IMAGE=gcr.io/distroless/static-debian12:debug-nonroot@sha256:d5563cc7f2f44313f332e91138cc8c6a158899afeeeab2fce3b0f9ccdb3cf9ee

FROM ghcr.io/spiffe/k8s-spiffe-workload-jwt-exec-auth:1.0.1@sha256:ac41337c043e986596dcabc961d569daf9f16a261fe307e665e0562238c30fb3 AS spiffe-jwt-exec-auth

# The node-image verifier's tools (internal/imageprovenance), in their own
# stage so they build beside the controller and stay cached.
FROM --platform=${BUILDPLATFORM} ${GOLANG_IMAGE} AS nvkr-tools
ENV GOPROXY=https://proxy.golang.org|direct
ARG TARGETOS
ARG TARGETARCH

# nvkr, built from a pinned version: NVKR publishes no binaries.
ARG NVKR_VERSION=v0.1.1-0.20261123224825-2b27954b0682
RUN mkdir -p /out/nvkr/licenses \
 && cd /tmp \
 && GOWORK=off CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
    go install -trimpath -ldflags='-s -w -buildid=' "github.com/dsx-ai-factory/nvkr/cmd/nvkr@${NVKR_VERSION}" \
 && bin="$(go env GOPATH)/bin" \
 && if [ -x "${bin}/nvkr" ]; then cp "${bin}/nvkr" /out/nvkr/nvkr; \
    else cp "${bin}/${TARGETOS:-linux}_${TARGETARCH}/nvkr" /out/nvkr/nvkr; fi \
 && src="$(go env GOMODCACHE)/github.com/dsx-ai-factory/nvkr@${NVKR_VERSION}" \
 && cp "${src}/LICENSE" "${src}/NOTICE" "${src}/THIRD_PARTY_NOTICES.md" /out/nvkr/licenses/

# cosign: sigstore's release binary, checked by sha256. nvkr checks the digest it
# is given, not the version. imageprovenance's constants must match these digests
# (TestToolsMatchTheImage).
#
# It is the cosign NVKR qualifies for NVKR_VERSION, unless COSIGN_DEVIATION
# records why not: nvkr-cosign-pin-check.sh reads NVKR's pin from the nvkr module
# and fails the build on an unrecorded difference, on a deviation beyond a newer
# patch of NVKR's minor line, and on a deviation NVKR's pin has caught up with.
# COSIGN_DEVIATION is "owner=@<handle> review=<YYYY-MM-DD> <why>"; tests fail
# past the review date.
ARG COSIGN_VERSION=v3.1.6
ARG COSIGN_SHA256_AMD64=318a99ade4156a0c4113aa983b46c0a0830fa7896a096c63121ee47b610a94c6
ARG COSIGN_SHA256_ARM64=bbb2ebc765f483cf9fac42da8763dddc2b55b350ee12ea0c44a520a6d6d52334
# The Apache-2.0 LICENSE at COSIGN_VERSION, shipped in /licenses/nvkr.
ARG COSIGN_LICENSE_SHA256=c71d239df91726fc519c6eb72d318ec65820627232b2f796219e87dcf35d0ab4
ARG COSIGN_DEVIATION="owner=@Birdrock review=2027-01-31 NVKR pins cosign v3.1.3, whose release binaries are built with Go 1.26.4 and golang.org/x/net v0.56.0 (critical advisories GO-2026-6604 and GO-2026-6612, which fail the image scan); v3.1.6 is built with Go 1.27.3 and x/net v0.62.0."
COPY controller/hack/nvkr-cosign-pin-check.sh /usr/local/bin/nvkr-cosign-pin-check.sh
RUN case "${TARGETARCH}" in \
      amd64) sum="${COSIGN_SHA256_AMD64}" ;; \
      arm64) sum="${COSIGN_SHA256_ARM64}" ;; \
      *) echo "no pinned cosign for ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
 && sh /usr/local/bin/nvkr-cosign-pin-check.sh \
      "$(go env GOMODCACHE)/github.com/dsx-ai-factory/nvkr@${NVKR_VERSION}/inputs/policies/nvke-composite-qualification.yaml" \
      "${TARGETARCH}" "${COSIGN_VERSION}" "sha256:${sum}" "${COSIGN_DEVIATION}" \
 && curl -fsSL -o /out/nvkr/cosign \
      "https://github.com/sigstore/cosign/releases/download/${COSIGN_VERSION}/cosign-linux-${TARGETARCH}" \
 && echo "${sum}  /out/nvkr/cosign" | sha256sum -c - \
 && curl -fsSL -o /out/nvkr/licenses/cosign-LICENSE \
      "https://raw.githubusercontent.com/sigstore/cosign/${COSIGN_VERSION}/LICENSE" \
 && echo "${COSIGN_LICENSE_SHA256}  /out/nvkr/licenses/cosign-LICENSE" | sha256sum -c - \
 && chmod 0555 /out/nvkr/nvkr /out/nvkr/cosign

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

########################################################################
# Runtime image: distroless static, which carries CA certificates, time zone
# data and the nonroot user, and no package manager or package database. The
# debug variant adds busybox, so `kubectl exec ... -- sh` still gives a shell
# with wget, grep, sed and find on PATH. It has no bash and no curl.
FROM ${RUNTIME_IMAGE}

WORKDIR /
COPY --from=builder /workspace/controller/bin/controller /usr/local/bin/controller
COPY --from=spiffe-jwt-exec-auth /ko-app/cmd /opt/spiffe/bin/k8s-spiffe-workload-jwt-exec-auth
# The node-image verifier's tools, run only when the chart enables it.
COPY --from=nvkr-tools /out/nvkr/nvkr /out/nvkr/cosign /opt/nvkr/bin/
COPY --from=nvkr-tools /out/nvkr/licenses/ /licenses/nvkr/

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
