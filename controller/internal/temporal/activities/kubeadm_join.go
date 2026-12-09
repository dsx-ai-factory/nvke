// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/activity"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	nvkeproto "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/kubeadmconfig"
	"github.com/dsx-ai-factory/nvke/controller/internal/materialrelay"
	"github.com/dsx-ai-factory/nvke/controller/internal/nodes"
)

type cachedJoinStrings struct {
	controlPlaneJoin string
	workerJoin       string
	fetchedAt        time.Time
	mu               sync.Mutex
}

const (
	// joinCommandTimeout bounds each GetKubeadmJoinCommand call.
	joinCommandTimeout = 30 * time.Second
)

type cachedJoinCommand struct {
	joinString string
	fetchedAt  time.Time
	mu         sync.Mutex
}

var (
	// joinStringCache serializes and briefly reuses join-string refreshes per
	// cluster. The refresh RPC runs `kubeadm init phase upload-certs --upload-certs`,
	// which replaces the certificate key that encrypts the cluster's one
	// kubeadm-certs Secret, whichever control-plane node serves it. Keying the cache
	// by cluster means a refresh through one node cannot leave a superseded key
	// cached for another node, or for a new node that reuses a deleted node's IP.
	joinStringCache sync.Map //nolint:gochecknoglobals // Process-wide cache shared by activity workers.

	// joinCommandCache briefly reuses a relay cluster's token-only join
	// command, per cluster. Each GetKubeadmJoinCommand call creates a
	// bootstrap token that lives for a day, so without the cache a burst of
	// joins, or a join that keeps retrying, would leave one token per attempt in
	// the cluster.
	joinCommandCache sync.Map //nolint:gochecknoglobals // Process-wide cache shared by activity workers.
)

type KubeadmJoinInput struct {
	NodeID uuid.UUID

	NodeProvisioningConditionMessage string
}

type KubeadmJoinResult struct {
	NodeName      string
	NodeIP        string
	IsInitialNode bool
}

func (a *Activities) KubeadmJoin(ctx context.Context, input KubeadmJoinInput) (KubeadmJoinResult, error) {
	node, err := a.db.GetNode(ctx, input.NodeID)
	if err != nil {
		return KubeadmJoinResult{}, fmt.Errorf("failed to get node: %w", err)
	}
	if node.Conditions.Joined.Status == db.ConditionStatusTrue {
		// Already joined
		return KubeadmJoinResult{
			NodeName:      node.Name,
			NodeIP:        node.IP,
			IsInitialNode: true,
		}, nil
	}

	conditionUpdateWrapper := ActivityStatusConditionUpdateWrapper[KubeadmJoinResult]{
		Message:         input.NodeProvisioningConditionMessage,
		UpdateCondition: a.nodeProvisioningConditionMessageUpdater(input.NodeID),
		RenderError:     messageForTemporalError,
		ActivityBody: func() (KubeadmJoinResult, error) {
			return a.kubeadmJoin(ctx, node)
		},
	}

	return conditionUpdateWrapper.Run(ctx)
}

