// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package helmfile unpacks Helmfile bundles and syncs them to an explicit cluster.
package helmfile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/dsx-ai-factory/nvke/cli/internal/extcmd"
)

// Program is the program that Sync runs.
const Program = "helmfile"

// Sync runs helmfile sync for the unpacked bundle in directory against kubeconfig and streams tool output to diagnostics.
// A relative kubeconfig is resolved from the caller's directory. After the sync stops, Sync waits
// at most one second for diagnostics to take the remaining output and fails past that.
func Sync(ctx context.Context, directory, kubeconfig string, diagnostics io.Writer) error {
	if directory == "" || kubeconfig == "" {
		return errors.New("helmfile sync requires a bundle directory and an explicit kubeconfig")
	}
	target, err := filepath.Abs(kubeconfig)
	if err != nil {
		return fmt.Errorf("resolve kubeconfig: %w", err)
	}
	cmd := extcmd.New(Program, "--kubeconfig", target, "--file", Entrypoint, "sync", "--skip-deps").
		Dir(directory).
		// In the environment passed to Helmfile, remove inherited namespace overrides
		// so releases use the bundle's namespaces. Remove inherited connection overrides
		// and set KUBECONFIG to the same path passed via --kubeconfig.
		DropEnv(func(name string) bool {
			return strings.HasPrefix(name, "HELM_KUBE") || name == "HELMFILE_KUBE_CONTEXT" ||
				name == "HELMFILE_NAMESPACE" || name == "HELM_NAMESPACE" || name == "KUBECONFIG"
		}).
		Env("KUBECONFIG", target).
		Output(diagnostics).
		// Helmfile delegates mutations to Helm. Stop the entire sync when the caller cancels.
		// Give Helm time to mark an interrupted release failed before forcing remaining children to exit.
		StopGroupOnCancel(3 * time.Second)
	if err := cmd.Run(ctx); err != nil {
		return fmt.Errorf("sync Helmfile in %s: %w", directory, err)
	}
	return nil
}
