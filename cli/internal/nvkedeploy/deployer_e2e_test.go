// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build helmfile_e2e

package nvkedeploy_test

import (
	"bytes"
	"context"
	"flag"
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

	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/engine"
	"github.com/dsx-ai-factory/nvke/cli/internal/deploypath"
	"github.com/dsx-ai-factory/nvke/cli/internal/installmanifest"
	"github.com/dsx-ai-factory/nvke/cli/internal/nvkedeploy"
)

var (
	registryHost     = flag.String("registry", "", "disposable registry host")
	seedDigest       = flag.String("seed-digest", "", "seed OCI manifest digest")
	siteDigest       = flag.String("site-digest", "", "management-plane fixture OCI manifest digest")
	signerKey        = flag.String("signer", "", "operator public key")
	wrongSignerKey   = flag.String("wrong-signer", "", "untrusted public key")
	tempDir          = flag.String("temp-dir", "", "consumer temporary directory")
	clusterName      = flag.String("cluster", "", "disposable Kind name")
	providerImage    = flag.String("provider-image", "", "local provider image")
	controllerImage  = flag.String("controller-image", "", "local controller image")
	stackCheckScript = flag.String("check", "", "fixture readiness check")
)

type dockerRunner struct{}

func (dockerRunner) Run(ctx context.Context, env map[string]string, name string, args ...string) (string, error) {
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
	// Stop before the test timeout, which kills the process without deleting the seed.
	if deadline, ok := t.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-5*time.Minute))
		defer cancel()
	}
	run := func(ctx context.Context, name string, args ...string) error {
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		return cmd.Run()
	}
	t.Setenv("KIND_EXPERIMENTAL_PROVIDER", "docker")
	// Kind records the seed in this file and leaves the user's kubeconfig alone.
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "kubeconfig"))
	seedState, siteState := t.TempDir(), t.TempDir()
	hosts := []string{*registryHost}
	fetcher := installmanifest.BundleFetcher{
		TempDir:        *tempDir,
		OpenRepository: deploypath.Registries(hosts),
		Policy:         installmanifest.SignerPolicy{PublicKey: *wrongSignerKey, OfflineKey: true, PlainHTTP: hosts},
	}
	siteBundle := installmanifest.BundleDescriptor{Repository: *registryHost + "/nvke/site", Digest: *siteDigest, DeploymentTool: installmanifest.Helmfile}
	selected := map[installmanifest.BundleType]installmanifest.BundleDescriptor{
		installmanifest.SeedBundle:            {Repository: *registryHost + "/nvke/seed", Digest: *seedDigest, DeploymentTool: installmanifest.Helmfile},
		installmanifest.ManagementPlaneBundle: siteBundle,
	}
	require.NotEqual(t, *seedDigest, *siteDigest)
	var cosignOutput bytes.Buffer
	_, _, err := fetcher.FetchBundles(ctx, selected, io.MultiWriter(os.Stderr, &cosignOutput))
	require.ErrorContains(t, err, "verify signature for "+*registryHost+"/nvke/seed@"+*seedDigest)
	// Cosign found the signature and rejected it for this key.
	require.Contains(t, cosignOutput.String(), "failed to verify signature")
	requireEmptyDir(t, *tempDir)

	fetcher.Policy.PublicKey = *signerKey
	fetched, removeBundles, err := fetcher.FetchBundles(ctx, selected, os.Stderr)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, removeBundles()) })
	kind := engine.New(dockerRunner{}, nil)
	// deployer creates a Kind cluster that holds the local images and returns the deployer of bundle on it.
	// The cluster is deleted when the test ends.
	deployer := func(name string, bundle installmanifest.FetchedBundle) nvkedeploy.BundleDeployer {
		cluster, err := kind.Create(ctx, engine.Config{ClusterName: name, WaitReady: 3 * time.Minute})
		require.NoError(t, err)
		t.Cleanup(func() {
			if t.Failed() {
				_ = run(context.WithoutCancel(ctx), "kubectl", "--kubeconfig", cluster.KubeconfigPath, "--request-timeout=5s", "get", "pods", "-A")
			}
			// The delete runs after ctx is cancelled too.
			deleteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
			defer cancel()
			require.NoError(t, kind.Delete(deleteCtx, name))
		})
		t.Logf("Loading local Docker images %s and %s into %s", *providerImage, *controllerImage, name)
		require.NoError(t, run(ctx, "kind", "load", "docker-image", *providerImage, *controllerImage, "--name", name))
		return nvkedeploy.BundleDeployer{Bundle: bundle, Kubeconfig: cluster.KubeconfigPath, Diagnostics: os.Stderr}
	}

	seed := deployer(*clusterName, fetched[installmanifest.SeedBundle])
	// A second deploy reuses the credentials of the first.
	for _, revision := range []string{"1", "2"} {
		require.NoError(t, seed.Deploy(ctx))
		require.NoError(t, run(ctx, *stackCheckScript, seed.Kubeconfig, seedState, revision, "nvkectl-bootstrap.nke.local"))
	}

	// A second Kind cluster stands in for the provisioned site.
	site := deployer(*clusterName+"-site", fetched[installmanifest.ManagementPlaneBundle])
	require.NoError(t, site.Deploy(ctx))
	require.NoError(t, run(ctx, *stackCheckScript, site.Kubeconfig, siteState, "1", "nvkectl-site.nke.local"))
	require.NoError(t, removeBundles())
	requireEmptyDir(t, *tempDir)

	// Sync the existing site from its bundle alone.
	siteOnly := map[installmanifest.BundleType]installmanifest.BundleDescriptor{installmanifest.ManagementPlaneBundle: siteBundle}
	fetched, removeSiteBundle, err := fetcher.FetchBundles(ctx, siteOnly, os.Stderr)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, removeSiteBundle()) })
	contender := nvkedeploy.BundleDeployer{Bundle: fetched[installmanifest.ManagementPlaneBundle], Kubeconfig: site.Kubeconfig, Diagnostics: io.Discard}
	var overlapErr error
	first := contender
	first.Diagnostics = &helmfileOutput{Writer: os.Stderr, onStart: func() {
		overlapErr = contender.Deploy(ctx)
	}}
	require.NoError(t, first.Deploy(ctx))
	require.ErrorContains(t, overlapErr, "an NVKE install is already running on this cluster")
	require.NoError(t, removeSiteBundle())
	requireEmptyDir(t, *tempDir)
	require.NoError(t, run(ctx, *stackCheckScript, site.Kubeconfig, siteState, "2", "nvkectl-site.nke.local"))
	for _, file := range []string{"cluster-uid", "password"} {
		seed, err := os.ReadFile(filepath.Join(seedState, file))
		require.NoError(t, err)
		site, err := os.ReadFile(filepath.Join(siteState, file))
		require.NoError(t, err)
		require.NotEmpty(t, seed)
		require.NotEmpty(t, site)
		require.False(t, bytes.Equal(seed, site), "%s must differ between seed and site", file)
	}
}

func requireEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}
