// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package shared_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	nicov1 "github.com/dsx-ai-factory/cluster-api-provider-nico/api/v1alpha1"

	"github.com/dsx-ai-factory/nvke/controller/internal/clients/shared"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/keys"
)

type fakeAdvancer struct {
	describe     string
	advanced     int
	identityErr  error
	identityCall int
}

func (f *fakeAdvancer) TryAdvanceStuckMachine(_ context.Context, _ shared.MachineAdvanceDeps, _ db.Node, _ db.NodeSet, _ db.NodePool, _ *clusterv1.Machine) (bool, error) {
	f.advanced++
	return false, nil
}

func (f *fakeAdvancer) DescribeStuckMachine(_ context.Context, _ shared.MachineAdvanceDeps, _ db.NodePool, _ *clusterv1.Machine) (string, error) {
	return f.describe, nil
}

func (f *fakeAdvancer) ApplyObservedNodeIdentity(_ *db.Node, _ *unstructured.Unstructured) error {
	f.identityCall++
	return f.identityErr
}

func lifecycleScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, clusterv1.AddToScheme(scheme))
	require.NoError(t, nicov1.AddToScheme(scheme))
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))
	return scheme
}

func TestFirstInfrastructureRefIPAddress_NicoMachine(t *testing.T) {
	scheme := lifecycleScheme(t)

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(&apiextensionsv1.CustomResourceDefinition{
			ObjectMeta: metav1.ObjectMeta{
				Name: "nicomachines.infrastructure.cluster.x-k8s.io",
				Labels: map[string]string{
					"cluster.x-k8s.io/v1beta2": nicov1.GroupVersion.Version,
				},
			},
		}).
		WithObjects(&nicov1.NicoMachine{
			TypeMeta: metav1.TypeMeta{
				APIVersion: nicov1.GroupVersion.String(),
				Kind:       "NicoMachine",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      "worker-0",
				Namespace: "capi-cluster-a",
			},
			Status: nicov1.NicoMachineStatus{
				Addresses: clusterv1.MachineAddresses{{
					Type:    clusterv1.MachineInternalIP,
					Address: "10.0.0.10",
				}},
			},
		}).
		Build()

	ipAddress, err := shared.FirstInfrastructureRefIPAddress(context.Background(), k8sClient, &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "worker-0",
			Namespace: "capi-cluster-a",
		},
		Spec: clusterv1.MachineSpec{
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: nicov1.GroupVersion.Group,
				Kind:     "NicoMachine",
				Name:     "worker-0",
			},
		},
	})
	require.NoError(t, err)

	assert.Equal(t, "10.0.0.10", ipAddress)
}

func TestForgeIdentityFromNode(t *testing.T) {
	tests := map[string]struct {
		node           db.Node
		wantInstanceID string
		wantMachineID  string
	}{
		"reads the nico payload": {
			node: db.Node{
				Nico: &db.NicoNodeProvider{
					ForgeInstanceID: "nico-instance",
					ForgeMachineID:  "nico-machine",
				},
			},
			wantInstanceID: "nico-instance",
			wantMachineID:  "nico-machine",
		},
		"reports a partially stamped payload as-is": {
			node: db.Node{
				Nico: &db.NicoNodeProvider{
					ForgeInstanceID: "nico-instance",
				},
			},
			wantInstanceID: "nico-instance",
		},
		"empty when there is no nico payload": {
			node: db.Node{},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			instanceID, machineID := shared.ForgeIdentityFromNode(tt.node)
			assert.Equal(t, tt.wantInstanceID, instanceID)
			assert.Equal(t, tt.wantMachineID, machineID)
		})
	}
}

func TestFirstMachineIPAddress(t *testing.T) {
	tests := map[string]struct {
		addresses clusterv1.MachineAddresses
		want      string
	}{
		"prefers internal over external": {
			addresses: clusterv1.MachineAddresses{
				{Type: clusterv1.MachineExternalIP, Address: "1.1.1.1"},
				{Type: clusterv1.MachineInternalIP, Address: "10.0.0.1"},
			},
			want: "10.0.0.1",
		},
		"falls back to external": {
			addresses: clusterv1.MachineAddresses{{Type: clusterv1.MachineExternalIP, Address: "1.1.1.1"}},
			want:      "1.1.1.1",
		},
		"falls back to any address": {
			addresses: clusterv1.MachineAddresses{{Type: clusterv1.MachineHostName, Address: "host"}},
			want:      "host",
		},
		"empty": {},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, shared.FirstMachineIPAddress(tt.addresses))
		})
	}
}

