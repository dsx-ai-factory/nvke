# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""compare-images.sh: what it reads from two images and what it reports as a difference.

libguestfs is faked: a "disk" is a file naming a directory that holds the guest's
filesystem under fs/ and the output of the commands the script runs in the appliance.
"""

import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest


REAL_SCRIPT = Path(__file__).with_name("compare-images.sh")

GUESTFISH = r"""#!/usr/bin/env bash
if [[ "$1" == "--listen" ]]; then echo "GUESTFISH_PID=1; export GUESTFISH_PID"; exit 0; fi
shift 2  # --remote --
state="${FAKE_STATE:?}"
case "$1" in
  add-drive) cat "$2" >"${state}" ;;
  list-filesystems) echo "/dev/sda1: ext4" ;;
  mount-ro | umount-all | umount | run | exit) ;;
  exists) [[ -e "$(cat "${state}")/fs$2" ]] && echo true || echo false ;;
  glob-expand) for f in "$(cat "${state}")/fs"$2; do [[ -e "$f" ]] && echo "${f#"$(cat "${state}")/fs"}"; done ;;
  download) cp "$(cat "${state}")/fs$2" "$3" ;;
  cat) cat "$(cat "${state}")/fs$2" ;;
  tar-out) tar -cf "$3" -C "$(cat "${state}")/fs$2" . ;;
  initrd-list) echo "fake guestfish: initrd-list cannot read an early cpio archive" >&2; exit 1 ;;
  # The guest's own programs must not run: sh and command would need a host of
  # the image's architecture.
  sh | sh-lines | command | command-lines) echo "fake guestfish: $1 runs the guest's programs" >&2; exit 1 ;;
  debug)
    [[ "$2" == sh && "$3" =~ ^echo\ ([A-Za-z0-9+/=]+)\ \|\ base64\ -d\ \|\ sh$ ]] || { echo "fake guestfish: unexpected debug $2 $3" >&2; exit 1; }
    command="$(echo "${BASH_REMATCH[1]}" | base64 -d)"
    [[ "${command}" == "cd /sysroot && "* ]] || { echo "fake guestfish: not run from /sysroot: ${command}" >&2; exit 1; }
    root="$(cat "${state}")"
    case "${command}" in
      *"-type l -printf"*) cat "${root}/unit-links" ;;
      *"-maxdepth 1"*) cat "${root}/unit-files" ;;
      *md5sum*) cat "${root}/owned" ;;
      *"comm -23"*) cat "${root}/unowned" ;;
    esac ;;
