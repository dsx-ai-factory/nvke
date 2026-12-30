// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package publish_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/aptrepo"
	"github.com/dsx-ai-factory/nvke/os-image/internal/aptrepo/aptrepotest"
	"github.com/dsx-ai-factory/nvke/os-image/internal/catalog"
	"github.com/dsx-ai-factory/nvke/os-image/internal/publish"
	"github.com/dsx-ai-factory/nvke/os-image/internal/release"
	"github.com/dsx-ai-factory/nvke/os-image/internal/runner"
)

// catalogPackages are the packages of the one made-up lock per kind that
// layout writes.
var catalogPackages = []string{
	"nvke-kubeadm-distro-0.91.1",
	"nvke-cni-calico-manifests-0.81.1",
	"nvke-cni-calico-images-0.81.1",
	"nvke-cni-ovn-charts-0.71.1",
	"nvke-cni-ovn-images-0.71.1",
}

// layout writes one amd64 deb per package and one made-up lock per kind, and
// returns the debs directory, the packages directory, and a Func standing in
// for dpkg-deb that answers for those debs only.
func layout(t *testing.T, packages ...string) (debs, packagesDir string, run runner.Func) {
	t.Helper()
	debs, packagesDir = t.TempDir(), t.TempDir()
	fields := map[string]string{}
	for _, p := range packages {
		// file=package names a deb whose file is not its package's name.
		file, pkg, ok := strings.Cut(p, "=")
		if !ok {
			pkg = file
		}
		path := filepath.Join(debs, file+".deb")
		require.NoError(t, os.WriteFile(path, nil, 0o644))
		fields[path] = fmt.Sprintf("Package: %s\nVersion: 1.0-test\nArchitecture: amd64\n", pkg)
	}
	for kind, lock := range map[string]string{"kubeadm-distro": "v0.91.1.lock", "cni-calico": "v0.81.1.lock", "cni-ovn": "0.71.1.lock"} {
		dir := filepath.Join(packagesDir, kind, "lock", "amd64")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, lock), nil, 0o644))
	}
	run = func(_ context.Context, c runner.Cmd) ([]byte, error) {
		if c.Name == "dpkg-deb" && len(c.Args) > 1 {
			if out, ok := fields[c.Args[1]]; ok {
				return []byte(out), nil
			}
		}
		t.Errorf("unexpected program call: %s %q", c.Name, c.Args)
		return nil, errors.New("unexpected program call")
	}
	return debs, packagesDir, run
}

// requireNothingAt asserts that out does not exist and its parent is empty.
func requireNothingAt(t *testing.T, out string) {
	t.Helper()
	_, err := os.Lstat(out)
	require.ErrorIs(t, err, fs.ErrNotExist)
	entries, err := os.ReadDir(filepath.Dir(out))
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestSuiteName(t *testing.T) {
	tests := []struct{ version, want string }{
		{"v1.2.3", "nvke-v1.2.3"},
		{"v1.2.3-4-gabcdef0-dirty", "nvke-v1.2.3-4-gabcdef0-dirty"},
		{"abcdef0", "nvke-abcdef0"},
	}
	for _, tc := range tests {
		t.Run(tc.version, func(t *testing.T) {
			require.Equal(t, tc.want, publish.SuiteName(tc.version))
		})
	}
}

// A catalog error is an input error that still matches catalog's sentinel.
func TestPublishCatalogError(t *testing.T) {
	debs, packagesDir, run := layout(t, "nvke-agent")
	out := filepath.Join(t.TempDir(), "repo")
	deps := publish.Deps{Run: run, Log: slog.New(slog.DiscardHandler)}

	_, err := publish.Publish(context.Background(), deps, publish.Options{
		Debs: debs, Out: out, Version: "v1.2.3", Arch: "amd64", PackagesDir: packagesDir,
	})

	require.ErrorIs(t, err, aptrepo.ErrInvalidInput)
	require.ErrorIs(t, err, catalog.ErrMissingDeb)
	requireNothingAt(t, out)
}

type closingEngine struct {
	*aptrepotest.Engine
	closed   bool
	closeErr error
}

func (e *closingEngine) Close() error { e.closed = true; return e.closeErr }

type closingSigner struct {
	*aptrepotest.Signer
	closed   bool
	closeErr error
}

func (s *closingSigner) Close() error { s.closed = true; return s.closeErr }

// An engine and a signer that implement io.Closer are closed on success and
// on failure, and a failure to close fails the run.
func TestPublishClosesEngineAndSigner(t *testing.T) {
	errAdd := errors.New("adding failed")
	errClose := errors.New("closing failed")
	tests := []struct {
		name                           string
		addErr, engineClose, signClose error
		wantErr                        error
	}{
		{name: "success"},
		{name: "a failed Add", addErr: errAdd, wantErr: errAdd},
		{name: "the engine fails to close", engineClose: errClose, wantErr: errClose},
		{name: "the signer fails to close", signClose: errClose, wantErr: errClose},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			debs, packagesDir, run := layout(t, append([]string{"nvke-agent"}, catalogPackages...)...)
			out := filepath.Join(t.TempDir(), "repo")
			engine := &closingEngine{closeErr: tc.engineClose}
			signer := &closingSigner{Signer: &aptrepotest.Signer{Key: []byte("marker, not a key")}, closeErr: tc.signClose}
			deps := publish.Deps{
				Run: run,
				NewEngine: func(_ string, suite aptrepo.Suite) (aptrepo.Engine, error) {
					engine.Engine = aptrepotest.NewEngine(suite)
					engine.AddErr = tc.addErr
					return engine, nil
				},
				NewSigner: func(context.Context) (aptrepo.Signer, error) { return signer, nil },
				Log:       slog.New(slog.DiscardHandler),
			}

			_, err := publish.Publish(context.Background(), deps, publish.Options{
				Debs: debs, Out: out, Version: "v1.2.3", Arch: "amd64", PackagesDir: packagesDir,
			})

			require.True(t, engine.closed, "the engine must be closed")
			require.True(t, signer.closed, "the signer must be closed")
			if tc.wantErr == nil {
				require.NoError(t, err)
				require.DirExists(t, out)
				return
			}
			require.ErrorIs(t, err, tc.wantErr)
			requireNothingAt(t, out)
		})
	}
}

