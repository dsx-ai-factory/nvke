// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	nvkeproto "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/kubeadmconfig"
	"github.com/dsx-ai-factory/nvke/controller/internal/nodes"
)

const (
	bootstrapPollInterval = 5 * time.Second
	bootstrapRPCTimeout   = 30 * time.Second
	controlPlaneAPIPort   = "6443"
	controlPlaneEtcdPort  = "2379"
)

// ControlPlaneBootstrapInput identifies an isolated bootstrap attempt. The
// workflow keeps OperationID stable across activity retries and polls.
type ControlPlaneBootstrapInput struct {
	ClusterID   uuid.UUID
	NodeID      uuid.UUID
	OperationID string
}

// ControlPlaneBootstrapResult carries the member ID to the workflow without credentials.
type ControlPlaneBootstrapResult struct {
	EtcdMemberID string
}

// InitControlPlane starts or polls initialization of a seed with sealed shared material.
// The activity loads sensitive settings directly from the management cluster.
func (a *Activities) InitControlPlane(ctx context.Context, input ControlPlaneBootstrapInput) (ControlPlaneBootstrapResult, error) {
	cluster, node, err := a.controlPlaneBootstrapNode(ctx, input)
	if err != nil {
		return ControlPlaneBootstrapResult{}, err
	}
	if err := a.checkSharedMaterialRelaySupport(ctx, node); err != nil {
		return ControlPlaneBootstrapResult{}, err
	}
	bootstrap, err := a.controlPlaneBootstrapRequest(ctx, cluster, node, node.IP, a.ensureKubeAPIEncryptionKey)
	if err != nil {
		return ControlPlaneBootstrapResult{}, err
	}
	request := &nvkeproto.InitControlPlaneRequest{OperationId: input.OperationID, Bootstrap: bootstrap}
	return pollControlPlaneBootstrap(ctx, input.OperationID, bootstrapPollInterval,
		func(callCtx context.Context) (*nvkeproto.InitControlPlaneResponse, error) {
			return a.nodeAgentClient.InitControlPlane(callCtx, node, request)
		})
}

// JoinControlPlane starts or polls a control-plane join after CP-48 delivers
// the cluster's shared PKI. Peer addresses come from joined nodes in this cluster.
func (a *Activities) JoinControlPlane(ctx context.Context, input ControlPlaneBootstrapInput) (ControlPlaneBootstrapResult, error) {
	cluster, node, err := a.controlPlaneBootstrapNode(ctx, input)
	if err != nil {
		return ControlPlaneBootstrapResult{}, err
	}
	controlPlane := true
	peers, err := a.db.ListNodes(ctx, db.NodeFilters{ClusterID: &cluster.ID, ControlPlane: &controlPlane})
	if err != nil {
		return ControlPlaneBootstrapResult{}, fmt.Errorf("listing control-plane peers: %w", err)
	}
	endpoints, firstPeer := controlPlaneBootstrapPeers(peers, node)
	if len(endpoints) == 0 {
		return ControlPlaneBootstrapResult{}, errors.New("no joined control-plane peer has a usable etcd address")
	}
	bootstrap, err := a.controlPlaneBootstrapRequest(ctx, cluster, node, firstPeer.IP, a.requireKubeAPIEncryptionKey)
	if err != nil {
		return ControlPlaneBootstrapResult{}, err
	}
	request := &nvkeproto.JoinControlPlaneRequest{
		OperationId: input.OperationID, Bootstrap: bootstrap, ExistingEtcdEndpoints: endpoints,
	}
	return pollControlPlaneBootstrap(ctx, input.OperationID, bootstrapPollInterval,
		func(callCtx context.Context) (*nvkeproto.JoinControlPlaneResponse, error) {
			return a.nodeAgentClient.JoinControlPlane(callCtx, node, request)
		})
}

