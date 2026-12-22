# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Exercise provision.sh's release gate and boot-smoke.sh's blocks without touching the host."""

import os
from pathlib import Path
import re
import shlex
import shutil
import subprocess
import tempfile
import unittest


SCRIPT = Path(__file__).with_name("provision.sh")


class ProvisionSeriesGateTest(unittest.TestCase):
    def invoke(self, root, *, requested, installed, source="snapshot",
               snapshot_uri="https://snapshot.ubuntu.com/ubuntu/20261119T000000Z"):
        release_file = root / "os-release"
        release_file.write_text(f'ID=ubuntu\nVERSION_ID="{installed}"\n')
        tools = root / "tools"
        tools.mkdir()
        # The first sudo call marks the gate as passed; stop there.
        sudo = tools / "sudo"
        sudo.write_text('#!/usr/bin/env bash\necho reached-sudo >&2\nexit 97\n')
        sudo.chmod(0o755)
        env = {**os.environ, "PATH": f"{tools}{os.pathsep}{os.environ['PATH']}",
               "ROOT_FS_LABEL": "root", "UBUNTU_SERIES": requested,
               "OS_RELEASE": str(release_file)}
        # A manual run with install_from_suite exports the switch to every step.
        for name in ("INSTALL_FROM_SUITE", "LAYOUT"):
            env.pop(name, None)
        # The switch defaults on, which names a layout; set it after the pop.
        env["LAYOUT"] = "lvm"
        for name, value in (("UBUNTU_SOURCE", source), ("UBUNTU_SNAPSHOT_URI", snapshot_uri)):
            env.pop(name, None)
            if value is not None:
                env[name] = value
        return subprocess.run(["bash", str(SCRIPT)], env=env, capture_output=True, text=True, check=False)

    def test_missing_snapshot_uri_fails_before_provisioning(self):
        with tempfile.TemporaryDirectory() as tmp:
            result = self.invoke(Path(tmp), requested="26.04", installed="26.04", snapshot_uri=None)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("UBUNTU_SNAPSHOT_URI", result.stderr)
            self.assertNotIn("reached-sudo", result.stderr)

    def test_archive_build_needs_no_snapshot_uri(self):
        with tempfile.TemporaryDirectory() as tmp:
            result = self.invoke(Path(tmp), requested="26.04", installed="26.04", source="archive", snapshot_uri=None)
            self.assertEqual(result.returncode, 97, result.stderr)

    def test_missing_or_unknown_source_fails_before_provisioning(self):
        for source in (None, "live"):
            with self.subTest(source=source), tempfile.TemporaryDirectory() as tmp:
                result = self.invoke(Path(tmp), requested="26.04", installed="26.04", source=source)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("UBUNTU_SOURCE", result.stderr)
                self.assertNotIn("reached-sudo", result.stderr)

    def test_mismatched_series_fails_before_provisioning(self):
        cases = [("26.04", "24.04"), ("24.04", "26.04")]
        for requested, installed in cases:
            with self.subTest(requested=requested, installed=installed), tempfile.TemporaryDirectory() as tmp:
                result = self.invoke(Path(tmp), requested=requested, installed=installed)
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertIn(f"ubuntu_series is {requested}, but the installed system is Ubuntu {installed}",
                              result.stderr)
                self.assertNotIn("reached-sudo", result.stderr)

    def test_matching_series_proceeds(self):
        with tempfile.TemporaryDirectory() as tmp:
            result = self.invoke(Path(tmp), requested="26.04", installed="26.04")
            self.assertEqual(result.returncode, 97, result.stderr)
            self.assertIn("reached-sudo", result.stderr)


BOOT_SMOKE = SCRIPT.with_name("boot-smoke.sh")


