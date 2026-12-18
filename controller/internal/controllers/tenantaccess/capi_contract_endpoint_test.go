// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tenantaccess

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

func TestSetControlPlaneEndpointKeepsInfrastructureEndpoint(t *testing.T) {
	const providerHost = "tenant-a-apiserver.example.internal"
	tests := []struct {
		name         string
		loadBalancer *db.LoadBalancer
		current      clusterv1.APIEndpoint
		want         clusterv1.APIEndpoint
	}{
		{
			name:         "external without a host keeps the provider's endpoint",
			loadBalancer: &db.LoadBalancer{External: &db.ExternalLoadBalancer{}},
			current:      clusterv1.APIEndpoint{Host: providerHost, Port: 443},
			want:         clusterv1.APIEndpoint{Host: providerHost, Port: 443},
		},
		{
			name:         "external without a host and no endpoint yet gets the kubeconfig's",
			loadBalancer: &db.LoadBalancer{External: &db.ExternalLoadBalancer{}},
			want:         clusterv1.APIEndpoint{Host: "kubeconfig.example.internal", Port: 6443},
		},
		{
			name:         "external with a host replaces a different provider endpoint",
			loadBalancer: &db.LoadBalancer{External: &db.ExternalLoadBalancer{Host: "10.0.0.20"}},
			current:      clusterv1.APIEndpoint{Host: providerHost, Port: 443},
			want:         clusterv1.APIEndpoint{Host: "kubeconfig.example.internal", Port: 6443},
		},
		{
			name:    "any other cluster gets the kubeconfig's endpoint",
			current: clusterv1.APIEndpoint{Host: "10.0.0.5", Port: 6443},
			want:    clusterv1.APIEndpoint{Host: "kubeconfig.example.internal", Port: 6443},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			cluster := db.Cluster{ID: uuid.New(), Name: "tenant-a"}
			cluster.ControlPlaneConfig.LoadBalancer = tt.loadBalancer
			key := types.NamespacedName{Namespace: testManagementNamespace, Name: cluster.Name}
			k8sClient := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(&clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
				Spec:       clusterv1.ClusterSpec{ControlPlaneEndpoint: tt.current},
			}).Build()
			c := newTestController(config.Config{ManagementNamespace: testManagementNamespace}, &testutil.MockDB{}, k8sClient, nil)

			require.NoError(t, c.setControlPlaneEndpoint(ctx, cluster, "kubeconfig.example.internal", 6443))

			got := &clusterv1.Cluster{}
			require.NoError(t, k8sClient.Get(ctx, key, got))
			assert.Equal(t, tt.want, got.Spec.ControlPlaneEndpoint)
		})
	}
}
