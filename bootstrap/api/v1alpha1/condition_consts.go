// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

const (
	// ReadyCondition summarizes overall readiness of the NVKEConfig.
	ReadyCondition = clusterv1.ReadyCondition

	// ReadyReason surfaces when the NVKEConfig is ready.
	ReadyReason = clusterv1.ReadyReason

	// NotReadyReason surfaces when the NVKEConfig is not ready.
	NotReadyReason = clusterv1.NotReadyReason

	// ReadyUnknownReason surfaces when the NVKEConfig readiness is unknown.
	ReadyUnknownReason = clusterv1.ReadyUnknownReason
)

const (
	// PausedCondition reflects whether reconciliation of the NVKEConfig is paused.
	PausedCondition = clusterv1.PausedCondition

	// PausedReason surfaces when reconciliation is paused.
	PausedReason = clusterv1.PausedReason

	// NotPausedReason surfaces when reconciliation is not paused.
	NotPausedReason = clusterv1.NotPausedReason
)

const (
	// DataSecretAvailableCondition reports whether the bootstrap data Secret has been created.
	DataSecretAvailableCondition = "DataSecretAvailable"

	// DataSecretAvailableReason surfaces when the bootstrap data Secret is available.
	DataSecretAvailableReason = clusterv1.AvailableReason

	// DataSecretNotAvailableReason surfaces when the bootstrap data Secret is not yet available.
	DataSecretNotAvailableReason = clusterv1.NotAvailableReason

	// InvalidConfigurationReason surfaces when the NVKEConfig or Cluster configuration is invalid.
	InvalidConfigurationReason = "InvalidConfiguration"

	// DataSecretGenerationFailedReason surfaces unexpected failures while rendering or writing the bootstrap data Secret.
	DataSecretGenerationFailedReason = "DataSecretGenerationFailed"
)
