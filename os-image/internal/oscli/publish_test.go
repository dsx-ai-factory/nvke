// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package oscli_test

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/aptrepo"
	"github.com/dsx-ai-factory/nvke/os-image/internal/aptrepo/aptrepotest"
	"github.com/dsx-ai-factory/nvke/os-image/internal/oscli"
	"github.com/dsx-ai-factory/nvke/os-image/internal/publish"
	"github.com/dsx-ai-factory/nvke/os-image/internal/runner"
)

const (
	// publishAppVersion is the app's own version. A run whose --version the
	// app took for its version flag would print it.
	publishAppVersion = "v9.9.9-app"
	// describeVersion is the image version as git describe prints it.
	describeVersion = "v1.2.3-4-gabcdef0-dirty"
)

// keyMarker is what the fake signer returns as its public key: marker bytes,
// never key material.
var keyMarker = []byte("aptrepotest public key marker, not a key\n")

// publishLocks is a made-up lock tree, written for amd64 and arm64.
var publishLocks = map[string][]string{
	"kubeadm-distro": {"v0.91.1.lock", "v0.92.1.lock", "v0.93.1.lock"},
	"cni-calico":     {"v0.81.1.lock", "v0.82.1.lock"},
	"cni-ovn":        {"0.71.1.lock", "0.72.1.lock"},
}

// allCatalog are the packages publishLocks stand for.
var allCatalog = []string{
	"nvke-kubeadm-distro-0.91.1",
	"nvke-kubeadm-distro-0.92.1",
	"nvke-kubeadm-distro-0.93.1",
	"nvke-cni-calico-manifests-0.81.1",
	"nvke-cni-calico-images-0.81.1",
	"nvke-cni-calico-manifests-0.82.1",
	"nvke-cni-calico-images-0.82.1",
	"nvke-cni-ovn-charts-0.71.1",
	"nvke-cni-ovn-images-0.71.1",
	"nvke-cni-ovn-charts-0.72.1",
	"nvke-cni-ovn-images-0.72.1",
}

// someCatalog are the packages of Kubernetes 0.91.1 and 0.92.1, Calico 0.82.1
// and OVN-Kubernetes 0.71.1.
var someCatalog = []string{
	"nvke-kubeadm-distro-0.91.1",
	"nvke-kubeadm-distro-0.92.1",
	"nvke-cni-calico-manifests-0.82.1",
	"nvke-cni-calico-images-0.82.1",
	"nvke-cni-ovn-charts-0.71.1",
	"nvke-cni-ovn-images-0.71.1",
}

// fakeDeb is a deb a case lays out. dpkg-deb reports each non-empty field.
type fakeDeb struct{ Package, Version, Architecture string }

func (d fakeDeb) file() string { return d.Package + "_" + d.Version + "_" + d.Architecture + ".deb" }

func (d fakeDeb) fields() []byte {
	var b strings.Builder
	for _, f := range [][2]string{{"Package", d.Package}, {"Version", d.Version}, {"Architecture", d.Architecture}} {
		if f[1] != "" {
			fmt.Fprintf(&b, "%s: %s\n", f[0], f[1])
		}
	}
	return []byte(b.String())
}

// mainDebs are the debs outside the catalog.
func mainDebs(arch string) []fakeDeb {
	return []fakeDeb{{"nvke-agent", "9.9.1", arch}, {"spire-agent", "9.8.1", arch}}
}

// catalogDebs returns one deb of arch per package.
func catalogDebs(arch string, packages []string) []fakeDeb {
	debs := make([]fakeDeb, 0, len(packages))
	for _, p := range packages {
		debs = append(debs, fakeDeb{p, "1.0-test", arch})
	}
	return debs
}

// allDebs are the main debs and every catalog deb.
func allDebs(arch string) []fakeDeb {
	return slices.Concat(mainDebs(arch), catalogDebs(arch, allCatalog))
}

// fakes are the ways a case makes a dependency fail.
type fakes struct {
	addErr, publishErr, signErr, keyErr, signerErr error
	// noDpkgDeb makes dpkg-deb missing, and unreadable lays out a deb that
	// dpkg-deb cannot read. killed has a signal kill every dpkg-deb.
	noDpkgDeb, unreadable, killed bool
}

// publishFixture is one run's trees and fakes.
type publishFixture struct {
	debs, packagesDir, out string
	deps                   publish.Deps
	signer                 *aptrepotest.Signer
	// suite and engine are what NewEngine was given and returned.
	suite  aptrepo.Suite
	engine *aptrepotest.Engine
}

