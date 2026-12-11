// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package bootstrap orchestrates installation of an NVKE seed from a resolved install manifest.
package bootstrap

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/installmanifest"
	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/seedinstall"
)

// WithInstalledSeed validates all selected bundles before creating the seed. The callback
// can resync the live seed and use the staged management-plane bundle until it returns.
func WithInstalledSeed(
	ctx context.Context,
	selection installmanifest.Selection,
	source installmanifest.BundleSource,
	cfg seedinstall.Config,
	ready func(seedinstall.Seed, installmanifest.StagedBundles) error,
) error {
	if ready == nil {
		return errors.New("bootstrap requires a ready callback")
	}
	return source.WithStagedBundles(ctx, selection, cfg.Diagnostics, func(bundles installmanifest.StagedBundles) error {
		return seedinstall.WithSeed(ctx, bundles.Seed, filepath.Join(bundles.Directory, "kubeconfig"), cfg, func(seed seedinstall.Seed) error {
			return ready(seed, bundles)
		})
	})
}
