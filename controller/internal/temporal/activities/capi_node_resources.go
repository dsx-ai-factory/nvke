// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/internal/clients"
	"github.com/dsx-ai-factory/nvke/controller/internal/clients/shared"
	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/nodes"
	"github.com/dsx-ai-factory/nvke/controller/internal/spiffe"
)

type CreateCAPIInfraMachineForNodeInput struct {
	NodeID uuid.UUID
}

type WaitForCAPIMachineReadyInput struct {
	NodeID uuid.UUID

	NodeProvisioningConditionMessage string
}

type ApplyCAPIMachineRebootAnnotationInput struct {
	NodeID uuid.UUID
}

type ApplyCAPIMachineRebootAnnotationResult struct {
	RebootStartedTime time.Time
}

type DeleteCAPIMachineRebootAnnotationInput struct {
	NodeID uuid.UUID
}

// CreateCAPIInfraMachineForNode resolves the node's provider client via
// clients.GetProviderClient — the only place this flow decides which
// provider it's dealing with — and delegates the entire create (render,
// apply, SPIRE token, bootstrap, generic CAPI Machine) to that client's
// CreateMachine. Provider-specific behavior lives in internal/clients/capi
// and internal/clients/nico, not here.
func (a *Activities) CreateCAPIInfraMachineForNode(ctx context.Context, input CreateCAPIInfraMachineForNodeInput) error {
	node, err := a.db.GetNode(ctx, input.NodeID)
	if err != nil {
		return nonRetryableIfNotFound("failed to get node", err)
	}
	nodeSet, nodePool, err := nodes.GetNodeContext(ctx, a.db, node)
	if err != nil {
		return err
	}
	cluster, err := a.GetClusterForNode(ctx, node.ID)
	if err != nil {
		return err
	}

	machineClient, err := a.machineMaterializationFor(cluster, nodePool)
	if err != nil {
		return err
	}

	deps := shared.MachineCreateDeps{
		TenantClient:                 a.tenantClientFor(cluster),
		K8sClient:                    a.k8sClient,
		FieldManagerName:             a.cfg.FieldManagerName,
		ProfilesDir:                  a.cfg.ProfilesDir,
		Namespace:                    a.cfg.ManagementNamespaceOrDefault(),
		Config:                       a.cfg,
		ControllerClientCABundle:     a.controllerClientCABundle,
		GetTrustDomainBundle:         a.getTrustDomainBundle,
		NodeAgentBootstrapFiles:      a.nodeAgentBootstrapFiles,
		CreateSpireJoinToken:         a.createCAPISpireJoinToken,
		SeedControlPlaneInstanceType: a.seedControlPlaneInstanceType,
	}

	if err := machineClient.CreateMachine(ctx, deps, node, nodeSet, nodePool, cluster); err != nil {
		if errors.Is(err, shared.ErrUnsupportedMachineConfig) {
			return temporal.NewNonRetryableApplicationError("failed to create machine", "UnsupportedMachineConfig", err)
		}
		return err
	}
	return nil
}

func (a *Activities) nodePoolForMachineProvider(ctx context.Context, node db.Node) (db.NodePool, error) {
	if !node.IsManagedByNodePool() {
		return db.NodePool{}, nil
	}
	_, nodePool, err := nodes.GetNodeContext(ctx, a.db, node)
	return nodePool, err
}

func (a *Activities) machineMaterializationFor(cluster db.Cluster, nodePool db.NodePool) (clients.MachineMaterialization, error) {
	if nodePool.Karpenter != nil {
		return clients.GetMachineMaterializationForPool(cluster, nodePool)
	}
	provider, err := clients.GetProviderClient(cluster)
	if err != nil {
		return nil, err
	}
	return provider.MachineMaterialization(), nil
}

func (a *Activities) tenantClientFor(cluster db.Cluster) func(ctx context.Context) (client.Client, error) {
	return func(ctx context.Context) (client.Client, error) {
		return a.tenantClientProvider.ClientForDBCluster(ctx, cluster)
	}
}

