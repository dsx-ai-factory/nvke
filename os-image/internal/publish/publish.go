// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package publish builds the node image's signed local apt repository from the
// debs a build produced. The main component holds every deb that is not part
// of the Kubernetes catalog, and the kubernetes component holds the catalog
// that package catalog selects from the stream locks. Publish takes every side
// effect it has beyond its own files as input: the programs it runs, the
// engine that builds the repository and the signer that signs it.
package publish

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dsx-ai-factory/nvke/os-image/internal/aptrepo"
	"github.com/dsx-ai-factory/nvke/os-image/internal/catalog"
	"github.com/dsx-ai-factory/nvke/os-image/internal/release"
	"github.com/dsx-ai-factory/nvke/os-image/internal/runner"
)

// KeyringName is the file in the repository's root that holds the public key
// its signatures verify against.
const KeyringName = "nvke-archive-keyring.gpg"

// mainComponent holds every deb outside the Kubernetes catalog.
const mainComponent = "main"

// calicoManifestsPrefix starts the Package of the catalog deb that the main
// component also holds.
const calicoManifestsPrefix = "nvke-cni-calico-manifests-"

// controlFields are the control fields read from each deb, in the order
// dpkg-deb is asked for them.
var controlFields = []string{"Package", "Version", "Architecture"}

// SuiteName returns the suite, and the codename, of the repository for an
// image version.
func SuiteName(version string) string {
	return "nvke-" + version
}

// Deps are Publish's side effects.
type Deps struct {
	// Run runs dpkg-deb.
	Run runner.Runner
	// NewEngine returns the engine that builds suite under root.
	NewEngine func(root string, suite aptrepo.Suite) (aptrepo.Engine, error)
	// NewSigner returns a signer with a key of its own. Publish calls it once
	// per run.
	NewSigner func(ctx context.Context) (aptrepo.Signer, error)
	// Log receives progress. Nil logs to slog.Default().
	Log *slog.Logger
	// HTTP fetches locked Ubuntu debs. Nil is http.DefaultClient.
	HTTP *http.Client
	// RetryWait is the first wait between fetch attempts; it doubles each
	// time. Zero is a second.
	RetryWait time.Duration
	// Stall is how long a fetch waits for headers, or between body reads,
	// before it retries. Zero is a minute.
	Stall time.Duration
}

// Options say what to publish and where.
type Options struct {
	// Debs is the directory holding the built debs, Out the repository to
	// create, Version the image version, Arch the one architecture, and
	// PackagesDir the directory holding the stream locks.
	Debs, Out, Version, Arch, PackagesDir string
	// Streams selects the Kubernetes catalog's streams.
	Streams catalog.Streams
	// Lock, when set, makes main exactly the lock's set for Arch: the debs in
	// Debs it lists, each a version the lock allows, and every Ubuntu package
	// it lists, fetched from its snapshot and checked against its sha256.
	Lock *release.Lock
	// Cache keeps fetched Ubuntu debs by sha256 across runs. Empty fetches
	// into a directory beside Out that is removed at the end.
	Cache string
}

// Result is a published repository.
type Result struct {
	// Suite is the codename, Out the repository as Options gave it, and
	// Keyring the public key file in it.
	Suite, Out, Keyring string
	// Components holds the debs of each component, sorted by Package.
	Components map[string][]aptrepo.Deb
}

