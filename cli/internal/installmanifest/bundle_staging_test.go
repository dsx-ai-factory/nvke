// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package installmanifest_test

import (
	"archive/tar"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

func unsignedSource(t *testing.T) installmanifest.BundleSource {
	return installmanifest.BundleSource{StagingParent: t.TempDir(), Policy: installmanifest.SignerPolicy{AllowUnsignedLocal: true}}
}

type (
	selectedBundles = map[installmanifest.BundleType]installmanifest.BundleDescriptor
	stagedBundles   = map[installmanifest.BundleType]installmanifest.StagedBundle
)

func unexpectedUse(t *testing.T) func(stagedBundles) error {
	return func(stagedBundles) error { t.Fatal("unexpected use of invalid bundles"); return nil }
}

func requireEmptyStage(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestStageManagementPlaneOnly(t *testing.T) {
	source := unsignedSource(t)
	site := localBundle(t, helmfiletest.BundleMembers("chart"))
	err := source.WithStagedBundles(t.Context(), selectedBundles{installmanifest.ManagementPlaneBundle: site}, io.Discard, func(staged stagedBundles) error {
		require.Len(t, staged, 1)
		managementPlane := staged[installmanifest.ManagementPlaneBundle]
		require.False(t, managementPlane.Verified)
		require.Equal(t, installmanifest.Helmfile, managementPlane.DeploymentTool)
		require.FileExists(t, filepath.Join(managementPlane.Directory, helmfile.Entrypoint))
		require.NoDirExists(t, filepath.Join(filepath.Dir(managementPlane.Directory), "seed"))
		return nil
	})
	require.NoError(t, err)
	requireEmptyStage(t, source.StagingParent)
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
		{"relative local archive", withManagementPlane(func(d *installmanifest.BundleDescriptor) { d.LocalArchive = "bundle.tar.gz" }), "must be absolute"},
		{"repository and local archive", withManagementPlane(func(d *installmanifest.BundleDescriptor) { d.Repository = "example.org/nvke/site" }), "either a repository or a local archive"},
		{"repository with a tag", withManagementPlane(inRegistry("example.org/nvke/site:latest")), "without a tag or digest"},
		{"no signer key", withManagementPlane(inRegistry("example.org/nvke/site")), "Cosign public key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := unsignedSource(t)
			source.OpenRepository = func(string) (oras.ReadOnlyTarget, error) {
				t.Fatal("unexpected repository access")
				return nil, nil
			}
			err := source.WithStagedBundles(t.Context(), tc.selected, io.Discard, unexpectedUse(t))
			require.ErrorContains(t, err, tc.want)
			if len(tc.selected) == 2 {
				require.ErrorContains(t, err, "management-plane bundle")
			}
			requireEmptyStage(t, source.StagingParent)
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
			source := unsignedSource(t)
			first := localBundle(t, helmfiletest.BundleMembers("chart"))
			second := localBundle(t, tc.change(helmfiletest.BundleMembers("chart")))
			selected := selectedBundles{installmanifest.SeedBundle: first, installmanifest.ManagementPlaneBundle: second}
			err := source.WithStagedBundles(t.Context(), selected, io.Discard, unexpectedUse(t))
			require.ErrorContains(t, err, "stage management-plane bundle")
			require.ErrorContains(t, err, tc.want)
			requireEmptyStage(t, source.StagingParent)
		})
	}
}

func TestCancelDuringSecondBundle(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	source := unsignedSource(t)
	source.Policy.PublicKey = "operator.pub"
	source.OpenRepository = func(string) (oras.ReadOnlyTarget, error) {
		matches, err := filepath.Glob(filepath.Join(source.StagingParent, "*", "seed", helmfile.Entrypoint))
		require.NoError(t, err)
		require.Empty(t, matches)
		cancel()
		return nil, ctx.Err()
	}
	first := localBundle(t, helmfiletest.BundleMembers("chart"))
	second := installmanifest.BundleDescriptor{Repository: "example.org/bundles/site", Digest: first.Digest, DeploymentTool: installmanifest.Helmfile}
	selected := selectedBundles{installmanifest.SeedBundle: first, installmanifest.ManagementPlaneBundle: second}
	err := source.WithStagedBundles(ctx, selected, io.Discard, unexpectedUse(t))
	require.ErrorIs(t, err, context.Canceled)
	requireEmptyStage(t, source.StagingParent)
}

