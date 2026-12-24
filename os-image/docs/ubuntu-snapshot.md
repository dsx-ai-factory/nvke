<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# The Ubuntu snapshot a release is built from

A bake takes Ubuntu packages from the live archive unless it is told
otherwise. A release takes every Ubuntu package from one snapshot of the
archive on [snapshot.ubuntu.com](https://snapshot.ubuntu.com), so two builds of
the same commit install the same versions
([#2206](https://github.com/dsx-ai-factory/nvke/issues/2206)). This is
transitional: the release lock (#2204) will take over the snapshot ID, and the
signed suite (#2213) will replace the snapshot sources.

## Which builds use it

- A tag (`vX.Y.Z`, `vX.Y.Z-beta.N` or `os-image/vX.Y.Z-rc.N`) builds a release,
  and `os-image-artifact.yml` bakes it from the snapshot. A manual run on a tag
  that asks for `archive` is refused before any leg starts.
- Every other build takes the live archive: a `main` push, the scheduled run,
  a pull request's mirror branch, and a local `make` build.
  `UBUNTU_SOURCE=snapshot` (Packer's `ubuntu_source`, or the `ubuntu_source`
  input of a manual `os-image-artifact.yml` run) builds one from the snapshot.
- Before tagging a release, run `os-image-artifact.yml` by hand on the commit
  to be tagged with `ubuntu_source` set to `snapshot`. It is the last build
  before the release, and the first to run the image tests below, so a
  snapshot problem shows up there rather than on the tag.

`snapshot.ubuntu.com` is not part of Ubuntu's mirror network. It has had
hours-long runs of 5xx errors and stalled downloads that `archive.ubuntu.com`
did not share, and a bake that stalls fails only when Packer's `ssh_timeout`
passes, as "Timeout waiting for SSH". The live archive keeps the builds that do
not publish a release off that service.

## How a snapshot build uses it

- `ubuntu_snapshot` in `packer/variables.pkr.hcl` is the one place the ID
  (`YYYYMMDDTHHMMSSZ`) is pinned. `UBUNTU_SNAPSHOT` overrides it for one build,
  and `UBUNTU_SNAPSHOT_BASE_URL` points the build at a mirror of the service.
- The autoinstall points the installer's primary and security mirrors at the
  snapshot and writes the installed system's sources from an explicit
  template. Without the template, curtin kept the ISO's live archive URI on
  24.04.5 arm64.
- `updates: all` brings every package up to the snapshot. The base system
  comes from the ISO, and the snapshot does not serve the point-release
  versions that `-updates` has since replaced. When the installer's update
  step fails, the installer carries on with the ISO's versions, and the image
  tests fail the bake on them.
- arm64 uses the same `/ubuntu` archive as amd64. The service's
  `/ubuntu-ports` answers 401.

## With `INSTALL_FROM_SUITE=1`

The build's signed suite holds the release lock's set, and it is the only origin
(#2213): `provision.sh` removes the installer's Ubuntu sources before it
installs anything, and the image keeps the Kubernetes catalog as its one apt
source. `test_suite_origin.py` replaces the snapshot test below for such a build.
It checks that apt reads only the suite and the catalog, and that every installed
version is served by one of them. That is membership, not provenance. Everything
below describes `INSTALL_FROM_SUITE=0`.

## Image tests

`packer/image-tests/test_ubuntu_snapshot.py` tests the image, not this
repository. In a snapshot build, `provision.sh` runs it inside the build VM,
before it removes apt's indexes, and the bake fails when:

- apt reads any source other than the snapshot, the image's signed local
  repository (`/usr/lib/nvke/debs`) and the build-only source, or
- an installed package is at a version none of them serves.

The [build-only source](../README.md#the-builds-apt-repository) is the
build's signed suite, which `provision.sh` serves on `127.0.0.1` while it
installs NVKE's own debs, `nvke-agent` among them, and removes before the image
is finished. `provision.sh` passes its URI to the
tests as `NVKE_BUILD_SOURCE_URI`; unset or empty, the tests allow only the
snapshot and the local repository. No package is exempt: `nvke-agent` is
installed with apt from the build-only source, so that source serves its
version.

The live archive pins nothing to test against, so an archive build skips
them. The release verify step (#2205) will replace these tests. After first
boot, `boot-smoke` checks the sources again: for the live archive, or for the
snapshot when it runs with `UBUNTU_SOURCE=snapshot`.

## What nodes need

The image keeps its build's Ubuntu source. Nodes do not run apt in the
background, but `nvke-agent` runs `apt-get update` when it adds a third-party
repository or upgrades itself, and Ubuntu dependencies then resolve from that
source:

- A release image reads the snapshot. Its nodes need outbound access to the
  snapshot host rather than `archive.ubuntu.com`, and they get only that
  snapshot's versions. Canonical keeps snapshots for at least two years.
- An archive image reads `archive.ubuntu.com` and `security.ubuntu.com` on
  amd64, and `ports.ubuntu.com` on arm64. Its nodes need access to those hosts.

The installer's `apt.conf` gives each transient acquisition up to ten retries
(eleven attempts), with exponential backoff capped at 30 seconds per retry:
181 seconds of backoff in total, plus request time. The HTTP and HTTPS
connection/data timeouts are 60 seconds, not a deadline for a download or the
whole install. Subiquity uses this configuration for its mirror check as well
as the target installation. APT retries selected HTTP errors (including 500,
502, 503 and 504) when they have a body; empty-body 5xx responses, 404s and hash
mismatches are not retried by this setting. An unusable snapshot still aborts
the install; there is no automatic switch to the live archive.

`SSH_TIMEOUT` in `packer/Makefile` allows 60 minutes for an accelerated
installation and reboot, or 180 minutes under TCG. Direct Packer calls default
to 60 minutes via `ssh_timeout`. These are finite waiting limits, not a
guarantee that an install will finish during an outage; multiple acquisitions
can each consume their retry budget.

An archive image is not reproducible: it takes whatever the archive serves the
day it is built.

## Moving to a new snapshot

Check that the service serves the new ID, then commit it as `ubuntu_snapshot`'s
default:

```bash
curl -fsI https://snapshot.ubuntu.com/ubuntu/<ID>/dists/resolute-updates/InRelease
```

Then run a snapshot bake by hand, as before a release. If the build cannot
reach the snapshot, the installer aborts at its mirror check, and Packer
reports only "Timeout waiting for SSH" once `ssh_timeout` passes. The reason
is in the installer's serial log,
`build-logs/<variant>-install-console.log`.
