// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package installmanifest_test

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content/memory"

	"github.com/dsx-ai-factory/nvke/cli/internal/helmfile/helmfiletest"
	"github.com/dsx-ai-factory/nvke/cli/internal/installmanifest"
	"github.com/dsx-ai-factory/nvke/cli/schemas/v1alpha1"
)

const (
	artifactType           = "application/vnd.nvke.install.v1"
	helmfileLayerMediaType = "application/vnd.nvke.helmfile.v1+gzip"
)

// localBundle writes archive to a new file in dir and returns the bundle at that location.
func localBundle(t *testing.T, dir string, archive []byte) v1alpha1.Bundle {
	t.Helper()
	f, err := os.CreateTemp(dir, "bundle-*.tar.gz")
	require.NoError(t, err)
	_, err = f.Write(archive)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	return fileBundle(f.Name(), digest.FromBytes(archive).String())
}

// fileBundle returns the bundle at path, as a manifest in the directory of path names it.
func fileBundle(path, pin string) v1alpha1.Bundle {
	return v1alpha1.Bundle{Location: "file:./" + filepath.Base(path), Digest: pin, DeploymentTool: string(installmanifest.Helmfile)}
}

func registryBundle(repository, pin string) v1alpha1.Bundle {
	return v1alpha1.Bundle{Location: "oci://" + repository, Digest: pin, DeploymentTool: string(installmanifest.Helmfile)}
}

// pinnedManifest returns a manifest read from dir, or from a registry when dir is empty.
func pinnedManifest(dir string, seed v1alpha1.Bundle, managementPlane *v1alpha1.Bundle) *installmanifest.PinnedManifest {
	return &installmanifest.PinnedManifest{
		InstallManifest: v1alpha1.InstallManifest{Spec: v1alpha1.InstallManifestSpec{SeedBundle: seed, ManagementPlaneBundle: managementPlane}},
		Dir:             dir,
	}
}

func unsignedFetcher(t *testing.T) installmanifest.BundleFetcher {
	return installmanifest.BundleFetcher{TempDir: t.TempDir(), Policy: installmanifest.SignerPolicy{AllowUnsignedLocal: true}}
}

func requireEmptyTempDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func chartBundle(t *testing.T) []byte {
	t.Helper()
	return helmfiletest.BundleArchive(t, helmfiletest.BundleMembers("chart")...)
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

const recordingCosign = `#!/bin/sh
printf '%s\n' "$@" > "$ARG_LOG"
exit "${COSIGN_EXIT:-0}"
`

func TestFetchLocalBundlesInOrder(t *testing.T) {
	fetcher := unsignedFetcher(t)
	archive := chartBundle(t)
	dir := t.TempDir()
	seed, site := localBundle(t, dir, archive), localBundle(t, dir, archive)
	var diagnostics bytes.Buffer
	fetched, err := fetcher.FetchBundles(t.Context(), pinnedManifest(dir, seed, &site), &diagnostics)
	require.NoError(t, err)
	want := installmanifest.FetchedBundle{Archive: archive, DeploymentTool: installmanifest.Helmfile, Digest: seed.Digest}
	require.Equal(t, map[installmanifest.BundleType]installmanifest.FetchedBundle{
		installmanifest.SeedBundle: want, installmanifest.ManagementPlaneBundle: want,
	}, fetched)
	require.Equal(t, "seed bundle "+seed.Digest+" is unsigned; install is unverified\n"+
		"management-plane bundle "+site.Digest+" is unsigned; install is unverified\n", diagnostics.String())
	requireEmptyTempDir(t, fetcher.TempDir)
}

func TestRejectsManifestBeforeDownload(t *testing.T) {
	// The seed's archive is missing, so reading it before the check would fail with a different error.
	dir := t.TempDir()
	seed := fileBundle(filepath.Join(dir, "missing.tar.gz"), digest.FromString("bundle").String())
	withManagementPlane := func(edit func(*v1alpha1.Bundle)) *installmanifest.PinnedManifest {
		managementPlane := seed
		edit(&managementPlane)
		return pinnedManifest(dir, seed, &managementPlane)
	}
	inRegistry := func(repository string) func(*v1alpha1.Bundle) {
		return func(b *v1alpha1.Bundle) { b.Location = "oci://" + repository }
	}
	fromRegistry := pinnedManifest("", seed, nil)
	relativeDir := pinnedManifest("release", seed, &seed)
	for _, tc := range []struct {
		name     string
		manifest *installmanifest.PinnedManifest
		want     string
	}{
		{"deployment tool", withManagementPlane(func(b *v1alpha1.Bundle) { b.DeploymentTool = "argocd" }), `management-plane bundle sha256:.*unsupported deployment tool "argocd"`},
		{"digest", withManagementPlane(func(b *v1alpha1.Bundle) { b.Digest = "sha256:short" }), "management-plane bundle .*expected a pinned SHA-256 digest"},
		{"digest algorithm", withManagementPlane(func(b *v1alpha1.Bundle) { b.Digest = digest.SHA512.FromString("bundle").String() }), "management-plane bundle .*expected a pinned SHA-256 digest"},
		{"location scheme", withManagementPlane(func(b *v1alpha1.Bundle) { b.Location = "https://example.org/site.tar.gz" }), `management-plane bundle .*must start with oci:// or file:\./`},
		{"local archive of a manifest from a registry", fromRegistry, `seed bundle .*location file:\./missing\.tar\.gz: an install manifest from a registry requires oci:// bundle locations`},
		{"manifest directory that is not absolute", relativeDir, "seed bundle .*must be absolute"},
		{"repository with a tag", withManagementPlane(inRegistry("example.org/nvke/site:latest")), "management-plane bundle .*without a tag or digest"},
		{"repository with an empty tag", withManagementPlane(inRegistry("example.org/nvke/site:")), "management-plane bundle .*without a tag or digest"},
		{"repository with an empty digest", withManagementPlane(inRegistry("example.org/nvke/site@")), "management-plane bundle .*without a tag or digest"},
		{"registry host without a dot or a port", withManagementPlane(inRegistry("registry/nvke/site")), "management-plane bundle .*must contain a dot or a port"},
		{"registry host that starts with a dash", withManagementPlane(inRegistry("--output-file=example.org/nvke/site")), "management-plane bundle .*must not start with a dash"},
		{"no signer key", withManagementPlane(inRegistry("example.org/nvke/site")), "management-plane bundle .*Cosign public key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fetcher := unsignedFetcher(t)
			fetcher.OpenRepository = func(string) (oras.ReadOnlyTarget, error) {
				t.Fatal("unexpected repository access")
				return nil, nil
			}
			require.Regexp(t, tc.want, fetcher.CheckBundles(tc.manifest))
			_, err := fetcher.FetchBundles(t.Context(), tc.manifest, io.Discard)
			require.Regexp(t, tc.want, err)
			requireEmptyTempDir(t, fetcher.TempDir)
		})
	}
}

func TestRejectsMissingDiagnosticsAndOpener(t *testing.T) {
	dir := t.TempDir()
	local := pinnedManifest(dir, localBundle(t, dir, chartBundle(t)), nil)
	inRegistry := pinnedManifest("", registryBundle("example.org/nvke/seed", digest.FromString("manifest").String()), nil)
	for _, tc := range []struct {
		name        string
		manifest    *installmanifest.PinnedManifest
		diagnostics io.Writer
		want        string
	}{
		{"no diagnostics", local, nil, "requires diagnostics"},
		{"no repository opener", inRegistry, io.Discard, "requires a repository opener"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fetcher := unsignedFetcher(t)
			fetcher.Policy.PublicKey = "operator.pub"
			_, err := fetcher.FetchBundles(t.Context(), tc.manifest, tc.diagnostics)
			require.ErrorContains(t, err, tc.want)
			requireEmptyTempDir(t, fetcher.TempDir)
		})
	}
}

func TestCancelDuringSecondBundle(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fetcher := unsignedFetcher(t)
	fetcher.Policy.PublicKey = "operator.pub"
	fetcher.OpenRepository = func(string) (oras.ReadOnlyTarget, error) {
		cancel()
		return nil, ctx.Err()
	}
	dir := t.TempDir()
	first := localBundle(t, dir, chartBundle(t))
	second := registryBundle("example.org/bundles/site", first.Digest)
	_, err := fetcher.FetchBundles(ctx, pinnedManifest(dir, first, &second), io.Discard)
	require.ErrorIs(t, err, context.Canceled)
	requireEmptyTempDir(t, fetcher.TempDir)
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
				require.Contains(t, string(p), "seed bundle")
				cancel()
				return len(p), nil
			})
			dir := t.TempDir()
			manifest := pinnedManifest(dir, localBundle(t, dir, chartBundle(t)), nil)
			if tc.withSecondBundle {
				second := localBundle(t, dir, chartBundle(t))
				manifest.Spec.ManagementPlaneBundle = &second
			}
			_, err := fetcher.FetchBundles(ctx, manifest, diagnostics)
			require.ErrorIs(t, err, context.Canceled)
			requireEmptyTempDir(t, fetcher.TempDir)
		})
	}
}

