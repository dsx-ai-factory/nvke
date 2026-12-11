# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Exercise hack/retry.sh with a command that fails a chosen number of times."""

import os
from pathlib import Path
import subprocess
import tempfile
import unittest


SCRIPT = Path(__file__).with_name("retry.sh")

# Fails until it has run $1 times, counting runs in the file $2. Prints to
# stdout on every run so the tests can check it is passed through.
FLAKY = r"""
n=$(($(cat "$2" 2>/dev/null || echo 0) + 1))
echo "$n" >"$2"
echo "run $n"
[ "$n" -gt "$1" ]
"""


class RetryTest(unittest.TestCase):
    def run_retry(self, failures, attempts=None, env_extra=None):
        with tempfile.TemporaryDirectory() as directory:
            counter = Path(directory) / "count"
            env = {k: v for k, v in os.environ.items() if k not in ("GITHUB_ACTIONS", "RETRY_ATTEMPTS")}
            env["RETRY_DELAY"] = "0"
            if attempts is not None:
                env["RETRY_ATTEMPTS"] = str(attempts)
            env.update(env_extra or {})
            result = subprocess.run(
                [str(SCRIPT), "bash", "-c", FLAKY, "flaky", str(failures), str(counter)],
                capture_output=True,
                text=True,
                env=env,
                check=False,
            )
            runs = int(counter.read_text()) if counter.exists() else 0
            return result, runs

    def test_success_first_time_runs_once(self):
        result, runs = self.run_retry(failures=0)
        self.assertEqual(result.returncode, 0)
        self.assertEqual(runs, 1)
        self.assertEqual(result.stdout, "run 1\n")
        self.assertEqual(result.stderr, "")

    def test_transient_failure_is_retried(self):
        result, runs = self.run_retry(failures=2)
        self.assertEqual(result.returncode, 0)
        self.assertEqual(runs, 3)
        self.assertIn("attempt 2/3", result.stderr)

    def test_persistent_failure_gives_up_after_attempts(self):
        result, runs = self.run_retry(failures=99)
        self.assertEqual(result.returncode, 1)
        self.assertEqual(runs, 3)
        self.assertIn("failed 3 time(s); giving up", result.stderr)

    def test_attempts_is_configurable(self):
        result, runs = self.run_retry(failures=99, attempts=1)
        self.assertEqual(result.returncode, 1)
        self.assertEqual(runs, 1)

    def test_exit_status_is_preserved(self):
        env = {k: v for k, v in os.environ.items() if k != "GITHUB_ACTIONS"}
        env.update(RETRY_DELAY="0", RETRY_ATTEMPTS="2")
        result = subprocess.run(
            [str(SCRIPT), "bash", "-c", "exit 7"],
            capture_output=True,
            text=True,
            env=env,
            check=False,
        )
        self.assertEqual(result.returncode, 7)

    def test_github_actions_annotates_retries(self):
        result, _ = self.run_retry(failures=1, env_extra={"GITHUB_ACTIONS": "true"})
        self.assertEqual(result.returncode, 0)
        self.assertIn("::warning::", result.stderr)

    def test_rejects_bad_attempts(self):
        result, runs = self.run_retry(failures=0, attempts=0)
        self.assertEqual(result.returncode, 2)
        self.assertEqual(runs, 0)

    def test_requires_a_command(self):
        result = subprocess.run([str(SCRIPT)], capture_output=True, text=True, check=False)
        self.assertEqual(result.returncode, 2)


if __name__ == "__main__":
    unittest.main()