// newPublishFixture lays out debs and publishLocks in t.TempDir() trees,
// beside what publish must ignore, and fakes every dependency. --out is a
// path that does not exist yet in a t.TempDir() parent.
func newPublishFixture(t *testing.T, debs []fakeDeb, f fakes) *publishFixture {
	t.Helper()
	fx := &publishFixture{debs: t.TempDir(), packagesDir: t.TempDir(), out: filepath.Join(t.TempDir(), "repo")}
	fields := map[string][]byte{}
	for _, d := range debs {
		path := filepath.Join(fx.debs, d.file())
		require.NoError(t, os.WriteFile(path, []byte("not a real deb\n"), 0o644))
		fields[path] = d.fields()
	}
	unreadable := ""
	if f.unreadable {
		unreadable = filepath.Join(fx.debs, "unreadable.deb")
		require.NoError(t, os.WriteFile(unreadable, []byte("not a deb\n"), 0o644))
	}
	for kind, names := range publishLocks {
		for _, arch := range []string{"amd64", "arm64"} {
			dir := filepath.Join(fx.packagesDir, kind, "lock", arch)
			require.NoError(t, os.MkdirAll(dir, 0o755))
			for _, name := range names {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o644))
			}
		}
	}
	addDecoys(t, fx.debs)
	addDecoys(t, fx.packagesDir)

	fx.signer = &aptrepotest.Signer{Key: keyMarker, SignErr: f.signErr, KeyErr: f.keyErr}
	fx.deps = publish.Deps{
		Run: runner.Func(func(ctx context.Context, c runner.Cmd) ([]byte, error) {
			if c.Name != "dpkg-deb" || len(c.Args) != 5 || c.Args[0] != "--field" ||
				!slices.Equal(c.Args[2:], []string{"Package", "Version", "Architecture"}) {
				t.Errorf("unexpected program call: %s %q", c.Name, c.Args)
				return nil, errors.New("unexpected program call")
			}
			path := c.Args[1]
			out, laid := fields[path]
			switch {
			case !laid && path != unreadable:
				t.Errorf("dpkg-deb was asked for %s, which the case did not lay out", path)
				return nil, errors.New("unexpected deb")
			case ctx.Err() != nil:
				return nil, fmt.Errorf("running dpkg-deb: %w", ctx.Err())
			case f.noDpkgDeb:
				return nil, fmt.Errorf("running dpkg-deb: %w", &exec.Error{Name: "dpkg-deb", Err: exec.ErrNotFound})
			case f.killed:
				return runner.Exec{}.Run(ctx, runner.Cmd{Name: "sh", Args: []string{"-c", "kill -KILL $$"}})
			case path == unreadable:
				script := `echo "dpkg-deb: error: '$1' is not a Debian format archive" >&2; exit 2`
				return runner.Exec{}.Run(ctx, runner.Cmd{Name: "sh", Args: []string{"-c", script, "sh", path}})
			}
			return out, nil
		}),
		NewEngine: func(root string, suite aptrepo.Suite) (aptrepo.Engine, error) {
			fx.suite = suite
			fx.engine = aptrepotest.NewEngine(suite)
			fx.engine.AddErr, fx.engine.PublishErr = f.addErr, f.publishErr
			// Stand in for what a real engine leaves under root: a private
			// directory and file, whatever the umask.
			dir := filepath.Join(root, "dists", suite.Codename)
			require.NoError(t, os.MkdirAll(dir, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "Release"), []byte("Codename: "+suite.Codename+"\n"), 0o600))
			return fx.engine, nil
		},
		NewSigner: func(context.Context) (aptrepo.Signer, error) {
			if f.signerErr != nil {
				return nil, f.signerErr
			}
			return fx.signer, nil
		},
	}
	return fx
}

// addDecoys adds what publish ignores: a flat Packages index, a subdirectory
// holding a deb, and a symlink to that deb.
func addDecoys(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Packages"), []byte("Package: decoy\n"), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "nested"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "nested", "decoy_1.0_amd64.deb"), nil, 0o644))
	require.NoError(t, os.Symlink(filepath.Join("nested", "decoy_1.0_amd64.deb"), filepath.Join(dir, "linked_1.0_amd64.deb")))
}

// args returns the publish arguments for fx with every required flag, then
// extra.
func (fx *publishFixture) args(extra ...string) []string {
	return append([]string{
		"nvke-os", "publish",
		"--debs", fx.debs, "--out", fx.out, "--version", describeVersion, "--arch", "amd64", "--packages-dir", fx.packagesDir,
	}, extra...)
}

