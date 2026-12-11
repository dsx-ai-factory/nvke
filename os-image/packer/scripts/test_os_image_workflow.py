# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Static publication-boundary checks for the OS-image workflow."""

import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import textwrap
import unittest


WORKFLOW = (
    Path(__file__).resolve().parents[3]
    / ".github"
    / "workflows"
    / "os-image-artifact.yml"
)
CACHE_WORKFLOW = WORKFLOW.with_name("os-image-cache.yml")
README = Path(__file__).resolve().parents[2] / "README.md"


class OSImageWorkflowTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.workflow = WORKFLOW.read_text(encoding="utf-8")
        cls.readme = README.read_text(encoding="utf-8")

    def step(self, start: str, end: str) -> str:
        return self.workflow.split(start, 1)[1].split(end, 1)[0]

    def test_workflow_collects_make_finalized_bytes_without_reconversion(self):
        self.assertNotIn("qemu-img convert", self.workflow)
        collect = self.step(
            "- name: Collect the finalized qcow2",
            "- name: Push the qcow2 to GHCR",
        )
        self.assertIn("EXPECTED_SOURCE_COMMIT: ${{ github.sha }}", collect)
        self.assertIn("mkdir -p dist", collect)
        self.assertIn("collect-qcow2-${{ matrix.variant }}", collect)
        self.assertIn('echo "disk=${disk}" >> "$GITHUB_OUTPUT"', collect)
        self.assertEqual(
            collect.count(
                "make --no-print-directory --silent -C os-image/packer"
            ),
            1,
        )
        self.assertEqual(collect.count("ARCH=${{ matrix.arch }}"), 1)
        self.assertEqual(collect.count('QCOW2_DIST_DIR="$PWD/dist"'), 1)
        self.assertNotIn("cp --", collect)
        self.assertNotIn("cmp --silent", collect)

    def test_hosted_builds_pin_kvm_after_runner_admission(self):
        fde = self.step(
            "- name: Build the FDE node image",
            "- name: Validate FDE TPM unlock (demo-fde.sh)",
        )
        non_fde = self.step(
            "- name: Build the non-FDE node image",
            "- name: Boot-smoke the non-FDE qcow2",
        )
        for build in (fde, non_fde):
            self.assertIn("ARCH=${{ matrix.arch }} ACCELERATOR=kvm", build)

    def test_no_build_manifest_contract_is_claimed_or_published(self):
        for content in (self.workflow, self.readme):
            self.assertNotIn("build-manifest", content)
            self.assertNotIn("sidecar", content)
        self.assertNotIn("finalize-qcow2.py", self.workflow)

    def test_every_name_keyed_on_arch_alone_also_takes_the_ubuntu_flavor(self):
        # Disks and S3 keys never collided (the filename carries the release),
        # but tags and artifact names did: a second flavor would have moved the
        # first's rather than landing beside it.
        for start, end in (
            (
                "- name: Build the FDE node image",
                "- name: Validate FDE TPM unlock (demo-fde.sh)",
            ),
            (
                "- name: Build the non-FDE node image",
                "- name: Boot-smoke the non-FDE qcow2",
            ),
            (
                "- name: Collect the finalized qcow2",
                "- name: Push the qcow2 to GHCR",
            ),
        ):
            self.assertIn(
                "UBUNTU_RELEASE=${{ matrix.ubuntu_release }}",
                self.step(start, end),
            )

        push = self.step(
            "- name: Push the qcow2 to GHCR",
            "- name: Show published manifest",
        )
        self.assertIn('tags="${tags:+${tags},}${alias}${SUFFIX}-${ARCH}"', push)

        release_assets = self.step(
            "- name: Prepare release assets",
            "- name: Upload release assets",
        )
        self.assertIn(
            "BUILD: ${{ matrix.arch }}${{ matrix.tag_suffix }}-${{ matrix.variant }}",
            release_assets,
        )
        self.assertIn("assets/checksums-${BUILD}.txt", release_assets)
        # Several builds share an arch, so the two files the release job merges
        # once are pinned to the default flavor's non-FDE build, not to amd64
        # alone.
        self.assertIn('if [[ "${BUILD}" == "amd64-non-fde" ]]; then', release_assets)

        # upload-artifact rejects two jobs in one run sharing a name.
        for artifact in (
            "install-console-logs-${{ matrix.arch }}${{ matrix.tag_suffix }}-${{ matrix.variant }}",
            "release-assets-${{ matrix.arch }}${{ matrix.tag_suffix }}-${{ matrix.variant }}",
        ):
            self.assertIn(artifact, self.workflow)

    def test_default_ubuntu_flavor_is_unsuffixed_and_matches_the_makefile(self):
        # The unsuffixed leg carries the shared release assets, so it has to be
        # the release the Makefile builds by default.
        makefile = (
            Path(__file__).resolve().parents[1] / "Makefile"
        ).read_text(encoding="utf-8")
        defaults = [
            line.split("?=", 1)[1].strip()
            for line in makefile.splitlines()
            if line.startswith("UBUNTU_RELEASE ?=")
        ]
        self.assertEqual(len(defaults), 1, defaults)
        self.assertIn(
            f'{{ubuntu_release:"{defaults[0]}",tag_suffix:""}}',
            self.workflow,
        )

    @unittest.skipUnless(shutil.which("jq"), "the matrix step needs jq")
    def test_matrix_builds_each_arch_flavor_and_variant_once(self):
        pick = self.step("      - name: Pick\n", "\n  validate-packer:")
        script = textwrap.dedent(pick.split("run: |\n", 1)[1])
        with tempfile.NamedTemporaryFile() as output:
            subprocess.run(
                ["bash", "-c", script],
                env={**os.environ, "WANT": "", "GITHUB_OUTPUT": output.name},
                check=True,
                capture_output=True,
            )
            legs = json.loads(Path(output.name).read_text().split("=", 1)[1])
        key = lambda leg: (leg["arch"], leg["ubuntu_release"], leg["variant"])
        self.assertEqual(
            sorted(legs, key=key),
            sorted(
                (
                    {
                        "arch": arch,
                        "ubuntu_release": release,
                        "tag_suffix": suffix,
                        "variant": variant,
                        "timeout_minutes": 90,
                    }
                    for arch in ("amd64", "arm64")
                    for release, suffix in (("26.04.1", ""), ("24.04.5", "-ubuntu24.04"))
                    for variant in ("fde", "non-fde")
                ),
                key=key,
            ),
        )

    @unittest.skipUnless(shutil.which("jq"), "the matrix step needs jq")
    def test_only_a_branch_build_may_take_ubuntu_from_the_live_archive(self):
        # A bake takes Ubuntu from the live archive unless it names the
        # snapshot. A tag builds a release, which must be reproducible: it
        # names the snapshot, and refuses a manual run's archive before any
        # leg starts.
        self.assertIn("UBUNTU_SOURCE: ${{ github.event.inputs.ubuntu_source || "
                      "(startsWith(github.ref, 'refs/tags/') && 'snapshot' || '') }}\n", self.workflow)
        source_input = self.workflow.split("      ubuntu_source:\n", 1)[1].split("\n\n", 1)[0]
        self.assertIn("default: archive\n", source_input)
        pick = self.step("      - name: Pick\n", "\n  validate-packer:")
        self.assertIn("TAG: ${{ startsWith(github.ref, 'refs/tags/') }}", pick)
        script = textwrap.dedent(pick.split("run: |\n", 1)[1])
        for source, tag, refused in (("snapshot", "true", False), ("snapshot", "false", False),
                                     ("archive", "false", False), ("archive", "true", True)):
            with self.subTest(source=source, tag=tag), tempfile.NamedTemporaryFile() as output:
                result = subprocess.run(
                    ["bash", "-c", script],
                    env={**os.environ, "WANT": "", "UBUNTU_SOURCE": source, "TAG": tag,
                         "GITHUB_OUTPUT": output.name},
                    capture_output=True, text=True, check=False,
                )
                self.assertEqual(result.returncode != 0, refused, result.stdout + result.stderr)
                self.assertEqual("legs=" in Path(output.name).read_text(), not refused)

    @unittest.skipUnless(shutil.which("jq"), "the matrix step needs jq")
    def test_beta_tag_bakes_every_flavor_non_fde_only(self):
        # A beta is qualified on non-FDE images alone, so baking FDE would hold
        # KVM runners for images nothing reads. It is qualified on the 26.04
        # streams as well as the 24.04 golden path, so a flavor dropped here is
        # a stream whose disk is never published.
        pick = self.step("      - name: Pick\n", "\n  validate-packer:")
        script = textwrap.dedent(pick.split("run: |\n", 1)[1])
        with tempfile.NamedTemporaryFile() as output:
            subprocess.run(
                ["bash", "-c", script],
                env={**os.environ, "WANT": "", "BETA": "true", "GITHUB_OUTPUT": output.name},
                check=True,
                capture_output=True,
            )
            legs = json.loads(Path(output.name).read_text().split("=", 1)[1])
        key = lambda leg: (leg["arch"], leg["ubuntu_release"])
        self.assertEqual(
            sorted(legs, key=key),
            sorted(
                (
                    {
                        "arch": arch,
                        "ubuntu_release": release,
                        "tag_suffix": suffix,
                        "variant": "non-fde",
                        "timeout_minutes": 90,
                    }
                    for arch in ("amd64", "arm64")
                    for release, suffix in (("26.04.1", ""), ("24.04.5", "-ubuntu24.04"))
                ),
                key=key,
            ),
        )

    def test_s3_publish_takes_the_checker_only_from_the_leg_that_builds_it(self):
        # Only the default flavor's amd64 non-FDE leg builds nvke-os-image-check.
        # nullglob drops an unmatched pattern but not a literal path, so every
        # other leg failed its upload, after its disk had already landed.
        upload = self.step("      - name: Upload to S3\n", "\n      - name: Verify upload")
        verify = self.step("      - name: Verify upload\n", "\n  release:")
        disk = "nvke-node-non-fde-ubuntu-24.04.5-arm64.qcow2"
        assets = [
            f"dist/{disk}",
            f"expected/{disk.replace('.qcow2', '.spdx.json')}",
            f"expected/{disk.replace('.qcow2', '.cdx.json')}",
            "expected/checksums-arm64-ubuntu24.04-non-fde.txt",
        ]
        for checker in (False, True):
            with self.subTest(checker=checker), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                files = assets + (["expected/nvke-os-image-check"] if checker else [])
                for name in files:
                    (root / name).parent.mkdir(parents=True, exist_ok=True)
                    (root / name).touch()
                stubs = {
                    "scripts/upload-s3-flat.sh": 'basename "$1" >> "${LOG}"',
                    "bin/aws": 'while [ $# -gt 0 ]; do [ "$1" = --key ] && basename "$2" >> "${LOG}"; shift; done',
                }
                for name, body in stubs.items():
                    (root / name).parent.mkdir(parents=True, exist_ok=True)
                    (root / name).write_text(f"#!/bin/sh\n{body}\n", encoding="utf-8")
                    (root / name).chmod(0o755)
                for step, block in (("upload", upload), ("verify", verify)):
                    log = root / f"{step}.log"
                    result = subprocess.run(
                        ["bash", "-c", textwrap.dedent(block.split("run: |\n", 1)[1])],
                        cwd=root,
                        env={
                            **os.environ,
                            "PATH": f"{root / 'bin'}{os.pathsep}{os.environ['PATH']}",
                            "LOG": str(log),
                            "S3_URI": "s3://example-bucket/prefix",
                            "RELEASE": "v0.0.0",
                            "ARCH": "arm64",
                            "CF_DOMAIN": "cdn.example.com",
                        },
                        capture_output=True,
                        text=True,
                    )
                    self.assertEqual(result.returncode, 0, f"{step}: {result.stderr}")
                    self.assertEqual(
                        sorted(log.read_text(encoding="utf-8").split()),
                        sorted(Path(name).name for name in files),
                        step,
                    )

    def test_pushed_beta_tag_publishes_to_the_prod_bucket(self):
        # Qualification reads a beta from the prod CDN, and a release is
        # published there too. Losing the v* clause sends them to non-prod,
        # which qualification sees only as a 403.
        publish_s3 = self.step("\n  publish-s3:", "\n  release:")
        environment = re.search(r"^    environment: (.+)$", publish_s3, re.M)
        self.assertIsNotNone(environment)
        self.assertEqual(
            environment.group(1),
            "${{ github.event_name == 'push' && "
            "(startsWith(github.ref, 'refs/tags/os-image/') || "
            "startsWith(github.ref, 'refs/tags/v')) "
            "&& 's3-publish' || 's3-publish-non-prod' }}",
        )

    def test_each_variant_bakes_and_checks_only_its_own_image(self):
        # A dropped or mistyped guard rebakes both variants in every job, or
        # skips one, and nothing fails until a later step.
        for start, end, variant in (
            ("- name: Build the FDE node image", "\n      - name:", "fde"),
            ("- name: Validate FDE TPM unlock (demo-fde.sh)", "\n      - name:", "fde"),
            ("- name: Build the non-FDE node image", "\n      - name:", "non-fde"),
            ("- name: Boot-smoke the non-FDE qcow2", "\n      - name:", "non-fde"),
        ):
            with self.subTest(step=start):
                self.assertIn(
                    f"if: matrix.variant == '{variant}'", self.step(start, end)
                )

    def test_publication_and_release_payloads_remain_qcow2_only(self):
        publish = self.step(
            "- name: Push the qcow2 to GHCR",
            "- name: Show published manifest",
        )
        release_assets = self.step(
            "- name: Prepare release assets",
            "- name: Upload release assets",
        )
        self.assertIn('"${DISK}:application/vnd.qemu.qcow2"', publish)
        self.assertIn('sha256sum "${DISK}"', release_assets)

    def test_cache_writer_covers_every_ubuntu_flavor_the_bake_reads(self):
        # The bake reads what os-image-cache.yml writes. A flavor added to one
        # and not the other is a permanent miss, which nothing reports.
        cache = CACHE_WORKFLOW.read_text(encoding="utf-8")
        baked = re.findall(r'ubuntu_release:"([^"]+)"', self.workflow)
        cached = re.search(r"ubuntu_release: \[([^\]]+)\]", cache)
        self.assertTrue(baked)
        self.assertIsNotNone(cached)
        self.assertEqual(
            sorted(baked), sorted(r.strip() for r in cached.group(1).split(","))
        )
        for line in (
            "BUILD_CACHE_REGION: us-east-1",
            "BUILD_CACHE_ISO_PREFIX: nvke/os-image/iso",
        ):
            self.assertIn(line, self.workflow)
            self.assertIn(line, cache)


if __name__ == "__main__":
    unittest.main()
