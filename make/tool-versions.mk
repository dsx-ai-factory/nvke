# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Canonical tool versions. This file contains values only so module Makefiles
# can include it without adding root targets to their help output.

# Derived, not duplicated: go.work owns the Go version.
GOVULNCHECK_GO_VERSION ?= $(shell awk '/^go /{print $$2; exit}' $(dir $(lastword $(MAKEFILE_LIST)))../go.work)
GOVULNCHECK_VERSION    ?= v1.6.0
# Waived govulncheck findings, as <module>=<OSV-id>[,<OSV-id>...]. Scoped to
# the advisory, not the module, so an unrelated reachable vulnerability in the
# same module still fails the gate. Empty: nothing is waived. A waived advisory
# that stops being called fails the gate, so an entry cannot outlive its reason.
GOVULNCHECK_WAIVED ?=
# Set both with any waiver. Name a person as the owner, not a team.
GOVULNCHECK_WAIVER_OWNER  ?=
GOVULNCHECK_WAIVER_REVIEW ?=

# Committed digests, not fetched from the release. A checksum served by the
# same host as the artifact shares its compromise boundary; a committed one
# does not. One line per tool per platform, updated with the version above it.
ACTIONLINT_VERSION ?= 1.7.12
ACTIONLINT_SHA256_AMD64 ?= 8aca8db96f1b94770f1b0d72b6dddcb1ebb8123cb3712530b08cc387b349a3d8
SHELLCHECK_VERSION ?= 0.11.0
# Next to the version so a bump cannot change one without the other.
# linux.x86_64 tarball for the version above.
SHELLCHECK_SHA256  ?= 8c3be12b05d5c177a04c29e3c78ce89ac86f1595681cab149b65b97c4e227198
GITLEAKS_VERSION   ?= 8.30.1
GITLEAKS_SHA256_AMD64 ?= 551f6fc83ea457d62a0d98237cbad105af8d557003051f41f3e7ca7b3f2470eb
GITLEAKS_SHA256_ARM64 ?= e4a487ee7ccd7d3a7f7ec08657610aa3606637dab924210b3aee62570fb4b080

# The GitHub CLI, for `gh attestation verify` in the image promotion gates.
# Pinned rather than taken from the runner image: the promotion jobs run on
# self-hosted runners, where gh may be absent or old, and the flags those gates
# depend on -- --signer-workflow, --source-digest, --source-ref -- are not in
# every release. A gate that silently degrades is not a gate.
GH_CLI_VERSION ?= 2.97.0
GH_CLI_SHA256_AMD64 ?= a2c9b8497e1f85b1ad0dfcb78b5a622e098801b8e461e459e88e1ee12f018112
GH_CLI_SHA256_ARM64 ?= 73ea440ecad9c9e284429997ee6f93577bc6f7bc6fba357ef62c53ad8fb641a5

# tsh and tbot for the Forge site-controller lane, out of one tarball. This
# pin is not free to move: it is matched to the Teleport cluster's server
# version rather than merely kept within the supported skew, because an
# unpinned client against a pinned cluster surfaces as an unexplained relay
# error deep in a 40-minute run. Bump it when the cluster is upgraded.
# teleport-v<version>-linux-amd64-bin.tar.gz.
TELEPORT_VERSION   ?= 18.11.0
TELEPORT_SHA256_AMD64 ?= 8d3dba03ea6b6e0d72c97e190da0595e8f0d70f5573c3a26b1908cf60caf6e3f
# kaps-bench, whose binary the Forge lane copies out for a perf stream.
KAPS_BENCH_IMAGE ?= nvcr.io/j7sbcjl3qgta/kaps-bench:v1.1.2
# kaps-insight, which the Forge lane runs after the suite to explain each kaps-bench run.
# Pinned by digest too, as it is handed credentials; bump both together.
KAPS_INSIGHT_IMAGE ?= nvcr.io/j7sbcjl3qgta/kaps-insight:v0.4.0@sha256:3eb6d5b46a429894ea96f6a944a8fdea31324916add042435c2e7663c08b6f33
# Recipe package the perf stream validates against, and pins to the commit it resolves to.
KAPS_RECIPES_ROOT ?= oci://nvcr.io/j7sbcjl3qgta/kaps-recipes:latest