func (fx *publishFixture) run(ctx context.Context, args []string) (exit int, stdout, stderr string) {
	app := oscli.NewApp("nvke-os", "test", publishAppVersion, oscli.PublishCommandWith(fx.deps))
	var out, errOut bytes.Buffer
	exit = oscli.Run(ctx, app, args, &out, &errOut)
	return exit, out.String(), errOut.String()
}

// wantDebs returns what the engine and the result should hold for debs in
// dir, sorted by Package.
func wantDebs(dir string, debs ...fakeDeb) []aptrepo.Deb {
	want := make([]aptrepo.Deb, 0, len(debs))
	for _, d := range debs {
		want = append(want, aptrepo.Deb{Path: filepath.Join(dir, d.file()), Package: d.Package, Version: d.Version, Architecture: d.Architecture})
	}
	slices.SortFunc(want, func(a, b aptrepo.Deb) int { return cmp.Compare(a.Package, b.Package) })
	return want
}

// without returns args minus flag and its value.
func without(args []string, flag string) []string {
	i := slices.Index(args, flag)
	return slices.Delete(slices.Clone(args), i, i+2)
}

// setFlag returns args with flag's value replaced.
func setFlag(args []string, flag, value string) []string {
	args = slices.Clone(args)
	args[slices.Index(args, flag)+1] = value
	return args
}

// snapshot records every path under dir with its type, and a file's content
// or a symlink's target.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	got := map[string]string{}
	require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			got[rel] = "symlink " + target
			return err
		case d.IsDir():
			got[rel] = "dir"
		default:
			content, err := os.ReadFile(path)
			got[rel] = "file " + string(content)
			return err
		}
		return nil
	}))
	return got
}

func TestPublishHelpListsEveryFlag(t *testing.T) {
	fx := newPublishFixture(t, allDebs("amd64"), fakes{})

	exit, stdout, stderr := fx.run(context.Background(), []string{"nvke-os", "publish", "--help"})

	require.Equal(t, 0, exit, "stderr=%q", stderr)
	for _, flag := range []string{"--debs", "--out", "--version", "--arch", "--packages-dir", "--k8s-versions", "--calico-versions", "--without-calico", "--ovn-streams", "--lock", "--cache", "--format"} {
		require.Contains(t, stdout, flag)
	}
}

// Every usage failure is refused before any work, so nothing appears at
// --out even though the trees would publish.
func TestPublishUsage(t *testing.T) {
	type usageCase struct {
		name string
		args func(fx *publishFixture) []string
	}
	var tests []usageCase
	for _, flag := range []string{"--debs", "--out", "--version", "--arch", "--packages-dir"} {
		tests = append(tests,
			usageCase{"missing " + flag, func(fx *publishFixture) []string { return without(fx.args(), flag) }},
			usageCase{"empty " + flag, func(fx *publishFixture) []string { return setFlag(fx.args(), flag, "") }},
		)
	}
	for _, version := range []string{".1.2.3", "v1/2", "v1 2", "v1_2"} {
		tests = append(tests, usageCase{"bad --version " + version, func(fx *publishFixture) []string { return setFlag(fx.args(), "--version", version) }})
	}
	tests = append(tests,
		usageCase{"bad --arch", func(fx *publishFixture) []string { return setFlag(fx.args(), "--arch", "x86_64") }},
		usageCase{"bad --format", func(fx *publishFixture) []string { return fx.args("--format", "yaml") }},
		usageCase{"a stray argument", func(fx *publishFixture) []string { return fx.args("extra") }},
		usageCase{"conflicting Calico flags", func(fx *publishFixture) []string { return fx.args("--without-calico", "--calico-versions", "0.81.1") }},
		usageCase{"--cache without --lock", func(fx *publishFixture) []string { return fx.args("--cache", fx.out+"-cache") }},
	)

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fx := newPublishFixture(t, allDebs("amd64"), fakes{})

			exit, stdout, stderr := fx.run(context.Background(), tc.args(fx))

			require.Equal(t, 2, exit, "stdout=%q stderr=%q", stdout, stderr)
			require.Contains(t, stderr, "NVKE-OS-E-USAGE")
			require.Empty(t, stdout)
			_, err := os.Lstat(fx.out)
			require.ErrorIs(t, err, fs.ErrNotExist)
		})
	}
}

