// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package oscli

import (
	"errors"
	"io/fs"
	"os"
	"strings"

	"github.com/urfave/cli/v2"

	"github.com/dsx-ai-factory/nvke/os-image/internal/dpkg"
	oserr "github.com/dsx-ai-factory/nvke/os-image/internal/errors"
	"github.com/dsx-ai-factory/nvke/os-image/internal/release"
)

// ManifestResultSchema versions the manifest verb's JSON result. A breaking
// change to its shape moves it.
const ManifestResultSchema = "os.nvke.dev/manifest-result/v1"

type manifestResult struct {
	SchemaVersion string            `json:"schemaVersion"`
	Root          string            `json:"root"`
	Packages      []manifestPackage `json:"packages"`
}

// manifestPackage is a dpkg package and, when --lock names a lock that pins
// it, the lock's SHA256 of its deb. Packages the lock does not pin carry none.
type manifestPackage struct {
	dpkg.Package
	LockSHA256 string `json:"lockSha256,omitempty"`
}

// ManifestCommand lists every package in the dpkg status database of an image
// root or of this node, with its dpkg state.
func ManifestCommand() *cli.Command {
	return &cli.Command{
		Name:  "manifest",
		Usage: "list the packages installed in an image root or on this node",
		Flags: []cli.Flag{
			formatFlag(),
			&cli.StringFlag{Name: "root", Value: "/", Usage: "filesystem root holding var/lib/dpkg/status"},
			&cli.StringFlag{Name: "lock", Usage: "release lock whose per-package SHA256 joins the result"},
			&cli.StringFlag{Name: "arch", Usage: "architecture of the lock list; default is the architecture of the root's dpkg package"},
		},
		Action: func(c *cli.Context) error {
			root := c.String("root")
			manifest, err := dpkg.ReadRoot(root)
			switch {
			case errors.Is(err, fs.ErrNotExist):
				return oserr.Wrap(oserr.CodeUsage, err, "no dpkg status database under %s", root)
			case err != nil:
				return oserr.Wrap(oserr.CodeInternal, err, "reading the dpkg status database under %s", root)
			}
			result := manifestResult{SchemaVersion: ManifestResultSchema, Root: root, Packages: make([]manifestPackage, len(manifest.Packages))}
			for i, p := range manifest.Packages {
				result.Packages[i] = manifestPackage{Package: p}
			}
			if lockPath := c.String("lock"); lockPath != "" {
				if err := joinLockHashes(result.Packages, manifest, lockPath, c.String("arch")); err != nil {
					return err
				}
			}
			return writeResult(c, result, manifestText(manifest.Packages))
		},
	}
}

// manifestText prints one package per line as "name:arch version want flag
// state", leaving out an architecture or version the record lacks.
func manifestText(packages []dpkg.Package) string {
	lines := make([]string, 0, len(packages))
	for _, p := range packages {
		name := p.Name
		if p.Architecture != "" {
			name += ":" + p.Architecture
		}
		fields := []string{name}
		if p.Version != "" {
			fields = append(fields, p.Version)
		}
		lines = append(lines, strings.Join(append(fields, p.Status.String()), " "))
	}
	return strings.Join(lines, "\n")
}

// joinLockHashes sets LockSHA256 on each package whose installed version is the
// version the lock pins by digest. A drifted package gets none: the digest is
// that of a deb that is not installed, and an SBOM must not name it. A lock
// entry carries no digest until it is sealed or fetched, so some stay empty.
func joinLockHashes(pkgs []manifestPackage, m dpkg.Manifest, lockPath, arch string) error {
	data, err := os.ReadFile(lockPath)
	if err != nil {
		return oserr.Wrap(oserr.CodeInput, err, "reading the lock %s", lockPath)
	}
	lock, err := release.ParseLock(data)
	if err != nil {
		return oserr.Wrap(oserr.CodeInput, err, "reading the lock %s", lockPath)
	}
	if arch == "" {
		if arch = nativeArch(m); arch == "" {
			return oserr.New(oserr.CodeUsage, "cannot tell the architecture of the root: pass --arch")
		}
	}
	locked, ok := lock.Packages[arch]
	if !ok {
		return oserr.New(oserr.CodeInput, "the lock %s has no packages for %s", lockPath, arch)
	}
	type key struct{ name, arch string }
	pins := make(map[key]release.LockedPackage, len(locked))
	for _, p := range locked {
		if p.SHA256 != "" {
			pins[key{p.Name, p.Arch}] = p
		}
	}
	for i := range pkgs {
		if p, ok := pins[key{pkgs[i].Name, pkgs[i].Architecture}]; ok && p.Version == pkgs[i].Version {
			pkgs[i].LockSHA256 = p.SHA256
		}
	}
	return nil
}
