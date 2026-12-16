// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package apt resolves with apt-get in a scratch root: its own sources, an
// empty dpkg status and only the requested architecture. It runs where apt-get
// is, which for a lock is the target series' image.
package apt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	oserr "github.com/dsx-ai-factory/nvke/os-image/internal/errors"
	"github.com/dsx-ai-factory/nvke/os-image/internal/lock"
	"github.com/dsx-ai-factory/nvke/os-image/internal/runner"
)

// Resolver runs apt-get from PATH.
type Resolver struct {
	// Run runs apt-get; nil is runner.Exec.
	Run runner.Runner
	// Client fetches InRelease to tell an expired snapshot from an outage.
	Client *http.Client
}

var _ lock.Resolver = Resolver{}

// Open writes a scratch root for sources and runs apt-get update in it.
func (r Resolver) Open(ctx context.Context, arch string, sources []lock.Source) (lock.Session, error) {
	run := r.Run
	if run == nil {
		run = runner.Exec{}
	}
	version, err := run.Run(ctx, runner.Cmd{Name: "apt-get", Args: []string{"--version"}})
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return nil, oserr.New(oserr.CodeUnsupported, "apt-get is not on PATH; nvke-os lock runs in the target series' image (make -C os-image lock)")
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case err != nil:
		return nil, oserr.Wrap(oserr.CodeInternal, err, "reading apt's version")
	}
	root, err := os.MkdirTemp("", "nvke-os-lock-")
	if err != nil {
		return nil, oserr.Wrap(oserr.CodeInternal, err, "creating the scratch root")
	}
	s := &session{run: run, root: root, arch: arch, origins: map[string]string{}, pinned: map[string]string{}}
	if f := strings.Fields(string(version)); len(f) > 1 {
		s.version = f[1]
	}
	if err := s.write(sources); err != nil {
		_ = s.Close()
		return nil, oserr.Wrap(oserr.CodeInternal, err, "writing the scratch root")
	}
	// Any failed fetch fails the update, or apt would resolve without that source.
	if out, err := s.apt(ctx, "apt-get", "update", "--error-on=any"); err != nil {
		_ = s.Close()
		return nil, r.updateError(ctx, sources, out, err)
	}
	if err := s.load(); err != nil {
		_ = s.Close()
		return nil, oserr.Wrap(oserr.CodeInternal, err, "reading apt's lists")
	}
	return s, nil
}

// updateError tells an expired Ubuntu snapshot (404 or 410 on its InRelease)
// from any other failure.
func (r Resolver) updateError(ctx context.Context, sources []lock.Source, out []byte, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	client := r.Client
	if client == nil {
		client = http.DefaultClient
	}
	// The probe only explains apt's failure, so it must not outlast it.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for _, s := range sources {
		if s.Origin != "ubuntu" || !strings.HasPrefix(s.URI, "http") {
			continue
		}
		url := s.URI + "/dists/" + s.Suites[0] + "/InRelease"
		req, rerr := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
		if rerr != nil {
			continue
		}
		resp, rerr := client.Do(req)
		if rerr != nil {
			return oserr.Wrap(oserr.CodeUnavailable, err, "apt-get update failed, and fetching %s failed too (%v):\n%s", url, rerr, tail(out))
		}
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
			return oserr.New(oserr.CodeSnapshotExpired,
				"%s answers %d: the snapshot is gone (snapshot.ubuntu.com keeps them for at least two years); move to a newer one with --snapshot", url, resp.StatusCode)
		}
	}
	return oserr.Wrap(oserr.CodeUnavailable, err, "apt-get update failed:\n%s", tail(out))
}

type session struct {
	run                 runner.Runner
	root, arch, version string
	// origins maps the start of a list file's name to its source's origin.
	origins map[string]string
	// pinned maps a package name to the origin pinned to win it.
	pinned map[string]string
	// pkgs maps a package name to every stanza that provides it.
	pkgs     map[string][]entry
	required []string
}

type entry struct {
	version, arch, origin string
	size                  int64
	sha256, filename      string
}

func (s *session) Version() string { return s.version }

func (s *session) Required() []string { return s.required }

