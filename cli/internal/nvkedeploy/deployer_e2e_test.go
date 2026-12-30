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
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/engine"
	"github.com/dsx-ai-factory/nvke/cli/internal/deploypath"
	"github.com/dsx-ai-factory/nvke/cli/internal/installmanifest"
	"github.com/dsx-ai-factory/nvke/cli/internal/nvkedeploy"
)

var (
	registryHost     = flag.String("registry", "", "disposable registry host")
	installManifest  = flag.String("install-manifest", "", "install manifest file that names the seed bundle")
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
	seedState := t.TempDir()
	hosts := []string{*registryHost}
	fetcher := installmanifest.BundleFetcher{
		TempDir:        *tempDir,
		OpenRepository: deploypath.Registries(hosts),
		Policy:         installmanifest.SignerPolicy{PublicKey: *wrongSignerKey, OfflineKey: true, PlainHTTP: hosts},
	}
	// Pin the manifest file as a management plane document pins it.
	raw, err := os.ReadFile(*installManifest)
	require.NoError(t, err)
	ref := "file:./" + filepath.Base(*installManifest) + "@" + digest.FromBytes(raw).String()
	manifest, manifestDir, err := installmanifest.ReadPinnedManifest(ctx, ref, filepath.Dir(*installManifest), fetcher.OpenRepository)
	require.NoError(t, err)
	fetcher.ManifestDir = manifestDir
	seedSubject := strings.TrimPrefix(manifest.Spec.SeedBundle.Location, "oci://") + "@" + manifest.Spec.SeedBundle.Digest
	var cosignOutput bytes.Buffer
	_, err = fetcher.FetchBundles(ctx, manifest, io.MultiWriter(os.Stderr, &cosignOutput))
	require.ErrorContains(t, err, "verify signature for "+seedSubject)
	// Cosign found the signature and rejected it for this key.
	require.Contains(t, cosignOutput.String(), "failed to verify signature")
	requireEmptyDir(t, *tempDir)

	fetcher.Policy.PublicKey = *signerKey
	fetched, err := fetcher.FetchBundles(ctx, manifest, os.Stderr)
	require.NoError(t, err)
	requireEmptyDir(t, *tempDir)
	fetchedSeed := fetched[installmanifest.SeedBundle]
	seedBundle, err := nvkedeploy.UnpackBundle(ctx, string(installmanifest.SeedBundle), string(fetchedSeed.DeploymentTool), fetchedSeed.Archive, filepath.Join(*tempDir, "seed"))
	require.NoError(t, err)
	defer func() {
		require.NoError(t, os.RemoveAll(seedBundle.Directory))
		requireEmptyDir(t, *tempDir)
	}()
	kind := engine.New(dockerRunner{}, nil)
	cluster, err := kind.Create(ctx, engine.Config{ClusterName: *clusterName, WaitReady: 3 * time.Minute})
	require.NoError(t, err)
	defer func() {
		// The delete runs after ctx is cancelled too.
		deleteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		require.NoError(t, kind.Delete(deleteCtx, cluster.Name))
	}()

	t.Logf("Loading local Docker images %s and %s into %s", *providerImage, *controllerImage, cluster.Name)
	require.NoError(t, run(ctx, "kind", "load", "docker-image", *providerImage, *controllerImage, "--name", cluster.Name))
	seed := nvkedeploy.BundleDeployer{Bundle: seedBundle, Kubeconfig: cluster.KubeconfigPath, Diagnostics: os.Stderr}
	defer func() {
		if t.Failed() {
			_ = run(context.WithoutCancel(ctx), "kubectl", "--kubeconfig", seed.Kubeconfig, "--request-timeout=5s", "get", "pods", "-A")
		}
	}()
	// A second deploy reuses the credentials of the first.
	for _, revision := range []string{"1", "2"} {
		require.NoError(t, seed.Deploy(ctx))
		require.NoError(t, run(ctx, *stackCheckScript, seed.Kubeconfig, seedState, revision, "nvkectl-bootstrap.nke.local"))
	}
}

func requireEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}
