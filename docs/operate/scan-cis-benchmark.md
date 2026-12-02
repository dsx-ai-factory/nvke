# Scan a cluster against the CIS benchmark

This page describes how to scan a cluster with kube-bench and judge the result against NVIDIA Kubernetes Engine (NVKE)'s exception register, the same way NVKE's CI judges the clusters it builds. Run it on the management cluster after you [Bootstrap the management cluster](bootstrap-management-cluster.md), and again after you change the cluster's configuration. [CIS Kubernetes Benchmark compliance](cis-benchmark.md) explains which checks NVKE adopts and what the register is.

## Before you begin

- You have a checkout of `dsx-ai-factory/nvke` at the release you run, and Go 1.27.4 or later. The scan runs from the checkout, and the register it judges against is the one in that checkout.
- You have a kubeconfig for the cluster with permission to create pods and service accounts in the `default` namespace, including pods that use the host's PID namespace and host paths. The scan creates:
  - one pod on each node, which shares the node's PID namespace, mounts host directories read-only and tolerates every taint;
  - one more pod on the first control-plane node, which reads the cluster through that node's admin kubeconfig, and a service account for it.

  It deletes them when the scan ends.
- Every node can pull `docker.io/aquasec/kube-bench:v0.17.0`.

## Run the scan

1. From the root of the checkout, run the scan:

   ```bash
   NVKE_CIS_SITE_SCAN=true KUBECONFIG=<KUBECONFIG> \
     go test -C controller/test/e2e -run '^TestE2E$' -timeout 30m . \
     -args -ginkgo.label-filter=cis-site -e2e.artifacts-dir=<RESULTS_DIR>
   ```

   - `<KUBECONFIG>`: the path to the cluster's kubeconfig.
   - `<RESULTS_DIR>`: a directory for the results, such as `/tmp/cis-scan`.

   The scan runs only when `NVKE_CIS_SITE_SCAN` is `true`, so it only scans the cluster you point it at. `go test` exits with `0` when the cluster passes, and with a non-zero status when it does not.

2. Read the summary:

   ```bash
   cat <RESULTS_DIR>/kube-bench/summary.txt
   ```

   The first line gives the verdict, and the second says how many findings the register excepts:

   ```text
   CIS benchmark scan of the site cluster (kube-bench cis-2.0): failed: 1 violation, 0 stale entries
   40 findings excepted by the register.

   Violations: add a register entry with a reason, or fix the cluster.
     5.2.3 WARN on example-cp-1 (control-plane): Minimize the admission of containers wishing to share the host process ID namespace (Manual)
   ```

   The summary names every cluster it scans this way a `site` cluster. The register is the same for the management cluster and workload clusters, so the verdict does not depend on that name.

3. For every node's full kube-bench report, read `<RESULTS_DIR>/kube-bench/results.json`.

## Read the result

The scan passes when it finds no violations and no stale entries.

| In the summary | Means | What to do |
|---|---|---|
| Violation | A check failed or warned on a node, and the register has no entry for it. The summary shows the node, the value kube-bench found and kube-bench's own explanation. | Fix the setting on the cluster. If NVKE renders the setting, open an issue on the NVKE repository. |
| Stale entry | The register names a check that kube-bench did not report. | Open an issue on the NVKE repository: the release's register and kube-bench disagree. |
| Unneeded entry | A check the register excepts passed on every node. | Nothing. It does not fail the scan, because the other kind of cluster can still need the entry. |

## Findings to expect on a running cluster

A cluster that has been running for a while can report findings that NVKE's CI clusters do not:

- **1.2.27 and 1.2.28**, when the cluster does not encrypt etcd at rest. See [CIS Kubernetes Benchmark compliance](cis-benchmark.md#what-nvke-configures).
- **Section 5 findings for workloads you installed.** Section 5 checks every workload on the cluster, not only NVKE's. For example, the NVKE telemetry pipeline (NKTP) runs a node exporter that shares the host's PID namespace, so a management cluster that runs NKTP reports check 5.2.3.
- **Settings added after the cluster was configured.** A cluster whose control plane an earlier NVKE release configured does not have the settings later releases render.

## Scan a workload cluster

A workload cluster belongs to its customer. To scan one, the customer runs the same steps with the workload cluster's kubeconfig. On a workload cluster, section 5 findings are about the customer's workloads, and the customer decides what to do about them.

## Next steps

- [CIS Kubernetes Benchmark compliance](cis-benchmark.md)
- [Observe NVKE and its clusters](observe.md)
