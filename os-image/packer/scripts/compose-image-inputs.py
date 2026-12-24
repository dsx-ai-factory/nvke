#!/usr/bin/env python3
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Compose authenticated component outputs into the NVKE Packer input archive.

The archive holds the provisioner files and debs/, the signed local apt
repository that nvke-os publish builds from the agent and the bound debs.
"""

from __future__ import annotations

import argparse
from contextlib import contextmanager
import os
import pathlib
import re
import shutil
import stat
import subprocess
import tarfile
import tempfile


ARCHIVE_BINDINGS = ("calico", "kubeadm-distro", "ovn", "spire-agent", "doca-ovs", "nvke-node-sysconfig", "nvke-node-boot", "nvke-node-identity")
MAX_ARCHIVE_MEMBERS = 16384
MAX_PACKAGES = 16384
MAX_PACKAGE_BYTES = 1 << 30
MAX_TOTAL_PACKAGE_BYTES = 7 << 30
MAX_ARCHIVE_BYTES = MAX_TOTAL_PACKAGE_BYTES + MAX_ARCHIVE_MEMBERS * 1024 + tarfile.RECORDSIZE
AGENT_DEB = "nvke-agent.deb"
CALICO_MANIFESTS_PREFIX = "nvke-cni-calico-manifests-"
# The tools the composer and nvke-os publish run, and where to get each.
TOOLS = {
    "nvke-os": "build it from os-image/cmd/nvke-os with CGO_ENABLED=0",
    "reprepro": "apt install reprepro",
    "gpg": "apt install gnupg",
    "dpkg-deb": "apt install dpkg-dev",
}


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser()
    parser.add_argument("--materials-dir", type=pathlib.Path, required=True)
    parser.add_argument("--cloud-init-datasource-file", type=pathlib.Path)
    parser.add_argument("--source-files-dir", type=pathlib.Path, required=True)
    parser.add_argument("--output", type=pathlib.Path, required=True)
    parser.add_argument("--source-date-epoch", type=int, required=True)
    parser.add_argument("--architecture", choices=("amd64", "arm64"), required=True)
    parser.add_argument("--version", required=True, help="image version for nvke-os publish; the suite is nvke-<version>")
    return parser.parse_args()


def require_regular(path: pathlib.Path, label: str) -> os.stat_result:
    try:
        info = path.lstat()
    except OSError as exc:
        raise SystemExit(f"{label}: cannot inspect {path}: {exc}") from exc
    if not stat.S_ISREG(info.st_mode):
        raise SystemExit(f"{label}: {path} is not one regular file")
    return info


@contextmanager
def open_regular(path: pathlib.Path, label: str):
    """Bind reads to one descriptor, refusing symlinks and non-regular files."""
    try:
        fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    except OSError as exc:
        raise SystemExit(f"{label}: cannot open {path}: {exc}") from exc
    with os.fdopen(fd, "rb") as source:
        if not stat.S_ISREG(os.fstat(source.fileno()).st_mode):
            raise SystemExit(f"{label}: {path} is not one regular file")
        yield source


def validate_archive_framing(source, path: pathlib.Path) -> None:
    """Use stdlib header validation before tarfile's permissive iteration.

    tarfile treats a damaged subsequent header as EOF and expands PAX/GNU
    metadata before yielding a member. This package-only interface needs
    neither extension, so reject them before their payloads can be expanded.
    """
    zero = bytes(tarfile.BLOCKSIZE)
    if os.fstat(source.fileno()).st_size > MAX_ARCHIVE_BYTES:
        raise SystemExit(f"package archive {path} exceeds its raw archive byte budget")
    count = 0
    while True:
        header = source.read(tarfile.BLOCKSIZE)
        if header.startswith((b"\x1f\x8b", b"\x28\xb5\x2f\xfd")):
            raise SystemExit(f"package archive {path} must be an uncompressed tar archive")
        if header == zero:
            if source.read(tarfile.BLOCKSIZE) != zero:
                raise SystemExit(f"package archive {path} lacks two end-of-archive zero blocks")
            while chunk := source.read(1 << 20):
                if source.tell() > MAX_ARCHIVE_BYTES:
                    raise SystemExit(f"package archive {path} exceeds its raw archive byte budget")
                if any(chunk):
                    raise SystemExit(f"package archive {path} has data after end-of-archive")
            source.seek(0)
            return
        try:
            member = tarfile.TarInfo.frombuf(header, "utf-8", "strict")
        except (tarfile.HeaderError, UnicodeError) as exc:
            raise SystemExit(f"package archive {path} is invalid: {exc}") from exc
        count += 1
        if count > MAX_ARCHIVE_MEMBERS:
            raise SystemExit(f"package archive {path} exceeds its member budget")
        # isreg() also accepts GNU sparse records, which activate a separate
        # metadata parser. Only ordinary file headers belong in this contract.
        if member.type not in (tarfile.REGTYPE, tarfile.AREGTYPE) and not (member.isdir() and member.name in (".", "./")):
            raise SystemExit(f"package archive {path} has unsafe or unexpected member {member.name!r}")
        if member.isdir() and member.size != 0:
            raise SystemExit(f"package archive {path} root directory must have zero size")
        if member.size < 0 or member.size > MAX_PACKAGE_BYTES:
            raise SystemExit(f"package {member.name!r} exceeds its per-package size budget")
        padded_size = (member.size + tarfile.BLOCKSIZE - 1) // tarfile.BLOCKSIZE * tarfile.BLOCKSIZE
        # Seek over content without allocating it, but require its final byte.
        if padded_size:
            source.seek(padded_size - 1, os.SEEK_CUR)
            if not source.read(1):
                raise SystemExit(f"package archive {path} is invalid: unexpected end of data")


def stage_archive_debs(
    path: pathlib.Path, destination: pathlib.Path, names: set[str], total_bytes: int
) -> int:
    """Stream bounded regular members into a private stage, never extract paths."""
    try:
        with open_regular(path, "package archive") as source, \
                tempfile.TemporaryFile(dir=destination.parent) as snapshot:
            if os.fstat(source.fileno()).st_size > MAX_ARCHIVE_BYTES:
                raise SystemExit(f"package archive {path} exceeds its raw archive byte budget")
            copied = 0
            while chunk := source.read(1 << 20):
                copied += len(chunk)
                if copied > MAX_ARCHIVE_BYTES:
                    raise SystemExit(f"package archive {path} exceeds its raw archive byte budget")
                snapshot.write(chunk)
            snapshot.seek(0)
            # Neither path replacement nor in-place input writes can change
            # these private bytes between the two stdlib validation passes.
            validate_archive_framing(snapshot, path)
            archive = tarfile.open(fileobj=snapshot, mode="r:")
            with archive:
                return _stage_archive_debs(archive, path, destination, names, total_bytes)
    except tarfile.TarError as exc:
        raise SystemExit(f"package archive {path} is invalid: {exc}") from exc


def _stage_archive_debs(archive, path, destination, names, total_bytes):
    found = False
    for count, member in enumerate(archive, 1):
        if count > MAX_ARCHIVE_MEMBERS:
            raise SystemExit(f"package archive {path} exceeds its member budget")
        name = member.name.removeprefix("./")
        if member.isdir() and name in ("", "."):
            continue
        # This restricts transport filenames; dpkg-deb validates the package.
        if (not member.isreg() or pathlib.PurePosixPath(name).name != name
                or re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9.+~_:-]*\.deb", name) is None):
            raise SystemExit(f"package archive {path} has unsafe or unexpected member {member.name!r}")
        if name in names:
            raise SystemExit(f"duplicate Debian package filename {name!r}")
        # The standalone agent is outside the component budget.
        if len(names) - (AGENT_DEB in names) >= MAX_PACKAGES:
            raise SystemExit(f"package archive {path} exceeds its package count budget ({MAX_PACKAGES})")
        if member.size == 0:
            raise SystemExit(f"package {name!r} is empty")
        if not 0 < member.size <= MAX_PACKAGE_BYTES:
            raise SystemExit(f"package {name!r} exceeds its per-package size budget ({MAX_PACKAGE_BYTES} bytes)")
        total_bytes += member.size
        if total_bytes > MAX_TOTAL_PACKAGE_BYTES:
            raise SystemExit("image inputs exceed their total package byte budget")
        source = archive.extractfile(member)
        if source is None:
            raise SystemExit(f"package archive {path} cannot read {member.name!r}")
        target = destination / name
        with source, target.open("xb") as output:
            shutil.copyfileobj(source, output, length=1 << 20)
        target.chmod(0o644)
        names.add(name)
        found = True
    if not found:
        raise SystemExit(f"package archive {path} contains no Debian packages")
    return total_bytes


def install_file(
    source: pathlib.Path, destination: pathlib.Path, mode: int, *, max_bytes: int | None = None
) -> int:
    copied = 0
    with open_regular(source, "source file") as src, destination.open("xb") as dst:
        while chunk := src.read(1 << 20):
            if max_bytes is not None and len(chunk) > max_bytes - copied:
                raise SystemExit("source file exceeds its byte budget")
            dst.write(chunk)
            copied += len(chunk)
    destination.chmod(mode)
    return copied


def read_package(deb: pathlib.Path, architecture: str) -> str:
    """Return deb's Package, refusing an Architecture other than architecture or all."""
    result = subprocess.run(
        ["dpkg-deb", "--field", str(deb), "Package", "Architecture"],
        check=False, capture_output=True, text=True, errors="replace", timeout=30,
    )
    if result.returncode:
        raise SystemExit(f"cannot read the Package and Architecture of {deb.name}: {result.stderr.strip()}")
    fields = {}
    for line in result.stdout.splitlines():
        name, _, value = line.partition(":")
        fields[name] = value.strip()
    package, observed = fields.get("Package"), fields.get("Architecture")
    if not package or not observed:
        raise SystemExit(f"cannot read the Package and Architecture of {deb.name}")
    if observed not in (architecture, "all"):
        raise SystemExit(
            f"package {package!r} in {deb.name} has architecture {observed!r}, expected {architecture!r} or 'all'"
        )
    return package


