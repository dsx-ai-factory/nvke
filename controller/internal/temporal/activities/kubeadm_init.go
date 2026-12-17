// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	nvkeproto "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/kubeadmconfig"
	"github.com/dsx-ai-factory/nvke/controller/internal/nodes"
)

type KubeadmInitInput struct {
	ClusterID     uuid.UUID
	InitialNodeID uuid.UUID

	// When true the agent skips its own CNI install and the InstallCNI activity
	// does it instead. See Activities.CNIInstallMode.
	InstallCNIAfterInit bool

	ClusterProvisioningConditionMessage string
}

func (a *Activities) KubeadmInit(ctx context.Context, input KubeadmInitInput) error {
	conditionUpdateWrapper := ActivityStatusConditionUpdateWrapper[struct{}]{
		Message:         input.ClusterProvisioningConditionMessage,
		UpdateCondition: a.clusterProvisioningConditionMessageUpdater(input.ClusterID),
		RenderError:     messageForTemporalError,
		ActivityBody: func() (struct{}, error) {
			return struct{}{}, a.kubeadmInit(ctx, input)
		},
	}

	_, err := conditionUpdateWrapper.Run(ctx)
	return err
}

func (a *Activities) kubeadmInit(ctx context.Context, input KubeadmInitInput) error {
	logger := activity.GetLogger(ctx)

	cluster, err := a.db.GetCluster(ctx, input.ClusterID)
	if err != nil {
		return fmt.Errorf("failed to get cluster: %w", err)
	}
	node, err := a.db.GetNode(ctx, input.InitialNodeID)
	if err != nil {
		return fmt.Errorf("failed to get initial control plane node: %w", err)
	}
	if node.ControlPlane {
		if err := a.UpdateNodeConditions(ctx, NodeConditionsUpdate{
			NodeID: node.ID, Conditions: NodeConditions{Provisioning: &ConditionUpdate{
				Status: db.ConditionStatusTrue, Message: "Control-plane initialization is in progress",
			}},
		}); err != nil {
			return err
		}
	}

	_, nodePool, err := nodes.GetNodeContext(ctx, a.db, node)
	if err != nil {
		return fmt.Errorf("failed to get node context for initial node: %w", err)
	}

	kubeadmContainerMode, err := a.kubeadmContainerMode(ctx, cluster, node)
	if err != nil {
		return err
	}

	status, err := a.nodeAgentClient.GetKubeadmStatus(ctx, node)
	if err != nil {
		return fmt.Errorf("failed to get kubeadm status: %w", err)
	}
	kubeadmPhase := strings.ToLower(status.GetKubeadmPhase())
	kubeadmStatus := strings.ToLower(status.GetKubeadmStatus())

	// A cluster with no CNI skips the agent's CNI install the same way InstallCNIAfterInit does.
	skipCNIInstall := input.InstallCNIAfterInit || cluster.CniPlugin == db.CNINone

	kubeadmInitAlreadyStarted := kubeadmPhase == kubeadmPhaseInit && (kubeadmStatus == kubeadmStatusReady || kubeadmStatus == kubeadmStatusPending)

	if kubeadmInitAlreadyStarted {
		logger.Info("node already initialized or initializing", "nodeID", node.ID, "nodeName", node.Name)
		if cluster.EtcdEncrypted {
			if _, err := a.requireKubeAPIEncryptionKey(ctx, cluster.ID); err != nil {
				return err
			}
		}
		return a.waitForKubeadmInitReady(ctx, node, skipCNIInstall)
	}

	// Use the cluster's API endpoint if set, otherwise fall back to the node IP
	controlPlaneEndpoint := cluster.APIEndpoint()
	if cluster.ControlPlaneConfig.LoadBalancer != nil && cluster.ControlPlaneConfig.LoadBalancer.Infrastructure != nil {
		if controlPlaneEndpoint, err = a.infrastructureEndpoint(ctx, cluster); err != nil {
			return err
		}
	}
	if controlPlaneEndpoint == "" {
		controlPlaneEndpoint = node.IP
	}

	initConfig := &kubeadmconfig.InitConfig{
		NodeIP:                node.IP,
		APIServerEndpoint:     controlPlaneEndpoint,
		NodeName:              node.Name,
		KubernetesVersion:     cluster.KubernetesVersion,
		PodSubnet:             cluster.PodCIDR,
		ServiceSubnet:         cluster.ServiceCIDR,
		EtcdQuotaBackendBytes: kubeadmconfig.EtcdQuotaBackendBytes,
		ImageRepository:       a.cfg.KubeadmImageRepository,
		SkipKubeProxy:         skipsKubeProxy(cluster.CniPlugin),
		EnableEncryption:      cluster.EtcdEncrypted,
		KubeadmContainerMode:  kubeadmContainerMode,
		SystemReservedMemory:  nodePool.SystemReservedMemory,
		KubeReservedMemory:    nodePool.KubeReservedMemory,
	}
	initConfig.ExtraArgs, err = a.controlPlaneExtraArgs(ctx, cluster, node)
	if err != nil {
		return err
	}
	if authn := a.clusterAuthentication(cluster); authn.Needed() {
		initConfig.AuthenticationConfig, err = kubeadmconfig.BuildClusterAuthenticationConfig(ctx, a.k8sClient, authn)
		if err != nil {
			return fmt.Errorf("failed to build OIDC authentication config: %w", err)
		}
	}

	artifacts, err := initConfig.Render()
	if err != nil {
		return fmt.Errorf("failed to render kubeadm init config: %w", err)
	}

	req := &nvkeproto.KubeadmInitRequest{
		InitConfig:           string(artifacts.ConfigYAML),
		ControlPlaneEndpoint: controlPlaneEndpoint,
		PodNetworkCidr:       cluster.PodCIDR,
		ServiceCidr:          cluster.ServiceCIDR,
		ApiEncryptionEnabled: cluster.EtcdEncrypted,
		ObjectsToEncrypt:     []string{"secrets"},
		Files:                toNodeAgentFiles(artifacts.Files),
	}
	if cluster.EtcdEncrypted {
		req.ApiEncryptionKey, err = a.ensureKubeAPIEncryptionKey(ctx, cluster.ID)
		if err != nil {
			return fmt.Errorf("failed to ensure kube-api encryption key: %w", err)
		}
		req.ApiEncryptionKeyName, err = a.bootstrapKubeAPIEncryptionKeyName(ctx, cluster.ID)
		if err != nil {
			return err
		}
	}
	// The deprecated CNI fields set below are still populated either way; the
	// agent just ignores them when this is true.
	req.NoCniInstall = skipCNIInstall

	if a.cfg.CNIImageRegistry != "" && cluster.CniPlugin != db.CNINone {
		req.CniConfig = map[string]string{cniRegistryHelmValue: a.cfg.CNIImageRegistry} //nolint:staticcheck // Deprecated in-init CNI path still consumes CniConfig for registry overrides.
	}

	// Use the cluster's configured CNI version (falling back to the plugin default when unset) so the
	// in-init CNI manifests match the CNI image package pinned in the node's user-data. See
	// db.EffectiveCNIVersion and getUserData's CNIImagePackage.
	cniVersion := db.EffectiveCNIVersion(cluster.CniPlugin, strings.TrimSpace(cluster.CniVersion))
	switch cluster.CniPlugin {
	case db.CNIOvnKubernetes:
		req.UseOvnK8SCni = true     //nolint:staticcheck // Deprecated agent in-init CNI path still consumes legacy fields.
		req.CniPluginName = "ovn"   //nolint:staticcheck // Legacy in-init CNI install still switches on this deprecated agent field.
		req.OvnVersion = cniVersion //nolint:staticcheck // Legacy in-init CNI install still consumes deprecated version fields.
	case db.CNICalico:
		req.CniPluginName = "calico"   //nolint:staticcheck // Legacy in-init CNI install still switches on this deprecated agent field.
		req.TigeraVersion = cniVersion //nolint:staticcheck // Legacy in-init CNI install still consumes deprecated version fields.
	case db.CNINone:
		// No CNI to install, so the deprecated CNI fields stay empty.
	default:
		return fmt.Errorf("unsupported CNI plugin: %s", cluster.CniPlugin)
	}

	if err := a.ensureKubeadmFiles(ctx, node, artifacts.Files); err != nil {
		return fmt.Errorf("failed to prepare kubeadm files on node %s: %w", node.Name, err)
	}

	if _, err := a.nodeAgentClient.ExecuteKubeadmInit(ctx, node, req); err != nil {
		return fmt.Errorf("failed to execute kubeadm init on node %s: %w", node.Name, err)
	}

	return a.waitForKubeadmInitReady(ctx, node, skipCNIInstall)
}

