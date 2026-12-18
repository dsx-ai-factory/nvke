// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package oscli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/oscli"
	"github.com/dsx-ai-factory/nvke/os-image/internal/runner"
)

// renderSpec is a committed spec, so its committed lock matches it.
var renderSpec = filepath.Join("..", "..", "release", "26.04.yaml")

// runRender runs nvke-os render with args on run and returns the exit code,
// stdout and stderr.
func runRender(t *testing.T, run runner.Runner, args ...string) (int, string, string) {
	t.Helper()
	app := oscli.NewApp("nvke-os", "test", "v9.9.9-app", oscli.RenderCommandWith(run))
	var stdout, stderr bytes.Buffer
	exit := oscli.Run(context.Background(), app, append([]string{"nvke-os", "render"}, args...), &stdout, &stderr)
	return exit, stdout.String(), stderr.String()
}

// nfpmCalls is a runner that records each nfpm call and writes nothing.
func nfpmCalls(calls *[][]string) runner.Runner {
	return runner.Func(func(_ context.Context, c runner.Cmd) ([]byte, error) {
		*calls = append(*calls, append([]string{c.Name}, c.Args...))
		return nil, nil
	})
}

func TestRenderUsage(t *testing.T) {
	out := filepath.Join(t.TempDir(), "debs")
	args := []string{"--spec", renderSpec, "--arch", "amd64", "--version", "v1.2.3", "--out", out}
	tests := map[string][]string{
		"no --spec":    args[2:],
		"no --arch":    slices.Concat(args[:2], args[4:]),
		"no --version": slices.Concat(args[:4], args[6:]),
		"no --out":     args[:6],
		"bad version":  {"--spec", renderSpec, "--arch", "amd64", "--version", "v1/2", "--out", out},
		"bad format":   append(slices.Clone(args), "--format", "yaml"),
		"bad spec":     {"--spec", "nope.yaml", "--arch", "amd64", "--version", "v1.2.3", "--out", out},
		"bad arch":     {"--spec", renderSpec, "--arch", "riscv64", "--version", "v1.2.3", "--out", out},
	}
	for name, args := range tests {
		t.Run(name, func(t *testing.T) {
			var calls [][]string
			exit, stdout, stderr := runRender(t, nfpmCalls(&calls), args...)
			require.Equal(t, 2, exit, "stderr=%q", stderr)
			require.Contains(t, stderr, "NVKE-OS-E-USAGE")
			require.Empty(t, stdout)
			require.Empty(t, calls)
			_, err := os.Lstat(out)
			require.ErrorIs(t, err, fs.ErrNotExist)
		})
	}
}

func TestRenderRefusesItsLock(t *testing.T) {
	other := filepath.Join("..", "..", "release", "24.04.lock.yaml")
	tests := []struct {
		name string
		lock string
		exit int
		want string
	}{
		{"no lock", filepath.Join(t.TempDir(), "none.lock.yaml"), 48, "NVKE-OS-E-INPUT-MISSING"},
		{"another spec's lock", other, 41, "resolved from another spec"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls [][]string
			exit, _, stderr := runRender(t, nfpmCalls(&calls),
				"--spec", renderSpec, "--arch", "amd64", "--lock", tc.lock, "--version", "v1.2.3", "--out", filepath.Join(t.TempDir(), "debs"))
			require.Equal(t, tc.exit, exit, "stderr=%q", stderr)
			require.Contains(t, stderr, tc.want)
			require.Empty(t, calls)
		})
	}
}

func TestRenderJSON(t *testing.T) {
	out := filepath.Join(t.TempDir(), "debs")
	var calls [][]string
	exit, stdout, stderr := runRender(t, nfpmCalls(&calls),
		"--spec", renderSpec, "--arch", "amd64", "--version", "v1.2.3-4-gabcdef0", "--out", out, "--nfpm", "/opt/nfpm", "--format", "json")
	require.Equal(t, 0, exit, "stderr=%q", stderr)

	var got struct {
		SchemaVersion string `json:"schemaVersion"`
		Out           string `json:"out"`
		Packages      []struct {
			Package, Version, Path string
		} `json:"packages"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	require.Equal(t, oscli.RenderResultSchema, got.SchemaVersion)
	require.Equal(t, out, got.Out)
	require.Len(t, got.Packages, 2)
	require.Equal(t, "nvke-node-base", got.Packages[0].Package)
	require.Equal(t, "nvke-node-kata", got.Packages[1].Package)
	require.Equal(t, filepath.Join(out, "nvke-node-kata_1.2.3-4-gabcdef0_all.deb"), got.Packages[1].Path)
	require.Len(t, calls, 2)
	require.Equal(t, "/opt/nfpm", calls[0][0])
}

func TestRenderWithoutNFPM(t *testing.T) {
	exit, _, stderr := runRender(t, runner.Exec{},
		"--spec", renderSpec, "--arch", "amd64", "--version", "v1.2.3", "--out", filepath.Join(t.TempDir(), "debs"), "--nfpm", "nvke-no-such-nfpm")
	require.Equal(t, 11, exit, "stderr=%q", stderr)
	require.Contains(t, stderr, "render needs nfpm")
}
