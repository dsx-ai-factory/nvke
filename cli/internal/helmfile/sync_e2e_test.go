// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build helmfile_e2e

package helmfile_test

import (
	"flag"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/cli/internal/helmfile"
)

var (
	bundleArchive = flag.String("bundle-archive", "", "source-chart bundle archive")
	kubeconfig    = flag.String("kubeconfig", "", "target Kind kubeconfig")
)

func TestUnpackAndSyncSourceCharts(t *testing.T) {
	ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	archive, err := os.ReadFile(*bundleArchive)
	require.NoError(t, err)
	dir := filepath.Join(t.TempDir(), "bundle")
	require.NoError(t, helmfile.Unpack(ctx, archive, dir))
	require.NoError(t, helmfile.Sync(ctx, dir, *kubeconfig, os.Stderr))
}
