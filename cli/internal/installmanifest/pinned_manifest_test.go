// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package installmanifest_test

import (
	"io"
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

	manifest, manifestDir, err := installmanifest.ReadPinnedManifest(t.Context(), ref, dir, noRepository)
	require.NoError(t, err)
	require.Equal(t, "provisioned", manifest.Spec.BootstrapInfraProvider)
	require.Equal(t, "file:./bundles/seed.tar.gz", manifest.Spec.SeedBundle.Location)
	// A local archive is relative to the manifest file, not to the management plane document.
	require.Equal(t, filepath.Join(dir, "release"), manifestDir)
	fetcher := installmanifest.BundleFetcher{
		ManifestDir:    manifestDir,
		OpenRepository: noRepository,
		Policy:         installmanifest.SignerPolicy{PublicKey: "operator.pub", AllowUnsignedLocal: true},
	}
	_, err = fetcher.FetchBundles(t.Context(), manifest, io.Discard)
	require.ErrorContains(t, err, filepath.Join(dir, "release", "bundles", "seed.tar.gz"))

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
	store, pin := pushBundle(t, "application/vnd.example.manifest", "application/yaml", exampleManifest(t))
	open := func(opened string) (oras.ReadOnlyTarget, error) {
		require.Equal(t, repository, opened)
		return store, nil
	}

	manifest, manifestDir, err := installmanifest.ReadPinnedManifest(t.Context(), "oci://"+repository+"@"+pin, t.TempDir(), open)
	require.NoError(t, err)
	require.Equal(t, "nvke", manifest.Metadata.Name)
	require.Equal(t, "oci://172.26.0.1:5123/nvke/install-seed", manifest.Spec.SeedBundle.Location)
	require.Empty(t, manifestDir)
}

func TestResolveSettings(t *testing.T) {
	manifest, err := v1alpha1.DecodeInstallManifest(exampleManifest(t))
	require.NoError(t, err)
	sources := map[string]any{
		"builtin.managementPlane.name":                 "local-site",
		"builtin.managementPlane.controlPlaneEndpoint": "172.26.1.1",
		"spire.trustDomain":                            "local-site.nvke.local",
		"spire.upstreamCA":                             true,
	}
	values, err := installmanifest.ResolveSettings(manifest.Spec.ManagementPlaneBundle.InstallTimeSettings, sources)
	require.NoError(t, err)
	require.Equal(t, installmanifest.ComponentValues{
		"spire": {
			"global.spire.clusterName":                    "local-site",
			"global.spire.trustDomain":                    "local-site.nvke.local",
			"spire-server.upstreamAuthority.disk.enabled": true,
		},
		"nvke-controller": {
			"spiffe.trustDomain":         "local-site.nvke.local",
			"resources.requests.cpu":     "250m",
			"spiffe.spire.serverAddress": "172.26.1.1",
		},
	}, values)

	setting := func(from, component, path string) v1alpha1.InstallTimeSetting {
		return v1alpha1.InstallTimeSetting{From: from, To: v1alpha1.SettingDestination{Component: component, Path: path}}
	}
	for _, tc := range []struct {
		name     string
		settings []v1alpha1.InstallTimeSetting
		want     string
	}{
		{
			"two settings for one field",
			[]v1alpha1.InstallTimeSetting{setting("spire.trustDomain", "spire", "a.b"), setting("builtin.managementPlane.name", "spire", "a.b")},
			"installTimeSettings[1]: another setting already sets a.b of component spire",
		},
		{
			"a setting that selects an image",
			[]v1alpha1.InstallTimeSetting{setting("builtin.managementPlane.name", "nvke-controller", "image.tag")},
			"installTimeSettings[0]: image.tag of component nvke-controller selects an artifact",
		},
		{
			"a source that nvkectl has no value for",
			[]v1alpha1.InstallTimeSetting{setting("cluster.nodeAgentPort", "nvke-controller", "env[name=NODE_AGENT_PORT].value")},
			"installTimeSettings[0]: nvkectl has no value for source cluster.nodeAgentPort",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := installmanifest.ResolveSettings(tc.settings, sources)
			require.ErrorContains(t, err, tc.want)
		})
	}
}
