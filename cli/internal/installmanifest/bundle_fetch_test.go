// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package installmanifest_test

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content/memory"

	"github.com/dsx-ai-factory/nvke/cli/internal/helmfile"
	"github.com/dsx-ai-factory/nvke/cli/internal/helmfile/helmfiletest"
	"github.com/dsx-ai-factory/nvke/cli/internal/installmanifest"
)

const artifactType = "application/vnd.nvke.install.v1"

func localBundle(t *testing.T, members []helmfiletest.TarMember) installmanifest.BundleDescriptor {
	t.Helper()
	archive := helmfiletest.BundleArchive(t, members...)
	path := filepath.Join(t.TempDir(), "bundle.tar.gz")
	require.NoError(t, os.WriteFile(path, archive, 0o600))
	return installmanifest.BundleDescriptor{LocalArchive: path, Digest: digest.FromBytes(archive).String(), DeploymentTool: installmanifest.Helmfile}
}

func unsignedFetcher(t *testing.T) installmanifest.BundleFetcher {
	return installmanifest.BundleFetcher{TempParent: t.TempDir(), Policy: installmanifest.SignerPolicy{AllowUnsignedLocal: true}}
}

type (
	selectedBundles = map[installmanifest.BundleType]installmanifest.BundleDescriptor
	fetchedBundles  = map[installmanifest.BundleType]installmanifest.FetchedBundle
)

func unexpectedUse(t *testing.T) func(fetchedBundles) error {
	return func(fetchedBundles) error { t.Fatal("unexpected use of invalid bundles"); return nil }
}

func requireEmptyTempParent(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func unpackedSeedEntrypoints(t *testing.T, tempParent string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(tempParent, "*", "seed", helmfile.Entrypoint))
	require.NoError(t, err)
	return matches
}

// pushBundle stores one layer under a manifest of the given artifact type and returns the manifest digest.
func pushBundle(t *testing.T, artifact, layerType string, content []byte) (*memory.Store, string) {
	t.Helper()
	ctx := t.Context()
	store := memory.New()
	layer, err := oras.PushBytes(ctx, store, layerType, content)
	require.NoError(t, err)
	desc, err := oras.PackManifest(ctx, store, oras.PackManifestVersion1_1, artifact, oras.PackManifestOptions{Layers: []ocispec.Descriptor{layer}})
	require.NoError(t, err)
	require.NoError(t, store.Tag(ctx, desc, desc.Digest.String()))
	return store, desc.Digest.String()
}

// fakeCosign makes script the only cosign on PATH.
func fakeCosign(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cosign"), []byte(script), 0o700))
	t.Setenv("PATH", dir)
}

// The recording Cosign also reports whether a seed was already extracted.
const recordingCosign = `#!/bin/sh
printf '%s\n' "$@" > "$ARG_LOG"
for seed in "$TEMP_PARENT"/*/seed; do [ -e "$seed" ] && echo extracted >> "$ARG_LOG"; done
exit "${COSIGN_EXIT:-0}"
`

