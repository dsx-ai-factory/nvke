# docs

Everything written down about NVKE, grouped by what you are trying to do. Some of
it lives beside the code it describes rather than in this directory, so this page
indexes both.

## Operator guide

The published operator guide, in reading order. It covers the same ground as
the site-bootstrap and tenant-cluster pages below, which it will replace.

| Document | Contents |
|---|---|
| [overview/what-is-nvke.md](overview/what-is-nvke.md) | What NVKE is, its parts, and who does what from Day 0 to Day 2 |
| [overview/supported-platforms.md](overview/supported-platforms.md) | The Kubernetes versions, networking, infrastructure providers, node OS and tools this release supports |
| [overview/preview-status.md](overview/preview-status.md) | What the preview supports and its known limitations |
| [get-started/quickstart-local.md](get-started/quickstart-local.md) | Evaluate NVKE on one Linux host with mock-NICo |
| [get-started/local-site.md](get-started/local-site.md) | The operator flow end to end on one machine: bootstrap a container node, install the management plane, create a workload cluster on simulated NICo |
| [operate/plan-installation.md](operate/plan-installation.md) | What to decide and gather before installing |
| [operate/build-node-images.md](operate/build-node-images.md) | Building node OS images, hosting their boot files over HTTP(S), checking downloads, and registering them for provisioning |
| [operate/build-and-verify-node-image.md](operate/build-and-verify-node-image.md) | Building the reference node image from `os-image/`, booting it, and checking it with `nvke-os-image-check` |
| [operate/prepare-nodes.md](operate/prepare-nodes.md) | Bringing the management cluster's nodes from first boot to what `nvkectl bootstrap site` requires |
| [operate/bootstrap-management-cluster.md](operate/bootstrap-management-cluster.md) | Writing the site spec and running `nvkectl bootstrap site` |
| [operate/install-management-plane.md](operate/install-management-plane.md) | Installing Cluster API and the `deploy/nico` deploy path on the management cluster, and admitting networks to the NVKE API |
| [operate/infrastructure-providers.md](operate/infrastructure-providers.md) | How NVKE uses an infrastructure provider, how a deployment selects one, how a provider is added, and how to see which provider a cluster uses |
| [operate/provider-nico.md](operate/provider-nico.md) | Confirming the management plane can request machines from NICo, its credentials, and the NICo IDs a cluster request needs |
| [operate/provider-launchlayer.md](operate/provider-launchlayer.md) | Confirming the management plane can request machines from LaunchLayer, its credentials, and the LaunchLayer IDs a cluster request needs |
| [operate/api-authentication.md](operate/api-authentication.md) | Turning on OIDC authentication for the NVKE API |
| [operate/api-authorization.md](operate/api-authorization.md) | Giving NVKE API callers the `admin` or `viewer` role, and enforcing it |
| [operate/adopt-management-cluster.md](operate/adopt-management-cluster.md) | Letting the NVKE controller adopt the management cluster it runs on, connecting its nodes to the management plane's SPIRE server, and adding worker node pools to it |
| [workload-clusters/ovn-kubernetes.md](workload-clusters/ovn-kubernetes.md) | Building, self-hosting and deploying OVN-Kubernetes artifacts |
| [workload-clusters/create.md](workload-clusters/create.md) | Creating a workload cluster |
| [workload-clusters/host-customization.md](workload-clusters/host-customization.md) | Writing files and running commands on each control-plane node before kubeadm, and updating them on an existing cluster |
| [workload-clusters/access.md](workload-clusters/access.md) | Getting a workload cluster's admin kubeconfig, giving the customer access, and connecting with `kubectl` |
| [workload-clusters/oidc.md](workload-clusters/oidc.md) | Making workload clusters accept tokens from the management plane and from your own OpenID Connect (OIDC) identity providers, and the identities they may not claim |
| [workload-clusters/node-pools.md](workload-clusters/node-pools.md) | Adding, scaling and removing node pools |
| [workload-clusters/upgrade.md](workload-clusters/upgrade.md) | Upgrading a workload cluster's Kubernetes version: control plane, then node pools |
| [Workload cluster Kubernetes certificate renewal](../controller/docs/certificate-renewal.md) | Scheduled and forced leaf certificate renewal, failure diagnostics and ownership-checked recovery |
| [operate/observe.md](operate/observe.md) | Metrics, dashboards, logs and status for NVKE and its clusters |
| [operate/troubleshoot.md](operate/troubleshoot.md) | Symptoms, causes and fixes for common failures |
| [operate/cis-benchmark.md](operate/cis-benchmark.md) | Which CIS Kubernetes Benchmark checks NVKE adopts, the settings it renders for them, the exception register, and what workload cluster customers own |
| [operate/scan-cis-benchmark.md](operate/scan-cis-benchmark.md) | Scanning a cluster with kube-bench, judging it against the exception register, and reading the result |
| [operate/debug-nicoidentity-credentials.md](operate/debug-nicoidentity-credentials.md) | Reading CAPNICo's credential check on a `NicoIdentity` with `kubectl`: whether the result is current, what each reason means, and why a result is stale or missing |
| [operate/change-nvlink-partition.md](operate/change-nvlink-partition.md) | Setting or replacing a NICo node pool's NVLink logical partition, and attaching its existing nodes through the NICo instance API |

