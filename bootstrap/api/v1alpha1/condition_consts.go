// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

const (
	ReadyCondition     = clusterv1.ReadyCondition
	ReadyReason        = clusterv1.ReadyReason
	NotReadyReason     = clusterv1.NotReadyReason
	ReadyUnknownReason = clusterv1.ReadyUnknownReason
)

const (
	DataSecretAvailableCondition = "DataSecretAvailable"
	DataSecretAvailableReason    = clusterv1.AvailableReason
	DataSecretNotAvailableReason = clusterv1.NotAvailableReason
)
