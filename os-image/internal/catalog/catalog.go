// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package catalog selects the node image's Kubernetes catalog from the debs a
// build produced: one nvke-kubeadm-distro deb per Kubernetes stream, and the
// content and images debs of each Calico and OVN-Kubernetes stream, for every
// stream that has a lock under os-image/packages. It reads only the names in
// the lock directories and the control fields the caller read from each deb,
// so no stream version is written a second time and a deb's file name never
// matters.
package catalog

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Component is the apt component every catalog deb is published to.
const Component = "kubernetes"

var (
	// ErrNoLock reports a lock directory that is missing, unlistable or holds
	// no lock, or a listed stream with no lock for the architecture.
	ErrNoLock = errors.New("no stream lock")
	// ErrMissingDeb reports a locked package with no deb for the architecture.
	ErrMissingDeb = errors.New("no deb for a locked package")
	// ErrAmbiguous reports a locked package with more than one deb for the
	// architecture.
	ErrAmbiguous = errors.New("more than one deb for a locked package")
	// ErrArchitecture reports a deb of a locked package built for another
	// architecture.
	ErrArchitecture = errors.New("deb for another architecture")
	// ErrUnlocked reports a deb of a catalog package that no selected stream
	// lock names.
	ErrUnlocked = errors.New("catalog deb without a stream lock")
)

// Streams names the streams to select per kind. A nil or empty list selects
// every lock of that kind for the architecture, except Calico when excluded.
// Kubernetes and Calico entries may carry a leading v; OVN entries are lock
// names without .lock.
type Streams struct {
	Kubernetes, Calico, OVN []string
	// WithoutCalico excludes Calico locks and packages.
	WithoutCalico bool
}

// IsCalico reports whether a Package uses a current or legacy Calico catalog name.
func IsCalico(name string) bool {
	return strings.HasPrefix(name, calico.prefix) || strings.HasPrefix(name, "nke-cni-calico-")
}

// Deb is a built deb: its file and the Package and Architecture control
// fields the caller read from it.
type Deb struct {
	Path, Package, Architecture string
}

// Entry is a deb to publish and the component it belongs to.
type Entry struct {
	Path, Component string
}

// kind is one package directory under packagesDir and how an entry of it maps
// to a lock name and the packages that lock stands for.
type kind struct {
	dir    string
	prefix string
	locked func(entry string) (lock string, packages []string)
}

var (
	kubernetes = kind{dir: "kubeadm-distro", prefix: "nvke-kubeadm-distro-", locked: func(entry string) (string, []string) {
		x := strings.TrimPrefix(entry, "v")
		return "v" + x + ".lock", []string{"nvke-kubeadm-distro-" + x}
	}}
	calico = kind{dir: "cni-calico", prefix: "nvke-cni-calico-", locked: func(entry string) (string, []string) {
		x := strings.TrimPrefix(entry, "v")
		return "v" + x + ".lock", []string{"nvke-cni-calico-manifests-" + x, "nvke-cni-calico-images-" + x}
	}}
	ovn = kind{dir: "cni-ovn", prefix: "nvke-cni-ovn-", locked: func(entry string) (string, []string) {
		s := strings.TrimPrefix(entry, "v")
		return entry + ".lock", []string{"nvke-cni-ovn-charts-" + s, "nvke-cni-ovn-images-" + s}
	}}
)

