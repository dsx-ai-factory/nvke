// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"bufio"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"sigs.k8s.io/yaml"
)

// LockKind identifies a lock. It shares APIVersion with the spec.
const LockKind = "Lock"

// ErrInvalidLock reports a lock that does not parse or does not validate.
var ErrInvalidLock = errors.New("invalid release lock")

// Lock is apt's answer for a spec, per architecture. The format is described
// in os-image/docs/release-lock.md.
type Lock struct {
	APIVersion string       `json:"apiVersion"`
	Kind       string       `json:"kind"`
	Metadata   LockMetadata `json:"metadata"`
	Inputs     LockInputs   `json:"inputs"`
	// Packages maps each target architecture to its packages, sorted by name then arch.
	Packages map[string][]LockedPackage `json:"packages"`
	// Seal is set only on the copy publish writes into the signed tree.
	Seal *Seal `json:"seal,omitempty"`
}

// LockMetadata ties a lock to its spec and resolver.
type LockMetadata struct {
	Name   string `json:"name"`
	Series string `json:"series"`
	// Spec is SpecDigest of the spec the lock was resolved from.
	Spec     string       `json:"spec"`
	Resolver LockResolver `json:"resolver"`
}

// LockResolver is what produced the answer.
type LockResolver struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Image   string `json:"image,omitempty"`
}

// LockInputs are the pinned sources.
type LockInputs struct {
	Ubuntu  LockedSnapshot `json:"ubuntu"`
	Mirrors []LockedMirror `json:"mirrors,omitempty"`
	Locks   []LockedFile   `json:"locks,omitempty"`
}

// LockedSnapshot is the Ubuntu archive at one snapshot.
type LockedSnapshot struct {
	Archive  string `json:"archive"`
	Snapshot string `json:"snapshot"`
}

// LockedMirror is a third-party source pinned by its InRelease digest.
type LockedMirror struct {
	Name      string `json:"name"`
	URL       string `json:"url"`
	Suite     string `json:"suite"`
	InRelease string `json:"inRelease"`
}

// LockedFile is a component lock file, referenced rather than re-resolved.
type LockedFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

// LockedPackage is one package apt chose. Version, Size and SHA256 are empty
// where the origin does not pin them until the lock is sealed.
type LockedPackage struct {
	Name      string   `json:"name"`
	Arch      string   `json:"arch"`
	Version   string   `json:"version,omitempty"`
	Origin    string   `json:"origin"`
	Component string   `json:"component,omitempty"`
	Layouts   []string `json:"layouts,omitempty"`
	Stream    string   `json:"stream,omitempty"`
	Size      int64    `json:"size,omitempty"`
	SHA256    string   `json:"sha256,omitempty"`
	Filename  string   `json:"filename,omitempty"`
}

// Seal is the release a published lock belongs to.
type Seal struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
}

var (
	hexSHA256   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	gitCommit   = regexp.MustCompile(`^[0-9a-f]{40}$`)
	pinnedImage = regexp.MustCompile(`^[a-z0-9][a-z0-9./_:-]*@sha256:[0-9a-f]{64}$`)
	snapshotID  = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z$`)
	origin      = regexp.MustCompile(`^(ubuntu|render|(mirror|lock|local)/[a-z0-9][a-z0-9-]*)$`)
	lockStream  = regexp.MustCompile(`^(kubernetes|calico|ovn)/(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	debVersion  = regexp.MustCompile(`^([0-9]+:)?[0-9][A-Za-z0-9.+~-]*$`)
	plainScalar = regexp.MustCompile(`^[a-z][a-z0-9./_+-]*$`)
)

// SpecDigest is the sha256 of the spec's canonical JSON, so edits to comments
// and layout do not force a relock.
func SpecDigest(r *Release) (string, error) {
	data, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// ParseLock decodes a lock for reading. Fields a newer v1 lock adds are
// ignored, so an older reader keeps working; only a new major is refused.
func ParseLock(data []byte) (*Lock, error) {
	if err := lockHead(data); err != nil {
		return nil, err
	}
	var l Lock
	if err := yaml.Unmarshal(data, &l); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidLock, err)
	}
	return &l, nil
}

// ParseLockStrict decodes and validates a lock as `nvke-os lock` writes it.
// Unknown and wrongly cased fields are rejected, as is a second document.
func ParseLockStrict(data []byte) (*Lock, error) {
	if err := singleDocument(data); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidLock, err)
	}
	if err := lockHead(data); err != nil {
		return nil, err
	}
	var raw any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidLock, err)
	}
	if err := exactFields(raw, reflect.TypeFor[Lock](), ""); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidLock, err)
	}
	var l Lock
	if err := yaml.UnmarshalStrict(data, &l); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidLock, err)
	}
	if err := l.Validate(); err != nil {
		return nil, err
	}
	return &l, nil
}

func lockHead(data []byte) error {
	var head struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
	}
	if err := yaml.Unmarshal(data, &head); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidLock, err)
	}
	if head.APIVersion != APIVersion || head.Kind != LockKind {
		return fmt.Errorf("%w: want apiVersion %s and kind %s, got %q and %q",
			ErrInvalidLock, APIVersion, LockKind, head.APIVersion, head.Kind)
	}
	return nil
}