func TestWaitForCAPIMachineReady(t *testing.T) {
	const namespace = "capi-cluster-a"
	node := db.Node{ID: uuid.New(), Name: "worker-0"}

	tests := map[string]struct {
		machine        *clusterv1.Machine
		describe       string
		wantErr        string
		wantReady      bool
		wantProviderID string
		wantIP         string
		wantProgress   shared.MachineWaitProgress
		wantAdvanced   int
	}{
		"ready machine reports provider id and ip": {
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{Name: "worker-0", Namespace: namespace},
				Spec:       clusterv1.MachineSpec{ProviderID: "nico://instance-1"},
				Status: clusterv1.MachineStatus{
					Addresses: clusterv1.MachineAddresses{{Type: clusterv1.MachineInternalIP, Address: "10.0.0.5"}},
				},
			},
			wantReady:      true,
			wantProviderID: "nico://instance-1",
			wantIP:         "10.0.0.5",
			wantProgress:   shared.MachineWaitProgress{ProviderID: "nico://instance-1"},
		},
		"pending machine without ip advances and errors": {
			machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{Name: "worker-0", Namespace: namespace},
				Spec: clusterv1.MachineSpec{InfrastructureRef: clusterv1.ContractVersionedObjectReference{
					APIGroup: nicov1.GroupVersion.Group, Kind: "NicoMachine", Name: "worker-0",
				}},
			},
			describe:     "trying the next option",
			wantErr:      "has no IP addresses",
			wantProgress: shared.MachineWaitProgress{PendingMessage: "trying the next option"},
			wantAdvanced: 1,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			crd := &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{
				Name:   "nicomachines.infrastructure.cluster.x-k8s.io",
				Labels: map[string]string{"cluster.x-k8s.io/v1beta2": nicov1.GroupVersion.Version},
			}}
			infra := &nicov1.NicoMachine{ObjectMeta: metav1.ObjectMeta{Name: "worker-0", Namespace: namespace}}
			k8sClient := fake.NewClientBuilder().WithScheme(lifecycleScheme(t)).WithObjects(tt.machine, crd, infra).Build()
			provider := &fakeAdvancer{describe: tt.describe}
			var progress shared.MachineWaitProgress
			deps := shared.MachineWaitDeps{
				MachineAdvanceDeps: shared.MachineAdvanceDeps{K8sClient: k8sClient},
				Namespace:          namespace,
				ReportProgress: func(_ context.Context, p shared.MachineWaitProgress) error {
					progress = p
					return nil
				},
			}

			result, err := shared.WaitForCAPIMachineReady(context.Background(), provider, deps, node, db.NodeSet{}, db.NodePool{})

			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantReady, result.Ready)
			assert.Equal(t, tt.wantProviderID, result.ProviderID)
			assert.Equal(t, tt.wantIP, result.IP)
			assert.Equal(t, tt.wantProgress, progress)
			assert.Equal(t, tt.wantAdvanced, provider.advanced)
		})
	}
}

func TestWaitForCAPIMachineReady_MissingMachineIsAnError(t *testing.T) {
	k8sClient := fake.NewClientBuilder().WithScheme(lifecycleScheme(t)).Build()
	deps := shared.MachineWaitDeps{MachineAdvanceDeps: shared.MachineAdvanceDeps{K8sClient: k8sClient}, Namespace: "capi-cluster-a"}

	_, err := shared.WaitForCAPIMachineReady(context.Background(), &fakeAdvancer{}, deps, db.Node{Name: "worker-0"}, db.NodeSet{}, db.NodePool{})

	require.ErrorContains(t, err, "failed to get CAPI machine")
}

func TestDeleteCAPIMachine(t *testing.T) {
	const namespace = "capi-cluster-a"
	node := db.Node{ID: uuid.New(), Name: "worker-0"}

	tests := map[string]struct {
		wait       bool
		wantWaited int
	}{
		"deletes machine and bootstrap secret without waiting": {},
		"waits for both objects when asked":                    {wait: true, wantWaited: 2},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			machine := &clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: "worker-0", Namespace: namespace}}
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "worker-0-bootstrap-data", Namespace: namespace}}
			k8sClient := fake.NewClientBuilder().WithScheme(lifecycleScheme(t)).WithObjects(machine, secret).Build()
			waited := 0
			deps := shared.MachineDeleteDeps{
				K8sClient: k8sClient,
				Namespace: namespace,
				WaitForDeleted: func(_ context.Context, _ client.Object) error {
					waited++
					return nil
				},
			}

			require.NoError(t, shared.DeleteCAPIMachine(context.Background(), deps, node, nil, tt.wait))

			err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(machine), &clusterv1.Machine{})
			assert.True(t, apierrors.IsNotFound(err))
			err = k8sClient.Get(context.Background(), client.ObjectKeyFromObject(secret), &corev1.Secret{})
			assert.True(t, apierrors.IsNotFound(err))
			assert.Equal(t, tt.wantWaited, waited)
		})
	}
}

func TestDeleteCAPIMachine_MissingObjectsAreIgnored(t *testing.T) {
	k8sClient := fake.NewClientBuilder().WithScheme(lifecycleScheme(t)).Build()
	deps := shared.MachineDeleteDeps{K8sClient: k8sClient, Namespace: "capi-cluster-a"}

	require.NoError(t, shared.DeleteCAPIMachine(context.Background(), deps, db.Node{Name: "worker-0"}, nil, false))
}

func TestApplyCAPIMachineRebootAnnotation(t *testing.T) {
	const namespace = "capi-cluster-a"
	node := db.Node{Name: "worker-0"}
	stamp := "2026-01-01T00:00:00Z"

	tests := map[string]struct {
		annotation *string
		want       map[string]string
	}{
		"applies every key": {
			annotation: &stamp,
			want:       map[string]string{keys.MachineReboot.String(): stamp},
		},
		"nil clears the annotation": {},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			k8sClient := fake.NewClientBuilder().WithScheme(lifecycleScheme(t)).Build()
			deps := shared.MachineRebootDeps{K8sClient: k8sClient, Namespace: namespace, FieldManager: "reboot"}

			err := shared.ApplyCAPIMachineRebootAnnotation(context.Background(), deps, node, []string{keys.MachineReboot.String()}, tt.annotation)
			require.NoError(t, err)

			stored := &clusterv1.Machine{}
			require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: "worker-0"}, stored))
			if tt.want == nil {
				assert.Empty(t, stored.Annotations)
				return
			}
			assert.Equal(t, tt.want, stored.Annotations)
		})
	}
}
