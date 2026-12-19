// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package oscli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/oscli"
)

func runRoots(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	app := oscli.NewApp("nvke-os", "test", "v9.9.9-app", oscli.RootsCommand())
	var stdout, stderr bytes.Buffer
	exit := oscli.Run(context.Background(), app, append([]string{"nvke-os", "roots"}, args...), &stdout, &stderr)
	return exit, stdout.String(), stderr.String()
}

func TestRootsUsage(t *testing.T) {
	tests := map[string][]string{
		"no --spec":      {"--layout", "lvm"},
		"no --layout":    {"--spec", renderSpec},
		"bad format":     {"--spec", renderSpec, "--layout", "lvm", "--format", "yaml"},
		"unknown layout": {"--spec", renderSpec, "--layout", "zfs"},
		"bad spec":       {"--spec", "nope.yaml", "--layout", "lvm"},
	}
	for name, args := range tests {
		t.Run(name, func(t *testing.T) {
			exit, stdout, stderr := runRoots(t, args...)
			require.Equal(t, 2, exit, "stderr=%q", stderr)
			require.Contains(t, stderr, "NVKE-OS-E-USAGE")
			require.Empty(t, stdout)
		})
	}
}

func TestRootsOutput(t *testing.T) {
	exit, stdout, stderr := runRoots(t, "--spec", renderSpec, "--layout", "lvm-luks")
	require.Equal(t, 0, exit, "stderr=%q", stderr)
	require.Equal(t, "cryptsetup\ncryptsetup-initramfs\ninitramfs-tools\nclevis\nclevis-luks\nclevis-tpm2\nclevis-initramfs\n", stdout)

	exit, stdout, stderr = runRoots(t, "--spec", renderSpec, "--layout", "lvm-luks", "--format", "json")
	require.Equal(t, 0, exit, "stderr=%q", stderr)
	var got struct {
		SchemaVersion string   `json:"schemaVersion"`
		Layout        string   `json:"layout"`
		Packages      []string `json:"packages"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	require.Equal(t, oscli.RootsResultSchema, got.SchemaVersion)
	require.Equal(t, "lvm-luks", got.Layout)
	require.Equal(t, "cryptsetup", got.Packages[0])
}
