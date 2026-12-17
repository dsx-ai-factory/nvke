// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package verify compares a dpkg manifest with a release lock as two sets of
// (name, architecture) pairs. It does not predict what apt would do: the lock
// is apt's own answer, so alternatives, virtual packages and Provides are
// already resolved into the concrete names the lock lists, and a manifest
// either holds those names or it does not.
package verify

import (
	"cmp"
	"errors"
	"fmt"
	"path"
	"slices"

	"github.com/dsx-ai-factory/nvke/os-image/internal/dpkg"
	"github.com/dsx-ai-factory/nvke/os-image/internal/release"
)

// ReportSchema versions the JSON report. A breaking change to its shape moves it.
const ReportSchema = "os.nvke.dev/verify-report/v1"

// Kind says how a package differs between the manifest and the lock.
type Kind string

// Finding kinds.
const (
	// KindMissing is a package the lock holds and the image does not.
	KindMissing Kind = "missing"
	// KindForeign is a package the image holds and the lock does not.
	KindForeign Kind = "foreign"
	// KindDrift is a package on both sides at different versions.
	KindDrift Kind = "drift"
	// KindIncomplete is a locked package dpkg holds in a state short of installed:
	// unpacked, half-configured, triggers pending or reinstall required.
	KindIncomplete Kind = "incomplete"
	// KindHeld is a locked package on hold. It is reported, not judged: a hold
	// is the administrator's request.
	KindHeld Kind = "held"
	// KindOtherLayout is a package the lock holds only for another disk layout
	// and the image carries. It is neither expected nor foreign, so it is its
	// own kind: a clean report must not hide it.
	KindOtherLayout Kind = "other-layout"
)

// Severity is how the spec's verify policy rates a finding.
type Severity string

// Severity values. Observe mode reports all of them and fails on none.
const (
	SeverityFail Severity = "fail"
	SeverityWarn Severity = "warn"
	SeverityInfo Severity = "info"
)

// Finding is one difference.
type Finding struct {
	Kind     Kind     `json:"kind"`
	Severity Severity `json:"severity"`
	Package  string   `json:"package"`
	Arch     string   `json:"arch,omitempty"`
	// Locked and Installed are the two versions; either may be empty.
	Locked    string `json:"locked,omitempty"`
	Installed string `json:"installed,omitempty"`
	// State is the dpkg status of the installed package, for incomplete and held.
	State string `json:"state,omitempty"`
	// Origin and Stream come from the lock entry.
	Origin string `json:"origin,omitempty"`
	Stream string `json:"stream,omitempty"`
	// Allowed marks a foreign package the spec's allowForeign lists.
	Allowed bool `json:"allowed,omitempty"`
}

// Summary counts findings by kind. Allowed foreign packages are counted under
// AllowedForeign and not under Foreign.
type Summary struct {
	Missing        int `json:"missing"`
	Foreign        int `json:"foreign"`
	AllowedForeign int `json:"allowedForeign"`
	Drift          int `json:"drift"`
	Incomplete     int `json:"incomplete"`
	Held           int `json:"held"`
	OtherLayout    int `json:"otherLayout"`
	// Expected is the size of the locked set the image was compared with, and
	// Installed the number of packages dpkg counts as present.
	Expected  int `json:"expected"`
	Installed int `json:"installed"`
}

// Report is the result of one comparison.
type Report struct {
	SchemaVersion string `json:"schemaVersion"`
	Lock          string `json:"lock"`
	Series        string `json:"series"`
	Snapshot      string `json:"snapshot"`
	Arch          string `json:"arch"`
	Layout        string `json:"layout,omitempty"`
	// Streams are the Kubernetes-component streams found installed, when the
	// policy checks the installed stream only.
	Streams []string `json:"streams,omitempty"`
	// Warnings are problems with the comparison itself, such as a lock that was
	// not resolved from the spec it is compared under.
	Warnings []string  `json:"warnings,omitempty"`
	Findings []Finding `json:"findings"`
	Summary  Summary   `json:"summary"`
}

