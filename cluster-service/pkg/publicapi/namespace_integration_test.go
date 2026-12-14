//go:build integration_test

// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package publicapi

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func TestEnsureTenantNamespace(t *testing.T) {
	environment := &envtest.Environment{UseExistingCluster: new(false)}
	cfg, err := environment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, environment.Stop()) })

	ctx := t.Context()
	client, err := kubernetes.NewForConfig(cfg)
	require.NoError(t, err)
	require.NoError(t, ensureTenantNamespace(ctx, client, "tenant-org-a"))
	require.NoError(t, ensureTenantNamespace(ctx, client, "tenant-org-a"))

	namespace, err := client.CoreV1().Namespaces().Get(ctx, "tenant-org-a", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "true", namespace.Labels[tenantNamespaceLabel])
	require.Equal(t, "org-a", namespace.Labels[tenantIDLabel])

	_, err = client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "org-b"},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, ensureTenantNamespace(ctx, client, "org-b"))
	existing, err := client.CoreV1().Namespaces().Get(ctx, "org-b", metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, existing.Labels[tenantNamespaceLabel])
}
