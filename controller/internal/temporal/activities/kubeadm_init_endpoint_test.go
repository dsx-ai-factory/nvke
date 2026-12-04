// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/dsx-ai-factory/nvke/controller/internal/agent/agenttest"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

// externalEndpointCluster returns a cluster row with an external control-plane
// endpoint, as the create request stores it.
func externalEndpointCluster(host string, port int) db.Cluster {
	return db.Cluster{
		Name:                     "tenant-a",
		ControlPlaneEndpointType: db.ControlPlaneEndpointTypeExternal,
		ControlPlaneEndpointHost: host,
		ControlPlaneEndpointPort: port,
	}
}

func TestKubeadmControlPlaneEndpoint(t *testing.T) {
	const nodeIP = "192.0.2.10"

	withVIP := func(cluster db.Cluster, vip string) db.Cluster {
		cluster.ControlPlaneVIP = vip
		return cluster
	}

	tests := []struct {
		name         string
		cluster      db.Cluster
		want         string
		wantCertSANs []string
		wantErr      string
	}{
		{
			name:         "an external endpoint with an IPv4 host",
			cluster:      externalEndpointCluster("172.18.255.200", 6443),
			want:         "172.18.255.200:6443",
			wantCertSANs: []string{"172.18.255.200"},
		},
		{
			name:         "an external endpoint with a DNS name and another port",
			cluster:      externalEndpointCluster("api.tenant-a.example.internal", 8443),
			want:         "api.tenant-a.example.internal:8443",
			wantCertSANs: []string{"api.tenant-a.example.internal"},
		},
		{
			name:    "a VIP",
			cluster: db.Cluster{ControlPlaneVIP: "172.31.0.10"},
			want:    "172.31.0.10",
		},
		{
			name:    "no endpoint and no VIP falls back to the node IP",
			cluster: db.Cluster{},
			want:    nodeIP,
		},
		{
			name:    "a blank VIP falls back to the node IP",
			cluster: db.Cluster{ControlPlaneVIP: "\t"},
			want:    nodeIP,
		},
		{
			// The API rejects this pair. The order still has to be defined.
			name:         "the external endpoint comes before the VIP",
			cluster:      withVIP(externalEndpointCluster("lb.example.com", 6443), "172.31.0.10"),
			want:         "lb.example.com:6443",
			wantCertSANs: []string{"lb.example.com"},
		},
		{
			// A host with no type is not an endpoint: the type marks the row.
			name:    "a host and a port with no type fall through to the VIP",
			cluster: db.Cluster{ControlPlaneEndpointHost: "lb.example.com", ControlPlaneEndpointPort: 6443, ControlPlaneVIP: "172.31.0.10"},
			want:    "172.31.0.10",
		},
		{
			name:    "an external endpoint without a host",
			cluster: externalEndpointCluster("", 6443),
			wantErr: "control-plane endpoint of the type External",
		},
		{
			name:    "an external endpoint without a port",
			cluster: externalEndpointCluster("lb.example.com", 0),
			wantErr: "control-plane endpoint of the type External",
		},
		{
			name: "an infrastructure endpoint that the provider reported",
			cluster: db.Cluster{
				ControlPlaneEndpointType: db.ControlPlaneEndpointTypeInfrastructure,
				ControlPlaneEndpointHost: "tenant-a-apiserver.example.internal",
				ControlPlaneEndpointPort: 6443,
			},
			want:         "tenant-a-apiserver.example.internal:6443",
			wantCertSANs: []string{"tenant-a-apiserver.example.internal"},
		},
		{
			name:    "an infrastructure endpoint that the provider has not reported",
			cluster: db.Cluster{ControlPlaneEndpointType: db.ControlPlaneEndpointTypeInfrastructure},
			wantErr: "control-plane endpoint of the type Infrastructure",
		},
		{
			name:    "an endpoint type that this controller does not know",
			cluster: db.Cluster{ControlPlaneEndpointType: "Unknown", ControlPlaneVIP: "172.31.0.10"},
			wantErr: "does not support",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, certSANs, err := kubeadmControlPlaneEndpoint(tt.cluster, nodeIP)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.Empty(t, got)
				assert.Empty(t, certSANs)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantCertSANs, certSANs)
		})
	}
}

