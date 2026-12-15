# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Custom KinD/CAPD node image for local development. SPIRE agent.conf and
# initial-trust-bundle.pem are supplied at bootstrap by the controller (capi_bootstrap_userdata.go),
# not baked into this image. See README.md in this directory.
#
# The local TPM-backed Forge flow depends on this image satisfying three local
# TPM requirements:
#   1. present a Linux TPM device (`/dev/tpm0` or `/dev/tpmrm0`) so the
#      SPIRE TPM attestor can use its normal device-oriented path
#   2. leave a DER-encoded EK certificate on disk at `/var/lib/swtpm/ek.cert`
#      so the nico-vms container backend can surface Forge-compatible
#      `tpmEkCertificate` data
#   3. start that vTPM plumbing before `spire-agent` and `nvke-agent`, so the controller
#      preflight sees a SPIFFE-enabled node whose TPM identity is already ready

ARG KINDEST_NODE_TAG=v1.37.0
ARG CAPD_BASE_PLATFORM=linux/arm64
# build-image.sh points this at the Docker Hub mirror when one is configured.
ARG KINDEST_NODE_IMAGE=docker.io/kindest/node
FROM --platform=${CAPD_BASE_PLATFORM} ${KINDEST_NODE_IMAGE}:${KINDEST_NODE_TAG}

ARG NODE_AGENT_VERSION=v0.1.29
ARG NODE_AGENT_DIR_ARCH=arm64
ARG NODE_AGENT_PORT=15005
ARG CAPD_SPIRE_ATTESTATION_METHOD=tpm
# Empty by default. A bundle server is a deployment choice, not something a node
# image should carry: the CDN that used to be the default is unreachable from the
# CI runners, so the default was the one setting that could never work there.
# Unset means the agent has no bundle server, which agent.go documents as
# InstallBundle being unavailable, and which is how a nico VM already runs.
ARG BUNDLE_SERVER_URL=
ARG INDEX_FILE_URL=

RUN set -eux; \
    printf '%s\n' \
      '#!/bin/sh' \
      '# /sbin/reboot shim: reboot(2) sends SIGTERM to PID 1 inside a container, which' \
      '# systemd ignores. Instead, route through D-Bus so systemd shuts down gracefully' \
      '# and exits, triggering a Docker container restart (RestartPolicy: always).' \
      '# On restart, journalctl records a new boot entry, satisfying WaitForNodeUptime.' \
      'echo "reboot shim: sleeping 1s then systemctl poweroff for container restart"' \
      'sleep 1' \
      'systemctl poweroff' \
      > /usr/local/sbin/reboot-shim; \
    chmod 0755 /usr/local/sbin/reboot-shim; \
    ln -sf /usr/local/sbin/reboot-shim /sbin/reboot

# Install a kubeadm wrapper that applies container-node configuration on the
# fly, then delegates to the real kubeadm binary.
COPY scripts/kubeadm-systemverification-shim scripts/update-kubeadm-config-for-containers /usr/local/sbin/
RUN set -eux; \
    chmod 0755 \
      /usr/local/sbin/kubeadm-systemverification-shim \
      /usr/local/sbin/update-kubeadm-config-for-containers; \
    test -x /usr/bin/kubeadm; \
    mv /usr/bin/kubeadm /usr/bin/kubeadm.real; \
    ln -s /usr/local/sbin/kubeadm-systemverification-shim /usr/bin/kubeadm

# Swap in the release kubeadm when it is a newer patch of the base's: kubeadm
# cannot upgrade a cluster past its own version.
ARG CAPD_KUBEADM_VERSION=
ARG CAPD_KUBEADM_SHA256_AMD64=
ARG CAPD_KUBEADM_SHA256_ARM64=
RUN set -eux; \
    base="$(/usr/bin/kubeadm.real version -o short)"; \
    want="${CAPD_KUBEADM_VERSION}"; \
    if [ -n "${want}" ] && [ "${want%.*}" = "${base%.*}" ] && \
       [ "$(printf '%s\n' "${base}" "${want}" | sort -V | tail -n 1)" != "${base}" ]; then \
      arch="$(dpkg --print-architecture)"; \
      case "${arch}" in amd64) sum="${CAPD_KUBEADM_SHA256_AMD64}" ;; arm64) sum="${CAPD_KUBEADM_SHA256_ARM64}" ;; esac; \
      curl -fsSL --retry 5 --retry-all-errors -o /tmp/kubeadm "https://dl.k8s.io/release/${want}/bin/linux/${arch}/kubeadm"; \
      echo "${sum}  /tmp/kubeadm" | sha256sum -c -; \
      install -m 0755 /tmp/kubeadm /usr/bin/kubeadm.real; \
      rm /tmp/kubeadm; \
    fi; \
    /usr/bin/kubeadm.real version -o short

