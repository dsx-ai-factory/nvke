// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/engine"
	"github.com/dsx-ai-factory/nvke/cli/internal/installmanifest"
	"github.com/dsx-ai-factory/nvke/cli/internal/nvkedeploy"
)

// SeedConfig selects the Kind runtime and image loads for the seed.
type SeedConfig struct {
	Engine *engine.Engine
	Kind   engine.Config
	// LoadImages optionally loads workload images into the seed before the bundle is deployed.
	LoadImages func(context.Context, *engine.Cluster) error
	// TempDir holds the seed's private kubeconfig directory. Empty uses the system temp directory.
	TempDir string
}

// WithSeed creates the Kind seed, deploys bundle on it and calls ready with the seed's deployer.
// It deletes the seed and its kubeconfig on return.
func WithSeed(
	ctx context.Context,
	cfg SeedConfig,
	bundle installmanifest.FetchedBundle,
	diagnostics io.Writer,
	ready func(nvkedeploy.BundleDeployer) error,
) (err error) {
	if cfg.Engine == nil || ready == nil {
		return errors.New("seed requires an engine and ready callback")
	}
	parent := cfg.TempDir
	if parent == "" {
		parent = os.TempDir()
	}
	parent, err = filepath.Abs(parent)
	if err != nil {
		return fmt.Errorf("resolve seed temporary directory: %w", err)
	}
	dir, err := os.MkdirTemp(parent, "nvke-seed-")
	if err != nil {
		return fmt.Errorf("create seed kubeconfig directory: %w", err)
	}
	// Kind edits the kubeconfig when it deletes the seed, so remove the directory last.
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	seed := nvkedeploy.BundleDeployer{Bundle: bundle, Kubeconfig: filepath.Join(dir, "kubeconfig"), Diagnostics: diagnostics}
	return cfg.Engine.WithSeedCluster(ctx, cfg.Kind, seed.Kubeconfig, func(cluster *engine.Cluster) error {
		if cfg.LoadImages != nil {
			if err := cfg.LoadImages(ctx, cluster); err != nil {
				return err
			}
		}
		if err := seed.Deploy(ctx); err != nil {
			return fmt.Errorf("install seed stack: %w", err)
		}
		return ready(seed)
	})
}