func (s *session) Names(origin string) []string {
	var out []string
	for name, entries := range s.pkgs {
		if slices.ContainsFunc(entries, func(e entry) bool { return e.origin == origin }) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

func (s *session) Close() error { return os.RemoveAll(s.root) }

// write lays out sources, pins and the empty status under the scratch root.
func (s *session) write(sources []lock.Source) error {
	for _, d := range []string{"etc/apt/sources.list.d", "etc/apt/preferences.d", "etc/apt/apt.conf.d", "var/lib/apt/lists/partial", "var/cache/apt/archives/partial", "var/lib/dpkg", "repos"} {
		if err := os.MkdirAll(filepath.Join(s.root, d), 0o755); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(s.root, "var/lib/dpkg/status"), nil, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(s.root, "apt.conf"), []byte(s.config()), 0o644); err != nil {
		return err
	}
	var list, prefs bytes.Buffer
	for i, src := range sources {
		uri := src.URI
		if src.Flat() {
			dir := filepath.Join(s.root, "repos", strconv.Itoa(i))
			if err := writeFlat(dir, src); err != nil {
				return err
			}
			uri = "file:" + dir
			fmt.Fprintf(&list, "Types: deb\nURIs: %s\nSuites: ./\nTrusted: yes\n\n", uri)
		} else {
			fmt.Fprintf(&list, "Types: deb\nURIs: %s\nSuites: %s\n", uri, strings.Join(src.Suites, " "))
			if len(src.Components) > 0 {
				fmt.Fprintf(&list, "Components: %s\n", strings.Join(src.Components, " "))
			}
			if src.SignedBy != "" {
				fmt.Fprintf(&list, "Signed-By: %s\n", src.SignedBy)
			} else {
				fmt.Fprintf(&list, "Trusted: yes\n")
			}
			list.WriteString("\n")
		}
		s.origins[listPrefix(uri)] = src.Origin
		for _, n := range src.Pin {
			s.pinned[n] = src.Origin
		}
		if len(src.Pin) > 0 {
			fmt.Fprintf(&prefs, "Package: %s\nPin: release o=%s\nPin-Priority: 990\n\n", strings.Join(src.Pin, " "), releaseOrigin(src.Origin))
		}
	}
	if err := os.WriteFile(filepath.Join(s.root, "etc/apt/sources.list.d/nvke.sources"), list.Bytes(), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(s.root, "etc/apt/preferences.d/nvke"), prefs.Bytes(), 0o644)
}

// releaseOrigin is the Origin a flat repository's Release file carries, so a
// pin can name it.
func releaseOrigin(origin string) string { return "nvke-" + strings.ReplaceAll(origin, "/", "-") }

// writeFlat writes a flat repository: its Packages and a Release that names
// the origin and hashes Packages, which apt checks even for a trusted source.
func writeFlat(dir string, src lock.Source) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var pkgs bytes.Buffer
	for _, st := range src.Stanzas {
		pkgs.WriteString(strings.TrimRight(st, "\n") + "\n\n")
	}
	if err := os.WriteFile(filepath.Join(dir, "Packages"), pkgs.Bytes(), 0o644); err != nil {
		return err
	}
	sum := sha256.Sum256(pkgs.Bytes())
	o := releaseOrigin(src.Origin)
	release := fmt.Sprintf("Origin: %s\nLabel: %s\nSuite: nvke\nCodename: nvke\nDate: Thu, 01 Jan 1970 00:00:00 UTC\nSHA256:\n %s %d Packages\n",
		o, o, hex.EncodeToString(sum[:]), pkgs.Len())
	return os.WriteFile(filepath.Join(dir, "Release"), []byte(release), 0o644)
}

// listPrefix is how apt names list files for uri (URItoFileName): the URI
// without its scheme, quoted, then every slash an underscore.
func listPrefix(uri string) string {
	if _, rest, ok := strings.Cut(uri, "://"); ok {
		uri = rest
	} else {
		uri = strings.TrimPrefix(uri, "file:")
	}
	return strings.ReplaceAll(quote(strings.TrimSuffix(uri, "/")), "/", "_") + "_"
}

// quote is apt's QuoteString with URItoFileName's bad set.
func quote(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c >= 0x7f || strings.IndexByte(`\|{}[]<>"^~_=!@#$%&*`, c) >= 0 {
			fmt.Fprintf(&b, "%%%02x", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// config is the whole of apt's configuration for a session. APT_CONFIG is
// read before Dir::Etc::Parts, so pointing Parts and Main into the scratch
// root keeps the image's own apt.conf.d (such as Docker's gzipped indexes)
// out of the answer.
func (s *session) config() string {
	return fmt.Sprintf(`Dir "%[1]s/";
Dir::Etc::Main "apt.conf";
Dir::Etc::Parts "apt.conf.d";
Dir::State::status "%[1]s/var/lib/dpkg/status";
APT::Architecture "%[2]s";
APT::Architectures { "%[2]s"; };
APT::Install-Recommends "true";
APT::Install-Suggests "false";
Acquire::Languages "none";
Acquire::Check-Valid-Until "false";
Acquire::Retries "5";
Acquire::https::CaInfo "/etc/ssl/certs/ca-certificates.crt";
APT::Sandbox::User "root";
Debug::NoLocking "true";
`, s.root, s.arch)
}

// apt runs an apt command against the scratch root.
func (s *session) apt(ctx context.Context, name string, args ...string) ([]byte, error) {
	return s.run.Run(ctx, runner.Cmd{
		Name: name, Args: append([]string{"-q"}, args...),
		Env: append(os.Environ(), "APT_CONFIG="+filepath.Join(s.root, "apt.conf"), "DEBIAN_FRONTEND=noninteractive", "LC_ALL=C"),
	})
}

// load indexes every Packages list apt fetched.
func (s *session) load() error {
	lists := filepath.Join(s.root, "var/lib/apt/lists")
	files, err := os.ReadDir(lists)
	if err != nil {
		return err
	}
	s.pkgs = map[string][]entry{}
	required := map[string]bool{}
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), "_Packages") {
			continue
		}
		origin := s.originOf(f.Name())
		if origin == "" {
			return fmt.Errorf("list %s matches no source", f.Name())
		}
		data, err := os.ReadFile(filepath.Join(lists, f.Name()))
		if err != nil {
			return err
		}
		for st := range strings.SplitSeq(string(data), "\n\n") {
			name := lock.Field(st, "Package")
			if name == "" {
				continue
			}
			size, _ := strconv.ParseInt(lock.Field(st, "Size"), 10, 64)
			s.pkgs[name] = append(s.pkgs[name], entry{
				version: lock.Field(st, "Version"), arch: lock.Field(st, "Architecture"), origin: origin,
				size: size, sha256: lock.Field(st, "SHA256"), filename: lock.Field(st, "Filename"),
			})
			if origin == "ubuntu" && (lock.Field(st, "Essential") == "yes" || lock.Field(st, "Priority") == "required") {
				required[name] = true
			}
		}
	}
	for n := range required {
		s.required = append(s.required, n)
	}
	slices.Sort(s.required)
	return nil
}

// originOf finds the source a list file belongs to, by the longest prefix.
func (s *session) originOf(list string) string {
	best, origin := 0, ""
	for prefix, o := range s.origins {
		if strings.HasPrefix(list, prefix) && len(prefix) > best {
			best, origin = len(prefix), o
		}
	}
	return origin
}

// inst matches apt-get -s's "Inst name [old] (version release [arch])".
var inst = regexp.MustCompile(`^Inst (\S+) (?:\[[^\]]*\] )?\((\S+) .*\[(\S+)\]\)`)

func (s *session) Resolve(ctx context.Context, names []string) ([]lock.Resolved, error) {
	out, err := s.apt(ctx, "apt-get", append([]string{"install", "-s", "-y"}, names...)...)
	if err != nil {
		// A killed apt also exits with an error; that is the cancellation.
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil, oserr.Wrap(oserr.CodeLockUnresolvable, err, "apt cannot install the request:\n%s", tail(out))
		}
		return nil, oserr.Wrap(oserr.CodeInternal, err, "running apt-get")
	}
	insts, err := parseInst(out)
	if err != nil {
		return nil, err
	}
	var got []lock.Resolved
	for _, m := range insts {
		r, err := s.lookup(m[0], m[1], m[2])
		if err != nil {
			return nil, err
		}
		got = append(got, r)
	}
	return got, nil
}

