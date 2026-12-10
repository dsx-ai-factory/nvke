// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package karpenter

import (
	"context"
	"testing"

	"github.com/google/uuid"
	spirev1alpha1 "github.com/spiffe/spire-controller-manager/api/v1alpha1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/dsx-ai-factory/nvke/controller/internal/clients/shared"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

func testPool() db.NodePool {
	return db.NodePool{
		ID: uuid.MustParse("11111111-1111-1111-1111-111111111111"),
		Karpenter: &db.KarpenterNodePoolProvider{
			VpcID:          "vpc-1",
			SubnetID:       "subnet-1",
			InstanceTypeID: "it-1",
			Release:        "release-1",
			SSHKeyGroupIDs: []string{"ssh-1"},
		},
	}
}

func newClaim(annotations map[string]string, providerID string) *unstructured.Unstructured {
	claim := &unstructured.Unstructured{Object: map[string]any{}}
	claim.SetGroupVersionKind(nodeClaimGVK())
	claim.SetName("worker-0")
	claim.SetAnnotations(annotations)
	if providerID != "" {
		_ = unstructured.SetNestedField(claim.Object, providerID, "status", "providerID")
	}
	return claim
}

func tenantDeps(tenant client.Client) func(context.Context) (client.Client, error) {
	return func(context.Context) (client.Client, error) { return tenant, nil }
}

func TestNodeClassName(t *testing.T) {
	pool := testPool()
	require.Equal(t, "nvke-11111111-1111-1111-1111-111111111111", NodeClassName(pool, *pool.Karpenter))
	named := *pool.Karpenter
	named.NodeClassName = "gpu"
	require.Equal(t, "gpu", NodeClassName(pool, named))
}

func TestBuildNodeClass(t *testing.T) {
	pool := testPool()
	obj := buildNodeClass("gpu", *pool.Karpenter)

	require.Equal(t, nodeClassGVK(), obj.GroupVersionKind())
	require.Equal(t, "gpu", obj.GetName())
	spec, _, err := unstructured.NestedMap(obj.Object, "spec")
	require.NoError(t, err)
	require.Equal(t, "vpc-1", spec["vpcID"])
	require.Equal(t, "subnet-1", spec["subnetID"])
	require.Equal(t, "it-1", spec["instanceTypeID"])
	require.Equal(t, []any{"ssh-1"}, spec["sshKeyGroupIDs"])
	require.NotContains(t, spec, "ipxeScript")
	require.NotContains(t, spec, "operatingSystemID")
}

func TestBuildNodeClaim(t *testing.T) {
	pool := testPool()
	node := db.Node{ID: uuid.New(), Name: "worker-0"}
	claim := buildNodeClaim(node, pool, *pool.Karpenter, "gpu", "nvke-system/worker-0-bootstrap-data#value")

	require.Equal(t, nodeClaimGVK(), claim.GroupVersionKind())
	require.Equal(t, "worker-0", claim.GetName())
	require.Equal(t, "nvke-system/worker-0-bootstrap-data#value", claim.GetAnnotations()[annotationUserData])
	require.Equal(t, node.ID.String(), claim.GetLabels()[labelNodeID])
	ref, _, _ := unstructured.NestedMap(claim.Object, "spec", "nodeClassRef")
	require.Equal(t, map[string]any{"group": nodeClassGroup, "kind": nodeClassKind, "name": "gpu"}, ref)
	requirements, _, _ := unstructured.NestedSlice(claim.Object, "spec", "requirements")
	require.Len(t, requirements, 1)
	require.Equal(t, []any{"it-1"}, requirements[0].(map[string]any)["values"])
}

func TestWaitForMachineReady(t *testing.T) {
	node := db.Node{ID: uuid.New(), Name: "worker-0"}
	tests := []struct {
		name      string
		claim     *unstructured.Unstructured
		wantReady bool
		wantErr   string
	}{
		{
			name:    "claim without provider ID or IP is not ready",
			claim:   newClaim(nil, ""),
			wantErr: "no provider ID and IP yet",
		},
		{
			name:    "claim with provider ID but no IP is not ready",
			claim:   newClaim(nil, "nico://i-1"),
			wantErr: "no provider ID and IP yet",
		},
		{
			name:      "claim with provider ID and IP is ready",
			claim:     newClaim(map[string]string{annotationPrimaryIP: "10.0.0.5", annotationMachineID: "m-1"}, "nico://i-1"),
			wantReady: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tenant := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(tt.claim).Build()
			result, err := New().WaitForMachineReady(context.Background(), shared.MachineWaitDeps{TenantClient: tenantDeps(tenant)}, node, db.NodeSet{}, testPool(), db.Cluster{})
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantReady, result.Ready)
			require.Equal(t, "nico://i-1", result.ProviderID)
			require.Equal(t, "10.0.0.5", result.IP)
			require.Equal(t, "m-1", result.MachineID)
		})
	}
}

