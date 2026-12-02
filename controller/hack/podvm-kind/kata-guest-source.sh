#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# The sources of the two guest files that up.sh reads from KATA_GUEST_DIR: the
# guest kernel vmlinux and the guest image kata-containers.img. Source it; do
# not run it.
#
# controller/hack/ci/podvm-e2e.sh builds both files from these names, in each
# run that gets none from its caller, and `podvm-e2e.sh guest-key` makes a
# word from this file that a cache keeps them by. This is the one place to
# change when the files come from another
# source, for example from an artifact of a registry. README.md of this folder
# and the README of the node image have the same names as text for a reader, so
# a change here is a change there. KATA_VERSION is also the default of up.sh
# and of kata-deploy-image.sh.
#
# shellcheck disable=SC2034  # read by the script that sources this file

if [[ "${BASH_SOURCE[0]}" == "${0}" ]]; then
  echo "error: source kata-guest-source.sh from another script" >&2
  exit 1
fi

# Kata Containers, whose tree builds the guest kernel, and the kernel that this
# release names. The options of cluster-api-provider-podvm/node-image/kernel
# go on top.
KATA_VERSION=4.4.0
KATA_REPO=https://github.com/kata-containers/kata-containers.git
KATA_KERNEL_VERSION=v6.18.62
KATA_KERNEL_URL=https://cdn.kernel.org/pub/linux/kernel/v6.x/

# Kata Containers 4.4.0 with the two changes of the Kata agent that the node
# image needs, until a release of Kata Containers has them. The guest image is
# built from this commit of this branch.
KATA_AGENT_REPO=https://github.com/dims/kata-containers.git
KATA_AGENT_BRANCH=integration/control-plane-kata-pods
KATA_AGENT_COMMIT=264bac84bd50406e1f4d7e9c4e01ae65eb4edf43
