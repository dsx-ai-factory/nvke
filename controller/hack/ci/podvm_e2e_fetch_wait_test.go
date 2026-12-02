// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ci

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// podVMFetchWaitDriver reads podvm-e2e.sh into a shell and runs a stand-in
// for the install of the management plane through run_logged, in a step of
// STEP_SECONDS. The stand-in fails as helm does when it cannot fetch a
// chart, by COMMAND_PLAN: one word for each call, "ok", "build" for a fetch
// fault that names no address, the file name of the chart that the call
// cannot fetch, or a word with a dash at its start, which the call names as
// the address as it is.
//
// Nothing here uses the network or waits. curl is a function that answers
// from ANSWERS, which has for each chart the status of each plain request,
// and the last one again when the list has no more. A request with the
// no-cache header gets 200, and one with a query string gets QUERY_STATUS.
// The clock is the driver's own: SECONDS is unset first, which makes it a
// plain variable that only sleep moves, so no real second changes a result.
const podVMFetchWaitDriver = `
source ./podvm-e2e.sh
set +eEu
mkdir -p "${STATE_DIR}"
CURRENT_STEP=management-plane
STEP_LIMIT="the limit of the step"
unset SECONDS
SECONDS=0
STEP_DEADLINE="${STEP_SECONDS}"
sleep() {
  echo "$1" >>"${STATE_DIR}/waits"
  SECONDS=$((SECONDS + $1))
}
IFS=';' read -r -a plans <<<"${ANSWERS}"
for plan in "${plans[@]}"; do
  tr ',' '\n' <<<"${plan#*=}" >"${STATE_DIR}/answers-${plan%%=*}"
done
curl() {
  local url="${!#}" name status
  name="${url##*/}"
  if [[ "${url}" == *\?* ]]; then
    echo "query ${name%%\?*}" >>"${STATE_DIR}/requests"
    printf '%s' "${QUERY_STATUS}"
    return 0
  fi
  if [[ " $* " == *" Cache-Control: no-cache "* ]]; then
    echo "no-cache ${name}" >>"${STATE_DIR}/requests"
    printf 200
    return 0
  fi
  status="$(head -n 1 "${STATE_DIR}/answers-${name}")"
  if (($(wc -l <"${STATE_DIR}/answers-${name}") > 1)); then
    sed -i 1d "${STATE_DIR}/answers-${name}"
  fi
  echo "plain ${name} ${status}" >>"${STATE_DIR}/requests"
  printf '%s' "${status}"
}
cat >"${STATE_DIR}/install.sh" <<'STUB'
#!/usr/bin/env bash
calls="$(cat "$1/calls" 2>/dev/null || echo 0)"
calls=$((calls + 1))
echo "${calls}" >"$1/calls"
word="$(awk -v n="${calls}" '{print (n <= NF ? $n : $NF)}' <<<"${COMMAND_PLAN}")"
case "${word}" in
  ok) echo "the management plane is installed" ;;
  build)
    echo "curl: (22) The requested URL returned error: 618" >&2
    exit 22
    ;;
  -*)
    echo "Error: failed to fetch ${word} : 618 jwt:expired" >&2
    exit 1
    ;;
  *)
    echo "Error: failed to fetch https://charts.example.com/releases/download/${word} : 618 jwt:expired" >&2
    exit 1
    ;;
esac
STUB
chmod +x "${STATE_DIR}/install.sh"
run_logged deploy-stack.log "${STATE_DIR}/install.sh" "${STATE_DIR}"
echo "the step goes on"
`

