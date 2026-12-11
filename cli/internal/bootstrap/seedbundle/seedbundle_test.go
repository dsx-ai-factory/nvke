// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package seedbundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content/memory"

	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/engine"
)

const fixtureState = "releases:\n  - name: postgres\n    namespace: postgres\n    chart: ./charts/postgres.tgz\n"

type member struct {
	name, data string
	kind       byte
}

func archive(t *testing.T, members ...member) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	w := tar.NewWriter(gz)
	for _, m := range members {
		require.NoError(t, w.WriteHeader(&tar.Header{Name: m.name, Typeflag: m.kind, Mode: 0o644, Size: int64(len(m.data))}))
		_, err := io.WriteString(w, m.data)
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

func fixtureMembers() []member {
	return []member{
		{entrypoint, fixtureState, tar.TypeReg},
		{"charts.sha256", digest.FromString("chart").Encoded() + "  charts/postgres.tgz\n", tar.TypeReg},
		{"./charts/postgres.tgz", "chart", tar.TypeReg},
	}
}

func localDescriptor(t *testing.T, members []member) Descriptor {
	t.Helper()
	raw := archive(t, members...)
	path := filepath.Join(t.TempDir(), "fixture.tar.gz")
	require.NoError(t, os.WriteFile(path, raw, 0o600))
	return Descriptor{LocalArchive: path, Digest: digest.FromBytes(raw).String()}
}

type runnerFunc func(context.Context, map[string]string, string, ...string) (string, error)

func (r runnerFunc) Run(ctx context.Context, env map[string]string, name string, args ...string) (string, error) {
	return r(ctx, env, name, args...)
}

func TestPreflightBeforeKind(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func([]member) []member
		want   string
	}{
		{"second chart mismatch", func(m []member) []member {
			m[2].data = "changed"
			return m
		}, "chart digest mismatch"},
		{"unlisted release chart", func(m []member) []member {
			m[0].data = strings.ReplaceAll(fixtureState, "postgres.tgz", "other.tgz")
			return m
		}, "checksummed local chart"},
		{"remote chart", func(m []member) []member {
			m[0].data = strings.ReplaceAll(fixtureState, "./charts/postgres.tgz", "remote/postgres")
			return m
		}, "checksummed local chart"},
		{"nested states", func(m []member) []member {
			m[0].data += "helmfiles: [other.yaml]\n"
			return m
		}, "field helmfiles"},
		{"multiple states", func(m []member) []member {
			m[0].data += "---\n" + fixtureState
			return m
		}, "one Helmfile document"},
		{"unsafe name", func(m []member) []member { return append(m, member{"../outside", "", tar.TypeReg}) }, "unsupported bundle file"},
		{"link", func(m []member) []member { return append(m, member{"values/linked.yaml", "", tar.TypeSymlink}) }, "unsupported type"},
		{"duplicate file", func(m []member) []member { return append(m, member{"charts/postgres.tgz", "other", tar.TypeReg}) }, "duplicate"},
		{"encoded expression", func(m []member) []member {
			m[0].data += "    values: [{label: \"\\u007b\\u007b .Release.Name }}\"}]\n"
			return m
		}, "literal inline values"},
		{"external values", func(m []member) []member {
			m[0].data += "    values: [../outside.yaml]\n"
			return m
		}, "unsupported values path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := noClusterConfig(t)
			first := localDescriptor(t, fixtureMembers())
			second := localDescriptor(t, tc.change(fixtureMembers()))
			source := BundleSource{Policy: SignerPolicy{AllowUnsignedLocal: true}}
			err := WithSeed(t.Context(), Selection{Seed: first, ManagementPlane: &second}, source, cfg, unexpectedReady(t))
			require.ErrorContains(t, err, "stage management plane")
			require.ErrorContains(t, err, tc.want)
			requireEmptyStage(t, cfg.StagingParent)
		})
	}
}

