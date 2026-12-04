# Scan the management cluster against the CIS Kubernetes Benchmark on a schedule

**Status:** proposed
**Date:** 2026-12-01

## Context

NVIDIA Kubernetes Engine (NVKE) only checks clusters against the CIS Kubernetes Benchmark in CI. The scan code in `controller/test/e2e/internal/kubebench` runs kube-bench v0.17.0 with its `cis-2.0` benchmark, and fails when it finds something the exception register (`exceptions.yaml`) does not list. The management cluster is scanned once, in the bootstrap lane, after `nvkectl bootstrap site` and before anything from `deploy/nico` is installed. None of these lanes block a merge.

After bootstrap, no scan runs on the management cluster again. Its configuration is set at bootstrap, so a later change to a node or a workload goes unnoticed. NVKE already installs the NVKE telemetry pipeline (NKTP) on the management cluster through `deploy/nico/nktp`. NKTP scrapes any `PodMonitor`, collects pod logs and Kubernetes Events, and sends them to the operator's backend.

The kubebench package is under `internal/` in the `controller/test/e2e` module, so code outside that module cannot import it.

## Decision

We will run kube-bench on the management cluster every hour, judge the results against the register CI uses, and report them through NKTP.

The kubebench package and its register move to a new module, `cis-scanner/`, which the e2e suite and the scanner both import. The register is compiled into the scanner binary, so each NVKE release carries its own. The scanner image is built on the same digest-pinned kube-bench image as CI. That image goes on the Dockerfile's `FROM` line so Dependabot can propose bumps, and a unit test fails when it differs from the one CI uses. As in CI, every check kube-bench runs for the benchmark counts, Level 1 and Level 2 alike.

The scanner runs as two workloads. A DaemonSet with `hostPID` and read-only host mounts runs the node checks on every node. A one-replica Deployment with no host access runs the cluster-wide section 5 checks with a read-only service account rather than an admin kubeconfig.

Each pod serves its latest results as Prometheus metrics, mainly `nvke_cis_check{check,node,status,verdict}` and `nvke_cis_last_scan_timestamp_seconds`, and a `PodMonitor` lets NKTP scrape them. For each finding the register does not cover, the scanner also emits a Warning Event and a JSON log line. Results are not stored in a CRD or ConfigMap. NKTP's backend keeps the history.

The scanner ships as a `cis-scanner` manifest item in `deploy/nico`, right after `nktp`, so it only runs on the management cluster. NVKE does not install anything on workload clusters for this. A customer who wants their cluster scanned runs the scan themselves.

## Consequences

CI and the management cluster are judged by the same rules, and a register change reaches both with a release. Drift on the management cluster shows up within an hour, and an alert rule can name the check and the node. If the scanner stops, its last-scan timestamp goes stale, and an alert can catch that too.

The management cluster gets a long-running root pod with `hostPID` on every node, and a pod that can list every pod and RBAC object in the cluster. Both only read, and the scanner's namespace lets only NKTP reach the metrics port.

The scanner fails check 5.2.3 itself, because it shares the host's PID namespace. NKTP's node exporter and SPIRE's node workloads fail it too, and no scan has checked the register against a cluster built from `deploy/nico` yet. Before the item lands, we scan such a cluster and add the entries it needs. Entries are not scoped to workloads, so the 5.2.3 entry will also cover any `hostPID` pod added later.

The repository gets a new module, an image and a publish workflow, and NVIDIA Kubernetes Recipes (NVKR) gets a new artifact. A release render refuses the item until the NVKR release has the image. Since the image is based on upstream kube-bench, its OS packages, and their CVEs, change with kube-bench's releases.

Events expire an hour after their last update, so they only serve as notifications. The history is in the metrics and NKTP's backend.

## Options considered

- **A scanner that shares CI's register and exposes metrics for NKTP to scrape (chosen):** one set of check IDs and rules, and a failing check keeps its series for as long as it fails.
- **A CronJob that pushes results over OTLP:** a pushed gauge drops out of queries a few minutes after its last sample, so an alert would stop firing while the check is still failing.
- **Trivy Operator:** it has its own CIS check IDs, so it cannot share the register, and it adds a vulnerability-scanning operator to the cluster.
- **The NVKE controller runs CI's scanner on a schedule:** no new image, but the controller would create privileged pods on its own cluster with an admin kubeconfig, and scans would stop whenever the controller does.
