#!/usr/bin/env python3
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
"""Exercise the Linux package-VM driver, with a stub VM, SSH and rsync."""
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import unittest

HERE = Path(__file__).parent
SCRIPT = HERE / "build-packages.sh"
BASH = shutil.which("bash")
RSYNC = shutil.which("rsync")

# Plays the package VM: it runs until nke-builder-ssh powers it off.
LAUNCHER = '''#!/bin/sh
echo "builder console"
echo $$ >"$TEST_ROOT/vm.pid"
exec sleep 600
'''

# Plays nke-builder-ssh: the guest answers once the VM runs. The guest's build
# does nothing; each test fills the guest's output itself.
SSH = '''#!/bin/sh
case "$2" in
  true) test -s "$TEST_ROOT/vm.pid" ;;
  poweroff) kill "$(cat "$TEST_ROOT/vm.pid")" ;;
  'bash -s') cat >"$TEST_ROOT/guest-input.sh" ;;
esac
'''

# The guest's artifacts directory is the test's guest-output directory, so the
# real rsync copies it with the driver's own options. Uploads go nowhere.
RSYNC_STUB = r'''#!/usr/bin/env python3
import os, re, sys
args = sys.argv[1:]
if args[-1].startswith("root@127.0.0.1:"):
    if "--files-from=-" in args:
        sys.stdin.buffer.read()
    sys.exit(0)
artifacts = re.compile(r"root@127\.0\.0\.1:/root/nke-builds/[^/]+/artifacts/")
args = [os.environ["TEST_GUEST_OUT"] + "/" + arg[m.end():] if (m := artifacts.match(arg)) else arg for arg in args]
if any(arg.startswith("root@") for arg in args):
    sys.exit(f"stub rsync: unexpected remote path in {args}")
os.execv(os.environ["TEST_RSYNC"], ["rsync", *args])
'''

# macOS has neither flock nor timeout.
FLOCK = '''#!/usr/bin/env python3
import fcntl, sys
fcntl.flock(int(sys.argv[-1]), fcntl.LOCK_EX | fcntl.LOCK_NB)
'''

TIMEOUT = '''#!/bin/sh
shift
exec "$@"
'''

KEYRING = "debs/nvke-archive-keyring.gpg"
# The guest's output, less the keyring: a minimal published suite and one staged file.
RETURNED = {
    "00-dhcp-all.yaml": "conf",
    "debs/dists/nvke-v1.2.3/Release": "release",
    "debs/pool/main/n/nvke-agent/nvke-agent_1.2.3_arm64.deb": "agent",
}
# What the caller's --output already holds, an older build's nvke-agent.deb among it.
CALLER = {"unrelated.txt": "keep", "nvke-agent.deb": "old"}


def write(path, text, mode=0o644):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text)
    path.chmod(mode)


def files(root):
    """Each file under root, by relative path, with its content."""
    return {str(p.relative_to(root)): p.read_text() for p in root.rglob("*") if p.is_file()}


class PackageVMDriverTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name).resolve()
        tools = self.root / "tools"
        for name, text in (("nke-builder-ssh", SSH), ("rsync", RSYNC_STUB), ("flock", FLOCK), ("timeout", TIMEOUT)):
            write(tools / name, text, 0o755)
        launcher = self.root / "nke-builder-arm64"
        write(launcher, LAUNCHER, 0o755)
        repo = self.root / "checkout"
        write(repo / "tracked.txt", "t")
        for args in (("init", "-q"), ("add", "."),
                     # The developer's own config must not sign this commit.
                     ("-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false",
                      "commit", "-qm", "init")):
            subprocess.run(["git", "-C", str(repo), *args], check=True)
        self.guest_out = self.root / "guest-output"
        self.output = self.root / "output"
        for name, text in CALLER.items():
            write(self.output / name, text)
        write(self.output / "debs/stale.deb", "old")
        self.state = self.root / "state with spaces"
        self.env = {k: v for k, v in os.environ.items() if k != "IMDS_AGENT_FILE"} | {
            "PATH": f"{tools}:{os.environ['PATH']}",
            "TEST_ROOT": str(self.root),
            "TEST_GUEST_OUT": str(self.guest_out),
            "TEST_RSYNC": RSYNC,
            # What the flake prepends to the script.
            "arch": "arm64",
            "launcher": str(launcher),
            "guest_script": str(HERE / "build-guest.sh"),
            "default_ssh_port": "5422",
            "NKE_BUILDER_STATE_DIR": str(self.state),
            "NKE_BUILDER_BOOT_TIMEOUT": "10",
            "VERSION": "v1.2.3",
        }
        self.command = [BASH, str(SCRIPT), "--source", str(repo), "--output", str(self.output)]

    def run_driver(self, guest_output):
        for name, text in guest_output.items():
            write(self.guest_out / name, text)
        return subprocess.run(self.command, env=self.env, stdin=subprocess.DEVNULL, text=True,
                              capture_output=True, timeout=60)

    def test_returns_the_published_suite_and_keeps_the_callers_files(self):
        guest_output = RETURNED | {KEYRING: "keyring"}
        result = self.run_driver(guest_output)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        # debs/stale.deb is gone: debs/ is the guest's.
        self.assertEqual(files(self.output), guest_output | CALLER)

    def test_forwards_ovn_and_kubernetes_overrides_but_not_calico(self):
        self.env.update(K8S_VERSIONS="1.37.4", OVN_STREAMS="2.4.2", CALICO_VERSIONS="3.30.1")
        result = self.run_driver(RETURNED | {KEYRING: "keyring"})
        self.assertEqual(result.returncode, 0, result.stderr)
        guest = (self.root / "guest-input.sh").read_text()
        self.assertIn("export K8S_VERSIONS=1.37.4", guest)
        self.assertIn("export OVN_STREAMS=2.4.2", guest)
        self.assertNotIn("CALICO_VERSIONS", guest)
        self.assertNotIn("cni-calico", guest)

    def test_missing_keyring_fails_after_the_copy(self):
        result = self.run_driver(RETURNED)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn(KEYRING, result.stderr)
        log = re.search(rf"see ({re.escape(str(self.state))}/console-\S+\.log)$", result.stderr, re.M)
        self.assertIsNotNone(log, result.stderr)
        self.assertIn("builder console", Path(log[1]).read_text())
        # The driver copies first and checks after, so --output already holds the rest.
        self.assertEqual(files(self.output), RETURNED | CALLER)


if __name__ == "__main__":
    unittest.main()
