# Artifact publication reference

This document describes NVKE's existing artifact build and publication
workflows. The source-only OSS release procedure and its validated SBOM
requirements are in [RELEASE.md](../RELEASE.md). Artifact publication is not a
requirement of that source-release deliverable. Paths and shell commands below
are relative to the repository root. The workflow behavior described here is
not disabled by the source-only documentation scope.

The publication details below are for internal maintainers with access to the
private artifacts. Publishing the controller image and chart, the agent
binaries and packages, `nvkectl`, the provisioned provider image or the node OS
images to GHCR, NVCR or S3/CloudFront does not make them public downloads; they
are private internal artifacts today. External users build from source: the
[OS image](../os-image/README.md#build-the-os-image), which they
[host for their site](operate/build-node-images.md),
[`nvkectl`](first-cluster.md#1-build-nvkectl), the
[controller and provisioned provider images](first-cluster.md#3-point-at-your-images)
and [the agent](../agent/README.md#get-the-agent).

## Versioning

NVKE uses [Semantic Versioning](https://semver.org/):

```
v<MAJOR>.<MINOR>.<PATCH>
```

| Increment | When |
|---|---|
| `PATCH` | Backwards-compatible bug fixes |
| `MINOR` | New backwards-compatible features |
| `MAJOR` | Breaking API or behavioral changes |

What counts as breaking differs per component, so each states its own surface.
For `nvkectl` that is [the CLI compatibility policy](../cli/docs/compatibility.md),
which lists the commands, flags, exit codes and output formats these increments
apply to, and the deprecation sequence a removal has to go through first.

## Release cadence

There is no fixed release schedule. Releases are made when a meaningful
set of features or fixes has accumulated on `main`, or when a security
patch requires an immediate out-of-band release.

## Creating a release

### 1. Tag the release

One tag releases the whole repository, and every component is released at that
version:

```bash
git tag -s v0.2.0 -m "Release v0.2.0"
git push upstream v0.2.0
```

A `v*` tag's artifacts are versioned by that tag. Every other build is
versioned by `git describe --tags --always --match 'v*'`, which carries the
nearest tag plus the commits since it, such as `v0.2.0-4-gabcdef`. Both come
from `release/hack/describe-version.sh`, which every publisher calls before it
pushes anything. On a commit with one tag the two agree; on a commit with
several, `git describe` prefers an annotated release over a beta and, of two
lightweight tags, the first by name, and only the tag run itself is named by
its own tag. The node agent baked into an OS image, and a qualification with
`commitDescribe`, still take the describe.

Components are released by that tag, not by a tag of their own: a component
release tag such as `agent/vX.Y.Z` or `controller/vX.Y.Z` starts nothing. A
component release candidate tag such as `controller/vX.Y.Z-rc.N` still starts
that component's publishers, but only on a commit no `v*` tag names, and what
they publish is versioned by the describe, not by the component tag. On a
tagged commit it would republish that tag's artifacts, so its run fails before
it pushes anything.

No workflow creates a GitHub Release. A release tag, and the nightly
`vX.Y.Z-beta.N` tags described under [pre-releases](#pre-releases), publish
artifacts through the workflows below:

| Workflow | `vX.Y.Z` | `vX.Y.Z-beta.N` |
|---|---|---|
| `agent-deb-publish.yml` | `.deb`s to the apt intake, NVCR and GHCR | `.deb`s to the apt intake without updating its `index.json`, and NVCR |
| `agent-artifact-nvcr.yml` | binaries on NVCR | binaries on NVCR |
| `agent-artifact.yml` | binaries on GHCR | nothing |
| `tag-publish.yml` (+ `cli-artifact.yml`, `cli-artifact-nvcr.yml`, `cli-s3-publish.yml`) | `nvkectl` on GHCR, NVCR, DSX and S3/CloudFront | `nvkectl` on GHCR, NVCR and S3/CloudFront |
| `image-nvcr.yml`, `chart-publish-nvcr.yml`, `chart-publish.yml` | controller image and chart; see below | controller image and chart on NVCR |
| `image-provisioned-nvcr.yml` | provider image on NVCR, promoted to GHCR and DSX | provider image on NVCR |
| `os-image-artifact.yml` | every qcow2 on NVCR; the qcow2s with their SBOMs and checksums, and `nvke-os-image-check`, on S3/CloudFront; version-tagged qcow2s on GHCR only when `NVKE_GITHUB_PUBLISH` names `os-image` | the same for the non-FDE qcow2s only |

A `vX.Y.Z-rc.N` tag publishes nothing; `tag-publish.yml` runs only the license
checks for it. Every publisher can also be dispatched by hand, which builds the
commit it runs on; its header says what a dispatch publishes.

### Switching GHCR publishing off

The Actions variable `NVKE_GITHUB_PUBLISH` lists the components whose
release-tagged artifacts go to GHCR. Unset, it means
`root,controller,cli,agent,cluster-api-provider-provisioned`, so every
component but `os-image`, whose qcow2s go to NVCR and S3 only. Set it to `none`
to stop every GHCR release publication, or list the components you want. NVCR, S3 and
CloudFront are not affected, and neither is the CI hand-off on GHCR: the `sha-`
and `edge` aliases of `agent` and `cli` and the `sha-` and `main-sha-` tagged
qcow2s of `os-image` keep flowing, because `agent/Makefile`, the NVCR and S3
publishers and the NICo VMs lane read them. Only the version-tagged aliases
stop. The variable must be a repository or organization variable; an
environment variable is not visible to the job conditions.

Set it under the repository's Settings, Actions, Variables, or with
`gh variable set NVKE_GITHUB_PUBLISH --body 'controller,cli'`. An empty value
counts as unset and gives the default list; only `none` means nothing. The
names, comma-separated with no spaces:

| Name | What GHCR gets when the name is listed |
|---|---|
| `root` | nothing; accepted so existing values keep working |
| `controller` | the `nvke-controller` image and the `charts/nvke-controller` chart |
| `cli` | the `cli` binaries, on a `vX.Y.Z-beta.N` tag as well as a release |
| `agent` | `agent` and `agent-deb` |
| `cluster-api-provider-provisioned` | the provider image |
| `nktp` | nothing; accepted so existing values keep working |
| `os-image` | the version-tagged qcow2s |

Every name is published from a `vX.Y.Z` tag.

An OS image that fails Packer or the boot-smoke test is never published.

The NVKE telemetry pipeline (NKTP) Helm chart is released from
[dsx-ai-factory/nvke-telemetry-pipeline](https://github.com/dsx-ai-factory/nvke-telemetry-pipeline),
not from this repository.

A `vX.Y.Z` tag publishes the controller image and Helm chart:

| Workflow | What it publishes |
|---|---|
| `image-nvcr.yml` | multi-arch image to `nvcr.io/<org>/nvke-controller`, promotes that released image to DSX as `nvcr.io/<dsx-org-team>/nvke-controller`, and promotes release tags to `ghcr.io/dsx-ai-factory/nvke/nvke-controller` |
| `chart-publish.yml` | chart to `ghcr.io/dsx-ai-factory/nvke/charts/nvke-controller` |
| `chart-publish-nvcr.yml` | chart to `nvcr.io/<org>/nvke-controller-chart` and `nvcr.io/<dsx-org-team>/nvke-controller-chart` |

Every `main` commit already publishes the image and chart to NVCR. GHCR receives
released versions only, which is why a chart built from a tag can safely point at
`ghcr.io/dsx-ai-factory/nvke/nvke-controller:<version>` while a chart built from `main` could not.
Releases before the repository moved to `dsx-ai-factory` on 2026-09-12 were promoted to
`ghcr.io/nvidia/nke/controller` instead: `controller/v0.1.1-rc.1` to `rc.3` are there,
`controller/v0.1.0` predates the promotion job, and the `rc.4` promotion failed, so that
image exists nowhere. Later releases land under `ghcr.io/dsx-ai-factory/nvke`.

### Image repository and pull secret names

The controller image is `nvke-controller` on every registry. The chart is `nvke-controller`
on GHCR and `nvke-controller-chart` on NVCR. The GHCR packages for releases cut before
this rename no longer exist: the images `nke-controller` and `controller` and the charts
`charts/cloud-workflow-engine`, `charts/controller` and `charts/nke-controller`. Nothing
was republished under the new name. GHCR holds the controller from `controller/v0.3.0-rc.1`
on, so a pin on an earlier tag or on `nke-controller` does not resolve there, and the
hardware lane cannot qualify an earlier release from GHCR.

The pull secret `svc-nke-ngc-imagepull` keeps its name. It is an NGC service account
provisioned outside this repository, so a rename means re-provisioning it on every site in
step with the chart reference. `chart-publish-nvcr.yml` adds it only to the NVCR-published
chart; the GHCR chart defaults to no pull secret.

A new GHCR package is created `internal`. Make it public in the package settings after the
first release that publishes it.

DSX receives the controller image from `image-nvcr.yml`, after the NVKE multi-arch
manifest exists, and the controller chart from `chart-publish-nvcr.yml`. It
does not receive the site validation image (`controller/test/e2e/Dockerfile`),
which is published nowhere: a site builds it from its controller's release tag
(see "Building the image yourself" in `controller/test/e2e/README.md`). Both
workflows use separate credentials from the same protected GitHub environment:

| Name | Type | Purpose |
|---|---|---|
| `NVKE_NGC_ORG` | variable | Source NGC org for `nvcr.io/<org>/nvke-controller` |
| `NGC_REGISTRY_TOKEN_NVKE` | secret | Read/write token for the source NVKE NGC org |
| `DSX_NGC_ORG_TEAM` | variable | Destination NGC org/team, for example `<org>/components-dev` |
| `NGC_REGISTRY_TOKEN_DSX` | secret | Write token for the DSX NGC org/team |

The source and destination both live on `nvcr.io`, but they may require different
NGC tokens. Docker auth stores one credential per registry host, so the DSX
promotion pulls the source image into a local OCI layout with the NVKE token, then
logs in with the DSX token and pushes that same index to
`nvcr.io/<dsx-org-team>/nvke-controller`. Immutable tags
(`sha-<commit>` and the git-described version) are treated as idempotent only
when an existing destination digest matches the source digest; a mismatch fails
the run. The `edge` tag is mutable and moves only on `main`.

The DSX chart is packaged from the controller chart as `nvke-controller-chart`,
the same chart artifact name used for the NVKE NVCR chart, and pushed to
`oci://nvcr.io/<dsx-org-team>`. Its chart version is the git describe string
without the leading `v`, while `appVersion` keeps the leading `v` so the
rendered Deployment pulls the same image tag promoted by `image-nvcr.yml`.

Push tags to `upstream`. A tag pushed to a fork still starts `tag-publish.yml`
there, which runs the license checks and builds nvkectl, but publishes nothing:
every publisher guards its publish jobs on this repository's ID.

### 2. Verify artifacts

After the tag push, confirm that every release pipeline completes successfully:

- **OS Image Artifact**: Packer, boot-smoke, then the NVCR and S3 publishers
  (GHCR only when `NVKE_GITHUB_PUBLISH` names `os-image`).
- **Image NVCR** and **Chart Publish NVCR**, and, when
  `NVKE_GITHUB_PUBLISH` names `controller`, **Chart Publish** and the promoted
  image at `ghcr.io/dsx-ai-factory/nvke/nvke-controller:<version>`.
- **Image Provisioned NVCR**.
- **Agent Deb Publish**, **Agent Artifact NVCR** and **Agent Artifact**.
- **Tag publish**, which builds nvkectl and publishes it to every channel.

## Verifying a published image

Container images carry a
[build-provenance attestation](https://docs.github.com/actions/security-guides/using-artifact-attestations-to-establish-provenance-for-builds)
over their index digest. It records the workflow, the ref and the commit that
built the image.

```bash
gh attestation verify \
  oci://ghcr.io/dsx-ai-factory/nvke/nvke-controller@sha256:<digest> \
  --repo dsx-ai-factory/nvke \
  --bundle-from-oci
```

`--bundle-from-oci` reads the attestation attached to the GHCR image. Without
it, the command fetches attestations from GitHub instead.

## Software bills of materials

The artifacts listed below have SBOMs; Helm charts have no SBOM of their own.
The format is **SPDX 2.3, as JSON**,
generated by [syft](https://github.com/anchore/syft) at the version pinned in
`make/tool-versions.mk` — `make print-SYFT_VERSION`. One document describes one
artifact, and every document is generated from the built artifact rather than
from this source tree, so it records what was actually built and not what a
build of this commit ought to select.

A node image also has a second document, in **CycloneDX 1.6, as JSON**, described
under [Node-image CycloneDX SBOM](#node-image-cyclonedx-sbom).

| Artifact | Document | Subject granularity | Where |
|---|---|---|---|
| `nvke-node-{fde,non-fde}-ubuntu-<rel>-<arch>.qcow2` | `nvke-node-…-<arch>.spdx.json` and `nvke-node-…-<arch>.cdx.json` | dpkg packages, from the image's own package database | S3, beside the disk |
| `nvke-controller` image | `controller-sbom-linux-<arch>.spdx.json` | image contents, scanned from the pushed image | workflow artifact on the **Image NVCR** run |
| `cluster-api-provider-provisioned` image | `cluster-api-provider-provisioned-sbom-linux-<arch>.spdx.json` | image contents, scanned from the pushed image | workflow artifact on the **Image Provisioned NVCR** run |

The `nvke-controller` Helm chart has no SBOM of its own. A
chart carries no components; it carries a reference to an image that does, and
that image's SBOM is the row above. An SBOM of the chart archive would list the
archive.

The granularity differs by artifact because the useful question differs. For a
node image it is "does this image carry <component>", and everything that
reaches the image — archive packages and our own `.deb`s alike — is a dpkg
entry, so the document is the image's package set. For a container image it is
the image's contents.

`nvkectl` and the agent `.deb`s have no published SBOM.

### Node-image CycloneDX SBOM

The `.cdx.json` beside each node disk is checked against the image's own dpkg
database before it ships, so it lists exactly the packages dpkg has on the
image:

- Each package has a purl, a version, and the licenses its
  `/usr/share/doc/<package>/copyright` names. A package that ships no copyright
  file, or whose copyright file names no license, carries the license
  `NOASSERTION`, never an empty list. Our own debs (`nvke-agent`, `spire-agent`,
  `nvke-cni-calico-manifests-*`) ship none. The image
  keeps every copyright file for this, though it strips the rest of
  `/usr/share/doc`.
- Each package carries its dpkg status as the property `nvke:dpkg:status`, for
  example `hold ok installed` or `install ok half-configured`, so a held or
  half-configured package is reported as one.
- Packages dpkg lists as `not-installed` or `config-files` are left out,
  because dpkg does not count them as installed. A `config-files` package can
  still leave its configuration files on the image.
- The share of packages with a license is the metadata property
  `nvke:license-coverage`, as `<licensed>/<total>`, and is in the build log.

The build fails if the document and the dpkg database disagree on a package's
name, architecture or version, or if the document does not validate against the
CycloneDX 1.6 schema. The validator is
[cyclonedx-cli](https://github.com/CycloneDX/cyclonedx-cli) at the version
pinned in `make/tool-versions.mk`.

### Retrieving one

A node-image SBOM sits on S3 beside its disk, with the same name as the disk
and `.spdx.json` or `.cdx.json` in place of `.qcow2`.

Answering "which of our artifacts contains `<component>`" is then a query over
the downloaded documents, for example with `jq`:

```bash
jq -r --arg c openssl \
  '.packages[] | select(.name | test($c)) | "\(.name) \(.versionInfo)"' \
  *.spdx.json
```

The two container images are scanned by their publish workflows, so their
documents are build artifacts on the run —
`gh run download <run-id> --name controller-sbom-linux-amd64.spdx.json`.

Verify images **by digest, not by tag**. A tag is a mutable pointer; the
attestation is over the digest, so a tag that moves no longer names the thing
that was attested. `crane digest <image>:<tag>` resolves the current one.

`--repo` is not optional decoration. It is what binds the attestation to *this*
repository; without an identity constraint you would only be establishing that
the artifact was built by some GitHub workflow somewhere. Use
`--signer-workflow` to pin it tighter still.

### What is attested

| Artifact | Attested subject | Where the attestation lives |
|---|---|---|
| `nvke-controller`, `cluster-api-provider-provisioned` on GHCR | the multi-arch index digest | attached to the image in GHCR as an OCI referrer |
| the same two images on NVCR | the same index digest | GitHub's attestation store only |

Attestations are made where the artifact lands. `crane copy` preserves an image
digest but does not carry its referrers, so each GHCR promotion attests the
image it just pushed rather than relying on the source.

### Verification before promotion

Promotion is the moment a candidate becomes authoritative, so the promotion
jobs verify rather than assume. `.github/actions/verify-attestation` wraps
`gh attestation verify` and fails the job on missing, unverifiable or
mismatched evidence; `image-nvcr.yml` and `image-provisioned-nvcr.yml` call it
in three places:

1. **Before the GHCR copy** and **before the DSX promotion**, over the NVCR
   index digest the `manifest` job published and attested. Nothing is copied
   until that passes.
2. **After the GHCR copy**, with `--bundle-from-oci`, so the check reads the
   referrer GHCR serves — the same path a consumer takes — rather than the
   GitHub API, which would have answered from the NVCR attestation over the
   same digest and proved nothing about what landed.

Each call pins the repository, the signer workflow, the source commit and the
source ref, and re-reads the attested subject digest out of the verified
statement. Mutable aliases — `sha-<commit>` on GHCR, `edge` on DSX — move only
after every gate above them has passed, so an alias never points at an image
the run has not finished vouching for. Nothing in either path rebuilds the
artifact it promotes: `crane copy` and `crane push` move the index the
`manifest` job created, and the digest is asserted equal on the far side.

It fails closed.

### Why GitHub attestations rather than cosign signatures

Both are keyless Sigstore under the hood — a Fulcio certificate issued against
the GitHub Actions OIDC token, recorded in a public transparency log, with no
signing key for this project to hold, rotate or leak. The differences that
decided it:

- **A build-provenance attestation is strictly more than a signature.** A
  cosign `sign` establishes that an identity vouched for some bytes. An
  attestation establishes what workflow built them, from which source revision.
  That is the same artifact the provenance work needs, so it is produced once.
- **`gh attestation verify --repo` is identity-safe by construction.** A bare
  `cosign verify` with no `--certificate-identity` accepts any valid Sigstore
  signature from anyone, which proves only that *something* signed it. The
  common command should not be the unsafe one.
- **GHCR is the public distribution point**, and it serves the OCI referrers
  API, so `push-to-registry` puts the attestation beside the image and
  verification needs the registry alone.

**No SLSA level is claimed.** Doing so requires evaluating every requirement for
a specific version and track, which has not been done.

### Not yet covered

The NVCR and DSX copies of the two images carry **no attestation in the
registry**. NVCR does not implement the OCI referrers API —
`/v2/<repo>/referrers/<digest>` returns a route-level 404 rather than an OCI
error — so `push-to-registry` has nowhere to put the bundle. The provenance for
the NVCR index exists in GitHub's attestation store, which is what the
promotion gates above read, and it can be verified by hand the same way:

```bash
gh attestation verify \
  oci://nvcr.io/<org>/nvke-controller@sha256:<digest> \
  --repo dsx-ai-factory/nvke \
  --signer-workflow dsx-ai-factory/nvke/.github/workflows/image-nvcr.yml
```

That needs network access to GitHub, so it is not a substitute for a bundle
beside the image: an air-gapped or offline consumer of the NVCR or DSX copies
still has nothing local to check. The DSX copy has no attestation of its own at
all — it shares the index digest, so the command above covers it, but only
because the digests match. Closing this properly needs either referrers support
from NGC or a second mechanism for those registries.

The other artifacts NVKE publishes — the Helm charts, the `agent` and `cli`
OCI artifacts, `agent-deb`, the `os-image` disks and their S3 copies — are not
attested. That is follow-up work along the pattern in `image-nvcr.yml`.

## Cluster Service

The manager, tenant API, operator API and state-containing chart use the
[Cluster Service publication workflow](../management-engine/docs/artifact-publication.md).
They use the shared repository version and source revision, with digest-pinned
images in each destination's chart. Images and charts publish only to NVCR;
betas stay in the NVKE destination, while main and release builds also go to DSX.

## Hotfix releases

For security patches that cannot wait for the next regular release:

1. Branch from the tag that needs patching: `git checkout -b fix/v0.1.1 v0.1.0`
2. Cherry-pick or apply the fix.
3. Follow steps 1–2 above with the patch version incremented.
4. Backport to `main` if the fix applies there too.

## Pre-releases

`.github/workflows/nightly-beta-tag.yml` tags a commit on `main` as the next
`vX.Y.Z-beta.N` each night. A beta tag publishes every component
under that version, as the table under [Tag the release](#1-tag-the-release)
shows, and starts Qualify e2e against the artifacts it published. It bakes the
non-FDE OS images only, so an RC cut from a beta carries no FDE image: FDE
images are first published, and first qualified, by the release tag.

For release candidates, append `-rc.N` to the version: `v0.2.0-rc.1`. An RC
tag publishes nothing of its own, so cut it on a commit a beta tag already
published and qualified; the RC's artifacts are that beta's. Give it the
beta's `vX.Y.Z`, and push it as a lightweight tag, not a signed one:

```bash
git fetch upstream --tags
git tag v0.2.0-rc.1 <beta-commit>
git describe --tags --always --match 'v*' <beta-commit>   # must print the beta, e.g. v0.2.0-beta.3
git push upstream v0.2.0-rc.1
```

On that commit `git describe` then still names the beta: of two lightweight
tags it takes the first by name, and `-beta` sorts before `-rc` of the same
`vX.Y.Z`. So a qualification of the RC, which resolves components by describe,
finds the beta's artifacts. An RC of a lower `vX.Y.Z` would sort first, and a
signed RC would win outright; either names versions nothing published. If the
check prints the RC, delete the local tag with `git tag -d` instead of pushing.

A release candidate can also be cut without anyone pushing it. When the
Qualify e2e run a nightly beta tag started passes every stream at scope
`golden-path` and stage `full`, `.github/workflows/rc-promotion.yml` tags
the beta's commit as the next `vX.Y.Z-rc.N` of the beta's version. A dispatched
or pull request run of Qualify e2e never promotes, and a re-run does not tag a
beta that an RC already names. It pushes only while the `NVKE_AUTO_RC`
repository variable is `true`; otherwise the run summary says what it would
have tagged.

The automatic RC is an unsigned lightweight tag, like an RC a person pushes and
the nightly betas; the workflow has no key to sign with in any case. It marks a candidate that qualified, not a release, so `git verify-tag`
does not apply to it. The signed annotated tag
[RELEASE.md](../RELEASE.md#publish-and-verify) requires is for the approved
release, which the release owner creates.

**The dot in `-rc.N` is load-bearing.** The tag patterns do not match
`v0.2.0-rc1`, so no workflow runs for it. The dot also gives the right ordering: `rc.2` sorts before
`rc.10`, while `rc2` sorts after `rc10`, because SemVer compares an all-digit
identifier as a number and anything else as text.
