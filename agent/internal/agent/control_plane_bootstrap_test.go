// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dsx-ai-factory/nvke/agent/internal/pkidir"
	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
	nvkeutils "github.com/dsx-ai-factory/nvke/agent/pkg/utils"
)

const seedTestClusterID = "fa899323-4e36-4443-8097-311b8d4f9dc4"

func seedInitRequest() *pb.InitControlPlaneRequest {
	return &pb.InitControlPlaneRequest{
		OperationId: "initialize-seed",
		Bootstrap: &pb.ControlPlaneBootstrap{
			Cluster: &pb.ControlPlaneCluster{
				ClusterId: seedTestClusterID, KubernetesVersion: "v1.36.3",
				Mode:        pb.ControlPlaneBootstrapMode_CONTROL_PLANE_BOOTSTRAP_MODE_ISOLATED,
				ApiEndpoint: "cluster.example.test:6443", PodNetworkCidr: "10.244.0.0/16",
			},
			Host: &pb.ControlPlaneHost{Name: "seed", AdvertiseAddress: "192.0.2.2"},
		},
	}
}

func writeSeedTestFile(t *testing.T, s *NodeAgentServer, path, contents string) {
	t.Helper()
	path = s.resolveFilePath(path)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
}

func TestInitControlPlaneRefusesUnsafeState(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   func(*testing.T, *NodeAgentServer, *pb.InitControlPlaneRequest)
		code    codes.Code
		message string
	}{
		{"foreign PKI owner", func(t *testing.T, s *NodeAgentServer, _ *pb.InitControlPlaneRequest) {
			writeSeedTestFile(t, s, filepath.Join(kubeadmPKIDir, pkidir.MarkerFile), "e7e31b10-e696-4e56-813e-9b24c4d4caee")
		}, codes.FailedPrecondition, "belongs to cluster"},
		{"unclaimed PKI", func(t *testing.T, s *NodeAgentServer, _ *pb.InitControlPlaneRequest) {
			writeSeedTestFile(t, s, filepath.Join(kubeadmPKIDir, "sa.key"), "fixture")
		}, codes.FailedPrecondition, "no cluster marker"},
		{"existing etcd data", func(t *testing.T, s *NodeAgentServer, _ *pb.InitControlPlaneRequest) {
			writeSeedTestFile(t, s, "/var/lib/etcd/member/snap/db", "fixture")
		}, codes.FailedPrecondition, "require recovery"},
		{"worker credentials", func(t *testing.T, s *NodeAgentServer, _ *pb.InitControlPlaneRequest) {
			writeSeedTestFile(t, s, "/etc/kubernetes/kubelet.conf", "fixture")
		}, codes.FailedPrecondition, "kubelet credential"},
		{"registered host has an isolated kubelet drop-in", func(t *testing.T, s *NodeAgentServer, req *pb.InitControlPlaneRequest) {
			req.Bootstrap.Cluster.Mode = pb.ControlPlaneBootstrapMode_CONTROL_PLANE_BOOTSTRAP_MODE_REGISTERED
			writeSeedTestFile(t, s, isolatedKubeletDropInPath, "fixture")
		}, codes.FailedPrecondition, "reset the isolated kubelet"},
		{"legacy init pending", func(_ *testing.T, s *NodeAgentServer, _ *pb.InitControlPlaneRequest) {
			s.NodeStatus = &NodeStatus{Phase: InitPhase, Status: PendingStatus}
		}, codes.FailedPrecondition, "legacy kubeadm bootstrap is pending"},
		{"malformed encryption key", func(_ *testing.T, _ *NodeAgentServer, req *pb.InitControlPlaneRequest) {
			req.Bootstrap.ApiEncryption = &pb.ControlPlaneAPIEncryption{Key: "invalid"}
		}, codes.InvalidArgument, "invalid API encryption configuration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newKubeadmFileTestServer(t)
			runner := &MockRunner{}
			s.Runner = runner
			req := seedInitRequest()
			tc.setup(t, s, req)

			_, err := s.InitControlPlane(t.Context(), req)
			require.ErrorContains(t, err, tc.message)
			require.Equal(t, tc.code, status.Code(err))
			require.Zero(t, runner.RunCalls)
			require.Empty(t, s.NodeStatus.NodeAgentOperations)
		})
	}
}