// Options select what to compare and under which policy.
type Options struct {
	// Arch is the architecture whose lock list to use.
	Arch string
	// Layout restricts the expected set to the packages that layout installs.
	// Empty compares against every layout's packages.
	Layout string
	// Policy is the spec's verify policy. The zero value means fail on foreign
	// packages, allow none, and check the installed Kubernetes stream only.
	Policy *release.Verify
}

// ErrNoArch reports a lock that holds nothing for the requested architecture.
var ErrNoArch = errors.New("lock has no packages for the architecture")

// DefaultPolicy is what Compare uses when the caller has no spec: the policy
// both shipped specs state.
func DefaultPolicy() release.Verify {
	return release.Verify{ForeignPackages: "fail", Components: map[string]string{"kubernetes": "installed-stream"}}
}

type key struct{ name, arch string }

// Compare compares the manifest with the lock's packages for opts.Arch. It
// never fails on a difference: differences are the report.
func Compare(l *release.Lock, m dpkg.Manifest, opts Options) (*Report, error) {
	locked, ok := l.Packages[opts.Arch]
	if !ok || len(locked) == 0 {
		return nil, fmt.Errorf("%w %q", ErrNoArch, opts.Arch)
	}
	policy := DefaultPolicy()
	if opts.Policy != nil {
		policy = *opts.Policy
	}

	installed := map[key]dpkg.Package{}
	// dpkg can hold a half-installed package with no Architecture field. It
	// cannot be keyed by architecture, so a lock entry finds it by name: it is
	// then incomplete, not missing. One record answers one lock entry, so a lock
	// that lists the name under two architectures does not report it twice.
	noArch := map[string]dpkg.Package{}
	for _, p := range m.Packages {
		switch {
		case !p.Present():
		case p.Architecture == "":
			noArch[p.Name] = p
		default:
			installed[key{p.Name, p.Architecture}] = p
		}
	}
	lookup := func(k key) (dpkg.Package, bool) {
		if have, ok := installed[k]; ok {
			return have, true
		}
		have, ok := noArch[k.name]
		return have, ok
	}

	var inLayout []release.LockedPackage
	for _, p := range locked {
		if opts.Layout == "" || len(p.Layouts) == 0 || slices.Contains(p.Layouts, opts.Layout) {
			inLayout = append(inLayout, p)
		}
	}

	streams := installedStreams(inLayout, lookup)
	checkStream := policy.Components["kubernetes"] == "installed-stream"

	r := &Report{
		SchemaVersion: ReportSchema,
		Lock:          l.Metadata.Name,
		Series:        l.Metadata.Series,
		Snapshot:      l.Inputs.Ubuntu.Snapshot,
		Arch:          opts.Arch,
		Layout:        opts.Layout,
		Findings:      []Finding{},
	}
	if checkStream {
		r.Streams = streams
	}
	r.Summary.Installed = len(installed) + len(noArch)

	// The foreign test's known set is the expected packages plus those of a
	// Kubernetes stream this image does not carry: such a package is not foreign
	// if it turns up, only unexpected as missing. A package locked only for
	// another layout is not known: it is reported as other-layout.
	known := map[key]bool{}
	otherLayout := map[key]bool{}
	for _, p := range locked {
		k := key{p.Name, p.Arch}
		switch {
		case opts.Layout != "" && len(p.Layouts) > 0 && !slices.Contains(p.Layouts, opts.Layout):
			otherLayout[k] = true
		default:
			known[k] = true
		}
	}
	for k := range known {
		delete(otherLayout, k)
	}

	claimed := map[string]bool{}
	for _, p := range inLayout {
		if checkStream && p.Component == "kubernetes" && !slices.Contains(streams, p.Stream) {
			continue
		}
		r.Summary.Expected++
		have, present := installed[key{p.Name, p.Arch}]
		if n, ok := noArch[p.Name]; !present && ok && !claimed[p.Name] {
			have, present, claimed[p.Name] = n, true, true
		}
		if !present {
			r.add(Finding{
				Kind: KindMissing, Severity: SeverityFail, Package: p.Name, Arch: p.Arch,
				Locked: p.Version, Origin: p.Origin, Stream: p.Stream,
			})
			continue
		}
		if p.Version != "" && have.Version != p.Version {
			r.add(Finding{
				Kind: KindDrift, Severity: SeverityFail, Package: p.Name, Arch: p.Arch,
				Locked: p.Version, Installed: have.Version, Origin: p.Origin, Stream: p.Stream,
			})
		}
		if !have.Installed() {
			r.add(Finding{
				Kind: KindIncomplete, Severity: SeverityFail, Package: p.Name, Arch: p.Arch,
				Locked: p.Version, Installed: have.Version, State: have.Status.String(), Origin: p.Origin, Stream: p.Stream,
			})
		}
		if have.Held() {
			r.add(Finding{
				Kind: KindHeld, Severity: SeverityWarn, Package: p.Name, Arch: p.Arch,
				Locked: p.Version, Installed: have.Version, State: have.Status.String(), Origin: p.Origin, Stream: p.Stream,
			})
		}
	}

	// The records no lock entry claimed: keyed by architecture, and those with
	// none, which the known and other-layout rules then judge by name alone.
	extra := map[key]dpkg.Package{}
	for k, have := range installed {
		extra[k] = have
	}
	for name, have := range noArch {
		if !claimed[name] {
			extra[key{name, ""}] = have
		}
	}
	knownName, otherName := map[string]bool{}, map[string]bool{}
	for k := range known {
		knownName[k.name] = true
	}
	for k := range otherLayout {
		otherName[k.name] = true
	}
	for k, have := range extra {
		if known[k] || (k.arch == "" && knownName[k.name]) {
			continue
		}
		if otherLayout[k] || (k.arch == "" && otherName[k.name]) {
			r.add(Finding{Kind: KindOtherLayout, Severity: SeverityWarn, Package: k.name, Arch: k.arch, Installed: have.Version})
			continue
		}
		f := Finding{
			Kind: KindForeign, Severity: Severity(policy.ForeignPackages), Package: k.name, Arch: k.arch,
			Installed: have.Version,
		}
		if !have.Installed() {
			f.State = have.Status.String()
		}
		if allowed(policy.AllowForeign, k.name) {
			f.Allowed, f.Severity = true, SeverityInfo
		}
		r.add(f)
	}

	slices.SortFunc(r.Findings, func(a, b Finding) int {
		return cmp.Or(cmp.Compare(kindOrder(a.Kind), kindOrder(b.Kind)), cmp.Compare(a.Package, b.Package), cmp.Compare(a.Arch, b.Arch))
	})
	return r, nil
}

