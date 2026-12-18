// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/dsx-ai-factory/nvke/agent/internal/pkidir"
	"github.com/dsx-ai-factory/nvke/agent/internal/redact"
	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
	"github.com/dsx-ai-factory/nvke/agent/pkg/kubeadmconfig"
)

const (
	kubeadmPhaseCerts         = "certs"
	kubeadmPhaseKubeconfig    = "kubeconfig"
	kubeadmPhaseAll           = "all"
	joinControlPlaneOperation = "join-control-plane"
	etcdRecoveryRequired      = "etcd-recovery-required"
	etcdPeerPort              = "2380"
)

type controlPlaneJoinEtcdClient interface {
	MemberList(ctx context.Context, opts ...clientv3.OpOption) (*clientv3.MemberListResponse, error)
	MemberAddAsLearner(ctx context.Context, peerURLs []string) (*clientv3.MemberAddResponse, error)
	MemberPromote(ctx context.Context, memberID uint64) (*clientv3.MemberPromoteResponse, error)
	Close() error
}

// JoinControlPlane starts or reports bootstrap of an additional control-plane host.
func (s *NodeAgentServer) JoinControlPlane(ctx context.Context, req *pb.JoinControlPlaneRequest) (*pb.JoinControlPlaneResponse, error) {
	defer logRPCSpan(ctx, "JoinControlPlane")()

	bootstrap := req.GetBootstrap()
	clusterID, host, err := controlPlaneBootstrapIdentity(bootstrap)
	if err != nil {
		return nil, err
	}

	s.controlPlaneBootstrapMu.Lock()
	defer s.controlPlaneBootstrapMu.Unlock()

	plan := newControlPlaneKubeadmPlan(bootstrap.GetCluster())
	var artifacts *kubeadmconfig.BootstrapArtifacts
	var endpoints []string
	spec := nodeAgentOperationSpec{
		ID:              req.GetOperationId(),
		Type:            joinControlPlaneOperation,
		Target:          plan.operationTarget(clusterID, host),
		MarkInterrupted: true,
		Preflight: func() error {
			endpoints = slices.Clone(req.GetExistingEtcdEndpoints())
			if len(endpoints) == 0 {
				return status.Error(codes.InvalidArgument, "at least one existing etcd endpoint is required")
			}
			for _, endpoint := range endpoints {
				if err := validateJoinEtcdURL(endpoint); err != nil {
					return status.Error(codes.InvalidArgument, err.Error())
				}
			}
			rendered, err := kubeadmconfig.RenderControlPlaneJoin(bootstrap, "")
			if err != nil {
				return status.Errorf(codes.InvalidArgument, "rendering control-plane configuration: %v", err)
			}
			if err := validateControlPlaneBootstrapEncryption(bootstrap.GetApiEncryption()); err != nil {
				return status.Errorf(codes.InvalidArgument, "invalid API encryption configuration: %v", err)
			}
			if err := s.checkControlPlaneBootstrapAdmission(plan.registered); err != nil {
				return err
			}
			if err := s.checkJoinPKI(clusterID); err != nil {
				return err
			}
			artifacts = rendered
			return nil
		},
	}
	op, err := s.startNodeAgentOperation(spec, func(ctx context.Context, progress nodeAgentOperationProgress) error {
		return s.runControlPlaneJoin(ctx, bootstrap, artifacts, endpoints, plan, progress)
	})
	if err != nil {
		return nil, err
	}

	return &pb.JoinControlPlaneResponse{
		Operation:     nodeAgentOperationToProto(op),
		EtcdMemberId:  op.Result,
		FailureReason: controlPlaneBootstrapFailure(op),
	}, nil
}

func validateJoinEtcdURL(endpoint string) error {
	invalid := errors.New("etcd endpoints must be HTTPS URLs with an explicit host and port")
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Path != "" ||
		u.RawQuery != "" || u.ForceQuery || strings.Contains(endpoint, "#") {
		return invalid
	}
	host := u.Hostname()
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.Zone() != "" || addr.IsUnspecified() {
			return invalid
		}
	} else if len(validation.IsDNS1123Subdomain(strings.ToLower(host))) != 0 {
		return invalid
	}
	if port, err := strconv.ParseUint(u.Port(), 10, 16); err != nil || port == 0 {
		return invalid
	}
	return nil
}

