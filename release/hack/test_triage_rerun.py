# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Exercise triage-rerun.sh with a stub gh and a stub notify, so nothing is re-run or sent."""

import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import unittest


SCRIPT = Path(__file__).with_name("triage-rerun.sh")

# Responses GitHub really gave, for the beta.16 tag run and its OS image run,
# with commit authors, actors, repositories and job steps removed. They are the
# shapes the script's --jq filters meet in production, which a hand-written body
# cannot promise. The run is the first attempt of qualification run 44854366909;
# the OS image run 44854367013 failed its NVCR publish jobs at attempt 2 and
# passed at attempt 4.
FIXTURES = Path(__file__).with_name("testdata") / "github"
REAL_RUN_ID = "44854366909"
REAL_OS_ID = "44854367013"

# gh api <run>: runs the script's own --jq over the run in $STUB_RUN, or over
# the next file of $STUB_RUN_DIR when a test needs the run to change between
# reads, as gh would. gh api <workflow>/runs: the same over the next file of
# $STUB_OS_RUNS. gh api <the OS image run's id>: the last run of that same next
# file. gh api <run>/jobs: over $STUB_OS_JOBS. gh api -X POST
# <run>/rerun-failed-jobs: records the call, and fails, saying why on stderr as gh
# does, when $STUB_POST_FAILS is set (only for the runs in $STUB_POST_FAILS_ON,
# when that is). Anything else fails. $STUB_LIST_FAILS, $STUB_JOBS_FAILS, $STUB_BYID_FAILS
# and $STUB_RUN_FAIL_FROM make the listing, the jobs, the first reads of the OS
# image run by id and the later reads of the qualification run fail.
STUB_GH = """#!/usr/bin/env bash
args="$*"
argv=("$@")
for ((i = 0; i < ${#argv[@]}; i++)); do
  if [[ "${argv[i]}" == --jq ]]; then query="${argv[i + 1]}"; fi
done
# The next file of a directory, 1.json, 2.json, ...; the last one repeats.
pick() {
  local n=1
  if [[ -f "$2" ]]; then n=$(( $(cat "$2") + 1 )); fi
  echo "${n}" >"$2"
  local f="$1/${n}.json"
  if [[ ! -f "${f}" ]]; then f="$(ls "$1"/*.json | tail -n1)"; fi
  echo "${f}"
}
case "${args}" in
  *"-X POST"*"/rerun-failed-jobs"*)
    if [[ -n "${STUB_POST_FAILS:-}" && "${args}" == *"${STUB_POST_FAILS_ON:-}"* ]]; then
      echo "gh: This workflow run cannot be retried (HTTP 403)" >&2
      exit 1
    fi
    printf '%s\\n' "${args}" >>"${STUB_CALLS}"
    ;;
  *"/workflows/"*"/runs"*)
    if [[ -n "${STUB_LIST_FAILS:-}" ]]; then exit 1; fi
    printf '%s\\n' "${args}" >>"${STUB_LISTED:-/dev/null}"
    jq -r "${query}" "$(pick "${STUB_OS_RUNS}" "${STUB_OS_COUNTER}")"
    ;;
  *"/actions/runs/"*"/jobs"*)
    if [[ -n "${STUB_JOBS_FAILS:-}" ]]; then exit 1; fi
    jq -r "${query}" "${STUB_OS_JOBS}"
    ;;
  *"/actions/runs/${STUB_OS_ID} "*)
    # The first $STUB_BYID_FAILS reads of the OS image run by id fail, as a 502 would.
    n=0; if [[ -f "${STUB_BYID_COUNTER}" ]]; then n=$(cat "${STUB_BYID_COUNTER}"); fi
    echo $((n + 1)) >"${STUB_BYID_COUNTER}"
    if ((n < ${STUB_BYID_FAILS:-0})); then exit 1; fi
    jq '.workflow_runs[-1]' "$(pick "${STUB_OS_RUNS}" "${STUB_OS_COUNTER}")" | jq -r "${query}"
    ;;
  *"/actions/runs/"*)
    # The qualification run's reads from the $STUB_RUN_FAIL_FROM-th on fail.
    r=0; if [[ -f "${STUB_RUN_READS}" ]]; then r=$(cat "${STUB_RUN_READS}"); fi
    echo $((r + 1)) >"${STUB_RUN_READS}"
    if [[ -n "${STUB_RUN_FAIL_FROM:-}" ]] && ((r + 1 >= STUB_RUN_FAIL_FROM)); then exit 1; fi
    if [[ -n "${STUB_RUN_DIR:-}" ]]; then
      jq -r "${query}" "$(pick "${STUB_RUN_DIR}" "${STUB_RUN_COUNTER}")"
    else
      if [[ -n "${STUB_RUN_FAILS:-}" ]]; then exit 1; fi
      jq -r "${query}" "${STUB_RUN}"
    fi
    ;;
  *) exit 1 ;;
esac
"""

