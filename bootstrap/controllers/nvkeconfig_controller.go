// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"errors"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/patch"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	bootstrapv1 "github.com/dsx-ai-factory/nvke/bootstrap/api/v1alpha1"
)

var nvkeConfigOwnedConditions = []string{
	bootstrapv1.ReadyCondition,
	bootstrapv1.DataSecretAvailableCondition,
	clusterv1.DeletingCondition,
}

// NVKEConfigReconciler reconciles an NVKEConfig object.
type NVKEConfigReconciler struct {
	client.Client
}

// +kubebuilder:rbac:groups=bootstrap.cluster.x-k8s.io,resources=nvkeconfigs,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=bootstrap.cluster.x-k8s.io,resources=nvkeconfigs/status,verbs=update;patch

func (r *NVKEConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, retErr error) {
	var config bootstrapv1.NVKEConfig
	if err := r.Get(ctx, req.NamespacedName, &config); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	patchHelper, err := patch.NewHelper(&config, r.Client)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("create nvkeconfig patch helper: %w", err)
	}
	defer func() {
		if conditionErr := setNVKEConfigConditions(&config); conditionErr != nil {
			retErr = errors.Join(retErr, conditionErr)
		}
		patchOpts := []patch.Option{patch.WithOwnedConditions{Conditions: nvkeConfigOwnedConditions}}
		if retErr == nil {
			patchOpts = append(patchOpts, patch.WithStatusObservedGeneration{})
		}
		if patchErr := patchHelper.Patch(ctx, &config, patchOpts...); client.IgnoreNotFound(patchErr) != nil {
			retErr = errors.Join(retErr, patchErr)
		}
	}()

	conditions.Set(&config, metav1.Condition{
		Type:   bootstrapv1.DataSecretAvailableCondition,
		Status: metav1.ConditionFalse,
		Reason: bootstrapv1.DataSecretNotAvailableReason,
	})

	return ctrl.Result{}, nil
}

func setNVKEConfigConditions(config *bootstrapv1.NVKEConfig) error {
	if config.DeletionTimestamp.IsZero() {
		conditions.Set(config, metav1.Condition{
			Type:   clusterv1.DeletingCondition,
			Status: metav1.ConditionFalse,
			Reason: clusterv1.NotDeletingReason,
		})
	} else {
		conditions.Set(config, metav1.Condition{
			Type:   clusterv1.DeletingCondition,
			Status: metav1.ConditionTrue,
			Reason: clusterv1.DeletingReason,
		})
	}

	if err := conditions.SetSummaryCondition(
		config,
		config,
		bootstrapv1.ReadyCondition,
		conditions.ForConditionTypes{bootstrapv1.DataSecretAvailableCondition},
		conditions.CustomMergeStrategy{
			MergeStrategy: conditions.DefaultMergeStrategy(
				conditions.ComputeReasonFunc(conditions.GetDefaultComputeMergeReasonFunc(
					bootstrapv1.NotReadyReason,
					bootstrapv1.ReadyUnknownReason,
					bootstrapv1.ReadyReason,
				)),
			),
		},
	); err != nil {
		return fmt.Errorf("summarize NVKEConfig Ready condition: %w", err)
	}
	return nil
}

func (r *NVKEConfigReconciler) SetupWithManager(mgr ctrl.Manager, wrappers ...func(reconcile.Reconciler) reconcile.Reconciler) error {
	var reconciler reconcile.Reconciler = r
	for _, wrap := range wrappers {
		reconciler = wrap(reconciler)
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&bootstrapv1.NVKEConfig{}).
		Named("nvkeconfig").
		Complete(reconciler)
}
