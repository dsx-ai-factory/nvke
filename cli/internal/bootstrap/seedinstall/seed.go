// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package seedinstall runs a staged NVKE stack on a disposable Kind seed.
package seedinstall

import (
	"context"
	"errors"
	"fmt"

	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/engine"
	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/stackinstall"
)

// Config selects the Kind runtime and image preparation for the seed.
type Config struct {
	Engine *engine.Engine
	Kind   engine.Config
	// PrepareImages optionally makes workload images available before the first sync.
	PrepareImages func(context.Context, *engine.Cluster) error
}

// WithSeed creates the Kind seed, installs its stack and calls ready before teardown.
func WithSeed(ctx context.Context, cfg Config, seed stackinstall.Stack, ready func() error) error {
	if cfg.Engine == nil || ready == nil {
		return errors.New("seed requires an engine and ready callback")
	}
	return cfg.Engine.WithCluster(ctx, cfg.Kind, seed.Kubeconfig, func(cluster *engine.Cluster) error {
		if cfg.PrepareImages != nil {
			if err := cfg.PrepareImages(ctx, cluster); err != nil {
				return err
			}
		}
		if err := seed.Install(ctx); err != nil {
			return fmt.Errorf("install seed stack: %w", err)
		}
		return ready()
	})
}