func TestPublishSucceeds(t *testing.T) {
	tests := []struct {
		name, version, arch string
		extra               []string
		debs                []fakeDeb
		// wantMain and wantKubernetes are the debs of each component.
		wantMain, wantKubernetes []fakeDeb
	}{
		{
			name:           "absent lists select every lock",
			version:        describeVersion,
			arch:           "amd64",
			debs:           allDebs("amd64"),
			wantMain:       slices.Concat(mainDebs("amd64"), catalogDebs("amd64", []string{"nvke-cni-calico-manifests-0.81.1", "nvke-cni-calico-manifests-0.82.1"})),
			wantKubernetes: catalogDebs("amd64", allCatalog),
		},
		{
			name:           "lists select exactly their streams",
			version:        describeVersion,
			arch:           "amd64",
			extra:          []string{"--k8s-versions", "v0.91.1,, 0.92.1", "--calico-versions", "0.82.1", "--ovn-streams", " 0.71.1 "},
			debs:           slices.Concat(mainDebs("amd64"), catalogDebs("amd64", someCatalog)),
			wantMain:       slices.Concat(mainDebs("amd64"), catalogDebs("amd64", []string{"nvke-cni-calico-manifests-0.82.1"})),
			wantKubernetes: catalogDebs("amd64", someCatalog),
		},
		{
			name:           "a bare commit version for arm64",
			version:        "abcdef0",
			arch:           "arm64",
			debs:           allDebs("arm64"),
			wantMain:       slices.Concat(mainDebs("arm64"), catalogDebs("arm64", []string{"nvke-cni-calico-manifests-0.81.1", "nvke-cni-calico-manifests-0.82.1"})),
			wantKubernetes: catalogDebs("arm64", allCatalog),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fx := newPublishFixture(t, tc.debs, fakes{})
			args := setFlag(setFlag(fx.args(tc.extra...), "--version", tc.version), "--arch", tc.arch)

			exit, stdout, stderr := fx.run(context.Background(), args)

			require.Equal(t, 0, exit, "stdout=%q stderr=%q", stdout, stderr)
			keyring := filepath.Join(fx.out, "nvke-archive-keyring.gpg")
			// The command's --version reaches the command: the app's version
			// flag would have printed publishAppVersion instead.
			require.Equal(t, fmt.Sprintf("suite: nvke-%s\nout: %s\nkeyring: %s\nmain: %d packages\nkubernetes: %d packages\n",
				tc.version, fx.out, keyring, len(tc.wantMain), len(tc.wantKubernetes)), stdout)
			require.NotContains(t, stdout, publishAppVersion)
			require.NotContains(t, stdout, "level=", "logs go to stderr only")

			wantSuite := aptrepo.Suite{Codename: "nvke-" + tc.version, Architectures: []string{tc.arch}, Components: []string{"main", "kubernetes"}}
			require.Equal(t, wantSuite, fx.suite)
			require.Equal(t, wantSuite, fx.engine.Suite)
			require.Equal(t, map[string][]aptrepo.Deb{
				"main":       wantDebs(fx.debs, tc.wantMain...),
				"kubernetes": wantDebs(fx.debs, tc.wantKubernetes...),
			}, fx.engine.Added)
			require.True(t, fx.engine.Published)

			key, err := os.ReadFile(keyring)
			require.NoError(t, err)
			require.Equal(t, keyMarker, key)
			require.NoError(t, filepath.WalkDir(fx.out, func(path string, d fs.DirEntry, err error) error {
				require.NoError(t, err)
				info, err := d.Info()
				require.NoError(t, err)
				want := fs.FileMode(0o644)
				if d.IsDir() {
					want = fs.ModeDir | 0o755
				}
				require.Equal(t, want, info.Mode(), path)
				return nil
			}))
			entries, err := os.ReadDir(filepath.Dir(fx.out))
			require.NoError(t, err)
			require.Len(t, entries, 1, "Out's parent holds Out and no staging directory")
			require.Equal(t, filepath.Base(fx.out), entries[0].Name())
		})
	}
}

