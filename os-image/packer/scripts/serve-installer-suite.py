#!/usr/bin/env python3
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
"""Serve the build's signed suite to the installer while a Packer build runs.

Usage: serve-installer-suite.py SUITE_DIRECTORY -- COMMAND... TEMPLATE

The suite is served on the host's loopback for as long as COMMAND runs, and the
installer_suite_* variables go in front of TEMPLATE, which Packer requires last.
QEMU user networking forwards the guest's 10.0.2.2, Packer's HTTPIP, to that
loopback. The suite's binary key is armored, as an inline Signed-By needs.
"""

import base64
import functools
import http.server
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
import threading

KEYRING = "nvke-archive-keyring.gpg"
GUEST_HOST_ADDRESS = "10.0.2.2"


def crc24(data):
    """OpenPGP's armor checksum (RFC 4880, section 6.1)."""
    crc = 0xB704CE
    for byte in data:
        crc ^= byte << 16
        for _ in range(8):
            crc <<= 1
            if crc & 0x1000000:
                crc ^= 0x1864CFB
    return crc & 0xFFFFFF


def armor(key):
    """Return a binary OpenPGP public key as an armored key block."""
    body = base64.b64encode(key).decode("ascii")
    checksum = base64.b64encode(crc24(key).to_bytes(3, "big")).decode("ascii")
    return "\n".join([
        "-----BEGIN PGP PUBLIC KEY BLOCK-----",
        "",
        *(body[i:i + 64] for i in range(0, len(body), 64)),
        f"={checksum}",
        "-----END PGP PUBLIC KEY BLOCK-----",
        "",
    ])


def suite_name(directory):
    """Return the suite's one dist, as provision.sh finds it."""
    suites = sorted(path.parent.name for path in directory.glob("dists/*/InRelease"))
    if len(suites) != 1:
        raise SystemExit(f"expected one signed suite under {directory}/dists, found {len(suites)}")
    return suites[0]


class Handler(http.server.SimpleHTTPRequestHandler):
    """Logs failed requests only: the installer fetches hundreds of debs."""

    def log_request(self, code="-", size="-"):
        if isinstance(code, int) and code >= 400:
            super().log_request(code, size)


def packer_command(command, uri, suite, key_file):
    """Insert the installer suite variables in front of the template."""
    variables = [
        "-var", f"installer_suite_uri={uri}",
        "-var", f"installer_suite={suite}",
        "-var", f"installer_suite_key_file={key_file}",
    ]
    return [*command[:-1], *variables, command[-1]]


def main(argv):
    if len(argv) < 3 or argv[1] != "--":
        raise SystemExit("usage: serve-installer-suite.py SUITE_DIRECTORY -- COMMAND... TEMPLATE")
    directory = Path(argv[0]).resolve()
    command = argv[2:]
    suite = suite_name(directory)
    key = (directory / KEYRING).read_bytes()

    with tempfile.TemporaryDirectory() as scratch:
        key_file = Path(scratch) / "nvke-archive-keyring.asc"
        key_file.write_text(armor(key), encoding="ascii")
        key_file.chmod(0o644)
        handler = functools.partial(Handler, directory=str(directory))
        server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), handler)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        try:
            uri = f"http://{GUEST_HOST_ADDRESS}:{server.server_address[1]}/"
            print(f"serving suite {suite} from {directory} to the installer at {uri}", file=sys.stderr)
            process = subprocess.Popen(packer_command(command, uri, suite, key_file))
            # The terminal sends Ctrl-C to Packer itself; a TERM is passed on.
            handlers = {
                signal.SIGINT: signal.signal(signal.SIGINT, signal.SIG_IGN),
                signal.SIGTERM: signal.signal(signal.SIGTERM, lambda signum, _: process.send_signal(signum)),
            }
            try:
                status = process.wait()
            finally:
                for signum, handler in handlers.items():
                    signal.signal(signum, handler)
        finally:
            server.shutdown()
            server.server_close()
    return 128 - status if status < 0 else status


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
