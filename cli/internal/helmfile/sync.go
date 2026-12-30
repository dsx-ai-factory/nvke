// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package helmfile unpacks Helmfile bundles and syncs them to an explicit cluster.
package helmfile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dsx-ai-factory/nvke/cli/internal/extcmd"
)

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
	// Name the variables only. HELM_KUBETOKEN holds a credential.
	var ignored []string
	for _, entry := range os.Environ() {
		if name, _, _ := strings.Cut(entry, "="); overridesSyncTarget(name) {
			ignored = append(ignored, name)
		}
	}
	if len(ignored) > 0 {
		slices.Sort(ignored)
		slog.WarnContext(ctx, "the Helmfile sync ignores environment variables that override its namespaces or cluster", "variables", ignored)
	}
	cmd := extcmd.New(extcmd.HelmfileProgram, "--kubeconfig", target, "--file", Entrypoint, "sync", "--skip-deps").
		Dir(directory).
		DropEnv(overridesSyncTarget).
		// Set KUBECONFIG to the same path passed via --kubeconfig. It replaces an inherited value.
		Env("KUBECONFIG", target).
		OutputTo(diagnostics).
		// Helmfile delegates mutations to Helm. Stop the entire sync when the caller cancels.
		// Give Helm time to mark an interrupted release failed before forcing remaining children to exit.
		StopGroupOnCancel(3 * time.Second)
	if err := cmd.Run(ctx); err != nil {
		return fmt.Errorf("sync Helmfile in %s: %w", directory, err)
	}
	return nil
}

// overridesSyncTarget reports whether the environment variable name moves releases out of
// the bundle's namespaces or points Helmfile and Helm at another cluster or identity.
// HELM_NAMESPACE does neither: every release of a bundle names its namespace.
func overridesSyncTarget(name string) bool {
	return strings.HasPrefix(name, "HELM_KUBE") || name == "HELMFILE_KUBE_CONTEXT" || name == "HELMFILE_NAMESPACE"
}
