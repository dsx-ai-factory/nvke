// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// captureHandler records every log record, at every level.
type captureHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, r.Clone())
	return nil
}

func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h *captureHandler) WithGroup(string) slog.Handler { return h }

// captureLogs installs a capturing default logger until the test ends.
func captureLogs(t *testing.T) *captureHandler {
	t.Helper()
	prev := slog.Default()
	h := &captureHandler{}
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return h
}

// physical resolves symlinks in a directory path: on macOS /var is a symlink
// to /private/var.
func physical(t *testing.T, dir string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	return resolved
}

func TestExecRun(t *testing.T) {
	const processVar, givenVar = "NVKE_RUNNER_TEST_PROCESS", "NVKE_RUNNER_TEST_GIVEN"
	printVars := `printf '%s|%s' "${` + processVar + `-unset}" "${` + givenVar + `-unset}"`

	tests := []struct {
		name string
		// setup returns the command and the stdout it must produce. It may set
		// process environment and create directories.
		setup       func(t *testing.T) (Cmd, string)
		cancelAfter time.Duration
		// wantErr checks the error; nil means Run must succeed.
		wantErr func(t *testing.T, err error)
	}{
		{
			name: "returns stdout only",
			setup: func(*testing.T) (Cmd, string) {
				return Cmd{Name: "sh", Args: []string{"-c", "printf out; printf err >&2"}}, "out"
			},
		},
		{
			name: "nil env runs with the process environment",
			setup: func(t *testing.T) (Cmd, string) {
				t.Setenv(processVar, "from-process")
				return Cmd{Name: "sh", Args: []string{"-c", printVars}}, "from-process|unset"
			},
		},
		{
			name: "non-nil env replaces the process environment",
			setup: func(t *testing.T) (Cmd, string) {
				t.Setenv(processVar, "from-process")
				return Cmd{Name: "sh", Args: []string{"-c", printVars}, Env: []string{givenVar + "=nvke-env-value"}}, "unset|nvke-env-value"
			},
		},
		{
			name: "empty dir is the current directory",
			setup: func(t *testing.T) (Cmd, string) {
				wd, err := os.Getwd()
				require.NoError(t, err)
				return Cmd{Name: "sh", Args: []string{"-c", "pwd -P"}}, physical(t, wd) + "\n"
			},
		},
		{
			name: "dir sets the working directory",
			setup: func(t *testing.T) (Cmd, string) {
				dir := t.TempDir()
				return Cmd{Name: "sh", Args: []string{"-c", "pwd -P"}, Dir: dir}, physical(t, dir) + "\n"
			},
		},
		{
			name: "nil stdin gives no input",
			setup: func(*testing.T) (Cmd, string) {
				return Cmd{Name: "sh", Args: []string{"-c", "cat"}}, ""
			},
		},
		{
			name: "stdin is fed exactly",
			setup: func(*testing.T) (Cmd, string) {
				in := "  nvke-stdin-first\n\nnvke-stdin-second\tnvke-stdin-third\n"
				return Cmd{Name: "sh", Args: []string{"-c", "cat"}, Stdin: []byte(in)}, in
			},
		},
		{
			name: "program not on PATH",
			setup: func(*testing.T) (Cmd, string) {
				return Cmd{Name: "nvke-runner-test-no-such-program"}, ""
			},
			wantErr: func(t *testing.T, err error) {
				assert.ErrorIs(t, err, exec.ErrNotFound)
			},
		},
		{
			name: "non-zero exit",
			setup: func(*testing.T) (Cmd, string) {
				return Cmd{Name: "sh", Args: []string{"-c", `printf partial; printf '  nvke refused\n  the input \n\n' >&2; exit 3`}}, "partial"
			},
			wantErr: func(t *testing.T, err error) {
				assert.Regexp(t, `\bsh\b`, err.Error())
				assert.Contains(t, err.Error(), "nvke refused\n  the input")
				assert.NotContains(t, err.Error(), "  nvke refused")
				assert.NotContains(t, err.Error(), "the input \n")
				var exitErr *exec.ExitError
				require.ErrorAs(t, err, &exitErr)
				assert.Equal(t, 3, exitErr.ExitCode())
				assert.NotErrorIs(t, err, context.Canceled)
			},
		},
		{
			name: "cancel kills a program whose child holds stdout open",
			setup: func(*testing.T) (Cmd, string) {
				return Cmd{Name: "sh", Args: []string{"-c", "sleep 30; :"}}, ""
			},
			cancelAfter: 100 * time.Millisecond,
			wantErr: func(t *testing.T, err error) {
				assert.ErrorIs(t, err, context.Canceled)
				var exitErr *exec.ExitError
				assert.NotErrorAs(t, err, &exitErr)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			c, want := tc.setup(t)

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if tc.cancelAfter > 0 {
				time.AfterFunc(tc.cancelAfter, cancel)
			}
			start := time.Now()
			out, err := Exec{}.Run(ctx, c)
			elapsed := time.Since(start)

			assert.Less(t, elapsed, 5*time.Second, "Run must return promptly")
			if tc.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				tc.wantErr(t, err)
			}
			assert.Equal(t, want, string(out))

			require.Len(t, logs.records, 1, "one log record per call")
			r := logs.records[0]
			assert.Equal(t, slog.LevelDebug, r.Level)
			attrs := map[string]any{}
			r.Attrs(func(a slog.Attr) bool {
				attrs[a.Key] = a.Value.Any()
				return true
			})
			assert.Equal(t, c.Name, attrs["program"])
			assert.Equal(t, c.Args, attrs["args"])

			var rendered bytes.Buffer
			require.NoError(t, slog.NewTextHandler(&rendered, &slog.HandlerOptions{Level: slog.LevelDebug}).Handle(ctx, r))
			for _, kv := range c.Env {
				_, value, _ := strings.Cut(kv, "=")
				assert.NotContains(t, rendered.String(), value, "the log must not carry Env")
			}
			for _, field := range strings.Fields(string(c.Stdin)) {
				assert.NotContains(t, rendered.String(), field, "the log must not carry Stdin")
			}
		})
	}
}

func TestFuncRun(t *testing.T) {
	type ctxKey struct{}
	errRefused := errors.New("nvke-test refused")

	tests := []struct {
		name    string
		out     []byte
		err     error
		wantOut []byte
	}{
		{name: "returns the function's output", out: []byte("nvke-out"), wantOut: []byte("nvke-out")},
		{name: "returns the function's error", out: []byte("partial"), err: errRefused, wantOut: []byte("partial")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.WithValue(context.Background(), ctxKey{}, "nvke-ctx")
			c := Cmd{Name: "nvke-tool", Args: []string{"a", "b"}, Env: []string{"K=V"}, Dir: "/nvke", Stdin: []byte("in")}

			var gotCtx context.Context
			var gotCmd Cmd
			var r Runner = Func(func(ctx context.Context, c Cmd) ([]byte, error) {
				gotCtx, gotCmd = ctx, c
				return tc.out, tc.err
			})
			out, err := r.Run(ctx, c)

			assert.Equal(t, tc.wantOut, out)
			assert.Equal(t, tc.err, err)
			assert.Equal(t, "nvke-ctx", gotCtx.Value(ctxKey{}))
			assert.Equal(t, c, gotCmd)
		})
	}
}
