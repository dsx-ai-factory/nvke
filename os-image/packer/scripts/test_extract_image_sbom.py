# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""extract-image-sbom.sh in observe mode: what a lock problem may and may not fail.

The disk, libguestfs, syft and nvke-os are faked, so this exercises the
script's own control flow around the lock and the verify report.
"""

import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import textwrap
import unittest


SCRIPTS = Path(__file__).resolve().parent
STATUS = "Package: bash\nStatus: install ok installed\nArchitecture: amd64\nVersion: 5.2\nDescription: x\n\n"

GUESTFISH = """\
#!/usr/bin/env bash
if [[ "$1" == "--listen" ]]; then echo "GUESTFISH_PID=1; export GUESTFISH_PID"; exit 0; fi
shift 2  # --remote --
case "$1" in
  list-filesystems) echo "/dev/sda1: ext4" ;;
  exists) echo true ;;
  is-dir) echo false ;;
  tar-out) [[ "$2" == /var/lib/dpkg ]] && tar -cf "$3" -C "$FAKE_DPKG" . ;;
  download) echo 'ID=ubuntu' > "$3" ;;
esac
exit 0
"""

SYFT = """\
#!/usr/bin/env bash
for arg in "$@"; do
  case "$arg" in
    spdx-json=*) echo '{"packages":[{},{}]}' > "${arg#spdx-json=}" ;;
    cyclonedx-json@1.6=*) cp "$FAKE_CDX" "${arg#cyclonedx-json@1.6=}" ;;
  esac
done
"""

# FAKE_LOCK_MANIFEST: "fail" exits 1, "garbage" prints invalid JSON, else valid.
# FAKE_VERIFY_TEXT=fail makes only the text render fail.
NVKE_OS = """\
#!/usr/bin/env bash
case "$1" in
  manifest)
    if [[ " $* " == *" --lock "* ]]; then
      case "$FAKE_LOCK_MANIFEST" in
        fail) echo "cannot read the lock" >&2; exit 1 ;;
        garbage) echo "{not json"; exit 0 ;;
      esac
      echo '{"packages":[{"name":"bash","architecture":"amd64","lockSha256":"'"$(printf 'ab%.0s' $(seq 1 32))"'","status":{"state":"installed"}}]}'
    else
      echo '{"packages":[{"name":"bash","architecture":"amd64","status":{"state":"installed"}}]}'
    fi ;;
  verify)
    if [[ " $* " == *" --format text "* ]]; then
      [[ "$FAKE_VERIFY_TEXT" == fail ]] && exit 1
      echo "0 missing, 0 drift; 0 would fail"
    else
      echo '{"findings":[]}'
    fi ;;
