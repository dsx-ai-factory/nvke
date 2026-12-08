// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package release reads and validates a node OS release spec: the hand-written
// statement of what a release contains. The spec carries no version and no
// snapshot ID; the git tag names the release and the lock pins what it resolved.
package release

import (
	"errors"
	"fmt"
	"os"

	"sigs.k8s.io/yaml"
)

// APIVersion and Kind identify a release spec. A new APIVersion is a new schema.
const (
	APIVersion = "nvke.dev/v1"
	Kind       = "Release"
)

// ErrInvalid reports a spec that does not parse or does not validate.
var ErrInvalid = errors.New("invalid release spec")

// Release is a release spec.
type Release struct {
	APIVersion string   `json:"apiVersion"`
	Kind       string   `json:"kind"`
	Metadata   Metadata `json:"metadata"`
	Spec       Spec     `json:"spec"`
}

// Metadata names the release and its Ubuntu series.
type Metadata struct {
	Name string `json:"name"`
	// Series is the Ubuntu codename, such as noble.
	Series string `json:"series"`
}

// Spec is a release's intent.
type Spec struct {
	Architectures []string `json:"architectures"`
	Inputs        Inputs   `json:"inputs"`
	// Kernel maps each architecture to its kernel package.
	Kernel map[string]string `json:"kernel"`
	// Pointer is rendered into the pointer package; absent until a release ships one.
	Pointer    *Pointer   `json:"pointer,omitempty"`
	Packages   Packages   `json:"packages"`
	Kubernetes Kubernetes `json:"kubernetes"`
	// Metapackages maps a group to its Depends. Each renders nvke-node-<group>,
	// and the base depends on every group without listing it.
	Metapackages map[string][]string `json:"metapackages,omitempty"`
	Patch        Patch               `json:"patch"`
	Verify       Verify              `json:"verify"`
	Layouts      []Layout            `json:"layouts"`
}

// Inputs are where a release's packages come from.
type Inputs struct {
	Ubuntu  Ubuntu   `json:"ubuntu"`
	Mirrors []Mirror `json:"mirrors,omitempty"`
	Local   []Local  `json:"local,omitempty"`
	// Locks are component locks, referenced rather than re-resolved.
	Locks []string `json:"locks,omitempty"`
}

// Ubuntu selects the archive's pockets and components.
type Ubuntu struct {
	Pockets    []string `json:"pockets"`
	Components []string `json:"components"`
}

// Mirror is a third-party apt input.
type Mirror struct {
	Name    string `json:"name"`
	URL     string `json:"url"`
	Suite   string `json:"suite"`
	Keyring string `json:"keyring"`
}

// Local is a directory of debs built from the release's commit.
type Local struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// Pointer is the content of the pointer package.
type Pointer struct {
	Name    string         `json:"name"`
	Sources PointerSources `json:"sources"`
	Pins    []Pin          `json:"pins,omitempty"`
	Keys    Keys           `json:"keys"`
	Apt     Apt            `json:"apt"`
}

// PointerSources is the apt source the pointer package writes.
type PointerSources struct {
	MirrorList string   `json:"mirrorList"`
	Components []string `json:"components"`
}

// Pin sets the apt priority of one of the pointer's components.
type Pin struct {
	Component string `json:"component"`
	Priority  int    `json:"priority"`
}

// Keys are the repository signing keys a node trusts.
type Keys struct {
	Current string `json:"current"`
	Next    string `json:"next,omitempty"`
}

// Apt holds the apt settings the pointer package writes.
type Apt struct {
	InstallRecommends bool `json:"installRecommends"`
	CheckValidUntil   bool `json:"checkValidUntil"`
	CheckDate         bool `json:"checkDate"`
}

// Packages are rendered into the base metapackage and its virtual components.
type Packages struct {
	Base       Base                 `json:"base"`
	Components map[string]Component `json:"components,omitempty"`
}

// Base is the metapackage whose closure is the OS.
type Base struct {
	Name      string   `json:"name"`
	Depends   []string `json:"depends"`
	Conflicts []string `json:"conflicts,omitempty"`
}

// Component is a piece behind a virtual name that a downstream can replace.
type Component struct {
	Provides     string   `json:"provides"`
	Default      string   `json:"default"`
	Alternatives []string `json:"alternatives,omitempty"`
}

// Kubernetes is the catalog of streams and CNI debs; the base depends on none of it.
type Kubernetes struct {
	Streams []string `json:"streams"`
	// CNI maps a CNI to its streams.
	CNI map[string][]string `json:"cni,omitempty"`
}

// Patch lists the packages only a full release may move.
type Patch struct {
	Exclude []string `json:"exclude,omitempty"`
}

// Verify is how a manifest is compared with the lock.
type Verify struct {
	ForeignPackages string   `json:"foreignPackages"`
	AllowForeign    []string `json:"allowForeign,omitempty"`
	// Components adds sets the lock does not hold, by policy.
	Components map[string]string `json:"components,omitempty"`
}

// Layout is a disk and boot profile, with the packages only it installs.
type Layout struct {
	Name    string   `json:"name"`
	Depends []string `json:"depends,omitempty"`
}

// Load reads, parses and validates the spec at path.
func Load(path string) (*Release, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	r, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return r, nil
}

// Parse decodes and validates a spec. Unknown and duplicate fields are rejected.
func Parse(data []byte) (*Release, error) {
	var head struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
	}
	if err := yaml.Unmarshal(data, &head); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if head.APIVersion != APIVersion || head.Kind != Kind {
		return nil, fmt.Errorf("%w: want apiVersion %s and kind %s, got %q and %q",
			ErrInvalid, APIVersion, Kind, head.APIVersion, head.Kind)
	}
	var r Release
	if err := yaml.UnmarshalStrict(data, &r); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return &r, nil
}
