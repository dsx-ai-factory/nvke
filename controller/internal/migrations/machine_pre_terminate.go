// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package migrations

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/keys"
)

// BackfillMachinePreTerminateHooks protects existing NVKE Machines before teardown starts.
func BackfillMachinePreTerminateHooks(ctx context.Context, database db.DB, k8sClient client.Client, namespace string) error {
	nodes, err := database.ListNodes(ctx, db.NodeFilters{})
	if err != nil {
		return fmt.Errorf("list NVKE nodes: %w", err)
	}

	for _, node := range nodes {
		if node.IsAdopted() {
			continue
		}
		key := client.ObjectKey{Namespace: namespace, Name: node.Name}
		machine := &clusterv1.Machine{}
		if err := k8sClient.Get(ctx, key, machine); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("get Machine %s: %w", key, err)
		}
		if _, protected := machine.Annotations[constants.NVKEPreTerminateHook]; protected ||
			!machine.DeletionTimestamp.IsZero() || keys.MachineHostID.Value(machine.Annotations) != node.ID.String() {
			continue
		}

		patch := client.MergeFromWithOptions(machine.DeepCopy(), client.MergeFromWithOptimisticLock{})
		machine.Annotations[constants.NVKEPreTerminateHook] = ""
		if err := k8sClient.Patch(ctx, machine, patch); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("add pre-terminate hook to Machine %s: %w", key, err)
		}
	}
	return nil
}