class ProvisionSuiteSwitchTest(unittest.TestCase):
    """INSTALL_FROM_SUITE is the switch of #2211, on by default: 0 or 1, and 1 names the layout."""

    def invoke(self, root, **overrides):
        release_file = root / "os-release"
        release_file.write_text('ID=ubuntu\nVERSION_ID="26.04"\n')
        tools = root / "tools"
        tools.mkdir()
        sudo = tools / "sudo"
        sudo.write_text('#!/usr/bin/env bash\necho reached-sudo >&2\nexit 97\n')
        sudo.chmod(0o755)
        env = {k: v for k, v in os.environ.items() if k not in ("INSTALL_FROM_SUITE", "LAYOUT")}
        env.update(PATH=f"{tools}{os.pathsep}{os.environ['PATH']}", ROOT_FS_LABEL="root", UBUNTU_SERIES="26.04",
                   OS_RELEASE=str(release_file), UBUNTU_SOURCE="archive")
        env.update(overrides)
        return subprocess.run(["bash", str(SCRIPT)], env=env, capture_output=True, text=True, check=False)

    def test_on_by_default(self):
        with tempfile.TemporaryDirectory() as tmp:
            result = self.invoke(Path(tmp))
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("LAYOUT", result.stderr)
            self.assertNotIn("reached-sudo", result.stderr)

    def test_off_needs_no_layout(self):
        with tempfile.TemporaryDirectory() as tmp:
            self.assertEqual(self.invoke(Path(tmp), INSTALL_FROM_SUITE="0").returncode, 97)

    def test_unknown_value_fails_before_provisioning(self):
        with tempfile.TemporaryDirectory() as tmp:
            result = self.invoke(Path(tmp), INSTALL_FROM_SUITE="yes")
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("INSTALL_FROM_SUITE", result.stderr)
            self.assertNotIn("reached-sudo", result.stderr)

    def test_on_needs_a_layout(self):
        with tempfile.TemporaryDirectory() as tmp:
            result = self.invoke(Path(tmp), INSTALL_FROM_SUITE="1")
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("LAYOUT", result.stderr)
            self.assertNotIn("reached-sudo", result.stderr)

    def test_on_with_a_layout_proceeds(self):
        with tempfile.TemporaryDirectory() as tmp:
            self.assertEqual(self.invoke(Path(tmp), INSTALL_FROM_SUITE="1", LAYOUT="lvm").returncode, 97)


def provision_block(name):
    text = SCRIPT.read_text()
    match = re.search(rf"^# BEGIN {name}\n(.*?)^# END {name}\n", text, re.S | re.M)
    assert match, name
    return match.group(1)


class InstallerKernelPurgeTest(unittest.TestCase):
    """The installer's running kernel goes when the lock does not need it, and stays when it does."""

    # The kernel packages the installer left, by running release.
    KERNELS = {
        "amd64": ("6.8.0-1030-nvidia", [
            "linux-image-6.8.0-1030-nvidia", "linux-modules-6.8.0-1030-nvidia", "linux-headers-6.8.0-1030",
            "linux-nvidia-headers-6.8.0-1030", "linux-nvidia-tools-6.8.0-1030"]),
        # Two words of flavor: the headers and tools are named by the ABI alone.
        "arm64": ("7.0.0-1025-nvidia-64k", [
            "linux-image-7.0.0-1025-nvidia-64k", "linux-modules-7.0.0-1025-nvidia-64k", "linux-headers-7.0.0-1025",
            "linux-nvidia-64k-headers-7.0.0-1025", "linux-nvidia-64k-tools-7.0.0-1025"]),
    }
    # Not the running kernel's, so never candidates.
    OTHERS = ["linux-image-nvidia", "linux-image-6.8.0-1031-nvidia", "linux-nvidia-headers-6.8.0-1031", "bash"]

    def run_block(self, arch, needed):
        running, kernel = self.KERNELS[arch]
        listed = [*kernel, *self.OTHERS]
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            tools = root / "tools"
            tools.mkdir()
            rows = "".join(f"{name}\tinstall ok installed\n" for name in listed)
            rows += "linux-headers-" + running + "\tdeinstall ok config-files\n"
            stubs = {
                "uname": f"echo {running}",
                "dpkg-query": f"printf '%b' {shlex.quote(rows)}",
                "apt-mark": 'printf "nvke-node-base\\nlinux-nvidia\\n"',
                # Purging the running kernel drags the manual root out only when the root depends on it.
                "apt-get": ('if [ "$1 $2" = "-s purge" ]; then echo "Purg $3 [1]"; '
                            '[ "$NEEDED" = 1 ] && echo "Purg linux-nvidia [1]"; exit 0; fi; echo "unexpected: $*" >&2; exit 9'),
            }
            for name, body in stubs.items():
                (tools / name).write_text(f"#!/usr/bin/env bash\n{body}\n")
                (tools / name).chmod(0o755)
            log = root / "sudo.log"
            script = root / "run.sh"
            script.write_text(
                "set -euo pipefail\n"
                f"sudo() {{ echo \"$*\" >>{shlex.quote(str(log))}; }}\n"
                + provision_block("nvke-installer-kernel") + "purge_installer_kernel\n"
            )
            env = {**os.environ, "PATH": f"{tools}{os.pathsep}{os.environ['PATH']}", "NEEDED": "1" if needed else "0"}
            result = subprocess.run(["bash", str(script)], env=env, capture_output=True, text=True, check=False)
            self.assertEqual(result.returncode, 0, result.stderr)
            return log.read_text() if log.exists() else ""

    def test_a_kernel_the_lock_replaced_is_purged_non_interactively_through_sudo(self):
        for arch, (_, kernel) in self.KERNELS.items():
            with self.subTest(arch=arch):
                self.assertEqual(self.run_block(arch, needed=False),
                                 "env DEBIAN_FRONTEND=noninteractive apt-get -y purge " + " ".join(kernel) + "\n")

    def test_a_kernel_the_lock_needs_stays(self):
        for arch in self.KERNELS:
            with self.subTest(arch=arch):
                self.assertEqual(self.run_block(arch, needed=True), "")