func (a *Activities) createCAPISpireJoinToken(ctx context.Context, node db.Node) (string, string, error) {
	// A node with no SPIRE agent has nothing to mint for, and without SPIFFE
	// there is no trust domain to build the alternate ID from. Minting anyway
	// fails unretryably, so the node would never get a CAPI machine.
	if !node.NeedsSpireAgent() || node.SpireAttestationMethod != db.SpireAttestationMethodJoinToken {
		return "", "", nil
	}

	// The join token is directly included in the agent's generated primary SPIFFE ID, so copying that
	// value into the InfraMachine annotation and the derived ClusterStaticEntry would expose a
	// credential. So instead we specify a non-sensitive alternate SPIFFE ID in CreateJoinToken,
	// which we can safely pass around without exposing the join token.
	spireAgentAlternateIDPath := constants.JoinTokenAlternateSpireAgentPath + node.ID.String()
	spireAgentAlternateID := fmt.Sprintf("spiffe://%s%s", a.trustDomain, spireAgentAlternateIDPath)
	spireJoinToken, err := spiffe.CreateJoinToken(ctx, a.cfg, spireAgentAlternateID)
	if err != nil {
		return "", "", fmt.Errorf("failed to create SPIRE server join token: %w", err)
	}

	return spireJoinToken, spireAgentAlternateIDPath, nil
}

type DeleteCAPIMachineForNodeInput struct {
	NodeID             uuid.UUID
	MachineHealthIssue *string

	// Optionally wait for the machine and bootstrap secret to be deleted.
	Wait bool
}

func (a *Activities) DeleteCAPIMachineForNode(ctx context.Context, input DeleteCAPIMachineForNodeInput) error {
	node, err := a.db.GetNode(ctx, input.NodeID)
	if err != nil {
		return nonRetryableIfNotFound("failed to get node", err)
	}
	if err := a.reserveControlPlaneDeletion(ctx, node); err != nil {
		return err
	}
	cluster, err := a.GetCluster(ctx, node.ClusterID)
	if err != nil {
		return err
	}
	nodePool, err := a.nodePoolForMachineProvider(ctx, node)
	if err != nil {
		return err
	}
	machineClient, err := a.machineMaterializationFor(cluster, nodePool)
	if err != nil {
		return err
	}

	deps := shared.MachineDeleteDeps{
		TenantClient:            a.tenantClientFor(cluster),
		WaitForDeletedIn:        waitForObjectDeleted,
		K8sClient:               a.k8sClient,
		Namespace:               a.cfg.ManagementNamespaceOrDefault(),
		HealthIssueFieldManager: a.cfg.FieldManagerMachineHealthIssueName,
		WaitForDeleted: func(ctx context.Context, obj client.Object) error {
			return waitForObjectDeleted(ctx, a.k8sClient, obj)
		},
	}
	return machineClient.DeleteMachine(ctx, deps, node, input.MachineHealthIssue, input.Wait)
}

func (a *Activities) WaitForCAPIMachineReady(ctx context.Context, input WaitForCAPIMachineReadyInput) (string, error) {
	return a.waitForCAPIMachineReady(ctx, input)
}

