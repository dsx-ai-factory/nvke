# NVKE Install

**Status:** proposed
**Date:** 2026-12-08

## Context

The NVKE install process relies on charts and images either built within this
repository or pulled from public sources.  These artifacts are assembled at
install time and there is no existing process to create a repeatable
package of artifacts to ensure consistent builds.

There are two install scenarios that `nvkectl` supports:

- seed: temporary, minimal install used to create the management plane cluster
- management plane: long-term install used to create all other Kubernetes
clusters

We need to define a process to create verifiably trusted bundles that still
provide per-install flexibility for location specific details such as names,
ip addresses, etc.

## Decision

We will create two new artifacts, one in the NVKE repository and one in NVKR.
These will define ownership boundaries for install content, install artifact
assembly and deploy time configuration.

- NVKR: recipes containing all artifacts required for install scenarios, where
  a scenario is a specific set of components, e.g. not all scenarios will have
  NKTP
- NVKE: install manifest

The NVKR artifact design is in
[NVKR ADR-34](https://github.com/dsx-ai-factory/nvkr/blob/main/docs/adr/0034-management-cluster-bundle-inputs.md).
Broadly, it will specify what components are needed for each install scenario.
The recipes will be consumed by an external system that will be responsible
for fetching, verifying and assembling all of the artifacts.

The install manifest has information to fetch the pre-created bundle for
installing an nvke controller stack.  This manifest will allow for one or two
nvke controller stacks as we will optionally install the management plane nvke
stack.

Each bundle in the manifest will contain:

- what is the deployment tool (e.g. helm, helmfile, argocd, etc)
- remote location of the bundle
- digest information
- install time settings
  - these are set from the operator's site spec
- optional metadata about the bundle
  - contents of bundle, name of the upstream build tool, etc

The install manifest at the top level will also contain which CAPI Provider
should be used to build the management plane cluster, denoted by
`siteNodeProvider`.  This can also be set via the sitespec field
`infra.provider`.  And `infra.provider` can be overridden by Env Var
(NVKECTL_INFRA_PROVIDER).  If both sitespec (via `infra.provider` or listed
Env Var) and install manifest set this value, they must agree or the install
will fail.

We will not be exposing this as its own subcommand yet, that work is deferred.

The first consumer of this workflow will be the bootstrap flow.  The design
of the bootstrap flow will be updated to:

- create site configuration
  - `nvkectl create sitespec --install-manifest <file>`
    - new subcommand added alongside existing `generate sitespec`
  - manually set any sitespec fields as needed, e.g. pre-existing nodes
- `nvkectl bootstrap site -f sitespec.yaml`
  - semantic validation of manifest
    - `nvkectl` makes no trust assertion, this is left to the operator
    - this will validate all `installTimeSettings` from the manifest file
      - all settings that rewrite artifact selection will be rejected
      - nvkectl rejects any install-time mapping that names an unknown sitespec field
  - fetch seed bundle
  - verify seed bundle
    - digest of bundle, as specified in install manifest
    - signature and signer identity, as configured by operator
  - create KinD cluster
  - install necessary secrets in cluster
  - install minimal nvke stack onto KinD as specified by install manifest
  - use values from site configuration to call nvke API for cluster creation
  - wait for cluster to be created
  - write out site admin kubeconfig
  - optionally destroy KinD seed cluster
  - optionally install full NVKE stack onto management plane cluster as
    specified by install manifest

There will also be an option in `nvkectl bootstrap site` to use an unsigned
bundle.  `nvkectl` will use the bundle and report that the install was
unverified.

NVKE will not populate the manifest or perform any build or bundling operations
itself. That activity is left to another tool which can consume the recipe and
render the install manifest, such as
[NVKR](https://github.com/dsx-ai-factory/nvkr/blob/main/docs/adr/0033-release-export.md).
This is an openly defined specification so anyone can write their own tool that
supports rendering the install manifest and building all needed artifacts.

## Consequences

NVKE ships no method itself for bundling its entire stack.  This creates
additional friction for users who want to have a local checkout which can be
deployed onto a real environment.

`nvkectl` needs access at install-time to the registry that contains the bytes
specified in the bundles.

## Options considered

- **Install Manifest Satisfied by External System (chosen):** dsx-ai-factory
components are not allowed to ship binaries so dsx is shipping a system to ship
binaries and nvke should rely on that
- **AICR catalog inside NVKE with External System satisfying manifest:**
creates a dependency for NVKE on AICR and the internal format AICR uses which
means NVKE would need to pin to specific AICR versions
- **Embedding Helm charts and values inside NVKE**: requires either rebuilding
`nvkectl` or a fresh checkout and means that any change to the deploy stack
requires a PR back to NVKE.
