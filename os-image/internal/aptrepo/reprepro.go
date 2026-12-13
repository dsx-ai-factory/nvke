// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package aptrepo

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/dsx-ai-factory/nvke/os-image/internal/runner"
)

// Reprepro is the Engine that drives reprepro. Its root receives the
// repository alone, dists/ and pool/; reprepro's configuration, database and
// every other directory it keeps live in a private directory that Close
// removes. Its distribution has the Suite's Codename, Architectures and
// Components and nothing else, so reprepro neither signs the Release file nor
// gives it a Valid-Until. A Reprepro is not safe for concurrent use.
type Reprepro struct {
	run   runner.Runner
	root  string
	suite Suite
	// state is the private directory.
	state string
	// held maps each component to the debs it holds, by Package.
	held map[string]map[string][]Deb
	// spent, when not empty, says why the Reprepro is used up.
	spent  string
	closed bool
}

var _ Engine = (*Reprepro)(nil)

// NewReprepro returns a Reprepro that builds suite under root. root must be an
// existing, empty directory. The Codename must be a single path element, there
// must be at least one architecture and one component, and no name may be
// empty or hold white space. A refusal is an error that does not wrap
// ErrInvalidInput, and it leaves nothing behind. Close the Reprepro when done
// with it.
func NewReprepro(run runner.Runner, root string, suite Suite) (*Reprepro, error) {
	if err := checkSuite(suite); err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("finding the repository root %s: %w", root, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, fmt.Errorf("checking the repository root: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("repository root %s is not a directory", root)
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return nil, fmt.Errorf("checking the repository root: %w", err)
	}
	if len(entries) > 0 {
		return nil, fmt.Errorf("repository root %s is not empty", root)
	}

	state, err := os.MkdirTemp("", "nvke-reprepro-")
	if err != nil {
		return nil, fmt.Errorf("making reprepro's private directory: %w", err)
	}
	distributions := fmt.Sprintf("Codename: %s\nArchitectures: %s\nComponents: %s\n",
		suite.Codename, strings.Join(suite.Architectures, " "), strings.Join(suite.Components, " "))
	conf := filepath.Join(state, "conf")
	err = os.Mkdir(conf, 0o755)
	if err == nil {
		err = os.WriteFile(filepath.Join(conf, "distributions"), []byte(distributions), 0o644)
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("writing reprepro's configuration: %w", err), os.RemoveAll(state))
	}
	return &Reprepro{
		run:  run,
		root: abs,
		suite: Suite{
			Codename:      suite.Codename,
			Architectures: slices.Clone(suite.Architectures),
			Components:    slices.Clone(suite.Components),
		},
		state: state,
		held:  map[string]map[string][]Deb{},
	}, nil
}

// checkSuite returns why NewReprepro refuses suite, or nil.
func checkSuite(suite Suite) error {
	c := suite.Codename
	switch {
	case c == "" || c == "." || c == ".." || strings.Contains(c, "/"):
		return fmt.Errorf("codename %q is not a single path element", c)
	case len(suite.Architectures) == 0:
		return errors.New("the suite has no architecture")
	case len(suite.Components) == 0:
		return errors.New("the suite has no component")
	}
	for _, name := range slices.Concat([]string{c}, suite.Architectures, suite.Components) {
		if name == "" || strings.ContainsFunc(name, unicode.IsSpace) {
			return fmt.Errorf("suite name %q is empty or holds white space", name)
		}
	}
	return nil
}