func (s *NodeAgentServer) checkJoinPKI(clusterID string) error {
	dir, err := s.controlPlanePKIDirectory()
	if err != nil {
		return err
	}
	owner, err := pkidir.Owner(dir)
	if err != nil {
		return status.Errorf(codes.Internal, "reading the PKI cluster marker: %v", err)
	}
	if owner != clusterID {
		return status.Error(codes.FailedPrecondition, "shared PKI must be installed for this cluster before join")
	}
	store := newDiskPKIStore(s.RootPath, s.kubeadmFileOps)
	bundle, err := store.Read()
	if err != nil {
		return status.Errorf(codes.FailedPrecondition, "reading shared PKI for join: %v", err)
	}
	if err := bundle.CheckKeys(); err != nil {
		return status.Errorf(codes.FailedPrecondition, "validating shared PKI for join: %v", err)
	}
	return nil
}

func (s *NodeAgentServer) hasLocalControlPlaneState() (bool, error) {
	hasState, err := s.localEncryptedDataMayExist()
	if err != nil || hasState {
		return hasState, err
	}
	for _, name := range []string{"etcd", "kube-controller-manager", "kube-scheduler"} {
		path := s.resolveFilePath("/etc/kubernetes/manifests/" + name + ".yaml")
		if _, err := os.Lstat(path); err == nil {
			return true, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("checking control-plane manifest %s: %w", name, err)
		}
	}
	return false, nil
}

