// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
)

// Image-verification modes and results, the closed label values of
// nvke_controller_image_verification_total.
const (
	ImageVerificationEnforcing  = "enforcing"
	ImageVerificationPermissive = "permissive"

	ImageVerificationSuccess = "success"
	// ImageVerificationRejected is a verifier's definitive refusal.
	ImageVerificationRejected = "rejected"
	// ImageVerificationError is any other failure, such as an outage or a
	// timeout, which enforcement retries.
	ImageVerificationError = "error"
)

//nolint:gochecknoglobals // Prometheus metrics are conventionally package-level globals.
var imageVerificationCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "nvke_controller_image_verification_total",
		Help: "Node-image verification pre-flight outcomes, by mode (enforcing/permissive) and result (success/rejected/error).",
	},
	[]string{modeLabel, resultLabel},
)

func init() { //nolint:gochecknoinits // Register Prometheus collectors at package initialization.
	prometheus.MustRegister(imageVerificationCounter)
	// Create every series at zero so increase() sees the first rejection.
	for _, mode := range []string{ImageVerificationEnforcing, ImageVerificationPermissive} {
		for _, result := range []string{ImageVerificationSuccess, ImageVerificationRejected, ImageVerificationError} {
			imageVerificationCounter.WithLabelValues(mode, result)
		}
	}
}

// RecordImageVerification counts one evaluated pre-flight. mode and result
// take the constants above.
func RecordImageVerification(mode, result string) {
	imageVerificationCounter.WithLabelValues(mode, result).Inc()
}
