# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Disposable systemd host for packages/*/test/install.sh.
ARG UBUNTU=24.04
FROM ubuntu:${UBUNTU}
RUN apt-get update && apt-get install -y --no-install-recommends systemd systemd-sysv dbus kmod procps \
    && rm -rf /var/lib/apt/lists/*
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
