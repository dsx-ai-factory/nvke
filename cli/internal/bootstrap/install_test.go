// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package bootstrap_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap"
	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/engine"
	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/installmanifest"
	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/seedinstall"
)

type runnerFunc func(context.Context, map[string]string, string, ...string) (string, error)

func (r runnerFunc) Run(ctx context.Context, env map[string]string, name string, args ...string) (string, error) {
	return r(ctx, env, name, args...)
}

func bundleFiles() fstest.MapFS {
	return fstest.MapFS{
		"helmfile.yaml":       {Data: []byte("releases: [{name: postgres, namespace: postgres, chart: ./charts/postgres.tgz}]")},
		"charts/postgres.tgz": {Data: []byte("chart")},
		"charts.sha256":       {Data: []byte(digest.FromString("chart").Encoded() + "  charts/postgres.tgz\n")},
	}
}

func localBundle(t *testing.T, files fstest.MapFS) installmanifest.Descriptor {
	t.Helper()
	var raw bytes.Buffer
	gz := gzip.NewWriter(&raw)
	w := tar.NewWriter(gz)
	require.NoError(t, w.AddFS(files))
	require.NoError(t, w.Close())
	require.NoError(t, gz.Close())
	path := filepath.Join(t.TempDir(), "bundle.tar.gz")
	require.NoError(t, os.WriteFile(path, raw.Bytes(), 0o600))
	return installmanifest.Descriptor{LocalArchive: path, Digest: digest.FromBytes(raw.Bytes()).String()}
}

func TestBadManagementPlaneStopsBeforeKind(t *testing.T) {
	seed := localBundle(t, bundleFiles())
	for _, tc := range []struct {
		name   string
		change func(fstest.MapFS)
		want   string
	}{
		{"mismatched chart", func(files fstest.MapFS) { files["charts/postgres.tgz"].Data = []byte("different chart") }, "chart digest mismatch"},
		{"symlink in archive", func(files fstest.MapFS) {
			files["other"] = &fstest.MapFile{Mode: fs.ModeSymlink, Data: []byte("helmfile.yaml")}
		}, "unsupported type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := bundleFiles()
			tc.change(files)
			site := localBundle(t, files)
			source := installmanifest.BundleSource{StagingParent: t.TempDir(), Policy: installmanifest.SignerPolicy{AllowUnsignedLocal: true}}
			runner := runnerFunc(func(context.Context, map[string]string, string, ...string) (string, error) {
				t.Fatal("unexpected Kind operation before verification")
				return "", nil
			})
			cfg := seedinstall.Config{Engine: engine.New(runner, nil), Kind: engine.Config{ClusterName: "preflight-test"}, Diagnostics: io.Discard}
			err := bootstrap.WithInstalledSeed(t.Context(), installmanifest.Selection{Seed: seed, ManagementPlane: &site}, source, cfg, func(seedinstall.Seed, installmanifest.StagedBundles) error {
				t.Fatal("unexpected ready callback")
				return nil
			})
			require.ErrorContains(t, err, "stage management plane")
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestWithInstalledSeedRetainsBothRolesThroughRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var creates atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("unexpected API request %s %s", r.Method, r.URL.Path)
		}
		creates.Add(1)
		kind := "Namespace"
		if strings.HasSuffix(r.URL.Path, "/secrets") {
			kind = "Secret"
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"apiVersion":"v1","kind":"%s"}`, kind)
	}))
	defer api.Close()
	cfg := seedinstall.Config{Diagnostics: io.Discard}
	cfg.Kind.ClusterName = "seed-test-" + rand.Text()
	var deleted bool
	cfg.Engine = engine.New(runnerFunc(func(callContext context.Context, _ map[string]string, name string, args ...string) (string, error) {
		require.Equal(t, "kind", name)
		switch args[0] {
		case "get":
			return "", nil
		case "create":
			index := slices.Index(args, "--kubeconfig")
			require.NotEqual(t, -1, index)
			kubeconfig := fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: seed\n  cluster:\n    server: %s\ncontexts:\n- name: seed\n  context:\n    cluster: seed\ncurrent-context: seed\n", api.URL)
			return "", os.WriteFile(args[index+1], []byte(kubeconfig), 0o600)
		case "delete":
			require.NoError(t, callContext.Err())
			require.Contains(t, args, "--kubeconfig")
			deleted = true
			return "", nil
		default:
			t.Fatalf("unexpected kind %v", args)
			return "", nil
		}
	}), nil)
	dir := t.TempDir()
	t.Setenv("SYNC_LOG", filepath.Join(dir, "syncs"))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "helmfile"), []byte("#!/bin/sh\nprintf '%s|%s|%s\\n' \"$PWD\" \"$KUBECONFIG\" \"$*\" >> \"$SYNC_LOG\"\n"), 0o700))
	t.Setenv("PATH", dir)
	seed := localBundle(t, bundleFiles())
	site := localBundle(t, bundleFiles())
	source := installmanifest.BundleSource{StagingParent: t.TempDir(), Policy: installmanifest.SignerPolicy{AllowUnsignedLocal: true}}
	err := bootstrap.WithInstalledSeed(ctx, installmanifest.Selection{Seed: seed, ManagementPlane: &site}, source, cfg, func(install seedinstall.Seed, bundles installmanifest.StagedBundles) error {
		require.False(t, bundles.Seed.Verified)
		require.NotNil(t, bundles.ManagementPlane)
		require.NotEqual(t, bundles.Seed.Directory, bundles.ManagementPlane.Directory)
		require.FileExists(t, filepath.Join(bundles.ManagementPlane.Directory, bundles.ManagementPlane.Entrypoint))
		require.NoError(t, os.Remove(seed.LocalArchive))
		require.NoError(t, install.Install(ctx))
		records, err := os.ReadFile(os.Getenv("SYNC_LOG"))
		require.NoError(t, err)
		lines := strings.Split(strings.TrimSpace(string(records)), "\n")
		require.Len(t, lines, 2)
		require.Equal(t, lines[0], lines[1])
		require.Contains(t, lines[0], install.Kubeconfig)
		require.Contains(t, lines[0], "--file helmfile.yaml sync --skip-deps")
		require.Equal(t, int32(6), creates.Load())
		cancel()
		return ctx.Err()
	})
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, deleted)
	entries, err := os.ReadDir(source.StagingParent)
	require.NoError(t, err)
	require.Empty(t, entries)
}
