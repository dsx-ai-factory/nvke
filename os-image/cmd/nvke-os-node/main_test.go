// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/oscli"
)

// nvke-os-node does not register the build-only publish verb.
func TestPublishIsNotRegistered(t *testing.T) {
	var stdout, stderr bytes.Buffer

	got := oscli.Run(context.Background(), newApp(), []string{"nvke-os-node", "publish"}, &stdout, &stderr)

	require.Equal(t, 2, got, "stdout=%q stderr=%q", stdout.String(), stderr.String())
	require.Contains(t, stderr.String(), "NVKE-OS-E-USAGE")
	require.Contains(t, stderr.String(), `unknown command "publish"`)
}

// verify runs through the node binary's own app, in observe mode, and finds the
// same drift the image CLI does.
func TestVerifyIsRegistered(t *testing.T) {
	dir := t.TempDir()
	status := filepath.Join(dir, "root", "var", "lib", "dpkg", "status")
	require.NoError(t, os.MkdirAll(filepath.Dir(status), 0o755))
	require.NoError(t, os.WriteFile(status, []byte(
		"Package: dpkg\nStatus: install ok installed\nArchitecture: amd64\nVersion: 1.22\n\n"+
			"Package: bash\nStatus: install ok installed\nArchitecture: amd64\nVersion: 5.3\n",
	), 0o600))
	lock := filepath.Join(dir, "lock.yaml")
	require.NoError(t, os.WriteFile(lock, []byte(`apiVersion: nvke.dev/v1
kind: Lock
metadata: {name: nvke-node, series: resolute}
inputs:
  ubuntu: {archive: "https://snapshot.ubuntu.com/ubuntu", snapshot: "20261119T000000Z"}
packages:
  amd64:
    - {name: bash, arch: amd64, version: "5.2", origin: ubuntu}
    - {name: dpkg, arch: amd64, version: "1.22", origin: ubuntu}
    - {name: socat, arch: amd64, version: "1.8", origin: ubuntu}
`), 0o600))
	var stdout, stderr bytes.Buffer

	got := oscli.Run(context.Background(), newApp(), []string{"nvke-os-node", "verify", "--root", filepath.Join(dir, "root"), "--lock", lock}, &stdout, &stderr)

	require.Equal(t, 0, got, "observe mode exits success on drift; stderr=%q", stderr.String())
	require.Contains(t, stdout.String(), "fail missing    socat:amd64 1.8 locked")
	require.Contains(t, stdout.String(), "fail drift      bash:amd64 5.3 installed, 5.2 locked")
	require.Contains(t, stdout.String(), "observe mode")
}
