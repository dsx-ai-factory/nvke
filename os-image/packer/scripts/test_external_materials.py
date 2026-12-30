# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Tests for the source-owned external-runner material adapters."""

import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tarfile
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch


SCRIPTS = Path(__file__).resolve().parent
EPOCH = 1787932620
VERSION = "v1.2.3-4-gabcdef0"
AGENT = "nvke-agent.deb"
# (binding, member file name, Package) of each bound fixture deb.
BOUND_DEBS = (
    ("kubeadm-distro", "kubeadm-distro.deb", "kubeadm"),
    ("ovn", "ovn.deb", "ovn-kubernetes"),
    ("spire-agent", "spire-agent_1.0_all.deb", "spire-agent"),
    ("doca-ovs", "doca-openvswitch-switch_1.0_all.deb", "doca-openvswitch-switch"),
    ("nvke-node-sysconfig", "nvke-node-sysconfig_1.0_all.deb", "nvke-node-sysconfig"),
    ("nvke-node-boot", "nvke-node-boot_1.0_all.deb", "nvke-node-boot"),
    ("nvke-node-identity", "nvke-node-identity_1.0_all.deb", "nvke-node-identity"),
)
# The debs provision.sh installs by Package, which the composer requires
# exactly one of.
INSTALLED_BY_NAME = ("doca-openvswitch-switch", "nvke-node-sysconfig", "nvke-node-boot", "nvke-node-identity")
SOURCE_FILES = (
    ("99-disable-network-config.cfg", 0o644),
    ("00-dhcp-all.yaml", 0o644),
)

# Answers `--field <deb> <field>...` from the fixture's bytes, one
# "Field: value" line per field the deb holds, as dpkg-deb does for two fields.
STUB_DPKG_DEB = """
import sys
text = open(sys.argv[2], encoding="utf-8", errors="replace").read()
fields = dict(line.split(": ", 1) for line in text.splitlines() if ": " in line)
for name in sys.argv[3:]:
    if name in fields:
        print(f"{name}: {fields[name]}")
"""

# Records its argv and the --debs listing in publish.json beside the stub
# directory, refuses two debs with the same Package and Architecture as publish
# does, and otherwise writes a tree holding only a keyring, fresh each run.
STUB_NVKE_OS = """
import json, os, pathlib, sys
args = [arg for arg in sys.argv[2:] if arg != "--without-calico"]
options = dict(zip(args[::2], args[1::2]))
debs = sorted(pathlib.Path(options["--debs"]).iterdir())
record = pathlib.Path(__file__).parent.parent / "publish.json"
record.write_text(json.dumps({"argv": sys.argv[1:], "debs": {path.name: path.read_bytes().hex() for path in debs}}))
seen = {}
for path in debs:
    text = path.read_text(encoding="utf-8", errors="replace")
    fields = dict(line.split(": ", 1) for line in text.splitlines() if ": " in line)
    if "--without-calico" in sys.argv and fields.get("Package", "").startswith(("nvke-cni-calico-", "nke-cni-calico-")):
        print("nvke-os: [NVKE-OS-E-INPUT] Calico excluded: " + fields["Package"], file=sys.stderr)
        sys.exit(11)
    key = (fields.get("Package"), fields.get("Architecture"))
    if key in seen:
        print(f"nvke-os: [NVKE-OS-E-INPUT] publish cannot use its input: {seen[key]} and {path.name} "
              f"are both {key[0]} for {key[1]}", file=sys.stderr)
        sys.exit(11)
    seen[key] = path.name
out = pathlib.Path(options["--out"])
out.mkdir()
keyring = out / "nvke-archive-keyring.gpg"
keyring.write_bytes(os.urandom(32))
keyring.chmod(0o644)
"""


def write_executable(path: Path, content: str) -> None:
    path.write_text(content, encoding="utf-8")
    path.chmod(0o755)


def control(package: str, architecture: str = "all") -> bytes:
    """Return fixture deb bytes, which the stubs read Package and Architecture from."""
    return f"Package: {package}\nArchitecture: {architecture}\n".encode()


def write_package_archive(path: Path, *members: tuple[str, bytes]) -> None:
    with tarfile.open(path, "w") as archive:
        for name, payload in members:
            member = tarfile.TarInfo(name)
            member.mode = 0o644
            member.size = len(payload)
            archive.addfile(member, io.BytesIO(payload))


def load_composer():
    spec = importlib.util.spec_from_file_location("compose_image_inputs", SCRIPTS / "compose-image-inputs.py")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def archive_shape(path: Path) -> list[tuple]:
    """Return each member's name, type, mode, ownership and mtime, in order, and
    its bytes outside debs/, whose fresh key makes them differ per run."""
    with tarfile.open(path) as archive:
        return [
            (member.name, member.type, member.mode, member.uid, member.gid, member.uname, member.gname, member.mtime,
             archive.extractfile(member).read() if member.isfile() and not member.name.startswith("debs/") else None)
            for member in archive.getmembers()
        ]


def require_real_tools(test, *tools):
    missing = [tool for tool in tools if shutil.which(tool) is None]
    if not missing:
        return
    message = f"real test tools are required: {', '.join(missing)}"
    if os.environ.get("NKE_REQUIRE_REAL_TOOLS") == "1":
        test.fail(message)
    test.skipTest(message)


