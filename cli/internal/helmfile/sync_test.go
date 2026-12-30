// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package helmfile_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/cli/internal/helmfile"
)

func TestSync(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	target, err := filepath.Abs("target")
	require.NoError(t, err)
	require.NoError(t, os.Mkdir("bundle", 0o700))
	require.NoError(t, os.WriteFile(filepath.Join("bundle", helmfile.Entrypoint), nil, 0o600))
	require.NoError(t, os.WriteFile("helmfile", []byte(`#!/bin/sh
set -eu
test "$#" -eq 6
test "$1" = --kubeconfig && test "$2" = "$EXPECTED_TARGET" || exit 1
test "$3" = --file && test -f "$4" || exit 1
test "$5" = sync && test "$6" = --skip-deps || exit 1
test "$KUBECONFIG" = "$EXPECTED_TARGET"
test -z "${HELM_KUBEAPISERVER+x}${HELM_KUBECONTEXT+x}${HELM_KUBEASUSER+x}"
test -z "${HELMFILE_KUBE_CONTEXT+x}${HELMFILE_NAMESPACE+x}"
test "$HELM_NAMESPACE" = unrelated-target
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

	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	var diagnostics bytes.Buffer
	require.NoError(t, helmfile.Sync(t.Context(), "bundle", "target", &diagnostics))
	require.Equal(t, "synced\n", diagnostics.String())
	// The environment of the test run can hold more HELM_KUBE variables, so check each name on its own.
	for _, name := range []string{"HELMFILE_KUBE_CONTEXT", "HELMFILE_NAMESPACE", "HELM_KUBEAPISERVER", "HELM_KUBEASUSER", "HELM_KUBECONTEXT"} {
		require.Contains(t, logged.String(), name)
	}
	require.NotContains(t, logged.String(), "HELM_NAMESPACE")
	require.NotContains(t, logged.String(), "unrelated-target")

	t.Setenv("TEST_EXIT", "9")
	var exitErr *exec.ExitError
	require.ErrorAs(t, helmfile.Sync(t.Context(), "bundle", "target", nil), &exitErr)
	require.Equal(t, 9, exitErr.ExitCode())

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, helmfile.Sync(ctx, "bundle", "target", nil), context.Canceled)
}

func TestSyncRequiresExplicitInputs(t *testing.T) {
	for _, inputs := range [][2]string{{"", "target"}, {"bundle", ""}} {
		require.ErrorContains(t, helmfile.Sync(t.Context(), inputs[0], inputs[1], nil), "requires")
	}
}

func TestSyncCancelsHelmChildren(t *testing.T) {
	t.Run("handles SIGTERM", func(t *testing.T) {
		output := cancelSyncWithChild(t, `trap 'echo stopping; exit 0' TERM; echo ready; while :; do sleep 0.1; done`)
		require.Contains(t, output, "stopping\n")
	})
	t.Run("ignores SIGTERM", func(t *testing.T) {
		cancelSyncWithChild(t, `trap '' TERM; echo ready; exec sleep 30`)
	})
}

func TestSyncReturnsAfterCancelWhenDiagnosticsBlock(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	require.NoError(t, os.WriteFile(filepath.Join(root, "helmfile"), []byte("#!/bin/sh\necho ready\nexec sleep 30\n"), 0o700))

	diagnostics := &blockingWriter{entered: make(chan struct{}), release: make(chan struct{})}
	defer close(diagnostics.release)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- helmfile.Sync(ctx, root, "target", diagnostics) }()

	select {
	case <-diagnostics.entered:
	case err := <-done:
		require.FailNow(t, "sync returned before writing output", "%v", err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the sync wrote no output")
	}
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorContains(t, err, "copy of helmfile output did not finish")
	case <-time.After(10 * time.Second):
		require.FailNow(t, "sync did not return while the diagnostics writer was blocked")
	}
}

func TestSyncFinishesWhenDiagnosticsFail(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	finished := filepath.Join(root, "finished")
	t.Setenv("TEST_FINISHED", finished)
	// The sync writes before and after a pause, so a closed pipe would stop it before the last line.
	// A child that outlives it keeps the pipe open, which must not hide the write error.
	script := "#!/bin/sh\nset -e\necho first\nsleep 0.3\necho second\n: >\"$TEST_FINISHED\"\nsleep 3 &\n"
	require.NoError(t, os.WriteFile(filepath.Join(root, "helmfile"), []byte(script), 0o700))

	err := helmfile.Sync(t.Context(), root, "target", failingWriter{})
	require.ErrorIs(t, err, errDiagnosticsFailed)
	require.FileExists(t, finished, "a failed diagnostics write must not stop the sync")
}

var errDiagnosticsFailed = errors.New("diagnostics failed")

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errDiagnosticsFailed }

// blockingWriter blocks every Write until release is closed.
type blockingWriter struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (w *blockingWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.entered) })
	<-w.release
	return len(p), nil
}

func cancelSyncWithChild(t *testing.T, child string) string {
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
	go func() { done <- helmfile.Sync(ctx, root, "target", diagnostics) }()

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
