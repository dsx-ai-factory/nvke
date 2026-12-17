// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
	nvkeutils "github.com/dsx-ai-factory/nvke/agent/pkg/utils"
)

func TestExecuteNodePreflight(t *testing.T) {
	tmp := t.TempDir()
	sentinelPath := filepath.Join(tmp, "run", "cloud-init.done")
	require.NoError(t, os.MkdirAll(filepath.Dir(sentinelPath), 0o755))
	require.NoError(t, os.WriteFile(sentinelPath, []byte("done\n"), 0o644))

	server := &NodeAgentServer{RootPath: tmp}

	t.Run("file exists passes", func(t *testing.T) {
		resp, err := server.ExecuteNodePreflight(context.Background(), &pb.ExecuteNodePreflightRequest{
			Checks: []*pb.NodePreflightCheck{
				{
					Name: "cloud-init-done",
					Check: &pb.NodePreflightCheck_FileExists{
						FileExists: &pb.FileExistsPreflightCheck{Path: "/run/cloud-init.done"},
					},
				},
			},
		})
		require.NoError(t, err)
		assert.Equal(t, ReadyStatus, resp.GetStatus())
		assert.Empty(t, resp.GetErrorMessage())
		require.Len(t, resp.GetResults(), 1)
		assert.True(t, resp.GetResults()[0].GetPassed())
	})

	t.Run("missing file fails", func(t *testing.T) {
		resp, err := server.ExecuteNodePreflight(context.Background(), &pb.ExecuteNodePreflightRequest{
			Checks: []*pb.NodePreflightCheck{
				{
					Check: &pb.NodePreflightCheck_FileExists{
						FileExists: &pb.FileExistsPreflightCheck{Path: "/run/missing.done"},
					},
				},
			},
		})
		require.NoError(t, err)
		assert.Equal(t, NotReadyStatus, resp.GetStatus())
		assert.Contains(t, resp.GetErrorMessage(), "file does not exist")
	})

	t.Run("check cloud init status done passes", func(t *testing.T) {
		srv := cloudInitStatusServer(t, []byte("status: done\n"), nil)

		resp, err := srv.ExecuteNodePreflight(context.Background(), &pb.ExecuteNodePreflightRequest{
			CheckCloudInitStatus: &pb.CheckCloudInitStatus{},
		})
		require.NoError(t, err)
		assert.Equal(t, ReadyStatus, resp.GetStatus())
		require.Len(t, resp.GetResults(), 1)
		assert.Equal(t, defaultCloudInitStatusCheckName, resp.GetResults()[0].GetName())
		assert.True(t, resp.GetResults()[0].GetPassed())
	})

	// The DSX CIDATA completion marker is an alternate success contract for
	// nodes where cloud-init never runs. Every case feeds the runner
	// "status: disabled", which is not ready on its own, so a ready result can
	// only come from the marker. cloudInitCalls proves whether the check
	// short-circuited or fell back.
	t.Run("DSX CIDATA completion marker", func(t *testing.T) {
		tests := []struct {
			name string
			// setupMarker prepares the marker path inside the server root.
			setupMarker        func(t *testing.T, markerPath string)
			wantStatus         string
			wantPassed         bool
			wantResultMessage  string
			wantErrorMessage   string
			wantCloudInitCalls int
		}{
			{
				name: "regular marker passes without consulting cloud-init",
				setupMarker: func(t *testing.T, markerPath string) {
					t.Helper()
					require.NoError(t, os.WriteFile(markerPath, nil, 0o644))
				},
				wantStatus:         ReadyStatus,
				wantPassed:         true,
				wantResultMessage:  dsxCIDATAConsumedPath,
				wantCloudInitCalls: 0,
			},
			{
				name:               "absent marker falls back to disabled cloud-init",
				setupMarker:        func(t *testing.T, _ string) { t.Helper() },
				wantStatus:         NotReadyStatus,
				wantPassed:         false,
				wantResultMessage:  "status: disabled",
				wantErrorMessage:   "status: disabled",
				wantCloudInitCalls: 1,
			},
			{
				name: "directory at the marker path errors before the fallback",
				setupMarker: func(t *testing.T, markerPath string) {
					t.Helper()
					require.NoError(t, os.Mkdir(markerPath, 0o755))
				},
				wantStatus:         ErrorStatus,
				wantErrorMessage:   "DSX CIDATA completion marker is not a regular file",
				wantCloudInitCalls: 0,
			},
			{
				// Lstat does not follow symlinks, so even a link to a valid
				// regular marker is refused rather than accepted.
				name: "symlink at the marker path errors before the fallback",
				setupMarker: func(t *testing.T, markerPath string) {
					t.Helper()
					target := filepath.Join(filepath.Dir(markerPath), "real-marker")
					require.NoError(t, os.WriteFile(target, nil, 0o644))
					require.NoError(t, os.Symlink(target, markerPath))
				},
				wantStatus:         ErrorStatus,
				wantErrorMessage:   "DSX CIDATA completion marker is not a regular file",
				wantCloudInitCalls: 0,
			},
			{
				// An unreadable parent makes Lstat fail with EACCES, which
				// os.IsNotExist does not treat as absent.
				name: "unreadable marker directory errors before the fallback",
				setupMarker: func(t *testing.T, markerPath string) {
					t.Helper()
					if os.Geteuid() == 0 {
						t.Skip("root bypasses directory permissions")
					}
					dir := filepath.Dir(markerPath)
					require.NoError(t, os.Chmod(dir, 0o000))
					// Restore before t.TempDir cleanup, which cannot remove an
					// unreadable directory.
					t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
				},
				wantStatus:         ErrorStatus,
				wantErrorMessage:   "stat DSX CIDATA completion marker",
				wantCloudInitCalls: 0,
			},
		}

		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				srv, cloudInitCalls := cloudInitStatusServerCounted(t, []byte("status: disabled\n"), nil)

				markerPath := filepath.Join(srv.RootPath, strings.TrimPrefix(dsxCIDATAConsumedPath, "/"))
				require.NoError(t, os.MkdirAll(filepath.Dir(markerPath), 0o755))
				test.setupMarker(t, markerPath)

				resp, err := srv.ExecuteNodePreflight(context.Background(), &pb.ExecuteNodePreflightRequest{
					CheckCloudInitStatus: &pb.CheckCloudInitStatus{},
				})
				require.NoError(t, err)
				assert.Equal(t, test.wantStatus, resp.GetStatus())
				assert.Equal(t, test.wantCloudInitCalls, *cloudInitCalls)

				if test.wantErrorMessage == "" {
					assert.Empty(t, resp.GetErrorMessage())
				} else {
					assert.Contains(t, resp.GetErrorMessage(), test.wantErrorMessage)
				}

				if test.wantStatus == ErrorStatus {
					assert.Empty(t, resp.GetResults())
					return
				}

				require.Len(t, resp.GetResults(), 1)
				assert.Equal(t, defaultCloudInitStatusCheckName, resp.GetResults()[0].GetName())
				assert.Equal(t, test.wantPassed, resp.GetResults()[0].GetPassed())
				assert.Contains(t, resp.GetResults()[0].GetMessage(), test.wantResultMessage)
			})
		}
	})

	t.Run("check cloud init status running is notready", func(t *testing.T) {
		srv := cloudInitStatusServer(t, []byte("status: running\n"), nil)

		resp, err := srv.ExecuteNodePreflight(context.Background(), &pb.ExecuteNodePreflightRequest{
			CheckCloudInitStatus: &pb.CheckCloudInitStatus{},
		})
		require.NoError(t, err)
		assert.Equal(t, NotReadyStatus, resp.GetStatus())
		assert.False(t, resp.GetResults()[0].GetPassed())
	})

	t.Run("check cloud init status error returns error response", func(t *testing.T) {
		srv := cloudInitStatusServer(t, []byte("status: error\n"), nil)

		resp, err := srv.ExecuteNodePreflight(context.Background(), &pb.ExecuteNodePreflightRequest{
			CheckCloudInitStatus: &pb.CheckCloudInitStatus{},
		})
		require.NoError(t, err)
		assert.Equal(t, ErrorStatus, resp.GetStatus())
		assert.Contains(t, resp.GetErrorMessage(), "cloud-init error status")
	})

	// The reason cloud-init failed only leaves the node if this check carries
	// it. Run 37745107586 reported the bare "status: error" 44 times over 90
	// minutes and the node was released before anyone could log in, so the
	// cause was never recovered. Whatever --long puts after the status line
	// has to survive into the message the controller logs.
	t.Run("check cloud init status carries the failing stage", func(t *testing.T) {
		report := strings.Join([]string{
			"status: error",
			"extended_status: error - done",
			"boot_status_code: enabled-by-generator",
			"detail:",
			"errors:",
			"\t- Failed to apply network config: no matching NIC for e*",
		}, "\n")
		srv := cloudInitStatusServer(t, []byte(report+"\n"), nil)

		resp, err := srv.ExecuteNodePreflight(context.Background(), &pb.ExecuteNodePreflightRequest{
			CheckCloudInitStatus: &pb.CheckCloudInitStatus{},
		})
		require.NoError(t, err)
		assert.Equal(t, ErrorStatus, resp.GetStatus())
		assert.Contains(t, resp.GetErrorMessage(), "no matching NIC for e*",
			"the failing stage must reach the controller; a bare status: error is not diagnosable")
	})

	// `cloud-init status` exits 2 once cloud-init records a recoverable error,
	// even after it finishes, so a degraded node must still report ready.
	t.Run("check cloud init status degraded done passes", func(t *testing.T) {
		srv := cloudInitStatusServer(
			t,
			[]byte("status: done\n"),
			cloudInitExitError(t, cloudInitStatusRecoverableExitCode),
		)

		resp, err := srv.ExecuteNodePreflight(context.Background(), &pb.ExecuteNodePreflightRequest{
			CheckCloudInitStatus: &pb.CheckCloudInitStatus{},
		})
		require.NoError(t, err)
		assert.Equal(t, ReadyStatus, resp.GetStatus())
		assert.Empty(t, resp.GetErrorMessage())
		require.Len(t, resp.GetResults(), 1)
		assert.True(t, resp.GetResults()[0].GetPassed())
	})

	t.Run("check cloud init status degraded running is notready", func(t *testing.T) {
		srv := cloudInitStatusServer(
			t,
			[]byte("status: running\n"),
			cloudInitExitError(t, cloudInitStatusRecoverableExitCode),
		)

		resp, err := srv.ExecuteNodePreflight(context.Background(), &pb.ExecuteNodePreflightRequest{
			CheckCloudInitStatus: &pb.CheckCloudInitStatus{},
		})
		require.NoError(t, err)
		assert.Equal(t, NotReadyStatus, resp.GetStatus())
		require.Len(t, resp.GetResults(), 1)
		assert.False(t, resp.GetResults()[0].GetPassed())
	})

	t.Run("check cloud init status unrecoverable exit returns error response", func(t *testing.T) {
		srv := cloudInitStatusServer(t, []byte("status: error\n"), cloudInitExitError(t, 1))

		resp, err := srv.ExecuteNodePreflight(context.Background(), &pb.ExecuteNodePreflightRequest{
			CheckCloudInitStatus: &pb.CheckCloudInitStatus{},
		})
		require.NoError(t, err)
		assert.Equal(t, ErrorStatus, resp.GetStatus())
		assert.Contains(t, resp.GetErrorMessage(), "exited 1")
		assert.Contains(t, resp.GetErrorMessage(), "status: error")
	})

	t.Run("check cloud init status unavailable returns error response", func(t *testing.T) {
		srv := cloudInitStatusServer(t, nil, &exec.Error{Name: "cloud-init", Err: exec.ErrNotFound})

		resp, err := srv.ExecuteNodePreflight(context.Background(), &pb.ExecuteNodePreflightRequest{
			CheckCloudInitStatus: &pb.CheckCloudInitStatus{},
		})
		require.NoError(t, err)
		assert.Equal(t, ErrorStatus, resp.GetStatus())
		assert.Contains(t, resp.GetErrorMessage(), "cloud-init status")
	})

	t.Run("empty request returns error response", func(t *testing.T) {
		resp, err := server.ExecuteNodePreflight(context.Background(), &pb.ExecuteNodePreflightRequest{})
		require.NoError(t, err)
		assert.Equal(t, ErrorStatus, resp.GetStatus())
		assert.Contains(t, resp.GetErrorMessage(), "at least one node check, check_cloud_init_status, or kubeadm_preflight is required")
	})

	t.Run("missing file path returns error response", func(t *testing.T) {
		resp, err := server.ExecuteNodePreflight(context.Background(), &pb.ExecuteNodePreflightRequest{
			Checks: []*pb.NodePreflightCheck{
				{
					Check: &pb.NodePreflightCheck_FileExists{
						FileExists: &pb.FileExistsPreflightCheck{},
					},
				},
			},
		})
		require.NoError(t, err)
		assert.Equal(t, ErrorStatus, resp.GetStatus())
		assert.Contains(t, resp.GetErrorMessage(), "file_exists.path is required")
	})

	t.Run("relative path returns error response", func(t *testing.T) {
		resp, err := server.ExecuteNodePreflight(context.Background(), &pb.ExecuteNodePreflightRequest{
			Checks: []*pb.NodePreflightCheck{
				{
					Check: &pb.NodePreflightCheck_FileExists{
						FileExists: &pb.FileExistsPreflightCheck{Path: "run/cloud-init.done"},
					},
				},
			},
		})
		require.NoError(t, err)
		assert.Equal(t, ErrorStatus, resp.GetStatus())
		assert.Contains(t, resp.GetErrorMessage(), "path must be absolute")
	})
}

