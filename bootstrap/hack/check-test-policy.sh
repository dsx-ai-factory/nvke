#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "${repo_root}"

policy_file="${1:-.github/workflows/bootstrap/controller-test-policy.json}"
ginkgo_bin="${GINKGO:-${repo_root}/bootstrap/bin/ginkgo}"
failed=0

if [[ ! -f "${policy_file}" ]]; then
	echo "ERROR: policy file not found: ${policy_file}" >&2
	exit 1
fi

if [[ ! -x "${ginkgo_bin}" ]]; then
	echo "ERROR: ginkgo binary not found at ${ginkgo_bin}; run 'make -C bootstrap ginkgo'" >&2
	exit 1
fi

test_files="$(
	find bootstrap -name '*_test.go' ! -type d -print | LC_ALL=C sort
)"
while IFS= read -r file; do
	[[ -n "${file}" ]] || continue
	if ! jq -e --arg file "${file}" '(.ginkgoSpecs | has($file)) or (.goTestFiles | index($file) != null)' "${policy_file}" >/dev/null; then
		echo "::error file=${file}::Test file is not in ${policy_file}. Add a YAML fixture under bootstrap/controllers/testdata instead."
		echo "::error file=${file}::See bootstrap/docs/writing-tests.md"
		failed=1
	fi
done <<< "${test_files}"

if ((failed)); then
	exit 1
fi

while IFS=$'\t' read -r file expected; do
	actual="$(
		"${ginkgo_bin}" outline --format json "${file}" |
			jq '[.. | objects | select(.spec == true)] | length'
	)"
	if ((actual != expected)); then
		echo "::error file=${file}::Found ${actual} Ginkgo specs; expected ${expected}. Add a YAML fixture under bootstrap/controllers/testdata instead."
		failed=1
	fi
done < <(
	jq -r '.ginkgoSpecs | to_entries[] | [.key, .value] | @tsv' "${policy_file}"
)

expected_ordinary_tests="$(jq -r '.ordinaryGoTests[]' "${policy_file}")"
actual_ordinary_tests="$(
	go test ./bootstrap/... -run '^$' -list '^(Test|Benchmark|Fuzz)' |
		awk '/^(Test|Benchmark|Fuzz)[[:alnum:]_]*$/ { print }' |
		LC_ALL=C sort
)"
if [[ "${actual_ordinary_tests}" != "${expected_ordinary_tests}" ]]; then
	echo "::error file=bootstrap/controllers::The ordinary Go test allowlist changed. Add controller coverage as YAML fixtures under bootstrap/controllers/testdata instead."
	echo "Expected:"
	printf '%s\n' "${expected_ordinary_tests:-<none>}"
	echo "Found:"
	printf '%s\n' "${actual_ordinary_tests:-<none>}"
	failed=1
fi

if ((failed)); then
	echo "See bootstrap/docs/writing-tests.md."
	exit 1
fi

echo "Bootstrap controller test policy passed."