// Add follows Engine's rules, then includes each deb with reprepro. The tool
// refuses a deb when reprepro's include of it exits non-zero: reprepro
// refuses, for example, a deb with no Section or Priority, a Path it cannot
// open, or a file whose Architecture is not the suite's. reprepro's exit
// status does not tell those from a host failure during that include, such as
// a full disk, so that is reported as a refused deb too. Add then removes the
// debs this call already included and returns an error wrapping
// ErrInvalidInput that names the deb's Path and quotes reprepro. That removal
// trusts each Deb's Package and Architecture to match its file. Any other
// failure of reprepro, such as a missing program, a cancelled ctx or a
// reprepro killed by a signal, is not an input error, and it uses the Reprepro
// up, since what it holds is then unknown.
func (r *Reprepro) Add(ctx context.Context, component string, debs ...Deb) error {
	if r.spent != "" {
		return fmt.Errorf("adding to component %s: the reprepro engine is %s", component, r.spent)
	}
	if !slices.Contains(r.suite.Components, component) {
		return fmt.Errorf("%w: component %s is not one of %v", ErrInvalidInput, component, r.suite.Components)
	}
	held := r.held[component]
	adding := map[string][]Deb{}
	for _, d := range debs {
		if d.Architecture != "all" && !slices.Contains(r.suite.Architectures, d.Architecture) {
			return fmt.Errorf("%w: %s: architecture %s is neither all nor one of %v",
				ErrInvalidInput, d.Path, d.Architecture, r.suite.Architectures)
		}
		for _, prev := range slices.Concat(held[d.Package], adding[d.Package]) {
			if clash(prev, d) {
				return fmt.Errorf("%w: %s (%s) and %s (%s) both hold package %s in component %s",
					ErrInvalidInput, prev.Path, prev.Architecture, d.Path, d.Architecture, d.Package, component)
			}
		}
		adding[d.Package] = append(adding[d.Package], d)
	}

	for i, d := range debs {
		// Exports wait for Publish: include and export cannot share a command.
		err := r.reprepro(ctx, "--export=never", "-C", component, "--", "includedeb", r.suite.Codename, d.Path)
		if err == nil {
			continue
		}
		// Only an exit status is reprepro's answer. A signal, such as the
		// kernel's OOM kill, stopped the include partway.
		var exit *exec.ExitError
		if !errors.As(err, &exit) || !exit.Exited() {
			r.spent = "unusable after a failed Add"
			return fmt.Errorf("adding %s to component %s: %w", d.Path, component, err)
		}
		refused := fmt.Errorf("%w: reprepro refused %s: %w", ErrInvalidInput, d.Path, err)
		if i == 0 {
			return refused
		}
		// No deb clashes with another, so no architecture's index held any of
		// these packages before this call. An "all" deb sits in every
		// architecture's index, and a remove with no -A takes it from all of
		// them; reprepro's -A all would find nothing to remove.
		byArch := map[string][]string{}
		for _, prev := range debs[:i] {
			byArch[prev.Architecture] = append(byArch[prev.Architecture], prev.Package)
		}
		for _, arch := range slices.Sorted(maps.Keys(byArch)) {
			args := []string{"--export=never", "-C", component}
			if arch != "all" {
				args = append(args, "-A", arch)
			}
			args = append(args, "--", "remove", r.suite.Codename)
			if err := r.reprepro(ctx, append(args, byArch[arch]...)...); err != nil {
				r.spent = "unusable after a failed Add"
				return fmt.Errorf("removing what the Add refused for %s had included: %w", d.Path, err)
			}
		}
		return refused
	}
	if r.held[component] == nil {
		r.held[component] = map[string][]Deb{}
	}
	for name, ds := range adding {
		r.held[component][name] = append(r.held[component][name], ds...)
	}
	return nil
}

// clash reports whether a and b may not share a component: the same Package
// for the same architecture, where an "all" deb is in every architecture.
func clash(a, b Deb) bool {
	return a.Package == b.Package && (a.Architecture == b.Architecture || a.Architecture == "all" || b.Architecture == "all")
}

// Publish follows Engine's rules. It exports the repository with reprepro,
// signs root/dists/<codename>/Release, byte for byte, with signer.Sign, and
// writes the two results beside it as InRelease and Release.gpg, mode 0644.
// When signing fails, neither file is written.
func (r *Reprepro) Publish(ctx context.Context, signer Signer) error {
	if r.spent != "" {
		return fmt.Errorf("publishing: the reprepro engine is %s", r.spent)
	}
	r.spent = "already published"
	if err := r.reprepro(ctx, "--", "export", r.suite.Codename); err != nil {
		return fmt.Errorf("exporting the repository: %w", err)
	}
	dist := filepath.Join(r.root, "dists", r.suite.Codename)
	release, err := os.ReadFile(filepath.Join(dist, "Release"))
	if err != nil {
		return fmt.Errorf("reading the Release file: %w", err)
	}
	inRelease, releaseGPG, err := signer.Sign(ctx, release)
	if err != nil {
		return fmt.Errorf("signing the Release file: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dist, "InRelease"), inRelease, 0o644); err != nil {
		return fmt.Errorf("writing InRelease: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dist, "Release.gpg"), releaseGPG, 0o644); err != nil {
		return fmt.Errorf("writing Release.gpg: %w", err)
	}
	return nil
}

// Close uses the Reprepro up and removes the private directory. A second Close
// does nothing.
func (r *Reprepro) Close() error {
	if r.closed {
		return nil
	}
	r.closed, r.spent = true, "closed"
	if err := os.RemoveAll(r.state); err != nil {
		return fmt.Errorf("removing reprepro's private directory: %w", err)
	}
	return nil
}

// reprepro runs reprepro on the private directory and the root.
func (r *Reprepro) reprepro(ctx context.Context, args ...string) error {
	_, err := r.run.Run(ctx, runner.Cmd{
		Name: "reprepro",
		Args: append([]string{"--basedir", r.state, "--confdir", filepath.Join(r.state, "conf"), "--outdir", r.root}, args...),
		Env:  toolEnv(),
	})
	return err
}
