// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package catalog_test

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/catalog"
)

var sentinels = []error{catalog.ErrNoLock, catalog.ErrMissingDeb, catalog.ErrAmbiguous, catalog.ErrArchitecture, catalog.ErrUnlocked}

// standardLocks is a made-up lock tree: two streams of each kind, beside a file
// and a directory that are not locks.
var standardLocks = map[string][]string{
	"kubeadm-distro": {"v0.91.1.lock", "v0.92.1.lock", "README.md", "v0.99.1.lock/"},
	"cni-calico":     {"v0.81.1.lock", "v0.82.1.lock"},
	"cni-ovn":        {"0.71.1.lock", "0.72.1.lock"},
}

// standardPackages are the packages standardLocks stands for.
var standardPackages = []string{
	"nvke-kubeadm-distro-0.91.1",
	"nvke-kubeadm-distro-0.92.1",
	"nvke-cni-calico-manifests-0.81.1",
	"nvke-cni-calico-images-0.81.1",
	"nvke-cni-calico-manifests-0.82.1",
	"nvke-cni-calico-images-0.82.1",
	"nvke-cni-ovn-charts-0.71.1",
	"nvke-cni-ovn-images-0.71.1",
	"nvke-cni-ovn-charts-0.72.1",
	"nvke-cni-ovn-images-0.72.1",
}

// writeTree writes locks, keyed by kind, under <root>/<kind>/lock/amd64 and
// returns root. A name ending in / is a directory; a nil list leaves the
// kind's lock directory out, and an empty one leaves it empty.
func writeTree(t *testing.T, locks map[string][]string) string {
	t.Helper()
	root := t.TempDir()
	for kind, names := range locks {
		if names == nil {
			continue
		}
		dir := filepath.Join(root, kind, "lock", "amd64")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		for _, name := range names {
			if strings.HasSuffix(name, "/") {
				require.NoError(t, os.Mkdir(filepath.Join(dir, name), 0o755))
				continue
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o644))
		}
	}
	return root
}

// with returns standardLocks with kind's lock list replaced by names.
func with(kind string, names []string) map[string][]string {
	locks := maps.Clone(standardLocks)
	locks[kind] = names
	return locks
}

// debsFor returns one deb of arch per package, at <base>/<package>.deb, which
// does not exist.
func debsFor(base, arch string, packages []string) []catalog.Deb {
	debs := make([]catalog.Deb, 0, len(packages))
	for _, p := range packages {
		debs = append(debs, catalog.Deb{Path: filepath.Join(base, p+".deb"), Package: p, Architecture: arch})
	}
	return debs
}

// without returns debs minus those whose Package is one of packages.
func without(debs []catalog.Deb, packages ...string) []catalog.Deb {
	return slices.DeleteFunc(slices.Clone(debs), func(d catalog.Deb) bool { return slices.Contains(packages, d.Package) })
}

// entriesFor returns the entries debs should become, sorted by Path.
func entriesFor(debs []catalog.Deb) []catalog.Entry {
	entries := make([]catalog.Entry, 0, len(debs))
	for _, d := range debs {
		entries = append(entries, catalog.Entry{Path: d.Path, Component: "kubernetes"})
	}
	slices.SortFunc(entries, func(a, b catalog.Entry) int { return cmp.Compare(a.Path, b.Path) })
	return entries
}

// requireOnly asserts that err wraps want and none of the other sentinels.
func requireOnly(t *testing.T, err, want error) {
	t.Helper()
	require.ErrorIs(t, err, want)
	for _, s := range sentinels {
		if !errors.Is(s, want) {
			assert.NotErrorIs(t, err, s)
		}
	}
}

