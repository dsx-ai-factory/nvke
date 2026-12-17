// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package installmanifest_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/cli/internal/helmfile"
	"github.com/dsx-ai-factory/nvke/cli/internal/installmanifest"
)

func TestLookupDeploymentTool(t *testing.T) {
	funcs, err := installmanifest.LookupDeploymentTool(installmanifest.Helmfile)
	require.NoError(t, err)
	require.Equal(t, helmfile.BundleMediaType, funcs.BundleMediaType)
	require.NotNil(t, funcs.Unpack)
	require.NotNil(t, funcs.Deploy)

	for _, tool := range []installmanifest.DeploymentTool{"", "argocd", "Helmfile"} {
		_, err := installmanifest.LookupDeploymentTool(tool)
		require.ErrorContains(t, err, `expected one of ["helmfile"]`, "tool %q", tool)
	}
}