func (a *Activities) controlPlaneBootstrapNode(ctx context.Context, input ControlPlaneBootstrapInput) (db.Cluster, db.Node, error) {
	if input.NodeID == uuid.Nil || input.ClusterID == uuid.Nil || strings.TrimSpace(input.OperationID) != input.OperationID || input.OperationID == "" {
		return db.Cluster{}, db.Node{}, temporal.NewNonRetryableApplicationError(
			"cluster ID, node ID and operation ID are required for bootstrap", "InvalidControlPlaneBootstrapInput", nil,
		)
	}
	node, err := a.GetNode(ctx, input.NodeID)
	if err != nil {
		return db.Cluster{}, db.Node{}, err
	}
	if !node.ControlPlane || node.ClusterID != input.ClusterID || nodes.IsDeleteInFlight(node) {
		return db.Cluster{}, db.Node{}, temporal.NewNonRetryableApplicationError(
			"bootstrap target must be a control-plane node in the requested cluster without a delete in flight",
			"InvalidControlPlaneBootstrapTarget", nil,
		)
	}
	cluster, err := a.GetCluster(ctx, input.ClusterID)
	if err != nil {
		return db.Cluster{}, db.Node{}, err
	}
	if err := requireSealedControlPlaneBootstrap(cluster); err != nil {
		return db.Cluster{}, db.Node{}, err
	}
	return cluster, node, nil
}

func (a *Activities) controlPlaneBootstrapRequest(
	ctx context.Context,
	cluster db.Cluster,
	node db.Node,
	defaultEndpoint string,
	loadKey func(context.Context, uuid.UUID) (string, error),
) (*nvkeproto.ControlPlaneBootstrap, error) {
	_, pool, err := nodes.GetNodeContext(ctx, a.db, node)
	if err != nil {
		return nil, fmt.Errorf("loading control-plane node configuration: %w", err)
	}
	container, err := a.kubeadmContainerMode(ctx, cluster, node)
	if err != nil {
		return nil, err
	}
	environment := nvkeproto.ControlPlaneHostEnvironment_CONTROL_PLANE_HOST_ENVIRONMENT_NATIVE
	if container {
		environment = nvkeproto.ControlPlaneHostEnvironment_CONTROL_PLANE_HOST_ENVIRONMENT_CONTAINER
	}
	extraArgs, err := a.controlPlaneExtraArgs(ctx, cluster, node)
	if err != nil {
		return nil, err
	}
	mode := nvkeproto.ControlPlaneBootstrapMode_CONTROL_PLANE_BOOTSTRAP_MODE_REGISTERED
	if cluster.IsolatedControlPlaneBootstrap {
		mode = nvkeproto.ControlPlaneBootstrapMode_CONTROL_PLANE_BOOTSTRAP_MODE_ISOLATED
	}
	bootstrap := &nvkeproto.ControlPlaneBootstrap{
		Cluster: &nvkeproto.ControlPlaneCluster{
			ClusterId:         cluster.ID.String(),
			KubernetesVersion: cluster.KubernetesVersion,
			Mode:              mode,
			ApiEndpoint:       controlPlaneBootstrapAPIEndpoint(cluster.APIEndpoint(), defaultEndpoint),
			PodNetworkCidr:    cluster.PodCIDR,
			ServiceCidr:       cluster.ServiceCIDR,
			ImageRepository:   a.cfg.KubeadmImageRepository,
			SkipKubeProxy:     skipsKubeProxy(cluster.CniPlugin),
			ComponentArguments: &nvkeproto.ControlPlaneComponentArguments{
				ApiServer: extraArgs.APIServer, ControllerManager: extraArgs.ControllerManager, Scheduler: extraArgs.Scheduler,
			},
		},
		Host: &nvkeproto.ControlPlaneHost{
			Name: node.Name, AdvertiseAddress: node.IP,
			SystemReservedMemory: pool.SystemReservedMemory, KubeReservedMemory: pool.KubeReservedMemory, Environment: environment,
		},
	}
	if authn := a.clusterAuthentication(cluster); authn.Needed() {
		authConfig, err := kubeadmconfig.BuildClusterAuthenticationConfig(ctx, a.k8sClient, authn)
		if err != nil {
			return nil, fmt.Errorf("building control-plane authentication configuration: %w", err)
		}
		if authConfig != nil {
			bootstrap.Cluster.AuthenticationConfigurationJson, err = json.Marshal(authConfig)
			if err != nil {
				return nil, fmt.Errorf("encoding control-plane authentication configuration: %w", err)
			}
		}
	}
	if cluster.EtcdEncrypted {
		key, err := loadKey(ctx, cluster.ID)
		if err != nil {
			return nil, fmt.Errorf("loading bootstrap encryption key: %w", err)
		}
		name, err := a.bootstrapKubeAPIEncryptionKeyName(ctx, cluster.ID)
		if err != nil {
			return nil, err
		}
		bootstrap.ApiEncryption = &nvkeproto.ControlPlaneAPIEncryption{Key: key, KeyName: name, Resources: []string{"secrets"}}
	}
	return bootstrap, nil
}