esac
"""


def sbom_component():
    return {
        "bom-ref": "ref-bash",
        "type": "library",
        "name": "bash",
        "version": "5.2",
        "purl": "pkg:deb/ubuntu/bash@5.2?arch=amd64&distro=ubuntu-24.04",
        "licenses": [{"license": {"id": "MIT"}}],
    }


@unittest.skipUnless(shutil.which("jq") and shutil.which("tar"), "needs jq and tar")
class ExtractImageSBOMTest(unittest.TestCase):
    def run_script(self, root: Path, *, lock_failure, lock_manifest="ok", verify_text="ok"):
        tools = root / "tools"
        tools.mkdir()
        for name, body in (("guestfish", GUESTFISH), ("syft", SYFT), ("nvke-os", NVKE_OS), ("cyclonedx", "#!/usr/bin/env bash\nexit 0\n")):
            (tools / name).write_text(body, encoding="utf-8")
            (tools / name).chmod(0o755)

        # The script sources its kernel helper from its own directory; the
        # copy's stub stands in for the one that needs the runner's /boot.
        scripts = root / "scripts"
        scripts.mkdir()
        for name in ("extract-image-sbom.sh", "finish-image-sbom.py"):
            shutil.copy(SCRIPTS / name, scripts / name)
        (scripts / "libguestfs-kernel.sh").write_text("ensure_appliance_kernel() { :; }\n", encoding="utf-8")

        dpkg = root / "dpkg"
        dpkg.mkdir()
        (dpkg / "status").write_text(STATUS, encoding="utf-8")
        cdx = root / "fake.cdx.json"
        cdx.write_text(json.dumps({"components": [sbom_component()]}), encoding="utf-8")
        disk = root / "image.qcow2"
        disk.write_bytes(b"")
        lock = root / "lock.yaml"
        lock.write_text("unused: the fake nvke-os does not read it\n", encoding="utf-8")

        env = dict(
            os.environ,
            PATH=f"{tools}{os.pathsep}{os.environ['PATH']}",
            FAKE_DPKG=str(dpkg),
            FAKE_CDX=str(cdx),
            FAKE_LOCK_MANIFEST=lock_manifest,
            FAKE_VERIFY_TEXT=verify_text,
            NVKE_OS=str(tools / "nvke-os"),
            NVKE_LOCK=str(lock),
            NVKE_VERIFY_REPORT=str(root / "image.verify.json"),
            NVKE_LOCK_FAILURE=lock_failure,
        )
        result = subprocess.run(
            ["bash", str(scripts / "extract-image-sbom.sh"), str(disk), str(root / "out.spdx.json"), str(root / "out.cdx.json")],
            env=env,
            capture_output=True,
            text=True,
            check=False,
        )
        out = root / "out.cdx.json"
        sbom = json.loads(out.read_text(encoding="utf-8")) if out.exists() else None
        return result, sbom

    @staticmethod
    def lock_digests(sbom):
        return [p for c in sbom["components"] for p in c.get("properties", []) if p["name"] == "nvke:lock-sha256"]

    def test_a_clean_run_records_the_lock_digest(self):
        with tempfile.TemporaryDirectory() as tmp:
            result, sbom = self.run_script(Path(tmp), lock_failure="warn")
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(len(self.lock_digests(sbom)), 1)
            self.assertTrue((Path(tmp) / "image.verify.json").exists())
            self.assertTrue((Path(tmp) / "image.verify.txt").exists())

    def test_warn_goes_on_without_digests_when_nvke_os_cannot_read_the_lock(self):
        with tempfile.TemporaryDirectory() as tmp:
            result, sbom = self.run_script(Path(tmp), lock_failure="warn", lock_manifest="fail")
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn("::warning::nvke-os could not read", result.stderr)
            self.assertEqual(self.lock_digests(sbom), [])

    def test_warn_goes_on_without_digests_when_the_lock_manifest_is_unreadable_to_python(self):
        with tempfile.TemporaryDirectory() as tmp:
            result, sbom = self.run_script(Path(tmp), lock_failure="warn", lock_manifest="garbage")
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn("::warning::finish-image-sbom.py could not read the lock manifest", result.stderr)
            self.assertNotIn("::error::", result.stderr, "observe mode must not paint a passing build red")
            self.assertEqual(self.lock_digests(sbom), [])
            self.assertEqual(len(sbom["components"]), 1, "the SBOM is still reconciled with dpkg")

    def test_fail_mode_still_fails_on_an_unreadable_lock_manifest(self):
        with tempfile.TemporaryDirectory() as tmp:
            result, _ = self.run_script(Path(tmp), lock_failure="fail", lock_manifest="garbage")
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("::error::finish-image-sbom.py could not read the lock manifest", result.stderr)

    def test_fail_mode_still_fails_when_nvke_os_cannot_read_the_lock(self):
        with tempfile.TemporaryDirectory() as tmp:
            result, _ = self.run_script(Path(tmp), lock_failure="fail", lock_manifest="fail")
            self.assertNotEqual(result.returncode, 0)

    def test_observe_mode_survives_a_failing_text_render(self):
        with tempfile.TemporaryDirectory() as tmp:
            result, _ = self.run_script(Path(tmp), lock_failure="warn", verify_text="fail")
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn("could not render the text report", result.stderr)
            self.assertTrue((Path(tmp) / "image.verify.json").exists())


if __name__ == "__main__":
    unittest.main()