// Publish creates the signed apt repository Out from the debs in Debs.
//
// It reads each regular file named *.deb directly in Debs, and no other, with
// dpkg-deb, selects the Kubernetes catalog from those debs with
// catalog.Collect, and builds the suite SuiteName(Version) with the components
// main and kubernetes for Arch. The kubernetes component holds the catalog;
// main holds every other deb and the catalog's Calico manifests debs. The
// engine decides which debs it refuses. Publish signs the suite with a new
// signer and writes the signer's public key to KeyringName in Out.
//
// The repository is built in a staging directory beside Out, its directories
// made 0755 and its files 0644, then renamed to Out. Out's parent must be a
// directory and Out must not exist; Publish checks both before it reads a
// deb. On failure nothing is left at Out or beside it. The engine and the
// signer are closed before Publish returns, whenever they implement
// io.Closer, and a failure to close fails the run.
//
// With Lock, main is exactly the lock's set for Arch (see Options.Lock): a deb
// in Debs the lock does not list is left out, and a locked package that is
// neither in Debs nor from Ubuntu fails as input. A deb of ours wins over a
// locked Ubuntu package of the same name. A deb that is not the lock's wraps
// ErrChecksum, and an archive that stays down ErrUnavailable.
//
// An error wraps aptrepo.ErrInvalidInput when the input is at fault: Out's
// parent is missing, is not a directory or cannot be checked, Out exists or
// cannot be checked, Debs is missing or holds no deb, dpkg-deb cannot read a
// deb, catalog.Collect refuses the debs (the error wraps its error as well),
// or the engine refuses a deb. A missing program, a done ctx and every other
// failure are returned wrapped, and not as input errors.
func Publish(ctx context.Context, deps Deps, opts Options) (Result, error) {
	if opts.Streams.WithoutCalico && len(opts.Streams.Calico) > 0 {
		return Result{}, fmt.Errorf("%w: Calico streams cannot be selected with Calico excluded", aptrepo.ErrInvalidInput)
	}
	if opts.Streams.WithoutCalico && opts.Lock != nil {
		for _, pkg := range opts.Lock.Packages[opts.Arch] {
			if catalog.IsCalico(pkg.Name) {
				return Result{}, fmt.Errorf("%w: Calico excluded but lock contains %s", aptrepo.ErrInvalidInput, pkg.Name)
			}
		}
	}
	log := deps.Log
	if log == nil {
		log = slog.Default()
	}
	out := filepath.Clean(opts.Out)
	if err := checkParent(out); err != nil {
		return Result{}, err
	}
	if err := checkAbsent(out); err != nil {
		return Result{}, err
	}

	log.InfoContext(ctx, "reading debs", "dir", opts.Debs)
	debs, err := readDebs(ctx, deps.Run, opts.Debs)
	if err != nil {
		return Result{}, err
	}
	components, err := split(debs, opts)
	if err != nil {
		return Result{}, err
	}
	if opts.Lock != nil {
		dir := opts.Cache
		if dir == "" {
			if dir, err = os.MkdirTemp(filepath.Dir(out), ".nvke-publish-fetch-"); err != nil {
				return Result{}, fmt.Errorf("making the fetch directory beside %s: %w", out, err)
			}
			defer os.RemoveAll(dir)
		} else if err := os.MkdirAll(dir, 0o755); err != nil {
			return Result{}, fmt.Errorf("%w: making the cache: %w", aptrepo.ErrInvalidInput, err)
		}
		components[mainComponent], err = locked(ctx, deps, log, opts, components[mainComponent], dir)
		if err != nil {
			return Result{}, err
		}
	}
	suite := aptrepo.Suite{
		Codename:      SuiteName(opts.Version),
		Architectures: []string{opts.Arch},
		Components:    []string{mainComponent, catalog.Component},
	}

	staging, err := os.MkdirTemp(filepath.Dir(out), ".nvke-publish-")
	if err != nil {
		return Result{}, fmt.Errorf("making the staging directory beside %s: %w", out, err)
	}
	log.InfoContext(ctx, "building the repository", "suite", suite.Codename, "staging", staging,
		mainComponent, len(components[mainComponent]), catalog.Component, len(components[catalog.Component]))
	err = build(ctx, deps, staging, suite, components)
	if err == nil {
		err = setModes(staging)
	}
	if err == nil {
		// Out may have appeared during the run. Refuse it as the first check
		// does: os.Rename fails on it too, but not as an input error.
		err = checkAbsent(out)
	}
	if err == nil {
		err = os.Rename(staging, out)
	}
	if err != nil {
		if rmErr := os.RemoveAll(staging); rmErr != nil {
			err = errors.Join(err, fmt.Errorf("removing the staging directory: %w", rmErr))
		}
		return Result{}, err
	}
	log.InfoContext(ctx, "published the repository", "suite", suite.Codename, "out", opts.Out)
	return Result{
		Suite:      suite.Codename,
		Out:        opts.Out,
		Keyring:    filepath.Join(opts.Out, KeyringName),
		Components: components,
	}, nil
}

// checkParent refuses an out whose parent is missing, is not a directory or
// cannot be checked.
func checkParent(out string) error {
	parent := filepath.Dir(out)
	info, err := os.Stat(parent)
	switch {
	case err != nil:
		return fmt.Errorf("%w: checking the parent of %s: %w", aptrepo.ErrInvalidInput, out, err)
	case !info.IsDir():
		return fmt.Errorf("%w: the parent of %s, %s, is not a directory", aptrepo.ErrInvalidInput, out, parent)
	default:
		return nil
	}
}

// checkAbsent refuses an out that exists, a symlink among them, or that it
// cannot check.
func checkAbsent(out string) error {
	_, err := os.Lstat(out)
	switch {
	case err == nil:
		return fmt.Errorf("%w: %s already exists", aptrepo.ErrInvalidInput, out)
	case errors.Is(err, fs.ErrNotExist):
		return nil
	default:
		return fmt.Errorf("%w: checking %s: %w", aptrepo.ErrInvalidInput, out, err)
	}
}

// readDebs reads the control fields of every regular *.deb file directly in
// dir, in name order.
func readDebs(ctx context.Context, run runner.Runner, dir string) ([]aptrepo.Deb, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("%w: reading the debs directory: %w", aptrepo.ErrInvalidInput, err)
	}
	var debs []aptrepo.Deb
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".deb") {
			continue
		}
		d, err := readDeb(ctx, run, filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		debs = append(debs, d)
	}
	if len(debs) == 0 {
		return nil, fmt.Errorf("%w: %s holds no .deb file", aptrepo.ErrInvalidInput, dir)
	}
	return debs, nil
}