class ComposeImageInputsTest(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.root = Path(self.temporary.name)
        self.materials = self.root / "materials"
        self.source_files = self.root / "source-files"
        self.tools = self.root / "tools"
        self.record = self.root / "publish.json"
        for directory in (self.materials, self.source_files, self.tools):
            directory.mkdir()
        (self.materials / "agent").write_bytes(control("nvke-agent"))
        for binding, name, package in BOUND_DEBS:
            write_package_archive(self.materials / binding, (name, control(package)))
        for name, _ in SOURCE_FILES:
            shutil.copyfile(SCRIPTS.parent.parent / "files" / name, self.source_files / name)
        write_executable(self.tools / "dpkg-deb", f"#!{sys.executable}{STUB_DPKG_DEB}")
        write_executable(self.tools / "nvke-os", f"#!{sys.executable}{STUB_NVKE_OS}")
        for tool in ("reprepro", "gpg"):
            write_executable(self.tools / tool, "#!/bin/sh\nexit 0\n")

    def tearDown(self):
        self.temporary.cleanup()

    def run_compose(self, output: Path, umask: int = -1, architecture: str = "amd64", version: str | None = VERSION,
                    datasource: Path | None = None):
        arguments = [
            sys.executable,
            str(SCRIPTS / "compose-image-inputs.py"),
            "--architecture", architecture,
            "--materials-dir", str(self.materials),
            "--source-files-dir", str(self.source_files),
            "--output", str(output),
            "--source-date-epoch", str(EPOCH),
        ]
        if datasource is not None:
            arguments += ["--cloud-init-datasource-file", str(datasource)]
        if version is not None:
            arguments += ["--version", version]
        # Only the stubs, so a real tool on the host never masks a missing one.
        environment = os.environ.copy()
        environment["PATH"] = str(self.tools)
        return subprocess.run(arguments, env=environment, check=False, capture_output=True, text=True, umask=umask)

    def arguments(self, output: Path) -> SimpleNamespace:
        return SimpleNamespace(architecture="amd64", materials_dir=self.materials, source_files_dir=self.source_files,
                               cloud_init_datasource_file=None,
                               output=output, source_date_epoch=EPOCH, version=VERSION)

    def assert_published(self, output: Path, agent: bytes, architecture: str = "amd64") -> None:
        """Check the archive's members and what publish received for it."""
        with tarfile.open(output) as archive:
            names = {member.name for member in archive.getmembers()}
        self.assertEqual(names, {".", "debs", "debs/nvke-archive-keyring.gpg", *(name for name, _ in SOURCE_FILES)})
        record = json.loads(self.record.read_text())
        argv = record["argv"]
        self.assertEqual(argv[-1], "--without-calico")
        options = dict(zip(argv[1:-1:2], argv[2:-1:2]))
        self.assertEqual(argv[0], "publish")
        # Five valued flags and the Calico exclusion; no stream overrides.
        self.assertEqual(len(argv), 12, argv)
        self.assertEqual(set(options), {"--debs", "--out", "--version", "--arch", "--packages-dir"})
        self.assertEqual(options["--version"], VERSION)
        self.assertEqual(options["--arch"], architecture)
        self.assertEqual(options["--packages-dir"], str(SCRIPTS.parents[1] / "packages"))
        out = Path(options["--out"]).relative_to(output.parent.absolute())
        self.assertTrue(out.parts[0].startswith(".image-inputs."), out)
        self.assertEqual(out.name, "debs")
        self.assertEqual(record["debs"], {AGENT: agent.hex(), **{name: control(package).hex() for _, name, package in BOUND_DEBS}})

    def test_two_composes_match_outside_the_signed_repository(self):
        # Two composes of the same inputs match in every member's name, type,
        # mode, ownership and mtime, and in every file's bytes outside debs/.
        # debs/ differs: each publish signs with a fresh key, and its Release
        # carries the clock's date (os-image/docs/adrs/20261208-apt-repository-engine.md).
        # Byte-identical output is #2612's.
        first = self.root / "first.tar"
        second = self.root / "second.tar"
        first_result = self.run_compose(first)
        self.assertEqual(first_result.returncode, 0, first_result.stderr)
        self.assert_published(first, control("nvke-agent"))
        second_result = self.run_compose(second)
        self.assertEqual(second_result.returncode, 0, second_result.stderr)
        self.assertEqual(archive_shape(first), archive_shape(second))
        with tarfile.open(first) as archive:
            members = archive.getmembers()
        self.assertEqual([member.name for member in members], [".", *sorted(member.name for member in members[1:])])
        self.assertEqual({(member.uid, member.gid, member.uname, member.gname, member.mtime) for member in members},
                         {(0, 0, "", "", EPOCH)})

    def test_stages_provisioner_files_with_source_bytes_and_modes(self):
        output = self.root / "source-files.tar"
        result = self.run_compose(output)
        self.assertEqual(result.returncode, 0, result.stderr)
        with tarfile.open(output) as archive:
            for name, mode in SOURCE_FILES:
                with self.subTest(name=name):
                    self.assertEqual(archive.getmember(name).mode, mode)
                    self.assertEqual(archive.extractfile(name).read(), (self.source_files / name).read_bytes())

    def test_optional_datasource_file(self):
        policy = self.root / "site policy.cfg"
        policy.write_text("datasource_list: [ NoCloud, Ec2 ]\n")
        output = self.root / "site.tar"
        result = self.run_compose(output, datasource=policy)
        self.assertEqual(result.returncode, 0, result.stderr)
        with tarfile.open(output) as archive:
            self.assertEqual(archive.extractfile("99-site-datasource.cfg").read(), policy.read_bytes())

    def test_directory_modes_are_independent_of_umask(self):
        outputs = [self.root / "permissive.tar", self.root / "restrictive.tar"]
        for output, umask in zip(outputs, (0o022, 0o077)):
            with self.subTest(umask=umask):
                result = self.run_compose(output, umask=umask)
                self.assertEqual(result.returncode, 0, result.stderr)
                with tarfile.open(output) as archive:
                    for member in archive.getmembers():
                        if member.isdir():
                            self.assertEqual(member.mode, 0o755)
        self.assertEqual(archive_shape(outputs[0]), archive_shape(outputs[1]))

    def test_publish_refusal_fails_without_output(self):
        write_package_archive(self.materials / "kubeadm-distro", ("duplicate-1.deb", control("duplicate")),
                              ("duplicate-2.deb", control("duplicate")))
        for existing in (False, True):
            with self.subTest(existing=existing):
                output = self.root / "refused.tar"
                if existing:
                    output.write_bytes(b"prior output")
                result = self.run_compose(output)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("[NVKE-OS-E-INPUT] publish cannot use its input: duplicate-1.deb and duplicate-2.deb",
                              result.stderr)
                self.assertIn("nvke-os publish failed with exit status 11", result.stderr)
                self.assertNotIn("Traceback", result.stderr)
                if existing:
                    self.assertEqual(output.read_bytes(), b"prior output")
                else:
                    self.assertFalse(output.exists())
                self.assertFalse(list(self.root.glob(".image-inputs.*")))

    def test_surplus_calico_is_never_opened(self):
        # Any attempt to validate or stage these surplus inputs would fail.
        surplus = self.materials / "calico"
        for kind in ("invalid", "fifo", "symlink"):
            with self.subTest(kind=kind):
                if kind == "invalid":
                    surplus.write_bytes(b"not an archive")
                elif kind == "fifo":
                    os.mkfifo(surplus)
                else:
                    surplus.symlink_to(self.materials / "absent")
                output = self.root / "surplus.tar"
                result = self.run_compose(output)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assert_published(output, control("nvke-agent"))
                surplus.unlink()

    def test_calico_in_consumed_binding_reaches_publish_and_is_rejected(self):
        for package in ("nvke-cni-calico-images-3.30.1", "nvke-cni-calico-manifests-3.30.1",
                        "nke-cni-calico-images-3.30.1", "nke-cni-calico-manifests-3.30.1"):
            with self.subTest(package=package):
                write_package_archive(self.materials / "ovn", ("innocent.deb", control(package)))
                output = self.root / "injected.tar"
                result = self.run_compose(output)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("Calico excluded: " + package, result.stderr)
                record = json.loads(self.record.read_text())
                self.assertIn("--without-calico", record["argv"])
                self.assertEqual(record["debs"]["innocent.deb"], control(package).hex())
                self.assertFalse(output.exists())

    def test_rejects_duplicate_package_names(self):
        for name in ("kubeadm-distro.deb", AGENT):
            with self.subTest(name=name):
                write_package_archive(self.materials / "ovn", (name, control("ovn-kubernetes")))
                result = self.run_compose(self.root / "duplicate.tar")
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(f"duplicate Debian package filename {name!r}", result.stderr)

    def test_rejects_archive_links(self):
        with tarfile.open(self.materials / "ovn", "w") as archive:
            member = tarfile.TarInfo("ovn.deb")
            member.type = tarfile.SYMTYPE
            member.linkname = "/etc/passwd"
            archive.addfile(member)
        result = self.run_compose(self.root / "unsafe.tar")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("unsafe or unexpected member", result.stderr)

    def test_rejects_oversized_member_before_reading_payload(self):
        with (self.materials / "ovn").open("wb") as archive:
            member = tarfile.TarInfo("large.deb")
            member.size = (1 << 30) + 1
            archive.write(member.tobuf())
        output = self.root / "oversized.tar"
        result = self.run_compose(output)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("per-package size budget", result.stderr)
        self.assertFalse(output.exists())

    def test_streaming_stage_checks_all_budgets(self):
        module = load_composer()
        for limit, value, total, expected in (
            ("MAX_ARCHIVE_MEMBERS", 0, 0, "member budget"),
            ("MAX_ARCHIVE_BYTES", 100, 0, "raw archive byte budget"),
            ("MAX_PACKAGES", 0, 0, "package count budget"),
            ("MAX_TOTAL_PACKAGE_BYTES", 1, 0, "total package byte budget"),
        ):
            with self.subTest(limit=limit):
                previous = getattr(module, limit)
                setattr(module, limit, value)
                stage = self.root / limit
                stage.mkdir()
                try:
                    with self.assertRaisesRegex(SystemExit, expected):
                        module.stage_archive_debs(self.materials / "kubeadm-distro", stage, set(), total)
                    self.assertEqual(list(stage.iterdir()), [])
                finally:
                    setattr(module, limit, previous)

    def test_component_archives_get_the_whole_package_budget_beside_the_agent(self):
        # The README allows MAX_PACKAGES component debs plus the standalone agent.
        module = load_composer()
        stage = self.root / "budget-stage"
        stage.mkdir()
        names = {AGENT}
        with patch.object(module, "MAX_PACKAGES", 1):
            module.stage_archive_debs(self.materials / "kubeadm-distro", stage, names, 0)
        self.assertEqual(names, {AGENT, "kubeadm-distro.deb"})
        with patch.object(module, "MAX_PACKAGES", 1), self.assertRaisesRegex(SystemExit, "package count budget"):
            module.stage_archive_debs(self.materials / "ovn", stage, names, 0)

    def test_agent_and_combined_byte_budgets_preserve_output(self):
        module = load_composer()
        agent = self.materials / "agent"
        payload = agent.read_bytes()
        archive_bytes = 0
        for binding in module.ARCHIVE_BINDINGS:
            with tarfile.open(self.materials / binding) as archive:
                archive_bytes += sum(member.size for member in archive)
        for name, agent_payload, package_limit, total_limit, expected in (
            ("empty agent", b"", 1024, 1024, "agent package is empty"),
            ("oversized agent", payload, len(payload) - 1, 1024, "agent package exceeds its size budget"),
            ("agent exceeds total", payload, 1024, len(payload) - 1, "total package byte budget"),
            ("combined total", payload, 1024, archive_bytes, "total package byte budget"),
        ):
            for existing in (False, True):
                with self.subTest(name=name, existing=existing):
                    agent.write_bytes(agent_payload)
                    output = self.root / "budget.tar"
                    if existing:
                        output.write_bytes(b"prior output")
                    with patch.object(module, "parse_args", return_value=self.arguments(output)), \
                            patch.dict(os.environ, {"PATH": str(self.tools)}), \
                            patch.object(module, "MAX_PACKAGE_BYTES", package_limit), \
                            patch.object(module, "MAX_TOTAL_PACKAGE_BYTES", total_limit):
                        with self.assertRaisesRegex(SystemExit, expected):
                            module.main()
                    if existing:
                        self.assertEqual(output.read_bytes(), b"prior output")
                        output.unlink()
                    else:
                        self.assertFalse(output.exists())
                    self.assertFalse(list(self.root.glob(".image-inputs.*")))

    def test_agent_copy_budget_uses_actual_bytes_after_size_check(self):
        module = load_composer()
        agent = self.materials / "agent"
        initial = control("nvke-agent")
        grown = initial + b"Version: 2\n"
        # Still nvke-agent for all, one byte shorter.
        shrunk = initial.rstrip(b"\n")
        archive_bytes = 0
        for binding in module.ARCHIVE_BINDINGS:
            with tarfile.open(self.materials / binding) as archive:
                archive_bytes += sum(member.size for member in archive)
        for name, changed, package_limit, total_limit, expected in (
            ("grows past package limit", grown, len(initial), 1024, "byte budget"),
            ("grows past total limit", grown, 1024, len(initial), "byte budget"),
            ("grows past combined limit", initial + b"\n", 1024, len(initial) + archive_bytes, "total package byte budget"),
            ("shrinks to empty", b"", 1024, 1024, "agent package is empty"),
            ("shrinks within combined limit", shrunk, 1024, len(shrunk) + archive_bytes, None),
            ("grows within limits", grown, 1024, 1024, None),
        ):
            with self.subTest(name=name):
                agent.write_bytes(initial)
                output = self.root / "changed-agent.tar"
                output.write_bytes(b"prior output")
                original_install = module.install_file

                def install_after_change(source, destination, mode, **options):
                    if source == agent:
                        agent.write_bytes(changed)
                    return original_install(source, destination, mode, **options)

                with patch.object(module, "parse_args", return_value=self.arguments(output)), \
                        patch.dict(os.environ, {"PATH": str(self.tools)}), \
                        patch.object(module, "MAX_PACKAGE_BYTES", package_limit), \
                        patch.object(module, "MAX_TOTAL_PACKAGE_BYTES", total_limit), \
                        patch.object(module, "install_file", side_effect=install_after_change):
                    if expected is not None:
                        with self.assertRaisesRegex(SystemExit, expected):
                            module.main()
                        self.assertEqual(output.read_bytes(), b"prior output")
                    else:
                        module.main()
                        self.assert_published(output, changed)
                self.assertFalse(list(self.root.glob(".image-inputs.*")))

    def test_install_file_bounds_each_chunk(self):
        module = load_composer()
        source = self.root / "large-agent"
        source.write_bytes(b"a" * (2 << 20))
        destination = self.root / "bounded-agent"
        with self.assertRaisesRegex(SystemExit, "byte budget"):
            module.install_file(source, destination, 0o644, max_bytes=(1 << 20) + 1)
        self.assertEqual(destination.stat().st_size, 1 << 20)

    def test_rejects_damaged_archive_endings(self):
        path = self.materials / "ovn"
        original = path.read_bytes()
        for name, payload in (
            ("corrupt second header", original[:1024] + b"invalid" + bytes(505) + bytes(1024)),
            ("member-boundary truncation", original[:1024]),
            ("garbage tail", original + b"garbage"),
            ("one end marker", original[:1536]),
        ):
            with self.subTest(name=name):
                path.write_bytes(payload)
                output = self.root / "corrupt.tar"
                output.write_bytes(b"prior output")
                result = self.run_compose(output)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("package archive", result.stderr)
                self.assertEqual(output.read_bytes(), b"prior output")

    def test_rejects_root_directory_with_payload(self):
        with tarfile.open(self.materials / "ovn", "w") as archive:
            first = tarfile.TarInfo("first.deb")
            first.size = 1
            archive.addfile(first, io.BytesIO(b"x"))
            root = tarfile.TarInfo(".")
            root.type = tarfile.DIRTYPE
            root.size = 512
            archive.addfile(root, io.BytesIO(b"x" * 512))
            last = tarfile.TarInfo("last.deb")
            last.size = 1
            archive.addfile(last, io.BytesIO(b"x"))
        result = self.run_compose(self.root / "root-directory.tar")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("root directory must have zero size", result.stderr)

    def test_archive_snapshot_survives_in_place_source_mutation(self):
        module = load_composer()
        path = self.materials / "ovn"
        with tarfile.open(path, "w") as archive:
            for name in ("first.deb", "last.deb"):
                member = tarfile.TarInfo(name)
                member.size = 1
                archive.addfile(member, io.BytesIO(b"x"))
        original_validation = module.validate_archive_framing

        def mutate_after_validation(content, original_path):
            original_validation(content, original_path)
            with original_path.open("r+b") as writable:
                writable.seek(1024)
                writable.write(b"invalid" + bytes(505) + bytes(1024))
                writable.truncate()

        stage = self.root / "snapshot-stage"
        stage.mkdir()
        names = set()
        with patch.object(module, "validate_archive_framing", side_effect=mutate_after_validation):
            total = module.stage_archive_debs(path, stage, names, 0)
        self.assertEqual(total, 2)
        self.assertEqual(names, {"first.deb", "last.deb"})
        self.assertEqual({entry.name for entry in stage.iterdir()}, names)

    def test_rejects_unsupported_members_and_names(self):
        for name, kind, size in (
            ("nested/ovn.deb", tarfile.REGTYPE, 1),
            ("ovn.deb", tarfile.LNKTYPE, 0),
            ("ovn.deb", tarfile.REGTYPE, 0),
            (".deb", tarfile.REGTYPE, 1),
            ("-rf .deb", tarfile.REGTYPE, 1),
            ("x\nPackage: evil\n.deb", tarfile.REGTYPE, 1),
            ("pax", tarfile.XHDTYPE, 200 << 20),
            ("longname", tarfile.GNUTYPE_LONGNAME, 200 << 20),
            ("sparse.deb", tarfile.GNUTYPE_SPARSE, 1),
        ):
            with self.subTest(name=name, kind=kind):
                member = tarfile.TarInfo(name)
                member.type = kind
                member.size = size
                with (self.materials / "ovn").open("wb") as archive:
                    archive.write(member.tobuf())
                    if size < 512:
                        archive.write(b"x" * size + bytes((-size) % 512) + bytes(1024))
                result = self.run_compose(self.root / "bad-member.tar")
                self.assertNotEqual(result.returncode, 0)
                expected = "is empty" if size == 0 and kind == tarfile.REGTYPE else "unsafe or unexpected member"
                self.assertIn(expected, result.stderr)

    def test_rejects_gzip_archive(self):
        import gzip
        path = self.materials / "ovn"
        path.write_bytes(gzip.compress(path.read_bytes()))
        result = self.run_compose(self.root / "gzip.tar")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("must be an uncompressed tar archive", result.stderr)

    def test_checks_package_architecture(self):
        # The bound deb's file name says all whatever its Architecture.
        for material, file, package in (("agent", AGENT, "nvke-agent"), ("ovn", "ovn_1.0_all.deb", "ovn-kubernetes")):
            for target in ("amd64", "arm64"):
                for architecture in ("amd64", "all", "arm64"):
                    with self.subTest(deb=file, target=target, architecture=architecture):
                        payload = control(package, architecture)
                        if material == "agent":
                            (self.materials / "agent").write_bytes(payload)
                        else:
                            write_package_archive(self.materials / "ovn", (file, payload))
                        output = self.root / "architecture.tar"
                        result = self.run_compose(output, architecture=target)
                        if architecture in (target, "all"):
                            self.assertEqual(result.returncode, 0, result.stderr)
                        else:
                            self.assertNotEqual(result.returncode, 0)
                            self.assertIn(f"package '{package}' in {file} has architecture '{architecture}', "
                                          f"expected '{target}' or 'all'", result.stderr)
            (self.materials / "agent").write_bytes(control("nvke-agent"))
            write_package_archive(self.materials / "ovn", ("ovn.deb", control("ovn-kubernetes")))

    def test_checks_agent_package(self):
        # provision.sh installs the agent by name, so any other Package fails before publish.
        for package in ("nke-agent", "nvke-agent-dbg"):
            with self.subTest(package=package):
                (self.materials / "agent").write_bytes(control(package))
                output = self.root / "agent.tar"
                result = self.run_compose(output)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(f"agent package has Package '{package}', expected 'nvke-agent'", result.stderr)
                self.assertFalse(output.exists())
                self.assertFalse(self.record.exists())

    def test_checks_cardinality_by_package(self):
        spire_binding = "the spire-agent binding must hold exactly one deb whose Package is spire-agent, found:"
        spire_inputs = "image inputs must hold exactly one deb whose Package is spire-agent, found:"
        by_name_cases = []
        for binding, file, package in BOUND_DEBS:
            if package not in INSTALLED_BY_NAME:
                continue
            one = f"image inputs must hold exactly one deb whose Package is {package}, found:"
            by_name_cases += [
                (f"no {package}", binding, (("other.deb", "other"),), f"{one} none"),
                (f"two {package}", binding, (("a_1_all.deb", package), ("a_2_all.deb", package)),
                 f"{one} {package} in a_1_all.deb, {package} in a_2_all.deb"),
                (f"{package} file name, other Package", binding, ((file, f"{package}-other"),), f"{one} none"),
                (f"{package} Package, other file name", binding, (("other.deb", package),), None),
            ]
        for name, binding, members, expected in (
            ("no spire-agent", "spire-agent", (("other.deb", "other"),), f"{spire_binding} none"),
            ("two spire-agent", "spire-agent",
             (("spire-agent_1_all.deb", "spire-agent"), ("spire-agent_2_all.deb", "spire-agent")),
             f"{spire_binding} spire-agent in spire-agent_1_all.deb, spire-agent in spire-agent_2_all.deb"),
            ("spire-agent file name, other Package", "spire-agent",
             (("spire-agent_1.0_all.deb", "spire-server"),), f"{spire_binding} none"),
            ("spire-agent Package, other file name", "spire-agent", (("spire.deb", "spire-agent"),), None),
            ("spire-agent Package in another binding", "ovn",
             (("ovn.deb", "ovn-kubernetes"), ("extra.deb", "spire-agent")),
             f"{spire_inputs} spire-agent in extra.deb, spire-agent in spire-agent_1.0_all.deb"),
            ("spire-agent file name in another binding", "ovn",
             (("spire-agent_2.0_all.deb", "ovn-kubernetes"),), None),
            *by_name_cases,
        ):
            with self.subTest(name=name):
                original = (self.materials / binding).read_bytes()
                write_package_archive(self.materials / binding,
                                      *((file, control(package)) for file, package in members))
                result = self.run_compose(self.root / "cardinality.tar")
                (self.materials / binding).write_bytes(original)
                if expected is None:
                    self.assertEqual(result.returncode, 0, result.stderr)
                else:
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn(expected, result.stderr)

    def test_missing_files_and_unsafe_outputs(self):
        for relative in ("materials/ovn", "materials/agent", "materials/nvke-node-sysconfig", "materials/nvke-node-boot",
                         "materials/nvke-node-identity", *(f"source-files/{name}" for name, _ in SOURCE_FILES)):
            with self.subTest(relative=relative):
                path = self.root / relative
                saved = path.read_bytes()
                path.unlink()
                result = self.run_compose(self.root / "missing.tar")
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("cannot", result.stderr)
                path.write_bytes(saved)
        for kind in ("directory", "symlink"):
            with self.subTest(kind=kind):
                output = self.root / kind
                if kind == "directory":
                    output.mkdir()
                else:
                    output.symlink_to(self.materials / "agent")
                result = self.run_compose(output)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("refusing unsafe output", result.stderr)

    def test_requires_version(self):
        for version, status, expected in (
            (None, 2, "the following arguments are required: --version"),
            ("", 1, "--version must not be empty"),
        ):
            with self.subTest(version=version):
                output = self.root / "version.tar"
                result = self.run_compose(output, version=version)
                self.assertEqual(result.returncode, status, result.stderr)
                self.assertIn(expected, result.stderr)
                self.assertFalse(output.exists())

    def test_requires_each_tool(self):
        for tool, source in (
            ("nvke-os", "build it from os-image/cmd/nvke-os with CGO_ENABLED=0"),
            ("reprepro", "apt install reprepro"),
            ("gpg", "apt install gnupg"),
            ("dpkg-deb", "apt install dpkg-dev"),
        ):
            with self.subTest(tool=tool):
                hidden = self.root / f"hidden-{tool}"
                (self.tools / tool).rename(hidden)
                output = self.root / "preflight.tar"
                result = self.run_compose(output)
                hidden.rename(self.tools / tool)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(f"{tool} is required ({source})", result.stderr)
                self.assertFalse(output.exists())

    def test_non_utf8_package_metadata_fails_without_traceback(self):
        for status in (0, 7):
            with self.subTest(status=status):
                write_executable(self.tools / "dpkg-deb",
                    f"#!/bin/sh\nprintf '\\377\\376'\nprintf '\\377\\376' >&2\nexit {status}\n")
                result = self.run_compose(self.root / "invalid-metadata.tar")
                self.assertNotEqual(result.returncode, 0)
                self.assertNotIn("Traceback", result.stderr)
                self.assertIn(f"cannot read the Package and Architecture of {AGENT}", result.stderr)

    def test_missing_real_tools_skip_locally_and_fail_when_required(self):
        for required in ("0", "1"):
            with self.subTest(required=required), \
                    patch.dict(os.environ, {"NKE_REQUIRE_REAL_TOOLS": required}), \
                    patch.object(shutil, "which", return_value=None):
                expected = self.failureException if required == "1" else unittest.SkipTest
                with self.assertRaisesRegex(expected, "real test tools are required: dpkg-deb"):
                    require_real_tools(self, "dpkg-deb")

    def test_regular_descriptor_rejects_swapped_symlink_and_fifo(self):
        module = load_composer()
        for kind in ("symlink", "fifo"):
            with self.subTest(kind=kind):
                source = self.root / kind
                if kind == "symlink":
                    source.symlink_to(self.materials / "agent")
                else:
                    os.mkfifo(source)
                with self.assertRaises(SystemExit):
                    module.install_file(source, self.root / f"{kind}-output", 0o644)


class PatchInstallerISOTest(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.root = Path(self.temporary.name)
        self.tools = self.root / "tools"
        self.tools.mkdir()
        self.source = self.root / "source.iso"
        self.source.write_bytes(b"source-iso\n")
        write_executable(
            self.tools / "7z",
            """#!/bin/sh
set -eu
for argument in "$@"; do
  case "$argument" in -o*) output=${argument#-o};; esac
done
mkdir -p "$output"
printf 'set timeout=30\nmenuentry fixture {}\n' >"$output/grub.cfg"
""",
        )
        write_executable(
            self.tools / "xorriso",
            """#!/bin/sh
set -eu
while [ "$#" -gt 0 ]; do
  case "$1" in
    -indev) input=$2; shift 2;;
    -outdev) output=$2; shift 2;;
    -update) patched=$2; shift 3;;
    *) shift;;
  esac
done
cp "$input" "$output"
cat "$patched" >>"$output"
""",
        )

    def tearDown(self):
        self.temporary.cleanup()

    def run_patch(self, source: Path, output: Path):
        environment = os.environ.copy()
        environment["PATH"] = f"{self.tools}:{environment['PATH']}"
        return subprocess.run(
            [str(SCRIPTS / "patch-installer-iso.sh"), str(source), str(output)],
            env=environment,
            cwd=self.root,
            check=False,
            capture_output=True,
            text=True,
        )

    def test_patches_caller_supplied_iso(self):
        output = self.root / "output" / "installer.iso"
        result = self.run_patch(self.source, output)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(output.read_bytes(), b"source-iso\nset timeout=300\nmenuentry fixture {}\n")

    def test_make_iso_preparation_delegates_with_isolated_python_override(self):
        calls = self.root / "python-calls"
        python = self.tools / "selected-python"
        write_executable(python, f"#!/bin/sh\nprintf '%s\\n' \"$*\" >> '{calls}'\nexec '{sys.executable}' \"$@\"\n")
        write_executable(self.tools / "python3", "#!/bin/sh\nexit 99\n")
        (self.root / "shutil.py").write_text("raise RuntimeError('shadowed stdlib')\n", encoding="utf-8")
        digest = hashlib.sha256(self.source.read_bytes()).hexdigest()
        write_executable(self.tools / "curl", f"#!/bin/sh\nprintf '{digest}  source.iso\\n'\n")
        environment = os.environ.copy()
        environment.update({"PATH": f"{self.tools}:{environment['PATH']}", "PYTHON": str(python),
                            "PYTHONPATH": str(self.root), "ISO_URL": "https://example.invalid/source.iso",
                            "ISO_CHECKSUM": "file:https://example.invalid/SHA256SUMS", "OUT_DIR": str(self.root)})
        result = subprocess.run([str(SCRIPTS / "prepare-installer-iso.sh")], env=environment,
                                cwd=self.root, capture_output=True, text=True, check=False)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((self.root / "source.iso.patched.iso").read_bytes(),
                         b"source-iso\nset timeout=300\nmenuentry fixture {}\n")
        # The override ran (the file exists only if it did), in isolated mode every time.
        commands = calls.read_text().splitlines()
        self.assertTrue(all(command.startswith("-I - ") for command in commands), commands)

    def test_rejects_missing_or_multiple_grub_timeouts(self):
        for content, count in (("menuentry fixture {}\n", 0), ("set timeout=30\nset timeout=5\n", 2)):
            with self.subTest(count=count):
                write_executable(self.tools / "7z", "#!/bin/sh\n"
                    "for arg in \"$@\"; do case \"$arg\" in -o*) output=${arg#-o};; esac; done\n"
                    f"printf '{content}' >\"$output/grub.cfg\"\n")
                output = self.root / "bad-grub.iso"
                output.write_bytes(b"prior output")
                result = self.run_patch(self.source, output)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(f"expected one GRUB timeout, found {count}", result.stderr)
                self.assertEqual(output.read_bytes(), b"prior output")

    def test_rejects_unsafe_outputs(self):
        for kind in ("directory", "symlink"):
            with self.subTest(kind=kind):
                output = self.root / kind
                if kind == "directory":
                    output.mkdir()
                else:
                    output.symlink_to(self.source)
                result = self.run_patch(self.source, output)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("refusing unsafe output", result.stderr)

    def test_termination_does_not_publish_output(self):
        write_executable(self.tools / "xorriso", "#!/bin/sh\nkill -TERM \"$PPID\"\n")
        output = self.root / "terminated.iso"
        output.write_bytes(b"prior output")
        result = self.run_patch(self.source, output)
        self.assertEqual(result.returncode, 143, result.stderr)
        self.assertEqual(output.read_bytes(), b"prior output")
        self.assertFalse(list(self.root.glob(".installer.*")))

    def test_snapshot_is_shared_and_directory_swap_is_rejected(self):
        output = self.root / "swap.iso"
        write_executable(self.tools / "xorriso", "#!/bin/sh\nset -eu\n"
            "while [ \"$#\" -gt 0 ]; do case \"$1\" in -indev) input=$2; shift 2;; "
            "-outdev) output=$2; shift 2;; *) shift;; esac; done\n"
            f"printf 'changed source' > '{self.source}'\n"
            "cp \"$input\" \"$output\"\n"
            f"mkdir '{output}'\n")
        result = self.run_patch(self.source, output)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(list(output.iterdir()), [])

    def test_snapshot_survives_source_change_before_successful_publication(self):
        seven_zip_input = self.root / "seven-zip-input"
        xorriso_input = self.root / "xorriso-input"
        write_executable(self.tools / "7z", "#!/bin/sh\nset -eu\n"
            "for argument in \"$@\"; do case \"$argument\" in "
            "-o*) output=${argument#-o};; "
            f"*.iso) printf '%s' \"$argument\" > '{seven_zip_input}';; esac; done\n"
            "printf 'set timeout=30\\nmenuentry fixture {}\\n' >\"$output/grub.cfg\"\n")
        write_executable(self.tools / "xorriso", "#!/bin/sh\nset -eu\n"
            "while [ \"$#\" -gt 0 ]; do case \"$1\" in -indev) input=$2; shift 2;; "
            "-outdev) output=$2; shift 2;; *) shift;; esac; done\n"
            f"printf '%s' \"$input\" > '{xorriso_input}'\n"
            f"printf 'changed source' > '{self.source}'\n"
            "cp \"$input\" \"$output\"\n")
        output = self.root / "snapshot.iso"
        result = self.run_patch(self.source, output)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(output.read_bytes(), b"source-iso\n")
        self.assertEqual(self.source.read_bytes(), b"changed source")
        self.assertEqual(seven_zip_input.read_text(), xorriso_input.read_text())
        self.assertNotEqual(seven_zip_input.read_text(), str(self.source))

    def test_rejects_source_symlink(self):
        source_link = self.root / "source-link.iso"
        source_link.symlink_to(self.source)
        result = self.run_patch(source_link, self.root / "installer.iso")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("source is not one regular file", result.stderr)

    def test_real_iso_grub_transform(self):
        require_real_tools(self, "7z", "xorriso")
        (self.tools / "7z").unlink()
        (self.tools / "xorriso").unlink()
        source_tree = self.root / "iso-tree"
        grub = source_tree / "boot" / "grub"
        grub.mkdir(parents=True)
        (grub / "grub.cfg").write_text("set timeout=30\nmenuentry fixture {}\n", encoding="utf-8")
        (grub / "bios.img").write_bytes(bytes(2048))
        (grub / "efi.img").write_bytes(bytes(2048))
        source = self.root / "real-source.iso"
        subprocess.run(
            ["xorriso", "-as", "mkisofs", "-o", str(source),
             "-b", "boot/grub/bios.img", "-no-emul-boot", "-boot-load-size", "4",
             "-eltorito-alt-boot", "-e", "boot/grub/efi.img", "-no-emul-boot", str(source_tree)],
            check=True, capture_output=True, timeout=30,
        )
        output = self.root / "real-patched.iso"
        result = self.run_patch(source, output)
        self.assertEqual(result.returncode, 0, result.stderr)
        extracted = subprocess.run(
            ["7z", "e", "-so", str(output), "boot/grub/grub.cfg"],
            check=True, capture_output=True, timeout=30,
        ).stdout
        self.assertEqual(extracted, b"set timeout=300\nmenuentry fixture {}\n")
        catalogs = []
        for image in (source, output):
            report = subprocess.run(
                ["xorriso", "-indev", str(image), "-report_el_torito", "plain"],
                check=True, capture_output=True, text=True, timeout=30,
            ).stdout
            catalogs.append([line.split()[:-1] for line in report.splitlines() if line.startswith("El Torito boot img")])
        self.assertEqual(catalogs[0], catalogs[1])
        self.assertEqual(len(catalogs[0]), 2)


if __name__ == "__main__":
    unittest.main()
