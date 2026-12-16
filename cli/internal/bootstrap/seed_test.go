// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package bootstrap_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap"
	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/engine"
	"github.com/dsx-ai-factory/nvke/cli/internal/installmanifest"
	"github.com/dsx-ai-factory/nvke/cli/internal/nvkedeploy"
	"github.com/dsx-ai-factory/nvke/cli/internal/nvkedeploy/nvkedeploytest"
)

func TestWithSeedDeletesSeedAfterFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		loadImages error
		syncExit   string
		want       string
		wantSyncs  string
	}{
		{name: "image load", loadImages: errors.New("image load failed"), syncExit: "0", want: "image load failed"},
		{name: "stack install", syncExit: "1", want: "install seed stack", wantSyncs: "sync\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			syncLog := filepath.Join(dir, "syncs")
			t.Setenv("PATH", dir)
			t.Setenv("SYNC_LOG", syncLog)
			t.Setenv("SYNC_EXIT", tc.syncExit)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "helmfile"), []byte("#!/bin/sh\necho sync >> \"$SYNC_LOG\"\nexit \"$SYNC_EXIT\"\n"), 0o700))

			api := nvkedeploytest.NewKubernetesAPI(t, func() {})
			var kubeconfig string
			deleted := false
			kind := engine.New(runnerFunc(func(_ context.Context, _ map[string]string, _ string, args ...string) (string, error) {
				switch args[0] {
				case "get":
					return "", nil
				case "create":
					kubeconfig = args[slices.Index(args, "--kubeconfig")+1]
					return "", nvkedeploytest.WriteKubeconfig(kubeconfig, api)
				case "delete":
					require.FileExists(t, kubeconfig, "Kind needs the seed kubeconfig to delete the seed")
					deleted = true
					return "", nil
				default:
					t.Fatalf("unexpected Kind command %v", args)
					return "", nil
				}
			}), nil)
			cfg := bootstrap.SeedConfig{
				Engine: kind, Kind: engine.Config{ClusterName: "seed-test"}, TempDir: t.TempDir(),
				LoadImages: func(context.Context, *engine.Cluster) error { return tc.loadImages },
			}

			err := bootstrap.WithSeed(t.Context(), cfg, installmanifest.FetchedBundle{Directory: t.TempDir(), DeploymentTool: installmanifest.Helmfile}, io.Discard, func(nvkedeploy.BundleDeployer) error {
				t.Fatal("unexpected ready callback")
				return nil
			})

			require.ErrorContains(t, err, tc.want)
			require.True(t, deleted, "the seed must be deleted")
			entries, readErr := os.ReadDir(cfg.TempDir)
			require.NoError(t, readErr)
			require.Empty(t, entries, "the seed kubeconfig directory must be removed")
			syncs, _ := os.ReadFile(syncLog)
			require.Equal(t, tc.wantSyncs, string(syncs))
		})
	}
}