// skipsKubeProxy reports whether kubeadm leaves out the kube-proxy add-on: OVN-Kubernetes
// routes Services itself, and a cluster with no CNI leaves that to the user's CNI.
func skipsKubeProxy(plugin db.CniPlugin) bool {
	return plugin == db.CNIOvnKubernetes || plugin == db.CNINone
}

// controlPlaneExtraArgs returns the operator's control-plane arguments from the
// snapshot the init node is pinned to, or from the cluster's current snapshot
// when the node isn't pinned.
func (a *Activities) controlPlaneExtraArgs(ctx context.Context, cluster db.Cluster, node db.Node) (kubeadmconfig.ExtraArgs, error) {
	spec := cluster.ControlPlaneConfig.ControlPlaneConfigSpec
	if node.ControlPlaneConfigurationID != uuid.Nil {
		var err error
		if spec, err = a.controlPlaneConfigSnapshot(ctx, node); err != nil {
			return kubeadmconfig.ExtraArgs{}, err
		}
	}
	return extraArgsOf(spec), nil
}

// infrastructureEndpoint returns the host:port on the CAPI Cluster. It fails
// until the infrastructure provider reports one, and the activity retries.
func (a *Activities) infrastructureEndpoint(ctx context.Context, cluster db.Cluster) (string, error) {
	if a.k8sClient == nil {
		return "", fmt.Errorf("kubernetes client is not configured")
	}
	capiCluster := &clusterv1.Cluster{}
	key := ctrlclient.ObjectKey{Name: cluster.Name, Namespace: a.cfg.ManagementNamespaceOrDefault()}
	if err := a.k8sClient.Get(ctx, key, capiCluster); err != nil {
		return "", fmt.Errorf("getting CAPI cluster %s: %w", cluster.Name, err)
	}
	endpoint := capiCluster.Spec.ControlPlaneEndpoint
	if !endpoint.IsValid() {
		return "", fmt.Errorf("the infrastructure provider has not reported a control-plane endpoint for cluster %s yet", cluster.Name)
	}
	return net.JoinHostPort(endpoint.Host, strconv.Itoa(int(endpoint.Port))), nil
}