func (a *Activities) waitForCAPIMachineReady(ctx context.Context, input WaitForCAPIMachineReadyInput) (string, error) {
	logger := activity.GetLogger(ctx)

	node, err := a.db.GetNode(ctx, input.NodeID)
	if err != nil {
		return "", nonRetryableIfNotFound("failed to get node", err)
	}
	nodeSet, nodePool, err := nodes.GetNodeContext(ctx, a.db, node)
	if err != nil {
		return "", err
	}
	cluster, err := a.GetClusterForNode(ctx, node.ID)
	if err != nil {
		return "", err
	}
	machineClient, err := a.machineMaterializationFor(cluster, nodePool)
	if err != nil {
		return "", err
	}

	deps := shared.MachineWaitDeps{
		TenantClient: a.tenantClientFor(cluster),
		MachineAdvanceDeps: shared.MachineAdvanceDeps{
			K8sClient:                  a.k8sClient,
			ControlPlaneConfigSnapshot: a.controlPlaneConfigSnapshot,
			RotateFailureDomain: func(ctx context.Context, node db.Node, machine *clusterv1.Machine, unavailable bool) (bool, error) {
				return a.rotateFailureDomain(ctx, logger, cluster, node, machine, unavailable)
			},
		},
		Namespace:           a.cfg.ManagementNamespaceOrDefault(),
		ProvisioningMessage: input.NodeProvisioningConditionMessage,
		FinishFailureDomainMove: func(ctx context.Context, node db.Node, machine *clusterv1.Machine) (db.Node, error) {
			return a.finishFailureDomainMove(ctx, cluster.ID, node, machine)
		},
		FailureDomainWaitNote: failureDomainWaitNote,
		ReportProgress: func(ctx context.Context, progress shared.MachineWaitProgress) error {
			return a.updateCAPIMachineWaitNodeCondition(ctx, input.NodeID, progress.ProviderID, input.NodeProvisioningConditionMessage, progress.PendingMessage)
		},
	}

	result, err := machineClient.WaitForMachineReady(ctx, deps, node, nodeSet, nodePool, cluster)
	if err != nil {
		return "", err
	}
	if !result.Ready {
		return "", fmt.Errorf("machine %s is not ready", node.Name)
	}

	var observedInstanceTypeID uuid.UUID
	if result.InstanceTypeID != "" {
		if observedInstanceTypeID, err = uuid.Parse(result.InstanceTypeID); err != nil {
			logger.Warn("Could not parse instance type for machine; skipping instance type stamp",
				"nodeID", input.NodeID, "machine", node.Name, "error", err)
			observedInstanceTypeID = uuid.Nil
		}
	}

	if err := a.db.RunInTx(ctx, func(ctx context.Context, tx db.Tx) error {
		nodeForUpdate, err := tx.GetNodeForUpdate(ctx, input.NodeID)
		if err != nil {
			return nonRetryableIfNotFound("failed to get node", err)
		}
		nodeForUpdate.IP = result.IP
		stampInstanceType := observedInstanceTypeID != uuid.Nil && nodeForUpdate.NicoInstanceTypeID() == uuid.Nil
		if stampInstanceType {
			nico := db.NicoNodeProvider{}
			if nodeForUpdate.Nico != nil {
				nico = *nodeForUpdate.Nico
			}
			nico.InstanceTypeID = observedInstanceTypeID
			nodeForUpdate.SetNico(nico)
		}
		if result.ApplyIdentity != nil {
			if err := result.ApplyIdentity(&nodeForUpdate); err != nil {
				logger.Warn("Could not resolve instance identity for machine; skipping identity stamp",
					"nodeID", input.NodeID, "machine", node.Name, "error", err)
			}
		}
		if _, err := tx.UpdateNode(ctx, &nodeForUpdate); err != nil {
			return fmt.Errorf("failed to update node IP address: %w", err)
		}
		return nil
	}); err != nil {
		return "", err
	}

	logger.Info("CAPI machine ready",
		"clusterID", cluster.ID,
		"nodePoolID", nodePool.ID,
		"nodeID", input.NodeID,
		"nodeName", node.Name,
		"ip", result.IP,
	)

	return result.IP, nil
}

// stuckMessage is the provider client's DescribeStuckMachine result; when set,
// it replaces the infrastructure provider's raw message on Pending.
func (a *Activities) updateCAPIMachineWaitNodeCondition(ctx context.Context, nodeID uuid.UUID, providerID, message, stuckMessage string) error {
	// In the legacy NICo path, Pending meant no backing instance existed yet,
	// commonly because capacity was unavailable. For CAPI, providerID is the
	// provider-agnostic signal that backing infrastructure has been allocated.
	if providerID == "" {
		message = cmp.Or(stuckMessage, message)
		return a.UpdateNodeConditions(ctx, NodeConditionsUpdate{
			NodeID: nodeID,
			Conditions: NodeConditions{
				Pending: &ConditionUpdate{
					Status:  db.ConditionStatusTrue,
					Message: message,
				},
				Provisioning: &ConditionUpdate{
					Status:  db.ConditionStatusFalse,
					Message: "",
				},
			},
		})
	}

	return a.UpdateNodeConditions(ctx, NodeConditionsUpdate{
		NodeID: nodeID,
		Conditions: NodeConditions{
			Pending: &ConditionUpdate{
				Status:  db.ConditionStatusFalse,
				Message: "",
			},
			Provisioning: &ConditionUpdate{
				Status:  db.ConditionStatusTrue,
				Message: message,
			},
		},
	})
}

