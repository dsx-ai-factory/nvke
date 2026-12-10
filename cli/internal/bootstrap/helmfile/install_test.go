// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package helmfile_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/helmfile"
)

func TestInstall(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	target, err := filepath.Abs("target")
	require.NoError(t, err)
	require.NoError(t, os.Mkdir("bundle", 0o700))
	require.NoError(t, os.WriteFile("bundle/state.yaml", nil, 0o600))
	require.NoError(t, os.WriteFile("helmfile", []byte(`#!/bin/sh
set -eu
test "$#" -eq 6
test "$1" = --kubeconfig && test "$2" = "$EXPECTED_TARGET" || exit 1
test "$3" = --file && test -f "$4" || exit 1
test "$5" = sync && test "$6" = --skip-deps || exit 1
echo synced >&2
exit "${TEST_EXIT:-0}"
`), 0o700))
	t.Setenv("PATH", root)
	t.Setenv("EXPECTED_TARGET", target)
	t.Setenv("TEST_EXIT", "0")

	var diagnostics bytes.Buffer
	require.NoError(t, helmfile.Install(t.Context(), "bundle", "state.yaml", "target", &diagnostics))
	require.Equal(t, "synced\n", diagnostics.String())

	t.Setenv("TEST_EXIT", "9")
	var exitErr *exec.ExitError
	require.ErrorAs(t, helmfile.Install(t.Context(), "bundle", "state.yaml", "target", nil), &exitErr)
	require.Equal(t, 9, exitErr.ExitCode())

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, helmfile.Install(ctx, "bundle", "state.yaml", "target", nil), context.Canceled)
}

func TestInstallRequiresExplicitInputs(t *testing.T) {
	for _, inputs := range [][3]string{{"", "state.yaml", "target"}, {"bundle", "../state.yaml", "target"}, {"bundle", "state.yaml", ""}} {
		require.ErrorContains(t, helmfile.Install(t.Context(), inputs[0], inputs[1], inputs[2], nil), "requires")
	}
}