func TestFetchManagementPlaneOnly(t *testing.T) {
	fetcher := unsignedFetcher(t)
	site := localBundle(t, helmfiletest.BundleMembers("chart"))
	var diagnostics bytes.Buffer
	err := fetcher.WithFetchedBundles(t.Context(), selectedBundles{installmanifest.ManagementPlaneBundle: site}, &diagnostics, func(fetched fetchedBundles) error {
		require.Len(t, fetched, 1)
		managementPlane := fetched[installmanifest.ManagementPlaneBundle]
		require.False(t, managementPlane.Verified)
		require.Equal(t, installmanifest.Helmfile, managementPlane.DeploymentTool)
		require.FileExists(t, filepath.Join(managementPlane.Directory, helmfile.Entrypoint))
		require.NoDirExists(t, filepath.Join(filepath.Dir(managementPlane.Directory), "seed"))
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, "management-plane bundle "+site.Digest+" is unsigned; install is unverified\n", diagnostics.String())
	requireEmptyTempParent(t, fetcher.TempParent)
}

func TestRejectsSelectionBeforeDownload(t *testing.T) {
	// The seed's archive is missing, so reading it before the check would fail with a different error.
	seed := localBundle(t, helmfiletest.BundleMembers("chart"))
	seed.LocalArchive = filepath.Join(t.TempDir(), "missing.tar.gz")
	withManagementPlane := func(edit func(*installmanifest.BundleDescriptor)) selectedBundles {
		managementPlane := seed
		edit(&managementPlane)
		return selectedBundles{installmanifest.SeedBundle: seed, installmanifest.ManagementPlaneBundle: managementPlane}
	}
	inRegistry := func(repository string) func(*installmanifest.BundleDescriptor) {
		return func(d *installmanifest.BundleDescriptor) { d.Repository, d.LocalArchive = repository, "" }
	}
	for _, tc := range []struct {
		name     string
		selected selectedBundles
		want     string
	}{
		{"empty selection", selectedBundles{}, "at least one selected bundle"},
		{"bundle type", selectedBundles{"tenant": seed}, `unknown bundle type "tenant", expected one of ["seed" "management-plane"]`},
		{"deployment tool", withManagementPlane(func(d *installmanifest.BundleDescriptor) { d.DeploymentTool = "argocd" }), `unsupported deployment tool "argocd"`},
		{"digest", withManagementPlane(func(d *installmanifest.BundleDescriptor) { d.Digest = "sha256:short" }), "expected a pinned SHA-256 digest"},
		{"digest algorithm", withManagementPlane(func(d *installmanifest.BundleDescriptor) { d.Digest = digest.SHA512.FromString("bundle").String() }), "expected a pinned SHA-256 digest"},
		{"relative local archive", withManagementPlane(func(d *installmanifest.BundleDescriptor) { d.LocalArchive = "bundle.tar.gz" }), "must be absolute"},
		{"repository and local archive", withManagementPlane(func(d *installmanifest.BundleDescriptor) { d.Repository = "example.org/nvke/site" }), "either a repository or a local archive"},
		{"repository with a tag", withManagementPlane(inRegistry("example.org/nvke/site:latest")), "without a tag or digest"},
		{"repository with an empty tag", withManagementPlane(inRegistry("example.org/nvke/site:")), "without a tag or digest"},
		{"repository with an empty digest", withManagementPlane(inRegistry("example.org/nvke/site@")), "without a tag or digest"},
		{"registry host without a dot or a port", withManagementPlane(inRegistry("registry/nvke/site")), "must contain a dot or a port"},
		{"registry host that starts with a dash", withManagementPlane(inRegistry("--output-file=example.org/nvke/site")), "must not start with a dash"},
		{"no signer key", withManagementPlane(inRegistry("example.org/nvke/site")), "Cosign public key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fetcher := unsignedFetcher(t)
			fetcher.OpenRepository = func(string) (oras.ReadOnlyTarget, error) {
				t.Fatal("unexpected repository access")
				return nil, nil
			}
			err := fetcher.WithFetchedBundles(t.Context(), tc.selected, io.Discard, unexpectedUse(t))
			require.ErrorContains(t, err, tc.want)
			if len(tc.selected) == 2 {
				require.ErrorContains(t, err, "management-plane bundle")
			}
			requireEmptyTempParent(t, fetcher.TempParent)
		})
	}
}

func TestRejectsMissingDiagnosticsCallbackAndOpener(t *testing.T) {
	local := selectedBundles{installmanifest.SeedBundle: localBundle(t, helmfiletest.BundleMembers("chart"))}
	inRegistry := selectedBundles{installmanifest.SeedBundle: {
		Repository: "example.org/nvke/seed", Digest: digest.FromString("manifest").String(), DeploymentTool: installmanifest.Helmfile,
	}}
	for _, tc := range []struct {
		name        string
		selected    selectedBundles
		diagnostics io.Writer
		use         func(fetchedBundles) error
		want        string
	}{
		{"no diagnostics", local, nil, unexpectedUse(t), "requires diagnostics and a fetched bundle callback"},
		{"no callback", local, io.Discard, nil, "requires diagnostics and a fetched bundle callback"},
		{"no repository opener", inRegistry, io.Discard, unexpectedUse(t), "requires a repository opener"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fetcher := unsignedFetcher(t)
			fetcher.Policy.PublicKey = "operator.pub"
			err := fetcher.WithFetchedBundles(t.Context(), tc.selected, tc.diagnostics, tc.use)
			require.ErrorContains(t, err, tc.want)
			requireEmptyTempParent(t, fetcher.TempParent)
		})
	}
}

