// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// nvke-os-node is the node-side subset of nvke-os: manifest and verify only.
// It registers no build-only verbs.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/urfave/cli/v2"

	"github.com/dsx-ai-factory/nvke/os-image/internal/oscli"
)

// version is set at build time via -X main.version=.
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := oscli.Run(ctx, newApp(), os.Args, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// newApp builds nvke-os-node with the node-side verbs only.
func newApp() *cli.App {
	return oscli.NewApp("nvke-os-node", "check this node against its OS image lock", version,
		oscli.VersionCommand(),
		oscli.ManifestCommand(),
		oscli.VerifyCommand(),
	)
}
