// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kubeadmconfig

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	renderer "github.com/dsx-ai-factory/nvke/agent/pkg/kubeadmconfig"
)

func kubeadmConfigCM(clusterConfig string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: kubeadmConfigName, Namespace: kubeadmConfigNamespace},
		Data:       map[string]string{clusterConfigKey: clusterConfig},
	}
}

func readClusterConfig(t *testing.T, c client.Client) string {
	t.Helper()
	var cm corev1.ConfigMap
	require.NoError(t, c.Get(context.Background(),
		client.ObjectKey{Namespace: kubeadmConfigNamespace, Name: kubeadmConfigName}, &cm))
	return cm.Data[clusterConfigKey]
}

func TestEnsureOIDCInClusterConfiguration_MergesAndWritesBack(t *testing.T) {
	const v1beta3 = `apiVersion: kubeadm.k8s.io/v1beta3
kind: ClusterConfiguration
apiServer:
  extraArgs:
    profiling: "false"
`
	c := fake.NewClientBuilder().WithObjects(kubeadmConfigCM(v1beta3)).Build()

	changed, err := EnsureOIDCInClusterConfiguration(context.Background(), c)
	require.NoError(t, err)
	assert.True(t, changed, "a cluster missing OIDC settings must be updated")

	// The persisted ClusterConfiguration now carries the OIDC arg + volume, and
	// the v1beta3 map shape is preserved.
	updated := readClusterConfig(t, c)
	merged, _, err := renderer.MergeOIDCIntoClusterConfiguration([]byte(v1beta3))
	require.NoError(t, err)
	assert.Equal(t, string(merged), updated)
}

func TestEnsureOIDCInClusterConfiguration_IdempotentNoOp(t *testing.T) {
	const base = `apiVersion: kubeadm.k8s.io/v1beta4
kind: ClusterConfiguration
apiServer:
  extraArgs:
  - name: profiling
    value: "false"
`
	already, _, err := renderer.MergeOIDCIntoClusterConfiguration([]byte(base))
	require.NoError(t, err)

	c := fake.NewClientBuilder().WithObjects(kubeadmConfigCM(string(already))).Build()

	changed, err := EnsureOIDCInClusterConfiguration(context.Background(), c)
	require.NoError(t, err)
	assert.False(t, changed, "a cluster already carrying OIDC settings must not be rewritten")
	assert.Equal(t, string(already), readClusterConfig(t, c), "ConfigMap must be untouched on a no-op")
}

func TestEnsureOIDCInClusterConfiguration_Errors(t *testing.T) {
	t.Run("missing kubeadm-config ConfigMap", func(t *testing.T) {
		c := fake.NewClientBuilder().Build()
		changed, err := EnsureOIDCInClusterConfiguration(context.Background(), c)
		require.Error(t, err)
		assert.False(t, changed)
	})
	t.Run("missing ClusterConfiguration key", func(t *testing.T) {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: kubeadmConfigName, Namespace: kubeadmConfigNamespace},
			Data:       map[string]string{"OtherKey": "x"},
		}
		c := fake.NewClientBuilder().WithObjects(cm).Build()
		changed, err := EnsureOIDCInClusterConfiguration(context.Background(), c)
		require.Error(t, err)
		assert.False(t, changed)
	})
	t.Run("malformed ClusterConfiguration", func(t *testing.T) {
		c := fake.NewClientBuilder().WithObjects(kubeadmConfigCM("apiServer: [not-a-mapping")).Build()
		changed, err := EnsureOIDCInClusterConfiguration(context.Background(), c)
		require.Error(t, err)
		assert.False(t, changed)
	})
}

func TestValidateAndEnsureEncryptionInClusterConfiguration(t *testing.T) {
	const base = `apiVersion: kubeadm.k8s.io/v1beta3
kind: ClusterConfiguration
apiServer:
  extraArgs:
    profiling: "false"
`
	c := fake.NewClientBuilder().WithObjects(kubeadmConfigCM(base)).Build()

	require.NoError(t, ValidateEncryptionInClusterConfiguration(context.Background(), c))
	assert.Equal(t, base, readClusterConfig(t, c), "validation must not update the ConfigMap")

	changed, err := EnsureEncryptionInClusterConfiguration(context.Background(), c)
	require.NoError(t, err)
	assert.True(t, changed)

	merged, _, err := renderer.MergeEncryptionIntoClusterConfiguration([]byte(base))
	require.NoError(t, err)
	assert.Equal(t, string(merged), readClusterConfig(t, c))

	changed, err = EnsureEncryptionInClusterConfiguration(context.Background(), c)
	require.NoError(t, err)
	assert.False(t, changed)
}