# aicr installs and validates the GPU runtime on the Forge lane's tenant. It
# runs on the lane's amd64 runner whatever the tenant's architecture, so amd64
# is the only platform needed. aicr_<version>_linux_amd64.tar.gz.
# 1.2.0 is the first release with the NVKE recipe (gb200-nvke-ubuntu-training).
AICR_VERSION ?= 1.5.0
AICR_SHA256_AMD64 ?= df25c148e8d175e83cde3b8cc406881033837a718264d3d7d6e3a2c8b2582188

KUBECONFORM_VERSION ?= v0.7.0
# .github/actions/setup-kubeconform installs it for chart.yml, on ubuntu-latest,
# so amd64 is the only platform needed.
KUBECONFORM_SHA256_AMD64 ?= c31518ddd122663b3f3aa874cfe8178cb0988de944f29c74a0b9260920d115d3
HELM_VERSION         ?= v4.2.4

# Helmfile used by the nvkectl install manifest and bootstrap E2E workflows on Linux ARM64.
HELMFILE_VERSION ?= v1.8.4
HELMFILE_SHA256_LINUX_ARM64 ?= 96f898a9faf236e06c5e65bf39a7f4ca727f5e911be1b28e2c2f80adabc132ed

# yq used by the nvkectl bootstrap E2E workflow to stage the seed bundle and its documents on Linux ARM64.
YQ_VERSION ?= v4.53.3
YQ_SHA256_LINUX_ARM64 ?= 578648e463a11c1b6db6010cbf41eafed6bee79466fcffa1bb446672cf7945ea

# Cosign used by the nvkectl install manifest E2E workflow on Linux ARM64.
COSIGN_VERSION ?= v3.1.3
COSIGN_SHA256_LINUX_ARM64 ?= c5d324e091826b0d7a78eb16fef316450b4eb9aaec045611c08ba06f5e73220a

# promtool comes from the Prometheus release archive, installed on demand by
# chart-credential-alerts-assertions.sh for both chart-check and local use.
PROMTOOL_VERSION ?= 3.2.1
PROMTOOL_SHA256_LINUX_AMD64 ?= a622e3007c9109a7f470e1433cbd29bf392596715cf7eea8b81b37fa9d26b7be
PROMTOOL_SHA256_LINUX_ARM64 ?= f2dec3178f1181c1b795b275750d056e71ead13f7fbfe08b76834c4ec20b748e
PROMTOOL_SHA256_DARWIN_AMD64 ?= e73ecf2ccd3ecca4bba8f2f82f82c8c51d190283217c6007b41bfe2478ebe482
PROMTOOL_SHA256_DARWIN_ARM64 ?= f71d933be340486e27625a9b80c7be8282a5c8dbb041594ba2e52a4788dc6ebb
# The PrometheusRule JSON schema the same script validates the rendered rule
# against: monitoring.coreos.com/prometheusrule_v1.json at this
# datreeio/CRDs-catalog commit, verified against the digest below.
PROMETHEUSRULE_SCHEMA_VERSION ?= 501527ab9c40c827144c8f45945b25a023e344ce
PROMETHEUSRULE_SCHEMA_SHA256  ?= 9cd71d75b714b541a0be960b46bd961dbf1f0106071381cd88f54dfe80b8bd9d

