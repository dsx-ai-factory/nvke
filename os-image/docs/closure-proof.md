<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# The closure step, run with real apt

The build installs a stock Ubuntu with autoinstall, then `provision.sh` makes the
image hold the closure of `nvke-node-base` and nothing else (#2211). The step
that does it is:

1. mark every installed package auto;
2. install the lock's roots by name and mark them manual;
3. `apt-get --purge autoremove`.

This page records what that step does with real apt, and what it leaves open. It
does not prove the whole of #2211: see [What this does not prove](#what-this-does-not-prove).
The script is [`closure-proof.sh`](closure-proof.sh). It builds empty `.deb` files
into a local repository and runs the steps in an Ubuntu container, and it checks
its own results.

The roots are not only the base. The lock requests the base, `kernel[arch]`,
`bootloader[arch]`, the layout's depends, and every `Essential: yes` and
`Priority: required` package, as separate requests
([release-lock.md](release-lock.md)). The base itself carries none of the kernel,
bootloader or layout packages. The script models that.

This is a hand-run proof, not a test, so it does not go through
`internal/containertest`. The command takes the runtime from
`NVKE_OS_CONTAINER_RUNTIME`, as the tests do, and uses docker when it is unset.

```bash
runtime="${NVKE_OS_CONTAINER_RUNTIME:-docker}"
for image in ubuntu:24.04 ubuntu:26.04; do
  for variant in running generic bare3; do
    "${runtime}" run --rm -i -e VARIANT="${variant}" -e ROOTS=lock "${image}" bash -s < os-image/docs/closure-proof.sh
  done
  "${runtime}" run --rm -i -e VARIANT=running -e ROOTS=base "${image}" bash -s < os-image/docs/closure-proof.sh
done
```

I ran all eight runs, on `ubuntu:24.04` (apt 2.8.4) and `ubuntu:26.04` (apt 3.2.2),
and all passed.

## What it shows

`VARIANT` is how the installer's kernels are installed. `ROOTS=lock` installs the
roots the lock requests. `ROOTS=base` installs the base alone, as a control.

| Package | Result | Why |
|---|---|---|
| `tree` | removed | An installer leftover that nothing in the closure needs |
| `jq` | kept | The base depends on it |
| `bc` | kept | The base recommends it, and the lock resolves with Recommends on |
| `efibootmgr`, `cryptsetup-bin` | kept with `ROOTS=lock`, **removed** with `ROOTS=base` | Stand-ins for the bootloader and layout packages, which the base does not name |
| the spec's kernel | kept with `ROOTS=lock` | `linux-image-nvidia` is a root, and it brings the versioned kernel |
| the running kernel | **kept** | See below |

Three findings change the cutover.

### The base alone is not enough

With `ROOTS=base`, which is "mark everything auto, install `nvke-node-base`,
autoremove", the step removes the bootloader and layout stand-ins, which the base
does not need. This control does not install the spec's kernel, so it shows
nothing about removing it: the script asserts only that it is absent. The step
has to install everything the lock requests for the layout, or the base has to
name them. The `lock` runs install the
base, the kernel, the two stand-ins and the required set.

In the control no required package was removed on either image. The `lock` runs
install the required set as roots, so the result does not depend on how far apt's
own protection of `Essential` and `Priority: required` packages reaches.

### A root that the install upgrades stays auto

`apt-get install <package>` sets an installed, up-to-date auto package to manual:
`apt` prints "set to manually installed". A package the install upgrades keeps its
auto mark. In the `lock` runs these roots stayed auto after the install, and the
list depends on how far the container image lags the archive: `dpkg`, `perl-base`
and `linux-image-nvidia` on 24.04 today, among others. `linux-image-nvidia` is the
one that matters most: the installer had put the flavor metapackage on the image,
and the base's version upgrades it. A new package is marked manual, which is why
the `bare3` run did not list `linux-image-nvidia`.

So step 2 is install, then `apt-mark manual <every root>`. After that the script
checks that the manual set is exactly the requested roots. Without it, the spec's
kernel would be kept only because `linux-image-nvidia` is protected by
`NeverAutoRemove`, below, and not because the lock asked for it.

### The running kernel survives, and so does a metapackage's kernel

`Debug::pkgAutoRemove` shows apt's kernel rule:

```text
Found kernel 5.0.0-1-generic(5.0.0-1)
Found kernel 6.8.0-64-generic(6.8.0-64-generic)
Found kernel 7.0.0-1-generic(7.0.0-1)
Found kernel 99.0.0-1-nvidia(99.0.0-1)
Amount of kernels to keep 2
Keeping booted kernel 6.8.0-64-generic
Keeping previous kernel 99.0.0-1
```

`/etc/apt/apt.conf.d/01autoremove` lists `VersionedKernelPackages`: every
`linux-.*`, `.*-modules` and `.*-kernel` package. apt keeps two kernels in total:
the booted one and the newest other one, whatever their auto mark. In the `bare3`
run, with the running kernel, 5.0.0-1, 7.0.0-1 and the spec's 99.0.0-1 installed,
apt kept the running kernel and 99.0.0-1 and removed the other two.

The same file lists `NeverAutoRemove`: `^linux-image-[a-z0-9]*$` and
`^linux-image-[a-z0-9]*-[a-z0-9]*$`, plus `^firmware-linux.*` and
`^linux-firmware$`. A flavor metapackage such as `linux-image-generic` or
`linux-image-nvidia` is never autoremoved, and it keeps its versioned kernel. In
the `generic` run the ISO's `linux-generic` went, and `linux-image-generic` stayed
with `linux-image-5.0.0-1-generic`.

The case that matters is the build VM's. The installer's NVIDIA kernel is the
running one, and it is installed behind `linux-image-nvidia`. The base brings the
locked version. The running kernel stays, because it is booted. The metapackage is
the same `linux-image-nvidia`, now at the locked version. The ISO's `linux-generic` kernel is the other family: it
never boots, and `purge_generic_kernel` already purges it by exact name.

## What the cutover has to do

- **Install every root, then mark every root manual.** Install what the lock
  requests for the layout, not the base alone, and run `apt-mark manual` on all
  of it. Assert in `boot-smoke` or verify that `nvke-node-base` is manual.
- **Keep an explicit purge of the installer's kernels.** Record the installed
  `linux-*` packages before the base is installed, install the base, then purge
  the recorded kernel packages that the lock does not need. Derive the list from
  dpkg, not from a flavor name, so it also covers the Apple-silicon
  `linux-generic` override. Two kernels are in play, and they differ:
  - The ISO's never-booted `linux-generic` family. Purging it is what
    `purge_generic_kernel` does today, behind its guard against purging a running
    generic kernel.
  - The installer's NVIDIA kernel, which is the running one in the build VM. The
    closure step keeps it, as the runs show, so either it stays in the image, and
    verify reports it as foreign, or the cutover purges it. That is open: see
    below.
- **Purge last.** If the running kernel is purged, that removes
  `/lib/modules/<release>`, so a module loaded after that, such as by `modprobe`,
  would fail. This is reasoned, not run here. The purge belongs after every other
  package step and before the cache cleanup and trim. The current
  `purge_generic_kernel` runs in the same place.
- **Do not rely on `Section: metapackages`.** `01autoremove` lists that section
  under `Never-MarkAuto-Sections`, which stops apt from marking a package auto as
  a side effect of an install. It does not stop `apt-mark auto`: on both apt
  versions, `apt-mark auto` on a `Section: metapackages` package marks it auto.
  A package that is pulled in as a dependency is auto whatever its section. The
  base stays manual because it is installed by name and marked manual. This
  corrects the note for the metapackage renderer (#2207): the section is harmless,
  but it protects nothing here.
- **Install with Recommends on.** The lock resolves with Recommends on, so the
  base install must too. With `--no-install-recommends`, a package the lock
  holds only as a recommendation would be missing from the image. That is a
  larger risk than leftovers. The reverse also holds: apt keeps an installer
  leftover that an installed package recommends
  (`APT::AutoRemove::RecommendsImportant`). The `bc` case does not show that: `bc`
  is not on the image, and step 5 installs it as a recommendation. A review of
  this page saw a leftover kept that way. Where the
  lock does not hold such a package, observe-mode verify reports it as foreign.
  The script does not run a case with Recommends off or with
  `RecommendsImportant=false`.

## What this does not prove

The container's kernel is the host's, so the proof stands in for a real boot only
in part. #2211 asks the proof to include replacing the installer's kernel while
the build VM is running it. **That item is still open.**

- It does not boot a replacement kernel or purge a running one. The kernels are
  empty packages, so initramfs, GRUB and the first boot are not exercised. That
  the build VM keeps working while its kernel's modules disappear is argued
  above, not run.
- It does not run in a VM. The Packer bake or a cloud image is where the running
  NVIDIA kernel, at the installer's version, is replaced by the locked version.
- Purging the running kernel is blocked by default. `linux-base`'s
  `linux-check-removal`, which the kernel's prerm runs, aborts the removal of the
  running kernel unless `DEBIAN_FRONTEND=noninteractive` is set: its "Abort kernel
  removal?" question defaults to true. I confirmed that text and the check in
  `linux-base` on both images. `provision.sh` runs plain `sudo apt-get`, and the
  Packer `environment_vars` do not set it, so the purge would most likely fail the
  bake. The cutover has to pass it through `sudo` (`sudo DEBIAN_FRONTEND=noninteractive
  apt-get ...`). Preseeding the answer does not help: the helper resets the
  question's `seen` flag before it asks, and only `DEBIAN_FRONTEND=noninteractive`
  skips that branch. This was not run.
- FDE is not covered. A LUKS image rebuilds its initramfs when the kernel
  changes, and that is the part of first boot that must stay unchanged.
- The bootloader and layout packages are stood in for by `efibootmgr` and
  `cryptsetup-bin`, not the real lock's set, and the required set is whatever the
  container image has installed.

The cutover change runs these in the real bake, and `boot-smoke` is where they
are checked.