func TestRegistryBundleTypeAndSignature(t *testing.T) {
	bundle := chartBundle(t)
	for _, tc := range []struct {
		name, artifact, layer string
		content               []byte
		rejectSignature       bool
		want                  string
	}{
		{name: "valid", artifact: artifactType, layer: helmfileLayerMediaType, content: bundle},
		{name: "invalid signature", artifact: artifactType, layer: helmfileLayerMediaType, content: bundle, rejectSignature: true, want: "verify signature"},
		{name: "incorrect artifact", artifact: "application/octet-stream", layer: helmfileLayerMediaType, content: bundle, want: "expected artifact type"},
		{name: "incorrect layer", artifact: artifactType, layer: "application/octet-stream", content: bundle, want: "expected artifact type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, pin := pushBundle(t, tc.artifact, tc.layer, tc.content)
			log := filepath.Join(t.TempDir(), "args")
			tempDir := t.TempDir()
			t.Setenv("ARG_LOG", log)
			if tc.rejectSignature {
				t.Setenv("COSIGN_EXIT", "1")
			}
			fakeCosign(t, recordingCosign)

			const repo = "example.org/nvke/seed"
			fetcher := installmanifest.BundleFetcher{
				TempDir:        tempDir,
				OpenRepository: func(r string) (oras.ReadOnlyTarget, error) { require.Equal(t, repo, r); return store, nil },
				Policy:         installmanifest.SignerPolicy{PublicKey: "operator.pub", AllowUnsignedLocal: true},
			}
			seed := registryBundle(repo, pin)
			var diagnostics bytes.Buffer
			fetched, err := fetcher.FetchBundles(t.Context(), pinnedManifest("", seed, nil), &diagnostics)
			if tc.want == "" {
				require.NoError(t, err)
				require.Equal(t, installmanifest.FetchedBundle{Archive: bundle, DeploymentTool: installmanifest.Helmfile, Digest: pin}, fetched[installmanifest.SeedBundle])
			} else {
				require.ErrorContains(t, err, tc.want)
				require.Nil(t, fetched)
			}
			requireEmptyTempDir(t, tempDir)
			require.Empty(t, diagnostics.String())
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
	store, pin := pushBundle(t, artifactType, helmfileLayerMediaType, chartBundle(t))
	offlineKey := []string{"--insecure-ignore-tlog", "--offline", "--trusted-root", "key-trusted-root.json"}
	for _, tc := range []struct {
		name       string
		policy     installmanifest.SignerPolicy
		want       []string
		cosignExit string
	}{
		{"offline key", installmanifest.SignerPolicy{OfflineKey: true}, offlineKey, ""},
		{"offline key and a rejected signature", installmanifest.SignerPolicy{OfflineKey: true}, offlineKey, "1"},
		{"plain HTTP host", installmanifest.SignerPolicy{PlainHTTP: []string{"registry.example.org:5000"}}, []string{"--allow-http-registry"}, ""},
		{"plain HTTP for another host", installmanifest.SignerPolicy{PlainHTTP: []string{"registry.example.org"}}, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "args")
			tempDir := t.TempDir()
			t.Setenv("ARG_LOG", log)
			t.Setenv("COSIGN_EXIT", tc.cosignExit)
			fakeCosign(t, recordingCosign)

			tc.policy.PublicKey = "operator.pub"
			fetcher := installmanifest.BundleFetcher{
				TempDir:        tempDir,
				OpenRepository: func(string) (oras.ReadOnlyTarget, error) { return store, nil },
				Policy:         tc.policy,
			}
			seed := registryBundle(repo, pin)
			_, err := fetcher.FetchBundles(t.Context(), pinnedManifest("", seed, nil), io.Discard)
			if tc.cosignExit == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "verify signature")
			}
			requireEmptyTempDir(t, tempDir)

			recorded, err := os.ReadFile(log)
			require.NoError(t, err)
			args := strings.Fields(string(recorded))
			for i, arg := range args {
				// The trusted root is written under the temporary directory, whose name is random.
				if strings.HasPrefix(arg, tempDir) {
					args[i] = filepath.Base(arg)
				}
			}
			want := append([]string{"verify", "--key", "operator.pub"}, tc.want...)
			require.Equal(t, append(want, repo+"@"+pin), args)
		})
	}
}

