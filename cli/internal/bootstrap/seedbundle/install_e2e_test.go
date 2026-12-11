// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build helmfile_e2e

package seedbundle_test

import (
	"context"
	"flag"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/engine"
	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/seedbundle"
	"github.com/dsx-ai-factory/nvke/cli/internal/deploypath"
)

var (
	registryHost = flag.String("registry", "", "disposable registry host")
	seedPin      = flag.String("seed-digest", "", "seed OCI manifest digest")
	sitePin      = flag.String("site-digest", "", "management-plane fixture OCI manifest digest")
	signer       = flag.String("signer", "", "operator public key")
	wrongSigner  = flag.String("wrong-signer", "", "untrusted public key")
	staging      = flag.String("staging", "", "consumer staging parent")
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

func TestRegistryToKind(t *testing.T) {
	ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	run := func(ctx context.Context, name string, args ...string) error {
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		return cmd.Run()
	}
	state := t.TempDir()
	runner := new(dockerRunner)
	hosts := []string{*registryHost}
	source := seedbundle.BundleSource{
		OpenRepository: deploypath.Registries(hosts),
		Policy:         seedbundle.SignerPolicy{PublicKey: *wrongSigner, OfflineKey: true, PlainHTTP: hosts},
	}
	cfg := seedbundle.SeedConfig{
		Engine:        engine.New(runner, nil),
		Kind:          engine.Config{ClusterName: *cluster, WaitReady: 3 * time.Minute},
		StagingParent: *staging,
		Diagnostics:   os.Stderr,
		PrepareImages: func(ctx context.Context, c *engine.Cluster) error {
			t.Logf("Loading local Docker images %s and %s into %s", *provider, *controller, c.Name)
			if err := run(ctx, "kind", "load", "docker-image", *provider, *controller, "--name", c.Name); err != nil {
				return err
			}
			return run(ctx, *check, c.KubeconfigPath, state, "0")
		},
	}
	d := seedbundle.Descriptor{Repository: *registryHost + "/nvke/seed", Digest: *seedPin}
	input := seedbundle.Selection{Seed: d}
	err := seedbundle.WithSeed(ctx, input, source, cfg, func(seedbundle.SeedInstall) error { return nil })
	require.ErrorContains(t, err, "verify signature")
	require.Zero(t, runner.calls)
	entries, err := os.ReadDir(*staging)
	require.NoError(t, err)
	require.Empty(t, entries)
	source.Policy.PublicKey = *signer
	input.ManagementPlane = &seedbundle.Descriptor{Repository: *registryHost + "/nvke/site", Digest: *sitePin}
	err = seedbundle.WithSeed(ctx, input, source, cfg, func(seed seedbundle.SeedInstall) error {
		require.True(t, seed.Seed.Verified)
		require.NotNil(t, seed.ManagementPlane)
		require.True(t, seed.ManagementPlane.Verified)
		require.FileExists(t, filepath.Join(seed.ManagementPlane.Directory, seed.ManagementPlane.Entrypoint))
		if err := run(ctx, *check, seed.Kubeconfig, state, "1"); err != nil {
			return err
		}
		if err := seed.Install(ctx); err != nil {
			return err
		}
		return run(ctx, *check, seed.Kubeconfig, state, "2")
	})
	require.NoError(t, err)
	entries, err = os.ReadDir(*staging)
	require.NoError(t, err)
	require.Empty(t, entries)
}