## Start here

| Document | Contents |
|---|---|
| [dsx-stack.md](dsx-stack.md) | Where NVKE sits in the DSX component ecosystem (NICo, AICR, CRE, Nodewright, NVSentinel) |
| [concepts.md](concepts.md) | The terms the rest of the documentation uses |
| [first-cluster.md](first-cluster.md) | Three paths to a running cluster, driven by `nvkectl` |
| [lifecycle.md](lifecycle.md) | Day 0 → Day 1 → Day 2 operational lifecycle |
| [architecture.md](architecture.md) | The modules, how a cluster request flows through them, and what is deployed where |
| [adrs/20261105-capi-architecture.md](adrs/20261105-capi-architecture.md) | Planned composable architecture: reusable CAPI providers, operator curation, and customer APIs |
| [adrs/20261106-configuration-driven-jwt-authentication.md](adrs/20261106-configuration-driven-jwt-authentication.md) | Proposed bearer JWT authentication for NVKE APIs, with trusted issuers set by a versioned configuration document |
| [adrs/20261106-pluggable-authorization.md](adrs/20261106-pluggable-authorization.md) | Proposed shared authorization library for NVKE APIs, with pluggable decision backends |
| [adrs/20261123-adopt-own-cluster.md](adrs/20261123-adopt-own-cluster.md) | Proposed adoption, by an NVKE controller, of the cluster it runs on, so NVKE can manage its worker node pools |
| [adrs/20261130-cluster-service-tenant-namespaces-and-component-permissions.md](adrs/20261130-cluster-service-tenant-namespaces-and-component-permissions.md) | Proposed Cluster Service tenant namespaces and component permissions: the tenant comes from the token, and each tenant has its own namespace |
| [NVKE install](adrs/20261208-nvke-install.md) | Install Re-design |

## Working on the code

| Document | Contents |
|---|---|
| [getting-started.md](getting-started.md) | Local development setup, and building and testing each module |
| [development.md](development.md) | The checks to run before opening a pull request, and which ones a laptop cannot reproduce |
| [go-workspace.md](go-workspace.md) | The Go workspace, which modules are in it, and how to keep `go.work.sum` current |
| [coverage-policy.md](coverage-policy.md) | What coverage is collected, what CI does with it, and why no threshold gates a merge |
| [kubernetes-minor-versions.md](kubernetes-minor-versions.md) | What to change when NVKE adds, supports or drops a Kubernetes minor version |
| [adrs/20261014-adr-conventions.md](adrs/20261014-adr-conventions.md) | Accepted decision on ADR scope, placement, format, and lifecycle |
| [adrs/20261106-shared-nvke-crd-chart.md](adrs/20261106-shared-nvke-crd-chart.md) | Proposed shared schema packaging and ownership across NVKE installers |
| [issue-triage.md](issue-triage.md) | How issues are triaged: the `needs-triage` and `priority/*` labels, who sets them, and what the automation does |
| [pull-request-triage.md](pull-request-triage.md) | How pull requests are triaged: the issue each one needs, how it is routed to reviewers, and how it is vetted before CI runs |
| [../CONTRIBUTING.md](../CONTRIBUTING.md) | How to get a change reviewed and merged |
| [../.github/workflows/README.md](../.github/workflows/README.md) | How CI is wired, and the invariants a new workflow has to hold to |

## Standing up a site

| Document | Contents |
|---|---|
| [site-bootstrap/overview.md](site-bootstrap/overview.md) | How a site controller is bootstrapped |
| [site-bootstrap/installation.md](site-bootstrap/installation.md) | Downloading and installing `nvkectl` |
| [site-bootstrap/configuration.md](site-bootstrap/configuration.md) | The site spec file that describes a site |
| [site-bootstrap/pre-provisioned-nodes.md](site-bootstrap/pre-provisioned-nodes.md) | Using hosts that are already provisioned |
| [site-bootstrap/custom-base-os.md](site-bootstrap/custom-base-os.md) | Running on a base OS other than the reference image |
| [site-bootstrap/deploy-repository.md](site-bootstrap/deploy-repository.md) | The deploy repository and what it holds |
| [site-bootstrap/infrastructure-providers.md](site-bootstrap/infrastructure-providers.md) | Installing Cluster API and an infrastructure provider on a site cluster |
| [../cli/docs/sitespec.md](../cli/docs/sitespec.md) | Every field of the site spec file, with its type |
| [../cli/docs/reference/README.md](../cli/docs/reference/README.md) | Every `nvkectl` command and flag, generated from the CLI itself |
| [../cli/docs/bootstrap-troubleshooting.md](../cli/docs/bootstrap-troubleshooting.md) | Where a failed bootstrap leaves its evidence, how to read the error, common failures and when to re-run |

