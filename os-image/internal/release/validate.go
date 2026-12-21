// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// Builder is what one image builder can produce.
type Builder struct {
	Name          string
	Series        []string
	Architectures []string
	Layouts       []string
}

// Builders lists the registered builders. A spec may ask only for what one of
// them produces.
var Builders = []Builder{{
	Name:          "packer",
	Series:        []string{"noble", "resolute"},
	Architectures: []string{"amd64", "arm64"},
	Layouts:       []string{"lvm", "lvm-luks"},
}}

// SeriesVersion maps each known Ubuntu codename to its version.
var SeriesVersion = map[string]string{"noble": "24.04", "resolute": "26.04"}

var (
	pockets        = []string{"release", "updates", "backports", "security", "proposed"}
	components     = []string{"main", "restricted", "universe", "multiverse"}
	foreignActions = []string{"fail", "warn"}
	verifySets     = map[string][]string{"kubernetes": {"installed-stream"}}

	debName  = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]+$`)
	relation = regexp.MustCompile(`^([a-z0-9][a-z0-9+.-]+)(?: \((?:<<|<=|=|>=|>>) [0-9A-Za-z.+~:-]+\))?$`)
	glob     = regexp.MustCompile(`^[a-z0-9*?+.-]+$`)
	group    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
)

// Validate reports every problem in the spec, joined, wrapping ErrInvalid.
func (r *Release) Validate() error {
	v := &validator{}
	v.check(r.APIVersion == APIVersion, "apiVersion: want %s", APIVersion)
	v.check(r.Kind == Kind, "kind: want %s", Kind)
	v.check(debName.MatchString(r.Metadata.Name), "metadata.name: %q is not a package name", r.Metadata.Name)
	v.builder(r)

	s := &r.Spec
	v.set("spec.architectures", s.Architectures, nil)
	v.inputs(&s.Inputs)
	v.kernel(s.Kernel, s.Architectures)
	v.bootloader(s.Bootloader, s.Architectures)
	v.kernelTools(s.KernelTools, s.Architectures)
	if s.Pointer != nil {
		v.pointer(s.Pointer)
	}
	v.packages(&s.Packages)
	v.groups(s)
	for i, p := range s.Patch.Exclude {
		v.glob(fmt.Sprintf("spec.patch.exclude[%d]", i), p)
	}
	v.verify(&s.Verify)
	names := make([]string, len(s.Layouts))
	for i, l := range s.Layouts {
		names[i] = l.Name
		v.relations(fmt.Sprintf("spec.layouts[%d].depends", i), l.Depends, false)
	}
	v.set("spec.layouts", names, nil)
	return v.err()
}

type validator struct{ errs []error }

func (v *validator) check(ok bool, format string, args ...any) {
	if !ok {
		v.errs = append(v.errs, fmt.Errorf(format, args...))
	}
}

func (v *validator) err() error { return v.errWrap(ErrInvalid) }

func (v *validator) errWrap(sentinel error) error {
	if len(v.errs) == 0 {
		return nil
	}
	return fmt.Errorf("%w:\n%w", sentinel, errors.Join(v.errs...))
}

// builder checks that one registered builder produces the series and every
// architecture and layout the spec asks for.
func (v *validator) builder(r *Release) {
	layouts := make([]string, len(r.Spec.Layouts))
	for i, l := range r.Spec.Layouts {
		layouts[i] = l.Name
	}
	for _, b := range Builders {
		if slices.Contains(b.Series, r.Metadata.Series) &&
			subset(r.Spec.Architectures, b.Architectures) && subset(layouts, b.Layouts) {
			return
		}
	}
	v.errs = append(v.errs, fmt.Errorf("no registered builder produces series %q, architectures %v and layouts %v",
		r.Metadata.Series, r.Spec.Architectures, layouts))
}

// set checks a non-empty list of unique values, each in allowed when allowed is set.
func (v *validator) set(field string, values, allowed []string) {
	v.check(len(values) > 0, "%s: must not be empty", field)
	seen := map[string]bool{}
	for _, x := range values {
		v.check(x != "", "%s: empty value", field)
		v.check(!seen[x], "%s: %q is listed twice", field, x)
		seen[x] = true
		if allowed != nil {
			v.check(slices.Contains(allowed, x), "%s: %q is not one of %v", field, x, allowed)
		}
	}
}

func (v *validator) inputs(in *Inputs) {
	v.set("spec.inputs.ubuntu.pockets", in.Ubuntu.Pockets, pockets)
	v.check(slices.Contains(in.Ubuntu.Pockets, "release"), "spec.inputs.ubuntu.pockets: must include release")
	v.set("spec.inputs.ubuntu.components", in.Ubuntu.Components, components)
	v.check(slices.Contains(in.Ubuntu.Components, "main"), "spec.inputs.ubuntu.components: must include main")

	seen := map[string]bool{}
	for i, m := range in.Mirrors {
		f := fmt.Sprintf("spec.inputs.mirrors[%d]", i)
		v.check(group.MatchString(m.Name), "%s.name: %q is not a name", f, m.Name)
		v.check(!seen[m.Name], "%s.name: %q is listed twice", f, m.Name)
		seen[m.Name] = true
		u, err := url.Parse(m.URL)
		v.check(err == nil && u.Scheme == "https" && u.Host != "", "%s.url: %q is not an https URL", f, m.URL)
		v.check(m.Suite != "", "%s.suite: must not be empty", f)
		v.relPath(f+".keyring", m.Keyring)
	}
	for i, l := range in.Local {
		f := fmt.Sprintf("spec.inputs.local[%d]", i)
		v.check(group.MatchString(l.Name), "%s.name: %q is not a name", f, l.Name)
		v.check(!seen[l.Name], "%s.name: %q is listed twice", f, l.Name)
		seen[l.Name] = true
		v.relPath(f+".path", l.Path)
	}
	sources := map[string]bool{}
	for _, m := range in.Mirrors {
		sources["mirror/"+m.Name] = true
	}
	for _, l := range in.Local {
		sources["local/"+l.Name] = true
	}
	locks := map[string]bool{}
	for i, l := range in.Locks {
		f := fmt.Sprintf("spec.inputs.locks[%d]", i)
		v.relPath(f, l)
		v.check(!locks[l], "%s: %q is listed twice", f, l)
		locks[l] = true
		v.check(!sources[LockSource(l)], "%s: %s is already an input", f, LockSource(l))
		sources[LockSource(l)] = true
	}
	preferred := map[string]bool{}
	for i, p := range in.Prefer {
		f := fmt.Sprintf("spec.inputs.prefer[%d]", i)
		v.check(sources[p.Source], "%s.source: %q is not one of the spec's inputs", f, p.Source)
		v.check(len(p.Packages) > 0, "%s.packages: must not be empty", f)
		for _, n := range p.Packages {
			v.check(debName.MatchString(n), "%s.packages: %q is not a package name", f, n)
			v.check(!preferred[n], "%s.packages: %q is already preferred", f, n)
			preferred[n] = true
		}
	}
}

func (v *validator) kernel(kernel map[string]string, archs []string) {
	for _, a := range archs {
		k, ok := kernel[a]
		v.check(ok, "spec.kernel: no kernel for architecture %q", a)
		if ok {
			v.check(debName.MatchString(k), "spec.kernel.%s: %q is not a package name", a, k)
		}
	}
	for _, a := range sortedKeys(kernel) {
		v.check(slices.Contains(archs, a), "spec.kernel: %q is not one of the spec's architectures", a)
	}
}

func (v *validator) bootloader(boot map[string][]string, archs []string) {
	for _, a := range archs {
		pkgs, ok := boot[a]
		v.check(ok, "spec.bootloader: no packages for architecture %q", a)
		if ok {
			v.relations("spec.bootloader."+a, pkgs, true)
		}
	}
	for _, a := range sortedKeys(boot) {
		v.check(slices.Contains(archs, a), "spec.bootloader: %q is not one of the spec's architectures", a)
	}
}

func (v *validator) kernelTools(tools map[string][]string, archs []string) {
	for _, a := range sortedKeys(tools) {
		v.check(slices.Contains(archs, a), "spec.kernelTools: %q is not one of the spec's architectures", a)
		v.relations("spec.kernelTools."+a, tools[a], true)
	}
}

func (v *validator) pointer(p *Pointer) {
	v.check(debName.MatchString(p.Name), "spec.pointer.name: %q is not a package name", p.Name)
	v.check(path.IsAbs(p.Sources.MirrorList), "spec.pointer.sources.mirrorList: %q is not an absolute path", p.Sources.MirrorList)
	v.set("spec.pointer.sources.components", p.Sources.Components, nil)
	for i, pin := range p.Pins {
		f := fmt.Sprintf("spec.pointer.pins[%d]", i)
		v.check(slices.Contains(p.Sources.Components, pin.Component), "%s.component: %q is not one of the pointer's components", f, pin.Component)
		v.check(pin.Priority >= -1 && pin.Priority <= 1000, "%s.priority: %d is outside -1 to 1000", f, pin.Priority)
	}
	v.relPath("spec.pointer.keys.current", p.Keys.Current)
	if p.Keys.Next != "" {
		v.relPath("spec.pointer.keys.next", p.Keys.Next)
	}
}

func (v *validator) packages(p *Packages) {
	v.check(debName.MatchString(p.Base.Name), "spec.packages.base.name: %q is not a package name", p.Base.Name)
	v.relations("spec.packages.base.depends", p.Base.Depends, true)
	for i, c := range p.Base.Conflicts {
		f := fmt.Sprintf("spec.packages.base.conflicts[%d]", i)
		v.check(debName.MatchString(c), "%s: %q is not a package name", f, c)
		for _, d := range p.Base.Depends {
			v.check(relationName(d) != c, "%s: %q is also a Depends", f, c)
		}
	}
	for _, name := range sortedKeys(p.Components) {
		c := p.Components[name]
		f := "spec.packages.components." + name
		v.check(group.MatchString(name), "spec.packages.components: %q is not a name", name)
		v.check(debName.MatchString(c.Provides), "%s.provides: %q is not a package name", f, c.Provides)
		v.check(debName.MatchString(c.Default), "%s.default: %q is not a package name", f, c.Default)
		for _, a := range c.Alternatives {
			v.check(debName.MatchString(a), "%s.alternatives: %q is not a package name", f, a)
			v.check(a != c.Default, "%s.alternatives: %q is the default", f, a)
		}
	}
}

// groups checks each metapackage group, and that the package it renders,
// nvke-node-<group>, is not a name the spec already uses.
func (v *validator) groups(s *Spec) {
	taken := map[string]bool{s.Packages.Base.Name: true}
	if s.Pointer != nil {
		taken[s.Pointer.Name] = true
	}
	for _, d := range s.Packages.Base.Depends {
		taken[relationName(d)] = true
	}
	for _, c := range s.Packages.Base.Conflicts {
		taken[c] = true
	}
	for _, c := range s.Packages.Components {
		taken[c.Provides], taken[c.Default] = true, true
		for _, a := range c.Alternatives {
			taken[a] = true
		}
	}
	for _, l := range s.Layouts {
		for _, d := range l.Depends {
			taken[relationName(d)] = true
		}
	}
	for _, pkgs := range s.Bootloader {
		for _, d := range pkgs {
			taken[relationName(d)] = true
		}
	}
	for _, pkgs := range s.KernelTools {
		for _, d := range pkgs {
			taken[relationName(d)] = true
		}
	}
	for _, g := range sortedKeys(s.Metapackages) {
		v.check(group.MatchString(g), "spec.metapackages: %q is not a group name", g)
		v.check(!taken[GroupPackage(g)], "spec.metapackages: group %q renders %s, which the spec already names", g, GroupPackage(g))
		v.relations("spec.metapackages."+g, s.Metapackages[g], true)
	}
}

// GroupPackage is the metapackage a group renders.
func GroupPackage(group string) string { return "nvke-node-" + group }

func (v *validator) verify(vf *Verify) {
	v.check(slices.Contains(foreignActions, vf.ForeignPackages),
		"spec.verify.foreignPackages: %q is not one of %v", vf.ForeignPackages, foreignActions)
	for i, p := range vf.AllowForeign {
		v.glob(fmt.Sprintf("spec.verify.allowForeign[%d]", i), p)
	}
	for _, c := range sortedKeys(vf.Components) {
		allowed, ok := verifySets[c]
		v.check(ok, "spec.verify.components: %q is not a known component", c)
		if ok {
			v.check(slices.Contains(allowed, vf.Components[c]),
				"spec.verify.components.%s: %q is not one of %v", c, vf.Components[c], allowed)
		}
	}
}

// relations checks Depends entries: a package name, optionally with one version constraint.
func (v *validator) relations(field string, values []string, required bool) {
	if required {
		v.check(len(values) > 0, "%s: must not be empty", field)
	}
	seen := map[string]bool{}
	for _, r := range values {
		v.check(relation.MatchString(r), "%s: %q is not a package name or a constrained one", field, r)
		n := relationName(r)
		v.check(!seen[n], "%s: %q is listed twice", field, n)
		seen[n] = true
	}
}

func (v *validator) glob(field, p string) {
	_, err := path.Match(p, "")
	v.check(glob.MatchString(p) && err == nil, "%s: %q is not a package glob", field, p)
}

// relPath checks a slash-separated path relative to the repository root.
func (v *validator) relPath(field, p string) {
	v.check(p != "" && !path.IsAbs(p) && path.Clean(p) == p && !strings.HasPrefix(p, "../") && p != "..",
		"%s: %q is not a clean relative path", field, p)
}

func relationName(r string) string {
	name, _, _ := strings.Cut(r, " ")
	return name
}

func subset(values, of []string) bool {
	for _, x := range values {
		if !slices.Contains(of, x) {
			return false
		}
	}
	return true
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
