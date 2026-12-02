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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// podVMLimitDriver reads podvm-e2e.sh into a shell and runs COMMAND under
// the limit of a step of LIMIT_SECONDS, as a step of the lane runs a
// program. It prints what the script can say about the end of the command.
const podVMLimitDriver = `
source ./podvm-e2e.sh
set +eEu
mkdir -p "${STATE_DIR}"
CURRENT_STEP=suite
STEP_LIMIT="the limit of the step"
STEP_DEADLINE=$((SECONDS + LIMIT_SECONDS))
rc=0
limited bash -c "${COMMAND}" || rc=$?
echo "the command ended with exit code ${rc}$(ended_by "${rc}")"
`

// TestPodVMLimitNamesWhatEndedACommand guards the last line of a failed run
// of podvm-e2e.sh. A command that a signal ended before the limit of its
// step must not be reported as a command that ran into that limit: the
// kernel ends a program with SIGKILL when the memory runs out, and a reader
// of the job log would look for a slow step.
func TestPodVMLimitNamesWhatEndedACommand(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("podvm-e2e.sh is for Linux")
	}
	tests := []struct {
		name         string
		command      string
		limitSeconds int
		wantExitCode int
		wantOutput   string
		wantNoOutput string
	}{
		{
			name:         "a command that SIGKILL ends before the limit",
			command:      `kill -KILL $$`,
			limitSeconds: 60,
			wantOutput:   "the command ended with exit code 137, which is the signal KILL",
			wantNoOutput: "did not end within",
		},
		{
			name:         "a command that SIGTERM ends before the limit",
			command:      `kill -TERM $$`,
			limitSeconds: 60,
			wantOutput:   "the command ended with exit code 143, which is the signal TERM",
			wantNoOutput: "did not end within",
		},
		{
			name:         "a command that fails by itself",
			command:      `exit 3`,
			limitSeconds: 60,
			wantOutput:   "the command ended with exit code 3\n",
			wantNoOutput: "signal",
		},
		{
			// The parent of the command is the timeout program of the limit.
			name:         "a signal for the program that keeps the limit",
			command:      `kill -TERM "$PPID"; sleep 30`,
			limitSeconds: 60,
			wantExitCode: 33,
			wantOutput:   "and not by the limit of the step",
			wantNoOutput: "did not end within",
		},
		{
			name:         "a command that runs into the limit",
			command:      `sleep 30`,
			limitSeconds: 1,
			wantExitCode: 33,
			wantOutput:   "bash did not end within the limit of the step",
			wantNoOutput: "signal",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			cmd := exec.CommandContext(t.Context(), "bash", "-c", podVMLimitDriver)
			cmd.Env = append(os.Environ(),
				"NKE_E2E_RUN_ID=limit-test",
				"NKE_E2E_STATE_DIR="+filepath.Join(root, "state"),
				"PODVM_E2E_WORK_DIR="+filepath.Join(root, "work"),
				"COMMAND="+tt.command,
				"LIMIT_SECONDS="+strconv.Itoa(tt.limitSeconds),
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
			assert.Contains(t, string(output), tt.wantOutput)
			assert.NotContains(t, string(output), tt.wantNoOutput)
		})
	}
}
