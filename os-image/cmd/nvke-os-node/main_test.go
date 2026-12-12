// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/oscli"
)

// nvke-os-node does not register the build-only publish verb.
func TestPublishIsNotRegistered(t *testing.T) {
	var stdout, stderr bytes.Buffer

	got := oscli.Run(context.Background(), newApp(), []string{"nvke-os-node", "publish"}, &stdout, &stderr)

	require.Equal(t, 2, got, "stdout=%q stderr=%q", stdout.String(), stderr.String())
	require.Contains(t, stderr.String(), "NVKE-OS-E-USAGE")
	require.Contains(t, stderr.String(), `unknown command "publish"`)
}
