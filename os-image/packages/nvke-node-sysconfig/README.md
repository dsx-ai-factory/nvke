<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# nvke-node-sysconfig

System configuration for an NVKE node, as a Debian package. `provision.sh`
used to install these files and run these commands one by one at bake time. In
a package they are versioned and tested.

The package is architecture-independent (`Architecture: all`). It downloads
nothing: every file comes from [`os-image/files/`](../../files/) or is declared
in [`packaging/nfpm.yaml`](packaging/nfpm.yaml), which also carries the reason
for each mask.

## What it holds

### conntrack

| Path | What it does |
|---|---|
| `/usr/lib/nvke/configure-conntrack.sh` | Computes the conntrack limits from the booting node's RAM. |
| `/lib/systemd/system/conntrack-tune.service` | Runs the script at every boot, before `systemd-sysctl.service`. Enabled by postinst. |
| `/usr/lib/sysctl.d/50-nvke-conntrack-timeouts.conf` | Sets TIME_WAIT to 60s. |
| `/usr/lib/modules-load.d/50-nvke-conntrack.conf` | Loads `nf_conntrack` early enough for both of the above to apply. |

The reasons are in the files themselves and in
[SPEC.md](../../SPEC.md#conntrack-limits): why the limits are generated at boot
and never baked, why the generated file lives in `/run`, and what the shorter
TIME_WAIT costs.

### Inotify Limits

The package owns `/usr/lib/sysctl.d/50-nvke-inotify.conf`. It sets 8192 user
instances, 1048576 user watches, and 65536 queued events. The normal
`systemd-sysctl` boot pass applies the values. On a running systemd host,
installation and upgrades also apply them without a reboot. The package runs
`systemd-sysctl --prefix=fs/inotify` with normal file ordering, leaving
conntrack settings untouched. Image installs without running systemd apply
the settings at the next boot.
If the live apply reports an error, such as a write failure under `/proc/sys`,
the package logs a warning and completes configuration. The boot-time sysctl
pass retries the persisted configuration.

A same-named file under `/etc/sysctl.d` replaces the vendor file. Later-sorting
files override individual values. Keep higher site limits in an operator-owned
file such as `/etc/sysctl.d/99-local.conf`. The image boot checks accept
effective values above the defaults.

### etcd data directory

| Path | What it does |
|---|---|
| `/usr/lib/sysusers.d/50-nvke-etcd.conf` | Declares the `etcd` system user, with no login. |
| `/usr/lib/tmpfiles.d/50-nvke-etcd.conf` | Declares `/var/lib/etcd` as `etcd:etcd`, mode `0700`. |

CIS 1.1.12 checks the owner of the etcd data directory. kubeadm creates it as
`root:root` and has no setting for that, but it reuses a directory that already
exists, so the image has one in place before any control-plane node is
provisioned. etcd itself still runs as root in a static pod, so this changes what
the node reports, not what etcd can do.

postinst runs both files, and `systemd-tmpfiles` runs the second at every boot. It
creates a missing directory and corrects the owner and mode of an existing one,
and never touches what is inside. The directory is not a packaged entry: its
owner does not exist when dpkg unpacks.

### Masked units

A link to `/dev/null` in `/etc/systemd/system`, which is what `systemctl mask`
writes, for each of:

| Unit | Why |
|---|---|
| `multipathd.service`, `multipathd.socket` | With no blacklist, multipathd claims Longhorn's iSCSI volumes through device-mapper and `mkfs` then fails with EBUSY. Both units, and masked rather than disabled, because the socket re-activates the service. |
| `apt-daily.timer`, `apt-daily-upgrade.timer`, `apt-daily.service`, `apt-daily-upgrade.service`, `unattended-upgrades.service` | Their first run after boot restarts journald, networkd and udevd, which breaks kubeadm's `daemon-reload` in the kubelet-start phase. They also hold the dpkg lock against cloud-init. Nodes take updates through a new image. |
| `ovs-exporter.service` | DOCA's unauthenticated metrics endpoint on TCP 6103. Stock Open vSwitch has no such listener. |

A mask holds if the owning package is installed or reinstalled later, and works
before the unit exists. `preinst` stops and disables each unit first, because a
mask does not stop a running unit and, once in place, stops us disabling it.

Install order matters for `ovs-exporter.service`: DOCA's postinst enables it,
and a package that enables a masked unit fails to configure. `provision.sh`
installs this package after DOCA.

### File numbering

Our drop-ins are numbered 50–59; the rule is in
[SPEC.md](../../SPEC.md#conntrack-limits).

### Where files live

Regular files go in `/usr/lib` or `/lib`, not `/etc`. Nothing is a conffile, and
an operator's file of the same name in `/etc/sysctl.d`, `/etc/modules-load.d` or
`/etc/systemd/system` always replaces ours. The only things under `/etc` are the
mask links, which have to be there.

## Removing it

`dpkg -r` and `dpkg -P` take back the files, the unit, the masks and the generated
file. The `etcd` user and `/var/lib/etcd` stay: the directory holds a
control-plane node's data. The units that were masked are left disabled, not
re-enabled.

## Build and test

```bash
make nfpm                         # the pinned nfpm, into ./bin
make debs OUT_DIR=/absolute/path  # nvke-node-sysconfig_<version>_all.deb plus a flat apt index
make test                         # build the package and inspect it
sudo test/install.sh /absolute/path/to/nvke-node-sysconfig_<version>_all.deb
```

`make test` checks the package's metadata, every file's path, mode and bytes, that
the mask links are exactly the list above, and that the only thing under `/etc` is
those links. A local fixture also runs `postinst` with stubbed system commands
to check the inotify apply path, image-install guard, and failure handling.

`test/install.sh` needs root on a disposable systemd host. It starts from a stock
image (apt timers active, no etcd user), installs, reinstalls, repairs a drifted
etcd directory, removes, and purges. After each step it checks that dpkg owns
every file, the units are masked and stopped, the etcd directory is `etcd:etcd`
`0700`, and the etcd data was never touched. It also checks that package
configuration replaces legacy inotify limits immediately, respects same-named
and later-sorting operator overrides, and leaves conntrack values unchanged.
It also reinstalls with `/proc/sys` mounted read-only in a private mount
namespace and checks that the package remains configured.

`DEB_VERSION` in the Makefile is the package version. Bump it when the content
changes.
