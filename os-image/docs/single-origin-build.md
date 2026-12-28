<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# Ubuntu in the suite: one origin for the build

**Status:** draft, for [#2213](https://github.com/dsx-ai-factory/nvke/issues/2213). The image half is implemented behind `INSTALL_FROM_SUITE=1`: the installer installs from the suite (option A, section "Option A, as built"), provisioning installs from the suite alone, the image keeps one Ubuntu-free source, and `test_suite_origin.py` checks it. The switch-off path stays until NVKR's switch-over (phase 6 of #2677). Option A has not yet run in a full bake.
**Date:** 2026-12-15

#2213 makes the build's signed suite its only apt source, and the image's only
apt source its signed Kubernetes catalog. The ticket says what ends up true.
This note records how the build gets there, because one part of it is not as
simple as the ticket reads: the installer installs Ubuntu before the build VM
can serve anything.

It is a draft. Section "Open questions" says what is checked in the repository
and what is not.

## Where Ubuntu packages come from today

Before option A, three places read an Ubuntu source, all set by #2206.
`ubuntu_source` picks it: the default, `archive`, takes the live archive, and
`snapshot` (what a release builds with) takes the pinned `snapshot.ubuntu.com`
snapshot. Everything below that names the snapshot is the
`ubuntu_source=snapshot` build.

1. **The installer.** `packer/cidata/autoinstall-lvm.pkrtpl` points curtin's
   `apt.primary` and `apt.security` at the snapshot (in an `archive` build it
   leaves them at the live archive), writes the installed
   system's sources from an explicit `sources_list`, installs its `packages:`
   list, and runs `updates: all`. The base system comes from the ISO. The
   autoinstall is served to the VM by Packer's HTTP server, the
   `http_content` of `packer/nvke-node-*.pkr.hcl`, at
   `{{ .HTTPIP }}:{{ .HTTPPort }}`.
2. **`provision.sh`.** It serves the suite's `main` component on loopback and
   installs our own debs with apt, beside the snapshot source, which supplies
   their remaining dependencies.
3. **The image.** It keeps the build's Ubuntu source, the snapshot or the live
   archive. `test_ubuntu_snapshot.py` fails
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
  and the build-only source are gone. This contradicts `SPEC.md`'s "Ubuntu apt
  sources" row, which keeps the build's Ubuntu source in the image because a node
  that resolves Ubuntu dependencies at run time, for a third-party repository the
  agent adds, needs it. Catalog packages are unaffected: #2667's lock simulates
  each of them against the layout. Third-party ones lose their source, so this
  ticket changes that row and `ubuntu-snapshot.md`, and the consequence belongs
  to #2212.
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
| **A. The suite, over Packer's HTTP server** | Serve the suite from the host beside `user-data`, and point `apt.primary` and the `sources_list` at it. | One origin from the first byte. The suite is not shaped like an Ubuntu mirror (open question 6), the installer's apt has to accept it signed (open question 1), and Packer cannot serve a directory beside `http_content`, so it needs another route (open question 2). |
| **B. The snapshot for the installer only** | Keep the snapshot source during the install. Disable it before `provision.sh`. | Smallest change. The installer still installs from a second origin, so the lock does not cover what the installer put there. The closure step (below) has to remove any package that is not in the lock, and cannot downgrade one that is newer. |
| **C. The ISO pool only** | `fallback: offline-install`, no mirror, `updates` off. | The ISO's versions are not the locked ones, so everything the installer installs is drift until provision replaces it. |

The recommendation is **A**, with **B** as the fallback if the installer's apt
cannot verify the suite. A is what `INSTALL_FROM_SUITE=1` builds. #2213 reads
as A: "the build installs only from the suite". Its "the installer's generated sources are disabled" fits A and B alike.

Whichever is picked, the ISO's base system is not at the locked versions. The
closure step, which #2768 tests (not yet merged), removes packages the base
does not need. It does not downgrade one the ISO ships newer than the lock. Open
question 3 asks who does.

## Open questions

Checked in the repository: the three places above, the default `ubuntu_source`, that Packer serves the
autoinstall from `http_content`, and that `provision.sh` already serves the
suite's `main` component on loopback. Question 2 was checked against the Packer
SDK. Questions 1, 2 and 6 were also run, on Ubuntu 24.04.5 arm64 only (section
"What the installer experiment showed"). The others are not checked, and each can
change the design:

1. **Can the installer's apt verify the suite?** The suite is signed with a key
   made for the build. The installer has no copy of it. `Signed-By` can carry an
   inline key in newer apt: an inline armored `Signed-By:` in a deb822 `.sources`
   file verified a gpg-signed `InRelease` on apt 2.8.4 and 3.2.2. What is unknown
   was whether curtin and subiquity carry a raw `sources_list` with that key
   intact to the installer's own `apt-get update`. On 24.04.5 arm64 they do. Not
   run: 26.04, amd64, and `apt.sources` with a `key:`.
2. **Packer cannot serve a directory beside `http_content`.** The suite is
   gigabytes of debs, and `http_content` holds its files in memory. The Packer
   SDK documents `http_content` as conflicting with `http_directory`, and
   rejects a template that sets both. Option A needs `http_directory` with
   `user-data` rendered to disk, the autoinstall on `cd_content`, or a separate
   host server. A separate host server, serving `user-data` and the suite
   together, installed from the suite in the experiment. The other two routes
   were not tried. The build takes a separate host server for the suite alone
   and keeps `user-data` on `http_content` (section "Option A, as built").
3. **Who brings the installed system to the locked versions?** The ISO and
   `updates: all` can leave a package at a version newer than the suite's. Tried
   in `ubuntu:24.04` and `ubuntu:26.04` containers, with xpkg 2 installed and the
   suite serving xpkg 1:

   | Case | Result |
   |---|---|
   | Unversioned dependency | stays at 2: drift |
   | `(= 1)` dependency (#2775 renders these) | the install fails: `Unable to correct problems` (24.04), `Reached two conflicting assignments` (26.04) |
   | The same with `--allow-downgrades` | the same failure |
   | `Pin: release o=nvke`, `Pin-Priority: 1001`, then `dist-upgrade` | a real downgrade to 1 |

   `--allow-downgrades` alone does not help: it only lets apt downgrade a package
   it has already chosen to, and the `=` pins turn a newer installed version into
   a build failure. A 1001 pin on the suite is what makes apt choose the
   downgrade, transitive packages included. An unattended `apt-get -y`, which
   `provision.sh` uses, would still need `--allow-downgrades` to perform it, so
   the mechanism is the pin plus the flag. That second part is from apt's source
   and is not tried here. The lock could also take only versions at or above what
   the ISO ships.
4. **What does "verify clean, origin included" check?** dpkg's status database
   has no origin, so `nvke-os verify` (#2205) compares names and versions and
   cannot see where a package came from. `test_ubuntu_snapshot.py` asked the
   build's apt which source serves each installed version. That is membership,
   not provenance: an ISO-installed package passes when the source also serves
   its version, and the same check against the suite has the same limit. Decide
   which is wanted. If it is provenance, the optional capture
   (`apt-acquisition-capture.md`, off by default) records the sha256 and size of
   the archives apt consumed, and the lock records the sha256 of every package.
   Matching the two shows the captured bytes are the locked bytes. It does not
   show which source supplied them: the capture's repository URIs are candidate
   locations, not observed sources, and it leaves out the base ISO and anything
   installed after the export. Naming the actual source needs other evidence.
5. **The kernel.** #2211 keeps an explicit purge of the installer's kernel.
   `kernel.package` can name the spec's kernel, so a suite-only installer needs
   only that kernel in the suite. `provision.sh` calls the extra kernel "the live
   ISO's default linux-generic", which suggests it comes from the ISO and not the
   mirror. That is not confirmed. If it holds, the suite needs no second kernel.
   It is a #2611 question. With option A, `kernel.package` is the spec's kernel
   for the architecture and series (`nvidia_kernel_package` in
   `locals.pkr.hcl` matches the specs' `kernel:`), and the lock holds it, so the
   installer installs it from the suite. A `kernel_package` override such as an
   HVF bake's `linux-generic` is not in the lock.
6. **The suite is not shaped like an Ubuntu mirror.** It is one dist,
   `nvke-<version>`, with the components `main` and `kubernetes`. The installer's
   `sources_list` (`autoinstall-lvm.pkrtpl`) asks `$PRIMARY` and `$SECURITY` for
   `$RELEASE`, `-updates`, `-backports` and `-security`. Pointing `apt.primary`
   at the suite asks for four dists that do not exist, and `fallback: abort`
   stops the install. Option A has to rewrite `sources_list` to
   `Suites: nvke-<version>` with `Components: main`, drop `security`, and confirm
   the installer's mirror check accepts a URI that is not an archive. In the
   experiment it did, with a `sources_list` of that shape. The default
   four-dist `sources_list` against the suite was not run, so its failure is
   inferred.

## Option A, as built

With `INSTALL_FROM_SUITE=1` the Make targets run Packer under
`packer/scripts/serve-installer-suite.py`. It serves `artifacts/debs`, the
published suite, from the host's loopback on a free port for as long as Packer
runs, armors the suite's binary key, and passes three Packer variables in front
of the template:

- `installer_suite_uri`, `http://10.0.2.2:<port>/`. QEMU user networking
  forwards the guest's `10.0.2.2`, Packer's `HTTPIP`, to the host's loopback.
- `installer_suite`, the suite's one dist, `nvke-<version>`.
- `installer_suite_key_file`, the armored public key.

Set, the autoinstall points `apt.primary` and `apt.security` at the suite and
writes a deb822 `sources_list` with `Suites: nvke-<version>`,
`Components: main` and the key inline in `Signed-By:`, the shape the experiment
below installed from. `user-data` stays on `http_content`: the suite has its
own server, so the two do not conflict. Unset, which is Packer's default and
what NVKR passes, the autoinstall renders byte for byte as before. Setting the
URI without `install_from_suite`, the suite or the key fails validation.

The server runs for the whole build, so the FDE variant's `configure-fde.sh`,
whose `apt-get install` of clevis runs before `provision.sh` with the
installer's sources, reads the suite too: the `lvm-luks` layout puts clevis in
the lock. What `provision.sh` does is unchanged: it removes the sources the installer
wrote, which now name the host's server, before it installs anything.

Not shown by a bake yet: the full locked set satisfying every `packages:` entry
and `updates: all`, 26.04, and amd64.

## Sequence

1. #2611 publishes the locked set. It landed in #2809.
2. #2211 installs the base from the suite. Without it there is no closure to
   verify against.
3. This ticket switches the sources, drops the variables, replaces the tests and
   changes the `boot-smoke` assertion.

## What the installer experiment showed

Run on 2026-12-18 on Apple silicon, with the pinned `ubuntu-24.04.5-live-server-arm64.iso`
(digest from `make/tool-versions.mk`). It did not use Packer. QEMU booted the
ISO's kernel and initrd with `autoinstall ds=nocloud-net;s=...`, the same
mechanism as the template, and a host HTTP server served `user-data` and a
signed suite together.

The suite had the layout of the real one: one dist, `nvke-test`, with component
`main` and a clearsigned `InRelease`, signed with a throwaway key. It held one
trivial package, `nvke-hello`, that exists nowhere else. The autoinstall set
`apt.primary` and `apt.security` to the suite, and a hand-written deb822
`sources_list` with `Suites: nvke-test`, `Components: main` and the armored
public key inline in `Signed-By:`.

| Run | Result |
|---|---|
| Inline key matches the suite | The installer fetched `InRelease` and `Packages.gz`, installed `nvke-hello` from the suite, and finished. |
| Inline key from an unrelated key pair, same suite | The install aborts before it starts: `aborting install since no mirror is usable`. |

So the signature is enforced, and by the installer's mirror check, which runs
first. A suite served over plain HTTP from the host is acceptable to the
installer, and no key has to be on the ISO.

What the run does not show:

- **A full install.** The suite held one package, and the kernel came from the
  ISO. It shows verification and the source rewrite, not that a suite holding
  the whole locked set satisfies every `packages:` entry and the closure.
- **The installed system.** The sources file the installer left in the target
  was not inspected.
- **26.04 and amd64.** Not run. amd64 cannot use Hypervisor.framework on this
  host.
- **Packer.** `http_content` and the template's other settings were not
  exercised. Option A still needs one of the routes in question 2.

Option A is viable for the installer on 24.04.5 arm64. Before building on it,
repeat the run on 26.04 and amd64, and with the locked set in the suite.
