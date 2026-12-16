#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Run a package's test/install.sh in a throwaway systemd container.
#   run-in-container.sh <install.sh> <deb>     (UBUNTU=24.04|26.04, default 24.04)
set -euo pipefail
script="$(cd "$(dirname "${1:?install.sh}")" && pwd)/$(basename "$1")"
deb="$(cd "$(dirname "${2:?deb}")" && pwd)/$(basename "$2")"
ubuntu="${UBUNTU:-24.04}"
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
img="nvke-pkgtest:${ubuntu}"
docker build -q --build-arg "UBUNTU=${ubuntu}" -t "${img}" "${here}" >/dev/null
cid="$(docker run -d --privileged --cgroupns=host --tmpfs /run --tmpfs /tmp "${img}")"
trap 'docker rm -f "${cid}" >/dev/null' EXIT
ready=""
for _ in $(seq 60); do
  s="$(docker exec "${cid}" systemctl is-system-running 2>/dev/null || true)"
  case "${s}" in running|degraded) ready=1; break ;; esac
  sleep 1
done
if [[ -z "${ready}" ]]; then
  # Running the test on a host that never booted fails as an unrelated systemctl error.
  echo "container systemd did not reach running or degraded in 60s (last state: ${s:-none})" >&2
  docker logs "${cid}" >&2 || true
  exit 1
fi
echo "container systemd: ${s}"
docker cp "${deb}" "${cid}:/opt/pkg.deb"
docker cp "${script}" "${cid}:/opt/install.sh"
docker exec -e NVKE_TEST_SKIP_KERNEL="${NVKE_TEST_SKIP_KERNEL:-1}" "${cid}" bash /opt/install.sh /opt/pkg.deb
