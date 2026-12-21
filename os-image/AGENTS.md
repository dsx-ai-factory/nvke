# AGENTS.md — `os-image/`

Reference node OS image (spec + Packer recipe), the `nvke-os-image-check`
connectivity binary, and the `nvke-os` / `nvke-os-node` CLIs.

**Module path:** `github.com/dsx-ai-factory/nvke/os-image`

The directory is `os-image/` on purpose. `image.yml` / `image-nvcr.yml` already
publish **container** images; this module is the Ubuntu qcow2 a node boots.

## What to read first

- [SPEC.md](SPEC.md) — bake vs cloud-init, ports, SPIFFE rules
- [README.md](README.md) — how to build the qcow2 and run the checker

## Layout

```text
SPEC.md                   # contract
packer/                   # QEMU golden-image build
files/                    # units + SPIRE template + first-boot script
cmd/nvke-os-image-check/   # checker entrypoint
cmd/nvke-os/              # image CLI: every verb, including build-only ones
cmd/nvke-os-node/         # node CLI: manifest and verify only (the same code as nvke-os)
internal/check/           # dial + gRPC reflection / GetKubeadmStatus
internal/oscli/           # shared command layer: usage contract, per-verb --format, exit codes
internal/errors/          # coded errors and their banded exit statuses
internal/runner/          # runs external programs behind an interface; Func stands in for it in tests
internal/aptrepo/         # apt repository Engine and Signer, and their reprepro and gpg adapter
internal/aptrepo/aptrepotest/ # in-memory Engine and Signer fakes for code above the engine
internal/verify/          # nvke-os verify: manifest-versus-lock comparison, as sets
internal/catalog/         # selects the Kubernetes catalog from the stream locks and the built debs
internal/publish/         # nvke-os publish: the signed local apt repository from the built debs
internal/containertest/   # container-tier harness: the runtime switch, tool images, containers, fixture debs
internal/provisiontest/   # container tests of provision.sh's and boot-smoke.sh's marked blocks and of the composer
```

## Versioning

The OS image is released with the rest of the repository by one `vX.Y.Z` tag.
An `os-image/vX.Y.Z` tag publishes nothing; an `os-image/vX.Y.Z-rc.N` tag still
starts `os-image-artifact.yml`, but it versions the image by the nearest `v*`
tag. See
[RELEASE.md](../RELEASE.md).

A release tag runs `.github/workflows/os-image-artifact.yml`: Packer bakes the
qcow2, `make boot-smoke` must pass, then the disk is published to NVCR and S3
(and under its version tag to `ghcr.io/dsx-ai-factory/nvke/os-image-*` only
when the repository variable `NVKE_GITHUB_PUBLISH` names `os-image`). A failed bake or smoke test does not publish.

`make` stamps `nvke-os-image-check`, `nvke-os` and `nvke-os-node` from:

```bash
git describe --tags --always --dirty --match 'v*'
```

## Commands

```bash
make build              # stamped bin/{nvke-os-image-check,nvke-os,nvke-os-node}, and asserts each stamp took
make compile            # type-check every package, no binary
make test
NVKE_OS_CONTAINER_RUNTIME=podman make test   # also runs the container tier; unset, the tier skips
make lint
make lock SERIES=26.04  # relock release/26.04.yaml in its pinned ubuntu image (Docker; debs from a bake)
make lock-check SERIES=26.04
make test-imds-guard    # advisory: the metadata service guard, from the nvke-node-identity deb, on a real kernel; needs Docker
```

CI runs the container tier with docker on amd64 and arm64 in
`.github/workflows/os-image-container-tests.yml`, an advisory job that is not
a branch-protection context; its absence is not a pass.

From the repository root, `make build` links the same binaries into the
repository's `bin/`, and `make version-check` runs each with `--version`.

## Constraints

