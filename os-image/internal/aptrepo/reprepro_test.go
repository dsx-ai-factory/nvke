// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package aptrepo_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/aptrepo"
	"github.com/dsx-ai-factory/nvke/os-image/internal/aptrepo/aptrepotest"
	"github.com/dsx-ai-factory/nvke/os-image/internal/runner"
)

var (
	unitAgent = aptrepo.Deb{Path: "placeholder/nvke-test-agent_1.0_amd64.deb", Package: "nvke-test-agent", Version: "1.0", Architecture: "amd64"}
	unitTools = aptrepo.Deb{Path: "placeholder/nvke-test-tools_1.0_arm64.deb", Package: "nvke-test-tools", Version: "1.0", Architecture: "arm64"}
)

// privateTmp points os.TempDir() at a new, empty directory for the rest of the
// test, so a Reprepro's private directory lands inside it, and returns it.
func privateTmp(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	return dir
}

// entries lists the names in dir.
func entries(t *testing.T, dir string) []string {
	t.Helper()
	des, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := []string{}
	for _, de := range des {
		names = append(names, de.Name())
	}
	return names
}

// repreproCommand is the reprepro subcommand of c, the first argument after
// "--", or "" when c is not a reprepro call.
func repreproCommand(c runner.Cmd) string {
	if c.Name != "reprepro" {
		return ""
	}
	if i := slices.Index(c.Args, "--"); i >= 0 && i+1 < len(c.Args) {
		return c.Args[i+1]
	}
	return ""
}

// noTool is a runner that fails the test when it is called.
func noTool(t *testing.T) runner.Func {
	return func(_ context.Context, c runner.Cmd) ([]byte, error) {
		t.Errorf("unexpected call of %s %q", c.Name, c.Args)
		return nil, nil
	}
}

func TestNewRepreproRefuses(t *testing.T) {
	tests := []struct {
		name string
		// root returns the root to pass, made under dir.
		root  func(t *testing.T, dir string) string
		suite aptrepo.Suite
	}{
		{name: "root missing", suite: ruleSuite, root: func(_ *testing.T, dir string) string { return filepath.Join(dir, "nvke-test-missing") }},
		{name: "root is a file", suite: ruleSuite, root: func(t *testing.T, dir string) string {
			p := filepath.Join(dir, "nvke-test-file")
			require.NoError(t, os.WriteFile(p, []byte("nvke-test"), 0o644))
			return p
		}},
		{name: "root not empty", suite: ruleSuite, root: func(t *testing.T, dir string) string {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "nvke-test-file"), []byte("nvke-test"), 0o644))
			return dir
		}},
		{name: "empty codename", suite: aptrepo.Suite{Architectures: []string{"amd64"}, Components: []string{"main"}}},
		{name: "codename with a slash", suite: aptrepo.Suite{Codename: "nvke/test", Architectures: []string{"amd64"}, Components: []string{"main"}}},
		{name: "codename dot", suite: aptrepo.Suite{Codename: ".", Architectures: []string{"amd64"}, Components: []string{"main"}}},
		{name: "codename dot dot", suite: aptrepo.Suite{Codename: "..", Architectures: []string{"amd64"}, Components: []string{"main"}}},
		{name: "no architecture", suite: aptrepo.Suite{Codename: "nvke-test", Components: []string{"main"}}},
		{name: "no component", suite: aptrepo.Suite{Codename: "nvke-test", Architectures: []string{"amd64"}}},
		{name: "component with white space", suite: aptrepo.Suite{Codename: "nvke-test", Architectures: []string{"amd64"}, Components: []string{"main nvke-test"}}},
		{name: "empty architecture", suite: aptrepo.Suite{Codename: "nvke-test", Architectures: []string{""}, Components: []string{"main"}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tmp := privateTmp(t)
			dir := t.TempDir()
			root := dir
			if tc.root != nil {
				root = tc.root(t, dir)
			}
			before := entries(t, dir)

			e, err := aptrepo.NewReprepro(noTool(t), root, tc.suite)

			require.Error(t, err)
			assert.NotErrorIs(t, err, aptrepo.ErrInvalidInput)
			assert.Nil(t, e)
			assert.Empty(t, entries(t, tmp), "a refusal leaves no private directory")
			assert.Equal(t, before, entries(t, dir), "a refusal leaves the root as it was")
		})
	}
}

