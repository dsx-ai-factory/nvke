// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package oscli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"unicode"

	"github.com/urfave/cli/v2"

	"github.com/dsx-ai-factory/nvke/os-image/internal/aptrepo"
	"github.com/dsx-ai-factory/nvke/os-image/internal/catalog"
	oserr "github.com/dsx-ai-factory/nvke/os-image/internal/errors"
	"github.com/dsx-ai-factory/nvke/os-image/internal/publish"
	"github.com/dsx-ai-factory/nvke/os-image/internal/release"
	"github.com/dsx-ai-factory/nvke/os-image/internal/runner"
)

// PublishResultSchema versions the publish verb's JSON result. A breaking
// change to its shape moves it.
const PublishResultSchema = "os.nvke.dev/publish-result/v1"

// publishVersion is what --version accepts: git describe output, such as
// v1.2.3-4-gabcdef0-dirty, or a bare commit.
var publishVersion = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.+~-]*$`)

type publishResult struct {
	SchemaVersion string            `json:"schemaVersion"`
	Suite         string            `json:"suite"`
	Out           string            `json:"out"`
	Keyring       string            `json:"keyring"`
	Components    publishComponents `json:"components"`
}

type publishComponents struct {
	Main       []publishedDeb `json:"main"`
	Kubernetes []publishedDeb `json:"kubernetes"`
}

type publishedDeb struct {
	Package      string `json:"package"`
	Version      string `json:"version"`
	Architecture string `json:"architecture"`
}

// PublishCommand builds the image's signed local apt repository from the debs
// a build produced, with reprepro and a fresh gpg key.
func PublishCommand() *cli.Command {
	run := runner.Exec{}
	return publishCommand(publish.Deps{
		Run: run,
		NewEngine: func(root string, suite aptrepo.Suite) (aptrepo.Engine, error) {
			engine, err := aptrepo.NewReprepro(run, root, suite)
			if err != nil {
				return nil, err
			}
			return engine, nil
		},
		NewSigner: func(ctx context.Context) (aptrepo.Signer, error) {
			signer, err := aptrepo.NewGPG(ctx, run)
			if err != nil {
				return nil, err
			}
			return signer, nil
		},
	})
}

func publishCommand(deps publish.Deps) *cli.Command {
	return &cli.Command{
		Name:  "publish",
		Usage: "build the image's signed local apt repository from the built debs",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "debs", Usage: "directory holding the built .deb files, each built for --arch or all (required)"},
			&cli.StringFlag{Name: "out", Usage: "directory to create the repository at; it must not exist (required)"},
			&cli.StringFlag{Name: "version", Usage: "image version, as git describe prints it; the suite is nvke-<version> (required)"},
			&cli.StringFlag{Name: "arch", Usage: "architecture to publish: amd64 or arm64 (required)"},
			&cli.StringFlag{Name: "packages-dir", Usage: "directory holding the stream locks, os-image/packages (required)"},
			&cli.StringFlag{Name: "k8s-versions", Usage: "Kubernetes streams to publish, separated by spaces or commas (default: every lock)"},
			&cli.BoolFlag{Name: "without-calico", Usage: "exclude Calico; conflicts with nonempty --calico-versions and Calico packages"},
			&cli.StringFlag{Name: "calico-versions", Usage: "Calico streams to publish, separated by spaces or commas (default: every lock)"},
			&cli.StringFlag{Name: "ovn-streams", Usage: "OVN-Kubernetes streams to publish, separated by spaces or commas (default: every lock)"},
			&cli.StringFlag{Name: "lock", Usage: "release lock; main then holds exactly its set for --arch, Ubuntu packages fetched from its snapshot"},
			&cli.StringFlag{Name: "cache", Usage: "directory keeping fetched Ubuntu debs by sha256 across runs (needs --lock)"},
			formatFlag(),
		},
		Action: func(c *cli.Context) error {
			for _, name := range []string{"debs", "out", "version", "arch", "packages-dir"} {
				if c.String(name) == "" {
					return oserr.New(oserr.CodeUsage, "--%s is required", name)
				}
			}
			if v := c.String("version"); !publishVersion.MatchString(v) {
				return oserr.New(oserr.CodeUsage, "--version %q must match %s", v, publishVersion)
			}
			if arch := c.String("arch"); arch != "amd64" && arch != "arm64" {
				return oserr.New(oserr.CodeUsage, "--arch must be amd64 or arm64, got %q", arch)
			}
			if format := c.String("format"); format != "text" && format != "json" {
				return oserr.New(oserr.CodeUsage, "--format must be text or json, got %q", format)
			}

			if c.Bool("without-calico") && len(listFlag(c, "calico-versions")) > 0 {
				return oserr.New(oserr.CodeUsage, "--without-calico conflicts with --calico-versions")
			}
			if c.String("cache") != "" && c.String("lock") == "" {
				return oserr.New(oserr.CodeUsage, "--cache needs --lock")
			}
			var l *release.Lock
			if path := c.String("lock"); path != "" {
				raw, err := os.ReadFile(path)
				if err != nil {
					return oserr.Wrap(oserr.CodeInputMissing, err, "reading the lock")
				}
				if l, err = release.ParseLock(raw); err != nil {
					return oserr.Wrap(oserr.CodeLockSchema, err, "%s", path)
				}
				// Before any fetch, so a bad entry is not reported as a checksum.
				if err := publish.ValidateLock(l); err != nil {
					return oserr.Wrap(oserr.CodeLockSchema, err, "%s", path)
				}
			}

			deps := deps
			deps.Log = slog.New(slog.NewTextHandler(c.App.ErrWriter, nil))
			result, err := publish.Publish(c.Context, deps, publish.Options{
				Debs:        c.String("debs"),
				Out:         c.String("out"),
				Version:     c.String("version"),
				Arch:        c.String("arch"),
				PackagesDir: c.String("packages-dir"),
				Streams: catalog.Streams{
					Kubernetes:    listFlag(c, "k8s-versions"),
					Calico:        listFlag(c, "calico-versions"),
					OVN:           listFlag(c, "ovn-streams"),
					WithoutCalico: c.Bool("without-calico"),
				},
				Lock:  l,
				Cache: c.String("cache"),
			})
			if err != nil {
				return publishError(c.Context, err)
			}
			return writeResult(c, newPublishResult(result), publishText(result))
		},
	}
}

// listFlag splits a list flag on white space and commas, dropping empty
// items. An absent or empty flag is nil, which selects every lock.
func listFlag(c *cli.Context, name string) []string {
	items := strings.FieldsFunc(c.String(name), func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
	if len(items) == 0 {
		return nil
	}
	return items
}

// publishError codes a failure of publish.Publish.
func publishError(ctx context.Context, err error) error {
	var missing *exec.Error
	switch {
	case ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return oserr.Wrap(oserr.CodeTimeout, err, "publish canceled")
	case errors.Is(err, publish.ErrStaleLock):
		return oserr.Wrap(oserr.CodeLockStale, err, "the lock does not match the debs")
	case errors.Is(err, publish.ErrChecksum):
		return oserr.Wrap(oserr.CodeChecksum, err, "a deb does not match the lock")
	case errors.Is(err, publish.ErrUnavailable):
		return oserr.Wrap(oserr.CodeUnavailable, err, "the Ubuntu snapshot is unreachable")
	case errors.Is(err, aptrepo.ErrInvalidInput):
		return oserr.Wrap(oserr.CodeInput, err, "publish cannot use its input")
	case errors.Is(err, exec.ErrNotFound) && errors.As(err, &missing):
		return oserr.Wrap(oserr.CodeInput, err, "publish needs %s, which is not installed", missing.Name)
	case errors.Is(err, exec.ErrNotFound):
		return oserr.Wrap(oserr.CodeInput, err, "publish needs a program that is not installed")
	default:
		return oserr.Wrap(oserr.CodeRepository, err, "publishing the repository")
	}
}

func newPublishResult(r publish.Result) publishResult {
	return publishResult{
		SchemaVersion: PublishResultSchema,
		Suite:         r.Suite,
		Out:           r.Out,
		Keyring:       r.Keyring,
		Components: publishComponents{
			Main:       publishedDebs(r.Components["main"]),
			Kubernetes: publishedDebs(r.Components[catalog.Component]),
		},
	}
}

// publishedDebs lists debs, already sorted by Package, and is never nil.
func publishedDebs(debs []aptrepo.Deb) []publishedDeb {
	list := make([]publishedDeb, 0, len(debs))
	for _, d := range debs {
		list = append(list, publishedDeb{Package: d.Package, Version: d.Version, Architecture: d.Architecture})
	}
	return list
}

func publishText(r publish.Result) string {
	return fmt.Sprintf("suite: %s\nout: %s\nkeyring: %s\nmain: %d packages\nkubernetes: %d packages",
		r.Suite, r.Out, r.Keyring, len(r.Components["main"]), len(r.Components[catalog.Component]))
}
