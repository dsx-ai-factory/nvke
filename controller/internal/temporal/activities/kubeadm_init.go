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

// kubeadmControlPlaneEndpoint returns the address that kubeadm init records as
// the cluster's controlPlaneEndpoint, and the names that NVKE adds to the API
// server certificate for it. An External or Infrastructure endpoint, which NVKE
// does not manage, gives host:port and its host as the one certificate name.
// Without one the address is the kube-vip VIP, then the IP of the initializing
// node, and NVKE adds no name. Only such an endpoint and a VIP outlive that
// node, see db.Cluster.HasStableControlPlaneEndpoint.
//
// A type that this controller does not know is an error. The address goes into
// each certificate and each kubeconfig of the cluster, so a guess must not
// reach kubeadm.
func kubeadmControlPlaneEndpoint(cluster db.Cluster, nodeIP string) (string, []string, error) {
	switch cluster.ControlPlaneEndpointType {
	case db.ControlPlaneEndpointTypeExternal, db.ControlPlaneEndpointTypeInfrastructure:
		host, port := cluster.ControlPlaneEndpointHost, cluster.ControlPlaneEndpointPort
		if host == "" || port < 1 || port > 65535 {
			return "", nil, fmt.Errorf("cluster %s has a control-plane endpoint of the type %s with host %q and port %d",
				cluster.Name, cluster.ControlPlaneEndpointType, host, port)
		}
		return net.JoinHostPort(host, strconv.Itoa(port)), []string{host}, nil
	case "":
		if vip := strings.TrimSpace(cluster.ControlPlaneVIP); vip != "" {
			return vip, nil, nil
		}
		return nodeIP, nil, nil
	default:
		return "", nil, fmt.Errorf("cluster %s has the control-plane endpoint type %q, which this controller does not support", cluster.Name, cluster.ControlPlaneEndpointType)
	}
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

	if cluster.ControlPlaneEndpointType == db.ControlPlaneEndpointTypeInfrastructure {
		if cluster, err = a.resolveInfrastructureEndpoint(ctx, cluster); err != nil {
			return err
		}
	}
	controlPlaneEndpoint, apiServerCertSANs, err := kubeadmControlPlaneEndpoint(cluster, node.IP)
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
		APIServerCertSANs:     apiServerCertSANs,
		LoadBalancedEndpoint:  cluster.IsLoadBalancedEndpoint(),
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
	return kubeadmconfig.ExtraArgs{
		APIServer:         spec.APIServerExtraArgs,
		ControllerManager: spec.ControllerManagerExtraArgs,
		Scheduler:         spec.SchedulerExtraArgs,
	}, nil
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

// resolveInfrastructureEndpoint stores and returns the endpoint on the CAPI
// Cluster. It fails until one is reported, and the activity retry waits.
func (a *Activities) resolveInfrastructureEndpoint(ctx context.Context, cluster db.Cluster) (db.Cluster, error) {
	if cluster.ControlPlaneEndpointHost != "" {
		return cluster, nil
	}
	if a.k8sClient == nil {
		return cluster, fmt.Errorf("kubernetes client is not configured")
	}
	capiCluster := &clusterv1.Cluster{}
	key := ctrlclient.ObjectKey{Name: cluster.Name, Namespace: a.cfg.ManagementNamespaceOrDefault()}
	if err := a.k8sClient.Get(ctx, key, capiCluster); err != nil {
		return cluster, fmt.Errorf("getting CAPI cluster %s: %w", cluster.Name, err)
	}
	endpoint := capiCluster.Spec.ControlPlaneEndpoint
	if !endpoint.IsValid() {
		return cluster, fmt.Errorf("the infrastructure provider has not reported a control-plane endpoint for cluster %s yet", cluster.Name)
	}
	port := int(endpoint.Port)
	if err := a.db.SetClusterControlPlaneEndpoint(ctx, cluster.ID, endpoint.Host, port); err != nil {
		return cluster, err
	}
	cluster.ControlPlaneEndpointHost = endpoint.Host
	cluster.ControlPlaneEndpointPort = port
	return cluster, nil
}
