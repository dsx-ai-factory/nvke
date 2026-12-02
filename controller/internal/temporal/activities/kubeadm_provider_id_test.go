// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/dsx-ai-factory/nvke/controller/internal/agent/agenttest"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

// errMachineReadFailed is the Machine read failure the failure tests inject and expect back.
var errMachineReadFailed = errors.New("management API unavailable")

func TestKubeadmInitPassesMachineProviderID(t *testing.T) {
	tests := []struct {
		name       string
		providerID string
		disabled   bool
		wantFlag   string
	}{
		{name: "Machine provider ID reaches the kubelet", providerID: "docker:////cp-0", wantFlag: "docker:////cp-0"},
		{name: "no provider ID leaves the flag out"},
		{name: "setting off leaves the flag out", providerID: "docker:////cp-0", disabled: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster, initialNode, nodeSet, nodePool := snapshotInitRecords()
			cluster.ProviderType = db.ProviderTypeCAPI
			database := snapshotInitDatabase(cluster, initialNode, nodeSet, nodePool)
			allowRepeatedNodeContext(database, nodeSet, nodePool)
			agent := &snapshotWiringAgent{FakeClient: &agenttest.FakeClient{}, initStatus: true}
			a := providerIDActivities(t, database, agent, nil, providerIDMachine(initialNode.Name, tt.providerID))
			a.cfg.KubeletProviderIDEnabled = !tt.disabled

			require.NoError(t, executeSnapshotInit(t, a, KubeadmInitInput{ClusterID: cluster.ID, InitialNodeID: initialNode.ID}))

			assertProviderIDFlag(t, requireSingleInitRequest(t, agent).GetInitConfig(), tt.wantFlag)
		})
	}
}

func TestKubeadmJoinPassesMachineProviderID(t *testing.T) {
	cluster, joiningNode, joinedNode, nodeSet, nodePool := snapshotJoinRecords()
	cluster.ProviderType = db.ProviderTypeCAPI
	// A worker join: the provider ID path is the same, and it needs no tenant client.
	joiningNode.ControlPlane = false
	nodePool.ControlPlane = false
	database := snapshotJoinDatabase(cluster, joiningNode, joinedNode, nodeSet, nodePool)
	allowRepeatedNodeContext(database, nodeSet, nodePool)
	agent := &snapshotWiringAgent{FakeClient: &agenttest.FakeClient{}, joinStatus: true}
	a := providerIDActivities(t, database, agent, nil, providerIDMachine(joiningNode.Name, "docker:////cp-1"))

	require.NoError(t, executeSnapshotJoin(t, a, joiningNode))

	assertProviderIDFlag(t, requireSingleJoinRequest(t, agent).GetJoinConfig(), "docker:////cp-1")
}

func TestKubeadmJoinStopsBeforeNodeAgentCallsWhenMachineReadFails(t *testing.T) {
	cluster, joiningNode, _, nodeSet, nodePool := snapshotJoinRecords()
	cluster.ProviderType = db.ProviderTypeCAPI
	database := &testutil.MockDB{MockTx: snapshotAdmissionTx(cluster, joiningNode)}
	database.On("RunInTx", mock.Anything, mock.Anything).Return(nil).Once()
	database.On("GetCluster", mock.Anything, cluster.ID).Return(cluster, nil).Once()
	allowRepeatedNodeContext(database, nodeSet, nodePool)
	agent := &snapshotWiringAgent{FakeClient: &agenttest.FakeClient{}, joinStatus: true}
	failMachineGet := &interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if _, ok := obj.(*clusterv1.Machine); ok {
				return errMachineReadFailed
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}
	a := providerIDActivities(t, database, agent, failMachineGet)

	// Temporal wraps activity errors, so match the message of the Machine read failure.
	require.ErrorContains(t, executeSnapshotJoin(t, a, joiningNode), errMachineReadFailed.Error())

	assert.Empty(t, agent.joinRequests)
	database.AssertNotCalled(t, "ListNodes", mock.Anything, mock.Anything)
}

func TestKubeadmInitStopsBeforeInitWhenMachineReadFails(t *testing.T) {
	cluster, initialNode, nodeSet, nodePool := snapshotInitRecords()
	cluster.ProviderType = db.ProviderTypeCAPI
	database := snapshotInitDatabase(cluster, initialNode, nodeSet, nodePool)
	allowRepeatedNodeContext(database, nodeSet, nodePool)
	agent := &snapshotWiringAgent{FakeClient: &agenttest.FakeClient{}, initStatus: true}
	failMachineGet := &interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if _, ok := obj.(*clusterv1.Machine); ok {
				return errMachineReadFailed
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}
	a := providerIDActivities(t, database, agent, failMachineGet)

	require.ErrorContains(t, executeSnapshotInit(t, a, KubeadmInitInput{ClusterID: cluster.ID, InitialNodeID: initialNode.ID}),
		errMachineReadFailed.Error())

	assert.Empty(t, agent.initRequests)
}

// providerIDActivities is snapshotActivities with Cluster API types in the client scheme
// and kubeletProviderIDEnabled on.
func providerIDActivities(
	t *testing.T,
	database *testutil.MockDB,
	agent *snapshotWiringAgent,
	funcs *interceptor.Funcs,
	objects ...ctrlclient.Object,
) *Activities {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, clusterv1.AddToScheme(scheme))
	builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...)
	if funcs != nil {
		builder = builder.WithInterceptorFuncs(*funcs)
	}
	cfg := snapshotSharedConfig()
	cfg.KubeletProviderIDEnabled = true
	a := snapshotActivities(database, agent, cfg)
	a.k8sClient = builder.Build()
	return a
}

func providerIDMachine(name, providerID string) *clusterv1.Machine {
	return &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: snapshotSharedConfig().ManagementNamespaceOrDefault()},
		Spec:       clusterv1.MachineSpec{ClusterName: "snapshot-cluster", ProviderID: providerID},
	}
}

// allowRepeatedNodeContext lets the Cluster API container-mode check resolve the node context again.
func allowRepeatedNodeContext(database *testutil.MockDB, nodeSet db.NodeSet, nodePool db.NodePool) {
	database.On("GetNodeSet", mock.Anything, nodeSet.ID).Return(nodeSet, nil).Maybe()
	database.On("GetNodePool", mock.Anything, nodePool.ID).Return(nodePool, nil).Maybe()
}

func assertProviderIDFlag(t *testing.T, rendered, providerID string) {
	t.Helper()
	if providerID == "" {
		assert.NotContains(t, rendered, "provider-id")
		return
	}
	assert.Contains(t, rendered, "provider-id")
	assert.Contains(t, rendered, providerID)
}
