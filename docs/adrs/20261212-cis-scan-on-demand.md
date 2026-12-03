# Scan the management cluster against the CIS Kubernetes Benchmark on demand

**Status:** proposed
**Date:** 2026-12-12

## Context

NVIDIA Kubernetes Engine (NVKE) checks clusters against the CIS Kubernetes Benchmark in CI. The scan code in `controller/test/e2e/internal/kubebench` runs kube-bench v0.17.0 with its `cis-2.0` benchmark, and fails when it finds something the exception register (`exceptions.yaml`) does not list. The management cluster is scanned once, in the bootstrap lane, after `nvkectl bootstrap site` and before anything from `deploy/nico` is installed. None of these lanes block a merge.

After bootstrap, no scan runs on the management cluster again. Its configuration is set at bootstrap, so a later change to a node or a workload goes unnoticed until someone scans the cluster.

A scanner that runs on a schedule would find that drift without anyone asking, but it would become a permanent part of the deploy stack on every management cluster.

## Decision

NVKE does not run a scheduled CIS scan on the management cluster, and `deploy/nico` gets no scanner. A CIS scan is not critical enough to every installation to make it a permanent part of the deploy stack.

An operator scans the management cluster on demand, with the same kube-bench release, benchmark and exception register CI uses, as the operator docs describe (`docs/operate/scan-cis-benchmark.md`, #2572). An operator who wants regular scans runs that scan on their own schedule.

Workload clusters are unchanged: NVKE runs no scans inside them, and a customer who wants their cluster scanned runs the scan themselves.

## Consequences

Nothing new runs on the management cluster. The deploy stack, the release artifacts and NVIDIA Kubernetes Recipes (NVKR) stay as they are, and no pod gets `hostPID` or cluster-wide read access for scanning.

Drift between scans goes unnoticed until an operator scans. How often that happens is the operator's choice, and NVKE publishes no metrics, Events or alerts for CIS results.

CI keeps scanning every cluster it builds, so a release that changes the hardening NVKE applies is still caught before it ships, and an on-demand scan judges findings by the same rules as CI.

## Options considered

- **On demand, as the operator docs describe (chosen):** nothing is added to the deploy stack, and the operator decides when to scan.
- **A scanner in `deploy/nico` that shares CI's register and exposes metrics for NKTP to scrape:** drift would show up within an hour, and an alert could name the check and the node. It would add a module, an image, a publish workflow and an NVKR artifact, and run a root DaemonSet with `hostPID` on every node of every management cluster, for a check that does not need to run all the time.
- **A CronJob that pushes results over OTLP:** it is still a deploy stack item, and a pushed gauge drops out of queries a few minutes after its last sample, so an alert would stop firing while the check is still failing.
- **Trivy Operator:** it has its own CIS check IDs, so it cannot share the register, and it adds a vulnerability-scanning operator to the cluster.
- **The NVKE controller runs CI's scanner on a schedule:** no new image, but the controller would create privileged pods on its own cluster with an admin kubeconfig, and scans would stop whenever the controller does.
