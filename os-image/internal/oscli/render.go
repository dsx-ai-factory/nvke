// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package oscli

import (
	"fmt"
	"os"
	"strings"

	"github.com/urfave/cli/v2"

	oserr "github.com/dsx-ai-factory/nvke/os-image/internal/errors"
	"github.com/dsx-ai-factory/nvke/os-image/internal/release"
	"github.com/dsx-ai-factory/nvke/os-image/internal/render"
	"github.com/dsx-ai-factory/nvke/os-image/internal/runner"
)

// RenderResultSchema versions the render verb's JSON result. A breaking
// change to its shape moves it.
const RenderResultSchema = "os.nvke.dev/render-result/v1"

type renderResult struct {
	SchemaVersion string        `json:"schemaVersion"`
	Out           string        `json:"out"`
	Packages      []renderedDeb `json:"packages"`
}

type renderedDeb struct {
	Package string `json:"package"`
	Version string `json:"version"`
	Path    string `json:"path"`
}

// RenderCommand builds the node metapackages from a release spec and its
// lock with nfpm. It is build-only.
func RenderCommand() *cli.Command {
	return renderCommand(runner.Exec{})
}

func renderCommand(run runner.Runner) *cli.Command {
	return &cli.Command{
		Name:  "render",
		Usage: "build nvke-node-base and its group metapackages from a release lock",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "spec", Usage: "release spec, such as os-image/release/26.04.yaml (required)"},
			&cli.StringFlag{Name: "lock", Usage: "the spec's lock (default: <spec>.lock.yaml beside the spec)"},
			&cli.StringFlag{Name: "arch", Usage: "architecture to build nvke-node-base for, amd64 or arm64 (required)"},
			&cli.StringFlag{Name: "version", Usage: "image version, as git describe prints it (required)"},
			&cli.StringFlag{Name: "out", Usage: "directory to write the debs to; it must not exist (required)"},
			&cli.StringFlag{Name: "nfpm", Value: "nfpm", EnvVars: []string{"NFPM_BIN"}, Usage: "nfpm binary"},
			formatFlag(),
		},
		Action: func(c *cli.Context) error {
			for _, name := range []string{"spec", "arch", "version", "out"} {
				if c.String(name) == "" {
					return oserr.New(oserr.CodeUsage, "--%s is required", name)
				}
			}
			if v := c.String("version"); !publishVersion.MatchString(v) {
				return oserr.New(oserr.CodeUsage, "--version %q must match %s", v, publishVersion)
			}
			if format := c.String("format"); format != "text" && format != "json" {
				return oserr.New(oserr.CodeUsage, "--format must be text or json, got %q", format)
			}
			specPath := c.String("spec")
			spec, err := release.Load(specPath)
			if err != nil {
				return oserr.Wrap(oserr.CodeUsage, err, "loading the spec")
			}
			lockPath := c.String("lock")
			if lockPath == "" {
				lockPath = strings.TrimSuffix(specPath, ".yaml") + ".lock.yaml"
			}
			raw, err := os.ReadFile(lockPath)
			if err != nil {
				return oserr.Wrap(oserr.CodeInputMissing, err, "reading the lock")
			}
			l, err := release.ParseLock(raw)
			if err != nil {
				return oserr.Wrap(oserr.CodeLockSchema, err, "%s", lockPath)
			}

			pkgs, err := render.Packages(spec, l, c.String("version"), c.String("arch"))
			if err != nil {
				return err
			}
			paths, err := render.Build(c.Context, run, c.String("nfpm"), c.String("out"), pkgs)
			if err != nil {
				return err
			}
			result := renderResult{SchemaVersion: RenderResultSchema, Out: c.String("out"), Packages: make([]renderedDeb, 0, len(pkgs))}
			lines := []string{"out: " + c.String("out")}
			for i, p := range pkgs {
				result.Packages = append(result.Packages, renderedDeb{Package: p.Name, Version: p.Version, Path: paths[i]})
				lines = append(lines, fmt.Sprintf("%s %s", p.Name, p.Version))
			}
			return writeResult(c, result, strings.Join(lines, "\n"))
		},
	}
}
