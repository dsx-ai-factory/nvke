// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"fmt"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

func capiCluster(ctx context.Context, client ctrlclient.Client, cluster db.Cluster, namespace string) (*clusterv1.Cluster, error) {
	capiCluster := &clusterv1.Cluster{}
	if err := client.Get(ctx, ctrlclient.ObjectKey{Namespace: namespace, Name: cluster.Name}, capiCluster); err != nil {
		return nil, fmt.Errorf("reading capi cluster: %w", err)
	}
	return capiCluster, nil
}