esac
exit 0
"""

STATUS = "Package: {name}\nStatus: install ok installed\nArchitecture: amd64\nVersion: {version}\nDescription: x\n\n"


def make_image(root, *, kernel="6.8.0-1030", packages=(("bash", "5.2"),), etc=None, links="", owned="", unowned="",
               initrd=("etc/crypttab",)):
    """Lay out a fake disk under root and return the path of the file that names it."""
    fs = root / "fs"
    (fs / "var/lib/dpkg").mkdir(parents=True)
    (fs / "var/lib/dpkg/status").write_text("".join(STATUS.format(name=n, version=v) for n, v in packages))
    (fs / "etc/default/grub.d").mkdir(parents=True)
    (fs / "etc/default/grub").write_text("GRUB_TIMEOUT=0\n")
    (fs / "etc/default/grub.d/50-nvke-console.cfg").write_text('GRUB_CMDLINE_LINUX="console=tty0 console=ttyS0,115200"\n')
    for name, body in {"machine-id": "abc\n", "motd": "hello\n", **(etc or {})}.items():
        (fs / "etc" / name).write_text(body)
    (fs / "boot/grub").mkdir(parents=True)
    (fs / "boot/grub/grub.cfg").write_text(f"menuentry x {{\n    linux /boot/vmlinuz-{kernel} root=LABEL=r ro\n    initrd /boot/initrd.img-{kernel}\n}}\n")
    (fs / f"boot/vmlinuz-{kernel}").write_text("k")
    # The fake lsinitramfs prints the fake initramfs, which is its file list.
    (fs / f"boot/initrd.img-{kernel}").write_text("".join(f"{f}\n" for f in (*initrd, f"lib/modules/{kernel}/x.ko")))
    (root / "unit-links").write_text(links)
    (root / "unit-files").write_text("ssh.service\n")
    (root / "owned").write_text(owned)
    (root / "unowned").write_text(unowned)
    disk = root.parent / (root.name + ".qcow2")
    disk.write_text(str(root))
    return disk


class CompareImagesTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.dir = Path(self.tmp.name)
        tools = self.dir / "tools"
        tools.mkdir()
        (tools / "guestfish").write_text(GUESTFISH)
        (tools / "guestfish").chmod(0o755)
        (tools / "lsinitramfs").write_text("#!/usr/bin/env bash\ncat \"$1\"\n")
        (tools / "lsinitramfs").chmod(0o755)
        self.env = {**os.environ, "PATH": f"{tools}{os.pathsep}{os.environ['PATH']}", "FAKE_STATE": str(self.dir / "state")}
        # A copy of the script beside a stub for the helper that needs the runner's /boot.
        scripts = self.dir / "scripts"
        scripts.mkdir()
        shutil.copy(REAL_SCRIPT, scripts / "compare-images.sh")
        (scripts / "libguestfs-kernel.sh").write_text("ensure_appliance_kernel() { :; }\n", encoding="utf-8")
        self.script = scripts / "compare-images.sh"

    def image(self, name, **kwargs):
        root = self.dir / name
        root.mkdir()
        return make_image(root, **kwargs)

    def compare(self, a, b, *extra, out_name="out"):
        out = self.dir / out_name
        result = subprocess.run(["bash", str(self.script), *extra, str(a), str(b), str(out)], env=self.env,
                                capture_output=True, text=True, check=False)
        return result, out

    def test_identical_images_differ_nowhere(self):
        a, b = self.image("a"), self.image("b")
        result, out = self.compare(a, b)
        self.assertEqual(result.returncode, 0, result.stderr)
        for section in ("packages", "etc", "units", "boot", "initramfs", "owned", "unowned"):
            self.assertEqual((out / f"{section}.diff").read_text(), "", section)
        self.assertIn("| packages | 0 | 0 |", (out / "summary.md").read_text())

    def test_each_section_shows_its_difference(self):
        a = self.image("a", packages=(("bash", "5.2"), ("tree", "2.1")), etc={"motd": "old\n"},
                       links="/etc/systemd/system/x.service -> /dev/null\n", owned="bash: /usr/bin/bash: FAILED\n",
                       unowned="/etc/extra\n")
        b = self.image("b", packages=(("bash", "5.3"),), etc={"motd": "new\n"}, links="",
                       initrd=("etc/crypttab", "usr/sbin/cryptsetup"))
        result, out = self.compare(a, b)
        self.assertEqual(result.returncode, 0, result.stderr)
        read = lambda s: (out / f"{s}.diff").read_text()
        self.assertIn("-bash:amd64 5.2", read("packages"))
        self.assertIn("+bash:amd64 5.3", read("packages"))
        self.assertIn("-tree:amd64 2.1", read("packages"))
        self.assertIn("-old", read("etc"))
        self.assertIn("+new", read("etc"))
        self.assertIn("-/etc/systemd/system/x.service -> /dev/null", read("units"))
        self.assertIn("+usr/sbin/cryptsetup", read("initramfs"))
        self.assertIn("-bash: /usr/bin/bash: FAILED", read("owned"))
        self.assertIn("-/etc/extra", read("unowned"))

    def test_what_is_unique_to_a_machine_is_left_out_of_etc(self):
        a, b = self.image("a", etc={"machine-id": "one\n"}), self.image("b", etc={"machine-id": "two\n"})
        result, out = self.compare(a, b)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((out / "etc.diff").read_text(), "")

    def test_a_kernel_version_is_not_a_difference_by_itself(self):
        a, b = self.image("a", kernel="6.8.0-1030"), self.image("b", kernel="6.8.0-1042")
        result, out = self.compare(a, b)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((out / "boot.diff").read_text(), "")
        self.assertEqual((out / "initramfs.diff").read_text(), "")
        self.assertIn("6.8.0-1042", (out / "summary.md").read_text())

    def test_expected_explains_differences_and_fails_on_the_rest(self):
        a = self.image("a", packages=(("bash", "5.2"), ("tree", "2.1")))
        b = self.image("b", packages=(("bash", "5.2"), ("jq", "1.7")))
        expected = self.dir / "expected"
        expected.write_text("# installer leftovers\n^tree:amd64 \n")
        result, out = self.compare(a, b, "--expected", str(expected))
        self.assertEqual(result.returncode, 1)
        self.assertEqual((out / "packages.unexplained").read_text(), "+jq:amd64 1.7\n")

        expected.write_text("^tree:amd64 \n^jq:amd64 \n")
        again = self.dir / "again"
        result = subprocess.run(["bash", str(self.script), "--expected", str(expected), str(a), str(b), str(again)],
                                env=self.env, capture_output=True, text=True, check=False)
        self.assertEqual(result.returncode, 0, result.stderr)

    def run_expected(self, a, b, text, out_name="out"):
        expected = self.dir / "expected"
        expected.write_text(text)
        return self.compare(a, b, "--expected", str(expected), out_name=out_name)

    def test_every_alternative_of_a_pattern_keeps_its_anchor(self):
        a = self.image("a", packages=(("bash", "5.2"), ("tree", "2.1")))
        b = self.image("b", packages=(("bash", "5.2"), ("jq", "1.7")))
        result, _ = self.run_expected(a, b, "^tree:amd64 |^jq:amd64 \n")
        self.assertEqual(result.returncode, 0, result.stderr)
        # An anchored pattern is not a substring match on the other alternative.
        result, out = self.run_expected(a, b, "^ree:amd64 |^q:amd64 \n", out_name="out2")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertEqual((out / "packages.unexplained").read_text(), "-tree:amd64 2.1\n+jq:amd64 1.7\n")

    def test_an_expected_file_with_no_pattern_allows_no_difference(self):
        a = self.image("a", packages=(("bash", "5.2"), ("tree", "2.1")))
        b = self.image("b", packages=(("bash", "5.2"),))
        for name, text in (("empty", ""), ("comments only", "# nothing is expected\n\n")):
            with self.subTest(name):
                result, out = self.run_expected(a, b, text)
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertEqual((out / "packages.unexplained").read_text(), "-tree:amd64 2.1\n")
                shutil.rmtree(out)
        same = self.image("c", packages=(("bash", "5.2"),))
        result, _ = self.run_expected(b, same, "")
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_a_pattern_that_is_not_a_regex_fails_rather_than_explains_nothing_missing(self):
        a = self.image("a", packages=(("bash", "5.2"), ("tree", "2.1")))
        b = self.image("b", packages=(("bash", "5.2"),))
        result, _ = self.run_expected(a, b, "^tree:amd64 \n[\n")
        self.assertEqual(result.returncode, 1)
        self.assertIn("not a regular expression", result.stderr)

    def test_a_line_of_content_that_looks_like_a_diff_header_is_a_change(self):
        a, b = self.image("a", etc={"motd": "-- old\n"}), self.image("b", etc={"motd": "++ new\n"})
        result, out = self.compare(a, b)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("| etc | 2 | 2 |", (out / "summary.md").read_text())

    def test_a_file_only_one_image_has_is_a_change_even_when_empty(self):
        a, b = self.image("a"), self.image("b", etc={"extra.conf": ""})
        result, out = self.compare(a, b)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("| etc | 1 | 1 |", (out / "summary.md").read_text())
        self.assertIn("Only in B:/etc", (out / "etc.unexplained").read_text())
        self.assertIn("extra.conf", (out / "etc.unexplained").read_text())
        expected = self.dir / "expected"
        expected.write_text("^something else\n")
        again = subprocess.run(["bash", str(self.script), "--expected", str(expected), str(a), str(b), str(self.dir / "o2")],
                               env=self.env, capture_output=True, text=True, check=False)
        self.assertEqual(again.returncode, 1)
        expected.write_text("extra\\.conf\n")
        third = subprocess.run(["bash", str(self.script), "--expected", str(expected), str(a), str(b), str(self.dir / "o3")],
                               env=self.env, capture_output=True, text=True, check=False)
        self.assertEqual(third.returncode, 0, third.stderr)

    def test_symlinks_are_compared_as_links_not_followed(self):
        a, b = self.image("a"), self.image("b")
        os.symlink("../run/systemd/resolve/stub-resolv.conf", self.dir / "a/fs/etc/resolv.conf")
        os.symlink("/run/other", self.dir / "b/fs/etc/resolv.conf")
        result, out = self.compare(a, b)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("resolv.conf", (out / "etc.unexplained").read_text())

    def test_only_a_package_that_is_installed_is_listed(self):
        a, b = self.image("a"), self.image("b")
        status = self.dir / "b/fs/var/lib/dpkg/status"
        status.write_text(status.read_text() + "Package: broken\nStatus: install reinstreq half-installed\nArchitecture: amd64\nVersion: 1\n\n")
        result, out = self.compare(a, b)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((out / "packages.diff").read_text(), "")

    def test_a_grub_drop_in_only_the_guest_has_is_compared(self):
        a, b = self.image("a"), self.image("b")
        (self.dir / "b/fs/etc/default/grub.d/60-guest-only.cfg").write_text("GRUB_GFXPAYLOAD_LINUX=text\n")
        result, out = self.compare(a, b)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("+GRUB_GFXPAYLOAD_LINUX=text", (out / "boot.diff").read_text())

    def test_refuses_an_existing_out_and_a_missing_disk(self):
        a = self.image("a")
        (self.dir / "out").mkdir()
        result, _ = self.compare(a, a)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("already exists", result.stderr)
        result = subprocess.run(["bash", str(self.script), str(a), str(self.dir / "none.qcow2"), str(self.dir / "o2")],
                                env=self.env, capture_output=True, text=True, check=False)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("no such disk", result.stderr)


if __name__ == "__main__":
    unittest.main()
