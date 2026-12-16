// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvkedeploy

import (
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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/dsx-ai-factory/nvke/cli/internal/installmanifest"
	"github.com/dsx-ai-factory/nvke/cli/internal/nvkedeploy/nvkedeploytest"
)

func TestDeployRefusesOverlapBeforeCredentialsOrHelmfile(t *testing.T) {
	var requests atomic.Int32
	server := nvkedeploytest.NewKubernetesAPI(t, func() { requests.Add(1) })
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
	first := BundleDeployer{Bundle: installmanifest.FetchedBundle{Directory: dir, DeploymentTool: installmanifest.Helmfile}, Kubeconfig: target, Diagnostics: writer}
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

func TestDeployRejectsUnsupportedDeploymentTool(t *testing.T) {
	deployer := BundleDeployer{Bundle: installmanifest.FetchedBundle{Directory: t.TempDir(), DeploymentTool: "argocd"}, Kubeconfig: "unused", Diagnostics: io.Discard}
	require.ErrorContains(t, deployer.Deploy(t.Context()), `unsupported deployment tool "argocd"`)
}

func TestDeployRejectsEmptyKubeconfig(t *testing.T) {
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(kubeconfig, nil, 0o600))
	err := BundleDeployer{Bundle: installmanifest.FetchedBundle{DeploymentTool: installmanifest.Helmfile}, Kubeconfig: kubeconfig, Diagnostics: io.Discard}.Deploy(t.Context())
	require.ErrorContains(t, err, "load stack kubeconfig")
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
