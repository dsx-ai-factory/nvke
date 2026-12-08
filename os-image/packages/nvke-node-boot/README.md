<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# nvke-node-boot

Boot configuration for an NVKE node, as a Debian package. Today that is one
tool: `configure-console.sh`, which points the kernel console at a serial
device.

The package is architecture-independent (`Architecture: all`). It downloads
nothing: the script is [`packaging/configure-console.sh`](packaging/configure-console.sh)
and the layout is in [`packaging/nfpm.yaml`](packaging/nfpm.yaml).

## What it holds

| Path | What it does |
|---|---|
| `/usr/lib/nvke/configure-console.sh` | `configure-console.sh <tty>` writes `/etc/default/grub.d/50-nvke-console.cfg` and runs `update-grub`. |

## Why the package carries the tool and not the setting

Without a `console=` for the node's own serial device, an installer-based image
sends boot and kernel messages, including any LUKS unlock prompt, to the VGA
framebuffer or the installer's first UART. `-nographic` tooling, `virsh console`
and a BMC's serial-over-LAN on another device never see them. The setting is `console=tty0 console=<tty>,115200`: the last `console=`
owns `/dev/console`, so the serial device goes last and the getty follows it.

The device is not the same everywhere: `ttyS0` on amd64, `ttyAMA0` on arm64, and
`ttyS1` on CSC control-plane hardware (`SERIAL_CONSOLE`). A packaged file could
hold only one value, and `update-grub` reads only `/etc/default/grub.d`, where a
packaged file would be a conffile. So the image build chooses the device
(`locals.pkr.hcl`) and passes it to the script from `provision.sh`. The script
is the package's contract, which is why dpkg owns it and the drop-in it writes
is generated.

The installer also puts its own `console=` on the first UART in
`GRUB_CMDLINE_LINUX_DEFAULT`, which grub appends after `GRUB_CMDLINE_LINUX`. The
drop-in removes it, so on a `SERIAL_CONSOLE=ttyS1` build the serial device is
still the last `console=` and owns `/dev/console`.

`configure-console.sh`:

- accepts only `^tty[A-Za-z0-9]+$`. The value ends up in a file grub sources as
  shell, so anything else is rejected before a file is written (exit 2);
- writes the drop-in under a temporary name and renames it, so an interrupted
  run leaves no half-written file;
- is safe to run again, and a later run with another device replaces the first;
- fails if `update-grub` fails, so a node whose `grub.cfg` was not regenerated
  does not look configured.

## Left out on purpose

`/etc/default/grub.d/99-luks-key.cfg` carries the build-time LUKS passphrase and
stays in the FDE autoinstall late-commands. It is not configuration to
distribute, and `luks-tpm-firstboot.sh` removes it after the TPM bind.

## Numbering

The drop-in is `50-nvke-console.cfg`. The numbering rule is in
[SPEC.md](../../SPEC.md#conntrack-limits). An operator's `60-` or later file that
sets `GRUB_CMDLINE_LINUX` wins.

## Removing the package

`dpkg -r` leaves the drop-in, as it would a conffile: removing the tool is not a
request to lose a node's serial console. `dpkg -P` removes the drop-in and runs
`update-grub`.

## Version

`DEB_VERSION` in the [Makefile](Makefile) is set by hand. Bump it when the
content changes.

## Build and test

```bash
make -C os-image/packages/nvke-node-boot test
make -C os-image/packages/nvke-node-boot debs OUT_DIR=/absolute/path
```

`make test` builds the deb with the pinned nfpm, checks its metadata and
contents, and runs `configure-console.sh` against a temporary directory and a
stand-in for `update-grub`: valid and rejected devices, repeat runs, the command
line grub builds from the drop-in with the installer's console present, and an
`update-grub` failure.

`make test-container` (`UBUNTU=24.04` or `26.04`) runs `test/install.sh` in a
throwaway systemd container and needs Docker, not a root host. It installs the
deb, runs the tool with `NVKE_UPDATE_GRUB=true`, and checks the file's owner and
mode, the drop-in and the command line grub builds from it, that bad device
names are refused with status 2, and remove and purge. It cannot show what the
kernel does with the command line: that stays with the boot smoke test.
