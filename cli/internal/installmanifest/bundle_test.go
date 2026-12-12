// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package installmanifest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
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

func TestStageManagementPlaneOnly(t *testing.T) {
	source := BundleSource{StagingParent: t.TempDir(), Policy: SignerPolicy{AllowUnsignedLocal: true}}
	site := localDescriptor(t, fixtureMembers())
	err := source.WithStagedBundles(t.Context(), Selection{ManagementPlane: &site}, io.Discard, func(bundles StagedBundles) error {
		require.Nil(t, bundles.Seed)
		require.NotNil(t, bundles.ManagementPlane)
		require.FileExists(t, filepath.Join(bundles.ManagementPlane.Directory, bundles.ManagementPlane.Entrypoint))
		require.NoDirExists(t, filepath.Join(bundles.Directory, "seed"))
		return nil
	})
	require.NoError(t, err)
	requireEmptyStage(t, source.StagingParent)

	err = source.WithStagedBundles(t.Context(), Selection{}, io.Discard, unexpectedUse(t))
	require.ErrorContains(t, err, "at least one selected bundle")
	requireEmptyStage(t, source.StagingParent)
}

func TestRejectInvalidManagementPlaneBeforeUse(t *testing.T) {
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
			parent := t.TempDir()
			first := localDescriptor(t, fixtureMembers())
			second := localDescriptor(t, tc.change(fixtureMembers()))
			source := BundleSource{StagingParent: parent, Policy: SignerPolicy{AllowUnsignedLocal: true}}
			err := source.WithStagedBundles(t.Context(), Selection{Seed: &first, ManagementPlane: &second}, io.Discard, unexpectedUse(t))
			require.ErrorContains(t, err, "stage management plane")
			require.ErrorContains(t, err, tc.want)
			requireEmptyStage(t, parent)
		})
	}
}

func unexpectedUse(t *testing.T) func(StagedBundles) error {
	return func(StagedBundles) error { t.Fatal("unexpected use of invalid bundles"); return nil }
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
	parent := t.TempDir()
	first := localDescriptor(t, fixtureMembers())
	second := Descriptor{Repository: "example.org/bundles/site", Digest: first.Digest}
	source := BundleSource{StagingParent: parent, Policy: SignerPolicy{AllowUnsignedLocal: true, PublicKey: "operator.pub"}, OpenRepository: func(string) (oras.ReadOnlyTarget, error) {
		matches, err := filepath.Glob(filepath.Join(parent, "*", "seed", entrypoint))
		require.NoError(t, err)
		require.Empty(t, matches)
		cancel()
		return nil, ctx.Err()
	}}
	err := source.WithStagedBundles(ctx, Selection{Seed: &first, ManagementPlane: &second}, io.Discard, unexpectedUse(t))
	require.ErrorIs(t, err, context.Canceled)
	requireEmptyStage(t, parent)
}

type cancelAfterStage func([]byte) (int, error)

func (w cancelAfterStage) Write(p []byte) (int, error) { return w(p) }

func TestCancelAfterSeedStaged(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	parent := t.TempDir()
	diagnostics := cancelAfterStage(func(p []byte) (int, error) {
		matches, err := filepath.Glob(filepath.Join(parent, "*", "seed", entrypoint))
		require.NoError(t, err)
		require.Len(t, matches, 1)
		require.Contains(t, string(p), "seed bundle")
		cancel()
		return len(p), nil
	})
	first := localDescriptor(t, fixtureMembers())
	second := localDescriptor(t, fixtureMembers())
	source := BundleSource{StagingParent: parent, Policy: SignerPolicy{AllowUnsignedLocal: true}}
	err := source.WithStagedBundles(ctx, Selection{Seed: &first, ManagementPlane: &second}, diagnostics, unexpectedUse(t))
	require.ErrorIs(t, err, context.Canceled)
	requireEmptyStage(t, parent)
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
	parent := t.TempDir()
	local := localDescriptor(t, fixtureMembers())
	source := BundleSource{StagingParent: parent}
	err := source.WithStagedBundles(t.Context(), Selection{Seed: &local}, io.Discard, unexpectedUse(t))
	require.ErrorContains(t, err, "operator opt-in")
	local.Digest = digest.FromString("other archive").String()
	source.Policy.AllowUnsignedLocal = true
	err = source.WithStagedBundles(t.Context(), Selection{Seed: &local}, io.Discard, unexpectedUse(t))
	require.ErrorContains(t, err, "size or digest mismatch")
	requireEmptyStage(t, parent)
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
