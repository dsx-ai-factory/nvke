#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

# Prints the next release tag for a branch or commit without creating it.
# usage: release/hack/next-tag.sh <BRANCH> [<PRE-RELEASE>]
#
# The version is read from the conventional commits since the latest GA tag. A
# feat, or a breaking change of any type, bumps the minor; a fix bumps the patch.
# A breaking change is a ! after the type, or a BREAKING CHANGE footer in the
# body outside a fenced code block. The major is never bumped: 1.0 is cut by
# hand. With neither, nothing is releasable, and the script exits 3 having
# printed nothing on stdout.
#
# A release-<MAJOR>.<MINOR> branch, local or remote-tracking, freezes that
# version: it may be cut before the version has any GA, and the version's betas,
# candidates, GA and patches come from the branch while main moves on.
#
# - A commit on main, in no release branch, is numbered as above, then its minor
#   is bumped past every cut release branch, so main never claims a frozen
#   version.
# - A commit in a release branch takes the version of the oldest release branch
#   that contains it. Before that version's first GA the commit is
#   <MAJOR>.<MINOR>.0; after it, a feat or fix since the latest GA of that
#   version bumps the patch, and with neither the script exits 3.
#
# next_version prints the next release tag for a branch or commit.
# Args:
#   $1 - branch or other committish to inspect
#   $2 - prerelease label (e.g. "beta" or "rc") or empty for GA.
function next_version() {
    local branch="$1"
    local prerelease="$2"

    local prefix="v"
    local major minor patch
    local line latest_ga change
    line="$(release_line "${branch}")"
    if [[ -n "${line}" ]]; then
        major="${line%%.*}"
        minor="${line#*.}"
        latest_ga="$(git tag -l | grep "^${prefix}${major}\.${minor}\.[0-9]\+$" | sort -V | tail -1 || true)"
        if [[ -z "${latest_ga}" ]]; then
            patch=0
        else
            patch="$(cut -d. -f3 <<< "${latest_ga}")"
            change="$(change_kind "${latest_ga}..${branch}")"
            if [[ -z "${change}" ]]; then
                echo "nothing releasable since ${latest_ga}: no feat or fix commit" >&2
                exit 3
            fi
            patch=$((patch+1))
        fi
    else
        latest_ga="$(git tag -l | grep "^${prefix}[0-9]\+\.[0-9]\+\.[0-9]\+$" | sort -V | tail -1)"
        major="$(cut -d. -f1 <<< "${latest_ga#"${prefix}"}")"
        minor="$(cut -d. -f2 <<< "${latest_ga#"${prefix}"}")"
        patch="$(cut -d. -f3 <<< "${latest_ga#"${prefix}"}")"
        change="$(change_kind "${latest_ga}..${branch}")"
        case "${change}" in
            minor) minor=$((minor+1)); patch=0 ;;
            patch) patch=$((patch+1)) ;;
            *)
                echo "nothing releasable since ${latest_ga}: no feat or fix commit" >&2
                exit 3
                ;;
        esac
        while release_branch_exists "${major}" "${minor}"; do
            minor=$((minor+1))
            patch=0
        done
    fi

    local base="${prefix}${major}.${minor}.${patch}"
    if [[ -z "${prerelease}" ]]; then
        echo "${base}"
        return
    fi

    local latest_prerelease=$(git tag -l | grep "^${base}-${prerelease}\\.[0-9]\+$" | sort -V | tail -1)
    local n=1
    if [[ -n "${latest_prerelease}" ]]; then
        n=$(( $(cut -d. -f4 <<< "${latest_prerelease}") + 1 ))
    fi

    echo "${base}-${prerelease}.${n}"
}

# change_kind prints "minor" when a range holds a feat or a breaking change,
# "patch" when it holds a fix, and nothing when it holds neither.
# Args:
#   $1 - revision range to inspect
function change_kind() {
    local range="$1"

    # Read into variables rather than piped: grep -q exits on the first match,
    # and git log, killed by SIGPIPE, would fail the pipeline under pipefail.
    # The footer token is uppercase, and BREAKING-CHANGE is its synonym.
    #
    # The footer is looked for on any line of a body, not only in its last
    # paragraph. Git does not read BREAKING CHANGE as a trailer, so commit -s
    # puts the sign-off in a paragraph after it, and a squash merge joins every
    # commit's message into one body. A line inside a fenced code block is an
    # example rather than a footer, and each commit starts outside a fence, so
    # one left open cannot hide the next commit's footer. As in CommonMark, a
    # fence closes only on the opener's character, at least as many of it, and
    # nothing after them, so an example of a fence does not end the block. A
    # line indented four spaces or more is indented code, never a fence.
    local subjects bodies
    subjects="$(git log --format='%s' "${range}")"
    bodies="$(git log --format='%x1e%n%b' "${range}" | awk -v commit=$'\036' '
        $0 == commit { fenced = 0; next }
        /^ ? ? ?(```|~~~)/ {
            line = $0; sub(/^ */, "", line)
            ch = substr(line, 1, 1); n = 0
            while (substr(line, n + 1, 1) == ch) n++
            if (!fenced) { fenced = 1; fch = ch; flen = n }
            else if (ch == fch && n >= flen && substr(line, n + 1) ~ /^[ \t]*$/) fenced = 0
            next
        }
        !fenced')"
    if grep -Eq '^(feat(\([^)]*\))?!?|[a-z]+(\([^)]*\))?!):' <<< "${subjects}" \
        || grep -Eq '^BREAKING[ -]CHANGE: ' <<< "${bodies}"; then
        echo minor
    elif grep -Eq '^fix(\([^)]*\))?:' <<< "${subjects}"; then
        echo patch
    fi
}

# release_line prints <MAJOR>.<MINOR> of the oldest release branch, local or
# remote-tracking, that contains a committish, and nothing when none does.
# Args:
#   $1 - committish to inspect
function release_line() {
    git for-each-ref --contains "$1" --format='%(refname:lstrip=-1)' 'refs/heads/release-*' 'refs/remotes/*/release-*' \
        | sed -n 's/^release-\([0-9][0-9]*\.[0-9][0-9]*\)$/\1/p' | sort -uV | awk 'NR == 1'
}

# release_branch_exists succeeds when release-<MAJOR>.<MINOR> is a local branch
# or a remote-tracking branch of any remote.
# Args:
#   $1 - major version
#   $2 - minor version
function release_branch_exists() {
    local name="release-$1.$2"
    [[ -n "$(git for-each-ref --format='%(refname)' "refs/heads/${name}" "refs/remotes/*/${name}")" ]]
}

if [[ $# -lt 1 || $# -gt 2 ]]; then
    echo "usage: release/hack/next-tag.sh <BRANCH> [<PRE-RELEASE>]" >&2
    exit 1
fi

next_version "$1" "${2:-}"