func controlPlaneBootstrapAPIEndpoint(endpoint, fallback string) string {
	if endpoint == "" {
		endpoint = fallback
	}
	if _, _, err := net.SplitHostPort(endpoint); err == nil {
		return endpoint
	}
	return net.JoinHostPort(strings.Trim(endpoint, "[]"), controlPlaneAPIPort)
}

func controlPlaneBootstrapPeers(peers []db.Node, joiner db.Node) ([]string, db.Node) {
	var endpoints []string
	var firstPeer db.Node
	for _, peer := range peers {
		if peer.ID == joiner.ID || peer.ClusterID != joiner.ClusterID || !peer.ControlPlane ||
			peer.Conditions.Joined.Status != db.ConditionStatusTrue || nodes.IsDeleteInFlight(peer) {
			continue
		}
		address, err := netip.ParseAddr(peer.IP)
		if err != nil || address.IsUnspecified() || address.Zone() != "" {
			continue
		}
		endpoints = append(endpoints, "https://"+net.JoinHostPort(address.String(), controlPlaneEtcdPort))
		joinedAt, firstJoinedAt := peer.Conditions.Joined.LastTransitionTime, firstPeer.Conditions.Joined.LastTransitionTime
		if firstPeer.ID == uuid.Nil || joinedAt.Before(firstJoinedAt) ||
			(joinedAt.Equal(firstJoinedAt) && peer.ID.String() < firstPeer.ID.String()) {
			firstPeer = peer
		}
	}
	slices.Sort(endpoints)
	return slices.Compact(endpoints), firstPeer
}

type controlPlaneBootstrapRPCResponse interface {
	GetOperation() *nvkeproto.NodeAgentOperationStatus
	GetEtcdMemberId() string
	GetFailureReason() nvkeproto.ControlPlaneBootstrapFailureReason
}

func pollControlPlaneBootstrap[T controlPlaneBootstrapRPCResponse](
	ctx context.Context, operationID string, interval time.Duration, call func(context.Context) (T, error),
) (ControlPlaneBootstrapResult, error) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ControlPlaneBootstrapResult{}, ctx.Err()
		case <-timer.C:
		}
		activity.RecordHeartbeat(ctx)
		callCtx, cancel := context.WithTimeout(ctx, bootstrapRPCTimeout)
		response, err := call(callCtx)
		cancel()
		if err != nil {
			return ControlPlaneBootstrapResult{}, controlPlaneBootstrapRPCError(err)
		}

		result, running, err := controlPlaneBootstrapOutcome(operationID, response)
		if err != nil || !running {
			return result, err
		}
		timer.Reset(interval)
	}
}

