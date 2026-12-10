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

// nvke-os ships the build-only publish verb.
func TestPublishIsRegistered(t *testing.T) {
	var stdout, stderr bytes.Buffer

	got := oscli.Run(context.Background(), newApp(), []string{"nvke-os", "publish", "--help"}, &stdout, &stderr)

	require.Equal(t, 0, got, "stdout=%q stderr=%q", stdout.String(), stderr.String())
	require.Contains(t, stdout.String(), "--debs")
}
