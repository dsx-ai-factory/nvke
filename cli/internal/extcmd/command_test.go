// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package extcmd_test

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/cli/internal/extcmd"
	"github.com/dsx-ai-factory/nvke/cli/internal/redact"
)

func TestCombinedOutputReturnsOutputOfAFailedCommand(t *testing.T) {
	out, err := extcmd.New("sh", "-c", "echo to-stdout; echo to-stderr >&2; exit 3").CombinedOutput(t.Context())

	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	require.Equal(t, 3, exitErr.ExitCode())
	require.Equal(t, "to-stdout\nto-stderr\n", out)
}

func TestCommandEnvironmentAndDirectory(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Setenv("EXTCMD_INHERITED", "inherited")
	t.Setenv("EXTCMD_DROPPED", "dropped")
	t.Setenv("EXTCMD_REPLACED", "inherited")

	out, err := extcmd.New("sh", "-c", `echo "$EXTCMD_INHERITED ${EXTCMD_DROPPED-unset} $EXTCMD_REPLACED $EXTCMD_SET"; pwd -P`).
		Dir(dir).
		DropEnv(func(name string) bool { return strings.HasPrefix(name, "EXTCMD_DROP") }).
		Env("EXTCMD_REPLACED", "replaced").
		Env("EXTCMD_SET", "set").
		CombinedOutput(t.Context())

	require.NoError(t, err)
	require.Equal(t, "inherited unset replaced set\n"+dir+"\n", out)
}

func TestRunWritesOutput(t *testing.T) {
	const script = "echo to-stdout; echo to-stderr >&2"

	t.Run("to a writer that is not a file", func(t *testing.T) {
		var output bytes.Buffer
		require.NoError(t, extcmd.New("sh", "-c", script).OutputTo(&output).Run(t.Context()))
		require.Equal(t, "to-stdout\nto-stderr\n", output.String())
	})
	t.Run("to a file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "output")
		file, err := os.Create(path)
		require.NoError(t, err)
		defer file.Close()
		require.NoError(t, extcmd.New("sh", "-c", script).OutputTo(file).Run(t.Context()))
		written, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, "to-stdout\nto-stderr\n", string(written))
	})
	t.Run("to no writer", func(t *testing.T) {
		require.NoError(t, extcmd.New("sh", "-c", script).Run(t.Context()))
	})
}

func TestRunWritesStderrOnly(t *testing.T) {
	var output bytes.Buffer
	require.NoError(t, extcmd.New("sh", "-c", "echo to-stdout; echo to-stderr >&2").StderrTo(&output).Run(t.Context()))
	require.Equal(t, "to-stderr\n", output.String())
}

func TestCommandArguments(t *testing.T) {
	first := []string{"-c", `echo "$@"`, "sh"}
	out, err := extcmd.New("sh", first...).
		Args("always").
		ArgsIf(false, "skipped").
		ArgsIf(true, "added", "twice").
		CombinedOutput(t.Context())

	require.NoError(t, err)
	require.Equal(t, "always added twice\n", out)
	require.Equal(t, []string{"-c", `echo "$@"`, "sh"}, first, "the caller's slice stays as it is")
}

func TestCommandLineIsLoggedWithCredentialsMasked(t *testing.T) {
	const credential = "extcmd-test-credential"
	redact.RegisterSecret(credential)
	var records bytes.Buffer
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	slog.SetDefault(slog.New(slog.NewTextHandler(&records, &slog.HandlerOptions{Level: slog.LevelDebug, ReplaceAttr: redact.ReplaceAttr})))

	_, err := extcmd.New("sh", "-c", "exit 0", "sh", "--password", credential).CombinedOutput(t.Context())
	require.NoError(t, err)
	require.NoError(t, extcmd.New("sh", "-c", "exit 0").Env("EXTCMD_TOKEN", "from-environment").Run(t.Context()))

	logged := records.String()
	require.Contains(t, logged, `program=sh args="-c exit 0 sh --password `+redact.Placeholder+`"`)
	require.Equal(t, 2, strings.Count(logged, "running external program"))
	require.NotContains(t, logged, credential)
	require.NotContains(t, logged, "from-environment")
}

func TestRunReportsFailureAndCancellation(t *testing.T) {
	var exitErr *exec.ExitError
	require.ErrorAs(t, extcmd.New("sh", "-c", "exit 9").Run(t.Context()), &exitErr)
	require.Equal(t, 9, exitErr.ExitCode())

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, extcmd.New("sh", "-c", "exit 0").Run(ctx), context.Canceled)
}