class RootsReadTest(unittest.TestCase):
    """read_roots turns a layout's list into the packages to install beside the base."""

    def roots(self, content):
        with tempfile.TemporaryDirectory() as tmp:
            listing = Path(tmp) / "roots"
            listing.write_text(content)
            script = Path(tmp) / "run.sh"
            script.write_text("set -euo pipefail\n" + provision_block("nvke-roots")
                              + f'read_roots {shlex.quote(str(listing))}\nprintf "[%s]\\n" "${{nvke_roots[@]+"${{nvke_roots[@]}}"}}"\n')
            result = subprocess.run(["bash", str(script)], capture_output=True, text=True, check=False)
            self.assertEqual(result.returncode, 0, result.stderr)
            return result.stdout.splitlines()

    def test_a_layout_with_no_packages_has_no_roots(self):
        # lvm has no depends: the list is one newline, which is not a package named "".
        self.assertEqual(self.roots("\n"), ["[]"])

    def test_each_line_is_a_root(self):
        self.assertEqual(self.roots("cryptsetup\n\ncryptsetup-initramfs\n"), ["[cryptsetup]", "[cryptsetup-initramfs]"])


class GenericKernelPinTest(unittest.TestCase):
    """A linux-generic build starts the generic kernel whatever the other kernels' versions (#2211)."""

    def run_block(self, kernels):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            boot = root / "boot"
            boot.mkdir()
            for name in kernels:
                (boot / f"vmlinuz-{name}").write_text("")
            tools = root / "tools"
            tools.mkdir()
            (root / "src").mkdir()
            log = root / "sudo.log"
            script = root / "run.sh"
            block = provision_block("nvke-generic-kernel-pin").replace("/boot", str(boot))
            script.write_text(
                "set -euo pipefail\n"
                f"SRC={shlex.quote(str(root / 'src'))}\n"
                f"sudo() {{ echo \"$*\" >>{shlex.quote(str(log))}; }}\n"
                + block + "pin_generic_kernel\n"
            )
            result = subprocess.run(["bash", str(script)], capture_output=True, text=True, check=False)
            conf = root / "src/90-nvke-default-kernel.cfg"
            return result, (conf.read_text() if conf.exists() else ""), (log.read_text() if log.exists() else "")

    def test_the_newest_generic_kernel_is_the_top_level_entry_even_beside_a_newer_nvidia_one(self):
        result, conf, log = self.run_block(["6.8.0-31-generic", "6.8.0-9-generic", "7.0.0-1025-nvidia-64k"])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertRegex(conf, r"^GRUB_TOP_LEVEL=.*/vmlinuz-6\.8\.0-31-generic\n$")
        self.assertIn("/etc/default/grub.d/90-nvke-default-kernel.cfg", log)
        self.assertTrue(log.rstrip().endswith("update-grub"), log)

    def test_no_generic_kernel_fails_the_build(self):
        result, conf, _ = self.run_block(["7.0.0-1025-nvidia-64k"])
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("no generic kernel", result.stderr)
        self.assertEqual(conf, "")


def boot_smoke_block(name):
    """The lines of boot-smoke.sh between `# BEGIN <name>` and `# END <name>`."""
    block = BOOT_SMOKE.read_text().split(f"# BEGIN {name}", 1)[1].split(f"# END {name}", 1)[0]
    return block.split("\n", 1)[1]  # the rest of the BEGIN line is prose


SNAPSHOT = "https://snapshot.ubuntu.com/ubuntu/20261119T000000Z"
SNAPSHOT_SOURCES = f"""Types: deb
URIs: {SNAPSHOT}
Suites: noble noble-updates noble-backports
Components: main restricted universe multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg

Types: deb
URIs: {SNAPSHOT}
Suites: noble-security
Components: main restricted universe multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
"""
LOCAL_REPO = "file:/usr/lib/nvke/debs/"
CATALOG = "deb [signed-by=/usr/share/keyrings/nvke-archive-keyring.gpg] file:/usr/lib/nvke/debs nvke-1.2.3 kubernetes\n"

ARCHIVE_SOURCES = {
    "amd64": SNAPSHOT_SOURCES.replace(SNAPSHOT, "http://archive.ubuntu.com/ubuntu", 1)
                             .replace(SNAPSHOT, "http://security.ubuntu.com/ubuntu", 1),
    "arm64": SNAPSHOT_SOURCES.replace(SNAPSHOT, "http://ports.ubuntu.com/ubuntu-ports"),
}


def python_apt():
    return bool(shutil.which("python3")) and subprocess.run(
        ["python3", "-c", "import apt_pkg"], capture_output=True, check=False).returncode == 0


