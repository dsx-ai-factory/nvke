// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package oscli

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/urfave/cli/v2"

	oserr "github.com/dsx-ai-factory/nvke/os-image/internal/errors"
	"github.com/dsx-ai-factory/nvke/os-image/internal/lock"
	"github.com/dsx-ai-factory/nvke/os-image/internal/lock/apt"
	"github.com/dsx-ai-factory/nvke/os-image/internal/release"
	"github.com/dsx-ai-factory/nvke/os-image/internal/runner"
)

// LockCommand resolves a release spec with apt and writes its lock, or with
// --check proves the committed lock still reproduces. It is build-only.
func LockCommand() *cli.Command {
	return &cli.Command{
		Name:  "lock",
		Usage: "resolve a release spec into its lock, or check the committed one",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "spec", Usage: "release spec, such as os-image/release/26.04.yaml (required)"},
			&cli.StringFlag{Name: "root", Value: ".", Usage: "repository root the spec's paths are relative to"},
			&cli.StringFlag{Name: "out", Usage: "lock to write or check (default: <spec>.lock.yaml beside the spec)"},
			&cli.StringFlag{Name: "snapshot", Usage: "Ubuntu snapshot ID (default: the committed lock's)"},
			&cli.StringFlag{Name: "archive", Usage: "snapshot service base URL (default: the committed lock's, else " + lock.DefaultArchive + ")"},
			&cli.StringSliceFlag{Name: "debs", Usage: "origin=dir of built debs, such as local/nvke=out/debs; repeat for each input"},
			&cli.StringFlag{Name: "resolver-image", EnvVars: []string{"NVKE_OS_RESOLVER_IMAGE"}, Usage: "digest-pinned image apt runs in (required)"},
			&cli.StringSliceFlag{Name: "arch", Usage: "resolve only this architecture, keeping the committed lock's others; repeatable"},
			&cli.BoolFlag{Name: "check", Usage: "fail unless resolving again reproduces the committed lock"},
			&cli.StringSliceFlag{Name: "merge", Usage: "arch=lock: write --out from per-architecture relocks instead of resolving; repeat for each architecture"},
		},
		Action: runLock,
	}
}

func runLock(c *cli.Context) error {
	specPath := c.String("spec")
	if specPath == "" {
		return oserr.New(oserr.CodeUsage, "--spec is required")
	}
	if c.IsSet("merge") {
		return runLockMerge(c, specPath)
	}
	image := c.String("resolver-image")
	if image == "" {
		return oserr.New(oserr.CodeUsage, "--resolver-image is required: the digest-pinned image apt runs in")
	}
	spec, err := release.Load(specPath)
	if err != nil {
		return oserr.Wrap(oserr.CodeUsage, err, "loading the spec")
	}
	out := c.String("out")
	if out == "" {
		out = strings.TrimSuffix(specPath, ".yaml") + ".lock.yaml"
	}
	committed, err := readLock(out)
	if err != nil {
		return err
	}
	debs, err := indexDebs(c)
	if err != nil {
		return err
	}
	o := lock.Options{
		Root: c.String("root"), Archive: lock.DefaultArchive, Snapshot: c.String("snapshot"),
		Debs: debs, Resolver: apt.Resolver{Run: runner.Exec{}}, Image: image, Archs: c.StringSlice("arch"),
	}

	if c.Bool("check") {
		if c.IsSet("snapshot") || c.IsSet("archive") {
			return oserr.New(oserr.CodeUsage, "--snapshot and --archive have no effect with --check, which uses the committed lock's")
		}
		if committed == nil {
			return oserr.New(oserr.CodeLockStale, "%s does not exist; run nvke-os lock", out)
		}
		if err := lock.Check(c.Context, spec, o, committed); err != nil {
			return err
		}
		_, err := fmt.Fprintf(c.App.Writer, "%s reproduces\n", out)
		return err
	}

	if committed != nil {
		o.Archive = committed.Inputs.Ubuntu.Archive
		if o.Snapshot == "" {
			o.Snapshot = committed.Inputs.Ubuntu.Snapshot
		}
	}
	if c.IsSet("archive") {
		o.Archive = c.String("archive")
	}
	if o.Snapshot == "" {
		return oserr.New(oserr.CodeUsage, "--snapshot is required: %s has no committed lock to take it from", specPath)
	}
	fresh, err := lock.Resolve(c.Context, spec, o)
	if err != nil {
		return err
	}
	l, kept, missing, err := lock.Merge(spec, committed, fresh)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := release.WriteLock(&buf, l); err != nil {
		return oserr.Wrap(oserr.CodeInternal, err, "writing the lock")
	}
	if err := writeFile(out, buf.Bytes()); err != nil {
		return oserr.Wrap(oserr.CodeInternal, err, "writing %s", out)
	}
	for _, arch := range kept {
		fmt.Fprintf(c.App.ErrWriter, "kept the committed %s packages, resolved from the same inputs\n", arch)
	}
	// A partial lock fails the gate, so the author must finish it first.
	for _, arch := range missing {
		fmt.Fprintf(c.App.ErrWriter, "%s has no %s packages yet: relock %s on its own host before committing it\n", out, arch, arch)
	}
	var counts []string
	for _, arch := range spec.Spec.Architectures {
		if pkgs, ok := fresh.Packages[arch]; ok {
			counts = append(counts, fmt.Sprintf("%d %s", len(pkgs), arch))
		}
	}
	_, err = fmt.Fprintf(c.App.Writer, "wrote %s: %s packages\n", out, strings.Join(counts, ", "))
	return err
}

