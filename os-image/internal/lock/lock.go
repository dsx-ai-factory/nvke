// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package lock

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	oserr "github.com/dsx-ai-factory/nvke/os-image/internal/errors"
	"github.com/dsx-ai-factory/nvke/os-image/internal/release"
)

const placeholderSHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// UbuntuKeyring verifies the Ubuntu archive inside the resolver image.
const UbuntuKeyring = "/usr/share/keyrings/ubuntu-archive-keyring.gpg"

// DefaultArchive is the snapshot service's base URL, for both architectures.
const DefaultArchive = "https://snapshot.ubuntu.com/ubuntu"

// catalogDeb names the Kubernetes catalog's debs and gives their stream.
var catalogDeb = regexp.MustCompile(`^nvke-(?:kubeadm-distro|cni-([a-z]+)-(?:images|manifests|charts))-([0-9]+\.[0-9]+\.[0-9]+)$`)

// Options is what one resolution needs besides the spec.
type Options struct {
	// Root is the repository root that the spec's paths are relative to.
	Root     string
	Archive  string
	Snapshot string
	// Debs maps each local/* and lock/* origin to its Packages stanzas, one
	// per deb, as IndexDebs reads them.
	Debs     map[string][]string
	Resolver Resolver
	// Image is the digest-pinned image the resolver runs in.
	Image string
	// Archs limits resolution to some of the spec's architectures; empty means
	// all. Our debs build on their own architecture, so CI resolves one at a
	// time.
	Archs []string
}

// Resolve resolves spec into a lock.
func Resolve(ctx context.Context, spec *release.Release, o Options) (*release.Lock, error) {
	digest, err := release.SpecDigest(spec)
	if err != nil {
		return nil, oserr.Wrap(oserr.CodeInternal, err, "digesting the spec")
	}
	if len(spec.Spec.Inputs.Mirrors) > 0 {
		return nil, oserr.New(oserr.CodeUnsupported, "lock does not pin mirrors yet (#2212); remove inputs.mirrors")
	}
	comps, err := readComponents(o.Root, spec.Spec.Inputs.Locks)
	if err != nil {
		return nil, err
	}
	for _, origin := range debOrigins(spec) {
		if len(o.Debs[origin]) == 0 {
			return nil, oserr.New(oserr.CodeInputMissing, "no debs for %s; pass --debs %s=<dir>", origin, origin)
		}
	}
	l := &release.Lock{
		APIVersion: release.APIVersion,
		Kind:       release.LockKind,
		Metadata: release.LockMetadata{
			Name: spec.Metadata.Name, Series: spec.Metadata.Series, Spec: digest,
			Resolver: release.LockResolver{Name: "apt", Image: o.Image},
		},
		Inputs: release.LockInputs{
			Ubuntu: release.LockedSnapshot{Archive: o.Archive, Snapshot: o.Snapshot},
			Locks:  comps.files,
		},
		Packages: map[string][]release.LockedPackage{},
	}
	archs := o.Archs
	if len(archs) == 0 {
		archs = spec.Spec.Architectures
	}
	for _, arch := range archs {
		if !slices.Contains(spec.Spec.Architectures, arch) {
			return nil, oserr.New(oserr.CodeUsage, "the spec does not build %s", arch)
		}
		pkgs, version, err := resolveArch(ctx, spec, o, arch, comps)
		if err != nil {
			return nil, err
		}
		l.Packages[arch] = pkgs
		l.Metadata.Resolver.Version = version
	}
	if err := sameAllEverywhere(l); err != nil {
		return nil, err
	}
	if err := l.Validate(); err != nil {
		return nil, oserr.Wrap(oserr.CodeInternal, err, "the resolved lock does not validate")
	}
	return l, nil
}

// Merge keeps base's other architectures that spec still builds beside
// fresh's, so one architecture can be relocked on its own host. It keeps one
// only when base was resolved from the same spec, inputs and resolver as
// fresh, and drops it otherwise. It returns the architectures it kept, and
// those spec builds that the result has no packages for.
func Merge(spec *release.Release, base, fresh *release.Lock) (*release.Lock, []string, []string, error) {
	out := *fresh
	out.Packages = maps.Clone(fresh.Packages)
	var kept, missing []string
	for _, arch := range spec.Spec.Architectures {
		if _, ok := fresh.Packages[arch]; ok {
			continue
		}
		pkgs, ok := []release.LockedPackage(nil), false
		if base != nil && sameResolution(base, fresh) {
			pkgs, ok = base.Packages[arch]
		}
		if !ok {
			missing = append(missing, arch)
			continue
		}
		out.Packages[arch] = pkgs
		kept = append(kept, arch)
	}
	if err := sameAllEverywhere(&out); err != nil {
		return nil, nil, nil, err
	}
	return &out, kept, missing, nil
}

