// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package bootstrap_test

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap"
	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/engine"
	"github.com/dsx-ai-factory/nvke/cli/internal/helmfile/helmfiletest"
	"github.com/dsx-ai-factory/nvke/cli/internal/installmanifest"
	"github.com/dsx-ai-factory/nvke/cli/internal/nvkedeploy"
	"github.com/dsx-ai-factory/nvke/cli/internal/nvkedeploy/nvkedeploytest"
)

type runnerFunc func(context.Context, map[string]string, string, ...string) (string, error)

func (r runnerFunc) Run(ctx context.Context, env map[string]string, name string, args ...string) (string, error) {
	return r(ctx, env, name, args...)
}

func localBundle(t *testing.T, members []helmfiletest.TarMember) installmanifest.BundleDescriptor {
	t.Helper()
	archive := helmfiletest.BundleArchive(t, members...)
	path := filepath.Join(t.TempDir(), "bundle.tar.gz")
	require.NoError(t, os.WriteFile(path, archive, 0o600))
	return installmanifest.BundleDescriptor{LocalArchive: path, Digest: digest.FromBytes(archive).String(), DeploymentTool: installmanifest.Helmfile}
}

func TestBadManagementPlaneStopsBeforeKind(t *testing.T) {
	seed := localBundle(t, helmfiletest.BundleMembers("chart"))
	for _, tc := range []struct {
		name   string
		change func([]helmfiletest.TarMember) []helmfiletest.TarMember
		want   string
	}{
		{"mismatched chart", func(m []helmfiletest.TarMember) []helmfiletest.TarMember {
			m[len(m)-1].Data = "different chart"
			return m
		}, "chart digest mismatch"},
		{"symlink in archive", func(m []helmfiletest.TarMember) []helmfiletest.TarMember {
			return append(m, helmfiletest.TarMember{Name: "other", Type: tar.TypeSymlink})
		}, "unsupported type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			site := localBundle(t, tc.change(helmfiletest.BundleMembers("chart")))
			fetcher := installmanifest.BundleFetcher{TempDir: t.TempDir(), Policy: installmanifest.SignerPolicy{AllowUnsignedLocal: true}}
			runner := runnerFunc(func(context.Context, map[string]string, string, ...string) (string, error) {
				t.Fatal("unexpected Kind operation before verification")
				return "", nil
			})
			cfg := bootstrap.SeedConfig{Engine: engine.New(runner, nil), Kind: engine.Config{ClusterName: "preflight-test"}, TempDir: fetcher.TempDir}
			selected := map[installmanifest.BundleType]installmanifest.BundleDescriptor{installmanifest.SeedBundle: seed, installmanifest.ManagementPlaneBundle: site}
			err := bootstrap.SiteFromBundles(t.Context(), selected, fetcher, cfg, io.Discard, func(context.Context, nvkedeploy.BundleDeployer) (string, error) {
				t.Fatal("unexpected provisioning callback")
				return "", nil
			})
			require.ErrorContains(t, err, "verify and unpack management-plane bundle")
			require.ErrorContains(t, err, tc.want)
			entries, err := os.ReadDir(fetcher.TempDir)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
}

type siteFixture struct {
	ctx          context.Context
	cancel       context.CancelFunc
	selected     map[installmanifest.BundleType]installmanifest.BundleDescriptor
	fetcher      installmanifest.BundleFetcher
	config       bootstrap.SeedConfig
	seedConfig   string
	siteConfig   string
	syncLog      string
	deleteErr    error
	deleted      atomic.Bool
	siteRequests atomic.Int32
}

func newSiteFixture(t *testing.T, withSite bool) *siteFixture {
	t.Helper()
	dir := t.TempDir()
	seed := localBundle(t, helmfiletest.BundleMembers("seed\n"))
	f := &siteFixture{
		selected:   map[installmanifest.BundleType]installmanifest.BundleDescriptor{installmanifest.SeedBundle: seed},
		fetcher:    installmanifest.BundleFetcher{TempDir: t.TempDir(), Policy: installmanifest.SignerPolicy{AllowUnsignedLocal: true}},
		siteConfig: filepath.Join(dir, "site-kubeconfig"),
		syncLog:    filepath.Join(dir, "syncs"),
	}
	f.ctx, f.cancel = context.WithCancel(t.Context())
	t.Cleanup(f.cancel)
	if withSite {
		f.selected[installmanifest.ManagementPlaneBundle] = localBundle(t, helmfiletest.BundleMembers("site\n"))
	}
	seedAPI := nvkedeploytest.NewKubernetesAPI(t, func() {})
	siteAPI := nvkedeploytest.NewKubernetesAPI(t, func() {
		if !f.deleted.Load() {
			t.Error("contacted management plane before seed teardown")
		}
		f.siteRequests.Add(1)
	})
	require.NoError(t, nvkedeploytest.WriteKubeconfig(f.siteConfig, siteAPI))
	f.config = bootstrap.SeedConfig{Kind: engine.Config{ClusterName: "seed-test-" + rand.Text()}, TempDir: f.fetcher.TempDir}
	f.config.Engine = engine.New(runnerFunc(func(ctx context.Context, _ map[string]string, name string, args ...string) (string, error) {
		require.Equal(t, "kind", name)
		switch args[0] {
		case "get":
			return "", nil
		case "create":
			index := slices.Index(args, "--kubeconfig")
			require.NotEqual(t, -1, index)
			f.seedConfig = args[index+1]
			return "", nvkedeploytest.WriteKubeconfig(f.seedConfig, seedAPI)
		case "delete":
			require.NoError(t, ctx.Err())
			require.Contains(t, args, f.seedConfig)
			require.FileExists(t, f.seedConfig, "Kind needs the seed kubeconfig to delete the seed")
			f.deleted.Store(true)
			return "", f.deleteErr
		default:
			t.Fatalf("unexpected Kind command %v", args)
			return "", nil
		}
	}), nil)

	t.Setenv("SYNC_LOG", f.syncLog)
	t.Setenv("FAIL_TARGET", "")
	t.Setenv("PATH", dir)
	const helmfile = `#!/bin/sh
set -eu
read -r chart < charts/postgres.tgz
printf '%s|%s|%s|%s\n' "$chart" "$PWD" "$KUBECONFIG" "$*" >> "$SYNC_LOG"
[ "$KUBECONFIG" != "$FAIL_TARGET" ]
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "helmfile"), []byte(helmfile), 0o700))
	return f
}

// run calls SiteFromBundles and checks the cleanup contract that every exit shares.
func (f *siteFixture) run(t *testing.T, provision func(context.Context, nvkedeploy.BundleDeployer) (string, error)) error {
	t.Helper()
	err := bootstrap.SiteFromBundles(f.ctx, f.selected, f.fetcher, f.config, io.Discard, provision)
	entries, readErr := os.ReadDir(f.fetcher.TempDir)
	require.NoError(t, readErr)
	require.Empty(t, entries)
	require.Equal(t, f.seedConfig != "", f.deleted.Load())
	return err
}

func (f *siteFixture) checkSyncs(t *testing.T, targets ...string) {
	t.Helper()
	records, err := os.ReadFile(f.syncLog)
	if len(targets) == 0 {
		require.ErrorIs(t, err, os.ErrNotExist)
		return
	}
	require.NoError(t, err)
	syncs := strings.Split(strings.TrimSpace(string(records)), "\n")
	require.Len(t, syncs, len(targets))
	require.Equal(t, slices.Contains(targets, "site"), f.siteRequests.Load() > 0)
	for i, target := range targets {
		kubeconfig := f.seedConfig
		if target == "site" {
			kubeconfig = f.siteConfig
		}
		require.True(t, strings.HasPrefix(syncs[i], target+"|"))
		require.Contains(t, syncs[i], "|"+kubeconfig+"|--kubeconfig "+kubeconfig+" --file helmfile.yaml sync --skip-deps")
		if i > 0 && target == targets[i-1] {
			require.Equal(t, syncs[i-1], syncs[i], "retry must reuse the fetched directory")
		}
	}
}

func TestSiteFromBundlesTargets(t *testing.T) {
	for _, tc := range []struct {
		name     string
		withSite bool
		targets  []string
	}{
		{"seed only", false, []string{"seed", "seed"}},
		{"distinct targets", true, []string{"seed", "seed", "site"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSiteFixture(t, tc.withSite)
			err := f.run(t, func(ctx context.Context, seed nvkedeploy.BundleDeployer) (string, error) {
				require.False(t, f.deleted.Load())
				require.Equal(t, f.seedConfig, seed.Kubeconfig)
				for _, bundle := range f.selected {
					require.NoError(t, os.Remove(bundle.LocalArchive))
				}
				require.NoError(t, seed.Deploy(ctx))
				if !tc.withSite {
					return "", nil
				}
				return f.siteConfig, nil
			})
			require.NoError(t, err)
			f.checkSyncs(t, tc.targets...)
		})
	}
}

func TestSiteFromBundlesFailures(t *testing.T) {
	t.Run("management plane without seed", func(t *testing.T) {
		f := newSiteFixture(t, true)
		delete(f.selected, installmanifest.SeedBundle)
		err := f.run(t, func(context.Context, nvkedeploy.BundleDeployer) (string, error) {
			t.Fatal("unexpected provisioning without a seed")
			return "", nil
		})
		require.ErrorContains(t, err, "bootstrap requires a seed bundle")
		require.Empty(t, f.seedConfig)
		f.checkSyncs(t)
	})

	t.Run("missing provisioner", func(t *testing.T) {
		f := newSiteFixture(t, false)
		require.ErrorContains(t, f.run(t, nil), "provisioning callback")
		require.Empty(t, f.seedConfig)
		f.checkSyncs(t)
	})

	t.Run("provisioning failure", func(t *testing.T) {
		f := newSiteFixture(t, true)
		failure := errors.New("provisioner unavailable")
		err := f.run(t, func(context.Context, nvkedeploy.BundleDeployer) (string, error) { return "", failure })
		require.ErrorIs(t, err, failure)
		f.checkSyncs(t, "seed")
	})

	t.Run("cancellation", func(t *testing.T) {
		f := newSiteFixture(t, true)
		err := f.run(t, func(ctx context.Context, _ nvkedeploy.BundleDeployer) (string, error) {
			f.cancel()
			return "", ctx.Err()
		})
		require.ErrorIs(t, err, context.Canceled)
		f.checkSyncs(t, "seed")
	})

	for _, tc := range []struct {
		name      string
		target    func(*testing.T, string) string
		wantError string
	}{
		{"empty target", func(*testing.T, string) string { return "" }, "kubeconfig"},
		{"seed kubeconfig", func(_ *testing.T, path string) string { return path }, "seed kubeconfig"},
		{"seed kubeconfig alias", func(t *testing.T, path string) string {
			alias := filepath.Join(t.TempDir(), "alias")
			require.NoError(t, os.Symlink(path, alias))
			return alias
		}, "seed kubeconfig"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSiteFixture(t, true)
			err := f.run(t, func(_ context.Context, seed nvkedeploy.BundleDeployer) (string, error) {
				return tc.target(t, seed.Kubeconfig), nil
			})
			require.ErrorContains(t, err, tc.wantError)
			f.checkSyncs(t, "seed")
		})
	}

	t.Run("seed teardown failure", func(t *testing.T) {
		f := newSiteFixture(t, true)
		f.deleteErr = errors.New("seed teardown failed")
		err := f.run(t, func(context.Context, nvkedeploy.BundleDeployer) (string, error) { return f.siteConfig, nil })
		require.ErrorIs(t, err, f.deleteErr)
		f.checkSyncs(t, "seed")
	})

	t.Run("site Helmfile failure", func(t *testing.T) {
		f := newSiteFixture(t, true)
		t.Setenv("FAIL_TARGET", f.siteConfig)
		err := f.run(t, func(context.Context, nvkedeploy.BundleDeployer) (string, error) { return f.siteConfig, nil })
		require.ErrorContains(t, err, "install management-plane stack")
		f.checkSyncs(t, "seed", "site")
	})
}
