#!/usr/bin/env python3
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
"""Exercise the macOS stock-builder driver and its guest script, with a mock VM."""
import fcntl
import json
import os
from pathlib import Path
import pty
import select
import shutil
import signal
import subprocess
import tempfile
import time
import unittest

HERE = Path(__file__).parent
SCRIPT = HERE / "build-packages-stock.sh"
BASH = shutil.which("bash")

# Plays nixpkgs' stock builder: prints the console autologin, reads the lines
# typed on its serial console (stdin), and runs the real stock-guest.sh for the
# line that starts a build, against $TMPDIR/xchg, the directory QEMU shares as
# /tmp/xchg. The guest's `systemctl poweroff` signals it to exit.
MOCK_VM = r'''#!/usr/bin/env python3
import json, os, re, signal, subprocess, sys, time
from pathlib import Path

root = Path(os.environ["TEST_ROOT"])
xchg = Path(os.environ["TMPDIR"]) / "xchg"

def event(*item):
    with open(os.environ["TEST_EVENTS"], "a") as f:
        f.write(json.dumps(list(item)) + "\n")

boots = root / "boots"
boot = int(boots.read_text()) + 1 if boots.exists() else 1
boots.write_text(str(boot))
mask = os.umask(0)
os.umask(mask)
event("umask", oct(mask))
disk = Path(os.environ["NIX_DISK_IMAGE"])
event("boot", boot, {k: os.environ.get(k) for k in ("KEYS", "NIX_DISK_IMAGE", "USE_TMPDIR", "QEMU_NET_OPTS")},
      disk.exists(), os.getpid())
disk.touch()
event("share", {p.name: oct(p.stat().st_mode & 0o777) for p in (xchg, *xchg.iterdir())})
if os.environ.get("BOOT_FAIL"):
    print("Kernel panic", flush=True)
    sys.exit(1)
time.sleep(float(os.environ.get("LOGIN_DELAY", "0")))
print("<<< Welcome to NixOS >>>\nnixos login: builder (automatic login)", flush=True)

guest = None
powering_off = False

def poweroff(*_):
    # Once, whether the guest or the console asks first. As a shutdown does,
    # it lets the guest's processes finish for a moment before killing them.
    global powering_off
    if powering_off:
        return
    powering_off = True
    if guest is not None:
        try:
            guest.wait(timeout=2)
        except subprocess.TimeoutExpired:
            os.killpg(guest.pid, signal.SIGKILL)
    event("poweroff")
    sys.exit(0)

signal.signal(signal.SIGUSR1, poweroff)
# The guest does not inherit the host's environment; only the test's knobs cross.
guest_env = {k: v for k, v in os.environ.items() if k.startswith(("TEST_", "GUEST_"))} | {
    "PATH": f"{root / 'guest-bin'}:{os.environ['GUEST_PATH']}",
    "HOME": str(root / "guest-home"),
    "NKE_XCHG": str(xchg),
    "MOCK_VM_PID": str(os.getpid()),
}
for line in sys.stdin:
    line = line.rstrip("\n")
    event("console", line)
    if line == "systemctl poweroff":
        poweroff()
    m = re.fullmatch(r"bash /tmp/xchg/(run-(\S+)\.sh) (\S+) &", line)
    if not m or os.environ.get("NO_START"):
        continue
    assert m.group(2) == m.group(3), line
    if os.environ.get("GUEST_CRASH"):
        (xchg / f"started-{m.group(3)}").touch()
        poweroff()
    guest = subprocess.Popen(["bash", str(xchg / m.group(1)), m.group(3)], env=guest_env,
                             start_new_session=True)
poweroff()
'''

# The guest's nix: `nix develop FLAKE --command CMD...` runs CMD.
GUEST_NIX = '''#!/usr/bin/env python3
import json, os, sys
args = sys.argv[1:]
with open(os.environ["TEST_EVENTS"], "a") as f:
    f.write(json.dumps(["guest-nix", *args]) + "\\n")
command = args[args.index("--command") + 1:]
os.execvp(command[0], command)
'''