type cancelAfterStage func([]byte) (int, error)

func (w cancelAfterStage) Write(p []byte) (int, error) { return w(p) }

func TestCancelAfterSeedStaged(t *testing.T) {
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
			source := unsignedSource(t)
			diagnostics := cancelAfterStage(func(p []byte) (int, error) {
				matches, err := filepath.Glob(filepath.Join(source.StagingParent, "*", "seed", helmfile.Entrypoint))
				require.NoError(t, err)
				require.Len(t, matches, 1)
				require.Contains(t, string(p), "seed bundle")
				cancel()
				return len(p), nil
			})
			first := localBundle(t, helmfiletest.BundleMembers("chart"))
			selected := selectedBundles{installmanifest.SeedBundle: first}
			if tc.withSecondBundle {
				selected[installmanifest.ManagementPlaneBundle] = localBundle(t, helmfiletest.BundleMembers("chart"))
			}
			err := source.WithStagedBundles(ctx, selected, diagnostics, unexpectedUse(t))
			require.ErrorIs(t, err, context.Canceled)
			requireEmptyStage(t, source.StagingParent)
		})
	}
}

func TestOCISubjectAndFormat(t *testing.T) {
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
			ctx := t.Context()
			store := memory.New()
			layer, err := oras.PushBytes(ctx, store, tc.layer, tc.content)
			require.NoError(t, err)
			desc, err := oras.PackManifest(ctx, store, oras.PackManifestVersion1_1, tc.artifact, oras.PackManifestOptions{Layers: []ocispec.Descriptor{layer}})
			require.NoError(t, err)
			require.NoError(t, store.Tag(ctx, desc, desc.Digest.String()))

			// The recording Cosign also reports whether a seed was already extracted.
			dir := t.TempDir()
			log := filepath.Join(dir, "args")
			staging := t.TempDir()
			t.Setenv("ARG_LOG", log)
			t.Setenv("STAGING", staging)
			status := "0"
			if tc.rejectSignature {
				status = "1"
			}
			cosign := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$ARG_LOG\"\nfor seed in \"$STAGING\"/*/seed; do [ -e \"$seed\" ] && echo extracted >> \"$ARG_LOG\"; done\nexit " + status + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(dir, "cosign"), []byte(cosign), 0o700))
			t.Setenv("PATH", dir)

			const repo = "example.org/nvke/seed"
			source := installmanifest.BundleSource{
				StagingParent:  staging,
				OpenRepository: func(r string) (oras.ReadOnlyTarget, error) { require.Equal(t, repo, r); return store, nil },
				Policy:         installmanifest.SignerPolicy{PublicKey: "operator.pub", AllowUnsignedLocal: true},
			}
			seed := installmanifest.BundleDescriptor{Repository: repo, Digest: desc.Digest.String(), DeploymentTool: installmanifest.Helmfile}
			used := false
			err = source.WithStagedBundles(ctx, selectedBundles{installmanifest.SeedBundle: seed}, io.Discard, func(staged stagedBundles) error {
				used = true
				require.True(t, staged[installmanifest.SeedBundle].Verified)
				return nil
			})
			requireEmptyStage(t, staging)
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
			require.Equal(t, []string{"verify", "--key", "operator.pub", repo + "@" + desc.Digest.String()}, strings.Fields(string(args)))
		})
	}
}

func TestUnsignedLocalRequiresOptInAndPin(t *testing.T) {
	local := localBundle(t, helmfiletest.BundleMembers("chart"))
	source := installmanifest.BundleSource{StagingParent: t.TempDir()}
	err := source.WithStagedBundles(t.Context(), selectedBundles{installmanifest.SeedBundle: local}, io.Discard, unexpectedUse(t))
	require.ErrorContains(t, err, "operator opt-in")
	local.Digest = digest.FromString("other archive").String()
	source.Policy.AllowUnsignedLocal = true
	err = source.WithStagedBundles(t.Context(), selectedBundles{installmanifest.SeedBundle: local}, io.Discard, unexpectedUse(t))
	require.ErrorContains(t, err, "local bundle digest is")
	requireEmptyStage(t, source.StagingParent)
}