// parseInst returns each Inst line's name, version and architecture. A line
// in a format it doesn't know fails, rather than drop a package silently.
func parseInst(out []byte) ([][3]string, error) {
	var got [][3]string
	for line := range strings.SplitSeq(string(out), "\n") {
		if !strings.HasPrefix(line, "Inst ") {
			continue
		}
		m := inst.FindStringSubmatch(line)
		if m == nil {
			return nil, oserr.New(oserr.CodeInternal, "cannot parse apt-get's line %q", line)
		}
		got = append(got, [3]string{m[1], m[2], m[3]})
	}
	return got, nil
}

// lookup finds the stanza apt chose and every other origin with the name.
func (s *session) lookup(name, version, arch string) (lock.Resolved, error) {
	// apt's choice between equal versions is the pinned origin's.
	var chosen *entry
	others := map[string]bool{}
	for i, e := range s.pkgs[name] {
		if e.version == version && e.arch == arch && (chosen == nil || e.origin == s.pinned[name]) {
			chosen = &s.pkgs[name][i]
		}
	}
	if chosen == nil {
		return lock.Resolved{}, oserr.New(oserr.CodeInternal, "apt chose %s %s (%s), which no list holds", name, version, arch)
	}
	for _, e := range s.pkgs[name] {
		if e.origin != chosen.origin && (e.arch == arch || e.arch == "all" || arch == "all") {
			others[e.origin] = true
		}
	}
	r := lock.Resolved{
		Name: name, Arch: arch, Version: version, Origin: chosen.origin,
		Size: chosen.size, SHA256: chosen.sha256, Filename: chosen.filename,
	}
	for o := range others {
		r.Also = append(r.Also, o)
	}
	slices.Sort(r.Also)
	return r, nil
}

// tail keeps the end of apt's output, where its reason is.
func tail(out []byte) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) > 25 {
		lines = lines[len(lines)-25:]
	}
	return strings.Join(lines, "\n")
}
