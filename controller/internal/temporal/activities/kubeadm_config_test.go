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
	"go.temporal.io/sdk/testsuite"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/kubeadmconfig"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

func TestKubeadmConfigActivitiesUseTenantClientProvider(t *testing.T) {
	ctx := context.Background()
	cluster := db.Cluster{ID: uuid.New(), Name: "tenant-a"}
	database := &testutil.MockDB{}
	database.On("GetCluster", mock.Anything, cluster.ID).Return(cluster, nil).Times(3)

	tenantClient := newKubeadmConfigTenantClient(t, `apiVersion: kubeadm.k8s.io/v1beta3
kind: ClusterConfiguration
kubernetesVersion: v1.30.9
apiServer:
  extraArgs:
    profiling: "false"
`)
	provider := &fakeTenantClientProvider{tenantClient: tenantClient}
	a := &Activities{db: database, tenantClientProvider: provider}
	input := KubeadmConfigClusterInput{ClusterID: cluster.ID}

	require.NoError(t, a.ValidateEtcdEncryptionKubeadmConfig(ctx, input))
	configAfterValidation := readTenantKubeadmConfig(t, tenantClient)
	assert.NotContains(t, configAfterValidation, "encryption-provider-config")

	mergeResult, err := a.MergeEtcdEncryptionKubeadmConfig(ctx, input)
	require.NoError(t, err)
	assert.True(t, mergeResult.Changed)
	assert.Contains(t, readTenantKubeadmConfig(t, tenantClient), "encryption-provider-config")

	updateResult, err := a.UpdateKubeadmKubernetesVersion(ctx, UpdateKubeadmKubernetesVersionInput{
		ClusterID:         cluster.ID,
		KubernetesVersion: "1.31.4",
	})
	require.NoError(t, err)
	assert.True(t, updateResult.Changed)
	assert.Contains(t, readTenantKubeadmConfig(t, tenantClient), "kubernetesVersion: v1.31.4")

	assert.Equal(t, 3, provider.calls)
	assert.Equal(t, cluster, provider.cluster)
	database.AssertExpectations(t)
}

// RewriteKubeadmExtraArgs removes every flag an earlier snapshot set, not only
// the previous one's, and sets the target snapshot's.
func TestRewriteKubeadmExtraArgsUsesTheSnapshotHistory(t *testing.T) {
	ctx := context.Background()
	snapshotA, snapshotB, snapshotC := uuid.New(), uuid.New(), uuid.New()
	cluster := db.Cluster{ID: uuid.New(), Name: "tenant-a", ControlPlaneConfig: db.ControlPlaneConfig{ConfigurationID: snapshotC}}
	snapshots := []db.ControlPlaneConfiguration{
		{ID: snapshotA, Config: db.ControlPlaneConfigSpec{KubernetesVersion: "v1.36.0", SchedulerExtraArgs: map[string]string{"v": "4"}}},
		{ID: snapshotB, Config: db.ControlPlaneConfigSpec{KubernetesVersion: "v1.36.0", APIServerExtraArgs: map[string]string{"max-requests-inflight": "800"}}},
		{ID: snapshotC, Config: db.ControlPlaneConfigSpec{KubernetesVersion: "v1.36.0", ControllerManagerExtraArgs: map[string]string{"concurrent-deployment-syncs": "10"}}},
	}
	database := &testutil.MockDB{}
	database.On("ListControlPlaneConfigurationsByCluster", mock.Anything, cluster.ID).Return(snapshots, nil).Once()
	database.On("GetCluster", mock.Anything, cluster.ID).Return(cluster, nil)

	// Snapshot B is the one kubeadm-config carries; A's flag was never removed.
	tenantClient := newKubeadmConfigTenantClient(t, `apiVersion: kubeadm.k8s.io/v1beta3
kind: ClusterConfiguration
kubernetesVersion: v1.36.0
apiServer:
  extraArgs:
    max-requests-inflight: "800"
    profiling: "false"
scheduler:
  extraArgs:
    v: "4"
`)
	a := &Activities{db: database, tenantClientProvider: &fakeTenantClientProvider{tenantClient: tenantClient}}

	result, err := a.RewriteKubeadmExtraArgs(ctx, RewriteKubeadmExtraArgsInput{ClusterID: cluster.ID, ConfigurationID: snapshotC})
	require.NoError(t, err)
	assert.True(t, result.Changed)
	got := readTenantKubeadmConfig(t, tenantClient)
	assert.Contains(t, got, `concurrent-deployment-syncs: "10"`)
	assert.Contains(t, got, `profiling: "false"`)
	assert.NotContains(t, got, "max-requests-inflight")
	assert.NotContains(t, got, "v: \"4\"")

	database.AssertExpectations(t)
}

