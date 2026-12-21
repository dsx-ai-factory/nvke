// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvkedeploy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	coordv1 "k8s.io/api/coordination/v1"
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
	require.NoError(t, nvkedeploytest.WriteKubeconfig(kubeconfig, nvkedeploytest.ServeKubernetesAPI(t, func() {})))
	var output bytes.Buffer
	deployer := BundleDeployer{
		Bundle:      UnpackedBundle{Directory: t.TempDir(), deploymentTool: "helmfile"},
		Kubeconfig:  kubeconfig,
		Diagnostics: &output,
	}
	require.NoError(t, deployer.Deploy(t.Context()))
	require.Equal(t, "connecting with "+redact.Placeholder+"\nstopped at postgres://postgres:"+redact.Placeholder+"@db/nvke", output.String())
}

func TestDeployRefusesOverlapBeforeCredentialsOrHelmfile(t *testing.T) {
	var requests atomic.Int32
	server := nvkedeploytest.ServeKubernetesAPI(t, func() { requests.Add(1) })
	dir := t.TempDir()
	target := filepath.Join(dir, "kubeconfig")
	require.NoError(t, nvkedeploytest.WriteKubeconfig(target, server))
	t.Setenv("PATH", dir)
	logPath := filepath.Join(dir, "syncs")
	t.Setenv("SYNC_LOG", logPath)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "helmfile"), []byte("#!/bin/sh\necho sync >> \"$SYNC_LOG\"\necho running\n"), 0o700))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	output, writer := io.Pipe()
	defer output.Close()
	first := BundleDeployer{Bundle: UnpackedBundle{Directory: dir, deploymentTool: "helmfile"}, Kubeconfig: target, Diagnostics: writer}
	done := make(chan error, 1)
	go func() {
		err := first.Deploy(ctx)
		_ = writer.CloseWithError(err)
		done <- err
	}()
	// Read one byte, leaving Helmfile's output blocked until after the contender returns.
	_, err := io.ReadFull(output, make([]byte, 1))
	require.NoError(t, err)
	contender := first
	contender.Diagnostics = io.Discard
	before := requests.Load()
	require.ErrorContains(t, contender.Deploy(ctx), "an NVKE install is already running on this cluster")
	require.EqualValues(t, 1, requests.Load()-before, "contender should only read the Lease")
	syncs, err := os.ReadFile(logPath)
	require.NoError(t, err)
	require.Equal(t, "sync\n", string(syncs))

	_, err = io.Copy(io.Discard, output)
	require.NoError(t, err)
	require.NoError(t, <-done)
	require.NoError(t, contender.Deploy(ctx))
	syncs, err = os.ReadFile(logPath)
	require.NoError(t, err)
	require.Equal(t, "sync\nsync\n", string(syncs))
}

func TestDeployRetriesAfterAFailedSync(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "kubeconfig")
	// The API rejects a credential write, so both deploys use the existing credentials.
	require.NoError(t, nvkedeploytest.WriteKubeconfig(target, nvkedeploytest.ServeKubernetesAPI(t, func() {})))
	t.Setenv("PATH", dir)
	marker := filepath.Join(dir, "failed-once")
	t.Setenv("MARKER", marker)
	script := "#!/bin/sh\nif [ ! -e \"$MARKER\" ]; then : > \"$MARKER\"; exit 1; fi\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "helmfile"), []byte(script), 0o700))
	deployer := BundleDeployer{Bundle: UnpackedBundle{Directory: dir, deploymentTool: "helmfile"}, Kubeconfig: target, Diagnostics: io.Discard}

	require.ErrorContains(t, deployer.Deploy(t.Context()), "sync Helmfile")
	require.FileExists(t, marker)
	require.NoError(t, deployer.Deploy(t.Context()), "a failed deploy releases the Lease")
}

