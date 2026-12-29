// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvkedeploy

import (
	"bytes"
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

	"github.com/dsx-ai-factory/nvke/cli/internal/helmfile"
	"github.com/dsx-ai-factory/nvke/cli/internal/helmfile/helmfiletest"
	"github.com/dsx-ai-factory/nvke/cli/internal/nvkedeploy/nvkedeploytest"
	"github.com/dsx-ai-factory/nvke/cli/internal/redact"
)

func TestUnpackBundleSelectsTheDeploymentTool(t *testing.T) {
	archive := helmfiletest.BundleArchive(t, helmfiletest.BundleMembers("chart")...)
	for _, tc := range []struct {
		name, bundleType, tool string
		archive                []byte
		want                   string
	}{
		{name: "seed bundle with helmfile", bundleType: "seed", tool: "helmfile", archive: archive},
		{name: "management-plane bundle with helmfile", bundleType: "management-plane", tool: "helmfile", archive: archive},
		{name: "helmfile rejects the archive", bundleType: "seed", tool: "helmfile", archive: []byte("not an archive"), want: "gzip"},
		{
			name: "tool that a seed bundle does not support", bundleType: "seed", tool: "argocd", archive: archive,
			want: `unsupported deployment tool "argocd" for a seed bundle, expected one of ["helmfile"]`,
		},
		{
			name: "unknown bundle type", bundleType: "tenant", tool: "helmfile", archive: archive,
			want: `unsupported deployment tool "helmfile" for a tenant bundle`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "seed")
			bundle, err := UnpackBundle(t.Context(), tc.bundleType, tc.tool, tc.archive, dir)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				require.NoDirExists(t, dir)
				return
			}
			require.NoError(t, err)
			require.Equal(t, UnpackedBundle{Directory: dir, deploymentTool: "helmfile", Components: []string{"postgres"}}, bundle)
			require.FileExists(t, filepath.Join(dir, helmfile.Entrypoint))
		})
	}
}

func TestSetValuesSelectsTheDeploymentTool(t *testing.T) {
	archive := helmfiletest.BundleArchive(t, helmfiletest.BundleMembers("chart")...)
	bundle, err := UnpackBundle(t.Context(), "seed", "helmfile", archive, filepath.Join(t.TempDir(), "seed"))
	require.NoError(t, err)
	values := map[string]map[string]any{"temporal": {"server.replicaCount": 3}}
	require.ErrorContains(t, bundle.SetValues(values), `the bundle has no release "temporal"`)
	bundle.deploymentTool = "argocd"
	require.ErrorContains(t, bundle.SetValues(values), `unsupported deployment tool "argocd"`)
}

func TestDeployRejectsItsInputs(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))
	helmfileBundle := UnpackedBundle{deploymentTool: "helmfile"}
	for _, tc := range []struct {
		name     string
		deployer BundleDeployer
		want     string
	}{
		{"no unpacked bundle", BundleDeployer{Kubeconfig: empty, Diagnostics: io.Discard}, "requires an unpacked bundle"},
		{"no kubeconfig", BundleDeployer{Bundle: helmfileBundle, Diagnostics: io.Discard}, "requires an unpacked bundle"},
		{"no diagnostics", BundleDeployer{Bundle: helmfileBundle, Kubeconfig: empty}, "requires an unpacked bundle"},
		{"empty kubeconfig", BundleDeployer{Bundle: helmfileBundle, Kubeconfig: empty, Diagnostics: io.Discard}, "load stack kubeconfig " + empty},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorContains(t, tc.deployer.Deploy(t.Context()), tc.want)
		})
	}
}

func TestSyncRejectsAnUnsupportedDeploymentTool(t *testing.T) {
	err := UnpackedBundle{deploymentTool: "argocd"}.sync(t.Context(), "kubeconfig", io.Discard)
	require.ErrorContains(t, err, `unsupported deployment tool "argocd", expected "helmfile"`)
}

func TestDeployMasksTheDatabasePasswordInToolOutput(t *testing.T) {
	tools := t.TempDir()
	// The last line has no newline.
	script := "#!/bin/sh\nprintf 'connecting with example-password\\nstopped at postgres://postgres:other@db/nvke'\n"
	require.NoError(t, os.WriteFile(filepath.Join(tools, "helmfile"), []byte(script), 0o700))
	t.Setenv("PATH", tools)
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, nvkedeploytest.WriteKubeconfig(kubeconfig, nvkedeploytest.ServeKubernetesAPI(t)))
	var output bytes.Buffer
	deployer := BundleDeployer{
		Bundle:      UnpackedBundle{Directory: t.TempDir(), deploymentTool: "helmfile"},
		Kubeconfig:  kubeconfig,
		Diagnostics: &output,
	}
	require.NoError(t, deployer.Deploy(t.Context()))
	require.Equal(t, "connecting with "+redact.Placeholder+"\nstopped at postgres://postgres:"+redact.Placeholder+"@db/nvke", output.String())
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

func TestUpstreamCASecret(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "ca.key")
	require.NoError(t, os.WriteFile(certFile, []byte("example-certificate"), 0o600))
	require.NoError(t, os.WriteFile(keyFile, []byte("example-key"), 0o600))
	client := fake.NewClientset()
	require.NoError(t, applyUpstreamCASecret(ctx, client.CoreV1(), certFile, keyFile))

	secret, err := client.CoreV1().Secrets("spire-server").Get(ctx, "spiffe-upstream-ca", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, map[string][]byte{
		"tls.crt": []byte("example-certificate"), "tls.key": []byte("example-key"), "bundle.crt": []byte("example-certificate"),
	}, secret.Data)

	// A later deploy takes the CA that the operator names then.
	require.NoError(t, os.WriteFile(certFile, []byte("example-renewed-certificate"), 0o600))
	require.NoError(t, applyUpstreamCASecret(ctx, client.CoreV1(), certFile, keyFile))
	secret, err = client.CoreV1().Secrets("spire-server").Get(ctx, "spiffe-upstream-ca", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "example-renewed-certificate", string(secret.Data["bundle.crt"]))

	require.ErrorIs(t, applyUpstreamCASecret(ctx, client.CoreV1(), certFile, filepath.Join(dir, "missing.key")), os.ErrNotExist)
}