# notify trigger ...: records its arguments and the data file it was given.
STUB_NOTIFY = """#!/usr/bin/env bash
data=""
args=("$@")
for ((i = 0; i < ${#args[@]}; i++)); do
  if [[ "${args[i]}" == --data-file ]]; then data="${args[i + 1]}"; fi
done
printf '%s\\n' "$*" >>"${STUB_NOTIFY_CALLS}"
cat "${data}" >>"${STUB_NOTIFY_DATA}"
printf '\\n' >>"${STUB_NOTIFY_DATA}"
if [[ -n "${STUB_NOTIFY_FAILS:-}" ]]; then exit 1; fi
"""


def row(job="forge-gb200-amd64", cls="tenant-control-plane-join", action="rerun-failed", **extra):
    r = {
        "job": job,
        "attempt": "1",
        "step": "Run the e2e suite",
        "class": cls,
        "action": action,
        "evidence": "has not progressed",
        "note": "n",
    }
    r.update(extra)
    return json.dumps(r)


SHA = "a" * 40
OS_ID = 500


def run_json(**extra):
    r = {
        "status": "completed",
        "conclusion": "failure",
        "event": "push",
        "run_attempt": 1,
        "head_branch": "v0.24.0-beta.14",
        "head_sha": SHA,
    }
    r.update(extra)
    return json.dumps(r)


def os_run(status="completed", conclusion="failure", attempt=1, sha=SHA, run_id=OS_ID):
    """One OS image workflow run, as the API lists it."""
    return {"id": run_id, "status": status, "conclusion": conclusion, "run_attempt": attempt, "head_sha": sha,
            "created_at": "2026-11-21T02:10:12Z"}


def publish_jobs(*conclusions):
    return {"jobs": [{"name": f"Publish to NVCR (leg {n})", "conclusion": c} for n, c in enumerate(conclusions)]
            + [{"name": "Build and verify (amd64)", "conclusion": "success"}]}


class TriageRerunTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)

        for name, body in (("gh", STUB_GH), ("notify", STUB_NOTIFY)):
            f = self.root / name
            f.write_text(body)
            f.chmod(0o755)

        self.run_file = self.root / "run.json"
        self.run_file.write_text(run_json())
        self.calls = self.root / "calls"
        self.notify_calls = self.root / "notify-calls"
        self.notify_data = self.root / "notify-data"
        self.os_runs = self.root / "os-runs"
        self.run_dir = self.root / "run-dir"
        self.os_jobs = self.root / "os-jobs.json"
        self.os_jobs.write_text(json.dumps(publish_jobs("success", "success")))

    def run_script(self, stdin, **env):
        full = dict(
            os.environ,
            PATH=f"{self.root}:{os.environ['PATH']}",
            GH_REPO="o/r",
            RUN_ID="42",
            ATTEMPT="1",
            RUN_URL="https://example.com/run/42",
            NOTIFY=str(self.root / "notify"),
            STATE_DIR=str(self.root / "state"),
            STUB_RUN=str(self.run_file),
            STUB_CALLS=str(self.calls),
            STUB_NOTIFY_CALLS=str(self.notify_calls),
            STUB_NOTIFY_DATA=str(self.notify_data),
            STUB_OS_RUNS=str(self.os_runs),
            STUB_LISTED=str(self.root / "listed"),
            STUB_BYID_COUNTER=str(self.root / "byid-counter"),
            STUB_RUN_READS=str(self.root / "run-reads"),
            STUB_OS_ID=str(OS_ID),
            STUB_OS_COUNTER=str(self.root / "os-counter"),
            STUB_OS_JOBS=str(self.os_jobs),
            STUB_RUN_DIR=str(self.run_dir) if self.run_dir.exists() else "",
            STUB_RUN_COUNTER=str(self.root / "run-counter"),
            POLL_SECONDS="0",
            WAIT_MINUTES="5",
        )
        full.update(env)
        return subprocess.run([str(SCRIPT)], input=stdin, capture_output=True, text=True, env=full)

    def set_os_runs(self, *runs):
        """The OS image runs the API lists on each successive look; the last repeats."""
        self.os_runs.mkdir(exist_ok=True)
        for n, r in enumerate(runs, 1):
            (self.os_runs / f"{n}.json").write_text(json.dumps({"workflow_runs": r if isinstance(r, list) else [r]}))

    def set_run_sequence(self, *bodies):
        """The qualification run on each successive read; the last repeats."""
        self.run_dir.mkdir(exist_ok=True)
        for n, b in enumerate(bodies, 1):
            (self.run_dir / f"{n}.json").write_text(b)

    def events(self):
        calls, _ = self.told()
        return [c.split()[1] for c in calls]

    def rerun_calls(self):
        return self.calls.read_text().splitlines() if self.calls.exists() else []

    def told(self):
        if not self.notify_calls.exists():
            return [], []
        data = [json.loads(line) for line in self.notify_data.read_text().splitlines() if line.strip()]
        return self.notify_calls.read_text().splitlines(), data

    def test_it_needs_to_know_the_run_the_attempt_the_url_and_notify(self):
        for bad in ({"RUN_ID": "abc"}, {"RUN_ID": ""}, {"ATTEMPT": "x"}, {"RUN_URL": ""}, {"NOTIFY": ""}):
            r = self.run_script(row() + "\n", **bad)
            self.assertEqual(r.returncode, 2, bad)
            self.assertEqual(self.rerun_calls(), [], bad)

    def test_it_rejects_a_bad_dry_run(self):
        self.assertEqual(self.run_script(row() + "\n", DRY_RUN="maybe").returncode, 2)
        self.assertEqual(self.run_script(row() + "\n", NOTIFY_DRY_RUN="maybe").returncode, 2)

    def test_a_dry_run_says_what_it_would_do_and_does_nothing(self):
        r = self.run_script(row() + "\n")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("Would re-run the failed jobs once (attempt 2): tenant-control-plane-join", r.stdout)
        self.assertEqual(self.rerun_calls(), [])
        self.assertEqual(self.told(), ([], []))

    def test_it_re_runs_the_failed_jobs_once_and_tells_the_thread(self):
        r = self.run_script(row() + "\n" + row(job="b", cls="forge-node-unreachable") + "\n", DRY_RUN="false")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("Re-ran the failed jobs once (attempt 2): forge-node-unreachable, tenant-control-plane-join", r.stdout)
        calls = self.rerun_calls()
        self.assertEqual(len(calls), 1)
        self.assertIn("repos/o/r/actions/runs/42/rerun-failed-jobs", calls[0])

        notify_calls, data = self.told()
        self.assertIn("trigger qualification:triage-rerun", notify_calls[0])
        self.assertIn("--reply-only", notify_calls[0])
        self.assertIn("--dry-run", notify_calls[0])
        self.assertEqual(
            data[0],
            {
                "next_attempt": "2",
                "classes": "forge-node-unreachable, tenant-control-plane-join",
                "run_url": "https://example.com/run/42",
            },
        )

    def test_the_message_is_sent_for_real_only_when_told_to(self):
        self.run_script(row() + "\n", DRY_RUN="false", NOTIFY_DRY_RUN="false")
        notify_calls, _ = self.told()
        self.assertNotIn("--dry-run", notify_calls[0])
        self.assertIn("--reply-only", notify_calls[0])

    def test_one_job_a_person_should_read_keeps_the_whole_run_from_being_re_run(self):
        for blocker in (row(job="b", cls="unknown", action="none"), row(job="b", cls="log-unavailable", action="none"),
                        row(job="b", cls="forge-capacity", action="wait-then-rerun")):
            r = self.run_script(row() + "\n" + blocker + "\n", DRY_RUN="false")
            self.assertEqual(r.returncode, 0, r.stderr)
            self.assertIn("Not re-run: a failed job is not one a re-run has fixed before", r.stdout)
            self.assertIn("`b`", r.stdout)
            self.assertEqual(self.rerun_calls(), [], blocker)

    def test_a_job_name_cannot_break_the_summary(self):
        r = self.run_script(row(job="x`\n## injected", cls="unknown", action="none") + "\n", DRY_RUN="false")
        self.assertIn("- `x  ## injected`: unknown", r.stdout)
        self.assertNotIn("\n## injected", r.stdout)
        r = self.run_script(row(job="a<b>c", cls="un<k>nown", action="none") + "\n", DRY_RUN="false")
        self.assertIn("- `a b c`: un k nown", r.stdout)
        self.assertNotIn("<", r.stdout)
        self.assertNotIn(">", r.stdout)

    def test_a_run_that_cannot_be_read_says_so_and_re_runs_nothing(self):
        r = self.run_script(row() + "\n", DRY_RUN="false", STUB_RUN_FAILS="1")
        self.assertNotEqual(r.returncode, 0)
        self.assertIn("could not be read from the API", r.stdout)
        self.assertEqual(self.rerun_calls(), [])
        self.assertEqual(self.told(), ([], []))

    def test_log_text_in_the_evidence_is_never_used(self):
        nasty = 'x", "action": "rerun-failed", "y": "\n$(id)'
        r = self.run_script(row(cls="unknown", action="none", evidence=nasty) + "\n", DRY_RUN="false")
        self.assertIn("Not re-run", r.stdout)
        self.assertEqual(self.rerun_calls(), [])

    def test_no_failed_job_re_runs_nothing(self):
        r = self.run_script("", DRY_RUN="false")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("Not re-run: no job of attempt 1 failed.", r.stdout)
        self.assertEqual(self.rerun_calls(), [])

    def image_row(self):
        return row(job="b", cls="os-image-not-published", action="rerun-image-build") + "\n"

    def test_a_failed_os_image_run_is_re_run_then_waited_for_then_the_run_is_re_run(self):
        self.set_os_runs(os_run(), os_run(), os_run(status="in_progress", conclusion=None, attempt=2),
                         os_run(conclusion="success", attempt=2))
        r = self.run_script(self.image_row(), DRY_RUN="false")
        self.assertEqual(r.returncode, 0, r.stderr)
        calls = self.rerun_calls()
        self.assertEqual(len(calls), 2, calls)
        self.assertIn(f"actions/runs/{OS_ID}/rerun-failed-jobs", calls[0])
        self.assertIn("actions/runs/42/rerun-failed-jobs", calls[1])
        self.assertEqual(self.events(), ["qualification:triage-image-wait", "qualification:triage-rerun"])
        _, data = self.told()
        self.assertEqual(data[0]["what"], "Started the failed jobs of")
        self.assertIn(f"actions/runs/{OS_ID}", data[0]["os_run_url"])
        self.assertIn("Re-ran the failed jobs of the OS image run 500", r.stdout)
        self.assertIn("Re-ran the failed jobs once (attempt 2): os-image-not-published", r.stdout)

    def test_an_os_image_run_still_running_is_waited_for_not_re_run(self):
        self.set_os_runs(os_run(status="in_progress", conclusion=None), os_run(status="queued", conclusion=None),
                         os_run(conclusion="success"))
        r = self.run_script(self.image_row(), DRY_RUN="false")
        self.assertEqual(r.returncode, 0, r.stderr)
        calls = self.rerun_calls()
        self.assertEqual(len(calls), 1, calls)
        self.assertIn("actions/runs/42/rerun-failed-jobs", calls[0])
        _, data = self.told()
        self.assertEqual(data[0]["what"], "Waiting for")

    def test_an_os_image_run_that_already_passed_is_not_waited_for(self):
        self.set_os_runs(os_run(conclusion="success"))
        r = self.run_script(self.image_row(), DRY_RUN="false")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(len(self.rerun_calls()), 1)
        self.assertEqual(self.events(), ["qualification:triage-rerun"])

    def test_an_os_image_run_that_failed_after_a_re_run_is_left_to_a_person(self):
        self.set_os_runs(os_run(attempt=2))
        r = self.run_script(self.image_row(), DRY_RUN="false")
        self.assertIn("failed again after a re-run", r.stdout)
        self.assertEqual(self.rerun_calls(), [])
        self.assertEqual(self.told(), ([], []))

    def test_an_os_image_run_that_was_cancelled_is_left_to_a_person(self):
        self.set_os_runs(os_run(conclusion="cancelled"))
        r = self.run_script(self.image_row(), DRY_RUN="false")
        self.assertIn("ended cancelled", r.stdout)
        self.assertEqual(self.rerun_calls(), [])

    def test_no_os_image_run_for_the_commit_is_left_to_a_person(self):
        # One for another commit does not count.
        self.set_os_runs(os_run(sha="b" * 40))
        r = self.run_script(self.image_row(), DRY_RUN="false")
        self.assertIn("no os-image-artifact.yml run of v0.24.0-beta.14 at this commit was found", r.stdout)
        self.assertEqual(self.rerun_calls(), [])

    def test_the_newest_os_image_run_of_the_commit_is_the_one_that_counts(self):
        old = os_run(run_id=300, conclusion="failure", attempt=2)
        old["created_at"] = "2026-11-20T02:10:12Z"
        self.set_os_runs([old, os_run(conclusion="success")])
        r = self.run_script(self.image_row(), DRY_RUN="false")
        self.assertEqual(len(self.rerun_calls()), 1, r.stdout)

    def test_an_os_image_run_that_fails_again_stops_the_chain_and_tells_the_thread(self):
        self.set_os_runs(os_run(), os_run(), os_run(status="in_progress", conclusion=None, attempt=2),
                         os_run(conclusion="failure", attempt=2))
        r = self.run_script(self.image_row(), DRY_RUN="false")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("Not re-run: the OS image run 500 ended failure.", r.stdout)
        calls = self.rerun_calls()
        self.assertEqual(len(calls), 1)
        self.assertIn(f"actions/runs/{OS_ID}/", calls[0])
        self.assertEqual(self.events(), ["qualification:triage-image-wait", "qualification:triage-image-stopped"])
        _, data = self.told()
        self.assertEqual(data[1]["reason"], "The OS image run 500 ended failure.")

    def test_a_wait_that_runs_out_stops_the_chain_and_tells_the_thread(self):
        self.set_os_runs(os_run(status="in_progress", conclusion=None))
        r = self.run_script(self.image_row(), DRY_RUN="false", WAIT_MINUTES="0")
        self.assertIn("had not finished after 0 minutes", r.stdout)
        self.assertEqual(self.rerun_calls(), [])
        self.assertEqual(self.events(), ["qualification:triage-image-wait", "qualification:triage-image-stopped"])

    def test_an_os_image_run_that_passed_by_publishing_nothing_is_not_enough(self):
        self.os_jobs.write_text(json.dumps(publish_jobs("skipped", "skipped")))
        self.set_os_runs(os_run(conclusion="success"))
        r = self.run_script(self.image_row(), DRY_RUN="false")
        self.assertIn("passed but published nothing", r.stdout)
        self.assertEqual(self.rerun_calls(), [])
        self.assertEqual(self.told(), ([], []))

    def test_an_os_image_run_with_a_failed_publish_job_is_not_enough(self):
        self.os_jobs.write_text(json.dumps(publish_jobs("success", "failure")))
        self.set_os_runs(os_run(conclusion="success"))
        r = self.run_script(self.image_row(), DRY_RUN="false")
        self.assertIn("published nothing", r.stdout)
        self.assertEqual(self.rerun_calls(), [])

    def use_real_payloads(self, os_runs, os_jobs):
        """The qualification run and the OS image run's listing and jobs, as GitHub gave them."""
        self.run_file.write_text((FIXTURES / "qualification-run-attempt-1-failed.json").read_text())
        self.os_runs.mkdir(exist_ok=True)
        if isinstance(os_runs, dict):
            (self.os_runs / "1.json").write_text(json.dumps({"workflow_runs": [os_runs]}))
        else:
            (self.os_runs / "1.json").write_text((FIXTURES / os_runs).read_text())
        self.os_jobs.write_text((FIXTURES / os_jobs).read_text())

    def test_real_payloads_a_passed_os_image_run_that_published_lets_the_run_be_re_run(self):
        self.use_real_payloads("os-image-runs-passed.json", "os-image-jobs-passed.json")
        r = self.run_script(self.image_row(), DRY_RUN="false", RUN_ID=REAL_RUN_ID)
        self.assertEqual(r.returncode, 0, r.stderr)
        calls = self.rerun_calls()
        self.assertEqual(len(calls), 1, calls)
        self.assertIn(f"actions/runs/{REAL_RUN_ID}/rerun-failed-jobs", calls[0])
        self.assertEqual(self.events(), ["qualification:triage-rerun"])
        self.assertIn("Re-ran the failed jobs once (attempt 2)", r.stdout)

    def test_real_payloads_failed_publish_jobs_are_not_enough(self):
        # The run passed at attempt 4, but these are the jobs of its failed attempt 2.
        self.use_real_payloads("os-image-runs-passed.json", "os-image-jobs-attempt-2-failed.json")
        r = self.run_script(self.image_row(), DRY_RUN="false", RUN_ID=REAL_RUN_ID)
        self.assertIn("published nothing", r.stdout)
        self.assertEqual(self.rerun_calls(), [])

    def test_real_payloads_an_os_image_run_that_failed_after_a_re_run_is_left_to_a_person(self):
        run = json.loads((FIXTURES / "os-image-run-attempt-2-failed.json").read_text())
        self.use_real_payloads(run, "os-image-jobs-attempt-2-failed.json")
        r = self.run_script(self.image_row(), DRY_RUN="false", RUN_ID=REAL_RUN_ID)
        self.assertIn(f"the OS image run {REAL_OS_ID} failed again after a re-run", r.stdout)
        self.assertEqual(self.rerun_calls(), [])
        self.assertEqual(self.told(), ([], []))

    def test_real_payloads_no_os_image_run_for_the_tag_is_left_to_a_person(self):
        self.use_real_payloads("os-image-runs-none.json", "os-image-jobs-passed.json")
        r = self.run_script(self.image_row(), DRY_RUN="false", RUN_ID=REAL_RUN_ID)
        self.assertIn("no os-image-artifact.yml run of v0.24.0-beta.16 at this commit was found", r.stdout)
        self.assertEqual(self.rerun_calls(), [])

    def test_the_real_payloads_hold_no_email_address(self):
        for f in sorted(FIXTURES.glob("*.json")):
            text = f.read_text()
            json.loads(text)
            found = re.findall(r"[\w.+-]+@[\w-]+\.[A-Za-z]{2,}", text)
            self.assertEqual(found, [], f"{f.name} holds an email address")

    def test_a_read_that_still_shows_the_failed_attempt_is_not_taken_for_the_retry_ending(self):
        # Right after the request the status can still be the one that failed.
        self.set_os_runs(os_run(), os_run(), os_run(), os_run(), os_run(status="in_progress", conclusion=None, attempt=2),
                         os_run(conclusion="success", attempt=2))
        r = self.run_script(self.image_row(), DRY_RUN="false")
        self.assertEqual(r.returncode, 0, r.stderr)
        calls = self.rerun_calls()
        self.assertEqual(len(calls), 2, calls)
        self.assertIn(f"actions/runs/{OS_ID}/rerun-failed-jobs", calls[0])
        self.assertIn("actions/runs/42/rerun-failed-jobs", calls[1])
        self.assertEqual(self.events(), ["qualification:triage-image-wait", "qualification:triage-rerun"])

    def test_a_status_that_never_moves_past_the_failed_attempt_runs_out_the_wait(self):
        self.set_os_runs(os_run())
        r = self.run_script(self.image_row(), DRY_RUN="false", WAIT_MINUTES="0")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("had not finished after 0 minutes", r.stdout)
        self.assertEqual(len(self.rerun_calls()), 1)
        self.assertEqual(self.events(), ["qualification:triage-image-wait", "qualification:triage-image-stopped"])

    def test_a_dry_run_checks_what_the_os_image_run_published_as_a_live_run_does(self):
        self.set_os_runs(os_run(conclusion="success"))
        self.os_jobs.write_text(json.dumps(publish_jobs("skipped", "skipped")))
        dry = self.run_script(self.image_row())
        live = self.run_script(self.image_row(), DRY_RUN="false")
        self.assertIn("passed but published nothing", dry.stdout)
        self.assertNotIn("Would re-run", dry.stdout)
        self.assertEqual(live.stdout.splitlines()[-1], dry.stdout.splitlines()[-1])
        self.assertEqual(self.rerun_calls(), [])

    def test_a_run_someone_re_ran_during_the_wait_is_not_re_run_again(self):
        self.set_os_runs(os_run(status="in_progress", conclusion=None), os_run(conclusion="success"))
        # Read once to decide, and again just before the request.
        self.set_run_sequence(run_json(), run_json(run_attempt=2, status="in_progress", conclusion=None))
        r = self.run_script(self.image_row(), DRY_RUN="false")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("the run changed meanwhile", r.stdout)
        self.assertEqual(self.rerun_calls(), [])
        # The thread was told the wait had begun, so it is told it ended, and why.
        self.assertEqual(self.events(), ["qualification:triage-image-wait", "qualification:triage-image-stopped"])
        self.assertIn("The run changed meanwhile", self.told()[1][-1]["reason"])

    def test_the_os_image_runs_are_asked_for_by_the_commit(self):
        self.set_os_runs(os_run(conclusion="success"))
        self.run_script(self.image_row())
        listed = (self.root / "listed").read_text()
        self.assertIn(f"head_sha={SHA}", listed)
        self.assertIn("event=push", listed)

    # The listing the run was found in can lag, so the run is read again, by id,
    # before the request: the first look is the listing, the second that read.
    def test_a_listing_that_lags_a_retry_that_already_failed_does_not_start_a_third_attempt(self):
        self.set_os_runs(os_run(), os_run(conclusion="failure", attempt=2))
        r = self.run_script(self.image_row(), DRY_RUN="false")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("failed again after a re-run", r.stdout)
        self.assertEqual(self.rerun_calls(), [])
        self.assertEqual(self.told(), ([], []))

    def test_a_listing_that_lags_a_retry_already_running_waits_for_it_without_another_request(self):
        self.set_os_runs(os_run(), os_run(status="in_progress", conclusion=None, attempt=2),
                         os_run(conclusion="success", attempt=2))
        r = self.run_script(self.image_row(), DRY_RUN="false")
        self.assertEqual(r.returncode, 0, r.stderr)
        calls = self.rerun_calls()
        self.assertEqual(len(calls), 1, calls)
        self.assertIn("actions/runs/42/rerun-failed-jobs", calls[0])
        self.assertEqual(self.events(), ["qualification:triage-image-wait", "qualification:triage-rerun"])
        self.assertEqual(self.told()[1][0]["what"], "Waiting for")

    def test_a_listing_that_lags_a_retry_that_already_passed_re_runs_the_qualification_only(self):
        self.set_os_runs(os_run(), os_run(conclusion="success", attempt=2))
        r = self.run_script(self.image_row(), DRY_RUN="false")
        self.assertEqual(r.returncode, 0, r.stderr)
        calls = self.rerun_calls()
        self.assertEqual(len(calls), 1, calls)
        self.assertIn("actions/runs/42/rerun-failed-jobs", calls[0])

    def test_a_failed_read_before_the_request_for_the_os_image_run_is_not_followed_by_one(self):
        self.set_os_runs(os_run())
        r = self.run_script(self.image_row(), DRY_RUN="false", STUB_BYID_FAILS="1")
        self.assertEqual(r.returncode, 1, r.stdout)
        self.assertIn("could not be read before its re-run", r.stdout)
        self.assertEqual(self.rerun_calls(), [])
        self.assertEqual(self.told(), ([], []))

    def test_one_failed_read_during_the_wait_does_not_end_it(self):
        self.set_os_runs(os_run(status="in_progress", conclusion=None), os_run(conclusion="success"))
        r = self.run_script(self.image_row(), DRY_RUN="false", STUB_BYID_FAILS="2")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.events(), ["qualification:triage-image-wait", "qualification:triage-rerun"])
        self.assertEqual(len(self.rerun_calls()), 1)

    def test_three_failed_reads_in_a_row_during_the_wait_end_it_and_the_thread_is_told(self):
        self.set_os_runs(os_run(status="in_progress", conclusion=None), os_run(conclusion="success"))
        r = self.run_script(self.image_row(), DRY_RUN="false", STUB_BYID_FAILS="3")
        self.assertEqual(r.returncode, 1, r.stdout)
        self.assertIn("could not be read while waiting", r.stdout)
        self.assertEqual(self.rerun_calls(), [])
        self.assertEqual(self.events(), ["qualification:triage-image-wait", "qualification:triage-image-stopped"])

    def test_a_failed_listing_is_not_reported_as_no_run_found(self):
        r = self.run_script(self.image_row(), DRY_RUN="false", STUB_LIST_FAILS="1")
        self.assertEqual(r.returncode, 1, r.stdout)
        self.assertIn("could not be read from the API", r.stdout)
        self.assertNotIn("was found", r.stdout)
        self.assertEqual(self.rerun_calls(), [])
        self.assertEqual(self.told(), ([], []))

    def test_failed_jobs_reads_are_not_reported_as_published_nothing(self):
        self.set_os_runs(os_run(conclusion="success"))
        for env in ({"DRY_RUN": "false"}, {}):
            r = self.run_script(self.image_row(), STUB_JOBS_FAILS="1", **env)
            self.assertEqual(r.returncode, 1, (env, r.stdout))
            self.assertIn("could not be read", r.stdout, env)
            self.assertNotIn("published nothing", r.stdout, env)
            self.assertEqual(self.rerun_calls(), [], env)

    def test_failed_jobs_read_after_the_wait_tells_the_thread(self):
        self.set_os_runs(os_run(status="in_progress", conclusion=None), os_run(conclusion="success"))
        r = self.run_script(self.image_row(), DRY_RUN="false", STUB_JOBS_FAILS="1")
        self.assertEqual(r.returncode, 1, r.stdout)
        self.assertNotIn("published nothing", r.stdout)
        self.assertEqual(self.rerun_calls(), [])
        self.assertEqual(self.events(), ["qualification:triage-image-wait", "qualification:triage-image-stopped"])

    def test_a_failed_read_of_the_run_after_the_wait_tells_the_thread(self):
        self.set_os_runs(os_run(status="in_progress", conclusion=None), os_run(conclusion="success"))
        # The first read decides; the one just before the re-run fails.
        r = self.run_script(self.image_row(), DRY_RUN="false", STUB_RUN_FAIL_FROM="2")
        self.assertEqual(r.returncode, 1, r.stdout)
        self.assertEqual(self.rerun_calls(), [])
        self.assertEqual(self.events(), ["qualification:triage-image-wait", "qualification:triage-image-stopped"])
        self.assertIn("could not be read before the re-run", self.told()[1][-1]["reason"])

    def test_a_run_that_changed_with_no_wait_announced_is_left_alone_quietly(self):
        self.set_run_sequence(run_json(), run_json(run_attempt=2, status="in_progress", conclusion=None))
        r = self.run_script(row() + "\n", DRY_RUN="false")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("the run changed meanwhile", r.stdout)
        self.assertEqual(self.told(), ([], []))

    def test_a_wait_written_with_a_leading_zero_is_decimal_not_octal(self):
        for value in ("08", "09", "010"):
            shutil.rmtree(self.os_runs, ignore_errors=True)
            self.set_os_runs(os_run(status="in_progress", conclusion=None))
            r = self.run_script(self.image_row(), WAIT_MINUTES=value, POLL_SECONDS="00")
            self.assertEqual(r.returncode, 0, (value, r.stderr))
            self.assertNotIn("value too great", r.stderr, value)
            self.assertIn(f"Would wait up to {int(value)} minutes", r.stdout, value)

    def test_a_live_wait_written_with_a_leading_zero_still_ends(self):
        self.set_os_runs(os_run(status="in_progress", conclusion=None), os_run(conclusion="success"))
        r = self.run_script(self.image_row(), DRY_RUN="false", WAIT_MINUTES="08", POLL_SECONDS="00")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertNotIn("value too great", r.stderr)
        self.assertEqual(self.events(), ["qualification:triage-image-wait", "qualification:triage-rerun"])

    def test_a_dry_run_of_the_chain_says_what_it_would_do_and_does_nothing(self):
        for runs, want in (
            ([os_run()], "Would re-run the failed jobs of the OS image run 500, wait up to 5 minutes"),
            ([os_run(status="in_progress", conclusion=None)], "Would wait up to 5 minutes for the OS image run 500"),
            ([os_run(conclusion="success")], "since the OS image run 500 passed"),
        ):
            shutil.rmtree(self.os_runs, ignore_errors=True)
            self.set_os_runs(*runs)
            r = self.run_script(self.image_row())
            self.assertIn(want, r.stdout)
            self.assertIn("Dry run: nothing was re-run", r.stdout)
            self.assertEqual(self.rerun_calls(), [])
            self.assertEqual(self.told(), ([], []))

    def test_an_image_failure_beside_a_person_s_failure_is_left_to_a_person(self):
        self.set_os_runs(os_run())
        r = self.run_script(self.image_row() + row(job="c", cls="unknown", action="none") + "\n", DRY_RUN="false")
        self.assertIn("Not re-run: a failed job is not one", r.stdout)
        self.assertIn("`c`", r.stdout)
        self.assertNotIn("`b`", r.stdout)
        self.assertEqual(self.rerun_calls(), [])

    def test_an_image_failure_beside_a_plain_re_run_failure_runs_the_chain(self):
        self.set_os_runs(os_run(conclusion="success"))
        r = self.run_script(self.image_row() + row() + "\n", DRY_RUN="false")
        self.assertIn("os-image-not-published, tenant-control-plane-join", r.stdout)
        self.assertEqual(len(self.rerun_calls()), 1)

    def test_the_chain_needs_a_full_sha(self):
        self.run_file.write_text(run_json(head_sha="abc"))
        r = self.run_script(self.image_row(), DRY_RUN="false")
        self.assertIn("not a full SHA", r.stdout)
        self.assertEqual(self.rerun_calls(), [])

    def test_a_re_run_of_the_os_image_run_that_cannot_be_started_fails_loudly(self):
        self.set_os_runs(os_run())
        r = self.run_script(self.image_row(), DRY_RUN="false", STUB_POST_FAILS="1")
        self.assertNotEqual(r.returncode, 0)
        self.assertIn("the request to re-run the OS image run 500 failed", r.stdout)
        self.assertEqual(self.told(), ([], []))

    def test_the_wait_settings_must_be_numbers(self):
        for bad in ({"WAIT_MINUTES": "x"}, {"POLL_SECONDS": "1; id"}):
            self.assertEqual(self.run_script(row() + "\n", **bad).returncode, 2, bad)


    def test_a_second_attempt_is_left_to_a_person(self):
        self.run_file.write_text(run_json(run_attempt=2))
        r = self.run_script(row(attempt="2") + "\n", DRY_RUN="false", ATTEMPT="2")
        self.assertIn("first attempt only", r.stdout)
        self.assertEqual(self.rerun_calls(), [])

    def test_a_run_someone_already_re_ran_is_not_re_run_again(self):
        self.run_file.write_text(run_json(run_attempt=2))
        r = self.run_script(row() + "\n", DRY_RUN="false")
        self.assertIn("already at attempt 2", r.stdout)
        self.assertEqual(self.rerun_calls(), [])

    def test_only_a_finished_failure_of_a_tag_push_is_re_run(self):
        # Each case also says why, so a wrong reason fails the test: a run that
        # has not finished has no conclusion, which once shifted the fields.
        cases = {
            "not a push": (run_json(event="pull_request"), "not a push of a version tag"),
            "not a tag": (run_json(head_branch="main"), "not a push of a version tag"),
            "a branch named like a flag": (run_json(head_branch="--force"), "not a push of a version tag"),
            "still running": (run_json(status="in_progress", conclusion=None), "is in_progress, not a finished failure"),
            "queued": (run_json(status="queued", conclusion=None), "is queued, not a finished failure"),
            "cancelled": (run_json(conclusion="cancelled"), "is completed (cancelled), not a finished failure"),
            "passed": (run_json(conclusion="success"), "is completed (success), not a finished failure"),
        }
        for name, (body, why) in cases.items():
            self.run_file.write_text(body)
            r = self.run_script(row() + "\n", DRY_RUN="false")
            self.assertEqual(r.returncode, 0, f"{name}: {r.stderr}")
            self.assertIn("Not re-run", r.stdout, name)
            self.assertIn(why, r.stdout, name)
            self.assertEqual(self.rerun_calls(), [], name)

    def test_a_re_run_that_cannot_be_started_fails_loudly_and_tells_no_one(self):
        r = self.run_script(row() + "\n", DRY_RUN="false", STUB_POST_FAILS="1")
        self.assertNotEqual(r.returncode, 0)
        self.assertIn("Not confirmed: the request to re-run the failed jobs", r.stdout)
        self.assertIn("This workflow run cannot be retried (HTTP 403)", r.stdout)
        self.assertEqual(self.told(), ([], []))

    def test_a_re_run_that_cannot_be_started_after_an_announced_wait_tells_the_thread(self):
        self.set_os_runs(os_run(status="in_progress", conclusion=None), os_run(conclusion="success"))
        r = self.run_script(self.image_row(), DRY_RUN="false", STUB_POST_FAILS="1", STUB_POST_FAILS_ON="actions/runs/42/")
        self.assertEqual(r.returncode, 1, r.stdout)
        self.assertEqual(self.events(), ["qualification:triage-image-wait", "qualification:triage-image-stopped"])
        self.assertIn("The request to re-run the failed jobs", self.told()[1][-1]["reason"])
        self.assertIn("HTTP 403", self.told()[1][-1]["reason"])

    def test_a_refused_request_for_the_os_image_run_says_why(self):
        self.set_os_runs(os_run())
        r = self.run_script(self.image_row(), DRY_RUN="false", STUB_POST_FAILS="1")
        self.assertEqual(r.returncode, 1, r.stdout)
        self.assertIn(f"re-run the OS image run {OS_ID} failed: gh: This workflow run cannot be retried (HTTP 403)", r.stdout)

    def test_reads_that_failed_when_the_wait_runs_out_are_not_a_run_that_had_not_finished(self):
        self.set_os_runs(os_run(status="in_progress", conclusion=None))
        # Two failed reads, then a read that shows it unfinished, then out of time.
        r = self.run_script(self.image_row(), DRY_RUN="false", WAIT_MINUTES="0", STUB_BYID_FAILS="2")
        self.assertEqual(r.returncode, 1, r.stdout)
        self.assertIn("could not be read while waiting, and the wait ran out", r.stdout)
        self.assertNotIn("had not finished", r.stdout)

    def test_a_message_that_cannot_be_sent_does_not_undo_the_re_run(self):
        r = self.run_script(row() + "\n", DRY_RUN="false", STUB_NOTIFY_FAILS="1")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(len(self.rerun_calls()), 1)
        self.assertIn("what was started carries on", r.stderr)


if __name__ == "__main__":
    unittest.main()
