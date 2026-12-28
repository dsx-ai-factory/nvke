// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package oscli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/urfave/cli/v2"

	"github.com/dsx-ai-factory/nvke/os-image/internal/dpkg"
	oserr "github.com/dsx-ai-factory/nvke/os-image/internal/errors"
	"github.com/dsx-ai-factory/nvke/os-image/internal/release"
	"github.com/dsx-ai-factory/nvke/os-image/internal/verify"
)

// VerifyCommand compares the packages of an image root or this node with a
// release lock, and with --acquisitions matches the archives apt consumed with
// the lock by sha256 and size. It runs in observe mode: it reports missing, foreign and
// drifted packages and exits success whatever it finds. Only a run that cannot
// compare at all fails. The gate that turns findings into an exit status is a
// later change (#2214).
func VerifyCommand() *cli.Command {
	return &cli.Command{
		Name:  "verify",
		Usage: "compare an image root or this node with the lock, reporting drift without failing",
		Flags: []cli.Flag{
			formatFlag(),
			&cli.StringFlag{Name: "root", Value: "/", Usage: "filesystem root holding var/lib/dpkg/status"},
			&cli.StringFlag{Name: "lock", Usage: "release lock to compare with (required)"},
			&cli.StringFlag{Name: "spec", Usage: "release spec whose verify policy applies; without it, foreign packages fail and the installed Kubernetes stream is checked"},
			&cli.StringFlag{Name: "arch", Usage: "architecture of the lock list; default is the architecture of the root's dpkg package"},
			&cli.StringFlag{Name: "layout", Usage: "disk layout whose packages are expected; default is every layout's"},
			&cli.StringFlag{Name: "acquisitions", Usage: "apt acquisition capture tar whose archives must be the locked bytes; without it, origin is not checked"},
		},
		Action: runVerify,
	}
}

func runVerify(c *cli.Context) error {
	root, lockPath := c.String("root"), c.String("lock")
	if lockPath == "" {
		return oserr.New(oserr.CodeUsage, "verify needs --lock")
	}

	data, err := os.ReadFile(lockPath)
	if err != nil {
		return oserr.Wrap(oserr.CodeInput, err, "reading the lock %s", lockPath)
	}
	lock, err := release.ParseLock(data)
	if err != nil {
		return oserr.Wrap(oserr.CodeInput, err, "reading the lock %s", lockPath)
	}

	var spec *release.Release
	if p := c.String("spec"); p != "" {
		if spec, err = release.Load(p); err != nil {
			return oserr.Wrap(oserr.CodeInput, err, "loading the spec %s", p)
		}
	}
	layout := c.String("layout")
	if layout != "" && spec == nil {
		// The lock names a layout only on the packages a subset installs, so it
		// cannot tell a typo from a layout whose packages are all shared.
		return oserr.New(oserr.CodeUsage, "--layout needs --spec, which names the layouts")
	}
	if layout != "" && !slices.ContainsFunc(spec.Spec.Layouts, func(l release.Layout) bool { return l.Name == layout }) {
		return oserr.New(oserr.CodeUsage, "--layout %q is not a layout of the spec", layout)
	}

	var capture *verify.Capture
	if p := c.String("acquisitions"); p != "" {
		if capture, err = readCapture(p); err != nil {
			return err
		}
	}

	manifest, err := dpkg.ReadRoot(root)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return oserr.Wrap(oserr.CodeUsage, err, "no dpkg status database under %s", root)
	case err != nil:
		return oserr.Wrap(oserr.CodeInternal, err, "reading the dpkg status database under %s", root)
	}

	arch := c.String("arch")
	if arch == "" {
		if arch = nativeArch(manifest); arch == "" {
			return oserr.New(oserr.CodeUsage, "cannot tell the architecture of %s: pass --arch", root)
		}
	}

	opts := verify.Options{Arch: arch, Layout: layout, Acquisitions: capture}
	if spec != nil {
		opts.Policy = &spec.Spec.Verify
	}
	report, err := verify.Compare(lock, manifest, opts)
	switch {
	case errors.Is(err, verify.ErrNoArch), errors.Is(err, verify.ErrCaptureArch):
		return oserr.Wrap(oserr.CodeInput, err, "comparing with the lock %s", lockPath)
	case err != nil:
		return oserr.Wrap(oserr.CodeInternal, err, "comparing with the lock %s", lockPath)
	}
	if spec != nil {
		report.Warnings = lockSpecWarnings(lock, spec)
	}
	return writeResult(c, report, verifyText(report))
}

