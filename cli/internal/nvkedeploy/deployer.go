// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package nvkedeploy deploys the NVKE stack from a fetched bundle on an explicit Kubernetes cluster.
package nvkedeploy

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"time"

	coordv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	coordclient "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/dsx-ai-factory/nvke/cli/internal/installmanifest"
)

const (
	deployLeaseName = "nvke-stack-install"
	leaseDuration   = time.Minute
	renewInterval   = 10 * time.Second
	requestTimeout  = 5 * time.Second
)

var errDeployBusy = errors.New("an NVKE install is already running on this cluster")

// BundleDeployer deploys a fetched NVKE bundle on the cluster selected by Kubeconfig.
type BundleDeployer struct {
	Bundle      installmanifest.FetchedBundle
	Kubeconfig  string
	Diagnostics io.Writer
}

// Deploy creates the cluster's database Secrets and runs the bundle's deployment tool.
// Overlapping deploys on the same cluster fail. A later deploy reuses existing credentials.
func (d BundleDeployer) Deploy(ctx context.Context) error {
	if d.Kubeconfig == "" || d.Diagnostics == nil {
		return errors.New("stack install requires an explicit kubeconfig and diagnostics")
	}
	tool, err := installmanifest.LookupDeploymentTool(d.Bundle.DeploymentTool)
	if err != nil {
		return err
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", d.Kubeconfig)
	if err != nil {
		return fmt.Errorf("load stack kubeconfig: %w", err)
	}
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	return withDeployLease(ctx, client.CoordinationV1().Leases(metav1.NamespaceSystem), func(ctx context.Context) error {
		if err := ensureDatabaseSecrets(ctx, client.CoreV1()); err != nil {
			return fmt.Errorf("ensure database Secrets: %w", err)
		}
		return tool.Deploy(ctx, d.Bundle.Directory, d.Kubeconfig, d.Diagnostics)
	})
}

func withDeployLease(ctx context.Context, leases coordclient.LeaseInterface, deploy func(context.Context) error) (err error) {
	lease, err := acquireDeployLease(ctx, leases)
	if err != nil {
		return fmt.Errorf("acquire install Lease: %w", err)
	}

	workCtx, cancelWork := context.WithCancelCause(ctx)
	// Keep renewing until the work (including the deployment tool's child processes) has stopped.
	renewCtx, stopRenew := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := renewDeployLease(renewCtx, leases, lease); err != nil {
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
		err = errors.Join(err, releaseDeployLease(cleanup, leases, *lease.Spec.HolderIdentity))
	}()
	return deploy(workCtx)
}

func acquireDeployLease(ctx context.Context, leases coordclient.LeaseInterface) (*coordv1.Lease, error) {
	readCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	current, err := leases.Get(readCtx, deployLeaseName, metav1.GetOptions{})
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
		if expiry := current.Spec.RenewTime.Add(duration); time.Now().Before(expiry) {
			return nil, fmt.Errorf("%w: Lease %s/%s is held until %s", errDeployBusy, current.Namespace, current.Name, expiry.Format(time.RFC3339))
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
			ObjectMeta: metav1.ObjectMeta{Name: deployLeaseName}, Spec: spec,
		}, metav1.CreateOptions{})
	} else {
		current.Spec = spec
		current, err = leases.Update(writeCtx, current, metav1.UpdateOptions{})
	}
	if apierrors.IsAlreadyExists(err) || apierrors.IsConflict(err) {
		return nil, errDeployBusy
	}
	if err != nil {
		// The write can commit without a response. Remove the Lease if it carries this identity.
		cleanup, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), requestTimeout)
		defer cancelCleanup()
		_ = releaseDeployLease(cleanup, leases, *spec.HolderIdentity)
		return nil, err
	}
	return current, nil
}

func renewDeployLease(ctx context.Context, leases coordclient.LeaseInterface, lease *coordv1.Lease) error {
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
		// Leave time for a cancelled deployment tool to terminate before another deploy can take over.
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
		if apierrors.IsConflict(err) {
			// A renewal that commits without a response leaves this copy stale. Continue while this deploy holds the Lease.
			request, cancel = context.WithTimeout(ctx, requestTimeout)
			current, readErr := leases.Get(request, deployLeaseName, metav1.GetOptions{})
			cancel()
			if readErr != nil {
				err = readErr
			} else if current.Spec.HolderIdentity != nil && *current.Spec.HolderIdentity == *lease.Spec.HolderIdentity {
				lease = current
				if current.Spec.RenewTime != nil && current.Spec.RenewTime.After(lastRenewal) {
					lastRenewal = current.Spec.RenewTime.Time
				}
				continue
			}
		}
		if apierrors.IsNotFound(err) || apierrors.IsConflict(err) || apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
			return err
		}
		renewErr = err
	}
}

func releaseDeployLease(ctx context.Context, leases coordclient.LeaseInterface, holder string) error {
	current, err := leases.Get(ctx, deployLeaseName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read install Lease for release: %w", err)
	}
	if current.Spec.HolderIdentity == nil || *current.Spec.HolderIdentity != holder {
		return errors.New("install Lease holder changed before release")
	}
	err = leases.Delete(ctx, deployLeaseName, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{
		UID: &current.UID, ResourceVersion: &current.ResourceVersion,
	}})
	if err != nil {
		return fmt.Errorf("release install Lease: %w", err)
	}
	return nil
}