# OpenBao, the Vault-compatible server the Vault PKI setup script is tested
# against (hack/install-openbao.sh). openbao_<version>_<os>_<arch>.tar.gz, with
# digests from the release's checksums.txt, which was verified against
# checksums.txt.gpgsig (or checksums.txt.sigstore.json with cosign) using the
# release key published at https://openbao.org/assets/openbao-gpg-pub-20240618.asc,
# fingerprint 66D1 5FDD 8728 7219 C8E1  5478 D200 CD70 2853 E6D0.
OPENBAO_VERSION ?= 2.7.2
OPENBAO_SHA256_LINUX_AMD64  ?= 582b1f3c2fdc5afd443b2d57a225ef654de75adea609fdb66731fd582a9cbc96
OPENBAO_SHA256_LINUX_ARM64  ?= 5b97bf816fa820e5e521abec1db19c6161fcca2f666cf4a84e335089c0e83edd
OPENBAO_SHA256_DARWIN_AMD64 ?= ea62ce00b81a2170a5daa8589f8420434e72d4d4ebcd2a4cbfa9add507a2602d
OPENBAO_SHA256_DARWIN_ARM64 ?= 2b4fc131910f4b075b2e1c9a9de67c461489491a8f03fbdc73387294d67d9547

# crane and nfpm build the CNI debs under os-image/packages/.
CRANE_VERSION ?= 0.21.9
CRANE_SHA256_AMD64 ?= 5c16d8ddb971cb1d5e6ed8b1e743da8224414eeba2c2762d8f1a61b2f095699e
CRANE_SHA256_ARM64 ?= 1f4c647b7bb260ab5435661df5b526cf59950ebf95201790db7183ac189cbcbd
NFPM_VERSION  ?= 2.47.0

# The Ubuntu Server installer ISO, one line per point release per architecture.
# os-image/packer/Makefile selects by UBUNTU_RELEASE and ARCH and fails closed
# on a combination with no line here, so a release bump lands with its digest.
#
# Committed for exactly the reason stated at the top of this file. ISO_CHECKSUM
# used to be file:<the mirror's own SHA256SUMS>, which is served by the same
# host as the ISO: a host that substitutes the image serves the matching
# checksum with it, so that form cannot reject one.
#
# Taken from Canonical's SHA256SUMS and verified against the SHA256SUMS.gpg
# beside it with the Ubuntu CD Image Automatic Signing Key (2012),
# 8439 38DF 228D 22F7 B374  2BC0 D94A A3F0 EFE2 1092. To add or re-check a line:
#
#   gpg --verify SHA256SUMS.gpg SHA256SUMS && grep live-server SHA256SUMS
#
# amd64 is published under releases.ubuntu.com/<series>/, arm64 only under
# cdimage.ubuntu.com/ubuntu/releases/<series>/release/ -- releases.ubuntu.com
# has no arm64 entry at all.
UBUNTU_ISO_SHA256_24_04_5_AMD64 ?= 97f3d7ffb032c3eb3b23d2c8be9cc76e60c2c1f2c0146ba5ba9fe01cafae0fd8
UBUNTU_ISO_SHA256_24_04_5_ARM64 ?= f12484464c7d4d73e2167e0a7dbda1e669f8fae9bcf778dc0944937034b320cb
UBUNTU_ISO_SHA256_26_04_1_AMD64 ?= cc8a95cde20f6ced61a322420de00f10cc3c90ced545daa46cb9c1a117f1d927
UBUNTU_ISO_SHA256_26_04_1_ARM64 ?= af78753c94b924c85c4964c670692a853f7c80299a4064e317edad95462e3168

