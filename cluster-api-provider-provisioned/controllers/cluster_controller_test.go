// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infrav1 "github.com/dsx-ai-factory/nvke/cluster-api-provider-provisioned/api/v1alpha1"
)

// Cluster API waits for this flag before it acts on any machine of the cluster,
// so reporting it is the whole job of this reconciler.
func TestClusterReconcilerReportsProvisioned(t *testing.T) {
	reconciler, k8sClient := newClusterReconcilerForTest(t,
		newInfraCluster(
			infrav1.ProvisionedHost{
				Hostname:  "host-01",
				IPAddress: "10.0.0.11",
			},
			infrav1.ProvisionedHost{
				Hostname:  "host-02",
				IPAddress: "10.0.0.12",
			},
		),
	)

	_, err := reconciler.Reconcile(context.Background(), clusterRequest())
	require.NoError(t, err)

	infraCluster := getInfraCluster(t, k8sClient)
	require.NotNil(t, infraCluster.Status.Initialization.Provisioned)
	require.True(t, *infraCluster.Status.Initialization.Provisioned)
	require.Equal(t, int32(2), infraCluster.Status.AvailableHosts)
	require.Empty(t, infraCluster.Status.AllocatedHosts)
	requireReadyCondition(t, infraCluster.Status.Conditions, metav1.ConditionTrue, infrav1.InventoryValidReason)
}

func TestClusterReconcilerReportsAllocations(t *testing.T) {
	reconciler, k8sClient := newClusterReconcilerForTest(t,
		newInfraCluster(
			infrav1.ProvisionedHost{
				Hostname:  "host-01",
				IPAddress: "10.0.0.11",
			},
			infrav1.ProvisionedHost{
				Hostname:  "host-02",
				IPAddress: "10.0.0.12",
			},
		),
		newInfraMachine(testMachineName, "provisioned://test/10.0.0.12"),
	)

	_, err := reconciler.Reconcile(context.Background(), clusterRequest())
	require.NoError(t, err)

	infraCluster := getInfraCluster(t, k8sClient)
	require.Equal(t, int32(1), infraCluster.Status.AvailableHosts)
	require.Equal(t, []infrav1.HostAllocation{
		{HostName: "host-02", MachineName: testMachineName},
	}, infraCluster.Status.AllocatedHosts)
}

func TestHostAccountingUsesReferencedInventory(t *testing.T) {
	for _, clusterName := range []string{testClusterName, "capi-cluster"} {
		t.Run(clusterName, func(t *testing.T) {
			ctx := t.Context()
			host := hostWithAddress("host-01", "10.0.0.11")
			infra := newInfraCluster(host)
			cluster := newCAPICluster()
			cluster.Name = clusterName

			objects := []client.Object{infra, cluster}
			for _, name := range []string{"first", "second"} {
				owner := newOwnerMachineNamed(name)
				owner.Spec.ClusterName = cluster.Name
				owner.Labels[clusterv1.ClusterNameLabel] = cluster.Name
				machine := newInfraMachine(name, "")
				machine.Labels[clusterv1.ClusterNameLabel] = cluster.Name
				objects = append(objects, owner, machine)
			}

			machines, k8sClient := newMachineReconcilerForTest(t, objects...)
			clusters := NewClusterReconciler(k8sClient, machines.logger)
			_, err := clusters.Reconcile(ctx, clusterRequest())
			require.NoError(t, err)
			require.Equal(t, int32(1), getInfraCluster(t, k8sClient).Status.AvailableHosts)

			for _, name := range []string{"first", "second"} {
				_, err := machines.Reconcile(ctx, machineRequest(name))
				require.NoError(t, err)
			}

			first := getInfraMachine(t, k8sClient, "first")
			require.Equal(t, infrav1.FormatProviderID(infra.Name, host.IPAddress), first.Spec.ProviderID)
			claim := &infrav1.ProvisionedHostClaim{}
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Name: infrav1.HostClaimName(host.IPAddress)}, claim))
			require.Equal(t, infra.Name, claim.Spec.ClusterName)
			second := getInfraMachine(t, k8sClient, "second")
			require.Empty(t, second.Spec.ProviderID)
			ready := meta.FindStatusCondition(second.Status.Conditions, infrav1.ReadyCondition)
			require.NotNil(t, ready)
			assert.Equal(t, infrav1.NoHostAvailableReason, ready.Reason)

			// Use the request the watch would enqueue, not an explicit reconcile
			// of the inventory: the cluster and its inventory can have different names.
			requests := machineToCluster(ctx, first)
			require.Len(t, requests, 1)
			assert.Equal(t, client.ObjectKeyFromObject(infra), requests[0].NamespacedName)
			_, err = clusters.Reconcile(ctx, requests[0])
			require.NoError(t, err)
			updated := getInfraCluster(t, k8sClient)
			assert.Equal(t, int32(0), updated.Status.AvailableHosts)
			assert.Equal(t, []infrav1.HostAllocation{
				{HostName: host.Hostname, MachineName: first.Name},
			}, updated.Status.AllocatedHosts)
		})
	}
}