func TestRepreproClose(t *testing.T) {
	ctx := context.Background()
	tmp := privateTmp(t)
	e, err := aptrepo.NewReprepro(noTool(t), t.TempDir(), ruleSuite)
	require.NoError(t, err)
	require.Len(t, entries(t, tmp), 1, "the private directory")

	require.NoError(t, e.Close())
	assert.Empty(t, entries(t, tmp), "Close removes the private directory")
	assert.NoError(t, e.Close(), "a second Close")

	err = e.Add(ctx, "main", unitAgent)
	require.Error(t, err)
	assert.NotErrorIs(t, err, aptrepo.ErrInvalidInput)
	err = e.Add(ctx, unknownComp, unitAgent)
	require.Error(t, err)
	assert.NotErrorIs(t, err, aptrepo.ErrInvalidInput)
	signer := &aptrepotest.Signer{}
	err = e.Publish(ctx, signer)
	require.Error(t, err)
	assert.NotErrorIs(t, err, aptrepo.ErrInvalidInput)
	assert.Empty(t, signer.Signed, "a closed engine does not call Sign")
	assert.Empty(t, entries(t, tmp))
}

// TestRepreproAddToolFailure drives Add through a runner.Func standing in for
// reprepro: the calls a case's fails picks get failWith's answer, and every
// other call succeeds.
func TestRepreproAddToolFailure(t *testing.T) {
	refuse := runner.Func(func(ctx context.Context, _ runner.Cmd) ([]byte, error) {
		return runner.Exec{}.Run(ctx, runner.Cmd{Name: "sh", Args: []string{"-c", "echo refused >&2; exit 1"}})
	})
	all := func(string, string) bool { return true }
	includeOfTools := func(command, last string) bool { return command == "includedeb" && last == unitTools.Path }

	tests := []struct {
		name   string
		cancel bool
		// fails picks the calls that fail by their reprepro command and last
		// argument.
		fails    func(command, last string) bool
		failWith runner.Func
		check    func(t *testing.T, err error)
		// wantUsable is whether Add and Publish still work afterwards, rather
		// than the failure using the engine up.
		wantUsable bool
	}{
		{
			name:     "include exits non-zero",
			fails:    includeOfTools,
			failWith: refuse,
			check: func(t *testing.T, err error) {
				require.ErrorIs(t, err, aptrepo.ErrInvalidInput)
				assert.Contains(t, err.Error(), unitTools.Path)
				assert.Contains(t, err.Error(), "refused")
			},
			wantUsable: true,
		},
		{
			name:  "include killed by a signal",
			fails: includeOfTools,
			failWith: func(ctx context.Context, _ runner.Cmd) ([]byte, error) {
				return runner.Exec{}.Run(ctx, runner.Cmd{Name: "sh", Args: []string{"-c", "kill -KILL $$"}})
			},
			check: func(t *testing.T, err error) {
				var exit *exec.ExitError
				require.ErrorAs(t, err, &exit)
				assert.NotErrorIs(t, err, aptrepo.ErrInvalidInput, "a killed reprepro did not refuse the deb")
				assert.Contains(t, err.Error(), unitTools.Path)
			},
		},
		{
			name:  "reprepro not on PATH",
			fails: all,
			failWith: func(ctx context.Context, _ runner.Cmd) ([]byte, error) {
				return runner.Exec{}.Run(ctx, runner.Cmd{Name: "nvke-test-no-such-program"})
			},
			check: func(t *testing.T, err error) {
				require.ErrorIs(t, err, exec.ErrNotFound)
				assert.NotErrorIs(t, err, aptrepo.ErrInvalidInput)
			},
		},
		{
			name:   "cancelled ctx",
			cancel: true,
			fails:  all,
			failWith: func(ctx context.Context, _ runner.Cmd) ([]byte, error) {
				return runner.Exec{}.Run(ctx, runner.Cmd{Name: "sh", Args: []string{"-c", "true"}})
			},
			check: func(t *testing.T, err error) {
				require.ErrorIs(t, err, context.Canceled)
				assert.NotErrorIs(t, err, aptrepo.ErrInvalidInput)
			},
		},
		{
			name:     "removing what a refused Add included fails",
			fails:    func(command, last string) bool { return command == "remove" || includeOfTools(command, last) },
			failWith: refuse,
			check: func(t *testing.T, err error) {
				require.Error(t, err)
				assert.NotErrorIs(t, err, aptrepo.ErrInvalidInput)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			privateTmp(t)
			root := t.TempDir()
			failing := true
			run := runner.Func(func(ctx context.Context, c runner.Cmd) ([]byte, error) {
				command := repreproCommand(c)
				if failing && tc.fails(command, c.Args[len(c.Args)-1]) {
					return tc.failWith(ctx, c)
				}
				if command == "export" {
					writeRelease(t, root)
				}
				return nil, nil
			})
			e, err := aptrepo.NewReprepro(run, root, ruleSuite)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, e.Close()) })

			ctx, cancel := context.WithCancel(context.Background())
			if tc.cancel {
				cancel()
			}
			err = e.Add(ctx, "main", unitAgent, unitTools)
			cancel()
			tc.check(t, err)

			// With the tool working again, a usable engine takes the same debs,
			// since the failed Add added nothing. A used-up one refuses every
			// Add and Publish, and calls no Sign.
			failing = false
			ctx = context.Background()
			err = e.Add(ctx, "main", unitAgent, unitTools)
			if tc.wantUsable {
				require.NoError(t, err, "the failed Add added nothing")
				require.NoError(t, e.Publish(ctx, &aptrepotest.Signer{}))
				return
			}
			require.Error(t, err)
			assert.NotErrorIs(t, err, aptrepo.ErrInvalidInput)
			err = e.Add(ctx, unknownComp, unitAgent)
			require.Error(t, err)
			assert.NotErrorIs(t, err, aptrepo.ErrInvalidInput, "a used-up engine refuses whatever the arguments")
			signer := &aptrepotest.Signer{}
			err = e.Publish(ctx, signer)
			require.Error(t, err)
			assert.NotErrorIs(t, err, aptrepo.ErrInvalidInput)
			assert.Empty(t, signer.Signed, "a used-up engine does not call Sign")
		})
	}
}

