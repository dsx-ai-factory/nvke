# NVKE Install

**Status:** proposed
**Date:** 2026-12-08

## Context

The NVIDIA Kubernetes Engine(NVKE) install process relies on charts and images
either built within this repository or pulled from public sources.  
`nvkectl bootstrap site` installs from a bootstrap manifest embedded in the
binary (`nvkectl get bootstrap-manifest`), which pins chart versions but does
not verify digests. `--release` and `render deploy-path --release` can pin some
images to an NVIDIA Kubernetes Recipe (NVKR) release, but there is no process
to create a repeatable, verifiable package of all artifacts.

There are two install scenarios that are supported in NVKE:

- seed (via `nvkectl bootstrap`): temporary, minimal install used to create the management plane cluster
- management plane (via `deploy/nvke-deploy.sh install`): long-term install used to create all other Kubernetes
clusters

We need to define a process to create verifiably trusted bundles that still
provide per-install flexibility for location specific details such as names,
ip addresses, etc. and a contract for NVKE to consume these bundles.

## Decision

We will create two new sets of artifacts, one in the NVKE repository and one in
NVKR.  These will define ownership boundaries for install content, install
artifact assembly and deploy time configuration.

- NVKR: artifacts required for install scenarios (recipes, catalog, config),
  where each scenario has a different set of components.  
- NVKE: install manifest

The NVKR artifact design is in
[NVKR ADR-34](https://github.com/dsx-ai-factory/nvkr/blob/main/docs/adr/0034-management-cluster-bundle-inputs.md).
Broadly, it will specify what components are needed for each install scenario.
The recipes will be consumed by an external system that will be responsible
for fetching, verifying and assembling all of the bundles.

The install manifest has information to fetch the pre-created deploy bundles
for installing an nvke controller stack.  The information includes the location
of the bundles and additional metadata necessary for nvkectl to install nvke
controller stack.

Each bundle in the manifest will contain:

- what is the deployment tool (e.g. helm, helmfile, argocd, etc)
- location of the bundle
  - a signed bundle needs to be created within a CI system and will be stored
    remotely
  - `nvkr` can be run in a local mode to create non-signed bundles, these can
    be used for install but will produce a warning that the install was not
    verified
- digest information
- install time settings
- optional metadata about the bundle

The install manifest at the top level will also contain which Infra Provider
is expected to be used be used to build the management plane cluster, denoted
by `bootstrapInfraProvider`.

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
      - `--nvke-controller-image`, `--provisioned-provider-image` and their
        `NVKECTL_*` or `NVECTL_*` variables are rejected when an install manifest is
        used
  - fetch all specified bundles
    - seed and optionally management plane
  - verify all bundles and their charts
    - digest of bundle, as specified in install manifest
    - signature and signer identity, as configured by operator
    - digest of chart as specified in bundle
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

All artifacts in the `deploy` directory will be deprecated, moved under
`controller` and eventually deleted.   Release qualification relies on these
files and will be moved to the new bundles once they are ready.


## Consequences

NVKE ships no method itself for bundling its entire stack.  This creates
additional friction for users who want to have a local checkout which can be
deployed onto a real environment.

`nvkectl` needs access at install-time to the registry that contains the bytes
specified in the bundles.

All supported installers will need to be included on the host that the install
is run from.   Currently, that is only `helmfile`.

The host also needs `cosign`.  `nvkectl` runs it to verify the signature of
each bundle that comes from a registry.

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