func (a *Activities) ApplyCAPIMachineRebootAnnotation(ctx context.Context, input ApplyCAPIMachineRebootAnnotationInput) (ApplyCAPIMachineRebootAnnotationResult, error) {
	logger := activity.GetLogger(ctx)

	rebootTime := time.Now().UTC()
	formattedRebootTime := rebootTime.Format(time.RFC3339)

	logger.Info("Applying CAPI machine reboot annotation", "nodeID", input.NodeID, "rebootTime", formattedRebootTime)
	if err := a.applyCAPIMachineRebootAnnotation(ctx, input.NodeID, &formattedRebootTime); err != nil {
		// Propagated directly, not re-wrapped: applyCAPIMachineRebootAnnotation
		// already adds context, and re-wrapping with fmt.Errorf would strip the
		// non-retryable marking nonRetryableIfNotFound sets for a missing node.
		return ApplyCAPIMachineRebootAnnotationResult{}, err
	}

	return ApplyCAPIMachineRebootAnnotationResult{RebootStartedTime: rebootTime}, nil
}

func (a *Activities) DeleteCAPIMachineRebootAnnotation(ctx context.Context, input DeleteCAPIMachineRebootAnnotationInput) error {
	logger := activity.GetLogger(ctx)

	logger.Info("Deleting CAPI machine reboot annotation", "nodeID", input.NodeID)
	if err := a.applyCAPIMachineRebootAnnotation(ctx, input.NodeID, nil); err != nil {
		// Propagated directly for the same reason as ApplyCAPIMachineRebootAnnotation.
		return err
	}

	return nil
}

func (a *Activities) applyCAPIMachineRebootAnnotation(ctx context.Context, nodeID uuid.UUID, annotation *string) error {
	node, err := a.db.GetNode(ctx, nodeID)
	if err != nil {
		return nonRetryableIfNotFound("failed to get node", err)
	}
	if annotation != nil && node.ControlPlane {
		if err := a.UpdateNodeConditions(ctx, NodeConditionsUpdate{
			NodeID: node.ID, Conditions: NodeConditions{Rebooting: &ConditionUpdate{
				Status: db.ConditionStatusTrue, Message: "Control-plane reboot is in progress",
			}},
		}); err != nil {
			return err
		}
	}
	cluster, err := a.GetCluster(ctx, node.ClusterID)
	if err != nil {
		return err
	}
	nodePool, err := a.nodePoolForMachineProvider(ctx, node)
	if err != nil {
		return err
	}
	machineClient, err := a.machineMaterializationFor(cluster, nodePool)
	if err != nil {
		// Deterministic: an unsupported cluster.ProviderType cannot become
		// supported by retrying, so retrying it is pure wasted attempts.
		return temporal.NewNonRetryableApplicationError("failed to get provider client", "UnsupportedProvider", err)
	}
	if !machineClient.SupportsHardReboot() {
		return temporal.NewNonRetryableApplicationError("hard reboot is not supported", "UnsupportedHardReboot", shared.ErrHardRebootUnsupported)
	}

	deps := shared.MachineRebootDeps{
		K8sClient:    a.k8sClient,
		Namespace:    a.cfg.ManagementNamespaceOrDefault(),
		FieldManager: a.cfg.FieldManagerRebootMachineName,
	}
	if annotation == nil {
		return machineClient.ClearHardReboot(ctx, deps, node)
	}
	return machineClient.ApplyHardReboot(ctx, deps, node, *annotation)
}
