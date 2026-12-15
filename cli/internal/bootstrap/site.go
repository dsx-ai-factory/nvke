// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package bootstrap creates a site from the bundles of a resolved install manifest. It runs the seed,
// lets the caller provision the site, and deploys the management-plane bundle when one is selected.
package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/dsx-ai-factory/nvke/cli/internal/installmanifest"
	"github.com/dsx-ai-factory/nvke/cli/internal/nvkedeploy"
)

// SiteFromBundles verifies the bundles in selected, runs the seed and calls provision while the seed is running.
// When a management-plane bundle is selected, provision must return the provisioned site's kubeconfig.
// SiteFromBundles deploys that bundle on the site after releasing the seed. The caller owns the site and its kubeconfig.
func SiteFromBundles(
	ctx context.Context,
	selected map[installmanifest.BundleType]installmanifest.BundleDescriptor,
	fetcher installmanifest.BundleFetcher,
	seedConfig SeedConfig,
	diagnostics io.Writer,
	provision func(ctx context.Context, seed nvkedeploy.BundleDeployer) (siteKubeconfig string, err error),
) error {
	if _, ok := selected[installmanifest.SeedBundle]; !ok {
		return errors.New("bootstrap requires a seed bundle")
	}
	if provision == nil {
		return errors.New("bootstrap requires a site provisioning callback")
	}
	return fetcher.WithFetchedBundles(ctx, selected, diagnostics, func(fetched map[installmanifest.BundleType]installmanifest.FetchedBundle) error {
		managementPlane, deploySite := fetched[installmanifest.ManagementPlaneBundle]
		var siteKubeconfig string
		err := WithSeed(ctx, seedConfig, fetched[installmanifest.SeedBundle], diagnostics, func(seed nvkedeploy.BundleDeployer) error {
			var err error
			siteKubeconfig, err = provision(ctx, seed)
			if err != nil {
				return fmt.Errorf("provision site: %w", err)
			}
			if !deploySite {
				return nil
			}
			return checkSiteKubeconfig(seed.Kubeconfig, siteKubeconfig)
		})
		if err != nil || !deploySite {
			return err
		}
		site := nvkedeploy.BundleDeployer{Bundle: managementPlane, Kubeconfig: siteKubeconfig, Diagnostics: diagnostics}
		if err := site.Deploy(ctx); err != nil {
			return fmt.Errorf("install management-plane stack using kubeconfig %q: %w", siteKubeconfig, err)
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
