#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

# Re-runs the failed jobs of a qualification run once, when the triage rules say
# a re-run is what has fixed every one of its failures before. It reads the
# one-object-per-line output of `FORMAT=jsonl release/hack/triage-run.sh` on
# standard input, says what it decided as Markdown, and tells the run's Slack
# thread when it re-ran.
# usage: ATTEMPT=1 FORMAT=jsonl release/hack/triage-run.sh <RUN_ID> | release/hack/triage-rerun.sh
#
# It re-runs only when all of these hold, and says which one did not:
#   - the run is a push of a version tag, finished, and failed;
#   - the attempt that was triaged is the first, and still the latest: a re-run
#     is the one automatic retry, so a second failure is left to a person, and a
#     run someone already re-run is not re-run again;
#   - every failed job's rule names the action rerun-failed or rerun-image-build.
#     A job the rules do not know, or want a person to read, keeps the whole run
#     from being re-run, because re-running the failed jobs re-runs it too.
#
# A failure that names rerun-image-build is the OS image for the tag not being
# published, so the build is fixed first. The OS image run of the same tag and
# commit is found. One still running is waited for. One that failed is re-run
# once, and waited for; one that failed after someone re-ran it is left to a
# person. The run is re-run only when the OS image run passed and published.
#
# Environment:
#   RUN_ID    the run (required)
#   ATTEMPT   the attempt that was triaged (required)
#   GH_REPO   owner/name of the repository (default: GITHUB_REPOSITORY)
#   GH_TOKEN  a token that can write Actions, for gh; not read on a dry run
#   RUN_URL   the run's URL, which the message links to (required)
#   DRY_RUN   true says what it would do and re-runs nothing (default: true)
#   OS_IMAGE_WORKFLOW  the OS image workflow's file (default: os-image-artifact.yml)
#   WAIT_MINUTES       how long to wait for the OS image run (default: 75)
#   POLL_SECONDS       how often to look while waiting (default: 60)
#   NOTIFY    the notify command (required, as for triage-post.sh)
#   NOTIFY_CONFIG, STATE_DIR, NOTIFY_STATE_KEY, SLACK_BOT_TOKEN
#             as for triage-post.sh; the message is sent as a dry run unless
#             NOTIFY_DRY_RUN is false (default: true)

run="${RUN_ID:-}"
if [[ ! "${run}" =~ ^[0-9]+$ ]]; then
    echo "set RUN_ID to the run's number, got '${run}'" >&2
    exit 2
fi

attempt="${ATTEMPT:-}"
if [[ ! "${attempt}" =~ ^[0-9]+$ ]]; then
    echo "set ATTEMPT to the attempt that was triaged, got '${attempt}'" >&2
    exit 2
fi

repo="${GH_REPO:-${GITHUB_REPOSITORY:-}}"
if [[ -z "${repo}" ]]; then
    echo "set GH_REPO to owner/name" >&2
    exit 2
fi

if [[ -z "${RUN_URL:-}" ]]; then
    echo "set RUN_URL to the run's URL" >&2
    exit 2
fi

if [[ -z "${NOTIFY:-}" ]]; then
    echo "set NOTIFY to the notify command" >&2
    exit 2
fi

dry="${DRY_RUN:-true}"
notify_dry="${NOTIFY_DRY_RUN:-true}"
for v in "${dry}" "${notify_dry}"; do
    if [[ "${v}" != true && "${v}" != false ]]; then
        echo "DRY_RUN and NOTIFY_DRY_RUN must be true or false, got '${v}'" >&2
        exit 2
    fi
done

for v in "${WAIT_MINUTES:-75}" "${POLL_SECONDS:-60}"; do
    if [[ ! "${v}" =~ ^[0-9]+$ ]]; then
        echo "WAIT_MINUTES and POLL_SECONDS must be numbers, got '${v}'" >&2
        exit 2
    fi