func TestInvalidSecondBundleStopsBeforeUse(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func([]helmfiletest.TarMember) []helmfiletest.TarMember
		want   string
	}{
		{"chart mismatch", func(m []helmfiletest.TarMember) []helmfiletest.TarMember {
			m[len(m)-1].Data = "changed"
			return m
		}, "chart digest mismatch"},
		{"link", func(m []helmfiletest.TarMember) []helmfiletest.TarMember {
			return append(m, helmfiletest.TarMember{Name: "values/linked.yaml", Type: tar.TypeSymlink})
		}, "unsupported type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fetcher := unsignedFetcher(t)
			first := localBundle(t, helmfiletest.BundleMembers("chart"))
			second := localBundle(t, tc.change(helmfiletest.BundleMembers("chart")))
			selected := selectedBundles{installmanifest.SeedBundle: first, installmanifest.ManagementPlaneBundle: second}
			err := fetcher.WithFetchedBundles(t.Context(), selected, io.Discard, unexpectedUse(t))
			require.ErrorContains(t, err, "verify and unpack management-plane bundle")
			require.ErrorContains(t, err, tc.want)
			requireEmptyTempParent(t, fetcher.TempParent)
		})
	}
}

func TestCancelDuringSecondBundle(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fetcher := unsignedFetcher(t)
	fetcher.Policy.PublicKey = "operator.pub"
	fetcher.OpenRepository = func(string) (oras.ReadOnlyTarget, error) {
		require.Empty(t, unpackedSeedEntrypoints(t, fetcher.TempParent))
		cancel()
		return nil, ctx.Err()
	}
	first := localBundle(t, helmfiletest.BundleMembers("chart"))
	second := installmanifest.BundleDescriptor{Repository: "example.org/bundles/site", Digest: first.Digest, DeploymentTool: installmanifest.Helmfile}
	selected := selectedBundles{installmanifest.SeedBundle: first, installmanifest.ManagementPlaneBundle: second}
	err := fetcher.WithFetchedBundles(ctx, selected, io.Discard, unexpectedUse(t))
	require.ErrorIs(t, err, context.Canceled)
	requireEmptyTempParent(t, fetcher.TempParent)
}

type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(p []byte) (int, error) { return w(p) }

func TestCancelAfterSeedFetched(t *testing.T) {
	for _, tc := range []struct {
		name             string
		withSecondBundle bool
	}{
		{"second bundle pending", true},
		{"seed only", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			fetcher := unsignedFetcher(t)
			diagnostics := writerFunc(func(p []byte) (int, error) {
				require.Len(t, unpackedSeedEntrypoints(t, fetcher.TempParent), 1)
				require.Contains(t, string(p), "seed bundle")
				cancel()
				return len(p), nil
			})
			first := localBundle(t, helmfiletest.BundleMembers("chart"))
			selected := selectedBundles{installmanifest.SeedBundle: first}
			if tc.withSecondBundle {
				selected[installmanifest.ManagementPlaneBundle] = localBundle(t, helmfiletest.BundleMembers("chart"))
			}
			err := fetcher.WithFetchedBundles(ctx, selected, diagnostics, unexpectedUse(t))
			require.ErrorIs(t, err, context.Canceled)
			requireEmptyTempParent(t, fetcher.TempParent)
		})
	}
}