// Validate reports every problem in the lock, joined, wrapping ErrInvalidLock.
func (l *Lock) Validate() error {
	v := &validator{}
	v.check(l.APIVersion == APIVersion, "apiVersion: want %s", APIVersion)
	v.check(l.Kind == LockKind, "kind: want %s", LockKind)
	m := &l.Metadata
	v.check(debName.MatchString(m.Name), "metadata.name: %q is not a package name", m.Name)
	_, known := SeriesVersion[m.Series]
	v.check(known, "metadata.series: %q is not a known series", m.Series)
	v.check(strings.HasPrefix(m.Spec, "sha256:") && hexSHA256.MatchString(strings.TrimPrefix(m.Spec, "sha256:")),
		"metadata.spec: want sha256:<64 hex>, got %q", m.Spec)
	v.check(m.Resolver.Name != "" && m.Resolver.Version != "", "metadata.resolver: name and version are required")
	v.check(pinnedImage.MatchString(m.Resolver.Image), "metadata.resolver.image: %q is not pinned by digest", m.Resolver.Image)

	in := &l.Inputs
	v.check(strings.HasPrefix(in.Ubuntu.Archive, "https://"), "inputs.ubuntu.archive: %q is not an https URL", in.Ubuntu.Archive)
	v.check(snapshotID.MatchString(in.Ubuntu.Snapshot), "inputs.ubuntu.snapshot: %q is not a snapshot ID", in.Ubuntu.Snapshot)
	for i, mr := range in.Mirrors {
		f := fmt.Sprintf("inputs.mirrors[%d]", i)
		v.check(group.MatchString(mr.Name), "%s.name: %q is not a name", f, mr.Name)
		v.check(strings.HasPrefix(mr.URL, "https://"), "%s.url: %q is not an https URL", f, mr.URL)
		v.check(mr.Suite != "", "%s.suite: required", f)
		v.check(hexSHA256.MatchString(mr.InRelease), "%s.inRelease: want 64 hex", f)
	}
	paths := make([]string, len(in.Locks))
	for i, lf := range in.Locks {
		paths[i] = lf.Path
		v.relPath(fmt.Sprintf("inputs.locks[%d].path", i), lf.Path)
		v.check(hexSHA256.MatchString(lf.SHA256), "inputs.locks[%d].sha256: want 64 hex", i)
	}
	v.check(slices.IsSorted(paths) && len(slices.Compact(slices.Clone(paths))) == len(paths),
		"inputs.locks: paths must be sorted and unique")

	v.check(len(l.Packages) > 0, "packages: must not be empty")
	for _, arch := range sortedKeys(l.Packages) {
		v.check(arch == "amd64" || arch == "arm64", "packages: %q is not a target architecture", arch)
		v.lockedPackages(arch, l.Packages[arch], l.Seal != nil)
	}
	if l.Seal != nil {
		v.check(l.Seal.Version != "", "seal.version: required")
		v.check(gitCommit.MatchString(l.Seal.Commit), "seal.commit: %q is not a commit", l.Seal.Commit)
	}
	return v.errWrap(ErrInvalidLock)
}

func (v *validator) lockedPackages(arch string, pkgs []LockedPackage, sealed bool) {
	for i, p := range pkgs {
		f := fmt.Sprintf("packages.%s[%d]", arch, i)
		v.check(debName.MatchString(p.Name), "%s.name: %q is not a package name", f, p.Name)
		v.check(p.Arch == arch || p.Arch == "all", "%s.arch: want %s or all, got %q", f, arch, p.Arch)
		v.check(origin.MatchString(p.Origin), "%s.origin: %q is not an origin", f, p.Origin)
		if i > 0 {
			prev := pkgs[i-1]
			v.check(cmp.Or(cmp.Compare(prev.Name, p.Name), cmp.Compare(prev.Arch, p.Arch)) < 0,
				"%s: %s:%s is out of order or repeated", f, p.Name, p.Arch)
		}
		if p.Version != "" {
			v.check(debVersion.MatchString(p.Version), "%s.version: %q is not a Debian version", f, p.Version)
		}
		if p.SHA256 != "" {
			v.check(hexSHA256.MatchString(p.SHA256), "%s.sha256: want 64 hex", f)
		}
		v.check(p.Size >= 0, "%s.size: must not be negative", f)
		fetched := p.Origin == "ubuntu" || strings.HasPrefix(p.Origin, "mirror/")
		switch {
		case fetched || sealed:
			v.check(p.Version != "" && p.Size > 0 && p.SHA256 != "", "%s: %s needs version, size and sha256", f, p.Name)
		case strings.HasPrefix(p.Origin, "lock/"):
			v.check(p.Version != "", "%s: %s needs a version", f, p.Name)
		default:
			// Built from the commit: --check skips exactly these, so they carry nothing to skip.
			v.check(p.Version == "" && p.Size == 0 && p.SHA256 == "",
				"%s: %s is built from the commit and is named only until sealed", f, p.Name)
		}
		v.check(fetched == (p.Filename != ""), "%s.filename: set for ubuntu and mirror origins only", f)
		v.check(p.Component == "" || group.MatchString(p.Component), "%s.component: %q is not a name", f, p.Component)
		v.check((p.Stream != "") == (p.Component == "kubernetes"), "%s.stream: set for the kubernetes component only", f)
		if p.Stream != "" {
			v.check(lockStream.MatchString(p.Stream), "%s.stream: %q is not <kubernetes|calico|ovn>/<x.y.z>", f, p.Stream)
		}
		if p.Layouts != nil {
			v.check(len(p.Layouts) > 0 && slices.IsSorted(p.Layouts) && len(slices.Compact(slices.Clone(p.Layouts))) == len(p.Layouts),
				"%s.layouts: must be non-empty, sorted and unique", f)
		}
	}
}

