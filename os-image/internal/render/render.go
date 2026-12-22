// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package render turns a release spec and its lock into the node
// metapackages: nvke-node-base, one per architecture, and one
// nvke-node-<group> per metapackage group. nfpm builds the debs.
package render

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	oserr "github.com/dsx-ai-factory/nvke/os-image/internal/errors"
	"github.com/dsx-ai-factory/nvke/os-image/internal/release"
	"github.com/dsx-ai-factory/nvke/os-image/internal/runner"
)

const (
	// Origin is the lock origin of every rendered package.
	Origin = "render"
	// MTime is every deb's timestamp, fixed as os-image/packages fix theirs,
	// so the same lock and version give the same bytes.
	MTime      = "2026-01-01T00:00:00Z"
	maintainer = "NVKE <nke-dev@exchange.nvidia.com>"
)

// Package is one rendered metapackage's control data.
type Package struct {
	Name    string
	Version string
	// Arch is the architecture the deb is built for: the base's own, since it
	// names that architecture's kernel and bootloader, and all for a group.
	Arch string
	// Section is metapackages for the base, as Ubuntu's are, and admin for a
	// group, so a group the base drops can be autoremoved. The section doesn't
	// keep the base manual; installing it by name does.
	Section     string
	Description string
	Depends     []string
	Conflicts   []string
}

// describeSuffix is what git describe adds after the tag.
var describeSuffix = regexp.MustCompile(`-\d+-g[0-9a-f]+(-dirty)?$|-dirty$`)

// DebVersion turns git describe output into a Debian version the way
// agent/Makefile does: a v tag loses its v, and a bare commit is put under
// 0.0.0- so it never sorts above a release. A pre-release tag is vX.Y.Z-rc.N
// (or -beta.N); its first hyphen becomes ~, so 0.25.0 sorts above 0.25.0~rc.5.
func DebVersion(describe string) string {
	v, ok := strings.CutPrefix(describe, "v")
	if !ok {
		return "0.0.0-" + describe
	}
	suffix := describeSuffix.FindString(v)
	tag := strings.TrimSuffix(v, suffix)
	return strings.Replace(tag, "-", "~", 1) + suffix
}

// Packages renders the base for arch and its groups at version, a git
// describe. The base depends on the spec's common list and on arch's kernel and
// bootloader, so each architecture's base pins its own versions, the kernel
// among them. A group is one deb for every architecture, so it pins only what
// the lock holds at one version on all of them. A dependency the lock pins is
// written (= version); anything else is kept as the spec writes it.
func Packages(spec *release.Release, l *release.Lock, version, arch string) ([]Package, error) {
	s := &spec.Spec
	if !slices.Contains(s.Architectures, arch) {
		return nil, oserr.New(oserr.CodeUsage, "the spec has no architecture %q", arch)
	}
	if s.Kernel[arch] == "" || len(s.Bootloader[arch]) == 0 {
		return nil, oserr.New(oserr.CodeUsage, "the spec has no kernel or bootloader for %s", arch)
	}
	digest, err := release.SpecDigest(spec)
	if err != nil {
		return nil, oserr.Wrap(oserr.CodeInternal, err, "digesting the spec")
	}
	if l.Metadata.Spec != digest {
		return nil, oserr.New(oserr.CodeLockStale, "the lock was resolved from another spec; run nvke-os lock")
	}
	archPins := lockedVersions(l, []string{arch})
	groupPins := lockedVersions(l, s.Architectures)
	deb := DebVersion(version)
	groups := slices.Sorted(maps.Keys(s.Metapackages))

	base := Package{
		Name: s.Packages.Base.Name, Version: deb, Arch: arch, Section: "metapackages",
		Description: "NVKE node OS\nThe metapackage whose closure is the NVKE node OS, rendered by nvke-os render from the release lock.",
		Depends:     pin(slices.Concat(s.Packages.Base.Depends, []string{s.Kernel[arch]}, s.Bootloader[arch], s.KernelTools[arch]), archPins),
		Conflicts:   slices.Clone(s.Packages.Base.Conflicts),
	}
	for _, g := range groups {
		base.Depends = append(base.Depends, fmt.Sprintf("%s (= %s)", release.GroupPackage(g), deb))
	}
	out := []Package{base}
	for _, g := range groups {
		out = append(out, Package{
			Name: release.GroupPackage(g), Version: deb, Arch: "all", Section: "admin",
			Description: fmt.Sprintf("NVKE node OS: the %s group\nA metapackage nvke-node-base depends on, rendered by nvke-os render from the release lock.", g),
			Depends:     pin(s.Metapackages[g], groupPins),
		})
	}
	if err := matchLock(l, arch, out); err != nil {
		return nil, err
	}
	return out, nil
}

// lockedVersions maps each package the lock pins by version to that version,
// when every architecture holds it at that one version; an architecture that
// gets the name only through Provides could not meet a pin. Catalog entries are included:
// lock leaves out of the catalog anything the base installs, so a spec never
// depends on one, but one it did depend on would still be pinned. Debs built
// from the commit stay bare names even when a sealed lock gives them versions,
// and so does a name any architecture takes from one.
func lockedVersions(l *release.Lock, archs []string) map[string]string {
	seen := map[string]map[string]bool{}
	count := map[string]int{}
	local := map[string]bool{}
	for _, arch := range archs {
		for _, p := range l.Packages[arch] {
			if p.Origin == Origin || strings.HasPrefix(p.Origin, "local/") {
				local[p.Name] = true
				continue
			}
			if p.Version == "" {
				continue
			}
			if seen[p.Name] == nil {
				seen[p.Name] = map[string]bool{}
			}
			seen[p.Name][p.Version] = true
			count[p.Name]++
		}
	}
	out := map[string]string{}
	for name, versions := range seen {
		if len(versions) == 1 && !local[name] && count[name] == len(archs) {
			out[name] = slices.Collect(maps.Keys(versions))[0]
		}
	}
	return out
}