# Skipped where python3-apt is missing (macOS), but never in CI, where a
# missing python3-apt has to fail rather than quietly drop these tests.
@unittest.skipUnless(python_apt() or os.environ.get("CI"), "the block reads the sources with python3-apt")
class BootSmokeSourcesTest(unittest.TestCase):
    """boot-smoke's apt-sources block, with this host's python3-apt reading fixture sources (#2206)."""

    def run_block(self, files, expected="", source="snapshot", install_from_suite="0"):
        block = boot_smoke_block("apt-sources-check")
        with tempfile.TemporaryDirectory() as tmp:
            etc = Path(tmp) / "apt"
            (etc / "sources.list.d").mkdir(parents=True)
            for name, content in files.items():
                (etc / name).write_text(content)
            config = Path(tmp) / "apt.conf"
            config.write_text(f'Dir::Etc::sourcelist "{etc}/sources.list";\n'
                              f'Dir::Etc::sourceparts "{etc}/sources.list.d";\n')
            script = "set -euo pipefail\nexpected_snapshot=$1\nubuntu_source=$2\ninstall_from_suite=$3\n" + block
            return subprocess.run(["bash", "-c", script, "boot-smoke", expected, source, install_from_suite],
                                  env={**os.environ, "APT_CONFIG": str(config)},
                                  capture_output=True, text=True, check=False)

    def image(self, **extra):
        # What a real image carries: 24.04's comment-only sources.list, the
        # rendered snapshot template, the signed catalog, curtin's ignored backup.
        files = {"sources.list": "# Ubuntu sources have moved to /etc/apt/sources.list.d/ubuntu.sources\n",
                 "sources.list.d/ubuntu.sources": SNAPSHOT_SOURCES,
                 "sources.list.d/nke-local.list": CATALOG,
                 "sources.list.d/ubuntu.sources.curtin.orig": "URIs: http://ports.ubuntu.com/ubuntu-ports/\n"}
        files.update(extra)
        return files

    def assertFailsNaming(self, result, uri):
        self.assertNotEqual(result.returncode, 0)
        self.assertIn(uri, result.stderr)

    def test_snapshot_and_local_repo_pass(self):
        for expected in (SNAPSHOT, ""):
            with self.subTest(expected=expected):
                result = self.run_block(self.image(), expected)
                self.assertEqual(result.returncode, 0, result.stderr)

    def test_suite_only_image_passes_with_the_catalog_alone(self):
        # INSTALL_FROM_SUITE=1 (#2213): provision.sh removed every Ubuntu source.
        files = {"sources.list": "", "sources.list.d/nke-local.list": CATALOG}
        result = self.run_block(files, install_from_suite="1")
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_suite_only_image_fails_on_an_ubuntu_source(self):
        # Each iteration carries the source its UBUNTU_SOURCE names, so the
        # failure is for that source and not for the other's leftovers.
        cases = (
            ("snapshot", SNAPSHOT, self.image(), SNAPSHOT.rstrip("/")),
            ("archive", "", self.image(**{"sources.list.d/ubuntu.sources": ARCHIVE_SOURCES["amd64"]}),
             "http://archive.ubuntu.com/ubuntu"),
        )
        for name, expected, files, uri in cases:
            with self.subTest(source=name):
                result = self.run_block(files, expected, source=name, install_from_suite="1")
                self.assertFailsNaming(result, uri)

    def test_suite_only_image_fails_without_the_catalog(self):
        result = self.run_block({"sources.list": ""}, install_from_suite="1")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("signed catalog", result.stderr)

    def test_disabled_stanza_passes(self):
        # Neither its URI nor its options count: apt does not read it.
        disabled = ("Enabled: no\nTypes: deb\nURIs: http://ports.ubuntu.com/ubuntu-ports\nSuites: noble\n"
                    "Components: main\nTrusted: yes\n")
        result = self.run_block(self.image(**{"sources.list.d/off.sources": disabled}), SNAPSHOT)
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_live_archive_fails(self):
        live = "deb http://ports.ubuntu.com/ubuntu-ports noble main\n"
        self.assertFailsNaming(self.run_block(self.image(**{"sources.list.d/extra.list": live})),
                               "ports.ubuntu.com")

    def test_live_archive_on_a_continued_uris_line_fails(self):
        continued = (f"Types: deb\nURIs: {SNAPSHOT}\n http://ports.ubuntu.com/ubuntu-ports\n"
                     "Suites: noble\nComponents: main\n")
        self.assertFailsNaming(self.run_block(self.image(**{"sources.list.d/extra.sources": continued}), SNAPSHOT),
                               "ports.ubuntu.com")

    def test_any_other_repository_fails(self):
        # Neither the snapshot nor the local repo: every source must be one of the two.
        other = "Types: deb\nURIs: http://mirror.example.org/ubuntu\nSuites: noble\nComponents: main\n"
        self.assertFailsNaming(self.run_block(self.image(**{"sources.list.d/mirror.sources": other})),
                               "mirror.example.org")

    def test_other_snapshot_id_fails_when_one_is_expected(self):
        self.assertFailsNaming(self.run_block(self.image(), "https://snapshot.ubuntu.com/ubuntu/20200101T000000Z"),
                               "20261119T000000Z")

    def test_no_snapshot_source_fails(self):
        # The image must keep the snapshot as its Ubuntu source, not just avoid others.
        for expected in (SNAPSHOT, ""):
            with self.subTest(expected=expected):
                self.assertFailsNaming(self.run_block(self.image(**{"sources.list.d/ubuntu.sources": ""}), expected),
                                       "no apt source is the Ubuntu snapshot")

    def test_archive_build_passes_with_the_live_archive_and_local_repo(self):
        for arch, sources in ARCHIVE_SOURCES.items():
            with self.subTest(arch=arch):
                result = self.run_block(self.image(**{"sources.list.d/ubuntu.sources": sources}), source="archive")
                self.assertEqual(result.returncode, 0, result.stderr)

    def test_archive_build_rejects_a_snapshot_or_other_mirror(self):
        for uri in (SNAPSHOT, "http://mirror.example.org/ubuntu"):
            with self.subTest(uri=uri):
                stray = f"Types: deb\nURIs: {uri}\nSuites: noble\nComponents: main\n"
                files = self.image(**{"sources.list.d/ubuntu.sources": ARCHIVE_SOURCES["amd64"],
                                      "sources.list.d/stray.sources": stray})
                self.assertFailsNaming(self.run_block(files, source="archive"), uri)

    def test_archive_build_without_the_live_archive_fails(self):
        self.assertFailsNaming(self.run_block(self.image(**{"sources.list.d/ubuntu.sources": ""}), source="archive"),
                               "no apt source is the live Ubuntu archive")

    def test_second_snapshot_beside_the_expected_one_fails(self):
        older = "deb https://snapshot.ubuntu.com/ubuntu/20261118T000000Z noble main\n"
        self.assertFailsNaming(self.run_block(self.image(**{"sources.list.d/older.list": older}), SNAPSHOT),
                               "20261118T000000Z")

    def test_an_unverified_or_missing_catalog_fails(self):
        # The snapshot is present in each case, so only the catalog's own rules fail.
        cases = {
            "the old trusted=yes flat repo": (
                {"sources.list.d/nke-local.list": "deb [trusted=yes] file:/usr/lib/nvke/debs ./\n"},
                f"{LOCAL_REPO} carries trusted=yes"),
            "the catalog without signed-by": (
                {"sources.list.d/nke-local.list": "deb file:/usr/lib/nvke/debs nvke-1.2.3 kubernetes\n"},
                f"{LOCAL_REPO} is signed-by no keyring"),
            "the catalog signed by another keyring": (
                {"sources.list.d/nke-local.list": CATALOG.replace("nvke-archive-keyring.gpg", "other-keyring.gpg")},
                "is signed-by /usr/share/keyrings/other-keyring.gpg"),
            "a snapshot stanza with Trusted: yes": (
                # After a comment line, which apt skips.
                {"sources.list.d/ubuntu.sources": SNAPSHOT_SOURCES + "# this pocket only\nTrusted: yes\n"},
                f"{SNAPSHOT}/ carries trusted=yes"),
            "the catalog with allow-insecure=yes": (
                {"sources.list.d/nke-local.list": CATALOG.replace("[", "[allow-insecure=yes ", 1)},
                f"{LOCAL_REPO} carries allow-insecure=yes"),
            "a snapshot stanza with Allow-Weak: yes": (
                {"sources.list.d/ubuntu.sources": SNAPSHOT_SOURCES + "Allow-Weak: yes\n"},
                f"{SNAPSHOT}/ carries allow-weak=yes"),
            "a snapshot with allow-downgrade-to-insecure=yes": (
                {"sources.list.d/older.list":
                 f"deb [allow-downgrade-to-insecure=yes] {SNAPSHOT} noble-proposed main\n"},
                f"{SNAPSHOT}/ carries allow-downgrade-to-insecure=yes"),
            "no catalog source": (
                {"sources.list.d/nke-local.list": ""},
                f"no apt source is {LOCAL_REPO}"),
        }
        for name, (files, offence) in cases.items():
            with self.subTest(name):
                self.assertFailsNaming(self.run_block(self.image(**files), SNAPSHOT), offence)


