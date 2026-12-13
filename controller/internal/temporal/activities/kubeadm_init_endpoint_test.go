// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/dsx-ai-factory/nvke/controller/internal/agent/agenttest"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

func TestKubeadmInitControlPlaneEndpoint(t *testing.T) {
	const nodeIP = "192.0.2.10" // the initial node's IP in snapshotInitRecords

	tests := []struct {
		name         string
		legacyVIP    string
		loadBalancer *db.LoadBalancer
		wantEndpoint string
	}{
		{
			name:         "kubeVIP uses its VIP",
			loadBalancer: &db.LoadBalancer{KubeVIP: &db.KubeVIPLoadBalancer{VIP: "10.0.0.10"}},
			wantEndpoint: "10.0.0.10",
		},
		{
			name:         "external uses its host",
			loadBalancer: &db.LoadBalancer{External: &db.ExternalLoadBalancer{Host: "10.0.0.20"}},
			wantEndpoint: "10.0.0.20",
		},
		{
			name:         "firstMachineIP uses the node IP",
			loadBalancer: &db.LoadBalancer{FirstMachineIP: &db.FirstMachineIPLoadBalancer{}},
			wantEndpoint: nodeIP,
		},
		{
			name:         "no load balancer uses the node IP",
			wantEndpoint: nodeIP,
		},
		{
			name:         "the deprecated column alone uses the node IP",
			legacyVIP:    "10.0.0.99",
			wantEndpoint: nodeIP,
		},
		{
			name:         "the stored load balancer wins over a different column",
			legacyVIP:    "10.0.0.99",
			loadBalancer: &db.LoadBalancer{External: &db.ExternalLoadBalancer{Host: "10.0.0.20"}},
			wantEndpoint: "10.0.0.20",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster, initialNode, nodeSet, nodePool := snapshotInitRecords()
			cluster.LegacyControlPlaneVIP = tt.legacyVIP
			cluster.ControlPlaneConfig.LoadBalancer = tt.loadBalancer
			database := snapshotInitDatabase(cluster, initialNode, nodeSet, nodePool)
			agent := &snapshotWiringAgent{FakeClient: &agenttest.FakeClient{}, initStatus: true}
			a := snapshotActivities(database, agent, snapshotSharedConfig())

			input := KubeadmInitInput{ClusterID: cluster.ID, InitialNodeID: initialNode.ID}
			require.NoError(t, executeSnapshotInit(t, a, input))

			req := requireSingleInitRequest(t, agent)
			assert.Equal(t, tt.wantEndpoint, req.GetControlPlaneEndpoint())
		})
	}
}

func TestInfrastructureEndpoint(t *testing.T) {
	const host = "tenant-a-apiserver.example.internal"

	tests := []struct {
		name string
		// capiEndpoint is the endpoint on the CAPI Cluster; nil means no CAPI Cluster.
		capiEndpoint *clusterv1.APIEndpoint
		want         string
		wantErr      string
	}{
		{
			name:         "a reported endpoint is used",
			capiEndpoint: &clusterv1.APIEndpoint{Host: host, Port: 6443},
			want:         host + ":6443",
		},
		{
			name:         "no reported endpoint yet is an error",
			capiEndpoint: &clusterv1.APIEndpoint{},
			wantErr:      "has not reported a control-plane endpoint",
		},
		{
			name:    "no CAPI Cluster is an error",
			wantErr: "getting CAPI cluster",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := db.Cluster{Name: "tenant-a"}
			cluster.ControlPlaneConfig.LoadBalancer = &db.LoadBalancer{Infrastructure: &db.InfrastructureLoadBalancer{}}

			a := &Activities{}
			scheme := runtime.NewScheme()
			require.NoError(t, clusterv1.AddToScheme(scheme))
			builder := fake.NewClientBuilder().WithScheme(scheme)
			if tt.capiEndpoint != nil {
				builder = builder.WithObjects(&clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{Name: cluster.Name, Namespace: a.cfg.ManagementNamespaceOrDefault()},
					Spec:       clusterv1.ClusterSpec{ControlPlaneEndpoint: *tt.capiEndpoint},
				})
			}
			a.k8sClient = builder.Build()

			got, err := a.infrastructureEndpoint(context.Background(), cluster)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
