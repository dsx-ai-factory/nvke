# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
"""Creates cp-1..cp-3 in a running nico-sim with nvke-kubeadm-distro and a plaintext nvke-agent."""

import json
import os
import pathlib
import subprocess
import urllib.request

REPO = pathlib.Path(__file__).resolve().parents[2]
K8S_PATCH = os.environ.get("K8S_PATCH", "1.36.3")
SIM_URL = os.environ.get("SIM_URL", "http://localhost:18080")
FILES_URL = "http://172.30.0.1:18080/files/spike"

# The NVKE node image masks these because they race kubeadm's kubelet-start (os-image/SPEC.md).
PROVISION = f"""  - systemctl mask --now apt-daily.timer apt-daily-upgrade.timer unattended-upgrades.service
  - echo 'deb [trusted=yes] {FILES_URL}/apt ./' >/etc/apt/sources.list.d/nvke-spike.list
  - apt-get update -o DPkg::Lock::Timeout=600
  - DEBIAN_FRONTEND=noninteractive apt-get install -y -o DPkg::Lock::Timeout=600 nvke-kubeadm-distro-{K8S_PATCH}
  - curl -fsSL --retry 3 -o /tmp/nvke-agent.deb {FILES_URL}/nvke-agent.deb
  - DEBIAN_FRONTEND=noninteractive apt-get install -y -o DPkg::Lock::Timeout=600 /tmp/nvke-agent.deb"""


def main() -> None:
    template = (REPO / "controller/test/kubeadm/testdata/user-data.yml.tmpl").read_text()
    password_hash = subprocess.run(["openssl", "passwd", "-6", "nke"], check=True, capture_output=True, text=True).stdout.strip()
    for name in ("cp-1", "cp-2", "cp-3"):
        user_data = (
            template.replace("__HOSTNAME__", name).replace("__PASSWORD_HASH__", password_hash).replace("__K8S_PROVISION__", PROVISION)
        )
        payload = {
            "name": name,
            "tenantId": "d282929f-49d5-4dec-8d27-21ceb30ade19",
            "instanceTypeId": "a1b2c3d4-0005-4000-8000-000000000002",
            "vpcId": "a1b2c3d4-0002-4000-8000-000000000001",
            "labels": {"nvke.nvidia.com/node-id": name},
            "sshKeyGroupIds": [],
            "interfaces": [{"subnetId": "a1b2c3d4-0003-4000-8000-000000000001"}],
            "userData": user_data,
        }
        req = urllib.request.Request(
            f"{SIM_URL}/v2/org/novxwn552ssc/forge/instance",
            data=json.dumps(payload).encode(),
            headers={"Content-Type": "application/json", "Authorization": "Bearer nico-simctl-token"},
            method="POST",
        )
        with urllib.request.urlopen(req) as resp:
            created = json.load(resp)
        print(name, created.get("id"), created.get("status"))


if __name__ == "__main__":
    main()