def stanza(package, version, arch="amd64", **fields):
    """One stanza of a Packages index."""
    fields = {"Package": package, "Version": version, "Architecture": arch, **fields}
    return "".join(f"{name}: {value}\n" for name, value in fields.items())


MAIN = [stanza("spire-agent", "1.13.0"),
        stanza("nvke-agent", "1.2.3-1"),
        stanza("nvke-cni-calico-manifests-3.30.2", "3.30.2", Depends="nvke-agent")]
KUBERNETES = [stanza("nvke-kubeadm-distro-1.36.3", "1.36.3-1", Provides="nvke-kubeadm-distro, nke-kubeadm-distro-1.36.3"),
              stanza("nvke-cni-calico-images-3.30.2", "3.30.2"),
              stanza("nvke-kubeadm-distro", "1"),  # the virtual name is no stream
              stanza("nvke-kubeadm-distro-1.35.3", "1.35.3-1", Provides="nvke-kubeadm-distro, nke-kubeadm-distro-1.35.3")]
AMD64_EXPECTATIONS = "1.2.3-1\nnvke-kubeadm-distro-1.35.3 nvke-kubeadm-distro-1.36.3\n"


class PublishedExpectationsTest(unittest.TestCase):
    """boot-smoke's published-expectations block, reading fixture trees of Packages text."""

    def publish(self, repo, arch, main, kubernetes, suite="nvke-1.2.3"):
        for component, stanzas in (("main", main), ("kubernetes", kubernetes)):
            packages = repo / "dists" / suite / component / f"binary-{arch}" / "Packages"
            packages.parent.mkdir(parents=True, exist_ok=True)
            packages.write_text("\n".join(stanzas))

    def tree(self, repo, main=MAIN, kubernetes=KUBERNETES):
        self.publish(repo, "amd64", main, kubernetes)
        self.publish(repo, "arm64", [stanza("nvke-agent", "9.9.9-1", "arm64")],
                     [stanza("nvke-kubeadm-distro-1.37.2", "1.37.2-1", "arm64")])

    def run_block(self, root, arch="amd64", published_repo=None):
        script = ("set -euo pipefail\nROOT=$1\nimage_arch=$2\n" + boot_smoke_block("published-expectations")
                  + 'printf "%s\\n" "${published_agent_version}" "${published_streams}"\n')
        env = {name: value for name, value in os.environ.items() if name != "NVKE_PUBLISHED_REPO"}
        if published_repo is not None:
            env["NVKE_PUBLISHED_REPO"] = str(published_repo)
        return subprocess.run(["bash", "-c", script, "boot-smoke", str(root), arch],
                              env=env, capture_output=True, text=True, check=False)

    def test_one_suite_yields_the_agent_version_and_the_streams_of_the_image_arch(self):
        for arch, expected in (("amd64", AMD64_EXPECTATIONS), ("arm64", "9.9.9-1\nnvke-kubeadm-distro-1.37.2\n")):
            with self.subTest(arch=arch), tempfile.TemporaryDirectory() as tmp:
                repo = Path(tmp) / "debs"
                self.tree(repo)
                result = self.run_block(Path(tmp), arch, repo)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout, expected)

    def test_unset_or_empty_reads_the_tree_prepare_artifacts_left(self):
        for published_repo in (None, ""):
            with self.subTest(NVKE_PUBLISHED_REPO=published_repo), tempfile.TemporaryDirectory() as tmp:
                self.tree(Path(tmp) / "artifacts" / "debs")
                result = self.run_block(Path(tmp), published_repo=published_repo)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout, AMD64_EXPECTATIONS)

    def test_an_unusable_tree_fails_naming_it(self):
        def two_suites(repo):
            self.tree(repo)
            self.publish(repo, "amd64", MAIN, KUBERNETES, suite="nvke-1.2.4")

        cases = {
            "missing tree": lambda repo: None,
            "no suite": lambda repo: (repo / "dists").mkdir(parents=True),
            "two suites": two_suites,
            "no Packages for the image's architecture": lambda repo: self.publish(repo, "arm64", MAIN, KUBERNETES),
            "two nvke-agent stanzas": lambda repo: self.tree(repo, main=MAIN + [stanza("nvke-agent", "1.2.3-2")]),
            "no nvke-agent": lambda repo: self.tree(repo, main=MAIN[:1]),
            "no stream": lambda repo: self.tree(repo, kubernetes=KUBERNETES[1:3]),
        }
        for name, make in cases.items():
            with self.subTest(name), tempfile.TemporaryDirectory() as tmp:
                repo = Path(tmp) / "debs"
                make(repo)
                result = self.run_block(Path(tmp), published_repo=repo)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(f"NVKE_PUBLISHED_REPO={repo}", result.stderr)
                self.assertEqual(result.stdout, "")


