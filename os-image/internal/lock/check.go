// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package lock

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"

	oserr "github.com/dsx-ai-factory/nvke/os-image/internal/errors"
	"github.com/dsx-ai-factory/nvke/os-image/internal/release"
)

// Check proves committed reproduces: the spec and component locks it was
// resolved from are unchanged, and resolving again at its pinned snapshot
// gives the same bytes. o's archive and snapshot are taken from committed;
// o.Image must match committed's resolver, or the bytes differ.
func Check(ctx context.Context, spec *release.Release, o Options, committed *release.Lock) error {
	digest, err := release.SpecDigest(spec)
	if err != nil {
		return oserr.Wrap(oserr.CodeInternal, err, "digesting the spec")
	}
	if digest != committed.Metadata.Spec {
		return oserr.New(oserr.CodeLockStale, "the spec changed since the lock was written; run nvke-os lock")
	}
	files, err := ComponentFiles(o.Root, spec.Spec.Inputs.Locks)
	if err != nil {
		return err
	}
	if moved := diffFiles(committed.Inputs.Locks, files); len(moved) > 0 {
		return oserr.New(oserr.CodeInputMoved, "component lock files changed since the lock was written; run nvke-os lock:\n%s", strings.Join(moved, "\n"))
	}
	// Every architecture, whatever --arch says: a partial lock is never done.
	for _, arch := range spec.Spec.Architectures {
		if len(committed.Packages[arch]) == 0 {
			return oserr.New(oserr.CodeLockStale, "the lock has no %s packages; relock %s", arch, arch)
		}
	}
	o.Archive, o.Snapshot = committed.Inputs.Ubuntu.Archive, committed.Inputs.Ubuntu.Snapshot
	fresh, err := Resolve(ctx, spec, o)
	if err != nil {
		return err
	}
	if len(o.Archs) > 0 {
		committed = only(committed, o.Archs)
	}
	var want, got bytes.Buffer
	if err := release.WriteLock(&want, committed); err != nil {
		return oserr.Wrap(oserr.CodeLockSchema, err, "writing the committed lock")
	}
	if err := release.WriteLock(&got, fresh); err != nil {
		return oserr.Wrap(oserr.CodeInternal, err, "writing the fresh lock")
	}
	if bytes.Equal(want.Bytes(), got.Bytes()) {
		return nil
	}
	return oserr.New(oserr.CodeLockStale, "resolving again gives a different lock; run nvke-os lock:\n%s", strings.Join(Diff(committed, fresh), "\n"))
}

// only is l with just archs' packages.
func only(l *release.Lock, archs []string) *release.Lock {
	out := *l
	out.Packages = map[string][]release.LockedPackage{}
	for _, arch := range archs {
		if pkgs, ok := l.Packages[arch]; ok {
			out.Packages[arch] = pkgs
		}
	}
	return &out
}

func diffFiles(want, got []release.LockedFile) []string {
	w, g := map[string]string{}, map[string]string{}
	for _, f := range want {
		w[f.Path] = f.SHA256
	}
	for _, f := range got {
		g[f.Path] = f.SHA256
	}
	var out []string
	for p, sum := range w {
		switch now, ok := g[p]; {
		case !ok:
			out = append(out, "  removed "+p)
		case now != sum:
			out = append(out, "  changed "+p)
		}
	}
	for p := range g {
		if _, ok := w[p]; !ok {
			out = append(out, "  added "+p)
		}
	}
	slices.Sort(out)
	return out
}

// Diff reports how b differs from a, one line per package or header field.
func Diff(a, b *release.Lock) []string {
	var out []string
	if a.Metadata.Resolver != b.Metadata.Resolver {
		out = append(out, fmt.Sprintf("  resolver %+v -> %+v", a.Metadata.Resolver, b.Metadata.Resolver))
	}
	archs := map[string]bool{}
	for arch := range a.Packages {
		archs[arch] = true
	}
	for arch := range b.Packages {
		archs[arch] = true
	}
	for _, arch := range sortedKeys(archs) {
		was, now := byKey(a.Packages[arch]), byKey(b.Packages[arch])
		keys := map[string]bool{}
		for k := range was {
			keys[k] = true
		}
		for k := range now {
			keys[k] = true
		}
		for _, k := range sortedKeys(keys) {
			p, inA := was[k]
			q, inB := now[k]
			switch {
			case !inB:
				out = append(out, fmt.Sprintf("  %s: removed %s %s", arch, k, p.Version))
			case !inA:
				out = append(out, fmt.Sprintf("  %s: added %s %s", arch, k, q.Version))
			default:
				if d := fieldDiff(p, q); d != "" {
					out = append(out, fmt.Sprintf("  %s: %s %s", arch, k, d))
				}
			}
		}
	}
	return out
}

func fieldDiff(a, b release.LockedPackage) string {
	var parts []string
	add := func(field, x, y string) {
		if x != y {
			parts = append(parts, fmt.Sprintf("%s %q -> %q", field, x, y))
		}
	}
	add("version", a.Version, b.Version)
	add("origin", a.Origin, b.Origin)
	add("component", a.Component, b.Component)
	add("stream", a.Stream, b.Stream)
	add("layouts", strings.Join(a.Layouts, ","), strings.Join(b.Layouts, ","))
	add("sha256", a.SHA256, b.SHA256)
	add("filename", a.Filename, b.Filename)
	if a.Size != b.Size {
		parts = append(parts, fmt.Sprintf("size %d -> %d", a.Size, b.Size))
	}
	return strings.Join(parts, ", ")
}

func byKey(pkgs []release.LockedPackage) map[string]release.LockedPackage {
	out := make(map[string]release.LockedPackage, len(pkgs))
	for _, p := range pkgs {
		out[p.Name+":"+p.Arch] = p
	}
	return out
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
