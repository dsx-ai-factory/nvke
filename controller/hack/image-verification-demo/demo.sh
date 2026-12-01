#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Node image verification demo: provisions a node through the controller's NICo
# client with image verification enabled, once per scenario, and prints PASS or
# FAIL with what the controller did. Exits non-zero when any scenario fails.
#
# Each scenario is a TestDemo subtest in internal/imageprovenance: the real
# CreateMachine and verifier against an in-memory management cluster, with only
# nvkr stubbed. It needs Go and python3, and no registry, credentials or cluster.
# See docs/operate/verify-node-images.md.

set -euo pipefail

case "${1:-}" in
  "") ;;
  -h | --help)
    sed -n '5,12p' "$0" | sed 's/^# \{0,1\}//'
    exit 0
    ;;
  *)
    echo "unknown argument: $1 (see --help)" >&2
    exit 2
    ;;
esac

controller="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
results="$(mktemp)"
trap 'rm -f "${results}"' EXIT

echo "Node image verification demo (imageVerification.enabled, not permissive)"
echo

set +e
(cd "${controller}" && go test -count=1 -run '^TestDemo$' -v ./internal/imageprovenance/) >"${results}" 2>&1
go_status=$?

# Print each scenario's result and what the controller did.
python3 - "${results}" <<'EOF'
import re
import sys

runs, logs, results, current = [], {}, {}, None
for line in open(sys.argv[1], encoding="utf-8"):
    if m := re.match(r"=== RUN\s+TestDemo/(\S+)", line):
        current = m.group(1)
        runs.append(current)
        logs[current] = []
    elif m := re.match(r"\s+demo_test\.go:\d+: (provisioned|refused): (.*)", line):
        if current:
            logs[current].append(f"{m.group(1)}: {m.group(2)}")
    elif m := re.match(r"\s*--- (PASS|FAIL): TestDemo/(\S+)", line):
        results[m.group(2)] = m.group(1)

if not runs:
    sys.exit(1)
failed = 0
for name in runs:
    result = results.get(name, "FAIL")
    failed += result != "PASS"
    print(f"{result}  {name.replace('_', ' ')}")
    for entry in logs[name]:
        print(f"      {entry}")
print()
print(f"{len(runs) - failed}/{len(runs)} provisioning scenarios passed")
sys.exit(1 if failed else 0)
EOF
parse_status=$?
set -e

if ((go_status != 0 || parse_status != 0)); then
  if ! grep -q '=== RUN' "${results}"; then
    echo "the demo scenarios did not run:" >&2
    tail -20 "${results}" >&2
  fi
  exit 1
fi
