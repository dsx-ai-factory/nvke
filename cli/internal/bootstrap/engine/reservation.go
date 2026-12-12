// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Runs with different TMPDIR values can share one container runtime.
const lockRoot = "/tmp"

// ReserveClusterName holds the per-user Kind name reservation until its file is closed.
// An empty root uses the shared lock directory across bootstrap invocations.
func ReserveClusterName(name, root string) (*os.File, error) {
	if root == "" {
		root = lockRoot
	}
	uid := os.Geteuid()
	dir := filepath.Join(root, fmt.Sprintf("nvkectl-bootstrap-%d", uid))
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("creating bootstrap lock directory: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, fmt.Errorf("checking bootstrap lock directory: %w", err)
	}
	if !info.IsDir() || int(info.Sys().(*syscall.Stat_t).Uid) != uid || info.Mode().Perm() != 0o700 {
		return nil, fmt.Errorf("bootstrap lock directory %q must be private and owned by the current user", dir)
	}

	path := filepath.Join(dir, fmt.Sprintf("%x.lock", sha256.Sum256([]byte(name))))
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening lock for bootstrap cluster %q: %w", name, err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another site bootstrap is using the Kind cluster name %q", name)
		}
		return nil, fmt.Errorf("locking bootstrap cluster %q: %w", name, err)
	}
	// Leave the file in place. Unlinking would let another run lock a new inode.
	return file, nil
}

// WithCluster creates a disposable Kind seed and holds its name until teardown.
// kubeconfig must be a fresh absolute path in a caller-owned private directory.
func (e *Engine) WithCluster(ctx context.Context, cfg Config, kubeconfig string, use func(*Cluster) error) (err error) {
	if !filepath.IsAbs(kubeconfig) || cfg.KeepFailedCluster {
		return errors.New("disposable seed requires a private kubeconfig and automatic cleanup")
	}
	lock, err := ReserveClusterName(cfg.ClusterName, "")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	cluster, err := e.create(ctx, cfg, kubeconfig)
	if cluster != nil {
		defer func() {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), createCleanupTimeout)
			defer cancel()
			err = errors.Join(err, e.deleteCluster(cleanup, cfg.ClusterName, kubeconfig))
		}()
	}
	if err != nil {
		return err
	}
	return use(cluster)
}
