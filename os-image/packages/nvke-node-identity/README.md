<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# nvke-node-identity

How `nvke-agent` waits for the node's SPIRE identity, as a Debian package.
`provision.sh` used to install these two files by hand at bake time. In a
package they are versioned and tested.

The package is architecture-independent (`Architecture: all`). It downloads
nothing: both files come from [`os-image/files/`](../../files/) and the layout
is in [`packaging/nfpm.yaml`](packaging/nfpm.yaml).

## What it holds

| Path | What it does |
|---|---|
| `/lib/systemd/system/nvke-agent.service.d/50-nvke-identity.conf` | Orders `nvke-agent.service` after `spire-agent.service`, wants it, runs the socket wait before each start, and touches `/var/lib/spire-agent/.nvke-attested` after a start. |
| `/usr/lib/nvke/wait-spiffe-socket.sh` | Waits up to 60 seconds for the SPIFFE workload API socket. Skips the wait when the agent is told `--disable-mtls`, because that agent never opens one. |

## Why a package of its own

- It is neither system configuration nor boot configuration: it exists so a node
  can get an identity. Keeping it out of
  `nvke-node-sysconfig` keeps SPIRE out of that package.
- It is not part of the `nvke-agent` package on purpose. The ordering is the
  image's choice, and an agent upgrade must not change it.
- The name is not SPIRE-specific, so other identity wiring can join it later.

## Where the files go

Both install under `/lib` and `/usr/lib`, never `/etc`, so nothing is a
conffile and there is no dpkg prompt on upgrade. systemd merges drop-ins from
`/lib/systemd/system` with those in `/etc/systemd/system`, even when the unit
itself lives in `/etc` as the agent's does. A same-named file in `/etc` replaces
the packaged one.

## Reload, never restart

postinst and postrm run `systemctl daemon-reload` when systemd is running and
**never restart `nvke-agent`**. A running agent keeps the ordering it started
with.

## No Depends

The package does not depend on `nvke-agent` or `spire-agent`, but the agent needs
`spire-agent`. The drop-in is inert only when `nvke-agent` itself is missing. If
`nvke-agent` is installed without `spire-agent`, it fails to start: the socket wait
exits 1 after 60 seconds (unless the agent runs with `--disable-mtls`), and
`/var/lib/spire-agent` does not exist for the attestation marker. The image build
installs both. With a `Depends: spire-agent`, `provision.sh` would have to install
`spire-agent` before this package, because it installs one package at a time with
`dpkg -i`.

Why the drop-in has no `After=` reset: [the `After=` note](../../docs/identity-dropin-after.md).

## Version

`DEB_VERSION` in the [Makefile](Makefile) is set by hand. Bump it when the
content changes.

## Build and test

```bash
make -C os-image/packages/nvke-node-identity test
make -C os-image/packages/nvke-node-identity debs OUT_DIR=/absolute/path
sudo os-image/packages/nvke-node-identity/test/install.sh /absolute/path/nvke-node-identity_0.1.0_all.deb
```

`make test` builds the deb with the pinned nfpm and checks its metadata, that it
holds exactly the two files (path, mode, bytes) and nothing under `/etc`, and that
the drop-in keeps the lines it exists for. `test/install.sh` needs a disposable
systemd host with root. It stands in for the two agents and covers install,
reinstall, an operator's override in `/etc`, remove and purge, against real systemd.

`make -C os-image/packages/nvke-node-identity test-container` (`UBUNTU=24.04` or
`26.04`) builds the deb and runs `test/install.sh` in a throwaway systemd container.
It needs Docker, not a root host. See `../test-harness/`.
