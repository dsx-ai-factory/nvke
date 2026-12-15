# CIS Kubernetes Benchmark compliance

NVIDIA Kubernetes Engine (NVKE) configures the management cluster and every workload cluster it creates to the CIS Kubernetes Benchmark. NVKE's CI scans the clusters it builds with kube-bench, the open-source scanner for that benchmark: every check either passes, or has an entry in NVKE's exception register that says why it does not. [Scan a cluster against the CIS benchmark](scan-cis-benchmark.md) describes how to run the same scan on your cluster.

## Which checks NVKE adopts

NVKE adopts every check kube-bench runs for the benchmark it targets, from Level 1 and Level 2 of the benchmark alike. It does not pick a subset of Level 2 controls.

NVKE scans with kube-bench v0.17.0 and its `cis-2.0` benchmark, which follows CIS Kubernetes Benchmark 2.0.1. The image and benchmark are pinned in `controller/test/e2e/internal/kubebench/kubebench.go`, and change together when NVKE moves to a newer kube-bench release.

## What NVKE configures

NVKE renders these settings into the kubeadm configuration of every cluster it configures. Each one addresses the CIS check in the last column. A cluster whose control plane an earlier release configured can lack settings added since, as [Findings to expect on a running cluster](scan-cis-benchmark.md#findings-to-expect-on-a-running-cluster) describes.

| Component | Setting | Value | CIS check |
|---|---|---|---|
| kube-apiserver | Anonymous requests | Admitted only to the health and version endpoints and the public `cluster-info` ConfigMap, through the API server's authentication configuration | 1.2.1 |
| kube-apiserver | `--audit-log-maxbackup` | `10` | 1.2.18 |
| kube-apiserver | `--tls-cipher-suites` | AEAD suites with forward secrecy only | 1.2.29 |
| kube-apiserver | `--service-account-extend-token-expiration` | `false` | 1.2.30 |
| kube-controller-manager | `--terminated-pod-gc-threshold` | `12500` | 1.3.1 |
| kube-controller-manager | `--bind-address` | `127.0.0.1` | 1.3.7 |
| kube-scheduler | `--bind-address` | `127.0.0.1` | 1.4.2 |
| kubelet | `tlsCipherSuites` | AEAD suites with forward secrecy only | 4.2.12 |
| kubelet | `podPidsLimit` | `16384` | 4.2.13 |
| kubelet | `seccompDefault` | `true`, so a pod that names no seccomp profile runs under the container runtime's default profile | 4.2.14 |

The API server also writes an audit log under a policy NVKE ships, `controller/internal/kubeadmconfig/audit_policy.yaml`.

etcd encryption at rest is set per cluster. A cluster that encrypts etcd passes checks 1.2.27 and 1.2.28, and a cluster that does not fails them.

- **Management cluster:** encrypted unless the site spec sets `cluster.etcdEncryption` to `false`. The choice is made at bootstrap: a management cluster bootstrapped without encryption cannot be encrypted afterwards. See [nvkectl bootstrap site — site spec file spec](../../cli/docs/sitespec.md).
- **Workload clusters:** encrypted when created with `etcdEncrypted: true`, or once `enableEtcdEncryption` turns it on. Encryption cannot be turned off once it is on. See [Create a workload cluster](../workload-clusters/create.md).

## The exception register

The exception register, `controller/test/e2e/internal/kubebench/exceptions.yaml`, lists the checks NVKE accepts not passing as kube-bench reports them, each with its reason in NVKE's own words. A check that does not pass and has no entry fails the scan, such as 1.2.27 and 1.2.28 on a cluster that does not encrypt etcd. Because it is a file in the repository, each NVKE release carries the register that matches its configuration. An operator who needs an entry opens an issue on the NVKE repository with the check and why the cluster cannot pass it. Entries change only through pull requests, each with its reason.

An entry falls into one of these groups:

- **Checks kube-bench cannot verify.** kube-bench reports most of section 5 for a person to review, and cannot judge what an audit policy covers. Where NVKE meets such a check, the reason points at the code that shows it.
- **Checks NVKE meets another way.** For example, kubelets get their serving certificates through approved certificate signing requests rather than the file flags check 4.2.9 reads.
- **Choices NVKE makes on purpose.** For example, NVKE does not enable the `AlwaysPullImages` admission plugin, because pulling every image on every container start defeats images pre-loaded on nodes.
- **Components a cluster does not run.** OVN-Kubernetes clusters run no kube-proxy, so the kube-proxy checks have no kube-proxy to inspect.

An entry applies to every node of every cluster the scan judges. When a reason differs between the management cluster and workload clusters, the entry gives both.

## Workload clusters

NVKE configures a workload cluster's control plane and nodes, and the settings above apply to every workload cluster it creates. Your customer owns everything that runs in the cluster.

Section 5 of the benchmark covers that: role-based access control, pod security, network policies, secrets and other workload policy. On a workload cluster these checks are the customer's to decide.

The register excepts most section 5 checks by check number, on every cluster. A privileged container the customer runs, for example, is reported under check 5.2.2 and still does not fail the scan. kube-bench's audit for 5.2.2 also reads only each pod's `containers`, so it does not report privileged init containers or ephemeral containers at all. A passing scan therefore does not show that the customer's workloads meet section 5: review the excepted section 5 findings in the scan's `results.json` as well as its violations, and review init and ephemeral containers separately.

NVKE's CI scans the workload clusters it builds for testing, but NVKE does not scan a customer's workload cluster. A customer who wants to scan their cluster, once or on a schedule, runs kube-bench or the scan in [Scan a cluster against the CIS benchmark](scan-cis-benchmark.md) with their cluster's kubeconfig.

## Next steps

- [Scan a cluster against the CIS benchmark](scan-cis-benchmark.md)
- [Create a workload cluster](../workload-clusters/create.md)
