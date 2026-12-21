// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package release reads and validates a node OS release spec: the hand-written
// statement of what a release contains. The spec carries no version and no
// snapshot ID; the git tag names the release and the lock pins what it resolved.
package release

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"reflect"
	"strings"

	yamlv3 "go.yaml.in/yaml/v3"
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
	// Bootloader maps each architecture to the boot packages the installer adds.
	Bootloader map[string][]string `json:"bootloader"`
	// Pointer is rendered into the pointer package; absent until a release ships one.
	Pointer  *Pointer `json:"pointer,omitempty"`
	Packages Packages `json:"packages"`
	// Metapackages maps a group to its Depends. Each renders nvke-node-<group>,
	// and the base depends on every group without listing it.
	Metapackages map[string][]string `json:"metapackages,omitempty"`
	Patch        Patch               `json:"patch"`
	Verify       Verify              `json:"verify"`
	Layouts      []Layout            `json:"layouts"`
	// KernelTools maps an architecture to the packages that carry its kernel's
	// tools (perf, cpupower, turbostat), which the kernel metapackage does not
	// depend on. The base depends on them beside the kernel; optional.
	KernelTools map[string][]string `json:"kernelTools,omitempty"`
}

// Inputs are where a release's packages come from.
type Inputs struct {
	Ubuntu  Ubuntu   `json:"ubuntu"`
	Mirrors []Mirror `json:"mirrors,omitempty"`
	Local   []Local  `json:"local,omitempty"`
	// Locks are component locks, referenced rather than re-resolved.
	Locks []string `json:"locks,omitempty"`
	// Prefer names the packages an input may take from the Ubuntu archive.
	// Lock fails on any other name two sources both provide.
	Prefer []Preference `json:"prefer,omitempty"`
}

// Preference lets one input win a name collision, for the listed names only.
type Preference struct {
	// Source is an input as a lock origin names it: mirror/<name>,
	// local/<name> or lock/<package directory>.
	Source   string   `json:"source"`
	Packages []string `json:"packages"`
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

// LockSource is the origin of a component lock directory, such as
// lock/doca-ovs for os-image/packages/doca-ovs/lock.
func LockSource(dir string) string { return "lock/" + path.Base(path.Dir(dir)) }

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

// Parse decodes and validates a spec. Unknown, duplicate and wrongly cased
// fields are rejected, as is a second YAML document.
func Parse(data []byte) (*Release, error) {
	if err := singleDocument(data); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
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
	// encoding/json matches field names case-insensitively, so check exact names first.
	var raw any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := exactFields(raw, reflect.TypeFor[Release](), ""); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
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

// singleDocument rejects input holding more than one YAML document.
func singleDocument(data []byte) error {
	dec := yamlv3.NewDecoder(bytes.NewReader(data))
	var doc yamlv3.Node
	if err := dec.Decode(&doc); err != nil {
		return err
	}
	if err := dec.Decode(&doc); !errors.Is(err, io.EOF) {
		return errors.New("a spec is a single YAML document")
	}
	return nil
}

// exactFields walks decoded YAML alongside t and rejects any object key that
// is not one of the struct's json names, spelled exactly.
func exactFields(v any, t reflect.Type, path string) error {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Struct:
		m, ok := v.(map[string]any)
		if !ok {
			return nil // a type mismatch is left to the strict decode
		}
		fields := map[string]reflect.Type{}
		for i := range t.NumField() {
			f := t.Field(i)
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			fields[name] = f.Type
		}
		for _, k := range sortedKeys(m) {
			ft, ok := fields[k]
			if !ok {
				return fmt.Errorf("unknown field %q", path+k)
			}
			if err := exactFields(m[k], ft, path+k+"."); err != nil {
				return err
			}
		}
	case reflect.Slice:
		items, _ := v.([]any)
		for i, item := range items {
			if err := exactFields(item, t.Elem(), fmt.Sprintf("%s[%d].", strings.TrimSuffix(path, "."), i)); err != nil {
				return err
			}
		}
	case reflect.Map:
		m, _ := v.(map[string]any)
		for _, k := range sortedKeys(m) {
			if err := exactFields(m[k], t.Elem(), path+k+"."); err != nil {
				return err
			}
		}
	}
	return nil
}
