<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# Notify action

Sends one event to Slack, in the thread the run's messages belong to. The
engine (`release/cmd/notify`) knows nothing about a repository: its config
file says who is told about which events and with what words.

## Use it from another repository

```yaml
- uses: dsx-ai-factory/nvke/.github/actions/notify@<full commit SHA>
  with:
    event: pipeline:failed
    config: .github/notify.yml          # this repository's own config
    token: ${{ secrets.NOTIFY_SLACK_BOT_TOKEN }}
    open-thread: "true"                 # exactly one job per run
    data: |
      summary=The nightly failed
```

- **Pin a full commit.** The tool is built from `release/` of the commit the
  action was fetched at, so the pin chooses the tool. The caller needs no
  checkout of this repository and no Go of its own; the action installs the Go
  of `release/go.mod` (`setup-go: "false"` keeps the caller's).
- **Write your own config.** Start from `release/notify.yml` and change the
  channels, the events and the wording. `notify validate --config <file>` checks
  it and lists the keys each template reads.
- **Check it without a bot.** `dry-run: "true"` prints what would be sent and
  needs no token.
- **The token** is passed in, because a composite action cannot read `secrets`.
  Keep it in an environment of the calling repository. An empty token sends
  nothing.

## Threads

The first message of a run starts a thread and the job that opened it
(`open-thread: "true"`) saves it as the artifact `notify-state-<run id>`
(7 days). Later jobs restore it and reply; they never start a second one. A
notification is a courtesy: every step is allowed to fail, so set
`continue-on-error` on the step that uses the action.

An event with no subscription in the config sends nothing and prints a warning;
the step still succeeds.