done
# 10# reads the digits as decimal: bash takes a leading zero (08) for octal and
# the arithmetic after the wait began would fail.
wait_minutes=$((10#${WAIT_MINUTES:-75}))
poll=$((10#${POLL_SECONDS:-60}))
os_workflow="${OS_IMAGE_WORKFLOW:-os-image-artifact.yml}"

read -r -a notify <<<"${NOTIFY}"
state="${STATE_DIR:-.notify/cache}"
config="${NOTIFY_CONFIG:-release/notify.yml}"

work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT

echo "## Automatic re-run of run ${run}"
echo

# decline says why nothing was re-run, and stops. It is not a failure: most
# failures are left to a person.
decline() {
    echo "Not re-run: $1"
    exit 0
}

# announced turns true once the thread was told a wait for the OS image began.
# From then on an early end is reported to the thread through stop, not declined
# quietly.
announced=false

# unreadable ends the script when a call to the API failed, as opposed to
# returning what was asked for: that says nothing about the run, so it is not
# reported as a finding about it. After an announced wait the thread is told it
# ended; either way the step fails, so the failure is not mistaken for a decision.
unreadable() {
    if [[ "${announced}" == true ]]; then
        stop "$1" 1
    fi
    echo "Not re-run: $1"
    exit 1
}

cat >"${work}/rows.jsonl"

if [[ ! -s "${work}/rows.jsonl" ]]; then
    decline "no job of attempt ${attempt} failed."
fi

# The run itself, from the API and not from anything the caller says about it.
# The conclusion is last because a run that has not finished has none, and read
# collapses adjacent tabs, so an empty field anywhere else would shift the rest.
read_run() {
    local info
    info="$(gh api "repos/${repo}/actions/runs/${run}" \
        --jq '[.status, .event, .run_attempt, .head_branch, .head_sha, .conclusion // ""] | @tsv')" || return 1
    IFS=$'\t' read -r status event latest head sha conclusion <<<"${info}"
}
read_run || unreadable "run ${run} could not be read from the API, so nothing was decided."

if [[ "${event}" != push || ! "${head}" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$ ]]; then
    decline "the run is not a push of a version tag."
fi

if [[ "${status}" != completed || "${conclusion}" != failure ]]; then
    decline "the run is ${status}${conclusion:+ (${conclusion})}, not a finished failure."
fi

if [[ "${attempt}" != 1 ]]; then
    decline "attempt ${attempt} was triaged; the automatic re-run is for the first attempt only."
fi

if [[ "${latest}" != "${attempt}" ]]; then
    decline "the run is already at attempt ${latest}; someone re-ran it."
fi

# Every failed job must be one a re-run has fixed before. Only the class and the
# action are read from the rows, and the action only to compare it with one
# word; the evidence, which is log text, is never used.
if jq -es 'any(.[]; .action != "rerun-failed" and .action != "rerun-image-build")' "${work}/rows.jsonl" >/dev/null; then
    echo "Not re-run: a failed job is not one a re-run has fixed before, and re-running the failed jobs re-runs it too."
    echo
    # A job's name comes from the workflow and may hold anything, so it goes
    # through jq to one line with no backtick.
    jq -r 'select(.action != "rerun-failed" and .action != "rerun-image-build")
           | "- `\(.job | gsub("[`<>\r\n]"; " "))`: \(.class | gsub("[`<>\r\n]"; " ")), left to a person"' "${work}/rows.jsonl"
    exit 0
fi

classes="$(jq -rs '[.[].class] | unique | join(", ")' "${work}/rows.jsonl")"
next=$((attempt + 1))

# tell_thread sends one notification to the run's thread, as a dry run unless
# NOTIFY_DRY_RUN is false. The thread is told after the thing it describes, or
# before a wait it would not otherwise hear about; a message that cannot be sent
# never undoes anything.
tell_thread() {
    local event="$1" data="$2"
    local args=(trigger "${event}" --config "${config}" --state-dir "${state}" --reply-only)
    if [[ "${notify_dry}" == true ]]; then
        args+=(--dry-run)
    fi
    printf '%s' "${data}" >"${work}/data.json"
    "${notify[@]}" "${args[@]}" --data-file "${work}/data.json" ||
        echo "The thread could not be told; what was started carries on." >&2
}

# request_rerun asks for the failed jobs of run $1 to be re-run. When GitHub
# refuses, what it said is left in rerun_error, on one line: a run whose
# artifacts have expired is refused, and nothing started, which "it may have
# started" alone does not tell a person from a request that did go through.
rerun_error=""
request_rerun() {
    rerun_error=""
    rerun_error="$(gh api -X POST "repos/${repo}/actions/runs/$1/rerun-failed-jobs" 2>&1 >/dev/null)" || {
        rerun_error="$(printf '%s' "${rerun_error}" | tr '\n' ' ')"
        return 1
    }
}

# rerun_run re-runs this run's failed jobs, once. It reads the run again first:
# a wait is long enough for someone to have re-run it, and a second re-run would
# break the one-retry limit.
rerun_run() {
    read_run || unreadable "run ${run} could not be read before the re-run, so it was not re-run."
    if [[ "${status}" != completed || "${conclusion}" != failure || "${latest}" != "${attempt}" ]]; then
        local why="the run changed meanwhile (${status}${conclusion:+, ${conclusion}}, attempt ${latest}), so it is left alone."
        if [[ "${announced}" == true ]]; then
            stop "${why}"
        fi
        decline "${why}"
    fi

    # A refusal is written to the summary, not only to the log, so the reason is
    # where a person looks; it is a failure of the step. No one is told, unless a
    # wait was announced: then the thread hears that the re-run did not happen.
    if ! request_rerun "${run}"; then
        local refused="the request to re-run the failed jobs (${classes}) failed: ${rerun_error:-no reason given}. Check the run before retrying; it may have started."
        if [[ "${announced}" == true ]]; then
            stop "${refused}" 1
        fi
        echo "Not confirmed: ${refused}"
        exit 1
    fi
    echo "Re-ran the failed jobs once (attempt ${next}): ${classes}."

    tell_thread qualification:triage-rerun "$(jq -nc --arg next "${next}" --arg classes "${classes}" --arg url "${RUN_URL}" \
        '{next_attempt: $next, classes: $classes, run_url: $url}')"
    exit 0
}

# --- The OS image chain ------------------------------------------------------

# os_run prints the newest run of the OS image workflow for this tag and commit
# as: id, status, attempt, conclusion. The conclusion is last because a run that
# has not finished has none, and read collapses adjacent tabs. Nothing is
# printed when there is no such run.
os_run() {
    gh api "repos/${repo}/actions/workflows/${os_workflow}/runs?event=push&branch=${head}&head_sha=${sha}&per_page=30" \
        --jq "[.workflow_runs[] | select(.head_sha == \"${sha}\")] | sort_by(.created_at) | last
              | if . == null then empty else [.id, .status, .run_attempt, .conclusion // \"\"] | @tsv end"
}

read_os_run() {
    local out
    out="$(os_run)" || return 2
    [[ -n "${out}" ]] || return 1
    IFS=$'\t' read -r os_id os_status os_attempt os_conclusion <<<"${out}"
}

# read_os_run_by_id reads the run found above by its id, which is fresher than
# the listing os_run reads, and sets the same variables.
read_os_run_by_id() {
    local out
    out="$(gh api "repos/${repo}/actions/runs/${os_id}" \
        --jq '[.id, .status, .run_attempt, .conclusion // ""] | @tsv')" || return 1
    [[ -n "${out}" ]] || return 1
    IFS=$'\t' read -r os_id os_status os_attempt os_conclusion <<<"${out}"
}

# published says whether the OS image run published something and nothing
# failed: a run that passed by skipping its publish jobs published nothing. It
# returns 1 for that, and 2 when the jobs could not be read at all.
published() {
    local out
    out="$(gh api "repos/${repo}/actions/runs/${os_id}/jobs?per_page=100" \
        --jq '[.jobs[] | select(.name | startswith("Publish to ")) | .conclusion]
              | (map(select(. == "success")) | length) > 0
                and (map(select(. == "failure" or . == "cancelled")) | length) == 0')" || return 2
    [[ "${out}" == true ]]
}

# classify_os_run sets what, in image_chain, from the OS image run as last read:
# "Waiting for" a run still going, "" for one that passed, "Started the failed
# jobs of" for one that failed at attempt 1, which is the only one re-run. A run
# that failed again, or ended otherwise, is left to a person.
classify_os_run() {
    if [[ "${os_status}" != completed ]]; then
        what="Waiting for"
    elif [[ "${os_conclusion}" == success ]]; then
        what=""
    elif [[ "${os_conclusion}" == failure && "${os_attempt}" == 1 ]]; then
        what="Started the failed jobs of"
    elif [[ "${os_conclusion}" == failure ]]; then
        decline "the OS image run ${os_id} failed again after a re-run; that is left to a person."
    else
        decline "the OS image run ${os_id} ended ${os_conclusion}, not a failure a re-run is known to fix."
    fi
}

image_chain() {
    if [[ ! "${sha}" =~ ^[0-9a-f]{40}$ ]]; then
        decline "the run's commit is not a full SHA, so its OS image run cannot be found."
    fi
    local rc=0
    read_os_run || rc=$?
    if ((rc == 2)); then
        unreadable "the ${os_workflow} runs of ${head} could not be read from the API, so nothing was decided."
    elif ((rc != 0)); then
        decline "no ${os_workflow} run of ${head} at this commit was found."
    fi
    local os_url="https://github.com/${repo}/actions/runs/${os_id}"
    local what=""
    classify_os_run

    if [[ "${dry}" == true ]]; then
        case "${what}" in
            "")
                # A run that passed can be checked now, as the live run does.
                rc=0
                published || rc=$?
                if ((rc == 2)); then
                    unreadable "the jobs of the OS image run ${os_id} could not be read, so nothing was decided."
                elif ((rc != 0)); then
                    decline "the OS image run ${os_id} passed but published nothing, so a re-run would fail the same way."
                fi
                echo "Would re-run the failed jobs once (attempt ${next}): ${classes}, since the OS image run ${os_id} passed. Dry run: nothing was re-run."
                ;;
            "Waiting for") echo "Would wait up to ${wait_minutes} minutes for the OS image run ${os_id}, then re-run the failed jobs once (attempt ${next}), if it published: ${classes}. Dry run: nothing was re-run." ;;
            *) echo "Would re-run the failed jobs of the OS image run ${os_id}, wait up to ${wait_minutes} minutes, then re-run the failed jobs once (attempt ${next}), if it published: ${classes}. Dry run: nothing was re-run." ;;
        esac
        exit 0
    fi

    # stop ends the chain after the thread was told it had begun, so the thread
    # hears that it ended, and why.
    stop() {
        echo "Not re-run: $1"
        tell_thread qualification:triage-image-stopped "$(jq -nc --arg reason "$1" --arg url "${os_url}" \
            '{reason: (($reason | .[0:1] | ascii_upcase) + $reason[1:]), os_run_url: $url}')"
        exit "${2:-0}"
    }

    if [[ "${what}" == "Started the failed jobs of" ]]; then
        # The listing the run was found in can lag: someone's re-run may have
        # started, or failed, since. The request names the run and not the attempt
        # it was decided on, so the run is read again, by id, and judged again,
        # and a second re-run of it is never requested.
        read_os_run_by_id || unreadable "the OS image run ${os_id} could not be read before its re-run, so nothing was decided."
        classify_os_run
    fi

    if [[ -n "${what}" ]]; then
        # A finished status counts only from this attempt on. Right after the
        # request a read can still show the attempt that failed, finished, and
        # that must not be taken for the retry's own end.
        local floor="${os_attempt}"
        if [[ "${what}" == "Started the failed jobs of" ]]; then
            if ! request_rerun "${os_id}"; then
                echo "Not confirmed: the request to re-run the OS image run ${os_id} failed: ${rerun_error:-no reason given}. Check it before retrying; it may have started."
                exit 1
            fi
            floor=$((os_attempt + 1))
            echo "Re-ran the failed jobs of the OS image run ${os_id}."
        else
            echo "The OS image run ${os_id} is still running; waiting for it."
        fi
        tell_thread qualification:triage-image-wait "$(jq -nc --arg what "${what}" --arg os "${os_url}" --arg url "${RUN_URL}" \
            '{what: $what, os_run_url: $os, run_url: $url}')"
        announced=true

        local deadline=$((SECONDS + wait_minutes * 60))
        # One failed read (a 502, a rate limit) is not the end of a wait that can
        # last over an hour; three in a row is.
        local fails=0
        while :; do
            if read_os_run_by_id; then
                fails=0
                [[ "${os_status}" == completed && "${os_attempt}" -ge "${floor}" ]] && break
            elif ((++fails >= 3)); then
                unreadable "the OS image run ${os_id} could not be read while waiting."
            fi
            if ((SECONDS >= deadline)); then
                # Reads that failed up to here are not a run that had not finished.
                if ((fails > 0)); then
                    unreadable "the OS image run ${os_id} could not be read while waiting, and the wait ran out."
                fi
                stop "the OS image run ${os_id} had not finished after ${wait_minutes} minutes."
            fi
            sleep "${poll}"
        done
        if [[ "${os_conclusion}" != success ]]; then
            stop "the OS image run ${os_id} ended ${os_conclusion}."
        fi
    fi

    rc=0
    published || rc=$?
    if ((rc == 2)); then
        unreadable "the jobs of the OS image run ${os_id} could not be read, so it was not re-run."
    elif ((rc != 0)); then
        if [[ -n "${what}" ]]; then
            stop "the OS image run ${os_id} passed but published nothing."
        fi
        decline "the OS image run ${os_id} passed but published nothing, so a re-run would fail the same way."
    fi
    rerun_run
}

if jq -es 'any(.[]; .action == "rerun-image-build")' "${work}/rows.jsonl" >/dev/null; then
    image_chain
fi

if [[ "${dry}" == true ]]; then
    echo "Would re-run the failed jobs once (attempt ${next}): ${classes}. Dry run: nothing was re-run."
    exit 0
fi

rerun_run