func TestExecuteNodePreflight_CloudInitDisabled(t *testing.T) {
	completedStatusJSON := `{
 "v1": {
  "datasource": "DataSourceNone",
  "init": {"errors": [], "finished": 28.78, "recoverable_errors": {}, "start": 28.68},
  "init-local": {"errors": [], "finished": 27.23, "recoverable_errors": {}, "start": 27.19},
  "modules-config": {"errors": [], "finished": 29.68, "recoverable_errors": {}, "start": 29.64},
  "modules-final": {"errors": [], "finished": 30.34, "recoverable_errors": {}, "start": 30.29},
  "stage": null
 }
}`
	degradedStatusJSON := `{
 "v1": {
  "datasource": "DataSourceNone",
  "init": {"errors": [], "finished": 28.78, "recoverable_errors": {"WARNING": ["minor warning"]}, "start": 28.68},
  "init-local": {"errors": [], "finished": 27.23, "recoverable_errors": {}, "start": 27.19},
  "modules-config": {"errors": [], "finished": 29.68, "recoverable_errors": {}, "start": 29.64},
  "modules-final": {"errors": [], "finished": 30.34, "recoverable_errors": {}, "start": 30.29},
  "stage": null
 }
}`
	runningStatusJSON := `{
 "v1": {
  "datasource": "DataSourceNone",
  "init": {"errors": [], "finished": 28.78, "start": 28.68},
  "modules-final": {"errors": [], "finished": null, "start": 30.29},
  "stage": "modules-final"
 }
}`
	stageErrorStatusJSON := `{
 "v1": {
  "datasource": "DataSourceNone",
  "init": {"errors": ["init boom"], "finished": 28.78, "start": 28.68},
  "modules-final": {"errors": [], "finished": 30.34, "start": 30.29},
  "stage": null
 }
}`
	emptyResultJSON := `{"v1": {"datasource": "DataSourceNone", "errors": []}}`
	errorResultJSON := `{"v1": {"datasource": "DataSourceNone", "errors": ["runcmd failed"]}}`
	disabledReport := strings.Join([]string{
		"status: disabled",
		"extended_status: disabled",
		"boot_status_code: disabled-by-generator",
		"detail: DataSourceNone",
	}, "\n")

	tests := []struct {
		name       string
		runErr     error
		setupFiles func(t *testing.T, root string)
		wantStatus string
		wantPassed bool
		wantErrSub string
		wantMsgSub string
	}{
		{
			name: "completed run with symlinked status and result is ready",
			setupFiles: func(t *testing.T, root string) {
				t.Helper()
				dataDir := filepath.Join(root, "var", "lib", "cloud", "data")
				runDir := filepath.Join(root, "run", "cloud-init")
				require.NoError(t, os.MkdirAll(dataDir, 0o755))
				require.NoError(t, os.MkdirAll(runDir, 0o755))
				statusTarget := filepath.Join(dataDir, "status.json")
				resultTarget := filepath.Join(dataDir, "result.json")
				require.NoError(t, os.WriteFile(statusTarget, []byte(completedStatusJSON), 0o644))
				require.NoError(t, os.WriteFile(resultTarget, []byte(emptyResultJSON), 0o644))
				require.NoError(t, os.Symlink(statusTarget, filepath.Join(runDir, "status.json")))
				require.NoError(t, os.Symlink(resultTarget, filepath.Join(runDir, "result.json")))
			},
			wantStatus: ReadyStatus,
			wantPassed: true,
			wantMsgSub: "completed before disabled",
		},
		{
			name:   "degraded completed run with exit 2 and recoverable warnings is ready",
			runErr: cloudInitExitError(t, cloudInitStatusRecoverableExitCode),
			setupFiles: func(t *testing.T, root string) {
				t.Helper()
				runDir := filepath.Join(root, "run", "cloud-init")
				require.NoError(t, os.MkdirAll(runDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "status.json"), []byte(degradedStatusJSON), 0o644))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "result.json"), []byte(emptyResultJSON), 0o644))
			},
			wantStatus: ReadyStatus,
			wantPassed: true,
			wantMsgSub: "completed before disabled",
		},
		{
			name: "disabled mid-runcmd stays notready",
			setupFiles: func(t *testing.T, root string) {
				t.Helper()
				runDir := filepath.Join(root, "run", "cloud-init")
				require.NoError(t, os.MkdirAll(runDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "status.json"), []byte(runningStatusJSON), 0o644))
			},
			wantStatus: NotReadyStatus,
			wantPassed: false,
			wantErrSub: `"modules-final"`,
		},
		{
			name: "disabled without result.json stays notready",
			setupFiles: func(t *testing.T, root string) {
				t.Helper()
				runDir := filepath.Join(root, "run", "cloud-init")
				require.NoError(t, os.MkdirAll(runDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "status.json"), []byte(completedStatusJSON), 0o644))
			},
			wantStatus: NotReadyStatus,
			wantPassed: false,
			wantErrSub: cloudInitResultJSONPath,
		},
		{
			name:       "disabled with no /run/cloud-init files stays notready",
			setupFiles: func(t *testing.T, _ string) { t.Helper() },
			wantStatus: NotReadyStatus,
			wantPassed: false,
			wantErrSub: cloudInitStatusJSONPath,
		},
		{
			name: "disabled after fatal result.json errors returns error",
			setupFiles: func(t *testing.T, root string) {
				t.Helper()
				runDir := filepath.Join(root, "run", "cloud-init")
				require.NoError(t, os.MkdirAll(runDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "status.json"), []byte(completedStatusJSON), 0o644))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "result.json"), []byte(errorResultJSON), 0o644))
			},
			wantStatus: ErrorStatus,
			wantErrSub: "runcmd failed",
		},
		{
			name: "disabled after fatal stage errors returns error",
			setupFiles: func(t *testing.T, root string) {
				t.Helper()
				runDir := filepath.Join(root, "run", "cloud-init")
				require.NoError(t, os.MkdirAll(runDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "status.json"), []byte(stageErrorStatusJSON), 0o644))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "result.json"), []byte(emptyResultJSON), 0o644))
			},
			wantStatus: ErrorStatus,
			wantErrSub: "init boom",
		},
		{
			name: "disabled with incomplete status.json stays notready",
			setupFiles: func(t *testing.T, root string) {
				t.Helper()
				runDir := filepath.Join(root, "run", "cloud-init")
				require.NoError(t, os.MkdirAll(runDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "status.json"), []byte(`{"v1": {"stage": null}}`), 0o644))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "result.json"), []byte(emptyResultJSON), 0o644))
			},
			wantStatus: NotReadyStatus,
			wantPassed: false,
			wantErrSub: "modules-final not finished",
		},
		{
			name: "disabled with corrupt status.json stays notready",
			setupFiles: func(t *testing.T, root string) {
				t.Helper()
				runDir := filepath.Join(root, "run", "cloud-init")
				require.NoError(t, os.MkdirAll(runDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "status.json"), []byte(`{not-json`), 0o644))
			},
			wantStatus: NotReadyStatus,
			wantPassed: false,
			wantErrSub: "invalid /run/cloud-init/status.json",
		},
		{
			name: "disabled with malformed stage errors stays notready",
			setupFiles: func(t *testing.T, root string) {
				t.Helper()
				runDir := filepath.Join(root, "run", "cloud-init")
				require.NoError(t, os.MkdirAll(runDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "status.json"), []byte(`{"v1":{"stage":null,"modules-final":{"finished":30,"errors":"runcmd failed"}}}`), 0o644))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "result.json"), []byte(emptyResultJSON), 0o644))
			},
			wantStatus: NotReadyStatus,
			wantPassed: false,
			wantErrSub: "invalid stage modules-final errors",
		},
		{
			name: "disabled with null stage errors stays notready",
			setupFiles: func(t *testing.T, root string) {
				t.Helper()
				runDir := filepath.Join(root, "run", "cloud-init")
				require.NoError(t, os.MkdirAll(runDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "status.json"), []byte(`{"v1":{"stage":null,"modules-final":{"finished":30,"errors":null}}}`), 0o644))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "result.json"), []byte(emptyResultJSON), 0o644))
			},
			wantStatus: NotReadyStatus,
			wantPassed: false,
			wantErrSub: "invalid stage modules-final errors",
		},
		{
			name: "disabled with malformed non-final finished timestamp stays notready",
			setupFiles: func(t *testing.T, root string) {
				t.Helper()
				runDir := filepath.Join(root, "run", "cloud-init")
				require.NoError(t, os.MkdirAll(runDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "status.json"), []byte(`{"v1":{"stage":null,"init":{"finished":"bad"},"modules-final":{"finished":30,"errors":[]}}}`), 0o644))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "result.json"), []byte(emptyResultJSON), 0o644))
			},
			wantStatus: NotReadyStatus,
			wantPassed: false,
			wantErrSub: "invalid stage init finished",
		},
		{
			name: "disabled with corrupt result.json stays notready",
			setupFiles: func(t *testing.T, root string) {
				t.Helper()
				runDir := filepath.Join(root, "run", "cloud-init")
				require.NoError(t, os.MkdirAll(runDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "status.json"), []byte(completedStatusJSON), 0o644))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "result.json"), []byte(`{not-json`), 0o644))
			},
			wantStatus: NotReadyStatus,
			wantPassed: false,
			wantErrSub: "invalid /run/cloud-init/result.json",
		},
		{
			name: "disabled with fatal init error and malformed modules-final timestamp returns error",
			setupFiles: func(t *testing.T, root string) {
				t.Helper()
				runDir := filepath.Join(root, "run", "cloud-init")
				require.NoError(t, os.MkdirAll(runDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "status.json"), []byte(`{"v1":{"stage":null,"init":{"errors":["init boom"]},"modules-final":{"finished":"bad"}}}`), 0o644))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "result.json"), []byte(emptyResultJSON), 0o644))
			},
			wantStatus: ErrorStatus,
			wantErrSub: "init boom",
		},
		{
			name: "disabled with fatal result.json error and missing status.json returns error",
			setupFiles: func(t *testing.T, root string) {
				t.Helper()
				runDir := filepath.Join(root, "run", "cloud-init")
				require.NoError(t, os.MkdirAll(runDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "result.json"), []byte(errorResultJSON), 0o644))
			},
			wantStatus: ErrorStatus,
			wantErrSub: "runcmd failed",
		},
		{
			name: "disabled with fatal stage error and missing result.json returns error",
			setupFiles: func(t *testing.T, root string) {
				t.Helper()
				runDir := filepath.Join(root, "run", "cloud-init")
				require.NoError(t, os.MkdirAll(runDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "status.json"), []byte(stageErrorStatusJSON), 0o644))
			},
			wantStatus: ErrorStatus,
			wantErrSub: "init boom",
		},
		{
			name: "disabled with missing stage key and fatal stage error returns error",
			setupFiles: func(t *testing.T, root string) {
				t.Helper()
				runDir := filepath.Join(root, "run", "cloud-init")
				require.NoError(t, os.MkdirAll(runDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "status.json"), []byte(`{"v1":{"init":{"errors":["init boom"]}}}`), 0o644))
				require.NoError(t, os.WriteFile(filepath.Join(runDir, "result.json"), []byte(emptyResultJSON), 0o644))
			},
			wantStatus: ErrorStatus,
			wantErrSub: "init boom",
		},
		{
			name: "disabled with unreadable status.json returns error",
			setupFiles: func(t *testing.T, root string) {
				t.Helper()
				if os.Geteuid() == 0 {
					t.Skip("root bypasses file permissions")
				}
				runDir := filepath.Join(root, "run", "cloud-init")
				require.NoError(t, os.MkdirAll(runDir, 0o755))
				statusPath := filepath.Join(runDir, "status.json")
				require.NoError(t, os.WriteFile(statusPath, []byte(completedStatusJSON), 0o000))
				t.Cleanup(func() { _ = os.Chmod(statusPath, 0o644) })
			},
			wantStatus: ErrorStatus,
			wantErrSub: "read /run/cloud-init/status.json",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := cloudInitStatusServer(t, []byte(disabledReport+"\n"), tc.runErr)
			tc.setupFiles(t, srv.RootPath)

			resp, err := srv.ExecuteNodePreflight(context.Background(), &pb.ExecuteNodePreflightRequest{
				CheckCloudInitStatus: &pb.CheckCloudInitStatus{},
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantStatus, resp.GetStatus())
			if tc.wantErrSub != "" {
				assert.Contains(t, resp.GetErrorMessage(), tc.wantErrSub)
			} else {
				assert.Empty(t, resp.GetErrorMessage())
			}
			if tc.wantStatus == ErrorStatus {
				assert.Empty(t, resp.GetResults())
				return
			}
			require.Len(t, resp.GetResults(), 1)
			assert.Equal(t, tc.wantPassed, resp.GetResults()[0].GetPassed())
			if tc.wantMsgSub != "" {
				assert.Contains(t, resp.GetResults()[0].GetMessage(), tc.wantMsgSub)
			}
		})
	}
}