class BootSmokeGuestHandoffTest(unittest.TestCase):
    """boot-smoke's ssh hand-off: the guest's bash gets its eight arguments intact, and the script on stdin."""

    # Resolved before a test puts the guest's bash stub first on PATH.
    BASH = shutil.which("bash")
    STREAMS = "nvke-kubeadm-distro-1.35.3 nvke-kubeadm-distro-1.36.3"

    def run_handoff(self, snapshot_uri, source=None, from_suite=None):
        with tempfile.TemporaryDirectory() as tmp:
            args, stdin, tools = Path(tmp) / "args", Path(tmp) / "stdin", Path(tmp) / "tools"
            tools.mkdir()
            stubs = {
                # timeout runs its arguments after the duration.
                "timeout": 'shift\nexec "$@"\n',
                # ssh skips its options, then joins the words after the
                # destination with single spaces, as OpenSSH does, into the
                # line the remote shell runs.
                "ssh": ('while [ $# -gt 0 ]; do\n'
                        '  case $1 in -i|-p|-o) shift 2 ;; *) break ;; esac\n'
                        'done\n'
                        'shift\n'
                        'exec sh -c "$*"\n'),
                # The guest's bash records its arguments, NUL-separated, and its stdin.
                "bash": (f"for arg; do printf '%s\\0' \"$arg\"; done >{shlex.quote(str(args))}\n"
                         f"exec cat >{shlex.quote(str(stdin))}\n"),
            }
            for name, body in stubs.items():
                # /bin/sh: `#!/usr/bin/env bash` would find the bash stub.
                (tools / name).write_text("#!/bin/sh\n" + body)
                (tools / name).chmod(0o755)
            prelude = ("set -euo pipefail\nSSH_KEY=/nonexistent/id_ed25519\nSSH_PORT=2222\n"
                       "ROOT_FS_LABEL=cloudimg-rootfs\ntarget_disk_bytes=21474836480\nexpected_console=ttyS0\n"
                       f"published_agent_version=1.2.3-1\npublished_streams='{self.STREAMS}'\n")
            env = {**os.environ, "PATH": f"{tools}{os.pathsep}{os.environ['PATH']}"}
            env.pop("UBUNTU_SNAPSHOT_URI", None)
            env.pop("UBUNTU_SOURCE", None)
            env.pop("INSTALL_FROM_SUITE", None)
            if from_suite is not None:
                env["INSTALL_FROM_SUITE"] = from_suite
            if snapshot_uri is not None:
                env["UBUNTU_SNAPSHOT_URI"] = snapshot_uri
            if source is not None:
                env["UBUNTU_SOURCE"] = source
            result = subprocess.run([self.BASH, "-c", prelude + boot_smoke_block("guest-handoff")],
                                    env=env, capture_output=True, text=True, check=False)
            self.assertEqual(result.returncode, 0, result.stderr)
            return args.read_text().split("\0")[:-1], stdin.read_text()

    def test_the_guest_gets_each_argument_and_the_script(self):
        script = boot_smoke_block("guest-handoff").split("<<'EOF'\n", 1)[1].split("\nEOF\n", 1)[0] + "\n"
        # An unset UBUNTU_SOURCE is an archive build, the bake's default.
        for source, snapshot_uri, expected_source in ((None, None, "archive"), (None, "", "archive"),
                                                      ("snapshot", SNAPSHOT, "snapshot"), ("snapshot", "", "snapshot"),
                                                      ("archive", None, "archive")):
            with self.subTest(UBUNTU_SOURCE=source, UBUNTU_SNAPSHOT_URI=snapshot_uri):
                args, stdin = self.run_handoff(snapshot_uri, source)
                self.assertEqual(args, ["-s", "--", "cloudimg-rootfs", "21474836480", expected_source, "ttyS0",
                                        snapshot_uri or "", "1.2.3-1", self.STREAMS, "1"])
                self.assertEqual(stdin, script)

    def test_the_guest_is_told_whether_the_build_installed_from_the_suite(self):
        for from_suite, expected in ((None, "1"), ("0", "0"), ("1", "1")):
            with self.subTest(INSTALL_FROM_SUITE=from_suite):
                args, _ = self.run_handoff(None, None, from_suite)
                self.assertEqual(args[-1], expected)