// runLockMerge writes the lock from per-architecture relocks, each resolved on
// its own host, without resolving anything itself.
func runLockMerge(c *cli.Context, specPath string) error {
	for _, f := range []string{"check", "debs", "arch", "snapshot", "archive"} {
		if c.IsSet(f) {
			return oserr.New(oserr.CodeUsage, "--%s has no effect with --merge", f)
		}
	}
	spec, err := release.Load(specPath)
	if err != nil {
		return oserr.Wrap(oserr.CodeUsage, err, "loading the spec")
	}
	paths := map[string]string{}
	for _, arg := range c.StringSlice("merge") {
		arch, path, ok := strings.Cut(arg, "=")
		if !ok || arch == "" || path == "" {
			return oserr.New(oserr.CodeUsage, "--merge %q: want arch=lock, such as arm64=out/26.04.lock.yaml", arg)
		}
		if _, dup := paths[arch]; dup {
			return oserr.New(oserr.CodeUsage, "--merge names %s twice", arch)
		}
		paths[arch] = path
	}
	parts := map[string]*release.Lock{}
	for arch, path := range paths {
		l, err := readLock(path)
		if err != nil {
			return err
		}
		if l == nil {
			return oserr.New(oserr.CodeInputMissing, "%s does not exist", path)
		}
		parts[arch] = l
	}
	l, err := lock.Combine(spec, parts)
	if err != nil {
		return err
	}
	out := c.String("out")
	if out == "" {
		out = strings.TrimSuffix(specPath, ".yaml") + ".lock.yaml"
	}
	var buf bytes.Buffer
	if err := release.WriteLock(&buf, l); err != nil {
		return oserr.Wrap(oserr.CodeInternal, err, "writing the lock")
	}
	if err := writeFile(out, buf.Bytes()); err != nil {
		return oserr.Wrap(oserr.CodeInternal, err, "writing %s", out)
	}
	var counts []string
	for _, arch := range spec.Spec.Architectures {
		counts = append(counts, fmt.Sprintf("%d %s", len(l.Packages[arch]), arch))
	}
	_, err = fmt.Fprintf(c.App.Writer, "wrote %s: %s packages\n", out, strings.Join(counts, ", "))
	return err
}

// readLock reads the committed lock at path, or nil when there is none.
func readLock(path string) (*release.Lock, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, oserr.Wrap(oserr.CodeInternal, err, "reading %s", path)
	}
	l, err := release.ParseLockStrict(data)
	if err != nil {
		return nil, oserr.Wrap(oserr.CodeLockSchema, err, "%s", path)
	}
	if l.Seal != nil {
		return nil, oserr.New(oserr.CodeLockSchema, "%s is sealed; a committed lock never is", path)
	}
	return l, nil
}

// writeFile replaces path only once the new content is on disk.
func writeFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func indexDebs(c *cli.Context) (map[string][]string, error) {
	out := map[string][]string{}
	for _, arg := range c.StringSlice("debs") {
		origin, dir, ok := strings.Cut(arg, "=")
		if !ok || origin == "" || dir == "" {
			return nil, oserr.New(oserr.CodeUsage, "--debs %q: want origin=dir, such as local/nvke=out/debs", arg)
		}
		stanzas, err := apt.IndexDebs(c.Context, runner.Exec{}, filepath.Clean(dir))
		if err != nil {
			return nil, err
		}
		out[origin] = append(out[origin], stanzas...)
	}
	return out, nil
}