func controlPlaneBootstrapOutcome(operationID string, response controlPlaneBootstrapRPCResponse) (ControlPlaneBootstrapResult, bool, error) {
	op := response.GetOperation()
	if op.GetOperationId() != operationID {
		return ControlPlaneBootstrapResult{}, false, temporal.NewNonRetryableApplicationError(
			"node agent returned an unexpected bootstrap operation ID", "InvalidControlPlaneBootstrapResponse", nil,
		)
	}

	var result ControlPlaneBootstrapResult
	if id := response.GetEtcdMemberId(); id != "" {
		memberID, err := strconv.ParseUint(id, 16, 64)
		if err != nil || memberID == 0 {
			return result, false, temporal.NewNonRetryableApplicationError(
				"node agent returned an invalid etcd member ID", "InvalidControlPlaneBootstrapResponse", nil,
			)
		}
		result.EtcdMemberID = strconv.FormatUint(memberID, 16)
	}

	switch op.GetPhase() {
	case nvkeproto.NodeAgentOperationPhase_NODE_AGENT_OPERATION_PHASE_RUNNING:
		return result, true, nil
	case nvkeproto.NodeAgentOperationPhase_NODE_AGENT_OPERATION_PHASE_SUCCEEDED:
		if result.EtcdMemberID != "" {
			return result, false, nil
		}
		return result, false, temporal.NewNonRetryableApplicationError(
			"successful control-plane bootstrap returned no etcd member ID", "InvalidControlPlaneBootstrapResponse", nil,
		)
	case nvkeproto.NodeAgentOperationPhase_NODE_AGENT_OPERATION_PHASE_FAILED:
		return result, false, controlPlaneBootstrapFailure(response.GetFailureReason(), result)
	case nvkeproto.NodeAgentOperationPhase_NODE_AGENT_OPERATION_PHASE_UNSPECIFIED:
	}
	return result, false, temporal.NewNonRetryableApplicationError(
		"node agent returned an invalid control-plane bootstrap phase", "InvalidControlPlaneBootstrapResponse", nil,
	)
}

func controlPlaneBootstrapFailure(reason nvkeproto.ControlPlaneBootstrapFailureReason, result ControlPlaneBootstrapResult) error {
	// Temporal stores activity errors. Use the typed reason and member ID,
	// without copying the agent's command output into workflow history.
	switch reason {
	case nvkeproto.ControlPlaneBootstrapFailureReason_CONTROL_PLANE_BOOTSTRAP_FAILURE_REASON_INTERRUPTED:
		return temporal.NewNonRetryableApplicationError(
			"control-plane bootstrap was interrupted on the agent", "ControlPlaneBootstrapInterrupted", nil, result,
		)
	case nvkeproto.ControlPlaneBootstrapFailureReason_CONTROL_PLANE_BOOTSTRAP_FAILURE_REASON_ETCD_RECOVERY_REQUIRED:
		return temporal.NewNonRetryableApplicationError(
			"etcd membership requires recovery before the node can join", "ControlPlaneEtcdRecoveryRequired", nil, result,
		)
	case nvkeproto.ControlPlaneBootstrapFailureReason_CONTROL_PLANE_BOOTSTRAP_FAILURE_REASON_UNSPECIFIED,
		nvkeproto.ControlPlaneBootstrapFailureReason_CONTROL_PLANE_BOOTSTRAP_FAILURE_REASON_EXECUTION_FAILED:
	}
	return temporal.NewNonRetryableApplicationError(
		"control-plane bootstrap failed on the node agent", "ControlPlaneBootstrapFailed", nil, result,
	)
}

func controlPlaneBootstrapRPCError(err error) error {
	code := status.Code(err)
	message := fmt.Sprintf("node agent bootstrap RPC failed with %s", code)
	switch code { //nolint:exhaustive // Other codes can be retried with the same operation ID.
	case codes.Unimplemented, codes.InvalidArgument, codes.FailedPrecondition, codes.PermissionDenied:
		return temporal.NewNonRetryableApplicationError(message, "ControlPlaneBootstrapRejected", nil)
	default:
		return errors.New(message)
	}
}