func TestDeployLeaseConcurrentClaim(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("create", "leases", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewAlreadyExists(coordv1.Resource("leases"), deployLeaseName)
	})
	err := withDeployLease(t.Context(), client.CoordinationV1().Leases(metav1.NamespaceSystem), func(context.Context) error {
		t.Fatal("deploy started after another claimant created the Lease")
		return nil
	})
	require.ErrorIs(t, err, errDeployBusy)
}

func TestDeployLeaseRenewsThroughShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := fake.NewSimpleClientset()
		leases := client.CoordinationV1().Leases(metav1.NamespaceSystem)
		parent, cancel := context.WithCancel(t.Context())
		defer cancel()
		err := withDeployLease(parent, leases, func(ctx context.Context) error {
			cancel()
			<-ctx.Done()
			time.Sleep(2 * leaseDuration)
			synctest.Wait()
			live, err := leases.Get(t.Context(), deployLeaseName, metav1.GetOptions{})
			require.NoError(t, err)
			require.LessOrEqual(t, time.Since(live.Spec.RenewTime.Time), renewInterval)
			_, err = acquireDeployLease(t.Context(), leases)
			require.ErrorIs(t, err, errDeployBusy)
			return ctx.Err()
		})
		require.ErrorIs(t, err, context.Canceled)
		_, err = leases.Get(t.Context(), deployLeaseName, metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err))
	})
}

// expiredDeployLease returns a Lease that the holder "old" stopped renewing two terms ago.
func expiredDeployLease() *coordv1.Lease {
	old := metav1.NewMicroTime(time.Now().Add(-2 * leaseDuration))
	return &coordv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: deployLeaseName, Namespace: metav1.NamespaceSystem, ResourceVersion: "5"},
		Spec:       coordv1.LeaseSpec{HolderIdentity: new("old"), RenewTime: &old, LeaseDurationSeconds: new(int32(leaseDuration / time.Second))},
	}
}

func TestDeployLeaseTakeover(t *testing.T) {
	for _, renewedWhileObserving := range []bool{false, true} {
		name := "expired"
		if renewedWhileObserving {
			name = "renewed"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				client := fake.NewSimpleClientset(expiredDeployLease())
				client.PrependReactor("update", "leases", func(action clienttesting.Action) (bool, runtime.Object, error) {
					update := action.(clienttesting.UpdateAction).GetObject().(*coordv1.Lease)
					require.Equal(t, "5", update.ResourceVersion)
					if renewedWhileObserving {
						return true, nil, apierrors.NewConflict(coordv1.Resource("leases"), deployLeaseName, errors.New("changed"))
					}
					return false, nil, nil
				})
				leases := client.CoordinationV1().Leases(metav1.NamespaceSystem)
				lease, err := acquireDeployLease(t.Context(), leases)
				require.GreaterOrEqual(t, time.Since(start), leaseDuration)
				if renewedWhileObserving {
					require.ErrorIs(t, err, errDeployBusy)
					return
				}
				require.NoError(t, err)
				require.NotEqual(t, "old", *lease.Spec.HolderIdentity)
				require.Equal(t, time.Now(), lease.Spec.RenewTime.Time)
			})
		})
	}
}

func TestDeployLeaseLossCancelsWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := fake.NewSimpleClientset()
		leases := client.CoordinationV1().Leases(metav1.NamespaceSystem)
		// Simulate an operator replacing the Lease while Helmfile runs.
		client.PrependReactor("update", "leases", func(action clienttesting.Action) (bool, runtime.Object, error) {
			replacement := action.(clienttesting.UpdateAction).GetObject().(*coordv1.Lease).DeepCopy()
			replacement.Spec.HolderIdentity = new("replacement")
			if err := client.Tracker().Update(action.GetResource(), replacement, action.GetNamespace()); err != nil {
				return true, nil, err
			}
			return true, nil, apierrors.NewConflict(coordv1.Resource("leases"), deployLeaseName, errors.New("replaced"))
		})
		err := withDeployLease(t.Context(), leases, func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		})
		require.ErrorContains(t, err, "lost install Lease")
		current, err := leases.Get(t.Context(), deployLeaseName, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "replacement", *current.Spec.HolderIdentity)
	})
}

func TestDeployLeaseDeletionCancelsWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		leases := fake.NewSimpleClientset().CoordinationV1().Leases(metav1.NamespaceSystem)
		start := time.Now()
		err := withDeployLease(t.Context(), leases, func(ctx context.Context) error {
			require.NoError(t, leases.Delete(ctx, deployLeaseName, metav1.DeleteOptions{}))
			<-ctx.Done()
			return ctx.Err()
		})
		require.ErrorContains(t, err, "lost install Lease")
		require.Less(t, time.Since(start), leaseDuration/2, "a missing Lease must not wait for the renewal deadline")
	})
}

func TestDeployLeaseRenewalSurvivesLostResponses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := fake.NewSimpleClientset()
		leases := client.CoordinationV1().Leases(metav1.NamespaceSystem)
		updates := 0
		committed := ""
		client.PrependReactor("update", "leases", func(action clienttesting.Action) (bool, runtime.Object, error) {
			updates++
			update := action.(clienttesting.UpdateAction).GetObject().(*coordv1.Lease).DeepCopy()
			if committed != "" {
				require.Equal(t, committed, update.ResourceVersion, "a renewal must start from the server's copy")
			}
			if updates%2 == 0 {
				committed = ""
				return false, nil, nil
			}
			// The server commits every other renewal and the response is lost.
			committed = fmt.Sprintf("lost-%d", updates)
			update.ResourceVersion = committed
			require.NoError(t, client.Tracker().Update(action.GetResource(), update, action.GetNamespace()))
			return true, nil, apierrors.NewTimeoutError("response lost", 0)
		})
		err := withDeployLease(t.Context(), leases, func(ctx context.Context) error {
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-time.After(2 * leaseDuration):
				return nil
			}
		})
		require.NoError(t, err)
		require.Greater(t, updates, 4)
	})
}

func TestDeployLeaseAcquireCleansUpAfterFailedWrite(t *testing.T) {
	tests := []struct {
		name      string
		takeover  bool
		committed bool
	}{
		{name: "create commits without a response", committed: true},
		{name: "takeover commits without a response", takeover: true, committed: true},
		{name: "takeover is rejected", takeover: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := fake.NewSimpleClientset()
				verb := "create"
				if tt.takeover {
					client = fake.NewSimpleClientset(expiredDeployLease())
					verb = "update"
				}
				client.PrependReactor(verb, "leases", func(action clienttesting.Action) (bool, runtime.Object, error) {
					if tt.committed {
						written := action.(clienttesting.CreateAction).GetObject()
						if tt.takeover {
							require.NoError(t, client.Tracker().Update(action.GetResource(), written, action.GetNamespace()))
						} else {
							require.NoError(t, client.Tracker().Create(action.GetResource(), written, action.GetNamespace()))
						}
					}
					return true, nil, apierrors.NewTimeoutError("response lost", 0)
				})
				leases := client.CoordinationV1().Leases(metav1.NamespaceSystem)
				_, err := acquireDeployLease(t.Context(), leases)
				require.Error(t, err)
				require.NotErrorIs(t, err, errDeployBusy)
				current, err := leases.Get(t.Context(), deployLeaseName, metav1.GetOptions{})
				if tt.committed {
					require.True(t, apierrors.IsNotFound(err))
					return
				}
				require.NoError(t, err)
				require.Equal(t, "old", *current.Spec.HolderIdentity)
			})
		})
	}
}

func TestDeployLeaseRenewalDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := fake.NewSimpleClientset()
		leases := client.CoordinationV1().Leases(metav1.NamespaceSystem)
		client.PrependReactor("update", "leases", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewServiceUnavailable("temporary outage")
		})
		start := time.Now()
		err := withDeployLease(t.Context(), leases, func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		})
		require.ErrorContains(t, err, "renewal deadline")
		require.Greater(t, time.Since(start), renewInterval)
		require.Less(t, time.Since(start), leaseDuration)
	})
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
