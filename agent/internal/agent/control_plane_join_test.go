// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dsx-ai-factory/nvke/agent/internal/material/materialtest"
	"github.com/dsx-ai-factory/nvke/agent/internal/pkidir"
	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
)

const (
	testJoinClusterID = 987
	testJoinMemberID  = 0xabc2
	testJoinPeerURL   = "https://192.0.2.3:2380"
)

func joiningControlPlaneRequest() *pb.JoinControlPlaneRequest {
	bootstrap := seedInitRequest().GetBootstrap()
	bootstrap.Host.Name = "second"
	bootstrap.Host.AdvertiseAddress = "192.0.2.3"
	return &pb.JoinControlPlaneRequest{
		OperationId:           "join-second",
		Bootstrap:             bootstrap,
		ExistingEtcdEndpoints: []string{"https://192.0.2.2:2379"},
	}
}

func stageJoinTestPKI(t *testing.T, s *NodeAgentServer, owner string) {
	t.Helper()
	bundle := materialtest.NewBundle(t, "")
	require.NoError(t, pkidir.Claim(s.resolveFilePath(kubeadmPKIDir), owner))
	require.NoError(t, newDiskPKIStore(s.RootPath, s.kubeadmFileOps).Write(&bundle))
}

func TestJoinControlPlaneChecksPKIBeforeMutation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   func(*testing.T, *NodeAgentServer, *pb.JoinControlPlaneRequest)
		code    codes.Code
		message string
	}{
		{
			"missing marker", func(*testing.T, *NodeAgentServer, *pb.JoinControlPlaneRequest) {},
			codes.FailedPrecondition, "shared PKI must be installed",
		},
		{"foreign cluster", func(t *testing.T, s *NodeAgentServer, _ *pb.JoinControlPlaneRequest) {
			stageJoinTestPKI(t, s, "f6b99100-3e2b-4862-8d45-d3c25509b196")
		}, codes.FailedPrecondition, "shared PKI must be installed"},
		{"missing shared key", func(t *testing.T, s *NodeAgentServer, _ *pb.JoinControlPlaneRequest) {
			stageJoinTestPKI(t, s, seedTestClusterID)
			require.NoError(t, os.Remove(filepath.Join(s.RootPath, kubeadmPKIDir, "sa.key")))
		}, codes.FailedPrecondition, "reading shared PKI"},
		{"invalid signing key", func(t *testing.T, s *NodeAgentServer, _ *pb.JoinControlPlaneRequest) {
			stageJoinTestPKI(t, s, seedTestClusterID)
			writeSeedTestFile(t, s, filepath.Join(kubeadmPKIDir, "sa.key"), "fixture")
		}, codes.FailedPrecondition, "validating shared PKI"},
		{"invalid endpoint", func(_ *testing.T, _ *NodeAgentServer, req *pb.JoinControlPlaneRequest) {
			req.ExistingEtcdEndpoints = []string{"http://192.0.2.2:2379"}
		}, codes.InvalidArgument, "etcd endpoints must be HTTPS URLs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newKubeadmFileTestServer(t)
			runner := &MockRunner{}
			s.Runner = runner
			req := joiningControlPlaneRequest()
			tc.setup(t, s, req)

			_, err := s.JoinControlPlane(t.Context(), req)
			require.ErrorContains(t, err, tc.message)
			require.Equal(t, tc.code, status.Code(err))
			require.Zero(t, runner.RunCalls)
			require.Empty(t, s.NodeStatus.NodeAgentOperations)
			require.NoFileExists(t, s.resolveFilePath(isolatedKubeletDropInPath))
		})
	}
}

type joinMembershipClient struct {
	members  []*etcdserverpb.Member
	added    []string
	promoted []uint64
	addErr   error
}

func joinTestResponseHeader() *etcdserverpb.ResponseHeader {
	return &etcdserverpb.ResponseHeader{ClusterId: testJoinClusterID, MemberId: 1}
}

func (c *joinMembershipClient) MemberList(context.Context, ...clientv3.OpOption) (*clientv3.MemberListResponse, error) {
	return &clientv3.MemberListResponse{Header: joinTestResponseHeader(), Members: c.members}, nil
}

