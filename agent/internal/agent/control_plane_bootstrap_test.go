// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
)

func TestJoinControlPlanePKIPreflight(t *testing.T) {
	files := []string{"ca.crt", "ca.key", "etcd/ca.crt", "etcd/ca.key", "front-proxy-ca.crt", "front-proxy-ca.key", "sa.key", "sa.pub"}
	type testCase struct {
		name      string
		missing   string
		directory string
	}
	tests := []testCase{
		{name: "all files present"},
		{name: "directory instead of a file", directory: "ca.crt"},
	}
	for _, file := range files {
		tests = append(tests, testCase{name: "missing " + file, missing: file})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			for _, file := range files {
				path := filepath.Join(root, pkiDir, file)
				switch file {
				case tt.missing:
					continue
				case tt.directory:
					require.NoError(t, os.MkdirAll(path, 0o755))
				default:
					require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
					require.NoError(t, os.WriteFile(path, []byte("placeholder"), 0o600))
				}
			}
			server := &NodeAgentServer{RootPath: root, Runner: &MockRunner{Err: errors.New("stop before running kubeadm")}}
			req := &pb.JoinControlPlaneRequest{
				OperationId: "join-cp-2",
				Bootstrap: &pb.ControlPlaneBootstrap{
					Cluster:       &pb.ControlPlaneCluster{Isolated: true},
					Host:          &pb.ControlPlaneHost{Name: "cp-2", AdvertiseAddress: "192.0.2.2"},
					KubeadmConfig: "test config",
				},
				ExistingEtcdEndpoints: []string{"https://192.0.2.1:2379"},
				EtcdPeerUrl:           "https://192.0.2.2:2380",
			}
			resp, err := server.JoinControlPlane(t.Context(), req)
			if tt.missing != "" || tt.directory != "" {
				require.Equal(t, codes.FailedPrecondition, status.Code(err))
				assert.ErrorContains(t, err, tt.missing+tt.directory)
				assert.Empty(t, server.NodeStatus.NodeAgentOperations)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, pb.NodeAgentOperationPhase_NODE_AGENT_OPERATION_PHASE_RUNNING, resp.GetOperation().GetPhase())
			spec := nodeAgentOperationSpec{ID: req.GetOperationId(), Type: operationTypeControlPlaneBootstrap}
			require.Eventually(t, func() bool {
				op, err := server.getNodeAgentOperation(spec)
				return err == nil && op.Phase == NodeAgentOperationPhaseFailed
			}, time.Second, time.Millisecond)

			// A poll returns the existing result even when relayed files were removed.
			require.NoError(t, os.Remove(filepath.Join(root, pkiDir, "ca.crt")))
			resp, err = server.JoinControlPlane(t.Context(), req)
			require.NoError(t, err)
			assert.Equal(t, pb.NodeAgentOperationPhase_NODE_AGENT_OPERATION_PHASE_FAILED, resp.GetOperation().GetPhase())
			assert.Contains(t, resp.GetOperation().GetErrorMessage(), "stop before running kubeadm")
		})
	}
}

func TestSetEtcdJoinArgs(t *testing.T) {
	tests := []struct {
		name        string
		config      string
		wantErr     bool
		wantInitial int
	}{
		{
			name: "replaces a stale initial-cluster and keeps other args",
			config: "apiVersion: kubeadm.k8s.io/v1beta4\nkind: InitConfiguration\n---\n" +
				"apiVersion: kubeadm.k8s.io/v1beta4\nkind: ClusterConfiguration\netcd:\n  local:\n    extraArgs:\n" +
				"    - name: quota-backend-bytes\n      value: \"1\"\n    - name: initial-cluster\n      value: old\n",
			wantInitial: 1,
		},
		{
			name:    "fails without a ClusterConfiguration",
			config:  "apiVersion: kubeadm.k8s.io/v1beta4\nkind: InitConfiguration\n",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, controlPlaneBootstrapConfigPath)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte(tt.config), 0o600))

			err := (&NodeAgentServer{RootPath: root}).setEtcdJoinArgs("cp-1=https://10.0.0.1:2380,cp-2=https://10.0.0.2:2380")
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			got, _ := os.ReadFile(path)
			assert.Equal(t, tt.wantInitial, strings.Count(string(got), "name: initial-cluster\n"))
			assert.Contains(t, string(got), "value: cp-1=https://10.0.0.1:2380,cp-2=https://10.0.0.2:2380")
			assert.Contains(t, string(got), "name: quota-backend-bytes")
			assert.Contains(t, string(got), "value: existing")
			assert.Contains(t, string(got), "kind: InitConfiguration")
		})
	}
}