// Combine assembles one lock from per-architecture relocks, each run on its own
// host: parts maps an architecture to the lock that resolved it. Every part must
// be resolved from the same spec, inputs and resolver, and together they must
// cover every architecture spec builds.
func Combine(spec *release.Release, parts map[string]*release.Lock) (*release.Lock, error) {
	digest, err := release.SpecDigest(spec)
	if err != nil {
		return nil, oserr.Wrap(oserr.CodeInternal, err, "digesting the spec")
	}
	var first *release.Lock
	for _, arch := range slices.Sorted(maps.Keys(parts)) {
		l := parts[arch]
		if !slices.Contains(spec.Spec.Architectures, arch) {
			return nil, oserr.New(oserr.CodeUsage, "%s is not an architecture the spec builds", arch)
		}
		if _, ok := l.Packages[arch]; !ok {
			return nil, oserr.New(oserr.CodeLockStale, "the %s lock has no %s packages", arch, arch)
		}
		// Same-resolution parts can still come from another series' spec.
		if l.Metadata.Spec != digest {
			return nil, oserr.New(oserr.CodeLockStale, "the %s lock was resolved from another spec; relock it from this one", arch)
		}
		if first == nil {
			first = l
			continue
		}
		if !sameResolution(first, l) {
			return nil, oserr.New(oserr.CodeLockStale, "the %s lock was resolved from other inputs than the others; relock them together", arch)
		}
	}
	if first == nil {
		return nil, oserr.New(oserr.CodeUsage, "no locks to combine")
	}
	out := *first
	out.Packages = map[string][]release.LockedPackage{}
	for arch, l := range parts {
		out.Packages[arch] = l.Packages[arch]
	}
	for _, arch := range spec.Spec.Architectures {
		if _, ok := out.Packages[arch]; !ok {
			return nil, oserr.New(oserr.CodeLockStale, "no lock for %s, which the spec builds", arch)
		}
	}
	if err := sameAllEverywhere(&out); err != nil {
		return nil, err
	}
	if err := out.Validate(); err != nil {
		return nil, oserr.Wrap(oserr.CodeInternal, err, "the combined lock does not validate")
	}
	return &out, nil
}

// sameResolution reports whether a and b were resolved from the same spec,
// inputs and resolver.
func sameResolution(a, b *release.Lock) bool {
	return a.Metadata.Spec == b.Metadata.Spec && a.Metadata.Resolver == b.Metadata.Resolver &&
		reflect.DeepEqual(a.Inputs, b.Inputs)
}

// debOrigins lists the origins whose debs the caller supplies.
func debOrigins(spec *release.Release) []string {
	var out []string
	for _, l := range spec.Spec.Inputs.Local {
		out = append(out, "local/"+l.Name)
	}
	for _, dir := range spec.Spec.Inputs.Locks {
		out = append(out, release.LockSource(dir))
	}
	return out
}

func resolveArch(ctx context.Context, spec *release.Release, o Options, arch string, comps components) ([]release.LockedPackage, string, error) {
	if spec.Spec.Kernel[arch] == "" || len(spec.Spec.Bootloader[arch]) == 0 {
		return nil, "", oserr.New(oserr.CodeUsage, "spec has no kernel or bootloader for %s", arch)
	}
	sources, err := Sources(spec, o, arch)
	if err != nil {
		return nil, "", err
	}
	session, err := o.Resolver.Open(ctx, arch, sources)
	if err != nil {
		return nil, "", err
	}
	defer session.Close()

	s := &spec.Spec
	// The base names the kernel and the bootloader of arch, so asking for it asks for them.
	common := append([]string{s.Packages.Base.Name}, session.Required()...)

	// One resolution per layout, merged; a union would let one layout's
	// choices leak into another's.
	byLayout := map[string]map[string]Resolved{}
	var layouts []string
	for _, layout := range s.Layouts {
		got, err := resolve(ctx, session, append(slices.Clone(common), RequestPackage(layout.Name)))
		if err != nil {
			return nil, "", fmt.Errorf("layout %s (%s): %w", layout.Name, arch, err)
		}
		if err := collisions(got, s.Inputs.Prefer); err != nil {
			return nil, "", err
		}
		byLayout[layout.Name] = index(got)
		layouts = append(layouts, layout.Name)
	}
	merged, err := merge(byLayout, layouts)
	if err != nil {
		return nil, "", err
	}
	catalog, err := resolveCatalog(ctx, session, spec, arch, comps, common, byLayout, merged)
	if err != nil {
		return nil, "", err
	}

	var out []release.LockedPackage
	for _, m := range merged {
		p, err := locked(m.Resolved, m.layouts, "", "", comps.debPins)
		if err != nil {
			return nil, "", err
		}
		out = append(out, p)
	}
	for _, c := range catalog {
		p, err := locked(c.Resolved, nil, "kubernetes", c.stream, comps.debPins)
		if err != nil {
			return nil, "", err
		}
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b release.LockedPackage) int {
		return strings.Compare(a.Name+"\x00"+a.Arch, b.Name+"\x00"+b.Arch)
	})
	return out, session.Version(), nil
}

