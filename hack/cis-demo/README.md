# CIS Kubernetes Benchmark demo

`demo.sh` runs three scenarios on the local Cluster API Docker (CAPD) stack:

1. A new NVKE workload cluster passes the kube-bench CIS scan. The scan finds no violation outside the exception register and no stale register entry.
2. After the worker node pool is scaled up and the control plane is upgraded, the scan still passes and reports the same findings.
3. A scan finds a setting that was changed on the running cluster. The demo sets the API server's static pod manifest to mode 644 on one control-plane node, and check 1.1.1 reports it.

The script runs the e2e entry `CAPD CIS demo` in [`test/e2e/tenant_test.go`](../../test/e2e/tenant_test.go) through `controller/hack/local-backend-e2e.sh`, which is also what `make test-e2e-capd-local` runs. The entry takes these steps:

- It creates an encrypted cluster on Kubernetes 1.36.3, with three control-plane nodes and one worker, and scans it.
- It scales the worker pool up and scans again.
- It upgrades the control plane to 1.36.4 and scans again.
- It sets `/etc/kubernetes/manifests/kube-apiserver.yaml` to mode 644 on the first control-plane node through a privileged pod, and asserts that a scan reports check 1.1.1 on that node as its only violation.
- It restores the file's mode and asserts that the scan passes.

The register has no entry for check 1.1.1, so the scan has to report it. The upgrade is a patch release because the kubeadm in the CAPD node image supports only its own minor version. The demo compares findings by node role, check and status, so adding a node does not change them on its own.

## Run it

You need the same tools as `make test-e2e-capd-local`, which "Local CAPD e2e" in [`test/e2e/README.md`](../../test/e2e/README.md) lists. The demo also needs `jq` and mikefarah's `yq`.

On macOS the nodes use TPM attestation for SPIRE. If the node agents do not start because SPIRE rejects the attestation, set `CAPD_SPIRE_ATTESTATION_METHOD=joinToken`, which is the method Linux hosts without a virtual TPM use.

The cluster's nodes run as containers on Docker's disk. When less than 15% of that disk is free, the kubelet adds the `node.kubernetes.io/disk-pressure` taint to each node, and the scale and scan steps fail. Run `docker system df` before you start, and free space with `docker builder prune` if needed.

```bash
hack/cis-demo/demo.sh
```

The script prints `PASS` or `FAIL` for each scenario, and exits with a non-zero status if a scenario or the e2e run fails. It writes its results to `controller/.local/cis-demo/`, or to `CIS_DEMO_STATE_DIR` when you set it. The results include the JUnit report, the e2e log, and the `results.json` and `summary.txt` of each scan under `artifacts/kube-bench/<CLUSTER>/<PHASE>/`.

The kind management cluster keeps running after the script ends. To delete it, run:

```bash
kind delete cluster --name "${KIND_CLUSTER_NAME:-controller-capi}"
```
