// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package helmfile installs staged Helmfile bundles on an explicit cluster.
package helmfile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
)

// Install syncs a trusted, staged Helmfile against kubeconfig and streams tool output to diagnostics.
// The entrypoint is relative to the bundle directory. A relative kubeconfig is resolved from the caller's directory.
func Install(ctx context.Context, directory, entrypoint, kubeconfig string, diagnostics io.Writer) error {
	if directory == "" || !filepath.IsLocal(entrypoint) || entrypoint == "." || kubeconfig == "" {
		return errors.New("helmfile install requires a bundle directory, a relative entrypoint and an explicit kubeconfig")
	}
	target, err := filepath.Abs(kubeconfig)
	if err != nil {
		return fmt.Errorf("resolve kubeconfig: %w", err)
	}
	cmd := exec.CommandContext(ctx, "helmfile", "--kubeconfig", target, "--file", entrypoint, "sync", "--skip-deps")
	cmd.Dir = directory
	cmd.Stdout = diagnostics
	cmd.Stderr = diagnostics
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("sync Helmfile %q: %w", entrypoint, ctx.Err())
		}
		return fmt.Errorf("sync Helmfile %q: %w", entrypoint, err)
	}
	return nil
}
