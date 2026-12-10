// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package karpenter

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/internal/clients/nico"
	"github.com/dsx-ai-factory/nvke/controller/internal/clients/shared"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/machinerelease"
)

const (
	nodeClaimGroup        = "karpenter.sh"
	nodeClassGroup        = "karpenter.nico.nvidia.com"
	nodeClassKind         = "NicoNodeClass"
	annotationUserData    = "nico.nvidia.com/userdata-secret"
	annotationPrimaryIP   = "nico.nvidia.com/primary-ip"
	annotationMachineID   = "nico.nvidia.com/machine-id"
	labelInstanceType     = "node.kubernetes.io/instance-type"
	labelNodePoolID       = "nke.nvidia.com/node-pool-id"
	labelNodeID           = "nke.nvidia.com/node-id"
	bootstrapSecretKey    = "value"
	nodeClassNamePrefix   = "nvke-"
	nodeClaimManagedLabel = "app.kubernetes.io/managed-by"
	nodeClaimManagedValue = "nvke-controller"
)

var errTenantClientRequired = errors.New("a tenant client is required to manage karpenter node claims")

func nodeClaimGVK() schema.GroupVersionKind {
	return schema.GroupVersionKind{Group: nodeClaimGroup, Version: "v1", Kind: "NodeClaim"}
}

func nodeClassGVK() schema.GroupVersionKind {
	return schema.GroupVersionKind{Group: nodeClassGroup, Version: "v1", Kind: nodeClassKind}
}

type Client struct{}

func New() *Client { return &Client{} }

func NodeClassName(pool db.NodePool, provider db.KarpenterNodePoolProvider) string {
	if provider.NodeClassName != "" {
		return provider.NodeClassName
	}
	return nodeClassNamePrefix + pool.ID.String()
}

func (c *Client) CreateMachine(ctx context.Context, deps shared.MachineCreateDeps, node db.Node, nodeSet db.NodeSet, nodePool db.NodePool, cluster db.Cluster) error {
	if deps.TenantClient == nil {
		return errTenantClientRequired
	}
	provider, err := nodePool.KarpenterProvider()
	if err != nil {
		return err
	}
	tenant, err := deps.TenantClient(ctx)
	if err != nil {
		return fmt.Errorf("getting the tenant client: %w", err)
	}

	_, nodePoolRelease, err := resolveUserDataTemplate(ctx, deps.K8sClient, provider.Release)
	if err != nil {
		return err
	}
	kubernetesVersion := nodeSet.KubernetesVersion
	if kubernetesVersion == "" {
		kubernetesVersion = cluster.KubernetesVersion
	}
	userData, err := nico.RenderReleaseUserData(ctx, deps, nodePoolRelease, node, kubernetesVersion, cluster)
	if err != nil {
		return fmt.Errorf("rendering user data for release %s: %w", provider.Release, err)
	}

	userData, err = c.applySpire(ctx, deps, node, userData)
	if err != nil {
		return err
	}

	secret := shared.BuildBootstrapSecret(node, cluster, deps.Namespace, userData)
	if err := deps.K8sClient.Patch(ctx, secret, client.Apply, client.FieldOwner(deps.FieldManagerName), client.ForceOwnership); err != nil {
		return fmt.Errorf("applying bootstrap secret %s: %w", secret.Name, err)
	}

	nodeClassName := NodeClassName(nodePool, provider)
	if err := tenant.Patch(ctx, buildNodeClass(nodeClassName, provider), client.Apply, client.FieldOwner(deps.FieldManagerName), client.ForceOwnership); err != nil {
		return fmt.Errorf("applying node class %s: %w", nodeClassName, err)
	}

	claim := buildNodeClaim(node, nodePool, provider, nodeClassName, fmt.Sprintf("%s/%s#%s", secret.Namespace, secret.Name, bootstrapSecretKey))
	if err := tenant.Patch(ctx, claim, client.Apply, client.FieldOwner(deps.FieldManagerName), client.ForceOwnership); err != nil {
		return fmt.Errorf("applying node claim %s: %w", claim.GetName(), err)
	}
	return nil
}

func resolveUserDataTemplate(ctx context.Context, reader client.Reader, releaseName string) (any, string, error) {
	release, _, err := machinerelease.ResolveNodePoolRelease(ctx, reader, releaseName)
	if err != nil {
		return nil, "", fmt.Errorf("resolving release %q: %w", releaseName, err)
	}
	return release, release.Spec.MachineInit.UserDataTemplate, nil
}

func buildNodeClass(name string, provider db.KarpenterNodePoolProvider) *unstructured.Unstructured {
	spec := map[string]any{
		"vpcID":          provider.VpcID,
		"subnetID":       provider.SubnetID,
		"instanceTypeID": provider.InstanceTypeID,
	}
	if provider.IpxeScript != "" {
		spec["ipxeScript"] = provider.IpxeScript
	}
	if provider.OperatingSystemID != "" {
		spec["operatingSystemID"] = provider.OperatingSystemID
	}
	if len(provider.SSHKeyGroupIDs) > 0 {
		groups := make([]any, 0, len(provider.SSHKeyGroupIDs))
		for _, id := range provider.SSHKeyGroupIDs {
			groups = append(groups, id)
		}
		spec["sshKeyGroupIDs"] = groups
	}
	obj := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	obj.SetGroupVersionKind(nodeClassGVK())
	obj.SetName(name)
	obj.SetLabels(map[string]string{nodeClaimManagedLabel: nodeClaimManagedValue})
	return obj
}