# node-agent uses `cloud-init status` as its bootstrap completion contract.
# nico-containers mocks cloud init by creating files and executing commands
# directly through docker after the container starts. It creates a text file
# with the state of this process. Our cloud-init mock script just prints this
# state so the node-agent can perform its check.
COPY scripts/cloud-init-status-shim /usr/local/bin/cloud-init
RUN chmod 0755 /usr/local/bin/cloud-init

# nvke-agent CNI install runs scripts that expect `python` on PATH. The controller's
# kubeadm config runbooks also require PyYAML. The local TPM workflow
# additionally needs:
#   - `swtpm` to emulate the TPM itself
#   - `swtpm_setup` to initialize TPM state and emit an EK cert
#   - `tpm2-tools`/`openssl`/`xxd` for local inspection and helper scripts
RUN set -eux; \
    apt-get update; \
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      ca-certificates \
      openssl \
      python3 \
      python-is-python3 \
      python3-yaml \
      openvswitch-switch \
      netplan.io \
      dbus \
      swtpm \
      swtpm-tools \
      tpm2-tools \
      xxd; \
    rm -rf /var/lib/apt/lists/*

# Docker supplies the initial address, rather than a distro network manager.
# Give the agent a netplan description of it, and restore its OVS bridge on
# container restarts before SPIRE or the agent need the network.
# ovs-vswitchd keeps the distro unit so it can load the host kernel module
# from the /lib/modules tree mounted into the container. If it cannot, the
# drop-in fails the unit before ovs-ctl's fallback, `rmmod bridge`, deletes
# every bridge on the host.
# Netplan needs a live udev daemon even with KIND's read-only sysfs. Netplan
# tolerates the resulting device-trigger warning inside containers.
COPY scripts/prepare-container-network /usr/local/sbin/prepare-container-network
COPY scripts/nke-container-network.service /etc/systemd/system/nke-container-network.service
# Docker can assign a restarted container another address. The persisted
# netplan file holds the previous start's, so refresh it before networkd starts.
COPY scripts/nvke-container-network-refresh.service /etc/systemd/system/nvke-container-network-refresh.service
RUN set -eux; \
    chmod 0755 /usr/local/sbin/prepare-container-network; \
    mkdir -p /etc/systemd/system/systemd-udevd.service.d; \
    printf '[Unit]\nConditionPathIsReadWrite=\n' > /etc/systemd/system/systemd-udevd.service.d/netplan-container.conf; \
    mkdir -p /etc/systemd/system/ovs-vswitchd.service.d; \
    printf '[Service]\nExecStartPre=/bin/sh -c "test -e /sys/module/openvswitch || exec modprobe openvswitch"\n' \
      > /etc/systemd/system/ovs-vswitchd.service.d/no-rmmod-bridge.conf; \
    SYSTEMD_OFFLINE=1 systemctl enable systemd-networkd.service; \
    SYSTEMD_OFFLINE=1 systemctl disable systemd-networkd-wait-online.service; \
    SYSTEMD_OFFLINE=1 systemctl enable nke-container-network.service nvke-container-network-refresh.service

# The DSX identity exchange fixture uses a local CA. The build helper supplies
# its public certificate when that provider is enabled; other builds keep the
# empty placeholder and their existing system trust roots.
COPY dsx-identity-ca.crt /tmp/dsx-identity-ca.crt
RUN set -eux; \
    if [ -s /tmp/dsx-identity-ca.crt ]; then \
      install -m 0644 /tmp/dsx-identity-ca.crt /usr/local/share/ca-certificates/dsx-identity-exchange.crt; \
      update-ca-certificates; \
    fi; \
    rm -f /tmp/dsx-identity-ca.crt

# Local CAPD E2E may supply a CNI manifests deb through build-image.sh. The
# scripts directory is always present, so this remains a no-op for callers that
# do not provide one while keeping Dockerfile-only validation buildable.
COPY scripts /tmp/capd-node-scripts
RUN set -eux; \
    for deb in /tmp/capd-node-scripts/*.deb; do \
      [ -f "${deb}" ] || continue; \
      if [ "$(basename "${deb}")" = cni-images.deb ]; then \
        mkdir -p /usr/lib/nvke/e2e; \
        cp "${deb}" /usr/lib/nvke/e2e/cni-images.deb; \
        continue; \
      fi; \
      package="$(dpkg-deb --field "${deb}" Package)"; \
      version="$(dpkg-deb --field "${deb}" Version)"; \
      dpkg -i "${deb}"; \
      test "$(dpkg-query --show --showformat='${Version}' "${package}")" = "${version}"; \
    done; \
    rm -rf /tmp/capd-node-scripts

# Image postinst needs a running containerd. Install on first boot on every
# node (including workers), using the canonical package import/checksum logic.
COPY scripts/nke-container-cni-images.service /etc/systemd/system/nke-container-cni-images.service
RUN SYSTEMD_OFFLINE=1 systemctl enable nke-container-cni-images.service

# Docker build has no systemd as PID 1; agent-installer.sh still lays out units and binaries
# but may exit non-zero when enabling services. Enable/disable is done in a final RUN
# with SYSTEMD_OFFLINE=1 (see below). The build helper resolves the selected
# bundle into the Docker context before this build starts.
COPY agent.tgz /tmp/agent-src/
COPY scripts/nvke-agent-container-ovs.conf /tmp/nvke-agent-container-ovs.conf
RUN set -eux; \
    NODE_AGENT_DIR="agent_${NODE_AGENT_VERSION}_${NODE_AGENT_DIR_ARCH}"; \
    cd /tmp/agent-src; \
    if ls ./*.tgz >/dev/null 2>&1; then tar xf ./*.tgz; fi; \
    cd "${NODE_AGENT_DIR}"; \
    ./agent-installer.sh || true; \
    test -f /etc/systemd/system/nvke-agent.service; \
    mkdir -p /etc/systemd/system/nvke-agent.service.d; \
    cp /tmp/nvke-agent-container-ovs.conf \
      /etc/systemd/system/nvke-agent.service.d/container-ovs.conf; \
    cd /tmp && rm -rf /tmp/agent-src /tmp/nvke-agent-container-ovs.conf

# Install the SPIRE agent bundle, including the TPM attestor plugin.
COPY spire-agent.tgz /tmp/spire-agent-src/
RUN set -eux; \
    mkdir -p /tmp/spire-agent-bundle; \
    tar -xzf /tmp/spire-agent-src/spire-agent.tgz --strip-components=1 -C /tmp/spire-agent-bundle; \
    cd /tmp/spire-agent-bundle; \
    ./install.sh || true; \
    test -x /usr/local/bin/spire-agent || test -x /opt/spire/bin/spire-agent; \
    cd /tmp && rm -rf /tmp/spire-agent-src /tmp/spire-agent-bundle

# DSX IMDS is opt-in for local CAPD images. Install it whenever supplied so a
# TPM-capable image can also bootstrap new dsxImds nodes. Its checksum comes
# from the exact installed binary, like the TPM plugin's checksum.
COPY dsx-imds-node-attestor-agent /tmp/dsx-imds-node-attestor-agent
RUN set -eux; \
    if [ -s /tmp/dsx-imds-node-attestor-agent ]; then \
      install -m 0755 /tmp/dsx-imds-node-attestor-agent \
        /usr/local/lib/spire-agent/dsx-imds-node-attestor-agent; \
      checksum="$(sha256sum /usr/local/lib/spire-agent/dsx-imds-node-attestor-agent | cut -d' ' -f1)"; \
      printf 'DSX_IMDS_PLUGIN_CHECKSUM=%s\n' "${checksum}" >> /etc/spire-agent/spire-agent.env; \
    fi; \
    rm -f /tmp/dsx-imds-node-attestor-agent

# The bundle installer assumes a non-root agent user, but these disposable
# nodes receive their runtime config as root-owned cloud-init files. Run the
# agent as root. TPM-backed nodes also depend on the local vTPM; join-token
# nodes deliberately omit that dependency because CI runners do not expose
# the Colima-specific /dev/vtpmx device.
RUN set -eux; \
    mkdir -p /etc/systemd/system/spire-agent.service.d; \
    case "${CAPD_SPIRE_ATTESTATION_METHOD}" in \
      tpm) \
        printf '%s\n' \
          '[Unit]' \
          'Requires=swtpm-local.service' \
          'After=swtpm-local.service' \
          '' \
          '[Service]' \
          'User=root' \
          'Group=root' \
          'SupplementaryGroups=' \
          > /etc/systemd/system/spire-agent.service.d/override.conf \
        ;; \
      joinToken | dsxImds) \
        printf '%s\n' \
          '[Service]' \
          'User=root' \
          'Group=root' \
          'SupplementaryGroups=' \
          > /etc/systemd/system/spire-agent.service.d/override.conf \
        ;; \
      *) \
        echo "Unsupported CAPD_SPIRE_ATTESTATION_METHOD=${CAPD_SPIRE_ATTESTATION_METHOD}" >&2; \
        exit 1 \
        ;; \
    esac

COPY scripts/local-tpm-char-device scripts/local-start-vtpm-proxy scripts/local-init-tpm-state /usr/local/bin/
COPY systemd/swtpm-local.service /etc/systemd/system/
RUN set -eux; \
    install -d -m 0755 /var/lib/swtpm; \
    chmod 0755 \
      /usr/local/bin/local-tpm-char-device \
      /usr/local/bin/local-start-vtpm-proxy \
      /usr/local/bin/local-init-tpm-state; \
    chmod 0644 /etc/systemd/system/swtpm-local.service

# Host swap is visible inside the container (Docker doesn't namespace
# /proc/swaps), and we can't `swapoff` from inside an unprivileged container.
# Tell kubelet to ignore the host's swap state. The upstream kind image bakes
# this same flag via /etc/default/kubelet for the same reason.
RUN echo 'KUBELET_EXTRA_ARGS=--runtime-cgroups=/system.slice/containerd.service --fail-swap-on=false' \
      > /etc/default/kubelet

# Configure nvke-agent.
RUN set -eux; \
    NKE_AGENT_SPIFFE_ARG=""; \
    if /usr/local/bin/nvke-agent --help 2>&1 | grep -q -- "-enable-spiffe"; then \
      NKE_AGENT_SPIFFE_ARG=" --enable-spiffe"; \
    fi; \
    NKE_AGENT_BUNDLE_ARGS=""; \
    if [ -n "${BUNDLE_SERVER_URL}" ]; then \
      NKE_AGENT_BUNDLE_ARGS=" --bundle-server-url ${BUNDLE_SERVER_URL}"; \
    fi; \
    if [ -n "${INDEX_FILE_URL}" ]; then \
      NKE_AGENT_BUNDLE_ARGS="${NKE_AGENT_BUNDLE_ARGS} --index-file-url ${INDEX_FILE_URL}"; \
    fi; \
    printf '%s\n' \
      "AGENT_ARGS=\"--disable-mlx5-rescan${NKE_AGENT_SPIFFE_ARG} --secure-server-port ${NODE_AGENT_PORT}${NKE_AGENT_BUNDLE_ARGS}\"" \
      'NKE_LOCAL_DEV=true' \
      > /etc/default/nvke-agent

# The kind base image ships containerd's root config at version 2, but tools that
# add drop-ins under /etc/containerd/conf.d (GPU Operator toolkit, kata-deploy) write
# them at the version of the containerd they find, and containerd refuses a drop-in
# newer than the root config. Migrate the shipped file once, at build time. The
# base image's entrypoint seds `snapshotter = "overlayfs"` to apply
# KIND_EXPERIMENTAL_CONTAINERD_SNAPSHOTTER, but migrate writes single quotes, so put
# the double quotes back and fail the build if any line the entrypoint edits is gone.
RUN set -eux; \
    config=/etc/containerd/config.toml; \
    want="$(containerd config default | sed -n "s/^version = //p")"; \
    containerd --config "${config}" config migrate > /tmp/containerd-config.toml; \
    sed -i "s/^\( *snapshotter = \)'overlayfs'$/\1\"overlayfs\"/" /tmp/containerd-config.toml; \
    grep -qx "version = ${want}" /tmp/containerd-config.toml; \
    grep -qx ' *snapshotter = "overlayfs"' /tmp/containerd-config.toml; \
    grep -qx ' *restrict_oom_score_adj = false' /tmp/containerd-config.toml; \
    grep -qF "address = '/run/containerd-fuse-overlayfs.sock'" /tmp/containerd-config.toml; \
    install -m 0644 /tmp/containerd-config.toml "${config}"; \
    rm /tmp/containerd-config.toml

# Pull order for docker.io and registry.k8s.io: CI mirror if one was given, then
# the local pull-through cache (`make registry-mirror`), then upstream. containerd
# tries each host in turn and falls back to `server`, so a host that does not
# resolve costs one failed dial. The hosts.toml contents are echoed into the build
# log; a pull that goes to upstream at dial-up speed is otherwise invisible.
# containerd reads certs.d under the host an image reference names, and charts
# such as Bitnami's postgresql name registry-1.docker.io rather than docker.io,
# so that host gets the same file.
ARG NKE_E2E_DOCKERHUB_MIRROR=
RUN set -eu; \
    mirror_block() { \
      [ -n "${NKE_E2E_DOCKERHUB_MIRROR}" ] || return 0; \
      printf '[host."https://%s"]\n  capabilities = ["pull", "resolve"]\n\n' "${NKE_E2E_DOCKERHUB_MIRROR}"; \
    }; \
    mkdir -p /etc/containerd/certs.d/docker.io /etc/containerd/certs.d/registry-1.docker.io /etc/containerd/certs.d/registry.k8s.io; \
    { printf 'server = "https://registry-1.docker.io"\n\n'; mirror_block; \
      printf '[host."http://registry-mirror:5000"]\n  capabilities = ["pull", "resolve"]\n'; } \
      > /etc/containerd/certs.d/docker.io/hosts.toml; \
    cp /etc/containerd/certs.d/docker.io/hosts.toml /etc/containerd/certs.d/registry-1.docker.io/hosts.toml; \
    { printf 'server = "https://registry.k8s.io"\n\n'; mirror_block; \
      printf '[host."http://registry-k8s-mirror:5000"]\n  capabilities = ["pull", "resolve"]\n'; } \
      > /etc/containerd/certs.d/registry.k8s.io/hosts.toml; \
    echo "--- /etc/containerd/certs.d/docker.io/hosts.toml"; \
    cat /etc/containerd/certs.d/docker.io/hosts.toml; \
    echo "--- /etc/containerd/certs.d/registry.k8s.io/hosts.toml"; \
    cat /etc/containerd/certs.d/registry.k8s.io/hosts.toml

# The etcd user the production node image creates; etcd-data-dir.service gives
# it /var/lib/etcd at every boot.
COPY systemd/etcd-data-dir.service /etc/systemd/system/
RUN set -eux; \
    useradd -r -s /bin/false -d /var/lib/etcd etcd; \
    chmod 0644 /etc/systemd/system/etcd-data-dir.service

# Install scripts cannot enable units without a running systemd; offline mode
# creates /etc/systemd/system/multi-user.target.wants/ symlinks so first boot
# preserves the same startup order we need for the local TPM-backed flow.
RUN set -eux; \
    SYSTEMD_OFFLINE=1 systemctl daemon-reload; \
    SYSTEMD_OFFLINE=1 systemctl disable nke-attestation.service 2>/dev/null || true; \
    SYSTEMD_OFFLINE=1 systemctl enable nvke-agent.service spire-agent.service etcd-data-dir.service; \
    if [ "${CAPD_SPIRE_ATTESTATION_METHOD}" = tpm ]; then \
      SYSTEMD_OFFLINE=1 systemctl enable swtpm-local.service; \
    else \
      SYSTEMD_OFFLINE=1 systemctl disable swtpm-local.service 2>/dev/null || true; \
    fi