// TestPodVMFetchFaultWaitsForTheAddress guards what podvm-e2e.sh does
// between two tries after helm could not fetch a chart. The release downloads
// that the charts of the management plane come from failed for one chart
// for minutes and for another chart in the next try, so a wait of a fixed
// length spent the tries of a step on the same fault.
func TestPodVMFetchFaultWaitsForTheAddress(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("podvm-e2e.sh is for Linux")
	}
	const (
		crds     = "spire-crds-0.6.1.tgz"
		temporal = "temporal-0.74.0.tgz"
	)
	tests := []struct {
		name         string
		commandPlan  string
		answers      string
		queryStatus  string
		stepSeconds  int
		wantExitCode int
		wantCalls    string
		wantWaits    []string
		wantOutput   []string
		wantNoOutput string
		wantRequests []string
		// wantNoRequest is for a case in which curl must not be called.
		wantNoRequest bool
	}{
		{
			name:        "an address that answers again at the third look",
			commandPlan: crds + " ok",
			answers:     crds + "=618,618,200",
			queryStatus: "200",
			stepSeconds: 720,
			wantCalls:   "2",
			wantWaits:   []string{"20", "20"},
			wantOutput: []string{
				"the next try starts when each address that failed answers again",
				crds + " answers 618, and 200 with a query string that no store on the way has seen",
				"each of the 1 address(es) that failed answers again, 40 s after the fault",
				"the step goes on",
			},
			wantRequests: []string{"no-cache " + crds, "query " + crds},
		},
		{
			name:        "an address that answers again before the first look",
			commandPlan: crds + " ok",
			answers:     crds + "=200",
			queryStatus: "200",
			stepSeconds: 720,
			wantCalls:   "2",
			wantOutput:  []string{"each of the 1 address(es) that failed answers again, 0 s after the fault", "the step goes on"},
			// No address failed a look, so no request with a query string.
			wantNoOutput: "with a query string",
		},
		{
			name:        "an address with two stored answers that take turns",
			commandPlan: crds + " ok",
			answers:     crds + "=200,618,200",
			queryStatus: "200",
			stepSeconds: 720,
			wantCalls:   "2",
			wantWaits:   []string{"20"},
			wantOutput:  []string{crds + " answers 618", "answers again, 20 s after the fault", "the step goes on"},
		},
		{
			name:        "a second address that fails in the second try",
			commandPlan: temporal + " " + crds + " ok",
			answers:     temporal + "=200;" + crds + "=618,200",
			queryStatus: "200",
			stepSeconds: 720,
			wantCalls:   "3",
			wantWaits:   []string{"20"},
			wantOutput: []string{
				"each of the 1 address(es) that failed answers again, 0 s after the fault",
				"each of the 2 address(es) that failed answers again, 20 s after the fault",
				"the step goes on",
			},
		},
		{
			name:         "an address that does not answer again",
			commandPlan:  crds,
			answers:      crds + "=618",
			queryStatus:  "618",
			stepSeconds:  720,
			wantExitCode: 22,
			wantCalls:    "4",
			// 300 s, then half of what is left of the step: 200 s, then 100 s.
			wantWaits: slicesOf("20", 30),
			wantOutput: []string{
				crds + " answers 618, and 618 with a query string",
				crds + " still answers 618 after 300 s; the next try starts all the same",
				crds + " still answers 618 after 200 s",
				crds + " still answers 618 after 100 s",
				"in try 4 of 4",
			},
			wantNoOutput: "the step goes on",
		},
		{
			name:        "a fetch fault that names no address",
			commandPlan: "build ok",
			answers:     crds + "=200",
			queryStatus: "200",
			stepSeconds: 720,
			wantCalls:   "2",
			wantWaits:   []string{"20"},
			wantOutput:  []string{"the next try starts in 20 s", "the step goes on"},
			// The waits of the list, and no request to an address.
			wantNoOutput:  "answers",
			wantNoRequest: true,
		},
		{
			// What a log names as an address goes to curl only when it starts
			// with https://.
			name:          "a fetch fault whose address is an option of curl",
			commandPlan:   "--upload-file=/etc/hostname ok",
			answers:       crds + "=200",
			queryStatus:   "200",
			stepSeconds:   720,
			wantCalls:     "2",
			wantWaits:     []string{"20"},
			wantOutput:    []string{"the next try starts in 20 s", "the step goes on"},
			wantNoOutput:  "answers",
			wantNoRequest: true,
		},
		{
			name:         "a step with no time for a look",
			commandPlan:  crds + " ok",
			answers:      crds + "=200",
			queryStatus:  "200",
			stepSeconds:  15,
			wantExitCode: 22,
			wantCalls:    "1",
			wantOutput:   []string{"the limit of the step leaves no time for one more try"},
			wantNoOutput: "the step goes on",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			stateDir := filepath.Join(root, "state")
			cmd := exec.CommandContext(t.Context(), "bash", "-c", podVMFetchWaitDriver)
			cmd.Env = append(os.Environ(),
				"NKE_E2E_RUN_ID=fetch-wait-test",
				"NKE_E2E_STATE_DIR="+stateDir,
				"PODVM_E2E_WORK_DIR="+filepath.Join(root, "work"),
				"COMMAND_PLAN="+tt.commandPlan,
				"ANSWERS="+tt.answers,
				"QUERY_STATUS="+tt.queryStatus,
				"STEP_SECONDS="+strconv.Itoa(tt.stepSeconds),
			)
			output, err := cmd.CombinedOutput()

			exitCode := 0
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				exitCode = exitErr.ExitCode()
			} else {
				require.NoError(t, err, string(output))
			}
			assert.Equal(t, tt.wantExitCode, exitCode, string(output))
			assert.Equal(t, tt.wantCalls, strings.TrimSpace(readOrEmpty(t, filepath.Join(stateDir, "calls"))), "the calls of the install\n%s", output)
			assert.Equal(t, strings.Join(tt.wantWaits, " "), strings.Join(strings.Fields(readOrEmpty(t, filepath.Join(stateDir, "waits"))), " "), "the waits\n%s", output)
			for _, want := range tt.wantOutput {
				assert.Contains(t, string(output), want)
			}
			if tt.wantNoOutput != "" {
				assert.NotContains(t, string(output), tt.wantNoOutput)
			}
			requests := readOrEmpty(t, filepath.Join(stateDir, "requests"))
			for _, want := range tt.wantRequests {
				assert.Contains(t, requests, want, "the requests\n%s", requests)
			}
			if tt.wantNoRequest {
				assert.Empty(t, requests, "curl was called")
			}
		})
	}
}

// slicesOf returns a slice with count times the word.
func slicesOf(word string, count int) []string {
	words := make([]string, count)
	for i := range words {
		words[i] = word
	}
	return words
}

// readOrEmpty reads a file that a driver may not have written.
func readOrEmpty(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	require.NoError(t, err)
	return string(content)
}