func TestPublishWithoutCalicoRejectsConflicts(t *testing.T) {
	for _, tc := range []struct {
		name    string
		streams catalog.Streams
		lock    *release.Lock
		debs    []string
	}{
		{name: "streams", streams: catalog.Streams{WithoutCalico: true, Calico: []string{"0.81.1"}}},
		{name: "locked main", streams: catalog.Streams{WithoutCalico: true}, lock: &release.Lock{Packages: map[string][]release.LockedPackage{"amd64": {{Name: "nvke-cni-calico-manifests-0.81.1"}}}}},
		{name: "locked catalog", streams: catalog.Streams{WithoutCalico: true}, lock: &release.Lock{Packages: map[string][]release.LockedPackage{"amd64": {{Name: "nvke-cni-calico-images-0.81.1", Component: catalog.Component}}}}},
		{name: "misleading deb", streams: catalog.Streams{WithoutCalico: true}, debs: []string{"innocent=nvke-cni-calico-images-0.81.1"}},
		{name: "legacy misleading deb", streams: catalog.Streams{WithoutCalico: true}, debs: []string{"innocent=nke-cni-calico-images-0.81.1"}},
		{name: "legacy locked main", streams: catalog.Streams{WithoutCalico: true}, lock: &release.Lock{Packages: map[string][]release.LockedPackage{"amd64": {{Name: "nke-cni-calico-manifests-0.81.1"}}}}},
		{name: "legacy locked catalog", streams: catalog.Streams{WithoutCalico: true}, lock: &release.Lock{Packages: map[string][]release.LockedPackage{"amd64": {{Name: "nke-cni-calico-images-0.81.1", Component: catalog.Component}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			packages := []string{"nvke-agent", "nvke-kubeadm-distro-0.91.1", "nvke-cni-ovn-charts-0.71.1", "nvke-cni-ovn-images-0.71.1"}
			debs, dir, run := layout(t, append(packages, tc.debs...)...)
			out := filepath.Join(t.TempDir(), "repo")
			calls := 0
			counted := runner.Func(func(ctx context.Context, cmd runner.Cmd) ([]byte, error) {
				calls++
				return run(ctx, cmd)
			})
			_, err := publish.Publish(context.Background(), publish.Deps{Run: counted, Log: slog.New(slog.DiscardHandler)}, publish.Options{Debs: debs, Out: out, Arch: "amd64", PackagesDir: dir, Streams: tc.streams, Lock: tc.lock})
			require.ErrorIs(t, err, aptrepo.ErrInvalidInput)
			if tc.lock != nil {
				require.Contains(t, err.Error(), "Calico excluded but lock contains "+tc.lock.Packages["amd64"][0].Name)
				require.Zero(t, calls, "the lock must be rejected before reading debs")
			}
			requireNothingAt(t, out)
		})
	}
}
