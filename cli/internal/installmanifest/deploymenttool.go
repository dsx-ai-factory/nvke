// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package installmanifest

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/dsx-ai-factory/nvke/cli/internal/helmfile"
)

// DeploymentTool names a deployment tool as an install manifest spells it.
type DeploymentTool string

// Helmfile deploys a bundle with the helmfile binary.
const Helmfile DeploymentTool = "helmfile"

// DeploymentToolFuncs holds the bundle layer type and the unpack and deploy functions of one deployment tool.
type DeploymentToolFuncs struct {
	// BundleMediaType is the OCI layer media type of the tool's bundle archive.
	BundleMediaType string
	// Unpack checks archive, extracts it into the new directory dir and returns the names of the bundle's components.
	Unpack func(ctx context.Context, archive []byte, dir string) (components []string, err error)
	// Deploy deploys the unpacked bundle in dir on the cluster selected by kubeconfig.
	Deploy func(ctx context.Context, dir, kubeconfig string, diagnostics io.Writer) error
}

var deploymentTools = map[DeploymentTool]DeploymentToolFuncs{
	Helmfile: {BundleMediaType: helmfile.BundleMediaType, Unpack: helmfile.Unpack, Deploy: helmfile.Sync},
}

// LookupDeploymentTool returns the functions of tool. It fails for a tool that is not supported.
func LookupDeploymentTool(tool DeploymentTool) (DeploymentToolFuncs, error) {
	funcs, ok := deploymentTools[tool]
	if !ok {
		return DeploymentToolFuncs{}, fmt.Errorf("unsupported deployment tool %q, expected one of %q", tool, slices.Sorted(maps.Keys(deploymentTools)))
	}
	return funcs, nil
}