func TestPublishJSON(t *testing.T) {
	fx := newPublishFixture(t, allDebs("amd64"), fakes{})

	exit, stdout, stderr := fx.run(context.Background(), fx.args("--format", "json"))

	require.Equal(t, 0, exit, "stderr=%q", stderr)
	require.NotContains(t, stdout, "null")
	type deb struct {
		Package      string `json:"package"`
		Version      string `json:"version"`
		Architecture string `json:"architecture"`
	}
	var result struct {
		SchemaVersion string `json:"schemaVersion"`
		Suite         string `json:"suite"`
		Out           string `json:"out"`
		Keyring       string `json:"keyring"`
		Components    struct {
			Main       []deb `json:"main"`
			Kubernetes []deb `json:"kubernetes"`
		} `json:"components"`
	}
	dec := json.NewDecoder(strings.NewReader(stdout))
	dec.DisallowUnknownFields()
	require.NoError(t, dec.Decode(&result))
	require.False(t, dec.More(), "stdout must hold exactly one JSON object")
	require.Equal(t, oscli.PublishResultSchema, result.SchemaVersion)
	require.Equal(t, "nvke-"+describeVersion, result.Suite)
	require.Equal(t, fx.out, result.Out)
	require.Equal(t, filepath.Join(fx.out, "nvke-archive-keyring.gpg"), result.Keyring)
	require.Equal(t, []deb{
		{"nvke-agent", "9.9.1", "amd64"},
		{"nvke-cni-calico-manifests-0.81.1", "1.0-test", "amd64"},
		{"nvke-cni-calico-manifests-0.82.1", "1.0-test", "amd64"},
		{"spire-agent", "9.8.1", "amd64"},
	}, result.Components.Main)
	require.Equal(t, []deb{
		{"nvke-cni-calico-images-0.81.1", "1.0-test", "amd64"},
		{"nvke-cni-calico-images-0.82.1", "1.0-test", "amd64"},
		{"nvke-cni-calico-manifests-0.81.1", "1.0-test", "amd64"},
		{"nvke-cni-calico-manifests-0.82.1", "1.0-test", "amd64"},
		{"nvke-cni-ovn-charts-0.71.1", "1.0-test", "amd64"},
		{"nvke-cni-ovn-charts-0.72.1", "1.0-test", "amd64"},
		{"nvke-cni-ovn-images-0.71.1", "1.0-test", "amd64"},
		{"nvke-cni-ovn-images-0.72.1", "1.0-test", "amd64"},
		{"nvke-kubeadm-distro-0.91.1", "1.0-test", "amd64"},
		{"nvke-kubeadm-distro-0.92.1", "1.0-test", "amd64"},
		{"nvke-kubeadm-distro-0.93.1", "1.0-test", "amd64"},
	}, result.Components.Kubernetes)
}