// Collect returns one Entry per package the stream locks under
// packagesDir/<kind>/lock/<arch> select, for the kinds kubeadm-distro,
// cni-calico and cni-ovn, sorted by Path, unless Calico is excluded. A Kubernetes or Calico entry x selects
// lock v<x>.lock (a leading v on x is dropped first), and an OVN entry s selects
// lock <s>.lock. Only lock file names are read, and a deb's Path is never
// opened.
//
// Each locked package must have exactly one deb for arch. A deb of a
// locked package for another architecture, and a deb whose Package starts with
// a catalog prefix but no selected lock names, are errors; every other deb is
// ignored. A kind whose lock directory is missing, unlistable or holds no lock
// is reported once, as ErrNoLock, and its debs are not checked for a lock as
// well. Collect reports every problem at once, each wrapping ErrNoLock,
// ErrMissingDeb, ErrAmbiguous, ErrArchitecture or ErrUnlocked, and returns nil
// entries with any error. An arch other than amd64 or arm64 is an error that
// wraps none of them.
func Collect(packagesDir, arch string, streams Streams, debs []Deb) ([]Entry, error) {
	if arch != "amd64" && arch != "arm64" {
		return nil, fmt.Errorf("unsupported architecture %q: want amd64 or arm64", arch)
	}

	if streams.WithoutCalico && len(streams.Calico) > 0 {
		return nil, fmt.Errorf("calico streams cannot be selected with Calico excluded")
	}

	var errs []error
	expected := map[string]bool{}
	// checked holds the prefixes of the kinds whose lock directory holds a
	// lock. A deb of any other kind cannot be named by one, and ErrNoLock has
	// already said why.
	var checked []string
	for _, k := range []struct {
		kind
		entries []string
	}{{kubernetes, streams.Kubernetes}, {calico, streams.Calico}, {ovn, streams.OVN}} {
		if streams.WithoutCalico && k.dir == calico.dir {
			continue
		}
		packages, locked, kindErrs := k.expect(filepath.Join(packagesDir, k.dir, "lock", arch), k.entries)
		errs = append(errs, kindErrs...)
		for _, p := range packages {
			expected[p] = true
		}
		if locked {
			checked = append(checked, k.prefix)
		}
	}

	candidates := map[string][]string{}
	for _, d := range debs {
		switch {
		case streams.WithoutCalico && IsCalico(d.Package):
			errs = append(errs, fmt.Errorf("%w: Calico excluded: %s at %s", ErrUnlocked, d.Package, d.Path))
		case expected[d.Package] && d.Architecture == arch:
			candidates[d.Package] = append(candidates[d.Package], d.Path)
		case expected[d.Package]:
			errs = append(errs, fmt.Errorf("%w: %s is %s for %q, want %q", ErrArchitecture, d.Path, d.Package, d.Architecture, arch))
		case slices.ContainsFunc(checked, func(prefix string) bool { return strings.HasPrefix(d.Package, prefix) }):
			errs = append(errs, fmt.Errorf("%w: %s at %s", ErrUnlocked, d.Package, d.Path))
		}
	}

	var entries []Entry
	for _, p := range slices.Sorted(maps.Keys(expected)) {
		switch paths := candidates[p]; len(paths) {
		case 0:
			errs = append(errs, fmt.Errorf("%w: %s for %s", ErrMissingDeb, p, arch))
		case 1:
			entries = append(entries, Entry{Path: paths[0], Component: Component})
		default:
			errs = append(errs, fmt.Errorf("%w: %s at %s", ErrAmbiguous, p, strings.Join(paths, ", ")))
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	slices.SortFunc(entries, func(a, b Entry) int { return cmp.Compare(a.Path, b.Path) })
	return entries, nil
}

// expect lists the locks in dir once and returns the packages that the entries
// select, or every lock when entries is empty, and whether dir holds a lock. An
// entry is looked up among the listed names, never joined into a path.
func (k kind) expect(dir string, entries []string) (packages []string, locked bool, errs []error) {
	listing, err := os.ReadDir(dir)
	if err != nil {
		return nil, false, []error{fmt.Errorf("%w: %w", ErrNoLock, err)}
	}
	locks := map[string]bool{}
	var names []string
	for _, e := range listing {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".lock") {
			locks[e.Name()] = true
			names = append(names, strings.TrimSuffix(e.Name(), ".lock"))
		}
	}
	locked = len(names) > 0
	if len(entries) == 0 {
		if !locked {
			return nil, false, []error{fmt.Errorf("%w: %s holds no .lock file", ErrNoLock, dir)}
		}
		entries = names
	}

	seen := map[string]bool{}
	for _, entry := range entries {
		lock, pkgs := k.locked(entry)
		if seen[lock] {
			continue
		}
		seen[lock] = true
		if !locks[lock] {
			errs = append(errs, fmt.Errorf("%w: %s stream %q: no %s in %s", ErrNoLock, k.dir, entry, lock, dir))
			continue
		}
		packages = append(packages, pkgs...)
	}
	return packages, locked, errs
}
