// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package launchlayer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/dsx-ai-factory/nvke/controller/internal/clients/shared"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

func TestClient_HardReboot(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clusterv1.AddToScheme(scheme))
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	deps := shared.MachineRebootDeps{K8sClient: k8sClient, Namespace: "capi-a", FieldManager: "reboot"}
	node := db.Node{Name: "worker-0"}
	c := New()
	require.True(t, c.SupportsHardReboot())

	require.NoError(t, c.ApplyHardReboot(context.Background(), deps, node, "stamp"))
	machine := &clusterv1.Machine{}
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKey{Namespace: "capi-a", Name: "worker-0"}, machine))
	for _, key := range c.HardRebootAnnotationKeys() {
		assert.Equal(t, "stamp", machine.Annotations[key])
	}

	require.NoError(t, c.ClearHardReboot(context.Background(), deps, node))
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKey{Namespace: "capi-a", Name: "worker-0"}, machine))
	for _, key := range c.HardRebootAnnotationKeys() {
		assert.NotContains(t, machine.Annotations, key)
	}
}

func TestClient_DeleteMachine(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clusterv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	machine := &clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: "worker-0", Namespace: "capi-a"}}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "worker-0-bootstrap-data", Namespace: "capi-a"}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(machine, secret).Build()

	err := New().DeleteMachine(context.Background(), shared.MachineDeleteDeps{K8sClient: k8sClient, Namespace: "capi-a"}, db.Node{Name: "worker-0"}, nil, false)

	require.NoError(t, err)
	assert.True(t, apierrors.IsNotFound(k8sClient.Get(context.Background(), client.ObjectKeyFromObject(machine), &clusterv1.Machine{})))
	assert.True(t, apierrors.IsNotFound(k8sClient.Get(context.Background(), client.ObjectKeyFromObject(secret), &corev1.Secret{})))
}

func TestClient_WaitForMachineReady(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clusterv1.AddToScheme(scheme))
	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-0", Namespace: "capi-a"},
		Spec:       clusterv1.MachineSpec{ProviderID: "capd://worker-0"},
		Status: clusterv1.MachineStatus{
			Addresses: clusterv1.MachineAddresses{{Type: clusterv1.MachineInternalIP, Address: "172.18.0.5"}},
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(machine).Build()
	deps := shared.MachineWaitDeps{MachineAdvanceDeps: shared.MachineAdvanceDeps{K8sClient: k8sClient}, Namespace: "capi-a"}

	result, err := New().WaitForMachineReady(context.Background(), deps, db.Node{Name: "worker-0"}, db.NodeSet{}, db.NodePool{}, db.Cluster{})

	require.NoError(t, err)
	assert.True(t, result.Ready)
	assert.Equal(t, "capd://worker-0", result.ProviderID)
	assert.Equal(t, "172.18.0.5", result.IP)
	assert.Equal(t, "worker-0", result.NodeName)
}