func TestCollectSelects(t *testing.T) {
	root := writeTree(t, standardLocks)
	base := filepath.Join(root, "debs")
	good := debsFor(base, "amd64", standardPackages)
	reversed := slices.Clone(good)
	slices.Reverse(reversed)
	others := []catalog.Deb{
		{Path: filepath.Join(base, "nvke-agent.deb"), Package: "nvke-agent", Architecture: "amd64"},
		{Path: filepath.Join(base, "spire-agent.deb"), Package: "spire-agent", Architecture: "arm64"},
	}
	// Debs staged under arbitrary names, one of them named after a different package.
	staged := slices.Clone(good)
	for i := range staged {
		staged[i].Path = filepath.Join(base, fmt.Sprintf("staged-%02d.deb", len(staged)-i))
	}
	staged[0].Path = filepath.Join(base, "nvke-kubeadm-distro-0.92.1_0.92.1-1_amd64.deb")

	tests := []struct {
		name    string
		streams catalog.Streams
		debs    []catalog.Deb
		want    []catalog.Entry
	}{
		{
			name: "nil lists select every lock",
			debs: append(slices.Clone(others), reversed...),
			want: entriesFor(good),
		},
		{
			name:    "empty lists select every lock",
			streams: catalog.Streams{Kubernetes: []string{}, Calico: []string{}, OVN: []string{}},
			debs:    append(slices.Clone(reversed), others...),
			want:    entriesFor(good),
		},
		{
			name: "Kubernetes and Calico entries with a leading v",
			streams: catalog.Streams{
				Kubernetes: []string{"v0.91.1", "v0.92.1"}, Calico: []string{"v0.81.1", "v0.82.1"}, OVN: []string{"0.71.1", "0.72.1"},
			},
			debs: good,
			want: entriesFor(good),
		},
		{
			name: "Kubernetes and Calico entries without a leading v",
			streams: catalog.Streams{
				Kubernetes: []string{"0.91.1", "0.92.1"}, Calico: []string{"0.81.1", "0.82.1"}, OVN: []string{"0.71.1", "0.72.1"},
			},
			debs: good,
			want: entriesFor(good),
		},
		{
			name: "duplicate entries collapse",
			streams: catalog.Streams{
				Kubernetes: []string{"0.91.1", "v0.91.1", "0.92.1"},
				Calico:     []string{"v0.81.1", "0.82.1", "0.82.1"},
				OVN:        []string{"0.71.1", "0.72.1", "0.71.1"},
			},
			debs: good,
			want: entriesFor(good),
		},
		{
			name: "debs staged under arbitrary names are selected by Package",
			debs: staged,
			want: entriesFor(staged),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := catalog.Collect(root, "amd64", tt.streams, tt.debs)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCollectUsesOVNStreamsRaw(t *testing.T) {
	root := writeTree(t, with("cni-ovn", []string{"v0.73.1.lock"}))
	base := filepath.Join(root, "debs")
	nonOVN := debsFor(base, "amd64", standardPackages[:6])
	debs := append(slices.Clone(nonOVN), debsFor(base, "amd64", []string{"nvke-cni-ovn-charts-0.73.1", "nvke-cni-ovn-images-0.73.1"})...)

	tests := []struct {
		name    string
		ovn     []string
		debs    []catalog.Deb
		wantErr error
		names   []string
	}{
		{name: "every lock", debs: debs},
		{name: "entry v<s> selects v<s>.lock", ovn: []string{"v0.73.1"}, debs: debs},
		{name: "entry <s> has no lock", ovn: []string{"0.73.1"}, debs: nonOVN, wantErr: catalog.ErrNoLock, names: []string{`"0.73.1"`, "0.73.1.lock"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := catalog.Collect(root, "amd64", catalog.Streams{OVN: tt.ovn}, tt.debs)
			if tt.wantErr == nil {
				require.NoError(t, err)
				assert.Equal(t, entriesFor(tt.debs), got)
				return
			}
			requireOnly(t, err, tt.wantErr)
			assert.Nil(t, got)
			for _, name := range tt.names {
				assert.ErrorContains(t, err, name)
			}
		})
	}
}

func TestCollectReportsEachProblem(t *testing.T) {
	standard := writeTree(t, standardLocks)
	emptyCalico := writeTree(t, with("cni-calico", []string{}))
	noOVN := writeTree(t, with("cni-ovn", nil))
	base := filepath.Join(t.TempDir(), "debs")
	good := debsFor(base, "amd64", standardPackages)
	duplicate := filepath.Join(base, "duplicate.deb")
	wrongArch := filepath.Join(base, "wrong-arch.deb")
	stray := filepath.Join(base, "stray.deb")

	tests := []struct {
		name    string
		root    string
		streams catalog.Streams
		debs    []catalog.Deb
		want    error
		also    error
		names   []string
		once    string
	}{
		{
			name:    "ErrNoLock: a listed stream without a lock, once for duplicate entries",
			root:    standard,
			streams: catalog.Streams{Kubernetes: []string{"0.91.1", "0.93.1", "v0.93.1"}},
			debs:    without(good, "nvke-kubeadm-distro-0.92.1"),
			want:    catalog.ErrNoLock,
			names:   []string{"kubeadm-distro", `"0.93.1"`, "v0.93.1.lock"},
			once:    "v0.93.1.lock",
		},
		{
			name:  "ErrNoLock only: an empty directory, beside that kind's debs",
			root:  emptyCalico,
			debs:  good,
			want:  catalog.ErrNoLock,
			names: []string{filepath.Join(emptyCalico, "cni-calico", "lock", "amd64")},
		},
		{
			name:    "ErrNoLock only: a listed stream in an empty directory, beside that kind's debs",
			root:    emptyCalico,
			streams: catalog.Streams{Calico: []string{"0.81.1"}},
			debs:    good,
			want:    catalog.ErrNoLock,
			names:   []string{"cni-calico", `"0.81.1"`, "v0.81.1.lock"},
		},
		{
			name:  "ErrNoLock only: a missing directory, beside that kind's debs",
			root:  noOVN,
			debs:  good,
			want:  catalog.ErrNoLock,
			also:  fs.ErrNotExist,
			names: []string{filepath.Join(noOVN, "cni-ovn", "lock", "amd64")},
		},
		{
			name:  "ErrMissingDeb",
			root:  standard,
			debs:  without(good, "nvke-cni-calico-images-0.81.1"),
			want:  catalog.ErrMissingDeb,
			names: []string{"nvke-cni-calico-images-0.81.1"},
		},
		{
			name:  "ErrAmbiguous",
			root:  standard,
			debs:  append(slices.Clone(good), catalog.Deb{Path: duplicate, Package: "nvke-kubeadm-distro-0.91.1", Architecture: "amd64"}),
			want:  catalog.ErrAmbiguous,
			names: []string{"nvke-kubeadm-distro-0.91.1", filepath.Join(base, "nvke-kubeadm-distro-0.91.1.deb"), duplicate},
		},
		{
			name:  "ErrArchitecture: another architecture",
			root:  standard,
			debs:  append(slices.Clone(good), catalog.Deb{Path: wrongArch, Package: "nvke-cni-ovn-charts-0.71.1", Architecture: "arm64"}),
			want:  catalog.ErrArchitecture,
			names: []string{wrongArch, `"arm64"`, `"amd64"`},
		},
		{
			name:  "ErrArchitecture: all",
			root:  standard,
			debs:  append(slices.Clone(good), catalog.Deb{Path: wrongArch, Package: "nvke-cni-calico-manifests-0.82.1", Architecture: "all"}),
			want:  catalog.ErrArchitecture,
			names: []string{wrongArch, `"all"`, `"amd64"`},
		},
		{
			name:  "ErrUnlocked: a stray kubeadm-distro deb",
			root:  standard,
			debs:  append(slices.Clone(good), catalog.Deb{Path: stray, Package: "nvke-kubeadm-distro-0.93.1", Architecture: "amd64"}),
			want:  catalog.ErrUnlocked,
			names: []string{"nvke-kubeadm-distro-0.93.1", stray},
		},
		{
			name:  "ErrUnlocked: a stray Calico deb",
			root:  standard,
			debs:  append(slices.Clone(good), catalog.Deb{Path: stray, Package: "nvke-cni-calico-images-0.83.1", Architecture: "arm64"}),
			want:  catalog.ErrUnlocked,
			names: []string{"nvke-cni-calico-images-0.83.1", stray},
		},
		{
			name:  "ErrUnlocked: a stray OVN deb",
			root:  standard,
			debs:  append(slices.Clone(good), catalog.Deb{Path: stray, Package: "nvke-cni-ovn-charts-0.73.1", Architecture: "all"}),
			want:  catalog.ErrUnlocked,
			names: []string{"nvke-cni-ovn-charts-0.73.1", stray},
		},
		{
			name:    "ErrUnlocked: a locked stream left out of an explicit list",
			root:    standard,
			streams: catalog.Streams{Kubernetes: []string{"0.91.1"}},
			debs:    good,
			want:    catalog.ErrUnlocked,
			names:   []string{"nvke-kubeadm-distro-0.92.1", filepath.Join(base, "nvke-kubeadm-distro-0.92.1.deb")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := catalog.Collect(tt.root, "amd64", tt.streams, tt.debs)
			requireOnly(t, err, tt.want)
			if tt.also != nil {
				assert.ErrorIs(t, err, tt.also)
			}
			if tt.once != "" {
				assert.Equal(t, 1, strings.Count(err.Error(), tt.once))
			}
			assert.Nil(t, got)
			for _, name := range tt.names {
				assert.ErrorContains(t, err, name)
			}
		})
	}
}

// A lock directory that fails takes only its own kind out of the stray-deb
// check: a stray deb of another kind is still reported.
func TestCollectChecksTheOtherKindsBesideAFailedLockDirectory(t *testing.T) {
	root := writeTree(t, with("cni-ovn", nil))
	base := filepath.Join(t.TempDir(), "debs")
	stray := filepath.Join(base, "stray.deb")
	debs := append(debsFor(base, "amd64", standardPackages), catalog.Deb{Path: stray, Package: "nvke-kubeadm-distro-0.93.1", Architecture: "amd64"})

	got, err := catalog.Collect(root, "amd64", catalog.Streams{}, debs)
	assert.Nil(t, got)
	require.ErrorIs(t, err, catalog.ErrNoLock)
	require.ErrorIs(t, err, catalog.ErrUnlocked)
	assert.ErrorContains(t, err, stray)
	assert.NotContains(t, err.Error(), "nvke-cni-ovn-")
}

func TestCollectReportsEveryProblemAtOnce(t *testing.T) {
	root := writeTree(t, standardLocks)
	base := filepath.Join(root, "debs")
	debs := append(without(debsFor(base, "amd64", standardPackages), "nvke-cni-calico-images-0.81.1"),
		catalog.Deb{Path: filepath.Join(base, "duplicate.deb"), Package: "nvke-cni-ovn-charts-0.71.1", Architecture: "amd64"},
		catalog.Deb{Path: filepath.Join(base, "wrong-arch.deb"), Package: "nvke-cni-ovn-images-0.72.1", Architecture: "arm64"},
		catalog.Deb{Path: filepath.Join(base, "stray.deb"), Package: "nvke-cni-calico-manifests-0.89.1", Architecture: "amd64"},
	)

	got, err := catalog.Collect(root, "amd64", catalog.Streams{Kubernetes: []string{"0.91.1", "0.92.1", "0.93.1"}}, debs)
	require.Error(t, err)
	assert.Nil(t, got)
	for _, s := range sentinels {
		assert.ErrorIs(t, err, s)
	}
}

func TestCollectRejectsArchitecture(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	debs := debsFor(filepath.Join(missing, "debs"), "amd64", standardPackages)

	for _, arch := range []string{"", "x86_64", "all"} {
		t.Run(fmt.Sprintf("%q", arch), func(t *testing.T) {
			got, err := catalog.Collect(missing, arch, catalog.Streams{}, debs)
			require.Error(t, err)
			assert.ErrorContains(t, err, fmt.Sprintf("%q", arch))
			for _, s := range sentinels {
				assert.NotErrorIs(t, err, s)
			}
			assert.Nil(t, got)
		})
	}
}

// makefileDefault returns the ?= default of variable in packagesDir/kind/Makefile.
func makefileDefault(t *testing.T, packagesDir, kind, variable string) []string {
	t.Helper()
	makefile := filepath.Join(packagesDir, kind, "Makefile")
	data, err := os.ReadFile(makefile)
	require.NoError(t, err)
	m := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(variable) + `[ \t]*\?=(.*)$`).FindSubmatch(data)
	require.NotNil(t, m, "%s sets no %s ?= default", makefile, variable)
	value, _, _ := strings.Cut(string(m[1]), "#")
	values := strings.Fields(value)
	require.NotEmpty(t, values, "%s sets %s to nothing", makefile, variable)
	return values
}

// realKinds are the lock directories under os-image/packages, the Makefile
// variable whose ?= default lists each one's streams, and the lock a stream
// selects, as Collect maps it.
var realKinds = []struct {
	dir, variable string
	lock          func(stream string) string
}{
	{"kubeadm-distro", "K8S_VERSIONS", vLock},
	{"cni-calico", "CALICO_VERSIONS", vLock},
	{"cni-ovn", "OVN_STREAMS", func(s string) string { return s + ".lock" }},
}

func vLock(v string) string { return "v" + strings.TrimPrefix(v, "v") + ".lock" }

// lockDrift compares each realKinds lock directory under packagesDir for arch
// with the default streams of its kind, keyed by directory. It returns one line
// per lock that no default stream selects and per default stream with no lock,
// each saying how to fix it.
func lockDrift(packagesDir, arch string, defaults map[string][]string) []string {
	var drift []string
	for _, k := range realKinds {
		rel := filepath.Join(k.dir, "lock", arch)
		listing, err := os.ReadDir(filepath.Join(packagesDir, rel))
		if err != nil {
			drift = append(drift, err.Error())
			continue
		}
		want := map[string]string{}
		for _, s := range defaults[k.dir] {
			want[k.lock(s)] = s
		}
		have := map[string]bool{}
		for _, e := range listing {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".lock") {
				continue
			}
			have[e.Name()] = true
			if _, ok := want[e.Name()]; !ok {
				drift = append(drift, fmt.Sprintf("%s: no stream in the %s default (%s) selects it. Delete it if a bump superseded it, or add its stream to that default in %s/Makefile.",
					filepath.Join(rel, e.Name()), k.variable, strings.Join(defaults[k.dir], " "), k.dir))
			}
		}
		for _, lock := range slices.Sorted(maps.Keys(want)) {
			if !have[lock] {
				drift = append(drift, fmt.Sprintf("%s: missing for the %s default stream %s. Run make lock for %s (see %s/README.md).",
					filepath.Join(rel, lock), k.variable, want[lock], arch, k.dir))
			}
		}
	}
	return drift
}

func TestLockDrift(t *testing.T) {
	defaults := map[string][]string{
		"kubeadm-distro": {"v0.91.1", "0.92.1"},
		"cni-calico":     {"v0.81.1", "v0.82.1"},
		"cni-ovn":        {"0.71.1", "0.72.1"},
	}
	defaultsWith := func(kind string, streams ...string) map[string][]string {
		d := maps.Clone(defaults)
		d[kind] = streams
		return d
	}

	tests := []struct {
		name     string
		locks    map[string][]string
		defaults map[string][]string
		want     []string
	}{
		{name: "locks match the defaults", locks: standardLocks, defaults: defaults},
		{
			name:     "a bump leaves the superseded lock behind",
			locks:    with("cni-calico", []string{"v0.81.1.lock", "v0.82.1.lock", "v0.83.1.lock"}),
			defaults: defaultsWith("cni-calico", "v0.82.1", "v0.83.1"),
			want: []string{
				"cni-calico/lock/amd64/v0.81.1.lock: no stream in the CALICO_VERSIONS default (v0.82.1 v0.83.1) selects it. Delete it if a bump superseded it",
			},
		},
		{
			name:     "a stream locked without its Makefile default",
			locks:    with("cni-ovn", []string{"0.71.1.lock", "0.72.1.lock", "0.73.1.lock"}),
			defaults: defaults,
			want: []string{
				"cni-ovn/lock/amd64/0.73.1.lock: no stream in the OVN_STREAMS default (0.71.1 0.72.1) selects it. Delete it if a bump superseded it, or add its stream to that default in cni-ovn/Makefile.",
			},
		},
		{
			name:     "a default stream with no lock for the architecture",
			locks:    standardLocks,
			defaults: defaultsWith("kubeadm-distro", "v0.91.1", "0.92.1", "0.93.1"),
			want:     []string{"kubeadm-distro/lock/amd64/v0.93.1.lock: missing for the K8S_VERSIONS default stream 0.93.1. Run make lock for amd64"},
		},
		{
			name:     "a missing lock directory",
			locks:    with("cni-ovn", nil),
			defaults: defaults,
			want:     []string{filepath.Join("cni-ovn", "lock", "amd64")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			drift := lockDrift(writeTree(t, tt.locks), "amd64", tt.defaults)
			require.Len(t, drift, len(tt.want), strings.Join(drift, "\n"))
			for i, want := range tt.want {
				assert.Contains(t, drift[i], want)
			}
		})
	}
}

func TestCollectRealTree(t *testing.T) {
	packagesDir := filepath.Join("..", "..", "packages")
	streams := map[string][]string{}
	for _, k := range realKinds {
		streams[k.dir] = makefileDefault(t, packagesDir, k.dir, k.variable)
	}
	// Collect with no streams selects every lock, but make debs builds only the
	// default streams: a lock a bump left behind would fail as ErrMissingDeb.
	var drift []string
	for _, arch := range []string{"amd64", "arm64"} {
		drift = append(drift, lockDrift(packagesDir, arch, streams)...)
	}
	if len(drift) > 0 {
		t.Fatalf("each lock directory under os-image/packages must hold exactly the locks of its Makefile default streams:\n%s", strings.Join(drift, "\n"))
	}
	k8s, calico, ovn := streams["kubeadm-distro"], streams["cni-calico"], streams["cni-ovn"]
	var packages []string
	for _, v := range k8s {
		packages = append(packages, "nvke-kubeadm-distro-"+strings.TrimPrefix(v, "v"))
	}
	for _, v := range calico {
		x := strings.TrimPrefix(v, "v")
		packages = append(packages, "nvke-cni-calico-manifests-"+x, "nvke-cni-calico-images-"+x)
	}
	for _, s := range ovn {
		x := strings.TrimPrefix(s, "v")
		packages = append(packages, "nvke-cni-ovn-charts-"+x, "nvke-cni-ovn-images-"+x)
	}
	base := filepath.Join(t.TempDir(), "debs")
	defaults := catalog.Streams{Kubernetes: k8s, Calico: calico, OVN: ovn}

	tests := []struct {
		name    string
		arch    string
		streams catalog.Streams
	}{
		{name: "amd64 every lock", arch: "amd64"},
		{name: "amd64 Makefile defaults", arch: "amd64", streams: defaults},
		{name: "arm64 every lock", arch: "arm64"},
		{name: "arm64 Makefile defaults", arch: "arm64", streams: defaults},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			debs := debsFor(base, tt.arch, packages)
			got, err := catalog.Collect(packagesDir, tt.arch, tt.streams, debs)
			require.NoError(t, err)
			assert.Equal(t, entriesFor(debs), got)

			for i, dropped := range debs {
				got, err := catalog.Collect(packagesDir, tt.arch, tt.streams, slices.Delete(slices.Clone(debs), i, i+1))
				requireOnly(t, err, catalog.ErrMissingDeb)
				assert.ErrorContains(t, err, dropped.Package)
				assert.Nil(t, got)
			}
		})
	}
}

