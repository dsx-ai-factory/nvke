// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvkedeploy

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	coordv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coordclient "k8s.io/client-go/kubernetes/typed/coordination/v1"
)

const (
	installLeaseName = "nvke-stack-install"
	leaseDuration    = time.Minute
	renewInterval    = 10 * time.Second
	requestTimeout   = 5 * time.Second
)

var errInstallBusy = errors.New("an NVKE install is already running on this cluster")

func withInstallLease(ctx context.Context, leases coordclient.LeaseInterface, install func(context.Context) error) (err error) {
	lease, err := acquireInstallLease(ctx, leases)
	if err != nil {
		return fmt.Errorf("acquire install Lease: %w", err)
	}

	workCtx, cancelWork := context.WithCancelCause(ctx)
	// Keep renewing until the work (including Helm's child processes) has stopped.
	renewCtx, stopRenew := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := renewInstallLease(renewCtx, leases, lease); err != nil {
			cancelWork(fmt.Errorf("lost install Lease: %w", err))
		}
	}()
	defer func() {
		stopRenew()
		<-done
		cause := context.Cause(workCtx)
		cancelWork(nil)
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), requestTimeout)
		defer cancel()
		if cause != nil && !errors.Is(err, cause) {
			err = errors.Join(err, cause)
		}
		err = errors.Join(err, releaseInstallLease(cleanup, leases, *lease.Spec.HolderIdentity))
	}()
	return install(workCtx)
}

func acquireInstallLease(ctx context.Context, leases coordclient.LeaseInterface) (*coordv1.Lease, error) {
	readCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	current, err := leases.Get(readCtx, installLeaseName, metav1.GetOptions{})
	cancel()
	create := apierrors.IsNotFound(err)
	if err != nil && !create {
		return nil, err
	}
	if !create {
		if current.Spec.RenewTime == nil || current.Spec.LeaseDurationSeconds == nil || *current.Spec.LeaseDurationSeconds <= 0 {
			return nil, fmt.Errorf("cannot determine expiry of Lease %s/%s", current.Namespace, current.Name)
		}
		duration := time.Duration(*current.Spec.LeaseDurationSeconds) * time.Second
		if time.Now().Before(current.Spec.RenewTime.Add(duration)) {
			return nil, errInstallBusy
		}
		// A fast operator clock can make a live Lease look expired. Observe a full
		// term locally; the resource-version check below rejects any intervening renewal.
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(duration):
		}
	}
	now := metav1.NewMicroTime(time.Now())
	spec := coordv1.LeaseSpec{
		HolderIdentity: new(rand.Text()), LeaseDurationSeconds: new(int32(leaseDuration / time.Second)),
		AcquireTime: &now, RenewTime: &now,
	}
	writeCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	if create {
		current, err = leases.Create(writeCtx, &coordv1.Lease{
			ObjectMeta: metav1.ObjectMeta{Name: installLeaseName}, Spec: spec,
		}, metav1.CreateOptions{})
	} else {
		current.Spec = spec
		current, err = leases.Update(writeCtx, current, metav1.UpdateOptions{})
	}
	if apierrors.IsAlreadyExists(err) || apierrors.IsConflict(err) {
		return nil, errInstallBusy
	}
	return current, err
}

func renewInstallLease(ctx context.Context, leases coordclient.LeaseInterface, lease *coordv1.Lease) error {
	ticker := time.NewTicker(renewInterval)
	defer ticker.Stop()
	lastRenewal := time.Now()
	var renewErr error
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		now := time.Now()
		// Leave time for a cancelled Helmfile to terminate before another install can take over.
		if now.Sub(lastRenewal) >= leaseDuration/2 {
			return errors.Join(errors.New("renewal deadline exceeded"), renewErr)
		}
		next := lease.DeepCopy()
		renewed := metav1.NewMicroTime(now)
		next.Spec.RenewTime = &renewed
		request, cancel := context.WithTimeout(ctx, requestTimeout)
		updated, err := leases.Update(request, next, metav1.UpdateOptions{})
		cancel()
		if err == nil {
			lease = updated
			lastRenewal = now
			renewErr = nil
			continue
		}
		if ctx.Err() != nil {
			return nil
		}
		if apierrors.IsNotFound(err) || apierrors.IsConflict(err) || apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
			return err
		}
		renewErr = err
	}
}

func releaseInstallLease(ctx context.Context, leases coordclient.LeaseInterface, holder string) error {
	current, err := leases.Get(ctx, installLeaseName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read install Lease for release: %w", err)
	}
	if current.Spec.HolderIdentity == nil || *current.Spec.HolderIdentity != holder {
		return errors.New("install Lease holder changed before release")
	}
	err = leases.Delete(ctx, installLeaseName, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{
		UID: &current.UID, ResourceVersion: &current.ResourceVersion,
	}})
	if err != nil {
		return fmt.Errorf("release install Lease: %w", err)
	}
	return nil
}