func (s *NodeAgentServer) runControlPlaneJoin(
	ctx context.Context,
	bootstrap *pb.ControlPlaneBootstrap,
	artifacts *kubeadmconfig.BootstrapArtifacts,
	endpoints []string,
	plan controlPlaneKubeadmPlan,
	progress nodeAgentOperationProgress,
) error {
	s.staticPodMutationMu.Lock()
	defer s.staticPodMutationMu.Unlock()

	host := bootstrap.GetHost().GetName()
	address, err := netip.ParseAddr(bootstrap.GetHost().GetAdvertiseAddress())
	if err != nil {
		return fmt.Errorf("parsing the join advertise address: %w", err)
	}
	peerURL := "https://" + net.JoinHostPort(address.String(), etcdPeerPort)
	localState, err := s.hasLocalControlPlaneState()
	if err != nil {
		return fmt.Errorf("inspecting local control-plane state: %w", err)
	}
	if !localState {
		progress.SetStep("prepare-host")
		cleanup, err := s.stageControlPlaneBootstrap(artifacts, bootstrap.GetApiEncryption(), plan.registered)
		if err != nil {
			return err
		}
		defer cleanup()
		if err := s.runControlPlaneJoinPhases(bootstrap, plan.joinPreparePhases); err != nil {
			return err
		}
	}

	progress.SetStep("reconcile-etcd")
	remote := s.joinEtcdClient
	if remote == nil {
		remote, err = s.newKubeadmEtcdClient(endpoints)
		if err != nil {
			if localState {
				return recoveryRequired(fmt.Errorf("opening etcd client with existing local state: %w", err))
			}
			return fmt.Errorf("opening etcd client for join: %w", err)
		}
	}
	defer remote.Close()
	listCtx, cancel := s.etcdCallContext(ctx)
	list, err := remote.MemberList(listCtx)
	cancel()
	if err != nil {
		return fmt.Errorf("reading existing etcd membership: %w", err)
	}
	if list == nil || list.Header.GetClusterId() == 0 || len(list.Members) == 0 {
		return errors.New("existing etcd cluster returned no identity or members")
	}
	clusterID := list.Header.GetClusterId()

	member, err := findControlPlaneJoinMember(list.Members, host, peerURL)
	if member != nil {
		progress.SetResult(strconv.FormatUint(member.GetID(), 16))
	}
	if err != nil {
		return err
	}
	if localState {
		if member == nil {
			return recoveryRequired(errors.New("local control-plane state exists without a matching etcd member"))
		}
		if plan.registered {
			// Admission required the kubelet kubeconfig to be absent. Report the
			// matching member so recovery can account for both pieces of state.
			return recoveryRequired(errors.New("local control-plane state exists without a kubelet kubeconfig"))
		}
	} else {
		if member != nil && (!member.GetIsLearner() || member.GetName() != "" || len(member.GetClientURLs()) != 0) {
			return recoveryRequired(errors.New("matching etcd member has started but local control-plane state is absent"))
		}
		if member == nil {
			// Check that the existing peer list is usable before changing membership.
			if _, err := etcdJoinInitialCluster(list.Members, host, peerURL); err != nil {
				return err
			}
			addCtx, cancel := s.etcdCallContext(ctx)
			added, addErr := remote.MemberAddAsLearner(addCtx, []string{peerURL})
			cancel()
			if addErr != nil {
				return fmt.Errorf("adding local etcd learner: %w", addErr)
			}
			if added == nil {
				return recoveryRequired(errors.New("etcd returned no learner after adding the peer"))
			}
			member = added.Member
			if member != nil {
				progress.SetResult(strconv.FormatUint(member.GetID(), 16))
			}
			if added.Header.GetClusterId() != clusterID || member.GetID() == 0 || !member.GetIsLearner() ||
				!slices.ContainsFunc(added.Members, func(m *etcdserverpb.Member) bool {
					return m.GetID() == member.GetID() && slices.Contains(m.GetPeerURLs(), peerURL)
				}) {
				return recoveryRequired(errors.New("etcd learner response did not identify a member in the expected cluster"))
			}
			list.Members = added.Members
		}

		initialCluster, err := etcdJoinInitialCluster(list.Members, host, peerURL)
		if err != nil {
			return err
		}
		progress.SetStep("start-static-pods")
		if err := s.startJoiningControlPlane(bootstrap, initialCluster, plan.joinStartPhases); err != nil {
			return err
		}
	}

	progress.SetStep("verify-etcd-member")
	local, err := s.newEtcdMemberClient()
	if err != nil {
		return recoveryRequired(fmt.Errorf("opening local etcd client: %w", err))
	}
	defer local.Close()
	verifyTimeout := s.etcdHealthTimeoutOrDefault()
	if localState {
		// Reconciliation of prior state should return promptly if no local member is running.
		verifyTimeout = min(verifyTimeout, defaultEtcdCallTimeout)
	}
	if err := s.waitForJoiningEtcdMember(ctx, local, clusterID, member.GetID(), verifyTimeout); err != nil {
		return err
	}
	if member.GetIsLearner() {
		progress.SetStep("promote-etcd-learner")
		if err := s.promoteJoiningEtcdLearner(ctx, remote, member.GetID()); err != nil {
			return err
		}
	}

	progress.SetStep("verify-control-plane")
	st, err := s.waitForLocalEtcdHealthy(ctx, local)
	if err != nil {
		return fmt.Errorf("waiting for the joined etcd member: %w", err)
	}
	if st.Header.GetClusterId() != clusterID || st.Header.GetMemberId() != member.GetID() || st.IsLearner {
		return recoveryRequired(errors.New("local etcd status does not identify the expected voting member"))
	}
	var finalize func() error
	if plan.registered {
		finalize = func() error {
			progress.SetStep("finalize-kubelet")
			return s.runControlPlaneJoinPhases(bootstrap, plan.joinFinishPhases)
		}
	}
	return s.completeControlPlaneBootstrap(ctx, JoinPhase, "control plane joined", "join succeeded", finalize)
}

func recoveryRequired(err error) error {
	return nodeAgentOperationError{error: err, reason: etcdRecoveryRequired}
}

func findControlPlaneJoinMember(members []*etcdserverpb.Member, host, peerURL string) (*etcdserverpb.Member, error) {
	var match *etcdserverpb.Member
	for _, member := range members {
		samePeer := slices.Contains(member.GetPeerURLs(), peerURL)
		sameHost := member.GetName() == host
		if !samePeer && !sameHost {
			continue
		}
		if !samePeer || member.GetName() != "" && !sameHost || member.GetID() == 0 || match != nil {
			return member, recoveryRequired(errors.New("etcd member name and peer address conflict with the joining host"))
		}
		match = member
	}
	return match, nil
}