func TestCollectWithoutCalico(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		for _, retained := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/retained=%t", arch, retained), func(t *testing.T) {
				root := writeTree(t, standardLocks)
				if !retained {
					require.NoError(t, os.RemoveAll(filepath.Join(root, "cni-calico")))
				}
				// writeTree creates amd64 locks; copy the fixture names for arm64.
				if arch == "arm64" {
					for kind, names := range standardLocks {
						if kind == "cni-calico" && !retained {
							continue
						}
						dir := filepath.Join(root, kind, "lock", arch)
						require.NoError(t, os.MkdirAll(dir, 0o755))
						for _, n := range names {
							if strings.HasSuffix(n, "/") {
								require.NoError(t, os.Mkdir(filepath.Join(dir, n), 0o755))
								continue
							}
							require.NoError(t, os.WriteFile(filepath.Join(dir, n), nil, 0o644))
						}
					}
				}
				good := slices.DeleteFunc(debsFor(root, arch, standardPackages), func(d catalog.Deb) bool { return catalog.IsCalico(d.Package) })
				cases := []struct {
					name    string
					streams catalog.Streams
					debs    []catalog.Deb
					want    error
				}{
					{"success", catalog.Streams{WithoutCalico: true}, good, nil},
					{"legacy requires Calico", catalog.Streams{}, good, catalog.ErrMissingDeb},
					{"missing OVN", catalog.Streams{WithoutCalico: true}, without(good, "nvke-cni-ovn-images-0.71.1"), catalog.ErrMissingDeb},
					{"missing Kubernetes", catalog.Streams{WithoutCalico: true}, without(good, "nvke-kubeadm-distro-0.91.1"), catalog.ErrMissingDeb},
					{"duplicate", catalog.Streams{WithoutCalico: true}, append(slices.Clone(good), good[0]), catalog.ErrAmbiguous},
					{"unlocked", catalog.Streams{WithoutCalico: true}, append(slices.Clone(good), catalog.Deb{Path: "stray", Package: "nvke-cni-ovn-images-99", Architecture: arch}), catalog.ErrUnlocked},
					{"wrong architecture", catalog.Streams{WithoutCalico: true}, append(without(good, good[0].Package), catalog.Deb{Path: "wrong", Package: good[0].Package, Architecture: "all"}), catalog.ErrArchitecture},
					{"misleading Calico filename", catalog.Streams{WithoutCalico: true}, append(slices.Clone(good), catalog.Deb{Path: "innocent.deb", Package: "nvke-cni-calico-images-0.81.1", Architecture: arch}), catalog.ErrUnlocked},
					{"legacy Calico images", catalog.Streams{WithoutCalico: true}, append(slices.Clone(good), catalog.Deb{Path: "innocent.deb", Package: "nke-cni-calico-images-0.81.1", Architecture: arch}), catalog.ErrUnlocked},
					{"legacy Calico manifests", catalog.Streams{WithoutCalico: true}, append(slices.Clone(good), catalog.Deb{Path: "innocent.deb", Package: "nke-cni-calico-manifests-0.81.1", Architecture: arch}), catalog.ErrUnlocked},
					{"conflicting streams", catalog.Streams{WithoutCalico: true, Calico: []string{"0.81.1"}}, good, errors.New("conflict")},
				}
				if !retained {
					cases[1].want = catalog.ErrNoLock
				}
				for _, tc := range cases {
					t.Run(tc.name, func(t *testing.T) {
						got, err := catalog.Collect(root, arch, tc.streams, tc.debs)
						if tc.want == nil {
							require.NoError(t, err)
							require.Equal(t, entriesFor(good), got)
						} else {
							require.Error(t, err)
							if tc.name != "conflicting streams" {
								require.ErrorIs(t, err, tc.want)
							}
							require.Nil(t, got)
						}
					})
				}
			})
		}
	}
}