// One case per error class. Each leaves stdout empty, nothing new at --out
// and the fixture's parent of Out as it was, plus what the case made appear
// there during the run.
func TestPublishErrors(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	notInput := errors.New("the engine's host failed")
	all := allDebs("amd64")
	tests := []struct {
		name  string
		ctx   context.Context
		debs  []fakeDeb
		fakes fakes
		// setup changes the trees before the run.
		setup func(t *testing.T, fx *publishFixture)
		// appears is what the case makes appear in the fixture's parent of
		// Out during the run, by path under it, as snapshot records it.
		appears    map[string]string
		wantExit   int
		wantCode   string
		wantStderr string
	}{
		{
			name:     "a duplicate Package",
			debs:     append(slices.Clone(all), fakeDeb{"nvke-agent", "9.9.2", "amd64"}),
			wantExit: 11, wantCode: "NVKE-OS-E-INPUT", wantStderr: "both hold package nvke-agent",
		},
		{
			name:     "a wrong Architecture",
			debs:     slices.Concat([]fakeDeb{{"nvke-agent", "9.9.1", "amd64"}, {"spire-agent", "9.8.1", "arm64"}}, catalogDebs("amd64", allCatalog)),
			wantExit: 11, wantCode: "NVKE-OS-E-INPUT", wantStderr: "architecture arm64",
		},
		{
			name:     "an unknown component",
			debs:     all,
			fakes:    fakes{addErr: fmt.Errorf("%w: component extra is not one of [main kubernetes]", aptrepo.ErrInvalidInput)},
			wantExit: 11, wantCode: "NVKE-OS-E-INPUT",
		},
		{
			name:     "a deb the engine refuses",
			debs:     all,
			fakes:    fakes{addErr: fmt.Errorf("%w: reprepro refused a deb: exit status 255", aptrepo.ErrInvalidInput)},
			wantExit: 11, wantCode: "NVKE-OS-E-INPUT",
		},
		{
			name:     "a missing dpkg-deb",
			debs:     all,
			fakes:    fakes{noDpkgDeb: true},
			wantExit: 11, wantCode: "NVKE-OS-E-INPUT", wantStderr: "needs dpkg-deb",
		},
		{
			name:     "a missing gpg",
			debs:     all,
			fakes:    fakes{signerErr: fmt.Errorf("generating the signing key: running gpg: %w", &exec.Error{Name: "gpg", Err: exec.ErrNotFound})},
			wantExit: 11, wantCode: "NVKE-OS-E-INPUT", wantStderr: "needs gpg",
		},
		{
			name:     "a deb dpkg-deb cannot read",
			debs:     all,
			fakes:    fakes{unreadable: true},
			wantExit: 11, wantCode: "NVKE-OS-E-INPUT", wantStderr: "unreadable.deb",
		},
		{
			name:     "a deb with no Architecture field",
			debs:     append(slices.Clone(all), fakeDeb{"no-arch", "1.0", ""}),
			wantExit: 11, wantCode: "NVKE-OS-E-INPUT", wantStderr: "has no Architecture field",
		},
		{
			name:     "a catalog error",
			debs:     slices.DeleteFunc(slices.Clone(all), func(d fakeDeb) bool { return d.Package == "nvke-cni-ovn-images-0.72.1" }),
			wantExit: 11, wantCode: "NVKE-OS-E-INPUT", wantStderr: "no deb for a locked package",
		},
		{
			name:     "an empty --debs",
			wantExit: 11, wantCode: "NVKE-OS-E-INPUT", wantStderr: "holds no .deb file",
		},
		{
			name:     "a missing --debs",
			debs:     all,
			setup:    func(_ *testing.T, fx *publishFixture) { fx.debs = filepath.Join(fx.debs, "missing") },
			wantExit: 11, wantCode: "NVKE-OS-E-INPUT",
		},
		{
			name: "an existing --out",
			debs: all,
			setup: func(t *testing.T, fx *publishFixture) {
				require.NoError(t, os.Mkdir(fx.out, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(fx.out, "keep"), []byte("untouched\n"), 0o644))
			},
			wantExit: 11, wantCode: "NVKE-OS-E-INPUT", wantStderr: "already exists",
		},
		{
			name:     "an existing --out that is a dangling symlink",
			debs:     all,
			setup:    func(t *testing.T, fx *publishFixture) { require.NoError(t, os.Symlink("nowhere", fx.out)) },
			wantExit: 11, wantCode: "NVKE-OS-E-INPUT", wantStderr: "already exists",
		},
		{
			// publish refuses an --out made after its first check as it
			// refuses one there from the start, and leaves it untouched.
			name: "an --out that appears during the run",
			debs: all,
			setup: func(t *testing.T, fx *publishFixture) {
				newEngine := fx.deps.NewEngine
				fx.deps.NewEngine = func(root string, suite aptrepo.Suite) (aptrepo.Engine, error) {
					require.NoError(t, os.Mkdir(fx.out, 0o755))
					return newEngine(root, suite)
				}
			},
			appears:  map[string]string{"repo": "dir"},
			wantExit: 11, wantCode: "NVKE-OS-E-INPUT", wantStderr: "already exists",
		},
		{
			name:     "a missing parent of --out",
			debs:     all,
			setup:    func(_ *testing.T, fx *publishFixture) { fx.out = filepath.Join(fx.out, "repo") },
			wantExit: 11, wantCode: "NVKE-OS-E-INPUT", wantStderr: "checking the parent of",
		},
		{
			name: "a parent of --out that is a file",
			debs: all,
			setup: func(t *testing.T, fx *publishFixture) {
				require.NoError(t, os.WriteFile(fx.out, []byte("a file\n"), 0o644))
				fx.out = filepath.Join(fx.out, "repo")
			},
			wantExit: 11, wantCode: "NVKE-OS-E-INPUT", wantStderr: "is not a directory",
		},
		{
			name: "a parent of --out that cannot be searched",
			debs: all,
			setup: func(t *testing.T, fx *publishFixture) {
				if os.Geteuid() == 0 {
					t.Skip("root searches a directory whatever its mode")
				}
				parent := fx.out
				require.NoError(t, os.Mkdir(parent, 0o755))
				require.NoError(t, os.Chmod(parent, 0o600))
				t.Cleanup(func() { require.NoError(t, os.Chmod(parent, 0o755)) })
				fx.out = filepath.Join(parent, "repo")
			},
			wantExit: 11, wantCode: "NVKE-OS-E-INPUT", wantStderr: "permission denied",
		},
		{name: "dpkg-deb killed by a signal", debs: all, fakes: fakes{killed: true}, wantExit: 40, wantCode: "NVKE-OS-E-REPOSITORY"},
		{name: "the engine fails to add", debs: all, fakes: fakes{addErr: notInput}, wantExit: 40, wantCode: "NVKE-OS-E-REPOSITORY"},
		{name: "the engine fails to publish", debs: all, fakes: fakes{publishErr: notInput}, wantExit: 40, wantCode: "NVKE-OS-E-REPOSITORY"},
		{name: "the signer fails to sign", debs: all, fakes: fakes{signErr: notInput}, wantExit: 40, wantCode: "NVKE-OS-E-REPOSITORY"},
		{name: "the signer fails to export its key", debs: all, fakes: fakes{keyErr: notInput}, wantExit: 40, wantCode: "NVKE-OS-E-REPOSITORY"},
		{name: "a cancelled context", ctx: cancelled, debs: all, wantExit: 31, wantCode: "NVKE-OS-E-TIMEOUT"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fx := newPublishFixture(t, tc.debs, tc.fakes)
			// The fixture's parent of Out, which a case may move Out below.
			parent := filepath.Dir(fx.out)
			if tc.setup != nil {
				tc.setup(t, fx)
			}
			_, outErr := os.Lstat(fx.out)
			before := snapshot(t, parent)
			ctx := tc.ctx
			if ctx == nil {
				ctx = context.Background()
			}

			exit, stdout, stderr := fx.run(ctx, fx.args())

			require.Equal(t, tc.wantExit, exit, "stdout=%q stderr=%q", stdout, stderr)
			require.Contains(t, stderr, tc.wantCode)
			require.Contains(t, stderr, tc.wantStderr)
			require.Empty(t, stdout)
			want := before
			maps.Copy(want, tc.appears)
			require.Equal(t, want, snapshot(t, parent), "Out's parent must hold what it held before, and what appeared during the run")
			if errors.Is(outErr, fs.ErrNotExist) && tc.appears == nil {
				_, err := os.Lstat(fx.out)
				require.ErrorIs(t, err, fs.ErrNotExist)
			}
		})
	}
}