func TestWaitForMachineReadyRequiresTenantClient(t *testing.T) {
	_, err := New().WaitForMachineReady(context.Background(), shared.MachineWaitDeps{}, db.Node{}, db.NodeSet{}, testPool(), db.Cluster{})
	require.ErrorIs(t, err, errTenantClientRequired)
}

func TestDeleteMachine(t *testing.T) {
	node := db.Node{ID: uuid.New(), Name: "worker-0"}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "worker-0-bootstrap-data", Namespace: "nvke-system"}}

	t.Run("deletes the claim and the bootstrap secret", func(t *testing.T) {
		scheme := runtime.NewScheme()
		require.NoError(t, corev1.AddToScheme(scheme))
		require.NoError(t, spirev1alpha1.AddToScheme(scheme))
		tenant := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(newClaim(nil, "")).Build()
		management := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
		deps := shared.MachineDeleteDeps{TenantClient: tenantDeps(tenant), K8sClient: management, Namespace: "nvke-system"}

		require.NoError(t, New().DeleteMachine(context.Background(), deps, node, nil, false))

		err := tenant.Get(context.Background(), client.ObjectKey{Name: "worker-0"}, newClaim(nil, ""))
		require.Error(t, err)
		err = management.Get(context.Background(), client.ObjectKeyFromObject(secret), &corev1.Secret{})
		require.Error(t, err)
	})

	t.Run("is idempotent when nothing is left", func(t *testing.T) {
		scheme := runtime.NewScheme()
		require.NoError(t, corev1.AddToScheme(scheme))
		require.NoError(t, spirev1alpha1.AddToScheme(scheme))
		tenant := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()
		management := fake.NewClientBuilder().WithScheme(scheme).Build()
		deps := shared.MachineDeleteDeps{TenantClient: tenantDeps(tenant), K8sClient: management, Namespace: "nvke-system"}

		require.NoError(t, New().DeleteMachine(context.Background(), deps, node, nil, false))
	})
}

func TestHardRebootIsUnsupported(t *testing.T) {
	c := New()
	require.False(t, c.SupportsHardReboot())
	require.ErrorIs(t, c.ApplyHardReboot(context.Background(), shared.MachineRebootDeps{}, db.Node{}, "x"), shared.ErrHardRebootUnsupported)
	require.ErrorIs(t, c.ClearHardReboot(context.Background(), shared.MachineRebootDeps{}, db.Node{}), shared.ErrHardRebootUnsupported)
}

func TestDeleteNodeClass(t *testing.T) {
	nodeClass := &unstructured.Unstructured{Object: map[string]any{}}
	nodeClass.SetGroupVersionKind(nodeClassGVK())
	nodeClass.SetName("gpu")

	t.Run("deletes the class", func(t *testing.T) {
		tenant := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(nodeClass.DeepCopy()).Build()

		require.NoError(t, New().DeleteNodeClass(context.Background(), tenant, "gpu"))

		err := tenant.Get(context.Background(), client.ObjectKey{Name: "gpu"}, nodeClass.DeepCopy())
		require.Error(t, err)
	})

	t.Run("a class that is already gone is not an error", func(t *testing.T) {
		tenant := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()

		require.NoError(t, New().DeleteNodeClass(context.Background(), tenant, "gpu"))
	})
}
