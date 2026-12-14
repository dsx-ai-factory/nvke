// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package helmfile_test

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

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
test "$KUBECONFIG" = "$EXPECTED_TARGET"
test -z "${HELM_KUBEAPISERVER+x}${HELM_KUBECONTEXT+x}${HELM_KUBEASUSER+x}"
test -z "${HELMFILE_KUBE_CONTEXT+x}${HELMFILE_NAMESPACE+x}${HELM_NAMESPACE+x}"
echo synced >&2
exit "${TEST_EXIT:-0}"
`), 0o700))
	t.Setenv("PATH", root)
	t.Setenv("EXPECTED_TARGET", target)
	t.Setenv("TEST_EXIT", "0")
	for _, name := range []string{
		"KUBECONFIG", "HELM_KUBEAPISERVER", "HELM_KUBECONTEXT", "HELM_KUBEASUSER",
		"HELMFILE_KUBE_CONTEXT", "HELMFILE_NAMESPACE", "HELM_NAMESPACE",
	} {
		t.Setenv(name, "unrelated-target")
	}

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

func TestInstallCancelsHelmChildren(t *testing.T) {
	t.Run("handles SIGTERM", func(t *testing.T) {
		output := cancelInstallWithChild(t, `trap 'echo stopping; exit 0' TERM; echo ready; while :; do sleep 0.1; done`)
		require.Contains(t, output, "stopping\n")
	})
	t.Run("ignores SIGTERM", func(t *testing.T) {
		cancelInstallWithChild(t, `trap '' TERM; echo ready; exec sleep 30`)
	})
}

func cancelInstallWithChild(t *testing.T, child string) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TEST_HELM_CHILD", child)
	require.NoError(t, os.WriteFile(filepath.Join(root, "helmfile"), []byte(`#!/bin/sh
sh -c "$TEST_HELM_CHILD" &
wait
`), 0o700))

	output, diagnostics, err := os.Pipe()
	require.NoError(t, err)
	defer output.Close()
	defer diagnostics.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- helmfile.Install(ctx, root, "helmfile.yaml", "target", diagnostics) }()

	require.NoError(t, output.SetReadDeadline(time.Now().Add(10*time.Second)))
	reader := bufio.NewReader(output)
	line, err := reader.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "ready\n", line)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.NoError(t, diagnostics.Close())
	// A surviving Helm child would hold the inherited write end open.
	outputBytes, err := io.ReadAll(reader)
	require.NoError(t, err)
	return string(outputBytes)
}