func buildNodeClaim(node db.Node, nodePool db.NodePool, provider db.KarpenterNodePoolProvider, nodeClassName, userDataRef string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"nodeClassRef": map[string]any{
				"group": nodeClassGroup,
				"kind":  nodeClassKind,
				"name":  nodeClassName,
			},
			"requirements": []any{
				map[string]any{
					"key":      labelInstanceType,
					"operator": "In",
					"values":   []any{provider.InstanceTypeID},
				},
			},
		},
	}}
	obj.SetGroupVersionKind(nodeClaimGVK())
	obj.SetName(node.Name)
	obj.SetLabels(map[string]string{
		nodeClaimManagedLabel: nodeClaimManagedValue,
		labelNodePoolID:       nodePool.ID.String(),
		labelNodeID:           node.ID.String(),
	})
	obj.SetAnnotations(map[string]string{annotationUserData: userDataRef})
	return obj
}

func (*Client) WaitForMachineReady(
	ctx context.Context,
	deps shared.MachineWaitDeps,
	node db.Node,
	_ db.NodeSet,
	_ db.NodePool,
	_ db.Cluster,
) (shared.MachineWaitResult, error) {
	if deps.TenantClient == nil {
		return shared.MachineWaitResult{}, errTenantClientRequired
	}
	tenant, err := deps.TenantClient(ctx)
	if err != nil {
		return shared.MachineWaitResult{}, fmt.Errorf("getting the tenant client: %w", err)
	}
	claim := &unstructured.Unstructured{}
	claim.SetGroupVersionKind(nodeClaimGVK())
	if err := tenant.Get(ctx, client.ObjectKey{Name: node.Name}, claim); err != nil {
		return shared.MachineWaitResult{}, fmt.Errorf("getting node claim %s: %w", node.Name, err)
	}

	providerID, _, _ := unstructured.NestedString(claim.Object, "status", "providerID")
	ip := claim.GetAnnotations()[annotationPrimaryIP]
	if providerID == "" || ip == "" {
		pending := claimPendingMessage(claim)
		if deps.ReportProgress != nil {
			if err := deps.ReportProgress(ctx, shared.MachineWaitProgress{ProviderID: providerID, PendingMessage: pending}); err != nil {
				return shared.MachineWaitResult{}, err
			}
		}
		return shared.MachineWaitResult{}, fmt.Errorf("node claim %s has no provider ID and IP yet: %s", node.Name, pending)
	}

	machineID := claim.GetAnnotations()[annotationMachineID]
	return shared.MachineWaitResult{
		Ready:      true,
		ProviderID: providerID,
		IP:         ip,
		NodeName:   node.Name,
		MachineID:  machineID,
	}, nil
}

func claimPendingMessage(claim *unstructured.Unstructured) string {
	conditions, _, _ := unstructured.NestedSlice(claim.Object, "status", "conditions")
	for _, raw := range conditions {
		condition, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if condition["type"] == "Launched" && condition["status"] == "False" {
			message, _ := condition["message"].(string)
			return message
		}
	}
	return ""
}

func (*Client) DeleteMachine(ctx context.Context, deps shared.MachineDeleteDeps, node db.Node, _ *string, wait bool) error {
	if deps.TenantClient == nil {
		return errTenantClientRequired
	}
	tenant, err := deps.TenantClient(ctx)
	if err != nil {
		return fmt.Errorf("getting the tenant client: %w", err)
	}
	claim := &unstructured.Unstructured{}
	claim.SetGroupVersionKind(nodeClaimGVK())
	claim.SetName(node.Name)
	if err := tenant.Delete(ctx, claim); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting node claim %s: %w", node.Name, err)
	}
	if wait && deps.WaitForDeletedIn != nil {
		if err := deps.WaitForDeletedIn(ctx, tenant, claim); err != nil {
			return err
		}
	}

	if err := shared.DeleteNodeSpireEntry(ctx, deps.K8sClient, shared.NodeSpireEntryName(node.ID.String())); err != nil {
		return err
	}

	secret := &unstructured.Unstructured{}
	secret.SetAPIVersion("v1")
	secret.SetKind("Secret")
	secret.SetNamespace(deps.Namespace)
	secret.SetName(fmt.Sprintf("%s-bootstrap-data", node.Name))
	if err := deps.K8sClient.Delete(ctx, secret); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting bootstrap secret %s: %w", secret.GetName(), err)
	}
	return nil
}

func (*Client) DeleteNodeClass(ctx context.Context, tenant client.Client, name string) error {
	nodeClass := &unstructured.Unstructured{}
	nodeClass.SetGroupVersionKind(nodeClassGVK())
	nodeClass.SetName(name)
	if err := tenant.Delete(ctx, nodeClass); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting node class %s: %w", name, err)
	}
	return nil
}

func (*Client) TryAdvanceStuckMachine(context.Context, shared.MachineAdvanceDeps, db.Node, db.NodeSet, db.NodePool, *clusterv1.Machine) (bool, error) {
	return false, nil
}

func (*Client) DescribeStuckMachine(context.Context, shared.MachineAdvanceDeps, db.NodePool, *clusterv1.Machine) (string, error) {
	return "", nil
}

func (*Client) SupportsHardReboot() bool { return false }

func (*Client) ApplyHardReboot(context.Context, shared.MachineRebootDeps, db.Node, string) error {
	return shared.ErrHardRebootUnsupported
}

func (*Client) ClearHardReboot(context.Context, shared.MachineRebootDeps, db.Node) error {
	return shared.ErrHardRebootUnsupported
}
