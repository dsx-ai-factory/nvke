# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Exercise provision.sh's release gate without touching the host."""

import os
from pathlib import Path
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


class ProvisionRunsTheImageTestsTest(unittest.TestCase):
    """Where provision.sh runs image-tests/test_ubuntu_snapshot.py (#2206)."""

    def setUp(self):
        self.lines = SCRIPT.read_text().splitlines()

    def index(self, needle):
        hits = [i for i, line in enumerate(self.lines) if needle in line and not line.lstrip().startswith("#")]
        self.assertEqual(len(hits), 1, f"{needle!r} at {hits}")
        return hits[0]

    def test_image_tests_run_after_cleanup_while_the_indexes_still_exist(self):
        tests = self.index("python3 /var/tmp/test_ubuntu_snapshot.py")
        self.assertLess(self.index("sudo apt-get -y --purge autoremove"), tests)
        self.assertLess(tests, self.index("sudo rm -rf /var/lib/apt/lists/*"))

    def test_only_a_snapshot_build_runs_the_image_tests(self):
        # The live archive pins nothing to test against; boot-smoke still
        # checks an archive image's sources.
        tests = self.index("python3 /var/tmp/test_ubuntu_snapshot.py")
        self.assertEqual(self.lines[tests - 1].strip(), 'if [[ "${UBUNTU_SOURCE}" == snapshot ]]; then')
        self.assertEqual(self.lines[tests + 1].strip(), "fi")

    def test_the_image_tests_do_not_stay_in_the_image(self):
        self.assertLess(self.index("python3 /var/tmp/test_ubuntu_snapshot.py"),
                        self.index("rm -f /var/tmp/test_ubuntu_snapshot.py"))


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

    def run_block(self, files, expected="", source="snapshot"):
        text = SCRIPT.with_name("boot-smoke.sh").read_text()
        block = text.split("# BEGIN apt-sources-check", 1)[1].split("# END apt-sources-check", 1)[0]
        block = block.split("\n", 1)[1]  # the rest of the BEGIN line is prose
        with tempfile.TemporaryDirectory() as tmp:
            etc = Path(tmp) / "apt"
            (etc / "sources.list.d").mkdir(parents=True)
            for name, content in files.items():
                (etc / name).write_text(content)
            config = Path(tmp) / "apt.conf"
            config.write_text(f'Dir::Etc::sourcelist "{etc}/sources.list";\n'
                              f'Dir::Etc::sourceparts "{etc}/sources.list.d";\n')
            script = "set -euo pipefail\nexpected_snapshot=$1\nubuntu_source=$2\n" + block
            return subprocess.run(["bash", "-c", script, "boot-smoke", expected, source],
                                  env={**os.environ, "APT_CONFIG": str(config)},
                                  capture_output=True, text=True, check=False)

    def image(self, **extra):
        # What a real image carries: 24.04's comment-only sources.list, the
        # rendered snapshot template, the local repo, curtin's ignored backup.
        files = {"sources.list": "# Ubuntu sources have moved to /etc/apt/sources.list.d/ubuntu.sources\n",
                 "sources.list.d/ubuntu.sources": SNAPSHOT_SOURCES,
                 "sources.list.d/nke-local.list": "deb [trusted=yes] file:/usr/lib/nvke/debs ./\n",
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

    def test_disabled_stanza_passes(self):
        disabled = "Enabled: no\nTypes: deb\nURIs: http://ports.ubuntu.com/ubuntu-ports\nSuites: noble\nComponents: main\n"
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
    def test_each_variant_uploads_the_image_tests_and_passes_the_snapshot(self):
        for variant in ("non-fde", "fde"):
            with self.subTest(variant=variant):
                text = (SCRIPT.parent.parent / f"nvke-node-{variant}.pkr.hcl").read_text()
                upload = text.index('destination = "/var/tmp/test_ubuntu_snapshot.py"')
                provision = text.index('script           = "${local.project_root}/scripts/provision.sh"')
                self.assertLess(upload, provision)
                self.assertIn('"UBUNTU_SNAPSHOT_URI=${local.ubuntu_snapshot_uri}"', text[upload:provision + 1])
                self.assertIn('"UBUNTU_SOURCE=${var.ubuntu_source}"', text[upload:provision + 1])
                self.assertIn("ubuntu_source             = var.ubuntu_source", text)


if __name__ == "__main__":
    unittest.main()