func etcdJoinInitialCluster(members []*etcdserverpb.Member, host, peerURL string) (string, error) {
	var peers []string
	for _, member := range members {
		name := member.GetName()
		if slices.Contains(member.GetPeerURLs(), peerURL) {
			name = host
		}
		if len(validation.IsDNS1123Subdomain(name)) != 0 || len(member.GetPeerURLs()) == 0 {
			return "", errors.New("existing etcd membership contains an unnamed or invalid peer")
		}
		for _, peer := range member.GetPeerURLs() {
			if err := validateJoinEtcdURL(peer); err != nil {
				return "", fmt.Errorf("invalid peer in etcd membership: %w", err)
			}
			peers = append(peers, name+"="+peer)
		}
	}
	slices.Sort(peers)
	return strings.Join(peers, ","), nil
}

func (s *NodeAgentServer) startJoiningControlPlane(bootstrap *pb.ControlPlaneBootstrap, initialCluster string, phases [][]string) error {
	artifacts, err := kubeadmconfig.RenderControlPlaneJoin(bootstrap, initialCluster)
	if err != nil {
		return fmt.Errorf("rendering etcd membership for join: %w", err)
	}
	if err := s.writeFilesToDisk([]*pb.File{{
		Path: controlPlaneBootstrapConfigPath, Mode: 0o600, Owner: bootstrapFileOwner, Content: artifacts.ConfigYAML,
	}}); err != nil {
		return fmt.Errorf("staging kubeadm join phases: %w", err)
	}
	if err := s.runControlPlaneJoinPhases(bootstrap, phases); err != nil {
		return err
	}
	if err := s.hardenKubeletFileModes(); err != nil {
		return fmt.Errorf("hardening kubelet file modes: %w", err)
	}
	return nil
}

func (s *NodeAgentServer) runControlPlaneJoinPhases(bootstrap *pb.ControlPlaneBootstrap, phases [][]string) error {
	for _, phase := range phases {
		if err := s.runControlPlaneJoinPhase(bootstrap, phase); err != nil {
			return err
		}
	}
	return nil
}

func (s *NodeAgentServer) runControlPlaneJoinPhase(bootstrap *pb.ControlPlaneBootstrap, phase []string) error {
	args := append([]string{kubeadmCmdInit, kubeadmCmdPhase}, phase...)
	args = append(args, kubeadmConfigFlag, s.resolveFilePath(controlPlaneBootstrapConfigPath))
	output, err := s.Runner.Run("kubeadm", args, nil)
	if err == nil {
		return nil
	}
	credentials := redact.New()
	credentials.AddSecret(bootstrap.GetApiEncryption().GetKey())
	return fmt.Errorf("joining control-plane host with phase %s: %s", strings.Join(phase, "/"), kubeadmFailureMessage(err, output, credentials))
}

func (s *NodeAgentServer) waitForJoiningEtcdMember(ctx context.Context, local etcdMemberClient, clusterID, memberID uint64, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		probe, cancel := s.etcdCallContext(ctx)
		st, err := local.Status(probe, etcdLocalEndpoint)
		cancel()
		if err == nil && st != nil && st.Header != nil {
			if st.Header.GetClusterId() != clusterID || st.Header.GetMemberId() != memberID {
				return recoveryRequired(errors.New("local etcd cluster or member ID conflicts with the existing membership"))
			}
			return nil
		}
		if err := sleepOrDone(ctx, s.etcdHealthPollIntervalOrDefault()); err != nil {
			return recoveryRequired(fmt.Errorf("could not verify local etcd member %x: %w", memberID, err))
		}
	}
}

func (s *NodeAgentServer) promoteJoiningEtcdLearner(ctx context.Context, client controlPlaneJoinEtcdClient, memberID uint64) error {
	ctx, cancel := context.WithTimeout(ctx, s.etcdHealthTimeoutOrDefault())
	defer cancel()
	for {
		attempt, cancel := s.etcdCallContext(ctx)
		_, err := client.MemberPromote(attempt, memberID)
		cancel()
		switch {
		case err == nil, errors.Is(err, rpctypes.ErrMemberNotLearner):
			return nil
		case errors.Is(err, rpctypes.ErrMemberNotFound):
			return recoveryRequired(fmt.Errorf("etcd learner %x disappeared before promotion: %w", memberID, err))
		case !errors.Is(err, rpctypes.ErrMemberLearnerNotReady):
			return fmt.Errorf("promoting etcd learner %x: %w", memberID, err)
		}
		if err := sleepOrDone(ctx, s.etcdHealthPollIntervalOrDefault()); err != nil {
			return fmt.Errorf("waiting for etcd learner %x to catch up: %w", memberID, err)
		}
	}
}