- Do not bake SPIRE server address, trust domain, trust bundle, or join token.
- Do not default `nvke-agent` to `--disable-mtls`.
- Pin SPIRE and the TPM attestor plugin (version + sha256): `SPIRE_VERSION` /
  `TPM_PLUGIN_VERSION` in `make/tool-versions.mk`, which owns them for the
  whole repository, and digests in `packages/spire-agent/lock/`. Do not float
  `latest`, and regenerate the lock with `make lock` rather than hand-editing
  it. `TPM_PLUGIN_VERSION` also selects the server-side attestor and the CAPD
  bundles; `controller/hack/ci/prepare-capd-bundles.sh` and
  `controller/hack/capd-kindest-node/build-image.sh` read the pin rather than
  restating it, and `make tool-version-check` fails if anything declares it a
  second time. Three consumers embed the version inside an image tag or an apt
  package spec and so cannot be checked — `make/tool-versions.mk` lists them
  above the pin, and they move by hand in the same commit.
- Keep the generic image target's TCG development path. `image-native` requires
  usable native KVM; CI uses matching Linux KVM runners for both architectures.
  Package builds execute Linux kubeadm; matching Linux hosts build locally,
  other Linux hosts use the separate NixOS package-builder VM, and Apple
  Silicon macOS hosts use nixpkgs' stock Linux builder with the package-build
  devShell (`package-builder.sh` rejects Intel macOS). The shared
  QEMU helper also supports HVF for boot tools on macOS, and image bakes accept
  `ACCELERATOR=hvf` on Apple silicon as a development-only path that defaults
  to the `linux-generic` kernel (see `README.md`).
- Preserve `packages/spire-agent/` installation and the current package builders.
  `flake.nix` and `nix/` define the NixOS package-builder fallback; see `nix/README.md` for the integration status and Ubuntu-linkage checks.
- Run `make test-qemu` for QEMU selection and build-entrypoint changes; the
  module's `make test` also runs these tests.
- Run external tools through `internal/runner`; never import `agent/pkg/utils`.
  The one exception is the test harness `internal/containertest`, which runs
  the container runtime and `go` with `os/exec` so that it can report their
  raw stderr and exit codes. Run containers only through
  `internal/containertest`, behind `NVKE_OS_CONTAINER_RUNTIME`. Test code above
  the apt repository engine with the `aptrepotest` fakes.
- `nvke-agent` is built as a Debian package from this checkout's `agent/` source
  at bake time (`make -C agent deb-<arch>` in `fetch-artifacts.sh`), published
  into the build's signed suite, and installed in `provision.sh` with apt, not
  dpkg, from the build-only source, still with `NKE_AGENT_SKIP_START=1`. No
  prebuilt artifact is pulled. Its version is the checkout's
  `git describe --match 'v*'`. Keep the image's
  SPIRE ordering in `files/50-nvke-identity.conf`, shipped by the
  `nvke-node-identity` package and separate from `nvke-agent`'s own units.
  The same package ships the metadata service guard (`files/imds-guard.sh`,
  `nvke-imds-guard*.service`, `kubepods-imds-guard.conf`). Both agents require
  it through the packaged `files/50-nvke-imds-guard.conf` drop-in, not through
  `RequiredBy=` links. Bump the package's `DEB_VERSION` when any of them changes.
- Checker is a SPIFFE **client**. Do not embed a SPIRE server in the binary.
- New files need the Apache-2.0 SPDX header (`make license`). Cloud-init
  user-data cannot: `#cloud-config` must be line 1, so examples live in
  README/SPEC rather than `*.yaml`.
- Keep `nvke-os publish`'s logic in `internal/publish`. Its command in
  `internal/oscli` only maps flags, output and errors.
- Test code above the apt repository engine, `internal/publish` and the
  publish command among it, with the `aptrepotest` fakes and `runner.Func`,
  never the real reprepro, gpg or dpkg-deb; the container tier runs those.
- Never commit a signing key or keyring. `nvke-os publish` makes a fresh key
  each run and writes only its public half, into the repository it builds.
