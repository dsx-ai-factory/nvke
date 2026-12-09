// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package lock resolves a release spec into its lock. Resolution itself sits
// behind Resolver, so apt can be replaced; this package builds the requests,
// merges the answers and applies the spec's rules to them.
package lock

import "context"

// Source is one apt input to a resolution.
type Source struct {
	// Origin is what the lock records for packages from this source: ubuntu,
	// mirror/<name>, local/<name>, lock/<dir> or render.
	Origin string
	// Archive sources: URI, suites and components, verified with SignedBy.
	URI        string
	Suites     []string
	Components []string
	SignedBy   string
	// Flat sources carry their Packages stanzas instead of a URI.
	Stanzas []string
	// Pin names the packages this source wins over every other one.
	Pin []string
}

// Flat reports whether s is a flat repository built from stanzas.
func (s Source) Flat() bool { return s.URI == "" }

// Resolved is one package apt chose.
type Resolved struct {
	Name, Arch, Version string
	Origin              string
	Size                int64
	SHA256, Filename    string
	// Also lists the other origins that provide a package of this name.
	Also []string
}

// Resolver opens an apt view of a set of sources for one architecture.
type Resolver interface {
	Open(ctx context.Context, arch string, sources []Source) (Session, error)
}

// Session answers install requests against one set of sources.
type Session interface {
	// Version is the resolver's version, such as 3.2.1 for apt.
	Version() string
	// Required lists the archive's Essential and Priority: required packages.
	Required() []string
	// Names lists the packages an origin provides.
	Names(origin string) []string
	// Resolve returns the closure apt installs for names on an empty system.
	Resolve(ctx context.Context, names []string) ([]Resolved, error)
	Close() error
}
