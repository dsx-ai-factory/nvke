// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package oscli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/dpkg"
	"github.com/dsx-ai-factory/nvke/os-image/internal/oscli"
)

const manifestStatus = `Package: bash
Status: install ok installed
Architecture: amd64
Version: 5.2.21-2ubuntu4

Package: kubelet
Status: hold ok installed
Architecture: amd64
Version: 1.34.2-1.1

Package: nvke-agent
Status: install ok half-configured
Architecture: amd64
Version: 0.25.0

Package: old-tool
Status: deinstall ok config-files
Version: 1.0
`

// writeRoot lays out a root whose dpkg status database holds status, or no
// database at all when status is empty.
func writeRoot(t *testing.T, status string) string {
	t.Helper()
	root := t.TempDir()
	if status == "" {
		return root
	}
	path := filepath.Join(root, dpkg.StatusPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(status), 0o600))
	return root
}

func TestManifestCommand(t *testing.T) {
	tests := []struct {
		name               string
		status             string
		format             string
		wantExit           int
		wantStdout         string
		wantStderrContains string
	}{
		{
			name:   "text lists every package with its dpkg state",
			status: manifestStatus,
			format: "text",
			wantStdout: "bash:amd64 5.2.21-2ubuntu4 install ok installed\n" +
				"kubelet:amd64 1.34.2-1.1 hold ok installed\n" +
				"nvke-agent:amd64 0.25.0 install ok half-configured\n" +
				"old-tool 1.0 deinstall ok config-files\n",
		},
		{name: "missing database is a usage error", format: "text", wantExit: 2, wantStderrContains: "NVKE-OS-E-USAGE"},
		{name: "malformed database is an internal error", status: "Package: bash\n", format: "text", wantExit: 1, wantStderrContains: "NVKE-OS-E-INTERNAL"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := writeRoot(t, tc.status)
			app := oscli.NewApp("nvke-os", "test", "v1.2.3", oscli.ManifestCommand())
			var stdout, stderr bytes.Buffer

			got := oscli.Run(context.Background(), app, []string{"nvke-os", "manifest", "--root", root, "--format", tc.format}, &stdout, &stderr)

			require.Equal(t, tc.wantExit, got, "stdout=%q stderr=%q", stdout.String(), stderr.String())
			if tc.wantExit == 0 {
				require.Equal(t, tc.wantStdout, stdout.String())
				require.Empty(t, stderr.String())
				return
			}
			require.Empty(t, stdout.String())
			require.Contains(t, stderr.String(), tc.wantStderrContains)
		})
	}
}

func TestManifestCommandJSON(t *testing.T) {
	root := writeRoot(t, manifestStatus)
	app := oscli.NewApp("nvke-os", "test", "v1.2.3", oscli.ManifestCommand())
	var stdout, stderr bytes.Buffer

	got := oscli.Run(context.Background(), app, []string{"nvke-os", "manifest", "--root", root, "--format", "json"}, &stdout, &stderr)

	require.Equal(t, 0, got, "stderr=%q", stderr.String())
	var result struct {
		SchemaVersion string         `json:"schemaVersion"`
		Root          string         `json:"root"`
		Packages      []dpkg.Package `json:"packages"`
	}
	dec := json.NewDecoder(&stdout)
	dec.DisallowUnknownFields()
	require.NoError(t, dec.Decode(&result))
	require.False(t, dec.More(), "stdout must hold exactly one JSON object")
	require.Equal(t, oscli.ManifestResultSchema, result.SchemaVersion)
	require.Equal(t, root, result.Root)
	require.Len(t, result.Packages, 4)
	require.Equal(t, dpkg.Status{Want: dpkg.WantHold, Flag: dpkg.FlagOK, State: dpkg.StateInstalled}, result.Packages[1].Status)
	require.Equal(t, dpkg.StateHalfConfigured, result.Packages[2].Status.State, "a half-configured package is reported, not dropped")
	require.Equal(t, dpkg.StateConfigFiles, result.Packages[3].Status.State)
}
