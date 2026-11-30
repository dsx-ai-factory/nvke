# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
"""Drives the spike agent's control-plane bootstrap RPCs with grpcurl, standing in for the controller.

Usage:
  rpc.py init   <ip> <name> <operation-id> [--pki DIR]
  rpc.py join   <ip> <name> <seed-ip> <operation-id> [--pki DIR]
  rpc.py status <ip> <operation-id>
  rpc.py wait   <ip> <operation-id>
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


def ca(pki: pathlib.Path, stem: str) -> dict:
    return {"certificatePem": b64(pki / f"{stem}.crt"), "privateKeyPem": b64(pki / f"{stem}.key")}


def staged(path: str, src: pathlib.Path) -> dict:
    return {"path": path, "content": b64(src), "mode": 0o644, "owner": "root:root"}


def bootstrap(ip: str, name: str, pki: pathlib.Path) -> dict:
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
        "pki": {
            "local": {"clusterCa": ca(pki, "ca"), "etcdCa": ca(pki, "etcd/ca"), "frontProxyCa": ca(pki, "front-proxy-ca")},
            "serviceAccount": {"publicKeyPem": b64(pki / "sa.pub"), "privateKeyPem": b64(pki / "sa.key")},
        },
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


def main() -> None:
    p = argparse.ArgumentParser()
    p.add_argument("cmd", choices=["init", "join", "status", "wait"])
    p.add_argument("args", nargs="+")
    p.add_argument("--pki", default=str(REPO / "controller/nico-sim/var/spike-pki"))
    a = p.parse_args()
    pki = pathlib.Path(a.pki)

    if a.cmd == "init":
        ip, name, op = a.args
        print(json.dumps(call(ip, "InitControlPlane", {"operationId": op, "bootstrap": bootstrap(ip, name, pki)})))
    elif a.cmd == "join":
        ip, name, seed, op = a.args
        req = {
            "operationId": op,
            "bootstrap": bootstrap(ip, name, pki),
            "existingEtcdEndpoints": [f"https://{seed}:2379"],
            "etcdPeerUrl": f"https://{ip}:2380",
        }
        print(json.dumps(call(ip, "JoinControlPlane", req)))
    elif a.cmd == "status":
        ip, op = a.args
        print(json.dumps(call(ip, "GetControlPlaneBootstrapStatus", {"operationId": op})))
    else:
        ip, op = a.args
        last = None
        for _ in range(120):
            st = call(ip, "GetControlPlaneBootstrapStatus", {"operationId": op})
            o = st.get("operation", {})
            line = f"{o.get('phase')} step={o.get('step')} member={st.get('etcdMemberId', '')} {o.get('errorMessage', '')}"
            if line != last:
                print(time.strftime("%H:%M:%S"), line, flush=True)
                last = line
            if o.get("phase") in ("NODE_AGENT_OPERATION_PHASE_SUCCEEDED", "NODE_AGENT_OPERATION_PHASE_FAILED"):
                return
            time.sleep(3)
        sys.exit("timed out waiting for the operation")


if __name__ == "__main__":
    main()