func (a *Activities) waitForKubeadmInitReady(ctx context.Context, node db.Node, skipCNIStatus bool) error {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		status, err := a.nodeAgentClient.GetKubeadmStatus(ctx, node)
		if err != nil {
			return fmt.Errorf("failed to get kubeadm status: %w", err)
		}
		kubeadmStatus := strings.ToLower(status.GetKubeadmStatus())
		kubeadmPhase := strings.ToLower(status.GetKubeadmPhase())
		cniStatus := strings.ToLower(status.GetCniInstallStatus())

		// The agent installed no CNI, so it has no CNI status to report. Ignore
		// any left behind by an earlier InstallCNI attempt.
		if skipCNIStatus {
			cniStatus = cniStatusReady
		}

		// Both are terminal. A retry re-enters kubeadmInitAlreadyStarted, which
		// short-circuits straight back to this poll loop and reads the same
		// status, so ExecuteKubeadmInit is never re-issued. With
		// MaximumAttempts: 0 on the caller that repeats until someone notices.
		if kubeadmStatus == kubeadmStatusError {
			return temporal.NewNonRetryableApplicationError(
				fmt.Sprintf("kubeadm init failed: %s", status.GetKubeadmCurrentMessage()),
				"KubeadmInitFailed", nil,
			)
		}

		if cniStatus == cniStatusError {
			return temporal.NewNonRetryableApplicationError(
				fmt.Sprintf("CNI install failed: %s", status.GetKubeadmCurrentMessage()),
				"CNIInstallFailed", nil,
			)
		}

		if kubeadmStatus == kubeadmStatusReady && kubeadmPhase == kubeadmPhaseInit && cniStatus == cniStatusReady {
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