func TestEvaluateCloudInitStatus(t *testing.T) {
	t.Run("done", func(t *testing.T) {
		passed, message, err := evaluateCloudInitStatus("status: done\n")
		require.NoError(t, err)
		assert.True(t, passed)
		assert.Contains(t, message, "cloud-init done")
	})

	t.Run("running", func(t *testing.T) {
		passed, message, err := evaluateCloudInitStatus("status: running\n")
		require.NoError(t, err)
		assert.False(t, passed)
		assert.Contains(t, message, "cloud-init not done")
	})

	t.Run("error", func(t *testing.T) {
		_, _, err := evaluateCloudInitStatus("status: error\n")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cloud-init error status")
	})

	// The case this guards: a failed node whose --long detail happens to
	// contain a success phrase must still fail, not report ready.
	t.Run("only the status line decides", func(t *testing.T) {
		report := strings.Join([]string{
			"status: error",
			"extended_status: error - done",
			"detail: previous boot reported status: done",
		}, "\n")
		_, _, err := evaluateCloudInitStatus(report)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cloud-init error status")
	})

	t.Run("extended_status is not the status line", func(t *testing.T) {
		passed, _, err := evaluateCloudInitStatus("extended_status: done\n")
		require.NoError(t, err)
		assert.False(t, passed)
	})

	t.Run("the status line is read case-insensitively", func(t *testing.T) {
		passed, _, err := evaluateCloudInitStatus("Status: Done\n")
		require.NoError(t, err)
		assert.True(t, passed)
	})
}