func TestEtcdQuotaInClusterConfiguration(t *testing.T) {
	const config = `apiVersion: kubeadm.k8s.io/v1beta4
kind: ClusterConfiguration
etcd:
  local:
    dataDir: /var/lib/etcd
    extraArgs:
    - name: quota-backend-bytes
      value: "17179869184"
`
	c := fake.NewClientBuilder().WithObjects(kubeadmConfigCM(config)).Build()

	quota, err := EtcdQuotaInClusterConfiguration(context.Background(), c)
	require.NoError(t, err)
	assert.Equal(t, EtcdQuotaBackendBytes, quota)
}

func TestEnsureKubernetesVersionInClusterConfiguration(t *testing.T) {
	const config = `apiVersion: kubeadm.k8s.io/v1beta3
kind: ClusterConfiguration
kubernetesVersion: v1.30.9
`
	c := fake.NewClientBuilder().WithObjects(kubeadmConfigCM(config)).Build()

	changed, err := EnsureKubernetesVersionInClusterConfiguration(context.Background(), c, "1.31.4", nil)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Contains(t, readClusterConfig(t, c), "kubernetesVersion: v1.31.4")

	changed, err = EnsureKubernetesVersionInClusterConfiguration(context.Background(), c, "v1.31.4", nil)
	require.NoError(t, err)
	assert.False(t, changed)
}

// Snapshot A's rewrite passes its guard and stalls before it writes. Snapshot B
// reverts to the arguments kubeadm-config already holds, and its rewrite
// finishes. A's write must then fail, not replace B's arguments with A's.
func TestEnsureOperatorExtraArgsFencesAStalledWrite(t *testing.T) {
	ctx := context.Background()
	const snapshotP, snapshotA, snapshotB = "snapshot-p", "snapshot-a", "snapshot-b"
	cm := kubeadmConfigCM(`apiVersion: kubeadm.k8s.io/v1beta3
kind: ClusterConfiguration
kubernetesVersion: v1.36.0
scheduler:
  extraArgs:
    v: "4"
`)
	cm.Annotations = map[string]string{ConfigurationAnnotation: snapshotP}
	c := fake.NewClientBuilder().WithObjects(cm).Build()

	argsP := ExtraArgs{Scheduler: map[string]string{"v": "4"}}
	argsA := ExtraArgs{Scheduler: map[string]string{"v": "2"}}
	stalledA := func(ctx context.Context) (bool, error) {
		changed, err := EnsureOperatorExtraArgsInClusterConfiguration(ctx, c, "v1.36.0", argsP, []ExtraArgs{argsP, argsA}, nil, snapshotB)
		require.NoError(t, err)
		assert.False(t, changed, "B's arguments are already in kubeadm-config")
		return true, nil
	}

	_, err := EnsureOperatorExtraArgsInClusterConfiguration(ctx, c, "v1.36.0", argsA, []ExtraArgs{argsP}, stalledA, snapshotA)
	require.Error(t, err)
	assert.True(t, apierrors.IsConflict(err), "A's write fails its resourceVersion check: %v", err)

	// A's retry finds B current and writes nothing.
	superseded := func(context.Context) (bool, error) { return false, nil }
	changed, err := EnsureOperatorExtraArgsInClusterConfiguration(ctx, c, "v1.36.0", argsA, []ExtraArgs{argsP}, superseded, snapshotA)
	require.NoError(t, err)
	assert.False(t, changed)

	var got corev1.ConfigMap
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cm), &got))
	assert.Contains(t, got.Data[clusterConfigKey], `v: "4"`)
	assert.Equal(t, snapshotB, got.Annotations[ConfigurationAnnotation])
}
