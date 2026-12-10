#!/usr/bin/env python3
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
"""Exercise run-packer-build.sh's snapshot probe and mirror-abort restart.

Packer, QEMU and curl are stubs: no VM boots and nothing is downloaded. The
stub installer "aborts" by writing the subiquity message to the console log and
then hanging, so the tests also prove the wrapper stops a Packer that would
otherwise wait out its SSH timeout.
"""
import os
import shutil
import stat
import subprocess
import tempfile
import time
import unittest
from pathlib import Path

PACKER_DIR = Path(__file__).resolve().parents[1]
MIRROR = "finish: subiquity/apply_autoinstall_config: aborting install since no mirror is usable"
APT_FAILED = "finish:  subiquity/ErrorReporter/1796835322.777386189.install_fail/add_info: written to /var/crash/x.crash"
PROMPT = "An error occurred. Press enter to start a shell"


class RunPackerBuildTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name).resolve()
        packer_dir = self.root / "packer"
        scripts = packer_dir / "scripts"
        scripts.mkdir(parents=True)
        for name in ("run-packer-build.sh", "qemu-arch.sh"):
            shutil.copy2(PACKER_DIR / "scripts" / name, scripts / name)
        shutil.copy2(PACKER_DIR / "variables.pkr.hcl", packer_dir / "variables.pkr.hcl")
        self.script = scripts / "run-packer-build.sh"
        self.logs = self.root / "build-logs"
        self.logs.mkdir()
        self.console = self.logs / "non-fde-install-console.log"
        self.packer_log = self.logs / "packer-non-fde.log"
        self.events = self.root / "events.log"
        self.curl_log = self.root / "curl.log"
        self.bin = self.root / "bin"
        self.bin.mkdir()
        (self.root / "code.fd").touch()
        (self.root / "vars.fd").touch()
        self.executable("qemu-system-x86_64", "#!/bin/sh\nexit 0\n")
        self.executable("sudo", "#!/bin/sh\nexit 0\n")
        self.executable(
            "packer",
            f"""#!/bin/sh
count_file="${{EVENTS}}.count"
n="$(cat "${{count_file}}" 2>/dev/null || echo 0)"
n=$((n + 1))
echo "${{n}}" > "${{count_file}}"
echo "run ${{n}}" >> "${{EVENTS}}"
echo "packer log ${{n}}" >> "${{PACKER_LOG_PATH}}"
if [ "${{n}}" -le "${{MIRROR_ABORTS:-0}}" ]; then
  echo "${{ABORT_LINE}}" >> "${{CONSOLE}}"
  exec sleep 120
fi
if [ -n "${{PACKER_FAILS:-}}" ]; then
  exit 1
fi
sleep 1
exit 0
""",
        )
        self.executable(
            "curl",
            """#!/bin/sh
count_file="${CURL_LOG}.count"
n="$(cat "${count_file}" 2>/dev/null || echo 0)"
n=$((n + 1))
echo "${n}" > "${count_file}"
for last; do :; done
echo "${last}" >> "${CURL_LOG}"
if [ "${n}" -le "${CURL_FAILS:-0}" ]; then
  exit 22
fi
for at in $(echo "${CURL_FAIL_AT:-}" | tr , " "); do
  if [ "${n}" -eq "${at}" ]; then exit 22; fi
done
exit 0
""",
        )
        self.env = os.environ.copy()
        self.env.update(
            PATH=f"{self.bin}:{self.env['PATH']}",
            ARCH="amd64",
            OVMF_CODE=str(self.root / "code.fd"),
            OVMF_VARS_TEMPLATE=str(self.root / "vars.fd"),
            PACKER_LOG_PATH=str(self.packer_log),
            EVENTS=str(self.events),
            CONSOLE=str(self.console),
            CURL_LOG=str(self.curl_log),
            WATCH_SECONDS="0.1",
            INSTALLER_BACKOFF_SECONDS="0",
            PREFLIGHT_STREAK="1",
            ABORT_LINE=MIRROR,
            PREFLIGHT_DELAY="0",
            PREFLIGHT_RETRY_DELAY="0",
            PREFLIGHT_ATTEMPTS="4",
            UBUNTU_RELEASE="24.04.5",
        )
        for name in ("UBUNTU_SNAPSHOT", "UBUNTU_SNAPSHOT_BASE_URL", "INSTALLER_ATTEMPTS"):
            self.env.pop(name, None)

    def executable(self, name, text):
        path = self.bin / name
        path.write_text(text, encoding="utf-8")
        path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)

    def run_script(self, **extra):
        env = {**self.env, **extra}
        started = time.monotonic()
        result = subprocess.run(
            [str(self.script), "packer", "build", "-only=nvke-node-non-fde.qemu.nvke-non-fde", "template.pkr.hcl"],
            env=env,
            capture_output=True,
            text=True,
            timeout=90,
        )
        result.elapsed = time.monotonic() - started
        return result

    def packer_runs(self):
        return self.events.read_text().count("run ") if self.events.exists() else 0

    def curl_calls(self):
        return self.curl_log.read_text().splitlines() if self.curl_log.exists() else []

    def test_a_build_with_no_mirror_problem_runs_once(self):
        result = self.run_script()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.packer_runs(), 1)

    def test_a_mirror_abort_stops_packer_and_the_next_build_succeeds(self):
        result = self.run_script(MIRROR_ABORTS="1")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.packer_runs(), 2)
        self.assertIn("the installer gave up (no mirror is usable); stopping Packer", result.stderr)
        # The hanging first build was stopped, not waited out.
        self.assertLess(result.elapsed, 60)
        # Its log is kept beside the second attempt's.
        kept = self.logs / "packer-non-fde.installer-failed-1.log"
        self.assertIn("packer log 1", kept.read_text())
        self.assertIn("packer log 2", self.packer_log.read_text())

    def test_the_console_of_a_failed_attempt_does_not_stop_the_next_one(self):
        # The second build outlives several watcher polls; a stale message
        # from the first would kill it and fail the third attempt count.
        result = self.run_script(MIRROR_ABORTS="1")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.packer_runs(), 2)

    def test_it_gives_up_after_the_attempt_limit(self):
        result = self.run_script(MIRROR_ABORTS="9", INSTALLER_ATTEMPTS="3")
        self.assertEqual(result.returncode, 1)
        self.assertEqual(self.packer_runs(), 3)
        self.assertIn("the installer failed in 3 builds", result.stderr)

    def test_another_failure_is_not_retried(self):
        result = self.run_script(PACKER_FAILS="1")
        self.assertEqual(result.returncode, 1)
        self.assertEqual(self.packer_runs(), 1)

    def test_the_probe_reads_the_pinned_snapshot_for_the_release(self):
        result = self.run_script()
        self.assertEqual(result.returncode, 0, result.stderr)
        calls = self.curl_calls()
        # Four suites, each its InRelease and the two index files apt fetches.
        self.assertEqual(len(calls), 12)
        for suite in ("noble", "noble-updates", "noble-backports", "noble-security"):
            for path in ("InRelease", "main/binary-amd64/Packages.xz", "universe/binary-amd64/Packages.xz"):
                self.assertTrue(
                    any(c.startswith("https://snapshot.ubuntu.com/ubuntu/") and c.endswith(f"/dists/{suite}/{path}") for c in calls),
                    f"{suite}/{path}",
                )

    def test_the_probe_follows_the_environment_override(self):
        result = self.run_script(
            UBUNTU_RELEASE="26.04.1",
            UBUNTU_SNAPSHOT="20260101T000000Z",
            UBUNTU_SNAPSHOT_BASE_URL="https://mirror.example/ubuntu",
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("https://mirror.example/ubuntu/20260101T000000Z/dists/resolute-security/InRelease", self.curl_calls())

    def test_a_slow_snapshot_is_waited_for_before_the_build_starts(self):
        result = self.run_script(CURL_FAILS="2")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertGreater(len(self.curl_calls()), 12)
        self.assertEqual(self.packer_runs(), 1)
        self.assertIn("snapshot is not answering cleanly", result.stderr)

    def test_an_unavailable_snapshot_still_starts_the_build(self):
        result = self.run_script(CURL_FAILS="9999", PREFLIGHT_ATTEMPTS="3")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.packer_runs(), 1)
        self.assertIn("starting the build anyway", result.stderr)

    def test_an_archive_build_does_not_probe_the_snapshot(self):
        result = self.run_script(UBUNTU_SOURCE="archive", CURL_FAILS="9999", PREFLIGHT_STRICT="1")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.curl_calls(), [])
        self.assertEqual(self.packer_runs(), 1)

    def test_strict_mode_stops_before_a_vm_boots(self):
        result = self.run_script(CURL_FAILS="9999", PREFLIGHT_ATTEMPTS="3", PREFLIGHT_STRICT="1")
        self.assertEqual(result.returncode, 1)
        self.assertEqual(self.packer_runs(), 0)
        self.assertIn("did not answer cleanly in 3 checks", result.stderr)

    def test_an_unknown_release_skips_the_probe(self):
        result = self.run_script(UBUNTU_RELEASE="30.04.1", CURL_FAILS="9999")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.curl_calls(), [])

    def test_an_apt_update_failure_in_the_installer_is_stopped_and_retried(self):
        # The common failure: `apt-get update` in the target exits 100 and
        # subiquity writes an install_fail crash report, with no mirror message.
        result = self.run_script(MIRROR_ABORTS="1", ABORT_LINE=APT_FAILED)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.packer_runs(), 2)
        self.assertIn("the installer gave up (install_fail)", result.stderr)
        self.assertLess(result.elapsed, 60)

    def test_the_installers_give_up_prompt_is_stopped_and_retried(self):
        result = self.run_script(MIRROR_ABORTS="1", ABORT_LINE=PROMPT)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.packer_runs(), 2)

    def test_a_good_round_does_not_count_after_a_bad_one(self):
        # Two good rounds in a row are needed; call 13 is the first of round 2.
        result = self.run_script(PREFLIGHT_STREAK="2", CURL_FAIL_AT="13")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(len(self.curl_calls()), 12 + 1 + 12 + 12)
        self.assertEqual(self.packer_runs(), 1)

    def test_a_denied_kvm_is_still_retried_once(self):
        self.executable(
            "packer",
            """#!/bin/sh
count_file="${EVENTS}.count"
n="$(cat "${count_file}" 2>/dev/null || echo 0)"
n=$((n + 1))
echo "${n}" > "${count_file}"
echo "run ${n}" >> "${EVENTS}"
if [ "${n}" -eq 1 ]; then
  echo "Qemu stderr: Could not access KVM kernel module: Permission denied" >> "${PACKER_LOG_PATH}"
  exit 1
fi
exit 0
""",
        )
        result = self.run_script()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.packer_runs(), 2)
        self.assertTrue((self.logs / "packer-non-fde.kvm-denied.log").exists())


if __name__ == "__main__":
    unittest.main()
