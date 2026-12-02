#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Runs the CIS demo on the local CAPD stack. The demo checks three scenarios:
#   1. A new NVKE workload cluster passes the CIS scan.
#   2. The scan still passes, with the same findings, after a node pool
#      scale-up and a control-plane upgrade.
#   3. A scan finds a setting that was changed on the running cluster.
# The script runs the e2e entry "CAPD CIS demo" in
# test/e2e/tenant_test.go and prints PASS or FAIL for each scenario.
# It exits with a non-zero status if a scenario or the e2e run fails. It runs
# under Bash 3.2, the /bin/bash that macOS ships.
set -euo pipefail

repo="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
state_dir="${CIS_DEMO_STATE_DIR:-${repo}/controller/.local/cis-demo/$(date -u +%Y%m%dT%H%M%SZ)}"
mkdir -p "${state_dir}"
# local-backend-e2e.sh changes directory before it reads the state directory,
# so it needs an absolute path.
state_dir="$(cd "${state_dir}" && pwd)"

rc=0
LOCAL_NKE_E2E_LABEL_FILTER=cis-demo LOCAL_NKE_E2E_STATE_DIR="${state_dir}" \
  "${repo}/controller/hack/local-backend-e2e.sh" || rc=$?

# Reads the entry's specs from the JUnit report into a JSON array of
# {name, status} objects.
specs="$(yq -p xml -o json --xml-attribute-prefix='+@' '.' "${state_dir}/junit.xml" 2>/dev/null | jq -c '
  [.. | objects | select(has("+@name") and has("+@status"))
    | select(.["+@name"] | contains(" CAPD CIS demo "))
    | {name: .["+@name"], status: .["+@status"]}]' 2>/dev/null || echo '[]')"

if [[ "${specs}" == "[]" ]]; then
  printf 'FAIL  the e2e run exited %d before any spec ran, see %s\n' "${rc}" "${state_dir}"
  exit 1
fi

# findings prints the FAIL and WARN findings of the scan taken "$1", one
# "role check status" per line.
findings() {
  jq -r '[(.outcome.excepted // []), (.outcome.violations // [])] | add
    | map("\(.role) \(.result.test_number) \(.result.status)") | unique | .[]' \
    "${state_dir}"/artifacts/kube-bench/*/"${1// /-}"/results.json 2>/dev/null || true
}

failed=0
scenario_failed=0

# expect_spec fails the scenario unless at least one spec name contains $1 and
# each spec whose name contains $1 passed.
expect_spec() {
  jq -e --arg t "$1" 'map(select(.name | contains($t))) | length > 0 and all(.status == "passed")' <<<"${specs}" >/dev/null && return 0
  printf '  FAIL  %s\n' "$1"
  scenario_failed=1
}

# expect_same_findings fails the scenario when the scan taken "$1" reports
# different findings from the scan after creation, and prints the difference.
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

expect_spec "loosens the API server manifest's file mode on a control-plane node"
expect_spec "reports the loosened file mode in a CIS benchmark scan"
expect_spec "restores the file mode and passes the CIS benchmark scan again"
verdict "3. a scan catches a setting changed on the running cluster"

if ((rc != 0)); then
  printf 'FAIL  the e2e run exited %d, see %s/e2e.log\n' "${rc}" "${state_dir}"
  failed=1
fi
printf 'Results: %s\n' "${state_dir}"
exit "${failed}"