KIND_VERSION    ?= v0.32.0
KIND_SHA256_AMD64 ?= 50030de23cf40a18505f20426f6a8506bedf13c6e509244bd1fa9463721b0f54
KIND_SHA256_ARM64 ?= b92cd615e97585de8ddade28ed5cd7feb4248d717c233eea5b03c37298900f5d
KUBECTL_VERSION ?= v1.36.0
KUBECTL_SHA256_AMD64 ?= 123d8c8844f46b1244c547fffb3c17180c0c26dac9890589fe7e67763298748e
KUBECTL_SHA256_ARM64 ?= 9f9d9c44a7b5264515ac9da5991584e2395bd50662e651132337e7b4d0c56f8f
# clusterctl and the CAPI core/kubeadm providers ship as one release, so one
# pin covers the binary and everything `clusterctl init` installs.
# Consumers: controller/Makefile.dev, controller/hack/ci/backend-e2e.sh,
# cli/Makefile, and the gofail and nvkectl bootstrap E2E workflows.
CAPI_VERSION    ?= v1.13.6
# clusterctl-linux-{amd64,arm64} from the CAPI release above.
CLUSTERCTL_SHA256_AMD64 ?= 1e4019b8ef30fa13993716d28b9fec4072fee1e17ea2cc69cb7c8f232d9b8c2f
CLUSTERCTL_SHA256_ARM64 ?= c3fe61fd44fa63d2efcee2a93432619527909b210a84cda7ee86eea1425de8c2
# The cert-manager `clusterctl init` installs at CAPI_VERSION. Move it with
# CAPI_VERSION.
CERT_MANAGER_VERSION ?= v1.21.1
# Rancher's local-path-provisioner, the lab StorageClass of the local site
# (deploy/nvke-deploy-local.sh); a real site brings its own CSI driver.
LOCAL_PATH_PROVISIONER_VERSION ?= v0.0.37
# kind drives it as its container provider in the nvkectl bootstrap e2e, which
# installs the nerdctl-full release for this version. release/ reads this pin
# for the qualification plan.
NERDCTL_VERSION ?= 2.3.5
# Both from that release's SHA256SUMS, for the nerdctl-full archive. They move
# with NERDCTL_VERSION.
NERDCTL_FULL_SHA256_AMD64 ?= b697295c623639734aaab737523c808fd3cc8d3046039fd94fff1744e4c317aa
NERDCTL_FULL_SHA256_ARM64 ?= 6e4b687f1d138e750a3c8372abc0f81d3d7490b6359c48c0562fc7dfe98859b2

ORAS_VERSION        ?= 1.3.3
PACKER_VERSION      ?= 1.15.4
# packer_<version>_linux_{amd64,arm64}.zip, from HashiCorp's SHA256SUMS.
PACKER_SHA256_AMD64 ?= 15f97a6a99645c7d5308c609973b5280837b38e112beac413ccbce80da927cf1
PACKER_SHA256_ARM64 ?= 23e6d2e596dd9e2527e0f7bea9aedd26059729375a0d17c462c2621f1b97b82d
# The S3 client the OS-image bake reads its build cache with. The ARC runner
# images carry no AWS CLI. s5cmd_<version>_Linux-{64bit,arm64}.tar.gz, from the
# release's checksums.txt.
S5CMD_VERSION      ?= 2.3.0
S5CMD_SHA256_AMD64 ?= de0fdbfa3aceae55e069ba81a0fc17b2026567637603734a387b2fca06c299b4
S5CMD_SHA256_ARM64 ?= 1439f0d00ecedcd2a2f1f2c6749bbb0152b2257bf5086f29646ec8ae38798e24
GO_LICENSES_VERSION ?= v2.0.2-0.20260709180300-7e73597a45d1
# Lints controller/api/openapi.yaml (`make -C controller/api lint-spec`).
VACUUM_VERSION      ?= v0.30.6
# Diffs controller/api/openapi.yaml against the newest published controller/api
# tag and classifies each change (`make -C controller api-compat-check`). From
# the same author as vacuum, over the same libopenapi parser, so the gate and
# the spec linter agree on what the document says.
OPENAPI_CHANGES_VERSION ?= v0.2.11
# Renders controller/api/openapi.yaml into one HTML page (`make -C controller/api docs`).
REDOCLY_VERSION     ?= 2.57.0
# Checks and publishes the documentation site (.github/workflows/api-docs.yml).
# fern/fern.config.json pins the same number; move both together.
FERN_VERSION        ?= 5.143.6