func noClusterConfig(t *testing.T) SeedConfig {
	t.Helper()
	runner := runnerFunc(func(context.Context, map[string]string, string, ...string) (string, error) {
		t.Fatal("unexpected Kind operation before verification")
		return "", nil
	})
	return SeedConfig{Engine: engine.New(runner, nil), Kind: engine.Config{ClusterName: "preflight-test"}, StagingParent: t.TempDir(), Diagnostics: io.Discard}
}

func unexpectedReady(t *testing.T) func(SeedInstall) error {
	return func(SeedInstall) error { t.Fatal("unexpected ready callback"); return nil }
}

func requireEmptyStage(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestCancelDuringSecondRole(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg := noClusterConfig(t)
	first := localDescriptor(t, fixtureMembers())
	second := Descriptor{Repository: "example.org/bundles/site", Digest: first.Digest}
	source := BundleSource{Policy: SignerPolicy{AllowUnsignedLocal: true, PublicKey: "operator.pub"}, OpenRepository: func(string) (oras.ReadOnlyTarget, error) {
		matches, err := filepath.Glob(filepath.Join(cfg.StagingParent, "*", "seed", entrypoint))
		require.NoError(t, err)
		require.Empty(t, matches)
		cancel()
		return nil, ctx.Err()
	}}
	err := WithSeed(ctx, Selection{Seed: first, ManagementPlane: &second}, source, cfg, unexpectedReady(t))
	require.ErrorIs(t, err, context.Canceled)
	requireEmptyStage(t, cfg.StagingParent)
}

type cancelAfterStage func([]byte) (int, error)

func (w cancelAfterStage) Write(p []byte) (int, error) { return w(p) }

func TestCancelAfterSeedStaged(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg := noClusterConfig(t)
	cfg.Diagnostics = cancelAfterStage(func(p []byte) (int, error) {
		matches, err := filepath.Glob(filepath.Join(cfg.StagingParent, "*", "seed", entrypoint))
		require.NoError(t, err)
		require.Len(t, matches, 1)
		require.Contains(t, string(p), "seed bundle")
		cancel()
		return len(p), nil
	})
	first := localDescriptor(t, fixtureMembers())
	second := localDescriptor(t, fixtureMembers())
	err := WithSeed(ctx, Selection{Seed: first, ManagementPlane: &second}, BundleSource{Policy: SignerPolicy{AllowUnsignedLocal: true}}, cfg, unexpectedReady(t))
	require.ErrorIs(t, err, context.Canceled)
	requireEmptyStage(t, cfg.StagingParent)
}

func TestOCISubjectAndFormat(t *testing.T) {
	raw := archive(t, fixtureMembers()...)
	for _, tc := range []struct {
		name, artifact, layer string
		reject                bool
	}{
		{"valid", artifactType, layerType, false},
		{"invalid signature", artifactType, layerType, true},
		{"incorrect artifact", "application/octet-stream", layerType, false},
		{"incorrect layer", artifactType, "application/octet-stream", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store := memory.New()
			layer, err := oras.PushBytes(ctx, store, tc.layer, raw)
			require.NoError(t, err)
			desc, err := oras.PackManifest(ctx, store, oras.PackManifestVersion1_1, tc.artifact, oras.PackManifestOptions{Layers: []ocispec.Descriptor{layer}})
			require.NoError(t, err)
			require.NoError(t, store.Tag(ctx, desc, desc.Digest.String()))
			dir := t.TempDir()
			log := filepath.Join(dir, "args")
			t.Setenv("ARG_LOG", log)
			status := "0"
			if tc.reject {
				status = "1"
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, "cosign"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$ARG_LOG\"\nexit "+status+"\n"), 0o700))
			t.Setenv("PATH", dir)
			repo := "example.org/nvke/seed"
			source := BundleSource{OpenRepository: func(r string) (oras.ReadOnlyTarget, error) { require.Equal(t, repo, r); return store, nil }, Policy: SignerPolicy{PublicKey: "operator.pub", AllowUnsignedLocal: true}}
			d := Descriptor{Repository: repo, Digest: desc.Digest.String()}
			raw, err := source.download(ctx, d)
			if tc.artifact != artifactType || tc.layer != layerType {
				require.ErrorContains(t, err, "expected an NVKE install artifact")
				require.NoFileExists(t, log)
				return
			}
			require.NoError(t, err)
			bundle, err := source.stage(ctx, t.TempDir(), "seed", d, raw, io.Discard)
			if tc.reject {
				require.ErrorContains(t, err, "verify signature")
			} else {
				require.NoError(t, err)
				require.True(t, bundle.Verified)
			}
			args, readErr := os.ReadFile(log)
			require.NoError(t, readErr)
			require.Equal(t, []string{"verify", "--key", "operator.pub", repo + "@" + desc.Digest.String()}, strings.Fields(string(args)))
		})
	}
}

