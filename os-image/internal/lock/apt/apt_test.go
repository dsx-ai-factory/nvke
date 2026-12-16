// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package apt

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	oserr "github.com/dsx-ai-factory/nvke/os-image/internal/errors"
	"github.com/dsx-ai-factory/nvke/os-image/internal/lock"
	"github.com/dsx-ai-factory/nvke/os-image/internal/runner"
)

const sum = "ecdb6e87f94d9a9c5aa51e89c8b635b1f364476f318a92782b46542407627745"

func pkg(name, version, extra string) string {
	return "Package: " + name + "\nVersion: " + version + "\nArchitecture: amd64\nMaintainer: t\n" + extra +
		"Filename: pool/" + name + ".deb\nSize: 10\nSHA256: " + sum + "\nDescription: t\n"
}

func needApt(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("apt-get"); err != nil {
		t.Skip("apt-get is not on PATH")
	}
}

func code(t *testing.T, err error) oserr.Code {
	t.Helper()
	var coded *oserr.Error
	require.ErrorAs(t, err, &coded)
	return coded.Code
}

// TestResolveFixture resolves against flat fixture repositories: no network.
func TestResolveFixture(t *testing.T) {
	needApt(t)
	ctx := context.Background()
	sources := []lock.Source{
		{Origin: "ubuntu", Stanzas: []string{
			pkg("base-files", "13", "Essential: yes\nPriority: required\n"),
			pkg("libc6", "2.42", "Priority: required\n"),
			pkg("app", "1.0", "Depends: lib (>= 1), libibverbs1, libibmad5\nRecommends: extra\n"),
			pkg("lib", "1.2", ""),
			pkg("extra", "3", ""),
			// Higher than DOCA's, so only the pin can choose DOCA's.
			pkg("libibverbs1", "9999.0-1", ""),
			// The same version from both; Ubuntu's list loads first.
			pkg("libibmad5", "2607.0.8-1", ""),
			pkg("snapd", "2.70", ""),
		}},
		{Origin: "lock/doca", Pin: []string{"libibverbs1", "libibmad5"}, Stanzas: []string{pkg("libibverbs1", "2607.0.8-1", ""), pkg("libibmad5", "2607.0.8-1", "")}},
		{Origin: "render", Stanzas: []string{pkg("nvke-node-base", "0", "Depends: app\nConflicts: snapd\n")}},
	}
	s, err := Resolver{}.Open(ctx, "amd64", sources)
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()

	assert.Equal(t, []string{"base-files", "libc6"}, s.Required())
	assert.Equal(t, []string{"libibmad5", "libibverbs1"}, s.Names("lock/doca"))
	assert.NotEmpty(t, s.Version())

	got, err := s.Resolve(ctx, []string{"nvke-node-base"})
	require.NoError(t, err)
	by := map[string]lock.Resolved{}
	for _, r := range got {
		by[r.Name] = r
	}
	assert.ElementsMatch(t, []string{"nvke-node-base", "app", "lib", "extra", "libibverbs1", "libibmad5"}, keys(by), "Recommends are followed")
	assert.Equal(t, "lock/doca", by["libibmad5"].Origin, "an equal version is the pinned origin's")
	assert.Equal(t, []string{"ubuntu"}, by["libibmad5"].Also)
	// The pin wins over Ubuntu's higher version, and the collision is reported.
	assert.Equal(t, lock.Resolved{
		Name: "libibverbs1", Arch: "amd64", Version: "2607.0.8-1", Origin: "lock/doca",
		Size: 10, SHA256: sum, Filename: "pool/libibverbs1.deb", Also: []string{"ubuntu"},
	}, by["libibverbs1"])
	assert.Equal(t, "ubuntu", by["app"].Origin)
	assert.Empty(t, by["app"].Also)

	_, err = s.Resolve(ctx, []string{"nvke-node-base", "snapd"})
	assert.Equal(t, oserr.CodeLockUnresolvable, code(t, err), "the base conflicts with snapd")
	_, err = s.Resolve(ctx, []string{"no-such-package"})
	assert.Equal(t, oserr.CodeLockUnresolvable, code(t, err))
}

func TestOpenFailsOnAnUnreachableSource(t *testing.T) {
	needApt(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusGone) }))
	defer srv.Close()
	_, err := Resolver{Client: srv.Client()}.Open(context.Background(), "amd64", []lock.Source{
		{Origin: "ubuntu", URI: srv.URL + "/ubuntu/20200101T000000Z", Suites: []string{"resolute"}, Components: []string{"main"}},
	})
	assert.Equal(t, oserr.CodeSnapshotExpired, code(t, err))
}

// fakeApt answers apt-get --version, and fails args[1] (update or install)
// with fail.
func fakeApt(fail error) runner.Func {
	return func(ctx context.Context, c runner.Cmd) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if c.Args[0] == "--version" {
			return []byte("apt 3.2.1 (amd64)\n"), nil
		}
		return []byte("Reading package lists...\n"), fail
	}
}

