// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build helmfile_e2e

package bootstrap_test

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap"
	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/engine"
	"github.com/dsx-ai-factory/nvke/cli/internal/deploypath"
	"github.com/dsx-ai-factory/nvke/cli/internal/installmanifest"
	"github.com/dsx-ai-factory/nvke/cli/internal/nvkedeploy"
)

var (
	registryHost = flag.String("registry", "", "disposable registry host")
	seedPin      = flag.String("seed-digest", "", "seed OCI manifest digest")
	sitePin      = flag.String("site-digest", "", "management-plane fixture OCI manifest digest")
	signer       = flag.String("signer", "", "operator public key")
	wrongSigner  = flag.String("wrong-signer", "", "untrusted public key")
	tempDir      = flag.String("temp-dir", "", "consumer temporary directory")
	cluster      = flag.String("cluster", "", "disposable Kind name")
	provider     = flag.String("provider-image", "", "local provider image")
	controller   = flag.String("controller-image", "", "local controller image")
	check        = flag.String("check", "", "fixture readiness check")
)

type dockerRunner struct{ calls int }

func (r *dockerRunner) Run(ctx context.Context, env map[string]string, name string, args ...string) (string, error) {
	r.calls++
	if name == "kind" {
		env["KIND_EXPERIMENTAL_PROVIDER"] = "docker"
	}
	return (engine.ExecCommandRunner{}).Run(ctx, env, name, args...)
}

// helmfileOutput calls onStart at the first Helmfile output, which proves the deploy is inside sync and holds the Lease.
type helmfileOutput struct {
	io.Writer
	once    sync.Once
	onStart func()
}

func (w *helmfileOutput) Write(p []byte) (int, error) {
	w.once.Do(w.onStart)
	return w.Writer.Write(p)
}

func TestRegistryToKind(t *testing.T) {
	ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	run := func(ctx context.Context, name string, args ...string) error {
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		return cmd.Run()
	}
	t.Setenv("KIND_EXPERIMENTAL_PROVIDER", "docker")
	seedState, siteState := t.TempDir(), t.TempDir()
	runner := new(dockerRunner)
	hosts := []string{*registryHost}
	fetcher := installmanifest.BundleFetcher{
		TempDir:        *tempDir,
		OpenRepository: deploypath.Registries(hosts),
		Policy:         installmanifest.SignerPolicy{PublicKey: *wrongSigner, OfflineKey: true, PlainHTTP: hosts},
	}
	loadImages := func(ctx context.Context, name string) error {
		t.Logf("Loading local Docker images %s and %s into %s", *provider, *controller, name)
		return run(ctx, "kind", "load", "docker-image", *provider, *controller, "--name", name)
	}
	cfg := bootstrap.SeedConfig{
		Engine: engine.New(runner, nil),
		Kind:   engine.Config{ClusterName: *cluster, WaitReady: 3 * time.Minute},
		LoadImages: func(ctx context.Context, c *engine.Cluster) error {
			return loadImages(ctx, c.Name)
		},
		TempDir: *tempDir,
	}
	selected := map[installmanifest.BundleType]installmanifest.BundleDescriptor{
		installmanifest.SeedBundle: {Repository: *registryHost + "/nvke/seed", Digest: *seedPin, DeploymentTool: installmanifest.Helmfile},
	}
	err := bootstrap.SiteFromBundles(ctx, selected, fetcher, cfg, os.Stderr, func(context.Context, nvkedeploy.BundleDeployer) (string, error) {
		return "", errors.New("unexpected provisioning after signature failure")
	})
	require.ErrorContains(t, err, "verify signature")
	require.Zero(t, runner.calls)
	entries, err := os.ReadDir(*tempDir)
	require.NoError(t, err)
	require.Empty(t, entries)

	fetcher.Policy.PublicKey = *signer
	siteBundle := installmanifest.BundleDescriptor{Repository: *registryHost + "/nvke/site", Digest: *sitePin, DeploymentTool: installmanifest.Helmfile}
	selected[installmanifest.ManagementPlaneBundle] = siteBundle
	require.NotEqual(t, *seedPin, *sitePin)
	siteName := *cluster + "-site"
	siteConfig := filepath.Join(siteState, "kubeconfig")
	err = bootstrap.SiteFromBundles(ctx, selected, fetcher, cfg, os.Stderr, func(ctx context.Context, seed nvkedeploy.BundleDeployer) (string, error) {
		if err := run(ctx, *check, seed.Kubeconfig, seedState, "1", "nvkectl-bootstrap.nke.local"); err != nil {
			return "", err
		}
		if err := seed.Deploy(ctx); err != nil {
			return "", err
		}
		if err := run(ctx, *check, seed.Kubeconfig, seedState, "2", "nvkectl-bootstrap.nke.local"); err != nil {
			return "", err
		}

		// Stand in for site provisioning and hand its kubeconfig back to bootstrap.
		exists, err := cfg.Engine.Exists(ctx, siteName)
		if err != nil {
			return "", err
		}
		if exists {
			return "", fmt.Errorf("fixture Kind cluster %q already exists", siteName)
		}
		// Cancellation can interrupt Kind before its failed-create cleanup.
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			require.NoError(t, run(cleanup, "kind", "delete", "cluster", "--name", siteName, "--kubeconfig", siteConfig))
		})
		if err := run(ctx, "kind", "create", "cluster", "--name", siteName, "--kubeconfig", siteConfig, "--wait", "3m"); err != nil {
			return "", err
		}
		return siteConfig, loadImages(ctx, siteName)
	})
	require.NoError(t, err)
	exists, err := cfg.Engine.Exists(ctx, *cluster)
	require.NoError(t, err)
	require.False(t, exists, "seed must be removed after site handoff")
	require.NoError(t, run(ctx, *check, siteConfig, siteState, "1", "nvkectl-site.nke.local"))
	// Sync the existing site from its bundle alone, after the seed and its temporary directory are gone.
	siteOnly := map[installmanifest.BundleType]installmanifest.BundleDescriptor{installmanifest.ManagementPlaneBundle: siteBundle}
	err = fetcher.WithFetchedBundles(ctx, siteOnly, os.Stderr, func(fetched map[installmanifest.BundleType]installmanifest.FetchedBundle) error {
		contender := nvkedeploy.BundleDeployer{Bundle: fetched[installmanifest.ManagementPlaneBundle], Kubeconfig: siteConfig, Diagnostics: io.Discard}
		var overlapErr error
		first := contender
		first.Diagnostics = &helmfileOutput{Writer: os.Stderr, onStart: func() {
			overlapErr = contender.Deploy(ctx)
		}}
		if err := first.Deploy(ctx); err != nil {
			return err
		}
		require.ErrorContains(t, overlapErr, "an NVKE install is already running on this cluster")
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, run(ctx, *check, siteConfig, siteState, "2", "nvkectl-site.nke.local"))
	for _, file := range []string{"cluster-uid", "password"} {
		seed, err := os.ReadFile(filepath.Join(seedState, file))
		require.NoError(t, err)
		site, err := os.ReadFile(filepath.Join(siteState, file))
		require.NoError(t, err)
		require.NotEmpty(t, seed)
		require.NotEmpty(t, site)
		require.False(t, bytes.Equal(seed, site), "%s must differ between seed and site", file)
	}
	entries, err = os.ReadDir(*tempDir)
	require.NoError(t, err)
	require.Empty(t, entries)
}