// readCapture reads and hashes the capture tar at path.
func readCapture(path string) (*verify.Capture, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, oserr.Wrap(oserr.CodeInput, err, "reading the capture %s", path)
	}
	defer f.Close()
	capture, err := verify.ReadCapture(f)
	if err != nil {
		return nil, oserr.Wrap(oserr.CodeInput, err, "reading the capture %s", path)
	}
	return capture, nil
}

// lockSpecWarnings names the ways the lock was not resolved from the spec it is
// compared under. A stale lock gives a confident report against the wrong set,
// so the report says so; it does not stop the comparison.
func lockSpecWarnings(lock *release.Lock, spec *release.Release) []string {
	var warnings []string
	if lock.Metadata.Series != spec.Metadata.Series {
		warnings = append(warnings, fmt.Sprintf("the lock is for series %s and the spec for %s", lock.Metadata.Series, spec.Metadata.Series))
	}
	switch digest, err := release.SpecDigest(spec); {
	case err != nil:
		warnings = append(warnings, fmt.Sprintf("cannot digest the spec to check the lock against it: %v", err))
	case digest != lock.Metadata.Spec:
		warnings = append(warnings, fmt.Sprintf("the lock was resolved from spec %s, not this spec (%s)", lock.Metadata.Spec, digest))
	}
	return warnings
}

// nativeArch is the architecture of dpkg itself, which every image holds and
// which is never "all". It is empty when the root has no dpkg package.
func nativeArch(m dpkg.Manifest) string {
	for _, p := range m.Packages {
		if p.Name == "dpkg" && p.Present() && p.Architecture != "all" {
			return p.Architecture
		}
	}
	return ""
}

// verifyText prints a header, one line per finding and a summary. Observe mode
// exits success whatever the lines say, so each finding carries its severity.
func verifyText(r *verify.Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "lock %s (%s, snapshot %s), arch %s", r.Lock, r.Series, r.Snapshot, r.Arch)
	if r.Layout != "" {
		fmt.Fprintf(&b, ", layout %s", r.Layout)
	}
	if a := r.Acquisitions; a != nil {
		fmt.Fprintf(&b, ", origin from %d captured archives", a.Archives)
	}
	b.WriteString(", observe mode\n")
	for _, w := range r.Warnings {
		fmt.Fprintf(&b, "warn %s\n", w)
	}
	for _, f := range r.Findings {
		fmt.Fprintf(&b, "%-4s %-10s %s:%s%s\n", f.Severity, f.Kind, f.Package, f.Arch, findingDetail(f))
	}
	s := r.Summary
	fmt.Fprintf(&b, "%d missing, %d drift, %d incomplete, %d foreign (%d allowed), %d other-layout, %d held; %d expected, %d installed; ",
		s.Missing, s.Drift, s.Incomplete, s.Foreign, s.AllowedForeign, s.OtherLayout, s.Held, s.Expected, s.Installed)
	// The summary stays one line: CI quotes the last line of the text report.
	if a := r.Acquisitions; a != nil {
		fmt.Fprintf(&b, "%d unlocked-bytes, %d unlocked-archive (%d allowed), %d unpinned-bytes; %d of %d captured archives locked; ",
			s.UnlockedBytes, s.UnlockedArchive, s.AllowedUnlockedArchive, s.UnpinnedBytes, a.Matched, a.Archives)
	}
	fmt.Fprintf(&b, "%d would fail", r.Failing())
	return b.String()
}

func findingDetail(f verify.Finding) string {
	var parts []string
	if f.Acquired != "" {
		return acquiredDetail(f)
	}
	switch {
	case f.Locked != "" && f.Installed != "":
		parts = append(parts, f.Installed+" installed, "+f.Locked+" locked")
	case f.Installed != "":
		parts = append(parts, f.Installed+" installed")
	case f.Locked != "":
		parts = append(parts, f.Locked+" locked")
	}
	if f.State != "" {
		parts = append(parts, f.State)
	}
	if f.Allowed {
		parts = append(parts, "allowed")
	}
	if len(parts) == 0 {
		return ""
	}
	return " " + strings.Join(parts, ", ")
}

// acquiredDetail describes a captured archive and the lock entry it was matched with.
func acquiredDetail(f verify.Finding) string {
	parts := []string{f.Acquired + " acquired"}
	if f.Locked != "" {
		parts = append(parts, f.Locked+" locked")
	}
	if f.LockedSHA256 != "" && f.LockedSHA256 != f.AcquiredSHA256 {
		parts = append(parts, "sha256 "+f.AcquiredSHA256+" acquired, "+f.LockedSHA256+" locked")
	}
	if f.Origin != "" {
		parts = append(parts, "origin "+f.Origin)
	}
	if f.Allowed {
		parts = append(parts, "allowed")
	}
	return " " + strings.Join(parts, ", ")
}
