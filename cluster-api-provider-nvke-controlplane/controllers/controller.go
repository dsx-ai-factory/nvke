// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package controllers holds the reconciler for the NVKE Cluster API
// control-plane provider.
//
// This is the POC skeleton for the contract milestone (M1): it observes the
// NVKEControlPlane and records a condition, but takes no action on spec yet, so
// behavior is unchanged while the provider is built out.
package controllers

import (
	"context"
	"fmt"
	"log/slog"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	controlplanev1alpha1 "github.com/dsx-ai-factory/nvke/cluster-api-provider-nvke-controlplane/api/v1alpha1"
)

// +kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=nvkecontrolplanes,verbs=get;list;watch
// +kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=nvkecontrolplanes/status,verbs=patch

// Reconciler reconciles an NVKEControlPlane. The POC skeleton records that it
// observed the object; it does not yet act on spec.
type Reconciler struct {
	client client.Client
	logger *slog.Logger
}

// NewReconciler returns a Reconciler backed by k8sClient.
func NewReconciler(k8sClient client.Client, logger *slog.Logger) *Reconciler {
	return &Reconciler{client: k8sClient, logger: logger}
}

// SetupWithManager registers the reconciler with mgr.
func (r *Reconciler) SetupWithManager(mgr manager.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&controlplanev1alpha1.NVKEControlPlane{}).
		Named("nvke-control-plane").
		Complete(r)
}

// Reconcile observes the NVKEControlPlane and records a condition. The POC takes
// no action on spec.
func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	controlPlane := &controlplanev1alpha1.NVKEControlPlane{}
	if err := r.client.Get(ctx, req.NamespacedName, controlPlane); err != nil {
		if apierrors.IsNotFound(err) {
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, fmt.Errorf("get NVKEControlPlane %s: %w", req.NamespacedName, err)
	}
	if !controlPlane.DeletionTimestamp.IsZero() {
		return reconcile.Result{}, nil
	}

	patch := client.MergeFromWithOptions(controlPlane.DeepCopy(), client.MergeFromWithOptimisticLock{})
	controlPlane.Status.ObservedGeneration = controlPlane.Generation
	meta.SetStatusCondition(&controlPlane.Status.Conditions, metav1.Condition{
		Type:               "Reconciled",
		Status:             metav1.ConditionTrue,
		Reason:             "Observed",
		Message:            "NVKEControlPlane observed by the provider (POC skeleton; no action taken)",
		ObservedGeneration: controlPlane.Generation,
	})
	if err := r.client.Status().Patch(ctx, controlPlane, patch); err != nil {
		return reconcile.Result{}, fmt.Errorf("patch NVKEControlPlane status %s: %w", req.NamespacedName, err)
	}

	r.logger.Info("Reconciled NVKEControlPlane", "nvkecontrolplane", req.NamespacedName, "generation", controlPlane.Generation)
	return reconcile.Result{}, nil
}