func TestRegistryBundleTypeAndSignature(t *testing.T) {
	bundle := helmfiletest.BundleArchive(t, helmfiletest.BundleMembers("chart")...)
	for _, tc := range []struct {
		name, artifact, layer string
		content               []byte
		rejectSignature       bool
		want                  string
	}{
		{name: "valid", artifact: artifactType, layer: helmfile.BundleMediaType, content: bundle},
		{name: "invalid signature", artifact: artifactType, layer: helmfile.BundleMediaType, content: bundle, rejectSignature: true, want: "verify signature"},
		// Content with a rejected signature must not reach the extractor.
		{name: "invalid signature on unreadable content", artifact: artifactType, layer: helmfile.BundleMediaType, content: []byte("not an archive"), rejectSignature: true, want: "verify signature"},
		{name: "incorrect artifact", artifact: "application/octet-stream", layer: helmfile.BundleMediaType, content: bundle, want: "expected artifact type"},
		{name: "incorrect layer", artifact: artifactType, layer: "application/octet-stream", content: bundle, want: "expected artifact type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, pin := pushBundle(t, tc.artifact, tc.layer, tc.content)
			log := filepath.Join(t.TempDir(), "args")
			tempParent := t.TempDir()
			t.Setenv("ARG_LOG", log)
			t.Setenv("TEMP_PARENT", tempParent)
			if tc.rejectSignature {
				t.Setenv("COSIGN_EXIT", "1")
			}
			fakeCosign(t, recordingCosign)

			const repo = "example.org/nvke/seed"
			fetcher := installmanifest.BundleFetcher{
				TempParent:     tempParent,
				OpenRepository: func(r string) (oras.ReadOnlyTarget, error) { require.Equal(t, repo, r); return store, nil },
				Policy:         installmanifest.SignerPolicy{PublicKey: "operator.pub", AllowUnsignedLocal: true},
			}
			seed := installmanifest.BundleDescriptor{Repository: repo, Digest: pin, DeploymentTool: installmanifest.Helmfile}
			used := false
			var diagnostics bytes.Buffer
			err := fetcher.WithFetchedBundles(t.Context(), selectedBundles{installmanifest.SeedBundle: seed}, &diagnostics, func(fetched fetchedBundles) error {
				used = true
				require.True(t, fetched[installmanifest.SeedBundle].Verified)
				return nil
			})
			requireEmptyTempParent(t, tempParent)
			require.Empty(t, diagnostics.String())
			if tc.want == "" {
				require.NoError(t, err)
				require.True(t, used)
			} else {
				require.ErrorContains(t, err, tc.want)
				require.False(t, used)
			}
			if tc.want == "expected artifact type" {
				require.NoFileExists(t, log, "Cosign must not run for an unexpected artifact")
				return
			}
			args, err := os.ReadFile(log)
			require.NoError(t, err)
			require.Equal(t, []string{"verify", "--key", "operator.pub", repo + "@" + pin}, strings.Fields(string(args)))
		})
	}
}

func TestCosignArgumentsFollowSignerPolicy(t *testing.T) {
	const repo = "registry.example.org:5000/nvke/seed"
	store, pin := pushBundle(t, artifactType, helmfile.BundleMediaType, helmfiletest.BundleArchive(t, helmfiletest.BundleMembers("chart")...))
	for _, tc := range []struct {
		name   string
		policy installmanifest.SignerPolicy
		want   []string
	}{
		{"offline key", installmanifest.SignerPolicy{OfflineKey: true}, []string{"--insecure-ignore-tlog", "--offline", "--trusted-root", "key-trusted-root.json"}},
		{"plain HTTP host", installmanifest.SignerPolicy{PlainHTTP: []string{"registry.example.org:5000"}}, []string{"--allow-http-registry"}},
		{"plain HTTP for another host", installmanifest.SignerPolicy{PlainHTTP: []string{"registry.example.org"}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "args")
			tempParent := t.TempDir()
			t.Setenv("ARG_LOG", log)
			t.Setenv("TEMP_PARENT", tempParent)
			fakeCosign(t, recordingCosign)

			tc.policy.PublicKey = "operator.pub"
			fetcher := installmanifest.BundleFetcher{
				TempParent:     tempParent,
				OpenRepository: func(string) (oras.ReadOnlyTarget, error) { return store, nil },
				Policy:         tc.policy,
			}
			seed := installmanifest.BundleDescriptor{Repository: repo, Digest: pin, DeploymentTool: installmanifest.Helmfile}
			err := fetcher.WithFetchedBundles(t.Context(), selectedBundles{installmanifest.SeedBundle: seed}, io.Discard, func(fetchedBundles) error { return nil })
			require.NoError(t, err)

			recorded, err := os.ReadFile(log)
			require.NoError(t, err)
			args := strings.Fields(string(recorded))
			for i, arg := range args {
				// The trusted root is written under the temporary directory, whose name is random.
				if strings.HasPrefix(arg, tempParent) {
					args[i] = filepath.Base(arg)
				}
			}
			want := append([]string{"verify", "--key", "operator.pub"}, tc.want...)
			require.Equal(t, append(want, repo+"@"+pin), args)
		})
	}
}