func (a *Activities) kubeadmJoin(ctx context.Context, node db.Node) (KubeadmJoinResult, error) {
	// Admission is mandatory even when older activity inputs omitted the
	// optional progress message and bypassed the status wrapper.
	if node.ControlPlane {
		if err := a.UpdateNodeConditions(ctx, NodeConditionsUpdate{
			NodeID: node.ID, Conditions: NodeConditions{Provisioning: &ConditionUpdate{
				Status: db.ConditionStatusTrue, Message: "Control-plane join is in progress",
			}},
		}); err != nil {
			return KubeadmJoinResult{}, err
		}
	}
	cluster, err := a.db.GetCluster(ctx, node.ClusterID)
	if err != nil {
		return KubeadmJoinResult{}, fmt.Errorf("failed to get cluster: %w", err)
	}
	sources, err := a.joinSources(ctx, node)
	if err != nil {
		return KubeadmJoinResult{}, err
	}

	joinString, err := a.kubeadmJoinString(ctx, cluster, sources, node)
	if err != nil {
		return KubeadmJoinResult{}, err
	}

	_, nodePool, err := nodes.GetNodeContext(ctx, a.db, node)
	if err != nil {
		return KubeadmJoinResult{}, fmt.Errorf("failed to get node pool for node: %w", err)
	}

	joinConfig, err := kubeadmconfig.NewJoinConfigFromString(node.IP, node.Name, joinString, node.ControlPlane, materialrelay.UsesRelay(cluster))
	if err != nil {
		return KubeadmJoinResult{}, fmt.Errorf("failed to create kubeadm join config: %w", err)
	}

	joinConfig.KubeadmContainerMode, err = a.kubeadmContainerMode(ctx, cluster, node)
	if err != nil {
		return KubeadmJoinResult{}, err
	}
	joinConfig.KubernetesVersion = cluster.KubernetesVersion
	joinConfig.SystemReservedMemory = nodePool.SystemReservedMemory
	joinConfig.KubeReservedMemory = nodePool.KubeReservedMemory

	if authn := a.clusterAuthentication(cluster); node.ControlPlane && authn.Needed() {
		joinConfig.AuthenticationConfig, err = kubeadmconfig.BuildClusterAuthenticationConfig(ctx, a.k8sClient, authn)
		if err != nil {
			return KubeadmJoinResult{}, fmt.Errorf("failed to build OIDC authentication config: %w", err)
		}
	}

	artifacts, err := joinConfig.Render()
	if err != nil {
		return KubeadmJoinResult{}, fmt.Errorf("failed to render kubeadm join config: %w", err)
	}

	req := &nvkeproto.KubeadmJoinRequest{
		JoinConfig:        string(artifacts.ConfigYAML),
		KubeadmJoinString: joinString,
		Files:             toNodeAgentFiles(artifacts.Files),
	}

	if node.ControlPlane && cluster.EtcdEncrypted {
		req.ApiEncryptionKey, err = a.requireKubeAPIEncryptionKey(ctx, cluster.ID)
		if err != nil {
			return KubeadmJoinResult{}, err
		}
		req.ApiEncryptionKeyName, err = a.bootstrapKubeAPIEncryptionKeyName(ctx, cluster.ID)
		if err != nil {
			return KubeadmJoinResult{}, err
		}
	}

	if node.ControlPlane {
		if err := a.validateEtcdQuota(ctx, cluster); err != nil {
			return KubeadmJoinResult{}, err
		}
	}
	if err := a.ensureKubeadmFiles(ctx, node, artifacts.Files); err != nil {
		return KubeadmJoinResult{}, fmt.Errorf("failed to prepare kubeadm files on node %s: %w", node.Name, err)
	}

	// ExecuteKubeadmJoin only starts the join; the agent runs kubeadm join in a
	// goroutine and reports progress via GetKubeadmStatus, which we poll below.
	// This is load-bearing for retries: if this activity times out or the
	// workflow retries while the agent is still joining, the re-fired
	// ExecuteKubeadmJoin returns an "already joining/joined" status that the
	// client intentionally does not surface as an error (see NodeAgentClient),
	// so we fall through to polling the in-flight join instead of starting a
	// second, overlapping kubeadm join.
	if _, err := a.nodeAgentClient.ExecuteKubeadmJoin(ctx, node, req); err != nil {
		return KubeadmJoinResult{}, fmt.Errorf("failed to execute kubeadm join on node %s: %w", node.Name, err)
	}

	if err := a.waitForKubeadmJoinReady(ctx, node); err != nil {
		return KubeadmJoinResult{}, fmt.Errorf("failed waiting for kubeadm join on node %s: %w", node.Name, err)
	}

	return KubeadmJoinResult{
		NodeName: node.Name,
		NodeIP:   node.IP,
	}, nil
}

