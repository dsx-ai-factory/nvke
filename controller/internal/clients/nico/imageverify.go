// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nico

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	internalv1 "github.com/dsx-ai-factory/nvke/controller/k8s-apis/v1"

	"github.com/dsx-ai-factory/nvke/controller/internal/clients/shared"
	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/metrics"
)

const (
	// imageVerificationTimeout stays well inside the two-minute budget of the
	// activity that calls CreateMachine.
	imageVerificationTimeout = 30 * time.Second
)

// ErrImageVerificationFailed marks a machine creation the pre-flight refused.
var ErrImageVerificationFailed = errors.New("node image verification failed")

// RequireImageVerifier refuses image verification with no verifier to run it.
func RequireImageVerifier(enabled bool, verifier shared.ImageVerifier) error {
	if enabled && verifier == nil {
		return errors.New("imageVerification.enabled is true, but no image verifier is configured")
	}
	return nil
}

// verifyImage runs the pre-flight when cfg enables it. Permissive logs and
// counts a failure and proceeds; otherwise a failure refuses the machine.
// nodeID and clusterID only label the log.
func verifyImage(ctx context.Context, cfg config.Config, verifier shared.ImageVerifier, image *internalv1.MachineImage, nodeID, clusterID string) error {
	if !cfg.ImageVerificationEnabled {
		return nil
	}
	err := runVerifier(ctx, verifier, image, imageVerificationTimeout)
	mode := metrics.ImageVerificationEnforcing
	if cfg.ImageVerificationPermissive {
		mode = metrics.ImageVerificationPermissive
	}
	switch {
	case err == nil:
		metrics.RecordImageVerification(mode, metrics.ImageVerificationSuccess)
		return nil
	case errors.Is(err, shared.ErrImageRejected):
		metrics.RecordImageVerification(mode, metrics.ImageVerificationRejected)
	default:
		metrics.RecordImageVerification(mode, metrics.ImageVerificationError)
	}
	if cfg.ImageVerificationPermissive {
		slog.Warn("node image verification failed; creating the machine anyway (imageVerification.permissive)",
			"image", image.Name, "node_id", nodeID, "cluster_id", clusterID, "err", err)
		return nil
	}
	return fmt.Errorf("%w: image %s: %w", ErrImageVerificationFailed, image.Name, err)
}

func runVerifier(ctx context.Context, verifier shared.ImageVerifier, image *internalv1.MachineImage, timeout time.Duration) error {
	if verifier == nil {
		// Startup refuses this; here it is a backstop.
		return fmt.Errorf("%w: no image verifier is configured", shared.ErrImageRejected)
	}
	verifyCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err := verifier.VerifyImage(verifyCtx, image)
	if err != nil && ctx.Err() == nil && verifyCtx.Err() != nil {
		// Keep the deadline for errors.Is when the verifier returns its own error.
		if !errors.Is(err, verifyCtx.Err()) {
			err = fmt.Errorf("%w: %w", verifyCtx.Err(), err)
		}
		return fmt.Errorf("image verifier did not finish within %s: %w", timeout, err)
	}
	return err
}