func TestUnsignedLocalRequiresOptInAndPin(t *testing.T) {
	cfg := noClusterConfig(t)
	local := localDescriptor(t, fixtureMembers())
	err := WithSeed(t.Context(), Selection{Seed: local}, BundleSource{}, cfg, unexpectedReady(t))
	require.ErrorContains(t, err, "operator opt-in")
	local.Digest = digest.FromString("other archive").String()
	err = WithSeed(t.Context(), Selection{Seed: local}, BundleSource{Policy: SignerPolicy{AllowUnsignedLocal: true}}, cfg, unexpectedReady(t))
	require.ErrorContains(t, err, "size or digest mismatch")
	requireEmptyStage(t, cfg.StagingParent)
}

// Exercise both installs through WithSeed's normal entry point. Only the external
// Kind, API server and Helmfile processes are replaced.
func TestWithSeedRetainsBothRolesThroughRetry(t *testing.T) {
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
	cfg := noClusterConfig(t)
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
	seed := localDescriptor(t, fixtureMembers())
	site := localDescriptor(t, fixtureMembers())
	source := BundleSource{Policy: SignerPolicy{AllowUnsignedLocal: true}}
	err := WithSeed(ctx, Selection{Seed: seed, ManagementPlane: &site}, source, cfg, func(install SeedInstall) error {
		require.False(t, install.Seed.Verified)
		require.NotNil(t, install.ManagementPlane)
		require.NotEqual(t, install.Seed.Directory, install.ManagementPlane.Directory)
		require.FileExists(t, filepath.Join(install.ManagementPlane.Directory, install.ManagementPlane.Entrypoint))
		require.NoError(t, os.Remove(seed.LocalArchive))
		require.NoError(t, install.Install(ctx))
		records, err := os.ReadFile(os.Getenv("SYNC_LOG"))
		require.NoError(t, err)
		lines := strings.Split(strings.TrimSpace(string(records)), "\n")
		require.Len(t, lines, 2)
		require.Equal(t, lines[0], lines[1])
		require.Contains(t, lines[0], install.Kubeconfig)
		require.Contains(t, lines[0], "--file "+entrypoint+" sync --skip-deps")
		require.Equal(t, int32(6), creates.Load())
		cancel()
		return ctx.Err()
	})
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, deleted)
	requireEmptyStage(t, cfg.StagingParent)
}

func TestArchiveLimits(t *testing.T) {
	raw := archive(t, fixtureMembers()...)
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"gzip trailer truncated", raw[:len(raw)-2]},
		{"second gzip stream", bytes.Join([][]byte{raw, raw}, nil)},
		{"oversize metadata", archive(t, member{entrypoint, strings.Repeat("a", 1<<20+1), tar.TypeReg})},
	} {
		t.Run(tc.name, func(t *testing.T) { require.Error(t, extract(t.Context(), tc.raw, t.TempDir())) })
	}
}