func TestCancelledSignatureCheckDoesNotWaitForOpenOutput(t *testing.T) {
	store, pin := pushBundle(t, artifactType, helmfileLayerMediaType, chartBundle(t))
	// The background process outlives Cosign and keeps its output open.
	fakeCosign(t, `#!/bin/sh
/bin/sleep 20 &
echo started >&2
wait
`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fetcher := installmanifest.BundleFetcher{
		TempDir:        t.TempDir(),
		OpenRepository: func(string) (oras.ReadOnlyTarget, error) { return store, nil },
		// An offline key makes the check write a file, which a cancelled check removes.
		Policy: installmanifest.SignerPolicy{PublicKey: "operator.pub", OfflineKey: true},
	}
	seed := registryBundle("example.org/nvke/seed", pin)
	diagnostics := writerFunc(func(p []byte) (int, error) { cancel(); return len(p), nil })

	start := time.Now()
	_, err := fetcher.FetchBundles(ctx, pinnedManifest("", seed, nil), diagnostics)
	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, time.Since(start), 10*time.Second)
	requireEmptyTempDir(t, fetcher.TempDir)
}

func TestCancelledSignatureCheckDoesNotWaitForBlockedDiagnostics(t *testing.T) {
	store, pin := pushBundle(t, artifactType, helmfileLayerMediaType, chartBundle(t))
	fakeCosign(t, "#!/bin/sh\necho started >&2\nexec /bin/sleep 20\n")
	// The writer blocks in its first Write until the test ends.
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	var once sync.Once
	diagnostics := writerFunc(func(p []byte) (int, error) {
		once.Do(func() { close(entered) })
		<-release
		return len(p), nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fetcher := installmanifest.BundleFetcher{
		TempDir:        t.TempDir(),
		OpenRepository: func(string) (oras.ReadOnlyTarget, error) { return store, nil },
		Policy:         installmanifest.SignerPolicy{PublicKey: "operator.pub", OfflineKey: true},
	}
	seed := registryBundle("example.org/nvke/seed", pin)
	done := make(chan error, 1)
	go func() {
		_, err := fetcher.FetchBundles(ctx, pinnedManifest("", seed, nil), diagnostics)
		done <- err
	}()

	select {
	case <-entered:
	case err := <-done:
		require.FailNow(t, "the check returned before writing output", "%v", err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the check wrote no output")
	}
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorContains(t, err, "copy of cosign output did not finish")
		requireEmptyTempDir(t, fetcher.TempDir)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the check did not return while the diagnostics writer was blocked")
	}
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
			local := fileBundle(tc.path, digest.FromString("bundle").String())
			_, err := fetcher.FetchBundles(t.Context(), pinnedManifest(filepath.Dir(tc.path), local, nil), io.Discard)
			require.ErrorContains(t, err, "local bundle must be a regular file of at most 150 MiB")
			requireEmptyTempDir(t, fetcher.TempDir)
		})
	}
}

func TestUnsignedLocalRequiresOptInAndPin(t *testing.T) {
	dir := t.TempDir()
	local := localBundle(t, dir, chartBundle(t))
	fetcher := installmanifest.BundleFetcher{TempDir: t.TempDir()}
	_, err := fetcher.FetchBundles(t.Context(), pinnedManifest(dir, local, nil), io.Discard)
	require.ErrorContains(t, err, "operator opt-in")
	local.Digest = digest.FromString("other archive").String()
	fetcher.Policy.AllowUnsignedLocal = true
	_, err = fetcher.FetchBundles(t.Context(), pinnedManifest(dir, local, nil), io.Discard)
	require.ErrorContains(t, err, "local bundle digest is")
	requireEmptyTempDir(t, fetcher.TempDir)
}