func TestCancelledSignatureCheckDoesNotWaitForOpenOutput(t *testing.T) {
	store, pin := pushBundle(t, artifactType, helmfile.BundleMediaType, helmfiletest.BundleArchive(t, helmfiletest.BundleMembers("chart")...))
	// The background process outlives Cosign and keeps its output open.
	fakeCosign(t, `#!/bin/sh
/bin/sleep 20 &
echo started >&2
wait
`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fetcher := installmanifest.BundleFetcher{
		TempParent:     t.TempDir(),
		OpenRepository: func(string) (oras.ReadOnlyTarget, error) { return store, nil },
		Policy:         installmanifest.SignerPolicy{PublicKey: "operator.pub"},
	}
	seed := installmanifest.BundleDescriptor{Repository: "example.org/nvke/seed", Digest: pin, DeploymentTool: installmanifest.Helmfile}
	diagnostics := writerFunc(func(p []byte) (int, error) { cancel(); return len(p), nil })

	start := time.Now()
	err := fetcher.WithFetchedBundles(ctx, selectedBundles{installmanifest.SeedBundle: seed}, diagnostics, unexpectedUse(t))
	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, time.Since(start), 10*time.Second)
	requireEmptyTempParent(t, fetcher.TempParent)
}

func TestLocalArchiveMustBeABoundedRegularFile(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))
	oversize := filepath.Join(dir, "oversize.tar.gz")
	require.NoError(t, os.WriteFile(oversize, nil, 0o600))
	require.NoError(t, os.Truncate(oversize, 150<<20+1))
	for _, tc := range []struct{ name, path string }{
		{"directory", dir},
		{"FIFO without a writer", fifo},
		{"file over the size limit", oversize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fetcher := unsignedFetcher(t)
			local := installmanifest.BundleDescriptor{LocalArchive: tc.path, Digest: digest.FromString("bundle").String(), DeploymentTool: installmanifest.Helmfile}
			err := fetcher.WithFetchedBundles(t.Context(), selectedBundles{installmanifest.SeedBundle: local}, io.Discard, unexpectedUse(t))
			require.ErrorContains(t, err, "local bundle must be a regular file of at most 150 MiB")
			requireEmptyTempParent(t, fetcher.TempParent)
		})
	}
}

func TestUnsignedLocalRequiresOptInAndPin(t *testing.T) {
	local := localBundle(t, helmfiletest.BundleMembers("chart"))
	fetcher := installmanifest.BundleFetcher{TempParent: t.TempDir()}
	err := fetcher.WithFetchedBundles(t.Context(), selectedBundles{installmanifest.SeedBundle: local}, io.Discard, unexpectedUse(t))
	require.ErrorContains(t, err, "operator opt-in")
	local.Digest = digest.FromString("other archive").String()
	fetcher.Policy.AllowUnsignedLocal = true
	err = fetcher.WithFetchedBundles(t.Context(), selectedBundles{installmanifest.SeedBundle: local}, io.Discard, unexpectedUse(t))
	require.ErrorContains(t, err, "local bundle digest is")
	requireEmptyTempParent(t, fetcher.TempParent)
}