func (a *Activities) waitForKubeadmJoinReady(ctx context.Context, node db.Node) error {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		status, err := a.nodeAgentClient.GetKubeadmStatus(ctx, node)
		if err != nil {
			return fmt.Errorf("failed to get kubeadm status: %w", err)
		}
		kubeadmStatus := strings.ToLower(status.GetKubeadmStatus())
		kubeadmPhase := strings.ToLower(status.GetKubeadmPhase())

		if kubeadmStatus == kubeadmStatusError {
			return fmt.Errorf("kubeadm join failed: %s", status.GetKubeadmCurrentMessage())
		}

		if kubeadmStatus == kubeadmStatusReady && kubeadmPhase == kubeadmPhaseJoin {
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// joinSources returns the control-plane nodes that node can take its join
// command from, in the order nodes.JoinSourceCandidates sets.
func (a *Activities) joinSources(ctx context.Context, node db.Node) ([]db.Node, error) {
	controlPlane := true
	cpNodes, err := a.db.ListNodes(ctx, db.NodeFilters{
		ClusterID:    &node.ClusterID,
		ControlPlane: &controlPlane,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list control-plane nodes: %w", err)
	}
	sources := nodes.JoinSourceCandidates(cpNodes, node.ID)
	if len(sources) == 0 {
		return nil, fmt.Errorf("no joined control-plane node found for cluster %s", node.ClusterID)
	}
	return sources, nil
}

func (a *Activities) validateEtcdQuota(ctx context.Context, cluster db.Cluster) error {
	controlPlane := true
	cpNodes, err := a.db.ListNodes(ctx, db.NodeFilters{
		ClusterID:    &cluster.ID,
		ControlPlane: &controlPlane,
	})
	if err != nil {
		return fmt.Errorf("failed to list control-plane nodes: %w", err)
	}

	var joinedCPNodes []db.Node
	for _, node := range cpNodes {
		if nodes.IsJoinedWithAddress(node) {
			joinedCPNodes = append(joinedCPNodes, node)
		}
	}
	if len(joinedCPNodes) == 0 {
		return fmt.Errorf("no joined control-plane nodes found for etcd quota validation")
	}

	tenantClient, err := a.tenantClientForCluster(ctx, cluster)
	if err != nil {
		return err
	}

	for _, node := range joinedCPNodes {
		quota, err := extractEtcdQuotaFromNode(ctx, tenantClient, node.Name)
		if err != nil {
			return err
		}
		if err := validateEtcdQuotaValue(node.Name, quota); err != nil {
			return fmt.Errorf("%w. All etcd members must have the same quota value", err)
		}
	}

	quota, err := kubeadmconfig.EtcdQuotaInClusterConfiguration(ctx, tenantClient)
	if err != nil {
		return fmt.Errorf("failed to extract quota from kubeadm-config: %w", err)
	}
	if err := validateEtcdQuotaValue(joinedCPNodes[0].Name, quota); err != nil {
		return fmt.Errorf("%w. Kubeadm-config must have the same quota value", err)
	}

	return nil
}

func extractEtcdQuotaFromNode(ctx context.Context, tenantClient client.Client, nodeName string) (string, error) {
	var pod corev1.Pod
	if err := tenantClient.Get(ctx, client.ObjectKey{Namespace: "kube-system", Name: "etcd-" + nodeName}, &pod); err != nil {
		return "", fmt.Errorf("failed to get etcd mirror Pod for node %s: %w", nodeName, err)
	}

	quota, err := etcdQuotaFromPod(pod)
	if err != nil {
		return "", fmt.Errorf("failed to extract etcd quota from node %s: %w", nodeName, err)
	}
	return quota, nil
}

func etcdQuotaFromPod(pod corev1.Pod) (string, error) {
	for _, container := range pod.Spec.Containers {
		if container.Name != "etcd" {
			continue
		}
		args := make([]string, 0, len(container.Command)+len(container.Args))
		args = append(args, container.Command...)
		args = append(args, container.Args...)
		for i, arg := range args {
			if quota, ok := strings.CutPrefix(arg, "--quota-backend-bytes="); ok && quota != "" {
				return quota, nil
			}
			if arg == "--quota-backend-bytes" && i+1 < len(args) && args[i+1] != "" {
				return args[i+1], nil
			}
		}
		return "", fmt.Errorf("quota-backend-bytes not found in etcd container command")
	}
	return "", fmt.Errorf("etcd container not found")
}

func validateEtcdQuotaValue(nodeName, quota string) error {
	if quota != kubeadmconfig.EtcdQuotaBackendBytes {
		return fmt.Errorf("quota-backend-bytes mismatch on node %s: expected %s, got %s",
			nodeName, kubeadmconfig.EtcdQuotaBackendBytes, quota)
	}
	return nil
}

// kubeadmJoinString returns the command that joins node, from one of sources.
// On a relay cluster every join, worker or control-plane, takes the token-only
// command from GetKubeadmJoinCommand, which uploads no certificates; a
// control-plane node already holds the shared material from
// DeliverSharedMaterial. Otherwise the legacy join strings from the first
// source carry the certificate key.
func (a *Activities) kubeadmJoinString(ctx context.Context, cluster db.Cluster, sources []db.Node, node db.Node) (string, error) {
	var joinString string
	if materialrelay.UsesRelay(cluster) {
		var err error
		joinString, err = a.getKubeadmJoinCommand(ctx, cluster.ID, sources)
		if err != nil {
			return "", err
		}
	} else {
		joinStrings, err := a.getKubeadmJoinStrings(ctx, sources[0])
		if err != nil {
			return "", err
		}
		joinString = joinStrings.GetWorkerJoinString()
		if node.ControlPlane {
			joinString = joinStrings.GetControlplaneJoinString()
		}
	}
	if joinString == "" {
		return "", fmt.Errorf("agent returned empty kubeadm join string")
	}
	return joinString, nil
}

func (a *Activities) getKubeadmJoinStrings(ctx context.Context, cpNode db.Node) (*nvkeproto.KubeadmJoinStringResponse, error) {
	entry, _ := joinStringCache.LoadOrStore(cpNode.ClusterID, &cachedJoinStrings{})
	cached, ok := entry.(*cachedJoinStrings)
	if !ok {
		return nil, fmt.Errorf("join string cache contained unexpected type %T", entry)
	}

	cached.mu.Lock()
	defer cached.mu.Unlock()

	if cached.controlPlaneJoin != "" && cached.workerJoin != "" && time.Since(cached.fetchedAt) < joinStringCacheTTL {
		return &nvkeproto.KubeadmJoinStringResponse{
			ControlplaneJoinString: cached.controlPlaneJoin,
			WorkerJoinString:       cached.workerJoin,
		}, nil
	}

	resp, err := a.nodeAgentClient.UpdateAndFetchKubeAdmJoinStrings(ctx, cpNode, &nvkeproto.KubeadmJoinStringRequest{})
	if err != nil {
		return nil, err
	}
	if resp.GetControlplaneJoinString() == "" || resp.GetWorkerJoinString() == "" {
		return nil, fmt.Errorf("missing join strings from agent response")
	}

	cached.controlPlaneJoin = stripJoinString(resp.GetControlplaneJoinString())
	cached.workerJoin = stripJoinString(resp.GetWorkerJoinString())
	cached.fetchedAt = time.Now()

	return &nvkeproto.KubeadmJoinStringResponse{
		ControlplaneJoinString: cached.controlPlaneJoin,
		WorkerJoinString:       cached.workerJoin,
	}, nil
}

// getKubeadmJoinCommand returns the token-only join command of the
// cluster, from joinCommandCache while it is fresh. Otherwise it asks each
// source in turn, and moves to the next while one is unreachable, times out or
// runs an agent without the relay.
func (a *Activities) getKubeadmJoinCommand(ctx context.Context, clusterID uuid.UUID, sources []db.Node) (string, error) {
	entry, _ := joinCommandCache.LoadOrStore(clusterID, &cachedJoinCommand{})
	cached, ok := entry.(*cachedJoinCommand)
	if !ok {
		return "", fmt.Errorf("join command cache contained unexpected type %T", entry)
	}

	cached.mu.Lock()
	defer cached.mu.Unlock()

	if cached.joinString != "" && time.Since(cached.fetchedAt) < joinStringCacheTTL {
		return cached.joinString, nil
	}

	var resp *nvkeproto.GetKubeadmJoinCommandResponse
	var err error
	for _, source := range sources {
		resp, err = a.joinCommandFrom(ctx, source)
		if err == nil {
			break
		}
		code := status.Code(err)
		if ctx.Err() != nil || (code != codes.Unavailable && code != codes.DeadlineExceeded && code != codes.Unimplemented) {
			break
		}
		activity.GetLogger(ctx).Warn("join command source failed; trying the next source", "source", source.Name, "error", err)
	}
	if err != nil {
		return "", err
	}
	joinString := stripJoinString(resp.GetJoinCommand())
	if joinString != "" {
		cached.joinString = joinString
		cached.fetchedAt = time.Now()
	}
	return joinString, nil
}

// joinCommandFrom bounds one GetKubeadmJoinCommand call, so a source
// that hangs leaves time for the next. The client's error names the source.
func (a *Activities) joinCommandFrom(ctx context.Context, source db.Node) (*nvkeproto.GetKubeadmJoinCommandResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, joinCommandTimeout)
	defer cancel()
	return a.nodeAgentClient.GetKubeadmJoinCommand(ctx, source)
}

func stripJoinString(s string) string {
	s = strings.ReplaceAll(s, "\n", "")
	s = strings.ReplaceAll(s, "\t", "")
	s = strings.ReplaceAll(s, "\\", "")
	return s
}
