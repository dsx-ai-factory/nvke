// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package clients

import (
	"context"
	"fmt"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	"github.com/dsx-ai-factory/nvke/controller/internal/clients/capi"
	"github.com/dsx-ai-factory/nvke/controller/internal/clients/karpenter"
	"github.com/dsx-ai-factory/nvke/controller/internal/clients/launchlayer"
	"github.com/dsx-ai-factory/nvke/controller/internal/clients/nico"
	"github.com/dsx-ai-factory/nvke/controller/internal/clients/shared"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

// MachineMaterialization builds and creates the provider-specific
// infrastructure machine for a node: a generic CAPI infra machine rendered
// from a caller-supplied template, or a NicoMachine the controller builds itself. Each
// provider type has its own implementation, selected by
// GetMachineMaterialization.
type MachineMaterialization interface {
	// CreateMachine renders and applies the infra machine, bootstrap secret,
	// and generic CAPI Machine for the node, calling whichever of deps'
	// callbacks this provider needs.
	CreateMachine(ctx context.Context, deps shared.MachineCreateDeps, node db.Node, nodeSet db.NodeSet, nodePool db.NodePool, cluster db.Cluster) error

	// TryAdvanceStuckMachine inspects a Machine that has been waiting with no
	// IP address and, if the failure looks like a retryable unavailability,
	// advances it to the next pinned option (network candidate or instance
	// type). Returns true when it advanced (caller should keep waiting for
	// the new attempt); false when there was nothing to advance.
	// nodePool is the pool as it is now; nodeSet is the snapshot the node was
	// created from.
	TryAdvanceStuckMachine(ctx context.Context, deps shared.MachineAdvanceDeps, node db.Node, nodeSet db.NodeSet, nodePool db.NodePool, machine *clusterv1.Machine) (bool, error)

	// DescribeStuckMachine returns the pending message for a Machine that is
	// waiting while TryAdvanceStuckMachine works through its options, in
	// place of the infrastructure provider's raw error. Returns "" when the
	// provider has nothing to add; the caller then keeps the raw message.
	DescribeStuckMachine(ctx context.Context, deps shared.MachineAdvanceDeps, nodePool db.NodePool, machine *clusterv1.Machine) (string, error)

	// WaitForMachineReady performs one poll of the machine backing node. It
	// returns Ready with the provider ID and IP once the machine has an
	// address; an error (retried by the caller) while it does not.
	WaitForMachineReady(ctx context.Context, deps shared.MachineWaitDeps, node db.Node, nodeSet db.NodeSet, nodePool db.NodePool, cluster db.Cluster) (shared.MachineWaitResult, error)

	// DeleteMachine deletes the machine and its bootstrap data for node,
	// optionally flagging healthIssue first and waiting for deletion.
	DeleteMachine(ctx context.Context, deps shared.MachineDeleteDeps, node db.Node, healthIssue *string, wait bool) error

	// SupportsHardReboot reports whether ApplyHardReboot and ClearHardReboot
	// can be used with this provider.
	SupportsHardReboot() bool

	// ApplyHardReboot requests an out-of-band reboot stamped with annotation.
	ApplyHardReboot(ctx context.Context, deps shared.MachineRebootDeps, node db.Node, annotation string) error

	// ClearHardReboot withdraws a request made by ApplyHardReboot.
	ClearHardReboot(ctx context.Context, deps shared.MachineRebootDeps, node db.Node) error
}

// GetMachineMaterialization selects the MachineMaterialization
// implementation for the cluster's provider type. Adding a provider means
// adding a case here and an implementation in its own client package, not a
// new switch arm at each call site.
func GetMachineMaterialization(cluster db.Cluster) (MachineMaterialization, error) {
	switch cluster.ProviderType {
	case db.ProviderTypeCAPI:
		return capi.New(), nil
	case db.ProviderTypeNico:
		return nico.New(), nil
	case db.ProviderTypeLaunchLayer:
		return launchlayer.New(), nil
	case db.ProviderTypeKarpenter:
		return nil, fmt.Errorf("unsupported provider type %q for cluster %s", cluster.ProviderType, cluster.ID)
	default:
		return nil, fmt.Errorf("unsupported provider type %q for cluster %s", cluster.ProviderType, cluster.ID)
	}
}

// GetMachineMaterializationForPool selects the MachineMaterialization for a
// node pool: a Karpenter pool materializes machines as NodeClaims whatever the
// cluster's provider type, every other pool follows the cluster.
func GetMachineMaterializationForPool(cluster db.Cluster, nodePool db.NodePool) (MachineMaterialization, error) {
	if nodePool.Karpenter != nil {
		return karpenter.New(), nil
	}
	return GetMachineMaterialization(cluster)
}
