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
served by the suite, not which source supplied the bytes dpkg unpacked. When it
fails it also says why each stray package is still installed: whether it is
marked manual or auto, whether autoremove would remove it, and which installed
packages depend on it, pre-depend on it or recommend it. provision.sh marks every
package auto before the closure install, so an installed package outside the
lock is either kept by one of those dependencies or was marked manual since.

In the guest: NVKE_BUILD_SOURCE_URI=<uri> python3 test_suite_origin.py
"""
import os
import unittest

import apt
import apt_pkg

LOCAL_REPO = "file:/usr/lib/nvke/debs/"
BUILD_SOURCE = os.environ["NVKE_BUILD_SOURCE_URI"].rstrip("/") + "/"
ALLOWED = (LOCAL_REPO, BUILD_SOURCE)

# The relationships that make autoremove keep a package: apt keeps what an
# installed package depends on, and, by default, what it recommends.
KEEPING = ("PreDepends", "Depends", "Recommends")
# Explain at most this many strays: a badly broken image has hundreds, and the
# first few say as much as all of them.
EXPLAIN_LIMIT = 30


def keepers(cache, pkg):
    """The installed packages that keep pkg installed, as "name (relationship)".

    A relationship that names alternatives says so, because apt may be keeping
    the other alternative and not pkg.
    """
    found = []
    for other in cache:
        if not other.is_installed or other.fullname == pkg.fullname:
            continue
        for kind in KEEPING:
            for group in other.installed.get_dependencies(kind):
                names = [dep.name.split(":")[0] for dep in group]
                if pkg.shortname not in names:
                    continue
                alternatives = [name for name in names if name != pkg.shortname]
                note = f", or {' | '.join(alternatives)}" if alternatives else ""
                found.append(f"{other.fullname} ({kind}{note})")
    return sorted(set(found))


def explain(cache, pkg):
    """One paragraph on why the installed package pkg is still installed."""
    mark = "auto" if pkg.is_auto_installed else "manual"
    removable = "autoremove would remove it" if pkg.is_auto_removable else "autoremove keeps it"
    held = keepers(cache, pkg)
    lines = [f"{pkg.fullname}={pkg.installed.version}: marked {mark}, {removable}"]
    lines.extend(f"    kept by {keeper}" for keeper in held)
    if not held:
        lines.append("    no installed package depends on or recommends it")
    return "\n".join(lines)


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
        cache = apt.Cache()
        strays = sorted(
            (pkg for pkg in cache
             if pkg.is_installed and not any(uri.startswith(ALLOWED) for uri in pkg.installed.uris)),
            key=lambda pkg: pkg.fullname)
        stray = [f"{pkg.shortname}:{pkg.installed.architecture}={pkg.installed.version}" for pkg in strays]
        why = [explain(cache, pkg) for pkg in strays[:EXPLAIN_LIMIT]]
        if len(strays) > EXPLAIN_LIMIT:
            why.append(f"... and {len(strays) - EXPLAIN_LIMIT} more")
        self.assertEqual(stray, [], "\nwhy each is still installed:\n" + "\n".join(why))


if __name__ == "__main__":
    unittest.main(verbosity=2)