// Sources lists the apt inputs for arch: the snapshot, mirrors, our debs and
// the rendered metapackages.
func Sources(spec *release.Release, o Options, arch string) ([]Source, error) {
	in := spec.Spec.Inputs
	pins := map[string][]string{}
	for _, p := range in.Prefer {
		pins[p.Source] = append(pins[p.Source], p.Packages...)
	}
	suites := make([]string, len(in.Ubuntu.Pockets))
	for i, p := range in.Ubuntu.Pockets {
		suites[i] = spec.Metadata.Series
		if p != "release" {
			suites[i] += "-" + p
		}
	}
	out := []Source{{
		Origin: "ubuntu", URI: strings.TrimSuffix(o.Archive, "/") + "/" + o.Snapshot,
		Suites: suites, Components: in.Ubuntu.Components, SignedBy: UbuntuKeyring,
	}}
	for _, m := range in.Mirrors {
		// apt takes only an absolute keyring path.
		keyring, err := filepath.Abs(filepath.Join(o.Root, m.Keyring))
		if err != nil {
			return nil, err
		}
		src := Source{Origin: "mirror/" + m.Name, URI: m.URL, Suites: []string{m.Suite}, SignedBy: keyring, Pin: pins["mirror/"+m.Name]}
		if !strings.HasSuffix(m.Suite, "/") {
			src.Components = []string{"main"}
		}
		out = append(out, src)
	}
	for _, origin := range debOrigins(spec) {
		out = append(out, Source{Origin: origin, Stanzas: forArch(o.Debs[origin], arch), Pin: pins[origin]})
	}
	out = append(out, Source{Origin: "render", Stanzas: append(Render(spec, arch), Requests(spec)...)})
	return out, nil
}

// requestPrefix names the packages that carry a layout's request.
const requestPrefix = "nvke-os-request-"

// RequestPackage is the package whose Depends is layout's request.
func RequestPackage(layout string) string { return requestPrefix + layout }

// Requests are stanzas that depend on each layout's depends, as written, so apt
// keeps their version constraints and alternatives. Resolution drops them from
// its answer. The boot packages are not here: the base names them.
func Requests(spec *release.Release) []string {
	s := &spec.Spec
	out := make([]string, 0, len(s.Layouts))
	for _, layout := range s.Layouts {
		out = append(out, stanza(RequestPackage(layout.Name), "all", layout.Depends, nil))
	}
	return out
}

// resolve asks session for names and drops the request packages.
func resolve(ctx context.Context, session Session, names []string) ([]Resolved, error) {
	got, err := session.Resolve(ctx, names)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(got, func(r Resolved) bool { return strings.HasPrefix(r.Name, requestPrefix) }), nil
}

// Render is the control data of the packages render will build for arch: the
// base, which depends on arch's kernel and bootloader and on every group, and
// one package per group. Resolution needs only their relationships, so they
// carry no version of their own. The base is built per architecture, so each
// architecture's lock pins its own kernel; the groups are the same on both.
func Render(spec *release.Release, arch string) []string {
	s := &spec.Spec
	depends := slices.Clone(s.Packages.Base.Depends)
	depends = append(depends, s.Kernel[arch])
	depends = append(depends, s.Bootloader[arch]...)
	depends = append(depends, s.KernelTools[arch]...)
	groups := make([]string, 0, len(s.Metapackages))
	for g := range s.Metapackages {
		groups = append(groups, g)
	}
	slices.Sort(groups)
	for _, g := range groups {
		depends = append(depends, release.GroupPackage(g))
	}
	out := []string{stanza(s.Packages.Base.Name, arch, depends, s.Packages.Base.Conflicts)}
	for _, g := range groups {
		out = append(out, stanza(release.GroupPackage(g), "all", s.Metapackages[g], nil))
	}
	return out
}