// writeRelease stands in for reprepro's export: it writes the Release file
// Publish reads.
func writeRelease(t *testing.T, root string) {
	t.Helper()
	dist := filepath.Join(root, "dists", ruleSuite.Codename)
	require.NoError(t, os.MkdirAll(dist, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dist, "Release"), []byte("Codename: nvke-test\n"), 0o644))
}

func TestRepreproEnv(t *testing.T) {
	const markerVar = "NVKE_TEST_ENV_MARKER"
	privateTmp(t)
	t.Setenv("SOURCE_DATE_EPOCH", "315532800")
	t.Setenv(markerVar, "nvke-test-marker")
	root := t.TempDir()
	var cmds []runner.Cmd
	run := runner.Func(func(_ context.Context, c runner.Cmd) ([]byte, error) {
		cmds = append(cmds, c)
		if repreproCommand(c) == "export" {
			writeRelease(t, root)
		}
		return nil, nil
	})
	ctx := context.Background()
	e, err := aptrepo.NewReprepro(run, root, ruleSuite)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, e.Close()) })

	require.NoError(t, e.Add(ctx, "main", unitAgent))
	require.NoError(t, e.Publish(ctx, &aptrepotest.Signer{}))

	require.NotEmpty(t, cmds)
	for _, c := range cmds {
		require.NotNil(t, c.Env, "%s %q", c.Name, c.Args)
		assert.Contains(t, c.Env, markerVar+"=nvke-test-marker", "the rest of the environment is kept")
		for _, kv := range c.Env {
			assert.False(t, strings.HasPrefix(kv, "SOURCE_DATE_EPOCH="), "%s %q: %s", c.Name, c.Args, kv)
		}
	}
}
