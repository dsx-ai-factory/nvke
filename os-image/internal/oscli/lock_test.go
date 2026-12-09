// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package oscli_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/oscli"
)

// TestLockCommandRefusesBeforeResolving covers every failure the verb reports
// before it reaches apt, so it runs on any host.
func TestLockCommandRefusesBeforeResolving(t *testing.T) {
	spec := filepath.Join("..", "..", "release", "26.04.yaml")
	missing := filepath.Join(t.TempDir(), "26.04.lock.yaml")
	broken := filepath.Join(t.TempDir(), "26.04.lock.yaml")
	require.NoError(t, os.WriteFile(broken, []byte("apiVersion: nvke.dev/v2\nkind: Lock\n"), 0o600))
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
		{"check with no lock", []string{image, "--spec", spec, "--out", missing, "--check"}, 40, "does not exist; run nvke-os lock"},
		{"committed lock of another major", []string{image, "--spec", spec, "--out", broken}, 43, "NVKE-OS-E-LOCK-SCHEMA"},
		{"first lock with no snapshot", []string{image, "--spec", spec, "--out", missing}, 2, "--snapshot is required"},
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
