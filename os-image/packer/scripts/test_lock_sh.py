# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""lock.sh files only our own debs under spec inputs.

A build with PUBLISH_LOCKED=1 also leaves the locked Ubuntu debs and the rendered
metapackages in the pool. lock.sh must skip those (they are what the lock
resolved to) and still refuse a deb it cannot place. The fake docker stops the
script right after the pool walk, so no resolver runs.
"""

import os
from pathlib import Path
import re
import subprocess
import tempfile
import unittest

SCRIPT = Path(__file__).with_name("lock.sh")
LOCK = Path(__file__).resolve().parents[2] / "release" / "24.04.lock.yaml"
REACHED_DOCKER = 99


class LockPoolWalkTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        text = LOCK.read_text(encoding="utf-8")
        cls.ubuntu_deb = os.path.basename(re.search(r"origin: ubuntu,.*?filename: ([^\"}]+)\}", text).group(1))
        # A version with "~" makes the lock quote the filename; those are most of the pool.
        cls.quoted_ubuntu_deb = os.path.basename(re.search(r'origin: ubuntu,.*?filename: "([^"]+~[^"]+)"\}', text).group(1))
        cls.rendered = re.search(r"\{name: ([^,]+), arch: amd64, origin: render\}", text).group(1)

    def run_lock(self, *debs):
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            tools = tmp / "tools"
            tools.mkdir()
            docker = tools / "docker"
            docker.write_text(f"#!/bin/sh\nexit {REACHED_DOCKER}\n")
            docker.chmod(0o755)
            pool = tmp / "debs" / "pool"
            pool.mkdir(parents=True)
            for name in debs:
                (pool / name).write_bytes(b"")
            env = {**os.environ, "PATH": f"{tools}{os.pathsep}{os.environ['PATH']}"}
            return subprocess.run(["bash", str(SCRIPT), "24.04", "check", str(tmp / "debs")],
                                  env=env, capture_output=True, text=True, check=False)

    def test_our_deb_alone_reaches_the_resolver(self):
        self.assertEqual(self.run_lock("nvke-agent_1.0_amd64.deb").returncode, REACHED_DOCKER)

    def test_locked_ubuntu_deb_and_rendered_metapackage_are_skipped(self):
        result = self.run_lock(self.ubuntu_deb, f"{self.rendered}_1.0_amd64.deb", "nvke-agent_1.0_amd64.deb")
        self.assertEqual(result.returncode, REACHED_DOCKER, result.stderr)

    def test_locked_ubuntu_deb_with_a_quoted_filename_is_skipped(self):
        result = self.run_lock(self.quoted_ubuntu_deb, "nvke-agent_1.0_amd64.deb")
        self.assertEqual(result.returncode, REACHED_DOCKER, result.stderr)

    def test_only_skipped_debs_is_no_build(self):
        result = self.run_lock(self.ubuntu_deb)
        self.assertEqual(result.returncode, 48, result.stderr)

    def test_an_unknown_deb_still_fails(self):
        result = self.run_lock("mystery_1.0_amd64.deb", "nvke-agent_1.0_amd64.deb")
        self.assertEqual(result.returncode, 2)
        self.assertIn("no spec input for this deb", result.stderr)


if __name__ == "__main__":
    unittest.main()