// A run for an older snapshot, still retrying after a newer one became current,
// writes nothing: not its arguments and not its version.
func TestKubeadmConfigActivitiesSkipASupersededSnapshot(t *testing.T) {
	older, current := uuid.New(), uuid.New()
	cluster := db.Cluster{ID: uuid.New(), Name: "tenant-a", ControlPlaneConfig: db.ControlPlaneConfig{ConfigurationID: current}}
	database := &testutil.MockDB{}
	database.On("GetCluster", mock.Anything, cluster.ID).Return(cluster, nil)
	const kubeadmConfig = `apiVersion: kubeadm.k8s.io/v1beta3
kind: ClusterConfiguration
kubernetesVersion: v1.36.1
scheduler:
  extraArgs:
    v: "4"
`
	tenantClient := newKubeadmConfigTenantClient(t, kubeadmConfig)
	a := &Activities{db: database, tenantClientProvider: &fakeTenantClientProvider{tenantClient: tenantClient}}
	env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
	env.RegisterActivity(a)

	value, err := env.ExecuteActivity(a.RewriteKubeadmExtraArgs, RewriteKubeadmExtraArgsInput{ClusterID: cluster.ID, ConfigurationID: older})
	require.NoError(t, err)
	var args RewriteKubeadmExtraArgsResult
	require.NoError(t, value.Get(&args))
	assert.False(t, args.Changed)

	value, err = env.ExecuteActivity(a.UpdateKubeadmKubernetesVersion, UpdateKubeadmKubernetesVersionInput{
		ClusterID: cluster.ID, KubernetesVersion: "v1.36.0", ConfigurationID: older,
	})
	require.NoError(t, err)
	var version UpdateKubeadmKubernetesVersionResult
	require.NoError(t, value.Get(&version))
	assert.False(t, version.Changed)
	assert.Equal(t, kubeadmConfig, readTenantKubeadmConfig(t, tenantClient))
	database.AssertNotCalled(t, "ListControlPlaneConfigurationsByCluster", mock.Anything, mock.Anything)
}

// A run for an older snapshot that passes its first check, and resumes after a
// newer snapshot became current and its run wrote kubeadm-config, writes nothing.
func TestKubeadmConfigActivitiesRecheckBeforeWriting(t *testing.T) {
	older, newer := uuid.New(), uuid.New()
	clusterID := uuid.New()
	clusterOn := func(snapshot uuid.UUID) db.Cluster {
		return db.Cluster{ID: clusterID, Name: "tenant-a", ControlPlaneConfig: db.ControlPlaneConfig{ConfigurationID: snapshot}}
	}
	// The newer snapshot's arguments and version, as its run wrote them.
	const kubeadmConfig = `apiVersion: kubeadm.k8s.io/v1beta3
kind: ClusterConfiguration
kubernetesVersion: v1.36.1
scheduler:
  extraArgs:
    v: "2"
`
	snapshots := []db.ControlPlaneConfiguration{
		{ID: older, Config: db.ControlPlaneConfigSpec{KubernetesVersion: "v1.36.0", SchedulerExtraArgs: map[string]string{"v": "4"}}},
		{ID: newer, Config: db.ControlPlaneConfigSpec{KubernetesVersion: "v1.36.1", SchedulerExtraArgs: map[string]string{"v": "2"}}},
	}

	tests := []struct {
		name     string
		activity func(a *Activities) any
		input    any
	}{
		{
			name:     "arguments",
			activity: func(a *Activities) any { return a.RewriteKubeadmExtraArgs },
			input:    RewriteKubeadmExtraArgsInput{ClusterID: clusterID, ConfigurationID: older},
		},
		{
			name:     "version",
			activity: func(a *Activities) any { return a.UpdateKubeadmKubernetesVersion },
			input:    UpdateKubeadmKubernetesVersionInput{ClusterID: clusterID, KubernetesVersion: "v1.36.0", ConfigurationID: older},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			database := &testutil.MockDB{}
			// The first check sees the older snapshot current; the check after the
			// read sees the newer one.
			database.On("GetCluster", mock.Anything, clusterID).Return(clusterOn(older), nil).Once()
			database.On("GetCluster", mock.Anything, clusterID).Return(clusterOn(newer), nil).Once()
			database.On("ListControlPlaneConfigurationsByCluster", mock.Anything, clusterID).Return(snapshots, nil).Maybe()
			tenantClient := newKubeadmConfigTenantClient(t, kubeadmConfig)
			a := &Activities{db: database, tenantClientProvider: &fakeTenantClientProvider{tenantClient: tenantClient}}
			env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
			env.RegisterActivity(a)

			value, err := env.ExecuteActivity(tt.activity(a), tt.input)
			require.NoError(t, err)
			var result struct{ Changed bool }
			require.NoError(t, value.Get(&result))
			assert.False(t, result.Changed)
			assert.Equal(t, kubeadmConfig, readTenantKubeadmConfig(t, tenantClient))
			database.AssertExpectations(t)
		})
	}
}

