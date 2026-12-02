// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

func TestMachineProviderID(t *testing.T) {
	cfg := config.Config{}
	namespace := cfg.ManagementNamespaceOrDefault()
	machine := func(providerID string) *clusterv1.Machine {
		return &clusterv1.Machine{
			ObjectMeta: metav1.ObjectMeta{Name: "worker-0", Namespace: namespace},
			Spec: clusterv1.MachineSpec{
				ClusterName: "cluster-a",
				ProviderID:  providerID,
				InfrastructureRef: clusterv1.ContractVersionedObjectReference{
					APIGroup: "infrastructure.cluster.x-k8s.io",
					Kind:     "TestMachine",
					Name:     "worker-0",
				},
			},
		}
	}
	infraCRD := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "testmachines.infrastructure.cluster.x-k8s.io",
			Labels: map[string]string{"cluster.x-k8s.io/v1beta2": "v1beta2"},
		},
	}
	infraMachineWithField := func(value any) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("infrastructure.cluster.x-k8s.io/v1beta2")
		u.SetKind("TestMachine")
		u.SetName("worker-0")
		u.SetNamespace(namespace)
		require.NoError(t, unstructured.SetNestedField(u.Object, value, "spec", "providerID"))
		return u
	}
	infraMachine := func(providerID string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("infrastructure.cluster.x-k8s.io/v1beta2")
		u.SetKind("TestMachine")
		u.SetName("worker-0")
		u.SetNamespace(namespace)
		if providerID != "" {
			require.NoError(t, unstructured.SetNestedField(u.Object, providerID, "spec", "providerID"))
		}
		return u
	}

	tests := []struct {
		name         string
		providerType db.ProviderType
		objects      []client.Object
		getErr       error
		infraGetErr  error
		crdGetErr    error
		want         string
		wantErr      bool
		disabled     bool
	}{
		{
			name:         "returns the Machine provider ID",
			providerType: db.ProviderTypeCAPI,
			objects:      []client.Object{machine("docker:////worker-0")},
			want:         "docker:////worker-0",
		},
		{
			name:         "Machine provider ID wins over the infrastructure machine",
			providerType: db.ProviderTypeCAPI,
			objects:      []client.Object{machine("docker:////worker-0"), infraCRD, infraMachine("docker:////other")},
			want:         "docker:////worker-0",
		},
		{
			name:         "falls back to the infrastructure machine before Cluster API copies it",
			providerType: db.ProviderTypeCAPI,
			objects:      []client.Object{machine(""), infraCRD, infraMachine("docker:////worker-0")},
			want:         "docker:////worker-0",
		},
		{
			name:         "provider ID not set yet",
			providerType: db.ProviderTypeCAPI,
			objects:      []client.Object{machine(""), infraCRD, infraMachine("")},
		},
		{
			name:         "infrastructure machine not found",
			providerType: db.ProviderTypeCAPI,
			objects:      []client.Object{machine(""), infraCRD},
		},
		{
			name:         "infrastructure machine kind not installed is returned",
			providerType: db.ProviderTypeCAPI,
			objects:      []client.Object{machine("")},
			wantErr:      true,
		},
		{
			name:         "infrastructure machine read error is returned",
			providerType: db.ProviderTypeCAPI,
			objects:      []client.Object{machine(""), infraCRD, infraMachine("docker:////worker-0")},
			infraGetErr:  errors.New("boom"),
			wantErr:      true,
		},
		{
			name:         "infrastructure machine read forbidden registers without an ID",
			providerType: db.ProviderTypeCAPI,
			objects:      []client.Object{machine(""), infraCRD, infraMachine("docker:////worker-0")},
			infraGetErr:  apierrors.NewForbidden(schema.GroupResource{Group: "infrastructure.cluster.x-k8s.io", Resource: "testmachines"}, "worker-0", errors.New("no RBAC")),
		},
		{
			name:         "infrastructure CRD read forbidden registers without an ID",
			providerType: db.ProviderTypeCAPI,
			objects:      []client.Object{machine(""), infraCRD, infraMachine("docker:////worker-0")},
			crdGetErr: apierrors.NewForbidden(schema.GroupResource{Group: "apiextensions.k8s.io", Resource: "customresourcedefinitions"},
				"testmachines.infrastructure.cluster.x-k8s.io", errors.New("no RBAC")),
		},
		{
			name:         "non-string provider ID is ignored",
			providerType: db.ProviderTypeCAPI,
			objects:      []client.Object{machine(""), infraCRD, infraMachineWithField(int64(42))},
		},
		{
			name:         "Machine not found",
			providerType: db.ProviderTypeCAPI,
		},
		{
			name:         "setting off is left alone",
			providerType: db.ProviderTypeCAPI,
			objects:      []client.Object{machine("docker:////worker-0")},
			disabled:     true,
		},
		{
			name:         "NICo cluster is left alone",
			providerType: db.ProviderTypeNico,
			objects:      []client.Object{machine("nico://worker-0")},
		},
		{
			name:         "other provider type is left alone",
			providerType: db.ProviderTypeLaunchLayer,
			objects:      []client.Object{machine("other://worker-0")},
		},
		{
			name:         "Machine read error is returned",
			providerType: db.ProviderTypeCAPI,
			getErr:       errors.New("boom"),
			wantErr:      true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, clusterv1.AddToScheme(scheme))
			require.NoError(t, apiextensionsv1.AddToScheme(scheme))
			builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.objects...)
			if tt.getErr != nil || tt.infraGetErr != nil || tt.crdGetErr != nil {
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if tt.getErr != nil {
							return tt.getErr
						}
						if _, ok := obj.(*unstructured.Unstructured); ok && tt.infraGetErr != nil {
							return tt.infraGetErr
						}
						if _, ok := obj.(*metav1.PartialObjectMetadata); ok && tt.crdGetErr != nil {
							return tt.crdGetErr
						}
						return c.Get(ctx, key, obj, opts...)
					},
				})
			}
			testCfg := cfg
			testCfg.KubeletProviderIDEnabled = !tt.disabled
			a := &Activities{k8sClient: builder.Build(), cfg: testCfg}

			// Run it as an activity, so activity.GetLogger has an activity context.
			env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
			env.RegisterActivity(a.machineProviderID)
			val, err := env.ExecuteActivity(a.machineProviderID, db.Cluster{ProviderType: tt.providerType}, db.Node{Name: "worker-0"})
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			var got string
			require.NoError(t, val.Get(&got))
			assert.Equal(t, tt.want, got)
		})
	}
}
