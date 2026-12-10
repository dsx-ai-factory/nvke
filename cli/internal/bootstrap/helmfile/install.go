// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package helmfile installs staged Helmfile bundles on an explicit cluster.
package helmfile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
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
	// Helmfile delegates mutations to Helm. Stop the entire sync when the caller cancels.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return stopSync(cmd.Process.Pid) }
	cmd.WaitDelay = time.Second
	cmd.Dir = directory
	// In the environment passed to Helmfile, remove inherited namespace overrides
	// so releases use the bundle's namespaces. Remove inherited connection overrides
	// and set KUBECONFIG to the same path passed via --kubeconfig.
	cmd.Env = slices.DeleteFunc(cmd.Environ(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return strings.HasPrefix(name, "HELM_KUBE") || name == "HELMFILE_KUBE_CONTEXT" ||
			name == "HELMFILE_NAMESPACE" || name == "HELM_NAMESPACE" || name == "KUBECONFIG"
	})
	cmd.Env = append(cmd.Env, "KUBECONFIG="+target)
	cmd.Stdout = diagnostics
	cmd.Stderr = diagnostics
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("sync Helmfile %q: %w", entrypoint, errors.Join(ctx.Err(), err))
		}
		return fmt.Errorf("sync Helmfile %q: %w", entrypoint, err)
	}
	return nil
}

// Give Helm time to mark an interrupted release failed before forcing remaining children to exit.
func stopSync(pid int) error {
	if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH) {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	err := syscall.Kill(-pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
