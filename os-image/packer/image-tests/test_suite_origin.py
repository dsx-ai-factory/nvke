#!/usr/bin/env python3
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
"""Image tests: the build's signed suite is the only apt origin (#2213).

These test the image, not this repository. provision.sh runs them inside the
build VM, while apt's indexes still exist, so an image that strays from the
suite fails the bake instead of reaching a node. They are temporary: the
release verify step (#2205) will check the same thing, and replaces them.

apt may read, and installed versions may come from, only the image's signed
catalog (file:/usr/lib/nvke/debs/) and the build-only source at
NVKE_BUILD_SOURCE_URI, which provision.sh serves on loopback and which holds the
release lock's whole set. There is no Ubuntu source: provision.sh removed the
installer's before it installed anything.

The second test is membership, not provenance: it shows that a version is
served by the suite, not which source supplied the bytes dpkg unpacked.

In the guest: NVKE_BUILD_SOURCE_URI=<uri> python3 test_suite_origin.py
"""
import os
import unittest

import apt
import apt_pkg

LOCAL_REPO = "file:/usr/lib/nvke/debs/"
BUILD_SOURCE = os.environ["NVKE_BUILD_SOURCE_URI"].rstrip("/") + "/"
ALLOWED = (LOCAL_REPO, BUILD_SOURCE)


class SuiteOriginTest(unittest.TestCase):
    maxDiff = None  # print every stray source or package, not a truncated diff

    def test_apt_reads_only_the_suite_and_the_catalog(self):
        apt_pkg.init()
        sources = apt_pkg.SourceList()
        sources.read_main_list()
        uris = {index.uri.rstrip("/") + "/" for index in sources.list}
        self.assertEqual(sorted(uris - set(ALLOWED)), [])
        self.assertIn(BUILD_SOURCE, uris)

    def test_every_installed_version_is_served_by_the_suite_or_the_catalog(self):
        stray = sorted(
            f"{pkg.shortname}:{pkg.installed.architecture}={pkg.installed.version}"
            for pkg in apt.Cache()
            if pkg.is_installed and not any(uri.startswith(ALLOWED) for uri in pkg.installed.uris))
        self.assertEqual(stray, [])


if __name__ == "__main__":
    unittest.main(verbosity=2)