// staleLockYAML is lockYAML with spire-agent, which our debs hold, locked from
// Ubuntu; it fails if lockYAML no longer has the entry it replaces.
func staleLockYAML(t *testing.T, archive, sum string) string {
	t.Helper()
	lock := lockYAML(archive, sum)
	ours := "{name: spire-agent, arch: amd64, origin: lock/spire-agent}"
	require.Contains(t, lock, ours)
	return strings.Replace(lock, ours,
		`{name: spire-agent, arch: amd64, version: "1", origin: ubuntu, size: 1, sha256: "`+sum+`", filename: pool/spire-agent.deb}`, 1)
}

// lockYAML is a lock that lists the fixture's amd64 main debs and one Ubuntu
// package, bash, served from archive with the given sha256.
func lockYAML(archive, sum string) string {
	return `apiVersion: nvke.dev/v1
kind: Lock
inputs:
  ubuntu: {archive: "` + archive + `", snapshot: "20260101T000000Z"}
packages:
  amd64:
    - {name: bash, arch: amd64, version: "1", origin: ubuntu, size: 4, sha256: "` + sum + `", filename: pool/bash.deb}
    - {name: nvke-agent, arch: amd64, origin: local/nvke}
    - {name: nvke-cni-calico-manifests-0.81.1, arch: amd64, origin: lock/cni-calico}
    - {name: nvke-cni-calico-manifests-0.82.1, arch: amd64, origin: lock/cni-calico}
    - {name: spire-agent, arch: amd64, origin: lock/spire-agent}
`
}

// --lock fetches the locked Ubuntu debs into main, and each way it fails has
// its own exit status.
func TestPublishLock(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/20260101T000000Z/pool/bash.deb" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("bash"))
	}))
	t.Cleanup(srv.Close)
	sum := sha256.Sum256([]byte("bash"))
	good := hex.EncodeToString(sum[:])

	tests := []struct {
		name     string
		lock     string
		wantExit int
		wantCode string
	}{
		{name: "the locked set", lock: lockYAML(srv.URL, good)},
		{name: "a checksum mismatch", lock: lockYAML(srv.URL, strings.Repeat("0", 64)), wantExit: 47, wantCode: "NVKE-OS-E-CHECKSUM"},
		{name: "a stale lock", lock: staleLockYAML(t, srv.URL, good), wantExit: 41, wantCode: "NVKE-OS-E-LOCK-STALE"},
		{name: "a missing lock", wantExit: 48, wantCode: "NVKE-OS-E-INPUT-MISSING"},
		{name: "a lock of another kind", lock: "apiVersion: nvke.dev/v1\nkind: Release\n", wantExit: 44, wantCode: "NVKE-OS-E-LOCK-SCHEMA"},
		{name: "an Ubuntu entry without a sha256", lock: lockYAML(srv.URL, ""), wantExit: 44, wantCode: "NVKE-OS-E-LOCK-SCHEMA"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fx := newPublishFixture(t, allDebs("amd64"), fakes{})
			fx.deps.RetryWait = time.Millisecond
			lock := filepath.Join(t.TempDir(), "26.04.lock.yaml")
			if tc.lock != "" {
				require.NoError(t, os.WriteFile(lock, []byte(tc.lock), 0o644))
			}

			exit, stdout, stderr := fx.run(context.Background(), fx.args("--lock", lock, "--format", "json"))

			require.Equal(t, tc.wantExit, exit, "stderr=%q", stderr)
			if tc.wantExit != 0 {
				require.Contains(t, stderr, tc.wantCode)
				_, err := os.Lstat(fx.out)
				require.ErrorIs(t, err, fs.ErrNotExist)
				return
			}
			var got struct {
				Components struct{ Main []struct{ Package string } } `json:"components"`
			}
			require.NoError(t, json.Unmarshal([]byte(stdout), &got))
			var main []string
			for _, d := range got.Components.Main {
				main = append(main, d.Package)
			}
			require.Equal(t, []string{"bash", "nvke-agent", "nvke-cni-calico-manifests-0.81.1", "nvke-cni-calico-manifests-0.82.1", "spire-agent"}, main)
		})
	}
}

