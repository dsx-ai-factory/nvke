// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"fmt"
	"time"

	"go.temporal.io/sdk/activity"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	capiexternal "sigs.k8s.io/cluster-api/controllers/external"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/internal/capi"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/nodes"
)

func (a *Activities) isDockerMachineBackedNode(ctx context.Context, cluster db.Cluster, node db.Node) (bool, error) {
	// LOCAL-DEV ONLY: the local NICo container flow provisions nodes as bare Docker
	// containers with no real cloud-init, so force them through the
	// DockerMachine bootstrap/preflight (bootstrap-success sentinel) +
	// container-mode kubeadm contract. This flag must NEVER be set in a real
	// environment; when it is off the normal IsDockerMachineTemplate path below
	// is unchanged.
	if a.cfg.LocalDevForceDockerMachineBootstrap {
		return true, nil
	}

	// Intentionally not routed through a provider-capability client: Docker
	// Machine bootstrap is a CAPI/CAPD-only concept with no equivalent on any
	// other provider, so adding a provider never requires touching this
	// guard — it already answers false for anything that isn't CAPI. Revisit
	// only if a future provider gains its own Docker-Machine-equivalent local
	// dev path.
	if cluster.ProviderType != db.ProviderTypeCAPI {
		return false, nil
	}

	// GetNodeContext resolves the effective template for both node shapes we can
	// see here: nodepool-managed nodes (from their node set) and control-plane
	// nodes (from their pinned snapshot / cluster config). It errors on a
	// non-nodepool worker, which is an invalid state.
	nodeSet, _, err := nodes.GetNodeContext(ctx, a.db, node)
	if err != nil {
		return false, fmt.Errorf("failed to resolve node context: %w", err)
	}

	capiNodeSetProvider, err := nodeSet.CAPIProvider()
	if err != nil {
		return false, nil
	}

	if capi.IsEmptyManifest(capiNodeSetProvider.InfraMachineTemplate) {
		return false, nil
	}

	isDockerMachineTemplate, err := capi.IsDockerMachineTemplate(capiNodeSetProvider.InfraMachineTemplate)
	if err != nil {
		return false, fmt.Errorf("failed to inspect CAPI infra machine template: %w", err)
	}
	return isDockerMachineTemplate, nil
}

func waitForObjectDeleted(ctx context.Context, k8sClient client.Client, obj client.Object) error {
	key := client.ObjectKeyFromObject(obj)
	description := fmt.Sprintf("%s %s/%s", obj.GetObjectKind().GroupVersionKind().Kind, key.Namespace, key.Name)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		probe, ok := obj.DeepCopyObject().(client.Object)
		if !ok {
			return fmt.Errorf("failed to create probe object for %s", description)
		}

		err := k8sClient.Get(ctx, key, probe)
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("failed to get %s while waiting for deletion: %w", description, err)
		}

		activity.RecordHeartbeat(ctx, description)

		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for deletion of %s: %w", description, ctx.Err())
		case <-ticker.C:
		}
	}
}

// machineProviderID returns the node's provider ID from its Cluster API Machine,
// or from the infrastructure machine when Cluster API has not copied it yet.
// It returns "" when kubeletProviderIDEnabled is off, for other provider types, for
// a missing Machine or infrastructure machine, or for an ID not set yet. Read errors
// are returned: a retry after kubeadm starts does not render the configuration
// again. Callers must not wait for the ID; CAPD sets it only after kubeadm init.
func (a *Activities) machineProviderID(ctx context.Context, cluster db.Cluster, node db.Node) (string, error) {
	logger := activity.GetLogger(ctx)
	// Only clusters created with the generic infra block, and only when the operator
	// opts in: the NICo and LaunchLayer paths already set the Node provider ID their own way.
	if cluster.ProviderType != db.ProviderTypeCAPI || !a.cfg.KubeletProviderIDEnabled {
		return "", nil
	}
	machine := &clusterv1.Machine{}
	if err := a.k8sClient.Get(ctx, client.ObjectKey{
		Namespace: a.cfg.ManagementNamespaceOrDefault(),
		Name:      node.Name,
	}, machine); err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("No CAPI machine for node; registering it without a provider ID", "node", node.Name)
			return "", nil
		}
		return "", fmt.Errorf("failed to get CAPI machine %s: %w", node.Name, err)
	}
	if machine.Spec.ProviderID != "" {
		return machine.Spec.ProviderID, nil
	}
	providerID := ""
	if machine.Spec.InfrastructureRef.IsDefined() {
		infraMachine, err := capiexternal.GetObjectFromContractVersionedRef(ctx, a.k8sClient, machine.Spec.InfrastructureRef, machine.Namespace)
		switch {
		case err == nil:
			id, _, fieldErr := unstructured.NestedString(infraMachine.Object, "spec", "providerID")
			if fieldErr != nil {
				logger.Warn("Infrastructure machine spec.providerID is not a string; registering node without one",
					"node", node.Name, "machine", machine.Name, "error", fieldErr)
			}
			providerID = id
		case apierrors.IsForbidden(err):
			// Retrying cannot fix missing RBAC, so register the node without the ID as before.
			logger.Warn("Not allowed to read the infrastructure machine; registering node without a provider ID",
				"node", node.Name, "machine", machine.Name, "error", err)
		case !apierrors.IsNotFound(err):
			return "", fmt.Errorf("failed to get infrastructure machine for CAPI machine %s: %w", node.Name, err)
		}
	}
	if providerID == "" {
		logger.Info("No provider ID for node yet; registering it without one", "node", node.Name, "machine", machine.Name)
	}
	return providerID, nil
}
