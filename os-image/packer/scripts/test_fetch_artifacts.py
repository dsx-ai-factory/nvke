# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Check what fetch-artifacts.sh builds, publishes and stages, with every build and publish stubbed."""

import json
import os
from pathlib import Path
import shutil
import stat
import subprocess
import sys
import tempfile
import unittest

SCRIPT = Path(__file__).resolve().with_name("fetch-artifacts.sh")
CHECKOUT = SCRIPT.parents[3]
BASH = shutil.which("bash")
ARCHES = ("amd64", "arm64")
PACKAGES = ("kubeadm-distro", "cni-ovn", "spire-agent", "doca-ovs", "nvke-node-sysconfig", "nvke-node-boot",
            "nvke-node-identity")
# The packages built for every architecture at once, so given no ARCH.
ARCHITECTURE_INDEPENDENT = ("nvke-node-sysconfig", "nvke-node-boot", "nvke-node-identity")
# Each optional override, a value for it, and the package build it belongs to.
OVERRIDES = {
    "K8S_VERSIONS": ("1.34 1.35", "kubeadm-distro"),
    "OVN_STREAMS": ("1.2", "cni-ovn"),
    "SPIRE_VERSION": ("1.14.0", "spire-agent"),
    "TPM_PLUGIN_VERSION": ("1.10.0", "spire-agent"),
    "DOCA_VERSION": ("3.2.0", "doca-ovs"),
}
STREAM_FLAGS = {"K8S_VERSIONS": "--k8s-versions", "OVN_STREAMS": "--ovn-streams"}
# The files staged beside debs/, with the mode provision.sh relies on.
STAGED = {
    "00-dhcp-all.yaml": 0o644,
    "99-disable-network-config.cfg": 0o644,
}
# The spire-agent build's IMDS input, beside IMDS_AGENT_ARCH, which is the image's.
IMDS = {"IMDS_AGENT_FILE": "/materials/imds agent", "IMDS_AGENT_SHA256": "a" * 64}
# publish's tools, and the apt package that supplies each on a host.
PUBLISH_TOOLS = {"reprepro": "reprepro", "gpg": "gnupg", "dpkg-deb": "dpkg-dev"}
# The real programs the script and package-builder.sh run. PATH holds only
# these and the stubs, so a tool installed on the test host cannot stand in
# for a missing one.
REAL_PROGRAMS = ("bash", "dirname", "git", "install", "mkdir", "mktemp", "mv", "rm")

# Each stub records a call as a JSON line in STUB_LOG/<name>.jsonl.
RECORD = '''
import json, os, sys
from pathlib import Path
def record(name, **fields):
    with open(Path(os.environ["STUB_LOG"]) / f"{name}.jsonl", "a") as log:
        log.write(json.dumps({"argv": sys.argv[1:], "env": dict(os.environ), **fields}) + "\\n")
'''
# make writes a fixture deb named after the package it builds.
MAKE = RECORD + '''
record("make")
args = sys.argv[1:]
values = dict(arg.split("=", 1) for arg in args if "=" in arg)
package = Path(args[args.index("-C") + 1]).name
if "print-NFPM_VERSION" in args:
    print("9.9.9")
elif "nfpm" in args:
    pass
elif package == "agent":
    Path(values["DEB_OUTPUT"]).write_text("agent")
else:
    Path(values["OUT_DIR"], package + ".deb").write_text(package)
'''
# go writes the stub nvke-os at its -o path.
GO = RECORD + '''
import shutil
record("go", cwd=os.getcwd())
args = sys.argv[1:]
shutil.copy(os.environ["STUB_NVKE_OS"], args[args.index("-o") + 1])
'''
# nvke-os publish refuses an existing --out as the real one does, and
# otherwise writes a keyring and a small dists/ tree there. STUB_OUT_EXISTS
# makes it refuse as though --out had appeared during the run.
NVKE_OS = RECORD + '''
args = sys.argv[1:]
valued = [arg for arg in args[1:] if arg != "--without-calico"]
options = dict(zip(valued[::2], valued[1::2]))
if args[0] == "render":
    record("nvke-os")
    Path(options["--out"]).mkdir()
    Path(options["--out"], "nvke-node-base_1_all.deb").write_text("base")
    sys.exit(0)
if args[0] == "roots":
    record("nvke-os")
    print(options["--layout"] + "-package")
    sys.exit(0)
record("nvke-os", debs=sorted(os.listdir(options["--debs"])))
out = Path(options["--out"])
if out.exists() or out.is_symlink() or os.environ.get("STUB_OUT_EXISTS"):
    print(f"{out} already exists", file=sys.stderr)
    sys.exit(11)
suite = out / "dists" / ("nvke-" + options["--version"])
suite.mkdir(parents=True)
(suite / "InRelease").write_text("signed")
(out / "nvke-archive-keyring.gpg").write_text("keyring")
'''


