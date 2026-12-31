<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# nvke-node-identity

How `nvke-agent` waits for the node's SPIRE identity, and the guard that keeps
the identity token on the instance metadata service away from everyone but root
and the SPIRE agent, as a Debian package. `provision.sh` used to install the
first two files by hand at bake time. In a package they are versioned and
tested.

The package is architecture-independent (`Architecture: all`). It downloads
nothing: every file comes from [`os-image/files/`](../../files/) and the layout
is in [`packaging/nfpm.yaml`](packaging/nfpm.yaml).

## What it holds

| Path | What it does |
|---|---|
| `/lib/systemd/system/nvke-agent.service.d/50-nvke-identity.conf` | Orders `nvke-agent.service` after `spire-agent.service`, wants it, runs the socket wait before each start, and touches `/var/lib/spire-agent/.nvke-attested` after a start. |
| `/usr/lib/nvke/wait-spiffe-socket.sh` | Waits up to 60 seconds for the SPIFFE workload API socket. Skips the wait when the agent is told `--disable-mtls`, because that agent never opens one. |
| `/usr/lib/nvke/imds-guard.sh` | Loads the `inet nvke_imds_guard` nftables table, which resets a TCP connection to `169.254.169.254` or `fd00:76b9::254` from any user but root and `spire`, and keeps it loaded. |
| `/lib/systemd/system/nvke-imds-guard.service` | Runs the script before `network-pre.target` and `sysinit.target`, with `DefaultDependencies=no`. Enabled by postinst (`WantedBy=sysinit.target`). |
| `/lib/systemd/system/nvke-imds-guard-watch.service` | Started by the guard. Loads the table again within 5 seconds if something removes or changes it. |
| `/lib/systemd/system/kubepods.slice.d/50-nvke-imds-guard.conf` | `IPAddressDeny` for both addresses on `kubepods.slice`, so no pod process reaches them through a socket. |
| `/lib/systemd/system/spire-agent.service.d/50-nvke-imds-guard.conf`, `/lib/systemd/system/nvke-agent.service.d/50-nvke-imds-guard.conf` | `Requires=` and `After=nvke-imds-guard.service`: neither agent starts until the table is loaded. |

What the guard allows and does not cover is in
[SPEC.md](../../SPEC.md#instance-metadata-service).

## Why a package of its own

- It is neither system configuration nor boot configuration: it exists so a node
  can get an identity. Keeping it out of
  `nvke-node-sysconfig` keeps SPIRE out of that package.
- It is not part of the `nvke-agent` package on purpose. The ordering is the
  image's choice, and an agent upgrade must not change it.
- The name is not SPIRE-specific, so other identity wiring can join it later.
  The metadata service guard is such wiring: it protects the token the node's
  identity rests on, and both agents require it.

## Where the files go

Every file installs under `/lib` and `/usr/lib`, never `/etc`, so nothing is a
conffile and there is no dpkg prompt on upgrade. systemd merges drop-ins from
`/lib/systemd/system` with those in `/etc/systemd/system`, even when the unit
itself lives in `/etc` as the agent's does. A same-named file in `/etc` replaces
the packaged one. The only thing written to `/etc` is the guard's
`sysinit.target.wants` link, which `deb-systemd-helper` makes and removes.

## Reload, never restart

postinst and postrm run `systemctl daemon-reload` when systemd is running and
**never restart `nvke-agent`**. A running agent keeps the ordering it started
with.

postinst enables `nvke-imds-guard.service` for the next boot with
`deb-systemd-helper`, the way debhelper does: on first install, and on a
reinstall unless an operator disabled it since. It does not start the guard.
On a running node that gains the guard through an upgrade, the table is loaded
at the next boot, or when either agent next starts, since starting an agent
pulls the guard in first. Stopping the guard would stop both agents, so prerm
stops only the watcher on remove, and postrm forgets the enablement. The
table stays loaded until the next boot.

## Depends

The package depends on `nftables` only: the guard runs `nft` at every boot. It
is a system package from the Ubuntu archive, so declaring it costs nothing in
install order, and without it the guard fails and both agents with it.

The package does not depend on `nvke-agent` or `spire-agent`, but the agent needs
`spire-agent`. The drop-in is inert only when `nvke-agent` itself is missing. If
`nvke-agent` is installed without `spire-agent`, it fails to start: the socket wait
exits 1 after 60 seconds (unless the agent runs with `--disable-mtls`), and
`/var/lib/spire-agent` does not exist for the attestation marker. The image build
installs both, in the same apt install as this package, from the build's signed
suite.

Why the drop-in has no `After=` reset: [the `After=` note](../../docs/identity-dropin-after.md).

## Version

`DEB_VERSION` in the [Makefile](Makefile) is set by hand. Bump it when the
content changes.

## Build and test

```bash
make -C os-image/packages/nvke-node-identity test
make -C os-image/packages/nvke-node-identity debs OUT_DIR=/absolute/path
sudo os-image/packages/nvke-node-identity/test/install.sh /absolute/path/nvke-node-identity_0.2.0_all.deb
make -C os-image test-imds-guard
```

`make test` builds the deb with the pinned nfpm and checks its metadata (including
`Depends: nftables`), that it holds exactly its eight files (path, mode, bytes) and
nothing under `/etc`, and that the drop-ins keep the lines they exist for.
`test/install.sh` needs a disposable systemd host with root and `nftables`. It
stands in for the two agents and covers install, reinstall, an operator's override
in `/etc`, remove and purge, against real systemd; it checks that the guard is
enabled and required, but does not start it. `make -C os-image test-imds-guard`
(needs Docker) installs the deb in a disposable systemd container and runs the
guard against a fake metadata service.
