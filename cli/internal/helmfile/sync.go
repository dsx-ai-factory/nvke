// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package helmfile unpacks Helmfile bundles and syncs them to an explicit cluster.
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
	cmd := exec.CommandContext(ctx, "helmfile", "--kubeconfig", target, "--file", Entrypoint, "sync", "--skip-deps")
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
	// The child writes straight to a file. Any other writer gets a copy with a bounded wait.
	if _, isFile := diagnostics.(*os.File); isFile || diagnostics == nil {
		cmd.Stdout, cmd.Stderr = diagnostics, diagnostics
		err = cmd.Run()
	} else {
		err = runWithCopiedOutput(cmd, diagnostics)
	}
	if err != nil {
		return fmt.Errorf("sync Helmfile in %s: %w", directory, errors.Join(ctx.Err(), err))
	}
	return nil
}

// runWithCopiedOutput runs cmd and copies its output to diagnostics. It waits for the copy
// for cmd.WaitDelay after cmd exits, so a writer that blocks cannot hold a cancelled sync.
func runWithCopiedOutput(cmd *exec.Cmd, diagnostics io.Writer) error {
	output, childOutput, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("create output pipe: %w", err)
	}
	defer output.Close()
	cmd.Stdout, cmd.Stderr = childOutput, childOutput
	err = cmd.Start()
	_ = childOutput.Close()
	if err != nil {
		return err
	}
	copied := make(chan error, 1)
	go func() {
		_, err := io.Copy(diagnostics, output)
		copied <- err
		if err != nil {
			// Keep reading after a failed write. A closed pipe would stop Helm partway through a release.
			_, _ = io.Copy(io.Discard, output)
		}
	}()
	err = cmd.Wait()
	select {
	case copyErr := <-copied:
		return errors.Join(err, copyErr)
	case <-time.After(cmd.WaitDelay):
		return errors.Join(err, fmt.Errorf("copy of Helmfile output did not finish within %s of the sync stopping", cmd.WaitDelay))
	}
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
