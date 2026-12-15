<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# Proof: the image holds exactly the metapackage closure

The build installs a stock Ubuntu with autoinstall, then `provision.sh` makes the
image hold the closure of `nvke-node-base` and nothing else (#2211). The step
that does it is:

1. mark every installed package auto;
2. install `nvke-node-base`, which marks only the base manual;
3. `apt-get --purge autoremove`.

This page records what that step does with real apt, and where it falls short.
The script is [`closure-proof.sh`](closure-proof.sh). It builds empty `.deb`
files and runs the three steps in an Ubuntu container, and it checks its own
results.

```bash
for image in ubuntu:24.04 ubuntu:26.04; do
  for variant in meta bare notrunning; do
    docker run --rm -i -e VARIANT="${variant}" "${image}" bash -s < os-image/docs/closure-proof.sh
  done
done
```

## What it shows

Run on `ubuntu:24.04` and `ubuntu:26.04`, in all three variants:

| Package | Result | Why |
|---|---|---|
| `tree`, `bc` | removed | Installer leftovers that nothing in the base needs |
| `jq` | kept | The base depends on it |
| `nvke-node-base` | kept | The only manual package |
| `linux-image-<spec kernel>` | kept | The base depends on it |
| the installer's kernel | **kept** | See below |

Everything outside the kernels behaves as the design needs. A package leaves the
image when no package in the closure needs it, and a package the base needs stays
whatever the installer marked it.

## Autoremove does not remove the installer's kernel

The installer's kernel survived in every variant, including the control where it
is neither the running kernel nor behind a metapackage. apt says why when asked
with `-o Debug::pkgAutoRemove=true`:

```text
Found kernel 6.8.0-64-generic(6.8.0-64-generic)
Found kernel 99.0.0-1-nvidia(99.0.0-1)
Amount of kernels to keep 2
Keeping previous kernel 99.0.0-1
```

`/etc/apt/apt.conf.d/01autoremove` lists `VersionedKernelPackages`: every
`linux-.*`, `.*-modules` and `.*-kernel` package. apt keeps the running kernel and
the two newest installed kernel versions, matched by version, whatever their auto
mark. The installer's kernel is kept while it is the running one, which it is in
the build VM, and also while it is among the two newest, as the control shows.

This is why `provision.sh` already purges the installer's kernel family by exact
name, in `purge_generic_kernel`. The closure step does not replace that purge.

## What the cutover has to do

- **Keep an explicit purge of the installer's kernel.** Record the installed
  `linux-*` packages before the base is installed, install the base, then purge
  the recorded kernel packages that the base's closure does not need. Derive the
  list from dpkg, not from a flavor name, so it also covers the Apple-silicon
  `linux-generic` override.
- **Purge last.** In the build VM the installer's kernel is the running one, and
  purging it removes `/lib/modules/<release>`, so a module loaded after that, such
  as by `modprobe`, would fail. This is reasoned, not run here. The purge belongs after every other
  package step and before the cache cleanup and trim. The current
  `purge_generic_kernel` runs in the same place.
- **Render the base with `Section: metapackages`.** `01autoremove` lists that
  section under `Never-MarkAuto-Sections`, so apt never marks the base auto. A
  later `apt-mark auto` would otherwise make the whole closure removable. This is
  a note for the metapackage renderer (#2207).
- **Recommends may keep leftovers.** apt's default is to keep a package that an
  installed package recommends (`APT::AutoRemove::RecommendsImportant`). This
  proof installs with `--no-install-recommends` and so does not exercise it.
  Observe-mode verify reports any such leftover as foreign when the lock does not
  hold it.

## What this does not prove

The container's kernel is the host's, so the proof stands in for a real boot:

- It never boots the replacement kernel. The spec's kernel is an empty package, so
  initramfs, GRUB and the first boot are not exercised.
- It does not purge a running kernel. That the build VM keeps working while its
  kernel's modules disappear is argued above, not run.
- FDE is not covered. A LUKS image rebuilds its initramfs when the kernel
  changes, and that is the part of first boot that must stay unchanged.

The cutover change runs these in the real bake, and `boot-smoke` is where they
are checked.