func TestValidateEtcdQuotaReadsMirrorPodsAndConfigMapWithOneTenantClient(t *testing.T) {
	ctx := context.Background()
	cluster := db.Cluster{ID: uuid.New(), Name: "tenant-a"}
	nodes := []db.Node{
		{
			ID: uuid.New(), ClusterID: cluster.ID, Name: "cp-0", IP: "192.0.2.10", ControlPlane: true,
			Conditions: db.NodeConditions{Joined: db.Condition{Status: db.ConditionStatusTrue}},
		},
		{
			ID: uuid.New(), ClusterID: cluster.ID, Name: "cp-1", IP: "192.0.2.11", ControlPlane: true,
			Conditions: db.NodeConditions{Joined: db.Condition{Status: db.ConditionStatusTrue}},
		},
	}

	database := &testutil.MockDB{}
	database.On("ListNodes", mock.Anything, mock.MatchedBy(func(filters db.NodeFilters) bool {
		return filters.ClusterID != nil && *filters.ClusterID == cluster.ID &&
			filters.ControlPlane != nil && *filters.ControlPlane
	})).Return(nodes, nil).Once()

	tenantClient := newKubeadmConfigTenantClient(t, `apiVersion: kubeadm.k8s.io/v1beta3
kind: ClusterConfiguration
etcd:
  local:
    dataDir: /var/lib/etcd
    extraArgs:
      quota-backend-bytes: "17179869184"
`)
	for _, node := range nodes {
		require.NoError(t, tenantClient.Create(ctx, etcdMirrorPod(node.Name, "--quota-backend-bytes="+kubeadmconfig.EtcdQuotaBackendBytes)))
	}
	provider := &fakeTenantClientProvider{tenantClient: tenantClient}
	a := &Activities{db: database, tenantClientProvider: provider}

	require.NoError(t, a.validateEtcdQuota(ctx, cluster))
	assert.Equal(t, 1, provider.calls)
	assert.Equal(t, cluster, provider.cluster)
	database.AssertExpectations(t)
}

func TestEtcdQuotaFromPodAcceptsSplitFlag(t *testing.T) {
	pod := etcdMirrorPod("cp-0", "--quota-backend-bytes", kubeadmconfig.EtcdQuotaBackendBytes)
	quota, err := etcdQuotaFromPod(*pod)
	require.NoError(t, err)
	assert.Equal(t, kubeadmconfig.EtcdQuotaBackendBytes, quota)
}

func newKubeadmConfigTenantClient(t *testing.T, clusterConfiguration string) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "kubeadm-config", Namespace: "kube-system"},
		Data:       map[string]string{"ClusterConfiguration": clusterConfiguration},
	}).Build()
}

func readTenantKubeadmConfig(t *testing.T, tenantClient client.Client) string {
	t.Helper()
	var cm corev1.ConfigMap
	require.NoError(t, tenantClient.Get(context.Background(), client.ObjectKey{
		Namespace: "kube-system",
		Name:      "kubeadm-config",
	}, &cm))
	return cm.Data["ClusterConfiguration"]
}

func etcdMirrorPod(nodeName string, args ...string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "etcd-" + nodeName, Namespace: "kube-system"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name:    "etcd",
			Command: []string{"etcd"},
			Args:    args,
		}}},
	}
}