func stanza(name, arch string, depends, conflicts []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Package: %s\nVersion: 0\nArchitecture: %s\nMaintainer: NVKE\n", name, arch)
	if len(depends) > 0 {
		fmt.Fprintf(&b, "Depends: %s\n", strings.Join(depends, ", "))
	}
	if len(conflicts) > 0 {
		fmt.Fprintf(&b, "Conflicts: %s\n", strings.Join(conflicts, ", "))
	}
	// apt refuses to simulate a stanza with no size or hash. Neither is ever
	// fetched, so placeholders do.
	fmt.Fprintf(&b, "Filename: ./%s_0_%s.deb\nSize: 1\nSHA256: %s\nDescription: rendered by nvke-os\n", name, arch, placeholderSHA256)
	return b.String()
}

// forArch keeps the stanzas for arch and for all.
func forArch(stanzas []string, arch string) []string {
	var out []string
	for _, s := range stanzas {
		a := Field(s, "Architecture")
		if a == arch || a == "all" {
			out = append(out, s)
		}
	}
	return out
}

// Field returns a single-line field of a control stanza.
func Field(stanza, name string) string {
	for line := range strings.SplitSeq(stanza, "\n") {
		if v, ok := strings.CutPrefix(line, name+":"); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// collisions fails on any chosen package that another origin also provides,
// unless the spec prefers the chosen origin for it over Ubuntu.
func collisions(got []Resolved, prefer []release.Preference) error {
	preferred := map[string]string{}
	for _, p := range prefer {
		for _, n := range p.Packages {
			preferred[n] = p.Source
		}
	}
	var bad []string
	for _, r := range got {
		if len(r.Also) == 0 {
			continue
		}
		ok := preferred[r.Name] == r.Origin && slices.Equal(r.Also, []string{"ubuntu"})
		if !ok {
			bad = append(bad, fmt.Sprintf("%s (from %s, also in %s)", r.Name, r.Origin, strings.Join(r.Also, ", ")))
		}
	}
	if len(bad) > 0 {
		return oserr.New(oserr.CodeLockConflict,
			"packages more than one source provides; list each under inputs.prefer, or drop one: %s", strings.Join(bad, "; "))
	}
	return nil
}

func index(got []Resolved) map[string]Resolved {
	out := make(map[string]Resolved, len(got))
	for _, r := range got {
		out[r.Name+":"+r.Arch] = r
	}
	return out
}

type mergedPackage struct {
	Resolved
	layouts []string
}

// merge combines per-layout answers. A package every layout installs carries
// no layouts; the rest name theirs. One package at two versions fails, since
// the suite holds one version of each.
func merge(byLayout map[string]map[string]Resolved, layouts []string) ([]mergedPackage, error) {
	seen := map[string]*mergedPackage{}
	var keys []string
	for _, layout := range layouts {
		for key, r := range byLayout[layout] {
			m, ok := seen[key]
			if !ok {
				seen[key] = &mergedPackage{Resolved: r, layouts: []string{layout}}
				keys = append(keys, key)
				continue
			}
			if m.Version != r.Version || m.Origin != r.Origin {
				return nil, oserr.New(oserr.CodeLockConflict, "%s is %s from %s in layout %s but %s from %s in layout %s",
					key, m.Version, m.Origin, m.layouts[0], r.Version, r.Origin, layout)
			}
			m.layouts = append(m.layouts, layout)
		}
	}
	slices.Sort(keys)
	out := make([]mergedPackage, 0, len(keys))
	for _, k := range keys {
		m := *seen[k]
		slices.Sort(m.layouts)
		if len(m.layouts) == len(layouts) {
			m.layouts = nil
		}
		out = append(out, m)
	}
	return out, nil
}

type catalogPackage struct {
	Resolved
	stream string
}

// resolveCatalog finds the catalog debs the component locks build and the
// base does not install, and checks each installs on top of the base, in every
// layout, without anything outside that layout and the catalog.
func resolveCatalog(ctx context.Context, session Session, spec *release.Release, arch string, comps components, common []string, byLayout map[string]map[string]Resolved, main []mergedPackage) ([]catalogPackage, error) {
	inMain := map[string]bool{}
	for _, m := range main {
		inMain[m.Name] = true
	}
	var names []string
	for _, dir := range spec.Spec.Inputs.Locks {
		origin := release.LockSource(dir)
		locked := comps.streams(dir, arch)
		offered := map[string]bool{}
		for _, n := range session.Names(origin) {
			if !catalogDeb.MatchString(n) {
				continue
			}
			v := catalogDeb.FindStringSubmatch(n)[2]
			// A stale deb from an old build must not join the catalog.
			if !slices.Contains(locked, v) {
				return nil, oserr.New(oserr.CodeUsage, "%s has no %s lock for %s, but deb %s was supplied", dir, v, arch, n)
			}
			offered[v] = true
			if !inMain[n] {
				names = append(names, n)
			}
		}
		// Every stream the component lock holds for arch needs its debs.
		for _, v := range locked {
			if !offered[v] {
				return nil, oserr.New(oserr.CodeInputMissing, "%s locks %s for %s, but no deb for it was supplied", dir, v, arch)
			}
		}
	}
	slices.Sort(names)
	isCatalog := map[string]bool{}
	for _, n := range names {
		isCatalog[n] = true
	}
	// A node installs a CNI deb next to a Kubernetes stream, which provides
	// what the CNI's images need; resolve it that way.
	var newest string
	for _, n := range names {
		if strings.HasPrefix(n, "nvke-kubeadm-distro-") && (newest == "" || semverLess(stream(newest), stream(n))) {
			newest = n
		}
	}
	var out []catalogPackage
	for _, n := range names {
		var chosen *Resolved
		for _, layout := range spec.Spec.Layouts {
			request := append(slices.Clone(common), RequestPackage(layout.Name), n)
			if newest != "" && !strings.HasPrefix(n, "nvke-kubeadm-distro-") {
				request = append(request, newest)
			}
			got, err := resolve(ctx, session, request)
			if err != nil {
				return nil, fmt.Errorf("catalog %s, layout %s: %w", n, layout.Name, err)
			}
			if err := collisions(got, spec.Spec.Inputs.Prefer); err != nil {
				return nil, err
			}
			// A conflict can drop a layout package, a recommend say, rather than change it.
			have := index(got)
			for _, key := range slices.Sorted(maps.Keys(byLayout[layout.Name])) {
				if _, ok := have[key]; !ok {
					return nil, oserr.New(oserr.CodeLockConflict, "%s leaves out %s, which layout %s locks", n, strings.SplitN(key, ":", 2)[0], layout.Name)
				}
			}
			var outside []string
			for _, r := range got {
				locked, inLayout := byLayout[layout.Name][r.Name+":"+r.Arch]
				switch {
				case inLayout && (locked.Version != r.Version || locked.Origin != r.Origin):
					return nil, oserr.New(oserr.CodeLockConflict, "%s needs %s %s from %s, but layout %s locks %s from %s",
						n, r.Name, r.Version, r.Origin, layout.Name, locked.Version, locked.Origin)
				case r.Name == n:
					if chosen != nil && (chosen.Version != r.Version || chosen.Origin != r.Origin) {
						return nil, oserr.New(oserr.CodeLockConflict, "%s resolves to %s from %s in one layout and %s from %s in %s",
							n, chosen.Version, chosen.Origin, r.Version, r.Origin, layout.Name)
					}
					chosen = &r
				case !inLayout && !isCatalog[r.Name]:
					outside = append(outside, r.Name)
				}
			}
			if len(outside) > 0 {
				slices.Sort(outside)
				return nil, oserr.New(oserr.CodeLockUnresolvable,
					"%s needs packages the base does not install in layout %s: %s; add them to the base", n, layout.Name, strings.Join(outside, ", "))
			}
		}
		if chosen != nil {
			out = append(out, catalogPackage{Resolved: *chosen, stream: stream(n)})
		}
	}
	return out, nil
}

// semverLess compares the x.y.z versions at the end of two streams.
func semverLess(a, b string) bool {
	pa, pb := strings.Split(a[strings.LastIndex(a, "/")+1:], "."), strings.Split(b[strings.LastIndex(b, "/")+1:], ".")
	for i := range 3 {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if x != y {
			return x < y
		}
	}
	return false
}

func stream(name string) string {
	m := catalogDeb.FindStringSubmatch(name)
	if m[1] == "" {
		return "kubernetes/" + m[2]
	}
	return m[1] + "/" + m[2]
}

// locked records r at the pin its origin's class allows: fetched packages in
// full, debs a component lock builds by version, per-commit debs by name. A
// component lock that pins its debs' hashes, as DOCA's does, pins them in full,
// and a deb that matches none of its hashes fails.
func locked(r Resolved, layouts []string, component, stream string, debPins map[string]map[string]bool) (release.LockedPackage, error) {
	p := release.LockedPackage{Name: r.Name, Arch: r.Arch, Origin: r.Origin, Component: component, Layouts: layouts, Stream: stream}
	switch {
	case r.Origin == "ubuntu" || strings.HasPrefix(r.Origin, "mirror/"):
		p.Version, p.Size, p.SHA256, p.Filename = r.Version, r.Size, r.SHA256, r.Filename
	case strings.HasPrefix(r.Origin, "lock/"):
		p.Version = r.Version
		if pins, ok := debPins[r.Origin]; ok {
			if !pins[r.Name+":"+r.Arch+":"+r.SHA256] {
				return p, oserr.New(oserr.CodeInputMoved, "%s %s (%s) matches no hash %s pins for it", r.Name, r.Version, r.Arch, r.Origin)
			}
			p.Size, p.SHA256 = r.Size, r.SHA256
		}
	}
	return p, nil
}

// ComponentFiles digests every *.lock file under the spec's component lock
// directories; their READMEs can change without a relock.
func ComponentFiles(root string, dirs []string) ([]release.LockedFile, error) {
	c, err := readComponents(root, dirs)
	return c.files, err
}

// components is what the component lock files say, read once so the digests
// and the pins come from the same bytes.
type components struct {
	files []release.LockedFile
	// debPins maps a lock/* origin whose lock pins debs to name:arch:sha256.
	debPins map[string]map[string]bool
}

// streams lists the versions dir's lock holds for arch, from files named
// <dir>/<arch>/[v]<version>.lock.
func (c components) streams(dir, arch string) []string {
	var out []string
	for _, f := range c.files {
		if rest, ok := strings.CutPrefix(f.Path, dir+"/"+arch+"/"); ok && !strings.Contains(rest, "/") {
			out = append(out, strings.TrimPrefix(strings.TrimSuffix(rest, ".lock"), "v"))
		}
	}
	return out
}

func readComponents(root string, dirs []string) (components, error) {
	c := components{debPins: map[string]map[string]bool{}}
	for _, dir := range dirs {
		origin := release.LockSource(dir)
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".lock") {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(data)
			c.files = append(c.files, release.LockedFile{Path: filepath.ToSlash(rel), SHA256: hex.EncodeToString(sum[:])})
			for key := range debPins(data) {
				if c.debPins[origin] == nil {
					c.debPins[origin] = map[string]bool{}
				}
				c.debPins[origin][key] = true
			}
			return nil
		})
		if err != nil {
			return components{}, oserr.Wrap(oserr.CodeInputMissing, err, "reading component lock %s", dir)
		}
	}
	slices.SortFunc(c.files, func(a, b release.LockedFile) int { return strings.Compare(a.Path, b.Path) })
	return c, nil
}

var hexDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

// debPins reads "artifact <name> ... <arch> ... <sha256> <url>.deb" lines,
// the debs a component lock fetches, as name:arch:sha256.
func debPins(data []byte) map[string]bool {
	out := map[string]bool{}
	for line := range strings.SplitSeq(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[0] != "artifact" || !strings.HasSuffix(f[len(f)-1], ".deb") {
			continue
		}
		var arch, sum string
		for _, x := range f[2 : len(f)-1] {
			switch {
			case x == "amd64" || x == "arm64" || x == "all":
				arch = x
			case hexDigest.MatchString(x):
				sum = x
			}
		}
		if arch != "" && sum != "" {
			out[f[1]+":"+arch+":"+sum] = true
		}
	}
	return out
}

// sameAllEverywhere fails when an arch: all package differs between arches.
func sameAllEverywhere(l *release.Lock) error {
	first := map[string]release.LockedPackage{}
	for _, arch := range []string{"amd64", "arm64"} {
		for _, p := range l.Packages[arch] {
			if p.Arch != "all" {
				continue
			}
			if q, ok := first[p.Name]; ok && (q.Version != p.Version || q.Origin != p.Origin || q.SHA256 != p.SHA256 || q.Size != p.Size) {
				return oserr.New(oserr.CodeLockConflict, "%s:all is %s from %s on one architecture and %s from %s on another",
					p.Name, q.Version, q.Origin, p.Version, p.Origin)
			}
			first[p.Name] = p
		}
	}
	return nil
}