func (c *joinMembershipClient) MemberAddAsLearner(_ context.Context, peers []string) (*clientv3.MemberAddResponse, error) {
	c.added = append(c.added, peers...)
	if c.addErr != nil {
		return nil, c.addErr
	}
	member := &etcdserverpb.Member{ID: testJoinMemberID, IsLearner: true, PeerURLs: peers}
	c.members = append(c.members, member)
	return &clientv3.MemberAddResponse{Header: joinTestResponseHeader(), Member: member, Members: c.members}, nil
}

func (c *joinMembershipClient) MemberPromote(_ context.Context, id uint64) (*clientv3.MemberPromoteResponse, error) {
	c.promoted = append(c.promoted, id)
	if len(c.promoted) == 1 {
		return nil, rpctypes.ErrMemberLearnerNotReady
	}
	return &clientv3.MemberPromoteResponse{Header: joinTestResponseHeader()}, nil
}

func (*joinMembershipClient) Close() error { return nil }

func TestJoinControlPlaneReconcilesEtcdBeforePromotion(t *testing.T) {
	for _, tc := range []struct {
		name          string
		localState    bool
		localID       uint64
		remoteHost    string
		remoteLearner bool
		add           bool
		promote       bool
		recovery      string
		registered    bool
		addFailure    string
	}{
		{name: "fresh host adds and promotes one learner", add: true, promote: true},
		{name: "registered host finalizes the kubelet after promotion", add: true, promote: true, registered: true},
		{
			name: "registered host with local state and no kubeconfig needs recovery", localState: true, remoteHost: "second",
			recovery: "without a kubelet kubeconfig", registered: true,
		},
		{
			name: "failed learner add leaves registered kubelet credentials unstaged", add: true, registered: true,
			addFailure: "etcd is unavailable",
		},
		{name: "resumes an unstarted learner", remoteLearner: true, promote: true},
		{name: "promotes a running learner", localState: true, remoteHost: "second", remoteLearner: true, promote: true},
		{name: "accepts an already promoted local member", localState: true, remoteHost: "second"},
		{name: "started learner without local state", remoteHost: "second", remoteLearner: true, recovery: "local control-plane state is absent"},
		{name: "stale voter", remoteHost: "second", recovery: "local control-plane state is absent"},
		{name: "local state without a membership record", localState: true, recovery: "without a matching etcd member"},
		{name: "local member identity conflicts", localState: true, localID: 0xabc3, remoteHost: "second", recovery: "member ID conflicts"},
		{name: "peer address belongs to a different host", remoteHost: "another-host", recovery: "peer address conflict"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newKubeadmFileTestServer(t)
			stageJoinTestPKI(t, s, seedTestClusterID)
			s.etcdHealthPollInterval = time.Millisecond
			s.etcdHealthTimeout = time.Second
			remote := &joinMembershipClient{members: []*etcdserverpb.Member{{
				ID: 1, Name: "seed", PeerURLs: []string{"https://192.0.2.2:2380"},
			}}}
			if tc.addFailure != "" {
				remote.addErr = errors.New(tc.addFailure)
			}
			if tc.remoteLearner || tc.remoteHost != "" {
				remote.members = append(remote.members, &etcdserverpb.Member{
					ID:       testJoinMemberID,
					PeerURLs: []string{testJoinPeerURL}, Name: tc.remoteHost, IsLearner: tc.remoteLearner,
				})
			}
			s.joinEtcdClient = remote
			if tc.localState {
				writeSeedTestFile(t, s, "/var/lib/etcd/member/snap/db", "fixture")
			}
			localID := tc.localID
			if localID == 0 {
				localID = testJoinMemberID
			}
			s.etcdClient = &fakeEtcdMemberClient{statusFn: func(context.Context, int) (*clientv3.StatusResponse, error) {
				return &clientv3.StatusResponse{
					Header: &etcdserverpb.ResponseHeader{ClusterId: testJoinClusterID, MemberId: localID},
					Leader: 1,
				}, nil
			}}
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path != "/readyz" {
					http.NotFound(w, req)
					return
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer api.Close()
			s.clientRegistry = &fakeLocalClientRegistry{localClient: newTestClientset(t, api.URL)}

			var kubeadmPhases []string
			var rendered string
			s.Runner = &seedRunner{run: func(command string, args []string) ([]byte, error) {
				if command != "kubeadm" {
					return nil, nil
				}
				kubeadmPhases = append(kubeadmPhases, strings.Join(args[2:len(args)-2], "/"))
				if args[2] == "etcd" {
					content, err := os.ReadFile(s.resolveFilePath(controlPlaneBootstrapConfigPath))
					rendered = string(content)
					if err != nil {
						return nil, errors.New("error reading join kubeadm config")
					}
				}
				return nil, nil
			}}

			req := joiningControlPlaneRequest()
			if tc.registered {
				req.Bootstrap.Cluster.Mode = pb.ControlPlaneBootstrapMode_CONTROL_PLANE_BOOTSTRAP_MODE_REGISTERED
			}
			started, err := s.JoinControlPlane(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, pb.NodeAgentOperationPhase_NODE_AGENT_OPERATION_PHASE_RUNNING, started.GetOperation().GetPhase())
			var finished *pb.JoinControlPlaneResponse
			require.Eventually(t, func() bool {
				var err error
				finished, err = s.JoinControlPlane(t.Context(), req)
				return err == nil && finished.GetOperation().GetPhase() != pb.NodeAgentOperationPhase_NODE_AGENT_OPERATION_PHASE_RUNNING
			}, 2*time.Second, time.Millisecond)

			if tc.recovery != "" {
				require.Equal(t, pb.ControlPlaneBootstrapFailureReason_CONTROL_PLANE_BOOTSTRAP_FAILURE_REASON_ETCD_RECOVERY_REQUIRED,
					finished.GetFailureReason())
				require.Contains(t, finished.GetOperation().GetErrorMessage(), tc.recovery)
				if tc.registered {
					require.Equal(t, "abc2", finished.GetEtcdMemberId())
				}
			} else if tc.addFailure != "" {
				require.Equal(t, pb.ControlPlaneBootstrapFailureReason_CONTROL_PLANE_BOOTSTRAP_FAILURE_REASON_EXECUTION_FAILED,
					finished.GetFailureReason())
				require.Contains(t, finished.GetOperation().GetErrorMessage(), tc.addFailure)
				require.NotContains(t, kubeadmPhases, "kubeconfig/kubelet")
			} else {
				require.Equal(t, pb.NodeAgentOperationPhase_NODE_AGENT_OPERATION_PHASE_SUCCEEDED, finished.GetOperation().GetPhase(),
					finished.GetOperation().GetErrorMessage())
				require.Equal(t, "abc2", finished.GetEtcdMemberId())
			}
			if tc.add {
				require.Equal(t, []string{testJoinPeerURL}, remote.added)
			} else {
				require.Empty(t, remote.added)
			}
			if tc.promote {
				require.Equal(t, []uint64{testJoinMemberID, testJoinMemberID}, remote.promoted)
			} else {
				require.Empty(t, remote.promoted)
			}
			if tc.localState {
				require.Empty(t, kubeadmPhases)
			} else if tc.recovery == "" && tc.addFailure == "" {
				expected := []string{
					"certs/all", "kubeconfig/admin", "kubeconfig/controller-manager", "kubeconfig/scheduler", "etcd/local", "control-plane/all",
				}
				if tc.registered {
					expected = append(expected, "kubeconfig/kubelet")
					require.NoFileExists(t, s.resolveFilePath(isolatedKubeletDropInPath))
				}
				expected = append(expected, "kubelet-start")
				if tc.registered {
					expected = append(expected, "mark-control-plane", "kubelet-finalize/all")
				}
				require.Equal(t, expected, kubeadmPhases)
				require.Contains(t, rendered, "second=https://192.0.2.3:2380,seed=https://192.0.2.2:2380")
				require.Contains(t, rendered, "initial-cluster-state")
				require.NotContains(t, rendered, "bootstrapTokens")
			}
		})
	}
}