def executable(path, text):
    path.write_text(text)
    path.chmod(0o755)


def options(call):
    """Return nvke-os publish's flags and their values."""
    args = [arg for arg in call["argv"][1:] if arg != "--without-calico"]
    return dict(zip(args[::2], args[1::2]))


class Run:
    def __init__(self, result, artifacts, logs):
        self.result, self.artifacts, self.logs = result, artifacts, logs

    def calls(self, name):
        log = self.logs / f"{name}.jsonl"
        return [json.loads(line) for line in log.read_text().splitlines()] if log.exists() else []

    def builds(self):
        """Return the recorded make calls, keyed by package directory."""
        return {Path(call["argv"][call["argv"].index("-C") + 1]).name: call for call in self.calls("make")}


def assignments(call):
    return dict(arg.split("=", 1) for arg in call["argv"] if "=" in arg)


class FetchArtifactsTest(unittest.TestCase):
    def fetch(self, arch, *, missing=None, git_fails=False, stale_roots=False, **values):
        """Run the script for arch on the host builder path. A value of None unsets that variable."""
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name).resolve()
        tools = root / "bin"
        tools.mkdir()
        for name in REAL_PROGRAMS:
            (tools / name).symlink_to(shutil.which(name))
        machine = {"amd64": "x86_64", "arm64": "aarch64"}[arch]
        executable(tools / "uname", f'#!/bin/sh\ncase "$1" in -s) echo Linux;; -m) echo {machine};; esac\n')
        for name in PUBLISH_TOOLS:
            if name != missing:
                executable(tools / name, "#!/bin/sh\nexit 0\n")
        if git_fails:
            (tools / "git").unlink()
            executable(tools / "git", "#!/bin/sh\necho 'fatal: not a git repository' >&2\nexit 128\n")
        executable(tools / "make", f"#!{sys.executable}\n{MAKE}")
        executable(tools / "go", f"#!{sys.executable}\n{GO}")
        # Not on PATH: the script must run the nvke-os it built.
        executable(root / "nvke-os", f"#!{sys.executable}\n{NVKE_OS}")
        logs = root / "logs"
        logs.mkdir()
        artifacts = root / "artifacts"
        # An earlier build's output, which this one replaces.
        (artifacts / "debs").mkdir(parents=True)
        (artifacts / "debs/old.deb").write_text("stale")
        (artifacts / "nvke-agent.deb").write_text("stale")
        if stale_roots:
            (artifacts / "roots").mkdir()
            (artifacts / "roots/lvm").write_text("stale\n")

        env = {k: v for k, v in os.environ.items()
               if k not in ("VERSION", "NKE_BUILD_IN_PLACE", "PUBLISH_LOCKED", "LOCK_DEB_CACHE", *OVERRIDES)}
        env.update(PATH=str(tools), ARCH=arch, ARTIFACTS_DIR=str(artifacts), SOURCE_ROOT=str(CHECKOUT),
                   NKE_TARGET_UBUNTU_SERIES="26.04", NKE_HOST_UBUNTU_SERIES="26.04", NKE_PACKAGE_BUILDER="host",
                   IMDS_AGENT_ARCH=arch, **IMDS, STUB_LOG=str(logs), STUB_NVKE_OS=str(root / "nvke-os"))
        for name, value in values.items():
            if value is None:
                env.pop(name, None)
            else:
                env[name] = value
        result = subprocess.run([BASH, str(SCRIPT)], env=env, capture_output=True, text=True, check=False)
        return Run(result, artifacts, logs)

    def test_builds_publishes_and_stages_each_architecture(self):
        describe = subprocess.run(
            ["git", "-C", str(CHECKOUT), "describe", "--tags", "--always", "--dirty", "--match", "v*"],
            capture_output=True, text=True, check=True,
        ).stdout.strip()
        every_override = {name: value for name, (value, _) in OVERRIDES.items()}
        cases = (
            ("every override, VERSION set", every_override, "v1.2.3-4-gabcdef0", "v1.2.3-4-gabcdef0"),
            ("no override, VERSION unset", {}, None, describe),
            ("no override, VERSION empty", {}, "", describe),
        )
        for arch in ARCHES:
            for case, overrides, version, expected_version in cases:
                with self.subTest(arch=arch, case=case):
                    run = self.fetch(arch, VERSION=version, **overrides)
                    self.assertEqual(run.result.returncode, 0, run.result.stderr)
                    artifacts = run.artifacts

                    builds = run.builds()
                    self.assertEqual(set(builds), {"agent", *PACKAGES})
                    agent = builds["agent"]
                    self.assertIn(f"deb-{arch}", agent["argv"])
                    self.assertIn(artifacts, Path(assignments(agent)["DEB_OUTPUT"]).parents)
                    for package in PACKAGES:
                        given = assignments(builds[package])
                        self.assertIn("debs", builds[package]["argv"], package)
                        self.assertIn(artifacts, Path(given["OUT_DIR"]).parents, package)
                        self.assertEqual(given.get("ARCH"), None if package in ARCHITECTURE_INDEPENDENT else arch, package)
                    spire = assignments(builds["spire-agent"])
                    self.assertEqual({name: spire.get(name) for name in (*IMDS, "IMDS_AGENT_ARCH")},
                                     {**IMDS, "IMDS_AGENT_ARCH": arch})
                    self.assertEqual(assignments(builds["doca-ovs"])["UBUNTU_SERIES"], "26.04")
                    for name, (value, package) in OVERRIDES.items():
                        given_to = {p for p, call in builds.items() if name in assignments(call)}
                        if name in overrides:
                            self.assertEqual(given_to, {package}, name)
                            self.assertEqual(assignments(builds[package])[name], value, name)
                        else:
                            self.assertEqual(given_to, set(), name)

                    publish = run.calls("nvke-os")[-1]
                    flags = options(publish)
                    self.assertEqual(publish["argv"][0], "publish")
                    self.assertIn("--without-calico", publish["argv"])
                    self.assertNotIn("--calico-versions", publish["argv"])
                    self.assertEqual({name for name in publish["debs"] if name.endswith(".deb")},
                                     {"nvke-agent.deb", *(package + ".deb" for package in PACKAGES)})
                    self.assertEqual(flags["--out"], str(artifacts / "debs"))
                    self.assertEqual(flags["--version"], expected_version)
                    self.assertEqual(flags["--arch"], arch)
                    self.assertEqual(flags["--packages-dir"], str(CHECKOUT / "os-image/packages"))
                    for name, flag in STREAM_FLAGS.items():
                        self.assertEqual(flags.get(flag), overrides.get(name), flag)
                    self.assertNotIn("--lock", flags, "the locked set is off by default")
                    self.assertEqual([c for c in run.calls("nvke-os") if c["argv"][0] in ("render", "roots")], [])
                    self.assertFalse((run.artifacts / "roots").exists())

                    nvke_os_builds = [call for call in run.calls("go") if "./cmd/nvke-os" in call["argv"]]
                    self.assertTrue(nvke_os_builds)
                    for call in nvke_os_builds:
                        self.assertEqual(call["env"].get("CGO_ENABLED"), "0")
                        self.assertEqual(call["cwd"], str(CHECKOUT / "os-image"))

                    # Exactly publish's tree and the staged files: no stale
                    # deb, no flat agent deb and no scratch directory.
                    self.assertEqual(sorted(p.name for p in artifacts.iterdir()), sorted(["debs", *STAGED]))
                    suite = f"dists/nvke-{expected_version}"
                    self.assertEqual({str(p.relative_to(artifacts / "debs")) for p in (artifacts / "debs").rglob("*")},
                                     {"nvke-archive-keyring.gpg", "dists", suite, f"{suite}/InRelease"})
                    for name, mode in STAGED.items():
                        staged = artifacts / name
                        self.assertEqual(stat.S_IMODE(staged.stat().st_mode), mode, name)
                        self.assertEqual(staged.read_bytes(), (CHECKOUT / "os-image/files" / name).read_bytes(), name)
                    self.assertFalse(Path(flags["--debs"]).exists())

    def test_legacy_calico_override_is_ignored(self):
        run = self.fetch("arm64", VERSION="v1.2.3", CALICO_VERSIONS="3.30.1")
        self.assertEqual(run.result.returncode, 0, run.result.stderr)
        self.assertNotIn("cni-calico", run.builds())
        publish = run.calls("nvke-os")[-1]
        self.assertIn("--without-calico", publish["argv"])
        self.assertNotIn("--calico-versions", publish["argv"])
        self.assertFalse(any("calico" in deb for deb in publish["debs"]))

    def test_publish_locked_renders_and_publishes_the_lock(self):
        for arch in ARCHES:
            with self.subTest(arch=arch):
                run = self.fetch(arch, VERSION="v1.2.3", PUBLISH_LOCKED="1", LOCK_DEB_CACHE="/cache")
                self.assertEqual(run.result.returncode, 0, run.result.stderr)
                render, *roots, publish = run.calls("nvke-os")
                given = options(render)
                self.assertEqual(render["argv"][0], "render")
                self.assertEqual(given["--spec"], str(CHECKOUT / "os-image/release/26.04.yaml"))
                self.assertEqual(given["--version"], "v1.2.3")
                self.assertEqual(given["--nfpm"], str(CHECKOUT / "os-image/bin/nfpm-v9.9.9/nfpm"))
                self.assertIn("nvke-node-base_1_all.deb", publish["debs"])
                flags = options(publish)
                self.assertIn("--without-calico", publish["argv"])
                self.assertEqual(flags["--lock"], str(CHECKOUT / "os-image/release/26.04.lock.yaml"))
                self.assertEqual(flags["--cache"], "/cache")
                # One list of roots per layout, staged for provision.sh.
                self.assertEqual([options(r)["--layout"] for r in roots], ["lvm", "lvm-luks"])
                self.assertEqual(given["--arch"], arch, "the base is rendered for the image's architecture")
                self.assertEqual({options(r)["--spec"] for r in roots}, {given["--spec"]})
                self.assertEqual((run.artifacts / "roots/lvm").read_text(), "lvm-package\n")
                self.assertEqual((run.artifacts / "roots/lvm-luks").read_text(), "lvm-luks-package\n")

    def test_publish_locked_replaces_the_roots_of_an_earlier_run(self):
        run = self.fetch("amd64", VERSION="v1.2.3", PUBLISH_LOCKED="1", stale_roots=True)
        self.assertEqual(run.result.returncode, 0, run.result.stderr)
        self.assertEqual((run.artifacts / "roots/lvm").read_text(), "lvm-package\n")
        self.assertFalse((run.artifacts / "roots/roots").exists(), "the new lists nested inside the old directory")

    def test_failed_publish_fails_with_its_status_and_leaves_no_scratch_directory(self):
        for arch in ARCHES:
            with self.subTest(arch=arch):
                run = self.fetch(arch, VERSION="v1.2.3", STUB_OUT_EXISTS="1")
                self.assertEqual(run.result.returncode, 11, run.result.stderr)
                self.assertFalse(Path(options(run.calls("nvke-os")[-1])["--debs"]).exists())

    def test_without_a_version_fails_before_publishing(self):
        for arch in ARCHES:
            for version in (None, ""):
                with self.subTest(arch=arch, version=version):
                    run = self.fetch(arch, VERSION=version, git_fails=True)
                    self.assertNotEqual(run.result.returncode, 0)
                    self.assertIn("VERSION", run.result.stderr)
                    self.assertEqual(run.calls("nvke-os"), [])

    def test_missing_publish_tool_fails_before_building_and_names_it(self):
        for arch in ARCHES:
            # None proves PATH holds everything else the script needs.
            for missing in (None, *PUBLISH_TOOLS):
                with self.subTest(arch=arch, missing=missing):
                    run = self.fetch(arch, VERSION="v1.2.3", missing=missing)
                    if missing is None:
                        self.assertEqual(run.result.returncode, 0, run.result.stderr)
                        continue
                    self.assertNotEqual(run.result.returncode, 0)
                    self.assertIn(f"{missing} is required", run.result.stderr)
                    self.assertIn(f"{PUBLISH_TOOLS[missing]} apt package", run.result.stderr)
                    self.assertIn("os-image/nix/build-tools.nix", run.result.stderr)
                    self.assertEqual(run.calls("make"), [])
                    self.assertEqual(run.calls("go"), [])

    def test_rejects_source_root_that_does_not_own_the_script(self):
        script = Path(__file__).with_name("fetch-artifacts.sh")
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            source = root / "source"
            source.mkdir()
            artifacts = root / "artifacts"

            result = subprocess.run(
                ["bash", str(script)],
                env={
                    **os.environ,
                    "ARCH": "amd64",
                    "ARTIFACTS_DIR": str(artifacts),
                    "NKE_TARGET_UBUNTU_SERIES": "26.04",
                    "SOURCE_ROOT": str(source),
                },
                capture_output=True,
                text=True,
                check=False,
            )

            self.assertNotEqual(result.returncode, 0)
            self.assertIn("does not own", result.stderr)
            self.assertFalse(artifacts.exists())


if __name__ == "__main__":
    unittest.main()