type seedRunner struct {
	MockRunner
	run func(string, []string) ([]byte, error)
}

func (r *seedRunner) Run(cmd string, args []string, _ *nvkeutils.CommandOptions) ([]byte, error) {
	return r.run(cmd, args)
}

func TestInitControlPlaneStartsOnceAndReportsMember(t *testing.T) {
	for _, tc := range []struct {
		name       string
		registered bool
	}{
		{name: "isolated kubelet"},
		{name: "registered kubelet", registered: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testInitControlPlaneStartsOnceAndReportsMember(t, tc.registered)
		})
	}
}

func testInitControlPlaneStartsOnceAndReportsMember(t *testing.T, registered bool) {
	t.Helper()
	s := newKubeadmFileTestServer(t)
	s.etcdClient = &fakeEtcdMemberClient{localID: 0xabc1, leaderID: 0xabc1}
	persister := &recordingPersister{}
	s.Persister = persister
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/readyz" {
			http.NotFound(w, req)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer api.Close()
	s.clientRegistry = &fakeLocalClientRegistry{localClient: newTestClientset(t, api.URL)}

	type command struct {
		name string
		args []string
	}
	calls := make(chan command, 5)
	proceed := make(chan struct{})
	release := sync.OnceFunc(func() { close(proceed) })
	defer release()
	s.Runner = &seedRunner{run: func(name string, args []string) ([]byte, error) {
		calls <- command{name, args}
		if name == "kubeadm" {
			<-proceed
		}
		return nil, nil
	}}

	req := seedInitRequest()
	if registered {
		req.Bootstrap.Cluster.Mode = pb.ControlPlaneBootstrapMode_CONTROL_PLANE_BOOTSTRAP_MODE_REGISTERED
	}
	req.Bootstrap.Cluster.SkipKubeProxy = true
	req.Bootstrap.ApiEncryption = &pb.ControlPlaneAPIEncryption{Key: testKey1, KeyName: "key-1", Resources: []string{"secrets"}}
	started, err := s.InitControlPlane(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, pb.NodeAgentOperationPhase_NODE_AGENT_OPERATION_PHASE_RUNNING, started.GetOperation().GetPhase())
	ctx := t.Context()
	expected := []command{
		{"systemctl", []string{"daemon-reload"}},
		{"kubeadm", []string{
			"init", "--config", s.resolveFilePath(controlPlaneBootstrapConfigPath),
			"--skip-phases=kubeconfig/kubelet,mark-control-plane,kubelet-finalize,upload-certs,show-join-command,addon/kube-proxy",
		}},
	}
	if registered {
		expected = []command{{"kubeadm", []string{
			"init", "--config", s.resolveFilePath(controlPlaneBootstrapConfigPath),
			"--skip-phases=upload-certs,show-join-command,addon/kube-proxy",
		}}}
	}
	for _, want := range expected {
		select {
		case got := <-calls:
			require.Equal(t, want, got)
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %s", want.name)
		}
	}

	owner, err := pkidir.Owner(s.resolveFilePath(kubeadmPKIDir))
	require.NoError(t, err)
	require.Equal(t, seedTestClusterID, owner)
	if registered {
		require.NoFileExists(t, s.resolveFilePath(isolatedKubeletDropInPath))
	} else {
		dropIn, err := os.ReadFile(s.resolveFilePath(isolatedKubeletDropInPath))
		require.NoError(t, err)
		require.Contains(t, string(dropIn), "KUBELET_KUBECONFIG_ARGS=")
	}
	info, err := os.Stat(s.resolveFilePath(controlPlaneBootstrapConfigPath))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	require.FileExists(t, s.resolveFilePath("/etc/kubernetes/kube-api-encryption/encryption-config.yaml"))

	poll, err := s.InitControlPlane(ctx, req)
	require.NoError(t, err)
	require.Equal(t, "kubeadm-init", poll.GetOperation().GetStep())
	conflict := seedInitRequest()
	if !registered {
		conflict.Bootstrap.Cluster.Mode = pb.ControlPlaneBootstrapMode_CONTROL_PLANE_BOOTSTRAP_MODE_REGISTERED
	}
	_, err = s.InitControlPlane(ctx, conflict)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	conflict.Bootstrap.Cluster.Mode = req.Bootstrap.Cluster.Mode
	conflict.Bootstrap.Host.Name = "other-seed"
	_, err = s.InitControlPlane(ctx, conflict)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	conflict.OperationId = "second-attempt"
	_, err = s.InitControlPlane(ctx, conflict)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	_, err = s.ExecuteKubeadmReset(ctx, &pb.KubeadmResetRequest{})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	release()
	finished := waitForSeedOperation(t, s, req)
	require.Equal(t, pb.NodeAgentOperationPhase_NODE_AGENT_OPERATION_PHASE_SUCCEEDED, finished.GetOperation().GetPhase())
	require.Equal(t, "abc1", finished.GetEtcdMemberId())
	require.NoFileExists(t, s.resolveFilePath(controlPlaneBootstrapConfigPath))
	require.Empty(t, calls)

	require.Eventually(t, func() bool {
		snapshots := persister.Snapshots()
		last := snapshots[len(snapshots)-1]
		op := last.NodeAgentOperations[req.GetOperationId()]
		return op.Phase == NodeAgentOperationPhaseSucceeded && op.Result == "abc1" &&
			last.Role == ControlPlaneRole && last.Status == ReadyStatus
	}, time.Second, time.Millisecond)
}