// installedStreams lists the Kubernetes-component streams with at least one
// package present: the streams the image carries, and so the ones it is held to.
func installedStreams(locked []release.LockedPackage, lookup func(key) (dpkg.Package, bool)) []string {
	var streams []string
	for _, p := range locked {
		if p.Component != "kubernetes" {
			continue
		}
		if _, ok := lookup(key{p.Name, p.Arch}); ok && !slices.Contains(streams, p.Stream) {
			streams = append(streams, p.Stream)
		}
	}
	slices.Sort(streams)
	return streams
}

func allowed(globs []string, name string) bool {
	return slices.ContainsFunc(globs, func(g string) bool {
		ok, err := path.Match(g, name)
		return err == nil && ok
	})
}

func kindOrder(k Kind) int {
	return slices.Index([]Kind{KindMissing, KindDrift, KindIncomplete, KindForeign, KindOtherLayout, KindHeld}, k)
}

func (r *Report) add(f Finding) {
	r.Findings = append(r.Findings, f)
	switch f.Kind {
	case KindMissing:
		r.Summary.Missing++
	case KindDrift:
		r.Summary.Drift++
	case KindIncomplete:
		r.Summary.Incomplete++
	case KindHeld:
		r.Summary.Held++
	case KindOtherLayout:
		r.Summary.OtherLayout++
	case KindForeign:
		if f.Allowed {
			r.Summary.AllowedForeign++
		} else {
			r.Summary.Foreign++
		}
	}
}

// Failing counts the findings the policy rates fail. Observe mode prints it
// and exits success; the gate in #2214 will exit on it.
func (r *Report) Failing() int {
	n := 0
	for _, f := range r.Findings {
		if f.Severity == SeverityFail {
			n++
		}
	}
	return n
}
