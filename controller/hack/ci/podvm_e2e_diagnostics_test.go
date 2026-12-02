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
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lateReportToken is a made-up join token that redact_diagnostics of
// podvm-e2e.sh must take out of each file of a state directory.
const lateReportToken = "made-up-join-token-0123456789"

// podVMCleanUpDriver reads podvm-e2e.sh into a shell, starts a writer that
// keeps writing a report with lateReportToken into the state directory, and
// then runs the clean up that CLEAN_UP names. The cluster and the host of the
// tear down are stand-ins. The writer is a program of the run, with the
// environment of the run, as the test binary of the suite and each command of
// a step have it. With RUN_SCRIPT it stands for the script of the run
// instead: it has the name of the script in its command line and its process
// ID in the pid file of the run, and no entry of the run in its environment.
const podVMCleanUpDriver = `
source ./podvm-e2e.sh
set +eEu
mkdir -p "${STATE_DIR}/suite" "${WORK_DIR}" "${PRIVATE_DIR}"
collect_diagnostics() { sleep 0.2; echo "what the cluster said" >"${STATE_DIR}/cluster.txt"; }
kind() { return 0; }
docker() { return 1; }
as_root() { return 0; }
run_loop_devices() { return 0; }
DOWN=true
if [[ "${REDACTION_FAILS}" == true ]]; then
  redact_diagnostics() { return 1; }
fi
if [[ "${OLD_MARK}" == true ]]; then
  touch "${DIAGNOSTICS_MARKER}"
fi
writer='while :; do echo "{\"joinToken\":\"'"${LATE_REPORT_TOKEN}"'\"}" >>"$1"; sleep 0.05; done'
if [[ "${RUN_SCRIPT}" == true ]]; then
  env -u PODVM_KIND_STATE_DIR bash -c "${writer}" podvm-e2e.sh "${STATE_DIR}/suite/late-report.json" >/dev/null 2>&1 &
  echo $! >"${RUN_PID_FILE}"
else
  bash -c "${writer}" -- "${STATE_DIR}/suite/late-report.json" >/dev/null 2>&1 &
fi
echo $! >"${WORK_DIR}/writer.pid"
sleep 0.3
if [[ "${CLEAN_UP}" == finish ]]; then
  HOST_CLUSTER_OWNED=true
  CURRENT_STEP=suite
  (exit 1)
  finish
fi
teardown_alone
exit $?
`

// TestPodVMCleanUpMarksOnlyAFinalStateDirectory guards the order of the clean
// up of podvm-e2e.sh. The file SAFE_TO_UPLOAD lets the workflow upload the
// state directory, so it may only be there when no process of the run can
// write into the directory any more and each file passed the redaction.
func TestPodVMCleanUpMarksOnlyAFinalStateDirectory(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the clean up of podvm-e2e.sh finds the processes of a run in /proc")
	}
	tests := []struct {
		name           string
		cleanUp        string
		keep           bool
		oldMark        bool
		runScript      bool
		redactionFails bool
		wantExitCode   int
		wantMark       bool
	}{
		{name: "a run that failed in its suite step", cleanUp: "finish", wantExitCode: 33, wantMark: true},
		{name: "a run that keeps its host cluster", cleanUp: "finish", keep: true, wantExitCode: 33, wantMark: true},
		{name: "a run with a redaction that fails", cleanUp: "finish", redactionFails: true, wantExitCode: 33},
		{name: "the tear down alone", cleanUp: "teardown_alone", wantMark: true},
		{name: "the tear down alone with the mark of a run that was killed", cleanUp: "teardown_alone", oldMark: true, wantMark: true},
		{name: "the tear down alone beside the script of the run", cleanUp: "teardown_alone", runScript: true, wantMark: true},
		{name: "the tear down alone with a redaction that fails", cleanUp: "teardown_alone", oldMark: true, redactionFails: true, wantExitCode: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			stateDir := filepath.Join(root, "state")
			workDir := filepath.Join(root, "work")
			cmd := exec.CommandContext(t.Context(), "bash", "-c", podVMCleanUpDriver)
			cmd.Env = append(os.Environ(),
				"NKE_E2E_RUN_ID=clean-up-test",
				"NKE_E2E_STATE_DIR="+stateDir,
				"PODVM_E2E_WORK_DIR="+workDir,
				"CLEAN_UP="+tt.cleanUp,
				"OLD_MARK="+strconv.FormatBool(tt.oldMark),
				"RUN_SCRIPT="+strconv.FormatBool(tt.runScript),
				"REDACTION_FAILS="+strconv.FormatBool(tt.redactionFails),
				"LATE_REPORT_TOKEN="+lateReportToken,
			)
			if tt.keep {
				cmd.Env = append(cmd.Env, "NKE_E2E_KEEP=1")
			} else {
				cmd.Env = append(cmd.Env, "NKE_E2E_KEEP=")
			}
			// A writer that the clean up left must not hold the test: it gets no
			// pipe of this command, and the test ends it at its own end.
			cmd.WaitDelay = 10 * time.Second
			t.Cleanup(func() { endWriter(workDir) })
			output, err := cmd.CombinedOutput()

			exitCode := 0
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				exitCode = exitErr.ExitCode()
			} else {
				require.NoError(t, err, string(output))
			}
			assert.Equal(t, tt.wantExitCode, exitCode, string(output))

			assert.False(t, writerRuns(t, workDir), "a program of the run still writes after the clean up\n%s", output)

			_, err = os.Stat(filepath.Join(stateDir, "SAFE_TO_UPLOAD"))
			if !tt.wantMark {
				assert.ErrorIs(t, err, os.ErrNotExist, "the state directory has the mark though the redaction failed\n%s", output)
				return
			}
			require.NoError(t, err, "the state directory has no mark\n%s", output)

			report, err := os.ReadFile(filepath.Join(stateDir, "suite", "late-report.json"))
			require.NoError(t, err)
			assert.Contains(t, string(report), `{"joinToken":"REDACTED"}`, "the report of the late writer did not pass the redaction")
			assert.Empty(t, filesWith(t, stateDir, lateReportToken), "a state directory with the mark has a file that the redaction did not see\n%s", output)
		})
	}
}

// writerPID reads the process ID of the late writer that the driver started.
func writerPID(workDir string) (int, bool) {
	raw, err := os.ReadFile(filepath.Join(workDir, "writer.pid"))
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	return pid, err == nil
}

// writerRuns reports whether the late writer is still a process.
func writerRuns(t *testing.T, workDir string) bool {
	t.Helper()
	pid, ok := writerPID(workDir)
	require.True(t, ok, "the driver left no process ID of its writer")
	return syscall.Kill(pid, 0) == nil
}

// endWriter ends a late writer that a clean up left running.
func endWriter(workDir string) {
	if pid, ok := writerPID(workDir); ok {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

// filesWith lists the files below dir that contain text.
func filesWith(t *testing.T, dir, text string) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(content), text) {
			found = append(found, path)
		}
		return nil
	})
	require.NoError(t, err)
	return found
}