// pin rewrites each dependency the lock pins as name (= version), dropping the
// spec's own constraint, which the locked version already meets. Spec
// validation rejects alternatives (a | b), so the first word is the name.
func pin(depends []string, pins map[string]string) []string {
	out := make([]string, 0, len(depends))
	for _, dep := range depends {
		name, _, _ := strings.Cut(dep, " ")
		if v, ok := pins[name]; ok {
			dep = fmt.Sprintf("%s (= %s)", name, v)
		}
		out = append(out, dep)
	}
	return out
}

// matchLock fails unless the lock's render entries for arch are exactly the
// packages rendered, by name and architecture. Render entries carry no version
// until the lock is sealed, which must then compare versions too.
func matchLock(l *release.Lock, arch string, pkgs []Package) error {
	var want []string
	for _, p := range pkgs {
		want = append(want, p.Name+":"+p.Arch)
	}
	slices.Sort(want)
	var got []string
	for _, p := range l.Packages[arch] {
		if p.Origin == Origin {
			got = append(got, p.Name+":"+p.Arch)
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		return oserr.New(oserr.CodeLockStale, "the lock's %s render entries are %v, but the spec renders %v; run nvke-os lock", arch, got, want)
	}
	return nil
}

// Filename is the deb's name in Build's output directory.
func (p Package) Filename() string { return fmt.Sprintf("%s_%s_%s.deb", p.Name, p.Version, p.Arch) }

// nfpmConfig is the part of nfpm's configuration a metapackage needs.
type nfpmConfig struct {
	Name          string   `yaml:"name"`
	Arch          string   `yaml:"arch"`
	Platform      string   `yaml:"platform"`
	Version       string   `yaml:"version"`
	VersionSchema string   `yaml:"version_schema"`
	Section       string   `yaml:"section"`
	Priority      string   `yaml:"priority"`
	Maintainer    string   `yaml:"maintainer"`
	MTime         string   `yaml:"mtime"`
	Description   string   `yaml:"description"`
	Depends       []string `yaml:"depends,omitempty"`
	Conflicts     []string `yaml:"conflicts,omitempty"`
}

// Build writes each package's deb into out, which must not exist, with the
// nfpm binary at nfpm, and returns the debs' paths.
func Build(ctx context.Context, run runner.Runner, nfpm, out string, pkgs []Package) ([]string, error) {
	// Dir of "debs/" is "debs" itself.
	out = filepath.Clean(out)
	if _, err := os.Lstat(out); err == nil {
		return nil, oserr.New(oserr.CodeUsage, "%s already exists", out)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, oserr.Wrap(oserr.CodeInternal, err, "checking %s", out)
	}
	work, err := os.MkdirTemp("", "nvke-render-")
	if err != nil {
		return nil, oserr.Wrap(oserr.CodeInternal, err, "making a work directory")
	}
	defer os.RemoveAll(work)
	// Built beside out and renamed into place, so a failed render leaves no out.
	staged, err := os.MkdirTemp(filepath.Dir(out), "."+filepath.Base(out)+"-")
	if err != nil {
		return nil, oserr.Wrap(oserr.CodeInternal, err, "making a directory beside %s", out)
	}
	defer os.RemoveAll(staged)
	for _, p := range pkgs {
		cfg, err := yaml.Marshal(nfpmConfig{
			Name: p.Name, Arch: p.Arch, Platform: "linux", Version: p.Version, VersionSchema: "none",
			Section: p.Section, Priority: "optional", Maintainer: maintainer, MTime: MTime,
			Description: p.Description, Depends: p.Depends, Conflicts: p.Conflicts,
		})
		if err != nil {
			return nil, oserr.Wrap(oserr.CodeInternal, err, "encoding the nfpm configuration of %s", p.Name)
		}
		path := filepath.Join(work, p.Name+".yaml")
		if err := os.WriteFile(path, cfg, 0o644); err != nil {
			return nil, oserr.Wrap(oserr.CodeInternal, err, "writing %s", path)
		}
		// nfpm would take a SOURCE_DATE_EPOCH over mtime.
		env := slices.DeleteFunc(os.Environ(), func(e string) bool { return strings.HasPrefix(e, "SOURCE_DATE_EPOCH=") })
		if _, err := run.Run(ctx, runner.Cmd{
			Name: nfpm, Args: []string{"package", "-f", path, "-p", "deb", "-t", filepath.Join(staged, p.Filename())}, Env: env,
		}); err != nil {
			return nil, buildError(ctx, err, p.Name)
		}
	}
	// MkdirTemp makes it 0700; publish may run as another user.
	if err := os.Chmod(staged, 0o755); err != nil {
		return nil, oserr.Wrap(oserr.CodeInternal, err, "setting the mode of %s", staged)
	}
	if err := os.Rename(staged, out); err != nil {
		return nil, oserr.Wrap(oserr.CodeInternal, err, "moving the debs to %s", out)
	}
	paths := make([]string, 0, len(pkgs))
	for _, p := range pkgs {
		paths = append(paths, filepath.Join(out, p.Filename()))
	}
	return paths, nil
}

func buildError(ctx context.Context, err error, name string) error {
	switch {
	case ctx.Err() != nil:
		return oserr.Wrap(oserr.CodeTimeout, err, "render canceled")
	case errors.Is(err, exec.ErrNotFound):
		return oserr.Wrap(oserr.CodeInput, err, "render needs nfpm, which is not installed")
	default:
		return oserr.Wrap(oserr.CodeInternal, err, "building %s with nfpm", name)
	}
}
