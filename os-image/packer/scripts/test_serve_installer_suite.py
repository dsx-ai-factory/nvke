# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Contract tests for serving the build's suite to the installer (#2213)."""

import base64
import importlib.util
from pathlib import Path
import sys
import tempfile
import textwrap
import unittest


SCRIPTS = Path(__file__).resolve().parent
SPEC = importlib.util.spec_from_file_location("serve_installer_suite", SCRIPTS / "serve-installer-suite.py")
SERVE = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(SERVE)

# Stands in for Packer: fetches InRelease through the served URI, with the
# guest's host address replaced by loopback, and checks where the template went.
FAKE_PACKER = textwrap.dedent("""
    import sys, urllib.request
    args = sys.argv[1:]
    assert args[-1] == "TEMPLATE", args
    values = dict(args[i + 1].split("=", 1) for i, arg in enumerate(args) if arg == "-var")
    uri = values["installer_suite_uri"].replace("10.0.2.2", "127.0.0.1")
    with urllib.request.urlopen(f"{uri}dists/{values['installer_suite']}/InRelease") as response:
        assert response.read() == b"signed release\\n"
    with open(values["installer_suite_key_file"]) as key:
        assert key.read().startswith("-----BEGIN PGP PUBLIC KEY BLOCK-----\\n\\n")
    sys.exit(int(values["exit"]))
""")


class ServeInstallerSuiteTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.suite = Path(temporary.name) / "debs"
        (self.suite / "dists" / "nvke-v1.2.3").mkdir(parents=True)
        (self.suite / "dists" / "nvke-v1.2.3" / "InRelease").write_bytes(b"signed release\n")
        (self.suite / SERVE.KEYRING).write_bytes(bytes(range(100)))

    def test_crc24_matches_the_openpgp_check_value(self):
        self.assertEqual(SERVE.crc24(b""), 0xB704CE)
        self.assertEqual(SERVE.crc24(b"123456789"), 0x21CF02)

    def test_armor_wraps_the_key_at_64_columns_with_its_checksum(self):
        key = bytes(range(256))
        lines = SERVE.armor(key).split("\n")
        self.assertEqual(lines[:2], ["-----BEGIN PGP PUBLIC KEY BLOCK-----", ""])
        self.assertEqual(lines[-2:], ["-----END PGP PUBLIC KEY BLOCK-----", ""])
        body = lines[2:-3]
        self.assertTrue(all(len(line) == 64 for line in body[:-1]))
        self.assertEqual(base64.b64decode("".join(body)), key)
        self.assertEqual(lines[-3], "=" + base64.b64encode(SERVE.crc24(key).to_bytes(3, "big")).decode())

    def test_variables_go_in_front_of_the_template(self):
        command = SERVE.packer_command(["packer", "build", "-only=x", "TEMPLATE"], "http://h/", "nvke-v1", "/k.asc")
        self.assertEqual(command, [
            "packer", "build", "-only=x",
            "-var", "installer_suite_uri=http://h/",
            "-var", "installer_suite=nvke-v1",
            "-var", "installer_suite_key_file=/k.asc",
            "TEMPLATE",
        ])

    def test_serves_the_suite_while_the_build_runs_and_returns_its_status(self):
        for status in (0, 3):
            with self.subTest(status=status):
                command = [sys.executable, "-c", FAKE_PACKER, "-var", f"exit={status}", "TEMPLATE"]
                self.assertEqual(SERVE.main([str(self.suite), "--", *command]), status)

    def test_refuses_a_directory_without_exactly_one_suite(self):
        (self.suite / "dists" / "nvke-v9").mkdir()
        (self.suite / "dists" / "nvke-v9" / "InRelease").write_bytes(b"")
        with self.assertRaisesRegex(SystemExit, "expected one signed suite"):
            SERVE.main([str(self.suite), "--", "true", "TEMPLATE"])

    def test_requires_a_command_and_template(self):
        with self.assertRaisesRegex(SystemExit, "usage"):
            SERVE.main([str(self.suite), "--"])


if __name__ == "__main__":
    unittest.main()
