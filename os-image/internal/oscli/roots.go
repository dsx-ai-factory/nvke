// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package oscli

import (
	"strings"

	"github.com/urfave/cli/v2"

	oserr "github.com/dsx-ai-factory/nvke/os-image/internal/errors"
	"github.com/dsx-ai-factory/nvke/os-image/internal/release"
)

// RootsResultSchema versions the roots verb's JSON result. A breaking change
// to its shape moves it.
const RootsResultSchema = "os.nvke.dev/roots-result/v1"

type rootsResult struct {
	SchemaVersion string   `json:"schemaVersion"`
	Layout        string   `json:"layout"`
	Packages      []string `json:"packages"`
}

// RootsCommand lists the packages an image of a layout installs by name beside
// nvke-node-base: the layout's depends. The base names the kernel and the
// bootloader itself. It is build-only.
func RootsCommand() *cli.Command {
	return &cli.Command{
		Name:  "roots",
		Usage: "list the layout packages installed beside nvke-node-base",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "spec", Usage: "release spec, such as os-image/release/26.04.yaml (required)"},
			&cli.StringFlag{Name: "layout", Usage: "layout name from the spec, such as lvm or lvm-luks (required)"},
			formatFlag(),
		},
		Action: func(c *cli.Context) error {
			for _, name := range []string{"spec", "layout"} {
				if c.String(name) == "" {
					return oserr.New(oserr.CodeUsage, "--%s is required", name)
				}
			}
			if format := c.String("format"); format != "text" && format != "json" {
				return oserr.New(oserr.CodeUsage, "--format must be text or json, got %q", format)
			}
			spec, err := release.Load(c.String("spec"))
			if err != nil {
				return oserr.Wrap(oserr.CodeUsage, err, "loading the spec")
			}
			roots, err := release.Roots(spec, c.String("layout"))
			if err != nil {
				return oserr.Wrap(oserr.CodeUsage, err, "listing the roots")
			}
			result := rootsResult{SchemaVersion: RootsResultSchema, Layout: c.String("layout"), Packages: roots}
			return writeResult(c, result, strings.Join(roots, "\n"))
		},
	}
}
