# Reference node OS image

Ubuntu image that ships `nvke-agent` and `spire-agent` so a site
controller can reach the node over SPIFFE mTLS, built on Ubuntu's
NVIDIA-tuned kernel flavor (`linux-nvidia` on amd64, a `linux-nvidia-64k`
flavor on arm64 — the BOS series on 26.04), not the generic default. The
contract is [SPEC.md](SPEC.md).

> **Canonical licensing:** For internal/dev use only - contact Canonical
> before commercial production use.

The supported way to obtain a node OS image is to
[build it from source](#build-the-os-image). Prebuilt FDE and non-FDE node
images in GHCR, NVCR and the release S3/CloudFront CDN are private internal
artifacts, not public downloads.

26.04 LTS is the default. 24.04 LTS is also available as a build option, for
consumers whose other software pins that release — see `UBUNTU_RELEASE` under
[Build the OS image](#build-the-os-image).

| Path | What |
|---|---|
| `SPEC.md` | Image contract (bake vs first-boot, ports, identity) |
| `packer/` | Packer + QEMU recipe that produces a qcow2 |
| [`nix/`](nix/README.md) | Nix apps for package builds and the NixOS VM |
| `files/` | systemd units, SPIRE template, first-boot script |
| `files/luks/` | LUKS/TPM2 first-boot binding assets for the FDE variant |
| `files/lvm/` | First-boot storage-growth assets for the non-FDE variant |
| `docs/full-disk-encryption.md` | FDE variant: build, verify, failure modes |
| `demo-fde.sh` | Runs the host-FDE acceptance scenarios against a built image |
| `cmd/nvke-os-image-check` | Connectivity checker (Go) |
| `cmd/nvke-os`, `cmd/nvke-os-node` | Image CLI and its node-side subset (Go): `nvke-os` has [`publish`](#publish-the-local-apt-repository) and [`render`](docs/release-lock.md#render), and both have [`manifest` and `verify`](#verify-an-image-against-the-lock); `nvke-os-node` has no build-only verb |

## Build the OS image

Common prerequisites for image builds:

| Tool | Version | Install |
|---|---|---|
| [Packer](https://developer.hashicorp.com/packer) | 1.15.4 | https://developer.hashicorp.com/packer/install |
| Python | >= 3.10, standard library only | via your package manager |
| `curl` | any | via your package manager |
| `qemu-system-x86_64` or `qemu-system-aarch64`, `qemu-img`, `cloud-localds`, `swtpm`, OVMF/AAVMF | any | via your package manager |
| `xorriso`, `p7zip-full` (`7z`) | any | via your package manager |
| `dpkg-dev` (`dpkg-deb`, `dpkg-scanpackages`) | any | via your package manager |
| `reprepro`, `gnupg` (`gpg`) | any | host builds: via your package manager; Nix VM builds bring their own from [nix/build-tools.nix](nix/build-tools.nix) |

Package-builder prerequisites depend on the selected mode:

- **Host builds:** Linux matching the image architecture, plus
  [Go](https://go.dev/dl/) at the version specified by `go.work`.
- **Nix VM builds:** Nix with `nix-command` and `flakes` enabled. On Apple
  Silicon macOS that is all: the build runs in nixpkgs' stock Linux builder,
  fetched from the binary cache. On a Linux host whose CPU differs from the
  target, preparing the package VM requires a matching Linux builder or cached
  build outputs. See the [Nix setup instructions](nix/README.md). Go is
  provided inside the VM.

Both variants boot the Ubuntu Server installer (not a prebuilt cloud image),
so all of the above are needed even for a first build — see
`.github/workflows/os-image-artifact.yml`'s install step for the exact
package list on Ubuntu. `xorriso`/`7z` are for `prepare-installer-iso.sh`'s
ISO patching (see its header comment for why).

The ISO cache directory and cached source ISO must not be symlinks. Use a real
cache directory on a larger disk rather than linking `iso-cache` to it. ISO
preparation holds the cached source, a private snapshot, and the rewritten ISO,
requiring approximately three times the source ISO's size in total disk space;
an existing patched ISO adds to that peak until it is replaced. Legacy
`.patched.iso.tmp` leftovers are not reused; the existing Make `clean` target
removes them with the ISO cache and its other build outputs.

A bake requires a clean checkout: `check-source` fails on any tracked or
untracked change, so commit or stash first. Rebuilding a variant also fails
while `packer/output-<variant>/` exists; run
`make -C os-image/packer clean-fde-output` or `clean-non-fde-output` first.

From the repository root, bake and smoke-test with native KVM:

```bash
make -C os-image image-native ARCH=amd64 VARIANT=non-fde
make -C os-image boot-smoke REQUIRE_ACCELERATION=1
```

Use `ARCH=arm64` for an arm64 image on a matching Linux KVM host (`image-native`
always needs one, regardless of which host builds the packages), or `VARIANT=fde`
for the encrypted image. `UBUNTU_RELEASE` selects the Ubuntu point release, and
with it the image flavor — it defaults to `26.04.1`, and `UBUNTU_RELEASE=24.04.5`
builds the 24.04 LTS flavor instead:

```bash
make -C os-image/packer os-image-non-fde ARCH=amd64 UBUNTU_RELEASE=24.04.5
```

The point release lands in the output filename, so the two flavors never
collide on disk (`nvke-node-non-fde-ubuntu-24.04.5-amd64.qcow2`). Pass the same
`UBUNTU_RELEASE` to `collect-qcow2-*`, which re-derives that expected name.
A package builder newer than the target release cannot build the image: the
`nvke-agent` .deb declares a bare `Depends: libc6`, so an agent compiled against a
newer glibc installs cleanly and then fails to exec. The builder enforces this —
`auto` selects the Nix VM when the host's Ubuntu is newer than the target, and
an explicit `NKE_PACKAGE_BUILDER=host` is rejected before packaging. An older
host is fine, since older glibc runs on newer Ubuntu. `boot-smoke` also runs
`nvke-agent -version` inside the guest as a backstop.

A bake takes Ubuntu packages from the live archive by default, and that build
is not reproducible. A release tag builds from one `snapshot.ubuntu.com`
snapshot, set by `ubuntu_snapshot` in `packer/variables.pkr.hcl`, so two builds
of the same commit install the same versions: the bake fails on any installed
version the snapshot does not carry, and the image keeps the snapshot as its
Ubuntu source. `UBUNTU_SOURCE=snapshot` builds the same way; run a snapshot
bake as the last build before a release. `UBUNTU_SNAPSHOT=<YYYYMMDDTHHMMSSZ>`
overrides the ID for one build, and `UBUNTU_SNAPSHOT_BASE_URL` points the
build at a mirror of the service. See
[docs/ubuntu-snapshot.md](docs/ubuntu-snapshot.md).

`INSTALL_FROM_SUITE` (#2211) makes the image the closure of `nvke-node-base`,
installed from the build's signed suite. The Makefile turns it on by default
and passes it to Packer as `install_from_suite`, so NVKE's own builds switch
over; `INSTALL_FROM_SUITE=0` (and the manual run's input of that name) builds the
image as it was before, until NVKR's switch-over removes that path. The Packer variable itself
defaults to off: NVKR runs `packer build` on this project directly, and its image
inputs carry no locked suite and no `roots/<layout>`, so it stays on the previous
path until its switch-over (phase 6 of #2677). With the switch on, the suite is
also the build's only apt origin (#2213): `provision.sh` removes the installer's
Ubuntu sources (`/etc/apt/sources.list` and everything in `sources.list.d` but
the catalog's `nke-local.list`) before it installs anything, so the finished image
keeps one apt source, the signed Kubernetes catalog. The installer itself still
reads the snapshot or the archive; that half is the follow-up. The suite
holds the release lock's set (`fetch-artifacts.sh` runs with `PUBLISH_LOCKED=1`),
and `provision.sh` marks every installed package auto, installs `nvke-node-base`,
which is built for the image's architecture and names its kernel and
bootloader, and the roots `nvke-os roots` lists for the image's layout (the
layout's own packages, which the base cannot name), marks them manual, purges the installer's kernel when the lock replaced it, and
lets the final autoremove remove the rest. The autoinstall then installs only
`lvm2` and, on FDE, the LUKS packages. Bake with `UBUNTU_SOURCE=snapshot`: at the
snapshot the lock names, the suite and the Ubuntu source serve the same versions.
`boot-smoke` follows the same default, so it fails if `nvke-node-base` is missing
instead of skipping its checks. Defaulting the switch on rests on the A/B
comparison below; the pull request that did it links the results.

`packer/scripts/compare-images.sh [--expected FILE] <off.qcow2> <on.qcow2> <out-dir>`
is that comparison: bake one commit twice at the lock's snapshot, switch off
and on (`dry_run=true`, `ubuntu_source=snapshot`), then run it on each pair of
images. It reads both with libguestfs, as `extract-image-sbom.sh` does (the FDE
variant needs `LUKS_PASSPHRASE`), and writes a diff per section into
`<out-dir>`: the installed packages, `/etc` (less `machine-id`, SSH host keys and
the like), unit enablement, the grub defaults and `linux` lines, each
initramfs's file list, package-owned files that no longer match their md5sums,
and files no package owns. A kernel version is replaced by `KVER`, so the kernel
moving to the locked version shows only in the packages. `summary.md` is the
table for the pull request. `--expected` takes one regular expression per line
for the differences you can name; the run exits 0 only if every changed line
matches one.

In CI, dispatch `os-image-artifact.yml` twice on the same ref, with
`dry_run=true`, `ubuntu_source=snapshot` and `upload_images=true`: once with
`install_from_suite=false` and once with `true` (the default).
`upload_images` is off by default, and both inputs apply to a manual run only. Each leg uploads its disk as
`qcow2-<off|on>-<arch><suffix>-<variant>`; download both sides and run the
script on each pair. The two runs share a concurrency group, so a push to the
pull request's mirror branch cancels one that is still running.

`SERIAL_CONSOLE` selects the UART the **installed** system sends kernel output
to. Empty (the default) keeps the architecture default — `ttyS0` on amd64,
`ttyAMA0` on arm64 — so Forge and tenant nodes are unaffected. CSC
control-plane hardware uses the second UART:

```bash
make -C os-image/packer os-image-non-fde SERIAL_CONSOLE=ttyS1
```

`provision.sh` installs the `nvke-node-boot` package and runs its
`configure-console.sh` with that device. The script writes
`console=tty0 console=<value>,115200` to
`/etc/default/grub.d/50-nvke-console.cfg` and runs `update-grub`. The **last** `console=` owns
`/dev/console`, so the serial one is the owner and the getty follows it. The
installer's own `console=` (on the first UART) is removed from the command
line, so a `ttyS1` build leaves `/dev/console` on ttyS1.

Only the installed system moves; the installer keeps the first UART, where the
build VM captures its log. A locally built `ttyS1` image therefore shows nothing
in `run-vm`/`boot-smoke`'s serial view — QEMU gives the guest one UART — but
those tools check over SSH. `boot-smoke` also checks the console on the kernel
command line, so give it the value the image was built with, or it expects the
architecture default and fails:

```bash
make -C os-image boot-smoke SERIAL_CONSOLE=ttyS1
```

Packer validates against `^tty[A-Za-z0-9]+$`. That is a boundary, not a typo
check: the value is written into a file grub sources as shell. `configure-console.sh`
applies the same pattern again, so it is also enforced on the node.

Image baking uses the existing package Make targets.
`NKE_PACKAGE_BUILDER=auto|host|nix` picks the package builder: `auto` builds on
a matching Linux host and otherwise uses the [Nix path](nix/README.md): nixpkgs'
stock Linux builder on Apple Silicon macOS, and the NixOS package-builder VM on
other Linux hosts. Either returns the packages to the host before Packer uploads
them to its separate Ubuntu guest.

`image-native` requires usable KVM. The generic `image` target and the existing
`packer/` targets allow `ACCELERATOR=tcg` for development. Emulated builds are
much slower. Image builds accept `kvm`, `hvf` or `tcg` and nothing else;
`check-acceleration` rejects any other `ACCELERATOR`. On an arm64 Mac with
`kern.hv_support`, the default is `hvf`. HVF bakes are a development path for
the nico-sim VM backend, not a release path: they default `KERNEL_PACKAGE` to
`linux-generic`, because Apple silicon has no 64K page granule and the
`linux-nvidia-64k` kernel cannot boot there. Release images keep the
architecture default kernel. With the suite install, which is the default, the base also brings the
NVIDIA kernel, so the bake keeps both and pins the generic one as grub's top-level
entry (`GRUB_TOP_LEVEL` in `/etc/default/grub.d/90-nvke-default-kernel.cfg`). See
[Full NVKE stack on macOS](../controller/nico-sim/README.md#full-nvke-stack-on-macos).
Make stages artifacts in its owned `packer/artifacts/`
directory; Packer uploads them to `/var/tmp/nke-image`, which the provisioner removes before
finishing the image. Installer ISOs remain in their separate cache.

Boot tools share architecture, firmware, and acceleration selection. They
infer the architecture from the `-amd64.qcow2` or `-arm64.qcow2` filename and
choose KVM on Linux, HVF on matching macOS hosts, or TCG. Firmware discovery
checks OVMF/AAVMF paths, then QEMU's own firmware directory; override with
`OVMF_CODE` and `OVMF_VARS_TEMPLATE` together as a matching pair. Setting only
one is an error. For example, from `os-image/`:

```bash
OVMF_CODE=/usr/share/OVMF/OVMF_CODE_4M.fd \
OVMF_VARS_TEMPLATE=/usr/share/OVMF/OVMF_VARS_4M.fd \
make run-vm QCOW=packer/output-non-fde/nvke-node-non-fde-ubuntu-26.04.1-amd64.qcow2
```

`REQUIRE_ACCELERATION=1` rejects software
emulation, and an explicit unavailable `ACCELERATOR=kvm` or `hvf` fails early.

On Apple Silicon, `run-vm` and `boot-smoke` can use HVF with an already-built
compatible arm64 image. The production arm64 kernel is
`linux-nvidia-64k-hwe-26.04` on 26.04 and `linux-nvidia-64k` on 24.04. Neither
boots under HVF on Apple silicon, which has no 64K page granule; use an image
baked with `linux-generic` (the HVF bake default). Compatibility with a
particular Mac/QEMU combination still needs live validation. Apple Silicon macOS package builds use nixpkgs' stock Linux builder; image baking still needs the
host Packer/ISO tools. The boot scripts also need `cloud-localds`, SSH and, for
smoke tests, `timeout`.
Run `make -C os-image test-qemu` for the selection and build-entrypoint tests
and both package-build drivers' tests, none of which boots a VM.

The build checks package-builder prerequisites before starting Packer — Go,
reprepro, gpg and dpkg-deb for host builds, Nix for VM builds;
`make -C os-image/packer check-deps ARCH=arm64`
runs that check on its own. The agent package uses nfpm, pinned in
`make/tool-versions.mk`.

`nvke-agent` is built as a Debian package from this checkout's `agent/` source
using `make -C agent deb-<arch>`, published into the build's signed suite, and
installed with apt from the [build-only source](#the-builds-apt-repository)
during provisioning.
Host package builds require Linux matching the target architecture with cgo
enabled, as required by the agent package's libc linkage check. Nix mode supplies
that Linux environment and toolchain inside the VM. The package owns the agent, updater,
and both systemd units. Startup is deferred during the bake with
`NKE_AGENT_SKIP_START=1`, which apt passes on to the package's maintainer
scripts; a systemd drop-in preserves the image's SPIRE ordering
and socket wait across package upgrades.
The baked agent is whatever your checkout says — no prebuilt artifact is
pulled. To bake a released agent, check out its `vX.Y.Z` tag first.
The SPIRE agent and TPM tools come from
the `spire-agent` .deb built at bake time out of
[`packages/spire-agent/`](packages/spire-agent/), pinned by version and
SHA-256 in its lock; the build installs that package into the image rather than
dropping the upstream binaries in by hand, so a node ends up with the same
artifact whichever path installed it. The build also installs the Calico
manifests package that the agent uses during offline bootstrap.

Open vSwitch is NVIDIA's DOCA build, `doca-openvswitch-switch`, in kernel mode,
not Ubuntu's `openvswitch-switch`. Its debs come from NVIDIA's DOCA apt
repository through [`packages/doca-ovs/`](packages/doca-ovs/), pinned per Ubuntu
release and architecture by SHA-256 in its lock, and provisioning installs them
from the build-only source. They do not ship in the image's own repository,
which holds only the Kubernetes catalog. Nodes never contact the DOCA repository. Changing
the OVS version means building a new image; it is never upgraded in place.

Both variants install Ubuntu's NVIDIA-tuned kernel (`kernel.package` in
`cidata/autoinstall-lvm.pkrtpl`), so the generic kernel never lands on disk in
the first place — no post-install kernel swap or reboot.

`ARCH=arm64` builds the arm64 image instead (`ARCH=amd64` is the default):

```bash
make os-image-non-fde ARCH=arm64
make os-image-fde ARCH=arm64
```

Both variants build for arm64. Host package-builder mode requires an arm64
Linux host and cgo toolchain. On Apple Silicon macOS and mismatched Linux hosts,
`auto` selects the Nix path, which provides that toolchain: nixpkgs' stock Linux
builder on macOS, the NixOS package VM on Linux. QEMU can emulate
the image guest with `tcg`; package compilation happens separately. `ARCH` picks the right ISO URL,
QEMU binary (`qemu-system-aarch64`), machine type (`virt`), and UEFI firmware
(AAVMF instead of OVMF) automatically; nothing else needs to change per-arch.
`demo-fde.sh` takes the same `ARCH`; `boot-smoke.sh` reads the image filename.

The build-time cloud-init seed is only for Packer's SSH. The provisioner runs
`cloud-init clean` and drops the build key, so each qcow2 is a golden image.

Each Packer build applies the publication QCOW2 conversion once through its
existing `compress-qcow2.sh` post-processor. Before replacing Packer's output,
that path verifies the converted temporary file is a self-contained,
unencrypted QCOW2 with a positive virtual size and no backing file. The
source-owned Make targets check that the checkout is clean before Packer starts
and again before collection. Collection requires exactly one finalized QCOW2,
preserves its basename, and verifies that the copied publication bytes are
identical. By default, the Makefile exports `PACKER_CACHE_DIR` under the ignored
`packer/iso-cache/` tree so Packer's build/download cache does not dirty the
checkout; callers may override that directory without changing the recipe.

### The build's apt repository

The bake takes NVKE's own debs from one signed apt suite. `fetch-artifacts.sh`
builds every package into a scratch directory, then publishes them all with
[`nvke-os publish`](#publish-the-local-apt-repository) as the suite
`nvke-<version>` at `packer/artifacts/debs`. `<version>` is `VERSION` when it
is set, else the checkout's `git describe --tags --always --dirty --match 'v*'`.
The suite's `kubernetes` component is the Kubernetes catalog, and `main` holds
every other deb. Before it builds anything, the script checks that `reprepro`,
`gpg` and `dpkg-deb` are on `PATH`; it builds `nvke-os` itself, with
`CGO_ENABLED=0`. External runners get the same tree from the composer
described under [Direct Packer interface](#direct-packer-interface).

The signature is not provenance. Each publish signs with a fresh key that is
then discarded ([Signing](#signing)), and the public key travels in the same
`debs/` tree it verifies. So apt's check shows the tree is whole and
consistent, but anyone who can change the tree can re-sign it and swap the key.
A key held outside the build is
[#2612](https://github.com/dsx-ai-factory/nvke/issues/2612).

`provision.sh` fails unless the uploaded `debs/dists` holds exactly one suite,
and uses that suite twice:

- **The build-only source.** The guest serves the uploaded suite with
  python3's `http.server` on `127.0.0.1`, on a port picked at run time, and
  adds `/etc/apt/sources.list.d/nvke-build.list` for its `main` component,
  `signed-by` the suite's key. apt installs `nvke-agent`, `nvke-node-identity`,
  `spire-agent`, `doca-openvswitch-switch` and, when `main` offers any, the
  Calico manifests package of its newest Calico stream by version, from it,
  then `nvke-node-sysconfig`, which has to
  follow DOCA, and `nvke-node-boot`, with their other dependencies from the
  build's Ubuntu source. A missing one of these fails the build. Once the
  [image tests](docs/ubuntu-snapshot.md#image-tests) have run, provisioning
  stops the server and removes `nvke-build.list`, both before it rebuilds the
  image's apt lists, so no node carries a source that points at the build.
  An exit trap does both if provisioning fails before then.
- **The signed catalog in the image.** Provisioning installs the `kubernetes`
  component, with the suite's signed `Release`, `InRelease` and `Release.gpg`,
  under `/usr/lib/nvke/debs`, and the suite's public key at
  `/usr/share/keyrings/nvke-archive-keyring.gpg`.
  `/etc/apt/sources.list.d/nke-local.list` names the catalog as a `file:`
  source, `signed-by` that keyring, so apt checks its signature, and the
  image's apt lists index this source alone.
  `/etc/apt/preferences.d/90-nvke-catalog.pref` pins the catalog at 90. Below
  100, apt installs a catalog package by name, such as the Kubernetes stream
  `nvke-agent` asks for at cluster create, but never upgrades an installed
  package from it.

### Direct Packer interface

`packer/` is one directory project. External build systems select exactly one
build and supply already prepared local inputs. Packer does not download image
materials or build packages:

| Build | Exact selector | Output below `output_directory` |
|---|---|---|
| Non-FDE | `nvke-node-non-fde.qemu.nvke-non-fde` | `non-fde/nvke-node.qcow2` |
| FDE | `nvke-node-fde.qemu.nvke-fde` | `fde/nvke-node.qcow2` |

For example, for a local invocation after installing the pinned plugin with
`packer init`:

```bash
cd packer
packer build \
  -only=nvke-node-non-fde.qemu.nvke-non-fde \
  -var architecture=amd64 \
  -var ubuntu_series=26.04 \
  -var material_manifest=/run/nke-image/inputs/material-manifest.json \
  -var output_directory=/run/nke-image/output \
  -var ssh_private_key_file=/run/nke-image/state/id_ed25519 \
  -var ssh_public_key_file=/run/nke-image/state/id_ed25519.pub \
  -var efi_firmware_code=/usr/share/OVMF/OVMF_CODE_4M.fd \
  -var efi_firmware_vars=/usr/share/OVMF/OVMF_VARS_4M.fd \
  .
```

The existing Make targets run `packer init` before validation or build, so the
developer and NVKE CI workflow retain their current plugin-installation path.
Hermetic external runners instead provide the exact Packer executable and the
QEMU plugin version pinned by `packer/versions.pkr.hcl`, expose the authenticated
plugin tree through `PACKER_PLUGIN_PATH`, and run `packer validate` followed by
`packer build`. They do not run `packer init` during the build. A missing or
incompatible plugin therefore fails validation before QEMU starts rather than
falling back to plugin discovery or download.

The `-only` selector is required. Omitting it is unsupported because Packer
runs both directory-project builds, including the FDE build, by default.

Both builds require the `architecture`, `ubuntu_series`, `material_manifest`, `output_directory`,
`ssh_private_key_file`, `ssh_public_key_file`, `efi_firmware_code`, and
`efi_firmware_vars` variables. Supply a matching firmware pair for the
architecture (OVMF for amd64, AAVMF for arm64). The manifest must be an
absolute file path. The requested architecture must be `amd64` or `arm64`, and
both manifest records must match it before Packer selects QEMU or guest
packages. Its sibling `materials/` directory must contain:

- `installer-iso`, the prepared installer ISO;
- `image-inputs`, a tar archive whose root contains the same prepared files that Make
  stages in `packer/artifacts/`: `debs/`, the tree `nvke-os publish` built
  for the image's architecture, and the seven provisioning files listed under
  `--source-files-dir` below. It holds no `nvke-agent.deb` and no flat
  `Packages` index; the agent is in the suite.

This `image-inputs` layout is a breaking interface change for direct Packer
callers. An archive in the earlier layout, with `nvke-agent.deb` at its root and
a flat `debs/Packages` index, still passes `packer validate` and the digest
check: nothing reads its contents until `provision.sh`, after the unattended
install, fails with `expected one suite under .../debs/dists, found 0`. Build
the archive with this checkout's `compose-image-inputs.py`.

The explicit `architecture` is the caller's requested build intent, while the
two manifest records are the independently authenticated material facts. Packer
requires all three values to agree before architecture-specific configuration
is selected. This is a breaking interface change for direct Packer callers:
invocations that previously relied on architecture being derived from the
manifest must now pass `-var architecture=<amd64|arm64>`. The existing Make
targets already supply it. Packer 1.14 does not support cross-variable custom
validation, so a mismatch is reported as an `Invalid index` diagnostic for
`local.material_bound_architectures`; that diagnostic means the requested
architecture does not match both material records.

`ubuntu_series` (`24.04` or `26.04`) must be the installer ISO's series; it
selects the release-specific autoinstall packages. The manifest does not record
the series, so `provision.sh` checks it against the installed system's
`VERSION_ID` and fails the build on a mismatch. This is also a breaking change
for direct Packer callers, which must now pass `-var ubuntu_series=<24.04|26.04>`.
The Make targets derive it from `UBUNTU_RELEASE`.

`ubuntu_snapshot`, `ubuntu_snapshot_base_url` and `ubuntu_source` are
optional. By default the build takes Ubuntu from the live archive, so the
build VM needs access to `archive.ubuntu.com` and `security.ubuntu.com` on
amd64, and to `ports.ubuntu.com` on arm64. `ubuntu_source=snapshot` pins the
build to one `snapshot.ubuntu.com` snapshot
([docs/ubuntu-snapshot.md](docs/ubuntu-snapshot.md)) and needs HTTPS access to
`snapshot.ubuntu.com`, or to a mirror of it named by
`ubuntu_snapshot_base_url`, instead. When the snapshot is unreachable, the
installer aborts and
Packer reports only "Timeout waiting for SSH" once `ssh_timeout` (60 minutes
by default) passes; the reason is in the installer's serial log. Provisioning
uploads `image-tests/test_ubuntu_snapshot.py` and `image-tests/test_suite_origin.py`
(the one `INSTALL_FROM_SUITE=1` runs), so a caller that stages the project must
include both.

The Make targets accept `SSH_PRIVATE_KEY_FILE` and `SSH_PUBLIC_KEY_FILE` as an
optional pair. When both are set, they must be absolute paths. Make verifies
that they are regular files and that the public key matches the private key,
then passes the paths to Packer. When neither is set, Make generates or reuses
`packer/.ssh/id_ed25519` and `packer/.ssh/id_ed25519.pub`. Setting only one path
is rejected before artifact preparation or Packer execution.

The manifest contract is:

```json
{
  "schemaVersion": "nvke.nvidia.com/os-image-materials/v1",
  "materials": [
    {
      "binding": "installer-iso",
      "component": "ubuntu-installer",
      "kind": "disk-image",
      "architecture": "amd64",
      "digest": "sha256:<digest>",
      "path": "materials/installer-iso"
    },
    {
      "binding": "image-inputs",
      "component": "nvke-image-inputs",
      "kind": "archive",
      "architecture": "amd64",
      "digest": "sha256:<digest>",
      "path": "materials/image-inputs"
    }
  ]
}
```

Both records must declare the same `amd64` or `arm64` architecture. The caller
must keep the authenticated manifest and material bytes immutable for the
entire Packer process. The image-input archive may contain only regular files
and directories; links and special entries are rejected before host-side
extraction.

The direct defaults assume a same-architecture, KVM-capable host:
`accelerator=kvm` and `cpu_model=host`. A caller without usable KVM must set
`accelerator=tcg`, select the architecture-appropriate CPU model (`max` for
amd64 or `max,pauth-impdef=on` for arm64), and provide longer `ssh_timeout` and
`boot_wait` values. The Make targets detect KVM and supply those four settings
automatically.

The manifest's `installer-iso` entry carries the ISO's `sha256:` digest. Packer
checks the staged ISO against that authenticated value before booting it. The
project also checks the `image-inputs` archive against its manifest digest
before extracting it into transient host-side state and uploading the expanded
contents. The archive itself is not copied into the guest disk.

External runners can prepare the same input archive and patched installer from
individually built component outputs, without invoking `fetch-artifacts.sh`:

```bash
packer/scripts/compose-image-inputs.py \
  --architecture amd64 \
  --materials-dir /run/nke-image/materials \
  --source-files-dir files \
  --output /run/nke-image/image-inputs.tar \
  --source-date-epoch "$SOURCE_DATE_EPOCH" \
  --version "$VERSION"

packer/scripts/patch-installer-iso.sh \
  /run/nke-image/materials/ubuntu-installer.iso \
  /run/nke-image/installer.iso
```

The `agent` binding is one bare `.deb` file. `calico`, `kubeadm-distro`, `ovn`,
`spire-agent`, `doca-ovs`, `nvke-node-sysconfig`, `nvke-node-boot`, and `nvke-node-identity` are uncompressed GNU/USTAR archives of flat regular `.deb`
files, with filenames unique across all bindings. Only the optional root `.`
directory entry is accepted; omit `Packages`, subdirectories, links, and PAX/GNU
extended metadata headers. The package builders are `packages/cni-calico`,
`packages/kubeadm-distro`, `packages/cni-ovn`, `packages/spire-agent`, `packages/doca-ovs`,
`packages/nvke-node-sysconfig`, `packages/nvke-node-boot`, and `packages/nvke-node-identity`.
Run their `debs` targets, each of which needs an absolute `OUT_DIR`, and archive
only the resulting `.deb` files with
`tar --format=ustar -cf component.tar -C "$OUT_DIR" <package filenames>`.
`packages/doca-ovs` also needs `UBUNTU_SERIES`: DOCA builds each Ubuntu release
separately and its filenames do not say which, so the composer cannot catch a
`doca-ovs` binding fetched for the wrong release.
The composer writes no flat `Packages` index. It publishes the agent and every
bound deb with [`nvke-os publish`](#publish-the-local-apt-repository) as the
archive's `debs/`, the signed suite `nvke-<version>`, where `--version` is the
image version as `git describe` prints it. So the runner puts `nvke-os`, built
from `cmd/nvke-os` with `CGO_ENABLED=0`, on `PATH` with `reprepro`, `gpg` and
`dpkg-deb`; the composer names each one that is missing before it reads any
input. It passes publish no stream flags, and the stream locks from the
`packages/` of the checkout it runs from, so publish selects every lock for
`--architecture`, and the bindings must hold exactly one deb for each package
those locks name
([What it publishes](#what-it-publishes)). The checkout and the materials
must come from the same revision; when publish refuses its input, the
composer's error says so.
The composer reads each deb's `Package` and `Architecture` control fields with
`dpkg-deb`, never its filename. Every package must declare the requested
`--architecture` or `all`, and each Kubernetes catalog package the requested
`--architecture` itself: publish refuses `all` there
([What it publishes](#what-it-publishes)). The `agent` binding's `Package` must be
`nvke-agent`, the SPIRE binding must hold exactly one deb whose
`Package` is `spire-agent`, the inputs exactly one whose `Package` is
each of `doca-openvswitch-switch`, `nvke-node-sysconfig`, `nvke-node-boot` and
`nvke-node-identity`, and at most one of each `nvke-cni-calico-manifests-<x>`,
one per Calico stream.

`--source-files-dir` supplies the checkout's image-owned provisioning files:
`99-disable-network-config.cfg` and `00-dhcp-all.yaml`. Both are required,
copied unchanged, and staged with the same modes as the Make build.
An optional `--cloud-init-datasource-file` adds the site's
[discovery settings](#site-specific-datasource-discovery) to the same archive.
Include this input in the runner's authentication checks when supplied.

The runner must authenticate these files before calling the composer and keep
the authenticated bytes immutable until composition returns. The composer
copies each component archive through a no-follow descriptor into a bounded,
private snapshot before validating and staging its regular package members.
This snapshot prevents caller writes between framing validation and parsing.
The composer rejects unsafe entries and duplicate filenames. Each input archive
is limited to 16,384 entries. Component archives may supply at most 16,384
packages, plus one standalone agent package, for 16,385 packages total. The
limits are 1 GiB per package and 7 GiB aggregate package bytes, including the
standalone agent. It normalizes archive
directory permissions independently of the host
umask. The signed suite keeps one version of each package per component, so
two staged debs with the same `Package` fail `nvke-os publish` with an input
error, and the composer with it. The ISO patcher
accepts a prepared local ISO and performs no acquisition. The runner must verify
the source ISO against its authenticated upstream digest, for example Ubuntu's
signed `SHA256SUMS`, before either ISO tool parses it. The patched ISO digest
does not authenticate the upstream ISO. Both adapters leave
the source tree unchanged and write under caller-selected output directories.
`guest_memory_mib` controls Packer guest memory, with the existing 8192 MiB
default. Its 1024 MiB validation floor is a schema constraint only; it does not
claim the Ubuntu installer will complete at that memory size. Keep the default
unless an alternative has passed image-bake and boot validation.
Make callers can pass `GUEST_MEMORY_MIB` to set the same Packer input.

The composer delegates archive parsing to Python's standard library. Its regular
member budgets, strict end markers, and rejection of extended metadata do not
authenticate input archives or replace the runner's
resource isolation and material verification.

The SSH files are caller-owned attempt state. The direct caller generates the
pair before invoking Packer and supplies both absolute paths. Packer uses the
private key while autoinstall injects the matching public key. Packer's generated
`SSHPublicKey` value is available only to its boot-command template and cannot be
interpolated into `http_content`, so omitting these inputs would not produce a
bootable SSH handoff. `provision.sh` removes the authorized build key before the
image is finalized.

The Make targets remain the normal developer and CI entry point. They prepare
the same material layout, use the supplied key pair when both key variables are
set or generate the Make-owned pair otherwise, run one exact selector, and move
the byte-identical finalized QCOW2 to the existing versioned output filename.

After an interrupted build, `make clean-packer-scratch` removes only transient
Packer inputs and output state while preserving the downloaded ISO and prepared
packages. `make clean-fde-output` and `make clean-non-fde-output` additionally
remove the selected variant's completed output.

### Optional IMDS node attestor

To include IMDS, pass the [package's local-file inputs](packages/spire-agent/README.md#optional-dsx-imds-agent)
to the image Make target. Without them, TPM remains the default.

## Full-disk-encryption (FDE) variant

An opt-in build that lays down an LVM-on-LUKS2 root volume via the Ubuntu
Server installer + autoinstall, then defers TPM 2.0 binding to first boot on
the target hardware. See [docs/full-disk-encryption.md](docs/full-disk-encryption.md)
for the full design, verification steps, and (unrecoverable-by-design)
failure modes.

```bash
cd packer
make os-image-fde
```

Output: `packer/output-fde/nvke-node-fde-ubuntu-<version>-<arch>.qcow2` (e.g.
`nvke-node-fde-ubuntu-26.04.1-amd64.qcow2`). `LUKS_PASSPHRASE` (default
`changeit` — **set this to a real value for any build that will run on real
hardware**; see [docs/full-disk-encryption.md](docs/full-disk-encryption.md))
sets the build-time-only passphrase, which the shipped image never retains
once a node's first boot completes a verified TPM bind.

## Non-FDE variant (no encryption)

This image uses the same LVM-backed ext4 layout as the FDE variant. It has no
LUKS, Clevis, or TPM binding. `lvm-growth-firstboot.service` expands the
partition, PV, LV, and filesystem after the image boots on a larger disk.

Both variants apply `ROOT_FS_LABEL` to the root filesystem. Its default is
`cloudimg-rootfs`. An image importer can use this label instead of a device
path. Set a different label when you build the image:

```bash
make os-image-non-fde ROOT_FS_LABEL=nke-rootfs
```

```bash
cd packer
make os-image-non-fde
```

Output: `packer/output-non-fde/nvke-node-non-fde-ubuntu-<version>-<arch>.qcow2`
(e.g. `nvke-node-non-fde-ubuntu-26.04.1-amd64.qcow2`). Boot it with
`boot-smoke.sh` (`QCOW` defaults to the single qcow2 under `output-non-fde/`;
firmware is discovered automatically):

```bash
./scripts/boot-smoke.sh
```

The smoke test copies the qcow2 to a larger virtual disk. It then boots that
disk and verifies that the first-boot service expands the root filesystem.

It also compares the image's signed catalog with the
[repository the bake published](#the-builds-apt-repository).
`NVKE_PUBLISHED_REPO` names that tree and defaults to `packer/artifacts/debs`,
where `prepare-artifacts` leaves it, so run `boot-smoke` in the checkout that
baked the image, or point the variable at the tree the bake consumed. Before
it boots anything, it reads the `nvke-agent` version from the suite's `main`
index and the `nvke-kubeadm-distro-<version>` streams from its `kubernetes`
index, both for the image's architecture. It fails there, naming
`NVKE_PUBLISHED_REPO`, when the directory is missing, `dists/` holds other than
exactly one suite, either index is missing, `main` has no `nvke-agent` stanza
or several, or `kubernetes` has no stream. In the booted image it then checks
that:

- `apt-get update` of `nke-local.list` alone succeeds with no warning or
  error, so the catalog verifies with the image's keyring;
- the installed `nvke-agent` is the published version, and every published
  stream installs from the catalog (`apt-get install --simulate`);
- no apt source carries `trusted`, `allow-insecure`, `allow-weak` or
  `allow-downgrade-to-insecure`, and `file:/usr/lib/nvke/debs/` is a
  source `signed-by` `/usr/share/keyrings/nvke-archive-keyring.gpg`;
- `/var/tmp/test_ubuntu_snapshot.py` and `/var/tmp/test_suite_origin.py`, the image
  tests provisioning ran, are gone;
- with `INSTALL_FROM_SUITE=1`, `/etc/apt/sources.list.d` holds `nke-local.list`
  alone, `/etc/apt/sources.list` is empty, and apt's one source is
  `file:/usr/lib/nvke/debs/`.

## Interactive VM

`make run-vm QCOW=<path>` boots any qcow2 this repo produces and leaves it
running with SSH forwarded, for poking around manually — unlike
`boot-smoke`/`demo-fde.sh`, it runs no checks and doesn't tear itself down.
It prints the exact `ssh` command to use once the VM is up (key path and
port included); by default that's:

```bash
ssh -i packer/.ssh/id_ed25519 -p 2222 -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null ubuntu@127.0.0.1
```

**To quit, use `Ctrl-A` then `X`, not plain `Ctrl-C`**: QEMU runs with
`-nographic`, so your terminal is the guest's serial console, and plain
`Ctrl-C` is sent to the guest as literal input (garbling a login prompt)
instead of stopping QEMU. See the comment at the top of
[`packer/scripts/run-vm.sh`](packer/scripts/run-vm.sh) for the full env var
list (`OVMF_CODE` defaults automatically from the image filename since every qcow2 this
repo builds is UEFI-only; `TPM=1` attaches a TPM for the FDE image).
Examples:

```bash
make run-vm QCOW=packer/output-non-fde/nvke-node-non-fde-ubuntu-26.04.1-amd64.qcow2
make run-vm QCOW=packer/output-fde/nvke-node-fde-ubuntu-26.04.1-amd64.qcow2 TPM=1
make run-vm QCOW=packer/output-non-fde/nvke-node-non-fde-ubuntu-26.04.1-arm64.qcow2
```

## Release

For an installation, [build the OS image](#build-the-os-image), then follow
[Build and host node OS images](../docs/operate/build-node-images.md) to serve
your image to your machines.

### Internal maintainer publication

The publication pipeline produces private artifacts for internal use. Its
registries and release CDN are not a supported download path for external
users. Maintainers can find the tag triggers, destinations and publication
controls in the [artifact publication reference](../docs/artifact-publication.md).

A `vX.Y.Z` release tag runs `.github/workflows/os-image-artifact.yml` to
build, validate and publish the private node images.

The workflow selects the source-owned Make collection target for each matrix
variant. Make copies the final QCOW2 under its existing basename and verifies
that the publication copy is byte-identical.

**FDE security note**: the published image's `LUKS_PASSPHRASE` is the
shared, documented build-time placeholder (`changeit`), baked into both a
LUKS passphrase slot and GRUB's `luks.key=` kernel parameter until a node's
first real boot completes a verified TPM bind (see
[docs/full-disk-encryption.md](docs/full-disk-encryption.md)). Anyone with
console/physical access to an unbound node can read it and unlock the
volume with it — this is a known, accepted tradeoff for publishing a
build-and-go FDE image without a per-node secret-provisioning story.
Verify a node closed that window with `luks-tpm-verify` before trusting
TPM-only unlock in production.

The workflow builds each architecture natively on the `arc-amd64-kvm` and
`arc-arm64-kvm` runners, chosen for real `/dev/kvm`: under `tcg` software
emulation a full FDE bake took 1h39m on amd64, and arm64 never finished. The
job's "Enable KVM access" step fails immediately if `/dev/kvm` is absent or
unusable, rather than silently falling back to the ~10x-slower emulated path.
The Makefile still retains its portable same-architecture KVM probe and TCG
fallback for local builds.

If the FDE/non-FDE build or boot-smoke steps fail in CI, download the
`install-console-logs-<arch>[-ubuntu24.04]-<variant>` artifact from the run — it's the guest's own
serial console output (boot + autoinstall), uploaded regardless of outcome
since there's no VNC/monitor access on the runner to inspect a stuck build
interactively.

The baked `nvke-agent` is built from the tagged commit's `agent/` source, so
the agent version is fixed by the ref the workflow runs on.

## First boot (cloud-init)

### Site-specific datasource discovery

Both image variants keep Ubuntu's default discovery unless you supply
`CLOUD_INIT_DATASOURCE_FILE`. Use a trusted cloud-init configuration file
containing only datasource settings. Provisioning copies it verbatim to
`/etc/cloud/cloud.cfg.d/99-site-datasource.cfg` and sets `policy: enabled`
in `/etc/cloud/ds-identify.cfg` after cleaning the installer seed. The file
is world-readable. Keep secrets and instance user-data out of it.

#### NICo example

When the imager cannot write a seed to the encrypted root, cloud-init can
fetch instance user-data from NICo's EC2-compatible metadata service (FMDS).
This example tries a local NoCloud seed first, then FMDS. Run from the
repository root with your usual build inputs:

```sh
site_cfg=$(mktemp)
cat > "$site_cfg" <<'EOF'
datasource_list: [ NoCloud, Ec2 ]
datasource:
  Ec2:
    metadata_urls: [ "http://169.254.169.254" ]
    strict_id: false
    timeout: 5
    max_wait: 20
EOF
make -C os-image/packer os-image-fde ARCH=arm64 CLOUD_INIT_DATASOURCE_FILE="$site_cfg"
```

Use `strict_id: false` only on a network where you trust the service at
that address. FMDS must remain reachable after tenant networking starts
so cloud-init can check the instance identity on reboot.

Point the NICo provisioning profile at the resulting QCOW2 and supply
user-data through the profile. On a host without a local seed, verify that
`cloud-id` reports `ec2` and `cloud-init query instance_id` matches the
NICo assignment. With a local seed, expect `nocloud`.

### Instance user-data

Do **not** bake SPIRE server, trust domain, bundle, or join token. Pass them
as instance user-data, for example:

```yaml
#cloud-config
write_files:
  - path: /etc/nke/spire.env
    permissions: "0600"
    content: |
      SPIRE_SERVER_ADDRESS=spire.example.com
      SPIRE_SERVER_PORT=8081
      SPIRE_TRUST_DOMAIN=example.org
      SPIRE_JOIN_TOKEN=REDACTED
  - path: /etc/nke/trust-bundle.pem
    permissions: "0644"
    content: |
      -----BEGIN CERTIFICATE-----
      ...
      -----END CERTIFICATE-----
```

`nvke-spire-configure.service` reads the files after cloud-init writes them, renders
`/etc/spire-agent/agent.conf`, and only then does `spire-agent` start.
`nvke-agent` starts after the workload API socket exists.

The site SPIRE server must also register a workload entry for root
`nvke-agent` (unix attestor, uid 0) and an identity under an accepted caller
path for whatever will dial the node (controller or `nvke-os-image-check`);
see [Checker](#checker).

## Conntrack limits

At every boot, `conntrack-tune.service` writes
`/run/sysctl.d/50-nvke-conntrack.conf`, sizing `nf_conntrack_max` from the
node's RAM: 600000 on nodes with 9375 MiB of RAM or more, less on smaller VMs.
It only ever raises the kernel's values, and `systemd-sysctl` applies the file
early in boot. `/usr/lib/sysctl.d/50-nvke-conntrack-timeouts.conf` sets
TIME_WAIT to 60s. Both come from the `nvke-node-sysconfig` package. On Calico clusters kube-proxy re-sets the limit from the node's CPU
count when it starts, which is lower than 600000 on nodes with 18 or fewer
logical CPUs; see [SPEC.md](SPEC.md#conntrack-limits).

To check a node:

```bash
cat /run/sysctl.d/50-nvke-conntrack.conf   # what boot generated, and from how much RAM
sysctl net.netfilter.nf_conntrack_max net.netfilter.nf_conntrack_buckets net.netfilter.nf_conntrack_count
journalctl -u conntrack-tune
```

To override, add a file to `/etc/sysctl.d`: a same-named
`50-nvke-conntrack.conf` replaces the generated one, and any later-sorting
file, such as `60-conntrack.conf` or `99-local.conf`, overrides individual
keys, higher or lower. `boot-smoke.sh` and
`demo-fde.sh` run `packer/scripts/check-conntrack.sh` against each built
image.

## Optional APT acquisition capture

Direct Packer callers can set `capture_apt_acquisitions=true` to download the
actual APT package archives before final provisioning cleanup. See
[the capture contract](docs/apt-acquisition-capture.md) for output paths, scope,
limits and validation. Capture is disabled by default and does not by itself
prove a complete acquisition closure or bind evidence to a build Run.
The Make targets do not collect the capture; use direct Packer for this output.

## Checker

`nvke-os-image-check` confirms that a booted node's `nvke-agent` answers over
SPIFFE mTLS. Use it to qualify an image you built, against a SPIRE server you
control. It is not an install step: on the management-cluster path no SPIRE
server exists until `nvkectl bootstrap site` runs, so a node has nothing to
attest to before then.

`make build` from the repository root writes `bin/nvke-os-image-check`;
`make -C os-image build` writes `os-image/bin/nvke-os-image-check`.

### Before you run it

- The node booted with the [first-boot user data](#first-boot-cloud-init),
  attested to your SPIRE server, and `nvke-agent` is active on it. Until the
  node attests, `journalctl -u nvke-agent` shows
  `timed out waiting for SPIFFE workload API socket` and the unit restarts.
- Your SPIRE server has the workload entry for root `nvke-agent` (unix
  attestor, uid 0), parented to the node's agent SPIFFE ID.
- The machine running the checker has a SPIRE agent in the same trust domain,
  and an entry that issues the checker an SVID under a caller path the agent
  accepts:

  | Prefix | Status |
  |---|---|
  | `/tenant/nvke/service/` | Canonical. |
  | `/nke-service/` | Legacy. Still what the SPIRE values under `controller/deploy/` and `controller/scripts/dev-env-spire.sh` issue. |
  | `/nvke-service/`, `/tenant/nke/service/` | Transitional. |

  The checker refuses to dial when its own SVID is outside these, because the
  agent would reject the handshake. `controller/scripts/dev-env-spire.sh` sets
  up a local SPIRE.

### Run it

```bash
nvke-os-image-check --endpoint 192.0.2.10:15005
```

| Flag | Default | Meaning |
|---|---|---|
| `--endpoint` | required | Node address, `host` or `host:port`. The port defaults to `15005`. |
| `--spiffe-socket` | `unix:///tmp/spire-agent/public/api.sock` | Local SPIFFE workload API. |
| `--expect-trust-domain` | unset | Fail unless the checker's own SVID is in this trust domain. |
| `--tls-jwt` | `false` | Expect the `NKEAuth` record; see below. |
| `--timeout` | `30s` | Limit for the whole probe. |
| `--version` | | Print the version and exit. |

A pass means all of these held, in order:

1. The checker's SVID is under an accepted caller path, and in
   `--expect-trust-domain` if you set it.
2. The mTLS handshake completed, and the agent's SVID is in the checker's
   trust domain.
3. gRPC reflection on the agent lists `proto.NodeAgent`.
4. `GetKubeadmStatus` returned.

On a pass the checker exits 0 and logs `nvke-agent reachable` with
`agent_version`, `kubeadm_status` and `services`. On a failed probe it exits 1
and logs `probe failed`; a usage error exits 2.

| Error starts with | Likely cause |
|---|---|
| `spiffe workload api:` | No workload API at `--spiffe-socket`, or no entry issues the checker an SVID. |
| `client spiffe identity:` | The checker's SVID path is outside the accepted prefixes, or its trust domain differs from `--expect-trust-domain`. The message names only the canonical prefix. |
| `nvke-agent rpc: reflection: dial nvke-agent:` | The connection or handshake failed: the port is unreachable, `nvke-agent` is not running because the node has not attested, or the agent's SVID is in another trust domain. Check `journalctl -u spire-agent` on the node. If the error mentions the server preface, the agent likely runs `--grpc-auth-mode=tls-jwt`; add `--tls-jwt`. |
| `nvke-agent rpc: proto.NodeAgent not in reflection listing` | Something other than `nvke-agent` answered on the port. |
| `nvke-agent rpc: GetKubeadmStatus:` | The handshake worked but the agent failed the call. Check `journalctl -u nvke-agent` on the node. |

### `tls-jwt` agents

If the node runs `nvke-agent --grpc-auth-mode=tls-jwt`, pass `--tls-jwt`:

```bash
nvke-os-image-check --endpoint 192.0.2.10:15005 --tls-jwt
```

That agent writes an `NKEAuth` record after the TLS handshake and before the
HTTP/2 preface, so a probe that does not expect it reads the record as a
corrupt preface and reports an opaque transport failure. With the flag, the
checker consumes the record and logs the token's `sub` claim as
`unverified_auth_subject` — useful when a node's identity does not match the
UUID the controller dialled. The checker does not verify the signature; only
the controller validates the token.

## Publish the local apt repository

`nvke-os publish` builds a signed apt repository with one suite from the debs
a build produced. `make -C os-image build` writes `os-image/bin/nvke-os`;
`nvke-os-node` does not have the verb.

```bash
nvke-os publish \
  --debs /srv/nvke/debs \
  --out /srv/nvke/repo \
  --version "$(git describe --tags --always --dirty --match 'v*')" \
  --arch amd64 \
  --packages-dir os-image/packages
```

| Flag | Required | Meaning |
|---|---|---|
| `--debs` | yes | Directory holding the built debs, each built for `--arch` or `all`. A deb for another architecture is an input error. |
| `--out` | yes | Directory to create the repository at. It must not exist; its parent must. |
| `--version` | yes | Image version, as `git describe` prints it. The suite is `nvke-<version>`. |
| `--arch` | yes | `amd64` or `arm64`, the suite's one architecture. |
| `--packages-dir` | yes | Directory holding the stream locks, `os-image/packages`. |
| `--k8s-versions` | no | Kubernetes streams. Each `<x>`, with or without a leading `v`, selects `kubeadm-distro/lock/<arch>/v<x>.lock`. |
| `--without-calico` | no | Exclude Calico locks and packages. Conflicts with nonempty `--calico-versions` and rejects Calico debs and selected-architecture lock entries. |
| `--calico-versions` | no | Calico streams. Each `<x>`, with or without a leading `v`, selects `cni-calico/lock/<arch>/v<x>.lock`. |
| `--ovn-streams` | no | OVN-Kubernetes streams. Each `<s>` selects `cni-ovn/lock/<arch>/<s>.lock`. |
| `--lock` | no | A release lock. `main` then holds exactly its set for `--arch`; see [The locked set](#the-locked-set). |
| `--cache` | no | Directory that keeps the Ubuntu debs `--lock` fetches, by sha256, across runs. Needs `--lock`. |
| `--format` | no | `text` (the default) or `json`. |

Each stream flag takes a LIST separated by spaces or commas, such as
`--k8s-versions 1.36.3,1.37.2`. An absent or empty LIST selects every lock of
that kind for `--arch`, except Calico when `--without-calico` is set. A stream
with no lock is an input error, and so is a
catalog deb in `--debs` that no selected lock names, so narrow `--debs` with
the streams. With `--without-calico`, no Calico lock directory is needed;
Kubernetes and OVN locks and debs remain required. Calico debs in `--debs`
and Calico packages in the selected architecture's release lock are rejected,
not silently omitted. This flag affects publishing only: the current image
composer and bake still require Calico.

`--version` must start with a letter or a digit and hold only letters, digits,
`.`, `+`, `~` and `-` (`^[A-Za-z0-9][A-Za-z0-9.+~-]*$`). `git describe` output
such as `v1.2.3-4-gabcdef0-dirty`, and a bare commit, both qualify. Anything
else is a usage error.

### What it publishes

publish reads every regular file named `*.deb` directly in `--debs`, in name
order, and nothing else: it skips subdirectories, symlinks and every other
file. It reads each deb's `Package`, `Version` and `Architecture` with
`dpkg-deb --field`, so a file name never matters.

The suite `nvke-<version>`, which is also its codename, has the architecture
`--arch` and two components:

- `kubernetes` is the Kubernetes catalog, which `internal/catalog` selects
  from the stream locks: `nvke-kubeadm-distro-<x>` for each Kubernetes lock
  `v<x>.lock`; `nvke-cni-calico-manifests-<x>` and `nvke-cni-calico-images-<x>`
  for each Calico lock `v<x>.lock` unless Calico is excluded; and `nvke-cni-ovn-charts-<s>` and
  `nvke-cni-ovn-images-<s>` for each OVN lock `<s>.lock`, less any leading `v`.
  Each needs exactly one deb whose `Architecture` is `--arch`, not `all`: the
  locks are per architecture. Only the locks' file names are read.
- `main` is every other deb, plus each Calico manifests deb, which is
  therefore in both. The image installs the newest stream's at bake time
  ([SPEC.md](SPEC.md)), while `kubernetes` holds each Calico stream whole,
  manifests and images, for `nvke-agent` to install on request.

Without `--lock`, publish neither filters nor removes duplicates. Two debs of one `Package` in a
component, or a deb whose `Architecture` is neither `--arch` nor `all`, is an
input error.

```text
<out>/
├── nvke-archive-keyring.gpg        public key, binary, for apt's signed-by
├── dists/nvke-<version>/
│   ├── Release
│   ├── InRelease                   Release, clearsigned
│   ├── Release.gpg                 Release's detached signature
│   ├── main/binary-<arch>/         main's indexes
│   └── kubernetes/binary-<arch>/   kubernetes's indexes
└── pool/                           the debs
```

Every directory is 0755 and every file 0644, whatever the umask.

### The locked set

With `--lock`, `main` holds exactly what the lock lists for `--arch` (#2611),
and `kubernetes` is chosen as above:

- Each of our debs in `--debs` that the lock lists, such as `nvke-agent`, DOCA
  and the metapackages `nvke-os render` built. Where the lock pins a version,
  or a sha256, the deb must match it. A deb the lock does not list is left out,
  and a locked one that `--debs` lacks is an input error.
- Every package the lock lists from `ubuntu`, kernel, bootloader and layout
  packages included. publish fetches each from
  `<inputs.ubuntu.archive>/<snapshot>/<filename>` and checks its size and
  sha256 against the lock. It retries a failed fetch three times, and never a
  404 or 410. A fetch that gets no headers, or no body bytes, for a minute
  counts as failed.
- A deb of ours with the name of a locked Ubuntu package fails with
  `LOCK-STALE` (41): lock refuses that collision unless `inputs.prefer` names
  our deb, and then records ours, so the lock is stale. Two debs of ours with
  one package name fail with `INPUT` (11), as without `--lock`, and so does a
  lock that lists one name twice for an architecture.

`fetch-artifacts.sh` does this when `PUBLISH_LOCKED=1`: it renders the
metapackages from `release/<series>.yaml` and publishes with that spec's lock.
The switch is off by default, so the suite stays what it was until the build
installs from it (#2211). Each architecture's locked Ubuntu set is about
1.2 GB. `LOCK_DEB_CACHE` keeps it between builds.

publish builds the tree in a new `.nvke-publish-*` directory in `--out`'s
parent and renames it to `--out` only once it is complete. An existing
`--out`, a dangling symlink included, is refused and left untouched. publish
checks `--out` and its parent before it reads a deb, and `--out` again just
before the rename. On any failure it removes the staging directory, so nothing
is at `--out`.

### Result and exit codes

Progress goes to stderr, and the result to stdout. As text:

```text
suite: nvke-<version>
out: <out>
keyring: <out>/nvke-archive-keyring.gpg
main: <n> packages
kubernetes: <n> packages
```

With `--format json`, one line, shown wrapped here:

```json
{
  "schemaVersion": "os.nvke.dev/publish-result/v1",
  "suite": "nvke-<version>",
  "out": "<out>",
  "keyring": "<out>/nvke-archive-keyring.gpg",
  "components": {
    "main": [{"package": "nvke-agent", "version": "<Version>", "architecture": "amd64"}],
    "kubernetes": [{"package": "nvke-kubeadm-distro-1.36.3", "version": "<Version>", "architecture": "amd64"}]
  }
}
```

`out` is `--out` as given. Each component lists its debs sorted by `package`,
and an empty one is `[]`. A breaking change to the shape moves
`schemaVersion`.

A failure prints `nvke-os: [<code>] <message>` on stderr and exits:

| Exit | Code | When |
|---|---|---|
| 0 | | The repository is at `--out`. |
| 1 | `NVKE-OS-E-INTERNAL` | An unexpected internal failure. |
| 2 | `NVKE-OS-E-USAGE` | A required flag is missing, `--version`, `--arch` or `--format` is invalid, or the command line has an unknown flag or a stray argument. |
| 11 | `NVKE-OS-E-INPUT` | Input the run cannot use; retrying unchanged fails the same way. `--out` exists or cannot be checked; `--out`'s parent is missing, is not a directory or cannot be checked; `--debs` is missing or holds no deb; `dpkg-deb` cannot read a deb, or the deb lacks `Package`, `Version` or `Architecture`; any catalog error: a missing lock, a locked package with no deb or more than one, a locked package's deb for another architecture, or a catalog deb that no selected lock names; a duplicate `Package` or a wrong `Architecture` in a component; a deb reprepro refuses, such as one with no `Section` or `Priority`; or `dpkg-deb`, `reprepro`, `gpg` or `gpgconf` is not on `PATH`. With `--lock`, also: a lock with no packages for `--arch`, a locked deb of ours that `--debs` lacks, a lock that lists one name twice for `--arch`, or a locked Ubuntu package the snapshot answers 404 or 410 for. |
| 30 | `NVKE-OS-E-UNAVAILABLE` | With `--lock`, the Ubuntu snapshot stayed unreachable after every retry. Retrying may succeed. |
| 31 | `NVKE-OS-E-TIMEOUT` | The run was cancelled, as by SIGINT or SIGTERM. Retrying may succeed. |
| 40 | `NVKE-OS-E-REPOSITORY` | Any other failure of dpkg-deb, reprepro, gpg or the host, building, signing or writing the repository from accepted input, such as a dpkg-deb or reprepro killed by a signal. |
| 41 | `NVKE-OS-E-LOCK-STALE` | With `--lock`, a deb of ours has the name of a locked Ubuntu package. `nvke-os lock --check` exits 41 too, when the lock differs from the spec. Either way, run `nvke-os lock`. |
| 44 | `NVKE-OS-E-LOCK-SCHEMA` | `--lock` is not a lock, or it lacks the snapshot, or an Ubuntu entry lacks its version, size, sha256 or filename. Checked before any fetch. |
| 47 | `NVKE-OS-E-CHECKSUM` | With `--lock`, a fetched deb's size or sha256, or one of our debs' version or sha256, is not the lock's. |
| 48 | `NVKE-OS-E-INPUT-MISSING` | `--lock` does not exist. |

### Signing

Each run makes a fresh ed25519 key, with no passphrase and no expiry, in a
`GNUPGHOME` of its own: a short `/tmp/nvke-gpg-*` directory, because gpg-agent
puts its socket there and a socket path is limited to about 100 bytes. Before
it exits, publish stops that gpg-agent and removes the `GNUPGHOME` with the
private key; reprepro's configuration and database, in a private
`nvke-reprepro-*` directory under `$TMPDIR` (else `/tmp`), go too. The key is
never committed, and nothing of it is written anywhere but the public keyring
in the tree.

gpg signs the Release file into `InRelease` and `Release.gpg`, both over
SHA-512. apt verifies them against the keyring with `signed-by`:

```text
deb [signed-by=<out>/nvke-archive-keyring.gpg] <url> nvke-<version> main kubernetes
```

The Release file's `Date` and the key's creation time come from the clock:
publish removes `SOURCE_DATE_EPOCH` from the environment of every reprepro and
gpg call. Two runs over the same debs therefore make different keys and
signatures, and each Release file carries the time of its own run.

Signing sits behind the `Signer` interface in `internal/aptrepo`, the seam
through which an external signer can replace the local key later
([#2612](https://github.com/dsx-ai-factory/nvke/issues/2612)). The
[apt repository engine decision](docs/adrs/20261208-apt-repository-engine.md)
records why.

### Tools

publish runs `dpkg-deb`, `reprepro`, `gpg` and `gpgconf` from `PATH`:

| Where | Tools |
|---|---|
| Linux host | `reprepro`, `gnupg` and `dpkg-dev` from the package manager, and Go to build `nvke-os`; see [Build the OS image](#build-the-os-image). |
| Nix paths: the Linux package VM and the macOS stock builder | [nix/build-tools.nix](nix/build-tools.nix), which carries reprepro, gnupg, dpkg and Go. |
| External runners | `nvke-os`, `reprepro`, `gpg` and `dpkg-deb`, which they carry themselves. |
| macOS host | Neither reprepro nor gpg. Its unit tests use the `aptrepotest` fakes, and real publishing is proven in the [container tier](#container-tests). |

## Verify an image against the lock

`nvke-os verify` compares the packages an image or a node holds with a
[release lock](docs/release-lock.md). `nvke-os-node verify` is the same code, for
a running node. It reads the dpkg status database under `--root` (default `/`,
the running node) and never changes it.

```bash
nvke-os verify --root /mnt/image --lock os-image/release/26.04.lock.yaml \
  --spec os-image/release/26.04.yaml --layout lvm
```

**Observe mode.** Verify reports differences and exits 0 whatever it finds. Only
a run that cannot compare at all fails. Expect large drift until the build
installs from a pinned Ubuntu snapshot (#2206): read the report to correct the
spec, not to chase upstream churn. A later change (#2214) makes verify a gate.

| Flag | Meaning |
|---|---|
| `--lock` | The release lock to compare with. Required. |
| `--spec` | The release spec whose `verify` policy applies. Without it, foreign packages fail and the installed Kubernetes stream is checked, which is what both shipped specs say. |
| `--arch` | Which of the lock's package lists to use. Default: the architecture of the root's `dpkg` package. |
| `--layout` | A disk layout from the spec, such as `lvm` or `lvm-luks`. Needs `--spec`, which names the layouts: the lock cannot tell a mistyped layout from one whose packages are all shared. Default: every layout's packages are expected. |
| `--root` | Filesystem root holding `var/lib/dpkg/status`. Default `/`. |
| `--acquisitions` | The build's `apt-acquisitions.tar` ([apt-acquisition-capture.md](docs/apt-acquisition-capture.md)). Each captured archive must be the locked bytes; see [Origin](#origin). Without it, origin is not checked. |
| `--format` | `text` (default) or `json`. |

### What it reports

Verify compares two sets of (name, architecture) pairs. It does not predict what
apt would do: the lock is apt's own answer, so alternatives, virtual packages and
`Provides` are already resolved to the concrete names the lock lists.

| Kind | Meaning | Severity |
|---|---|---|
| `missing` | The lock holds the package and the image does not. A package dpkg keeps only as `config-files` counts as absent. | `fail` |
| `drift` | Both hold it, at different versions. Skipped for a lock entry with no version, as for a package built from the commit. | `fail` |
| `incomplete` | A locked package is present but short of installed: unpacked, half-configured, triggers pending or reinstall required. | `fail` |
| `foreign` | The image holds a package the lock does not. | the spec's `verify.foreignPackages`, `fail` or `warn`; `info` when `verify.allowForeign` lists it |
| `other-layout` | The image holds a package the lock lists only for another disk layout, such as `clevis` on a non-FDE image. It is neither expected nor foreign, so it gets its own kind. | `warn` |
| `held` | A locked package is on hold. It is reported, not judged. | `warn` |
| `unlocked-bytes` | With `--acquisitions`: apt consumed an archive of a locked package at another version, or with a sha256 or size the lock does not pin. | `fail` |
| `unlocked-archive` | With `--acquisitions`: apt consumed an archive of a package the lock does not hold. | as `foreign` |
| `unpinned-bytes` | With `--acquisitions`: the lock entry pins no sha256, as for a package built from the commit in a lock that is not sealed, so the bytes cannot be checked. A pinned version is still compared. | `warn` |

`allowForeign` entries are globs on the package name. With `verify.components`
set to `kubernetes: installed-stream`, a Kubernetes stream is expected only when
one of its packages is installed, so an image carrying one Kubernetes stream is
not held to the others.
The cost of that rule: an image that lacks a whole stream, because none of its
packages is installed, reports nothing for it. `installed-stream` cannot catch
a stream that was dropped from the image entirely, and neither can the gate in
#2214 while the policy is set that way.

Severity says what the gate will do with a finding. In observe mode it is only a
label, and the last line counts the findings that would fail.

```text
lock nvke-node (resolute, snapshot 20261119T000000Z), arch amd64, layout lvm, observe mode
fail missing    socat:amd64 1.8 locked
fail drift      bash:amd64 5.3 installed, 5.2 locked
fail foreign    snapd:amd64 2.68 installed
1 missing, 1 drift, 0 incomplete, 1 foreign (0 allowed), 0 other-layout, 0 held; 2 expected, 3 installed; 3 would fail
```

With `--format json` the result is one object, the report, with
`schemaVersion` `os.nvke.dev/verify-report/v1`, the `lock`, `series`, `snapshot`,
`arch` and `layout` compared, the installed `streams`, any `warnings`, the
`findings` and a `summary` of counts. With `--acquisitions` it adds an
`acquisitions` object (`scope`, `archives`, `matched`), the acquisition kinds'
counts in `summary`, and on those findings the `acquired` version,
`acquiredSha256` and `lockedSha256`. Without it none of these appear. With `--spec`, a warning says when the
lock's `metadata.spec` digest or series is not the spec's: the lock is stale for
that spec, and the report compares against the wrong set. A breaking change to the shape moves `schemaVersion`.

### Origin

dpkg's status database records no origin, so the manifest comparison cannot say
where a package came from. With `--acquisitions`, verify reads the capture tar,
hashes every member against its `manifest.json`, and matches each captured
archive with the lock entry for its name and architecture, in any layout or
stream: version, `sha256` and `size` must all be the lock's.

What a clean result proves: every archive apt consumed during the capture
window is byte for byte a locked deb. What it does not prove:

- **Which source served the bytes.** The capture's repository URIs are
  candidate locations, not observed ones. Matching bytes is provenance by
  content.
- **Anything outside the capture.** The base system from the ISO, non-apt
  downloads, and packages installed after the export, such as DOCA's Open
  vSwitch, are not in it ([apt-acquisition-capture.md](docs/apt-acquisition-capture.md)).
- **That the capture belongs to this image.** The caller binds the tar to the
  build it came from.

The report's `acquisitions` object, and the text header's "origin from N
captured archives", say that origin was checked. A report without them is
clean on names and versions only. CI does not pass `--acquisitions` yet: the
capture is off by default.

### Exit codes

| Exit | Code | When |
|---|---|---|
| 0 | | The comparison ran, with or without findings. |
| 2 | `NVKE-OS-E-USAGE` | `--lock` is missing, the root has no dpkg status database, `--arch` cannot be inferred, or `--layout` is not a layout of the spec. |
| 11 | `NVKE-OS-E-INPUT` | The lock, spec or capture cannot be read or is invalid, a captured member is not the bytes its manifest records, the lock holds nothing for the architecture, or the capture is for another architecture. |
| 1 | `NVKE-OS-E-INTERNAL` | The dpkg status database is malformed. |

### In CI

The build's "Extract SBOMs from the qcow2" step runs verify on every image in the
matrix, against `os-image/release/<series>.lock.yaml` and its spec, with the
layout the variant bakes. The report is `<disk>.verify.json` and `.verify.txt`,
in the step summary and in the `verify-report-<arch><flavor>-<variant>` artifact.
It never fails the build. Until a lock is committed, the step says there is none
and writes no report, so a missing report is not a clean one.

### SBOM hashes

`nvke-os manifest --lock <lock>` adds `lockSha256` to each package the lock pins
by digest, when the installed version is the locked one. A drifted package gets
none, so the SBOM never names the digest of a deb that is not installed. When CI
has a lock, `finish-image-sbom.py` copies those digests into the CycloneDX SBOM as
the component property `nvke:lock-sha256` and records `nvke:lock-sha256-coverage`.
It is a property and not a CycloneDX `hash` on purpose: the lock names the deb apt
chose, and dpkg's status cannot confirm that the installed bytes are that deb.
A package built from the commit has no digest in the committed lock, so it gets
none.

## Container tests

The container tier runs the real tools, reprepro, gpg and dpkg-deb among them,
in Ubuntu containers of the host's architecture, so a test proves what the
tools do rather than what a fake does. The
[apt repository engine decision](docs/adrs/20261208-apt-repository-engine.md)
records why the engine is reprepro and gpg, and that its adapter is proven
only here.

Today the tier proves:

- **The reprepro and gpg adapter** in `internal/aptrepo`, against the real
  tools in `ubuntu:24.04` and `ubuntu:26.04`: the shared rule table, which the
  in-memory fake also passes on every host; refusal of a deb with no
  `Section`, as an input error that adds nothing from that call and keeps what
  earlier calls added; `InRelease`
  and `Release.gpg` verified with `gpgv` against the exported public key, and
  failing against another key; the Release file's `Date` and the key's
  creation time taken from the clock even when `SOURCE_DATE_EPOCH` is set; and
  no `GNUPGHOME` or `gpg-agent` left after `Close`.
- **`nvke-os publish`** in `internal/publish`, the built binary against the
  real tools in `ubuntu:24.04` and `ubuntu:26.04`, with the stream locks under
  `packages/` and a fixture deb for each package they name: the JSON result
  and each component's `Packages` index hold exactly the expected packages;
  the tree's top level is `dists`, `pool` and the keyring, every directory
  0755 and every file 0644 under umask 077; the Release file's `Date` comes
  from the clock with `SOURCE_DATE_EPOCH` set; and no `GNUPGHOME` or reprepro
  directory is left. On both bases apt verifies the suite through `signed-by`
  and installs from it, and still verifies it through `Release.gpg` with
  `InRelease` removed. A tampered `InRelease`, a tampered `Release` and
  another run's key each fail `apt-get update` with a signature error, and
  apt then has nothing to install from the suite. A locked deb missing from
  `--debs` exits 11 with `NVKE-OS-E-INPUT`, naming the package, and creates
  nothing at `--out`.
- **The image build's scripts** in `internal/provisiontest`, against the real
  apt, reprepro and gpg in `ubuntu:24.04` and `ubuntu:26.04`. The tests read
  the blocks of `provision.sh` and `boot-smoke.sh` between their `BEGIN` and
  `END` marker lines when they run, so they run the code the bake runs. On a
  suite that `nvke-os publish` built from fixture debs for every locked stream
  but one, provisioning installs `nvke-agent`, whose postinst sees
  `NKE_AGENT_SKIP_START=1`, `spire-agent`, `doca-openvswitch-switch` and a
  Calico manifests package from the build-only source, then leaves no HTTP
  server, no source naming `127.0.0.1` and no `trusted=yes` source.
  `test_ubuntu_snapshot.py` passes with `NVKE_BUILD_SOURCE_URI` as
  provisioning sets it and fails, naming the agent, with it unset or empty. A
  published stream installs by name from the catalog, which `apt-cache policy`
  shows at priority 90, and the pre-kubeadm commands'
  `apt-get install -y --no-upgrade openvswitch-switch` leaves
  `doca-openvswitch-switch` as it was. boot-smoke's checks pass on what
  provisioning left and fail on another agent version, on the unpublished
  stream, on a source that skips verification, on the catalog without `signed-by`, with
  no snapshot source, and on one changed byte in the catalog's `InRelease`.
  Provisioning fails on a tree with no suite or two, and on a suite without
  `spire-agent`. `compose-image-inputs.py`, run once in `ubuntu:24.04` with
  the real `nvke-os`, writes an archive whose top level is `debs` and the
  seven provisioning files, and apt verifies its suite and simulates
  installing `nvke-agent` and a stream from it.
- **The harness's own contracts** in `internal/containertest`: containers of
  the host's architecture with loopback as their only network, removed when
  the test ends; copying files and trees in and out; serving a directory over
  HTTP; fixture debs; and tool images that keep no apt source, package list or
  CA bundle, built once across concurrent test processes.

### Turn it on

`NVKE_OS_CONTAINER_RUNTIME` is the tier's only switch. There are no build
tags.

| `NVKE_OS_CONTAINER_RUNTIME` | Container tests |
|---|---|
| unset or empty | Skip. |
| `podman` or `docker` | Run against that runtime. |
| any other value | Fail. |

A runtime that is not on `PATH`, or whose `info` fails or does not finish
within 60 seconds, fails the tests too: an unusable runtime never skips them.

From the repository root:

```bash
podman machine start    # macOS only, when the machine is not running
NVKE_OS_CONTAINER_RUNTIME=podman gmake -C os-image test
```

With docker, set the variable to `docker`. `gmake` is GNU make
([CONTRIBUTING.md](../CONTRIBUTING.md#prerequisites)); where GNU make is
`make`, use that.

### In CI

[`.github/workflows/os-image-container-tests.yml`](../.github/workflows/os-image-container-tests.yml)
runs the tier for every push and pull request to `main` that touches
`os-image/**`, `agent/**`, `go.work`, `go.work.sum` or the workflow itself,
and on manual dispatch. On `ubuntu-24.04` for amd64 and `ubuntu-24.04-arm` for
arm64, since the harness starts containers of the host's architecture only, it
runs:

```bash
NVKE_OS_CONTAINER_RUNTIME=docker make -C os-image test GO_TEST_FLAGS=-timeout=20m
```

The job is advisory: it is not a branch-protection context, and
`merge-gate.yml` does not call it. Its absence is not a pass, so on a pull
request that touches those paths, check that `Test on amd64` and
`Test on arm64` are present, not only green.

### Network

The tier uses the network only to make its images:

- It pulls `docker.io/library/ubuntu:24.04` and
  `docker.io/library/ubuntu:26.04` for `linux/<host architecture>` when the
  runtime does not have them.
- It builds one tool image per base, installing reprepro, gnupg, python3 and
  python3-apt from the Ubuntu snapshot pinned by the defaults of
  `ubuntu_snapshot` and `ubuntu_snapshot_base_url` in `packer/variables.pkr.hcl`
  ([docs/ubuntu-snapshot.md](docs/ubuntu-snapshot.md)). `UBUNTU_SNAPSHOT` and
  `UBUNTU_SNAPSHOT_BASE_URL` do not change it. apt checks the snapshot with
  the base's own Ubuntu archive keyring. For that build only, apt gets the
  host's CA bundle: `SSL_CERT_FILE` when it is set, otherwise the first of
  `/etc/ssl/certs/ca-certificates.crt`, `/etc/pki/tls/certs/ca-bundle.crt`,
  `/etc/ssl/cert.pem` and `/etc/ssl/ca-bundle.pem` that exists. The build
  removes the bundle, the snapshot source and the package lists before it
  commits the image.

Every test container runs with `--network none`.

### Caches

Tool images are tagged `localhost/nvke-os-test-tools:<hash>`, where the hash
covers the base, the snapshot, the packages, the architecture and the build
recipe. Later runs reuse them, and nothing prunes them, so a new snapshot pin
builds new images beside the old ones. To remove them all:

```bash
podman images --format '{{.Repository}}:{{.Tag}}' localhost/nvke-os-test-tools | xargs -r podman rmi
```

A run also leaves the Linux binaries it built for the containers in
`nvke-os-containertest-*` directories, and empty `nvke-os-test-lock-*.lock`
files, under `$TMPDIR` (else `/tmp`).

`go test` caches a passing result. The cache key covers the test's own code,
the environment variables it reads, and the size and modification time of the
files it reads. It does not cover the runtime or its images, or the `nvke-os`
binary that the publish tests build and run in the containers: `go test` does
not see what that build read, such as `internal/oscli`. So a second run reports
`(cached)` and starts no container when nothing changed, and also when only
code reached through `cmd/nvke-os` changed. In CI every checkout gives the
files the tests read a new modification time, so the tier always runs there.
To force a rerun, as after an edit to `internal/oscli`:

```bash
NVKE_OS_CONTAINER_RUNTIME=podman GO_TEST_FLAGS=-count=1 gmake -C os-image test
```