// readDeb reads path's control fields with dpkg-deb.
func readDeb(ctx context.Context, run runner.Runner, path string) (aptrepo.Deb, error) {
	output, err := run.Run(ctx, runner.Cmd{Name: "dpkg-deb", Args: append([]string{"--field", path}, controlFields...)})
	// Only dpkg-deb's exit status says the file is at fault. A missing
	// dpkg-deb, a cancelled ctx or a signal is the host's failure.
	var exit *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exit) && exit.Exited() && ctx.Err() == nil:
		return aptrepo.Deb{}, fmt.Errorf("%w: dpkg-deb cannot read %s: %w", aptrepo.ErrInvalidInput, path, err)
	default:
		return aptrepo.Deb{}, fmt.Errorf("reading %s: %w", path, err)
	}
	fields := map[string]string{}
	for line := range strings.Lines(string(output)) {
		if name, value, ok := strings.Cut(line, ":"); ok {
			fields[name] = strings.TrimSpace(value)
		}
	}
	for _, name := range controlFields {
		if fields[name] == "" {
			return aptrepo.Deb{}, fmt.Errorf("%w: %s has no %s field", aptrepo.ErrInvalidInput, path, name)
		}
	}
	return aptrepo.Deb{Path: path, Package: fields["Package"], Version: fields["Version"], Architecture: fields["Architecture"]}, nil
}

// split sorts debs into the two components, each sorted by Package.
func split(debs []aptrepo.Deb, opts Options) (map[string][]aptrepo.Deb, error) {
	selected := make([]catalog.Deb, 0, len(debs))
	for _, d := range debs {
		selected = append(selected, catalog.Deb{Path: d.Path, Package: d.Package, Architecture: d.Architecture})
	}
	entries, err := catalog.Collect(opts.PackagesDir, opts.Arch, opts.Streams, selected)
	if err != nil {
		return nil, fmt.Errorf("%w: selecting the Kubernetes catalog: %w", aptrepo.ErrInvalidInput, err)
	}
	inCatalog := map[string]bool{}
	for _, e := range entries {
		inCatalog[e.Path] = true
	}
	components := map[string][]aptrepo.Deb{mainComponent: {}, catalog.Component: {}}
	for _, d := range debs {
		if inCatalog[d.Path] {
			components[catalog.Component] = append(components[catalog.Component], d)
		}
		if !inCatalog[d.Path] || strings.HasPrefix(d.Package, calicoManifestsPrefix) {
			components[mainComponent] = append(components[mainComponent], d)
		}
	}
	for _, list := range components {
		slices.SortFunc(list, func(a, b aptrepo.Deb) int {
			return cmp.Or(cmp.Compare(a.Package, b.Package), cmp.Compare(a.Path, b.Path))
		})
	}
	return components, nil
}

// build publishes suite under root with a new signer and writes the signer's
// public key beside it, closing the engine and the signer before it returns.
func build(ctx context.Context, deps Deps, root string, suite aptrepo.Suite, components map[string][]aptrepo.Deb) (err error) {
	signer, err := deps.NewSigner(ctx)
	if err != nil {
		return fmt.Errorf("making the signing key: %w", err)
	}
	defer closeInto(&err, signer, "signer")
	engine, err := deps.NewEngine(root, suite)
	if err != nil {
		return fmt.Errorf("starting the repository engine: %w", err)
	}
	defer closeInto(&err, engine, "repository engine")

	for _, component := range suite.Components {
		if err := engine.Add(ctx, component, components[component]...); err != nil {
			return fmt.Errorf("adding debs to component %s: %w", component, err)
		}
	}
	if err := engine.Publish(ctx, signer); err != nil {
		return fmt.Errorf("publishing the repository: %w", err)
	}
	key, err := signer.PublicKey(ctx)
	if err != nil {
		return fmt.Errorf("reading the public key: %w", err)
	}
	if err := os.WriteFile(filepath.Join(root, KeyringName), key, 0o644); err != nil {
		return fmt.Errorf("writing the keyring: %w", err)
	}
	return nil
}

// closeInto closes v when it implements io.Closer, joining a failure to *err.
func closeInto(err *error, v any, what string) {
	c, ok := v.(io.Closer)
	if !ok {
		return
	}
	if closeErr := c.Close(); closeErr != nil {
		*err = errors.Join(*err, fmt.Errorf("closing the %s: %w", what, closeErr))
	}
}

// setModes makes root and every directory under it 0755, and every file
// 0644. It changes no symlink, nor what one points to.
func setModes(root string) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			err = os.Chmod(path, 0o755)
		case d.Type().IsRegular():
			err = os.Chmod(path, 0o644)
		}
		if err != nil {
			return fmt.Errorf("setting the mode of %s: %w", path, err)
		}
		return nil
	})
}
