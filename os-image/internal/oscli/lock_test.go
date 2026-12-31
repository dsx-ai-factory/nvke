// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package oscli_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/oscli"
	"github.com/dsx-ai-factory/nvke/os-image/internal/release"
)

// TestLockCommandRefusesBeforeResolving covers every failure the verb reports
// before it reaches apt, so it runs on any host.
func TestLockCommandRefusesBeforeResolving(t *testing.T) {
	spec := filepath.Join("..", "..", "release", "26.04.yaml")
	missing := filepath.Join(t.TempDir(), "26.04.lock.yaml")
	broken := filepath.Join(t.TempDir(), "26.04.lock.yaml")
	require.NoError(t, os.WriteFile(broken, []byte("apiVersion: nvke.dev/v2\nkind: Lock\n"), 0o600))
	sealed := filepath.Join(t.TempDir(), "26.04.lock.yaml")
	other := filepath.Join("..", "..", "release", "24.04.lock.yaml")
	example, err := os.ReadFile(filepath.Join("..", "..", "docs", "examples", "26.04.lock.yaml"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(sealed, sealedCopy(t, example), 0o600))
	// The flag's environment variable would fill a missing --resolver-image.
	t.Setenv("NVKE_OS_RESOLVER_IMAGE", "")
	image := "--resolver-image=docker.io/library/ubuntu@sha256:a8417def3fc37c2d8cf513fe69ef871d415a45a27847779fae461c5047710edd"

	tests := []struct {
		name     string
		args     []string
		wantExit int
		want     string
	}{
		{"no spec", []string{image}, 2, "--spec is required"},
		{"no resolver image", []string{"--spec", spec}, 2, "--resolver-image is required"},
		{"spec that does not load", []string{image, "--spec", "nope.yaml"}, 2, "loading the spec"},
		{"debs without an origin", []string{image, "--spec", spec, "--out", missing, "--debs", "out/debs"}, 2, "want origin=dir"},
		{"check with no lock", []string{image, "--spec", spec, "--out", missing, "--check"}, 41, "does not exist; run nvke-os lock"},
		{"committed lock of another major", []string{image, "--spec", spec, "--out", broken}, 44, "NVKE-OS-E-LOCK-SCHEMA"},
		{"first lock with no snapshot", []string{image, "--spec", spec, "--out", missing}, 2, "--snapshot is required"},
		{"check with a snapshot", []string{image, "--spec", spec, "--out", missing, "--check", "--snapshot", "20261201T000000Z"}, 2, "no effect with --check"},
		{"sealed committed lock", []string{image, "--spec", spec, "--out", sealed}, 44, "is sealed"},
		{"merge without an architecture", []string{"--spec", spec, "--out", missing, "--merge", sealed}, 2, "want arch=lock"},
		{"merge with debs", []string{"--spec", spec, "--out", missing, "--merge", "amd64=" + sealed, "--debs", "local/nvke=out"}, 2, "--debs has no effect with --merge"},
		{"merge one architecture twice", []string{"--spec", spec, "--out", missing, "--merge", "amd64=" + sealed, "--merge", "amd64=" + sealed}, 2, "names amd64 twice"},
		{"merge a missing lock", []string{"--spec", spec, "--out", missing, "--merge", "amd64=" + missing}, 48, "does not exist"},
		{"merge a sealed lock", []string{"--spec", spec, "--out", missing, "--merge", "amd64=" + sealed}, 44, "is sealed"},
		{"merge another series' locks", []string{"--spec", spec, "--out", missing, "--merge", "amd64=" + other, "--merge", "arm64=" + other}, 41, "resolved from another spec"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			app := oscli.NewApp("nvke-os", "test", "v1.2.3", oscli.LockCommand())
			var stdout, stderr bytes.Buffer
			got := oscli.Run(context.Background(), app, append([]string{"nvke-os", "lock"}, tc.args...), &stdout, &stderr)
			require.Equal(t, tc.wantExit, got, "stderr=%q", stderr.String())
			require.Contains(t, stderr.String(), tc.want)
			require.Empty(t, stdout.String())
		})
	}
}

// TestLockCommandMerge writes the committed lock back from its own two
// architectures, as the relock workflow's merge job does.
func TestLockCommandMerge(t *testing.T) {
	committed := filepath.Join("..", "..", "release", "26.04.lock.yaml")
	want, err := os.ReadFile(committed)
	require.NoError(t, err)
	out := filepath.Join(t.TempDir(), "26.04.lock.yaml")
	t.Setenv("NVKE_OS_RESOLVER_IMAGE", "")

	app := oscli.NewApp("nvke-os", "test", "v1.2.3", oscli.LockCommand())
	var stdout, stderr bytes.Buffer
	got := oscli.Run(context.Background(), app, []string{
		"nvke-os", "lock", "--spec", filepath.Join("..", "..", "release", "26.04.yaml"),
		"--out", out, "--merge", "amd64=" + committed, "--merge", "arm64=" + committed,
	}, &stdout, &stderr)
	require.Equal(t, 0, got, "stderr=%q", stderr.String())
	require.Contains(t, stdout.String(), "wrote "+out)
	written, err := os.ReadFile(out)
	require.NoError(t, err)
	require.Equal(t, string(want), string(written), "merging a lock's own architectures reproduces it")
}

// sealedCopy seals a committed lock as publish would: every entry pinned.
func sealedCopy(t *testing.T, data []byte) []byte {
	t.Helper()
	l, err := release.ParseLockStrict(data)
	require.NoError(t, err)
	l.Seal = &release.Seal{Version: "v0.42.0", Commit: strings.Repeat("a", 40)}
	for arch, pkgs := range l.Packages {
		for i := range pkgs {
			p := &l.Packages[arch][i]
			if p.Version == "" {
				p.Version = "1"
			}
			if p.SHA256 == "" {
				p.Size, p.SHA256 = 1, strings.Repeat("b", 64)
			}
		}
	}
	var buf bytes.Buffer
	require.NoError(t, release.WriteLock(&buf, l))
	return buf.Bytes()
}