class BootSmokeArgumentsTest(unittest.TestCase):
    """boot-smoke's guest arguments survive ssh, which joins them with spaces for the guest's shell."""

    def guest_reads(self, **settings):
        """The guest's source and snapshot, after ssh carries boot-smoke's arguments with these settings."""
        text = SCRIPT.with_name("boot-smoke.sh").read_text()
        words, rest = text.split("bash -s -- ", 1)[1].split(" <<'EOF'\n", 1)
        preamble = rest.split('test "$(findmnt', 1)[0]
        env = {name: value for name, value in os.environ.items()
               if name not in ("UBUNTU_SOURCE", "UBUNTU_SNAPSHOT_URI")}
        env.update(ROOT_FS_LABEL="root", target_disk_bytes="1", expected_console="ttyS0", **settings)
        # What ssh does: expand the words here, join them with spaces,
        # and hand the guest's shell one string to split again.
        joined = subprocess.run(["bash", "-c", f'set -- {words}; echo "$*"'], env=env,
                                capture_output=True, text=True, check=True).stdout.rstrip("\n")
        result = subprocess.run(["bash", "-c", f"bash -s -- {joined}"],
                                input=preamble + 'echo "${ubuntu_source}|${expected_snapshot}"\n',
                                capture_output=True, text=True, check=False)
        self.assertEqual(result.returncode, 0, result.stderr)
        return result.stdout.strip()

    def test_guest_reads_the_source_and_the_snapshot_whether_or_not_one_is_set(self):
        for source, snapshot in (("snapshot", SNAPSHOT), ("snapshot", ""), ("archive", "")):
            with self.subTest(source=source, snapshot=snapshot):
                self.assertEqual(self.guest_reads(UBUNTU_SOURCE=source, UBUNTU_SNAPSHOT_URI=snapshot),
                                 f"{source}|{snapshot}")

    def test_guest_checks_for_the_live_archive_when_no_source_is_set(self):
        # The bake's default (UbuntuSourceDefaultTest): boot-smoke run with no
        # UBUNTU_SOURCE checks the image the default build makes.
        self.assertEqual(self.guest_reads(), "archive|")