GUEST_SYSTEMCTL = '''#!/usr/bin/env python3
import json, os, signal, sys
with open(os.environ["TEST_EVENTS"], "a") as f:
    f.write(json.dumps(["systemctl", *sys.argv[1:]]) + "\\n")
if not os.environ.get("GUEST_NO_POWEROFF"):
    os.kill(int(os.environ["MOCK_VM_PID"]), signal.SIGUSR1)
'''

# Stands in for the checkout's os-image/nix/build-guest.sh, which the guest runs.
FAKE_BUILD = '''#!/usr/bin/env bash
set -euo pipefail
echo "building packages"
{
  echo "ARCH=$ARCH VERSION=$VERSION SERIES=${NKE_TARGET_UBUNTU_SERIES:-unset} NGC_API_KEY=${NGC_API_KEY:-unset}"
  echo "CALICO=${CALICO_VERSIONS-unset} K8S=${K8S_VERSIONS-unset} OVN=${OVN_STREAMS-unset}"
  echo "IMDS=${IMDS_AGENT_FILE:-unset} ${IMDS_AGENT_SHA256:-unset} ${IMDS_AGENT_ARCH:-unset}"
  if [[ -n "${IMDS_AGENT_FILE:-}" ]]; then echo "IMDS content: $(<"$IMDS_AGENT_FILE")"; fi
  echo "REPO_ROOT=$REPO_ROOT ARTIFACTS_DIR=$ARTIFACTS_DIR"
  echo "share: $(cd "$NKE_XCHG" && echo *)"
  cat "$HOME/.config/containers/registries.conf" "$HOME/.config/containers/policy.json"
} >"$ARTIFACTS_DIR/build-env.txt"
if [[ -n "${GUEST_HANG:-}" ]]; then exec sleep 600; fi
if [[ -n "${GUEST_STATUS:-}" ]]; then echo "make: *** [Makefile:1: debs] Error 2" >&2; exit "$GUEST_STATUS"; fi
# A minimal published suite under debs/, and one staged file beside it.
printf conf >"$ARTIFACTS_DIR/00-dhcp-all.yaml"
mkdir -p "$ARTIFACTS_DIR/debs/dists/nvke-$VERSION" "$ARTIFACTS_DIR/debs/pool/main/n/nvke-agent"
printf release >"$ARTIFACTS_DIR/debs/dists/nvke-$VERSION/Release"
printf agent >"$ARTIFACTS_DIR/debs/pool/main/n/nvke-agent/nvke-agent_1.2.3_arm64.deb"
if [[ -z "${GUEST_NO_KEYRING:-}" ]]; then printf keyring >"$ARTIFACTS_DIR/debs/nvke-archive-keyring.gpg"; fi
'''

# What FAKE_BUILD returns, less build-env.txt.
GUEST_OUTPUT = {
    "00-dhcp-all.yaml": "conf",
    "debs/dists/nvke-v1.2.3/Release": "release",
    "debs/pool/main/n/nvke-agent/nvke-agent_1.2.3_arm64.deb": "agent",
    "debs/nvke-archive-keyring.gpg": "keyring",
}

SOURCE = [".gitignore", "os-image/nix/build-guest.sh", "tracked.txt", "untracked.txt"]


def setUpModule():
    # The app runs the driver with nixpkgs' bash; its named file descriptors need 4.1.
    # macOS's own bash is 3.2. The driver is a local build helper, so skip there
    # rather than fail; Linux runs these tests.
    major, minor = subprocess.run([BASH, "-c", 'echo "${BASH_VERSINFO[0]} ${BASH_VERSINFO[1]}"'],
                                  capture_output=True, text=True, check=True).stdout.split()
    if (int(major), int(minor)) < (4, 1):
        raise unittest.SkipTest(f"{BASH} is bash {major}.{minor}; these tests need bash 4.1 or later on PATH")


class StockDriverTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name).resolve()
        self.tools = self.root / "tools"
        self.tools.mkdir()
        self.events = self.root / "events"
        vm_bin = self.root / "vm/bin"
        vm_bin.mkdir(parents=True)
        self.write(vm_bin / "run-nixos-vm", MOCK_VM)
        guest_bin = self.root / "guest-bin"
        guest_bin.mkdir()
        self.write(guest_bin / "nix", GUEST_NIX)
        self.write(guest_bin / "systemctl", GUEST_SYSTEMCTL)
        self.write(self.tools / "nix", '''#!/usr/bin/env python3
import json, os, sys
with open(os.environ["TEST_EVENTS"], "a") as f:
    f.write(json.dumps(["nix", *sys.argv[1:]]) + "\\n")
if os.environ.get("NIX_FAIL"):
    print("error: a 'aarch64-linux' with features {} is required", file=sys.stderr)
    sys.exit(1)
print(os.environ["TEST_ROOT"] + "/vm")
''')
        self.write(self.tools / "flock", '''#!/usr/bin/env python3
import fcntl, sys
fcntl.flock(int(sys.argv[-1]), fcntl.LOCK_EX | fcntl.LOCK_NB)
''')
        self.repo = self.root / "checkout"
        self.repo.mkdir()
        self.git("init", "-q")
        (self.repo / ".gitignore").write_text("ignored.txt\n")
        (self.repo / "tracked.txt").write_text("t")
        (self.repo / "deleted.txt").write_text("d")
        (self.repo / "os-image/nix").mkdir(parents=True)
        self.write(self.repo / "os-image/nix/build-guest.sh", FAKE_BUILD)
        self.git("add", ".")
        # The developer's own config must not sign this commit.
        self.git("-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false",
                 "commit", "-qm", "init")
        (self.repo / "deleted.txt").unlink()
        (self.repo / "untracked.txt").write_text("u")
        (self.repo / "ignored.txt").write_text("i")
        self.output = self.root / "output"
        self.state = self.root / "state with spaces"
        self.env = {k: v for k, v in os.environ.items() if not k.startswith("GUEST_")} | {
            "PATH": f"{self.tools}:{os.environ['PATH']}",
            "GUEST_PATH": os.environ["PATH"],
            "TEST_ROOT": str(self.root),
            "TEST_EVENTS": str(self.events),
            "arch": "arm64",
            "vm_drv": "/nix/store/stock-vm.drv",
            "vm_program": "run-nixos-vm",
            "guest_script": str(HERE / "stock-guest.sh"),
            "NKE_BUILDER_STATE_DIR": str(self.state),
            "NKE_BUILDER_BOOT_TIMEOUT": "5",
            "NKE_BUILDER_START_TIMEOUT": "3",
            "VERSION": "v1.2.3",
        }
        for name in ("NGC_API_KEY", "K8S_VERSIONS", "NKE_TARGET_UBUNTU_SERIES", "IMDS_AGENT_FILE",
                     "IMDS_AGENT_SHA256", "IMDS_AGENT_ARCH", "QEMU_NET_OPTS"):
            self.env.pop(name, None)

    def write(self, path, text):
        path.write_text(text)
        path.chmod(0o755)

    def git(self, *args):
        subprocess.run(["git", "-C", str(self.repo), *args], check=True)

    def driver_args(self):
        return [BASH, str(SCRIPT), "--source", str(self.repo), "--output", str(self.output)]

    def run_driver(self, *args, umask=None, **env):
        command = [BASH, str(SCRIPT), *args] if args else self.driver_args()
        return subprocess.run(command, env=self.env | env, text=True, capture_output=True, timeout=60,
                              preexec_fn=None if umask is None else lambda: os.umask(umask))

    def event_list(self):
        if not self.events.exists():
            return []
        return [json.loads(line) for line in self.events.read_text().splitlines()]

    def boots(self):
        return [e for e in self.event_list() if e[0] == "boot"]

    def console(self):
        return [e[1] for e in self.event_list() if e[0] == "console"]

    def assert_vm_exited(self):
        boots = self.boots()
        self.assertTrue(boots)
        for boot in boots:
            with self.assertRaises(ProcessLookupError):
                os.kill(boot[4], 0)

    def assert_powered_off(self):
        self.assertIn(["poweroff"], self.event_list())
        self.assert_vm_exited()

    def guest_source(self):
        """The files the guest unpacked from the source tarball."""
        src = self.root / "guest-home/nvke-build/src"
        return sorted(str(p.relative_to(src)) for p in src.rglob("*") if p.is_file())

    def output_files(self):
        """Each file under --output, by relative path, with its content."""
        return {str(p.relative_to(self.output)): p.read_text() for p in self.output.rglob("*") if p.is_file()}

    def wait_for_event(self, name, timeout=20):
        deadline = time.time() + timeout
        while time.time() < deadline and not any(e[0] == name for e in self.event_list()):
            time.sleep(0.1)

    def test_forwards_ovn_and_kubernetes_overrides_but_not_calico(self):
        result = self.run_driver(K8S_VERSIONS="1.37.4", OVN_STREAMS="2.4.2", CALICO_VERSIONS="3.30.1")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        guest = (self.output / "build-env.txt").read_text()
        self.assertIn("CALICO=unset K8S=1.37.4 OVN=2.4.2", guest)

    def test_build_returns_artifacts_and_keeps_unrelated_output(self):
        (self.output / "debs").mkdir(parents=True)
        (self.output / "debs/stale.deb").write_text("old")
        (self.output / "unrelated.txt").write_text("keep")
        # Callers' files are not cleaned, even one an older build left there.
        (self.output / "nvke-agent.deb").write_text("old")
        # The guest's previous build tree is replaced, not reused.
        guest_stale = self.root / "guest-home/nvke-build/artifacts/debs/guest-stale.deb"
        guest_stale.parent.mkdir(parents=True)
        guest_stale.write_text("old")
        result = self.run_driver()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        returned = self.output_files()
        self.assertIn("ARCH=arm64", returned.pop("build-env.txt"))
        self.assertEqual(returned, GUEST_OUTPUT | {"unrelated.txt": "keep", "nvke-agent.deb": "old"})
        self.assertIn("building packages", result.stdout)
        self.assertIn(["systemctl", "poweroff"], self.event_list())
        # Secrets and sources do not outlive the run.
        self.assertFalse((self.state / "stock/runtime").exists())

    def test_vm_has_no_forwarded_port_and_a_persistent_disk(self):
        self.run_driver(QEMU_NET_OPTS="hostfwd=tcp:127.0.0.1:31022-:22")
        boots = self.boots()
        self.assertTrue(boots)
        for boot in boots:
            self.assertIsNone(boot[2]["QEMU_NET_OPTS"])
            self.assertEqual(boot[2]["NIX_DISK_IMAGE"], str(self.state / "stock/root.qcow2"))
            self.assertEqual(boot[2]["USE_TMPDIR"], "1")
            self.assertTrue(Path(boot[2]["KEYS"]).is_dir())
        # The build runs in the background, so the console can still power the guest off.
        starts = [line for line in self.console() if line.startswith("bash /tmp/xchg/run-")]
        self.assertTrue(starts)
        for line in starts:
            self.assertTrue(line.endswith(" &"), line)

    def test_guest_can_read_the_share_under_a_restrictive_umask(self):
        # The launcher copies the host's CA bundle into the share, and the guest
        # reads every file there as another user.
        result = self.run_driver(*self.driver_args()[2:], umask=0o077)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        umasks = [e[1] for e in self.event_list() if e[0] == "umask"]
        self.assertTrue(umasks)
        self.assertEqual(set(umasks), {"0o22"})
        shares = [e[1] for e in self.event_list() if e[0] == "share"]
        self.assertTrue(shares)
        for share in shares:
            self.assertEqual(share.pop("xchg"), "0o777")
            self.assertEqual(sorted(name.split("-")[0] for name in share), ["env", "run", "src"])
            self.assertEqual(set(share.values()), {"0o644"})

    def test_check_realizes_the_vm_without_booting(self):
        result = self.run_driver("--check")
        self.assertEqual(result.returncode, 0, result.stderr)
        # The link is a GC root, so a garbage collection during a run cannot
        # delete the guest.
        self.assertIn(["nix", "build", "--out-link", str(self.state / "stock/vm"),
                       "--print-out-paths", "/nix/store/stock-vm.drv^out"], self.event_list())
        self.assertEqual(self.boots(), [])

    def test_uncached_guest_fails_with_guidance(self):
        result = self.run_driver(NIX_FAIL="1")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("binary cache", result.stderr)
        self.assertIn("os-image/nix/README.md", result.stderr)
        self.assertEqual(self.boots(), [])

    def test_guest_builds_in_the_checkouts_devshell(self):
        result = self.run_driver()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        work = self.root / "guest-home/nvke-build"
        self.assertIn(["--extra-experimental-features", "nix-command flakes", "develop",
                       f"{work}/src/os-image#package-build",
                       "--command", "bash", f"{work}/src/os-image/nix/build-guest.sh"],
                      [e[1:] for e in self.event_list() if e[0] == "guest-nix"])
        seen = (self.output / "build-env.txt").read_text()
        self.assertIn(f"REPO_ROOT={work}/src ARTIFACTS_DIR={work}/artifacts", seen)
        self.assertIn('unqualified-search-registries = ["docker.io"]', seen)
        self.assertIn('"insecureAcceptAnything"', seen)

    def test_guest_failure_leaves_output_untouched_and_names_the_log(self):
        (self.output / "debs").mkdir(parents=True)
        (self.output / "debs/nvke-archive-keyring.gpg").write_text("previous")
        result = self.run_driver(GUEST_STATUS="2")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("status 2", result.stderr)
        self.assertEqual(self.output_files(), {"debs/nvke-archive-keyring.gpg": "previous"})
        log = self.state / "stock/build.log"
        self.assertIn(str(log), result.stderr)
        self.assertIn("Error 2", log.read_text())
        self.assertIn(["systemctl", "poweroff"], self.event_list())

    def test_guest_that_dies_mid_build_names_only_the_console(self):
        # An earlier run's log is not this run's.
        (self.state / "stock").mkdir(parents=True)
        (self.state / "stock/build.log").write_text("an earlier run\n")
        result = self.run_driver(GUEST_CRASH="1")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("no status", result.stderr)
        self.assertIn(str(self.state / "stock/console.log"), result.stderr)
        self.assertNotIn("build.log", result.stderr)
        self.assertEqual(self.output_files(), {})

    def test_missing_artifacts_leave_output_untouched(self):
        (self.output / "debs").mkdir(parents=True)
        (self.output / "debs/previous.deb").write_text("previous")
        # The guest returns everything else, which must not reach --output either.
        result = self.run_driver(GUEST_NO_KEYRING="1")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("returned no debs/nvke-archive-keyring.gpg", result.stderr)
        self.assertEqual(self.output_files(), {"debs/previous.deb": "previous"})

    def test_boot_failure_fails_and_keeps_the_disk(self):
        disk = self.state / "stock/root.qcow2"
        disk.parent.mkdir(parents=True)
        disk.write_text("warm disk")
        result = self.run_driver(BOOT_FAIL="1")
        self.assertNotEqual(result.returncode, 0)
        self.assert_vm_exited()
        self.assertIn("console login", result.stderr)
        self.assertIn(str(self.state / "stock/console.log"), result.stderr)
        self.assertEqual(disk.read_text(), "warm disk")

    def test_lost_console_line_times_out_and_powers_off(self):
        result = self.run_driver(NO_START="1")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("did not start", result.stderr)
        self.assert_powered_off()

    def test_guest_that_does_not_power_off_is_stopped(self):
        # The guest wrote its status, but its own poweroff failed.
        result = self.run_driver(GUEST_NO_POWEROFF="1")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual((self.output / "debs/nvke-archive-keyring.gpg").read_text(), "keyring")
        self.assert_powered_off()

    def test_signal_mid_build_powers_the_guest_off_from_the_console(self):
        proc = subprocess.Popen(self.driver_args(), env=self.env | {"GUEST_HANG": "1"},
                                text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        self.wait_for_event("guest-nix")
        proc.send_signal(signal.SIGTERM)
        out, err = proc.communicate(timeout=30)
        self.assertEqual(proc.returncode, 143, out + err)
        self.assert_powered_off()
        self.assertFalse((self.state / "stock/runtime").exists())

    def test_signal_before_the_log_stream_is_recorded_stops_it(self):
        # Too short a window to hit from outside, so a copy of the driver signals
        # itself there. A log stream left running would hold its output pipes open.
        launch = "\n  tail_pid=$!\n"
        script = self.root / SCRIPT.name
        script.write_text(SCRIPT.read_text().replace(launch, "\n  kill -TERM $$" + launch))
        self.addCleanup(subprocess.run, ["pkill", "-f", f"{self.state}/stock/runtime/xchg/log-"])
        proc = subprocess.Popen([BASH, str(script), *self.driver_args()[2:]], env=self.env | {"GUEST_HANG": "1"},
                                text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        out, err = proc.communicate(timeout=30)
        self.assertEqual(proc.returncode, 143, out + err)
        self.assert_powered_off()
        self.assertFalse((self.state / "stock/runtime").exists())

    def test_signal_while_booting_stops_qemu(self):
        # Before the guest logs in, its console cannot power it off.
        proc = subprocess.Popen(self.driver_args(), env=self.env | {"LOGIN_DELAY": "30",
                                                                   "NKE_BUILDER_BOOT_TIMEOUT": "60"},
                                text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        self.wait_for_event("boot")
        proc.send_signal(signal.SIGTERM)
        out, err = proc.communicate(timeout=30)
        self.assertEqual(proc.returncode, 143, out + err)
        self.assert_vm_exited()
        self.assertEqual(self.console(), [])
        self.assertFalse((self.state / "stock/runtime").exists())

    def test_ctrl_c_on_a_terminal_mid_build_powers_the_guest_off(self):
        # A terminal sends Ctrl-C to its whole foreground process group, not
        # only to the driver, so this runs the driver on one, as a person does.
        self.output.mkdir()
        (self.output / "previous.deb").write_text("previous")
        pid, fd = pty.fork()
        if pid == 0:
            try:
                os.execve(BASH, self.driver_args(), self.env | {"GUEST_HANG": "1"})
            finally:
                os._exit(127)
        out, status, sent = b"", None, False
        deadline = time.time() + 60
        while status is None and time.time() < deadline:
            if not sent and any(e[0] == "guest-nix" for e in self.event_list()):
                time.sleep(1.5)  # into the wait for the guest's status
                os.write(fd, b"\x03")
                sent = True
            if select.select([fd], [], [], 0.1)[0]:
                try:
                    out += os.read(fd, 4096)
                except OSError:
                    pass
            done, wait_status = os.waitpid(pid, os.WNOHANG)
            if done:
                status = os.waitstatus_to_exitcode(wait_status)
        if status is None:
            os.kill(pid, signal.SIGKILL)
            os.waitpid(pid, 0)
        os.close(fd)
        out = out.decode(errors="replace")
        self.assertTrue(sent, out)
        self.assertEqual(status, 130, out)
        self.assertNotIn("Packages returned", out)
        self.assert_powered_off()
        self.assertEqual(sorted(p.name for p in self.output.iterdir()), ["previous.deb"])
        self.assertFalse((self.state / "stock/runtime").exists())

    def test_secret_goes_through_the_env_file_not_the_console(self):
        result = self.run_driver(NGC_API_KEY="example-secret", NKE_TARGET_UBUNTU_SERIES="26.04")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        seen = (self.output / "build-env.txt").read_text()
        self.assertIn("ARCH=arm64 VERSION=v1.2.3 SERIES=26.04 NGC_API_KEY=example-secret", seen)
        # The guest deletes the env file before the build starts.
        self.assertIn("share: ", seen)
        self.assertNotRegex(seen, r"(?m)^share:.*env-")
        self.assertFalse(any("example-secret" in line for line in self.console()))
        self.assertNotIn("example-secret", (self.state / "stock/console.log").read_text())
        self.assertNotIn("example-secret", (self.state / "stock/build.log").read_text())

    def test_imds_agent_file_goes_through_the_share(self):
        agent = self.root / "materials/imds-agent"
        agent.parent.mkdir()
        agent.write_text("imds binary")
        result = self.run_driver(IMDS_AGENT_FILE=str(agent), IMDS_AGENT_SHA256="a" * 64, IMDS_AGENT_ARCH="arm64")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        seen = (self.output / "build-env.txt").read_text()
        self.assertIn(f"IMDS={self.state}/stock/runtime/xchg/imds-agent-", seen)
        self.assertIn(f" {'a' * 64} arm64\n", seen)
        self.assertIn("IMDS content: imds binary", seen)

    def test_missing_imds_agent_file_fails_before_boot(self):
        result = self.run_driver(IMDS_AGENT_FILE=str(self.root / "missing"))
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("missing regular IMDS input file", result.stderr)
        self.assertEqual(self.boots(), [])

    def test_source_tarball_has_tracked_and_untracked_files_only(self):
        result = self.run_driver()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.guest_source(), SOURCE)

    def test_nested_repository_is_not_archived(self):
        # Git lists an untracked repository, such as a worktree kept inside the
        # checkout, as one directory; its files, ignored ones included, stay out.
        nested = self.repo / "nested"
        subprocess.run(["git", "init", "-q", str(nested)], check=True)
        (nested / ".gitignore").write_text("secret.env\n")
        (nested / "secret.env").write_text("NGC_API_KEY=nested-secret\n")
        (nested / "file.txt").write_text("n")
        result = self.run_driver()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.guest_source(), SOURCE)

    def test_failed_file_listing_stops_before_boot(self):
        self.write(self.tools / "git", f"""#!/bin/sh
for arg in "$@"; do
  if [ "$arg" = ls-files ]; then echo "fatal: index file corrupt" >&2; exit 128; fi
done
exec {shutil.which("git")} "$@"
""")
        result = self.run_driver()
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(self.boots(), [])

    def test_output_inside_the_builder_state_is_refused(self):
        # The runtime directory is deleted at exit, and the rest is the VM's.
        output = self.state / "stock/runtime/artifacts"
        result = self.run_driver("--source", str(self.repo), "--output", str(output))
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("outside the stock builder's state", result.stderr)
        self.assertEqual(self.boots(), [])

    def test_output_holding_the_checkout_is_refused(self):
        # The output's files are not archived, so the guest would get no source.
        for output in (self.repo, self.root):
            with self.subTest(output=output.name):
                result = self.run_driver("--source", str(self.repo), "--output", str(output))
                self.assertEqual(result.returncode, 2, result.stdout + result.stderr)
                self.assertIn("must not hold the checkout", result.stderr)
                self.assertEqual(self.boots(), [])

    def test_builder_directories_inside_the_checkout_are_not_archived(self):
        # The README's example writes its output inside the checkout.
        output = self.repo / "artifacts/arm64"
        output.mkdir(parents=True)
        (output / "previous.deb").write_text("previous")
        result = self.run_driver("--source", str(self.repo), "--output", str(output),
                                 NKE_BUILDER_STATE_DIR=str(self.repo / "builder-state"))
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.guest_source(), SOURCE)

    def test_concurrent_run_fails_fast(self):
        lock_path = self.state / "stock/build.lock"
        lock_path.parent.mkdir(parents=True)
        with open(lock_path, "w") as held:
            fcntl.flock(held, fcntl.LOCK_EX)
            result = self.run_driver()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("already in use", result.stderr)
        self.assertEqual(self.event_list(), [])

    def test_stale_runtime_from_a_hard_stop_is_replaced(self):
        stale = self.state / "stock/runtime/xchg"
        stale.mkdir(parents=True)
        (stale / "env-old.sh").write_text("export NGC_API_KEY=old-secret\n")
        (self.state / "stock/console.in").write_text("not a fifo")
        result = self.run_driver()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        shares = [e[1] for e in self.event_list() if e[0] == "share"]
        self.assertTrue(shares)
        for share in shares:
            self.assertNotIn("env-old.sh", share)
        self.assertFalse((self.state / "stock/runtime").exists())

    def test_timeout_must_be_whole_seconds(self):
        result = self.run_driver(NKE_BUILDER_BOOT_TIMEOUT="15m")
        self.assertEqual(result.returncode, 2, result.stdout + result.stderr)
        self.assertIn("whole seconds", result.stderr)
        self.assertEqual(self.event_list(), [])

    def test_output_is_required_unless_checking(self):
        result = self.run_driver("--source", str(self.repo))
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("--output", result.stderr)
        self.assertEqual(self.boots(), [])


if __name__ == "__main__":
    unittest.main()
