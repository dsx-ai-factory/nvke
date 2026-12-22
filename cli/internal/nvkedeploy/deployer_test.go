// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvkedeploy

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/dsx-ai-factory/nvke/cli/internal/installmanifest"
	"github.com/dsx-ai-factory/nvke/cli/internal/redact"
)

func TestDeployRejectsItsInputs(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))
	helmfileBundle := installmanifest.FetchedBundle{DeploymentTool: installmanifest.Helmfile}
	for _, tc := range []struct {
		name     string
		deployer BundleDeployer
		want     string
	}{
		{"no kubeconfig", BundleDeployer{Bundle: helmfileBundle, Diagnostics: io.Discard}, "requires an explicit kubeconfig and diagnostics"},
		{"no diagnostics", BundleDeployer{Bundle: helmfileBundle, Kubeconfig: empty}, "requires an explicit kubeconfig and diagnostics"},
		{"unsupported deployment tool", BundleDeployer{Bundle: installmanifest.FetchedBundle{DeploymentTool: "argocd"}, Kubeconfig: empty, Diagnostics: io.Discard}, `unsupported deployment tool "argocd"`},
		{"empty kubeconfig", BundleDeployer{Bundle: helmfileBundle, Kubeconfig: empty, Diagnostics: io.Discard}, "load stack kubeconfig " + empty},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorContains(t, tc.deployer.Deploy(t.Context()), tc.want)
		})
	}
}

func TestDatabaseSecretsOnANewCluster(t *testing.T) {
	ctx := t.Context()
	client := fake.NewClientset()
	require.NoError(t, ensureDatabaseSecrets(ctx, client.CoreV1()))

	require.Equal(t, "postgres", databaseSecretValue(t, client, "postgres", "username"))
	password := databaseSecretValue(t, client, "postgres", "password")
	require.GreaterOrEqual(t, len(password), 26)
	require.Equal(t, password, databaseSecretValue(t, client, "temporal", "postgres-password"))
	require.Contains(t, databaseSecretValue(t, client, "nvke-controller", "database-connection-string"), "postgres://postgres:"+password+"@")
	require.Equal(t, redact.Placeholder, redact.Text(password))

	client.ClearActions()
	require.NoError(t, ensureDatabaseSecrets(ctx, client.CoreV1()))
	requireOnlySecretReads(t, client)
}

func TestDatabaseRetry(t *testing.T) {
	ctx := t.Context()
	password := "operator#secret:@/with+reserved"
	postgresSecret := databaseTestSecret("postgres", map[string][]byte{"username": []byte("postgres"), "password": []byte(password)})
	client := fake.NewClientset(postgresSecret, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "postgres"}})
	interrupted := true
	client.PrependReactor("create", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if interrupted && action.GetNamespace() == "nvke-controller" {
			interrupted = false
			return true, nil, context.Canceled
		}
		return false, nil, nil
	})
	require.ErrorIs(t, ensureDatabaseSecrets(ctx, client.CoreV1()), context.Canceled)

	require.NoError(t, ensureDatabaseSecrets(ctx, client.CoreV1()))
	client.ClearActions()
	require.NoError(t, ensureDatabaseSecrets(ctx, client.CoreV1()))
	requireOnlySecretReads(t, client)
	for _, c := range []struct{ namespace, key, want string }{
		{"postgres", "password", password},
		{"temporal", "postgres-password", password},
		{"nvke-controller", "database-connection-string", "postgres://postgres:operator%23secret%3A%40%2Fwith+reserved@postgres-postgresql.postgres.svc.cluster.local:5432/nvke-controller?sslmode=disable"},
	} {
		require.Equal(t, c.want, databaseSecretValue(t, client, c.namespace, c.key), "%s Secret", c.namespace)
	}
}

func TestDatabaseRejectsConflictingSecrets(t *testing.T) {
	const password = "private-existing-password"
	const foreign = "private-other-password"
	postgresSecret := databaseTestSecret("postgres", map[string][]byte{"username": []byte("postgres"), "password": []byte(password)})
	for _, tc := range []struct {
		name    string
		objects []runtime.Object
		want    string
	}{
		{"postgres Secret with another username", []runtime.Object{databaseTestSecret("postgres", map[string][]byte{"username": []byte(foreign), "password": []byte(password)})}, `key username of Secret postgres/nvke-database is not "postgres"`},
		{"postgres Secret without a password", []runtime.Object{databaseTestSecret("postgres", map[string][]byte{"username": []byte("postgres")})}, "key password of Secret postgres/nvke-database is empty"},
		{"temporal Secret with another password", []runtime.Object{postgresSecret, databaseTestSecret("temporal", map[string][]byte{"postgres-password": []byte(foreign)})}, "key postgres-password of Secret temporal/nvke-database does not match the value derived from Secret postgres/nvke-database"},
		{"controller Secret with another connection string", []runtime.Object{postgresSecret, databaseTestSecret("nvke-controller", map[string][]byte{"database-connection-string": []byte(foreign)})}, "key database-connection-string of Secret nvke-controller/nvke-database does not match"},
		{"missing postgres Secret", []runtime.Object{databaseTestSecret("temporal", map[string][]byte{"postgres-password": []byte(foreign)})}, "missing Secret postgres/nvke-database, the source for existing temporal/nvke-database"},
		{"missing postgres Secret with both derived Secrets", []runtime.Object{
			databaseTestSecret("temporal", map[string][]byte{"postgres-password": []byte(foreign)}),
			databaseTestSecret("nvke-controller", map[string][]byte{"database-connection-string": []byte(foreign)}),
		}, "the source for existing temporal/nvke-database and nvke-controller/nvke-database"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewClientset(tc.objects...)
			err := ensureDatabaseSecrets(t.Context(), client.CoreV1())
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, err.Error(), password)
			require.NotContains(t, err.Error(), foreign)
			requireOnlySecretReads(t, client)
		})
	}
}

func TestDatabaseSecretCreatedByAnotherWriter(t *testing.T) {
	client := fake.NewClientset()
	client.PrependReactor("create", "secrets", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewAlreadyExists(schema.GroupResource{Resource: "secrets"}, databaseSecretName)
	})
	err := ensureDatabaseSecrets(t.Context(), client.CoreV1())
	require.True(t, apierrors.IsAlreadyExists(err), "got %v", err)
}

func requireOnlySecretReads(t *testing.T, client *fake.Clientset) {
	t.Helper()
	for _, action := range client.Actions() {
		if action.GetResource().Resource == "secrets" {
			require.Equal(t, "get", action.GetVerb())
		}
	}
}

func databaseSecretValue(t *testing.T, client *fake.Clientset, namespace, key string) string {
	t.Helper()
	secret, err := client.CoreV1().Secrets(namespace).Get(t.Context(), databaseSecretName, metav1.GetOptions{})
	require.NoError(t, err)
	return string(secret.Data[key])
}

func databaseTestSecret(namespace string, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "nvke-database", Namespace: namespace}, Data: data}
}