class UbuntuSourceDefaultTest(unittest.TestCase):
    """A bake that names no Ubuntu source takes it from the live archive; a release names the snapshot."""

    @unittest.skipUnless(os.environ.get("NKE_TEST_PACKER"), "real Packer is opt-in")
    def test_real_packer_defaults_to_the_live_archive(self):
        result = subprocess.run([os.environ["NKE_TEST_PACKER"], "console", "-var", "ubuntu_series=26.04",
                                 str(SCRIPT.parent.parent)],
                                input="var.ubuntu_source\n", capture_output=True, text=True, check=True, timeout=60)
        self.assertEqual(result.stdout.strip(), "archive")

    def test_ci_checks_the_default_with_real_packer(self):
        workflow = (SCRIPT.parents[3] / ".github" / "workflows" / "os-image-artifact.yml").read_text()
        validation = workflow.split("  validate-packer:", 1)[1].split("  publish:", 1)[0]
        rendering = validation.split("- name: Render the autoinstall capture configurations", 1)[1]
        rendering = rendering.split("- name: Validate the Packer directory project", 1)[0]
        self.assertIn("NKE_TEST_PACKER: packer", rendering)
        self.assertIn("test_provision.UbuntuSourceDefaultTest.test_real_packer_defaults_to_the_live_archive", rendering)


class PackerUploadsTheImageTestsTest(unittest.TestCase):
    def provisioner(self, text, pattern):
        """The one provisioner block of a Packer template that matches pattern."""
        blocks = [block for block in text.split('provisioner "')[1:] if re.search(pattern, block)]
        self.assertEqual(len(blocks), 1, pattern)
        return blocks[0]

    def test_each_variant_uploads_the_image_tests_and_passes_the_snapshot(self):
        for variant in ("non-fde", "fde"):
            with self.subTest(variant=variant):
                text = (SCRIPT.parent.parent / f"nvke-node-{variant}.pkr.hcl").read_text()
                upload = self.provisioner(text, r'destination\s*=\s*"/var/tmp/test_ubuntu_snapshot\.py"')
                self.assertRegex(upload, r'source\s*=\s*"\$\{local\.project_root\}/image-tests/test_ubuntu_snapshot\.py"')
                provision = self.provisioner(text, r'script\s*=\s*"\$\{local\.project_root\}/scripts/provision\.sh"')
                self.assertIn('"UBUNTU_SNAPSHOT_URI=${local.ubuntu_snapshot_uri}"', provision)
                self.assertIn('"UBUNTU_SOURCE=${var.ubuntu_source}"', provision)
                self.assertIn("ubuntu_source             = var.ubuntu_source", text)


class ClosureOrderTest(unittest.TestCase):
    """The suite's closure step installs, marks, then moves every package to the
    suite's version, with the cache emptied between installs."""

    def test_closure_installs_marks_then_dist_upgrades(self):
        text = SCRIPT.read_text(encoding="utf-8")
        steps = [
            "apt-get install -y --allow-downgrades doca-openvswitch-switch",
            'apt-get install -y --allow-downgrades "${nvke_closure[@]}"',
            "apt-mark manual",
            "apt-get -y --allow-downgrades dist-upgrade",
        ]
        positions = [text.index(step) for step in steps]
        self.assertEqual(positions, sorted(positions), "the closure steps run in this order")

    def test_cache_is_emptied_before_each_closure_install(self):
        text = SCRIPT.read_text(encoding="utf-8")
        for install in ("doca-openvswitch-switch", '"${nvke_closure[@]}"'):
            line = f"apt-get install -y --allow-downgrades {install}"
            preceding = text[: text.index(line)].splitlines()[-3:]
            self.assertTrue(any("apt-get clean" in l for l in preceding), f"apt-get clean before {install}")


if __name__ == "__main__":
    unittest.main()