func TestOpenFake(t *testing.T) {
	local := []lock.Source{{Origin: "local/nvke", Stanzas: []string{pkg("nvke-agent", "1", "")}}}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	tests := []struct {
		name string
		ctx  context.Context
		run  runner.Func
		want oserr.Code
	}{
		{"apt-get not on PATH", context.Background(), func(context.Context, runner.Cmd) ([]byte, error) {
			return nil, fmt.Errorf("running apt-get: %w", &exec.Error{Name: "apt-get", Err: exec.ErrNotFound})
		}, oserr.CodeUnsupported},
		{"update fails", context.Background(), fakeApt(errors.New("exit status 100")), oserr.CodeUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Resolver{Run: tt.run}.Open(tt.ctx, "amd64", local)
			assert.Equal(t, tt.want, code(t, err))
		})
	}
	_, err := Resolver{Run: fakeApt(nil)}.Open(cancelled, "amd64", local)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestResolveFake(t *testing.T) {
	s := &session{run: fakeApt(fmt.Errorf("running apt-get: %w: E: Unable to locate package x", &exec.ExitError{})), root: t.TempDir()}
	_, err := s.Resolve(context.Background(), []string{"x"})
	assert.Equal(t, oserr.CodeLockUnresolvable, code(t, err))
	assert.Contains(t, err.Error(), "Unable to locate package x", "apt's stderr is reported")

	s.run = fakeApt(errors.New("broken pipe"))
	_, err = s.Resolve(context.Background(), []string{"x"})
	assert.Equal(t, oserr.CodeInternal, code(t, err))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = s.Resolve(ctx, []string{"x"})
	assert.ErrorIs(t, err, context.Canceled)
}

func TestUpdateError(t *testing.T) {
	status := http.StatusNotFound
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/ubuntu/20200101T000000Z/dists/noble/InRelease", r.URL.Path)
		w.WriteHeader(status)
	}))
	defer srv.Close()
	r := Resolver{Client: srv.Client()}
	sources := []lock.Source{
		{Origin: "local/nvke", Stanzas: []string{"x"}},
		{Origin: "ubuntu", URI: srv.URL + "/ubuntu/20200101T000000Z", Suites: []string{"noble", "noble-updates"}},
	}
	ctx := context.Background()
	assert.Equal(t, oserr.CodeSnapshotExpired, code(t, r.updateError(ctx, sources, nil, errors.New("exit 100"))))
	status = http.StatusInternalServerError
	err := r.updateError(ctx, sources, []byte("E: 500 Internal Server Error"), errors.New("exit 100"))
	assert.Equal(t, oserr.CodeUnavailable, code(t, err))
	assert.Contains(t, err.Error(), "500 Internal Server Error")

	// Only the Ubuntu snapshot expires; a mirror that answers 404 is down.
	status = http.StatusNotFound
	sources[1].Origin = "mirror/x"
	assert.Equal(t, oserr.CodeUnavailable, code(t, r.updateError(ctx, sources, nil, errors.New("exit 100"))))
}

func TestListPrefix(t *testing.T) {
	assert.Equal(t, "snapshot.ubuntu.com_ubuntu_20261119T000000Z_", listPrefix("https://snapshot.ubuntu.com/ubuntu/20261119T000000Z"))
	assert.Equal(t, "_tmp_root_repos_3_", listPrefix("file:/tmp/root/repos/3"))
	// apt quotes its bad set, such as _ and ~, and spaces.
	assert.Equal(t, "_tmp_a%5fb%7ec%20d_repos_3_", listPrefix("file:/tmp/a_b~c d/repos/3"))
	assert.Equal(t, "mirror.example:8080_doca_", listPrefix("https://mirror.example:8080/doca/"))
}

func TestIndexDebs(t *testing.T) {
	if _, err := exec.LookPath("dpkg-deb"); err != nil {
		t.Skip("dpkg-deb is not on PATH")
	}
	// A glob character in the directory name is literal.
	dir := filepath.Join(t.TempDir(), "artifacts[old]")
	require.NoError(t, os.Mkdir(dir, 0o755))
	build := filepath.Join(t.TempDir(), "pkg")
	require.NoError(t, os.MkdirAll(filepath.Join(build, "DEBIAN"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(build, "DEBIAN/control"),
		[]byte("Package: nvke-agent\nVersion: 1.0\nArchitecture: amd64\nMaintainer: t\nDepends: libc6\nDescription: t\n"), 0o644))
	out, err := exec.Command("dpkg-deb", "--build", "--root-owner-group", build, filepath.Join(dir, "nvke-agent_1.0_amd64.deb")).CombinedOutput()
	require.NoError(t, err, string(out))

	got, err := IndexDebs(context.Background(), runner.Exec{}, dir)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "nvke-agent", lock.Field(got[0], "Package"))
	assert.Equal(t, "libc6", lock.Field(got[0], "Depends"))
	assert.Equal(t, "./nvke-agent_1.0_amd64.deb", lock.Field(got[0], "Filename"))
	assert.Len(t, lock.Field(got[0], "SHA256"), 64)

	_, err = IndexDebs(context.Background(), runner.Exec{}, t.TempDir())
	assert.Equal(t, oserr.CodeInputMissing, code(t, err))

	require.NoError(t, os.WriteFile(filepath.Join(dir, "broken_1_amd64.deb"), []byte("not a deb"), 0o644))
	_, err = IndexDebs(context.Background(), runner.Exec{}, dir)
	assert.Equal(t, oserr.CodeUsage, code(t, err))
	assert.Contains(t, err.Error(), "broken_1_amd64.deb is not a readable deb")
}

func keys(m map[string]lock.Resolved) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestParseInst(t *testing.T) {
	out := []byte("NOTE: simulation\n" +
		"Inst bash (5.2-1 Ubuntu:24.04/noble [amd64])\n" +
		"Inst tzdata [2024a-1] (2024b-1 Ubuntu:24.04/noble-updates [all])\n" +
		"Conf bash (5.2-1 Ubuntu:24.04/noble [amd64])\n")
	got, err := parseInst(out)
	require.NoError(t, err)
	assert.Equal(t, [][3]string{{"bash", "5.2-1", "amd64"}, {"tzdata", "2024b-1", "all"}}, got)

	_, err = parseInst([]byte("Inst bash 5.2-1 amd64\n"))
	require.ErrorContains(t, err, `cannot parse apt-get's line "Inst bash 5.2-1 amd64"`)
}
