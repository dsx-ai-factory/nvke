// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build helmfile_e2e

package helmfile_test

import (
	"flag"
	"os"
	"os/signal"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/helmfile"
)

var (
	bundleDir  = flag.String("bundle-dir", "", "staged source-chart bundle")
	kubeconfig = flag.String("kubeconfig", "", "target Kind kubeconfig")
)

func TestInstallSourceCharts(t *testing.T) {
	ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	require.NoError(t, helmfile.Install(ctx, *bundleDir, "helmfile.yaml", *kubeconfig, os.Stderr))
}
