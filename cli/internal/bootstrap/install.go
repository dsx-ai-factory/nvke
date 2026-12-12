// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package bootstrap installs the NVKE seed and management-plane stacks from a resolved install manifest.
package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/seedinstall"
	"github.com/dsx-ai-factory/nvke/cli/internal/installmanifest"
	"github.com/dsx-ai-factory/nvke/cli/internal/nvkedeploy"
)

// Install verifies the selected bundles, installs the seed and calls provision while the seed is running.
// When a management-plane bundle is selected, provision must return the provisioned site's kubeconfig.
// Install syncs the site after releasing the seed. The caller owns the site and its kubeconfig.
func Install(
	ctx context.Context,
	selection installmanifest.Selection,
	source installmanifest.BundleSource,
	cfg seedinstall.Config,
	diagnostics io.Writer,
	provision func(context.Context, nvkedeploy.Installer) (string, error),
) error {
	if selection.Seed == nil {
		return errors.New("bootstrap requires a seed bundle")
	}
	if provision == nil {
		return errors.New("bootstrap requires a site provisioning callback")
	}
	return source.WithStagedBundles(ctx, selection, diagnostics, func(bundles installmanifest.StagedBundles) error {
		seed := nvkedeploy.Installer{Bundle: *bundles.Seed, Kubeconfig: filepath.Join(bundles.Directory, "kubeconfig"), Diagnostics: diagnostics}
		var siteConfig string
		err := seedinstall.WithSeed(ctx, cfg, seed, func() error {
			path, err := provision(ctx, seed)
			if err != nil {
				return fmt.Errorf("provision site: %w", err)
			}
			siteConfig = path
			if bundles.ManagementPlane != nil {
				return checkSiteKubeconfig(seed.Kubeconfig, siteConfig)
			}
			return nil
		})
		if err != nil || bundles.ManagementPlane == nil {
			return err
		}
		site := nvkedeploy.Installer{Bundle: *bundles.ManagementPlane, Kubeconfig: siteConfig, Diagnostics: diagnostics}
		if err := site.Install(ctx); err != nil {
			return fmt.Errorf("install management-plane stack using kubeconfig %q: %w", siteConfig, err)
		}
		return nil
	})
}

func checkSiteKubeconfig(seed, site string) error {
	if site == "" {
		return errors.New("management-plane install requires the provisioned site's kubeconfig")
	}
	seedFile, err := os.Stat(seed)
	if err != nil {
		return fmt.Errorf("stat seed kubeconfig: %w", err)
	}
	siteFile, err := os.Stat(site)
	if err != nil {
		return fmt.Errorf("stat management-plane kubeconfig: %w", err)
	}
	if os.SameFile(seedFile, siteFile) {
		return errors.New("management-plane install received the seed kubeconfig")
	}
	return nil
}
