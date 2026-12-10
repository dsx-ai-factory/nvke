<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# The apt repository engine: reprepro and gpg behind two Go interfaces

**Status:** proposed
**Date:** 2026-12-08

## Context

[Build the node OS from a locked, single-origin apt repository](20261106-node-os-from-locked-repository.md)
decides that apt resolves a release into a lock, that exactly the locked package
set is published as one signed suite, and that the repository engine sits behind
a narrow boundary. NVKR keeps the release's signing, distribution and remote
publishing.

Once the lock is the exact set, the engine only stores debs, writes the indexes
and signs ([#2197](https://github.com/dsx-ai-factory/nvke/issues/2197)). #2197
asks for the choice and what it gives up to be recorded, for an interface generic
enough that the choice does not leak into lock, render or verify, and for an
in-memory fake. Its first user is
[#2208](https://github.com/dsx-ai-factory/nvke/issues/2208), in which
`nvke-os publish` puts the debs we build into suite `nvke-<version>`, with
components `main` and `kubernetes`, signs it with a local key, and serves it to
the image build.

Publishing runs wherever the image inputs are prepared: on the Linux CI host, in
the Linux Nix VM, in the macOS stock builder ([nix/README.md](../../nix/README.md)),
and on external runners. The macOS host is not one of them: it builds inside
the stock builder.

## Decision

We will build the repository with reprepro, make the key and sign with gpg, and
drive both from Go in `os-image/internal/aptrepo`, behind two small interfaces.

- **Engine and Signer.** An Engine adds debs to a component and publishes a suite
  with its components. A Signer signs a Release and exports the public key.
  Package `aptrepotest` holds an in-memory fake of each, and every unit test above
  the interfaces uses them.
- **No new Go dependency.** dpkg-deb reads a deb's control fields. There is no Go
  deb parser, OpenPGP library or compression library.
- **Signing is a separate step.** reprepro exports the suite unsigned, and the
  engine then signs the exported Release through the Signer into `InRelease` and
  `Release.gpg`. reprepro's `SignWith` hook is not used, so the Signer is the
  only code that touches the key and an external signer
  ([#2612](https://github.com/dsx-ai-factory/nvke/issues/2612)) can replace it.
  The local key is fresh for each build and signs only that build's suite.
  Release signing stays with NVKR, as the locked-repository record decides, and
  custody of that key is
  [#2216](https://github.com/dsx-ai-factory/nvke/issues/2216)'s.
- **One version per package and architecture.** reprepro keeps one version of a
  package per component and architecture, and does not fail on a second.
  Verified with reprepro 5.3.1 on Ubuntu 24.04: a newer second version silently
  replaces the first, an older one is skipped with a warning, and the command
  exits 0 either way. An `all` deb goes into every architecture, so it does the
  same beside a build of that package for one architecture. The engine
  therefore refuses, as an input error, a deb for an architecture in which the
  component already holds that package, counting `all` as every architecture.
  Builds of one package for different architectures sit side by side, so one
  suite can serve amd64 and arm64. It sets no `Limit`: Ubuntu 24.04 ships
  reprepro 5.3.1, which rejects that field as an unknown header.
- **Dates come from the clock.** The adapter removes `SOURCE_DATE_EPOCH` from the
  environment of every reprepro and gpg call. The macOS stock builder's devShell
  exports 1980, nixpkgs' default, and the adapter does not rely on every tool
  version on every path ignoring it.
- **A short `GNUPGHOME` under `/tmp`.** Where the system has no per-user runtime
  directory, as in a container, gpg-agent puts its socket inside `GNUPGHOME`. A
  Unix socket path must fit the kernel's socket address (`sun_path`), about 100
  bytes, and a home under a build or test directory can exceed it. gpg then
  fails with "can't connect to the gpg-agent", so the adapter makes its home
  under `/tmp` with a short name.

Where publishing runs, and how the tools get there. The reprepro and gnupg
additions below are the plan, made by #2208's publish change, not the tree today:

- **Linux CI host:** the bake job of
  [os-image-artifact.yml](../../../.github/workflows/os-image-artifact.yml), on
  the runners where `fetch-artifacts.sh` runs. Its `apt-get install` line gains
  reprepro and gnupg beside dpkg-dev.
- **Linux Nix VM and macOS stock builder:** [build-tools.nix](../../nix/build-tools.nix)
  gains reprepro. gnupg and dpkg are already there.
- **External runners** that call
  [compose-image-inputs.py](../../packer/scripts/compose-image-inputs.py) carry
  reprepro, gpg and `nvke-os` themselves.
- **Container tier:** the Go tests that run when `NVKE_OS_CONTAINER_RUNTIME`
  names podman or docker build their own tool image, installing reprepro and
  gnupg from the pinned Ubuntu snapshot
  ([ubuntu-snapshot.md](../ubuntu-snapshot.md)). The adapters are tested there.
- **macOS host:** runs neither tool. Its unit tests use the fakes.

#2197's three questions:

- **Which aptly features would we otherwise rebuild?** None that still matter.
  The lock already names the exact set, so mirror filtering and merging with an
  override order have nothing left to choose; the locked-repository record
  rejected aptly's dependency filter as a second resolver. snapshot.ubuntu.com
  and the lock freeze upstream, and a release is one suite, so aptly's snapshots
  add nothing. The lock is the record of what a suite holds, so no tool database
  has to outlive a build. reprepro publishes several components from one shared
  pool.
- **Where do debs from sources with no snapshot service live for the two-year
  window?** In the release's published repository, which the locked-repository
  record makes the guarantee of a rebuild. The engine pools them like any other
  deb, and their component lock pins each one by SHA256, for example
  [doca-ovs](../../packages/doca-ovs/lock/3.5.0.lock). This decision does not
  settle where that tree is kept: #2208 hands it over as an artifact (#2216) and
  leaves its storage to NVKR, the consumer or both.
- **Who enforces that a published suite never changes?** We do, not the tool.
  reprepro changes a suite whenever it is asked to and does not fail on a second
  version of a package, so the engine refuses a duplicate and a second publish of
  the same suite itself. That publishing a version that already exists fails,
  across builds, is #2612's, and this decision does not settle where that check
  runs.

## Consequences

What gets easier:

- Everything above the interfaces is unit-tested on every host, the macOS host
  included, with no tool installed. The choice of engine does not leak into lock,
  render or verify.
- An external signer implements Signer and nothing else changes. A library that
  drives the same tools can replace the adapter behind the same interfaces.
- reprepro and gnupg are packaged in Ubuntu and in nixpkgs, so each path installs
  them the way it installs its other tools.

What gets harder, and what this gives up:

- External runners carry two more tools, reprepro and gpg.
- The macOS host cannot publish natively. It publishes inside the stock builder,
  and the adapters are proven only in the container tier.
- Output is not byte-identical: each build makes a fresh key, and the Release
  carries the clock's date. Reproducible output is #2612's.

## Options considered

- **reprepro with gpg (chosen):** packaged on every path, it keeps one pool across
  suites and components and leaves signing to a step we own.
- **aptly:** its mirror filtering, snapshots, merges and database duplicate what
  the lock and snapshot.ubuntu.com already give.
- **A pure-Go engine:** rejected, because it re-implements what dpkg-deb, reprepro
  and gpg already do, and needs an OpenPGP library.
- **apt-ftparchive with gpg:** on every Debian host, but it keeps no bookkeeping
  across suites that share a pool (#2197's notes), so we would write that
  ourselves.
