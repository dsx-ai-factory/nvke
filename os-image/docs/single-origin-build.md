<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# Ubuntu in the suite: one origin for the build

**Status:** draft, for [#2213](https://github.com/dsx-ai-factory/nvke/issues/2213)
**Date:** 2026-12-15

#2213 makes the build's signed suite its only apt source, and the image's only
apt source its signed Kubernetes catalog. The ticket says what ends up true.
This note records how the build gets there, because one part of it is not as
simple as the ticket reads: the installer installs Ubuntu before the build VM
can serve anything.

It is a draft. Section "Open questions" says what is checked in the repository
and what is not.

## Where Ubuntu packages come from today

Three places read an Ubuntu source, all set by #2206:

1. **The installer.** `packer/cidata/autoinstall-lvm.pkrtpl` points curtin's
   `apt.primary` and `apt.security` at the snapshot, writes the installed
   system's sources from an explicit `sources_list`, installs its `packages:`
   list, and runs `updates: all`. The base system comes from the ISO. The
   autoinstall is served to the VM by Packer's HTTP server, the
   `http_content` of `packer/nvke-node-*.pkr.hcl`, at
   `{{ .HTTPIP }}:{{ .HTTPPort }}`.
2. **`provision.sh`.** It serves the suite's `main` component on loopback and
   installs our own debs with apt, beside the snapshot source, which supplies
   their remaining dependencies.
3. **The image.** It keeps the snapshot source. `test_ubuntu_snapshot.py` fails
   the bake when a package is at a version none of the snapshot, the local
   catalog or the build source serves, and `boot-smoke` checks the sources after
   first boot.

[ubuntu-snapshot.md](ubuntu-snapshot.md) describes these, and says the signed
suite replaces the snapshot sources.

## What changes

Once #2611 publishes the locked Ubuntu packages into the suite's `main`
component, the suite holds the whole locked set. Then:

- **Provisioning.** The build-only loopback source serves the whole suite. The
  Ubuntu snapshot source is removed, and the installer's generated
  `ubuntu.sources` is disabled, before `provision.sh` installs anything. Its
  installs resolve from the suite alone.
- **The image.** At the end of the build the only apt source left is the
  Kubernetes catalog, which `provision.sh` already installs. The Ubuntu sources
  and the build-only source are gone.
- **The variables.** `ubuntu_source`, `ubuntu_snapshot` and
  `ubuntu_snapshot_base_url` leave Packer. The lock owns the snapshot ID, and
  only `nvke-os lock` and `nvke-os publish` reach `snapshot.ubuntu.com`.
- **The tests.** `test_ubuntu_snapshot.py` is replaced. `boot-smoke` asserts the
  catalog is the only apt source.

The installer is the part that does not follow.

## The installer

curtin installs from sources that exist while the installer runs, and the
guest cannot serve the suite until `provision.sh`, which runs after the install.
There are three ways to deal with it:

| Option | How | Cost |
|---|---|---|
| **A. The suite, over Packer's HTTP server** | Serve the suite from the host beside `user-data`, and point `apt.primary` and the `sources_list` at it. | One origin from the first byte. The installer's apt has to accept the signed suite (open question 1), and Packer cannot serve a directory beside `http_content`, so it needs another route (open question 2). |
| **B. The snapshot for the installer only** | Keep the snapshot source during the install. Disable it before `provision.sh`. | Smallest change. The installer still installs from a second origin, so the lock does not cover what the installer put there. The closure step (below) has to remove or replace any package whose version differs from the lock. |
| **C. The ISO pool only** | `fallback: offline-install`, no mirror, `updates` off. | The ISO's versions are not the locked ones, so everything the installer installs is drift until provision replaces it. |

The recommendation is **A**, with **B** as the fallback if the installer's apt
cannot verify the suite. #2213 reads as A: "the build installs only from the
suite". Its "the installer's generated sources are disabled" fits A and B alike.

Whichever is picked, the ISO's base system is not at the locked versions. The
closure step, which #2768 proves (not yet merged), removes packages the base
does not need. It does not downgrade one the ISO ships newer than the lock. Open
question 3 asks who does.

## Open questions

Checked in the repository: the three places above, that Packer serves the
autoinstall from `http_content`, and that `provision.sh` already serves the
suite's `main` component on loopback. Question 2 was checked against the Packer
SDK. The others are not checked, and each can change the design:

1. **Can the installer's apt verify the suite?** The suite is signed with a key
   made for the build. The installer has no copy of it. `Signed-By` can carry an
   inline key in newer apt, and curtin's `apt.sources` takes a `key`. Which of
   them the installer's apt, on both series and both architectures, accepts is
   unknown.
2. **Packer cannot serve a directory beside `http_content`.** The suite is
   gigabytes of debs, and `http_content` holds its files in memory. The Packer
   SDK documents `http_content` as conflicting with `http_directory`, and
   rejects a template that sets both. Option A needs `http_directory` with
   `user-data` rendered to disk, the autoinstall on `cd_content`, or a separate
   host server.
3. **Who brings the installed system to the locked versions?** The ISO and
   `updates: all` can leave a package at a version newer than the suite's. A
   metapackage with unversioned Depends does not downgrade it, so verify reports
   drift. Either the renderer (#2207) pins exact versions, or `provision.sh`
   installs with `--allow-downgrades`, or the lock only takes versions at or
   above what the ISO ships.
4. **What does "verify clean, origin included" check?** dpkg's status database
   has no origin, so `nvke-os verify` (#2205) compares names and versions and
   cannot see where a package came from. The
   image test that did, `test_ubuntu_snapshot.py`, asked the build's apt which
   source serves each installed version. A replacement has to do the same with
   the suite, or verify needs an origin source.
5. **The kernel.** #2211 keeps an explicit purge of the installer's kernel. A
   suite-only installer has to find a kernel in the suite, so the suite's `main`
   has to hold the installer's kernel and the spec's. That is a #2611 question.

## Sequence

1. #2611 publishes the locked set. Nothing here can be built or tested before it.
2. #2211 installs the base from the suite. Without it there is no closure to
   verify against.
3. This ticket switches the sources, drops the variables, replaces the tests and
   changes the `boot-smoke` assertion.

Questions 1 and 2 can be answered now, with a small Packer build that serves a
signed suite to the installer and reads its serial log.