func TestInitControlPlaneReportsInterruptedAttempt(t *testing.T) {
	s := newKubeadmFileTestServer(t)
	persister := &recordingPersister{}
	s.Persister = persister
	runner := &MockRunner{}
	s.Runner = runner
	req := seedInitRequest()
	s.NodeStatus = &NodeStatus{NodeAgentOperations: map[string]NodeAgentOperation{
		req.GetOperationId(): {
			ID: req.GetOperationId(), Type: initControlPlaneOperation, Phase: NodeAgentOperationPhaseRunning,
			Step: "kubeadm-init", Target: seedTestClusterID + "/seed",
		},
	}}

	got, err := s.InitControlPlane(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, pb.NodeAgentOperationPhase_NODE_AGENT_OPERATION_PHASE_FAILED, got.GetOperation().GetPhase())
	require.Equal(t, pb.ControlPlaneBootstrapFailureReason_CONTROL_PLANE_BOOTSTRAP_FAILURE_REASON_INTERRUPTED, got.GetFailureReason())
	require.Zero(t, runner.RunCalls)
	require.Len(t, persister.Snapshots(), 1)
	require.True(t, persister.Snapshots()[0].NodeAgentOperations[req.GetOperationId()].Interrupted)
}

func TestInitControlPlaneRedactsKubeadmFailure(t *testing.T) {
	s := newKubeadmFileTestServer(t)
	s.Runner = &seedRunner{run: func(name string, _ []string) ([]byte, error) {
		if name != "kubeadm" {
			return nil, nil
		}
		return []byte("error execution phase fixture: " + testKey1), errors.New("exit status 1")
	}}
	req := seedInitRequest()
	req.Bootstrap.ApiEncryption = &pb.ControlPlaneAPIEncryption{Key: testKey1}
	_, err := s.InitControlPlane(t.Context(), req)
	require.NoError(t, err)

	got := waitForSeedOperation(t, s, req)
	require.Equal(t, pb.ControlPlaneBootstrapFailureReason_CONTROL_PLANE_BOOTSTRAP_FAILURE_REASON_EXECUTION_FAILED, got.GetFailureReason())
	require.Contains(t, got.GetOperation().GetErrorMessage(), "error execution phase fixture")
	require.NotContains(t, got.GetOperation().GetErrorMessage(), testKey1)
	require.NoFileExists(t, s.resolveFilePath(controlPlaneBootstrapConfigPath))
}

func waitForSeedOperation(t *testing.T, s *NodeAgentServer, req *pb.InitControlPlaneRequest) *pb.InitControlPlaneResponse {
	t.Helper()
	var response *pb.InitControlPlaneResponse
	require.Eventually(t, func() bool {
		var err error
		response, err = s.InitControlPlane(t.Context(), req)
		return err == nil && response.GetOperation().GetPhase() != pb.NodeAgentOperationPhase_NODE_AGENT_OPERATION_PHASE_RUNNING
	}, 2*time.Second, time.Millisecond)
	return response
}
