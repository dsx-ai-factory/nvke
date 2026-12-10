// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package shared

import (
	"context"
	"fmt"
	"strings"

	spirev1alpha1 "github.com/spiffe/spire-controller-manager/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/keys"
)

func NodeSpireEntryName(hostID string) string {
	return fmt.Sprintf("host-%s", hostID)
}

func SpiffeIDFromPath(trustDomain, path string) string {
	if strings.HasPrefix(path, "/") {
		return fmt.Sprintf("spiffe://%s%s", trustDomain, path)
	}
	return fmt.Sprintf("spiffe://%s/%s", trustDomain, path)
}

func ApplyNodeSpireEntry(ctx context.Context, k8sClient client.Client, className, name, workloadSpiffeID, parentID string) error {
	entry := &spirev1alpha1.ClusterStaticEntry{
		TypeMeta: metav1.TypeMeta{
			APIVersion: spirev1alpha1.SchemeGroupVersion.String(),
			Kind:       "ClusterStaticEntry",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				keys.ManagedBy.String(): constants.FieldManagerMachineSpireEntry,
			},
		},
		Spec: spirev1alpha1.ClusterStaticEntrySpec{
			ClassName: className,
			ParentID:  parentID,
			Selectors: []string{"unix:uid:0"},
			SPIFFEID:  workloadSpiffeID,
		},
	}
	if err := k8sClient.Patch(ctx, entry, client.Apply, client.FieldOwner(constants.FieldManagerMachineSpireEntry), client.ForceOwnership); err != nil {
		return fmt.Errorf("failed to apply cluster static entry %s: %w", name, err)
	}
	return nil
}

func DeleteNodeSpireEntry(ctx context.Context, k8sClient client.Client, name string) error {
	entry := &spirev1alpha1.ClusterStaticEntry{}
	entry.SetName(name)
	if err := k8sClient.Delete(ctx, entry); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete cluster static entry %s: %w", name, err)
	}
	return nil
}