// WriteLock writes l in its committed form: fixed key order, one package per
// line, and every version, digest and snapshot ID quoted so YAML 1.1 readers
// cannot turn them into numbers.
func WriteLock(w io.Writer, l *Lock) error {
	if err := l.Validate(); err != nil {
		return err
	}
	b := bufio.NewWriter(w)
	p := func(format string, args ...any) { fmt.Fprintf(b, format, args...) }
	p("# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.\n")
	p("# SPDX-License-Identifier: Apache-2.0\n")
	p("# Generated by `nvke-os lock`. Do not edit; CI runs `nvke-os lock --check`.\n")
	p("apiVersion: %s\nkind: %s\n", APIVersion, LockKind)
	m := l.Metadata
	p("metadata:\n  name: %s\n  series: %s\n  spec: %s\n", scalar(m.Name), scalar(m.Series), quote(m.Spec))
	p("  resolver: {%s}\n", fields("name", scalar(m.Resolver.Name), "version", quote(m.Resolver.Version), "image", quote(m.Resolver.Image)))
	p("inputs:\n  ubuntu:\n    archive: %s\n    snapshot: %s\n", quote(l.Inputs.Ubuntu.Archive), quote(l.Inputs.Ubuntu.Snapshot))
	if len(l.Inputs.Mirrors) > 0 {
		p("  mirrors:\n")
		for _, mr := range l.Inputs.Mirrors {
			p("    - {%s}\n", fields("name", scalar(mr.Name), "url", quote(mr.URL), "suite", quote(mr.Suite), "inRelease", quote(mr.InRelease)))
		}
	}
	if len(l.Inputs.Locks) > 0 {
		p("  locks:\n")
		for _, lf := range l.Inputs.Locks {
			p("    - {%s}\n", fields("path", scalar(lf.Path), "sha256", quote(lf.SHA256)))
		}
	}
	p("packages:\n")
	for _, arch := range sortedKeys(l.Packages) {
		p("  %s:\n", arch)
		for _, pk := range l.Packages[arch] {
			layouts := ""
			if len(pk.Layouts) > 0 {
				s := make([]string, len(pk.Layouts))
				for i, x := range pk.Layouts {
					s[i] = scalar(x)
				}
				layouts = "[" + strings.Join(s, ", ") + "]"
			}
			size := ""
			if pk.Size > 0 {
				size = strconv.FormatInt(pk.Size, 10)
			}
			p("    - {%s}\n", fields(
				"name", scalar(pk.Name), "arch", scalar(pk.Arch), "version", quoteOpt(pk.Version),
				"origin", scalar(pk.Origin), "component", scalarOpt(pk.Component), "layouts", layouts,
				"stream", scalarOpt(pk.Stream), "size", size, "sha256", quoteOpt(pk.SHA256),
				"filename", scalarOpt(pk.Filename),
			))
		}
	}
	if l.Seal != nil {
		p("seal: {%s}\n", fields("version", quote(l.Seal.Version), "commit", quote(l.Seal.Commit)))
	}
	return b.Flush()
}

// fields joins key/value pairs into a flow mapping body, skipping empty values.
func fields(kv ...string) string {
	var out []string
	for i := 0; i < len(kv); i += 2 {
		if kv[i+1] != "" {
			out = append(out, kv[i]+": "+kv[i+1])
		}
	}
	return strings.Join(out, ", ")
}

// quote double-quotes s; a JSON string is a valid YAML double-quoted scalar.
func quote(s string) string {
	q, _ := json.Marshal(s)
	return string(q)
}

func quoteOpt(s string) string {
	if s == "" {
		return ""
	}
	return quote(s)
}

// scalar leaves s bare when no YAML reader can mistake it for anything else.
func scalar(s string) string {
	switch strings.ToLower(s) {
	case "y", "n", "yes", "no", "on", "off", "true", "false", "null":
		return quote(s)
	}
	if plainScalar.MatchString(s) {
		return s
	}
	return quote(s)
}

func scalarOpt(s string) string {
	if s == "" {
		return ""
	}
	return scalar(s)
}
