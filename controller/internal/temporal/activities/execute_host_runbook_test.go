// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"

	nvkeproto "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"

	"github.com/dsx-ai-factory/nvke/controller/internal/agent/agenttest"
	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

func TestActivities_ExecuteHostRunbook(t *testing.T) {
	type parameters struct {
		runbook   string
		exitCode  int32
		accepted  []int
		wantError string
	}
	for name, params := range map[string]parameters{
		"ignores scripts beneath profiles directory": {},
		"unknown script prevents execution":          {runbook: "missing-runbook", wantError: "not found"},
		"nonzero exit fails by default":              {exitCode: 7, wantError: "exited 7"},
		"explicitly accepted exit succeeds":          {exitCode: 7, accepted: []int{7}},
	} {
		t.Run(name, func(t *testing.T) {
			profiles := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(profiles, "runbooks"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(profiles, "runbooks", "reboot.sh"), []byte("implicit profile override"), 0o600))
			cfg := config.Config{ProfilesDir: profiles}

			node := db.Node{ID: uuid.MustParse("00000000-0000-0000-0000-000000000001"), ClusterID: uuid.MustParse("00000000-0000-0000-0000-000000000002"), Name: "node"}
			database := &testutil.MockDB{}
			database.On("GetNode", mock.Anything, node.ID).Return(node, nil).Once()
			database.On("GetCluster", mock.Anything, node.ClusterID).Return(db.Cluster{Name: "cluster"}, nil).Once()
			fakeAgent := &agenttest.FakeClient{
				ExecuteScriptHook: func(gotNode db.Node, scriptName, script string) (*nvkeproto.ExecuteScriptResponse, error) {
					require.Equal(t, node, gotNode)
					require.Equal(t, "reboot", scriptName)
					require.NotContains(t, script, "implicit profile override")
					require.Contains(t, script, "Rebooting the system now")
					require.Contains(t, script, "export TEST_VALUE='runbook value'")
					return &nvkeproto.ExecuteScriptResponse{Output: "output", ErrorMessage: "stderr", ExitCode: params.exitCode}, nil
				},
			}
			a := &Activities{cfg: cfg, db: database, nodeAgentClient: fakeAgent}
			input := ExecuteHostRunbookInput{HostID: node.ID, RunbookName: "reboot", RunbookEnv: map[string]string{"TEST_VALUE": "runbook value"}, RunbookArgs: []string{"argument"}, ExpectedExitCodes: params.accepted}
			if params.runbook != "" {
				input.RunbookName = params.runbook
			}
			suite := &testsuite.WorkflowTestSuite{}
			env := suite.NewTestActivityEnvironment()
			env.RegisterActivity(a.ExecuteHostRunbook)
			encoded, err := env.ExecuteActivity(a.ExecuteHostRunbook, input)
			if params.wantError != "" {
				require.ErrorContains(t, err, params.wantError)
			} else {
				require.NoError(t, err)
				var result ExecuteHostRunbookResult
				require.NoError(t, encoded.Get(&result))
				require.Equal(t, ExecuteHostRunbookResult{Output: "output", ErrorMessage: "stderr", ExitCode: int(params.exitCode)}, result)
			}
			if params.runbook != "" {
				require.Empty(t, fakeAgent.ExecuteScriptNames)
			} else {
				require.Equal(t, []string{"reboot"}, fakeAgent.ExecuteScriptNames)
				require.Equal(t, [][]string{{"argument"}}, fakeAgent.ExecuteScriptArgs)
			}
			database.AssertExpectations(t)
		})
	}
}
