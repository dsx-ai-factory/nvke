#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Shows, on the local CAPD stack, that an NVKE workload cluster passes the CIS
# scan when created, and still passes with the same findings after a node pool
# scale-up and a control-plane upgrade. Runs the e2e entry "CAPD CIS demo"
# (controller/test/e2e/tenant_test.go), prints PASS or FAIL per scenario, and
# exits non-zero on any failure. Bash 3.2 compatible, for macOS's /bin/bash.
set -euo pipefail

repo="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
state_dir="${CIS_DEMO_STATE_DIR:-${repo}/controller/.local/cis-demo/$(date -u +%Y%m%dT%H%M%SZ)}"
mkdir -p "${state_dir}"

rc=0
LOCAL_NKE_E2E_LABEL_FILTER=cis-demo LOCAL_NKE_E2E_STATE_DIR="${state_dir}" \
  "${repo}/controller/hack/local-backend-e2e.sh" || rc=$?

# The entry's specs from the JUnit report, as [{name, status}].
specs="$(yq -p xml -o json --xml-attribute-prefix='+@' '.' "${state_dir}/junit.xml" 2>/dev/null | jq -c '
  [.. | objects | select(has("+@name") and has("+@status"))
    | select(.["+@name"] | contains(" CAPD CIS demo "))
    | {name: .["+@name"], status: .["+@status"]}]' 2>/dev/null || echo '[]')"

if [[ "${specs}" == "[]" ]]; then
  printf 'FAIL  the e2e run exited %d before any spec ran; see %s\n' "${rc}" "${state_dir}"
  exit 1
fi

# findings prints a scan's FAIL and WARN findings, one "role check status" a line.
findings() {
  jq -r '[(.outcome.excepted // []), (.outcome.violations // [])] | add
    | map("\(.role) \(.result.test_number) \(.result.status)") | unique | .[]' \
    "${state_dir}"/artifacts/kube-bench/*/"${1// /-}"/results.json 2>/dev/null || true
}

failed=0
scenario_failed=0

# expect_spec fails the scenario unless every spec whose name contains $1
# passed, and there is one.
expect_spec() {
  jq -e --arg t "$1" 'map(select(.name | contains($t))) | length > 0 and all(.status == "passed")' <<<"${specs}" >/dev/null && return 0
  printf '  FAIL  %s\n' "$1"
  scenario_failed=1
}

# expect_same_findings fails the scenario unless the scan taken "$1" has the
# first scan's findings, and prints the difference.
expect_same_findings() {
  local base after
  base="$(findings "after creation")"
  after="$(findings "$1")"
  [[ -n "${base}" && "${base}" == "${after}" ]] && return 0
  printf '  FAIL  the scan %s has different findings from the scan after creation (< before, > after):\n' "$1"
  diff <(printf '%s\n' "${base}") <(printf '%s\n' "${after}") | sed -n 's/^[<>]/        &/p' || true
  scenario_failed=1
}

verdict() {
  if ((scenario_failed)); then
    printf 'FAIL  %s\n' "$1"
    failed=1
  else
    printf 'PASS  %s\n' "$1"
  fi
  scenario_failed=0
}

printf '\n== Summary\n'
expect_spec "creates the cluster"
expect_spec "brings every desired node to Ready"
expect_spec "passes the CIS benchmark scan after creation"
verdict "1. a fresh cluster passes the CIS scan"

expect_spec "scales the node pools up"
expect_spec "passes the CIS benchmark scan with the node pools scaled up"
expect_same_findings "with the node pools scaled up"
expect_spec "upgrades the control plane Kubernetes version to"
expect_spec "passes the CIS benchmark scan after the upgrade"
expect_same_findings "after the upgrade"
verdict "2. the scan still passes, with the same findings, after a scale-up and an upgrade"

if ((rc != 0)); then
  printf 'FAIL  the e2e run exited %d; see %s/e2e.log\n' "${rc}" "${state_dir}"
  failed=1
fi
printf 'Results: %s\n' "${state_dir}"
exit "${failed}"