## Running tenant clusters

| Document | Contents |
|---|---|
| [tenant-clusters/node-lifecycle.md](tenant-clusters/node-lifecycle.md) | What happens to a node through its life |
| [tenant-clusters/kubernetes-api-access.md](tenant-clusters/kubernetes-api-access.md) | How operators, automation and Site Controller services reach and authenticate to tenant Kubernetes APIs |
| [tenant-clusters/certificate-renewal.md](tenant-clusters/certificate-renewal.md) | Scheduled and forced T2 leaf renewal, preflight, terminal verification and recovery |
| [tenant-clusters/kubelet-serving-certificates.md](tenant-clusters/kubelet-serving-certificates.md) | Kubelet-serving identity validation, CSR signing, installation and troubleshooting |
| [../controller/docs/authenticating-to-the-api.md](../controller/docs/authenticating-to-the-api.md) | Authenticating to the API |
| [../controller/docs/configuring-api-authentication.md](../controller/docs/configuring-api-authentication.md) | Turning API authentication on, including RBAC for `nvkectl` |
| [design/README.md](design/README.md) | Design records and proposals; status is stated at the top of each |
| [design/byo-os.md](design/byo-os.md) | Proposal: bringing your own OS image |
| [design/multi-oidc-provider-support-design.md](design/multi-oidc-provider-support-design.md) | Design: multiple OIDC providers |
| [design/kubernetes-feature-gates.md](design/kubernetes-feature-gates.md) | Proposal: operator-set Kubernetes feature gates on workload clusters, with its [ADR](../controller/docs/adrs/20261102-workload-cluster-feature-gates.md) |

## Operating a site

| Document | Contents |
|---|---|
| [operations/upgrade.md](operations/upgrade.md) | Pointer to the workload cluster upgrade page and to the upgrade limitations in preview status |
| [operations/crd-group-migration.md](operations/crd-group-migration.md) | Copying existing CRs to the `internal.nvke.nvidia.com` group on an existing site |
| [operations/label-domain-migration.md](operations/label-domain-migration.md) | What the move to the `nvke.nvidia.com` label and annotation domain means for an existing site |
| [site-operations/certificate-renewal.md](site-operations/certificate-renewal.md) | Site-management certificate renewal for NVKE fleet operators |
| [operations/observability.md](operations/observability.md) | Temporal UI, CWE logs, database health, and CAPNICo diagnostics |
| [operations/credential-lifecycle.md](operations/credential-lifecycle.md) | OSS alpha credential inventory, supported procedures, CA limits, monitoring, audit and evidence |
| [../controller/docs/etcd-encryption-key-rotation.md](../controller/docs/etcd-encryption-key-rotation.md) | Existing T2 key rotation, phase-specific recovery and preexisting-object rewrite proof |
| [../controller/docs/credential-monitoring.md](../controller/docs/credential-monitoring.md) | Actual expiry inspection, configuration bounds, metrics and alert delivery |
| [../controller/docs/credential-audit.md](../controller/docs/credential-audit.md) | Versioned lifecycle audit, manual evidence tool, ledger export and retention limits |
| [operations/faq.md](operations/faq.md) | Common bootstrap and tenant cluster failure modes |
| [nktp/site-telemetry/getting-started.md](nktp/site-telemetry/getting-started.md) | Management cluster telemetry: what NKTP collects and what the deploy path needs |
| [nktp/site-telemetry/configuration.md](nktp/site-telemetry/configuration.md) | What the site's NKTP values change, connecting a real backend, and overriding values safely |
| [nktp/site-telemetry/monitoring-a-service.md](nktp/site-telemetry/monitoring-a-service.md) | How a service owner gets a service's metrics scraped by NKTP |
| [nktp/site-telemetry/verification.md](nktp/site-telemetry/verification.md) | Checking every telemetry signal end to end after an install |
| [nktp/site-telemetry/troubleshooting.md](nktp/site-telemetry/troubleshooting.md) | Telemetry failures seen on management clusters, and their fixes |

## Running NVKE telemetry pipeline (NKTP)

