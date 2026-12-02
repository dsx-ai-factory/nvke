# CIS Kubernetes Benchmark demo

`demo.sh` shows, on the local Cluster API Docker (CAPD) stack, two scenarios:

1. A fresh NVKE workload cluster passes the kube-bench CIS scan: no finding outside the exception register, and no stale register entry.
2. The scan still passes, with the same findings, after the worker node pool is scaled up and the control plane is upgraded.

It runs the e2e entry `CAPD CIS demo` in [`controller/test/e2e/tenant_test.go`](../../controller/test/e2e/tenant_test.go) through `controller/hack/local-backend-e2e.sh`, the entrypoint behind `make test-e2e-capd-local`. The entry creates an encrypted cluster with three control-plane nodes and one worker on Kubernetes 1.36.3, scans it, scales the worker pool up and scans again, then upgrades the control plane to 1.36.4 and scans again. The upgrade is a patch release because the CAPD node image's kubeadm serves only its own minor version. A finding is compared by node role, check and status, so adding a node does not by itself change the findings.

## Run it

You need what `make test-e2e-capd-local` needs: see "Local CAPD e2e" in [`controller/test/e2e/README.md`](../../controller/test/e2e/README.md). The demo also needs `jq` and mikefarah's `yq`. On macOS the nodes use TPM attestation for SPIRE. If the node agents do not start because SPIRE rejects it, set `CAPD_SPIRE_ATTESTATION_METHOD=joinToken`, the attestation the Linux CI lanes use.

```bash
hack/cis-demo/demo.sh
```

It prints `PASS` or `FAIL` for each scenario and exits non-zero on any failure. Results go under `controller/.local/cis-demo/`, or `CIS_DEMO_STATE_DIR`: the JUnit report, the e2e log and each scan's `artifacts/kube-bench/<CLUSTER>/<PHASE>/results.json` and `summary.txt`.

The kind management cluster stays up after the run. Delete it with `kind delete cluster --name controller-capi`.
