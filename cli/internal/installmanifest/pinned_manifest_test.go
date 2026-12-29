// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package installmanifest_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"oras.land/oras-go/v2"

	"github.com/dsx-ai-factory/nvke/cli/internal/installmanifest"
	"github.com/dsx-ai-factory/nvke/cli/schemas/v1alpha1"
)

// exampleManifest returns the example install manifest with each old text replaced by the text that follows it.
func exampleManifest(t *testing.T, replacements ...string) []byte {
	t.Helper()
	example, err := os.ReadFile("../../examples/install-manifest.yaml")
	require.NoError(t, err)
	manifest := strings.NewReplacer(replacements...).Replace(string(example))
	if len(replacements) > 0 {
		require.NotEqual(t, string(example), manifest, "the example no longer holds the replaced text")
	}
	return []byte(manifest)
}

func noRepository(string) (oras.ReadOnlyTarget, error) { panic("a manifest file opens no repository") }

func TestReadPinnedManifestFromAFile(t *testing.T) {
	dir := t.TempDir()
	raw := exampleManifest(t, "oci://172.26.0.1:5123/nvke/install-seed", "file:./bundles/seed.tar.gz")
	require.NoError(t, os.Mkdir(filepath.Join(dir, "release"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "release", "install-manifest.yaml"), raw, 0o600))
	ref := "file:./release/install-manifest.yaml@" + digest.FromBytes(raw).String()

	manifest, bundles, err := installmanifest.ReadPinnedManifest(t.Context(), ref, dir, noRepository)
	require.NoError(t, err)
	require.Equal(t, "provisioned", manifest.Spec.BootstrapInfraProvider)
	require.Equal(t, map[installmanifest.BundleType]installmanifest.BundleDescriptor{
		// A local archive is relative to the manifest file, not to the management plane document.
		installmanifest.SeedBundle: {
			LocalArchive: filepath.Join(dir, "release", "bundles", "seed.tar.gz"), Digest: manifest.Spec.SeedBundle.Digest,
			DeploymentTool: installmanifest.Helmfile,
		},
		installmanifest.ManagementPlaneBundle: {
			Repository: "172.26.0.1:5123/nvke/install-site", Digest: manifest.Spec.ManagementPlaneBundle.Digest,
			DeploymentTool: installmanifest.Helmfile,
		},
	}, bundles)

	t.Run("a file that the reference does not pin", func(t *testing.T) {
		other := "file:./release/install-manifest.yaml@" + digest.FromString("another manifest").String()
		_, _, err := installmanifest.ReadPinnedManifest(t.Context(), other, dir, noRepository)
		require.ErrorContains(t, err, "digest is "+digest.FromBytes(raw).String()+", the management plane document pins")
	})
	t.Run("a reference that names no regular file", func(t *testing.T) {
		_, _, err := installmanifest.ReadPinnedManifest(t.Context(), "file:./release@"+digest.FromBytes(raw).String(), dir, noRepository)
		require.ErrorContains(t, err, "must be a regular file")
		_, _, err = installmanifest.ReadPinnedManifest(t.Context(), "file:./absent.yaml@"+digest.FromBytes(raw).String(), dir, noRepository)
		require.ErrorIs(t, err, os.ErrNotExist)
	})
	t.Run("a manifest that the schema rejects", func(t *testing.T) {
		raw := exampleManifest(t, "bootstrapInfraProvider: provisioned", "bootstrapInfraProvider: metal")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "rejected.yaml"), raw, 0o600))
		_, _, err := installmanifest.ReadPinnedManifest(t.Context(), "file:./rejected.yaml@"+digest.FromBytes(raw).String(), dir, noRepository)
		require.ErrorContains(t, err, "/spec/bootstrapInfraProvider")
	})
}

func TestReadPinnedManifestFromARegistry(t *testing.T) {
	const repository = "registry.example/nvke/install-manifest"
	read := func(raw []byte) (v1alpha1.InstallManifest, map[installmanifest.BundleType]installmanifest.BundleDescriptor, error) {
		store, pin := pushBundle(t, "application/vnd.example.manifest", "application/yaml", raw)
		open := func(opened string) (oras.ReadOnlyTarget, error) {
			require.Equal(t, repository, opened)
			return store, nil
		}
		return installmanifest.ReadPinnedManifest(t.Context(), "oci://"+repository+"@"+pin, t.TempDir(), open)
	}

	manifest, bundles, err := read(exampleManifest(t))
	require.NoError(t, err)
	require.Equal(t, "nvke", manifest.Metadata.Name)
	require.Equal(t, "172.26.0.1:5123/nvke/install-seed", bundles[installmanifest.SeedBundle].Repository)
	require.Equal(t, "172.26.0.1:5123/nvke/install-site", bundles[installmanifest.ManagementPlaneBundle].Repository)

	_, _, err = read(exampleManifest(t, "oci://172.26.0.1:5123/nvke/install-seed", "file:./seed.tar.gz"))
	require.ErrorContains(t, err, "seed bundle location file:./seed.tar.gz: an install manifest from a registry requires oci:// bundle locations")
}