// cloudInitStatusServer builds a server whose runner answers
// `cloud-init status` with the given output and error.
func cloudInitStatusServer(t *testing.T, output []byte, runErr error) *NodeAgentServer {
	t.Helper()

	srv, _ := cloudInitStatusServerCounted(t, output, runErr)
	return srv
}

// cloudInitStatusServerCounted is cloudInitStatusServer plus a count of how
// often the runner answered `cloud-init status`. A count of zero proves the
// check returned before reaching the cloud-init fallback.
func cloudInitStatusServerCounted(t *testing.T, output []byte, runErr error) (*NodeAgentServer, *int) {
	t.Helper()

	var calls int

	return &NodeAgentServer{
		RootPath: t.TempDir(),
		Runner: &MockRunner{
			Runners: []runner{
				func(name string, args []string, _ *nvkeutils.CommandOptions) (bool, []byte, error) {
					if name == "cloud-init" && slices.Equal(args, []string{"status", "--long"}) {
						calls++
						return true, output, runErr
					}
					return false, nil, nil
				},
			},
		},
	}, &calls
}

// cloudInitExitError returns a real *exec.ExitError carrying the given exit
// code, matching what a command runner surfaces for a non-zero `cloud-init
// status` run.
func cloudInitExitError(t *testing.T, code int) error {
	t.Helper()

	err := exec.Command("sh", "-c", fmt.Sprintf("exit %d", code)).Run()
	require.Error(t, err)

	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	require.Equal(t, code, exitErr.ExitCode())

	return err
}
