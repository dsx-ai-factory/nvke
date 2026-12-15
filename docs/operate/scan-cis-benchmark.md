# Scan a cluster against the CIS benchmark

This page describes how to scan a cluster with kube-bench and judge the result against NVIDIA Kubernetes Engine (NVKE)'s exception register, the same way NVKE's CI judges the clusters it builds. Run it on the management cluster after you [Bootstrap the management cluster](bootstrap-management-cluster.md), and again after you change the cluster's configuration. [CIS Kubernetes Benchmark compliance](cis-benchmark.md) explains which checks NVKE adopts and what the register is.

## Before you begin

- You have a checkout of `dsx-ai-factory/nvke` at the release you run, and Go 1.27.5 or later. The scan runs from the checkout, and the register it judges against is the one in that checkout.
- You have a kubeconfig for the cluster that can list nodes, and in the `default` namespace can create, list, read and delete pods, including pods that use the host's PID namespace and host paths, read pod logs, and create, list and delete service accounts. The scan creates:
  - one pod on each node, which shares the node's PID namespace, mounts host directories read-only and tolerates every taint;
  - one more pod on the first control-plane node, which reads the cluster as cluster-admin through that node's `/etc/kubernetes/admin.conf`, and a service account for it.

  It deletes them when the scan ends.
- Every node can pull `docker.io/aquasec/kube-bench:v0.17.0@sha256:6ec44f70a156bc2b622a421c6848b280bfd514fd28ae198d8e78ea1c943984ea`. The scan pins this digest and has no image override, so a mirror must serve it.

## Run the scan

1. From the root of the checkout, run the scan:

   ```bash
   NVKE_CIS_SITE_SCAN=true KUBECONFIG=<KUBECONFIG> \
     go test -C controller/test/e2e -run '^TestE2E$' -timeout 30m . \
     -args -ginkgo.label-filter=cis-site -e2e.artifacts-dir=<RESULTS_DIR>
   ```

   - `<KUBECONFIG>`: the absolute path to the cluster's kubeconfig.
   - `<RESULTS_DIR>`: the absolute path to a directory for the results, such as `/tmp/cis-scan`.

   Both paths must be absolute, because `go test -C` runs the scan from `controller/test/e2e` and a relative path resolves from there.

   The scan runs only when `NVKE_CIS_SITE_SCAN` is `true`, so it only scans the cluster you point it at. `go test` exits with `0` when the cluster passes, and with a non-zero status when it does not. Without `NVKE_CIS_SITE_SCAN=true`, `go test` also exits with `0`, but skips the scan and writes no summary, so the next step is how you confirm the scan ran. The scan does not clear `<RESULTS_DIR>`, so use a new, empty directory for each scan: a summary left by an earlier scan would look like this one's.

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

4. Confirm the scan removed its pods and service account. When a delete fails, the scan logs a warning and does not fail, so they can remain after a scan that passed:

   ```bash
   KUBECONFIG=<KUBECONFIG> kubectl get pods,serviceaccounts -n default -l app.kubernetes.io/name=kube-bench
   ```

   If the command lists any, delete them. Do this only when no other scan of the cluster is running: every scan uses the same label, so the command would also delete a running scan's pods.

   ```bash
   KUBECONFIG=<KUBECONFIG> kubectl delete pods,serviceaccounts -n default -l app.kubernetes.io/name=kube-bench
   ```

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

A workload cluster belongs to its customer. To scan one, the customer runs the same steps with the workload cluster's kubeconfig. On a workload cluster, section 5 findings are about the customer's workloads, and the customer decides what to do about them. The register excepts most of section 5, so a passing scan does not show that those workloads meet it. [Workload clusters](cis-benchmark.md#workload-clusters) says which findings to review.

## Next steps

- [CIS Kubernetes Benchmark compliance](cis-benchmark.md)
- [Observe NVKE and its clusters](observe.md)
