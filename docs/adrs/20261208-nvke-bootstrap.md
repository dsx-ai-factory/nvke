# NVKE bootstrap

**Status:** proposed
**Date:** 2026-12-08

## Context

In an AI Factory, NVKE is responsible for creating and managing all Kubernetes
clusters.  However, NVKE also expects to run in a Kubernetes cluster.  This
means there must be a bootstrap solution for creation of the initial long-lived
cluster.

The current process involves a number of short term decisions including baking
helm charts and values into the `nvkectl` binary.

We will not be changing the directional design of the bootstrap flow but we will
be changing how and where artifacts are sourced from.  The current flow is
started and managed by `nvkectl bootstrap site -f sitespec.yaml`

bootstrap:

- create site configuration
  - `nvkectl generate sitespec <name> --nodes hosts.csv`
  - encodes all a-priori information including node and network information
- `nvkectl bootstrap site -f sitespec.yaml`
  - create KinD cluster
  - install necessary secrets in cluster
  - install minimal nvke stack onto KinD
  - use values from site configuration to call nvke API for cluster creation
  - wait for cluster to be created
  - write out site admin kubeconfig
  - optionally destroy KinD seed cluster

## Decision

We will create two new artifacts, one in the NVKE repository and one in NVKR.
These will define ownership boundaries for install content, install artifact
assembly and deploy time configuration.

- NVKR: recipes containing all artifacts required for seed and site install
- NVKE: install manifest

The NVKR artifact design is in
[NVKR ADR-34](https://github.com/dsx-ai-factory/nvkr/blob/main/docs/adr/0034-management-cluster-bundle-inputs.md).
Broadly, it will specify what components are needed for each install scenario.
The recipes will be consumed by an external system that will be responsible
for fetching, verifying and assembling all of the artifacts.

The install manifest has information to fetch the pre-created bundle for
installing an nvke controller stack.  This manifest will allow for one or two
nvke controller stacks as we will optionally install the site nvke stack.

Each bundle in the manifest will contain:

- what is the deployment tool (e.g. helm, helmfile, argocd, etc)
- remote location of the bundle
- digest information
- install time settings
  - these are set from the operator's site spec
- optional metadata about the bundle
  - contents of bundle, name of the upstream build tool, etc

The install manifest at the top level will also contain which CAPI Provider
should be used to build the site cluster, denoted by `siteNodeProvider`.  This
can also be set via the sitespec field `infra.provider`.  And `infra.provider`
can be overriden by Env Var (NVKECTL_INFRA_PROVIDER).  If both sitespec and
install manifest set this value, they must agree or the install will fail.

The bootstrap flow will now be:

- create site configuration
  - `nvkectl create sitespec --install-manifest <file>`
    - new subcommand added alongside existing `generate sitespec`
  - manually set any `installTimeSettings` as needed, e.g. pre-existing nodes
    - any `installTimeSettings` that re-write artifact locations will be rejected
- `nvkectl bootstrap site -f sitespec.yaml`
  - create KinD cluster
  - install necessary secrets in cluster
  - fetch seed bundle
  - verify seed bundle
    - digest of bundle, as specified in install manifest
    - signature and signer identity, as configured by operator
  - verify contents of seed bundle
    - digest of each artifact as specified in bundle
    - signature and signer identity, as configured by operator
  - install minimal nvke stack onto KinD as specified by install manifest
  - use values from site configuration to call nvke API for cluster creation
  - wait for cluster to be created
  - write out site admin kubeconfig
  - optionally destroy KinD seed cluster
  - optionally install full NVKE stack onto site cluster as specified by install manifest

NVKE will not populate the manifest or perform any build or bundling operations
itself. That activity is left to another tool which can consume the recipe and
render the install manifest, such as
[NVKR](https://github.com/dsx-ai-factory/nvkr/blob/main/docs/adr/0033-release-export.md).
This is an openly defined specification so anyone can write their own tool that
supports rendering the install manifest and building all needed artifacts.

## Consequences

This makes installation of the NVKE stack more straightforward
from NVKE's point of view.  The majority of the complexity around
sourcing, building and bundling the needed components is offloaded to
purpose-built tooling.

This means that NVKE ships no method itself for bundling its entire stack.
This creates additional friction for users who want to have a local checkout
which can be deployed onto a real environment.  A user is still able to build
the controller locally and run tests in the local tilt framework.

This means that `nvkectl` needs access at install-time to the registry
that contains the bytes specified in the bundles.

## Options considered

- **Install Manifest Satisfied by External System (chosen):** dsx-ai-factory
components are not allowed to ship binaries so dsx is shipping a system to ship
binaries and nvke should rely on that
- **AICR catalog inside NVKE with External System satisfying manifest:**
creates a dependency for NVKE on AICR and the internal format AICR uses, this
is best left out entirely
- **Embedding Helm charts and values inside NVKE**: requires either rebuilding
`nvkectl` or a fresh checkout and means that any change to the deploy stack
requires a PR back to NVKE.