def matching(packages: dict[str, str], names, match) -> list[str]:
    """Name each deb among names whose Package matches, by Package and file."""
    return [f"{packages[name]} in {name}" for name in sorted(names) if match(packages[name])]


def write_deterministic_archive(source: pathlib.Path, output: pathlib.Path, epoch: int) -> None:
    paths = [source, *sorted(source.rglob("*"), key=lambda path: path.relative_to(source).as_posix())]
    with tarfile.open(output, mode="w", format=tarfile.GNU_FORMAT) as archive:
        for path in paths:
            name = "." if path == source else path.relative_to(source).as_posix()
            info = archive.gettarinfo(str(path), arcname=name)
            if info.isdir():
                info.mode = 0o755
            info.uid = 0
            info.gid = 0
            info.uname = ""
            info.gname = ""
            info.mtime = epoch
            if info.isfile():
                with path.open("rb") as content:
                    archive.addfile(info, content)
            else:
                archive.addfile(info)


def main() -> None:
    args = parse_args()
    if args.source_date_epoch <= 0:
        raise SystemExit("--source-date-epoch must be a positive integer")
    if not args.version:
        raise SystemExit("--version must not be empty")
    missing = [f"{tool} is required ({hint})" for tool, hint in TOOLS.items() if shutil.which(tool) is None]
    if missing:
        raise SystemExit("\n".join(missing))

    output = args.output.absolute()
    output.parent.mkdir(mode=0o755, parents=True, exist_ok=True)
    if output.is_symlink() or (output.exists() and not output.is_file()):
        raise SystemExit(f"refusing unsafe output path {output}")

    with tempfile.TemporaryDirectory(prefix=".image-inputs.", dir=output.parent) as temporary:
        temporary_root = pathlib.Path(temporary)
        stage = temporary_root / "root"
        stage.mkdir()
        # Publish's input stays out of the stage, which becomes the archive.
        scratch = temporary_root / "debs"
        scratch.mkdir()

        agent = args.materials_dir / "agent"
        total_bytes = require_regular(agent, "agent package").st_size
        if total_bytes == 0:
            raise SystemExit("agent package is empty")
        if total_bytes > MAX_PACKAGE_BYTES:
            raise SystemExit("agent package exceeds its size budget")
        if total_bytes > MAX_TOTAL_PACKAGE_BYTES:
            raise SystemExit("image inputs exceed their total package byte budget")
        total_bytes = install_file(
            agent, scratch / AGENT_DEB, 0o644,
            max_bytes=min(MAX_PACKAGE_BYTES, MAX_TOTAL_PACKAGE_BYTES),
        )
        if total_bytes == 0:
            raise SystemExit("agent package is empty")
        # Each staged deb's Package, by file name. The checks below read these, never a file name.
        packages = {AGENT_DEB: read_package(scratch / AGENT_DEB, args.architecture)}
        # provision.sh installs the agent by this name.
        if packages[AGENT_DEB] != "nvke-agent":
            raise SystemExit(f"agent package has Package {packages[AGENT_DEB]!r}, expected 'nvke-agent'")
        for name, mode in (
            ("99-disable-network-config.cfg", 0o644),
            ("00-dhcp-all.yaml", 0o644),
        ):
            install_file(args.source_files_dir / name, stage / name, mode)

        if args.cloud_init_datasource_file is not None:
            if not install_file(args.cloud_init_datasource_file, stage / "99-site-datasource.cfg", 0o644):
                raise SystemExit("--cloud-init-datasource-file must be nonempty")

        names = {AGENT_DEB}
        for binding in ARCHIVE_BINDINGS:
            previous_names = names.copy()
            total_bytes = stage_archive_debs(args.materials_dir / binding, scratch, names, total_bytes)
            binding_names = names - previous_names
            for name in sorted(binding_names):
                packages[name] = read_package(scratch / name, args.architecture)
            if binding == "spire-agent":
                spire = matching(packages, binding_names, lambda package: package == "spire-agent")
                if len(spire) != 1:
                    raise SystemExit("the spire-agent binding must hold exactly one deb whose Package is "
                                     f"spire-agent, found: {', '.join(spire) or 'none'}")
        spire = matching(packages, packages, lambda package: package == "spire-agent")
        if len(spire) != 1:
            raise SystemExit("image inputs must hold exactly one deb whose Package is spire-agent, "
                             f"found: {', '.join(spire)}")
        # provision.sh installs each by name; two versions would make the pick apt's.
        for wanted in ("doca-openvswitch-switch", "nvke-node-sysconfig", "nvke-node-boot", "nvke-node-identity"):
            found = matching(packages, packages, lambda package, wanted=wanted: package == wanted)
            if len(found) != 1:
                raise SystemExit(f"image inputs must hold exactly one deb whose Package is {wanted}, "
                                 f"found: {', '.join(found) or 'none'}")
        # Publish needs a manifests deb per Calico stream, but only one deb of each.
        for wanted in sorted({package for package in packages.values() if package.startswith(CALICO_MANIFESTS_PREFIX)}):
            found = matching(packages, packages, lambda package, wanted=wanted: package == wanted)
            if len(found) > 1:
                raise SystemExit(f"image inputs must hold at most one deb whose Package is {wanted}, "
                                 f"found: {', '.join(found)}")

        packages_dir = pathlib.Path(__file__).resolve().parents[2] / "packages"
        # No timeout: a killed publish would leave its gpg-agent and private
        # key behind. Its stdout and stderr are the composer's.
        published = subprocess.run(
            [
                "nvke-os", "publish",
                "--debs", str(scratch),
                "--out", str(stage / "debs"),
                "--version", args.version,
                "--arch", args.architecture,
                "--packages-dir", str(packages_dir),
            ],
            check=False,
            stdin=subprocess.DEVNULL,
        )
        if published.returncode == 11:
            # The locks come from this checkout, the debs from the materials.
            raise SystemExit("nvke-os publish failed with exit status 11; if it names a locked stream with "
                             f"no deb, the locks under {packages_dir} must match the revision the materials "
                             "were built from")
        if published.returncode:
            raise SystemExit(f"nvke-os publish failed with exit status {published.returncode}")
        # The repository's pool holds these debs now.
        shutil.rmtree(scratch)

        staged_output = temporary_root / "image-inputs.tar"
        write_deterministic_archive(stage, staged_output, args.source_date_epoch)
        os.replace(staged_output, output)


if __name__ == "__main__":
    try:
        main()
    except OSError as exc:
        raise SystemExit(f"cannot compose image inputs: {exc}") from exc
    except subprocess.TimeoutExpired as exc:
        raise SystemExit(f"image input tool {exc.cmd[0]} exceeded its time limit") from exc