func TestClusterReconcilerRejectsARepeatedHostName(t *testing.T) {
	reconciler, k8sClient := newClusterReconcilerForTest(t,
		newInfraCluster(
			infrav1.ProvisionedHost{
				Hostname:  "host-01",
				IPAddress: "10.0.0.11",
			},
			infrav1.ProvisionedHost{
				Hostname:  "host-01",
				IPAddress: "10.0.0.12",
			},
		),
	)

	_, err := reconciler.Reconcile(context.Background(), clusterRequest())
	require.NoError(t, err)

	infraCluster := getInfraCluster(t, k8sClient)
	require.Nil(t, infraCluster.Status.Initialization.Provisioned)
	requireReadyCondition(t, infraCluster.Status.Conditions, metav1.ConditionFalse, infrav1.InventoryInvalidReason)
}

// A cluster whose machines are already running must keep the provisioned flag,
// or Cluster API stops acting on them.
func TestClusterReconcilerKeepsProvisionedWhenTheInventoryTurnsInvalid(t *testing.T) {
	provisioned := true
	infraCluster := newInfraCluster(
		infrav1.ProvisionedHost{
			Hostname:  "host-01",
			IPAddress: "10.0.0.11",
		},
		infrav1.ProvisionedHost{
			Hostname:  "host-01",
			IPAddress: "10.0.0.12",
		},
	)
	infraCluster.Status.Initialization.Provisioned = &provisioned

	reconciler, k8sClient := newClusterReconcilerForTest(t, infraCluster)

	_, err := reconciler.Reconcile(context.Background(), clusterRequest())
	require.NoError(t, err)

	updated := getInfraCluster(t, k8sClient)
	require.NotNil(t, updated.Status.Initialization.Provisioned)
	require.True(t, *updated.Status.Initialization.Provisioned)
	requireReadyCondition(t, updated.Status.Conditions, metav1.ConditionFalse, infrav1.InventoryInvalidReason)
}

func TestClusterReconcilerSkipsAMissingCluster(t *testing.T) {
	reconciler, _ := newClusterReconcilerForTest(t)

	result, err := reconciler.Reconcile(context.Background(), clusterRequest())
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
}

func TestMachineToCluster(t *testing.T) {
	for _, providerID := range []string{"", "other://test/10.0.0.11", "provisioned://test/bad-address"} {
		require.Empty(t, machineToCluster(t.Context(), newInfraMachine(testMachineName, providerID)))
	}

	// A delete event carries the last known binding. Only machines still in
	// this inventory and namespace should count when its status is refreshed.
	host := hostWithAddress("host-01", "10.0.0.11")
	removed := newInfraMachine(testMachineName, infrav1.FormatProviderID(testClusterName, host.IPAddress))
	removed.Labels[clusterv1.ClusterNameLabel] = "capi-cluster"

	otherInventory := newInfraMachine("other-inventory", infrav1.FormatProviderID("other", host.IPAddress))
	otherNamespace := removed.DeepCopy()
	otherNamespace.Namespace = "other"
	clusters, k8sClient := newClusterReconcilerForTest(t, newInfraCluster(host), otherInventory, otherNamespace)
	requests := machineToCluster(t.Context(), removed)
	require.Equal(t, []ctrl.Request{clusterRequest()}, requests)
	_, err := clusters.Reconcile(t.Context(), requests[0])
	require.NoError(t, err)
	updated := getInfraCluster(t, k8sClient)
	require.Equal(t, int32(1), updated.Status.AvailableHosts)
	require.Empty(t, updated.Status.AllocatedHosts)
}

func newClusterReconcilerForTest(t *testing.T, objects ...client.Object) (*ClusterReconciler, client.Client) {
	t.Helper()

	k8sClient := fake.NewClientBuilder().
		WithScheme(newTestScheme(t)).
		WithIndex(&infrav1.ProvisionedMachine{}, machineInventoryIndex, machineInventory).
		WithObjects(objects...).
		WithStatusSubresource(&infrav1.ProvisionedMachine{}, &infrav1.ProvisionedCluster{}).
		Build()

	return NewClusterReconciler(k8sClient, slog.New(slog.DiscardHandler)), k8sClient
}

func clusterRequest() ctrl.Request {
	return ctrl.Request{NamespacedName: types.NamespacedName{Namespace: testNamespace, Name: testClusterName}}
}

func getInfraCluster(t *testing.T, k8sClient client.Client) *infrav1.ProvisionedCluster {
	t.Helper()

	infraCluster := &infrav1.ProvisionedCluster{}
	require.NoError(t, k8sClient.Get(context.Background(),
		client.ObjectKey{Namespace: testNamespace, Name: testClusterName}, infraCluster))
	return infraCluster
}
