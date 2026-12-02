# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
"""Drives the spike agent's control-plane bootstrap RPCs with grpcurl, standing in for the controller.

Init and join repeat the same request until the operation finishes. Relay copies the shared PKI for join.

Usage:
  rpc.py init <ip> <name> <operation-id>
  rpc.py relay <seed-ip> <joiner-ip>
  rpc.py join <ip> <name> <seed-ip> <operation-id>
"""

import argparse
import base64
import json
import os
import pathlib
import subprocess
import sys
import time

HERE = pathlib.Path(__file__).resolve().parent
REPO = HERE.parents[1]
TESTDATA = REPO / "controller/internal/kubeadmconfig/testdata"
K8S_PATCH = os.environ.get("K8S_PATCH", "1.36.3")
ENDPOINT_IP = os.environ.get("ENDPOINT_IP", "172.30.0.4")
PORT = 50051


def b64(path: pathlib.Path) -> str:
    return base64.b64encode(path.read_bytes()).decode()


def staged(path: str, src: pathlib.Path) -> dict:
    return {"path": path, "content": b64(src), "mode": 0o644, "owner": "root:root"}


def bootstrap(ip: str, name: str) -> dict:
    config = (
        (HERE / "kubeadm.yaml.tmpl")
        .read_text()
        .replace("__NODE_NAME__", name)
        .replace("__NODE_IP__", ip)
        .replace("__ENDPOINT_IP__", ENDPOINT_IP)
        .replace("__K8S_PATCH__", K8S_PATCH)
        .replace("__ETCD_JOIN_ARGS__\n", "")
    )
    return {
        "cluster": {"clusterId": "cp50-spike", "kubernetesVersion": f"v{K8S_PATCH}", "isolated": True},
        "host": {"name": name, "advertiseAddress": ip},
        "kubeadmConfig": config,
        "stagedFiles": [
            staged("/etc/kubernetes/policies/audit-policy.yaml", TESTDATA / "audit_policy.yaml"),
            staged("/etc/kubernetes/oidc/auth-config.yaml", TESTDATA / "auth_config_anonymous_only.yaml"),
            staged(
                "/etc/kubernetes/patches/kube-apiserver-base-graceful-shutdown+merge.yaml",
                TESTDATA / "kube_apiserver_termination_grace_patch.yaml",
            ),
        ],
    }


def call(ip: str, method: str, body: dict) -> dict:
    out = subprocess.run(
        ["grpcurl", "-plaintext", "-max-time", "30", "-d", "@", f"{ip}:{PORT}", f"proto.NodeAgent/{method}"],
        input=json.dumps(body),
        capture_output=True,
        text=True,
    )
    if out.returncode != 0:
        sys.exit(f"{method} on {ip} failed: {out.stderr.strip()}")
    return json.loads(out.stdout or "{}")


def run(ip: str, method: str, req: dict) -> None:
    last = None
    for _ in range(120):
        resp = call(ip, method, req)
        o = resp.get("operation", {})
        line = f"{o.get('phase')} step={o.get('step')} member={resp.get('etcdMemberId', '')} {o.get('errorMessage', '')}"
        if line != last:
            print(time.strftime("%H:%M:%S"), line, flush=True)
            last = line
        if o.get("phase") in ("NODE_AGENT_OPERATION_PHASE_SUCCEEDED", "NODE_AGENT_OPERATION_PHASE_FAILED"):
            return
        time.sleep(3)
    sys.exit("timed out waiting for the operation")


def main() -> None:
    p = argparse.ArgumentParser()
    commands = p.add_subparsers(dest="cmd", required=True)
    for name in ("init", "join"):
        command = commands.add_parser(name)
        command.add_argument("ip")
        command.add_argument("name")
        if name == "join":
            command.add_argument("seed_ip")
        command.add_argument("operation_id")
    relay = commands.add_parser("relay", help="copy the shared PKI over the spike VMs' SSH connections")
    relay.add_argument("seed_ip")
    relay.add_argument("joiner_ip")
    a = p.parse_args()

    if a.cmd == "relay":
        subprocess.run(["bash", HERE / "bootstrap.sh", "relay", a.seed_ip, a.joiner_ip], check=True)
        return

    req = {"operationId": a.operation_id, "bootstrap": bootstrap(a.ip, a.name)}
    if a.cmd == "init":
        run(a.ip, "InitControlPlane", req)
    else:
        req["existingEtcdEndpoints"] = [f"https://{a.seed_ip}:2379"]
        req["etcdPeerUrl"] = f"https://{a.ip}:2380"
        run(a.ip, "JoinControlPlane", req)


if __name__ == "__main__":
    main()