func TestPublishWithoutCalico(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		for _, locked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/locked=%t", arch, locked), func(t *testing.T) {
				pkgs := slices.DeleteFunc(slices.Clone(allCatalog), func(p string) bool { return strings.HasPrefix(p, "nvke-cni-calico-") })
				fx := newPublishFixture(t, slices.Concat(mainDebs(arch), catalogDebs(arch, pkgs)), fakes{})
				require.NoError(t, os.RemoveAll(filepath.Join(fx.packagesDir, "cni-calico")))
				args := fx.args("--without-calico")
				if locked {
					lock := filepath.Join(t.TempDir(), "lock.yaml")
					content := fmt.Sprintf("apiVersion: nvke.dev/v1\nkind: Lock\ninputs:\n  ubuntu: {archive: https://example.invalid, snapshot: '20260101T000000Z'}\npackages:\n  %s:\n    - {name: nvke-agent, arch: %s, origin: local/nvke}\n    - {name: spire-agent, arch: %s, origin: local/nvke}\n", arch, arch, arch)
					require.NoError(t, os.WriteFile(lock, []byte(content), 0o644))
					args = append(args, "--lock", lock)
				}
				exit, stdout, stderr := fx.run(context.Background(), setFlag(args, "--arch", arch))
				require.Equal(t, 0, exit, "stdout=%q stderr=%q", stdout, stderr)
				require.Equal(t, wantDebs(fx.debs, catalogDebs(arch, pkgs)...), fx.engine.Added["kubernetes"])
				require.Equal(t, wantDebs(fx.debs, mainDebs(arch)...), fx.engine.Added["main"])
			})
		}
	}
}

func TestPublishWithoutCalicoRejectsLockedCalico(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		for _, component := range []string{"", ", component: kubernetes"} {
			t.Run(arch+component, func(t *testing.T) {
				fx := newPublishFixture(t, allDebs(arch), fakes{})
				lock := filepath.Join(t.TempDir(), "lock.yaml")
				content := fmt.Sprintf("apiVersion: nvke.dev/v1\nkind: Lock\ninputs:\n  ubuntu: {archive: https://example.invalid, snapshot: '20260101T000000Z'}\npackages:\n  %s:\n    - {name: nvke-cni-calico-manifests-0.81.1, arch: %s, origin: lock/cni-calico%s}\n", arch, arch, component)
				require.NoError(t, os.WriteFile(lock, []byte(content), 0o644))
				exit, stdout, stderr := fx.run(context.Background(), setFlag(fx.args("--without-calico", "--lock", lock), "--arch", arch))
				require.Equal(t, 11, exit, "stdout=%q stderr=%q", stdout, stderr)
				require.Contains(t, stderr, "NVKE-OS-E-INPUT")
				require.Contains(t, stderr, "Calico excluded but lock contains nvke-cni-calico-manifests-0.81.1")
				require.Nil(t, fx.engine)
				_, err := os.Lstat(fx.out)
				require.ErrorIs(t, err, fs.ErrNotExist)
			})
		}
	}
}

func TestPublishWithoutCalicoRejectsDeb(t *testing.T) {
	fx := newPublishFixture(t, allDebs("amd64"), fakes{})
	exit, stdout, stderr := fx.run(context.Background(), fx.args("--without-calico"))
	require.Equal(t, 11, exit, "stdout=%q stderr=%q", stdout, stderr)
	require.Contains(t, stderr, "NVKE-OS-E-INPUT")
	require.Nil(t, fx.engine)
}