# syft generates the SPDX SBOMs that ship with every released artifact. The
# version is pinned here rather than left to anchore/sbom-action's bundled
# default, so a re-run of an old tag produces the same document a consumer
# already has, and a syft bump is a reviewable commit rather than a silent
# change in what the release describes.
SYFT_VERSION ?= v1.41.2
# Validates each node image's CycloneDX SBOM against the 1.6 schema before it
# ships. cyclonedx-linux-{x64,arm64}, from the release's asset digests.
CYCLONEDX_CLI_VERSION      ?= 0.33.1
CYCLONEDX_CLI_SHA256_AMD64 ?= bfc8b2538da86fe239bc53658bbb63c1c8c510a293c1e6891aa5bea5d3c58746
CYCLONEDX_CLI_SHA256_ARM64 ?= b2e9fdf9665ef49868a2ec012171c6e785dcd69745bc5869e53e4f4bfb096a5f

# Development tools invoked by module Makefiles. These were declared where they
# were used -- buf in agent/, setup-envtest and ginkgo in controller/, and
# controller-gen separately in two modules -- so nothing stopped two copies of
# the same pin drifting apart, and hack/tool-version-check.sh had nothing to
# check against. One declaration each, here.
ADDLICENSE_VERSION       ?= v1.1.1
BUF_VERSION              ?= v1.65.0
CONTROLLER_TOOLS_VERSION ?= v0.20.1
GINKGO_VERSION           ?= v2.27.2
GOFAIL_VERSION           ?= v0.2.0
GOFUMPT_VERSION          ?= v0.11.0
GOIMPORTS_VERSION        ?= v0.48.0
SETUP_ENVTEST_VERSION    ?= v0.25.3
# Kubernetes version for the envtest kube-apiserver and etcd binaries.
ENVTEST_K8S_VERSION      ?= 1.34.1

# The upstream SPIRE artifacts os-image/packages/spire-agent wraps into a .deb.
# Not a development tool, but the same one-owner rule applies for the same
# reason: these two also select the server-side attestor and the bundles the
# CAPD and NICo flows build against, and every consumer has to agree with the
# version the nodes actually run.
#
# Reading this file (enforced -- a literal re-declaration fails the check):
#   os-image/packages/spire-agent/Makefile        the node .deb
#   controller/hack/ci/prepare-capd-bundles.sh    CAPD e2e bundle
#   controller/hack/capd-kindest-node/build-image.sh  CAPD/NICo node image
#
# NOT reachable by the check, because these embed the version inside an image
# tag or a package spec rather than assigning it. Bump them by hand, here, in
# the same commit:
#   controller/Tiltfile                      spire-tpm-plugin image tag + the
#                                            sha256 of the binary inside it
#   hack/mirror-bootstrap-images.sh          spire-tpm-plugin image tag
#   controller/hack/create-forge-nico-cluster.sh  apt spire-agent=<v>+tpm<v>
#
# `git grep -n '1\.14\.1\|1\.9\.0' -- controller hack os-image` finds the whole
# set; the lock under os-image/packages/spire-agent/lock/ holds the digests and
# is regenerated with `make lock`, never hand-edited.
SPIRE_VERSION      ?= 1.14.1
TPM_PLUGIN_VERSION ?= 1.9.0

# Release kubeadm the CAPD node image installs over an older patch of its
# kindest/node base. Remove, with the kubeadm block in
# controller/hack/capd-kindest-node, once that base tag is at this patch or newer.
CAPD_KUBEADM_VERSION      ?= v1.37.4
CAPD_KUBEADM_SHA256_AMD64 ?= f1f1220ac7efed54cae24a273207986317677c086f45c0ef95e4359b20bd7acd
CAPD_KUBEADM_SHA256_ARM64 ?= ca49dc50d601a6bce96417140d8fdd48d6bdadaf8a685c714bd2d8e0221fcc32
