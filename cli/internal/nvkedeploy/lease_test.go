// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvkedeploy

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	coordv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func TestInstallLeaseConcurrentClaim(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("create", "leases", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewAlreadyExists(schema.GroupResource{Resource: "leases"}, installLeaseName)
	})
	err := withInstallLease(t.Context(), client.CoordinationV1().Leases(metav1.NamespaceSystem), func(context.Context) error {
		t.Fatal("installation started after another claimant created the Lease")
		return nil
	})
	require.ErrorIs(t, err, errInstallBusy)
}

func TestInstallLeaseRenewsThroughShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := fake.NewSimpleClientset()
		leases := client.CoordinationV1().Leases(metav1.NamespaceSystem)
		parent, cancel := context.WithCancel(t.Context())
		defer cancel()
		err := withInstallLease(parent, leases, func(ctx context.Context) error {
			cancel()
			<-ctx.Done()
			time.Sleep(2 * leaseDuration)
			synctest.Wait()
			live, err := leases.Get(t.Context(), installLeaseName, metav1.GetOptions{})
			require.NoError(t, err)
			require.LessOrEqual(t, time.Since(live.Spec.RenewTime.Time), renewInterval)
			_, err = acquireInstallLease(t.Context(), leases)
			require.ErrorIs(t, err, errInstallBusy)
			return ctx.Err()
		})
		require.ErrorIs(t, err, context.Canceled)
		_, err = leases.Get(t.Context(), installLeaseName, metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err))
	})
}

func TestInstallLeaseTakeover(t *testing.T) {
	for _, renewedWhileObserving := range []bool{false, true} {
		name := "expired"
		if renewedWhileObserving {
			name = "renewed"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				old := metav1.NewMicroTime(start.Add(-2 * leaseDuration))
				client := fake.NewSimpleClientset(&coordv1.Lease{
					ObjectMeta: metav1.ObjectMeta{Name: installLeaseName, Namespace: metav1.NamespaceSystem, ResourceVersion: "5"},
					Spec:       coordv1.LeaseSpec{HolderIdentity: new("old"), RenewTime: &old, LeaseDurationSeconds: new(int32(leaseDuration / time.Second))},
				})
				client.PrependReactor("update", "leases", func(action clienttesting.Action) (bool, runtime.Object, error) {
					update := action.(clienttesting.UpdateAction).GetObject().(*coordv1.Lease)
					require.Equal(t, "5", update.ResourceVersion)
					if renewedWhileObserving {
						return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "leases"}, installLeaseName, errors.New("changed"))
					}
					return false, nil, nil
				})
				leases := client.CoordinationV1().Leases(metav1.NamespaceSystem)
				lease, err := acquireInstallLease(t.Context(), leases)
				require.GreaterOrEqual(t, time.Since(start), leaseDuration)
				if renewedWhileObserving {
					require.ErrorIs(t, err, errInstallBusy)
					return
				}
				require.NoError(t, err)
				require.NotEqual(t, "old", *lease.Spec.HolderIdentity)
				require.Equal(t, time.Now(), lease.Spec.RenewTime.Time)
			})
		})
	}
}

func TestInstallLeaseLossCancelsWork(t *testing.T) {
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
			return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "leases"}, installLeaseName, errors.New("replaced"))
		})
		err := withInstallLease(t.Context(), leases, func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		})
		require.ErrorContains(t, err, "lost install Lease")
		current, err := leases.Get(t.Context(), installLeaseName, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "replacement", *current.Spec.HolderIdentity)
	})
}

func TestInstallLeaseRenewalDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := fake.NewSimpleClientset()
		leases := client.CoordinationV1().Leases(metav1.NamespaceSystem)
		client.PrependReactor("update", "leases", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewServiceUnavailable("temporary outage")
		})
		start := time.Now()
		err := withInstallLease(t.Context(), leases, func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		})
		require.ErrorContains(t, err, "renewal deadline")
		require.Greater(t, time.Since(start), renewInterval)
		require.Less(t, time.Since(start), leaseDuration)
	})
}
