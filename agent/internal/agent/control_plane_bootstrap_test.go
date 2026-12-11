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
	"go.etcd.io/etcd/api/v3/etcdserverpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
	nvkeutils "github.com/dsx-ai-factory/nvke/agent/pkg/utils"
)

const (
	spikeClusterID      = "713f3888-9544-4ba3-a15e-d78594185a0c"
	otherSpikeClusterID = "45b00c30-85ab-4bd8-b9ac-aa77c123ecc5"
)

func TestInitControlPlanePKIClusterID(t *testing.T) {
	tests := []struct {
		name           string
		clusterID      string
		files          map[string]string
		pinDirDangling bool
		code           codes.Code
		message        string
	}{
		{name: "pins the cluster before bootstrap commands", clusterID: spikeClusterID},
		{
			name: "resumes with the pinned cluster and existing PKI", clusterID: spikeClusterID,
			files: map[string]string{clusterPinFile: spikeClusterID, pkiDir + "/ca.crt": "existing"},
		},
		{
			name: "rejects a different cluster", clusterID: otherSpikeClusterID,
			files: map[string]string{clusterPinFile: spikeClusterID},
			code:  codes.FailedPrecondition, message: "pinned to cluster",
		},
		{
			name: "rejects even partial PKI without a pin", clusterID: spikeClusterID,
			files: map[string]string{pkiDir + "/etcd/ca.key": "existing"},
			code:  codes.FailedPrecondition, message: "etcd/ca.key",
		},
		{
			name: "fails before bootstrap if the pin cannot be saved", clusterID: spikeClusterID,
			pinDirDangling: true, code: codes.Internal, message: "save the cluster pin",
		},
		{name: "requires a cluster ID", code: codes.InvalidArgument, message: "cluster_id is not a UUID"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			for path, content := range tt.files {
				writeControlPlaneTestFile(t, root, path, content)
			}
			pinPath := filepath.Join(root, clusterPinFile)
			if tt.pinDirDangling {
				dir := filepath.Dir(pinPath)
				require.NoError(t, os.MkdirAll(filepath.Dir(dir), 0o755))
				require.NoError(t, os.Symlink(filepath.Join(root, "absent"), dir))
			}
			runner := &MockRunner{Runners: []runner{
				func(_ string, _ []string, _ *nvkeutils.CommandOptions) (bool, []byte, error) {
					pinned, err := os.ReadFile(pinPath)
					if err != nil || strings.TrimSpace(string(pinned)) != tt.clusterID {
						return true, nil, errors.New("bootstrap command ran without the expected pin")
					}
					return true, nil, errors.New("pin observed before first bootstrap command")
				},
			}}
			server := &NodeAgentServer{RootPath: root, Runner: runner}
			req := &pb.InitControlPlaneRequest{
				OperationId: "init",
				Bootstrap: &pb.ControlPlaneBootstrap{
					Cluster:       &pb.ControlPlaneCluster{ClusterId: tt.clusterID, Isolated: true},
					Host:          &pb.ControlPlaneHost{Name: "cp-1", AdvertiseAddress: "192.0.2.1"},
					KubeadmConfig: "test config",
				},
			}
			server.loadClusterPin()
			_, err := server.InitControlPlane(t.Context(), req)
			if tt.code != codes.OK {
				require.Equal(t, tt.code, status.Code(err))
				assert.ErrorContains(t, err, tt.message)
				assert.Zero(t, runner.RunCalls)
				assert.NoFileExists(t, filepath.Join(root, controlPlaneBootstrapConfigPath))
				if original, exists := tt.files[clusterPinFile]; exists {
					got, err := os.ReadFile(pinPath)
					require.NoError(t, err)
					assert.Equal(t, original, string(got))
				} else {
					assert.NoFileExists(t, pinPath)
				}
				return
			}
			require.NoError(t, err)
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				op, err := server.getNodeAgentOperation(nodeAgentOperationSpec{ID: "init", Type: operationTypeControlPlaneBootstrap})
				if assert.NoError(c, err) {
					assert.Equal(c, NodeAgentOperationPhaseFailed, op.Phase)
					assert.Contains(c, op.ErrorMessage, "pin observed before first bootstrap command")
				}
			}, time.Second, time.Millisecond)
			assert.Equal(t, tt.clusterID, server.pinnedClusterID())
			req.Bootstrap.Cluster.ClusterId = otherSpikeClusterID
			_, err = server.InitControlPlane(t.Context(), req)
			assert.Equal(t, codes.FailedPrecondition, status.Code(err), "a reused operation ID must still match the pinned cluster")
		})
	}
}