NKTP itself, the chart and its documentation, lives in
[dsx-ai-factory/nvke-telemetry-pipeline](https://github.com/dsx-ai-factory/nvke-telemetry-pipeline).
The pages under `nktp/site-telemetry/`, listed above, cover how NVKE installs
and configures it on a management cluster.

## The modules

Each module has its own README. `go.work` is the list of record for which modules
exist.

| Module | Document |
|---|---|
| Cloud Workflow Engine | [../controller/README.md](../controller/README.md) |
| Node agent | [../agent/README.md](../agent/README.md) |
| `nvkectl` | [../cli/README.md](../cli/README.md) |
| Generated API | [../controller/api/README.md](../controller/api/README.md) |
| `nico-sim` VM and container simulator | [../controller/nico-sim/README.md](../controller/nico-sim/README.md) |
| Reference node OS image | [../os-image/README.md](../os-image/README.md) |
| Cluster API provider | [../cluster-api-provider-provisioned/README.md](../cluster-api-provider-provisioned/README.md) |
| CAPD reboot test helper | [../controller/hack/capd-reboot-controller/README.md](../controller/hack/capd-reboot-controller/README.md) |

Deeper module documentation:

| Document | Contents |
|---|---|
| [../agent/docs/DESIGN.md](../agent/docs/DESIGN.md) | The node agent's architecture and API surface |
| [../agent/docs/SECURITY.md](../agent/docs/SECURITY.md) | The node agent's security context |
| [../os-image/SPEC.md](../os-image/SPEC.md) | The contract a node image has to meet |
| [../controller/profiles/README.md](../controller/profiles/README.md) | External profiles |
| [../controller/deploy/charts/controller/README.md](../controller/deploy/charts/controller/README.md) | The engine's Helm chart and its values |
| [../build/README.md](../build/README.md) | The per-component build and publish scripts |
| [../os-image/README.md](../os-image/README.md) | Node image build, FDE/non-FDE variants, release |

## Tests

| Document | Contents |
|---|---|
| [../test/e2e/README.md](../test/e2e/README.md) | The end to end suite |
| [../hack/rotation-demo/README.md](../hack/rotation-demo/README.md) | Credential renewal/key-rotation evidence collector (no live evidence included) |
| [../hack/mokka-demo/README.md](../hack/mokka-demo/README.md) | Simulated GPU nodes with Mokka: a node pool, GPU Operator and a GPU pod, without GPUs |
| [qualification/overview.md](qualification/overview.md) | Release qualification: what it is, what a run proves, and what is not covered yet |
| [qualification/hardware-qualification.md](qualification/hardware-qualification.md) | Running the hardware lane, in CI or from a workstation with `qualify local`: starting a run, following it, and reading its results; validating a kept management cluster with `qualify validate` |
| [qualification/hardware-qualification-design.md](qualification/hardware-qualification-design.md) | How a candidate is qualified on real hardware, layer by layer, and why |
| [qualification/environments.md](qualification/environments.md) | Declaring the infrastructure a run can execute against |
| [qualification/triage.md](qualification/triage.md) | Telling a site fault from a code defect on a failed hardware run |
| [../controller/integration-test/README.md](../controller/integration-test/README.md) | The integration tests |
| [../controller/nico-sim/docs/e2e-testing.md](../controller/nico-sim/docs/e2e-testing.md) | End-to-end testing for nico-sim's VM backend |

## Project and process

| Document | Contents |
|---|---|
| [../README.md](../README.md) | The repository overview |
| [../SECURITY.md](../SECURITY.md) | Reporting a vulnerability |
| [../SUPPORT.md](../SUPPORT.md) | Support channels |
| [../GOVERNANCE.md](../GOVERNANCE.md) | How the project is governed |
| [../MAINTAINERS.md](../MAINTAINERS.md) | Who maintains what |
| [../CODE_OF_CONDUCT.md](../CODE_OF_CONDUCT.md) | Expected conduct |
| [../RELEASE.md](../RELEASE.md) | Source releases, build instructions, validated SBOM evidence, approval and recovery |
| [artifact-publication.md](artifact-publication.md) | Existing binary, image and chart publication workflows and artifact verification |

## For coding agents

`AGENTS.md` files carry instructions for AI coding agents, not for people. There
is one at the repository root, and one in
[../agent/AGENTS.md](../agent/AGENTS.md),
[../controller/AGENTS.md](../controller/AGENTS.md) and
[../os-image/AGENTS.md](../os-image/AGENTS.md).

## Not indexed here

Left out on purpose, because they are machine written or scoped to one piece of
work rather than to a reader:

- the generated `THIRD_PARTY_NOTICES.md` files, and the bundles under `generated/`
- the working notes under `controller/hack/bgp-containers/`
- package-level notes that sit beside the code they describe, such as
  `controller/internal/rollout/README.md`. They are for whoever is editing that
  package, and indexing every one of them here would bury the documents that are
  written for a reader.
