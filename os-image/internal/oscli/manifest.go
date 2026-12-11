// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package oscli

import (
	"errors"
	"io/fs"
	"strings"

	"github.com/urfave/cli/v2"

	"github.com/dsx-ai-factory/nvke/os-image/internal/dpkg"
	oserr "github.com/dsx-ai-factory/nvke/os-image/internal/errors"
)

// ManifestResultSchema versions the manifest verb's JSON result. A breaking
// change to its shape moves it.
const ManifestResultSchema = "os.nvke.dev/manifest-result/v1"

type manifestResult struct {
	SchemaVersion string         `json:"schemaVersion"`
	Root          string         `json:"root"`
	Packages      []dpkg.Package `json:"packages"`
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
			result := manifestResult{SchemaVersion: ManifestResultSchema, Root: root, Packages: manifest.Packages}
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