func TestKubeadmResetPKIClusterID(t *testing.T) {
	tests := []struct {
		name            string
		resetErr        error
		bootstrapActive bool
		removeFails     bool
		pinNotLoaded    bool
	}{
		{name: "clears the pin on successful reset"},
		{name: "clears the pin file even if the pin is not loaded", pinNotLoaded: true},
		{name: "keeps the pin on failed reset", resetErr: errors.New("reset failed")},
		{name: "keeps the pin during an active bootstrap", bootstrapActive: true},
		{name: "returns an error if clearing the pin fails", removeFails: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			pinPath := filepath.Join(root, clusterPinFile)
			if tt.removeFails {
				writeControlPlaneTestFile(t, root, clusterPinFile+"/entry", "unexpected pin directory")
			} else {
				writeControlPlaneTestFile(t, root, clusterPinFile, spikeClusterID)
			}
			runner := &MockRunner{Err: tt.resetErr}
			server := &NodeAgentServer{RootPath: root, Runner: runner, Persister: &MockPersister{}, NodeStatus: &NodeStatus{}, clusterPin: spikeClusterID}
			if tt.pinNotLoaded {
				server.clusterPin = ""
			}
			if tt.bootstrapActive {
				server.activeOperations = map[string]struct{}{"init": {}}
				server.NodeStatus.NodeAgentOperations = map[string]NodeAgentOperation{
					"init": {Type: operationTypeControlPlaneBootstrap, Phase: NodeAgentOperationPhaseRunning},
				}
			}
			_, err := server.ExecuteKubeadmReset(t.Context(), &pb.KubeadmResetRequest{})
			switch {
			case tt.bootstrapActive:
				assert.Equal(t, codes.FailedPrecondition, status.Code(err))
				assert.Zero(t, runner.RunCalls)
				assert.FileExists(t, pinPath)
			case tt.removeFails:
				assert.Equal(t, codes.Internal, status.Code(err))
				assert.Equal(t, ErrorStatus, server.NodeStatus.Status)
				assert.DirExists(t, pinPath)
			case tt.resetErr != nil:
				require.NoError(t, err)
				assert.Equal(t, ErrorStatus, server.NodeStatus.Status)
				assert.FileExists(t, pinPath)
			default:
				require.NoError(t, err)
				assert.Equal(t, "reset", server.NodeStatus.Status)
				assert.NoFileExists(t, pinPath)
				assert.Empty(t, server.pinnedClusterID())
			}
		})
	}
}

func writeControlPlaneTestFile(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

func TestJoinControlPlanePKIPreflight(t *testing.T) {
	files := []string{"ca.crt", "ca.key", "etcd/ca.crt", "etcd/ca.key", "front-proxy-ca.crt", "front-proxy-ca.key", "sa.key", "sa.pub"}
	type testCase struct {
		name      string
		missing   string
		directory string
		pinned    string
		wantErr   string
	}
	tests := []testCase{
		{name: "all files present", pinned: spikeClusterID},
		{name: "directory instead of a file", directory: "ca.crt", pinned: spikeClusterID, wantErr: "ca.crt"},
		{name: "no pin", wantErr: "pinned no cluster"},
		{name: "pinned to another cluster", pinned: otherSpikeClusterID, wantErr: otherSpikeClusterID},
	}
	for _, file := range files {
		tests = append(tests, testCase{name: "missing " + file, missing: file, pinned: spikeClusterID, wantErr: file})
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
			server := &NodeAgentServer{
				RootPath:   root,
				Runner:     &MockRunner{Err: errors.New("stop before running kubeadm")},
				clusterPin: tt.pinned,
				NodeStatus: &NodeStatus{},
			}
			req := &pb.JoinControlPlaneRequest{
				OperationId: "join-cp-2",
				Bootstrap: &pb.ControlPlaneBootstrap{
					Cluster:       &pb.ControlPlaneCluster{ClusterId: spikeClusterID, Isolated: true},
					Host:          &pb.ControlPlaneHost{Name: "cp-2", AdvertiseAddress: "192.0.2.2"},
					KubeadmConfig: "test config",
				},
				ExistingEtcdEndpoints: []string{"https://192.0.2.1:2379"},
				EtcdPeerUrl:           "https://192.0.2.2:2380",
			}
			resp, err := server.JoinControlPlane(t.Context(), req)
			if tt.wantErr != "" {
				require.Equal(t, codes.FailedPrecondition, status.Code(err))
				assert.ErrorContains(t, err, tt.wantErr)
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

// Joins after a reset, a reimage or a member removal must not start etcd on data that doesn't match its member.
func TestEtcdJoinActionFor(t *testing.T) {
	started := &etcdserverpb.Member{Name: "cp-2"}
	tests := []struct {
		name      string
		existing  *etcdserverpb.Member
		localData bool
		want      etcdJoinAction
	}{
		{name: "no member and no local data", want: addEtcdMember},
		{name: "no member but data left by a removed member", localData: true, want: refuseEtcdJoin},
		{name: "unstarted learner", existing: &etcdserverpb.Member{IsLearner: true}, want: reuseEtcdMember},
		{name: "started member with local data", existing: started, localData: true, want: reuseEtcdMember},
		{name: "started voter without local data", existing: started, want: replaceEtcdMember},
		{name: "started learner without local data", existing: &etcdserverpb.Member{Name: "cp-2", IsLearner: true}, want: replaceEtcdMember},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, etcdJoinActionFor(tt.existing, tt.localData))
		})
	}
}