// The choice has to reach both places the agent reads: the request field and
// the ClusterConfiguration that kubeadm init runs with. The host of an external
// endpoint also has to be a name of the API server certificate there.
func TestKubeadmInitSendsControlPlaneEndpoint(t *testing.T) {
	tests := []struct {
		name string
		// externalHost and externalPort are set for an external endpoint.
		externalHost    string
		externalPort    int
		controlPlaneVIP string
		// want is empty when the node IP of the fixture is expected.
		want string
		// wantCertSAN is empty when the config must have no certSANs entry.
		wantCertSAN string
	}{
		{
			name:         "an external endpoint with an IPv4 host",
			externalHost: "172.18.255.200",
			externalPort: 6443,
			want:         "172.18.255.200:6443",
			wantCertSAN:  "172.18.255.200",
		},
		{
			name:         "an external endpoint with a DNS name and another port",
			externalHost: "api.tenant-a.example.internal",
			externalPort: 8443,
			want:         "api.tenant-a.example.internal:8443",
			wantCertSAN:  "api.tenant-a.example.internal",
		},
		{
			name:            "a VIP",
			controlPlaneVIP: "172.31.0.10",
			want:            "172.31.0.10",
		},
		{
			name: "the node IP",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster, initialNode, nodeSet, nodePool := snapshotInitRecords()
			if tt.externalHost != "" {
				cluster.ControlPlaneEndpointType = db.ControlPlaneEndpointTypeExternal
				cluster.ControlPlaneEndpointHost = tt.externalHost
				cluster.ControlPlaneEndpointPort = tt.externalPort
			}
			cluster.ControlPlaneVIP = tt.controlPlaneVIP
			want := tt.want
			if want == "" {
				want = initialNode.IP
			}
			database := snapshotInitDatabase(cluster, initialNode, nodeSet, nodePool)
			agent := &snapshotWiringAgent{FakeClient: &agenttest.FakeClient{}, initStatus: true}
			a := snapshotActivities(database, agent, snapshotSharedConfig())

			require.NoError(t, executeSnapshotInit(t, a, KubeadmInitInput{ClusterID: cluster.ID, InitialNodeID: initialNode.ID}))

			request := requireSingleInitRequest(t, agent)
			assert.Equal(t, want, request.GetControlPlaneEndpoint())
			assert.Contains(t, request.GetInitConfig(), "controlPlaneEndpoint: "+want+"\n")
			if tt.wantCertSAN == "" {
				assert.NotContains(t, request.GetInitConfig(), "certSANs")
			} else {
				assert.Contains(t, request.GetInitConfig(), "  certSANs:\n  - "+tt.wantCertSAN+"\n")
			}
			database.AssertExpectations(t)
		})
	}
}

func TestResolveInfrastructureEndpoint(t *testing.T) {
	const host = "tenant-a-apiserver.example.internal"

	tests := []struct {
		name string
		// stored is the host already in the cluster row.
		stored string
		// capiEndpoint is the endpoint on the CAPI Cluster; nil means no CAPI Cluster.
		capiEndpoint *clusterv1.APIEndpoint
		wantHost     string
		wantPort     int
		wantStore    bool
		wantErr      string
	}{
		{
			name:     "a stored endpoint is used without reading the CAPI Cluster",
			stored:   host,
			wantHost: host,
			wantPort: 6443,
		},
		{
			name:         "a reported endpoint is stored and used",
			capiEndpoint: &clusterv1.APIEndpoint{Host: host, Port: 6443},
			wantHost:     host,
			wantPort:     6443,
			wantStore:    true,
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
			ctx := context.Background()
			cluster := db.Cluster{
				ID:                       uuid.New(),
				Name:                     "tenant-a",
				ControlPlaneEndpointType: db.ControlPlaneEndpointTypeInfrastructure,
				ControlPlaneEndpointHost: tt.stored,
			}
			if tt.stored != "" {
				cluster.ControlPlaneEndpointPort = 6443
			}

			mockDB := &testutil.MockDB{}
			a := &Activities{db: mockDB}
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
			if tt.wantStore {
				mockDB.On("SetClusterControlPlaneEndpoint", mock.Anything, cluster.ID, tt.wantHost, tt.wantPort).Return(nil).Once()
			}

			got, err := a.resolveInfrastructureEndpoint(ctx, cluster)
			mockDB.AssertExpectations(t)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantHost, got.ControlPlaneEndpointHost)
			assert.Equal(t, tt.wantPort, got.ControlPlaneEndpointPort)
		})
	}
}
